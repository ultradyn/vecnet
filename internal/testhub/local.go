//go:build linux

package testhub

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/XertroV/vecnet/internal/clientproc"
	"github.com/XertroV/vecnet/internal/httpapi"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localhub"
	"github.com/XertroV/vecnet/internal/localsock"
)

// LocalEnv is a local hub over a fake process tree, which has only process 1 at
// first. It serves on Paths.Socket, except in a synctest bubble. Call its methods
// from one goroutine at a time.
type LocalEnv struct {
	Hub     *hub.Hub
	Service *localhub.Service // Poll 10 ms, WakeCheck 50 ms
	Clock   *FakeClock
	Tree    clientproc.Tree
	Paths   localapi.Paths // Home is a short directory under /tmp

	t          *testing.T
	handler    http.Handler
	credential string
	procs      map[int]localProc
	tick       func() int64
}

type localProc struct {
	ppid        int
	comm, start string
}

// StartLocal builds a local hub. Its clock starts at the current time and moves
// only with Clock.Advance. change adjusts the options before the service is
// made. Nothing calls Service.Run.
func StartLocal(t *testing.T, change ...func(*localhub.Options)) *LocalEnv {
	t.Helper()
	// t.TempDir can be too long for the path of a Unix socket.
	home, err := os.MkdirTemp("/tmp", "vecnet-local-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	e := &LocalEnv{
		Clock: NewFakeClock(time.Now().UTC().Truncate(time.Millisecond)),
		t:     t,
		procs: map[int]localProc{},
	}
	e.tick = ticks(e.Clock)
	e.Tree = clientproc.Tree{Root: t.TempDir(), Clock: e.tick}
	e.put(filepath.Join(e.Tree.Root, "sys/kernel/random/boot_id"), "11111111-2222-3333-4444-555555555555\n")
	e.Proc(1, 0, "systemd")

	if e.Paths, err = localapi.PathsFor(home); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.Paths.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	db := FreshStore(t, e.Paths.DB)
	if err := hub.CheckMode(ctx, db, true); err != nil {
		t.Fatal(err)
	}
	if e.Hub, err = hub.New(db, hub.LocalConfig(e.Paths.Dir), e.Clock.Now); err != nil {
		t.Fatal(err)
	}
	machine, err := e.Hub.EnsureMachine(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if e.credential, err = e.Hub.ReissueMachine(ctx, machine); err != nil {
		t.Fatal(err)
	}
	e.put(e.Paths.Credential, e.credential+"\n")
	stop, drain := make(chan struct{}), httpapi.NewDrain()
	o := localhub.Options{
		Hub: e.Hub, Machine: machine, Paths: e.Paths, Tree: e.Tree, Version: "0.0.0-test", Stop: drain.C(),
		Poll: 10 * time.Millisecond, WakeCheck: 50 * time.Millisecond,
	}
	for _, f := range change {
		f(&o)
	}
	e.Service = localhub.New(o)
	srv := httpapi.NewLocalServer(httpapi.LocalDeps{Hub: e.Hub, Local: e.Service, Machine: machine, Stop: stop, Drain: drain})
	e.handler = srv.Handler
	if inBubble() { // which a goroutine that waits for the network never lets become idle
		t.Cleanup(func() { drain.Announce(httpapi.DefaultRestartRetry) }) // a bubble ends after its goroutines
		return e
	}
	ln, err := localsock.Listen(e.Paths.Socket, os.Getuid())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		drain.Announce(httpapi.DefaultRestartRetry)
		close(stop)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(ctx); err != nil {
			t.Errorf("testhub: a request to the local hub did not end: %v", err)
			_ = srv.Close()
		}
		<-done
	})
	return e
}

// ticks returns the clock of a process tree. It follows clock, and moves on by at least one
// tick at each look, so that no two events are at the same time.
func ticks(clock *FakeClock) func() int64 {
	var mu sync.Mutex
	began, last := clock.Now(), int64(5000)
	return func() int64 {
		mu.Lock()
		defer mu.Unlock()
		last = max(last+1, 5000+int64(clock.Now().Sub(began)/(10*time.Millisecond)))
		return last
	}
}

// inBubble reports whether the caller runs in a synctest bubble. Outside one,
// Wait panics.
func inBubble() (in bool) {
	defer func() { in = recover() == nil }()
	synctest.Wait()
	return true
}

// Self puts this test process under ppid, for calls through the real socket.
func (e *LocalEnv) Self(ppid int) {
	e.t.Helper()
	e.Proc(os.Getpid(), ppid, "vecnet")
}

// Post calls the handler as process pid and returns the status. Without in it
// is a GET. On an error answer, out gets the "error" object.
func (e *LocalEnv) Post(pid int, c localapi.Caller, path string, in, out any) int {
	e.t.Helper()
	method, body := http.MethodGet, []byte(nil)
	if in != nil {
		method = http.MethodPost
		var err error
		if body, err = json.Marshal(in); err != nil {
			e.t.Fatal(err)
		}
	}
	r := httptest.NewRequest(method, path, bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+e.credential)
	r.Header.Set(localapi.HeaderAPI, strconv.Itoa(localapi.API))
	if c != localapi.CallerNone {
		r.Header.Set(localapi.HeaderCaller, string(c))
	}
	w := httptest.NewRecorder()
	e.handler.ServeHTTP(w, r.WithContext(localsock.WithPID(r.Context(), pid)))
	raw := json.RawMessage(w.Body.Bytes())
	if w.Code > 299 {
		var refused struct{ Error json.RawMessage }
		if err := json.Unmarshal(raw, &refused); err != nil {
			e.t.Fatalf("testhub: %s answers %d without an error object: %s", path, w.Code, raw)
		}
		raw = refused.Error
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			e.t.Fatalf("testhub: %s answers %s: %v", path, raw, err)
		}
	}
	return w.Code
}

// Proc starts process pid below ppid. If the pid is in use, its process ends
// first. argv includes argv[0] and defaults to comm. Standard output is
// /dev/pts/1.
func (e *LocalEnv) Proc(pid, ppid int, comm string, argv ...string) {
	e.t.Helper()
	if _, ok := e.procs[pid]; ok {
		e.Kill(pid)
	}
	if len(argv) == 0 {
		argv = []string{comm}
	}
	e.put(e.proc(pid, "comm"), comm+"\n")
	e.put(e.proc(pid, "cmdline"), strings.Join(argv, "\x00")+"\x00")
	e.link(e.proc(pid, "fd/1"), "/dev/pts/1")
	e.Exe(pid, "/usr/bin/"+comm)
	e.Namespace(pid, 1)
	e.procs[pid] = localProc{ppid: ppid, comm: comm, start: strconv.FormatInt(e.tick(), 10)}
	e.family(pid, ppid)
}

// Exe sets the executable of a process, by default /usr/bin/<comm>.
func (e *LocalEnv) Exe(pid int, path string) {
	e.t.Helper()
	e.link(e.proc(pid, "exe"), path)
}

// Environ sets the variables a process started with, each as NAME=value.
func (e *LocalEnv) Environ(pid int, vars ...string) {
	e.t.Helper()
	e.put(e.proc(pid, "environ"), strings.Join(vars, "\x00")+"\x00")
}

// Namespace writes pid's status file with depth pids in NSpid (1 for the hub's
// own process namespace).
func (e *LocalEnv) Namespace(pid, depth int) {
	e.t.Helper()
	if depth < 1 {
		e.t.Fatalf("testhub: namespace depth %d must be at least 1", depth)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "NSpid:\t%d", pid)
	for i := 1; i < depth; i++ {
		fmt.Fprintf(&b, "\t%d", i+1)
	}
	b.WriteByte('\n')
	e.put(e.proc(pid, "status"), b.String())
}

// Kill ends a process. Its children go to process 1.
func (e *LocalEnv) Kill(pid int) {
	e.t.Helper()
	ppid := e.procs[pid].ppid
	delete(e.procs, pid)
	for child, p := range e.procs {
		if p.ppid == pid {
			p.ppid = 1
			e.procs[child] = p
			e.family(child)
		}
	}
	// In one step: the hub may be reading it.
	if err := os.Rename(e.proc(pid, ""), filepath.Join(e.t.TempDir(), "ended")); err != nil {
		e.t.Fatal(err)
	}
	e.family(ppid, 1)
}

// family writes the stat and children files of those of pids that run.
func (e *LocalEnv) family(pids ...int) {
	e.t.Helper()
	for _, pid := range pids {
		p, ok := e.procs[pid]
		if !ok {
			continue
		}
		e.put(e.proc(pid, "stat"), fmt.Sprintf("%d (%s) S %d 1 1 0 -1 4194304 1 0 0 0 2 1 0 0 20 0 1 0 %s 1000 10 0\n",
			pid, p.comm, p.ppid, p.start))
		var children strings.Builder
		for child, c := range e.procs {
			if c.ppid == pid {
				fmt.Fprintf(&children, "%d ", child)
			}
		}
		e.put(e.proc(pid, fmt.Sprintf("task/%d/children", pid)), children.String())
	}
}

// ClaudeRow writes the row that Claude Code keeps for process pid, in
// <home>/.claude/sessions: directory /work/row, version 2.1.357, title row-<pid>
// and tmux pane %<pid>. When updated is given and non-zero, it sets statusUpdatedAt.
func (e *LocalEnv) ClaudeRow(pid int, id, status string, updated ...time.Time) {
	e.t.Helper()
	fields := map[string]any{
		"pid": pid, "sessionId": id, "procStart": e.procs[pid].start, "status": status, "cwd": "/work/row",
		"version": "2.1.357", "name": fmt.Sprintf("row-%d", pid), "tmux": fmt.Sprintf("s:@0.%%%d", pid),
	}
	if len(updated) > 0 && !updated[0].IsZero() {
		fields["statusUpdatedAt"] = updated[0].UnixMilli()
	}
	row, err := json.Marshal(fields)
	if err != nil {
		e.t.Fatal(err)
	}
	e.put(filepath.Join(e.Paths.Home, ".claude/sessions", strconv.Itoa(pid)+".json"), string(row))
}

// AgyLock gives pid the presence lock of a conversation, in place of the one it
// held.
func (e *LocalEnv) AgyLock(pid int, conversationID string) {
	e.t.Helper()
	e.put(e.proc(pid, "fdinfo/9"), "pos:\t0\nflags:\t02100002\nlock:\t1: FLOCK  ADVISORY  WRITE 1 fc:06:13 0 EOF\n")
	e.link(e.proc(pid, "fd/9"), filepath.Join(e.Paths.Home, ".gemini/antigravity-cli/presence", conversationID+".lock"))
}

// AgySummary writes a conversation's row in the database of agy in the test home,
// in place of the one it had. When updated is given and non-zero, it sets
// last_modified_time.
func (e *LocalEnv) AgySummary(id, title, status string, updated ...time.Time) {
	e.t.Helper()
	dir := filepath.Join(e.Paths.Home, ".gemini/antigravity-cli")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		e.t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "conversation_summaries.db")+"?_pragma=journal_mode(WAL)&_pragma=synchronous(OFF)")
	if err != nil {
		e.t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS conversation_summaries (conversation_id text, title text NOT NULL DEFAULT "",
		status text NOT NULL DEFAULT "", last_modified_time text NOT NULL DEFAULT "", PRIMARY KEY (conversation_id))`); err != nil {
		e.t.Fatal(err)
	}
	var modified string
	if len(updated) > 0 && !updated[0].IsZero() {
		modified = updated[0].UTC().Format("2006-01-02 15:04:05.999999999Z07:00")
	}
	if _, err := db.Exec(`INSERT OR REPLACE INTO conversation_summaries(conversation_id, title, status, last_modified_time) VALUES (?, ?, ?, ?)`,
		id, title, status, modified); err != nil {
		e.t.Fatal(err)
	}
}

// Hook runs one hook as process pid.
func (e *LocalEnv) Hook(pid int, r localapi.HookRequest) localapi.HookResponse {
	e.t.Helper()
	resp, err := e.Service.Hook(context.Background(), pid, r)
	if err != nil {
		e.t.Fatalf("testhub: %s %s hook of process %d: %v", r.Client, r.Event, pid, err)
	}
	return resp
}

// Count returns the number that query selects.
func (e *LocalEnv) Count(query string, args ...any) (n int) {
	e.t.Helper()
	if err := e.Hub.DB.QueryRow(query, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// Wrote reports whether anything was committed to the database while f ran.
func (e *LocalEnv) Wrote(f func()) bool {
	e.t.Helper()
	ctx := context.Background()
	db, err := sql.Open("sqlite", "file:"+e.Paths.DB)
	if err != nil {
		e.t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Conn(ctx) // data_version compares only on one connection
	if err != nil {
		e.t.Fatal(err)
	}
	defer conn.Close()
	version := func() (n int) {
		e.t.Helper()
		if err := conn.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&n); err != nil {
			e.t.Fatal(err)
		}
		return n
	}
	before := version()
	f()
	return version() != before
}

func (e *LocalEnv) proc(pid int, name string) string {
	return filepath.Join(e.Tree.Root, strconv.Itoa(pid), name)
}

// put writes a file in one step, because the hub may be reading it.
func (e *LocalEnv) put(path, text string) {
	e.t.Helper()
	e.replace(path, func(next string) error { return os.WriteFile(next, []byte(text), 0o600) })
}

func (e *LocalEnv) link(path, target string) {
	e.t.Helper()
	e.replace(path, func(next string) error { return os.Symlink(target, next) })
}

func (e *LocalEnv) replace(path string, write func(next string) error) {
	e.t.Helper()
	next := path + ".next"
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), write(next), os.Rename(next, path)); err != nil {
		e.t.Fatal(err)
	}
}
