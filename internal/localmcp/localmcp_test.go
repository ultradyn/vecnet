//go:build linux

package localmcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/testhub"
)

const (
	idA = "aaaaaaaa-0000-4000-8000-000000000001"
	idB = "bbbbbbbb-0000-4000-8000-000000000002"
	idC = "cccccccc-0000-4000-8000-000000000003"

	// What agy 1.6.1 to 1.6.3 put into the _meta of each call.
	agyConversation = "antigravity.google/conversation_id"
	agyRoot         = "antigravity.google/root_conversation_id"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func eventually(t *testing.T, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !is(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("never happened: " + what)
		}
	}
}

// client is the AI client's side of one server.
type client struct {
	t     *testing.T
	paths localapi.Paths
	in    *io.PipeWriter
	out   io.ReadCloser
	lines *json.Decoder
	calls int
	stop  context.CancelFunc
	ended chan error // what Serve returned
}

// start runs a server for one client and shakes hands with it.
func start(t *testing.T, name string, p localapi.Paths, change ...func(*Options)) *client {
	t.Helper()
	fromServer, out := io.Pipe()
	c := connect(t, name, p, fromServer, out, change...)
	c.hello()
	return c
}

// connect runs a server that writes to out, which the client reads from
// fromServer.
func connect(t *testing.T, name string, p localapi.Paths, fromServer io.ReadCloser, out io.WriteCloser, change ...func(*Options)) *client {
	t.Helper()
	in, toServer := io.Pipe()
	ctx, stop := context.WithCancel(context.Background())
	c := &client{t: t, paths: p, in: toServer, out: fromServer, lines: json.NewDecoder(fromServer), stop: stop, ended: make(chan error, 1)}
	o := Options{Client: name, Version: "1.2.3", Paths: p, In: in, Out: out}
	for _, f := range change {
		f(&o)
	}
	go func() {
		err := Serve(ctx, o)
		c.ended <- err
		close(c.ended)
	}()
	watchdog := time.AfterFunc(time.Minute, func() { _ = fromServer.Close() })
	t.Cleanup(func() {
		watchdog.Stop()
		stop()
		<-c.ended
		_ = fromServer.Close()
	})
	return c
}

func (c *client) hello() {
	c.t.Helper()
	var hello struct {
		ServerInfo struct{ Name, Version string }
	}
	must(c.t, json.Unmarshal(c.answer(c.send("initialize", map[string]any{
		"protocolVersion": "2025-11-25", "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "test", "version": "0"},
	})), &hello))
	if hello.ServerInfo.Name != "vecnet-local" || hello.ServerInfo.Version != "1.2.3" {
		c.t.Errorf("the server is %+v", hello.ServerInfo)
	}
	c.notify("notifications/initialized", map[string]any{})
}

func (c *client) write(message map[string]any) {
	c.t.Helper()
	message["jsonrpc"] = "2.0"
	must(c.t, json.NewEncoder(c.in).Encode(message))
}

func (c *client) notify(method string, params any) {
	c.t.Helper()
	c.write(map[string]any{"method": method, "params": params})
}

// send makes a request and returns its id.
func (c *client) send(method string, params any) int {
	c.t.Helper()
	c.calls++
	c.write(map[string]any{"id": c.calls, "method": method, "params": params})
	return c.calls
}

// read returns the next line of the server, which must be an answer.
func (c *client) read() (id int, result, failure json.RawMessage) {
	c.t.Helper()
	var line struct {
		JSONRPC       string
		ID            int
		Result, Error json.RawMessage
	}
	if err := c.lines.Decode(&line); err != nil {
		c.t.Fatalf("read an answer within a minute: %v", err)
	}
	if line.JSONRPC != "2.0" || line.ID == 0 {
		c.t.Fatalf("the server wrote %+v", line)
	}
	return line.ID, line.Result, line.Error
}

func (c *client) answer(id int) json.RawMessage {
	c.t.Helper()
	got, result, failure := c.read()
	if got != id || failure != nil {
		c.t.Fatalf("answer %d is %s, error %s; want one to %d", got, result, failure, id)
	}
	return result
}

// result is what a tool answered. Its content is one text.
type result struct {
	Text  string
	Error bool
	Meta  map[string]any
}

func (c *client) result(id int) result {
	c.t.Helper()
	raw := c.answer(id)
	var r struct {
		Content           []struct{ Type, Text string }
		StructuredContent json.RawMessage
		IsError           bool
		Meta              map[string]any `json:"_meta"`
	}
	must(c.t, json.Unmarshal(raw, &r))
	if len(r.Content) != 1 || r.Content[0].Type != "text" || r.StructuredContent != nil {
		c.t.Fatalf("want one text block: %s", raw)
	}
	return result{r.Content[0].Text, r.IsError, r.Meta}
}

type args = map[string]any

// begin calls a tool without waiting for its answer.
func (c *client) begin(tool string, in args, meta ...args) int {
	c.t.Helper()
	params := args{"name": tool, "arguments": in}
	if len(meta) > 0 {
		params["_meta"] = meta[0]
	}
	return c.send("tools/call", params)
}

func (c *client) try(tool string, in args, meta ...args) result {
	c.t.Helper()
	return c.result(c.begin(tool, in, meta...))
}

// call wants success and decodes the JSON after the lines before it into out.
func (c *client) call(tool string, in args, before string, out any, meta ...args) result {
	c.t.Helper()
	r := c.try(tool, in, meta...)
	text, ok := strings.CutPrefix(r.Text, before)
	if r.Error || !ok {
		c.t.Fatalf("%s: %+v", tool, r)
	}
	if err := json.Unmarshal([]byte(text), out); err != nil {
		c.t.Fatalf("%s answers %q: %v", tool, text, err)
	}
	return r
}

func (c *client) message(to, text string, meta ...args) (sent localapi.SendResponse) {
	c.t.Helper()
	c.call("vecnet_send", args{"to": to, "text": text}, "", &sent, meta...)
	return sent
}

func (c *client) inbox() (box localapi.Inbox) {
	c.t.Helper()
	c.call("vecnet_inbox", args{}, localapi.TextTrust+"\n", &box)
	return box
}

// refused wants a tool error with this text.
func (c *client) refused(want, tool string, in args, meta ...args) {
	c.t.Helper()
	if r := c.try(tool, in, meta...); !r.Error || r.Text != want {
		c.t.Errorf("%s %v %v: %+v; want the error %q", tool, in, meta, r, want)
	}
}

// close closes the server's input and waits for Serve to return.
func (c *client) close() error {
	c.t.Helper()
	must(c.t, c.in.Close())
	return c.end()
}

// end waits for Serve to return, which may take a second.
func (c *client) end() error {
	c.t.Helper()
	select {
	case err := <-c.ended:
		return err
	case <-time.After(time.Second):
		c.t.Error("the server still runs after a second")
		return nil
	}
}

func hook(client, event, source, id string) localapi.HookRequest {
	return localapi.HookRequest{Client: client, Event: event, Source: source, SessionID: id, Cwd: "/work/app"}
}

// session starts an idle Claude session in process pid.
func session(e *testhub.LocalEnv, pid int, id string) {
	e.Proc(pid, 1, "claude")
	e.ClaudeRow(pid, id, "idle")
	e.Hook(pid, hook("claude", "session-start", "startup", id))
}

// pair is a hub with the idle Claude sessions idA in process 100, which this
// test process belongs to, and idB in 200.
func pair(t *testing.T) *testhub.LocalEnv {
	t.Helper()
	e := testhub.StartLocal(t)
	session(e, 100, idA)
	session(e, 200, idB)
	e.Self(100)
	return e
}

// post sends a message from process pid without a server.
func post(t *testing.T, e *testhub.LocalEnv, pid int, to, text string) string {
	t.Helper()
	var sent localapi.SendResponse
	r := localapi.SendRequest{To: to, Text: text, Key: rand.Text()}
	if code := e.Post(pid, localapi.CallerShell, "/v1/local/send", r, &sent); code != 200 {
		t.Fatalf("send: %d", code)
	}
	return sent.MessageID
}

// stored returns a message as process pid sees it, without marking it as shown.
func stored(t *testing.T, e *testhub.LocalEnv, pid int, id string) localapi.Message {
	t.Helper()
	var thread localapi.Thread
	if code := e.Post(pid, localapi.CallerShell, "/v1/local/thread?id="+id, nil, &thread); code != 200 {
		t.Fatalf("thread: %d", code)
	}
	for _, m := range thread.Messages {
		if m.MessageID == id {
			return m
		}
	}
	t.Fatalf("%s is not in %+v", id, thread)
	return localapi.Message{}
}

// wantStatus waits for a report that may still be on its way.
func wantStatus(t *testing.T, e *testhub.LocalEnv, pid int, id, want string) {
	t.Helper()
	eventually(t, "the message is "+want, func() bool { return stored(t, e, pid, id).Status == want })
}

// home is an empty home directory for a hub that does not run.
func home(t *testing.T) localapi.Paths {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "vecnet-localmcp-") // t.TempDir is too long for a socket
	must(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	p, err := localapi.PathsFor(dir)
	must(t, err)
	must(t, os.MkdirAll(p.Dir, 0o700))
	return p
}

type request struct {
	path, caller string
	body         []byte
}

// front is a hub that passes everything on to another one, which a test can
// watch and disturb.
type front struct {
	paths localapi.Paths
	hooks
	mu  sync.Mutex
	got []request
}

type hooks struct {
	before func(path string)      // runs before the hub gets a request
	after  func(path string) bool // runs before its answer goes back; false breaks the connection instead
}

// inFrontOf listens in p. The hub behind it finds the same caller, because both
// connections come from this process.
func inFrontOf(t *testing.T, e *testhub.LocalEnv, p localapi.Paths, h hooks) *front {
	t.Helper()
	f := &front{paths: p, hooks: h}
	credential, err := os.ReadFile(e.Paths.Credential)
	must(t, err)
	must(t, os.WriteFile(p.Credential, credential, 0o600))
	hub := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "unix", e.Paths.Socket)
	}}
	ln, err := net.Listen("unix", p.Socket)
	must(t, err)
	srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.got = append(f.got, request{r.URL.Path, r.Header.Get(localapi.HeaderCaller), body})
		f.mu.Unlock()
		if f.before != nil {
			f.before(r.URL.Path)
		}
		// The hub finishes even when the server has given up, except for a wait.
		ctx := context.Background()
		if r.URL.Path == "/v1/local/wait" {
			ctx = r.Context()
		}
		out, _ := http.NewRequestWithContext(ctx, r.Method, "http://hub"+r.URL.String(), bytes.NewReader(body))
		out.Header = r.Header
		resp, err := hub.RoundTrip(out)
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		defer resp.Body.Close()
		answer, _ := io.ReadAll(resp.Body)
		if f.after != nil && !f.after(r.URL.Path) {
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(answer)
	})}}
	srv.Start()
	t.Cleanup(srv.Close)
	return f
}

// requests returns those for path, or all.
func (f *front) requests(path string) (found []request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.got {
		if path == "" || r.path == path {
			found = append(found, r)
		}
	}
	return found
}

func TestTools(t *testing.T) {
	readOnly := map[string]bool{"vecnet_sessions": true, "vecnet_thread": true}
	for _, name := range []string{localapi.ClientClaude, localapi.ClientAgy} {
		c := start(t, name, home(t))
		var list struct {
			Tools []struct {
				Name, Description string
				Annotations       *struct{ ReadOnlyHint bool }
			}
		}
		must(t, json.Unmarshal(c.answer(c.send("tools/list", args{})), &list))
		var names []string
		about := map[string]string{}
		for _, tool := range list.Tools {
			names = append(names, tool.Name)
			about[tool.Name] = tool.Description
			if hint := tool.Annotations != nil && tool.Annotations.ReadOnlyHint; hint != readOnly[tool.Name] {
				t.Errorf("%s: read-only hint %v", tool.Name, hint)
			}
		}
		if want := []string{"vecnet_inbox", "vecnet_reply", "vecnet_send", "vecnet_sessions", "vecnet_thread"}; !reflect.DeepEqual(names, want) {
			t.Errorf("%s gets %q, want %q", name, names, want)
		}
		for tool, words := range map[string][]string{
			"vecnet_send": {"untrusted"}, "vecnet_inbox": {"untrusted", "Only the main agent"},
			"vecnet_thread":   {"next_after", "untrusted"},
			"vecnet_sessions": {"Names and directories", "other sessions", "untrusted", `"addressable": false`, `"ambiguous": true`},
		} {
			for _, w := range words {
				if !strings.Contains(about[tool], w) {
					t.Errorf("%s does not say %q: %s", tool, w, about[tool])
				}
			}
		}
	}
}

func TestToolCalls(t *testing.T) {
	e := pair(t)
	c := start(t, localapi.ClientClaude, e.Paths)
	line := "if a < b && c > d {\n\treturn \"x\"\n}\n"
	long := strings.Repeat(line, 6000/len(line)+1)[:6000]

	var sent localapi.SendResponse
	r := c.call("vecnet_send", args{"to": idB, "text": long, "hold": true}, "", &sent)
	if !strings.Contains(r.Text, `"stored":true`) || sent.Next != "waiting for its next prompt" || sent.To != "claude:"+idB {
		t.Errorf("send: %s", r.Text)
	}
	if m := stored(t, e, 200, sent.MessageID); m.From != "claude:"+idA || !m.Hold {
		t.Errorf("stored: %+v", m)
	}
	var list localapi.SessionList
	if c.call("vecnet_sessions", args{}, "", &list); list.You == nil || *list.You != "claude:"+idA || len(list.Sessions) != 2 {
		t.Errorf("sessions: %+v", list)
	}

	e.Self(200)
	b := start(t, localapi.ClientClaude, e.Paths)
	var box localapi.Inbox
	r = b.call("vecnet_inbox", args{}, localapi.TextTrust+"\n", &box)
	if len(box.Messages) != 1 || box.Messages[0].Text != long || r.Meta["vecnet.local/lease"] != box.Lease {
		t.Errorf("inbox: %+v", r)
	}
	if !strings.Contains(r.Text, `if a < b && c > d {\n`) {
		t.Errorf("the text is escaped: %.300s", r.Text)
	}
	var reply localapi.SendResponse
	b.call("vecnet_reply", args{"message_id": sent.MessageID, "text": "fine"}, "", &reply)
	if m := stored(t, e, 100, reply.MessageID); reply.ThreadID != sent.ThreadID || m.InReplyTo == nil || *m.InReplyTo != sent.MessageID || m.Hold {
		t.Errorf("reply: %+v", m)
	}
	var held localapi.SendResponse
	b.call("vecnet_reply", args{"message_id": sent.MessageID, "text": "later", "hold": true}, "", &held)
	if m := stored(t, e, 100, held.MessageID); !m.Hold {
		t.Errorf("reply with hold: %+v", m)
	}
	var thread localapi.Thread
	b.call("vecnet_thread", args{"id": sent.MessageID}, localapi.TextTrust+"\n", &thread)
	if len(thread.Messages) != 3 || thread.Messages[0].Text != long || thread.Messages[1].Status != "waiting" {
		t.Errorf("thread: %+v", thread)
	}
	b.call("vecnet_thread", args{"id": sent.ThreadID, "after": sent.MessageID}, localapi.TextTrust+"\n", &thread)
	if len(thread.Messages) != 2 || thread.Messages[0].MessageID != reply.MessageID {
		t.Errorf("thread after the first message: %+v", thread)
	}
	if box := b.inbox(); len(box.Messages) != 0 {
		t.Errorf("a second inbox: %+v", box)
	}
	wantStatus(t, e, 200, sent.MessageID, "shown")
}

func TestAllSessions(t *testing.T) {
	e := pair(t)
	e.Hook(200, hook("claude", "session-start", "fork", idC)) // which ends idB
	e.Clock.Advance(8 * 24 * time.Hour)
	c := start(t, localapi.ClientClaude, e.Paths)
	for all, want := range map[bool]int{false: 2, true: 3} {
		var list localapi.SessionList
		if c.call("vecnet_sessions", args{"all": all}, "", &list); len(list.Sessions) != want {
			t.Errorf("all %v: %+v, want %d", all, list.Sessions, want)
		}
	}
}

// The list marks the sessions that a send would refuse, and only those.
func TestSessionsThatCannotBeMessaged(t *testing.T) {
	const twice = "dddddddd-0000-4000-8000-000000000004"
	e := pair(t)
	e.Proc(300, 1, "claude", "claude", "--agent-id", "t", "--parent-session-id", idA)
	e.Hook(300, hook("claude", "session-start", "startup", idC))
	session(e, 400, twice)
	e.Proc(500, 1, "claude")
	e.Hook(500, hook("claude", "session-start", "resume", twice))

	c := start(t, localapi.ClientClaude, e.Paths)
	var list struct{ Sessions []map[string]any }
	c.call("vecnet_sessions", args{}, "", &list)
	got := map[string][]args{}
	for _, s := range list.Sessions {
		marks := args{}
		for _, name := range []string{"addressable", "ambiguous"} {
			if v, ok := s[name]; ok {
				marks[name] = v
			}
		}
		address := s["address"].(string)
		got[address] = append(got[address], marks)
	}
	want := map[string][]args{
		"claude:" + idA:   {{}},
		"claude:" + idB:   {{}},
		"claude:" + idC:   {{"addressable": false}},
		"claude:" + twice: {{"ambiguous": true}, {"ambiguous": true}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}

	c.message("claude:"+idB, "x")
	c.refused(localapi.TextNotAddressable, "vecnet_send", args{"to": "claude:" + idC, "text": "x"})
	if r := c.try("vecnet_send", args{"to": "claude:" + twice, "text": "x"}); !r.Error || !strings.HasPrefix(r.Text, localapi.TextAmbiguousAddress) {
		t.Errorf("a send to an id of two sessions: %+v", r)
	}
}

// Claude Code replaces an answer that is too long by an error, and agy cuts out its middle.
func TestSessionsFitTheClient(t *testing.T) {
	listed := func(n int, change func(i int, s *localapi.Session)) localapi.SessionList {
		you := "claude:" + idA
		list := localapi.SessionList{API: 1, You: &you, Sessions: []localapi.Session{}}
		for i := range n {
			s := localapi.Session{
				Address: "claude:" + conversation(i), Client: "claude", ID: conversation(i), Name: "astral-golem-k3x9", Unnamed: true,
				Title: "Fix the importer", State: localapi.StateNotRunning, Headless: true, Addressable: true, Cwd: "/home/user/src/project",
				Model: "a-model", Version: "2.1.357", PID: 4242, LastActiveAt: "2026-12-24T10:00:00.000Z", EndedAt: new("2026-12-24T10:00:00.000Z"),
			}
			if i < 3 {
				s.State, s.EndedAt = localapi.StateIdle, nil
			}
			if change != nil {
				change(i, &s)
			}
			list.Sessions = append(list.Sessions, s)
		}
		return list
	}
	var list localapi.SessionList
	p := standIn(t, func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(list) })
	c := start(t, localapi.ClientClaude, p)
	type page struct {
		You      *string
		More     int
		Note     string
		Sessions []map[string]string
	}
	// ask wants the first sessions of list, and the number of the others.
	ask := func(what string, all bool) (page, string) {
		t.Helper()
		var got page
		text := c.call("vecnet_sessions", args{"all": all}, "", &got).Text
		if len(text) > 9000 {
			t.Errorf("%s: %d bytes", what, len(text))
		}
		if got.You == nil || *got.You != *list.You || len(got.Sessions)+got.More != len(list.Sessions) {
			t.Errorf("%s: %d sessions and %d left out of %d", what, len(got.Sessions), got.More, len(list.Sessions))
		}
		for i, s := range got.Sessions {
			if s["address"] != list.Sessions[i].Address {
				t.Fatalf("%s: %q at place %d", what, s["address"], i)
			}
		}
		command := "vecnet local sessions"
		if all {
			command += " --all"
		}
		if left := got.More > 0; left != strings.HasSuffix(got.Note, " "+command) || !left && strings.Contains(text, "note") {
			t.Errorf("%s: %d more, and the note is %q", what, got.More, got.Note)
		}
		return got, text
	}

	list = listed(301, nil)
	for _, all := range []bool{false, true} {
		got, text := ask("301 sessions", all)
		if len(got.Sessions) < 40 {
			t.Fatalf("only %d of 301 sessions", len(got.Sessions))
		}
		if next, _ := json.Marshal(got.Sessions[len(got.Sessions)-1]); len(text)+len(",")+len(next) <= 9000 {
			t.Errorf("%d bytes with %d sessions: one more of %d bytes fits", len(text), len(got.Sessions), len(next))
		}
	}
	list = listed(301, func(_ int, s *localapi.Session) {
		s.Name, s.Cwd = strings.Repeat("<", 3000)+"name", "/"+strings.Repeat("\x01ü/", 3000)+"project"
	})
	if got, _ := ask("long names and directories", false); len(got.Sessions) < 3 ||
		!strings.HasPrefix(got.Sessions[0]["name"], "<<") || !strings.HasSuffix(got.Sessions[0]["name"], "<…") || !strings.HasSuffix(got.Sessions[0]["cwd"], "/project") || !strings.HasPrefix(got.Sessions[0]["cwd"], "…") {
		t.Errorf("%d sessions, the first is %q", len(got.Sessions), got.Sessions[:min(1, len(got.Sessions))])
	}
	for n := range 70 {
		list = listed(n, nil)
		got, text := ask(fmt.Sprint(n, " sessions"), false)
		if n < 40 && got.More != 0 {
			t.Errorf("%d of %d sessions are left out", got.More, n)
		}
		if n == 0 && !strings.Contains(text, `"sessions":[]`) {
			t.Error(text)
		}
	}

	parent := "claude:" + idB
	list = listed(2, func(i int, s *localapi.Session) {
		if i == 1 {
			s.Parent = &parent
		}
	})
	want := []map[string]string{
		{"address": list.Sessions[0].Address, "name": "astral-golem-k3x9", "state": "idle", "cwd": "/home/user/src/project", "last_active_at": "2026-12-24T10:00:00.000Z"},
		{"address": list.Sessions[1].Address, "name": "astral-golem-k3x9", "state": "idle", "cwd": "/home/user/src/project", "last_active_at": "2026-12-24T10:00:00.000Z", "parent": parent},
	}
	if got, _ := ask("two sessions", false); !reflect.DeepEqual(got.Sessions, want) {
		t.Errorf("got  %q\nwant %q", got.Sessions, want)
	}
}

func TestRefusals(t *testing.T) {
	e := pair(t)
	c := start(t, localapi.ClientClaude, e.Paths)
	c.refused(localapi.TextUnknownAddress, "vecnet_send", args{"to": "claude:none", "text": "x"})
	c.refused(localapi.TextSelfAddress, "vecnet_send", args{"to": idA, "text": "x"})

	session(e, 300, "bbbbbbbb-0000-4000-8000-000000000009")
	r := c.try("vecnet_send", args{"to": "bbbbbbbb", "text": "x"})
	lines := strings.Split(r.Text, "\n")
	if !r.Error || len(lines) != 3 || lines[0] != localapi.TextAmbiguousAddress {
		t.Fatalf("ambiguous: %+v", r)
	}
	for _, line := range lines[1:] {
		var one localapi.Candidate
		if err := json.Unmarshal([]byte(line), &one); err != nil || !strings.HasPrefix(one.Address, "claude:bbbbbbbb-") || one.PID == 0 {
			t.Errorf("candidate %s: %v", line, err)
		}
	}

	e.Self(1)
	c.refused(localapi.TextCallerUnknown, "vecnet_inbox", args{})

	// The hub's own texts for these name no next step.
	for _, e := range []localapi.Error{
		{Status: 500, Code: localapi.CodeInternal, Message: "internal"},
		{Status: 401, Code: localapi.CodeUnauthenticated, Message: "missing, unknown or revoked credential"},
		{Status: 503, Message: "Service Unavailable"},
		{Status: 200, Message: "cannot read the answer"},
	} {
		if err := failure(&e); err.Error() != localapi.TextHubFailed {
			t.Errorf("%d %s: %v", e.Status, e.Code, err)
		}
	}

	err := failure(&localapi.Error{Status: 409, Code: localapi.CodeAmbiguousAddress, Message: "two", Details: map[string]any{
		"candidates": []any{map[string]any{"cwd": "/work/R&D"}, map[string]any{"cwd": "/a\nb"}}}})
	if want := "two\n{\"cwd\":\"/work/R&D\"}\n{\"cwd\":\"/a\\nb\"}"; err.Error() != want {
		t.Errorf("candidates: %q, want %q", err, want)
	}
}

func TestCallerIsLookedUpEachTime(t *testing.T) {
	e := pair(t)
	c := start(t, localapi.ClientClaude, e.Paths)
	from := func() string {
		t.Helper()
		var thread localapi.Thread
		c.call("vecnet_thread", args{"id": c.message(idB, "x").MessageID}, localapi.TextTrust+"\n", &thread)
		return thread.Messages[0].From
	}
	if got := from(); got != "claude:"+idA {
		t.Errorf("first from %s", got)
	}
	e.ClaudeRow(100, idC, "idle")
	e.Hook(100, hook("claude", "session-start", "clear", idC))
	if got := from(); got != "claude:"+idC {
		t.Errorf("after /clear from %s", got)
	}

	ctx := context.Background()
	machine, err := e.Hub.EnsureMachine(ctx)
	must(t, err)
	secret, err := e.Hub.ReissueMachine(ctx, machine)
	must(t, err)
	old, err := localapi.Dial(e.Paths)
	must(t, err)
	must(t, os.WriteFile(e.Paths.Credential, []byte(secret+"\n"), 0o600))
	renewed, err := localapi.Dial(e.Paths)
	must(t, err)
	// The hub forgets the old credential when it sees the new one.
	must(t, renewed.Do(ctx, http.MethodGet, "/v1/local/status", localapi.CallerNone, nil, nil))
	if err := old.Do(ctx, http.MethodGet, "/v1/local/status", localapi.CallerNone, nil, nil); err == nil {
		t.Fatal("the old credential still works, so this test shows nothing")
	}
	if got := from(); got != "claude:"+idC {
		t.Errorf("with a new credential from %s", got)
	}
}

func TestAgyCallerFromMeta(t *testing.T) {
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", idB)
	e := pair(t)
	e.Proc(300, 1, "agy")
	e.AgyLock(300, idB)
	e.Hook(300, hook("agy", "prompt", "", idB))
	e.Self(300)
	f := inFrontOf(t, e, home(t), hooks{})
	c := start(t, localapi.ClientAgy, f.paths)

	for _, meta := range []args{
		nil, {}, {agyConversation: ""}, {agyRoot: idB}, {agyConversation: 7},
		{agyConversation: idB, agyRoot: 7}, {agyConversation: idB + " " + idB},
		{agyConversation: idB, agyRoot: idB + "\n"},
	} {
		for _, tool := range []string{"vecnet_inbox", "vecnet_sessions"} {
			c.refused(localapi.TextCallerUnknown, tool, args{}, meta)
		}
	}
	if got := f.requests(""); len(got) != 0 {
		t.Errorf("a call without a conversation reached the hub: %+v", got)
	}

	main, sub := args{agyConversation: idB}, args{agyConversation: idC, agyRoot: idB}
	for _, step := range []struct {
		meta args
		want string
	}{
		{main, "mcp agy " + idB + " " + idB},
		{args{agyConversation: idB, agyRoot: ""}, "mcp agy " + idB + " " + idB},
		{args{agyConversation: idB, agyRoot: idB}, "mcp agy " + idB + " " + idB},
		{sub, "mcp agy " + idB + " " + idC},
	} {
		sent := c.message("claude:"+idA, "x", step.meta)
		if got := stored(t, e, 100, sent.MessageID).From; got != "agy:"+idB {
			t.Errorf("%v sends as %s", step.meta, got)
		}
		all := f.requests("/v1/local/send")
		if got := all[len(all)-1].caller; got != step.want {
			t.Errorf("%v calls as %q, want %q", step.meta, got, step.want)
		}
	}
	c.refused(localapi.TextNotMainSession, "vecnet_inbox", args{}, sub)
}

// agy 1.6.1 to 1.6.3 were seen to send these requests with these keys in _meta,
// and no initialize.
func TestAgyRequestsAsCaptured(t *testing.T) {
	e := pair(t)
	e.Proc(300, 1, "agy")
	e.AgyLock(300, idC)
	e.Hook(300, hook("agy", "prompt", "", idC))
	id := post(t, e, 200, idC, "hello")
	e.Self(300)
	fromServer, out := io.Pipe()
	c := connect(t, localapi.ClientAgy, e.Paths, fromServer, out)
	meta := func(more args) args {
		m := args{
			"io.modelcontextprotocol/clientCapabilities": args{"elicitation": args{"form": args{}, "url": args{}}, "roots": args{"listChanged": true}},
			"io.modelcontextprotocol/clientInfo":         args{"name": "antigravity-client", "version": "v1.0.0"},
			"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
		}
		for k, v := range more {
			m[k] = v
		}
		return m
	}
	c.answer(c.send("server/discover", args{"_meta": meta(nil)}))
	c.answer(c.send("tools/list", args{"_meta": meta(nil)}))
	c.notify("notifications/roots/list_changed", args{})
	var box localapi.Inbox
	c.call("vecnet_inbox", args{"toolSummary": "Looking"}, localapi.TextTrust+"\n", &box, meta(args{
		agyConversation: idC, agyRoot: idC, "antigravity.google/artifacts_dir": "/work/artifacts", "progressToken": "1",
	}))
	if len(box.Messages) != 1 || box.Messages[0].MessageID != id {
		t.Errorf("inbox: %+v", box)
	}
	wantStatus(t, e, 200, id, "shown")
}

func TestCancelledInboxKeepsTheMessage(t *testing.T) {
	// begun starts an inbox call of idA, which has one message, and returns when
	// the hub has answered it. The server gets that answer after release.
	begun := func(t *testing.T, before func(path string)) (e *testhub.LocalEnv, f *front, c *client, id string, call int, release func()) {
		t.Helper()
		e = pair(t)
		id = post(t, e, 200, idA, "hello")
		answered, held := make(chan struct{}), make(chan struct{})
		var first, once sync.Once
		f = inFrontOf(t, e, home(t), hooks{before, func(path string) bool {
			if path == "/v1/local/inbox" {
				first.Do(func() { close(answered) })
				<-held
			}
			return true
		}})
		release = func() { once.Do(func() { close(held) }) }
		t.Cleanup(release)
		c = start(t, localapi.ClientClaude, f.paths)
		call = c.begin("vecnet_inbox", args{})
		<-answered
		return e, f, c, id, call, release
	}
	// kept checks that nothing was reported and that the message comes again.
	kept := func(t *testing.T, e *testhub.LocalEnv, f *front, id string) {
		t.Helper()
		if n := len(f.requests("/v1/local/shown")); n != 0 {
			t.Errorf("%d reports of a message that nobody saw", n)
		}
		wantStatus(t, e, 100, id, "waiting")
		e.Clock.Advance(3 * time.Second) // the lease ends
		if box := start(t, localapi.ClientClaude, e.Paths).inbox(); len(box.Messages) != 1 || box.Messages[0].MessageID != id {
			t.Errorf("the next inbox: %+v", box)
		}
	}

	t.Run("cancelled", func(t *testing.T) {
		e, f, c, id, call, release := begun(t, nil)
		c.notify("notifications/cancelled", args{"requestId": call})
		if got, result, _ := c.read(); got != call || strings.Contains(string(result), "hello") {
			t.Errorf("answer %d to the cancelled call %d: %s", got, call, result)
		}
		release()
		must(t, c.close())
		kept(t, e, f, id)
	})
	// The SDK has forgotten the call by then, so its context does not end.
	for name, pipe := range map[string]func() (io.ReadCloser, io.WriteCloser, error){
		"in memory": func() (io.ReadCloser, io.WriteCloser, error) { r, w := io.Pipe(); return r, w, nil },
		"of the OS": func() (io.ReadCloser, io.WriteCloser, error) { return os.Pipe() },
	} {
		t.Run("cancelled during the write to a pipe "+name, func(t *testing.T) {
			e := pair(t)
			id := post(t, e, 200, idA, strings.Repeat("\"\n", 16<<10)) // more than a pipe holds, once it is escaped
			f := inFrontOf(t, e, home(t), hooks{})
			fromServer, out, err := pipe()
			must(t, err)
			c := connect(t, localapi.ClientClaude, f.paths, fromServer, out)
			c.hello()
			call := c.begin("vecnet_inbox", args{})
			first := make([]byte, 1)
			for first[0] != '{' { // a line break of the answer before can come first
				_, err := io.ReadFull(c.out, first)
				must(t, err)
			}
			c.notify("notifications/cancelled", args{"requestId": call})
			// The server takes the second of these only after it has dealt with the cancel.
			c.notify("notifications/roots/list_changed", args{})
			c.notify("notifications/roots/list_changed", args{})
			c.lines = json.NewDecoder(io.MultiReader(bytes.NewReader(first), c.out))
			if r := c.result(call); r.Error {
				t.Errorf("the answer was not on its way: %+v", r)
			}
			must(t, c.close())
			kept(t, e, f, id)
		})
	}
	t.Run("output closed", func(t *testing.T) {
		e, f, c, id, _, release := begun(t, nil)
		must(t, c.out.Close())
		release()
		if err := c.end(); !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("Serve returns %v, want the failed write", err)
		}
		kept(t, e, f, id)
	})
	t.Run("answered", func(t *testing.T) {
		held := make(chan struct{})
		e, f, c, id, call, release := begun(t, func(path string) {
			if path == "/v1/local/shown" {
				<-held
			}
		})
		var once sync.Once
		report := func() { once.Do(func() { close(held) }) }
		t.Cleanup(report)
		c.notify("notifications/cancelled", args{"requestId": call + 1}) // not this call
		release()
		time.Sleep(50 * time.Millisecond) // the pipe has no buffer, so the server cannot finish writing
		if n := len(f.requests("/v1/local/shown")); n != 0 {
			t.Errorf("%d reports before the answer was written", n)
		}
		if r := c.result(call); !strings.Contains(r.Text, "hello") {
			t.Errorf("inbox: %+v", r)
		}
		eventually(t, "a report", func() bool { return len(f.requests("/v1/local/shown")) == 1 })
		wantStatus(t, e, 100, id, "waiting")
		if got := e.Hook(100, hook("claude", "tool", "", idA)); len(got.Messages) != 0 {
			t.Errorf("the tool hook shows the message again: %+v", got)
		}
		report()
		wantStatus(t, e, 100, id, "shown")
	})
	// The SDK takes the answers to a batch one by one and writes them together.
	// conn hides the protocol version from it, so it takes a batch in every one.
	t.Run("in a batch", func(t *testing.T) {
		e := pair(t)
		id := post(t, e, 200, idA, "hello")
		held := make(chan struct{})
		var once sync.Once
		release := func() { once.Do(func() { close(held) }) }
		f := inFrontOf(t, e, home(t), hooks{before: func(path string) {
			if path == "/v1/local/sessions" {
				<-held
			}
		}})
		t.Cleanup(release)
		c := start(t, localapi.ClientClaude, f.paths)
		must(t, json.NewEncoder(c.in).Encode([]args{
			{"jsonrpc": "2.0", "id": 7, "method": "tools/call", "params": args{"name": "vecnet_inbox"}},
			{"jsonrpc": "2.0", "id": 8, "method": "tools/call", "params": args{"name": "vecnet_sessions"}},
		}))
		eventually(t, "an inbox", func() bool { return len(f.requests("/v1/local/inbox")) == 1 })
		time.Sleep(100 * time.Millisecond)
		if n := len(f.requests("/v1/local/shown")); n != 0 {
			t.Errorf("%d reports before the batch was written", n)
		}
		release()
		var batch []json.RawMessage
		if err := c.lines.Decode(&batch); err != nil || len(batch) != 2 || !strings.Contains(string(batch[0]), "hello") {
			t.Fatalf("batch: %s, %v", batch, err)
		}
		must(t, c.close())
		kept(t, e, f, id)
	})
}

// A call can also be cancelled between the hub's answer and the write.
func TestShownOnlyForALiveCall(t *testing.T) {
	e := pair(t)
	f := inFrontOf(t, e, home(t), hooks{})
	live, ended := context.Background(), canceled()
	for _, step := range []struct {
		call    context.Context
		failure error
		reports int
	}{{ended, nil, 0}, {live, io.ErrClosedPipe, 0}, {live, nil, 1}} {
		s := newServer(live, Options{Paths: f.paths, In: io.NopCloser(strings.NewReader("")), Out: writes{step.failure}})
		s.handed.Store("lease-1", handed{step.call, localapi.ShownRequest{Peer: "peer_x", Lease: "lease-1"}})
		c, err := s.Connect(live)
		must(t, err)
		id, err := jsonrpc.MakeID("call-1")
		must(t, err)
		answer := &jsonrpc.Response{ID: id, Result: json.RawMessage(`{"_meta":{"vecnet.local/lease":"lease-1"}}`)}
		for range 2 { // the second one finds nothing left
			if err := c.Write(live, answer); err != step.failure {
				t.Errorf("Write returns %v, want %v", err, step.failure)
			}
		}
		if n := len(f.requests("/v1/local/shown")); n != step.reports {
			t.Errorf("call %v, write %v: %d reports, want %d", step.call.Err(), step.failure, n, step.reports)
		}
	}
}

// Calls that have their answer, and cancels for no call, leave nothing behind.
func TestCallsAreForgotten(t *testing.T) {
	c := &conn{Connection: silent{}, s: newServer(context.Background(), Options{}), out: &output{}}
	for i := range 3 {
		id, err := jsonrpc.MakeID(float64(i))
		must(t, err)
		c.follow(&jsonrpc.Request{ID: id, Method: "tools/call"})
		if i > 0 {
			c.follow(&jsonrpc.Request{Method: "notifications/cancelled", Params: json.RawMessage(`{"requestId":1}`)})
		}
		must(t, c.Write(context.Background(), &jsonrpc.Response{ID: id, Result: json.RawMessage(`{}`)}))
	}
	c.calls.Range(func(id, cancelled any) bool {
		t.Errorf("call %v is still held (cancelled: %v)", id, cancelled)
		return true
	})
	if n := c.s.cancelling.Load(); n != 0 {
		t.Errorf("%d cancelled calls still have no answer", n)
	}
}

// silent is a connection that takes every message.
type silent struct{ mcp.Connection }

func (silent) Write(context.Context, jsonrpc.Message) error { return nil }

func canceled() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// writes is an output on which every write ends with err.
type writes struct{ err error }

func (w writes) Write(p []byte) (int, error) { return len(p), w.err }
func (writes) Close() error                  { return nil }

// The hub can lose the full text of a message. Only its start was shown then.
func TestCutMessageIsNotReportedInFull(t *testing.T) {
	e := pair(t)
	id := post(t, e, 200, idA, strings.Repeat("x", 6000))
	must(t, os.RemoveAll(filepath.Join(e.Paths.Dir, "blobs")))
	c := start(t, localapi.ClientClaude, e.Paths)
	if box := c.inbox(); len(box.Messages) != 1 || !box.Messages[0].Truncated {
		t.Fatalf("inbox: %+v", box)
	}
	wantStatus(t, e, 100, id, "cut")
}

func TestSendRetriesOnce(t *testing.T) {
	e := pair(t)
	first := post(t, e, 200, idA, "hello")
	var broken int // how many answers are lost from now on
	var mu sync.Mutex
	lose := func(n int) {
		mu.Lock()
		defer mu.Unlock()
		broken = n
	}
	f := inFrontOf(t, e, home(t), hooks{after: func(string) bool {
		mu.Lock()
		defer mu.Unlock()
		broken--
		return broken < 0
	}})
	c := start(t, localapi.ClientClaude, f.paths)
	messages := 1
	keys := map[string]bool{}
	for path, call := range map[string]struct {
		tool string
		in   args
	}{
		"/v1/local/send":  {"vecnet_send", args{"to": idB, "text": "x"}},
		"/v1/local/reply": {"vecnet_reply", args{"message_id": first, "text": "x"}},
	} {
		for _, lost := range []int{0, 1, 2} {
			before := len(f.requests(path))
			lose(lost)
			r := c.try(call.tool, call.in)
			if want := lost == 2; r.Error != want || want && r.Text != localapi.TextSendUnsure {
				t.Errorf("%s with %d answers lost: %+v", call.tool, lost, r)
			}
			got := f.requests(path)[before:]
			if len(got) != min(lost, 1)+1 {
				t.Fatalf("%s with %d answers lost: %d requests", call.tool, lost, len(got))
			}
			var one, last struct{ Key string }
			must(t, json.Unmarshal(got[0].body, &one))
			must(t, json.Unmarshal(got[len(got)-1].body, &last))
			if one.Key == "" || one.Key != last.Key || keys[one.Key] {
				t.Errorf("%s with %d answers lost: keys %q and %q", call.tool, lost, one.Key, last.Key)
			}
			keys[one.Key] = true
			messages++
			if n := e.Count(`SELECT count(*) FROM messages`); n != messages {
				t.Errorf("%s with %d answers lost: %d messages, want %d", call.tool, lost, n, messages)
			}
		}
	}

	lose(0)
	before := len(f.requests("/v1/local/send"))
	c.refused(localapi.TextUnknownAddress, "vecnet_send", args{"to": "claude:none", "text": "x"})
	if n := len(f.requests("/v1/local/send")) - before; n != 1 {
		t.Errorf("a refused send was made %d times", n)
	}
}

// The hub stores a message and then restarts: the second attempt waits for it.
func TestSendWaitsForARestart(t *testing.T) {
	e := pair(t)
	p := home(t)
	socket := p.Socket + ".away"
	var once sync.Once
	f := inFrontOf(t, e, p, hooks{after: func(string) (whole bool) {
		whole = true
		once.Do(func() {
			whole = false
			must(t, os.Rename(p.Socket, socket))
			time.AfterFunc(700*time.Millisecond, func() { _ = os.Rename(socket, p.Socket) })
		})
		return whole
	}})
	c := start(t, localapi.ClientClaude, f.paths)
	if r := c.try("vecnet_send", args{"to": idB, "text": "x"}); r.Error {
		t.Errorf("the send: %+v", r)
	}
	if n, stored := len(f.requests("/v1/local/send")), e.Count(`SELECT count(*) FROM messages`); n != 2 || stored != 1 {
		t.Errorf("%d requests and %d messages, want 2 and 1", n, stored)
	}
}

// The hub stores a message and is then removed for good.
func TestSendToAHubThatGoesAway(t *testing.T) {
	limit := callTime
	callTime = 2 * time.Second
	t.Cleanup(func() { callTime = limit })
	e := pair(t)
	p := home(t)
	f := inFrontOf(t, e, p, hooks{after: func(string) bool {
		must(t, os.Remove(p.Credential))
		return false
	}})
	c := start(t, localapi.ClientClaude, f.paths)
	began := time.Now()
	c.refused(localapi.TextSendUnsure, "vecnet_send", args{"to": idB, "text": "x"})
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("the answer took %s", took)
	}
}

// An answer that does not say that the message is stored settles nothing.
func TestSendWithoutAPlainAnswer(t *testing.T) {
	for _, body := range []string{"{}", "<html>", "null", `{"stored":false}`} {
		p := home(t)
		must(t, os.WriteFile(p.Credential, []byte("vn_principal_test\n"), 0o600))
		ln, err := net.Listen("unix", p.Socket)
		must(t, err)
		var got atomic.Int32
		srv := &httptest.Server{Listener: ln, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			got.Add(1)
			_, _ = io.WriteString(w, body)
		})}}
		srv.Start()
		t.Cleanup(srv.Close)
		c := start(t, localapi.ClientClaude, p)
		c.refused(localapi.TextSendUnsure, "vecnet_send", args{"to": idB, "text": "x"})
		if n := got.Load(); n != 2 {
			t.Errorf("%s: %d attempts, want 2", body, n)
		}
	}
}

// The limit is on the text, whatever its characters are in JSON.
func TestLongestTextOfMarkup(t *testing.T) {
	e := pair(t)
	c := start(t, localapi.ClientClaude, e.Paths)
	text := strings.Repeat("<", 64<<10)
	sent := c.message(idB, text)
	if m := stored(t, e, 200, sent.MessageID); m.Text != text {
		t.Errorf("%d bytes arrived", len(m.Text))
	}
}

func TestInput(t *testing.T) {
	e := pair(t)
	e.Proc(300, 1, "agy")
	e.AgyLock(300, idC)
	e.Hook(300, hook("agy", "prompt", "", idC))
	with := func(in args, name string, value any) args {
		out := args{name: value}
		for k, v := range in {
			if k != name {
				out[k] = v
			}
		}
		return out
	}
	for name, self := range map[string]struct {
		pid int
		id  string
	}{localapi.ClientClaude: {100, idA}, localapi.ClientAgy: {300, idC}} {
		id := post(t, e, 200, self.id, "hello")
		good := map[string]args{
			"vecnet_sessions": {"all": true},
			"vecnet_send":     {"to": idB, "text": "x", "hold": false},
			"vecnet_reply":    {"message_id": id, "text": "x", "hold": false},
			"vecnet_inbox":    {},
			"vecnet_thread":   {"id": id},
		}
		e.Self(self.pid)
		c := start(t, name, e.Paths)
		meta := args{agyConversation: self.id}
		bad := func(tool string, in args, word string) {
			t.Helper()
			before := e.Count(`SELECT count(*) FROM messages`)
			if r := c.try(tool, in, meta); !r.Error || !strings.Contains(r.Text, word) {
				t.Errorf("%s: %s %v: %+v, want an error with %q", name, tool, in, r, word)
			}
			if n := e.Count(`SELECT count(*) FROM messages`); n != before {
				t.Errorf("%s: %s %v stored a message", name, tool, in)
			}
		}
		for tool, in := range good {
			bad(tool, with(in, "priority", "wake"), "priority")
			bad(tool, with(in, "toolSummary", 7), "toolSummary")
			if name == localapi.ClientClaude {
				bad(tool, with(in, "toolSummary", "Looking"), "toolSummary")
			} else {
				in = with(in, "toolSummary", "Looking")
			}
			if r := c.try(tool, in, meta); r.Error {
				t.Errorf("%s: %s %v: %+v", name, tool, in, r)
			}
		}
		bad("vecnet_send", args{"to": idB}, "text")
		bad("vecnet_send", args{"text": "x"}, "to")
		bad("vecnet_send", with(good["vecnet_send"], "text", 7), "text")
		bad("vecnet_reply", args{"text": "x"}, "message_id")
		bad("vecnet_thread", args{}, "id")
	}
}

func TestEnds(t *testing.T) {
	// hung is a server that waits for the hub's answer to one call.
	hung := func(t *testing.T) *client {
		t.Helper()
		e := pair(t)
		reached, held := make(chan struct{}, 8), make(chan struct{})
		f := inFrontOf(t, e, home(t), hooks{after: func(string) bool {
			reached <- struct{}{}
			<-held
			return true
		}})
		t.Cleanup(func() { close(held) })
		c := start(t, localapi.ClientClaude, f.paths)
		c.begin("vecnet_sessions", args{})
		<-reached
		return c
	}
	idle := func(t *testing.T) *client { t.Helper(); return start(t, localapi.ClientClaude, home(t)) }
	// waiting is a server with a vecnet_wait that is parked.
	waiting := func(t *testing.T) *client {
		t.Helper()
		e := agyPair(t)
		c := startAgy(t, e, e.Paths)
		c.begin("vecnet_wait", args{}, of(idC))
		c.route(idC, true)
		t.Cleanup(func() { // after the server has ended
			eventually(t, "the hub drops the route", func() bool {
				var who localapi.Whoami
				return e.Post(300, localapi.CallerAgyMCP(idC, idC), "/v1/local/whoami", nil, &who) == 200 && !who.Wake
			})
		})
		return c
	}
	// unread is a server whose client does not read an answer.
	unread := func(t *testing.T) *client {
		t.Helper()
		c := idle(t)
		c.send("tools/list", args{})
		time.Sleep(50 * time.Millisecond)
		return c
	}
	for how, end := range map[string]func(c *client){
		"stdin closed":           func(c *client) { must(c.t, c.in.Close()) },
		"stdin closed in a line": func(c *client) { _, _ = c.in.Write([]byte(`{"jsonrpc"`)); must(c.t, c.in.Close()) },
		"context ended":          func(c *client) { c.stop() },
	} {
		for state, begin := range map[string]func(*testing.T) *client{"idle": idle, "hung": hung, "waiting": waiting, "unread": unread} {
			t.Run(how+"/"+state, func(t *testing.T) {
				c := begin(t)
				end(c)
				if err := c.end(); err != nil {
					t.Errorf("Serve returns %v", err)
				}
			})
		}
	}
}

// The SDK leaves a call alone when the server's context ends.
func TestRequestEndsWithTheServer(t *testing.T) {
	reached, held := make(chan struct{}), make(chan struct{})
	f := inFrontOf(t, pair(t), home(t), hooks{before: func(string) { close(reached); <-held }})
	t.Cleanup(func() { close(held) })
	s := newServer(context.Background(), Options{Paths: f.paths})
	ended := make(chan error, 1)
	go func() {
		ended <- s.do(context.Background(), time.Hour, http.MethodGet, "/v1/local/sessions", localapi.CallerClaudeMCP, nil, nil)
	}()
	<-reached
	s.end(io.EOF)
	select {
	case err := <-ended:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("the request ends with %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Error("the request goes on after the server ended")
	}
}

// A process gets its standard input and output in blocking mode, where closing
// one does not end a read or write that waits.
func TestEndsOnBlockingPipes(t *testing.T) {
	in, toServer, err := os.Pipe()
	must(t, err)
	defer toServer.Close()
	fromServer, out, err := os.Pipe()
	must(t, err)
	defer fromServer.Close()
	in.Fd() // makes it blocking
	out.Fd()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	c := &client{t: t, ended: make(chan error, 1)}
	go func() {
		c.ended <- Serve(ctx, Options{Client: localapi.ClientClaude, Paths: home(t), In: in, Out: out})
	}()
	_, err = toServer.WriteString(`{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n")
	must(t, err)
	_, err = fromServer.Read(make([]byte, 100))
	must(t, err)
	stop()
	if err := c.end(); err != nil {
		t.Errorf("Serve returns %v", err)
	}
}

func TestHubIsDown(t *testing.T) {
	p := home(t)
	c := start(t, localapi.ClientClaude, p)
	down := func(why string) {
		t.Helper()
		began := time.Now()
		c.refused(localapi.TextHubDown, "vecnet_inbox", args{})
		c.refused(localapi.TextHubDown, "vecnet_send", args{"to": idB, "text": "x"})
		if took := time.Since(began); took > 10*time.Second {
			t.Errorf("%s: the answers took %s", why, took)
		}
	}
	down("no credential")
	must(t, os.WriteFile(p.Credential, []byte("vn_principal_test\n"), 0o600))
	down("no socket")
	ln, err := net.Listen("unix", p.Socket)
	must(t, err)
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	must(t, ln.Close())
	down("nobody listens")
	must(t, os.Remove(p.Socket))
	ln, err = net.Listen("unix", p.Socket)
	must(t, err)
	must(t, os.Chmod(p.Socket, 0))
	if os.Geteuid() != 0 {
		down("a socket that may not be opened")
	}
	must(t, ln.Close())

	_ = os.Remove(p.Socket)
	inFrontOf(t, pair(t), p, hooks{})
	c.message(idB, "x")
}

func TestHubDoesNotAnswer(t *testing.T) {
	limit := callTime
	callTime = 2 * time.Second
	t.Cleanup(func() { callTime = limit })
	e := pair(t)
	held := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(held) }) }
	f := inFrontOf(t, e, home(t), hooks{before: func(string) { <-held }})
	t.Cleanup(release)
	c := start(t, localapi.ClientClaude, f.paths)
	c.refused(localapi.TextHubDown, "vecnet_sessions", args{})
	c.refused(localapi.TextSendUnsure, "vecnet_send", args{"to": idB, "text": "x"})
	if n := len(f.requests("/v1/local/send")); n != 2 {
		t.Errorf("%d attempts, want 2", n)
	}
	release()
	callTime = limit
	c.message(idB, "y") // the server lives on
}
