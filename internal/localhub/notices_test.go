//go:build linux

package localhub_test

import (
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localhub"
)

// notice tells c's session that message id did not wake its recipient, and
// returns the notice's id.
func (p *pair) notice(c localhub.Caller, id string) int64 {
	p.t.Helper()
	must(p.t, p.e.Service.Notice(ctx, c.Peer, "wake_failed", id))
	return int64(p.e.Count(`SELECT max(id) FROM local_notices`))
}

func TestNotices(t *testing.T) {
	p := two(t)
	var want []localapi.Notice
	for range 7 {
		about := p.send(p.a, p.b, "x")
		want = append(want, localapi.Notice{ID: p.notice(p.a, about), Text: localapi.TextWakeFailed(about, "claude:"+idC)})
	}
	p.e.Hook(200, source("clear", idC)) // the text names the id that the session has now

	check := func(when string, r localapi.HookResponse, want []localapi.Notice) {
		t.Helper()
		if len(r.Notices) != len(want) || (r.Lease == "") != (len(want) == 0) || len(r.Messages) != 0 {
			t.Fatalf("%s: %+v, want %d notices", when, r, len(want))
		}
		for i := range want {
			if r.Notices[i] != want[i] {
				t.Errorf("%s: %+v, want %+v", when, r.Notices[i], want[i])
			}
		}
	}
	first := p.prompt(100)
	check("the first run", first, want[:5])
	check("a run beside it", p.tool(100), nil)
	must(t, p.e.Service.Shown(ctx, localapi.ShownRequest{Peer: p.b.Peer, Notices: []int64{want[0].ID}})) // not b's
	p.e.Clock.Advance(2 * time.Second)
	again := p.tool(100)
	check("after a run that showed nothing", again, want[:5])
	must(t, p.shown(again))
	last := p.tool(100)
	check("the second run", last, want[5:])
	must(t, p.shown(last))
	check("the last run", p.tool(100), nil)
	if n := p.e.Count(`SELECT count(*) FROM acks`); n != 0 {
		t.Error("notices moved a cursor")
	}
}

// With a database that cannot be written, a notice would come at every step.
func TestUnreportedNotices(t *testing.T) {
	p := two(t)
	p.notice(p.a, p.send(p.a, p.b, "x"))
	for i := range 3 {
		if r := p.tool(100); len(r.Notices) != 1 {
			t.Fatalf("run %d: %+v", i+1, r)
		}
		p.e.Clock.Advance(2 * time.Second)
	}
	if r := p.tool(100); len(r.Notices) != 0 || r.Lease != "" {
		t.Errorf("run 4: %+v", r)
	}
	p.e.Clock.Advance(10 * time.Minute)
	r := p.tool(100)
	if len(r.Notices) != 1 {
		t.Fatalf("10 minutes later: %+v", r)
	}
	must(t, p.shown(r))
	if r := p.tool(100); len(r.Notices) != 0 {
		t.Errorf("after its report: %+v", r)
	}
}

// The recipient can see the message before its sender runs again, or the message
// can be deleted. Then the notice would be wrong, and must not take the place of
// others.
func TestOutdatedNotices(t *testing.T) {
	p := two(t)
	p.notice(p.a, p.send(p.a, p.b, "seen"))
	must(t, p.shown(p.prompt(200), false))
	if r := p.prompt(100); len(r.Notices) != 0 || r.Lease != "" {
		t.Errorf("%+v; the message is no longer waiting", r)
	}
	for range 5 {
		p.notice(p.a, p.send(p.a, p.b, "old"))
	}
	p.e.Clock.Advance(31 * 24 * time.Hour)
	young := p.send(p.a, p.b, "young")
	p.notice(p.a, young)
	must(t, p.e.Hub.PruneLocal(ctx))
	if r := p.prompt(100); len(r.Notices) != 1 || !strings.Contains(r.Notices[0].Text, young) {
		t.Errorf("%+v, want one notice about %s", r.Notices, young)
	}
	p.notice(p.a, p.send(p.a, p.b, "another"))
	if n := p.e.Count(`SELECT count(*) FROM local_notices`); n != 2 {
		t.Errorf("%d notices are stored, want only the 2 that are still true", n)
	}
}

// Notices of all kinds are ordered oldest first with one shared limit of 5, and
// link notices whose other session has been deleted are skipped and pruned.
func TestMixedAndDeletedLinkNotices(t *testing.T) {
	p := two(t)
	c1 := p.session(300, idC)
	c2 := p.session(400, idD1)
	c3 := p.session(500, idD2)
	c4 := p.session(600, idE)

	// Interleave linked_child, wake_failed, and linked_parent for p.a.
	must(t, p.e.Service.Notice(ctx, p.a.Peer, "linked_child", c1.Peer))
	m1 := p.send(p.a, p.b, "one")
	p.notice(p.a, m1)
	must(t, p.e.Service.Notice(ctx, p.a.Peer, "linked_parent", c2.Peer))
	m2 := p.send(p.a, p.b, "two")
	p.notice(p.a, m2)
	must(t, p.e.Service.Notice(ctx, p.a.Peer, "linked_child", c3.Peer))
	must(t, p.e.Service.Notice(ctx, p.a.Peer, "linked_child", c4.Peer))

	first := p.tool(100)
	if len(first.Notices) != 5 {
		t.Fatalf("first run: got %d notices (%+v), want 5", len(first.Notices), first.Notices)
	}
	wantSub := []string{
		"a session started from this one is claude:" + idC,
		"your message " + m1,
		"this session was started by claude:" + idD1,
		"your message " + m2,
		"a session started from this one is claude:" + idD2,
	}
	for i, sub := range wantSub {
		if !strings.Contains(first.Notices[i].Text, sub) {
			t.Errorf("notice %d = %q, want substring %q", i, first.Notices[i].Text, sub)
		}
	}
	must(t, p.shown(first))
	second := p.tool(100)
	if len(second.Notices) != 1 || !strings.Contains(second.Notices[0].Text, "claude:"+idE) {
		t.Fatalf("second run: %+v, want 1 notice for %s", second.Notices, idE)
	}
	must(t, p.shown(second))

	// Deleted other sessions: 5 stale link notices must not be shown or block a live one,
	// and notice() must delete them.
	for i := range 5 {
		pid := 700 + i*10
		id := "dead0000-0000-4000-8000-00000000000" + string(rune('1'+i))
		dead := p.session(pid, id)
		kind := "linked_child"
		if i == 0 {
			kind = "linked_parent"
		}
		must(t, p.e.Service.Notice(ctx, p.a.Peer, kind, dead.Peer))
		p.e.Kill(pid)
	}
	must(t, p.e.Service.EndGone(ctx))
	p.e.Clock.Advance(31 * 24 * time.Hour)
	must(t, p.e.Hub.PruneLocal(ctx))
	// Link a live session after pruning the 5 dead ones.
	live := p.session(800, idF)
	must(t, p.e.Service.Notice(ctx, p.a.Peer, "linked_child", live.Peer))
	if n := p.e.Count(`SELECT count(*) FROM local_notices WHERE peer_id = ?`, p.a.Peer); n != 1 {
		t.Errorf("%d stored notices for p.a after notice(), want 1 (stale link notices deleted)", n)
	}
	got := p.prompt(100)
	if len(got.Notices) != 1 || !strings.Contains(got.Notices[0].Text, "claude:"+idF) {
		t.Fatalf("after prune: %+v, want 1 notice for %s", got.Notices, idF)
	}
	must(t, p.shown(got))

	// Also verify notices() alone skips a link notice whose other session was deleted
	// even before another notice() call cleans it up.
	dead2 := p.session(850, "dead0000-0000-4000-8000-000000000009")
	must(t, p.e.Service.Notice(ctx, p.a.Peer, "linked_parent", dead2.Peer))
	p.e.Kill(850)
	must(t, p.e.Service.EndGone(ctx))
	p.e.Clock.Advance(31 * 24 * time.Hour)
	must(t, p.e.Hub.PruneLocal(ctx))
	if r := p.prompt(100); len(r.Notices) != 0 || r.Lease != "" {
		t.Fatalf("deleted parent notice was shown: %+v", r)
	}

	// While an opted-out process names the other session, a link notice must not
	// name it; once that process exits, the notice is shown.
	optOut := p.session(860, "aaaa1111-0000-4000-8000-000000000001")
	must(t, p.e.Service.Notice(ctx, p.a.Peer, "linked_parent", optOut.Peer))
	p.e.Kill(860)
	p.e.Proc(870, 1, "claude")
	must(t, p.e.Service.Exclude(ctx, 870, localapi.ExcludeRequest{Client: "claude", SessionID: optOut.SessionID}))
	if r := p.prompt(100); len(r.Notices) != 0 || r.Lease != "" {
		t.Fatalf("opted-out parent notice was shown: %+v", r)
	}
	p.e.Kill(870)
	if r := p.prompt(100); len(r.Notices) != 1 || !strings.Contains(r.Notices[0].Text, "claude:"+optOut.SessionID) {
		t.Fatalf("after opted-out process ended: %+v", r.Notices)
	}
}
