package cli

import (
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

// With a third of its time left or less, a run saves its place and ends.
func TestHookLeavesTimeToSaveItsPlace(t *testing.T) {
	h := (&pagingHub{}).receipts(40).deliveries(1, "next run")
	h.answer = func(n int, _ http.ResponseWriter, _ *http.Request) bool {
		if n == 1 {
			time.Sleep(2750 * time.Millisecond)
		}
		return false
	}
	env, path := hookFixture(t, h.serve)
	seedHook(t, path, "e1.0")
	setHookBudget(t, 4*time.Second)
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
