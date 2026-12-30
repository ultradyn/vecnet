//go:build unix

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

const closedPipeArgs = "VECNET_HUB_TEST_CLOSED_PIPE"

// TestClosedPipeChild is no test: it is the command that TestClosedPipeSaysWhatHappened starts.
func TestClosedPipeChild(t *testing.T) {
	args := os.Getenv(closedPipeArgs)
	if args == "" {
		t.Skip("only as a child process")
	}
	os.Exit(exitCode(run(context.Background(), strings.Split(args, "\n"), os.Stdout, noEnv), os.Stderr))
}

// Go ends a process that writes to a closed standard output, without a word.
func TestClosedPipeSaysWhatHappened(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"init", "--data-dir", dir, "--operator-name", "Someone"}, "the operator was not created"},
		{[]string{"identity", "rotate", "--data-dir", dir, "--yes"}, "the identity was not rotated"},
	} {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		r.Close()
		var stderr bytes.Buffer
		cmd := exec.Command(os.Args[0], "-test.run=^TestClosedPipeChild$")
		cmd.Env = append(os.Environ(), closedPipeArgs+"="+strings.Join(c.args, "\n"))
		cmd.Stdout, cmd.Stderr = w, &stderr
		err = cmd.Run()
		w.Close()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(stderr.String(), c.want) {
			t.Errorf("%s: %v\n%s", c.args[0], err, stderr.String())
		}
	}
	if rows, _ := storedOperators(t, dir, ""); rows != 0 {
		t.Errorf("%d rows stored", rows)
	}
}
