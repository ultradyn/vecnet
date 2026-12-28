//go:build linux

package localhub_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/localapi"
)

// Claude drops what a hook added to a prompt together with the prompt, on Esc before the
// first answer, on Up when it was typed ahead, and when another hook blocks it.
func TestPromptThatIsTakenBack(t *testing.T) {
	// Each step is a hook of the session, and "prompt!" one that brings a message. A line
	// about it is wanted after those with a "?", and after no other.
	for name, steps := range map[string]string{
		"answered":                            "prompt! stop prompt",
		"answered with a tool":                "prompt! tool prompt",
		"taken back":                          "prompt! prompt? tool prompt",
		"taken back, and no tool after that":  "prompt! prompt? stop prompt? stop prompt? stop prompt",
		"taken back twice":                    "prompt! prompt? prompt? tool prompt",
		"typed ahead":                         "prompt prompt! stop stop prompt",
		"typed ahead and taken back":          "prompt prompt! stop prompt? tool prompt",
		"typed ahead, and a tool takes it in": "prompt prompt! tool stop prompt",
		"typed ahead in a turn typed ahead, and taken back": "prompt prompt stop prompt! stop prompt? stop prompt",
		"typed ahead, and answered twice after that":        "prompt prompt stop prompt stop prompt! stop prompt",
		"typed ahead, and a tool takes in a third prompt":   "prompt prompt stop prompt! tool stop prompt",
		"another one typed ahead":                           "prompt! prompt? stop stop prompt",
		"taken back before a /clear":                        "prompt! clear prompt? tool prompt",
		"taken back before a compaction":                    "prompt! compact prompt? tool prompt",
		"answered after a /resume that no hook told of":     "clear prompt prompt stop back prompt! stop prompt",
		"nothing tells when a turn ends":                    "prompt! prompt? prompt? prompt? prompt",
		"it came with a tool":                               "tool! prompt",
		"it came with a tool, and Esc after that":           "prompt tool! prompt",
	} {
		t.Run(name, func(t *testing.T) {
			p := two(t)
			id, message := idB, ""
			for i, step := range strings.Fields(steps) {
				event := strings.TrimRight(step, "!?")
				r := claude(event, id)
				switch event {
				case "back":
					id = idB
					continue
				case "clear", "compact":
					if event == "clear" {
						id = idD
					}
					r = source(event, id)
				}
				if strings.HasSuffix(step, "!") {
					message = p.send(p.a, p.b, "x")
				}
				got := p.e.Hook(200, r)
				var want []localapi.Notice
				if strings.HasSuffix(step, "?") {
					want = []localapi.Notice{{ID: 0, Text: localapi.TextUnsure([]string{message})}}
				}
				if !slices.Equal(got.Notices, want) || (len(got.Messages) == 1) != strings.HasSuffix(step, "!") {
					t.Fatalf("step %d of %q: %+v, want the notices %+v", i+1, steps, got, want)
				}
				if got.Lease != "" {
					must(t, p.shown(got, slices.Repeat([]bool{true}, len(got.Messages))...))
				}
			}
			if s := p.statuses(p.a, message); s != "shown" {
				t.Errorf("the message is %s", s)
			}
		})
	}
	// agy keeps what came with a prompt after Esc, so it gets no notice.
	t.Run("agy", func(t *testing.T) {
		p := two(t)
		c := agySession(p.e, 300, idC)
		p.send(p.a, c, "x")
		r := p.e.Hook(300, agy("prompt", idC))
		if len(r.Messages) != 1 || len(r.Notices) != 0 {
			t.Fatalf("first prompt: %+v", r)
		}
		must(t, p.shown(r, true))
		if r := p.e.Hook(300, agy("prompt", idC)); len(r.Notices) != 0 {
			t.Fatalf("second prompt: %+v", r)
		}
	})
}

// Its waiter sends the end of a turn, and a prompt too, beside that of the hook.
func TestWaiterOfAPromptThatIsTakenBack(t *testing.T) {
	bubble(t, func(p *pair) {
		p.send(p.a, p.b, "x")
		must(t, p.shown(p.prompt(200), true))
		p.waitWith(ctx, 200, claude("prompt", idB))
		if r := p.tool(100); len(r.Notices) != 0 {
			t.Errorf("another session: %+v", r)
		}
		p.waitWith(ctx, 200, claude("stop", idB))
		if r := p.prompt(200); len(r.Notices) != 0 {
			t.Errorf("after the end of its turn: %+v", r)
		}
		p.send(p.a, p.b, "y")
		must(t, p.shown(p.tool(200), true))
		p.send(p.a, p.b, "z")
		must(t, p.shown(p.prompt(200), true))
		back := claude("stop", idB)
		back.Retry = true
		p.waitWith(ctx, 200, back)
		if r := p.prompt(200); len(r.Notices) != 1 {
			t.Errorf("after a waiter has only come back: %+v", r)
		}
	})
}

func TestUnsureNoticeWaitsForRoom(t *testing.T) {
	p := two(t)
	var ids []string
	for i := range 2 { // two prompts, both taken back
		ids = append(ids, p.send(p.a, p.b, fmt.Sprint(i)))
		r := p.prompt(200)
		must(t, p.shown(localapi.HookResponse{Peer: r.Peer, Lease: r.Lease, Messages: r.Messages}, true))
	}
	want := []string{localapi.TextUnsure(ids)}
	for range 5 {
		about := p.send(p.b, p.a, "w")
		p.notice(p.b, about)
		want = append(want, localapi.TextWakeFailed(about, "claude:"+idA))
	}
	check := func(when string, r localapi.HookResponse) {
		t.Helper()
		var got []string
		for _, n := range r.Notices {
			got = append(got, n.Text)
		}
		if !slices.Equal(got, want[:5]) {
			t.Errorf("%s: %q, want %q", when, got, want[:5])
		}
	}
	p.send(p.a, p.b, "long")
	r := p.prompt(200)
	check("beside a message", r)
	if texts(r.Messages) != "long" {
		t.Errorf("%+v", r.Messages)
	}
	r.Notices = nil // the hook had no room for them
	must(t, p.shown(r, true))
	r = p.tool(200)
	check("with the tool after that", r)
	must(t, p.shown(r))
	if r := p.tool(200); len(r.Notices) != 1 || r.Notices[0].Text != want[5] {
		t.Errorf("after that: %+v", r.Notices)
	}
}

// The hub does not know a teammate from before it was enabled, but the lead's stop names it.
func TestPromptThatIsTakenBackBesideAnUnknownTeammate(t *testing.T) {
	mate := background(idB)
	mate.Teammate = true
	for name, last := range map[string]localapi.HookRequest{
		"it goes on after its report": mate,
		"it has ended with it":        claude("stop", idB),
	} {
		t.Run(name, func(t *testing.T) {
			p := two(t)
			p.prompt(200)
			p.e.Hook(200, mate)
			id := p.send(p.a, p.b, "x")
			must(t, p.shown(p.prompt(200), true)) // taken back
			p.e.Hook(200, last)                   // the end of the turn that its report started
			r := p.prompt(200)
			if want := (localapi.Notice{ID: 0, Text: localapi.TextUnsure([]string{id})}); !slices.Equal(r.Notices, []localapi.Notice{want}) {
				t.Fatalf("after its report: %+v, want %+v", r.Notices, want)
			}
			must(t, p.shown(r))
			p.tool(200)
			p.e.Hook(200, claude("stop", idB))
			p.send(p.a, p.b, "y")
			must(t, p.shown(p.prompt(200), true))
			p.e.Hook(200, claude("stop", idB))
			if r := p.prompt(200); len(r.Notices) != 0 {
				t.Errorf("without a teammate any more: %+v", r.Notices)
			}
		})
	}
}

// The first stop that names a teammate can be that of the turn its report started.
func TestPromptThatIsTakenBackBesideAnAgentThatJustStarted(t *testing.T) {
	mate := background(idB)
	mate.Teammate = true
	for name, stops := range map[string][]localapi.HookRequest{
		"no stop named it before":              {mate},
		"the stop of the turn before names it": {mate, claude("stop", idB)},
	} {
		t.Run(name, func(t *testing.T) {
			p := two(t)
			if len(stops) == 2 {
				p.prompt(200) // its turn starts the teammate, and goes on
				p.tool(200)
			}
			id := p.send(p.a, p.b, "x")
			must(t, p.shown(p.prompt(200), true)) // taken back
			for _, stop := range stops {
				p.e.Hook(200, stop)
			}
			r := p.prompt(200)
			if want := (localapi.Notice{ID: 0, Text: localapi.TextUnsure([]string{id})}); !slices.Equal(r.Notices, []localapi.Notice{want}) {
				t.Errorf("after its report: %+v, want %+v", r.Notices, want)
			}
		})
	}
}

// A tool takes in every prompt typed so far, so the next stop is that of the last one.
func TestUnsureNoticeThatCameWithATool(t *testing.T) {
	p := two(t)
	p.prompt(200)
	p.prompt(200) // typed ahead
	p.e.Hook(200, claude("stop", idB))
	id := p.send(p.a, p.b, "x")
	must(t, p.shown(p.prompt(200), true))
	r := p.prompt(200)
	r.Notices = nil // the hook had no room for it
	must(t, p.shown(r))
	r = p.tool(200)
	if len(r.Notices) != 1 || r.Notices[0].Text != localapi.TextUnsure([]string{id}) {
		t.Fatalf("with the tool: %+v", r.Notices)
	}
	must(t, p.shown(r))
	p.e.Hook(200, claude("stop", idB))
	if r := p.prompt(200); len(r.Notices) != 0 {
		t.Errorf("after the end of that turn: %+v", r.Notices)
	}
}

// A hook that gives up reports nothing, so its message comes again.
func TestUnsureMessageThatComesAgain(t *testing.T) {
	p := two(t)
	p.send(p.a, p.b, "x")
	if r := p.prompt(200); len(r.Messages) != 1 {
		t.Fatalf("%+v", r)
	}
	if r := p.prompt(200); r.Lease != "" { // that of the first hook
		t.Fatalf("%+v", r)
	}
	p.e.Clock.Advance(2 * time.Second)
	r := p.tool(200)
	if len(r.Messages) != 1 || len(r.Notices) != 0 {
		t.Fatalf("%+v", r)
	}
	must(t, p.shown(r, true))
	if r := p.tool(200); len(r.Notices) != 0 {
		t.Errorf("after a tool has brought it: %+v", r)
	}
}

// The notice has to fit into one run of a hook, however many prompts are taken back.
func TestUnsureNoticeHasALimit(t *testing.T) {
	p := two(t)
	for range 10 {
		for range 8 {
			p.send(p.a, p.b, "x")
		}
		p.e.Clock.Advance(time.Minute) // for the next 8 of the sender
		r := p.prompt(200)
		r.Notices = nil
		must(t, p.shown(r, slices.Repeat([]bool{true}, 8)...))
	}
	if r := p.tool(200); len(r.Notices) != 1 || len(r.Notices[0].Text) > 2048 {
		t.Errorf("%+v", r.Notices)
	}
}

// After /branch the process runs a session that has no part in the message.
func TestUnsureMessageOfAnotherSession(t *testing.T) {
	p := two(t)
	id := p.send(p.a, p.b, "x")
	must(t, p.shown(p.prompt(200), true))
	branch := p.e.Hook(200, source("fork", idC))
	for _, event := range []string{"prompt", "tool"} {
		if r := p.e.Hook(200, claude(event, idC)); r.Peer != branch.Peer || len(r.Notices) != 0 {
			t.Errorf("%s of the branch: %+v", event, r)
		}
	}
	p.e.Hook(200, source("resume", idB))
	r := p.prompt(200)
	if len(r.Notices) != 1 || r.Notices[0].Text != localapi.TextUnsure([]string{id}) {
		t.Fatalf("back in the session: %+v", r)
	}
	must(t, p.shown(r))
	p.e.Clock.Advance(31 * 24 * time.Hour)
	must(t, p.e.Hub.PruneLocal(ctx))
	if r := p.prompt(200); len(r.Notices) != 0 || r.Lease != "" {
		t.Errorf("the message has been deleted: %+v", r)
	}
}

// While a lead has a teammate, a teammate's report can start a turn without a prompt hook,
// so a stop does not confirm what came with an earlier prompt; only a tool hook does.
func TestPromptThatIsTakenBackInALead(t *testing.T) {
	p := two(t)
	lead(t, p.e, 200)
	id := p.send(p.a, p.b, "x")
	must(t, p.shown(p.prompt(200), true))
	p.e.Hook(200, claude("stop", idB)) // e.g. the stop of a teammate's report turn
	r := p.prompt(200)
	want := []localapi.Notice{{ID: 0, Text: localapi.TextUnsure([]string{id})}}
	if !slices.Equal(r.Notices, want) {
		t.Fatalf("after a stop in a lead: %+v, want %+v", r.Notices, want)
	}
	must(t, p.shown(r))
	p.e.Hook(200, claude("stop", idB)) // another answer without a tool does not confirm either
	r = p.prompt(200)
	if !slices.Equal(r.Notices, want) {
		t.Fatalf("after a second stop in a lead: %+v, want %+v", r.Notices, want)
	}
	must(t, p.shown(r))
	p.tool(200) // a tool hook confirms
	p.e.Hook(200, claude("stop", idB))
	if r := p.prompt(200); len(r.Notices) != 0 {
		t.Fatalf("after a tool hook in a lead: %+v", r.Notices)
	}
	p.e.Hook(200, claude("stop", idB))

	// Once the teammate has ended and the row says idle again, a stop confirms as usual.
	p.e.Kill(210)
	p.e.ClaudeRow(200, idB, "idle")
	stateOf(t, p.e, 200)
	p.send(p.a, p.b, "y")
	must(t, p.shown(p.prompt(200), true))
	p.e.Hook(200, claude("stop", idB))
	if r := p.prompt(200); len(r.Notices) != 0 {
		t.Fatalf("after the teammate is gone and the row is idle: %+v", r.Notices)
	}
	p.e.Hook(200, claude("stop", idB)) // end that turn

	// A background agent's report runs a prompt hook, so a stop still confirms while p.behind is set.
	p.e.Hook(200, background(idB))
	p.send(p.a, p.b, "z")
	must(t, p.shown(p.prompt(200), true))
	p.e.Hook(200, background(idB))
	if r := p.prompt(200); len(r.Notices) != 0 {
		t.Fatalf("beside a background agent without a teammate: %+v", r.Notices)
	}
}
