package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/testhub"
)

// brokenRun runs a command whose stdout cannot be written and returns its stderr.
func brokenRun(t *testing.T, env func(string) string, args ...string) string {
	t.Helper()
	var errs bytes.Buffer
	if code := Run(args, strings.NewReader(""), brokenWriter{}, &errs, env); code != 1 {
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
