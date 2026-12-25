package cli

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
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
	if want := []string{"e1.0 32", "e1.32 32", "e1.64 32"}; !slices.Equal(f.asked, want) {
		t.Fatalf("polls=%q, want %q", f.asked, want)
	}
	if got, out, _ = f.run(t, "c2", "wake"); got.Again || got.Retry || len(got.Deliveries) != 0 {
		t.Fatalf("end of the log: %q", out)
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
	if !got.Again || got.Retry || got.Refused != "" || len(got.Deliveries) != 0 || f.state(t).AppCursor != "e1.32" {
		t.Fatalf("output=%q state=%+v", out, f.state(t))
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
	got, out, _ := f.run(t, "c2", "wake,wake_idle")
	appHookIDs(t, got, want...)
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

// A replay page that fails after another was read takes nothing back.
func TestHookAppServerKeepsReplayedMessagesWhenALaterReplayFails(t *testing.T) {
	f := newAppHookFixture(t)
	for i := range 80 {
		f.add(t, map[bool]string{true: "wake_idle", false: "hold"}[i%40 == 0], "text", "")
	}
	f.run(t, "c1", "wake")
	f.answerWith(func(n int, w http.ResponseWriter, _ *http.Request) bool {
		if n == 2 {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}
		return n == 2
	})
	got, out, _ := f.run(t, "c2", "wake,wake_idle")
	appHookIDs(t, got, "dly_1")
	if s := f.state(t); got.More != 1 || got.Retry || len(s.Claims) != 1 || len(s.Replay) != 1 {
		t.Fatalf("output=%q state=%+v", out, s)
	}
	got, _, _ = f.run(t, "c3", "wake,wake_idle")
	appHookIDs(t, got, "dly_41")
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
				f.updateOwner(t, func(b *codexBinding) { b.Generation = strings.Repeat("b", 32) })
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
			f.updateOwner(t, func(b *codexBinding) { b.Generation = strings.Repeat("b", 32) })
		})
		if out, _ := runHookFormatting(t, f.env, append([]string{"hook"}, f.claimArgs("c2", "wake,wake_idle")...)...); out != "" {
			t.Fatalf("output=%q, want none", out)
		}
		if got := string(f.bytes(t)); got != before {
			t.Fatalf("state=%s, want it unchanged", got)
		}
	})
}
