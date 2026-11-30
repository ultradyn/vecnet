package cli_test

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/cli"
)

// hookAuditStaleInstall is what `hook install --profile p --mcp --write`
// wrote before the SessionStart hook existed.
const hookAuditStaleInstall = `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"vecnet hook --profile p --event user-prompt --mcp vecnet-p","timeout":5}]}],"PostToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"vecnet hook --profile p --event post-tool --mcp vecnet-p","timeout":5}]}]}}`

// hookAuditProject is a plain project directory the test runs from.
func hookAuditProject(t *testing.T, settings string) string {
	t.Helper()
	isolateGitEnv(t)
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(root))
	if settings != "" {
		if err := cliFixtureMkdirAll(filepath.Join(root, ".claude"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := cliFixtureWriteFile(filepath.Join(root, ".claude", "settings.local.json"), []byte(settings), 0644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

const hookAuditWarning = "vecnet: warning: the Claude Code hooks for profile p"

// A stale install warns on stderr at every command that names the profile,
// except hook runs (below). stdout and the exit code stay the command's own.
func TestClaudeHookAuditWarnsOnOrdinaryCommands(t *testing.T) {
	u := installUser(t)
	project := hookAuditProject(t, "")
	code, clean, _ := u.run("guide")
	if code != 0 || strings.Contains(clean, "no SessionStart hook") {
		t.Fatalf("guide without hooks: exit=%d", code)
	}
	if err := cliFixtureMkdirAll(filepath.Join(project, ".claude"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureWriteFile(filepath.Join(project, ".claude", "settings.local.json"), []byte(hookAuditStaleInstall), 0644); err != nil {
		t.Fatal(err)
	}
	code, out, errs := u.run("guide")
	if code != 0 || out != clean {
		t.Fatalf("guide changed: exit=%d equal-output=%t", code, out == clean)
	}
	hookAuditWantWarning(t, errs)
}

func hookAuditWantWarning(t *testing.T, stderr string) {
	t.Helper()
	for _, want := range []string{hookAuditWarning, "no SessionStart hook", "vecnet hook install --profile p --mcp --write"} {
		if !strings.Contains(stderr, want) {
			t.Fatalf("stderr lacks %q: %q", want, stderr)
		}
	}
}

// Hook runs are left alone, stale hooks or not: their budget is delivery's,
// and their stderr is only read from Claude Code's debug log.
func TestClaudeHookAuditLeavesHookRunsAlone(t *testing.T) {
	u := installUser(t)
	hookAuditProject(t, hookAuditStaleInstall)
	run := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := cli.RunContext(context.Background(), args, strings.NewReader(`{"session_id":"S1"}`), &stdout, &stderr, u.getenv)
		return code, stdout.String(), stderr.String()
	}
	for _, args := range [][]string{{"hook", "--event", "user-prompt"}, {"hook", "--event", "post-tool"}, {"hook", "--event", "session-start"}} {
		code, out, errs := run(args...)
		if code != 0 || strings.Contains(errs, "warning") || strings.Contains(out, "warning") {
			t.Fatalf("%v: exit=%d stdout=%q stderr=%q", args, code, out, errs)
		}
	}
	code, _, errs := run("guide")
	if code != 0 {
		t.Fatalf("guide: exit=%d", code)
	}
	hookAuditWantWarning(t, errs)
}

// GIT_CEILING_DIRECTORIES ends the audit's walk as it ends git's own search:
// a settings file above the ceiling is not the session's, and a ceiling
// elsewhere on the machine changes nothing.
func TestClaudeHookAuditStopsAtCeiling(t *testing.T) {
	u := installUser(t)
	root := hookAuditProject(t, hookAuditStaleInstall)
	if err := cliFixtureMkdirAll(filepath.Join(root, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(root, "a")
	if err := cliFixtureMkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)
	if _, _, errs := u.run("guide"); !strings.Contains(errs, "no SessionStart hook") {
		t.Fatalf("an unrelated ceiling hid the repository's hooks: %q", errs)
	}
	u.env["GIT_CEILING_DIRECTORIES"] = root
	if _, _, errs := u.run("guide"); strings.Contains(errs, "warning") {
		t.Fatalf("hooks above the ceiling were reported: %q", errs)
	}
}

// A profile named with --net is audited like one named with VECNET_PROFILE;
// a run that names none is not.
func TestClaudeHookAuditHearsNetFlag(t *testing.T) {
	u := installUser(t)
	hookAuditProject(t, hookAuditStaleInstall)
	delete(u.env, "VECNET_PROFILE")
	if _, _, errs := u.run("guide"); strings.Contains(errs, "warning") {
		t.Fatalf("no profile named: %q", errs)
	}
	_, _, errs := u.run("--net", "p", "guide")
	hookAuditWantWarning(t, errs)
}

// Help, machine-run helpers and runs that name no profile stay quiet.
func TestClaudeHookAuditSilentWhereItShouldBe(t *testing.T) {
	u := installUser(t)
	hookAuditProject(t, hookAuditStaleInstall)
	if _, _, errs := u.run("help"); strings.Contains(errs, "warning") {
		t.Fatalf("help warned: %q", errs)
	}
	delete(u.env, "VECNET_PROFILE")
	if _, _, errs := u.run("guide"); strings.Contains(errs, "warning") {
		t.Fatalf("bare run warned: %q", errs)
	}
}
