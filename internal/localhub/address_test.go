//go:build linux

package localhub_test

import (
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localhub"
	"github.com/XertroV/vecnet/internal/testhub"
)

const (
	idD1 = "dddddddd-0000-4000-8000-000000000004"
	idD2 = "dddddddd-0000-4000-8000-000000000005"
	idE  = "eeeeeeee-0000-4000-8000-000000000006"
	idF  = "ffffffff-0000-4000-8000-000000000007"
)

// open starts process pid as Claude and runs hooks in it, a second apart. It
// returns the answer to the last one.
func open(e *testhub.LocalEnv, pid int, hooks ...localapi.HookRequest) (r localapi.HookResponse) {
	e.Proc(pid, 1, "claude")
	for _, h := range hooks {
		e.Clock.Advance(time.Second)
		r = e.Hook(pid, h)
	}
	return r
}

// callerOf is the caller that a shell command below process pid has.
func callerOf(t *testing.T, e *testhub.LocalEnv, pid int) localhub.Caller {
	t.Helper()
	c, err := e.Service.Caller(ctx, pid, localapi.CallerShell)
	must(t, err)
	return c
}

// setParent links the session of peer child to that of peer parent.
func setParent(t *testing.T, e *testhub.LocalEnv, child, parent string) {
	t.Helper()
	_, err := e.Hub.DB.Exec(`UPDATE local_sessions SET parent_peer_id = ?, parent_via = 'ancestry' WHERE peer_id = ?`, parent, child)
	must(t, err)
}

func candidates(err error) []localapi.Candidate {
	var refused *hub.APIError
	if !errors.As(err, &refused) {
		return nil
	}
	list, _ := refused.Details["candidates"].([]localapi.Candidate)
	return list
}

func TestResolve(t *testing.T) {
	e := testhub.StartLocal(t)
	p1 := open(e, 100, start(idA), source("clear", idB))
	p2 := open(e, 200, start(idC))
	e.Kill(200)
	p3, p4 := open(e, 300, start(idD1)), open(e, 400, start(idD2))
	p5, p6 := open(e, 500, start(idE)), open(e, 600, source("resume", idE))
	open(e, 900, start(idF))
	caller := callerOf(t, e, 900)
	early, _, err := e.Service.Resolve(ctx, caller, "terminal") // no terminal has called yet
	must(t, err)
	e.Proc(901, 1, "bash")
	terminal := callerOf(t, e, 901)
	if early != terminal.Peer {
		t.Errorf("mail to the terminal would go to %q, and the terminal is %q", early, terminal.Peer)
	}
	label := map[string]string{
		p1.Peer: "P1", p2.Peer: "P2", p3.Peer: "P3", p4.Peer: "P4", p5.Peer: "P5", p6.Peer: "P6", terminal.Peer: "terminal",
	}
	for _, c := range []struct{ to, want, code string }{
		{"claude:" + idB, "P1", ""},
		{idB, "P1", ""},
		{idB[:8], "P1", ""},
		{"claude:" + idB[:8], "P1", ""},
		{"claude:" + idA, "P1", ""},
		{idA[:8], "P1", ""},
		{idC, "P2", ""},
		{idD1, "P3", ""},
		{idB[:7], "", "unknown_address"},
		{"claude:" + idB[:7], "", "unknown_address"},
		{"agy:" + idB, "", "unknown_address"},
		{"agy:" + idB[:8], "", "unknown_address"},
		{":" + idB, "", "unknown_address"},
		{idB + "0", "", "unknown_address"},
		{"claude:", "", "unknown_address"},
		{"", "", "unknown_address"},
		{"________", "", "unknown_address"}, // no pattern
		{p1.Name, "", "unknown_address"},
		{p1.Peer, "", "unknown_address"},
		{"dddddddd", "", "ambiguous_address"},
		{idE, "", "ambiguous_address"},
		{"claude:" + idE, "", "ambiguous_address"},
		{"parent", "", "no_parent"},
		{"terminal", "terminal", ""},
		{idF, "", "self_address"},
		{"claude:" + idF[:8], "", "self_address"},
	} {
		peer, _, err := e.Service.Resolve(ctx, caller, c.to)
		if label[peer] != c.want || codeOf(err) != c.code {
			t.Errorf("%q: %s %v, want %s %s", c.to, label[peer], err, c.want, c.code)
		}
	}
	if _, state, err := e.Service.Resolve(ctx, caller, "terminal"); err != nil || state != localapi.StateIdle {
		t.Errorf("the terminal's state is %q, %v; want idle", state, err)
	}
	if _, _, err := e.Service.Resolve(ctx, terminal, "terminal"); codeOf(err) != "self_address" {
		t.Errorf("the terminal to itself: %v", err)
	}
}

func TestResolveRefusals(t *testing.T) {
	e := testhub.StartLocal(t)
	lead := open(e, 100, start(idA))
	e.Proc(200, 1, "claude", "claude", "--agent-id", "t", "--parent-session-id", idA)
	e.Hook(200, start(idB))
	first, second := open(e, 500, start(idE)), open(e, 600, source("resume", idE))
	e.ClaudeRow(600, idE, "busy")
	open(e, 900, start(idF))
	caller := callerOf(t, e, 900)

	for _, c := range []struct {
		from    localhub.Caller
		to      string
		status  int
		code    string
		message string
	}{
		{caller, "nobody-has-this", 404, "unknown_address", localapi.TextUnknownAddress},
		{caller, idE, 409, "ambiguous_address", localapi.TextAmbiguousAddress},
		{caller, idF, 422, "self_address", localapi.TextSelfAddress},
		{caller, idB, 422, "not_addressable", localapi.TextNotAddressable},
		{caller, "parent", 404, "no_parent", localapi.TextNoParent},
		// A teammate acts for its lead, so that is who it is, and its lead has no parent.
		{callerOf(t, e, 200), idA, 422, "self_address", localapi.TextSelfAddress},
		{callerOf(t, e, 200), "parent", 404, "no_parent", localapi.TextNoParent},
	} {
		_, _, err := e.Service.Resolve(ctx, c.from, c.to)
		var refused *hub.APIError
		if !errors.As(err, &refused) || refused.Status != c.status || refused.Code != c.code || refused.Message != c.message {
			t.Errorf("%s: %v, want %d %s: %s", c.to, err, c.status, c.code, c.message)
		}
	}

	_, _, err := e.Service.Resolve(ctx, caller, idE)
	want := []localapi.Candidate{ // the last used first
		{Address: "claude:" + idE, Name: second.Name, State: "working", Cwd: "/work/payload", PID: 600},
		{Address: "claude:" + idE, Name: first.Name, State: "", Cwd: "/work/payload", PID: 500},
	}
	if got := candidates(err); !reflect.DeepEqual(got, want) {
		t.Errorf("candidates %+v, want %+v", got, want)
	}

	setParent(t, e, caller.Peer, lead.Peer)
	if peer, _, err := e.Service.Resolve(ctx, caller, "parent"); err != nil || peer != lead.Peer {
		t.Errorf("parent: %s, %v; want %s", peer, err, lead.Peer)
	}
}

// The caller itself and a teammate would be refused, so they are candidates
// only when there is no other.
func TestResolveCandidates(t *testing.T) {
	e := testhub.StartLocal(t)
	open(e, 900, start("11111111-a"))
	e.Proc(100, 1, "claude", "claude", "--agent-id", "t", "--parent-session-id", "11111111-a")
	e.Clock.Advance(time.Second)
	e.Hook(100, start("11111111-b"))
	open(e, 200, start("11111111-c"))
	caller := callerOf(t, e, 900)
	want := func(when string, addresses ...string) {
		t.Helper()
		_, _, err := e.Service.Resolve(ctx, caller, "11111111")
		var got []string
		for _, c := range candidates(err) {
			got = append(got, c.Address)
		}
		if codeOf(err) != "ambiguous_address" || !slices.Equal(got, addresses) {
			t.Errorf("%s: %v with %q, want ambiguous_address with %q", when, err, got, addresses)
		}
	}
	want("three run", "claude:11111111-c")
	e.Kill(200)
	want("the other one stopped", "claude:11111111-b", "claude:11111111-a")
}

// While the process of a session that opted out runs, an address is resolved as
// if that session had no record.
func TestResolveOptedOut(t *testing.T) {
	e := testhub.StartLocal(t)
	out := open(e, 100, start(idA), source("clear", idD1))
	other := open(e, 200, start(idD2))
	before := open(e, 300, start(idE), source("clear", idB))
	again := open(e, 400, source("resume", idE)) // before runs, so this is a second session
	for _, pid := range []int{100, 200, 400} {
		e.Kill(pid)
	}
	child := open(e, 900, start(idF))
	setParent(t, e, child.Peer, out.Peer)
	caller := callerOf(t, e, 900)
	label := map[string]string{out.Peer: "out", other.Peer: "other", before.Peer: "before", again.Peer: "again"}

	check := func(when string, opted bool) {
		t.Helper()
		for _, c := range []struct{ to, usual, opted string }{
			{idD1, "out", "unknown_address"},
			{"claude:" + idD1, "out", "unknown_address"},
			{idA, "out", "unknown_address"},
			{idA[:8], "out", "unknown_address"},
			{"dddddddd", "ambiguous_address", "other"},
			{idE, "again", "unknown_address"}, // not before, which had this id and has another now
			{idE[:8], "again", "unknown_address"},
			{idB, "before", "before"},
			{"parent", "out", "no_parent"},
		} {
			want := c.usual
			if opted {
				want = c.opted
			}
			peer, _, err := e.Service.Resolve(ctx, caller, c.to)
			if got := label[peer] + codeOf(err); got != want {
				t.Errorf("%s: %q gives %q with %+v, want %q", when, c.to, got, candidates(err), want)
			}
		}
	}
	check("before", false)
	for pid, id := range map[int]string{500: idD1, 600: idE} {
		e.Proc(pid, 1, "claude")
		must(t, e.Service.Exclude(ctx, pid, localapi.ExcludeRequest{Client: "claude", SessionID: id}))
	}
	check("opted out", true)
	e.Kill(500)
	e.Kill(600)
	check("after the processes that opted out", false)
}

// The first group with a match decides, and an exact id is tried in all groups
// before any prefix.
func TestResolveOrder(t *testing.T) {
	e := testhub.StartLocal(t)
	open(e, 900, start(idF))
	caller := callerOf(t, e, 900)
	want := func(to string, peers ...string) {
		t.Helper()
		peer, _, err := e.Service.Resolve(ctx, caller, to)
		switch {
		case len(peers) == 1 && (err != nil || peer != peers[0]):
			t.Errorf("%s: %s, %v; want %s", to, peer, err, peers[0])
		case len(peers) > 1 && (codeOf(err) != "ambiguous_address" || len(candidates(err)) != len(peers)):
			t.Errorf("%s: %s, %v with %+v; want %d candidates", to, peer, err, candidates(err), len(peers))
		}
	}

	// Both ids of one session match, and it is one session.
	cleared := open(e, 100, start("11111111-a"), source("clear", "11111111-b")).Peer
	want("11111111", cleared)
	// An earlier id, a stopped session's and a running one's.
	stopped := open(e, 200, start("11111111-c")).Peer
	e.Kill(200)
	want("11111111", cleared)
	e.Hook(100, source("clear", "elsewhere"))
	want("11111111", stopped)
	running := open(e, 300, start("11111111-d")).Peer
	want("11111111", running)
	// Now it is the whole of an earlier id.
	exact := open(e, 400, start("11111111"), source("clear", "elsewhere-2")).Peer
	want("11111111", exact)
	want("claude:11111111", exact)

	// Two processes with one id.
	a, b := open(e, 500, start(idE)).Peer, open(e, 600, source("resume", idE)).Peer
	want(idE, a, b)
	e.Kill(600)
	want(idE, a)
	e.Kill(500)
	want(idE, a, b)

	// Two clients with one id.
	e.Proc(700, 1, "agy")
	e.AgyLock(700, idC)
	ofAgy, ofClaude := e.Hook(700, agy("prompt", idC)).Peer, open(e, 800, start(idC)).Peer
	want(idC, ofAgy, ofClaude)
	want("agy:"+idC, ofAgy)
	want("claude:"+idC[:8], ofClaude)
}
