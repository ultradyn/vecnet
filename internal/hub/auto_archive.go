package hub

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/XertroV/vecnet/internal/audit"
	"github.com/XertroV/vecnet/internal/envelope"
)

// ArchiveIdlePeers revokes at most 200 idle peers per run. Only hub-observed
// times count: presence_at is peer supplied and may lie arbitrarily in the future.
// A quiet peer that its push route still reaches is not idle (routeWorks).
// Active peers are snapshotted under reachMu, which is then released before the
// writer transaction: authenticated requests never wait on reachMu for the whole
// sweep, and a reachability touch (last_seen) committed before the sweep's
// IMMEDIATE transaction is seen by its eligibility read. The stored last_seen
// may lag the newest touch by ReachabilityWriteInterval. Authorized actions record
// last_seen inside their own writer transaction (resolveSender, enrolment, link
// redemption, accepted pushes), so they are ordered with the sweep by SQLite.
func (h *Hub) ArchiveIdlePeers(ctx context.Context, now time.Time) (int, error) {
	active := h.activePeers()
	var archived []string
	var paused PausedSubscriptions
	err := h.DB.Tx(ctx, func(tx *sql.Tx) error {
		snapshot, err := h.Preferences.LoadSnapshot(ctx, tx)
		if err != nil {
			return err
		}
		after := preferenceDuration(snapshot, "agents.auto_archive_after")
		if after == 0 {
			return nil
		}
		effective, err := snapshot.Get("agents.auto_archive_all_kinds")
		if err != nil {
			return err
		}
		all, _ := effective.Value.Bool()
		rows, err := tx.QueryContext(ctx, `SELECT peer_id,last_seen,enrolled_at,unarchived_at FROM peers WHERE archived_at IS NULL AND disabled=0 AND kind NOT IN ('operator','source') AND (? OR kind='session') ORDER BY peer_id`, all)
		if err != nil {
			return err
		}
		type candidate struct {
			id   string
			last time.Time
		}
		var candidates []candidate
		for rows.Next() {
			var id string
			var times [3]sql.NullString
			if err := rows.Scan(&id, &times[0], &times[1], &times[2]); err != nil {
				rows.Close()
				return err
			}
			if active[id] {
				continue
			}
			var last time.Time
			valid := true
			for _, at := range times {
				if !at.Valid || at.String == "" {
					continue
				}
				parsed, err := time.Parse(time.RFC3339Nano, at.String)
				if err != nil {
					valid = false
					break
				}
				if parsed.After(last) {
					last = parsed
				}
			}
			// Unknown/malformed observation times are left alone, not guessed idle.
			if valid && !last.IsZero() && last.Before(now.Add(-after)) {
				candidates = append(candidates, candidate{id, last})
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		working := map[string]bool{} // by route: a principal's serves many peers
		for _, c := range candidates {
			if len(archived) == 200 {
				break
			}
			route, _, err := routeFor(ctx, tx, c.id)
			if err != nil {
				return err
			}
			if id, ok := route.(string); ok {
				works, known := working[id]
				if !known {
					if works, err = routeWorks(ctx, tx, id, now.Add(-after)); err != nil {
						return err
					}
					working[id] = works
				}
				if works {
					continue
				}
			}
			changed, _, subs, err := h.setPeerArchivedTx(ctx, tx, c.id, true, "hub", map[string]any{"auto": true, "idle_seconds": int64(now.Sub(c.last) / time.Second)}, now)
			if err != nil {
				return err
			}
			if changed {
				archived = append(archived, c.id)
			}
			paused = append(paused, subs...)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	paused.Log()
	if len(archived) > 0 {
		h.notifyEnabled(ctx)
		h.Log.Notify(archived...)
	}
	return len(archived), nil
}

// routeWorks reports whether routeID is verified and has shown since that it
// works: it accepted a push or, if none was tried since its verification, it was
// verified then. Pushes from before the verification can have gone to another URL.
func routeWorks(ctx context.Context, tx *sql.Tx, routeID string, since time.Time) (bool, error) {
	var works bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM routes r WHERE r.route_id = ?1 AND r.verified_at IS NOT NULL AND (
	    EXISTS (SELECT 1 FROM route_attempts a WHERE a.route_id = r.route_id AND a.at >= max(?2, r.verified_at) AND a.outcome = 'ok')
	    OR (r.verified_at >= ?2 AND NOT EXISTS (SELECT 1 FROM route_attempts a WHERE a.route_id = r.route_id AND a.at >= r.verified_at))))`,
		routeID, envelope.FormatTime(since)).Scan(&works)
	if err != nil {
		return false, fmt.Errorf("hub: route of idle peer: %w", err)
	}
	return works, nil
}

// ArchiveAbandonedThreads archives at most 500 qualifying operator-view rows.
func (h *Hub) ArchiveAbandonedThreads(ctx context.Context, now time.Time) (int, error) {
	return h.archiveAbandonedThreads(ctx, now, "")
}

// peerID narrows a manual peer archival's follow-up to that peer's threads.
func (h *Hub) archiveAbandonedThreads(ctx context.Context, now time.Time, peerID string) (int, error) {
	var targets, notify []string
	err := h.DB.Tx(ctx, func(tx *sql.Tx) error {
		snapshot, err := h.Preferences.LoadSnapshot(ctx, tx)
		if err != nil {
			return err
		}
		share := preferenceNumber(snapshot, "threads.auto_archive_share")
		if share == 0 {
			return nil
		}
		rows, err := tx.QueryContext(ctx, `SELECT t.thr_id FROM threads t
   JOIN thread_participants tp ON tp.thr_id=t.thr_id JOIN peers p ON p.peer_id=tp.peer_id AND p.kind!='operator'
   WHERE t.archived_at IS NULL AND (?='' OR EXISTS(SELECT 1 FROM thread_participants mine WHERE mine.thr_id=t.thr_id AND mine.peer_id=?))
   GROUP BY t.thr_id
   HAVING count(*)>0 AND count(p.archived_at)*100>=?*count(*)
   AND (t.unarchived_at IS NULL OR julianday(t.unarchived_at)<max(julianday(p.archived_at)))
   ORDER BY t.thr_id LIMIT 500`, peerID, peerID, share)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			targets = append(targets, id)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if len(targets) == 0 {
			return nil
		}
		for _, id := range targets {
			if _, err := tx.ExecContext(ctx, `UPDATE threads SET archived_at=?,archived_by='hub' WHERE thr_id=?`, envelope.FormatTime(now), id); err != nil {
				return err
			}
		}
		if err := audit.Record(ctx, tx, "hub", "thread_archive", targets, map[string]any{"auto": true, "reason": "participants_archived"}); err != nil {
			return err
		}
		notify, err = h.noteOperatorView(ctx, tx, "archive", "")
		return err
	})
	if err != nil {
		return 0, err
	}
	h.Log.Notify(notify...)
	return len(targets), nil
}
