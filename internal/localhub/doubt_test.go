//go:build linux

package localhub_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localhub"
	"github.com/XertroV/vecnet/internal/testhub"
)

// The lead 300 starts teammate 400, whose arguments name session idC. In doubt is who had the
// session at that time, whatever the hub has heard of first and whether it has restarted
// since. Process 500 is older than the teammate, 600 younger. A step has the process and the
// event. A process that starts sends nothing by itself; with @C it is a teammate too.
func TestWhoIsInDoubtBecauseOfATeammate(t *testing.T) {
	for _, c := range []struct {
		name, steps string
		lead, other int // Mates of 300, and of 500 and 600 together
	}{
		{"the lead alone", "300 300:start:C 400 400:start:B", 1, 0},
		{"another had the session too", "500 500:resume:C 300 300:resume:C 400 400:start:B", 1, 1},
		{"another had left it by a /clear", "500 500:start:C 500:clear:D 300 300:resume:C 400 400:start:B", 1, 0},
		{"another had left it by a /branch", "500 500:start:C 500:fork:D 300 300:resume:C 400 400:start:B", 1, 0},
		{"another resumes it later", "500 500:start:D 300 300:start:C 400 400:start:B 500:resume:C", 1, 0},
		{"a younger one resumes it later", "300 300:start:C 400 400:start:B 600 600:resume:C", 1, 0},
		{"a younger one resumes it later, and its start is lost", "300 300:start:C 400 400:start:B 600 600:prompt:C", 1, 0},
		{"another resumes it later, and the lead has ended", "500 500:start:D 300 300:start:C 400 400:start:B 300:end sweep 500:resume:C", 0, 0},
		{"another, of which the hub hears only then, resumes it later", "500 300 300:start:C 400 400:start:B 500:resume:C", 1, 0},
		{"the same, and it says clear", "500 300 300:start:C 400 400:start:B 500:clear:C", 1, 0},
		{"the same, and it says fork", "500 300 300:start:C 400 400:start:B 500:fork:C", 1, 0},
		{"another starts it anew later", "500 500:start:D 300 300:start:C 400 400:start:B 500:start:C", 1, 0},
		{"another resumes it before the hub hears of the teammate", "500 500:start:D 300 300:start:C 400 500:resume:C 400:start:B", 1, 0},
		{"another comes back to it later", "500 500:start:C 500:clear:D 300 300:resume:C 400 400:start:B 500:resume:C", 1, 0},

		{"the lead leaves it later", "300 300:start:C 400 400:start:B 300:clear:D", 1, 0},
		{"the lead leaves it before the hub hears of the teammate", "300 300:start:C 400 300:clear:D 400:start:B", 1, 0},
		{"the same, and another had it too", "500 500:resume:C 300 300:resume:C 400 300:clear:D 400:start:B", 1, 1},
		{"the same, and another resumes it", "500 500:start:D 300 300:start:C 400 300:fork:E 500:resume:C 400:start:B", 1, 0},
		{"the lead comes back to it and starts a teammate", "300 300:start:C 300:clear:D 300:resume:C 400 400:start:B", 1, 0},
		{"the lead has ended when the hub hears of the teammate", "500 500:start:C 500:clear:D 300 300:resume:C 400 300:end 400:start:B", 0, 0},
		{"the lead takes no part", "500 500:start:C 500:clear:D 300 400 400:start:B", 0, 0},

		{"the start of the lead is lost", "300 400 400:start:B 300:prompt:C", 1, 0},
		{"the same, and another had it", "500 500:start:C 300 400 400:start:B 300:prompt:C", 1, 1},
		{"the same, and another had left it", "500 500:start:C 500:clear:D 300 400 400:start:B 300:prompt:C", 1, 0},
		{"the same, and another has it for a moment", "500 500:start:D 300 400 400:start:B 500:resume:C 500:clear:E 300:prompt:C", 1, 0},
		{"the lead resumes it and the hub misses that", "300 300:start:D 400 400:start:B 300:prompt:C", 1, 0},
		{"the same, and the lead compacts it first", "300 300:start:D 400 400:start:B 300:compact:C", 1, 0},
		{"the same, and the lead has been in others", "300 300:start:D 300:clear:E 400 400:start:B 300:prompt:C", 1, 0},

		{"the teammate has ended", "300 300:start:C 400 400:start:B 400:end sweep", 1, 0},
		{"the teammate has ended, and the lead leaves the session", "300 300:start:C 400 400:start:B 400:end sweep 300:clear:D", 1, 0},
		{"the teammate leaves its own session", "300 300:start:C 400 400:start:B 400:clear:E 300:clear:D", 1, 0},
		{"the teammate resumes the session of the lead", "300 300:start:C 400 400:start:B 300:clear:D 400:resume:C", 1, 0},
		{"the same, and the hub hears of the teammate only then", "300 300:start:C 400 300:clear:D 400:resume:C", 1, 0},
		{"another teammate has the session too", "300 300:start:C 500@C 500:resume:C 400 400:start:B", 2, 0},
		{"a session of a process before", "200 200:start:C 200:clear:D 200:end sweep 500 500:resume:D 300 300:resume:C 400 400:start:B", 1, 0},
	} {
		for _, restart := range []string{"", "restart", "restart, and a hook of the teammate is faster than the recall"} {
			t.Run(c.name+", "+restart, func(t *testing.T) {
				var o localhub.Options
				e := testhub.StartLocal(t, func(opts *localhub.Options) { o = *opts })
				ids := map[string]string{"A": idA, "B": idB, "C": idC, "D": idD, "E": idE}
				running := map[int]bool{}
				for _, step := range strings.Fields(c.steps) {
					e.Clock.Advance(time.Minute)
					if step == "sweep" {
						must(t, e.Service.EndGone(ctx))
						continue
					}
					var pid int
					_, err := fmt.Sscan(step[:3], &pid)
					must(t, err)
					event, id, _ := strings.Cut(strings.TrimPrefix(strings.TrimSuffix(step[3:], "@C"), ":"), ":")
					switch event {
					case "":
						args := []string{"claude"}
						if pid == 400 || strings.HasSuffix(step, "@C") {
							args = append(args, "--agent-id", "t", "--parent-session-id", idC)
						}
						e.Proc(pid, 1, "claude", args...)
						running[pid] = true
					case "end":
						e.Kill(pid)
						running[pid] = false
					case "start":
						e.Hook(pid, start(ids[id]))
					case "prompt":
						e.Hook(pid, claude("prompt", ids[id]))
					default:
						e.Hook(pid, source(event, ids[id]))
					}
				}
				if restart != "" {
					e.Service = localhub.New(o)
					if restart != "restart" && running[400] {
						e.Hook(400, claude("tool", idB))
					}
					must(t, e.Service.Recall(ctx))
				}
				mates := func(pid int) int {
					if !running[pid] {
						return 0
					}
					return e.Service.Mates(pid)
				}
				for _, when := range []string{"at once", "after a tool of the teammate"} {
					if lead, other := mates(300), mates(500)+mates(600); lead != c.lead || other != c.other {
						t.Errorf("%s: Mates of the lead = %d, of the others = %d, want %d and %d", when, lead, other, c.lead, c.other)
					}
					if n := mates(400); n != 0 {
						t.Errorf("%s: the teammate has %d teammates", when, n)
					}
					if running[400] {
						e.Hook(400, claude("tool", idB))
					}
				}
			})
		}
	}
}

// Claude starts a teammate in a new pane, behind a shell. The lead can have left the session
// when the process of the teammate starts.
func TestLeadThatLeavesWhileItsTeammateStarts(t *testing.T) {
	for _, c := range []struct {
		after time.Duration
		want  int
	}{{0, 1}, {9900 * time.Millisecond, 1}, {10200 * time.Millisecond, 0}} {
		e := testhub.StartLocal(t)
		e.Proc(300, 1, "claude")
		e.Hook(300, start(idC))
		e.Clock.Advance(time.Minute)
		e.Hook(300, source("clear", idD))
		e.Clock.Advance(c.after)
		e.Proc(400, 1, "claude", "claude", "--agent-id", "t", "--parent-session-id", idC)
		e.Hook(400, start(idB))
		if n := e.Service.Mates(300); n != c.want {
			t.Errorf("%v later: Mates of the lead = %d, want %d", c.after, n, c.want)
		}
	}
}

// A process is in doubt from the start of its stay, or its own start, until openFor behind the
// end of the stay. The times are in ticks from the start of the teammate's process.
func TestDoubtHasLimits(t *testing.T) {
	var o localhub.Options
	e := testhub.StartLocal(t, func(opts *localhub.Options) { o = *opts })
	e.Proc(300, 1, "claude")
	e.Hook(300, start(idC))
	e.Proc(400, 1, "claude", "claude", "--agent-id", "t", "--parent-session-id", idC)
	e.Hook(400, start(idB))
	mate, _ := e.Tree.ID(400)
	lead, _ := e.Tree.ID(300)
	at, err := strconv.Atoi(mate.Start)
	must(t, err)
	for _, c := range []struct {
		name string
		set  string
		args []any
		want int
	}{
		{"as it is", `since = since`, nil, 1},
		{"since the same tick", `since = ?`, []any{at}, 1},
		{"since a tick later", `since = ?`, []any{at + 1}, 0},
		{"until 10 s before", `since = 0, until = ?`, []any{at - 1000}, 1},
		{"until a tick more before", `until = ?`, []any{at - 1001}, 0},
		{"in another boot", `until = NULL, boot_id = ?`, []any{"99999999-2222-3333-4444-555555555555"}, 0},
		{"with another client", `boot_id = ?, client = 'agy'`, []any{lead.Boot}, 0},
	} {
		_, err := e.Hub.DB.Exec(`UPDATE local_session_ids SET `+c.set+` WHERE pid = 300`, c.args...)
		must(t, err)
		e.Service = localhub.New(o)
		must(t, e.Service.Recall(ctx))
		if n := e.Service.Mates(300); n != c.want {
			t.Errorf("%s: Mates of the lead = %d, want %d", c.name, n, c.want)
		}
	}
}

// A teammate from before the machine started again was not started by a process of today,
// although their start times compare as if it was.
func TestTeammateOfAnotherBoot(t *testing.T) {
	var o localhub.Options
	e := testhub.StartLocal(t, func(opts *localhub.Options) { o = *opts })
	e.Proc(300, 1, "claude")
	e.Hook(300, start(idC))
	e.Proc(400, 1, "claude", "claude", "--agent-id", "t", "--parent-session-id", idC)
	e.Hook(400, start(idB))
	_, err := e.Hub.DB.Exec(`UPDATE local_session_ids SET boot_id = '99999999-2222-3333-4444-555555555555' WHERE pid = 400`)
	must(t, err)
	e.Service = localhub.New(o)
	must(t, e.Service.Recall(ctx))
	if n := e.Service.Mates(300); n != 0 {
		t.Errorf("Mates of the lead = %d, want 0", n)
	}
}

// What the hub stores of the stays of a process.
func TestStays(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(300, 1, "claude")
	stays := func() string {
		t.Helper()
		return text(t, e, `SELECT group_concat(substr(session_id, 1, 1) || iif(since = 0, ' from the start', '') || iif(until IS NULL, ' now', ''), ', ' ORDER BY stay)
			FROM local_session_ids WHERE pid = 300`)
	}
	for _, c := range []struct {
		r    localapi.HookRequest
		want string
	}{
		{start(idA), "a from the start now"},
		{claude("prompt", idA), "a from the start now"},
		{source("compact", idA), "a from the start now"},
		{source("clear", idB), "a from the start, b now"},
		{source("resume", idA), "a from the start, b, a now"},
		{claude("prompt", idC), "a from the start, b, a, c now"},
	} {
		e.Clock.Advance(time.Minute)
		e.Hook(300, c.r)
		if got := stays(); got != c.want {
			t.Errorf("after %s %s of %.1s: %s, want %s", c.r.Event, c.r.Source, c.r.SessionID, got, c.want)
		}
	}
	// The hub missed the start of c, so it can be as old as the stay before.
	if n := e.Count(`SELECT (SELECT since FROM local_session_ids WHERE session_id = ?) - (SELECT max(since) FROM local_session_ids WHERE session_id = ?)`, idC, idA); n != 0 {
		t.Errorf("c is %d ticks younger than the stay before, want 0", n)
	}
	e.Kill(300)
	must(t, e.Service.EndGone(ctx))
	if got, want := stays(), "a from the start, b, a, c"; got != want {
		t.Errorf("after the end: %s, want %s", got, want)
	}
}

// The hub can take a process for ended that still runs, as when it cannot read it once.
func TestStayGoesOnWhenItsProcessIsBack(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(300, 1, "claude")
	e.Hook(300, start(idC))
	dir := filepath.Join(e.Tree.Root, "300")
	must(t, os.Rename(dir, dir+".x"))
	must(t, e.Service.EndGone(ctx))
	if n := e.Count(`SELECT count(*) FROM local_session_ids WHERE until IS NOT NULL`); n != 1 {
		t.Fatalf("%d stays have ended, want 1", n)
	}
	must(t, os.Rename(dir+".x", dir))
	e.Hook(300, claude("prompt", idC))
	if got := text(t, e, `SELECT group_concat(iif(until IS NULL, 'now', 'over')) FROM local_session_ids`); got != "now" {
		t.Errorf("stays: %s, want now", got)
	}
	e.Clock.Advance(time.Minute)
	e.Proc(400, 1, "claude", "claude", "--agent-id", "t", "--parent-session-id", idC)
	e.Hook(400, start(idB))
	if n := e.Service.Mates(300); n != 1 {
		t.Errorf("Mates of the lead = %d, want 1", n)
	}
}

// Once the row is right again, a teammate that has ended does not come back with the next
// thing that the hub notes of the lead.
func TestTeammateThatHasEndedIsForgotten(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(300, 1, "claude")
	e.Hook(300, start(idC))
	e.Proc(400, 1, "claude", "claude", "--agent-id", "t", "--parent-session-id", idC)
	e.Hook(400, start(idB))
	e.Kill(400)
	e.ClaudeRow(300, idC, "idle")
	titled := claude("prompt", idC)
	titled.Title = "another title"
	for _, r := range []localapi.HookRequest{claude("tool", idC), titled} {
		e.Hook(300, r)
		if _, _, err := e.Service.Resolve(ctx, localhub.Caller{}, idC); err != nil { // reads the row
			t.Fatal(err)
		}
		if n := e.Service.Mates(300); n != 0 {
			t.Errorf("after a %s: Mates of the lead = %d, want 0", r.Event, n)
		}
	}
	if !e.Wrote(func() { titled.Title = "a third title"; e.Hook(300, titled) }) {
		t.Error("a new title was not written")
	}
	if n := e.Service.Mates(300); n != 0 {
		t.Errorf("after a new title: Mates of the lead = %d, want 0", n)
	}
}

// Only a teammate has a lead, whatever else the arguments of a process hold.
func TestSessionWithTheArgumentOfATeammate(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(300, 1, "claude")
	e.Hook(300, start(idC))
	e.Proc(400, 1, "claude", "claude", "--parent-session-id", idC)
	e.Hook(400, start(idB))
	if n := e.Service.Mates(300); n != 0 {
		t.Errorf("Mates = %d, want 0", n)
	}
}

// A hook that has to wait for the one before it tells of the time when it came.
func TestStayEndsWhenTheHookCame(t *testing.T) {
	for _, second := range []string{"clear", "resume"} { // resume makes another record
		synctest.Test(t, func(t *testing.T) {
			e := testhub.StartLocal(t)
			e.Proc(300, 1, "claude")
			e.Hook(300, start(idC))
			release, clock := make(chan struct{}), e.Hub.Now
			var stopped atomic.Bool
			e.Hub.Now = func() time.Time { // the next hook stops here
				if stopped.CompareAndSwap(false, true) {
					<-release
				}
				return clock()
			}
			var wg sync.WaitGroup
			for _, r := range []localapi.HookRequest{source("clear", idD), source(second, idE)} {
				wg.Go(func() {
					if _, err := e.Service.Hook(ctx, 300, r); err != nil {
						t.Error(err)
					}
				})
				synctest.Wait()
			}
			came := e.Tree.Now()
			close(release)
			wg.Wait()
			if n := e.Count(`SELECT count(*) FROM local_session_ids WHERE session_id = ? AND until < ?`, idD, came); n != 1 {
				t.Errorf("%s: %d stays have ended before the hooks went on, want 1", second, n)
			}
		})
	}
}

// A session that opts out has left when it said so, not when the next sweep finds it.
func TestStayEndsWhenItsSessionOptsOut(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(300, 1, "claude")
	e.Hook(300, start(idC))
	e.Clock.Advance(time.Minute)
	before := e.Tree.Now()
	must(t, e.Service.Exclude(ctx, 300, localapi.ExcludeRequest{Client: "claude", SessionID: idC}))
	after := e.Tree.Now()
	if n := e.Count(`SELECT count(*) FROM local_session_ids WHERE until BETWEEN ? AND ?`, before, after); n != 1 {
		t.Errorf("%d stays have ended with the exclusion, want 1", n)
	}
}

// The arguments of a process cannot always be read. What they named once stays.
func TestTeammateWhoseArgumentsCannotBeRead(t *testing.T) {
	for _, late := range []bool{false, true} {
		var o localhub.Options
		e := testhub.StartLocal(t, func(opts *localhub.Options) { o = *opts })
		args := filepath.Join(e.Tree.Root, "400", "cmdline")
		e.Proc(300, 1, "claude")
		e.Hook(300, start(idC))
		e.Proc(400, 1, "claude", "claude", "--agent-id", "t", "--parent-session-id", idC)
		hide := func() { must(t, os.Rename(args, args+".x")) }
		if late {
			hide()
			e.Hook(400, start(idB))
			must(t, os.Rename(args+".x", args))
		}
		e.Hook(400, claude("prompt", idB))
		if n := e.Service.Mates(300); n != 1 {
			t.Errorf("late %v: Mates of the lead = %d, want 1", late, n)
		}
		hide()
		e.Hook(400, source("clear", idE))
		e.Hook(300, source("clear", idD))
		e.Service = localhub.New(o)
		must(t, e.Service.Recall(ctx))
		if n := e.Service.Mates(300); n != 1 {
			t.Errorf("late %v: Mates of the lead = %d after a restart, want 1", late, n)
		}
		if got := e.Count(`SELECT count(*) FROM local_session_ids WHERE pid = 400 AND lead_id = ?`, idC); got != 2 {
			t.Errorf("late %v: %d stays of the teammate name the lead, want 2", late, got)
		}
	}
}
