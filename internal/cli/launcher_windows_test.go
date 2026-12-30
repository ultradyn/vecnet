//go:build windows

package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/localruntime"
	"github.com/XertroV/vecnet/internal/platform"
	"golang.org/x/sys/windows"
)

type launcherFakeTasks struct {
	state                     launcherTaskState
	calls                     []string
	failRegister, failRestart bool
	unanswered                bool // the scheduler registers the task, and the answer is lost
	flip                      int  // the inspection before which the task starts or ends
	ends                      bool // the launcher ends right after its start
	waits                     bool // and its task goes on
	restartErr                error
	inspectErr                error // an inspection answers with the state and this error
	earlier, seen             bool  // for launcherWindowsRepairOfAStopped
}

func (m *launcherFakeTasks) Inspect(ctx context.Context, name string) (launcherTaskState, error) {
	if err := ctx.Err(); err != nil {
		return launcherTaskState{}, err
	}
	m.calls = append(m.calls, "inspect "+name)
	if m.flip > 0 {
		if m.flip--; m.flip == 0 {
			m.state.Active = !m.state.Active
		}
	}
	return m.state, m.inspectErr
}
func (m *launcherFakeTasks) Register(ctx context.Context, def launcherTaskDefinition, enabled bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.calls = append(m.calls, fmt.Sprintf("register %s enabled=%t", def.Name, enabled))
	if m.failRegister {
		return errors.New("injected registration failure")
	}
	m.state.Exists = true
	m.state.Definition = def
	m.state.Enabled = enabled
	if m.unanswered {
		return errors.New("injected registration timeout")
	}
	return nil
}
func (m *launcherFakeTasks) Restart(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.calls = append(m.calls, "restart "+name)
	m.state.Active, m.state.Waiting = false, false
	if m.failRestart {
		return errors.New("injected restart failure")
	}
	m.state.Active, m.state.Waiting = !m.ends, m.waits
	return m.restartErr
}
func launcherUseFakeTasks(t *testing.T) *launcherFakeTasks {
	t.Helper()
	manager := &launcherFakeTasks{}
	original := newLauncherTaskController
	newLauncherTaskController = func(*app) (launcherTaskController, error) { return manager, nil }
	t.Cleanup(func() { newLauncherTaskController = original })
	launcherTestWatch(t, 0, 0)
	return manager
}
func launcherWindowsFixture(t *testing.T, nodeMode launcherFixtureNodeMode) (launcherFixture, *app, *launcherFakeTasks, []string) {
	t.Helper()
	manager := launcherUseFakeTasks(t)
	f := newLauncherFixture(t, "launcher")
	if code, _, errs := f.run(t, append(f.setup, "--write")...); code != 0 {
		t.Fatal(errs)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(f.env["HOME"], "public cli", "vecnet.exe")
	if err = platform.MkdirAll(filepath.Dir(bin), 0o700); err != nil {
		t.Fatal(err)
	}
	file, err := platform.OpenFile(bin, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.Open(executable)
	if err != nil {
		t.Fatal(err)
	}
	_, err = copyFixtureImage(file, source)
	source.Close()
	closeErr := file.Close()
	if err != nil {
		t.Fatal(err)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	nodeCopy, err := launcherFixtureNode(f.env["HOME"], nodeMode)
	if err != nil {
		t.Fatal("stage genuine Windows Node for launcher install tests: ", err)
	}
	args := []string{"install", "--source", launcherTestSource(t), "--node", nodeCopy, "--vecnet-bin", bin}
	start := time.Now()
	code, _, errs := f.run(t, append(args, "--write")...)
	t.Logf("launcher fixture initial install: prepared=%t elapsed=%s exit=%d", nodeMode != coldLauncherNode, time.Since(start), code)
	if code != 0 {
		t.Fatal(errs)
	}
	a := &app{ctx: context.Background(), getenv: func(k string) string { return f.env[k] }, stdout: io.Discard, stderr: io.Discard}
	return f, a, manager, args
}
func launcherWindowsRepairFixture(t *testing.T, active, enabled bool) (launcherFixture, *app, *launcherFakeTasks, string, localArtifact) {
	t.Helper()
	f, a, manager, _ := launcherWindowsFixture(t, preparedLauncherNode)
	path := filepath.Join(filepath.Dir(f.paths.Manifest), "managed.json")
	var meta launcherManaged
	if err := json.Unmarshal(launcherTestRead(t, path), &meta); err != nil {
		t.Fatal(err)
	}
	meta.SourceDefault = true
	root, err := launcherOpenDir(filepath.Dir(path), filepath.Dir(path), false)
	if err != nil {
		t.Fatal(err)
	}
	if err = launcherDurableWrite(root, filepath.Base(path), launcherManagedJSON(meta), 0o600); err != nil {
		t.Fatal(err)
	}
	root.Close()
	project := meta.ProjectRoots[0]
	if err = a.registerLocalArtifactForProject(project, path, "launcher-profile", meta.Version, time.Now()); err != nil {
		t.Fatal(err)
	}
	projects, err := a.localProjects()
	if err != nil {
		t.Fatal(err)
	}
	var artifact localArtifact
	for _, p := range projects {
		if p.Root == project {
			for _, art := range p.Artifacts {
				if art.Path == path {
					artifact = art
				}
			}
		}
	}
	if artifact.Path == "" {
		t.Fatal("launcher registration missing")
	}
	manager.state.Active = active
	manager.state.Enabled = enabled
	manager.calls = nil
	return f, a, manager, project, artifact
}
func TestLauncherWindowsNativeExecutableLookup(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"node.exe", "vecnet.EXE", "node.cmd", "vecnet.ps1"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("not invoked"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, raw := range []string{"node", "node.exe", filepath.Join(dir, "node"), "vecnet.EXE"} {
		path, err := launcherExecutable(raw, dir)
		if err != nil || !strings.EqualFold(filepath.Ext(path), ".exe") {
			t.Fatalf("native lookup %q: %s %v", raw, path, err)
		}
	}
	for _, raw := range []string{"node.cmd", "vecnet.ps1", filepath.Join(dir, "node.cmd")} {
		if _, err := launcherExecutable(raw, dir); err == nil {
			t.Fatal("accepted shell wrapper: ", raw)
		}
	}
	if _, err := launcherExecutable("node", ""); err == nil {
		t.Fatal("searched ambient PATH/current directory")
	}
}

// As for managed delivery: a Node that others can replace does not hide a safe one that
// comes later on the PATH, and is named when there is no other.
func TestLauncherWindowsRefusedExecutableOnThePath(t *testing.T) {
	base, err := platform.Canonical(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	open, safe := filepath.Join(base, "open"), filepath.Join(base, "safe")
	for _, dir := range []string{open, safe} {
		if err := platform.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		file, err := platform.OpenFile(filepath.Join(dir, "node.exe"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700)
		if err != nil {
			t.Fatal(err)
		}
		file.Close()
	}
	launcherTestOpenToAll(t, filepath.Join(open, "node.exe"))
	if found, err := launcherExecutable("node", open+";"+safe); err != nil || found != filepath.Join(safe, "node.exe") {
		t.Errorf("with a safe one after it: %q %v", found, err)
	}
	for _, raw := range []string{"node", filepath.Join(open, "node.exe")} {
		if found, err := launcherExecutable(raw, open); err == nil || !strings.Contains(err.Error(), "unsafe launcher executable "+filepath.Join(open, "node.exe")) {
			t.Errorf("%s: %q %v", raw, found, err)
		}
	}
}

// nvm-windows and others put a link on the PATH. The task gets the real path, on which
// the checks of the executable have run.
func TestLauncherWindowsExecutableBehindALink(t *testing.T) {
	for _, kind := range []string{"symlink", "junction"} {
		t.Run(kind, func(t *testing.T) {
			base, err := platform.Canonical(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			version, link := filepath.Join(base, "v22.18.0"), filepath.Join(base, "nodejs")
			if err := platform.MkdirAll(version, 0o700); err != nil {
				t.Fatal(err)
			}
			node := filepath.Join(version, "node.exe")
			file, err := platform.OpenFile(node, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700)
			if err != nil {
				t.Fatal(err)
			}
			file.Close()
			if kind == "symlink" {
				if err := os.Symlink(version, link); errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) {
					t.Skipf("symlink privilege unavailable: %v", err)
				} else if err != nil {
					t.Fatal(err)
				}
			} else if out, err := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"), "/d", "/c", "mklink", "/J", link, version).CombinedOutput(); err != nil {
				t.Skipf("junction unavailable: %v %s", err, out)
			}
			defer os.Remove(link)
			if _, err := os.Stat(filepath.Join(link, "node.exe")); err != nil {
				t.Skipf("this system does not follow the link: %v", err)
			}
			for _, raw := range []string{"node", filepath.Join(link, "node.exe")} {
				if found, err := launcherExecutable(raw, link); err != nil || found != node {
					t.Errorf("%s: %q %v, want %q", raw, found, err, node)
				}
			}
		})
	}
}
func TestLauncherWindowsProfileHomeAndTaskIdentity(t *testing.T) {
	f := newLauncherFixture(t, "launcher")
	delete(f.env, "HOME")
	a := &app{net: "launcher/test", getenv: func(k string) string { return f.env[k] }}
	p, err := a.launcherPaths()
	if err != nil {
		t.Fatal(err)
	}
	if p != f.paths || !strings.HasSuffix(p.Unit, ".task.json") || filepath.Dir(p.Unit) != filepath.Dir(p.Config) {
		t.Fatalf("native home/profile paths changed: %+v", p)
	}
	if _, err = launcherOpenDir(`\\server\share\private`, "", true); err == nil {
		t.Fatal("UNC managed state accepted")
	}
}
func TestLauncherWindowsTaskDefinitionIsLiteralAndComplete(t *testing.T) {
	f := newLauncherFixture(t, "launcher")
	m := launcherInstall{Node: `C:\Program Files\nodejs\node.exe`, Entry: filepath.Join(f.paths.Data, "%$ & ' literal", "main.ts"), VecnetBin: filepath.Join(f.env["HOME"], "a & %$ cli", "vecnet.exe")}
	raw, err := launcherWindowsUnit(m, f.paths.Config, f.env["VECNET_CONFIG"], f.env["HOME"], `C:\Program Files\nodejs;C:\Windows\System32`)
	if err != nil {
		t.Fatal(err)
	}
	def, err := launcherDecodeTask([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if def.Executable != m.Node || !reflect.DeepEqual(def.Args, []string{"--disable-warning=ExperimentalWarning", m.Entry, "run", "--config", f.paths.Config}) || def.Environment["VECNET_BIN"] != m.VecnetBin {
		t.Fatalf("lost literal paths: %+v", def)
	}
	for _, field := range []string{"executable", "directory", "environment"} {
		var changed map[string]any
		json.Unmarshal([]byte(raw), &changed)
		delete(changed, field)
		if launcherWindowsManagedUnit(launcherManagedJSON(changed)) {
			t.Fatal("accepted incomplete task: ", field)
		}
	}
	if _, err = launcherWindowsUnit(m, f.paths.Config, f.env["VECNET_CONFIG"], f.env["HOME"], "bad\nPATH"); err == nil {
		t.Fatal("control character environment accepted")
	}
}
func TestLauncherWindowsInstallPreviewAndExplicitIntent(t *testing.T) {
	// This existing exclusive root covers cold admission through the real
	// install's own probe. Do not prepare this image in the fixture.
	f, _, manager, args := launcherWindowsFixture(t, coldLauncherNode)
	if manager.state.Active || manager.state.Enabled {
		t.Fatal("implicit install enabled/started task")
	}
	before := len(manager.calls)
	if code, out, errs := f.run(t, args...); code != 0 || strings.Contains(out, "vn_peer_LAUNCHER_TEST") {
		t.Fatalf("preview %d: %s", code, errs)
	}
	if len(manager.calls) != before {
		t.Fatal("preview contacted Task Scheduler")
	}
	if code, _, _ := f.run(t, append(args, "--start")...); code == 0 {
		t.Fatal("start accepted without write")
	}
	if code, _, errs := f.run(t, append(args, "--write", "--start")...); code != 0 {
		t.Fatal(errs)
	}
	if !manager.state.Active || manager.state.Enabled {
		t.Fatal("manual start did not preserve disabled intent")
	}
	if code, _, errs := f.run(t, append(args, "--write", "--enable")...); code != 0 {
		t.Fatal(errs)
	}
	if !manager.state.Active || !manager.state.Enabled {
		t.Fatal("enable disturbed active intent")
	}
	code, out, errs := f.run(t, "status")
	if code != 0 {
		t.Fatal(errs)
	}
	var status struct{ Active, Enabled, Manager string }
	if err := json.Unmarshal([]byte(out), &status); err != nil {
		t.Fatal(err)
	}
	if status.Active != "active" || status.Enabled != "enabled" || status.Manager != "windows-task-scheduler" {
		t.Fatal(out)
	}
	if code, _, errs := f.run(t, "check"); code != 0 {
		t.Fatalf("native installed check: %s", errs)
	}
	for _, path := range []string{f.paths.Config, f.paths.Credential, f.paths.Manifest, f.paths.Unit, filepath.Join(filepath.Dir(f.paths.Manifest), "managed.json")} {
		if err := platform.CheckPath(path, false, true); err != nil {
			t.Fatalf("non-private managed file %s: %v", path, err)
		}
	}
}
func TestLauncherWindowsManagedRepairPreservesServiceIntent(t *testing.T) {
	for _, active := range []bool{false, true} {
		for _, enabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("active=%t/enabled=%t", active, enabled), func(t *testing.T) {
				f, a, manager, project, art := launcherWindowsRepairFixture(t, active, enabled)
				config, credential := launcherTestRead(t, f.paths.Config), launcherTestRead(t, f.paths.Credential)
				projects, err := a.localProjects()
				if err != nil {
					t.Fatal(err)
				}
				done, err := a.repairLauncherArtifact(project, art)
				if err != nil {
					t.Fatal(err)
				}
				if done.Hash == art.Hash || manager.state.Active != active || manager.state.Enabled != enabled {
					t.Fatal("repair lost task intent")
				}
				restarted := strings.Contains(strings.Join(manager.calls, "\n"), "restart ")
				if restarted != active {
					t.Fatalf("restart intent: %v", manager.calls)
				}
				var runtime launcherInstall
				if err = json.Unmarshal(launcherTestRead(t, f.paths.Manifest), &runtime); err != nil {
					t.Fatal(err)
				}
				if filepath.Base(runtime.VecnetBin) != "vecnet.exe" {
					t.Fatal("private CLI missing exe suffix")
				}
				if err = platform.CheckPath(runtime.VecnetBin, false, true); err != nil {
					t.Fatal(err)
				}
				current, err := launcherCurrentBinary()
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(current, launcherTestRead(t, runtime.VecnetBin)) {
					t.Fatal("private CLI not repairing image")
				}
				if !bytes.Equal(config, launcherTestRead(t, f.paths.Config)) || !bytes.Equal(credential, launcherTestRead(t, f.paths.Credential)) {
					t.Fatal("repair changed configuration/credential")
				}
				after, err := a.localProjects()
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(projects, after) {
					t.Fatal("repair raced registry CAS")
				}
				manager.calls = nil
				if _, err = a.repairLauncherArtifact(project, art); err != nil {
					t.Fatal("stale generation failed: ", err)
				}
				if _, err = a.repairLauncherArtifact(project, done); err != nil {
					t.Fatal(err)
				}
				if strings.Contains(strings.Join(manager.calls, "\n"), "register ") || strings.Contains(strings.Join(manager.calls, "\n"), "restart ") {
					t.Fatal("no-op repair mutated task")
				}
			})
		}
	}
}
func TestLauncherWindowsRepairResumesInterruptedTaskPublication(t *testing.T) {
	for _, failure := range []string{"register", "restart"} {
		t.Run(failure, func(t *testing.T) {
			f, a, manager, project, art := launcherWindowsRepairFixture(t, true, false)
			before := launcherTestRead(t, art.Path)
			manager.failRegister = failure == "register"
			manager.failRestart = failure == "restart"
			_, repairErr := a.repairLauncherArtifact(project, art)
			if repairErr == nil {
				t.Fatal("manager failure advanced repair")
			}
			wantFailure := map[string]string{"register": "injected registration failure", "restart": "injected restart failure"}[failure]
			if !strings.Contains(repairErr.Error(), wantFailure) {
				t.Fatalf("repair did not reach %s failure: %v; task calls: %v", failure, repairErr, manager.calls)
			}
			t.Logf("interrupted repair: %v; task calls: %v", repairErr, manager.calls)
			if !bytes.Equal(before, launcherTestRead(t, art.Path)) {
				t.Fatal("advanced applied ownership")
			}
			pending := filepath.Join(filepath.Dir(art.Path), "repair-pending.json")
			var intent launcherRepairIntent
			if err := json.Unmarshal(launcherTestRead(t, pending), &intent); err != nil {
				t.Fatal(err)
			}
			if !intent.WasActive || intent.Enabled != "disabled" || intent.Checksum != intent.checksum() {
				t.Fatal("lost durable intent")
			}
			manager.failRegister = false
			manager.failRestart = false
			manager.calls = nil
			if _, err := a.repairLauncherArtifact(project, art); err != nil {
				t.Fatalf("resume repair: %v; task calls: %v", err, manager.calls)
			}
			if !manager.state.Active || manager.state.Enabled {
				t.Fatal("failed restart recovery lost original intent")
			}
			if _, err := os.Stat(pending); !os.IsNotExist(err) {
				t.Fatal("did not commit repair")
			}
			_ = f
		})
	}
}

// The way back registers the original task again, which the scheduler accepts only
// from a definition that it knows.
func TestLauncherWindowsRepairSupersedesAFailedUpgrade(t *testing.T) {
	for _, active := range []bool{true, false} {
		t.Run(fmt.Sprintf("active=%t", active), func(t *testing.T) {
			localPolicyVersion(t, "0.2.8")
			f, a, manager, project, art := launcherWindowsRepairFixture(t, active, false)
			original := manager.state.Definition
			current := launcherCurrentBinary
			t.Cleanup(func() { launcherCurrentBinary = current })
			program := func(raw string) { launcherCurrentBinary = func() ([]byte, error) { return []byte(raw), nil } }
			program("the program of 0.2.9")
			localVersion = "0.2.9"
			manager.failRestart, manager.failRegister = active, !active
			if _, err := a.repairLauncherArtifact(project, art); err == nil {
				t.Fatal("manager failure advanced repair")
			}
			manager.failRestart, manager.failRegister = false, false
			if active && reflect.DeepEqual(original, manager.state.Definition) {
				t.Fatal("the failed upgrade registered no task of its own")
			}
			program("the program of 0.3.0")
			localVersion = "0.3.0"
			done, err := a.repairLauncherArtifact(project, art)
			if err != nil {
				t.Fatalf("%v; task calls: %v", err, manager.calls)
			}
			want, err := launcherDecodeTask(launcherTestRead(t, f.paths.Unit))
			if err != nil {
				t.Fatal(err)
			}
			if done.Version != "0.3.0" || manager.state.Active != active || manager.state.Enabled || !reflect.DeepEqual(manager.state.Definition, want) {
				t.Fatalf("not upgraded: %+v %+v", done, manager.state)
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(art.Path), "repair-pending.json")); !os.IsNotExist(err) {
				t.Fatalf("still pending: %v", err)
			}
		})
	}
}

// Task Scheduler shows a launcher that ended by itself as it shows one that its user
// ended. So only a restart by the repair that did not bring a launcher is made again.
func TestLauncherWindowsRepairLeavesAStoppedLauncherStopped(t *testing.T) {
	launcherWindowsRepairOfAStopped(t, func(m *launcherFakeTasks) { m.failRegister = true }, false)
}
func TestLauncherWindowsRepairStartsAfterItWasKilled(t *testing.T) {
	launcherWindowsRepairOfAStopped(t, func(m *launcherFakeTasks) { m.failRestart = true }, true)
}
func TestLauncherWindowsRepairLeavesAReleaseThatEndedStopped(t *testing.T) {
	launcherWindowsRepairOfAStopped(t, func(m *launcherFakeTasks) { m.ends = true }, false)
}

// An upgrade of 0.3.0 or older does not say whether its restart had begun, and the
// task does not say why it is down.
func TestLauncherWindowsRepairLeavesWhatAnEarlierVersionLeftStopped(t *testing.T) {
	launcherWindowsRepairOfAStopped(t, func(m *launcherFakeTasks) { m.failRestart, m.earlier = true, true }, false)
}

// A pass that sees the task running after a failed restart takes it for started.
func TestLauncherWindowsRepairLeavesAStoppedLauncherThatWasSeenRunning(t *testing.T) {
	launcherWindowsRepairOfAStopped(t, func(m *launcherFakeTasks) { m.failRestart, m.seen = true, true }, false)
}
func launcherWindowsRepairOfAStopped(t *testing.T, prepare func(*launcherFakeTasks), starts bool) {
	t.Helper()
	localPolicyVersion(t, "0.2.8")
	_, a, manager, project, art := launcherWindowsRepairFixture(t, true, false)
	var notes []string
	a.repairNote = func(note string) { notes = append(notes, note) }
	localVersion = "0.2.9"
	launcherTestBinary(t, []byte("the program of 0.2.9"))
	prepare(manager)
	if _, err := a.repairLauncherArtifact(project, art); err == nil {
		t.Fatal("not interrupted")
	}
	manager.failRegister, manager.failRestart, manager.ends = false, false, false
	if manager.earlier {
		root, err := launcherOpenDir(filepath.Dir(art.Path), filepath.Dir(art.Path), false)
		if err != nil {
			t.Fatal(err)
		}
		defer root.Close()
		var intent launcherRepairIntent
		if err := json.Unmarshal(launcherTestRead(t, filepath.Join(root.Name(), "repair-pending.json")), &intent); err != nil {
			t.Fatal(err)
		}
		intent.Schema, intent.Restarting, intent.RestartAt = 1, false, time.Time{}
		intent.Checksum = intent.checksum()
		if err := launcherDurableWrite(root, "repair-pending.json", launcherManagedJSON(intent), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if manager.seen {
		manager.state.Active = true
		a.launcherEnds = func(launcherManaged, launcherSays) error { return errors.New("not now") }
		if _, err := a.repairLauncherArtifact(project, art); err == nil || !strings.Contains(err.Error(), "not now") {
			t.Fatalf("not refused: %v", err)
		}
		a.launcherEnds = nil
	}
	manager.state.Active = false
	localVersion = "0.3.0"
	launcherTestBinary(t, []byte("the program of 0.3.0"))
	done, err := a.repairLauncherArtifact(project, art)
	if err != nil || done.Version != "0.3.0" {
		t.Fatalf("not upgraded: %+v %v", done, err)
	}
	if manager.state.Active != starts {
		t.Fatalf("started: %t", manager.state.Active)
	}
	if said := strings.Join(notes, "\n"); (strings.Contains(said, "stays stopped") && strings.Contains(said, "launcher install --write --start")) == starts {
		t.Fatalf("notes: %q", notes)
	}
}

// A task that was stopped when its upgrade began and that its user started since is
// upgraded like one that was running, and asked for its sessions like it.
func TestLauncherWindowsRepairTakesOverThatTheTaskWasStarted(t *testing.T) {
	_, a, manager, project, art := launcherWindowsStartedMeanwhile(t)
	a.launcherEnds = func(launcherManaged, launcherSays) error {
		manager.calls = append(manager.calls, "asks")
		return nil
	}
	done, err := a.repairLauncherArtifact(project, art)
	if err != nil || done.Version != "0.3.0" || !manager.state.Active || manager.state.Enabled {
		t.Fatalf("not upgraded: %+v %v; task %+v", done, err, manager.state)
	}
	calls := strings.Join(manager.calls, "\n")
	restart := strings.Index(calls, "restart ")
	if strings.Count(calls, "restart ") != 1 || !strings.Contains(calls, "register ") || !strings.Contains(calls[:restart], "asks") {
		t.Fatalf("task calls: %s", calls)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(art.Path), "repair-pending.json")); !os.IsNotExist(err) {
		t.Fatalf("still pending: %v", err)
	}
}
func TestLauncherWindowsRepairWaitsForASessionOfAStartedTask(t *testing.T) {
	f, a, manager, project, art := launcherWindowsStartedMeanwhile(t)
	if err := platform.MkdirAll(f.paths.State, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := launcherOpenDir(f.paths.State, f.paths.State, false)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	status := launcherSessions{Schema: 1, PID: os.Getpid(), ProcessStart: procStart(os.Getpid()), WrittenAt: time.Now().UnixMilli(), Sessions: 1}
	if err := launcherDurableWrite(root, launcherStatusFile, launcherManagedJSON(status), 0o600); err != nil {
		t.Fatal(err)
	}
	var deferred *launcherDeferredError
	if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) || deferred.sessions != 1 {
		t.Fatalf("not deferred: %v", err)
	}
	if calls := strings.Join(manager.calls, "\n"); strings.Contains(calls, "register ") || strings.Contains(calls, "restart ") || !manager.state.Active {
		t.Fatalf("task calls: %s", calls)
	}
}

// launcherWindowsStartedMeanwhile leaves an upgrade to 0.3.0 pending that began while
// the task was stopped, and has its user start the task.
func launcherWindowsStartedMeanwhile(t *testing.T) (launcherFixture, *app, *launcherFakeTasks, string, localArtifact) {
	t.Helper()
	localPolicyVersion(t, "0.2.8")
	f, a, manager, project, art := launcherWindowsRepairFixture(t, false, false)
	localVersion = "0.3.0"
	manager.failRegister = true
	if _, err := a.repairLauncherArtifact(project, art); err == nil {
		t.Fatal("did not leave pending repair")
	}
	manager.failRegister = false
	manager.state.Active, manager.calls = true, nil
	return f, a, manager, project, art
}

// The launcher and this CLI read each other's file, and each refuses one that
// another user could have written. Only a real Node on Windows shows who owns the
// files that it writes.
func TestLauncherWindowsStatusAndDrainWithARealNode(t *testing.T) {
	f := newLauncherFixture(t, "launcher")
	node, err := launcherFixtureNode(f.env["HOME"], preparedLauncherNode)
	if err != nil {
		t.Fatal(err)
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	source, err := filepath.Abs("../../connectors/launcher/src/restart-files.ts")
	if err != nil {
		t.Fatal(err)
	}
	var out, errs bytes.Buffer
	// As the launcher has its state directory made.
	if code := RunContext(t.Context(), []string{"local-platform", "mkdir-private", f.paths.State}, strings.NewReader(""), &out, &errs, func(k string) string { return f.env[k] }); code != 0 {
		t.Fatalf("exit %d: %s", code, &errs)
	}
	// Each question comes 2 s later for the launcher, which believes a request that it
	// has seen for 1 s.
	const script = `import { createInterface } from 'node:readline'; import { pathToFileURL } from 'node:url';
const [source, dir] = process.argv.slice(1); let ahead = 0;
const { createRestartFiles } = await import(pathToFileURL(source).href);
const files = createRestartFiles({ dir, clock: { now: () => Date.now() + ahead }, log: { info() {}, error() {}, debug() {}, warn: m => console.log(m) }, sessions: () => ['a', 'b'], ends: () => true });
files.publish(true); console.log('ready ' + process.pid);
for await (const _ of createInterface({ input: process.stdin })) { ahead += 2000; console.log('draining ' + files.draining() + ', accepts ' + files.accept('c', 'x', () => {})); }`
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, "--disable-warning=ExperimentalWarning", "--input-type=module", "--eval", script, source, f.paths.State)
	cmd.Env = launcherTaskEnvironment(map[string]string{"HOME": f.env["HOME"], "USERPROFILE": f.env["HOME"], "PATH": filepath.Dir(node), "VECNET_BIN": bin, "VECNET_CONFIG": f.env["VECNET_CONFIG"]})
	cmd.Dir = f.env["HOME"] // as the task; under Wine a drive of the host has a /proc
	cmd.Stderr = &errs
	questions, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	answers, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	lines := bufio.NewScanner(answers)
	says := func(want string) {
		t.Helper()
		if !lines.Scan() || lines.Text() != want {
			t.Fatalf("Node says %q, want %q: %v %s", lines.Text(), want, lines.Err(), &errs)
		}
	}
	ask := func(want string) {
		t.Helper()
		if _, err := io.WriteString(questions, "?\n"); err != nil {
			t.Fatal(err)
		}
		says(want)
	}
	says(fmt.Sprintf("ready %d", cmd.Process.Pid))
	status := filepath.Join(f.paths.State, launcherStatusFile)
	sd, err := windows.GetNamedSecurityInfo(status, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("the launcher's status: %s", sd) // an elevated process gives it to the group Administrators
	ask("draining false, accepts true")
	config, err := json.Marshal(map[string]string{"state_dir": f.paths.State})
	if err != nil {
		t.Fatal(err)
	}
	var drain launcherDrainRequest
	if got := drain.ask(config); got != (launcherSays{sessions: 2}) || drain.pid != cmd.Process.Pid {
		t.Fatalf("the CLI reads %+v of process %d", got, drain.pid)
	}
	ask("draining true, accepts false")
	drain.end()
	ask("draining false, accepts true")
	// The number decides about a restart, so nobody else may be able to write it.
	launcherTestOpenToAll(t, status)
	if got := drain.ask(config); got.sessions != -1 || !strings.Contains(got.why, "accessible to another Windows user") {
		t.Fatalf("a status that everyone can write: %+v", got)
	}
}

// The restart of a launcher ends with this file, which the code of the task writes.
func TestLauncherWindowsReadsTheStartOfARealNode(t *testing.T) {
	f := newLauncherFixture(t, "launcher")
	node, err := launcherFixtureNode(f.env["HOME"], preparedLauncherNode)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(f.paths.Config)
	if err := platform.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(f.env["HOME"], "entry.mjs")
	if err := os.WriteFile(entry, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	def := launcherTaskDefinition{Schema: 1, Name: "vecnet-launcher-test", Executable: node, Args: []string{"", entry, "run", "--config", f.paths.Config}}
	request, path := launcherTaskStartRequest(def), filepath.Join(dir, "launcher-active.json")
	boot := base64.StdEncoding.EncodeToString(launcherManagedJSON(map[string]any{"args": def.Args, "request": request, "host_pid": 1, "host_created": "1", "ack": path}))
	cmd := exec.CommandContext(t.Context(), node, "--input-type=module", "--eval", launcherWindowsBootstrap)
	cmd.Env = launcherTaskEnvironment(map[string]string{"HOME": f.env["HOME"], "USERPROFILE": f.env["HOME"], "PATH": filepath.Dir(node), "VECNET_LAUNCHER_BOOTSTRAP": boot})
	cmd.Dir = f.env["HOME"]
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	t.Logf("as private state: %v", platform.CheckPath(path, false, true)) // refused after an elevated process
	root, err := launcherOpenDir(dir, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if ack, err := launcherReadStartAck(root, request, def); err != nil || ack.PID == 0 {
		t.Fatalf("the CLI reads %+v: %v", ack, err)
	}
	launcherTestOpenToAll(t, path)
	if _, err := launcherReadStartAck(root, request, def); err == nil || !strings.Contains(err.Error(), "accessible to another Windows user") {
		t.Fatalf("a start that everyone can write: %v", err)
	}
}

// Another program can have the file of the last start open while the launcher replaces
// it: vecnet that reads it, or a virus scanner.
func TestLauncherWindowsStartWhileItsFileIsOpen(t *testing.T) {
	f := newLauncherFixture(t, "launcher")
	node, err := launcherFixtureNode(f.env["HOME"], preparedLauncherNode)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		held   time.Duration
		starts bool
	}{"for a moment": {600 * time.Millisecond, true}, "for good": {time.Minute, false}} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			entry, ack := filepath.Join(dir, "entry.mjs"), filepath.Join(dir, "launcher-active.json")
			for _, path := range []string{entry, ack} {
				if err := os.WriteFile(path, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			path, err := windows.UTF16PtrFromString(ack)
			if err != nil {
				t.Fatal(err)
			}
			handle, err := windows.CreateFile(path, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			release := sync.OnceFunc(func() { windows.CloseHandle(handle) })
			defer release()
			boot := base64.StdEncoding.EncodeToString(launcherManagedJSON(map[string]any{"args": []string{"", entry, "run", "--config", "config.json"}, "request": map[string]any{}, "host_pid": 1, "host_created": "1", "ack": ack}))
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, node, "--input-type=module", "--eval", launcherWindowsBootstrap)
			cmd.Env = launcherTaskEnvironment(map[string]string{"HOME": dir, "USERPROFILE": dir, "PATH": filepath.Dir(node), "VECNET_LAUNCHER_BOOTSTRAP": boot})
			cmd.Dir = dir
			began := time.Now()
			defer time.AfterFunc(tc.held, release).Stop()
			out, err := cmd.CombinedOutput()
			raw := launcherTestRead(t, ack)
			if (err == nil) != tc.starts || (len(raw) > 0) != tc.starts {
				t.Fatalf("after %s: %v, acknowledgement %q: %s", time.Since(began), err, raw, out)
			}
		})
	}
}

// launcherTestOpenToAll lets every user write to the file.
func launcherTestOpenToAll(t *testing.T, path string) {
	t.Helper()
	open, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;WD)")
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := open.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		t.Fatal(err)
	}
}
func TestLauncherWindowsRepairRejectsTaskAndPublicationDrift(t *testing.T) {
	for _, kind := range []string{"task-executable", "task-environment", "task-arguments", "task-missing", "config", "unit", "manifest", "snapshot", "metadata"} {
		t.Run(kind, func(t *testing.T) {
			f, a, manager, project, art := launcherWindowsRepairFixture(t, false, false)
			switch kind {
			case "task-executable":
				manager.state.Definition.Executable = `C:\custom\node.exe`
			case "task-environment":
				manager.state.Definition.Environment = map[string]string{}
				for k, v := range map[string]string{"HOME": f.env["HOME"], "USERPROFILE": f.env["HOME"], "PATH": "custom", "VECNET_BIN": "custom", "VECNET_CONFIG": f.env["VECNET_CONFIG"]} {
					manager.state.Definition.Environment[k] = v
				}
			case "task-arguments":
				manager.state.Definition.Args = append([]string{}, manager.state.Definition.Args...)
				manager.state.Definition.Args[1] = `C:\custom\main.ts`
			case "task-missing":
				manager.state.Exists = false
			default:
				path := map[string]string{"config": f.paths.Config, "unit": f.paths.Unit, "manifest": f.paths.Manifest, "metadata": art.Path}[kind]
				if kind == "snapshot" {
					var m launcherInstall
					json.Unmarshal(launcherTestRead(t, f.paths.Manifest), &m)
					path = m.Entry
				}
				if err := os.WriteFile(path, []byte("custom\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			unit, manifest, meta := launcherTestRead(t, f.paths.Unit), launcherTestRead(t, f.paths.Manifest), launcherTestRead(t, art.Path)
			if _, err := a.repairLauncherArtifact(project, art); err == nil {
				t.Fatal("accepted drift")
			}
			if !bytes.Equal(unit, launcherTestRead(t, f.paths.Unit)) || !bytes.Equal(manifest, launcherTestRead(t, f.paths.Manifest)) || !bytes.Equal(meta, launcherTestRead(t, art.Path)) {
				t.Fatal("overwrote customization")
			}
			if strings.Contains(strings.Join(manager.calls, "\n"), "register ") || strings.Contains(strings.Join(manager.calls, "\n"), "restart ") {
				t.Fatal("drift mutated task")
			}
		})
	}
}
func TestLauncherWindowsInstallRejectsUnsafeDACLAndHardlinks(t *testing.T) {
	for _, kind := range []string{"credential", "snapshot", "unit", "lock", "hardlink", "data-ancestor", "manifest-ancestor"} {
		t.Run(kind, func(t *testing.T) {
			f, _, manager, args := launcherWindowsFixture(t, preparedLauncherNode)
			var runtime launcherInstall
			json.Unmarshal(launcherTestRead(t, f.paths.Manifest), &runtime)
			path := map[string]string{"credential": f.paths.Credential, "snapshot": runtime.Entry, "unit": f.paths.Unit, "lock": f.paths.Manifest + ".lock", "hardlink": runtime.Entry, "data-ancestor": f.env["XDG_DATA_HOME"], "manifest-ancestor": f.env["XDG_CONFIG_HOME"]}[kind]
			if kind == "hardlink" {
				if err := os.Link(path, path+".link"); err != nil {
					t.Fatal(err)
				}
			} else {
				var file *os.File
				var err error
				if strings.HasSuffix(kind, "ancestor") {
					var h windows.Handle
					var ptr *uint16
					ptr, err = windows.UTF16PtrFromString(path)
					if err == nil {
						h, err = windows.CreateFile(ptr, windows.WRITE_DAC|windows.READ_CONTROL, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
						if err == nil {
							file = os.NewFile(uintptr(h), path)
						}
					}
				} else {
					file, err = platform.OpenFile(path, os.O_RDWR, 0)
				}
				if err != nil {
					t.Fatal(err)
				}
				sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;WD)")
				if err != nil {
					t.Fatal(err)
				}
				acl, _, err := sd.DACL()
				if err != nil {
					t.Fatal(err)
				}
				err = windows.SetSecurityInfo(windows.Handle(file.Fd()), windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
				file.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
			unit, manifest := launcherTestRead(t, f.paths.Unit), launcherTestRead(t, f.paths.Manifest)
			manager.calls = nil
			if code, _, errs := f.run(t, append(args, "--write", "--start")...); code == 0 {
				t.Fatalf("unsafe %s accepted: %s", kind, errs)
			}
			if !bytes.Equal(unit, launcherTestRead(t, f.paths.Unit)) || !bytes.Equal(manifest, launcherTestRead(t, f.paths.Manifest)) {
				t.Fatal("unsafe install published")
			}
			for _, call := range manager.calls {
				if strings.HasPrefix(call, "register ") || strings.HasPrefix(call, "restart ") {
					t.Fatal("unsafe install changed task")
				}
			}
		})
	}
}
func TestLauncherWindowsRepairLockAndCancellation(t *testing.T) {
	f, a, _, project, art := launcherWindowsRepairFixture(t, false, false)
	lock, err := platform.OpenFile(f.paths.Manifest+".lock", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	held, err := launcherTryLock(lock)
	if err != nil || !held {
		t.Fatalf("lock %t %v", held, err)
	}
	defer platform.Unlock(lock)
	before := launcherTestRead(t, art.Path)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	a.ctx = ctx
	if _, err = a.repairLauncherArtifact(project, art); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("lock did not honor context: ", err)
	}
	if !bytes.Equal(before, launcherTestRead(t, art.Path)) {
		t.Fatal("contended repair wrote ownership")
	}
}

// launcherTestHost makes a definition whose entry is the given module, for the real
// script of the task.
func launcherTestHost(t *testing.T, module string) (def launcherTaskDefinition, dir string) {
	t.Helper()
	f := newLauncherFixture(t, "launcher")
	node, err := launcherFixtureNode(f.env["HOME"], preparedLauncherNode)
	if err != nil {
		t.Fatal(err)
	}
	dir = filepath.Dir(f.paths.Config)
	if err := platform.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(dir, "entry.mjs")
	if err := os.WriteFile(entry, []byte(module), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := launcherWindowsUnit(launcherInstall{Node: node, Entry: entry, VecnetBin: filepath.Join(dir, "vecnet.exe")}, f.paths.Config, f.env["VECNET_CONFIG"], f.env["HOME"], filepath.Dir(node))
	if err != nil {
		t.Fatal(err)
	}
	if def, err = launcherDecodeTask([]byte(raw)); err != nil {
		t.Fatal(err)
	}
	return def, dir
}

// launcherTestQuickHost is the script of the task, which names its waits. They last a
// hundredth, and a run that leaves the file long counts as a long one.
func launcherTestQuickHost(t *testing.T, def launcherTaskDefinition) string {
	t.Helper()
	script, dir := launcherTaskHost(def), filepath.Dir(def.Args[4])
	for _, change := range [][2]string{{"Start-Sleep -Seconds $wait", "[Console]::Out.WriteLine('waits '+$wait);Start-Sleep -Milliseconds (10*$wait)"}, {".TotalMinutes -ge 10", ".TotalMinutes -ge 0 -and [IO.File]::Exists('" + filepath.Join(dir, "long") + "')"}} {
		if strings.Count(script, change[0]) != 1 {
			t.Fatalf("the script does not have %q once", change[0])
		}
		script = strings.Replace(script, change[0], change[1], 1)
	}
	return script
}

// launcherTestScript starts the script as the task does.
func launcherTestScript(t *testing.T, ctx context.Context, script string) *exec.Cmd {
	t.Helper()
	controller, err := launcherNativeTaskController(nil)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, controller.(*launcherScheduler).powershell, append(strings.Fields(launcherHostArguments), launcherEncodePowerShell(script))...)
	cmd.Env = append(os.Environ(), "VECNET_PROFILE=of the shell")
	platform.Background(cmd)
	platform.CancelTree(cmd)
	cmd.WaitDelay = time.Second
	return cmd
}

func launcherTestNeedsPowerShell(t *testing.T) {
	t.Helper()
	if out, err := launcherTestScript(t, t.Context(), "[Console]::Out.Write(6*7)").Output(); err != nil || string(out) != "42" {
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			t.Fatalf("PowerShell does not run: %v %q", err, out)
		}
		t.Skipf("no PowerShell here: %v %q", err, out)
	}
}

// The task runs this script once, so the script has to start a launcher again that
// ended with an error. Nothing of a run may be left when the next one starts.
func TestLauncherWindowsHostStartsAnEndedLauncherAgain(t *testing.T) {
	launcherTestNeedsPowerShell(t)
	def, dir := launcherTestHost(t, `import {appendFileSync,readFileSync,writeFileSync} from 'node:fs';import {spawn} from 'node:child_process';import {join,dirname} from 'node:path';import {fileURLToPath} from 'node:url';
const dir=dirname(fileURLToPath(import.meta.url)),log=join(dir,'runs.txt');
let runs=[];try{runs=readFileSync(log,'utf8').trim().split('\n').map(line=>JSON.parse(line));}catch{}
const run=runs.length+1,began=Date.now();let left=null,child=0;
if(run===1)child=spawn(process.execPath,['-e','setInterval(()=>{},1000)'],{detached:true,stdio:'ignore'}).pid;
if(run===2)try{process.kill(runs[0].child,0);left=true;}catch{left=false;}
setTimeout(()=>{if(run===4)writeFileSync(join(dir,'long'),'');appendFileSync(log,JSON.stringify({pid:process.pid,child,left,began,ended:Date.now(),env:Object.keys(process.env).map(k=>k.toUpperCase()).sort(),path:process.env.PATH,args:process.argv.slice(1),cwd:process.cwd()})+'\n');process.exit([1,7,1,1,3][run-1]??9);},100);
`)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := launcherTestScript(t, ctx, launcherTestQuickHost(t, def))
	var errs bytes.Buffer
	cmd.Stderr = &errs // Windows PowerShell writes its progress there as XML
	out, err := cmd.Output()
	type run struct {
		PID, Child   int
		Left         *bool
		Began, Ended int64
		Env, Args    []string
		Path, Cwd    string
	}
	var runs []run
	raw, _ := os.ReadFile(filepath.Join(dir, "runs.txt"))
	for line := range strings.Lines(string(raw)) {
		var r run
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		runs = append(runs, r)
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 3 || len(runs) != 5 {
		t.Fatalf("%d runs, want 5, of which the last ends for good with code 3: %v: %s", len(runs), err, &errs)
	}
	if runs[1].Left == nil || *runs[1].Left {
		t.Error("a process of the first run was still there in the second one")
	}
	// The fourth run was a long one.
	if waits := strings.Fields(strings.ReplaceAll(string(out), "waits", "")); !slices.Equal(waits, []string{"10", "20", "40", "10"}) {
		t.Errorf("waited %q", waits)
	}
	if waited := runs[3].Began - runs[2].Ended; waited < 380 {
		t.Errorf("the third wait lasted %d ms, want 400", waited)
	}
	for i, r := range runs {
		if !slices.Equal(r.Args, def.Args[1:]) || r.Path != def.Environment["PATH"] || !strings.EqualFold(filepath.Clean(r.Cwd), def.Directory) {
			t.Errorf("run %d was started with %q in %s, PATH %s", i+1, r.Args, r.Cwd, r.Path)
		}
		for _, name := range []string{"HOME", "USERPROFILE", "VECNET_BIN", "VECNET_CONFIG", "SYSTEMROOT", "TEMP", "TMP"} {
			if !slices.Contains(r.Env, name) {
				t.Errorf("run %d does not have the variable %s", i+1, name)
			}
		}
		for _, name := range []string{"VECNET_PROFILE", "VECNET_LAUNCHER_BOOTSTRAP"} {
			if slices.Contains(r.Env, name) {
				t.Errorf("run %d has the variable %s", i+1, name)
			}
		}
	}
}

// One that ends in order, for good, or before it is up is not started again.
func TestLauncherWindowsHostEndsWithTheLauncher(t *testing.T) {
	launcherTestNeedsPowerShell(t)
	for name, tc := range map[string]struct {
		module string
		code   int
	}{
		"in order":         {"setTimeout(()=>process.exit(0),200);", 0},
		"before its start": {"throw new Error('broken');", 1},
	} {
		t.Run(name, func(t *testing.T) {
			def, dir := launcherTestHost(t, `import {appendFileSync} from 'node:fs';import {join,dirname} from 'node:path';import {fileURLToPath} from 'node:url';
appendFileSync(join(dirname(fileURLToPath(import.meta.url)),'runs.txt'),'run\n');`+tc.module)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			cmd := launcherTestScript(t, ctx, launcherTestQuickHost(t, def))
			out, _ := cmd.CombinedOutput()
			if runs := string(launcherTestRead(t, filepath.Join(dir, "runs.txt"))); runs != "run\n" || cmd.ProcessState.ExitCode() != tc.code {
				t.Fatalf("exit %d, want %d, after %q: %s", cmd.ProcessState.ExitCode(), tc.code, runs, out)
			}
		})
	}
}

// An installer that replaces Node can end the launcher first and put the new Node there
// a moment later. Without a launcher that ran before, a missing Node is an error.
func TestLauncherWindowsHostWaitsForANodeThatIsReplaced(t *testing.T) {
	launcherTestNeedsPowerShell(t)
	def, dir := launcherTestHost(t, `import {appendFileSync,readFileSync,renameSync} from 'node:fs';import {join,dirname} from 'node:path';import {fileURLToPath} from 'node:url';
const log=join(dirname(fileURLToPath(import.meta.url)),'runs.txt');appendFileSync(log,'run\n');const first=readFileSync(log,'utf8')==='run\n';
// Windows refuses this for a moment while something else, a virus scanner for one, has the file open.
const away=left=>{try{renameSync(process.execPath,process.execPath+'.away');}catch(e){if(left)return setTimeout(away,100,left-1);appendFileSync(log,e+'\n');}process.exit(1);};
setTimeout(()=>first?away(50):process.exit(0),100);`)
	node, err := launcherFixtureNode(def.Directory, preparedMutableLauncherNode)
	if err != nil {
		t.Fatal(err)
	}
	def.Executable = node
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	cmd := launcherTestScript(t, ctx, launcherTestQuickHost(t, def))
	var said bytes.Buffer
	cmd.Stderr = &said
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waits := []string{}
	for lines := bufio.NewScanner(out); lines.Scan(); {
		if waits = append(waits, lines.Text()); len(waits) == 3 { // after the run, and twice without a Node; more when the rename takes long
			err := os.Rename(node+".away", node)
			for end := time.Now().Add(5 * time.Second); err != nil && time.Now().Before(end); err = os.Rename(node+".away", node) {
				time.Sleep(100 * time.Millisecond)
			}
			if err != nil {
				t.Error(err)
			}
		}
	}
	err = cmd.Wait()
	if runs := string(launcherTestRead(t, filepath.Join(dir, "runs.txt"))); err != nil || runs != "run\nrun\n" || len(waits) < 3 {
		t.Fatalf("%v after %q, %q: %s", err, runs, waits, &said)
	}
	def.Executable = node + ".gone.exe"
	if out, err := launcherTestScript(t, ctx, launcherTestQuickHost(t, def)).Output(); err == nil || len(out) != 0 {
		t.Fatalf("without a launcher that ran: %v %s", err, out)
	}
}

// The script waits when the Node that wrote the acknowledgement has gone. The node.exe of
// a version manager starts the real one, which then is no child of the script.
func TestLauncherWindowsHostWaitsOnlyWithoutItsNode(t *testing.T) {
	def, dir := launcherTestHost(t, "")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	start := func() (process *exec.Cmd, end func()) {
		t.Helper()
		process = exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"), "/d", "/q")
		platform.Background(process)
		in, err := process.StdinPipe() // it runs until this is closed
		if err != nil {
			t.Fatal(err)
		}
		if err := process.Start(); err != nil {
			t.Fatal(err)
		}
		end = sync.OnceFunc(func() { in.Close(); _ = process.Wait() })
		t.Cleanup(end)
		// While this is open, no other process gets the id.
		handle, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(process.Process.Pid))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { windows.CloseHandle(handle) })
		return process, end
	}
	ended, end := start()
	end()
	other, _ := start()
	engine := os.Getpid()
	for name, tc := range map[string]struct {
		pid   int
		node  string
		ago   time.Duration
		waits bool
	}{
		"runs, and is no child of the script": {engine, self, 0, false},
		"runs, and its file has a new name":   {other.Process.Pid, self, 0, false},
		"has gone":                            {ended.Process.Pid, self, 0, true},
		"has gone, and its id was given away": {other.Process.Pid, self, time.Hour, true},
	} {
		ack := launcherStartAck{PID: uint32(tc.pid), HostPID: uint32(engine), HostCreated: procStart(engine), Node: tc.node}
		path := filepath.Join(dir, "launcher-active.json")
		if err := os.WriteFile(path, launcherManagedJSON(ack), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, time.Time{}, time.Now().Add(time.Second-tc.ago)); err != nil {
			t.Fatal(err)
		}
		if waits := launcherHostWaits(def, uint32(engine)); waits != tc.waits {
			t.Errorf("the Node %s: waits %t", name, waits)
		}
	}
}

// Windows PowerShell can take half a minute to search all modules for a command, so a
// script may only use what is built in or comes from the modules that it imports.
func TestLauncherWindowsScriptsImportTheirCommands(t *testing.T) {
	launcherTestNeedsPowerShell(t)
	check := string(launcherTestRead(t, filepath.Join("..", "localruntime", "testdata", "powershell-commands.ps1")))
	var wg sync.WaitGroup
	defer wg.Wait()
	for name, tc := range map[string]struct{ script, want string }{
		"the scheduler script":     {launcherSchedulerScript, ""},
		"the script of the task":   {launcherWindowsHost, ""},
		"the names of the tasks":   {launcherTaskNamesScript, ""},
		"a command of another one": {launcherWindowsHost + "\nJoin-Path a b", "Join-Path"},
	} {
		cmd := launcherTestScript(t, t.Context(), check)
		wg.Go(func() {
			var errs bytes.Buffer
			cmd.Stdin, cmd.Stderr = strings.NewReader(tc.script), &errs
			if out, err := cmd.Output(); err != nil || strings.TrimSpace(string(out)) != tc.want {
				t.Errorf("%s: %q, want %q: %v %s", name, out, tc.want, err, &errs)
			}
		})
	}
}

// The scheduler shows a task as running also while its script waits. And whoever ends
// the script, as the scheduler does, ends its launcher.
func TestLauncherWindowsHostBetweenTwoRuns(t *testing.T) {
	launcherTestNeedsPowerShell(t)
	def, dir := launcherTestHost(t, `import {existsSync} from 'node:fs';import {join,dirname} from 'node:path';import {fileURLToPath} from 'node:url';
const end=join(dirname(fileURLToPath(import.meta.url)),'end');setInterval(()=>{if(existsSync(end))process.exit(1);},50);`)
	root, err := launcherOpenDir(dir, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	until := func(what string, done func() bool) {
		t.Helper()
		for !done() {
			if !sleepCtx(ctx, 50*time.Millisecond) {
				t.Fatalf("not reached: %s", what)
			}
		}
	}
	start := func() (host *exec.Cmd, launcher uint32) {
		t.Helper()
		host = launcherTestScript(t, ctx, launcherTaskHost(def))
		if err := host.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = host.Process.Kill(); _ = host.Wait() })
		until("the launcher is up", func() bool {
			raw, err := launcherReadFromNode(root, "launcher-active.json")
			var ack launcherStartAck
			if err != nil || launcherDecode(raw, &ack) != nil || int(ack.HostPID) != host.Process.Pid {
				return false
			}
			launcher = ack.PID
			return true
		})
		return host, launcher
	}
	host, launcher := start()
	engine := uint32(host.Process.Pid)
	if launcherHostWaits(def, engine) {
		t.Fatal("a launcher that runs counts as ended")
	}
	if err := os.WriteFile(filepath.Join(dir, "end"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	until("the script waits", func() bool { return launcherHostWaits(def, engine) })
	if launcherHostWaits(def, launcher) {
		t.Error("the acknowledgement counts for another script")
	}
	_ = host.Process.Kill()
	if err := os.Remove(filepath.Join(dir, "end")); err != nil {
		t.Fatal(err)
	}
	host, launcher = start()
	if child, err := launcherIsChild(launcher, uint32(host.Process.Pid)); err != nil || !child {
		t.Fatalf("the launcher is not a child of the script: %v", err)
	}
	if err := host.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	until("the launcher ends with its script", func() bool {
		child, err := launcherIsChild(launcher, uint32(host.Process.Pid))
		return err == nil && !child
	})
}

// Only a real Task Scheduler shows what a stop does and that the task goes on between
// two runs. The name of this task is not that of a launcher, because other tests list
// those meanwhile. CI allows 50 s for all tests of a process, so the script waits a tenth
// of a second and not ten, and this gives up after 18, or earlier when the tests before
// it have used the time.
func TestLauncherWindowsScheduledTaskStartsTheLauncherAgain(t *testing.T) {
	if os.Getenv("GITHUB_ACTIONS") != "true" && os.Getenv("VECNET_TEST_WINDOWS_LAUNCHER_TASK") != "1" {
		t.Skip("set VECNET_TEST_WINDOWS_LAUNCHER_TASK=1 to register a task of this user for a moment")
	}
	def, dir := launcherTestHost(t, `import {appendFileSync,existsSync} from 'node:fs';import {join,dirname} from 'node:path';import {fileURLToPath} from 'node:url';
const dir=dirname(fileURLToPath(import.meta.url)),first=!existsSync(join(dir,'runs.txt'));appendFileSync(join(dir,'runs.txt'),process.pid+'\n');setTimeout(()=>{if(first)process.exit(1);},first?300:2**30);`)
	controller, err := launcherNativeTaskController(nil)
	if err != nil {
		t.Fatal(err)
	}
	scheduler := controller.(*launcherScheduler)
	task := scheduler.definition(def)
	task.Name = "vecnet-test-" + launcherTempName("")
	task.Arguments = launcherHostArguments + launcherEncodePowerShell(launcherTestQuickHost(t, def))
	began := time.Now()
	last := began.Add(30 * time.Second)
	if end, ok := t.Deadline(); ok && end.Add(-10*time.Second).Before(last) { // which the cleanup needs
		last = end.Add(-10 * time.Second)
	}
	ctx, cancel := context.WithDeadline(t.Context(), last)
	defer cancel()
	// ask runs a small script about the folder $f of the scheduler.
	ask := func(script string) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		out, err := launcherTestScript(t, ctx, "$ProgressPreference='SilentlyContinue';"+localruntime.PowerShellStart("Microsoft.PowerShell.Utility")+`$s=New-Object -ComObject Schedule.Service;$s.Connect();$f=$s.GetFolder('\');`+script).Output()
		return string(out), err
	}
	call := func(op string, before launcherSchedulerReply) launcherSchedulerReply {
		t.Helper()
		reply, err := scheduler.command(ctx, op, task, before.XML, true)
		if err != nil && (strings.Contains(err.Error(), "0x80070005") || strings.Contains(err.Error(), "E_ACCESSDENIED") || strings.Contains(err.Error(), "Access is denied")) {
			t.Skipf("this user may not %s a task: %v", op, err)
		}
		if err != nil && (strings.Contains(err.Error(), "0x80041320") || strings.Contains(err.Error(), "0x800704DD")) {
			t.Skipf("this user has no session in which a task can run: %v", err)
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s after %s: state %d", op, time.Since(began).Round(time.Millisecond), reply.State)
		return reply
	}
	t.Cleanup(func() {
		if out, err := ask(fmt.Sprintf("foreach($t in @($f.GetTasks(1)|Where-Object {$_.Name -eq '%[1]s'})){$t.Stop(0);$f.DeleteTask('%[1]s',0)}", task.Name)); err != nil {
			t.Errorf("the task %s may still be there: %v %s", task.Name, err, out)
		}
	})
	state := call("register", launcherSchedulerReply{})
	if state.Task != task || !state.Enabled {
		t.Fatalf("registered as %+v", state)
	}
	state = call("restart", state)
	// Registering a task alone has taken over 9 s. 6 s are kept for the question below.
	started, limit := time.Now(), min(18*time.Second, time.Until(last)-6*time.Second)
	var second uint32
	for {
		raw, _ := os.ReadFile(filepath.Join(dir, "runs.txt"))
		lines := strings.Fields(string(raw))
		if len(lines) >= 2 {
			fmt.Sscan(lines[1], &second)
			break
		}
		if time.Since(started) < limit && sleepCtx(ctx, 100*time.Millisecond) {
			continue
		}
		asked := time.Now()
		result, err := ask(fmt.Sprintf("[Console]::Out.Write($f.GetTask('%s').LastTaskResult)", task.Name))
		took := time.Since(asked)
		switch {
		case err == nil && result == "267011": // SCHED_S_TASK_HAS_NOT_RUN
			t.Skip("the scheduler does not run a task of this user, who may have no interactive session")
		case err == nil && result == "267009" && (took > 4*time.Second || limit < 12*time.Second): // SCHED_S_TASK_RUNNING
			t.Skipf("this machine is too slow now: a small script took %s, and after %s the one of the task still runs, with %d starts of the launcher", took, time.Since(began), len(lines))
		}
		t.Fatalf("%d starts of the launcher; the last result of the task is %s %v, which took %s to ask", len(lines), result, err, took)
	}
	t.Logf("the second start after %s", time.Since(began).Round(time.Millisecond))
	state = call("inspect", launcherSchedulerReply{})
	if child, err := launcherIsChild(second, state.EnginePID); state.State != 4 || err != nil || !child {
		t.Fatalf("the second run is not one of the task: %t %v, state %d", child, err, state.State)
	}
	if state = call("stop", state); state.State == 4 {
		state = call("inspect", launcherSchedulerReply{})
	}
	for {
		if child, err := launcherIsChild(second, state.EnginePID); err == nil && !child && !launcherTestRuns(second) {
			break
		}
		if !sleepCtx(ctx, 100*time.Millisecond) {
			t.Fatal("the launcher is still there after its task was stopped")
		}
	}
	// Longer than the script waits.
	if !sleepCtx(ctx, time.Second) {
		t.Fatal(ctx.Err())
	}
	if raw := launcherTestRead(t, filepath.Join(dir, "runs.txt")); strings.Count(string(raw), "\n") != 2 {
		t.Fatalf("something started a stopped launcher: %q", raw)
	}
	// Register and Restart rely on this: the script refuses a task that is not the one of the last look,
	// also when the texts differ only in a soft hyphen, which a comparison by language ignores.
	if _, err := scheduler.command(ctx, "register", task, strings.Replace(state.XML, "<", "\u00ad<", 1), true); ctx.Err() != nil {
		t.Log("no time left to ask with an older look")
	} else if err == nil || err.Error() != "launcher task changed after inspection" {
		t.Fatalf("a task that changed after the last look was registered again, or the refusal is not plain: %v", err)
	}
}

func TestLauncherWindowsSchedulerAnswer(t *testing.T) {
	for raw, want := range map[string]string{
		`{"refused":"launcher task changed after inspection"}`:       "launcher task changed after inspection",
		"\xef\xbb\xbf{\"refused\":\"launcher task is missing\"}\r\n": "launcher task is missing",
		`{"exists":true,"safe":false}`:                               "foreign-owned, custom or unsafe launcher task; preserve task (projection=false): from stderr",
		`{"exists":true,"safe":true,"enabled":true}`:                 "",
		`{"exists":false,"safe":true}`:                               "",
	} {
		got := ""
		if _, err := launcherSchedulerAnswer([]byte(raw), "from stderr"); err != nil {
			got = err.Error()
		}
		if got != want {
			t.Errorf("%s: %q, want %q", raw, got, want)
		}
	}
	for _, raw := range []string{"", "Exception", `{"exists":true,"safe":true}{}`} {
		if _, err := launcherSchedulerAnswer([]byte(raw), ""); err == nil || !strings.Contains(err.Error(), "uncertain launcher Task Scheduler response") {
			t.Errorf("%q: %v", raw, err)
		}
	}
}
func launcherTestRuns(pid uint32) bool {
	alive, known := procAlive(int(pid))
	return alive || !known
}

// Opt-in because it creates exactly one isolated per-user scheduled task. The
// finally cleanup deletes only this test's exact SID/profile-hashed task name.
func TestLauncherWindowsLiveTaskScheduler(t *testing.T) {
	if os.Getenv("VECNET_TEST_WINDOWS_LAUNCHER_TASK") != "1" {
		t.Skip("set VECNET_TEST_WINDOWS_LAUNCHER_TASK=1 for the live Task Scheduler boundary")
	}
	controller, err := launcherNativeTaskController(nil)
	if err != nil {
		t.Fatal(err)
	}
	scheduler := controller.(*launcherScheduler)
	dir := filepath.Join(t.TempDir(), "private live task")
	if err = platform.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	node, err := exec.LookPath("node.exe")
	if err != nil {
		t.Fatal(err)
	}
	hash := launcherHash([]byte(dir + "\x00" + scheduler.sid))
	profile := filepath.Join(dir, "p-"+hash[:16])
	if err = platform.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(profile, "host-probe.ts")
	marker := filepath.Join(profile, "ready")
	script := fmt.Sprintf("import fs from 'node:fs'; fs.writeFileSync(%q, String(process.pid)+'\\n'+process.env.VECNET_CONFIG);setInterval(()=>{},1000);\n", marker)
	if err = os.WriteFile(entry, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(profile, "config.json")
	raw, err := launcherWindowsUnit(launcherInstall{Node: node, Entry: entry, VecnetBin: bin}, config, filepath.Join(profile, "vecnet.toml"), dir, filepath.Dir(node)+`;C:\Windows\System32`)
	if err != nil {
		t.Fatal(err)
	}
	def, err := launcherDecodeTask([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	state, err := scheduler.Inspect(context.Background(), def.Name)
	if err != nil {
		t.Fatal(err)
	}
	if state.Exists {
		t.Fatal("isolated live test task unexpectedly exists")
	}
	t.Cleanup(func() {
		script := fmt.Sprintf("$ErrorActionPreference='Stop';$s=New-Object -ComObject Schedule.Service;$s.Connect();$f=$s.GetFolder('\\');try{$t=$f.GetTask('%s');$t.Stop(0);$f.DeleteTask('%s',0)}catch{if($_.Exception.HResult -ne -2147024894){throw}}", def.Name, def.Name)
		cmd := exec.Command(scheduler.powershell, "-NoLogo", "-NoProfile", "-NonInteractive", "-WindowStyle", "Hidden", "-EncodedCommand", launcherEncodePowerShell(script))
		platform.Background(cmd)
		if out, e := cmd.CombinedOutput(); e != nil {
			t.Errorf("live task cleanup: %v %s", e, out)
		}
	})
	if err = scheduler.Register(context.Background(), def, false); err != nil {
		t.Fatal(err)
	}
	names, err := localWindowsProfileLauncherTasks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, name := range names {
		if name == def.Name {
			found = true
		}
	}
	if !found {
		t.Fatal("orphan scheduler inventory omitted live task")
	}
	state, err = scheduler.Inspect(context.Background(), def.Name)
	if err != nil || !state.Exists || state.Active || state.Enabled || !reflect.DeepEqual(state.Definition, def) {
		t.Fatalf("disabled/stopped registration: %+v %v", state, err)
	}
	if err = scheduler.Restart(context.Background(), def.Name); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var child int
	for {
		raw, e := os.ReadFile(marker)
		if e == nil {
			fmt.Sscanf(string(raw), "%d", &child)
			if !strings.Contains(string(raw), def.Environment["VECNET_CONFIG"]) {
				t.Fatal("host environment changed")
			}
			break
		}
		if !sleepCtx(ctx, 100*time.Millisecond) {
			t.Fatal("real Node child never became ready: ", ctx.Err())
		}
	}
	state, err = scheduler.Inspect(context.Background(), def.Name)
	if err != nil || !state.Active || state.Enabled {
		t.Fatalf("manual disabled start lost intent: %+v %v", state, err)
	}
	reply, err := scheduler.inspect(context.Background(), def.Name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = scheduler.command(context.Background(), "stop", reply.Task, reply.XML, false); err != nil {
		t.Fatal(err)
	}
	for {
		process, e := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(child))
		if e != nil {
			break
		}
		wait, e := windows.WaitForSingleObject(process, 0)
		windows.CloseHandle(process)
		if e == nil && wait == windows.WAIT_OBJECT_0 {
			break
		}
		if !sleepCtx(ctx, 100*time.Millisecond) {
			t.Fatal("scheduler stop orphaned Node child")
		}
	}
	state, err = scheduler.Inspect(context.Background(), def.Name)
	if err != nil || state.Active || state.Enabled {
		t.Fatalf("stopped task state: %+v %v", state, err)
	}
}

func TestLauncherWindowsTaskControllerRejectsConcurrentChanges(t *testing.T) {
	f, _, manager, args := launcherWindowsFixture(t, preparedLauncherNode)
	raw := launcherTestRead(t, f.paths.Unit)
	prepare, err := (&app{ctx: context.Background(), getenv: func(k string) string { return f.env[k] }}).launcherWindowsPrepareInstall(f.paths, raw, false, false)
	if err != nil {
		t.Fatal(err)
	}
	manager.state.Enabled = true
	manager.calls = nil
	if err = prepare(); err == nil {
		t.Fatal("installation ignored concurrent enablement change")
	}
	if strings.Contains(strings.Join(manager.calls, "\n"), "register ") {
		t.Fatal("concurrent task overwritten")
	}
	manager.state.Definition.Args = append([]string{}, manager.state.Definition.Args...)
	manager.state.Definition.Args[1] = `C:\custom\runtime.ts`
	manager.calls = nil
	unit, manifest := launcherTestRead(t, f.paths.Unit), launcherTestRead(t, f.paths.Manifest)
	if code, _, errs := f.run(t, append(args, "--write")...); code == 0 {
		t.Fatalf("custom task adopted: %s", errs)
	}
	if !bytes.Equal(unit, launcherTestRead(t, f.paths.Unit)) || !bytes.Equal(manifest, launcherTestRead(t, f.paths.Manifest)) {
		t.Fatal("custom task refusal republished profile")
	}
}

// A registration that fails leaves the old task beside the new files, and one whose
// answer is lost leaves the new task. Neither may keep out the next installation.
func TestLauncherWindowsInstallAgainAfterAFailedRegistration(t *testing.T) {
	f, _, manager, args := launcherWindowsFixture(t, preparedLauncherNode)
	args = append(args, "--write")
	path, pending := f.env["PATH"], filepath.Join(filepath.Dir(f.paths.Manifest), "install-pending.json")
	install := func(name, result string) {
		t.Helper()
		f.env["PATH"] = path + `;C:\` + name
		manager.failRegister, manager.unanswered = result == "fails", result == "is not answered"
		code, _, errs := f.run(t, args...)
		if (code == 0) != (result == "") {
			t.Fatalf("installing %s, whose registration %s: exit %d: %s", name, result, code, errs)
		}
		if _, err := os.Stat(pending); (result == "") != os.IsNotExist(err) {
			t.Fatalf("installing %s, whose registration %s: %s: %v", name, result, filepath.Base(pending), err)
		}
		if result == "" {
			want, err := launcherDecodeTask(launcherTestRead(t, f.paths.Unit))
			if err != nil || !reflect.DeepEqual(manager.state.Definition, want) || want.Environment["PATH"] != f.env["PATH"] {
				t.Fatalf("installing %s left the task %+v: %v", name, manager.state.Definition, err)
			}
		} else if !strings.Contains(errs, "launcher install --write") {
			t.Fatalf("the refusal does not say how to go on: %s", errs)
		}
	}
	for _, step := range [][2]string{
		{"one", ""},
		{"two", "fails"}, {"two", ""}, // the same again
		{"one", "fails"}, {"two", ""}, // back to the task that is still there
		{"one", "is not answered"}, {"two", "fails"}, {"three", "fails"}, {"one", "fails"}, {"two", ""},
	} {
		install(step[0], step[1])
	}
	// An earlier version left no such file.
	install("one", "fails")
	if err := os.Remove(pending); err != nil {
		t.Fatal(err)
	}
	install("one", "")

	// A task that somebody has changed since is still theirs.
	install("three", "fails")
	manager.state.Definition.Environment = maps.Clone(manager.state.Definition.Environment)
	manager.state.Definition.Environment["PATH"] = `C:\custom`
	manager.failRegister, manager.calls = false, nil
	if code, _, errs := f.run(t, args...); code == 0 || !strings.Contains(errs, "preserve custom task") {
		t.Fatalf("custom task: exit %d: %s", code, errs)
	}
	if strings.Contains(strings.Join(manager.calls, "\n"), "register ") {
		t.Fatal("custom task overwritten")
	}
}

// Two upgrades that did not finish can leave a task that only the note of the first one
// knows. That is still vecnet's own task, also when setup has changed the configuration
// since or no repair is possible any more.
func TestLauncherWindowsInstallAfterUpgradesThatDidNotFinish(t *testing.T) {
	launcherWindowsInstallAfterUpgrades(t, "")
}
func TestLauncherWindowsInstallAfterUpgradesAndSetup(t *testing.T) {
	launcherWindowsInstallAfterUpgrades(t, "setup ran again")
}
func TestLauncherWindowsInstallAfterUpgradesWithAnotherPath(t *testing.T) {
	launcherWindowsInstallAfterUpgrades(t, "another PATH")
}
func launcherWindowsInstallAfterUpgrades(t *testing.T, then string) {
	t.Helper()
	localPolicyVersion(t, "0.3.1")
	f, a, manager, project, art := launcherWindowsRepairFixture(t, true, true)
	upgrade := func(version string) {
		t.Helper()
		localVersion = version
		launcherTestBinary(t, []byte("the program of "+version))
		if _, err := a.repairLauncherArtifact(project, art); err == nil {
			t.Fatalf("the upgrade to %s was not interrupted", version)
		}
	}
	manager.unanswered = true
	upgrade("0.3.2")
	registered := manager.state.Definition
	manager.unanswered, manager.failRegister = false, true
	upgrade("0.3.3")
	manager.failRegister = false
	if !reflect.DeepEqual(manager.state.Definition, registered) {
		t.Fatal("the scheduler does not have the task of the first upgrade")
	}
	switch then {
	case "setup ran again":
		if code, _, errs := f.run(t, append(slices.Clone(f.setup), "--force", "--model", "another/model", "--write")...); code != 0 {
			t.Fatal(errs)
		}
		upgrade("0.3.3")
	case "another PATH":
		f.env["PATH"] += `;C:\another`
	}
	var meta launcherManaged
	if err := json.Unmarshal(launcherTestRead(t, art.Path), &meta); err != nil {
		t.Fatal(err)
	}
	args := []string{"install", "--node", meta.Node, "--vecnet-bin", meta.PublicBin, "--source", launcherTestSource(t), "--write", "--start"}

	// The note has to be whole, and the task one of its two.
	pending := filepath.Join(filepath.Dir(art.Path), "repair-pending.json")
	raw := launcherTestRead(t, pending)
	for what, change := range map[string]func(){
		"another task": func() {
			manager.state.Definition.Environment = maps.Clone(registered.Environment)
			manager.state.Definition.Environment["PATH"] = `C:\custom`
		},
		"a changed note": func() {
			if err := os.WriteFile(pending, bytes.Replace(raw, []byte(`"was_active": true`), []byte(`"was_active": false`), 1), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		change()
		if code, _, errs := f.run(t, args...); code == 0 || !strings.Contains(errs, "preserve custom task") {
			t.Errorf("%s: exit %d: %s", what, code, errs)
		}
		manager.state.Definition = registered
		if err := os.WriteFile(pending, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if code, _, errs := f.run(t, args...); code != 0 {
		t.Fatal(errs)
	}
	want, err := launcherDecodeTask(launcherTestRead(t, f.paths.Unit))
	if err != nil || !reflect.DeepEqual(manager.state.Definition, want) || want.Environment["PATH"] != f.env["PATH"] || !manager.state.Active {
		t.Fatalf("not installed: %+v %v", manager.state, err)
	}
	if _, err := os.Stat(pending); !os.IsNotExist(err) {
		t.Fatalf("the upgrade is still pending: %v", err)
	}
}

// The same command would only start the launcher again that has just ended.
func TestLauncherWindowsInstallOfALauncherThatEnds(t *testing.T) {
	f, _, manager, args := launcherWindowsFixture(t, preparedLauncherNode)
	args = append(args, "--write")
	for _, tc := range []struct {
		err   error
		check bool
	}{{errLauncherEnded, true}, {launcherEndedError("ended before it was up"), true}, {errors.New("injected restart failure"), false}} {
		manager.restartErr, manager.waits = tc.err, tc.err == errLauncherEnded
		if manager.waits {
			manager.restartErr = nil // it was up for the check of its start
		}
		code, _, errs := f.run(t, append(slices.Clone(args), "--start")...)
		if code == 0 || !strings.Contains(errs, tc.err.Error()) || strings.Contains(errs, "without --start, and then vecnet --net 'launcher/test' launcher check") != tc.check || strings.Contains(errs, "so run the same launcher install --write command again") == tc.check {
			t.Errorf("exit %d: %s", code, errs)
		}
	}
	// What the advice says has to work while the task goes on.
	manager.restartErr, manager.state.Active, manager.state.Waiting = nil, true, true
	code, _, errs := f.run(t, args...)
	if code != 0 {
		t.Fatal(errs)
	}
	if !strings.Contains(errs, "is still running what it was started with") {
		t.Errorf("nothing says that the task still starts the old definition: %s", errs)
	}
	if code, _, errs := f.run(t, "check"); code != 0 {
		t.Fatal(errs)
	}
}

// The files take time to write, and the task may start or end meanwhile.
func TestLauncherWindowsInstallBesideATaskThatStartsOrEnds(t *testing.T) {
	f, _, manager, args := launcherWindowsFixture(t, preparedLauncherNode)
	for _, active := range []bool{false, true} {
		manager.state.Active, manager.flip = active, 2
		if code, _, errs := f.run(t, append(args, "--write")...); code != 0 {
			t.Errorf("the task was running: %t, and changed that: %s", active, errs)
		}
		if manager.state.Active == active {
			t.Errorf("installation took back that the task was started or ended")
		}
	}
}

// The task goes on while the script waits to start the launcher again, and that is no
// launcher that runs.
func TestLauncherWindowsLauncherThatDoesNotStayUp(t *testing.T) {
	localPolicyVersion(t, "0.2.8")
	f, a, manager, project, art := launcherWindowsRepairFixture(t, true, true)
	launcherTestBinary(t, []byte("the program of 0.2.8"))
	done, err := a.repairLauncherArtifact(project, art)
	if err != nil {
		t.Fatal(err)
	}
	manager.state.Waiting, manager.calls = true, nil
	if active, note := launcherWindowsTestStatus(t, f); active != "activating" || !strings.Contains(note, "about to be started again") {
		t.Errorf("status %s: %q", active, note)
	}
	if _, err := a.repairLauncherArtifact(project, done); err == nil || !strings.Contains(err.Error(), "does not stay up") || !strings.Contains(err.Error(), "launcher install --write --start") {
		t.Errorf("a repair without an upgrade: %v", err)
	}
	if calls := strings.Join(manager.calls, "\n"); strings.Contains(calls, "register ") || strings.Contains(calls, "restart ") {
		t.Errorf("task calls: %s", calls)
	}
	// While the task goes on, the scheduler does not know the code of the launcher.
	localVersion = "0.2.9"
	launcherTestBinary(t, []byte("the program of 0.2.9"))
	manager.waits = true
	if _, err := a.repairLauncherArtifact(project, done); err == nil || !strings.Contains(err.Error(), "it ended with an error, and its task starts it again") || strings.Contains(err.Error(), "with which code") {
		t.Errorf("an upgrade to a launcher that ends: %v", err)
	}
	manager.waits, manager.calls = false, nil
	// The next version may be the one that repairs it.
	localVersion = "0.3.0"
	launcherTestBinary(t, []byte("the program of 0.3.0"))
	if done, err = a.repairLauncherArtifact(project, done); err != nil || done.Version != "0.3.0" || strings.Count(strings.Join(manager.calls, "\n"), "restart ") != 1 {
		t.Errorf("not upgraded: %+v %v; task calls: %v", done, err, manager.calls)
	}
}

// Nothing starts a launcher that its user has stopped, so somebody has to say it.
func TestLauncherWindowsEnabledLauncherThatIsStoppedIsReported(t *testing.T) {
	f, a, manager, project, art := launcherWindowsRepairFixture(t, true, true)
	launcherTestBinary(t, []byte("a small program"))
	var notes []string
	a.repairNote = func(note string) { notes = append(notes, note) }
	done, err := a.repairLauncherArtifact(project, art)
	if err != nil || len(notes) != 0 {
		t.Fatalf("%v %q", err, notes)
	}
	for _, tc := range []struct{ active, enabled bool }{{true, true}, {false, false}, {false, true}} {
		manager.state.Active, manager.state.Enabled, manager.calls, notes = tc.active, tc.enabled, nil, nil
		if _, err := a.repairLauncherArtifact(project, done); err != nil {
			t.Fatal(err)
		}
		_, note := launcherWindowsTestStatus(t, f)
		for _, said := range []string{strings.Join(notes, "\n"), note} {
			if stopped := tc.enabled && !tc.active; strings.Contains(said, "is enabled but not running") != stopped || strings.Contains(said, "launcher install --write --start") != stopped {
				t.Errorf("%+v: %q", tc, said)
			}
		}
		if calls := strings.Join(manager.calls, "\n"); strings.Contains(calls, "register ") || strings.Contains(calls, "restart ") {
			t.Errorf("%+v: task calls: %s", tc, calls)
		}
	}
}

// The repair that ends a pending upgrade has its own words for a launcher that was
// stopped meanwhile. One that was down before the upgrade is only reported as such.
func TestLauncherWindowsStoppedLauncherIsReportedOnce(t *testing.T) {
	for wasActive, says := range map[bool]string{true: "stays stopped", false: "is enabled but not running"} {
		localPolicyVersion(t, "0.2.8")
		_, a, manager, project, art := launcherWindowsRepairFixture(t, wasActive, true)
		var notes []string
		a.repairNote = func(note string) { notes = append(notes, note) }
		localVersion = "0.2.9"
		launcherTestBinary(t, []byte("the program of 0.2.9"))
		manager.failRegister = true
		if _, err := a.repairLauncherArtifact(project, art); err == nil {
			t.Fatal("not interrupted")
		}
		manager.failRegister, manager.state.Active = false, false
		if done, err := a.repairLauncherArtifact(project, art); err != nil || done.Version != "0.2.9" {
			t.Fatalf("not upgraded: %+v %v", done, err)
		}
		if len(notes) != 1 || !strings.Contains(notes[0], says) || !strings.Contains(notes[0], "launcher install --write --start") {
			t.Errorf("the launcher ran before: %t; notes: %q", wasActive, notes)
		}
	}
}
func launcherWindowsTestStatus(t *testing.T, f launcherFixture) (active, note string) {
	t.Helper()
	code, out, errs := f.run(t, "status")
	var status struct{ Active, Note string }
	if err := json.Unmarshal([]byte(out), &status); code != 0 || err != nil {
		t.Fatalf("exit %d: %v %s", code, err, errs)
	}
	return status.Active, status.Note
}

// Windows starts no program with more than 32,767 characters, and the task has the PATH
// in its arguments. That has to be said before the files of a launcher are replaced.
func TestLauncherWindowsPathThatIsTooLongForTheTask(t *testing.T) {
	f, _, manager, args := launcherWindowsFixture(t, preparedLauncherNode)
	managed := filepath.Join(filepath.Dir(f.paths.Manifest), "managed.json")
	files := []string{f.paths.Unit, f.paths.Manifest, managed}
	before := map[string][]byte{}
	for _, path := range files {
		before[path] = launcherTestRead(t, path)
	}
	short := f.env["PATH"]
	f.env["PATH"] = strings.Repeat(`C:\Users\someone\AppData\Local\Programs\Tool\bin;`, 200)
	manager.calls = nil
	for _, more := range [][]string{nil, {"--write", "--start"}} {
		code, _, errs := f.run(t, append(slices.Clone(args), more...)...)
		if code == 0 || !strings.Contains(errs, fmt.Sprintf("the PATH, which has %d characters", len(f.env["PATH"]))) || !strings.Contains(errs, "launcher install --write from a shell with a shorter PATH") {
			t.Errorf("installation with %q: exit %d: %s", more, code, errs)
		}
	}
	for _, path := range files {
		if !bytes.Equal(before[path], launcherTestRead(t, path)) {
			t.Errorf("%s was replaced", filepath.Base(path))
		}
	}
	if len(manager.calls) != 0 {
		t.Errorf("task calls: %v", manager.calls)
	}

	// The script of a later version can be longer than the one that is installed.
	var meta launcherManaged
	if err := json.Unmarshal(before[managed], &meta); err != nil {
		t.Fatal(err)
	}
	if meta.Path != short {
		t.Fatal("not the PATH of the installation")
	}
	if _, err := launcherDesired(meta); err != nil {
		t.Fatal(err)
	}
	meta.Path = f.env["PATH"]
	if _, err := launcherDesired(meta); err == nil || !strings.Contains(err.Error(), "shorter PATH") {
		t.Errorf("a repair would register the task: %v", err)
	}

	// The last PATH that fits, and one character more.
	controller, err := launcherNativeTaskController(nil)
	if err != nil {
		t.Fatal(err)
	}
	length := func(n int) (int, error) {
		unit, err := launcherWindowsUnit(meta.Runtime, meta.ConfigPath, meta.VecnetConfig, meta.Home, strings.Repeat("p", n))
		if err != nil {
			t.Fatal(err)
		}
		def, err := launcherDecodeTask([]byte(unit))
		if err != nil {
			t.Fatal(err)
		}
		task := controller.(*launcherScheduler).definition(def)
		return len(`"` + task.Command + `" ` + task.Arguments + "\x00"), launcherTaskFits(unit)
	}
	n := sort.Search(1<<15, func(n int) bool { _, err := length(n + 1); return err != nil }) // the first refused is n+1
	if fits, err := length(n); err != nil || fits > 32767 {
		t.Errorf("a PATH of %d characters makes %d: %v", n, fits, err)
	}
	if over, err := length(n + 1); err == nil || over <= 32767 {
		t.Errorf("a PATH of %d characters makes %d: %v", n+1, over, err)
	}
	// It fits with the program of this installation. The first upgrade registers a
	// private copy, whose path is longer.
	if private := launcherPrivateBinary(meta.DataPath, meta.BinarySHA256); len(private) <= len(meta.Runtime.VecnetBin) {
		t.Fatalf("%s is not longer than %s", private, meta.Runtime.VecnetBin)
	}
	f.env["PATH"] = strings.Repeat("p", n)
	for _, more := range [][]string{nil, {"--write", "--start"}} {
		if code, _, errs := f.run(t, append(slices.Clone(args), more...)...); code == 0 || !strings.Contains(errs, "shorter PATH") {
			t.Errorf("an installation with %q that the next upgrade would refuse: exit %d: %s", more, code, errs)
		}
	}
	for _, path := range files {
		if !bytes.Equal(before[path], launcherTestRead(t, path)) {
			t.Errorf("%s was replaced", filepath.Base(path))
		}
	}
	if len(manager.calls) != 0 {
		t.Errorf("task calls: %v", manager.calls)
	}
}

// Each drift case is an independent root so native whole-root scheduling can
// place it without a many-fixture indivisible straggler. Assertions stay shared.
func TestLauncherWindowsRepairTakesOverWhetherTheTaskIsEnabled(t *testing.T) {
	launcherWindowsRepairOfADisabled(t, false, func(m *launcherFakeTasks) { m.failRegister = true })
}
func TestLauncherWindowsRepairLeavesAFailedRestartDisabled(t *testing.T) {
	launcherWindowsRepairOfADisabled(t, true, func(m *launcherFakeTasks) { m.failRestart = true })
}
func launcherWindowsRepairOfADisabled(t *testing.T, active bool, prepare func(*launcherFakeTasks)) {
	t.Helper()
	_, a, manager, project, art := launcherWindowsRepairFixture(t, active, true)
	prepare(manager)
	if _, err := a.repairLauncherArtifact(project, art); err == nil {
		t.Fatal("did not leave pending repair")
	}
	manager.failRegister, manager.failRestart = false, false
	manager.state.Active, manager.state.Enabled = false, false
	if _, err := a.repairLauncherArtifact(project, art); err != nil {
		t.Fatal(err)
	}
	if manager.state.Enabled || manager.state.Active {
		t.Fatalf("turned on again: %+v", manager.state)
	}
}
func TestLauncherWindowsRepairPendingDriftTask(t *testing.T) {
	launcherWindowsRepairPendingDrift(t, "task")
}
func TestLauncherWindowsRepairPendingDriftIntent(t *testing.T) {
	launcherWindowsRepairPendingDrift(t, "intent")
}
func TestLauncherWindowsRepairPendingDriftMetadata(t *testing.T) {
	launcherWindowsRepairPendingDrift(t, "metadata")
}
func TestLauncherWindowsRepairPendingDriftUnit(t *testing.T) {
	launcherWindowsRepairPendingDrift(t, "unit")
}
func TestLauncherWindowsRepairPendingDriftManifest(t *testing.T) {
	launcherWindowsRepairPendingDrift(t, "manifest")
}
func launcherWindowsRepairPendingDrift(t *testing.T, kind string) {
	t.Helper()
	f, a, manager, project, art := launcherWindowsRepairFixture(t, false, false)
	manager.failRegister = true
	if _, err := a.repairLauncherArtifact(project, art); err == nil {
		t.Fatal("did not leave pending repair")
	}
	manager.failRegister = false
	manager.calls = nil
	switch kind {
	case "task":
		manager.state.Definition.Executable = `C:\custom\node.exe`
	default:
		path := map[string]string{"intent": filepath.Join(filepath.Dir(art.Path), "repair-pending.json"), "metadata": art.Path, "unit": f.paths.Unit, "manifest": f.paths.Manifest}[kind]
		if err := os.WriteFile(path, []byte("custom pending\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	unit, manifest, meta := launcherTestRead(t, f.paths.Unit), launcherTestRead(t, f.paths.Manifest), launcherTestRead(t, art.Path)
	if _, err := a.repairLauncherArtifact(project, art); err == nil {
		t.Fatal("pending drift accepted")
	}
	if !bytes.Equal(unit, launcherTestRead(t, f.paths.Unit)) || !bytes.Equal(manifest, launcherTestRead(t, f.paths.Manifest)) || !bytes.Equal(meta, launcherTestRead(t, art.Path)) {
		t.Fatal("pending drift overwritten")
	}
	if strings.Contains(strings.Join(manager.calls, "\n"), "register ") || strings.Contains(strings.Join(manager.calls, "\n"), "restart ") {
		t.Fatal("drift activated task")
	}
}
func TestLauncherWindowsTaskHostRoundTripAndTamperRefusal(t *testing.T) {
	f := newLauncherFixture(t, "launcher")
	controller, err := launcherNativeTaskController(nil)
	if err != nil {
		t.Fatal(err)
	}
	scheduler := controller.(*launcherScheduler)
	raw, err := launcherWindowsUnit(launcherInstall{Node: `C:\Program Files\nodejs\node.exe`, Entry: filepath.Join(f.paths.Data, "runtime % & $ ' spaces", "main.ts"), VecnetBin: filepath.Join(f.env["HOME"], "vecnet.exe")}, f.paths.Config, f.env["VECNET_CONFIG"], f.env["HOME"], f.env["PATH"])
	if err != nil {
		t.Fatal(err)
	}
	def, err := launcherDecodeTask([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	task := scheduler.definition(def)
	got, err := scheduler.project(task)
	if err != nil || !reflect.DeepEqual(got, def) {
		t.Fatalf("host roundtrip: %+v %v", got, err)
	}
	for _, kind := range []string{"sid", "command", "description", "directory", "arguments", "host"} {
		t.Run(kind, func(t *testing.T) {
			changed := task
			switch kind {
			case "sid":
				changed.SID = "S-1-5-18"
			case "command":
				changed.Command = `C:\custom\powershell.exe`
			case "description":
				changed.Description = "unmanaged"
			case "directory":
				changed.Directory = filepath.Dir(task.Directory)
			case "arguments":
				changed.Arguments += " x"
			case "host":
				changed.Arguments = strings.TrimSuffix(task.Arguments, launcherEncodePowerShell(launcherTaskHost(def))) + launcherEncodePowerShell(launcherTaskHost(def)+"\nexit 0\n")
			}
			if _, err := scheduler.project(changed); err == nil {
				t.Fatal("accepted custom scheduler host")
			}
		})
	}
}

// The text that 0.2.5 to 0.3.0 put after the line with the definition.
func launcherTestEarlierHost(t *testing.T) string {
	t.Helper()
	return string(launcherTestRead(t, filepath.Join("testdata", "launcher-host-0.2.5.ps1")))
}

// A task keeps the script of the release that registered it, so inspection, repair
// and installation have to know that script too.
func TestLauncherWindowsTaskOfAnEarlierReleaseIsRecognized(t *testing.T) {
	f := newLauncherFixture(t, "launcher")
	controller, err := launcherNativeTaskController(nil)
	if err != nil {
		t.Fatal(err)
	}
	scheduler := controller.(*launcherScheduler)
	raw, err := launcherWindowsUnit(launcherInstall{Node: `C:\Program Files\nodejs\node.exe`, Entry: filepath.Join(f.paths.Data, "main.ts"), VecnetBin: filepath.Join(f.env["HOME"], "vecnet.exe")}, f.paths.Config, f.env["VECNET_CONFIG"], f.env["HOME"], f.env["PATH"])
	if err != nil {
		t.Fatal(err)
	}
	def, err := launcherDecodeTask([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	current := launcherTaskHost(def)
	data, _, _ := strings.Cut(current, "\n")
	earlier := launcherTestEarlierHost(t)
	with := func(script string) launcherSchedulerTask {
		task := scheduler.definition(def)
		task.Arguments = strings.TrimSuffix(task.Arguments, launcherEncodePowerShell(current)) + launcherEncodePowerShell(script)
		return task
	}
	if got, err := scheduler.project(with(data + "\n" + earlier)); err != nil || !reflect.DeepEqual(got, def) {
		t.Fatalf("the task of an earlier release: %+v %v", got, err)
	}
	for name, script := range map[string]string{
		"another word in a comment": data + "\n" + strings.Replace(earlier, "# Keep the job handle", "# Hold the job handle", 1),
		"another definition line":   strings.Replace(data, "='", "= '", 1) + "\n" + earlier,
		"something after it":        data + "\n" + earlier + "exit 0\n",
		"no script":                 data + "\n",
	} {
		if _, err := scheduler.project(with(script)); err == nil {
			t.Errorf("accepted a script with %s", name)
		}
	}
	moved := with(data + "\n" + earlier)
	moved.Directory = filepath.Dir(moved.Directory)
	if _, err := scheduler.project(moved); err == nil {
		t.Error("accepted an earlier script in another directory")
	}
}

// A changed script must not make vecnet refuse the tasks that it registered before.
func TestLauncherWindowsKnowsEveryReleasedHost(t *testing.T) {
	// Every text that a release has registered, oldest first, and then the current one.
	released := []string{
		"45f04ae3fb1d468f19165d5e7b64d0ef9d4241de45cb7f4db91eca719f59baa5", // 0.2.5 to 0.3.0
		"98829dedd116be3a9c1babaedfc0e418205e5d155337a3d3efe4cd132381a8b2", // starts the launcher again
	}
	if got := launcherHash([]byte(launcherTestEarlierHost(t))); got != released[0] {
		t.Fatalf("the fixture is not what 0.2.5 registered: %s", got)
	}
	current := launcherHash([]byte(launcherTaskScript()))
	if released[len(released)-1] != current {
		t.Errorf("the script of the launcher task changed to %s. Add this hash at the end of the list in this test. Replace the last one only if no release has it", current)
	}
	for _, hash := range released {
		if hash != current && !slices.Contains(launcherReleasedHosts, hash) {
			t.Errorf("tasks with the script %s would be refused; add this hash to launcherReleasedHosts", hash)
		}
	}
}

func TestLauncherWindowsUnregisteredProfileDiscovery(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	if err := platform.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	custom := filepath.Join(dir, "custom config", "vecnet.toml")
	env := map[string]string{"VECNET_CONFIG": custom}
	id := "p-0123456789abcdef"
	profile := filepath.Join(filepath.Dir(custom), "launcher", id)
	if err := platform.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	units, err := localWindowsProfileLauncherUnitsWith(home, func(k string) string { return env[k] })
	if err != nil || len(units) != 0 {
		t.Fatalf("setup-only profile treated as installed: %v %v", units, err)
	}
	target := filepath.Join(profile, "vecnet-launcher-"+id+".task.json")
	for _, publication := range []string{"install.json", "managed.json", "repair-pending.json", filepath.Base(target)} {
		t.Run(publication, func(t *testing.T) {
			file, err := platform.OpenFile(filepath.Join(profile, publication), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			file.WriteString("partial profile")
			file.Close()
			defer os.Remove(filepath.Join(profile, publication))
			got, err := localWindowsProfileLauncherUnitsWith(home, func(k string) string { return env[k] })
			if err != nil || !reflect.DeepEqual(got, []string{target}) {
				t.Fatalf("hidden partial installation: %v %v", got, err)
			}
		})
	}
}

// Regression for executable lookup authorizing Node --version before checking
// its DACL. This deliberately uses the real install entry point and asserts no
// command, publication or task mutation is reached on unsafe software paths.
func TestLauncherWindowsInstallRejectsUnsafeExecutableBeforeExecution(t *testing.T) {
	for _, kind := range []string{"node-file", "node-parent", "cli-file", "cli-parent", "node-hardlink"} {
		t.Run(kind, func(t *testing.T) {
			// Initial valid installation is setup, not cold-admission coverage.
			// Prepare this case's own mutable image; never mutate the job image.
			f, _, manager, args := launcherWindowsFixture(t, preparedMutableLauncherNode)
			var installed launcherInstall
			if err := launcherReadJSON(f.paths.Manifest, &installed); err != nil {
				t.Fatal(err)
			}
			path := installed.Node
			switch kind {
			case "node-parent":
				path = filepath.Dir(path)
			case "cli-file":
				path = installed.VecnetBin
			case "cli-parent":
				path = filepath.Dir(installed.VecnetBin)
			}
			if kind == "node-hardlink" {
				if err := os.Link(path, path+".link"); err != nil {
					t.Fatal(err)
				}
			} else {
				ptr, err := windows.UTF16PtrFromString(path)
				if err != nil {
					t.Fatal(err)
				}
				flags := uint32(windows.FILE_FLAG_OPEN_REPARSE_POINT)
				if strings.HasSuffix(kind, "parent") {
					flags |= windows.FILE_FLAG_BACKUP_SEMANTICS
				}
				handle, err := windows.CreateFile(ptr, windows.WRITE_DAC|windows.READ_CONTROL, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, flags, 0)
				if err != nil {
					t.Fatal(err)
				}
				sd, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;WD)")
				if err != nil {
					t.Fatal(err)
				}
				acl, _, err := sd.DACL()
				if err != nil {
					t.Fatal(err)
				}
				err = windows.SetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
				windows.CloseHandle(handle)
				if err != nil {
					t.Fatal(err)
				}
			}
			beforeUnit, beforeManifest := launcherTestRead(t, f.paths.Unit), launcherTestRead(t, f.paths.Manifest)
			manager.calls = nil
			if code, _, errs := f.run(t, append(args, "--write", "--start")...); code == 0 || !strings.Contains(errs, "unsafe launcher executable") {
				t.Fatalf("want executable trust rejection before Node version admission for %s, exit=%d: %s", kind, code, errs)
			}
			if len(manager.calls) != 0 {
				t.Fatalf("unsafe executable reached Task Scheduler: %v", manager.calls)
			}
			if !bytes.Equal(beforeUnit, launcherTestRead(t, f.paths.Unit)) || !bytes.Equal(beforeManifest, launcherTestRead(t, f.paths.Manifest)) {
				t.Fatal("unsafe executable published installation")
			}
		})
	}
}
func TestLauncherWindowsPinnedExecutableCannotBeReplacedOrWritten(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pinned executable")
	if err := platform.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "node.exe")
	file, err := platform.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700)
	if err != nil {
		t.Fatal(err)
	}
	file.WriteString("never execute")
	file.Close()
	release, err := launcherPinExecutable(path)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if file, err = os.OpenFile(path, os.O_WRONLY, 0); err == nil {
		file.Close()
		t.Fatal("validated executable was writable during execution window")
	}
	if err = os.Rename(path, path+".moved"); err == nil {
		t.Fatal("validated executable replaced during execution window")
	}
}
func TestLauncherWindowsStartupAcknowledgementRejectsStaleOrWrongGraph(t *testing.T) {
	f := newLauncherFixture(t, "launcher")
	raw, err := launcherWindowsUnit(launcherInstall{Node: `C:\Program Files\nodejs\node.exe`, Entry: filepath.Join(f.paths.Data, "main.ts"), VecnetBin: filepath.Join(f.env["HOME"], "vecnet.exe")}, f.paths.Config, f.env["VECNET_CONFIG"], f.env["HOME"], f.env["PATH"])
	if err != nil {
		t.Fatal(err)
	}
	def, err := launcherDecodeTask([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	request := launcherTaskStartRequest(def)
	ack := launcherStartAck{launcherStartRequest: request, PID: 123, HostPID: 456, HostCreated: "132400000000000000", Node: def.Executable, Entry: def.Args[1], Config: def.Args[4]}
	if !launcherAckMatches(ack, request, def) {
		t.Fatal("valid ack rejected")
	}
	for _, kind := range []string{"token", "definition", "task", "node", "entry", "config", "pid", "host", "created"} {
		t.Run(kind, func(t *testing.T) {
			changed := ack
			switch kind {
			case "token":
				changed.Token = launcherTempName("")
			case "definition":
				changed.DefinitionSHA256 = strings.Repeat("0", 64)
			case "task":
				changed.Task += "other"
			case "node":
				changed.Node = `C:\custom\node.exe`
			case "entry":
				changed.Entry += ".old"
			case "config":
				changed.Config += ".old"
			case "pid":
				changed.PID = 0
			case "host":
				changed.HostPID = 0
			case "created":
				changed.HostCreated = ""
			}
			if launcherAckMatches(changed, request, def) {
				t.Fatal("stale/wrong graph acknowledgement accepted")
			}
		})
	}
}

// Exercises the real scheduler/PowerShell/Node boundary, not the state fake.
// A loading module keeps scheduler state4 but is not a started runtime graph;
// a broken entry exits before ack. Neither may report successful activation.
func TestLauncherWindowsLiveStartupAcknowledgementFailures(t *testing.T) {
	if os.Getenv("VECNET_TEST_WINDOWS_LAUNCHER_TASK") != "1" {
		t.Skip("set VECNET_TEST_WINDOWS_LAUNCHER_TASK=1 for live negative startup tests")
	}
	for _, kind := range []string{"loading-module", "missing-entry", "early-exit", "stale-ack"} {
		t.Run(kind, func(t *testing.T) {
			ctl, err := launcherNativeTaskController(nil)
			if err != nil {
				t.Fatal(err)
			}
			scheduler := ctl.(*launcherScheduler)
			home := filepath.Join(t.TempDir(), "private host")
			if err = platform.MkdirAll(home, 0o700); err != nil {
				t.Fatal(err)
			}
			node, err := exec.LookPath("node.exe")
			if err != nil {
				t.Fatal(err)
			}
			bin, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			profile := filepath.Join(home, "p-"+launcherHash([]byte(home))[:16])
			if err = platform.MkdirAll(profile, 0o700); err != nil {
				t.Fatal(err)
			}
			entry := filepath.Join(profile, "entry.mjs")
			body := "setInterval(()=>{},1000);"
			switch kind {
			case "loading-module":
				body = "await new Promise(()=>setInterval(()=>{},1000));"
			case "early-exit":
				body = "setTimeout(()=>process.exit(0),100);"
			}
			if kind != "missing-entry" {
				if err = os.WriteFile(entry, []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			raw, err := launcherWindowsUnit(launcherInstall{Node: node, Entry: entry, VecnetBin: bin}, filepath.Join(profile, "config.json"), filepath.Join(profile, "vecnet.toml"), home, os.Getenv("PATH"))
			if err != nil {
				t.Fatal(err)
			}
			def, err := launcherDecodeTask([]byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				script := fmt.Sprintf("$s=New-Object -ComObject Schedule.Service;$s.Connect();$f=$s.GetFolder('\\');try{$t=$f.GetTask('%s');$t.Stop(0);$f.DeleteTask('%s',0)}catch{}", def.Name, def.Name)
				cmd := exec.Command(scheduler.powershell, "-NoLogo", "-NoProfile", "-NonInteractive", "-WindowStyle", "Hidden", "-EncodedCommand", launcherEncodePowerShell(script))
				platform.Background(cmd)
				if out, e := cmd.CombinedOutput(); e != nil {
					t.Errorf("cleanup: %v %s", e, out)
				}
			})
			if err = scheduler.Register(context.Background(), def, false); err != nil {
				t.Fatal(err)
			}
			if kind == "stale-ack" {
				// A state4 runtime from a previous start must not satisfy a new token.
				if err = scheduler.Restart(context.Background(), def.Name); err != nil {
					t.Fatal(err)
				}
				reply, err := scheduler.inspect(context.Background(), def.Name)
				if err != nil {
					t.Fatal(err)
				}
				root, err := launcherOpenDir(profile, profile, false)
				if err != nil {
					t.Fatal(err)
				}
				defer root.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				if err = scheduler.waitForStart(ctx, reply, launcherTaskStartRequest(def), def, root); err == nil {
					t.Fatal("stale ack satisfied fresh token")
				}
			} else {
				ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
				defer cancel()
				if err = scheduler.Restart(ctx, def.Name); err == nil {
					t.Fatal("state4/broken runtime falsely reported started")
				}
			}
		})
	}
}

// launcherLateTasks applies a lost registration right before the Nth Inspect call.
type launcherLateTasks struct {
	*launcherFakeTasks
	lose        bool
	late        *launcherTaskDefinition
	lateEnabled bool
	at          int
}

func (l *launcherLateTasks) Inspect(ctx context.Context, name string) (launcherTaskState, error) {
	if l.late != nil {
		if l.at--; l.at == 0 {
			l.state.Exists, l.state.Definition, l.state.Enabled, l.late = true, *l.late, l.lateEnabled, nil
		}
	}
	return l.launcherFakeTasks.Inspect(ctx, name)
}

func (l *launcherLateTasks) Register(ctx context.Context, def launcherTaskDefinition, enabled bool) error {
	if l.lose {
		d := def
		l.late, l.lateEnabled = &d, enabled
		return errors.New("injected: no answer after 20 s")
	}
	return l.launcherFakeTasks.Register(ctx, def, enabled)
}

// A lost registration applied late during the next installation must not lock out
// later installations, whether or not a task existed before, while foreign tasks
// remain refused.
func TestLauncherWindowsInstallSurvivesLateRegistration(t *testing.T) {
	const id = "p-0123456789abcdef"
	makePaths := func(t *testing.T) (launcherPaths, *app, string) {
		t.Helper()
		home := filepath.Join(t.TempDir(), "home")
		dir := filepath.Join(home, ".config", "vecnet", "launcher", id)
		if err := platform.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		p := launcherPaths{
			Name:     "launch",
			Config:   filepath.Join(dir, "config.json"),
			Manifest: filepath.Join(dir, "install.json"),
			Unit:     filepath.Join(dir, "vecnet-launcher-"+id+".task.json"),
			Data:     filepath.Join(home, ".local", "share", "vecnet-launcher"),
		}
		a := &app{ctx: context.Background(), getenv: func(string) string { return "" }, stdout: io.Discard, stderr: io.Discard}
		return p, a, home
	}
	unitFor := func(t *testing.T, p launcherPaths, home, tag string) ([]byte, launcherTaskDefinition) {
		t.Helper()
		m := launcherInstall{
			Node:      filepath.Join(home, "node.exe"),
			Entry:     filepath.Join(p.Data, "snapshots", strings.Repeat("a", 64), "connectors", "launcher", "src", "main.ts"),
			VecnetBin: filepath.Join(home, "vecnet.exe"),
			Source:    "embedded",
			Snapshot:  filepath.Join(p.Data, "snapshots", strings.Repeat("a", 64)),
		}
		raw, err := launcherWindowsUnit(m, p.Config, filepath.Join(home, ".config", "vecnet", "config.toml"), home, `C:\tools;C:\`+tag)
		if err != nil {
			t.Fatal(err)
		}
		def, err := launcherDecodeTask([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		return []byte(raw), def
	}
	installStep := func(t *testing.T, a *app, p launcherPaths, raw []byte) error {
		t.Helper()
		apply, err := a.launcherWindowsPrepareInstall(p, raw, true, false)
		if err != nil {
			return err
		}
		root, err := launcherOpenDir(filepath.Dir(p.Unit), filepath.Dir(p.Unit), false)
		if err != nil {
			t.Fatal(err)
		}
		err = launcherAtomicWrite(root, filepath.Base(p.Unit), raw)
		root.Close()
		if err != nil {
			t.Fatal(err)
		}
		return apply()
	}

	for _, exists := range []bool{false, true} {
		for _, at := range []int{1, 2, 3} {
			for _, nextSame := range []bool{true, false} {
				name := fmt.Sprintf("exists=%t/at=%d/same=%t", exists, at, nextSame)
				t.Run(name, func(t *testing.T) {
					p, a, home := makePaths(t)
					mgr := &launcherFakeTasks{}
					late := &launcherLateTasks{launcherFakeTasks: mgr}
					orig := newLauncherTaskController
					newLauncherTaskController = func(*app) (launcherTaskController, error) { return late, nil }
					t.Cleanup(func() { newLauncherTaskController = orig })

					if exists {
						raw0, _ := unitFor(t, p, home, "zero")
						if err := installStep(t, a, p, raw0); err != nil {
							t.Fatalf("initial install: %v", err)
						}
					}

					raw1, _ := unitFor(t, p, home, "one")
					raw2, def2 := unitFor(t, p, home, "two")
					raw3, def3 := unitFor(t, p, home, "three")

					late.lose, late.at = true, at
					if err := installStep(t, a, p, raw1); err == nil {
						t.Fatal("lost registration reported success")
					}
					late.lose = false
					err2 := installStep(t, a, p, raw2)
					if at == 1 && err2 != nil {
						t.Fatalf("at=1 install two failed: %v", err2)
					}
					if at > 1 && err2 == nil {
						t.Fatalf("at=%d install two did not notice late registration", at)
					}

					followRaw, followDef := raw2, def2
					if !nextSame {
						followRaw, followDef = raw3, def3
					}
					if err := installStep(t, a, p, followRaw); err != nil {
						t.Fatalf("follow-up install refused: %v", err)
					}
					if !mgr.state.Exists || !reflect.DeepEqual(mgr.state.Definition, followDef) {
						t.Fatalf("task not updated to follow-up: %+v", mgr.state.Definition)
					}
				})
			}
		}
	}

	t.Run("refuses custom task never written by vecnet", func(t *testing.T) {
		p, a, home := makePaths(t)
		mgr := launcherUseFakeTasks(t)
		raw1, _ := unitFor(t, p, home, "one")
		if err := installStep(t, a, p, raw1); err != nil {
			t.Fatal(err)
		}
		raw2, _ := unitFor(t, p, home, "two")
		mgr.failRegister = true
		if err := installStep(t, a, p, raw2); err == nil {
			t.Fatal("expected failure")
		}
		// Replace the live task with a definition vecnet never wrote.
		_, foreign := unitFor(t, p, home, "custom-never-written")
		mgr.state.Definition = foreign
		mgr.failRegister = false
		mgr.calls = nil
		raw3, _ := unitFor(t, p, home, "three")
		if err := installStep(t, a, p, raw3); err == nil || !strings.Contains(err.Error(), "preserve custom task") {
			t.Fatalf("foreign task not refused: %v", err)
		}
		if strings.Contains(strings.Join(mgr.calls, "\n"), "register ") {
			t.Fatalf("foreign task overwritten: %v", mgr.calls)
		}
	})

	t.Run("known holds only carried-over definitions, never live or new", func(t *testing.T) {
		for _, exists := range []bool{false, true} {
			t.Run(fmt.Sprintf("exists=%t", exists), func(t *testing.T) {
				p, a, home := makePaths(t)
				mgr := launcherUseFakeTasks(t)
				var def0 launcherTaskDefinition
				if exists {
					var raw0 []byte
					raw0, def0 = unitFor(t, p, home, "zero")
					if err := installStep(t, a, p, raw0); err != nil {
						t.Fatalf("initial install: %v", err)
					}
				}
				mgr.failRegister = true
				raw1, def1 := unitFor(t, p, home, "one")
				if err := installStep(t, a, p, raw1); err == nil {
					t.Fatal("first failed install unexpectedly succeeded")
				}
				pendingPath := filepath.Join(filepath.Dir(p.Unit), launcherInstallPendingFile)
				rawPending1 := launcherTestRead(t, pendingPath)
				if strings.Contains(string(rawPending1), `"known"`) {
					t.Fatalf("single failed install wrote \"known\":\n%s", rawPending1)
				}
				var p1 launcherInstallPending
				if err := json.Unmarshal(rawPending1, &p1); err != nil {
					t.Fatal(err)
				}
				if len(p1.Known) != 0 || !reflect.DeepEqual(p1.New, def1) || (exists && !reflect.DeepEqual(p1.Live, def0)) {
					t.Fatalf("unexpected first pending note: known=%d", len(p1.Known))
				}

				// Second failed install carries over def1 in Known without duplicating Live or New.
				raw2, def2 := unitFor(t, p, home, "two")
				if err := installStep(t, a, p, raw2); err == nil {
					t.Fatal("second failed install unexpectedly succeeded")
				}
				var p2 launcherInstallPending
				if err := json.Unmarshal(launcherTestRead(t, pendingPath), &p2); err != nil {
					t.Fatal(err)
				}
				if len(p2.Known) != 1 || !reflect.DeepEqual(p2.Known[0], def1) {
					t.Fatalf("expected only def1 carried over in Known, got %d entries", len(p2.Known))
				}
				if slices.ContainsFunc(p2.Known, func(d launcherTaskDefinition) bool {
					return reflect.DeepEqual(d, p2.New) || (exists && reflect.DeepEqual(d, p2.Live))
				}) {
					t.Fatal("pending.Known duplicated Live or New")
				}
				if !reflect.DeepEqual(p2.New, def2) {
					t.Fatal("pending.New was not updated to def2")
				}
			})
		}
	})

	t.Run("bounds carried-over definitions", func(t *testing.T) {
		p, a, home := makePaths(t)
		mgr := launcherUseFakeTasks(t)
		mgr.failRegister = true
		var defs []launcherTaskDefinition
		for i := range launcherInstallPendingMax + 4 {
			raw, def := unitFor(t, p, home, fmt.Sprintf("try-%d", i))
			defs = append(defs, def)
			if err := installStep(t, a, p, raw); err == nil {
				t.Fatalf("try %d unexpectedly succeeded", i)
			}
		}
		pendingPath := filepath.Join(filepath.Dir(p.Unit), launcherInstallPendingFile)
		var pending launcherInstallPending
		if err := json.Unmarshal(launcherTestRead(t, pendingPath), &pending); err != nil {
			t.Fatal(err)
		}
		all := pending.definitions(defs[0].Name)
		if len(all) != launcherInstallPendingMax {
			t.Fatalf("total definitions=%d, want bound %d", len(all), launcherInstallPendingMax)
		}
		if len(pending.Known) != launcherInstallPendingMax-1 {
			t.Fatalf("pending.Known has %d entries, want %d (carried-over only)", len(pending.Known), launcherInstallPendingMax-1)
		}
		if slices.ContainsFunc(pending.Known, func(d launcherTaskDefinition) bool { return reflect.DeepEqual(d, pending.New) }) {
			t.Fatal("pending.Known duplicated pending.New")
		}
		// Newest definition is pending.New and recognized; the oldest evicted one is no longer carried.
		if !reflect.DeepEqual(pending.New, defs[len(defs)-1]) || !slices.ContainsFunc(all, func(d launcherTaskDefinition) bool { return reflect.DeepEqual(d, defs[len(defs)-1]) }) {
			t.Fatal("newest definition missing from pending note")
		}
		if slices.ContainsFunc(all, func(d launcherTaskDefinition) bool { return reflect.DeepEqual(d, defs[0]) }) {
			t.Fatal("oldest definition was not evicted past bound")
		}
	})

	t.Run("reads legacy install-pending.json without known", func(t *testing.T) {
		for _, pickNew := range []bool{false, true} {
			p, a, home := makePaths(t)
			mgr := launcherUseFakeTasks(t)
			_, defLive := unitFor(t, p, home, "legacy-live")
			_, defNew := unitFor(t, p, home, "legacy-new")
			legacy := struct {
				Schema int                    `json:"schema"`
				Live   launcherTaskDefinition `json:"live"`
				New    launcherTaskDefinition `json:"new"`
			}{1, defLive, defNew}
			root, err := launcherOpenDir(filepath.Dir(p.Unit), filepath.Dir(p.Unit), false)
			if err != nil {
				t.Fatal(err)
			}
			err = launcherDurableWrite(root, launcherInstallPendingFile, launcherManagedJSON(legacy), 0o600)
			root.Close()
			if err != nil {
				t.Fatal(err)
			}
			live := defLive
			if pickNew {
				live = defNew
			}
			mgr.state = launcherTaskState{Exists: true, Enabled: true, Definition: live}
			rawNext, defNext := unitFor(t, p, home, "after-legacy")
			if err := installStep(t, a, p, rawNext); err != nil {
				t.Fatalf("pickNew=%t: install after legacy pending note failed: %v", pickNew, err)
			}
			if !reflect.DeepEqual(mgr.state.Definition, defNext) {
				t.Fatalf("pickNew=%t: task not updated: %+v", pickNew, mgr.state.Definition)
			}
		}
	})
}

// launcherTestStandInScheduler creates a native launcherScheduler backed by a
// stand-in command function and private copies of the current executable so
// executable pinning works without touching Task Scheduler or Node.
func launcherTestStandInScheduler(t *testing.T) (*launcherScheduler, launcherTaskDefinition, string) {
	t.Helper()
	const id = "p-0123456789abcdef"
	controller, err := launcherNativeTaskController(nil)
	if err != nil {
		t.Fatal(err)
	}
	scheduler := controller.(*launcherScheduler)
	home := filepath.Join(t.TempDir(), "home")
	dir := filepath.Join(home, ".config", "vecnet", "launcher", id)
	if err := platform.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	copyPrivate := func(name string) string {
		dst := filepath.Join(home, name)
		f, err := platform.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
		if err != nil {
			t.Fatal(err)
		}
		src, err := os.Open(exe)
		if err != nil {
			f.Close()
			t.Fatal(err)
		}
		_, err = copyFixtureImage(f, src)
		src.Close()
		if err2 := f.Close(); err == nil {
			err = err2
		}
		if err != nil {
			t.Fatal(err)
		}
		return dst
	}
	nodeExe := copyPrivate("node.exe")
	vecnetExe := copyPrivate("vecnet.exe")
	m := launcherInstall{
		Node:      nodeExe,
		Entry:     filepath.Join(home, ".local", "share", "vecnet-launcher", "snapshots", strings.Repeat("a", 64), "connectors", "launcher", "src", "main.ts"),
		VecnetBin: vecnetExe,
		Source:    "embedded",
		Snapshot:  filepath.Join(home, ".local", "share", "vecnet-launcher", "snapshots", strings.Repeat("a", 64)),
	}
	raw, err := launcherWindowsUnit(m, filepath.Join(dir, "config.json"), filepath.Join(home, ".config", "vecnet", "config.toml"), home, `C:\tools`)
	if err != nil {
		t.Fatal(err)
	}
	def, err := launcherDecodeTask([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return scheduler, def, dir
}

// Register and Restart go by the last look, because each one starts a PowerShell. The
// scheduler script compares its XML with the task before it changes anything, as the
// stand-in here does. A task that starts or ends meanwhile has the same XML.
func TestLauncherWindowsSchedulerComparesXMLNotState(t *testing.T) {
	ctx := context.Background()
	errRestartReached := errors.New("stand-in restart reached")

	for _, tc := range []struct {
		name               string
		firstState, second int
		changeXML          bool
		tamperTask         bool
	}{
		{"ends between looks (4->3)", 4, 3, false, false},
		{"starts between looks (3->4)", 3, 4, false, false},
		{"XML changed with same state", 4, 4, true, false},
		{"somebody else's definition at the first look", 4, 4, false, true},
	} {
		t.Run("Register/"+tc.name, func(t *testing.T) {
			scheduler, def, _ := launcherTestStandInScheduler(t)
			task := scheduler.definition(def)
			reply := launcherSchedulerReply{Exists: true, Safe: true, Enabled: true, State: tc.firstState, XML: "<task>v1</task>", Task: task}
			var ops []string
			scheduler.run = func(_ context.Context, op string, got launcherSchedulerTask, expected string, enabled bool) (launcherSchedulerReply, error) {
				ops = append(ops, op)
				switch op {
				case "inspect":
					return reply, nil
				case "register":
					if expected != reply.XML {
						return launcherSchedulerReply{}, fmt.Errorf("expected XML %q, got %q", reply.XML, expected)
					}
					return launcherSchedulerReply{Exists: true, Safe: true, Enabled: enabled, State: reply.State, XML: "<task>v2</task>", Task: got}, nil
				default:
					return launcherSchedulerReply{}, fmt.Errorf("unexpected op %s", op)
				}
			}

			if tc.tamperTask {
				reply.Task.Description = "edited by somebody else"
			}
			if _, err := scheduler.Inspect(ctx, def.Name); (err != nil) != tc.tamperTask {
				t.Fatalf("Inspect: %v", err)
			}
			reply.State = tc.second
			if tc.changeXML {
				reply.XML = "<task>edited</task>"
			}
			err := scheduler.Register(ctx, def, true)
			if tc.changeXML || tc.tamperTask {
				if err == nil {
					t.Fatal("Register accepted changed/tampered task")
				}
				if tc.tamperTask && slices.Contains(ops, "register") {
					t.Fatalf("Register asked to overwrite somebody else's task: %v", ops)
				}
				return
			}
			if err != nil {
				t.Fatalf("Register refused state change %d->%d with unchanged XML: %v", tc.firstState, tc.second, err)
			}
			if !slices.Equal(ops, []string{"inspect", "register"}) {
				t.Fatalf("calls of the scheduler: %v", ops)
			}
			// What Register answered is the last look for a restart.
			var sent []string
			scheduler.run = func(_ context.Context, op string, _ launcherSchedulerTask, expected string, _ bool) (launcherSchedulerReply, error) {
				sent = append(sent, op, expected)
				return launcherSchedulerReply{}, errRestartReached
			}
			if err := scheduler.Restart(ctx, def.Name); !errors.Is(err, errRestartReached) || !slices.Equal(sent, []string{"restart", "<task>v2</task>"}) {
				t.Fatalf("Restart behind Register: %v, sent %q", err, sent)
			}
		})

		t.Run("Restart/"+tc.name, func(t *testing.T) {
			scheduler, def, _ := launcherTestStandInScheduler(t)
			task := scheduler.definition(def)
			reply := launcherSchedulerReply{Exists: true, Safe: true, Enabled: true, State: tc.firstState, XML: "<task>v1</task>", Task: task}
			var ops []string
			scheduler.run = func(_ context.Context, op string, _ launcherSchedulerTask, expected string, _ bool) (launcherSchedulerReply, error) {
				ops = append(ops, op)
				switch op {
				case "inspect":
					return reply, nil
				case "restart":
					if expected != reply.XML {
						return launcherSchedulerReply{}, fmt.Errorf("expected XML %q, got %q", reply.XML, expected)
					}
					return launcherSchedulerReply{}, errRestartReached
				default:
					return launcherSchedulerReply{}, fmt.Errorf("unexpected op %s", op)
				}
			}

			if tc.tamperTask {
				reply.Task.Description = "edited by somebody else"
			}
			if _, err := scheduler.Inspect(ctx, def.Name); (err != nil) != tc.tamperTask {
				t.Fatalf("Inspect: %v", err)
			}
			reply.State = tc.second
			if tc.changeXML {
				reply.XML = "<task>edited</task>"
			}
			err := scheduler.Restart(ctx, def.Name)
			if tc.changeXML || tc.tamperTask {
				if err == nil || errors.Is(err, errRestartReached) {
					t.Fatalf("Restart accepted changed/tampered task: %v", err)
				}
				if tc.tamperTask && slices.Contains(ops, "restart") {
					t.Fatalf("Restart asked to restart somebody else's task: %v", ops)
				}
				return
			}
			if !errors.Is(err, errRestartReached) {
				t.Fatalf("Restart refused state change %d->%d with unchanged XML: %v", tc.firstState, tc.second, err)
			}
			if !slices.Equal(ops, []string{"inspect", "restart"}) {
				t.Fatalf("calls of the scheduler: %v", ops)
			}
		})
	}
}

// Inspect must report Waiting when the scheduled task is running its host script
// while the last acknowledged launcher child has ended, and not otherwise.
func TestLauncherWindowsSchedulerInspectReportsWaiting(t *testing.T) {
	ctx := context.Background()
	scheduler, def, dir := launcherTestStandInScheduler(t)
	hostPID := uint32(os.Getpid())
	hostCreated := procStart(int(hostPID))
	if hostCreated == "" {
		t.Fatal("could not read current process start time")
	}

	// Start and reap a short-lived child so we have a real exited PID.
	child := exec.Command("cmd.exe", "/c", "exit", "0")
	platform.Background(child)
	if err := child.Run(); err != nil {
		t.Fatalf("spawn exited child: %v", err)
	}
	deadPID := uint32(child.Process.Pid)

	writeAck := func(ack launcherStartAck) {
		t.Helper()
		root, err := launcherOpenDir(dir, dir, false)
		if err != nil {
			t.Fatal(err)
		}
		err = launcherDurableWrite(root, "launcher-active.json", launcherManagedJSON(ack), 0o600)
		root.Close()
		if err != nil {
			t.Fatal(err)
		}
	}

	task := scheduler.definition(def)
	var reply launcherSchedulerReply
	scheduler.run = func(_ context.Context, op string, _ launcherSchedulerTask, _ string, _ bool) (launcherSchedulerReply, error) {
		if op != "inspect" {
			return launcherSchedulerReply{}, fmt.Errorf("unexpected op %s", op)
		}
		return reply, nil
	}

	baseAck := launcherStartAck{
		launcherStartRequest: launcherTaskStartRequest(def),
		HostPID:              hostPID,
		HostCreated:          hostCreated,
		Node:                 def.Executable,
		Entry:                def.Args[1],
		Config:               def.Args[4],
	}

	t.Run("waiting after acknowledged child ended", func(t *testing.T) {
		ack := baseAck
		ack.PID = deadPID
		writeAck(ack)
		reply = launcherSchedulerReply{Exists: true, Safe: true, Enabled: true, State: 4, XML: "<task/>", Task: task, EnginePID: hostPID, Instance: "{1}"}
		state, err := scheduler.Inspect(ctx, def.Name)
		if err != nil {
			t.Fatalf("Inspect: %v", err)
		}
		if !state.Exists || !state.Active || !state.Waiting {
			t.Fatalf("expected Exists=true Active=true Waiting=true, got %+v", state)
		}
	})

	t.Run("not waiting while acknowledged child runs", func(t *testing.T) {
		ack := baseAck
		ack.PID = hostPID
		writeAck(ack)
		reply = launcherSchedulerReply{Exists: true, Safe: true, Enabled: true, State: 4, XML: "<task/>", Task: task, EnginePID: hostPID, Instance: "{1}"}
		state, err := scheduler.Inspect(ctx, def.Name)
		if err != nil {
			t.Fatalf("Inspect: %v", err)
		}
		if !state.Exists || !state.Active || state.Waiting {
			t.Fatalf("expected Exists=true Active=true Waiting=false, got %+v", state)
		}
	})

	t.Run("not waiting when task is not running", func(t *testing.T) {
		ack := baseAck
		ack.PID = deadPID
		writeAck(ack)
		reply = launcherSchedulerReply{Exists: true, Safe: true, Enabled: true, State: 3, XML: "<task/>", Task: task, EnginePID: 0}
		state, err := scheduler.Inspect(ctx, def.Name)
		if err != nil {
			t.Fatalf("Inspect: %v", err)
		}
		if !state.Exists || state.Active || state.Waiting {
			t.Fatalf("expected Exists=true Active=false Waiting=false, got %+v", state)
		}
	})

	t.Run("not waiting when engine PID differs from ack host", func(t *testing.T) {
		ack := baseAck
		ack.PID = deadPID
		writeAck(ack)
		reply = launcherSchedulerReply{Exists: true, Safe: true, Enabled: true, State: 4, XML: "<task/>", Task: task, EnginePID: deadPID, Instance: "{1}"}
		state, err := scheduler.Inspect(ctx, def.Name)
		if err != nil {
			t.Fatalf("Inspect: %v", err)
		}
		if !state.Exists || !state.Active || state.Waiting {
			t.Fatalf("expected Exists=true Active=true Waiting=false, got %+v", state)
		}
	})
}

// On Windows, Task Scheduler does not report a PID (PID == 0). When Restart fails
// while the task is still active (e.g. startup acknowledgement timed out), repair
// must keep Restarting=true so the next repair brings the launcher back if the task
// then exits, and must drop Unasked without emitting a notice since it cannot tell
// whether the old task stopped. When the task is no longer active after the error,
// an overdue unasked notice is emitted once.
func TestLauncherWindowsFailedRestartWhileActiveKeepsRestarting(t *testing.T) {
	for _, tc := range []struct {
		name            string
		overdue         bool
		ends, waits     bool
		laterVersion    bool
		wantUnaskedPass int
	}{
		{"plain active then exits, same version", false, false, false, false, 0},
		{"plain active then exits, later version", false, false, false, true, 0},
		{"overdue active drops unasked silently", true, false, false, true, 0},
		{"overdue stopped reports unasked once", true, true, false, true, 1},
		{"overdue waiting reports unasked once", true, false, true, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			localPolicyVersion(t, "0.2.8")
			f, a, mgr, project, art := launcherWindowsRepairFixture(t, true, true)
			localVersion = "0.3.0"

			var unasked []launcherUnasked
			a.repairUnasked = func(u launcherUnasked) { unasked = append(unasked, u) }

			if tc.overdue {
				root, err := launcherOpenDir(filepath.Dir(art.Path), filepath.Dir(art.Path), false)
				if err != nil {
					t.Fatal(err)
				}
				oldDefer := launcherDeferred{
					Schema:   1,
					At:       time.Now().Add(-launcherDeferral - time.Minute),
					Sessions: -1,
					Why:      "this version does not say how many",
					Since:    time.Now().Add(-launcherUnknownLimit - time.Hour),
				}
				err = launcherDurableWrite(root, launcherDeferredFile, launcherManagedJSON(oldDefer), 0o600)
				root.Close()
				if err != nil {
					t.Fatal(err)
				}
				oldSpeak := launcherSpeakLimit
				launcherSpeakLimit = 0
				t.Cleanup(func() { launcherSpeakLimit = oldSpeak })
			} else {
				if err := platform.MkdirAll(f.paths.State, 0o700); err != nil {
					t.Fatal(err)
				}
				sroot, err := launcherOpenDir(f.paths.State, f.paths.State, false)
				if err != nil {
					t.Fatal(err)
				}
				st := launcherSessions{
					Schema:       1,
					PID:          os.Getpid(),
					ProcessStart: procStart(os.Getpid()),
					StartedAt:    time.Now().UnixMilli(),
					WrittenAt:    time.Now().UnixMilli(),
					Sessions:     0,
				}
				err = launcherDurableWrite(sroot, launcherStatusFile, launcherManagedJSON(st), 0o600)
				sroot.Close()
				if err != nil {
					t.Fatal(err)
				}
			}

			mgr.ends = tc.ends
			mgr.waits = tc.waits
			mgr.restartErr = errors.New("launcher startup acknowledgement pending: context deadline exceeded")
			if _, err := a.repairLauncherArtifactFor(project, art, true); err == nil {
				t.Fatal("pass 1 unexpectedly succeeded")
			}

			var intent launcherRepairIntent
			if err := json.Unmarshal(launcherTestRead(t, filepath.Join(filepath.Dir(art.Path), "repair-pending.json")), &intent); err != nil {
				t.Fatal(err)
			}
			if !intent.Restarting {
				t.Fatalf("pass 1 cleared Restarting with PID=0: Restarting=%t Unasked=%q", intent.Restarting, intent.Unasked)
			}
			if intent.Unasked != "" {
				t.Fatalf("pass 1 kept Unasked=%q", intent.Unasked)
			}
			if len(unasked) != tc.wantUnaskedPass {
				t.Fatalf("pass 1 emitted %d unasked notices, want %d: %+v", len(unasked), tc.wantUnaskedPass, unasked)
			}

			// The new task now exits before acknowledging (State=3: Active=false, Waiting=false).
			mgr.restartErr = nil
			mgr.ends, mgr.waits = false, false
			mgr.state.Active, mgr.state.Waiting = false, false

			wantVer := "0.3.0"
			if tc.laterVersion {
				wantVer = "0.3.1"
				launcherTestBinary(t, []byte("the program of 0.3.1"))
				localVersion = wantVer
			}
			done, err := a.repairLauncherArtifactFor(project, art, true)
			if err != nil || done.Version != wantVer {
				t.Fatalf("pass 2 failed: %+v %v", done, err)
			}
			if !mgr.state.Active || !mgr.state.Enabled {
				t.Fatalf("pass 2 did not bring launcher back: active=%t enabled=%t", mgr.state.Active, mgr.state.Enabled)
			}
			if len(unasked) != tc.wantUnaskedPass {
				t.Fatalf("pass 2 emitted extra unasked notice: got %d, want %d: %+v", len(unasked), tc.wantUnaskedPass, unasked)
			}
		})
	}
}

// On Windows, launcherPruneTempFiles checks file ownership, DACL, and hard links
// through platform.CheckPath. Verify that stale vecnet temp files are removed on
// both upgrade and steady-state repairs while recent, unrelated, hard-linked, and
// non-private files are left alone.
func TestLauncherWindowsRepairPrunesStaleTempFiles(t *testing.T) {
	localPolicyVersion(t, "0.2.8")
	_, a, _, project, art := launcherWindowsRepairFixture(t, false, false)
	localVersion = "0.3.0"

	managedDir := filepath.Dir(art.Path)
	historyDir := filepath.Join(managedDir, "repair-history")
	if err := platform.MkdirAll(historyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-2 * time.Hour)
	recentTime := time.Now().Add(-30 * time.Minute)
	writePrivate := func(dir, name string, when time.Time) string {
		t.Helper()
		root, err := launcherOpenDir(dir, dir, false)
		if err != nil {
			t.Fatal(err)
		}
		err = launcherDurableWrite(root, name, []byte("tmp"), 0o600)
		root.Close()
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, name)
		if err := os.Chtimes(p, when, when); err != nil {
			t.Fatal(err)
		}
		return p
	}

	staleManaged := writePrivate(managedDir, ".vecnet-managed-0123456789abcdef01234567", oldTime)
	staleLegacy := writePrivate(managedDir, ".managed-fedcba9876543210fedcba98", oldTime)
	staleHist := writePrivate(historyDir, ".vecnet-immutable-0123456789abcdef01234567", oldTime)
	staleHistLegacy := writePrivate(historyDir, ".immutable-fedcba9876543210fedcba98", oldTime)

	recent := writePrivate(managedDir, ".vecnet-managed-111111111111111111111111", recentTime)
	userDot := writePrivate(managedDir, ".user-note", oldTime)
	badHex := writePrivate(managedDir, ".vecnet-managed-short", oldTime)

	hardSrc := writePrivate(managedDir, "hard-target.txt", oldTime)
	hardLink := filepath.Join(managedDir, ".vecnet-managed-777777777777777777777777")
	if err := os.Link(hardSrc, hardLink); err != nil {
		t.Fatalf("os.Link: %v", err)
	}
	if err := os.Chtimes(hardLink, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	openFile := writePrivate(managedDir, ".vecnet-managed-888888888888888888888888", oldTime)
	launcherTestOpenToAll(t, openFile)
	if err := os.Chtimes(openFile, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	done, err := a.repairLauncherArtifactFor(project, art, true)
	if err != nil || done.Version != "0.3.0" {
		t.Fatalf("upgrade repair failed: %+v %v", done, err)
	}
	for _, p := range []string{staleManaged, staleLegacy, staleHist, staleHistLegacy} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("stale temp not removed on upgrade: %s (%v)", p, err)
		}
	}
	for _, p := range []string{recent, userDot, badHex, hardSrc, hardLink, openFile} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("protected file was removed on Windows: %s (%v)", p, err)
		}
	}

	// Steady-state repair (current == target) also prunes stale vecnet temp files.
	staleSteady := writePrivate(managedDir, ".vecnet-managed-999999999999999999999999", oldTime)
	if _, err := a.repairLauncherArtifactFor(project, done, true); err != nil {
		t.Fatalf("steady-state repair failed: %v", err)
	}
	if _, err := os.Lstat(staleSteady); !os.IsNotExist(err) {
		t.Fatalf("stale temp not removed on steady-state repair: %s (%v)", staleSteady, err)
	}
}

// On Windows, repair --status (text and --json) drops stopped-launcher notes
// (both enabled-not-running and stopped-while-pending) once the task is active
// and not waiting to retry, keeps them while waiting or when Inspect fails, and
// leaves legacy 0.3.1 reports without the structured field unchanged.
func TestLauncherWindowsRepairStatusOmitsActiveLauncherNotes(t *testing.T) {
	statusRun := func(t *testing.T, a *app, asJSON bool) (string, error) {
		t.Helper()
		var out, errs bytes.Buffer
		w := *a
		w.stdout, w.stderr, w.json = &out, &errs, asJSON
		err := w.cmdLocalRepair([]string{"--status"})
		return out.String(), err
	}

	for _, tc := range []struct {
		name      string
		wasActive bool
		wantNote  string
	}{
		{"enabled_not_running", false, "is enabled but not running; it starts at the next logon"},
		{"stopped_while_pending", true, "stays stopped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			localPolicyVersion(t, "0.2.8")
			_, a, manager, _, _ := launcherWindowsRepairFixture(t, tc.wasActive, true)
			a.localLauncherTasks = func(context.Context) ([]string, error) {
				return []string{manager.state.Definition.Name}, nil
			}
			localVersion = "0.2.9"
			if tc.wasActive {
				manager.failRegister = true
				if err := a.cmdLocalRepair([]string{"--yes"}); err == nil || !strings.Contains(err.Error(), "injected registration failure") {
					t.Fatalf("expected failRegister to leave pending repair, got: %v", err)
				}
				manager.failRegister, manager.state.Active = false, false
			}
			if err := a.cmdLocalRepair([]string{"--background"}); err != nil {
				t.Fatalf("repair failed: %v", err)
			}
			savedBefore, err := a.readLocalState("repair-status.json")
			if err != nil {
				t.Fatal(err)
			}

			// While inactive, both text and JSON --status show the note.
			for _, asJSON := range []bool{false, true} {
				out, err := statusRun(t, a, asJSON)
				if err != nil || !strings.Contains(out, tc.wantNote) || !strings.Contains(out, "launcher install --write --start") {
					t.Fatalf("inactive json=%t err=%v:\n%s", asJSON, err, out)
				}
			}

			// While active but Waiting (retrying after an error -> activating), keep the note.
			manager.state.Active, manager.state.Waiting = true, true
			for _, asJSON := range []bool{false, true} {
				out, err := statusRun(t, a, asJSON)
				if err != nil || !strings.Contains(out, tc.wantNote) {
					t.Fatalf("waiting json=%t dropped note (err=%v):\n%s", asJSON, err, out)
				}
			}

			// When looking at the task fails, keep the note.
			prevCtl := newLauncherTaskController
			newLauncherTaskController = func(*app) (launcherTaskController, error) {
				return nil, errors.New("task scheduler unavailable")
			}
			for _, asJSON := range []bool{false, true} {
				out, err := statusRun(t, a, asJSON)
				if err != nil || !strings.Contains(out, tc.wantNote) {
					t.Fatalf("inspect error json=%t dropped note (err=%v):\n%s", asJSON, err, out)
				}
			}
			newLauncherTaskController = prevCtl

			// The same when the inspection itself fails, whatever state comes with the error.
			manager.state.Active, manager.state.Waiting, manager.inspectErr = true, false, errors.New("inspection failed")
			for _, asJSON := range []bool{false, true} {
				manager.calls = nil
				out, err := statusRun(t, a, asJSON)
				if err != nil || !strings.Contains(out, tc.wantNote) {
					t.Fatalf("failed inspection json=%t dropped note (err=%v):\n%s", asJSON, err, out)
				}
				if len(manager.calls) == 0 {
					t.Fatalf("failed inspection json=%t: --status did not look at the task", asJSON)
				}
			}
			manager.inspectErr = nil

			// Once the task is active and not waiting, drop the note without modifying
			// repair-status.json or calling Register/Restart.
			manager.state.Active, manager.state.Waiting, manager.calls = true, false, nil
			for _, asJSON := range []bool{false, true} {
				out, err := statusRun(t, a, asJSON)
				if err != nil || strings.Contains(out, tc.wantNote) || strings.Contains(out, "launcher install --write --start") {
					t.Fatalf("active json=%t kept stale note (err=%v):\n%s", asJSON, err, out)
				}
				if asJSON {
					var got localRepairReport
					if err := json.Unmarshal([]byte(out), &got); err != nil {
						t.Fatalf("decode json: %v\n%s", err, out)
					}
					if got.State != "ready" {
						t.Fatalf("state=%q, want ready", got.State)
					}
				}
			}
			savedAfter, err := a.readLocalState("repair-status.json")
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(savedBefore, savedAfter) {
				t.Fatalf("--status modified repair-status.json:\nbefore: %s\nafter:  %s", savedBefore, savedAfter)
			}
			for _, call := range manager.calls {
				if !strings.HasPrefix(call, "inspect ") {
					t.Fatalf("--status invoked non-read-only task call: %q", call)
				}
			}
		})
	}

	t.Run("legacy_031_report_without_field_kept_when_active", func(t *testing.T) {
		localPolicyVersion(t, "0.2.8")
		_, a, manager, _, _ := launcherWindowsRepairFixture(t, true, true)
		legacyReason := "launcher launcher is enabled but not running; it starts at the next logon; to start it now, run vecnet --net launcher launcher install --write --start"
		legacy := fmt.Sprintf(`{"state":"ready","reason":%q,"version":"0.2.8","attempted_at":%q}`, legacyReason, time.Now().UTC().Format(time.RFC3339Nano))
		if err := a.writeLocalState("repair-status.json", []byte(legacy)); err != nil {
			t.Fatal(err)
		}
		manager.calls = nil
		for _, asJSON := range []bool{false, true} {
			out, err := statusRun(t, a, asJSON)
			if err != nil || !strings.Contains(out, legacyReason) {
				t.Fatalf("legacy json=%t dropped note (err=%v):\n%s", asJSON, err, out)
			}
		}
		if len(manager.calls) != 0 {
			t.Fatalf("legacy report without field invoked task scheduler: %v", manager.calls)
		}
	})
}
