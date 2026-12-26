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
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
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

// keepHookSaveShare keeps another share of the runs for the save.
func keepHookSaveShare(t *testing.T, share float64) {
	t.Helper()
	previous := hookSaveShare
	hookSaveShare = share
	t.Cleanup(func() { hookSaveShare = previous })
	awaitHookWorkers(t) // one left behind still reads the share
}

func TestHookPollTime(t *testing.T) {
	if got := hookPollTime(1500 * time.Millisecond); got != time.Second {
		t.Fatalf("a read may take %s of 1.5 s, want 1 s", got)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()
	run := newHookReadTime(ctx)
	if !run.more(true, 0) || !newHookReadTime(t.Context()).more(true, time.Hour) {
		t.Fatal("no time at the start of a run")
	}
	if run.more(true, 50*time.Minute) || !run.more(false, 50*time.Minute) {
		t.Fatal("only a run that holds messages gives up a read that would end too late")
	}
	end, _ := ctx.Deadline()
	if last, save := end.Sub(run.last).Round(time.Minute), end.Sub(run.save).Round(time.Minute); last != 20*time.Minute || save != 12*time.Minute {
		t.Fatalf("the last read of an hour starts %s and ends %s before the end, want 20 and 12 minutes", last, save)
	}
	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Hour))
	defer cancel()
	if newHookReadTime(expired).more(false, 0) {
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
		if got := h.asked(); !slices.Equal(got, []string{"e1.0 32", "e1.32 128"}) || readHookState(t, path).PollCursor != "e1.71" {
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
		if got := h.asked(); !slices.Equal(got, []string{"e1.0 32", "e1.32 128", ""}) || !slices.Equal(h.acks, []string{"e1.41"}) {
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
		if s := readHookState(t, path); out != "" || s.PollCursor != "e1.160" || len(h.asked()) != 3 {
			t.Fatalf("out=%q state=%+v polls=%q", out, s, h.asked())
		}
	})
	t.Run("larger pages until there is news", func(t *testing.T) {
		h := (&pagingHub{}).receipts(700).deliveries(1, "one").receipts(40).deliveries(1, "two")
		env, path := hookFixture(t, h.serve)
		seedHook(t, path, "e1.0")
		out, _ := runHook(t, env, "--event", "user-prompt")
		if ctx := contextOf(t, out); strings.Count(ctx, "delivery=dly_") != 2 {
			t.Fatalf("context=%q", ctx)
		}
		if got := h.asked(); !slices.Equal(got, []string{"e1.0 32", "e1.32 128", "e1.160 500", "e1.660 500"}) {
			t.Fatalf("polls=%q", got)
		}
		h = (&pagingHub{}).receipts(100).deliveries(1, "one").receipts(60).deliveries(1, "two")
		env, path = hookFixture(t, h.serve)
		seedHook(t, path, "e1.0")
		runHook(t, env, "--event", "user-prompt")
		if got := h.asked(); !slices.Equal(got, []string{"e1.0 32", "e1.32 128", "e1.160 32"}) {
			t.Fatalf("polls=%q, want a small page after one with a message", got)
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
		if got := h.asked(); len(got) != 4 {
			t.Fatalf("polls=%q, want the first one without progress to end it", got)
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
		if got := run.limit(32, tc.took); got != tc.want {
			t.Errorf("limit after a request of %s = %d, want %d", tc.took, got, tc.want)
		}
	}
	if got := (hookReadTime{}).limit(32, time.Hour); got != 32 {
		t.Errorf("limit in a run without an end = %d, want 32", got)
	}
}

// With a distant hub a run has time for few reads, so its last one asks for all it
// can get.
func TestHookLastReadAsksForAWholePage(t *testing.T) {
	h := (&pagingHub{}).receipts(400).deliveries(1, "behind the receipts")
	h.answer = func(int, http.ResponseWriter, *http.Request) bool {
		time.Sleep(1700 * time.Millisecond)
		return false
	}
	env, path := hookFixture(t, h.serve)
	seedHook(t, path, "e1.0")
	endHookPollsAfter(t, 3*time.Second)
	out, _ := runHook(t, env, "--event", "user-prompt")
	if got := h.asked(); !strings.Contains(out, "behind the receipts") || !slices.Equal(got, []string{"e1.0 32", "e1.32 500"}) {
		t.Fatalf("polls=%q out=%q", got, out)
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
func TestHookKeepsWhatArrivedOfOneChunk(t *testing.T) {
	for _, tls := range []bool{false, true} {
		for _, first := range []bool{true, false} {
			for _, whole := range []int{3, 20} {
				t.Run(fmt.Sprintf("tls=%t first=%t whole=%d", tls, first, whole), func(t *testing.T) {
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
