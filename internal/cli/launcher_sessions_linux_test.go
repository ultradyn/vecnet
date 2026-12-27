//go:build linux

package cli

import (
	"bytes"
	"context"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// launcherPTY opens a pseudoterminal so stdin and stdout are real terminals.
func launcherPTY(t *testing.T) (master, stdin, stdout *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { master.Close() })
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	n, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile("/dev/pts/"+strconv.Itoa(n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { slave.Close() })
	dup, err := unix.Dup(int(slave.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	stdout = os.NewFile(uintptr(dup), slave.Name())
	t.Cleanup(func() { stdout.Close() })
	return master, slave, stdout
}

// A later look at a launcher is covered by a prior agreement only when nothing
// got worse: same or fewer known sessions without a new reason, or unknown after
// agreeing to unknown.
func TestLauncherEndsSessionsTerminalTransitions(t *testing.T) {
	meta := launcherManaged{Profile: "p1", ConfigPath: "/a/config.json"}
	type step struct {
		says     launcherSays
		wantErr  bool
		prompts  int
		warnings int
	}
	for name, tc := range map[string]struct {
		yes, json bool
		input     string
		steps     []step
	}{
		"silent 0 then unknown asks and refuses": {
			input: "n\n",
			steps: []step{
				{launcherSays{sessions: 0}, false, 0, 0},
				{launcherSays{sessions: -1, why: "this version does not say how many"}, true, 1, 1},
			},
		},
		"silent 0 then unknown accepted covers renewed unknown": {
			input: "y\n",
			steps: []step{
				{launcherSays{sessions: 0}, false, 0, 0},
				{launcherSays{sessions: -1, why: "it last said how many 2m0s ago"}, false, 1, 1},
				{launcherSays{sessions: -1, why: "it last said how many 2m35s ago"}, false, 1, 1},
			},
		},
		"silent 0 then why asks and refuses": {
			input: "n\n",
			steps: []step{
				{launcherSays{sessions: 0}, false, 0, 0},
				{launcherSays{sessions: 0, why: "it could not be asked to take no new job: full"}, true, 1, 1},
			},
		},
		"silent 0 then why accepted covers renewed why": {
			input: "y\n",
			steps: []step{
				{launcherSays{sessions: 0}, false, 0, 0},
				{launcherSays{sessions: 0, why: "it could not be asked to take no new job: full"}, false, 1, 1},
				{launcherSays{sessions: 0, why: "it could not be asked to take no new job: full"}, false, 1, 1},
			},
		},
		"known 1 then unknown asks again": {
			input: "y\nn\n",
			steps: []step{
				{launcherSays{sessions: 1}, false, 1, 1},
				{launcherSays{sessions: -1, why: "its status.json is damaged"}, true, 2, 2},
			},
		},
		"known 2 covers 2, 1, 0 and re-asks on new why": {
			input: "y\nn\n",
			steps: []step{
				{launcherSays{sessions: 2}, false, 1, 1},
				{launcherSays{sessions: 2}, false, 1, 1},
				{launcherSays{sessions: 1}, false, 1, 1},
				{launcherSays{sessions: 0}, false, 1, 1},
				{launcherSays{sessions: 1}, false, 1, 1},
				{launcherSays{sessions: 1, age: 2 * time.Minute, why: "it last said how many 2m0s ago"}, true, 2, 2},
			},
		},
		"known 2 with why covers renewed why and clean fewer, asks on unknown": {
			input: "y\nn\n",
			steps: []step{
				{launcherSays{sessions: 2, age: 2 * time.Minute, why: "it last said how many 2m0s ago"}, false, 1, 1},
				{launcherSays{sessions: 2, age: 2*time.Minute + 35*time.Second, why: "it last said how many 2m35s ago"}, false, 1, 1},
				{launcherSays{sessions: 1}, false, 1, 1},
				{launcherSays{sessions: -1, why: "it has not said yet how many"}, true, 2, 2},
			},
		},
		"drain failure exact N does not cover stale at least N": {
			input: "y\nn\n",
			steps: []step{
				{launcherSays{sessions: 2, age: 0, why: "it could not be asked to take no new job: full"}, false, 1, 1},
				{launcherSays{sessions: 2, age: 0, why: "it could not be asked to take no new job: full"}, false, 1, 1},
				{launcherSays{sessions: 1, age: 0, why: "it could not be asked to take no new job: full"}, false, 1, 1},
				{launcherSays{sessions: 2}, false, 1, 1},
				{launcherSays{sessions: 2, age: 2 * time.Minute, why: "it last said how many 2m0s ago"}, true, 2, 2},
			},
		},
		"stale at least N does not cover drain failure exact N": {
			input: "y\nn\n",
			steps: []step{
				{launcherSays{sessions: 2, age: 2 * time.Minute, why: "it last said how many 2m0s ago"}, false, 1, 1},
				{launcherSays{sessions: 1, age: 2*time.Minute + 35*time.Second, why: "it last said how many 2m35s ago"}, false, 1, 1},
				{launcherSays{sessions: 2}, false, 1, 1},
				{launcherSays{sessions: 2, age: 0, why: "it could not be asked to take no new job: permission denied"}, true, 2, 2},
			},
		},
		"stale at least N does not cover drain failure at 0": {
			input: "y\nn\n",
			steps: []step{
				{launcherSays{sessions: 2, age: 2 * time.Minute, why: "it last said how many 2m0s ago"}, false, 1, 1},
				{launcherSays{sessions: 0, age: 0, why: "it could not be asked to take no new job: permission denied"}, true, 2, 2},
			},
		},
		"agreeing to both drain failure and stale covers same or better, asks on higher": {
			input: "y\ny\nn\n",
			steps: []step{
				{launcherSays{sessions: 2, age: 0, why: "it could not be asked to take no new job: full"}, false, 1, 1},
				{launcherSays{sessions: 2, age: 2 * time.Minute, why: "it last said how many 2m0s ago"}, false, 2, 2},
				{launcherSays{sessions: 1, age: 0, why: "it could not be asked to take no new job: full"}, false, 2, 2},
				{launcherSays{sessions: 2, age: 3 * time.Minute, why: "it last said how many 3m0s ago"}, false, 2, 2},
				{launcherSays{sessions: 2}, false, 2, 2},
				{launcherSays{sessions: 3}, true, 3, 3},
			},
		},
		"yes warns separately for drain failure and stale without asking": {
			yes: true,
			steps: []step{
				{launcherSays{sessions: 2, age: 0, why: "it could not be asked to take no new job: full"}, false, 0, 1},
				{launcherSays{sessions: 2, age: 2 * time.Minute, why: "it last said how many 2m0s ago"}, false, 0, 2},
				{launcherSays{sessions: 2, age: 2*time.Minute + 35*time.Second, why: "it last said how many 2m35s ago"}, false, 0, 2},
				{launcherSays{sessions: 2}, false, 0, 2},
			},
		},
		"unknown accepted asks again if known sessions appear": {
			input: "y\nn\n",
			steps: []step{
				{launcherSays{sessions: -1, why: "it has not said yet how many"}, false, 1, 1},
				{launcherSays{sessions: -1, why: "it has not said yet how many"}, false, 1, 1},
				{launcherSays{sessions: 2}, true, 2, 2},
			},
		},
		"yes warns on silent 0 then unknown without asking": {
			yes: true,
			steps: []step{
				{launcherSays{sessions: 0}, false, 0, 0},
				{launcherSays{sessions: -1, why: "this version does not say how many"}, false, 0, 1},
				{launcherSays{sessions: -1, why: "this version does not say how many"}, false, 0, 1},
			},
		},
		"yes warns on silent 0 then why without asking": {
			yes: true,
			steps: []step{
				{launcherSays{sessions: 0}, false, 0, 0},
				{launcherSays{sessions: 0, why: "it could not be asked to take no new job: full"}, false, 0, 1},
				{launcherSays{sessions: 0, why: "it could not be asked to take no new job: full"}, false, 0, 1},
			},
		},
		"json warns on unknown without asking, refuses known > 0": {
			json: true,
			steps: []step{
				{launcherSays{sessions: 0}, false, 0, 0},
				{launcherSays{sessions: -1, why: "this version does not say how many"}, false, 0, 1},
				{launcherSays{sessions: 1}, true, 0, 2},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			master, stdin, stdout := launcherPTY(t)
			if tc.input != "" {
				if _, err := master.WriteString(tc.input); err != nil {
					t.Fatal(err)
				}
			}
			var errs bytes.Buffer
			a := &app{ctx: context.Background(), json: tc.json, stdin: stdin, stdout: stdout, stderr: &errs}
			ends := a.launcherEndsSessions(tc.yes)
			for i, s := range tc.steps {
				err := ends(meta, s.says)
				if (err != nil) != s.wantErr {
					t.Fatalf("step %d: err=%v wantErr=%t\nstderr=%s", i, err, s.wantErr, &errs)
				}
				if got := strings.Count(errs.String(), "restart it now? [y/N]"); got != s.prompts {
					t.Fatalf("step %d: prompts=%d want=%d\nstderr=%s", i, got, s.prompts, &errs)
				}
				if got := strings.Count(errs.String(), "the upgrade restarts launcher "); got != s.warnings {
					t.Fatalf("step %d: warnings=%d want=%d\nstderr=%s", i, got, s.warnings, &errs)
				}
			}
		})
	}
}

// End-to-end: an interactive repair sees 0 sessions before reload, then status.json
// disappears before restart. The pre-restart check warns, prompts on the terminal,
// and respects "n" without restarting.
func TestLauncherExplicitRepairTerminalAsksWhenStatusDisappearsBeforeRestart(t *testing.T) {
	f, a, project, art, state := launcherUpgradeFixture(t, true)
	launcherTestSessions(t, f, 0)
	launcherTestOnRestart(t, state, "on-reload", `rm -f "$status"`)

	master, stdin, stdout := launcherPTY(t)
	if _, err := master.WriteString("n\n"); err != nil {
		t.Fatal(err)
	}
	var errs bytes.Buffer
	a.stdin, a.stdout, a.stderr = stdin, stdout, &errs
	a.launcherEnds = a.launcherEndsSessions(false)

	_, err := a.repairLauncherArtifactFor(project, art, false)
	if err == nil || !strings.Contains(err.Error(), "not restarted, as you chose") {
		t.Fatalf("expected refusal, got err=%v\nstderr=%s", err, &errs)
	}
	if strings.Contains(launcherTestCommands(t, state), "--user restart ") {
		t.Fatalf("restarted after refusal: %s", launcherTestCommands(t, state))
	}
	if !strings.Contains(errs.String(), "does not say how many") || !strings.Contains(errs.String(), "restart it now? [y/N]") {
		t.Fatalf("expected warning and prompt on stderr, got:\n%s", &errs)
	}
}
