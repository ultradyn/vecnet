package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/platform"
)

// cliIsolated marks the environment that isolateCLITests made. A copy of the
// test binary that a test starts inherits it and keeps the home and the
// variables that its test chose. A test that gives such a copy an environment
// without os.Environ adds it.
const cliIsolated = "CLI_TEST_ISOLATED"

// cliRealClients are the programs that must not be on the PATH of the tests:
// they would change the settings of the person who runs them. vecnet itself
// runs claude; the others are a precaution. pi is not here, because Linux
// distributions have another program of that name; its settings are hidden by
// the private home.
var cliRealClients = []string{"claude", "codex", "agy", "gemini"}

// cliHookDirs are where a hook install without --settings writes. A test that
// forgets the option finds no repository and would write them beside its sources.
var cliHookDirs = []string{".claude", ".codex", ".agents", ".pi"}

// isolateCLITests hides from the tests what belongs to the person who runs
// them: the AI clients and their settings, the home directory, the repository
// and configuration of git, the service manager and the clipboard. A test that
// forgets to replace them itself, or that fails before its own guard, would
// otherwise change the real ones. The Task Scheduler of Windows is not hidden:
// it is found without any variable. It returns the directory to remove
// afterwards, or none in a copy of the test binary.
func isolateCLITests() (string, error) {
	if os.Getenv(cliIsolated) != "" {
		return "", nil
	}
	base, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		return "", err
	}
	home, err := platform.MkdirTemp(base, "vecnet-cli-home-")
	if err != nil {
		return "", err
	}
	path, err := pathWithoutClients(os.Getenv("PATH"), filepath.Join(home, "path"), runtime.GOOS != "windows")
	if err != nil {
		return home, err
	}
	above, err := filepath.Abs("..")
	if err != nil {
		return home, err
	}
	for _, entry := range os.Environ() {
		if key, _, _ := strings.Cut(entry, "="); clientVariable(key) {
			if err := os.Unsetenv(key); err != nil {
				return home, err
			}
		}
	}
	set := map[string]string{cliIsolated: "1", "PATH": path, "HOME": home}
	if runtime.GOOS == "windows" {
		set["USERPROFILE"] = home
	}
	set["GIT_CONFIG_GLOBAL"], set["GIT_CONFIG_NOSYSTEM"] = os.DevNull, "1"
	set["GIT_CEILING_DIRECTORIES"] = above // The checkout is not found from the package's directory.
	for key, value := range set {
		if err := os.Setenv(key, value); err != nil {
			return home, err
		}
	}
	return home, nil
}

// strayHooks names the hook directories that a test left beside its sources.
func strayHooks(dir string) error {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	for _, name := range cliHookDirs {
		if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
			return fmt.Errorf("a test installed hooks in %s: give it --settings or a directory of its own, and remove this one", filepath.Join(dir, name))
		}
	}
	return nil
}

// clientVariable reports whether a variable leads vecnet, a client, git or a
// service manager to something of the person who runs the tests. VECNET_TEST_
// and VECNET_LOCAL_MAINTENANCE are switches for the tests.
func clientVariable(key string) bool {
	key = strings.ToUpper(key)
	if strings.HasPrefix(key, "VECNET_TEST_") || key == "VECNET_LOCAL_MAINTENANCE" {
		return false
	}
	return slices.Contains([]string{"CLAUDECODE", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME",
		"XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "WAYLAND_DISPLAY", "DISPLAY"}, key) ||
		slices.ContainsFunc([]string{"CLAUDE_", "CODEX_", "VECNET_", "ANTIGRAVITY_", "GEMINI_", "PI_", "GIT_"}, func(p string) bool { return strings.HasPrefix(key, p) })
}

// pathWithoutClients replaces every directory of path that holds a client by a
// directory of links to its other files, made below links, so that the tests
// find the same tools in the same order. Without link such a directory is left
// out: programs on Windows look for their files beside themselves.
func pathWithoutClients(path, links string, link bool) (string, error) {
	var keep []string
	for i, dir := range filepath.SplitList(path) {
		if !filepath.IsAbs(dir) {
			continue
		}
		client := slices.IndexFunc(cliRealClients, func(name string) bool { return clientIn(dir, name) })
		if client < 0 {
			keep = append(keep, dir)
			continue
		}
		if !link {
			fmt.Fprintf(os.Stderr, "tests run without %s on PATH: it holds %s\n", dir, cliRealClients[client])
			continue
		}
		files, err := os.ReadDir(dir)
		if err != nil {
			return "", err
		}
		mirror := filepath.Join(links, fmt.Sprint(i))
		if err := os.MkdirAll(mirror, 0o700); err != nil {
			return "", err
		}
		for _, file := range files {
			if slices.Contains(cliRealClients, file.Name()) {
				continue
			}
			if err := os.Symlink(filepath.Join(dir, file.Name()), filepath.Join(mirror, file.Name())); err != nil {
				return "", err
			}
		}
		keep = append(keep, mirror)
	}
	return strings.Join(keep, string(os.PathListSeparator)), nil
}

func clientIn(dir, name string) bool {
	_, err := exec.LookPath(filepath.Join(dir, name))
	return err == nil
}

func TestCLITestsAreIsolated(t *testing.T) {
	for _, name := range []string{"claude", "codex", "agy", "gemini"} {
		if file, err := exec.LookPath(name); err == nil {
			t.Errorf("the tests can run the real %s: %s", name, file)
		}
	}
	above, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	set := map[string]string{"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1", "GIT_CEILING_DIRECTORIES": above}
	for key, want := range set {
		if got := os.Getenv(key); got != want {
			t.Errorf("%s=%q, want %q", key, got, want)
		}
	}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if _, ours := set[key]; !ours && clientVariable(key) {
			t.Errorf("%s reaches the tests", key)
		}
	}
	home, err := os.UserHomeDir()
	if err != nil || !strings.HasPrefix(filepath.Base(home), "vecnet-cli-home-") {
		t.Errorf("home of the tests: %s %v", home, err)
	}
	if out, err := exec.Command("git", "rev-parse", "--show-toplevel").CombinedOutput(); err == nil {
		t.Errorf("git finds the checkout of the tests: %s", out)
	}
}

// Without this a test that forgets a directory of its own would register the
// checkout, or write hooks into it, and leave no trace beside its sources.
func TestCLITestsDoNotFindTheCheckout(t *testing.T) {
	here, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	if here, err = filepath.EvalSymlinks(here); err != nil { // The working directory can be a link.
		t.Fatal(err)
	}
	a := &app{ctx: t.Context(), getenv: os.Getenv}
	if p, err := a.localProjectIdentity(); err != nil || p.Root != here || p.Repository != "" {
		t.Errorf("project of the tests: root %q, repository %q, %v; want %q alone", p.Root, p.Repository, err, here)
	}
	if top, err := a.hookGit(".", "--show-toplevel"); err == nil {
		t.Errorf("a hook install finds the checkout: %s", top)
	}
}

// The inventory asks git with the caller's environment: a checkout named there
// is not the project, but the limit of the search holds.
func TestLocalProjectIdentityAndGitVariables(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	root, err := localRegistryCanonical(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project, foreign := filepath.Join(root, "project"), filepath.Join(root, "foreign")
	for _, dir := range []string{project, foreign} {
		if out, err := exec.Command("git", "init", "--quiet", dir).CombinedOutput(); err != nil {
			t.Fatalf("git init: %v %s", err, out)
		}
	}
	sub := filepath.Join(project, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_DIR", filepath.Join(foreign, ".git"))
	t.Setenv("GIT_WORK_TREE", foreign)
	a := &app{ctx: t.Context(), getenv: os.Getenv, localProjectRoot: sub}
	for ceiling, want := range map[string]string{root: project, project: sub} {
		t.Setenv("GIT_CEILING_DIRECTORIES", ceiling)
		if p, err := a.localProjectIdentity(); err != nil || p.Root != want {
			t.Errorf("limit %s: root %q %v, want %q", ceiling, p.Root, err, want)
		}
	}
}

func TestClientVariable(t *testing.T) {
	for _, key := range []string{"CLAUDECODE", "CLAUDE_CONFIG_DIR", "CODEX_HOME", "codex_home", "VECNET_CONFIG", "VECNET_PROFILE", "ANTIGRAVITY_X",
		"GEMINI_API_KEY", "PI_CODING_AGENT_DIR", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR",
		"DBUS_SESSION_BUS_ADDRESS", "WAYLAND_DISPLAY", "DISPLAY", "GIT_DIR", "GIT_INDEX_FILE", "GIT_CONFIG_COUNT"} {
		if !clientVariable(key) {
			t.Errorf("%s would reach the tests", key)
		}
	}
	for _, key := range []string{"PATH", "HOME", "TMPDIR", "SystemRoot", "GITHUB_ACTIONS", "VECNET_TEST_X", "VECNET_LOCAL_MAINTENANCE", "CI_LAUNCHER_NODE_FIXTURE"} {
		if clientVariable(key) {
			t.Errorf("%s would be taken from the tests", key)
		}
	}
}

func TestStrayHooks(t *testing.T) {
	for _, name := range []string{".claude", ".codex", ".agents", ".pi"} {
		dir := t.TempDir()
		if err := strayHooks(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := strayHooks(dir); err == nil || !strings.Contains(err.Error(), filepath.Join(dir, name)) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The whole run, as TestMain does it: a child of this binary without the mark.
func TestStrayHooksFailTheRun(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tools, temp := filepath.Join(root, "tools"), filepath.Join(root, "temp")
	for _, dir := range []string{tools, temp} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(tools, platform.Exe("claude")), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	run := func(dir, mark string) (string, error) {
		cmd := exec.Command(exe, "-test.run=^$")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), cliIsolated+"="+mark, "PATH="+tools, "TMPDIR="+temp, "TMP="+temp, "TEMP="+temp)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	clean, stray := filepath.Join(root, "clean"), filepath.Join(root, "stray")
	for _, dir := range []string{clean, filepath.Join(stray, ".claude")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	out, err := run(clean, "")
	if err != nil {
		t.Errorf("a run that leaves nothing: %v\n%s", err, out)
	}
	if links := runtime.GOOS != "windows"; links == strings.Contains(out, "tests run without") {
		t.Errorf("links to the tools beside a client: want %v\n%s", links, out)
	}
	if out, err := run(stray, ""); err == nil || !strings.Contains(out, filepath.Join(stray, ".claude")) {
		t.Errorf("a run that leaves hooks: %v\n%s", err, out)
	}
	if out, err := run(stray, "1"); err != nil {
		t.Errorf("a copy that a test starts looks for hooks too: %v\n%s", err, out)
	}
	if left, err := os.ReadDir(temp); err != nil || len(left) != 0 {
		t.Errorf("left in the temporary directory: %v %v", left, err)
	}
}

func TestPathWithoutClients(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	program := func(dir, name string) {
		t.Helper()
		file := filepath.Join(root, dir, platform.Exe(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	list := func(dirs ...string) string {
		for i, dir := range dirs {
			dirs[i] = filepath.Join(root, dir)
		}
		return strings.Join(dirs, string(os.PathListSeparator))
	}
	program("plain", "git")
	for _, name := range []string{"claude", "codex", "agy", "gemini"} {
		program(name, name)
		program(name, "node")
		got, err := pathWithoutClients(list(name, "plain"), "", false)
		if want := list("plain"); err != nil || got != want {
			t.Errorf("%s: got %q %v, want %q", name, got, err, want)
		}
	}
	if runtime.GOOS == "windows" {
		return
	}
	relative := "relative" + string(os.PathListSeparator)
	got, err := pathWithoutClients(relative+list("plain", "claude", "codex"), filepath.Join(root, "links"), true)
	if want := list("plain", "links/2", "links/3"); err != nil || got != want {
		t.Fatalf("got %q %v, want %q", got, err, want)
	}
	for _, dir := range []string{"links/2", "links/3"} {
		files, err := os.ReadDir(filepath.Join(root, dir))
		if err != nil || len(files) != 1 || files[0].Name() != "node" {
			t.Errorf("%s holds %v %v, want node alone", dir, files, err)
		}
	}
	link, err := os.Stat(filepath.Join(root, "links/2/node"))
	if err != nil {
		t.Fatal(err)
	}
	if real, err := os.Stat(filepath.Join(root, "claude/node")); err != nil || !os.SameFile(link, real) {
		t.Errorf("another node than the one beside claude: %v", err)
	}
}
