// Package localruntime installs the private standalone Codex delivery runtime,
// and the user service of the local hub (hubunit_linux.go).
// It manages software only: delivery authority, ledgers and readiness belong to
// the connector and CLI, and are never changed by installation.
package localruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/XertroV/vecnet/connectors"
	"github.com/XertroV/vecnet/internal/platform"
	"github.com/XertroV/vecnet/internal/selfupdate"
)

// Options permits isolated installation and capability checks. A nil Getenv uses
// os.Getenv; a supplied Getenv is the sole source of environment configuration.
// Run defaults to an exec.CommandContext runner with a small explicit environment.
type Options struct {
	Home, Binary, Node, Version string
	Getenv                      func(string) string
	Run                         func(context.Context, string, ...string) ([]byte, error)
	// Preview performs capability, ownership and conflict checks without writes or activation.
	Preview bool
	// Automatic marks a call the user did not ask for by name. It may replace an
	// installed release only with a newer one, and otherwise returns a *KeptError.
	// Preview ignores it.
	Automatic bool
}

// Result describes successfully activated software, not delivery readiness.
// Release and Unit are absolute filesystem paths (Unit is a task definition on
// Windows). Changed reports activation, or a proposed change during Preview.
type Result struct {
	Version, Release, Unit string
	BinarySHA256           string
	Changed                bool
}

// ErrPending means installation metadata exists but activation has not completed.
// Read returns the previous applied result alongside this error, when available.
var ErrPending = errors.New("managed delivery activation pending; retry repair")

// KeptError reports that an Automatic call left the installed runtime alone.
type KeptError struct {
	// Installed is the recorded release that is not older than the running CLI.
	// It has no version for a unit installed without a manifest.
	Installed Result
	Running   string
	// Active is false when the service is not running or an activation is unfinished.
	Active bool
}

func (e *KeptError) Error() string {
	installed, running := e.Installed.Version, "this CLI is "+e.Running
	switch installed {
	case "":
		installed = "a build with no recorded version"
	case e.Running:
		running = "this CLI is another build of " + e.Running
	}
	return "managed delivery runtime stays at " + installed + ": automatic maintenance only moves to a newer release, and " + running + "; to install this CLI's runtime, run `vecnet repair` with it"
}

const unitName = "vecnet-codex-delivery.service"
const manifestName = "manifest.json"
const pendingName = "pending.json"
const unitBackups = "unit-backups"

type manifest struct {
	Schema   int    `json:"schema"`
	Version  string `json:"version"`
	Release  string `json:"release"`
	Unit     string `json:"unit"`
	Node     string `json:"node"`
	UnitHash string `json:"unit_sha256"`
}

// validHash checks the form of a recorded digest. What the running build would
// generate is no test for it: another release may have generated the unit.
func validHash(s string) bool {
	_, e := hex.DecodeString(s)
	return e == nil && len(s) == 2*sha256.Size
}

func (m manifest) result(changed bool) Result {
	return Result{Version: m.Version, Release: m.Release, Unit: m.Unit, Changed: changed}
}
func root(home string) string { return filepath.Join(home, ".local/share/vecnet-codex") }
func unitPath(home string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(root(home), "delivery-task.json")
	}
	return filepath.Join(home, ".config/systemd/user", unitName)
}
func sum(b []byte) string        { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
func unsafeString(s string) bool { return strings.ContainsAny(s, "\x00\r\n") }

func homePath(home string) (string, error) {
	if runtime.GOOS == "windows" {
		return windowsHome(home)
	}
	if home == "" || !filepath.IsAbs(home) || unsafeString(home) {
		return "", errors.New("runtime requires an absolute HOME")
	}
	resolved, e := filepath.EvalSymlinks(home)
	if e != nil {
		return "", fmt.Errorf("runtime HOME unavailable: %w", e)
	}
	st, e := os.Stat(resolved)
	if e != nil || !st.IsDir() {
		return "", errors.New("runtime HOME is not a directory")
	}
	if st.Mode().Perm()&0022 != 0 {
		return "", errors.New("runtime HOME must not be writable by others")
	}
	if e = owned(st); e != nil {
		return "", e
	}
	return resolved, nil
}

// optionalManifests returns nil for a manifest that does not exist.
func optionalManifests(home string) (old, pending *manifest, e error) {
	if old, e = optionalManifest(home, manifestName); e != nil {
		return nil, nil, e
	}
	pending, e = optionalManifest(home, pendingName)
	return old, pending, e
}

// Read inspects the last successfully activated manifest without installing,
// executing processes, acquiring locks or creating files. Missing is os.ErrNotExist.
func Read(home string) (Result, error) {
	if runtime.GOOS == "windows" {
		return readWindows(home)
	}
	h, e := homePath(home)
	if e != nil {
		return Result{}, e
	}
	m, e := readManifest(h, manifestName)
	if e != nil {
		return Result{}, e
	}
	r := m.result(false)
	if p, e := optionalManifest(h, pendingName); e != nil {
		return r, e
	} else if p != nil {
		return r, ErrPending
	}
	if e = checkPath(h, m.Release); e != nil {
		return r, e
	}
	st, e := os.Lstat(filepath.Join(m.Release, "vecnet"))
	if e != nil {
		return r, e
	}
	if !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 || st.Mode().Perm()&0100 == 0 {
		return r, errors.New("unsafe or missing private runtime binary")
	}
	if e = owned(st); e != nil {
		return r, e
	}
	if st.Size() > 128<<20 {
		return r, errors.New("private runtime binary exceeds integrity check limit")
	}
	binary, e := os.ReadFile(filepath.Join(m.Release, "vecnet"))
	if e != nil {
		return r, e
	}
	files, e := distribution(binary)
	if e != nil {
		return r, e
	}
	if filepath.Base(m.Release) != releaseDigest(m.Version, files) {
		return r, errors.New("managed runtime content digest differs; repair required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if e = verifyRelease(ctx, m.Release, files); e != nil {
		return r, e
	}
	r.BinarySHA256 = sum(binary)
	b, e := readUnit(h)
	if e != nil {
		return r, e
	}
	if sum(b) != m.UnitHash {
		return r, errors.New("managed delivery unit missing or modified; repair required")
	}
	return r, nil
}

// Installed reports recognized applied or pending installation metadata. A failed
// first activation counts as installed so ordinary-use maintenance can retry it.
// Invalid metadata also returns true: maintenance must surface corruption rather
// than silently treating an existing installation as absent.
func Installed(home string) bool {
	h, e := homePath(home)
	if e != nil {
		return false
	}
	for _, name := range []string{manifestName, pendingName} {
		if _, e := os.Lstat(filepath.Join(root(h), name)); e == nil {
			return true
		}
	}
	return false
}

// kept describes m to a caller that must leave it alone. The digest is best
// effort: it lets that caller recognize another build of its own version.
func (m manifest) kept() Result {
	r := m.result(false)
	if b, e := os.ReadFile(filepath.Join(m.Release, platform.Exe("vecnet"))); e == nil {
		r.BinarySHA256 = sum(b)
	}
	return r
}

// automaticKeeps returns the recorded release that an Automatic call must leave
// alone, or nil. own recognizes the caller's release: it may always finish its
// own pending activation, which an explicit move to an older release can leave.
func automaticKeeps(version string, own func(*manifest) bool, old, pending *manifest) *manifest {
	if pending != nil && own(pending) {
		return nil
	}
	for _, m := range []*manifest{pending, old} {
		if m != nil && !own(m) && !selfupdate.Newer(version, m.Version) {
			return m
		}
	}
	return nil
}

// AutomaticRefused reports, from recorded versions alone, that the installed
// runtime belongs to a build that an Automatic Ensure of this version must leave
// alone. It runs and hashes nothing, so it cannot tell two builds of one version
// apart. A unit without a manifest records no build, and unreadable metadata is
// not a refusal: maintenance must run to report it. Always false on Windows,
// where an open manifest makes another process's replacement of it fail.
func AutomaticRefused(home, version string) bool {
	if runtime.GOOS == "windows" {
		return false
	}
	h, e := homePath(home)
	if e != nil {
		return false
	}
	old, pending, e := optionalManifests(h)
	if e != nil {
		return false
	}
	return automaticKeeps(version, func(m *manifest) bool { return m.Version == version }, old, pending) != nil
}

// Ensure stages immutable content-addressed software and reconciles its user
// systemd unit or Windows per-user logon task. Capability and conflict checks
// precede every installation write.
// The applied manifest advances only after activation succeeds; pending metadata
// authorizes retrying a unit written before an interrupted or failed activation.
// An upgrade keeps the release before it and removes older ones that are not in use.
func Ensure(ctx context.Context, o Options) (Result, error) {
	if e := ctx.Err(); e != nil {
		return Result{}, e
	}
	if runtime.GOOS == "windows" {
		return ensureWindows(ctx, o)
	}
	if runtime.GOOS != "linux" {
		return Result{}, errors.New("managed delivery activation requires Linux user systemd")
	}
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	if o.Home == "" {
		o.Home = platform.Home(o.Getenv)
	}
	home, e := homePath(o.Home)
	if e != nil {
		return Result{}, e
	}
	o.Home = home
	if xdg := o.Getenv("XDG_CONFIG_HOME"); xdg != "" && filepath.Clean(xdg) != filepath.Join(home, ".config") {
		return Result{}, errors.New("managed delivery requires XDG_CONFIG_HOME unset or HOME/.config; nondefault user systemd config directories are unsupported")
	}
	if o.Version == "" || len(o.Version) > 256 || unsafeString(o.Version) {
		return Result{}, errors.New("runtime version is required and must be a single line")
	}
	if o.Binary == "" {
		o.Binary, e = os.Executable()
		if e != nil {
			return Result{}, errors.New("cannot locate CLI executable")
		}
	}
	o.Binary, e = filepath.Abs(o.Binary)
	if e != nil || unsafeString(o.Binary) {
		return Result{}, errors.New("invalid CLI executable path")
	}
	binary, e := os.ReadFile(o.Binary)
	if e != nil {
		return Result{}, errors.New("cannot read CLI executable")
	}
	st, e := os.Stat(o.Binary)
	if e != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0111 == 0 {
		return Result{}, errors.New("CLI binary must be an executable regular file")
	}
	if o.Run == nil {
		o.Run = runner(o)
	}
	// Cap total automatic startup work, including lock waiting and child processes.
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	named, recorded := o.Node, [2]string{}
	search := func() (string, error) { return findExecutable("node", o.Getenv("PATH")) }
	use := func(ctx context.Context, node string) error {
		if !filepath.IsAbs(node) || unsafeString(node) {
			return errors.New("Node must be an absolute executable path")
		}
		if name := unstartable(node); name != "" {
			return fmt.Errorf("its path has %s, and systemd starts no such program", name)
		}
		o.Node = node
		return nodeCapabilities(ctx, o)
	}
	if named == "" {
		old, pending, e := optionalManifests(home)
		if e != nil {
			return Result{}, e
		}
		recorded = recordedNodes(old, pending)
	}
	if e = selectNode(ctx, named, recorded, search, use); e != nil {
		return Result{}, e
	}
	if _, e = o.Run(ctx, "systemctl", "--user", "show-environment"); e != nil {
		return Result{}, errors.New("Linux user systemd manager unavailable; setup pending")
	}
	if e = conflicts(ctx, o); e != nil {
		return Result{}, e
	}
	if e = checkUnit(ctx, o); e != nil {
		return Result{}, e
	}
	if e = ctx.Err(); e != nil {
		return Result{}, e
	}
	if o.Preview {
		return previewLinux(ctx, o, binary)
	}
	if e = mkdirSafe(home, root(home), 0700); e != nil {
		return Result{}, e
	}
	unlock, e := lock(ctx, filepath.Join(root(home), "install.lock"))
	if e != nil {
		return Result{}, e
	}
	defer unlock()
	// Recheck after waiting: another installer or operator may have changed units.
	if e = conflicts(ctx, o); e != nil {
		return Result{}, e
	}
	state, e := serviceState(ctx, o)
	if e != nil {
		return Result{}, e
	}
	old, pending, e := optionalManifests(home)
	if e != nil {
		return Result{}, e
	}
	if now := recordedNodes(old, pending); named == "" && now != recorded {
		if e = selectNode(ctx, named, now, search, use); e != nil {
			return Result{}, e
		}
	}
	current, e := readUnit(home)
	if e != nil {
		return Result{}, e
	}
	if e = acceptUnit(home, current, old, pending); e != nil {
		return Result{}, e
	}
	files, e := distribution(binary)
	if e != nil {
		return Result{}, e
	}
	release := filepath.Join(root(home), releaseDigest(o.Version, files))
	if o.Automatic {
		kept := &KeptError{Running: o.Version, Active: state["ActiveState"] == "active" && pending == nil}
		if old == nil && pending == nil && len(current) > 0 {
			kept.Installed.Unit = unitPath(home)
			return Result{}, kept
		}
		if m := automaticKeeps(o.Version, func(m *manifest) bool { return m.Release == release }, old, pending); m != nil {
			kept.Installed = m.kept()
			return Result{}, kept
		}
	}
	desired := manifest{Schema: 1, Version: o.Version, Release: release, Unit: unitPath(home), Node: o.Node}
	unit := makeUnit(home, o.Node, release)
	desired.UnitHash = sum(unit)
	repairAllowed := (old != nil && old.Release == release) || (pending != nil && pending.Release == release)
	recordPending := func() error {
		if e := backUpUnit(home, current, unit); e != nil {
			return e
		}
		return writeManifest(home, pendingName, desired)
	}
	repaired, e := stage(ctx, home, release, files, repairAllowed, recordPending)
	if e != nil {
		return Result{}, e
	}
	if !repaired && old != nil && *old == desired && pending == nil && string(current) == string(unit) && state["ActiveState"] == "active" && state["UnitFileState"] == "enabled" {
		r := desired.result(false)
		r.BinarySHA256 = sum(binary)
		return r, nil
	}
	if e = recordPending(); e != nil {
		return Result{}, e
	}
	if string(current) != string(unit) {
		if e = mkdirSafe(home, filepath.Dir(desired.Unit), 0755); e != nil {
			return Result{}, e
		}
		if e = atomicWrite(desired.Unit, unit, 0600); e != nil {
			return Result{}, e
		}
	}
	commands := [][]string{}
	if string(current) != string(unit) || pending != nil {
		commands = append(commands, []string{"--user", "daemon-reload"})
	}
	if state["UnitFileState"] != "enabled" {
		commands = append(commands, []string{"--user", "enable", "--", unitName})
	}
	if repaired || pending != nil || old == nil || *old != desired || string(current) != string(unit) || state["ActiveState"] != "active" {
		commands = append(commands, []string{"--user", "restart", "--", unitName})
	}
	for _, args := range commands {
		if e = ctx.Err(); e != nil {
			return Result{}, e
		}
		if _, e = o.Run(ctx, "systemctl", args...); e != nil {
			return Result{}, fmt.Errorf("managed delivery systemctl %s failed; setup pending, retry repair", args[1])
		}
	}
	state, e = serviceState(ctx, o)
	if e != nil {
		return Result{}, e
	}
	if state["ActiveState"] != "active" {
		return Result{}, errors.New("managed delivery is not active after restart; setup pending, inspect user service journal and retry repair")
	}
	if e = ctx.Err(); e != nil {
		return Result{}, e
	}
	if e = writeManifest(home, manifestName, desired); e != nil {
		return Result{}, e
	}
	if e = os.Remove(filepath.Join(root(home), pendingName)); e != nil && !errors.Is(e, os.ErrNotExist) {
		return Result{}, e
	}
	if e = syncDir(root(home)); e != nil {
		return Result{}, e
	}
	if old != nil && old.Release != release {
		prune(ctx, home, release, old.Release)
	}
	r := desired.result(true)
	r.BinarySHA256 = sum(binary)
	return r, nil
}

func releaseDigest(version string, files map[string][]byte) string {
	digest := sha256.New()
	digest.Write([]byte(version + "\x00"))
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(digest, "%d:%s:%d:", len(n), n, len(files[n]))
		digest.Write(files[n])
	}
	return hex.EncodeToString(digest.Sum(nil))
}

type assetTree struct {
	files  fs.FS
	prefix string
}

// connectorAssets are the connector files of a release. Tests of many upgrades
// replace them, because staging the real ones takes most of the time.
var connectorAssets = []assetTree{{connectors.Launcher, "connectors/launcher/"}, {connectors.HubClient, "connectors/"}}

func distribution(binary []byte) (map[string][]byte, error) {
	files := map[string][]byte{platform.Exe("vecnet"): binary}
	addPlatformAssets(files)
	for _, source := range connectorAssets {
		e := fs.WalkDir(source.files, ".", func(p string, d fs.DirEntry, e error) error {
			if e != nil {
				return e
			}
			if d.IsDir() {
				return nil
			}
			b, e := fs.ReadFile(source.files, p)
			if e == nil {
				files[source.prefix+p] = b
			}
			return e
		})
		if e != nil {
			return nil, e
		}
	}
	return files, nil
}
func findExecutable(name, path string) (string, error) {
	skippedRelative := false
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			continue
		}
		if !filepath.IsAbs(dir) {
			skippedRelative = true
			continue
		}
		if p := filepath.Join(dir, name); executable(p) {
			return p, nil
		}
	}
	if skippedRelative {
		return "", fmt.Errorf("no %s on the PATH (relative entries of PATH are not searched)", name)
	}
	return "", fmt.Errorf("no %s on the PATH", name)
}
func runner(o Options) func(context.Context, string, ...string) ([]byte, error) {
	env := []string{"HOME=" + o.Home, "PATH=" + o.Getenv("PATH"), "VECNET_LOCAL_MAINTENANCE=0"}
	for _, k := range []string{"XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "XDG_CONFIG_HOME", "XDG_DATA_HOME"} {
		if v := o.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	return func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if !filepath.IsAbs(name) {
			var e error
			name, e = findExecutable(name, o.Getenv("PATH"))
			if e != nil {
				return nil, e
			}
		}
		c := exec.CommandContext(ctx, name, args...)
		c.Env = env
		return output(c)
	}
}

// output runs c. What c started can outlive it and hold its output open, as behind
// the node script of a version manager, so the end of the output is not waited for.
func output(c *exec.Cmd) ([]byte, error) {
	c.WaitDelay = time.Second
	b, e := c.CombinedOutput()
	if errors.Is(e, exec.ErrWaitDelay) {
		e = nil // c itself has succeeded
	}
	return b, e
}
func nodeCapabilities(ctx context.Context, o Options) error {
	b, e := o.Run(ctx, o.Node, "--version")
	if e != nil {
		return errors.New("Node version probe failed; Node >=22.18 required")
	}
	parts := strings.Split(strings.TrimPrefix(strings.TrimSpace(string(b)), "v"), ".")
	if len(parts) != 3 {
		return errors.New("unrecognized Node version; Node >=22.18 required")
	}
	major, e1 := strconv.Atoi(parts[0])
	minor, e2 := strconv.Atoi(parts[1])
	_, e3 := strconv.Atoi(parts[2])
	if e1 != nil || e2 != nil || e3 != nil || major < 22 || (major == 22 && minor < 18) {
		return errors.New("Node >=22.18 required")
	}
	script := `import {stripTypeScriptTypes} from 'node:module'; import {DatabaseSync} from 'node:sqlite'; stripTypeScriptTypes('const n: number = 1;'); const db = new DatabaseSync(':memory:'); db.close();`
	if _, e = o.Run(ctx, o.Node, "--disable-warning=ExperimentalWarning", "--experimental-strip-types", "--input-type=module", "--eval", script); e != nil {
		return errors.New("Node requires built-in SQLite and TypeScript support")
	}
	return nil
}

// recordedNodes are the Node of the applied manifest and, if it is another one,
// that of the pending manifest.
func recordedNodes(old, pending *manifest) (nodes [2]string) {
	if old != nil {
		nodes[0] = old.Node
	}
	if pending != nil && pending.Node != nodes[0] {
		nodes[1] = pending.Node
	}
	return nodes
}

// recordedNodeLimit is for the probes of all recorded Nodes together. One that
// hangs must leave time to try the PATH and to start delivery.
const recordedNodeLimit = 10 * time.Second

// selectNode calls use, which probes a Node, for the one the caller named, or
// else for the recorded ones and then for the one that search finds. A recorded
// Node that works comes before PATH, because maintenance runs from shells with
// different PATHs, and another Node restarts delivery.
func selectNode(ctx context.Context, named string, recorded [2]string, search func() (string, error), use func(context.Context, string) error) error {
	refused := func(node string, e error) error {
		if ce := ctx.Err(); ce != nil {
			e = fmt.Errorf("its check did not finish: %w", ce)
		}
		if strings.ContainsFunc(node, func(r rune) bool { return !strconv.IsPrint(r) }) {
			node = strconv.Quote(node) // it goes to a terminal
		}
		return fmt.Errorf("cannot use %s: %w; to use another Node, set VECNET_NODE to its executable and run `vecnet repair`", node, e)
	}
	node := named
	if node == "" {
		var known []string
		for _, n := range recorded {
			if n != "" && executable(n) {
				known = append(known, n)
			}
		}
		for _, n := range known {
			probe, cancel := context.WithTimeout(ctx, recordedNodeLimit/time.Duration(len(known)))
			e := use(probe, n)
			cancel()
			if e == nil {
				return nil
			}
			if ctx.Err() != nil {
				return refused(n, e)
			}
		}
		var e error
		if node, e = search(); e != nil {
			return fmt.Errorf("Node >=22.18 is required: %w; install it on the PATH, or set VECNET_NODE to its executable, and run `vecnet repair`", e)
		}
	}
	if e := use(ctx, node); e != nil {
		return refused(node, e)
	}
	return nil
}
func conflicts(ctx context.Context, o Options) error {
	b, e := o.Run(ctx, "systemctl", "--user", "list-units", "--all", "--plain", "--no-legend", "--no-pager", "--", "vecnet-launcher.service", "vecnet-launcher-p-*.service", "vecnet-delivery@*.service")
	if e != nil {
		return errors.New("cannot inspect launcher/legacy delivery services; setup pending")
	}
	var running, launchers []string
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		if f[0] != "vecnet-launcher.service" && !(strings.HasPrefix(f[0], "vecnet-launcher-p-") && strings.HasSuffix(f[0], ".service")) && !(strings.HasPrefix(f[0], "vecnet-delivery@") && strings.HasSuffix(f[0], ".service")) {
			return errors.New("unexpected launcher/legacy service query response")
		}
		if f[2] != "inactive" && f[2] != "failed" {
			running = append(running, f[0])
			if !strings.HasPrefix(f[0], "vecnet-delivery@") {
				launchers = append(launchers, f[0])
			}
		}
	}
	if len(running) == 0 {
		return nil
	}
	then := ""
	if len(launchers) > 0 {
		then = " and `systemctl --user start " + strings.Join(launchers, " ") + "`"
	}
	return fmt.Errorf("conflicting running service %s: the delivery runtime is not changed beside it. When its jobs are done, run `systemctl --user stop %s`, then `vecnet repair`%s", strings.Join(running, ", "), strings.Join(running, " "), then)
}
func serviceState(ctx context.Context, o Options) (map[string]string, error) {
	b, e := o.Run(ctx, "systemctl", "--user", "show", "--no-pager", "--property=LoadState,FragmentPath,DropInPaths,ActiveState,UnitFileState", "--", unitName)
	if e != nil {
		return nil, errors.New("cannot inspect managed delivery user unit; setup pending")
	}
	m := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if ok {
			m[k] = v
		}
	}
	if m["LoadState"] == "" || m["ActiveState"] == "" {
		return nil, errors.New("incomplete managed delivery unit state; setup pending")
	}
	if state := m["LoadState"]; state != "loaded" && state != "not-found" {
		p := m["FragmentPath"]
		if p == "" {
			p = unitPath(o.Home)
		}
		if state == "masked" && p == unitPath(o.Home) {
			return nil, fmt.Errorf("managed delivery unit %s is masked; to allow it again, run `systemctl --user unmask %s` and `vecnet repair`", p, unitName)
		}
		if state == "masked" { // unmask removes only what is in HOME
			return nil, fmt.Errorf("managed delivery unit is masked by %s; once that file is removed, run `systemctl --user daemon-reload` and `vecnet repair`", p)
		}
		return nil, fmt.Errorf("systemd cannot load managed delivery unit %s (%s); refusing replacement. Once that file is moved away, run `systemctl --user daemon-reload` and `vecnet repair`", p, state)
	}
	if m["DropInPaths"] != "" {
		return nil, fmt.Errorf("custom managed delivery systemd drop-ins %s; refusing replacement. Once they are moved away, run `systemctl --user daemon-reload` and `vecnet repair`", m["DropInPaths"])
	}
	if p := m["FragmentPath"]; p != "" && p != unitPath(o.Home) {
		return nil, fmt.Errorf("custom managed delivery unit %s outside managed HOME path; refusing replacement. Once that file is moved away, run `systemctl --user daemon-reload` and `vecnet repair`", p)
	}
	return m, nil
}

// Metadata validation is repeated under the installation lock. Inspecting
// manifest/unit pairs before locking can race another installer's atomic writes.
func checkUnit(ctx context.Context, o Options) error {
	if _, e := serviceState(ctx, o); e != nil {
		return e
	}
	_, e := readUnit(o.Home)
	return e
}

func readUnit(home string) ([]byte, error) {
	p := unitPath(home)
	if e := checkPath(home, filepath.Dir(p)); e != nil {
		return nil, e
	}
	st, e := os.Lstat(p)
	if errors.Is(e, os.ErrNotExist) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	if !st.Mode().IsRegular() || st.Size() == 0 {
		return nil, fmt.Errorf("custom, empty or symlinked managed delivery unit %s; refusing replacement. Once that file is moved away, `vecnet repair` installs the managed unit", p)
	}
	if e = owned(st); e != nil {
		return nil, fmt.Errorf("managed delivery unit %s: %w; refusing replacement. Once that file is moved away, `vecnet repair` installs the managed unit", p, e)
	}
	return os.ReadFile(p)
}

// backUpUnit saves the recognized unit that next replaces. It comes before
// pending.json is overwritten, which can be the only record of that unit: the
// upgrade may stop before it writes its own.
func backUpUnit(home string, unit, next []byte) error {
	if len(unit) == 0 || string(unit) == string(next) {
		return nil
	}
	dir := filepath.Join(root(home), unitBackups)
	if e := mkdirSafe(home, dir, 0700); e != nil {
		return e
	}
	return atomicWrite(filepath.Join(dir, sum(unit)+unitBackupSuffix), unit, 0600)
}

// backedUp recognizes a unit that backUpUnit saved. Callers ask only while an
// activation is unfinished: at other times a unit that no manifest names was put
// there by somebody else, even if it is an earlier one of ours.
func backedUp(home string, unit []byte) bool {
	dir := filepath.Join(root(home), unitBackups)
	if checkPath(home, dir) != nil {
		return false
	}
	saved, e := readPrivate(filepath.Join(dir, sum(unit)+unitBackupSuffix), 64<<10)
	return e == nil && string(saved) == string(unit)
}
func acceptUnit(home string, b []byte, old, pending *manifest) error {
	if len(b) == 0 {
		return nil
	}
	for _, m := range []*manifest{old, pending} {
		if m != nil && sum(b) == m.UnitHash {
			return nil
		}
	}
	if legacyUnit(home, b) || pending != nil && backedUp(home, b) {
		return nil
	}
	return fmt.Errorf("custom or modified managed delivery unit %s; refusing replacement. Once that file is moved away, `vecnet repair` installs the managed unit", unitPath(home))
}

// quote writes a value for a unit file. In the arguments of a command, but not in
// its program path or in Environment=, systemd expands $ and reads $$ as one $.
func quote(s string, argument bool) string {
	s = strings.ReplaceAll(s, "\\", "\\\\")
	s = strings.ReplaceAll(s, "\"", "\\\"")
	s = strings.ReplaceAll(s, "%", "%%")
	if argument {
		s = strings.ReplaceAll(s, "$", "$$")
	}
	return "\"" + s + "\""
}

// SystemdUnstartable names the character for which systemd does not start the
// program at path, however the unit escapes it, or returns "".
func SystemdUnstartable(path string) string {
	for _, c := range [][2]string{{`"`, `a quote (")`}, {"'", "an apostrophe (')"}, {`\`, `a backslash (\)`}} {
		if strings.Contains(path, c[0]) {
			return c[1]
		}
	}
	if strings.ContainsFunc(path, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return "a control character"
	}
	return ""
}

func unstartable(path string) string { return SystemdUnstartable(path) }

// makeUnit generates the managed unit. A release may change the text: an installed
// unit is recognized by its recorded hash. Tests replace it to be such a release.
var makeUnit = func(home, node, release string) []byte {
	lines := []string{"# vecnet managed standalone delivery v1", "[Unit]", "Description=vecnet isolated Codex delivery", "After=network-online.target", "[Service]", "Type=simple", "UMask=0077"}
	for _, env := range []string{"HOME=" + home, "VECNET_BIN=" + filepath.Join(release, "vecnet"), "PATH=" + filepath.Dir(node) + ":/usr/local/bin:/usr/bin:/bin", "VECNET_LOCAL_MAINTENANCE=0"} {
		lines = append(lines, "Environment="+quote(env, false))
	}
	lines = append(lines, "ExecStart="+quote(node, false)+" --disable-warning=ExperimentalWarning --experimental-strip-types "+quote(filepath.Join(release, "connectors/launcher/src/codex/delivery-main.ts"), true), "Restart=on-failure", "RestartSec=5", "TimeoutStopSec=45", "[Install]", "WantedBy=default.target", "")
	return []byte(strings.Join(lines, "\n"))
}

// standaloneUnit is the unit that scripts/install-codex-delivery.py has written,
// with doubled as it doubles $ in the script's path since that is an argument.
// Nothing else records those, so this text stays as it is when makeUnit changes.
func standaloneUnit(home, node, release string, doubled bool) string {
	return strings.Join([]string{"[Unit]", "Description=vecnet isolated Codex delivery", "After=network-online.target", "[Service]", "Type=simple", "UMask=0077",
		"Environment=" + quote("HOME="+home, false),
		"Environment=" + quote("VECNET_BIN="+filepath.Join(release, "vecnet"), false),
		"Environment=" + quote("PATH="+filepath.Dir(node)+":/usr/local/bin:/usr/bin:/bin", false),
		"ExecStart=" + quote(node, false) + " --disable-warning=ExperimentalWarning --experimental-strip-types " + quote(filepath.Join(release, "connectors/launcher/src/codex/delivery-main.ts"), doubled),
		"Restart=on-failure", "RestartSec=5", "TimeoutStopSec=45", "[Install]", "WantedBy=default.target", ""}, "\n")
}

// Recognize only the exact standalone installer template, at its private release
// path. Arbitrary edits, extra settings and unrelated units remain custom.
func legacyUnit(home string, b []byte) bool {
	text := string(b)
	var bin, node string
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, `Environment="VECNET_BIN=`) {
			v := strings.TrimPrefix(line, "Environment=")
			v = strings.ReplaceAll(v, "%%", "%")
			x, e := strconv.Unquote(v)
			if e == nil {
				bin = strings.TrimPrefix(x, "VECNET_BIN=")
			}
		}
		if strings.HasPrefix(line, "ExecStart=\"") {
			rest := strings.TrimPrefix(line, "ExecStart=")
			for i := 1; i < len(rest); i++ {
				if rest[i] == '"' && rest[i-1] != '\\' {
					x, e := strconv.Unquote(strings.ReplaceAll(rest[:i+1], "%%", "%"))
					if e == nil {
						node = x
					}
					break
				}
			}
		}
	}
	release := filepath.Dir(bin)
	base := filepath.Base(release)
	_, e := hex.DecodeString(base)
	if node == "" || !filepath.IsAbs(node) || len(base) != 20 || e != nil || filepath.Dir(release) != root(home) || filepath.Base(bin) != "vecnet" {
		return false
	}
	// The script that doubles $ also refuses a Node that systemd does not start.
	return text == standaloneUnit(home, node, release, false) || unstartable(node) == "" && text == standaloneUnit(home, node, release, true)
}

// Preview checks installation prerequisites and reports the proposed software
// paths without locks, directory creation, service mutation or authority changes.
func Preview(ctx context.Context, o Options) (Result, error) {
	o.Preview = true
	return Ensure(ctx, o)
}

func previewLinux(ctx context.Context, o Options, binary []byte) (Result, error) {
	state, e := serviceState(ctx, o)
	if e != nil {
		return Result{}, e
	}
	old, pending, e := optionalManifests(o.Home)
	if e != nil {
		return Result{}, e
	}
	current, e := readUnit(o.Home)
	if e != nil {
		return Result{}, e
	}
	if e = acceptUnit(o.Home, current, old, pending); e != nil {
		return Result{}, e
	}
	files, e := distribution(binary)
	if e != nil {
		return Result{}, e
	}
	release := filepath.Join(root(o.Home), releaseDigest(o.Version, files))
	desired := manifest{Schema: 1, Version: o.Version, Release: release, Unit: unitPath(o.Home), Node: o.Node, UnitHash: sum(makeUnit(o.Home, o.Node, release))}
	valid := verifyRelease(ctx, release, files) == nil
	r := desired.result(!valid || old == nil || *old != desired || pending != nil || sum(current) != desired.UnitHash || state["ActiveState"] != "active" || state["UnitFileState"] != "enabled")
	r.BinarySHA256 = sum(binary)
	return r, nil
}
