//go:build unix

package cli

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestClosedPipeChild is the process that ClosedPipe starts: a command with a stdout of
// its own.
func TestClosedPipeChild(t *testing.T) {
	if os.Getenv("VECNET_TEST_PIPE_CHILD") != "1" {
		return
	}
	extendCodexHubBudget(t)
	os.Exit(Run(strings.Split(os.Getenv("VECNET_TEST_PIPE_ARGS"), "\n"), strings.NewReader(""), os.Stdout, os.Stderr, os.Getenv))
}

// ClosedPipe runs a command in a process of its own whose stdout is a pipe that nobody
// reads, and returns its stderr. SIGPIPE would end it without a word.
func ClosedPipe(t *testing.T, env map[string]string, args ...string) string {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	_ = reader.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestClosedPipeChild$")
	cmd.Env = []string{"CLI_TEST_ISOLATED=1", "VECNET_LOCAL_MAINTENANCE=0", "VECNET_TEST_PIPE_CHILD=1", "VECNET_TEST_PIPE_ARGS=" + strings.Join(args, "\n")}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = writer, &errb
	if err := cmd.Run(); cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1 {
		t.Fatalf("vecnet %s: %v, want exit 1; stderr %q", strings.Join(args, " "), err, errb.String())
	}
	return errb.String()
}

func TestUnwrittenCodexClosedPipe(t *testing.T) {
	f := newBindFixture(t)
	for _, tc := range []struct {
		verb, done string
		bindings   int
	}{{"bind", "bound p to Codex thread " + bindT1, 1}, {"unbind", "unbound Codex binding", 0}} {
		errs := ClosedPipe(t, f.env, "codex", tc.verb, "--thread", bindT1)
		if !strings.Contains(errs, "vecnet: "+tc.done+", but the output could not be written: ") || !strings.Contains(errs, "broken pipe") {
			t.Errorf("%s: stderr %q", tc.verb, errs)
		}
		if n := len(f.entries()); n != tc.bindings {
			t.Errorf("%s: %d bindings, want %d", tc.verb, n, tc.bindings)
		}
	}
}
