//go:build linux

package cli

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// In Claude Code exit code 2 blocks a prompt or counts as a wake. A Go program
// that runs out of memory exits with it too.
func TestInstalledCommandExitCodes(t *testing.T) {
	bin := filepath.Join(t.TempDir(), `it's a "dir"`, "vecnet")
	if err := os.MkdirAll(filepath.Dir(bin), 0o700); err != nil {
		t.Fatal(err)
	}
	hook, waiter := localHookCommand(bin, "claude", "prompt"), localWaiterCommand(bin)
	check := func(command string, want int, says string) {
		t.Helper()
		cmd := exec.Command("sh", "-c", command)
		var errs strings.Builder
		cmd.Stderr = &errs
		err := cmd.Run()
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			t.Fatal(err)
		}
		if got := cmd.ProcessState.ExitCode(); got != want || !strings.Contains(errs.String(), says) {
			t.Errorf("%s: exit %d, want %d; stderr %q, want %q", command, got, want, errs.String(), says)
		}
	}
	for _, code := range []int{0, 1, 2, 42, 139} {
		if err := os.WriteFile(bin, fmt.Appendf(nil, "#!/bin/sh\necho \"got $*\" >&2\nexit %d\n", code), 0o700); err != nil {
			t.Fatal(err)
		}
		wake := 0
		if code == 42 {
			wake = 2
		}
		check(hook, 0, "got local hook --client claude --event prompt\n")
		check(waiter, wake, "got local waiter --client claude\n")
	}
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	check(hook, 0, "vecnet") // each shell has its own words for it
	check(waiter, 0, "vecnet")
}

func TestOwnedLocalCommand(t *testing.T) {
	const bin = "/opt/node/lib/node_modules/vecnet/native/linux-x64/vecnet"
	for got, want := range map[string]string{
		localHookCommand(bin, "claude", "prompt"):       bin + " local hook --client claude --event prompt || exit 0",
		localWaiterCommand(bin):                         bin + " local waiter --client claude; [ $? -eq 42 ] && exit 2; exit 0",
		localHookCommand(bin, "agy", "pre-invocation"):  "exec " + bin + " local hook --client agy --event pre-invocation",
		localHookCommand("/a b/vecnet", "agy", "stop"):  "exec '/a b/vecnet' local hook --client agy --event stop",
		localHookCommand("/it's/vecnet", "claude", "x"): `'/it'"'"'s/vecnet' local hook --client claude --event x || exit 0`,
	} {
		if got != want {
			t.Errorf("got  %s\nwant %s", got, want)
		}
	}

	for _, path := range []string{bin, "/vecnet", "/usr/local/bin/vecnet", "/a b/vecnet", "/it's a \"dir\"/$x/vecnet"} {
		hook, waiter, agy := localHookCommand(path, "claude", "session-start"), localWaiterCommand(path), localHookCommand(path, "agy", "stop")
		for _, command := range []string{
			hook, waiter, agy,
			strings.Replace(hook, " || ", " --limit 5 --name a.b/c-d || ", 1), strings.Replace(hook, " --event", " --limit 5 --event", 1),
			strings.Replace(waiter, "; ", " --limit 5; ", 1),
			agy + " --limit 5 --name x",
		} {
			if !ownedLocalCommand(command) {
				t.Errorf("not recognised: %s", command)
			}
		}
	}

	hook, waiter, agy := localHookCommand(bin, "claude", "prompt"), localWaiterCommand(bin), localHookCommand(bin, "agy", "stop")
	for _, command := range []string{
		"", "vecnet", bin,
		"vecnet hook --profile p --event user-prompt", hookCommand(bin, "p", "user-prompt", true, "vecnet-p"), hookCommand(bin, "local", "post-tool", false, ""),
		bin + ` local send claude:x "text"`, bin + " local inbox || exit 0", bin + " local mcp --client claude",
		// Ours, with something of somebody else's.
		"echo hi; " + hook, "FOO=1 " + hook, hook + "; echo hi", hook + "\n", hook + "\necho hi", "\n" + hook, "exec " + hook, waiter + "0",
		waiter + "; true", "(" + waiter + ")", agy + " && true", agy + " > /tmp/log", agy + " || exit 0", agy + " | tee x",
		strings.Replace(hook, " || ", " $(date) || ", 1), strings.Replace(hook, " || ", " --flag $(date) || ", 1),
		strings.Replace(hook, " || ", " --flag 'a;b' || ", 1), strings.Replace(hook, " || ", " --flag || ", 1),
		strings.Replace(hook, " || exit 0", "", 1), strings.TrimPrefix(agy, "exec "), strings.Replace(waiter, "42", "43", 1),
		// Other programs, and quotes that end early.
		localHookCommand("/usr/bin/other", "claude", "prompt"), localHookCommand("/usr/bin/myvecnet", "claude", "prompt"),
		localHookCommand("/usr/bin/vecnet/other", "claude", "prompt"), localWaiterCommand("/opt/vecnet-wrapper"),
		`'/a'; rm -r '/vecnet' local hook --client claude --event prompt || exit 0`,
		`'/a' '/vecnet' local hook --client claude --event prompt || exit 0`,
	} {
		if ownedLocalCommand(command) {
			t.Errorf("taken for ours: %s", command)
		}
	}
}
