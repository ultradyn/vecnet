package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/XertroV/vecnet/internal/buildinfo"
	"github.com/XertroV/vecnet/internal/localruntime"
	"github.com/XertroV/vecnet/internal/platform"
	"github.com/XertroV/vecnet/internal/selfupdate"
)

var localVersionMu sync.Mutex
var localVersion string // empty until it is known

// localSoftwareVersion names a development build by its digest too, so that two
// of them differ.
func localSoftwareVersion() string {
	localVersionMu.Lock()
	defer localVersionMu.Unlock()
	if localVersion != "" {
		return localVersion
	}
	version := buildinfo.Current().Version
	if version == "dev" {
		digest, read := localExecutableDigest()
		if digest != "" {
			version += "+" + digest[:16]
		}
		if !read {
			return version // for this startup only
		}
	}
	localVersion = version
	return version
}
func localMaintenanceCommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	// Opt in project/network work. Local inspection, delivery children and
	// unknown commands must not start saved setup or change installation state.
	case "enrol", "enroll", "notice", "blob", "send", "reply", "react", "inbox", "ack", "threads", "thread", "peers", "groups", "presence", "avatar", "receipt", "principal", "peer", "agent", "invite", "route", "source", "subscriptions", "team", "dead-letters", "notify", "tui":
		return true
	case "prefs":
		if len(args) < 2 || args[1] != "set" {
			return false
		}
		o, err := parseFlags("prefs set", args[2:], map[string]flagKind{
			"reset": boolFlag, "preview": boolFlag, "apply-existing": boolFlag, "confirm-risk": multiFlag,
		})
		return err == nil && !o.has("preview")
	}
	return false
}

// localExecutable is os.Executable outside tests of where the CLI runs from.
var localExecutable = os.Executable

func localBinary() string {
	exe, err := localExecutable()
	if err != nil {
		return "vecnet"
	}
	bin, _ := defaultBin(exe)
	return bin
}

// localTemporary says why the running executable will disappear, or is empty.
// Hooks must not be pointed at such a copy by a repair.
func localTemporary() string {
	exe, err := localExecutable()
	if err != nil {
		return ""
	}
	_, warning := defaultBin(exe)
	why, _, _ := strings.Cut(warning, ";")
	return why
}
func (a *app) localStartup(args []string) {
	if !localMaintenanceCommand(args) || a.getenv("VECNET_LOCAL_MAINTENANCE") == "0" {
		return
	}
	defer a.useLocalDigestCache()()
	version := localSoftwareVersion()
	worker := *a
	ctx, cancel := context.WithTimeout(a.ctx, 200*time.Millisecond)
	defer cancel()
	worker.ctx = ctx
	p, err := worker.observeLocalProject(version, time.Now())
	if err != nil {
		var unsafe *localUnsafeStateError
		if errors.As(err, &unsafe) {
			a.warnUnsafeLocalState(unsafe)
		}
		return
	}
	// Inventory is not an instruction to install. Adopt only recognized existing
	// vecnet handlers in the current project and the active user layer.
	for _, path := range []string{filepath.Join(p.Root, ".codex/hooks.json"), a.userCodexHooks()} {
		known := false
		for _, artifact := range p.Artifacts {
			if artifact.Path == path {
				known = true
				break
			}
		}
		if known {
			continue
		}
		// Hooks that another copy keeps up to date are that copy's to register.
		if raw, err := readLocalHooks(path); err == nil && hasOwnedCodexHooks(raw, localBinary()) && !codexHooksOfOtherCopy(raw, localBinary()) && !a.codexHooksRolledBack(path) {
			// Adoption belongs to the identity just observed. Rediscovering it
			// runs Git twice inside the bounded foreground startup budget.
			_ = worker.registerLocalArtifactForProject(p.Root, path, "codex-hooks", "legacy", time.Now())
		}
	}
	// Only whether this is the build of the last report takes the digest of the
	// executable. That can stop a repair but never cause one, so it comes last.
	last, _ := worker.lastLocalRepair()
	if localVersionRefused(platform.Home(a.getenv), last) {
		return
	}
	projects, err := worker.localProjects()
	if err != nil {
		return
	}
	temporary := localTemporary() != ""
	attempts := []localRepairAttempt{{last.Version, last.BinarySHA256, last.AttemptedAt}}
	if temporary && last.Temporary != nil {
		attempts = append(attempts, *last.Temporary)
	}
	attempts = slices.DeleteFunc(attempts, func(attempt localRepairAttempt) bool {
		age := time.Since(attempt.AttemptedAt)
		return age < 0 || age > 10*time.Minute
	})
	// A fresh attempt by a build that cannot be ordered against this one is
	// not taken over at once: two such copies would keep replacing it.
	checked := slices.ContainsFunc(attempts, func(attempt localRepairAttempt) bool { return !selfupdate.Newer(version, attempt.Version) })
	pending, managed := false, false
	var outdated time.Time // the last installation by another version
	files := localHookFiles(projects)
	for _, p := range projects {
		for _, art := range p.Artifacts {
			if !localArtifactReplaceable(files, art) || temporary && art.Kind == "codex-hooks" {
				continue
			}
			managed = true
			if art.Version != version && art.InstalledAt.After(outdated) {
				outdated = art.InstalledAt
			}
		}
	}
	records, _ := worker.localEnrollments()
	for _, r := range records {
		if !temporary && localEnrollmentRetryable(r.State) {
			pending = true
		}
	}
	claudeRecords, _ := worker.claudeEnrollments()
	for _, r := range claudeRecords {
		if claudeEnrollmentRetryable(r.State) {
			pending = true
		}
	}
	// A new executable must refresh the service's private copy as well. It is
	// safe to start repair without an owner; it cannot create one absent pending
	// enrollment intent.
	if localRuntimePresent(platform.Home(a.getenv)) || localLauncherPresent(platform.Home(a.getenv)) {
		managed = true
	}
	// The foreground reads bounded local metadata only. Complete file integrity
	// checks run in repair; a periodic durable checkpoint catches same-version drift.
	// A spent budget makes that check due, but only where there is something to check.
	if managed && (!checked || ctx.Err() != nil) {
		pending = true
	}
	if !pending && !outdated.IsZero() {
		// This copy's last attempt covers all that was installed before it, even if
		// it failed: a lasting failure waits for the periodic check.
		var attempted time.Time
		for _, attempt := range attempts {
			if attempt.Version == version && !localOtherBinary(attempt.BinarySHA256) {
				attempted = attempt.AttemptedAt
			}
		}
		pending = !outdated.Before(attempted)
	}
	if pending && !localOtherBuildReported(last) {
		a.scheduleLocalRepair()
	}
}

func (a *app) userCodexHooks() string {
	dir := a.getenv("CODEX_HOME")
	if dir == "" {
		dir = filepath.Join(platform.Home(a.getenv), ".codex")
	}
	return filepath.Join(dir, "hooks.json")
}

// registerUnrecordedHooks registers vecnet hooks of the current project and the
// user level that no project records, for an explicit repair to move. Ordinary use
// leaves them to the copy that they call, as long as that exists.
func (a *app) registerUnrecordedHooks() error {
	projects, err := a.localProjects()
	if err != nil {
		return err
	}
	unrecorded := func(path string) bool {
		canonical, err := platform.Canonical(path)
		return err == nil && hasLocalHooks(path) && !a.codexHooksRolledBack(canonical) && !slices.ContainsFunc(projects, func(p localProject) bool {
			return slices.ContainsFunc(p.Artifacts, func(art localArtifact) bool { return art.Path == canonical })
		})
	}
	var paths []string
	if user := a.userCodexHooks(); unrecorded(user) {
		paths = append(paths, user)
	}
	project, projectErr := a.localProjectIdentity()
	if projectErr == nil {
		if path := filepath.Join(project.Root, ".codex/hooks.json"); unrecorded(path) {
			paths = append(paths, path)
		}
	}
	if len(paths) == 0 {
		return nil
	}
	if projectErr == nil {
		project, projectErr = a.observeLocalProject(localSoftwareVersion(), time.Now())
	}
	var failures []error
	for _, path := range paths {
		err := projectErr
		if err == nil {
			err = a.registerLocalArtifactForProject(project.Root, path, "codex-hooks", "legacy", time.Now())
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: hooks could not be registered: %w", path, err))
		}
	}
	return errors.Join(failures...)
}

// warnUnsafeLocalState says at most once a day per path that maintenance is
// off. Without a stamp to remember that by, it stays quiet.
func (a *app) warnUnsafeLocalState(unsafe *localUnsafeStateError) {
	dir, err := cacheDir(a.getenv)
	if err != nil {
		return
	}
	stamp := filepath.Join(dir, "maintenance-warning-"+hookDigest([]byte(unsafe.path))[:16])
	if raw, err := os.ReadFile(stamp); err == nil {
		if warned, err := time.Parse(time.RFC3339Nano, string(raw)); err == nil && time.Since(warned) >= 0 && time.Since(warned) < 24*time.Hour {
			return
		}
	}
	if writeFileAtomic(stamp, []byte(time.Now().UTC().Format(time.RFC3339Nano))) != nil {
		return
	}
	a.warn("automatic maintenance is off: %v", unsafe)
}
func (a *app) scheduleLocalRepair() {
	exe, err := os.Executable()
	if err != nil || ((strings.HasSuffix(exe, ".test") || strings.HasSuffix(exe, ".test.exe")) && a.localRepairStart == nil) {
		return
	}
	ctx, cancel := context.WithTimeout(a.ctx, localScheduleBudget())
	defer cancel()
	unlock, err := a.lockLocalState(ctx, "schedule")
	if err != nil {
		return
	}
	defer unlock()
	if raw, err := a.readLocalState("repair-requested.json"); err == nil {
		var marker struct {
			RequestedAt time.Time `json:"requested_at"`
		}
		if json.Unmarshal(raw, &marker) == nil && time.Since(marker.RequestedAt) >= 0 && time.Since(marker.RequestedAt) < 30*time.Second {
			return
		}
	}
	cmd := exec.Command(exe, "repair", "--background")
	// Repair works from absolute paths and outlives this command. On Windows the
	// caller could not delete its own directory while the child ran there.
	cmd.Dir = string(filepath.Separator)
	for _, k := range []string{"HOME", "USERPROFILE", "SystemRoot", "LOCALAPPDATA", "APPDATA", "TEMP", "TMP", "TMPDIR", "PATH", "XDG_CONFIG_HOME", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "VECNET_NODE", "CODEX_HOME"} {
		if v := a.getenv(k); v != "" {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	cmd.Env = append(cmd.Env, "VECNET_LOCAL_MAINTENANCE=0")
	platform.Background(cmd)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	start := cmd.Start
	if a.localRepairStart != nil {
		start = func() error { return a.localRepairStart(cmd) }
	}
	// Saved before the start: where it cannot be, as on a full disk, every command
	// would start another repair.
	if a.writeLocalState("repair-requested.json", mustLocalJSON(map[string]any{"requested_at": time.Now().UTC(), "version": localSoftwareVersion()})) != nil {
		return
	}
	if start() != nil {
		if dir, err := a.localRegistryDirectory(false); err == nil {
			_ = os.Remove(filepath.Join(dir.Name(), "repair-requested.json"))
			dir.Close()
		}
		return
	}
	if cmd.Process != nil {
		_ = cmd.Process.Release()
	}
}

// codexHookOwner is one vecnet handler of a Codex hook file.
type codexHookOwner struct {
	binary  string
	current bool // the shared, profile-free format
}

func codexHookOwners(raw []byte, bin string) []codexHookOwner {
	root, err := parseJSONNode(raw)
	if err != nil || root == nil || root.kind != '{' {
		return nil
	}
	hooks := root.member("hooks")
	if hooks == nil || hooks.kind != '{' {
		return nil
	}
	var owners []codexHookOwner
	for _, event := range codexHookEvents {
		groups := hooks.member(event.key)
		if groups == nil || groups.kind != '[' {
			continue
		}
		for _, group := range groups.vals {
			handlers := group.member("hooks")
			if handlers == nil || handlers.kind != '[' || !codexOwnedGroup(group, event.matcher) {
				continue
			}
			for _, handler := range handlers.vals {
				if !codexOwnedHandler(handler, bin, event.name) {
					continue
				}
				command := handler.member("command").scalarString()
				owners = append(owners, codexHookOwner{binary: codexHookBinary(command), current: strings.Contains(command, " hook --client codex --event ")})
			}
		}
	}
	return owners
}

// codexHookBinary is the executable in a command of the form that vecnet installs
// for Codex, and empty for any other command.
func codexHookBinary(command string) string {
	if m := matchOwnedHook(strings.Replace(command, " hook --client codex --event ", " hook --profile generic --event ", 1)); m != nil {
		return hookOwnedBinary(m)
	}
	return ""
}

// codexHooksWork reports that raw's vecnet handlers are up to date and none
// names a missing executable or, on Windows, one with which the project's can run.
func codexHooksWork(raw []byte, bin string) bool {
	owners := codexHookOwners(raw, bin)
	return len(owners) > 0 && !slices.ContainsFunc(owners, func(o codexHookOwner) bool { return !o.current || o.gone() || o.bare() })
}
func hasOwnedCodexHooks(raw []byte, bin string) bool { return len(codexHookOwners(raw, bin)) > 0 }

// gone reports that the handler names an executable that no longer exists.
func (o codexHookOwner) gone() bool {
	if !filepath.IsAbs(o.binary) {
		return false
	}
	st, err := os.Stat(o.binary)
	return err != nil || !st.Mode().IsRegular()
}

// bare reports that Windows can run a program of the project for the handler,
// because it names its own without an absolute path, or no .exe.
func (o codexHookOwner) bare() bool {
	return hookInstallOS == "windows" && (!filepath.IsAbs(o.binary) || !hookExe(o.binary))
}

// codexHooksOfOtherCopy reports that raw's vecnet handlers are up to date and
// all run an existing vecnet other than bin.
func codexHooksOfOtherCopy(raw []byte, bin string) bool {
	owners := codexHookOwners(raw, bin)
	return len(owners) > 0 && !slices.ContainsFunc(owners, func(o codexHookOwner) bool {
		return !o.current || o.binary == bin || !filepath.IsAbs(o.binary) || o.gone() || o.bare()
	})
}

// enrollmentKeepsHooks reports that the hooks at path already work for an
// enrollment and belong to a copy that this one must not replace unasked.
func (a *app) enrollmentKeepsHooks(path, bin string) bool {
	raw, err := readLocalHooks(path)
	if err != nil {
		return false
	}
	if path, err = platform.Canonical(path); err != nil {
		return false
	}
	if localTemporary() != "" && codexHooksWork(raw, bin) {
		return true
	}
	projects, err := a.localProjects()
	if err != nil {
		return false
	}
	file := localHookFiles(projects)[path]
	if file.kept {
		owners := codexHookOwners(raw, bin)
		return len(owners) > 0 && !slices.ContainsFunc(owners, func(o codexHookOwner) bool { return o.gone() || o.bare() })
	}
	return (file.own || !file.older) && codexHooksOfOtherCopy(raw, bin)
}

// localHookFile sums up what all projects record about one hook file. Several
// projects can register the user-level file, and older CLI versions updated only
// the row of the project they ran in, so no single row says whose the hooks are.
type localHookFile struct {
	kept     bool // some project records a build that this CLI may not replace
	own      bool // some project records this CLI's version
	older    bool // some project records an older release
	outdated bool // every project records an older release
	// keeper is the recorded version that stops an automatic repair, or empty.
	keeper string
}

// keeps reports that an automatic repair must leave the file with content raw.
func (f localHookFile) keeps(raw []byte) bool {
	return f.kept || f.own && codexHooksOfOtherCopy(raw, localBinary())
}

func localHookFiles(projects []localProject) map[string]localHookFile {
	rows := map[string][]localArtifact{}
	for _, p := range projects {
		for _, art := range p.Artifacts {
			if art.Kind == "codex-hooks" {
				rows[art.Path] = append(rows[art.Path], art)
			}
		}
	}
	files := map[string]localHookFile{}
	for path, arts := range rows {
		file := localHookFile{outdated: true}
		for _, art := range presentHookRows(path, arts) {
			older := selfupdate.Newer(localSoftwareVersion(), art.Version)
			if !localBuildReplaceable(art.Version) && !file.kept {
				file.kept, file.keeper = true, art.Version
			}
			file.own = file.own || art.Version == localSoftwareVersion()
			file.older = file.older || older
			file.outdated = file.outdated && older
		}
		if file.kept && (file.own || file.older) {
			// Builds that ran from one path wrote the same hooks. Which of them
			// counts does not matter once that path is gone.
			raw, err := readLocalHooks(path)
			owners := codexHookOwners(raw, localBinary())
			file.kept = err != nil || len(owners) == 0 || slices.ContainsFunc(owners, func(o codexHookOwner) bool { return !o.gone() })
		}
		files[path] = file
	}
	return files
}

// presentHookRows drops the rows that describe hooks replaced since, for example
// those of a deleted project, when rows of several versions exist. It needs the
// row of the build that wrote the present content; an adopted row names none.
func presentHookRows(path string, rows []localArtifact) []localArtifact {
	if !slices.ContainsFunc(rows, func(art localArtifact) bool { return art.Version != rows[0].Version }) {
		return rows
	}
	raw, err := readLocalHooks(path)
	if err != nil {
		return rows
	}
	hash := hookDigest(raw)
	if !slices.ContainsFunc(rows, func(art localArtifact) bool { return art.Hash == hash && art.Version != "legacy" }) {
		return rows
	}
	return slices.DeleteFunc(rows, func(art localArtifact) bool { return art.Hash != hash })
}

// localArtifactReplaceable applies localBuildReplaceable to one artifact, with
// files from localHookFiles.
func localArtifactReplaceable(files map[string]localHookFile, art localArtifact) bool {
	if art.Kind == "codex-hooks" {
		return !files[art.Path].kept
	}
	return localBuildReplaceable(art.Version)
}

// localBuildReplaceable reports whether automatic maintenance by this CLI may
// maintain something that a build of this version installed: its own version or
// an older release. Hooks adopted without a known version may belong to the
// installed release, so only a release takes them over.
func localBuildReplaceable(version string) bool {
	running := localSoftwareVersion()
	return version == running || version == "legacy" && selfupdate.ReleaseVersion(running) || selfupdate.Newer(running, version)
}

// localRepairRefused reports that the installed software belongs to a build
// that automatic maintenance by this CLI must leave alone. last is the zero
// report when none is saved.
func localRepairRefused(home string, last localRepairReport) bool {
	return localVersionRefused(home, last) || localOtherBuildReported(last)
}

// localOtherBuildReported reports that last is of another build of this version.
func localOtherBuildReported(last localRepairReport) bool {
	return last.Version == localSoftwareVersion() && localOtherBinary(last.BinarySHA256)
}

// localVersionRefused is the part of localRepairRefused that needs no digest.
func localVersionRefused(home string, last localRepairReport) bool {
	version := localSoftwareVersion()
	if selfupdate.Newer(last.Version, version) {
		return true
	}
	if !localRuntimePresent(home) {
		return false
	}
	return last.Runtime != nil && !localBuildReplaceable(last.Runtime.Version) || localruntime.AutomaticRefused(home, version)
}
func (a *app) lastLocalRepair() (localRepairReport, error) {
	var last localRepairReport
	raw, err := a.readLocalState("repair-status.json")
	if err == nil {
		err = json.Unmarshal(raw, &last)
	}
	if err != nil {
		return localRepairReport{}, err
	}
	return last, nil
}

// reportKeptRuntime records the build that keeps the runtime. Its version and
// digest stop this copy from scheduling the same repair again.
func (a *app) reportKeptRuntime(kept *localruntime.KeptError) error {
	last, _ := a.lastLocalRepair()
	report := localRepairReport{Temporary: last.Temporary, Deferred: last.Deferred, Stopped: a.stoppedStill(last.Stopped), Unasked: a.unaskedStill(last.Unasked), localSetupResult: localSetupResult{State: "ready", Reason: kept.Error()}, Version: kept.Installed.Version, BinarySHA256: kept.Installed.BinarySHA256, AttemptedAt: time.Now().UTC(),
		Runtime: &localRepairRuntime{Version: kept.Installed.Version, Release: kept.Installed.Release, Unit: kept.Installed.Unit}}
	if !kept.Active {
		report.State = "pending"
	}
	if _, err := localruntime.Read(platform.Home(a.getenv)); err != nil && kept.Active {
		report.State, report.Reason = "pending", report.Reason+"; the installed runtime cannot be verified: "+err.Error()
	}
	projects, err := a.localProjects()
	if err != nil {
		return err
	}
	if broken := brokenLocalHooks(projects, map[string]bool{}); broken != nil {
		report.State, report.Reason = "pending", report.Reason+"\n"+broken.Error()
	}
	report.keepEarlier(last)
	return a.writeLocalState("repair-status.json", mustLocalJSON(report))
}

// keepEarlier adds a failure that the last complete attempt found to r, the
// report of an attempt that left registered work alone.
func (r *localRepairReport) keepEarlier(last localRepairReport) {
	earlier := last.localSetupResult
	if last.Earlier != nil {
		earlier = *last.Earlier
	}
	if earlier.State == "" {
		earlier.State = "not_run"
	}
	r.Earlier = &earlier
	if earlier.State == "pending" {
		r.State, r.Reason = "pending", joinLocalReasons(earlier.Reason, r.Reason)
	}
}

// joinLocalReasons appends the lines of more that reason does not have.
func joinLocalReasons(reason, more string) string {
	lines := strings.Split(reason, "\n")
	for _, line := range strings.Split(more, "\n") {
		if !slices.Contains(lines, line) {
			lines = append(lines, line)
		}
	}
	return strings.TrimPrefix(strings.Join(lines, "\n"), "\n")
}

// workForInstalledCopy reports registered work that an automatic pass by a
// temporary copy does not look at.
func (a *app) workForInstalledCopy() bool {
	projects, err := a.localProjects()
	if err != nil {
		return true
	}
	for _, p := range projects {
		if slices.ContainsFunc(p.Artifacts, func(art localArtifact) bool { return art.Kind == "codex-hooks" }) {
			return true
		}
	}
	records, err := a.localEnrollments()
	return err != nil || slices.ContainsFunc(records, func(r localEnrollment) bool { return localEnrollmentRetryable(r.State) })
}

// brokenLocalHooks names the projects whose registered hooks call an executable
// that is gone. It checks each hook file once, and none of those in checked.
func brokenLocalHooks(projects []localProject, checked map[string]bool) error {
	var broken []error
	for _, p := range projects {
		for _, art := range p.Artifacts {
			if art.Kind != "codex-hooks" || checked[art.Path] {
				continue
			}
			checked[art.Path] = true
			raw, err := readLocalHooks(art.Path)
			if err != nil {
				continue
			}
			owners := codexHookOwners(raw, localBinary())
			if i := slices.IndexFunc(owners, codexHookOwner.gone); i >= 0 {
				broken = append(broken, fmt.Errorf("%s: managed hooks call %s, which is missing; run `%s` with the installed CLI", p.Root, owners[i].binary, codexHookInstallCommand(art.Path)))
			}
		}
	}
	return errors.Join(broken...)
}

// codexHookInstallCommand moves the hooks at path to the CLI that runs it, also
// where repair leaves hooks alone.
func codexHookInstallCommand(path string) string {
	return "vecnet hook install --client codex --settings " + hookShellWord(path) + " --write"
}

// dropLocalProjects forgets the given projects unless something was installed
// there meanwhile. The next use of a directory that returns adds it again.
func (a *app) dropLocalProjects(roots []string) error {
	if len(roots) == 0 {
		return nil
	}
	return a.mutateLocalRegistry(false, func(doc *localRegistryDocument) error {
		doc.Projects = slices.DeleteFunc(doc.Projects, func(p localProject) bool {
			return len(p.Artifacts) == 0 && slices.Contains(roots, p.Root)
		})
		return nil
	})
}

// repairRegisteredProjects returns the projects that are missing apart from the
// failures, and does not repeat runtimeErr in those. An automatic pass leaves
// artifacts of a build it may not replace, and their project records, exactly as
// they are, and describes them in kept.
func (a *app) repairRegisteredProjects(runtimeErr error, automatic bool) (deferred []localRepairDeferred, kept []string, err error) {
	projects, err := a.localProjects()
	if err != nil {
		return nil, nil, err
	}
	temporary := localTemporary()
	files := localHookFiles(projects)
	leave := func(art localArtifact) bool {
		return automatic && (!localArtifactReplaceable(files, art) || temporary != "" && art.Kind == "codex-hooks")
	}
	installed := map[string]string{}
	reported := map[string]bool{} // hook files whose failure names the command that fixes them
	down := map[string]error{}    // launchers that this pass has restarted in vain
	noted := map[string]string{}  // first note emitted per launcher in this pass, by art.Path
	named := map[string]bool{}
	keep := func(art localArtifact, version string) {
		if !named[art.Path] {
			named[art.Path] = true
			art.Version = version
			kept = append(kept, keptLocalArtifact(art))
		}
	}
	var failures []error
	var gone []string
	dropped := false
	for _, p := range projects {
		st, e := os.Stat(p.Root)
		missing := errors.Is(e, os.ErrNotExist)
		if len(p.Artifacts) == 0 {
			if missing {
				gone = append(gone, p.Root)
				continue
			}
			// Nothing to repair. Older versions could leave a failure here.
			if p.Status == "" || p.Status == "ready" {
				continue
			}
			if _, err := a.finishLocalProjectRepair(p.Root, nil, "ready", "", nil); err != nil {
				return deferred, kept, err
			}
			continue
		}
		for _, art := range p.Artifacts {
			// Only what an explicit repair would move. A temporary copy leaves all
			// hooks alone, which the report says already.
			switch {
			case !leave(art):
			case art.Kind == "codex-hooks" && temporary == "" && hasLocalHooks(art.Path):
				keep(art, files[art.Path].keeper)
			case art.Kind == "launcher-profile" && !missing:
				keep(art, art.Version)
			}
		}
		const missingProject = "project is missing; restore it, or run `vecnet projects forget` with its path"
		if !slices.ContainsFunc(p.Artifacts, func(art localArtifact) bool { return !leave(art) }) {
			if missing {
				deferred = append(deferred, localRepairDeferred{Root: p.Root, Reason: missingProject})
			}
			continue
		}
		status, why, said := "ready", "", ""
		completed := map[string]localArtifactRepair{}
		if missing {
			status = "deferred"
			why = missingProject
		} else if e != nil || !st.IsDir() {
			status = "deferred"
			why = "project is inaccessible"
		} else if resolved, err := filepath.EvalSymlinks(p.Root); err != nil || resolved != p.Root {
			status = "deferred"
			why = "project path moved or became a symlink; inspect or forget the registered root"
		} else {
			for _, art := range p.Artifacts {
				if a.ctx.Err() != nil {
					return deferred, kept, a.ctx.Err()
				}
				if leave(art) {
					completed[art.Path] = localArtifactRepair{Before: art, After: art}
					continue
				}
				if art.Kind == "launcher-profile" {
					worker := *a
					worker.localProjectRoot = p.Root
					worker.stdout, worker.stderr = io.Discard, io.Discard
					worker.repairNote = func(note string) {
						if prev, ok := noted[art.Path]; ok {
							said = joinLocalReasons(said, prev)
							return
						}
						noted[art.Path] = note
						said = joinLocalReasons(said, note)
						if a.repairStopped != nil {
							a.repairStopped(launcherStoppedNote{Launcher: art.Path, Reason: note})
						}
						if a.repairNote != nil {
							a.repairNote(note)
						}
					}
					done, e := art, down[art.Path]
					if e == nil {
						done, e = worker.repairLauncherArtifactFor(p.Root, art, automatic)
					}
					if notUp := (*launcherDownError)(nil); errors.As(e, &notUp) {
						down[art.Path] = e
					}
					if e == errLauncherLeft {
						dropped = true
						failures = append(failures, a.dropLocalLauncher(p.Root, art))
						continue
					}
					if e != nil && e != errLauncherKept {
						status, why = "pending", e.Error()
						continue
					}
					if e == errLauncherKept {
						keep(art, done.Version)
					}
					completed[art.Path] = localArtifactRepair{Before: art, After: done}
					continue
				}
				if art.Kind != "codex-hooks" {
					status = "deferred"
					why = "unsupported managed artifact kind: " + art.Kind
					continue
				}
				done, e := a.repairLocalHooks(p.Root, art, files[art.Path], automatic)
				if e == errHooksRolledBack {
					// During this pass. The rollback takes the file out of the project
					// too, but perhaps only after this pass has checked what is left there.
					failures = append(failures, a.dropLocalHooks([]string{art.Path}))
					continue
				}
				if e == errHooksKept {
					if temporary == "" && !localBuildReplaceable(done.Version) {
						keep(done, done.Version)
					}
					completed[art.Path] = localArtifactRepair{Before: done, After: done}
					continue
				}
				if e != nil {
					status = "deferred"
					why = e.Error()
					reported[art.Path] = strings.Contains(why, codexHookInstallCommand(art.Path))
					continue
				}
				completed[art.Path] = localArtifactRepair{Before: art, After: done}
				installed[art.Path] = done.Hash
			}
		}
		if status == "ready" && runtimeErr != nil && len(p.Artifacts) > 0 {
			status = "pending"
			why = runtimePending(runtimeErr)
		}
		if status == "ready" {
			why = said
		}
		why, err = a.finishLocalProjectRepair(p.Root, completed, status, why, runtimeErr)
		if err != nil {
			return deferred, kept, err
		}
		if missing {
			deferred = append(deferred, localRepairDeferred{Root: p.Root, Reason: why})
		} else if why != "" && why != said {
			// The caller tells the failure of the runtime, once for all projects.
			if runtimeErr == nil || why != runtimePending(runtimeErr) {
				failures = append(failures, fmt.Errorf("%s: %s", p.Root, why))
			}
			failures = append(failures, a.claimLocalLaunchers(p.Root, completed))
		}
	}
	if dropped {
		// The last project may have gone with it, and then nothing upgrades it.
		if e := a.unregisteredLocalLaunchers(); e != nil && (runtimeErr == nil || !strings.Contains(runtimeErr.Error(), e.Error())) {
			failures = append(failures, e)
		}
	}
	// Hook files outside the projects that registered them, such as the user-level
	// one, outlive those projects.
	for _, orphan := range orphanedLocalHooks(projects) {
		art := orphan.Artifacts[0]
		if file := files[art.Path]; automatic && (temporary != "" || !file.outdated) {
			if temporary == "" && !file.kept && !file.own {
				keep(art, "legacy") // the record that names no version stopped it
			}
			continue
		}
		done, e := a.repairLocalHooks(orphan.Root, art, files[art.Path], automatic)
		if e == nil {
			installed[art.Path] = done.Hash
		} else if e != errHooksKept && e != errHooksRolledBack {
			failures = append(failures, fmt.Errorf("%s: %w", art.Path, e))
			reported[art.Path] = strings.Contains(e.Error(), codexHookInstallCommand(art.Path))
		}
	}
	for path, hash := range installed {
		failures = append(failures, a.claimLocalHooks(path, hash, projects))
	}
	failures = append(failures, brokenLocalHooks(projects, reported))
	return deferred, kept, errors.Join(append(failures, a.dropLocalProjects(gone))...)
}

func runtimePending(err error) string { return "managed runtime upgrade pending: " + err.Error() }

// keptLocalArtifact names an artifact and the build that it belongs to.
func keptLocalArtifact(art localArtifact) string {
	kind, build := "launcher", art.Version
	if art.Kind == "codex-hooks" {
		kind = "hooks"
	}
	switch build {
	case "legacy":
		build = "no recorded version"
	case localSoftwareVersion():
		build = "another build of " + build
	}
	return kind + " " + art.Path + " (" + build + ")"
}

func hasLocalHooks(path string) bool {
	raw, err := readLocalHooks(path)
	return err == nil && hasOwnedCodexHooks(raw, localBinary())
}

// repairLocalHooks moves one registered hook file to this CLI and returns its new
// row. With errHooksKept it left the hooks alone and returns the present row.
func (a *app) repairLocalHooks(root string, art localArtifact, file localHookFile, automatic bool) (localArtifact, error) {
	if a.codexHooksRolledBack(art.Path) {
		return art, errHooksRolledBack
	}
	raw, err := readLocalHooks(art.Path)
	if err != nil {
		return art, errors.New("managed hook file is missing or inaccessible")
	}
	if !hasOwnedCodexHooks(raw, localBinary()) {
		return art, errors.New("managed hooks were customized or removed; review file")
	}
	// Refuse symlink redirection on unattended repair. Explicit installer
	// remains the deliberate adoption path for a user-selected new target.
	if resolved, err := platform.Canonical(art.Path); err != nil || filepath.Clean(resolved) != filepath.Clean(art.Path) {
		return art, errors.New("managed hook path changed or is a symlink")
	}
	if temporary := localTemporary(); temporary != "" {
		if codexHooksWork(raw, localBinary()) {
			return art, errHooksKept
		}
		return art, errors.New("managed hooks are out of date, but the running " + temporary + "; run `vecnet repair` with the installed CLI, or `" + codexHookInstallCommand(art.Path) + "` if this is the installed one")
	}
	if automatic && file.keeps(raw) {
		return art, errHooksKept
	}
	worker := *a
	worker.localProjectRoot = root
	worker.stdout, worker.stderr = io.Discard, io.Discard
	if err := worker.installCodexHooksExpected(art.Path, localBinary(), opts{vals: map[string][]string{"write": {}}}, hookDigest(raw), func() error {
		if !automatic {
			return nil
		}
		// A newer CLI may have installed hooks since this pass began.
		var err error
		art, err = a.hooksInstalledMeanwhile(root, art)
		return err
	}); err != nil {
		return art, err
	}
	after, err := platform.ReadFile(art.Path)
	if err != nil {
		return art, err
	}
	art.Version, art.Hash = localSoftwareVersion(), hookDigest(after)
	return art, nil
}

// orphanedLocalHooks returns the hook files that still have vecnet handlers, or
// cannot be read, and that only missing projects registered. Each comes with one
// of those projects.
func orphanedLocalHooks(projects []localProject) []localProject {
	var missing, orphans []localProject
	seen := map[string]bool{}
	for _, p := range projects {
		if _, err := os.Stat(p.Root); errors.Is(err, os.ErrNotExist) {
			missing = append(missing, p)
			continue
		}
		for _, art := range p.Artifacts {
			seen[art.Path] = true
		}
	}
	for _, p := range missing {
		for _, art := range p.Artifacts {
			if art.Kind != "codex-hooks" || seen[art.Path] {
				continue
			}
			seen[art.Path] = true
			if raw, err := readLocalHooks(art.Path); err == nil && hasOwnedCodexHooks(raw, localBinary()) || err != nil && !errors.Is(err, os.ErrNotExist) {
				orphans = append(orphans, localProject{Root: p.Root, Artifacts: []localArtifact{art}})
			}
		}
	}
	return orphans
}

// hooksInstalledMeanwhile reads the inventory again for one hook file. It returns
// errHooksKept with the project's present row when an automatic pass must leave it.
func (a *app) hooksInstalledMeanwhile(root string, art localArtifact) (localArtifact, error) {
	projects, err := a.localProjects()
	if err != nil {
		return art, err
	}
	raw, err := readLocalHooks(art.Path)
	if err != nil {
		return art, err
	}
	if !localHookFiles(projects)[art.Path].keeps(raw) {
		return art, nil
	}
	for _, p := range projects {
		for _, row := range p.Artifacts {
			if p.Root == root && row.Path == art.Path {
				art = row
			}
		}
	}
	return art, errHooksKept
}

// claimLocalHooks records this CLI in every project's row of the hooks it just
// wrote to path, also for projects that are gone or cannot finish: any other
// version there would misjudge who may replace them. It does nothing once the
// file no longer has that hash. known, if not nil, is the inventory before the
// write: a row that changed since belongs to a later installation of the same
// content, which then keeps every record as it is.
func (a *app) claimLocalHooks(path, hash string, known []localProject) error {
	return a.mutateLocalRegistry(false, func(doc *localRegistryDocument) error {
		if raw, err := readLocalHooks(path); err != nil || hookDigest(raw) != hash {
			return nil
		}
		var stale []*localArtifact
		for _, p := range doc.Projects {
			for i, art := range p.Artifacts {
				if art.Path != path || art.Kind != "codex-hooks" || art.Version == localSoftwareVersion() {
					continue
				}
				if known != nil && !slices.ContainsFunc(known, func(k localProject) bool {
					return k.Root == p.Root && slices.ContainsFunc(k.Artifacts, func(old localArtifact) bool { return sameLocalArtifact(old, art) })
				}) {
					return nil
				}
				stale = append(stale, &p.Artifacts[i])
			}
		}
		for _, art := range stale {
			art.Version, art.Hash = localSoftwareVersion(), hash
		}
		return nil
	})
}

// claimLocalLaunchers records the launchers that were upgraded in a project that
// cannot finish. With the old record no later release would accept them.
func (a *app) claimLocalLaunchers(root string, completed map[string]localArtifactRepair) error {
	upgraded := func(path string) (localArtifactRepair, bool) {
		done, ok := completed[path]
		return done, ok && done.Before.Kind == "launcher-profile" && !sameLocalArtifact(done.Before, done.After)
	}
	found := false
	for path := range completed {
		_, ok := upgraded(path)
		found = found || ok
	}
	if !found {
		return nil
	}
	return a.updateLocalProject(root, func(p *localProject) error {
		for i, art := range p.Artifacts {
			if done, ok := upgraded(art.Path); ok && sameLocalArtifact(done.Before, art) {
				p.Artifacts[i] = done.After
			}
		}
		return nil
	})
}

// localRepairWait is how long repair --background --wait waits for another repair.
const localRepairWait = time.Minute

func (a *app) cmdLocalRepair(args []string) error {
	o, err := parseFlags("repair", args, map[string]flagKind{"background": boolFlag, "status": boolFlag, "wait": boolFlag, "yes": boolFlag})
	if err != nil {
		return err
	}
	if o.has("wait") && !o.has("background") {
		return usageErr("repair: --wait needs --background")
	}
	if len(o.pos) > 0 {
		return usageErr("repair: unexpected arguments")
	}
	if o.has("status") {
		raw, err := a.readLocalState("repair-status.json")
		if errors.Is(err, os.ErrNotExist) {
			raw = mustLocalJSON(localRepairReport{localSetupResult: localSetupResult{State: "not_run"}})
		} else if err != nil {
			return err
		}
		var report localRepairReport
		if _, err := parseJSONNode(raw); err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &report); err != nil {
			return err
		}
		if localRepairRefused(platform.Home(a.getenv), report) {
			fmt.Fprintf(a.stderr, "vecnet: this CLI (%s) is not known to be newer than the installed software, so automatic maintenance leaves that alone; run `vecnet repair` to install this CLI's version\n", localSoftwareVersion())
		}
		// The executable that hooks call can have been deleted since the attempt.
		if projects, err := a.localProjects(); err != nil {
			a.warn("registered hooks were not checked: %v", err)
		} else if broken := brokenLocalHooks(projects, map[string]bool{}); broken != nil {
			if report.State == "ready" {
				report.State = "pending"
			}
			report.Reason = joinLocalReasons(report.Reason, broken.Error())
		}
		if notes := a.hookRollbackNotes(); notes != "" {
			report.Reason = joinLocalReasons(report.Reason, notes)
		}
		report.Stopped = a.stoppedStill(report.Stopped)
		report.Unasked = a.unaskedStill(report.Unasked)
		if a.json {
			return a.emitValue(report)
		}
		a.printLocalRepair(report)
		return nil
	}
	// Background workers never queue behind an in-flight repair, except with
	// --wait: the local hub has to know whether its repair was done. All work has
	// a bounded lifetime; unresolved stages remain durable for subsequent use.
	worker := *a
	if o.has("background") {
		ctx, cancel := context.WithTimeout(a.ctx, 3*time.Minute)
		defer cancel()
		worker.ctx = ctx
	}
	lockCtx := worker.ctx
	var cancelLock context.CancelFunc
	if o.has("background") {
		budget := localScheduleBudget()
		if o.has("wait") {
			budget = localRepairWait
		}
		lockCtx, cancelLock = context.WithTimeout(lockCtx, budget)
		defer cancelLock()
	}
	unlock, err := worker.lockLocalState(lockCtx, "repair")
	if err != nil {
		if o.has("background") && errors.Is(err, context.DeadlineExceeded) {
			if o.has("wait") {
				return &refusedError{msg: "another repair is still running"}
			}
			return nil
		}
		return err
	}
	defer unlock()
	a = &worker
	a.launcherEnds = a.launcherEndsSessions(o.has("yes"))
	var stopped []launcherStoppedNote
	a.repairStopped = func(note launcherStoppedNote) {
		if !slices.ContainsFunc(stopped, func(have launcherStoppedNote) bool { return have.Launcher == note.Launcher }) {
			stopped = append(stopped, note)
		}
	}
	var unasked []launcherUnasked
	a.repairUnasked = func(u launcherUnasked) {
		unasked = append(unasked, u)
		// At once, because this repair can end before its own report.
		last, _ := a.lastLocalRepair()
		if last.State == "" {
			last.State = "not_run"
		}
		last.Unasked = a.unaskedStill(append(last.Unasked, u))
		_ = a.writeLocalState("repair-status.json", mustLocalJSON(last))
	}
	automatic := o.has("background")
	if automatic {
		// An explicit repair, or one by a newer copy, may have run since this
		// one was scheduled.
		if last, _ := a.lastLocalRepair(); localRepairRefused(platform.Home(a.getenv), last) {
			return nil
		}
	}
	// Taken first: what is installed from here on is not covered by this attempt,
	// and an update can replace the executable meanwhile.
	attempted, digest := time.Now().UTC(), localBinarySHA256()
	a.saveLocalDigest()
	var failures []error
	var runtimeErr error
	var manual *localruntime.KeptError
	// A stopped legacy launcher may coexist with an installed standalone runtime.
	// Ensure checks live service conflicts before upgrading the actual managed runtime.
	if localRuntimePresent(platform.Home(a.getenv)) {
		runtimeErr = a.ensureLocalRuntime(a.ctx, automatic)
		var kept *localruntime.KeptError
		if errors.As(runtimeErr, &kept) {
			if kept.Installed.Version != "" {
				return a.reportKeptRuntime(kept)
			}
			// A manually installed unit names no build that hooks, launchers and
			// saved setup could belong to. They go by their own records.
			manual, runtimeErr = kept, nil
			if !kept.Active {
				failures = append(failures, kept)
			}
		}
		if runtimeErr == nil {
			if config, err := configPath(a.getenv); err == nil {
				if _, err := os.Stat(config); err == nil {
					runtimeErr = a.retireEmptyLegacySources()
				}
			}
		}
		if runtimeErr != nil {
			failures = append(failures, runtimeErr)
		}
	} else if localLegacyLauncherPresent(platform.Home(a.getenv)) {
		// The legacy launcher installer has no verified upgrade manifest. Never
		// replace its custom configuration/unit with the standalone service or
		// claim that repairing hooks updated its private connector and CLI.
		runtimeErr = usageErr("vecnet-launcher.service installation needs a launcher installer upgrade and service restart; run just ln-install from the updated source checkout, then systemctl --user restart vecnet-launcher; its software has not been upgraded by repair")
		failures = append(failures, runtimeErr)
	}
	if err := a.unregisteredLocalLaunchers(); err != nil {
		failures = append(failures, err)
		runtimeErr = errors.Join(runtimeErr, err)
	}
	rolledBack, _, err := a.codexHookRollbacks()
	if err == nil {
		// vecnet up to 0.2.8 does not know of rollbacks and registers such files.
		err = a.dropLocalHooks(rolledBack)
	}
	if err != nil {
		failures = append(failures, err)
	}
	if !automatic && localTemporary() == "" {
		if err := a.registerUnrecordedHooks(); err != nil {
			failures = append(failures, err)
		}
	}
	deferred, others, err := a.repairRegisteredProjects(runtimeErr, automatic)
	if err != nil {
		failures = append(failures, err)
	}
	waiting, err := a.retrySavedEnrollments(automatic)
	deferred = append(deferred, waiting...)
	if err != nil {
		failures = append(failures, err)
	}
	if err := a.retryClaudeEnrollments(); err != nil {
		failures = append(failures, err)
	}
	temporary := localTemporary()
	last, _ := a.lastLocalRepair()
	result := localRepairReport{localSetupResult: localSetupResult{State: "ready"}, Version: localSoftwareVersion(), BinarySHA256: digest, AttemptedAt: attempted, Deferred: deferred, Temporary: last.Temporary, Stopped: stopped, Unasked: a.unaskedStill(append(last.Unasked, unasked...))}
	if installed, err := localruntime.Read(platform.Home(a.getenv)); err == nil {
		result.Runtime = &localRepairRuntime{Version: installed.Version, Release: installed.Release, Unit: installed.Unit}
	}
	if temporary != "" {
		// A copy that will disappear must neither hold off the installed one nor
		// make it repeat its attempt.
		result.Temporary = &localRepairAttempt{result.Version, result.BinarySHA256, result.AttemptedAt}
		result.Version, result.BinarySHA256, result.AttemptedAt = last.Version, last.BinarySHA256, last.AttemptedAt
		result.Reason = "registered hooks were left alone, because the running " + temporary
	}
	if len(others) > 0 {
		result.Reason = joinLocalReasons(result.Reason, "left alone: "+strings.Join(others, ", ")+"; automatic maintenance only moves to a newer release, and this CLI is "+localSoftwareVersion()+"; to move them to this CLI, run `vecnet repair` with it")
	}
	if manual != nil {
		result.Reason = joinLocalReasons(manual.Error(), result.Reason)
	}
	if len(failures) > 0 {
		result.State = "pending"
		result.Reason = errors.Join(failures...).Error()
	}
	if automatic && temporary != "" && a.workForInstalledCopy() {
		result.keepEarlier(last)
	}
	if err := a.writeLocalState("repair-status.json", mustLocalJSON(result)); err != nil {
		failures = append(failures, err)
		result.State = "pending"
		result.Reason = errors.Join(failures...).Error()
	}
	if !o.has("background") {
		if notes := a.hookRollbackNotes(); notes != "" {
			result.Reason = joinLocalReasons(result.Reason, notes)
		}
		if a.json {
			if err := a.emitValue(result); err != nil {
				return err
			}
			return errors.Join(failures...)
		}
		a.printLocalRepair(result)
	}
	return errors.Join(failures...)
}
func (a *app) printLocalRepair(report localRepairReport) {
	fmt.Fprintf(a.stdout, "local repair %s", report.State)
	if report.Reason != "" {
		fmt.Fprintf(a.stdout, ": %s", report.Reason)
	}
	fmt.Fprintln(a.stdout)
	for _, d := range report.Deferred {
		fmt.Fprintf(a.stdout, "deferred: %s: %s\n", d.Root, d.Reason)
	}
	for _, s := range report.Stopped {
		fmt.Fprintln(a.stdout, s.Reason)
	}
	for _, u := range report.Unasked {
		fmt.Fprintln(a.stdout, u.Reason)
	}
	if note := a.repairLocalHubNote(); note != "" {
		fmt.Fprintln(a.stdout, oneLine(note))
	}
}
func mustLocalJSON(v any) []byte { raw, _ := json.Marshal(v); return raw }

func (a *app) retireEmptyLegacySources() error {
	config, err := configPath(a.getenv)
	if err != nil {
		return err
	}
	config, err = canonicalCodexPath(config)
	if err != nil {
		return err
	}
	paths, err := a.codexLegacyBindings(config)
	if err != nil {
		return err
	}
	for _, path := range paths {
		st, e := os.Lstat(path)
		if e != nil {
			return e
		}
		if !st.Mode().IsRegular() || st.Mode()&os.ModeSymlink != 0 {
			return usageErr("legacy binding is not a regular private file")
		}
		raw, e := readPrivateCodexStatus(path)
		if e != nil {
			return e
		}
		root, e := parseJSONNode(raw)
		if e != nil {
			return e
		}
		if root == nil || root.kind != '{' || len(root.keys) != 2 || root.member("version") == nil || string(root.member("version").raw) != "1" || root.member("bindings") == nil || root.member("bindings").kind != '[' || len(root.member("bindings").vals) != 0 {
			return usageErr("legacy binding has unresolved owners; preserve/review its recovery before migration")
		}
		if err := a.archiveLegacySource(path, raw); err != nil {
			return err
		}
	}
	return nil
}

func localRuntimePresent(home string) bool {
	if localruntime.Installed(home) {
		return true
	}
	_, err := os.Lstat(filepath.Join(home, ".config/systemd/user/vecnet-codex-delivery.service"))
	return err == nil
}
func localLauncherPresent(home string) bool {
	if localLegacyLauncherPresent(home) {
		return true
	}
	units, err := localProfileLauncherUnits(home)
	return err != nil || len(units) > 0
}
func localProfileLauncherUnits(home string) ([]string, error) {
	if runtime.GOOS == "windows" {
		return localWindowsProfileLauncherUnitsWith(home, func(string) string { return "" })
	}
	dir := filepath.Join(home, ".config/systemd/user")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot inspect launcher unit directory: %w", err)
	}
	var units []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "vecnet-launcher-p-") && strings.HasSuffix(entry.Name(), ".service") {
			units = append(units, filepath.Join(dir, entry.Name()))
		}
	}
	return units, nil
}
func localLegacyLauncherPresent(home string) bool {
	_, err := os.Lstat(filepath.Join(home, ".config/systemd/user/vecnet-launcher.service"))
	return err == nil
}

// File presence schedules inspection, but never authorizes adopting an existing
// launcher. Only installer metadata registered to a project permits repair.
func (a *app) unregisteredLocalLaunchers() error {
	units, err := localProfileLauncherUnits(platform.Home(a.getenv))
	if runtime.GOOS == "windows" {
		units, err = localWindowsProfileLauncherUnitsWith(platform.Home(a.getenv), a.getenv)
	}
	if err != nil {
		return err
	}
	if runtime.GOOS != "windows" && a.localLauncherTasks == nil && len(units) == 0 {
		return nil
	}
	projects, err := a.localProjects()
	if err != nil {
		return err
	}
	registered := map[string]bool{}
	for _, project := range projects {
		for _, artifact := range project.Artifacts {
			if artifact.Kind != "launcher-profile" {
				continue
			}
			var metadata struct {
				Unit string `json:"unit_path"`
			}
			raw, e := readLocalHooks(artifact.Path)
			if e == nil && json.Unmarshal(raw, &metadata) == nil {
				registered[metadata.Unit] = true
			}
		}
	}
	if runtime.GOOS == "windows" || a.localLauncherTasks != nil {
		inventory := a.localLauncherTasks
		if inventory == nil {
			inventory = localWindowsProfileLauncherTasks
		}
		tasks, e := inventory(a.localRegistryContext())
		if e != nil {
			return e
		}
		taskNames := map[string]bool{}
		for unit := range registered {
			taskNames[strings.TrimSuffix(filepath.Base(unit), ".task.json")] = true
		}
		for _, name := range tasks {
			if !taskNames[name] {
				return usageErr("Windows profile launcher task is not registered for verified upgrades; preserve it and run " + a.launcherCommandOf(name) + " with its intended service state")
			}
		}
	}
	for _, unit := range units {
		if !registered[unit] {
			name := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(unit), ".service"), ".task.json")
			return usageErr("profile launcher installation is not registered for verified upgrades; run " + a.launcherCommandOf(name) + " from the updated CLI, preserving the intended service state; automatic repair has not upgraded it")
		}
	}
	return nil
}

// launcherCommandOf installs the launcher with this service name again. Only its
// own record names the profile.
func (a *app) launcherCommandOf(name string) string {
	const unknown = "vecnet --net PROFILE launcher install --write"
	config, err := configPath(a.getenv)
	if err == nil {
		config, err = filepath.Abs(config)
	}
	if err != nil {
		return unknown
	}
	raw, err := launcherReadPath(filepath.Join(filepath.Dir(config), "launcher", strings.TrimPrefix(name, "vecnet-launcher-"), "managed.json"), true)
	var meta launcherManaged
	if err != nil || launcherDecode(raw, &meta) != nil || meta.Profile == "" {
		return unknown
	}
	return launcherInstallCommand(meta, false)
}
func (a *app) recordLocalCodexHooks(path string) {
	err := a.registerLocalArtifact(path, "codex-hooks", localSoftwareVersion(), time.Now())
	if err == nil {
		var raw []byte
		if raw, err = readLocalHooks(path); err == nil {
			err = a.claimLocalHooks(path, hookDigest(raw), nil)
		}
	}
	if err != nil {
		fmt.Fprintf(a.stderr, "vecnet: hooks saved; local inventory pending: %v (retry: vecnet repair)\n", err)
	}
}

func readLocalHooks(path string) ([]byte, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() || st.Size() > 1<<20 {
		return nil, usageErr("managed hook target must be a regular file at most 1 MiB")
	}
	return platform.ReadFile(path)
}

type localRepairRuntime struct {
	Version string `json:"version"`
	Release string `json:"release"`
	Unit    string `json:"unit"`
}
type localRepairReport struct {
	localSetupResult
	Version      string              `json:"version,omitempty"`
	BinarySHA256 string              `json:"binary_sha256,omitempty"`
	AttemptedAt  time.Time           `json:"attempted_at,omitempty"`
	Runtime      *localRepairRuntime `json:"runtime,omitempty"`
	// Deferred work waits for a directory that is gone. It is not a failure.
	Deferred []localRepairDeferred `json:"deferred,omitempty"`
	// Temporary is the last attempt by a copy that will disappear. Version, digest
	// and time above stay those of the installed copy's last attempt.
	Temporary *localRepairAttempt `json:"temporary,omitempty"`
	// Earlier is the result of the last complete attempt, if this one left
	// registered work alone. A failure in it is part of State and Reason.
	Earlier *localSetupResult `json:"earlier,omitempty"`
	// Stopped are launchers that the last repair left stopped. repair --status
	// leaves out any whose unit is active now.
	Stopped []launcherStoppedNote `json:"stopped,omitempty"`
	// Unasked are launchers that were restarted although it was not known which
	// sessions that ends. A user who misses one later finds the reason here.
	Unasked []launcherUnasked `json:"unasked,omitempty"`
}
type launcherStoppedNote struct {
	Launcher string `json:"launcher"` // path of its record
	Reason   string `json:"reason"`
}
type localRepairAttempt struct {
	Version      string    `json:"version"`
	BinarySHA256 string    `json:"binary_sha256"`
	AttemptedAt  time.Time `json:"attempted_at"`
}
type localRepairDeferred struct {
	Root   string `json:"root"`
	Reason string `json:"reason"`
}

type localArtifactRepair struct {
	Before localArtifact
	After  localArtifact
}

func sameLocalArtifact(a, b localArtifact) bool {
	return a.Path == b.Path && a.Kind == b.Kind && a.Schema == b.Schema && a.Version == b.Version && a.Hash == b.Hash && a.InstalledAt.Equal(b.InstalledAt)
}

// Commit completion only for the artifacts verified by this repair snapshot.
// A concurrent installation/adoption leaves the project pending for another pass.
func (a *app) finishLocalProjectRepair(root string, completed map[string]localArtifactRepair, status, why string, runtimeErr error) (string, error) {
	err := a.updateLocalProject(root, func(current *localProject) error {
		if status == "ready" {
			if len(current.Artifacts) != len(completed) {
				status, why = "pending", "managed artifacts changed during repair; retry maintenance"
			}
			for _, artifact := range current.Artifacts {
				done, ok := completed[artifact.Path]
				if !ok || !sameLocalArtifact(done.Before, artifact) || done.After.Path != artifact.Path || done.After.Kind != artifact.Kind || done.After.Schema != artifact.Schema {
					status = "pending"
					why = "managed artifacts changed during repair; retry maintenance"
					break
				}
			}
			if runtimeErr != nil && len(current.Artifacts) > 0 {
				status = "pending"
				why = runtimePending(runtimeErr)
			}
		}
		if status == "ready" {
			for i, artifact := range current.Artifacts {
				current.Artifacts[i] = completed[artifact.Path].After
			}
		}
		current.Status = status
		current.Error = why
		// An artifact left to another build keeps the project's applied version too.
		if status == "ready" && len(current.Artifacts) > 0 && !slices.ContainsFunc(current.Artifacts, func(artifact localArtifact) bool { return artifact.Version != localSoftwareVersion() }) {
			current.LastMigration = localSoftwareVersion()
			current.AppliedVersion = localSoftwareVersion()
			var digests strings.Builder
			for _, artifact := range current.Artifacts {
				digests.WriteString(artifact.Path + "\x00" + artifact.Hash + "\n")
			}
			current.AppliedDigest = hookDigest([]byte(digests.String()))
		}
		return nil
	})
	return why, err
}

// NTFS handle-based ACL validation is more expensive than flock: allow one
// bounded local attempt without making contention queue foreground commands.
func localScheduleBudget() time.Duration {
	if localScheduleBudgetOverride > 0 {
		return localScheduleBudgetOverride
	}
	if runtime.GOOS == "windows" {
		return 200 * time.Millisecond
	}
	return 10 * time.Millisecond
}

// localScheduleBudgetOverride is zero in product code. Only in-package tests
// whose subject is scheduling dedupe, not this foreground budget, set it.
var localScheduleBudgetOverride time.Duration
