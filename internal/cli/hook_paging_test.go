package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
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

func TestHookPollTime(t *testing.T) {
	if got := hookPollTime(1500 * time.Millisecond); got != time.Second {
		t.Fatalf("a read may take %s of 1.5 s, want 1 s", got)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()
	if !hookHasTime(ctx)() || !hookHasTime(t.Context())() {
		t.Fatal("no time at the start of a run")
	}
	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Hour))
	defer cancel()
	if hookHasTime(expired)() {
		t.Fatal("time left in an expired run")
	}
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
		if got := h.asked(); !slices.Equal(got, []string{"e1.0 32", "e1.32 32", "e1.64 32"}) || readHookState(t, path).PollCursor != "e1.71" {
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
		if got := h.asked(); !slices.Equal(got, []string{"e1.0 32", "e1.32 32", ""}) || !slices.Equal(h.acks, []string{"e1.41"}) {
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
		h := (&pagingHub{}).receipts(64)
		env, path := hookFixture(t, h.serve)
		seedHook(t, path, "e1.0")
		out, _ := runHook(t, env, "--event", "user-prompt")
		if s := readHookState(t, path); out != "" || s.PollCursor != "e1.64" || len(h.asked()) != 3 {
			t.Fatalf("out=%q state=%+v polls=%q", out, s, h.asked())
		}
	})
	t.Run("a hub that repeats itself", func(t *testing.T) {
		h := (&pagingHub{}).receipts(32)
		h.answer = func(_ int, w http.ResponseWriter, _ *http.Request) bool {
			hookPage(w, h.events, "e1.32")
			return true
		}
		env, path := hookFixture(t, h.serve)
		seedHook(t, path, "e1.0")
		runHook(t, env, "--event", "user-prompt")
		if got := h.asked(); len(got) != 2 {
			t.Fatalf("%d polls, want the second to end it", len(got))
		}
	})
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
