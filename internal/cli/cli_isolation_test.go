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
// variables that its test chose.
const cliIsolated = "CLI_TEST_ISOLATED"

// cliRealClients are the programs that vecnet looks for on PATH and that would
// change the settings of the person who runs the tests.
var cliRealClients = []string{"claude", "codex", "agy", "gemini", "pi"}

// isolateCLITests hides the AI clients, their settings and the home directory
// of the person who runs the tests. A test that forgets to set them itself, or
// that fails before its own guard, would otherwise run the real claude and
// write to its real settings. It returns the directory to remove afterwards.
func isolateCLITests() (string, error) {
	if os.Getenv(cliIsolated) != "" {
		return "", nil
	}
	path, err := pathWithoutClients(os.Getenv("PATH"), []string{"git", "node", "sh"})
	if err != nil {
		return "", err
	}
	base, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		return "", err
	}
	home, err := platform.MkdirTemp(base, "vecnet-cli-home-")
	if err != nil {
		return "", err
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
	for key, value := range set {
		if err := os.Setenv(key, value); err != nil {
			return home, err
		}
	}
	return home, nil
}

// clientVariable reports whether a variable points vecnet or a client at
// settings or at a session. VECNET_TEST_ and VECNET_LOCAL_MAINTENANCE are
// switches for the tests.
func clientVariable(key string) bool {
	key = strings.ToUpper(key)
	if strings.HasPrefix(key, "VECNET_TEST_") || key == "VECNET_LOCAL_MAINTENANCE" {
		return false
	}
	return key == "CLAUDECODE" || slices.Contains([]string{"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"}, key) ||
		slices.ContainsFunc([]string{"CLAUDE_", "CODEX_", "VECNET_", "ANTIGRAVITY_", "GEMINI_", "PI_"}, func(p string) bool { return strings.HasPrefix(key, p) })
}

// pathWithoutClients leaves out every directory of path that holds a client. A
// tool that only such a directory had is looked up through its links: a link in
// ~/.local/bin often leads to a directory of its own.
func pathWithoutClients(path string, tools []string) (string, error) {
	var keep []string
	find := func(dirs []string, name string) string {
		for _, dir := range dirs {
			if file, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
				return file
			}
		}
		return ""
	}
	hasClient := func(dir string) bool {
		return slices.ContainsFunc(cliRealClients, func(name string) bool { return find([]string{dir}, name) != "" })
	}
	all := slices.DeleteFunc(filepath.SplitList(path), func(dir string) bool { return !filepath.IsAbs(dir) })
	for _, dir := range all {
		if !hasClient(dir) {
			keep = append(keep, dir)
		}
	}
	for _, tool := range tools {
		had := find(all, tool)
		if had == "" || find(keep, tool) != "" {
			continue
		}
		file, err := filepath.EvalSymlinks(had)
		if err != nil {
			return "", err
		}
		if dir := filepath.Dir(file); !hasClient(dir) && find([]string{dir}, tool) != "" {
			keep = append(keep, dir)
			continue
		}
		return "", fmt.Errorf("%s is only in a directory that also holds an AI client (%s); put it in another directory of PATH to run these tests", tool, filepath.Dir(had))
	}
	return strings.Join(keep, string(os.PathListSeparator)), nil
}

func TestCLITestsAreIsolated(t *testing.T) {
	for _, name := range cliRealClients {
		if file, err := exec.LookPath(name); err == nil {
			t.Errorf("the tests can run the real %s: %s", name, file)
		}
	}
	for _, entry := range os.Environ() {
		if key, _, _ := strings.Cut(entry, "="); clientVariable(key) {
			t.Errorf("%s reaches the tests", key)
		}
	}
	home, err := os.UserHomeDir()
	if err != nil || !strings.HasPrefix(filepath.Base(home), "vecnet-cli-home-") {
		t.Errorf("home of the tests: %s %v", home, err)
	}
}

func TestPathWithoutClients(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	program := func(dir, name string) string {
		t.Helper()
		file := filepath.Join(root, dir, platform.Exe(name))
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
			t.Fatal(err)
		}
		return file
	}
	list := func(dirs ...string) string {
		for i, dir := range dirs {
			dirs[i] = filepath.Join(root, dir)
		}
		return strings.Join(dirs, string(os.PathListSeparator))
	}
	program("plain", "git")
	program("mixed", "claude")
	program("mixed", "tool")
	program("other", "tool")
	node := program("node", "node")

	got, err := pathWithoutClients(list("mixed", "plain", "other"), []string{"git", "tool", "absent"})
	if want := list("plain", "other"); err != nil || got != want {
		t.Fatalf("got %q %v, want %q", got, err, want)
	}
	if got, err = pathWithoutClients(list("mixed", "plain"), []string{"tool"}); err == nil || !strings.Contains(err.Error(), "tool is only in a directory") {
		t.Fatalf("a tool that would be lost: %q %v", got, err)
	}
	if err := os.Symlink(node, filepath.Join(root, "mixed", platform.Exe("node"))); err != nil {
		t.Skipf("no links here: %v", err)
	}
	got, err = pathWithoutClients(list("mixed", "plain"), []string{"node"})
	if want := list("plain", "node"); err != nil || got != want {
		t.Fatalf("got %q %v, want %q", got, err, want)
	}
}
