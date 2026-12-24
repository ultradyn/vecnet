package hub

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/XertroV/vecnet/internal/audit"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/eventlog"
	"github.com/XertroV/vecnet/internal/eventpayload"
	"github.com/XertroV/vecnet/internal/ids"
	"github.com/XertroV/vecnet/internal/webhook"
)

// Operator notification webhooks (PROTOCOL §5.2 "Operator peer", §2.12
// PUT /v1/admin/notify, [T15, R23]).

// Notification classes: the filter a notify route subscribes to, besides
// "all".
const (
	NotifyWake        = "wake"         // a wake delivery to the operator peer
	NotifyApprovals   = "approvals"    // an approval_request addressed to the operator
	NotifyDeadLetters = "dead_letters" // a dead_letter or push_conflict receipt (a push_auth_failed is a dead_letter)
)

// notifyFilters are the notify_routes.filter values.
var notifyFilters = map[string]bool{NotifyWake: true, NotifyApprovals: true, NotifyDeadLetters: true, "all": true}

// notifyPrefix tags notify route ids ("ntf_<ULID>"); operator config, not a
// wire id kind.
const notifyPrefix ids.Prefix = "ntf"

// Notification delivery limits.
const (
	// MaxNotifyInFlight bounds the notifications in flight to one route, so a
	// URL that never answers cannot use up another's share. A notification
	// past it is dropped (logged), never queued, so the caller never blocks.
	MaxNotifyInFlight = 32
	// NotifyTimeout is the per-request timeout of a notification POST, the
	// egress total every other outbound path has.
	NotifyTimeout = 30 * time.Second
	// notifyReleaseGrace is the end of EndNotifies' time, kept for reaction
	// notifications it cut off to release their claims in the database.
	notifyReleaseGrace = 500 * time.Millisecond
)

// DefaultNotifyRetry is the wait before each of the 3 retries of a
// notification that did not get a 2xx: 30 s in all.
var DefaultNotifyRetry = []time.Duration{5 * time.Second, 10 * time.Second, 15 * time.Second}

// NotifyRouteSpec is one route of a PUT /v1/admin/notify body.
type NotifyRouteSpec struct {
	URL    string
	Filter string
}

// NotifyRoute is a stored operator notification route with its key.
type NotifyRoute struct {
	ID     string `json:"id"`
	URL    string `json:"url"`
	Filter string `json:"filter"`
	Whsec  string `json:"whsec"`
}

// SetNotifyRoutes replaces the operator's notification routes with specs
// and returns them in order. A URL that already had a route keeps its id
// and whsec_ (only its filter changes); every other URL gets a fresh id and
// whsec_. A filter outside wake|approvals|dead_letters|all or the same URL
// twice is 422 invalid_value; a URL the egress guard refuses
// (egress.Policy.CheckURL) is 422 invalid_url.
func (h *Hub) SetNotifyRoutes(ctx context.Context, specs []NotifyRouteSpec) ([]NotifyRoute, error) {
	seen := map[string]bool{}
	for i, s := range specs {
		invalid := func(field, msg string) error {
			e := E(http.StatusUnprocessableEntity, "invalid_value", msg)
			e.Details["field"] = "routes/" + strconv.Itoa(i) + "/" + field
			return e
		}
		if !notifyFilters[s.Filter] {
			return nil, invalid("filter", "filter is one of wake, approvals, dead_letters, all")
		}
		if _, err := h.EgressPolicy().CheckURL(s.URL); err != nil {
			return nil, invalidURL("routes/"+strconv.Itoa(i)+"/url", err)
		}
		if seen[s.URL] {
			return nil, invalid("url", "each notify URL appears once")
		}
		seen[s.URL] = true
	}
	out := make([]NotifyRoute, 0, len(specs))
	err := h.DB.Tx(ctx, func(tx *sql.Tx) error {
		out = out[:0]
		old := map[string]NotifyRoute{}
		rows, err := tx.QueryContext(ctx, `SELECT id, url, filter, whsec FROM notify_routes`)
		if err != nil {
			return fmt.Errorf("hub: notify routes: %w", err)
		}
		for rows.Next() {
			var r NotifyRoute
			if err := rows.Scan(&r.ID, &r.URL, &r.Filter, &r.Whsec); err != nil {
				rows.Close()
				return fmt.Errorf("hub: notify routes: %w", err)
			}
			old[r.URL] = r
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("hub: notify routes: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM notify_routes`); err != nil {
			return fmt.Errorf("hub: clear notify routes: %w", err)
		}
		now := h.nowStr()
		for _, s := range specs {
			r, kept := old[s.URL]
			if !kept {
				r = NotifyRoute{ID: ids.New(notifyPrefix), URL: s.URL, Whsec: webhook.NewSecret()}
			}
			r.Filter = s.Filter
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO notify_routes(id, url, filter, whsec, created_at) VALUES (?, ?, ?, ?, ?)`,
				r.ID, r.URL, r.Filter, r.Whsec, now); err != nil {
				return fmt.Errorf("hub: insert notify route: %w", err)
			}
			out = append(out, r)
		}
		routeIDs := make([]string, len(out))
		for i, r := range out {
			routeIDs[i] = r.ID
		}
		return audit.Record(ctx, tx, "operator", "notify_set", routeIDs, map[string]any{"routes": len(out)})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Notify POSTs ev as JSON to every notify route whose filter is class or
// "all", signed with that route's whsec_ (Standard Webhooks, webhook-id =
// ev.Cursor). It is fire-and-forget: each POST runs in its own goroutine, at
// most MaxNotifyInFlight per route (beyond it the notification is dropped and
// logged), retried 3 times over 30 s on a non-2xx or network error, and
// never blocks the caller beyond reading the routes. Nothing is stored:
// EndNotifies gives those still waiting one last attempt when the hub stops.
//
// Triggers (the hub calls Notify itself): a delivery Event to the operator
// peer with priority wake → "wake"; an approval_request addressed to the
// operator → "approvals" (and "wake" when wake); a dead_letter or
// push_conflict receipt → "dead_letters".
func (h *Hub) Notify(ctx context.Context, ev envelope.Event, class string) {
	h.notify(ctx, ev, class)
}

// notify is Notify for an Event of several classes at once: each matching
// route gets it once.
func (h *Hub) notify(ctx context.Context, ev envelope.Event, classes ...string) {
	ctx = context.WithoutCancel(ctx)
	rows, err := h.DB.QueryContext(ctx, `SELECT id, url, filter, whsec FROM notify_routes ORDER BY id`)
	if err != nil {
		slog.Error("hub: notify routes", "err", err)
		return
	}
	var routes []NotifyRoute
	for rows.Next() {
		var r NotifyRoute
		if err := rows.Scan(&r.ID, &r.URL, &r.Filter, &r.Whsec); err != nil {
			rows.Close()
			slog.Error("hub: notify routes", "err", err)
			return
		}
		if r.Filter == "all" || slices.Contains(classes, r.Filter) {
			routes = append(routes, r)
		}
	}
	rows.Close()
	if len(routes) == 0 {
		return
	}
	body, err := json.Marshal(ev)
	if err != nil {
		slog.Error("hub: notify encode", "err", err)
		return
	}
	// Reaction notifications outlive the send transaction and may retry after
	// the queued wake is withdrawn. Carry its identity to every attempt.
	var reactionDeliveryID string
	if ev.Type == "delivery" {
		var d envelope.Delivery
		if err := json.Unmarshal(ev.Data, &d); err == nil && d.Message.Kind == "reaction" {
			reactionDeliveryID = d.DeliveryID
		}
	}
	id := ev.Cursor
	if id == "" {
		id = ids.New(notifyPrefix)
	}
	for _, r := range routes {
		if refused := h.beginNotify(r.ID); refused != "" {
			slog.Warn("hub: notification dropped, "+refused, "route", r.ID, "type", ev.Type, "webhook_id", id)
			continue
		}
		go func() {
			defer h.endNotify(r.ID)
			h.postNotify(h.notifyCtx, r, ev.Type, id, body, reactionDeliveryID)
		}()
	}
}

// beginNotify claims one of routeID's MaxNotifyInFlight slots, or says why it
// cannot; endNotify gives the slot back.
func (h *Hub) beginNotify(routeID string) (refused string) {
	h.notifyMu.Lock()
	defer h.notifyMu.Unlock()
	if h.notifyStopping() {
		return "the hub is stopping"
	}
	if h.notifyBusy[routeID] >= MaxNotifyInFlight {
		return "too many in flight"
	}
	h.notifyBusy[routeID]++
	h.notifyWG.Add(1)
	return ""
}

func (h *Hub) endNotify(routeID string) {
	h.notifyMu.Lock()
	defer h.notifyMu.Unlock()
	if h.notifyBusy[routeID]--; h.notifyBusy[routeID] == 0 {
		delete(h.notifyBusy, routeID) // the route may be gone by now
	}
	h.notifyWG.Done()
}

// notifyStopping reports whether EndNotifies has been called.
func (h *Hub) notifyStopping() bool {
	select {
	case <-h.notifyStop:
		return true
	default:
		return false
	}
}

// EndNotifies ends the operator notifications for a hub that is stopping. New
// ones are refused, one waiting to retry is sent once more at once, and any
// still unanswered notifyReleaseGrace before ctx's deadline is cancelled. Each
// one lost is logged. It returns when every attempt is over, database use
// included, so the store may close.
func (h *Hub) EndNotifies(ctx context.Context) {
	h.notifyMu.Lock()
	if !h.notifyStopping() {
		close(h.notifyStop)
	}
	h.notifyMu.Unlock()
	if end, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, end.Add(-notifyReleaseGrace))
		defer cancel()
	}
	defer context.AfterFunc(ctx, h.notifyCancel)()
	h.notifyWG.Wait()
}

// postNotify sends one notification, retrying per NotifyRetry. An attempt
// begun after EndNotifies is the last.
func (h *Hub) postNotify(ctx context.Context, r NotifyRoute, evType, id string, body []byte, reactionDeliveryID string) {
	delays := h.NotifyRetry
	if delays == nil {
		delays = DefaultNotifyRetry
	}
	client := h.NotifyClient
	if client == nil {
		h.notifyClientOnce.Do(func() { h.notifyClient = h.EgressPolicy().Client(NotifyTimeout) })
		client = h.notifyClient
	}
	var lastErr error
	for attempt := 0; ; attempt++ {
		last := attempt == len(delays) || h.notifyStopping()
		if reactionDeliveryID != "" {
			// Claim before preparing the attempt: a wake that a remove or a
			// newer wake withdrew is not sent, and one in flight cannot be
			// withdrawn until the attempt is over (§17.5).
			live, err := h.BeginDispatch(ctx, reactionDeliveryID)
			if err != nil {
				slog.Error("hub: reaction notification claim", "err", err)
				lastErr = err
				break
			}
			if !live {
				return
			}
		}
		lastErr = h.postNotifyOnce(ctx, client, r, id, body)
		if reactionDeliveryID != "" {
			if err := h.endNotifyDispatch(ctx, reactionDeliveryID, lastErr == nil); err != nil {
				slog.Error("hub: reaction notification release", "err", err)
			}
		}
		if lastErr == nil {
			return
		}
		if last || ctx.Err() != nil {
			break
		}
		t := time.NewTimer(delays[attempt])
		select {
		case <-t.C:
		case <-h.notifyStop:
			t.Stop()
		}
	}
	msg := "hub: notification failed"
	if h.notifyStopping() {
		msg = "hub: notification not delivered before the hub stopped"
	}
	slog.Warn(msg, "route", r.ID, "type", evType, "webhook_id", id, "err", EgressErr(lastErr))
}

// endNotifyDispatch is EndDispatch for a notification, except that it gives up
// notifyReleaseGrace after attempt ends: EndDispatch would wait 5 s for a held
// write lock while the hub stops. The next start releases a claim left behind
// (New).
func (h *Hub) endNotifyDispatch(attempt context.Context, deliveryID string, pushed bool) error {
	ctx, cancel := context.WithCancel(context.WithoutCancel(attempt))
	defer cancel()
	defer context.AfterFunc(attempt, func() { time.AfterFunc(notifyReleaseGrace, cancel) })()
	return h.DB.Tx(ctx, func(tx *sql.Tx) error {
		at := h.nowStr()
		res, err := tx.ExecContext(ctx, `UPDATE deliveries SET dispatching=dispatching-1 WHERE dly_id=? AND dispatching>0`, deliveryID)
		if err != nil {
			return fmt.Errorf("hub: end notification dispatch: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err // not a claimed reaction wake
		}
		if pushed {
			if _, err := tx.ExecContext(ctx, `UPDATE deliveries SET state='pushed',next_attempt_at=NULL,updated_at=? WHERE dly_id=? AND state='queued' AND route_id IS NULL`, at, deliveryID); err != nil {
				return fmt.Errorf("hub: end notification dispatch: %w", err)
			}
		}
		return supersedeRequeuedReaction(ctx, tx, deliveryID, at)
	})
}

func (h *Hub) postNotifyOnce(ctx context.Context, client *http.Client, r NotifyRoute, id string, body []byte) error {
	now := h.Now()
	sig, err := webhook.Sign(r.Whsec, id, now, body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(webhook.HeaderID, id)
	req.Header.Set(webhook.HeaderTimestamp, strconv.FormatInt(now.Unix(), 10))
	req.Header.Set(webhook.HeaderSignature, sig)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, PushResponseCap))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return HTTPStatusError(resp.StatusCode)
	}
	return nil
}

// notifyOperatorDeliveries fires the operator notifications for message
// msgID after its send committed: each Delivery to an operator peer with
// priority wake is class "wake"; one of an approval_request is
// "approvals".
func (h *Hub) notifyOperatorDeliveries(ctx context.Context, msgID string) {
	// The sender may disconnect now that its message is stored, and its retry
	// is a replay, which notifies nobody.
	ctx = context.WithoutCancel(ctx)
	var has bool
	if err := h.DB.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM notify_routes)`).Scan(&has); err != nil {
		slog.Error("hub: operator notifications", "msg_id", msgID, "reason", "routes_read_failed")
		return
	}
	if !has {
		return
	}
	type pending struct {
		ev      envelope.Event
		classes []string
	}
	var out []pending
	err := h.DB.ReadSnapshot(ctx, func(q *sql.Conn) error {
		rows, err := q.QueryContext(ctx, `SELECT e.seq, e.type, e.at, e.data, d.priority, m.kind,
             e.payload_format, coalesce(e.msg_id, ''), coalesce(e.snapshot_id, ''), d.body_sha256
         FROM deliveries d
         JOIN peers p ON p.peer_id = d.recipient AND p.kind = 'operator'
         JOIN events e ON e.seq = d.event_seq
         JOIN messages m ON m.msg_id = d.msg_id
         WHERE d.msg_id = ? AND d.state != 'superseded' ORDER BY e.seq`, msgID)
		if err != nil {
			return errors.New("operator_notification_query")
		}
		var payloads []eventpayload.StoredPayload
		for rows.Next() {
			var seq int64
			var ev envelope.Event
			var p eventpayload.StoredPayload
			var priority, kind string
			if err := rows.Scan(&seq, &ev.Type, &ev.At, &p.Data, &priority, &kind, &p.Format, &p.MsgID, &p.SnapshotID, &p.BodySHA256); err != nil {
				rows.Close()
				return errors.New("operator_notification_scan")
			}
			ev.Cursor = eventlog.Cursor{Epoch: h.Log.Epoch(), Seq: seq}.String()
			var classes []string
			if priority == "wake" {
				classes = append(classes, NotifyWake)
			}
			if kind == "approval_request" {
				classes = append(classes, NotifyApprovals)
			}
			if len(classes) > 0 {
				out = append(out, pending{ev, classes})
				payloads = append(payloads, p)
			}
		}
		if err := rows.Close(); err != nil {
			return errors.New("operator_notification_close")
		}
		if err := rows.Err(); err != nil {
			return errors.New("operator_notification_rows")
		}
		for _, p := range payloads {
			if p.Format == eventpayload.DeliveryRefV1 && p.BodySHA256 == "" {
				return &eventpayload.StorageError{Reason: "delivery_hash_mismatch"}
			}
		}
		bodies, err := eventpayload.HydrateBatch(ctx, q, payloads)
		if err != nil {
			return err
		}
		for i, body := range bodies {
			out[i].ev.Data = json.RawMessage(body)
		}
		return nil
	})
	if err != nil {
		// IDs and reason codes only; never include row data, tokens or destinations.
		slog.Error("hub: operator notifications", "msg_id", msgID, "reason", "payload_read_failed")
		return
	}
	// Release the snapshot before dispatching; the existing notification renderer
	// and per-attempt reaction dispatch gate remain authoritative.
	for _, p := range out {
		h.notify(ctx, p.ev, p.classes...)
	}
}
