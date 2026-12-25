package cli

import (
	"fmt"
	"slices"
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
	f.delay = 2750 * time.Millisecond
	got, out := f.runFor(t, 4*time.Second, "c1", "wake")
	if !got.Again || got.Retry || got.Refused != "" || len(got.Deliveries) != 0 || f.state(t).AppCursor != "e1.32" {
		t.Fatalf("output=%q state=%+v", out, f.state(t))
	}
	f.delay = 0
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
	f.failAfter = 1
	got, out, _ := f.run(t, "c1", "wake")
	if !got.Retry || got.Again || len(got.Deliveries) != 0 || f.state(t).AppCursor != "e1.32" {
		t.Fatalf("output=%q state=%+v", out, f.state(t))
	}
	f.failAfter = 0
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
