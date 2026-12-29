package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/XertroV/vecnet/internal/localapi"
)

// localHookBudget is how long `vecnet local hook` may take to answer. When it has
// shown something, it has as long again to report that.
var localHookBudget = 300 * time.Millisecond

var localHookFrame = localFrame // a seam for tests

// localHook runs `vecnet local hook`. Its client waits for it at each step, so it
// ends in time whatever blocks, and says nothing about what goes wrong. For agy
// that is {}, because agy wants JSON.
func (a *app) localHook(args []string) {
	defer func() { _ = recover() }()
	hookCatchSIGPIPE()
	budget, frame := localHookBudget, localHookFrame
	ctx, cancel := context.WithTimeout(a.ctx, budget)
	defer cancel()
	o, err := parseFlags("local hook", args, map[string]flagKind{"client": strFlag, "event": strFlag})
	client := o.str("client")

	// Only one of the worker and the clock may answer. A worker that comes second
	// must not print, nor report messages that nobody saw.
	var answered atomic.Bool
	first := func() bool { return answered.CompareAndSwap(false, true) }
	done := make(chan struct{})
	end := hookWorker()
	go func() {
		defer end()
		defer close(done)
		defer func() { _ = recover() }()
		if err != nil || len(o.pos) != 0 {
			return
		}
		c, event, resp := a.localHookAsk(ctx, client, o.str("event"))
		if !resp.Registered {
			return
		}
		out, shown := frame(client, event, resp)
		if len(out) == 0 || !first() {
			return
		}
		if untouched, err := localWrite(ctx, a.stdout, out); err != nil {
			if untouched {
				answered.Store(false) // agy needs its {}
			}
			return
		}
		if len(shown.Items)+len(shown.Notices) == 0 { // it only asked for a wait
			return
		}
		// The messages are printed, so a signal that comes now must not stop this.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), budget)
		defer cancel()
		_ = c.Do(ctx, http.MethodPost, "/v1/local/shown", localapi.CallerNone, shown, nil)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
	if !first() {
		select {
		case <-done:
		case <-time.After(budget):
		}
		if !first() {
			return
		}
	}
	if client == localapi.ClientAgy {
		grace, cancel := context.WithTimeout(context.Background(), hookAnswerGrace)
		defer cancel()
		_, _ = localWrite(grace, a.stdout, agyHookOutput(""))
	}
}

// localPlainWrite writes data to what is neither a pipe nor a socket. When ctx
// ends during the write, the write may go on, so untouched, that no byte of data
// was or will be written, is true only if it never began.
func localPlainWrite(ctx context.Context, w io.Writer, data []byte) (untouched bool, err error) {
	if err := ctx.Err(); err != nil {
		return true, err
	}
	return false, hookWrite(ctx, w, data)
}

// localHookAsk tells the hub about this run and returns what it may show, with
// the event as the hub knows it. The answer is empty when there is no hub, for a
// run that the hub must not hear of, and for a session that opted out.
func (a *app) localHookAsk(ctx context.Context, client, event string) (c *localapi.Client, name string, resp localapi.HookResponse) {
	raw, ok := a.localHookStdin()
	if !ok {
		return nil, "", resp
	}
	req, ok := localHookRequest(client, event, raw, a.getenv)
	if !ok {
		return nil, "", resp
	}
	c, _, err := a.localClient()
	if err != nil {
		return nil, "", resp
	}
	if a.getenv(localapi.EnvOptOut) == "0" {
		_ = c.Do(ctx, http.MethodPost, "/v1/local/exclude", localapi.CallerNone, localapi.ExcludeRequest{Client: client, SessionID: req.SessionID}, nil)
		return nil, "", resp
	}
	if c.Do(ctx, http.MethodPost, "/v1/local/hook", localapi.CallerNone, req, &resp) != nil {
		return nil, "", localapi.HookResponse{}
	}
	return c, req.Event, resp
}

// localHookStdin reads a hook's payload. ok is false when it cannot be read or is
// too long to use.
func (a *app) localHookStdin() (raw []byte, ok bool) {
	raw, err := hookStdin(a.stdin)
	if err != nil {
		return nil, false
	}
	if len(raw) > 1<<20 {
		// A client that cannot write all of it can take that for an error of the hook.
		_, _ = io.Copy(io.Discard, a.stdin)
		return nil, false
	}
	return raw, true
}

// localHookEvents has for each client the events of `--event`, with the names
// that the client's payload gives them.
var localHookEvents = map[string]map[string]string{
	localapi.ClientClaude: {"session-start": "SessionStart", "prompt": "UserPromptSubmit", "tool": "PostToolUse", "stop": "Stop"},
	localapi.ClientAgy:    {"session-start": "SessionStart", "pre-invocation": "PreInvocation", "stop": "Stop"},
}

// localHookRequest reads a hook's payload. Without an event, as in the waiter's
// command, the payload names it. ok is false for a run that the hub must not hear
// of: that of a subagent, one without a valid session id, or one whose payload
// cannot be read or belongs to another event. A nested client inherits the
// variables of the one around it, so none of them says which session this is.
func localHookRequest(client, event string, raw []byte, getenv func(string) string) (req localapi.HookRequest, ok bool) {
	req.Client = client
	var name string
	switch client {
	case localapi.ClientClaude:
		var in struct {
			Event     string          `json:"hook_event_name"`
			SessionID string          `json:"session_id"`
			AgentID   string          `json:"agent_id"`
			Source    string          `json:"source"`
			Cwd       string          `json:"cwd"`
			Title     string          `json:"session_title"`
			Model     string          `json:"model"`
			Tasks     json.RawMessage `json:"background_tasks"`
		}
		if json.Unmarshal(raw, &in) != nil || in.AgentID != "" {
			return req, false
		}
		name = in.Event
		req.SessionID, req.Source, req.Cwd, req.Title, req.Model = in.SessionID, in.Source, in.Cwd, in.Title, in.Model
		req.ClientDir, _ = claudeConfigDir(getenv)
		req.Background, req.Teammate = claudeWorksOn(in.Tasks)
	case localapi.ClientAgy:
		var in struct {
			agyInput
			Root         string `json:"rootConversationId"`
			Model        string `json:"modelName"`
			Continuation bool   `json:"continuationActive"`
			Termination  string `json:"terminationReason"`
		}
		if json.Unmarshal(raw, &in) != nil || in.Root != "" && in.Root != in.ConversationID {
			return req, false
		}
		name = in.HookEventName
		req.SessionID, req.Cwd, req.Model = in.ConversationID, in.Cwd, in.Model
		req.Continuation, req.Termination = in.Continuation, in.Termination
		req.TmuxPane = getenv("TMUX_PANE")
		// As in agyEvent: only the first call of a turn has the user's input.
		req.Event = "tool"
		if in.InvocationNum == 0 && strings.TrimSpace(in.LastUserInput) != "" {
			req.Event = "prompt"
		}
	}
	events := localHookEvents[client]
	if event == "" {
		for e, n := range events {
			if n == name {
				event = e
			}
		}
	}
	if want, known := events[event]; !known || name != "" && name != want || !localapi.ValidSessionID(req.SessionID) {
		return req, false
	}
	if event != "pre-invocation" {
		req.Event = event
	}
	if event != "session-start" {
		req.Source = ""
	}
	if event != "stop" {
		req.Background, req.Teammate = false, false
	}
	req.LaunchToken = localLaunchToken(getenv)
	return req, true
}

// localLaunchToken returns VECNET_LAUNCH when it is a valid launch token, and
// "" otherwise.
func localLaunchToken(getenv func(string) string) string {
	if tok := getenv(localapi.EnvLaunch); localapi.ValidLaunchToken(tok) {
		return tok
	}
	return ""
}

// claudeWorksOn reports whether an agent or a teammate is among the background tasks of
// Claude's payload, and whether a teammate is. Tasks in another format count as none.
func claudeWorksOn(tasks json.RawMessage) (works, teammate bool) {
	var all []struct {
		Type   string `json:"type"`
		Status string `json:"status"`
	}
	_ = json.Unmarshal(tasks, &all)
	for _, t := range all {
		if t.Status == "running" && (t.Type == "subagent" || t.Type == "teammate") {
			works, teammate = true, teammate || t.Type == "teammate"
		}
	}
	return works, teammate
}
