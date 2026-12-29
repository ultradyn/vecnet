//go:build linux

package httpapi_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/httpapi"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localsock"
	"github.com/XertroV/vecnet/internal/testhub"
)

const (
	localA = "aaaaaaaa-0000-4000-8000-000000000001"
	localB = "bbbbbbbb-0000-4000-8000-000000000002"
	localC = "cccccccc-0000-4000-8000-000000000003"
)

// callerRoutes are the routes marked "caller" in section 5.2 of the contract.
var callerRoutes = []struct {
	path string
	body any // nil for a GET
}{
	{"/v1/local/whoami", nil},
	{"/v1/local/send", localapi.SendRequest{To: localA, Text: "x", Key: "k"}},
	{"/v1/local/reply", localapi.ReplyRequest{MessageID: "msg_x", Text: "x", Key: "k"}},
	{"/v1/local/inbox", nil},
	{"/v1/local/thread?id=msg_x", nil},
	{"/v1/local/launch-token", struct{}{}},
	{"/v1/local/wait", struct{}{}},
}

func localHook(event, source, id string) localapi.HookRequest {
	return localapi.HookRequest{Client: "claude", Event: event, Source: source, SessionID: id, Cwd: "/work/app"}
}

// localPair is two idle Claude sessions: localA in process 100 and localB in 200.
func localPair(t *testing.T) *testhub.LocalEnv {
	t.Helper()
	e := testhub.StartLocal(t)
	for _, s := range []struct {
		pid int
		id  string
	}{{100, localA}, {200, localB}} {
		e.Proc(s.pid, 1, "claude")
		e.ClaudeRow(s.pid, s.id, "idle")
		e.Hook(s.pid, localHook("session-start", "startup", s.id))
	}
	return e
}

func localSend(t *testing.T, e *testhub.LocalEnv, pid int, to, text string) localapi.SendResponse {
	t.Helper()
	var sent localapi.SendResponse
	r := localapi.SendRequest{To: to, Text: text, Key: rand.Text()}
	if code := e.Post(pid, localapi.CallerShell, "/v1/local/send", r, &sent); code != 200 {
		t.Fatalf("send: %d", code)
	}
	return sent
}

// localRaw sends a request with exactly these headers through the socket.
func localRaw(t *testing.T, e *testhub.LocalEnv, method, path string, header map[string]string, body string) (int, localapi.Error) {
	t.Helper()
	status, refused, err := localTry(e, method, path, header, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return status, refused
}

func localTry(e *testhub.LocalEnv, method, path string, header map[string]string, body string) (status int, refused localapi.Error, err error) {
	req, err := http.NewRequest(method, "http://vecnet-local"+path, strings.NewReader(body))
	if err != nil {
		return 0, refused, err
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	tr := &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", e.Paths.Socket)
	}}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return 0, refused, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, refused, err
	}
	var answer struct{ Error localapi.Error }
	if resp.StatusCode > 299 {
		if err := json.Unmarshal(raw, &answer); err != nil {
			return 0, refused, fmt.Errorf("%d without an error object: %s", resp.StatusCode, raw)
		}
	}
	return resp.StatusCode, answer.Error, nil
}

// localHeader is what a client sends that is not a caller.
func localHeader(t *testing.T, e *testhub.LocalEnv) map[string]string {
	t.Helper()
	credential, err := os.ReadFile(e.Paths.Credential)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{"Authorization": "Bearer " + strings.TrimSpace(string(credential)), localapi.HeaderAPI: "1"}
}

func TestLocalRoutes(t *testing.T) {
	e := testhub.StartLocal(t)
	header := localHeader(t, e)
	for _, path := range []string{
		"/v1/events", "/v1/ack", "/v1/messages", "/mcp", "/healthz", "/ui/", "/v1/enrol", "/v1/ingress/x",
		"/v1/admin/peers", "/oauth/authorize", "/v1/hosts/report", "/", "/v1/local/", "/v1/local/none",
	} {
		for _, method := range []string{"GET", "POST"} {
			if code, refused := localRaw(t, e, method, path, header, ""); code != 404 || refused.Code != "not_found" {
				t.Errorf("%s %s: %d %s, want 404 not_found", method, path, code, refused.Code)
			}
		}
	}
	if code, refused := localRaw(t, e, "GET", "/v1/local/hook", header, ""); code != 404 || refused.Code != "not_found" {
		t.Errorf("a GET of /v1/local/hook: %d %s, want 404 not_found", code, refused.Code)
	}
	// The mux would redirect these, and net/http answers the last one itself.
	for _, line := range []string{"GET /v1//local/status", "GET /v1/local/../local/status", "GET //", "GET /v1/local/./hook", "OPTIONS *"} {
		if got := localLine(t, e, line, header, "", false); !strings.HasPrefix(got, "HTTP/1.1 404 ") || !strings.Contains(got, `"not_found"`) {
			t.Errorf("%s: %q, want 404 not_found", line, got)
		}
		if got := localLine(t, e, line, nil, "", false); !strings.HasPrefix(got, "HTTP/1.1 401 ") {
			t.Errorf("%s without a credential: %q, want 401", line, got)
		}
	}
}

// localLine sends a request line that http.Request cannot carry and returns the
// whole answer. With half it closes its sending side after the body.
func localLine(t *testing.T, e *testhub.LocalEnv, line string, header map[string]string, body string, half bool) string {
	t.Helper()
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: e.Paths.Socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	var req strings.Builder
	fmt.Fprintf(&req, "%s HTTP/1.1\r\nHost: x\r\nConnection: close\r\nContent-Length: %d\r\n", line, len(body))
	for k, v := range header {
		fmt.Fprintf(&req, "%s: %s\r\n", k, v)
	}
	if _, err := io.WriteString(conn, req.String()+"\r\n"+body); err != nil {
		t.Fatal(err)
	}
	if half {
		if err := conn.CloseWrite(); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("%s: %v", line, err)
	}
	return string(raw)
}

// net/http ends the request's context when a client closes its sending side,
// though that client still reads. It must not get an empty 200.
func TestLocalRefusalAfterHalfClose(t *testing.T) {
	e := localPair(t)
	e.Self(100)
	header := localHeader(t, e)
	header[localapi.HeaderCaller] = string(localapi.CallerShell)
	body := `{"to":"dddddddd-0000-4000-8000-000000000004","text":"x","key":"k"}`
	for range 20 { // the server notices the close at some moment of the request
		if got := localLine(t, e, "POST /v1/local/send", header, body, true); strings.HasPrefix(got, "HTTP/1.1 200 ") || !strings.Contains(got, `"error"`) {
			t.Fatalf("a refused send: %q, want an error", got)
		}
	}
}

// A client that announces a body and does not send it, without a credential
// too, must not hold up a stop of the hub, which waits 10 s.
func TestLocalUnsentBodyEnds(t *testing.T) {
	t.Parallel()
	e := localPair(t)
	e.Proc(300, 1, "agy")
	e.AgyLock(300, localC)
	e.Self(300)
	wait := localHeader(t, e)
	wait[localapi.HeaderCaller] = string(localapi.CallerAgyMCP(localB, localB))
	conns := map[string]net.Conn{}
	for name, req := range map[string]struct {
		path   string
		header map[string]string
	}{
		"no credential":    {"/v1/local/send", nil},
		"a refused caller": {"/v1/local/send", localHeader(t, e)},
		"a hook":           {"/v1/local/hook", localHeader(t, e)},
		"a waiter":         {"/v1/local/waiter", localHeader(t, e)},
		"a wait":           {"/v1/local/wait", wait},
	} {
		conn, err := net.Dial("unix", e.Paths.Socket)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		var text strings.Builder
		fmt.Fprintf(&text, "POST %s HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n", req.path)
		for k, v := range req.header {
			fmt.Fprintf(&text, "%s: %s\r\n", k, v)
		}
		if _, err := io.WriteString(conn, text.String()+"\r\n{"); err != nil {
			t.Fatal(err)
		}
		conns[name] = conn
	}
	end := time.Now().Add(8 * time.Second)
	for name, conn := range conns {
		_ = conn.SetReadDeadline(end)
		if got, err := io.ReadAll(conn); err != nil { // the server closes the connection
			t.Errorf("%s: the hub still waits for the body after 8 s: %v", name, err)
		} else if !strings.HasPrefix(string(got), "HTTP/1.1 4") {
			t.Errorf("%s: %q, want a refusal", name, got)
		}
	}
}

// The time limit for the body must not end a request that waits after its body
// has arrived, here for the database.
func TestLocalSendWaitsForTheDatabase(t *testing.T) {
	t.Parallel()
	e := localPair(t)
	e.Self(100)
	header := localHeader(t, e)
	header[localapi.HeaderCaller] = string(localapi.CallerShell)
	tx, err := e.Hub.DB.Begin() // takes the write lock
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(3500*time.Millisecond, func() { _ = tx.Rollback() })
	body := `{"to":"` + localB + `","text":"x","key":"k"}`
	if got := localLine(t, e, "POST /v1/local/send", header, body, false); !strings.HasPrefix(got, "HTTP/1.1 200 ") {
		t.Errorf("a send behind a write of 3.5 s: %q, want 200", got)
	}
}

func TestLocalChecks(t *testing.T) {
	e := localPair(t)
	e.Self(100)
	good := localHeader(t, e)
	with := func(name, value string) map[string]string {
		h := map[string]string{}
		for k, v := range good {
			h[k] = v
		}
		h[name] = value
		return h
	}
	const hook, send, waiter = "/v1/local/hook", "/v1/local/send", "/v1/local/waiter"
	valid := `{"client":"claude","event":"tool","session_id":"` + localA + `","later":{"a":1}}`
	var other string // the credential of one session, which none has in reality
	if err := e.Hub.DB.Tx(t.Context(), func(tx *sql.Tx) (err error) {
		var peer string
		if err := tx.QueryRow(`SELECT peer_id FROM local_sessions WHERE pid = 100`).Scan(&peer); err != nil {
			return err
		}
		other, err = e.Hub.Auth.RotateTx(t.Context(), tx, "peer", peer)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name   string
		path   string
		header map[string]string
		body   string
		status int
		code   string
		text   string
	}{
		{"a credential that is not the machine's", hook, with("Authorization", "Bearer "+other), valid, 401, "unauthenticated", ""},
		{"an unknown field", hook, good, valid, 200, "", ""},
		{"no bearer", hook, map[string]string{localapi.HeaderAPI: "1"}, valid, 401, "unauthenticated", ""},
		{"another bearer after the right one", hook, with("Authorization", "Bearer vn_principal_x"), valid, 401, "unauthenticated", ""},
		{"no bearer, another API and junk", hook, map[string]string{localapi.HeaderAPI: "2"}, "junk", 401, "unauthenticated", ""},
		{"no bearer on an unknown path", "/v1/events", nil, "", 401, "unauthenticated", ""},
		{"a newer API and junk", hook, with(localapi.HeaderAPI, "2"), "junk", 409, "api_unsupported", localapi.TextHubTooOld},
		{"an older API", hook, with(localapi.HeaderAPI, "0"), valid, 409, "api_unsupported", localapi.TextClientTooOld},
		{"no API number", hook, map[string]string{"Authorization": good["Authorization"]}, valid, 409, "api_unsupported", localapi.TextClientTooOld},
		{"no caller and junk", send, good, "junk", 403, "caller_unknown", localapi.TextCallerUnknown},
		{"junk from a caller", send, with(localapi.HeaderCaller, "shell"), "junk", 400, "invalid_body", ""},
		{"junk", hook, good, "junk", 400, "invalid_body", ""},
		{"no body", hook, good, "", 400, "invalid_body", ""},
		{"two values", hook, good, valid + valid, 400, "invalid_body", ""},
		{"a field of another type", hook, good, `{"client":"claude","event":3}`, 400, "invalid_body", ""},
		{"a bad value", hook, good, `{"client":"codex"}`, 422, "invalid_value", ""},
		{"a waiter without a bearer", waiter, map[string]string{localapi.HeaderAPI: "1"}, valid, 401, "unauthenticated", ""},
		{"a waiter's junk", waiter, good, "junk", 400, "invalid_body", ""},
		{"a waiter for agy", waiter, good, `{"client":"agy","event":"stop","session_id":"` + localA + `"}`, 422, "invalid_value", ""},
		{"257 KiB", hook, good, `{"cwd":"` + strings.Repeat("x", 257<<10) + `"}`, 413, "payload_too_large", ""},
		{"a limit of 0", "/v1/local/log?limit=0", good, "", 422, "invalid_value", ""},
		{"a limit of 501", "/v1/local/log?limit=501", good, "", 422, "invalid_value", ""},
	} {
		method := "POST"
		if strings.HasPrefix(c.path, "/v1/local/log") {
			method = "GET"
		}
		status, refused := localRaw(t, e, method, c.path, c.header, c.body)
		if status != c.status || refused.Code != c.code || c.text != "" && refused.Message != c.text {
			t.Errorf("%s: %d %s %q, want %d %s %q", c.name, status, refused.Code, refused.Message, c.status, c.code, c.text)
		}
		if c.code == "api_unsupported" && fmt.Sprint(refused.Details) != "map[max:1 min:1]" {
			t.Errorf("%s: details %v", c.name, refused.Details)
		}
	}

	e.Proc(300, 1, "agy")
	e.Proc(301, 300, "vecnet")
	e.AgyLock(300, localC) // on screen, so localB is a conversation from before
	hidden := localapi.CallerAgyMCP(localB, localB)
	for _, r := range callerRoutes {
		var refused localapi.Error
		if code := e.Post(100, localapi.CallerNone, r.path, r.body, &refused); code != 403 || refused.Code != "caller_unknown" {
			t.Errorf("%s without a caller: %d %s, want 403 caller_unknown", r.path, code, refused.Code)
		}
		if r.path != "/v1/local/wait" { // that one stays open, see TestLocalWait
			refused = localapi.Error{}
			if code := e.Post(301, hidden, r.path, r.body, &refused); code != 409 || refused.Code != "hidden_conversation" || refused.Message != localapi.TextHiddenConversation {
				t.Errorf("%s of a hidden conversation: %d %s %q, want 409 hidden_conversation", r.path, code, refused.Code, refused.Message)
			}
		}
		refused = localapi.Error{}
		if code := e.Post(0, localapi.CallerShell, r.path, r.body, &refused); code != 403 || refused.Code != "caller_unknown" {
			t.Errorf("%s of a process that the kernel cannot name: %d %s, want 403 caller_unknown", r.path, code, refused.Code)
		}
	}
	// A waiter names its session as a hook does, not with the caller header.
	for _, pid := range []int{0, 1} {
		var refused localapi.Error
		if code := e.Post(pid, localapi.CallerShell, waiter, localHook("stop", "", localA), &refused); code != 403 || refused.Code != "caller_unknown" {
			t.Errorf("a waiter of process %d: %d %s, want 403 caller_unknown", pid, code, refused.Code)
		}
	}
	// Only a tool call of agy may wait, not a command in one of its shells either.
	e.Hook(301, localapi.HookRequest{Client: "agy", Event: "prompt", SessionID: localC})
	for _, c := range []struct {
		name   string
		pid    int
		caller localapi.Caller
		body   any
		status int
		code   string
	}{
		{"Claude", 100, localapi.CallerClaudeMCP, struct{}{}, 422, "invalid_value"},
		{"a command", 301, localapi.CallerShell, struct{}{}, 422, "invalid_value"},
		{"a terminal", 1, localapi.CallerShell, struct{}{}, 422, "invalid_value"},
		{"a subagent", 301, localapi.CallerAgyMCP(localC, localA), struct{}{}, 403, "not_main_session"},
		{"a list", 301, localapi.CallerAgyMCP(localC, localC), []int{}, 400, "invalid_body"},
	} {
		e.Self(c.pid)
		client, err := localapi.Dial(e.Paths)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second) // one that is not refused stays open
		err = client.Do(ctx, "POST", "/v1/local/wait", c.caller, c.body, nil)
		cancel()
		var refused *localapi.Error
		if !errors.As(err, &refused) || refused.Status != c.status || refused.Code != c.code {
			t.Errorf("a wait of %s: %v, want %d %s", c.name, err, c.status, c.code)
		}
	}
	if n := e.Count(`SELECT count(*) FROM messages`); n != 0 {
		t.Errorf("%d messages were stored", n)
	}
}

// A refusal that comes before the body is read must still reach a client that is
// writing one. It would take its failed write for a hub that is not running.
func TestLocalRefusalsReachTheClient(t *testing.T) {
	e := localPair(t)
	good := localHeader(t, e)
	for _, c := range []struct {
		name   string
		header map[string]string
		size   int
		status int
	}{
		{"no bearer", nil, 250 << 10, 401},
		{"no bearer, too long", nil, 1 << 20, 401},
		{"no API number", map[string]string{"Authorization": good["Authorization"]}, 250 << 10, 409},
		{"no caller", good, 250 << 10, 403},
		{"no caller, too long", good, 1 << 20, 403},
	} {
		body := strings.Repeat("x", c.size)
		var group sync.WaitGroup
		for range 16 { // one at a time, the client often finishes first
			group.Go(func() {
				for range 4 {
					if status, refused, err := localTry(e, "POST", "/v1/local/send", c.header, body); err != nil || status != c.status {
						t.Errorf("%s: %d %s, %v; want %d", c.name, status, refused.Code, err, c.status)
						return
					}
				}
			})
		}
		group.Wait()
	}
}

// The list answers whoever asks, and says who that is if it can.
func TestLocalSessionsYou(t *testing.T) {
	e := localPair(t)
	e.Proc(300, 1, "agy")
	e.AgyLock(300, localC)
	e.Proc(400, 1, "bash")
	for _, c := range []struct {
		name   string
		pid    int
		caller localapi.Caller
		want   string
	}{
		{"a session", 100, localapi.CallerShell, "claude:" + localA},
		{"a terminal", 400, localapi.CallerShell, "terminal"},
		{"no caller", 100, localapi.CallerNone, ""},
		{"a hidden conversation", 300, localapi.CallerAgyMCP(localB, localB), ""},
		{"a session without a record", 300, localapi.CallerShell, ""},
	} {
		var list localapi.SessionList
		if code := e.Post(c.pid, c.caller, "/v1/local/sessions", nil, &list); code != 200 || list.API != 1 || len(list.Sessions) != 2 {
			t.Errorf("%s: %d, %+v", c.name, code, list)
		}
		if got := list.You; c.want == "" && got != nil || c.want != "" && (got == nil || *got != c.want) {
			t.Errorf("%s: you is %v, want %q", c.name, got, c.want)
		}
	}
	e.Kill(200)
	if _, err := e.Hub.DB.Exec(`UPDATE local_sessions SET ended_at = last_active_at WHERE pid = 200`); err != nil {
		t.Fatal(err)
	}
	e.Clock.Advance(8 * 24 * time.Hour)
	for path, want := range map[string]int{"/v1/local/sessions": 1, "/v1/local/sessions?all=1": 2} {
		var list localapi.SessionList
		if e.Post(100, localapi.CallerNone, path, nil, &list); len(list.Sessions) != want {
			t.Errorf("%s has %d sessions, want %d", path, len(list.Sessions), want)
		}
	}
}

// A session that opted out takes no part, so it gets neither the list nor the messages of
// the others. Whoever else asks gets them, also when nobody can tell who that is.
func TestLocalReadsOptedOut(t *testing.T) {
	e := localPair(t)
	localSend(t, e, 100, localB, "between others")
	e.Proc(300, 1, "claude")
	e.Proc(301, 300, "bash")
	e.Proc(400, 1, "agy")
	e.AgyLock(400, localC)
	for pid, client := range map[int]string{300: "claude", 400: "agy"} {
		if err := e.Service.Exclude(t.Context(), pid, localapi.ExcludeRequest{Client: client, SessionID: localC}); err != nil {
			t.Fatal(err)
		}
	}
	e.Proc(500, 1, "codex")
	for _, c := range []struct {
		name   string
		pid    int
		caller localapi.Caller
		out    bool
	}{
		{"its shell", 301, localapi.CallerShell, true},
		{"Claude's server", 300, localapi.CallerClaudeMCP, true},
		{"agy's server", 400, localapi.CallerAgyMCP(localC, localC), true},
		{"agy's server, from a conversation that is not open", 400, localapi.CallerAgyMCP(localB, localB), true},
		{"another session", 100, localapi.CallerShell, false},
		{"a terminal", 1, localapi.CallerShell, false},
		{"no caller", 300, localapi.CallerNone, false},
		{"an unsupported client", 500, localapi.CallerShell, false},
		{"a process that is gone", 999, localapi.CallerShell, false},
	} {
		for _, path := range []string{"sessions", "log", "status"} {
			var refused localapi.Error
			code := e.Post(c.pid, c.caller, "/v1/local/"+path, nil, &refused)
			switch {
			case !c.out || path == "status":
				if code != 200 {
					t.Errorf("%s of %s: %d %+v, want 200", path, c.name, code, refused)
				}
			case code != 403 || refused.Code != "opted_out" || refused.Message != localapi.TextOptedOut:
				t.Errorf("%s of %s: %d %+v, want 403 opted_out", path, c.name, code, refused)
			}
		}
	}
}

// localCall is a request through the socket.
func localCall(t *testing.T, ctx context.Context, e *testhub.LocalEnv, path string, in, out any) error {
	t.Helper()
	c, err := localapi.Dial(e.Paths)
	if err != nil {
		t.Fatal(err)
	}
	return c.Do(ctx, "POST", path, localapi.CallerNone, in, out)
}

// localGone is a request whose client gives up after the 300 ms of a hook, but
// not before the hub works on it: with waits, until it needs the database.
func localGone(t *testing.T, e *testhub.LocalEnv, waits bool, path string, in any) {
	t.Helper()
	busy := func() int64 { // reads and writes have connections of their own
		r, w := e.Hub.DB.Stats(), e.Hub.DB.Writer.Stats()
		return int64(r.InUse+w.InUse) + r.WaitCount + w.WaitCount
	}
	before := busy()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan error, 1)
	go func() { got <- localCall(t, ctx, e, path, in, nil) }()
	time.Sleep(300 * time.Millisecond)
	if waits {
		localEventually(t, "the hub works on "+path, func() bool { return busy() > before })
	}
	cancel()
	if err := <-got; !errors.Is(err, context.Canceled) {
		t.Fatalf("%s: %v, want a client that gave up", path, err)
	}
}

// localWriter holds the write lock until the returned function is called.
func localWriter(t *testing.T, e *testhub.LocalEnv) (release func()) {
	t.Helper()
	tx, err := e.Hub.DB.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	return func() {
		t.Helper()
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
}

func localEventually(t *testing.T, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !is(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not within 20 s: %s", what)
		}
	}
}

func TestHookFinishesAfterTheClientLeft(t *testing.T) {
	const hook, shown = "/v1/local/hook", "/v1/local/shown"
	peerOf := func(t *testing.T, e *testhub.LocalEnv, pid int) (peer, id string) {
		t.Helper()
		c, err := e.Service.Caller(context.Background(), pid, localapi.CallerShell)
		if err != nil {
			t.Fatal(err)
		}
		return c.Peer, c.SessionID
	}
	for _, c := range []struct {
		name string
		hold func(t *testing.T, e *testhub.LocalEnv) (release func())
	}{
		{"another writer", localWriter},
		{"no free connection", func(t *testing.T, e *testhub.LocalEnv) func() {
			var all []io.Closer
			for range e.Hub.DB.Stats().MaxOpenConnections {
				conn, err := e.Hub.DB.Conn(context.Background())
				if err != nil {
					t.Fatal(err)
				}
				all = append(all, conn)
			}
			release := func() {
				for _, conn := range all {
					_ = conn.Close()
				}
			}
			t.Cleanup(release)
			return release
		}},
	} {
		t.Run("clear, "+c.name, func(t *testing.T) {
			e := localPair(t)
			peer, _ := peerOf(t, e, 100)
			e.Self(100)
			// The hub has seen the credential, as it has long before a user types /clear.
			if err := localCall(t, t.Context(), e, hook, localHook("tool", "", localA), nil); err != nil {
				t.Fatal(err)
			}
			release := c.hold(t, e)
			localGone(t, e, true, hook, localHook("session-start", "clear", localC))
			localGone(t, e, false, hook, localHook("prompt", "", localC)) // waits behind the first one
			e.Kill(os.Getpid())                                           // a hook that gives up ends
			release()
			localEventually(t, "the new id is current", func() bool { _, id := peerOf(t, e, 100); return id == localC })
			// This one waits until the prompt before it is done.
			e.Self(100)
			var last localapi.HookResponse
			if err := localCall(t, t.Context(), e, hook, localHook("tool", "", localC), &last); err != nil {
				t.Fatal(err)
			}
			if now, _ := peerOf(t, e, 100); now != peer || last.Peer != peer {
				t.Errorf("the session has peer %s after its /clear, want %s", now, peer)
			}
			if n := e.Count(`SELECT count(*) FROM local_sessions`); n != 2 {
				t.Errorf("%d records, want 2", n)
			}
		})
	}
	t.Run("shown", func(t *testing.T) {
		e := localPair(t)
		localSend(t, e, 200, localA, "one")
		e.Self(100)
		var r localapi.HookResponse
		if err := localCall(t, t.Context(), e, hook, localHook("prompt", "", localA), &r); err != nil || len(r.Messages) != 1 {
			t.Fatalf("%+v, %v", r, err)
		}
		release := localWriter(t, e)
		localGone(t, e, true, shown, localapi.ShownRequest{Peer: r.Peer, Lease: r.Lease, Items: []localapi.ShownItem{{DeliveryID: r.Messages[0].DeliveryID, Full: true}}})
		release()
		localEventually(t, "the message counts as shown", func() bool { return e.Count(`SELECT count(*) FROM local_shown WHERE full = 1`) == 1 })
		e.Clock.Advance(time.Minute)
		if r := e.Hook(100, localHook("tool", "", localA)); len(r.Messages) != 0 {
			t.Errorf("it comes again: %+v", r.Messages)
		}
	})
	t.Run("lease", func(t *testing.T) {
		e := localPair(t)
		localSend(t, e, 200, localA, "one")
		e.Self(100)
		release := localWriter(t, e)
		moved := localHook("prompt", "", localA)
		moved.Cwd = "/work/other" // has to be saved, so the run waits for the writer
		localGone(t, e, true, hook, moved)
		release()
		// The clock stands still, so a lease that is kept never expires.
		localEventually(t, "the next run shows the message", func() bool { return len(e.Hook(100, moved).Messages) == 1 })
	})
}

// A hook that waits for an earlier one of its process gives up in the end.
func TestQueuedHookGivesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := localPair(t)
		// The next call to read the clock, the first hook, stops there until release.
		release, clock := make(chan struct{}), e.Hub.Now
		var stopped atomic.Bool
		e.Hub.Now = func() time.Time {
			if stopped.CompareAndSwap(false, true) {
				<-release
			}
			return clock()
		}
		hook := func() *atomic.Int64 {
			code := new(atomic.Int64)
			go func() {
				code.Store(int64(e.Post(100, localapi.CallerNone, "/v1/local/hook", localHook("tool", "", localA), nil)))
			}()
			synctest.Wait()
			return code
		}
		first, second := hook(), hook()
		time.Sleep(5*time.Second - time.Millisecond)
		synctest.Wait()
		if !stopped.Load() || second.Load() != 0 {
			t.Fatalf("the first hook stopped: %v; the second answered %d too early", stopped.Load(), second.Load())
		}
		time.Sleep(time.Millisecond)
		synctest.Wait()
		if first.Load() != 0 || second.Load() != 500 {
			t.Errorf("after 5 s: %d and %d, want no answer and 500", first.Load(), second.Load())
		}
		close(release)
		synctest.Wait()
	})
}

// A release must understand the clients of the one before. Add requests to the
// file, but do not change those that are there.
func TestPreviousClientsStillWork(t *testing.T) {
	raw, err := os.ReadFile("testdata/local_api1.json")
	if err != nil {
		t.Fatal(err)
	}
	var requests []struct {
		Name, Method, Path string
		PID                int
		Caller             localapi.Caller
		Body               json.RawMessage
		Status             int
		Answer             any // "<string>" and "<number>" stand for any
	}
	if err := json.Unmarshal(raw, &requests); err != nil {
		t.Fatal(err)
	}
	e := localPair(t)
	localSend(t, e, 100, localB, "Can you check the migration?")
	e.Proc(300, 1, "agy", "agy", "-p", "x") // which has to end, so a wait does not stay
	answers := map[string]any{}
	// <hook.messages.0.delivery_id> is that field of the answer to the request "hook".
	earlier := regexp.MustCompile(`<([a-z]+)\.([a-z0-9_.]+)>`)
	fill := func(s string) string {
		return earlier.ReplaceAllStringFunc(s, func(ref string) string {
			m := earlier.FindStringSubmatch(ref)
			v := answers[m[1]]
			for _, step := range strings.Split(m[2], ".") {
				if i, err := strconv.Atoi(step); err == nil {
					v = v.([]any)[i]
				} else {
					v = v.(map[string]any)[step]
				}
			}
			return v.(string)
		})
	}
	var paths []string
	for _, r := range requests {
		var body, answer any
		if len(r.Body) > 0 {
			body = json.RawMessage(fill(string(r.Body)))
		}
		if (r.Method == "POST") != (body != nil) {
			t.Fatalf("%s is a %s with body %s", r.Name, r.Method, r.Body)
		}
		if code := e.Post(r.PID, r.Caller, fill(r.Path), body, &answer); code != r.Status {
			t.Fatalf("%s: %d %v, want %d", r.Name, code, answer, r.Status)
		}
		answers[r.Name] = answer
		wantAnswer(t, r.Name, answer, r.Answer)
		path, _, _ := strings.Cut(r.Path, "?")
		paths = append(paths, path)
	}
	for _, name := range []string{"hook", "shown", "exclude", "waiter", "wait", "whoami", "send", "reply", "inbox", "thread", "launch-token", "sessions", "status", "log"} {
		if !slices.Contains(paths, "/v1/local/"+name) {
			t.Errorf("no request to /v1/local/%s", name)
		}
	}
}

// wantAnswer checks the fields that want names. Of a list it checks the first.
func wantAnswer(t *testing.T, where string, got, want any) {
	t.Helper()
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			t.Errorf("%s is %v, want an object", where, got)
			return
		}
		for name, field := range w {
			value, ok := g[name]
			if !ok {
				t.Errorf("%s has no %s", where, name)
				continue
			}
			wantAnswer(t, where+"."+name, value, field)
		}
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) < len(w) {
			t.Errorf("%s is %v, want a list of %d or more", where, got, len(w))
			return
		}
		for i := range w {
			wantAnswer(t, where+"."+strconv.Itoa(i), g[i], w[i])
		}
	default:
		ok := got == want
		switch want {
		case "<string>":
			_, ok = got.(string)
		case "<number>":
			_, ok = got.(float64)
		}
		if !ok {
			t.Errorf("%s is %v, want %v", where, got, want)
		}
	}
}

// localRoute waits until the session of process pid has a waiter, or has none.
func localRoute(t *testing.T, e *testhub.LocalEnv, pid int, want bool) {
	t.Helper()
	localEventually(t, fmt.Sprintf("a waiter is parked: %t", want), func() bool {
		var who localapi.Whoami
		return e.Post(pid, localapi.CallerShell, "/v1/local/whoami", nil, &who) == 200 && who.Wake == want
	})
}

// A waiter can stay for days, so no timeout of the server may end its request.
func TestLocalWaiterOutlivesTheTimeouts(t *testing.T) {
	e := localPair(t)
	e.Self(200)
	c := localShortTimeouts(t, e)
	var got localapi.WaitResponse
	ended := make(chan error, 1)
	go func() {
		ended <- c.Do(t.Context(), "POST", "/v1/local/waiter", localapi.CallerNone, localHook("stop", "", localB), &got)
	}()
	localRoute(t, e, 200, true)
	select {
	case err := <-ended:
		t.Fatalf("it ended by itself: %+v, %v", got, err)
	case <-time.After(time.Second):
	}
	if sent := localSend(t, e, 100, localB, "x"); sent.Next != "waking" {
		t.Errorf("next is %q", sent.Next)
	}
	if err := <-ended; err != nil || got != (localapi.WaitResponse{API: 1, Result: "wake"}) {
		t.Errorf("%+v, %v", got, err)
	}
}

// localShortTimeouts is a client of a second server for e, which gives a request 300 ms.
func localShortTimeouts(t *testing.T, e *testhub.LocalEnv) *localapi.Client {
	t.Helper()
	machine, err := e.Hub.EnsureMachine(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	srv := httpapi.NewLocalServer(httpapi.LocalDeps{Hub: e.Hub, Local: e.Service, Machine: machine})
	srv.ReadTimeout, srv.WriteTimeout = 300*time.Millisecond, 300*time.Millisecond
	p := e.Paths
	p.Socket += "2"
	ln, err := localsock.Listen(p.Socket, os.Getuid())
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	c, err := localapi.Dial(p)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestLocalWaiterLeaves(t *testing.T) {
	e := localPair(t)
	e.Self(200)
	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() {
		ended <- localCall(t, ctx, e, "/v1/local/waiter", localHook("stop", "", localB), nil)
	}()
	localRoute(t, e, 200, true)
	cancel()
	if err := <-ended; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	localRoute(t, e, 200, false)
	if sent := localSend(t, e, 100, localB, "x"); sent.Next != "waiting for its next prompt" {
		t.Errorf("next is %q", sent.Next)
	}
}

// A stop of the hub gives those that are parked the time to write their answer.
func TestLocalDrainWaitsForAWaiter(t *testing.T) {
	e := localPair(t)
	machine, err := e.Hub.EnsureMachine(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	drain := httpapi.NewDrain()
	h := httpapi.NewLocal(httpapi.LocalDeps{Hub: e.Hub, Local: e.Service, Machine: machine, Drain: drain})
	body, err := json.Marshal(localHook("stop", "", localB))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(localsock.WithPID(t.Context(), 200))
	defer cancel()
	r := httptest.NewRequest("POST", "/v1/local/waiter", bytes.NewReader(body)).WithContext(ctx)
	for k, v := range localHeader(t, e) {
		r.Header.Set(k, v)
	}
	go h.ServeHTTP(httptest.NewRecorder(), r)
	localRoute(t, e, 200, true)
	if drain.Wait(0) {
		t.Error("the drain is over while a waiter is parked")
	}
	cancel()
	if !drain.Wait(20 * time.Second) {
		t.Error("the drain still waits for a waiter that has its answer")
	}
}

// A wait stays open while its conversation is hidden, also longer than the timeouts
// of the server, and is a route when its user is back.
func TestLocalWait(t *testing.T) {
	e := localPair(t)
	e.Proc(300, 1, "agy")
	show := func(id string) {
		e.AgyLock(300, id)
		e.Hook(300, localapi.HookRequest{Client: "agy", Event: "prompt", SessionID: id})
	}
	show(localA)
	e.Self(300)
	c := localShortTimeouts(t, e)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ended := make(chan error, 1)
	go func() {
		ended <- c.Do(ctx, "POST", "/v1/local/wait", localapi.CallerAgyMCP(localC, localC), struct{}{}, nil)
	}()
	select {
	case err := <-ended:
		t.Fatalf("the wait of a hidden conversation ended: %v", err)
	case <-time.After(time.Second):
	}
	localRoute(t, e, 300, false)
	show(localC)
	localRoute(t, e, 300, true)
	cancel()
	if err := <-ended; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	localRoute(t, e, 300, false)
}

func TestLocalThreadQuery(t *testing.T) {
	e := localPair(t)
	sent := localSend(t, e, 100, localB, "one")
	for path, want := range map[string]int{
		"/v1/local/thread?id=" + sent.MessageID:                             200,
		"/v1/local/thread?id=" + sent.ThreadID:                              200,
		"/v1/local/thread?id=" + sent.ThreadID + "&after=" + sent.MessageID: 200,
		"/v1/local/thread": 404,
		"/v1/local/thread?id=" + url.QueryEscape("no such id"):      404,
		"/v1/local/thread?id=" + sent.ThreadID + "&after=" + localC: 422,
	} {
		if code := e.Post(200, localapi.CallerShell, path, nil, nil); code != want {
			t.Errorf("%s: %d, want %d", path, code, want)
		}
	}
}

func TestLaunchTokenEndpoint(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(100, 1, "claude", "claude")
	e.Proc(101, 100, "vecnet", "vecnet")
	lead := e.Hook(101, localapi.HookRequest{Client: "claude", Event: "session-start", SessionID: localA})

	auditBefore := e.Count(`SELECT count(*) FROM audit`)
	var got localapi.LaunchToken
	if code := e.Post(101, localapi.CallerShell, "/v1/local/launch-token", struct{}{}, &got); code != 200 {
		t.Fatalf("status %d", code)
	}
	if got.API != 1 || !localapi.ValidLaunchToken(got.Token) {
		t.Fatalf("got %+v", got)
	}
	wantExpires := envelope.FormatTime(e.Clock.Now().Add(time.Hour))
	if got.ExpiresAt != wantExpires {
		t.Fatalf("expires_at %s, want %s", got.ExpiresAt, wantExpires)
	}
	wantCreated := envelope.FormatTime(e.Clock.Now())
	if n := e.Count(`SELECT count(*) FROM local_launch_tokens
		WHERE token_hash = ? AND parent_peer_id = ? AND created_at = ? AND expires_at = ? AND used_at IS NULL`,
		auth.HashSecret(got.Token), lead.Peer, wantCreated, wantExpires); n != 1 {
		t.Fatalf("%d rows hold the hash", n)
	}
	if n := e.Count(`SELECT count(*) FROM local_launch_tokens WHERE token_hash = ?`, got.Token); n != 0 {
		t.Fatalf("clear token was stored")
	}
	if after := e.Count(`SELECT count(*) FROM audit`); after != auditBefore {
		t.Fatalf("%d audit rows written, want 0", after-auditBefore)
	}
	var noGet localapi.Error
	if code := e.Post(101, localapi.CallerShell, "/v1/local/launch-token", nil, &noGet); code != 404 || noGet.Code != "not_found" {
		t.Fatalf("GET: %d %+v", code, noGet)
	}

	// A Claude teammate resolves to its lead and gets a token belonging to its lead.
	e.Proc(150, 1, "claude", "claude", "--agent-id", "mate-1", "--parent-session-id", localA)
	e.Proc(151, 150, "vecnet", "vecnet")
	var mateTok localapi.LaunchToken
	if code := e.Post(151, localapi.CallerShell, "/v1/local/launch-token", struct{}{}, &mateTok); code != 200 {
		t.Fatalf("teammate status %d", code)
	}
	if mateTok.API != 1 || !localapi.ValidLaunchToken(mateTok.Token) || mateTok.Token == got.Token {
		t.Fatalf("teammate got %+v", mateTok)
	}
	if n := e.Count(`SELECT count(*) FROM local_launch_tokens WHERE token_hash = ? AND parent_peer_id = ? AND used_at IS NULL`,
		auth.HashSecret(mateTok.Token), lead.Peer); n != 1 {
		t.Fatalf("%d rows hold teammate's lead token", n)
	}

	// An agy session on screen also gets a token for its peer.
	e.Proc(300, 1, "agy", "agy")
	e.Proc(301, 300, "vecnet", "vecnet")
	e.AgyLock(300, localC)
	agySession := e.Hook(301, localapi.HookRequest{Client: "agy", Event: "prompt", SessionID: localC})
	var agyTok localapi.LaunchToken
	if code := e.Post(301, localapi.CallerShell, "/v1/local/launch-token", struct{}{}, &agyTok); code != 200 {
		t.Fatalf("agy status %d", code)
	}
	if agyTok.API != 1 || !localapi.ValidLaunchToken(agyTok.Token) {
		t.Fatalf("agy got %+v", agyTok)
	}
	if n := e.Count(`SELECT count(*) FROM local_launch_tokens WHERE token_hash = ? AND parent_peer_id = ? AND used_at IS NULL`,
		auth.HashSecret(agyTok.Token), agySession.Peer); n != 1 {
		t.Fatalf("%d rows hold agy token", n)
	}

	// Refused callers must return the matching error and store nothing.
	tokensBefore := e.Count(`SELECT count(*) FROM local_launch_tokens`)

	// Plain terminal -> 403 not_a_session.
	e.Proc(900, 1, "bash", "bash")
	e.Proc(901, 900, "vecnet", "vecnet")
	var refused localapi.Error
	if code := e.Post(901, localapi.CallerShell, "/v1/local/launch-token", struct{}{}, &refused); code != 403 ||
		refused.Code != "not_a_session" || refused.Message != localapi.TextNotASession {
		t.Fatalf("terminal: %d %+v", code, refused)
	}

	// Hidden agy conversation -> 409 hidden_conversation.
	refused = localapi.Error{}
	if code := e.Post(301, localapi.CallerAgyMCP(localB, localB), "/v1/local/launch-token", struct{}{}, &refused); code != 409 ||
		refused.Code != localapi.CodeHiddenConversation || refused.Message != localapi.TextHiddenConversation {
		t.Fatalf("hidden conversation: %d %+v", code, refused)
	}

	// Opted-out session -> 403 opted_out.
	e.Proc(400, 1, "claude", "claude")
	e.Proc(401, 400, "vecnet", "vecnet")
	if err := e.Service.Exclude(t.Context(), 401, localapi.ExcludeRequest{Client: "claude", SessionID: localB}); err != nil {
		t.Fatal(err)
	}
	refused = localapi.Error{}
	if code := e.Post(401, localapi.CallerShell, "/v1/local/launch-token", struct{}{}, &refused); code != 403 ||
		refused.Code != localapi.CodeOptedOut || refused.Message != localapi.TextOptedOut {
		t.Fatalf("opted out: %d %+v", code, refused)
	}

	// Unregistered session -> 409 session_not_registered.
	e.Proc(500, 1, "claude", "claude")
	e.Proc(501, 500, "vecnet", "vecnet")
	refused = localapi.Error{}
	if code := e.Post(501, localapi.CallerShell, "/v1/local/launch-token", struct{}{}, &refused); code != 409 ||
		refused.Code != localapi.CodeSessionNotRegistered || refused.Message != localapi.TextSessionNotRegistered {
		t.Fatalf("unregistered: %d %+v", code, refused)
	}

	// Unknown caller -> 403 caller_unknown.
	refused = localapi.Error{}
	if code := e.Post(101, localapi.CallerNone, "/v1/local/launch-token", struct{}{}, &refused); code != 403 ||
		refused.Code != localapi.CodeCallerUnknown || refused.Message != localapi.TextCallerUnknown {
		t.Fatalf("unknown caller: %d %+v", code, refused)
	}

	// Malformed JSON body -> 400 invalid_body.
	refused = localapi.Error{}
	if code := e.Post(101, localapi.CallerShell, "/v1/local/launch-token", []int{}, &refused); code != 400 ||
		refused.Code != localapi.CodeInvalidBody {
		t.Fatalf("bad body: %d %+v", code, refused)
	}

	if after := e.Count(`SELECT count(*) FROM local_launch_tokens`); after != tokensBefore {
		t.Fatalf("refused calls stored %d tokens, want 0", after-tokensBefore)
	}

	// A hook with a well-formed unknown launch_token still registers.
	e.Proc(600, 1, "claude", "claude")
	e.Proc(601, 600, "vecnet", "vecnet")
	unknownToken := "vn_launch_" + strings.Repeat("A", 43)
	var hookResp localapi.HookResponse
	if code := e.Post(601, localapi.CallerNone, "/v1/local/hook", localapi.HookRequest{
		Client: "claude", Event: "session-start", Source: "startup",
		SessionID: "dddddddd-0000-4000-8000-000000000004", LaunchToken: unknownToken,
	}, &hookResp); code != 200 || !hookResp.Registered {
		t.Fatalf("hook with unknown launch_token: %d %+v", code, hookResp)
	}
}
