package tui

import (
	"slices"
	"testing"

	"github.com/XertroV/vecnet/internal/opapi"
	"github.com/XertroV/vecnet/internal/opclient"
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
	m, p := chatModel(t, a, newClock())
	p.until("both lists", func() bool { return m.Data.MineKnown && m.Data.OthersKnown })

	filtered := 0
	a.mu.Lock()
	queries := slices.Clone(a.threadQueries)
	a.mu.Unlock()
	for _, q := range queries {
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

// A stopped client loads nothing more, so a thread opened then says it was not
// loaded and why. A load that was already running still lands.
func TestOpenThreadAfterStopSaysNotLoaded(t *testing.T) {
	for conn, err := range map[string]error{ConnRejected: opclient.ErrUnauthorized, ConnDisabled: opclient.ErrDisabled} {
		t.Run(conn, func(t *testing.T) {
			a, m, p := chatOpen(t)
			m.onTailDone(err)
			a.reset()
			p.press("]")
			p.until("the suppressed load", func() bool { return !m.Data.Thread[chatOther].Loading })
			p.idle()
			frame := chatFrame(t, m)
			wantFrame(t, frame, "not loaded: "+conn)
			refuseFrame(t, frame, "no messages yet")
			if n := a.count("Thread"); n != 0 {
				t.Errorf("%d thread requests after the stop", n)
			}
			// What was loaded before the stop still shows.
			p.press("[")
			p.idle()
			wantFrame(t, chatFrame(t, m), "Patched the anchor")
		})
		t.Run(conn+" on an empty thread", func(t *testing.T) {
			a := chatSeed()
			a.byID[chatOther].messages = nil
			m, p := chatModel(t, a, newClock())
			p.press("]")
			p.until("the empty thread", func() bool { return !m.Data.Thread[chatOther].Loading })
			m.onTailDone(err)
			wantFrame(t, chatFrame(t, m), "no messages yet")
		})
		t.Run(conn+" during the load", func(t *testing.T) {
			a, m, p := chatOpen(t)
			release := a.hold("Thread")
			p.press("]")
			p.until("the load", func() bool { return m.inflight[threadPrefix+chatOther] })
			m.onTailDone(err)
			p.run(m.startLoads([]string{threadPrefix + chatOther}, nil))
			if !m.Data.Thread[chatOther].Loading {
				t.Error("a load still running is not shown as loading")
			}
			release()
			p.idle()
			wantFrame(t, chatFrame(t, m), "The dashboard performs no writes.")
		})
	}
}
