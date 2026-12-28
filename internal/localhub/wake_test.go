//go:build linux

package localhub_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localhub"
	"github.com/XertroV/vecnet/internal/testhub"
)

// bubble runs f with the sessions of two on a clock that moves only while all wait.
// The hub's own clock is p.e.Clock.
func bubble(t *testing.T, f func(p *pair), change ...func(*localhub.Options)) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		p := &pair{t: t, e: testhub.StartLocal(t, change...)}
		p.a, p.b = p.session(100, idA), p.session(200, idB)
		f(p)
	})
}

// wakeCheck sets how long a wake has to show an effect.
func wakeCheck(d time.Duration) func(*localhub.Options) {
	return func(o *localhub.Options) { o.WakeCheck = d }
}

// answered is how a wait ended.
type answered struct {
	localapi.WaitResponse
	err error
}

// wait starts the waiter of a stop hook in process pid, and returns when it is
// parked or has ended.
func (p *pair) wait(pid int) <-chan answered {
	p.t.Helper()
	return p.waitWith(ctx, pid, claude("stop", callerOf(p.t, p.e, pid).SessionID))
}

func (p *pair) waitWith(ctx context.Context, pid int, r localapi.HookRequest) <-chan answered {
	p.t.Helper()
	ch := make(chan answered, 1)
	go func() {
		resp, err := p.e.Service.Waiter(ctx, pid, r)
		ch <- answered{resp, err}
	}()
	synctest.Wait()
	return ch
}

// ends checks how a wait ends. The clock moves on if that needs it to.
func ends(t *testing.T, ch <-chan answered, result string) {
	t.Helper()
	select {
	case got := <-ch:
		if got.err != nil || got.Result != result || got.API != 1 {
			t.Fatalf("%+v, want %s", got, result)
		}
	case <-time.After(time.Minute):
		t.Fatalf("no answer in a minute, want %s", result)
	}
}

// routes checks which sessions have a wait that would wake them.
func (p *pair) routes(when string, want ...string) {
	p.t.Helper()
	all, err := p.e.Service.Sessions(ctx, true)
	must(p.t, err)
	var got []string
	for _, s := range all {
		if s.Wake {
			got = append(got, s.ID)
		}
	}
	if !slices.Equal(got, want) {
		p.t.Errorf("%s: the sessions with a route are %q, want %q", when, got, want)
	}
}

func quiet(t *testing.T, ch <-chan answered) {
	t.Helper()
	select {
	case got := <-ch:
		t.Fatalf("%+v, want no answer", got)
	case <-time.After(200 * time.Millisecond):
		synctest.Wait() // a wait looks again at this same moment
	}
}

// next sends a message and checks what the sender is told.
func (p *pair) next(from, to localhub.Caller, want string) string {
	p.t.Helper()
	r := p.sent(from, addressOf(to), "x")
	if r.Next != want {
		p.t.Errorf("next is %q, want %q", r.Next, want)
	}
	return r.MessageID
}

func (p *pair) hold(from, to localhub.Caller, want string) {
	p.t.Helper()
	p.keys++
	r, err := p.e.Service.Send(ctx, from, localapi.SendRequest{To: addressOf(to), Text: "held", Hold: true, Key: fmt.Sprintf("key-%d", p.keys)})
	if err != nil || r.Next != want {
		p.t.Errorf("held: next is %q, %v; want %q", r.Next, err, want)
	}
}

func TestWakeOncePerMessage(t *testing.T) {
	bubble(t, func(p *pair) {
		w := p.wait(200)
		p.next(p.a, p.b, "waking")
		ends(t, w, "wake")
		w = p.wait(200) // nothing has been shown, and the message has had its wake
		quiet(t, w)
		p.hold(p.a, p.b, "waiting for its next prompt")
		quiet(t, w)
		p.next(p.a, p.b, "waking")
		ends(t, w, "wake")
	})
}

// The oldest message is claimed first, so one that a hook has no room for can
// still wake.
func TestEachMessageHasAWake(t *testing.T) {
	bubble(t, func(p *pair) {
		for range 3 {
			p.send(p.a, p.b, "x")
		}
		for range 3 {
			ends(t, p.wait(200), "wake")
		}
		quiet(t, p.wait(200))
	})
}

// After Esc and after an error of the API no hook runs. Only the client's own file
// changes.
func TestWakeAfterATurnThatRanNoHook(t *testing.T) {
	bubble(t, func(p *pair) {
		p.e.ClaudeRow(200, idB, "busy")
		w := p.wait(200)
		p.next(p.a, p.b, "arriving between steps")
		quiet(t, w)
		p.e.ClaudeRow(200, idB, "waiting")
		quiet(t, w)
		p.e.ClaudeRow(200, idB, "idle")
		ends(t, w, "wake")
	})
}

// The waiter of a session's first hook stays until a wake, so the hub hears of the end
// of a turn from another process.
func TestWakeOfALead(t *testing.T) {
	bubble(t, func(p *pair) {
		w := p.waitWith(ctx, 200, start(idB))
		lead(t, p.e, 200)
		stop := claude("stop", idB)
		p.next(p.a, p.b, "arriving between steps")
		p.e.Clock.Advance(time.Hour)
		quiet(t, w)
		p.e.Hook(200, stop)
		p.e.Clock.Advance(3*time.Second - time.Millisecond)
		p.hold(p.a, p.b, "arriving between steps")
		quiet(t, w)
		p.e.Clock.Advance(time.Millisecond)
		ends(t, w, "wake")

		must(t, p.shown(p.prompt(200), true, true))
		w = p.waitWith(ctx, 200, claude("prompt", idB))
		p.e.Hook(200, stop)
		p.e.Clock.Advance(time.Minute)
		quiet(t, w)
		p.next(p.a, p.b, "waking")
		ends(t, w, "wake")
	})
}

// Its main conversation takes a message while the agent works. The row says busy, so a wake
// without an effect shows only by the silence after it. A call of the agent itself (without
// a hook event) neither keeps the session from being woken nor counts as an effect of a wake.
func TestWakeBesideABackgroundAgent(t *testing.T) {
	const check = 10 * time.Second
	for name, c := range map[string]struct {
		before, after func(p *pair)
		failed        bool
	}{
		"silence":               {func(*pair) {}, func(*pair) {}, true},
		"the agent calls first": {func(p *pair) { callerOf(p.t, p.e, 200) }, func(*pair) {}, true},
		"only the agent calls":  {func(*pair) {}, func(p *pair) { callerOf(p.t, p.e, 200) }, true},
		"a request after 30 s":  {func(*pair) {}, func(p *pair) { p.tool(200) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(p *pair) {
				p.prompt(200)
				p.e.ClaudeRow(200, idB, "busy")
				w := p.waitWith(ctx, 200, background(idB))
				p.hold(p.a, p.b, "arriving between steps")
				p.e.Clock.Advance(3 * time.Second)
				c.before(p)
				id := p.next(p.a, p.b, "waking")
				ends(p.t, w, "wake")
				time.Sleep(30 * time.Second)
				c.after(p)
				time.Sleep(time.Minute - 30*time.Second - time.Millisecond)
				p.noticed()
				time.Sleep(time.Millisecond)
				synctest.Wait()
				if c.failed {
					p.noticed(id)
				} else {
					p.noticed()
				}
			}, wakeCheck(check))
		})
	}
}

// A session can have its next wake before the check of the one before it is over. The hub
// after this one has to check that one.
func TestCheckOfAnEarlierWake(t *testing.T) {
	const check = 10 * time.Second
	bubble(t, func(p *pair) {
		pending := func(when string, want int) {
			t.Helper()
			synctest.Wait()
			if n := p.e.Count(`SELECT count(*) FROM local_sessions WHERE woken_at IS NOT NULL`); n != want {
				t.Errorf("%s: %d wakes to check, want %d", when, n, want)
			}
		}
		w := p.wait(200)
		p.next(p.a, p.b, "waking")
		ends(t, w, "wake")
		time.Sleep(check / 2)
		w = p.wait(200) // its Stop hook: the first wake had an effect
		p.next(p.a, p.b, "waking")
		ends(t, w, "wake")
		time.Sleep(check / 2)
		pending("the check of the first is over", 1)
		time.Sleep(check / 2)
		pending("that of the second too", 0)
	}, wakeCheck(check))
}

// The read that finds the teammates and the wakes from before the hub started can fail.
func TestRecallIsTriedAgain(t *testing.T) {
	var stop chan struct{}
	var o localhub.Options
	bubble(t, func(p *pair) {
		id := p.wakeLead()
		close(stop)
		rename := func(from, to string) {
			t.Helper()
			_, err := p.e.Hub.DB.Exec(`ALTER TABLE ` + from + ` RENAME TO ` + to)
			must(t, err)
		}
		rename("local_sessions", "away")
		o.Stop = make(chan struct{})
		p.e.Service = localhub.New(o)
		running, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			p.e.Service.Run(running)
		}()
		synctest.Wait()
		rename("away", "local_sessions")

		p.e.Clock.Advance(time.Second)
		w := p.wait(100)
		time.Sleep(59 * time.Second)
		own := p.next(p.b, p.a, "waking") // the check of this wake has begun when the read is tried again
		ends(t, w, "wake")
		time.Sleep(time.Second)
		synctest.Wait()
		must(t, p.shown(p.tool(100))) // so it had an effect, and its message still waits
		time.Sleep(time.Minute)
		synctest.Wait()
		p.noticed(id)
		if n := p.e.Count(`SELECT count(*) FROM local_notices WHERE ref = ?`, own); n != 0 {
			t.Error("the wake of the new hub counts as ignored")
		}
		p.e.Hook(200, claude("stop", idB))
		p.e.Clock.Advance(3 * time.Second)
		if got := stateOf(t, p.e, 200); got != localapi.StateIdle {
			t.Errorf("the lead is %q after its turn, want idle", got)
		}
		cancel()
		<-done
	}, wakeCheck(10*time.Second), func(opts *localhub.Options) {
		stop = make(chan struct{})
		opts.Stop = stop
		o = *opts
	})
}

// The user can type the next prompt while the lead works. The stop of the first turn then
// comes at the start of the second.
func TestLeadIsNotWokenInATurnTypedAhead(t *testing.T) {
	bubble(t, func(p *pair) {
		w := p.waitWith(ctx, 200, start(idB))
		lead(t, p.e, 200)
		stop := claude("stop", idB)
		p.prompt(200)
		p.prompt(200)
		p.e.Hook(200, stop)
		p.e.Clock.Advance(time.Hour)
		p.next(p.a, p.b, "arriving between steps")
		quiet(t, w)
		p.e.Hook(200, stop)
		p.e.Clock.Advance(3 * time.Second)
		ends(t, w, "wake")
	})
}

// The hooks of a process are served one after the other, and a stop can still wait for
// its turn when the user prompts again.
func TestLeadPromptsBeforeItsStopIsServed(t *testing.T) {
	bubble(t, func(p *pair) {
		lead(t, p.e, 200)
		release := p.holdWriter()
		hooked := make(chan error, 3)
		hook := func(event, model string) {
			r := claude(event, idB)
			r.Model = model
			go func() {
				_, err := p.e.Service.Hook(ctx, 200, r)
				hooked <- err
			}()
			synctest.Wait()
		}
		hook("tool", "m-2") // it has to save that, so the others wait for it
		p.writing(1)
		hook("stop", "")
		hook("prompt", "")
		release()
		must(t, errors.Join(<-hooked, <-hooked, <-hooked))
		p.e.Clock.Advance(time.Hour)
		p.hold(p.a, p.b, "arriving between steps")
	})
}

func TestMessageBeforeWaiter(t *testing.T) {
	bubble(t, func(p *pair) {
		p.send(p.a, p.b, "one")
		at := time.Now()
		ends(t, p.wait(200), "wake")
		if took := time.Since(at); took != 0 {
			t.Errorf("woken after %s, want at once", took)
		}
	})
}

// Claude starts a turn's waiter together with its prompt hook, and its file may
// still say idle.
func TestNoWakeBesideThePromptHook(t *testing.T) {
	prompt := claude("prompt", idB)
	for name, f := range map[string]func(t *testing.T, p *pair){
		"shown": func(t *testing.T, p *pair) {
			r := p.e.Hook(200, prompt)
			w := p.waitWith(ctx, 200, prompt)
			quiet(t, w)
			must(t, p.shown(r, true))
			p.e.Clock.Advance(time.Minute)
			quiet(t, w)
		},
		"the waiter is first": func(t *testing.T, p *pair) {
			w := p.waitWith(ctx, 200, prompt)
			quiet(t, w)
			must(t, p.shown(p.e.Hook(200, prompt), true))
			p.e.Clock.Advance(time.Minute)
			quiet(t, w)
		},
		"the hook died": func(t *testing.T, p *pair) {
			p.e.Hook(200, prompt)
			w := p.waitWith(ctx, 200, prompt)
			p.e.Clock.Advance(2*time.Second - time.Millisecond)
			quiet(t, w)
			p.e.Clock.Advance(time.Millisecond)
			ends(t, w, "wake")
		},
		"a tool hook has the lease": func(t *testing.T, p *pair) {
			r := p.tool(200)
			w := p.wait(200)
			quiet(t, w)
			must(t, p.shown(r)) // given back, and nothing was shown
			ends(t, w, "wake")
		},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(p *pair) {
				p.send(p.a, p.b, "one")
				f(p.t, p)
			})
		})
	}
}

func TestPromptsOfOtherSessions(t *testing.T) {
	bubble(t, func(p *pair) {
		p.prompt(200) // with nothing to show, so it takes no lease
		p.e.Clock.Advance(time.Second)
		p.prompt(100)
		w := p.wait(200)
		p.send(p.a, p.b, "one")
		quiet(t, w)
		p.e.Clock.Advance(time.Second)
		ends(t, w, "wake")
		p.prompt(100)
		if n := p.e.Service.Prompts(); n != 1 {
			t.Errorf("%d prompts are kept, want only the one that still counts", n)
		}
	})
}

// holdWriter makes every write wait until release is called.
func (p *pair) holdWriter() (release func()) {
	p.t.Helper()
	held, end, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- p.e.Hub.DB.Tx(ctx, func(*sql.Tx) error {
			close(held)
			<-end
			return nil
		})
	}()
	<-held
	release = sync.OnceFunc(func() {
		close(end)
		must(p.t, <-done)
		synctest.Wait()
	})
	p.t.Cleanup(release)
	return release
}

// writing checks how many writes wait for the one that holdWriter made.
func (p *pair) writing(want int) {
	p.t.Helper()
	synctest.Wait()
	if n := p.e.Hub.DB.WritesWaiting(); n != want {
		p.t.Fatalf("%d writes wait, want %d", n, want)
	}
}

// A claim may have to wait for other writes, and what it was for can change
// meanwhile.
func TestClaimThatHasToWait(t *testing.T) {
	stop := claude("stop", idB)
	unclaimed := func(p *pair) {
		p.t.Helper()
		if n := p.e.Count(`SELECT count(*) FROM local_sessions WHERE woken_seq > 0`); n != 0 {
			p.t.Error("the message has had its wake")
		}
	}
	for name, f := range map[string]func(t *testing.T, p *pair){
		"the waiter died": func(t *testing.T, p *pair) {
			p.send(p.a, p.b, "one")
			release := p.holdWriter()
			gone, cancel := context.WithCancel(ctx)
			w := p.waitWith(gone, 200, stop)
			p.writing(1)
			cancel()
			release()
			if got := <-w; !errors.Is(got.err, context.Canceled) {
				t.Errorf("the waiter that died: %+v", got)
			}
			unclaimed(p)
			ends(t, p.wait(200), "wake")
		},
		"another waiter came for the one that died": func(t *testing.T, p *pair) {
			p.send(p.a, p.b, "one")
			release := p.holdWriter()
			gone, cancel := context.WithCancel(ctx)
			p.waitWith(gone, 200, stop)
			p.writing(1)
			cancel()
			synctest.Wait()
			w := p.wait(200)
			release()
			ends(t, w, "wake")
		},
		"its user prompted": func(t *testing.T, p *pair) {
			p.send(p.a, p.b, "one")
			release := p.holdWriter()
			w := p.wait(200)
			p.writing(1)
			r := p.prompt(200) // and the state file still says idle
			release()
			quiet(t, w)
			unclaimed(p)
			must(t, p.shown(r, true))
			p.e.Clock.Advance(time.Minute)
			quiet(t, w)
		},
		"its user prompted, and the hook has to save something too": func(t *testing.T, p *pair) {
			p.send(p.a, p.b, "one")
			release := p.holdWriter()
			w := p.wait(200)
			p.writing(1)
			prompt := claude("prompt", idB)
			prompt.Title = "a new title"
			hooked := make(chan localapi.HookResponse, 1)
			go func() {
				r, err := p.e.Service.Hook(ctx, 200, prompt)
				if err != nil {
					t.Error(err)
				}
				hooked <- r
			}()
			p.writing(2)
			release()
			must(t, p.shown(<-hooked, true))
			quiet(t, w)
			unclaimed(p)
		},
		"its user prompted, behind a hook that has to save something": func(t *testing.T, p *pair) {
			p.send(p.a, p.b, "one")
			release := p.holdWriter()
			w := p.wait(200)
			p.writing(1)
			hooked := make(chan error, 2)
			hook := func(r localapi.HookRequest) {
				_, err := p.e.Service.Hook(ctx, 200, r)
				hooked <- err
			}
			tool := claude("tool", idB)
			tool.Model = "m-2"
			go hook(tool)
			p.writing(2)
			go hook(claude("prompt", idB))
			p.writing(2)
			release()
			must(t, errors.Join(<-hooked, <-hooked))
			quiet(t, w)
			unclaimed(p)
		},
		"it began to work": func(t *testing.T, p *pair) {
			p.send(p.a, p.b, "one")
			release := p.holdWriter()
			w := p.wait(200)
			p.writing(1)
			p.e.ClaudeRow(200, idB, "busy")
			release()
			quiet(t, w)
			unclaimed(p)
			p.e.ClaudeRow(200, idB, "idle")
			ends(t, w, "wake")
		},
		"a lead began to work, and its row said busy all the time": func(t *testing.T, p *pair) {
			lead(t, p.e, 200)
			p.send(p.a, p.b, "one")
			w := p.wait(200)
			release := p.holdWriter()
			p.e.Clock.Advance(3 * time.Second)
			time.Sleep(20 * time.Millisecond)
			p.writing(1)
			callerOf(t, p.e, 200)
			release()
			quiet(t, w)
			unclaimed(p)
			p.e.Hook(200, stop)
			p.e.Clock.Advance(3 * time.Second)
			ends(t, w, "wake")
		},
		"its process went to another session": func(t *testing.T, p *pair) {
			p.e.ClaudeRow(200, idB, "busy")
			p.send(p.a, p.b, "one")
			w := p.wait(200)
			release := p.holdWriter()
			hooked := make(chan error, 1)
			go func() {
				_, err := p.e.Service.Hook(ctx, 200, source("fork", idC))
				hooked <- err
			}()
			p.writing(1)
			p.e.ClaudeRow(200, idB, "idle") // the file still names the session before
			time.Sleep(20 * time.Millisecond)
			p.writing(2)
			release()
			must(t, <-hooked)
			quiet(t, w)
			unclaimed(p)
		},
	} {
		t.Run(name, func(t *testing.T) { bubble(t, func(p *pair) { f(p.t, p) }) })
	}
}

func TestMessageIsClaimedOnce(t *testing.T) {
	bubble(t, func(p *pair) {
		p.e.ClaudeRow(200, idB, "busy")
		p.send(p.a, p.b, "one")
		p.wait(200)
		p.e.ClaudeRow(200, idB, "idle") // the wait sees it at its next look
		seq := int64(p.e.Count(`SELECT event_seq FROM deliveries WHERE recipient = ?`, p.b.Peer))
		for _, want := range []bool{true, false} {
			if won, err := p.e.Service.Claim(ctx, 200, seq); err != nil || won != want {
				t.Errorf("won %t, %v; want %t", won, err, want)
			}
			if want { // the wait has not returned yet, but it is no route any more
				p.hold(p.a, p.b, "arriving between steps")
			}
		}
	})
}

func TestTwoWaitersOneWake(t *testing.T) {
	bubble(t, func(p *pair) {
		first := p.wait(200)
		ends(t, p.wait(200), "not_needed")
		p.next(p.a, p.b, "waking")
		ends(t, first, "wake")

		// Without a record nobody can tell yet which of them is needed.
		p.e.Proc(300, 1, "claude")
		p.e.ClaudeRow(300, idC, "idle")
		waits := []<-chan answered{p.waitWith(ctx, 300, claude("stop", idC)), p.waitWith(ctx, 300, claude("stop", idC))}
		quiet(t, waits[0])
		quiet(t, waits[1])
		p.e.Hook(300, start(idC))
		synctest.Wait() // until both have seen the record
		p.send(p.a, callerOf(t, p.e, 300), "x")
		synctest.Wait()
		var results []string
		for _, w := range waits {
			results = append(results, (<-w).Result)
		}
		if slices.Sort(results); !slices.Equal(results, []string{"not_needed", "wake"}) {
			t.Errorf("two waiters for one message: %q", results)
		}
	})
}

// After enable during a turn, the stop hook arms before any hook that registers.
func TestWaiterFollowsTheProcess(t *testing.T) {
	bubble(t, func(p *pair) {
		p.e.Proc(300, 1, "claude")
		p.e.ClaudeRow(300, idC, "idle")
		w := p.waitWith(ctx, 300, claude("stop", idC))
		if n := p.e.Count(`SELECT count(*) FROM local_sessions WHERE pid = 300`); n != 0 {
			t.Error("a stop waiter registered a session")
		}
		for _, step := range []localapi.HookRequest{start(idC), source("clear", idD), source("fork", idE)} {
			p.e.ClaudeRow(300, step.SessionID, "idle")
			p.e.Hook(300, step)
			synctest.Wait()
			p.routes(step.Source, step.SessionID)
		}
		// The session from before the /branch does not run any more.
		if r := p.sent(p.a, "claude:"+idD, "for the old one"); r.Next != "not running" {
			t.Errorf("next is %q", r.Next)
		}
		quiet(t, w)
		p.next(p.a, callerOf(t, p.e, 300), "waking")
		ends(t, w, "wake")

		p.e.Proc(400, 1, "claude")
		p.e.ClaudeRow(400, "first", "idle")
		w = p.waitWith(ctx, 400, start("first")) // its hook can come later
		p.next(p.a, callerOf(t, p.e, 400), "waking")
		ends(t, w, "wake")
	})
}

func TestLongMessageWakesOnce(t *testing.T) {
	bubble(t, func(p *pair) {
		w := p.wait(200)
		p.send(p.a, p.b, strings.Repeat("x", 6000))
		ends(t, w, "wake")
		must(t, p.shown(p.prompt(200), false))
		w = p.wait(200)
		p.e.Clock.Advance(time.Minute)
		quiet(t, w)
	})
}

func TestFifteenWakes(t *testing.T) {
	bubble(t, func(p *pair) {
		var want, got []string
		for i := range 15 {
			w := p.wait(200)
			want = append(want, fmt.Sprintf("text %d", i))
			if r := p.sent(p.a, addressOf(p.b), want[i]); r.Next != "waking" {
				t.Errorf("round %d: next is %q", i, r.Next)
			}
			ends(t, w, "wake")
			r := p.prompt(200)
			for _, m := range r.Messages {
				got = append(got, m.Text)
			}
			must(t, p.shown(r, true))
			p.e.Clock.Advance(2 * time.Second)
			time.Sleep(time.Second) // until the wake is checked
		}
		if !slices.Equal(got, want) {
			t.Errorf("shown: %q", got)
		}
	})
}

// noticed checks which messages a's next prompt says did not wake b.
func (p *pair) noticed(ids ...string) {
	p.t.Helper()
	var got, want []string
	for _, n := range p.prompt(100).Notices {
		got = append(got, n.Text)
	}
	for _, id := range ids {
		want = append(want, localapi.TextWakeFailed(id, "claude:"+idB))
	}
	if !slices.Equal(got, want) {
		p.t.Errorf("notices %q, want %q", got, want)
	}
	if n := p.e.Count(`SELECT count(*) FROM local_notices`); n != len(ids) {
		p.t.Errorf("%d notices are stored, want %d", n, len(ids))
	}
}

func TestIgnoredWake(t *testing.T) {
	const check = 10 * time.Second
	woken := func(p *pair) string {
		p.t.Helper()
		w := p.wait(200)
		id := p.next(p.a, p.b, "waking")
		ends(p.t, w, "wake")
		return id
	}
	run := func(name string, f func(p *pair)) {
		t.Run(name, func(t *testing.T) { bubble(t, f, wakeCheck(check)) })
	}
	run("ignored", func(p *pair) {
		first := woken(p)
		second := p.next(p.a, p.b, "arriving between steps") // the state file lags behind
		p.hold(p.a, p.b, "arriving between steps")
		terminal, err := p.e.Service.Caller(ctx, 1, localapi.CallerShell)
		must(p.t, err)
		p.next(terminal, p.b, "arriving between steps") // no hook could tell a terminal
		time.Sleep(check - time.Millisecond)
		third := p.next(p.a, p.b, "arriving between steps")
		p.noticed()
		time.Sleep(time.Millisecond)
		synctest.Wait()
		p.next(p.a, p.b, "waiting for its next prompt")
		if s := p.statuses(p.a, first); s != "waiting" {
			p.t.Errorf("the message is %s", s)
		}
		p.noticed(first, second, third)
	})
	run("twice", func(p *pair) {
		first := woken(p)
		time.Sleep(check)
		synctest.Wait()
		second := woken(p)
		time.Sleep(check)
		synctest.Wait()
		p.noticed(first, second)
	})
	run("another state", func(p *pair) {
		woken(p)
		p.e.ClaudeRow(200, idB, "waiting")
		p.next(p.a, p.b, "waiting for its user")
	})
	for name, f := range map[string]func(p *pair){
		"working":       func(p *pair) { p.e.ClaudeRow(200, idB, "busy") }, // the first call of the model is slow
		"a stop waiter": func(p *pair) { p.waitWith(ctx, 200, claude("stop", idB)) },
		"a tool hook":   func(p *pair) { p.e.Hook(200, claude("tool", idB)) },
		"a command":     func(p *pair) { callerOf(p.t, p.e, 200) },
	} {
		run(name, func(p *pair) {
			woken(p)
			time.Sleep(check - time.Millisecond)
			f(p)
			time.Sleep(time.Millisecond)
			synctest.Wait()
			p.noticed()
		})
	}
}

// wakeLead wakes b, a lead whose row says busy.
func (p *pair) wakeLead() (id string) {
	p.t.Helper()
	lead(p.t, p.e, 200)
	w := p.wait(200)
	p.e.Clock.Advance(3 * time.Second)
	id = p.next(p.a, p.b, "waking")
	ends(p.t, w, "wake")
	return id
}

// The message of a teammate starts a turn without a prompt hook, so a lead that seemed
// idle can be at work, and its first request can take a while.
func TestIgnoredWakeOfALead(t *testing.T) {
	const check = 10 * time.Second
	for name, f := range map[string]func(p *pair, id string){
		"silence": func(p *pair, id string) {
			time.Sleep(check - time.Millisecond)
			p.hold(p.a, p.b, "arriving between steps")
			time.Sleep(time.Millisecond)
			synctest.Wait()
			p.hold(p.a, p.b, "waiting for its next prompt")
			time.Sleep(time.Minute - check - time.Millisecond)
			p.noticed()
			time.Sleep(time.Millisecond)
			synctest.Wait()
			p.noticed(id)
			if n := p.e.Count(`SELECT count(*) FROM local_sessions WHERE woken_at IS NOT NULL`); n != 0 {
				p.t.Error("the next hub would check it again")
			}
		},
		"a request after 30 s": func(p *pair, _ string) {
			time.Sleep(30 * time.Second)
			p.tool(200)
			time.Sleep(time.Minute)
			p.noticed()
		},
		"no doubt about its row since the claim": func(p *pair, id string) {
			p.e.Kill(210)
			p.e.ClaudeRow(200, idB, "idle")
			stateOf(p.t, p.e, 200)
			p.e.ClaudeRow(200, idB, "busy")
			time.Sleep(time.Minute - time.Millisecond)
			p.noticed()
			time.Sleep(time.Millisecond)
			synctest.Wait()
			p.noticed(id)
		},
		"its row is right again": func(p *pair, id string) {
			p.e.ClaudeRow(200, idB, "idle")
			time.Sleep(check)
			synctest.Wait()
			p.noticed(id)
		},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(p *pair) { f(p, p.wakeLead()) }, wakeCheck(check))
		})
	}
}

// The state file lags behind a wake, but not for as long as the hub waits for an
// effect of it. By then the woken turn can be over.
func TestNextAfterAWokenTurn(t *testing.T) {
	bubble(t, func(p *pair) {
		w := p.wait(200)
		p.next(p.a, p.b, "waking")
		ends(t, w, "wake")
		p.hold(p.a, p.b, "arriving between steps")

		must(t, p.shown(p.prompt(200), true, true))
		w = p.waitWith(ctx, 200, claude("prompt", idB))
		p.e.Clock.Advance(2*time.Second - time.Millisecond)
		p.hold(p.a, p.b, "arriving between steps")
		p.e.Clock.Advance(time.Millisecond)
		p.hold(p.a, p.b, "waiting for its next prompt")
		quiet(t, w)
		p.next(p.a, p.b, "waking")
		ends(t, w, "wake")
	}, wakeCheck(10*time.Second))
}

func TestIgnoredWakeAfterARestart(t *testing.T) {
	const check = 10 * time.Second
	for _, c := range []struct {
		name    string
		between func(p *pair)
		failed  bool
	}{
		{"ignored", func(*pair) {}, true},
		{"59 minutes ago", func(p *pair) { p.e.Clock.Advance(59 * time.Minute) }, true},
		{"over an hour ago", func(p *pair) { p.e.Clock.Advance(time.Hour + time.Second) }, false},
		{"shown", func(p *pair) {
			must(p.t, p.shown(p.prompt(200), true))
			p.send(p.a, p.b, "two") // has had no wake yet
		}, false},
		{"ended", func(p *pair) { p.e.Kill(200) }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			var stop chan struct{}
			var o localhub.Options
			bubble(t, func(p *pair) {
				w := p.wait(200)
				id := p.send(p.a, p.b, "one")
				ends(t, w, "wake")
				close(stop)
				c.between(p)
				time.Sleep(2 * check)
				if n := p.e.Count(`SELECT count(*) FROM local_notices`); n != 0 {
					t.Fatalf("a hub that has stopped added %d notices", n)
				}

				o.Stop = make(chan struct{})
				p.e.Service = localhub.New(o)
				running, cancel := context.WithCancel(ctx)
				done := make(chan struct{})
				go func() {
					defer close(done)
					p.e.Service.Run(running)
				}()
				synctest.Wait()
				if c.failed { // the state file has had its time to follow
					p.hold(p.a, p.b, "waiting for its next prompt")
				}
				time.Sleep(check)
				synctest.Wait()
				if c.failed {
					p.noticed(id)
				} else {
					p.noticed()
				}
				if n := p.e.Count(`SELECT count(*) FROM local_sessions WHERE woken_at IS NOT NULL`); c.failed && n != 0 {
					t.Error("the next hub would check it again")
				}
				cancel()
				<-done
			}, wakeCheck(check), func(opts *localhub.Options) {
				stop = make(chan struct{})
				opts.Stop = stop
				o = *opts
			})
		})
	}
}

// A session is checked by whether its row is in doubt, not by whether it ever had a teammate.
func TestIgnoredWakeAfterTheDoubt(t *testing.T) {
	const check = 10 * time.Second
	for name, c := range map[string]struct {
		between func(p *pair)
		failed  bool // the row says busy, and that proves nothing
	}{
		"believed again": {func(p *pair) {
			p.e.Kill(210)
			p.e.ClaudeRow(200, idB, "idle")
		}, false},
		"after /branch": {func(p *pair) {
			p.e.Hook(200, source("fork", idC))
			p.e.Hook(200, source("resume", idB)) // it is another record in between
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			bubble(t, func(p *pair) {
				lead(t, p.e, 200)
				c.between(p)
				p.e.Clock.Advance(3 * time.Second)
				w := p.wait(200)
				p.e.Clock.Advance(3 * time.Second)
				id := p.next(p.a, p.b, "waking")
				ends(t, w, "wake")
				p.e.ClaudeRow(200, idB, "busy")
				time.Sleep(2 * time.Minute)
				synctest.Wait()
				if c.failed {
					p.noticed(id)
				} else {
					p.noticed()
				}
			}, wakeCheck(check))
		})
	}
}

// The next hub does not know when the turn of a lead ended, so it calls it working. That
// is no sign that the wake had an effect.
func TestIgnoredWakeOfALeadAfterARestart(t *testing.T) {
	const check = 10 * time.Second
	for name, asks := range map[string]bool{"silence": false, "a request after 30 s": true} {
		t.Run(name, func(t *testing.T) {
			var stop chan struct{}
			var o localhub.Options
			bubble(t, func(p *pair) {
				id := p.wakeLead()
				time.Sleep(2 * check)
				close(stop)
				synctest.Wait()

				o.Stop = make(chan struct{})
				p.e.Service = localhub.New(o)
				running, cancel := context.WithCancel(ctx)
				done := make(chan struct{})
				go func() {
					defer close(done)
					p.e.Service.Run(running)
				}()
				synctest.Wait()
				p.hold(p.a, p.b, "arriving between steps")
				time.Sleep(30 * time.Second)
				if asks {
					p.tool(200)
				}
				time.Sleep(30*time.Second - time.Millisecond)
				p.noticed()
				time.Sleep(time.Millisecond)
				synctest.Wait()
				if asks {
					p.noticed()
				} else {
					p.noticed(id)
				}
				cancel()
				<-done
			}, wakeCheck(check), func(opts *localhub.Options) {
				stop = make(chan struct{})
				opts.Stop = stop
				o = *opts
			})
		})
	}
}

// A waiter can be back before the next hub looks at the wakes of the one before.
func TestRecheckKeepsTheRoute(t *testing.T) {
	var stop chan struct{}
	var o localhub.Options
	bubble(t, func(p *pair) {
		w := p.wait(200)
		p.send(p.a, p.b, "one")
		ends(t, w, "wake")
		close(stop)

		again := make(chan struct{})
		defer close(again)
		o.Stop = again
		p.e.Service = localhub.New(o)
		w = p.wait(200)
		running, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			p.e.Service.Run(running)
		}()
		synctest.Wait()
		p.next(p.a, p.b, "waking")
		ends(t, w, "wake")
		cancel()
		<-done
	}, wakeCheck(10*time.Second), func(opts *localhub.Options) {
		stop = make(chan struct{})
		opts.Stop = stop
		o = *opts
	})
}

// A change that comes just after a wait has looked must make it look again.
func TestWaitMissesNoChange(t *testing.T) {
	park := func(p *pair, pid int, read func()) <-chan answered {
		ch := make(chan answered, 1)
		go func() {
			resp, err := p.e.Service.Park(ctx, pid, read)
			ch <- answered{resp, err}
		}()
		synctest.Wait()
		return ch
	}
	t.Run("of the session", func(t *testing.T) {
		bubble(t, func(p *pair) {
			p.e.Proc(300, 1, "claude")
			p.e.ClaudeRow(300, idC, "idle")
			w := park(p, 300, sync.OnceFunc(func() { p.e.Hook(300, start(idC)) }))
			p.next(p.a, callerOf(t, p.e, 300), "waking")
			ends(t, w, "wake")
		})
	})
	t.Run("of its messages", func(t *testing.T) {
		bubble(t, func(p *pair) {
			var taken []*sql.Conn // all connections, so the read of the messages has to wait
			w := park(p, 200, sync.OnceFunc(func() {
				for range p.e.Hub.DB.Stats().MaxOpenConnections {
					c, err := p.e.Hub.DB.Conn(ctx)
					must(t, err)
					taken = append(taken, c)
				}
			}))
			if n := p.e.Hub.Log.Waiters(p.b.Peer); n != 1 {
				t.Errorf("%d waits for new messages before the read, want 1", n)
			}
			for _, c := range taken {
				must(t, c.Close())
			}
			p.next(p.a, p.b, "waking")
			ends(t, w, "wake")
		})
	})
}

// After a restart of the hub every waiter comes back, and its session has done
// nothing.
func TestRetryIsNoActivity(t *testing.T) {
	bubble(t, func(p *pair) {
		active := func() time.Time {
			t.Helper()
			all, err := p.e.Service.Sessions(ctx, true)
			must(t, err)
			i := slices.IndexFunc(all, func(s localapi.Session) bool { return s.ID == idB })
			at, err := time.Parse(time.RFC3339, all[i].LastActiveAt)
			must(t, err)
			return at
		}
		wait := func(r localapi.HookRequest) {
			t.Helper()
			gone, cancel := context.WithCancel(ctx)
			w := p.waitWith(gone, 200, r)
			quiet(t, w)
			cancel()
			<-w
			synctest.Wait()
		}
		before := active()
		p.e.Clock.Advance(72 * time.Hour)
		retry := claude("stop", idB)
		retry.Retry = true
		wait(retry)
		if at := active(); !at.Equal(before) {
			t.Errorf("a retry moved the last activity by %s", at.Sub(before))
		}
		retry.Model = "m-2" // so there is something to save
		wait(retry)
		if n := p.e.Count(`SELECT count(*) FROM local_sessions WHERE model = 'm-2'`); n != 1 {
			t.Error("a retry did not save the model")
		}
		if at := active(); !at.Equal(before) {
			t.Errorf("a retry that saved something moved the last activity by %s", at.Sub(before))
		}
		wait(claude("stop", idB)) // the first attempt, and every one of an older waiter
		if at := active(); at.Sub(before) != 72*time.Hour {
			t.Errorf("a stop moved the last activity by %s, want 72h", at.Sub(before))
		}

		p.e.Proc(300, 1, "claude")
		first := source("startup", idC)
		first.Retry = true // no waiter sends this, but a record always has a time
		p.waitWith(ctx, 300, first)
		must(t, p.e.Service.EndGone(ctx))
	})
}

func TestDeadWaiter(t *testing.T) {
	bubble(t, func(p *pair) {
		gone, cancel := context.WithCancel(ctx)
		w := p.waitWith(gone, 200, claude("stop", idB))
		if who, err := p.e.Service.Whoami(ctx, p.b); err != nil || !who.Wake {
			t.Errorf("with a waiter: %+v, %v", who, err)
		}
		cancel()
		if got := <-w; !errors.Is(got.err, context.Canceled) {
			t.Fatalf("%+v", got)
		}
		p.next(p.a, p.b, "waiting for its next prompt")
		ends(t, p.wait(200), "wake") // so nothing was claimed for the one that is gone
	})
}

// A client can be killed and its session resumed before the hub notices that the
// connection of the old waiter is gone.
func TestResumedSessionHasItsOwnWaiter(t *testing.T) {
	bubble(t, func(p *pair) {
		gone, cancel := context.WithCancel(ctx)
		old := p.waitWith(gone, 200, claude("stop", idB))
		p.e.Kill(200)
		p.e.Proc(300, 1, "claude")
		p.e.ClaudeRow(300, idB, "idle")
		w := p.waitWith(ctx, 300, source("resume", idB))
		quiet(t, w)
		cancel()
		<-old
		synctest.Wait()
		p.next(p.a, callerOf(t, p.e, 300), "waking")
		ends(t, w, "wake")
	})
}

func TestNotNeeded(t *testing.T) {
	bubble(t, func(p *pair) {
		p.e.Proc(500, 1, "agy", "agy", "-p", "x")
		ends(t, p.agyWait(ctx, 500, idC), "not_needed")
		p.e.Proc(300, 1, "claude", "claude", "-p", "x")
		ends(t, p.waitWith(ctx, 300, start(idC)), "not_needed")
		p.e.Proc(400, 1, "claude", "claude", "--agent-id", "t", "--parent-session-id", idA)
		for _, event := range []string{"session-start", "stop"} {
			ends(t, p.waitWith(ctx, 400, claude(event, "teammate")), "not_needed")
		}
		if _, err := p.e.Service.Waiter(ctx, 200, agy("stop", idB)); codeOf(err) != "invalid_value" {
			t.Errorf("a waiter for agy: %v", err)
		}
		if _, err := p.e.Service.Waiter(ctx, 1, claude("stop", idB)); codeOf(err) != "caller_unknown" {
			t.Errorf("a waiter outside a client: %v", err)
		}
	})
}

func TestRestartEndsWaits(t *testing.T) {
	var stop chan struct{}
	bubble(t, func(p *pair) {
		p.e.ClaudeRow(200, idB, "busy")
		p.send(p.a, p.b, "one")
		p.e.Proc(300, 1, "claude")
		p.agy(400, "prompt", idD)
		waits := []<-chan answered{p.wait(100), p.wait(200), p.waitWith(ctx, 300, claude("stop", idC)), // which has no record
			p.agyWait(ctx, 400, idC), p.agyWait(ctx, 400, idD)} // the first of them is hidden
		p.e.ClaudeRow(200, idB, "idle")
		at := time.Now()
		close(stop)
		waits = append(waits, p.wait(200))
		for i, w := range waits {
			if got := <-w; got.err != nil || got.Result != "restart" || got.RetryMS != 1000 {
				t.Errorf("waiter %d: %+v", i, got)
			}
		}
		if took := time.Since(at); took > time.Second {
			t.Errorf("the answers took %s", took)
		}
		if n := p.e.Count(`SELECT count(*) FROM local_sessions WHERE woken_seq > 0`); n != 0 {
			t.Error("a message was claimed after the stop")
		}
	}, func(o *localhub.Options) {
		stop = make(chan struct{})
		o.Stop = stop
	})
}

// Like a hook, a waiter that has been killed meanwhile still registers.
func TestWaiterRegistersAfterItsClientLeft(t *testing.T) {
	bubble(t, func(p *pair) {
		p.e.Proc(300, 1, "claude")
		gone, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := p.e.Service.Waiter(gone, 300, start(idC)); !errors.Is(err, context.Canceled) {
			t.Errorf("%v", err)
		}
		if n := p.e.Count(`SELECT count(*) FROM local_sessions WHERE session_id = ?`, idC); n != 1 {
			t.Errorf("%d records, want 1", n)
		}
	})
}

// With nothing waiting, a wait must not run by itself: 40 idle sessions would keep
// the hub busy.
func TestIdleWaitReadsNothing(t *testing.T) {
	bubble(t, func(p *pair) {
		w := p.wait(200)
		_, err := p.e.Hub.DB.Exec(`ALTER TABLE local_sessions RENAME TO gone`) // so a read would end the wait
		must(t, err)
		time.Sleep(time.Hour)
		quiet(t, w)
		p.e.Hub.Log.Notify(p.b.Peer)
		if got := <-w; got.err == nil {
			t.Errorf("a wait that cannot read: %+v, want an error", got)
		}
		if n := p.e.Service.Routes(); n != 0 {
			t.Errorf("%d routes after the only wait has failed", n)
		}
	})
}

// agy makes id the conversation on screen of agy process pid, and runs a hook of it.
func (p *pair) agy(pid int, event, id string) {
	p.t.Helper()
	if p.e.Tree.Client(pid) == "" {
		p.e.Proc(pid, 1, "agy")
	}
	p.e.AgyLock(pid, id)
	p.e.Hook(pid, agy(event, id))
}

// agyWait makes the request of vecnet_wait in conversation id, and returns when it is
// parked or has ended.
func (p *pair) agyWait(ctx context.Context, pid int, id string) <-chan answered {
	p.t.Helper()
	c, err := p.e.Service.Caller(ctx, pid, localapi.CallerAgyMCP(id, id))
	must(p.t, err)
	ch := make(chan answered, 1)
	go func() {
		resp, err := p.e.Service.Wait(ctx, c)
		ch <- answered{resp, err}
	}()
	synctest.Wait()
	return ch
}

func TestHiddenConversationGetsNothing(t *testing.T) {
	bubble(t, func(p *pair) {
		p.agy(300, "prompt", idC)
		w := p.agyWait(ctx, 300, idC)
		p.routes("on screen", idC)
		p.agy(300, "session-start", idD) // /clear: same peer, idC is off screen
		p.routes("hidden")               // also before the wait has seen it
		if r := p.sent(p.a, "agy:"+idD, "x"); r.Next != "waiting for its next prompt" {
			t.Errorf("next is %q", r.Next)
		}
		quiet(t, w)
		if code := p.e.Post(300, localapi.CallerAgyMCP(idC, idC), "/v1/local/inbox", nil, nil); code != 409 {
			t.Errorf("the inbox of a hidden conversation: %d, want 409", code)
		}
		p.e.AgySummary(idC, "", "CASCADE_RUN_STATUS_IDLE")
		p.e.AgySummary(idD, "", "CASCADE_RUN_STATUS_IDLE")
		p.e.Clock.Advance(time.Minute)
		quiet(t, w)
		p.agy(300, "prompt", idC) // the user went back to it
		synctest.Wait()
		p.routes("on screen again", idC)
		quiet(t, w) // the prompt hook may be showing the message
		p.e.Clock.Advance(2 * time.Second)
		ends(t, w, "wake")

		// A hub that has restarted finds the wait of a hidden conversation again.
		p.agy(300, "session-start", idD)
		again := p.agyWait(ctx, 300, idE)
		p.routes("a hidden one")
		p.agy(300, "session-start", idE)
		synctest.Wait()
		p.routes("the other one", idE)
		quiet(t, again)
		p.e.AgySummary(idE, "", "CASCADE_RUN_STATUS_IDLE")
		p.next(p.a, localhub.Caller{Client: "agy", SessionID: idE}, "waking")
		ends(t, again, "wake")
	})
}

// Going to another conversation changes the lock, but need not run a hook.
func TestWaitWithoutTheScreen(t *testing.T) {
	bubble(t, func(p *pair) {
		p.agy(300, "prompt", idC)
		w := p.agyWait(ctx, 300, idC)
		p.e.AgySummary(idC, "", "CASCADE_RUN_STATUS_IDLE")
		p.e.Clock.Advance(time.Minute)
		p.e.AgyLock(300, idD)
		p.routes("another lock")
		p.sent(p.a, "agy:"+idC, "x") // so the wait looks again
		quiet(t, w)
		p.routes("another lock, and a message")
		p.e.AgyLock(300, idC)
		ends(t, w, "wake")
	})
}

// All conversations that a /clear leaves behind have the peer of the current one.
func TestWaitsOfOnePeer(t *testing.T) {
	bubble(t, func(p *pair) {
		var ids []string
		var waits []<-chan answered
		for i := range 6 {
			id := fmt.Sprintf("dddddddd-0000-4000-8000-%012d", i)
			p.agy(300, "session-start", id)
			ids, waits = append(ids, id), append(waits, p.agyWait(ctx, 300, id))
			p.routes("after a /clear", id)
			ends(t, p.agyWait(ctx, 300, id), "not_needed")
		}
		for range 5 {
			for _, id := range ids {
				p.agy(300, "prompt", id)
				synctest.Wait()
				p.routes("back in "+id, id)
			}
		}
		for _, w := range waits {
			quiet(t, w)
		}
		if n := p.e.Count(`SELECT count(*) FROM local_sessions WHERE client = 'agy'`); n != 1 {
			t.Errorf("%d records, want one", n)
		}
	})
}

func TestSubagentWait(t *testing.T) {
	bubble(t, func(p *pair) {
		p.agy(300, "prompt", idC)
		w := p.agyWait(ctx, 300, idC)
		p.sent(p.a, "agy:"+idC, "x")
		sub, err := p.e.Service.Caller(ctx, 300, localapi.CallerAgyMCP(idC, idD))
		must(t, err)
		if _, err := p.e.Service.Wait(ctx, sub); codeOf(err) != "not_main_session" {
			t.Errorf("the wait of a subagent: %v", err)
		}
		p.routes("after the wait of a subagent", idC)
		if n := p.e.Count(`SELECT woken_seq FROM local_sessions WHERE pid = 300`); n != 0 {
			t.Errorf("woken_seq is %d", n)
		}
		quiet(t, w)
	})
}

func TestDeadWait(t *testing.T) {
	bubble(t, func(p *pair) {
		p.agy(300, "prompt", idC)
		gone, cancel := context.WithCancel(ctx)
		w := p.agyWait(gone, 300, idC)
		p.routes("parked", idC)
		cancel()
		if got := <-w; !errors.Is(got.err, context.Canceled) {
			t.Errorf("%+v", got)
		}
		p.routes("gone")
		quiet(t, p.agyWait(ctx, 300, idC))
	})
}

// Without the wait of the conversation on screen, those that a /clear left behind wake
// nobody. The server has no room for more than 64.
func TestNoAskWhileWaiting(t *testing.T) {
	bubble(t, func(p *pair) {
		c := agySession(p.e, 300, idC)
		p.send(c, p.a, "x")
		p.e.Clock.Advance(61 * time.Second)
		asks := func(when, id string, want bool) {
			t.Helper()
			synctest.Wait()
			if got := p.e.Hook(300, agyStop(id)); !got.Registered || got.AskWait != want {
				t.Errorf("%s: %+v, want AskWait %t", when, got, want)
			}
		}
		asks("no wait", idC, true)
		p.agyWait(ctx, 300, idC)
		asks("its own wait", idC, false)
		p.agy(300, "session-start", idD)
		asks("only a hidden one", idD, true)
		gone, cancel := context.WithCancel(ctx)
		p.agyWait(gone, 300, idD)
		asks("a hidden one and its own", idD, false)
		cancel()
		asks("its own has ended", idD, true)
		for i := range 63 {
			if i == 62 {
				asks("63 hidden ones", idD, true)
			}
			p.agyWait(ctx, 300, fmt.Sprintf("ffffffff-0000-4000-8000-%012d", i))
		}
		asks("64 hidden ones", idD, false)
	})
}
