//go:build linux

package cli

// Task 3 (claude delivery foundation): passive registration of an exact
// Claude root. Every fixture here runs registration inside a helper
// subprocess that is a real child of the claimed Claude process, so the
// ancestry proof exercised is the kernel's process tree, not a mock. The
// fixtures start a loopback hub counter and a real private socket listener:
// registration must touch neither.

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
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/hubid"
)

// claudeTestHubPin lives in claude_setup_test.go so every platform's tests
// can share it.

// claudeSocketDir is a private fixture directory short enough to bind unix
// sockets in. t.TempDir() lives under $TMPDIR, which CI points at a deep
// per-job path, and a socket path there overflows the 108-byte sun_path
// (bind: invalid argument). MkdirTemp creates it owner-only (0700), like
// t.TempDir().
func claudeSocketDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "vn-claude-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(d); err != nil {
			t.Errorf("remove socket fixture dir: %v", err)
		}
	})
	return d
}

type claudeRegResult struct {
	OK      bool          `json:"ok"`
	Binding claudeBinding `json:"binding"`
	Err     string        `json:"error"`
}

type claudeRegFixture struct {
	t      *testing.T
	dir    string
	env    map[string]string
	config string
	hub    string
	hits   *atomic.Int32
	conns  *atomic.Int32
	boot   string
	seq    int
	trees  []*claudeTree
	server *httptest.Server
	// hashLog travels to every helper job in its payload (the jobs run in
	// child processes, where the parent's seams do not reach): each
	// claudeBuildHash call there appends one line, so tests can prove no
	// registration path hashes. runtimeOK stubs the local delivery runtime
	// in reconcile jobs. Only this test code ever applies them.
	hashLog   string
	runtimeOK bool
}

// hashCalls counts the claudeBuildHash calls helper jobs logged.
func (f *claudeRegFixture) hashCalls(t *testing.T) int {
	t.Helper()
	raw, err := os.ReadFile(f.hashLog)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Count(raw, []byte("\n"))
}

func newClaudeRegFixture(t *testing.T) *claudeRegFixture {
	t.Helper()
	d, err := canonicalCodexPath(claudeSocketDir(t))
	if err != nil {
		t.Fatal(err)
	}
	f := &claudeRegFixture{t: t, dir: d, hits: &atomic.Int32{}, conns: &atomic.Int32{}, boot: claudeBootID()}
	f.hashLog = filepath.Join(d, "hash-calls.log")
	if f.boot == "" {
		t.Fatal("cannot read this host's boot id")
	}
	f.server = httptest.NewServer(OwnRequests(t, func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		http.NotFound(w, r)
	}))
	t.Cleanup(f.server.Close)
	f.hub = f.server.URL
	f.config = filepath.Join(d, "v.toml")
	profiles := map[string]Profile{
		"p": {Hub: f.hub, HubPubkey: claudeTestHubPin, Secret: "vn_peer_test", PeerID: "peer_A"},
		"q": {Hub: f.hub, HubPubkey: claudeTestHubPin, Secret: "vn_peer_test_q", PeerID: "peer_A"},
		"r": {Hub: f.hub, HubPubkey: claudeTestHubPin, Secret: "vn_peer_test_r", PeerID: "peer_B"},
		// c is a well-formed peer credential, the only shape the native
		// canary accepts (claude_canary_linux_test.go).
		"c": {Hub: f.hub, HubPubkey: claudeTestHubPin, Secret: "vn_peer_test_c", PeerID: claudeTestPeerID},
	}
	if err := saveConfig(f.config, Config{Profiles: profiles}); err != nil {
		t.Fatal(err)
	}
	f.env = map[string]string{
		"HOME":            d,
		"VECNET_CONFIG":   f.config,
		"XDG_CONFIG_HOME": filepath.Join(d, "config"),
		"XDG_CACHE_HOME":  filepath.Join(d, "cache"),
	}
	extendClaudeEnrollmentBudget(t)
	return f
}

// scope builds a scope for profile p (or q/r/c); caller may mutate the result.
func (f *claudeRegFixture) scope(profile string) claudeScope {
	caller := "peer_A"
	switch profile {
	case "r":
		caller = "peer_B"
	case "c":
		caller = claudeTestPeerID
	}
	return claudeScope{
		ConfigPath:  f.config,
		Profile:     profile,
		HubIdentity: claudeTestHubPin,
		HubEndpoint: f.hub,
		Caller:      caller,
		Recipient:   caller,
	}
}

type claudeTree struct {
	f          *claudeRegFixture
	name       string
	pid        int
	start      string
	boot       string
	configRoot string
	socket     string
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	jobs       *bufio.Writer
	listener   net.Listener
	dead       bool
}

// startTree launches a helper "Claude process" whose children perform
// registrations. The tree owns a private config root and a real (never
// accepted-from) unix socket.
func (f *claudeRegFixture) startTree(name string) *claudeTree {
	f.t.Helper()
	return f.startTreeUnder(name)
}

// startNamespacedTree is startTree inside a pid namespace of its own, sharing
// every file with this one, as a container with the same home does. A boot id
// other than this host's is put over the real one, as systemd-nspawn does.
func (f *claudeRegFixture) startNamespacedTree(name, boot string, extra ...string) *claudeTree {
	f.t.Helper()
	wrapper := []string{"bwrap", "--dev-bind", "/", "/", "--unshare-pid", "--proc", "/proc", "--die-with-parent"}
	if boot != f.boot {
		wrapper = append(wrapper, "--ro-bind", f.file(name+"-boot-id", boot+"\n"), "/proc/sys/kernel/random/boot_id")
	}
	wrapper = append(wrapper, extra...)
	if out, err := exec.Command(wrapper[0], append(wrapper[1:], "true")...).CombinedOutput(); err != nil {
		f.t.Skipf("cannot make a pid namespace here: %v %s", err, out)
	}
	tr := f.startTreeUnder(name, wrapper...)
	tr.boot = boot
	return tr
}

// file writes one fixture file and returns its path.
func (f *claudeRegFixture) file(name, content string) string {
	f.t.Helper()
	path := filepath.Join(f.dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		f.t.Fatal(err)
	}
	return path
}

func (f *claudeRegFixture) startTreeUnder(name string, wrapper ...string) *claudeTree {
	f.t.Helper()
	tr := &claudeTree{f: f, name: name, boot: f.boot}
	tr.socket = filepath.Join(f.dir, name+".sock")
	ln, err := net.Listen("unix", tr.socket)
	if err != nil {
		f.t.Fatal(err)
	}
	tr.listener = ln
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			f.conns.Add(1)
			c.Close()
		}
	}()
	tr.configRoot = filepath.Join(f.dir, name+"-root")
	if err := os.MkdirAll(tr.configRoot, 0o700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chmod(tr.configRoot, 0o700); err != nil {
		f.t.Fatal(err)
	}
	identity := filepath.Join(f.dir, name+"-identity.json")
	argv := append(wrapper, os.Args[0], "-test.run=^TestClaudeHelperProcess$")
	tr.cmd = exec.Command(argv[0], argv[1:]...)
	tr.cmd.Env = append(os.Environ(), "VECNET_CLAUDE_HELPER_ROLE=claude", "VECNET_CLAUDE_IDENTITY="+identity)
	var out, errs bytes.Buffer
	tr.cmd.Stdout, tr.cmd.Stderr = &out, &errs
	stdin, err := tr.cmd.StdinPipe()
	if err != nil {
		f.t.Fatal(err)
	}
	tr.stdin = stdin
	tr.jobs = bufio.NewWriter(stdin)
	if err := tr.cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	var id struct {
		PID   int    `json:"pid"`
		Start string `json:"start"`
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		raw, err := os.ReadFile(identity)
		if err == nil && json.Unmarshal(raw, &id) == nil && id.PID > 1 {
			break
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("claude helper %s did not start: %s %s", name, out.String(), errs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	tr.pid, tr.start = id.PID, id.Start
	if tr.start == "" {
		f.t.Fatal("helper did not report its start identity")
	}
	f.t.Cleanup(func() {
		tr.jobs.Flush()
		tr.stdin.Close()
		if !tr.dead {
			_ = tr.cmd.Wait()
		}
		ln.Close()
	})
	f.trees = append(f.trees, tr)
	return tr
}

// sessionRecord writes the Claude session registry row for pid under this
// config root, exactly as Claude Code 2.1.322 does.
func (tr *claudeTree) sessionRecord(pid int, session, socket string) {
	tr.f.t.Helper()
	dir := filepath.Join(tr.configRoot, "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		tr.f.t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]string{"sessionId": session, "messagingSocketPath": socket})
	if err != nil {
		tr.f.t.Fatal(err)
	}
	path := filepath.Join(dir, strconv.Itoa(pid)+".json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		tr.f.t.Fatal(err)
	}
}

// root is the default claimed root for this tree.
func (tr *claudeTree) root(session string) claudeRoot {
	return claudeRoot{
		ConfigRoot:   tr.configRoot,
		SessionID:    session,
		SocketPath:   tr.socket,
		ProcessStart: tr.start,
		BootID:       tr.boot,
		PID:          tr.pid,
		UID:          os.Geteuid(),
	}
}

func (tr *claudeTree) kill() {
	tr.f.t.Helper()
	if tr.dead {
		return
	}
	tr.dead = true
	_ = tr.cmd.Process.Kill()
	_, _ = tr.cmd.Process.Wait()
}

// reg runs one registration from a child of this tree.
func (tr *claudeTree) reg(scope claudeScope, root claudeRoot, env map[string]string) claudeRegResult {
	tr.f.t.Helper()
	tr.f.seq++
	base := filepath.Join(tr.f.dir, fmt.Sprintf("job-%s-%d", tr.name, tr.f.seq))
	payload := base + "-payload.json"
	result := base + "-result.json"
	if env == nil {
		env = map[string]string{}
	}
	merged := map[string]string{}
	for k, v := range tr.f.env {
		merged[k] = v
	}
	for k, v := range env {
		merged[k] = v
	}
	raw, err := json.Marshal(struct {
		Env     map[string]string `json:"env"`
		Scope   claudeScope       `json:"scope"`
		Root    claudeRoot        `json:"root"`
		HashLog string            `json:"hash_log"`
	}{merged, scope, root, tr.f.hashLog})
	if err != nil {
		tr.f.t.Fatal(err)
	}
	if err := os.WriteFile(payload, raw, 0o600); err != nil {
		tr.f.t.Fatal(err)
	}
	tr.job("register", payload, result)
	deadline := time.Now().Add(30 * time.Second)
	for {
		raw, err := os.ReadFile(result)
		if err == nil {
			var r claudeRegResult
			if json.Unmarshal(raw, &r) == nil {
				_ = os.Remove(result)
				return r
			}
		}
		if time.Now().After(deadline) {
			tr.f.t.Fatalf("registration job on tree %s produced no result", tr.name)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// claudeRowStep is what Claude Code has done to its session row by the time the
// hook looks again.
type claudeRowStep struct {
	Row  string      `json:"row"`  // the row's content so far; "" leaves it missing
	Root os.FileMode `json:"root"` // a new mode of the config root, if any
}

// hook runs one hook invocation from a child of this tree, through the
// real hookRun path, and captures its output. Each step in late happens in one
// of the hook's waits for the session row, which then takes no time; after the
// last step the hook gives up.
func (tr *claudeTree) hook(env map[string]string, args []string, stdin string, late ...claudeRowStep) claudeHookResult {
	tr.f.t.Helper()
	tr.f.seq++
	base := filepath.Join(tr.f.dir, fmt.Sprintf("job-%s-%d", tr.name, tr.f.seq))
	payload := base + "-payload.json"
	result := base + "-result.json"
	merged := map[string]string{}
	for k, v := range tr.f.env {
		merged[k] = v
	}
	for k, v := range env {
		merged[k] = v
	}
	raw, err := json.Marshal(struct {
		Env     map[string]string `json:"env"`
		Args    []string          `json:"args"`
		Stdin   string            `json:"stdin"`
		HashLog string            `json:"hash_log"`
		Late    []claudeRowStep   `json:"late"`
	}{merged, args, stdin, tr.f.hashLog, late})
	if err != nil {
		tr.f.t.Fatal(err)
	}
	if err := os.WriteFile(payload, raw, 0o600); err != nil {
		tr.f.t.Fatal(err)
	}
	tr.job("hook", payload, result)
	deadline := time.Now().Add(30 * time.Second)
	for {
		raw, err := os.ReadFile(result)
		if err == nil {
			var r claudeHookResult
			if json.Unmarshal(raw, &r) == nil {
				_ = os.Remove(result)
				return r
			}
		}
		if time.Now().After(deadline) {
			tr.f.t.Fatalf("hook job on tree %s produced no result", tr.name)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// job submits one helper job line for a child of this tree.
func (tr *claudeTree) job(role, payload, result string) {
	tr.f.t.Helper()
	line, err := json.Marshal(struct {
		Role    string `json:"role"`
		Payload string `json:"payload"`
		Result  string `json:"result"`
	}{role, payload, result})
	if err != nil {
		tr.f.t.Fatal(err)
	}
	if _, err := tr.jobs.WriteString(string(line) + "\n"); err != nil {
		tr.f.t.Fatal(err)
	}
	if err := tr.jobs.Flush(); err != nil {
		tr.f.t.Fatal(err)
	}
}

func (f *claudeRegFixture) registryPath() string {
	return filepath.Join(f.dir, ".local", "state", "vecnet", "projects", "claude-bindings.json")
}

func (f *claudeRegFixture) registryBytes() []byte {
	f.t.Helper()
	raw, err := os.ReadFile(f.registryPath())
	if err != nil {
		f.t.Fatal(err)
	}
	return raw
}

func (f *claudeRegFixture) app() *app {
	return &app{ctx: context.Background(), stdout: io.Discard, stderr: io.Discard, getenv: func(k string) string { return f.env[k] }}
}

// mustReg asserts the registration succeeded.
func mustReg(t *testing.T, r claudeRegResult) claudeBinding {
	t.Helper()
	if !r.OK {
		t.Fatalf("registration refused: %s", r.Err)
	}
	if r.Binding.Generation == "" {
		t.Fatal("registered binding has no generation")
	}
	return r.Binding
}

// refuseReg asserts the registration was refused and reports why.
func refuseReg(t *testing.T, r claudeRegResult, want string) {
	t.Helper()
	if r.OK {
		t.Fatalf("registration unexpectedly succeeded (generation %s)", r.Binding.Generation)
	}
	if !strings.Contains(r.Err, want) {
		t.Fatalf("registration error %q does not contain %q", r.Err, want)
	}
}

// assertPassive: no hub request and no socket connect happened.
func (f *claudeRegFixture) assertPassive() {
	f.t.Helper()
	if n := f.hits.Load(); n != 0 {
		f.t.Fatalf("%d hub request(s) during registration", n)
	}
	if n := f.conns.Load(); n != 0 {
		f.t.Fatalf("%d native socket connect(s) during registration", n)
	}
}

// storedGeneration returns the stored generation for the one binding row.
func (f *claudeRegFixture) storedRows(t *testing.T) []claudeBinding {
	t.Helper()
	rows, err := storedClaudeBindings(t, f.app())
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestClaudeRegistrationSameRootIsIdempotent(t *testing.T) {
	f := newClaudeRegFixture(t)
	a := f.startTree("a")
	a.sessionRecord(a.pid, "S1", a.socket)
	first := mustReg(t, a.reg(f.scope("p"), a.root("S1"), nil))
	before := f.registryBytes()

	same := mustReg(t, a.reg(f.scope("p"), a.root("S1"), nil))
	if same.Generation != first.Generation {
		t.Fatalf("idempotent registration changed generation: %s vs %s", same.Generation, first.Generation)
	}
	if after := f.registryBytes(); !bytes.Equal(before, after) {
		t.Fatal("idempotent registration rewrote the registry")
	}

	// A profile alias for the same canonical recipient re-registering the
	// same root stays idempotent: aliases cannot buy a second row.
	alias := mustReg(t, a.reg(f.scope("q"), a.root("S1"), nil))
	if alias.Generation != first.Generation {
		t.Fatalf("alias registration changed generation: %s vs %s", alias.Generation, first.Generation)
	}
	if after := f.registryBytes(); !bytes.Equal(before, after) {
		t.Fatal("alias registration rewrote the registry")
	}
	if rows := f.storedRows(t); len(rows) != 1 {
		t.Fatalf("expected one binding row, got %d", len(rows))
	}
	f.assertPassive()
}

func TestClaudeRegistrationNeverStealsAcrossProfilesOrRoots(t *testing.T) {
	f := newClaudeRegFixture(t)
	a := f.startTree("a")
	a.sessionRecord(a.pid, "S1", a.socket)
	first := mustReg(t, a.reg(f.scope("p"), a.root("S1"), nil))
	base := f.registryBytes()

	// A second live root for the same (hub identity, recipient) through a
	// different profile is refused and leaves the first generation.
	b := f.startTree("b")
	b.sessionRecord(b.pid, "S2", b.socket)
	refuseReg(t, b.reg(f.scope("q"), b.root("S2"), nil), "already")
	refuseReg(t, b.reg(f.scope("p"), b.root("S2"), nil), "already")

	// A separate config root with an alias profile is still the same
	// canonical recipient: refusal, no second row.
	aliasConfig := filepath.Join(f.dir, "v2.toml")
	if err := saveConfig(aliasConfig, Config{Profiles: map[string]Profile{
		"p2": {Hub: f.hub, HubPubkey: claudeTestHubPin, Secret: "vn_peer_test_2", PeerID: "peer_A"},
	}}); err != nil {
		t.Fatal(err)
	}
	aliasScope := f.scope("p2")
	aliasScope.ConfigPath, aliasScope.Profile = aliasConfig, "p2"
	refuseReg(t, b.reg(aliasScope, b.root("S2"), map[string]string{"VECNET_CONFIG": aliasConfig}), "already")
	if after := f.registryBytes(); !bytes.Equal(base, after) {
		t.Fatal("refused registration changed the registry")
	}
	if rows := f.storedRows(t); len(rows) != 1 || rows[0].Generation != first.Generation {
		t.Fatalf("first binding was disturbed: %+v", rows)
	}

	// A genuinely different recipient registers its own exact root.
	other := mustReg(t, b.reg(f.scope("r"), b.root("S2"), nil))
	if other.Generation == first.Generation {
		t.Fatal("different recipient reused the first generation")
	}
	if rows := f.storedRows(t); len(rows) != 2 {
		t.Fatalf("expected two binding rows, got %d", len(rows))
	}
	f.assertPassive()
}

// Starting Claude again without --resume gives a new conversation. It takes
// the registration over once the old process has exited, never before.
func TestClaudeRegistrationReplacesExitedOwner(t *testing.T) {
	f := newClaudeRegFixture(t)
	a := f.startTree("a")
	a.sessionRecord(a.pid, "S1", a.socket)
	first := a.hookRegister(t, "p", "S1", nil)

	// b is the next session under the same config root, reaching the same
	// recipient through the alias profile q.
	b := f.startTree("b")
	b.configRoot = a.configRoot
	b.sessionRecord(b.pid, "S2", b.socket)
	base := f.registryBytes()
	refuseReg(t, b.reg(f.scope("q"), b.root("S2"), nil), "cannot be stolen")
	if !bytes.Equal(base, f.registryBytes()) {
		t.Fatal("a refused takeover rewrote the registry")
	}

	a.kill()
	second := b.hookRegister(t, "q", "S2", nil)
	if second.claudeScope != f.scope("q") || second.claudeRoot != b.root("S2") {
		t.Fatalf("the takeover kept part of the old owner: %+v", second)
	}
	if second.Generation == first.Generation {
		t.Fatal("the takeover kept the old generation")
	}

	// The same holds for a session under another config root.
	c := f.startTree("c")
	c.sessionRecord(c.pid, "S3", c.socket)
	refuseReg(t, c.reg(f.scope("p"), c.root("S3"), nil), "cannot be stolen")
	b.kill()
	mustReg(t, c.reg(f.scope("p"), c.root("S3"), nil))
	if rows := f.storedRows(t); len(rows) != 1 || rows[0].PID != c.pid {
		t.Fatalf("expected one row owned by the last session: %+v", rows)
	}
	f.assertPassive()
}

// An exited owner's row is not a way around the rule that one process and one
// conversation serve one recipient.
func TestClaudeRegistrationTakeoverKeepsOtherOwners(t *testing.T) {
	f := newClaudeRegFixture(t)
	a := f.startTree("a")
	a.sessionRecord(a.pid, "S1", a.socket)
	mustReg(t, a.reg(f.scope("p"), a.root("S1"), nil))
	b := f.startTree("b")
	b.sessionRecord(b.pid, "S2", b.socket)
	mustReg(t, b.reg(f.scope("r"), b.root("S2"), nil))
	a.kill()
	base := f.registryBytes()
	refuseReg(t, b.reg(f.scope("p"), b.root("S2"), nil), "claude process is already owned by another recipient")

	b.kill()
	c := f.startTree("c")
	c.configRoot = b.configRoot
	c.sessionRecord(c.pid, "S2", c.socket)
	refuseReg(t, c.reg(f.scope("p"), c.root("S2"), nil), "claude conversation is already owned by another recipient")
	if !bytes.Equal(base, f.registryBytes()) {
		t.Fatal("a refused takeover rewrote the registry")
	}
	f.assertPassive()
}

// The real SessionStart hook registers a new recipient on a machine whose
// registry is full of sessions that have exited.
func TestClaudeRegistrationHookMakesRoomInFullRegistry(t *testing.T) {
	f := newClaudeRegFixture(t)
	doc := claudeFullDocument(t)
	if err := f.app().writeClaudeBindingsDocument(doc); err != nil {
		t.Fatal(err)
	}
	a := f.startTree("a")
	a.sessionRecord(a.pid, "S1", a.socket)
	a.hookRegister(t, "p", "S1", nil)
	rows := f.storedRows(t)
	if len(rows) != claudeBindingsMax {
		t.Fatalf("expected %d rows, got %d", claudeBindingsMax, len(rows))
	}
	for _, b := range rows {
		if b.Recipient == doc.Bindings[claudeBindingsMax-1].Recipient {
			t.Fatal("the oldest exited owner kept its row")
		}
	}
	f.assertPassive()
}

// A pid number means nothing in another pid namespace: a live owner looks
// dead from a container that shares the home, and the other way round. A
// container with its own boot id does not make the owner look rebooted either.
func TestClaudeRegistrationKeepsOwnerInAnotherNamespace(t *testing.T) {
	for name, boot := range map[string]string{"same boot id": claudeBootID(), "another boot id": claudeTestOtherBoot} {
		t.Run(name, func(t *testing.T) {
			f := newClaudeRegFixture(t)
			outer := f.startTree("outer")
			outer.sessionRecord(outer.pid, "S1", outer.socket)
			inner := f.startNamespacedTree("inner", boot)
			inner.sessionRecord(inner.pid, "S2", inner.socket)

			outer.hookRegister(t, "p", "S1", nil)
			base := f.registryBytes()
			refuseReg(t, inner.reg(f.scope("p"), inner.root("S2"), nil), "cannot be stolen")
			// Resuming the owner's conversation in there does not take the row either.
			resume := inner.root("S1")
			resume.ConfigRoot = outer.configRoot
			outer.sessionRecord(inner.pid, "S1", inner.socket)
			refuseReg(t, inner.reg(f.scope("p"), resume, nil), "previous process fenced")
			if !bytes.Equal(base, f.registryBytes()) {
				t.Fatal("a refused takeover rewrote the registry")
			}

			if err := os.Remove(f.registryPath()); err != nil {
				t.Fatal(err)
			}
			inner.hookRegister(t, "p", "S2", nil)
			base = f.registryBytes()
			refuseReg(t, outer.reg(f.scope("p"), outer.root("S1"), nil), "cannot be stolen")
			if !bytes.Equal(base, f.registryBytes()) {
				t.Fatal("a refused takeover rewrote the registry")
			}

			// The initial namespace sees every process, so there the exit is
			// provable, unless the boot id says the pid is from somewhere else.
			if claudePIDNamespace() == claudeInitialPIDNamespace {
				inner.kill()
				deadline := time.Now().Add(20 * time.Second)
				for !claudeProcessAbsent(inner.pid, inner.start) {
					if time.Now().After(deadline) {
						t.Fatal("the exited owner is still reported as present")
					}
					time.Sleep(10 * time.Millisecond)
				}
				if boot != f.boot {
					refuseReg(t, outer.reg(f.scope("p"), outer.root("S1"), nil), "cannot be stolen")
				} else {
					outer.hookRegister(t, "p", "S1", nil)
					if rows := f.storedRows(t); len(rows) != 1 || rows[0].PID != outer.pid {
						t.Fatalf("the exited owner kept its row: %+v", rows)
					}
				}
			}
			f.assertPassive()
		})
	}
}

// A full registry never drops a row whose owner lives in another pid
// namespace, even when that row is the oldest.
func TestClaudeRegistrationFullRegistryKeepsOtherNamespaces(t *testing.T) {
	for name, boot := range map[string]string{"same boot id": claudeBootID(), "another boot id": claudeTestOtherBoot} {
		t.Run(name, func(t *testing.T) {
			f := newClaudeRegFixture(t)
			outer := f.startTree("outer")
			outer.sessionRecord(outer.pid, "S1", outer.socket)
			outer.hookRegister(t, "p", "S1", nil)
			inner := f.startNamespacedTree("inner", boot)
			inner.sessionRecord(inner.pid, "S2", inner.socket)
			namespace := inner.hookRegister(t, "r", "S2", nil).Generation[24:]

			// The other rows are later sessions of the container that have
			// exited, so from in there one of those makes room.
			doc := claudeDocumentEmpty()
			doc.Bindings = append(doc.Bindings, f.storedRows(t)[0])
			for _, row := range claudeFullDocument(t).Bindings[1:] {
				row.BootID = boot
				row.Generation = row.Generation[:24] + namespace
				row.UpdatedAt = time.Now().UTC()
				doc.Bindings = append(doc.Bindings, row)
			}
			if err := f.app().writeClaudeBindingsDocument(doc); err != nil {
				t.Fatal(err)
			}
			inner.hookRegister(t, "r", "S2", nil)
			rows := f.storedRows(t)
			if len(rows) != claudeBindingsMax || rows[0].PID != outer.pid || rows[0].SessionID != "S1" {
				t.Fatalf("a live owner lost its row to another namespace: %+v", rows)
			}
			f.assertPassive()
		})
	}
}

// Only a row older than this boot proves a reboot. Where the boot time cannot
// be read, no owner with another boot id is released.
func TestClaudeRegistrationNeedsBootTimeToProveReboot(t *testing.T) {
	for name, hidden := range map[string]bool{"boot time known": false, "boot time unreadable": true} {
		t.Run(name, func(t *testing.T) {
			f := newClaudeRegFixture(t)
			var extra []string
			if hidden {
				extra = []string{"--ro-bind", f.file("stat", ""), "/proc/stat"}
			}
			tr := f.startNamespacedTree("a", claudeTestOtherBoot, extra...)
			tr.sessionRecord(tr.pid, "S2", tr.socket)

			// Every row is from an earlier boot; the first one is p's.
			full := claudeFullDocument(t)
			full.Canary = []claudeScope{}
			full.Bindings[0].claudeScope = f.scope("p")
			one := claudeDocumentEmpty()
			one.Bindings = append(one.Bindings, full.Bindings[0])
			resumed := claudeDocumentEmpty()
			resumed.Bindings = append(resumed.Bindings, full.Bindings[0])
			resumed.Bindings[0].ConfigRoot, resumed.Bindings[0].SessionID = tr.configRoot, "S2"
			for _, c := range []struct {
				name, profile, refusal string
				doc                    claudeBindingsFile
			}{
				{"new conversation", "p", "cannot be stolen", one},
				{"resume", "p", "previous process fenced", resumed},
				{"full registry", "r", "claude registry is full", full},
			} {
				if err := f.app().writeClaudeBindingsDocument(c.doc); err != nil {
					t.Fatal(err)
				}
				base := f.registryBytes()
				r := tr.reg(f.scope(c.profile), tr.root("S2"), nil)
				if !hidden {
					if !r.OK {
						t.Errorf("%s: an owner from an earlier boot kept its row: %s", c.name, r.Err)
					}
					continue
				}
				if r.OK || !strings.Contains(r.Err, c.refusal) || !bytes.Equal(base, f.registryBytes()) {
					t.Errorf("%s: released an owner that may be live: %+v", c.name, r)
				}
			}
			f.assertPassive()
		})
	}
}

// A /proc that hides other processes cannot show that one of them is gone.
func TestClaudeProcessAbsentNeedsTheWholeProc(t *testing.T) {
	hide := []string{"--dev-bind", "/", "/", "--tmpfs", "/proc", "--die-with-parent"}
	if out, err := exec.Command("bwrap", append(hide, "true")...).CombinedOutput(); err != nil {
		t.Skipf("cannot hide /proc here: %v %s", err, out)
	}
	cmd := exec.Command("bwrap", append(hide, os.Args[0], "-test.run=^TestClaudeHelperProcess$")...)
	cmd.Env = append(os.Environ(), "VECNET_CLAUDE_HELPER_ROLE=absent",
		"VECNET_CLAUDE_PID="+strconv.Itoa(os.Getpid()), "VECNET_CLAUDE_START="+procStart(os.Getpid()))
	// Only stdout: without /proc the race runtime warns on stderr.
	out, err := cmd.Output()
	if got := strings.TrimSpace(string(out)); err != nil || got != "absent=false" {
		t.Fatalf("a live process that /proc does not list: %q %v", got, err)
	}
}

// The rules above without a second namespace, for machines that cannot make
// one: the generation names the owner's namespace, and any other observer
// must be able to see every process.
func TestClaudeProcessFencedAcrossNamespaces(t *testing.T) {
	self := claudePIDNamespace()
	if len(self) != 8 {
		t.Fatalf("this process's pid namespace is unknown: %q", self)
	}
	generation, err := claudeGeneration()
	if err != nil || !claudeToken.MatchString(generation) || !strings.HasSuffix(generation, self) {
		t.Fatalf("generation %q does not name namespace %s: %v", generation, self, err)
	}
	live := claudeBinding{Generation: generation, claudeRoot: claudeRoot{PID: os.Getpid(), ProcessStart: procStart(os.Getpid()), BootID: claudeBootID()}}
	gone := live
	gone.ProcessStart = "12"
	const elsewhere = "0badcafe"
	foreign := func(b claudeBinding) claudeBinding {
		b.Generation = b.Generation[:24] + elsewhere
		return b
	}
	booted := claudeBootTime()
	if booted.IsZero() || !booted.Before(time.Now()) {
		t.Fatalf("this host's boot time is unknown: %v", booted)
	}
	rebooted := gone
	rebooted.BootID, rebooted.UpdatedAt = "01234567-89ab-cdef-0123-456789abcdef", booted.Add(-time.Minute)
	otherBoot := rebooted
	otherBoot.UpdatedAt = booted.Add(time.Minute)
	for _, c := range []struct {
		name, from string
		booted     time.Time
		row        claudeBinding
		want       bool
	}{
		{"live owner here", self, booted, live, false},
		{"exited owner here", self, booted, gone, true},
		{"exited owner, seen from a container", elsewhere, booted, gone, false},
		{"exited owner, own namespace unknown", "", booted, gone, false},
		{"live owner elsewhere, seen from the host", claudeInitialPIDNamespace, booted, foreign(live), false},
		{"exited owner elsewhere, seen from the host", claudeInitialPIDNamespace, booted, foreign(gone), true},
		{"owner from an earlier boot", self, booted, rebooted, true},
		{"owner from an earlier boot, seen from a container", elsewhere, booted, rebooted, true},
		{"owner from an earlier boot, boot time unknown", self, time.Time{}, rebooted, false},
		{"other boot id, row from this boot", self, booted, otherBoot, false},
		{"other boot id, row from this boot, seen from the host", claudeInitialPIDNamespace, booted, foreign(otherBoot), false},
	} {
		if got := claudeProcessFencedFrom(c.from, c.booted, c.row); got != c.want {
			t.Errorf("%s: gone=%v, want %v", c.name, got, c.want)
		}
	}
}

func TestClaudeRegistrationFencesResumeAndClear(t *testing.T) {
	f := newClaudeRegFixture(t)
	a := f.startTree("a")
	a.sessionRecord(a.pid, "S1", a.socket)
	first := mustReg(t, a.reg(f.scope("p"), a.root("S1"), nil))

	b := f.startTree("b")
	// Resume keeps the conversation and config root but has a fresh process
	// and endpoint: Claude's session row for the new pid appears there.
	resume := claudeRoot{ConfigRoot: a.configRoot, SessionID: "S1", SocketPath: b.socket, ProcessStart: b.start, BootID: f.boot, PID: b.pid, UID: os.Geteuid()}
	a.sessionRecord(b.pid, "S1", b.socket)

	// The old process is still live: the resume is fenced and refused.
	refuseReg(t, b.reg(f.scope("p"), resume, nil), "fenced")
	state := f.registryBytes()

	a.kill()
	// A claim for the dead process is a stale observation and changes nothing.
	refuseReg(t, b.reg(f.scope("p"), a.root("S1"), nil), "")

	second := mustReg(t, b.reg(f.scope("p"), resume, nil))
	if second.Generation == first.Generation {
		t.Fatal("approved resume kept the old generation")
	}
	if rows := f.storedRows(t); len(rows) != 1 || rows[0].PID != b.pid {
		t.Fatalf("resume did not replace the binding: %+v", rows)
	}

	// /clear: same live process, new conversation id recorded by Claude.
	clear := resume
	clear.SessionID = "S2"
	a.sessionRecord(b.pid, "S2", b.socket)
	third := mustReg(t, b.reg(f.scope("p"), clear, nil))
	if third.Generation == second.Generation {
		t.Fatal("verified clear kept the old generation")
	}
	state = f.registryBytes()

	// Unknown transitions stay pending: same conversation and process but a
	// different endpoint is neither resume nor clear.
	unknown := clear
	unknown.SocketPath = filepath.Join(f.dir, "other.sock")
	if ln, err := net.Listen("unix", unknown.SocketPath); err == nil {
		t.Cleanup(func() { ln.Close() })
	} else {
		t.Fatal(err)
	}
	a.sessionRecord(b.pid, "S2", unknown.SocketPath)
	refuseReg(t, b.reg(f.scope("p"), unknown, nil), "pending")

	// A stale clear observation (registry still reports S2) cannot register S3.
	stale := clear
	stale.SessionID = "S3"
	refuseReg(t, b.reg(f.scope("p"), stale, nil), "session")

	// The retired conversation id is no longer registrable either.
	retired := clear
	retired.SessionID = "S1"
	refuseReg(t, b.reg(f.scope("p"), retired, nil), "session")

	if after := f.registryBytes(); !bytes.Equal(state, after) {
		t.Fatal("refused transitions changed the registry")
	}
	f.assertPassive()
}

func TestClaudeRegistrationRejectsUnsafeRegistryAndPIDReuse(t *testing.T) {
	f := newClaudeRegFixture(t)
	a := f.startTree("a")
	a.sessionRecord(a.pid, "S1", a.socket)
	mustReg(t, a.reg(f.scope("p"), a.root("S1"), nil))
	base := f.registryBytes()
	checkUnchanged := func(label string, r claudeRegResult, want string) {
		t.Helper()
		refuseReg(t, r, want)
		if after := f.registryBytes(); !bytes.Equal(after, base) {
			t.Fatalf("%s: refused registration rewrote the registry", label)
		}
	}

	// Version and schema are strict: unknown fields, missing fields and a
	// wrong version are all refused without repairing the file.
	for label, doc := range map[string]string{
		"wrong version": `{"version":3,"bindings":[],"opt_outs":[],"canary":[]}`,
		"v2 no canary":  `{"version":2,"bindings":[],"opt_outs":[]}`,
		"v2 bad canary": `{"version":2,"bindings":[],"opt_outs":[],"canary":[{"config_path":"/x","profile":"p","hub_identity":"https://h","hub_endpoint":"https://h","caller":"peer_A","recipient":"peer_A"}]}`,
		"v2 bad digest": `{"version":2,"bindings":[{"config_path":"/x","profile":"p","hub_identity":"` + claudeTestHubPin + `","hub_endpoint":"https://h","caller":"peer_A","recipient":"peer_A","config_root":"/x","session_id":"S1","process_start":"12","boot_id":"01234567-89ab-cdef-0123-456789abcdef","exe_sha256":"ABC","pid":9,"uid":1000,"generation":"0123456789abcdef0123456789abcdef","updated_at":"2026-11-19T00:00:00Z"}],"opt_outs":[],"canary":[]}`,
		"v2 old field":  `{"version":2,"bindings":[{"config_path":"/x","profile":"p","hub_identity":"` + claudeTestHubPin + `","hub_endpoint":"https://h","caller":"peer_A","recipient":"peer_A","config_root":"/x","session_id":"S1","process_start":"12","boot_id":"01234567-89ab-cdef-0123-456789abcdef","version":"2.1.322","pid":9,"uid":1000,"generation":"0123456789abcdef0123456789abcdef","updated_at":"2026-11-19T00:00:00Z"}],"opt_outs":[],"canary":[]}`,
		"unknown field": `{"version":1,"bindings":[{"config_path":"/x","profile":"p","hub_identity":"h","hub_endpoint":"h","caller":"c","recipient":"c","config_root":"/x","session_id":"S1","process_start":"12","boot_id":"01234567-89ab-cdef-0123-456789abcdef","version":"v","pid":9,"uid":1000,"generation":"0123456789abcdef0123456789abcdef","updated_at":"2026-11-19T00:00:00Z","mystery":1}],"opt_outs":[]}`,
		"missing field": `{"version":1,"bindings":[{"config_path":"/x","profile":"p","hub_identity":"h","hub_endpoint":"h","caller":"c","recipient":"c","config_root":"/x","session_id":"S1","process_start":"12","version":"v","pid":9,"uid":1000,"generation":"0123456789abcdef0123456789abcdef","updated_at":"2026-11-19T00:00:00Z"}],"opt_outs":[]}`,
		"trailing data": string(base[:len(base)-1]) + "\n{}\n",
		"duplicate key": `{"version":1,"version":1,"bindings":[],"opt_outs":[]}`,
	} {
		if err := os.WriteFile(f.registryPath(), []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		r := a.reg(f.scope("p"), a.root("S1"), nil)
		if r.OK {
			t.Fatalf("%s: registration accepted an unsafe registry", label)
		}
		if after := f.registryBytes(); !bytes.Equal(after, []byte(doc)) {
			t.Fatalf("%s: refused registration rewrote the registry", label)
		}
	}
	if err := os.WriteFile(f.registryPath(), base, 0o600); err != nil {
		t.Fatal(err)
	}

	// Unsafe permissions refuse every use until made private again.
	if err := os.Chmod(f.registryPath(), 0o644); err != nil {
		t.Fatal(err)
	}
	checkUnchanged("group-readable registry", a.reg(f.scope("p"), a.root("S1"), nil), "unsafe")
	if err := os.Chmod(f.registryPath(), 0o600); err != nil {
		t.Fatal(err)
	}
	if r := a.reg(f.scope("p"), a.root("S1"), nil); !r.OK {
		t.Fatalf("private registry still refused: %s", r.Err)
	}

	// A symlinked registry document is never followed.
	if err := os.Rename(f.registryPath(), f.registryPath()+".real"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f.registryPath()+".real", f.registryPath()); err != nil {
		t.Fatal(err)
	}
	refuseReg(t, a.reg(f.scope("p"), a.root("S1"), nil), "")
	if err := os.Remove(f.registryPath()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(f.registryPath()+".real", f.registryPath()); err != nil {
		t.Fatal(err)
	}

	// PID reuse: the same pid with a different start identity is a
	// different process, never a continuation.
	reused := a.root("S1")
	reused.ProcessStart = "424242"
	checkUnchanged("pid reuse start mismatch", a.reg(f.scope("p"), reused, nil), "start")

	// The claimed process must belong to this user.
	otherUID := a.root("S1")
	otherUID.UID++
	checkUnchanged("another uid", a.reg(f.scope("p"), otherUID, nil), "user")

	// A child agent (hook payload agent_id) never registers its parent
	// session, and a contradicting CLAUDE_PID is never accepted as proof.
	checkUnchanged("child agent", a.reg(f.scope("p"), a.root("S1"), map[string]string{"CLAUDE_AGENT_ID": "agent_7"}), "child agent")
	checkUnchanged("contradicting pid", a.reg(f.scope("p"), a.root("S1"), map[string]string{"CLAUDE_PID": strconv.Itoa(os.Getpid())}), "contradicts")
	checkUnchanged("contradicting socket", a.reg(f.scope("p"), a.root("S1"), map[string]string{"CLAUDE_CODE_MESSAGING_SOCKET": filepath.Join(f.dir, "elsewhere.sock")}), "contradicts")

	// The socket must be an owned socket: symlinks and wrong types refuse.
	link := filepath.Join(f.dir, "sock-link")
	if err := os.Symlink(a.socket, link); err != nil {
		t.Fatal(err)
	}
	regular := filepath.Join(f.dir, "sock-regular")
	if err := os.WriteFile(regular, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for label, path := range map[string]string{"symlinked socket": link, "wrong socket type": regular} {
		bad := a.root("S1")
		bad.SocketPath = path
		a.sessionRecord(a.pid, "S1", path)
		checkUnchanged(label, a.reg(f.scope("p"), bad, nil), "socket")
	}
	a.sessionRecord(a.pid, "S1", a.socket)

	// A symlinked config root is not a trusted root either.
	cfgLink := filepath.Join(f.dir, "cfg-link")
	if err := os.Symlink(a.configRoot, cfgLink); err != nil {
		t.Fatal(err)
	}
	badRoot := a.root("S1")
	badRoot.ConfigRoot = cfgLink
	checkUnchanged("symlinked config root", a.reg(f.scope("p"), badRoot, nil), "root")

	// A dead claimed process is a stale observation: no idempotent renewal,
	// whatever tree observes it.
	c := f.startTree("c")
	a.kill()
	checkUnchanged("dead process", c.reg(f.scope("p"), a.root("S1"), nil), "live")
	owner := f.storedRows(t)[0]
	if !claudeProcessFenced(owner) {
		t.Fatal("dead process was not reported fenced")
	}
	owner.PID, owner.ProcessStart = os.Getpid(), "424242"
	if !claudeProcessFenced(owner) {
		t.Fatal("reused pid start was not reported fenced")
	}
	f.assertPassive()
}

// Claude Code creates its session rows under the user's umask, so umask 002
// leaves them 0664. Such a row registers only while nobody else can reach
// it; a sessions symlink is judged by the directory it leads to.
func TestClaudeRegistrationSessionRowModes(t *testing.T) {
	f := newClaudeRegFixture(t)
	a := f.startTree("a")
	a.sessionRecord(a.pid, "S1", a.socket)
	sessions := filepath.Join(a.configRoot, "sessions")
	target := filepath.Join(f.dir, "shared-sessions")
	row := strconv.Itoa(a.pid) + ".json"
	for _, c := range []struct {
		name           string
		row, dir, root os.FileMode
		link, want     bool
	}{
		{"private row", 0o600, 0o700, 0o700, false, true},
		{"umask 022 row", 0o644, 0o755, 0o755, false, true},
		{"umask 002 row", 0o664, 0o700, 0o700, false, true},
		{"umask 000 row", 0o666, 0o700, 0o700, false, true},
		{"private directory in an open root", 0o664, 0o700, 0o755, false, true},
		{"open directory in a private root", 0o664, 0o775, 0o700, false, false},
		{"open directory in an open root", 0o664, 0o755, 0o755, false, false},
		{"traversable directory in an open root", 0o664, 0o710, 0o755, false, false},
		{"linked umask 022 row", 0o644, 0o755, 0o700, true, true},
		{"linked private directory", 0o664, 0o700, 0o700, true, true},
		{"linked readable directory", 0o664, 0o755, 0o700, true, false},
		{"linked open directory", 0o664, 0o777, 0o700, true, false},
	} {
		if c.link {
			if err := os.Rename(sessions, target); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, sessions); err != nil {
				t.Fatal(err)
			}
		}
		for path, mode := range map[string]os.FileMode{filepath.Join(sessions, row): c.row, sessions: c.dir, a.configRoot: c.root} {
			if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
		}
		r := a.reg(f.scope("p"), a.root("S1"), nil)
		if r.OK != c.want {
			t.Errorf("%s: registered=%v, want %v (%s)", c.name, r.OK, c.want, r.Err)
		}
		if !r.OK && !strings.Contains(r.Err, "session registry row") {
			t.Errorf("%s: refused for another reason: %s", c.name, r.Err)
		}
		if c.link {
			if err := os.Remove(sessions); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(target, sessions); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Under umask 002 Claude Code makes its config root 0775. The group could
	// then replace the sessions directory, so the root stays refused, and the
	// refusal says what to do.
	if err := os.Chmod(filepath.Join(sessions, row), 0o664); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(a.configRoot, 0o775); err != nil {
		t.Fatal(err)
	}
	refuseReg(t, a.reg(f.scope("p"), a.root("S1"), nil), "claude config root is writable by other users; run chmod go-w")
	if err := os.Chmod(a.configRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	mustReg(t, a.reg(f.scope("p"), a.root("S1"), nil))

	// The real SessionStart hook registers from a umask 002 row too.
	b := f.startTree("b")
	b.sessionRecord(b.pid, "S2", b.socket)
	if err := os.Chmod(filepath.Join(b.configRoot, "sessions", strconv.Itoa(b.pid)+".json"), 0o664); err != nil {
		t.Fatal(err)
	}
	b.hookRegister(t, "r", "S2", nil)
	f.assertPassive()
}

func TestClaudeRegistrationOptOutSurvivesRepair(t *testing.T) {
	f := newClaudeRegFixture(t)
	ctx := context.Background()
	a := f.startTree("a")
	a.sessionRecord(a.pid, "S1", a.socket)
	first := mustReg(t, a.reg(f.scope("p"), a.root("S1"), nil))
	base := f.registryBytes()

	app := f.app()
	if err := app.setClaudeOptOut(ctx, f.scope("p"), true); err != nil {
		t.Fatal(err)
	}
	// A duplicate opt-out write stays idempotent.
	if err := app.setClaudeOptOut(ctx, f.scope("p"), true); err != nil {
		t.Fatal(err)
	}

	// Registration (including idempotent renewal, "repair") is refused and
	// the durable opt-out plus the stored binding survive.
	refuseReg(t, a.reg(f.scope("p"), a.root("S1"), nil), "opt-out")
	// A profile alias for the same recipient cannot bypass the opt-out.
	refuseReg(t, a.reg(f.scope("q"), a.root("S1"), nil), "opt-out")
	rows := f.storedRows(t)
	if len(rows) != 1 || rows[0].Generation != first.Generation {
		t.Fatalf("opt-out disturbed the stored binding: %+v", rows)
	}
	var doc struct {
		OptOuts []claudeScope `json:"opt_outs"`
	}
	if err := json.Unmarshal(f.registryBytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.OptOuts) != 1 {
		t.Fatalf("expected one durable opt-out row, got %d", len(doc.OptOuts))
	}
	if base2 := f.registryBytes(); bytes.Equal(base, base2) {
		t.Fatal("opt-out was not persisted")
	}

	// Other recipients are unaffected by an addressed opt-out.
	b := f.startTree("b")
	b.sessionRecord(b.pid, "S2", b.socket)
	other := mustReg(t, b.reg(f.scope("r"), b.root("S2"), nil))
	_ = other

	// Only the explicit re-enable clears it; renewal then resumes
	// idempotently with the original generation.
	if err := app.setClaudeOptOut(ctx, f.scope("p"), false); err != nil {
		t.Fatal(err)
	}
	again := mustReg(t, a.reg(f.scope("p"), a.root("S1"), nil))
	if again.Generation != first.Generation {
		t.Fatalf("re-enable changed the generation: %s vs %s", again.Generation, first.Generation)
	}
	f.assertPassive()
}

// TestClaudeHelperProcess is re-entered as a subprocess: "claude" is the
// fake Claude process owning claimed roots; "register" is its child that
// performs one registration with an isolated environment; "hook" is its
// child that runs one real hook invocation.
func TestClaudeHelperProcess(t *testing.T) {
	switch os.Getenv("VECNET_CLAUDE_HELPER_ROLE") {
	case "":
		return
	case "claude":
		claudeHelperClaude()
	case "register":
		claudeHelperRegister(t)
	case "reconcile":
		claudeHelperReconcile(t)
	case "hook":
		claudeHelperHook(t)
	case "absent":
		pid, _ := strconv.Atoi(os.Getenv("VECNET_CLAUDE_PID"))
		fmt.Printf("absent=%v\n", claudeProcessAbsent(pid, os.Getenv("VECNET_CLAUDE_START")))
	default:
		fmt.Fprintln(os.Stderr, "unknown helper role")
	}
	os.Exit(0)
}

func claudeHelperClaude() {
	raw, err := json.Marshal(struct {
		PID   int    `json:"pid"`
		Start string `json:"start"`
	}{os.Getpid(), procStart(os.Getpid())})
	if err != nil {
		os.Exit(1)
	}
	if err := os.WriteFile(os.Getenv("VECNET_CLAUDE_IDENTITY"), raw, 0o600); err != nil {
		os.Exit(1)
	}
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		line := strings.TrimSpace(in.Text())
		if line == "" {
			continue
		}
		var job struct {
			Role    string `json:"role"`
			Payload string `json:"payload"`
			Result  string `json:"result"`
		}
		if json.Unmarshal([]byte(line), &job) != nil || job.Payload == "" || job.Result == "" {
			continue
		}
		if job.Role == "" {
			job.Role = "register"
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestClaudeHelperProcess$")
		cmd.Env = append(os.Environ(),
			"VECNET_CLAUDE_HELPER_ROLE="+job.Role,
			"VECNET_CLAUDE_PAYLOAD="+job.Payload,
			"VECNET_CLAUDE_RESULT="+job.Result)
		cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
		_ = cmd.Run()
	}
}

// claudeHelperJobSeams counts every claudeBuildHash call in the helper
// child into the job's hash log (restored by t.Cleanup). Production binaries
// carry none of this code.
func claudeHelperJobSeams(t *testing.T, hashLog string) {
	real := claudeBuildHash
	t.Cleanup(func() { claudeBuildHash = real })
	claudeBuildHash = func(ctx context.Context, r io.Reader) (string, error) {
		if hashLog != "" {
			if f, err := os.OpenFile(hashLog, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
				_, _ = f.WriteString("hash\n")
				_ = f.Close()
			}
		}
		return real(ctx, r)
	}
}

func claudeHelperRegister(t *testing.T) {
	result := os.Getenv("VECNET_CLAUDE_RESULT")
	fail := func(msg string) {
		raw, _ := json.Marshal(claudeRegResult{Err: msg})
		_ = os.WriteFile(result, raw, 0o600)
		os.Exit(0)
	}
	raw, err := os.ReadFile(os.Getenv("VECNET_CLAUDE_PAYLOAD"))
	if err != nil {
		fail("payload: " + err.Error())
	}
	var payload struct {
		Env     map[string]string `json:"env"`
		Scope   claudeScope       `json:"scope"`
		Root    claudeRoot        `json:"root"`
		HashLog string            `json:"hash_log"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		fail("payload: " + err.Error())
	}
	claudeHelperJobSeams(t, payload.HashLog)
	a := &app{ctx: context.Background(), stdout: io.Discard, stderr: io.Discard, getenv: func(k string) string { return payload.Env[k] }}
	binding, err := a.registerClaudeRoot(context.Background(), payload.Scope, payload.Root)
	out := claudeRegResult{OK: err == nil, Binding: binding}
	if err != nil {
		out.Err = err.Error()
	}
	raw, _ = json.Marshal(out)
	_ = os.WriteFile(result, raw, 0o600)
	os.Exit(0)
}

type claudeHookResult struct {
	Stdout string        `json:"stdout"`
	Stderr string        `json:"stderr"`
	Waits  int           `json:"waits"` // how often it waited for the session row
	Took   time.Duration `json:"took"`
}

// claudeHelperReconcile runs one enrollment reconciliation with an isolated
// environment, as a real child of the claimed Claude process.
func claudeHelperReconcile(t *testing.T) {
	result := os.Getenv("VECNET_CLAUDE_RESULT")
	fail := func(msg string) {
		raw, _ := json.Marshal(localSetupResult{State: "pending", Reason: msg})
		_ = os.WriteFile(result, raw, 0o600)
		os.Exit(0)
	}
	raw, err := os.ReadFile(os.Getenv("VECNET_CLAUDE_PAYLOAD"))
	if err != nil {
		fail("payload: " + err.Error())
	}
	var payload struct {
		Env       map[string]string `json:"env"`
		Record    claudeEnrollment  `json:"record"`
		RuntimeOK bool              `json:"runtime_ok"`
		HashLog   string            `json:"hash_log"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		fail("payload: " + err.Error())
	}
	claudeHelperJobSeams(t, payload.HashLog)
	extendClaudeEnrollmentBudget(t)
	a := &app{ctx: context.Background(), stdout: io.Discard, stderr: io.Discard, getenv: func(k string) string { return payload.Env[k] }}
	if payload.RuntimeOK {
		a.localRuntime = func(context.Context) error { return nil }
	}
	res := a.reconcileClaudeEnrollment(context.Background(), payload.Record)
	out, _ := json.Marshal(res)
	_ = os.WriteFile(result, out, 0o600)
	os.Exit(0)
}

// reconcile runs one enrollment reconciliation from a child of this tree.
func (tr *claudeTree) reconcile(record claudeEnrollment, env map[string]string) localSetupResult {
	tr.f.t.Helper()
	tr.f.seq++
	base := filepath.Join(tr.f.dir, fmt.Sprintf("job-%s-%d", tr.name, tr.f.seq))
	payload := base + "-payload.json"
	result := base + "-result.json"
	if env == nil {
		env = map[string]string{}
	}
	merged := map[string]string{}
	for k, v := range tr.f.env {
		merged[k] = v
	}
	for k, v := range env {
		merged[k] = v
	}
	raw, err := json.Marshal(struct {
		Env       map[string]string `json:"env"`
		Record    claudeEnrollment  `json:"record"`
		RuntimeOK bool              `json:"runtime_ok"`
		HashLog   string            `json:"hash_log"`
	}{merged, record, tr.f.runtimeOK, tr.f.hashLog})
	if err != nil {
		tr.f.t.Fatal(err)
	}
	if err := os.WriteFile(payload, raw, 0o600); err != nil {
		tr.f.t.Fatal(err)
	}
	tr.job("reconcile", payload, result)
	deadline := time.Now().Add(30 * time.Second)
	for {
		raw, err := os.ReadFile(result)
		if err == nil {
			var r localSetupResult
			if json.Unmarshal(raw, &r) == nil && r.State != "" {
				_ = os.Remove(result)
				return r
			}
		}
		if time.Now().After(deadline) {
			tr.f.t.Fatalf("reconcile job on tree %s produced no result", tr.name)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// claudeHelperHook runs one hook invocation inside the real hook worker,
// with an isolated environment, the job's stdin and captured output.
func claudeHelperHook(t *testing.T) {
	result := os.Getenv("VECNET_CLAUDE_RESULT")
	fail := func(msg string) {
		raw, _ := json.Marshal(claudeHookResult{Stderr: msg})
		_ = os.WriteFile(result, raw, 0o600)
		os.Exit(0)
	}
	raw, err := os.ReadFile(os.Getenv("VECNET_CLAUDE_PAYLOAD"))
	if err != nil {
		fail("payload: " + err.Error())
	}
	var job struct {
		Env     map[string]string `json:"env"`
		Args    []string          `json:"args"`
		Stdin   string            `json:"stdin"`
		HashLog string            `json:"hash_log"`
		Late    []claudeRowStep   `json:"late"`
	}
	if err := json.Unmarshal(raw, &job); err != nil {
		fail("payload: " + err.Error())
	}
	claudeHelperJobSeams(t, job.HashLog)
	waits, pause := 0, claudeRowPause
	claudeRowPause = func(ctx context.Context, until time.Time) bool {
		if len(job.Late) == 0 {
			again := pause(ctx, until)
			if again {
				waits++
			}
			return again
		}
		if waits == len(job.Late) {
			return false
		}
		step := job.Late[waits]
		waits++
		root := job.Env["CLAUDE_CONFIG_DIR"]
		if step.Row != "" {
			if err := os.MkdirAll(filepath.Join(root, "sessions"), 0o700); err != nil {
				fail(err.Error())
			}
			if err := os.WriteFile(filepath.Join(root, "sessions", job.Env["CLAUDE_PID"]+".json"), []byte(step.Row), 0o600); err != nil {
				fail(err.Error())
			}
		}
		if step.Root != 0 {
			if err := os.Chmod(root, step.Root); err != nil {
				fail(err.Error())
			}
		}
		return true
	}
	var out, errs bytes.Buffer
	began := time.Now()
	a := &app{ctx: context.Background(), stdin: strings.NewReader(job.Stdin), stdout: &out, stderr: &errs, getenv: func(k string) string { return job.Env[k] }, inHook: true}
	a.hookRun(job.Args, hookNow, func() {}, func(data []byte) error {
		_, e := out.Write(data)
		return e
	}, 0)
	raw, _ = json.Marshal(claudeHookResult{Stdout: out.String(), Stderr: errs.String(), Waits: waits, Took: time.Since(began)})
	_ = os.WriteFile(result, raw, 0o600)
	os.Exit(0)
}

// TestClaudeRegistrationGlobalDisableFailsClosedOnBadSettings covers the
// task 5 review finding: the global-disable refusal in registerClaudeRoot
// must fail closed when the versioned Claude settings are unreadable or
// invalid (as readClaudeStatus already does), never skip the refusal and
// register through an unknown policy state.
func TestClaudeRegistrationGlobalDisableFailsClosedOnBadSettings(t *testing.T) {
	f := newClaudeRegFixture(t)
	a := f.startTree("a")
	a.sessionRecord(a.pid, "S1", a.socket)

	// An unreadable settings document must itself refuse registration.
	os.MkdirAll(filepath.Dir(claudeStatePath(f.dir, claudeSettingsName)), 0o700)
	if err := os.WriteFile(claudeStatePath(f.dir, claudeSettingsName), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	refuseReg(t, a.reg(f.scope("p"), a.root("S1"), nil), "invalid claude settings state")
	if n := f.storedBindingCount(t); n != 0 {
		t.Fatalf("registration through an unreadable settings document left %d rows", n)
	}

	// A valid document without the disable flag keeps registration working,
	// proving the fail-closed branch is the settings reader, not a blanket
	// refusal.
	if err := os.WriteFile(claudeStatePath(f.dir, claudeSettingsName), []byte(`{"version":1,"disabled":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mustReg(t, a.reg(f.scope("p"), a.root("S1"), nil))
	f.assertPassive()
}

// --- delivery Phase 2, task 2: binding document v2 ---

// hookRegister runs one owned SessionStart hook from this tree (the real
// hook path, which observes the build) and returns the stored row for scope.
func (tr *claudeTree) hookRegister(t *testing.T, profile, session string, extra map[string]string) claudeBinding {
	t.Helper()
	env := tr.claudeHookEnv(session)
	for k, v := range extra {
		env[k] = v
	}
	out := tr.hook(env, []string{"--profile", profile, "--event", "session-start"}, sessionStartPayload(session))
	if out.Stdout != "" || out.Stderr != "" {
		t.Fatalf("session-start emitted output: stdout=%q stderr=%q", out.Stdout, out.Stderr)
	}
	for _, b := range tr.f.storedRows(t) {
		if claudeSameRecipient(b.claudeScope, tr.f.scope(profile)) {
			return b
		}
	}
	t.Fatalf("hook for profile %s registered no row", profile)
	return claudeBinding{}
}

// TestClaudeRegistrationIgnoresVersionEnv pins Review Focus 4 with build
// gating parked: CLAUDE_CODE_VERSION neither gates registration nor
// qualifies anything. A stale 2.1.322 export, a contradictory 9.9.9 export
// and no export at all register the same way, write no build evidence, and
// give the same admission.
func TestClaudeRegistrationIgnoresVersionEnv(t *testing.T) {
	for label, version := range map[string]string{"stale export": "2.1.322", "contradictory export": "9.9.9", "unset": ""} {
		t.Run(label, func(t *testing.T) {
			f := newClaudeRegFixture(t)
			a := f.startTree("a")
			a.sessionRecord(a.pid, "S1", a.socket)
			extra := map[string]string{}
			if version != "" {
				extra["CLAUDE_CODE_VERSION"] = version
			}
			row := a.hookRegister(t, "p", "S1", extra)
			if row.Build != "" || row.ExeSHA256 != "" || row.ExeIdentity != "" {
				t.Fatalf("registration wrote build evidence: %+v", row.claudeRoot)
			}
			adm := claudeAdmissionEvidence(row, nil, nil, false)
			if !adm.Live || !adm.Policy || !adm.VersionQualified || adm.BuildCheck != claudeBuildCheckDisabled {
				t.Fatalf("admission depends on the version export: %+v", adm)
			}
			if n := f.hashCalls(t); n != 0 {
				t.Fatalf("registration hashed %d time(s)", n)
			}
			f.assertPassive()
		})
	}
}

// TestClaudeRegistrationDoesNotHash pins the parked build gating: no hook
// (SessionStart, user prompt, post-tool) and no enrollment reconciliation
// ever hashes the Claude executable, and none writes build evidence or a
// digest cache entry.
func TestClaudeRegistrationDoesNotHash(t *testing.T) {
	hub, _ := claudeLegacyHub(t)
	f := claudeLegacyEnv(t, hub)
	a := f.startTree("a")
	a.sessionRecord(a.pid, "S1", a.socket)
	env := a.claudeHookEnv("S1")
	for k, v := range f.env {
		env[k] = v
	}
	if out := a.hook(env, []string{"--profile", "p", "--event", "session-start"}, sessionStartPayload("S1")); out.Stdout != "" || out.Stderr != "" {
		t.Fatalf("session-start emitted output: %+v", out)
	}
	a.hook(env, []string{"--profile", "p", "--event", "user-prompt"}, `{"hook_event_name":"UserPromptSubmit","session_id":"S1"}`)
	a.hook(env, []string{"--profile", "p", "--event", "post-tool"}, `{"hook_event_name":"PostToolUse","session_id":"S1","tool_name":"Bash"}`)
	if n := f.hashCalls(t); n != 0 {
		t.Fatalf("the hooks made %d hash call(s), want 0", n)
	}

	// In-session enrollment reconciliation (the enrol and repair path).
	intent := "0123456789abcdef0123456789abcdef"
	secret := "vn_peer_test"
	if err := saveConfig(f.config, Config{Profiles: map[string]Profile{
		"p": {Hub: hub, HubPubkey: claudeTestHubPin, Secret: secret, PeerID: "peer_A",
			EnrollmentIntent: intent, EnrollmentCredential: hookDigest([]byte(secret)),
			EnrollmentHub: normalizeHub(hub), EnrollmentCaller: "peer_A"},
	}}); err != nil {
		t.Fatal(err)
	}
	f.runtimeOK = true
	result := a.reconcile(claudeEnrollment{
		IntentID: intent, Hub: normalizeHub(hub), Caller: "peer_A",
		Config: f.config, Profile: "p", ConfigRoot: a.configRoot,
		State: claudeEnrollmentPending, UpdatedAt: time.Now().UTC(),
	}, a.claudeHookEnv("S1"))
	if result.State != claudeEnrollmentRegistered {
		t.Fatalf("reconcile settled %q: %s", result.State, result.Reason)
	}
	if n := f.hashCalls(t); n != 0 {
		t.Fatalf("hooks and enrollment made %d hash call(s), want 0", n)
	}
	rows := f.storedRows(t)
	if len(rows) != 1 || rows[0].Build != "" || rows[0].ExeSHA256 != "" || rows[0].ExeIdentity != "" {
		t.Fatalf("registration wrote build evidence: %+v", rows)
	}
	if _, err := f.app().readLocalState(claudeExeDigestsName); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("registration touched the parked digest cache: %v", err)
	}
	if bytes.Contains(f.registryBytes(), []byte("exe_sha256")) || bytes.Contains(f.registryBytes(), []byte(`"build"`)) {
		t.Fatalf("the stored row carries build fields: %s", f.registryBytes())
	}
	f.assertPassive()
}

// TestClaudeRegistrationRenewNeverRewrites pins the idempotent same-root
// transition with build fields parked: repeat hooks never rewrite the row,
// and a stored row carrying (legacy, well-formed) build evidence is kept as
// stored rather than erased by a registration that observes none.
func TestClaudeRegistrationRenewNeverRewrites(t *testing.T) {
	f := newClaudeRegFixture(t)
	a := f.startTree("a")
	a.sessionRecord(a.pid, "S1", a.socket)
	first := mustReg(t, a.reg(f.scope("p"), a.root("S1"), nil))
	base := f.registryBytes()
	for range 2 {
		if again := mustReg(t, a.reg(f.scope("p"), a.root("S1"), nil)); again.Generation != first.Generation {
			t.Fatal("an idempotent registration changed the generation")
		}
		if !bytes.Equal(base, f.registryBytes()) {
			t.Fatal("an idempotent registration rewrote the registry")
		}
	}
	// Seed build evidence (as a later re-enable would write it) and register
	// again without any: the stored evidence survives byte-for-byte.
	var doc claudeBindingsFile
	if err := json.Unmarshal(base, &doc); err != nil {
		t.Fatal(err)
	}
	doc.Bindings[0].Build, doc.Bindings[0].ExeSHA256, doc.Bindings[0].ExeIdentity = "2.1.322", strings.Repeat("ab", 32), "1:2:3:4:5"
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	claudeSeedLocalState(t, f.env, claudeBindingsName, append(raw, '\n'))
	seeded := f.registryBytes()
	if again := mustReg(t, a.reg(f.scope("p"), a.root("S1"), nil)); again.Generation != first.Generation {
		t.Fatal("registration without build evidence changed the generation")
	}
	if !bytes.Equal(seeded, f.registryBytes()) {
		t.Fatal("registration without build evidence rewrote (erased) the stored evidence")
	}
	f.assertPassive()
}

// TestClaudeRegistrationRepinRekeys pins a changed hub pin at the same
// endpoint: the existing row (old identity, old key) is re-keyed to the
// present pin with a fresh generation, so nothing stays fenced by the old
// scope; a different live root still cannot take it over.
func TestClaudeRegistrationRepinRekeys(t *testing.T) {
	f := newClaudeRegFixture(t)
	a := f.startTree("a")
	a.sessionRecord(a.pid, "S1", a.socket)
	first := mustReg(t, a.reg(f.scope("p"), a.root("S1"), nil))
	oldKey := claudeBindingKey(f.scope("p"))

	const newPin = "ed25519:AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA"
	if _, err := hubid.DecodePubkey(newPin); err != nil {
		t.Fatal(err)
	}
	if err := saveConfig(f.config, Config{Profiles: map[string]Profile{
		"p": {Hub: f.hub, HubPubkey: newPin, Secret: "vn_peer_test", PeerID: "peer_A"},
	}}); err != nil {
		t.Fatal(err)
	}
	repinned, err := f.app().claudeScopeForProfile("p")
	if err != nil || repinned.HubIdentity != newPin || repinned.HubEndpoint != f.scope("p").HubEndpoint {
		t.Fatalf("repinned scope = %+v, %v", repinned, err)
	}
	// A stale scope under the old pin is no longer witnessed.
	refuseReg(t, a.reg(f.scope("p"), a.root("S1"), nil), "differs from the profile's present pin")

	// Another live root cannot take the recipient over through the new pin.
	b := f.startTree("b")
	b.sessionRecord(b.pid, "S2", b.socket)
	refuseReg(t, b.reg(repinned, b.root("S2"), nil), "cannot be stolen")

	rekeyed := mustReg(t, a.reg(repinned, a.root("S1"), nil))
	if rekeyed.Generation == first.Generation {
		t.Fatal("a re-keyed row kept the old generation")
	}
	rows := f.storedRows(t)
	if len(rows) != 1 || rows[0].HubIdentity != newPin || claudeBindingKey(rows[0].claudeScope) == oldKey ||
		claudeBindingKey(rows[0].claudeScope) != claudeBindingKey(repinned) || rows[0].PID != a.pid {
		t.Fatalf("the row was not re-keyed to the present pin: %+v", rows)
	}
	// The re-keyed row is now idempotent under the new pin.
	base := f.registryBytes()
	if again := mustReg(t, a.reg(repinned, a.root("S1"), nil)); again.Generation != rekeyed.Generation {
		t.Fatal("registration after the re-key changed the generation")
	}
	if !bytes.Equal(base, f.registryBytes()) {
		t.Fatal("registration after the re-key rewrote the registry")
	}
	f.assertPassive()
}

// TestClaudeRegistrationHubAliasesShareOwner pins Review Focus 5: one hub
// reached through two URL aliases is one recipient scope.
func TestClaudeRegistrationHubAliasesShareOwner(t *testing.T) {
	f := newClaudeRegFixture(t)
	viaIP := f.hub
	viaName := strings.Replace(f.hub, "127.0.0.1", "localhost", 1)
	if viaIP == viaName {
		t.Fatalf("fixture hub %s is not a 127.0.0.1 URL", f.hub)
	}
	if err := saveConfig(f.config, Config{Profiles: map[string]Profile{
		"a": {Hub: viaIP, HubPubkey: claudeTestHubPin, Secret: "vn_peer_test_a", PeerID: "peer_A"},
		"b": {Hub: viaName, HubPubkey: claudeTestHubPin, Secret: "vn_peer_test_b", PeerID: "peer_A"},
	}}); err != nil {
		t.Fatal(err)
	}
	app := f.app()
	scopeA, err := app.claudeScopeForProfile("a")
	if err != nil {
		t.Fatal(err)
	}
	scopeB, err := app.claudeScopeForProfile("b")
	if err != nil {
		t.Fatal(err)
	}
	if scopeA.HubEndpoint == scopeB.HubEndpoint || scopeA.HubIdentity != claudeTestHubPin || scopeB.HubIdentity != claudeTestHubPin {
		t.Fatalf("alias scopes are not one pinned hub through two endpoints: %+v %+v", scopeA, scopeB)
	}
	if claudeBindingKey(scopeA) != claudeBindingKey(scopeB) {
		t.Fatal("two URL aliases of one pinned hub gave two binding keys")
	}

	first := f.startTree("first")
	first.sessionRecord(first.pid, "S1", first.socket)
	owner := mustReg(t, first.reg(scopeA, first.root("S1"), nil))
	base := f.registryBytes()
	second := f.startTree("second")
	second.sessionRecord(second.pid, "S2", second.socket)
	refuseReg(t, second.reg(scopeB, second.root("S2"), nil), "cannot be stolen")
	if !bytes.Equal(base, f.registryBytes()) {
		t.Fatal("the refused alias root rewrote the registry")
	}
	if rows := f.storedRows(t); len(rows) != 1 || rows[0].Generation != owner.Generation || rows[0].PID != first.pid {
		t.Fatalf("the alias disturbed the owner: %+v", rows)
	}
	f.assertPassive()
}

func TestClaudeRegistrationNeedsPinnedHub(t *testing.T) {
	f := newClaudeRegFixture(t)
	if err := saveConfig(f.config, Config{Profiles: map[string]Profile{
		"u": {Hub: f.hub, Secret: "vn_peer_test_u", PeerID: "peer_A"},
	}}); err != nil {
		t.Fatal(err)
	}
	app := f.app()
	const reason = "claude registration needs a pinned hub identity; run a hub-contacting vecnet command for this profile once (for example vecnet --net PROFILE inbox); claude status and claude disable do not pin"
	if _, err := app.claudeScopeForProfile("u"); err == nil || err.Error() != reason {
		t.Fatalf("unpinned scope derivation = %v, want the fixed reason", err)
	}
	// The endpoint form is never accepted as a hub identity.
	legacy, err := app.claudeScopeForProfileAllowLegacy("u")
	if err != nil {
		t.Fatal(err)
	}
	if legacy.HubIdentity != legacy.HubEndpoint {
		t.Fatalf("unpinned legacy scope = %+v", legacy)
	}
	a := f.startTree("a")
	a.sessionRecord(a.pid, "S1", a.socket)
	if r := a.reg(legacy, a.root("S1"), nil); r.OK || r.Err != reason {
		t.Fatalf("unpinned registration = %+v, want refusal with the fixed reason", r)
	}
	// The real hook path stays silent and registers nothing.
	a.hook(a.claudeHookEnv("S1"), []string{"--profile", "u", "--event", "session-start"}, sessionStartPayload("S1"))
	if n := f.storedBindingCount(t); n != 0 {
		t.Fatalf("an unpinned profile registered %d rows", n)
	}
	// Status reports legacy with the same fixed reason.
	if status := claudeStatusJSON(t, f.env, "--net", "u", "claude", "status", "--json"); status.Mode != "legacy" || status.Owner != "none" || status.Reason != reason {
		t.Fatalf("unpinned status = %+v", status)
	}

	// A TOFU pin (the sidecar a first ordinary command writes) is enough.
	hub, err := hubid.NormalizeURL(f.hub)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.updatePins(func(m map[string]pinRecord) error {
		m["u"] = pinRecord{Hub: hub, Pubkey: claudeTestHubPin, PinnedAt: time.Now().UTC().Format(time.RFC3339Nano), How: "tofu"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	pinned, err := app.claudeScopeForProfile("u")
	if err != nil || pinned.HubIdentity != claudeTestHubPin {
		t.Fatalf("TOFU-pinned scope = %+v, %v", pinned, err)
	}
	mustReg(t, a.reg(pinned, a.root("S1"), nil))
	f.assertPassive()
}

func TestClaudeBindingsV1Migrates(t *testing.T) {
	f := newClaudeRegFixture(t)
	endpoint := normalizeHub(f.hub)
	// A slice-3 v1 document: one endpoint-keyed binding with a version
	// string, and one opt-out for peer_A in the endpoint form.
	v1 := `{"version":1,"bindings":[{"config_path":` + jsonString(f.config) + `,"profile":"p","hub_identity":` + jsonString(endpoint) +
		`,"hub_endpoint":` + jsonString(endpoint) + `,"caller":"peer_B","recipient":"peer_B","config_root":"/x","session_id":"S9",` +
		`"process_start":"12","boot_id":"01234567-89ab-cdef-0123-456789abcdef","version":"2.1.322","pid":9,"uid":1000,` +
		`"generation":"0123456789abcdef0123456789abcdef","updated_at":"2026-11-19T00:00:00Z"}],` +
		`"opt_outs":[{"config_path":` + jsonString(f.config) + `,"profile":"p","hub_identity":` + jsonString(endpoint) +
		`,"hub_endpoint":` + jsonString(endpoint) + `,"caller":"peer_A","recipient":"peer_A"}]}`
	claudeSeedLocalState(t, f.env, claudeBindingsName, []byte(v1))

	if rows := f.storedRows(t); len(rows) != 0 {
		t.Fatalf("v1 bindings were not discarded: %+v", rows)
	}
	// The kept opt-out blocks the pinned form (registration, and a profile
	// alias of the same recipient) and the legacy endpoint form (status).
	a := f.startTree("a")
	a.sessionRecord(a.pid, "S1", a.socket)
	refuseReg(t, a.reg(f.scope("p"), a.root("S1"), nil), "opt-out")
	refuseReg(t, a.reg(f.scope("q"), a.root("S1"), nil), "opt-out")
	legacy := f.scope("p")
	legacy.HubIdentity = legacy.HubEndpoint
	for label, scope := range map[string]claudeScope{"pinned": f.scope("p"), "legacy": legacy} {
		status, err := f.app().readClaudeStatus(context.Background(), scope)
		if err != nil || status.Mode != "opted_out" {
			t.Fatalf("%s form is not opted out after migration: %+v %v", label, status, err)
		}
	}
	if !bytes.Equal(f.registryBytes(), []byte(v1)) {
		t.Fatal("a refused registration rewrote the v1 document")
	}

	// The next write emits v2 with the opt-out kept and no canary record.
	b := f.startTree("b")
	b.sessionRecord(b.pid, "S2", b.socket)
	mustReg(t, b.reg(f.scope("r"), b.root("S2"), nil))
	var doc struct {
		Version  int               `json:"version"`
		Bindings []json.RawMessage `json:"bindings"`
		OptOuts  []claudeScope     `json:"opt_outs"`
		Canary   []claudeScope     `json:"canary"`
	}
	if err := json.Unmarshal(f.registryBytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Version != 2 || len(doc.Bindings) != 1 || len(doc.OptOuts) != 1 || doc.OptOuts[0].Recipient != "peer_A" ||
		doc.Canary == nil || len(doc.Canary) != 0 {
		t.Fatalf("the rewrite is not v2 with the opt-out kept: %s", f.registryBytes())
	}
	if bytes.Contains(f.registryBytes(), []byte(`"version":"2.1.322"`)) || bytes.Contains(f.registryBytes(), []byte(`"S9"`)) {
		t.Fatalf("the rewrite kept a v1 binding: %s", f.registryBytes())
	}
	refuseReg(t, a.reg(f.scope("p"), a.root("S1"), nil), "opt-out")
	f.assertPassive()
}

// TestClaudeRegistrationRepinCollisionRefused pins the re-key collision: one
// hub behind two aliases, with E2 already re-pinned (row B = newPin@E2) while
// row A still holds oldPin@E1 for the same recipient. When A's root
// re-registers with E1 now pinned to newPin, its scope matches both rows; it
// is refused as a steal, nothing is written, and the registry stays readable.
// Both storage orders behave the same.
func TestClaudeRegistrationRepinCollisionRefused(t *testing.T) {
	const newPin = "ed25519:AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA"
	for _, order := range []string{"A first", "B first"} {
		t.Run(order, func(t *testing.T) {
			f := newClaudeRegFixture(t)
			e1 := f.hub
			e2 := strings.Replace(f.hub, "127.0.0.1", "localhost", 1)
			a := f.startTree("a")
			a.sessionRecord(a.pid, "S1", a.socket)
			b := f.startTree("b")
			b.sessionRecord(b.pid, "S2", b.socket)
			if err := saveConfig(f.config, Config{Profiles: map[string]Profile{
				"p":  {Hub: e1, HubPubkey: claudeTestHubPin, Secret: "vn_peer_test", PeerID: "peer_A"},
				"p2": {Hub: e2, HubPubkey: newPin, Secret: "vn_peer_test_2", PeerID: "peer_A"},
			}}); err != nil {
				t.Fatal(err)
			}
			scopeA, err := f.app().claudeScopeForProfile("p")
			if err != nil {
				t.Fatal(err)
			}
			scopeB, err := f.app().claudeScopeForProfile("p2")
			if err != nil {
				t.Fatal(err)
			}
			rowA := claudeBinding{claudeScope: scopeA, claudeRoot: a.root("S1"), Generation: strings.Repeat("a1", 16), UpdatedAt: time.Now().UTC()}
			rowB := claudeBinding{claudeScope: scopeB, claudeRoot: b.root("S2"), Generation: strings.Repeat("b2", 16), UpdatedAt: time.Now().UTC()}
			rows := []claudeBinding{rowA, rowB}
			if order == "B first" {
				rows = []claudeBinding{rowB, rowA}
			}
			doc := claudeDocumentEmpty()
			doc.Bindings = rows
			if err := claudeDocumentValidate(doc); err != nil {
				t.Fatalf("the two-row fixture is itself invalid: %v", err)
			}
			if err := f.app().writeClaudeBindingsDocument(doc); err != nil {
				t.Fatal(err)
			}
			base := f.registryBytes()

			// E1 is now pinned to the rotated key too.
			if err := saveConfig(f.config, Config{Profiles: map[string]Profile{
				"p":  {Hub: e1, HubPubkey: newPin, Secret: "vn_peer_test", PeerID: "peer_A"},
				"p2": {Hub: e2, HubPubkey: newPin, Secret: "vn_peer_test_2", PeerID: "peer_A"},
			}}); err != nil {
				t.Fatal(err)
			}
			repinned, err := f.app().claudeScopeForProfile("p")
			if err != nil || repinned.HubIdentity != newPin || repinned.HubEndpoint != scopeA.HubEndpoint {
				t.Fatalf("repinned scope = %+v, %v", repinned, err)
			}
			refuseReg(t, a.reg(repinned, a.root("S1"), nil), "cannot be stolen")
			if !bytes.Equal(base, f.registryBytes()) {
				t.Fatal("the refused re-key wrote the registry")
			}
			stored := f.storedRows(t) // the registry is still readable
			if len(stored) != 2 {
				t.Fatalf("the registry lost a row: %+v", stored)
			}
			// Status and later registrations keep working.
			if _, err := f.app().readClaudeStatus(context.Background(), repinned); err != nil {
				t.Fatalf("status after the refused re-key: %v", err)
			}
			mustReg(t, b.reg(scopeB, b.root("S2"), nil))
			f.assertPassive()
		})
	}
}

// TestClaudeBindingsWriteRefusesInvalidDocument pins the write-side guard:
// no code path can persist a document the strict reader would reject (here,
// two rows for one recipient under one key), and a refused write leaves the
// stored file untouched and readable.
func TestClaudeBindingsWriteRefusesInvalidDocument(t *testing.T) {
	f := newClaudeRegFixture(t)
	a := f.startTree("a")
	a.sessionRecord(a.pid, "S1", a.socket)
	first := mustReg(t, a.reg(f.scope("p"), a.root("S1"), nil))
	base := f.registryBytes()

	dup := first
	dup.ConfigRoot, dup.SessionID, dup.PID = filepath.Join(f.dir, "other-root"), "S9", first.PID+1
	dup.Generation = strings.Repeat("cd", 16)
	doc := claudeDocumentEmpty()
	doc.Bindings = []claudeBinding{first, dup}
	bad := map[string]claudeBindingsFile{"duplicate recipient": doc}
	wrongVersion := claudeDocumentEmpty()
	wrongVersion.Version = 1
	bad["wrong version"] = wrongVersion
	nilCanary := claudeDocumentEmpty()
	nilCanary.Canary = nil
	bad["missing canary"] = nilCanary
	endpointScope := f.scope("p")
	endpointScope.HubIdentity = endpointScope.HubEndpoint
	endpointRow := claudeDocumentEmpty()
	endpointRow.Bindings = []claudeBinding{{claudeScope: endpointScope, claudeRoot: first.claudeRoot, Generation: first.Generation, UpdatedAt: first.UpdatedAt}}
	bad["endpoint-form binding"] = endpointRow
	for label, d := range bad {
		if err := f.app().writeClaudeBindingsDocument(d); err == nil || !strings.Contains(err.Error(), "refused before write") {
			t.Fatalf("%s: the write was not refused: %v", label, err)
		}
		if !bytes.Equal(base, f.registryBytes()) {
			t.Fatalf("%s: a refused write changed the stored file", label)
		}
	}
	if rows := f.storedRows(t); len(rows) != 1 || rows[0].Generation != first.Generation {
		t.Fatalf("the stored registry is no longer the valid original: %+v", rows)
	}
}
