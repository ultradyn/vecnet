package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/XertroV/vecnet/internal/envelope"
)

// monitorSim models Claude Code's Monitor notification coalescer and rate
// limiter: lines written within 200 ms of a batch's first line are joined with
// "\n" into one notification (cut at 3,000 UTF-16 code units), and
// notifications spend from a burst of 10 refilling at 1 per 2 s.
type monitorSim struct {
	mu    sync.Mutex
	clock func() time.Time

	batchStart time.Time
	batchLines []string
	tokens     float64
	lastRefill time.Time

	delivered []string
	cut       int
	dropped   int
}

func newMonitorSim(clock func() time.Time) *monitorSim {
	t0 := clock()
	return &monitorSim{clock: clock, tokens: 10, lastRefill: t0}
}

func (m *monitorSim) Write(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.clock()
	for _, line := range strings.Split(strings.TrimSuffix(string(p), "\n"), "\n") {
		if line == "" {
			continue
		}
		if len(m.batchLines) > 0 && now.Sub(m.batchStart) >= 200*time.Millisecond {
			m.flushLocked(m.batchStart.Add(200 * time.Millisecond))
		}
		if len(m.batchLines) == 0 {
			m.batchStart = now
		}
		m.batchLines = append(m.batchLines, line)
	}
	return len(p), nil
}

func (m *monitorSim) flush() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.batchLines) > 0 {
		m.flushLocked(m.batchStart.Add(200 * time.Millisecond))
	}
}

func (m *monitorSim) flushLocked(at time.Time) {
	if elapsed := at.Sub(m.lastRefill); elapsed > 0 {
		m.tokens = min(10.0, m.tokens+elapsed.Seconds()/2.0)
		m.lastRefill = at
	}
	joined := strings.Join(m.batchLines, "\n")
	m.batchLines = nil
	if m.tokens < 1.0 {
		m.dropped++
		return
	}
	m.tokens -= 1.0
	if units := len(utf16.Encode([]rune(joined))); units > 3000 {
		m.cut++
	}
	m.delivered = append(m.delivered, joined)
}

// paceClock is a deterministic clock whose reported time can optionally be
// rounded down to step (e.g. 15.6 ms on Windows) while real time stays exact.
type paceClock struct {
	mu     sync.Mutex
	real   time.Time
	step   time.Duration
	sleeps []time.Duration
}

func newPaceClock(start time.Time, step time.Duration) *paceClock {
	return &paceClock{real: start, step: step}
}

func (c *paceClock) nowReal() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.real
}

func (c *paceClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.step <= 0 {
		return c.real
	}
	ns := c.real.UnixNano()
	step := int64(c.step)
	q := (ns / step) * step
	return time.Unix(0, q).UTC()
}

func (c *paceClock) advance(d time.Duration) {
	c.mu.Lock()
	c.real = c.real.Add(d)
	c.mu.Unlock()
}

func (c *paceClock) sleep(ctx context.Context, d time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	c.mu.Lock()
	c.sleeps = append(c.sleeps, d)
	c.real = c.real.Add(d)
	c.mu.Unlock()
	return true
}

func (c *paceClock) sleepCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.sleeps)
}

func mustMarshalEvent(t *testing.T, ev envelope.Event) string {
	t.Helper()
	raw, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestWatchMonitorPacesSteadyStreamAndBursts(t *testing.T) {
	// Test both exact clock and Windows 15.6 ms quantized clock with a worst-case
	// 15.5 ms initial phase offset inside a tick.
	for _, clockCase := range []struct {
		name   string
		step   time.Duration
		offset time.Duration
	}{
		{"exact", 0, 0},
		{"windows-15.6ms", 15600 * time.Microsecond, 15500 * time.Microsecond},
	} {
		t.Run(clockCase.name, func(t *testing.T) {
			t.Run("steady-40-at-1s", func(t *testing.T) {
				clk := newPaceClock(time.Unix(1000, 0).Add(clockCase.offset), clockCase.step)
				sim := newMonitorSim(clk.nowReal)
				w := &watcher{
					identityOff: true,
					a:           &app{ctx: context.Background(), stdout: sim, stderr: io.Discard},
					forMonitor:  true,
					seen:        newDedupe(dedupeWindow),
					names:       map[string]string{},
					now:         clk.now,
					sleep:       clk.sleep,
				}
				for i := range 40 {
					if i > 0 {
						clk.advance(time.Second)
					}
					ev := hookEvent(i+1, fmt.Sprintf("msg-%02d steady text", i))
					if err := w.handle(ev.Type, mustMarshalEvent(t, ev), false); err != nil {
						t.Fatalf("event %d: %v", i, err)
					}
				}
				sim.flush()
				if sim.dropped != 0 || sim.cut != 0 {
					t.Fatalf("monitor lost or cut notifications: dropped=%d cut=%d batches=%d sleeps=%d",
						sim.dropped, sim.cut, len(sim.delivered), clk.sleepCount())
				}
				joined := strings.Join(sim.delivered, "\n")
				for i := range 40 {
					if !strings.Contains(joined, fmt.Sprintf("msg-%02d", i)) {
						t.Fatalf("missing msg-%02d in delivered notifications", i)
					}
				}
			})

			t.Run("burst-40-at-once", func(t *testing.T) {
				clk := newPaceClock(time.Unix(1000, 0).Add(clockCase.offset), clockCase.step)
				sim := newMonitorSim(clk.nowReal)
				w := &watcher{
					identityOff: true,
					a:           &app{ctx: context.Background(), stdout: sim, stderr: io.Discard},
					forMonitor:  true,
					seen:        newDedupe(dedupeWindow),
					names:       map[string]string{},
					now:         clk.now,
					sleep:       clk.sleep,
				}
				body := strings.Repeat("x", 220)
				for i := range 40 {
					ev := hookEvent(i+1, fmt.Sprintf("atonce-%02d %s", i, body))
					if err := w.handle(ev.Type, mustMarshalEvent(t, ev), false); err != nil {
						t.Fatalf("event %d: %v", i, err)
					}
				}
				sim.flush()
				if sim.dropped != 0 || sim.cut != 0 {
					t.Fatalf("monitor lost or cut burst: dropped=%d cut=%d batches=%d", sim.dropped, sim.cut, len(sim.delivered))
				}
				joined := strings.Join(sim.delivered, "\n")
				for i := range 40 {
					if !strings.Contains(joined, fmt.Sprintf("atonce-%02d", i)) {
						t.Fatalf("missing atonce-%02d", i)
					}
				}
			})

			t.Run("backlog-300-via-replay", func(t *testing.T) {
				const n = 300
				page := make([]envelope.Event, n)
				body := strings.Repeat("z", 225)
				for i := range n {
					page[i] = hookEvent(i+1, fmt.Sprintf("bl-%03d %s", i, body))
				}
				h := newBatchHub(t, `[]`, page...)
				clk := newPaceClock(time.Unix(1000, 0).Add(clockCase.offset), clockCase.step)
				sim := newMonitorSim(clk.nowReal)
				w := &watcher{
					identityOff: true,
					a:           &app{ctx: context.Background(), stdout: sim, stderr: io.Discard},
					c:           newClient(h.URL, "test"),
					forMonitor:  true,
					seen:        newDedupe(dedupeWindow),
					names:       map[string]string{},
					now:         clk.now,
					sleep:       clk.sleep,
				}
				if err := w.replay(); err != nil {
					t.Fatalf("replay: %v", err)
				}
				sim.flush()
				if sim.dropped != 0 || sim.cut != 0 {
					t.Fatalf("backlog replay: dropped=%d cut=%d batches=%d sleeps=%d",
						sim.dropped, sim.cut, len(sim.delivered), clk.sleepCount())
				}
				joined := strings.Join(sim.delivered, "\n")
				for i := range n {
					if !strings.Contains(joined, fmt.Sprintf("bl-%03d", i)) {
						t.Fatalf("missing bl-%03d", i)
					}
				}
			})
		})
	}
}

func TestWatchMonitorPacesNonDeliveriesAndSystemLines(t *testing.T) {
	clk := newPaceClock(time.Unix(1000, 0), 0)
	sim := newMonitorSim(clk.nowReal)
	w := &watcher{
		identityOff: true,
		a:           &app{ctx: context.Background(), stdout: sim, stderr: io.Discard},
		forMonitor:  true,
		seen:        newDedupe(dedupeWindow),
		names:       map[string]string{},
		now:         clk.now,
		sleep:       clk.sleep,
	}
	// Mix receipts, presence, reactions, system lines and deliveries at 1/s.
	for i := range 40 {
		if i > 0 {
			clk.advance(time.Second)
		}
		switch i % 4 {
		case 0:
			ev := envelope.Event{Cursor: fmt.Sprintf("e1.%d", i+1), Type: "receipt",
				Data: json.RawMessage(fmt.Sprintf(`{"delivery_id":"dly_%d","state":"processed","by":"peer_a","note":"r%02d"}`, i, i))}
			if err := w.handle(ev.Type, mustMarshalEvent(t, ev), false); err != nil {
				t.Fatal(err)
			}
		case 1:
			ev := envelope.Event{Cursor: fmt.Sprintf("e1.%d", i+1), Type: "presence",
				Data: json.RawMessage(fmt.Sprintf(`{"peer_id":"peer_a","state":"working","note":"p%02d"}`, i))}
			if err := w.handle(ev.Type, mustMarshalEvent(t, ev), false); err != nil {
				t.Fatal(err)
			}
		case 2:
			w.systemLine("hub_moved", fmt.Sprintf("sys-%02d moved", i))
		case 3:
			ev := hookEvent(i+1, fmt.Sprintf("d%02d", i))
			if err := w.handle(ev.Type, mustMarshalEvent(t, ev), false); err != nil {
				t.Fatal(err)
			}
		}
	}
	sim.flush()
	if sim.dropped != 0 || sim.cut != 0 {
		t.Fatalf("mixed stream dropped=%d cut=%d sleeps=%d", sim.dropped, sim.cut, clk.sleepCount())
	}
	if clk.sleepCount() == 0 {
		t.Fatal("expected pacing sleeps for 40 mixed events at 1/s")
	}

	// With --deliveries-only, skipped non-delivery events must not pace.
	clk2 := newPaceClock(time.Unix(1000, 0), 0)
	w2 := &watcher{
		identityOff:    true,
		a:              &app{ctx: context.Background(), stdout: io.Discard, stderr: io.Discard},
		forMonitor:     true,
		deliveriesOnly: true,
		seen:           newDedupe(dedupeWindow),
		names:          map[string]string{},
		now:            clk2.now,
		sleep:          clk2.sleep,
	}
	for i := range 5 {
		clk2.advance(500 * time.Millisecond)
		ev := presenceEvent(i+1, "peer_a")
		if err := w2.handle(ev.Type, mustMarshalEvent(t, ev), false); err != nil {
			t.Fatal(err)
		}
	}
	if clk2.sleepCount() != 0 {
		t.Fatalf("skipped non-deliveries slept %d times, want 0", clk2.sleepCount())
	}
}

func TestWatchMonitorOversizedSingleLineAndSurrogatePairs(t *testing.T) {
	clk := newPaceClock(time.Unix(1000, 0), 0)
	out := new(hookWatchOutput)
	w := &watcher{
		identityOff: true,
		a:           &app{ctx: context.Background(), stdout: out, stderr: io.Discard},
		forMonitor:  true,
		seen:        newDedupe(dedupeWindow),
		names:       map[string]string{},
		now:         clk.now,
		sleep:       clk.sleep,
	}

	// First line is oversized (4,000 runes > 2,900 units): prints immediately and whole.
	big := strings.Repeat("a", 4000)
	ev1 := hookEvent(1, big)
	if err := w.handle(ev1.Type, mustMarshalEvent(t, ev1), false); err != nil {
		t.Fatal(err)
	}
	if clk.sleepCount() != 0 {
		t.Fatalf("first oversized line slept %d times, want 0", clk.sleepCount())
	}
	if !strings.Contains(out.String(), big) {
		t.Fatal("oversized line was truncated")
	}

	// Next tiny line arriving 10 ms later must NOT join the oversized line's batch.
	clk.advance(10 * time.Millisecond)
	ev2 := hookEvent(2, "after-big")
	if err := w.handle(ev2.Type, mustMarshalEvent(t, ev2), false); err != nil {
		t.Fatal(err)
	}
	if clk.sleepCount() != 1 {
		t.Fatalf("line after oversized line slept %d times, want 1", clk.sleepCount())
	}

	// Surrogate pairs: 1,500 non-BMP runes = 3,000 UTF-16 code units (> 2,900)
	// must NOT join the batch started by ev2 10 ms earlier.
	clk.advance(10 * time.Millisecond)
	ev3 := hookEvent(3, strings.Repeat("😀", 1500))
	if err := w.handle(ev3.Type, mustMarshalEvent(t, ev3), false); err != nil {
		t.Fatal(err)
	}
	if clk.sleepCount() != 2 {
		t.Fatalf("surrogate-pair line slept %d times total, want 2", clk.sleepCount())
	}
}

func TestWatchMonitorFirstAndQuietTimeImmediate(t *testing.T) {
	clk := newPaceClock(time.Unix(1000, 0), 0)
	w := &watcher{
		identityOff: true,
		a:           &app{ctx: context.Background(), stdout: io.Discard, stderr: io.Discard},
		forMonitor:  true,
		seen:        newDedupe(dedupeWindow),
		names:       map[string]string{},
		now:         clk.now,
		sleep:       clk.sleep,
	}
	ev1 := hookEvent(1, "first")
	if err := w.handle(ev1.Type, mustMarshalEvent(t, ev1), false); err != nil {
		t.Fatal(err)
	}
	if clk.sleepCount() != 0 {
		t.Fatalf("first line slept %d times, want 0", clk.sleepCount())
	}
	// After quiet time (5 s), next line goes out immediately too.
	clk.advance(5 * time.Second)
	ev2 := hookEvent(2, "after-quiet")
	if err := w.handle(ev2.Type, mustMarshalEvent(t, ev2), false); err != nil {
		t.Fatal(err)
	}
	if clk.sleepCount() != 0 {
		t.Fatalf("line after quiet time slept %d times, want 0", clk.sleepCount())
	}
}

func TestWatchNonMonitorAndOnceNeverPace(t *testing.T) {
	for _, tc := range []struct {
		name       string
		forMonitor bool
		json       bool
		once       bool
	}{
		{"plain", false, false, false},
		{"json-monitor", true, true, false},
		{"once-monitor", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := newPaceClock(time.Unix(1000, 0), 0)
			w := &watcher{
				identityOff: true,
				a:           &app{ctx: context.Background(), stdout: io.Discard, stderr: io.Discard, json: tc.json},
				forMonitor:  tc.forMonitor,
				once:        tc.once,
				seen:        newDedupe(dedupeWindow),
				names:       map[string]string{},
				now:         clk.now,
				sleep:       clk.sleep,
			}
			for i := range 5 {
				if i > 0 {
					clk.advance(500 * time.Millisecond)
				}
				ev := hookEvent(i+1, fmt.Sprintf("m%d", i))
				err := w.handle(ev.Type, mustMarshalEvent(t, ev), false)
				if err != nil {
					t.Fatalf("event %d: %v", i, err)
				}
			}
			if clk.sleepCount() != 0 {
				t.Fatalf("%s slept %d times, want 0", tc.name, clk.sleepCount())
			}
		})
	}
}

// While the watch waits to pace a delivery, it must not hold the state lock
// and must not have marked the delivery as shown yet. If a hook runs during
// that wait and shows the delivery, the watch must not show it a second time
// and must not waste a pacing slot on the skipped line.
func TestWatchMonitorHookDuringPaceWaitNoDuplicateNoLockHeld(t *testing.T) {
	f := newDisplayFixture(t)
	ev1 := hookEvent(1, "first-msg")
	ev2 := hookEvent(2, "hook-takes-this")
	ev3 := hookEvent(3, "third-msg")
	f.mu.Lock()
	f.evs = []envelope.Event{ev1, ev2, ev3}
	f.mu.Unlock()

	clk := newPaceClock(time.Unix(1000, 0), 0)
	out := new(hookWatchOutput)
	hookRan := false
	w := &watcher{
		identityOff: true,
		a:           &app{ctx: t.Context(), stdout: out, stderr: io.Discard, getenv: func(k string) string { return f.env[k] }},
		c:           newClient(f.hub, "vn_peer_test"),
		name:        "p",
		forMonitor:  true,
		shown:       &stateFile{path: f.path},
		identity:    &hookIdentity{Hub: f.hub, Caller: "peer_test", Cred: hookCredential("vn_peer_test")},
		seen:        newDedupe(dedupeWindow),
		names:       map[string]string{},
		now:         clk.now,
		sleep: func(ctx context.Context, d time.Duration) bool {
			// While waiting to print ev2, verify state lock is free and ev2 is
			// NOT marked displayed yet, then run a real hook that claims and
			// displays ev2.
			if !hookRan {
				hookRan = true
				s := readHookState(t, f.path)
				if slices.Contains(s.Displayed, "dly_2") {
					t.Error("dly_2 was marked displayed before being printed")
				}
				// Lock must be immediately acquirable (watch must not hold it).
				lockCtx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
				unlock, err := lockPath(lockCtx, f.path+".lock")
				cancel()
				if err != nil {
					t.Errorf("state lock held while pacing: %v", err)
				} else {
					unlock()
				}
				got, errs := runHook(t, f.env, "--event", "user-prompt")
				if !strings.Contains(got, "hook-takes-this") {
					t.Errorf("hook during pace wait did not display ev2: stdout=%q stderr=%q", got, errs)
				}
			}
			return clk.sleep(ctx, d)
		},
	}

	// Print ev1 immediately at t=1000s.
	if err := w.handle(ev1.Type, mustMarshalEvent(t, ev1), false); err != nil {
		t.Fatal(err)
	}
	// ev2 arrives at t=1000.5s: triggers pace wait, during which hook shows ev2.
	clk.advance(500 * time.Millisecond)
	if err := w.handle(ev2.Type, mustMarshalEvent(t, ev2), false); err != nil {
		t.Fatal(err)
	}
	if !hookRan {
		t.Fatal("expected pace wait before ev2")
	}
	if strings.Contains(out.String(), "hook-takes-this") {
		t.Fatalf("watch duplicated delivery already shown by hook: %q", out.String())
	}
	// ev3 arrives 10 ms later (at t=1002.01s+): because ev2 was not printed,
	// ev3 must go out immediately without another pace wait.
	sleepsBefore := clk.sleepCount()
	clk.advance(10 * time.Millisecond)
	// Ensure hook did not already display ev3 in the earlier run: use a fresh event ev4.
	ev4 := hookEvent(4, "fourth-msg")
	if err := w.handle(ev4.Type, mustMarshalEvent(t, ev4), false); err != nil {
		t.Fatal(err)
	}
	if clk.sleepCount() != sleepsBefore {
		t.Fatalf("skipped delivery consumed a pacing slot: sleeps went %d -> %d", sleepsBefore, clk.sleepCount())
	}
	if !strings.Contains(out.String(), "fourth-msg") {
		t.Fatalf("ev4 was not printed: %q", out.String())
	}
}

// Ctrl-C during a pace wait must abort without printing, marking displayed,
// or queueing an ack for the waiting event.
func TestWatchMonitorCancelDuringPaceWaitNeverPrintsOrAcks(t *testing.T) {
	f := newDisplayFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	clk := newPaceClock(time.Unix(1000, 0), 0)
	out := new(hookWatchOutput)
	w := &watcher{
		identityOff: true,
		a:           &app{ctx: ctx, stdout: out, stderr: io.Discard, getenv: func(k string) string { return f.env[k] }},
		c:           newClient(f.hub, "vn_peer_test"),
		name:        "p",
		forMonitor:  true,
		autoAck:     true,
		shown:       &stateFile{path: f.path},
		identity:    &hookIdentity{Hub: f.hub, Caller: "peer_test", Cred: hookCredential("vn_peer_test")},
		seen:        newDedupe(dedupeWindow),
		names:       map[string]string{},
		now:         clk.now,
		sleep: func(sctx context.Context, d time.Duration) bool {
			cancel()
			return false
		},
	}

	ev1 := hookEvent(1, "printed-one")
	if err := w.handle(ev1.Type, mustMarshalEvent(t, ev1), false); err != nil {
		t.Fatal(err)
	}
	clk.advance(500 * time.Millisecond)
	ev2 := hookEvent(2, "cancelled-two")
	err := w.handle(ev2.Type, mustMarshalEvent(t, ev2), false)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("handle during cancel = %v, want context.Canceled", err)
	}
	if strings.Contains(out.String(), "cancelled-two") {
		t.Fatalf("cancelled event was printed: %q", out.String())
	}
	if w.pendingAck == ev2.Cursor {
		t.Fatalf("cancelled event was queued for ack: %q", w.pendingAck)
	}
	s := readHookState(t, f.path)
	if slices.Contains(s.Displayed, "dly_2") {
		t.Fatal("cancelled event was recorded as displayed")
	}
	// Any ack that reached the hub must never be past ev1.
	select {
	case cur := <-f.acks:
		if cur != ev1.Cursor {
			t.Fatalf("acked %q, want at most %q", cur, ev1.Cursor)
		}
	default:
	}
}

// If the SSE connection drops while the watch is waiting to pace an already-
// received event, the watch finishes printing that event, advances its cursor
// to it, and reconnects from there without loss or duplication.
func TestWatchMonitorLostConnectionDuringPaceWait(t *testing.T) {
	connNum := 0
	var lastIDs []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/peers" {
			fmt.Fprint(w, `{"peers":[]}`)
			return
		}
		if r.URL.Path == "/v1/ack" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		mu.Lock()
		connNum++
		n := connNum
		lastIDs = append(lastIDs, r.Header.Get("Last-Event-ID"))
		mu.Unlock()
		switch n {
		case 1:
			w.Header().Set("Content-Type", "text/event-stream")
			for i := 1; i <= 2; i++ {
				ev := hookEvent(i, fmt.Sprintf("drop-%d %s", i, strings.Repeat("q", 2000)))
				raw, _ := json.Marshal(ev)
				fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", ev.Cursor, ev.Type, raw)
			}
			// Server drops the connection immediately after writing both frames.
		case 2:
			w.Header().Set("Content-Type", "text/event-stream")
			ev := hookEvent(3, "after-reconnect")
			raw, _ := json.Marshal(ev)
			fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", ev.Cursor, ev.Type, raw)
		default:
			w.WriteHeader(http.StatusNoContent) // end watch
		}
	}))
	defer srv.Close()

	clk := newPaceClock(time.Unix(1000, 0), 0)
	out := new(hookWatchOutput)
	w := &watcher{
		identityOff: true,
		a:           &app{ctx: context.Background(), stdout: out, stderr: io.Discard},
		c:           newClient(srv.URL, "test"),
		forMonitor:  true,
		replayed:    true,
		seen:        newDedupe(dedupeWindow),
		names:       map[string]string{},
		now:         clk.now,
		sleep:       clk.sleep,
	}
	if err := w.run(); !errors.Is(err, errPeerDisabled) {
		t.Fatalf("run = %v, want errPeerDisabled", err)
	}
	if clk.sleepCount() == 0 {
		t.Fatal("expected pace wait between two 2000-char frames")
	}
	for _, want := range []string{"drop-1", "drop-2", "after-reconnect"} {
		if strings.Count(out.String(), want) != 1 {
			t.Fatalf("want %q once in stdout:\n%s", want, out.String())
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(lastIDs) < 2 || lastIDs[1] != "e1.2" {
		t.Fatalf("reconnect Last-Event-IDs = %v, want second connection at e1.2", lastIDs)
	}
}

// During a paced --auto-ack backlog, printed batches may be acknowledged
// before sleeping, and a waiting event is never acknowledged before it prints.
func TestWatchMonitorAutoAckOnlyFlushesPrintedBeforePaceWait(t *testing.T) {
	f := newDisplayFixture(t)
	clk := newPaceClock(time.Unix(1000, 0), 0)
	out := new(hookWatchOutput)
	var ackedDuringSleep string
	w := &watcher{
		identityOff: true,
		a:           &app{ctx: t.Context(), stdout: out, stderr: io.Discard, getenv: func(k string) string { return f.env[k] }},
		c:           newClient(f.hub, "vn_peer_test"),
		name:        "p",
		forMonitor:  true,
		autoAck:     true,
		shown:       &stateFile{path: f.path},
		identity:    &hookIdentity{Hub: f.hub, Caller: "peer_test", Cred: hookCredential("vn_peer_test")},
		seen:        newDedupe(dedupeWindow),
		names:       map[string]string{},
		now:         clk.now,
		sleep: func(ctx context.Context, d time.Duration) bool {
			select {
			case cur := <-f.acks:
				ackedDuringSleep = cur
			default:
			}
			if strings.Contains(out.String(), "second-line") {
				t.Error("second-line was printed before pace wait finished")
			}
			return clk.sleep(ctx, d)
		},
	}
	ev1 := hookEvent(1, "first-line")
	if err := w.handle(ev1.Type, mustMarshalEvent(t, ev1), false); err != nil {
		t.Fatal(err)
	}
	clk.advance(500 * time.Millisecond)
	ev2 := hookEvent(2, "second-line")
	if err := w.handle(ev2.Type, mustMarshalEvent(t, ev2), false); err != nil {
		t.Fatal(err)
	}
	if ackedDuringSleep != ev1.Cursor {
		t.Fatalf("acked before sleeping for ev2 = %q, want %q", ackedDuringSleep, ev1.Cursor)
	}
	if w.pendingAck != ev2.Cursor {
		t.Fatalf("pendingAck after ev2 printed = %q, want %q", w.pendingAck, ev2.Cursor)
	}
}

// A scheduled hub move falling due during a real pace wait interrupts the wait
// with errMoveDue without printing the waiting event early.
func TestWatchMonitorMoveDueInterruptsPaceWait(t *testing.T) {
	out := new(hookWatchOutput)
	moveC := make(chan time.Time, 1)
	w := &watcher{
		identityOff: true,
		a:           &app{ctx: context.Background(), stdout: out, stderr: io.Discard},
		forMonitor:  true,
		seen:        newDedupe(dedupeWindow),
		names:       map[string]string{},
		moveC:       moveC,
	}
	ev1 := hookEvent(1, strings.Repeat("a", 2000))
	if err := w.handle(ev1.Type, mustMarshalEvent(t, ev1), false); err != nil {
		t.Fatal(err)
	}
	moveC <- time.Now()
	ev2 := hookEvent(2, strings.Repeat("b", 2000))
	err := w.handle(ev2.Type, mustMarshalEvent(t, ev2), false)
	if !errors.Is(err, errMoveDue) {
		t.Fatalf("handle with move due = %v, want errMoveDue", err)
	}
	if strings.Contains(out.String(), "bbbb") {
		t.Fatalf("event was printed despite move due: %q", out.String())
	}
}

// utf16LineUnits must match unicode/utf16 on ASCII, BMP and non-BMP runes.
func TestUTF16LineUnitsMatchesStdlib(t *testing.T) {
	for _, s := range []string{"", "hello", "éü日本語", "a😀b🚀c", string([]byte{0xff, 'x', 0xfe})} {
		want := len(utf16.Encode([]rune(s))) + 1
		if got := utf16LineUnits(s); got != want {
			t.Errorf("utf16LineUnits(%q) = %d, want %d", s, got, want)
		}
	}
}
