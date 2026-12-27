//go:build windows

package localruntime

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf16"

	"github.com/XertroV/vecnet/internal/platform"
	"golang.org/x/sys/windows"
)

type windowsTestHost struct {
	mu       sync.Mutex
	task     taskState
	calls    []string
	fail     string
	conflict bool
	started  func(windowsTask) // what the task does when it starts
}

func decodeTaskInput(args []string) (struct {
	Op         string      `json:"op"`
	Definition windowsTask `json:"definition"`
	Expected   string      `json:"expected"`
}, error) {
	var v struct {
		Op         string      `json:"op"`
		Definition windowsTask `json:"definition"`
		Expected   string      `json:"expected"`
	}
	raw, e := base64.StdEncoding.DecodeString(args[len(args)-1])
	if e != nil {
		return v, e
	}
	words := make([]uint16, len(raw)/2)
	for i := range words {
		words[i] = binary.LittleEndian.Uint16(raw[i*2:])
	}
	script := string(utf16.Decode(words))
	first := strings.SplitN(script, "\n", 2)[0]
	data := strings.TrimSuffix(strings.TrimPrefix(first, "$inputData='"), "'")
	b, e := base64.StdEncoding.DecodeString(data)
	if e != nil {
		return v, e
	}
	e = json.Unmarshal(b, &v)
	return v, e
}
func (h *windowsTestHost) run(ctx context.Context, name string, args ...string) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, a := range args {
		if a == "--version" {
			return []byte("v24.22.1"), nil
		}
		if a == "--eval" {
			return nil, nil
		}
	}
	in, e := decodeTaskInput(args)
	if e != nil {
		return nil, e
	}
	h.calls = append(h.calls, in.Op)
	if in.Op == h.fail {
		return []byte("credential-secret"), errors.New("credential-secret")
	}
	if h.conflict {
		h.task.Conflicts = []string{"vecnet-launcher-test"}
	} else {
		h.task.Conflicts = nil
	}
	switch in.Op {
	case "register":
		h.task = taskState{Exists: true, Safe: true, Enabled: true, State: 3, XML: "owned-test-xml", Definition: in.Definition}
	case "start":
		h.task.State = 4
		if h.started != nil {
			h.started(in.Definition)
		}
	case "stop":
		h.task.State = 3
	case "enable":
		h.task.Enabled = true
	}
	return json.Marshal(h.task)
}
func windowsFixture(t *testing.T) (Options, *windowsTestHost) {
	t.Helper()
	home, e := windowsHome(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	bin := filepath.Join(t.TempDir(), "vecnet.exe")
	f, e := platform.OpenFile(bin, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if e != nil {
		t.Fatal(e)
	}
	_, e = f.Write([]byte("test-cli-v1"))
	f.Close()
	if e != nil {
		t.Fatal(e)
	}
	h := &windowsTestHost{}
	return Options{Home: home, Binary: bin, Node: `C:\Program Files\nodejs\node.exe`, Version: "v1", Getenv: func(string) string { return "" }, Run: h.run}, h
}
func ensureWindowsTest(t *testing.T, o Options) Result {
	t.Helper()
	r, e := Ensure(context.Background(), o)
	if e != nil {
		t.Fatal(e)
	}
	return r
}
func TestWindowsPreviewHasNoWrites(t *testing.T) {
	o, h := windowsFixture(t)
	r, e := Preview(context.Background(), o)
	if e != nil {
		t.Fatal(e)
	}
	if !r.Changed || r.Unit != unitPath(o.Home) {
		t.Fatalf("preview result %+v", r)
	}
	entries, e := os.ReadDir(o.Home)
	if e != nil || len(entries) != 0 {
		t.Fatalf("preview wrote HOME %v %v", entries, e)
	}
	for _, op := range h.calls {
		if op != "inspect" {
			t.Fatalf("preview mutated scheduler %s", op)
		}
	}
}
func TestWindowsEnsureUpgradeNoopAndIntentPreserved(t *testing.T) {
	o, h := windowsFixture(t)
	intent := filepath.Join(o.Home, ".local/state/vecnet/codex/bindings.json")
	ledger := filepath.Join(o.Home, ".local/state/vecnet/codex/delivery.sqlite")
	if e := platform.MkdirAll(filepath.Dir(intent), 0700); e != nil {
		t.Fatal(e)
	}
	for _, p := range []string{intent, ledger} {
		f, e := platform.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if e != nil {
			t.Fatal(e)
		}
		f.Write([]byte("intent-sentinel"))
		f.Close()
	}
	r := ensureWindowsTest(t, o)
	if !r.Changed || !strings.HasSuffix(r.Unit, ".json") {
		t.Fatalf("result %+v", r)
	}
	for _, p := range []string{r.Release, r.Unit, filepath.Join(r.Release, "vecnet.exe"), filepath.Join(root(o.Home), manifestName)} {
		st, e := os.Stat(p)
		if e != nil {
			t.Fatal(e)
		}
		if e = platform.CheckPath(p, st.IsDir(), true); e != nil {
			t.Fatal(e)
		}
	}
	got, e := Read(o.Home)
	if e != nil || got.BinarySHA256 != r.BinarySHA256 {
		t.Fatalf("read %+v %v", got, e)
	}
	if ensureWindowsTest(t, o).Changed {
		t.Fatal("no-op changed installation")
	}
	o.Version = "v2"
	r2 := ensureWindowsTest(t, o)
	if r2.Release == r.Release || !r2.Changed {
		t.Fatal("no upgrade")
	}
	for _, p := range []string{intent, ledger} {
		b, e := os.ReadFile(p)
		if e != nil || string(b) != "intent-sentinel" {
			t.Fatal("intent/ledger changed")
		}
	}
	if n := strings.Count(strings.Join(h.calls, ","), "register"); n != 2 {
		t.Fatalf("task registrations %d", n)
	}
}
func TestWindowsAutomaticEnsureOnlyMovesToNewerRelease(t *testing.T) {
	o, h := windowsFixture(t)
	o.Version = "0.2.9"
	installed := ensureWindowsTest(t, o)
	o.Automatic = true
	for _, version := range []string{"0.2.3", "dev+0123456789abcdef"} {
		o.Version = version
		calls := len(h.calls)
		_, e := Ensure(context.Background(), o)
		var kept *KeptError
		if !errors.As(e, &kept) || kept.Installed.Release != installed.Release || !kept.Active {
			t.Fatalf("automatic call replaced 0.2.9 with %s: %v", version, e)
		}
		for _, op := range h.calls[calls:] {
			if op != "inspect" {
				t.Fatalf("refused call changed the scheduler: %s", op)
			}
		}
		if _, e := os.Lstat(filepath.Join(root(o.Home), pendingName)); !errors.Is(e, os.ErrNotExist) {
			t.Fatalf("refused call left an activation pending: %v", e)
		}
	}
	o.Version = "0.3.0"
	if r := ensureWindowsTest(t, o); !r.Changed || r.Version != "0.3.0" {
		t.Fatalf("newer release was not installed: %+v", r)
	}
}
func TestWindowsFailedActivationPendingAndRetry(t *testing.T) {
	o, h := windowsFixture(t)
	r := ensureWindowsTest(t, o)
	o.Version = "v2"
	h.fail = "start"
	if _, e := Ensure(context.Background(), o); e == nil || strings.Contains(e.Error(), "credential-secret") {
		t.Fatalf("failure not sanitized %v", e)
	}
	got, e := Read(o.Home)
	if !errors.Is(e, ErrPending) || got.Version != r.Version {
		t.Fatalf("failed upgrade applied %+v %v", got, e)
	}
	h.fail = ""
	if !ensureWindowsTest(t, o).Changed {
		t.Fatal("retry did not activate")
	}
}
func TestWindowsConflictsAndCustomTasksWriteNothing(t *testing.T) {
	for _, kind := range []string{"active-launcher", "unsafe-task", "custom-task", "query-failed"} {
		t.Run(kind, func(t *testing.T) {
			o, h := windowsFixture(t)
			switch kind {
			case "active-launcher":
				h.conflict = true
			case "unsafe-task":
				h.task.Exists = true
			case "custom-task":
				h.task.Exists = true
				h.task.Safe = true
				h.task.Definition = windowsTask{Schema: 1, Name: "custom"}
			case "query-failed":
				h.fail = "inspect"
			}
			if _, e := Ensure(context.Background(), o); e == nil {
				t.Fatal("conflict accepted")
			}
			entries, _ := os.ReadDir(o.Home)
			if len(entries) != 0 {
				t.Fatal("conflict wrote HOME")
			}
		})
	}
}

// A definition that another user can write is refused, and the refusal says which file it is.
func TestWindowsSharedTaskDefinitionIsNamed(t *testing.T) {
	o, _ := windowsFixture(t)
	ensureWindowsTest(t, o)
	p := unitPath(o.Home)
	everyone, e := windows.SecurityDescriptorFromString("D:P(A;;FA;;;WD)")
	if e != nil {
		t.Fatal(e)
	}
	acl, _, e := everyone.DACL()
	if e != nil {
		t.Fatal(e)
	}
	if e = windows.SetNamedSecurityInfo(p, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); e != nil {
		t.Fatal(e)
	}
	_, e = Ensure(context.Background(), o)
	if e == nil || !strings.Contains(e.Error(), p) || !strings.Contains(e.Error(), "vecnet repair") || !strings.Contains(e.Error(), "another Windows user") {
		t.Fatalf("the refusal must name %s, the reason and the next step: %v", p, e)
	}
}
func TestWindowsUpgradeRemovesTheStartOfTheOldRelease(t *testing.T) {
	o, h := windowsFixture(t)
	ensureWindowsTest(t, o)
	// As Node writes it: with the owner that Windows gives to the files of the
	// process, the group Administrators for an elevated one.
	ack := filepath.Join(root(o.Home), "delivery-active.json")
	if e := os.WriteFile(ack, []byte("{}"), 0600); e != nil {
		t.Fatal(e)
	}
	t.Logf("as private state: %v", platform.CheckPath(ack, false, true))
	o.Version = "v2"
	if r := ensureWindowsTest(t, o); !r.Changed || h.task.State != 4 {
		t.Fatalf("not upgraded: %+v, task state %d", r, h.task.State)
	}
	if _, e := os.Lstat(ack); !errors.Is(e, os.ErrNotExist) {
		t.Fatalf("the old start is still there: %v", e)
	}
}
func TestWindowsRepairBacksUpAndRestarts(t *testing.T) {
	o, h := windowsFixture(t)
	r := ensureWindowsTest(t, o)
	p := filepath.Join(r.Release, "connectors/launcher/package.json")
	if e := os.Remove(p); e != nil {
		t.Fatal(e)
	}
	before := strings.Count(strings.Join(h.calls, ","), "start")
	if !ensureWindowsTest(t, o).Changed {
		t.Fatal("repair not changed")
	}
	if strings.Count(strings.Join(h.calls, ","), "start") != before+1 {
		t.Fatal("repair did not restart")
	}
	backups, e := os.ReadDir(filepath.Join(root(o.Home), "repair-backups"))
	if e != nil || len(backups) != 1 {
		t.Fatalf("repair backup %v %v", backups, e)
	}
	if _, e = Read(o.Home); e != nil {
		t.Fatal(e)
	}
}

// windowsTestProcess starts a program that runs until end. Its process id is given to no
// other process during the test.
func windowsTestProcess(t *testing.T) (pid uint32, end func()) {
	t.Helper()
	sys, e := systemDirectory()
	if e != nil {
		t.Fatal(e)
	}
	c := exec.Command(filepath.Join(sys, "cmd.exe"), "/d", "/q")
	platform.Background(c)
	in, e := c.StdinPipe()
	if e != nil {
		t.Fatal(e)
	}
	if e = c.Start(); e != nil {
		t.Fatal(e)
	}
	end = sync.OnceFunc(func() { in.Close(); _ = c.Wait() })
	t.Cleanup(end)
	h, e := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(c.Process.Pid))
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { windows.CloseHandle(h) })
	return uint32(c.Process.Pid), end
}

// windowsTestAck writes the acknowledgement of a start by this process.
func windowsTestAck(t *testing.T, home, release string, pid uint32) {
	t.Helper()
	self, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	raw, e := json.Marshal(map[string]any{"schema": 1, "pid": pid, "release": release, "node": self})
	if e != nil {
		t.Fatal(e)
	}
	if e := os.WriteFile(filepath.Join(root(home), "delivery-active.json"), raw, 0600); e != nil {
		t.Fatal(e)
	}
}

// The process of an acknowledgement has gone only when that is certain.
func TestWindowsNodeEnded(t *testing.T) {
	self, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	ended, end := windowsTestProcess(t)
	end()
	other, _ := windowsTestProcess(t)
	soon, earlier := time.Now().Add(time.Second), time.Now().Add(-time.Hour)
	for name, tc := range map[string]struct {
		pid   uint32
		at    time.Time
		ended bool
	}{
		"a Node that runs":                     {uint32(os.Getpid()), soon, false},
		"one that runs, with a renamed file":   {other, soon, false},
		"one that has ended":                   {ended, soon, true},
		"no such process":                      {0x7ffffffc, soon, true},
		"another program that got the id":      {other, earlier, true},
		"no process id in the acknowledgement": {0, soon, false},
	} {
		if got := NodeEnded(tc.pid, self, tc.at); got != tc.ended {
			t.Errorf("%s: ended %t", name, got)
		}
	}
}

// The script of the task goes on while delivery is down, so the state of the task alone
// says that delivery runs. Every repair has to start it, and to say when it ends again.
func TestWindowsRepairOfDeliveryThatKeepsEnding(t *testing.T) {
	ended, end := windowsTestProcess(t)
	end()
	o, h := windowsFixture(t)
	h.task.EnginePID = uint32(os.Getpid())
	h.started = func(d windowsTask) {
		h.task.EnginePID = uint32(os.Getpid())
		windowsTestAck(t, o.Home, d.Directory, uint32(os.Getpid()))
	}
	ensureWindowsTest(t, o)
	quiet := func() {
		t.Helper()
		h.calls = nil
		if r, e := Preview(t.Context(), o); e != nil || r.Changed {
			t.Errorf("the preview for delivery that runs: %+v %v", r, e)
		}
		if ensureWindowsTest(t, o).Changed || strings.Contains(strings.Join(h.calls, ","), "st") {
			t.Errorf("a repair of delivery that runs: calls %v", h.calls)
		}
	}
	quiet()
	works := h.started
	h.started = func(d windowsTask) { windowsTestAck(t, o.Home, d.Directory, ended) }
	h.started(h.task.Definition)
	if r, e := Preview(t.Context(), o); e != nil || !r.Changed {
		t.Errorf("the preview: %+v %v", r, e)
	}
	older := o
	older.Version, older.Automatic = "v0", true
	var kept *KeptError
	if _, e := Ensure(t.Context(), older); !errors.As(e, &kept) || kept.Active {
		t.Errorf("an automatic repair by another version: %v, active: %t", e, kept != nil && kept.Active)
	}
	// The scheduler script also refuses when delivery ends before it has looked.
	for _, h.fail = range []string{"", "verify"} {
		h.calls = nil
		if _, e := Ensure(t.Context(), o); e == nil || !strings.Contains(e.Error(), "ended with an error right after its start; its task goes on") {
			t.Errorf("a repair: %v", e)
		}
		if calls := strings.Join(h.calls, ","); !strings.Contains(calls, "stop,") || !strings.Contains(calls, "start,") {
			t.Errorf("a repair did not start delivery: %s", calls)
		}
	}
	h.started, h.fail = works, ""
	if !ensureWindowsTest(t, o).Changed {
		t.Error("delivery was not started once it works again")
	}
	quiet()
}

// A start that is under way must not be interrupted, and neither delivery about which
// nothing is known.
func TestWindowsRepairLeavesAStartingTaskAlone(t *testing.T) {
	o, h := windowsFixture(t)
	r := ensureWindowsTest(t, o)
	ended, end := windowsTestProcess(t)
	end()
	ack := filepath.Join(root(o.Home), "delivery-active.json")
	for name, prepare := range map[string]func(){
		"no acknowledgement": func() { _ = os.Remove(ack) },
		"of an earlier logon": func() {
			windowsTestAck(t, o.Home, r.Release, ended)
			_ = os.Chtimes(ack, time.Time{}, time.Now().Add(-240*time.Hour))
		},
		"of another release":  func() { windowsTestAck(t, o.Home, filepath.Join(root(o.Home), "other"), ended) },
		"not a whole file":    func() { _ = os.WriteFile(ack, []byte(`{"schema":1,`), 0600) },
		"no id of the script": func() { windowsTestAck(t, o.Home, r.Release, ended); h.task.EnginePID = 0 },
		"no process id in it": func() { windowsTestAck(t, o.Home, r.Release, 0) },
	} {
		h.task.EnginePID, h.calls = uint32(os.Getpid()), nil
		prepare()
		if ensureWindowsTest(t, o).Changed || strings.Contains(strings.Join(h.calls, ","), "st") {
			t.Errorf("%s: calls %v", name, h.calls)
		}
	}
}

// PowerShell says nothing when it is stopped, so the refusal has to say that it was slow.
func TestWindowsTaskSchedulerWithoutAnAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		o := Options{Home: t.TempDir(), Run: func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
			<-ctx.Done()
			return nil, errors.New("exit status 1")
		}}
		if _, e := taskCommand(t.Context(), o, "register", windowsTask{}, ""); e == nil || !strings.Contains(e.Error(), "register had no answer after 20 s") {
			t.Error(e)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		if _, e := taskCommand(ctx, o, "stop", windowsTask{}, ""); e == nil || !strings.Contains(e.Error(), "ran out of time, the last 3.0 s of it in Task Scheduler stop") {
			t.Error(e)
		}
		o.Run = func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("exit status 1") }
		if _, e := taskCommand(t.Context(), o, "register", windowsTask{}, ""); e == nil || !strings.Contains(e.Error(), "register failed") {
			t.Error(e)
		}
	})
}
func TestWindowsReenableDoesNotRestart(t *testing.T) {
	o, h := windowsFixture(t)
	ensureWindowsTest(t, o)
	h.task.Enabled = false
	before := strings.Count(strings.Join(h.calls, ","), "start")
	r := ensureWindowsTest(t, o)
	if !r.Changed || !h.task.Enabled || strings.Count(strings.Join(h.calls, ","), "start") != before {
		t.Fatal("enabling a running task unnecessarily restarted")
	}
}
func TestWindowsConcurrentEnsureSerializesActivation(t *testing.T) {
	o, h := windowsFixture(t)
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() { defer wg.Done(); _, e := Ensure(context.Background(), o); errs <- e }()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			t.Fatal(e)
		}
	}
	if strings.Count(strings.Join(h.calls, ","), "start") != 1 {
		t.Fatal("concurrent installers started duplicate tasks")
	}
}
func TestWindowsCanceledInstallWritesNothing(t *testing.T) {
	o, _ := windowsFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, e := Ensure(ctx, o); !errors.Is(e, context.Canceled) {
		t.Fatalf("canceled install: %v", e)
	}
	entries, _ := os.ReadDir(o.Home)
	if len(entries) != 0 {
		t.Fatal("canceled installation wrote HOME")
	}
}
func TestWindowsManifestDuplicateKeysRefused(t *testing.T) {
	o, _ := windowsFixture(t)
	ensureWindowsTest(t, o)
	path := filepath.Join(root(o.Home), manifestName)
	b, e := readPrivate(path, 64<<10)
	if e != nil {
		t.Fatal(e)
	}
	b = append([]byte(`{"schema":1,`), b[1:]...)
	if e = atomicWrite(path, b, 0600); e != nil {
		t.Fatal(e)
	}
	if _, e = Read(o.Home); e == nil {
		t.Fatal("duplicate manifest keys accepted")
	}
}
func TestWindowsUnknownReleaseFailsBeforePending(t *testing.T) {
	o, _ := windowsFixture(t)
	binary, e := os.ReadFile(o.Binary)
	if e != nil {
		t.Fatal(e)
	}
	files, e := distribution(binary)
	if e != nil {
		t.Fatal(e)
	}
	release := filepath.Join(root(o.Home), releaseDigest(o.Version, files))
	if e = platform.MkdirAll(release, 0700); e != nil {
		t.Fatal(e)
	}
	if _, e = Preview(context.Background(), o); e == nil {
		t.Fatal("preview accepted unknown damaged release")
	}
	if _, e = Ensure(context.Background(), o); e == nil {
		t.Fatal("unknown damaged release adopted")
	}
	if Installed(o.Home) {
		t.Fatal("unrecognized release authorized pending repair")
	}
}

// Windows PowerShell can take half a minute to search all modules for a command, so a
// script may only use what is built in or comes from the modules that it imports.
func TestWindowsScriptsImportTheirCommands(t *testing.T) {
	ps := windowsTestPowerShell(t)
	check, e := os.ReadFile(filepath.Join("testdata", "powershell-commands.ps1"))
	if e != nil {
		t.Fatal(e)
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	for name, tc := range map[string]struct{ script, want string }{
		"the task script":             {taskScript, ""},
		"the script of the task":      {windowsHost, ""},
		"no import":                   {"$PSModuleAutoLoadingPreference='None';Get-Date", "Get-Date"},
		"a command of another one":    {PowerShellStart("Microsoft.PowerShell.Utility") + "Join-Path a b;Get-Date", "Join-Path"},
		"a command before its import": {"Get-Date;" + PowerShellStart("Microsoft.PowerShell.Utility"), "Get-Date"},
		"an import by name":           {PowerShellStart("Microsoft.PowerShell.Utility") + "Import-Module CimCmdlets", "not by its path: Import-Module CimCmdlets"},
		"the search is on":            {strings.Replace(PowerShellStart("Microsoft.PowerShell.Utility"), "None", "All", 1), "searches for commands"},
	} {
		wg.Go(func() {
			c := exec.CommandContext(t.Context(), ps, "-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-WindowStyle", "Hidden", "-EncodedCommand", encodePowerShell(string(check)))
			platform.Background(c)
			var errs strings.Builder
			c.Stdin, c.Stderr = strings.NewReader(tc.script), &errs
			if b, e := c.Output(); e != nil || strings.TrimSpace(string(b)) != tc.want {
				t.Errorf("%s: %q, want %q: %v %s", name, b, tc.want, e, &errs)
			}
		})
	}
}

// windowsTestPowerShell returns the path of a PowerShell that runs.
func windowsTestPowerShell(t *testing.T) string {
	t.Helper()
	ps, e := powershellPath()
	if e != nil {
		t.Fatal(e)
	}
	probe := exec.CommandContext(t.Context(), ps, "-NoLogo", "-NoProfile", "-NonInteractive", "-EncodedCommand", encodePowerShell("[Console]::Out.Write(6*7)"))
	platform.Background(probe)
	if b, e := probe.Output(); e != nil || string(b) != "42" {
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			t.Fatalf("PowerShell does not run: %v %q", e, b)
		}
		t.Skipf("no PowerShell here: %v %q", e, b)
	}
	return ps
}

// windowsTestScript prepares the script of the delivery task and the task, with the
// given module in place of the one that starts delivery. The script names its
// waits, which last a hundredth, and takes a run that leaves the file long for a long
// one. runs reads what the module noted.
func windowsTestScript(t *testing.T, module string) (d windowsTask, home string, runs func() []windowsTestRun) {
	t.Helper()
	windowsTestPowerShell(t)
	node, e := exec.LookPath("node.exe")
	if e != nil {
		t.Fatal(e)
	}
	if home, e = windowsHome(t.TempDir()); e != nil {
		t.Fatal(e)
	}
	release := filepath.Join(root(home), strings.Repeat("c", 64))
	if e = platform.MkdirAll(release, 0700); e != nil {
		t.Fatal(e)
	}
	script := windowsHost
	for _, change := range [][2]string{{"Start-Sleep -Seconds $wait", "[Console]::Out.WriteLine('waits '+$wait);Start-Sleep -Milliseconds (10*$wait)"}, {".TotalMinutes -ge 10", ".TotalMinutes -ge 0 -and (Test-Path -LiteralPath '" + filepath.Join(release, "long") + "')"}} {
		if strings.Count(script, change[0]) != 1 {
			t.Fatalf("the script does not have %q once", change[0])
		}
		script = strings.Replace(script, change[0], change[1], 1)
	}
	for name, text := range map[string]string{"windows-host.ps1": script, "windows-delivery.mjs": windowsTestModule + module} {
		if e = atomicWrite(filepath.Join(release, name), []byte(text), 0600); e != nil {
			t.Fatal(e)
		}
	}
	raw, e := windowsDefinition(home, node, release)
	if e != nil {
		t.Fatal(e)
	}
	if e = json.Unmarshal(raw, &d); e != nil {
		t.Fatal(e)
	}
	return d, home, func() (runs []windowsTestRun) {
		t.Helper()
		log, _ := os.ReadFile(filepath.Join(release, "runs.txt"))
		for line := range strings.Lines(string(log)) {
			var run windowsTestRun
			if e := json.Unmarshal([]byte(line), &run); e != nil {
				t.Fatal(e)
			}
			wr, e := windowsRoot()
			if e != nil {
				t.Fatal(e)
			}
			if want := []string{filepath.Join(release, "windows-delivery.mjs"), home, wr}; !slices.EqualFunc(run.Args, want, strings.EqualFold) || !strings.EqualFold(run.Cwd, release) || run.Profile != "" || run.Home != home {
				t.Fatalf("started with %+v, want the arguments %q", run, want)
			}
			runs = append(runs, run)
		}
		return runs
	}
}

// runWindowsTestScript runs the script as the task does.
func runWindowsTestScript(t *testing.T, module string) (code int, runs []windowsTestRun, waits []string, errs string) {
	t.Helper()
	d, _, noted := windowsTestScript(t, module)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, d.Command)
	c.SysProcAttr = &syscall.SysProcAttr{CmdLine: windowsQuote(d.Command) + " " + d.Arguments, HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	c.Env = append(os.Environ(), "VECNET_PROFILE=of the shell")
	c.WaitDelay = time.Second
	var said strings.Builder
	c.Stderr = &said // Windows PowerShell writes its progress there as XML
	output, _ := c.Output()
	return c.ProcessState.ExitCode(), noted(), strings.Fields(strings.ReplaceAll(string(output), "waits", "")), said.String()
}

type windowsTestRun struct {
	Child              int
	Left               *bool
	Began, Ended       int64
	Args               []string
	Cwd, Home, Profile string
}

// note acknowledges the start and notes the run. end does that too, unless it is told
// not to acknowledge, and exits with the code.
const windowsTestModule = `import{appendFileSync,readFileSync,writeFileSync}from'node:fs';import{spawn}from'node:child_process';import{join,dirname}from'node:path';import{fileURLToPath}from'node:url';
const release=dirname(fileURLToPath(import.meta.url)),log=join(release,'runs.txt'),began=Date.now();
let runs=[];try{runs=readFileSync(log,'utf8').trim().split('\n').map(line=>JSON.parse(line));}catch{}
const run=runs.length+1;let left=null,child=0;
const note=()=>{writeFileSync(join(dirname(release),'delivery-active.json'),JSON.stringify({schema:1,pid:process.pid,release,node:process.execPath}));write();};
const end=(code,ack=true)=>{ack?note():write();process.exit(code);};
const write=()=>appendFileSync(log,JSON.stringify({child,left,began,ended:Date.now(),args:process.argv.slice(1),cwd:process.cwd(),home:process.env.HOME,profile:process.env.VECNET_PROFILE??''})+'\n');
`

// The task runs this script once, so the script has to start delivery again that ended
// with an error. Nothing of a run may be left when the next one starts.
func TestWindowsHostStartsEndedDeliveryAgain(t *testing.T) {
	code, runs, waits, errs := runWindowsTestScript(t, `if(run===1)child=spawn(process.execPath,['-e','setInterval(()=>{},1000)'],{detached:true,stdio:'ignore'}).pid;
if(run===2)try{process.kill(runs[0].child,0);left=true;}catch{left=false;}
setTimeout(()=>{if(run===4)writeFileSync(join(release,'long'),'');end([1,3,1,1,0][run-1]);},100);
`)
	if code != 0 || len(runs) != 5 {
		t.Fatalf("exit %d after %d runs, want 5, of which the last ends in order: %s", code, len(runs), errs)
	}
	if runs[1].Left == nil || *runs[1].Left {
		t.Error("a process of the first run was still there in the second one")
	}
	// The fourth run was a long one.
	if !slices.Equal(waits, []string{"10", "20", "40", "10"}) {
		t.Errorf("waited %q", waits)
	}
	if waited := runs[3].Began - runs[2].Ended; waited < 380 {
		t.Errorf("the third wait lasted %d ms, want 400", waited)
	}
}

// An upgrade checks its start, and has to see at once that a release does not start.
func TestWindowsHostEndsWithDeliveryThatDoesNotStart(t *testing.T) {
	if code, runs, _, errs := runWindowsTestScript(t, "end(7,false);"); code != 7 || len(runs) != 1 {
		t.Fatalf("exit %d after %d runs: %s", code, len(runs), errs)
	}
}

// Another program can have the file of the last start open while delivery replaces it:
// vecnet that checks the start, or a virus scanner.
func TestWindowsDeliveryStartWhileItsFileIsOpen(t *testing.T) {
	node, e := exec.LookPath("node.exe")
	if e != nil {
		t.Fatal(e)
	}
	wr, e := windowsRoot()
	if e != nil {
		t.Fatal(e)
	}
	for name, tc := range map[string]struct {
		held   time.Duration
		starts bool
	}{"for a moment": {600 * time.Millisecond, true}, "for good": {time.Minute, false}} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			release, ack := filepath.Join(root(home), strings.Repeat("d", 64)), filepath.Join(root(home), "delivery-active.json")
			for path, text := range map[string]string{filepath.Join(release, "windows-delivery.mjs"): windowsBootstrap, filepath.Join(release, "connectors", "launcher", "src", "codex", "delivery-main.ts"): "", ack: ""} {
				if e := platform.MkdirAll(filepath.Dir(path), 0700); e != nil {
					t.Fatal(e)
				}
				if e := os.WriteFile(path, []byte(text), 0600); e != nil {
					t.Fatal(e)
				}
			}
			path, e := windows.UTF16PtrFromString(ack)
			if e != nil {
				t.Fatal(e)
			}
			handle, e := windows.CreateFile(path, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
			if e != nil {
				t.Fatal(e)
			}
			let := sync.OnceFunc(func() { windows.CloseHandle(handle) })
			defer let()
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			c := exec.CommandContext(ctx, node, "--disable-warning=ExperimentalWarning", "--experimental-strip-types", filepath.Join(release, "windows-delivery.mjs"), home, wr)
			c.Dir = release
			began := time.Now()
			defer time.AfterFunc(tc.held, let).Stop()
			out, e := c.CombinedOutput()
			raw, readErr := os.ReadFile(ack)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if (e == nil) != tc.starts || (len(raw) > 0) != tc.starts {
				t.Fatalf("after %s: %v, acknowledgement %q: %s", time.Since(began), e, raw, out)
			}
		})
	}
}

// Only a real Task Scheduler shows that its task goes on between two runs. CI allows
// 50 s for all tests of a process, so the script waits a tenth of a second and not ten,
// and this gives up after 18, or earlier when the tests before it have used the time.
func TestWindowsScheduledTaskStartsDeliveryAgain(t *testing.T) {
	if os.Getenv("GITHUB_ACTIONS") != "true" && os.Getenv("VECNET_TEST_NATIVE_SCHEDULER") != "1" {
		t.Skip("set VECNET_TEST_NATIVE_SCHEDULER=1 to register a task of this user for a moment")
	}
	d, home, runs := windowsTestScript(t, `if(run===1)setTimeout(()=>end(1),300);else{note();setInterval(()=>{},1000);}`)
	d.Name = "vecnet-test-" + strings.TrimPrefix(d.Name, "vecnet-codex-delivery-")
	o := Options{Home: home, Getenv: os.Getenv}
	native := windowsRunner(o)
	said := ""
	o.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		b, e := native(ctx, name, args...)
		if e != nil {
			said = fmt.Sprintf("%v: %s", e, b)
		}
		return b, e
	}
	began, limit := time.Now(), 18*time.Second
	last := began.Add(30 * time.Second)
	if end, ok := t.Deadline(); ok && end.Add(-10*time.Second).Before(last) { // which the cleanup needs
		last = end.Add(-10 * time.Second)
		limit = min(limit, last.Sub(began)-6*time.Second)
	}
	ctx, cancel := context.WithDeadline(t.Context(), last)
	defer cancel()
	// ask runs a small script about the folder $f of the scheduler.
	ask := func(script string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		b, e := native(ctx, d.Command, "-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-WindowStyle", "Hidden", "-EncodedCommand", encodePowerShell("$ProgressPreference='SilentlyContinue';"+PowerShellStart("Microsoft.PowerShell.Utility")+`$s=New-Object -ComObject Schedule.Service;$s.Connect();$f=$s.GetFolder('\');`+script))
		return string(b), e
	}
	t.Cleanup(func() {
		if b, e := ask(`foreach($t in @($f.GetTasks(1)|Where-Object {$_.Name -eq '` + d.Name + `'})){$t.Stop(0);$f.DeleteTask($t.Name,0)}`); e != nil {
			t.Errorf("the task %s may still be there: %v %s", d.Name, e, b)
		}
	})
	state, e := taskCommand(ctx, o, "register", d, "")
	if e != nil {
		for _, refusal := range []string{"0x80070005", "E_ACCESSDENIED", "Access is denied"} {
			if strings.Contains(said, refusal) {
				t.Skipf("this user may not register a task: %s", said)
			}
		}
		t.Fatalf("%v: %s", e, said)
	}
	if state, e = taskCommand(ctx, o, "start", d, state.XML); e != nil {
		if strings.Contains(said, "0x80041320") || strings.Contains(said, "0x800704DD") {
			t.Skipf("this user has no session in which a task can run: %s", said)
		}
		t.Fatalf("%v: %s", e, said)
	}
	t.Logf("registered and started after %s", time.Since(began).Round(time.Millisecond))
	for len(runs()) < 2 {
		if time.Since(began) < limit {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		asked := time.Now()
		result, e := ask(`[Console]::Out.Write($f.GetTask('` + d.Name + `').LastTaskResult)`)
		took := time.Since(asked)
		switch {
		case e == nil && result == "267011": // SCHED_S_TASK_HAS_NOT_RUN
			t.Skip("the scheduler does not run a task of this user, who may have no interactive session")
		case e == nil && result == "267009" && (took > 4*time.Second || limit < 12*time.Second): // SCHED_S_TASK_RUNNING
			t.Skipf("this machine is too slow now: a small script took %s, and after %s the one of the task still runs, with %d starts of delivery", took, time.Since(began), len(runs()))
		}
		t.Fatalf("%d runs; the last result of the task is %s %v, which took %s to ask; %s", len(runs()), result, e, took, said)
	}
	t.Logf("the second run after %s", time.Since(began).Round(time.Millisecond))
	if e = verifyWindowsActivation(ctx, o, d); e != nil {
		t.Fatalf("the second run is not one of the task: %v %s", e, said)
	}
	if state, e = inspectTask(ctx, o, d); e != nil || state.State != 4 || state.EnginePID == 0 || state.Waiting {
		t.Fatalf("after the second start: %+v %v %s", state, e, said)
	}
	if _, e = taskCommand(ctx, o, "stop", d, state.XML); e != nil {
		t.Fatalf("%v: %s", e, said)
	}
	if _, e = waitTask(ctx, o, d, false); e != nil {
		t.Fatal(e)
	}
	time.Sleep(time.Second) // longer than the script waits
	if n := len(runs()); n != 2 {
		t.Fatalf("%d runs after the stop, want 2", n)
	}
}
func TestWindowsNativeSchedulerBoundary(t *testing.T) {
	if os.Getenv("VECNET_TEST_NATIVE_SCHEDULER") != "1" {
		t.Skip("set VECNET_TEST_NATIVE_SCHEDULER=1 for disposable per-user task acceptance")
	}
	node, e := exec.LookPath("node.exe")
	if e != nil {
		t.Fatal(e)
	}
	home := t.TempDir()
	release := filepath.Join(root(home), strings.Repeat("b", 64))
	if e = platform.MkdirAll(release, 0700); e != nil {
		t.Fatal(e)
	}
	host := []byte(windowsHost)
	// This process intentionally has no delivery authority. The native boundary
	// test verifies scheduler identity, startup, job containment and bounded stop.
	script := []byte(`import{writeFileSync}from'node:fs';import{join,dirname}from'node:path';import{fileURLToPath}from'node:url';const release=dirname(fileURLToPath(import.meta.url));writeFileSync(join(dirname(release),'delivery-active.json'),JSON.stringify({schema:1,pid:process.pid,release,node:process.execPath}));setInterval(()=>{},1000);`)
	for p, b := range map[string][]byte{"windows-host.ps1": host, "windows-delivery.mjs": script} {
		if e = atomicWrite(filepath.Join(release, p), b, 0600); e != nil {
			t.Fatal(e)
		}
	}
	raw, e := windowsDefinition(home, node, release)
	if e != nil {
		t.Fatal(e)
	}
	var d windowsTask
	json.Unmarshal(raw, &d)
	o := Options{Home: home, Node: node, Getenv: os.Getenv}
	native := windowsRunner(o)
	o.Run = func(ctx context.Context, n string, a ...string) ([]byte, error) {
		b, e := native(ctx, n, a...)
		if e != nil {
			t.Logf("native process failed: %v\n%s", e, b)
		}
		return b, e
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	state, e := inspectTask(ctx, o, d)
	if e != nil {
		t.Fatal(e)
	}
	if state.Exists {
		t.Fatal("disposable HOME unexpectedly has a task")
	}
	// Cleanup is exactly this randomized-HOME-derived task, never a wildcard.
	t.Cleanup(func() {
		ps, _ := powershellPath()
		script := `$s=New-Object -ComObject Schedule.Service;$s.Connect();$f=$s.GetFolder('\');$t=$f.GetTask('` + d.Name + `');$t.Stop(0);$f.DeleteTask('` + d.Name + `',0)`
		b, e := native(context.Background(), ps, "-NoLogo", "-NoProfile", "-NonInteractive", "-WindowStyle", "Hidden", "-EncodedCommand", encodePowerShell(script))
		if e != nil {
			t.Errorf("disposable task cleanup %v %s", e, b)
		}
	})
	state, e = taskCommand(ctx, o, "register", d, "")
	if e != nil {
		t.Fatalf("register: %v state %+v", e, state)
	}
	state, e = taskCommand(ctx, o, "start", d, state.XML)
	if e != nil {
		t.Fatal(e)
	}
	state, e = waitTask(ctx, o, d, true)
	if e != nil {
		t.Fatal(e)
	}
	if e = verifyWindowsActivation(ctx, o, d); e != nil {
		t.Fatal(e)
	}
	ack, e := readPrivate(filepath.Join(root(home), "delivery-active.json"), 64<<10)
	if e != nil {
		t.Fatal(e)
	}
	var v struct {
		PID int `json:"pid"`
	}
	json.Unmarshal(ack, &v)
	state, e = taskCommand(ctx, o, "stop", d, state.XML)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = waitTask(ctx, o, d, false); e != nil {
		t.Fatal(e)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		handle, e := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(v.PID))
		if e != nil {
			break
		}
		status, e := windows.WaitForSingleObject(handle, 0)
		windows.CloseHandle(handle)
		if e != nil || status == windows.WAIT_OBJECT_0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("scheduler stop left delivery child alive")
		}
		time.Sleep(100 * time.Millisecond)
	}
	// Same-version repair operates while only HOME/root ancestors are pinned,
	// never the release directory that must move atomically into recovery backup.
	unpin, e := pinRuntimePath(home, root(home))
	if e != nil {
		t.Fatal(e)
	}
	defer unpin()
	if e = os.Remove(filepath.Join(release, "windows-delivery.mjs")); e != nil {
		t.Fatal(e)
	}
	intentRecorded := false
	repaired, e := stage(ctx, home, release, map[string][]byte{"windows-host.ps1": host, "windows-delivery.mjs": script}, true, func() error {
		intentRecorded = true
		return atomicWrite(filepath.Join(root(home), pendingName), []byte("native-repair-intent"), 0600)
	})
	if e != nil || !repaired || !intentRecorded {
		t.Fatalf("native same-version repair: repaired=%v pending=%v err=%v", repaired, intentRecorded, e)
	}
	if e = verifyRelease(ctx, release, map[string][]byte{"windows-host.ps1": host, "windows-delivery.mjs": script}); e != nil {
		t.Fatal(e)
	}
	backups, e := os.ReadDir(filepath.Join(root(home), "repair-backups"))
	if e != nil || len(backups) != 1 {
		t.Fatalf("native repair backup %v %v", backups, e)
	}
}

// The first probe must not run before both the executable and all ancestors are
// trusted, and their handles must remain pinned throughout execution.
func TestWindowsRuntimeExecutablePinning(t *testing.T) {
	for _, kind := range []string{"safe", "file", "parent", "ancestor", "hardlink"} {
		t.Run(kind, func(t *testing.T) {
			base := filepath.Join(t.TempDir(), "software")
			dir := filepath.Join(base, "bin")
			if e := platform.MkdirAll(dir, 0700); e != nil {
				t.Fatal(e)
			}
			path := filepath.Join(dir, "node.exe")
			f, e := platform.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
			if e != nil {
				t.Fatal(e)
			}
			_, e = f.WriteString("never execute")
			f.Close()
			if e != nil {
				t.Fatal(e)
			}
			target := ""
			switch kind {
			case "file":
				target = path
			case "parent":
				target = dir
			case "ancestor":
				target = base
			case "hardlink":
				if e = os.Link(path, path+".link"); e != nil {
					t.Fatal(e)
				}
			}
			if target != "" {
				sd, e := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;WD)")
				if e != nil {
					t.Fatal(e)
				}
				acl, _, e := sd.DACL()
				if e != nil {
					t.Fatal(e)
				}
				if e = windows.SetNamedSecurityInfo(target, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); e != nil {
					t.Fatal(e)
				}
			}
			release, e := pinWindowsExecutable(path)
			if kind != "safe" {
				if e == nil {
					release()
					t.Fatal("unsafe executable namespace accepted")
				}
				return
			}
			if e != nil {
				t.Fatal(e)
			}
			defer release()
			if writable, e := os.OpenFile(path, os.O_WRONLY, 0); e == nil {
				writable.Close()
				t.Fatal("pinned executable is writable")
			}
			if e := os.Rename(path, path+".moved"); e == nil {
				t.Fatal("pinned executable was replaced")
			}
			if e := os.Rename(base, base+".moved"); e == nil {
				t.Fatal("pinned ancestor was replaced")
			}
		})
	}
}

func TestWindowsRuntimeRefusesUnsafeNodeBeforeAnyProbe(t *testing.T) {
	o, _ := windowsFixture(t)
	dir := filepath.Join(t.TempDir(), "node-parent")
	if e := platform.MkdirAll(dir, 0700); e != nil {
		t.Fatal(e)
	}
	o.Node = filepath.Join(dir, "node.exe")
	f, e := platform.OpenFile(o.Node, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if e != nil {
		t.Fatal(e)
	}
	f.WriteString("never execute")
	f.Close()
	sd, e := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;WD)")
	if e != nil {
		t.Fatal(e)
	}
	acl, _, e := sd.DACL()
	if e != nil {
		t.Fatal(e)
	}
	if e = windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); e != nil {
		t.Fatal(e)
	}
	o.Run = nil
	if _, e = Ensure(context.Background(), o); e == nil || !strings.Contains(e.Error(), "unsafe Node executable") {
		t.Fatalf("unsafe namespace reached probe: %v", e)
	}
	entries, e := os.ReadDir(o.Home)
	if e != nil || len(entries) != 0 {
		t.Fatalf("unsafe Node wrote HOME: %v %v", entries, e)
	}
}

func TestWindowsRuntimePinsInstalledNode(t *testing.T) {
	source, e := exec.LookPath("node.exe")
	if e != nil {
		t.Fatal(e)
	}
	// A toolcache is not a trusted service namespace merely because Node runs
	// from it. Preserve its actual bytes in an explicitly owned private fixture.
	dir := filepath.Join(t.TempDir(), "private node")
	if e = platform.MkdirAll(dir, 0700); e != nil {
		t.Fatal(e)
	}
	raw, e := os.ReadFile(source)
	if e != nil {
		t.Fatal(e)
	}
	node := filepath.Join(dir, "node.exe")
	f, e := platform.OpenFile(node, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0700)
	if e != nil {
		t.Fatal(e)
	}
	_, e = f.Write(raw)
	closeErr := f.Close()
	if e != nil || closeErr != nil {
		t.Fatalf("copy Node: write=%v close=%v", e, closeErr)
	}
	copy, e := os.ReadFile(node)
	if e != nil || sum(copy) != sum(raw) {
		t.Fatalf("Node copy differs: %v", e)
	}
	if e = platform.CheckPath(node, false, true); e != nil {
		t.Fatal(e)
	}
	release, e := pinWindowsExecutable(node)
	if e != nil {
		t.Fatal(e)
	}
	defer release()
	o := Options{Home: t.TempDir(), Node: node, Getenv: os.Getenv}
	o.Run = windowsRunner(o)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if e = nodeCapabilities(ctx, o); e != nil {
		t.Fatal(e)
	}
}

// A delete-capable handle models the interval in pending.json replacement or
// removal during commit. Private reads deliberately do not share delete access;
// preflight must therefore be outside this interval, not retried within it.
func TestWindowsPendingReadConflictsWithCommitHandle(t *testing.T) {
	o, _ := windowsFixture(t)
	ensureWindowsTest(t, o)
	m, e := readManifest(o.Home, manifestName)
	if e != nil {
		t.Fatal(e)
	}
	if e = writeManifest(o.Home, pendingName, m); e != nil {
		t.Fatal(e)
	}
	path := filepath.Join(root(o.Home), pendingName)
	name, e := windows.UTF16PtrFromString(path)
	if e != nil {
		t.Fatal(e)
	}
	h, e := windows.CreateFile(name, windows.DELETE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if e != nil {
		t.Fatal(e)
	}
	defer windows.CloseHandle(h)
	if _, e = optionalManifest(o.Home, pendingName); !errors.Is(e, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("pending read during commit window: %v", e)
	}
}

// windowsUpgradeFixture is windowsFixture with a small release, for tests of
// several upgrades.
func windowsUpgradeFixture(t *testing.T) (Options, *windowsTestHost) {
	t.Helper()
	StageFewAssets(t)
	return windowsFixture(t)
}

// changeWindowsTemplate makes the running build generate a different task, as a
// later release may, until the test ends.
func changeWindowsTemplate(t *testing.T) {
	t.Helper()
	before := windowsDefinition
	windowsDefinition = func(home, node, release string) ([]byte, error) {
		b, e := before(home, node, release)
		changed := strings.Replace(string(b), `\"-NoLogo\" `, "", 1)
		if e == nil && changed == string(b) {
			e = errors.New("the test did not change the template")
		}
		return []byte(changed), e
	}
	t.Cleanup(func() { windowsDefinition = before })
}
func TestWindowsUpgradeAcrossTemplateChange(t *testing.T) {
	o, h := windowsUpgradeFixture(t)
	old := ensureWindowsTest(t, o)
	changeWindowsTemplate(t)
	if r, e := Read(o.Home); e != nil || r.Version != "v1" {
		t.Fatalf("installation of an earlier template is unreadable: %+v %v", r, e)
	}
	o.Version = "v2"
	h.fail = "start"
	if _, e := Ensure(context.Background(), o); e == nil || !strings.Contains(e.Error(), "start") {
		t.Fatalf("upgrade stopped before activation: %v", e)
	}
	h.fail = ""
	r := ensureWindowsTest(t, o)
	if !r.Changed || r.Release == old.Release || strings.Contains(h.task.Definition.Arguments, "-NoLogo") {
		t.Fatalf("upgrade kept the earlier task: %+v %+v", r, h.task.Definition)
	}
	if ensureWindowsTest(t, o).Changed {
		t.Fatal("repeat changed the installation")
	}
}

// One failed registration leaves the definition file ahead of the task, and the
// file can be missing. Both recover, but an edited task is still refused.
func TestWindowsTaskRecognition(t *testing.T) {
	o, h := windowsUpgradeFixture(t)
	ensureWindowsTest(t, o)
	o.Version = "v2"
	h.fail = "register"
	if _, e := Ensure(context.Background(), o); e == nil {
		t.Fatal("failed registration accepted")
	}
	h.fail = ""
	r := ensureWindowsTest(t, o)
	if e := os.Remove(r.Unit); e != nil {
		t.Fatal(e)
	}
	if !ensureWindowsTest(t, o).Changed {
		t.Fatal("missing definition was not restored")
	}
	definition, e := windowsReadUnit(o.Home)
	if e != nil {
		t.Fatal(e)
	}
	if e := atomicWrite(r.Unit, nil, 0600); e != nil {
		t.Fatal(e)
	}
	if _, e := Ensure(context.Background(), o); e == nil || !strings.Contains(e.Error(), r.Unit) || !strings.Contains(e.Error(), "`vecnet repair`") {
		t.Fatalf("refusal does not name the empty definition: %v", e)
	}
	if e := atomicWrite(r.Unit, definition, 0600); e != nil {
		t.Fatal(e)
	}
	h.task.Definition.Arguments += " -Edited"
	calls := len(h.calls)
	_, e = Ensure(context.Background(), o)
	if e == nil || !strings.Contains(e.Error(), h.task.Definition.Name) || !strings.Contains(e.Error(), r.Unit) {
		t.Fatalf("refusal does not name the task and its definition: %v", e)
	}
	for _, op := range h.calls[calls:] {
		if op != "inspect" {
			t.Fatalf("refused call changed the scheduler: %s", op)
		}
	}
}

// Several upgrades in a row stop half way. The task or its definition file then
// belongs to neither manifest, but is still vecnet's own.
func TestWindowsUpgradeRecoversAfterTwoInterruptions(t *testing.T) {
	interruptWindowsUpgrades(t, func(o Options, h *windowsTestHost) { refuseWindowsBackups(t, o, h) }, "start", "stop")
}
func TestWindowsUpgradeRecoversAfterFourInterruptions(t *testing.T) {
	interruptWindowsUpgrades(t, func(Options, *windowsTestHost) {}, "start", "register", "stop", "register")
}

// interruptWindowsUpgrades stops one upgrade at each of the steps, calls unfinished,
// and then expects the next upgrade to recover.
func interruptWindowsUpgrades(t *testing.T, unfinished func(Options, *windowsTestHost), steps ...string) {
	o, h := windowsUpgradeFixture(t)
	ensureWindowsTest(t, o)
	// The template changes as well, so no definition can be generated again.
	changeWindowsTemplate(t)
	for i, step := range steps {
		o.Version = fmt.Sprintf("v%d", i+2)
		h.fail = step
		if _, e := Ensure(context.Background(), o); e == nil || !strings.Contains(e.Error(), step) {
			t.Fatalf("%s was not interrupted at %s: %v", o.Version, step, e)
		}
		h.fail = ""
		h.task.State = 4 // the next logon starts the task
	}
	for _, version := range []string{"v1", "v2", o.Version, "v9"} {
		next := o
		next.Version = version
		if _, e := Preview(context.Background(), next); e != nil {
			t.Errorf("%s: %v", version, e)
		}
	}
	definition := h.task.Definition
	h.task.Definition.Arguments += " -Edited"
	if _, e := Ensure(context.Background(), o); e == nil || !strings.Contains(e.Error(), "custom or modified") {
		t.Errorf("edited task: %v", e)
	}
	h.task.Definition = definition
	unfinished(o, h)
	earlier, e := windowsReadUnit(o.Home)
	if e != nil {
		t.Fatal(e)
	}
	o.Version = "v9"
	if r := ensureWindowsTest(t, o); !r.Changed || r.Version != "v9" {
		t.Fatalf("not recovered: %+v", r)
	}
	current := h.task.Definition
	h.task.Definition = definition
	if _, e := Ensure(context.Background(), o); e == nil {
		t.Error("a task put back by hand was replaced")
	}
	h.task.Definition = current
	if e := atomicWrite(unitPath(o.Home), earlier, 0600); e != nil {
		t.Fatal(e)
	}
	if _, e := Ensure(context.Background(), o); e == nil {
		t.Error("a definition file put back by hand was replaced")
	}
}

// refuseWindowsBackups expects that a backup does not vouch for a task or a
// definition file if its name is not its hash, or if the task is not of this home.
func refuseWindowsBackups(t *testing.T, o Options, h *windowsTestHost) {
	t.Helper()
	expect := func(what string, task windowsTask, name string, content []byte) {
		t.Helper()
		backup := filepath.Join(root(o.Home), unitBackups, name+unitBackupSuffix)
		if e := atomicWrite(backup, content, 0600); e != nil {
			t.Fatal(e)
		}
		before := h.task.Definition
		h.task.Definition = task
		if _, e := Preview(context.Background(), o); e == nil || !strings.Contains(e.Error(), "custom or modified") {
			t.Errorf("%s: %v", what, e)
		}
		h.task.Definition = before
		if e := os.Remove(backup); e != nil {
			t.Fatal(e)
		}
	}
	encode := func(task windowsTask) []byte {
		b, e := json.Marshal(task)
		if e != nil {
			t.Fatal(e)
		}
		return b
	}
	accepted := h.task.Definition
	task := accepted
	task.Arguments += " -Edited"
	expect("backup under another hash", task, sum([]byte("other")), encode(task))
	for what, change := range map[string]func(*windowsTask){
		"SID":       func(d *windowsTask) { d.SID = "S-1-5-18" },
		"name":      func(d *windowsTask) { d.Name = "vecnet-codex-delivery-other" },
		"directory": func(d *windowsTask) { d.Directory = filepath.Join(o.Home, filepath.Base(d.Directory)) },
		"release":   func(d *windowsTask) { d.Directory = filepath.Join(root(o.Home), "other") },
	} {
		other := task
		change(&other)
		expect("backup of a task with another "+what, other, sum(encode(other)), encode(other))
	}
	unit, e := windowsReadUnit(o.Home)
	if e != nil {
		t.Fatal(e)
	}
	edited := append(slices.Clone(unit), '\n')
	if e := atomicWrite(unitPath(o.Home), edited, 0600); e != nil {
		t.Fatal(e)
	}
	expect("other content under the hash of an edited definition file", accepted, sum(edited), unit)
	if e := atomicWrite(unitPath(o.Home), unit, 0600); e != nil {
		t.Fatal(e)
	}
}

// windowsTestNode creates a node.exe that is never executed, and returns its
// real path: a temporary directory can have a short name.
func windowsTestNode(t *testing.T, dir string) string {
	t.Helper()
	if e := platform.MkdirAll(dir, 0700); e != nil {
		t.Fatal(e)
	}
	path := filepath.Join(dir, "node.exe")
	f, e := platform.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if e != nil {
		t.Fatal(e)
	}
	f.Close()
	path, e = platform.Canonical(path)
	if e != nil {
		t.Fatal(e)
	}
	return path
}
func TestWindowsNodeInUseIsKeptWhateverPathSays(t *testing.T) {
	o, h := windowsUpgradeFixture(t)
	first, second := windowsTestNode(t, filepath.Join(t.TempDir(), "first")), windowsTestNode(t, filepath.Join(t.TempDir(), "second"))
	path := ""
	o.Node, o.Getenv = "", func(k string) string {
		if k == "PATH" {
			return path
		}
		return ""
	}
	if _, e := Ensure(context.Background(), o); e == nil || !strings.Contains(e.Error(), "VECNET_NODE") {
		t.Fatalf("missing Node: %v", e)
	}
	type installation struct {
		task           taskState
		unit, manifest []byte
	}
	recorded := filepath.Join(root(o.Home), manifestName)
	save := func() (i installation) {
		t.Helper()
		var e1, e2 error
		i.unit, e1 = readPrivate(unitPath(o.Home), 64<<10)
		i.manifest, e2 = readPrivate(recorded, 64<<10)
		if e := errors.Join(e1, e2); e != nil {
			t.Fatal(e)
		}
		i.task = h.task
		return i
	}
	put := func(i installation) {
		t.Helper()
		if e := errors.Join(atomicWrite(unitPath(o.Home), i.unit, 0600), atomicWrite(recorded, i.manifest, 0600)); e != nil {
			t.Fatal(e)
		}
		h.task = i.task
	}
	path = filepath.Dir(first)
	ensureWindowsTest(t, o)
	installed := save()
	path = filepath.Dir(second)
	o.Automatic = true
	if ensureWindowsTest(t, o).Changed || !strings.Contains(h.task.Definition.Arguments, windowsQuote(first)) {
		t.Fatalf("another PATH changed the task: %s", h.task.Definition.Arguments)
	}
	o.Node = second
	if !ensureWindowsTest(t, o).Changed || !strings.Contains(h.task.Definition.Arguments, windowsQuote(second)) {
		t.Fatalf("the named Node was not used: %s", h.task.Definition.Arguments)
	}
	o.Node, path = "", filepath.Dir(first)
	if ensureWindowsTest(t, o).Changed {
		t.Fatal("the named Node was not kept")
	}

	// Another process installs the second Node while this one waits for the lock.
	latest := save()
	put(installed)
	waiting, done := o, false
	waiting.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name != first && name != second && !done {
			done = true
			put(latest)
		}
		return h.run(ctx, name, args...)
	}
	if ensureWindowsTest(t, waiting).Changed || !done {
		t.Fatal("the other process's Node was replaced")
	}

	// A recorded Node that hangs is given up in time to use the one on PATH.
	hanging, used := o, ""
	hanging.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == second {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		if name == first {
			used = name
		}
		return h.run(ctx, name, args...)
	}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		if _, e := Preview(context.Background(), hanging); e != nil || used != first || (time.Since(start)-recordedNodeLimit).Abs() > 100*time.Millisecond {
			t.Errorf("used %q after %v: %v", used, time.Since(start), e)
		}
	})
	if e := os.Remove(second); e != nil {
		t.Fatal(e)
	}
	if !ensureWindowsTest(t, o).Changed || !strings.Contains(h.task.Definition.Arguments, windowsQuote(first)) {
		t.Fatalf("a missing Node was kept: %s", h.task.Definition.Arguments)
	}
}

// nvm-windows puts a link to the active version on the PATH.
func TestWindowsNodeBehindLink(t *testing.T) {
	sys, e := systemDirectory()
	if e != nil {
		t.Fatal(e)
	}
	for _, kind := range []string{"symlink", "junction"} {
		t.Run(kind, func(t *testing.T) {
			base := t.TempDir()
			version, link := filepath.Join(base, "v22.18.0"), filepath.Join(base, "nodejs")
			node := windowsTestNode(t, version)
			if kind == "symlink" {
				if e := os.Symlink(version, link); errors.Is(e, windows.ERROR_PRIVILEGE_NOT_HELD) {
					t.Skipf("symlink privilege unavailable: %v", e)
				} else if e != nil {
					t.Fatal(e)
				}
			} else if out, e := exec.Command(filepath.Join(sys, "cmd.exe"), "/d", "/c", "mklink", "/J", link, version).CombinedOutput(); e != nil {
				t.Skipf("junction unavailable: %v %s", e, out)
			}
			defer os.Remove(link)
			if _, e := os.Stat(filepath.Join(link, "node.exe")); e != nil {
				t.Skipf("this system does not follow the link: %v", e)
			}
			if found, e := findWindowsExecutable("node", link); e != nil || found != node {
				t.Errorf("on the PATH: %q %v, want %q", found, e, node)
			}
			o, _ := windowsFixture(t)
			o.Node = filepath.Join(link, "node.exe")
			if o, _, e = prepareWindows(o); e != nil || o.Node != node {
				t.Errorf("named: %q %v, want %q", o.Node, e, node)
			}
		})
	}
}

// A Node that is installed but refused is not reported as missing.
func TestWindowsRefusedNodeIsNamed(t *testing.T) {
	node := windowsTestNode(t, filepath.Join(t.TempDir(), "shared"))
	sd, e := windows.SecurityDescriptorFromString("D:P(A;;FA;;;WD)")
	if e != nil {
		t.Fatal(e)
	}
	acl, _, e := sd.DACL()
	if e != nil {
		t.Fatal(e)
	}
	if e = windows.SetNamedSecurityInfo(node, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); e != nil {
		t.Fatal(e)
	}
	if found, e := findWindowsExecutable("node", filepath.Dir(node)); e == nil || !strings.Contains(e.Error(), node) {
		t.Fatalf("found %q, error %v", found, e)
	}
	usable := windowsTestNode(t, filepath.Join(t.TempDir(), "private"))
	if found, e := findWindowsExecutable("node", filepath.Dir(node)+";"+filepath.Dir(usable)); e != nil || found != usable {
		t.Fatalf("found %q, error %v", found, e)
	}
}

// The walk reports each kind of damage and leaves no handle open: staging moves
// the release right after it.
func TestWindowsReleaseWalk(t *testing.T) {
	files := map[string][]byte{"vecnet.exe": []byte("cli"), "a/b/c/deep.ts": []byte("deep"), "a/b/side.ts": []byte("side")}
	share := func(t *testing.T, path string) {
		t.Helper()
		sd, e := windows.SecurityDescriptorFromString("D:P(A;;FA;;;WD)")
		if e != nil {
			t.Fatal(e)
		}
		acl, _, e := sd.DACL()
		if e != nil {
			t.Fatal(e)
		}
		if e = windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); e != nil {
			t.Fatal(e)
		}
	}
	put := func(t *testing.T, path, text string) {
		t.Helper()
		if e := platform.MkdirAll(filepath.Dir(path), 0700); e != nil {
			t.Fatal(e)
		}
		if e := atomicWrite(path, []byte(text), 0600); e != nil {
			t.Fatal(e)
		}
	}
	for _, tc := range []struct {
		name, want string
		movable    bool
		damage     func(t *testing.T, release string)
	}{
		{"intact", "", true, func(*testing.T, string) {}},
		{"empty directory", "", true, func(t *testing.T, r string) {
			if e := platform.MkdirAll(filepath.Join(r, "a/empty"), 0700); e != nil {
				t.Fatal(e)
			}
		}},
		{"modified", "modified", true, func(t *testing.T, r string) { put(t, filepath.Join(r, "a/b/c/deep.ts"), "DEEP") }},
		{"longer", "limit", true, func(t *testing.T, r string) { put(t, filepath.Join(r, "a/b/c/deep.ts"), "deeper") }},
		{"missing", "incomplete", true, func(t *testing.T, r string) {
			if e := os.Remove(filepath.Join(r, "a/b/side.ts")); e != nil {
				t.Fatal(e)
			}
		}},
		{"unexpected", "unexpected", true, func(t *testing.T, r string) { put(t, filepath.Join(r, "a/other.ts"), "") }},
		{"too many", "too many", true, func(t *testing.T, r string) {
			for i := range len(files)*4 + 32 {
				if e := platform.MkdirAll(filepath.Join(r, "a", fmt.Sprint(i)), 0700); e != nil {
					t.Fatal(e)
				}
			}
		}},
		{"hard link", "single-link", false, func(t *testing.T, r string) {
			if e := os.Link(filepath.Join(r, "vecnet.exe"), filepath.Join(filepath.Dir(r), "alias")); e != nil {
				t.Fatal(e)
			}
		}},
		{"shared file", "another Windows user", false, func(t *testing.T, r string) { share(t, filepath.Join(r, "a/b/side.ts")) }},
		{"shared directory", "another Windows user", false, func(t *testing.T, r string) { share(t, filepath.Join(r, "a/b/c")) }},
		{"shared release", "another Windows user", false, func(t *testing.T, r string) { share(t, r) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := filepath.Join(t.TempDir(), "root", "release")
			for name, text := range files {
				put(t, filepath.Join(release, name), string(text))
			}
			tc.damage(t, release)
			e := verifyRelease(context.Background(), release, files)
			if (e == nil) != (tc.want == "") || e != nil && !strings.Contains(e.Error(), tc.want) {
				t.Errorf("verification: %v, want %q", e, tc.want)
			}
			if _, e = safeBackupTree(context.Background(), release); (e == nil) != tc.movable {
				t.Errorf("backup check: %v", e)
			}
			canceled, cancel := context.WithCancel(context.Background())
			cancel()
			if e := verifyRelease(canceled, release, files); !errors.Is(e, context.Canceled) {
				t.Errorf("canceled verification: %v", e)
			}
			if _, e := safeBackupTree(canceled, release); !errors.Is(e, context.Canceled) {
				t.Errorf("canceled backup check: %v", e)
			}
			if e = os.Rename(release, release+".moved"); e != nil {
				t.Errorf("a handle was left open: %v", e)
			}
		})
	}
}

// tellCommandLines reports whether this system can tell command lines. Wine 10
// cannot, and then pruning would remove nothing, so they are left empty for t.
func tellCommandLines(t *testing.T) bool {
	t.Helper()
	line, e := commandLine(windows.CurrentProcess())
	if e == nil {
		if !strings.Contains(line, filepath.Base(os.Args[0])) {
			t.Errorf("own command line: %q", line)
		}
		return true
	}
	t.Logf("no command lines: %v", e)
	before := commandLine
	commandLine = func(windows.Handle) (string, error) { return "", nil }
	t.Cleanup(func() { commandLine = before })
	return false
}

// windowsReleases returns a function that installs a version and makes it look old,
// and one that expects the named releases and no others.
func windowsReleases(t *testing.T, o Options) (install func(version string) string, expect func(when string, releases ...string)) {
	install = func(version string) string {
		t.Helper()
		o.Version = version
		release := ensureWindowsTest(t, o).Release
		if _, e := Read(o.Home); e != nil {
			t.Fatal(e)
		}
		Age(t, root(o.Home))
		return release
	}
	expect = func(when string, releases ...string) {
		t.Helper()
		got := ReleaseNames(t, o.Home)
		for i := range releases {
			releases[i] = filepath.Base(releases[i])
		}
		slices.Sort(got)
		slices.Sort(releases)
		if !slices.Equal(got, releases) {
			t.Fatalf("%s: %v, want %v", when, got, releases)
		}
	}
	return install, expect
}
func TestWindowsUpgradesKeepTwoReleases(t *testing.T) {
	o, _ := windowsUpgradeFixture(t)
	tellCommandLines(t)
	install, expect := windowsReleases(t, o)
	v1, v2 := install("v1"), install("v2")
	expect("after one upgrade", v1, v2)
	v3 := install("v3")
	expect("after two upgrades", v2, v3)
	if e := os.Remove(filepath.Join(v3, "windows-host.ps1")); e != nil {
		t.Fatal(e)
	}
	install("v3")
	expect("after a repair of the same release", v2, v3)
}
func TestWindowsReleasesOfRunningProcessesAreKept(t *testing.T) {
	o, _ := windowsUpgradeFixture(t)
	lines := tellCommandLines(t)
	install, expect := windowsReleases(t, o)
	small, e := os.ReadFile(o.Binary)
	if e != nil {
		t.Fatal(e)
	}
	// The CLI of the first release is this test, so that it can be started.
	self, e := os.ReadFile(os.Args[0])
	if e != nil {
		t.Fatal(e)
	}
	if e = os.WriteFile(o.Binary, self, 0700); e != nil {
		t.Fatal(e)
	}
	v1 := install("v1")
	if e = os.WriteFile(o.Binary, small, 0700); e != nil {
		t.Fatal(e)
	}
	v2 := install("v2")

	// Like Node, the first process names the release on its command line only.
	named := exec.Command(os.Args[0], "-test.run=^TestSleepHelper$", "sleep", v2)
	started := exec.Command(filepath.Join(v1, "vecnet.exe"), "-test.run=^TestSleepHelper$", "sleep")
	for _, c := range []*exec.Cmd{named, started} {
		if e := c.Start(); e != nil {
			t.Fatal(e)
		}
	}
	stop := sync.OnceFunc(func() {
		for _, c := range []*exec.Cmd{named, started} {
			_ = c.Process.Kill()
			_ = c.Wait()
		}
	})
	defer stop()
	v3 := install("v3")
	v4 := install("v4")
	if lines {
		expect("while two old releases are in use", v1, v2, v3, v4)
	} else {
		expect("while an old release is in use", v1, v3, v4)
	}
	stop()
	// The system can hold the program for a moment after its process ended.
	previous, latest := v3, v4
	for i := 5; i < 9 && len(ReleaseNames(t, o.Home)) != 2; i++ {
		time.Sleep(200 * time.Millisecond)
		previous, latest = latest, install(fmt.Sprintf("v%d", i))
	}
	expect("after their processes ended", previous, latest)
}

// A program that has a file of an old release open can stop its removal. Then
// the release stays whole, or it is gone under its name: a release with files
// missing would block every return to that version.
func TestWindowsOpenFileInOldRelease(t *testing.T) {
	o, _ := windowsUpgradeFixture(t)
	tellCommandLines(t)
	first := ensureWindowsTest(t, o)
	Age(t, root(o.Home))
	f, e := platform.OpenFile(filepath.Join(first.Release, "vecnet.exe"), os.O_RDONLY, 0)
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	next := o
	for _, version := range []string{"v2", "v3"} {
		next.Version = version
		ensureWindowsTest(t, next)
		Age(t, root(o.Home))
	}
	_, e = os.Lstat(first.Release)
	t.Logf("the release with the open file: %v", e)
	f.Close()
	if !ensureWindowsTest(t, o).Changed {
		t.Fatal("going back changed nothing")
	}
	if got := ReleaseNames(t, o.Home); len(got) != 2 {
		t.Fatalf("releases %v", got)
	}
}

// The wait for a program that has the task definition open ends in a refusal
// when that program changed it.
func TestWindowsDefinitionEditedWhileWaitingIsKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "delivery-task.json")
	if e := platform.MkdirAll(filepath.Dir(path), 0700); e != nil {
		t.Fatal(e)
	}
	if e := atomicWrite(path, []byte("ours"), 0600); e != nil {
		t.Fatal(e)
	}
	editor, e := os.OpenFile(path, os.O_RDWR, 0)
	if e != nil {
		t.Fatal(e)
	}
	defer editor.Close()
	saved := platform.BusySleep
	t.Cleanup(func() { platform.BusySleep = saved })
	platform.BusySleep = func(time.Duration) {
		_, _ = editor.WriteAt([]byte("mine"), 0)
		editor.Close()
	}
	changed := errors.New("changed")
	if e = atomicWriteIf(path, []byte("next"), 0600, platform.Unchanged(path, []byte("ours"), true, changed)); e != changed {
		t.Errorf("error %v", e)
	}
	if b, e := os.ReadFile(path); e != nil || string(b) != "mine" {
		t.Errorf("the edit is gone: %q %v", b, e)
	}
}

// findWindowsExecutable skips relative and drive-relative PATH entries and only
// notes that they are not searched when no executable was found and none was refused.
func TestWindowsFindExecutableRelativePathHint(t *testing.T) {
	ws := t.TempDir()
	binDir := filepath.Join(ws, "bin")
	toolsDir := filepath.Join(ws, "tools")
	for _, d := range []string{binDir, toolsDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{ws, binDir, toolsDir} {
		if err := os.WriteFile(filepath.Join(d, "node.exe"), []byte("MZfake"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(ws)
	vol := filepath.VolumeName(ws)
	noVol := strings.TrimPrefix(ws, vol)
	relatives := []string{
		".",
		"bin",
		`\tools`,
		`/tools`,
		`C:tools`,
		`C:`,
		vol + "bin",
		vol + "tools",
		noVol,
		strings.ReplaceAll(noVol, `\`, "/"),
	}
	for _, rel := range relatives {
		found, err := findWindowsExecutable("node", rel)
		if err == nil || !strings.Contains(err.Error(), "relative entries of PATH are not searched") {
			t.Errorf("PATH=%q: found=%q err=%v (want relative PATH hint)", rel, found, err)
		}
	}
	emptyAbs := t.TempDir()
	if found, err := findWindowsExecutable("node", ";;"+emptyAbs+";"); err == nil || err.Error() != "no node.exe on the PATH" {
		t.Errorf("absolute-only PATH: found=%q err=%v (want exact plain missing-node error)", found, err)
	}
	// A refused absolute candidate takes precedence over the relative-PATH hint.
	refusedDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(refusedDir, "node.exe"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{".;" + refusedDir, refusedDir + ";."} {
		found, err := findWindowsExecutable("node", path)
		if err == nil || !strings.Contains(err.Error(), "was refused") || strings.Contains(err.Error(), "relative entries of PATH") {
			t.Errorf("PATH=%q: found=%q err=%v (want refused error without relative hint)", path, found, err)
		}
	}
	// A relative entry before a valid absolute directory does not block finding it.
	realDir := filepath.Join(t.TempDir(), "real")
	if err := platform.MkdirAll(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	realNode := filepath.Join(realDir, "node.exe")
	f, err := platform.OpenFile(realNode, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	wantReal, err := platform.Canonical(realNode)
	if err != nil {
		t.Fatal(err)
	}
	found, err := findWindowsExecutable("node", ".;bin;"+realDir)
	if err != nil || !strings.EqualFold(found, wantReal) {
		t.Errorf("relative before valid abs: found=%q err=%v want %q", found, err, wantReal)
	}
}
