package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/XertroV/vecnet/internal/blobwire"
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
	const run = "hub moved: `vecnet --net home profile follow`, then restart"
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
			// A load can meet the move first; its toast must not hide what to run.
			f.fail("Peers", &opclient.Error{Status: 410, Code: "hub_moved", Message: "hub moved"})
			p.send(reloadMsg{tags: []string{"peers"}})
			p.until("the refused load", func() bool { return m.toast.text != "" })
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

	// The last row holds the command and the restart at 80 columns, whatever the
	// profile's length: the top bar names the state too.
	for _, n := range []int{4, 25, 26, 36} {
		t.Run(fmt.Sprintf("a profile name of %d", n), func(t *testing.T) {
			m, _ := loaded(t, seeded(), newClock())
			m.Profile = strings.Repeat("p", n)
			m.onTailDone(opclient.ErrMoved)
			lines := strings.Split(plainAt(t, m, 80, 24), "\n")
			if want := "`vecnet --net " + m.Profile + " profile follow`, then restart"; !strings.Contains(lines[len(lines)-1], want) || !strings.Contains(lines[0], "hub moved") {
				t.Errorf("top bar %q, last row %q", lines[0], lines[len(lines)-1])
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

// With nothing in the list to open, the log says so. It says loading only while
// a list is still on its way.
func TestChatSaysWhenNoThreadIsOpen(t *testing.T) {
	const none = "┃no thread open" // in the log: the composer says it too
	start := func(t *testing.T, a *chatAPI) (*Model, *pump) {
		m := newTestModel(t, a, newClock())
		p := newPump(t, m)
		p.run(m.Init())
		p.until("first load", func() bool { return !m.firstLoading() && m.Conn == ConnLive })
		p.settled()
		return m, p
	}
	t.Run("every thread archived", func(t *testing.T) {
		at := chatAt(7, 0)
		a := chatSeed()
		for i := range a.threads.Threads {
			a.threads.Threads[i].ArchivedAt = &at
		}
		// The lists need the operator's id, which the inbox brings.
		a.fail("Inbox", &opclient.Error{Status: 503, Code: "busy", Message: "later"})
		m, p := start(t, a)
		p.press("2")
		frame := chatFrame(t, m)
		wantFrame(t, frame, "┃loading")
		refuseFrame(t, frame, none)
		a.fail("Inbox", nil)
		p.press("ctrl+l")
		p.settled()
		if m.CurrentThread != "" {
			t.Fatalf("opened %q", m.CurrentThread)
		}
		frame = chatFrame(t, m)
		wantFrame(t, frame, none+": :msg <peer> <text> starts one", "No threads yet")
		refuseFrame(t, frame, "loading")
		wantFrame(t, plainAt(t, m, 80, 24), none+": :msg <peer> <text> starts", "┃one ") // wrapped
	})
	// A stopped client opens nothing by itself, and :msg sends nothing. What it
	// says depends on what had loaded by then: a list that never came is not an
	// empty one.
	for _, tt := range []struct {
		name  string
		empty bool
		fail  []string
		want  string
	}{
		{"with the lists", false, nil, none},
		{"without the inbox", false, []string{"Inbox"}, none},
		{"without a thread", true, nil, "┃no threads yet"},
		{"with nothing", false, []string{"Inbox", "Threads"}, "┃not loaded: " + ConnRejected},
	} {
		t.Run("stopped before the tab was opened, "+tt.name, func(t *testing.T) {
			a := chatSeed()
			if tt.empty {
				a.threads = opapi.ThreadPage{}
			}
			for _, name := range tt.fail {
				a.fail(name, &opclient.Error{Status: 503, Code: "busy", Message: "later"})
			}
			m, p := start(t, a)
			m.onTailDone(opclient.ErrUnauthorized)
			p.press("2")
			p.settled()
			if m.CurrentThread != "" {
				t.Fatalf("opened %q", m.CurrentThread)
			}
			frame := chatFrame(t, m)
			wantFrame(t, frame, tt.want)
			refuseFrame(t, frame, "┃loading", ":msg <peer>")
		})
	}
	t.Run("the thread page failed", func(t *testing.T) {
		a := chatSeed()
		a.fail("Threads", &opclient.Error{Status: 503, Code: "busy", Message: "later"})
		m, p := start(t, a)
		p.press("2")
		p.settled()
		frame := chatFrame(t, m)
		wantFrame(t, frame, none, "Threads unavailable")
		refuseFrame(t, frame, "┃no threads yet")
	})
	t.Run("a hub without threads", func(t *testing.T) {
		a := chatSeed()
		a.threads = opapi.ThreadPage{}
		m, p := start(t, a)
		p.press("2")
		p.settled()
		wantFrame(t, chatFrame(t, m), "┃no threads yet: :msg <peer> <text> starts one")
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

// A thread that loaded while the client was still connecting is marked once the
// tail is live. Nothing is loaded again then, so nothing else would do it.
func TestMarkWhenTheTailGoesLive(t *testing.T) {
	a := pageSeed(5, 1)
	live := make(chan struct{})
	a.tail = func(ctx context.Context, _ func(opclient.Batch) error, status func(string)) error {
		status("connecting")
		select {
		case <-live:
			status("live")
		case <-ctx.Done():
		}
		<-ctx.Done()
		return ctx.Err()
	}
	m := newTestModel(t, a, newClock())
	p := newPump(t, m)
	p.send(tea.WindowSizeMsg{Width: 140, Height: 42})
	p.run(m.Init())
	p.until("first load", func() bool { return !m.firstLoading() })
	p.press("2")
	p.settled()
	if got := a.reads(); len(got) != 0 || newestHeld(m, chatHark) != pageID(5) {
		t.Fatalf("marked %v read before the tail was live, newest held %s", got, newestHeld(m, chatHark))
	}
	a.reset()
	close(live)
	p.until("live", func() bool { return m.Conn == ConnLive })
	p.settled()
	if got := a.reads(); !slices.Equal(got, []string{chatHark}) {
		t.Fatalf("marked %v read once live, want the thread once", got)
	}
}

// A message that arrives in the open thread is marked read once it has been on
// screen: not while something covers the log or it is scrolled up, but as soon
// as its end shows again. Until then the thread is unread in the list. The
// event is acked all the same: the views have the message.
func TestMarkWaitsUntilShown(t *testing.T) {
	const n = 100
	keys := func(names ...string) (msgs []tea.Msg) {
		for _, name := range names {
			msgs = append(msgs, keyPress(name))
		}
		return msgs
	}
	times := func(key string, n int) []tea.Msg { return keys(slices.Repeat([]string{key}, n)...) }
	size := func(w, h int) []tea.Msg { return []tea.Msg{tea.WindowSizeMsg{Width: w, Height: h}} }
	wheel := func(button tea.MouseButton, n int) []tea.Msg {
		return slices.Repeat([]tea.Msg{tea.MouseWheelMsg{X: 60, Y: 10, Button: button}}, n)
	}
	const newest = "body-000101"
	covers := []struct {
		name       string
		hide, show []tea.Msg
		inList     bool // the thread list still shows
	}{
		{"scrolled up", times("k", 60), times("j", 61), true},
		{"scrolled up by wheel", wheel(tea.MouseWheelUp, 60), wheel(tea.MouseWheelDown, 61), true},
		{"the matrix", keys("m"), keys("esc"), false},
		{"the text pager", keys("e"), keys("esc"), false},
		{"too narrow", size(79, 42), size(140, 42), false},
		{"too low", size(140, 23), size(140, 42), false},
		{"help", keys("?"), keys("x"), false},
		{"preferences", keys(":", "p", "r", "e", "f", "s", "enter"), keys("2"), false},
		{"another tab", keys("3"), keys("2"), false},
	}
	start := func(t *testing.T) (*pageAPI, *Model, *pump, func()) {
		a := pageSeed(n, 0)
		m, p, batch := pageTail(t, a)
		m.View() // the wheel goes by what is drawn
		return a, m, p, func() {
			t.Helper()
			a.arrive(chatHark, n+1)
			batch(opclient.Batch{Cursor: "e9", Events: []envelope.Event{deliveryEvent(t, "e9", chatHark)}})
			p.settled()
			if newestHeld(m, chatHark) != pageID(n+1) {
				t.Fatalf("acked with %s the newest held", newestHeld(m, chatHark))
			}
		}
	}
	send := func(p *pump, msgs []tea.Msg) {
		for _, msg := range msgs {
			p.send(msg)
			p.m.View()
		}
		p.settled()
	}
	drawn := func(m *Model) bool { return strings.Contains(m.View().Content, newest) }
	unread := func(m *Model) int { return m.Data.Inbox.UnreadByThread[chatHark] }

	t.Run("the end on screen", func(t *testing.T) {
		a, m, _, deliver := start(t)
		deliver()
		if got := a.reads(); !drawn(m) || !slices.Equal(got, []string{chatHark}) || unread(m) != 0 {
			t.Fatalf("drawn %v, marked %v, %d unread", drawn(m), got, unread(m))
		}
	})
	for _, c := range covers {
		t.Run(c.name, func(t *testing.T) {
			a, m, p, deliver := start(t)
			send(p, c.hide)
			deliver()
			if got := a.reads(); drawn(m) || len(got) != 0 || unread(m) != 1 {
				t.Fatalf("drawn %v, marked %v, %d unread", drawn(m), got, unread(m))
			}
			if row := regexp.MustCompile(`hark B196.*? 1│`); c.inList && !row.MatchString(chatFrame(t, m)) {
				t.Errorf("the list does not show the thread unread:\n%s", chatFrame(t, m))
			}
			send(p, c.show[:len(c.show)-1])
			if got := a.reads(); len(got) != 0 {
				t.Fatalf("marked %v read before the end showed", got)
			}
			send(p, c.show[len(c.show)-1:])
			if got := a.reads(); !drawn(m) || !slices.Equal(got, []string{chatHark}) || unread(m) != 0 {
				t.Fatalf("once it shows: drawn %v, marked %v, %d unread", drawn(m), got, unread(m))
			}
		})
	}
	// Leaving for the inbox instead does not show it either.
	for _, c := range covers[:4] {
		t.Run(c.name+", left by 1", func(t *testing.T) {
			a, m, p, deliver := start(t)
			send(p, c.hide)
			deliver()
			send(p, keys("1"))
			if got := a.reads(); m.Tab != tabInbox || len(got) != 0 || unread(m) != 1 {
				t.Fatalf("tab %d, marked %v, %d unread", m.Tab, got, unread(m))
			}
			send(p, keys("2"))
			if got := a.reads(); drawn(m) || len(got) != 0 {
				t.Fatalf("back on the tab: drawn %v, marked %v", drawn(m), got)
			}
		})
	}
}

// Opening a thread shows the end of its log, also when the thread is the
// current one and was left scrolled up or behind an overlay. It is marked then.
func TestOpenShowsTheEnd(t *testing.T) {
	up := slices.Repeat([]string{"k"}, 60)
	for _, tt := range []struct {
		name string
		hide []string
		open func(t *testing.T, m *Model, p *pump)
	}{
		{"scrolled up, from the inbox", up, nil},
		{"the matrix, from the inbox", []string{"m"}, nil},
		{"the text pager, from the inbox", []string{"e"}, nil},
		{"scrolled up, by :thread", up, func(_ *testing.T, _ *Model, p *pump) { submitLine(p, "thread 1") }},
		{"scrolled up, by a click", up, func(t *testing.T, m *Model, p *pump) {
			m.View()
			h, ok := hitByID(m, "thread:"+chatHark)
			if !ok {
				t.Fatal("the thread is not listed")
			}
			p.send(tea.MouseClickMsg{X: h.x, Y: h.y, Button: tea.MouseLeft})
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := pageSeed(100, 0)
			m, p, batch := pageTail(t, a)
			p.press(tt.hide...)
			p.settled()
			a.arrive(chatHark, 101)
			a.inbox.Deliveries = []opapi.InboxDelivery{{DeliveryID: "dly_1", MessageID: pageID(101), ThreadID: chatHark, Sender: chatCodex, Priority: "wake", Section: "woke", State: "accepted", CreatedAt: chatAt(7, 0)}}
			batch(opclient.Batch{Cursor: "e9", Events: []envelope.Event{deliveryEvent(t, "e9", chatHark)}})
			p.settled()
			if tt.open == nil {
				p.press("1")
				p.settled()
			}
			if got := a.reads(); len(got) != 0 {
				t.Fatalf("marked %v read unseen", got)
			}
			if tt.open == nil {
				p.press("enter")
			} else {
				tt.open(t, m, p)
			}
			p.settled()
			if got := a.reads(); !slices.Equal(got, []string{chatHark}) {
				t.Fatalf("marked %v read, want the thread once", got)
			}
			wantFrame(t, chatFrame(t, m), "body-000101")
		})
	}
}

// blobAPI answers a status for every hosted attachment and records how many
// were asked for at once.
type blobAPI struct {
	*pageAPI
	bmu       sync.Mutex
	asked     []string
	now, most int
}

func (a *blobAPI) BlobStatus(ctx context.Context, _, id string) (blobwire.State, error) {
	a.bmu.Lock()
	a.asked = append(a.asked, id)
	a.now++
	a.most = max(a.most, a.now)
	a.bmu.Unlock()
	defer func() {
		a.bmu.Lock()
		a.now--
		a.bmu.Unlock()
	}()
	return blobwire.State{State: "available", RetentionClass: "keep"}, a.hit(ctx, "BlobStatus")
}

func testBlobID(i int) string { return fmt.Sprintf("blo_%026d", i) }

// blobSeed gives the hark thread one message per hosted attachment.
func blobSeed(files int) *blobAPI {
	a := &blobAPI{pageAPI: pageSeed(files, 1)}
	for i := range a.byID[chatHark].messages {
		a.byID[chatHark].messages[i].Attachments = []envelope.Attachment{{BlobID: testBlobID(i + 1), SHA256: strings.Repeat("a", 64), Name: "a.txt", Size: 1, MediaType: "text/plain", RetentionClass: "keep"}}
	}
	return a
}

func (a *blobAPI) took() (asked []string, most int) {
	a.bmu.Lock()
	defer a.bmu.Unlock()
	asked, most = slices.Clone(a.asked), a.most
	a.asked, a.most = nil, 0
	return asked, most
}

// The status of older hosted attachments is a load of its own, blobs:<id>. It
// runs when a held thread is opened again, on ctrl+l and on the slow tick. An
// event neither starts it nor waits for it: with every status request stuck,
// the new message shows, its cursor is acked and the thread is marked read.
func TestBlobStatusesDoNotHoldMessages(t *testing.T) {
	const files = 30
	a, blob := blobSeed(files), testBlobID
	batches := make(chan opclient.Batch)
	acked := make(chan error, 1)
	a.tail = func(ctx context.Context, handle func(opclient.Batch) error, status func(string)) error {
		status("live")
		for {
			select {
			case b := <-batches:
				acked <- handle(b)
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	clock := newClock()
	m, p := chatStart(t, a, clock, chatHark)
	p.settled()
	if asked, _ := a.took(); len(asked) != 0 {
		t.Fatalf("a first open asked for %d statuses, which its history carries", len(asked))
	}
	st := m.Data.Thread[chatHark]
	st.BlobStates[blob(1)] = blobwire.State{State: "purged"}

	starts := map[string]func(){
		"reopened":  func() { p.press("]"); p.settled(); a.took(); p.press("[") },
		"ctrl+l":    func() { p.press("ctrl+l") },
		"slow tick": func() { clock.advance(time.Minute); p.send(tickMsg{}) },
	}
	next := files
	for name, start := range starts {
		t.Run(name, func(t *testing.T) {
			release := a.hold("BlobStatus")
			start()
			p.until("the status requests", func() bool { a.bmu.Lock(); defer a.bmu.Unlock(); return a.now == blobWorkers })
			p.until("the other loads", func() bool { return len(m.inflight) == 1 && m.inflight[blobsPrefix+chatHark] })

			next++
			a.append(chatHark, next)
			a.reset()
			go func() {
				batches <- opclient.Batch{Cursor: "e1", Events: []envelope.Event{deliveryEvent(t, fmt.Sprintf("e1.%d", next), chatHark)}}
			}()
			p.until("the ack", func() bool {
				select {
				case err := <-acked:
					if err != nil {
						t.Fatal(err)
					}
					return true
				default:
					return false
				}
			})
			if last := st.Messages[len(st.Messages)-1].MessageID; last != pageID(next) {
				t.Fatalf("acked with %s as the newest message shown", last)
			}
			p.until("the mark", func() bool { return chatOf(m).readTo[chatHark] == pageID(next) })
			// A newer state lands while the old requests are out: it is final.
			st.BlobStates[blob(2)] = blobwire.State{State: "purged"}

			release()
			p.settled()
			asked, most := a.took()
			if most != blobWorkers {
				t.Errorf("%d status requests at once, want %d", most, blobWorkers)
			}
			slices.Sort(asked)
			if n := len(slices.Compact(slices.Clone(asked))); n != len(asked) || len(asked) < files-2 || slices.Contains(asked, blob(1)) {
				t.Errorf("%d requests for %d attachments, purged one asked %v", len(asked), n, slices.Contains(asked, blob(1)))
			}
			if got := st.BlobStates[blob(2)].State; got != "purged" {
				t.Errorf("a late answer turned a purged file %q", got)
			}
			if got := st.BlobStates[blob(3)].State; got != "available" {
				t.Errorf("refreshed state %q", got)
			}
		})
	}
	t.Run("all purged", func(t *testing.T) {
		for i := range files {
			st.BlobStates[blob(i+1)] = blobwire.State{State: "purged"}
		}
		clock.advance(time.Minute)
		p.send(tickMsg{})
		p.settled()
		if asked, _ := a.took(); len(asked) != 0 || len(m.inflight) != 0 {
			t.Fatalf("asked for %d purged files, in flight %v", len(asked), m.inflight)
		}
	})
}

// A status request that fails takes back nothing the client knew, and the
// reconnect asks again rather than the next slow refresh.
func TestBlobStatusesSurviveAnOutage(t *testing.T) {
	a := blobSeed(2)
	m, p := chatStart(t, a, newClock(), chatHark)
	p.settled()
	st := m.Data.Thread[chatHark]
	st.BlobStates[testBlobID(1)] = blobwire.State{State: "expired"}
	wantFrame(t, chatFrame(t, m), "[attachment expired: a.txt]")

	a.fail("BlobStatus", &opclient.Error{Status: 503, Code: "busy", Message: "later"})
	p.send(tailStatusMsg{status: "offline"})
	p.press("]")
	p.settled()
	p.press("[")
	p.settled()
	if asked, _ := a.took(); len(asked) != 2 {
		t.Fatalf("%d status requests in the outage", len(asked))
	}
	if one, two := st.BlobStates[testBlobID(1)].State, st.BlobStates[testBlobID(2)].State; one != "expired" || two != "unknown" {
		t.Fatalf("after failed requests the known state is %q and the other %q", one, two)
	}
	wantFrame(t, chatFrame(t, m), "[attachment expired: a.txt]")

	a.fail("BlobStatus", nil)
	p.send(tailStatusMsg{status: "live"})
	p.settled()
	if one, two := st.BlobStates[testBlobID(1)].State, st.BlobStates[testBlobID(2)].State; one != "available" || two != "available" {
		t.Fatalf("after the reconnect the states are %q and %q", one, two)
	}
}

// One load of a thread stops after maxPages. The rest follows by itself, and
// the thread is not marked read until its newest message is shown.
func TestLongThreadLoadsCompletely(t *testing.T) {
	for _, tt := range []struct{ messages, unread int }{{2500, 0}, {2500, 500}, {4500, 500}, {2000, 0}} {
		t.Run(fmt.Sprintf("%d messages %d unread", tt.messages, tt.unread), func(t *testing.T) {
			a := pageSeed(tt.messages, tt.unread)
			const capped = maxPages * pageLimit
			long := tt.messages > capped
			release := a.holdPage(capped)
			m := newTestModel(t, a, newClock())
			p := newPump(t, m)
			p.run(m.Init())
			p.until("first load", func() bool { return !m.firstLoading() && m.Conn == ConnLive })
			p.press("2")
			if long {
				p.until("the page past the cap", func() bool { return a.asked(capped) })
				p.until("the first part", func() bool { return len(m.Data.Thread[chatHark].Messages) > 0 })
				p.send(chatWakeMsg{})
				wantFrame(t, chatFrame(t, m), "loading the rest of the thread")
				if got := a.reads(); len(got) != 0 || newestHeld(m, chatHark) != pageID(capped) {
					t.Fatalf("marked %v read at %s", got, newestHeld(m, chatHark))
				}
			}
			release()
			p.settled()
			st := m.Data.Thread[chatHark]
			if n := len(st.Messages); n != tt.messages || newestHeld(m, chatHark) != pageID(tt.messages) {
				t.Fatalf("held %d messages up to %s", n, newestHeld(m, chatHark))
			}
			frame := chatFrame(t, m)
			wantFrame(t, frame, fmt.Sprintf("body-%06d", tt.messages))
			refuseFrame(t, frame, "loading the rest of the thread")
			if got := a.reads(); len(got) != 1 || chatOf(m).readTo[chatHark] != pageID(tt.messages) {
				t.Fatalf("%d marks, read to %s", len(got), chatOf(m).readTo[chatHark])
			}
		})
	}
}

// The rest of a capped load can fail. The thread stays unmarked, the event that
// asked for it is not acked, and the next load goes on where that one stopped.
func TestLongThreadFailedRest(t *testing.T) {
	const capped = maxPages * pageLimit
	a := pageSeed(100, 0)
	batches := make(chan opclient.Batch)
	acked := make(chan error, 1)
	a.tail = func(ctx context.Context, handle func(opclient.Batch) error, status func(string)) error {
		status("live")
		for {
			select {
			case b := <-batches:
				acked <- handle(b)
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
	m, p := newPageModel(t, a, newClock())
	for i := 101; i <= 100+capped+50; i++ {
		a.append(chatHark, i)
	}
	deliver := func() (err error) {
		t.Helper()
		go func() {
			batches <- opclient.Batch{Cursor: "e1.1", Events: []envelope.Event{deliveryEvent(t, "e1.1", chatHark)}}
		}()
		p.until("the batch", func() bool {
			select {
			case err = <-acked:
				return true
			default:
				return false
			}
		})
		p.settled()
		return err
	}
	a.reset()
	release := a.holdPage(100 + capped)
	go func() {
		for !a.asked(100 + capped) {
			time.Sleep(time.Millisecond)
		}
		a.fail("History", &opclient.Error{Status: 503, Code: "busy", Message: "later"})
		release()
	}()
	if err := deliver(); err == nil {
		t.Fatal("the event was acked without the messages after the cap")
	}
	if got := a.reads(); len(got) != 0 || newestHeld(m, chatHark) != pageID(100+capped) {
		t.Fatalf("marked %v read at %s", got, newestHeld(m, chatHark))
	}
	wantFrame(t, chatFrame(t, m), "not all loaded: ctrl+l tries again")
	m.Conn = ConnRejected
	wantFrame(t, chatFrame(t, m), "not all loaded: "+ConnRejected)
	m.Conn = ConnLive
	a.fail("History", nil)
	a.reset()
	if err := deliver(); err != nil {
		t.Fatal(err)
	}
	if got := a.reads(); len(got) != 1 || newestHeld(m, chatHark) != pageID(150+capped) {
		t.Fatalf("%d marks, newest held %s", len(got), newestHeld(m, chatHark))
	}
	if q := a.history[0]; q.after != pageID(100+capped) {
		t.Errorf("the retry started after %q, want where the capped load stopped", q.after)
	}
}

// A hub whose pages never end must not keep the client loading.
func TestLongThreadBadPagesStop(t *testing.T) {
	a := pageSeed(300, 1)
	a.badHistory = true
	m, p := newPageModel(t, a, newClock())
	if n := a.count("History"); n > 2*maxPages {
		t.Fatalf("%d history requests", n)
	}
	if st := m.Data.Thread[chatHark]; len(st.Messages) != pageLimit {
		t.Fatalf("held %d messages, want each once", len(st.Messages))
	}
	if got := a.reads(); len(got) != 0 {
		t.Fatalf("marked %v read without the newest message", got)
	}
	a.badHistory = false
	p.send(reloadMsg{tags: []string{threadPrefix + chatHark}})
	p.settled()
	if got := a.reads(); len(got) != 1 || newestHeld(m, chatHark) != pageID(300) {
		t.Fatalf("%d marks, newest held %s", len(got), newestHeld(m, chatHark))
	}
}

// A reaction this client is told of without a message id has every held message
// fetched again, past the cap too, before its event is acked. One that comes
// while that runs is not lost.
func TestLongThreadRefreshesEveryReaction(t *testing.T) {
	const capped = maxPages * pageLimit
	a := pageSeed(capped+500, 0)
	m, p, batch := pageTail(t, a)
	has := func(i int) bool { return len(m.Data.Thread[chatHark].Messages[i-1].Reactions) == 1 }
	event := envelope.Event{Cursor: "e9", Type: "operator_view", Data: json.RawMessage(`{"reason":"reaction","thread_id":"` + chatHark + `"}`)}

	a.react(1)
	a.react(capped + 300)
	counts, _ := batch(opclient.Batch{Cursor: "e9", Events: []envelope.Event{event}})
	if !has(1) || !has(capped+300) || counts["History"] < maxPages+3 {
		t.Fatalf("acked after %v; reactions shown: first %v, past the cap %v", counts, has(1), has(capped+300))
	}

	a.reset()
	release := a.holdPage(capped)
	m.rewindAll(chatHark)
	p.send(reloadMsg{tags: []string{threadPrefix + chatHark}})
	p.until("the page past the cap", func() bool { return a.asked(capped) })
	// The newest message is on screen all the while.
	wantFrame(t, chatFrame(t, m), fmt.Sprintf("body-%06d", capped+500), "loading the rest of the thread")
	a.react(5)
	a.react(capped + 400)
	m.rewindTo(chatHark, pageID(5))
	p.send(reloadMsg{tags: []string{threadPrefix + chatHark}})
	release()
	p.settled()
	if !has(5) || !has(capped+400) {
		t.Fatalf("reactions shown: raced %v, past the cap %v", has(5), has(capped+400))
	}
	if st := m.Data.Thread[chatHark]; st.rewind != 0 || st.more || len(st.Messages) != capped+500 {
		t.Fatalf("rewind %d, more %v, %d messages", st.rewind, st.more, len(st.Messages))
	}
}

// react puts one reaction on message i of the hark thread on the hub.
func (a *pageAPI) react(i int) {
	a.cmu.Lock()
	defer a.cmu.Unlock()
	a.byID[chatHark].messages[i-1].Reactions = []envelope.ReactionGroup{{Emoji: rxUp, Peers: []string{chatCodex}}}
}

func reactionBatch(message string) opclient.Batch {
	return opclient.Batch{Cursor: "e9", Events: []envelope.Event{{Cursor: "e9", Type: "reaction", Data: json.RawMessage(`{"thread_id":"` + chatHark + `","message_id":"` + message + `"}`)}}}
}

// A load can have read a message's history page, and not have landed, when a
// reaction to that message is announced. The event is acked only once the
// reaction shows, though the message was not held when it came.
func TestReactionToAMessageStillLoading(t *testing.T) {
	const capped = maxPages * pageLimit
	delivered := opclient.Batch{Cursor: "e8", Events: []envelope.Event{deliveryEvent(t, "e8", chatHark)}}
	both := opclient.Batch{Cursor: "e9", Events: append(slices.Clone(delivered.Events), reactionBatch(pageID(6)).Events...)}
	reset := opclient.Batch{Cursor: "e9", Reset: true}
	for _, tt := range []struct {
		name          string
		held, hub, on int            // messages held before the load and on the hub, and the one reacted to
		first         opclient.Batch // starts the load, else a key does
		batch         opclient.Batch
	}{
		{"new message, two batches", 5, 6, 6, delivered, reactionBatch(pageID(6))},
		{"new message, one batch during ctrl+l", 5, 6, 6, opclient.Batch{}, both},
		{"first open, reaction", 0, 5, 3, opclient.Batch{}, reactionBatch(pageID(3))},
		{"first open, operator_view", 0, 5, 3, opclient.Batch{}, viewBatch("reaction")},
		{"first open, cursor reset", 0, 5, 3, opclient.Batch{}, reset},
		{"capped load, reaction", 0, capped + 300, capped - 500, opclient.Batch{}, reactionBatch(pageID(capped - 500))},
		{"capped load, operator_view", 0, capped + 300, capped - 500, opclient.Batch{}, viewBatch("reaction")},
		{"capped load, past the cap", 0, capped + 300, capped + 200, opclient.Batch{}, reactionBatch(pageID(capped + 200))},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := pageSeed(tt.held, 0)
			m := newTestModel(t, a, newClock())
			p := newPump(t, m)
			p.run(m.Init())
			p.until("first load", func() bool { return !m.firstLoading() && m.Conn == ConnLive })
			p.settled()
			if tt.held > 0 {
				p.press("2")
				p.settled()
			}
			for i := tt.held + 1; i <= tt.hub; i++ {
				a.append(chatHark, i)
			}
			a.reset()
			release := a.hold("Matrix") // a load asks for rows once it has its history
			switch {
			case len(tt.first.Events) > 0:
				p.run(m.onTailBatch(tailBatchMsg{batch: tt.first, ack: make(chan error, 1)}))
			case tt.held > 0:
				p.press("ctrl+l")
			default:
				p.press("2")
			}
			p.until("the row request", func() bool { return a.count("Matrix") == 1 })
			a.react(tt.on)
			ack := make(chan error, 1)
			p.run(m.onTailBatch(tailBatchMsg{batch: tt.batch, ack: ack}))
			if len(ack) != 0 {
				t.Fatal("acked while the load runs")
			}
			release()
			p.until("the ack", func() bool { return len(ack) == 1 })
			st := m.Data.Thread[chatHark]
			if err := <-ack; err != nil || len(st.Messages) != tt.hub || len(st.Messages[tt.on-1].Reactions) != 1 {
				t.Fatalf("ack %v with %d of %d messages held", err, len(st.Messages), tt.hub)
			}
			p.settled()
			if st.rewind != 0 || st.more || len(m.inflight) != 0 {
				t.Fatalf("rewind %d, more %v, in flight %v at rest", st.rewind, st.more, m.inflight)
			}
		})
	}
}

// With no load running, the one an event starts reads the message as it is by
// then, so nothing is fetched twice for a reaction that comes with it.
func TestReactionWithItsMessageLoadsOnce(t *testing.T) {
	a := pageSeed(5, 0)
	_, p, batch := pageTail(t, a)
	a.append(chatHark, 6)
	a.react(6)
	batch(opclient.Batch{Cursor: "e9", Events: append([]envelope.Event{deliveryEvent(t, "e8", chatHark)}, reactionBatch(pageID(6)).Events...)})
	p.settled()
	p.press("ctrl+l")
	p.settled()
	want := []pageQuery{{chatHark, pageID(5), pageLimit}, {chatHark, pageID(6), pageLimit}}
	if !slices.Equal(a.history, want) {
		t.Fatalf("history requests %v, want %v", a.history, want)
	}
}

// The load that fetches a reacted message again can fail. The next one still
// goes back for it: no event tells the operator of their own reaction.
func TestReactionSurvivesAFailedLoad(t *testing.T) {
	a := pageSeed(5, 0)
	m, p := newPageModel(t, a, newClock())
	a.fail("History", &opclient.Error{Status: 500, Code: "internal", Message: "no"})
	a.react(2)
	p.send(chatReactedMsg{thread: chatHark, message: pageID(2), emoji: rxUp, op: "add"})
	p.settled()
	shown := func() bool { return len(m.Data.Thread[chatHark].Messages[1].Reactions) == 1 }
	if shown() || m.Data.Errs[threadPrefix+chatHark] == nil {
		t.Fatal("the load did not fail")
	}
	a.fail("History", nil)
	p.press("ctrl+l")
	p.settled()
	if !shown() {
		t.Fatal("the reaction is missing after a good load")
	}
}

// Nor is it lost when the hub answers that load with a page that leads nowhere.
func TestReactionSurvivesABadPage(t *testing.T) {
	a := pageSeed(300, 0)
	m, p := newPageModel(t, a, newClock())
	a.badHistory = true
	a.react(250)
	p.send(chatReactedMsg{thread: chatHark, message: pageID(250), emoji: rxUp, op: "add"})
	p.settled()
	shown := func() bool { return len(m.Data.Thread[chatHark].Messages[249].Reactions) == 1 }
	if shown() {
		t.Fatal("the bad page held the reaction")
	}
	a.badHistory = false
	p.press("ctrl+l")
	p.settled()
	if !shown() {
		t.Fatal("the reaction is missing after a good load")
	}
}

// A thread whose first load fails says so, not that it is loading.
func TestFailedOpenIsNotLoading(t *testing.T) {
	a, m, p := chatOpen(t)
	a.fail("Thread", &opclient.Error{Status: 500, Code: "internal", Message: "no such luck"})
	p.press("]")
	p.settled()
	frame := chatFrame(t, m)
	wantFrame(t, frame, "could not load: ")
	refuseFrame(t, frame, "┃loading")
}

// A reaction can name a message the hub does not list. Its event costs one
// load, which fetches nothing held again, however many of them come.
func TestReactionToAMessageNeverListed(t *testing.T) {
	for _, tt := range []struct {
		name     string
		messages int
		bad      bool // the hub gives its first page for ever
		message  string
	}{
		{"deleted", 5, false, "msg_gone"},
		{"in an empty thread", 0, false, "msg_gone"},
		{"past the last page the hub gives", 300, true, pageID(250)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a := pageSeed(tt.messages, 0)
			a.badHistory = tt.bad
			m, p := newPageModel(t, a, newClock())
			deliver := func() {
				t.Helper()
				ack := make(chan error, 1)
				p.run(m.onTailBatch(tailBatchMsg{batch: reactionBatch(tt.message), ack: ack}))
				p.until("the ack", func() bool { return len(ack) == 1 })
				p.settled()
				if err := <-ack; err != nil || len(m.inflight) != 0 {
					t.Fatalf("ack %v, in flight %v", err, m.inflight)
				}
			}
			for i := range 3 {
				a.reset()
				deliver()
				newest := ""
				if tt.messages > 0 {
					newest = newestHeld(m, chatHark)
				}
				if n := a.count("Thread"); n != 1 || a.history[0].after != newest {
					t.Fatalf("event %d started %d loads, the first after %q, want one after %q", i, n, a.history[0].after, newest)
				}
			}
			// One that comes while a load runs has that load followed by one more.
			a.reset()
			release := a.hold("Matrix")
			p.press("ctrl+l")
			if tt.messages > 0 && !tt.bad {
				a.react(1) // nothing says so, and it must not be fetched for the other
			}
			p.until("the history", func() bool { return a.count("History") > 0 })
			release() // its result waits for the pump, which deliver runs
			deliver()
			if n := a.count("Thread"); n != 2 {
				t.Fatalf("an event during a load made %d loads, want 2", n)
			}
			if st := m.Data.Thread[chatHark]; !tt.bad && tt.messages > 0 && len(st.Messages[0].Reactions) != 0 {
				t.Fatal("held messages were fetched again for a message the hub does not list")
			}
		})
	}
}

// The inbox can list what is no message of the log, such as a reaction that
// woke the operator. Opening it marks the thread read once, after the load, even
// if the log shows nothing new or nothing at all.
func TestInboxOpenAlwaysMarks(t *testing.T) {
	for _, messages := range []int{5, 0} {
		t.Run(fmt.Sprintf("%d messages", messages), func(t *testing.T) {
			a := pageSeed(messages, 1)
			a.inbox.Deliveries = []opapi.InboxDelivery{{DeliveryID: "dly_1", MessageID: "msg_reaction", ThreadID: chatHark, Sender: chatCodex, Kind: "reaction", Priority: "wake", Section: "woke", State: "accepted", CreatedAt: chatAt(7, 0)}}
			_, p := newPageModel(t, a, newClock())
			for range 2 { // the thread is the current one already
				p.press("1")
				a.reset()
				release := a.hold("History")
				p.press("enter")
				p.until("the load", func() bool { return a.count("History") == 1 })
				if got := a.reads(); len(got) != 0 {
					t.Fatalf("marked %v read before the load", got)
				}
				release()
				p.settled()
				p.send(chatWakeMsg{})
				p.settled()
				if got := a.reads(); !slices.Equal(got, []string{chatHark}) {
					t.Fatalf("marked %v read, want the thread once", got)
				}
			}
		})
	}
}

// A message that reaches the hub after the mark was decided on is not marked by
// it: an operator who leaves the thread at that moment finds it unread.
func TestMarkLeavesWhatCameAfter(t *testing.T) {
	a := pageSeed(5, 0)
	m, p := newPageModel(t, a, newClock())
	a.reset()
	a.onRead = sync.OnceFunc(func() { a.arrive(chatHark, 7) })
	unread := func() int {
		a.cmu.Lock()
		defer a.cmu.Unlock()
		return a.unread[chatHark]
	}
	a.arrive(chatHark, 6)
	release := a.hold("ReadThread")
	p.send(reloadMsg{tags: []string{threadPrefix + chatHark}})
	p.until("the mark", func() bool { return a.count("ReadThread") == 1 })
	p.press("3")
	release()
	p.settled()
	if n := unread(); len(a.reads()) != 1 || n != 1 || newestHeld(m, chatHark) != pageID(7) {
		t.Fatalf("%d marks, %d unread, newest held %s: want the seventh loaded and unread", len(a.reads()), n, newestHeld(m, chatHark))
	}
	p.press("2")
	p.settled()
	if n := unread(); len(a.reads()) != 2 || n != 0 {
		t.Fatalf("%d marks, %d unread once it shows", len(a.reads()), n)
	}
}

// wakeBatch announces a reaction that woke the operator, to message i of the
// hark thread, by its delivery alone.
func wakeBatch(t *testing.T, delivery string, i int) opclient.Batch {
	t.Helper()
	return opclient.Batch{Cursor: "e9", Events: []envelope.Event{event(t, "e9", "delivery", map[string]any{"delivery_id": delivery, "message": map[string]any{
		"thread_id": chatHark, "message_id": "msg_reaction", "kind": "reaction", "reaction": map[string]any{"target": pageID(i), "emoji": rxUp}}})}}
}

// markQueries is the marks that the hub got since the last reset.
func (a *pageAPI) markQueries() []opapi.ReadThreadQuery {
	a.cmu.Lock()
	defer a.cmu.Unlock()
	return slices.Clone(a.marks)
}

// A mark names the log's newest message and, for a reaction that woke the
// operator, the newest delivery that the inbox lists and an event announced:
// also one whose load began with the event that brought the message.
func TestMarkNamesWhatWasShown(t *testing.T) {
	a := pageSeed(5, 0)
	a.list("dly_1")
	m, p, _ := pageTail(t, a)
	a.reset()
	a.react(5)
	a.list("dly_2")
	a.arrive(chatHark, 6)
	release := a.hold("Inbox")
	p.run(m.onTailBatch(tailBatchMsg{batch: wakeBatch(t, "dly_2", 5)}))
	p.until("the message", func() bool { return newestHeld(m, chatHark) == pageID(6) && m.upToDate(chatHark) })
	if got := a.markQueries(); len(got) != 0 {
		t.Fatalf("marked %+v while the inbox was loading", got)
	}
	release()
	p.settled()
	if got, want := a.markQueries(), []opapi.ReadThreadQuery{{Through: pageID(6), UnlistedThrough: "dly_2"}}; !slices.Equal(got, want) {
		t.Fatalf("marks %+v, want %+v", got, want)
	}
	// With nothing in the inbox only the log's.
	a.inbox.Deliveries = nil
	a.arrive(chatHark, 7)
	p.run(m.startLoads([]string{"inbox", threadPrefix + chatHark}, nil))
	p.settled()
	if got := a.markQueries(); len(got) != 2 || got[1] != (opapi.ReadThreadQuery{Through: pageID(7)}) {
		t.Fatalf("marks %+v, want the last through %s only", got, pageID(7))
	}
}

// The inbox can list a reaction before its event has come, which is what brings
// its chip into the log. A mark stops below it until then. Its event alone is no
// reason for a mark, as its message may be far up, so the next message's reads it.
func TestMarkStopsBelowAnUnannouncedReaction(t *testing.T) {
	a := pageSeed(5, 0)
	a.list("dly_1")
	m, p, _ := pageTail(t, a)
	a.reset()
	message := func(i int) {
		a.arrive(chatHark, i)
		p.run(m.onTailBatch(tailBatchMsg{batch: opclient.Batch{Cursor: "e8", Events: []envelope.Event{deliveryEvent(t, "e8", chatHark)}}}))
		p.settled()
	}
	want := []opapi.ReadThreadQuery{}
	check := func(what string, chip bool, unread ...string) {
		t.Helper()
		if got := len(m.Data.Thread[chatHark].Messages[1].Reactions) == 1; got != chip {
			t.Fatalf("%s: chip in the log: %v", what, got)
		}
		if got := a.markQueries(); !slices.Equal(got, want) || !slices.Equal(a.unreadListed(), unread) {
			t.Fatalf("%s: marks %+v, want %+v; unread %v, want %v", what, got, want, a.unreadListed(), unread)
		}
	}
	a.react(2)
	a.list("dly_2")
	message(6)
	want = append(want, opapi.ReadThreadQuery{Through: pageID(6), UnlistedThrough: "dly_1"})
	check("listed only", false, "dly_2")
	p.run(m.onTailBatch(tailBatchMsg{batch: wakeBatch(t, "dly_2", 2)}))
	p.settled()
	check("announced", true, "dly_2")
	message(7)
	want = append(want, opapi.ReadThreadQuery{Through: pageID(7), UnlistedThrough: "dly_2"})
	check("the next message", true)
}

// Events that the tail skipped announce nothing. The first inbox asked for after
// the reset does instead, and the log is read again after it: a reaction can come
// between the two requests that the reset starts.
func TestMarkAfterSkippedEvents(t *testing.T) {
	a := pageSeed(5, 0)
	m, p, _ := pageTail(t, a)
	a.reset()
	chips := func() int {
		msgs := m.Data.Thread[chatHark].Messages
		return len(msgs[1].Reactions) + len(msgs[2].Reactions)
	}
	old := a.hold("Inbox")
	p.run(m.startLoads([]string{"inbox"}, nil))
	p.until("an inbox request", func() bool { return a.count("Inbox") == 1 })
	a.arrive(chatHark, 6)
	a.react(2)
	a.list("dly_1")
	p.run(m.onTailBatch(tailBatchMsg{batch: opclient.Batch{Cursor: "e9", Reset: true}}))
	old() // asked for before the reset, so it says nothing of what was skipped
	inbox := a.hold("Inbox")
	p.until("the next inbox request", func() bool { return a.count("Inbox") == 2 && m.upToDate(chatHark) })
	if m.heard != "" {
		t.Fatalf("an inbox from before the reset announced %s", m.heard)
	}
	a.react(3)
	a.list("dly_2")
	log := a.hold("History")
	inbox()
	p.until("the log again", func() bool { return a.count("History") == 2 && !m.inflight["inbox"] })
	if got := a.markQueries(); len(got) != 0 || chips() != 1 {
		t.Fatalf("marked %+v with %d chips in the log", got, chips())
	}
	log()
	p.settled()
	want := []opapi.ReadThreadQuery{{Through: pageID(6), UnlistedThrough: "dly_2"}}
	if got := a.markQueries(); !slices.Equal(got, want) || chips() != 2 || len(a.unreadListed()) != 0 {
		t.Fatalf("marks %+v, want %+v; %d chips, unread %v", got, want, chips(), a.unreadListed())
	}
}

// A dead letter can open a thread whose log is empty while the inbox lists no
// delivery. Nothing was shown then, and a mark that names nothing would read the
// whole thread.
func TestNoMarkWhenNothingWasShown(t *testing.T) {
	a := pageSeed(0, 0)
	a.inbox.Deliveries = nil
	a.inbox.DeadLetters = []opapi.DeadLetter{{DeliveryID: "dly_1", MessageID: "msg_gone", ThreadID: chatHark, Recipient: chatGrok, Sender: chatCodex, Class: "message", UpdatedAt: chatAt(7, 0)}}
	m, p := newPageModel(t, a, newClock())
	p.press("1")
	a.reset()
	p.press("enter")
	p.settled()
	if a.count("History") == 0 || m.CurrentThread != chatHark || !m.upToDate(chatHark) {
		t.Fatalf("the dead letter's thread did not open: on %s", m.CurrentThread)
	}
	if got := a.reads(); len(got) != 0 {
		t.Fatalf("marked %v read, want no mark", got)
	}
	a.arrive(chatHark, 1)
	p.send(reloadMsg{tags: []string{"inbox", threadPrefix + chatHark}})
	p.settled()
	if got := a.reads(); !slices.Equal(got, []string{chatHark}) {
		t.Fatalf("marked %v read once a message shows, want the thread once", got)
	}
}

// The mark of such an item is tried again when it fails, though the log has
// nothing new: once per reload or opening, never by itself.
func TestInboxMarkRetries(t *testing.T) {
	for _, messages := range []int{5, 0} {
		for _, again := range []string{"ctrl+l", "reopened"} {
			t.Run(fmt.Sprintf("%d messages, %s", messages, again), func(t *testing.T) {
				a := pageSeed(messages, 1)
				a.inbox.Deliveries = []opapi.InboxDelivery{{DeliveryID: "dly_1", MessageID: "msg_reaction", ThreadID: chatHark, Sender: chatCodex, Kind: "reaction", Priority: "wake", Section: "woke", State: "accepted", CreatedAt: chatAt(7, 0)}}
				clock := newClock()
				_, p := newPageModel(t, a, clock)
				marks := func() (n int) {
					for _, id := range a.reads() {
						if id == chatHark {
							n++
						}
					}
					return n
				}
				retry := func() {
					if again == "ctrl+l" {
						p.press("ctrl+l")
					} else {
						p.press("]")
						p.settled()
						p.press("[")
					}
					p.settled()
				}
				a.fail("ReadThread", &opclient.Error{Status: 503, Code: "busy", Message: "later"})
				p.press("1")
				a.reset()
				p.press("enter")
				p.settled()
				for want := 1; want <= 3; want++ {
					for range 3 { // a wake, a tick and the slow refresh ask for nothing
						p.send(chatWakeMsg{})
						clock.advance(time.Minute)
						p.send(tickMsg{})
						p.settled()
					}
					if n := marks(); n != want {
						t.Fatalf("%d marks after %d chances", n, want)
					}
					if want == 3 {
						a.fail("ReadThread", nil)
					}
					retry()
				}
				retry()
				if n := marks(); n != 4 {
					t.Fatalf("%d marks, want none after the one that worked", n)
				}
			})
		}
	}
}

// Another item opened while a mark is out is not covered by it.
func TestInboxOpenDuringAMark(t *testing.T) {
	a := pageSeed(5, 1)
	a.inbox.Deliveries = []opapi.InboxDelivery{{DeliveryID: "dly_1", MessageID: "msg_reaction", ThreadID: chatHark, Sender: chatCodex, Kind: "reaction", Priority: "wake", Section: "woke", State: "accepted", CreatedAt: chatAt(7, 0)}}
	_, p := newPageModel(t, a, newClock())
	p.press("1")
	a.reset()
	release := a.hold("ReadThread")
	p.press("enter")
	p.until("the first mark", func() bool { return len(a.reads()) == 1 })
	p.press("1")
	p.press("enter")
	p.idle()
	release()
	p.settled()
	if n := len(a.reads()); n != 2 {
		t.Fatalf("%d marks for two items", n)
	}
}

// What failed to load while the client was still connecting is loaded again
// once the tail is live, not at the next slow refresh. What loaded is not.
func TestFirstLiveRetriesFailedLoads(t *testing.T) {
	f := inboxSeed()
	live := make(chan struct{})
	f.tail = func(ctx context.Context, _ func(opclient.Batch) error, status func(string)) error {
		status("connecting")
		select {
		case <-live:
			status("live")
		case <-ctx.Done():
		}
		<-ctx.Done()
		return ctx.Err()
	}
	down := &opclient.Error{Status: 503, Code: "starting", Message: "later"}
	f.fail("Inbox", down)
	f.fail("Peers", down)
	m := newTestModel(t, f, newClock())
	p := newPump(t, m)
	p.run(m.Init())
	p.until("the failed first load", func() bool { return !m.firstLoading() })
	p.settled()
	if m.inboxKnown() || m.Conn != ConnConnecting {
		t.Fatalf("inbox known %v, conn %q", m.inboxKnown(), m.Conn)
	}
	f.fail("Inbox", nil)
	f.fail("Peers", nil)
	f.reset()
	close(live)
	p.until("live", func() bool { return m.Conn == ConnLive })
	p.settled()
	if !m.inboxKnown() || len(m.Data.Peers) == 0 || len(m.Data.Errs) != 0 {
		t.Fatalf("inbox known %v, %d peers, errors %v", m.inboxKnown(), len(m.Data.Peers), m.Data.Errs)
	}
	if !m.Data.MineKnown || !m.Data.OthersKnown {
		t.Error("the thread lists wait for the operator's id, which is known now")
	}
	if f.count("Inbox") != 1 || f.count("Peers") != 1 || f.count("Audit") != 0 || f.count("Counters") != 0 {
		t.Errorf("requests on going live: %v", f.counts())
	}
}

// A first load still out when the tail goes live can fail after that. It is run
// again once: a hub that keeps failing gets no more until the slow refresh.
func TestFirstLoadFailsAfterLive(t *testing.T) {
	for _, recovers := range []bool{true, false} {
		t.Run(fmt.Sprintf("recovers %v", recovers), func(t *testing.T) {
			f := inboxSeed()
			f.fail("Inbox", &opclient.Error{Status: 503, Code: "starting", Message: "later"})
			release := f.hold("Inbox")
			m := newTestModel(t, f, newClock())
			p := newPump(t, m)
			p.run(m.Init())
			p.until("live", func() bool { return m.Conn == ConnLive && len(m.first) == 1 && f.count("Inbox") == 1 })
			if recovers {
				f.fail("Inbox", nil) // the request that is out fails all the same
			}
			release()
			p.settled()
			if n := f.count("Inbox"); n != 2 || m.inboxKnown() != recovers || (m.toast.text == "") != recovers {
				t.Fatalf("%d inbox requests, known %v, toast %q", n, m.inboxKnown(), m.toast.text)
			}
		})
	}
}

// Another client of the operator acked dly_2 before this one's first event request, so
// the tail never announces it. Opening it from the inbox reads it all the same.
func TestOpenFromTheInboxReadsWhatNoEventAnnounced(t *testing.T) {
	a := pageSeed(5, 0)
	a.list("dly_1")
	m, p, _ := pageTail(t, a)
	a.reset()
	a.react(5)
	a.list("dly_2")
	p.run(m.startLoads([]string{"inbox"}, nil))
	p.settled()
	if left := a.unreadListed(); len(left) != 1 {
		t.Fatalf("before it is opened, unread: %v", left)
	}
	row := m.Data.Inbox.Deliveries[0]
	for _, s := range m.screens {
		if in, ok := s.(*inboxScreen); ok {
			p.run(in.open(inboxRow{dly: &row}, m))
		}
	}
	p.settled()
	if n := len(m.Data.Thread[chatHark].Messages[4].Reactions); n != 1 {
		t.Errorf("%d reactions on the message, want 1", n)
	}
	if left := a.unreadListed(); len(left) != 0 {
		t.Errorf("opened from the inbox, still unread: %v", left)
	}
}
