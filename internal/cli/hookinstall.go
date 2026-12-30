package cli

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/XertroV/vecnet/internal/platform"
)

type hookHandler struct {
	Type                   string `json:"type"`
	Command                string `json:"command"`
	Timeout                int    `json:"timeout"`
	AdditionalContextLimit int    `json:"additionalContextLimit,omitempty"`
}

type hookGroup struct {
	Matcher string        `json:"matcher,omitempty"`
	Hooks   []hookHandler `json:"hooks"`
}

// Each context has at most hookMaxUnits UTF-16 units, or 3*hookMaxUnits
// UTF-8 bytes. A token covers at least one byte, so this threshold keeps
// Codex from spilling peer text to hook_outputs. Pipes also cap output at
// hookPipeAtomicBytes.
const hookCodexContextLimit = 3 * hookMaxUnits

type hookInstallEvent struct {
	key, name, matcher string
	contextLimit       int
}

// claudeHookEvents are the Claude Code hooks `hook install` writes. SessionStart
// only registers the session root (claudeRegisterHook): it prints nothing and
// contacts no hub, so a resumed or fresh session is registered before its
// first prompt instead of on it.
var claudeHookEvents = []hookInstallEvent{
	{"SessionStart", "session-start", "", 0},
	{"UserPromptSubmit", "user-prompt", "", 0},
	{"PostToolUse", "post-tool", "*", 0},
}

var codexHookEvents = []hookInstallEvent{
	{"SessionStart", "session-start", "", hookCodexContextLimit},
	{"UserPromptSubmit", "user-prompt", "", hookCodexContextLimit},
	{"PostToolUse", "post-tool", "*", hookCodexContextLimit},
}

// Profiles never start with '-', so an installed command cannot be read
// as flags by the global flag parser.
var hookInstallProfile = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._-]{0,63}$`)
var hookShellSafe = regexp.MustCompile(`^[A-Za-z0-9/._-]+$`)

// hookShellWord is the only shell quoting hookCommand uses. It is for the text of a
// hook, whose shell is known; pathWord is for a command that a person copies.
func hookShellWord(bin string) string {
	if hookShellSafe.MatchString(bin) {
		return bin
	}
	return "'" + strings.ReplaceAll(bin, "'", `'"'"'`) + "'"
}

// Codex uses PowerShell for Windows command hooks; Claude Code retains its
// Bash hook contract on Windows. Do not use a call operator to quote arguments.
func codexHookWord(bin string) string {
	if runtime.GOOS != "windows" {
		return hookShellWord(bin)
	}
	if hookShellSafe.MatchString(bin) {
		return bin
	}
	return "& '" + strings.ReplaceAll(bin, "'", "''") + "'"
}

// hookCommand is an installed handler's command; mcp, when not empty, is
// the MCP server name its hints name (`hook install --mcp`).
func hookCommand(bin, profile, event string, autoAck bool, mcp string) string {
	command := hookShellWord(bin) + " hook --profile " + profile + " --event " + event
	if autoAck {
		command += " --auto-ack"
	}
	if mcp != "" {
		command += " --mcp " + mcp
	}
	return command
}

// hookOwnedCommand matches exactly the commands hookCommand can emit, so a
// re-run with or without --mcp replaces them in place.
var hookOwnedCommand = regexp.MustCompile(`^([A-Za-z0-9/._-]+|'(?:[^']|'"'"')*') hook --profile ([^ ]+) --event ([^ ]+)( --auto-ack)?( --mcp vecnet-[A-Za-z0-9_-]{1,24})?$`)

// Windows hooks use PowerShell's call operator and literal single-quoted
// strings. Recognize only our canonical output, never arbitrary shell syntax.
var hookOwnedPowerShell = regexp.MustCompile(`^(& '(?:[^']|'')*') hook --profile ([^ ]+) --event ([^ ]+)( --auto-ack)?( --mcp vecnet-[A-Za-z0-9_-]{1,24})?$`)

func matchOwnedHook(command string) []string {
	if runtime.GOOS == "windows" && strings.HasPrefix(command, "& '") {
		return hookOwnedPowerShell.FindStringSubmatch(command)
	}
	return hookOwnedCommand.FindStringSubmatch(command)
}

// errHookInstallMCP refuses `hook install --mcp` for a profile with no MCP
// server name, or under a global --as the installed hooks never carry.
var errHookInstallMCP = usageErr("hook install --mcp: profile must be 1-24 letters, digits, _ or - (MCP server names), and the installed hooks never take --as")

// hookClaudeTimeout bounds each `claude mcp` run of `hook install --mcp --write`.
var hookClaudeTimeout = 10 * time.Second

// hookInstallOS is the system that hooks are installed for; tests choose it.
var hookInstallOS = runtime.GOOS

// hookInstallBin returns the absolute path of the installed program that bin, a
// name without a path, means on Windows. It looks in search, a PATH, for one that
// skip does not refuse.
func hookInstallBin(bin, search string, skip func(dir, program string) bool) (string, error) {
	const why = "on Windows a hook names its program by an absolute path, because Windows can run one of the same name in the project instead"
	if strings.ContainsAny(bin, `/\:`) {
		return "", &refusedError{msg: "hook install: " + bin + " is not an absolute path: " + why + `; pass the whole path, as in --bin C:\...\vecnet.exe`}
	}
	name := hookProgramName(bin)
	for _, dir := range windowsPathEntries(search) {
		dir = filepath.Clean(dir)
		// Package managers put the project's node_modules\.bin on PATH for what they run.
		if !filepath.IsAbs(dir) || filepath.Base(dir) == ".bin" && filepath.Base(filepath.Dir(dir)) == "node_modules" {
			continue
		}
		program := filepath.Join(dir, name+".exe")
		if !hookRegularFile(program) && strings.EqualFold(name, "vecnet") && hookRegularFile(filepath.Join(dir, "vecnet.cmd")) {
			program = hookNPMProgram(dir)
		}
		if hookRegularFile(program) && !inTemporary(program) && !skip(dir, program) {
			return program, nil
		}
	}
	return "", &refusedError{msg: "hook install: PATH has no installed .exe for " + bin + " outside the project: " + why + "; install vecnet with `npm install -g vecnet`, or name the program with" + ` --bin C:\...\vecnet.exe`}
}

// hookNPMProgram is where npm keeps the program behind the vecnet, vecnet.cmd and
// vecnet.ps1 in dir; npm/bin/run.cjs finds the same one.
func hookNPMProgram(dir string) string {
	return filepath.Join(dir, "node_modules", "vecnet", "native", "win32-"+strings.Replace(runtime.GOARCH, "amd64", "x64", 1), "vecnet.exe")
}

// hookExe reports whether path names an .exe on Windows, which drops dots and spaces
// at the end. npm's vecnet.cmd runs a bare node, so a node.exe in the project can run
// instead, and Windows can run that file for the path of the vecnet beside it.
func hookExe(path string) bool {
	return strings.EqualFold(filepath.Ext(strings.TrimRight(path, ". ")), ".exe")
}

// hookBin returns the program that hooks in the file target, and an MCP server,
// name for bin; target is empty for the default file, and projects are more
// directories that a session with them can start in. Windows can look for a bare
// name in the working directory, which is the project, before PATH. So there it is
// the absolute path of an .exe, or the installation is refused. A build in a
// worktree gets a warning, and none is taken unattended, where nobody reads it.
func (a *app) hookBin(bin, target string, unattended bool, projects ...string) (string, error) {
	if hookInstallOS != "windows" {
		return bin, nil
	}
	path := strings.TrimRight(bin, ". ") // what Windows starts, and hookProgramName knows
	if filepath.IsAbs(bin) && hookExe(bin) {
		return path, nil // the caller has warned about it
	}
	if filepath.IsAbs(bin) {
		program := hookNPMProgram(filepath.Dir(path))
		if name := strings.ToLower(filepath.Base(path)); name != "vecnet" && name != "vecnet.cmd" && name != "vecnet.ps1" || !hookRegularFile(program) {
			program = path + ".exe"
		}
		if ext := filepath.Ext(path); ext != "" && program == path+".exe" || !hookRegularFile(program) {
			return "", &refusedError{msg: "hook install: " + bin + " is no .exe: on Windows it can run a node.exe in the project, or not start at all" + `; name the program itself with --bin C:\...\vecnet.exe, or run ` + "`npm install -g vecnet` and leave out --bin"}
		}
		fmt.Fprintf(a.stderr, "using %s, the program behind %s\n", program, bin)
		return program, nil
	}
	ofProject := a.hookProjectPrograms(target, unattended, projects...)
	built := func(program string) bool { return inWorktree(program) || inWorktree(hookResolvePath(program)) }
	program, err := hookInstallBin(bin, a.getenv("PATH"), func(dir, program string) bool {
		return ofProject(dir, program) || unattended && built(program)
	})
	if err == nil && !unattended {
		fmt.Fprintf(a.stderr, "using %s, found through PATH\n", program)
	}
	if err == nil && built(program) {
		a.warn("%s", worktreeBinWarning)
	}
	return program, err
}

// hookProjectPrograms tells the programs that can be planted: those in the project
// of the hooks in target, in the working directory and, unattended, in every project
// of the inventory: the background repair does not know in which one the command ran
// that started it. dir is the entry of PATH that led to program.
func (a *app) hookProjectPrograms(target string, unattended bool, projects ...string) func(dir, program string) bool {
	homes := []string{platform.Home(a.getenv), a.getenv("USERPROFILE")} // HOME can name another one
	// npm and others install below the user's own directory. That one, or one above
	// it, is no project, even if it is a repository.
	aboveHome := func(project string) bool {
		return slices.ContainsFunc(homes, func(home string) bool { return home != "" && hookPathBelow(home, project) })
	}
	cwd, _ := os.Getwd()
	projects = append(slices.Clone(projects), a.getenv("CLAUDE_PROJECT_DIR"), a.localProjectRoot)
	starts := append(slices.Clone(projects), cwd)
	// The directories of target, as given and resolved: a link can lead into a project
	// or out of it, and both ends count.
	var dirs []string
	if target != "" {
		starts = append(starts, target) // for pi it can be a directory
		dir, _ := filepath.Abs(filepath.Dir(target))
		dirs = []string{dir, hookResolvePath(dir), filepath.Dir(hookResolvePath(target))}
	}
	// The background repair starts in the root of a drive, which is a project only if
	// the hooks go there. Without a target they go into the working directory.
	if top := hookResolvePath(cwd); target == "" || filepath.Dir(top) != top || slices.ContainsFunc(dirs, func(dir string) bool { return hookSamePath(dir, top) }) {
		projects = append(projects, cwd)
	}
	// The directory above every client directory on the way up is a project: pi also loads
	// .pi/extensions/NAME/index.ts, and such an extension can be a project of its own.
	for _, dir := range dirs {
		for ; filepath.Dir(dir) != dir; dir = filepath.Dir(dir) {
			if slices.ContainsFunc([]string{".claude", ".codex", ".pi"}, func(name string) bool { return strings.EqualFold(name, filepath.Base(dir)) }) {
				projects, starts = append(projects, filepath.Dir(dir)), append(starts, filepath.Dir(dir))
			}
		}
	}
	for _, start := range starts {
		if start == "" {
			continue
		}
		given, _ := filepath.Abs(start)
		for _, dir := range []string{given, hookResolvePath(start)} {
			// Every checkout above counts: a planted .git must not end the search.
			for ; ; dir = filepath.Dir(dir) {
				git := filepath.Join(dir, ".git")
				if _, err := os.Lstat(git); err == nil {
					projects = append(projects, dir, hookGitFileCheckout(git, hookResolvePath(dir)))
				}
				if filepath.Dir(dir) == dir {
					break
				}
			}
		}
	}
	if unattended {
		known, _ := a.localProjects() // An unreadable inventory must not stop a repair.
		for _, p := range known {
			if filepath.Dir(p.Root) != p.Root && !aboveHome(p.Root) {
				projects = append(projects, p.Root)
			}
		}
	}
	projects = slices.DeleteFunc(projects, func(project string) bool { return project == "" })
	return func(dir, program string) bool {
		return hookSamePath(dir, cwd) || slices.ContainsFunc(projects, func(project string) bool {
			if aboveHome(project) {
				return hookSamePath(dir, project)
			}
			return hookPathBelow(program, project)
		})
	}
}

// hookProgramName is bin without the extension that Windows would add, or npm for
// PowerShell.
func hookProgramName(bin string) string {
	if ext := strings.ToLower(filepath.Ext(bin)); slices.Contains([]string{".exe", ".cmd", ".bat", ".ps1"}, ext) {
		return bin[:len(bin)-len(ext)]
	}
	return bin
}

func hookRegularFile(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

var windowsPathEntry = regexp.MustCompile(`(?:"[^"]*"|'[^']*')[^;]*|[^;]+`)
var windowsPathQuote = regexp.MustCompile(`^["']|["']$`)

// windowsPathEntries reads PATH as windowsPathEntries in
// connectors/hub-client/src/platform.ts does, which says why.
func windowsPathEntries(path string) []string {
	var dirs []string
	for _, entry := range windowsPathEntry.FindAllString(path, -1) {
		if dir := windowsPathQuote.ReplaceAllString(entry, ""); dir != "" {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

// defaultBin returns a persistent executable path when it is the vecnet
// binary. Test executables and go-run binaries use PATH's vecnet instead.
// The warning is returned so installation can send it only to stderr.
func defaultBin(exe string) (bin, warning string) {
	if filepath.Base(exe) != platform.Exe("vecnet") {
		return "vecnet", ""
	}
	absolute, err := filepath.Abs(exe)
	if err != nil {
		return "vecnet", "cannot resolve executable; using vecnet from PATH"
	}
	if inTemporary(absolute) {
		return "vecnet", "executable is temporary; using vecnet from PATH"
	}
	if inWorktree(absolute) {
		return absolute, worktreeBinWarning
	}
	return absolute, ""
}

// inTemporary recognizes places that are emptied without notice: temporary
// directories and npm's cache of packages that npx runs. The shared /tmp counts
// for a process with its own TMPDIR too; macOS keeps it in /private/tmp.
func inTemporary(path string) bool {
	if inNPXCache(path) {
		return true
	}
	dirs := []string{os.TempDir()}
	if hookInstallOS != "windows" {
		dirs = append(dirs, "/tmp", "/private/tmp")
	}
	return slices.ContainsFunc(dirs, func(dir string) bool { return hookPathBelow(path, dir) })
}

func inNPXCache(path string) bool {
	return slices.Contains(strings.Split(filepath.ToSlash(path), "/"), "_npx")
}

// vecnetOnPath reports whether the hosts that run hooks can find vecnet by name.
// npx puts its cache on the PATH of the copy it runs, and only of that one.
func vecnetOnPath(search string) bool {
	names := []string{"vecnet"}
	if runtime.GOOS == "windows" {
		names = []string{"vecnet.exe", "vecnet.cmd", "vecnet.ps1"}
	}
	for _, dir := range filepath.SplitList(search) {
		if !filepath.IsAbs(dir) || inNPXCache(dir) {
			continue
		}
		for _, name := range names {
			if st, err := os.Stat(filepath.Join(dir, name)); err == nil && st.Mode().IsRegular() && (runtime.GOOS == "windows" || st.Mode()&0111 != 0) {
				return true
			}
		}
	}
	return false
}

// hookPathBelow reports whether path is in dir, as written or with symlinks resolved.
func hookPathBelow(path, dir string) bool {
	below := func(path, dir string) bool {
		rel, err := filepath.Rel(dir, path)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	return below(path, dir) || below(hookResolvePath(path), hookResolvePath(dir))
}

const worktreeBinWarning = "executable is in a worktree; the path will disappear when the worktree is cleaned up"

// inWorktree recognizes the usual worktree directories by name and any other
// linked worktree by its .git file.
func inWorktree(path string) bool {
	if slash := filepath.ToSlash(path); strings.Contains(slash, "/.worktrees/") || strings.Contains(slash, "/.claude/worktrees/") {
		return true
	}
	if !filepath.IsAbs(path) {
		return false
	}
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		if st, err := os.Lstat(filepath.Join(dir, ".git")); err == nil && st.Mode().IsRegular() {
			return true
		}
		if filepath.Dir(dir) == dir {
			return false
		}
	}
}

func (a *app) cmdHookInstall(args []string) error {
	o, err := parseFlags("hook install", args, map[string]flagKind{
		"client": strFlag, "profile": strFlag, "write": boolFlag, "settings": strFlag, "auto-ack": boolFlag, "bin": strFlag, "mcp": boolFlag, "settings-only": boolFlag, "dry-run": boolFlag, "rollback": strFlag, "global": boolFlag,
	})
	if err != nil {
		return err
	}
	if len(o.pos) != 0 {
		return usageErr("hook install: unexpected positional arguments")
	}
	client := "claude"
	if o.has("client") {
		client = o.str("client")
	}
	if client != "claude" && client != "codex" && client != "agy" && client != "pi" {
		return usageErr("hook install: --client must be claude or codex, agy or pi")
	}
	if o.has("global") && client != "pi" {
		return usageErr("hook install: --global requires --client pi")
	}
	if client == "pi" {
		switch {
		case o.has("mcp"):
			return usageErr("hook install: --mcp is not supported for --client pi; the hints name the vecnet CLI")
		case o.has("auto-ack"):
			return usageErr("hook install: pi hooks never acknowledge messages; omit --auto-ack")
		case o.has("rollback"):
			return usageErr("hook install: --rollback requires --client codex")
		case o.has("global") && o.has("settings"):
			return usageErr("hook install: --global and --settings are mutually exclusive")
		}
	}
	if client == "agy" && agyInstallOS == "windows" {
		// agy runs hook commands under cmd /c, where the installer's POSIX
		// quoting breaks; the Windows path is not qualified yet.
		return &refusedError{msg: "hook install: agy hooks are not qualified on Windows yet"}
	}
	if client == "codex" && o.has("mcp") {
		return usageErr("hook install: --mcp registration is supported only for --client claude")
	}
	if o.has("settings-only") && (client != "claude" || !o.has("settings")) {
		return usageErr("hook install: --settings-only requires --client claude and --settings PATH")
	}
	registerMCP := o.has("mcp") && !o.has("settings-only")
	if o.has("write") && o.has("dry-run") {
		return usageErr("hook install: --write and --dry-run are mutually exclusive")
	}
	if client == "agy" && o.has("rollback") {
		return usageErr("hook install: --rollback requires --client codex")
	}
	if client != "codex" && client != "agy" && client != "pi" && (o.has("rollback") || o.has("dry-run")) {
		// Claude's exact pre-agy wording (git show 68e5aeb8).
		return usageErr("hook install: --rollback and --dry-run require --client codex")
	}
	if client == "codex" && o.has("auto-ack") {
		return usageErr("hook install: Codex hooks never claim or acknowledge messages; omit --auto-ack")
	}
	if client == "agy" && o.has("auto-ack") {
		return usageErr("hook install: agy hooks never claim or acknowledge messages; omit --auto-ack")
	}
	codexAdvice := func() {
		if client == "codex" {
			fmt.Fprintln(a.stderr, "codex: trust these hooks in /hooks before they run; new or changed hooks are skipped until trusted")
			fmt.Fprintln(a.stderr, "codex: project hooks load only in a trusted project; to keep its files personal, list .codex/hooks.json* in .git/info/exclude")
		}
	}
	profile := o.str("profile")
	if named := cmp.Or(profile, a.namedProfile()); client != "codex" && isLocalReserved(named) {
		if err := a.localHooksAllowed(named, o.has("mcp")); err != nil {
			return err
		}
	}
	if client != "codex" && !o.has("profile") {
		// A hook is an agent's identity: never the operator of a bare run.
		if a.namedProfile() == "" {
			return usageErr("hook install: name the agent's profile with --profile P (or --net P, or $VECNET_PROFILE)")
		}
		_, profile, _, err = a.connect()
		if err != nil {
			return err
		}
	}
	if client != "codex" && !hookInstallProfile.MatchString(profile) {
		return usageErr("hook install: profile must match [A-Za-z0-9._][A-Za-z0-9._-]{0,63}")
	}
	mcp := ""
	if o.has("mcp") {
		if mcp = mcpServerName(profile, ""); mcp == "" || a.as != "" {
			return errHookInstallMCP
		}
	}
	bin := o.str("bin")
	if o.has("bin") {
		if bin == "" {
			return usageErr("hook install: --bin must not be empty")
		}
		if inWorktree(bin) {
			a.warn("%s", worktreeBinWarning)
		}
	} else {
		exe, err := localExecutable()
		if err != nil {
			return err
		}
		var warning string
		bin, warning = defaultBin(exe)
		if warning != "" {
			a.warn("%s", warning)
		}
	}
	if client != "codex" { // installCodexHooksExpected does it: a repair begins there.
		target := o.str("settings")
		if o.has("global") {
			if dir, err := piAgentDir(a.getenv); err == nil { // Else installPiHooks says why.
				target = filepath.Join(dir, "extensions", piExtensionName(profile))
			}
		}
		var projects []string
		if registerMCP { // for the working directory, also in the root of a drive
			cwd, _ := os.Getwd()
			projects = append(projects, cwd)
		}
		if bin, err = a.hookBin(bin, target, false, projects...); err != nil {
			return err
		}
	}
	if client == "pi" {
		return a.installPiHooks(o, bin, profile)
	}
	path := o.str("settings")
	// The start directory picks the default target, and is where `claude
	// mcp` registers a local-scope server. Claude Code exports
	// CLAUDE_PROJECT_DIR, the directory the session started in, to hooks;
	// it stays put when the session's cwd moves.
	cwd, cwdErr := os.Getwd()
	start, from := cwd, "cwd"
	projectDir := a.getenv("CLAUDE_PROJECT_DIR")
	projectOK := false
	if client == "claude" && projectDir != "" {
		if info, err := os.Stat(projectDir); err == nil && info.IsDir() {
			start, from, projectOK = projectDir, "CLAUDE_PROJECT_DIR", true
		}
	}
	if cwdErr != nil && !projectOK && (!o.has("settings") || registerMCP) {
		return cwdErr
	}
	codexRoot := ""
	// codexUnknown records a repository-discovery failure that is not git's
	// own "not a git repository" answer (git missing, timed out, refused the
	// repository): the default target's tracking status is then unknown.
	var codexUnknown error
	agyRoot := ""
	// agyUnknown carries the same discovery failure for the agy target.
	var agyUnknown error
	if o.has("settings") {
		if path == "" {
			return usageErr("hook install: --settings must not be empty")
		}
		fmt.Fprintf(a.stderr, "settings target %s (explicit --settings)\n", path)
	} else if client == "codex" {
		root, fallback, gitUnknown := a.projectTargetRoot(cwd)
		reason := "git top-level; Codex project hooks"
		if fallback {
			reason = "cwd fallback; Codex project hooks"
		} else {
			codexRoot = root
		}
		codexUnknown = gitUnknown
		path = filepath.Join(root, ".codex", "hooks.json")
		fmt.Fprintf(a.stderr, "settings target %s (%s)\n", path, reason)
	} else if client == "agy" {
		root, fallback, gitUnknown := a.projectTargetRoot(cwd)
		reason := "git top-level; agy workspace hooks"
		if fallback {
			reason = "cwd fallback; agy workspace hooks"
		} else {
			agyRoot = root
		}
		agyUnknown = gitUnknown
		path = filepath.Join(root, ".agents", "hooks.json")
		fmt.Fprintf(a.stderr, "settings target %s (%s)\n", path, reason)
	} else {
		if projectOK && projectDir != cwd {
			fmt.Fprintf(a.stderr, "using CLAUDE_PROJECT_DIR %s rather than the current directory\n", projectDir)
		} else if !projectOK && projectDir != "" {
			a.warn("CLAUDE_PROJECT_DIR %s is not a directory; using the current directory", projectDir)
		}
		root, gitErr := a.hookGit(start, "--show-toplevel")
		reason := from + " git top-level; personal settings.local.json"
		if gitErr != nil || root == "" {
			root = start
			reason = from + " fallback; personal settings.local.json"
			fmt.Fprintf(a.stderr, "not in a git repository; using %s\n", start)
		} else if main := a.hookMainCheckout(start); main != "" {
			want := filepath.Join(main, ".claude", "settings.local.json")
			a.warn("%s is a linked git worktree; Claude Code reads settings.local.json from the main checkout's root, so sessions here most likely read %s. Rerun from %s, or pass --settings %s", root, want, main, want)
		}
		path = filepath.Join(root, ".claude", "settings.local.json")
		fmt.Fprintf(a.stderr, "settings target %s (%s)\n", path, reason)
	}
	if client == "claude" {
		// Claude Code never loads its configuration directory's
		// settings.local.json as user settings. Only a directory whose .claude
		// is that configuration directory makes it project settings, read by a
		// session started there: <home>/.claude, also through a link from it,
		// where a session in the home directory must not land its hooks by
		// default. The file is named exactly: the directory holds other
		// settings a session does load, above all settings.json, the user
		// settings every session reads.
		config, ok := claudeConfigDir(a.getenv)
		if ok && hookSamePath(path, filepath.Join(config, "settings.local.json")) {
			above := hookSettingsAbove(path, a.getenv)
			if !o.has("settings") {
				return fmt.Errorf("hook install: %s is Claude Code's own configuration directory's settings.local.json (%s). Claude Code never loads it as user settings: only a session started in %s reads it, as that directory's own project settings. For such a session rerun with --settings %s; for a session started anywhere else, run hook install from its project directory", path, hookResolvePath(config), above, path)
			}
			if above != "" {
				a.warn("%s is Claude Code's own configuration directory's settings.local.json; only a session started in %s loads these hooks", path, above)
			} else {
				a.warn("%s is Claude Code's own configuration directory's settings.local.json; no session loads it", path)
			}
		}
	}
	if client == "codex" {
		if o.has("write") && !o.has("settings") {
			// A redirected target is already unsafe; an index probe failure
			// must not mask that refusal.
			if err := defaultSettingsRedirect(path, "the project .codex/hooks.json"); err != nil {
				return err
			}
			if codexUnknown != nil {
				return fmt.Errorf("hook install: cannot tell whether %s is tracked by git (repository discovery failed: %s); pass --settings %s to write it anyway", path, hookGitReason(codexUnknown), path)
			}
			if codexRoot != "" {
				if err := a.checkCodexUntracked(codexRoot, path); err != nil {
					return err
				}
			}
		}
		err := a.installCodexHooks(path, bin, o)
		if err == nil {
			codexAdvice()
			fmt.Fprintln(a.stderr, "codex: generic hooks never deliver peer content; use vecnet --net P codex setup for exact-thread app-server delivery")
		}
		return err
	}
	if client == "agy" {
		dir, _ := filepath.Split(path) // filepath.Dir would take link/.. as text
		mcpPath := dir + "mcp_config.json"
		if err := a.installAgyHooks(path, mcpPath, agyRoot, agyUnknown, bin, profile, mcp, o); err != nil {
			return err
		}
		a.agyAdvice(mcp)
		return nil
	}
	warnOthers := func(raw []byte) {
		if others := otherHookProfiles(raw, profile); len(others) > 0 {
			also := ""
			if mcp != "" {
				also = "; every session there also sees each registered vecnet MCP server's tools"
			}
			a.warn("%s already has vecnet hooks for profile(s) %s; every Claude Code session that reads it runs all of them. Session binding keeps each profile's deliveries in one session, and a session that runs several profiles' hooks binds none of them until its agent runs `vecnet hook rebind --profile P` (PROTOCOL §13.9). Launch each session with its own profile, e.g. VECNET_PROFILE=%s claude, so the other profiles' hooks stay silent there%s", path, strings.Join(others, ", "), profile, also)
		}
	}
	if !o.has("write") {
		if raw, err := platform.ReadFile(path); err == nil {
			warnOthers(raw)
		}
	}
	a.warnNestedCheckouts(path)
	var register []string
	if registerMCP {
		register = []string{"mcp", "add", "--scope", "local", mcp}
		// --env follows the name: a variadic option before it would take it.
		if conf := a.getenv("VECNET_CONFIG"); conf != "" {
			if abs, err := filepath.Abs(conf); err == nil {
				conf = abs
			}
			register = append(register, "--env", "VECNET_CONFIG="+conf)
		}
		register = append(register, "--", bin, "--net", profile, "mcp")
	}
	if !o.has("write") {
		stanza, _, err := mergeHooks(nil, bin, profile, o.has("auto-ack"), mcp, claudeHookEvents)
		if err != nil {
			return err
		}
		if _, err := fmt.Fprintf(a.stdout, "%s\n", stanza); err != nil {
			return err
		}
		fmt.Fprintf(a.stderr, "would merge into %s; rerun with --write\n", path)
		if register != nil {
			a.printMCPRegistration(register)
		}
		return nil
	}
	if !o.has("settings") {
		if err := defaultSettingsRedirect(path, "the personal settings.local.json"); err != nil {
			return err
		}
	}
	var before []byte
	changed, err := a.updateHookSettings(path, func(existing []byte) ([]byte, bool, error) {
		before = existing
		return mergeHooks(existing, bin, profile, o.has("auto-ack"), mcp, claudeHookEvents)
	})
	if err != nil {
		return err
	}
	warnOthers(before)
	if !changed {
		fmt.Fprintf(a.stderr, "unchanged %s\n", path)
	} else {
		fmt.Fprintf(a.stderr, "wrote %s (SessionStart, UserPromptSubmit, PostToolUse)\n", path)
	}
	if register != nil {
		a.printMCPRegistration(register)
		a.registerMCP(start, mcp, register)
	}
	return nil
}

// printMCPRegistration prints the `claude mcp add` command for argv on
// stderr, for the shells of this system.
func (a *app) printMCPRegistration(argv []string) {
	words, notes := make([]string, len(argv)), ""
	for i, w := range argv {
		conf, isConf := strings.CutPrefix(w, "VECNET_CONFIG=")
		note := ""
		switch {
		case isConf && shellOS != "windows":
			words[i], note = pathWord(conf, "CONFIG")
			words[i] = "VECNET_CONFIG=" + words[i]
		case isConf:
			words[i], note = pathWord(w, "SETTING")
		case len(w) > 2 && strings.HasPrefix(w, "--"):
			words[i] = w // A flag. PowerShell takes a bare -- away from a script such as npm's claude.ps1.
		default:
			words[i], note = pathWord(w, "VECNET")
		}
		notes += note
	}
	fmt.Fprintf(a.stderr, "MCP registration (local scope: this project only): claude %s%s\n", strings.Join(words, " "), notes)
}

// registerMCP replaces the local-scope MCP server name in dir's project
// config with the add argv, when claude is on PATH. Local-scope MCP config
// is per project, so claude runs in the installer's start directory. A
// failure is reported; the hooks are already written.
func (a *app) registerMCP(dir, name string, add []string) {
	claude, err := exec.LookPath("claude")
	if err != nil {
		a.warn("claude is not on PATH; run the command above to register MCP server %s", name)
		return
	}
	run := func(argv []string) error {
		ctx, cancel := context.WithTimeout(a.ctx, hookClaudeTimeout)
		defer cancel()
		executable, arguments, err := hookMCPInvocation(claude, argv)
		if err != nil {
			return err
		}
		cmd := exec.CommandContext(ctx, executable, arguments...)
		platform.Background(cmd)
		platform.CancelTree(cmd)
		cmd.Dir = dir
		cmd.WaitDelay = 100 * time.Millisecond
		out, err := cmd.CombinedOutput()
		if err != nil {
			if msg := strings.TrimSpace(string(out)); msg != "" {
				return fmt.Errorf("%w: %s", err, inert(msg, 200))
			}
		}
		return err
	}
	_ = run([]string{"mcp", "remove", "--scope", "local", name}) // absent is fine
	if err := run(add); err != nil {
		a.warn("claude mcp add failed (%v); run the command above to register MCP server %s", err, name)
		return
	}
	fmt.Fprintf(a.stderr, "registered MCP server %s (local scope, %s)\n", name, dir)
}

// warnNestedCheckouts warns when the target's checkout sits inside, or
// contains, another checkout whose settings.local.json already has vecnet
// hooks: a Claude Code session in the inner one can load both files, so it
// runs both sets of hooks (issue 39). Ancestors are found by walking up;
// nested ones from `git worktree list`. Errors just skip the check.
func (a *app) warnNestedCheckouts(path string) {
	if filepath.Base(filepath.Dir(path)) != ".claude" {
		return
	}
	root := filepath.Dir(filepath.Dir(path))
	home := platform.Home(a.getenv)
	report := func(dir, rel string) {
		raw, err := platform.ReadFile(filepath.Join(dir, ".claude", "settings.local.json"))
		if err != nil {
			return
		}
		if profiles := otherHookProfiles(raw, ""); len(profiles) > 0 {
			a.warn("%s is %s %s, whose .claude/settings.local.json has vecnet hooks for profile(s) %s; a Claude Code session in the inner checkout can load both files and run both sets of hooks. Launch each session with VECNET_PROFILE=<its profile> (PROTOCOL §13.9)", root, rel, dir, strings.Join(profiles, ", "))
		}
	}
	for dir := filepath.Dir(root); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if dir != home {
			report(dir, "inside")
		}
	}
	list, err := a.hookGit(root, "--show-toplevel") // cheap probe: is root in git?
	if err != nil || list == "" {
		return
	}
	ctx, cancel := context.WithTimeout(a.ctx, localGitProbeBudget)
	defer cancel()
	cmd := gitProbe(ctx, "-C", root, "worktree", "list", "--porcelain")
	out, err := cmd.Output()
	if err != nil {
		return
	}
	realRoot := root
	if r, err := platform.Canonical(root); err == nil {
		realRoot = r
	}
	for _, line := range strings.Split(string(out), "\n") {
		wt, ok := strings.CutPrefix(line, "worktree ")
		if !ok {
			continue
		}
		if r, err := platform.Canonical(wt); err == nil {
			wt = r
		}
		if strings.HasPrefix(wt, realRoot+string(filepath.Separator)) {
			report(wt, "the parent of")
		}
	}
}

// gitProbe is a git command that ends with ctx. On Windows git is a launcher,
// and the real git it starts would otherwise outlive the time limit and hold
// the project's directory.
func gitProbe(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	platform.CancelTree(cmd)
	// Also bound pipe teardown if a misbehaving git child retains stdout.
	cmd.WaitDelay = 100 * time.Millisecond
	return cmd
}

// hookGit runs one bounded `git -C dir rev-parse <arg>` and returns its
// trimmed output.
func (a *app) hookGit(dir, arg string) (string, error) {
	ctx, cancel := context.WithTimeout(a.ctx, localGitProbeBudget)
	defer cancel()
	cmd := gitProbe(ctx, "-C", dir, "rev-parse", arg)
	// Untranslated messages, so hookNotGitRepo can recognise git's answer.
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil && ctx.Err() != nil {
		err = fmt.Errorf("git timed out: %w", ctx.Err())
	}
	path := strings.TrimSuffix(strings.TrimSuffix(string(out), "\n"), "\r")
	if runtime.GOOS == "windows" {
		path = filepath.FromSlash(path)
	}
	return path, err
}

// hookNotGitRepo reports whether err is git's own answer that the directory
// is outside every repository. Any other failure (git missing, a timeout, a
// refused repository such as dubious ownership) leaves the answer unknown.
func hookNotGitRepo(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == 128 && bytes.Contains(exit.Stderr, []byte("not a git repository"))
}

// hookGitReason is a one-line description of a failed git probe.
func hookGitReason(err error) string {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if line, _, _ := strings.Cut(strings.TrimSpace(string(exit.Stderr)), "\n"); line != "" {
			return line
		}
	}
	return err.Error()
}

// projectTargetRoot resolves the git top-level at or above dir for a
// project-scoped install target (Codex project hooks, agy workspace hooks).
// Outside every repository it falls back to dir, reporting that on stderr;
// unknown carries a repository-discovery failure that is not git's own
// not-a-repository answer, so the default target's tracking status cannot
// be checked.
func (a *app) projectTargetRoot(dir string) (root string, fallback bool, unknown error) {
	root, gitErr := a.hookGit(dir, "--show-toplevel")
	if gitErr != nil || root == "" {
		if hookNotGitRepo(gitErr) {
			fmt.Fprintf(a.stderr, "not in a git repository; using %s\n", dir)
		} else {
			unknown = gitErr
			if unknown == nil {
				unknown = errors.New("git printed no top-level")
			}
			fmt.Fprintf(a.stderr, "could not determine the git repository (%v); using %s\n", hookGitReason(unknown), dir)
		}
		return dir, true, unknown
	}
	return root, false, nil
}

// checkCodexUntracked allows only git's explicit untracked result. Discovery
// succeeded, so a failed status probe must not share a personal profile.
func (a *app) checkCodexUntracked(root, path string) error {
	return a.checkUntracked(root, ".codex/hooks.json", path, "")
}

// checkUntracked allows only git's explicit untracked result for rel
// (relative to root). Discovery succeeded, so a failed status probe must
// not share a personal profile. advice, when not empty, extends the refusal
// with client-specific guidance. A path git tracks in a different letter
// case is refused as well: git's literal index lookup does not see it, but
// on a case-insensitive filesystem (Windows, macOS default) both spellings
// are one file.
func (a *app) checkUntracked(root, rel, path, advice string) error {
	ctx, cancel := context.WithTimeout(a.ctx, localGitProbeBudget)
	defer cancel()
	cmd := gitProbe(ctx, "-C", root, "ls-files", "--error-unmatch", "--", rel)
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 && ctx.Err() == nil {
		return a.checkUntrackedCaseFolded(root, rel, path, advice)
	}
	return fmt.Errorf("hook install: %s is tracked by git (or its status is unknown); writing it would share your profile with everyone; pass --settings %s to write it anyway%s", path, path, advice)
}

// checkUntrackedCaseFolded refuses rel when git's index holds the same path
// in a different letter case, reporting the tracked spelling: a checkout on
// a case-insensitive filesystem would resolve the installer's target to
// that tracked file.
func (a *app) checkUntrackedCaseFolded(root, rel, path, advice string) error {
	ctx, cancel := context.WithTimeout(a.ctx, localGitProbeBudget)
	defer cancel()
	cmd := gitProbe(ctx, "-C", root, "ls-files", "--", ":(icase)"+rel)
	out, err := cmd.Output()
	if err != nil {
		// Windows reports a context-killed process as exit status 1.
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("git timed out: %w", ctx.Err())
		}
		return fmt.Errorf("hook install: cannot tell whether %s is tracked by git (case-insensitive index probe failed: %s); pass --settings %s to write it anyway", path, hookGitReason(err), path)
	}
	for line := range strings.Lines(string(out)) {
		if tracked := strings.TrimSpace(line); tracked != "" && tracked != rel {
			return fmt.Errorf("hook install: %s is tracked by git as %s: the names differ only in case, and a case-insensitive filesystem (Windows, macOS) makes them one file; writing it would share your profile with everyone; pass --settings %s to write it anyway%s", path, tracked, path, advice)
		}
	}
	return nil
}

// hookMainCheckout returns the main checkout's root when dir is in a
// linked worktree (its git dir differs from the common dir), else "".
func (a *app) hookMainCheckout(dir string) string {
	gitDir, err1 := a.hookGit(dir, "--git-dir")
	common, err2 := a.hookGit(dir, "--git-common-dir")
	if err1 != nil || err2 != nil || gitDir == "" || common == "" {
		return ""
	}
	abs := func(p string) string {
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		if r, err := platform.Canonical(p); err == nil {
			return r
		}
		return filepath.Clean(p)
	}
	gitDir, common = abs(gitDir), abs(common)
	if gitDir == common {
		return ""
	}
	if filepath.Base(common) == ".git" {
		return filepath.Dir(common)
	}
	return common // a bare repository's worktree: name the common dir
}

// otherHookProfiles lists the profiles, other than profile, of handlers
// in exactly the form `hook install` writes. Unparseable settings list
// nothing; the merge reports them.
func otherHookProfiles(settings []byte, profile string) []string {
	root, err := parseJSONNode(settings)
	if err != nil {
		return nil
	}
	var found []string
	hooks := root.member("hooks")
	if hooks == nil || hooks.kind != '{' {
		return nil
	}
	for _, groups := range hooks.vals {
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
				if m != nil && m[2] != profile && !slices.Contains(found, inert(m[2], 64)) {
					found = append(found, inert(m[2], 64))
				}
			}
		}
	}
	slices.Sort(found)
	return found
}

// defaultSettingsRedirect refuses a default target whose file or parent
// directory is a symlink, leaving the link and its target unchanged.
func defaultSettingsRedirect(path, what string) error {
	for _, p := range []string{filepath.Dir(path), path} {
		if err := symlinkSettingsRefused(p, what, path); err != nil {
			return err
		}
	}
	return nil
}

// symlinkSettingsRefused reports that p, part of a default settings target,
// is a symlink; escape is the --settings path that would write through it.
func symlinkSettingsRefused(p, what, escape string) error {
	reparse, err := platform.IsReparse(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !reparse {
		return nil
	}
	resolved := p
	if r, err := platform.Canonical(p); err == nil {
		resolved = r
	} else if l, err := os.Readlink(p); err == nil {
		resolved = l
	}
	return fmt.Errorf("hook install: %s is a symlink to %s; the default target is only %s, so rerun with --settings %s to write through it", p, resolved, what, escape)
}

// hookBeforeReplace lets a test change the file just before it is replaced.
var hookBeforeReplace func()

// replaceSettings is platform.ReplaceIf; tests replace it.
var replaceSettings = platform.ReplaceIf

// Settings have different permissions from secret config and shown-state,
// so do not use writeFileAtomic (which always writes 0600) here. The check is
// platform.ReplaceIf's: the client and editors write these files too.
func writeHookSettings(path string, body []byte, mode os.FileMode, check func() error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	f, err := createHookTemporary(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	// Before the content, which not everyone who can read dir may see.
	if err := copyHookAccess(path, f.Name()); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(body); err != nil {
		_ = f.Close()
		return err
	}
	if err := errors.Join(f.Chmod(mode), f.Sync()); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if hookBeforeReplace != nil {
		hookBeforeReplace()
	}
	return replaceSettings(f.Name(), path, platform.BusyLimit, check)
}

// readHookSettings returns the content of target, nil when it is missing, and the
// mode for its replacement.
func readHookSettings(target string) ([]byte, os.FileMode, error) {
	raw, err := platform.ReadFile(target)
	if errors.Is(err, os.ErrNotExist) {
		if runtime.GOOS == "windows" {
			return nil, 0666, nil
		}
		return nil, 0644, nil
	}
	if err != nil {
		return nil, 0, err
	}
	info, err := os.Stat(target)
	if err != nil {
		return nil, 0, err
	}
	return raw, info.Mode().Perm(), nil
}

// updateHookSettings merges into the settings file at path and holds its lock from
// before the read until after the write. Only vecnet knows that lock: a change that
// another program saves meanwhile is merged too, but only once.
func (a *app) updateHookSettings(path string, merge func(existing []byte) ([]byte, bool, error)) (bool, error) {
	target, err := hookTarget(path)
	if err != nil {
		return false, err
	}
	unlock, err := a.lockHookTarget(target)
	if err != nil {
		return false, err
	}
	defer unlock()
	for again := false; ; again = true {
		existing, mode, err := readHookSettings(target)
		if err != nil {
			return false, err
		}
		merged, changed, err := merge(existing)
		if err != nil || !changed {
			return false, err
		}
		err = writeHookSettings(target, merged, mode, unchangedSettings(target, path, existing))
		if again || !errors.Is(err, errSettingsEdited) {
			return err == nil, err
		}
	}
}

var errSettingsEdited = errors.New("another program changed the file meanwhile")

// unchangedSettings refuses to replace target, given as path, once it is not
// what was read any more; existing is nil when it was missing.
func unchangedSettings(target, path string, existing []byte) func() error {
	return platform.Unchanged(target, existing, existing != nil,
		fmt.Errorf("hook install: %w, so %s was left as it is; run the command again", errSettingsEdited, path))
}

// Objects retain source-ordered raw keys; scalars retain their original
// spelling. At the root raw also retains the source's trailing LF policy.
type jsonNode struct {
	kind byte // '{', '[' or 's'
	keys [][]byte
	vals []*jsonNode
	raw  []byte
}

func parseJSONNode(src []byte) (*jsonNode, error) {
	dec := json.NewDecoder(bytes.NewReader(src))
	dec.UseNumber()
	var read func() (*jsonNode, error)
	token := func() (json.Token, []byte, error) {
		start := dec.InputOffset()
		value, err := dec.Token()
		if err != nil {
			return nil, nil, err
		}
		return value, bytes.Trim(src[start:dec.InputOffset()], " \t\r\n,:"), nil
	}
	read = func() (*jsonNode, error) {
		value, raw, err := token()
		if err != nil {
			return nil, err
		}
		delim, container := value.(json.Delim)
		if !container {
			return &jsonNode{kind: 's', raw: raw}, nil
		}
		if delim != '{' && delim != '[' {
			return nil, fmt.Errorf("unexpected JSON delimiter %q", delim)
		}
		n := &jsonNode{kind: byte(delim)}
		// Compare decoded keys so escaped-equivalent spellings cannot hide
		// the effective value from member lookup or downstream consumers.
		seen := make(map[string]struct{})
		for dec.More() {
			if delim == '{' {
				key, raw, err := token()
				if err != nil {
					return nil, err
				}
				name, ok := key.(string)
				if !ok {
					return nil, errors.New("JSON object key is not a string")
				}
				if _, duplicate := seen[name]; duplicate {
					return nil, fmt.Errorf("duplicate JSON object key %q", name)
				}
				seen[name] = struct{}{}
				n.keys = append(n.keys, raw)
			}
			child, err := read()
			if err != nil {
				return nil, err
			}
			n.vals = append(n.vals, child)
		}
		closing, _, err := token()
		if err != nil {
			return nil, err
		}
		want := json.Delim('}')
		if delim == '[' {
			want = ']'
		}
		if closing != want {
			return nil, errors.New("mismatched JSON delimiter")
		}
		return n, nil
	}
	n, err := read()
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err != nil {
			return nil, err
		}
		return nil, errors.New("trailing JSON data")
	}
	n.raw = src
	return n, nil
}

func detectIndent(src []byte) string {
	for _, line := range bytes.Split(src, []byte("\n")) {
		count := 0
		for count < len(line) && line[count] == ' ' {
			count++
		}
		if count == 0 && len(line) > 0 && line[0] == '\t' {
			return "\t"
		}
		if count > 0 && count < len(line) {
			return string(line[:count])
		}
	}
	return "  "
}

func (n *jsonNode) encode(indent string) []byte {
	var out bytes.Buffer
	var write func(*jsonNode, int)
	write = func(node *jsonNode, depth int) {
		if node.kind == 's' {
			out.Write(bytes.TrimSpace(node.raw))
			return
		}
		out.WriteByte(node.kind)
		for i, value := range node.vals {
			if i > 0 {
				out.WriteByte(',')
			}
			out.WriteByte('\n')
			out.WriteString(strings.Repeat(indent, depth+1))
			if node.kind == '{' {
				out.Write(node.keys[i])
				out.WriteString(": ")
			}
			write(value, depth+1)
		}
		if len(node.vals) > 0 {
			out.WriteByte('\n')
			out.WriteString(strings.Repeat(indent, depth))
		}
		if node.kind == '{' {
			out.WriteByte('}')
		} else {
			out.WriteByte(']')
		}
	}
	write(n, 0)
	if bytes.HasSuffix(n.raw, []byte("\n")) {
		out.WriteByte('\n')
	}
	return out.Bytes()
}

func (n *jsonNode) member(name string) *jsonNode {
	if n == nil || n.kind != '{' {
		return nil
	}
	for i, raw := range n.keys {
		var key string
		if json.Unmarshal(raw, &key) == nil && key == name {
			return n.vals[i]
		}
	}
	return nil
}
func (n *jsonNode) appendMember(name string, value *jsonNode) {
	key, _ := json.Marshal(name)
	n.keys = append(n.keys, key)
	n.vals = append(n.vals, value)
}
func (n *jsonNode) scalarString() string {
	if n == nil || n.kind != 's' {
		return ""
	}
	var value string
	_ = json.Unmarshal(n.raw, &value)
	return value
}

// oursHook reports whether handler is one vecnet hook install wrote for
// this profile and event: the exact hookCommand form, with no shell parsing.
// Any other spelling, even one a shell would run identically, is foreign
// and preserved. The binary may be any vecnet, so installations survive a
// changed path, or a renamed binary at the --bin being installed.
func oursHook(handler *jsonNode, bin, profile, event string) bool {
	if handler.member("type").scalarString() != "command" {
		return false
	}
	m := matchOwnedHook(handler.member("command").scalarString())
	if m == nil || m[2] != profile || m[3] != event {
		return false
	}
	word := hookOwnedBinary(m)
	// Quoting must be exactly hookCommand's: 'vecnet' is not its spelling.
	if hookShellWord(word) != m[1] && codexHookWord(word) != m[1] {
		return false
	}
	base := filepath.Base(word)
	return base == "vecnet" || base == "vecnet.exe" || hookSameProgram(word, "vecnet") || hookSameProgram(word, bin)
}

// hookSameProgram reports whether two spellings name one program. On Windows only
// the file name counts, without case: vecnet up to 0.3.0 wrote bare names and
// relative paths there, and a renamed vecnet that moved replaces its own handlers.
func hookSameProgram(a, b string) bool {
	name := func(path string) string { return hookProgramName(path[strings.LastIndexAny(path, `/\:`)+1:]) }
	return a == b || hookInstallOS == "windows" && strings.EqualFold(name(a), name(b))
}

func mergeHookSettings(existing []byte, bin, profile string, autoAck bool, mcp string) (out []byte, changed bool, err error) {
	return mergeHooks(existing, bin, profile, autoAck, mcp, claudeHookEvents)
}

func mergeHooks(existing []byte, bin, profile string, autoAck bool, mcp string, events []hookInstallEvent) (out []byte, changed bool, err error) {
	src := existing
	if len(bytes.TrimSpace(src)) == 0 {
		src = []byte("{}")
	}
	root, err := parseJSONNode(src)
	if err != nil {
		return nil, false, fmt.Errorf("hook install: invalid settings JSON: %w", err)
	}
	if root.kind != '{' {
		return nil, false, errors.New("hook install: settings must be an object")
	}
	hooks := root.member("hooks")
	if hooks == nil {
		hooks = &jsonNode{kind: '{'}
		root.appendMember("hooks", hooks)
	}
	if hooks.kind != '{' {
		return nil, false, errors.New("hook install: hooks must be an object")
	}
	for i, event := range hooks.vals {
		if event.kind != '[' {
			var key string
			_ = json.Unmarshal(hooks.keys[i], &key)
			return nil, false, fmt.Errorf("hook install: hooks.%s must be an array", key)
		}
	}
	for _, event := range events {
		groups := hooks.member(event.key)
		if groups == nil {
			groups = &jsonNode{kind: '['}
			hooks.appendMember(event.key, groups)
		}
		// Ordered structs determine every new node's key order.
		raw, err := json.Marshal(hookGroup{Matcher: event.matcher, Hooks: []hookHandler{{Type: "command", Command: hookCommand(bin, profile, event.name, autoAck, mcp), Timeout: 5, AdditionalContextLimit: event.contextLimit}}})
		if err != nil {
			return nil, false, err
		}
		group, err := parseJSONNode(raw)
		if err != nil {
			return nil, false, err
		}
		replacement := group.member("hooks").vals[0]
		replaced := false
		for _, oldGroup := range groups.vals {
			handlers := oldGroup.member("hooks")
			if handlers == nil || handlers.kind != '[' {
				continue
			}
			for i, handler := range handlers.vals {
				if oursHook(handler, bin, profile, event.name) {
					handlers.vals[i] = replacement
					replaced = true
				}
			}
		}
		if !replaced {
			groups.vals = append(groups.vals, group)
		}
	}
	// Even a whitespace-only file keeps its original trailing LF policy.
	root.raw = existing
	out = root.encode(detectIndent(existing))
	return out, !bytes.Equal(out, existing), nil
}

// Codex shared project hooks contain no recipient. Only exactly known legacy
// handlers are migrated; custom matchers, options and shell commands survive.
func mergeCodexHooks(existing []byte, bin string) ([]byte, bool, error) {
	src := existing
	if len(bytes.TrimSpace(src)) == 0 {
		src = []byte("{}")
	}
	root, err := parseJSONNode(src)
	if err != nil {
		return nil, false, fmt.Errorf("hook install: invalid settings JSON: %w", err)
	}
	if root.kind != '{' {
		return nil, false, errors.New("hook install: settings must be an object")
	}
	hooks := root.member("hooks")
	if hooks == nil {
		hooks = &jsonNode{kind: '{'}
		root.appendMember("hooks", hooks)
	}
	if hooks.kind != '{' {
		return nil, false, errors.New("hook install: hooks must be an object")
	}
	for i, event := range hooks.vals {
		if event.kind != '[' {
			return nil, false, fmt.Errorf("hook install: hooks.%s must be an array", hooks.keys[i])
		}
	}
	for _, event := range codexHookEvents {
		groups := hooks.member(event.key)
		if groups == nil {
			groups = &jsonNode{kind: '['}
			hooks.appendMember(event.key, groups)
		}
		kept := make([]*jsonNode, 0, len(groups.vals)+1)
		for _, group := range groups.vals {
			handlers := group.member("hooks")
			if !codexOwnedGroup(group, event.matcher) || handlers == nil || handlers.kind != '[' {
				kept = append(kept, group)
				continue
			}
			retained := make([]*jsonNode, 0, len(handlers.vals))
			removed := false
			for _, handler := range handlers.vals {
				if codexOwnedHandler(handler, bin, event.name) {
					removed = true
				} else {
					retained = append(retained, handler)
				}
			}
			if !removed || len(retained) > 0 {
				handlers.vals = retained
				kept = append(kept, group)
			}
		}
		raw, _ := json.Marshal(hookGroup{Matcher: event.matcher, Hooks: []hookHandler{{Type: "command", Command: codexHookWord(bin) + " hook --client codex --event " + event.name, Timeout: 5, AdditionalContextLimit: event.contextLimit}}})
		group, err := parseJSONNode(raw)
		if err != nil {
			return nil, false, err
		}
		groups.vals = append(kept, group)
	}
	root.raw = existing
	out := root.encode(detectIndent(existing))
	return out, !bytes.Equal(existing, out), nil
}

func codexOwnedGroup(group *jsonNode, matcher string) bool {
	if group == nil || group.kind != '{' || group.member("matcher").scalarString() != matcher {
		return false
	}
	// A non-string matcher is never one the installer wrote.
	if m := group.member("matcher"); m != nil {
		var value string
		if json.Unmarshal(m.raw, &value) != nil {
			return false
		}
	}
	for _, key := range group.keys {
		var name string
		_ = json.Unmarshal(key, &name)
		if name != "hooks" && name != "matcher" {
			return false
		}
	}
	return true
}

func codexOwnedHandler(handler *jsonNode, bin, event string) bool {
	if handler == nil || handler.kind != '{' || handler.member("type").scalarString() != "command" {
		return false
	}
	for _, key := range handler.keys {
		var name string
		_ = json.Unmarshal(key, &name)
		switch name {
		case "type", "command", "timeout", "additionalContextLimit":
		default:
			return false
		}
	}
	timeout := handler.member("timeout")
	if timeout == nil || string(timeout.raw) != "5" {
		return false
	}
	if limit := handler.member("additionalContextLimit"); limit != nil && string(limit.raw) != fmt.Sprint(hookCodexContextLimit) {
		return false
	}
	command := handler.member("command").scalarString()
	// Reuse exact command and binary recognition for generic commands too.
	if strings.Contains(command, " hook --client codex --event ") {
		command = strings.Replace(command, " hook --client codex --event ", " hook --profile generic --event ", 1)
		raw, _ := json.Marshal(hookHandler{Type: "command", Command: command})
		candidate, _ := parseJSONNode(raw)
		return command == codexHookWord(bin)+" hook --profile generic --event "+event || (oursHook(candidate, bin, "generic", event) && !strings.Contains(command, " --auto-ack") && !strings.Contains(command, " --mcp"))
	}
	m := matchOwnedHook(command)
	if m == nil || !hookInstallProfile.MatchString(m[2]) || m[3] != event {
		return false
	}
	// Old --mcp is owned only when it names that handler's profile.
	if m[5] != "" && m[5] != " --mcp "+mcpServerName(m[2], "") {
		return false
	}
	return oursHook(handler, bin, m[2], event)
}

type codexHookBackup struct {
	Version     int    `json:"version"`
	Target      string `json:"target"`
	Existed     bool   `json:"existed"`
	Mode        uint32 `json:"mode"`
	Before      []byte `json:"before"`
	AfterSHA256 string `json:"after_sha256"`
}

func hookDigest(raw []byte) string { return fmt.Sprintf("%x", sha256.Sum256(raw)) }

// The backup carries the exact preimage and the expected postimage hash. A
// rollback never overwrites changes made since installation, including modes.
func (a *app) installCodexHooks(path, bin string, o opts) error {
	err := a.installCodexHooksExpected(path, bin, o, "", func() error {
		if a.localEnrollmentRetry && a.codexHooksRolledBack(path) {
			return errHooksRolledBack
		}
		if a.localEnrollmentRetry && a.enrollmentKeepsHooks(path, bin) {
			return errHooksKept
		}
		return nil
	})
	if err == errHooksKept {
		fmt.Fprintf(a.stderr, "unchanged %s\n", path)
		return nil
	}
	if err == errHooksRolledBack {
		fmt.Fprintln(a.stderr, rolledBackHooks(path))
		return nil
	}
	if err == nil && o.has("write") && !o.has("rollback") {
		if target, e := hookTarget(path); e == nil {
			if n := oldCodexHookBackups(target); n > 0 {
				a.warn("an earlier version left %d backup(s) beside %s; each can hold a copy of the hooks file and any secret in it. Delete %s.vecnet-backup-* once you no longer need them for --rollback", n, target, target)
			}
		}
	}
	return err
}

var errHooksKept = errors.New("hooks belong to a build that this one may not replace unasked")

// An unattended repair carries the inspected preimage through lock acquisition.
// check, if not nil, runs under the lock and stops the installation with its
// error: an installer records its hooks before it releases the lock. Without a
// program to install it runs without the lock, and nothing is written.
func (a *app) installCodexHooksExpected(path, bin string, o opts, expected string, check func() error) error {
	target, err := hookTarget(path)
	if err != nil {
		return err
	}
	if !o.has("rollback") { // which restores a file and names no program
		program, err := a.hookBin(bin, path, expected != "" || a.localEnrollmentRetry) // not target, which has lost the links
		if err != nil {
			// Hooks that are left alone need no program either.
			if check != nil {
				if left := check(); left != nil {
					return left
				}
			}
			return err
		}
		bin = program
	}
	if o.has("write") {
		unlock, err := a.lockCodexTarget(target)
		if err != nil {
			return err
		}
		defer unlock()
		if expected != "" && a.codexHooksRolledBack(target) {
			return errHooksRolledBack
		}
	}
	// An unattended repair owns registry publication through its inspected
	// preimage CAS; explicit installation/adoption registers immediately.
	installed := func() {
		if expected != "" {
			return
		}
		if !a.localEnrollmentRetry {
			a.clearCodexHookRollback(target)
		}
		a.recordLocalCodexHooks(target)
	}
	if check != nil {
		if err := check(); err != nil {
			return err
		}
	}
	before, mode, err := readHookSettings(target)
	if err != nil {
		return err
	}
	existed := before != nil
	if expected != "" && (!existed || hookDigest(before) != expected) {
		return errors.New("hook repair deferred: settings changed before migration acquired its lock")
	}
	var after []byte
	remove := false
	if o.has("rollback") {
		raw, e := os.ReadFile(o.str("rollback"))
		if e != nil {
			return e
		}
		backup, e := parseCodexHookBackup(raw)
		if e != nil {
			return e
		}
		if backup.Target != target {
			return fmt.Errorf("this hook backup is of %s, not of %s", backup.Target, target)
		}
		if !existed || hookDigest(before) != backup.AfterSHA256 || uint32(mode) != backup.Mode {
			return errors.New("hook rollback refused: settings drift since migration")
		}
		after = backup.Before
		remove = !backup.Existed
	} else {
		if custom := customCodexHookCount(before, bin); custom > 0 {
			fmt.Fprintf(a.stderr, "codex: preserved %d custom vecnet-like handler(s); inspect their commands and trust explicitly before use\n", custom)
		}
		var changed bool
		after, changed, err = mergeCodexHooks(before, bin)
		if err != nil {
			return err
		}
		if !changed {
			fmt.Fprintf(a.stderr, "unchanged %s\n", path)
			if o.has("write") {
				a.pruneCodexHookBackups(target) // an interrupted installation did not get there
				installed()
			}
			return nil
		}
	}
	if !o.has("write") {
		if err := printHookDiff(a.stdout, path, before, after); err != nil {
			return err
		}
		fmt.Fprintf(a.stderr, "would update %s; rerun with --write\n", path)
		return nil
	}
	// Recheck after preparing the new content; other installer processes are
	// serialized by the lock, and pre-existing external edits are refused.
	drift := errors.New("hook migration refused: settings drift while preparing update")
	current, e := platform.ReadFile(target)
	if (e == nil) != existed || (e != nil && !errors.Is(e, os.ErrNotExist)) || !bytes.Equal(current, before) {
		return drift
	}
	saved, undo := "", func() {}
	if o.has("rollback") {
		if undo, e = a.markCodexHookRollback(target); e != nil {
			return fmt.Errorf("hook install: %s was not restored, because the rollback could not be recorded and repair would undo it: %w", path, e)
		}
	} else {
		saved, e = a.saveCodexHookBackup(codexHookBackup{Version: 1, Target: target, Existed: existed, Mode: uint32(mode), Before: before, AfterSHA256: hookDigest(after)})
		if e != nil {
			return fmt.Errorf("hook install: %s was not changed, because no backup of it could be saved: %w", path, e)
		}
		undo = func() { _ = os.Remove(saved) }
	}
	if remove {
		err = os.Remove(target)
	} else {
		err = writeHookSettings(target, after, mode, platform.Unchanged(target, before, existed, drift))
	}
	if err != nil {
		undo()
		return err
	}
	if o.has("rollback") {
		fmt.Fprintf(a.stderr, "restored %s\n%s\n", path, rolledBackHooks(target))
		if err := a.dropLocalHooks([]string{target}); err != nil {
			a.warn("the local inventory still lists %s until the next `vecnet repair`: %v", target, err)
		}
	} else {
		a.pruneCodexHookBackups(target)
		file, fileNote := pathWord(path, "FILE")
		backup, backupNote := pathWord(saved, "BACKUP")
		fmt.Fprintf(a.stderr, "backup %s; rollback: vecnet hook install --client codex --settings %s --rollback %s --write%s%s\n", saved, file, backup, fileNote, backupNote)
		fmt.Fprintf(a.stderr, "wrote %s (SessionStart, UserPromptSubmit, PostToolUse)\n", path)
		installed()
	}
	return nil
}

// Full-file unified diff avoids invoking a shell or exposing hooks in a temp
// file. Original scalar spellings remain visible in the review.
func printHookDiff(w io.Writer, path string, before, after []byte) error {
	lines := func(b []byte) []string {
		if len(b) == 0 {
			return nil
		}
		return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	}
	old, newLines := lines(before), lines(after)
	var out strings.Builder
	oldStart, newStart := 1, 1
	if len(old) == 0 {
		oldStart = 0
	}
	if len(newLines) == 0 {
		newStart = 0
	}
	fmt.Fprintf(&out, "--- %s\n+++ %s\n@@ -%d,%d +%d,%d @@\n", path, path, oldStart, len(old), newStart, len(newLines))
	for _, s := range old {
		fmt.Fprintf(&out, "-%s\n", s)
	}
	if len(before) > 0 && before[len(before)-1] != '\n' {
		out.WriteString("\\ No newline at end of file\n")
	}
	for _, s := range newLines {
		fmt.Fprintf(&out, "+%s\n", s)
	}
	if len(after) > 0 && after[len(after)-1] != '\n' {
		out.WriteString("\\ No newline at end of file\n")
	}
	_, err := io.WriteString(w, out.String())
	return err
}

func customCodexHookCount(raw []byte, bin string) int {
	root, err := parseJSONNode(raw)
	if err != nil {
		return 0
	}
	hooks := root.member("hooks")
	if hooks == nil || hooks.kind != '{' {
		return 0
	}
	count := 0
	for i, groups := range hooks.vals {
		var key string
		_ = json.Unmarshal(hooks.keys[i], &key)
		for _, group := range groups.vals {
			handlers := group.member("hooks")
			if handlers == nil || handlers.kind != '[' {
				continue
			}
			for _, handler := range handlers.vals {
				command := handler.member("command").scalarString()
				if !strings.Contains(command, "vecnet") || !strings.Contains(command, " hook") {
					continue
				}
				owned := false
				for _, event := range codexHookEvents {
					if event.key == key && codexOwnedGroup(group, event.matcher) && codexOwnedHandler(handler, bin, event.name) {
						owned = true
						break
					}
				}
				if !owned {
					count++
				}
			}
		}
	}
	return count
}

// Windows npm shims are shell programs, not executables. Resolve the known
// Claude package entry and run Node directly, preserving argv without cmd.exe
// interpolation. Native claude.exe and Unix entrypoints keep their own argv.
func hookMCPInvocation(claude string, args []string) (string, []string, error) {
	if runtime.GOOS != "windows" || !strings.EqualFold(filepath.Ext(claude), ".cmd") {
		return claude, args, nil
	}
	entry := filepath.Join(filepath.Dir(claude), "node_modules", "@anthropic-ai", "claude-code", "cli.js")
	if st, e := os.Stat(entry); e != nil || !st.Mode().IsRegular() {
		return "", nil, errors.New("Claude npm shim has no package entry; install native Claude or run the printed registration manually")
	}
	node := filepath.Join(filepath.Dir(claude), "node.exe")
	if st, e := os.Stat(node); e != nil || !st.Mode().IsRegular() {
		var err error
		node, err = exec.LookPath("node.exe")
		if err != nil {
			return "", nil, err
		}
	}
	return node, append([]string{entry}, args...), nil
}
