package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/store"
)

// DirectoryEntry is one peer's public directory fields (PROTOCOL §8). It
// never carries credential status, hashes, scopes or routes: those are
// operator-only (§2.10).
type DirectoryEntry struct {
	CreatedBy    *string        `json:"created_by,omitempty"`
	PeerID       string         `json:"peer_id"`
	Name         string         `json:"name"`
	Kind         string         `json:"kind"`
	Capabilities []string       `json:"capabilities"`
	Quota        map[string]any `json:"quota"`
	Location     *string        `json:"location"`
	Presence     string         `json:"presence"`
	Reachability string         `json:"reachability"`
	LastSeen     *string        `json:"last_seen"`
	EnrolledAt   *string        `json:"enrolled_at"`
	Teams        []string       `json:"teams"`
	// Avatar is the sha256 of the peer's avatar PNG (GET
	// /v1/peers/{id}/avatar), or null (PROTOCOL §8.1).
	Avatar        *string        `json:"avatar"`
	RuntimeStatus *RuntimeStatus `json:"runtime_status,omitempty"`
}

// Reachability values (PROTOCOL §8).
var reachabilities = map[string]bool{"connected": true, "reachable": true, "unreachable": true, "unknown": true}

// ReachabilityCallWindow is how long an inbound call (or a closed stream)
// keeps a peer "reachable" (PROTOCOL §8: "last inbound call within 24 h").
// Reachability from an accepted push has no window.
const ReachabilityCallWindow = 24 * time.Hour

// EffectiveReachability is the reachability the hub shows at now for a
// stored value set by the observation via ("call", "push", or nil for none
// or a pre-reach_via row, read as "call"): a call-based "reachable" whose
// last_seen is more than ReachabilityCallWindow before now (or missing) is
// "unknown"; every other value is shown as stored (PROTOCOL §8).
func EffectiveReachability(stored string, via, lastSeen *string, now time.Time) string {
	if stored != "reachable" || (via != nil && *via == "push") {
		return stored
	}
	if lastSeen == nil {
		return "unknown"
	}
	at, err := envelope.ParseTime(*lastSeen)
	if err != nil || now.Sub(at) > ReachabilityCallWindow {
		return "unknown"
	}
	return stored
}

// enrolledFields are the fields a directory_updated "enrolled" Event names.
var enrolledFields = []string{"name", "kind", "enrolled_at"}

// Directory returns every enabled peer's public entry, ordered by peer id,
// with presence rendered through EffectivePresence and reachability through
// EffectiveReachability, then every enabled source's as kind "source",
// ordered by source id (PROTOCOL §2.10, §8, §10). A source reports no
// presence and the hub observes no transport for it, so both are "unknown".
func (h *Hub) Directory(ctx context.Context) ([]DirectoryEntry, error) {
	snapshot, err := h.Preferences.LoadSnapshot(ctx, nil)
	if err != nil {
		return nil, err
	}
	runtimeStatuses, err := h.RuntimeStatuses(ctx)
	if err != nil {
		return nil, err
	}
	sources, err := h.directorySources(ctx)
	if err != nil {
		return nil, err
	}
	teams := map[string][]string{}
	rows, err := h.DB.QueryContext(ctx, `SELECT peer_id, team_id FROM team_members ORDER BY peer_id, team_id`)
	if err != nil {
		return nil, fmt.Errorf("hub: directory teams: %w", err)
	}
	for rows.Next() {
		var p, t string
		if err := rows.Scan(&p, &t); err != nil {
			rows.Close()
			return nil, fmt.Errorf("hub: directory teams: %w", err)
		}
		teams[p] = append(teams[p], t)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("hub: directory teams: %w", err)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("hub: directory teams: %w", err)
	}

	rows, err = h.DB.QueryContext(ctx,
		`SELECT peer_id, name, kind, capabilities, quota, location, presence_state, presence_at,
		        reachability, reach_via, last_seen, nullif(enrolled_at, ''), created_by, avatar
		 FROM peers WHERE disabled = 0 ORDER BY peer_id`)
	if err != nil {
		return nil, fmt.Errorf("hub: directory: %w", err)
	}
	defer rows.Close()
	now := h.Now()
	out := []DirectoryEntry{}
	for rows.Next() {
		var (
			e                                        DirectoryEntry
			caps, quota, reach                       string
			loc, state, at, via, lastSeen, createdBy sql.NullString
			enrolled, avatar                         sql.NullString
		)
		if err := rows.Scan(&e.PeerID, &e.Name, &e.Kind, &caps, &quota, &loc, &state, &at,
			&reach, &via, &lastSeen, &enrolled, &createdBy, &avatar); err != nil {
			return nil, fmt.Errorf("hub: directory: %w", err)
		}
		if err := json.Unmarshal([]byte(caps), &e.Capabilities); err != nil || e.Capabilities == nil {
			e.Capabilities = []string{}
		}
		e.Quota = StoredQuota(quota)
		e.RuntimeStatus = runtimeStatuses[e.PeerID]
		e.CreatedBy = nullable(createdBy)
		e.Avatar = nullable(avatar)
		e.Location = nullable(loc)
		e.LastSeen = nullable(lastSeen)
		e.Reachability = EffectiveReachability(reach, nullable(via), e.LastSeen, now)
		e.EnrolledAt = nullable(enrolled)
		e.Presence = EffectivePresenceSnapshot(snapshot, PresenceRow{Kind: e.Kind, State: nullable(state), At: nullable(at)}, now)
		e.Teams = teams[e.PeerID]
		if e.Teams == nil {
			e.Teams = []string{}
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("hub: directory: %w", err)
	}
	return append(out, sources...), nil
}

func nullable(s sql.NullString) *string {
	if !s.Valid {
		return nil
	}
	v := s.String
	return &v
}

// SetSubscribePresence sets the caller's presence fan-out (PROTOCOL §8,
// R22): "all", "teams" or "none", else 422 invalid_value. It needs a
// credential with its own peer (a peer, or the operator); a bare principal
// credential is 403 forbidden. A credential that ended while the request was
// open is refused (401 unauthenticated).
func (h *Hub) SetSubscribePresence(ctx context.Context, c auth.Caller, v string) error {
	switch v {
	case "all", "teams", "none":
	default:
		e := E(http.StatusUnprocessableEntity, "invalid_value", "subscribe_presence must be all, teams or none")
		e.Details["field"] = "subscribe_presence"
		return e
	}
	if c.PeerID == "" {
		return E(http.StatusForbidden, "forbidden", "this credential has no peer of its own")
	}
	return h.DB.Tx(ctx, func(tx *sql.Tx) error {
		if err := h.Auth.Recheck(ctx, tx, c); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE peers SET subscribe_presence = ? WHERE peer_id = ?`, v, c.PeerID); err != nil {
			return fmt.Errorf("hub: subscribe_presence: %w", err)
		}
		return nil
	})
}

// DirectoryUpdated appends a directory_updated Event, data {"peer_id",
// "change", "fields"}, to every enabled peer inside tx (PROTOCOL §8, R22).
// change is "enrolled", "updated" or "removed". The subject of an
// "enrolled" change is skipped: it has just joined and reads the directory
// itself. Callers wake the readers after commit (notifyEnabled).
func (h *Hub) DirectoryUpdated(ctx context.Context, tx *sql.Tx, peerID, change string, fields []string) error {
	switch change {
	case "enrolled", "updated", "removed":
	default:
		return fmt.Errorf("hub: directory_updated: unknown change %q", change)
	}
	if fields == nil {
		fields = []string{}
	}
	data := map[string]any{"peer_id": peerID, "change": change, "fields": fields}
	rows, err := tx.QueryContext(ctx, `SELECT peer_id FROM peers WHERE disabled = 0 ORDER BY peer_id`)
	if err != nil {
		return fmt.Errorf("hub: directory_updated: %w", err)
	}
	var owners []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			rows.Close()
			return fmt.Errorf("hub: directory_updated: %w", err)
		}
		if change == "enrolled" && p == peerID {
			continue
		}
		owners = append(owners, p)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("hub: directory_updated: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("hub: directory_updated: %w", err)
	}
	now := h.Now()
	for _, o := range owners {
		if _, err := h.Log.Append(ctx, tx, o, "directory_updated", now, data); err != nil {
			return err
		}
	}
	return nil
}

// notifyEnabled wakes the log readers of every enabled peer, after a
// directory_updated commit. A spurious wakeup only costs the reader a read.
func (h *Hub) notifyEnabled(ctx context.Context) {
	rows, err := h.DB.QueryContext(ctx, `SELECT peer_id FROM peers WHERE disabled = 0`)
	if err != nil {
		slog.Error("hub: notify directory readers", "err", err)
		return
	}
	defer rows.Close()
	var owners []string
	for rows.Next() {
		var p string
		if rows.Scan(&p) == nil {
			owners = append(owners, p)
		}
	}
	if len(owners) > 0 {
		h.Log.Notify(owners...)
	}
}

// ReachabilityWriteInterval is how far the stored last_seen may lag: an
// observation that repeats the stored one is written again only when
// last_seen is this old (PROTOCOL §8). It stays well under the 60 s minimum of
// presence.send_warning_after, the finest reader of last_seen.
const ReachabilityWriteInterval = 10 * time.Second

// reachMark is one observation of a peer: the reachability value, the kind of
// observation that made it (via: "call", "push", or "" for none) and the
// last_seen it sets, zero for an observation that leaves last_seen alone.
type reachMark struct {
	value, via string
	seen       time.Time
	failed     bool // its write failed; the next write, whoever makes it, includes it
}

// covers reports whether m, as stored, makes writing next unnecessary. A
// clock that went backwards covers nothing.
func (m reachMark) covers(next reachMark) bool {
	age := next.seen.Sub(m.seen)
	return m.value == next.value && m.via == next.via && !next.seen.IsZero() &&
		age >= 0 && age < ReachabilityWriteInterval
}

// TouchReachability records a hub observation of peerID from an inbound
// connection (PROTOCOL §8): "reachable" (an authenticated inbound call),
// "connected" (a stream opened), "unreachable" (a failed or dead-lettered
// push) or "unknown". Push results should use ObservePush instead, so that
// an accepted push is recorded without the call window: a "reachable" from
// here decays to "unknown" ReachabilityCallWindow after last_seen
// (EffectiveReachability). While the peer has an open stream it stays
// "connected" whatever else is observed. "reachable" and "connected" also
// set last_seen. A change is written before this returns; a repeat within
// ReachabilityWriteInterval is not written. A failed write is logged, never
// returned: an observation must not fail the request that made it. It stays
// queued for the next write.
func (h *Hub) TouchReachability(ctx context.Context, peerID, value string) {
	if peerID == "" || !reachabilities[value] {
		slog.Error("hub: bad reachability observation", "peer", peerID, "value", value)
		return
	}
	via := "call"
	switch value {
	case "unreachable":
		via = "push"
	case "unknown":
		via = ""
	}
	h.reachMu.Lock()
	due := h.queueReachLocked([]string{peerID}, value, via)
	h.reachMu.Unlock()
	h.writeReach(ctx, due)
}

// ObservePush records a push result for peerID (PROTOCOL §8): accepted
// (2xx) is "reachable" with no time window; otherwise (failed or
// dead-lettered) "unreachable". An open stream still wins ("connected").
func (h *Hub) ObservePush(ctx context.Context, peerID string, accepted bool) {
	if peerID == "" {
		slog.Error("hub: push observation without a peer")
		return
	}
	value := "unreachable"
	if accepted {
		value = "reachable"
	}
	h.reachMu.Lock()
	due := h.queueReachLocked([]string{peerID}, value, "push")
	h.reachMu.Unlock()
	if stopNearlyOver(ctx) {
		return // EndStreams stores it, unless that has run: then it is lost
	}
	h.writeReach(ctx, due)
}

// queueReachLocked queues the observation of each peer it has to be written
// for and returns those peers, for writeReach; h.reachMu held.
func (h *Hub) queueReachLocked(peers []string, value, via string) (due []string) {
	if len(peers) == 0 {
		return nil
	}
	if h.reachUnwritten == nil {
		h.reachUnwritten, h.reachStored = map[string]reachMark{}, map[string]reachMark{}
	}
	// Round drops the monotonic reading, which stands still while a host sleeps.
	now := h.Now().Round(0)
	for _, p := range peers {
		m := reachMark{value: value, via: via}
		if h.streams[p] > 0 {
			m.value, m.via = "connected", "call"
		}
		queued, waiting := h.reachUnwritten[p]
		if m.value == "connected" || m.value == "reachable" {
			m.seen = now
		} else {
			m.seen = queued.seen
		}
		// While an observation waits, the row is about to change: this one
		// replaces it rather than being compared with the old row.
		if !waiting && h.reachStored[p].covers(m) {
			continue
		}
		h.reachUnwritten[p] = m
		due = append(due, p)
	}
	return due
}

// writeReach returns once the queued observations of peers are written, their
// write has failed, or the caller's SettleContext has ended. Callers take turns,
// so an older observation never lands after a newer one, and whoever has the turn
// writes everything queued in one transaction. h.reachMu is not held while the
// database is busy, so a caller with nothing to write never waits here.
func (h *Hub) writeReach(ctx context.Context, peers []string) {
	if len(peers) == 0 {
		return
	}
	// The batch carries other callers' observations, so the end of this
	// caller's request must not cancel it. A SettleContext outlives its attempt
	// anyway, and ends in time for a stop.
	if ctx.Value(settlingKey{}) == nil {
		ctx = context.WithoutCancel(ctx)
	}
	select {
	case h.reachTurn <- struct{}{}:
	case <-ctx.Done():
		return // they stay queued, and EndStreams stores them
	}
	defer func() { <-h.reachTurn }()
	batch := h.takeReach(peers)
	if len(batch) == 0 {
		return
	}
	err := h.DB.Tx(ctx, func(tx *sql.Tx) error { return h.storeReach(ctx, tx, batch) })
	if err != nil {
		// Failed observations stay queued, so a full list would grow with every call.
		ids := slices.Sorted(maps.Keys(batch))
		slog.Error("hub: write reachability", "peers", len(ids), "first", ids[:min(3, len(ids))], "err", err)
	}
	h.reachMu.Lock()
	defer h.reachMu.Unlock()
	for p, m := range batch {
		newest := h.reachUnwritten[p] == m
		if err != nil {
			delete(h.reachStored, p)
			if newest {
				m.failed = true
				h.reachUnwritten[p] = m
			}
			continue
		}
		h.reachStored[p] = m
		if newest {
			delete(h.reachUnwritten, p)
		}
	}
}

// storeReach writes batch in tx. An observation can be old by now, after a wait
// or a failed write, so it leaves alone a newer last_seen, which the peer's own
// actions store too. A last_seen ahead of the clock is not newer: the clock went
// back.
func (h *Hub) storeReach(ctx context.Context, tx *sql.Tx, batch map[string]reachMark) error {
	now := h.nowStr()
	for p, m := range batch {
		var seen any
		if !m.seen.IsZero() {
			seen = envelope.FormatTime(m.seen)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE peers SET reachability = ?1, reach_via = ?2,
			last_seen = CASE WHEN last_seen > ?3 AND last_seen <= ?4 THEN last_seen ELSE COALESCE(?3, last_seen) END WHERE peer_id = ?5`,
			m.value, nullIfEmpty(m.via), seen, now, p); err != nil {
			return err
		}
	}
	return nil
}

// takeReach returns what the caller, whose turn it is, has to write: nothing
// when an earlier turn wrote all of peers or failed to, so that callers do not
// wait out a held write lock one after another; else every queued observation
// that the stored one does not cover by now.
func (h *Hub) takeReach(peers []string) map[string]reachMark {
	h.reachMu.Lock()
	defer h.reachMu.Unlock()
	if !slices.ContainsFunc(peers, func(p string) bool { m, ok := h.reachUnwritten[p]; return ok && !m.failed }) {
		return nil
	}
	maps.DeleteFunc(h.reachUnwritten, func(p string, m reachMark) bool { return h.reachStored[p].covers(m) })
	return maps.Clone(h.reachUnwritten)
}

// activePeers are the peers the idle sweep must leave alone whatever their
// stored last_seen says: those with an open stream, and those with an
// observation not yet written, such as a stream that just closed or whose
// closing write failed.
func (h *Hub) activePeers() map[string]bool {
	h.reachMu.Lock()
	defer h.reachMu.Unlock()
	active := make(map[string]bool, len(h.streams)+len(h.reachUnwritten))
	for id, n := range h.streams {
		if n > 0 {
			active[id] = true
		}
	}
	for id := range h.reachUnwritten {
		active[id] = true
	}
	return active
}

// StreamOpened marks peers, the owners of one SSE stream, connected for as
// long as it is open; pair every call with StreamClosed. However many peers
// there are, it makes one commit.
func (h *Hub) StreamOpened(ctx context.Context, peers ...string) {
	h.reachMu.Lock()
	if h.streams == nil {
		h.streams = map[string]int{}
	}
	for _, p := range peers {
		h.streams[p]++
	}
	h.streamsChanged(ctx, peers, "connected")
}

// StreamClosed ends one stream of peers. A peer it was the last stream of
// falls back to reachable, as from an inbound call (it decays after
// ReachabilityCallWindow); the others stay connected.
func (h *Hub) StreamClosed(ctx context.Context, peers ...string) {
	h.reachMu.Lock()
	for _, p := range peers {
		if h.streams[p] <= 1 {
			delete(h.streams, p)
		} else {
			h.streams[p]--
		}
	}
	h.streamsChanged(ctx, peers, "reachable")
}

// streamsChanged records value for peers after their stream counts changed.
// It is entered with h.reachMu held and releases it.
func (h *Hub) streamsChanged(ctx context.Context, peers []string, value string) {
	due := h.queueReachLocked(peers, value, "call")
	if h.draining {
		due = nil // EndStreams writes them; until then the idle sweep skips them
	}
	h.reachMu.Unlock()
	h.writeReach(ctx, due)
}

// DrainStreams makes later stream openings and closings leave their write to
// EndStreams, so a shutdown that ends every stream does not wait for the disk
// once per stream. Call it before telling the streams to end.
func (h *Hub) DrainStreams() {
	h.reachMu.Lock()
	defer h.reachMu.Unlock()
	h.draining = true
}

// EndStreams stores the observations not yet written, then every peer still
// connected as reachable, last seen now. It is the hub's last reachability
// write, after the server has stopped: a restart resets "connected" but cannot
// know when the streams ended, and the idle sweep, the send warning and the call
// window all count from last_seen. Nothing repeats this write, so it waits for a
// held write lock until ctx ends, however long the store lets a write wait.
func (h *Hub) EndStreams(ctx context.Context) error {
	for {
		err := h.DB.Tx(ctx, func(tx *sql.Tx) error {
			// Copied under the write lock, so that background work still ending
			// cannot store a newer observation in between.
			h.reachMu.Lock()
			unwritten := maps.Clone(h.reachUnwritten)
			h.reachMu.Unlock()
			if err := h.storeReach(ctx, tx, unwritten); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx,
				`UPDATE peers SET reachability = 'reachable', reach_via = 'call', last_seen = ? WHERE reachability = 'connected'`, h.nowStr())
			return err
		})
		if err == nil {
			return nil
		}
		if ctx.Err() != nil || !errors.Is(err, store.ErrBusy) {
			return fmt.Errorf("hub: end streams: %w", err)
		}
	}
}
