//go:build windows

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/platform"
)

// Execute the actual installed Codex stanza in native PowerShell. The private
// fake executable records argv, so spaces, apostrophes and metacharacters must
// remain one literal executable path rather than a second shell command.
func TestCodexHookWindowsInstalledCommandPreservesArgv(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "agent tools & literal $value")
	if err := cliFixtureMkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "argv.json")
	name := "it's vecnet.exe"
	cliFixtureProgram(t, dir, name, "", cliFixtureProgramSpec{Kind: "argv", Log: log})
	bin := filepath.Join(dir, name)
	raw, changed, err := mergeCodexHooks(nil, bin)
	if err != nil || !changed {
		t.Fatalf("install: changed=%t err=%v", changed, err)
	}
	again, changed, err := mergeCodexHooks(raw, bin)
	if err != nil || changed || !bytes.Equal(raw, again) {
		t.Fatalf("not idempotent: changed=%t err=%v", changed, err)
	}
	var file struct{ Hooks map[string][]hookGroup }
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	for _, event := range codexHookEvents {
		groups := file.Hooks[event.key]
		if len(groups) != 1 || len(groups[0].Hooks) != 1 {
			t.Fatalf("%s: %+v", event.key, groups)
		}
		command := groups[0].Hooks[0].Command
		want := "& '" + strings.ReplaceAll(bin, "'", "''") + "' hook --client codex --event " + event.name
		if command != want {
			t.Fatalf("command=%q want=%q", command, want)
		}
		// The cold hosted ARM64 runner hit the old 10s process deadline at
		// 10.02s with no output. Allow bounded native PowerShell/process startup;
		// this does not change the timeout in the installed hook stanza.
		const startupBudget = 30 * time.Second
		if err := os.Remove(log); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), startupBudget)
		cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", command)
		platform.Background(cmd)
		started := time.Now()
		out, err := cmd.CombinedOutput()
		elapsed, contextErr := time.Since(started), ctx.Err()
		cancel()
		if err != nil {
			t.Fatalf("PowerShell event=%s elapsed=%s budget=%s context=%v: %v: %s", event.name, elapsed, startupBudget, contextErr, err, out)
		}
		t.Logf("PowerShell event=%s elapsed=%s context=%v", event.name, elapsed, contextErr)
		raw, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		args := []string{"hook", "--client", "codex", "--event", event.name}
		if !reflect.DeepEqual(got, args) {
			t.Fatalf("argv=%q want=%q", got, args)
		}
	}
	// Claude Code still uses Bash; it must not acquire PowerShell's call operator.
	claude := hookCommand(bin, "p", "user-prompt", false, "")
	if strings.HasPrefix(claude, "& ") || !strings.Contains(claude, "'\"'\"'") {
		t.Fatalf("Claude command lost POSIX quoting: %q", claude)
	}
}

// The Windows clipboard boundary must carry all Unicode text in UTF-16LE, not
// console-code-page bytes. The fake tool validates the BOM and decodes stdin.
func TestClipboardWindowsUTF16PreservesUnicode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "clipboard.txt")
	cliFixtureProgram(t, dir, "clip.exe", "", cliFixtureProgramSpec{Kind: "clipboard", Log: path})
	text := "R\u00e9sum\u00e9 \u4e16\u754c \U0001F680\r\nexact invitation\n"
	tool, err := copyClipboard(t.Context(), func(k string) string {
		if k == "PATH" {
			return dir
		}
		return ""
	}, text)
	if err != nil || tool != "clip.exe" {
		t.Fatalf("clipboard: %s %v", tool, err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != text {
		t.Fatalf("clipboard Unicode changed: %q %v", got, err)
	}
}

// Git for Windows installs git.exe as a launcher for the real git. When a
// probe's time is up, the real one must end too: it runs in the project, and
// Windows does not delete a directory that a process works in.
func TestGitProbeEndsTheLaunchedGit(t *testing.T) {
	tools, project := t.TempDir(), filepath.Join(t.TempDir(), "project")
	if err := cliFixtureMkdirAll(project, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(tools, "real git runs")
	cliFixtureProgram(t, tools, "git", "", cliFixtureProgramSpec{Kind: "git-launcher", Marker: marker})
	t.Setenv("PATH", tools)
	t.Cleanup(func() {
		// If the probe left it running, it must not outlive the test as well.
		raw, _ := os.ReadFile(marker)
		if pid, err := strconv.Atoi(string(raw)); err == nil && t.Failed() {
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Kill()
				_, _ = p.Wait()
			}
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	started := make(chan bool, 1)
	go func() {
		defer cancel()
		for ctx.Err() == nil {
			if _, err := os.Stat(marker); err == nil {
				started <- true
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		started <- false
	}()
	out, err := gitProbe(ctx, "-C", project, "rev-parse", "--show-toplevel").Output()
	if !<-started {
		t.Fatalf("the launcher never started the real git: %q %v", out, err)
	}
	if err == nil {
		t.Fatalf("a cancelled probe succeeded: %q", out)
	}
	if err := os.Remove(project); err != nil {
		t.Fatalf("the project is still in use after the probe ended: %v", err)
	}
}
