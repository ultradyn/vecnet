//go:build unix

package cli_test

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/cli"
)

// TestPrincipalRotateChild is the process that the test below starts: a command with
// a stdout of its own.
func TestPrincipalRotateChild(t *testing.T) {
	if os.Getenv("VECNET_TEST_ROTATE_CHILD") != "1" {
		return
	}
	os.Exit(cli.Run(strings.Split(os.Getenv("VECNET_TEST_ROTATE_ARGS"), "\n"), strings.NewReader(""), os.Stdout, os.Stderr, os.Getenv))
}

// A write to a pipe that nobody reads would end the process with SIGPIPE before it
// could say that the secret is lost.
func TestPrincipalRotateClosedPipe(t *testing.T) {
	rotateCases(t, func(t *testing.T, tc rotateCase) {
		op := profileUser(t, tc.env.URL, tc.env.OperatorSecret)
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer writer.Close()
		_ = reader.Close()
		cmd := exec.Command(os.Args[0], "-test.run=^TestPrincipalRotateChild$")
		cmd.Env = []string{"CLI_TEST_ISOLATED=1", "VECNET_TEST_ROTATE_CHILD=1", "VECNET_TEST_ROTATE_ARGS=" + strings.Join(tc.args, "\n")}
		for k, v := range op.env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
		var errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = writer, &errb
		if err := cmd.Run(); cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1 {
			t.Fatalf("%v, want exit 1; %q", err, errb.String())
		}
		wantUnwrittenNote(t, tc, errb.String())
		if rotatedSecret.MatchString(errb.String()) {
			t.Error("stderr holds the new secret")
		}
		wantCredential(t, tc.env, "old secret", tc.old, false)
	})
}
