//go:build linux

package localhub_test

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/testhub"
)

// Everything that the list says about a Claude and an agy session, and where it
// comes from.
func TestRecordFields(t *testing.T) {
	e := testhub.StartLocal(t)
	at := func() string { return envelope.FormatTime(e.Clock.Now()) }
	want := func(s localapi.Session) {
		t.Helper()
		if got := only(t, e); !reflect.DeepEqual(got, s) {
			t.Errorf("got  %+v\nwant %+v", got, s)
		}
	}
	e.Proc(100, 1, "claude", "claude", "-p", "x")
	e.ClaudeRow(100, idB, "busy") // another session's, so nothing in it counts
	first := start(idA)
	first.Title, first.Model, first.TmuxPane = "from the payload", "m-1", "%1" // the pane comes from the row
	r := e.Hook(100, first)
	s := localapi.Session{
		Address: "claude:" + idA, Client: "claude", ID: idA, Name: r.Name, Unnamed: true, Title: "from the payload",
		Headless: true, Addressable: true, Cwd: "/work/payload", Model: "m-1", PID: 100, LastActiveAt: at(), Peer: r.Peer,
	}
	want(s)
	e.ClaudeRow(100, idA, "busy")
	e.Hook(100, claude("prompt", idA)) // no title and no model
	s.State, s.Title, s.Version, s.TmuxPane = "working", "row-100", "2.1.357", "%100"
	want(s)
	e.Hook(100, localapi.HookRequest{Client: "claude", Event: "prompt", SessionID: idA}) // no directory either
	s.Cwd = "/work/row"
	want(s)

	e.Clock.Advance(time.Minute)
	e.Kill(100)
	must(t, e.Service.EndGone(ctx))
	s.State, s.EndedAt = "not_running", new(at())
	want(s)

	e = testhub.StartLocal(t)
	e.Proc(300, 1, "agy")
	e.AgyLock(300, idC)
	r = e.Hook(300, agy("prompt", idC))
	want(localapi.Session{
		Address: "agy:" + idC, Client: "agy", ID: idC, Name: r.Name, Unnamed: true, Addressable: true,
		Cwd: "/work/payload", PID: 300, TmuxPane: "%7", LastActiveAt: at(), Peer: r.Peer,
	})
}

func TestSessionsList(t *testing.T) {
	e := testhub.StartLocal(t)
	label := map[string]string{}
	run := func(name string, pid int, id string) {
		label[open(e, pid, source("resume", id)).Peer] = name
	}
	stop := func(pid int) {
		t.Helper()
		e.Kill(pid)
		must(t, e.Service.EndGone(ctx))
	}
	want := func(when string, all bool, names ...string) (list []localapi.Session) {
		t.Helper()
		list, err := e.Service.Sessions(ctx, all)
		must(t, err)
		var got []string
		for _, s := range list {
			got = append(got, label[s.Peer])
			if !s.Unnamed || s.Wake {
				t.Errorf("%s: %+v; want a generated name and no wake route", when, s)
			}
		}
		if !slices.Equal(got, names) {
			t.Errorf("%s: %q, want %q", when, got, names)
		}
		return list
	}

	run("old", 100, idA)
	stop(100)
	e.Clock.Advance(2 * time.Minute)
	run("week", 110, idB)
	stop(110)
	e.Clock.Advance(7*24*time.Hour - time.Minute) // since old stopped: 7 days and a minute
	run("P1", 200, idC)
	run("P2", 210, idD1)
	run("P5", 220, idE)
	run("P6", 230, idE)
	e.Clock.Advance(time.Second)
	e.Hook(200, claude("tool", idC)) // in memory only
	run("late", 240, idD2)
	stop(240)
	run("out", 250, idF)
	e.Proc(400, 1, "bash")
	callerOf(t, e, 400) // makes the terminal's record
	must(t, e.Service.Exclude(ctx, 250, localapi.ExcludeRequest{Client: "claude", SessionID: idF}))

	list := want("default", false, "P1", "P6", "P5", "P2", "late", "week")
	for _, s := range list {
		if name := label[s.Peer]; s.Ambiguous != (name == "P5" || name == "P6") {
			t.Errorf("%s: ambiguous %v", name, s.Ambiguous)
		}
	}
	want("all", true, "P1", "P6", "P5", "P2", "late", "week", "old")

	e.Kill(250) // the exclusion holds for the process
	want("after the excluded process", false, "P1", "P6", "P5", "P2", "out", "late", "week")
}

// The 7 days count from when the session stopped, not from its last activity.
func TestSessionsListSevenDays(t *testing.T) {
	e := testhub.StartLocal(t)
	open(e, 100, start(idA))
	e.Clock.Advance(8 * 24 * time.Hour)
	e.Kill(100)
	must(t, e.Service.EndGone(ctx))
	for _, c := range []struct {
		later  time.Duration
		listed int
	}{{0, 1}, {7 * 24 * time.Hour, 1}, {time.Millisecond, 0}} {
		e.Clock.Advance(c.later)
		if list, err := e.Service.Sessions(ctx, false); err != nil || len(list) != c.listed {
			t.Errorf("%v later: %+v, %v; want %d", c.later, list, err, c.listed)
		}
	}
}

// Opting out also hides the session's record from an earlier run, and its
// children do not name it.
func TestSessionsListLeavesOutExcludedIDs(t *testing.T) {
	e := testhub.StartLocal(t)
	lead := open(e, 100, start(idA))
	e.Proc(110, 1, "claude", "claude", "--agent-id", "t", "--parent-session-id", idA)
	e.Hook(110, start(idB))
	child := open(e, 120, start(idF))
	setParent(t, e, child.Peer, lead.Peer)
	e.Proc(130, 1, "agy")
	e.AgyLock(130, idC)
	e.Hook(130, agy("prompt", idC))
	e.Kill(100)
	e.Kill(130)

	check := func(when string, parent *string, parentPeer string, ids ...string) {
		t.Helper()
		for _, all := range []bool{false, true} {
			list, err := e.Service.Sessions(ctx, all)
			must(t, err)
			var got []string
			for _, s := range list {
				got = append(got, s.ID)
				if (s.ID == idB || s.ID == idF) && (!reflect.DeepEqual(s.Parent, parent) || s.ParentPeer != parentPeer) {
					t.Errorf("%s: %s has parent %v with peer %q, want %v with %q", when, s.ID, s.Parent, s.ParentPeer, parent, parentPeer)
				}
			}
			slices.Sort(got)
			if !slices.Equal(got, ids) {
				t.Errorf("%s, all %v: %q, want %q", when, all, got, ids)
			}
		}
		if w, err := e.Service.Whoami(ctx, callerOf(t, e, 120)); err != nil || !reflect.DeepEqual(w.Parent, parent) {
			t.Errorf("%s: the child is told of parent %v, %v; want %v", when, w.Parent, err, parent)
		}
	}
	check("before", new("claude:"+idA), lead.Peer, idA, idB, idC, idF)
	e.Proc(200, 1, "claude")
	must(t, e.Service.Exclude(ctx, 200, localapi.ExcludeRequest{Client: "claude", SessionID: idA}))
	e.Proc(210, 1, "agy")
	must(t, e.Service.Exclude(ctx, 210, localapi.ExcludeRequest{Client: "agy", SessionID: idC}))
	check("opted out", nil, "", idB, idF)
	e.Kill(200)
	e.Kill(210)
	check("after the processes that opted out", new("claude:"+idA), lead.Peer, idA, idB, idC, idF)
}

// Ambiguous says that the address would be refused.
func TestSessionsListAmbiguous(t *testing.T) {
	e := testhub.StartLocal(t)
	open(e, 900, start(idF))
	open(e, 100, start(idE))
	open(e, 200, source("resume", idE))
	e.Proc(300, 1, "agy") // the same id, but not the same address
	e.AgyLock(300, idE)
	e.Hook(300, agy("prompt", idE))
	caller := callerOf(t, e, 900)
	for stopped, pid := range []int{0, 200, 100} {
		if pid != 0 {
			e.Kill(pid)
		}
		list, err := e.Service.Sessions(ctx, false)
		must(t, err)
		for _, s := range list {
			_, _, err := e.Service.Resolve(ctx, caller, s.Address)
			if s.Ambiguous != (codeOf(err) == "ambiguous_address") || s.Ambiguous != (s.Address == "claude:"+idE && stopped != 1) {
				t.Errorf("%d of 2 stopped: %s of process %d has ambiguous %v, and resolves with %v", stopped, s.Address, s.PID, s.Ambiguous, err)
			}
		}
	}
}

func TestParentInListAndWhoami(t *testing.T) {
	e := testhub.StartLocal(t)
	lead := open(e, 100, start(idA))
	e.Proc(200, 1, "claude", "claude", "--agent-id", "t", "--parent-session-id", idA)
	e.Hook(200, start(idB))
	e.Hook(100, source("clear", idC))
	child := open(e, 300, start(idF))
	setParent(t, e, child.Peer, lead.Peer)

	list, err := e.Service.Sessions(ctx, false)
	must(t, err)
	if len(list) != 3 {
		t.Fatalf("%d sessions, want 3", len(list))
	}
	for _, s := range list {
		parent, parentPeer := new("claude:"+idC), lead.Peer
		if s.ID == idC {
			parent, parentPeer = nil, ""
		}
		if !reflect.DeepEqual(s.Parent, parent) || s.ParentPeer != parentPeer {
			t.Errorf("%s: parent %v with peer %q, want %v with %q", s.ID, s.Parent, s.ParentPeer, parent, parentPeer)
		}
		if s.Addressable != (s.ID != idB) {
			t.Errorf("%s: addressable %v; only a teammate is not", s.ID, s.Addressable)
		}
	}

	e.Proc(400, 1, "bash")
	leadIs := localapi.Whoami{API: 1, Address: "claude:" + idC, Name: lead.Name, Client: "claude"}
	for pid, want := range map[int]localapi.Whoami{
		100: leadIs,
		200: leadIs, // a teammate acts for its lead
		300: {API: 1, Address: "claude:" + idF, Name: child.Name, Client: "claude", Parent: new("claude:" + idC)},
		400: {API: 1, Address: "terminal", Name: "terminal", Client: "terminal"},
	} {
		if got, err := e.Service.Whoami(ctx, callerOf(t, e, pid)); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("process %d is %+v, %v; want %+v", pid, got, err, want)
		}
	}
}

func TestResumeBringsItBack(t *testing.T) {
	e := testhub.StartLocal(t)
	before := open(e, 100, start(idA))
	e.Kill(100)
	must(t, e.Service.EndGone(ctx))
	e.Clock.Advance(8 * 24 * time.Hour)
	if list, err := e.Service.Sessions(ctx, false); err != nil || len(list) != 0 {
		t.Errorf("after 8 days: %+v, %v; want nothing", list, err)
	}
	open(e, 200, source("resume", idA))
	if s := only(t, e); s.Peer != before.Peer || s.Name != before.Name || s.PID != 200 || s.State == localapi.StateNotRunning || s.EndedAt != nil {
		t.Errorf("%+v; want peer %s and name %s running in process 200", s, before.Peer, before.Name)
	}
}

func TestStatus(t *testing.T) {
	e := testhub.StartLocal(t)
	begun := envelope.FormatTime(e.Clock.Now())
	want := func(running, listed int, claude string) {
		t.Helper()
		got, err := e.Service.Status(ctx)
		if status := (localapi.Status{
			API: 1, Version: "0.0.0-test", StartedAt: begun, Sessions: localapi.StatusSessions{Running: running, Listed: listed},
			Formats: map[string]string{"claude": claude, "agy": ""}, Web: localapi.StatusWeb{State: "off"}, Updates: localapi.StatusUpdates{State: "off"},
		}); err != nil || !reflect.DeepEqual(got, status) {
			t.Errorf("got  %+v, %v\nwant %+v", got, err, status)
		}
	}
	want(0, 0, "")
	open(e, 100, start(idA))
	open(e, 200, start(idB))
	e.ClaudeRow(200, idB, "idle")
	e.Proc(300, 1, "agy")
	e.AgyLock(300, idC)
	e.Hook(300, agy("prompt", idC))
	e.Kill(100)
	want(2, 3, "ok")
	must(t, e.Service.EndGone(ctx))
	e.Clock.Advance(8 * 24 * time.Hour)
	want(2, 2, "ok")
}
