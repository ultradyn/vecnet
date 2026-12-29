//go:build linux

package localhub_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localhub"
	"github.com/XertroV/vecnet/internal/testhub"
)

// only returns the one session in the default list.
func only(t *testing.T, e *testhub.LocalEnv) localapi.Session {
	t.Helper()
	list, err := e.Service.Sessions(ctx, false)
	must(t, err)
	if len(list) != 1 {
		t.Fatalf("%d sessions, want 1: %+v", len(list), list)
	}
	return list[0]
}

func TestStateComesFromTheClient(t *testing.T) {
	e := testhub.StartLocal(t)
	open(e, 100, start(idA))
	want := func(when string, state localapi.State) {
		t.Helper()
		if got := only(t, e).State; got != state {
			t.Errorf("%s: %q, want %q", when, got, state)
		}
	}
	want("no row yet", localapi.StateUnknown)
	for _, c := range []struct {
		status string
		state  localapi.State
	}{
		{"busy", localapi.StateWorking}, {"idle", localapi.StateIdle}, {"shell", localapi.StateIdle}, {"waiting", localapi.StateWaiting},
	} {
		e.ClaudeRow(100, idA, c.status)
		want(c.status, c.state)
	}
	e.ClaudeRow(100, idB, "idle") // during /branch the row names another session
	want("a row of another session", localapi.StateUnknown)

	row := filepath.Join(e.Paths.Home, ".claude/sessions/100.json")
	must(t, errors.Join(os.Remove(row), os.Mkdir(row, 0o700)))
	want("a row that is refused", localapi.StateUnknown)
	must(t, os.Remove(row))
	e.ClaudeRow(100, idA, "idle")
	stat := filepath.Join(e.Tree.Root, "100/stat")
	must(t, errors.Join(os.Rename(stat, stat+".old"), os.Mkdir(stat, 0o700)))
	want("a process that cannot be read", localapi.StateIdle)
	must(t, errors.Join(os.Remove(stat), os.Rename(stat+".old", stat)))

	e.Kill(100) // its row stays behind
	want("killed", localapi.StateNotRunning)
	must(t, e.Service.EndGone(ctx))
	want("killed and ended", localapi.StateNotRunning)
}

func TestAgyState(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(300, 1, "agy")
	e.AgyLock(300, idA)
	want := func(when string, state localapi.State, title, format string) {
		t.Helper()
		status, err := e.Service.Status(ctx)
		must(t, err)
		if s := only(t, e); s.State != state || s.Title != title || status.Formats["agy"] != format {
			t.Errorf("%s: state %q, title %q, format %q; want %q, %q, %q", when, s.State, s.Title, status.Formats["agy"], state, title, format)
		}
	}
	e.Hook(300, agy("prompt", idA))
	want("no database yet", localapi.StateUnknown, "", "")
	e.AgySummary(idB, "another", "CASCADE_RUN_STATUS_RUNNING")
	want("no row yet", localapi.StateUnknown, "", "")
	e.AgySummary(idA, "", "")
	want("no status yet", localapi.StateUnknown, "", "")
	e.AgySummary(idA, "a title", "CASCADE_RUN_STATUS_RUNNING")
	e.Hook(300, agy("tool", idA)) // takes the title over
	want("in a turn", localapi.StateWorking, "a title", "ok")
	e.AgySummary(idA, "a title", "CASCADE_RUN_STATUS_IDLE")
	want("after it", localapi.StateIdle, "a title", "ok")
	e.AgyLock(300, idB) // after /clear, until the first hook of the new conversation
	want("no longer on screen", localapi.StateUnknown, "a title", "ok")
	e.AgyLock(300, idA)
	e.AgySummary(idA, "a title", "X")
	want("another word", localapi.StateUnknown, "a title", localapi.TextUnsupportedVersion)

	database := filepath.Join(e.Paths.Home, ".gemini/antigravity-cli/conversation_summaries.db")
	must(t, os.WriteFile(database, []byte("another format"), 0o600))
	want("another layout", localapi.StateUnknown, "a title", localapi.TextUnsupportedVersion)
	if r := e.Hook(300, agy("prompt", idA)); !r.Registered {
		t.Errorf("a hook beside an unknown format: %+v", r)
	}
	e.Kill(300)
	want("killed", localapi.StateNotRunning, "a title", "")
}

// A session that ended in a process that still runs, as after /branch, is not
// running, whatever that process does now.
func TestStateAfterBranch(t *testing.T) {
	e := testhub.StartLocal(t)
	open(e, 100, start(idA), source("fork", idB))
	e.ClaudeRow(100, idB, "busy")
	list, err := e.Service.Sessions(ctx, false)
	must(t, err)
	if len(list) != 2 || list[0].ID != idB || list[0].State != localapi.StateWorking ||
		list[1].ID != idA || list[1].State != localapi.StateNotRunning {
		t.Errorf("%+v; want the branch working and the original not running", list)
	}
}

// lead gives the session of process pid a teammate in process pid+10. From then on
// its row says busy, whatever it does.
func lead(t *testing.T, e *testhub.LocalEnv, pid int) {
	t.Helper()
	id := callerOf(t, e, pid).SessionID
	e.Proc(pid+10, 1, "claude", "claude", "--agent-id", "t", "--parent-session-id", id)
	e.Hook(pid+10, start("teammate"))
	e.ClaudeRow(pid, id, "busy")
}

func TestStateOfALead(t *testing.T) {
	p := two(t)
	want := func(when string, state localapi.State) {
		t.Helper()
		list, err := p.e.Service.Sessions(ctx, false)
		must(t, err)
		i := slices.IndexFunc(list, func(s localapi.Session) bool { return s.PID == 200 })
		_, resolved, err := p.e.Service.Resolve(ctx, p.a, addressOf(p.b))
		must(t, err)
		if list[i].State != state || resolved != state {
			t.Errorf("%s: %q in the list and %q for a sender, want %q", when, list[i].State, resolved, state)
		}
	}
	over := func(how string, r localapi.HookRequest) {
		t.Helper()
		p.e.Hook(200, r)
		p.e.Clock.Advance(3*time.Second - time.Millisecond)
		want("just after "+how, localapi.StateWorking)
		p.e.Clock.Advance(time.Millisecond)
		want("3 s after "+how, localapi.StateIdle)
	}
	stop := claude("stop", idB)

	p.e.ClaudeRow(200, idB, "busy")
	p.e.Hook(200, stop)
	p.e.Clock.Advance(time.Hour)
	want("without a teammate", localapi.StateWorking)

	lead(t, p.e, 200)
	want("before a turn has ended", localapi.StateWorking)
	over("a turn", stop)
	for what, ask := range map[string]func(){
		"a prompt":  func() { p.prompt(200) },
		"a tool":    func() { p.tool(200) },
		"a command": func() { callerOf(t, p.e, 200) },
	} {
		ask()
		p.e.Clock.Advance(time.Hour)
		want("after "+what, localapi.StateWorking)
		over("the turn with "+what, stop)
	}

	// Neither says anything about the turn: a waiter that has come back, and a
	// compaction, which Claude also does in the middle of one.
	back := stop
	back.Retry = true
	for name, r := range map[string]localapi.HookRequest{"a reconnection": back, "a compaction": source("compact", idB)} {
		p.e.Hook(200, r)
		want(name+" after a turn", localapi.StateIdle)
		p.tool(200)
		p.e.Hook(200, r)
		p.e.Clock.Advance(time.Hour)
		want(name+" in a turn", localapi.StateWorking)
		p.e.Hook(200, stop)
		p.e.Clock.Advance(3 * time.Second)
	}

	for status, state := range map[string]localapi.State{"idle": localapi.StateIdle, "shell": localapi.StateIdle, "waiting": localapi.StateWaiting} {
		p.e.ClaudeRow(200, idB, status)
		want("a row with "+status, state)
	}
	p.e.ClaudeRow(200, idD, "busy")
	want("a row of another session", localapi.StateUnknown)
	p.e.ClaudeRow(200, idB, "busy")

	p.e.Kill(210)
	must(t, p.e.Service.EndGone(ctx))
	want("its teammate has ended", localapi.StateIdle)
	p.prompt(200)
	p.e.ClaudeRow(200, idD, "busy")
	over("a /clear", source("clear", idD))
	p.e.Kill(200)
	want("killed", localapi.StateNotRunning)
	p.e.Proc(300, 1, "claude")
	p.e.Hook(300, source("resume", idD)) // so the record has moved before the hub looks for its old process
	must(t, p.e.Service.EndGone(ctx))
	if n := p.e.Service.Processes(); n != 2 {
		t.Errorf("%d processes are remembered, want only the two that run", n)
	}
}

// stateOf is what the list says about the session of process pid that runs.
func stateOf(t *testing.T, e *testhub.LocalEnv, pid int) localapi.State {
	t.Helper()
	list, err := e.Service.Sessions(ctx, false)
	must(t, err)
	i := slices.IndexFunc(list, func(s localapi.Session) bool { return s.PID == pid && s.State != localapi.StateNotRunning })
	if i < 0 {
		t.Fatalf("no session runs in process %d: %+v", pid, list)
	}
	return list[i].State
}

// background is the end of a turn while an agent that the session has started works on.
func background(id string) localapi.HookRequest {
	r := claude("stop", id)
	r.Background = true
	return r
}

// Its row says busy for as long as the agent works.
func TestStateBesideABackgroundAgent(t *testing.T) {
	p := two(t)
	p.e.ClaudeRow(200, idB, "busy")
	after := func(when string, r localapi.HookRequest, want localapi.State) {
		t.Helper()
		p.e.Hook(200, r)
		p.e.Clock.Advance(3*time.Second - time.Millisecond)
		if got := stateOf(t, p.e, 200); got == localapi.StateIdle {
			t.Errorf("just after %s: idle", when)
		}
		p.e.Clock.Advance(time.Millisecond)
		if got := stateOf(t, p.e, 200); got != want {
			t.Errorf("3 s after %s: %q, want %q", when, got, want)
		}
	}
	after("a turn", background(idB), localapi.StateIdle)
	callerOf(t, p.e, 200) // a call of the agent in the background says nothing about the session's turn
	if got := stateOf(t, p.e, 200); got != localapi.StateIdle {
		t.Errorf("after a call beside an agent: %q, want idle", got)
	}
	after("the next prompt", claude("prompt", idB), localapi.StateWorking)
	after("its tool", claude("tool", idB), localapi.StateWorking)
	p.e.Hook(200, background(idB))
	callerOf(t, p.e, 200) // also before the 3 s are up
	p.e.Clock.Advance(3 * time.Second)
	if got := stateOf(t, p.e, 200); got != localapi.StateIdle {
		t.Errorf("3 s after a turn and a call beside an agent: %q, want idle", got)
	}
	p.prompt(200)
	back := background(idB)
	back.Retry = true
	after("a waiter that has come back", back, localapi.StateWorking)
	p.e.ClaudeRow(200, idD, "busy")
	after("a /clear, which leaves the agent at work and cannot tell", source("clear", idD), localapi.StateIdle)
	p.prompt(200)
	after("a turn that leaves no agent behind", claude("stop", idD), localapi.StateWorking)
	after("another /clear", source("clear", idB), localapi.StateUnknown) // the row still names the id before
	p.e.ClaudeRow(200, idB, "busy")
	if got := stateOf(t, p.e, 200); got != localapi.StateWorking {
		t.Errorf("after that: %q, want working", got)
	}
}

// Also a stop that ends only the turn before the one of a prompt typed ahead says so.
func TestStateBesideAnAgentAfterEsc(t *testing.T) {
	p := two(t)
	p.e.ClaudeRow(200, idB, "busy")
	p.prompt(200)
	p.tool(200)   // it starts the agent, and Esc ends the turn without a stop
	p.prompt(200) // so this one looks like one typed ahead
	p.e.Hook(200, background(idB))
	p.e.ClaudeRow(200, idD, "busy")
	p.e.Hook(200, source("clear", idD))
	p.e.Clock.Advance(3 * time.Second)
	if got := stateOf(t, p.e, 200); got != localapi.StateIdle {
		t.Errorf("after a /clear beside the agent: %q, want idle", got)
	}
}

// Claude runs the hook of a prompt when the user types it, also while it works on another.
// The orders are those of 2.1.322 and 2.1.357.
func TestPromptsTypedAhead(t *testing.T) {
	for name, steps := range map[string]string{
		"one":                              "prompt prompt stop working stop idle",
		"two, which get one turn":          "prompt prompt prompt stop working stop idle",
		"one that a tool's turn takes in":  "prompt prompt tool stop idle",
		"two that a tool's turn takes in":  "prompt prompt prompt tool stop idle",
		"one after the last tool":          "prompt tool prompt stop working stop idle",
		"one in the turn of a teammate":    "tool prompt stop working stop idle",
		"one after Esc, not typed ahead":   "prompt prompt stop working prompt stop idle",
		"none, and then one":               "prompt stop idle prompt working stop idle",
		"one, and later another by itself": "prompt prompt stop stop idle prompt stop idle",
	} {
		run := func(t *testing.T, p *pair, stop localapi.HookRequest) {
			for i, step := range strings.Fields(steps) {
				switch step {
				case "stop":
					p.e.Hook(200, stop)
				case "prompt", "tool":
					p.e.Hook(200, claude(step, idB))
				default:
					p.e.Clock.Advance(3 * time.Second)
					if got := stateOf(t, p.e, 200); got != localapi.State(step) {
						t.Errorf("step %d of %q: %q, want %q", i+1, steps, got, step)
					}
				}
			}
		}
		t.Run(name, func(t *testing.T) {
			p := two(t)
			lead(t, p.e, 200)
			run(t, p, claude("stop", idB))
		})
		t.Run(name+", beside an agent", func(t *testing.T) {
			p := two(t)
			p.e.ClaudeRow(200, idB, "busy")
			run(t, p, background(idB))
		})
	}
}

// The row that can be wrong is that of a process, whatever session runs in it.
func TestDoubtAboutARow(t *testing.T) {
	type env struct {
		*pair
		// over ends a turn of the session id in process pid, whose row goes on saying busy,
		// and checks what the session counts as after that.
		over func(when string, pid int, id string, want localapi.State)
		// restart puts another hub in the place of this one.
		restart func()
	}
	const doubted, believed = localapi.StateIdle, localapi.StateWorking
	for name, f := range map[string]func(t *testing.T, p env){
		"/branch and /clear": func(t *testing.T, p env) {
			for _, r := range []localapi.HookRequest{source("fork", idC), source("clear", idD), source("resume", idB)} {
				p.e.ClaudeRow(200, r.SessionID, "busy")
				p.e.Hook(200, r)
				p.over("after "+r.Source, 200, r.SessionID, doubted)
			}
		},
		"the row says idle": func(t *testing.T, p env) {
			p.e.Proc(220, 1, "claude", "claude", "--agent-id", "u", "--parent-session-id", idB)
			p.e.Hook(220, start("teammate-2"))
			p.e.Kill(210)
			p.e.ClaudeRow(200, idB, "idle")
			stateOf(t, p.e, 200)
			p.over("while a teammate runs", 200, idB, doubted)
			p.e.Kill(220)
			p.over("the last teammate has ended", 200, idB, doubted)
			for _, status := range []string{"waiting", "shell"} {
				p.e.ClaudeRow(200, idB, status)
				stateOf(t, p.e, 200)
				p.over("after "+status, 200, idB, doubted)
			}
			p.e.ClaudeRow(200, idB, "idle")
			stateOf(t, p.e, 200)
			p.over("after idle", 200, idB, believed)
			p.e.Proc(230, 1, "claude", "claude", "--agent-id", "v", "--parent-session-id", idB)
			p.e.Hook(230, start("teammate-3"))
			p.over("another teammate", 200, idB, doubted)
		},
		"resumed in another process": func(t *testing.T, p env) {
			p.e.Kill(200)
			p.e.Proc(300, 1, "claude")
			p.e.Hook(300, source("resume", idB))
			p.over("in the new process", 300, idB, believed)
		},
		"resumed beside a session that had none": func(t *testing.T, p env) {
			p.e.Hook(200, source("fork", idC)) // so nothing runs idB
			p.e.Hook(100, source("resume", idB))
			p.over("in the other process", 100, idB, believed)
			p.over("in the lead", 200, idC, doubted)
		},
		"a restart of the hub": func(t *testing.T, p env) {
			p.restart()
			p.e.ClaudeRow(200, idB, "busy")
			if got := stateOf(t, p.e, 200); got != localapi.StateWorking {
				t.Errorf("before a turn has ended: %q", got)
			}
			p.over("after a turn", 200, idB, doubted)
			p.over("a session without a teammate", 100, idA, believed)
			p.restart()
			p.e.Hook(200, source("fork", idC))
			p.over("after a restart and /branch", 200, idC, doubted)
		},
		"a restart while a teammate runs": func(t *testing.T, p env) {
			p.restart()
			p.e.ClaudeRow(200, idB, "idle")
			stateOf(t, p.e, 200)
			p.over("the row said idle", 200, idB, doubted)
			p.e.Kill(210)
			p.e.ClaudeRow(200, idB, "idle")
			stateOf(t, p.e, 200)
			p.over("the row said idle again", 200, idB, believed)
		},
		"a restart after its teammate has ended": func(t *testing.T, p env) {
			p.e.Kill(210)
			must(t, p.e.Service.EndGone(ctx))
			p.restart()
			must(t, p.e.Service.Recall(ctx)) // it can be asked twice
			if n := p.e.Service.Mates(200); n != 1 {
				t.Errorf("%d teammates, want 1", n)
			}
			p.over("after a turn", 200, idB, doubted)
		},
		"a restart after another process got the pid of its teammate": func(t *testing.T, p env) {
			p.e.Kill(210)
			p.e.Proc(210, 1, "claude")
			p.restart()
			p.over("after a turn", 200, idB, doubted)
		},
		"a restart, and the arguments of its teammate cannot be read": func(t *testing.T, p env) {
			must(t, os.WriteFile(filepath.Join(p.e.Tree.Root, "210/cmdline"), nil, 0o600))
			p.restart()
			p.over("after a turn", 200, idB, doubted)
		},
		"a restart, and then resumed in another process": func(t *testing.T, p env) {
			p.e.Kill(200)
			p.restart()
			p.e.Proc(300, 1, "claude")
			p.e.Hook(300, source("resume", idB))
			p.over("in the new process", 300, idB, believed)
		},
	} {
		t.Run(name, func(t *testing.T) {
			var o localhub.Options
			p := env{pair: &pair{t: t, e: testhub.StartLocal(t, func(opts *localhub.Options) { o = *opts })}}
			p.a, p.b = p.session(100, idA), p.session(200, idB)
			lead(t, p.e, 200)
			p.restart = func() {
				p.e.Service = localhub.New(o)
				must(t, p.e.Service.Recall(ctx))
			}
			p.over = func(when string, pid int, id string, want localapi.State) {
				t.Helper()
				p.e.ClaudeRow(pid, id, "busy")
				p.e.Hook(pid, claude("prompt", id))
				p.e.Hook(pid, claude("stop", id))
				p.e.Clock.Advance(3 * time.Second)
				if got := stateOf(t, p.e, pid); got != want {
					t.Errorf("%s: %q, want %q", when, got, want)
				}
			}
			f(t, p)
		})
	}
}

// The stop of the session before a /clear can come late. It says nothing about the turn of
// the next session.
func TestLateStopOfAnEarlierSession(t *testing.T) {
	p := two(t)
	lead(t, p.e, 200)
	p.e.Hook(200, claude("prompt", idB))
	p.e.ClaudeRow(200, idD, "busy")
	p.e.Hook(200, source("clear", idD))
	late := claude("stop", idB)
	p.e.Hook(200, late)
	p.e.Clock.Advance(3 * time.Second)
	if got := stateOf(t, p.e, 200); got != localapi.StateIdle {
		t.Errorf("before a prompt: %q, want idle", got)
	}
	p.e.Hook(200, claude("prompt", idD))
	p.e.Hook(200, late)
	p.e.Clock.Advance(3 * time.Second)
	if got := stateOf(t, p.e, 200); got != localapi.StateWorking {
		t.Errorf("in the next session's turn: %q, want working", got)
	}
}

// The message of a stop can take seconds. When the process has another session by then,
// it changes nothing of what is known about that one.
func TestLateStopChangesNothingOfTheNextSession(t *testing.T) {
	for _, c := range []struct {
		name, source string
		stops        func(e *testhub.LocalEnv, prompt, late func())
	}{
		{"after /clear, behind a prompt typed ahead", "clear", func(e *testhub.LocalEnv, prompt, late func()) { prompt(); prompt(); late() }},
		{"after /clear, before a prompt typed ahead", "clear", func(e *testhub.LocalEnv, prompt, late func()) { prompt(); late(); prompt() }},
		{"after /branch", "fork", func(e *testhub.LocalEnv, prompt, late func()) { prompt(); prompt(); late() }},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := two(t)
			lead(t, p.e, 200)
			p.e.Hook(200, claude("prompt", idB))
			p.e.ClaudeRow(200, idD, "busy")
			p.e.Hook(200, source(c.source, idD))
			c.stops(p.e, func() { p.e.Hook(200, claude("prompt", idD)) }, func() { p.e.Hook(200, claude("stop", idB)) })
			p.e.Hook(200, claude("stop", idD)) // the turn of the second prompt begins
			p.e.Clock.Advance(3 * time.Second)
			if got := stateOf(t, p.e, 200); got != localapi.StateWorking {
				t.Errorf("in the turn of the prompt typed ahead: %q, want working", got)
			}
			p.e.Hook(200, claude("stop", idD))
			p.e.Clock.Advance(3 * time.Second)
			if got := stateOf(t, p.e, 200); got != localapi.StateIdle {
				t.Errorf("after that turn: %q, want idle", got)
			}
		})
	}
	t.Run("it is no answer to a wake", func(t *testing.T) {
		p := two(t)
		p.e.Hook(200, source("clear", idD))
		p.e.ClaudeRow(200, idD, "idle")
		_, err := p.e.Service.Send(ctx, callerOf(t, p.e, 100), localapi.SendRequest{To: "claude:" + idD, Text: "wake up", Key: "k-late-stop"})
		must(t, err)
		resp, err := p.e.Service.Waiter(ctx, 200, claude("stop", idD))
		must(t, err)
		if resp.Result != localapi.WaitWake {
			t.Fatalf("waiter: %+v, want a wake", resp)
		}
		p.e.Hook(200, claude("stop", idB))
		for end := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if got := p.e.Hook(100, claude("tool", idA)); len(got.Notices) == 1 {
				return
			}
			if time.Now().After(end) {
				t.Fatal("the sender was not told that the wake had no effect")
			}
		}
	})
}

// What was counted for the session before /clear says nothing about the next one, whichever
// hook is the first that tells of it.
func TestPromptsBelongToTheirSession(t *testing.T) {
	type hooks struct {
		e              *testhub.LocalEnv
		prompt, waiter func(id string) // a prompt runs both, in either order
		tool, stop     func(id string)
		working, idle  func(when string)
		restart        func() // of the hub
	}
	for _, c := range []struct {
		name string
		then func(h hooks) // a prompt in session idB has come
	}{
		{"the start was lost", func(h hooks) {
			h.stop(idB)
			h.prompt(idD)
			h.working("in the turn")
			h.stop(idD)
			h.idle("after the turn")
		}},
		{"the start was lost and the stop is late", func(h hooks) {
			h.prompt(idD)
			h.stop(idB)
			h.working("in the turn")
			h.stop(idD)
			h.idle("after the turn")
		}},
		{"the start was lost, before a prompt typed ahead", func(h hooks) {
			h.prompt(idD)
			h.prompt(idD)
			h.stop(idD)
			h.working("in the turn of the prompt typed ahead")
			h.stop(idD)
			h.idle("after that turn")
		}},
		{"the start was lost, and of the prompt only the waiter comes", func(h hooks) {
			h.stop(idB)
			h.waiter(idD)
			h.working("in the turn")
			h.tool(idD)
			h.working("behind a tool")
			h.stop(idD)
			h.idle("after the turn")
		}},
		{"the start was lost, the stop is late and the waiter is first", func(h hooks) {
			h.waiter(idD)
			h.prompt(idD)
			h.stop(idB)
			h.stop(idD)
			h.idle("after the turn")
		}},
		{"the start was lost, and the session compacts", func(h hooks) {
			h.e.Hook(200, source("compact", idD))
			h.stop(idB)
			h.prompt(idD)
			h.working("in the turn")
			h.stop(idD)
			h.idle("after the turn")
		}},
		{"a tool is late", func(h hooks) {
			h.e.Hook(200, source("clear", idD))
			h.tool(idB)
			h.idle("before the first prompt")
			h.prompt(idD)
			h.tool(idB)
			h.stop(idD)
			h.idle("after the turn")
		}},
		{"a tool and the stop are late, behind a prompt typed ahead", func(h hooks) {
			h.e.Hook(200, source("clear", idD))
			h.prompt(idD)
			h.prompt(idD)
			h.tool(idB)
			h.stop(idB)
			h.stop(idD)
			h.working("in the turn of the prompt typed ahead")
			h.stop(idD)
			h.idle("after that turn")
		}},
		{"a command of the session, which names no session, is before the late stop", func(h hooks) {
			h.e.Hook(200, source("clear", idD))
			h.prompt(idD)
			h.prompt(idD)
			callerOf(t, h.e, 200)
			h.stop(idB)
			h.stop(idD)
			h.working("in the turn of the prompt typed ahead")
		}},
		{"the hub has restarted within the turn", func(h hooks) {
			h.e.ClaudeRow(200, idB, "busy")
			h.restart()
			h.tool(idB)
			h.prompt(idB) // typed ahead
			h.stop(idB)
			h.working("in the turn of the prompt typed ahead")
			h.stop(idB)
			h.idle("after that turn")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var o localhub.Options
			p := &pair{t: t, e: testhub.StartLocal(t, func(opts *localhub.Options) { o = *opts })}
			p.session(200, idB)
			lead(t, p.e, 200)
			hook := func(event string) func(string) {
				return func(id string) { p.e.Hook(200, claude(event, id)) }
			}
			look := func(want localapi.State) func(string) {
				return func(when string) {
					t.Helper()
					p.e.Clock.Advance(3 * time.Second)
					if got := stateOf(t, p.e, 200); got != want {
						t.Errorf("%s: %q, want %q", when, got, want)
					}
				}
			}
			p.e.Hook(200, claude("prompt", idB))
			p.e.ClaudeRow(200, idD, "busy")
			c.then(hooks{p.e, hook("prompt"), func(id string) {
				gone, cancel := context.WithCancel(ctx)
				cancel()
				_, _ = p.e.Service.Waiter(gone, 200, claude("prompt", id))
			}, hook("tool"), hook("stop"), look(localapi.StateWorking), look(localapi.StateIdle), func() {
				p.e.Service = localhub.New(o)
				must(t, p.e.Service.Recall(ctx))
			}})
		})
	}
}

// putRow writes text as the row of process pid, with its start time as %s.
func putRow(t *testing.T, e *testhub.LocalEnv, pid int, text string) {
	t.Helper()
	proc, _ := e.Tree.ID(pid)
	dir := filepath.Join(e.Paths.Home, ".claude/sessions")
	must(t, os.MkdirAll(dir, 0o700))
	must(t, os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.json", pid)), []byte(strings.Replace(text, "%s", proc.Start, 1)), 0o600))
}

func claudeFormat(t *testing.T, e *testhub.LocalEnv) string {
	t.Helper()
	status, err := e.Service.Status(ctx)
	must(t, err)
	return status.Formats["claude"]
}

func TestUnknownFormat(t *testing.T) {
	for _, c := range []struct {
		name, row                     string // row has the process's start time as %s
		state, title, version, format string
	}{
		{"another layout", `{"v":2,"session":{"id":"` + idA + `"},"procStart":"%s","status":"idle","version":"9.9","name":"n"}`,
			"", "", "", localapi.TextUnsupportedVersion},
		{"another type", `{"sessionId":"` + idA + `","procStart":"%s","status":{"is":"idle"},"version":"9.9","name":"n"}`,
			"", "", "", localapi.TextUnsupportedVersion},
		{"another word", `{"sessionId":"` + idA + `","procStart":"%s","status":"dreaming","version":"9.9","name":"n"}`,
			"", "n", "9.9", localapi.TextUnsupportedVersion},
		{"no status yet", `{"sessionId":"` + idA + `","procStart":"%s","version":"9.9","name":"n"}`, "", "n", "9.9", ""},
		{"a row of the process before", `{"sessionId":"` + idA + `","procStart":"1","status":"idle","version":"9.9","name":"n"}`, "", "", "", ""},
		{"known", `{"sessionId":"` + idA + `","procStart":"%s","status":"idle","version":"9.9","name":"n"}`, "idle", "n", "9.9", "ok"},
		{"no row", "", "", "", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := testhub.StartLocal(t)
			e.Proc(100, 1, "claude")
			if c.row != "" {
				putRow(t, e, 100, c.row)
			}
			if r := e.Hook(100, start(idA)); !r.Registered {
				t.Fatalf("the hook did not register: %+v", r)
			}
			s := only(t, e)
			if got, want := fmt.Sprintf("%q %q %q", s.State, s.Title, s.Version), fmt.Sprintf("%q %q %q", c.state, c.title, c.version); got != want {
				t.Errorf("state, title and version are %s, want %s", got, want)
			}
			if got := claudeFormat(t, e); got != c.format {
				t.Errorf("format %q, want %q", got, c.format)
			}
		})
	}
}

// A new session's row has no status yet, and a headless one may never get it.
// In an interactive session that has been open for a while, the status has
// another name or another place.
func TestRowWithoutAStatus(t *testing.T) {
	for _, c := range []struct {
		name, status string
		argv         []string
		later        string // the format when the last activity is over a minute old
	}{
		{"renamed", `"state":"idle"`, []string{"claude"}, localapi.TextUnsupportedVersion},
		{"moved", `"activity":{"status":"idle"}`, []string{"claude"}, localapi.TextUnsupportedVersion},
		{"headless", `"state":"idle"`, []string{"claude", "-p", "x"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := testhub.StartLocal(t)
			e.Proc(100, 1, "claude", c.argv...)
			putRow(t, e, 100, `{"sessionId":"`+idA+`","procStart":"%s",`+c.status+`}`)
			e.Hook(100, start(idA))
			want := func(when, format string) {
				t.Helper()
				if state, got := only(t, e).State, claudeFormat(t, e); state != localapi.StateUnknown || got != format {
					t.Errorf("%s: state %q and format %q, want no state and %q", when, state, got, format)
				}
			}
			want("new", "")
			e.Clock.Advance(time.Minute)
			want("after a minute", "")
			e.Clock.Advance(time.Millisecond)
			want("after more than a minute", c.later)
			e.Hook(100, claude("tool", idA)) // in memory only
			want("active again", "")
		})
	}
}

// One session with a file that cannot be read is enough for a report, also
// beside others that can.
func TestUnknownFormatBesideAKnownOne(t *testing.T) {
	e := testhub.StartLocal(t)
	for i, id := range []string{idA, idB, idC} {
		pid := 100 * (i + 1)
		open(e, pid, start(id))
		e.ClaudeRow(pid, id, "idle")
	}
	must(t, os.WriteFile(filepath.Join(e.Paths.Home, ".claude/sessions/200.json"), []byte("junk"), 0o600))
	if got := claudeFormat(t, e); got != localapi.TextUnsupportedVersion {
		t.Errorf("%q, want %q", got, localapi.TextUnsupportedVersion)
	}
	e.Kill(200)
	if got := claudeFormat(t, e); got != "ok" {
		t.Errorf("%q after that session has stopped, want ok", got)
	}
}
