package hub

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/XertroV/vecnet/internal/audit"
	"github.com/XertroV/vecnet/internal/envelope"
)

// The link-code brute-force guard (PROTOCOL §20.1). Link codes are typed on a
// public form, so the hub counts refused codes across every client: the
// DotLinkFailureBudget-th refusal within DotLinkFailureWindow burns every
// live link code and refuses link codes for DotLinkLockout, or until the
// operator issues a new code. Each refusal is audited ("dot_link_refused"),
// and so is the lockout ("dot_link_lockout"); the lockout bounds those writes
// to the budget per lockout. The count and the lockout are decided in memory
// at once. A refusal's audit row is written after the answer, so a guess never
// waits on the store's write lock; the refusal that spends the budget writes
// its row and the burn before answering. Codes typed while locked out are
// refused unread and not audited: the per-client limiter (PROTOCOL §20.2)
// bounds them, and the lockout row already records the attack.
const (
	DotLinkFailureBudget = 20
	DotLinkFailureWindow = DotLinkTTL
	DotLinkLockout       = DotLinkTTL
)

// linkGuard is the hub's in-memory count of refused link codes. A restart
// forgets it, which costs little: burned codes stay burned, and a code that is
// only in cancelled lives for at most the rest of its DotLinkTTL.
type linkGuard struct {
	mu          sync.Mutex
	failures    []time.Time
	lockedUntil time.Time
	cancelled   string // codes with an expires_at up to this are dead: a lockout could not write their burn

	ended     bool               // EndLinkWrites ran; guarded by mu
	waiting   []linkRefusal      // refusals whose audit row is still to be written; guarded by mu
	writes    sync.WaitGroup     // audit rows being written after the answer
	writeTurn sync.Mutex         // held by the one writing, for all that wait
	writeCtx  context.Context    // those writes run on it
	writeStop context.CancelFunc // ends the ones EndLinkWrites has no more time for
}

// linkRefusal is one refused link code: when, and the refusals then in the window.
type linkRefusal struct {
	at time.Time
	n  int
}

// unlock ends a lockout and forgets the refusals: the operator has issued a
// fresh code. Older codes that are cancelled stay so.
func (g *linkGuard) unlock() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.failures, g.lockedUntil = nil, time.Time{}
}

// cancelledTo is the last expires_at of the codes that a lockout cancelled but
// could not burn, "" when there are none.
func (g *linkGuard) cancelledTo() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.cancelled
}

// DotLinkLocked reports how long link codes stay refused; 0 when none of
// them is.
func (h *Hub) DotLinkLocked() time.Duration {
	g := &h.linkGuard
	g.mu.Lock()
	defer g.mu.Unlock()
	if d := g.lockedUntil.Sub(h.Now()); d > 0 {
		return d
	}
	return 0
}

// DotLinkFailed records one refused link code and returns how long link codes
// are now locked out (0 while the budget lasts). The refusal that spends the
// budget burns every live code in the same transaction as its audit row; when
// that fails, the guard itself keeps those codes dead.
func (h *Hub) DotLinkFailed() time.Duration {
	now := h.Now()
	g := &h.linkGuard
	g.mu.Lock()
	if d := g.lockedUntil.Sub(now); d > 0 {
		g.mu.Unlock()
		return d
	}
	cut := now.Add(-DotLinkFailureWindow)
	kept := g.failures[:0]
	for _, t := range g.failures {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	g.failures = append(kept, now)
	n := len(g.failures)
	lock := n >= DotLinkFailureBudget
	until := now.Add(DotLinkLockout)
	if lock {
		g.failures, g.lockedUntil = nil, until
	}
	ended := g.ended
	if !lock && !ended {
		g.writes.Add(1)
		g.waiting = append(g.waiting, linkRefusal{now, n})
	}
	g.mu.Unlock()

	if lock {
		// The lockout's burn is written before the answer, so a code the
		// operator issues afterwards (which ends the lockout) is never caught
		// by it. It waits on the write lock once per budget, not per guess.
		if err := h.recordLinkLockout(context.Background(), now, n, until); err != nil {
			slog.Error("hub: link-code lockout", "err", err)
			g.mu.Lock()
			g.cancelled = max(g.cancelled, envelope.FormatTime(now.Add(DotLinkTTL)))
			g.mu.Unlock()
		}
		return DotLinkLockout
	}
	if ended {
		slog.Error("hub: record refused link code", "err", "the hub is stopping")
		return 0
	}
	go func() {
		defer g.writes.Done()
		h.writeLinkRefusals()
	}()
	return 0
}

// writeLinkRefusals writes the audit rows of all refusals that wait, in one
// transaction: with one each, a slow disk would hold up a stop for too long.
// There is one call for every refusal, so a call that fails gives up only the
// oldest, and a call can find nothing left to do.
func (h *Hub) writeLinkRefusals() {
	g := &h.linkGuard
	g.writeTurn.Lock()
	defer g.writeTurn.Unlock()
	g.mu.Lock()
	rows := g.waiting
	g.mu.Unlock()
	if len(rows) == 0 {
		return
	}
	done := len(rows)
	if err := h.DB.Tx(g.writeCtx, func(tx *sql.Tx) error {
		for _, r := range rows {
			if err := recordLinkRefusal(g.writeCtx, tx, r); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		slog.Error("hub: record refused link code", "err", err)
		done = 1
	}
	g.mu.Lock()
	g.waiting = g.waiting[done:]
	g.mu.Unlock()
}

func recordLinkRefusal(ctx context.Context, tx *sql.Tx, r linkRefusal) error {
	return audit.RecordAt(ctx, tx, r.at, "hub", "dot_link_refused", nil, map[string]any{"failures_in_window": r.n})
}

// EndLinkWrites waits for the audit rows that DotLinkFailed still writes, so
// that the store may close. When ctx ends it gives up the rows that are left.
// It does not cover the refusal that spends the budget, which writes within its
// request.
func (h *Hub) EndLinkWrites(ctx context.Context) {
	g := &h.linkGuard
	g.mu.Lock()
	g.ended = true
	g.mu.Unlock()
	defer context.AfterFunc(ctx, g.writeStop)()
	g.writes.Wait()
}

// recordLinkLockout writes the audit rows of the refusal that spends the budget
// and burns the live codes.
func (h *Hub) recordLinkLockout(ctx context.Context, now time.Time, n int, until time.Time) error {
	return h.DB.Tx(ctx, func(tx *sql.Tx) error {
		if err := recordLinkRefusal(ctx, tx, linkRefusal{now, n}); err != nil {
			return err
		}
		at := envelope.FormatTime(now)
		// Only codes issued by now: every code expires DotLinkTTL after issue.
		res, err := tx.ExecContext(ctx, `UPDATE dot_links SET used_at = ? WHERE used_at IS NULL AND expires_at > ? AND expires_at <= ?`,
			at, at, envelope.FormatTime(now.Add(DotLinkTTL)))
		if err != nil {
			return fmt.Errorf("hub: burn link codes: %w", err)
		}
		burned, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("hub: burn link codes: %w", err)
		}
		return audit.RecordAt(ctx, tx, now, "hub", "dot_link_lockout", nil, map[string]any{
			"failures": n, "codes_burned": burned, "locked_until": envelope.FormatTime(until),
		})
	})
}
