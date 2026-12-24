package hub_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
	var logs t1HubLog
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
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
	var logs t1HubLog
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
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
