package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/testhub"
)

// noSpace is a stdout on a full disk.
type noSpace struct{}

func (noSpace) Write([]byte) (int, error) { return 0, errors.New("no space left on device") }

// brokenRun runs a command whose stdout cannot be written and returns its stderr.
func brokenRun(t *testing.T, env func(string) string, args ...string) string {
	t.Helper()
	var errs bytes.Buffer
	if code := Run(args, strings.NewReader(""), noSpace{}, &errs, env); code != 1 {
		t.Errorf("vecnet %s: exit %d, want 1; stderr %q", strings.Join(args, " "), code, errs.String())
	}
	return errs.String()
}

const brokenOutput = ", but the output could not be written: no space left on device\n"

func TestUnwrittenClaudeCommandsSayWhatWasDone(t *testing.T) {
	const legacy = " (the legacy hook path is unchanged)"
	for _, form := range []string{"", "--json"} {
		f := newClaudeCanaryFixture(t)
		env := func(k string) string { return f.env[k] }
		run := func(want string, args ...string) {
			t.Helper()
			if form != "" {
				args = append([]string{form}, args...)
			}
			if got := brokenRun(t, env, args...); got != "vecnet: "+want+brokenOutput {
				t.Errorf("%q: stderr %q", args, got)
			}
		}
		run("claude native canary enabled for this recipient"+legacy, "--net", "p", "claude", "canary", "enable")
		if n := len(f.document(t).Canary); n != 1 {
			t.Errorf("%d canary records, want 1", n)
		}
		run("claude native canary disabled for this recipient"+legacy, "--net", "p", "claude", "canary", "disable")
		run("claude registration disabled for this recipient"+legacy, "--net", "p", "claude", "disable")
		run("claude registration enabled for this recipient"+legacy, "--net", "p", "claude", "enable")
		run("claude passive registration disabled globally"+legacy, "claude", "disable")
		run("claude passive registration enabled globally"+legacy, "claude", "enable")

		home, resolveEnv := claudeStatusFixture(t)
		id := "dly_00000000000000000000000001"
		claudeDeliveryLedger(t, home, map[string]string{
			claudeDeliveryClaimKey(id): claudeDeliveryClaimJSON(t, map[string]any{
				"state": "uncertain", "disposition": "uncertain", "dispositionReason": "restart_may_have_written",
			}),
			"claude-claims:scope:" + claudeDeliveryScopeKey(): `{"v":1,"generation":"` + claudeDeliveryTestGen + `","cursor":"e1.1","blockedPendingLimit":false,"updatedAt":6000}`,
		})
		env = func(k string) string { return resolveEnv[k] }
		run("claude resolve: "+id+" held inbox-only; it stays readable and is never acknowledged",
			"--net", "p", "claude", "resolve", id, "--expect-generation", claudeDeliveryTestGen, "--keep-inbox")
	}
}

func TestUnwrittenProfileCommandsSayWhatWasDone(t *testing.T) {
	e := testhub.Start(t)
	clone := e.CloneDB(t)
	for _, form := range []string{"", "--json"} {
		path, env := pinnedUser(t, e)
		for _, tc := range []struct{ want, hub, args string }{
			{"profile identity saved", e.URL, "profile pin"},
			{"profile repointed, and its identity saved", clone.URL, "profile repoint " + clone.URL},
			{"profile repointed; identity will be pinned on the next command", e.URL, "profile repoint --force " + e.URL},
		} {
			if got := brokenRun(t, env, strings.Fields(form+" "+tc.args)...); got != "vecnet: "+tc.want+brokenOutput {
				t.Errorf("%s %s: stderr %q", form, tc.args, got)
			}
			if cfg, err := loadConfig(path); err != nil || cfg.Profiles["p"].Hub != tc.hub {
				t.Errorf("%s: the profile has hub %q, want %q (%v)", tc.args, cfg.Profiles["p"].Hub, tc.hub, err)
			}
		}
	}
}

func TestUnwrittenCodexCommandsSayWhatWasDone(t *testing.T) {
	f := newBindFixture(t)
	run := func(want string, args ...string) {
		t.Helper()
		var errs bytes.Buffer
		a := &app{ctx: context.Background(), stdin: strings.NewReader(""), stdout: noSpace{}, stderr: &errs, getenv: func(k string) string { return f.env[k] }}
		rest, _, err := a.parseGlobal(args)
		if err == nil {
			err = a.cmdCodex(rest, func() time.Time { return f.now })
		}
		if code := a.exit(err); code != 1 || !strings.HasSuffix(errs.String(), "vecnet: "+want+brokenOutput) {
			t.Errorf("%q: exit %d, stderr %q", args, code, errs.String())
		}
	}
	run("bound p to Codex thread "+bindT1, "bind", "--thread", bindT1)
	if n := len(f.entries()); n != 1 {
		t.Fatalf("%d bindings, want 1", n)
	}
	run("unbound Codex binding", "unbind", "--thread", bindT1)
	if n := len(f.entries()); n != 0 {
		t.Fatalf("%d bindings, want none", n)
	}
	for _, form := range []string{"", "--json"} {
		settings := filepath.Join(t.TempDir(), "hooks.json")
		args := []string{"setup", "--thread", bindT1, "--settings", settings, "--bin", "vecnet"}
		if form != "" {
			args = append([]string{form}, args...)
		}
		run("bound p to Codex thread "+bindT1+" and installed its hooks", args...)
		if _, err := os.Stat(settings); err != nil || len(f.entries()) != 1 {
			t.Fatalf("the setup is not there: %v, %d bindings", err, len(f.entries()))
		}
	}
}

// codex status changes nothing, so its lost text is no error, as for other commands
// that only read.
func TestUnwrittenCodexStatusIsNoError(t *testing.T) {
	f := newBindFixture(t)
	f.bind("p", bindT1)
	var errs bytes.Buffer
	a := &app{ctx: context.Background(), stdin: strings.NewReader(""), stdout: noSpace{}, stderr: &errs, getenv: func(k string) string { return f.env[k] }}
	err := a.cmdCodex([]string{"status", "--thread", bindT1}, func() time.Time { return f.now })
	if code := a.exit(err); code != 0 || errs.Len() != 0 {
		t.Errorf("exit %d, stderr %q, want 0 and nothing", code, errs.String())
	}
}

func TestUnwrittenRebindSaysWhatWasDone(t *testing.T) {
	env, path, _ := sessionHub(t)
	noVecnetProfile(env)
	get := func(k string) string { return env[k] }
	want := func(done string) {
		t.Helper()
		if got := brokenRun(t, get, "hook", "rebind", "--profile", "p"); !strings.HasPrefix(got, "vecnet: "+done) || !strings.HasSuffix(got, brokenOutput) || strings.Count(got, "vecnet: ") != 1 {
			t.Errorf("stderr %q, want %q", got, done)
		}
	}
	want("profile p's hook will bind to the next Claude Code session whose hook runs before ")
	env["CLAUDE_CODE_SESSION_ID"] = "S2"
	want("profile p's hook is now bound to this Claude Code session (S2)" + brokenOutput)
	want("profile p's hook is already bound to this Claude Code session (S2)" + brokenOutput)
	if s := readHookState(t, path); s.Session != "S2" {
		t.Errorf("the hook is bound to %q", s.Session)
	}
	delete(env, "CLAUDE_CODE_SESSION_ID")
	env["PI_SESSION_ID"] = "P1"
	want("profile p's hook will bind to this pi session (P1) at its next hook run before ")
}

func TestUnwrittenLauncherCommandsSayWhatWasDone(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the service manager here is a shell script")
	}
	f := newLauncherFixture(t, "launcher")
	run := func(want string, args ...string) {
		t.Helper()
		errs := brokenRun(t, func(k string) string { return f.env[k] }, append([]string{"--net", "launcher/test", "launcher"}, args...)...)
		if !strings.HasSuffix(errs, "vecnet: "+want+brokenOutput) || strings.Contains(errs, "vn_peer_LAUNCHER_TEST") {
			t.Errorf("%s: stderr %q, want %q", args[0], errs, want)
		}
	}
	run("the launcher of profile "+f.paths.Name+" was set up in "+f.paths.Config, append(f.setup, "--write")...)
	bin := t.TempDir()
	for name, body := range map[string]string{"node": "echo v22.23.3", "vecnet": "exit 0", "systemctl": "exit 0"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	f.env["PATH"] = bin
	run("the launcher of profile "+f.paths.Name+" was installed as "+f.paths.Unit,
		"install", "--source", launcherTestSource(t), "--vecnet-bin", filepath.Join(bin, "vecnet"), "--write")
	if _, err := os.Stat(f.paths.Unit); err != nil {
		t.Error(err)
	}
}
