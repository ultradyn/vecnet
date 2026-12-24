package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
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

// A relocated hub refuses everything but its notices with 410 hub_moved. The
// TUI stops there: it says where the hub went and what to run, and retries
// nothing. The first case starts against such a hub, the rest meet it live.
func TestStatusHubMoved(t *testing.T) {
	const run = "run `vecnet --net home profile follow`, then restart the TUI"
	moved := movingNotice()
	other := noticeAt("ntc_01JD3S6G8J0M2P4R6T8V0X0009", "maintenance", "Vacuum", 0, "")
	past := movingNotice()
	past.ExpiresAt = envelope.FormatTime(fixedNow.Add(-time.Hour))
	bad := movingNotice()
	bad.NewURL = "https://next.example?token=SECRET"
	cases := map[string]struct {
		details map[string]any
		held    []envelope.HubNotice
		banner  string
	}{
		"notice":         {map[string]any{"new_url": moved.NewURL, "notice": moved}, nil, "! MOVING in 18h Nov 03 02:00 -> vecnet.xk.io  Moving to Fly tonight"},
		"notice held":    {map[string]any{"new_url": moved.NewURL, "notice": moved}, []envelope.HubNotice{moved}, "! MOVING in 18h Nov 03 02:00 -> vecnet.xk.io  Moving to Fly tonight"},
		"expired notice": {map[string]any{"new_url": moved.NewURL, "notice": past}, nil, "! MOVING in 18h Nov 03 02:00 -> vecnet.xk.io  Moving to Fly tonight"},
		"url only":       {map[string]any{"new_url": moved.NewURL}, []envelope.HubNotice{other}, "! MOVING -> vecnet.xk.io  This hub has moved  (+1 more)"},
		"bad notice":     {map[string]any{"new_url": moved.NewURL, "notice": bad}, nil, "! MOVING -> vecnet.xk.io  This hub has moved"},
		"bad url":        {map[string]any{"new_url": bad.NewURL}, nil, ""},
		"nothing":        {nil, nil, ""},
	}
	for name, tt := range cases {
		t.Run(name, func(t *testing.T) {
			f := seeded()
			f.setNotices(tt.held...)
			move := make(chan struct{})
			f.tail = func(ctx context.Context, _ func(opclient.Batch) error, status func(string)) error {
				status("live")
				select {
				case <-move:
				case <-ctx.Done():
					return ctx.Err()
				}
				return fmt.Errorf("%w: %w", opclient.ErrMoved, &opclient.Error{Status: 410, Code: "hub_moved", Message: "this hub moved SECRET", Details: tt.details})
			}
			m, p := loaded(t, f, newClock())
			close(move)
			p.until("the move", func() bool { return m.Conn == ConnMoved })
			f.reset()
			for _, size := range [][2]int{{140, 42}, {80, 24}} {
				frame := plainAt(t, m, size[0], size[1])
				assertFrame(t, frame, size[0], size[1])
				lines := strings.Split(frame, "\n")
				if !strings.Contains(lines[0], "hub moved") {
					t.Errorf("top bar: %q", lines[0])
				}
				if tt.banner != "" && strings.TrimRight(lines[1], " ") != tt.banner {
					t.Errorf("banner %q, want %q", lines[1], tt.banner)
				}
				if last := lines[len(lines)-1]; !strings.Contains(last, run) {
					t.Errorf("last row does not say what to run: %q", last)
				}
				refuseFrame(t, frame, "SECRET")
			}
			p.press("ctrl+l")
			p.send(tailStatusMsg{status: "live"})
			p.idle()
			if m.Conn != ConnMoved || len(f.counts()) != 0 {
				t.Errorf("Conn %q, requests after the move: %v", m.Conn, f.counts())
			}
			if !strings.Contains(m.toast.text, run) || strings.Contains(m.toast.text, "valid profile") {
				t.Errorf("toast %q", m.toast.text)
			}
		})
	}

	t.Run("started against it", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/hub/notices" {
				_ = json.NewEncoder(w).Encode(map[string]any{"notices": []envelope.HubNotice{moved}})
				return
			}
			w.WriteHeader(http.StatusGone)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "hub_moved", "message": "this hub moved", "details": map[string]any{"new_url": moved.NewURL, "notice": moved}}})
		}))
		t.Cleanup(srv.Close)
		m := newTestModel(t, opclient.New(srv.URL, "test"), newClock())
		p := newPump(t, m)
		p.run(m.Init())
		p.until("the move", func() bool { return m.Conn == ConnMoved && !m.firstLoading() })
		frame := chatFrame(t, m)
		wantFrame(t, frame, "hub moved", "! MOVING in 18h Nov 03 02:00 -> vecnet.xk.io", run)
		refuseFrame(t, frame, "valid profile", "(+1 more)")
	})
}

// A reconnect, a cursor reset and ctrl+l reload the thread on screen, not every
// thread opened in the session. A held one may then be behind: it is marked
// read only once the load that opening it starts has landed.
func TestReloadAllLoadsOnlyTheCurrentThread(t *testing.T) {
	for _, how := range []string{"reconnect", "ctrl+l", "reset"} {
		t.Run(how, func(t *testing.T) {
			a := pageSeed(5, 1)
			status := make(chan string)
			batch := make(chan opclient.Batch)
			a.tail = func(ctx context.Context, handle func(opclient.Batch) error, report func(string)) error {
				report("live")
				for {
					select {
					case s := <-status:
						report(s)
					case b := <-batch:
						if err := handle(b); err != nil {
							t.Error(err)
						}
						report("live")
					case <-ctx.Done():
						return ctx.Err()
					}
				}
			}
			m, p := newPageModel(t, a, newClock())
			p.press("]")
			p.settled()
			p.press("[")
			p.settled()
			held := func() string {
				msgs := m.Data.Thread[chatOther].Messages
				return msgs[len(msgs)-1].MessageID
			}
			if n := len(m.Data.Thread); n != 2 || chatOf(m).readTo[chatOther] != held() {
				t.Fatalf("%d threads held, the other read to %q", n, chatOf(m).readTo[chatOther])
			}
			a.append(chatOther, 6) // its event is lost in the outage
			a.reset()
			switch how {
			case "reconnect":
				status <- "offline"
				p.until("offline", func() bool { return m.Conn == ConnOffline })
				status <- "live"
				p.until("live", func() bool { return m.Conn == ConnLive })
			case "ctrl+l":
				p.press("ctrl+l")
			case "reset":
				batch <- opclient.Batch{Cursor: "e9.1", Reset: true}
			}
			p.until("the reload", func() bool { return a.count("Audit") > 0 && a.count("Matrix") > 0 })
			p.settled()
			counts, matrix := a.requests()
			if counts["Thread"] != 1 || counts["History"] != 1 || matrix[0].thread != chatHark {
				t.Fatalf("requests %v, matrix %v: want one load, of the current thread", counts, matrix)
			}

			release := a.hold("History")
			p.press("]")
			if chatOf(m).readAsk[chatOther] != "" {
				t.Fatal("asked to mark a thread read before its reload")
			}
			p.until("the reload of the held thread", func() bool { return a.count("History") == 2 })
			p.send(chatWakeMsg{})
			if got := a.reads(); len(got) != 0 || held() == pageID(6) {
				t.Fatalf("marked %v read while its reload runs, newest held %s", got, held())
			}
			release()
			p.settled()
			if got := a.reads(); !slices.Equal(got, []string{chatOther}) || held() != pageID(6) {
				t.Fatalf("marked %v read, newest held %s", got, held())
			}
		})
	}
}

// Nothing marks a thread read while the client may be missing messages of it:
// a load failed, or the tail is away.
func TestMarkReadWaitsForACompleteLoad(t *testing.T) {
	// arrive puts a message on the hub while another tab shows, so that the
	// thread has something to mark when it is on screen again.
	setup := func(t *testing.T) (*pageAPI, *Model, *pump) {
		a := pageSeed(5, 1)
		m, p := newPageModel(t, a, newClock())
		p.press("3")
		a.append(chatHark, 6)
		p.send(reloadMsg{tags: []string{threadPrefix + chatHark}})
		p.settled()
		a.append(chatHark, 7)
		a.reset()
		return a, m, p
	}
	t.Run("a failed load", func(t *testing.T) {
		a, _, p := setup(t)
		a.fail("History", &opclient.Error{Status: 500, Code: "internal", Message: "no"})
		p.send(reloadMsg{tags: []string{threadPrefix + chatHark}})
		p.settled()
		p.press("2")
		p.settled()
		if got := a.reads(); len(got) != 0 {
			t.Fatalf("marked %v read after a failed load", got)
		}
		a.fail("History", nil)
		p.send(reloadMsg{tags: []string{threadPrefix + chatHark}})
		p.settled()
		if got := a.reads(); len(got) != 1 {
			t.Fatalf("%d marks once the load has landed", len(got))
		}
	})
	t.Run("the tail away", func(t *testing.T) {
		a, m, p := setup(t)
		p.send(tailStatusMsg{status: "offline"})
		p.press("2")
		p.settled()
		if got := a.reads(); len(got) != 0 {
			t.Fatalf("marked %v read while disconnected", got)
		}
		p.send(tailStatusMsg{status: "live"})
		p.settled()
		msgs := m.Data.Thread[chatHark].Messages
		if got := a.reads(); len(got) != 1 || msgs[len(msgs)-1].MessageID != pageID(7) {
			t.Fatalf("%d marks after the reconnect, newest held %s", len(got), msgs[len(msgs)-1].MessageID)
		}
	})
	t.Run("opened from the inbox", func(t *testing.T) {
		a, m, p := setup(t)
		a.mu.Lock()
		a.inbox.Deliveries = []opapi.InboxDelivery{{DeliveryID: "dly_1", MessageID: pageID(7), ThreadID: chatHark, Sender: chatCodex, Priority: "wake", Section: "woke", State: "accepted", CreatedAt: chatAt(7, 0)}}
		a.mu.Unlock()
		p.send(reloadMsg{tags: []string{"inbox"}})
		p.settled()
		p.press("1")
		release := a.hold("History")
		p.press("enter")
		p.until("the load", func() bool { return a.count("History") == 1 })
		if got := a.reads(); m.CurrentThread != chatHark || m.Tab != tabChat || len(got) != 0 {
			t.Fatalf("tab %d, thread %q, marked %v read before the thread loaded", m.Tab, m.CurrentThread, got)
		}
		release()
		p.settled()
		if got := a.reads(); len(got) != 1 {
			t.Fatalf("%d marks once the thread is loaded", len(got))
		}
	})
}
