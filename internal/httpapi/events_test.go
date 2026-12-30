package httpapi_test

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/eventlog"
	"github.com/XertroV/vecnet/internal/httpapi"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/testhub"
)

// pollResp is the long-poll body of GET /v1/events.
type pollResp struct {
	Events     []envelope.Event `json:"events"`
	NextCursor string           `json:"next_cursor"`
}

// getEvents runs one GET /v1/events with Accept application/json and the
// given extra headers, returning the response, body and elapsed time.
func getEvents(t *testing.T, env *testhub.Env, secret, query string, hdr map[string]string) (*http.Response, []byte, time.Duration) {
	t.Helper()
	req, err := http.NewRequest("GET", env.URL+"/v1/events"+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+secret)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Errorf("GET /v1/events%s: %v", query, err)
		return nil, nil, 0
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Errorf("read /v1/events%s: %v", query, err)
	}
	return resp, body, time.Since(start)
}

func mustPoll(t *testing.T, env *testhub.Env, secret, query string) pollResp {
	t.Helper()
	resp, body, _ := getEvents(t, env, secret, query, nil)
	if resp == nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/events%s = %v; %s", query, resp, body)
	}
	var pr pollResp
	if err := json.Unmarshal(body, &pr); err != nil {
		t.Fatalf("decode poll: %v; %s", err, body)
	}
	return pr
}

// zeroCursor is e<epoch>.0: reading after it yields the whole log.
func zeroCursor(env *testhub.Env) string {
	return eventlog.Cursor{Epoch: env.Hub.Log.Epoch()}.String()
}

func recipientOf(t *testing.T, ev envelope.Event) string {
	t.Helper()
	var d struct {
		Recipient string `json:"recipient"`
	}
	if err := json.Unmarshal(ev.Data, &d); err != nil {
		t.Fatalf("decode delivery: %v", err)
	}
	return d.Recipient
}

// sseFrame is one parsed SSE frame (fields up to a blank line).
type sseFrame struct {
	ID, Event, Data, Retry, Comment string
	HasID, HasData                  bool
}

// sseStream reads frames from an SSE response in the background.
type sseStream struct {
	resp   *http.Response
	frames chan sseFrame
	cancel context.CancelFunc
}

// openSSE connects to /v1/events with Accept text/event-stream and fails
// unless the answer is 200.
func openSSE(t *testing.T, env *testhub.Env, secret, query string, hdr map[string]string) *sseStream {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, "GET", env.URL+"/v1/events"+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+secret)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		t.Fatalf("open SSE: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		cancel()
		t.Fatalf("open SSE = %d; %s", resp.StatusCode, b)
	}
	s := &sseStream{resp: resp, frames: make(chan sseFrame, 1024), cancel: cancel}
	t.Cleanup(func() { cancel(); resp.Body.Close() })
	return s
}

// start begins parsing frames in the background.
func (s *sseStream) start() *sseStream {
	go func() {
		defer close(s.frames)
		br := bufio.NewReader(s.resp.Body)
		var f sseFrame
		empty := true
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				if !empty {
					s.frames <- f
				}
				f, empty = sseFrame{}, true
				continue
			}
			empty = false
			name, val, _ := strings.Cut(line, ":")
			val = strings.TrimPrefix(val, " ")
			switch name {
			case "":
				f.Comment = val
			case "id":
				f.ID, f.HasID = val, true
			case "event":
				f.Event = val
			case "data":
				f.Data, f.HasData = val, true
			case "retry":
				f.Retry = val
			}
		}
	}()
	return s
}

// next returns the next frame, failing after d.
func (s *sseStream) next(t *testing.T, d time.Duration) sseFrame {
	t.Helper()
	select {
	case f, ok := <-s.frames:
		if !ok {
			t.Fatal("SSE stream ended")
		}
		return f
	case <-time.After(d):
		t.Fatalf("no SSE frame within %v", d)
	}
	return sseFrame{}
}

// nextEvent returns the next non-comment frame, failing after d.
func (s *sseStream) nextEvent(t *testing.T, d time.Duration) sseFrame {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		f := s.next(t, time.Until(deadline))
		if f.Comment == "" {
			return f
		}
	}
}

// expectPreamble checks the two opening frames: retry and the priming id.
func (s *sseStream) expectPreamble(t *testing.T, wantID string) {
	t.Helper()
	f := s.next(t, 10*time.Second)
	if f.Retry != "3000" || f.HasID || f.HasData {
		t.Fatalf("first frame = %+v, want only retry: 3000", f)
	}
	f = s.next(t, 10*time.Second)
	if !f.HasID || !f.HasData || f.Data != "" || f.Event != "" {
		t.Fatalf("second frame = %+v, want priming id with empty data", f)
	}
	if wantID != "" && f.ID != wantID {
		t.Fatalf("priming id = %q, want %q", f.ID, wantID)
	}
}

func TestLongPollReturnsImmediatelyAndThenWaits(t *testing.T) {
	env := testhub.Start(t)
	_, aSec := env.NewPeer("grokbot", "a")
	b, bSec := env.NewPeer("session", "b")
	sr := postSend(t, env, aSec, sendBody("lp-1", b), http.StatusAccepted)

	resp, body, took := getEvents(t, env, bSec, "?after="+zeroCursor(env)+"&wait=20", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET = %d; %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q; a cache could hand out an old page", cc)
	}
	var pr pollResp
	if err := json.Unmarshal(body, &pr); err != nil {
		t.Fatal(err)
	}
	if len(pr.Events) != 1 || pr.Events[0].Type != "delivery" {
		t.Fatalf("events = %+v, want one delivery", pr.Events)
	}
	if pr.NextCursor == "" || pr.NextCursor != pr.Events[0].Cursor {
		t.Fatalf("next_cursor = %q, want the event's cursor %q", pr.NextCursor, pr.Events[0].Cursor)
	}
	if took >= 10*time.Second {
		t.Fatalf("long-poll with an event pending took %v; it must return at once", took)
	}
	var d struct {
		DeliveryID string `json:"delivery_id"`
	}
	if err := json.Unmarshal(pr.Events[0].Data, &d); err != nil || d.DeliveryID != sr.Deliveries[0].DeliveryID {
		t.Fatalf("delivery_id = %q, want %q (%v)", d.DeliveryID, sr.Deliveries[0].DeliveryID, err)
	}

	resp, body, took = getEvents(t, env, bSec, "?after="+pr.NextCursor+"&wait=1", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second GET = %d; %s", resp.StatusCode, body)
	}
	var pr2 pollResp
	if err := json.Unmarshal(body, &pr2); err != nil {
		t.Fatal(err)
	}
	if pr2.Events == nil || len(pr2.Events) != 0 {
		t.Fatalf("events = %s, want []", body)
	}
	if pr2.NextCursor != pr.NextCursor {
		t.Fatalf("empty poll next_cursor = %q, want the requested %q", pr2.NextCursor, pr.NextCursor)
	}
	if took < time.Second {
		t.Fatalf("empty long-poll with wait=1 returned after %v, want >= 1s", took)
	}
}

// TestNeverAckedStartsAtOldest: with no Last-Event-ID, no ?after= and nothing
// acked, a stream starts at the oldest retained event, so a first read sees
// what arrived before it; once acked, the shared acked cursor is used, and
// after=head still means "from now" (PROTOCOL §2.3).
func TestNeverAckedStartsAtOldest(t *testing.T) {
	env := testhub.Start(t)
	_, aSec := env.NewPeer("grokbot", "a")
	b, bSec := env.NewPeer("session", "b")
	sr := postSend(t, env, aSec, sendBody("first-read", b), http.StatusAccepted)

	pr := mustPoll(t, env, bSec, "?wait=0")
	if len(pr.Events) != 1 || pr.Events[0].Type != "delivery" || recipientOf(t, pr.Events[0]) != b {
		t.Fatalf("never-acked poll = %+v, want the delivery sent before the first read", pr.Events)
	}
	if head := mustPoll(t, env, bSec, "?after=head&wait=0"); len(head.Events) != 0 {
		t.Fatalf("after=head = %+v, want none", head.Events)
	}
	resp, body := env.Do(bSec, "POST", "/v1/ack", map[string]string{"cursor": pr.Events[0].Cursor})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("ack = %d; %s", resp.StatusCode, body)
	}
	if again := mustPoll(t, env, bSec, "?wait=0"); len(again.Events) != 0 || again.NextCursor != pr.Events[0].Cursor {
		t.Fatalf("poll after ack = %+v next %q, want none from the acked cursor %q (delivery %s)",
			again.Events, again.NextCursor, pr.Events[0].Cursor, sr.Deliveries[0].DeliveryID)
	}
}

func TestLongPollWakesOnSend(t *testing.T) {
	env := testhub.Start(t)
	_, aSec := env.NewPeer("grokbot", "a")
	b, bSec := env.NewPeer("session", "b")
	cur, err := env.Hub.Log.Current(context.Background(), []string{b})
	if err != nil {
		t.Fatal(err)
	}

	type result struct {
		resp *http.Response
		body []byte
		err  error
		at   time.Time
	}
	// The poll goroutine reports through done and never touches t, so it may
	// outlive a failed test; cleanup cancels its request.
	pctx, pcancel := context.WithCancel(context.Background())
	t.Cleanup(pcancel)
	done := make(chan result, 1)
	go func() {
		req, err := http.NewRequestWithContext(pctx, "GET", env.URL+"/v1/events?after="+cur.String()+"&wait=10", nil)
		if err != nil {
			done <- result{err: err}
			return
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Authorization", "Bearer "+bSec)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- result{err: err}
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		done <- result{resp, body, err, time.Now()}
	}()
	// Send only once the long-poll is parked on B's log, so the wake path
	// (not an immediate read) is what returns the Event.
	for deadline := time.Now().Add(10 * time.Second); env.Hub.Log.Waiters(b) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("long-poll never parked on B's log")
		}
		time.Sleep(time.Millisecond)
	}
	postSend(t, env, aSec, sendBody("wake-1", b), http.StatusAccepted)
	sent := time.Now()

	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("poll: %v", r.err)
		}
		if r.resp.StatusCode != http.StatusOK {
			t.Fatalf("poll = %d; %s", r.resp.StatusCode, r.body)
		}
		var pr pollResp
		if err := json.Unmarshal(r.body, &pr); err != nil {
			t.Fatal(err)
		}
		if len(pr.Events) != 1 || recipientOf(t, pr.Events[0]) != b {
			t.Fatalf("events = %s, want one delivery to b", r.body)
		}
		if lag := r.at.Sub(sent); lag > 2*time.Second {
			t.Fatalf("poll returned %v after the send, want within 2s", lag)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("long-poll did not wake on send")
	}
}

func TestSSEFramesAndHeartbeat(t *testing.T) {
	env := testhub.Start(t)
	env.Configure(func(d *httpapi.Deps) { d.Heartbeat = 100 * time.Millisecond })
	_, aSec := env.NewPeer("grokbot", "a")
	b, bSec := env.NewPeer("session", "b")
	cur, err := env.Hub.Log.Oldest(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	s := openSSE(t, env, bSec, "", nil)
	h := s.resp.Header
	if got := h.Get("Content-Type"); !strings.HasPrefix(got, "text/event-stream") {
		t.Fatalf("Content-Type = %q", got)
	}
	if h.Get("Cache-Control") != "no-store" || h.Get("X-Accel-Buffering") != "no" || h.Get("Connection") != "keep-alive" {
		t.Fatalf("headers = %v", h)
	}
	s.start()
	s.expectPreamble(t, cur.String()) // no cursor, nothing acked → oldest retained

	postSend(t, env, aSec, sendBody("sse-1", b), http.StatusAccepted)
	f := s.nextEvent(t, 10*time.Second)
	if f.Event != "delivery" {
		t.Fatalf("frame = %+v, want event: delivery", f)
	}
	var ev envelope.Event
	if err := json.Unmarshal([]byte(f.Data), &ev); err != nil {
		t.Fatalf("decode data: %v; %q", err, f.Data)
	}
	if err := envelope.Validate("event", []byte(f.Data)); err != nil {
		t.Fatalf("event data is not a schema-valid Event: %v", err)
	}
	if f.ID == "" || f.ID != ev.Cursor || ev.Type != "delivery" || recipientOf(t, ev) != b {
		t.Fatalf("id %q, data.cursor %q, type %q", f.ID, ev.Cursor, ev.Type)
	}

	deadline := time.Now().Add(time.Second)
	for {
		f := s.next(t, time.Until(deadline))
		if f.Comment == "hb" {
			break
		}
	}
}

func TestSSEResumeFromLastEventID(t *testing.T) {
	env := testhub.Start(t)
	_, aSec := env.NewPeer("grokbot", "a")
	b, bSec := env.NewPeer("session", "b")
	postSend(t, env, aSec, sendBody("r-1", b), http.StatusAccepted)
	postSend(t, env, aSec, sendBody("r-2", b), http.StatusAccepted)
	evs, err := env.Hub.Log.Read(context.Background(), []string{b}, eventlog.Cursor{Epoch: env.Hub.Log.Epoch()}, 0)
	if err != nil || len(evs) != 2 {
		t.Fatalf("Read = %d, %v", len(evs), err)
	}

	s := openSSE(t, env, bSec, "", map[string]string{"Last-Event-ID": evs[0].Cursor}).start()
	s.expectPreamble(t, evs[0].Cursor)
	f := s.nextEvent(t, 10*time.Second)
	if f.ID != evs[1].Cursor || f.Event != "delivery" {
		t.Fatalf("first frame after priming = %+v, want id %s", f, evs[1].Cursor)
	}

	// ?after= alone resumes the same way, and an equal Last-Event-ID is fine.
	s2 := openSSE(t, env, bSec, "?after="+evs[0].Cursor, map[string]string{"Last-Event-ID": evs[0].Cursor}).start()
	s2.expectPreamble(t, evs[0].Cursor)
	if f := s2.nextEvent(t, 10*time.Second); f.ID != evs[1].Cursor {
		t.Fatalf("?after resume first frame id = %q, want %s", f.ID, evs[1].Cursor)
	}
}

func TestCursorMismatch400AndPurged409(t *testing.T) {
	env := testhub.Start(t)
	_, bSec := env.NewPeer("session", "b")

	resp, body, _ := getEvents(t, env, bSec, "?after=e1.2", map[string]string{"Last-Event-ID": "e1.1"})
	mustErr(t, resp, body, http.StatusBadRequest, "cursor_mismatch")

	for _, accept := range []string{"application/json", "text/event-stream"} {
		resp, body, _ = getEvents(t, env, bSec, "?after=e9.1", map[string]string{"Accept": accept})
		eb := mustErr(t, resp, body, http.StatusConflict, "cursor_purged")
		if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("Cache-Control = %q", cc)
		}
		oldest, _ := eb.Error.Details["oldest_cursor"].(string)
		c, err := eventlog.ParseCursor(oldest)
		if err != nil || c.Epoch != env.Hub.Log.Epoch() {
			t.Fatalf("%s: details.oldest_cursor = %q (%v), want a cursor of epoch %d", accept, oldest, err, env.Hub.Log.Epoch())
		}
	}

	resp, body, _ = getEvents(t, env, bSec, "?after=nonsense", nil)
	mustErr(t, resp, body, http.StatusUnprocessableEntity, "invalid_value")
	resp, body, _ = getEvents(t, env, bSec, "?wait=soon", nil)
	mustErr(t, resp, body, http.StatusUnprocessableEntity, "invalid_value")
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("a refused request: Cache-Control = %q", cc)
	}
}

func TestPrincipalStreamAndNarrow(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	a, aSec := env.NewPeer("grokbot", "a")
	prn, pSec := env.NewPrincipal("p")
	var bc []string
	for _, n := range []string{"b", "c"} {
		id, _, err := env.Hub.AddPeer(ctx, "session", n, prn)
		if err != nil {
			t.Fatal(err)
		}
		bc = append(bc, id)
	}
	b, c := bc[0], bc[1]
	// Start after the setup: c's enrolment put a directory_updated Event in b's log.
	start, err := env.Hub.Log.Current(ctx, bc)
	if err != nil {
		t.Fatal(err)
	}
	postSend(t, env, aSec, sendBody("p-1", b, c), http.StatusAccepted)

	all := mustPoll(t, env, pSec, "?after="+start.String()+"&wait=0")
	if len(all.Events) != 2 {
		t.Fatalf("principal stream = %d events, want 2", len(all.Events))
	}
	got := map[string]bool{recipientOf(t, all.Events[0]): true, recipientOf(t, all.Events[1]): true}
	if !got[b] || !got[c] {
		t.Fatalf("principal stream recipients = %v, want %s and %s", got, b, c)
	}

	narrow := mustPoll(t, env, pSec, "?peer="+b+"&after="+start.String()+"&wait=0")
	if len(narrow.Events) != 1 || recipientOf(t, narrow.Events[0]) != b {
		t.Fatalf("?peer=b = %+v, want one delivery to b", narrow.Events)
	}

	resp, body, _ := getEvents(t, env, pSec, "?peer="+a+"&wait=0", nil)
	mustErr(t, resp, body, http.StatusForbidden, "not_your_peer")
	resp, body = env.Do(pSec, "POST", "/v1/ack?peer="+a, map[string]string{"cursor": zeroCursor(env)})
	mustErr(t, resp, body, http.StatusForbidden, "not_your_peer")
}

// deliveryModes runs a test with inline Delivery payloads and with
// delivery-reference writes enabled (DB compaction plan Task 3).
var deliveryModes = []struct {
	name string
	refs bool
}{{"inline", false}, {"reference", true}}

func TestSlowSSEConsumerDoesNotBlockSend(t *testing.T) {
	for _, mode := range deliveryModes {
		t.Run(mode.name, func(t *testing.T) { slowSSEConsumerDoesNotBlockSend(t, mode.refs) })
	}
}

func slowSSEConsumerDoesNotBlockSend(t *testing.T, refs bool) {
	waitStreams(t, 0)
	blocked, draining := make(chan struct{}), make(chan struct{})
	sink, unread := net.Pipe()
	defer sink.Close()
	defer unread.Close()
	env := testhub.StartWithServer(t, func(cfg *hub.Config) { cfg.DeliveryReferences = refs }, func(srv *http.Server) {
		next := srv.Handler
		srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/events" {
				stop := context.AfterFunc(r.Context(), func() { unread.Close() })
				defer stop()
				w = &blockedSSESocket{ResponseWriter: w, sink: sink, blocked: blocked, draining: draining}
			}
			next.ServeHTTP(w, r)
		})
	})
	// Compare SSE backpressure, not which interleaved send pays for a WAL
	// checkpoint. Keep this disposable fixture NORMAL and its real four-way
	// pool; configure and retain every connection before measuring sends.
	poolSize := env.Hub.DB.Stats().MaxOpenConnections
	if poolSize != 4 {
		t.Fatalf("SSE fixture pool = %d, want 4", poolSize)
	}
	env.Hub.DB.SetMaxIdleConns(poolSize)
	func() {
		var conns []*sql.Conn
		defer func() {
			for _, conn := range conns {
				conn.Close()
			}
		}()
		for i := 0; i <= poolSize; i++ { // the last is the one for writes
			pool := env.Hub.DB.DB
			if i == poolSize {
				pool = env.Hub.DB.Writer
			}
			conn, err := pool.Conn(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			conns = append(conns, conn)
			if _, err := conn.ExecContext(context.Background(), `PRAGMA wal_autocheckpoint=0`); err != nil {
				t.Fatal(err)
			}
			var synchronous, auto int
			if err := conn.QueryRowContext(context.Background(), `PRAGMA synchronous`).Scan(&synchronous); err != nil || synchronous != 1 {
				t.Fatalf("connection %d: synchronous=%d, want NORMAL (1): %v", i, synchronous, err)
			}
			if err := conn.QueryRowContext(context.Background(), `PRAGMA wal_autocheckpoint`).Scan(&auto); err != nil || auto != 0 {
				t.Fatalf("connection %d: wal_autocheckpoint=%d, want 0: %v", i, auto, err)
			}
		}
	}()
	var databasePath string
	if err := env.Hub.DB.QueryRow(`SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&databasePath); err != nil {
		t.Fatal(err)
	}
	// Registered before openSSE's cleanup, so cancellation closes the client
	// first. Join the handler before checking the finite burst's WAL bound
	// and paying the deferred checkpoint cost, even on an assertion failure.
	t.Cleanup(func() {
		waitStreams(t, 0)
		if info, err := os.Stat(databasePath + "-wal"); err != nil {
			t.Errorf("deferred checkpoint WAL: %v", err)
		} else if info.Size() > 128<<20 {
			t.Errorf("finite SSE fixture WAL = %d bytes, want <= 128 MiB", info.Size())
		}
		var busy, frames, checkpointed int
		if err := env.Hub.DB.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &checkpointed); err != nil || busy != 0 || frames != 0 || checkpointed != 0 {
			t.Errorf("final checkpoint: busy=%d frames=%d checkpointed=%d: %v", busy, frames, checkpointed, err)
		}
	})

	// Keep the SSE queue's stall timer from dropping the stream during
	// measurements. Any send whose append waits on the stuck writer would
	// hang, and the per-send timeout below catches it. A send merely slowed by the stuck stream is
	// caught both by the aggregate send budget and by
	// interleaving each send to b (stuck stream) with the same
	// send to c (no stream) and comparing the totals: both halves see the
	// same load and database size. The comparison catches stream-specific
	// stalls; the absolute budget also catches stalls shared by both paths.
	// The stream must still be open at the end, so the sends finished
	// while its consumer was stuck rather than after the hub dropped it.
	var completed atomic.Int64
	env.Configure(func(d *httpapi.Deps) {
		d.SSEStall = time.Hour
		kick := d.Kick
		d.Kick = func() {
			// postMessages reaches Kick only after Hub.SendVia has returned,
			// including commit, log notification and activity publication.
			completed.Add(1)
			if kick != nil {
				kick()
			}
		}
	})
	a, aSec := env.NewPeer("grokbot", "a")
	b, bSec := env.NewPeer("session", "b")
	c, _ := env.NewPeer("dot", "c")
	env.SetLimits(a, 10000, 10000)

	// Coordinator decision (2026-11-05): the stream-specific guarantee is the
	// per-send deadlock watchdog plus the interleaved no-stream comparison
	// below. The absolute aggregate is only a coarse ceiling for stalls
	// shared by both paths; 5s flaked under -race on loaded build boxes, so
	// it is 30s. Other branches converge on this version at integration.
	const n, perSend, aggregate = 200, 5 * time.Second, 30 * time.Second
	send := func(key, to string, budget time.Duration) time.Duration {
		t.Helper()
		start := time.Now()
		if budget <= 0 {
			t.Fatalf("aggregate send budget exhausted before %s", key)
		}
		body := sendBody(key, to)
		body["content"] = map[string]any{"text": strings.Repeat("x", 4000)}
		j, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		defer cancel()
		ctx, diagnosis := observeSlowSSESend(ctx, env, budget, &completed)
		defer diagnosis() // joins the probe before fixture cleanup, also on Fatal
		req, err := http.NewRequestWithContext(ctx, "POST", env.URL+"/v1/messages", strings.NewReader(string(j)))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+aSec)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("send %s did not finish within %v: %v\n%s", key, budget, err, diagnosis())
		}
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		took := time.Since(start)
		if err != nil {
			t.Fatalf("send %s: read body: %v\n%s", key, err, diagnosis())
		}
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("send %s = %d; %s", key, resp.StatusCode, raw)
		}
		return took
	}
	// An unread loopback socket can still buffer every measured Delivery.
	// Connect over HTTP as before, but hold the writer on a real Delivery
	// before timing either recipient, independent of OS socket buffering.
	s := openSSE(t, env, bSec, "?after=head", nil)
	waitStreams(t, 1)
	send("seed", b, perSend)
	select {
	case <-blocked:
	case <-time.After(perSend):
		t.Fatal("SSE writer did not reach the seed Delivery")
	}

	var stuck, free time.Duration
	for i := 0; i < n; i++ {
		free += send(fmt.Sprintf("free-%d", i), c, perSend)
		stuck += send(fmt.Sprintf("slow-%d", i), b, min(perSend, aggregate-stuck))
	}
	t.Logf("%d sends took %v to the stuck-stream peer, %v to a peer with no stream", n, stuck, free)
	if stuck > aggregate {
		t.Fatalf("%d sends to a stuck SSE consumer took %v, want <= %v total", n, stuck, aggregate)
	}
	select {
	case <-draining:
		t.Fatal("SSE stream began teardown before the client canceled")
	default:
	}
	if got := httpapi.ActiveStreams(); got != 1 {
		t.Fatalf("active streams = %d after the sends, want the stuck stream still open", got)
	}
	if limit := 2*free + time.Second; stuck > limit {
		t.Fatalf("%d sends to a stuck SSE consumer took %v, want <= %v (2x the %v of the same sends to a peer with no stream, + 1s)", n, stuck, limit, free)
	}

	// The handler goroutine exits once the client goes away.
	s.cancel()
	s.resp.Body.Close()
	waitStreams(t, 0)
}

// blockedSSESocket passes headers and preamble through to the real client,
// then routes the Delivery write to an unread net.Pipe, which only the deadline
// of the stream's teardown ends.
type blockedSSESocket struct {
	http.ResponseWriter
	sink     net.Conn
	blocked  chan struct{}
	draining chan struct{}

	mu       sync.Mutex
	deadline time.Time
}

func (w *blockedSSESocket) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *blockedSSESocket) SetWriteDeadline(deadline time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	// Frame deadlines advance, but teardown can shorten the deadline
	// between setting it and entering the first Delivery Write.
	teardown := deadline.Before(w.deadline)
	select {
	case <-w.blocked:
		// The held writer cannot set another frame deadline.
		teardown = true
	default:
	}
	if teardown && !deadline.IsZero() {
		select {
		case <-w.draining:
		default:
			close(w.draining)
		}
	}
	w.deadline = deadline
	if teardown {
		// Not a frame's own deadline: on a loaded machine the sends take longer
		// than that, and the hub would end the stream in the middle of them.
		_ = w.sink.SetWriteDeadline(deadline)
	}
	return http.NewResponseController(w.ResponseWriter).SetWriteDeadline(deadline)
}

func (w *blockedSSESocket) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "\nevent: delivery\n") {
		close(w.blocked)
		return w.sink.Write(p)
	}
	return w.ResponseWriter.Write(p)
}

// observeSlowSSESend samples only this test process before the request watchdog
// cancels the server work. Client milestones distinguish connection/response
// observation from server progress; stacks distinguish SSE queue/publication,
// SQLite lock/pool waits and durable I/O. Timer lateness is evidence of delayed
// observation, not proof of its cause. Nothing here changes the send verdict.
func observeSlowSSESend(ctx context.Context, env *testhub.Env, budget time.Duration, completed *atomic.Int64) (context.Context, func() string) {
	start := time.Now()
	var connected, written, firstByte atomic.Int64
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn:              func(httptrace.GotConnInfo) { connected.Store(time.Since(start).Nanoseconds()) },
		WroteRequest:         func(httptrace.WroteRequestInfo) { written.Store(time.Since(start).Nanoseconds()) },
		GotFirstResponseByte: func() { firstByte.Store(time.Since(start).Nanoseconds()) },
	})
	before := env.Hub.DB.Stats()
	beforeCompleted := completed.Load()
	// Leave one fifth of the existing watchdog for the snapshot. Use a timer,
	// not a sleep, and join it so no probe can outlive its private fixture.
	at := budget * 4 / 5
	done := make(chan struct{})
	var sample string
	timer := time.AfterFunc(at, func() {
		defer close(done)
		observed := time.Since(start)
		stack := make([]byte, 256<<10)
		n := runtime.Stack(stack, true)
		sample = fmt.Sprintf("slow SSE send probe: sample_at=%v timer_lateness=%v connected_at=%v wrote_at=%v first_byte_at=%v completed=%d->%d active_streams=%d db_before=%+v db_sample=%+v stack_bytes=%d capacity=%d\n%s",
			observed, observed-at, time.Duration(connected.Load()), time.Duration(written.Load()), time.Duration(firstByte.Load()),
			beforeCompleted, completed.Load(), httpapi.ActiveStreams(), before, env.Hub.DB.Stats(), n, len(stack), stack[:n])
	})
	var once sync.Once
	return ctx, func() string {
		once.Do(func() {
			if !timer.Stop() {
				<-done
			}
		})
		return sample
	}
}

// stalledDeliveryWriter lets the real SSE handler prime the stream, then
// blocks its first Delivery write until the test releases it. Channels prove
// the writer is stalled without depending on TCP buffer sizes or send rate.
type stalledDeliveryWriter struct {
	*httptest.ResponseRecorder
	primed  chan struct{}
	blocked chan struct{}
	release chan struct{}
}

func (w *stalledDeliveryWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "\nevent: delivery\n") {
		close(w.blocked)
		<-w.release
		return 0, io.ErrClosedPipe
	}
	n, err := w.ResponseRecorder.Write(p)
	if strings.HasPrefix(string(p), "retry:") {
		close(w.primed)
	}
	return n, err
}

// TestStalledSSEWriterDoesNotBlockSend drives the SSE handler directly and
// sends an uninterrupted burst to its recipient. The writer is blocked
// mid-Delivery write, then 200 sends overflow the 64-frame queue. Same-owner
// and unrelated sends must still commit while the log reader is backpressured.
func TestStalledSSEWriterDoesNotBlockSend(t *testing.T) {
	for _, mode := range deliveryModes {
		t.Run(mode.name, func(t *testing.T) {
			env := testhub.StartFull(t, func(cfg *hub.Config) {
				cfg.DeliveryReferences = mode.refs
			})
			a, aSec := env.NewPeer("grokbot", "a")
			b, bSec := env.NewPeer("session", "b")
			c, _ := env.NewPeer("dot", "c")
			env.SetLimits(a, 10000, 10000)

			// Checkpoint latency is independent of SSE backpressure. Keep FULL
			// commit durability, but move checkpoints outside the timed sends.
			// Configure every possible pool connection and retain them all so
			// later sends cannot pick up the DSN's auto-checkpoint default.
			poolSize := env.Hub.DB.Stats().MaxOpenConnections
			env.Hub.DB.SetMaxIdleConns(poolSize)
			var conns []*sql.Conn
			configure := func() {
				defer func() {
					for _, conn := range conns {
						conn.Close()
					}
				}()
				for i := 0; i <= poolSize; i++ { // the last is the one for writes
					pool := env.Hub.DB.DB
					if i == poolSize {
						pool = env.Hub.DB.Writer
					}
					conn, err := pool.Conn(context.Background())
					if err != nil {
						t.Fatal(err)
					}
					conns = append(conns, conn)
					if _, err := conn.ExecContext(context.Background(), `PRAGMA wal_autocheckpoint=0`); err != nil {
						t.Fatal(err)
					}
					var sync, auto int
					if err := conn.QueryRowContext(context.Background(), `PRAGMA synchronous`).Scan(&sync); err != nil || sync != 2 {
						t.Fatalf("connection %d: synchronous=%d, want FULL (2): %v", i, sync, err)
					}
					if err := conn.QueryRowContext(context.Background(), `PRAGMA wal_autocheckpoint`).Scan(&auto); err != nil || auto != 0 {
						t.Fatalf("connection %d: wal_autocheckpoint=%d, want 0: %v", i, auto, err)
					}
				}
			}
			configure()
			// Registered before stream cleanup: checkpoint only after the
			// stalled handler and its writer have both exited.
			t.Cleanup(func() {
				var busy, frames, checkpointed int
				if err := env.Hub.DB.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &frames, &checkpointed); err != nil || busy != 0 {
					t.Errorf("final checkpoint: busy=%d frames=%d checkpointed=%d: %v", busy, frames, checkpointed, err)
				}
			})

			// Serve the production handler against a controlled writer. Keep
			// stall/heartbeat timers out of the test: only cancellation or
			// releasing the writer should end this stream.
			handler := httpapi.New(httpapi.Deps{
				Hub: env.Hub, SSEStall: time.Hour, Heartbeat: time.Hour,
			})
			ctx, cancel := context.WithCancel(context.Background())
			req := httptest.NewRequest("GET", "/v1/events?after=head", nil).WithContext(ctx)
			req.Header.Set("Accept", "text/event-stream")
			req.Header.Set("Authorization", "Bearer "+bSec)
			w := &stalledDeliveryWriter{
				ResponseRecorder: httptest.NewRecorder(),
				primed:           make(chan struct{}), blocked: make(chan struct{}), release: make(chan struct{}),
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				handler.ServeHTTP(w, req)
			}()
			t.Cleanup(func() {
				cancel()
				close(w.release)
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					t.Error("SSE handler did not exit after releasing its writer")
				}
			})
			await := func(ch <-chan struct{}, what string) {
				t.Helper()
				select {
				case <-ch:
				case <-done:
					t.Fatalf("SSE handler exited before %s", what)
				case <-time.After(10 * time.Second):
					t.Fatalf("SSE handler did not reach %s", what)
				}
			}
			await(w.primed, "priming frame")

			send := func(key, to string) {
				t.Helper()
				// The writer blocks explicitly on a Delivery frame; the queue is
				// bounded by frame count. Keep bodies small to avoid unrelated
				// database write volume in this backpressure test.
				body := sendBody(key, to)
				j, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				// This is a deadlock watchdog per request, not a shared
				// throughput budget that race instrumentation can exhaust.
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				req, err := http.NewRequestWithContext(ctx, "POST", env.URL+"/v1/messages", strings.NewReader(string(j)))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+aSec)
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					stacks := make([]byte, 256<<10)
					n := runtime.Stack(stacks, true)
					t.Logf("store stats after send failure: %+v\ngoroutines (up to %d bytes):\n%s", env.Hub.DB.Stats(), len(stacks), stacks[:n])
					t.Fatalf("send %s blocked while SSE writer was stalled: %v", key, err)
				}
				_, err = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if err != nil {
					t.Fatalf("send %s: read response: %v", key, err)
				}
				if resp.StatusCode != http.StatusAccepted {
					t.Fatalf("send %s = %d, want %d", key, resp.StatusCode, http.StatusAccepted)
				}
			}
			send("seed", b)
			await(w.blocked, "stalled Delivery write")

			// Exceed the 64-frame SSE queue while its writer is known to be
			// blocked. Same-owner and unrelated sends must both commit even
			// when the log reader is backpressured by the full queue.
			for i := 0; i < 200; i++ {
				send(fmt.Sprintf("slow-%d", i), b)
			}
			send("free", c)
			select {
			case <-done:
				t.Fatal("SSE stream ended instead of remaining stalled during sends")
			default:
			}
		})
	}
}

// TestSSEReplaysLargeBacklogOnOneConnection: an actively reading client that
// resumes over a backlog far larger than the per-connection frame queue gets
// every event, in order, on one connection (PROTOCOL §2.3 replay; the queue
// applies backpressure to a reading client instead of dropping it).
func TestSSEReplaysLargeBacklogOnOneConnection(t *testing.T) {
	ctx := context.Background()
	env := testhub.Start(t)
	_, aSec := env.NewPeer("grokbot", "a")
	b, bSec := env.NewPeer("session", "b")
	postSend(t, env, aSec, sendBody("backlog", b), http.StatusAccepted)
	sent, err := env.Hub.Log.Read(ctx, []string{b}, eventlog.Cursor{Epoch: env.Hub.Log.Epoch()}, 0)
	if err != nil || len(sent) != 1 {
		t.Fatalf("Read = %d, %v; want the sent delivery", len(sent), err)
	}
	var d envelope.Delivery
	if err := json.Unmarshal(sent[0].Data, &d); err != nil {
		t.Fatal(err)
	}
	// The rest of the backlog is numbered copies of that delivery, appended in
	// one commit: a commit each made this the slowest test on a slow disk.
	const n = 300
	cursors, texts := []string{sent[0].Cursor}, []string{d.Message.Content.Text}
	if err := env.Hub.DB.Tx(ctx, func(tx *sql.Tx) error {
		for i := 1; i < n; i++ {
			d.Message.Content.Text = fmt.Sprintf("backlog-%d", i)
			c, err := env.Hub.Log.Append(ctx, tx, b, "delivery", env.Now.Now(), d)
			if err != nil {
				return err
			}
			cursors, texts = append(cursors, c.String()), append(texts, d.Message.Content.Text)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	s := openSSE(t, env, bSec, "?after="+zeroCursor(env), nil).start()
	s.expectPreamble(t, zeroCursor(env))
	for i := 0; i < n; i++ {
		f := s.nextEvent(t, 10*time.Second)
		if f.ID != cursors[i] || f.Event != "delivery" {
			t.Fatalf("frame %d = id %q event %q, want id %q delivery", i, f.ID, f.Event, cursors[i])
		}
		var ev struct {
			Data envelope.Delivery `json:"data"`
		}
		if err := json.Unmarshal([]byte(f.Data), &ev); err != nil || ev.Data.Message.Content.Text != texts[i] {
			t.Fatalf("frame %d carries %q, %v; want %q", i, ev.Data.Message.Content.Text, err, texts[i])
		}
	}
	if got := httpapi.ActiveStreams(); got != 1 {
		t.Fatalf("active SSE streams after replay = %d, want 1 (connection kept)", got)
	}
}

// waitStreams waits until n SSE handlers are running.
func waitStreams(t *testing.T, n int64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for httpapi.ActiveStreams() != n {
		if time.Now().After(deadline) {
			t.Fatalf("active SSE streams = %d, want %d", httpapi.ActiveStreams(), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDisabledPeer204(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	b, bSec := env.NewPeer("session", "b")
	prn, pSec := env.NewPrincipal("p")
	c, _, err := env.Hub.AddPeer(ctx, "session", "c", prn)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.Hub.DB.Exec(`UPDATE peers SET disabled = 1 WHERE peer_id IN (?, ?)`, b, c); err != nil {
		t.Fatal(err)
	}
	for _, accept := range []string{"application/json", "text/event-stream"} {
		resp, body, _ := getEvents(t, env, bSec, "", map[string]string{"Accept": accept})
		if resp.StatusCode != http.StatusNoContent || len(body) != 0 {
			t.Fatalf("%s: disabled peer GET /v1/events = %d %q, want 204", accept, resp.StatusCode, body)
		}
		if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("%s: Cache-Control = %q; a cache could go on saying that the peer is disabled", accept, cc)
		}
	}
	resp, body, _ := getEvents(t, env, pSec, "?peer="+c, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("principal ?peer=<disabled> = %d %s, want 204", resp.StatusCode, body)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("principal ?peer=<disabled>: Cache-Control = %q", cc)
	}
	// Other endpoints still treat the disabled peer's credential as 401.
	resp, body = env.Do(bSec, "POST", "/v1/ack", map[string]string{"cursor": zeroCursor(env)})
	mustErr(t, resp, body, http.StatusUnauthorized, "unauthenticated")
}

// TestStopEndsLongPollAndSSE: closing Deps.Stop (server shutdown) answers a
// parked long-poll at once with no events and ends an open SSE stream, so
// neither holds http.Server.Shutdown for its grace period.
func TestStopEndsLongPollAndSSE(t *testing.T) {
	env := testhub.Start(t)
	stop := make(chan struct{})
	env.Configure(func(d *httpapi.Deps) { d.Stop = stop })
	b, bSec := env.NewPeer("session", "b")

	s := openSSE(t, env, bSec, "", nil)
	defer s.cancel()
	waitStreams(t, 1)

	type result struct {
		resp *http.Response
		body []byte
	}
	done := make(chan result, 1)
	go func() {
		resp, body, _ := getEvents(t, env, bSec, "?after=head&wait=30", nil)
		done <- result{resp, body}
	}()
	for deadline := time.Now().Add(10 * time.Second); env.Hub.Log.Waiters(b) < 2; {
		if time.Now().After(deadline) {
			t.Fatal("long-poll never parked")
		}
		time.Sleep(time.Millisecond)
	}
	close(stop)
	select {
	case r := <-done:
		if r.resp == nil || r.resp.StatusCode != http.StatusOK {
			t.Fatalf("long-poll after stop = %v %s, want 200", r.resp, r.body)
		}
		var pr pollResp
		if err := json.Unmarshal(r.body, &pr); err != nil || len(pr.Events) != 0 || pr.NextCursor == "" {
			t.Fatalf("long-poll after stop body %s, want no events and a next_cursor", r.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("long-poll still parked 5 s after stop")
	}
	waitStreams(t, 0)
}

// wantStreamEnds reads s until it closes, failing on any event first: an open
// stream outlives the check that admitted it, and ends with what changed.
func wantStreamEnds(t *testing.T, s *sseStream) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case f, open := <-s.frames:
			if !open {
				return
			}
			if f.Event != "" {
				t.Fatalf("event on a stream whose credential or owners changed: %+v", f)
			}
		case <-deadline:
			t.Fatal("stream still open")
		}
	}
}

func TestSSEEndsOnRotation(t *testing.T) {
	ctx := context.Background()
	t.Run("peer", func(t *testing.T) {
		env := testhub.Start(t)
		_, aSec := env.NewPeer("grokbot", "a")
		b, bSec := env.NewPeer("session", "b")
		s := openSSE(t, env, bSec, "", nil).start()
		cur, _ := env.Hub.Log.Oldest(ctx)
		s.expectPreamble(t, cur.String())
		if _, err := env.Hub.RotatePeer(ctx, b); err != nil {
			t.Fatal(err)
		}
		postSend(t, env, aSec, sendBody("after-rotate", b), http.StatusAccepted)
		wantStreamEnds(t, s)
	})
	t.Run("an idle stream wakes for it", func(t *testing.T) {
		env := testhub.Start(t)
		b, bSec := env.NewPeer("session", "b")
		s := openSSE(t, env, bSec, "", nil).start()
		cur, _ := env.Hub.Log.Oldest(ctx)
		s.expectPreamble(t, cur.String())
		if _, err := env.Hub.RotatePeer(ctx, b); err != nil {
			t.Fatal(err)
		}
		wantStreamEnds(t, s)
	})
	t.Run("principal", func(t *testing.T) {
		env := testhub.Start(t)
		prn, secret := env.NewPrincipal("pc")
		adminAddPeer(t, env, map[string]any{"kind": "session", "name": "b", "principal_id": prn})
		s := openSSE(t, env, secret, "", nil).start()
		cur, _ := env.Hub.Log.Oldest(ctx)
		s.expectPreamble(t, cur.String())
		if _, err := env.Hub.RotatePrincipal(ctx, prn); err != nil {
			t.Fatal(err)
		}
		wantStreamEnds(t, s)
	})
}

// With no wake at all, the heartbeat finds the rotation.
func TestSSECredentialCheckedOnHeartbeat(t *testing.T) {
	env := testhub.Start(t)
	env.Configure(func(d *httpapi.Deps) { d.Drain = nil; d.Heartbeat = 20 * time.Millisecond })
	b, bSec := env.NewPeer("session", "b")
	s := openSSE(t, env, bSec, "", nil).start()
	if _, err := env.Hub.Auth.Rotate(context.Background(), "peer", b); err != nil { // no Notify
		t.Fatal(err)
	}
	wantStreamEnds(t, s)
}

// The old principal's stream ends when its peer moves away: it no longer reads
// that log. The peer's own stream carries on, since its owners are the same.
func TestSSEEndsForOldPrincipalOnMove(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	_, aSec := env.NewPeer("grokbot", "a")
	prn, secret := env.NewPrincipal("old")
	newPrn, _ := env.NewPrincipal("new")
	added := adminAddPeer(t, env, map[string]any{"kind": "session", "name": "b", "principal_id": prn})
	b := added.PeerID
	got := enrol(t, env, added.EnrolToken)

	mine := openSSE(t, env, got.Secret, "", nil).start()
	cur, _ := env.Hub.Log.Oldest(ctx)
	mine.expectPreamble(t, cur.String())
	old := openSSE(t, env, secret, "", nil).start()
	old.expectPreamble(t, cur.String())
	if err := env.Hub.MovePeer(ctx, b, newPrn); err != nil {
		t.Fatal(err)
	}
	postSend(t, env, aSec, sendBody("after-move", b), http.StatusAccepted)
	wantStreamEnds(t, old)
	if f := mine.nextEvent(t, 5*time.Second); f.Event != "delivery" {
		t.Fatalf("the peer's own stream = %+v, want its delivery", f)
	}
}

func TestSSEEndsOnDisable(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	_, aSec := env.NewPeer("grokbot", "a")
	b, bSec := env.NewPeer("session", "b")
	s := openSSE(t, env, bSec, "", nil).start()
	cur, _ := env.Hub.Log.Oldest(ctx)
	s.expectPreamble(t, cur.String())
	if err := env.Hub.SetPeerDisabled(ctx, b, true); err != nil {
		t.Fatal(err)
	}
	postSend(t, env, aSec, sendBody("after-disable", b), http.StatusAccepted)
	wantStreamEnds(t, s)
}

// replayWriter is an SSE client that runs onDelivery as delivery at (from 1) is
// written to it. A slow client takes one delivery more, and a stuck one none,
// until the hub starts closing the stream.
type replayWriter struct {
	*httptest.ResponseRecorder
	at         int
	onDelivery func()
	onNext     func() // runs in the write of every later delivery; may be nil
	slow       bool
	stuck      bool

	n       int
	ids     []string // of every delivery written
	after   []string // deliveries written after onDelivery returned
	mu      sync.Mutex
	last    time.Time
	closing chan struct{}
}

func (w *replayWriter) SetWriteDeadline(d time.Time) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	// Each frame moves the deadline on; only closing the stream brings it nearer.
	if !d.IsZero() && d.Before(w.last) {
		select {
		case <-w.closing:
		default:
			close(w.closing)
		}
	}
	w.last = d
	return nil
}

func (w *replayWriter) Write(p []byte) (int, error) {
	if !strings.Contains(string(p), "\nevent: delivery\n") {
		return w.ResponseRecorder.Write(p)
	}
	w.n++
	id, _, _ := strings.Cut(strings.TrimPrefix(string(p), "id: "), "\n")
	w.ids = append(w.ids, id)
	if w.n > w.at {
		w.after = append(w.after, string(p))
		if w.onNext != nil {
			w.onNext()
		}
		if w.slow {
			<-w.closing
		}
	}
	if w.n == w.at {
		if w.stuck {
			time.Sleep(100 * time.Millisecond) // let the hub fill its queue and block on it
		}
		w.onDelivery()
		if w.stuck {
			<-w.closing
		}
	}
	return len(p), nil
}

// appendDeliveries appends n deliveries to peer's log, in one commit, without
// waking its readers.
func appendDeliveries(env *testhub.Env, peer string, n int, text string) error {
	ctx := context.Background()
	return env.Hub.DB.Tx(ctx, func(tx *sql.Tx) error {
		for range n {
			d := envelope.Delivery{Recipient: peer, Message: envelope.Message{Content: envelope.Content{Text: text}}}
			if _, err := env.Hub.Log.Append(ctx, tx, peer, "delivery", env.Now.Now(), d); err != nil {
				return err
			}
		}
		return nil
	})
}

// deliveryIDs are the cursors of every delivery in peer's log, oldest first.
func deliveryIDs(t *testing.T, env *testhub.Env, peer string) []string {
	t.Helper()
	rows, err := env.Hub.DB.Query(`SELECT seq FROM events WHERE owner = ? AND type = 'delivery' ORDER BY seq`, peer)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		c := eventlog.Cursor{Epoch: env.Hub.Log.Epoch()}
		if err := rows.Scan(&c.Seq); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, c.String())
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return ids
}

// wantNoGap fails unless got is an unbroken start of log. A client resumes from
// the last id it has, so it never gets an event missing before that one.
func wantNoGap(t *testing.T, got, log []string) {
	t.Helper()
	for i, id := range got {
		if i >= len(log) || id != log[i] {
			t.Fatalf("event %d received is %s, want %s: the client resumes after %s and never gets what it skipped", i, id, log[min(i, len(log)-1)], got[len(got)-1])
		}
	}
}

// A replay ends with the credential or the owners it was opened for, on the
// first page as on a later one. At most what was already queued goes out.
func TestSSEReplayEndsWithItsCredential(t *testing.T) {
	ctx := context.Background()
	const backlog = 1200
	rotate := func(env *testhub.Env, b string) error { _, err := env.Hub.RotatePeer(ctx, b); return err }
	for _, tc := range []struct {
		name      string
		at        int
		slow      bool
		stuck     bool
		principal bool
		change    func(env *testhub.Env, b string) error
	}{
		{name: "rotated on the first page", at: 10, change: rotate},
		{name: "rotated on the second page", at: 510, change: rotate},
		{name: "rotated under a slow client", at: 510, slow: true, change: rotate},
		{name: "rotated under a stuck client", at: 510, stuck: true, change: rotate},
		{name: "disabled", at: 510, change: func(env *testhub.Env, b string) error {
			return env.Hub.SetPeerDisabled(ctx, b, true)
		}},
		{name: "moved to another principal", at: 510, principal: true, change: func(env *testhub.Env, b string) error {
			prn, _ := env.NewPrincipal("new")
			return env.Hub.MovePeer(ctx, b, prn)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testhub.Start(t)
			var b, secret string
			if tc.principal {
				var prn string
				prn, secret = env.NewPrincipal("old")
				b = adminAddPeer(t, env, map[string]any{"kind": "session", "name": "b", "principal_id": prn}).PeerID
			} else {
				b, secret = env.NewPeer("session", "b")
			}
			if err := appendDeliveries(env, b, backlog, "backlog"); err != nil {
				t.Fatal(err)
			}
			w := &replayWriter{ResponseRecorder: httptest.NewRecorder(), at: tc.at, slow: tc.slow, stuck: tc.stuck, closing: make(chan struct{})}
			w.onDelivery = func() {
				if err := tc.change(env, b); err != nil {
					t.Error(err)
				}
				if err := appendDeliveries(env, b, 1, "after the change"); err != nil {
					t.Error(err)
				}
				env.Hub.Log.Notify(b)
			}
			reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			req := httptest.NewRequest("GET", "/v1/events?after="+zeroCursor(env), nil).WithContext(reqCtx)
			req.Header.Set("Accept", "text/event-stream")
			req.Header.Set("Authorization", "Bearer "+secret)
			stall := 10 * time.Second
			if tc.stuck {
				// What ends this stream. The change has to be stored before that.
				stall = 2 * time.Second
			}
			httpapi.New(httpapi.Deps{Hub: env.Hub, SSEStall: stall, Heartbeat: time.Hour}).ServeHTTP(w, req)

			if reqCtx.Err() != nil {
				t.Fatal("the stream did not end by itself")
			}
			if w.n < tc.at {
				t.Fatalf("the stream ended after %d deliveries, before the change at %d", w.n, tc.at)
			}
			limit := httpapi.SSEBuffer + 1 // the queue, and the frame waiting for a place in it
			if tc.slow || tc.stuck {
				limit = 2
			}
			if len(w.after) > limit {
				t.Errorf("%d deliveries went out after the change, want at most %d", len(w.after), limit)
			}
			for _, f := range w.after {
				if strings.Contains(f, "after the change") {
					t.Fatal("an event newer than the change went out")
				}
			}
			wantNoGap(t, w.ids, deliveryIDs(t, env, b))
		})
	}
}

// One client replays a backlog while its credential is rotated again and again,
// and carries on from the last id it received with each new one. It keeps
// reading, so its writer is busy when the hub drops what is still queued.
func TestSSERotationsLeaveNoGap(t *testing.T) {
	const backlog, at = 1500, 5
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	env := testhub.Start(t)
	b, secret := env.NewPeer("session", "b")
	if err := appendDeliveries(env, b, backlog, "backlog"); err != nil {
		t.Fatal(err)
	}
	log := deliveryIDs(t, env, b)
	h := httpapi.New(httpapi.Deps{Hub: env.Hub, Heartbeat: time.Hour})
	var got []string
	after := zeroCursor(env)
	for round := 0; len(got)+at+httpapi.SSEBuffer+2 < backlog; round++ {
		next, spin := "", 50.0
		var work atomic.Int64
		w := &replayWriter{ResponseRecorder: httptest.NewRecorder(), at: at, closing: make(chan struct{})}
		w.onDelivery = func() {
			var err error
			if next, err = env.Hub.RotatePeer(ctx, b); err != nil {
				t.Error(err)
			}
		}
		w.onNext = func() {
			// Each frame takes a little longer than the last, so that on a fast
			// machine as on a slow one the client is still reading when the hub
			// has checked the credential. Counted, since a clock can stand still.
			for range int(spin) {
				work.Add(1)
			}
			spin *= 1.1
		}
		req := httptest.NewRequest("GET", "/v1/events", nil).WithContext(ctx)
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Authorization", "Bearer "+secret)
		req.Header.Set("Last-Event-ID", after)
		h.ServeHTTP(w, req)
		if ctx.Err() != nil || w.n < at || next == "" {
			t.Fatalf("round %d: %d deliveries, context %v; want the rotation to end the stream", round, w.n, ctx.Err())
		}
		got = append(got, w.ids...)
		wantNoGap(t, got, log)
		secret, after = next, got[len(got)-1]
	}
}

// A parked long-poll answers an empty array once its credential or its peer set
// has changed, and the next poll meets the new state.
func TestLongPollEndsOnRotation(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		change func(env *testhub.Env, b string) error
		next   int // status of the next poll with the same credential
	}{
		{"rotated", func(env *testhub.Env, b string) error { _, err := env.Hub.RotatePeer(ctx, b); return err }, http.StatusUnauthorized},
		{"disabled", func(env *testhub.Env, b string) error { return env.Hub.SetPeerDisabled(ctx, b, true) }, http.StatusNoContent},
		{"moved", func(env *testhub.Env, b string) error {
			prn, _ := env.NewPrincipal("new")
			return env.Hub.MovePeer(ctx, b, prn)
		}, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testhub.Start(t)
			var b, secret string
			if tc.name == "moved" { // the old principal polls, and carries on afterwards
				var prn string
				prn, secret = env.NewPrincipal("old")
				b = adminAddPeer(t, env, map[string]any{"kind": "session", "name": "b", "principal_id": prn}).PeerID
			} else {
				b, secret = env.NewPeer("session", "b")
			}
			done := make(chan []byte, 1)
			go func() {
				_, body, _ := getEvents(t, env, secret, "?after=head&wait=25", nil)
				done <- body
			}()
			for deadline := time.Now().Add(10 * time.Second); env.Hub.Log.Waiters(b) == 0; {
				if time.Now().After(deadline) {
					t.Fatal("long-poll never parked")
				}
				time.Sleep(time.Millisecond)
			}
			if err := tc.change(env, b); err != nil {
				t.Fatal(err)
			}
			select {
			case body := <-done:
				// Decoding into a slice would hide a null.
				if want := `{"events":[],"next_cursor":"` + zeroCursor(env) + `"}`; strings.TrimSpace(string(body)) != want {
					t.Fatalf("poll = %s, want %s", body, want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("long-poll still parked")
			}
			if resp, body, _ := getEvents(t, env, secret, "?after=head&wait=0", nil); resp.StatusCode != tc.next {
				t.Fatalf("next poll = %d %s, want %d", resp.StatusCode, body, tc.next)
			}
		})
	}
}

// readRawFrame preserves every byte, including forbidden id/retry fields.
func readRawFrame(t *testing.T, br *bufio.Reader) string {
	t.Helper()
	type result struct {
		frame string
		err   error
	}
	ch := make(chan result, 1)
	go func() {
		var frame strings.Builder
		for {
			line, err := br.ReadString('\n')
			frame.WriteString(line)
			if err != nil || line == "\n" {
				ch <- result{frame.String(), err}
				return
			}
		}
	}()
	select {
	case got := <-ch:
		if got.err != nil {
			t.Fatalf("read frame: %v (%q)", got.err, got.frame)
		}
		return got.frame
	case <-time.After(2 * time.Second):
		t.Fatal("frame timeout")
	}
	return ""
}

func expectRawEOF(t *testing.T, br *bufio.Reader) {
	t.Helper()
	type result struct {
		rest string
		err  error
	}
	ch := make(chan result, 1)
	go func() { rest, err := br.ReadString('\n'); ch <- result{rest, err} }()
	select {
	case got := <-ch:
		if got.err != io.EOF || got.rest != "" {
			t.Fatalf("after final frame = %q, %v; want EOF", got.rest, got.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stream did not end after final frame")
	}
}

func TestSSERestartFrame(t *testing.T) {
	env := testhub.Start(t)
	d := httpapi.NewDrain()
	env.Configure(func(deps *httpapi.Deps) { deps.Drain = d })
	_, sender := env.NewPeer("session", "sender")
	peer, secret := env.NewPeer("session", "reader")
	postSend(t, env, sender, sendBody("restart-frame", peer), http.StatusAccepted)
	page := mustPoll(t, env, secret, "?after="+zeroCursor(env)+"&wait=0")
	if len(page.Events) != 1 {
		t.Fatalf("events = %+v, want one delivery", page.Events)
	}
	s := openSSE(t, env, secret, "?after="+zeroCursor(env), nil)
	br := bufio.NewReader(s.resp.Body)
	if got := readRawFrame(t, br); got != "retry: 3000\n\n" {
		t.Fatalf("retry = %q", got)
	}
	if got := readRawFrame(t, br); got != "id: "+zeroCursor(env)+"\ndata:\n\n" {
		t.Fatalf("prime = %q", got)
	}
	delivery := readRawFrame(t, br)
	lastID, _, _ := strings.Cut(strings.TrimPrefix(delivery, "id: "), "\n")
	if lastID != page.Events[0].Cursor || !strings.Contains(delivery, "\nevent: delivery\n") {
		t.Fatalf("delivery = %q", delivery)
	}
	d.Announce(1500 * time.Millisecond)
	frame := readRawFrame(t, br)
	if frame != "event: hub_restarting\nretry: 1500\ndata: {\"retry_after_ms\":1500}\n\n" {
		t.Fatalf("restart = %q", frame)
	}
	// Exact equality above also pins Last-Event-ID: only the delivery had id:.
	if lastID != page.NextCursor {
		t.Fatalf("last id = %s, want %s", lastID, page.NextCursor)
	}
	expectRawEOF(t, br)
	if !d.Wait(time.Second) {
		t.Fatal("drain did not finish")
	}
	after := mustPoll(t, env, secret, "?after="+lastID+"&wait=0")
	if len(after.Events) != 0 || after.NextCursor != lastID {
		t.Fatalf("restart entered event log: %+v", after)
	}
}

func TestDrainResetServesAgain(t *testing.T) {
	env := testhub.Start(t)
	d := httpapi.NewDrain()
	env.Configure(func(deps *httpapi.Deps) { deps.Drain = d })
	_, sender := env.NewPeer("session", "sender")
	peer, secret := env.NewPeer("session", "reader")
	s := openSSE(t, env, secret, "?after=head", nil)
	br := bufio.NewReader(s.resp.Body)
	readRawFrame(t, br)
	readRawFrame(t, br)
	d.Announce(0)
	if got := readRawFrame(t, br); got != "event: hub_restarting\nretry: 0\ndata: {\"retry_after_ms\":0}\n\n" {
		t.Fatalf("restart = %q", got)
	}
	expectRawEOF(t, br)
	if !d.Wait(time.Second) {
		t.Fatal("first generation did not finish")
	}
	d.Reset()
	stream := openSSE(t, env, secret, "?after=head", nil).start()
	stream.expectPreamble(t, "")
	sent := postSend(t, env, sender, sendBody("after-restart", peer), http.StatusAccepted)
	f := stream.nextEvent(t, time.Second)
	if f.Event != "delivery" || !f.HasID || !strings.Contains(f.Data, sent.MessageID) {
		t.Fatalf("delivery after reset = %+v", f)
	}
}

// (guard) Deps.Drain nil: streams, long-polls and activity keep today's bytes.
func TestDrainNilIsInert(t *testing.T) {
	env := testhub.Start(t)
	env.Configure(func(d *httpapi.Deps) { d.Drain = nil; d.Heartbeat = 20 * time.Millisecond })
	_, sender := env.NewPeer("session", "sender")
	peer, secret := env.NewPeer("session", "reader")
	s := openSSE(t, env, secret, "?after=head", nil)
	br := bufio.NewReader(s.resp.Body)
	cursor := mustPoll(t, env, secret, "?after=head&wait=0").NextCursor
	if got := readRawFrame(t, br); got != "retry: 3000\n\n" {
		t.Fatalf("retry = %q", got)
	}
	if got := readRawFrame(t, br); got != "id: "+cursor+"\ndata:\n\n" {
		t.Fatalf("prime = %q", got)
	}
	if got := readRawFrame(t, br); got != ": hb\n\n" {
		t.Fatalf("heartbeat = %q", got)
	}
	postSend(t, env, sender, sendBody("nil-drain", peer), http.StatusAccepted)
	page := mustPoll(t, env, secret, "?after="+cursor+"&wait=0")
	if len(page.Events) != 1 {
		t.Fatalf("events = %+v", page.Events)
	}
	wantJSON, err := json.Marshal(page.Events[0])
	if err != nil {
		t.Fatal(err)
	}
	want := "id: " + page.NextCursor + "\nevent: delivery\ndata: " + string(wantJSON) + "\n\n"
	for {
		got := readRawFrame(t, br)
		if got == ": hb\n\n" {
			continue
		}
		if got != want {
			t.Fatalf("delivery bytes = %q, want %q", got, want)
		}
		break
	}
	resp, body, _ := getEvents(t, env, secret, "?after="+page.NextCursor+"&wait=0", nil)
	// Legacy empty pages use []; nil drain must preserve that byte shape.
	if resp.StatusCode != 200 || string(body) != `{"events":[],"next_cursor":"`+page.NextCursor+`"}`+"\n" {
		t.Fatalf("legacy poll = %d %s", resp.StatusCode, body)
	}
	activity := openActivity(t, env, env.OperatorSecret)
	abr := bufio.NewReader(activity.Body)
	if got := readRawFrame(t, abr); got != "retry: 3000\n\n" {
		t.Fatalf("activity retry = %q", got)
	}
	if got := readRawFrame(t, abr); got != "event: ready\ndata: {}\n\n" {
		t.Fatalf("activity ready = %q", got)
	}
	if got := readRawFrame(t, abr); got != ": hb\n\n" {
		t.Fatalf("activity hb = %q", got)
	}
}
