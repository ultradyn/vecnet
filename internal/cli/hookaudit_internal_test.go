package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var hookAuditWords = map[string]string{"SessionStart": "session-start", "UserPromptSubmit": "user-prompt", "PostToolUse": "post-tool"}

const (
	hookAuditDelivery = "SessionStart=skip,UserPromptSubmit,PostToolUse"
	hookAuditAll      = "SessionStart,UserPromptSubmit,PostToolUse"
)

// hookAuditStanza is a Claude Code settings file holding `hook install`
// handlers for profile under the named event keys, with flags appended. A key
// written `Key=word` holds a handler whose command passes that word as
// --event, so the group and the event it invokes can differ; `Key=skip` omits
// the group. The executable is quoted and JSON-escaped as `hook install`
// writes it: a Windows path's backslashes are escapes to JSON otherwise, and
// the installer never writes a bare word there.
func hookAuditStanza(bin, profile, flags, events string) string {
	var b strings.Builder
	b.WriteString(`{"hooks":{`)
	first := true
	for _, spec := range strings.Split(events, ",") {
		key, word := spec, ""
		if k, w, ok := strings.Cut(spec, "="); ok {
			if w == "skip" {
				continue
			}
			key, word = k, w
		} else {
			word = hookAuditWords[spec]
		}
		if !first {
			b.WriteString(",")
		}
		first = false
		matcher := ``
		if key == "PostToolUse" {
			matcher = `"matcher":"*",`
		}
		command, err := json.Marshal(hookShellWord(bin) + " hook --profile " + profile + " --event " + word + flags)
		if err != nil {
			panic(err) // never: a command marshals as one JSON string
		}
		b.WriteString(`"` + key + `":[{` + matcher + `"hooks":[{"type":"command","command":` + string(command) + `,"timeout":5}]}]`)
	}
	b.WriteString(`}}`)
	return b.String()
}

// hookAuditProject writes settings to <root>/.claude/settings.local.json.
func hookAuditProject(t *testing.T, root, settings string) string {
	t.Helper()
	return hookAuditFile(t, filepath.Join(root, ".claude", "settings.local.json"), settings)
}

// hookAuditFile writes settings to path, making its directory.
func hookAuditFile(t *testing.T, path, settings string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(settings), 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

// hookAuditEnv is a run's environment: a private home and the named profile.
func hookAuditEnv(t *testing.T, profile string) (map[string]string, func(string) string) {
	t.Helper()
	env := map[string]string{"HOME": t.TempDir()}
	if profile != "" {
		env["VECNET_PROFILE"] = profile
	}
	return env, func(k string) string { return env[k] }
}

func oneHookProblem(t *testing.T, got []string) string {
	t.Helper()
	if len(got) != 1 {
		t.Fatalf("problems=%v", got)
	}
	return got[0]
}

func hookAuditWant(t *testing.T, warning string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(warning, want) {
			t.Fatalf("warning lacks %q: %q", want, warning)
		}
	}
}

// A profile with no hooks where this run's session reads them is not a
// problem: a Monitor-only agent never installs hooks.
func TestClaudeHookProblemsSilentWithoutHooks(t *testing.T) {
	_, getenv := hookAuditEnv(t, "p")
	root := t.TempDir()
	t.Chdir(root)
	if got := claudeHookProblems(getenv, "p"); got != nil {
		t.Fatalf("no settings file: %v", got)
	}
	// Stale, so that counting them would show.
	hookAuditProject(t, root, hookAuditStanza("vecnet", "q", "", hookAuditDelivery))
	if got := claudeHookProblems(getenv, "p"); got != nil {
		t.Fatalf("another profile's hooks: %v", got)
	}
	_, bare := hookAuditEnv(t, "")
	if got := claudeHookProblems(bare, "p"); got != nil {
		t.Fatalf("bare run: %v", got)
	}
}

// A hook install made before an event existed is stale: the warning names
// the event and the command that repairs it, with the install's own flags,
// and the directory to run it in (else it targets another file).
func TestClaudeHookProblemsNamesMissingEvents(t *testing.T) {
	_, getenv := hookAuditEnv(t, "p")
	root := t.TempDir()
	t.Chdir(root)
	path := hookAuditProject(t, root, hookAuditStanza("vecnet", "p", " --auto-ack --mcp vecnet-p", hookAuditDelivery))
	warning := oneHookProblem(t, claudeHookProblems(getenv, "p"))
	hookAuditWant(t, warning, "profile p", path, "no SessionStart hook")
	// The warning ends with the settings file, one quoted shell word: the
	// command runs as printed from any directory.
	if want := "Re-run `vecnet hook install --profile p --auto-ack --mcp --settings-only --write --settings " + hookShellWord(path) + "`"; !strings.HasSuffix(warning, want) {
		t.Fatalf("warning does not end with %q: %q", want, warning)
	}
}

// An install in the form hook install writes now is not a problem: every
// event is present and the executable exists.
func TestClaudeHookProblemsSilentWhenCurrent(t *testing.T) {
	_, getenv := hookAuditEnv(t, "p")
	root := t.TempDir()
	t.Chdir(root)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	hookAuditProject(t, root, hookAuditStanza(exe, "p", " --mcp vecnet-p", hookAuditAll))
	if got := claudeHookProblems(getenv, "p"); got != nil {
		t.Fatalf("problems=%v", got)
	}
}

// A handler whose executable is gone never runs; the warning names it.
func TestClaudeHookProblemsNamesMissingBinary(t *testing.T) {
	_, getenv := hookAuditEnv(t, "p")
	root := t.TempDir()
	t.Chdir(root)
	gone := filepath.Join(t.TempDir(), "removed", "vecnet")
	path := hookAuditProject(t, root, hookAuditStanza(gone, "p", "", hookAuditAll))
	warning := oneHookProblem(t, claudeHookProblems(getenv, "p"))
	hookAuditWant(t, warning, gone, "does not exist", "re-run `vecnet hook install --profile p --write --settings "+hookShellWord(path)+"`")
}

// Claude Code keeps its own settings in one directory and never loads that
// directory's settings.local.json as user settings. Named .claude, the
// directory is the home directory's own project settings directory: the one
// session that reads the file starts in the home directory. The warning says
// what installs the hooks for this session, and what alone stops it.
func TestClaudeHookProblemsConfigDirFile(t *testing.T) {
	env, getenv := hookAuditEnv(t, "p")
	home := env["HOME"]
	local := hookAuditProject(t, home, hookAuditStanza("vecnet", "p", "", hookAuditAll))
	t.Chdir(t.TempDir())
	hookAuditWant(t, oneHookProblem(t, claudeHookProblems(getenv, "p")), local, "do not run in this session", "only a session started in "+home+" reads it", "run hook install from its directory", "remove the profile's handlers from that file")
	// A session started in the home directory does read it, as its project file.
	t.Chdir(home)
	if got := claudeHookProblems(getenv, "p"); got != nil {
		t.Fatalf("session in the configuration directory's parent: %v", got)
	}
	// With CLAUDE_CONFIG_DIR elsewhere it is an ordinary project file.
	env["CLAUDE_CONFIG_DIR"] = filepath.Join(t.TempDir(), "claude-api")
	t.Chdir(t.TempDir())
	if got := claudeHookProblems(getenv, "p"); got != nil {
		t.Fatalf("problems=%v", got)
	}
}

// A configuration directory under any other name is not a project settings
// directory either: no session anywhere reads its settings.local.json. No
// directory is named as reading it, and only removing the handlers helps.
func TestClaudeHookProblemsConfigDirFileUnderAnotherName(t *testing.T) {
	env, getenv := hookAuditEnv(t, "p")
	config := filepath.Join(t.TempDir(), "claude-api")
	local := hookAuditFile(t, filepath.Join(config, "settings.local.json"), hookAuditStanza("vecnet", "p", "", hookAuditAll))
	env["CLAUDE_CONFIG_DIR"] = config
	t.Chdir(filepath.Dir(config))
	warning := oneHookProblem(t, claudeHookProblems(getenv, "p"))
	hookAuditWant(t, warning, local, "never run", "Remove the profile's handlers from that file to stop this warning", "run hook install from that session's directory")
	if strings.Contains(warning, "only a session started in") {
		t.Fatalf("names a session that reads the file: %q", warning)
	}
}

// The home directory's .claude is a link to a configuration directory of
// another name, so that directory's settings.local.json is the home
// directory's own project settings: read by a session started there and by
// none below it. The warning names that session, as under the default name.
func TestClaudeHookProblemsConfigDirLinkedFromHome(t *testing.T) {
	env, getenv := hookAuditEnv(t, "p")
	home := env["HOME"]
	config := filepath.Join(home, "claude-api")
	local := hookAuditFile(t, filepath.Join(config, "settings.local.json"), hookAuditStanza("vecnet", "p", "", hookAuditAll))
	if err := os.Symlink(config, filepath.Join(home, ".claude")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	env["CLAUDE_CONFIG_DIR"] = config
	t.Chdir(t.TempDir())
	hookAuditWant(t, oneHookProblem(t, claudeHookProblems(getenv, "p")), local, "do not run in this session", "only a session started in "+home+" reads it")
	t.Chdir(home)
	if got := claudeHookProblems(getenv, "p"); got != nil {
		t.Fatalf("session in the home directory: %v", got)
	}
}

// A session whose own file holds the profile's handlers is served. A copy
// left in the configuration directory, which serves a session started in the
// home directory or nothing at all, is not reported against it.
func TestClaudeHookProblemsSilentWhenSessionIsServed(t *testing.T) {
	env, getenv := hookAuditEnv(t, "p")
	home := env["HOME"]
	hookAuditProject(t, home, hookAuditStanza("vecnet", "p", "", hookAuditAll))
	session := t.TempDir()
	hookAuditProject(t, session, hookAuditStanza("vecnet", "p", "", hookAuditAll))
	t.Chdir(session)
	if got := claudeHookProblems(getenv, "p"); got != nil {
		t.Fatalf("session served by its own file: %v", got)
	}
	// Another profile's handlers there leave the session unserved.
	hookAuditProject(t, session, hookAuditStanza("vecnet", "q", "", hookAuditAll))
	oneHookProblem(t, claudeHookProblems(getenv, "p"))
}

// The audit reads at most one mebibyte of a settings file, so that one far
// larger costs no profile-named run its time, whatever it holds.
func TestClaudeHookProblemsSkipsOversizedSettings(t *testing.T) {
	_, getenv := hookAuditEnv(t, "p")
	root := t.TempDir()
	t.Chdir(root)
	settings := strings.TrimSuffix(hookAuditStanza("vecnet", "p", "", hookAuditDelivery), "}}") + `,"pad":"` + strings.Repeat("x", 1<<20) + `"}}`
	hookAuditProject(t, root, settings)
	if got := claudeHookProblems(getenv, "p"); got != nil {
		t.Fatalf("problems=%v", got)
	}
}

// An install may point a settings path at the file it wrote through a
// symlink (--settings writes through one deliberately): the audit reads
// through the link, judging the file it names. (Unloaded-symlink skips:
// Windows may refuse to make one.)
func TestClaudeHookProblemsReadsThroughASymlink(t *testing.T) {
	_, getenv := hookAuditEnv(t, "p")
	root := t.TempDir()
	t.Chdir(root)
	elsewhere := hookAuditFile(t, filepath.Join(t.TempDir(), "state", "settings.local.json"), hookAuditStanza("vecnet", "p", "", hookAuditDelivery))
	hookMkdir(t, filepath.Join(root, ".claude"))
	if err := os.Symlink(elsewhere, filepath.Join(root, ".claude", "settings.local.json")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	hookAuditWant(t, oneHookProblem(t, claudeHookProblems(getenv, "p")), "no SessionStart hook")
	// A link to a regular file that is current is no problem.
	hookAuditFile(t, elsewhere, hookAuditStanza("vecnet", "p", "", hookAuditAll))
	if got := claudeHookProblems(getenv, "p"); got != nil {
		t.Fatalf("problems=%v", got)
	}
}

// Claude Code keeps its state in a relative CLAUDE_CONFIG_DIR under its
// working directory. The audit locates the same directory.
func TestClaudeHookProblemsRelativeConfigDir(t *testing.T) {
	env, getenv := hookAuditEnv(t, "p")
	cwd := t.TempDir()
	local := hookAuditFile(t, filepath.Join(cwd, "cfg", "settings.local.json"), hookAuditStanza("vecnet", "p", "", hookAuditAll))
	env["CLAUDE_CONFIG_DIR"] = "cfg"
	t.Chdir(cwd)
	hookAuditWant(t, oneHookProblem(t, claudeHookProblems(getenv, "p")), local, "never run")
}

// Every session reads the user settings — the configuration directory's
// settings.json, `hook install --settings`'s documented global target —
// whatever directory it starts in, under the default name of the directory
// and under a CLAUDE_CONFIG_DIR of another: the handlers there are judged
// with the session's own files, and current ones alone serve a session.
func TestClaudeHookProblemsReadsUserSettings(t *testing.T) {
	env, getenv := hookAuditEnv(t, "p")
	user := hookAuditFile(t, filepath.Join(env["HOME"], ".claude", "settings.json"), hookAuditStanza("vecnet", "p", " --auto-ack", hookAuditDelivery))
	t.Chdir(t.TempDir())
	warning := oneHookProblem(t, claudeHookProblems(getenv, "p"))
	hookAuditWant(t, warning, user, "no SessionStart hook", "Re-run `vecnet hook install --profile p --auto-ack --write --settings "+hookShellWord(user)+"`")
	// Current user settings serve a session with no settings of its own.
	hookAuditFile(t, user, hookAuditStanza("vecnet", "p", "", hookAuditAll))
	if got := claudeHookProblems(getenv, "p"); got != nil {
		t.Fatalf("served by the user settings: %v", got)
	}
	// The same under a CLAUDE_CONFIG_DIR of another name, where the default
	// directory's copy is no session's user settings.
	env["CLAUDE_CONFIG_DIR"] = filepath.Join(t.TempDir(), "claude-api")
	if got := claudeHookProblems(getenv, "p"); got != nil {
		t.Fatalf("the default directory's copy is not read: %v", got)
	}
	named := hookAuditFile(t, filepath.Join(env["CLAUDE_CONFIG_DIR"], "settings.json"), hookAuditStanza("vecnet", "p", " --mcp vecnet-p", hookAuditDelivery))
	warning = oneHookProblem(t, claudeHookProblems(getenv, "p"))
	hookAuditWant(t, warning, named, "no SessionStart hook", "Re-run `vecnet hook install --profile p --mcp --settings-only --write --settings "+hookShellWord(named)+"`")
}

// The installer writes to the repository's top level, so a session in a
// subdirectory reads that file; CLAUDE_PROJECT_DIR names the start directory
// when the working directory has moved.
func TestClaudeHookProblemsReadsRepositoryTopLevel(t *testing.T) {
	env, getenv := hookAuditEnv(t, "p")
	top := t.TempDir()
	if err := os.MkdirAll(filepath.Join(top, ".git"), 0755); err != nil {
		t.Fatal(err)
	}
	hookAuditProject(t, top, hookAuditStanza("vecnet", "p", "", hookAuditDelivery))
	sub := filepath.Join(top, "a", "b")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)
	oneHookProblem(t, claudeHookProblems(getenv, "p"))
	t.Chdir(t.TempDir())
	if got := claudeHookProblems(getenv, "p"); got != nil {
		t.Fatalf("unrelated directory: %v", got)
	}
	env["CLAUDE_PROJECT_DIR"] = sub
	oneHookProblem(t, claudeHookProblems(getenv, "p"))
}

// hookAuditWorktree makes a linked worktree of a main checkout, in the shape
// git writes, and runs the test from it. It returns both roots.
func hookAuditWorktree(t *testing.T) (main, worktree string) {
	t.Helper()
	main, worktree = t.TempDir(), filepath.Join(t.TempDir(), "lane")
	hookMkdir(t, filepath.Join(main, ".git", "worktrees", "lane"))
	hookMkdir(t, worktree)
	pointer := "gitdir: " + filepath.Join(main, ".git", "worktrees", "lane") + "\n"
	if err := os.WriteFile(filepath.Join(worktree, ".git"), []byte(pointer), 0644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(worktree)
	return main, worktree
}

// A session in a linked worktree reads two files: the worktree's own and the
// main checkout's. The audit lists both, the worktree's first.
func TestClaudeSessionSettingsListsBothFilesOfALinkedWorktree(t *testing.T) {
	_, getenv := hookAuditEnv(t, "p")
	main, worktree := hookAuditWorktree(t)
	const local = ".claude/settings.local.json"
	want := []string{filepath.Join(worktree, local), filepath.Join(main, local)}
	if got := claudeSessionSettings(getenv, worktree); !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// A session in a linked worktree runs the hooks of both its own file and the
// main checkout's, so the two are judged together: complete between them is
// current, and an event neither holds is stale.
func TestClaudeHookProblemsJoinsALinkedWorktreesFiles(t *testing.T) {
	_, getenv := hookAuditEnv(t, "p")
	main, worktree := hookAuditWorktree(t)
	const local = ".claude/settings.local.json"
	mainFile, ownFile := filepath.Join(main, local), filepath.Join(worktree, local)
	for _, tc := range []struct {
		name            string
		main, own       string
		mainBin, ownBin string
		want            []string
	}{
		{"complete together", hookAuditDelivery, "SessionStart", "vecnet", "vecnet", nil},
		// The worktree's own file carries no --mcp, and the repair keeps its
		// flags: the main checkout's --mcp must not reach the file the
		// command names.
		{"stale only where both lack an event", "UserPromptSubmit", "PostToolUse", "vecnet", "vecnet",
			[]string{ownFile, "no SessionStart hook", "Re-run `vecnet hook install --profile p --write --settings " + hookShellWord(ownFile) + "`"}},
		{"installed from the worktree alone", "", hookAuditDelivery, "vecnet", "vecnet",
			[]string{"in " + ownFile + " are out of date: no SessionStart hook"}},
		{"a dead executable in the worktree's own file", hookAuditAll, hookAuditAll, "vecnet", filepath.Join(t.TempDir(), "gone", "vecnet"),
			[]string{"in " + ownFile + " cannot run"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, file := range []string{mainFile, ownFile} {
				if err := os.Remove(file); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
			}
			if tc.main != "" {
				hookAuditFile(t, mainFile, hookAuditStanza(tc.mainBin, "p", " --mcp vecnet-p", tc.main))
			}
			hookAuditFile(t, ownFile, hookAuditStanza(tc.ownBin, "p", "", tc.own))
			got := claudeHookProblems(getenv, "p")
			if tc.want == nil {
				if got != nil {
					t.Fatalf("problems=%v", got)
				}
				return
			}
			warning := oneHookProblem(t, got)
			for _, want := range tc.want {
				if !strings.Contains(warning, want) {
					t.Fatalf("warning lacks %q: %q", want, warning)
				}
			}
		})
	}
}

// hookMkdir makes dir, failing the test otherwise.
func hookMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
}

// GIT_CEILING_DIRECTORIES ends the walk as it ends git's own repository
// discovery: the start directory is examined, a ceiling directory is not
// entered, so the session's settings stay its own directory's.
func TestClaudeSessionSettingsStopsAtGitCeiling(t *testing.T) {
	env, getenv := hookAuditEnv(t, "p")
	top := t.TempDir()
	hookMkdir(t, filepath.Join(top, ".git"))
	sub := filepath.Join(top, "a", "b")
	hookMkdir(t, sub)
	const local = ".claude/settings.local.json"
	for _, tc := range []struct {
		name, ceiling, want string
	}{
		{"no ceiling", "", filepath.Join(top, local)},
		{"ceiling above the start", top, filepath.Join(sub, local)},
		{"ceiling is the start's parent", filepath.Join(top, "a"), filepath.Join(sub, local)},
		{"ceiling beside the path", filepath.Join(top, "a", "c"), filepath.Join(top, local)},
		{"one entry of several applies", "/nonexistent" + string(os.PathListSeparator) + top, filepath.Join(sub, local)},
		{"a relative entry is ignored", "a", filepath.Join(top, local)},
	} {
		env["GIT_CEILING_DIRECTORIES"] = tc.ceiling
		if got := claudeSessionSettings(getenv, sub); !slices.Equal(got, []string{tc.want}) {
			t.Fatalf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
	// The start directory itself is examined even when it is the ceiling.
	hookMkdir(t, filepath.Join(sub, ".git"))
	env["GIT_CEILING_DIRECTORIES"] = sub
	if got := claudeSessionSettings(getenv, sub); !slices.Equal(got, []string{filepath.Join(sub, local)}) {
		t.Fatalf("start directory as ceiling: got %q", got)
	}
}

// hookGitFileCheckout reads a linked worktree's .git file, which names the
// main checkout's .git/worktrees/<name>, a bare repository's worktrees/<name>,
// or the same relative to the worktree. A submodule's pointer, anything else,
// or a file too large to be a pointer names no checkout.
func TestHookGitFileCheckout(t *testing.T) {
	main, bare, worktree := t.TempDir(), t.TempDir(), t.TempDir()
	file := filepath.Join(worktree, ".git")
	for _, tc := range []struct{ name, text, want string }{
		{"main checkout", "gitdir: " + filepath.Join(main, ".git", "worktrees", "lane") + "\n", main},
		{"bare repository", "gitdir: " + filepath.Join(bare, "worktrees", "lane") + "\n", bare},
		{"relative", "gitdir: ../.git/worktrees/lane\n", filepath.Dir(worktree)},
		{"submodule", "gitdir: " + filepath.Join(main, ".git", "modules", "sub") + "\n", ""},
		{"relative submodule", "gitdir: ../.git/modules/sub\n", ""},
		{"not a pointer", "gitdir: " + filepath.Join(main, "elsewhere", "lane") + "\n", ""},
		{"no prefix", filepath.Join(main, ".git", "worktrees", "lane") + "\n", ""},
		{"oversized", "gitdir: " + strings.Repeat("l", 4096) + "\n", ""},
	} {
		if err := os.WriteFile(file, []byte(tc.text), 0644); err != nil {
			t.Fatal(err)
		}
		if got := hookGitFileCheckout(file, worktree); got != tc.want {
			t.Fatalf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A settings file is some directory's project settings only by its path: the
// directory holding that .claude is where a session starts to read it,
// through a link in either direction. The home directory reads one that its
// .claude links to wherever it lies, as for a ~/.claude-api that ~/.claude
// names. Any other path is read by no session.
func TestHookSettingsAbove(t *testing.T) {
	home := t.TempDir()
	getenv := func(k string) string {
		if k == "HOME" {
			return home
		}
		return ""
	}
	hookMkdir(t, filepath.Join(home, ".claude"))
	const local = ".claude/settings.local.json"
	if got := hookSettingsAbove(filepath.Join(home, local), getenv); got != home {
		t.Fatalf("plain: got %q", got)
	}
	// A .claude that links elsewhere: sessions still start in the directory
	// that holds the link.
	linked := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(linked, ".claude")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if got := hookSettingsAbove(filepath.Join(linked, local), getenv); got != linked {
		t.Fatalf("through a link: got %q", got)
	}
	// The home directory's .claude is itself a link to a directory of another
	// name: its settings.local.json is still the home directory's own.
	other := filepath.Join(t.TempDir(), "claude-api")
	hookMkdir(t, other)
	if err := os.Remove(filepath.Join(home, ".claude")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(home, ".claude")); err != nil {
		t.Fatal(err)
	}
	if got := hookSettingsAbove(filepath.Join(other, "settings.local.json"), getenv); got != home {
		t.Fatalf("through the home directory's .claude: got %q", got)
	}
	// An alias of some other directory's .claude: the file is that
	// directory's own, and not the home directory's.
	plain := t.TempDir()
	hookMkdir(t, filepath.Join(plain, ".claude"))
	alias := filepath.Join(t.TempDir(), "cfg")
	if err := os.Symlink(filepath.Join(plain, ".claude"), alias); err != nil {
		t.Fatal(err)
	}
	if got := hookSettingsAbove(filepath.Join(alias, "settings.local.json"), getenv); got != plain {
		t.Fatalf("through an alias: got %q", got)
	}
	if got := hookSettingsAbove(filepath.Join(t.TempDir(), "claude-api", "settings.local.json"), getenv); got != "" {
		t.Fatalf("a configuration directory's own file: got %q", got)
	}
	// Another directory's file is not the home directory's, link or no link.
	if got := hookSettingsAbove(filepath.Join(linked, local), func(string) string { return "" }); got != linked {
		t.Fatalf("without a home directory: got %q", got)
	}
}

// hookSamePath follows the symlinks that exist, so a target that does not
// exist yet is still recognised through a symlinked ancestor.
func TestHookSamePathFollowsExistingSymlinks(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	const local = ".claude/settings.local.json"
	if !hookSamePath(filepath.Join(link, local), filepath.Join(real, local)) {
		t.Fatal("a missing file below a symlinked ancestor is not the same path")
	}
	if hookSamePath(filepath.Join(link, "other", "settings.local.json"), filepath.Join(real, local)) {
		t.Fatal("different files compared equal")
	}
}

// Every missing event is named, and a missing executable is reported
// alongside, each with the repair command. Another profile's handler counts
// for nothing.
func TestClaudeHookProblemsNamesEachFault(t *testing.T) {
	_, getenv := hookAuditEnv(t, "p")
	root := t.TempDir()
	t.Chdir(root)
	gone := filepath.Join(t.TempDir(), "gone", "vecnet")
	goneCommand, err := json.Marshal(hookShellWord(gone) + " hook --profile p --event user-prompt")
	if err != nil {
		t.Fatal(err)
	}
	settings := `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"vecnet hook --profile q --event user-prompt"},{"type":"command","command":` + string(goneCommand) + `}]}]}}`
	path := hookAuditProject(t, root, settings)
	got := claudeHookProblems(getenv, "p")
	if len(got) != 2 {
		t.Fatalf("problems=%v", got)
	}
	hookAuditWant(t, got[0], "profile p", path, "no SessionStart or PostToolUse hook", "Re-run `vecnet hook install --profile p --write --settings "+hookShellWord(path)+"`")
	hookAuditWant(t, got[1], gone, "does not exist")
}

// A Windows-style executable in a settings file is quoted and JSON-escaped
// as `hook install` writes it there, so the audit recognises the handler on
// every platform such a file may be read on.
func TestClaudeHookProblemsWindowsPathExecutable(t *testing.T) {
	_, getenv := hookAuditEnv(t, "p")
	root := t.TempDir()
	t.Chdir(root)
	hookAuditProject(t, root, hookAuditStanza(`C:\Users\ag\AppData\Local\Temp\gone\vecnet`, "p", "", hookAuditDelivery))
	got := claudeHookProblems(getenv, "p")
	if len(got) == 0 || !strings.Contains(got[0], "no SessionStart hook") {
		t.Fatalf("windows-style executable not recognised: %v", got)
	}
}

// The stale warning's repair keeps the named file's own flags. Coverage is
// judged across every file the session reads, but the repair writes one
// file, and the flags of another file's handlers — the user settings'
// --auto-ack, say — must not reach it: a re-run replaces that file's
// handlers, so borrowing another layer's flag would turn its manual
// acknowledgment automatic.
func TestClaudeHookProblemsStaleRepairKeepsTheNamedFilesFlags(t *testing.T) {
	env, getenv := hookAuditEnv(t, "p")
	root := t.TempDir()
	t.Chdir(root)
	project := hookAuditProject(t, root, hookAuditStanza("vecnet", "p", "", "UserPromptSubmit"))
	hookAuditFile(t, filepath.Join(env["HOME"], ".claude", "settings.json"), hookAuditStanza("vecnet", "p", " --auto-ack", "PostToolUse"))
	warning := oneHookProblem(t, claudeHookProblems(getenv, "p"))
	hookAuditWant(t, warning, "in "+project, "no SessionStart hook")
	if want := "Re-run `vecnet hook install --profile p --write --settings " + hookShellWord(project) + "`"; !strings.HasSuffix(warning, want) {
		t.Fatalf("warning does not end with %q: %q", want, warning)
	}
}

// A handler passes its own --event, which the hook honors over the group
// Claude Code fires: one wired to another event runs that event's behavior
// and covers nothing. The warning says what ends it — correcting the
// handler's --event, or removing it and re-running the repair, since the
// installer keeps a handler that is not of the form it writes for the
// group — and does not also name the group among the missing events; an
// event nothing covers is still named.
func TestClaudeHookProblemsNamesSwappedEvent(t *testing.T) {
	_, getenv := hookAuditEnv(t, "p")
	root := t.TempDir()
	t.Chdir(root)
	path := hookAuditProject(t, root, hookAuditStanza("vecnet", "p", " --auto-ack", "UserPromptSubmit=session-start,SessionStart,PostToolUse"))
	warning := oneHookProblem(t, claudeHookProblems(getenv, "p"))
	hookAuditWant(t, warning, path, "wired to the wrong event", "UserPromptSubmit handler passes --event session-start",
		"Correct the handler to pass --event user-prompt, or remove it and re-run `vecnet hook install --profile p --auto-ack --write --settings "+hookShellWord(path)+"`")
	if strings.Contains(warning, "out of date") {
		t.Fatalf("the swapped event is also named as missing: %q", warning)
	}
	// A swap plus an event nothing covers: one warning each, the stale one
	// naming only the event that is missing.
	hookAuditProject(t, root, hookAuditStanza("vecnet", "p", "", "UserPromptSubmit=session-start,PostToolUse"))
	got := claudeHookProblems(getenv, "p")
	if len(got) != 2 {
		t.Fatalf("problems=%v", got)
	}
	hookAuditWant(t, got[0], "no SessionStart hook")
	hookAuditWant(t, got[1], "wired to the wrong event")
	if strings.Contains(got[0], "UserPromptSubmit") {
		t.Fatalf("stale warning names the swapped event: %q", got[0])
	}
}

// All three missing events are named. A handler under an event the installer
// does not write counts as installed and covers none of them.
func TestClaudeHookProblemsNamesThreeMissingEvents(t *testing.T) {
	_, getenv := hookAuditEnv(t, "p")
	root := t.TempDir()
	t.Chdir(root)
	hookAuditProject(t, root, `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"vecnet hook --profile p --event stop","timeout":5}]}]}}`)
	hookAuditWant(t, oneHookProblem(t, claudeHookProblems(getenv, "p")), "are out of date: no SessionStart, UserPromptSubmit or PostToolUse hook.")
}

// The installer refuses Claude Code's own settings.local.json as a default
// target, so for a stale or broken install kept there, in the one session
// that reads it, the repair names the file with --settings. A directory to
// run in would be refused.
func TestClaudeHookProblemsRepairNamesSettingsForClaudesOwnFile(t *testing.T) {
	for _, tc := range []struct {
		name   string
		linked bool
	}{
		{"default configuration directory", false},
		{"configuration directory reached through ~/.claude", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, getenv := hookAuditEnv(t, "p")
			home := env["HOME"]
			if tc.linked {
				config := filepath.Join(home, "claude-api")
				hookMkdir(t, config)
				if err := os.Symlink(config, filepath.Join(home, ".claude")); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
				env["CLAUDE_CONFIG_DIR"] = config
			}
			file := filepath.Join(home, ".claude", "settings.local.json")
			t.Chdir(home)
			hookAuditFile(t, file, hookAuditStanza("vecnet", "p", " --mcp vecnet-p", hookAuditDelivery))
			hookAuditWant(t, oneHookProblem(t, claudeHookProblems(getenv, "p")), "Re-run `vecnet hook install --profile p --mcp --settings-only --write --settings "+hookShellWord(file)+"`")
			gone := filepath.Join(t.TempDir(), "gone", "vecnet")
			hookAuditFile(t, file, hookAuditStanza(gone, "p", "", hookAuditAll))
			warning := oneHookProblem(t, claudeHookProblems(getenv, "p"))
			hookAuditWant(t, warning, "re-run `vecnet hook install --profile p --write --settings "+hookShellWord(file)+"`")
			if strings.Contains(warning, "` in ") {
				t.Fatalf("names a directory the installer refuses: %q", warning)
			}
		})
	}
}

// A quoted executable word is checked unquoted: present, it is no problem;
// removed, it is.
func TestClaudeHookProblemsUnquotesExecutable(t *testing.T) {
	_, getenv := hookAuditEnv(t, "p")
	root := t.TempDir()
	t.Chdir(root)
	dir := filepath.Join(t.TempDir(), "vec net")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "vecnet")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	hookAuditProject(t, root, hookAuditStanza(exe, "p", "", hookAuditDelivery))
	hookAuditWant(t, oneHookProblem(t, claudeHookProblems(getenv, "p")), "no SessionStart hook")
	if err := os.Remove(exe); err != nil {
		t.Fatal(err)
	}
	got := claudeHookProblems(getenv, "p")
	if len(got) != 2 {
		t.Fatalf("problems=%v", got)
	}
	hookAuditWant(t, got[1], exe+" does not exist")
}

// An executable path comes from a settings file. It reaches the terminal as
// one safe line, whatever control characters the file holds. Windows refuses
// such a path at the API, so the warning's input cannot carry control
// characters there; the test lives in hookaudit_flatten_unix_test.go.

// Hook runs are not audited: they work under a short budget that delivery
// needs whole, and their stderr reaches only Claude Code's debug log. The
// helpers another program runs keep their output contracts too, as does the
// MCP relay, whose stderr PROTOCOL §13.7 limits.
func TestClaudeHookAuditCommand(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{nil, false},
		{[]string{"help"}, false},
		{[]string{"hook"}, false},
		{[]string{"inbox"}, true},
		{[]string{"hook", "--profile", "p", "--event", "post-tool"}, false},
		{[]string{"hook", "--client=claude", "--event", "user-prompt"}, false},
		{[]string{"hook", "--client", "codex", "--event", "user-prompt"}, false},
		{[]string{"hook", "install", "--profile", "p", "--write"}, false},
		{[]string{"hook", "rebind", "--profile", "p"}, false},
		{[]string{"codex", "status"}, true},
		{[]string{"codex", "verify"}, false},
		{[]string{"codex"}, false},
		{[]string{"claude", "status"}, true},
		{[]string{"claude", "deliver", "--binding-key", "k"}, false},
		{[]string{"claude", "runtime-snapshot"}, false},
		{[]string{"claude"}, false},
		{[]string{"mcp"}, false},
		{[]string{"local", "send", "terminal", "text"}, false},
		{[]string{"local", "hook", "--client", "claude", "--event", "prompt"}, false},
		{[]string{"local", "waiter", "--client", "claude"}, false},
		{[]string{"local", "mcp", "--client", "claude"}, false},
		{[]string{"tui"}, true},
	} {
		if got := claudeHookAuditCommand(tc.args); got != tc.want {
			t.Fatalf("%v: got %t", tc.args, got)
		}
	}
}

func TestClaudeHookProblemsFlattensWrongEvent(t *testing.T) {
	_, getenv := hookAuditEnv(t, "p")
	root := t.TempDir()
	t.Chdir(root)
	hookAuditProject(t, root, hookAuditStanza("vecnet", "p", "", "UserPromptSubmit=wrong\nline\x1b[31m\a‮,SessionStart,PostToolUse"))
	warning := oneHookProblem(t, claudeHookProblems(getenv, "p"))
	hookAuditWant(t, warning, "wired to the wrong event", "wrong line")
	if strings.ContainsAny(warning, "\n\r\x1b\a‮") {
		t.Fatalf("warning carries control characters: %q", warning)
	}
}

func TestClaudeHookProblemsRenamedMissingBinaryNeedsTargetedRepair(t *testing.T) {
	_, getenv := hookAuditEnv(t, "p")
	root := t.TempDir()
	t.Chdir(root)
	gone := filepath.Join(t.TempDir(), "vecnet-custom")
	hookAuditProject(t, root, hookAuditStanza(gone, "p", "", hookAuditAll))
	warning := oneHookProblem(t, claudeHookProblems(getenv, "p"))
	hookAuditWant(t, warning, gone, "does not exist", "Update the executable")
	if strings.Contains(warning, "vecnet hook install") {
		t.Fatalf("warning offers a reinstall that leaves the dead handler in place: %q", warning)
	}
}

// On Windows a name without a path can start a program of the project. Nothing
// repairs such an installation, so the warning names the command that does, once
// for each file.
func TestClaudeHookProblemsNamesBareProgramsOnWindows(t *testing.T) {
	const danger, node = "Windows can run a program of that name in the project instead", "it can run a node.exe in the project"
	env, getenv := hookAuditEnv(t, "p")
	root := t.TempDir()
	t.Chdir(root)
	installed := filepath.Join(t.TempDir(), "vecnet.exe")
	if err := os.WriteFile(installed, nil, 0600); err != nil {
		t.Fatal(err)
	}
	batch := filepath.Join(filepath.Dir(installed), "vecnet.cmd")
	script := filepath.Join(filepath.Dir(installed), "vecnet") // As npm writes it beside the batch file.
	for _, path := range []string{batch, script, script + ".ps1", filepath.Join(filepath.Dir(installed), "other.cmd")} {
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(root, ".claude", "settings.local.json")
	reinstall := func(flags, file string) string {
		return "re-run `vecnet hook install --profile p" + flags + " --write --settings " + hookShellWord(file) + "`"
	}
	mixed := strings.Replace(hookAuditStanza("vecnet", "p", "", hookAuditAll), "--event user-prompt", "--event user-prompt --auto-ack", 1)
	both := strings.Replace(hookAuditStanza("vecnet", "p", "", hookAuditAll), `"command":"vecnet `, `"command":"tools/vecnet.exe `, 1)
	batchCmd, err := json.Marshal(hookShellWord(batch) + " hook --profile p --event session-start")
	if err != nil {
		t.Fatal(err)
	}
	nameAndBatch := strings.Replace(hookAuditStanza("vecnet", "p", "", hookAuditAll), `"command":"vecnet hook --profile p --event session-start"`, `"command":`+string(batchCmd), 1)
	for _, tc := range []struct {
		name, settings string
		wants          []string // empty: no warning
	}{
		{"name", hookAuditStanza("vecnet", "p", "", hookAuditAll), []string{" start vecnet ", danger, reinstall("", file)}},
		{"name with its extension and flags", hookAuditStanza("VECNET.exe", "p", " --auto-ack --mcp vecnet-p", hookAuditAll), []string{" start VECNET.exe ", danger, reinstall(" --auto-ack --mcp --settings-only", file)}},
		{"relative path", hookAuditStanza(`.\vecnet.exe`, "p", "", hookAuditAll), []string{` start .\vecnet.exe `, danger, reinstall("", file)}},
		{"drive-relative with letter", hookAuditStanza(`C:vecnet.exe`, "p", "", hookAuditAll), []string{` start C:vecnet.exe without an absolute path: `, danger, reinstall("", file)}},
		{"two spellings", both, []string{" start tools/vecnet.exe, vecnet ", danger, reinstall("", file)}},
		// A reinstall would leave these handlers, or change their flags.
		{"another name", hookAuditStanza("vecnet-dev", "p", "", hookAuditAll), []string{" start vecnet-dev ", danger, "absolute path of an .exe in the affected handlers"}},
		{"different flags", mixed, []string{" start vecnet ", danger, "absolute path of an .exe in the affected handlers"}},
		// The server of --mcp has the bare name too, and the repair leaves it alone.
		{"MCP server", hookAuditStanza("vecnet", "p", " --mcp vecnet-p", hookAuditAll), []string{danger, reinstall(" --mcp --settings-only", file) + "; run it in the project without --settings-only to replace the MCP server too"}},
		{"another name and its MCP server", hookAuditStanza("vecnet-dev", "p", " --mcp vecnet-p", hookAuditAll), []string{danger, "affected handlers, in single quotes, and register the MCP server with it too"}},
		{"batch file", hookAuditStanza(batch, "p", "", hookAuditAll), []string{" start " + batch + ", which is no .exe: ", node, reinstall("", file)}},
		{"batch file that is gone", hookAuditStanza(filepath.Join(filepath.Dir(batch), "gone", "vecnet.cmd"), "p", "", hookAuditAll), []string{" cannot run: ", " does not exist. With vecnet installed, ", reinstall("", file)}},
		{"npm's script", hookAuditStanza(script, "p", "", hookAuditAll), []string{" start " + script + ", which is no .exe: ", node, reinstall("", file)}},
		{"npm's script for PowerShell", hookAuditStanza(script+".ps1", "p", "", hookAuditAll), []string{" start " + script + ".ps1, which is no .exe: ", node, reinstall("", file)}},
		{"batch file from the top of a drive", hookAuditStanza(`\npm\VECNET.BAT`, "p", "", hookAuditAll), []string{` start \npm\VECNET.BAT without an absolute path: `, danger, reinstall("", file)}},
		{"batch file of another name", hookAuditStanza(filepath.Join(filepath.Dir(batch), "other.cmd"), "p", "", hookAuditAll), []string{"other.cmd, which is no .exe: ", node, "absolute path of an .exe in the affected handlers"}},
		{"name and batch file", nameAndBatch, []string{" start vecnet ", danger, `, and start ` + batch + `, which is no .exe: `, node, reinstall("", file)}},
		{"different flags and an MCP server", strings.Replace(mixed, "--event post-tool", "--event post-tool --mcp vecnet-p", 1), []string{danger, "affected handlers, in single quotes, and register the MCP server with it too"}},
		{"control characters", hookAuditStanza("tools/\x1b[31m\nvecnet\u202e", "p", "", hookAuditAll), []string{danger}},
		{"absolute path", hookAuditStanza(installed, "p", "", hookAuditAll), nil},
		{"path from the top of a drive", hookAuditStanza(`\tools\vecnet.exe`, "p", "", hookAuditAll), []string{` start \tools\vecnet.exe without an absolute path: `, danger, reinstall("", file)}},
		{"another profile", hookAuditStanza("vecnet", "q", "", hookAuditAll), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hookAuditProject(t, root, tc.settings)
			if got := claudeHookProblems(getenv, "p"); got != nil && !strings.Contains(got[0], " does not exist. Update the executable ") {
				t.Errorf("elsewhere: %q", got)
			}
			setHookInstallOS(t, "windows")
			got := claudeHookProblems(getenv, "p")
			if tc.wants == nil {
				if got != nil {
					t.Errorf("problems=%q", got)
				}
				return
			}
			warning := oneHookProblem(t, got)
			hookAuditWant(t, warning, append(tc.wants, "profile p in "+file)...)
			if strings.ContainsAny(warning, "\n\x1b\u202e") {
				t.Errorf("warning carries control characters: %q", warning)
			}
			if strings.Contains(warning, "MCP server") != strings.Contains(tc.settings, " --mcp ") {
				t.Errorf("warning is wrong about the MCP server: %q", warning)
			}
			if strings.Contains(warning, "affected handlers") && strings.Contains(warning, "hook install") {
				t.Errorf("warning offers a reinstall that does not help: %q", warning)
			}
		})
	}
	setHookInstallOS(t, "windows")
	hookAuditProject(t, root, hookAuditStanza("vecnet", "p", "", hookAuditAll))
	user := hookAuditFile(t, filepath.Join(env["HOME"], ".claude", "settings.json"), hookAuditStanza("vecnet", "p", "", hookAuditAll))
	got := claudeHookProblems(getenv, "p")
	if len(got) != 2 {
		t.Fatalf("problems=%q", got)
	}
	hookAuditWant(t, got[0], danger, reinstall("", file))
	hookAuditWant(t, got[1], danger, reinstall("", user))
}

// Among paths starting with a backslash, only UNC paths (\\server\share\...)
// count as absolute on Windows. Drive-relative paths (\tools\vecnet.exe) and
// incomplete UNC prefixes get the "without an absolute path" warning, while
// drive-letter paths, full UNC paths and Git Bash "/" paths stay absolute.
func TestHookBareProgramProblemWindowsPaths(t *testing.T) {
	setHookInstallOS(t, "windows")
	for _, tc := range []struct {
		bin      string
		wantWarn bool
	}{
		{`C:\tools\vecnet.exe`, false},
		{`c:/tools/vecnet.exe`, false},
		{`/c/tools/vecnet.exe`, false},
		{`\\server\share\vecnet.exe`, false},
		{`\\server\share\dir\vecnet.exe`, false},
		{`\\server\share/vecnet.exe`, false},
		{`\\server/share/vecnet.exe`, false},
		{`\\server/share\vecnet.exe`, false},
		{`\/server/share/vecnet.exe`, false},
		{`\tools\vecnet.exe`, true},
		{`\tools/vecnet.exe`, true},
		{`\vecnet.exe`, true},
		{`\`, true},
		{`\\`, true},
		{`\/`, true},
		{`\\server`, true},
		{`\\server\`, true},
		{`\\server/`, true},
		{`\\server\share`, true},
		{`\\server/share`, true},
		{`\\server\share\`, true},
		{`\\server/share/`, true},
		{`\\\share\vecnet.exe`, true},
		{`\\/share/vecnet.exe`, true},
		{`\\server\\vecnet.exe`, true},
		{`\\server//vecnet.exe`, true},
		{`\\.\tools\vecnet.exe`, true},
		{`\\.\tools/vecnet.exe`, true},
		{`\\server/../vecnet.exe`, true},
		{`C:vecnet.exe`, true},
		{`.\vecnet.exe`, true},
		{`tools\vecnet.exe`, true},
		{`vecnet`, true},
	} {
		t.Run(tc.bin, func(t *testing.T) {
			got := hookBareProgramProblem(hookInstallState{binaries: []string{tc.bin}}, "p", "settings.json", "`repair`")
			if !tc.wantWarn {
				if got != "" {
					t.Fatalf("bin=%q: got warning %q, want none", tc.bin, got)
				}
				return
			}
			hookAuditWant(t, got, "start "+tc.bin+" without an absolute path:")
		})
	}
}
