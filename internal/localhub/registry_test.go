//go:build linux

package localhub_test

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localhub"
	"github.com/XertroV/vecnet/internal/testhub"
)

const (
	idA = "aaaaaaaa-0000-4000-8000-000000000001"
	idB = "bbbbbbbb-0000-4000-8000-000000000002"
	idC = "cccccccc-0000-4000-8000-000000000003"
	idD = "dddddddd-0000-4000-8000-000000000004"
)

var ctx = context.Background()

func claude(event, id string) localapi.HookRequest {
	return localapi.HookRequest{Client: "claude", Event: event, SessionID: id, Cwd: "/work/payload"}
}

func source(source, id string) localapi.HookRequest {
	r := claude("session-start", id)
	r.Source = source
	return r
}

func start(id string) localapi.HookRequest { return source("startup", id) }

func agy(event, id string) localapi.HookRequest {
	return localapi.HookRequest{Client: "agy", Event: event, SessionID: id, Cwd: "/work/payload", TmuxPane: "%7"}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// codeOf is the code of a refusal, "" for no error.
func codeOf(err error) string {
	if err == nil {
		return ""
	}
	var refused *hub.APIError
	if errors.As(err, &refused) {
		return refused.Code
	}
	return err.Error()
}

// text reads one text column.
func text(t *testing.T, e *testhub.LocalEnv, query string, args ...any) (s string) {
	t.Helper()
	must(t, e.Hub.DB.QueryRow(query, args...).Scan(&s))
	return s
}

// wantCurrent checks which session process pid runs.
func wantCurrent(t *testing.T, e *testhub.LocalEnv, pid int, peer, address string) {
	t.Helper()
	c, err := e.Service.Caller(ctx, pid, localapi.CallerShell)
	if err != nil || c.Peer != peer || localapi.Address(c.Client, c.SessionID) != address {
		t.Errorf("process %d runs %+v, %v; want %s with peer %s", pid, c, err, address, peer)
	}
}

// silent checks a hook that must show nothing and record nothing.
func silent(t *testing.T, e *testhub.LocalEnv, pid int, r localapi.HookRequest) {
	t.Helper()
	var got localapi.HookResponse
	if e.Wrote(func() { got = e.Hook(pid, r) }) {
		t.Errorf("%s %s of process %d wrote to the database", r.Event, r.SessionID, pid)
	}
	if got.Registered || got.Peer != "" || got.API != 1 {
		t.Errorf("%s %s of process %d: %+v, want registered false", r.Event, r.SessionID, pid, got)
	}
}

// step is one session-start hook of a Claude process. Without an id the
// process is killed.
type step struct {
	pid        int
	source, id string
}

func TestIDChanges(t *testing.T) {
	for _, c := range []struct {
		name  string
		steps []step
		peers string
		live  map[string]int
	}{
		{"resume in a new process", []step{{100, "startup", idA}, {100, "", ""}, {200, "resume", idA}}, "xx", map[string]int{"x": 200}},
		{"compact", []step{{100, "startup", idA}, {100, "compact", idA}}, "xx", map[string]int{"x": 100}},
		{"clear", []step{{100, "startup", idA}, {100, "clear", idB}}, "xx", map[string]int{"x": 100}},
		{"branch", []step{{100, "startup", idA}, {100, "fork", idB}}, "xy", map[string]int{"x": 0, "y": 100}},
		{"fork", []step{{100, "startup", idA}, {200, "fork", idB}}, "xy", map[string]int{"x": 100, "y": 200}},
		{"background", []step{{100, "startup", idA}, {200, "fork", idB}, {100, "", ""}}, "xy", map[string]int{"x": 0, "y": 200}},
		{"in-app resume", []step{{100, "startup", idA}, {100, "fork", idB}, {100, "resume", idA}}, "xyx", map[string]int{"x": 100, "y": 0}},
		{"same id twice", []step{{100, "startup", idA}, {200, "resume", idA}}, "xy", map[string]int{"x": 100, "y": 200}},
		{"back to the id before a clear", []step{{100, "startup", idA}, {100, "clear", idB}, {100, "resume", idA}}, "xxx", map[string]int{"x": 100}},
		{"clear to a known id", []step{{100, "startup", idA}, {200, "startup", idB}, {200, "", ""}, {100, "clear", idB}}, "xyy", map[string]int{"x": 0, "y": 100}},
		{"earlier id in a new process", []step{{100, "startup", idA}, {100, "clear", idB}, {100, "", ""}, {200, "resume", idA}}, "xxx", map[string]int{"x": 200}},
		{"the later of two stopped ones", []step{{100, "startup", idA}, {200, "resume", idA}, {200, "", ""}, {100, "", ""}, {300, "resume", idA}}, "xyy", map[string]int{"x": 0, "y": 300}},
		{"one of two still runs", []step{{100, "startup", idA}, {200, "resume", idA}, {200, "", ""}, {300, "resume", idA}}, "xyz", map[string]int{"x": 100, "y": 0, "z": 300}},
		{"reopened beside the window that cleared it", []step{{100, "startup", idA}, {100, "clear", idB}, {200, "resume", idA}, {200, "", ""}, {300, "resume", idA}}, "xxyy", map[string]int{"x": 100, "y": 300}},
		{"reopened after the window that cleared it was used last", []step{{100, "startup", idA}, {100, "clear", idB}, {200, "resume", idA}, {200, "", ""}, {100, "compact", idB}, {100, "", ""}, {300, "resume", idA}}, "xxyxy", map[string]int{"x": 0, "y": 300}},
		{"reopened in the window that cleared it", []step{{100, "startup", idA}, {100, "clear", idB}, {200, "resume", idA}, {200, "", ""}, {100, "resume", idA}}, "xxyy", map[string]int{"x": 0, "y": 100}},
	} {
		t.Run(c.name, func(t *testing.T) { runSteps(t, c.steps, c.peers, c.live) })
	}
}

// runSteps runs one hook for each letter of peers; equal letters are the same
// peer. live is the process each peer runs in at the end, 0 for none.
func runSteps(t *testing.T, steps []step, peers string, live map[string]int) {
	t.Helper()
	e := testhub.StartLocal(t)
	peer := map[string]string{}
	for _, s := range steps {
		e.Clock.Advance(time.Second)
		if s.id == "" {
			e.Kill(s.pid)
			continue
		}
		if e.Tree.Client(s.pid) == "" {
			e.Proc(s.pid, 1, "claude")
		}
		r := e.Hook(s.pid, source(s.source, s.id))
		if !r.Registered || r.Address != "claude:"+s.id || r.Name == "" {
			t.Fatalf("%+v: %+v", s, r)
		}
		letter := peers[:1]
		peers = peers[1:]
		if peer[letter] == "" && !slices.Contains(slices.Collect(maps.Values(peer)), r.Peer) {
			peer[letter] = r.Peer
		}
		if r.Peer != peer[letter] {
			t.Fatalf("%+v: peer %s, want %s of %v", s, r.Peer, letter, peer)
		}
	}
	must(t, e.Service.EndGone(ctx))
	for letter, want := range live {
		got := e.Count(`SELECT coalesce(max(pid), 0) FROM local_sessions WHERE peer_id = ? AND ended_at IS NULL`, peer[letter])
		if got != want {
			t.Errorf("%s runs in process %d, want %d", letter, got, want)
		}
	}
	if n := e.Count(`SELECT count(*) FROM local_sessions`); n != len(live) {
		t.Errorf("%d records, want %d", n, len(live))
	}
}

// Window 1 leaves conversation A with a /clear, window 2 opens and closes it, and window 3
// opens it again. In both it is the same session, with the same mail.
func TestReopenedConversation(t *testing.T) {
	type env struct {
		*pair
		other    localhub.Caller // the session that A exchanges messages with
		a, b     string          // the addresses of A and of window 1 since the /clear
		question string          // a message that A has sent
	}
	forA := func(p *env) { p.sent(p.other, p.a, "for A") }
	for _, c := range []struct {
		name, client           string
		open, closed, reopened func(p *env) // while A is open in window 2, nowhere, and in window 3
		want                   string       // what window 3 shows
	}{
		{name: "window 1 stays open", client: "claude", closed: forA, want: "for A"},
		{name: "window 1 is used last", client: "claude", closed: func(p *env) {
			p.prompt(100)
			p.e.Clock.Advance(time.Minute)
			p.e.Kill(100)
			forA(p)
		}, want: "for A"},
		{name: "a message for window 1", client: "claude", closed: func(p *env) {
			p.prompt(100)
			p.e.Clock.Advance(time.Minute)
			p.e.Kill(100)
			p.sent(p.other, p.b, "for B")
		}},
		{name: "an answer", client: "claude", open: func(p *env) {
			p.question = p.send(callerOf(p.t, p.e, 200), p.other, "a question of A")
		}, reopened: func(p *env) { p.reply(p.other, p.question, "for A") }, want: "for A"},
		{name: "agy", client: "agy", closed: forA, want: "for A"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := &env{pair: &pair{t: t, e: testhub.StartLocal(t)}, a: localapi.Address(c.client, idA), b: localapi.Address(c.client, idB)}
			p.other = p.session(900, idF)
			hook := func(pid int, event, source, id string) localapi.HookResponse {
				t.Helper()
				if p.e.Tree.Client(pid) == "" {
					p.e.Proc(pid, 1, c.client)
				}
				if c.client == "agy" {
					p.e.AgyLock(pid, id)
				}
				r := localapi.HookRequest{Client: c.client, Event: event, Source: source, SessionID: id}
				defer p.e.Clock.Advance(time.Minute)
				return p.e.Hook(pid, r)
			}
			run := func(f func(p *env)) {
				if f != nil {
					f(p)
				}
			}
			closeWindow := func(pid int) {
				t.Helper()
				p.e.Kill(pid)
				must(t, p.e.Service.EndGone(ctx))
			}
			hook(100, "session-start", "startup", idA)
			hook(100, "session-start", "clear", idB)
			hook(200, "prompt", "", idA)
			run(c.open)
			closeWindow(200)
			run(c.closed)
			hook(300, "session-start", "resume", idA)
			run(c.reopened)
			if got := texts(hook(300, "prompt", "", idA).Messages); got != c.want {
				t.Errorf("window 3 shows %q, want %q", got, c.want)
			}
			closeWindow(300)
			if _, err := p.try(p.other, p.a, "again"); err != nil {
				t.Errorf("a message to A after that: %v", err)
			}
		})
	}
}

// The record that a hook works with says that its session runs, also when the
// session had ended in the same process before.
func TestResumedRecordRuns(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(100, 1, "claude")
	e.Hook(100, start(idA))
	e.Hook(100, source("fork", idB))
	if ended, err := e.Service.Ended(ctx, 100, source("resume", idA)); err != nil || ended != "" {
		t.Errorf("the resumed session's record ended at %q, %v", ended, err)
	}
}

func TestStopNeverChangesTheID(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(100, 1, "claude")
	e.Proc(200, 1, "claude")
	first := e.Hook(100, start(idA))
	e.Hook(100, source("clear", idB))
	for _, event := range []string{"stop", "tool"} {
		silent(t, e, 100, claude(event, idA))
		wantCurrent(t, e, 100, first.Peer, "claude:"+idB)
		silent(t, e, 200, claude(event, idC))
		silent(t, e, 200, claude(event, idA))
	}
	if n := e.Count(`SELECT count(*) FROM local_sessions`); n != 1 {
		t.Errorf("%d records, want 1", n)
	}
	if r := e.Hook(100, claude("stop", idB)); !r.Registered || r.Peer != first.Peer {
		t.Errorf("stop with the current id: %+v", r)
	}
}

func TestAgyIDChanges(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(300, 1, "agy")
	e.Proc(301, 300, "sh")
	hidden := func(id string) {
		t.Helper()
		silent(t, e, 301, agy("prompt", id))
		c, err := e.Service.Caller(ctx, 301, localapi.CallerAgyMCP(id, id))
		if err != nil || !c.Hidden || c.SessionID != id || c.Peer != "" {
			t.Errorf("a call from %s: %+v, %v; want hidden and no peer", id, c, err)
		}
	}
	hidden(idA) // no lock yet
	e.AgyLock(300, idA)
	first := e.Hook(301, agy("tool", idA)) // any event registers the open conversation
	if !first.Registered || first.Address != "agy:"+idA {
		t.Fatalf("%+v", first)
	}

	e.AgyLock(300, idB)
	if _, err := e.Service.Caller(ctx, 301, localapi.CallerAgyMCP(idB, idB)); codeOf(err) != "session_not_registered" {
		t.Errorf("a call before the first hook of its conversation: %v", err)
	}
	cleared := e.Hook(301, agy("session-start", idB))
	if cleared.Peer != first.Peer || cleared.Address != "agy:"+idB {
		t.Errorf("/clear: %+v, want peer %s", cleared, first.Peer)
	}
	hidden(idA)
	wantCurrent(t, e, 301, first.Peer, "agy:"+idB)

	e.AgyLock(300, idC)
	forked := e.Hook(301, agy("prompt", idC))
	if !forked.Registered || forked.Peer == first.Peer {
		t.Errorf("/fork: %+v, want a new peer", forked)
	}
	if n := e.Count(`SELECT count(*) FROM local_sessions WHERE peer_id = ? AND ended_at IS NOT NULL`, first.Peer); n != 1 {
		t.Error("the conversation before /fork has not ended")
	}
	hidden(idB)
	wantCurrent(t, e, 301, forked.Peer, "agy:"+idC)
}

// agySession opens conversation id in agy process pid. Below it runs the server that
// has vecnet_wait.
func agySession(e *testhub.LocalEnv, pid int, id string, argv ...string) localhub.Caller {
	e.Proc(pid, 1, "agy", argv...)
	e.Proc(pid+1, pid, "vecnet", "/opt/vecnet", "local", "mcp", "--client", "agy")
	e.AgyLock(pid, id)
	proc, _ := e.Tree.ID(pid)
	return localhub.Caller{Peer: e.Hook(pid, agy("prompt", id)).Peer, Client: "agy", SessionID: id, Proc: proc}
}

// agyStop is the hook at the normal end of a turn.
func agyStop(id string) localapi.HookRequest {
	r := agy("stop", id)
	r.Termination = "NO_TOOL_CALL"
	return r
}

func TestAskWait(t *testing.T) {
	message := func(p *pair, c localhub.Caller) { p.send(c, p.a, "x") }
	for _, c := range []struct {
		name string
		argv []string
		have func(p *pair, c localhub.Caller)
		stop func(r *localapi.HookRequest)
		want bool
	}{
		{name: "it has sent a message", have: message, want: true},
		{name: "it has got one", have: func(p *pair, c localhub.Caller) { p.send(p.a, c, "x") }, want: true},
		{name: "a parent", have: func(p *pair, c localhub.Caller) { setParent(p.t, p.e, c.Peer, p.a.Peer) }, want: true},
		{name: "a child", have: func(p *pair, c localhub.Caller) { setParent(p.t, p.e, p.a.Peer, c.Peer) }, want: true},
		{name: "messages of others only", have: func(p *pair, c localhub.Caller) { p.send(p.a, p.b, "x") }},
		{name: "headless", argv: []string{"agy", "-p", "x"}, have: message},
		{name: "no server", have: func(p *pair, c localhub.Caller) { message(p, c); p.e.Kill(301) }},
		{name: "a turn that goes on", have: message, stop: func(r *localapi.HookRequest) { r.Continuation = true }},
		{name: "a turn that the user ended", have: message, stop: func(r *localapi.HookRequest) { r.Termination = "USER_CANCELED" }},
		{name: "no reason given", have: message, stop: func(r *localapi.HookRequest) { r.Termination = "" }},
		{name: "another hook", have: message, stop: func(r *localapi.HookRequest) { r.Event = "tool" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := two(t)
			c.have(p, agySession(p.e, 300, idC, c.argv...))
			p.e.Clock.Advance(61 * time.Second)
			r := agyStop(idC)
			if c.stop != nil {
				c.stop(&r)
			}
			if got := p.e.Hook(300, r); !got.Registered || got.AskWait != c.want {
				t.Errorf("%+v, want AskWait %t", got, c.want)
			}
		})
	}
	t.Run("a new hub", func(t *testing.T) { // the waits of before are not back yet
		p := two(t)
		message(p, agySession(p.e, 300, idC))
		p.e.Clock.Advance(time.Minute - time.Millisecond)
		if p.e.Hook(300, agyStop(idC)).AskWait {
			t.Error("asked in the first minute")
		}
		p.e.Clock.Advance(time.Millisecond)
		if !p.e.Hook(300, agyStop(idC)).AskWait {
			t.Error("not asked after the first minute")
		}
	})
	t.Run("Claude", func(t *testing.T) {
		p := two(t)
		p.send(p.a, p.b, "x")
		p.e.Proc(101, 100, "vecnet", "/opt/vecnet", "local", "mcp", "--client", "claude")
		p.e.Clock.Advance(61 * time.Second)
		r := claude("stop", idA)
		r.Termination = "NO_TOOL_CALL"
		if p.e.Hook(100, r).AskWait {
			t.Error("Claude has no vecnet_wait")
		}
	})
	t.Run("a parked wait", func(t *testing.T) {
		bubble(t, func(p *pair) {
			message(p, agySession(p.e, 300, idC))
			p.e.Clock.Advance(61 * time.Second)
			waiting, leave := context.WithCancel(ctx)
			go func() { _, _ = p.e.Service.Park(waiting, 300, func() {}) }()
			synctest.Wait()
			if p.e.Hook(300, agyStop(idC)).AskWait {
				p.t.Error("asked beside a wait")
			}
			leave()
			synctest.Wait()
			if !p.e.Hook(300, agyStop(idC)).AskWait {
				p.t.Error("not asked after the wait has ended")
			}
		})
	})
}

// An agent that does not wait, or is not allowed to, would pay for each turn with one more
// request to its model.
func TestAskWaitGivesUp(t *testing.T) {
	bubble(t, func(p *pair) {
		c := agySession(p.e, 300, idC)
		p.send(c, p.a, "x")
		p.e.Clock.Advance(61 * time.Second)
		asked := func(when string, want ...bool) {
			t.Helper()
			for i, ask := range want {
				p.agy(300, "prompt", idC)
				if got := p.e.Hook(300, agyStop(idC)); !got.Registered || got.AskWait != ask {
					t.Errorf("%s, turn %d: %+v, want AskWait %t", when, i+1, got, ask)
				}
			}
		}
		asked("nobody waits", true, true, true, false, false)
		gone, cancel := context.WithCancel(ctx)
		w := p.agyWait(gone, 300, idC)
		asked("a wait", false)
		cancel()
		<-w
		synctest.Wait()
		asked("the wait has ended", true, true)
		p.agy(300, "session-start", idC)
		asked("it has started again", true, true, true, false)
		p.e.Kill(301)
		p.e.Kill(300)
		agySession(p.e, 300, idC)
		asked("resumed in another process", true, true, true, false)
	})
}

func TestTeammate(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(100, 1, "claude")
	lead := e.Hook(100, start(idA))
	e.Proc(200, 1, "claude", "claude", "--agent-id", "t", "--parent-session-id", idA)
	e.Proc(201, 200, "bash")
	e.Proc(250, 1, "claude", "claude", "--agent-id", "u", "--parent-session-id", idA) // no hook of it ever runs
	toLead := func(id string, pids ...int) {
		t.Helper()
		for _, pid := range pids {
			for _, as := range []localapi.Caller{localapi.CallerShell, localapi.CallerClaudeMCP} {
				c, err := e.Service.Caller(ctx, pid, as)
				if err != nil || c.Peer != lead.Peer || c.SessionID != id || !c.Sub {
					t.Errorf("%s from %d: %+v, %v; want the lead %s and Sub", as, pid, c, err, lead.Peer)
				}
			}
		}
	}
	toLead(idA, 201, 250)
	for range 2 {
		if r := e.Hook(200, start(idB)); r.Registered || r.Peer != "" {
			t.Errorf("a teammate's hook: %+v", r)
		}
	}
	if n := e.Count(`SELECT count(*) FROM local_sessions WHERE session_id = ? AND role = 'teammate'
		AND parent_peer_id = ? AND parent_via = 'teammate'`, idB, lead.Peer); n != 1 {
		t.Errorf("%d records of a teammate below its lead, want 1", n)
	}
	e.Clock.Advance(time.Second)
	e.Proc(110, 1, "claude") // runs the lead's id too, and was used last
	if r := e.Hook(110, source("resume", idA)); r.Peer == lead.Peer {
		t.Fatal("two processes share a peer")
	}
	toLead(idA, 201)
	e.Kill(110)
	toLead(idA, 201, 250)
	e.Hook(100, source("clear", idC)) // the teammates still name the id before
	toLead(idC, 201, 250)

	e.Proc(300, 1, "claude", "claude", "--agent-id", "t", "--parent-session-id", "elsewhere")
	for range 2 {
		if _, err := e.Service.Caller(ctx, 300, localapi.CallerShell); codeOf(err) != "session_not_registered" {
			t.Errorf("a teammate whose lead has no record: %v", err)
		}
		e.Hook(300, start("teammate-2"))
	}
	for _, pid := range []string{"200", "300"} { // no longer name their lead
		must(t, os.WriteFile(filepath.Join(e.Tree.Root, pid, "cmdline"), nil, 0o600))
	}
	toLead(idC, 201)
	e.Proc(400, 1, "claude", "claude", "--agent-id", "t", "--parent-session-id", idB) // idB is a teammate itself
	for _, pid := range []int{400, 300} {
		if c, err := e.Service.Caller(ctx, pid, localapi.CallerShell); codeOf(err) != "session_not_registered" {
			t.Errorf("process %d acts for %+v, %v", pid, c, err)
		}
	}
}

// Window 2 has the conversation open that window 1 left with a /clear, and starts a teammate.
func TestLeadAfterClear(t *testing.T) {
	e := testhub.StartLocal(t)
	open(e, 100, start(idA), source("clear", idB))
	e.Clock.Advance(time.Minute)
	lead := open(e, 200, source("resume", idA))
	e.Clock.Advance(time.Minute)
	e.Hook(100, claude("prompt", idB)) // window 1 is used last
	e.Proc(300, 200, "claude", "claude", "--agent-id", "t", "--parent-session-id", idA)
	e.Hook(300, start(idC))
	wantCurrent(t, e, 300, lead.Peer, "claude:"+idA)
}

// The hub can learn of a teammate before it knows its lead: one that was open when
// vecnet was installed, or whose lead prompted while the hub was away.
func TestTeammateBeforeItsLead(t *testing.T) {
	var o localhub.Options
	e := testhub.StartLocal(t, func(opts *localhub.Options) { o = *opts })
	e.Proc(100, 1, "claude")
	e.ClaudeRow(100, idA, "busy")
	e.Proc(200, 1, "claude", "claude", "--agent-id", "t", "--parent-session-id", idA)
	e.Hook(200, start(idB))
	silent(t, e, 200, claude("tool", idB))
	lead := e.Hook(100, claude("prompt", idA))
	idle := func(when string) {
		t.Helper()
		e.Hook(100, claude("tool", idA))
		e.Hook(100, claude("stop", idA))
		e.Clock.Advance(3 * time.Second)
		if got := stateOf(t, e, 100); got != localapi.StateIdle {
			t.Errorf("%s the lead is %q after its turn, want idle", when, got)
		}
	}
	e.Hook(200, claude("tool", idB))
	idle("after the teammate's next hook")
	if n := e.Count(`SELECT count(*) FROM local_sessions WHERE session_id = ? AND parent_peer_id = ? AND parent_via = 'teammate'`, idB, lead.Peer); n != 1 {
		t.Error("the teammate has no link to its lead")
	}
	silent(t, e, 200, claude("tool", idB))
	e.Hook(200, source("fork", idC)) // another record in the same process
	if n := e.Service.Mates(100); n != 1 {
		t.Errorf("the lead has %d teammates, want 1", n)
	}
	e.Service = localhub.New(o)
	must(t, e.Service.Recall(ctx))
	idle("after a restart of the hub")
}

// The conversation of a teammate that a person resumes is a session like any other.
func TestTeammateResumedByAPerson(t *testing.T) {
	var o localhub.Options
	e := testhub.StartLocal(t, func(opts *localhub.Options) { o = *opts })
	leader := open(e, 100, start(idA))
	e.ClaudeRow(100, idA, "busy")
	mate := func(pid int) {
		e.Proc(pid, 1, "claude", "claude", "--agent-id", "t", "--parent-session-id", idA)
		e.Hook(pid, source("resume", idB))
		e.Hook(pid, claude("tool", idB))
	}
	parent := func(when string, want *string) {
		t.Helper()
		list, err := e.Service.Sessions(ctx, false)
		must(t, err)
		i := slices.IndexFunc(list, func(s localapi.Session) bool { return s.ID == idB })
		if s := list[i]; !reflect.DeepEqual(s.Parent, want) || s.Addressable != (want == nil) {
			t.Errorf("%s: %+v, want the parent %v", when, s, want)
		}
	}
	turnEnds := func(when string, stop localapi.HookRequest) {
		t.Helper()
		e.Hook(100, claude("tool", idA))
		e.Hook(100, stop)
		e.Clock.Advance(3 * time.Second)
		if got := stateOf(t, e, 100); got != localapi.StateIdle {
			t.Errorf("%s: the lead is %q after its turn, want idle", when, got)
		}
	}
	mate(200)
	parent("a teammate", new(leader.Address))
	e.Kill(200)
	open(e, 300, source("resume", idB))
	parent("resumed by a person", nil)
	if who, err := e.Service.Whoami(ctx, callerOf(t, e, 300)); err != nil || who.Parent != nil || who.Address != "claude:"+idB {
		t.Errorf("%+v, %v; want no parent", who, err)
	}
	turnEnds("resumed by a person", claude("stop", idA))
	e.Service = localhub.New(o)
	must(t, e.Service.Recall(ctx))
	turnEnds("a new hub", background(idA)) // Claude names a teammate also when it has ended

	e.Kill(300)
	mate(400)
	parent("a teammate again", new(leader.Address))
}

// It is linked at its first hook, which for a resumed one is the start: until its next one
// the lead would have no teammate, also for a hub that starts in between.
func TestTeammateIsLinkedAtItsStart(t *testing.T) {
	mate := func(e *testhub.LocalEnv, pid int, r localapi.HookRequest) {
		e.Proc(pid, 1, "claude", "claude", "--agent-id", "t", "--parent-session-id", idA)
		e.Hook(pid, r)
	}
	linked := func(t *testing.T, e *testhub.LocalEnv, lead string) {
		t.Helper()
		if n := e.Count(`SELECT count(*) FROM local_sessions WHERE session_id = ? AND parent_peer_id = ? AND parent_via = 'teammate'`, idB, lead); n != 1 {
			t.Errorf("%d links to the lead, want 1", n)
		}
	}
	t.Run("resumed by a person in between", func(t *testing.T) {
		var o localhub.Options
		e := testhub.StartLocal(t, func(opts *localhub.Options) { o = *opts })
		lead := open(e, 100, start(idA))
		e.ClaudeRow(100, idA, "busy")
		mate(e, 200, source("resume", idB))
		e.Kill(200)
		open(e, 300, source("resume", idB))
		e.Kill(300)
		mate(e, 400, source("resume", idB))
		linked(t, e, lead.Peer)
		e.Service = localhub.New(o)
		must(t, e.Service.Recall(ctx))
		e.Hook(100, claude("tool", idA))
		e.Hook(100, claude("stop", idA))
		e.Clock.Advance(3 * time.Second)
		if got := stateOf(t, e, 100); got != localapi.StateIdle {
			t.Errorf("the lead is %q after its turn, want idle", got)
		}
	})
	t.Run("registered before its lead", func(t *testing.T) {
		e := testhub.StartLocal(t)
		mate(e, 200, start(idB))
		e.Kill(200)
		lead := open(e, 100, start(idA))
		mate(e, 400, source("resume", idB))
		linked(t, e, lead.Peer)
	})
	// The hook that links it can change something else about it too. One transaction writes
	// both: after a second one that fails, no later hook would tell the lead's state of it.
	t.Run("registered before its lead, and its folder changes", func(t *testing.T) {
		e := testhub.StartLocal(t)
		e.Proc(100, 1, "claude")
		mate(e, 200, start(idB))
		e.ClaudeRow(100, idA, "busy")
		lead := e.Hook(100, start(idA))
		_, err := e.Hub.DB.Exec(`CREATE TRIGGER once BEFORE UPDATE OF parent_peer_id ON local_sessions
			WHEN OLD.parent_peer_id IS NOT NULL BEGIN SELECT RAISE(ABORT, 'linked again'); END`)
		must(t, err)
		moved := claude("tool", idB)
		moved.Cwd = "/work/moved"
		e.Hook(200, moved)
		linked(t, e, lead.Peer)
		if n := e.Service.Mates(100); n != 1 {
			t.Errorf("the lead has %d teammates, want 1", n)
		}
	})
	// Doubt tracks the lead process that started this teammate, whatever parent
	// the record already stores: L is doubted, P is not, and the stored link stays.
	t.Run("existing non-teammate link never changes", func(t *testing.T) {
		for _, via := range []string{"ancestry", "token"} {
			t.Run("parent_via="+via, func(t *testing.T) {
				e := testhub.StartLocal(t)
				e.Proc(100, 1, "claude")
				e.ClaudeRow(100, idA, "idle")
				parentP := e.Hook(100, start(idA))

				e.Proc(101, 1, "claude")
				e.ClaudeRow(101, idC, "busy")
				e.Hook(101, start(idC))

				e.Proc(200, 1, "claude")
				e.ClaudeRow(200, idB, "idle")
				child := e.Hook(200, start(idB))
				_, err := e.Hub.DB.Exec(`UPDATE local_sessions SET parent_peer_id = ?, parent_via = ? WHERE peer_id = ?`,
					parentP.Peer, via, child.Peer)
				must(t, err)

				e.Kill(200)
				e.Proc(300, 1, "claude", "claude", "--agent-id", "t", "--parent-session-id", idC)
				e.ClaudeRow(300, idB, "busy")
				e.Hook(300, source("resume", idB))
				e.Hook(300, claude("tool", idB))

				got := text(t, e, `SELECT coalesce(parent_peer_id, '') || ' ' || coalesce(parent_via, '') FROM local_sessions WHERE peer_id = ?`, child.Peer)
				if want := parentP.Peer + " " + via; got != want {
					t.Errorf("existing %s link changed: got %q, want %q", via, got, want)
				}
				if n := e.Service.Mates(101); n != 1 {
					t.Errorf("lead L (101) has %d teammates, want 1", n)
				}
				if n := e.Service.Mates(100); n != 0 {
					t.Errorf("stored parent P (100) has %d teammates, want 0", n)
				}
			})
		}
	})
	t.Run("write failure then retry", func(t *testing.T) {
		for _, changeDetails := range []bool{false, true} {
			name := "rec==before"
			if changeDetails {
				name = "rec!=before"
			}
			t.Run(name, func(t *testing.T) {
				e := testhub.StartLocal(t)
				e.Proc(100, 1, "claude")
				mate(e, 200, start(idB))
				e.ClaudeRow(100, idA, "busy")
				lead := e.Hook(100, start(idA))

				_, err := e.Hub.DB.Exec(`CREATE TABLE fail_once (armed INT NOT NULL) STRICT; INSERT INTO fail_once VALUES (1);
					CREATE TRIGGER block_link BEFORE UPDATE ON local_sessions
					WHEN (SELECT armed FROM fail_once) = 1
					BEGIN SELECT RAISE(ABORT, 'injected write error'); END`)
				must(t, err)

				req := claude("tool", idB)
				if changeDetails {
					req.Cwd = "/work/changed"
				}
				if _, err := e.Service.Hook(ctx, 200, req); err == nil {
					t.Fatal("expected injected write failure on hook 2")
				}
				if n := e.Service.Mates(100); n != 1 { // which needs no link
					t.Errorf("after failed write: Mates(100) = %d, want 1", n)
				}

				_, err = e.Hub.DB.Exec(`UPDATE fail_once SET armed = 0; DROP TRIGGER block_link;
					CREATE TABLE link_writes (n INT NOT NULL) STRICT; INSERT INTO link_writes VALUES (0);
					CREATE TRIGGER count_link AFTER UPDATE OF parent_peer_id ON local_sessions
					WHEN NEW.parent_peer_id IS NOT NULL
					BEGIN UPDATE link_writes SET n = n + 1; END`)
				must(t, err)

				e.Hook(200, req)
				if writes := e.Count(`SELECT n FROM link_writes`); writes != 1 {
					t.Errorf("link writes = %d, want 1", writes)
				}
				linked(t, e, lead.Peer)
				if n := e.Service.Mates(100); n != 1 {
					t.Errorf("the lead has %d teammates, want 1", n)
				}
			})
		}
	})
	t.Run("failing read behind the commit still doubts the lead", func(t *testing.T) {
		for _, existing := range []bool{false, true} {
			name := "new teammate"
			if existing {
				name = "existing unlinked teammate"
			}
			t.Run(name, func(t *testing.T) {
				e := testhub.StartLocal(t)
				e.Proc(100, 1, "claude")
				if existing {
					mate(e, 200, start(idB))
				}
				e.ClaudeRow(100, idA, "busy")
				lead := e.Hook(100, start(idA))

				// Close the read pool during register()'s transaction (the second Now()
				// call in Hook) so the write commits on Writer while any post-commit
				// read on Hub.DB fails.
				now, calls := e.Hub.Now, 0
				e.Hub.Now = func() time.Time {
					calls++
					if calls == 2 {
						_ = e.Hub.DB.DB.Close()
					}
					return now()
				}
				req := start(idB)
				if existing {
					req = claude("tool", idB)
					req.Cwd = "/work/moved"
				} else {
					e.Proc(200, 1, "claude", "claude", "--agent-id", "t", "--parent-session-id", idA)
				}
				if _, err := e.Service.Hook(ctx, 200, req); err != nil {
					t.Fatalf("Hook failed on post-commit read: %v", err)
				}
				var gotParent string
				must(t, e.Hub.DB.Writer.QueryRow(`SELECT coalesce(parent_peer_id, '') FROM local_sessions WHERE session_id = ?`, idB).Scan(&gotParent))
				if gotParent != lead.Peer {
					t.Errorf("parent = %q, want %q", gotParent, lead.Peer)
				}
				if n := e.Service.Mates(100); n != 1 {
					t.Errorf("the lead has %d teammates, want 1", n)
				}
			})
		}
		t.Run("resumed already-linked teammate", func(t *testing.T) {
			e := testhub.StartLocal(t)
			e.Proc(100, 1, "claude")
			e.ClaudeRow(100, idA, "busy")
			lead := e.Hook(100, start(idA))

			e.Proc(200, 1, "claude", "claude", "--agent-id", "m1", "--parent-session-id", idA)
			e.ClaudeRow(200, idB, "busy")
			e.Hook(200, start(idB))
			if n := e.Service.Mates(100); n != 1 {
				t.Fatalf("after initial link: Mates(100) = %d, want 1", n)
			}

			// End pid 200 and let lead go idle once so dead mate clears from lead's mates.
			e.Kill(200)
			e.ClaudeRow(100, idA, "idle")
			if _, err := e.Service.Sessions(ctx, false); err != nil {
				t.Fatal(err)
			}
			if n := e.Service.Mates(100); n != 0 {
				t.Fatalf("after dead mate cleared: Mates(100) = %d, want 0", n)
			}
			e.ClaudeRow(100, idA, "busy")

			// New teammate pid 300 resumes the already-linked conversation while a
			// transient read error hits Hub.DB.DB right after register() enters its tx.
			e.Proc(300, 1, "claude", "claude", "--agent-id", "m1", "--parent-session-id", idA)
			e.ClaudeRow(300, idB, "busy")
			closedDB, err := sql.Open("sqlite", ":memory:")
			must(t, err)
			_ = closedDB.Close()

			origReadDB, origNow, calls := e.Hub.DB.DB, e.Hub.Now, 0
			e.Hub.Now = func() time.Time {
				calls++
				if calls == 2 {
					e.Hub.DB.DB = closedDB
				}
				return origNow()
			}
			_, err1 := e.Service.Hook(ctx, 300, source("resume", idB))
			e.Hub.DB.DB = origReadDB
			e.Hub.Now = origNow

			var dbPID int
			var dbParent string
			must(t, e.Hub.DB.QueryRow(`SELECT pid, coalesce(parent_peer_id, '') FROM local_sessions WHERE session_id = ?`, idB).Scan(&dbPID, &dbParent))
			if dbPID != 300 || dbParent != lead.Peer {
				t.Errorf("DB pid=%d parent=%q, want 300 and %q", dbPID, dbParent, lead.Peer)
			}
			e.Hook(300, claude("tool", idB))
			if err1 != nil {
				t.Errorf("Hook 1 failed on post-commit read: %v", err1)
			}
			if n := e.Service.Mates(100); n != 1 {
				t.Errorf("Mates(100) = %d, want 1", n)
			}
		})
		t.Run("resumed teammate with non-teammate link", func(t *testing.T) {
			e := testhub.StartLocal(t)
			e.Proc(100, 1, "claude")
			e.ClaudeRow(100, idA, "idle")
			parentP := e.Hook(100, start(idA))

			e.Proc(101, 1, "claude")
			e.ClaudeRow(101, idC, "busy")
			e.Hook(101, start(idC))

			e.Proc(200, 1, "claude")
			e.ClaudeRow(200, idB, "idle")
			child := e.Hook(200, start(idB))
			_, err := e.Hub.DB.Exec(`UPDATE local_sessions SET parent_peer_id = ?, parent_via = 'ancestry' WHERE peer_id = ?`,
				parentP.Peer, child.Peer)
			must(t, err)

			e.Kill(200)
			e.Proc(300, 1, "claude", "claude", "--agent-id", "m1", "--parent-session-id", idC)
			e.ClaudeRow(300, idB, "busy")
			closedDB, err := sql.Open("sqlite", ":memory:")
			must(t, err)
			_ = closedDB.Close()

			origReadDB, origNow, calls := e.Hub.DB.DB, e.Hub.Now, 0
			e.Hub.Now = func() time.Time {
				calls++
				if calls == 2 {
					e.Hub.DB.DB = closedDB
				}
				return origNow()
			}
			_, err1 := e.Service.Hook(ctx, 300, source("resume", idB))
			e.Hub.DB.DB = origReadDB
			e.Hub.Now = origNow

			if err1 != nil {
				t.Errorf("Hook 1 failed on post-commit read: %v", err1)
			}
			if n := e.Service.Mates(101); n != 1 {
				t.Errorf("lead L (101) has %d teammates, want 1", n)
			}
			if n := e.Service.Mates(100); n != 0 {
				t.Errorf("stored parent P (100) has %d teammates, want 0", n)
			}
			got := text(t, e, `SELECT coalesce(parent_peer_id, '') || ' ' || coalesce(parent_via, '') FROM local_sessions WHERE peer_id = ?`, child.Peer)
			if want := parentP.Peer + " ancestry"; got != want {
				t.Errorf("existing ancestry link changed: got %q, want %q", got, want)
			}
		})
	})
	t.Run("stale link does not stamp a person session", func(t *testing.T) {
		e := testhub.StartLocal(t)
		mate(e, 200, start(idB))

		e.Proc(100, 1, "claude")
		e.ClaudeRow(100, idA, "busy")
		e.Hook(100, start(idA))

		// Hold the write lock while a tool hook from unlinked teammate 200 reads
		// the snapshot and lead, then waits on s.write(s.link). Before releasing,
		// simulate a person resuming idB in process 300 (role='session').
		enteredTx := make(chan struct{})
		releaseTx := make(chan struct{})
		txDone := make(chan error, 1)
		go func() {
			txDone <- e.Hub.DB.Tx(ctx, func(tx *sql.Tx) error {
				close(enteredTx)
				<-releaseTx
				_, err := tx.Exec(`UPDATE local_sessions SET role = 'session', pid = 300, parent_peer_id = NULL, parent_via = NULL WHERE session_id = ?`, idB)
				return err
			})
		}()
		<-enteredTx

		hookEntered := make(chan struct{})
		origNow := e.Hub.Now
		var signaled atomic.Bool
		e.Hub.Now = func() time.Time {
			if signaled.CompareAndSwap(false, true) {
				close(hookEntered)
			}
			return origNow()
		}
		hookDone := make(chan error, 1)
		go func() {
			_, err := e.Service.Hook(ctx, 200, claude("tool", idB))
			hookDone <- err
		}()
		<-hookEntered
		time.Sleep(150 * time.Millisecond)
		close(releaseTx)
		must(t, <-txDone)
		must(t, <-hookDone)
		e.Hub.Now = origNow

		var role, parent, via string
		must(t, e.Hub.DB.QueryRow(`SELECT role, coalesce(parent_peer_id, ''), coalesce(parent_via, '') FROM local_sessions WHERE session_id = ?`, idB).Scan(&role, &parent, &via))
		if role != "session" || parent != "" || via != "" {
			t.Errorf("after race: role=%q parent=%q via=%q, want session with no link", role, parent, via)
		}
		if n := e.Service.Mates(100); n != 0 {
			t.Errorf("after race: Mates(100) = %d, want 0", n)
		}
	})
}

// execAs turns process pid into another client, as exec does: the pid and the
// start time stay.
func execAs(t *testing.T, e *testhub.LocalEnv, pid int, client string) {
	t.Helper()
	before, _ := e.Tree.ID(pid)
	dir := filepath.Join(e.Tree.Root, strconv.Itoa(pid))
	must(t, os.WriteFile(filepath.Join(dir, "comm"), []byte(client+"\n"), 0o600))
	must(t, os.WriteFile(filepath.Join(dir, "cmdline"), []byte(client+"\x00"), 0o600))
	e.Exe(pid, "/usr/bin/"+client)
	if now, _ := e.Tree.ID(pid); now != before || e.Tree.Client(pid) != client {
		t.Fatalf("%+v is %q, want %+v and %s", now, e.Tree.Client(pid), before, client)
	}
}

func TestExecOfAnotherClient(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(100, 1, "claude")
	e.Proc(101, 100, "bash")
	refused := func(callers ...localapi.Caller) {
		t.Helper()
		for _, as := range callers {
			if c, err := e.Service.Caller(ctx, 101, as); codeOf(err) != "session_not_registered" {
				t.Errorf("%s: %+v, %v; want session_not_registered", as, c, err)
			}
		}
	}
	ended := func(peer string) {
		t.Helper()
		if n := e.Count(`SELECT count(*) FROM local_sessions WHERE peer_id = ? AND ended_at IS NOT NULL`, peer); n != 1 {
			t.Errorf("the record of %s has not ended", peer)
		}
	}
	first := e.Hook(100, start(idA)).Peer

	execAs(t, e, 100, "agy")
	e.AgyLock(100, idA) // not even the same id makes it the same session
	refused(localapi.CallerShell, localapi.CallerAgyMCP(idA, idA))
	e.AgyLock(100, idB)
	refused(localapi.CallerShell, localapi.CallerAgyMCP(idB, idB))
	second := e.Hook(101, agy("session-start", idB))
	if !second.Registered || second.Peer == first || second.Address != "agy:"+idB {
		t.Errorf("agy's first hook: %+v, want a new peer with agy:%s", second, idB)
	}
	ended(first)
	wantCurrent(t, e, 101, second.Peer, "agy:"+idB)

	execAs(t, e, 100, "claude")
	refused(localapi.CallerShell, localapi.CallerClaudeMCP)
	silent(t, e, 101, claude("tool", idB))
	if r := e.Hook(101, source("resume", idA)); r.Peer != first {
		t.Errorf("Claude resumed its session with peer %s, want %s", r.Peer, first)
	}
	ended(second.Peer)
	wantCurrent(t, e, 101, first, "claude:"+idA)
}

// Only the arguments tell a teammate and a headless run. When they cannot be
// read, the session still registers, but nothing may count on it being
// interactive.
func TestArguments(t *testing.T) {
	e := testhub.StartLocal(t)
	for pid, c := range map[int]struct {
		argv     []string
		headless int
	}{
		100: {[]string{"claude"}, 0},
		200: {[]string{"claude", "-p", "x"}, 1},
		300: {[]string{"claude", "", "", ""}, 1}, // overwritten
	} {
		e.Proc(pid, 1, "claude", c.argv...)
		id := "s-" + strconv.Itoa(pid)
		if r := e.Hook(pid, start(id)); !r.Registered {
			t.Errorf("%q: %+v", c.argv, r)
		}
		if got := e.Count(`SELECT headless FROM local_sessions WHERE session_id = ?`, id); got != c.headless {
			t.Errorf("%q: headless %d, want %d", c.argv, got, c.headless)
		}
	}
	// What was read once holds as long as the process runs.
	must(t, os.WriteFile(filepath.Join(e.Tree.Root, "100/cmdline"), nil, 0o600))
	if e.Wrote(func() { e.Hook(100, claude("prompt", "s-100")) }) {
		t.Error("a failed read of the arguments changed the record")
	}
}

func TestExclude(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(100, 1, "claude")
	e.Proc(101, 100, "bash")
	peer := e.Hook(100, start(idA)).Peer
	out := localapi.ExcludeRequest{Client: "claude", SessionID: idA}
	must(t, e.Service.Exclude(ctx, 100, out))
	if n := e.Count(`SELECT count(*) FROM local_sessions WHERE peer_id = ? AND ended_at IS NOT NULL`, peer); n != 1 {
		t.Error("the record has not ended")
	}
	for _, as := range []localapi.Caller{localapi.CallerShell, localapi.CallerClaudeMCP} {
		if _, err := e.Service.Caller(ctx, 101, as); codeOf(err) != "opted_out" {
			t.Errorf("%s: %v, want opted_out", as, err)
		}
	}
	tx, err := e.Hub.DB.Begin() // holds the write lock
	must(t, err)
	if e.Wrote(func() { must(t, e.Service.Exclude(ctx, 100, out)) }) {
		t.Error("a second identical call wrote to the database")
	}
	must(t, tx.Rollback())
	silent(t, e, 100, start(idA))
	silent(t, e, 100, claude("prompt", idB))

	must(t, e.Service.Exclude(ctx, 100, localapi.ExcludeRequest{Client: "claude", SessionID: idB}))
	if n := e.Count(`SELECT count(*) FROM local_excluded WHERE pid = 100 AND session_id = ?`, idB); n != 1 {
		t.Error("the exclusion does not name the session's new id")
	}
	must(t, e.Service.EndGone(ctx))
	if n := e.Count(`SELECT count(*) FROM local_excluded`); n != 1 {
		t.Errorf("%d exclusions while the process runs, want 1", n)
	}
	e.Kill(100)
	must(t, e.Service.EndGone(ctx))
	if n := e.Count(`SELECT count(*) FROM local_excluded`); n != 0 {
		t.Errorf("%d exclusions after the process has gone, want none", n)
	}

	e.Proc(300, 1, "agy")
	e.AgyLock(300, idC)
	e.Hook(300, agy("prompt", idC))
	must(t, e.Service.Exclude(ctx, 300, localapi.ExcludeRequest{Client: "agy", SessionID: idC}))
	if _, err := e.Service.Caller(ctx, 300, localapi.CallerAgyMCP(idC, idC)); codeOf(err) != "opted_out" {
		t.Errorf("agy: %v, want opted_out", err)
	}
	execAs(t, e, 300, "claude") // not even the same id makes it the same session
	must(t, e.Service.Exclude(ctx, 300, localapi.ExcludeRequest{Client: "claude", SessionID: idC}))
	if n := e.Count(`SELECT count(*) FROM local_excluded WHERE pid = 300 AND client = 'claude' AND session_id = ?`, idC); n != 1 {
		t.Error("the exclusion does not name the session's new client")
	}
}

func TestParallelRegistration(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(100, 1, "claude")
	var wg sync.WaitGroup
	peers := make([]string, 20)
	for i := range peers {
		wg.Go(func() {
			r, err := e.Service.Hook(ctx, 100, claude("prompt", idA))
			if err != nil || !r.Registered {
				t.Errorf("%+v, %v", r, err)
			}
			peers[i] = r.Peer
		})
	}
	wg.Wait()
	if n := len(slices.Compact(peers)); n != 1 {
		t.Errorf("%d peers were named, want 1", n)
	}
	if records, all := e.Count(`SELECT count(*) FROM local_sessions`), e.Count(`SELECT count(*) FROM peers`); records != 1 || all != 1 {
		t.Errorf("%d records and %d peers, want 1 and 1", records, all)
	}
}

// Several read that the session is stopped, but only one may bring it back.
func TestParallelResume(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(100, 1, "claude")
	stopped := e.Hook(100, start(idA)).Peer
	e.Kill(100)
	const n = 10
	for i := range n {
		e.Proc(200+i, 1, "claude")
	}
	tx, err := e.Hub.DB.Begin() // holds the write lock until several have read
	must(t, err)
	var wg sync.WaitGroup
	peers := make([]string, n)
	for i := range n {
		wg.Go(func() {
			r, err := e.Service.Hook(ctx, 200+i, source("resume", idA))
			if err != nil {
				t.Error(err)
			}
			peers[i] = r.Peer
		})
	}
	time.Sleep(50 * time.Millisecond)
	must(t, tx.Rollback())
	wg.Wait()
	slices.Sort(peers)
	if len(slices.Compact(peers)) != n || !slices.Contains(peers, stopped) {
		t.Errorf("peers %q; want %d different ones, with %s", peers, n, stopped)
	}
	if got := e.Count(`SELECT count(DISTINCT pid) FROM local_sessions WHERE ended_at IS NULL`); got != n {
		t.Errorf("%d processes have a record, want %d", got, n)
	}
}

// A slow /clear must not be overtaken by the hooks after it: a prompt would look
// like a /branch. Nor may a call that gives up let the next one through.
func TestHooksKeepTheirOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := testhub.StartLocal(t)
		e.Proc(100, 1, "claude")
		peer := e.Hook(100, start(idA)).Peer
		proc, _ := e.Tree.ID(100)

		// The next call to read the clock, the /clear, stops there until release.
		release, clock := make(chan struct{}), e.Hub.Now
		var stopped atomic.Bool
		e.Hub.Now = func() time.Time {
			if stopped.CompareAndSwap(false, true) {
				<-release
			}
			return clock()
		}
		type result struct {
			resp localapi.HookResponse
			err  error
			done atomic.Bool
		}
		hook := func(ctx context.Context, r localapi.HookRequest) *result {
			got := new(result)
			go func() {
				got.resp, got.err = e.Service.Hook(ctx, 100, r)
				got.done.Store(true)
			}()
			synctest.Wait() // until it has returned or can only wait
			return got
		}
		cleared := hook(ctx, source("clear", idB))
		gone, cancel := context.WithCancel(ctx)
		gaveUp := hook(gone, claude("prompt", idB))
		cancel()
		synctest.Wait()
		if !gaveUp.done.Load() || !errors.Is(gaveUp.err, context.Canceled) {
			t.Errorf("the call that gave up: returned %v, %v", gaveUp.done.Load(), gaveUp.err)
		}
		late := hook(ctx, claude("tool", idA)) // needs no write, so no lock holds it back
		prompt := hook(ctx, claude("prompt", idB))
		if cleared.done.Load() || late.done.Load() || prompt.done.Load() {
			t.Errorf("returned before the /clear went on: /clear %v, tool %v, prompt %v",
				cleared.done.Load(), late.done.Load(), prompt.done.Load())
		}
		close(release)
		synctest.Wait()
		for _, r := range []*result{cleared, late, prompt} {
			if !r.done.Load() || r.err != nil {
				t.Fatalf("returned %v, %v", r.done.Load(), r.err)
			}
		}
		if cleared.resp.Peer != peer || prompt.resp.Peer != peer {
			t.Errorf("/clear got peer %s and the prompt after it %s, want %s", cleared.resp.Peer, prompt.resp.Peer, peer)
		}
		if late.resp.Registered {
			t.Errorf("a tool hook with the id before the /clear: %+v", late.resp)
		}
		if e.Service.Tail(proc) != nil {
			t.Error("the queue is not empty")
		}
	})
}

func TestRepeatHookWritesNothing(t *testing.T) {
	for _, title := range []string{"", "from the payload"} { // the row has another, and tool hooks bring none
		e := testhub.StartLocal(t)
		e.Proc(100, 1, "claude")
		e.ClaudeRow(100, idA, "busy")
		prompt := claude("prompt", idA)
		prompt.Title = title
		e.Hook(100, prompt)
		repeat := func() {
			e.Clock.Advance(time.Minute)
			for range 10 {
				e.Hook(100, claude("tool", idA))
			}
			if r := e.Hook(100, prompt); !r.Registered {
				t.Errorf("%+v", r)
			}
		}
		if e.Wrote(repeat) {
			t.Errorf("title %q: identical hooks wrote to the database", title)
		}
		file := filepath.Join(e.Paths.Home, ".claude/sessions/100.json")
		row, err := os.ReadFile(file)
		must(t, err)
		for _, n := range []int{len(row) / 2, len(row)} {
			must(t, os.WriteFile(file, row[:n], 0o600))
			if e.Wrote(repeat) {
				t.Errorf("title %q: identical hooks wrote with %d of %d bytes in the row", title, n, len(row))
			}
		}
		tx, err := e.Hub.DB.Begin() // holds the write lock
		must(t, err)
		repeat() // fails if a hook asks for that lock
		must(t, tx.Rollback())
	}
}

// The payload wins over Claude's session row, which lags behind it during /branch.
func TestRowOfAnotherSession(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(100, 1, "claude")
	want := func(id, fields string) {
		t.Helper()
		got := text(t, e, `SELECT cwd || ' ' || version || ' ' || tmux_pane || ' ' || title || ' ' || model
			FROM local_sessions WHERE session_id = ?`, id)
		if got != fields {
			t.Errorf("%s: %q, want %q", id, got, fields)
		}
	}
	hook := func(event, src, id, title, model string) {
		t.Helper()
		r := claude(event, id)
		r.Source, r.Title, r.Model = src, title, model
		e.Hook(100, r)
	}
	hook("session-start", "startup", idA, "", "m-1") // no row yet
	want(idA, "/work/payload    m-1")
	e.ClaudeRow(100, idA, "busy")
	hook("prompt", "", idA, "", "")
	want(idA, "/work/payload 2.1.357 %100 row-100 m-1")

	hook("session-start", "fork", idB, "from the payload", "m-2")
	want(idB, "/work/payload   from the payload m-2")
	e.ClaudeRow(100, idB, "busy")
	hook("tool", "", idB, "", "")
	want(idB, "/work/payload 2.1.357 %100 from the payload m-2")
	hook("prompt", "", idB, "renamed", "")
	want(idB, "/work/payload 2.1.357 %100 renamed m-2")
	e.Hook(100, localapi.HookRequest{Client: "claude", Event: "prompt", SessionID: idB}) // the payload says nothing
	want(idB, "/work/row 2.1.357 %100 row-100 m-2")

	// After /clear the title of the earlier conversation is wrong, and the rest
	// is still that of the process.
	hook("session-start", "clear", idC, "", "")
	want(idC, "/work/payload 2.1.357 %100  m-2")
	e.ClaudeRow(100, idC, "busy")
	hook("tool", "", idC, "", "")
	want(idC, "/work/payload 2.1.357 %100 row-100 m-2")

	// Another process can run another version in another pane.
	e.Kill(100)
	e.Proc(200, 1, "claude")
	e.Hook(200, source("resume", idC))
	want(idC, "/work/payload   row-100 m-2")
}

func TestAgyFields(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(300, 1, "agy")
	e.AgyLock(300, idA)
	r := agy("prompt", idA)
	r.Model, r.ClientDir = "m-1", "/not/from/the/hook"
	e.Hook(300, r)
	got := text(t, e, `SELECT cwd || ' ' || version || ' ' || tmux_pane || ' ' || model || ' ' || client_dir FROM local_sessions`)
	if want := "/work/payload  %7 m-1 " + e.Paths.Home + "/.gemini/antigravity-cli"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
}

func TestLastActivity(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(100, 1, "claude")
	e.Hook(100, start(idA))
	begun := envelope.FormatTime(e.Clock.Now())
	want := func(when, at string) {
		t.Helper()
		if got := text(t, e, `SELECT last_active_at FROM local_sessions`); got != at {
			t.Errorf("%s: %s, want %s", when, got, at)
		}
	}
	later := func(d time.Duration) string {
		e.Clock.Advance(d)
		e.Hook(100, claude("tool", idA))
		return envelope.FormatTime(e.Clock.Now())
	}
	later(10 * time.Minute)
	if e.Wrote(func() { must(t, e.Service.EndGone(ctx)) }) {
		t.Error("the check wrote although nothing is over 10 minutes behind")
	}
	want("10 minutes later", begun)
	at := later(time.Millisecond)
	must(t, e.Service.EndGone(ctx))
	want("over 10 minutes behind", at)

	at = later(time.Minute)
	e.Clock.Advance(time.Minute) // nothing happens in it
	moved := claude("tool", idA)
	moved.Cwd = "/work/elsewhere"
	e.Hook(100, moved)
	want("with another write", envelope.FormatTime(e.Clock.Now()))
	e.Clock.Advance(time.Minute)
	e.Hook(100, moved) // in memory only
	at = envelope.FormatTime(e.Clock.Now())
	e.Clock.Advance(time.Minute)
	e.Kill(100)
	must(t, e.Service.EndGone(ctx))
	want("after its end", at)
	if got, now := text(t, e, `SELECT ended_at FROM local_sessions`), envelope.FormatTime(e.Clock.Now()); got != now {
		t.Errorf("ended at %s, want %s", got, now)
	}
}

// Until the check has run, only memory knows which of two sessions was used last.
func TestResumeTakesTheLastUsed(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(100, 1, "claude")
	e.Proc(200, 1, "claude")
	first := e.Hook(100, start(idA)).Peer
	e.Clock.Advance(time.Minute)
	e.Hook(200, source("resume", idA))
	e.Clock.Advance(time.Minute)
	e.Hook(100, claude("tool", idA))
	e.Kill(100)
	e.Kill(200)
	e.Proc(300, 1, "claude")
	if got := e.Hook(300, source("resume", idA)).Peer; got != first {
		t.Errorf("resumed %s, want %s, which was used last", got, first)
	}
}

func TestEndGoneNeedsEvidence(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(100, 1, "claude")
	e.Proc(400, 1, "bash")
	peer := e.Hook(100, start(idA)).Peer
	if _, err := e.Service.Caller(ctx, 400, localapi.CallerShell); err != nil { // makes the terminal's record
		t.Fatal(err)
	}
	stat := filepath.Join(e.Tree.Root, "100/stat")
	must(t, errors.Join(os.Rename(stat, stat+".old"), os.Mkdir(stat, 0o700))) // cannot be read
	must(t, e.Service.EndGone(ctx))
	if n := e.Count(`SELECT count(*) FROM local_sessions WHERE ended_at IS NOT NULL`); n != 0 {
		t.Errorf("%d records ended, want none: one process cannot be read, and the terminal has none", n)
	}
	must(t, errors.Join(os.Remove(stat), os.Rename(stat+".old", stat)))
	wantCurrent(t, e, 100, peer, "claude:"+idA)
	e.Proc(100, 1, "bash") // the pid is used again
	must(t, e.Service.EndGone(ctx))
	if n := e.Count(`SELECT count(*) FROM local_sessions WHERE ended_at IS NOT NULL`); n != 1 {
		t.Errorf("%d records ended, want 1", n)
	}
}

// A session can be resumed between the check's look at its process and its write.
func TestEndGoneSparesAResumedSession(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(100, 1, "claude")
	peer := e.Hook(100, start(idA)).Peer
	e.Kill(100)
	e.Proc(200, 1, "claude")
	proc, _ := e.Tree.ID(200)
	tx, err := e.Hub.DB.Begin() // holds the write lock
	must(t, err)
	done := make(chan error, 1)
	go func() { done <- e.Service.EndGone(ctx) }()
	time.Sleep(50 * time.Millisecond) // it has seen that 100 is gone
	_, err = tx.Exec(`UPDATE local_sessions SET pid = ?, proc_start = ? WHERE peer_id = ?`, proc.PID, proc.Start, peer)
	must(t, errors.Join(err, tx.Commit()))
	must(t, <-done)
	wantCurrent(t, e, 200, peer, "claude:"+idA)
}

// Parked waits hang on the peer and on the process.
func TestChangesNotify(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(100, 1, "claude")
	proc, _ := e.Tree.ID(100)
	fires := func(key string, f func()) bool {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		ch := e.Hub.Log.Wait(ctx, []string{key})
		f()
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}
	var peer string
	moved := claude("prompt", idB)
	moved.Cwd = "/work/elsewhere"
	for _, c := range []struct {
		name string
		do   func()
		want bool
	}{
		{"a new record", func() { peer = e.Hook(100, start(idA)).Peer }, true},
		{"a new id", func() { e.Hook(100, source("clear", idB)) }, true},
		{"nothing new", func() { e.Hook(100, claude("prompt", idB)) }, false},
		{"another directory", func() { e.Hook(100, moved) }, false},
		{"another record", func() { e.Hook(100, source("fork", idC)) }, true},
		{"back again", func() { e.Hook(100, source("resume", idB)) }, true},
		{"an exclusion", func() {
			must(t, e.Service.Exclude(ctx, 100, localapi.ExcludeRequest{Client: "claude", SessionID: idB}))
		}, true},
	} {
		var byPeer bool
		key := peer
		byProc := fires(proc.Key(), func() { byPeer = fires(key, c.do) })
		if byProc != c.want || key != "" && byPeer != c.want {
			t.Errorf("%s: process %v, peer %v; want %v", c.name, byProc, byPeer, c.want)
		}
	}
	e.Proc(200, 1, "claude")
	second := e.Hook(200, start("second")).Peer
	e.Kill(200)
	if !fires(second, func() { must(t, e.Service.EndGone(ctx)) }) {
		t.Error("the end of a session notified nobody")
	}
}

func TestHookRefusals(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(100, 1, "claude")
	for _, c := range []struct {
		pid         int
		change      func(*localapi.HookRequest)
		code, field string
	}{
		{100, func(r *localapi.HookRequest) { r.Client = "codex" }, "invalid_value", "client"},
		{100, func(r *localapi.HookRequest) { r.Event = "Stop" }, "invalid_value", "event"},
		{100, func(r *localapi.HookRequest) { r.SessionID = "a:b" }, "invalid_value", "session_id"},
		{100, func(r *localapi.HookRequest) { r.Client = "agy" }, "caller_unknown", ""},
		{0, func(*localapi.HookRequest) {}, "caller_unknown", ""},
	} {
		r := start(idA)
		c.change(&r)
		_, err := e.Service.Hook(ctx, c.pid, r)
		var refused *hub.APIError
		if !errors.As(err, &refused) || refused.Code != c.code || c.field != "" && refused.Details["field"] != c.field {
			t.Errorf("%+v: %v, want %s %s", r, err, c.code, c.field)
		}
	}
	if err := e.Service.Exclude(ctx, 100, localapi.ExcludeRequest{Client: "claude", SessionID: "a b"}); codeOf(err) != "invalid_value" {
		t.Errorf("Exclude: %v", err)
	}
	if n := e.Count(`SELECT (SELECT count(*) FROM local_sessions) + (SELECT count(*) FROM local_excluded)`); n != 0 {
		t.Errorf("%d rows after refusals", n)
	}
}

// The scan of the hosts stage adds sessions and never changes one.
func TestScanRegistersOnly(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(100, 1, "claude")
	idle := envelope.FormatTime(e.Clock.Now().Add(-240 * time.Hour))
	peer, err := e.Service.Scan(ctx, 100, idA, idle)
	must(t, err)
	if got := text(t, e, `SELECT found_by || ' ' || last_active_at FROM local_sessions WHERE peer_id = ?`, peer); got != "scan "+idle {
		t.Errorf("%q, want the scan and its time", got)
	}
	if r := e.Hook(100, claude("prompt", idA)); r.Peer != peer {
		t.Errorf("the first hook got peer %s, want %s", r.Peer, peer)
	}
	if again, err := e.Service.Scan(ctx, 100, idB, idle); err != nil || again != peer {
		t.Errorf("a scan with another id: %s, %v", again, err)
	}
	wantCurrent(t, e, 100, peer, "claude:"+idA)

	// An id from before a /clear comes back with a hook only.
	e.Hook(100, source("clear", idB))
	e.Kill(100)
	e.Proc(200, 1, "claude")
	if found, err := e.Service.Scan(ctx, 200, idA, idle); err != nil || found != "" {
		t.Errorf("a scan with an earlier id: %q, %v", found, err)
	}
	if found, err := e.Service.Scan(ctx, 200, idB, idle); err != nil || found != peer {
		t.Errorf("a scan with the current id: %q, %v; want %s", found, err, peer)
	}
}

func TestNames(t *testing.T) {
	seen := map[string]bool{}
	for range 200 {
		name := localhub.NewName()
		if !regexp.MustCompile(`^[a-z]+-[a-z]+-[a-z0-9]{4}$`).MatchString(name) || seen[name] {
			t.Errorf("%q: malformed, or not the first", name)
		}
		seen[name] = true
	}
}

// A long deletion must not hold up the check for ended sessions.
func TestRunWhileItDeletes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := testhub.StartLocal(t)
		e.Proc(100, 1, "claude")
		e.Hook(100, start(idA))
		// The next call to read the clock, the deletion, stops there until release.
		release, clock := make(chan struct{}), e.Hub.Now
		var stopped atomic.Bool
		e.Hub.Now = func() time.Time {
			if stopped.CompareAndSwap(false, true) {
				<-release
			}
			return clock()
		}
		ctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			e.Service.Run(ctx)
		}()
		synctest.Wait()
		if !stopped.Load() {
			t.Fatal("the deletion did not start")
		}
		e.Kill(100)
		time.Sleep(61 * time.Second)
		synctest.Wait()
		if n := e.Count(`SELECT count(*) FROM local_sessions WHERE ended_at IS NOT NULL`); n != 1 {
			t.Error("the session has not ended after a minute")
		}
		close(release)
		cancel()
		<-done
	})
}

func TestRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := testhub.StartLocal(t)
		e.Proc(100, 1, "claude")
		e.Hook(100, start(idA))
		old := func() {
			t.Helper()
			_, err := e.Hub.DB.Exec(`INSERT INTO audit(at, actor, action) VALUES (?, 'test', 'test')`,
				envelope.FormatTime(e.Clock.Now().Add(-hub.LocalRetention-time.Second)))
			must(t, err)
		}
		olds := func() int { return e.Count(`SELECT count(*) FROM audit WHERE actor = 'test'`) }
		// An old row that comes after a newer one stays, and the hub has just written
		// one about its credential.
		_, err := e.Hub.DB.Exec(`DELETE FROM audit`)
		must(t, err)
		ended := func() int { return e.Count(`SELECT count(*) FROM local_sessions WHERE ended_at IS NOT NULL`) }
		old()
		ctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			e.Service.Run(ctx)
		}()
		synctest.Wait()
		if n := olds(); n != 0 {
			t.Error("old rows are not deleted at the start")
		}
		old()
		e.Kill(100)
		time.Sleep(9 * time.Second)
		synctest.Wait()
		if ended() != 0 {
			t.Error("the scan ran before its 10 seconds were over")
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if ended() != 1 || olds() != 1 {
			t.Errorf("after 10 seconds: %d ended and %d old rows, want 1 and 1", ended(), olds())
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		if n := olds(); n != 0 {
			t.Error("old rows are not deleted after an hour")
		}
		cancel()
		<-done
	})
}
