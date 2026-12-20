package cli_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// homeProject makes the fixture user's home directory a plain (non-repository)
// directory and runs the test from there: `hook install` without --settings
// then targets <home>/.claude/settings.local.json.
func homeProject(t *testing.T, u *user) string {
	t.Helper()
	isolateGitEnv(t)
	home := u.env["HOME"]
	if err := cliFixtureMkdir(home, 0755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(home)
	// TMPDIR may itself be inside a checkout; keep discovery above the home.
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(home))
	return home
}

const configDirRefusal = "is Claude Code's own configuration directory's settings.local.json"

// <home>/.claude is Claude Code's configuration directory by default. Claude
// Code never loads its settings.local.json as user settings, so hooks written
// there run only in a session started in the home directory: the default
// target is refused as a usage error, like the symlink refusal next to it.
// The refusal offers --settings for that one session alone, never as the way
// to install for a session started anywhere else.
func TestHookInstallRefusesConfigDirByDefault(t *testing.T) {
	u := installUser(t)
	home := homeProject(t, u)
	local := filepath.Join(home, ".claude", "settings.local.json")
	for _, args := range [][]string{{}, {"--write"}} {
		argv := append([]string{"hook", "install", "--bin", "vecnet", "--profile", "p"}, args...)
		code, out, errs := u.run(argv...)
		if code != 1 || out != "" || !strings.Contains(errs, configDirRefusal) || !strings.Contains(errs, "run hook install from its project directory") || !strings.Contains(errs, "only a session started in "+home+" reads it") {
			t.Fatalf("%v: exit=%d stdout=%q stderr=%q", args, code, out, errs)
		}
		if strings.Contains(errs, "is a symlink") || strings.Contains(errs, "would merge into") {
			t.Fatalf("%v: refusal offers another target: %q", args, errs)
		}
	}
	if _, err := os.Stat(local); !os.IsNotExist(err) {
		t.Fatalf("settings written into the configuration directory: %v", err)
	}
}

// An explicit --settings may still write there, for a session that itself
// starts in that directory; the installer says what that buys.
func TestHookInstallExplicitConfigDirTargetWarns(t *testing.T) {
	u := installUser(t)
	home := homeProject(t, u)
	local := filepath.Join(home, ".claude", "settings.local.json")
	_, errs := installRun(t, u, "--profile", "p", "--write", "--settings", local)
	if !strings.Contains(errs, configDirRefusal) || !strings.Contains(errs, "only a session started in "+home+" loads these hooks") {
		t.Fatalf("stderr: %q", errs)
	}
	if len(settingsCommands(t, readSettings(t, local), "SessionStart")) != 1 {
		t.Fatal("explicit target not written")
	}
}

// The check follows symlinks: a .claude that links to CLAUDE_CONFIG_DIR is
// the configuration directory too, and that refusal comes before the symlink
// one whose advice ("rerun with --settings") is what put hooks there.
func TestHookInstallConfigDirRefusalPrecedesSymlinkRefusal(t *testing.T) {
	u := installUser(t)
	real := filepath.Join(t.TempDir(), "claude-config")
	if err := cliFixtureMkdirAll(real, 0755); err != nil {
		t.Fatal(err)
	}
	u.env["CLAUDE_CONFIG_DIR"] = real
	home := homeProject(t, u)
	if err := cliFixtureSymlink(t, real, filepath.Join(home, ".claude")); err != nil {
		t.Fatal(err)
	}
	code, out, errs := u.run("hook", "install", "--bin", "vecnet", "--profile", "p", "--write")
	if code == 0 || out != "" || !strings.Contains(errs, configDirRefusal) || strings.Contains(errs, "is a symlink") || !strings.Contains(errs, real) {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, errs)
	}
	// The session that reads the file starts in the directory whose .claude
	// holds it. Through the link that is still the home directory: a session
	// started beside the real directory finds no .claude of its own there.
	if !strings.Contains(errs, "only a session started in "+home+" reads it") {
		t.Fatalf("names the wrong directory: %q", errs)
	}
	if _, err := os.Stat(filepath.Join(real, "settings.local.json")); !os.IsNotExist(err) {
		t.Fatalf("settings written through the link: %v", err)
	}
}

// Only the configuration directory is refused. With CLAUDE_CONFIG_DIR
// elsewhere, <home>/.claude/settings.local.json is an ordinary project target.
func TestHookInstallOtherHomeClaudeDirIsOrdinary(t *testing.T) {
	u := installUser(t)
	u.env["CLAUDE_CONFIG_DIR"] = filepath.Join(t.TempDir(), "claude-config")
	home := homeProject(t, u)
	_, errs := installRun(t, u, "--profile", "p", "--write")
	if strings.Contains(errs, configDirRefusal) {
		t.Fatalf("ordinary target refused: %q", errs)
	}
	if got := settingsCommands(t, readSettings(t, filepath.Join(home, ".claude", "settings.local.json")), "PostToolUse"); len(got) != 1 {
		t.Fatalf("post-tool commands=%v", got)
	}
}

// Claude Code keeps its state in a relative CLAUDE_CONFIG_DIR under its
// working directory. The installer locates the same directory, so a target
// that is its settings.local.json is refused like an absolute one's.
func TestHookInstallRefusesRelativeConfigDir(t *testing.T) {
	u := installUser(t)
	u.env["CLAUDE_CONFIG_DIR"] = ".claude"
	home := homeProject(t, u)
	local := filepath.Join(home, ".claude", "settings.local.json")
	code, out, errs := u.run("hook", "install", "--bin", "vecnet", "--profile", "p", "--write")
	if code != 1 || out != "" || !strings.Contains(errs, configDirRefusal) {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, errs)
	}
	if _, err := os.Stat(local); !os.IsNotExist(err) {
		t.Fatalf("settings written into the configuration directory: %v", err)
	}
}

// A configuration directory under another name is read by no session at all:
// an explicit target there is written, and the warning says so.
func TestHookInstallExplicitConfigDirTargetUnderAnotherNameWarns(t *testing.T) {
	u := installUser(t)
	config := filepath.Join(t.TempDir(), "claude-api")
	u.env["CLAUDE_CONFIG_DIR"] = config
	homeProject(t, u)
	local := filepath.Join(config, "settings.local.json")
	_, errs := installRun(t, u, "--profile", "p", "--write", "--settings", local)
	if !strings.Contains(errs, configDirRefusal) || !strings.Contains(errs, "no session loads it") || strings.Contains(errs, "only a session started in") {
		t.Fatalf("stderr: %q", errs)
	}
	if len(settingsCommands(t, readSettings(t, local), "SessionStart")) != 1 {
		t.Fatal("explicit target not written")
	}
}

// Where ~/.claude is a link to a configuration directory of another name, that
// directory's settings.local.json is the home directory's own project
// settings: hooks there run only in a session started in the home directory.
func TestHookInstallConfigDirLinkedFromHome(t *testing.T) {
	u := installUser(t)
	home := u.env["HOME"]
	config := filepath.Join(home, "claude-api")
	if err := cliFixtureMkdirAll(config, 0755); err != nil {
		t.Fatal(err)
	}
	u.env["CLAUDE_CONFIG_DIR"] = config
	if err := cliFixtureSymlink(t, config, filepath.Join(home, ".claude")); err != nil {
		t.Fatal(err)
	}
	isolateGitEnv(t)
	t.Chdir(home)
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(home))
	// The default target from the home directory is that same file, through
	// the link, and is refused like the default name's.
	local := filepath.Join(config, "settings.local.json")
	code, out, errs := u.run("hook", "install", "--bin", "vecnet", "--profile", "p", "--write")
	if code != 1 || out != "" || !strings.Contains(errs, configDirRefusal) || !strings.Contains(errs, "only a session started in "+home+" reads it") {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, out, errs)
	}
	// An explicit target there is written, for that one session.
	_, errs = installRun(t, u, "--profile", "p", "--write", "--settings", local)
	if !strings.Contains(errs, configDirRefusal) || !strings.Contains(errs, "only a session started in "+home+" loads these hooks") || strings.Contains(errs, "no session loads it") {
		t.Fatalf("stderr: %q", errs)
	}
	if len(settingsCommands(t, readSettings(t, local), "SessionStart")) != 1 {
		t.Fatal("explicit target not written")
	}
}

// Only the configuration directory's settings.local.json is warned about and
// refused. Another file in that directory, above all the user settings file
// settings.json, is an ordinary --settings target: Claude Code loads it in
// every session, so the settings.local.json warning would be false there.
func TestHookInstallExplicitUserSettingsFileIsOrdinary(t *testing.T) {
	u := installUser(t)
	home := homeProject(t, u)
	user := filepath.Join(home, ".claude", "settings.json")
	_, errs := installRun(t, u, "--profile", "p", "--write", "--settings", user)
	if strings.Contains(errs, configDirRefusal) || strings.Contains(errs, "loads these hooks") {
		t.Fatalf("user settings file reported as the configuration directory's settings.local.json: %q", errs)
	}
	if len(settingsCommands(t, readSettings(t, user), "SessionStart")) != 1 {
		t.Fatal("explicit target not written")
	}
}
