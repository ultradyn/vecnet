package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/testhub"
)

// monitorSim models Claude Code's Monitor notification coalescer and rate
// limiter: lines written within 200 ms (counted from the batch's first line,
// or from its last line when debounce is true) are joined with "\n" into one
// notification (cut at 3,000 UTF-16 code units), and notifications spend from
// a burst of 10 refilling at 1 per 2 s.
type monitorSim struct {
	mu       sync.Mutex
	clock    func() time.Time
	debounce bool

	batchStart time.Time
	batchLast  time.Time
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

func newMonitorSimDebounce(clock func() time.Time) *monitorSim {
	t0 := clock()
	return &monitorSim{clock: clock, debounce: true, tokens: 10, lastRefill: t0}
}

func (m *monitorSim) windowRef() time.Time {
	if m.debounce {
		return m.batchLast
	}
	return m.batchStart
}

func (m *monitorSim) Write(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.clock()
	for _, line := range strings.Split(strings.TrimSuffix(string(p), "\n"), "\n") {
		if line == "" {
			continue
		}
		if len(m.batchLines) > 0 && now.Sub(m.windowRef()) >= 200*time.Millisecond {
			m.flushLocked(m.windowRef().Add(200 * time.Millisecond))
		}
		if len(m.batchLines) == 0 {
			m.batchStart = now
		}
		m.batchLast = now
		m.batchLines = append(m.batchLines, line)
	}
	return len(p), nil
}

func (m *monitorSim) flush() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.batchLines) > 0 {
		m.flushLocked(m.windowRef().Add(200 * time.Millisecond))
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
	sim := newMonitorSim(clk.nowReal)
	out := new(hookWatchOutput)
	w := &watcher{
		identityOff: true,
		a:           &app{ctx: context.Background(), stdout: io.MultiWriter(out, sim), stderr: io.Discard},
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
	sim.flush()
	if sim.cut != 0 || sim.dropped != 0 {
		t.Fatalf("monitor lost or cut frames around reconnect: cut=%d dropped=%d batches=%d sleeps=%d",
			sim.cut, sim.dropped, len(sim.delivered), clk.sleepCount())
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

type paceDelayWriter struct {
	inner  io.Writer
	before func()
	after  func()
}

func (d *paceDelayWriter) Write(p []byte) (int, error) {
	if d.before != nil {
		d.before()
	}
	n, err := d.inner.Write(p)
	if d.after != nil {
		d.after()
	}
	return n, err
}

// When a joining line crosses the 150 ms join window during I/O or a Windows
// clock tick, it must keep accumulating into the batch and close it rather
// than resetting pace state while the Monitor's 200 ms window is still open.
func TestWatchMonitorPaceWriteDelayOverflowCut(t *testing.T) {
	t.Run("6ms-io-delay-crosses-150ms", func(t *testing.T) {
		clk := newPaceClock(time.Unix(1000, 0), 0)
		sim := newMonitorSim(clk.nowReal)
		dw := &paceDelayWriter{inner: sim, before: func() { clk.advance(6 * time.Millisecond) }}
		w := &watcher{
			identityOff: true,
			a:           &app{ctx: context.Background(), stdout: dw, stderr: io.Discard},
			forMonitor:  true,
			seen:        newDedupe(dedupeWindow),
			names:       map[string]string{},
			now:         clk.now,
			sleep:       clk.sleep,
		}
		ev1 := hookEvent(1, strings.Repeat("a", 1450))
		ev2 := hookEvent(2, strings.Repeat("b", 1350))
		ev3 := hookEvent(3, strings.Repeat("c", 1350))
		if err := w.handle(ev1.Type, mustMarshalEvent(t, ev1), false); err != nil {
			t.Fatal(err)
		}
		clk.advance(145 * time.Millisecond)
		if err := w.handle(ev2.Type, mustMarshalEvent(t, ev2), false); err != nil {
			t.Fatal(err)
		}
		clk.advance(10 * time.Millisecond)
		if err := w.handle(ev3.Type, mustMarshalEvent(t, ev3), false); err != nil {
			t.Fatal(err)
		}
		sim.flush()
		if sim.cut != 0 || sim.dropped != 0 {
			t.Fatalf("Monitor cut=%d dropped=%d batches=%d sleeps=%d", sim.cut, sim.dropped, len(sim.delivered), clk.sleepCount())
		}
	})

	for _, tc := range []struct {
		name string
		step time.Duration
	}{
		{"windows-15.6ms", 15600 * time.Microsecond},
		{"windows-15.625ms", 15625 * time.Microsecond},
	} {
		t.Run(tc.name+"-tick-crosses-150ms-with-1ms-io", func(t *testing.T) {
			step := tc.step
			start := time.Unix(0, (int64(1000*time.Second)/int64(step))*int64(step)).UTC()
			clk := newPaceClock(start, step)
			sim := newMonitorSim(clk.nowReal)
			dw := &paceDelayWriter{inner: sim, before: func() { clk.advance(1 * time.Millisecond) }}
			w := &watcher{
				identityOff: true,
				a:           &app{ctx: context.Background(), stdout: dw, stderr: io.Discard},
				forMonitor:  true,
				seen:        newDedupe(dedupeWindow),
				names:       map[string]string{},
				now:         clk.now,
				sleep:       clk.sleep,
			}
			ev1 := hookEvent(1, strings.Repeat("a", 1450))
			ev2 := hookEvent(2, strings.Repeat("b", 1350))
			ev3 := hookEvent(3, strings.Repeat("c", 1350))
			if err := w.handle(ev1.Type, mustMarshalEvent(t, ev1), false); err != nil {
				t.Fatal(err)
			}
			// Put real time just under 10 ticks so the quantized clock reads 9 ticks (< 150 ms)
			// before the 1 ms write and 10 ticks (>= 150 ms) after it.
			clk.advance(10*step - 1500*time.Microsecond)
			if err := w.handle(ev2.Type, mustMarshalEvent(t, ev2), false); err != nil {
				t.Fatal(err)
			}
			clk.advance(1 * time.Millisecond)
			if err := w.handle(ev3.Type, mustMarshalEvent(t, ev3), false); err != nil {
				t.Fatal(err)
			}
			sim.flush()
			if sim.cut != 0 || sim.dropped != 0 {
				t.Fatalf("%s: Monitor cut=%d dropped=%d batches=%d sleeps=%d", tc.name, sim.cut, sim.dropped, len(sim.delivered), clk.sleepCount())
			}
		})
	}

	t.Run("25ms-pre-write-delay-3-lines", func(t *testing.T) {
		clk := newPaceClock(time.Unix(1000, 0), 0)
		sim := newMonitorSim(clk.nowReal)
		dw := &paceDelayWriter{inner: sim, before: func() { clk.advance(25 * time.Millisecond) }}
		w := &watcher{
			identityOff: true,
			a:           &app{ctx: context.Background(), stdout: dw, stderr: io.Discard},
			forMonitor:  true,
			seen:        newDedupe(dedupeWindow),
			names:       map[string]string{},
			now:         clk.now,
			sleep:       clk.sleep,
		}
		body := strings.Repeat("a", 1350)
		ev1 := hookEvent(1, "L1-"+body)
		if err := w.handle(ev1.Type, mustMarshalEvent(t, ev1), false); err != nil {
			t.Fatal(err)
		}
		clk.advance(135 * time.Millisecond)
		ev2 := hookEvent(2, "L2-"+body)
		if err := w.handle(ev2.Type, mustMarshalEvent(t, ev2), false); err != nil {
			t.Fatal(err)
		}
		clk.advance(5 * time.Millisecond)
		ev3 := hookEvent(3, "L3-"+body)
		if err := w.handle(ev3.Type, mustMarshalEvent(t, ev3), false); err != nil {
			t.Fatal(err)
		}
		sim.flush()
		if sim.cut != 0 || sim.dropped != 0 {
			t.Fatalf("Monitor cut=%d dropped=%d delivered=%d sleeps=%d", sim.cut, sim.dropped, len(sim.delivered), clk.sleepCount())
		}
	})
}

// No arrival pattern or disk I/O delay may slide a batch start forward without
// sleeping and exhaust the Monitor's notification burst.
func TestWatchMonitorPaceSlidingWindowAndDiskLatency(t *testing.T) {
	for _, tc := range []struct {
		name string
		step time.Duration
		gap  time.Duration
	}{
		{"exact", 0, 148 * time.Millisecond},
		{"windows-15.625ms", 15625 * time.Microsecond, 154 * time.Millisecond},
	} {
		t.Run("sliding-"+tc.name, func(t *testing.T) {
			clk := newPaceClock(time.Unix(1000, 0), tc.step)
			sim := newMonitorSim(clk.nowReal)
			dw := &paceDelayWriter{inner: sim, before: func() { clk.advance(5 * time.Millisecond) }}
			w := &watcher{
				identityOff: true,
				a:           &app{ctx: context.Background(), stdout: dw, stderr: io.Discard},
				forMonitor:  true,
				seen:        newDedupe(dedupeWindow),
				names:       map[string]string{},
				now:         clk.now,
				sleep:       clk.sleep,
			}
			for i := range 40 {
				if i > 0 {
					clk.advance(tc.gap)
				}
				ev := hookEvent(i+1, fmt.Sprintf("slide-%02d", i))
				if err := w.handle(ev.Type, mustMarshalEvent(t, ev), false); err != nil {
					t.Fatal(err)
				}
			}
			sim.flush()
			if sim.dropped != 0 || sim.cut != 0 {
				t.Fatalf("sliding window bypassed pacing: dropped=%d cut=%d batches=%d sleeps=%d",
					sim.dropped, sim.cut, len(sim.delivered), clk.sleepCount())
			}
		})

		t.Run("disk-latency-80ms-burst-"+tc.name, func(t *testing.T) {
			clk := newPaceClock(time.Unix(1000, 0), tc.step)
			sim := newMonitorSim(clk.nowReal)
			dw := &paceDelayWriter{
				inner:  sim,
				before: func() { clk.advance(35 * time.Millisecond) },
				after:  func() { clk.advance(45 * time.Millisecond) },
			}
			w := &watcher{
				identityOff: true,
				a:           &app{ctx: context.Background(), stdout: dw, stderr: io.Discard},
				forMonitor:  true,
				seen:        newDedupe(dedupeWindow),
				names:       map[string]string{},
				now:         clk.now,
				sleep:       clk.sleep,
			}
			for i := range 40 {
				ev := hookEvent(i+1, fmt.Sprintf("burst-%02d %s", i, strings.Repeat("x", 120)))
				if err := w.handle(ev.Type, mustMarshalEvent(t, ev), false); err != nil {
					t.Fatalf("event %d: %v", i, err)
				}
			}
			sim.flush()
			if sim.dropped != 0 || sim.cut != 0 {
				t.Fatalf("disk latency bypassed pacing: dropped=%d cut=%d delivered=%d sleeps=%d",
					sim.dropped, sim.cut, len(sim.delivered), clk.sleepCount())
			}
		})
	}
}

// firstWrite notes when the first line was written.
type firstWrite struct {
	io.Writer
	at time.Time
}

func (f *firstWrite) Write(b []byte) (int, error) {
	if f.at.IsZero() {
		f.at = time.Now()
	}
	return f.Writer.Write(b)
}

// Real wall clock + real stateFile + real flock contention from a concurrent
// hook holding state.lock across the 150 ms boundary must neither cut a
// notification nor emit two batches within 2 s.
func TestWatchMonitorPaceRealWallClockLockContention(t *testing.T) {
	f := newDisplayFixture(t)
	sim := newMonitorSim(time.Now)
	stdout := &firstWrite{Writer: sim}
	w := &watcher{
		identityOff: true,
		a:           &app{ctx: t.Context(), stdout: stdout, stderr: io.Discard, getenv: func(k string) string { return f.env[k] }},
		c:           newClient(f.hub, "vn_peer_test"),
		name:        "p",
		forMonitor:  true,
		shown:       &stateFile{path: f.path},
		identity:    &hookIdentity{Hub: f.hub, Caller: "peer_test", Cred: hookCredential("vn_peer_test")},
		seen:        newDedupe(dedupeWindow),
		names:       map[string]string{},
	}

	body := strings.Repeat("a", 1350)
	ev1 := hookEvent(1, "RW1-"+body)
	if err := w.handle(ev1.Type, mustMarshalEvent(t, ev1), false); err != nil {
		t.Fatal(err)
	}
	// From the write, not from the call: saving the event can take longer than the 150 ms.
	if rem := 130*time.Millisecond - time.Since(stdout.at); rem > 0 {
		time.Sleep(rem)
	}
	unlock, err := lockPath(t.Context(), f.path+".lock")
	if err != nil {
		t.Fatalf("lockPath: %v", err)
	}
	go func() {
		time.Sleep(40 * time.Millisecond)
		unlock()
	}()
	ev2 := hookEvent(2, "RW2-"+body)
	if err := w.handle(ev2.Type, mustMarshalEvent(t, ev2), false); err != nil {
		t.Fatal(err)
	}
	ev3 := hookEvent(3, "RW3-"+body)
	if err := w.handle(ev3.Type, mustMarshalEvent(t, ev3), false); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(stdout.at)
	sim.flush()
	if sim.cut != 0 || (len(sim.delivered) > 1 && elapsed < 2*time.Second) {
		t.Fatalf("real wall-clock lock contention violated pacing: cut=%d delivered=%d elapsed=%v",
			sim.cut, len(sim.delivered), elapsed)
	}
}

// With a clock set backwards, pacing must not falsely join an expired batch
// and must never wait longer than two periods.
func TestWatchMonitorPaceClockSetBack(t *testing.T) {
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
	ev1 := hookEvent(1, "before-step-back")
	if err := w.handle(ev1.Type, mustMarshalEvent(t, ev1), false); err != nil {
		t.Fatal(err)
	}
	// Step clock backwards by 10 s.
	clk.advance(-10 * time.Second)
	ev2 := hookEvent(2, "after-step-back")
	if err := w.handle(ev2.Type, mustMarshalEvent(t, ev2), false); err != nil {
		t.Fatal(err)
	}
	clk.mu.Lock()
	sleeps := slices.Clone(clk.sleeps)
	clk.mu.Unlock()
	if len(sleeps) != 1 {
		t.Fatalf("expected 1 bounded sleep after clock step back, got %v", sleeps)
	}
	if sleeps[0] > 2*monitorBatchEvery {
		t.Fatalf("wait after clock step back = %v, want <= %v", sleeps[0], 2*monitorBatchEvery)
	}
	// After waiting and writing, normal pacing resumes with <= 1 period wait.
	clk.advance(500 * time.Millisecond)
	ev3 := hookEvent(3, "resumed")
	if err := w.handle(ev3.Type, mustMarshalEvent(t, ev3), false); err != nil {
		t.Fatal(err)
	}
	clk.mu.Lock()
	sleeps = slices.Clone(clk.sleeps)
	clk.mu.Unlock()
	if len(sleeps) != 2 || sleeps[1] > monitorBatchEvery {
		t.Fatalf("sleeps after recovery = %v, want second sleep <= %v", sleeps, monitorBatchEvery)
	}
	// Clock stepped backwards during a joining write closes the batch and caps
	// the following wait to two periods.
	t.Run("during-joining-write", func(t *testing.T) {
		clk := newPaceClock(time.Unix(1000, 0), 0)
		stepBack := false
		dw := &paceDelayWriter{
			inner: io.Discard,
			after: func() {
				if stepBack {
					stepBack = false
					clk.advance(-10 * time.Second)
				}
			},
		}
		w := &watcher{
			identityOff: true,
			a:           &app{ctx: context.Background(), stdout: dw, stderr: io.Discard},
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
		clk.advance(50 * time.Millisecond)
		stepBack = true
		ev2 := hookEvent(2, "joins-then-step-back")
		if err := w.handle(ev2.Type, mustMarshalEvent(t, ev2), false); err != nil {
			t.Fatal(err)
		}
		ev3 := hookEvent(3, "after-step-back-join")
		if err := w.handle(ev3.Type, mustMarshalEvent(t, ev3), false); err != nil {
			t.Fatal(err)
		}
		clk.mu.Lock()
		sleeps := slices.Clone(clk.sleeps)
		clk.mu.Unlock()
		if len(sleeps) != 1 || sleeps[0] > 2*monitorBatchEvery {
			t.Fatalf("sleeps after mid-write clock step back = %v, want 1 sleep <= %v", sleeps, 2*monitorBatchEvery)
		}
	})
}

// Randomized stress test: >= 500 seeds across exact and 15.625 ms Windows
// clocks, random arrivals, sizes up to 2,900 UTF-16 units, and 0..400 ms
// write delays, checked against both first-line and last-line (debounce)
// 200 ms Monitor coalescers.
func TestWatchMonitorPaceRandomDelaysBothSimModes(t *testing.T) {
	const seeds = 500
	const eventsPerSeed = 45
	for _, clockCase := range []struct {
		name string
		step time.Duration
	}{
		{"exact", 0},
		{"windows-15.625ms", 15625 * time.Microsecond},
	} {
		t.Run(clockCase.name, func(t *testing.T) {
			for seed := uint64(1); seed <= seeds; seed++ {
				rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
				var offset time.Duration
				if clockCase.step > 0 {
					offset = time.Duration(rng.Int64N(int64(clockCase.step)))
				}
				clk := newPaceClock(time.Unix(1000, 0).Add(offset), clockCase.step)
				simFirst := newMonitorSim(clk.nowReal)
				simLast := newMonitorSimDebounce(clk.nowReal)
				var preDelay, postDelay time.Duration
				dw := &paceDelayWriter{
					inner:  io.MultiWriter(simFirst, simLast),
					before: func() { clk.advance(preDelay) },
					after:  func() { clk.advance(postDelay) },
				}
				w := &watcher{
					identityOff: true,
					a:           &app{ctx: context.Background(), stdout: dw, stderr: io.Discard},
					forMonitor:  true,
					seen:        newDedupe(dedupeWindow),
					names:       map[string]string{},
					now:         clk.now,
					sleep:       clk.sleep,
				}
				regime := rng.IntN(4)
				for i := range eventsPerSeed {
					if i > 0 {
						var gap time.Duration
						switch regime {
						case 0: // bursts with occasional pauses
							if rng.IntN(6) == 0 {
								gap = time.Duration(rng.IntN(2500)) * time.Millisecond
							}
						case 1: // adversarial around 150 ms join window
							gap = time.Duration(100+rng.IntN(80)) * time.Millisecond
						case 2: // steady arrivals (200 ms..1500 ms)
							gap = time.Duration(200+rng.IntN(1300)) * time.Millisecond
						case 3: // full mix (0..3000 ms)
							if rng.IntN(3) != 0 {
								gap = time.Duration(rng.IntN(3000)) * time.Millisecond
							}
						}
						clk.advance(gap)
					}
					totalDelay := time.Duration(rng.IntN(401)) * time.Millisecond
					preDelay = time.Duration(rng.Int64N(int64(totalDelay) + 1))
					postDelay = totalDelay - preDelay

					// Choose body sizes covering tiny, medium (~1,000-1,450), and
					// near-limit lines while keeping the full rendered line <= 2,900 units.
					var pad int
					switch rng.IntN(4) {
					case 0:
						pad = rng.IntN(80)
					case 1:
						pad = 800 + rng.IntN(650)
					case 2:
						pad = 1300 + rng.IntN(1500)
					case 3:
						pad = rng.IntN(2800)
					}
					ev := hookEvent(i+1, fmt.Sprintf("s%d-%02d %s", seed, i, strings.Repeat("x", pad)))
					if utf16LineUnits(monitorLine(ev, nil)) > monitorBatchUnits {
						// Trim pad so the rendered line stays <= 2,900 units.
						over := utf16LineUnits(monitorLine(ev, nil)) - monitorBatchUnits
						ev = hookEvent(i+1, fmt.Sprintf("s%d-%02d %s", seed, i, strings.Repeat("x", max(0, pad-over))))
					}
					if err := w.handle(ev.Type, mustMarshalEvent(t, ev), false); err != nil {
						t.Fatalf("seed %d event %d: %v", seed, i, err)
					}
				}
				simFirst.flush()
				simLast.flush()
				if simFirst.cut != 0 || simFirst.dropped != 0 {
					t.Fatalf("seed %d (first-line sim): cut=%d dropped=%d batches=%d sleeps=%d",
						seed, simFirst.cut, simFirst.dropped, len(simFirst.delivered), clk.sleepCount())
				}
				if simLast.cut != 0 || simLast.dropped != 0 {
					t.Fatalf("seed %d (last-line sim): cut=%d dropped=%d batches=%d sleeps=%d",
						seed, simLast.cut, simLast.dropped, len(simLast.delivered), clk.sleepCount())
				}
				if got := strings.Count(strings.Join(simFirst.delivered, "\n"), "\n") + 1; got != eventsPerSeed {
					t.Fatalf("seed %d (first-line sim): delivered %d lines, want %d", seed, got, eventsPerSeed)
				}
				if got := strings.Count(strings.Join(simLast.delivered, "\n"), "\n") + 1; got != eventsPerSeed {
					t.Fatalf("seed %d (last-line sim): delivered %d lines, want %d", seed, got, eventsPerSeed)
				}
			}
		})
	}
}

// Ctrl-C or a scheduled hub move firing during a slow flushAck() — or already
// pending on an immediate-return path of paceWait — must abort before printing
// or queueing an ack.
func TestWatchMonitorPaceWaitAbortsOnCancelOrMoveBeforeOutput(t *testing.T) {
	t.Run("cancel-during-slow-flushAck", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		clk := newPaceClock(time.Unix(1000, 0), 0)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			clk.advance(2100 * time.Millisecond)
			cancel()
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()

		out := new(hookWatchOutput)
		w := &watcher{
			identityOff: true,
			a:           &app{ctx: ctx, stdout: out, stderr: io.Discard},
			c:           newClient(srv.URL, "test"),
			forMonitor:  true,
			autoAck:     true,
			seen:        newDedupe(dedupeWindow),
			names:       map[string]string{},
			now:         clk.now,
			sleep:       clk.sleep,
		}
		ev1 := hookEvent(1, "printed-one")
		if err := w.handle(ev1.Type, mustMarshalEvent(t, ev1), false); err != nil {
			t.Fatal(err)
		}
		clk.advance(500 * time.Millisecond)
		ev2 := presenceEvent(2, "peer_a")
		err := w.handle(ev2.Type, mustMarshalEvent(t, ev2), false)
		if !errors.Is(err, context.Canceled) || strings.Contains(out.String(), "peer_a") || w.pendingAck == ev2.Cursor {
			t.Fatalf("cancelled event printed or queued after Ctrl-C during flushAck: err=%v pendingAck=%q stdout=%q",
				err, w.pendingAck, out.String())
		}
	})

	t.Run("move-due-during-slow-flushAck", func(t *testing.T) {
		clk := newPaceClock(time.Unix(1000, 0), 0)
		moveC := make(chan time.Time, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			clk.advance(2100 * time.Millisecond)
			moveC <- clk.nowReal()
			w.WriteHeader(http.StatusNoContent)
		}))
		defer srv.Close()

		out := new(hookWatchOutput)
		w := &watcher{
			identityOff: true,
			a:           &app{ctx: context.Background(), stdout: out, stderr: io.Discard},
			c:           newClient(srv.URL, "test"),
			forMonitor:  true,
			autoAck:     true,
			seen:        newDedupe(dedupeWindow),
			names:       map[string]string{},
			moveC:       moveC,
			now:         clk.now,
			sleep:       clk.sleep,
		}
		ev1 := hookEvent(1, "printed-one")
		if err := w.handle(ev1.Type, mustMarshalEvent(t, ev1), false); err != nil {
			t.Fatal(err)
		}
		clk.advance(500 * time.Millisecond)
		ev2 := presenceEvent(2, "peer_b")
		err := w.handle(ev2.Type, mustMarshalEvent(t, ev2), false)
		if !errors.Is(err, errMoveDue) || strings.Contains(out.String(), "peer_b") || w.pendingAck == ev2.Cursor {
			t.Fatalf("event printed or queued after move due during flushAck: err=%v pendingAck=%q stdout=%q",
				err, w.pendingAck, out.String())
		}
	})

	t.Run("immediate-return-paths-cancelled", func(t *testing.T) {
		for _, path := range []string{"first-line", "join-batch", "after-quiet"} {
			t.Run(path, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				clk := newPaceClock(time.Unix(1000, 0), 0)
				out := new(hookWatchOutput)
				w := &watcher{
					identityOff: true,
					a:           &app{ctx: ctx, stdout: out, stderr: io.Discard},
					forMonitor:  true,
					autoAck:     true,
					seen:        newDedupe(dedupeWindow),
					names:       map[string]string{},
					now:         clk.now,
					sleep:       clk.sleep,
				}
				if path != "first-line" {
					ev1 := hookEvent(1, "seed")
					if err := w.handle(ev1.Type, mustMarshalEvent(t, ev1), false); err != nil {
						t.Fatal(err)
					}
					if path == "join-batch" {
						clk.advance(50 * time.Millisecond)
					} else {
						clk.advance(5 * time.Second)
					}
				}
				cancel()
				ev2 := hookEvent(2, "must-not-print")
				err := w.handle(ev2.Type, mustMarshalEvent(t, ev2), false)
				if !errors.Is(err, context.Canceled) || strings.Contains(out.String(), "must-not-print") || w.pendingAck == ev2.Cursor {
					t.Fatalf("%s: err=%v pendingAck=%q stdout=%q", path, err, w.pendingAck, out.String())
				}
			})
		}
	})

	t.Run("immediate-return-paths-move-due", func(t *testing.T) {
		for _, path := range []string{"first-line", "join-batch", "after-quiet"} {
			t.Run(path, func(t *testing.T) {
				clk := newPaceClock(time.Unix(1000, 0), 0)
				moveC := make(chan time.Time, 1)
				out := new(hookWatchOutput)
				w := &watcher{
					identityOff: true,
					a:           &app{ctx: context.Background(), stdout: out, stderr: io.Discard},
					forMonitor:  true,
					autoAck:     true,
					seen:        newDedupe(dedupeWindow),
					names:       map[string]string{},
					moveC:       moveC,
					now:         clk.now,
					sleep:       clk.sleep,
				}
				if path != "first-line" {
					ev1 := hookEvent(1, "seed")
					if err := w.handle(ev1.Type, mustMarshalEvent(t, ev1), false); err != nil {
						t.Fatal(err)
					}
					if path == "join-batch" {
						clk.advance(50 * time.Millisecond)
					} else {
						clk.advance(5 * time.Second)
					}
				}
				moveC <- clk.nowReal()
				ev2 := hookEvent(2, "must-not-print")
				err := w.handle(ev2.Type, mustMarshalEvent(t, ev2), false)
				if !errors.Is(err, errMoveDue) || strings.Contains(out.String(), "must-not-print") || w.pendingAck == ev2.Cursor {
					t.Fatalf("%s: err=%v pendingAck=%q stdout=%q", path, err, w.pendingAck, out.String())
				}
			})
		}
	})
}

// systemLine must not consume w.moveC while waiting to pace a line; it waits
// only for the pacing delay and context cancellation so the stream loop still
// receives the due move.
func TestWatchMonitorSystemLinePreservesMoveChannel(t *testing.T) {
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
	w.systemLine("relocation_unverified", strings.Repeat("b", 1200))
	if !strings.Contains(out.String(), "relocation_unverified") {
		t.Fatalf("systemLine did not print its line: %q", out.String())
	}
	select {
	case <-moveC:
	default:
		t.Fatal("systemLine consumed w.moveC instead of leaving it for the event loop")
	}
}

// A scheduled hub move that falls due while systemLine waits in paceWait must
// still be carried out once systemLine returns to the stream loop.
func TestWatchMonitorMoveDueDuringSystemLineWaitCarriedOut(t *testing.T) {
	noMoveJitter(t)
	a := testhub.Start(t)
	b := a.CloneDB(t)
	targetURL, err := url.Parse(a.URL)
	if err != nil {
		t.Fatal(err)
	}
	rp := httputil.NewSingleHostReverseProxy(targetURL)

	var (
		noticeCalls atomic.Int32
		mu          sync.Mutex
		validNotice envelope.HubNotice
		asked       = make(chan struct{}) // the watch has verified the hub and asks for its notices
		posted      = make(chan struct{})
	)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/hub/notices" {
			n := noticeCalls.Add(1)
			if n == 1 {
				close(asked)
				<-posted
				// Forward to Hub A so watch gets the signed moving notice and arms w.moveTimer.
				rec := httptest.NewRecorder()
				rp.ServeHTTP(rec, r)
				var body struct {
					Notices []envelope.HubNotice `json:"notices"`
				}
				if json.Unmarshal(rec.Body.Bytes(), &body) == nil && len(body.Notices) > 0 {
					mu.Lock()
					validNotice = body.Notices[0]
					mu.Unlock()
				}
				for k, vs := range rec.Header() {
					w.Header()[k] = vs
				}
				w.WriteHeader(rec.Code)
				_, _ = w.Write(rec.Body.Bytes())
				return
			}
			// Second /v1/hub/notices call (from refreshMoving on hub_notice) returns
			// an invalid notice, triggering w.systemLine("relocation_unverified", ...).
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"notices":[{"notice_id":"ntc_bad","kind":"moving","hub":"not a url","message":"bad"}]}`)
			return
		}
		if r.URL.Path == "/v1/events" && r.Header.Get("Accept") != "text/event-stream" {
			// Empty replay so stream() opens immediately while the move timer is still pending.
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"events":[],"next_cursor":"e0.0"}`)
			return
		}
		if r.URL.Path == "/v1/events" && r.Header.Get("Accept") == "text/event-stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			// Frame 1: oversized delivery fills the Monitor batch so the next line must wait 2.05 s.
			ev1 := hookEvent(1, strings.Repeat("a", 3000))
			raw1, _ := json.Marshal(ev1)
			fmt.Fprintf(w, "id: %s\nevent: delivery\ndata: %s\n\n", ev1.Cursor, raw1)
			// Frame 2: moving hub_notice triggers refreshMoving -> systemLine pace wait.
			mu.Lock()
			notice := validNotice
			mu.Unlock()
			noticeData, _ := json.Marshal(envelope.HubNoticeEvent{Notice: notice})
			ev2 := envelope.Event{Cursor: "e1.2", Type: "hub_notice", Data: noticeData}
			raw2, _ := json.Marshal(ev2)
			fmt.Fprintf(w, "id: %s\nevent: hub_notice\ndata: %s\n\n", ev2.Cursor, raw2)
			if fl != nil {
				fl.Flush()
			}
			// Keep stream alive with heartbeats so only w.moveC can trigger the move.
			tick := time.NewTicker(100 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-r.Context().Done():
					return
				case <-tick.C:
					fmt.Fprint(w, ": hb\n\n")
					if fl != nil {
						fl.Flush()
					}
				}
			}
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	a.Hub.Cfg.PublicURL = srv.URL

	path, env := pinTestEnv(t, fmt.Sprintf("[profiles.p]\nhub = %q\nhub_pubkey = %q\nsecret = %q\n",
		srv.URL, a.Hub.IdentityKey().Pubkey(), a.OperatorSecret))
	ctx, cancel := context.WithCancel(context.Background())
	out, errs := new(hookWatchOutput), new(hookWatchOutput)
	done := make(chan int, 1)
	go func() {
		done <- RunContext(ctx, []string{"watch", "--for-monitor", "--deliveries-only"}, strings.NewReader(""), out, errs, env)
	}()
	stop := func() {
		cancel()
		select {
		case code := <-done:
			if code != 0 {
				t.Errorf("watch exit %d: %s", code, errs.String())
			}
		case <-time.After(4 * time.Second):
			t.Error("watch did not stop")
		}
	}
	t.Cleanup(stop)

	// Schedule the move from here, so that a slow start does not use up its time: it is due
	// after the first line, and during the 2.05 s that systemLine waits after that.
	select {
	case <-asked:
	case <-time.After(15 * time.Second):
		close(posted)
		t.Fatalf("watch did not ask for the notices: %s", errs.String())
	}
	at := envelope.FormatTime(time.Now().Add(1500 * time.Millisecond))
	resp, raw := a.Do(a.OperatorSecret, "POST", "/v1/admin/notices", map[string]any{
		"kind": "moving", "message": "Move now", "at": at, "new_url": b.URL,
	})
	close(posted)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("post moving notice: %d %s", resp.StatusCode, raw)
	}

	awaitNotice(t, func() bool { return strings.Contains(out.String(), "- hub_moved - hub hub:") }, 15*time.Second)
	if !strings.Contains(out.String(), "relocation_unverified") {
		t.Fatalf("expected relocation_unverified systemLine before move, got:\n%s", out.String())
	}
	cfg, err := loadConfig(path)
	if err != nil || cfg.Profiles["p"].Hub != b.URL {
		t.Fatalf("move not carried out: cfg=%+v err=%v", cfg, err)
	}
}

// During a paced replay, deliveries already displayed before the watch started
// are still replayed (PROTOCOL §13.7), while deliveries newly displayed by a
// concurrent hook during paceWait are skipped instead of being printed twice.
func TestWatchMonitorReplaySkipsHookShownDuringPaceWaitButReplaysPreExisting(t *testing.T) {
	f := newDisplayFixture(t)
	const total = 24
	pad := strings.Repeat("x", 550)
	evs := make([]envelope.Event, total)
	for i := range total {
		evs[i] = hookEvent(i+1, fmt.Sprintf("RP%02d- %s", i+1, pad))
	}
	f.mu.Lock()
	f.evs = evs
	f.mu.Unlock()

	id := hookIdentity{Hub: f.hub, Caller: "peer_test", Cred: hookCredential("vn_peer_test")}
	if err := (stateFile{path: f.path}).update(t.Context(), func(s *hookState) error {
		s.bind(id)
		s.recordDisplay("dly_1")
		s.PollCursor = "e1.1"
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	clk := newPaceClock(time.Unix(1000, 0), 0)
	sim := newMonitorSim(clk.nowReal)
	out := new(hookWatchOutput)
	var hookOut strings.Builder
	hookRuns := 0

	w := &watcher{
		identityOff: true,
		a:           &app{ctx: t.Context(), stdout: io.MultiWriter(out, sim), stderr: io.Discard, getenv: func(k string) string { return f.env[k] }},
		c:           newClient(f.hub, "vn_peer_test"),
		name:        "p",
		forMonitor:  true,
		autoAck:     true,
		shown:       &stateFile{path: f.path},
		identity:    &id,
		seen:        newDedupe(dedupeWindow),
		names:       map[string]string{},
		now:         clk.now,
		sleep: func(ctx context.Context, d time.Duration) bool {
			// Run a real hook while watch is sleeping in paceWait.
			got, errs := runHook(t, f.env, "--event", "user-prompt")
			if errs != "" {
				t.Errorf("hook stderr: %s", errs)
			}
			hookOut.WriteString(got)
			hookRuns++
			return clk.sleep(ctx, d)
		},
	}

	if err := w.replay(); err != nil {
		t.Fatalf("replay: %v", err)
	}
	w.flushAck()
	sim.flush()

	if sim.cut != 0 || sim.dropped != 0 {
		t.Fatalf("monitor sim: cut=%d dropped=%d", sim.cut, sim.dropped)
	}
	if hookRuns == 0 {
		t.Fatal("expected concurrent hook runs during replay pace waits")
	}

	watchDelivered := strings.Join(sim.delivered, "\n")
	hookDelivered := hookOut.String()

	// dly_1 was displayed BEFORE watch started: PROTOCOL §13.7 requires replay.
	if !strings.Contains(watchDelivered, "RP01-") {
		t.Fatalf("pre-watch displayed delivery RP01- was not replayed:\n%s", watchDelivered)
	}

	var lost, doubled []int
	hookCount := 0
	for i := 2; i <= total; i++ {
		tag := fmt.Sprintf("RP%02d-", i)
		inWatch := strings.Contains(watchDelivered, tag)
		inHook := strings.Contains(hookDelivered, tag)
		if inHook {
			hookCount++
		}
		if !inWatch && !inHook {
			lost = append(lost, i)
		}
		if inWatch && inHook {
			doubled = append(doubled, i)
		}
	}
	if hookCount == 0 {
		t.Fatalf("hook displayed 0 deliveries during replay (runs=%d)", hookRuns)
	}
	if len(lost) != 0 {
		t.Fatalf("lost deliveries: %v", lost)
	}
	if len(doubled) != 0 {
		t.Fatalf("watch duplicated deliveries shown by hook during replay: %v (hookCount=%d)", doubled, hookCount)
	}

	// Verify acks never outran delivered events (all 24 were delivered, and final ack is e1.24).
	var lastAck string
	for {
		select {
		case cur := <-f.acks:
			lastAck = cur
		default:
			goto doneAcks
		}
	}
doneAcks:
	if lastAck != "e1.24" {
		t.Fatalf("last ack = %q, want e1.24", lastAck)
	}
}
