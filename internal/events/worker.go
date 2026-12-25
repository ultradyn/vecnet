package events

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/XertroV/vecnet/internal/egress"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/eventlog"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/ids"
	"github.com/XertroV/vecnet/internal/push"
	"github.com/XertroV/vecnet/internal/webhook"
)

// Worker defaults and bounds.
const (
	DefaultInterval = time.Second // Run's poll interval
	ClientTimeout   = 30 * time.Second
	tailBatch       = 50 // log events read per subscription per Step
	drainBatch      = 50 // outbox rows considered per subscription per Step
	stepParallel    = 8  // subscriptions served at once; see slotHold
	previewBytes    = 1 << 10
	doneRetention   = 24 * time.Hour // how long settled outbox rows are kept
	// drainBudget stops a subscription starting a POST once it has been served
	// this long, so a slow callback yields before the end of its batch.
	drainBudget = ClientTimeout
	// slotHold is how long a subscription that Run serves counts against
	// stepParallel while it waits for its callback. After that its slot goes to
	// the next one, up to maxInFlight in all, until the answer comes: the work
	// between two POSTs writes to the store, and many doing it at once would hold
	// up the hub's own writes. It is under DefaultInterval, so the next pass finds
	// the slot free.
	slotHold    = 500 * time.Millisecond
	maxInFlight = 64

	terminalGated = "gated" // the delivery may no longer be pushed
)

// deliveryPrefix marks an outbox row carrying a delivery Event.
const deliveryPrefix = string(ids.Dly) + "_"

// pushable are the only Event types a dot is ever pushed [R14].
var pushable = []string{"delivery", "receipt", "thread_updated", "approval_expired"}

// Worker tails each live subscription's log into event_outbox and drains the
// outbox to its callback. Zero fields take defaults: Store NewStore(Hub), Log
// Hub.Log, Client Hub.EgressPolicy().Client(ClientTimeout), Now Hub.Now,
// Interval DefaultInterval.
type Worker struct {
	Hub      *hub.Hub
	Store    *Store
	Log      *eventlog.Log
	Client   *http.Client
	Now      func() time.Time
	Interval time.Duration

	// ResolveDotPeer is the same seam as mcpserver.Server.ResolveDotPeer: it
	// names the peer an OAuth principal is bound to ("" when unbound), for
	// the authorisation re-check before each send. While nil, every OAuth
	// subscription fails that check, as it does at events/subscribe.
	ResolveDotPeer func(ctx context.Context, principalID string) (peerID string, err error)

	once sync.Once
	mu   sync.Mutex // one Step at a time

	// flight holds the subscriptions being served, by Run or by Step, and when
	// its POST began: zero while it waits for none. The outbox has no claim of
	// its own: two drains of one subscription would POST the same row twice.
	flightMu sync.Mutex
	flight   map[string]time.Time
	freed    chan struct{} // signalled when one leaves flight
}

func (w *Worker) init() {
	w.once.Do(func() {
		if w.Store == nil {
			w.Store = NewStore(w.Hub)
		}
		if w.Log == nil {
			w.Log = w.Hub.Log
		}
		if w.Client == nil {
			w.Client = w.Hub.EgressPolicy().Client(ClientTimeout)
		}
		w.flight = map[string]time.Time{}
		w.freed = make(chan struct{}, 1)
	})
}

func (w *Worker) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return w.Hub.Now()
}

// begin claims subscription id; false means it is being served already. The
// claim lasts until end, after every write of the drain.
func (w *Worker) begin(id string) bool {
	w.flightMu.Lock()
	defer w.flightMu.Unlock()
	if _, busy := w.flight[id]; busy {
		return false
	}
	w.flight[id] = time.Time{}
	return true
}

// sending notes that id waits for its callback from now on.
func (w *Worker) sending(id string) {
	w.flightMu.Lock()
	defer w.flightMu.Unlock()
	w.flight[id] = time.Now()
}

// answered notes that id works on its own again.
func (w *Worker) answered(id string) {
	w.flightMu.Lock()
	defer w.flightMu.Unlock()
	w.flight[id] = time.Time{}
}

func (w *Worker) end(id string) {
	w.flightMu.Lock()
	delete(w.flight, id)
	w.flightMu.Unlock()
	select {
	case w.freed <- struct{}{}:
	default:
	}
}

// room reports whether Run may serve one subscription more.
func (w *Worker) room() bool {
	w.flightMu.Lock()
	defer w.flightMu.Unlock()
	held := 0
	for _, since := range w.flight {
		if since.IsZero() || time.Since(since) < slotHold {
			held++
		}
	}
	return held < stepParallel && len(w.flight) < maxInFlight
}

// Run does Step's work every Interval until ctx ends, but waits for no
// callback: a subscription still being served is passed over, and the others
// get their turn. Errors are logged and the next interval runs. When ctx ends,
// which cuts POSTs short, Run returns once their outcome is stored.
func (w *Worker) Run(ctx context.Context) error {
	if ctx.Err() != nil {
		return nil
	}
	w.init()
	var serving sync.WaitGroup
	defer serving.Wait() // after cancel
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	wake := w.Hub.Preferences.Subscribe(ctx)
	// Subscribe before the initial read so a concurrent commit cannot be lost.
	if err := w.Store.refreshSchedules(ctx); err != nil && ctx.Err() == nil {
		slog.Error("events: initial refresh schedules", "err", err)
	}
	interval := w.Interval
	if interval <= 0 {
		interval = DefaultInterval
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	var queue []Subscription // still to be served in this round
	last := ""               // the last subscription that had its turn
	for {
		if ctx.Err() != nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case _, ok := <-wake:
			if !ok {
				return nil
			}
			if err := w.Store.refreshSchedules(ctx); err != nil && ctx.Err() == nil {
				slog.Error("events: refresh preference schedules", "err", err)
			}
			continue
		case <-w.freed:
		case <-t.C:
			now := w.now()
			subs, err := w.live(ctx, now)
			if err == nil {
				queue = roundAfter(subs, last)
				err = w.Store.pruneDone(ctx, now.Add(-doneRetention))
			}
			if err != nil && ctx.Err() == nil {
				slog.Error("events: step", "err", err)
			}
		}
		for len(queue) > 0 && w.room() {
			s := queue[0]
			queue, last = queue[1:], s.ID
			if !w.begin(s.ID) {
				continue
			}
			serving.Go(func() {
				defer w.end(s.ID)
				if _, err := w.serve(ctx, s); err != nil && ctx.Err() == nil {
					slog.Error("events: serve", "subscription_id", s.ID, "err", err)
				}
			})
		}
	}
}

// roundAfter returns subs, which are ordered by id, starting with the one that
// follows last. A round cut short by the next tick so loses nobody its turn.
func roundAfter(subs []Subscription, last string) []Subscription {
	i := max(0, slices.IndexFunc(subs, func(s Subscription) bool { return s.ID > last }))
	return slices.Concat(subs[i:], subs[:i])
}

// live applies what has fallen due by now (refresh schedules, expiry, tokens)
// and returns the subscriptions that may be served, by id.
func (w *Worker) live(ctx context.Context, now time.Time) ([]Subscription, error) {
	if err := w.Store.refreshSchedules(ctx); err != nil {
		return nil, err
	}
	if err := w.Store.expire(ctx, now); err != nil {
		return nil, err
	}
	if err := w.Store.pauseExpiredTokens(ctx, now); err != nil {
		return nil, err
	}
	subs, err := w.Store.Active(ctx, now)
	return slices.DeleteFunc(subs, func(s Subscription) bool { return !s.Verified || s.PausedReason != "" }), err
}

// serve reads s's new log events into the outbox and drains what is due. The
// caller has claimed s with begin.
func (w *Worker) serve(ctx context.Context, s Subscription) (int, error) {
	if err := w.tail(ctx, s); err != nil {
		return 0, err
	}
	return w.drain(ctx, s)
}

// Step pauses subscriptions whose token has expired, then, for each live,
// verified, unpaused subscription, reads new log events into the outbox and
// drains what is due. It waits for all of them, leaves out any that Run is
// serving, and returns how many events were delivered (2xx).
func (w *Worker) Step(ctx context.Context) (int, error) {
	w.init()
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	subs, err := w.live(ctx, now)
	if err != nil {
		return 0, err
	}
	var (
		sent atomic.Int64
		wg   sync.WaitGroup
		sem  = make(chan struct{}, stepParallel)
		errs = make([]error, len(subs))
	)
	for i, s := range subs {
		sem <- struct{}{}
		if !w.begin(s.ID) {
			<-sem
			continue
		}
		wg.Go(func() {
			defer func() { w.end(s.ID); <-sem }()
			n, err := w.serve(ctx, s)
			sent.Add(int64(n))
			errs[i] = err
		})
	}
	wg.Wait()
	if err := w.Store.pruneDone(ctx, now.Add(-doneRetention)); err != nil {
		return int(sent.Load()), err
	}
	return int(sent.Load()), errors.Join(errs...)
}

// tail moves the next batch of s's log into the outbox. The cursor advances
// past every event read, pushed or filtered. A held wake_idle goes in parked:
// the release only clears a flag, so the row is what gets it pushed, once, with
// the original seq (PROTOCOL §5.2).
func (w *Worker) tail(ctx context.Context, s Subscription) error {
	evs, err := w.Log.Read(ctx, []string{s.PeerID}, s.Cursor, tailBatch)
	var purged eventlog.ErrCursorPurged
	if errors.As(err, &purged) {
		return w.Store.skipPurged(ctx, s.ID, s.Cursor, purged.Oldest, w.now())
	}
	if err != nil {
		return err
	}
	if len(evs) == 0 {
		return nil
	}
	types := s.Types
	if len(types) == 0 {
		types = DefaultTypes
	}
	thread, _ := s.Arguments["thread_id"].(string)
	rows := make([]outboxRow, 0, len(evs))
	to := s.Cursor
	for _, e := range evs {
		if to, err = eventlog.ParseCursor(e.Cursor); err != nil {
			return err
		}
		if !slices.Contains(types, e.Type) || !slices.Contains(pushable, e.Type) {
			continue
		}
		f := parseFields(e.Data)
		if thread != "" && f.threadID() != thread {
			continue
		}
		parked := false
		if e.Type == "delivery" {
			gate, err := w.Hub.DeliveryPushGate(ctx, f.DeliveryID)
			if err != nil {
				return err
			}
			if gate == hub.GateNever {
				continue
			}
			parked = gate == hub.GateHeld
		}
		id := e.Cursor
		if e.Type == "delivery" {
			id = f.DeliveryID
		}
		body, err := eventBody(id, s.Name, e, f)
		if err != nil {
			return err
		}
		rows = append(rows, outboxRow{eventID: id, seq: to.Seq, body: string(body), parked: parked})
	}
	return w.Store.enqueue(ctx, s.ID, s.Cursor, to, rows, w.now())
}

// eventFields are the parts of an Event's data the worker reads.
type eventFields struct {
	DeliveryID string `json:"delivery_id"`
	ThreadID   string `json:"thread_id"`
	Thread     struct {
		ThreadID string `json:"thread_id"`
	} `json:"thread"`
	MessageID string `json:"message_id"`
	Message   struct {
		MessageID string `json:"message_id"`
		ThreadID  string `json:"thread_id"`
		Content   struct {
			Text string `json:"text"`
		} `json:"content"`
		Attachments []struct {
			BlobURL string `json:"blob_url"`
		} `json:"attachments"`
	} `json:"message"`
}

func parseFields(data json.RawMessage) eventFields {
	var f eventFields
	_ = json.Unmarshal(data, &f) // a shape without these fields leaves them empty
	return f
}

func (f eventFields) threadID() string {
	switch {
	case f.Thread.ThreadID != "":
		return f.Thread.ThreadID
	case f.Message.ThreadID != "":
		return f.Message.ThreadID
	}
	return f.ThreadID
}

// preview is the data of an event over the push cap (PROTOCOL §4.4).
type preview struct {
	DeliveryID string `json:"delivery_id,omitempty"`
	MessageID  string `json:"message_id,omitempty"`
	ThreadID   string `json:"thread_id,omitempty"`
	Preview    string `json:"preview"`
	BlobURL    string `json:"blob_url,omitempty"`
}

// callbackBody is one event POST, the bytes every retry resends.
type callbackBody struct {
	EventID   string `json:"eventId"`
	Name      string `json:"name"`
	Timestamp string `json:"timestamp"`
	Data      any    `json:"data"`
	Cursor    string `json:"cursor"`
}

// eventBody renders e, replacing its data with a preview when the whole
// event would exceed the 256 KiB cap.
func eventBody(id, name string, e envelope.Event, f eventFields) ([]byte, error) {
	cb := callbackBody{EventID: id, Name: name, Timestamp: e.At, Data: e, Cursor: e.Cursor}
	body, err := json.Marshal(cb)
	if err != nil {
		return nil, fmt.Errorf("events: encode event: %w", err)
	}
	if len(body) <= hub.MaxPushBody {
		return body, nil
	}
	p := preview{DeliveryID: f.DeliveryID, MessageID: f.Message.MessageID, ThreadID: f.threadID(),
		Preview: clip(f.Message.Content.Text, previewBytes)}
	if p.MessageID == "" {
		p.MessageID = f.MessageID
	}
	if p.Preview == "" {
		p.Preview = clip(string(e.Data), previewBytes)
	}
	for _, a := range f.Message.Attachments {
		if a.BlobURL != "" {
			p.BlobURL = a.BlobURL
			break
		}
	}
	cb.Data = p
	if body, err = json.Marshal(cb); err != nil {
		return nil, fmt.Errorf("events: encode preview: %w", err)
	}
	return body, nil
}

// clip is the longest prefix of s of at most n bytes ending on a rune boundary.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// drain POSTs s's due rows, oldest first, stopping at the first row that is
// not due or fails: a callback in backoff waits as a whole, so an outage
// spends one row's attempts rather than every row's. A terminal answer closes
// only its row, as does a delivery the gate no longer passes. Each send first
// re-checks the subscription, its authorisation and the gate as they stand
// then: a POST can take 30 s, and much can change over a batch of them. A
// released parked row has a stricter gate than a read one: an ack or a push
// through another subscription has already put the message in front of the
// dot, and the point of the row was to do that.
func (w *Worker) drain(ctx context.Context, sub Subscription) (int, error) {
	rows, err := w.Store.pending(ctx, sub.ID, drainBatch)
	if err != nil {
		return 0, err
	}
	sent := 0
	started := w.now()
	for _, r := range rows {
		now := w.now()
		if r.next != nil && *r.next > envelope.FormatTime(now) {
			break
		}
		s, live, err := w.current(ctx, sub.ID, now)
		if err != nil || !live {
			return sent, err
		}
		if now.Sub(started) >= drainBudget {
			break
		}
		open := false
		if r.body, open, err = w.Store.body(ctx, s.ID, r.eventID); err != nil {
			return sent, err
		} else if !open {
			continue // a refresh or an unsubscribe has dropped it since
		}
		claimed := false
		if strings.HasPrefix(r.eventID, deliveryPrefix) {
			gate := w.Hub.DeliveryGate
			if r.parked {
				gate = w.Hub.DeliveryUnread
			}
			ok, err := gate(ctx, r.eventID)
			if err == nil && ok {
				// The claim, not the read gate, is what a concurrent §17.5
				// supersession cannot pass: from here the wake stays out of
				// its reach until the attempt is recorded.
				ok, err = w.Hub.BeginDispatch(ctx, r.eventID)
				claimed = ok
			}
			if err != nil {
				return sent, err
			}
			if !ok {
				if err := w.Store.withdraw(ctx, s.ID, r.eventID, now); err != nil {
					return sent, err
				}
				continue
			}
		}
		attemptStarted := time.Now()
		observation := hub.RouteAttemptObservation{RouteID: s.ID, DeliveryID: r.eventID, Kind: "events", BodyBytes: len(r.body)}
		w.sending(s.ID)
		status, retryAfter, netErr := w.post(ctx, s, r, &observation)
		w.answered(s.ID)
		observation.HTTPStatus, observation.NetError = status, netErr
		result, reason := "delivered", ""
		retry, dead := false, false
		if netErr != nil || status < 200 || status >= 300 {
			result, retry = "retry", true
			if netErr != nil {
				reason = challengeReason(netErr)
			}
			if status == http.StatusGone || status == http.StatusRequestEntityTooLarge {
				result, retry, dead, reason = "dead", false, true, "http_"+strconv.Itoa(status)
			} else if r.attempts+1 >= hub.PushAttempts {
				result, retry, dead, reason = "dead", false, true, "exhausted"
			}
			if ctx.Err() != nil {
				result, reason, retry, dead = "cancelled", "cancelled", false, false
			}
		}
		LogLifecycle("events.delivery", s, map[string]any{"event_id": r.eventID, "http_status": status, "duration_ms": time.Since(attemptStarted).Milliseconds(), "result": result, "reason": reason, "retry": retry, "dead": dead})
		var delivered, stop bool
		settle, done := w.Hub.SettleContext(ctx)
		if netErr == nil || ctx.Err() == nil {
			delivered, stop, err = w.record(settle, s, r, status, retryAfter, netErr)
		}
		if claimed {
			if endErr := w.Hub.EndDispatch(settle, r.eventID, false); err == nil {
				err = endErr
			}
		}
		done()
		// record and EndDispatch have returned, including their error paths.
		// No settlement transaction or reachability lock is held here.
		w.Hub.NoteRouteAttempt(ctx, observation)
		if netErr != nil && ctx.Err() != nil {
			return sent, err // shutting down: this attempt does not count
		}
		if err != nil {
			return sent, err
		}
		if delivered {
			sent++
		}
		if stop {
			break
		}
	}
	return sent, nil
}

// current re-reads a subscription and reports whether it may send at now
// (PROTOCOL §4.4), pausing it if authorisation has gone. Nothing is dropped
// and the cursor stays. An unsubscribed, lapsed, paused or unverified one
// simply stops, as it would for Step. Reading the row afresh means a refresh
// during the drain counts: its new token is not paused as the old one's
// expiry, and a pause or a challenge falling due mid-batch stops the batch.
func (w *Worker) current(ctx context.Context, id string, now time.Time) (Subscription, bool, error) {
	s, err := w.Store.Get(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return Subscription{}, false, nil
	}
	if err != nil {
		return Subscription{}, false, err
	}
	if s.TokenExpires != nil && !s.TokenExpires.After(now) {
		return s, false, w.Store.pause(ctx, id, PausedTokenExpired, now)
	}
	if (s.Expires != nil && !s.Expires.After(now)) || s.PausedReason != "" || !s.Verified {
		return s, false, nil
	}
	ok, err := w.authorised(ctx, s)
	if err != nil {
		return s, false, err
	}
	if !ok {
		return s, false, w.Store.pause(ctx, id, PausedUnauthorized, now)
	}
	return s, true, nil
}

// authorised reports whether s's peer may still be pushed to on its
// principal's behalf.
func (w *Worker) authorised(ctx context.Context, s Subscription) (bool, error) {
	ok, err := w.Store.peerAuthorised(ctx, s)
	if err != nil || !ok {
		return false, err
	}
	if s.PrincipalKind != KindOAuth {
		return true, nil
	}
	if w.ResolveDotPeer == nil {
		return false, nil
	}
	bound, err := w.ResolveDotPeer(ctx, s.PrincipalID)
	if err != nil {
		return false, err
	}
	return bound == s.PeerID, nil
}

// post signs and sends one row. webhook-timestamp and webhook-signature are
// fresh on every attempt; the body and webhook-id never change.
func (w *Worker) post(ctx context.Context, s Subscription, r outboxRow, observation *hub.RouteAttemptObservation) (status int, retryAfter time.Duration, err error) {
	now := w.now()
	secrets, err := w.Store.secrets(ctx, s.ID, now)
	if err != nil {
		return 0, 0, err
	}
	sig, err := webhook.SignAll(secrets, r.eventID, now, []byte(r.body))
	if err != nil {
		return 0, 0, fmt.Errorf("events: sign: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL, bytes.NewReader([]byte(r.body)))
	if err != nil {
		return 0, 0, errors.New("events: stored callback URL does not parse")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(webhook.HeaderID, r.eventID)
	req.Header.Set(webhook.HeaderTimestamp, strconv.FormatInt(now.Unix(), 10))
	req.Header.Set(webhook.HeaderSignature, sig)
	req.Header.Set(HeaderSubscription, s.ID)
	started := time.Now()
	observation.Attempted = true
	finish := func() {
		observation.Elapsed = time.Since(started)
		observation.CompletedAt = w.now()
	}
	resp, err := w.Client.Do(req)
	if err != nil {
		finish()
		if resp != nil && errors.Is(err, egress.ErrRedirect) {
			return resp.StatusCode, 0, nil // refused, not followed; the body is already closed
		}
		return 0, 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, hub.PushResponseCap))
	finish()
	return resp.StatusCode, push.ParseRetryAfter(resp.Header.Get("Retry-After"), now), nil
}

// record applies one POST's outcome: 2xx delivers; 410 and 413 are terminal;
// anything else uses an attempt, and the last attempt gives the row up and
// pauses the subscription. Only a 2xx changes the Delivery: a failure is one
// subscription's, the Delivery stays readable through vecnet_inbox, and a
// re-subscribe from the cursor still replays an exhausted row, which a
// dead_letter would gate. If nothing reaches it, it expires (PROTOCOL §5.1).
// retryLater and the exhausted settle count each failure in their outbox
// transaction; pause counts only a transition from an unpaused subscription.
func (w *Worker) record(ctx context.Context, s Subscription, r outboxRow, status int, retryAfter time.Duration, netErr error) (delivered, stop bool, err error) {
	now := w.now()
	defer func() {
		// Last, and only once the outcome is stored, as for a route's push: a
		// stop may have time for one of the two writes only.
		if err == nil {
			w.Hub.ObservePush(ctx, s.PeerID, netErr == nil && status >= 200 && status < 300)
		}
	}()
	switch {
	case netErr == nil && status >= 200 && status < 300:
		if err := w.Store.settle(ctx, s.ID, r.eventID, "", status, now); err != nil {
			return false, true, err
		}
		if strings.HasPrefix(r.eventID, deliveryPrefix) {
			if err := w.Hub.AcceptEventPush(ctx, r.eventID, now); err != nil {
				return true, true, err
			}
		}
		return true, false, nil
	case netErr == nil && (status == http.StatusGone || status == http.StatusRequestEntityTooLarge):
		return false, false, w.Store.settle(ctx, s.ID, r.eventID, "http_"+strconv.Itoa(status), status, now)
	}

	attempts := r.attempts + 1
	if attempts >= hub.PushAttempts {
		if err := w.Store.settle(ctx, s.ID, r.eventID, "exhausted", status, now); err != nil {
			return false, true, err
		}
		return false, true, w.Store.pause(ctx, s.ID, PausedDeliveryFailed, now)
	}
	next := now.Add(hub.PushBackoff(attempts, retryAfter, nil))
	return false, true, w.Store.retryLater(ctx, s.ID, r.eventID, attempts, status, next, now)
}
