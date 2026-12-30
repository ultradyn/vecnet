package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/XertroV/vecnet/internal/platform"
)

// hookSettingsMax bounds what the audit reads of a settings file, so that one
// far larger costs no profile-named run its time.
const hookSettingsMax = 1 << 20

// hookResolvePath follows the symlinks in path that exist: its nearest
// existing ancestor is canonicalised and the missing remainder appended, so
// a path that does not exist yet still compares equal to the one it names.
func hookResolvePath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	probe, tail := abs, ""
	for {
		if real, err := platform.Canonical(probe); err == nil {
			return filepath.Join(real, tail)
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			return abs
		}
		tail = filepath.Join(filepath.Base(probe), tail)
		probe = parent
	}
}

// hookSamePath reports whether two paths name one file.
func hookSamePath(a, b string) bool {
	a, b = hookResolvePath(a), hookResolvePath(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// claudeConfigDir is Claude Code's own configuration directory:
// CLAUDE_CONFIG_DIR, else <home>/.claude. A relative CLAUDE_CONFIG_DIR is
// under the working directory, which is where Claude Code keeps its state
// then. ok is false when this run names none it can locate.
func claudeConfigDir(getenv func(string) string) (dir string, ok bool) {
	dir = getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		home := platform.Home(getenv)
		if home == "" {
			return "", false
		}
		dir = filepath.Join(home, ".claude")
	}
	if !filepath.IsAbs(dir) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", false
		}
		dir = filepath.Join(cwd, dir)
	}
	return filepath.Clean(dir), true
}

// hookSettingsAbove is the directory a session starts in to read settings, by
// its path: a .claude/settings.local.json is the project settings of the
// directory holding that .claude, through a link in either direction. The
// home directory reads one that its .claude links to wherever it lies, as for
// a ~/.claude-api that ~/.claude also names. "" when none does: no
// directory's project settings.
func hookSettingsAbove(settings string, getenv func(string) string) string {
	abs, err := filepath.Abs(settings)
	if err != nil {
		abs = filepath.Clean(settings)
	}
	for _, path := range []string{abs, hookResolvePath(abs)} {
		if dir := filepath.Dir(path); filepath.Base(dir) == ".claude" {
			return filepath.Dir(dir)
		}
	}
	if home := platform.Home(getenv); home != "" && hookSamePath(settings, filepath.Join(home, ".claude", "settings.local.json")) {
		return home
	}
	return ""
}

// hookReadSettings is a settings file's bytes for the audit: nil when the
// file is missing, unreadable, or past hookSettingsMax.
func hookReadSettings(file string) []byte {
	return hookAuditRead(file, hookSettingsMax)
}

// hookAuditRead is file's bytes, nil when they cannot be read whole within
// limit: the file is missing, or the handle the open returns is not a
// regular file of at most limit bytes. The handle, not a name checked
// before it, is what is validated — a name can change between a check and
// the open that follows it — and the open itself never waits: a FIFO or
// device at the path is opened without blocking and then set aside for not
// being a regular file. A symlink is followed: an install made through
// --settings may point a settings path at the file it wrote.
func hookAuditRead(file string, limit int64) []byte {
	f, err := hookAuditOpen(file)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(raw)) > limit {
		return nil
	}
	return raw
}

// claudeSessionStart is the directory this run's Claude Code session started
// in: hooks receive it as CLAUDE_PROJECT_DIR. Elsewhere it is the working
// directory, which a session's shell moves freely.
func claudeSessionStart(getenv func(string) string) string {
	if dir := getenv("CLAUDE_PROJECT_DIR"); dir != "" {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return dir
		}
	}
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	return dir
}

// claudeSessionSettings lists the settings.local.json files a Claude Code
// session started in dir reads hooks from, nearest first: the repository's
// top level and, for a linked worktree, the main checkout's beside its own,
// since a session there reads both. Outside a repository it is dir's own.
// Only .git entries are followed: git is not run, but GIT_CEILING_DIRECTORIES
// bounds the walk as it bounds git's own search.
func claudeSessionSettings(getenv func(string) string, dir string) []string {
	if dir == "" {
		return nil
	}
	ceilings := hookGitCeilings(getenv)
	own := []string{filepath.Join(dir, ".claude", "settings.local.json")}
	for probe := dir; ; {
		git := filepath.Join(probe, ".git")
		if info, err := os.Lstat(git); err == nil {
			files := []string{filepath.Join(probe, ".claude", "settings.local.json")}
			if !info.IsDir() {
				if main := hookGitFileCheckout(git, probe); main != "" && !hookSamePath(main, probe) {
					files = append(files, filepath.Join(main, ".claude", "settings.local.json"))
				}
			}
			return files
		}
		// The start directory is examined; a ceiling directory is not entered.
		parent := filepath.Dir(probe)
		if parent == probe || slices.ContainsFunc(ceilings, func(c string) bool { return hookSamePath(c, parent) }) {
			return own
		}
		probe = parent
	}
}

// hookGitCeilings is the run's GIT_CEILING_DIRECTORIES, each cleaned and
// resolved. Entries that are not absolute name nothing.
func hookGitCeilings(getenv func(string) string) []string {
	var ceilings []string
	for _, entry := range strings.Split(getenv("GIT_CEILING_DIRECTORIES"), string(os.PathListSeparator)) {
		if entry = filepath.Clean(entry); filepath.IsAbs(entry) {
			ceilings = append(ceilings, hookResolvePath(entry))
		}
	}
	return ceilings
}

// hookGitFileCheckout is the checkout a linked worktree's settings live in.
// A worktree's .git file names <main>/.git/worktrees/<name>, or
// <bare>/worktrees/<name> for a bare repository's worktree, each absolute or
// relative to the worktree. "" when git names anything else, such as a
// submodule, or when the .git entry is not a small regular file: nothing is
// waited for, and the handle the open returns, not a name checked before
// it, is what is read.
func hookGitFileCheckout(gitFile, worktree string) string {
	raw := hookAuditRead(gitFile, 4096)
	if raw == nil {
		return ""
	}
	target, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "gitdir: ")
	if !ok {
		return ""
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(worktree, target)
	}
	common := filepath.Dir(filepath.Clean(target))
	if filepath.Base(common) != "worktrees" {
		return ""
	}
	if filepath.Base(filepath.Dir(common)) == ".git" {
		return filepath.Dir(filepath.Dir(common))
	}
	return filepath.Dir(common)
}

// hookInstallState is what one or more settings files hold of the handlers
// `hook install` wrote for a profile.
type hookInstallState struct {
	events     []string
	binaries   []string
	swapped    []hookSwappedEvent
	flags      hookInstallFlags
	mixedFlags bool
	server     bool // some handler names an MCP server
}

type hookInstallFlags struct{ autoAck, mcp bool }

// hookSwappedEvent is a handler sitting under one of the installer's event
// keys whose command passes another event: key is the group Claude Code
// fires, command the --event the handler runs instead.
type hookSwappedEvent struct{ key, command string }

// absorb adds the handlers of another file to state.
func (s *hookInstallState) absorb(o hookInstallState) {
	if len(s.binaries) == 0 {
		s.flags = o.flags
	} else if s.flags != o.flags {
		s.mixedFlags = true
	}
	s.mixedFlags = s.mixedFlags || o.mixedFlags
	s.server = s.server || o.server
	for _, event := range o.events {
		if !slices.Contains(s.events, event) {
			s.events = append(s.events, event)
		}
	}
	for _, bin := range o.binaries {
		if !slices.Contains(s.binaries, bin) {
			s.binaries = append(s.binaries, bin)
		}
	}
	for _, swap := range o.swapped {
		if !slices.ContainsFunc(s.swapped, func(x hookSwappedEvent) bool { return x == swap }) {
			s.swapped = append(s.swapped, swap)
		}
	}
}

// claudeHookEventWord is the --event word the installer writes under key,
// and whether it writes under key at all.
func claudeHookEventWord(key string) (string, bool) {
	for _, e := range claudeHookEvents {
		if e.key == key {
			return e.name, true
		}
	}
	return "", false
}

// claudeSettingsInstall is what one settings file holds of the handlers
// `hook install` wrote for profile, and whether it holds any.
func claudeSettingsInstall(raw []byte, profile string) (hookInstallState, bool) {
	var state hookInstallState
	root, err := parseJSONNode(raw)
	if err != nil {
		return state, false // `hook install` reports a file it cannot merge
	}
	hooks := root.member("hooks")
	if hooks == nil || hooks.kind != '{' {
		return state, false
	}
	for i, key := range hooks.keys {
		var event string
		if json.Unmarshal(key, &event) != nil {
			continue
		}
		groups := hooks.vals[i]
		if groups.kind != '[' {
			continue
		}
		for _, group := range groups.vals {
			handlers := group.member("hooks")
			if handlers == nil || handlers.kind != '[' {
				continue
			}
			for _, handler := range handlers.vals {
				if handler.member("type").scalarString() != "command" {
					continue
				}
				m := matchOwnedHook(handler.member("command").scalarString())
				if m == nil || m[2] != profile {
					continue
				}
				one := hookInstallState{binaries: []string{hookOwnedBinary(m)}, flags: hookInstallFlags{autoAck: m[4] != "", mcp: m[5] != ""}, server: m[5] != ""}
				// The hook honors the command's --event over the group
				// Claude Code fires: a handler under one of the installer's
				// keys whose command names another event runs that event's
				// behavior instead, covering the group's for nothing.
				if word, ok := claudeHookEventWord(event); ok && m[3] != word {
					one.swapped = []hookSwappedEvent{{key: event, command: m[3]}}
				} else {
					one.events = []string{event}
				}
				state.absorb(one)
			}
		}
	}
	return state, len(state.events) > 0 || len(state.swapped) > 0
}

// hookRepairAdvice is the `hook install` that brings file up to date, to run
// from any directory: the command names the file with --settings, so the
// write lands on that file whatever the installer's default target would be
// (its start directory follows CLAUDE_PROJECT_DIR, which a session's shell
// keeps naming after the audit, and then the current directory), and the
// path is quoted as one shell word, so the command runs as printed. An
// empty result means a reinstall would overwrite differing handler flags.
func hookRepairAdvice(profile, file string, state hookInstallState) string {
	if state.mixedFlags {
		return ""
	}
	if abs, err := filepath.Abs(file); err == nil {
		file = abs
	}
	word, note := pathWord(file, "FILE")
	return "`" + hookRepairCommand(profile, state.flags.autoAck, state.flags.mcp) + " --settings " + word + "`" + note
}

// hookStaleProblem names the events none of the profile's handlers covers,
// except those a swapped handler already reports; repair is what
// hookRepairAdvice gives for the file it names.
func hookStaleProblem(state hookInstallState, profile, file, repair string) string {
	var missing []string
	for _, e := range claudeHookEvents {
		if slices.Contains(state.events, e.key) {
			continue
		}
		if slices.ContainsFunc(state.swapped, func(s hookSwappedEvent) bool { return s.key == e.key }) {
			continue
		}
		missing = append(missing, e.key)
	}
	if len(missing) == 0 {
		return ""
	}
	advice := "Re-run " + repair
	if repair == "" {
		advice = "Manually edit this settings file to add the missing hooks; existing handlers have different flags, so leave them unchanged"
	}
	return fmt.Sprintf("the Claude Code hooks for profile %s in %s are out of date: no %s hook. %s", profile, file, hookEventList(missing), advice)
}

// hookSwappedProblems names each handler the installer would not have
// written: one under an event key whose command invokes another event, so it
// never does the group's work. The installer keeps such a handler — it is
// not of the form it writes for the group, and it keeps what it did not
// write — so the warning's remedy is to correct the handler's --event, or
// remove it and re-run the repair, which then writes the group's handler;
// repair is what hookRepairAdvice gives for the file the handler sits in.
func hookSwappedProblems(state hookInstallState, profile, file, repair string) []string {
	var problems []string
	for _, s := range state.swapped {
		word, _ := claudeHookEventWord(s.key)
		problem := fmt.Sprintf("the Claude Code hooks for profile %s in %s are wired to the wrong event: the %s handler passes --event %s. Correct the handler to pass --event %s", profile, file, s.key, unbidi(flatten(s.command)), word)
		if repair != "" {
			problem += ", or remove it and re-run " + repair
		}
		problems = append(problems, problem)
	}
	return problems
}

// hookDeadBinaryProblems names each absolute executable of the profile's
// handlers in file that no longer exists; repair is what hookRepairAdvice
// gives for file.
func hookDeadBinaryProblems(state hookInstallState, profile, file, repair string) []string {
	var problems []string
	for _, bin := range state.binaries {
		// A bare name is vecnet from PATH, which every session resolves anew;
		// hookBareProgramProblem reports it on Windows.
		if !filepath.IsAbs(bin) {
			continue
		}
		if _, err := os.Stat(bin); errors.Is(err, os.ErrNotExist) {
			// The path is the settings file's text: one safe terminal line.
			advice := "Update the executable in the affected handlers to a working vecnet path"
			if base := filepath.Base(bin); repair != "" && (base == "vecnet" || base == "vecnet.exe" || hookSameProgram(bin, "vecnet")) {
				advice = "With vecnet installed, re-run " + repair
			}
			problems = append(problems, fmt.Sprintf("the Claude Code hooks for profile %s in %s cannot run: %s does not exist. %s", profile, file, unbidi(flatten(bin)), advice))
		}
	}
	return problems
}

// cutWindowsSep splits s around its first Windows path separator (\ or /).
func cutWindowsSep(s string) (before, after string, ok bool) {
	i := strings.IndexAny(s, `\/`)
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+1:], true
}

// hookWindowsAbs reports whether bin is an absolute executable path on Windows.
// Among paths beginning with a backslash, only UNC paths (\\server\share\...
// with either separator) count: a single leading backslash depends on the
// current drive. A leading "/" stays absolute because Bash reads
// /c/dir/vecnet.exe as an absolute path.
func hookWindowsAbs(bin string) bool {
	if strings.HasPrefix(bin, "/") {
		return true
	}
	if strings.HasPrefix(bin, `\`) {
		if len(bin) < 2 || (bin[1] != '\\' && bin[1] != '/') {
			return false
		}
		server, afterServer, ok := cutWindowsSep(bin[2:])
		if !ok || server == "" || server == "." || server == ".." {
			return false
		}
		share, tail, ok := cutWindowsSep(afterServer)
		return ok && share != "" && share != "." && share != ".." && tail != ""
	}
	return len(bin) >= 3 && (bin[0] >= 'A' && bin[0] <= 'Z' || bin[0] >= 'a' && bin[0] <= 'z') && bin[1] == ':' && (bin[2] == '\\' || bin[2] == '/')
}

// hookBareProgramProblem names the executables of the profile's handlers in file with
// which Windows can run a program of the project: those that are no absolute path, or
// no .exe. Only `hook install` replaces them. repair is as above.
func hookBareProgramProblem(state hookInstallState, profile, file, repair string) string {
	if hookInstallOS != "windows" {
		return ""
	}
	var names, others, starts []string
	for _, bin := range state.binaries {
		switch {
		case !hookWindowsAbs(bin):
			names = append(names, unbidi(flatten(bin)))
		case !hookExe(bin):
			if filepath.IsAbs(bin) {
				if _, err := os.Stat(bin); errors.Is(err, os.ErrNotExist) {
					continue // hookDeadBinaryProblems reports it
				}
			}
			others = append(others, unbidi(flatten(bin)))
		default:
			continue
		}
		if !hookSameProgram(bin, "vecnet") {
			repair = "" // it would leave this handler
		}
	}
	if len(names) > 0 {
		starts = append(starts, "start "+strings.Join(names, ", ")+" without an absolute path: Windows can run a program of that name in the project instead")
	}
	if len(others) > 0 {
		starts = append(starts, "start "+strings.Join(others, ", ")+", which is no .exe: it can run a node.exe in the project")
	}
	if len(starts) == 0 {
		return ""
	}
	// The MCP server got the same executable, and the audit does not see it.
	advice, server := "Write the absolute path of an .exe in the affected handlers, in single quotes", ", and register the MCP server with it too"
	if repair != "" {
		advice, server = "With vecnet installed, re-run "+repair, "; run it in the project without --settings-only to replace the MCP server too"
	}
	if state.server && !isLocalReserved(profile) {
		advice += server
	}
	return fmt.Sprintf("the Claude Code hooks for profile %s in %s %s. %s", profile, file, strings.Join(starts, ", and "), advice)
}

// claudeHookProblems names what keeps the Claude Code hooks installed for
// profile from doing their job where this run's session reads them. Each
// string is one warning. Nil means nothing to report: no handler for the
// profile is installed where the session reads, or none is at fault. It
// reads at most four settings files of at most 1 MiB and makes no request.
func claudeHookProblems(getenv func(string) string, profile string) []string {
	if profile == "" {
		return nil
	}
	files := claudeSessionSettings(getenv, claudeSessionStart(getenv))
	// Every session also reads the user settings, whatever directory it
	// starts in: the configuration directory's settings.json, the global
	// target `hook install --settings` documents.
	if dir, ok := claudeConfigDir(getenv); ok {
		files = append(files, filepath.Join(dir, "settings.json"))
	}
	// A session runs every handler in every file it reads, so the files are
	// judged together: an event one of them covers is installed.
	var all hookInstallState
	var dead, swapped []string
	var first string
	var firstState hookInstallState
	for _, file := range files {
		raw := hookReadSettings(file)
		if raw == nil {
			continue
		}
		state, installed := claudeSettingsInstall(raw, profile)
		if !installed {
			continue
		}
		if first == "" {
			// The stale repair names this file, and its own handlers' flags
			// are the policy a re-run writes there: another file's must not
			// reach it, since the installer replaces the handlers it finds
			// and would, borrowing the user settings' --auto-ack, turn this
			// file's manual acknowledgment automatic.
			first, firstState = file, state
		}
		all.absorb(state)
		repair := hookRepairAdvice(profile, file, state)
		dead = append(dead, hookDeadBinaryProblems(state, profile, file, repair)...)
		if bare := hookBareProgramProblem(state, profile, file, repair); bare != "" {
			dead = append(dead, bare)
		}
		swapped = append(swapped, hookSwappedProblems(state, profile, file, repair)...)
	}
	var problems []string
	if first != "" {
		if stale := hookStaleProblem(all, profile, first, hookRepairAdvice(profile, first, firstState)); stale != "" {
			problems = append(problems, stale)
		}
		problems = append(problems, dead...)
		problems = append(problems, swapped...)
		return problems
	}
	// Claude Code never loads its configuration directory's copy as user
	// settings. Worth a warning only while the session has no handlers of
	// its own: once it has, the copy serves a session started in the
	// directory above, or nothing, and is no fault of this one's.
	if dir, ok := claudeConfigDir(getenv); ok {
		local := filepath.Join(dir, "settings.local.json")
		if !slices.ContainsFunc(files, func(f string) bool { return hookSamePath(f, local) }) {
			if raw := hookReadSettings(local); raw != nil {
				if problem := claudeConfigDirProblem(raw, profile, local, getenv); problem != "" {
					problems = append(problems, problem)
				}
			}
		}
	}
	return problems
}

// claudeConfigDirProblem is the warning about the handlers `hook install`
// wrote for profile in file, a settings.local.json inside Claude Code's own
// configuration directory. Claude Code never loads it as user settings. Only
// a directory whose .claude is that configuration directory reads it as
// project settings, the directory above under the default name, or the home
// directory through a ~/.claude that links there; with neither, no session
// reads it at all. "" when the file holds none of the profile's handlers.
func claudeConfigDirProblem(raw []byte, profile, file string, getenv func(string) string) string {
	if _, installed := claudeSettingsInstall(raw, profile); !installed {
		return ""
	}
	if above := hookSettingsAbove(file, getenv); above != "" {
		return fmt.Sprintf("the Claude Code hooks for profile %s in %s do not run in this session: Claude Code never loads its own configuration directory's settings.local.json as user settings, and only a session started in %s reads it, as that directory's own project settings. To install the hooks for this session, run hook install from its directory; otherwise remove the profile's handlers from that file", profile, file, above)
	}
	return fmt.Sprintf("the Claude Code hooks for profile %s in %s never run: Claude Code never loads a settings.local.json kept inside its own configuration directory, neither as user settings nor as project settings. Remove the profile's handlers from that file to stop this warning; for the session that is to run the hooks, run hook install from that session's directory", profile, file)
}

// hookEventList is "SessionStart", "SessionStart or PostToolUse", or
// "SessionStart, UserPromptSubmit or PostToolUse".
func hookEventList(events []string) string {
	last := events[len(events)-1]
	if len(events) == 1 {
		return last
	}
	return strings.Join(events[:len(events)-1], ", ") + " or " + last
}

// hookRepairCommand is the `hook install` that brings an install up to date,
// keeping the flags its handlers already carry. For a pre-existing profile
// with the reserved name local, --mcp is omitted because hook install refuses
// it (vecnet-local is reserved for local messaging).
func hookRepairCommand(profile string, autoAck, mcp bool) string {
	command := "vecnet hook install --profile " + profile
	if autoAck {
		command += " --auto-ack"
	}
	if mcp && !isLocalReserved(profile) {
		command += " --mcp --settings-only"
	}
	return command + " --write"
}

// hookOwnedBinary is the executable word of a handler matchOwnedHook
// recognised, unquoted.
func hookOwnedBinary(m []string) string {
	word := m[1]
	switch {
	case strings.HasPrefix(word, "& '"):
		return strings.ReplaceAll(word[3:len(word)-1], "''", "'")
	case strings.HasPrefix(word, "'"):
		return strings.ReplaceAll(word[1:len(word)-1], `'"'"'`, "'")
	}
	return word
}

// codexHostCommands are the `codex` subcommands the delivery host runs
// itself; their output is the host's to read.
var codexHostCommands = []string{"verify", "guard", "settle", "report-status"}

// claudeHookAuditCommand reports whether a run of args reports problems with
// the named profile's Claude Code hooks. It stays silent for `hook`, runs
// and `install` alike: a hook run spends a short budget on delivery alone,
// and its stderr is read only from Claude Code's debug log. It is silent
// for `help`, and for the helper subcommands the delivery host runs itself,
// whose output is the host's to read.
func claudeHookAuditCommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "help", "hook":
		return false
	case "codex":
		return len(args) > 1 && !slices.Contains(codexHostCommands, args[1])
	case "claude":
		return len(args) > 1 && args[1] != "deliver" && args[1] != "runtime-snapshot"
	case "mcp":
		// The relay's stderr is Claude Code's to log, and PROTOCOL §13.7
		// fixes what it may hold.
		return false
	case "local":
		return false // uses no profile, and clients run its hooks and server
	}
	return true
}

// auditClaudeHooks warns when the Claude Code hooks installed for the named
// profile are at fault where this run's session reads them. It never changes
// a command's exit code or stdout. Warnings are best-effort: an unavailable
// native stderr pipe must not delay dispatch or kill the command.
func (a *app) auditClaudeHooks(args []string) {
	// The gate reads no environment: a hook run's is held by its own budget.
	if !claudeHookAuditCommand(args) {
		return
	}
	profile := a.namedProfile()
	if !hookInstallProfile.MatchString(profile) {
		return
	}
	problems := claudeHookProblems(a.getenv, profile)
	if len(problems) == 0 {
		return
	}
	var warnings strings.Builder
	for _, problem := range problems {
		fmt.Fprintf(&warnings, "vecnet: warning: %s\n", problem)
	}
	hookAuditWrite(a.stderr, []byte(warnings.String()))
}
