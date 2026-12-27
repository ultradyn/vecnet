//go:build windows

package cli

import (
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// Both shells have to hand each word of shellQuoteCases to a program as it was.
func TestShellQuoteInBothShellsOfWindows(t *testing.T) {
	node, err := exec.LookPath("node.exe")
	if err != nil {
		t.Skip("node.exe is not here: ", err)
	}
	script := filepath.Join(t.TempDir(), "args.mjs")
	if err := os.WriteFile(script, []byte("console.log(JSON.stringify(process.argv.slice(2)));"), 0o600); err != nil {
		t.Fatal(err)
	}
	var want []string
	line := "node.exe " + script
	if word, ok := shellQuoteFor("windows", script); ok {
		line = "node.exe " + word
	}
	for _, value := range slices.Sorted(maps.Keys(shellQuoteCases)) {
		// cmd.exe reads a command line of the console's code page, and that of a runner
		// may not have the letters of the others.
		ascii := !slices.ContainsFunc([]rune(value), func(r rune) bool { return r > 0x7e })
		if word, ok := shellQuoteFor("windows", value); ok && ascii {
			want = append(want, value)
			line += " " + word
		}
	}
	check := func(shell string, cmd *exec.Cmd) {
		t.Helper()
		cmd.Env = append(os.Environ(), "PATH="+filepath.Dir(node)+";"+os.Getenv("PATH"))
		var errs strings.Builder
		cmd.Stderr = &errs
		out, err := cmd.Output()
		var got []string
		if err != nil || json.Unmarshal(out, &got) != nil || !slices.Equal(got, want) {
			t.Errorf("%s: %v\n%s\ngave %s\nwant %q\n%s", shell, err, line, out, want, &errs)
		}
	}
	cmd := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"))
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd.exe /d /s /c "` + line + `"`, HideWindow: true, CreationFlags: 0x08000000}
	check("cmd.exe", cmd)
	launcherTestNeedsPowerShell(t)
	check("PowerShell", launcherTestScript(t, t.Context(), line))
}
