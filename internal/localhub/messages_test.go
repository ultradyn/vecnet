//go:build linux

package localhub_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/ids"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localhub"
	"github.com/XertroV/vecnet/internal/testhub"
)

// pair is two idle Claude sessions: a in process 100 and b in process 200.
type pair struct {
	t    *testing.T
	e    *testhub.LocalEnv
	a, b localhub.Caller
	keys int
}

func two(t *testing.T) *pair {
	t.Helper()
	p := &pair{t: t, e: testhub.StartLocal(t)}
	p.a, p.b = p.session(100, idA), p.session(200, idB)
	return p
}

// session starts an idle Claude session in process pid.
func (p *pair) session(pid int, id string) localhub.Caller {
	p.t.Helper()
	p.e.Proc(pid, 1, "claude")
	p.e.ClaudeRow(pid, id, "idle")
	p.e.Hook(pid, start(id))
	return callerOf(p.t, p.e, pid)
}

func addressOf(c localhub.Caller) string { return localapi.Address(c.Client, c.SessionID) }

// try sends under a key of its own.
func (p *pair) try(from localhub.Caller, to, text string) (localapi.SendResponse, error) {
	p.keys++
	return p.e.Service.Send(ctx, from, localapi.SendRequest{To: to, Text: text, Key: fmt.Sprintf("key-%d", p.keys)})
}

func (p *pair) sent(from localhub.Caller, to, text string) localapi.SendResponse {
	p.t.Helper()
	r, err := p.try(from, to, text)
	must(p.t, err)
	return r
}

// send starts a thread and returns its message.
func (p *pair) send(from, to localhub.Caller, text string) string {
	p.t.Helper()
	return p.sent(from, addressOf(to), text).MessageID
}

func (p *pair) tryReply(from localhub.Caller, id, text string) (localapi.SendResponse, error) {
	p.keys++
	return p.e.Service.Reply(ctx, from, localapi.ReplyRequest{MessageID: id, Text: text, Key: fmt.Sprintf("key-%d", p.keys)})
}

func (p *pair) reply(from localhub.Caller, id, text string) localapi.SendResponse {
	p.t.Helper()
	r, err := p.tryReply(from, id, text)
	must(p.t, err)
	return r
}

func (p *pair) hook(event string, pid int) localapi.HookResponse {
	p.t.Helper()
	return p.e.Hook(pid, claude(event, callerOf(p.t, p.e, pid).SessionID))
}

func (p *pair) prompt(pid int) localapi.HookResponse { p.t.Helper(); return p.hook("prompt", pid) }
func (p *pair) tool(pid int) localapi.HookResponse   { p.t.Helper(); return p.hook("tool", pid) }

func (p *pair) inbox(c localhub.Caller) localapi.Inbox {
	p.t.Helper()
	box, err := p.e.Service.Inbox(ctx, c)
	must(p.t, err)
	return box
}

func (p *pair) thread(c localhub.Caller, id, after string) localapi.Thread {
	p.t.Helper()
	th, err := p.e.Service.Thread(ctx, c, id, after)
	must(p.t, err)
	return th
}

func (p *pair) log(limit int) []localapi.Message {
	p.t.Helper()
	all, err := p.e.Service.Log(ctx, limit)
	must(p.t, err)
	return all
}

// shown reports the first messages of a hook's answer or an inbox, each in full
// or not, and all notices.
func (p *pair) shown(answer any, full ...bool) error {
	var r localapi.ShownRequest
	var messages []localapi.Message
	switch a := answer.(type) {
	case localapi.HookResponse:
		r, messages = localapi.ShownRequest{Peer: a.Peer, Lease: a.Lease}, a.Messages
		for _, n := range a.Notices {
			r.Notices = append(r.Notices, n.ID)
		}
	case localapi.Inbox:
		r, messages = localapi.ShownRequest{Peer: a.Peer, Lease: a.Lease}, a.Messages
	}
	for i, f := range full {
		r.Items = append(r.Items, localapi.ShownItem{DeliveryID: messages[i].DeliveryID, Full: f})
	}
	return p.e.Service.Shown(ctx, r)
}

func (p *pair) acked(c localhub.Caller) int64 {
	p.t.Helper()
	at, _, err := p.e.Hub.Log.Acked(ctx, c.Peer, "*")
	must(p.t, err)
	return at.Seq
}

func (p *pair) seqOf(id string) int64 {
	p.t.Helper()
	return int64(p.e.Count(`SELECT event_seq FROM deliveries WHERE msg_id = ?`, id))
}

// statuses is what c sees of the messages in their threads.
func (p *pair) statuses(c localhub.Caller, ids ...string) string {
	p.t.Helper()
	var all []string
	for _, id := range ids {
		for _, m := range p.thread(c, id, "").Messages {
			if m.MessageID == id {
				all = append(all, m.Status)
			}
		}
	}
	return strings.Join(all, " ")
}

func texts(messages []localapi.Message) string {
	var all []string
	for _, m := range messages {
		all = append(all, m.Text)
	}
	return strings.Join(all, "|")
}

// refused checks the refusal err and returns its details.
func refused(t *testing.T, err error, status int, code string) map[string]any {
	t.Helper()
	var e *hub.APIError
	if !errors.As(err, &e) || e.Status != status || e.Code != code {
		t.Errorf("%v, want %d %s", err, status, code)
		return nil
	}
	return e.Details
}

func TestConversation(t *testing.T) {
	p := two(t)
	nameA, nameB := p.prompt(100).Name, p.prompt(200).Name
	first := localapi.SendRequest{To: idB[:8], Text: "Can you\ncheck?", Key: "once"}
	sent, err := p.e.Service.Send(ctx, p.a, first)
	must(t, err)
	want := localapi.SendResponse{
		API: 1, MessageID: sent.MessageID, ThreadID: sent.ThreadID,
		To: "claude:" + idB, ToName: nameB, Stored: true, Next: "waiting for its next prompt",
	}
	if sent != want || !ids.Is(ids.Msg, sent.MessageID) || !ids.Is(ids.Thr, sent.ThreadID) {
		t.Errorf("sent  %+v\nwant  %+v", sent, want)
	}
	if again, err := p.e.Service.Send(ctx, p.a, first); err != nil || again != sent {
		t.Errorf("the same key: %+v, %v; want %+v", again, err, sent)
	}
	if n := p.e.Count(`SELECT count(*) FROM messages`); n != 1 {
		t.Errorf("%d messages, want 1", n)
	}

	r := p.prompt(200)
	if len(r.Messages) != 1 || r.More != 0 {
		t.Fatalf("%+v", r)
	}
	message := localapi.Message{
		MessageID: sent.MessageID, ThreadID: sent.ThreadID, From: "claude:" + idA, FromName: nameA, To: "claude:" + idB,
		SentAt: r.Messages[0].SentAt, DeliveryID: r.Messages[0].DeliveryID, Text: "Can you\ncheck?", Status: "waiting",
	}
	if r.Messages[0] != message || !ids.Is(ids.Dly, message.DeliveryID) {
		t.Errorf("shown %+v\nwant  %+v", r.Messages, message)
	}

	back := p.reply(p.b, sent.MessageID, "Done.")
	if back.ThreadID != sent.ThreadID || back.To != "claude:"+idA || back.ToName != nameA || !back.Stored {
		t.Errorf("the reply: %+v", back)
	}
	for id, depth := range map[string]int{sent.MessageID: 0, back.MessageID: 1} {
		if n := p.e.Count(`SELECT json_extract(body, '$.loop.depth') FROM messages WHERE msg_id = ?`, id); n != depth {
			t.Errorf("%s has depth %d, want %d", id, n, depth)
		}
	}

	log := p.log(0)
	if texts(log) != "Can you\ncheck?|Done." || log[1].InReplyTo == nil || *log[1].InReplyTo != sent.MessageID {
		t.Errorf("log: %+v", log)
	}
	for _, m := range log {
		if m.DeliveryID != "" {
			t.Errorf("the log has delivery %s", m.DeliveryID)
		}
	}
	for _, id := range []string{sent.MessageID, sent.ThreadID} {
		th := p.thread(p.a, id, "")
		if th.API != 1 || th.ThreadID != sent.ThreadID || th.NextAfter != nil || texts(th.Messages) != "Can you\ncheck?|Done." {
			t.Fatalf("thread by %s: %+v", id, th)
		}
		if th.Messages[0].DeliveryID != "" || th.Messages[1].DeliveryID == "" {
			t.Errorf("deliveries %q and %q; want only that of the message to the reader", th.Messages[0].DeliveryID, th.Messages[1].DeliveryID)
		}
	}
}

func TestCutMessageHoldsTheCursor(t *testing.T) {
	p := two(t)
	long, short := p.send(p.a, p.b, strings.Repeat("x", 6000)), p.send(p.a, p.b, "second")
	r := p.prompt(200)
	if len(r.Messages) != 2 || !r.Messages[0].Truncated || len(r.Messages[0].Text) != 4096 || r.Messages[1].Text != "second" {
		t.Fatalf("%+v", r)
	}
	must(t, p.shown(r, false, true)) // the first was cut, the second shown in full
	if p.acked(p.b) >= p.seqOf(long) {
		t.Fatal("the cursor passed a message nobody saw in full")
	}
	if again := p.prompt(200); len(again.Messages) != 0 {
		t.Fatal("shown messages must not repeat", again)
	}
	must(t, p.shown(r, false, true)) // repeated
	if s := p.statuses(p.a, long, short); s != "cut shown" {
		t.Fatal(s)
	}
	box := p.inbox(p.b)
	if len(box.Messages) != 1 || len(box.Messages[0].Text) != 6000 || box.Messages[0].Truncated || box.Messages[0].Status != "cut" {
		t.Fatal(box)
	}
	must(t, p.shown(box, true))
	if p.acked(p.b) < p.seqOf(short) || len(p.inbox(p.b).Messages) != 0 {
		t.Fatal("reading it in full must release the cursor")
	}
	must(t, p.shown(r, false, false)) // late, or repeated
	if s := p.statuses(p.a, long, short); s != "shown shown" {
		t.Errorf("%s; what was shown in full stays so", s)
	}
}

// The inbox has cut and waiting messages in one order, and the oldest of them
// holds the cursor.
func TestCutBesideWaiting(t *testing.T) {
	p := two(t)
	first := p.send(p.a, p.b, "first")
	p.send(p.a, p.b, "second")
	p.send(p.a, p.b, "third")
	must(t, p.shown(p.prompt(200), false, true)) // the third did not fit
	if got, want := p.acked(p.b), p.seqOf(first)-1; got != want {
		t.Errorf("with one cut and one waiting message the cursor is at %d, want %d", got, want)
	}
	box := p.inbox(p.b)
	if texts(box.Messages) != "first|third" || box.Messages[0].Status != "cut" || box.Messages[1].Status != "waiting" {
		t.Fatalf("%+v", box)
	}
	box.Messages = box.Messages[1:]
	must(t, p.shown(box, false)) // now both are cut
	if got, want := p.acked(p.b), p.seqOf(first)-1; got != want {
		t.Errorf("with two cut messages the cursor is at %d, want %d", got, want)
	}
}

func TestParallelHooksShowOnce(t *testing.T) {
	p := two(t)
	p.send(p.a, p.b, "one")
	first, second := p.prompt(200), p.tool(200)
	if len(first.Messages) != 1 || first.Lease == "" || len(second.Messages) != 0 || second.Lease != "" || second.More != 0 {
		t.Fatal(first, second)
	}
	p.e.Clock.Advance(2*time.Second + time.Millisecond) // the first hook died before writing
	third := p.tool(200)
	if len(third.Messages) != 1 {
		t.Fatal("an unshown message must come again")
	}
	must(t, p.shown(first, true)) // it was only late
	if s := p.statuses(p.a, first.Messages[0].MessageID); s != "shown" {
		t.Errorf("%s; an expired lease still counts, because the text was shown", s)
	}
	p.send(p.a, p.b, "two")
	if r := p.tool(200); len(r.Messages) != 0 {
		t.Error("the late report ended the lease of another run")
	}
	must(t, p.shown(third, true))

	var wg sync.WaitGroup
	var shown atomic.Int32
	for i := range 20 {
		wg.Go(func() {
			r, err := p.e.Service.Hook(ctx, 200, claude([]string{"prompt", "tool"}[i%2], idB))
			if err != nil {
				t.Error(err)
			}
			if len(r.Messages) > 0 {
				shown.Add(1)
				if err := p.shown(r, true); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Wait()
	if n := shown.Load(); n != 1 {
		t.Errorf("%d of 20 hooks at the same time showed the message, want 1", n)
	}
}

func TestNextAfterSend(t *testing.T) {
	p := two(t)
	for _, c := range []struct{ status, next string }{
		{"busy", "arriving between steps"},
		{"waiting", "waiting for its user"},
		{"idle", "waiting for its next prompt"},
		{"", "not running"},
	} {
		if c.status == "" {
			p.e.Kill(200)
		} else {
			p.e.ClaudeRow(200, idB, c.status)
		}
		if r := p.sent(p.a, "claude:"+idB, "x"); r.Next != c.next {
			t.Errorf("status %q: %s, want %s", c.status, r.Next, c.next)
		}
	}
}

func TestHeldMessagesAreShown(t *testing.T) {
	p := two(t)
	held, err := p.e.Service.Send(ctx, p.a, localapi.SendRequest{To: "claude:" + idB, Text: "held", Hold: true, Key: "k"})
	must(t, err)
	p.send(p.a, p.b, "not held")
	if held.Next != "waiting for its next prompt" {
		t.Error(held.Next)
	}
	r := p.prompt(200)
	if texts(r.Messages) != "held|not held" || !r.Messages[0].Hold || r.Messages[1].Hold {
		t.Errorf("%+v", r.Messages)
	}
	back, err := p.e.Service.Reply(ctx, p.b, localapi.ReplyRequest{MessageID: held.MessageID, Text: "back", Hold: true, Key: "k"})
	must(t, err)
	if got := p.prompt(100).Messages; len(got) != 1 || got[0].MessageID != back.MessageID || !got[0].Hold {
		t.Errorf("the held reply: %+v", got)
	}
}

func TestStoppedSessionKeepsMail(t *testing.T) {
	p := two(t)
	p.e.Kill(200)
	must(t, p.e.Service.EndGone(ctx))
	p.send(p.a, p.b, "for later")
	p.e.Clock.Advance(29 * 24 * time.Hour)
	must(t, p.e.Hub.PruneLocal(ctx))
	p.e.Proc(201, 1, "claude")
	if r := p.e.Hook(201, source("resume", idB)); r.Peer != p.b.Peer || len(r.Messages) != 0 {
		t.Errorf("the resume: %+v", r)
	}
	if r := p.prompt(201); texts(r.Messages) != "for later" {
		t.Errorf("the first prompt: %+v", r)
	}
}

func TestOldIDStillReaches(t *testing.T) {
	p := two(t)
	p.e.Hook(200, source("clear", idC))
	r := p.sent(p.a, "claude:"+idB, "to the old id")
	if r.To != "claude:"+idC || r.ToName != p.prompt(200).Name {
		t.Errorf("sent to %s (%s), want the id that the session has now", r.To, r.ToName)
	}
	p.e.Clock.Advance(3 * time.Second)
	got := p.prompt(200)
	if got.Address != "claude:"+idC || texts(got.Messages) != "to the old id" || got.Messages[0].To != "claude:"+idC {
		t.Errorf("%+v", got)
	}
	// The other way round: a reply finds the session under the id it has now.
	p.e.Hook(100, source("clear", idD1))
	if back := p.reply(p.b, r.MessageID, "back"); back.To != "claude:"+idD1 {
		t.Errorf("replied to %s, want claude:%s", back.To, idD1)
	}
	if m := p.thread(p.b, r.MessageID, "").Messages[0]; m.From != "claude:"+idD1 {
		t.Errorf("from %s, want claude:%s", m.From, idD1)
	}
	// Another process resumes the old id while the session runs on. It is another
	// session, and the answer says so.
	p.e.Proc(300, 1, "claude")
	third := p.e.Hook(300, source("resume", idB))
	if r := p.sent(p.a, "claude:"+idB, "x"); r.To != "claude:"+idB || r.ToName != third.Name || r.ToName == got.Name {
		t.Errorf("sent to %s (%s), want %s (%s)", r.To, r.ToName, third.Address, third.Name)
	}
}

func TestSessionStartShowsNothing(t *testing.T) {
	p := two(t)
	about := p.send(p.b, p.a, "did not wake it")
	p.send(p.a, p.b, "mail")
	p.notice(p.b, about)
	for _, r := range []localapi.HookRequest{source("resume", idB), source("compact", idB), claude("stop", idB)} {
		var got localapi.HookResponse
		if p.e.Wrote(func() { got = p.e.Hook(200, r) }) {
			t.Errorf("%s wrote to the database", r.Event)
		}
		if !got.Registered || len(got.Messages)+len(got.Notices)+got.More != 0 || got.Lease != "" {
			t.Errorf("%s: %+v", r.Event, got)
		}
	}
	var got localapi.HookResponse
	if p.e.Wrote(func() { got = p.prompt(200) }) {
		t.Error("a prompt wrote to the database before anything was shown")
	}
	if len(got.Messages) != 1 || len(got.Notices) != 1 {
		t.Errorf("the prompt after them: %+v", got)
	}
}

func TestAgyStop(t *testing.T) {
	p := two(t)
	c := agySession(p.e, 300, idC)
	want := func(when string, r localapi.HookRequest, messages string, notices int) (got localapi.HookResponse) {
		t.Helper()
		wrote := p.e.Wrote(func() { got = p.e.Hook(300, r) })
		if wrote || !got.Registered || texts(got.Messages) != messages || len(got.Notices) != notices || got.More != 0 ||
			(got.Lease == "") != (messages == "") {
			t.Fatalf("%s: %+v, wrote %t; want the messages %q and %d notices", when, got, wrote, messages, notices)
		}
		return got
	}
	p.notice(c, p.send(p.a, p.b, "did not wake it"))
	want("a notice alone", agyStop(idC), "", 0)
	p.send(p.a, c, "one")
	for _, reason := range []string{"USER_CANCELED", "ERROR", "MAX_INVOCATIONS", "MAX_FORCED_INVOCATIONS", "MAX_TOKEN_BUDGET_EXCEEDED", ""} {
		r := agyStop(idC)
		r.Termination = reason
		want("after "+reason, r, "", 0)
	}
	must(t, p.shown(want("the normal end", agyStop(idC), "one", 1), true))
	want("after the report", agyStop(idC), "", 0)

	// From now on no report arrives. The turn that a message continues must end.
	late := func(event string) localapi.HookRequest {
		p.e.Clock.Advance(2 * time.Second)
		r := agyStop(idC)
		r.Event, r.Continuation = event, event == "stop"
		return r
	}
	p.send(p.a, c, "two")
	want("without a report", late("stop"), "two", 0)
	want("the same message", late("stop"), "", 0)
	p.send(p.a, c, "three")
	want("a new one", late("stop"), "three", 0)
	want("both once more", late("stop"), "", 0)
	want("the next turn", late("prompt"), "two|three", 0)
	want("its end", late("stop"), "two|three", 0)
}

// A stop hook gets more than it has room to show. What it did not report comes
// with the next hooks of the turn, also at its next end.
func TestAgyStopLeavesTheRest(t *testing.T) {
	p := two(t)
	c := agySession(p.e, 300, idC)
	run := func(event, messages string) localapi.HookResponse {
		t.Helper()
		r := agyStop(idC)
		r.Event = event
		got := p.e.Hook(300, r)
		if texts(got.Messages) != messages {
			t.Fatalf("%s: %+v, want the messages %q", event, got, messages)
		}
		return got
	}
	for i := range 5 {
		p.send(p.a, c, fmt.Sprint(i))
	}
	must(t, p.shown(run("stop", "0|1|2|3|4"), true))
	must(t, p.shown(run("tool", "1|2|3|4"), true))
	must(t, p.shown(run("stop", "2|3|4"))) // its client had gone
	must(t, p.shown(run("stop", "2|3|4"), true))

	// Without a report all of it may have been shown. That of a run which did not
	// get it says nothing about it.
	run("stop", "3|4")
	p.e.Clock.Advance(2 * time.Second)
	p.send(p.a, c, "5")
	must(t, p.shown(run("stop", "5"), true))
	run("stop", "")
	must(t, p.shown(run("tool", "3|4"), true))
	must(t, p.shown(run("stop", "4"), true))
	run("stop", "")
	if n := p.e.Count(`SELECT count(*) FROM deliveries WHERE state IN ('queued', 'pushed')`); n != 0 {
		t.Errorf("%d messages still wait", n)
	}

	// A report that comes after another run took the lease frees nothing.
	p.send(p.a, c, "6")
	p.send(p.a, c, "7")
	late := run("stop", "6|7")
	p.e.Clock.Advance(2 * time.Second)
	p.send(p.a, c, "8")
	run("stop", "8")
	must(t, p.shown(late, true))
	p.e.Clock.Advance(2 * time.Second)
	run("stop", "")
}

func TestReceiptReachesTheSender(t *testing.T) {
	p := two(t)
	p.send(p.a, p.b, "one")
	receipts := func(when string, want int) {
		t.Helper()
		if n := p.e.Count(`SELECT count(*) FROM events WHERE owner = ? AND type = 'receipt'
			AND json_extract(data, '$.state') = 'accepted'`, p.a.Peer); n != want {
			t.Errorf("%s: %d receipts, want %d", when, n, want)
		}
	}
	r := p.prompt(200)
	receipts("before", 0)
	told := p.e.Hub.Log.Wait(t.Context(), []string{p.a.Peer})
	for range 2 {
		must(t, p.shown(r, true))
		receipts("after", 1)
	}
	select {
	case <-told:
	default:
		t.Error("nothing told those who wait on the sender's log")
	}
}

func TestOthersSeeNothing(t *testing.T) {
	p := two(t)
	c := p.session(300, idC)
	sent := p.sent(p.a, "claude:"+idB, "secret")
	p.send(p.a, c, "mine")
	nowhere := ids.New(ids.Msg)
	_, unknown := p.tryReply(c, nowhere, "x")
	for _, id := range []string{sent.ThreadID, sent.MessageID, nowhere, ids.New(ids.Thr), "", "x"} {
		_, err := p.e.Service.Thread(ctx, c, id, "")
		_, replyErr := p.tryReply(c, id, "x")
		for _, err := range []error{err, replyErr} {
			refused(t, err, 404, "not_found")
			if !reflect.DeepEqual(err, unknown) {
				t.Errorf("%q: %#v tells more than %#v", id, err, unknown)
			}
		}
	}

	notice := p.notice(c, sent.MessageID)
	others, mine := p.prompt(200).Messages[0], p.prompt(300)
	err := p.e.Service.Shown(ctx, localapi.ShownRequest{Peer: c.Peer, Lease: mine.Lease, Notices: []int64{notice}, Items: []localapi.ShownItem{
		{DeliveryID: mine.Messages[0].DeliveryID, Full: true}, {DeliveryID: others.DeliveryID, Full: true},
	}})
	refused(t, err, 403, "not_your_peer")
	if n := p.e.Count(`SELECT (SELECT count(*) FROM local_shown) + (SELECT count(*) FROM acks)
		+ (SELECT count(*) FROM deliveries WHERE state <> 'queued')`); n != 0 {
		t.Errorf("%d rows after the refusal", n)
	}
	if n := p.e.Count(`SELECT count(*) FROM local_notices`); n != 1 {
		t.Error("the refused report deleted a notice")
	}
	if n := p.e.Count(`SELECT count(*) FROM messages`); n != 2 {
		t.Errorf("%d messages, want 2", n)
	}
}

func TestSubCallers(t *testing.T) {
	p := two(t)
	p.e.Proc(300, 1, "claude", "claude", "--agent-id", "t", "--parent-session-id", idA)
	p.e.Proc(400, 1, "agy")
	p.e.AgyLock(400, idC)
	p.e.Hook(400, agy("prompt", idC))
	subagent, err := p.e.Service.Caller(ctx, 400, localapi.CallerAgyMCP(idC, "a-subagent"))
	must(t, err)
	for _, c := range []struct {
		sub   localhub.Caller
		main  string
		shows func() localapi.HookResponse
	}{
		{callerOf(t, p.e, 300), "claude:" + idA, func() localapi.HookResponse { return p.prompt(100) }},
		{subagent, "agy:" + idC, func() localapi.HookResponse { return p.e.Hook(400, agy("prompt", idC)) }},
	} {
		sent := p.sent(p.b, c.main, "to the main session")
		if p.e.Wrote(func() {
			_, err := p.e.Service.Inbox(ctx, c.sub)
			refused(t, err, 403, "not_main_session")
		}) {
			t.Errorf("%s: a refused inbox wrote to the database", c.main)
		}
		if r := c.shows(); texts(r.Messages) != "to the main session" { // nor does it hold the lease
			t.Errorf("%s: %+v", c.main, r)
		}
		if th := p.thread(c.sub, sent.MessageID, ""); len(th.Messages) != 1 {
			t.Errorf("%s: thread %+v", c.main, th)
		}
		p.reply(c.sub, sent.MessageID, "a reply")
		p.sent(c.sub, "claude:"+idB, "a new one")
		log := p.log(2)
		if texts(log) != "a reply|a new one" || log[0].From != c.main || log[1].From != c.main {
			t.Errorf("%s: %+v", c.main, log)
		}
		if w, err := p.e.Service.Whoami(ctx, c.sub); err != nil || w.Address != c.main {
			t.Errorf("%s: whoami %+v, %v", c.main, w, err)
		}
	}
}

func TestInboxHoldsTheLease(t *testing.T) {
	p := two(t)
	if box := p.inbox(p.b); box.API != 1 || box.Peer != p.b.Peer || box.Lease != "" {
		t.Errorf("an empty inbox: %+v", box)
	}
	p.send(p.a, p.b, "one")
	box := p.inbox(p.b) // the empty one kept no lease
	if texts(box.Messages) != "one" || box.Lease == "" || box.Messages[0].Status != "waiting" {
		t.Fatalf("%+v", box)
	}
	if r := p.tool(200); len(r.Messages) != 0 || r.Lease != "" {
		t.Errorf("a tool hook before the report: %+v", r)
	}
	must(t, p.shown(box, true))
	p.send(p.a, p.b, "two")
	if r := p.tool(200); texts(r.Messages) != "two" {
		t.Errorf("a tool hook after the report: %+v", r)
	}

	for _, c := range []struct {
		name string
		end  func(t *testing.T, p *pair, r localapi.HookResponse)
		want string
	}{
		{"released", func(t *testing.T, p *pair, r localapi.HookResponse) { must(t, p.shown(r, true)) }, ""},
		{"expired", func(*testing.T, *pair, localapi.HookResponse) { time.Sleep(time.Millisecond) }, "one"},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := two(t)
				p.send(p.a, p.b, "one")
				r := p.prompt(200)
				var box localapi.Inbox
				var err error
				var done atomic.Bool
				go func() {
					box, err = p.e.Service.Inbox(ctx, p.b)
					done.Store(true)
				}()
				time.Sleep(2*time.Second - time.Millisecond)
				synctest.Wait()
				if done.Load() {
					t.Fatal("it answered while the hook had the lease")
				}
				c.end(t, p, r)
				synctest.Wait()
				if !done.Load() || err != nil || texts(box.Messages) != c.want {
					t.Errorf("answered %v with %+v, %v; want %q", done.Load(), box, err, c.want)
				}
			})
		})
	}
	t.Run("gave up", func(t *testing.T) {
		p := two(t)
		p.send(p.a, p.b, "one")
		p.prompt(200)
		gone, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := p.e.Service.Inbox(gone, p.b); !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
		if r := p.tool(200); len(r.Messages) != 0 {
			t.Error("a caller that has gone took over the lease")
		}
	})
}

func TestShownKeepsFailing(t *testing.T) {
	p := two(t)
	storage := func(when string, failed bool) {
		t.Helper()
		if s, err := p.e.Service.Status(ctx); err != nil || (s.StorageError != "") != failed {
			t.Errorf("%s: storage error %q, %v", when, s.StorageError, err)
		}
	}
	p.send(p.a, p.b, "one")
	_, err := p.e.Hub.DB.Exec(`CREATE TRIGGER broken BEFORE INSERT ON local_shown BEGIN SELECT RAISE(ABORT, 'disk trouble'); END`)
	must(t, err)
	storage("before", false)
	for i := range 3 {
		r := p.tool(200)
		if len(r.Messages) != 1 {
			t.Fatalf("run %d: %+v", i+1, r)
		}
		if err := p.shown(r, true); err == nil {
			t.Fatal("the report did not fail")
		}
		if again := p.tool(200); len(again.Messages) != 0 {
			t.Errorf("after run %d the message came again at once", i+1)
		}
		p.e.Clock.Advance(2 * time.Second)
	}
	if r := p.tool(200); len(r.Messages) != 0 || r.More != 0 || r.Lease != "" {
		t.Errorf("run 4: %+v", r)
	}
	if box := p.inbox(p.b); texts(box.Messages) != "one" {
		t.Errorf("the inbox: %+v", box)
	}
	storage("after three failures", true)

	_, err = p.e.Hub.DB.Exec(`DROP TRIGGER broken`)
	must(t, err)
	p.e.Clock.Advance(10*time.Minute - time.Millisecond)
	if r := p.tool(200); len(r.Messages) != 0 {
		t.Errorf("before the 10 minutes are over: %+v", r)
	}
	p.e.Clock.Advance(time.Millisecond)
	r := p.tool(200)
	if len(r.Messages) != 1 {
		t.Fatalf("10 minutes later: %+v", r)
	}
	must(t, p.shown(r, true))
	storage("after a write that worked", false)
	if s := p.statuses(p.a, r.Messages[0].MessageID); s != "shown" {
		t.Error(s)
	}
}

// The server gives the lease back for a hook that had gone before its answer. The
// message comes again at once, and that run does not count as a failed one.
func TestLeaseGivenBack(t *testing.T) {
	p := two(t)
	p.send(p.a, p.b, "one")
	for i := range 5 {
		r := p.tool(200)
		if len(r.Messages) != 1 {
			t.Fatalf("run %d: %+v", i+1, r)
		}
		if p.e.Wrote(func() { must(t, p.shown(r)) }) {
			t.Error("giving the lease back wrote to the database")
		}
	}
}

// A refusal and a caller that has gone say nothing about the database.
func TestOnlyFailedWritesAreStorageErrors(t *testing.T) {
	p := two(t)
	want := func(when, text string) {
		t.Helper()
		if s, err := p.e.Service.Status(ctx); err != nil || !strings.Contains(s.StorageError, text) || (s.StorageError == "") != (text == "") {
			t.Errorf("%s: storage error %q, %v; want %q", when, s.StorageError, err, text)
		}
	}
	p.send(p.a, p.b, "one")
	r := p.prompt(200)
	report := localapi.ShownRequest{Peer: p.b.Peer, Lease: r.Lease, Items: []localapi.ShownItem{{DeliveryID: r.Messages[0].DeliveryID, Full: true}}}
	others := report
	others.Peer = p.a.Peer
	gone, cancel := context.WithCancel(ctx)
	cancel()
	harmless := func(when, text string) {
		t.Helper()
		refused(t, p.e.Service.Shown(ctx, others), 403, "not_your_peer")
		want(when+", a refused report", text)
		_, err := p.tryReply(p.a, ids.New(ids.Msg), "x")
		refused(t, err, 404, "not_found")
		want(when+", a refused reply", text)
		if err := p.e.Service.Shown(gone, report); !errors.Is(err, context.Canceled) {
			t.Errorf("a report from a caller that has gone: %v", err)
		}
		want(when+", a caller that has gone", text)
	}
	harmless("at first", "")
	_, err := p.e.Hub.DB.Exec(`CREATE TRIGGER broken BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT, 'disk trouble'); END`)
	must(t, err)
	if _, err := p.try(p.a, idB, "two"); err == nil {
		t.Fatal("the send did not fail")
	}
	harmless("after a failed send", "disk trouble")
	must(t, p.e.Service.Shown(ctx, report))
	want("after a report that was saved", "")
}

func TestFailedPruneIsAStorageError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := two(t)
		p.send(p.a, p.b, "old")
		_, err := p.e.Hub.DB.Exec(`CREATE TRIGGER broken BEFORE DELETE ON messages BEGIN SELECT RAISE(ABORT, 'disk trouble'); END`)
		must(t, err)
		p.e.Clock.Advance(31 * 24 * time.Hour)
		ctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			p.e.Service.Run(ctx)
		}()
		synctest.Wait()
		cancel()
		<-done
		if s, err := p.e.Service.Status(t.Context()); err != nil || !strings.Contains(s.StorageError, "disk trouble") {
			t.Errorf("storage error %q, %v", s.StorageError, err)
		}
	})
}

// A hook shows as much as fits and reports that. The rest was not lost.
func TestLeftOverMessagesKeepComing(t *testing.T) {
	p := two(t)
	for i := range 10 {
		p.send(p.a, p.b, fmt.Sprint(i))
	}
	for i := range 10 {
		r := p.tool(200)
		n := min(8, 10-i)
		if len(r.Messages) != n || r.More != 10-i-n || r.Messages[0].Text != fmt.Sprint(i) {
			t.Fatalf("run %d: %d messages from %q and %d more", i, len(r.Messages), r.Messages[0].Text, r.More)
		}
		must(t, p.shown(r, true))
	}
}

func TestRefusalsSayWhatToDo(t *testing.T) {
	message := func(err error) string {
		var e *hub.APIError
		errors.As(err, &e)
		return e.Message
	}
	p := two(t)
	limit := func(what string, err error, name string, most int) {
		t.Helper()
		d := refused(t, err, 429, "rate_limited")
		if wait, _ := d["retry_after_seconds"].(int); wait < 1 || d["limit"] != name || d["max"] != most {
			t.Errorf("%s: %v", what, d)
		}
	}

	id, from, to := p.send(p.a, p.b, "0"), p.b, p.a
	for range 32 {
		id, from, to = p.reply(from, id, "x").MessageID, to, from
	}
	_, err := p.tryReply(from, id, "x")
	refused(t, err, 422, "max_depth_exceeded")
	if want := "this conversation has reached its limit of 32 replies in a row. Start new work with vecnet_send or: vecnet local send"; message(err) != want {
		t.Error(message(err))
	}

	p.e.Clock.Advance(time.Minute)
	id = p.send(p.a, p.b, "0")
	thread := p.thread(p.a, id, "").ThreadID
	if n := p.e.Count(`SELECT budget_remaining FROM threads WHERE thr_id = ?`, thread); n != 499 {
		t.Errorf("%d messages left after the first, and the text says 500", n)
	}
	_, err = p.e.Hub.DB.Exec(`UPDATE threads SET budget_remaining = 0 WHERE thr_id = ?`, thread)
	must(t, err)
	_, err = p.tryReply(p.b, id, "x")
	refused(t, err, 422, "thread_budget_exhausted")
	if want := "this conversation has reached its limit of 500 messages. Start new work with vecnet_send or: vecnet local send"; message(err) != want {
		t.Error(message(err))
	}

	for _, c := range []struct {
		text, key string
		status    int
		code      string
		field     string
	}{
		{strings.Repeat("x", 65537), "k", 413, "payload_too_large", "text"},
		{"", "k", 422, "invalid_value", "text"},
		{" \n\t", "k", 422, "invalid_value", "text"},
		{"x", "", 422, "invalid_value", "key"},
		{"x", "a b", 422, "invalid_value", "key"},
		{"x", "key-1", 422, "invalid_value", "key"}, // used for another text
	} {
		_, sendErr := p.e.Service.Send(ctx, p.a, localapi.SendRequest{To: idB, Text: c.text, Key: c.key})
		_, replyErr := p.e.Service.Reply(ctx, p.a, localapi.ReplyRequest{MessageID: id, Text: c.text, Key: c.key})
		for _, err := range []error{sendErr, replyErr} {
			if d := refused(t, err, c.status, c.code); d["field"] != c.field || strings.Contains(message(err), "content.text") {
				t.Errorf("%d bytes with key %q: %v %v, want field %s", len(c.text), c.key, err, d, c.field)
			}
		}
	}

	c := p.session(300, idC)
	for range 60 {
		p.send(c, p.b, "x")
	}
	_, err = p.try(c, idB, "x")
	limit("the 61st in a minute", err, "sends_per_min", 60)

	d := p.session(400, idD1)
	for i := range 200 {
		if i%50 == 0 {
			p.e.Clock.Advance(time.Minute)
		}
		p.send(d, p.b, "x")
	}
	p.e.Clock.Advance(time.Minute)
	_, err = p.try(d, idB, "x")
	limit("the 201st thread in an hour", err, "threads_per_hour", 200)
}

func TestInboxPages(t *testing.T) {
	p := two(t)
	for _, letter := range []string{"a", "b", "c"} {
		p.send(p.a, p.b, strings.Repeat(letter, 20000))
	}
	for i, letter := range []string{"a", "b", "c"} {
		box := p.inbox(p.b)
		if texts(box.Messages) != strings.Repeat(letter, 20000) || box.More != 2-i {
			t.Fatalf("page %d: %d messages, %d more", i, len(box.Messages), box.More)
		}
		must(t, p.shown(box, true))
	}
	// 32 KiB are 32,768 bytes. One message may be longer.
	for _, n := range []int{32767, 1, 1, 40000} {
		p.send(p.a, p.b, strings.Repeat("x", n))
	}
	for i, want := range []struct{ messages, more int }{{2, 2}, {1, 1}, {1, 0}} {
		box := p.inbox(p.b)
		if len(box.Messages) != want.messages || box.More != want.more {
			t.Fatalf("page %d: %d messages, %d more; want %+v", i, len(box.Messages), box.More, want)
		}
		must(t, p.shown(box, slices.Repeat([]bool{true}, len(box.Messages))...))
	}
}

func TestThreadPages(t *testing.T) {
	p := two(t)
	first := p.send(p.a, p.b, strings.Repeat("a", 20000))
	second := p.reply(p.b, first, strings.Repeat("b", 20000)).MessageID
	third := p.reply(p.b, first, "c\n\td").MessageID
	page := p.thread(p.a, third, "") // any message of the thread names it
	if len(page.Messages) != 1 || len(page.Messages[0].Text) != 20000 || page.NextAfter == nil || *page.NextAfter != first {
		t.Fatalf("page 1: %d messages, next %v", len(page.Messages), page.NextAfter)
	}
	if page.Messages[0].Truncated {
		t.Error("the text is complete but called cut")
	}
	if p.e.Wrote(func() { page = p.thread(p.a, third, first) }) {
		t.Error("reading a thread wrote to the database")
	}
	if len(page.Messages) != 2 || page.Messages[0].MessageID != second || page.Messages[1].Text != "c\n\td" || page.NextAfter != nil {
		t.Errorf("page 2: %d messages, next %v", len(page.Messages), page.NextAfter)
	}
	elsewhere := p.send(p.a, p.b, "another thread")
	for _, after := range []string{elsewhere, "x"} {
		_, err := p.e.Service.Thread(ctx, p.a, first, after)
		if d := refused(t, err, 422, "invalid_value"); d["field"] != "after" {
			t.Errorf("after %s: %v", after, d)
		}
	}
}

func TestLog(t *testing.T) {
	p := two(t)
	for i := range 55 {
		p.send(p.a, p.b, fmt.Sprint(i))
	}
	p.send(p.b, p.a, strings.Repeat("x", 6000))
	all := p.log(0)
	if last := all[len(all)-1]; len(all) != 50 || all[0].Text != "6" || !last.Truncated || len(last.Text) != 4096 {
		t.Errorf("%d messages from %q, the last cut %v at %d bytes", len(all), all[0].Text, last.Truncated, len(last.Text))
	}
	if all = p.log(500); len(all) != 56 || all[0].Text != "0" {
		t.Errorf("%d messages from %q", len(all), all[0].Text)
	}
	for _, limit := range []int{-1, 501} {
		_, err := p.e.Service.Log(ctx, limit)
		if d := refused(t, err, 422, "invalid_value"); d["field"] != "limit" {
			t.Errorf("limit %d: %v", limit, d)
		}
	}
}

// Nothing may be stored for a session that stays out, but what it wrote before
// was already read here.
func TestReplyToOptedOut(t *testing.T) {
	p := two(t)
	nameB := p.prompt(200).Name
	id := p.send(p.a, p.b, "one")
	back := p.reply(p.b, id, "two")
	p.e.Kill(200)
	p.e.Proc(210, 1, "claude")
	must(t, p.e.Service.Exclude(ctx, 210, localapi.ExcludeRequest{Client: "claude", SessionID: idB}))
	for _, to := range []string{id, back.MessageID} {
		_, err := p.tryReply(p.a, to, "three")
		refused(t, err, 404, "unknown_address")
	}
	if n := p.e.Count(`SELECT count(*) FROM messages`); n != 2 {
		t.Errorf("%d messages, want 2", n)
	}
	want := func(where string, m localapi.Message) {
		t.Helper()
		if m.Text != "two" || m.From != "claude:"+idB || m.FromName != nameB {
			t.Errorf("%s: %+v", where, m)
		}
	}
	want("inbox", p.inbox(p.a).Messages[0])
	want("thread", p.thread(p.a, id, "").Messages[1])
	want("log", p.log(0)[1])
	p.e.Kill(210)
	if r := p.reply(p.a, back.MessageID, "three"); r.To != "claude:"+idB || r.Next != "not running" {
		t.Errorf("after the process that opted out: %+v", r)
	}
}

// A session can be resumed as a teammate, whose hooks and inbox show nothing.
func TestReplyToTeammate(t *testing.T) {
	p := two(t)
	id := p.send(p.a, p.b, "one")
	back := p.reply(p.b, id, "two")
	p.e.Kill(200)
	p.e.Proc(210, 1, "claude", "claude", "--agent-id", "t", "--parent-session-id", idA)
	p.e.Hook(210, source("resume", idB))
	_, sendErr := p.try(p.a, "claude:"+idB, "three")
	refused(t, sendErr, 422, "not_addressable")
	for _, to := range []string{id, back.MessageID} {
		if _, err := p.tryReply(p.a, to, "three"); !reflect.DeepEqual(err, sendErr) {
			t.Errorf("reply: %v, want what send answers: %v", err, sendErr)
		}
	}
	must(t, p.e.Service.Exclude(ctx, 210, localapi.ExcludeRequest{Client: "claude", SessionID: idB}))
	_, sendErr = p.try(p.a, "claude:"+idB, "three")
	refused(t, sendErr, 404, "unknown_address")
	if _, err := p.tryReply(p.a, id, "three"); !reflect.DeepEqual(err, sendErr) {
		t.Errorf("reply to a teammate that opted out: %v, want %v", err, sendErr)
	}
	if n := p.e.Count(`SELECT count(*) FROM messages`); n != 2 {
		t.Errorf("%d messages, want 2", n)
	}
	p.e.Kill(210)
	p.e.Proc(220, 1, "claude")
	p.e.Hook(220, source("resume", idB))
	p.reply(p.a, back.MessageID, "three")
	if r := p.prompt(220); r.Peer != p.b.Peer || texts(r.Messages) != "one|three" {
		t.Errorf("as a session of its own again: %+v", r)
	}
}

// A message can be deleted between a hook's answer and its report.
func TestShownAfterDeletion(t *testing.T) {
	p := two(t)
	p.send(p.a, p.b, "old")
	p.e.Clock.Advance(30 * 24 * time.Hour)
	young := p.send(p.a, p.b, "young")
	r := p.prompt(200)
	if len(r.Messages) != 2 {
		t.Fatalf("%+v", r)
	}
	p.e.Clock.Advance(time.Hour)
	must(t, p.e.Hub.PruneLocal(ctx))
	must(t, p.shown(r, true, true))
	if s := p.statuses(p.a, young); s != "shown" {
		t.Errorf("the message that is left is %q", s)
	}
	_, err := p.tryReply(p.b, r.Messages[0].MessageID, "x")
	refused(t, err, 404, "not_found")
}

// The full text can be gone, for one because the message was deleted a moment
// ago. That must not keep the rest of the mail from the reader.
func TestFullTextIsGone(t *testing.T) {
	p := two(t)
	long := p.send(p.a, p.b, strings.Repeat("x", 6000))
	p.reply(p.a, long, "second")
	must(t, os.RemoveAll(filepath.Join(p.e.Paths.Dir, "blobs")))
	for where, got := range map[string][]localapi.Message{
		"inbox": p.inbox(p.b).Messages, "thread": p.thread(p.b, long, "").Messages,
	} {
		if len(got) != 2 || !got[0].Truncated || len(got[0].Text) != 4096 || got[1].Text != "second" || got[1].Truncated {
			t.Errorf("%s: %+v", where, got)
		}
	}
}

// A text that cannot be read, or not whole, must not hide the mail behind it.
func TestFullTextIsUnreadable(t *testing.T) {
	for name, damage := range map[string]func(file string) error{
		"empty": func(file string) error { return os.Truncate(file, 0) },
		"short": func(file string) error { return os.Truncate(file, 5000) },
		"a directory": func(file string) error {
			return errors.Join(os.Remove(file), os.Mkdir(file, 0o700))
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := two(t)
			long := p.send(p.a, p.b, strings.Repeat("x", 6000))
			p.reply(p.a, long, "second")
			var files []string
			must(t, filepath.WalkDir(filepath.Join(p.e.Paths.Dir, "blobs"), func(path string, d fs.DirEntry, err error) error {
				if err == nil && d.Type().IsRegular() {
					if i, e := d.Info(); e == nil && i.Size() == 6000 {
						files = append(files, path)
					}
				}
				return err
			}))
			if len(files) != 1 {
				t.Fatalf("stored texts: %q", files)
			}
			must(t, os.Chmod(files[0], 0o600))
			must(t, damage(files[0]))
			for where, got := range map[string][]localapi.Message{
				"inbox": p.inbox(p.b).Messages, "thread": p.thread(p.b, long, "").Messages,
			} {
				if len(got) != 2 || !got[0].Truncated || len(got[0].Text) != 4096 || got[1].Text != "second" || got[1].Truncated {
					t.Errorf("%s: %+v", where, got)
				}
			}
		})
	}
}

func TestLostTextsDoNotFillTheInbox(t *testing.T) {
	p := two(t)
	for i := range 10 {
		p.send(p.a, p.b, strings.Repeat(string(rune('a'+i)), 6000))
	}
	must(t, os.RemoveAll(filepath.Join(p.e.Paths.Dir, "blobs", "sha256")))
	p.send(p.a, p.b, strings.Repeat("y", 40_000)) // longer than a page
	p.send(p.a, p.b, "last")
	box := p.inbox(p.b)
	if n := len(box.Messages); n != 9 || len(box.Messages[n-1].Text) != 40_000 || box.More != 3 {
		t.Fatalf("%d messages and %d more, want 8 lost ones, the long one and 3 more", n, box.More)
	}
	must(t, p.shown(box, false, false, false, false, false, false, false, false, true))
	if box = p.inbox(p.b); len(box.Messages) != 9 || box.Messages[8].Text != "last" || box.More != 2 {
		t.Errorf("then %d messages and %d more, want 8 lost ones, the last one and 2 more", len(box.Messages), box.More)
	}
}

// A thread is read on from its last message, so no page may leave one out.
func TestThreadPagesIncludeLostTexts(t *testing.T) {
	p := two(t)
	id := p.send(p.a, p.b, strings.Repeat("a", 6000))
	for i := range 11 {
		p.reply(p.a, id, strings.Repeat(string(rune('b'+i)), 6000))
	}
	must(t, os.RemoveAll(filepath.Join(p.e.Paths.Dir, "blobs")))
	seen := ""
	for after := ""; ; {
		page := p.thread(p.b, id, after)
		for _, m := range page.Messages {
			seen += m.Text[:1]
		}
		if page.NextAfter == nil || len(seen) > 12 {
			break
		}
		after = *page.NextAfter
	}
	if seen != "abcdefghijkl" {
		t.Errorf("read %s", seen)
	}
}

func TestMailQueriesUseTheirIndexes(t *testing.T) {
	e := testhub.StartLocal(t)
	for query, index := range map[string]string{
		localhub.WaitingSQL: "deliveries_open", localhub.CutSQL: "local_shown_cut", localhub.WakeSQL: "deliveries_open",
	} {
		rows, err := e.Hub.DB.Query("EXPLAIN QUERY PLAN "+query, "peer")
		must(t, err)
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var step string
			must(t, rows.Scan(&id, &parent, &unused, &step))
			plan = append(plan, step)
		}
		must(t, errors.Join(rows.Err(), rows.Close()))
		if all := strings.Join(plan, "\n"); !strings.Contains(all, index) || strings.Contains(all, "SCAN d") {
			t.Errorf("%s\nwant the index %s:\n%s", query, index, all)
		}
	}
}
