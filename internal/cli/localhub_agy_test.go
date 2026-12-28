//go:build linux

package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/testhub"
)

// agyPayload is what agy 1.6.4 passes to the hooks of conversation idA, with rest.
func agyPayload(event, rest string) string {
	return `{"artifactDirectoryPath":"/h/brain","conversationId":"` + idA + `","cwd":"/work/app","hookEventName":"` + event +
		`","lastUserInput":"go","modelName":"m","rootConversationId":"` + idA + `","transcriptPath":"/h/t.jsonl","workspacePaths":["/work/app"]` + rest + `}`
}

const agyDone = `,"executionNum":0,"terminationReason":"NO_TOOL_CALL","continuationActive":false,"fullyIdle":true,"error":""`

// agyHooks has the payload of each hook that is installed for agy.
var agyHooks = map[string]string{
	"session-start":  agyPayload("SessionStart", ""),
	"pre-invocation": agyPayload("PreInvocation", `,"invocationNum":0,"initialNumSteps":1`),
	"stop":           agyPayload("Stop", agyDone),
}

func localAgyRun(t *testing.T, env map[string]string, event, payload string) string {
	t.Helper()
	return localHookRun(t, env, strings.NewReader(payload), "--client", "agy", "--event", event)
}

// agyReason returns why agy is to go on with its turn.
func agyReason(t *testing.T, out string) string {
	t.Helper()
	var body map[string]string
	if err := json.Unmarshal([]byte(out), &body); err != nil || len(body) != 2 || body["decision"] != "continue" ||
		!strings.HasPrefix(out, `{"decision":"continue","reason":"`) || strings.Count(out, "\n") != 1 || !strings.HasSuffix(out, "\n") {
		t.Fatalf("%v: %q", err, out)
	}
	return body["reason"]
}

func TestAgyEvents(t *testing.T) {
	localHookTime(t, 20*time.Second)
	hub := &localRequests{answers: map[string]any{"/v1/local/hook": localapi.HookResponse{API: 1, Registered: true}}}
	p := standIn(t, hub)
	env := localEnv(p.Home)
	env["TMUX_PANE"] = "%7"
	blank := strings.Replace(agyHooks["pre-invocation"], `"lastUserInput":"go"`, `"lastUserInput":" "`, 1)
	for _, c := range []struct {
		event, payload, want string
		continuation         bool
		termination          string
	}{
		{"session-start", agyHooks["session-start"], "session-start", false, ""},
		{"pre-invocation", agyHooks["pre-invocation"], "prompt", false, ""},
		{"pre-invocation", blank, "tool", false, ""},
		{"pre-invocation", agyPayload("PreInvocation", `,"invocationNum":2,"initialNumSteps":5`), "tool", false, ""},
		{"stop", agyHooks["stop"], "stop", false, "NO_TOOL_CALL"},
		{"stop", agyPayload("Stop", `,"executionNum":1,"terminationReason":"USER_CANCELED","continuationActive":true`), "stop", true, "USER_CANCELED"},
	} {
		out := localAgyRun(t, env, c.event, c.payload)
		paths, bodies := hub.take()
		want := localapi.HookRequest{Client: "agy", Event: c.want, SessionID: idA, Cwd: "/work/app", Model: "m", TmuxPane: "%7",
			Continuation: c.continuation, Termination: c.termination}
		var got localapi.HookRequest
		if out != "{}\n" || !slices.Equal(paths, []string{hookPath}) || json.Unmarshal([]byte(bodies[0]), &got) != nil || got != want {
			t.Errorf("%s %s: %q, %q %s\nwant %+v", c.event, c.payload, out, paths, bodies, want)
		}
	}
}

func TestAgySilence(t *testing.T) {
	ask := answer("text")
	ask.AskWait = true
	hub := &localRequests{answers: map[string]any{"/v1/local/hook": ask, "/v1/local/shown": 204, "/v1/local/exclude": 204}}
	p := standIn(t, hub)
	silent := standIn(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	down := localHome(t)
	for event, payload := range agyHooks {
		check := func(name string, budget time.Duration, env map[string]string, payload string, want ...string) {
			t.Helper()
			localHookTime(t, budget)
			if out := localAgyRun(t, env, event, payload); out != "{}\n" {
				t.Errorf("%s, %s: %q", event, name, out)
			}
			if paths, _ := hub.take(); !slices.Equal(paths, want) {
				t.Errorf("%s, %s: requests %q, want %q", event, name, paths, want)
			}
		}
		check("a subagent", 20*time.Second, localEnv(p.Home),
			strings.Replace(payload, `"rootConversationId":"`+idA, `"rootConversationId":"`+idB, 1))
		check("junk", 20*time.Second, localEnv(p.Home), "{junk")
		check("no hub", 20*time.Second, localEnv(down.Home), payload)
		check("a silent hub", localHookBudgetProduct, localEnv(silent.Home), payload)
		env := localEnv(p.Home)
		env["VECNET_LOCAL"] = "0"
		check("opted out", 20*time.Second, env, payload, excludePath)
	}
}

func TestAgyOutput(t *testing.T) {
	for name, r := range map[string]localapi.HookResponse{
		"short": answer("a question"), "long": answer(strings.Repeat("a", 4096)), "quotes": answer(strings.Repeat(`"`, 4096)),
	} {
		step, _ := localFrame("agy", "prompt", r)
		stop, shown := localFrame("agy", "stop", r)
		for event, text := range map[string]string{"prompt": agyContextOf(t, string(step)), "stop": agyReason(t, string(stop))} {
			if !strings.HasPrefix(text, localapi.TextHookHeader(1)+"\n"+localapi.TextFrameOpen+"\nmsg="+msg1+" ") ||
				!strings.Contains(text, "\n"+localapi.TextFrameClose) || strings.Contains(text, " is cut.") != (name != "short") {
				t.Errorf("%s, %s: %s", name, event, text)
			}
		}
		if len(step) > 4096 || len(stop) > 4096 || len(shown.Items) != 1 || shown.Items[0].Full != (name == "short") {
			t.Errorf("%s: %d and %d bytes, %+v", name, len(step), len(stop), shown)
		}
	}

	// The request for a wait comes last, and gives way to messages but not to notices.
	ask := answer("a question")
	ask.AskWait = true
	ask.Notices = []localapi.Notice{{ID: 7, Text: "vecnet local: a notice"}}
	out, shown := localFrame("agy", "stop", ask)
	if text := agyReason(t, string(out)); !strings.HasPrefix(text, "vecnet local: a notice\n") ||
		!strings.HasSuffix(text, localapi.TextFrameClose+"\n"+localapi.TextAskWait) || len(shown.Items) != 1 || len(shown.Notices) != 1 {
		t.Errorf("%+v\n%s", shown, text)
	}
	ask.Messages[0].Text, ask.Notices[0].Text = strings.Repeat("a", 3000), strings.Repeat("n", 500)
	out, shown = localFrame("agy", "stop", ask)
	if text := agyReason(t, string(out)); !strings.HasSuffix(text, "\n"+localapi.TextAskWait) || len(shown.Notices) != 0 || !shown.Items[0].Full {
		t.Errorf("%+v\n%s", shown, text)
	}
	ask.Messages[0].Text = strings.Repeat("a", 4096)
	if out, _ = localFrame("agy", "stop", ask); strings.Contains(string(out), localapi.TextAskWait) || len(out) > 4096 {
		t.Errorf("%d bytes: %s", len(out), out)
	}
	ask.Messages, ask.Notices = nil, nil
	if out, _ = localFrame("agy", "stop", ask); agyReason(t, string(out)) != localapi.TextAskWait {
		t.Errorf("%s", out)
	}
	for _, c := range [][2]string{{"agy", "prompt"}, {"agy", "tool"}, {"agy", "session-start"}, {"claude", "stop"}} {
		if out, _ := localFrame(c[0], c[1], ask); len(out) != 0 {
			t.Errorf("%s at %s: %s", c[0], c[1], out)
		}
	}
}

// Nothing was shown with a request for a wait alone, so there is nothing to report.
func TestAgyAskIsNotReported(t *testing.T) {
	localHookTime(t, 20*time.Second)
	hub := &localRequests{answers: map[string]any{"/v1/local/hook": localapi.HookResponse{API: 1, Registered: true, AskWait: true}, "/v1/local/shown": 204}}
	p := standIn(t, hub)
	if reason := agyReason(t, localAgyRun(t, localEnv(p.Home), "stop", agyHooks["stop"])); reason != localapi.TextAskWait {
		t.Error(reason)
	}
	if paths, _ := hub.take(); !slices.Equal(paths, []string{hookPath}) {
		t.Errorf("requests %q", paths)
	}
}

func TestAgyHooksWithTheHub(t *testing.T) {
	localHookTime(t, 20*time.Second)
	e := testhub.StartLocal(t)
	localSession(e, 100, idB)
	e.Proc(300, 1, "agy")
	e.Proc(301, 300, "vecnet", "/opt/vecnet", "local", "mcp", "--client", "agy")
	e.AgyLock(300, idA)
	e.AgySummary(idA, "a title", "CASCADE_RUN_STATUS_RUNNING")
	env := localEnv(e.Paths.Home)
	hook := func(event string) string { t.Helper(); e.Self(300); return localAgyRun(t, env, event, agyHooks[event]) }
	send := func(text string) string {
		t.Helper()
		e.Self(100)
		return localRun(t, e.Paths, "", 0, "send", "agy:"+idA, text)
	}

	for event := range agyHooks {
		if out := hook(event); out != "{}\n" {
			t.Errorf("%s with nothing to say: %q", event, out)
		}
	}
	if out := send("before a step"); !strings.Contains(out, ": arriving between steps") {
		t.Error(out)
	}
	if text := agyContextOf(t, hook("pre-invocation")); !strings.Contains(text, " from=claude:"+idB+" ") || !strings.Contains(text, `text="before a step"`) {
		t.Error(text)
	}
	send("during the last step")
	if text := agyReason(t, hook("stop")); !strings.Contains(text, `text="during the last step"`) || strings.Contains(text, "before a step") {
		t.Error(text)
	}
	if out := hook("stop"); out != "{}\n" {
		t.Errorf("the message came twice, or a wait was asked for in the hub's first minute: %q", out)
	}
	e.Clock.Advance(61 * time.Second)
	if text := agyReason(t, hook("stop")); text != localapi.TextAskWait {
		t.Error(text)
	}
	if out := localRun(t, e.Paths, "", 0, "log"); strings.Count(out, "status=shown") != 2 {
		t.Error(out)
	}
	if out := localRun(t, e.Paths, "", 0, "sessions"); !strings.Contains(out, "a title") {
		t.Error(out)
	}
}

// One run has room for one of the four messages that came during the last model
// call. The turn goes on until all of them were shown, and then ends.
func TestAgyStopShowsAll(t *testing.T) {
	localHookTime(t, 20*time.Second)
	e := testhub.StartLocal(t)
	localSession(e, 100, idB)
	e.Proc(300, 1, "agy")
	e.AgyLock(300, idA)
	hook := func(event, payload string) string {
		t.Helper()
		e.Self(300)
		return localAgyRun(t, localEnv(e.Paths.Home), event, payload)
	}
	hook("pre-invocation", agyHooks["pre-invocation"])
	e.Self(100)
	for _, letter := range []string{"a", "b", "c", "d"} {
		localRun(t, e.Paths, "", 0, "send", "agy:"+idA, strings.Repeat(letter, 3000))
	}
	var shown string
	text := agyReason(t, hook("stop", agyHooks["stop"]))
	for step := 1; text != "" && step < 9; step++ {
		_, message, _ := strings.Cut(text, ` text="`)
		shown += message[:1]
		if step%2 == 1 {
			text = agyContextOf(t, hook("pre-invocation", agyPayload("PreInvocation", `,"invocationNum":1,"initialNumSteps":5`)))
		} else if out := hook("stop", agyPayload("Stop", `,"executionNum":1,"terminationReason":"NO_TOOL_CALL","continuationActive":true`)); out == "{}\n" {
			text = ""
		} else {
			text = agyReason(t, out)
		}
	}
	if n := strings.Count(localRun(t, e.Paths, "", 0, "log"), "status=shown"); shown != "abcd" || n != 4 {
		t.Errorf("printed %q, and the log has %d as shown", shown, n)
	}
}
