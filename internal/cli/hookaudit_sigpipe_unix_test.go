//go:build linux || darwin || dragonfly || freebsd || netbsd || openbsd

package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestClaudeHookAuditChild is the subprocess the test below re-executes: it
// runs one profile-named command with the process's own stdout and stderr,
// so a closed native pipe is the command's real output stream.
func TestClaudeHookAuditChild(t *testing.T) {
	if os.Getenv("HH_T03_AUDIT_CHILD") != "1" {
		return
	}
	os.Exit(RunContext(context.Background(), []string{"guide"}, strings.NewReader(""), os.Stdout, os.Stderr, os.Getenv))
}

// The audit's warning write to a closed stderr pipe must not kill the command
// before it dispatches: the write fails with EPIPE instead, and stdout and
// the exit code stay the command's own — the same as a run whose hooks are
// current and whose audit says nothing. Go raises SIGPIPE for writes to fds 1
// and 2 unless the program is notified of the signal, and the hook runs
// already carry that protection; the audit needs it for its one write.
func TestClaudeHookAuditClosedStderrKeepsTheCommand(t *testing.T) {
	testClaudeHookAuditStderr(t, false)
}

func TestClaudeHookAuditFullStderrKeepsTheCommand(t *testing.T) {
	testClaudeHookAuditStderr(t, true)
}

func testClaudeHookAuditStderr(t *testing.T, full bool) {
	t.Helper()
	home, root := t.TempDir(), t.TempDir()
	run := func() (int, []byte, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// A native subprocess must not inherit the coding agent's markers:
		// they change which settings the audit reads.
		var env []string
		for _, entry := range os.Environ() {
			key, _, _ := strings.Cut(entry, "=")
			if strings.HasPrefix(key, "CODEX_") || strings.HasPrefix(key, "CLAUDE_") || strings.HasPrefix(key, "VECNET_") || key == "HH_T03_AUDIT_CHILD" {
				continue
			}
			env = append(env, entry)
		}
		env = append(env,
			"HH_T03_AUDIT_CHILD=1",
			"HOME="+home,
			"VECNET_PROFILE=p",
			"GIT_CEILING_DIRECTORIES="+filepath.Dir(root),
		)
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Close()
		if full {
			defer reader.Close() // keep the reader open, without draining
			fillPipe(t, writer)
		} else {
			_ = reader.Close() // no reader: every write to stderr gets EPIPE
		}
		var out bytes.Buffer
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestClaudeHookAuditChild$")
		cmd.Env = env
		cmd.Dir = root
		cmd.Stdout = &out
		cmd.Stderr = writer
		err = cmd.Run()
		code := 0
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		}
		return code, out.Bytes(), err
	}

	// A current install: the audit has nothing to say.
	cleanCode, cleanOut, err := run()
	if err != nil || cleanCode != 0 || len(cleanOut) == 0 {
		t.Fatalf("clean run: exit=%d err=%v stdout=%q", cleanCode, err, cleanOut)
	}
	// A stale install writes a warning to the closed stderr pipe: the write
	// fails, and the command's stdout and exit code are still its own.
	settings := filepath.Join(root, ".claude", "settings.local.json")
	if err := os.MkdirAll(filepath.Dir(settings), 0755); err != nil {
		t.Fatal(err)
	}
	stale := `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"vecnet hook --profile p --event user-prompt","timeout":5}]}],"PostToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"vecnet hook --profile p --event post-tool","timeout":5}]}]}}`
	if err := os.WriteFile(settings, []byte(stale), 0644); err != nil {
		t.Fatal(err)
	}
	staleCode, staleOut, err := run()
	if err != nil {
		t.Fatalf("stale run failed with unavailable stderr: %v (exit=%d)", err, staleCode)
	}
	if staleCode != cleanCode {
		t.Fatalf("exit code changed: clean=%d stale=%d", cleanCode, staleCode)
	}
	if !bytes.Equal(cleanOut, staleOut) {
		t.Fatalf("stdout changed:\nclean: %q\nstale: %q", cleanOut, staleOut)
	}
}
