//go:build linux

package cli

import (
	"bufio"
	"bytes"
	"context"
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
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"

	"github.com/XertroV/vecnet/internal/buildinfo"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/testhub"
)

const (
	idA = "aaaaaaaa-0000-4000-8000-000000000001"
	idB = "bbbbbbbb-0000-4000-8000-000000000002"
)

// localEnv is the environment of a user with this home. What selects a profile
// or a Codex thread for other commands leads nowhere here.
func localEnv(home string) map[string]string {
	return map[string]string{
		"HOME": home, "VECNET_PROFILE": "nobody", "VECNET_CONFIG": "/dev/null/config.toml", "CODEX_THREAD_ID": "nothing",
		"XDG_DATA_HOME": "/dev/null", "XDG_CONFIG_HOME": "/dev/null", "XDG_CACHE_HOME": "/dev/null",
	}
}

// localRun runs `vecnet local` for the user of p and wants this exit code. It
// returns stdout for 0 and stderr for others; the other one must be empty.
func localRun(t *testing.T, p localapi.Paths, stdin string, code int, args ...string) string {
	t.Helper()
	env := localEnv(p.Home)
	var out, errs bytes.Buffer
	got := RunContext(context.Background(), append([]string{"local"}, args...), strings.NewReader(stdin), &out, &errs,
		func(k string) string { return env[k] })
	text, other := out.String(), errs.String()
	if code != 0 {
		text, other = other, text
	}
	if got != code || other != "" {
		t.Fatalf("vecnet local %.200q: exit %d, want %d\nstdout: %.2000s\nstderr: %.2000s", args, got, code, out.String(), errs.String())
	}
	return text
}

// localSession starts an idle Claude session in process pid.
func localSession(e *testhub.LocalEnv, pid int, id string) {
	e.Proc(pid, 1, "claude")
	e.ClaudeRow(pid, id, "idle")
	e.Hook(pid, localapi.HookRequest{Client: "claude", Event: "session-start", Source: "startup", SessionID: id, Cwd: "/work/app"})
}

// localPair is a hub with the sessions idA in process 100 and idB in 200. local
// runs a command below the process that e.Self named last, which is 100 at first.
func localPair(t *testing.T) (e *testhub.LocalEnv, local func(t *testing.T, code int, args ...string) string) {
	t.Helper()
	e = testhub.StartLocal(t)
	localSession(e, 100, idA)
	localSession(e, 200, idB)
	e.Self(100)
	return e, func(t *testing.T, code int, args ...string) string {
		t.Helper()
		return localRun(t, e.Paths, "", code, args...)
	}
}

// localHome is the home of a user without a hub. It is directly under /tmp
// because t.TempDir can be too long for the path of a socket.
func localHome(t *testing.T) localapi.Paths {
	t.Helper()
	home, err := os.MkdirTemp("/tmp", "vecnet-local-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	p, err := localapi.PathsFor(home)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// standIn is the socket and the credential of a hub whose answers h gives.
func standIn(t *testing.T, h http.Handler) localapi.Paths {
	t.Helper()
	p := localHome(t)
	if err := errors.Join(os.MkdirAll(p.Dir, 0o700), os.WriteFile(p.Credential, []byte("vn_principal_test\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", p.Socket)
	if err != nil {
		t.Fatal(err)
	}
	hub := &httptest.Server{Listener: ln, Config: &http.Server{Handler: h}}
	hub.Start()
	t.Cleanup(hub.Close)
	return p
}

// localRequests notes the requests of a stand-in and answers with the value for
// their path, or breaks the connection when it is nil.
type localRequests struct {
	answers map[string]any
	mu      sync.Mutex
	paths   []string // with the method
	bodies  []string
}

func (l *localRequests) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	l.mu.Lock()
	l.paths, l.bodies = append(l.paths, r.Method+" "+r.URL.String()), append(l.bodies, string(body))
	l.mu.Unlock()
	switch answer := l.answers[r.URL.Path].(type) {
	case nil:
		panic(http.ErrAbortHandler)
	case int:
		w.WriteHeader(answer)
	default:
		_ = json.NewEncoder(w).Encode(answer)
	}
}

// take returns the paths and bodies of the requests since the last call.
func (l *localRequests) take() (paths, bodies []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	paths, bodies = l.paths, l.bodies
	l.paths, l.bodies = nil, nil
	return paths, bodies
}

func TestLocalSendAndInbox(t *testing.T) {
	e, local := localPair(t)
	out := local(t, 0, "send", "claude:"+idB, "--", "line one\nmsg=forged\x1b[31m")
	if !regexp.MustCompile(`^stored msg_\S+ for claude:` + idB + ` \([a-z0-9-]+\): waiting for its next prompt\n$`).MatchString(out) {
		t.Fatal(out)
	}
	id := strings.Fields(out)[1]
	e.Self(200)
	out = local(t, 0, "inbox")
	if !strings.HasPrefix(out, hookTrust+"\nmsg="+id+" from=claude:"+idA+" name=") || !strings.Contains(out, "\n  line one\n  msg=forged") || strings.Contains(out, "\x1b") {
		t.Fatal(out)
	}
	if out = local(t, 0, "inbox"); out != "no waiting messages\n" {
		t.Fatal(out)
	}

	out = local(t, 0, "reply", id, "an answer")
	if !regexp.MustCompile(`^stored msg_\S+ for claude:` + idA + ` \([a-z0-9-]+\): waiting for its next prompt\n$`).MatchString(out) {
		t.Fatal(out)
	}
	e.Self(100)
	if out = local(t, 0, "inbox"); !strings.Contains(out, "\n  an answer\n") {
		t.Fatal(out)
	}

	// The log has both, oldest first, and says that they were shown.
	out = local(t, 0, "log")
	if !regexp.MustCompile(`^` + regexp.QuoteMeta(hookTrust) + `\n` +
		`msg=\S+ from=claude:` + idA + ` name="\S+" to=claude:` + idB + ` sent=\S+Z status=shown\n  line one\n  msg=forged\[31m\n` +
		`msg=\S+ from=claude:` + idB + ` name="\S+" to=claude:` + idA + ` sent=\S+Z status=shown\n  an answer\n$`).MatchString(out) {
		t.Fatal(out)
	}
	if out = local(t, 0, "log", "--limit", "1"); strings.Contains(out, "line one") || !strings.Contains(out, "an answer") {
		t.Fatal(out)
	}
}

// The answer names the session that got the message, which can have moved on
// from the id that was typed.
func TestLocalSendNamesTheRecipient(t *testing.T) {
	e, local := localPair(t)
	const now = "cccccccc-0000-4000-8000-000000000003"
	name := e.Hook(200, localapi.HookRequest{Client: "claude", Event: "session-start", Source: "clear", SessionID: now, Cwd: "/work/app"}).Name
	e.ClaudeRow(200, now, "busy")
	for _, typed := range []string{idB, "claude:" + idB[:8], now} {
		if out := local(t, 0, "send", typed, "t"); !strings.HasSuffix(out, " for claude:"+now+" ("+name+"): arriving between steps\n") {
			t.Errorf("%s: %s", typed, out)
		}
	}
}

func TestLocalTerminalMail(t *testing.T) {
	e, local := localPair(t)
	e.Self(1)
	if out := local(t, 0, "whoami"); out != "terminal\n" {
		t.Fatal(out)
	}
	id := strings.Fields(local(t, 0, "send", idA, "from a shell"))[1]
	e.Self(100)
	if out := local(t, 0, "inbox"); !strings.Contains(out, " from=terminal ") || !strings.Contains(out, "\n  from a shell\n") {
		t.Fatal(out)
	}
	if out := local(t, 0, "reply", id, "an answer"); !strings.HasSuffix(out, " for terminal (terminal): waiting for its next prompt\n") {
		t.Fatal(out)
	}
	local(t, 0, "send", "terminal", "something new")
	e.Self(200)
	if out := local(t, 0, "inbox"); out != "no waiting messages\n" {
		t.Fatal(out)
	}
	e.Self(1)
	out := local(t, 0, "inbox")
	if first, second := strings.Index(out, "\n  an answer\n"), strings.Index(out, "\n  something new\n"); first < 0 || second < first {
		t.Fatal(out)
	}
	if out := local(t, 0, "inbox"); out != "no waiting messages\n" {
		t.Fatal(out)
	}
}

func TestLocalCommandsSend(t *testing.T) {
	sent := localapi.SendResponse{API: 1, MessageID: "msg_1", ThreadID: "thr_1", To: "agy:b", ToName: "quiet-lantern-m2d7", Stored: true, Next: "waking"}
	hub := &localRequests{answers: map[string]any{"/v1/local/send": sent, "/v1/local/reply": sent}}
	p := standIn(t, hub)

	if out := localRun(t, p, "", 0, "send", "agy:b", "t", "--hold"); out != "stored msg_1 for agy:b (quiet-lantern-m2d7): waking\n" {
		t.Error(out)
	}
	localRun(t, p, "", 0, "send", "agy:b", "t")
	localRun(t, p, "typed\nin", 0, "send", "agy:b", "-")
	localRun(t, p, "", 0, "reply", "msg_0", "t", "--hold")
	keys := map[string]bool{}
	_, bodies := hub.take()
	for i, want := range []string{
		`{"to":"agy:b","text":"t","hold":true,"key":""}`, `{"to":"agy:b","text":"t","hold":false,"key":""}`,
		`{"to":"agy:b","text":"typed\nin","hold":false,"key":""}`, `{"message_id":"msg_0","text":"t","hold":true,"key":""}`,
	} {
		key := regexp.MustCompile(`"key":"(\w+)"`).FindStringSubmatch(bodies[i])
		if key == nil || keys[key[1]] {
			t.Fatalf("no key of its own: %s", bodies[i])
		}
		keys[key[1]] = true
		if got := strings.Replace(bodies[i], key[1], "", 1); got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
	}
	out := localRun(t, p, "", 0, "send", "agy:b", "t", "--json")
	if want, _ := json.Marshal(sent); out != string(want)+"\n" {
		t.Error(out)
	}

	hub.take()
	for _, args := range [][]string{
		{"send", "x", "t", "--net", "p"}, {"send", "x", "t", "--as", "x"}, {"send", "x", "t", "--as", ""},
		{"send", "x"}, {"send", "x", "two", "words"}, {"send", "x", "t", "--wake"}, {"reply", "msg_1"},
		{"inbox", "x"}, {"sessions", "x"}, {"whoami", "x"}, {"status", "x"}, {"log", "x"},
		{"log", "--limit", "501"}, {"log", "--limit", "0"}, {"log", "--limit", "many"},
		{}, {"nothing"}, {"mcp"}, {"mcp", "--client", "codex"}, {"mcp", "--client", ""}, {"mcp", "--client", "claude", "x"},
	} {
		localRun(t, p, "", 1, args...)
	}
	if out := localRun(t, p, "", 1, "send", "x", "t", "--net", "p"); out != "vecnet: vecnet local uses no profile; leave out --net and --as\n" {
		t.Error(out)
	}
	for _, args := range [][]string{{"mcp"}, {"mcp", "--client", "codex"}} {
		if out := localRun(t, p, "", 1, args...); out != "vecnet: local mcp: --client must be claude or agy\n" {
			t.Errorf("%q: %s", args, out)
		}
	}
	const diff = "--- a/retry.py\n+++ b/retry.py\n@@ -1 +1 @@\n-x\n+y"
	for form, args := range map[string][]string{"send <address>": {"send", "agy:b", diff}, "reply <message_id>": {"reply", "msg_0", diff, "--hold"}} {
		want := "vecnet: local " + args[0] + ": unknown flag --- a/retry.py +++ b/retry.py @@ -1 +1 @@ -x +y. If this is the text, put -- before it, after all flags: vecnet local " + form + " -- \"text\"\n"
		if out := localRun(t, p, "", 1, args...); out != want {
			t.Errorf("got  %q\nwant %q", out, want)
		}
	}
	if out := localRun(t, p, "", 1, "send", "agy:b", "--"+strings.Repeat("-\n", 5000)); len(out) > 300 || !strings.Contains(out, "put -- before it") {
		t.Errorf("%d bytes: %.300q", len(out), out)
	}
	for _, args := range [][]string{{"send", "agy:b", "--"}, {"reply", "msg_0", "--", "--x", "--hold"}} {
		if out := localRun(t, p, "", 1, args...); !strings.HasPrefix(out, "vecnet: usage: vecnet local "+args[0]+" <") || !strings.Contains(out, "put -- before a text that begins with -- or is -h, after all flags") {
			t.Errorf("%q: %s", args, out)
		}
	}
	if out := localRun(t, p, "", 1, "nothing"); !strings.HasPrefix(out, `vecnet: local: unknown command "nothing"`) {
		t.Error(out)
	}
	if paths, _ := hub.take(); len(paths) != 0 {
		t.Errorf("usage errors made requests: %q", paths)
	}
	localRun(t, p, "", 0, "send", "agy:b", "--hold", "--", diff)
	localRun(t, p, "", 0, "reply", "msg_0", "--hold", "--", diff)
	localRun(t, p, "", 0, "send", "agy:b", "--", "-h")
	localRun(t, p, "", 0, "reply", "msg_0", "--", "-h")
	_, bodies = hub.take()
	text, _ := json.Marshal(diff)
	for _, body := range bodies[:2] {
		if !strings.Contains(body, `"text":`+string(text)+`,"hold":true`) {
			t.Error(body)
		}
	}
	for _, body := range bodies[2:] {
		if !strings.Contains(body, `"text":"-h"`) {
			t.Error(body)
		}
	}
}

func TestLocalCommandsSendOnce(t *testing.T) {
	hub := &localRequests{}
	p := standIn(t, hub)
	for _, args := range [][]string{{"send", "agy:b", "t"}, {"reply", "msg_1", "t"}} {
		if out := localRun(t, p, "", 2, args...); out != "vecnet: "+localapi.TextSendUnsure+"\n" {
			t.Error(out)
		}
		if _, bodies := hub.take(); len(bodies) != 2 || bodies[0] != bodies[1] || !strings.Contains(bodies[0], `"key":"`) {
			t.Errorf("%s: %q", args[0], bodies)
		}
	}

	limit := localCallTime
	localCallTime = 2 * time.Second
	t.Cleanup(func() { localCallTime = limit })
	var asked atomic.Int32
	silent := standIn(t, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		_, _ = io.Copy(io.Discard, r.Body) // the server notices a closed connection only after this
		<-r.Context().Done()
	}))
	if out := localRun(t, silent, "", 2, "send", "agy:b", "t"); out != "vecnet: "+localapi.TextSendUnsure+"\n" {
		t.Error(out)
	}
	// On a busy machine the stand-in can be behind the command.
	for end := time.Now().Add(10 * time.Second); asked.Load() < 2 && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	if n := asked.Load(); n != 2 {
		t.Errorf("%d requests, want 2", n)
	}
	if out := localRun(t, silent, "", 2, "sessions"); out != "vecnet: "+localapi.TextHubDown+"\n" {
		t.Error(out)
	}
}

func TestLocalCommandsWithoutAHub(t *testing.T) {
	down := "vecnet: " + localapi.TextHubDown + "\n"
	p := localHome(t)
	for _, args := range [][]string{{"sessions"}, {"send", idA, "t"}, {"reply", "msg_1", "t"}, {"inbox"}, {"whoami"}, {"log"}} {
		if out := localRun(t, p, "", 2, args...); out != down {
			t.Errorf("%s without a credential: %s", args[0], out)
		}
	}
	// The others send people to status, so it has to name something else.
	for _, args := range [][]string{{"status"}, {"status", "--json"}} {
		if out := localRun(t, p, "", 2, args...); out != "vecnet: "+localapi.TextNotEnabled+"\n" {
			t.Errorf("%q before enable: %s", args, out)
		}
	}
	if err := errors.Join(os.MkdirAll(p.Dir, 0o700), os.WriteFile(p.Credential, []byte("vn_principal_test\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"sessions"}, {"send", idA, "t"}} {
		if out := localRun(t, p, "", 2, args...); out != down {
			t.Errorf("%s without a socket: %s", args[0], out)
		}
	}

	// A sandbox lets a shell read the credential and not open the socket.
	ln, err := net.Listen("unix", p.Socket)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err := os.Chmod(p.Socket, 0); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		for _, args := range [][]string{{"sessions"}, {"send", idA, "t"}, {"reply", "msg_1", "t"}, {"inbox"}, {"whoami"}, {"log"}, {"status"}} {
			if out := localRun(t, p, "", 2, args...); out != "vecnet: "+localapi.TextHubBlocked+"\n" {
				t.Errorf("%s with a socket that may not be opened: %s", args[0], out)
			}
		}
	}

	localHubOS = "windows"
	t.Cleanup(func() { localHubOS = "linux" })
	for _, args := range [][]string{{"sessions"}, {"send", idA, "t"}, {"mcp", "--client", "claude"}} {
		if out := localRun(t, localapi.Paths{Home: `C:\Users\u`}, "", 2, args...); out != "vecnet: "+localapi.TextNeedsLinux+"\n" {
			t.Errorf("%s on Windows: %s", args[0], out)
		}
	}
}

func TestLocalCommandsRefusals(t *testing.T) {
	e, local := localPair(t)
	ids := []string{"dddddddd-0000-4000-8000-000000000004", "dddddddd-0000-4000-8000-000000000005"}
	localSession(e, 400, ids[0])
	localSession(e, 500, ids[1])
	lines := strings.Split(strings.TrimSuffix(local(t, 2, "send", "dddddddd", "t"), "\n"), "\n")
	if len(lines) != 3 || lines[0] != "vecnet: "+localapi.TextAmbiguousAddress {
		t.Fatalf("%q", lines)
	}
	slices.Sort(lines[1:])
	for i, pid := range []int{400, 500} {
		if !regexp.MustCompile(fmt.Sprintf(`^  claude:%s \([a-z0-9-]+\)  idle  pid=%d  dir=/work/\w+$`, ids[i], pid)).MatchString(lines[i+1]) {
			t.Error(lines[i+1])
		}
	}
	for want, args := range map[string][]string{
		localapi.TextUnknownAddress: {"send", "claude:none", "t"},
		localapi.TextSelfAddress:    {"send", idA, "t"},
		"text must not be blank":    {"send", idB, " "},
	} {
		if out := local(t, 2, args...); out != "vecnet: "+want+"\n" {
			t.Errorf("%q: %s", args, out)
		}
	}
	if n := e.Count(`SELECT count(*) FROM messages`); n != 0 {
		t.Errorf("%d messages were stored", n)
	}

	broken := standIn(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":{"code":"internal","message":"internal","details":{}}}`)
	}))
	if out := localRun(t, broken, "", 2, "whoami"); out != "vecnet: "+localapi.TextHubFailed+"\n" {
		t.Error(out)
	}
}

// docs/connectors/local.md says which commands a session with VECNET_LOCAL=0 still has.
func TestLocalCommandsOptedOut(t *testing.T) {
	e, local := localPair(t)
	id := strings.Fields(local(t, 0, "send", idB, "between others"))[1]
	localSession(e, 300, "cccccccc-0000-4000-8000-000000000003")
	if err := e.Service.Exclude(context.Background(), 300, localapi.ExcludeRequest{Client: "claude", SessionID: "cccccccc-0000-4000-8000-000000000003"}); err != nil {
		t.Fatal(err)
	}
	e.Self(300)
	for _, args := range [][]string{{"whoami"}, {"send", idA, "t"}, {"reply", id, "t"}, {"inbox"}, {"sessions"}, {"log"}, {"launch-token"}} {
		if out := local(t, 2, args...); out != "vecnet: "+localapi.TextOptedOut+"\n" {
			t.Errorf("%s: %s", args[0], out)
		}
	}
	if out := local(t, 0, "status"); !strings.Contains(out, "local hub ") {
		t.Errorf("status: %s", out)
	}
}

func TestLocalCommandsInbox(t *testing.T) {
	send := func(t *testing.T, e *testhub.LocalEnv, text string) {
		t.Helper()
		localRun(t, e.Paths, text, 0, "send", idB, "-")
	}
	t.Run("four messages", func(t *testing.T) {
		e, local := localPair(t)
		for _, letter := range []string{"a", "b", "c", "d"} {
			send(t, e, strings.Repeat(letter, 10_000))
		}
		e.Self(200)
		for i, want := range []string{"ab", "cd"} {
			out := local(t, 0, "inbox")
			for _, letter := range []string{"a", "b", "c", "d"} {
				if strings.Contains(out, "\n  "+strings.Repeat(letter, 10_000)+"\n") != strings.Contains(want, letter) {
					t.Errorf("run %d: %s is missing or too early", i+1, letter)
				}
			}
			if len(out) >= 24<<10 {
				t.Errorf("run %d: %d bytes", i+1, len(out))
			}
			if strings.HasSuffix(out, "\n(+2 more. Run this again.)\n") != (i == 0) || strings.Contains(out, " more. ") != (i == 0) {
				t.Errorf("run %d ends with %q", i+1, out[len(out)-60:])
			}
			if n := e.Count(`SELECT count(*) FROM local_shown WHERE full = 1`); n != 2*(i+1) {
				t.Errorf("run %d: %d messages are marked as shown", i+1, n)
			}
		}
	})

	t.Run("line breaks count", func(t *testing.T) {
		e, local := localPair(t)
		send(t, e, "first")
		send(t, e, "x"+strings.Repeat("\n", 9_000)+"y") // 27,000 bytes when it is indented
		e.Self(200)
		if out := local(t, 0, "inbox"); !strings.HasSuffix(out, "\n  first\n(+1 more. Run this again.)\n") {
			t.Errorf("%.300s", out)
		}
	})

	t.Run("a long message", func(t *testing.T) {
		e, local := localPair(t)
		text := strings.Repeat("0123456789", 4_000)
		send(t, e, text)
		send(t, e, "second")
		e.Self(200)
		out := local(t, 0, "inbox")
		id := regexp.MustCompile(`\nmsg=(\S+) `).FindStringSubmatch(out)
		if id == nil || !strings.HasSuffix(out, "\n  "+text+"\nThis is long. If your client shortened it, read the file it names, or use vecnet_thread "+id[1]+".\n(+1 more. Run this again.)\n") {
			t.Fatalf("%.300s", out)
		}
		if out = local(t, 0, "inbox"); !strings.HasSuffix(out, "\n  second\n") {
			t.Errorf("%.300s", out)
		}
	})

	t.Run("nothing is shown when stdout fails", func(t *testing.T) {
		e, local := localPair(t)
		send(t, e, "keep me")
		e.Self(200)
		env := localEnv(e.Paths.Home)
		var errs bytes.Buffer
		if code := RunContext(context.Background(), []string{"local", "inbox"}, strings.NewReader(""), brokenWriter{}, &errs,
			func(k string) string { return env[k] }); code != 1 || !strings.Contains(errs.String(), "no space left") {
			t.Errorf("exit %d: %s", code, errs.String())
		}
		if out := local(t, 0, "inbox"); !strings.Contains(out, "\n  keep me\n") {
			t.Error(out)
		}
	})

	t.Run("json", func(t *testing.T) {
		e, local := localPair(t)
		send(t, e, "one")
		e.Self(200)
		var box localapi.Inbox
		if err := json.Unmarshal([]byte(local(t, 0, "inbox", "--json")), &box); err != nil || len(box.Messages) != 1 || box.Messages[0].Text != "one" {
			t.Errorf("%v: %+v", err, box)
		}
		if out := local(t, 0, "inbox", "--json"); !strings.Contains(out, `"messages":[]`) {
			t.Error(out)
		}
	})

	// Ctrl-C after the messages were printed must not bring them again.
	for _, args := range [][]string{{"local", "inbox"}, {"local", "inbox", "--json"}} {
		t.Run("a signal after the print: "+strings.Join(args[1:], " "), func(t *testing.T) {
			e, local := localPair(t)
			send(t, e, "printed")
			e.Self(200)
			env := localEnv(e.Paths.Home)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var out, errs bytes.Buffer
			code := RunContext(ctx, args, strings.NewReader(""), writerFunc(func(p []byte) (int, error) {
				defer cancel()
				return out.Write(p)
			}), &errs, func(k string) string { return env[k] })
			if code != 0 || !strings.Contains(out.String(), "printed") || errs.Len() != 0 || ctx.Err() == nil {
				t.Errorf("exit %d\n%s\n%s", code, out.String(), errs.String())
			}
			if out := local(t, 0, "inbox"); out != "no waiting messages\n" {
				t.Error(out)
			}
		})
	}

	// A message whose full text is lost comes again every time. Many of them must
	// not keep the others out.
	t.Run("cut messages", func(t *testing.T) {
		box := localapi.Inbox{API: 1, Peer: "peer_1", Lease: "b1"}
		for i := range 8 {
			box.Messages = append(box.Messages, localapi.Message{MessageID: fmt.Sprintf("msg_cut%d", i), DeliveryID: fmt.Sprintf("dly_cut%d", i), Text: strings.Repeat("x", 4_000), Truncated: true, Status: "cut"})
		}
		box.Messages = append(box.Messages, localapi.Message{MessageID: "msg_whole", DeliveryID: "dly_whole", Text: "whole", Status: "waiting"})
		hub := &localRequests{answers: map[string]any{"/v1/local/inbox": box, "/v1/local/shown": http.StatusNoContent}}
		out := localRun(t, standIn(t, hub), "", 0, "inbox")
		if !strings.Contains(out, "\n  whole\n") || !strings.Contains(out, "msg=msg_cut0 ") || !strings.Contains(out, " cut=true\n") {
			t.Errorf("%.300s", out)
		}
		if !strings.HasSuffix(out, "\n(+3 more did not fit: msg_cut5 msg_cut6 msg_cut7. Read them with vecnet_thread, or see vecnet local log --limit 500.)\n") || len(out) >= 24<<10 {
			t.Errorf("%d bytes, ending with %q", len(out), out[len(out)-200:])
		}
		var shown localapi.ShownRequest
		_, bodies := hub.take()
		if err := json.Unmarshal([]byte(bodies[len(bodies)-1]), &shown); err != nil || shown.Peer != "peer_1" || shown.Lease != "b1" {
			t.Fatalf("%v: %+v", err, shown)
		}
		if printed := strings.Count(out, "\nmsg="); len(shown.Items) != printed {
			t.Errorf("%d messages are reported, %d printed", len(shown.Items), printed)
		}
		for _, item := range shown.Items {
			if item.Full != (item.DeliveryID == "dly_whole") {
				t.Errorf("reported as %+v", item)
			}
		}
	})

	// The hub's answer has room for the start of eight lost texts, always of the
	// oldest. An agent runs the command for as long as it says so: that must end,
	// and must have named every message.
	for _, name := range []string{"new", "cut by hooks before"} {
		t.Run("many lost texts, "+name, func(t *testing.T) {
			e, local := localPair(t)
			var ids []string
			for range 12 {
				ids = append(ids, strings.Fields(localRun(t, e.Paths, strings.Repeat("x", 6_000), 0, "send", idB, "-"))[1])
			}
			for name != "new" {
				r := e.Hook(200, localapi.HookRequest{Client: "claude", Event: "prompt", SessionID: idB, Cwd: "/work/app"})
				if len(r.Messages) == 0 {
					break
				}
				shown := localapi.ShownRequest{Peer: r.Peer, Lease: r.Lease}
				for _, m := range r.Messages {
					shown.Items = append(shown.Items, localapi.ShownItem{DeliveryID: m.DeliveryID})
				}
				if err := e.Service.Shown(context.Background(), shown); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.RemoveAll(filepath.Join(e.Paths.Dir, "blobs", "sha256")); err != nil {
				t.Fatal(err)
			}
			for _, letter := range []string{"a", "b", "c", "d"} {
				send(t, e, strings.Repeat(letter, 10_000))
			}
			e.Self(200)
			var all string
			for run := 1; ; run++ {
				out := local(t, 0, "inbox")
				if len(out) >= 24<<10 {
					t.Errorf("run %d: %d bytes", run, len(out))
				}
				all += out
				if !strings.Contains(out, "Run this again.") {
					break
				}
				if run == 5 {
					t.Fatalf("run %d still ends with %q", run, out[len(out)-60:])
				}
			}
			for _, id := range ids {
				if !strings.Contains(all, id) {
					t.Errorf("%s was never named", id)
				}
			}
			for _, letter := range []string{"a", "b", "c", "d"} {
				if n := strings.Count(all, "\n  "+strings.Repeat(letter, 10_000)+"\n"); n != 1 {
					t.Errorf("%s was printed %d times", letter, n)
				}
			}
		})
	}

	t.Run("the log names the rest", func(t *testing.T) {
		mail := func(id, to, status string) localapi.Message {
			return localapi.Message{MessageID: id, To: to, Text: "x", Truncated: true, Status: status}
		}
		box := localapi.Inbox{API: 1, Peer: "peer_1", Lease: "b1", More: 2, Messages: []localapi.Message{mail("msg_1", "agy:b", "cut")}}
		log := localapi.Log{API: 1, Messages: []localapi.Message{
			mail("msg_read", "agy:b", "shown"), mail("msg_1", "agy:b", "cut"), mail("msg_2", "agy:b", "cut"),
			mail("msg_other", "agy:c", "waiting"), mail("msg_3", "agy:b", "waiting"), mail("msg_later", "agy:b", "waiting"),
		}}
		hub := &localRequests{answers: map[string]any{"/v1/local/inbox": box, "/v1/local/shown": http.StatusNoContent, "/v1/local/log": log}}
		p := standIn(t, hub)
		const end = ". Read them with vecnet_thread, or see vecnet local log --limit 500.)\n"
		if out := localRun(t, p, "", 0, "inbox"); !strings.HasSuffix(out, " cut=true\n  x\n(+2 more did not fit: msg_2 msg_3"+end) {
			t.Error(out)
		}
		if paths, _ := hub.take(); !slices.Equal(paths, []string{"GET /v1/local/inbox", "GET /v1/local/log?limit=500", "POST /v1/local/shown"}) {
			t.Error(paths)
		}
		delete(hub.answers, "/v1/local/log")
		if out := localRun(t, p, "", 0, "inbox"); !strings.HasSuffix(out, " cut=true\n  x\n(+2 more did not fit"+end) {
			t.Error(out)
		}
	})

	// The next run brings more, so there is nothing to look up.
	t.Run("no log beside a whole message", func(t *testing.T) {
		box := localapi.Inbox{API: 1, Peer: "peer_1", Lease: "b1", More: 2, Messages: []localapi.Message{
			{MessageID: "msg_1", To: "agy:b", Text: "x", Truncated: true}, {MessageID: "msg_2", To: "agy:b", Text: "whole"},
		}}
		hub := &localRequests{answers: map[string]any{"/v1/local/inbox": box, "/v1/local/shown": http.StatusNoContent, "/v1/local/log": localapi.Log{API: 1}}}
		p := standIn(t, hub)
		if out := localRun(t, p, "", 0, "inbox"); !strings.HasSuffix(out, "\n(+2 more. Run this again.)\n") {
			t.Error(out)
		}
		if paths, _ := hub.take(); !slices.Equal(paths, []string{"GET /v1/local/inbox", "POST /v1/local/shown"}) {
			t.Error(paths)
		}
	})

	// The hub may have taken a report whose answer is lost, so the warning must not
	// promise the messages again.
	t.Run("the answer to the report is lost", func(t *testing.T) {
		box := localapi.Inbox{API: 1, Peer: "peer_1", Lease: "b1", Messages: []localapi.Message{{MessageID: "msg_1", DeliveryID: "dly_1", Text: "one"}}}
		hub := &localRequests{answers: map[string]any{"/v1/local/inbox": box}}
		p := standIn(t, hub)
		env := localEnv(p.Home)
		var out, errs bytes.Buffer
		code := RunContext(context.Background(), []string{"local", "inbox"}, strings.NewReader(""), &out, &errs, func(k string) string { return env[k] })
		if code != 0 || !strings.Contains(out.String(), "\n  one\n") || errs.String() != "vecnet: warning: these messages may come again: "+localapi.TextHubDown+"\n" {
			t.Errorf("exit %d\n%s\n%s", code, out.String(), errs.String())
		}
		if paths, bodies := hub.take(); len(paths) != 2 || paths[1] != "POST /v1/local/shown" || !strings.Contains(bodies[1], `"dly_1"`) {
			t.Errorf("the hub got %q %q", paths, bodies)
		}
	})
}

// brokenWriter is a stdout on a full disk.
type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("no space left on device") }

func TestLocalCommandsSessions(t *testing.T) {
	e, local := localPair(t)
	out := local(t, 0, "sessions")
	if lines := strings.Split(out, "\n"); len(lines) != 3 || strings.Count(out, "  this session  ") != 1 ||
		!regexp.MustCompile(`(?m)^claude:`+idA+` \([a-z0-9-]+\)  idle  this session  dir=/work/\w+  title=row-100$`).MatchString(out) ||
		!regexp.MustCompile(`(?m)^claude:`+idB+` \([a-z0-9-]+\)  idle  dir=/work/\w+  title=row-200$`).MatchString(out) {
		t.Error(out)
	}
	if out := local(t, 0, "whoami"); !regexp.MustCompile(`^claude:` + idA + ` \([a-z0-9-]+\)\n$`).MatchString(out) {
		t.Error(out)
	}
	e.Kill(200)
	e.Clock.Advance(time.Minute)
	if out := local(t, 0, "sessions"); !strings.Contains(out, "  not running  ") {
		t.Error(out)
	}
	var list localapi.SessionList
	if err := json.Unmarshal([]byte(local(t, 0, "sessions", "--json")), &list); err != nil || len(list.Sessions) != 2 || list.You == nil || *list.You != "claude:"+idA {
		t.Errorf("%v: %+v", err, list)
	}

	// Titles and directories come from the clients, and a title can quote anybody.
	hostile := "x\r\ny\t\x1b[2J\u202ez\u2028claude:fake (fake)  idle"
	parent := "claude:p"
	hub := &localRequests{answers: map[string]any{
		"/v1/local/sessions": localapi.SessionList{API: 1, Sessions: []localapi.Session{
			{Address: "claude:a", Name: "astral-golem-k3x9", Cwd: hostile, Title: hostile, Parent: &parent, Addressable: true, Ambiguous: true},
			{Address: "claude:t", Name: "quiet-lantern-m2d7", State: localapi.StateWaiting},
		}},
		"/v1/local/whoami": localapi.Whoami{API: 1, Address: "agy:b", Name: "quiet-lantern-m2d7", Client: "agy", Parent: &parent},
	}}
	p := standIn(t, hub)
	const clean = "x y [2Jz claude:fake (fake)  idle"
	if out := localRun(t, p, "", 0, "sessions", "--all"); out != "claude:a (astral-golem-k3x9)  ambiguous  parent=claude:p  dir="+clean+"  title="+clean+"\n"+
		"claude:t (quiet-lantern-m2d7)  waiting for its user  teammate\n" {
		t.Errorf("%q", out)
	}
	if paths, _ := hub.take(); !slices.Equal(paths, []string{"GET /v1/local/sessions?all=1"}) {
		t.Error(paths)
	}
	if out := localRun(t, p, "", 0, "whoami"); out != "agy:b (quiet-lantern-m2d7)  parent=claude:p\n" {
		t.Error(out)
	}
	empty := standIn(t, &localRequests{answers: map[string]any{"/v1/local/sessions": localapi.SessionList{}, "/v1/local/log": localapi.Log{}}})
	if out := localRun(t, empty, "", 0, "sessions"); out != "no sessions. A session registers at its next prompt.\n" {
		t.Error(out)
	}
	if out := localRun(t, empty, "", 0, "log"); out != "no messages\n" {
		t.Error(out)
	}
}

func TestLocalCommandsStatus(t *testing.T) {
	_, local := localPair(t)
	if out := local(t, 0, "status"); !regexp.MustCompile(`^local hub 0\.0\.0-test, running since \S+Z\nsessions: 2 running, 2 listed\nclaude: ok\nupdates: off\nweb: off \(listing is off\)\n$`).MatchString(out) {
		t.Error(out)
	}
	var st localapi.Status
	if err := json.Unmarshal([]byte(local(t, 0, "status", "--json")), &st); err != nil || st.Sessions.Running != 2 {
		t.Errorf("%v: %+v", err, st)
	}
	p := standIn(t, &localRequests{answers: map[string]any{"/v1/local/status": localapi.Status{
		API: 1, Version: "0.3.0", StartedAt: "2026-12-24T09:00:00.000Z",
		Formats:     map[string]string{"claude": "", "agy": localapi.TextUnsupportedVersion},
		ConfigError: "line 2", StorageError: "disk full",
	}}})
	if out := localRun(t, p, "", 0, "status"); out != "local hub 0.3.0, running since 2026-12-24T09:00:00.000Z\nsessions: 0 running, 0 listed\n"+
		"agy: unsupported version\nconfig error: line 2\nstorage error: disk full\n" {
		t.Error(out)
	}
}

// The server that a client starts. Its tools are tested in package localmcp.
func TestLocalMCP(t *testing.T) {
	e := testhub.StartLocal(t)
	localSession(e, 100, idA)
	e.Self(100)
	env := localEnv(e.Paths.Home)
	for _, end := range []string{"stdin", "context"} {
		t.Run(end, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stdin, toServer := io.Pipe()
			fromServer, stdout := io.Pipe()
			var errs bytes.Buffer
			done := make(chan int, 1)
			go func() {
				code := RunContext(ctx, []string{"local", "mcp", "--client", "claude"}, stdin, stdout, &errs, func(k string) string { return env[k] })
				stdin.Close() // if the server did not start, the test must not wait for it
				stdout.Close()
				done <- code
			}()
			lines := bufio.NewReader(fromServer)
			for i, call := range []struct{ request, want string }{
				{`"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}`, `"name":"vecnet-local"`},
				{`"method":"tools/call","params":{"name":"vecnet_sessions","arguments":{}}`, "claude:" + idA},
			} {
				if _, err := fmt.Fprintf(toServer, `{"jsonrpc":"2.0","id":%d,%s}`+"\n", i+1, call.request); err != nil {
					t.Fatal(err)
				}
				if line, err := lines.ReadString('\n'); err != nil || !json.Valid([]byte(line)) || !strings.Contains(line, call.want) {
					t.Fatalf("%v: %s", err, line)
				}
				if i == 0 {
					_, _ = io.WriteString(toServer, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n")
				}
			}
			if end == "stdin" {
				toServer.Close()
			} else {
				cancel()
			}
			rest, _ := io.ReadAll(lines)
			select {
			case code := <-done:
				if code != 0 || len(rest) != 0 || errs.Len() != 0 {
					t.Errorf("exit %d, then %q on stdout and %q on stderr", code, rest, errs.String())
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the server still runs")
			}
		})
	}
}

func TestLocalNameIsReserved(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // a hook install that is not refused would run the user's claude
	refused := "vecnet: " + localapi.TextReservedProfile + "\n"
	var asked atomic.Int32
	hub := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { asked.Add(1) }))
	defer hub.Close()
	const token = "vn_enrol_x"
	op := "[profiles.op]\nhub = \"" + hub.URL + "\"\nsecret = \"vn_operator_x\"\n"
	having := func(name string) string {
		return op + "[profiles." + name + "]\nhub = \"" + hub.URL + "\"\nsecret = \"vn_peer_x\"\n"
	}
	run := func(conf, want string, commands ...[]string) {
		t.Helper()
		dir := t.TempDir()
		t.Chdir(dir)
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(conf), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, args := range commands {
			code, out, errs := cliRunEnv(t, dir, token, map[string]string{"VECNET_LOCAL_MAINTENANCE": "0"}, args...)
			if code != 1 || out != "" || errs != want {
				t.Errorf("%q: exit %d\n%s\n%s", args, code, out, errs)
			}
		}
		files, err := os.ReadDir(dir)
		if raw, _ := os.ReadFile(filepath.Join(dir, "config.toml")); err != nil || len(files) != 1 || string(raw) != conf {
			t.Errorf("%v: files changed: %v\n%s", err, files, raw)
		}
	}
	for _, name := range []string{"local", "Local", "LOCAL"} {
		for _, conf := range []string{op, having(name)} {
			run(conf, refused,
				[]string{"enrol", "--hub", hub.URL, "--token", token, "--profile", name},
				[]string{"enrol", "--hub", hub.URL, "--token", token, "--name", name},
				[]string{"enrol", "--hub", hub.URL, "--token", "-", "--profile", name, "--name", "Scout"},
				[]string{"--net", "op", "peer", "invite", "--profile", name},
				[]string{"--net", "op", "peer", "invite", "--name", "Scout", "--profile", name},
				[]string{"--net", "op", "peer", "invite", "peer_1", "--profile", name},
			)
		}
		for _, conf := range []string{op, having("lOCAL")} { // another spelling is another profile
			run(conf, refused,
				[]string{"hook", "install", "--profile", name, "--write"},
				[]string{"hook", "install", "--profile", name, "--mcp", "--write"},
				[]string{"hook", "install", "--profile", name, "--mcp", "--settings-only", "--settings", ".claude/settings.local.json", "--write"},
				[]string{"hook", "install", "--client", "agy", "--profile", name, "--write"},
				[]string{"--net", name, "hook", "install", "--write"},
			)
		}
		// The hooks of a profile that has the name already can be installed
		// (TestClaudeHookAuditRepairsAnExistingProfileLocal), its server cannot.
		run(having(name), strings.TrimSuffix(refused, "\n")+" To install the hooks of the profile \""+name+"\" that you have, leave out --mcp.\n",
			[]string{"hook", "install", "--profile", name, "--mcp", "--write"},
			[]string{"hook", "install", "--profile", name, "--mcp", "--settings-only", "--settings", ".claude/settings.local.json", "--write"},
			[]string{"hook", "install", "--client", "agy", "--profile", name, "--mcp", "--write"},
			[]string{"--net", name, "hook", "install", "--mcp"},
		)
	}
	if n := asked.Load(); n != 0 {
		t.Errorf("the hub got %d requests", n)
	}

	env := testhub.Start(t)
	dir := operatorDir(t, env)
	for _, args := range [][]string{{"--name", "Local"}, {"--name", "Local", "--open-name"}} {
		code, out, errs := cliRun(t, dir, "", append([]string{"--net", "op", "peer", "invite"}, args...)...)
		if code != 0 || !strings.Contains(out, "--profile local-peer") || !strings.Contains(out, "--net local-peer") ||
			regexp.MustCompile(`local(\s|$)`).MatchString(out) || !strings.Contains(errs, "(profile local-peer)") {
			t.Errorf("%q: exit %d\n%s\n%s", args, code, out, errs)
		}
	}
	// A name that only starts like it is nobody's business.
	if _, out, _ := cliRun(t, dir, "", "--net", "op", "peer", "invite", "--name", "Local Bot"); !strings.Contains(out, "--profile local-bot") {
		t.Error(out)
	}
}

// JSON itself allows DEL, C1 controls and direction characters in a string. A
// terminal acts on them, so the commands write them as \uXXXX.
func TestLocalCommandsJSONIsSafeToPrint(t *testing.T) {
	const hostile = "a\x7f\u0080\u009b2J\u009f\u061c\u200e\u202e\u2066\u2069\x1b\n\u2028\\u009b é 界 👩\u200d💻<&>"
	message := localapi.Message{MessageID: "msg_1", DeliveryID: "dly_1", FromName: hostile, Text: hostile}
	answers := map[string]any{
		"/v1/local/send":         localapi.SendResponse{API: 1, MessageID: "msg_1", ToName: hostile, Stored: true},
		"/v1/local/sessions":     localapi.SessionList{API: 1, Sessions: []localapi.Session{{Address: "claude:a", Title: hostile, Cwd: hostile}}},
		"/v1/local/whoami":       localapi.Whoami{API: 1, Address: "claude:a", Name: hostile},
		"/v1/local/status":       localapi.Status{API: 1, ConfigError: hostile},
		"/v1/local/log":          localapi.Log{API: 1, Messages: []localapi.Message{message}},
		"/v1/local/inbox":        localapi.Inbox{API: 1, Peer: "peer_1", Lease: "b1", Messages: []localapi.Message{message}},
		"/v1/local/launch-token": localapi.LaunchToken{API: 1, Token: "vn_launch_" + strings.Repeat("A", 43), ExpiresAt: hostile},
		"/v1/local/shown":        http.StatusNoContent,
	}
	answers["/v1/local/reply"] = answers["/v1/local/send"]
	p := standIn(t, &localRequests{answers: answers})
	for _, args := range [][]string{{"send", "claude:a", "t"}, {"reply", "msg_1", "t"}, {"sessions"}, {"whoami"}, {"status"}, {"log"}, {"inbox"}, {"launch-token"}} {
		out := localRun(t, p, "", 0, append(args, "--json")...)
		line, ended := strings.CutSuffix(out, "\n")
		if i := strings.IndexFunc(line, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) }); i >= 0 || !ended {
			t.Errorf("%s: %q", args[0], out)
		}
		if !strings.Contains(line, "é 界 👩\u200d💻") {
			t.Errorf("%s changed other characters: %s", args[0], line)
		}
		raw, err := json.Marshal(answers["/v1/local/"+args[0]])
		if err != nil {
			t.Fatal(err)
		}
		var got, want any
		if err := errors.Join(json.Unmarshal([]byte(line), &got), json.Unmarshal(raw, &want)); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v\ngot  %q\nwant %q", args[0], err, got, want)
		}
	}

	// The other commands print what the hub sent.
	var out bytes.Buffer
	const raw = "{\"text\":\"\x7f\u009b\u202e\"}"
	if err := (&app{stdout: &out}).emitJSON([]byte(raw)); err != nil || out.String() != raw+"\n" {
		t.Errorf("%v: %q", err, out.String())
	}
}

func TestLocalHelp(t *testing.T) {
	var out, errs bytes.Buffer
	if code := RunContext(context.Background(), []string{"help"}, strings.NewReader(""), &out, &errs, func(string) string { return "" }); code != 0 {
		t.Fatalf("exit %d: %s", code, errs.String())
	}
	help := strings.Join(strings.Fields(out.String()), " ") // wherever its lines break
	for _, want := range []string{
		"--json prints the hub's whole answer at once, for scripts; agents use the text form",
		"an address is claude:<id>, agy:<id>, an id alone, its first 8 or more characters, terminal, or parent (the session that started this one);",
		"put -- before a text that begins with -- or is -h, after all flags",
		`local reply <message_id> "text" [--hold] answers a message in its thread; text "-" reads stdin`,
		"local enable [--claude-config-dir DIR]… [--auto-update] [--web [--hub URL --token -]] [--write] ",
		"local disable [--purge] ",
		"local launch-token print a one-hour, single-use token that links a session you start",
	} {
		if !strings.Contains(help, want) {
			t.Errorf("the help lacks %q", want)
		}
	}
	if strings.Contains(help, "always refused today") {
		t.Error("the help still says parent is refused today")
	}
	if strings.Contains(help, "local refresh") { // only the hub runs it
		t.Error("the help names refresh")
	}
	errs.Reset()
	if code := RunContext(context.Background(), []string{"local"}, strings.NewReader(""), &out, &errs, func(string) string { return "" }); code != 1 ||
		!strings.Contains(errs.String(), "|launch-token|") {
		t.Errorf("vecnet local alone: exit %d, %s", code, errs.String())
	}
}

// The installer must not write the path of a copy that will disappear.
func TestLocalHubExecutable(t *testing.T) {
	find := localExecutable
	t.Cleanup(func() { localExecutable = find })
	for path, ok := range map[string]bool{
		"/opt/node/lib/node_modules/vecnet/native/linux-x64/vecnet":                      true,
		"/home/u/.npm/_npx/0123456789abcdef/node_modules/vecnet/native/linux-x64/vecnet": false,
		"/tmp/x/vecnet":                         false,
		filepath.Join(os.TempDir(), "x/vecnet"): false,
		"/work/app/.worktrees/x/bin/vecnet":     false,
		"/opt/vecnet/cli.test":                  false,
	} {
		localExecutable = func() (string, error) { return path, nil }
		got, err := localHubExecutable()
		var refused *refusedError
		if ok && (got != path || err != nil) || !ok && (got != "" || !errors.As(err, &refused) || !strings.HasSuffix(err.Error(), "npm install -g vecnet")) {
			t.Errorf("%s: %q, %v", path, got, err)
		}
	}
	localExecutable = func() (string, error) { return "", errors.New("gone") }
	if got, err := localHubExecutable(); got != "" || err == nil {
		t.Errorf("%q, %v", got, err)
	}
}

// While npm's latest is older than a prerelease, "npm install -g vecnet" goes back to a
// version that may not know the command that gave the advice.
func TestInstallAdviceOfAPrerelease(t *testing.T) {
	find, version := localExecutable, buildinfo.Version
	t.Cleanup(func() { localExecutable, buildinfo.Version = find, version })
	localExecutable = func() (string, error) { return "/tmp/x/vecnet", nil }
	p := localHome(t)
	for v, want := range map[string]struct{ install, update string }{
		"0.4.0-rc.1":               {"npm install -g vecnet@0.4.0-rc.1", "npm install -g vecnet, once a release is out that is newer than 0.4.0-rc.1"},
		"0.4.0":                    {"npm install -g vecnet", "npm install -g vecnet"},
		"dev":                      {"npm install -g vecnet", "npm install -g vecnet"},
		"2026.1106.2049+8877c73":   {"npm install -g vecnet", "npm install -g vecnet"},
		"2026.1106.2049-x+8877c73": {"npm install -g vecnet", "npm install -g vecnet"},
	} {
		buildinfo.Version = v
		if _, err := localHubExecutable(); err == nil || !strings.HasSuffix(err.Error(), "Install vecnet first: "+want.install) {
			t.Errorf("%s: %v", v, err)
		}
		if got := localLatest(p); got != want.update {
			t.Errorf("%s: %s", v, got)
		}
	}
}

func TestCleanText(t *testing.T) {
	for in, want := range map[string]string{
		"a\tb\nc":                              "a\tb\nc",
		"a\r\nb\rc\u2028d\u2029e\u0085f":       "a\nb\nc\nd\ne\nf",
		"a\x00\x07\x08\v\f\x1b[31m\x7f\u009bb": "a[31mb",
		"a\u061c\u200e\u200f\u202a\u202b\u202c\u202d\u202e\u2066\u2067\u2068\u2069b": "ab",
		"é 界 👩\u200d💻": "é 界 👩\u200d💻",
		"":             "",
	} {
		if got := cleanText(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func TestTrustText(t *testing.T) {
	if localapi.TextTrust != hookTrust {
		t.Errorf("%q\n%q", localapi.TextTrust, hookTrust)
	}
}

func TestLaunchTokenCommand(t *testing.T) {
	validToken := "vn_launch_" + strings.Repeat("A", 43)
	resp := localapi.LaunchToken{API: 1, Token: validToken, ExpiresAt: "2026-12-24T11:00:00.000Z"}

	// 200 with valid token T: stdout is exactly T + "\n", stderr empty.
	// Also verify the request uses POST, CallerShell, and body {}.
	var gotMethod, gotPath, gotCaller, gotBody string
	p := standIn(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotMethod, gotPath, gotCaller, gotBody = r.Method, r.URL.Path, r.Header.Get(localapi.HeaderCaller), string(body)
		_ = json.NewEncoder(w).Encode(resp)
	}))
	if out := localRun(t, p, "", 0, "launch-token"); out != validToken+"\n" {
		t.Errorf("plain stdout: %q, want %q", out, validToken+"\n")
	}
	if gotMethod != http.MethodPost || gotPath != "/v1/local/launch-token" || gotCaller != string(localapi.CallerShell) || gotBody != "{}" {
		t.Errorf("request: %s %s caller=%q body=%q", gotMethod, gotPath, gotCaller, gotBody)
	}

	// 200 with --json: stdout is the response body (+ newline), stderr empty.
	out := localRun(t, p, "", 0, "launch-token", "--json")
	if want, _ := json.Marshal(resp); out != string(want)+"\n" {
		t.Errorf("--json stdout: %q, want %q", out, string(want)+"\n")
	}

	// 200 with malformed tokens: exit 2, stdout empty, stderr non-empty, both plain and --json.
	for _, bad := range []string{
		"",
		"not-a-token",
		"vn_launch_short",
		"vn_launch_" + strings.Repeat("A", 44),
		"vn_launch_" + strings.Repeat("A", 42) + "!",
		validToken + "\n",
	} {
		badHub := standIn(t, &localRequests{answers: map[string]any{
			"/v1/local/launch-token": localapi.LaunchToken{API: 1, Token: bad, ExpiresAt: "2026-12-24T11:00:00.000Z"},
		}})
		for _, args := range [][]string{{"launch-token"}, {"launch-token", "--json"}} {
			stderr := localRun(t, badHub, "", 2, args...)
			if stderr != "vecnet: "+localapi.TextHubFailed+"\n" {
				t.Errorf("%q with bad token %q: stderr %q", args, bad, stderr)
			}
		}
	}

	// 200 with non-JSON or empty body: exit 2, stdout empty, stderr non-empty.
	for _, rawBody := range []string{"", "not json", "{}"} {
		badRaw := standIn(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, rawBody)
		}))
		for _, args := range [][]string{{"launch-token"}, {"launch-token", "--json"}} {
			if stderr := localRun(t, badRaw, "", 2, args...); stderr == "" {
				t.Errorf("%q with body %q: empty stderr", args, rawBody)
			}
		}
	}

	// 403 not_a_session: exit 2, stdout empty, stderr contains TextNotASession.
	notASession := standIn(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"code":"not_a_session","message":"`+localapi.TextNotASession+`","details":{}}}`)
	}))
	if stderr := localRun(t, notASession, "", 2, "launch-token"); !strings.Contains(stderr, localapi.TextNotASession) {
		t.Errorf("403 not_a_session stderr: %q", stderr)
	}

	// 404 not_found (a Stage 1 hub): exit 2, stdout empty, stderr non-empty.
	stage1 := standIn(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":{"code":"not_found","message":"no such endpoint","details":{}}}`)
	}))
	if stderr := localRun(t, stage1, "", 2, "launch-token"); stderr == "" {
		t.Errorf("404 not_found: empty stderr")
	}

	// No socket: exit 2, stdout empty, stderr contains "the local hub is not running".
	noSock := localHome(t)
	if stderr := localRun(t, noSock, "", 2, "launch-token"); !strings.Contains(stderr, "the local hub is not running") {
		t.Errorf("no socket stderr: %q", stderr)
	}

	// Extra argument x: exit 1, stdout empty, stderr non-empty, no request made.
	hub := &localRequests{answers: map[string]any{"/v1/local/launch-token": resp}}
	p = standIn(t, hub)
	for _, args := range [][]string{{"launch-token", "x"}, {"launch-token", "--net", "p"}, {"launch-token", "--as", "x"}} {
		if stderr := localRun(t, p, "", 1, args...); stderr == "" {
			t.Errorf("%q: empty stderr", args)
		}
	}
	if paths, _ := hub.take(); len(paths) != 0 {
		t.Errorf("usage error made requests: %q", paths)
	}

	// End-to-end against a real local hub: session gets a valid token, terminal is refused.
	e, local := localPair(t)
	tok := strings.TrimSuffix(local(t, 0, "launch-token"), "\n")
	if !localapi.ValidLaunchToken(tok) {
		t.Errorf("end-to-end token %q is not valid", tok)
	}
	e.Self(1)
	if stderr := local(t, 2, "launch-token"); stderr != "vecnet: "+localapi.TextNotASession+"\n" {
		t.Errorf("terminal end-to-end stderr: %q", stderr)
	}
}
