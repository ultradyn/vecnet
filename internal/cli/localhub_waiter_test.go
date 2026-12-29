//go:build linux

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/clientproc"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/testhub"
)

const (
	waiterPath = "POST /v1/local/waiter"

	claudeStart = `{"hook_event_name":"SessionStart","source":"startup","session_id":"` + idB + `","cwd":"/work/app"}`
	claudeStop  = `{"hook_event_name":"Stop","session_id":"` + idB + `","cwd":"/work/app"}`
)

// waiterEnv is a hub whose session idB runs in the client process 200. This test
// process is a waiter of it: the child of the shell 201, which Claude started. It
// takes the word of the fake process tree for the end of a process.
func waiterEnv(t *testing.T) *testhub.LocalEnv {
	t.Helper()
	e := testhub.StartLocal(t)
	localSession(e, 100, idA)
	localSession(e, 200, idB)
	e.Proc(201, 200, "sh")
	e.Self(201)
	installed(t, e.Paths, `{"schema": 1}`)
	tree, stdin, stop, exit := localHubTree, localWaiterStdin, localWaiterStop, localWaiterExit
	retry, maxRetry, pause := localWaiterRetry, localWaiterMaxRetry, localWaiterPause
	t.Cleanup(func() {
		localHubTree, localWaiterStdin, localWaiterStop, localWaiterExit = tree, stdin, stop, exit
		localWaiterRetry, localWaiterMaxRetry, localWaiterPause = retry, maxRetry, pause
	})
	awaitHookWorkers(t) // before these go back
	localHubTree, localWaiterStdin, localWaiterRetry = e.Tree, 20*time.Second, time.Millisecond
	localWaiterExit = func(tree clientproc.Tree, ctx context.Context, id clientproc.ID) error {
		for tree.Alive(id) && ctx.Err() == nil {
			time.Sleep(time.Millisecond)
		}
		return ctx.Err()
	}
	return e
}

func installed(t *testing.T, p localapi.Paths, text string) {
	t.Helper()
	if err := os.WriteFile(p.Install, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// localWaiterRun runs `vecnet local waiter`. A wake must print its text and exit
// 42. Any other end must print nothing and exit 0.
func localWaiterRun(t *testing.T, ctx context.Context, env map[string]string, stdin io.Reader, args ...string) (woke bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var out, errs bytes.Buffer
	code := RunContext(ctx, append([]string{"local", "waiter"}, args...), stdin, &out, &errs, func(k string) string { return env[k] })
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Error("the waiter had to be stopped")
	}
	wake := code == 42 && errs.String() == localapi.TextWake
	if out.Len() != 0 || !wake && (code != 0 || errs.Len() != 0) {
		t.Errorf("vecnet local waiter %q: exit %d, stdout %q, stderr %q", args, code, out.String(), errs.String())
	}
	return wake
}

var waiterArgs = []string{"--client", "claude"}

func refuseCredential(w http.ResponseWriter) {
	w.WriteHeader(401)
	_, _ = io.WriteString(w, `{"error":{"code":"unauthenticated","message":"no"}}`)
}

// holding answers no request before its client has left. It calls asked for each.
func holding(asked func(n int, body string)) http.Handler {
	requests := make(chan int, 1)
	requests <- 0
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		n := <-requests + 1
		requests <- n
		asked(n, string(body))
		<-r.Context().Done()
	})
}

func TestWaiterExitCodes(t *testing.T) {
	e := waiterEnv(t)
	env := localEnv(e.Paths.Home)
	run := func(stdin string) bool {
		t.Helper()
		return localWaiterRun(t, t.Context(), env, strings.NewReader(stdin), waiterArgs...)
	}
	sent := localapi.SendRequest{To: idB, Text: "x", Key: "k"}
	if code := e.Post(100, localapi.CallerShell, "/v1/local/send", sent, nil); code != 200 {
		t.Fatal(code)
	}
	if !run(claudeStop) {
		t.Error("no wake for a waiting message")
	}

	hub := &localRequests{answers: map[string]any{"/v1/local/waiter": localapi.WaitResponse{API: 1, Result: "not_needed"}}}
	quietly := func(name string, stdin string, requests int) {
		t.Helper()
		if run(stdin) {
			t.Errorf("%s: a wake", name)
		}
		if paths, _ := hub.take(); !slices.Equal(paths, slices.Repeat([]string{waiterPath}, requests)) {
			t.Errorf("%s: requests %q, want %d", name, paths, requests)
		}
	}
	p := standIn(t, hub)
	env = localEnv(p.Home)
	quietly("no install.json", claudeStop, 0)
	installed(t, p, `{"schema": 1, "disabled": true}`)
	quietly("disabled", claudeStop, 0)
	installed(t, p, `{"schema": 1, "disabled": false}`)
	quietly("not needed", claudeStop, 1)
	refusals := 0
	refusing := standIn(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		refusals++
		refuseCredential(w)
	}))
	installed(t, refusing, "{}")
	if localWaiterRun(t, t.Context(), localEnv(refusing.Home), strings.NewReader(claudeStop), waiterArgs...) || refusals != 3 {
		t.Errorf("a refused credential: %d requests, want 3 and no wake", refusals)
	}

	hub.answers["/v1/local/waiter"] = localapi.WaitResponse{API: 1, Result: "wake"}
	for name, stdin := range map[string]string{
		"no stdin": "", "junk": "{junk", "a list": "[]", "no session": `{"hook_event_name":"Stop"}`,
		"a subagent":  strings.Replace(claudeStop, "{", `{"agent_id":"x",`, 1),
		"a tool hook": strings.Replace(claudeStop, `"Stop"`, `"Other"`, 1),
		"2 MiB":       strings.TrimSuffix(claudeStop, "}") + `,"x":"` + strings.Repeat("x", 2<<20) + `"}`,
	} {
		quietly(name, stdin, 0)
	}
	for _, args := range [][]string{nil, {"--client", "agy"}, {"--client"}, {"--client", "claude", "x"}, {"--client", "claude", "--bogus"}, {"--help"}} {
		if localWaiterRun(t, t.Context(), env, strings.NewReader(claudeStop), args...) {
			t.Errorf("a wake with the arguments %q", args)
		}
	}
	env["VECNET_LOCAL"] = "0"
	quietly("opted out", claudeStop, 0)
	delete(env, "VECNET_LOCAL")

	client, _ := e.Tree.ID(200)
	lock, err := os.OpenFile(filepath.Join(p.Waiters, "200-"+client.Start+".lock"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	quietly("another waiter has the lock", claudeStart, 0)
	quietly("another waiter has the lock, at a prompt", claudePrompt, 0)
	lock.Close()

	if localWaiterRun(t, t.Context(), env, panicReader{}, waiterArgs...) {
		t.Error("a wake after a panic")
	}
	exit := localWaiterExit
	hub.answers["/v1/local/waiter"] = nil // so it would try for ever
	localWaiterExit = func(clientproc.Tree, context.Context, clientproc.ID) error { panic("watch") }
	if run(claudeStop) {
		t.Error("a wake after a panic in the watch")
	}
	localWaiterExit = exit
	hub.take()
}

// The waiter of a session's first hook has the lock until a wake. Those of later Stop
// hooks tell the hub that a turn has ended, whatever it answers.
func TestStopWaiterWithoutTheLock(t *testing.T) {
	e := waiterEnv(t)
	localHookTime(t, 2*time.Second)
	client, _ := e.Tree.ID(200)
	stop := func(h http.Handler) {
		t.Helper()
		p := standIn(t, h)
		installed(t, p, "{}")
		unlock, ok := localWaiterLock(p.Waiters, client)
		if !ok {
			t.Fatal("no lock")
		}
		defer unlock()
		if localWaiterRun(t, t.Context(), localEnv(p.Home), strings.NewReader(claudeStop), waiterArgs...) {
			t.Error("a wake")
		}
	}
	for name, answer := range map[string]any{"an answer": localapi.HookResponse{API: 1, Registered: true}, "a refusal": 409, "no answer": nil} {
		hub := &localRequests{answers: map[string]any{"/v1/local/hook": answer, "/v1/local/waiter": localapi.WaitResponse{API: 1, Result: "wake"}}}
		stop(hub)
		paths, bodies := hub.take()
		if !slices.Equal(paths, []string{"POST /v1/local/hook"}) {
			t.Fatalf("%s: requests %q, want one for the hook", name, paths)
		}
		var got localapi.HookRequest
		if err := json.Unmarshal([]byte(bodies[0]), &got); err != nil {
			t.Fatal(err)
		}
		if got.Client != "claude" || got.Event != "stop" || got.SessionID != idB || got.Cwd != "/work/app" || got.ClientDir == "" || got.Retry {
			t.Errorf("%s: request %+v", name, got)
		}
	}
	// Nobody waits for it, so a busy machine may take longer than a hook has.
	localHookTime(t, 10*time.Millisecond)
	given := make(chan bool, 1)
	stop(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
			given <- false
		case <-time.After(200 * time.Millisecond):
			given <- true
			w.WriteHeader(http.StatusConflict)
		}
	}))
	if !<-given {
		t.Error("the waiter gave up on a slow hub, which then never hears of the end of the turn")
	}
	asked := make(chan string, 9)
	localWaiterStop = 100 * time.Millisecond
	stop(holding(func(_ int, body string) { asked <- body })) // it must end by itself
	if len(asked) != 1 {
		t.Errorf("a silent hub: %d requests, want 1", len(asked))
	}
}

// A client that is still writing when its hook ends can take that for an error.
func TestWaiterReadsItsStdin(t *testing.T) {
	e := waiterEnv(t)
	env := localEnv(e.Paths.Home)
	stdin, w := io.Pipe()
	written := make(chan error, 1)
	go func() {
		_, err := io.WriteString(w, strings.TrimSuffix(claudeStop, "}")+`,"x":"`+strings.Repeat("x", 3<<20)+`"}`)
		w.Close()
		written <- err
	}()
	localWaiterRun(t, t.Context(), env, stdin, waiterArgs...)
	stdin.Close()
	if err := <-written; err != nil {
		t.Errorf("the client's write: %v", err)
	}

	localWaiterStdin = 50 * time.Millisecond
	stdin, w = io.Pipe()
	defer w.Close() // it never comes to its end
	if localWaiterRun(t, t.Context(), env, stdin, waiterArgs...) {
		t.Error("a wake without a payload")
	}
}

func TestWaiterEndsWithItsProcesses(t *testing.T) {
	for name, end := range map[string]func(e *testhub.LocalEnv, signal func()){
		"the client is killed": func(e *testhub.LocalEnv, _ func()) { e.Kill(200) },
		"the shell is killed":  func(e *testhub.LocalEnv, _ func()) { e.Kill(201) },
		"a signal":             func(_ *testhub.LocalEnv, signal func()) { signal() },
	} {
		t.Run(name, func(t *testing.T) {
			e := waiterEnv(t)
			asked := make(chan string, 1)
			p := standIn(t, holding(func(_ int, body string) { asked <- body }))
			installed(t, p, "{}")
			ctx, signal := context.WithCancel(t.Context())
			ended := make(chan bool, 1)
			go func() {
				ended <- localWaiterRun(t, ctx, localEnv(p.Home), strings.NewReader(claudeStop), waiterArgs...)
			}()
			<-asked
			select {
			case <-ended:
				t.Fatal("it did not wait")
			case <-time.After(100 * time.Millisecond):
			}
			end(e, signal)
			if <-ended {
				t.Error("a wake")
			}
		})
	}
}

// TestWaiterProcess is the process that TestWaiterSignals starts. The parent gives
// it its place in the process tree before it sends the payload.
func TestWaiterProcess(t *testing.T) {
	root := os.Getenv("VECNET_TEST_WAITER_TREE")
	if root == "" {
		return
	}
	localHubTree = clientproc.Tree{Root: root}
	localWaiterExit = func(_ clientproc.Tree, ctx context.Context, _ clientproc.ID) error {
		<-ctx.Done()
		return ctx.Err()
	}
	os.Exit(Run([]string{"local", "waiter", "--client", "claude"}, os.Stdin, os.Stdout, os.Stderr, os.Getenv))
}

// By itself Go answers some signals with a stack dump and exit code 2, which is a
// wake for Claude.
func TestWaiterSignals(t *testing.T) {
	e := waiterEnv(t)
	asked := make(chan string, 1)
	p := standIn(t, holding(func(_ int, body string) { asked <- body }))
	installed(t, p, "{}")
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGABRT} {
		t.Run(sig.String(), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestWaiterProcess$")
			cmd.Env = []string{cliIsolated + "=1", "VECNET_TEST_WAITER_TREE=" + e.Tree.Root}
			for name, value := range localEnv(p.Home) {
				cmd.Env = append(cmd.Env, name+"="+value)
			}
			var out, errs bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &errs
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			e.Proc(cmd.Process.Pid, 201, "vecnet")
			_, err = io.WriteString(stdin, claudeStop)
			if err = errors.Join(err, stdin.Close()); err != nil {
				t.Error(err)
			}
			select {
			case <-asked:
				if err := cmd.Process.Signal(sig); err != nil {
					t.Error(err)
				}
			case <-ctx.Done():
				t.Error("it did not ask the hub")
			}
			err = cmd.Wait()
			if err != nil || out.Len() != 0 || errs.Len() != 0 {
				t.Errorf("%v, stdout %.200q, %d bytes on stderr: %.200q; want exit 0 and no output", err, out.String(), errs.Len(), errs.String())
			}
		})
	}
}

// Claude waits at its end for the waiters of a session that nobody sits in front
// of, for up to 7 days.
func TestWaiterStaysOut(t *testing.T) {
	e := waiterEnv(t)
	hub := &localRequests{answers: map[string]any{"/v1/local/waiter": localapi.WaitResponse{API: 1, Result: "wake"}}}
	p := standIn(t, hub)
	installed(t, p, "{}")
	check := func(name string, waits bool, stdout string, argv ...string) {
		t.Helper()
		e.Proc(200, 1, "claude", append([]string{"claude"}, argv...)...)
		e.Proc(201, 200, "sh")
		e.Self(201)
		link := filepath.Join(e.Tree.Root, "200/fd/1")
		if err := errors.Join(os.Remove(link), os.Symlink(stdout, link)); err != nil {
			t.Fatal(err)
		}
		woke := localWaiterRun(t, t.Context(), localEnv(p.Home), strings.NewReader(claudeStop), waiterArgs...)
		if paths, _ := hub.take(); woke != waits || (len(paths) != 0) != waits {
			t.Errorf("%s: a wake %t, requests %q; want %t", name, woke, paths, waits)
		}
	}
	const terminal = "/dev/pts/1"
	check("interactive", true, terminal)
	check("interactive with a prompt", true, terminal, "fix it")
	for _, argv := range [][]string{
		{"-p", "x"}, {"x", "--print"}, {"--output-format", "json"}, {"--init-only"}, {"--sdk-url=x"},
		{"--agent-id", "t", "--parent-session-id", idA},
	} {
		check(strings.Join(argv, " "), false, terminal, argv...)
	}
	for _, stdout := range []string{"pipe:[123]", "socket:[123]", "/work/out.txt", "/dev/null"} {
		check("stdout is "+stdout, false, stdout, "x")
	}
	e.Proc(300, 1, "bash")
	e.Self(300)
	if localWaiterRun(t, t.Context(), localEnv(p.Home), strings.NewReader(claudeStop), waiterArgs...) {
		t.Error("a wake outside a client")
	}
	if paths, _ := hub.take(); len(paths) != 0 {
		t.Errorf("requests outside a client: %q", paths)
	}
}

// `enable` can replace the credential while a waiter runs.
func TestWaiterNewCredential(t *testing.T) {
	waiterEnv(t)
	var p localapi.Paths
	var bearers []string
	p = standIn(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		bearers = append(bearers, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		switch len(bearers) {
		case 2:
			if err := os.WriteFile(p.Credential, []byte("vn_principal_new\n"), 0o600); err != nil {
				t.Error(err)
			}
		case 5:
			_ = json.NewEncoder(w).Encode(localapi.WaitResponse{API: 1, Result: "wake"})
			return
		}
		refuseCredential(w)
	}))
	installed(t, p, "{}")
	if !localWaiterRun(t, t.Context(), localEnv(p.Home), strings.NewReader(claudeStop), waiterArgs...) {
		t.Error("it did not wait on")
	}
	if want := []string{"vn_principal_test", "vn_principal_test", "vn_principal_new", "vn_principal_new", "vn_principal_new"}; !slices.Equal(bearers, want) {
		t.Errorf("credentials %q, want %q", bearers, want)
	}
}

// A waiter that the hub does not support would keep the lock from the one of a newer
// vecnet. A hub that is older than the waiter is soon replaced by one that supports it.
func TestWaiterOfAnotherVersion(t *testing.T) {
	for _, c := range []struct {
		hub, details string
		asks         int
		wakes        bool
	}{
		{"newer", `{"min":2,"max":3}`, 1, false},
		{"older", `{"min":0,"max":0}`, 3, true},
		{"one that does not say", `{}`, 1, false},
	} {
		t.Run(c.hub, func(t *testing.T) {
			waiterEnv(t)
			asked := 0
			p := standIn(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if asked++; asked > 2 {
					_ = json.NewEncoder(w).Encode(localapi.WaitResponse{API: 1, Result: "wake"})
					return
				}
				w.WriteHeader(http.StatusConflict)
				_, _ = io.WriteString(w, `{"error":{"code":"api_unsupported","message":"no","details":`+c.details+`}}`)
			}))
			installed(t, p, "{}")
			woke := localWaiterRun(t, t.Context(), localEnv(p.Home), strings.NewReader(claudeStop), waiterArgs...)
			if woke != c.wakes || asked != c.asks {
				t.Errorf("it asked %d times and woke %t, want %d and %t", asked, woke, c.asks, c.wakes)
			}
		})
	}
}

// After a /clear the payload's id is an old one. With session-start the hub would
// go back to it.
func TestWaiterRetryNeverRegisters(t *testing.T) {
	waiterEnv(t)
	bodies := make(chan string, 3)
	held := holding(func(int, string) {})
	n := 0
	p := standIn(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies <- string(body)
		switch n++; n {
		case 1:
			_ = json.NewEncoder(w).Encode(localapi.WaitResponse{API: 1, Result: "restart", RetryMS: 1})
		case 2:
			panic(http.ErrAbortHandler)
		default:
			held.ServeHTTP(w, r)
		}
	}))
	installed(t, p, "{}")
	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan bool, 1)
	env := localEnv(p.Home)
	env[localapi.EnvLaunch] = "vn_launch_" + strings.Repeat("A", 43)
	go func() {
		ended <- localWaiterRun(t, ctx, env, strings.NewReader(claudeStart), waiterArgs...)
	}()
	for i, want := range []struct {
		event, source, token string
		retry                bool
	}{{"session-start", "startup", env[localapi.EnvLaunch], false}, {"stop", "", "", true}, {"stop", "", "", true}} {
		var got localapi.HookRequest
		if err := json.Unmarshal([]byte(<-bodies), &got); err != nil {
			t.Fatal(err)
		}
		if got.Event != want.event || got.Source != want.source || got.LaunchToken != want.token || got.Retry != want.retry || got.SessionID != idB || got.ClientDir != filepath.Join(p.Home, ".claude") {
			t.Errorf("request %d: %+v, want %+v", i+1, got, want)
		}
	}
	cancel()
	if <-ended {
		t.Error("a wake")
	}
}

// Many waiters lose the same hub at once, and it can stay away for hours.
func TestWaiterBackoff(t *testing.T) {
	first := localWaiterRetry
	waiterEnv(t)
	var pauses []time.Duration
	localWaiterPause = func(d time.Duration) <-chan time.Time {
		pauses = append(pauses, d)
		return time.After(0)
	}
	const breaks = -1
	var answers []int // to each request: a restart with this retry_ms, or a broken connection
	hold := func() {}
	n := 0
	p := standIn(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if n++; n > len(answers) {
			_ = json.NewEncoder(w).Encode(localapi.WaitResponse{API: 1, Result: "wake"})
			return
		}
		if answers[n-1] == breaks {
			hold()
			panic(http.ErrAbortHandler)
		}
		_ = json.NewEncoder(w).Encode(localapi.WaitResponse{API: 1, Result: "restart", RetryMS: answers[n-1]})
	}))
	installed(t, p, "{}")
	run := func() {
		t.Helper()
		n, pauses = 0, nil
		if !localWaiterRun(t, t.Context(), localEnv(p.Home), strings.NewReader(claudeStop), waiterArgs...) {
			t.Error("no wake")
		}
	}

	localWaiterRetry = first
	answers = []int{breaks, breaks, breaks, breaks, breaks, breaks, breaks, 5000, breaks, 0, breaks, 60_000}
	run()
	var got []float64
	for _, d := range pauses {
		got = append(got, d.Seconds())
	}
	if want := []float64{1, 2, 4, 8, 16, 30, 30, 5, 10, 1, 2, 30}; !slices.Equal(got, want) {
		t.Errorf("pauses of %v s, want %v", got, want)
	}

	// A connection that was good for longer than the longest pause was a hub's.
	localWaiterMaxRetry = 50 * time.Millisecond
	hold = func() {
		if n == 3 {
			time.Sleep(60 * time.Millisecond)
		}
	}
	answers = []int{breaks, breaks, breaks}
	localWaiterRetry = time.Millisecond
	run()
	if len(pauses) != 3 || pauses[2] != localWaiterRetry {
		t.Errorf("pauses of %v, want the last to be the shortest", pauses)
	}
}

// `disable` stops the hub, so each waiter notices at its next attempt.
func TestWaiterEndsAfterDisable(t *testing.T) {
	waiterEnv(t)
	var p localapi.Paths
	requests := 0
	p = standIn(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		if requests++; requests == 3 {
			installed(t, p, `{"disabled": true}`)
		}
		panic(http.ErrAbortHandler)
	}))
	installed(t, p, "{}")
	if localWaiterRun(t, t.Context(), localEnv(p.Home), strings.NewReader(claudeStop), waiterArgs...) || requests != 3 {
		t.Errorf("%d requests, want 3 and no wake", requests)
	}
}

func TestWaiterLocks(t *testing.T) {
	e := waiterEnv(t)
	dead := filepath.Join(e.Paths.Waiters, "999-1.lock")
	other := filepath.Join(e.Paths.Waiters, "notes.txt")
	client, _ := e.Tree.ID(100)
	alive := filepath.Join(e.Paths.Waiters, "100-"+client.Start+".lock")
	if err := os.Mkdir(e.Paths.Waiters, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{dead, other, alive} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	client, _ = e.Tree.ID(200)
	unlock, ok := localWaiterLock(e.Paths.Waiters, client)
	if !ok {
		t.Fatal("no lock")
	}
	if _, ok := localWaiterLock(e.Paths.Waiters, client); ok {
		t.Error("two waiters have the lock of one client")
	}
	unlock()
	unlock, ok = localWaiterLock(e.Paths.Waiters, client)
	if !ok {
		t.Fatal("the lock was not given back")
	}
	unlock()
	for path, want := range map[string]bool{dead: false, other: true, alive: true, filepath.Join(e.Paths.Waiters, "200-"+client.Start+".lock"): true} {
		if _, err := os.Stat(path); (err == nil) != want {
			t.Errorf("%s: %v, want it to exist: %t", filepath.Base(path), err, want)
		}
	}
}
