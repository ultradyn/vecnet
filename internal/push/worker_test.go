package push_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/eventlog"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/push"
	"github.com/XertroV/vecnet/internal/testhub"
	"github.com/XertroV/vecnet/internal/webhook"
)

// hit is one request a receiver got.
type hit struct {
	Header http.Header
	Body   []byte
}

// reply is a scripted receiver answer.
type reply struct {
	Status int
	Header map[string]string
	Body   string
}

// receiver is an httptest push receiver. It answers verification
// challenges (echoing them unless wrongChallenge is set) and records every
// other request, answering it with respond (200 when nil).
type receiver struct {
	srv *httptest.Server

	mu             sync.Mutex
	hits           []hit
	verifications  []hit
	wrongChallenge bool
	verifyStatus   int                      // non-zero: answer challenges with this status
	respond        func(n int, h hit) reply // n: 0-based index of the push
}

func newReceiver(t *testing.T, respond func(n int, h hit) reply) *receiver {
	t.Helper()
	r := &receiver{respond: respond}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		h := hit{Header: req.Header.Clone(), Body: body}
		var probe struct {
			Type      string `json:"type"`
			Challenge string `json:"challenge"`
		}
		if json.Unmarshal(body, &probe) == nil && probe.Type == "verification" {
			r.mu.Lock()
			r.verifications = append(r.verifications, h)
			wrong, status := r.wrongChallenge, r.verifyStatus
			r.mu.Unlock()
			if status != 0 {
				w.WriteHeader(status)
				return
			}
			c := probe.Challenge
			if wrong {
				c = "not-" + c
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]string{"challenge": c})
			return
		}
		r.mu.Lock()
		n := len(r.hits)
		r.hits = append(r.hits, h)
		respond := r.respond
		r.mu.Unlock()
		rep := reply{Status: http.StatusOK}
		if respond != nil {
			rep = respond(n, h)
		}
		for k, v := range rep.Header {
			w.Header().Set(k, v)
		}
		w.WriteHeader(rep.Status)
		io.WriteString(w, rep.Body)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *receiver) Hits() []hit {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]hit(nil), r.hits...)
}

func (r *receiver) Verifications() []hit {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]hit(nil), r.verifications...)
}

// dropped ends the connection without an answer. A closed server is no network
// error to rely on: another test's server can get its port.
func dropped(int, hit) reply { panic(http.ErrAbortHandler) }

// always answers every push with status.
func always(status int) func(int, hit) reply {
	return func(int, hit) reply { return reply{Status: status} }
}

// fixture is a hub with peers A (sender) and B (recipient) and a worker on
// the hub's fake clock.
type fixture struct {
	env        *testhub.Env
	a, aSec    string
	b, bSec    string
	w          *push.Worker
	rcv        *receiver
	route      string
	whsec      string
	ctx        context.Context
	t          *testing.T
	sendSerial int
}

// setup starts a hub; when respond is non-nil it also gives B a verified
// route to a receiver answering with respond.
func setup(t *testing.T, respond func(int, hit) reply) *fixture {
	t.Helper()
	env := testhub.Start(t)
	f := &fixture{env: env, ctx: context.Background(), t: t}
	f.a, f.aSec = env.NewPeer("grokbot", "a")
	f.b, f.bSec = env.NewPeer("session", "b")
	env.SetLimits(f.a, 10000, 10000)
	f.w = &push.Worker{Hub: env.Hub, Now: env.Now.Now}
	if respond != nil {
		f.addRoute(respond)
	}
	return f
}

// addRoute gives B a route to a fresh receiver and verifies it.
func (f *fixture) addRoute(respond func(int, hit) reply) {
	f.t.Helper()
	f.rcv = newReceiver(f.t, respond)
	var err error
	f.route, f.whsec, err = f.env.Hub.AddRoute(f.ctx, "peer", f.b, f.rcv.srv.URL)
	if err != nil {
		f.t.Fatalf("AddRoute: %v", err)
	}
	if !strings.HasPrefix(f.whsec, "whsec_") {
		f.t.Fatalf("AddRoute whsec = %q, want a whsec_ secret", f.whsec)
	}
	if err := f.w.Verify(f.ctx, f.route); err != nil {
		f.t.Fatalf("Verify: %v", err)
	}
}

// send posts a SendRequest as secret and returns the 202 response.
func (f *fixture) send(secret string, body map[string]any) hub.SendResponse {
	f.t.Helper()
	resp, raw := f.env.Do(secret, "POST", "/v1/messages", body)
	if resp.StatusCode != http.StatusAccepted {
		f.t.Fatalf("POST /v1/messages = %d; %s", resp.StatusCode, raw)
	}
	var sr hub.SendResponse
	if err := json.Unmarshal(raw, &sr); err != nil {
		f.t.Fatalf("decode send response: %v; %s", err, raw)
	}
	return sr
}

// msg is a fresh SendRequest from A to B with priority.
func (f *fixture) msg(priority string) map[string]any {
	f.sendSerial++
	return map[string]any{
		"idempotency_key": fmt.Sprintf("k-%d", f.sendSerial),
		"priority":        priority,
		"recipients":      []string{f.b},
		"content":         map[string]any{"text": fmt.Sprintf("hello %d", f.sendSerial)},
	}
}

// step runs one synchronous worker step and returns how many pushes it made.
func (f *fixture) step() int {
	f.t.Helper()
	n, err := f.w.Step(f.ctx)
	if err != nil {
		f.t.Fatalf("Step: %v", err)
	}
	return n
}

type dlyRow struct {
	State        string
	Attempt      int
	AttemptsLeft int
	Next         *string
	Held         int
	LastStatus   *int
}

func (f *fixture) row(dly string) dlyRow {
	f.t.Helper()
	var r dlyRow
	if err := f.env.Hub.DB.QueryRow(
		`SELECT state, attempt, attempts_left, next_attempt_at, held, last_status FROM deliveries WHERE dly_id = ?`, dly).
		Scan(&r.State, &r.Attempt, &r.AttemptsLeft, &r.Next, &r.Held, &r.LastStatus); err != nil {
		f.t.Fatalf("delivery %s: %v", dly, err)
	}
	return r
}

// untilNext is how long from the fake now until dly's next_attempt_at.
func (f *fixture) untilNext(dly string) time.Duration {
	f.t.Helper()
	r := f.row(dly)
	if r.Next == nil {
		f.t.Fatalf("delivery %s has no next_attempt_at (state %s)", dly, r.State)
	}
	at, err := envelope.ParseTime(*r.Next)
	if err != nil {
		f.t.Fatal(err)
	}
	return at.Sub(f.env.Now.Now())
}

func (f *fixture) counter(name string) int {
	f.t.Helper()
	var n int
	if err := f.env.Hub.DB.QueryRow(`SELECT coalesce((SELECT value FROM counters WHERE name = ?), 0)`, name).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *fixture) reachability(peer string) string {
	f.t.Helper()
	var r string
	if err := f.env.Hub.DB.QueryRow(`SELECT reachability FROM peers WHERE peer_id = ?`, peer).Scan(&r); err != nil {
		f.t.Fatal(err)
	}
	return r
}

// events returns peer's log events of type typ.
func (f *fixture) events(peer, typ string) []envelope.Event {
	f.t.Helper()
	evs, err := f.env.Hub.Log.Read(f.ctx, []string{peer}, eventlog.Cursor{Epoch: f.env.Hub.Log.Epoch()}, 0)
	if err != nil {
		f.t.Fatal(err)
	}
	var out []envelope.Event
	for _, ev := range evs {
		if ev.Type == typ {
			out = append(out, ev)
		}
	}
	return out
}

// receiptsFor returns the receipts in peer's log for dly.
func (f *fixture) receiptsFor(peer, dly string) []envelope.Receipt {
	f.t.Helper()
	var out []envelope.Receipt
	for _, ev := range f.events(peer, "receipt") {
		if err := envelope.Validate("receipt", ev.Data); err != nil {
			f.t.Fatalf("receipt Event is not schema-valid: %v; %s", err, ev.Data)
		}
		var r envelope.Receipt
		if err := json.Unmarshal(ev.Data, &r); err != nil {
			f.t.Fatal(err)
		}
		if r.DeliveryID == dly {
			out = append(out, r)
		}
	}
	return out
}

// eventData returns the data bytes of the delivery Event for dly in peer's log.
func (f *fixture) eventData(peer, dly string) []byte {
	f.t.Helper()
	for _, ev := range f.events(peer, "delivery") {
		var d struct {
			DeliveryID string `json:"delivery_id"`
		}
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			f.t.Fatal(err)
		}
		if d.DeliveryID == dly {
			return ev.Data
		}
	}
	f.t.Fatalf("no delivery Event for %s in %s's log", dly, peer)
	return nil
}

// verifyHit checks h's signature against keys at the fake now.
func (f *fixture) verifyHit(h hit, keys ...string) {
	f.t.Helper()
	if err := webhook.Verify(keys, h.Header.Get("webhook-id"), h.Header.Get("webhook-timestamp"),
		h.Header.Get("webhook-signature"), h.Body, f.env.Now.Now()); err != nil {
		f.t.Fatalf("push signature does not verify: %v (headers %v)", err, h.Header)
	}
}

func TestPushHappyPath(t *testing.T) {
	f := setup(t, nil)
	f.addRoute(always(http.StatusOK))
	sr := f.send(f.aSec, f.msg("wake"))
	dly := sr.Deliveries[0].DeliveryID

	if n := f.step(); n != 1 {
		t.Fatalf("Step pushed %d, want 1", n)
	}
	hits := f.rcv.Hits()
	if len(hits) != 1 {
		t.Fatalf("receiver got %d pushes, want 1", len(hits))
	}
	h := hits[0]
	if got := h.Header.Get("webhook-id"); got != dly {
		t.Fatalf("webhook-id = %q, want delivery_id %q", got, dly)
	}
	f.verifyHit(h, f.whsec)
	if got := h.Header.Get("X-Vecnet-Attempt"); got != "1" {
		t.Fatalf("X-Vecnet-Attempt = %q, want 1", got)
	}
	if ct := h.Header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	if ts, err := strconv.ParseInt(h.Header.Get("webhook-timestamp"), 10, 64); err != nil || ts != f.env.Now.Now().Unix() {
		t.Fatalf("webhook-timestamp = %q, want the hub clock %d", h.Header.Get("webhook-timestamp"), f.env.Now.Now().Unix())
	}
	if err := envelope.Validate("delivery", h.Body); err != nil {
		t.Fatalf("pushed body is not a schema-valid delivery: %v; %s", err, h.Body)
	}
	if want := f.eventData(f.b, dly); !bytes.Equal(h.Body, want) {
		t.Fatalf("pushed body differs from the delivery Event data:\n got %s\nwant %s", h.Body, want)
	}
	if r := f.row(dly); r.State != "accepted" || r.Attempt != 1 {
		t.Fatalf("delivery = %+v, want accepted at attempt 1", r)
	}
	rs := f.receiptsFor(f.a, dly)
	if len(rs) != 1 || rs[0].State != "accepted" || rs[0].By != "hub" || rs[0].MessageID != sr.MessageID || rs[0].ThreadID != sr.ThreadID {
		t.Fatalf("A's receipts for %s = %+v, want one accepted by hub", dly, rs)
	}
	if r := f.reachability(f.b); r != "reachable" {
		t.Fatalf("B reachability = %q, want reachable", r)
	}
	// Accepted is final for the push worker.
	f.env.Now.Advance(time.Hour)
	if n := f.step(); n != 0 || len(f.rcv.Hits()) != 1 {
		t.Fatalf("an accepted delivery was pushed again (%d, %d hits)", n, len(f.rcv.Hits()))
	}
}

// A route added after sends picks up the queued deliveries (core-hub plan
// self-review); an unverified route is not live yet (PROTOCOL §3.2); a hold
// delivery is never pushed.
func TestRouteAddedLaterPicksUpQueued(t *testing.T) {
	f := setup(t, nil)
	sr := f.send(f.aSec, f.msg("wake"))
	dly := sr.Deliveries[0].DeliveryID
	hold := f.send(f.aSec, f.msg("hold")).Deliveries[0].DeliveryID
	if n := f.step(); n != 0 {
		t.Fatalf("Step pushed %d for a peer without a route, want 0", n)
	}
	if r := f.row(dly); r.State != "queued" || r.Attempt != 0 {
		t.Fatalf("pull-only delivery = %+v, want queued at attempt 0", r)
	}

	rcv := newReceiver(t, always(http.StatusOK))
	route, whsec, err := f.env.Hub.AddRoute(f.ctx, "peer", f.b, rcv.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if n := f.step(); n != 0 || len(rcv.Hits()) != 0 {
		t.Fatalf("an unverified route was pushed to (%d)", n)
	}
	if err := f.w.Verify(f.ctx, route); err != nil {
		t.Fatal(err)
	}
	if n := f.step(); n != 1 {
		t.Fatalf("Step after the route was verified pushed %d, want 1", n)
	}
	hits := rcv.Hits()
	if len(hits) != 1 || hits[0].Header.Get("webhook-id") != dly {
		t.Fatalf("receiver hits = %d, want the queued delivery %s", len(hits), dly)
	}
	f.verifyHit(hits[0], whsec)
	if r := f.row(dly); r.State != "accepted" {
		t.Fatalf("delivery = %+v, want accepted", r)
	}
	if r := f.row(hold); r.State != "queued" || r.Attempt != 0 {
		t.Fatalf("hold delivery = %+v, want queued and never pushed", r)
	}
}

func TestRetryThenDeadLetter(t *testing.T) {
	f := setup(t, always(http.StatusServiceUnavailable))
	sr := f.send(f.aSec, f.msg("wake"))
	dly := sr.Deliveries[0].DeliveryID

	var bodies [][]byte
	var stamps, sigs []string
	for n := 1; n <= hub.PushAttempts; n++ {
		if got := f.step(); got != 1 {
			t.Fatalf("attempt %d: Step pushed %d, want 1", n, got)
		}
		hits := f.rcv.Hits()
		if len(hits) != n {
			t.Fatalf("attempt %d: receiver has %d pushes", n, len(hits))
		}
		h := hits[n-1]
		if got := h.Header.Get("X-Vecnet-Attempt"); got != strconv.Itoa(n) {
			t.Fatalf("attempt %d: X-Vecnet-Attempt = %q", n, got)
		}
		if got := h.Header.Get("webhook-id"); got != dly {
			t.Fatalf("attempt %d: webhook-id = %q, want %q", n, got, dly)
		}
		f.verifyHit(h, f.whsec)
		bodies = append(bodies, h.Body)
		stamps = append(stamps, h.Header.Get("webhook-timestamp"))
		sigs = append(sigs, h.Header.Get("webhook-signature"))

		r := f.row(dly)
		if n == hub.PushAttempts {
			if r.State != "dead_letter" || r.AttemptsLeft != 0 {
				t.Fatalf("after %d attempts: %+v, want dead_letter with no attempts left", n, r)
			}
			break
		}
		if r.State != "queued" || r.Attempt != n || r.AttemptsLeft != hub.PushAttempts-n || r.LastStatus == nil || *r.LastStatus != 503 {
			t.Fatalf("after attempt %d: %+v, want queued, attempt %d, %d left, last 503", n, r, n, hub.PushAttempts-n)
		}
		base := min(time.Hour, time.Duration(1<<n)*time.Second)
		wait := f.untilNext(dly)
		if wait < base || wait > base+base/10 {
			t.Fatalf("after attempt %d: next attempt in %v, want within [%v, %v]", n, wait, base, base+base/10)
		}
		// Not due yet: nothing is pushed.
		f.env.Now.Advance(wait - time.Millisecond)
		if got := f.step(); got != 0 {
			t.Fatalf("after attempt %d: Step before next_attempt_at pushed %d", n, got)
		}
		f.env.Now.Advance(time.Millisecond)
	}
	for i := 1; i < len(bodies); i++ {
		if !bytes.Equal(bodies[i], bodies[0]) {
			t.Fatalf("attempt %d body differs from attempt 1", i+1)
		}
		if stamps[i] == stamps[i-1] || sigs[i] == sigs[i-1] {
			t.Fatalf("attempt %d reused the timestamp/signature of attempt %d", i+1, i)
		}
	}
	rs := f.receiptsFor(f.a, dly)
	if len(rs) != 1 || rs[0].State != "dead_letter" || rs[0].By != "hub" {
		t.Fatalf("A's receipts = %+v, want one dead_letter by hub", rs)
	}
	if got := f.counter("dead_letters"); got != 1 {
		t.Fatalf("dead_letters counter = %d, want 1", got)
	}
	if r := f.reachability(f.b); r != "unreachable" {
		t.Fatalf("B reachability = %q, want unreachable", r)
	}
	f.env.Now.Advance(2 * time.Hour)
	if got := f.step(); got != 0 || len(f.rcv.Hits()) != hub.PushAttempts {
		t.Fatalf("a dead letter was pushed again")
	}
}

func TestTerminalStatuses(t *testing.T) {
	t.Run("404 dead letters after one attempt", func(t *testing.T) {
		f := setup(t, always(http.StatusNotFound))
		dly := f.send(f.aSec, f.msg("wake")).Deliveries[0].DeliveryID
		if n := f.step(); n != 1 {
			t.Fatalf("Step pushed %d, want 1", n)
		}
		if r := f.row(dly); r.State != "dead_letter" || r.Attempt != 1 || r.LastStatus == nil || *r.LastStatus != 404 {
			t.Fatalf("delivery = %+v, want dead_letter at attempt 1, last 404", r)
		}
		if rs := f.receiptsFor(f.a, dly); len(rs) != 1 || rs[0].State != "dead_letter" || rs[0].By != "hub" {
			t.Fatalf("A's receipts = %+v, want one dead_letter by hub", rs)
		}
		if got := f.counter("dead_letters"); got != 1 {
			t.Fatalf("dead_letters = %d, want 1", got)
		}
		if r := f.reachability(f.b); r != "unreachable" {
			t.Fatalf("B reachability = %q, want unreachable", r)
		}
		f.env.Now.Advance(2 * time.Hour)
		if n := f.step(); n != 0 || len(f.rcv.Hits()) != 1 {
			t.Fatalf("404 was retried (%d, %d hits)", n, len(f.rcv.Hits()))
		}
	})
	t.Run("410 and 413 dead letter", func(t *testing.T) {
		for _, status := range []int{http.StatusGone, http.StatusRequestEntityTooLarge, http.StatusBadRequest} {
			f := setup(t, always(status))
			dly := f.send(f.aSec, f.msg("wake")).Deliveries[0].DeliveryID
			f.step()
			if r := f.row(dly); r.State != "dead_letter" || r.Attempt != 1 {
				t.Fatalf("%d: delivery = %+v, want dead_letter at attempt 1", status, r)
			}
		}
	})
	t.Run("409 fails, never retried, counted", func(t *testing.T) {
		f := setup(t, always(http.StatusConflict))
		dly := f.send(f.aSec, f.msg("wake")).Deliveries[0].DeliveryID
		if n := f.step(); n != 1 {
			t.Fatalf("Step pushed %d, want 1", n)
		}
		if r := f.row(dly); r.State != "failed" || r.Attempt != 1 {
			t.Fatalf("delivery = %+v, want failed at attempt 1", r)
		}
		if got := f.counter("push_conflicts"); got != 1 {
			t.Fatalf("push_conflicts = %d, want 1", got)
		}
		if got := f.counter("dead_letters"); got != 0 {
			t.Fatalf("dead_letters = %d, want 0 for a conflict", got)
		}
		var audits int
		if err := f.env.Hub.DB.QueryRow(`SELECT count(*) FROM audit WHERE action = 'push_conflict' AND target_ids LIKE ?`,
			"%"+dly+"%").Scan(&audits); err != nil || audits != 1 {
			t.Fatalf("push_conflict audit rows = %d, %v; want 1", audits, err)
		}
		if rs := f.receiptsFor(f.a, dly); len(rs) != 1 || rs[0].State != "failed" || rs[0].By != "hub" {
			t.Fatalf("A's receipts = %+v, want one failed by hub", rs)
		}
		for range 3 {
			f.env.Now.Advance(2 * time.Hour)
			if n := f.step(); n != 0 {
				t.Fatalf("a 409 was retried")
			}
		}
		if len(f.rcv.Hits()) != 1 {
			t.Fatalf("receiver got %d pushes, want 1", len(f.rcv.Hits()))
		}
	})
	t.Run("302 is not followed and dead letters", func(t *testing.T) {
		var mu sync.Mutex
		elsewhere := 0
		other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			elsewhere++
			mu.Unlock()
		}))
		t.Cleanup(other.Close)
		f := setup(t, func(int, hit) reply {
			return reply{Status: http.StatusFound, Header: map[string]string{"Location": other.URL + "/x"}}
		})
		dly := f.send(f.aSec, f.msg("wake")).Deliveries[0].DeliveryID
		f.step()
		mu.Lock()
		n := elsewhere
		mu.Unlock()
		if n != 0 {
			t.Fatalf("the redirect was followed (%d requests elsewhere)", n)
		}
		if r := f.row(dly); r.State != "dead_letter" || r.LastStatus == nil || *r.LastStatus != 302 {
			t.Fatalf("delivery = %+v, want dead_letter, last 302", r)
		}
		f.env.Now.Advance(2 * time.Hour)
		if f.step() != 0 {
			t.Fatalf("a 302 was retried")
		}
	})
}

func TestRetryAfterHonoured(t *testing.T) {
	var date string
	script := []reply{
		{Status: 429, Header: map[string]string{"Retry-After": "120"}},
		{Status: 429, Header: map[string]string{"Retry-After": "99999"}},
		{Status: 503, Header: map[string]string{"Retry-After": "garbage"}},
		{Status: 503}, // Retry-After: HTTP-date, set below
		{Status: 200},
	}
	f := setup(t, func(n int, h hit) reply {
		r := script[min(n, len(script)-1)]
		if n == 3 {
			r.Header = map[string]string{"Retry-After": date}
		}
		return r
	})
	dly := f.send(f.aSec, f.msg("wake")).Deliveries[0].DeliveryID
	within := func(label string, base time.Duration) {
		t.Helper()
		got := f.untilNext(dly)
		if got < base || got > base+base/10 {
			t.Fatalf("%s: next attempt in %v, want within [%v, %v]", label, got, base, base+base/10)
		}
		f.env.Now.Advance(got)
	}
	f.step()
	within("Retry-After: 120", 120*time.Second)
	f.step()
	within("Retry-After: 99999", time.Hour)
	f.step()
	within("Retry-After: garbage", 8*time.Second) // computed: 2^3 s
	// An HTTP-date has whole seconds, so the clock must too, or the date falls
	// up to 1 s short of 300 s and only the jitter hides it.
	now := f.env.Now.Now()
	f.env.Now.Advance(now.Truncate(time.Second).Add(time.Second).Sub(now))
	date = f.env.Now.Now().Add(300 * time.Second).UTC().Format(http.TimeFormat)
	f.step()
	within("Retry-After: HTTP-date", 300*time.Second)
	f.step()
	if r := f.row(dly); r.State != "accepted" || r.Attempt != 5 {
		t.Fatalf("delivery = %+v, want accepted at attempt 5", r)
	}
}

func TestSerialisationPerPeerThread(t *testing.T) {
	var mu sync.Mutex
	var first string
	seen := map[string]int{}
	f := setup(t, func(n int, h hit) reply {
		mu.Lock()
		defer mu.Unlock()
		id := h.Header.Get("webhook-id")
		seen[id]++
		if id == first && seen[id] == 1 {
			return reply{Status: http.StatusServiceUnavailable}
		}
		return reply{Status: http.StatusOK}
	})
	s1 := f.send(f.aSec, f.msg("wake"))
	r2 := f.msg("wake")
	delete(r2, "recipients")
	r2["thread_id"] = s1.ThreadID
	s2 := f.send(f.aSec, r2)
	s3 := f.send(f.aSec, f.msg("wake")) // a new thread
	if s2.ThreadID != s1.ThreadID || s3.ThreadID == s1.ThreadID {
		t.Fatalf("threads: %s %s %s", s1.ThreadID, s2.ThreadID, s3.ThreadID)
	}
	d1, d2, d3 := s1.Deliveries[0].DeliveryID, s2.Deliveries[0].DeliveryID, s3.Deliveries[0].DeliveryID
	mu.Lock()
	first = d1
	mu.Unlock()

	ids := func() []string {
		var out []string
		for _, h := range f.rcv.Hits() {
			out = append(out, h.Header.Get("webhook-id"))
		}
		return out
	}
	if n := f.step(); n != 2 {
		t.Fatalf("first Step pushed %d, want 2 (one per thread)", n)
	}
	got := ids()
	if len(got) != 2 || !((got[0] == d1 && got[1] == d3) || (got[0] == d3 && got[1] == d1)) {
		t.Fatalf("first pushes = %v, want %s and %s (not %s)", got, d1, d3, d2)
	}
	if r := f.row(d2); r.State != "queued" || r.Attempt != 0 {
		t.Fatalf("second delivery in the thread = %+v, want queued at attempt 0", r)
	}
	if r := f.row(d3); r.State != "accepted" {
		t.Fatalf("other thread's delivery = %+v, want accepted", r)
	}
	// d1 is pending a retry: d2 stays blocked behind it.
	if n := f.step(); n != 0 {
		t.Fatalf("Step while %s awaits retry pushed %d, want 0", d1, n)
	}
	f.env.Now.Advance(f.untilNext(d1))
	if n := f.step(); n != 1 {
		t.Fatalf("retry Step pushed %d, want 1", n)
	}
	if got := ids(); len(got) != 3 || got[2] != d1 {
		t.Fatalf("pushes = %v, want %s retried third", got, d1)
	}
	if n := f.step(); n != 1 {
		t.Fatalf("Step after %s was accepted pushed %d, want 1", d1, n)
	}
	if got := ids(); len(got) != 4 || got[3] != d2 {
		t.Fatalf("pushes = %v, want %s last", got, d2)
	}
	if r := f.row(d2); r.State != "accepted" {
		t.Fatalf("second delivery = %+v, want accepted", r)
	}
}

func TestWakeIdleGating(t *testing.T) {
	f := setup(t, always(http.StatusOK))
	presence := func(state string) {
		t.Helper()
		resp, raw := f.env.Do(f.bSec, "POST", "/v1/presence",
			map[string]any{"state": state, "at": envelope.FormatTime(f.env.Now.Now())})
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("POST /v1/presence %s = %d; %s", state, resp.StatusCode, raw)
		}
	}

	// No presence yet is unknown, which counts as idle: pushed at once.
	d0 := f.send(f.aSec, f.msg("wake_idle")).Deliveries[0].DeliveryID
	if r := f.row(d0); r.Held != 0 {
		t.Fatalf("wake_idle to an unknown-presence peer held: %+v", r)
	}
	if n := f.step(); n != 1 {
		t.Fatalf("Step pushed %d, want 1", n)
	}

	presence("working")
	d1 := f.send(f.aSec, f.msg("wake_idle")).Deliveries[0].DeliveryID
	if r := f.row(d1); r.Held != 1 || r.State != "queued" {
		t.Fatalf("wake_idle to a working peer = %+v, want held", r)
	}
	if n := f.step(); n != 0 || len(f.rcv.Hits()) != 1 {
		t.Fatalf("a held delivery was pushed")
	}
	presence("idle")
	if r := f.row(d1); r.Held != 0 {
		t.Fatalf("after idle the delivery is still held: %+v", r)
	}
	if n := f.step(); n != 1 {
		t.Fatalf("Step after idle pushed %d, want 1", n)
	}
	hits := f.rcv.Hits()
	if len(hits) != 2 || hits[1].Header.Get("webhook-id") != d1 {
		t.Fatalf("pushes = %d, want the released delivery %s", len(hits), d1)
	}
	if n := f.step(); n != 0 {
		t.Fatalf("the released delivery was pushed twice")
	}

	// hold: never pushed, visible on B's long-poll.
	d2 := f.send(f.aSec, f.msg("hold")).Deliveries[0].DeliveryID
	presence("idle")
	f.env.Now.Advance(time.Hour)
	if n := f.step(); n != 0 || len(f.rcv.Hits()) != 2 {
		t.Fatalf("a hold delivery was pushed")
	}
	resp, raw := f.env.Do(f.bSec, "GET", fmt.Sprintf("/v1/events?after=e%d.0&wait=0", f.env.Hub.Log.Epoch()), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("long-poll = %d; %s", resp.StatusCode, raw)
	}
	var poll struct {
		Events []envelope.Event `json:"events"`
	}
	if err := json.Unmarshal(raw, &poll); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ev := range poll.Events {
		if ev.Type == "delivery" && strings.Contains(string(ev.Data), d2) {
			found = true
		}
	}
	if !found {
		t.Fatalf("hold delivery %s not on B's long-poll: %s", d2, raw)
	}
}

func TestExpiry(t *testing.T) {
	f := setup(t, nil)
	m := f.msg("hold")
	m["expires_at"] = envelope.FormatTime(f.env.Now.Now().Add(time.Hour))
	sr := f.send(f.aSec, m)
	dly := sr.Deliveries[0].DeliveryID

	if n, err := f.env.Hub.ExpireDeliveries(f.ctx, f.env.Now.Now()); err != nil || n != 0 {
		t.Fatalf("ExpireDeliveries before expiry = %d, %v; want 0", n, err)
	}
	f.env.Now.Advance(2 * time.Hour)
	n, err := f.env.Hub.ExpireDeliveries(f.ctx, f.env.Now.Now())
	if err != nil || n != 1 {
		t.Fatalf("ExpireDeliveries = %d, %v; want 1", n, err)
	}
	if r := f.row(dly); r.State != "expired" {
		t.Fatalf("delivery = %+v, want expired", r)
	}
	rs := f.receiptsFor(f.a, dly)
	if len(rs) != 1 || rs[0].State != "expired" || rs[0].By != "hub" {
		t.Fatalf("A's receipts = %+v, want one expired by hub", rs)
	}
	if n, err := f.env.Hub.ExpireDeliveries(f.ctx, f.env.Now.Now()); err != nil || n != 0 {
		t.Fatalf("second ExpireDeliveries = %d, %v; want 0", n, err)
	}

	// B acks past the entry: the expired delivery stays expired.
	evs := f.events(f.b, "delivery")
	resp, raw := f.env.Do(f.bSec, "POST", "/v1/ack", map[string]string{"cursor": evs[len(evs)-1].Cursor})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("ack = %d; %s", resp.StatusCode, raw)
	}
	if r := f.row(dly); r.State != "expired" {
		t.Fatalf("delivery after ack = %+v, want expired", r)
	}
	if rs := f.receiptsFor(f.a, dly); len(rs) != 1 {
		t.Fatalf("A's receipts after ack = %+v, want only the expired one", rs)
	}
}

// A routed wake delivery past its expires_at is not pushed.
func TestExpiredNotPushed(t *testing.T) {
	f := setup(t, always(http.StatusOK))
	m := f.msg("wake")
	m["expires_at"] = envelope.FormatTime(f.env.Now.Now().Add(time.Minute))
	dly := f.send(f.aSec, m).Deliveries[0].DeliveryID
	f.env.Now.Advance(2 * time.Minute)
	if n := f.step(); n != 0 || len(f.rcv.Hits()) != 0 {
		t.Fatalf("an expired delivery was pushed")
	}
	if n, err := f.env.Hub.ExpireDeliveries(f.ctx, f.env.Now.Now()); err != nil || n != 1 {
		t.Fatalf("ExpireDeliveries = %d, %v; want 1", n, err)
	}
	if r := f.row(dly); r.State != "expired" {
		t.Fatalf("delivery = %+v, want expired", r)
	}
}

func TestVerificationChallenge(t *testing.T) {
	f := setup(t, nil)
	routeVerified := func(route string) bool {
		t.Helper()
		var v *string
		if err := f.env.Hub.DB.QueryRow(`SELECT verified_at FROM routes WHERE route_id = ?`, route).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v != nil
	}

	good := newReceiver(t, nil)
	route, whsec, err := f.env.Hub.AddRoute(f.ctx, "peer", f.b, good.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if routeVerified(route) {
		t.Fatalf("a new route is verified before its challenge")
	}
	if err := f.w.Verify(f.ctx, route); err != nil {
		t.Fatalf("Verify with an echoing receiver: %v", err)
	}
	if !routeVerified(route) {
		t.Fatalf("route not verified after an echoed challenge")
	}
	vs := good.Verifications()
	if len(vs) != 1 {
		t.Fatalf("receiver got %d challenges, want 1", len(vs))
	}
	f.verifyHit(vs[0], whsec)
	var body map[string]string
	if err := json.Unmarshal(vs[0].Body, &body); err != nil {
		t.Fatal(err)
	}
	c := body["challenge"]
	if len(body) != 2 || body["type"] != "verification" || len(c) != 43 {
		t.Fatalf("challenge body = %s, want {type: verification, challenge: 43 chars}", vs[0].Body)
	}
	if _, err := base64.RawURLEncoding.DecodeString(c); err != nil {
		t.Fatalf("challenge %q is not base64url: %v", c, err)
	}

	bad := newReceiver(t, nil)
	bad.mu.Lock()
	bad.wrongChallenge = true
	bad.mu.Unlock()
	route2, _, err := f.env.Hub.AddRoute(f.ctx, "peer", f.a, bad.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.w.Verify(f.ctx, route2); err == nil {
		t.Fatalf("Verify with a wrong echo succeeded")
	}
	if routeVerified(route2) {
		t.Fatalf("route verified after a wrong echo")
	}

	failing := newReceiver(t, nil)
	failing.mu.Lock()
	failing.verifyStatus = http.StatusInternalServerError
	failing.mu.Unlock()
	prn, _ := f.env.NewPrincipal("p")
	route3, _, err := f.env.Hub.AddRoute(f.ctx, "principal", prn, failing.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.w.Verify(f.ctx, route3); err == nil || routeVerified(route3) {
		t.Fatalf("Verify against a 500 = %v, verified %v; want an error and not verified", err, routeVerified(route3))
	}
}

// Rotation keeps the old key for 24 h and pushes carry both signatures
// (PROTOCOL §3.5).
func TestRouteRotationOverlap(t *testing.T) {
	f := setup(t, always(http.StatusOK))
	newSec, err := f.env.Hub.RotateRoute(f.ctx, f.route)
	if err != nil {
		t.Fatal(err)
	}
	if newSec == f.whsec || !strings.HasPrefix(newSec, "whsec_") {
		t.Fatalf("RotateRoute = %q", newSec)
	}
	keys, err := f.env.Hub.RouteKeys(f.ctx, f.route, f.env.Now.Now())
	if err != nil || len(keys) != 2 {
		t.Fatalf("RouteKeys during overlap = %v, %v; want 2", keys, err)
	}
	f.send(f.aSec, f.msg("wake"))
	f.step()
	h := f.rcv.Hits()[0]
	if n := len(strings.Fields(h.Header.Get("webhook-signature"))); n != 2 {
		t.Fatalf("push during overlap carries %d signatures, want 2", n)
	}
	f.verifyHit(h, f.whsec)
	f.verifyHit(h, newSec)

	f.env.Now.Advance(24*time.Hour + time.Second)
	keys, err = f.env.Hub.RouteKeys(f.ctx, f.route, f.env.Now.Now())
	if err != nil || len(keys) != 1 || keys[0] != newSec {
		t.Fatalf("RouteKeys after 24 h = %v, %v; want only the new key", keys, err)
	}
	f.send(f.aSec, f.msg("wake"))
	f.step()
	h = f.rcv.Hits()[1]
	if n := len(strings.Fields(h.Header.Get("webhook-signature"))); n != 1 {
		t.Fatalf("push after the overlap carries %d signatures, want 1", n)
	}
	f.verifyHit(h, newSec)
	if webhook.Verify([]string{f.whsec}, h.Header.Get("webhook-id"), h.Header.Get("webhook-timestamp"),
		h.Header.Get("webhook-signature"), h.Body, f.env.Now.Now()) == nil {
		t.Fatalf("the retired key still verifies after 24 h")
	}
}

// A principal route serves every peer of the principal, including one
// enrolled after the route was added.
func TestPrincipalRoute(t *testing.T) {
	f := setup(t, nil)
	prn, _ := f.env.NewPrincipal("host")
	ctx := f.ctx
	addPeer := func(name string) string {
		id, tok, err := f.env.Hub.AddPeer(ctx, "pagchat-bot", name, prn)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := f.env.Hub.Auth.Enrol(ctx, tok); err != nil {
			t.Fatal(err)
		}
		return id
	}
	p1 := addPeer("p1")
	rcv := newReceiver(t, nil)
	route, _, err := f.env.Hub.AddRoute(ctx, "principal", prn, rcv.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.w.Verify(ctx, route); err != nil {
		t.Fatal(err)
	}
	p2 := addPeer("p2")
	m := f.msg("wake")
	m["recipients"] = []string{p1, p2}
	f.send(f.aSec, m)
	if n := f.step(); n != 2 {
		t.Fatalf("Step pushed %d, want 2", n)
	}
	got := map[string]bool{}
	for _, h := range rcv.Hits() {
		var d struct {
			Recipient string `json:"recipient"`
		}
		json.Unmarshal(h.Body, &d)
		got[d.Recipient] = true
	}
	if !got[p1] || !got[p2] {
		t.Fatalf("principal route pushes for %v, want %s and %s", got, p1, p2)
	}
}

// Run pushes without explicit steps and stops when its context ends.
func TestWorkerRun(t *testing.T) {
	f := setup(t, always(http.StatusOK))
	f.w.Interval = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(f.ctx)
	done := make(chan error, 1)
	go func() { done <- f.w.Run(ctx) }()
	dly := f.send(f.aSec, f.msg("wake")).Deliveries[0].DeliveryID
	f.w.Kick()
	deadline := time.Now().Add(5 * time.Second)
	for f.row(dly).State != "accepted" {
		if time.Now().After(deadline) {
			t.Fatalf("Run did not push within 5 s: %+v", f.row(dly))
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("Run did not return after cancel")
	}
}

// A hub that restarts while a push waits on its receiver sends it again at once,
// and the rest of the thread follows (PROTOCOL §3.4).
func TestPushCutShortByRestartIsRetriedAtOnce(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	f := setup(t, func(n int, _ hit) reply {
		if n == 0 {
			close(entered)
			<-release
		}
		return reply{Status: http.StatusOK}
	})
	t.Cleanup(func() { close(release) }) // before the receiver's own cleanup waits for it
	s := f.send(f.aSec, f.msg("wake"))
	body := f.msg("wake")
	delete(body, "recipients")
	body["thread_id"] = s.ThreadID
	first, second := s.Deliveries[0].DeliveryID, f.send(f.aSec, body).Deliveries[0].DeliveryID

	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- f.w.Run(ctx) }()
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not push")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not return after cancel")
	}

	restarted, err := hub.New(f.env.Hub.DB, f.env.Hub.Cfg, f.env.Now.Now)
	if err != nil {
		t.Fatal(err)
	}
	f.w = &push.Worker{Hub: restarted, Now: f.env.Now.Now}
	for _, id := range []string{first, second} {
		if n := f.step(); n != 1 || f.row(id).State != "accepted" {
			t.Fatalf("the restarted hub pushed %d deliveries, %s = %+v, want it accepted without a wait", n, id, f.row(id))
		}
	}
	hits := f.rcv.Hits()
	var got []string
	for _, h := range hits {
		got = append(got, h.Header.Get("webhook-id")+" "+h.Header.Get(push.HeaderAttempt))
	}
	if want := []string{first + " 1", first + " 2", second + " 1"}; !slices.Equal(got, want) {
		t.Fatalf("pushes = %v, want %v", got, want)
	}
	if !bytes.Equal(hits[0].Body, hits[1].Body) {
		t.Fatal("the retry changed the body")
	}
	if r := f.row(first); r.AttemptsLeft != hub.PushAttempts {
		t.Fatalf("the restart used up an attempt: %+v", r)
	}
}

// The stop does not wait out the busy timeout (5 s) of a database another
// process keeps locked. The push it cut short stays claimed, so the next start
// neither loses it nor sends it before the claim lapses.
// This runs in real time: SQLite's wait for a lock does not use the fake clock.
func TestStopWithLockedDatabaseKeepsTheClaim(t *testing.T) {
	for name, answered := range map[string]bool{"cut short": false, "just answered": true} {
		t.Run(name, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			open := func() { once.Do(func() { close(release) }) }
			f := setup(t, func(n int, _ hit) reply {
				if n == 0 {
					close(entered)
					<-release
				}
				return reply{Status: http.StatusOK}
			})
			t.Cleanup(open) // before the receiver's own cleanup waits for it
			dly := f.wake()
			ctx, cancel := context.WithCancel(f.ctx)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- f.w.Run(ctx) }()
			select {
			case <-entered:
			case <-time.After(30 * time.Second):
				t.Fatal("Run did not push")
			}
			lock, err := f.env.Hub.DB.BeginTx(f.ctx, nil) // the DSN makes this take the write lock
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Rollback()
			if answered {
				open()
				time.Sleep(200 * time.Millisecond) // the worker is waiting to record the answer
			}
			start := time.Now()
			cancel()
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Fatal("Run did not return after cancel")
			}
			if took := time.Since(start); took > 3500*time.Millisecond {
				t.Errorf("the worker took %v to stop while the database was locked", took)
			}
			if err := lock.Rollback(); err != nil {
				t.Fatal(err)
			}

			restarted, err := hub.New(f.env.Hub.DB, f.env.Hub.Cfg, f.env.Now.Now)
			if err != nil {
				t.Fatal(err)
			}
			f.w = &push.Worker{Hub: restarted, Now: f.env.Now.Now}
			if n := f.step(); n != 0 {
				t.Errorf("the next start pushed %d deliveries while the claim held, want 0", n)
			}
			f.env.Now.Advance(hub.PushLease)
			if n := f.step(); n != 1 || f.row(dly).State != "accepted" {
				t.Errorf("after the claim lapsed %d pushes, delivery %+v; want 1, accepted", n, f.row(dly))
			}
			hits := f.rcv.Hits()
			if len(hits) != 2 || hits[1].Header.Get("webhook-id") != dly || hits[1].Header.Get(push.HeaderAttempt) != "2" {
				t.Errorf("the receiver got %d pushes, want the first and attempt 2", len(hits))
			}
		})
	}
}

// A stop stores the outcome of every push in flight, however many there are and
// however slow the disk: the cut-short ones are due at once after the restart,
// and one the receiver has just accepted is not sent again. Stored one by one,
// 40 of them would take 4 s here, and the stop has 3 s left.
func TestStopStoresEveryOutcome(t *testing.T) {
	const pushes = 40
	for name, want := range map[string]string{"cut short": "queued", "just answered": "accepted"} {
		t.Run(name, func(t *testing.T) {
			var received, answered sync.WaitGroup
			received.Add(pushes)
			answered.Add(pushes)
			release := make(chan struct{})
			var once sync.Once
			open := func() { once.Do(func() { close(release) }) }
			f := setup(t, func(int, hit) reply {
				received.Done()
				<-release
				return reply{Status: http.StatusOK}
			})
			t.Cleanup(open) // before the receiver's own cleanup waits for it
			for range pushes {
				f.wake()
			}
			fault := t1InterposePushSQL(t, f, "")
			transport := http.DefaultTransport.(*http.Transport).Clone()
			t.Cleanup(transport.CloseIdleConnections)
			f.w = &push.Worker{Hub: f.env.Hub, Now: f.env.Now.Now, Interval: 10 * time.Millisecond, // a claim takes 16 at most
				Client: &http.Client{Transport: t1RoundTrip(func(req *http.Request) (*http.Response, error) {
					defer answered.Done()
					return transport.RoundTrip(req)
				})}}
			ctx, cancel := context.WithCancelCause(f.ctx)
			defer cancel(nil)
			done := make(chan error, 1)
			go func() { done <- f.w.Run(ctx) }()
			received.Wait()
			fault.commitDelay.Store(int64(100 * time.Millisecond))
			if want == "accepted" {
				open()
				answered.Wait()
			}
			by := time.Now().Add(3 * time.Second)
			cancel(hub.StopCause{By: by})
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Fatal("Run did not return after cancel")
			}
			if late := time.Since(by); late > 0 {
				t.Errorf("the worker ended %v after the end of the stop", late)
			}
			var stored int
			if err := f.env.Hub.DB.QueryRow(`SELECT count(*) FROM deliveries WHERE state = ?`, want).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if stored != pushes {
				t.Errorf("%d of %d pushes were stored as %s", stored, pushes, want)
			}
		})
	}
}

// Outcomes stored together do not depend on each other: one that cannot be
// stored is reported and left as it was, and the rest are kept.
func TestOutcomesStoredTogetherFailAlone(t *testing.T) {
	f := setup(t, always(http.StatusOK))
	for range 9 {
		f.wake()
	}
	due, err := f.env.Hub.ClaimDue(f.ctx, f.env.Now.Now(), 16)
	if err != nil || len(due) != 9 {
		t.Fatalf("claimed %d, %v; want 9", len(due), err)
	}
	f.exec(`UPDATE deliveries SET dispatching = 1`)
	bad := due[4].DeliveryID
	before := f.row(bad)
	// The receipt is written last, so the delivery has to be put back too.
	f.exec(`CREATE TRIGGER refuse BEFORE INSERT ON events WHEN NEW.type = 'receipt' AND json_extract(NEW.data, '$.delivery_id') = '` + bad + `' BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	lock, err := f.env.Hub.DB.BeginTx(f.ctx, nil) // the DSN makes this take the write lock
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	ctx, done := f.env.Hub.SettleContext(f.ctx)
	defer done()
	errs := make([]error, len(due))
	var wg sync.WaitGroup
	for i, d := range due {
		wg.Go(func() {
			switch i % 3 {
			case 0:
				errs[i] = f.env.Hub.RequeueCutShort(ctx, d, f.env.Now.Now())
			case 1:
				errs[i] = f.env.Hub.PushResult(ctx, d, http.StatusOK, 0, nil, f.env.Now.Now())
			case 2:
				errs[i] = f.env.Hub.EndDispatch(ctx, d.DeliveryID, false)
			}
		})
	}
	time.Sleep(200 * time.Millisecond) // all of them are waiting for the lock
	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	for i, d := range due {
		got := f.row(d.DeliveryID)
		var claims int
		if err := f.env.Hub.DB.QueryRow(`SELECT dispatching FROM deliveries WHERE dly_id = ?`, d.DeliveryID).Scan(&claims); err != nil {
			t.Fatal(err)
		}
		switch {
		case d.DeliveryID == bad:
			if errs[i] == nil || !reflect.DeepEqual(got, before) {
				t.Errorf("the refused outcome: error %v, delivery %+v; want an error, and %+v", errs[i], got, before)
			}
			if n := len(f.receiptsFor(f.a, bad)); n != 0 {
				t.Errorf("the refused outcome left %d receipts", n)
			}
		case errs[i] != nil:
			t.Errorf("outcome %d: %v", i, errs[i])
		case i%3 == 0 && got.State != "queued", i%3 == 1 && got.State != "accepted", i%3 == 2 && claims != 0:
			t.Errorf("outcome %d left %+v with %d dispatch claims", i, got, claims)
		}
	}
}

// Outcomes stored together do not share a time limit. A notification's claim has
// less of a stop's time than a push, and when it gives up on a locked database,
// the push outcomes that wait with it are still stored.
// This runs in real time: SQLite's wait for a lock does not use the fake clock.
func TestOutcomeThatGivesUpLeavesTheRest(t *testing.T) {
	f := setup(t, always(http.StatusOK))
	for range 4 {
		f.wake()
	}
	due, err := f.env.Hub.ClaimDue(f.ctx, f.env.Now.Now(), 16)
	if err != nil || len(due) != 4 {
		t.Fatalf("claimed %d, %v; want 4", len(due), err)
	}
	lock, err := f.env.Hub.DB.BeginTx(f.ctx, nil) // the DSN makes this take the write lock
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	notification, cut := context.WithCancel(f.ctx)
	short, done := f.env.Hub.SettleContext(notification)
	defer done()
	const releases = 4
	gaveUp := make(chan error, releases)
	for range releases { // the first has the turn, and waits for the lock; the others are next
		go func() { gaveUp <- f.env.Hub.EndDispatch(short, due[0].DeliveryID, false) }()
	}
	time.Sleep(200 * time.Millisecond)

	long, done := f.env.Hub.SettleContext(f.ctx)
	defer done()
	var wg sync.WaitGroup
	for _, d := range due {
		wg.Go(func() {
			if err := f.env.Hub.PushResult(long, d, http.StatusOK, 0, nil, f.env.Now.Now()); err != nil {
				t.Errorf("a push outcome was lost with the notification's: %v", err)
			}
		})
	}
	time.Sleep(200 * time.Millisecond) // the pushes wait behind the releases
	cut()
	for range releases {
		if err := <-gaveUp; err == nil {
			t.Error("a claim was released while the database was locked")
		}
	}
	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	for _, d := range due {
		if r := f.row(d.DeliveryID); r.State != "accepted" {
			t.Errorf("delivery = %+v, want accepted", r)
		}
	}
}

// The end of a stop does not cut off the hub's own writes, nor the outcomes that
// wait for them, also when a stalling disk takes them past it: no other process
// has the lock.
func TestOutcomesOutliveTheLimitBehindOwnWrites(t *testing.T) {
	for name, first := range map[string]struct {
		statement string // the write that stalls
		run       func(f *fixture, settle context.Context, d hub.DueDelivery) error
	}{
		"an outcome": {"UPDATE DELIVERIES", func(f *fixture, settle context.Context, d hub.DueDelivery) error {
			return f.env.Hub.PushResult(settle, d, http.StatusOK, 0, nil, f.env.Now.Now())
		}},
		"the last reachability write": {"UPDATE PEERS", func(f *fixture, settle context.Context, d hub.DueDelivery) error {
			if err := f.env.Hub.EndStreams(f.ctx); err != nil {
				return err
			}
			return f.env.Hub.PushResult(settle, d, http.StatusOK, 0, nil, f.env.Now.Now())
		}},
		"a request's write": {"UPDATE PEERS SET SUBSCRIBE_PRESENCE", func(f *fixture, settle context.Context, d hub.DueDelivery) error {
			if err := f.env.Hub.SetSubscribePresence(f.ctx, auth.Caller{Kind: "peer", PeerID: f.a}, "none"); err != nil {
				return err
			}
			return f.env.Hub.PushResult(settle, d, http.StatusOK, 0, nil, f.env.Now.Now())
		}},
		"statistics": {"INSERT INTO ROUTE_ATTEMPTS", func(f *fixture, settle context.Context, d hub.DueDelivery) error {
			f.env.Hub.NoteRouteAttempt(f.ctx, hub.RouteAttemptObservation{RouteID: d.RouteID, DeliveryID: d.DeliveryID,
				Kind: hub.RouteKindHTTP, Attempted: true, HTTPStatus: http.StatusOK, CompletedAt: f.env.Now.Now()})
			return f.env.Hub.PushResult(settle, d, http.StatusOK, 0, nil, f.env.Now.Now())
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, always(http.StatusOK))
			for range 8 {
				f.wake()
			}
			due, err := f.env.Hub.ClaimDue(f.ctx, f.env.Now.Now(), 16)
			if err != nil || len(due) != 8 {
				t.Fatalf("claimed %d, %v; want 8", len(due), err)
			}
			attempt, stop := context.WithCancelCause(f.ctx)
			defer stop(nil)
			writing := make(chan struct{})
			var once sync.Once
			t1InterposePushSQL(t, f, "").onExec = func(q string) {
				if strings.HasPrefix(q, first.statement) {
					once.Do(func() {
						close(writing)
						time.Sleep(200 * time.Millisecond) // the others queue up
						stop(hub.StopCause{By: time.Now()})
						time.Sleep(1200 * time.Millisecond)
					})
				}
			}
			var wg sync.WaitGroup
			for i, d := range due {
				wg.Go(func() {
					settle, done := f.env.Hub.SettleContext(attempt)
					defer done()
					var err error
					if i == 0 {
						err = first.run(f, settle, d)
					} else {
						err = f.env.Hub.PushResult(settle, d, http.StatusOK, 0, nil, f.env.Now.Now())
					}
					if err != nil {
						t.Errorf("outcome %d: %v", i, err)
					}
				})
				if i == 0 {
					<-writing
				}
			}
			wg.Wait()
			for _, d := range due {
				if r := f.row(d.DeliveryID); r.State != "accepted" {
					t.Errorf("delivery = %+v, want accepted", r)
				}
			}
		})
	}
}

// Nor does the reachability that a push shows hold up a stop while the database
// is locked: the hub's last write (EndStreams) stores it.
// This runs in real time: SQLite's wait for a lock does not use the fake clock.
func TestObservationDoesNotOutlastTheStop(t *testing.T) {
	for name, behind := range map[string]bool{"first in turn": false, "behind a request's own": true} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, nil)
			attempt, stop := context.WithCancelCause(f.ctx)
			settle, done := f.env.Hub.SettleContext(attempt)
			defer done()
			lock, err := f.env.Hub.DB.BeginTx(f.ctx, nil) // the DSN makes this take the write lock
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Rollback()
			requested := make(chan struct{})
			go func() {
				defer close(requested)
				if behind { // it does not end with the stop
					f.env.Hub.TouchReachability(f.ctx, f.a, "reachable")
				}
			}()
			if behind {
				time.Sleep(200 * time.Millisecond) // it is waiting for the lock
			}
			start := time.Now()
			observed := make(chan struct{})
			go func() { f.env.Hub.ObservePush(settle, f.b, true); close(observed) }()
			if behind {
				time.Sleep(200 * time.Millisecond) // and this for the request's write
			}
			stop(hub.StopCause{By: start.Add(time.Second)})
			<-observed
			if took := time.Since(start); took > 3500*time.Millisecond {
				t.Errorf("the observation held up a stop of 1 s for %v", took)
			}
			if err := lock.Rollback(); err != nil {
				t.Fatal(err)
			}
			<-requested
			if err := f.env.Hub.EndStreams(f.ctx); err != nil {
				t.Fatal(err)
			}
			var reach string
			if err := f.env.Hub.DB.QueryRow(`SELECT reachability FROM peers WHERE peer_id = ?`, f.b).Scan(&reach); err != nil {
				t.Fatal(err)
			}
			if reach != "reachable" {
				t.Errorf("reachability after the stop = %q, want reachable", reach)
			}
		})
	}
}

// Statistics wait for their turn as long as any write of the hub, but a stop ends
// that wait: soon while it has time, at once when only outcomes have time left.
// This runs in real time: the wait for a turn does not use the fake clock.
func TestStatisticsWaitForTheirTurn(t *testing.T) {
	for name, tc := range map[string]struct {
		left   time.Duration // of the stop that begins while they wait; 0 for none
		within time.Duration // of the stop
		want   int
	}{
		"a long queue":                         {want: 1},
		"a stop begins":                        {left: time.Hour, within: 2500 * time.Millisecond},
		"a stop begins, the drain took it all": {left: 2 * time.Second, within: 900 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, always(http.StatusOK))
			d := f.claim(f.wake())
			ctx, stop := context.WithCancelCause(f.ctx)
			defer stop(nil)
			held, let, wrote := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			go func() {
				wrote <- f.env.Hub.DB.Tx(f.ctx, func(*sql.Tx) error { close(held); <-let; return nil })
			}()
			<-held
			noted := make(chan struct{})
			go func() {
				defer close(noted)
				f.env.Hub.NoteRouteAttempt(ctx, hub.RouteAttemptObservation{RouteID: d.RouteID, DeliveryID: d.DeliveryID,
					Kind: hub.RouteKindHTTP, Attempted: true, HTTPStatus: http.StatusOK, CompletedAt: f.env.Now.Now()})
			}()
			if tc.left == 0 {
				time.Sleep(1500 * time.Millisecond)
				close(let)
				<-noted
			} else {
				time.Sleep(200 * time.Millisecond)
				start := time.Now()
				stop(hub.StopCause{By: start.Add(tc.left)})
				<-noted
				if took := time.Since(start); took > tc.within {
					t.Errorf("the statistics held up the stop for %v", took)
				}
				close(let)
			}
			if err := <-wrote; err != nil {
				t.Fatal(err)
			}
			if n := len(t1PushRows(t, f)); n != tc.want {
				t.Errorf("%d attempts recorded, want %d", n, tc.want)
			}
		})
	}
}

// Statistics give way to outcomes: a stop that is nearly over records none.
func TestStopNearlyOverSkipsStatistics(t *testing.T) {
	for name, tc := range map[string]struct {
		left time.Duration
		want int
	}{
		"time enough":           {time.Hour, 1},
		"the drain took it all": {2 * time.Second, 0},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureSlog(t)
			f := setup(t, always(http.StatusOK))
			d := f.claim(f.wake())
			ctx, cancel := context.WithCancelCause(f.ctx)
			f.w = &push.Worker{Hub: f.env.Hub, Now: f.env.Now.Now, Client: &http.Client{Transport: t1RoundTrip(func(req *http.Request) (*http.Response, error) {
				cancel(hub.StopCause{By: time.Now().Add(tc.left)})
				return nil, context.Cause(req.Context())
			})}}
			f.w.Push(ctx, d)
			if r := f.row(d.DeliveryID); r.State != "queued" {
				t.Errorf("delivery = %+v, want it queued again", r)
			}
			if n := len(t1PushRows(t, f)); n != tc.want {
				t.Errorf("%d attempts recorded, want %d", n, tc.want)
			}
			if strings.Contains(logs.String(), "telemetry failed") {
				t.Errorf("a skipped record was logged as a failure: %s", logs)
			}
		})
	}
}

// A delivery that was settled or claimed again while its push was in flight
// is not queued a second time when the hub stops.
func TestRequeueCutShortLeavesMovedDeliveries(t *testing.T) {
	for name, move := range map[string]string{
		"accepted":      `UPDATE deliveries SET state='accepted' WHERE dly_id=?`,
		"expired":       `UPDATE deliveries SET state='expired' WHERE dly_id=?`,
		"claimed again": `UPDATE deliveries SET attempt=attempt+1 WHERE dly_id=?`,
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, always(200))
			id := f.send(f.aSec, f.msg("wake")).Deliveries[0].DeliveryID
			due, err := f.env.Hub.ClaimDue(f.ctx, f.env.Now.Now(), 16)
			if err != nil || len(due) != 1 || due[0].DeliveryID != id {
				t.Fatalf("claimed %+v, err %v", due, err)
			}
			if _, err := f.env.Hub.DB.Exec(move, id); err != nil {
				t.Fatal(err)
			}
			before := f.row(id)
			if err := f.env.Hub.RequeueCutShort(f.ctx, due[0], f.env.Now.Now()); err != nil {
				t.Fatal(err)
			}
			if after := f.row(id); !reflect.DeepEqual(before, after) {
				t.Fatalf("requeue changed %+v to %+v", before, after)
			}
		})
	}
}

// A route stored while private egress was allowed (or before the guard) is
// never reached by a default Worker on a strict hub.
func TestDefaultWorkerClientRefusesLoopback(t *testing.T) {
	f := setup(t, always(http.StatusOK))
	f.env.Hub.Cfg.AllowPrivateEgress = false
	w := &push.Worker{Hub: f.env.Hub, Now: f.env.Now.Now}
	dly := f.send(f.aSec, f.msg("wake")).Deliveries[0].DeliveryID
	if _, err := w.Step(f.ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(f.rcv.Hits()); n != 0 {
		t.Fatalf("strict hub's default push client reached a loopback receiver: %d hits", n)
	}
	if r := f.row(dly); r.State != "queued" {
		t.Fatalf("delivery = %+v, want queued for a retry", r)
	}
}
