package hub

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
)

// localPruneRows is how many events, messages, audit rows and so on one
// transaction of PruneLocal deletes, so that a hook or a send does not wait long
// for the write lock.
const localPruneRows = 500

// localPrunePause lets the writes that wait go between two such transactions.
const localPrunePause = 50 * time.Millisecond

// PruneLocal deletes the messages, events and audit rows of a local hub that
// are older than LocalRetention, then what is left over without them: launch
// tokens, sessions that ended before that and are in no thread, counts for the
// send limits, send keys and stored texts. It writes no directory event. On a
// main hub it deletes nothing and returns an error.
func (h *Hub) PruneLocal(ctx context.Context) error {
	if !h.Cfg.Local {
		return errors.New("hub: PruneLocal would delete a main hub's history; call it only when Config.Local is set")
	}
	now := h.Now()
	cut := envelope.FormatTime(now.Add(-LocalRetention))
	for _, slice := range []func(*sql.Tx) (more bool, err error){
		func(tx *sql.Tx) (bool, error) { return pruneOldest(ctx, tx, "events", cut) },
		func(tx *sql.Tx) (bool, error) { return pruneLocalMessages(ctx, tx, cut) },
		func(tx *sql.Tx) (bool, error) { return pruneOldest(ctx, tx, "audit", cut) },
		func(tx *sql.Tx) (bool, error) { return pruneLaunchTokens(ctx, tx, envelope.FormatTime(now)) },
		func(tx *sql.Tx) (bool, error) { return pruneLocalSessions(ctx, tx, cut) },
		func(tx *sql.Tx) (bool, error) {
			return pruneReactionOps(ctx, tx, envelope.FormatTime(now.Add(-time.Hour)))
		},
	} {
		if err := inSlices(ctx, func() (more bool, err error) {
			err = h.DB.Tx(ctx, func(tx *sql.Tx) (err error) {
				more, err = slice(tx)
				return err
			})
			return more, err
		}); err != nil {
			return err
		}
	}
	if err := inSlices(ctx, func() (more bool, err error) {
		keys, err := h.ExpireIdempotency(ctx, localPruneRows)
		return keys.Deleted == localPruneRows, err
	}); err != nil {
		return err
	}
	_, err := h.Blobs.GC(ctx)
	return err
}

// inSlices calls slice until there is no more, with a pause after each call.
func inSlices(ctx context.Context, slice func() (more bool, err error)) error {
	for {
		if more, err := slice(); err != nil || !more {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(localPrunePause):
		}
	}
}

// pruneOldest deletes rows of table, events or audit, from the lowest key up to
// the first one that is not older than cut. Neither has an index on its time.
// If the clock was ahead for a while, old rows wait behind a newer one. They
// hold no message text: pruneLocalMessages deletes the events that do.
func pruneOldest(ctx context.Context, tx *sql.Tx, table, cut string) (more bool, err error) {
	return pruneRows(ctx, tx, `DELETE FROM `+table+` WHERE rowid IN (
		SELECT id FROM (SELECT id, max(at) OVER (ORDER BY id) AS newest_so_far
			FROM (SELECT rowid AS id, at FROM `+table+` ORDER BY rowid LIMIT ?2))
		WHERE newest_so_far < ?1)`, cut)
}

func pruneLaunchTokens(ctx context.Context, tx *sql.Tx, now string) (more bool, err error) {
	return pruneRows(ctx, tx, `DELETE FROM local_launch_tokens WHERE rowid IN (
		SELECT rowid FROM local_launch_tokens WHERE used_at IS NOT NULL OR expires_at <= ?1 LIMIT ?2)`, now)
}

// pruneReactionOps deletes rows that the limit of sends per minute stopped
// counting long ago. On a local hub they come from sends that loop control
// refused. Hub.Tick keeps them for the same hour.
func pruneReactionOps(ctx context.Context, tx *sql.Tx, hourAgo string) (more bool, err error) {
	return pruneRows(ctx, tx, `DELETE FROM reaction_ops WHERE rowid IN (
		SELECT rowid FROM reaction_ops WHERE at < ?1 LIMIT ?2)`, hourAgo)
}

// pruneRows runs a DELETE that takes a time and a row limit.
func pruneRows(ctx context.Context, tx *sql.Tx, query, at string) (more bool, err error) {
	res, err := tx.ExecContext(ctx, query, at, localPruneRows)
	if err != nil {
		return false, fmt.Errorf("hub: prune local: %w", err)
	}
	n, err := res.RowsAffected()
	return n == localPruneRows, err
}

// pruneLocalMessages deletes the oldest messages with all that belongs to them,
// also the delivery events, which repeat the text. That can put a session's
// read floor above events that remain, but a local hub serves no event reads.
// A thread goes in the transaction that deletes its last message: a send can
// come before the next one, and must not find a thread without participants.
func pruneLocalMessages(ctx context.Context, tx *sql.Tx, cut string) (more bool, err error) {
	var messages, threads string // JSON arrays of ids
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT json_group_array(msg_id), json_group_array(DISTINCT thr_id), count(*)
		FROM (SELECT msg_id, thr_id FROM messages WHERE created_at < ? ORDER BY created_at LIMIT ?)`,
		cut, localPruneRows).Scan(&messages, &threads, &n); err != nil {
		return false, fmt.Errorf("hub: find old local messages: %w", err)
	}
	const empty = `(SELECT value FROM json_each(?) WHERE NOT EXISTS (SELECT 1 FROM messages WHERE thr_id = value))`
	err = pruneEach(ctx, tx, []pruneStep{
		{`DELETE FROM events WHERE seq IN (SELECT event_seq FROM deliveries WHERE msg_id IN (SELECT value FROM json_each(?)))`, messages},
		{`DELETE FROM deliveries WHERE msg_id IN (SELECT value FROM json_each(?))`, messages},
		{`DELETE FROM blob_refs WHERE msg_id IN (SELECT value FROM json_each(?))`, messages},
		{`DELETE FROM messages WHERE msg_id IN (SELECT value FROM json_each(?))`, messages},
		{`DELETE FROM thread_participants WHERE thr_id IN ` + empty, threads},
		{`DELETE FROM thread_history_loop_parents WHERE thr_id IN ` + empty, threads},
		{`DELETE FROM threads WHERE thr_id IN ` + empty, threads},
	})
	return n == localPruneRows, err
}

// pruneLocalSessions deletes sessions that ended before cut and are in no
// thread, with their peers. A session's events go first: the trigger on that
// table would bring its event_retention row back when they grow old.
func pruneLocalSessions(ctx context.Context, tx *sql.Tx, cut string) (more bool, err error) {
	var peers string // JSON array of ids
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT json_group_array(peer_id), count(*) FROM (
		SELECT peer_id FROM local_sessions s WHERE ended_at < ?
			AND NOT EXISTS (SELECT 1 FROM thread_participants p WHERE p.peer_id = s.peer_id) LIMIT ?)`,
		cut, localPruneRows).Scan(&peers, &n); err != nil {
		return false, fmt.Errorf("hub: find old local sessions: %w", err)
	}
	err = pruneEach(ctx, tx, []pruneStep{
		{`DELETE FROM events WHERE owner IN (SELECT value FROM json_each(?))`, peers},
		{`DELETE FROM event_retention WHERE owner IN (SELECT value FROM json_each(?))`, peers},
		{`DELETE FROM acks WHERE owner IN (SELECT value FROM json_each(?))`, peers},
		{`DELETE FROM local_sessions WHERE peer_id IN (SELECT value FROM json_each(?))`, peers},
		{`DELETE FROM peers WHERE peer_id IN (SELECT value FROM json_each(?))`, peers},
	})
	return n == localPruneRows, err
}

// pruneStep is one DELETE and the ids it is for, a JSON array.
type pruneStep struct{ query, ids string }

func pruneEach(ctx context.Context, tx *sql.Tx, steps []pruneStep) error {
	for _, s := range steps {
		if _, err := tx.ExecContext(ctx, s.query, s.ids); err != nil {
			return fmt.Errorf("hub: prune local: %w", err)
		}
	}
	return nil
}
