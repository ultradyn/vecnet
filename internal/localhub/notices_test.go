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
