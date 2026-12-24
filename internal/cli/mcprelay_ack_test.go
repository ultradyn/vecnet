package cli_test

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/testhub"
)

// agyAgent plays an agy session on a real hub: every call goes through one
// opted-in relay.
type agyAgent struct {
	*openRelay
	id int
}

func startAgyAgent(t *testing.T, hubURL, secret string, args ...string) *agyAgent {
	t.Helper()
	u := profileUser(t, hubURL, secret)
	u.env["VECNET_MCP_CLIENT"] = "agy"
	a := &agyAgent{openRelay: openRelayRun(t, u, args...), id: 1}
	a.send(relayInit("2025-11-25"))
	waitLine(t, &a.out, regexp.MustCompile(`"id":1[,}]`), 10*time.Second)
	return a
}

func (a *agyAgent) call(name string, args map[string]any) relayReply {
	a.t.Helper()
	return a.reply(a.start(name, args))
}

func (a *agyAgent) start(name string, args map[string]any) int {
	a.t.Helper()
	a.id++
	a.send(relayCall(a.id, name, args))
	return a.id
}

func (a *agyAgent) reply(id int) relayReply {
	a.t.Helper()
	line := waitLine(a.t, &a.out, regexp.MustCompile(fmt.Sprintf(`"id":%d[,}]`, id)), 40*time.Second)
	return relayReplies(a.t, line)[0]
}

// wakes and quiet each make one vecnet_wait call. A quiet one is short: it
// can only pass too easily on a slow machine, never fail.
func (a *agyAgent) wakes() {
	a.t.Helper()
	a.waits(30, "message_available")
}

func (a *agyAgent) quiet() {
	a.t.Helper()
	a.waits(1, "timeout")
}

func (a *agyAgent) waits(seconds int, want string) {
	a.t.Helper()
	a.returns(a.wait(seconds), want)
}

// wait leaves a vecnet_wait running, and returns checks its answer.
func (a *agyAgent) wait(seconds int) int {
	a.t.Helper()
	return a.start("vecnet_wait", map[string]any{"timeout_seconds": seconds})
}

func (a *agyAgent) returns(id int, want string) {
	a.t.Helper()
	var got struct {
		Status string `json:"status"`
	}
	relayTool(a.t, a.reply(id), &got)
	if got.Status != want {
		a.t.Fatalf("vecnet_wait = %s, want %s", got.Status, want)
	}
}

// inbox reads one default page and returns the cursors of its deliveries.
func (a *agyAgent) inbox() []string {
	a.t.Helper()
	var page struct {
		Events []inboxEvent `json:"events"`
	}
	relayTool(a.t, a.call("vecnet_inbox", map[string]any{}), &page)
	var cursors []string
	for _, event := range page.Events {
		if event.Type == "delivery" {
			cursors = append(cursors, event.Cursor)
		}
	}
	return cursors
}

func (a *agyAgent) ack(cursor string) {
	a.t.Helper()
	relayTool(a.t, a.call("vecnet_ack", map[string]any{"cursor": cursor}), nil)
}

// wakeBurst sends n wake messages to peer.
func wakeBurst(t *testing.T, env *testhub.Env, peer string, n int) {
	t.Helper()
	sender, secret := env.NewPeer("session", "sender")
	env.SetLimits(sender, 1000, 1000)
	u := profileUser(t, env.URL, secret)
	for i := range n {
		u.send(peer, fmt.Sprintf("message %d", i), "--wake")
	}
}

func TestMCPRelayAgyAckAllEndsWakes(t *testing.T) {
	env := testhub.Start(t)
	peer, secret := env.NewPeer("session", "A")
	wakeBurst(t, env, peer, 5)
	a := startAgyAgent(t, env.URL, secret)
	a.wakes()
	inbox := a.inbox()
	if len(inbox) != 5 {
		t.Fatalf("inbox = %v", inbox)
	}
	a.ack(inbox[4])
	a.quiet()
	wakeBurst(t, env, peer, 1)
	a.wakes()
}

func TestMCPRelayAgyPartialAckStillWakes(t *testing.T) {
	env := testhub.Start(t)
	peer, secret := env.NewPeer("session", "A")
	wakeBurst(t, env, peer, 5)
	a := startAgyAgent(t, env.URL, secret)
	a.wakes()
	inbox := a.inbox()
	a.ack(inbox[1])
	a.wakes()
	if rest := a.inbox(); len(rest) != 3 {
		t.Fatalf("inbox after a partial ack = %v", rest)
	}
	a.ack(inbox[4])
	a.quiet()
}

// The agent reads and acks one default page of 50: the rest must wake it.
func TestMCPRelayAgyAckOfOnePageStillWakes(t *testing.T) {
	env := testhub.Start(t)
	peer, secret := env.NewPeer("session", "A")
	wakeBurst(t, env, peer, 60)
	a := startAgyAgent(t, env.URL, secret)
	a.wakes()
	page := a.inbox()
	if len(page) >= 60 {
		t.Fatalf("one page held the whole backlog of %d", len(page))
	}
	a.ack(page[len(page)-1])
	a.wakes()
	rest := a.inbox()
	if len(page)+len(rest) != 60 {
		t.Fatalf("pages of %d and %d, want 60 messages", len(page), len(rest))
	}
	a.ack(rest[len(rest)-1])
	a.quiet()
}

// The agent waits again before it acks, as the wait runs in the background:
// each message must still wake it once.
func TestMCPRelayAgyAckWhileWaiting(t *testing.T) {
	for _, first := range []string{"--wake", "--hold"} {
		t.Run(first, func(t *testing.T) {
			env := testhub.Start(t)
			peer, secret := env.NewPeer("session", "A")
			_, senderSecret := env.NewPeer("session", "sender")
			sender := profileUser(t, env.URL, senderSecret)
			a := startAgyAgent(t, env.URL, secret)
			for range 2 {
				sender.send(peer, "handled late", first)
				if first == "--wake" {
					a.wakes()
				}
				inbox := a.inbox()
				pending := a.wait(30)
				a.ack(inbox[len(inbox)-1])
				sender.send(peer, "arrives on the pending wait", "--wake")
				a.returns(pending, "message_available")
				a.quiet()
				inbox = a.inbox()
				if len(inbox) != 1 {
					t.Fatalf("inbox = %v", inbox)
				}
				a.ack(inbox[0])
				a.quiet()
			}
		})
	}
}

// The next message wakes the agent before it has acked the last one. The ack
// leaves that message unacked, but it was announced already.
func TestMCPRelayAgyAckAfterNextWake(t *testing.T) {
	env := testhub.Start(t)
	peer, secret := env.NewPeer("session", "A")
	wakeBurst(t, env, peer, 1)
	a := startAgyAgent(t, env.URL, secret)
	a.wakes()
	inbox := a.inbox()
	wakeBurst(t, env, peer, 1)
	a.wakes()
	a.ack(inbox[0])
	a.quiet()
	wakeBurst(t, env, peer, 1)
	a.wakes()
	if inbox = a.inbox(); len(inbox) != 2 {
		t.Fatalf("inbox = %v", inbox)
	}
	a.ack(inbox[1])
	a.quiet()
}

// An ack that failed moved nothing: a wake already announced, and still
// unacked, must not be announced again.
func TestMCPRelayAgyFailedAckKeepsPlace(t *testing.T) {
	env := testhub.Start(t)
	peer, secret := env.NewPeer("session", "A")
	wakeBurst(t, env, peer, 1)
	a := startAgyAgent(t, env.URL, secret)
	a.wakes()
	refused := a.call("vecnet_ack", map[string]any{"cursor": "e999.1"})
	if refused.Error != nil || !strings.Contains(string(refused.Result), `"isError":true`) {
		t.Fatalf("ack of a foreign epoch = %+v %s", refused.Error, refused.Result)
	}
	a.quiet()
	if invalid := a.call("vecnet_ack", map[string]any{"cursor": "nonsense"}); invalid.Error == nil {
		t.Fatalf("ack of nonsense = %s", invalid.Result)
	}
	a.quiet()
}

// The hub keeps one acked cursor per scope: only an ack in the wait's own
// scope says where the next wait can start.
func TestMCPRelayAgyAckScope(t *testing.T) {
	env := testhub.Start(t)
	principal, secret := env.NewPrincipal("principal")
	p1, _, err := env.Hub.AddPeer(context.Background(), "session", "P1", principal)
	if err != nil {
		t.Fatal(err)
	}
	wakeBurst(t, env, p1, 1)
	t.Run("other scope", func(t *testing.T) {
		a := startAgyAgent(t, env.URL, secret)
		a.wakes()
		inbox := a.inbox()
		relayTool(t, a.call("vecnet_ack", map[string]any{"cursor": inbox[0], "peer": p1}), nil)
		a.quiet() // the principal's own cursor did not move
	})
	wakeBurst(t, env, p1, 3)
	t.Run("bound", func(t *testing.T) {
		a := startAgyAgent(t, env.URL, secret, "--as", p1)
		a.wakes()
		inbox := a.inbox()
		if len(inbox) != 3 {
			t.Fatalf("inbox = %v", inbox)
		}
		a.ack(inbox[2]) // the relay adds the peer
		a.quiet()
	})
	t.Run("own peer named", func(t *testing.T) {
		peer, secret := env.NewPeer("session", "A")
		wakeBurst(t, env, peer, 3)
		a := startAgyAgent(t, env.URL, secret)
		a.wakes()
		relayTool(t, a.call("vecnet_ack", map[string]any{"cursor": a.inbox()[2], "peer": peer}), nil)
		a.quiet()
	})
}

// A stream opened before an ack may report a wake that the ack covered, so
// that wake must not set the relay's place. If the ack did not cover it, the
// next stream shows it again, and it must not count twice.
func TestMCPRelayAgyAckDuringWait(t *testing.T) {
	acked := make(chan struct{})
	h := agyFake(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush()
		select {
		case <-acked:
			agySSE(w, "e1.6", "delivery", agyDelivery("e1.6", "wake"))
		case <-r.Context().Done():
			return
		}
		select {
		case <-r.Context().Done():
		case <-time.After(500 * time.Millisecond): // only a stream that passes over e1.6 gets here
			agySSE(w, "e1.7", "delivery", agyDelivery("e1.7", "wake"))
			<-r.Context().Done()
		}
	})
	u := profileUser(t, h.URL, "relay-test-secret")
	u.env["VECNET_MCP_CLIENT"] = "agy"
	s := openRelayRun(t, u)
	s.send(relayCall(1, "vecnet_wait", map[string]any{}))
	h.waitRequest(regexp.MustCompile(`GET /v1/events`), 10*time.Second)
	s.send(relayCall(2, "vecnet_ack", map[string]any{"cursor": "e1.5"}))
	waitLine(t, &s.out, regexp.MustCompile(`"id":2[,}]`), 10*time.Second)
	close(acked)
	waitLine(t, &s.out, regexp.MustCompile(`"id":1[,}]`), 10*time.Second)
	for id := 3; id <= 4; id++ {
		s.send(relayCall(id, "vecnet_wait", map[string]any{}))
		waitLine(t, &s.out, regexp.MustCompile(fmt.Sprintf(`"id":%d[,}]`, id)), 10*time.Second)
	}
	var streams []string
	for _, request := range h.seen() {
		if strings.HasPrefix(request, "GET /v1/events") {
			streams = append(streams, request)
		}
	}
	// The third stream continues after e1.7, which only the second one can
	// have returned.
	want := []string{"GET /v1/events", "GET /v1/events", "GET /v1/events?after=e1.7"}
	if !slices.Equal(streams, want) {
		t.Fatalf("streams = %q, want %q", streams, want)
	}
}
