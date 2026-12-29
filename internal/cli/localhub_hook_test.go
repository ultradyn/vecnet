//go:build linux

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/testhub"
)

const (
	hookPath    = "POST /v1/local/hook"
	shownPath   = "POST /v1/local/shown"
	excludePath = "POST /v1/local/exclude"

	claudePrompt = `{"hook_event_name":"UserPromptSubmit","session_id":"` + idA + `","cwd":"/work/app","prompt":"hello"}`
	agyPrompt    = `{"hookEventName":"PreInvocation","conversationId":"` + idA + `","invocationNum":0,"lastUserInput":"hello"}`
)

var localHookBudgetProduct = localHookBudget

// localHookTime sets the time of a hook run. At the end, the test waits for what
// its runs left behind.
func localHookTime(t *testing.T, budget time.Duration) {
	t.Helper()
	awaitHookWorkers(t)
	localHookBudget = budget
	t.Cleanup(func() { localHookBudget = localHookBudgetProduct })
}

// localHookRun runs `vecnet local hook`, which must exit 0 and say nothing on
// stderr, and returns its output.
func localHookRun(t *testing.T, env map[string]string, stdin io.Reader, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	localHookInto(t, t.Context(), &out, env, stdin, args...)
	return out.String()
}

func localHookInto(t *testing.T, ctx context.Context, stdout io.Writer, env map[string]string, stdin io.Reader, args ...string) {
	t.Helper()
	var errs bytes.Buffer
	code := RunContext(ctx, append([]string{"local", "hook"}, args...), stdin, stdout, &errs,
		func(k string) string { return env[k] })
	if code != 0 || errs.Len() != 0 {
		t.Errorf("vecnet local hook %q: exit %d, stderr %q", args, code, errs.String())
	}
}

// localHookClients has for each client its flags, a payload that starts a turn
// and what a silent run prints.
var localHookClients = map[string]struct {
	args          []string
	stdin, silent string
}{
	"claude": {[]string{"--client", "claude", "--event", "prompt"}, claudePrompt, ""},
	"agy":    {[]string{"--client", "agy", "--event", "pre-invocation"}, agyPrompt, "{}\n"},
}

func TestLocalHookAlwaysExitsZero(t *testing.T) {
	localHookTime(t, 20*time.Second)
	hub := &localRequests{answers: map[string]any{"/v1/local/hook": answer("text"), "/v1/local/shown": 204}}
	p := standIn(t, hub)
	refusing := standIn(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		_, _ = io.WriteString(w, `{"error":{"code":"unauthenticated","message":"no"}}`)
	}))
	for client, c := range localHookClients {
		check := func(name, got string) {
			t.Helper()
			if got != c.silent {
				t.Errorf("%s, %s: %q, want %q", client, name, got, c.silent)
			}
			if paths, _ := hub.take(); len(paths) != 0 {
				t.Errorf("%s, %s: requests %q", client, name, paths)
			}
		}
		env := localEnv(p.Home)
		for _, extra := range [][]string{{"--bogus"}, {"--event"}, {"word"}, {"--event", "nothing"}, {"--net"}, {"--help"}, {"--as", "x"}} {
			check(strings.Join(extra, " "), localHookRun(t, env, strings.NewReader(c.stdin), append(slices.Clone(c.args), extra...)...))
		}
		for name, stdin := range map[string]string{
			"no stdin": "", "junk": "{junk", "a list": "[]", "wrong types": `{"session_id":1,"conversationId":1}`,
			"2 MiB": strings.TrimSuffix(c.stdin, "}") + `,"tool_response":"` + strings.Repeat("x", 2<<20) + `"}`,
		} {
			check(name, localHookRun(t, env, strings.NewReader(stdin), c.args...))
		}
		check("401", localHookRun(t, localEnv(refusing.Home), strings.NewReader(c.stdin), c.args...))
		check("a panic in the worker", localHookRun(t, env, panicReader{}, c.args...))

		localHookFrame = func(string, string, localapi.HookResponse) ([]byte, localapi.ShownRequest) { panic("frame") }
		out := localHookRun(t, env, strings.NewReader(c.stdin), c.args...)
		localHookFrame = localFrame
		if paths, _ := hub.take(); out != c.silent || !slices.Equal(paths, []string{hookPath}) {
			t.Errorf("%s, a panic in the frame builder: %q, requests %q", client, out, paths)
		}
	}
	for _, args := range [][]string{nil, {"--client", "codex", "--event", "prompt"}, {"--event", "prompt"}} {
		if out := localHookRun(t, localEnv(p.Home), strings.NewReader(claudePrompt), args...); out != "" {
			t.Errorf("%q: %q", args, out)
		}
	}
	if paths, _ := hub.take(); len(paths) != 0 {
		t.Errorf("requests without a client: %q", paths)
	}
}

type panicReader struct{}

func (panicReader) Read([]byte) (int, error) { panic("stdin") }

func TestLocalHookIsQuickWithoutAHub(t *testing.T) {
	if localHookBudgetProduct != 300*time.Millisecond {
		t.Errorf("the time for an answer is %s, want 300ms", localHookBudgetProduct)
	}
	localHookTime(t, localHookBudgetProduct)
	const slack = time.Second
	run := func(name, home string, stdin func() io.Reader, want map[string]string) {
		t.Helper()
		for client, c := range localHookClients {
			in := io.Reader(strings.NewReader(c.stdin))
			if stdin != nil {
				in = stdin()
			}
			start := time.Now()
			out := localHookRun(t, localEnv(home), in, c.args...)
			if took := time.Since(start); took > localHookBudget+slack || out != want[client] {
				t.Errorf("%s, %s: %q after %s", client, name, out, took)
			}
		}
	}
	silent := map[string]string{"claude": "", "agy": "{}\n"}

	run("no hub", localHome(t).Home, nil, silent)

	mute := localHome(t)
	if err := errors.Join(os.MkdirAll(mute.Dir, 0o700), os.WriteFile(mute.Credential, []byte("vn_principal_test\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
	run("no socket", mute.Home, nil, silent)
	ln, err := net.Listen("unix", mute.Socket) // the kernel accepts, and nobody answers
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	run("a hub that never answers", mute.Home, nil, silent)

	run("an open stdin", mute.Home, func() io.Reader {
		r, w := io.Pipe()
		t.Cleanup(func() { w.Close() })
		return r
	}, silent)
}

// What is printed stays the only answer when the hub does not take the report. The
// report has as much time as the answer.
func TestLocalHookReportHasItsOwnTime(t *testing.T) {
	const wait = 500 * time.Millisecond
	const step = 16 * time.Millisecond // a clock can stand still for so long, here and in the limit of the report
	localHookTime(t, 2*time.Second)
	for client, c := range localHookClients {
		t.Run(client, func(t *testing.T) {
			t.Parallel()
			reported := make(chan struct{}, 1)
			p := standIn(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if r.URL.Path == "/v1/local/hook" {
					time.Sleep(wait)
					_ = json.NewEncoder(w).Encode(answer("text"))
					return
				}
				reported <- struct{}{}
				<-r.Context().Done()
			}))
			start := time.Now()
			out := localHookRun(t, localEnv(p.Home), strings.NewReader(c.stdin), c.args...)
			if took := time.Since(start); took < wait+localHookBudget-2*step || took > 2*localHookBudget+time.Second {
				t.Errorf("ended after %s", took)
			}
			if !json.Valid([]byte(out)) || !strings.Contains(out, `text=\"text\"`) {
				t.Errorf("%q", out)
			}
			select {
			case <-reported:
			case <-time.After(10 * time.Second):
				t.Error("no report")
			}
		})
	}
}

// When the time runs out while the worker has something to print, the run is
// silent, which for agy still means {}, and nothing is reported.
func TestLocalHookAnswersOnce(t *testing.T) {
	localHookTime(t, 20*time.Second)
	hub := &localRequests{answers: map[string]any{"/v1/local/hook": answer("text"), "/v1/local/shown": 204}}
	p := standIn(t, hub)
	previous := hookWorker
	defer func() { hookWorker, localHookFrame = previous, localFrame }()
	for client, c := range localHookClients {
		for _, late := range []bool{false, true} { // the worker goes on at once, or after the hook has ended
			ended, release := make(chan struct{}), make(chan struct{})
			hookWorker = func() func() {
				end := previous()
				return func() { end(); close(ended) }
			}
			ctx, cancel := context.WithCancel(context.Background())
			localHookFrame = func(client, event string, r localapi.HookResponse) ([]byte, localapi.ShownRequest) {
				if cancel(); late {
					<-release
				}
				return localFrame(client, event, r)
			}
			var out bytes.Buffer
			localHookInto(t, ctx, &out, localEnv(p.Home), strings.NewReader(c.stdin), c.args...)
			close(release)
			<-ended
			if paths, _ := hub.take(); out.String() != c.silent || !slices.Equal(paths, []string{hookPath}) {
				t.Errorf("%s, late %t: %q, requests %q", client, late, out.String(), paths)
			}
		}
	}
}

// heldWriter takes what it is given and calls taken, but its Write does not
// return before release is closed, as with a terminal whose output is stopped.
type heldWriter struct {
	mu      sync.Mutex
	got     []byte
	taken   func()
	release chan struct{}
}

func (w *heldWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.got = append(w.got, p...)
	w.mu.Unlock()
	w.taken()
	<-w.release
	return len(p), nil
}

// Once a part of the answer can be out, agy's {} would only spoil it.
func TestLocalHookAddsNothingToAnAnswer(t *testing.T) {
	localHookTime(t, 20*time.Second)
	hub := &localRequests{answers: map[string]any{"/v1/local/hook": answer(strings.Repeat("a", 4096)), "/v1/local/shown": 204}}
	p := standIn(t, hub)
	c := localHookClients["agy"]
	ctx, cancel := context.WithCancel(t.Context())
	stdout := &heldWriter{taken: cancel, release: make(chan struct{})}
	defer close(stdout.release)
	localHookInto(t, ctx, stdout, localEnv(p.Home), strings.NewReader(c.stdin), c.args...)
	stdout.mu.Lock()
	defer stdout.mu.Unlock()
	if !json.Valid(stdout.got) || !strings.Contains(string(stdout.got), msg1) {
		t.Errorf("not the answer alone: %d bytes, the end is %q", len(stdout.got), stdout.got[max(0, len(stdout.got)-20):])
	}
	if paths, _ := hub.take(); !slices.Equal(paths, []string{hookPath}) {
		t.Errorf("requests %q", paths)
	}
}

func TestLocalWriteSaysWhatIsUntouched(t *testing.T) {
	data := bytes.Repeat([]byte("a"), hookPipeAtomicBytes)
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	check := func(name string, ctx context.Context, w io.Writer, want bool, wantErr error) {
		t.Helper()
		if untouched, err := localWrite(ctx, w, data); untouched != want || !errors.Is(err, wantErr) {
			t.Errorf("%s: untouched %t, %v; want %t, %v", name, untouched, err, want, wantErr)
		}
	}
	check("a buffer after the time", ended, &bytes.Buffer{}, true, context.Canceled)
	for _, kind := range []string{"pipe", "socket"} {
		_, stdout := localHookStdout(t, kind)
		check(kind+" after the time", ended, stdout, true, context.Canceled)
		localHookFill(t, stdout)
		short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		check(kind+" that stays full", short, stdout, true, context.DeadlineExceeded)
		client, stdout := localHookStdout(t, kind)
		client.Close()
		check(kind+" that is closed", t.Context(), stdout, true, syscall.EPIPE)
	}
	// With this buffer and a byte in it, a socket has room for one half.
	client, stdout := localHookStdout(t, "socket")
	if err := syscall.SetsockoptInt(int(stdout.Fd()), syscall.SOL_SOCKET, syscall.SO_SNDBUF, 2304); err != nil {
		t.Fatal(err)
	}
	if _, err := stdout.WriteString("x"); err != nil {
		t.Fatal(err)
	}
	check("a small socket", t.Context(), stdout, false, io.ErrShortWrite)
	stdout.Close()
	if got, err := io.ReadAll(client); err != nil || len(got) < 2 || len(got) > len(data) {
		t.Errorf("the small socket took %d bytes: %v", len(got), err)
	}
}

// Claude Code ends its hooks with a signal when a person presses Esc. What is
// printed by then is reported all the same.
func TestLocalHookReportsAfterASignal(t *testing.T) {
	localHookTime(t, 20*time.Second)
	for client, c := range localHookClients {
		ctx, cancel := context.WithCancel(t.Context())
		reported := make(chan bool, 1)
		p := standIn(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if r.URL.Path == "/v1/local/hook" {
				_ = json.NewEncoder(w).Encode(answer("text"))
				return
			}
			cancel()
			select {
			case <-r.Context().Done():
				reported <- false
			case <-time.After(500 * time.Millisecond):
				w.WriteHeader(204)
				reported <- true
			}
		}))
		var out bytes.Buffer
		localHookInto(t, ctx, &out, localEnv(p.Home), strings.NewReader(c.stdin), c.args...)
		select {
		case whole := <-reported:
			if !whole {
				t.Errorf("%s: the signal stopped the report", client)
			}
		case <-time.After(10 * time.Second):
			t.Errorf("%s: no report", client)
		}
		if !json.Valid(out.Bytes()) || !strings.Contains(out.String(), msg1) {
			t.Errorf("%s: %q", client, out.String())
		}
	}
}

// A client that is still writing when the hook ends gets a broken pipe, and can
// take that for an error of the hook.
func TestLocalHookReadsALargePayloadToItsEnd(t *testing.T) {
	localHookTime(t, 20*time.Second)
	p := standIn(t, &localRequests{})
	for client, c := range localHookClients {
		stdin, w := io.Pipe()
		written := make(chan error, 1)
		go func() {
			_, err := io.WriteString(w, strings.TrimSuffix(c.stdin, "}")+`,"tool_response":"`+strings.Repeat("x", 3<<20)+`"}`)
			w.Close()
			written <- err
		}()
		out := localHookRun(t, localEnv(p.Home), stdin, c.args...)
		stdin.Close()
		if err := <-written; err != nil || out != c.silent {
			t.Errorf("%s: %q, the client's write: %v", client, out, err)
		}
	}
}

func TestLocalHookPayloadLimit(t *testing.T) {
	localHookTime(t, 20*time.Second)
	hub := &localRequests{answers: map[string]any{"/v1/local/hook": answer("text"), "/v1/local/shown": 204}}
	p := standIn(t, hub)
	for client, c := range localHookClients {
		head, tail := strings.TrimSuffix(c.stdin, "}")+`,"tool_response":"`, `"}`
		for size, want := range map[int][]string{1 << 20: {hookPath, shownPath}, 1<<20 + 1: nil} {
			stdin := head + strings.Repeat("x", size-len(head)-len(tail)) + tail
			localHookRun(t, localEnv(p.Home), strings.NewReader(stdin), c.args...)
			if paths, _ := hub.take(); !slices.Equal(paths, want) {
				t.Errorf("%s, %d bytes: requests %q, want %q", client, len(stdin), paths, want)
			}
		}
	}
}

// localHookStdout returns both ends of a pipe or socketpair, with stdout blocking
// as clients pass it.
func localHookStdout(t *testing.T, kind string) (client, stdout *os.File) {
	t.Helper()
	var fds [2]int
	err := syscall.Pipe2(fds[:], syscall.O_CLOEXEC)
	if kind == "socket" {
		fds, err = syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	}
	if err != nil {
		t.Fatal(err)
	}
	client, stdout = os.NewFile(uintptr(fds[0]), "client"), os.NewFile(uintptr(fds[1]), "stdout")
	t.Cleanup(func() { client.Close(); stdout.Close() })
	return client, stdout
}

// localHookFill writes x until not one more byte fits.
func localHookFill(t *testing.T, stdout *os.File) (filled int) {
	t.Helper()
	fd := int(stdout.Fd())
	if err := syscall.SetNonblock(fd, true); err != nil {
		t.Fatal(err)
	}
	for size := 1 << 16; size > 0; {
		n, err := syscall.Write(fd, bytes.Repeat([]byte("x"), size))
		switch {
		case err == nil:
			filled += n
		case errors.Is(err, syscall.EAGAIN):
			size /= 2
		case !errors.Is(err, syscall.EINTR):
			t.Fatal(err)
		}
	}
	if err := syscall.SetNonblock(fd, false); err != nil {
		t.Fatal(err)
	}
	return filled
}

func TestShownOnlyAfterWriting(t *testing.T) {
	hub := &localRequests{answers: map[string]any{"/v1/local/hook": answer(strings.Repeat("a", 4096)), "/v1/local/shown": 204}}
	p := standIn(t, hub)
	run := func(t *testing.T, stdout *os.File) (paths, bodies []string) {
		t.Helper()
		localHookInto(t, t.Context(), stdout, localEnv(p.Home), strings.NewReader(claudePrompt), localHookClients["claude"].args...)
		if flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, stdout.Fd(), syscall.F_GETFL, 0); errno != 0 || flags&syscall.O_NONBLOCK != 0 {
			t.Errorf("stdout is not blocking any more: %#x, %v", flags, errno)
		}
		return hub.take()
	}
	report := `{"peer":"peer_1","lease":"lease","items":[{"delivery_id":"` + dly1 + `","full":false}],"notices":[]}`
	for _, kind := range []string{"pipe", "socket"} {
		t.Run(kind+" without a reader", func(t *testing.T) {
			localHookTime(t, time.Second)
			client, stdout := localHookStdout(t, kind)
			filled := localHookFill(t, stdout)
			if paths, _ := run(t, stdout); !slices.Equal(paths, []string{hookPath}) {
				t.Errorf("requests %q", paths)
			}
			stdout.Close()
			if got, err := io.ReadAll(client); err != nil || len(got) != filled || len(bytes.Trim(got, "x")) != 0 {
				t.Errorf("%d bytes after %d: %v", len(got)-filled, filled, err)
			}
		})
		t.Run(kind+" with a late reader", func(t *testing.T) {
			localHookTime(t, 20*time.Second)
			client, stdout := localHookStdout(t, kind)
			filled := localHookFill(t, stdout)
			read := make(chan []byte, 1)
			go func() {
				time.Sleep(100 * time.Millisecond)
				got, _ := io.ReadAll(client)
				read <- got
			}()
			paths, bodies := run(t, stdout)
			stdout.Close()
			got := <-read
			if len(got) <= filled || !strings.Contains(contextOf(t, string(got[filled:])), msg1+" is cut.") {
				t.Errorf("%d bytes after %d", len(got)-filled, filled)
			}
			if !slices.Equal(paths, []string{hookPath, shownPath}) || bodies[1] != report {
				t.Errorf("requests %q %q", paths, bodies)
			}
		})
		t.Run(kind+" that is closed", func(t *testing.T) {
			localHookTime(t, 20*time.Second)
			client, stdout := localHookStdout(t, kind)
			client.Close()
			if paths, _ := run(t, stdout); !slices.Equal(paths, []string{hookPath}) {
				t.Errorf("requests %q", paths)
			}
		})
	}
	t.Run("a file", func(t *testing.T) {
		localHookTime(t, 20*time.Second)
		stdout, err := os.Create(filepath.Join(t.TempDir(), "out"))
		if err != nil {
			t.Fatal(err)
		}
		defer stdout.Close()
		paths, _ := run(t, stdout)
		got, err := os.ReadFile(stdout.Name())
		if err != nil || !json.Valid(got) || !slices.Equal(paths, []string{hookPath, shownPath}) {
			t.Errorf("%v, %d bytes, requests %q", err, len(got), paths)
		}
	})
}

// A nested client inherits the variables of the one around it.
func TestLocalHookSendsWhatItWasGiven(t *testing.T) {
	localHookTime(t, 20*time.Second)
	hub := &localRequests{answers: map[string]any{"/v1/local/hook": localapi.HookResponse{API: 1, Registered: true}}}
	p := standIn(t, hub)
	const other = "99999999-0000-4000-8000-000000000009"
	env := localEnv(p.Home)
	maps.Copy(env, map[string]string{
		"VECNET_PROFILE": "p", "CODEX_THREAD_ID": other, "CLAUDE_CODE_SESSION_ID": other, "CLAUDE_PID": "4242",
		"ANTIGRAVITY_CONVERSATION_ID": other, "TMUX_PANE": "%7", "VECNET_LAUNCH": "token",
	})
	claude := func(event string) localapi.HookRequest {
		return localapi.HookRequest{Client: "claude", Event: event, SessionID: idA, ClientDir: filepath.Join(p.Home, ".claude"), Cwd: "/work/app"}
	}
	agy := func(event string) localapi.HookRequest {
		return localapi.HookRequest{Client: "agy", Event: event, SessionID: idA, Cwd: "/work/app", Model: "m", TmuxPane: "%7"}
	}
	start := claude("session-start")
	start.Source, start.Title, start.Model = "clear", "a title", "m"
	behind := claude("stop")
	behind.Background = true
	mate := behind
	mate.Teammate = true
	ended := agy("stop")
	ended.Continuation, ended.Termination = true, "NO_TOOL_CALL"
	for _, c := range []struct {
		client, event, payload string
		want                   localapi.HookRequest
	}{
		{"claude", "session-start", `"hook_event_name":"SessionStart","source":"clear","session_title":"a title","model":"m"`, start},
		{"claude", "prompt", `"hook_event_name":"UserPromptSubmit","prompt":"x","source":"clear"`, claude("prompt")},
		{"claude", "tool", `"hook_event_name":"PostToolUse","tool_name":"Bash","tool_input":{"cwd":"/x","session_id":"y"}`, claude("tool")},
		{"claude", "stop", `"hook_event_name":"Stop"`, claude("stop")},
		{"claude", "stop", `"hook_event_name":"Stop","background_tasks":[{"type":"shell","status":"running"},{"type":"subagent","status":"running"}]`, behind},
		{"claude", "stop", `"hook_event_name":"Stop","background_tasks":[{"type":"teammate","status":"running"}]`, mate},
		{"claude", "stop", `"hook_event_name":"Stop","background_tasks":[{"type":"subagent","status":"running"},{"type":"teammate","status":"running"}]`, mate},
		{"claude", "stop", `"hook_event_name":"Stop","background_tasks":[{"type":"teammate","status":"running"},{"type":"subagent","status":"running"}]`, mate},
		{"claude", "stop", `"hook_event_name":"Stop","background_tasks":[{"type":"subagent","status":"running"},{"type":"teammate","status":"completed"}]`, behind},
		{"claude", "stop", `"hook_event_name":"Stop","background_tasks":[{"type":"shell","status":"running"},{"type":"subagent","status":"completed"}]`, claude("stop")},
		{"claude", "stop", `"hook_event_name":"Stop","background_tasks":{"another":"format"}`, claude("stop")},
		{"claude", "prompt", `"hook_event_name":"UserPromptSubmit","background_tasks":[{"type":"subagent","status":"running"},{"type":"teammate","status":"running"}]`, claude("prompt")},
		{"agy", "session-start", `"hookEventName":"SessionStart"`, agy("session-start")},
		{"agy", "pre-invocation", `"hookEventName":"PreInvocation","invocationNum":0,"lastUserInput":"go"`, agy("prompt")},
		{"agy", "pre-invocation", `"hookEventName":"PreInvocation","invocationNum":0,"lastUserInput":" \n"`, agy("tool")},
		{"agy", "pre-invocation", `"hookEventName":"PreInvocation","invocationNum":1,"lastUserInput":"go"`, agy("tool")},
		{"agy", "stop", `"hookEventName":"Stop","continuationActive":true,"terminationReason":"NO_TOOL_CALL"`, ended},
	} {
		payload := `{"session_id":"` + idA + `","cwd":"/work/app",` + c.payload + `}`
		if c.client == "agy" {
			payload = `{"conversationId":"` + idA + `","rootConversationId":"` + idA + `","modelName":"m","cwd":"/work/app",` + c.payload + `}`
		}
		read := map[string]bool{}
		getenv := func(k string) string { read[k] = true; return env[k] }
		var out, errs bytes.Buffer
		code := RunContext(context.Background(), []string{"local", "hook", "--client", c.client, "--event", c.event}, strings.NewReader(payload), &out, &errs, getenv)
		if code != 0 || out.String() != localHookClients[c.client].silent || errs.Len() != 0 {
			t.Errorf("%s %s: exit %d, %q, %q", c.client, c.event, code, out.String(), errs.String())
		}
		paths, bodies := hub.take()
		var got localapi.HookRequest
		if len(bodies) != 1 || paths[0] != hookPath || json.Unmarshal([]byte(bodies[0]), &got) != nil || got != c.want {
			t.Errorf("%s %s: %q %s\nwant %+v", c.client, c.event, paths, bodies, c.want)
		}
		// The waiter's command names no event. The payload has it.
		req, ok := localHookRequest(c.client, "", []byte(payload), getenv)
		if !ok || req != c.want {
			t.Errorf("%s %s without --event: %t %+v", c.client, c.event, ok, req)
		}
		for name := range read {
			if !slices.Contains([]string{"HOME", "CLAUDE_CONFIG_DIR", "TMUX_PANE", "VECNET_LOCAL", localapi.EnvLaunch}, name) {
				t.Errorf("%s %s reads $%s", c.client, c.event, name)
			}
		}
	}

	env["CLAUDE_CONFIG_DIR"] = "/other/claude"
	localHookRun(t, env, strings.NewReader(claudePrompt), localHookClients["claude"].args...)
	if _, bodies := hub.take(); len(bodies) != 1 || !strings.Contains(bodies[0], `"client_dir":"/other/claude"`) {
		t.Errorf("%s", bodies)
	}

	env["CLAUDE_CONFIG_DIR"] = "/other/claude/"
	localHookRun(t, env, strings.NewReader(claudePrompt), localHookClients["claude"].args...)
	if _, bodies := hub.take(); len(bodies) != 1 || !strings.Contains(bodies[0], `"client_dir":"/other/claude"`) {
		t.Errorf("trailing slash not cleaned: %s", bodies)
	}
}

func TestLocalHookSilentCases(t *testing.T) {
	localHookTime(t, 20*time.Second)
	hub := &localRequests{answers: map[string]any{"/v1/local/hook": localapi.HookResponse{API: 1}}}
	p := standIn(t, hub)
	env := localEnv(p.Home)
	env["CLAUDE_CODE_SESSION_ID"], env["ANTIGRAVITY_CONVERSATION_ID"] = idB, idB
	agyID := func(id, rest string) string { return `{"conversationId":"` + id + `"` + rest + `}` }
	claudeID := func(id, rest string) string { return `{"session_id":"` + id + `"` + rest + `}` }
	long := strings.Repeat("a", 128)
	for _, c := range []struct {
		client, event, payload string
		requests               int
	}{
		{"claude", "tool", claudeID(idA, `,"agent_id":"a1","agent_type":"Explore"`), 0},
		{"claude", "tool", claudeID(idA, `,"agent_type":"reviewer"`), 1},
		{"claude", "prompt", `{}`, 0},
		{"claude", "prompt", claudeID("", ""), 0},
		{"claude", "prompt", claudeID("claude:x", ""), 0},
		{"claude", "prompt", claudeID("two words", ""), 0},
		{"claude", "prompt", claudeID(long+"a", ""), 0},
		{"claude", "prompt", claudeID(long, ""), 1},
		{"claude", "pre-invocation", claudeID(idA, ""), 0},
		{"agy", "stop", agyID(idA, `,"rootConversationId":"`+idB+`"`), 0},
		{"agy", "stop", agyID(idA, `,"rootConversationId":""`), 1},
		{"agy", "stop", `{}`, 0},
		{"agy", "stop", agyID("agy:x", ""), 0},
		{"agy", "prompt", agyID(idA, ""), 0},
		// Another event under the name that is installed.
		{"agy", "pre-invocation", agyID(idA, `,"hookEventName":"PostInvocation"`), 0},
	} {
		out := localHookRun(t, env, strings.NewReader(c.payload), "--client", c.client, "--event", c.event)
		if paths, _ := hub.take(); len(paths) != c.requests || out != localHookClients[c.client].silent {
			t.Errorf("%s %s %s: requests %q, output %q", c.client, c.event, c.payload, paths, out)
		}
	}
}

func TestLocalHookOptOut(t *testing.T) {
	localHookTime(t, 20*time.Second)
	hub := &localRequests{answers: map[string]any{"/v1/local/hook": answer("text"), "/v1/local/shown": 204, "/v1/local/exclude": 204}}
	p := standIn(t, hub)
	env := localEnv(p.Home)
	env["VECNET_LOCAL"] = "0"
	for client, c := range localHookClients {
		out := localHookRun(t, env, strings.NewReader(c.stdin), c.args...)
		paths, bodies := hub.take()
		if out != c.silent || !slices.Equal(paths, []string{excludePath}) || bodies[0] != `{"client":"`+client+`","session_id":"`+idA+`"}` {
			t.Errorf("%s: %q, requests %q %q", client, out, paths, bodies)
		}
	}
	localHookRun(t, env, strings.NewReader(`{"session_id":"`+idA+`","agent_id":"a1"}`), localHookClients["claude"].args...)
	if paths, _ := hub.take(); len(paths) != 0 {
		t.Errorf("a subagent of an opted-out session: %q", paths)
	}
	env["VECNET_LOCAL"] = "1"
	localHookRun(t, env, strings.NewReader(claudePrompt), localHookClients["claude"].args...)
	if paths, _ := hub.take(); !slices.Equal(paths, []string{hookPath, shownPath}) {
		t.Errorf("VECNET_LOCAL=1: %q", paths)
	}
}

// The hub registers the session, and has each message shown once.
func TestLocalHookWithTheHub(t *testing.T) {
	localHookTime(t, 20*time.Second)
	e := testhub.StartLocal(t)
	localSession(e, 100, idA)
	e.Proc(200, 1, "claude")
	env := localEnv(e.Paths.Home)
	hook := func(event string) string {
		t.Helper()
		return localHookRun(t, env, strings.NewReader(`{"session_id":"`+idB+`","cwd":"/work/app"}`), "--client", "claude", "--event", event)
	}
	e.Self(200)
	if out := hook("tool"); out != "" || e.Count(`SELECT count(*) FROM local_sessions WHERE session_id = ?`, idB) != 0 {
		t.Errorf("a tool hook of an unknown session: %q", out)
	}
	if out := hook("prompt"); out != "" || e.Count(`SELECT count(*) FROM local_sessions WHERE session_id = ?`, idB) != 1 {
		t.Errorf("the first prompt: %q", out)
	}
	e.Self(100)
	localRun(t, e.Paths, "", 0, "send", idB, "a question")
	localRun(t, e.Paths, "", 0, "send", idB, strings.Repeat("long ", 2000))
	e.Self(200)
	if ctx := contextOf(t, hook("tool")); !strings.Contains(ctx, " from=claude:"+idA+" ") || !strings.Contains(ctx, `text="a question"`) || !strings.Contains(ctx, "(+1 more waiting.") {
		t.Error(ctx)
	}
	if ctx := contextOf(t, hook("tool")); !strings.Contains(ctx, ` cut=true text="long long `) || !strings.Contains(ctx, " is cut. Read all of it with ") {
		t.Error(ctx)
	}
	if e.Wrote(func() {
		if out := hook("tool"); out != "" {
			t.Errorf("a message came twice: %q", out)
		}
	}) {
		t.Error("a run that shows nothing wrote to the database")
	}
	if out := localRun(t, e.Paths, "", 0, "log"); strings.Count(out, "status=shown") != 1 || strings.Count(out, "status=cut") != 1 {
		t.Errorf("%.600s", out)
	}

	// A notice is gone once it is printed.
	id := strings.Fields(localRun(t, e.Paths, "", 0, "send", idA, "an answer"))[1]
	if _, err := e.Hub.DB.Exec(`INSERT INTO local_notices(peer_id, kind, ref, created_at)
		SELECT peer_id, 'wake_failed', ?, '2026-12-24T10:00:00.000Z' FROM local_sessions WHERE session_id = ?`, id, idB); err != nil {
		t.Fatal(err)
	}
	if ctx := contextOf(t, hook("tool")); ctx != localapi.TextWakeFailed(id, "claude:"+idA) || e.Count(`SELECT count(*) FROM local_notices`) != 0 {
		t.Errorf("notice: %s", ctx)
	}

	env["VECNET_LOCAL"] = "0"
	if out := hook("prompt"); out != "" || e.Count(`SELECT count(*) FROM local_excluded WHERE session_id = ?`, idB) != 1 {
		t.Errorf("opted out: %q", out)
	}
}

// Claude Code runs all hooks of an event side by side.
func TestBothHooksInOneSession(t *testing.T) {
	both := func(t *testing.T, e *testhub.LocalEnv, env map[string]string) (mainOut, localOut string) {
		t.Helper()
		env["HOME"] = e.Paths.Home
		stdin := sessionStdin(idB)
		var out, errs bytes.Buffer
		done := make(chan int, 1)
		go func() {
			done <- RunContext(context.Background(), []string{"hook", "--profile", "p", "--event", "user-prompt"}, strings.NewReader(stdin),
				&out, &errs, func(k string) string { return env[k] })
		}()
		localOut = localHookRun(t, env, strings.NewReader(stdin), "--client", "claude", "--event", "prompt")
		if code := <-done; code != 0 {
			t.Errorf("the main hook: exit %d, %s", code, errs.String())
		}
		return out.String(), localOut
	}
	start := func(t *testing.T) *testhub.LocalEnv {
		t.Helper()
		e, local := localPair(t)
		local(t, 0, "send", idB, "local text")
		e.Self(200)
		localHookTime(t, 20*time.Second)
		return e
	}
	checkLocal := func(t *testing.T, out string) {
		t.Helper()
		if ctx := contextOf(t, out); strings.Count(ctx, "msg=") != 1 || !strings.Contains(ctx, `text="local text"`) {
			t.Error(ctx)
		}
	}
	for _, declared := range []bool{true, false} {
		t.Run(map[bool]string{true: "with VECNET_PROFILE", false: "without"}[declared], func(t *testing.T) {
			e := start(t)
			env, path := hookFixture(t, func(w http.ResponseWriter, r *http.Request) {
				hookPage(w, []envelope.Event{hookEvent(1, "main text")}, "e1.1")
			})
			seedSession(t, path, boundTo(idB))
			if !declared {
				noVecnetProfile(env)
			}
			mainOut, localOut := both(t, e, env)
			checkLocal(t, localOut)
			if ctx := contextOf(t, mainOut); strings.Count(ctx, "msg=") != 1 || !strings.Contains(ctx, `text="main text"`) {
				t.Error(ctx)
			}
		})
	}
	t.Run("a main hub that never answers", func(t *testing.T) {
		e := start(t)
		env, path := neverAnswers(t)
		seedSession(t, path, boundTo(idB))
		setHookBudget(t, 500*time.Millisecond)
		mainOut, localOut := both(t, e, env)
		checkLocal(t, localOut)
		if mainOut != "" {
			t.Error(mainOut)
		}
	})
}

// "registered": false means: stay silent.
func TestLocalHookUnregistered(t *testing.T) {
	localHookTime(t, 20*time.Second)
	r := answer("text")
	r.Registered = false
	hub := &localRequests{answers: map[string]any{"/v1/local/hook": r}}
	p := standIn(t, hub)
	for client, c := range localHookClients {
		out := localHookRun(t, localEnv(p.Home), strings.NewReader(c.stdin), c.args...)
		if paths, _ := hub.take(); out != c.silent || !slices.Equal(paths, []string{hookPath}) {
			t.Errorf("%s: %q, requests %q", client, out, paths)
		}
	}
}

func TestHookAndWaiterSendLaunchToken(t *testing.T) {
	localHookTime(t, 20*time.Second)
	waiterEnv(t)
	hub := &localRequests{answers: map[string]any{
		"/v1/local/hook":    localapi.HookResponse{API: 1, Registered: true},
		"/v1/local/waiter":  localapi.WaitResponse{API: 1, Result: localapi.WaitNotNeeded},
		"/v1/local/exclude": http.StatusNoContent,
	}}
	p := standIn(t, hub)
	installed(t, p, `{"schema": 1, "disabled": false}`)

	validToken := "vn_launch_" + strings.Repeat("A", 43)
	claudeSessionStart := `{"hook_event_name":"SessionStart","source":"startup","session_id":"` + idA + `","cwd":"/work/app"}`
	claudeSubagentStart := `{"hook_event_name":"SessionStart","source":"startup","session_id":"` + idA + `","agent_id":"sub-1","cwd":"/work/app"}`

	envWith := func(extra map[string]string) map[string]string {
		env := localEnv(p.Home)
		maps.Copy(env, extra)
		return env
	}
	decodeReq := func(t *testing.T, bodies []string) localapi.HookRequest {
		t.Helper()
		if len(bodies) != 1 {
			t.Fatalf("got %d bodies, want 1: %q", len(bodies), bodies)
		}
		var req localapi.HookRequest
		if err := json.Unmarshal([]byte(bodies[0]), &req); err != nil {
			t.Fatalf("unmarshal %q: %v", bodies[0], err)
		}
		return req
	}

	// 1. claude session-start hook with valid token.
	out := localHookRun(t, envWith(map[string]string{localapi.EnvLaunch: validToken}), strings.NewReader(claudeSessionStart), "--client", "claude", "--event", "session-start")
	paths, bodies := hub.take()
	if out != "" || !slices.Equal(paths, []string{hookPath}) || decodeReq(t, bodies).LaunchToken != validToken {
		t.Errorf("claude session-start: out=%q paths=%q bodies=%q", out, paths, bodies)
	}

	// 2. claude waiter with valid token.
	if localWaiterRun(t, t.Context(), envWith(map[string]string{localapi.EnvLaunch: validToken}), strings.NewReader(claudeSessionStart), waiterArgs...) {
		t.Error("waiter unexpectedly woke")
	}
	paths, bodies = hub.take()
	if !slices.Equal(paths, []string{waiterPath}) || decodeReq(t, bodies).LaunchToken != validToken {
		t.Errorf("claude waiter: paths=%q bodies=%q", paths, bodies)
	}

	// 3. agy pre-invocation hook with valid token.
	out = localHookRun(t, envWith(map[string]string{localapi.EnvLaunch: validToken}), strings.NewReader(agyPrompt), "--client", "agy", "--event", "pre-invocation")
	paths, bodies = hub.take()
	if out != "{}\n" || !slices.Equal(paths, []string{hookPath}) || decodeReq(t, bodies).LaunchToken != validToken {
		t.Errorf("agy pre-invocation: out=%q paths=%q bodies=%q", out, paths, bodies)
	}

	// 4. claude prompt hook with malformed token: sent as "", request still sent, never printed.
	out = localHookRun(t, envWith(map[string]string{localapi.EnvLaunch: "vn_launch_short"}), strings.NewReader(claudePrompt), "--client", "claude", "--event", "prompt")
	paths, bodies = hub.take()
	if out != "" || !slices.Equal(paths, []string{hookPath}) || decodeReq(t, bodies).LaunchToken != "" {
		t.Errorf("claude prompt malformed token: out=%q paths=%q bodies=%q", out, paths, bodies)
	}

	// Waiter with malformed token: sent as "", request still sent.
	if localWaiterRun(t, t.Context(), envWith(map[string]string{localapi.EnvLaunch: "vn_launch_short"}), strings.NewReader(claudeSessionStart), waiterArgs...) {
		t.Error("waiter with malformed token unexpectedly woke")
	}
	paths, bodies = hub.take()
	if !slices.Equal(paths, []string{waiterPath}) || decodeReq(t, bodies).LaunchToken != "" {
		t.Errorf("waiter malformed token: paths=%q bodies=%q", paths, bodies)
	}

	// 5. claude session-start with agent_id and valid token: no request at all.
	out = localHookRun(t, envWith(map[string]string{localapi.EnvLaunch: validToken}), strings.NewReader(claudeSubagentStart), "--client", "claude", "--event", "session-start")
	paths, _ = hub.take()
	if out != "" || len(paths) != 0 {
		t.Errorf("claude subagent: out=%q paths=%q", out, paths)
	}

	// 6. session-start and pre-invocation hooks with VECNET_LOCAL=0 and valid token:
	// only /v1/local/exclude, and the body must not contain vn_launch_.
	for _, tc := range []struct {
		name   string
		args   []string
		stdin  string
		silent string
	}{
		{"claude session-start", []string{"--client", "claude", "--event", "session-start"}, claudeSessionStart, ""},
		{"agy pre-invocation", []string{"--client", "agy", "--event", "pre-invocation"}, agyPrompt, "{}\n"},
	} {
		out = localHookRun(t, envWith(map[string]string{localapi.EnvOptOut: "0", localapi.EnvLaunch: validToken}), strings.NewReader(tc.stdin), tc.args...)
		paths, bodies = hub.take()
		if out != tc.silent || !slices.Equal(paths, []string{excludePath}) || len(bodies) != 1 || strings.Contains(bodies[0], "vn_launch_") {
			t.Errorf("%s opted out: out=%q paths=%q bodies=%q", tc.name, out, paths, bodies)
		}
	}

	// 7. waiter with VECNET_LOCAL=0 and valid token: no request at all.
	if localWaiterRun(t, t.Context(), envWith(map[string]string{localapi.EnvOptOut: "0", localapi.EnvLaunch: validToken}), strings.NewReader(claudeSessionStart), waiterArgs...) {
		t.Error("opted-out waiter unexpectedly woke")
	}
	if paths, _ := hub.take(); len(paths) != 0 {
		t.Errorf("opted-out waiter made requests: %q", paths)
	}

	// End-to-end: a hook with a well-formed unknown token still registers with the hub.
	e := testhub.StartLocal(t)
	e.Proc(250, 1, "claude")
	e.Self(250)
	hubEnv := localEnv(e.Paths.Home)
	hubEnv[localapi.EnvLaunch] = validToken
	if out := localHookRun(t, hubEnv, strings.NewReader(claudeSessionStart), "--client", "claude", "--event", "session-start"); out != "" {
		t.Errorf("end-to-end hook output: %q", out)
	}
	if n := e.Count(`SELECT count(*) FROM local_sessions WHERE session_id = ?`, idA); n != 1 {
		t.Errorf("end-to-end hook with unknown launch token registered %d sessions, want 1", n)
	}
}

func TestHookIgnoresInheritedSessionIDs(t *testing.T) {
	localHookTime(t, 20*time.Second)
	hub := &localRequests{answers: map[string]any{"/v1/local/hook": localapi.HookResponse{API: 1, Registered: true}}}
	p := standIn(t, hub)

	clean := map[string]string{"HOME": p.Home}
	dirty := map[string]string{
		"HOME":                             p.Home,
		"CLAUDE_CODE_SESSION_ID":           idB,
		"CLAUDE_PID":                       "4242",
		"ANTIGRAVITY_CONVERSATION_ID":      idB,
		"ANTIGRAVITY_ROOT_CONVERSATION_ID": idB,
		"CODEX_THREAD_ID":                  idB,
	}

	claudeSessionStart := `{"hook_event_name":"SessionStart","source":"startup","session_id":"` + idA + `","cwd":"/work/app"}`
	agySessionStart := `{"hookEventName":"SessionStart","conversationId":"` + idA + `","rootConversationId":"` + idA + `","cwd":"/work/app"}`

	for _, tc := range []struct {
		name  string
		args  []string
		stdin string
	}{
		{"claude session-start", []string{"--client", "claude", "--event", "session-start"}, claudeSessionStart},
		{"claude prompt", []string{"--client", "claude", "--event", "prompt"}, claudePrompt},
		{"agy session-start", []string{"--client", "agy", "--event", "session-start"}, agySessionStart},
		{"agy pre-invocation", []string{"--client", "agy", "--event", "pre-invocation"}, agyPrompt},
	} {
		localHookRun(t, clean, strings.NewReader(tc.stdin), tc.args...)
		_, cleanBodies := hub.take()
		localHookRun(t, dirty, strings.NewReader(tc.stdin), tc.args...)
		_, dirtyBodies := hub.take()
		if len(cleanBodies) != 1 || len(dirtyBodies) != 1 || cleanBodies[0] != dirtyBodies[0] {
			t.Errorf("%s:\nclean: %q\ndirty: %q", tc.name, cleanBodies, dirtyBodies)
		}
	}
}
