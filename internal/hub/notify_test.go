package hub_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/testhub"
	"github.com/XertroV/vecnet/internal/webhook"
)

// notifyHit is one notification webhook a receiver got.
type notifyHit struct {
	Header http.Header
	Body   []byte
}

// notifyReceiver records notification webhooks and answers 200.
type notifyReceiver struct {
	srv  *httptest.Server
	mu   sync.Mutex
	hits []notifyHit
}

func newNotifyReceiver(t *testing.T) *notifyReceiver {
	t.Helper()
	r := &notifyReceiver{}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		r.hits = append(r.hits, notifyHit{Header: req.Header.Clone(), Body: body})
		r.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *notifyReceiver) Hits() []notifyHit {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]notifyHit(nil), r.hits...)
}

type notifyRoute struct {
	ID     string `json:"id"`
	URL    string `json:"url"`
	Filter string `json:"filter"`
	Whsec  string `json:"whsec"`
}

// putNotify replaces the notify routes and returns them keyed by URL.
func putNotify(t *testing.T, env *testhub.Env, routes ...map[string]string) map[string]notifyRoute {
	t.Helper()
	resp, raw := env.Do(env.OperatorSecret, "PUT", "/v1/admin/notify", map[string]any{"routes": routes})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /v1/admin/notify = %d; %s", resp.StatusCode, raw)
	}
	var body struct {
		Routes []notifyRoute `json:"routes"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode: %v; %s", err, raw)
	}
	out := map[string]notifyRoute{}
	for _, r := range body.Routes {
		if r.ID == "" || !strings.HasPrefix(r.Whsec, "whsec_") {
			t.Fatalf("notify route %+v lacks an id or whsec", r)
		}
		out[r.URL] = r
	}
	if len(out) != len(routes) {
		t.Fatalf("PUT /v1/admin/notify returned %d routes, want %d; %s", len(out), len(routes), raw)
	}
	return out
}

// verifyNotify checks h is signed by whsec with webhook-id = the Event's
// cursor (or, for an Event with no cursor, any id) and returns the Event.
// now is the hub's (fake) clock, which signed it.
func verifyNotify(t *testing.T, h notifyHit, whsec string, now time.Time) envelope.Event {
	t.Helper()
	if err := webhook.Verify([]string{whsec}, h.Header.Get(webhook.HeaderID), h.Header.Get(webhook.HeaderTimestamp),
		h.Header.Get(webhook.HeaderSignature), h.Body, now); err != nil {
		t.Fatalf("notification signature does not verify with its route's whsec: %v", err)
	}
	var ev envelope.Event
	if err := json.Unmarshal(h.Body, &ev); err != nil {
		t.Fatalf("notification body is not an Event: %v; %s", err, h.Body)
	}
	if ev.Cursor != "" && h.Header.Get(webhook.HeaderID) != ev.Cursor {
		t.Fatalf("webhook-id = %q, want the Event cursor %q", h.Header.Get(webhook.HeaderID), ev.Cursor)
	}
	return ev
}

// captureNotifyLog collects the log until the test ends.
func captureNotifyLog(t *testing.T) *t1HubLog {
	t.Helper()
	logs := &t1HubLog{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs
}

func TestNotifyRoutesFilter(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	a, aSec := env.NewPeer("grokbot", "a")
	b, _ := env.NewPeer("dot", "b")
	env.SetLimits(a, 1000, 1000)

	wakeRcv, dlRcv := newNotifyReceiver(t), newNotifyReceiver(t)
	routes := putNotify(t, env,
		map[string]string{"url": wakeRcv.srv.URL, "filter": "wake"},
		map[string]string{"url": dlRcv.srv.URL, "filter": "dead_letters"})

	// A wake send to the operator fires only the wake route.
	sr := mustSend(t, env, aSec, req("n-1", env.OperatorPeer))
	env.Hub.WaitNotifies()
	hits := wakeRcv.Hits()
	if len(hits) != 1 || len(dlRcv.Hits()) != 0 {
		t.Fatalf("after a wake send to the operator: wake route %d hits, dead_letters route %d; want 1 and 0",
			len(hits), len(dlRcv.Hits()))
	}
	ev := verifyNotify(t, hits[0], routes[wakeRcv.srv.URL].Whsec, env.Now.Now())
	if ev.Type != "delivery" || ev.Cursor == "" || !strings.Contains(string(ev.Data), sr.MessageID) {
		t.Fatalf("wake notification Event = %+v, want the operator's delivery of %s", ev, sr.MessageID)
	}
	// It is not signed with the other route's key.
	if err := webhook.Verify([]string{routes[dlRcv.srv.URL].Whsec}, hits[0].Header.Get(webhook.HeaderID),
		hits[0].Header.Get(webhook.HeaderTimestamp), hits[0].Header.Get(webhook.HeaderSignature), hits[0].Body, env.Now.Now()); err == nil {
		t.Fatal("wake notification also verifies with the dead_letters route's key")
	}

	// A hold send to the operator fires nothing; nor does a wake send to
	// another peer.
	mustSend(t, env, aSec, holdReq("n-2", env.OperatorPeer))
	env.Hub.WaitNotifies()
	if len(wakeRcv.Hits()) != 1 || len(dlRcv.Hits()) != 0 {
		t.Fatalf("after a hold send: %d and %d hits, want 1 and 0", len(wakeRcv.Hits()), len(dlRcv.Hits()))
	}

	// A dead letter fires only the dead_letters route.
	gone := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var probe struct {
			Type      string `json:"type"`
			Challenge string `json:"challenge"`
		}
		if json.Unmarshal(body, &probe) == nil && probe.Type == "verification" {
			json.NewEncoder(w).Encode(map[string]string{"challenge": probe.Challenge})
			return
		}
		w.WriteHeader(http.StatusGone)
	}))
	t.Cleanup(gone.Close)
	route, _, err := env.Hub.AddRoute(ctx, "peer", b, gone.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.Worker.Verify(ctx, route); err != nil {
		t.Fatal(err)
	}
	sr3 := mustSend(t, env, aSec, req("n-3", b))
	if _, err := env.Worker.Step(ctx); err != nil {
		t.Fatal(err)
	}
	if st, _ := deliveryState(t, env, sr3.Deliveries[0].DeliveryID); st != "dead_letter" {
		t.Fatalf("delivery to the 410 route is %s, want dead_letter", st)
	}
	env.Hub.WaitNotifies()
	if len(wakeRcv.Hits()) != 1 || len(dlRcv.Hits()) != 1 {
		t.Fatalf("after a dead letter: %d and %d hits, want 1 and 1", len(wakeRcv.Hits()), len(dlRcv.Hits()))
	}
	ev = verifyNotify(t, dlRcv.Hits()[0], routes[dlRcv.srv.URL].Whsec, env.Now.Now())
	var rc envelope.Receipt
	if err := json.Unmarshal(ev.Data, &rc); err != nil {
		t.Fatal(err)
	}
	if ev.Type != "receipt" || rc.State != "dead_letter" || rc.DeliveryID != sr3.Deliveries[0].DeliveryID {
		t.Fatalf("dead_letters notification = %+v / %+v, want the dead_letter receipt of %s", ev, rc, sr3.Deliveries[0].DeliveryID)
	}

	// Replacing the routes keeps the whsec of an unchanged URL.
	again := putNotify(t, env,
		map[string]string{"url": wakeRcv.srv.URL, "filter": "all"})
	if again[wakeRcv.srv.URL].Whsec != routes[wakeRcv.srv.URL].Whsec || again[wakeRcv.srv.URL].Filter != "all" {
		t.Fatalf("re-PUT route %+v, want the same whsec and filter all", again[wakeRcv.srv.URL])
	}
	if n := count(t, env, `SELECT count(*) FROM notify_routes`); n != 1 {
		t.Fatalf("notify_routes rows = %d after replace, want 1", n)
	}

	// An unknown filter is rejected.
	resp, raw := env.Do(env.OperatorSecret, "PUT", "/v1/admin/notify",
		map[string]any{"routes": []map[string]string{{"url": wakeRcv.srv.URL, "filter": "everything"}}})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("PUT unknown filter = %d, want 422; %s", resp.StatusCode, raw)
	}
}

// A notification route stored while private egress was allowed is never
// reached by the default notify client on a strict hub.
func TestDefaultNotifyClientRefusesLoopback(t *testing.T) {
	env := testhub.Start(t)
	a, aSec := env.NewPeer("grokbot", "a")
	env.SetLimits(a, 1000, 1000)
	rcv := newNotifyReceiver(t)
	putNotify(t, env, map[string]string{"url": rcv.srv.URL, "filter": "wake"})
	env.Hub.NotifyRetry = []time.Duration{}
	env.Hub.Cfg.AllowPrivateEgress = false
	mustSend(t, env, aSec, map[string]any{
		"idempotency_key": "n-1", "priority": "wake",
		"recipients": []string{env.OperatorPeer}, "content": map[string]any{"text": "x"},
	})
	env.Hub.WaitNotifies()
	if n := len(rcv.Hits()); n != 0 {
		t.Fatalf("strict hub's default notify client reached a loopback receiver: %d hits", n)
	}
}

// goneCaller is the context of a caller that disconnects at the moment its
// send commits: done closes when the commit wakes the operator's log readers.
type goneCaller struct {
	context.Context
	done <-chan struct{}
}

func (c goneCaller) Done() <-chan struct{} { return c.done }

func (c goneCaller) Err() error {
	select {
	case <-c.done:
		return context.Canceled
	default:
		return nil
	}
}

func goneAtCommit(env *testhub.Env) context.Context {
	return goneCaller{context.Background(), env.Hub.Log.Wait(context.Background(), []string{env.OperatorPeer})}
}

// A sender that disconnects as its send commits must not cost the operator
// the alert: its retry is a replay, which notifies nobody.
func TestNotifySurvivesSenderDisconnect(t *testing.T) {
	env := testhub.Start(t)
	a, aSec := env.NewPeer("session", "a")
	env.SetLimits(a, 1000, 1000)
	rcv := newNotifyReceiver(t)
	putNotify(t, env, map[string]string{"url": rcv.srv.URL, "filter": "wake"})
	caller, err := env.Hub.Auth.Resolve(context.Background(), aSec)
	if err != nil {
		t.Fatal(err)
	}

	raw, err := json.Marshal(req("gone-1", env.OperatorPeer))
	if err != nil {
		t.Fatal(err)
	}
	ctx := goneAtCommit(env)
	sent, _, err := env.Hub.Send(ctx, caller, raw, "http_send")
	if err != nil {
		t.Fatal(err)
	}
	if ctx.Err() == nil {
		t.Fatal("the send returned with its caller still connected; the test no longer covers a disconnect")
	}
	env.Hub.WaitNotifies()
	if n := len(rcv.Hits()); n != 1 {
		t.Errorf("notifications after a send whose caller disconnected = %d, want 1", n)
	}
	if _, replayed, err := env.Hub.Send(context.Background(), caller, raw, "http_send"); err != nil || !replayed {
		t.Fatalf("retry replayed = %v, %v; want a replay", replayed, err)
	}
	env.Hub.WaitNotifies()
	if n := len(rcv.Hits()); n != 1 {
		t.Errorf("notifications after the retry = %d, want 1", n)
	}

	// A waking reaction to one of the operator's messages takes the same path.
	target := mustSend(t, env, env.OperatorSecret, map[string]any{
		"idempotency_key": "gone-2", "priority": "hold", "recipients": []string{a},
		"content": map[string]any{"text": "x"}, "thread_id": sent.ThreadID,
	})
	ctx = goneAtCommit(env)
	if _, err := env.Hub.React(ctx, caller, envelope.ReactionRequest{MessageID: target.MessageID, Emoji: "✅", Op: "add", Priority: "wake"}, "http_send"); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() == nil {
		t.Fatal("the reaction returned with its caller still connected; the test no longer covers a disconnect")
	}
	env.Hub.WaitNotifies()
	if n := len(rcv.Hits()); n != 2 {
		t.Errorf("notifications after a reaction whose caller disconnected = %d, want 2", n)
	}
}

// A failure to read the notification routes is logged: it is the only trace
// of the lost alert.
func TestNotifyRouteReadFailureIsLogged(t *testing.T) {
	env := testhub.Start(t)
	a, aSec := env.NewPeer("session", "a")
	env.SetLimits(a, 1000, 1000)
	if _, err := env.Hub.DB.Exec(`DROP TABLE notify_routes`); err != nil {
		t.Fatal(err)
	}
	logs := captureNotifyLog(t)
	sent := mustSend(t, env, aSec, req("n-1", env.OperatorPeer))
	if got := logs.String(); !strings.Contains(got, "hub: operator notifications") || !strings.Contains(got, sent.MessageID) {
		t.Fatalf("the failed read of the notification routes left no log line for %s:\n%s", sent.MessageID, got)
	}
}

// hangingReceiver takes notification webhooks and answers none of them until
// release. arrived is the number it has taken.
func hangingReceiver(t *testing.T) (url string, arrived func() int, release func()) {
	t.Helper()
	var n atomic.Int32
	open := make(chan struct{})
	release = sync.OnceFunc(func() { close(open) })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		n.Add(1)
		select {
		case <-open:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() {
		release()
		srv.Close()
	})
	return srv.URL, func() int { return int(n.Load()) }, release
}

// waitNotified waits until count reaches want.
func waitNotified(t *testing.T, what string, count func() int, want int) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); count() < want; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s got %d notifications, want %d", what, count(), want)
		}
	}
}

// alertEvent is a dead_letter alert as the push worker hands it to Notify.
func alertEvent(i int) envelope.Event {
	return envelope.Event{Cursor: "e1." + strconv.Itoa(i+1), Type: "receipt", At: "2026-01-01T00:00:00.000Z", Data: json.RawMessage(`{}`)}
}

// A URL that never answers uses up its own slots only: the other URL still
// gets every alert.
func TestNotifyHangingRouteKeepsToItsOwnLimit(t *testing.T) {
	env := testhub.Start(t)
	stuckURL, stuck, release := hangingReceiver(t)
	healthy := newNotifyReceiver(t)
	putNotify(t, env,
		map[string]string{"url": stuckURL, "filter": "all"},
		map[string]string{"url": healthy.srv.URL, "filter": "all"})
	const events = hub.MaxNotifyInFlight + 8
	for i := range events {
		env.Hub.Notify(context.Background(), alertEvent(i), hub.NotifyDeadLetters)
		// One at a time, so the healthy URL never reaches a limit itself.
		waitNotified(t, "the healthy URL", func() int { return len(healthy.Hits()) }, i+1)
	}
	waitNotified(t, "the hanging URL", stuck, hub.MaxNotifyInFlight)
	release()
	env.Hub.WaitNotifies()
	if n := stuck(); n != hub.MaxNotifyInFlight {
		t.Errorf("the hanging URL got %d notifications, want its limit of %d", n, hub.MaxNotifyInFlight)
	}
	if n := env.Hub.NotifyRoutesBusy(); n != 0 {
		t.Errorf("%d routes still counted as busy after every notification ended", n)
	}
}

// One route takes a burst of MaxNotifyInFlight alerts; the next is dropped
// and logged.
func TestNotifyBurstToOneRoute(t *testing.T) {
	env := testhub.Start(t)
	url, arrived, release := hangingReceiver(t)
	route := putNotify(t, env, map[string]string{"url": url, "filter": "all"})[url]
	logs := captureNotifyLog(t)
	for i := range hub.MaxNotifyInFlight {
		env.Hub.Notify(context.Background(), alertEvent(i), hub.NotifyDeadLetters)
	}
	if got := logs.String(); got != "" {
		t.Fatalf("a burst within the limit was logged:\n%s", got)
	}
	env.Hub.Notify(context.Background(), alertEvent(hub.MaxNotifyInFlight), hub.NotifyDeadLetters)
	if got := logs.String(); !strings.Contains(got, "hub: notification dropped") || !strings.Contains(got, route.ID) {
		t.Fatalf("the notification past the limit left no log line for route %s:\n%s", route.ID, got)
	}
	waitNotified(t, "the URL", arrived, hub.MaxNotifyInFlight)
	release()
	env.Hub.WaitNotifies()
	if n := arrived(); n != hub.MaxNotifyInFlight {
		t.Fatalf("the URL got %d notifications, want %d", n, hub.MaxNotifyInFlight)
	}
}

// wantNotSentLine checks that the log names the lost notification by route,
// event type and webhook-id, and holds neither the route's URL nor its key.
func wantNotSentLine(t *testing.T, logs *t1HubLog, what string, r notifyRoute, evType, webhookID string) {
	t.Helper()
	got, found := logs.String(), false
	for line := range strings.Lines(got) {
		found = found || strings.Contains(line, what) && strings.Contains(line, "route="+r.ID) &&
			strings.Contains(line, "type="+evType) && strings.Contains(line, "webhook_id="+webhookID)
	}
	if !found {
		t.Errorf("no log line says %q for route %s, type %s, webhook-id %s:\n%s", what, r.ID, evType, webhookID, got)
	}
	if strings.Contains(got, strings.TrimPrefix(r.URL, "http://")) || strings.Contains(got, r.Whsec) {
		t.Errorf("the log holds the route's URL or key:\n%s", got)
	}
}

// A hub that stops sends a notification waiting for its retry once more at
// once. If that fails too, the loss is logged.
func TestEndNotifiesMakesOneLastAttempt(t *testing.T) {
	for _, tc := range []struct {
		name string
		last int // the receiver's answer to the last attempt
	}{{"accepted", http.StatusOK}, {"refused", http.StatusServiceUnavailable}} {
		t.Run(tc.name, func(t *testing.T) {
			env := testhub.Start(t)
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if hits.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.WriteHeader(tc.last)
			}))
			t.Cleanup(srv.Close)
			route := putNotify(t, env, map[string]string{"url": srv.URL, "filter": "all"})[srv.URL]
			env.Hub.NotifyRetry = []time.Duration{time.Hour, time.Hour, time.Hour}
			logs := captureNotifyLog(t)
			env.Hub.Notify(context.Background(), alertEvent(0), hub.NotifyDeadLetters)
			waitNotified(t, "the URL", func() int { return int(hits.Load()) }, 1)

			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			env.Hub.EndNotifies(ctx)
			if ctx.Err() != nil {
				t.Fatal("the stop waited for a retry an hour away")
			}
			if n := hits.Load(); n != 2 {
				t.Fatalf("the URL got %d notifications, want the first and one last attempt", n)
			}
			if tc.last == http.StatusOK {
				if got := logs.String(); got != "" {
					t.Errorf("a delivered notification was logged:\n%s", got)
				}
				return
			}
			wantNotSentLine(t, logs, "not delivered before the hub stopped", route, "receipt", "e1.1")
		})
	}
}

// stopHub is a hub without an HTTP server, for a synctest bubble: a goroutine
// that waits on the network would hold the bubble's clock. post answers its
// notification POSTs.
type stopHub struct {
	*hub.Hub
	route    notifyRoute
	operator string
	op, peer auth.Caller
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newStopHub(t *testing.T, post roundTrip) *stopHub {
	t.Helper()
	dir, ctx := t.TempDir(), context.Background()
	cfg := hub.DefaultConfig()
	cfg.DataDir, cfg.PublicURL = dir, "https://hub.example"
	h, err := hub.New(testhub.FreshStore(t, filepath.Join(dir, "hub.db")), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	h.NotifyClient = &http.Client{Transport: post}
	s := &stopHub{Hub: h}
	caller := func(secret string) auth.Caller {
		c, err := h.Auth.Resolve(ctx, secret)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	var secret string
	if s.operator, secret, _, err = h.EnsureOperator(ctx, "operator"); err != nil {
		t.Fatal(err)
	}
	s.op = caller(secret)
	_, token, err := h.AddPeer(ctx, "session", "b", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, secret, err = h.Auth.Enrol(ctx, token); err != nil {
		t.Fatal(err)
	}
	s.peer = caller(secret)
	routes, err := h.SetNotifyRoutes(ctx, []hub.NotifyRouteSpec{{URL: "https://hooks.example/secret-path", Filter: "all"}})
	if err != nil {
		t.Fatal(err)
	}
	s.route = notifyRoute(routes[0])
	return s
}

// react makes the peer react to a new message of the operator's, which wakes
// the operator. withdraw removes the reaction again.
func (s *stopHub) react(t *testing.T) (deliveryID string, withdraw func()) {
	t.Helper()
	ctx := context.Background()
	raw, err := json.Marshal(holdReq("target", s.peer.PeerID))
	if err != nil {
		t.Fatal(err)
	}
	target, _, err := s.Send(ctx, s.op, raw, "http_send")
	if err != nil {
		t.Fatal(err)
	}
	change := func(op, priority string) *hub.ReactResponse {
		out, err := s.React(ctx, s.peer, envelope.ReactionRequest{MessageID: target.MessageID, Emoji: "✅", Op: op, Priority: priority}, "http_send")
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	return needWake(t, *change("add", "wake")).DeliveryID, func() { change("remove", "") }
}

// stop ends the notifications with 2 s to do it and returns how long it took.
func (s *stopHub) stop() time.Duration {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	s.EndNotifies(ctx)
	return time.Since(start)
}

// neverAnswers holds a notification POST until it is cancelled.
func neverAnswers(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

// A URL that never answers holds a stop only until shortly before its
// deadline, and a notification that comes after the stop is refused. Both are
// logged.
func TestEndNotifiesCutsOffHangingRoute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		posts := 0
		s := newStopHub(t, func(r *http.Request) (*http.Response, error) {
			posts++
			return neverAnswers(r)
		})
		logs := captureNotifyLog(t)
		s.Notify(context.Background(), alertEvent(0), hub.NotifyDeadLetters)
		synctest.Wait()
		if took := s.stop(); took != 1500*time.Millisecond {
			t.Errorf("the stop took %v, want 1.5s: 0.5s of its 2s is kept for the database", took)
		}
		wantNotSentLine(t, logs, "not delivered before the hub stopped", s.route, "receipt", "e1.1")

		s.Notify(context.Background(), alertEvent(1), hub.NotifyDeadLetters)
		s.WaitNotifies()
		if posts != 1 {
			t.Errorf("%d notifications were sent, want none after the stop", posts-1)
		}
		wantNotSentLine(t, logs, "the hub is stopping", s.route, "receipt", "e1.2")
	})
}

// A reaction notification cut off by the stop still releases its claim on the
// delivery, so a wake withdrawn meanwhile is settled before the hub exits.
func TestEndNotifiesReleasesReactionClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newStopHub(t, neverAnswers)
		id, withdraw := s.react(t)
		synctest.Wait()
		withdraw()
		s.stop()
		var state string
		var claims int
		if err := s.DB.QueryRow(`SELECT state, dispatching FROM deliveries WHERE dly_id=?`, id).Scan(&state, &claims); err != nil {
			t.Fatal(err)
		}
		if state != "superseded" || claims != 0 {
			t.Errorf("withdrawn wake is %s with %d claims after the stop, want superseded with none", state, claims)
		}
	})
}

// Reaction notifications that a stop cuts off release their claims together. A
// commit each, for the 32 that each route can have in flight, would hold the stop
// up for seconds.
func TestEndNotifiesReleasesClaimsTogether(t *testing.T) {
	const reactions, routes = 24, 2
	f := newRX(t)
	f.env.SetLimits(f.env.OperatorPeer, 10000, 10000)
	f.env.SetLimits(f.b, 10000, 10000)
	url, arrived, _ := hangingReceiver(t)
	putNotify(t, f.env, map[string]string{"url": url + "/1", "filter": "wake"}, map[string]string{"url": url + "/2", "filter": "wake"})
	for i := range reactions { // a thread each: a newer wake in a thread withdraws the last
		target := mustSend(t, f.env, f.env.OperatorSecret, holdReq("operator-"+strconv.Itoa(i), f.b))
		needWake(t, rx(t, f.env, f.bs, target.MessageID, "✅", "add", "wake"))
	}
	waitNotified(t, "the URL", arrived, reactions*routes)

	fault := t1HubInterpose(t, f.env, "", "")
	fault.onReleaseCommit = func() { // a slow first commit: the rest have time to queue up
		released := func() int {
			fault.mu.Lock()
			defer fault.mu.Unlock()
			return fault.releases
		}
		for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
			if released()+f.env.Hub.OutcomesWaiting() == reactions*routes {
				return
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	f.env.Hub.EndNotifies(ctx)
	if fault.releases != reactions*routes || fault.releaseCommits > 2 {
		t.Errorf("%d claims were released in %d commits, want %d in 2 at most", fault.releases, fault.releaseCommits, reactions*routes)
	}
	if n := count(t, f.env, `SELECT sum(dispatching) FROM deliveries`); n != 0 {
		t.Errorf("%d claims are left after the stop", n)
	}
}

// A reaction notification records its result in the database. A stop must not
// wait there for a held write lock (5 s busy timeout) past its own deadline.
// This runs in real time: SQLite's wait for a lock does not use synctest's clock.
func TestEndNotifiesDoesNotWaitForTheDatabase(t *testing.T) {
	f := newRX(t)
	target := mustSend(t, f.env, f.env.OperatorSecret, holdReq("operator", f.b))
	url, arrived, release := hangingReceiver(t)
	putNotify(t, f.env, map[string]string{"url": url, "filter": "wake"})
	needWake(t, rx(t, f.env, f.bs, target.MessageID, "✅", "add", "wake"))
	waitNotified(t, "the URL", arrived, 1)
	lock, err := f.env.Hub.DB.BeginTx(context.Background(), nil) // the DSN makes this take the write lock
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	release()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	f.env.Hub.EndNotifies(ctx)
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("the stop took %v while the database was locked", took)
	}
}
