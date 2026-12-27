package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
)

// pagingHub serves one log as GET /v1/events does. Its events are numbered from
// 1, so event n has the cursor e1.n.
type pagingHub struct {
	mu     sync.Mutex
	events []envelope.Event
	acked  int  // where a poll without after= starts
	old    bool // from before limit=: it ignores it
	// answer, when set, may take over a request for events; n counts them from 1.
	answer func(n int, w http.ResponseWriter, r *http.Request) bool
	polls  []string // "after limit" of every request for events
	acks   []string
}

func (h *pagingHub) serve(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if r.URL.Path == "/v1/peers/me" {
		fmt.Fprint(w, `{"kind":"peer","peer_id":"peer_test"}`)
		return
	}
	if r.URL.Path == "/v1/ack" {
		var b struct{ Cursor string }
		_ = json.NewDecoder(r.Body).Decode(&b)
		h.acks = append(h.acks, b.Cursor)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	after, limit := r.URL.Query().Get("after"), r.URL.Query().Get("limit")
	h.polls = append(h.polls, strings.TrimSpace(after+" "+limit))
	if h.answer != nil && h.answer(len(h.polls), w, r) {
		return
	}
	hookPage(w, h.page(after, limit), h.next(after, limit))
}

// page is the answer's events for the query.
func (h *pagingHub) page(after, limit string) []envelope.Event {
	start, size := h.acked, hookPageLimit
	if after == "head" {
		start = len(h.events)
	} else if after != "" {
		_, _ = fmt.Sscanf(after, "e1.%d", &start)
	}
	if limit != "" && !h.old {
		size, _ = strconv.Atoi(limit)
	}
	return h.events[start:min(start+size, len(h.events))]
}

func (h *pagingHub) next(after, limit string) string {
	if page := h.page(after, limit); len(page) > 0 {
		return page[len(page)-1].Cursor
	}
	if after == "head" || after == "" {
		return fmt.Sprintf("e1.%d", len(h.events))
	}
	return after
}

// receipts adds n events that no hook shows.
func (h *pagingHub) receipts(n int) *pagingHub {
	for range n {
		h.events = append(h.events, envelope.Event{Cursor: fmt.Sprintf("e1.%d", len(h.events)+1), Type: "receipt", Data: []byte(`{}`)})
	}
	return h
}

func (h *pagingHub) deliveries(n int, text string) *pagingHub {
	for range n {
		h.events = append(h.events, hookEvent(len(h.events)+1, text))
	}
	return h
}

func (h *pagingHub) asked() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.polls)
}

// endHookPollsAfter makes a read of the log stop after d, where the product
// stops at two thirds of the time left. The rest of the run keeps the time that
// a slow runner needs. Call it after the fixture, which sets the budget.
func endHookPollsAfter(t *testing.T, d time.Duration) {
	t.Helper()
	previous := hookPollShare
	hookPollShare = float64(d) / float64(hookBudget)
	t.Cleanup(func() { hookPollShare = previous })
	awaitHookWorkers(t) // one left behind still reads the share
}

// keepHookSaveShare keeps another share of the runs for the save.
func keepHookSaveShare(t *testing.T, share float64) {
	t.Helper()
	hook, claim := hookSaveShare, hookClaimSaveShare
	hookSaveShare, hookClaimSaveShare = share, share
	t.Cleanup(func() { hookSaveShare, hookClaimSaveShare = hook, claim })
	awaitHookWorkers(t) // one left behind still reads the share
}

func TestHookPollTime(t *testing.T) {
	if got := hookPollTime(1500 * time.Millisecond); got != time.Second {
		t.Fatalf("a read may take %s of 1.5 s, want 1 s", got)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()
	run := newHookReadTime(ctx, hookClaimSaveShare)
	hook := newHookReadTime(ctx, hookSaveShare)
	if !run.more(true, 0) || !newHookReadTime(t.Context(), hookClaimSaveShare).more(true, time.Hour) {
		t.Fatal("no time at the start of a run")
	}
	if run.more(true, 50*time.Minute) || !run.more(false, 50*time.Minute) {
		t.Fatal("only a run that holds messages gives up a read that would end too late")
	}
	end, _ := ctx.Deadline()
	if last, save := end.Sub(run.last).Round(time.Minute), end.Sub(run.save).Round(time.Minute); last != 20*time.Minute || save != 12*time.Minute {
		t.Fatalf("the last read of an hour starts %s and ends %s before the end, want 20 and 12 minutes", last, save)
	}
	if last, save := end.Sub(hook.last).Round(time.Minute), end.Sub(hook.save).Round(time.Minute); last != 20*time.Minute || save != 6*time.Minute {
		t.Fatalf("that of a hook starts %s and ends %s before the end, want 20 and 6 minutes", last, save)
	}
	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Hour))
	defer cancel()
	if newHookReadTime(expired, hookClaimSaveShare).more(false, 0) {
		t.Fatal("time left in an expired run")
	}
}

// A read timer that already fired counts as late even if its AfterFunc
// callback goroutine has not yet executed late.Store(true) when hookPoll
// calls timer.Stop().
func TestHookPollFiredTimerCountsAsLate(t *testing.T) {
	firedTimer := func() *time.Timer {
		done := make(chan struct{})
		tm := time.AfterFunc(0, func() { close(done) })
		<-done
		return tm
	}
	setFiredHookPollTimer := func(t *testing.T) (delayed func()) {
		t.Helper()
		previous := hookPollAfterFunc
		var mu sync.Mutex
		var callbacks []func()
		hookPollAfterFunc = func(_ time.Duration, f func()) *time.Timer {
			mu.Lock()
			callbacks = append(callbacks, f)
			mu.Unlock()
			return firedTimer()
		}
		t.Cleanup(func() {
			hookPollAfterFunc = previous
			awaitHookWorkers(t)
		})
		awaitHookWorkers(t)
		return func() {
			mu.Lock()
			cbs := slices.Clone(callbacks)
			mu.Unlock()
			for _, cb := range cbs {
				cb()
			}
		}
	}

	t.Run("patient full page", func(t *testing.T) {
		h := (&pagingHub{}).receipts(hookPollLimit)
		srv := httptest.NewServer(http.HandlerFunc(h.serve))
		t.Cleanup(srv.Close)
		runDelayed := setFiredHookPollTimer(t)
		a := &app{ctx: t.Context()}
		page, err := a.hookPoll(newClient(srv.URL, "vn_peer_test"), hookRead{after: "e1.0", limit: hookPollLimit, patient: true})
		if err != nil {
			t.Fatalf("hookPoll: %v", err)
		}
		if !page.late {
			t.Fatalf("page.late = false after timer already fired (Stop() == false)")
		}
		runDelayed()
	})

	t.Run("paging loop stops after fired timer", func(t *testing.T) {
		h := (&pagingHub{}).receipts(hookPollLimit).deliveries(1, "later")
		env, path := hookFixture(t, h.serve)
		seedHook(t, path, "e1.0")
		runDelayed := setFiredHookPollTimer(t)
		out, _ := runHook(t, env, "--event", "user-prompt")
		runDelayed()
		if got := h.asked(); !slices.Equal(got, []string{"e1.0 32"}) {
			t.Fatalf("polls=%q out=%q, want stop after late first page", got, out)
		}
		if s := readHookState(t, path); !s.PollShort || s.PollCursor != "e1.32" {
			t.Fatalf("state=%+v, want PollShort at e1.32", s)
		}
	})

	t.Run("cursor_purged preserves late", func(t *testing.T) {
		h := &pagingHub{}
		h.answer = func(_ int, w http.ResponseWriter, _ *http.Request) bool {
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"error":{"code":"cursor_purged","details":{"oldest_cursor":"e1.1"}}}`)
			return true
		}
		srv := httptest.NewServer(http.HandlerFunc(h.serve))
		t.Cleanup(srv.Close)
		runDelayed := setFiredHookPollTimer(t)
		a := &app{ctx: t.Context()}
		page, err := a.hookPoll(newClient(srv.URL, "vn_peer_test"), hookRead{after: "e1.0", limit: hookPollLimit, patient: true})
		runDelayed()
		if !hookPurged(err) {
			t.Fatalf("err=%v, want cursor_purged", err)
		}
		if !page.late {
			t.Fatalf("page.late = false on late cursor_purged error")
		}
	})
}

func TestHookAsksForASmallPage(t *testing.T) {
	for _, tc := range []struct {
		name   string
		events int
		old    bool
		footer string
	}{
		{"more than a page", 100, false, "(+24 or more more not shown yet:"},
		{"exactly a page", 32, false, "(+24 or more more not shown yet:"},
		{"less than a page", 31, false, "(+23 more not shown yet:"},
		// A hub that ignores the limit may send more than was asked for.
		{"old hub, whole log", 100, true, "(+92 more not shown yet:"},
		{"old hub, full page", 600, true, "(+492 or more more not shown yet:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := (&pagingHub{old: tc.old}).deliveries(tc.events, "text")
			env, path := hookFixture(t, h.serve)
			seedHook(t, path, "e1.0")
			out, _ := runHook(t, env, "--event", "user-prompt")
			if ctx := contextOf(t, out); strings.Count(ctx, "delivery=dly_") != hookMaxItems || !strings.Contains(ctx, tc.footer) {
				t.Fatalf("context=%q, want %d items and %q", ctx, hookMaxItems, tc.footer)
			}
			if s := readHookState(t, path); s.PollCursor != "e1.8" || len(s.Shown) != hookMaxItems || len(s.Displayed) != hookMaxItems {
				t.Fatalf("state=%+v", s)
			}
			if got := h.asked(); !slices.Equal(got, []string{"e1.0 32"}) {
				t.Fatalf("polls=%q", got)
			}
		})
	}
}

// Receipts, presence and messages that were shown already fill a small page too.
func TestHookReadsPastPagesWithoutNews(t *testing.T) {
	t.Run("receipts", func(t *testing.T) {
		h := (&pagingHub{}).receipts(70).deliveries(1, "behind two pages")
		env, path := hookFixture(t, h.serve)
		seedHook(t, path, "e1.0")
		out, _ := runHook(t, env, "--event", "user-prompt")
		if ctx := contextOf(t, out); !strings.Contains(ctx, "behind two pages") || strings.Contains(ctx, "not shown yet") {
			t.Fatalf("context=%q", ctx)
		}
		if got := h.asked(); !slices.Equal(got, []string{"e1.0 32", "e1.32 500"}) || readHookState(t, path).PollCursor != "e1.71" {
			t.Fatalf("polls=%q state=%+v", got, readHookState(t, path))
		}
	})
	t.Run("shown before", func(t *testing.T) {
		h := (&pagingHub{}).deliveries(40, "text")
		env, path := hookFixture(t, h.serve)
		seedHook(t, path, "e1.0")
		for range 5 { // 8 a run
			runHook(t, env, "--event", "user-prompt")
		}
		h.mu.Lock()
		h.deliveries(1, "the only new one")
		h.polls = nil
		h.mu.Unlock()
		if err := (stateFile{path}).update(t.Context(), func(s *hookState) error { s.PollCursor = "e1.0"; return nil }); err != nil {
			t.Fatal(err)
		}
		out, _ := runHook(t, env, "--event", "user-prompt", "--auto-ack")
		if ctx := contextOf(t, out); strings.Count(ctx, "delivery=dly_") != 1 || !strings.Contains(ctx, "the only new one") {
			t.Fatalf("context=%q", ctx)
		}
		// The check before the ack reads everything since the last one.
		if got := h.asked(); !slices.Equal(got, []string{"e1.0 32", "e1.32 500", ""}) || !slices.Equal(h.acks, []string{"e1.41"}) {
			t.Fatalf("polls=%q acks=%q", got, h.acks)
		}
	})
	t.Run("old hub", func(t *testing.T) {
		h := (&pagingHub{old: true}).receipts(500).deliveries(1, "behind a full page")
		env, path := hookFixture(t, h.serve)
		seedHook(t, path, "e1.0")
		out, _ := runHook(t, env, "--event", "user-prompt")
		if !strings.Contains(contextOf(t, out), "behind a full page") {
			t.Fatalf("out=%q", out)
		}
	})
	t.Run("nothing new", func(t *testing.T) {
		h := (&pagingHub{}).receipts(160)
		env, path := hookFixture(t, h.serve)
		seedHook(t, path, "e1.0")
		out, _ := runHook(t, env, "--event", "user-prompt")
		if s := readHookState(t, path); out != "" || s.PollCursor != "e1.160" || len(h.asked()) != 2 {
			t.Fatalf("out=%q state=%+v polls=%q", out, s, h.asked())
		}
	})
	t.Run("whole pages after the first", func(t *testing.T) {
		h := (&pagingHub{}).receipts(700).deliveries(1, "one").receipts(40).deliveries(1, "two")
		env, path := hookFixture(t, h.serve)
		seedHook(t, path, "e1.0")
		out, _ := runHook(t, env, "--event", "user-prompt")
		if ctx := contextOf(t, out); strings.Count(ctx, "delivery=dly_") != 2 {
			t.Fatalf("context=%q", ctx)
		}
		if got := h.asked(); !slices.Equal(got, []string{"e1.0 32", "e1.32 500", "e1.532 500"}) {
			t.Fatalf("polls=%q", got)
		}
	})
	t.Run("a hub that repeats itself", func(t *testing.T) {
		h := (&pagingHub{}).receipts(hookPageLimit)
		h.answer = func(_ int, w http.ResponseWriter, r *http.Request) bool {
			limit := r.URL.Query().Get("limit")
			hookPage(w, h.page("e1.0", limit), h.next("e1.0", limit))
			return true
		}
		env, path := hookFixture(t, h.serve)
		seedHook(t, path, "e1.0")
		runHook(t, env, "--event", "user-prompt")
		if got := h.asked(); len(got) != 3 {
			t.Fatalf("polls=%q, want the first one without progress to end it", got)
		}
		if s := readHookState(t, path); s.PollShort {
			t.Fatalf("state=%+v, but the time was not short", s)
		}
	})
}

func TestHookReadLimit(t *testing.T) {
	now := time.Now()
	run := hookReadTime{last: now.Add(10 * time.Hour), save: now.Add(12 * time.Hour)}
	for _, tc := range []struct {
		took time.Duration
		want int
	}{
		{0, 32}, {5 * time.Hour, 32},
		{7 * time.Hour, hookPageLimit},  // the read after this one could start, but not end
		{11 * time.Hour, hookPageLimit}, // it could not start
	} {
		if got := run.limit(tc.took); got != tc.want {
			t.Errorf("limit after a request of %s = %d, want %d", tc.took, got, tc.want)
		}
	}
	if got := (hookReadTime{}).limit(time.Hour); got != 32 {
		t.Errorf("limit in a run without an end = %d, want 32", got)
	}
}

// A read of a whole page ends at the ninth message, and one that the run shows already
// is none of them.
func TestHookPast(t *testing.T) {
	s := &hookState{Shown: []string{"dly_1"}, Displayed: []string{"dly_1"}}
	enough := hookPast(s, 2, func(ev envelope.Event) bool { return ev.Type == "delivery" })
	for i, step := range []struct {
		id   string
		want bool
	}{{"dly_1", false}, {"dly_2", false}, {"", false}, {"dly_3", false}, {"dly_3", false}, {"dly_4", true}} {
		if got := enough(envelope.Event{Type: "delivery"}, step.id); got != step.want {
			t.Fatalf("event %d (%q): enough=%t, want %t", i+1, step.id, got, step.want)
		}
	}
	enough = hookPast(s, 0, func(ev envelope.Event) bool { return ev.Type != "delivery" })
	if enough(envelope.Event{Type: "delivery"}, "dly_9") {
		t.Fatal("a message that the run does not take ended the read")
	}
}

// Once a run has more than it can show, the rest of a long page is not waited for.
func TestHookStopsAWholePageAfterTheNinthMessage(t *testing.T) {
	for _, before := range []int{0, 4} { // messages on the first page
		t.Run(fmt.Sprint(before), func(t *testing.T) {
			h := (&pagingHub{}).receipts(hookPollLimit-before).deliveries(before, "text").receipts(8).deliveries(30, "text")
			h.answer = func(n int, w http.ResponseWriter, r *http.Request) bool {
				if n == 2 {
					hookPartOf(w, r, h.events[hookPollLimit:], 8+hookMaxItems-before+1)
				}
				return n == 2
			}
			env, path := hookFixture(t, h.serve)
			seedHook(t, path, "e1.0")
			start := time.Now()
			out, _ := runHook(t, env, "--event", "user-prompt")
			// A read may take 13 s of the fixture's 20 s.
			if took := time.Since(start); took > 10*time.Second {
				t.Fatalf("the read of the second page took %s", took)
			}
			if ctx := contextOf(t, out); strings.Count(ctx, "delivery=dly_") != hookMaxItems || !strings.Contains(ctx, "(+1 or more more not shown yet:") {
				t.Fatalf("context=%q", ctx)
			}
			if s := readHookState(t, path); s.PollCursor != fmt.Sprintf("e1.%d", 48-before) || s.PollShort {
				t.Fatalf("state=%+v", s)
			}
		})
	}
}

// A run that ended for lack of time leaves a mark, and the next one asks for a whole
// page at once. The mark goes with a run that shows all it can or reaches the end.
func TestHookAsksForAWholePageAfterAShortRun(t *testing.T) {
	short := func(t *testing.T, h *pagingHub) (map[string]string, string) {
		t.Helper()
		env, path := hookFixture(t, h.serve)
		seedHook(t, path, "e1.0")
		h.answer = func(n int, _ http.ResponseWriter, _ *http.Request) bool {
			if n == 1 {
				time.Sleep(700 * time.Millisecond)
			}
			return false
		}
		share := hookPollShare
		endHookPollsAfter(t, 500*time.Millisecond)
		runHook(t, env, "--event", "user-prompt")
		hookPollShare = share // the next run has time
		if s := readHookState(t, path); !s.PollShort || s.PollCursor != "e1.32" {
			t.Fatalf("state=%+v, want the mark", s)
		}
		return env, path
	}
	t.Run("to the end of the log", func(t *testing.T) {
		h := (&pagingHub{}).receipts(400).deliveries(1, "behind the receipts")
		env, path := short(t, h)
		out, _ := runHook(t, env, "--event", "user-prompt")
		if s := readHookState(t, path); !strings.Contains(out, "behind the receipts") || bool(s.PollShort) {
			t.Fatalf("out=%q state=%+v", out, s)
		}
		if raw, err := os.ReadFile(path); err != nil || strings.Contains(string(raw), "poll_short") {
			t.Fatalf("state=%s, %v", raw, err)
		}
		runHook(t, env, "--event", "user-prompt")
		if got := h.asked(); !slices.Equal(got, []string{"e1.0 32", "e1.32 500", "e1.401 32"}) {
			t.Fatalf("polls=%q", got)
		}
	})
	t.Run("all that a run can show", func(t *testing.T) {
		// More than a page is left behind them.
		h := (&pagingHub{}).receipts(40).deliveries(600, "text")
		env, path := short(t, h)
		runHook(t, env, "--event", "user-prompt")
		if s := readHookState(t, path); s.PollShort || s.PollCursor != "e1.48" {
			t.Fatalf("state=%+v", s)
		}
		runHook(t, env, "--event", "user-prompt")
		if got := h.asked(); !slices.Equal(got, []string{"e1.0 32", "e1.32 500", "e1.48 32"}) {
			t.Fatalf("polls=%q", got)
		}
	})
	t.Run("fewer, because they are long", func(t *testing.T) {
		h := (&pagingHub{}).receipts(40).deliveries(30, strings.Repeat(`"`, 300))
		env, path := short(t, h)
		a := &app{ctx: t.Context(), stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard, getenv: func(k string) string { return env[k] }, inHook: true}
		shown := 0
		a.hookRun([]string{"--event", "user-prompt"}, hookNow, hookAfterPoll, func(data []byte) error {
			shown = strings.Count(string(data), "delivery=dly_")
			return nil
		}, hookPipeAtomicBytes)
		if s := readHookState(t, path); shown == 0 || shown >= hookMaxItems || !s.PollShort {
			t.Fatalf("%d messages, state=%+v, want the mark for those that did not fit", shown, s)
		}
	})
	t.Run("a failure keeps the mark", func(t *testing.T) {
		h := (&pagingHub{}).receipts(400).deliveries(1, "text")
		env, path := short(t, h)
		h.mu.Lock()
		h.answer = func(_ int, w http.ResponseWriter, _ *http.Request) bool {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return true
		}
		h.mu.Unlock()
		runHook(t, env, "--event", "user-prompt")
		if s := readHookState(t, path); !s.PollShort || s.PollSmall || s.PollCursor != "e1.32" {
			t.Fatalf("state=%+v", s)
		}
	})
	t.Run("a purged cursor", func(t *testing.T) {
		h := (&pagingHub{}).receipts(400).deliveries(1, "text")
		env, _ := short(t, h)
		h.mu.Lock()
		h.polls = nil
		h.answer = func(n int, w http.ResponseWriter, _ *http.Request) bool {
			if n == 1 {
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"error":{"code":"cursor_purged","details":{"oldest_cursor":"e1.50"}}}`)
			}
			return n == 1
		}
		h.mu.Unlock()
		out, _ := runHook(t, env, "--event", "user-prompt")
		if got := h.asked(); !strings.Contains(out, "delivery=dly_401 ") || !slices.Equal(got, []string{"e1.32 500", "e1.50 500"}) {
			t.Fatalf("polls=%q out=%q", got, out)
		}
	})
}

// A whole page can be too much for the time of a run, where a small one is not. No two
// prompts in a row may then bring nothing.
func TestHookAsksForASmallPageAfterAWholeOneThatDidNotFit(t *testing.T) {
	hookCatchSIGPIPE() // its goroutine must not belong to a bubble
	logs := map[string]*pagingHub{"a message behind 400 other events": (&pagingHub{}).receipts(400).deliveries(1, "text")}
	for _, others := range []int{12, 31} {
		h := &pagingHub{}
		for range hookMaxItems {
			h.receipts(others).deliveries(1, "text")
		}
		logs[fmt.Sprintf("%d messages, %d other events before each", hookMaxItems, others)] = h
	}
	for name, log := range logs {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := &pagingHub{events: log.events}
				h.answer = func(_ int, w http.ResponseWriter, r *http.Request) bool {
					page := h.page(r.URL.Query().Get("after"), "")
					whole := r.URL.Query().Get("limit") == strconv.Itoa(hookPageLimit) && len(page) > 0
					if whole {
						hookPartOf(w, r, page, 0)
					}
					return whole
				}
				env, path, next := hookFarHub(t, 400*time.Millisecond, true, h)
				want := 0
				for _, ev := range log.events {
					if ev.Type == "delivery" {
						want++
					}
				}
				shown, idle, place := 0, 0, "e1.0"
				for prompt := 1; shown < want; prompt++ {
					out, _ := runHook(t, env, "--event", "user-prompt")
					synctest.Wait() // for the worker of a run whose time was up
					next()
					n := len(hookDeliveries.FindAllString(out, -1))
					s := readHookState(t, path)
					if shown, idle = shown+n, idle+1; n > 0 || s.PollCursor != place {
						idle, place = 0, s.PollCursor
					}
					if idle > 1 || prompt > 20 {
						t.Fatalf("%d of %d messages after %d prompts, %d without progress; state=%+v polls=%q", shown, want, prompt, idle, s, h.asked())
					}
				}
				runHook(t, env, "--event", "user-prompt") // a full page was not yet the end of the log
				if raw, err := os.ReadFile(path); err != nil || strings.Contains(string(raw), "poll_s") {
					t.Fatalf("at the end of the log: state=%s, %v", raw, err)
				}
			})
		})
	}
}

// Only a run whose time was up while it waited for a whole page writes that down.
func TestHookSmallMark(t *testing.T) {
	run := func(t *testing.T, s hookState, answer func(h *stallHub, n int, w http.ResponseWriter, r *http.Request) bool, args ...string) (*stallHub, string, hookState) {
		h := newStallHub()
		h.receipts(40).deliveries(1, "text")
		h.answer = func(n int, w http.ResponseWriter, r *http.Request) bool { return answer(h, n, w, r) }
		env, path := hookFixture(t, h.serve)
		s.PollCursor, s.Shown = "e1.0", []string{}
		seedState(t, path, s)
		_, out := h.run(t, env, time.Now(), "user-prompt", args...)
		return h, out, h.settled(t, path)
	}
	hang := func(h *stallHub, r *http.Request) bool {
		h.end()
		<-r.Context().Done()
		return true
	}
	t.Run("nothing of a whole page", func(t *testing.T) {
		h, _, s := run(t, hookState{PollShort: true}, func(h *stallHub, _ int, _ http.ResponseWriter, r *http.Request) bool { return hang(h, r) })
		if got := h.asked(); !slices.Equal(got, []string{"e1.0 500"}) || !bool(s.PollSmall && s.PollShort) || s.PollStalls != 1 || s.PollCursor != "e1.0" {
			t.Fatalf("polls=%q state=%+v", got, s)
		}
	})
	t.Run("nothing of a small page", func(t *testing.T) {
		if _, _, s := run(t, hookState{}, func(h *stallHub, _ int, _ http.ResponseWriter, r *http.Request) bool { return hang(h, r) }); s.PollSmall {
			t.Fatalf("state=%+v", s)
		}
	})
	t.Run("a small page first, and then the end of the log", func(t *testing.T) {
		h, out, s := run(t, hookState{PollShort: true, PollSmall: true}, func(*stallHub, int, http.ResponseWriter, *http.Request) bool { return false })
		if got := h.asked(); !slices.Equal(got, []string{"e1.0 32", "e1.32 500"}) || !strings.Contains(out, "delivery=dly_41 ") || bool(s.PollSmall || s.PollShort) {
			t.Fatalf("polls=%q out=%q state=%+v", got, out, s)
		}
	})
	t.Run("a small page first, and then all that a run can show", func(t *testing.T) {
		h, out, s := run(t, hookState{PollShort: true, PollSmall: true}, func(h *stallHub, _ int, _ http.ResponseWriter, _ *http.Request) bool {
			h.events = nil
			h.deliveries(40, "text") // more than a page, so this is not the end of the log
			return false
		})
		if got := h.asked(); !slices.Equal(got, []string{"e1.0 32"}) || strings.Count(out, "delivery=dly_") != hookMaxItems || bool(s.PollSmall || s.PollShort) {
			t.Fatalf("polls=%q out=%q state=%+v", got, out, s)
		}
	})
	t.Run("a failure keeps it as it was", func(t *testing.T) {
		for _, small := range []hookMark{false, true} {
			_, _, s := run(t, hookState{PollShort: true, PollSmall: small}, func(_ *stallHub, _ int, w http.ResponseWriter, _ *http.Request) bool {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return true
			})
			if s.PollSmall != small || !s.PollShort {
				t.Fatalf("state=%+v, want poll_small %t", s, small)
			}
		}
	})
	t.Run("the page arrived, and the check before the ack hangs", func(t *testing.T) {
		// The messages do not all fit, so the run does not reach the end of the log.
		_, out, s := run(t, hookState{PollShort: true}, func(h *stallHub, n int, _ http.ResponseWriter, r *http.Request) bool {
			if n == 1 {
				h.deliveries(7, strings.Repeat(`"`, 300))
			}
			return n == 2 && hang(h, r)
		}, "--auto-ack")
		if !strings.Contains(out, "delivery=dly_41 ") || !bool(s.PollShort) || bool(s.PollSmall) || s.PollStalls != 1 {
			t.Fatalf("out=%q state=%+v", out, s)
		}
	})
}

// A vecnet from before the marks reads the file, and drops them when it writes. A strict
// writer of this one removes them with the identity they were for.
func TestHookMarksInTheStateFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.json")
	marked := hookState{PollCursor: "e1.0", Shown: []string{}, PollShort: true, PollSmall: true, AppSmall: true}
	seedState(t, path, marked)
	if s := readHookState(t, path); !s.PollShort || !s.PollSmall || !s.AppSmall {
		t.Fatalf("state=%+v", s)
	}
	oldWriter(t, path)
	if s := readHookState(t, path); s.PollShort || s.PollSmall || s.AppSmall || s.PollCursor != "e1.0" {
		t.Fatalf("state=%+v", s)
	}
	id := hookIdentity{Hub: "http://hub", Caller: "peer_a", Cred: "0123456789abcdef"}
	marked.Hub, marked.Caller, marked.Cred = id.Hub, id.Caller, id.Cred
	seedState(t, path, marked)
	id.Hub = "http://other"
	if err := (stateFile{path}).updateMode(t.Context(), func(s *hookState) error { s.bind(id); return nil }, true, false); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(path); err != nil || strings.Contains(string(raw), "poll_s") || strings.Contains(string(raw), "app_small") {
		t.Fatalf("a mark survived the reset: %s, %v", raw, err)
	}
}

// A mark with a value that this version does not know counts as not set. The run keeps
// its place and what it has shown.
func TestHookMarkWithAnotherValue(t *testing.T) {
	for _, value := range []string{`true`, `false`, `null`, `1`, `"whole"`, `{"a":[true]}`} {
		t.Run(value, func(t *testing.T) {
			h := (&pagingHub{}).deliveries(3, "text")
			env, path := hookFixture(t, h.serve)
			small, want := value, "e1.0 32"
			if value == "true" { // as an earlier build of this version wrote it
				small, want = "false", "e1.0 500"
			}
			raw := fmt.Sprintf(`{"hub":%q,"caller":"peer_test","cred":%q,"poll_cursor":"e1.0","shown":["dly_1"],"displayed":["dly_1"],"poll_short":%s,"poll_small":%s,"app_small":%s}`, normalizeHub(hookFixtureHub(t, env)), hookCredential("vn_peer_test"), value, small, value)
			seedHook(t, path, "e1.0") // makes the directory
			if err := cliFixtureWriteFile(path, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			out, _ := runHook(t, env, "--event", "user-prompt")
			if got := hookDeliveries.FindAllString(out, -1); !slices.Equal(got, []string{"delivery=dly_2 ", "delivery=dly_3 "}) || !slices.Equal(h.asked(), []string{want}) {
				t.Fatalf("polls=%q out=%q", h.asked(), out)
			}
			if s := readHookState(t, path); s.PollCursor != "e1.3" || !slices.Equal(s.Displayed, []string{"dly_1", "dly_2", "dly_3"}) {
				t.Fatalf("state=%+v", s)
			}
		})
	}
}

// The read after a message stops while there is time to save it.
func TestHookLeavesTimeToSave(t *testing.T) {
	h := (&pagingHub{}).receipts(31).deliveries(1, "text").receipts(40)
	h.answer = func(n int, w http.ResponseWriter, r *http.Request) bool {
		if n == 2 {
			hookPartOf(w, r, nil, -1)
		}
		return n == 2
	}
	env, path := hookFixture(t, h.serve)
	seedHook(t, path, "e1.0")
	keepHookSaveShare(t, 0.9) // of 20 s, where a read may otherwise take 13 s
	start := time.Now()
	out, _ := runHook(t, env, "--event", "user-prompt")
	if took := time.Since(start); took > 10*time.Second || !strings.Contains(contextOf(t, out), "delivery=dly_32 ") {
		t.Fatalf("out=%q after %s", out, took)
	}
	if s := readHookState(t, path); s.PollCursor != "e1.32" || !s.PollShort || len(s.Displayed) != 1 {
		t.Fatalf("state=%+v", s)
	}
}

// An event that stops the hook does not take the messages before it along, whatever
// lies between them.
func TestHookShowsWhatComesBeforeAnEventThatStopsIt(t *testing.T) {
	for _, between := range []int{0, 40, 560} {
		for name, bad := range map[string]func(h *pagingHub) []claimRef{
			"claimed for Codex": func(h *pagingHub) []claimRef {
				h.deliveries(1, "claimed")
				return []claimRef{{ID: fmt.Sprintf("dly_%d", len(h.events)), After: "e1.0", Priority: "wake", Claim: "c1"}}
			},
			"unreadable": func(h *pagingHub) []claimRef {
				h.events = append(h.events, envelope.Event{Cursor: fmt.Sprintf("e1.%d", len(h.events)+1), Type: "delivery", Data: []byte(`{"delivery_id":"dly_bad","message":7}`)})
				return nil
			},
		} {
			t.Run(fmt.Sprintf("%s after %d others", name, between), func(t *testing.T) {
				h := (&pagingHub{}).deliveries(1, "first").receipts(between)
				claims := bad(h)
				h.deliveries(1, "behind it")
				env, path := hookFixture(t, h.serve)
				seedState(t, path, hookState{PollCursor: "e1.0", Shown: []string{}, Claims: claims})
				out, errs := runHook(t, env, "--event", "user-prompt", "--auto-ack")
				left := 2 // the event itself and the one behind it
				if claims != nil {
					left = 1
				}
				// The rest does not arrive with the next turn, and stderr says why.
				footer := fmt.Sprintf("\n(+%d more not shown yet: run vecnet --net p inbox)", left)
				if ctx := contextOf(t, out); strings.Count(ctx, "delivery=dly_") != 1 || !strings.Contains(ctx, "delivery=dly_1 ") || !strings.HasSuffix(ctx, footer) {
					t.Fatalf("context=%q, want %q", ctx, footer)
				}
				paused := "profile p is paused: this version of vecnet cannot read delivery dly_bad;"
				if claims != nil {
					paused = fmt.Sprintf("profile p is paused: delivery %s is still claimed for Codex", claims[0].ID)
				}
				if !strings.Contains(errs, paused) {
					t.Fatalf("stderr=%q, want %q", errs, paused)
				}
				place := fmt.Sprintf("e1.%d", between+1)
				if s := readHookState(t, path); s.PollCursor != place || !slices.Equal(s.Displayed, []string{"dly_1"}) {
					t.Fatalf("state=%+v, want %s", s, place)
				}
				if claims != nil && len(h.acks) != 0 {
					t.Fatalf("acks=%q", h.acks)
				}
				out, errs = runHook(t, env, "--event", "user-prompt")
				if s := readHookState(t, path); out != "" || s.PollCursor != place || !strings.Contains(errs, paused) {
					t.Fatalf("next run: out=%q stderr=%q state=%+v", out, errs, s)
				}
			})
		}
	}
}

// A run that holds messages starts no read that would end after it must save them.
func TestHookSavesInPlaceOfAReadThatWouldNotEnd(t *testing.T) {
	h := (&pagingHub{}).receipts(31).deliveries(1, "text").receipts(40)
	h.answer = func(int, http.ResponseWriter, *http.Request) bool {
		time.Sleep(1200 * time.Millisecond)
		return false
	}
	env, path := hookFixture(t, h.serve)
	seedHook(t, path, "e1.0")
	keepHookSaveShare(t, 0.9) // 2 s of the fixture's 20 s are for reading
	out, _ := runHook(t, env, "--event", "user-prompt")
	if ctx := contextOf(t, out); len(h.asked()) != 1 || !strings.Contains(ctx, "delivery=dly_32 ") || !strings.Contains(ctx, "further messages may wait") {
		t.Fatalf("polls=%q context=%q", h.asked(), ctx)
	}
}

// A page that fails after others were read costs nothing that they held.
func TestHookKeepsItsPlaceWhenALaterPageFails(t *testing.T) {
	h := (&pagingHub{}).receipts(40).deliveries(1, "after the failure")
	h.answer = func(n int, w http.ResponseWriter, _ *http.Request) bool {
		if n == 2 {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}
		return n == 2
	}
	env, path := hookFixture(t, h.serve)
	seedHook(t, path, "e1.0")
	out, _ := runHook(t, env, "--event", "user-prompt")
	if s := readHookState(t, path); out != "" || s.PollCursor != "e1.32" {
		t.Fatalf("out=%q state=%+v, want the place after the first page", out, s)
	}
	out, _ = runHook(t, env, "--event", "user-prompt")
	if !strings.Contains(contextOf(t, out), "after the failure") {
		t.Fatalf("out=%q", out)
	}
}

// A run whose time for reading has passed saves its place and ends.
func TestHookLeavesTimeToSaveItsPlace(t *testing.T) {
	h := (&pagingHub{}).receipts(40).deliveries(1, "next run")
	h.answer = func(n int, _ http.ResponseWriter, _ *http.Request) bool {
		if n == 1 {
			time.Sleep(700 * time.Millisecond)
		}
		return false
	}
	env, path := hookFixture(t, h.serve)
	seedHook(t, path, "e1.0")
	endHookPollsAfter(t, 500*time.Millisecond)
	runHook(t, env, "--event", "user-prompt")
	if got := h.asked(); len(got) != 1 || readHookState(t, path).PollCursor != "e1.32" {
		t.Fatalf("polls=%q state=%+v, want one poll and its place", got, readHookState(t, path))
	}
	out, _ := runHook(t, env, "--event", "user-prompt")
	if !strings.Contains(contextOf(t, out), "next run") {
		t.Fatalf("out=%q", out)
	}
}

// The summary of a first run counts as much as it did before.
func TestHookFirstRunCountsAWholePage(t *testing.T) {
	h := (&pagingHub{}).deliveries(100, "text")
	env, path := hookFixture(t, h.serve)
	out, _ := runHook(t, env, "--event", "user-prompt")
	if ctx := contextOf(t, out); !strings.Contains(ctx, "\n100 unacked deliveries waiting;") {
		t.Fatalf("context=%q", ctx)
	}
	if got := h.asked(); !slices.Equal(got, []string{"head", ""}) || readHookState(t, path).PollCursor != "e1.100" {
		t.Fatalf("polls=%q state=%+v", got, readHookState(t, path))
	}
}

// Messages that wait behind the page say nothing about the ones just shown, so
// they do not hold back the ack for those.
func TestHookAutoAckWithMoreWaitingThanAPage(t *testing.T) {
	h := (&pagingHub{}).deliveries(100, "text")
	env, path := hookFixture(t, h.serve)
	seedHook(t, path, "e1.0")
	runHook(t, env, "--event", "user-prompt", "--auto-ack")
	if s := readHookState(t, path); !slices.Equal(h.acks, []string{"e1.8"}) || !s.BacklogClear {
		t.Fatalf("acks=%q state=%+v, want the eight messages acked", h.acks, s)
	}
	// One that nobody saw, before the place reached, still does.
	h = (&pagingHub{}).deliveries(100, "text")
	env, path = hookFixture(t, h.serve)
	seedHook(t, path, "e1.1")
	runHook(t, env, "--event", "user-prompt", "--auto-ack")
	if s := readHookState(t, path); len(h.acks) != 0 || s.BacklogClear || s.PollCursor != "e1.9" {
		t.Fatalf("acks=%q state=%+v, want no ack past a message nobody saw", h.acks, s)
	}
}

// hookPartOf answers with the first whole events and half of the next, then
// sends nothing more until the client gives up. With whole -1 it sends nothing.
func hookPartOf(w http.ResponseWriter, r *http.Request, evs []envelope.Event, whole int) {
	if whole < 0 {
		<-r.Context().Done()
		return
	}
	raw, _ := json.Marshal(pollBody{Events: evs[:whole+1], NextCursor: evs[whole].Cursor})
	last, _ := json.Marshal(evs[whole])
	end := strings.LastIndex(string(raw), string(last)) + len(last)/2
	_, _ = w.Write(raw[:end])
	w.(http.Flusher).Flush()
	<-r.Context().Done()
}

func TestHookFirstRunKeepsAPartialCount(t *testing.T) {
	for _, tc := range []struct {
		name  string
		hub   *pagingHub
		whole int
		want  string
	}{
		{"deliveries", (&pagingHub{}).deliveries(20, "text"), 5, "\nat least 5 unacked deliveries waiting; run"},
		{"receipts only", (&pagingHub{}).receipts(10).deliveries(10, "text"), 5, "\nunacked deliveries may be waiting; to check, run"},
		{"nothing", (&pagingHub{}).deliveries(20, "text"), 0, "\nunacked deliveries may be waiting; to check, run"},
		{"no answer", (&pagingHub{}).deliveries(20, "text"), -1, "\nunacked deliveries may be waiting; to check, run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.hub.answer = func(n int, w http.ResponseWriter, r *http.Request) bool {
				if n == 2 {
					hookPartOf(w, r, tc.hub.events, tc.whole)
				}
				return n == 2
			}
			env, path := hookFixture(t, tc.hub.serve)
			wait := 500 * time.Millisecond
			if tc.name == "deliveries" {
				wait = 2 * time.Second // what is counted must arrive before it
			}
			endHookPollsAfter(t, wait)
			out, _ := runHook(t, env, "--event", "user-prompt", "--auto-ack")
			ctx := contextOf(t, out)
			if !strings.Contains(ctx, tc.want) {
				t.Fatalf("context=%q, want %q", ctx, tc.want)
			}
			if claims := strings.Contains(ctx, "are waiting"); claims != (tc.name == "deliveries") {
				t.Fatalf("context=%q says that messages wait: %t", ctx, claims)
			}
			if s := readHookState(t, path); s.PollCursor != "e1.20" || s.BacklogClear || len(s.Shown) != 0 || len(tc.hub.acks) != 0 {
				t.Fatalf("state=%+v acks=%q", s, tc.hub.acks)
			}
		})
	}
}

// Messages can wait behind a whole page of receipts, which the first run does not
// read past.
func TestHookFirstRunFullPageWithoutADelivery(t *testing.T) {
	h := (&pagingHub{}).receipts(hookPageLimit).deliveries(1, "text")
	env, path := hookFixture(t, h.serve)
	out, _ := runHook(t, env, "--event", "user-prompt")
	if ctx := contextOf(t, out); !strings.Contains(ctx, "did not finish") || strings.Contains(ctx, "are waiting") {
		t.Fatalf("context=%q", ctx)
	}
	if s := readHookState(t, path); s.PollCursor != "e1.501" || s.BacklogClear {
		t.Fatalf("state=%+v", s)
	}
}

// When the hub purged the peer's last acked cursor, the first run retries once
// from details.oldest_cursor if time allows, and falls back to the unfinished
// summary if it cannot finish the count.
func TestHookFirstRunPurgedCursor(t *testing.T) {
	purge := func(w http.ResponseWriter, oldest string) {
		w.WriteHeader(http.StatusConflict)
		if oldest == "" {
			fmt.Fprint(w, `{"error":{"code":"cursor_purged","details":{}}}`)
			return
		}
		fmt.Fprintf(w, `{"error":{"code":"cursor_purged","details":{"oldest_cursor":%q}}}`, oldest)
	}
	t.Run("recounts from oldest_cursor", func(t *testing.T) {
		h := (&pagingHub{}).deliveries(5, "waiting")
		h.answer = func(n int, w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Query().Get("after") == "" {
				purge(w, "e1.2")
				return true
			}
			return false
		}
		env, path := hookFixture(t, h.serve)
		out, _ := runHook(t, env, "--event", "user-prompt", "--auto-ack")
		if ctx := contextOf(t, out); !strings.Contains(ctx, "\n3 unacked deliveries waiting; run") {
			t.Fatalf("context=%q", ctx)
		}
		if got := h.asked(); !slices.Equal(got, []string{"head", "", "e1.2"}) {
			t.Fatalf("polls=%q", got)
		}
		if s := readHookState(t, path); s.PollCursor != "e1.5" || s.BacklogClear || len(h.acks) != 0 {
			t.Fatalf("state=%+v acks=%q", s, h.acks)
		}
		// A later --auto-ack run must still not ack the unseen deliveries.
		h.mu.Lock()
		h.deliveries(1, "new")
		h.mu.Unlock()
		out, _ = runHook(t, env, "--event", "user-prompt", "--auto-ack")
		if !strings.Contains(contextOf(t, out), "delivery=dly_6 ") || len(h.acks) != 0 {
			t.Fatalf("later run acked unseen backlog: out=%q acks=%q", out, h.acks)
		}
	})
	t.Run("recount finds none waiting", func(t *testing.T) {
		h := (&pagingHub{}).deliveries(2, "old").receipts(3)
		h.answer = func(_ int, w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Query().Get("after") == "" {
				purge(w, "e1.2")
				return true
			}
			return false
		}
		env, path := hookFixture(t, h.serve)
		if out, _ := runHook(t, env, "--event", "user-prompt"); out != "" {
			t.Fatalf("out=%q, want silence when nothing waits after oldest_cursor", out)
		}
		if got := h.asked(); !slices.Equal(got, []string{"head", "", "e1.2"}) {
			t.Fatalf("polls=%q", got)
		}
		if s := readHookState(t, path); s.PollCursor != "e1.5" || s.BacklogClear {
			t.Fatalf("state=%+v, want BacklogClear false after purge", s)
		}
	})
	t.Run("recount full page is a lower bound", func(t *testing.T) {
		h := (&pagingHub{}).deliveries(hookPageLimit+5, "waiting")
		h.answer = func(_ int, w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Query().Get("after") == "" {
				purge(w, "e1.2")
				return true
			}
			return false
		}
		env, path := hookFixture(t, h.serve)
		out, _ := runHook(t, env, "--event", "user-prompt")
		if ctx := contextOf(t, out); !strings.Contains(ctx, fmt.Sprintf("\nat least %d unacked deliveries waiting; run", hookPageLimit)) {
			t.Fatalf("context=%q", ctx)
		}
		if s := readHookState(t, path); s.PollCursor != fmt.Sprintf("e1.%d", hookPageLimit+5) || s.BacklogClear {
			t.Fatalf("state=%+v", s)
		}
	})
	t.Run("no oldest_cursor", func(t *testing.T) {
		h := (&pagingHub{}).deliveries(3, "waiting")
		h.answer = func(n int, w http.ResponseWriter, _ *http.Request) bool {
			if n == 2 {
				purge(w, "")
			}
			return n == 2
		}
		env, path := hookFixture(t, h.serve)
		out, _ := runHook(t, env, "--event", "user-prompt", "--auto-ack")
		if ctx := contextOf(t, out); !strings.Contains(ctx, "did not finish") || !strings.Contains(ctx, "unacked deliveries may be waiting") {
			t.Fatalf("context=%q", ctx)
		}
		if got := h.asked(); !slices.Equal(got, []string{"head", ""}) {
			t.Fatalf("polls=%q", got)
		}
		if s := readHookState(t, path); s.PollCursor != "e1.3" || s.BacklogClear || len(h.acks) != 0 {
			t.Fatalf("state=%+v acks=%q", s, h.acks)
		}
	})
	t.Run("second read purged again", func(t *testing.T) {
		h := (&pagingHub{}).deliveries(3, "waiting")
		h.answer = func(n int, w http.ResponseWriter, _ *http.Request) bool {
			if n == 2 {
				purge(w, "e1.1")
				return true
			}
			if n == 3 {
				purge(w, "e1.2")
				return true
			}
			return false
		}
		env, path := hookFixture(t, h.serve)
		out, _ := runHook(t, env, "--event", "user-prompt")
		if ctx := contextOf(t, out); !strings.Contains(ctx, "did not finish") || !strings.Contains(ctx, "unacked deliveries may be waiting") {
			t.Fatalf("context=%q", ctx)
		}
		if got := h.asked(); !slices.Equal(got, []string{"head", "", "e1.1"}) {
			t.Fatalf("polls=%q", got)
		}
		if s := readHookState(t, path); s.PollCursor != "e1.3" || s.BacklogClear {
			t.Fatalf("state=%+v", s)
		}
	})
	t.Run("time up after purge", func(t *testing.T) {
		h := (&pagingHub{}).deliveries(3, "waiting")
		h.answer = func(n int, w http.ResponseWriter, _ *http.Request) bool {
			if n == 1 {
				time.Sleep(700 * time.Millisecond)
				return false
			}
			if n == 2 {
				purge(w, "e1.1")
				return true
			}
			return false
		}
		env, path := hookFixture(t, h.serve)
		endHookPollsAfter(t, 500*time.Millisecond)
		out, _ := runHook(t, env, "--event", "user-prompt")
		if ctx := contextOf(t, out); !strings.Contains(ctx, "did not finish") || !strings.Contains(ctx, "unacked deliveries may be waiting") {
			t.Fatalf("context=%q", ctx)
		}
		if got := h.asked(); !slices.Equal(got, []string{"head", ""}) {
			t.Fatalf("polls=%q, want no second read after read time expired", got)
		}
		if s := readHookState(t, path); s.PollCursor != "e1.3" || s.BacklogClear {
			t.Fatalf("state=%+v", s)
		}
	})
	t.Run("second read fails with 503", func(t *testing.T) {
		h := (&pagingHub{}).deliveries(3, "waiting")
		h.answer = func(n int, w http.ResponseWriter, _ *http.Request) bool {
			switch n {
			case 2:
				purge(w, "e1.1")
				return true
			case 3:
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return true
			}
			return false
		}
		env, path := hookFixture(t, h.serve)
		if out, _ := runHook(t, env, "--event", "user-prompt"); out != "" {
			t.Fatalf("out=%q, want none on 503", out)
		}
		if s := readHookState(t, path); s.PollCursor != "" {
			t.Fatalf("state=%+v, want cursor unsaved on 503", s)
		}
	})
	serveIdentity := func(h *pagingHub, me func(w http.ResponseWriter)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/peers/me" {
				me(w)
				return
			}
			h.serve(w, r)
		}
	}
	t.Run("principal stream with none above oldest_cursor", func(t *testing.T) {
		h := (&pagingHub{}).deliveries(2, "old").receipts(3)
		h.answer = func(_ int, w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Query().Get("after") == "" {
				purge(w, "e1.2")
				return true
			}
			return false
		}
		env, path := hookFixtureRaw(t, serveIdentity(h, func(w http.ResponseWriter) {
			fmt.Fprint(w, `{"kind":"principal","principal_id":"prn_test"}`)
		}))
		out, _ := runHook(t, env, "--event", "user-prompt")
		if ctx := contextOf(t, out); !strings.Contains(ctx, "did not finish") || !strings.Contains(ctx, "unacked deliveries may be waiting") {
			t.Fatalf("context=%q, want unfinished summary when principal stream cannot know below merged floor", ctx)
		}
		if s := readHookState(t, path); s.PollCursor != "e1.5" || s.BacklogClear {
			t.Fatalf("state=%+v", s)
		}
	})
	t.Run("principal stream with deliveries above oldest_cursor", func(t *testing.T) {
		h := (&pagingHub{}).deliveries(5, "waiting")
		h.answer = func(_ int, w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Query().Get("after") == "" {
				purge(w, "e1.2")
				return true
			}
			return false
		}
		env, path := hookFixtureRaw(t, serveIdentity(h, func(w http.ResponseWriter) {
			fmt.Fprint(w, `{"kind":"principal","principal_id":"prn_test"}`)
		}))
		out, _ := runHook(t, env, "--event", "user-prompt")
		if ctx := contextOf(t, out); !strings.Contains(ctx, "\nat least 3 unacked deliveries waiting; run") {
			t.Fatalf("context=%q, want lower-bound count on principal stream", ctx)
		}
		if s := readHookState(t, path); s.PollCursor != "e1.5" || s.BacklogClear {
			t.Fatalf("state=%+v", s)
		}
	})
	t.Run("principal narrowed with --as stays exact", func(t *testing.T) {
		h := (&pagingHub{}).deliveries(2, "old").receipts(3)
		h.answer = func(_ int, w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Query().Get("after") == "" {
				purge(w, "e1.2")
				return true
			}
			return false
		}
		env, _ := hookFixtureRaw(t, serveIdentity(h, func(w http.ResponseWriter) {
			fmt.Fprint(w, `{"kind":"principal","principal_id":"prn_test"}`)
		}))
		if out, _ := runHookFormatting(t, env, "--as", "peer_b", "hook", "--event", "user-prompt"); out != "" {
			t.Fatalf("out=%q, want silence on narrowed single-peer stream when nothing waits", out)
		}
	})
	t.Run("unverified caller without --as is a lower bound", func(t *testing.T) {
		h := (&pagingHub{}).deliveries(2, "old").receipts(3)
		h.answer = func(_ int, w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Query().Get("after") == "" {
				purge(w, "e1.2")
				return true
			}
			return false
		}
		env, path := hookFixtureRaw(t, serveIdentity(h, func(w http.ResponseWriter) {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}))
		out, _ := runHook(t, env, "--event", "user-prompt")
		if ctx := contextOf(t, out); !strings.Contains(ctx, "did not finish") || !strings.Contains(ctx, "unacked deliveries may be waiting") {
			t.Fatalf("context=%q, want unfinished summary when caller identity could not be verified", ctx)
		}
		if s := readHookState(t, path); s.PollCursor != "e1.5" || s.BacklogClear {
			t.Fatalf("state=%+v", s)
		}
	})
}

// Only a count that ran out of time may be given up. After any other failure
// the next run counts again.
func TestHookFirstRunFailureKeepsNoCursor(t *testing.T) {
	evs := (&pagingHub{}).deliveries(5, "text").events
	whole, _ := json.Marshal(pollBody{Events: evs, NextCursor: "e1.5"})
	for name, answer := range map[string]func(w http.ResponseWriter){
		"401":     func(w http.ResponseWriter) { http.Error(w, "unauthorized", http.StatusUnauthorized) },
		"503":     func(w http.ResponseWriter) { http.Error(w, "unavailable", http.StatusServiceUnavailable) },
		"garbage": func(w http.ResponseWriter) { fmt.Fprint(w, "garbage") },
		"broken off": func(w http.ResponseWriter) {
			_, _ = w.Write(whole[:len(whole)*3/4])
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		},
		"ends early":    func(w http.ResponseWriter) { _, _ = w.Write(whole[:len(whole)*3/4]) },
		"trailing text": func(w http.ResponseWriter) { _, _ = w.Write(append(slices.Clone(whole), "more"...)) },
		"bad event":     func(w http.ResponseWriter) { fmt.Fprint(w, `{"events":[{"cursor":7}],"next_cursor":"e1.5"}`) },
	} {
		t.Run(name, func(t *testing.T) {
			h := &pagingHub{events: evs}
			h.answer = func(n int, w http.ResponseWriter, _ *http.Request) bool {
				if n == 2 {
					answer(w)
				}
				return n == 2
			}
			env, path := hookFixture(t, h.serve)
			if out, _ := runHook(t, env, "--event", "user-prompt"); out != "" {
				t.Fatalf("out=%q", out)
			}
			if s := readHookState(t, path); s.PollCursor != "" {
				t.Fatalf("state=%+v, want no cursor", s)
			}
			out, _ := runHook(t, env, "--event", "user-prompt")
			if !strings.Contains(contextOf(t, out), "\n5 unacked deliveries waiting") {
				t.Fatalf("out=%q", out)
			}
		})
	}
}

func TestHookShowsWhatArrived(t *testing.T) {
	stall := func(h *pagingHub, whole int) {
		h.answer = func(n int, w http.ResponseWriter, r *http.Request) bool {
			if n == 1 {
				hookPartOf(w, r, h.events, whole)
			}
			return n == 1
		}
	}
	t.Run("messages", func(t *testing.T) {
		h := (&pagingHub{}).deliveries(20, "text")
		stall(h, 3)
		env, path := hookFixture(t, h.serve)
		seedHook(t, path, "e1.0")
		endHookPollsAfter(t, 500*time.Millisecond)
		out, _ := runHook(t, env, "--event", "user-prompt")
		if ctx := contextOf(t, out); strings.Count(ctx, "delivery=dly_") != 3 {
			t.Fatalf("context=%q, want the three whole messages", ctx)
		}
		if s := readHookState(t, path); s.PollCursor != "e1.3" || !slices.Equal(s.Shown, []string{"dly_1", "dly_2", "dly_3"}) {
			t.Fatalf("state=%+v", s)
		}
		out, _ = runHook(t, env, "--event", "user-prompt")
		if ctx := contextOf(t, out); strings.Contains(ctx, "delivery=dly_3 ") || !strings.Contains(ctx, "delivery=dly_4 ") {
			t.Fatalf("next run: %q", ctx)
		}
	})
	t.Run("receipts", func(t *testing.T) {
		h := (&pagingHub{}).receipts(20)
		stall(h, 3)
		env, path := hookFixture(t, h.serve)
		seedHook(t, path, "e1.0")
		endHookPollsAfter(t, 500*time.Millisecond)
		if out, _ := runHook(t, env, "--event", "user-prompt"); out != "" || readHookState(t, path).PollCursor != "e1.3" {
			t.Fatalf("out=%q state=%+v", out, readHookState(t, path))
		}
	})
	t.Run("nothing", func(t *testing.T) {
		h := (&pagingHub{}).deliveries(20, "text")
		stall(h, 0)
		env, path := hookFixture(t, h.serve)
		seedHook(t, path, "e1.0")
		setHookBudget(t, time.Second)
		if out, _ := runHook(t, env, "--event", "user-prompt"); out != "" || readHookState(t, path).PollCursor != "e1.0" {
			t.Fatalf("out=%q state=%+v", out, readHookState(t, path))
		}
	})
	// A slow hub that answers within the limit was heard before, and still is.
	t.Run("late first message", func(t *testing.T) {
		h := (&pagingHub{}).deliveries(20, "text")
		h.answer = func(int, http.ResponseWriter, *http.Request) bool {
			time.Sleep(700 * time.Millisecond)
			return false
		}
		env, path := hookFixture(t, h.serve)
		seedHook(t, path, "e1.0")
		endHookPollsAfter(t, 500*time.Millisecond)
		out, _ := runHook(t, env, "--event", "user-prompt")
		if !strings.Contains(contextOf(t, out), "delivery=dly_1 ") {
			t.Fatalf("out=%q", out)
		}
	})
}

// hookHubAt moves profile p of a fixture to another address.
func hookHubAt(t *testing.T, env map[string]string, url string) {
	t.Helper()
	raw, err := os.ReadFile(env["VECNET_CONFIG"])
	if err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureWriteFile(env["VECNET_CONFIG"], []byte(strings.ReplaceAll(string(raw), hookFixtureHub(t, env), url)), 0600); err != nil {
		t.Fatal(err)
	}
}

// hookOverTLS puts the fixture's hub behind HTTPS with HTTP/1.1.
func hookOverTLS(t *testing.T, env map[string]string, h http.HandlerFunc) (url string) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 1 {
			t.Errorf("the request came over %s, want HTTP/1.1", r.Proto)
		}
		if r.URL.Path == "/v1/peers/me" {
			fmt.Fprint(w, `{"kind":"peer","peer_id":"peer_test"}`)
			return
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	previous := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = previous })
	hookHubAt(t, env, srv.URL)
	return srv.URL
}

// The hub sends a page as one HTTP chunk. A read that stops inside it gets the
// last bytes together with the error, and the next one an error of the closed
// connection. Neither is a failure of the hub.
func TestHookKeepsWhatArrivedOfOneChunk(t *testing.T)        { testHookOneChunk(t, false) }
func TestHookKeepsWhatArrivedOfOneChunkOverTLS(t *testing.T) { testHookOneChunk(t, true) }

func testHookOneChunk(t *testing.T, tls bool) {
	for _, first := range []bool{true, false} {
		for _, whole := range []int{3, 20} {
			t.Run(fmt.Sprintf("first=%t whole=%d", first, whole), func(t *testing.T) {
				h := (&pagingHub{}).deliveries(30, "text")
				h.answer = func(n int, w http.ResponseWriter, r *http.Request) bool {
					if first && n == 1 {
						return false
					}
					raw, _ := json.Marshal(pollBody{Events: h.events, NextCursor: "e1.30"})
					part, _ := json.Marshal(pollBody{Events: h.events[:whole]})
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return true
					}
					defer conn.Close()
					fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s", len(raw), raw[:len(part)+20])
					_, _ = conn.Read(make([]byte, 1)) // until the client gives up
					return true
				}
				env, path := hookFixture(t, h.serve)
				if tls {
					hookOverTLS(t, env, h.serve)
				}
				if !first {
					seedHook(t, path, "e1.0")
				}
				wait := 500 * time.Millisecond
				if first {
					wait = 2 * time.Second // what is counted must arrive before it
				}
				endHookPollsAfter(t, wait)
				out, _ := runHook(t, env, "--event", "user-prompt")
				want, cursor := fmt.Sprintf("at least %d unacked", whole), "e1.30"
				if !first {
					shown := min(whole, hookMaxItems)
					want, cursor = fmt.Sprintf("vecnet: %d new message(s)", shown), fmt.Sprintf("e1.%d", shown)
				}
				if s := readHookState(t, path); !strings.Contains(out, want) || s.PollCursor != cursor {
					t.Fatalf("out=%q cursor=%q, want %q and %s", out, s.PollCursor, want, cursor)
				}
			})
		}
	}
}

// The hub fails first and the time ends only then. That is a failure, also for a
// decoder that dropped the first error and reads again.
func TestHookBodyKeepsItsFirstError(t *testing.T) {
	broken := errors.New("connection reset")
	ctx, stop := context.WithCancelCause(t.Context())
	defer stop(nil)
	body := &hookBody{ctx: ctx, Reader: io.MultiReader(strings.NewReader("part"), iotest.ErrReader(broken))}
	if raw, err := io.ReadAll(body); string(raw) != "part" || err != broken {
		t.Fatalf("read %q, %v", raw, err)
	}
	stop(errHookPollCut)
	if _, err := body.Read(make([]byte, 1)); err != broken {
		t.Fatalf("second read: %v, want the first error", err)
	}
	// After the stop any end is the stop, also a clean one.
	for _, end := range []error{broken, io.EOF, io.ErrUnexpectedEOF} {
		if _, err := (&hookBody{ctx: ctx, Reader: iotest.ErrReader(end)}).Read(make([]byte, 1)); err != errHookPollCut {
			t.Fatalf("%v after the stop: %v", end, err)
		}
	}
}

// slowLink forwards to a server and lets the answers through at a rate that a
// large page does not fit in.
func slowLink(t *testing.T, to string, bytesPerSecond int) (addr string) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", to)
			if err != nil {
				in.Close()
				continue
			}
			go func() { _, _ = io.Copy(out, in); out.Close() }()
			go func() {
				defer in.Close()
				buf := make([]byte, max(bytesPerSecond/50, 1))
				for {
					n, err := out.Read(buf)
					if _, werr := in.Write(buf[:n]); err != nil || werr != nil {
						return
					}
					time.Sleep(20 * time.Millisecond)
				}
			}()
		}
	}()
	return l.Addr().String()
}

func TestHookProgressOverASlowLink(t *testing.T) {
	for _, tls := range []bool{false, true} {
		for _, first := range []bool{true, false} {
			t.Run(fmt.Sprintf("tls=%t first=%t", tls, first), func(t *testing.T) {
				h := (&pagingHub{old: true}).deliveries(400, strings.Repeat("x", 4000))
				h.answer = func(_ int, w http.ResponseWriter, r *http.Request) bool {
					after, limit := r.URL.Query().Get("after"), r.URL.Query().Get("limit")
					raw, _ := json.Marshal(pollBody{Events: h.page(after, limit), NextCursor: h.next(after, limit)})
					_, _ = w.Write(raw) // in one write, as the hub does
					return true
				}
				env, path := hookFixture(t, h.serve)
				url, scheme := hookFixtureHub(t, env), "http://"
				if tls {
					url, scheme = hookOverTLS(t, env, h.serve), "https://"
				}
				hookHubAt(t, env, scheme+slowLink(t, strings.TrimPrefix(url, scheme), 200_000))
				if !first {
					seedHook(t, path, "e1.0")
				}
				endHookPollsAfter(t, 500*time.Millisecond)
				out, _ := runHook(t, env, "--event", "user-prompt")
				if s := readHookState(t, path); out == "" || s.PollCursor == "" || s.PollCursor == "e1.0" {
					t.Fatalf("out=%q cursor=%q, want what arrived", out, s.PollCursor)
				}
			})
		}
	}
}

// Receipts between the messages do not spread them over several prompts.
func TestHookGathersMessagesFromSeveralPages(t *testing.T) {
	for _, receipts := range []int{7, 12, 31} {
		t.Run(fmt.Sprint(receipts), func(t *testing.T) {
			h := &pagingHub{}
			for range hookMaxItems {
				h.receipts(receipts).deliveries(1, "text")
			}
			env, path := hookFixture(t, h.serve)
			seedHook(t, path, "e1.0")
			out, _ := runHook(t, env, "--event", "user-prompt")
			ctx := contextOf(t, out)
			if strings.Count(ctx, "delivery=dly_") != hookMaxItems {
				t.Fatalf("context=%q polls=%q", ctx, h.asked())
			}
			if s := readHookState(t, path); s.PollCursor != fmt.Sprintf("e1.%d", len(h.events)) || len(s.Displayed) != hookMaxItems {
				t.Fatalf("state=%+v", s)
			}
		})
	}
}

// A run that ends before the log does says so, also when it has no number.
func TestHookSaysThatMoreMayWait(t *testing.T) {
	const footer = "\n(further messages may wait: they arrive with your next turn, or run vecnet --net p inbox)"
	run := func(t *testing.T, h *pagingHub) string {
		env, path := hookFixture(t, h.serve)
		seedHook(t, path, "e1.0")
		out, _ := runHook(t, env, "--event", "user-prompt")
		return contextOf(t, out)
	}
	t.Run("eight shown at the end of a page", func(t *testing.T) {
		ctx := run(t, (&pagingHub{}).receipts(24).deliveries(8, "text").receipts(1))
		if strings.Count(ctx, "delivery=dly_") != 8 || !strings.HasSuffix(ctx, footer) {
			t.Fatalf("context=%q", ctx)
		}
	})
	t.Run("the next page fails", func(t *testing.T) {
		h := (&pagingHub{}).receipts(31).deliveries(5, "text")
		h.answer = func(n int, w http.ResponseWriter, _ *http.Request) bool {
			if n == 2 {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
			}
			return n == 2
		}
		if ctx := run(t, h); strings.Count(ctx, "delivery=dly_") != 1 || !strings.HasSuffix(ctx, footer) {
			t.Fatalf("context=%q", ctx)
		}
	})
	t.Run("the end of the log", func(t *testing.T) {
		if ctx := run(t, (&pagingHub{}).receipts(24).deliveries(7, "text")); !strings.HasSuffix(ctx, "</vecnet-inbox>") {
			t.Fatalf("context=%q", ctx)
		}
	})
	t.Run("the tool is named too", func(t *testing.T) {
		h := newHookHintMCP("p", "", "", "vecnet-p")
		if ctx := hookContext(h, []hookItem{{}}, 0, true); !strings.HasSuffix(ctx, "or run vecnet --net p inbox, or the vecnet_inbox tool (MCP server vecnet-p))") {
			t.Fatalf("context=%q", ctx)
		}
	})
}

// The line under the messages can grow with a later page. What is written still
// fits in one atomic write.
func TestHookOutputFitsWhateverALaterPageAdds(t *testing.T) {
	var h *pagingHub
	env, path := hookFixture(t, func(w http.ResponseWriter, r *http.Request) { h.serve(w, r) })
	run := func(n int) (size, shown int) {
		// Three messages of a fixed size and one of n characters end the first page.
		h = (&pagingHub{}).receipts(28).deliveries(3, strings.Repeat(`"`, 180)).deliveries(1, strings.Repeat("x", n)).deliveries(200, strings.Repeat(`"`, 300))
		seedState(t, path, hookState{PollCursor: "e1.0"})
		a := &app{ctx: t.Context(), stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard, getenv: func(k string) string { return env[k] }, inHook: true}
		a.hookRun([]string{"--event", "user-prompt"}, hookNow, hookAfterPoll, func(data []byte) error {
			size, shown = len(data), strings.Count(string(data), "delivery=dly_")
			return nil
		}, hookPipeAtomicBytes)
		return size, shown
	}
	// The longest fourth message that is shown.
	low, high := 0, hookTextRunes
	if _, shown := run(low); shown != 4 {
		t.Fatalf("%d messages shown, want the fixture to hold four", shown)
	}
	if _, shown := run(high); shown != 3 {
		t.Fatalf("%d messages shown, want the fixture to reach the limit", shown)
	}
	for low+1 < high {
		if mid := (low + high) / 2; func() bool { _, shown := run(mid); return shown == 4 }() {
			low = mid
		} else {
			high = mid
		}
	}
	for n := low - 10; n <= low; n++ {
		if size, shown := run(n); size > hookPipeAtomicBytes || shown != 4 {
			t.Errorf("%d characters: %d messages in %d bytes, want 4 within %d", n, shown, size, hookPipeAtomicBytes)
		}
	}
}

// pipeListener hands the server's ends of the connections that dial makes to an
// http.Server.
type pipeListener struct{ conns chan net.Conn }

func (l pipeListener) Accept() (net.Conn, error) {
	c, ok := <-l.conns
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}
func (l pipeListener) Close() error { close(l.conns); return nil }
func (pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

// hookFarHub serves h to profile p from a distance: each request takes one round trip,
// and a new connection takes one more, or two over TLS. Everything is in memory, so in
// a synctest bubble the clock counts these times and nothing else. next ends a run's
// connections: each hook is a process of its own.
func hookFarHub(t *testing.T, roundTrip time.Duration, tls bool, h *pagingHub) (env map[string]string, path string, next func()) {
	t.Helper()
	env = hookTestEnv(t)
	setHookBudget(t, hookBudgetProduct)
	l := pipeListener{make(chan net.Conn)}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(roundTrip)
		h.serve(w, r)
	})}
	go srv.Serve(l)
	dial := func(trips int) func(context.Context, string, string) (net.Conn, error) {
		return func(ctx context.Context, _, _ string) (net.Conn, error) {
			if !sleepCtx(ctx, time.Duration(trips)*roundTrip) {
				return nil, ctx.Err()
			}
			client, server := net.Pipe()
			l.conns <- server
			return client, nil
		}
	}
	transport := &http.Transport{DialContext: dial(1), DialTLSContext: dial(2)}
	previous := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() {
		transport.CloseIdleConnections()
		http.DefaultTransport = previous
		srv.Close()
	})
	url := map[bool]string{false: "http://127.0.0.1:1", true: "https://127.0.0.1:1"}[tls]
	if err := cliFixtureMkdirAll(filepath.Dir(env["VECNET_CONFIG"]), 0700); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureWriteFile(env["VECNET_CONFIG"], fmt.Appendf(nil, "default = \"p\"\n[profiles.p]\nhub = %q\nsecret = \"vn_peer_test\"\n", url), 0600); err != nil {
		t.Fatal(err)
	}
	path, err := statePath(func(k string) string { return env[k] }, "p", "")
	if err != nil {
		t.Fatal(err)
	}
	// An earlier run has asked the hub who the caller is.
	seedState(t, path, hookState{Hub: normalizeHub(url), Caller: "peer_test", Cred: hookCredential("vn_peer_test"), PollCursor: "e1.0", Shown: []string{}})
	return env, path, transport.CloseIdleConnections
}

// A distant hub leaves time for one or two reads in a run. Messages with other events
// between them come in one prompt while two reads fit, and else in two.
func TestHookOverADistance(t *testing.T) {
	hookCatchSIGPIPE() // its goroutine must not belong to a bubble
	logs := map[string]*pagingHub{}
	for _, others := range []int{12, 31} {
		h := &pagingHub{}
		for range hookMaxItems {
			h.receipts(others).deliveries(1, "text")
		}
		logs[fmt.Sprintf("%d messages, %d other events before each", hookMaxItems, others)] = h
	}
	for _, others := range []int{40, 150, 400} {
		logs[fmt.Sprintf("a message behind %d other events", others)] = (&pagingHub{}).receipts(others).deliveries(1, "text")
	}
	for name, log := range logs {
		var want []string
		for _, ev := range log.events {
			if ev.Type == "delivery" {
				want = append(want, "delivery=dly_"+strings.TrimPrefix(ev.Cursor, "e1.")+" ")
			}
		}
		for _, tls := range []bool{false, true} {
			for _, roundTrip := range []time.Duration{200, 300, 400} {
				t.Run(fmt.Sprintf("%s/tls=%t/%d ms", name, tls, roundTrip), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						h := &pagingHub{events: log.events}
						env, path, next := hookFarHub(t, roundTrip*time.Millisecond, tls, h)
						prompts := 1
						if tls && roundTrip == 400 {
							prompts = 2 // the first page has taken 1.2 s of the 1.5
						}
						var got []string
						for n := 1; n <= prompts; n++ {
							start := time.Now()
							out, errs := runHook(t, env, "--event", "user-prompt")
							if took := time.Since(start); took >= hookBudget {
								t.Fatalf("prompt %d took %s", n, took)
							}
							got = append(got, hookDeliveries.FindAllString(out, -1)...)
							if s := readHookState(t, path); s.PollShort != (n < prompts) || errs != "" {
								t.Fatalf("after prompt %d of %d: state=%+v stderr=%q", n, prompts, s, errs)
							}
							next()
						}
						if !slices.Equal(got, want) {
							t.Fatalf("%d prompts showed %q, want %q; polls=%q", prompts, got, want, h.asked())
						}
					})
				})
			}
		}
	}
}

var hookDeliveries = regexp.MustCompile(`delivery=\S+ `)
