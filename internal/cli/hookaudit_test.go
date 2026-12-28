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
	for _, want := range []string{hookAuditWarning, "no SessionStart hook", "vecnet hook install --profile p --mcp --settings-only --write"} {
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

// hookAuditWorktreeRepo is a repository whose top-level directory holds a
// space, with a linked worktree named by a .git pointer, as git writes it.
// It returns the main checkout's settings file and the worktree root.
func hookAuditWorktreeRepo(t *testing.T) (mainFile, worktree string) {
	t.Helper()
	isolateGitEnv(t)
	main := filepath.Join(t.TempDir(), "vec net")
	worktree = filepath.Join(t.TempDir(), "lane")
	for _, dir := range []string{filepath.Join(main, ".git", "worktrees", "lane"), filepath.Join(main, ".claude"), worktree} {
		if err := cliFixtureMkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	pointer := "gitdir: " + filepath.Join(main, ".git", "worktrees", "lane") + "\n"
	if err := cliFixtureWriteFile(filepath.Join(worktree, ".git"), []byte(pointer), 0644); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(main, ".claude", "settings.local.json"), worktree
}

// hookAuditCommandWords splits the repair command as the shell reading it
// would: whitespace outside single quotes separates words, and a quoted
// word's quotes are dropped, so the path the command names is one argument.
func hookAuditCommandWords(command string) []string {
	var words []string
	var b strings.Builder
	quoted := false
	flush := func() {
		if b.Len() > 0 {
			words = append(words, b.String())
			b.Reset()
		}
	}
	for _, c := range command {
		switch {
		case c == '\'':
			quoted = !quoted
		case (c == ' ' || c == '\t') && !quoted:
			flush()
		default:
			b.WriteRune(c)
		}
	}
	flush()
	return words
}

// The repair command the warning prints runs as printed: it names the file
// with --settings, quoted as one shell word, so a path containing a space is
// one argument and not positional arguments the installer refuses — and it
// writes the file it names even while CLAUDE_PROJECT_DIR still names the
// worktree, which the installer would otherwise follow for its default
// target, from any working directory. After running it, the warning is gone.
func TestClaudeHookAuditRepairRunsAsPrinted(t *testing.T) {
	u := installUser(t)
	mainFile, worktree := hookAuditWorktreeRepo(t)
	stale := `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"vecnet hook --profile p --event user-prompt --auto-ack","timeout":5}]}],"PostToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"vecnet hook --profile p --event post-tool --auto-ack","timeout":5}]}]}}`
	if err := cliFixtureWriteFile(mainFile, []byte(stale), 0644); err != nil {
		t.Fatal(err)
	}
	u.env["CLAUDE_PROJECT_DIR"] = worktree
	t.Chdir(worktree)
	_, _, errs := u.run("guide")
	if !strings.Contains(errs, "no SessionStart hook") {
		t.Fatalf("no stale warning: %q", errs)
	}
	backticks := strings.Split(errs, "`")
	if len(backticks) < 3 {
		t.Fatalf("warning names no command: %q", errs)
	}
	command := backticks[1]
	// The settings path is quoted: it contains a space.
	want := "vecnet hook install --profile p --auto-ack --write --settings " + "'" + mainFile + "'"
	if command != want {
		t.Fatalf("repair command %q, want %q", command, want)
	}
	// Run it exactly as printed, from an unrelated directory, the session's
	// environment unchanged: the write lands on the named file.
	t.Chdir(t.TempDir())
	words := hookAuditCommandWords(command)
	if code, out, errs := u.run(words[1:]...); code != 0 {
		t.Fatalf("repair as printed: exit=%d stdout=%q stderr=%q", code, out, errs)
	}
	if _, _, errs := u.run("guide"); strings.Contains(errs, "vecnet: warning") {
		t.Fatalf("warning survived the repair: %q", errs)
	}
}

// The stale warning's repair keeps the named file's acknowledgment policy:
// the user settings may hold an --auto-ack install, but the repair writes the
// project's file, where the prompt hook acknowledges manually — and a re-run
// replaces the handlers it finds, so borrowing the other layer's flag would
// silently turn them automatic.
func TestClaudeHookAuditStaleRepairKeepsTheFilesFlags(t *testing.T) {
	u := installUser(t)
	project := hookAuditProject(t, `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"vecnet hook --profile p --event user-prompt","timeout":5}]}]}}`)
	if err := cliFixtureMkdirAll(filepath.Join(u.env["HOME"], ".claude"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureWriteFile(filepath.Join(u.env["HOME"], ".claude", "settings.json"), []byte(`{"hooks":{"PostToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"vecnet hook --profile p --event post-tool --auto-ack","timeout":5}]}]}}`), 0644); err != nil {
		t.Fatal(err)
	}
	_, _, errs := u.run("guide")
	if !strings.Contains(errs, "no SessionStart hook") {
		t.Fatalf("no stale warning: %q", errs)
	}
	backticks := strings.Split(errs, "`")
	if len(backticks) < 3 {
		t.Fatalf("warning names no command: %q", errs)
	}
	command := backticks[1]
	if strings.Contains(command, "--auto-ack") {
		t.Fatalf("repair borrows the user settings' --auto-ack: %q", command)
	}
	words := hookAuditCommandWords(command)
	if code, out, errs := u.run(words[1:]...); code != 0 {
		t.Fatalf("repair as printed: exit=%d stdout=%q stderr=%q", code, out, errs)
	}
	body := string(readSettings(t, filepath.Join(project, ".claude", "settings.local.json")))
	for _, want := range []string{
		`vecnet hook --profile p --event session-start`,
		`vecnet hook --profile p --event user-prompt`,
		`vecnet hook --profile p --event post-tool`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("repaired settings lack %s: %s", want, body)
		}
	}
	if strings.Contains(body, "--auto-ack") {
		t.Fatalf("repair turned the project's manual acknowledgment automatic: %s", body)
	}
	if _, _, errs := u.run("guide"); strings.Contains(errs, "vecnet: warning") {
		t.Fatalf("warning survived the repair: %q", errs)
	}
}

// The wired-to-the-wrong-event warning's advice ends the warning when
// followed. The installer does not remove the mismatched handler — it is not
// of the form it writes for the group, and it keeps what it did not write —
// so correcting the handler's --event, or removing it and re-running the
// repair, is what fixes it; a bare re-run is not.
func TestClaudeHookAuditSwappedEventAdviceEndsTheWarning(t *testing.T) {
	u := installUser(t)
	project := hookAuditProject(t, `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"vecnet hook --profile p --event session-start","timeout":5}]}]}}`)
	_, _, errs := u.run("guide")
	if !strings.Contains(errs, "wired to the wrong event") {
		t.Fatalf("no swapped warning: %q", errs)
	}
	if !strings.Contains(errs, "Correct the handler to pass --event user-prompt") {
		t.Fatalf("warning names no remedy that works: %q", errs)
	}
	backticks := strings.Split(errs, "`")
	if len(backticks) < 3 {
		t.Fatalf("warning names no command: %q", errs)
	}
	command := backticks[1]
	settings := filepath.Join(project, ".claude", "settings.local.json")

	// A bare re-run adds the group's handler but keeps the mismatched one:
	// the warning stays, as the installer keeps what it did not write.
	words := hookAuditCommandWords(command)
	if code, out, errs := u.run(words[1:]...); code != 0 {
		t.Fatalf("re-run as printed: exit=%d stdout=%q stderr=%q", code, out, errs)
	}
	if body := readSettings(t, settings); !strings.Contains(string(body), "--event session-start") {
		t.Fatalf("re-run removed the mismatched handler: %s", body)
	}
	if _, _, errs := u.run("guide"); !strings.Contains(errs, "wired to the wrong event") {
		t.Fatalf("re-run ended the warning it cannot end: %q", errs)
	}

	// Remedy one: correct the handler's --event. The swap is gone (the file
	// may still be stale, which is that warning's to report).
	if err := cliFixtureWriteFile(settings, []byte(`{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"vecnet hook --profile p --event user-prompt","timeout":5}]}]}}`), 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, errs := u.run("guide"); strings.Contains(errs, "wired to the wrong event") {
		t.Fatalf("corrected handler still reported: %q", errs)
	}

	// Remedy two: remove the handler and re-run the repair as printed.
	if err := cliFixtureWriteFile(settings, []byte(`{}`), 0644); err != nil {
		t.Fatal(err)
	}
	if code, out, errs := u.run(words[1:]...); code != 0 {
		t.Fatalf("repair after removal: exit=%d stdout=%q stderr=%q", code, out, errs)
	}
	if _, _, errs := u.run("guide"); strings.Contains(errs, "vecnet: warning") {
		t.Fatalf("warning survived removal and re-run: %q", errs)
	}
}

func TestClaudeHookAuditMCPRepairLeavesRegistrationAlone(t *testing.T) {
	log := fakeClaude(t, 0)
	u := installUser(t)
	mainFile, worktree := hookAuditWorktreeRepo(t)
	t.Chdir(worktree)
	for _, linked := range []bool{true, false} {
		if err := cliFixtureWriteFile(mainFile, []byte(hookAuditStaleInstall), 0644); err != nil {
			t.Fatal(err)
		}
		u.env["CLAUDE_PROJECT_DIR"] = worktree
		_, _, stderr := u.run("guide")
		parts := strings.Split(stderr, "`")
		if len(parts) < 3 || !strings.Contains(stderr, "no SessionStart hook") {
			t.Fatalf("no repair advice: %q", stderr)
		}
		if !linked {
			delete(u.env, "CLAUDE_PROJECT_DIR")
		}
		t.Chdir(t.TempDir())
		words := hookAuditCommandWords(parts[1])
		if code, _, errs := u.run(words[1:]...); code != 0 {
			t.Fatalf("repair exited %d: %s", code, errs)
		}
		if got := claudeRuns(t, log); len(got) != 0 {
			t.Errorf("settings repair called claude (linked=%t): %v", linked, got)
		}
		if body := string(readSettings(t, mainFile)); !strings.Contains(body, "--event session-start --mcp vecnet-p") {
			t.Errorf("repair did not add SessionStart with the existing MCP hint: %s", body)
		}
	}
}

// A profile called local that was made before the name was reserved keeps
// working, so the repair printed for its hooks has to work too; --mcp is
// dropped because vecnet-local is reserved for local messaging.
func TestClaudeHookAuditRepairsAnExistingProfileLocal(t *testing.T) {
	log := fakeClaude(t, 0)
	gone := "'" + filepath.ToSlash(filepath.Join(t.TempDir(), "old copy", "vecnet")) + "'"
	for name, tc := range map[string]struct{ profile, bin, flags, wantFlags, warning string }{
		"missing event":       {"local", "vecnet", "", "", "no SessionStart hook"},
		"with an MCP server":  {"local", "vecnet", " --mcp vecnet-local", "", "no SessionStart hook"},
		"acknowledges itself": {"local", "vecnet", " --auto-ack", " --auto-ack", "no SessionStart hook"},
		"binary is gone":      {"local", gone, "", "", "does not exist"},
		"in capitals":         {"LOCAL", "vecnet", " --mcp vecnet-LOCAL", "", "no SessionStart hook"},
	} {
		t.Run(name, func(t *testing.T) {
			u := installUser(t)
			conf := "[profiles." + tc.profile + "]\nhub = \"http://127.0.0.1:1\"\nsecret = \"vn_peer_unused\"\n"
			if err := cliFixtureWriteFile(u.conf, []byte(conf), 0o600); err != nil {
				t.Fatal(err)
			}
			u.env["VECNET_PROFILE"] = tc.profile
			command := func(event string) string {
				return tc.bin + " hook --profile " + tc.profile + " --event " + event + tc.flags
			}
			root := hookAuditProject(t, `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"`+command("user-prompt")+`","timeout":5}]}],"PostToolUse":[{"matcher":"*","hooks":[{"type":"command","command":"`+command("post-tool")+`","timeout":5}]}]}}`)
			_, _, errs := u.run("guide")
			parts := strings.Split(errs, "`")
			if len(parts) < 3 || !strings.Contains(errs, tc.warning) {
				t.Fatalf("no repair advice: %q", errs)
			}
			if code, out, errs := u.run(hookAuditCommandWords(parts[1])[1:]...); code != 0 {
				t.Fatalf("repair as printed, %q: exit=%d stdout=%q stderr=%q", parts[1], code, out, errs)
			}
			if _, _, errs := u.run("guide"); strings.Contains(errs, "vecnet: warning") {
				t.Errorf("warning survived the repair: %q", errs)
			}
			if body := string(readSettings(t, filepath.Join(root, ".claude", "settings.local.json"))); !strings.Contains(body, "hook --profile "+tc.profile+" --event session-start"+tc.wantFlags+`"`) {
				t.Errorf("the repair wrote unexpected flags: %s", body)
			}
		})
	}
	if got := claudeRuns(t, log); len(got) != 0 {
		t.Errorf("a settings repair called claude: %v", got)
	}
}

func TestClaudeHookAuditMixedFlagsNeedTargetedRepair(t *testing.T) {
	for _, flag := range []string{"--auto-ack", "--mcp vecnet-p"} {
		t.Run(flag, func(t *testing.T) {
			u := installUser(t)
			stale := `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"vecnet hook --profile p --event user-prompt"}]}],"PostToolUse":[{"hooks":[{"type":"command","command":"vecnet hook --profile p --event post-tool ` + flag + `"}]}]}}`
			root := hookAuditProject(t, stale)
			_, _, stderr := u.run("guide")
			for _, want := range []string{"no SessionStart hook", filepath.Join(root, ".claude", "settings.local.json"), "edit"} {
				if !strings.Contains(stderr, want) {
					t.Errorf("warning lacks %q: %s", want, stderr)
				}
			}
			if strings.Contains(stderr, "vecnet hook install") {
				t.Errorf("warning offers a repair that can overwrite per-handler flags: %s", stderr)
			}
		})
	}
}
