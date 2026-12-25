package tui

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/opapi"
)

// idleSeed has a time-dependent text of every kind on every tab, with ages from
// seconds to days either side of now.
func idleSeed() *chatAPI {
	a := chatSeed()
	in := inboxSeed().inbox
	in.Me = a.inbox.Me
	a.inbox = in
	at := func(d time.Duration) string { return envelope.FormatTime(fixedNow.Add(d)) }
	ptr := func(d time.Duration) *string { s := at(d); return &s }
	spans := []time.Duration{5 * time.Second, 95 * time.Second, 47 * time.Minute, 59*time.Minute + 30*time.Second, 23*time.Hour + 58*time.Minute, 47*time.Hour + 59*time.Minute, 9 * 24 * time.Hour}
	for i, d := range spans {
		a.threads.Threads = append(a.threads.Threads, mineRow(fmt.Sprintf("thr_idle%d", i), fmt.Sprintf("idle %d", i), []string{chatOp, chatDot}, at(-d-400*time.Millisecond), 1))
	}
	for i := range a.threads.Threads[:2] {
		a.threads.Threads[i].LastMessageAt = at(-time.Duration(i+1) * 30 * time.Minute)
	}
	for i := range a.peers {
		a.peers[i].Peer.LastSeen = ptr(-spans[i%len(spans)])
	}
	a.health.Blocked = []opapi.BlockedThread{
		{DeliveryID: "dly_b1", ThreadID: chatHark, Recipient: chatGrok, Attempt: 2, Waiting: 1, NextAttemptAt: ptr(3*time.Minute + 10*time.Second)},
		{DeliveryID: "dly_b2", ThreadID: chatOther, Recipient: chatDot, Attempt: 2, Waiting: 1, NextAttemptAt: ptr(-time.Minute)},
	}
	for i, d := range spans {
		a.subs = append(a.subs, opapi.Subscription{SubID: fmt.Sprintf("sub_%d", i), PeerID: chatDot, Health: opapi.HealthPausedAuth, ExpiresAt: ptr(d)})
	}
	last := &a.byID[chatHark].messages[6]
	last.Attachments = []envelope.Attachment{{BlobID: "blo_00000000000000000000000001", SHA256: strings.Repeat("a", 64), Name: "soon.txt", Size: 3, MediaType: "text/plain", RetentionClass: "1h", ExpiresAt: ptr(41 * time.Minute)}}
	n := movingNotice()
	n.ExpiresAt = at(30 * time.Hour)
	a.setNotices(n)
	return a
}

func idleTab(p *pump, name string) {
	switch name {
	case "prefs":
		submit(p, "prefs")
	case "help":
		p.press("?")
	default:
		p.press(fmt.Sprint(slices.Index(tabNames, name) + 1))
	}
	p.settled()
}

// A tick redraws only when a text on screen changes with the time, and then it
// always does: whatever the clock reads, the frame is the one a full redraw
// gives.
func TestTickRedrawsOnlyWhatTimeChanges(t *testing.T) {
	for _, name := range append(slices.Clone(tabNames), "prefs", "help") {
		for _, size := range [][2]int{{80, 24}, {140, 42}} {
			t.Run(fmt.Sprintf("%s %dx%d", name, size[0], size[1]), func(t *testing.T) {
				a := idleSeed()
				a.prefs = prefsSample(t)
				clock := newClock()
				m, p := chatModel(t, a, clock)
				idleTab(p, name)
				p.send(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
				m.View()
				rnd := rand.New(rand.NewPCG(1, uint64(size[0])))
				kept := 0
				for i := range 150 {
					step := time.Second + time.Duration(rnd.Int64N(int64(3*time.Millisecond)))
					if i > 50 { // on through the hours and days
						step = time.Duration(rnd.Int64N(int64(8 * time.Minute)))
					}
					if i%50 == 25 { // the client's clock is set back
						step = -time.Hour - 20*time.Minute
					}
					clock.advance(step)
					m.Update(tickMsg{}) // the loads it asks for are not run
					before := m.drawn
					got := m.View().Content
					if m.drawn == before {
						kept++
					}
					want := m.render()
					if got != want {
						t.Fatalf("step %d, at %s, redrawn %v: stale frame\n%s\nwant\n%s", i, clock.Now().Format(time.RFC3339Nano), m.drawn != before, got, want)
					}
				}
				if size[0] == 80 && name != "inbox" && kept == 0 {
					t.Error("every tick redrew the frame")
				}
			})
		}
	}
}

// With nothing on screen that the time changes, a tick draws nothing. What a
// tick or any other message does change shows at once.
func TestIdleTickDrawsNothing(t *testing.T) {
	a := chatSeed()
	clock := newClock()
	m, p := chatModel(t, a, clock)
	for i, name := range tabNames {
		p.press(fmt.Sprint(i + 1))
		p.settled()
		p.send(tea.WindowSizeMsg{Width: 80, Height: 24})
		if name == "chat" { // its open approval counts down by the minute
			p.press("]")
			p.settled()
		}
		first, before := m.View().Content, m.drawn
		for range 50 {
			clock.advance(time.Second)
			m.Update(tickMsg{})
			if got := m.View().Content; got != first {
				t.Fatalf("the idle %s tab changed:\n%s\nwas\n%s", name, got, first)
			}
		}
		if m.drawn != before {
			t.Errorf("the idle %s tab was drawn %d times in 50 ticks", name, m.drawn-before)
		}
	}
	idle := func() string {
		clock.advance(time.Second)
		m.Update(tickMsg{})
		return m.View().Content
	}
	quiet := idle()
	m.Update(toastMsgFor(m, "saved it"))
	if got := idle(); !strings.Contains(got, "saved it") {
		t.Fatalf("no toast:\n%s", got)
	}
	clock.advance(toastGood)
	if got := idle(); got != quiet {
		t.Fatalf("the toast outlived its time:\n%s", got)
	}
	// An upload's progress moves without a message.
	p.press("2")
	p.settled()
	var read atomic.Int64
	d := chatOf(m).draft(m.CurrentThread)
	d.atts = []chatAtt{{id: 1, name: "big.bin", size: 100, read: &read, cancel: func() {}}}
	p.send(chatWakeMsg{})
	for _, n := range []int64{10, 60} {
		read.Store(n)
		if got := idle(); !strings.Contains(got, fmt.Sprintf("%d%%", n)) {
			t.Fatalf("no progress of %d%%:\n%s", n, got)
		}
	}
}

// toastMsgFor raises a toast as a key or a command would, then gives the model
// the message that carried it.
func toastMsgFor(m *Model, text string) tea.Msg {
	m.Toast(text, false)
	return chatWakeMsg{}
}

// The first load's line counts seconds, which no message brings.
func TestFirstLoadCountsSeconds(t *testing.T) {
	a := chatSeed()
	release := a.hold("Audit")
	defer release()
	clock := newClock()
	m := newTestModel(t, a, clock)
	p := newPump(t, m)
	p.run(m.Init())
	p.until("the other loads", func() bool { return len(m.first) == 1 })
	p.send(tea.WindowSizeMsg{Width: 80, Height: 24})
	for i := range 5 {
		want := "connecting to "
		if i >= 2 {
			want = fmt.Sprintf("waiting on audit (%ds)", i)
		}
		if got := m.View().Content; !strings.Contains(got, want) {
			t.Fatalf("after %d s no %q:\n%s", i, want, got)
		}
		clock.advance(time.Second)
		m.Update(tickMsg{})
	}
}
