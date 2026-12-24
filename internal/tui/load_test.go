package tui

import (
	"testing"

	"github.com/XertroV/vecnet/internal/opapi"
)

// The chat list leaves archived threads out, as the web sidebar does: it asks
// the hub for open ones, and drops an archived row from the unfiltered page it
// falls back on. The dashboard's own page keeps them.
func TestChatListLeavesOutArchivedThreads(t *testing.T) {
	at := chatAt(7, 0)
	a := chatSeed()
	archived := mineRow("thr_archived", "archived thread", []string{chatOp}, at, 1)
	archived.ArchivedAt = &at
	theirs := mineRow("thr_theirs", "archived between others", []string{chatDot}, at, 1)
	theirs.ArchivedAt = &at
	a.threads.Threads = append(a.threads.Threads, archived, theirs)
	m, _ := chatModel(t, a, newClock())

	filtered := 0
	for _, q := range a.threadQueries {
		if q.Participant == "" && q.ExcludeParticipant == "" {
			if q.Archived != nil {
				t.Errorf("the unfiltered page is filtered: %+v", q)
			}
			continue
		}
		filtered++
		if q.Archived == nil || *q.Archived {
			t.Errorf("a list query includes archived threads: %+v", q)
		}
	}
	if filtered < 2 {
		t.Fatalf("%d list queries, want both lists", filtered)
	}
	for _, fallback := range []bool{false, true} {
		if fallback {
			m.Data.MineKnown, m.Data.OthersKnown = false, false
			m.Data.Mine, m.Data.Others = opapi.ThreadPage{}, opapi.ThreadPage{}
		}
		frame := chatFrame(t, m)
		wantFrame(t, frame, "hark B196")
		refuseFrame(t, frame, "archived thread", "archived between others")
		if ids := chatSelectableIDs(m); len(ids) != 2 {
			t.Errorf("fallback=%v: selectable %v, want the two open threads", fallback, ids)
		}
	}
}
