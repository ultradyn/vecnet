//go:build unix

package cli_test

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/testhub"
)

// closedPipe runs a command in a process of its own whose stdout is a pipe that
// nobody reads, and returns its stderr. SIGPIPE would end it without a word.
func closedPipe(t *testing.T, u *user, args ...string) string {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	_ = reader.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestPrincipalRotateChild$")
	cmd.Env = []string{"CLI_TEST_ISOLATED=1", "VECNET_TEST_ROTATE_CHILD=1", "VECNET_TEST_ROTATE_ARGS=" + strings.Join(args, "\n")}
	for k, v := range u.env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = writer, &errb
	if err := cmd.Run(); cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1 {
		t.Fatalf("vecnet %s: %v, want exit 1; stderr %q", strings.Join(args, " "), err, errb.String())
	}
	return errb.String()
}

func TestUnwrittenOkClosedPipe(t *testing.T) {
	env := testhub.Start(t)
	op := profileUser(t, env.URL, env.OperatorSecret)
	peer, secret := env.NewPeer("session", "alice")
	wantAll(t, "stderr", closedPipe(t, op, "peer", "disable", peer), "disabled "+peer+", but the output could not be written: ", "broken pipe")
	wantAll(t, "stderr", closedPipe(t, op, "--json", "peer", "enable", peer), "enabled "+peer+", but the output could not be written: ", "broken pipe")
	alice := profileUser(t, env.URL, secret)
	wantAll(t, "stderr", closedPipe(t, alice, "ack", "e1.0"), "acked e1.0, but the output could not be written: ", "broken pipe")
}
