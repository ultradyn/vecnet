package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/platform"
)

// The hub's pages are smaller than its log, so a claim reads on until it finds
// a wake, and asks for another claim only when its time runs short.
func TestHookAppServerReadsPastPagesWithoutAWake(t *testing.T) {
	f := newAppHookFixture(t)
	for range 70 {
		f.add(t, "hold", "later", "")
	}
	f.add(t, "wake", "one", "")
	got, out, _ := f.run(t, "c1", "wake")
	appHookIDs(t, got, "dly_71")
	if got.Again || got.More != 0 {
		t.Fatalf("last page: %q", out)
	}
	if want := []string{"e1.0 32", "e1.32 500"}; !slices.Equal(f.asked, want) {
		t.Fatalf("polls=%q, want %q", f.asked, want)
	}
	if got, out, _ = f.run(t, "c2", "wake"); got.Again || got.Retry || len(got.Deliveries) != 0 {
		t.Fatalf("end of the log: %q", out)
	}
}

// The claim has asked the hub who it is, so it knows how far away the hub is.
func TestHookAppServerLastReadAsksForAWholePage(t *testing.T) {
	f := newAppHookFixture(t)
	for range 400 {
		f.add(t, "hold", "later", "")
	}
	f.add(t, "wake", "one", "")
	f.mu.Lock()
	f.identityWait = 1200 * time.Millisecond
	f.mu.Unlock()
	got, out := f.runCut(t, 2*time.Second, "c1", "wake")
	appHookIDs(t, got, "dly_401")
	if got.Again || !slices.Equal(f.asked, []string{"e1.0 500"}) {
		t.Fatalf("polls=%q output=%q", f.asked, out)
	}
}

// The read of a whole page ends at the ninth wake, and messages for later are none.
func TestHookAppServerStopsAWholePageAfterTheNinthWake(t *testing.T) {
	for _, before := range []int{0, 4} { // wakes on the first page
		t.Run(fmt.Sprint(before), func(t *testing.T) {
			f := newAppHookFixture(t)
			for i := range 70 {
				wake := i >= hookPollLimit-before && i < hookPollLimit || i >= hookPollLimit+10
				f.add(t, map[bool]string{true: "wake", false: "hold"}[wake], "text", "")
			}
			f.answerWith(func(n int, w http.ResponseWriter, r *http.Request) bool {
				if n == 2 {
					hookPartOf(w, r, f.events[hookPollLimit:], 10+hookMaxItems-before+1)
				}
				return n == 2
			})
			start := time.Now()
			out, _ := runHook(t, f.env, f.claimArgs("c1", "wake")...)
			// A read may take 13 s of the fixture's 20 s.
			if took := time.Since(start); took > 10*time.Second || !strings.Contains(out, `"more":1`) {
				t.Fatalf("output=%q after %s", out, took)
			}
			if s := f.state(t); s.AppCursor != fmt.Sprintf("e1.%d", 50-before) || len(s.Claims) != hookMaxItems {
				t.Fatalf("state=%+v", s)
			}
		})
	}
}

// Messages for later do not end the read, however many come before the wake.
func TestHookAppServerReadsOnPastMessagesForLater(t *testing.T) {
	f := newAppHookFixture(t)
	for i := range 60 {
		f.add(t, map[bool]string{true: "wake", false: "hold"}[i == 59], "text", "")
	}
	f.answerWith(func(n int, w http.ResponseWriter, _ *http.Request) bool {
		if n == 2 {
			raw, _ := json.Marshal(pollBody{Events: f.events[hookPollLimit:], NextCursor: "e1.60"})
			_, _ = w.Write(raw[:len(raw)/2])
			w.(http.Flusher).Flush()
			time.Sleep(4 * hookPollRest)
			_, _ = w.Write(raw[len(raw)/2:])
		}
		return n == 2
	})
	got, out, _ := f.run(t, "c1", "wake")
	appHookIDs(t, got, "dly_60")
	if got.Again || f.state(t).AppCursor != "e1.60" {
		t.Fatalf("output=%q state=%+v", out, f.state(t))
	}
}

func TestHookAppServerAsksForAnotherClaimWhenTimeRunsShort(t *testing.T) {
	f := newAppHookFixture(t)
	for range 40 {
		f.add(t, "hold", "later", "")
	}
	f.add(t, "wake", "one", "")
	f.answerWith(func(int, http.ResponseWriter, *http.Request) bool {
		time.Sleep(700 * time.Millisecond)
		return false
	})
	got, out := f.runCut(t, 500*time.Millisecond, "c1", "wake")
	if !got.Again || got.Retry || got.Refused != "" || len(got.Deliveries) != 0 || f.state(t).AppCursor != "e1.32" || len(f.asked) != 1 {
		t.Fatalf("output=%q state=%+v polls=%q", out, f.state(t), f.asked)
	}
	f.answerWith(nil)
	got, _, _ = f.run(t, "c2", "wake")
	appHookIDs(t, got, "dly_41")
}

// The hub fails after a page was read. The place is kept, and the engine waits
// before it asks again.
func TestHookAppServerKeepsItsPlaceWhenALaterPageFails(t *testing.T) {
	f := newAppHookFixture(t)
	for range 40 {
		f.add(t, "hold", "later", "")
	}
	f.add(t, "wake", "one", "")
	f.answerWith(func(n int, w http.ResponseWriter, _ *http.Request) bool {
		if n == 2 {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}
		return n == 2
	})
	got, out, _ := f.run(t, "c1", "wake")
	if !got.Retry || got.Again || len(got.Deliveries) != 0 || f.state(t).AppCursor != "e1.32" {
		t.Fatalf("output=%q state=%+v", out, f.state(t))
	}
	f.answerWith(nil)
	got, _, _ = f.run(t, "c2", "wake")
	appHookIDs(t, got, "dly_41")
}

// Messages that waited for the turn to end arrive in one turn, however much
// lies between them in the log.
func TestHookAppServerReplaysAcrossPages(t *testing.T) {
	f := newAppHookFixture(t)
	var want []string
	for i := range 120 {
		if i%40 == 0 {
			f.add(t, "wake_idle", "when idle", "")
			want = append(want, fmt.Sprintf("dly_%d", i+1))
		} else {
			f.add(t, "hold", "later", "")
		}
	}
	if got, out, _ := f.run(t, "c1", "wake"); len(got.Deliveries) != 0 || got.Again || len(f.state(t).Replay) != 3 {
		t.Fatalf("output=%q state=%+v", out, f.state(t))
	}
	f.answerWith(nil)
	got, out, _ := f.run(t, "c2", "wake,wake_idle")
	appHookIDs(t, got, want...)
	if !slices.Equal(f.asked, []string{"e1.0", "e1.120 32"}) {
		t.Fatalf("polls=%q, want one for all that waited and one for what is new", f.asked)
	}
	if s := f.state(t); got.More != 0 || got.Again || len(s.Replay) != 0 || len(s.Claims) != 3 {
		t.Fatalf("output=%q state=%+v", out, s)
	}
}

// The hub's answer stops in the middle, as on a slow link.
func TestHookAppServerKeepsWhatArrived(t *testing.T) {
	fixture := func(t *testing.T, app string) *appHookFixture {
		f := newAppHookFixture(t)
		for range 10 {
			f.add(t, "wake", "one", "")
		}
		f.seed(t, fmt.Sprintf(`{"poll_cursor":"e1.0","app_cursor":%q,"shown":[]}`, app))
		return f
	}
	stall := func(f *appHookFixture, poll, whole int) {
		f.answerWith(func(n int, w http.ResponseWriter, r *http.Request) bool {
			if n == poll {
				hookPartOf(w, r, f.events, whole)
			}
			return n == poll
		})
	}
	t.Run("first claim", func(t *testing.T) {
		f := fixture(t, "")
		stall(f, 2, 3)
		got, out := f.runCut(t, 2*time.Second, "c1", "wake")
		if len(got.Entries) != 1 || got.Retry || !strings.Contains(got.Entries[0].Value, "at least 3 unacked deliveries waiting") || f.state(t).AppCursor != "e1.10" {
			t.Fatalf("output=%q state=%+v", out, f.state(t))
		}
	})
	t.Run("first claim, nothing counted", func(t *testing.T) {
		f := fixture(t, "")
		stall(f, 2, 0)
		got, out := f.runCut(t, 500*time.Millisecond, "c1", "wake")
		if len(got.Entries) != 1 || got.Retry || !strings.Contains(got.Entries[0].Value, "did not finish") || strings.Contains(got.Entries[0].Value, "are waiting") || f.state(t).AppCursor != "e1.10" {
			t.Fatalf("output=%q state=%+v", out, f.state(t))
		}
	})
	t.Run("later claim", func(t *testing.T) {
		f := fixture(t, "e1.0")
		stall(f, 1, 3)
		got, out := f.runCut(t, 500*time.Millisecond, "c1", "wake")
		appHookIDs(t, got, "dly_1", "dly_2", "dly_3")
		if s := f.state(t); !got.Again || got.Retry || s.AppCursor != "e1.3" || len(s.Claims) != 3 {
			t.Fatalf("output=%q state=%+v", out, s)
		}
	})
	t.Run("later claim, nothing arrived", func(t *testing.T) {
		f := fixture(t, "e1.0")
		// Without this a slow runner asks for a whole page, and then leaves a mark.
		f.seed(t, `{"poll_cursor":"e1.0","app_cursor":"e1.0","shown":[],"app_small":true}`)
		before := string(f.bytes(t))
		stall(f, 1, 0)
		setHookBudget(t, time.Second)
		out, _ := runHook(t, f.env, f.claimArgs("c1", "wake")...)
		if out != "" && !strings.Contains(out, `"retry":true`) || string(f.bytes(t)) != before {
			t.Fatalf("output=%q state=%s", out, f.bytes(t))
		}
	})
	t.Run("replayed messages before a poll that stalls", func(t *testing.T) {
		f := newAppHookFixture(t)
		f.add(t, "wake_idle", "when idle", "")
		f.run(t, "c1", "wake")
		f.add(t, "wake", "new", "")
		stall(f, 2, 0)
		got, out := f.runCut(t, 500*time.Millisecond, "c2", "wake,wake_idle")
		if len(got.Deliveries) == 0 || got.Deliveries[0] != "dly_1" || !got.Again || got.Retry {
			t.Fatalf("output=%q state=%+v", out, f.state(t))
		}
	})
}

// On the first Codex claim, a purged hub ack cursor retries once from
// details.oldest_cursor when time allows, and otherwise emits the unfinished
// summary entry while saving head.
func TestHookAppServerFirstRunPurgedCursor(t *testing.T) {
	purge := func(w http.ResponseWriter, oldest string) {
		w.WriteHeader(http.StatusConflict)
		if oldest == "" {
			fmt.Fprint(w, `{"error":{"code":"cursor_purged","details":{}}}`)
			return
		}
		fmt.Fprintf(w, `{"error":{"code":"cursor_purged","details":{"oldest_cursor":%q}}}`, oldest)
	}
	fixture := func(t *testing.T) *appHookFixture {
		f := newAppHookFixture(t)
		for range 5 {
			f.add(t, "wake", "waiting", "")
		}
		f.seed(t, `{"poll_cursor":"e1.0","shown":[]}`)
		return f
	}
	t.Run("recounts from oldest_cursor", func(t *testing.T) {
		f := fixture(t)
		f.answerWith(func(n int, w http.ResponseWriter, _ *http.Request) bool {
			if n == 2 {
				purge(w, "e1.2")
			}
			return n == 2
		})
		got, out, _ := f.run(t, "c1", "wake")
		if len(got.Entries) != 1 || got.Entries[0].Key != "vecnet_summary" || got.Retry || !strings.Contains(got.Entries[0].Value, "\n3 unacked deliveries waiting; run") {
			t.Fatalf("output=%q", out)
		}
		if !slices.Equal(f.asked, []string{"head", "", "e1.2"}) || f.state(t).AppCursor != "e1.5" {
			t.Fatalf("polls=%q state=%+v", f.asked, f.state(t))
		}
	})
	t.Run("recount finds none waiting", func(t *testing.T) {
		f := newAppHookFixture(t)
		f.add(t, "wake", "old", "")
		f.events = append(f.events, envelope.Event{Cursor: "e1.2", Type: "receipt", Data: []byte(`{}`)})
		f.seed(t, `{"poll_cursor":"e1.0","shown":[]}`)
		f.answerWith(func(n int, w http.ResponseWriter, _ *http.Request) bool {
			if n == 2 {
				purge(w, "e1.1")
			}
			return n == 2
		})
		got, out, _ := f.run(t, "c1", "wake")
		if len(got.Entries) != 0 || len(got.Deliveries) != 0 || got.Retry || !slices.Equal(f.asked, []string{"head", "", "e1.1"}) || f.state(t).AppCursor != "e1.2" {
			t.Fatalf("output=%q polls=%q state=%+v", out, f.asked, f.state(t))
		}
	})
	t.Run("no oldest_cursor", func(t *testing.T) {
		f := fixture(t)
		f.answerWith(func(n int, w http.ResponseWriter, _ *http.Request) bool {
			if n == 2 {
				purge(w, "")
			}
			return n == 2
		})
		got, out, _ := f.run(t, "c1", "wake")
		if len(got.Entries) != 1 || got.Entries[0].Key != "vecnet_summary" || got.Retry || !strings.Contains(got.Entries[0].Value, "did not finish") || strings.Contains(got.Entries[0].Value, "are waiting") {
			t.Fatalf("output=%q", out)
		}
		if !slices.Equal(f.asked, []string{"head", ""}) || f.state(t).AppCursor != "e1.5" {
			t.Fatalf("polls=%q state=%+v", f.asked, f.state(t))
		}
	})
	t.Run("second read purged again", func(t *testing.T) {
		f := fixture(t)
		f.answerWith(func(n int, w http.ResponseWriter, _ *http.Request) bool {
			switch n {
			case 2:
				purge(w, "e1.1")
				return true
			case 3:
				purge(w, "e1.2")
				return true
			}
			return false
		})
		got, out, _ := f.run(t, "c1", "wake")
		if len(got.Entries) != 1 || got.Entries[0].Key != "vecnet_summary" || got.Retry || !strings.Contains(got.Entries[0].Value, "did not finish") || strings.Contains(got.Entries[0].Value, "are waiting") {
			t.Fatalf("output=%q", out)
		}
		if !slices.Equal(f.asked, []string{"head", "", "e1.1"}) || f.state(t).AppCursor != "e1.5" {
			t.Fatalf("polls=%q state=%+v", f.asked, f.state(t))
		}
	})
	t.Run("time up after purge", func(t *testing.T) {
		f := fixture(t)
		f.answerWith(func(n int, w http.ResponseWriter, _ *http.Request) bool {
			if n == 1 {
				time.Sleep(700 * time.Millisecond)
				return false
			}
			if n == 2 {
				purge(w, "e1.1")
				return true
			}
			return false
		})
		got, out := f.runCut(t, 500*time.Millisecond, "c1", "wake")
		if len(got.Entries) != 1 || got.Entries[0].Key != "vecnet_summary" || got.Retry || !strings.Contains(got.Entries[0].Value, "did not finish") {
			t.Fatalf("output=%q", out)
		}
		if !slices.Equal(f.asked, []string{"head", ""}) || f.state(t).AppCursor != "e1.5" {
			t.Fatalf("polls=%q state=%+v", f.asked, f.state(t))
		}
	})
	t.Run("second read fails with 503", func(t *testing.T) {
		f := fixture(t)
		f.answerWith(func(n int, w http.ResponseWriter, _ *http.Request) bool {
			switch n {
			case 2:
				purge(w, "e1.1")
				return true
			case 3:
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return true
			}
			return false
		})
		got, out, _ := f.run(t, "c1", "wake")
		if !got.Retry || len(got.Entries) != 0 || f.state(t).AppCursor != "" {
			t.Fatalf("output=%q state=%+v", out, f.state(t))
		}
	})
}

// farApart is a fixture with two messages that waited for the turn to end, more than
// a page apart, and a newer wake.
func farApart(t *testing.T) *appHookFixture {
	f := newAppHookFixture(t)
	for i := range hookPageLimit + 40 {
		f.add(t, map[bool]string{true: "wake_idle", false: "hold"}[i%hookPageLimit == 0], "text", "")
	}
	for f.state(t).AppCursor != "e1.540" {
		f.run(t, "c1", "wake")
	}
	f.add(t, "wake", "new", "")
	return f
}

// A replay page that fails after another was read takes nothing back, and no newer
// message overtakes the one it was to bring.
func TestHookAppServerKeepsReplayedMessagesWhenALaterReplayFails(t *testing.T) {
	f := farApart(t)
	f.answerWith(func(n int, w http.ResponseWriter, _ *http.Request) bool {
		if n == 2 {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}
		return n == 2
	})
	got, out, _ := f.run(t, "c2", "wake,wake_idle")
	appHookIDs(t, got, "dly_1")
	if s := f.state(t); got.More != 1 || !got.Again || got.Retry || len(s.Claims) != 1 || len(s.Replay) != 1 || s.AppCursor != "e1.540" {
		t.Fatalf("output=%q state=%+v", out, s)
	}
	got, _, _ = f.run(t, "c3", "wake,wake_idle")
	appHookIDs(t, got, "dly_501", "dly_541")
}

// The time for reading is over after the first replay page.
func TestHookAppServerLeavesLaterReplaysToTheNextClaim(t *testing.T) {
	f := farApart(t)
	f.answerWith(func(int, http.ResponseWriter, *http.Request) bool {
		time.Sleep(700 * time.Millisecond)
		return false
	})
	got, out := f.runCut(t, 500*time.Millisecond, "c2", "wake,wake_idle")
	appHookIDs(t, got, "dly_1")
	if s := f.state(t); !got.Again || got.More != 1 || len(f.asked) != 1 || s.AppCursor != "e1.540" || len(s.Replay) != 1 {
		t.Fatalf("output=%q state=%+v polls=%q", out, s, f.asked)
	}
	f.answerWith(nil)
	got, _, _ = f.run(t, "c3", "wake,wake_idle")
	appHookIDs(t, got, "dly_501", "dly_541")
}

// A slow link brings a part of what waits. The rest still comes before anything newer.
func TestHookAppServerNoNewerMessageBeforeOneThatWaits(t *testing.T) {
	f := newAppHookFixture(t)
	for range 4 {
		f.add(t, "wake_idle", "when idle", "")
	}
	f.run(t, "c1", "wake")
	f.add(t, "wake", "new", "")
	f.answerWith(func(n int, w http.ResponseWriter, r *http.Request) bool {
		if n == 1 {
			hookPartOf(w, r, f.events, 2)
		}
		return n == 1
	})
	got, out := f.runCut(t, 500*time.Millisecond, "c2", "wake,wake_idle")
	appHookIDs(t, got, "dly_1", "dly_2")
	if s := f.state(t); !got.Again || got.More != 2 || len(f.asked) != 1 || s.AppCursor != "e1.4" || len(s.Replay) != 2 {
		t.Fatalf("output=%q state=%+v polls=%q", out, s, f.asked)
	}
	f.answerWith(nil)
	got, _, _ = f.run(t, "c3", "wake,wake_idle")
	appHookIDs(t, got, "dly_3", "dly_4", "dly_5")
}

// setCoarseHookReadClock steps hookReadNow in ticks of step, anchored at its
// first reading, so a test does not depend on wall-clock phase.
func setCoarseHookReadClock(t *testing.T, step time.Duration) {
	t.Helper()
	previous := hookReadNow
	var mu sync.Mutex
	var base time.Time
	hookReadNow = func() time.Time {
		now := time.Now()
		mu.Lock()
		defer mu.Unlock()
		if base.IsZero() {
			base = now
		}
		return base.Add((now.Sub(base) / step) * step)
	}
	t.Cleanup(func() { hookReadNow = previous })
	awaitHookWorkers(t)
}

type slowEventsDialKey struct{}

type slowEventsTransport struct {
	tr     *http.Transport
	slowed atomic.Bool
}

func (s *slowEventsTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path == "/v1/events" && s.slowed.CompareAndSwap(false, true) {
		if end, ok := req.Context().Deadline(); ok {
			// Transport strips the request deadline from DialContext via
			// context.WithoutCancel, so carry it in a value.
			req = req.WithContext(context.WithValue(req.Context(), slowEventsDialKey{}, end))
		}
	}
	return s.tr.RoundTrip(req)
}

// slowFirstEventsDial delays TCP connect of the first /v1/events request until
// margin before the read's cut timer, so hookPoll's page.took (which excludes
// dial time) stays well below the saving share, matching a slow TLS/TCP connect
// on Windows even when setup is slow.
func slowFirstEventsDial(t *testing.T, margin time.Duration) (restore func()) {
	t.Helper()
	dialer := &net.Dialer{}
	tr := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if end, ok := ctx.Value(slowEventsDialKey{}).(time.Time); ok {
				if d := hookPollTime(time.Until(end)) - margin; d > 0 {
					if !sleepCtx(ctx, d) {
						return nil, ctx.Err()
					}
				}
			}
			return dialer.DialContext(ctx, network, addr)
		},
	}
	previous := http.DefaultTransport
	http.DefaultTransport = &slowEventsTransport{tr: tr}
	var once sync.Once
	restore = func() {
		once.Do(func() {
			tr.CloseIdleConnections()
			http.DefaultTransport = previous
		})
	}
	t.Cleanup(restore)
	return restore
}

// runCoarseCut runs a Codex claim with production hookPollShare (2/3) under a
// 15.625 ms coarse clock. A 2252 ms budget puts t.last at 1501.33 ms (1.33 ms
// past tick 96 = 1500 ms), leaving ~14.3 ms before tick 97 and ~745 ms to save;
// because setup shifts the cut timer by only (1 - hookPollShare) * setup =
// 1/3 * setup, hookReadNow() stays below t.last even when setup takes 20 ms+.
func runCoarseCut(t *testing.T, f *appHookFixture, nonce, priorities string) (appHookOutput, string) {
	t.Helper()
	const step = 15625 * time.Microsecond
	const budget = 2252 * time.Millisecond
	setHookBudget(t, budget)
	setCoarseHookReadClock(t, step)
	out, errs := runHook(t, f.env, f.claimArgs(nonce, priorities)...)
	var got appHookOutput
	if e := json.Unmarshal([]byte(out), &got); e != nil {
		t.Fatalf("app-server JSON %q: %v; stderr=%q", out, e, errs)
	}
	return got, out
}

// With Windows's 15.625 ms clock, the cut timer can fire before hookReadNow
// advances past t.last. A cut replay page with claimed deliveries or a purged
// cursor must still end the claim's reading so newer messages never overtake
// waiting replays.
func TestHookAppServerCutReplayStopsUnderCoarseClock(t *testing.T) {
	t.Run("claimed deliveries", func(t *testing.T) {
		f := newAppHookFixture(t)
		for range 4 {
			f.add(t, "wake_idle", "when idle", "")
		}
		f.run(t, "c1", "wake")
		f.add(t, "wake", "new", "")
		f.answerWith(func(n int, w http.ResponseWriter, r *http.Request) bool {
			if n == 1 {
				hookPartOf(w, r, f.events, 2)
			}
			return n == 1
		})
		restore := slowFirstEventsDial(t, 150*time.Millisecond)
		got, out := runCoarseCut(t, f, "c2", "wake,wake_idle")
		restore()
		appHookIDs(t, got, "dly_1", "dly_2")
		if s := f.state(t); !got.Again || got.More != 2 || len(f.asked) != 1 || s.AppCursor != "e1.4" || len(s.Replay) != 2 {
			t.Fatalf("output=%q state=%+v polls=%q", out, s, f.asked)
		}
		f.answerWith(nil)
		got, _, _ = f.run(t, "c3", "wake,wake_idle")
		appHookIDs(t, got, "dly_3", "dly_4", "dly_5")
	})

	t.Run("moved cursor after purged replay", func(t *testing.T) {
		f := newAppHookFixture(t)
		f.add(t, "hold", "not the replay", "")
		f.add(t, "wake_idle", "waiting", "")
		f.add(t, "wake", "new", "")
		f.seed(t, `{"poll_cursor":"e1.0","app_cursor":"e1.2","replay":[{"ID":"dly_gone","After":"purged","Priority":"wake"},{"ID":"dly_2","After":"e1.0","Priority":"wake_idle"}]}`)
		f.purged["purged"] = true
		f.answerWith(func(n int, w http.ResponseWriter, r *http.Request) bool {
			if n == 2 {
				hookPartOf(w, r, f.events, 1) // only the hold event arrives before the cut
			}
			return n == 2
		})
		got, out := runCoarseCut(t, f, "c1", "wake,wake_idle")
		if s := f.state(t); !got.Again || got.Retry || len(got.Deliveries) != 0 || len(f.asked) != 2 || s.AppCursor != "e1.2" || len(s.Replay) != 1 || s.Replay[0].ID != "dly_2" {
			t.Fatalf("output=%q state=%+v polls=%q", out, s, f.asked)
		}
		f.answerWith(nil)
		got, _, _ = f.run(t, "c2", "wake,wake_idle")
		appHookIDs(t, got, "dly_2", "dly_3")
	})
}

// Once any poll in a claim reaches its read timer, a later fast poll within the
// same 15.625 ms Windows clock tick must not clear that lateness and launch
// another read after the claim has deliveries or a purged replay to save.
func TestHookAppServerStickyLateStopsUnderCoarseClock(t *testing.T) {
	t.Run("missing replay then fast second replay then newer wake", func(t *testing.T) {
		f := newAppHookFixture(t)
		for range 40 {
			f.add(t, "wake_idle", "text", "")
		}
		f.add(t, "wake", "newer", "")
		f.seed(t, `{"poll_cursor":"e1.0","app_cursor":"e1.40","replay":[{"ID":"dly_lost","After":"e1.0","Priority":"wake"},{"ID":"dly_30","After":"e1.29","Priority":"wake_idle"}]}`)
		f.answerWith(func(n int, w http.ResponseWriter, r *http.Request) bool {
			if n == 1 {
				hookPartOf(w, r, f.events, 2)
			}
			return n == 1
		})
		got, out := runCoarseCut(t, f, "c1", "wake,wake_idle")
		appHookIDs(t, got, "dly_30")
		if s := f.state(t); !got.Again || len(f.asked) != 2 || s.AppCursor != "e1.40" {
			t.Fatalf("started poll %d (%q) after poll 1 already hit cut timer; output=%q state=%+v", len(f.asked), f.asked, out, s)
		}
	})

	t.Run("unreached replay behind non-matching events then fast second replay then newer wake", func(t *testing.T) {
		f := newAppHookFixture(t)
		f.add(t, "hold", "h1", "")
		f.add(t, "hold", "h2", "")
		f.add(t, "wake_idle", "waiting1", "") // dly_3 at e1.3
		for range 26 {
			f.add(t, "hold", "filler", "")
		}
		f.add(t, "wake_idle", "waiting2", "") // dly_30 at e1.30
		f.add(t, "wake", "newer", "")         // dly_31 at e1.31
		f.seed(t, `{"poll_cursor":"e1.0","app_cursor":"e1.30","replay":[{"ID":"dly_3","After":"e1.0","Priority":"wake_idle"},{"ID":"dly_30","After":"e1.29","Priority":"wake_idle"}]}`)
		f.answerWith(func(n int, w http.ResponseWriter, r *http.Request) bool {
			if n == 1 {
				hookPartOf(w, r, f.events, 2)
			}
			return n == 1
		})
		got, out := runCoarseCut(t, f, "c1", "wake,wake_idle")
		if slices.Contains(got.Deliveries, "dly_31") {
			t.Fatalf("newer dly_31 overtook waiting dly_3; deliveries=%v polls=%q", got.Deliveries, f.asked)
		}
		appHookIDs(t, got, "dly_30")
		if s := f.state(t); !got.Again || len(f.asked) != 2 || s.AppCursor != "e1.30" {
			t.Fatalf("output=%q state=%+v polls=%q", out, s, f.asked)
		}
	})

	t.Run("missing replay then purged replay then newer wake", func(t *testing.T) {
		f := newAppHookFixture(t)
		f.add(t, "hold", "h1", "")
		f.add(t, "hold", "h2", "")
		f.add(t, "wake", "newer", "")
		f.seed(t, `{"poll_cursor":"e1.0","app_cursor":"e1.2","replay":[{"ID":"dly_lost","After":"e1.0","Priority":"wake"},{"ID":"dly_gone","After":"purged","Priority":"wake"}]}`)
		f.purged["purged"] = true
		f.answerWith(func(n int, w http.ResponseWriter, r *http.Request) bool {
			if n == 1 {
				hookPartOf(w, r, f.events, 1)
			}
			return n == 1
		})
		got, out := runCoarseCut(t, f, "c1", "wake,wake_idle")
		if s := f.state(t); !got.Again || got.Retry || len(got.Deliveries) != 0 || len(f.asked) != 2 || s.AppCursor != "e1.2" || len(s.Replay) != 1 || s.Replay[0].ID != "dly_lost" {
			t.Fatalf("output=%q state=%+v polls=%q", out, s, f.asked)
		}
	})
}

// Every answer takes as long as over a distant hub. Whatever a claim has time for,
// it takes the messages in the order of the log.
func TestHookAppServerKeepsLogOrderWhenAnswersAreSlow(t *testing.T) {
	for _, delay := range []time.Duration{200, 220, 260, 400} {
		t.Run(fmt.Sprint(int(delay)), func(t *testing.T) {
			f := newAppHookFixture(t)
			var want []string
			for i := range 240 {
				f.add(t, map[bool]string{true: "wake_idle", false: "hold"}[i%40 == 0], "text", "")
				if i%40 == 0 {
					want = append(want, fmt.Sprintf("dly_%d", i+1))
				}
			}
			for f.state(t).AppCursor != "e1.240" {
				f.run(t, "c1", "wake")
			}
			f.add(t, "wake", "new", "")
			want = append(want, "dly_241")
			f.answerWith(func(int, http.ResponseWriter, *http.Request) bool {
				time.Sleep(2 * delay * time.Millisecond) // of twice the product's time
				return false
			})
			setHookBudget(t, 2*hookBudgetProduct)
			var got []string
			for n := 0; len(got) < len(want) && n < 10; n++ {
				nonce := fmt.Sprintf("slow_%d", n)
				out, _ := runHook(t, f.env, f.claimArgs(nonce, "wake,wake_idle")...)
				if out == "" { // the engine gives such a claim back
					f.releaseOutput(t, nonce)
					continue
				}
				var claim appHookOutput
				if err := json.Unmarshal([]byte(out), &claim); err != nil {
					t.Fatalf("%q: %v", out, err)
				}
				got = append(got, claim.Deliveries...)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("messages came as %v, want %v", got, want)
			}
		})
	}
}

// Nor does it start when, going by the last answer, it would end too late.
func TestHookAppServerSavesInPlaceOfAReadThatWouldNotEnd(t *testing.T) {
	f := newAppHookFixture(t)
	f.add(t, "wake_idle", "when idle", "")
	f.run(t, "c1", "wake")
	f.add(t, "wake", "new", "")
	f.answerWith(func(int, http.ResponseWriter, *http.Request) bool {
		time.Sleep(1200 * time.Millisecond)
		return false
	})
	keepHookSaveShare(t, 0.9) // 2 s of the fixture's 20 s are for reading
	out, _ := runHook(t, f.env, f.claimArgs("c2", "wake,wake_idle")...)
	if len(f.asked) != 1 || !strings.Contains(out, `"deliveries":["dly_1"]`) || !strings.Contains(out, `"again":true`) {
		t.Fatalf("polls=%q output=%q", f.asked, out)
	}
	f.answerWith(nil)
	got, _, _ := f.run(t, "c3", "wake,wake_idle")
	appHookIDs(t, got, "dly_2")
}

// Once all that waited has arrived, the rest of a long page is not waited for.
func TestHookAppServerStopsAfterTheLastMessageThatWaits(t *testing.T) {
	f := newAppHookFixture(t)
	f.add(t, "wake_idle", "when idle", "")
	for range 20 {
		f.add(t, "hold", "later", "")
	}
	f.run(t, "c1", "wake")
	f.add(t, "wake", "new", "")
	f.answerWith(func(n int, w http.ResponseWriter, r *http.Request) bool {
		if n == 1 {
			hookPartOf(w, r, f.events, 3)
		}
		return n == 1
	})
	start := time.Now()
	out, _ := runHook(t, f.env, f.claimArgs("c2", "wake,wake_idle")...)
	// A read may take 13 s of the fixture's 20 s.
	if took := time.Since(start); took > 10*time.Second || !strings.Contains(out, `"deliveries":["dly_1","dly_22"]`) {
		t.Fatalf("output=%q after %s", out, took)
	}
}

// The read of the newer messages stops while there is time to save the claims.
func TestHookAppServerLeavesTimeToSave(t *testing.T) {
	f := newAppHookFixture(t)
	f.add(t, "wake_idle", "when idle", "")
	f.run(t, "c1", "wake")
	f.answerWith(func(n int, w http.ResponseWriter, r *http.Request) bool {
		if n == 2 {
			hookPartOf(w, r, nil, -1)
		}
		return n == 2
	})
	keepHookSaveShare(t, 0.9) // of 20 s, where a read may otherwise take 13 s
	start := time.Now()
	out, _ := runHook(t, f.env, f.claimArgs("c2", "wake,wake_idle")...)
	if took := time.Since(start); took > 10*time.Second || !strings.Contains(out, `"dly_1"`) || !strings.Contains(out, `"again":true`) {
		t.Fatalf("output=%q after %s", out, took)
	}
}

// A reference that the log does not hold must not hold back the others for good.
func TestHookAppServerGoesOnPastAReferenceTheLogDoesNotHold(t *testing.T) {
	f := newAppHookFixture(t)
	for range 3 {
		f.add(t, "wake_idle", "text", "")
	}
	f.seed(t, `{"poll_cursor":"e1.0","app_cursor":"e1.2","replay":[{"ID":"dly_lost","After":"e1.0","Priority":"wake"},{"ID":"dly_2","After":"e1.1","Priority":"wake_idle"}]}`)
	f.answerWith(func(n int, w http.ResponseWriter, r *http.Request) bool {
		if n == 1 {
			hookPartOf(w, r, f.events, 2)
		}
		return n == 1
	})
	got, _ := f.runCut(t, 500*time.Millisecond, "c1", "wake,wake_idle")
	appHookIDs(t, got, "dly_2")
	f.answerWith(func(n int, w http.ResponseWriter, r *http.Request) bool {
		if n == 1 {
			hookPartOf(w, r, f.events, 1)
		}
		return n == 1
	})
	got, _ = f.runCut(t, 500*time.Millisecond, "c2", "wake,wake_idle")
	appHookIDs(t, got, "dly_3")
}

// Nor may it use up every claim's time and leave nothing done.
func TestHookAppServerGetsOnBehindAReferenceTheLogDoesNotHold(t *testing.T) {
	f := newAppHookFixture(t)
	for range 40 {
		f.add(t, "wake_idle", "text", "")
	}
	f.seed(t, `{"poll_cursor":"e1.0","app_cursor":"e1.40","replay":[{"ID":"dly_lost","After":"e1.0","Priority":"wake"},{"ID":"dly_30","After":"e1.29","Priority":"wake_idle"}]}`)
	f.answerWith(func(n int, w http.ResponseWriter, r *http.Request) bool {
		if n == 1 {
			hookPartOf(w, r, f.events, 2)
		}
		return n == 1
	})
	got, out := f.runCut(t, 500*time.Millisecond, "c1", "wake,wake_idle")
	if !slices.Equal(got.Deliveries, []string{"dly_30"}) {
		t.Fatalf("polls=%q output=%q", f.asked, out)
	}
}

// The hub took all the time to say that a cursor is purged. That is saved at once, or
// the next claim would spend its time on the same answer.
func TestHookAppServerSavesAPurgedReplayWhenTimeRunsShort(t *testing.T) {
	f := newAppHookFixture(t)
	f.add(t, "wake_idle", "text", "")
	f.seed(t, `{"poll_cursor":"e1.0","app_cursor":"e1.1","replay":[{"ID":"dly_gone","After":"purged","Priority":"wake"},{"ID":"dly_1","After":"e1.0","Priority":"wake_idle"}]}`)
	f.purged["purged"] = true
	f.answerWith(func(int, http.ResponseWriter, *http.Request) bool {
		time.Sleep(700 * time.Millisecond)
		return false
	})
	got, out := f.runCut(t, 500*time.Millisecond, "c1", "wake,wake_idle")
	if s := f.state(t); !got.Again || got.Retry || len(got.Deliveries) != 0 || len(f.asked) != 1 || len(s.Replay) != 1 {
		t.Fatalf("output=%q state=%+v polls=%q", out, s, f.asked)
	}
	f.answerWith(nil)
	got, _, _ = f.run(t, "c2", "wake,wake_idle")
	appHookIDs(t, got, "dly_1")
}

// Nor does the claim that saves it go on to newer messages while the next one that waits
// is still to come.
func TestHookAppServerNoNewerMessageAfterAPurgedReplay(t *testing.T) {
	f := newAppHookFixture(t)
	f.add(t, "wake_idle", "text", "")
	f.add(t, "wake", "new", "")
	f.seed(t, `{"poll_cursor":"e1.0","app_cursor":"e1.1","replay":[{"ID":"dly_gone","After":"purged","Priority":"wake"},{"ID":"dly_1","After":"e1.0","Priority":"wake_idle"}]}`)
	f.purged["purged"] = true
	f.answerWith(func(n int, w http.ResponseWriter, r *http.Request) bool {
		if n == 2 {
			hookPartOf(w, r, nil, -1)
		}
		return n == 2
	})
	got, out := f.runCut(t, 500*time.Millisecond, "c1", "wake,wake_idle")
	if s := f.state(t); !got.Again || len(got.Deliveries) != 0 || len(f.asked) != 2 || s.AppCursor != "e1.1" || len(s.Replay) != 1 {
		t.Fatalf("output=%q state=%+v polls=%q", out, s, f.asked)
	}
	f.answerWith(nil)
	got, _, _ = f.run(t, "c2", "wake,wake_idle")
	appHookIDs(t, got, "dly_1", "dly_2")
}

// A page that was cut leads to its last whole event. When that one has no cursor, the
// claim keeps its place, as it does after a whole page without one.
func TestHookAppServerCutPageWithoutACursor(t *testing.T) {
	f := newAppHookFixture(t)
	for range 3 {
		f.add(t, "wake", "text", "")
	}
	f.answerWith(func(_ int, w http.ResponseWriter, r *http.Request) bool {
		evs := slices.Clone(f.events)
		evs[1].Cursor = ""
		hookPartOf(w, r, evs, 2)
		return true
	})
	got, out := f.runCut(t, 500*time.Millisecond, "c1", "wake")
	if s := f.state(t); !got.Retry || len(got.Deliveries) != 0 || s.AppCursor != "e1.0" || len(s.Claims) != 0 {
		t.Fatalf("output=%q state=%+v", out, s)
	}
	f.answerWith(nil)
	got, _, _ = f.run(t, "c2", "wake")
	appHookIDs(t, got, "dly_1", "dly_2", "dly_3")
}

// A claim that got nowhere must not ask for another: the engine would repeat it
// without a pause.
func TestHookAppServerHubThatRepeatsAPage(t *testing.T) {
	f := newAppHookFixture(t)
	for range hookPollLimit {
		f.add(t, "hold", "later", "")
	}
	f.answerWith(func(_ int, w http.ResponseWriter, _ *http.Request) bool {
		hookPage(w, f.events, "e1.32")
		return true
	})
	f.seed(t, `{"poll_cursor":"e1.0","app_cursor":"e1.32","shown":[]}`)
	got, out, _ := f.run(t, "c1", "wake")
	if got.Again || got.Retry || len(got.Deliveries) != 0 || len(f.asked) != 1 || f.state(t).AppCursor != "e1.32" {
		t.Fatalf("output=%q state=%+v polls=%q", out, f.state(t), f.asked)
	}
}

// Receipts between the messages do not spread them over several turns.
func TestHookAppServerGathersMessagesFromSeveralPages(t *testing.T) {
	f := newAppHookFixture(t)
	var want []string
	for i := range hookMaxItems * 13 {
		f.add(t, map[bool]string{true: "wake", false: "hold"}[i%13 == 12], "text", "")
		if i%13 == 12 {
			want = append(want, fmt.Sprintf("dly_%d", i+1))
		}
	}
	got, _, _ := f.run(t, "c1", "wake")
	appHookIDs(t, got, want...)
}

// An event that cannot be read does not take the messages before it along, whatever
// lies between them.
func TestHookAppServerKeepsWhatComesBeforeAnUnreadableEvent(t *testing.T) {
	for _, between := range []int{0, 40, 560} {
		t.Run(fmt.Sprint(between), func(t *testing.T) {
			f := newAppHookFixture(t)
			f.add(t, "wake", "first", "")
			for range between {
				f.add(t, "hold", "later", "")
			}
			f.events = append(f.events, envelope.Event{Cursor: fmt.Sprintf("e1.%d", between+2), Type: "delivery", Data: []byte(`{"delivery_id":"dly_bad","message":7}`)})
			got, out, _ := f.run(t, "c1", "wake")
			appHookIDs(t, got, "dly_1")
			place := fmt.Sprintf("e1.%d", between+1)
			if s := f.state(t); !got.Again || s.AppCursor != place || len(s.Claims) != 1 {
				t.Fatalf("output=%q state=%+v, want %s", out, s, place)
			}
			// The next claim meets it first. The engine then waits before it asks again.
			got, out, _ = f.run(t, "c2", "wake")
			if s := f.state(t); !got.Retry || got.Again || len(got.Deliveries) != 0 || s.AppCursor != place {
				t.Fatalf("next claim: output=%q state=%+v", out, s)
			}
		})
	}
}

// The same for the read of new messages that follows the replay.
func TestHookAppServerKeepsReplayedMessagesWhenTheLogFails(t *testing.T) {
	f := newAppHookFixture(t)
	f.add(t, "wake_idle", "when idle", "")
	f.run(t, "c1", "wake")
	f.add(t, "wake", "new", "")
	f.answerWith(func(n int, w http.ResponseWriter, _ *http.Request) bool {
		if n == 2 {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		} else {
			hookPage(w, f.events[:1], "e1.1")
		}
		return true
	})
	got, out, _ := f.run(t, "c2", "wake,wake_idle")
	appHookIDs(t, got, "dly_1")
	if s := f.state(t); !got.Again || got.Retry || s.AppCursor != "e1.1" || len(s.Claims) != 1 {
		t.Fatalf("output=%q state=%+v", out, s)
	}
	f.answerWith(nil)
	got, _, _ = f.run(t, "c3", "wake,wake_idle")
	appHookIDs(t, got, "dly_2")
}

// Messages claimed before a failed read are not kept when more than the hub
// fails. Without output the engine releases them.
func TestHookAppServerFailedReadThenFailure(t *testing.T) {
	setup := func(t *testing.T, second func(f *appHookFixture)) (*appHookFixture, string) {
		f := newAppHookFixture(t)
		f.add(t, "wake_idle", "when idle", "")
		f.run(t, "c1", "wake")
		before := string(f.bytes(t))
		f.answerWith(func(n int, w http.ResponseWriter, _ *http.Request) bool {
			if n == 2 {
				second(f)
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
			}
			return n == 2
		})
		return f, before
	}
	t.Run("the state cannot be saved", func(t *testing.T) {
		f, before := setup(t, func(f *appHookFixture) {
			// No system replaces a directory that holds something with a file.
			if err := os.Rename(f.path, f.path+".kept"); err != nil {
				t.Error(err)
			}
			if err := os.MkdirAll(filepath.Join(f.path, "in the way"), 0700); err != nil {
				t.Error(err)
			}
		})
		if out, _ := runHookFormatting(t, f.env, append([]string{"hook"}, f.claimArgs("c2", "wake,wake_idle")...)...); out != "" {
			t.Fatalf("output=%q, want none", out)
		}
		if raw, err := os.ReadFile(f.path + ".kept"); err != nil || string(raw) != before {
			t.Fatalf("state=%s, %v", raw, err)
		}
	})
	t.Run("the binding changed after a purged cursor", func(t *testing.T) {
		f, before := setup(t, func(*appHookFixture) {})
		f.answerWith(func(n int, w http.ResponseWriter, _ *http.Request) bool {
			switch n {
			case 2:
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"error":{"code":"cursor_purged","details":{"oldest_cursor":"e1.0"}}}`)
			case 3:
				if err := f.changeOwner(func(b *codexBinding) { b.Generation = strings.Repeat("b", 32) }); err != nil {
					t.Error(err)
				}
			}
			return n == 2
		})
		if out, _ := runHookFormatting(t, f.env, append([]string{"hook"}, f.claimArgs("c2", "wake,wake_idle")...)...); out != "" {
			t.Fatalf("output=%q, want none", out)
		}
		if got := string(f.bytes(t)); got != before {
			t.Fatalf("state=%s, want it unchanged", got)
		}
	})
	t.Run("the binding changed", func(t *testing.T) {
		f, before := setup(t, func(f *appHookFixture) {
			if err := f.changeOwner(func(b *codexBinding) { b.Generation = strings.Repeat("b", 32) }); err != nil {
				t.Error(err)
			}
		})
		if out, _ := runHookFormatting(t, f.env, append([]string{"hook"}, f.claimArgs("c2", "wake,wake_idle")...)...); out != "" {
			t.Fatalf("output=%q, want none", out)
		}
		if got := string(f.bytes(t)); got != before {
			t.Fatalf("state=%s, want it unchanged", got)
		}
	})
}

// marked reports whether the state holds the mark of a claim. The hub's answers and the
// claim's worker ask it too, and must not end the test.
func (f *appHookFixture) marked(t *testing.T) bool {
	t.Helper()
	raw, err := platform.ReadFile(f.path)
	if err != nil {
		t.Error(err)
	}
	return strings.Contains(string(raw), `"app_small":true`)
}

// untilMarked lets the hub's answer wait until the claim has written its mark.
func (f *appHookFixture) untilMarked(t *testing.T) {
	for end := time.Now().Add(15 * time.Second); !f.marked(t) && !t.Failed(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Error("no mark")
		}
	}
}

// runEnded is a claim whose time ends before the hub answers a poll, but after the
// claim has written its mark.
func (f *appHookFixture) runEnded(t *testing.T, nonce, priorities string) string {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.answerWith(func(_ int, _ http.ResponseWriter, r *http.Request) bool {
		f.untilMarked(t)
		cancel()
		<-r.Context().Done()
		return true
	})
	var out, errs bytes.Buffer
	if code := RunContext(ctx, append([]string{"hook"}, f.claimArgs(nonce, priorities)...), strings.NewReader(""), &out, &errs, func(k string) string { return f.env[k] }); code != 0 {
		t.Fatalf("exit %d, stderr=%q", code, errs.String())
	}
	unlock, err := lockPath(t.Context(), f.path+".lock") // its worker outlives it
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	return out.String()
}

// farHubClaim is so far from the hub that a claim asks for a whole page first.
func farHubClaim(t *testing.T) *appHookFixture {
	t.Helper()
	f := newAppHookFixture(t)
	for range 40 {
		f.add(t, "hold", "later", "")
	}
	f.add(t, "wake", "one", "")
	f.mu.Lock()
	f.identityWait = 700 * time.Millisecond
	f.mu.Unlock()
	endHookPollsAfter(t, 500*time.Millisecond)
	return f
}

// waitingClaim has two messages that waited, with others between them, and a new one. A
// read that brings nothing is late after wait.
func waitingClaim(t *testing.T, wait time.Duration) *appHookFixture {
	t.Helper()
	f := newAppHookFixture(t)
	for i := range 80 {
		f.add(t, map[bool]string{true: "wake_idle", false: "hold"}[i%40 == 0], "text", "")
	}
	for f.state(t).AppCursor != "e1.80" {
		f.run(t, "c0", "wake")
	}
	f.add(t, "wake", "new", "")
	endHookPollsAfter(t, wait)
	return f
}

// A claim whose time ended without one event of a whole page leaves a mark. The next
// ones ask for a small page first, until one reaches the end of the log.
func TestHookAppServerAsksForASmallPageAfterAWholeOneThatDidNotFit(t *testing.T) {
	t.Run("new messages", func(t *testing.T) {
		f := farHubClaim(t)
		if out := f.runEnded(t, "c1", "wake"); out != "" || !slices.Equal(f.asked, []string{"e1.0 500"}) || !f.marked(t) {
			t.Fatalf("polls=%q output=%q state=%s", f.asked, out, f.bytes(t))
		}
		f.answerWith(nil)
		out, _ := runHook(t, f.env, f.claimArgs("c2", "wake")...)
		if s := f.state(t); !strings.Contains(out, `"again":true`) || !slices.Equal(f.asked, []string{"e1.0 32"}) || s.AppCursor != "e1.32" || !f.marked(t) {
			t.Fatalf("polls=%q output=%q state=%s", f.asked, out, f.bytes(t))
		}
		f.answerWith(nil)
		out, _ = runHook(t, f.env, f.claimArgs("c3", "wake")...)
		if !strings.Contains(out, `"deliveries":["dly_41"]`) || !slices.Equal(f.asked, []string{"e1.32 32"}) || f.marked(t) {
			t.Fatalf("polls=%q output=%q state=%s", f.asked, out, f.bytes(t))
		}
		f.answerWith(nil)
		runHook(t, f.env, f.claimArgs("c4", "wake")...)
		if !slices.Equal(f.asked, []string{"e1.41 500"}) || f.marked(t) {
			t.Fatalf("after the end of the log: polls=%q state=%s", f.asked, f.bytes(t))
		}
	})
	t.Run("a hook's mark is its own", func(t *testing.T) {
		f := waitingClaim(t, 2*time.Second)
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(f.bytes(t), &fields); err != nil {
			t.Fatal(err)
		}
		fields["poll_short"], fields["poll_small"] = json.RawMessage("true"), json.RawMessage("true")
		raw, _ := json.Marshal(fields)
		f.seed(t, string(raw))
		f.answerWith(nil)
		f.run(t, "c2", "wake,wake_idle")
		if s := readHookState(t, f.path); f.asked[0] != "e1.0" || !s.PollShort || !s.PollSmall || s.AppSmall {
			t.Fatalf("polls=%q state=%+v", f.asked, s)
		}
	})
}

// The same for messages that waited. An answer that must come in time has more of it here
// than a late one has below.
func TestHookAppServerAsksForASmallPageOfWhatWaited(t *testing.T) {
	t.Run("messages that waited", func(t *testing.T) {
		f := waitingClaim(t, 2*time.Second)
		if out := f.runEnded(t, "c1", "wake,wake_idle"); out != "" || !slices.Equal(f.asked, []string{"e1.0"}) || !f.marked(t) {
			t.Fatalf("polls=%q output=%q state=%s", f.asked, out, f.bytes(t))
		}
		f.answerWith(nil)
		got, out, _ := f.run(t, "c2", "wake,wake_idle")
		appHookIDs(t, got, "dly_1", "dly_41", "dly_81")
		if !slices.Equal(f.asked, []string{"e1.0 32", "e1.40", "e1.80 32"}) || f.marked(t) {
			t.Fatalf("polls=%q output=%q state=%s", f.asked, out, f.bytes(t))
		}
	})
	t.Run("a part in time", func(t *testing.T) {
		f := waitingClaim(t, 2*time.Second)
		f.answerWith(func(n int, w http.ResponseWriter, r *http.Request) bool {
			if n == 1 {
				hookPartOf(w, r, f.events, 3)
			}
			return n == 1
		})
		// The save would drop a mark again, so this looks before it.
		marked, previous := false, hookAfterPoll
		defer func() { hookAfterPoll = previous }()
		hookAfterPoll = func() { marked = marked || f.marked(t) }
		out, _ := runHook(t, f.env, f.claimArgs("c1", "wake,wake_idle")...)
		if !strings.Contains(out, `"deliveries":["dly_1"]`) || marked || f.marked(t) {
			t.Fatalf("output=%q marked=%t state=%s", out, marked, f.bytes(t))
		}
	})
}

// A claim that ends in time leaves the mark as it was, or takes it away, also when its
// page was late.
func TestHookAppServerMarkAfterALatePage(t *testing.T) {
	t.Run("late, but in time", func(t *testing.T) {
		f := waitingClaim(t, 500*time.Millisecond)
		f.answerWith(func(n int, _ http.ResponseWriter, _ *http.Request) bool {
			if n == 1 {
				f.untilMarked(t)
			}
			return false
		})
		out, _ := runHook(t, f.env, f.claimArgs("c1", "wake,wake_idle")...)
		if !strings.Contains(out, `"deliveries":["dly_1","dly_41"`) || f.marked(t) {
			t.Fatalf("output=%q state=%s", out, f.bytes(t))
		}
	})
	t.Run("late, and the page comes before the mark", func(t *testing.T) {
		f := waitingClaim(t, 500*time.Millisecond)
		marks, previous := make(chan func(), 8), hookLate // room for more than the one that is right
		defer func() { hookLate = previous }()
		hookLate = func(mark func()) { marks <- mark }
		f.answerWith(func(n int, _ http.ResponseWriter, r *http.Request) bool {
			if n == 1 {
				select {
				case mark := <-marks:
					marks <- mark
				case <-r.Context().Done():
				}
			}
			return false
		})
		out, _ := runHook(t, f.env, f.claimArgs("c1", "wake,wake_idle")...)
		before := string(f.bytes(t))
		if !strings.Contains(out, `"deliveries":["dly_1","dly_41"`) || len(marks) != 1 {
			t.Fatalf("output=%q marks=%d state=%s", out, len(marks), before)
		}
		// The claim holds the lock no more, so a mark could now undo what another one saved.
		if (<-marks)(); string(f.bytes(t)) != before {
			t.Fatalf("state=%s, want %s", f.bytes(t), before)
		}
	})
	t.Run("a late failure", func(t *testing.T) {
		f := waitingClaim(t, 500*time.Millisecond)
		before := string(f.bytes(t))
		f.answerWith(func(_ int, w http.ResponseWriter, _ *http.Request) bool {
			f.untilMarked(t)
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return true
		})
		out, _ := runHook(t, f.env, f.claimArgs("c1", "wake,wake_idle")...)
		if !strings.Contains(out, `"retry":true`) || string(f.bytes(t)) != before {
			t.Fatalf("output=%q state=%s, want %s", out, f.bytes(t), before)
		}
	})
	t.Run("a failure keeps the mark as it was", func(t *testing.T) {
		for _, small := range []bool{false, true} {
			f := waitingClaim(t, 500*time.Millisecond)
			if small {
				f.runEnded(t, "c1", "wake,wake_idle")
			}
			before := string(f.bytes(t))
			f.answerWith(func(_ int, w http.ResponseWriter, _ *http.Request) bool {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return true
			})
			got, out, _ := f.run(t, "c2", "wake,wake_idle")
			if !got.Retry || f.marked(t) != small || string(f.bytes(t)) != before {
				t.Fatalf("small=%t: output=%q state=%s, want %s", small, out, f.bytes(t), before)
			}
		}
	})
}
