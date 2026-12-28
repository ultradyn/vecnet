package hub

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/XertroV/vecnet/internal/audit"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/ids"
	"github.com/XertroV/vecnet/internal/prefs"
)

// SenderChainCap is how many originators loop.sender_chain keeps (PROTOCOL §6).
const SenderChainCap = 32

// DefaultMaxExpiry bounds an explicit expires_at on a fresh message or an
// operator reply, relative to the hub's current time.
const DefaultMaxExpiry = 7 * 24 * time.Hour

// Counter names (the counters table) for loop cuts and rate-limit
// rejections; each is also the audit action of the rejection (PROTOCOL §6,
// §16.2).
const (
	CounterLoopCut     = "loop_cut"
	CounterRateLimited = "rate_limited"
)

// codeBudgetExhausted refuses a send into a thread whose budget is 0. It is
// also the reason in the audit row of that cut.
const codeBudgetExhausted = "thread_budget_exhausted"

// cutError is a send rejection whose bookkeeping (counter, audit row, rate
// row, thread_updated events) must commit although the send itself does not.
// Send commits the transaction and returns the wrapped *APIError.
type cutError struct{ api *APIError }

func (c *cutError) Error() string { return c.api.Error() }
func (c *cutError) Unwrap() error { return c.api }

// buildLoopSnapshot fills Message.loop for a send by senderID (of peer kind
// senderKind) replying to parent (nil for a fresh message) at now
// (PROTOCOL §6, §16.1):
//
//   - depth: 0 fresh; parent.depth+1 for a reply; 0 when the sender is the
//     operator, which resets the subtree.
//   - max_depth: req.MaxDepth, else the parent's, else Cfg.DefaultMaxDepth;
//     a reply never raises the parent's value (clamped down).
//   - expires_at: req.ExpiresAt, else min(parent's, now+DefaultTTL) for a
//     reply, now+DefaultTTL fresh; a reply never raises the parent's value.
//     An operator reply resets the TTL like depth: it is not bound by the
//     parent's expires_at, passed or not, and its subtree inherits the
//     operator's. An explicit fresh or operator expires_at must not exceed
//     now+Cfg.MaxExpiry; inherited or lowered reply values are unaffected.
//     On a local hub (Cfg.Local) now+LocalRetention replaces now+DefaultTTL,
//     and no reply is bound by the parent's expires_at.
//   - sender_chain: the parent's chain + senderID, last 32 kept (the
//     operator's included).
//
// The parent is the in_reply_to message, or the thread's latest message
// when a send into an existing thread names none (PROTOCOL §6).
//
// It returns 422 expired when the parent's expires_at has passed and binds
// the reply (or the resulting expires_at is not in the future), and 422
// max_depth_exceeded when depth would exceed max_depth.
// An explicit fresh or operator expires_at beyond the cap returns 422
// invalid_value with details.field "expires_at" and details.max set to the cap.
func (h *Hub) buildLoopSnapshot(snapshot prefs.Snapshot, parent *envelope.Message, senderID, senderKind string, req *envelope.SendRequest, now time.Time) (envelope.Loop, *APIError) {
	ttl := now.Add(preferenceDuration(snapshot, "agents.default_ttl"))
	if h.Cfg.Local {
		ttl = now.Add(LocalRetention)
	}
	expires := ttl
	l := envelope.Loop{MaxDepth: preferenceNumber(snapshot, "agents.default_max_depth")}
	operator := senderKind == "operator"
	newDeadline := operator || h.Cfg.Local // the parent's expires_at does not bind this reply
	if parent != nil {
		pExp, err := envelope.ParseTime(parent.Loop.ExpiresAt)
		if err != nil {
			pExp = now // an unreadable stored expiry is treated as passed
		}
		if !newDeadline && !pExp.After(now) {
			msg := "this thread is closed; start a new thread"
			if err == nil && parent.Loop.ExpiresAt != "" {
				msg = "this thread closed at " + parent.Loop.ExpiresAt + "; start a new thread"
			}
			e := E(http.StatusUnprocessableEntity, "expired", msg)
			e.Details["expires_at"] = parent.Loop.ExpiresAt
			e.Details["in_reply_to"] = parent.MessageID
			return envelope.Loop{}, e
		}
		l.Depth = parent.Loop.Depth + 1
		l.MaxDepth = parent.Loop.MaxDepth
		if !newDeadline && pExp.Before(expires) {
			expires = pExp
		}
		l.SenderChain = append(l.SenderChain, parent.Loop.SenderChain...)
	}
	if operator {
		l.Depth = 0 // §16.1: operator replies reset depth for their subtree
	}
	if req.MaxDepth != nil && (parent == nil || *req.MaxDepth < l.MaxDepth) {
		l.MaxDepth = *req.MaxDepth
	}
	if req.ExpiresAt != "" {
		asked, err := envelope.ParseTime(req.ExpiresAt)
		if err != nil {
			e := E(http.StatusUnprocessableEntity, "invalid_value", "expires_at is not a timestamp")
			e.Details["field"] = "expires_at"
			return envelope.Loop{}, e
		}
		if parent == nil || operator || asked.Before(expires) {
			if (parent == nil || operator) && asked.After(now.Add(h.Cfg.MaxExpiry)) {
				e := E(http.StatusUnprocessableEntity, "invalid_value", "expires_at exceeds the maximum lifetime")
				e.Details["field"] = "expires_at"
				e.Details["max"] = envelope.FormatTime(now.Add(h.Cfg.MaxExpiry))
				return envelope.Loop{}, e
			}
			expires = asked
		}
	}
	if !expires.After(now) {
		e := E(http.StatusUnprocessableEntity, "expired", "expires_at has passed")
		e.Details["expires_at"] = envelope.FormatTime(expires)
		return envelope.Loop{}, e
	}
	l.ExpiresAt = envelope.FormatTime(expires)
	l.SenderChain = append(l.SenderChain, senderID)
	if n := len(l.SenderChain); n > SenderChainCap {
		l.SenderChain = append([]string(nil), l.SenderChain[n-SenderChainCap:]...)
	}
	if l.Depth > l.MaxDepth {
		e := E(http.StatusUnprocessableEntity, "max_depth_exceeded", "the reply's depth would exceed max_depth")
		e.Details["depth"] = l.Depth
		e.Details["max_depth"] = l.MaxDepth
		return envelope.Loop{}, e
	}
	return l, nil
}

// checkBudget returns 422 thread_budget_exhausted when thr's
// budget_remaining is 0 (nil means unlimited). The first refusal since the
// thread last changed also appends a thread_updated Event carrying thr's
// ThreadSummary to every participant inside tx (PROTOCOL §6); notify is then
// the peers to wake after commit. Hub-authored messages (R20) do not pass
// through the send pipeline and so skip both this check and the decrement.
func (h *Hub) checkBudget(ctx context.Context, tx *sql.Tx, thr *threadRow, now time.Time) (apiErr *APIError, notify []string, err error) {
	if thr.isNew || thr.Budget == nil || *thr.Budget > 0 {
		return nil, nil, nil
	}
	announced, err := budgetCutAnnounced(ctx, tx, thr)
	if err != nil {
		return nil, nil, err
	}
	if !announced {
		sum := thr.summary()
		for _, p := range thr.participants {
			if _, err := h.Log.Append(ctx, tx, p, "thread_updated", now, sum); err != nil {
				return nil, nil, err
			}
		}
		notify = thr.participants
	}
	e := E(http.StatusUnprocessableEntity, codeBudgetExhausted, "the thread's message budget is exhausted")
	e.Details["thread_id"] = thr.ID
	return e, notify, nil
}

// budgetCutAnnounced reports whether an earlier budget cut of thr still
// describes it: no message was stored and no thread_patch was made since. The
// audit row of a cut holds the message_count it saw, so the comparison needs
// no clock. The time bound only keeps the walk of the (action, at) index
// short. It comes from the latest message's id because ids and audit rows
// both carry the wall clock, while created_at carries the hub's.
func budgetCutAnnounced(ctx context.Context, tx *sql.Tx, thr *threadRow) (bool, error) {
	latest, err := latestMessage(ctx, tx, thr.ID)
	if err != nil {
		return false, err
	}
	since := ""
	if latest != nil {
		if _, id, err := ids.Parse(latest.MessageID); err == nil {
			since = envelope.FormatTime(id.Timestamp())
		}
	}
	targets, err := json.Marshal([]string{thr.ID})
	if err != nil {
		return false, fmt.Errorf("hub: encode thread id: %w", err)
	}
	var announced bool
	err = tx.QueryRowContext(ctx,
		`SELECT NOT EXISTS (SELECT 1 FROM audit p WHERE p.action = 'thread_patch' AND p.at >= cut.at AND p.id > cut.id AND p.target_ids = ?2)
		 FROM (SELECT id, at FROM audit WHERE action = ?1 AND at >= ?3 AND target_ids = ?2
		         AND json_extract(detail, '$.reason') = ?4 AND json_extract(detail, '$.message_count') = ?5
		       ORDER BY at DESC, id DESC LIMIT 1) cut`,
		CounterLoopCut, string(targets), since, codeBudgetExhausted, thr.MessageCount).Scan(&announced)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("hub: last budget cut: %w", err)
	}
	return announced, nil
}

// countCut adds one to the dashboard counter name and appends an audit row
// with action name (PROTOCOL §6 "each cut is an audit entry and a dashboard
// counter", §16.2), inside tx.
func (h *Hub) countCut(ctx context.Context, tx *sql.Tx, name, actor string, targets []string, detail map[string]any) error {
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO counters(name, value) VALUES (?, 1) ON CONFLICT(name) DO UPDATE SET value = value + 1`, name); err != nil {
		return fmt.Errorf("hub: count %s: %w", name, err)
	}
	return audit.Record(ctx, tx, actor, name, targets, detail)
}
