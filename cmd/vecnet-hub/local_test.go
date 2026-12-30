//go:build linux

package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localconfig"
	"github.com/XertroV/vecnet/internal/localhub"
	"github.com/XertroV/vecnet/internal/selfupdate"
	"github.com/XertroV/vecnet/internal/selfupdate/selfupdatetest"
	"github.com/XertroV/vecnet/internal/store"
	"github.com/XertroV/vecnet/internal/testhub"
)

const (
	localA = "aaaaaaaa-0000-4000-8000-000000000001"
	localB = "bbbbbbbb-0000-4000-8000-000000000002"
)

// localHome is an empty home directory with a path short enough for the socket.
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

// homeEnv is an environment with p's home and vars, each as NAME=value.
func homeEnv(p localapi.Paths, vars ...string) func(string) string {
	return func(name string) string {
		if name == "HOME" {
			return p.Home
		}
		for _, v := range vars {
			if value, ok := strings.CutPrefix(v, name+"="); ok {
				return value
			}
		}
		return ""
	}
}

// startLocalHub runs --local until stop is called or the test ends, and waits
// for its socket.
func startLocalHub(t *testing.T, p localapi.Paths, getenv func(string) string) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	out, done := &lockedBuffer{}, make(chan error, 1)
	go func() { done <- run(ctx, []string{"--local"}, out, getenv) }()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("the local hub ended with: %v", err)
				}
			case <-time.After(smokeShutdownBudget):
				t.Errorf("the local hub did not stop within %s", smokeShutdownBudget)
			}
		})
	}
	t.Cleanup(stop)
	for end := time.Now().Add(bootHubReadiness); !strings.Contains(out.String(), "listening on "+p.Socket); time.Sleep(10 * time.Millisecond) {
		select {
		case err := <-done:
			done <- nil
			t.Fatalf("the local hub ended before it listened: %v", err)
		default:
		}
		if time.Now().After(end) {
			t.Fatalf("no socket within %s; output: %s", bootHubReadiness, out.String())
		}
	}
	return stop
}

// refusedLocal is for a start that must fail. One that does not is stopped.
func refusedLocal(getenv func(string) string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return run(ctx, args, &bytes.Buffer{}, getenv)
}

func dialLocal(t *testing.T, p localapi.Paths) *localapi.Client {
	t.Helper()
	c, err := localapi.Dial(p)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// askLocal sends one request. A nil in is a GET.
func askLocal(c *localapi.Client, caller localapi.Caller, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	method := "GET"
	if in != nil {
		method = "POST"
	}
	return c.Do(ctx, method, path, caller, in, out)
}

// tcpListeners counts the TCP ports that this process listens on.
func tcpListeners(t *testing.T) (n int) {
	t.Helper()
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	mine := map[string]bool{}
	for _, fd := range fds {
		target, _ := os.Readlink("/proc/self/fd/" + fd.Name())
		if inode, ok := strings.CutPrefix(target, "socket:["); ok {
			mine[strings.TrimSuffix(inode, "]")] = true
		}
	}
	for _, table := range []string{"tcp", "tcp6"} {
		raw, err := os.ReadFile("/proc/self/net/" + table)
		if errors.Is(err, fs.ErrNotExist) { // a kernel without IPv6
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.Lines(string(raw)) {
			if f := strings.Fields(line); len(f) > 9 && f[3] == "0A" && mine[f[9]] {
				n++
			}
		}
	}
	return n
}

func TestLocalHubStarts(t *testing.T) {
	p := localHome(t)
	other, ports := filepath.Join(t.TempDir(), "data"), tcpListeners(t)
	env := homeEnv(p, "VECNET_LISTEN=127.0.0.1:0", "VECNET_DATA_DIR="+other, "VECNET_PUBLIC_URL=://", "VECNET_RELOCATED_TO=https://next.example",
		"VECNET_RESTART_RETRY_MS=never", "VECNET_DEFAULT_TTL=never")
	startLocalHub(t, p, env)
	for path, want := range map[string]fs.FileMode{
		p.Dir: fs.ModeDir | 0o700, p.Socket: fs.ModeSocket | 0o600, p.Credential: 0o600, p.Lock: 0o600,
		p.DB: 0o600, p.DB + "-wal": 0o600, p.DB + "-shm": 0o600,
	} {
		if st, err := os.Lstat(path); err != nil {
			t.Error(err)
		} else if st.Mode() != want {
			t.Errorf("%s has mode %v, want %v", filepath.Base(path), st.Mode(), want)
		}
	}
	if n := tcpListeners(t); n != ports {
		t.Errorf("it listens on %d TCP ports", n-ports)
	}
	if _, err := os.Stat(other); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("VECNET_DATA_DIR was used: %v", err)
	}
	var status localapi.Status
	if err := askLocal(dialLocal(t, p), localapi.CallerNone, "/v1/local/status", nil, &status); err != nil || status.API != 1 || status.Version != "dev" {
		t.Errorf("status %+v, %v", status, err)
	}

	if err := refusedLocal(env, "--local"); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Errorf("a second hub: %v, want an error containing \"already running\"", err)
	}
	if err := askLocal(dialLocal(t, p), localapi.CallerNone, "/v1/local/status", nil, nil); err != nil {
		t.Errorf("the first hub after the second one gave up: %v", err)
	}
}

// With nothing replaced for the test, the hub looks for its callers in the
// processes of this machine, and deletes what is old.
func TestLocalHubWorksByItself(t *testing.T) {
	p := localHome(t)
	startLocalHub(t, p, homeEnv(p))()
	edit(t, p.DB, `INSERT INTO audit(rowid, at, actor, action) VALUES (0, '2020-01-01T00:00:00.000Z', 'x', 'long ago')`)
	startLocalHub(t, p, homeEnv(p))
	var refused *localapi.Error
	if err := askLocal(dialLocal(t, p), localapi.CallerShell, "/v1/local/whoami", nil, nil); errors.As(err, &refused) && refused.Code == localapi.CodeCallerUnknown {
		t.Errorf("a caller on this machine: %v", err)
	}
	for end := time.Now().Add(20 * time.Second); strings.Contains(contents(t, p.DB), "long ago"); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("an audit row of 2020 is still there")
		}
	}
}

func TestLocalHubReissues(t *testing.T) {
	p := localHome(t)
	e := testhub.StartLocal(t) // for its process tree
	e.Proc(100, 1, "claude")
	e.Proc(200, 1, "claude")
	withServeHook(t, func(c *serveConfig) { c.Tree = e.Tree })
	stop := startLocalHub(t, p, homeEnv(p))
	old := dialLocal(t, p)
	for pid, id := range map[int]string{100: localA, 200: localB} {
		e.Self(pid)
		if err := askLocal(old, localapi.CallerNone, "/v1/local/hook", localapi.HookRequest{Client: "claude", Event: "prompt", SessionID: id}, nil); err != nil {
			t.Fatal(err)
		}
	}
	e.Self(100)
	if err := askLocal(old, localapi.CallerShell, "/v1/local/send", localapi.SendRequest{To: localB, Text: "one", Key: "k"}, nil); err != nil {
		t.Fatal(err)
	}
	stop()

	// With its credential file the hub keeps the credential, and makes it private.
	if err := os.Chmod(p.Credential, 0o644); err != nil {
		t.Fatal(err)
	}
	stop = startLocalHub(t, p, homeEnv(p))
	if st, err := os.Stat(p.Credential); err != nil || st.Mode() != 0o600 {
		t.Errorf("the credential file: %v, %v; want mode 0600", st, err)
	}
	if err := askLocal(old, localapi.CallerShell, "/v1/local/whoami", nil, nil); err != nil {
		t.Errorf("the credential after a restart: %v", err)
	}
	stop()

	if err := errors.Join(os.Remove(p.Credential), os.Chmod(p.DB, 0o644)); err != nil {
		t.Fatal(err)
	}
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: p.Socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	stale.Close()
	startLocalHub(t, p, homeEnv(p))
	var refused *localapi.Error
	if err := askLocal(old, localapi.CallerShell, "/v1/local/whoami", nil, nil); !errors.As(err, &refused) || refused.Status != 401 {
		t.Errorf("the old credential: %v, want 401", err)
	}
	e.Self(200)
	var box localapi.Inbox
	if err := askLocal(dialLocal(t, p), localapi.CallerShell, "/v1/local/inbox", nil, &box); err != nil || len(box.Messages) != 1 || box.Messages[0].Text != "one" {
		t.Errorf("the inbox with the new credential: %+v, %v; want the message", box, err)
	}
	for _, path := range []string{p.Credential, p.DB} {
		if st, err := os.Stat(path); err != nil || st.Mode() != 0o600 {
			t.Errorf("%s: %v, %v; want mode 0600", filepath.Base(path), st, err)
		}
	}
	if left, err := filepath.Glob(filepath.Join(p.Dir, ".*")); err != nil || len(left) != 0 {
		t.Errorf("left behind: %v, %v", left, err)
	}
}

// A credential that works, but is not the machine's, would leave every client with 401.
func TestLocalHubReplacesAnothersCredential(t *testing.T) {
	p := localHome(t)
	startLocalHub(t, p, homeEnv(p))()
	db, err := store.OpenWithSynchronous(p.DB, "normal")
	if err != nil {
		t.Fatal(err)
	}
	h, err := hub.New(db, hub.LocalConfig(p.Dir), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, others, err := h.AddPrincipal(t.Context(), "another")
	if err := errors.Join(err, db.Close(), os.WriteFile(p.Credential, []byte(others+"\n"), 0o600)); err != nil {
		t.Fatal(err)
	}
	startLocalHub(t, p, homeEnv(p))
	if err := askLocal(dialLocal(t, p), localapi.CallerNone, "/v1/local/status", nil, nil); err != nil {
		t.Errorf("the hub does not take the credential in its file: %v", err)
	}
}

// A waiter or a wait that is parked must not hold up a stop, and learns that it is one.
func TestLocalHubStopsBesideAWaiter(t *testing.T) {
	p := localHome(t)
	e := testhub.StartLocal(t) // for its process tree
	e.Proc(100, 1, "claude")
	e.Proc(200, 1, "agy")
	e.AgyLock(200, localB)
	withServeHook(t, func(c *serveConfig) { c.Tree = e.Tree })
	stop := startLocalHub(t, p, homeEnv(p))
	c := dialLocal(t, p)
	// park makes a request that stays open from below process pid.
	park := func(pid int, caller localapi.Caller, path string, in any) (ended func()) {
		e.Self(pid)
		var got localapi.WaitResponse
		done := make(chan error, 1)
		go func() { done <- askLocal(c, caller, path, in, &got) }()
		var who localapi.Whoami
		for end := time.Now().Add(20 * time.Second); !who.Wake; time.Sleep(10 * time.Millisecond) {
			if err := askLocal(c, localapi.CallerShell, "/v1/local/whoami", nil, &who); time.Now().After(end) {
				t.Fatalf("%s is not parked within 20 s: %+v, %v", path, who, err)
			}
		}
		return func() {
			if err := <-done; err != nil || got != (localapi.WaitResponse{API: 1, Result: "restart", RetryMS: 1000}) {
				t.Errorf("%s got %+v, %v; want restart", path, got, err)
			}
		}
	}
	waiter := park(100, localapi.CallerNone, "/v1/local/waiter", localapi.HookRequest{Client: "claude", Event: "prompt", SessionID: localA})
	e.Self(200)
	if err := askLocal(c, localapi.CallerNone, "/v1/local/hook", localapi.HookRequest{Client: "agy", Event: "prompt", SessionID: localB}, nil); err != nil {
		t.Fatal(err)
	}
	wait := park(200, localapi.CallerAgyMCP(localB, localB), "/v1/local/wait", struct{}{})
	stop()
	waiter()
	wait()
}

// The switch is turned on while the hub runs and a waiter is parked.
func TestLocalHubUpdatesItself(t *testing.T) {
	withVersion(t, "0.3.0")
	p := localHome(t)
	e := testhub.StartLocal(t) // for its process tree
	e.Proc(100, 1, "claude")
	reg, hits := countingRegistry(t, "0.3.1")
	host := selfupdatetest.New("0.3.0")
	var update *selfupdate.Service
	var asks atomic.Int32 // npm runs that may ask for a newer npm
	withServeHook(t, func(c *serveConfig) {
		c.Tree = e.Tree
		c.UpdateSetup = func(s *selfupdate.Service) {
			s.Checker.URL, s.Checker.Client, s.Checker.InitialDelay = reg.URL, reg.Client(), time.Millisecond
			s.Sys, s.Install = host.System(), host.Install
			npm := s.Sys.Run
			s.Sys.Run = func(ctx context.Context, name string, args, env []string) ([]byte, error) {
				if name != selfupdatetest.Exe && !slices.Contains(env, "npm_config_update_notifier=false") {
					asks.Add(1)
				}
				return npm(ctx, name, args, env)
			}
			update = s
		}
	})
	out, done := &lockedBuffer{}, make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { done <- run(ctx, []string{"--local"}, out, homeEnv(p)) }()
	waitUntil(t, bootHubReadiness, "the socket", func() bool { return strings.Contains(out.String(), "listening on "+p.Socket) })

	e.Self(100)
	c := dialLocal(t, p)
	var got localapi.WaitResponse
	ended := make(chan error, 1)
	go func() {
		ended <- askLocal(c, localapi.CallerNone, "/v1/local/waiter", localapi.HookRequest{Client: "claude", Event: "prompt", SessionID: localA}, &got)
	}()
	waitUntil(t, 20*time.Second, "the waiter", func() bool {
		var who localapi.Whoami
		return askLocal(c, localapi.CallerShell, "/v1/local/whoami", nil, &who) == nil && who.Wake
	})
	if n := hits.Load(); n != 0 {
		t.Errorf("the registry was asked %d times while updates were off", n)
	}
	if err := localconfig.Set(p.Config, "updates.auto", true); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		var re *restartError
		if !errors.As(err, &re) || re.exe != selfupdatetest.Exe {
			t.Fatalf("the hub ended with %v, want a restart of %s", err, selfupdatetest.Exe)
		}
	case <-time.After(smokeShutdownBudget):
		t.Fatal("the hub did not restart")
	}
	if err := <-ended; err != nil || got.Result != "restart" {
		t.Errorf("the waiter got %+v, %v; want restart", got, err)
	}
	if n := len(host.Installs()); n != 1 || asks.Load() != 0 {
		t.Errorf("%d installs, %d runs of npm that may ask for a newer npm", n, asks.Load())
	}
	unlock, err := lockLocal(p.Lock)
	if err != nil {
		t.Fatalf("the lock after the hub ended: %v", err)
	}
	unlock()
	if update.Checker.Interval != 6*time.Hour || update.EphemeralListen || !update.Rollback || update.NPMStopGrace != 60*time.Second {
		t.Errorf("interval %v, ephemeral %v, rollback %v, grace %v", update.Checker.Interval, update.EphemeralListen, update.Rollback, update.NPMStopGrace)
	}
}

// The commands after an update are those of the package that this program is in.
func TestLocalSibling(t *testing.T) {
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		t.Fatal(err)
	}
	if got, want := localSibling(), filepath.Join(filepath.Dir(exe), "vecnet"); got != want {
		t.Errorf("%s, want %s", got, want)
	}
}

// An npm that is at work when the hub is told to stop gets its signal at once, not
// after the server has drained, and the hub keeps its lock until npm has ended.
func TestLocalHubStopsNPM(t *testing.T) {
	withVersion(t, "0.3.0")
	p := localHome(t)
	reg, _ := countingRegistry(t, "0.3.1")
	host := selfupdatetest.New("0.3.0")
	started, over := make(chan struct{}), make(chan struct{})
	var conn net.Conn
	var stopped time.Time
	var took time.Duration
	var free bool
	withServeHook(t, func(c *serveConfig) {
		c.UpdateSetup = func(s *selfupdate.Service) {
			s.Checker.URL, s.Checker.Client, s.Checker.InitialDelay = reg.URL, reg.Client(), time.Millisecond
			s.Sys = host.System()
			s.Install = func(ctx context.Context, _ string, _, _ []string) ([]byte, error) {
				defer close(over)
				close(started)
				<-ctx.Done()
				took = time.Since(stopped)
				conn.Close()
				time.Sleep(3 * time.Second) // the server has drained long before
				if unlock, err := lockLocal(p.Lock); err == nil {
					free = true
					unlock()
				}
				return nil, ctx.Err()
			}
		}
	})
	if err := localconfig.Set(p.Config, "updates.auto", true); err != nil {
		t.Fatal(err)
	}
	stop := startLocalHub(t, p, homeEnv(p))
	select {
	case <-started:
	case <-time.After(20 * time.Second):
		t.Fatal("no update began within 20 s")
	}
	// The server waits 5 s for the rest of this request when the hub begins to stop.
	var err error
	if conn, err = net.Dial("unix", p.Socket); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("GET /v1/local/status HTTP/1.1\r\nHost: x\r\n")); err != nil {
		t.Fatal(err)
	}
	stopped = time.Now()
	stop()
	select {
	case <-over:
	default:
		t.Fatal("the hub ended while npm was still at work")
	}
	if took > 3*time.Second {
		t.Errorf("npm was told to stop after %v", took)
	}
	if free {
		t.Error("the lock was free while npm was still at work")
	}
}

// contents is every row of the database at path.
func contents(t *testing.T, path string) string {
	t.Helper()
	// A hub that was stopped during a transaction closes the file a moment later.
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	read := func(query string) (all []string) {
		t.Helper()
		rows, err := db.Query(query)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			row := make([]any, len(columns))
			for i := range row {
				row[i] = new(any)
			}
			if err := rows.Scan(row...); err != nil {
				t.Fatal(err)
			}
			for i := range row {
				row[i] = *row[i].(*any)
			}
			all = append(all, fmt.Sprintln(row...))
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return all
	}
	var out strings.Builder
	for _, table := range read(`SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`) {
		table = strings.TrimSpace(table)
		fmt.Fprintln(&out, table, strings.Join(read(`SELECT * FROM "`+table+`"`), ""))
	}
	return out.String()
}

// edit runs a statement on a database that no hub has open.
func edit(t *testing.T, path, query string) {
	t.Helper()
	db, err := store.OpenWithSynchronous(path, "normal")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(query); err != nil {
		t.Fatal(err)
	}
}

const laterMigration = `INSERT INTO schema_migrations(name, sha256, applied_at) VALUES ('9999_later.sql', '', '')`

func TestOlderHubRefusesANewerDatabase(t *testing.T) {
	withVersion(t, "0.3.0")
	p := localHome(t)
	startLocalHub(t, p, homeEnv(p))()
	if got := contents(t, p.DB); !strings.Contains(got, "local_version 0.3.0\n") {
		t.Error("the hub did not save its version")
	}
	edit(t, p.DB, laterMigration)
	edit(t, p.DB, `UPDATE meta SET value = '0.4.0' WHERE key = 'local_version'`)
	edit(t, p.DB, `DELETE FROM meta WHERE key = 'event_retention_init_done'`) // this build cannot open it now
	before := contents(t, p.DB)
	credential, err := os.ReadFile(p.Credential)
	if err != nil {
		t.Fatal(err)
	}
	err = refusedLocal(homeEnv(p), "--local")
	if err == nil || !strings.Contains(err.Error(), "0.4.0") || !strings.Contains(err.Error(), "0.3.0") {
		t.Errorf("%v, want a refusal that names 0.4.0 and 0.3.0", err)
	}
	if after := contents(t, p.DB); after != before {
		t.Error("it changed the database")
	}
	if now, err := os.ReadFile(p.Credential); err != nil || !bytes.Equal(now, credential) {
		t.Errorf("it changed the credential, or it cannot be read: %v", err)
	}

	dir, _ := initHub(t)
	edit(t, filepath.Join(dir, "hub.db"), laterMigration)
	bootHubFromDisk(t, []string{"--listen", "127.0.0.1:0", "--data-dir", dir}, noEnv)
}

// updateFile is update.json, by key.
func updateFile(t *testing.T, p localapi.Paths) map[string]string {
	t.Helper()
	all := map[string]string{}
	raw, err := os.ReadFile(p.Update)
	if err == nil {
		err = json.Unmarshal(raw, &all)
	}
	if err != nil {
		t.Fatal(err)
	}
	return all
}

// The database of a newer release is refused with a way on: the version that ran with it,
// and never one that did not start.
func TestOlderHubNamesAWayOn(t *testing.T) {
	const again = "Install the newer one again: npm install -g vecnet"
	purge := []string{"To start with a new database, which deletes the messages: vecnet local disable --purge"}
	for name, c := range map[string]struct {
		recorded, ran, starting string // the version in the database, the last that listened, and one that never did
		says, not               []string
	}{
		"the newer one ran":                    {"0.4.0", "0.4.0", "", []string{again + "@0.4.0"}, []string{"--purge"}},
		"update.json was lost":                 {"0.4.0", "", "", []string{again + "@0.4.0"}, []string{"--purge"}},
		"nobody knows which one it was":        {"0.3.0", "0.3.0", "", []string{again}, []string{again + "@", "--purge"}},
		"an older one before that ended":       {"0.3.0", "0.3.0", "0.2.9", []string{again}, []string{again + "@", "0.2.9"}},
		"it did not start":                     {"0.4.0", "0.3.0", "0.4.0", append(purge, "newer than 0.4.0"), []string{again}},
		"it failed before it said so":          {"0.3.0", "0.3.0", "0.4.0", append(purge, "newer than 0.4.0"), []string{again}},
		"it ran, and later did not start":      {"0.4.0", "0.4.0", "0.4.0", append(purge, "newer than 0.4.0"), []string{again}},
		"a later one did not start":            {"0.4.9", "0.4.4", "0.4.9", []string{again + "@0.4.4"}, []string{"0.4.9", "--purge"}},
		"a later one failed before it said so": {"0.4.4", "0.4.4", "0.4.9", []string{again + "@0.4.4"}, []string{"0.4.9", "--purge"}},
		// 0.4.0 has opened the database since 0.3.0 ran, and did not come to listen.
		"two did not start": {"0.4.0", "0.3.0", "0.5.0", append(purge, "newer than 0.5.0"), []string{again, "0.4.0"}},
	} {
		t.Run(name, func(t *testing.T) {
			withVersion(t, "0.3.0")
			p := localHome(t)
			startLocalHub(t, p, homeEnv(p))()
			edit(t, p.DB, laterMigration)
			edit(t, p.DB, `UPDATE meta SET value = '`+c.recorded+`' WHERE key = 'local_version'`)
			if err := os.WriteFile(p.Update, []byte(`{"last_version":"`+c.ran+`","starting_version":"`+c.starting+`"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			for range 2 { // the service starts it again and again
				err := refusedLocal(homeEnv(p), "--local")
				if err == nil {
					t.Fatal("it started")
				}
				for _, want := range c.says {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("no %q in: %v", want, err)
					}
				}
				for _, not := range c.not {
					if strings.Contains(err.Error(), not) {
						t.Errorf("%q in: %v", not, err)
					}
				}
				if n := strings.Count(err.Error(), "vecnet 0.3.0"); n != 1 {
					t.Errorf("it names this version %d times: %v", n, err)
				}
				if f := updateFile(t, p); f["start_error"] != err.Error() || f["start_error_version"] != "0.3.0" || f["starting_version"] != "" {
					t.Errorf("update.json: %v", f)
				}
			}
		})
	}
}

// To an older SQLite the schema of a newer release can look damaged. The advice to delete
// the messages is only for a database that nothing newer has touched.
func TestNewerDatabaseIsNotCalledDamaged(t *testing.T) {
	const again = "npm install -g vecnet@0.4.4"
	for name, damage := range map[string]func(t *testing.T, path string){
		"a schema of a newer SQLite": func(t *testing.T, path string) {
			edit(t, path, `CREATE TABLE later (x)`)
			edit(t, path, `PRAGMA writable_schema = ON; UPDATE sqlite_master SET sql = 'CREATE TABLE later (x) OPTION' WHERE name = 'later'`)
		},
		"no database": func(t *testing.T, path string) {
			if err := os.WriteFile(path, []byte(strings.Repeat("no database\n", 100)), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		for state, c := range map[string]struct {
			update    string
			newer     bool
			says, not []string
		}{
			"nothing newer":               {`{"last_version":"0.3.0"}`, false, []string{"hub.db is damaged", "--purge"}, []string{"newer"}},
			"an older one did not start":  {`{"last_version":"0.3.0","starting_version":"0.2.9"}`, false, []string{"hub.db is damaged", "--purge"}, []string{"newer"}},
			"a newer one ran":             {`{"last_version":"0.4.4"}`, true, []string{again}, []string{"hub.db is damaged", "--purge"}},
			"and a later one failed":      {`{"last_version":"0.4.4","failed_version":"0.4.9"}`, true, []string{again}, []string{"hub.db is damaged", "--purge", "0.4.9"}},
			"a newer one did not start":   {`{"last_version":"0.3.0","starting_version":"0.4.0"}`, true, []string{"newer than 0.4.0", "--purge"}, []string{"hub.db is damaged"}},
			"a newer one failed long ago": {`{"last_version":"0.3.0","failed_version":"0.4.0"}`, true, []string{"newer than 0.4.0", "--purge"}, []string{"hub.db is damaged"}},
		} {
			t.Run(name+", "+state, func(t *testing.T) {
				withVersion(t, "0.3.0")
				p := localHome(t)
				startLocalHub(t, p, homeEnv(p))()
				damage(t, p.DB)
				if err := os.WriteFile(p.Update, []byte(c.update), 0o600); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					err := refusedLocal(homeEnv(p), "--local")
					if err == nil {
						t.Fatal("it started")
					}
					msg := err.Error()
					for _, want := range c.says {
						if !strings.Contains(msg, want) {
							t.Errorf("no %q in: %v", want, err)
						}
					}
					for _, not := range c.not {
						if strings.Contains(msg, not) {
							t.Errorf("%q in: %v", not, err)
						}
					}
					if c.newer {
						iNew, iDmg := strings.Index(msg, "A newer vecnet"), strings.Index(msg, "damaged")
						if iNew < 0 || iDmg < 0 || iNew > iDmg {
							t.Errorf("newer text does not come before damaged: %v", err)
						}
					}
					if f := updateFile(t, p); f["start_error"] != msg || f["start_error_version"] != "0.3.0" || f["starting_version"] != "" {
						t.Errorf("update.json: %v", f)
					}
				}
			})
		}
	}
}

// A person goes back over two versions, one of which did not start, and does what the hub
// says. The message from before is still there.
func TestMessagesSurviveTheWayBack(t *testing.T) {
	withVersion(t, "0.3.0")
	p := localHome(t)
	e := testhub.StartLocal(t) // for its process tree
	e.Proc(100, 1, "claude")
	e.Proc(200, 1, "claude")
	withServeHook(t, func(c *serveConfig) { c.Tree = e.Tree })
	stop := startLocalHub(t, p, homeEnv(p))
	for pid, id := range map[int]string{100: localA, 200: localB} {
		e.Self(pid)
		if err := askLocal(dialLocal(t, p), localapi.CallerNone, "/v1/local/hook", localapi.HookRequest{Client: "claude", Event: "prompt", SessionID: id}, nil); err != nil {
			t.Fatal(err)
		}
	}
	e.Self(100)
	if err := askLocal(dialLocal(t, p), localapi.CallerShell, "/v1/local/send", localapi.SendRequest{To: localB, Text: "still here", Key: "k"}, nil); err != nil {
		t.Fatal(err)
	}
	stop()

	withVersion(t, "0.4.4")
	startLocalHub(t, p, homeEnv(p))()
	withVersion(t, "0.4.9")
	if err := os.MkdirAll(filepath.Join(p.Socket, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := refusedLocal(homeEnv(p), "--local"); err == nil {
		t.Fatal("0.4.9 started")
	}
	if err := os.RemoveAll(p.Socket); err != nil {
		t.Fatal(err)
	}
	edit(t, p.DB, laterMigration) // that of 0.4.4, which this build does not have

	withVersion(t, "0.3.0")
	err := refusedLocal(homeEnv(p), "--local")
	if err == nil {
		t.Fatal("0.3.0 started")
	}
	_, advice, found := strings.Cut(err.Error(), "npm install -g vecnet@")
	version, then, _ := strings.Cut(advice, ", ")
	if !found || then != "then vecnet local enable --write" || strings.Contains(err.Error(), "--purge") {
		t.Fatalf("no version to install, or a way that deletes the messages: %v", err)
	}
	withVersion(t, version)
	edit(t, p.DB, `DELETE FROM schema_migrations WHERE name = '9999_later.sql'`) // 0.4.4 would know it
	startLocalHub(t, p, homeEnv(p))
	e.Self(200)
	var box localapi.Inbox
	if err := askLocal(dialLocal(t, p), localapi.CallerShell, "/v1/local/inbox", nil, &box); err != nil || len(box.Messages) != 1 || box.Messages[0].Text != "still here" {
		t.Errorf("the inbox with vecnet %s: %+v, %v; want the message", version, box, err)
	}
}

// vecnet local enable names the way out that the hub has saved, so it has to be right.
func TestDamagedDatabaseNamesAWayOut(t *testing.T) {
	for name, damage := range map[string]func(raw []byte) []byte{
		"text":           func([]byte) []byte { return []byte(strings.Repeat("no database\n", 100)) },
		"without header": func(raw []byte) []byte { return append(make([]byte, 100), raw[100:]...) },
		"cut in half":    func(raw []byte) []byte { return raw[:len(raw)/2] },
	} {
		t.Run(name, func(t *testing.T) {
			p := localHome(t)
			startLocalHub(t, p, homeEnv(p))()
			good, err := os.ReadFile(p.DB)
			if err != nil {
				t.Fatal(err)
			}
			bad := damage(bytes.Clone(good))
			if err := os.WriteFile(p.DB, bad, 0o600); err != nil {
				t.Fatal(err)
			}
			err = refusedLocal(homeEnv(p), "--local")
			if err == nil || !strings.Contains(err.Error(), p.DB+" is damaged") || !strings.Contains(err.Error(), "To start with a new database, which deletes the messages: vecnet local disable --purge, then vecnet local enable --write") {
				t.Fatalf("%v, want the way out", err)
			}
			if f := updateFile(t, p); f["start_error"] != err.Error() || f["start_error_version"] != "dev" || f["starting_version"] != "" {
				t.Errorf("update.json: %v", f)
			}
			if now, err := os.ReadFile(p.DB); err != nil || !bytes.Equal(now, bad) {
				t.Errorf("it changed the file: %v", err)
			}

			// It does not outlive its cause.
			if err := errors.Join(os.Remove(p.DB), os.Mkdir(p.DB, 0o700)); err != nil {
				t.Fatal(err)
			}
			if err := refusedLocal(homeEnv(p), "--local"); err == nil || strings.Contains(err.Error(), "damaged") {
				t.Errorf("a directory in place of the database: %v", err)
			}
			if f := updateFile(t, p); f["start_error"] != "" || f["start_error_version"] != "" || f["starting_version"] != "dev" {
				t.Errorf("update.json after another fault: %v", f)
			}
			if err := errors.Join(os.Remove(p.DB), os.WriteFile(p.DB, good, 0o600)); err != nil {
				t.Fatal(err)
			}
			startLocalHub(t, p, homeEnv(p))()
			if f := updateFile(t, p); f["start_error"] != "" || f["start_error_version"] != "" || f["starting_version"] != "" {
				t.Errorf("update.json after a good start: %v", f)
			}
		})
	}
}

// A release can pass its check and not start. The hub that somebody goes back to then
// does not install it again.
func TestReleaseThatDoesNotStartIsRemembered(t *testing.T) {
	for name, begins := range map[string]bool{"ends at once": false, "ends before it listens": true} {
		t.Run(name, func(t *testing.T) {
			withVersion(t, "0.3.0")
			p := localHome(t)
			reg, _ := countingRegistry(t, "0.3.1")
			var host *selfupdatetest.Host
			withServeHook(t, func(c *serveConfig) {
				c.UpdateSetup = func(s *selfupdate.Service) {
					s.Checker.URL, s.Checker.Client, s.Checker.InitialDelay = reg.URL, reg.Client(), time.Millisecond
					s.Sys, s.Install = host.System(), host.Install
				}
			})
			if err := localconfig.Set(p.Config, "updates.auto", true); err != nil {
				t.Fatal(err)
			}
			host = selfupdatetest.New("0.3.0")
			ctx, cancel := context.WithTimeout(context.Background(), smokeShutdownBudget)
			defer cancel()
			var re *restartError
			if err := run(ctx, []string{"--local"}, &bytes.Buffer{}, homeEnv(p)); !errors.As(err, &re) {
				t.Fatalf("the hub ended with %v, want a restart", err)
			}
			if begins {
				withVersion(t, "0.3.1")
				if err := os.MkdirAll(filepath.Join(p.Socket, "x"), 0o700); err != nil {
					t.Fatal(err)
				}
				for range 2 {
					if err := refusedLocal(homeEnv(p), "--local"); err == nil {
						t.Fatal("0.3.1 started")
					}
				}
				if err := os.RemoveAll(p.Socket); err != nil {
					t.Fatal(err)
				}
			}

			withVersion(t, "0.3.0")
			host = selfupdatetest.New("0.3.0")
			stop := startLocalHub(t, p, homeEnv(p))
			var u localapi.StatusUpdates
			waitUntil(t, 20*time.Second, "the check for a release", func() bool {
				var st localapi.Status
				if err := askLocal(dialLocal(t, p), localapi.CallerNone, "/v1/local/status", nil, &st); err != nil {
					t.Fatal(err)
				}
				u = st.Updates
				return u.Latest != ""
			})
			stop() // after that no installation can begin
			if n := len(host.Installs()); n != 0 || u.State != "failed" || u.FailedVersion != "0.3.1" || u.FailedReason != "its hub did not start" {
				t.Errorf("%d installs, %+v", n, u)
			}

			withVersion(t, "0.3.1") // somebody tries it again, and now it starts
			host = selfupdatetest.New("0.3.1")
			startLocalHub(t, p, homeEnv(p))()
			if f := updateFile(t, p); f["failed_version"] != "" || f["starting_version"] != "" || f["last_version"] != "0.3.1" {
				t.Errorf("update.json: %v", f)
			}
		})
	}
}

// What a crash of the newer hub left in the write-ahead log is for that hub.
func TestOlderHubLeavesANewerLog(t *testing.T) {
	p, crashed := localHome(t), localHome(t)
	startLocalHub(t, p, homeEnv(p))()
	db, err := store.OpenWithSynchronous(p.DB, "normal")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(laterMigration); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(crashed.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for _, end := range []string{"", "-wal"} {
		raw, err := os.ReadFile(p.DB + end)
		if err != nil || len(raw) == 0 {
			t.Fatalf("hub.db%s: %d bytes, %v", end, len(raw), err)
		}
		files[crashed.DB+end] = raw
		if err := os.WriteFile(crashed.DB+end, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := refusedLocal(homeEnv(crashed), "--local"); err == nil || !strings.Contains(err.Error(), "too old") {
		t.Errorf("%v, want a refusal", err)
	}
	for path, raw := range files {
		if now, err := os.ReadFile(path); err != nil || !bytes.Equal(now, raw) {
			t.Errorf("%s changed: %d bytes, %v; before %d", filepath.Base(path), len(now), err, len(raw))
		}
	}
}

// The other half is TestMainCommandsRefuseALocalDatabase.
func TestLocalHubRefusesAMainDatabase(t *testing.T) {
	t.Run("current main database", func(t *testing.T) {
		p := localHome(t)
		if err := run(context.Background(), []string{"init", "--data-dir", p.Dir, "--operator-name", "Someone"}, &bytes.Buffer{}, noEnv); err != nil {
			t.Fatal(err)
		}
		beforeBytes, err := os.ReadFile(p.DB)
		if err != nil {
			t.Fatal(err)
		}
		beforeMigs := migrationList(t, p.DB)
		if err := refusedLocal(homeEnv(p), "--local"); err == nil || !strings.Contains(err.Error(), "belongs to a main hub") {
			t.Errorf("%v, want an error containing \"belongs to a main hub\"", err)
		}
		afterBytes, err := os.ReadFile(p.DB)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(afterBytes, beforeBytes) {
			t.Errorf("it changed hub.db bytes (%d -> %d)", len(beforeBytes), len(afterBytes))
		}
		if afterMigs := migrationList(t, p.DB); !slices.Equal(afterMigs, beforeMigs) {
			t.Errorf("it changed migrations (%d -> %d)", len(beforeMigs), len(afterMigs))
		}
		if _, err := os.Lstat(p.Credential); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("it left a credential: %v", err)
		}
	})
	for name, setup := range map[string]string{
		"0.3.0 main with operator":   `INSERT INTO principals(prn_id, name, created_at) VALUES ('prn_030', 'op', '2026-01-01T00:00:00.000Z')`,
		"0.3.0 main served not init": `INSERT INTO meta(key, value) VALUES ('event_retention_bootstrap_v1', '{}')`,
	} {
		t.Run(name, func(t *testing.T) {
			p := localHome(t)
			makeSchema030DB(t, p.DB, setup)
			beforeBytes, err := os.ReadFile(p.DB)
			if err != nil {
				t.Fatal(err)
			}
			beforeMigs := migrationList(t, p.DB)
			if len(beforeMigs) != 42 {
				t.Fatalf("got %d migrations, want 42", len(beforeMigs))
			}
			if err := refusedLocal(homeEnv(p), "--local"); err == nil || !strings.Contains(err.Error(), "belongs to a main hub") {
				t.Errorf("%v, want an error containing \"belongs to a main hub\"", err)
			}
			afterBytes, err := os.ReadFile(p.DB)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(afterBytes, beforeBytes) {
				t.Errorf("it changed hub.db bytes (%d -> %d)", len(beforeBytes), len(afterBytes))
			}
			if afterMigs := migrationList(t, p.DB); !slices.Equal(afterMigs, beforeMigs) {
				t.Errorf("it changed migrations (%d -> %d)", len(beforeMigs), len(afterMigs))
			}
			if _, err := os.Lstat(p.Credential); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("it left a credential: %v", err)
			}
		})
	}
	t.Run("main database with existing wal", func(t *testing.T) {
		p := localHome(t)
		srcDir := t.TempDir()
		srcPath := filepath.Join(srcDir, "hub.db")
		db, err := store.Open(srcPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := hub.InitOperator(context.Background(), db, "Someone", nil); err != nil {
			db.Close()
			t.Fatal(err)
		}
		if err := os.MkdirAll(p.Dir, 0o700); err != nil {
			db.Close()
			t.Fatal(err)
		}
		before := map[string][]byte{}
		for _, suf := range []string{"", "-wal"} {
			raw, err := os.ReadFile(srcPath + suf)
			if err != nil || len(raw) == 0 {
				db.Close()
				t.Fatalf("hub.db%s: %d bytes, %v", suf, len(raw), err)
			}
			before[p.DB+suf] = raw
			if err := os.WriteFile(p.DB+suf, raw, 0o600); err != nil {
				db.Close()
				t.Fatal(err)
			}
		}
		db.Close()
		beforeMigs := migrationList(t, p.DB)
		if err := refusedLocal(homeEnv(p), "--local"); err == nil || !strings.Contains(err.Error(), "belongs to a main hub") {
			t.Errorf("%v, want an error containing \"belongs to a main hub\"", err)
		}
		for path, want := range before {
			got, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(got, want) {
				t.Errorf("%s changed: %d bytes, %v; before %d", filepath.Base(path), len(got), err, len(want))
			}
		}
		if afterMigs := migrationList(t, p.DB); !slices.Equal(afterMigs, beforeMigs) {
			t.Errorf("it changed migrations (%d -> %d)", len(beforeMigs), len(afterMigs))
		}
		if _, err := os.Lstat(p.Credential); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("it left a credential: %v", err)
		}
	})
	t.Run("local accepts tableless database", func(t *testing.T) {
		p := localHome(t)
		if err := os.MkdirAll(p.Dir, 0o700); err != nil {
			t.Fatal(err)
		}
		raw, err := sql.Open("sqlite", "file:"+p.DB)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec(`CREATE TABLE tmp_x (id INT); DROP TABLE tmp_x;`); err != nil {
			t.Fatal(err)
		}
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}
		startLocalHub(t, p, homeEnv(p))()
	})
}

// Even when SQLite creates WAL side files during the read-only refusal, each
// database still opens and works afterwards with its own command.
func TestRefusedDatabasesWorkWithTheirOwnCommand(t *testing.T) {
	ctx := context.Background()
	t.Run("refused main database works with main commands", func(t *testing.T) {
		p := localHome(t)
		if err := run(ctx, []string{"init", "--data-dir", p.Dir, "--operator-name", "Someone"}, &bytes.Buffer{}, noEnv); err != nil {
			t.Fatal(err)
		}
		if err := refusedLocal(homeEnv(p), "--local"); err == nil || !strings.Contains(err.Error(), "belongs to a main hub") {
			t.Fatalf("--local: %v, want belongs to a main hub", err)
		}
		var out bytes.Buffer
		if err := run(ctx, []string{"identity", "show", "--data-dir", p.Dir}, &out, noEnv); err != nil {
			t.Fatalf("identity show after local refusal: %v", err)
		}
		if !strings.Contains(out.String(), "fingerprint ") {
			t.Errorf("identity show output = %q, want fingerprint", out.String())
		}
		bh := bootHubFromDisk(t, []string{"--data-dir", p.Dir, "--listen", "127.0.0.1:0"}, noEnv)
		resp, err := http.Get(bh.base + "/healthz")
		if err != nil {
			t.Fatalf("GET /healthz after local refusal: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("/healthz status = %d, want 200", resp.StatusCode)
		}
		if err := bh.stop(); err != nil {
			t.Fatalf("main hub stop: %v", err)
		}
	})
	t.Run("refused local database works with --local", func(t *testing.T) {
		p := localHome(t)
		startLocalHub(t, p, homeEnv(p))()
		stopped, cancel := context.WithCancel(ctx)
		cancel()
		for _, c := range []struct {
			name string
			ctx  context.Context
			args []string
		}{
			{"serve", stopped, []string{"--data-dir", p.Dir, "--listen", "127.0.0.1:0"}},
			{"init", ctx, []string{"init", "--data-dir", p.Dir, "--operator-name", "Someone"}},
			{"identity show", ctx, []string{"identity", "show", "--data-dir", p.Dir}},
			{"identity rotate", ctx, []string{"identity", "rotate", "--data-dir", p.Dir, "--yes"}},
		} {
			if err := run(c.ctx, c.args, &bytes.Buffer{}, noEnv); err == nil || !strings.Contains(err.Error(), "belongs to a local hub") {
				t.Fatalf("%s: %v, want belongs to a local hub", c.name, err)
			}
		}
		stop := startLocalHub(t, p, homeEnv(p))
		var st localapi.Status
		if err := askLocal(dialLocal(t, p), localapi.CallerNone, "/v1/local/status", nil, &st); err != nil {
			t.Fatalf("/v1/local/status after main refusal: %v", err)
		}
		if st.API != localapi.API {
			t.Errorf("status api = %d, want %d", st.API, localapi.API)
		}
		stop()
	})
}

func TestLocalStorePolicy(t *testing.T) {
	t.Setenv("VECNET_SQLITE_SYNCHRONOUS", "full")
	p := localHome(t)
	if err := os.MkdirAll(p.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	h, _, err := openLocalHub(context.Background(), p, localhub.NewerHubs{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.DB.Close()
	var n int
	if err := h.DB.QueryRow(`PRAGMA synchronous`).Scan(&n); err != nil || n != 1 {
		t.Errorf("synchronous = %d, %v; want 1", n, err)
	}
}

func TestLocalFlags(t *testing.T) {
	p := localHome(t)
	for _, c := range []struct {
		name string
		args []string
	}{
		{"--listen", []string{"--local", "--listen", "127.0.0.1:0"}},
		{"--public-url", []string{"--public-url", "", "--local"}},
		{"--relocated-to", []string{"--local", "--relocated-to", "https://next.example"}},
		{"--data-dir", []string{"--local", "--data-dir", p.Home}},
		{"--thread-budget", []string{"--local", "--thread-budget", "5"}},
		{"init", []string{"--local", "init", "--operator-name", "Someone"}},
		{"identity", []string{"--local", "identity", "show"}},
	} {
		if err := refusedLocal(homeEnv(p), c.args...); err == nil || !strings.Contains(err.Error(), c.name) || !strings.Contains(err.Error(), "--local") {
			t.Errorf("%v: %v, want a refusal that names %s and --local", c.args, err, c.name)
		}
	}
	if left, err := os.ReadDir(p.Home); err != nil || len(left) != 0 {
		t.Errorf("a refused start left %v, %v", left, err)
	}
	if err := refusedLocal(noEnv, "--local"); err == nil || !strings.Contains(err.Error(), "HOME") {
		t.Errorf("without a home: %v, want an error that names HOME", err)
	}
}

// A stop that comes before the hub listens is a stop like any other.
func TestLocalHubStoppedAtStart(t *testing.T) {
	p := localHome(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out bytes.Buffer
	if err := run(ctx, []string{"--local"}, &out, homeEnv(p)); err != nil || out.Len() != 0 {
		t.Errorf("%v, output %q", err, out.String())
	}
	left, err := os.ReadDir(p.Dir)
	if err != nil || slices.ContainsFunc(left, func(f fs.DirEntry) bool { return f.Name() == filepath.Base(p.Socket) }) {
		t.Errorf("left behind: %v, %v", left, err)
	}
	// A release that hangs at its start ends this way too, so the note stays.
	if f := updateFile(t, p); f["starting_version"] != "dev" {
		t.Errorf("update.json: %v", f)
	}
}
