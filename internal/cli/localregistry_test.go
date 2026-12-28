package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func localRegistryFixture(t *testing.T) (*app, string, string) {
	t.Helper()
	extendLocalInventoryBudget(t)
	base, err := localRegistryCanonical(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureChmod(base, 0700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "project")
	home := filepath.Join(base, "home")
	if err := cliFixtureMkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	cliFixtureChdir(t, root)
	// Most callers model plain directories, not Git discovery. Keep ambient
	// Git out of their real observation budgets; Git-specific tests opt in.
	t.Setenv("PATH", t.TempDir())
	// These fixtures model private registry/filesystem state. Native scheduler
	// contract tests supply their own task manager; never inspect host tasks here.
	return &app{ctx: context.Background(), localLauncherTasks: func(context.Context) ([]string, error) { return nil, nil }, getenv: func(k string) string {
		if k == "HOME" {
			return home
		}
		return ""
	}, stdout: io.Discard, stderr: io.Discard}, root, home
}
func localRegistryInventory(home string) string {
	return filepath.Join(home, ".local", "state", "vecnet", "projects", "inventory.json")
}
func localRegistryNow() time.Time { return time.Date(2026, 11, 15, 2, 0, 0, 0, time.UTC) }

func TestLocalRegistryFixtureDoesNotRunAmbientGit(t *testing.T) {
	tools := t.TempDir()
	marker := filepath.Join(tools, "git-called")
	cliFixtureProgram(t, tools, "git", "#!/bin/sh\n: > \"$VECNET_TEST_GIT_MARKER\"\n", cliFixtureProgramSpec{Kind: "never-run", Marker: marker})
	t.Setenv("VECNET_TEST_GIT_MARKER", marker)
	t.Setenv("PATH", tools)
	t.Setenv("PATHEXT", ".EXE")
	a, root, _ := localRegistryFixture(t)
	deadlineErrorsAskGit(t, root) // Without it no Git would be started, whatever the fixture does.
	p, err := a.observeLocalProject("v1", localRegistryNow())
	if _, markerErr := os.Stat(marker); !os.IsNotExist(markerErr) {
		t.Fatalf("plain-directory fixture executed ambient Git: %v", markerErr)
	}
	if err != nil || p.Root != root || p.Repository != "" || p.Worktree != "" {
		t.Fatalf("plain-directory observation: %+v %v", p, err)
	}
}

func TestLocalRegistryInspectionDoesNotCreateFiles(t *testing.T) {
	a, _, home := localRegistryFixture(t)
	var out bytes.Buffer
	a.stdout = &out
	if err := a.cmdProjects([]string{"list", "--json"}); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != "[]" {
		t.Fatalf("empty list: %q", out.String())
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("inspection created HOME: %v", err)
	}
	if err := a.cmdProjects([]string{"forget", filepath.Join(t.TempDir(), "missing")}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("forget created HOME: %v", err)
	}
}
func TestLocalRegistryObservationSeparatesAppliedState(t *testing.T) {
	a, root, home := localRegistryFixture(t)
	now := localRegistryNow()
	p, err := a.observeLocalProject("v1", now)
	if err != nil {
		t.Fatal(err)
	}
	if p.Root != root || p.Directory != root || p.Repository != "" || p.Worktree != "" || p.ObservedVersion != "v1" || !p.FirstSeen.Equal(now) || !p.LastSeen.Equal(now) {
		t.Fatalf("first observation: %+v", p)
	}
	if err := a.updateLocalProject(root, func(p *localProject) error {
		p.AppliedVersion = "v1"
		p.AppliedDigest = strings.Repeat("a", 64)
		p.Status = "pending"
		p.Error = "directory unavailable"
		p.LastMigration = "hooks-v1"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := cliFixtureSymlink(t, root, alias); err != nil {
		t.Fatal(err)
	}
	cliFixtureChdir(t, alias)
	p, err = a.observeLocalProject("v2", now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if p.AppliedVersion != "v1" || p.Status != "pending" || p.Error != "directory unavailable" || p.LastMigration != "hooks-v1" || !p.FirstSeen.Equal(now) || !p.LastSeen.Equal(now.Add(time.Hour)) {
		t.Fatalf("observation changed applied state: %+v", p)
	}
	rows, err := a.localProjects()
	if err != nil || len(rows) != 1 {
		t.Fatalf("alias duplicates: %+v %v", rows, err)
	}
	for _, rel := range []string{".codex", ".claude", ".git"} {
		if _, err := os.Stat(filepath.Join(root, rel)); !os.IsNotExist(err) {
			t.Fatalf("observation installed %s", rel)
		}
	}
	for path, want := range map[string]os.FileMode{filepath.Dir(localRegistryInventory(home)): 0700, localRegistryInventory(home): 0600, filepath.Join(filepath.Dir(localRegistryInventory(home)), "inventory.lock"): 0600} {
		cliFixtureRequireMode(t, path, want)
	}
}
func TestLocalRegistryGitWorktreesAndSubdirectories(t *testing.T) {
	searchPath := os.Getenv("PATH")
	a, root, _ := localRegistryFixture(t)
	// This test deliberately exercises real Git repository/worktree discovery.
	t.Setenv("PATH", searchPath)
	git := func(args ...string) string {
		t.Helper()
		c := exec.Command("git", args...)
		c.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", root)
	git("-C", root, "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "--allow-empty", "-m", "fixture")
	sub := filepath.Join(root, "sub")
	if err := cliFixtureMkdir(sub, 0700); err != nil {
		t.Fatal(err)
	}
	cliFixtureChdir(t, sub)
	first, err := a.observeLocalProject("v1", localRegistryNow())
	if err != nil {
		t.Fatal(err)
	}
	if first.Root != root || first.Directory != sub || first.Repository != filepath.Join(root, ".git") || first.Worktree != filepath.Join(root, ".git") {
		t.Fatalf("git identity: %+v", first)
	}
	other := filepath.Join(t.TempDir(), "worktree")
	git("-C", root, "worktree", "add", "-b", "fixture", other)
	other, err = localRegistryCanonical(other)
	if err != nil {
		t.Fatal(err)
	}
	cliFixtureChdir(t, other)
	second, err := a.observeLocalProject("v1", localRegistryNow())
	if err != nil {
		t.Fatal(err)
	}
	if second.Root != other || second.Repository != first.Repository || second.Worktree == first.Worktree || second.Worktree == "" {
		t.Fatalf("lost separate worktree: %+v vs %+v", first, second)
	}
	rows, err := a.localProjects()
	if err != nil || len(rows) != 2 {
		t.Fatalf("worktrees: %+v %v", rows, err)
	}
}

// Git is not started where it could only answer that there is no work tree. Everywhere
// the project is the one that Git names, or the folder alone when Git names none.
func TestLocalProjectIdentityIsWhatGitSays(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	base, err := localRegistryCanonical(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	at := func(name string) string { return filepath.Join(base, filepath.FromSlash(name)) }
	run := func(args ...string) (string, error) {
		c := exec.Command("git", args...)
		c.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
		out, err := c.Output()
		return string(out), err
	}
	git := func(args ...string) {
		t.Helper()
		if out, err := run(args...); err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
	}
	mkdir := func(names ...string) {
		t.Helper()
		for _, name := range names {
			if err := os.MkdirAll(at(name), 0o700); err != nil {
				t.Fatal(err)
			}
		}
	}
	write := func(name, text string) {
		t.Helper()
		f, err := os.OpenFile(at(name), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.WriteString(text)
		if closed := f.Close(); err != nil || closed != nil {
			t.Fatal(err, closed)
		}
	}
	git("init", "--quiet", at("work"))
	git("-C", at("work"), "-c", "user.name=fixture", "-c", "user.email=fixture@example.invalid", "commit", "--quiet", "--allow-empty", "-m", "fixture")
	git("-C", at("work"), "worktree", "add", "--quiet", "-b", "linked", at("linked"))
	// What "git submodule add" leaves, without its many processes.
	mkdir("work/.git/modules")
	git("init", "--quiet", "--separate-git-dir", at("work/.git/modules/module"), at("work/module"))
	write("work/.git/modules/module/config", "[core]\n\tworktree = ../../../module\n")
	git("init", "--quiet", "--bare", at("bare"))
	git("init", "--quiet", "--bare", at("store"))
	write("store/config", "[core]\n\tbare = false\n\tworktree = ../tree\n")
	mkdir("plain/sub", "work/sub/deep", "linked/sub", "tree", "broken", "empty/.git", "work/inner/.git")
	write("broken/.git", "nonsense\n")

	type layout struct {
		dir     string
		started bool   // Git is asked
		tree    string // what it names, "" for no work tree
	}
	layouts := []layout{
		{"plain", false, ""},
		{"plain/sub", false, ""},
		{"work", true, "work"},
		{"work/sub/deep", true, "work"},
		{"linked", true, "linked"},
		{"linked/sub", true, "linked"},
		{"work/module", true, "work/module"},
		{"bare", true, ""},
		{"bare/refs", true, ""},
		{"work/.git", true, ""},
		{"work/.git/objects", true, ""},
		{"store", true, "tree"}, // core.worktree gives a Git directory a work tree
		{"store/refs", true, "tree"},
		{"broken", true, ""},
		{"empty", true, ""},
		{"work/inner", true, "work"}, // Git passes over an empty .git
	}
	if runtime.GOOS != "windows" {
		mkdir("dangling")
		if err := os.Symlink("nowhere", at("dangling/.git")); err != nil {
			t.Fatal(err)
		}
		layouts = append(layouts, layout{"dangling", true, ""})
		if os.Geteuid() != 0 {
			mkdir("unlisted/sub", "closed")
			for name, mode := range map[string]os.FileMode{"unlisted": 0o100, "closed": 0} {
				if err := os.Chmod(at(name), mode); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.Chmod(at(name), 0o700) })
			}
			// A name that cannot be looked up is no proof that it does not exist.
			layouts = append(layouts, layout{"unlisted/sub", false, ""}, layout{"closed", true, ""})
		}
	}

	searchPath, tools := os.Getenv("PATH"), t.TempDir()
	marker := filepath.Join(tools, "git-called")
	cliFixtureProgram(t, tools, "git", "#!/bin/sh\n: > \"$VECNET_TEST_GIT_MARKER\"\nexit 128\n", cliFixtureProgramSpec{Kind: "never-run", Marker: marker, Exit: 128})
	t.Setenv("VECNET_TEST_GIT_MARKER", marker)
	t.Setenv("PATHEXT", ".EXE")
	ExtendLocalGitProbeBudget(t, 20*time.Second)
	for _, tc := range layouts {
		dir := at(tc.dir)
		want := localProject{Root: dir, Directory: dir, Artifacts: []localArtifact{}}
		if out, err := run("-C", dir, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-common-dir", "--absolute-git-dir"); (err == nil) != (tc.tree != "") {
			t.Errorf("%s: git answers %q, %v", tc.dir, out, err)
			continue
		} else if err == nil {
			var paths [3]string
			for i, path := range strings.Split(strings.TrimSpace(out), "\n") {
				if paths[i], err = localRegistryCanonical(filepath.FromSlash(strings.TrimSuffix(path, "\r"))); err != nil {
					t.Fatal(err)
				}
			}
			if want.Root, want.Repository, want.Worktree = paths[0], paths[1], paths[2]; want.Root != at(tc.tree) {
				t.Errorf("%s: git names the work tree %s", tc.dir, want.Root)
			}
		}
		a := &app{ctx: t.Context(), getenv: os.Getenv, localProjectRoot: dir}
		if got, err := a.localProjectIdentity(); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, %v; git says %+v", tc.dir, got, err, want)
		}
		t.Setenv("PATH", tools)
		_, err := a.localProjectIdentity()
		t.Setenv("PATH", searchPath)
		_, missing := os.Stat(marker)
		if started := missing == nil; err != nil || started != tc.started {
			t.Errorf("%s: git started: %t, want %t; %v", tc.dir, started, tc.started, err)
		}
		os.Remove(marker)
	}
}

func TestLocalRegistryArtifactsAndForgetPreserveFiles(t *testing.T) {
	a, root, home := localRegistryFixture(t)
	now := localRegistryNow()
	if _, err := a.observeLocalProject("v1", now); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "explicit-hooks.json")
	body := []byte("{}\n")
	if err := cliFixtureWriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	path, err := localRegistryCanonical(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.registerLocalArtifact(path, "codex-hooks", "v1", now); err != nil {
		t.Fatal(err)
	}
	if err := a.registerLocalArtifact(path, "codex-hooks", "v1", now); err != nil {
		t.Fatal(err)
	}
	rows, err := a.localProjects()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || len(rows[0].Artifacts) != 1 {
		t.Fatalf("artifact duplicate: %+v", rows)
	}
	art := rows[0].Artifacts[0]
	if art.Path != path || art.Kind != "codex-hooks" || art.Version != "v1" || art.Schema != 1 || art.Hash != "ca3d163bab055381827226140568f3bef7eaac187cebd76878e0b63e9e442356" || !art.InstalledAt.Equal(now) {
		t.Fatalf("artifact metadata: %+v", art)
	}
	authority := filepath.Join(home, ".local", "state", "vecnet", "codex", "bindings.json")
	if err := cliFixtureMkdirAll(filepath.Dir(authority), 0700); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureWriteFile(authority, []byte("authority sentinel"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(home); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if err := a.updateLocalProject(root, func(p *localProject) error { p.Status = "pending"; p.Error = "missing project"; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatal("update recreated removed project")
	}
	var out bytes.Buffer
	a.stdout = &out
	if err := a.cmdProjects([]string{"list", "--json"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "missing project") {
		t.Fatal(out.String())
	}
	if err := a.cmdProjects([]string{"forget", root}); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, body) {
		t.Fatalf("forget touched artifact: %q %v", raw, err)
	}
	if raw, err := os.ReadFile(authority); err != nil || string(raw) != "authority sentinel" {
		t.Fatalf("forget touched ownership: %q %v", raw, err)
	}
	rows, err = a.localProjects()
	if err != nil || len(rows) != 0 {
		t.Fatalf("forget: %+v %v", rows, err)
	}
}
func TestLocalRegistryRejectsMalformedInventoryWithoutOverwrite(t *testing.T) {
	cases := []string{`null`, `{}`, `{"version":2,"projects":[]}`, `{"version":1,"projects":null}`, `{"version":1,"version":1,"projects":[]}`, `{"Version":1,"projects":[]}`, `{"version":1,"projects":[],"secret":"no"}`, `{"version":1,"projects":[]} {}`}
	for i, raw := range cases {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			a, _, home := localRegistryFixture(t)
			path := localRegistryInventory(home)
			if err := cliFixtureMkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := cliFixtureWriteFile(path, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := a.localProjects(); err == nil {
				t.Fatal("accepted invalid schema")
			}
			if _, err := a.observeLocalProject("v1", localRegistryNow()); err == nil {
				t.Fatal("overwrote invalid schema")
			}
			if after, _ := os.ReadFile(path); string(after) != raw {
				t.Fatal("modified invalid inventory")
			}
		})
	}
}
func TestLocalRegistryRejectsUnsafeRowsAndUpdates(t *testing.T) {
	a, root, home := localRegistryFixture(t)
	if _, err := a.observeLocalProject("v1", localRegistryNow()); err != nil {
		t.Fatal(err)
	}
	path := localRegistryInventory(home)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*localProject){func(p *localProject) { p.Root = "relative" }, func(p *localProject) { p.Directory = "/a/../bad" }, func(p *localProject) { p.Root = "/bad\npath" }, func(p *localProject) {
		p.Artifacts = []localArtifact{{Path: "../hooks.json", Kind: "codex-hooks", Schema: 1, Hash: strings.Repeat("a", 64), InstalledAt: localRegistryNow()}}
	}, func(p *localProject) { p.FirstSeen = time.Time{} }, func(p *localProject) { p.LastSeen = p.FirstSeen.Add(-time.Hour) }} {
		if err := a.updateLocalProject(root, func(p *localProject) error { mutate(p); return nil }); err == nil {
			t.Fatal("accepted unsafe mutation")
		}
		if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
			t.Fatal("unsafe update changed file")
		}
	}
	if err := a.updateLocalProject(root, func(p *localProject) error { p.Status = "changed"; return fmt.Errorf("abort") }); err == nil {
		t.Fatal("callback error ignored")
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Fatal("aborted update persisted")
	}
	var file map[string]any
	if err := json.Unmarshal(before, &file); err != nil {
		t.Fatal(err)
	}
	rows := file["projects"].([]any)
	rows[0].(map[string]any)["root"] = "../hostile"
	raw, _ := json.Marshal(file)
	if err := cliFixtureWriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.localProjects(); err == nil {
		t.Fatal("accepted unsafe stored path")
	}
}
func TestLocalRegistryInterprocessUpdates(t *testing.T) {
	a, root, home := localRegistryFixture(t)
	if _, err := a.observeLocalProject("v1", localRegistryNow()); err != nil {
		t.Fatal(err)
	}
	// Pin the exact inventory lock before any child starts, so that the first
	// child has to wait for it.
	dir, err := a.localRegistryDirectory(false)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	unlock, err := localRegistryLock(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { unlock() }()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Stop stuck workers just before go test would end the whole process.
	if limit, ok := t.Deadline(); ok {
		ctx, cancel = context.WithDeadline(ctx, limit.Add(-5*time.Second))
		defer cancel()
	}
	const workers = 6
	const concurrent = 2
	cmds := make([]*exec.Cmd, workers)
	outputs := make([]bytes.Buffer, workers)
	for i := range cmds {
		cmds[i] = exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLocalRegistryProcessWorker$")
		cmds[i].WaitDelay = time.Second
		cmds[i].Env = append(os.Environ(), "VECNET_REGISTRY_TEST_HOME="+home, "VECNET_REGISTRY_TEST_ROOT="+root)
		cmds[i].Stdout = &outputs[i]
		cmds[i].Stderr = &outputs[i]
		var start io.WriteCloser
		var phases chan string
		if i == 0 {
			cmds[i].Env = append(cmds[i].Env, "VECNET_REGISTRY_TEST_PROBE=1")
			start, err = cmds[i].StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			defer start.Close()
			cmds[i].Stdout = nil
			out, err := cmds[i].StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			phases = make(chan string, 4)
			go func() {
				defer close(phases)
				scanner := bufio.NewScanner(out)
				for scanner.Scan() {
					select {
					case phases <- scanner.Text():
					case <-ctx.Done():
						return
					}
				}
			}()
		}
		if err := cmds[i].Start(); err != nil {
			t.Fatal(err)
		}
		cmd := cmds[i]
		t.Cleanup(func() {
			if cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		})
		if i == 0 {
			for _, want := range []string{"ready", "contended"} {
				select {
				case got := <-phases:
					if got != want {
						t.Fatalf("worker lock phase: got %q, want %q", got, want)
					}
				case <-ctx.Done():
					t.Fatalf("worker lock phase %s: %v", want, ctx.Err())
				}
				if want == "ready" {
					if _, err := start.Write([]byte{1}); err != nil {
						t.Fatal(err)
					}
				}
			}
			unlock()
			unlock = func() {}
			t.Log("worker 0 failed acquisition of held inventory.lock; released for six workers / 60 updates")
		}
		// Keep all six independent processes and 60 updates, two at a time.
		// The first worker's explicit OS-lock retry above proves contention.
		if (i+1)%concurrent == 0 {
			for j := i + 1 - concurrent; j <= i; j++ {
				if err := cmds[j].Wait(); err != nil {
					t.Errorf("worker %d: %v: %s", j, err, outputs[j].String())
				}
			}
		}
	}
	rows, err := a.localProjects()
	if err != nil || len(rows) != 1 || rows[0].LastMigration != "60" {
		t.Fatalf("lost concurrent writes: %+v %v", rows, err)
	}
}

// Passed directly to the production lock, not to WithTimeout: context setup
// must not count as contention. On Unix and Windows Done is consulted only
// after the OS lock attempt fails; cancellation and deadline remain unchanged.
type localRegistryWorkerLockContext struct {
	context.Context
	once sync.Once
}

func (c *localRegistryWorkerLockContext) Done() <-chan struct{} {
	c.once.Do(func() { fmt.Println("contended") })
	return c.Context.Done()
}

func TestLocalRegistryProcessWorker(t *testing.T) {
	home := os.Getenv("VECNET_REGISTRY_TEST_HOME")
	if home == "" {
		t.Skip("subprocess only")
	}
	extendLocalInventoryBudget(t)
	a := &app{ctx: context.Background(), getenv: func(k string) string {
		if k == "HOME" {
			return home
		}
		return ""
	}}
	if os.Getenv("VECNET_REGISTRY_TEST_PROBE") == "1" {
		dir, err := a.localRegistryDirectory(false)
		if err != nil {
			t.Fatal(err)
		}
		defer dir.Close()
		fmt.Println("ready")
		var start [1]byte
		if _, err := io.ReadFull(os.Stdin, start[:]); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), localInventoryBudget)
		defer cancel()
		unlock, err := localRegistryLock(&localRegistryWorkerLockContext{Context: ctx}, dir)
		if err != nil {
			t.Fatal(err)
		}
		unlock()
	}
	for range 10 {
		if err := a.updateLocalProject(os.Getenv("VECNET_REGISTRY_TEST_ROOT"), func(p *localProject) error {
			n, _ := strconv.Atoi(p.LastMigration)
			p.LastMigration = strconv.Itoa(n + 1)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLocalRegistryRejectsInvalidInputWithoutWrites(t *testing.T) {
	for _, home := range []string{"", "relative", "/bad\npath"} {
		t.Run(strconv.Quote(home), func(t *testing.T) {
			a, _, _ := localRegistryFixture(t)
			a.getenv = func(k string) string {
				if k == "HOME" {
					return home
				}
				return ""
			}
			if _, err := a.localProjects(); err == nil {
				t.Fatal("accepted invalid HOME")
			}
			if _, err := a.observeLocalProject("v1", localRegistryNow()); err == nil {
				t.Fatal("observed invalid HOME")
			}
		})
	}
	a, root, home := localRegistryFixture(t)
	if _, err := a.observeLocalProject("v1", time.Time{}); err == nil {
		t.Fatal("accepted zero timestamp")
	}
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatal("invalid observation created files")
	}
	if _, err := a.observeLocalProject("v1", localRegistryNow()); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(localRegistryInventory(home))
	if err := a.updateLocalProject(filepath.Join(root, "missing"), func(p *localProject) error { return nil }); err == nil {
		t.Fatal("updated unknown project")
	}
	if err := a.registerLocalArtifact("relative.json", "codex-hooks", "v1", localRegistryNow()); err == nil {
		t.Fatal("accepted relative artifact")
	}
	if err := a.cmdProjects([]string{"forget"}); err == nil {
		t.Fatal("accepted missing forget argument")
	}
	if err := a.cmdProjects([]string{"unknown"}); err == nil {
		t.Fatal("accepted unknown command")
	}
	if after, _ := os.ReadFile(localRegistryInventory(home)); !bytes.Equal(before, after) {
		t.Fatal("invalid operation changed inventory")
	}
}

func TestLocalRegistryArtifactAdoptionPreservesAppliedVersion(t *testing.T) {
	a, _, _ := localRegistryFixture(t)
	now := localRegistryNow()
	if _, err := a.observeLocalProject("v1", now); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "hooks.json")
	if err := cliFixtureWriteFile(path, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.registerLocalArtifact(path, "codex-hooks", "v1", now); err != nil {
		t.Fatal(err)
	}
	if err := a.registerLocalArtifact(path, "codex-hooks", "legacy", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	rows, err := a.localProjects()
	if err != nil || len(rows) != 1 || len(rows[0].Artifacts) != 1 {
		t.Fatalf("artifact missing: %+v %v", rows, err)
	}
	if art := rows[0].Artifacts[0]; art.Version != "v1" || !art.InstalledAt.Equal(now) {
		t.Fatalf("adoption reset installation: %+v", art)
	}
	if err := cliFixtureWriteFile(path, []byte("{\"changed\":true}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.registerLocalArtifact(path, "codex-hooks", "v2", now.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	rows, err = a.localProjects()
	if err != nil {
		t.Fatal(err)
	}
	if art := rows[0].Artifacts[0]; art.Version != "v2" || !art.InstalledAt.Equal(now.Add(2*time.Hour)) {
		t.Fatalf("changed installation was not recorded: %+v", art)
	}
}

func TestLocalRegistrySavedProjectRootOverridesCWD(t *testing.T) {
	a, root, _ := localRegistryFixture(t)
	other := t.TempDir()
	cliFixtureChdir(t, other)
	a.localProjectRoot = root
	p, err := a.observeLocalProject("v1", localRegistryNow())
	if err != nil {
		t.Fatal(err)
	}
	if p.Root != root || p.Directory != root {
		t.Fatalf("used repair caller cwd: %+v", p)
	}
	path := filepath.Join(t.TempDir(), "hooks.json")
	if err := cliFixtureWriteFile(path, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.registerLocalArtifactForProject(root, path, "codex-hooks", "v1", localRegistryNow()); err != nil {
		t.Fatal(err)
	}
	rows, err := a.localProjects()
	if err != nil || len(rows) != 1 || len(rows[0].Artifacts) != 1 {
		t.Fatalf("wrong saved project: %+v %v", rows, err)
	}
	a.localProjectRoot = filepath.Join(root, "missing")
	if _, err := a.observeLocalProject("v1", localRegistryNow()); err == nil {
		t.Fatal("accepted missing saved root")
	}
	if _, err := os.Stat(a.localProjectRoot); !os.IsNotExist(err) {
		t.Fatal("recreated missing saved root")
	}
}

func TestLocalRegistryStoredRootWinsOverRetargetedSymlink(t *testing.T) {
	for _, registeredTarget := range []bool{false, true} {
		t.Run(strconv.FormatBool(registeredTarget), func(t *testing.T) {
			a, root, _ := localRegistryFixture(t)
			now := localRegistryNow()
			if _, err := a.observeLocalProject("v1", now); err != nil {
				t.Fatal(err)
			}
			target, err := localRegistryCanonical(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			cliFixtureChdir(t, target)
			if registeredTarget {
				if _, err := a.observeLocalProject("v1", now); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Rename(root, root+"-moved"); err != nil {
				t.Fatal(err)
			}
			if err := cliFixtureSymlink(t, target, root); err != nil {
				t.Fatal(err)
			}
			if err := a.updateLocalProject(root, func(p *localProject) error { p.Status = "deferred"; p.Error = "original root retargeted"; return nil }); err != nil {
				t.Fatal(err)
			}
			rows, err := a.localProjects()
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, p := range rows {
				if p.Root == root {
					found = true
					if p.Status != "deferred" {
						t.Fatalf("stored root was not updated: %+v", p)
					}
				} else if p.Root == target && p.Status != "" {
					t.Fatalf("updated symlink target instead: %+v", p)
				}
			}
			if !found {
				t.Fatal("lost original root")
			}
			if err := a.cmdProjects([]string{"forget", root}); err != nil {
				t.Fatal(err)
			}
			rows, err = a.localProjects()
			if err != nil {
				t.Fatal(err)
			}
			want := 0
			if registeredTarget {
				want = 1
			}
			if len(rows) != want || registeredTarget && rows[0].Root != target {
				t.Fatalf("forgot wrong project: %+v", rows)
			}
			if st, err := os.Lstat(root); err != nil || st.Mode()&(os.ModeSymlink|os.ModeIrregular) == 0 {
				t.Fatalf("forget touched root symlink: %v %v", st, err)
			}
		})
	}
}

func TestLocalRegistryStoredRootSurvivesUnresolvableFilesystem(t *testing.T) {
	a, root, _ := localRegistryFixture(t)
	if _, err := a.observeLocalProject("v1", localRegistryNow()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(root, root+"-moved"); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		target := filepath.Join(t.TempDir(), "junction-target")
		if err := cliFixtureMkdir(target, 0700); err != nil {
			t.Fatal(err)
		}
		if err := cliFixtureSymlink(t, target, root); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(target); err != nil {
			t.Fatal(err)
		}
	} else {
		if err := cliFixtureSymlink(t, root, root); err != nil {
			t.Fatal(err)
		}
	} // EvalSymlinks fails for the loop/dangling reparse point.
	if err := a.updateLocalProject(root, func(p *localProject) error { p.Status = "deferred"; p.Error = "unresolvable root"; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := a.cmdProjects([]string{"forget", root}); err != nil {
		t.Fatal(err)
	}
	rows, err := a.localProjects()
	if err != nil || len(rows) != 0 {
		t.Fatalf("unresolvable root retained: %+v %v", rows, err)
	}
}

func TestLocalRegistryExplicitInstallAdvancesUnchangedArtifactVersion(t *testing.T) {
	a, _, _ := localRegistryFixture(t)
	now := localRegistryNow()
	if _, err := a.observeLocalProject("v1", now); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "hooks.json")
	if err := cliFixtureWriteFile(path, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.registerLocalArtifact(path, "codex-hooks", "v1", now); err != nil {
		t.Fatal(err)
	}
	if err := a.registerLocalArtifact(path, "codex-hooks", "v2", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	rows, err := a.localProjects()
	if err != nil {
		t.Fatal(err)
	}
	art := rows[0].Artifacts[0]
	if art.Version != "v2" || !art.InstalledAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("explicit unchanged install retained stale version: %+v", art)
	}
	if err := cliFixtureWriteFile(path, []byte("{\"changed\":true}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.registerLocalArtifact(path, "codex-hooks", "legacy", now.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	rows, err = a.localProjects()
	if err != nil {
		t.Fatal(err)
	}
	if got := rows[0].Artifacts[0]; got != art {
		t.Fatalf("legacy adoption blessed drift/reset installation: %+v vs %+v", got, art)
	}
}

// An ordinary command in an unchanged project must not wait for a durable write.
func TestLocalRegistryUnchangedObservationWritesNothing(t *testing.T) {
	now := localRegistryNow()
	for _, tc := range []struct {
		name   string
		after  time.Duration
		change func(*localProject) // what the first observation stored differently
		writes bool
	}{
		{name: "at once"},
		{name: "just inside the interval", after: 10*time.Minute - time.Second},
		{name: "another directory of the project", after: time.Minute, change: func(p *localProject) { p.Directory = filepath.Join(p.Root, "sub") }},
		{name: "after the interval", after: 10 * time.Minute, writes: true},
		{name: "another directory after the interval", after: 10 * time.Minute, change: func(p *localProject) { p.Directory = filepath.Join(p.Root, "sub") }, writes: true},
		{name: "another version", change: func(p *localProject) { p.ObservedVersion = "v0" }, writes: true},
		{name: "another repository", change: func(p *localProject) { p.Repository, p.Worktree = p.Root, p.Root }, writes: true},
		{name: "started just before the last use", after: -5 * time.Second},
		{name: "clock behind the last use", after: -5*time.Second - time.Millisecond, writes: true},
		{name: "clock before the last use", after: -time.Minute, writes: true},
		{name: "clock before the last use in another directory", after: -time.Minute, change: func(p *localProject) { p.Directory = filepath.Join(p.Root, "sub") }, writes: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, root, home := localRegistryFixture(t)
			if _, err := a.observeLocalProject("v1", now); err != nil {
				t.Fatal(err)
			}
			if tc.change != nil {
				if err := a.updateLocalProject(root, func(p *localProject) error { tc.change(p); return nil }); err != nil {
					t.Fatal(err)
				}
			}
			// Every write publishes a new file.
			observe := func() bool {
				t.Helper()
				before, err := localRepairFileIdentity(localRegistryInventory(home))
				if err != nil {
					t.Fatal(err)
				}
				if p, err := a.observeLocalProject("v1", now.Add(tc.after)); err != nil || p.Root != root {
					t.Fatalf("%+v %v", p, err)
				}
				after, err := localRepairFileIdentity(localRegistryInventory(home))
				if err != nil {
					t.Fatal(err)
				}
				return !os.SameFile(before, after)
			}
			if wrote := observe(); wrote != tc.writes {
				t.Fatalf("second observation wrote the inventory: %t, want %t", wrote, tc.writes)
			}
			if !tc.writes {
				return
			}
			rows, err := a.localProjects()
			if err != nil || len(rows) != 1 {
				t.Fatalf("%+v %v", rows, err)
			}
			if p := rows[0]; p.Directory != root || p.Repository != "" || p.Worktree != "" || p.ObservedVersion != "v1" || !p.LastSeen.Equal(now.Add(tc.after)) || p.FirstSeen.After(p.LastSeen) {
				t.Fatalf("stored observation: %+v", p)
			}
			if observe() {
				t.Fatal("third observation wrote the inventory again")
			}
		})
	}
}

// Commands take the time before they wait for the lock, so those that start
// together can get it in another order.
func TestLocalRegistryCommandsStartedTogetherWriteOnce(t *testing.T) {
	a, _, home := localRegistryFixture(t)
	now := localRegistryNow()
	if _, err := a.observeLocalProject("v1", now.Add(-11*time.Minute)); err != nil {
		t.Fatal(err)
	}
	first := now.Add(5 * time.Millisecond)
	for _, tc := range []struct {
		started time.Duration
		version string
		writes  bool
	}{
		{5 * time.Millisecond, "v1", true},
		{4 * time.Millisecond, "v1", false},
		{3 * time.Millisecond, "v1", false},
		{2 * time.Millisecond, "v1", false},
		{time.Millisecond, "v2", true}, // another version is news, its time is not
	} {
		before, err := localRepairFileIdentity(localRegistryInventory(home))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.observeLocalProject(tc.version, now.Add(tc.started)); err != nil {
			t.Fatal(err)
		}
		after, err := localRepairFileIdentity(localRegistryInventory(home))
		if err != nil {
			t.Fatal(err)
		}
		if wrote := !os.SameFile(before, after); wrote != tc.writes {
			t.Errorf("start at +%s wrote the inventory: %t, want %t", tc.started, wrote, tc.writes)
		}
		rows, err := a.localProjects()
		if err != nil || len(rows) != 1 || !rows[0].LastSeen.Equal(first) || rows[0].ObservedVersion != tc.version {
			t.Errorf("after the start at +%s: %+v %v, want last use %s", tc.started, rows, err, first)
		}
	}
}
