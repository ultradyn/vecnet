package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/XertroV/vecnet/internal/platform"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/XertroV/vecnet/internal/localruntime"
	"github.com/XertroV/vecnet/internal/selfupdate"
)

// Only these exact publications may be adopted after an interrupted repair.
// Active intent is recorded before replacing the unit or runtime manifest.
type launcherRepairIntent struct {
	Schema      int    `json:"schema"` // 1 up to 0.3.0, which noted no restart
	OldMetadata []byte `json:"old_metadata"`
	NewMetadata []byte `json:"new_metadata"`
	OldManifest []byte `json:"old_manifest"`
	NewManifest []byte `json:"new_manifest"`
	OldUnit     []byte `json:"old_unit"`
	NewUnit     []byte `json:"new_unit"`
	WasActive   bool   `json:"was_active"`
	Enabled     string `json:"enabled"`
	// RestartAt is when a repair last began to restart the launcher. Restarting is set
	// until the launcher has started: without it, one that is down now was stopped by
	// its user or ended for good, and is not started. Task Scheduler does not tell
	// these from a release that ended soon after its start, so there that stays down too.
	RestartAt  time.Time `json:"restart_at,omitzero"`
	Restarting bool      `json:"restarting,omitempty"`
	// Unasked is why that restart was begun without a number of sessions. It goes into
	// the report once the process that had them is gone.
	Unasked  string `json:"unasked,omitempty"`
	Checksum string `json:"checksum"`
}

func (p launcherRepairIntent) checksum() string {
	p.Checksum = ""
	return launcherHash(launcherManagedJSON(p))
}

type launcherManagerState struct {
	Active, Enabled, Fragment, Dropins, Exec string
	PID                                      int  // of the running launcher; 0 where the manager does not say
	Failed                                   bool // systemd ActiveState is failed (including start-limit states promoted to activating)
}

// launcherStopLimit is for a call that waits until the launcher has stopped, for
// which systemd gives it 90 s.
var launcherStopLimit = 100 * time.Second

// launcherStatusLimit bounds systemd unit-state looks during `vecnet repair --status`,
// matching `launcher status`.
var launcherStatusLimit = 3 * time.Second

func launcherUnitID(path string) (string, bool) {
	if !localRegistryPath(path) || filepath.Base(path) != "managed.json" {
		return "", false
	}
	id := filepath.Base(filepath.Dir(path))
	if !strings.HasPrefix(id, "p-") || !launcherTaskHex(strings.TrimPrefix(id, "p-")) {
		return "", false
	}
	return id, true
}

// stoppedStill leaves out stopped-launcher notes whose unit is active now.
// Notes without a valid launcher record or whose unit cannot be checked stay.
func (a *app) stoppedStill(all []launcherStoppedNote) []launcherStoppedNote {
	if len(all) == 0 {
		return nil
	}
	ctx := a.localRegistryContext()
	if runtime.GOOS != "windows" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, launcherStatusLimit)
		defer cancel()
	}
	var ctl launcherTaskController
	var ctlErr error
	if runtime.GOOS == "windows" {
		ctl, ctlErr = newLauncherTaskController(a)
	}
	checked := map[string]bool{}
	active := map[string]bool{}
	var seen []launcherStoppedNote
	kept := slices.DeleteFunc(slices.Clone(all), func(n launcherStoppedNote) bool {
		if slices.Contains(seen, n) {
			return true
		}
		seen = append(seen, n)
		if n.Launcher == "" {
			return false
		}
		if !checked[n.Launcher] {
			checked[n.Launcher] = true
			if ctx.Err() == nil {
				if runtime.GOOS == "windows" {
					if ctlErr == nil {
						active[n.Launcher] = launcherTaskActiveNow(ctx, ctl, n.Launcher)
					}
				} else {
					active[n.Launcher] = a.launcherSystemdActiveNow(ctx, n.Launcher)
				}
			}
		}
		return active[n.Launcher]
	})
	if len(kept) == 0 {
		return nil
	}
	return kept
}

func (a *app) launcherSystemdActiveNow(ctx context.Context, launcher string) bool {
	id, ok := launcherUnitID(launcher)
	if !ok || a.getenv == nil {
		return false
	}
	bin, err := launcherExecutable("systemctl", a.getenv("PATH"))
	if err != nil {
		return false
	}
	cmd := exec.CommandContext(ctx, bin, "--user", "show", "vecnet-launcher-"+id+".service", "--property=ActiveState,SubState")
	cmd.WaitDelay = 100 * time.Millisecond
	raw, err := cmd.Output()
	if err != nil {
		return false
	}
	values := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok || hasLauncherManagerKey(values, key) {
			return false
		}
		values[key] = value
	}
	return values["ActiveState"] == "active" && values["SubState"] == "running"
}

func launcherTaskActiveNow(ctx context.Context, ctl launcherTaskController, launcher string) bool {
	id, ok := launcherUnitID(launcher)
	if !ok {
		return false
	}
	state, err := ctl.Inspect(ctx, "vecnet-launcher-"+id)
	return err == nil && state.Exists && state.Active && !state.Waiting
}

func (a *app) launcherManager(args ...string) ([]byte, error) {
	limit := 15 * time.Second
	if args[0] == "restart" || args[0] == "stop" {
		limit = launcherStopLimit
	}
	ctx, cancel := context.WithTimeout(a.localRegistryContext(), limit)
	defer cancel()
	bin, err := launcherExecutable("systemctl", a.getenv("PATH"))
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, bin, append([]string{"--user"}, args...)...)
	cmd.WaitDelay = 100 * time.Millisecond
	raw, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, fmt.Errorf("systemctl %s failed: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}
func hasLauncherManagerKey(values map[string]string, key string) bool {
	_, ok := values[key]
	return ok
}

func launcherRestartCanceled(err error, meta launcherManaged) bool {
	return runtime.GOOS != "windows" && err != nil && strings.Contains(err.Error(), "Job for "+filepath.Base(meta.UnitPath)+" canceled.")
}

func (a *app) launcherManagerInspect(meta launcherManaged, recoveringActive bool) (launcherManagerState, error) {
	if runtime.GOOS == "windows" {
		return a.launcherWindowsManagerInspect(meta, recoveringActive)
	}
	raw, err := a.launcherManager("show", filepath.Base(meta.UnitPath), "--property=LoadState,ActiveState,SubState,UnitFileState,FragmentPath,DropInPaths,ExecStart,MainPID,Result,ExecMainCode,ExecMainStatus")
	if err != nil {
		return launcherManagerState{}, err
	}
	values := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok || hasLauncherManagerKey(values, key) {
			return launcherManagerState{}, errors.New("uncertain service manager response")
		}
		values[key] = value
	}
	for _, key := range []string{"LoadState", "ActiveState", "SubState", "UnitFileState", "FragmentPath", "DropInPaths", "ExecStart", "MainPID", "Result", "ExecMainCode", "ExecMainStatus"} {
		if _, ok := values[key]; !ok {
			return launcherManagerState{}, fmt.Errorf("service manager omitted %s", key)
		}
	}
	pid, err := strconv.Atoi(values["MainPID"])
	if err != nil {
		return launcherManagerState{}, errors.New("uncertain service manager response")
	}
	execCode, err := strconv.Atoi(values["ExecMainCode"])
	if err != nil {
		return launcherManagerState{}, errors.New("uncertain service manager response")
	}
	execStatus, err := strconv.Atoi(values["ExecMainStatus"])
	if err != nil {
		return launcherManagerState{}, errors.New("uncertain service manager response")
	}
	state := launcherManagerState{
		Active:   values["ActiveState"],
		Enabled:  values["UnitFileState"],
		Fragment: values["FragmentPath"],
		Dropins:  values["DropInPaths"],
		Exec:     values["ExecStart"],
		PID:      pid,
		Failed:   values["ActiveState"] == "failed",
	}
	if values["LoadState"] != "loaded" || state.Fragment != meta.UnitPath || state.Dropins != "" {
		return state, errors.New("service fragment changed or has drop-ins; review launcher unit")
	}
	// A failed start may have stopped the old process, and a release that ends
	// right after its start is started again every 10 s. Only a validated intent, or
	// the upgrade to a newer version, goes on from there; the final check never does.
	down := state.Active == "failed" && values["SubState"] == "failed" || state.Active == "activating" && strings.HasPrefix(values["SubState"], "auto-restart")
	if down && !recoveringActive {
		if state.Active == "failed" {
			return state, fmt.Errorf("the launcher service failed and does not stay up; `journalctl --user -u %s` says why; then run %s", filepath.Base(meta.UnitPath), launcherInstallCommand(meta, true))
		}
		return state, fmt.Errorf("the launcher service does not stay up; `journalctl --user -u %s` says why; then run %s", filepath.Base(meta.UnitPath), launcherInstallCommand(meta, true))
	}
	if (state.Active != "active" || values["SubState"] != "running") && (state.Active != "inactive" || values["SubState"] != "dead") && !down {
		return state, errors.New("launcher service state is uncertain; require active/running or inactive/dead")
	}
	if state.Enabled != "enabled" && state.Enabled != "disabled" {
		return state, errors.New("launcher enablement is uncertain; require enabled or disabled")
	}
	if state.Active == "failed" && state.Enabled == "enabled" && (values["Result"] == "start-limit-hit" || values["Result"] == "exit-code" && execCode == 1 && execStatus != 0 && execStatus != 3) {
		// Somebody started it too often within 10 s, or a failing release met the start
		// limit, so it is meant to run. Exit 3, timeout, and signal stay down.
		state.Active = "activating"
	}
	return state, nil
}
func launcherManagerExec(state launcherManagerState, m launcherManaged) bool {
	return launcherManagerExecWith(state, m, false)
}
func launcherManagerExecWith(state launcherManagerState, m launcherManaged, legacyNodeDollar bool) bool {
	if runtime.GOOS == "windows" {
		return launcherWindowsManagerExec(state, m)
	}
	// systemctl show prints a structured command record. Require one command
	// and exact path/argv, rather than substring-matching an executable name.
	if strings.Count(state.Exec, "argv[]=") != 1 || strings.Count(state.Exec, "path=") != 1 {
		return false
	}
	path, argv := "", ""
	for _, part := range strings.Split(strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(state.Exec, "{"), "}")), " ; ") {
		part = strings.TrimSpace(part)
		if v, ok := strings.CutPrefix(part, "path="); ok {
			path = v
		}
		if v, ok := strings.CutPrefix(part, "argv[]="); ok {
			argv = v
		}
	}
	// systemd unescapes %, \, and " at load time, but keeps $$ in arguments until
	// exec_spawn. v0.3.0 also doubled $ in NODE, which systemd keeps in path and argv[0].
	node := m.Node
	if legacyNodeDollar {
		node = strings.ReplaceAll(node, "$", "$$")
	}
	entry := strings.ReplaceAll(m.Runtime.Entry, "$", "$$")
	cfg := strings.ReplaceAll(m.ConfigPath, "$", "$$")
	expected := strings.Join([]string{node, "--disable-warning=ExperimentalWarning", entry, "run", "--config", cfg}, " ")
	return path == node && argv == expected
}

func launcherValidateMetadata(meta launcherManaged, artifactPath string) error {
	if meta.Schema != 1 || meta.Profile == "" || meta.Version == "" || meta.Path == "" || meta.Node != meta.Runtime.Node || len(meta.Assets) == 0 || len(meta.ProjectRoots) == 0 {
		return errors.New("incomplete managed launcher metadata; reinstall explicitly")
	}
	if runtime.GOOS == "linux" {
		if bad := localruntime.SystemdUnstartable(meta.Node); bad != "" {
			withoutNode := meta
			withoutNode.Node = ""
			return fmt.Errorf("launcher Node path has %s, and systemd starts no such program; reinstall with a Node at another path using %s --node /absolute/path/to/node", bad, launcherInstallCommand(withoutNode, true))
		}
	}
	for _, path := range []string{meta.ConfigPath, meta.UnitPath, meta.ManifestPath, meta.DataPath, meta.VecnetConfig, meta.Home, meta.Node, meta.PublicBin, meta.Runtime.Snapshot, meta.Runtime.Entry, meta.Runtime.VecnetBin} {
		if !localRegistryPath(path) || launcherUncertainManagedPath(path) {
			return errors.New("unsafe or uncertain managed launcher path")
		}
	}
	for _, hash := range []string{meta.UnitSHA256, meta.ManifestSHA256, meta.ConfigSHA256, meta.BinarySHA256} {
		if !localRegistryHash(hash) {
			return errors.New("invalid managed launcher digest")
		}
	}
	idHash := launcherHash([]byte(meta.VecnetConfig + "\x00" + meta.Profile))
	id := "p-" + idHash[:16]
	dir := filepath.Join(filepath.Dir(meta.VecnetConfig), "launcher", id)
	if artifactPath != filepath.Join(dir, "managed.json") || meta.ConfigPath != filepath.Join(dir, "config.json") || meta.ManifestPath != filepath.Join(dir, "install.json") || meta.UnitPath != launcherExpectedUnitPath(meta, id) {
		return errors.New("managed launcher profile paths do not match exact identity")
	}
	digest := filepath.Base(meta.Runtime.Snapshot)
	if !localRegistryHash(digest) || meta.Runtime.Snapshot != filepath.Join(meta.DataPath, "snapshots", digest) || meta.Runtime.Entry != filepath.Join(meta.Runtime.Snapshot, "connectors", "launcher", "src", "main.ts") {
		return errors.New("managed launcher snapshot path changed")
	}
	if meta.Runtime.VecnetBin != meta.PublicBin && meta.Runtime.VecnetBin != launcherPrivateBinary(meta.DataPath, meta.BinarySHA256) {
		return errors.New("managed launcher binary path changed")
	}
	if meta.Runtime.Source != "embedded" && !localRegistryPath(meta.Runtime.Source) {
		return errors.New("invalid launcher source")
	}
	for name, hash := range meta.Assets {
		if !fs.ValidPath(name) || !strings.HasPrefix(name, "connectors/") || !localRegistryHash(hash) {
			return errors.New("invalid launcher asset inventory")
		}
	}
	for i, root := range meta.ProjectRoots {
		if !localRegistryPath(root) || (i > 0 && meta.ProjectRoots[i-1] >= root) {
			return errors.New("invalid managed project roots")
		}
	}
	return nil
}

func launcherReadPath(path string, private bool) ([]byte, error) {
	root, err := launcherOpenDir(filepath.Dir(path), "", false)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if private {
		return launcherManagedRead(root, filepath.Base(path))
	}
	return launcherReadOwned(root, filepath.Base(path), false)
}
func launcherValidateNode(path string) error {
	if runtime.GOOS == "linux" {
		if bad := localruntime.SystemdUnstartable(path); bad != "" {
			return fmt.Errorf("launcher Node path has %s, and systemd starts no such program; reinstall with a Node at another path", bad)
		}
	}
	parent, err := launcherOpenDirWith(filepath.Dir(path), "", false, true)
	if err != nil {
		return err
	}
	defer parent.Close()
	info, err := parent.Lstat(filepath.Base(path))
	if err != nil {
		return err
	}
	if err = launcherCheckInfo(parent, filepath.Base(path), info, false, false); err != nil {
		return fmt.Errorf("unsafe launcher Node executable: %w", err)
	}
	if !launcherExecutableInfo(path, info) {
		return errors.New("launcher Node path is no longer executable")
	}
	file, err := parent.Open(filepath.Base(path))
	if err != nil {
		return err
	}
	defer file.Close()
	pinned, err := file.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, pinned) {
		return errors.New("launcher Node executable changed during validation")
	}
	return nil
}

func launcherValidateSoftware(meta launcherManaged) error {
	_, err := launcherValidateSoftwareWith(meta, false)
	return err
}

func launcherValidateSoftwareWith(meta launcherManaged, allowV030NodeDollar bool) (legacyNodeDollar bool, err error) {
	if err := launcherValidateNode(meta.Node); err != nil {
		return false, err
	}
	hashes, err := launcherSnapshotInventory(meta.Runtime.Snapshot)
	if err != nil {
		return false, err
	}
	if !reflect.DeepEqual(hashes, meta.Assets) {
		return false, fmt.Errorf("the launcher files in %s were changed; to give these changes up, remove that directory, then run %s", meta.Runtime.Snapshot, launcherInstallCommand(meta, true))
	}
	// Bind the snapshot name to its complete framed inventory, not just filenames.
	root, err := launcherOpenDir(meta.Runtime.Snapshot, meta.Runtime.Snapshot, false)
	if err != nil {
		return false, err
	}
	defer root.Close()
	files := map[string][]byte{}
	for name := range hashes {
		raw, e := launcherManagedRead(root, name)
		if e != nil {
			return false, e
		}
		files[name] = raw
	}
	_, digest, err := launcherAssetDigest(files)
	if err != nil {
		return false, err
	}
	if filepath.Base(meta.Runtime.Snapshot) != digest {
		return false, errors.New("launcher snapshot digest changed")
	}
	// A default public location is discovery, not a pinned software artifact:
	// package upgrades may replace/remove it or move between npm and Go roots.
	// Explicit overrides and already-private copies always require exact bytes.
	if !(meta.PublicBinDefault && meta.Runtime.VecnetBin == meta.PublicBin) {
		bin, e := launcherReadPath(meta.Runtime.VecnetBin, false)
		if e != nil {
			return false, e
		}
		if launcherHash(bin) != meta.BinarySHA256 {
			return false, errors.New("launcher binary changed; review before repair")
		}
		info, e := os.Lstat(meta.Runtime.VecnetBin)
		if e != nil {
			return false, e
		}
		if !launcherExecutableInfo(meta.Runtime.VecnetBin, info) {
			return false, errors.New("launcher binary is not executable")
		}
		if meta.Runtime.VecnetBin != meta.PublicBin && launcherPrivateBinaryMode(meta.Runtime.VecnetBin, info) != nil {
			return false, errors.New("managed private binary requires mode0500")
		}
	}
	template := files["connectors/launcher/systemd/vecnet-launcher-profile.service.in"]
	unit, err := launcherUnit(template, meta.Runtime, meta.ConfigPath, meta.VecnetConfig, meta.Home, meta.Path)
	if err != nil {
		return false, err
	}
	if launcherHash([]byte(unit)) == meta.UnitSHA256 {
		return false, nil
	}
	// v0.3.0 doubled $ in NODE as well as ENTRY and CONFIG. Accept that exact unit
	// for an already-installed record so repair can upgrade it to the fixed unit.
	if allowV030NodeDollar && runtime.GOOS != "windows" && strings.Contains(meta.Node, "$") {
		if legacy, e := launcherUnitWith(template, meta.Runtime, meta.ConfigPath, meta.VecnetConfig, meta.Home, meta.Path, true); e == nil && launcherHash([]byte(legacy)) == meta.UnitSHA256 {
			return true, nil
		}
	}
	return false, fmt.Errorf("the recorded launcher service is not what this version writes for it; run %s", launcherInstallCommand(meta, true))
}

func launcherIsV030DollarUnit(meta launcherManaged, unit []byte) bool {
	if runtime.GOOS == "windows" || !strings.Contains(meta.Node, "$") || launcherHash(unit) != meta.UnitSHA256 {
		return false
	}
	root, err := launcherOpenDir(meta.Runtime.Snapshot, meta.Runtime.Snapshot, false)
	if err != nil {
		return false
	}
	defer root.Close()
	template, err := launcherManagedRead(root, "connectors/launcher/systemd/vecnet-launcher-profile.service.in")
	if err != nil {
		return false
	}
	legacy, err := launcherUnitWith(template, meta.Runtime, meta.ConfigPath, meta.VecnetConfig, meta.Home, meta.Path, true)
	return err == nil && bytes.Equal(unit, []byte(legacy))
}

type launcherRepairTarget struct {
	Meta                        launcherManaged
	Raw, Manifest, Unit, Binary []byte
	Files                       map[string][]byte
}

// The bytes must be those of the running image, whose embedded assets go with
// them. Linux reads that image itself, wherever it lies and also once a package
// manager has replaced its path. Windows has only the path: pin the inode, compare
// it with the running image and defer when a package changed the path again.
var launcherCurrentBinary = func() ([]byte, error) {
	if runtime.GOOS == "linux" {
		return os.ReadFile("/proc/self/exe")
	}
	if runtime.GOOS != "windows" {
		return nil, errors.New("managed launcher repair requires Linux/systemd or Windows Task Scheduler")
	}
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	parent, err := launcherOpenDir(filepath.Dir(executable), "", false)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	info, err := parent.Lstat(filepath.Base(executable))
	if err != nil {
		return nil, err
	}
	if err = launcherCheckInfo(parent, filepath.Base(executable), info, false, false); err != nil {
		return nil, err
	}
	file, err := parent.Open(filepath.Base(executable))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	pinned, err := file.Stat()
	if err != nil {
		return nil, err
	}
	running, err := launcherRunningExecutable()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, pinned) || !os.SameFile(pinned, running) {
		return nil, errors.New("running executable pathname changed; retry using the installed CLI")
	}
	return io.ReadAll(file)
}

func launcherDesired(old launcherManaged) (launcherRepairTarget, error) {
	target := launcherRepairTarget{Meta: old}
	files, digest, err := launcherAssets("embedded")
	if err != nil {
		return target, err
	}
	target.Files = files
	target.Binary, err = launcherCurrentBinary()
	if err != nil {
		return target, err
	}
	target.Meta.Version = localSoftwareVersion()
	target.Meta.BinarySHA256 = launcherHash(target.Binary)
	target.Meta.Assets = map[string]string{}
	for name, raw := range files {
		target.Meta.Assets[name] = launcherHash(raw)
	}
	snapshot := filepath.Join(old.DataPath, "snapshots", digest)
	target.Meta.Runtime = launcherRuntime(target.Meta, snapshot)
	target.Manifest = launcherManagedJSON(target.Meta.Runtime)
	target.Meta.ManifestSHA256 = launcherHash(target.Manifest)
	unit, err := launcherUnit(files["connectors/launcher/systemd/vecnet-launcher-profile.service.in"], target.Meta.Runtime, old.ConfigPath, old.VecnetConfig, old.Home, old.Path)
	if err == nil {
		// A later version can need more for the same PATH.
		err = launcherTaskFits(unit)
	}
	if err != nil {
		return target, err
	}
	target.Unit = []byte(unit)
	target.Meta.UnitSHA256 = launcherHash(target.Unit)
	target.Raw = launcherManagedJSON(target.Meta)
	return target, nil
}

// Immutable receipt files are published under the profile lock.
func launcherImmutable(root *launcherRoot, name string, raw []byte, mode fs.FileMode) error {
	validate := func() error {
		got, e := launcherReadOwned(root, name, true)
		if e != nil {
			return e
		}
		info, e := root.Lstat(name)
		if e != nil {
			return e
		}
		if !bytes.Equal(got, raw) || launcherCheckMode(root, name, info, mode) != nil {
			return errors.New("immutable launcher file changed")
		}
		return nil
	}
	if _, err := root.Lstat(name); err == nil {
		return validate()
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp := launcherTempName(launcherImmutableTemp)
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	_, err = f.Write(raw)
	if err == nil {
		err = launcherSetMode(f, mode)
	}
	if err == nil {
		err = platform.SyncFile(f)
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if _, e := root.Lstat(name); e == nil {
		return validate()
	} else if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	if err = root.Rename(tmp, name); err != nil {
		return err
	}
	if err = validate(); err != nil {
		return err
	}
	return launcherSyncDir(root)
}
func launcherSyncSnapshot(path string) error {
	root, err := launcherOpenDir(path, path, false)
	if err != nil {
		return err
	}
	defer root.Close()
	dirs := []string{}
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			dirs = append(dirs, name)
			return nil
		}
		var f *os.File
		var e error
		if runtime.GOOS == "windows" {
			f, e = root.OpenFile(name, os.O_RDWR, 0)
		} else {
			f, e = root.Open(name)
		}
		if e != nil {
			return e
		}
		e = platform.SyncFile(f)
		f.Close()
		return e
	})
	if err != nil {
		return err
	}
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	for _, dir := range dirs {
		f, e := root.Open(dir)
		if e != nil {
			return e
		}
		e = platform.SyncDir(f)
		f.Close()
		if e != nil {
			return e
		}
	}
	return nil
}
func launcherStage(target launcherRepairTarget) error {
	snapshots, err := launcherOpenDir(filepath.Dir(target.Meta.Runtime.Snapshot), target.Meta.DataPath, true)
	if err != nil {
		return err
	}
	defer snapshots.Close()
	if err = launcherSnapshot(snapshots, filepath.Base(target.Meta.Runtime.Snapshot), target.Files); err != nil {
		return err
	}
	if err = launcherSyncSnapshot(target.Meta.Runtime.Snapshot); err != nil {
		return err
	}
	if err = launcherSyncDir(snapshots); err != nil {
		return err
	}
	if err = launcherStageBinary(target); err != nil {
		return err
	}
	if err = launcherSyncStaged(target.Meta); err != nil {
		return err
	}
	return launcherValidateSoftware(target.Meta)
}

// launcherSyncStaged persists newly created directory entries all the way to the
// data boundary.
func launcherSyncStaged(meta launcherManaged) error {
	for _, path := range []string{filepath.Dir(filepath.Dir(meta.Runtime.VecnetBin)), meta.DataPath, filepath.Dir(meta.DataPath)} {
		root, e := launcherOpenDir(path, "", false)
		if e != nil {
			return e
		}
		e = launcherSyncDir(root)
		root.Close()
		if e != nil {
			return e
		}
	}
	return nil
}

// Publish the entire digest directory atomically. An interrupted stage leaves
// only an unreferenced temporary directory, never a partial executable target.
func launcherStageBinary(target launcherRepairTarget) error {
	parentPath := filepath.Dir(filepath.Dir(target.Meta.Runtime.VecnetBin))
	parent, err := launcherOpenDir(parentPath, target.Meta.DataPath, true)
	if err != nil {
		return err
	}
	defer parent.Close()
	name := filepath.Base(filepath.Dir(target.Meta.Runtime.VecnetBin))
	validate := func() error {
		dir, e := launcherOpenDir(filepath.Join(parentPath, name), target.Meta.DataPath, false)
		if e != nil {
			return e
		}
		defer dir.Close()
		entries, e := fs.ReadDir(dir.FS(), ".")
		if e != nil {
			return e
		}
		if len(entries) != 1 || entries[0].Name() != platform.Exe("vecnet") {
			return fmt.Errorf("unexpected content in %s; remove that directory and try again", dir.Name())
		}
		raw, e := launcherReadOwned(dir, platform.Exe("vecnet"), true)
		if e != nil {
			return e
		}
		info, e := dir.Lstat(platform.Exe("vecnet"))
		if e != nil {
			return e
		}
		if !bytes.Equal(raw, target.Binary) || launcherCheckMode(dir, platform.Exe("vecnet"), info, 0o500) != nil {
			return fmt.Errorf("the private CLI in %s was changed; remove that directory and try again", dir.Name())
		}
		return nil
	}
	if _, e := parent.Lstat(name); e == nil {
		// Its time is that of its last use, by which old copies are removed.
		now := time.Now()
		_ = parent.Chtimes(name, now, now)
		return validate()
	} else if !errors.Is(e, os.ErrNotExist) {
		return e
	}
	tmp := launcherTempName(launcherCopyTemp)
	if err = parent.Mkdir(tmp, 0o700); err != nil {
		return err
	}
	defer parent.RemoveAll(tmp)
	staging, err := parent.OpenRoot(tmp)
	if err != nil {
		return err
	}
	err = launcherDurableWrite(staging, platform.Exe("vecnet"), target.Binary, 0o500)
	staging.Close()
	if err != nil {
		return err
	}
	if err = parent.Rename(tmp, name); err != nil {
		if _, e := parent.Lstat(name); e != nil {
			return err
		}
	}
	if err = validate(); err != nil {
		return err
	}
	return launcherSyncDir(parent)
}

func launcherPublishCAS(root *launcherRoot, name string, old, new []byte) error {
	current, err := launcherManagedRead(root, name)
	if err != nil {
		return err
	}
	if bytes.Equal(current, new) {
		return nil
	}
	changed := errors.New("launcher publication changed; preserve file and inspect pending repair")
	if !bytes.Equal(current, old) {
		return changed
	}
	return launcherDurableWriteIf(root, name, new, 0o600, platform.Unchanged(filepath.Join(root.Name(), name), old, true, changed))
}

// launcherRepairedFrom reports that current is what a repair made of the recorded
// generation. vecnet 0.2.8 repaired the launcher but did not record that while
// something else in the project could not be repaired.
func launcherRepairedFrom(recorded, current []byte) bool {
	var before, after launcherManaged
	if launcherDecode(recorded, &before) != nil || launcherDecode(current, &after) != nil {
		return false
	}
	snapshot := filepath.Join(after.DataPath, "snapshots", filepath.Base(after.Runtime.Snapshot))
	if after.Runtime != launcherRuntime(after, snapshot) {
		return false
	}
	after.Version, after.BinarySHA256, after.Assets, after.Runtime = before.Version, before.BinarySHA256, before.Assets, before.Runtime
	after.ManifestSHA256, after.UnitSHA256 = before.ManifestSHA256, before.UnitSHA256
	return reflect.DeepEqual(before, after)
}

// launcherCopyTemp starts the name of a copy that is being made or removed.
const launcherCopyTemp = ".cli-"

// launcherPrivateBinary is where the CLI with this digest is kept for launchers.
func launcherPrivateBinary(data, digest string) string {
	return filepath.Join(data, "bin", digest, platform.Exe("vecnet"))
}

// launcherRuntime is where a repair puts the software that meta describes.
func launcherRuntime(meta launcherManaged, snapshot string) launcherInstall {
	return launcherInstall{Node: meta.Node, Entry: filepath.Join(snapshot, "connectors", "launcher", "src", "main.ts"), VecnetBin: launcherPrivateBinary(meta.DataPath, meta.BinarySHA256), Source: "embedded", Snapshot: snapshot}
}

// launcherInstallCommand installs the launcher again with what was chosen for it.
func launcherInstallCommand(meta launcherManaged, start bool) string {
	said := ""
	word := func(value, instead string) string {
		quoted, missing := commandWord(value, instead)
		if shellOS == "windows" {
			said += missing
		}
		return quoted
	}
	command := "vecnet --net " + word(meta.Profile, "PROFILE") + " launcher install --write"
	if start {
		command += " --start"
	}
	if _, err := os.Stat(meta.Node); err == nil {
		command += " --node " + word(meta.Node, "NODE")
	}
	if !meta.SourceDefault {
		command += " --source " + word(meta.Source, "SOURCE")
	}
	if !meta.PublicBinDefault {
		command += " --vecnet-bin " + word(meta.PublicBin, "VECNET")
	}
	if said != "" {
		command += " (" + strings.TrimPrefix(said, "; ") + ")"
	}
	return command
}

var errLauncherKept = errors.New("launcher belongs to a build that automatic repair may not replace")

// errLauncherLeft reports a project that the installed launcher does not have.
var errLauncherLeft = errors.New("project is no longer in the launcher")

// repairLauncherArtifactFor never writes the registry. MAIN owns the per-project
// registry CAS and only receives a refreshed artifact after verification.
// An automatic call returns errLauncherKept, and the row of the launcher that is
// there, for the launcher of another build. errLauncherLeft means that nothing
// here is about the project any more.
func (a *app) repairLauncherArtifactFor(projectRoot string, artifact localArtifact, automatic bool) (done localArtifact, err error) {
	done = artifact
	defer func() {
		var deferred *launcherDeferredError
		if err != nil && err != errLauncherKept && err != errLauncherLeft && !errors.As(err, &deferred) {
			err = fmt.Errorf("managed launcher upgrade pending: %w", err)
		}
	}()
	ctx := a.localRegistryContext()
	if err = ctx.Err(); err != nil {
		return done, err
	}
	if artifact.Kind != "launcher-profile" || artifact.Schema != 1 || !localRegistryHash(artifact.Hash) || !localRegistryPath(artifact.Path) || filepath.Base(artifact.Path) != "managed.json" {
		return done, errors.New("missing/legacy launcher ownership; run launcher install --write explicitly")
	}
	root, err := launcherOpenDir(filepath.Dir(artifact.Path), filepath.Dir(artifact.Path), false)
	if err != nil {
		return done, err
	}
	defer root.Close()
	if err = launcherValidateLock(root, "install.json.lock", false); err != nil {
		return done, err
	}
	lock, err := root.OpenFile("install.json.lock", os.O_RDWR, 0)
	if err != nil {
		return done, err
	}
	defer lock.Close()
	info, err := lock.Stat()
	if err != nil {
		return done, err
	}
	if err = launcherCheckFile(lock, false, true); err != nil {
		return done, err
	}
	pinned, err := root.Lstat("install.json.lock")
	if err != nil || !os.SameFile(info, pinned) {
		return done, errors.New("launcher lock changed")
	}
	for {
		if err = ctx.Err(); err != nil {
			return done, err
		}
		var held bool
		held, err = launcherTryLock(lock)
		if err != nil {
			return done, err
		}
		if held {
			break
		}
		if !sleepCtx(ctx, 10*time.Millisecond) {
			return done, ctx.Err()
		}
	}
	lockNow, e := root.Lstat("install.json.lock")
	if e != nil || !os.SameFile(info, lockNow) {
		return done, errors.New("launcher lock changed while waiting")
	}
	current, err := launcherManagedRead(root, "managed.json")
	if err != nil {
		return done, err
	}
	foreign := func(meta launcherManaged) bool {
		return automatic && !(localBuildReplaceable(meta.Version) && (meta.Version != localSoftwareVersion() || !localOtherBinary(meta.BinarySHA256)))
	}
	keeps := func(raw []byte, meta launcherManaged) bool {
		if !foreign(meta) {
			return false
		}
		done.Hash, done.Version = launcherHash(raw), meta.Version
		return true
	}
	// The record of a project that was taken out of the launcher still names the
	// generation that had it, so what is installed now decides.
	again := ""
	var installed launcherManaged
	if launcherDecode(current, &installed) == nil && launcherValidateMetadata(installed, artifact.Path) == nil {
		if !launcherHasProject(installed.ProjectRoots, projectRoot) {
			if keeps(current, installed) {
				return done, errLauncherKept
			}
			return done, errLauncherLeft
		}
		again = "; review the launcher, then run " + launcherInstallCommand(installed, false)
	}
	var intent *launcherRepairIntent
	pending, e := launcherManagedRead(root, "repair-pending.json")
	if e == nil {
		intent = &launcherRepairIntent{}
		if err = launcherDecode(pending, intent); err != nil {
			return done, err
		}
		if intent.Schema != 1 && intent.Schema != 2 || intent.Checksum != intent.checksum() {
			return done, errors.New("corrupt launcher repair intent; inspect before retry")
		}
		var next launcherManaged
		if err = launcherDecode(intent.NewMetadata, &next); err != nil {
			return done, err
		}
		if foreign(next) {
			return done, errLauncherKept
		}
		if intent.Schema == 1 {
			// It does not tell a failed restart from a stop by the user. Those versions
			// kept an intent mostly for the first, and started the launcher again. On
			// Windows it can also have ended for good, which systemd shows as failed.
			intent.Restarting = intent.WasActive && runtime.GOOS != "windows"
		}
		if again != "" && bytes.Equal(current, intent.NewMetadata) {
			// The record comes last, so that repair had only its intent left to remove.
			if err = root.Remove("repair-pending.json"); err != nil {
				return done, err
			}
			if err = launcherSyncDir(root); err != nil {
				return done, err
			}
			intent = nil
		}
	} else if !errors.Is(e, os.ErrNotExist) {
		return done, e
	}
	baseline := current
	if launcherHash(current) != artifact.Hash {
		if intent != nil && launcherHash(intent.OldMetadata) == artifact.Hash {
			baseline = intent.OldMetadata
		} else {
			history, e := launcherOpenDir(filepath.Join(filepath.Dir(artifact.Path), "repair-history"), filepath.Dir(artifact.Path), false)
			if e != nil {
				return done, errors.New("managed metadata hash changed" + again)
			}
			baseline, e = launcherManagedRead(history, artifact.Hash+".json")
			history.Close()
			if e != nil || launcherHash(baseline) != artifact.Hash {
				return done, errors.New("managed metadata hash changed; no exact generation receipt" + again)
			}
			// Without this the launcher of such a project could never be upgraded.
			// Everything on disk is checked against what is found here.
			if launcherRepairedFrom(baseline, current) {
				baseline = current
			}
		}
	}
	var meta launcherManaged
	if err = launcherDecode(baseline, &meta); err != nil {
		return done, err
	}
	if err = launcherValidateMetadata(meta, artifact.Path); err != nil {
		return done, err
	}
	if keeps(baseline, meta) {
		return done, errLauncherKept
	}
	if again == "" {
		installed = meta // What is on disk cannot be read as a launcher.
	}
	if !launcherHasProject(meta.ProjectRoots, projectRoot) {
		return done, errors.New("project root is not enrolled in this managed launcher" + again)
	}
	resolved, e := localRegistryCanonical(projectRoot)
	if e != nil || resolved != projectRoot {
		return done, errors.New("managed project root moved or became a symlink")
	}
	target, err := launcherDesired(meta)
	if err != nil {
		return done, err
	}
	// Explicit source selection pins user code. Only an installed inventory
	// identical to this embedded bundle can be adopted without replacing it.
	if !meta.SourceDefault && !reflect.DeepEqual(meta.Assets, target.Meta.Assets) {
		return done, errors.New("explicit launcher source differs from bundled runtime; preserve custom code and reinstall explicitly to change source")
	}

	var old launcherManaged
	var oldRaw []byte
	next := target.Meta // what the pending repair was to install
	superseded := intent != nil && (!bytes.Equal(intent.NewMetadata, target.Raw) || !bytes.Equal(intent.NewUnit, target.Unit) || !bytes.Equal(intent.NewManifest, target.Manifest))
	if superseded {
		// Its files are taken back below, so they must be exactly what a repair of
		// the installed launcher writes. A decode into the copy above would write into
		// the asset map that it shares with target.
		next = launcherManaged{}
		if err = launcherDecode(intent.NewMetadata, &next); err != nil {
			return done, err
		}
		if !bytes.Equal(current, intent.OldMetadata) || !bytes.Equal(baseline, current) || !launcherRepairedFrom(intent.OldMetadata, intent.NewMetadata) || launcherHash(intent.NewUnit) != next.UnitSHA256 || launcherHash(intent.NewManifest) != next.ManifestSHA256 {
			return done, fmt.Errorf("an earlier upgrade was not finished; review the launcher, then run %s", launcherInstallCommand(installed, intent.WasActive))
		}
	}
	if intent != nil {
		if err = launcherDecode(intent.OldMetadata, &old); err != nil {
			return done, err
		}
		if err = launcherValidateMetadata(old, artifact.Path); err != nil {
			return done, err
		}
		if regenerated, e := launcherDesired(old); !superseded && (e != nil || !bytes.Equal(regenerated.Raw, target.Raw)) {
			return done, errors.New("pending repair changed protected launcher identity")
		}
		if launcherHash(intent.OldUnit) != old.UnitSHA256 || launcherHash(intent.OldManifest) != old.ManifestSHA256 {
			return done, errors.New("corrupt pending original publications")
		}
		oldRaw = intent.OldMetadata
		if !bytes.Equal(current, oldRaw) && !bytes.Equal(current, target.Raw) {
			return done, fmt.Errorf("managed metadata changed during pending repair; review the launcher, then run %s", launcherInstallCommand(installed, intent.WasActive))
		}
	} else {
		old = meta
		oldRaw = baseline
		if !bytes.Equal(current, baseline) && !bytes.Equal(current, target.Raw) {
			return done, fmt.Errorf("managed metadata differs from verified target; review the launcher, then run %s (add --start to restart a running launcher, which ends its ACP sessions)", launcherInstallCommand(installed, false))
		}
	}
	config, err := launcherManagedRead(root, filepath.Base(meta.ConfigPath))
	if err != nil {
		return done, err
	}
	if launcherHash(config) != meta.ConfigSHA256 {
		return done, errors.New("launcher config changed; review and reinstall explicitly")
	}
	// mayRestart asks what a restart ends. From then on the launcher takes no new
	// job until this returns.
	var drain launcherDrainRequest
	defer drain.end()
	waited, unasked := false, "" // why it is restarted without a number
	mayRestart := func(state *launcherManagerState) error {
		pid := state.PID
		var start string
		if pid != 0 {
			start = procStart(pid)
		}
		if automatic {
			if err := launcherStillDeferred(root, target.Raw, pid, start); err != nil {
				return err
			}
		}
		for {
			asked := time.Now()
			says := drain.ask(config)
			if automatic {
				overdue, err := launcherDefer(root, target.Raw, says, pid, start)
				if overdue > 0 && !waited {
					waited = true
					says = drain.wait(ctx, config)
					if err := ctx.Err(); err != nil {
						return err
					}
					now, e := a.launcherManagerInspect(meta, true)
					if e != nil {
						return e
					}
					*state = now
					if now.Active != "active" {
						unasked = ""
						return nil
					}
					pid, start = now.PID, ""
					if pid != 0 {
						start = procStart(pid)
					}
					overdue, err = launcherDefer(root, target.Raw, says, pid, start)
				}
				if unasked = ""; overdue > 0 {
					unasked = says.why
					if overdue == launcherUnknownCap {
						unasked = launcherUnaskedCapPrefix + says.why
					}
				}
				return err
			}
			if a.launcherEnds == nil {
				return nil
			}
			if err := a.launcherEnds(meta, says); err != nil {
				return err
			}
			// The request can run out while the user thinks about it.
			if time.Since(asked) < launcherDrainRenew {
				return nil
			}
		}
	}
	save := func() error {
		intent.Schema = 2
		intent.Checksum = intent.checksum()
		return launcherDurableWrite(root, "repair-pending.json", launcherManagedJSON(intent), 0o600)
	}
	sayUnasked := func(version string) {
		if intent.Unasked != "" && a.repairUnasked != nil {
			why := fmt.Sprintf("for %.0f hours how many it has: %s", launcherUnknownLimit.Hours(), intent.Unasked)
			if rest, ok := strings.CutPrefix(intent.Unasked, launcherUnaskedCapPrefix); ok {
				why = fmt.Sprintf("for %.0f hours across restarts how many it has: %s", launcherUnknownCap.Hours(), rest)
			}
			a.repairUnasked(launcherUnasked{artifact.Path, version, intent.RestartAt, fmt.Sprintf("launcher %s was restarted on %s for its upgrade to %s, and it is not known which sessions that ended, because it had not said %s", meta.Profile, intent.RestartAt.Local().Format("2006-01-02 15:04"), version, why)})
		}
	}
	// restarted notes that the restart that intent began is over. said is set when it
	// brought the process that runs now.
	restarted := func(version string, said bool) {
		if said {
			sayUnasked(version)
		}
		intent.Restarting, intent.Unasked = false, ""
	}
	// Each reload can take a good part of the time for which one request holds.
	reload := func(intent *launcherRepairIntent) error {
		drain.renew()
		return a.launcherManagerReload(meta, intent)
	}
	unitRoot, err := launcherOpenDir(filepath.Dir(meta.UnitPath), filepath.Dir(meta.UnitPath), false)
	if err != nil {
		return done, err
	}
	defer unitRoot.Close()
	unit, err := launcherManagedRead(unitRoot, filepath.Base(meta.UnitPath))
	if err != nil {
		return done, err
	}
	manifest, err := launcherManagedRead(root, "install.json")
	if err != nil {
		return done, err
	}
	if intent == nil && bytes.Equal(current, target.Raw) {
		if !bytes.Equal(unit, target.Unit) || !bytes.Equal(manifest, target.Manifest) {
			return done, errors.New("installed launcher files changed")
		}
		if err = launcherValidateSoftware(target.Meta); err != nil {
			return done, err
		}
		state, e := a.launcherManagerInspect(target.Meta, false)
		if e != nil {
			return done, e
		}
		if !launcherManagerExec(state, target.Meta) {
			return done, errors.New("service executable differs from verified launcher")
		}
		if runtime.GOOS != "windows" && state.Enabled == "enabled" && state.Active != "active" && a.repairNote != nil {
			a.repairNote(fmt.Sprintf("launcher %s is enabled but not running; to start it, run %s", target.Meta.Profile, launcherInstallCommand(target.Meta, true)))
		}
		launcherPruneManagedTemps(root, unitRoot)
		done.Hash = launcherHash(target.Raw)
		done.Version = target.Meta.Version
		return done, nil
	}
	var metaLegacyNodeDollar, oldLegacyNodeDollar bool
	if intent == nil {
		if launcherHash(unit) != meta.UnitSHA256 || launcherHash(manifest) != meta.ManifestSHA256 {
			return done, fmt.Errorf("launcher unit or manifest changed; preserve custom installation; review the launcher, then run %s", launcherInstallCommand(installed, false))
		}
		var runtime launcherInstall
		if err = launcherDecode(manifest, &runtime); err != nil {
			return done, err
		}
		if runtime != meta.Runtime {
			return done, errors.New("launcher runtime metadata changed")
		}
		if metaLegacyNodeDollar, err = launcherValidateSoftwareWith(meta, true); err != nil {
			return done, err
		}
	} else {
		if (!bytes.Equal(unit, intent.OldUnit) && !bytes.Equal(unit, intent.NewUnit)) || (!bytes.Equal(manifest, intent.OldManifest) && !bytes.Equal(manifest, intent.NewManifest)) {
			return done, fmt.Errorf("the launcher unit or manifest changed during a pending repair; review the launcher, then run %s", launcherInstallCommand(installed, intent.WasActive))
		}
		if oldLegacyNodeDollar, err = launcherValidateSoftwareWith(old, true); err != nil {
			return done, err
		}
	}
	// Identity, intent checksum, exact old/new publications and original
	// software have been validated above. Enablement and command checks below
	// remain mandatory before resuming even a formerly-active failed service.
	// A release that does not stay up must not keep out the one that repairs it,
	// also when an earlier version recorded that release as done.
	recovering := intent != nil || selfupdate.Newer(localSoftwareVersion(), meta.Version)
	state, err := a.launcherManagerInspect(meta, recovering)
	if err != nil {
		return done, err
	}
	// The restart of an earlier pass has already brought the target.
	started := false
	if intent == nil {
		if !launcherManagerExecWith(state, meta, metaLegacyNodeDollar) {
			return done, errors.New("service executable differs from managed launcher")
		}
		if err = launcherStage(target); err != nil {
			return done, err
		}
		// Staging may take time; do not capture stale service intent.
		again, e := a.launcherManagerInspect(meta, recovering)
		if e != nil {
			return done, e
		}
		if again.Enabled != state.Enabled || (again.Active == "inactive") != (state.Active == "inactive") || !launcherManagerExecWith(again, meta, metaLegacyNodeDollar) {
			return done, errors.New("launcher manager state changed during staging")
		}
		state = again
		// A config edit or cooperating publication during staging is drift, not
		// permission to regenerate a customized installation.
		configNow, e := launcherManagedRead(root, filepath.Base(meta.ConfigPath))
		if e != nil {
			return done, e
		}
		unitNow, e := launcherManagedRead(unitRoot, filepath.Base(meta.UnitPath))
		if e != nil {
			return done, e
		}
		manifestNow, e := launcherManagedRead(root, "install.json")
		if e != nil {
			return done, e
		}
		metadataNow, e := launcherManagedRead(root, "managed.json")
		if e != nil {
			return done, e
		}
		if !bytes.Equal(configNow, config) || !bytes.Equal(unitNow, unit) || !bytes.Equal(manifestNow, manifest) || !bytes.Equal(metadataNow, baseline) {
			return done, errors.New("launcher files changed during staging; preserve installation")
		}
		if state.Active == "active" {
			if err = mayRestart(&state); err != nil {
				return done, err
			}
		}
		if err = ctx.Err(); err != nil {
			return done, err
		}
		intent = &launcherRepairIntent{OldMetadata: baseline, NewMetadata: target.Raw, OldManifest: manifest, NewManifest: target.Manifest, OldUnit: unit, NewUnit: target.Unit, WasActive: state.Active != "inactive", Enabled: state.Enabled}
		if err = save(); err != nil {
			return done, err
		}
	} else {
		if intent.Enabled != "enabled" && intent.Enabled != "disabled" {
			return done, errors.New("corrupt original enablement intent")
		}
		nextLegacyNodeDollar := superseded && launcherIsV030DollarUnit(next, intent.NewUnit)
		known := func() error {
			if !launcherManagerExecWith(state, old, oldLegacyNodeDollar) && !launcherManagerExecWith(state, next, nextLegacyNodeDollar) {
				return fmt.Errorf("the launcher service runs another program than the pending repair knows; review the launcher, then run %s", launcherInstallCommand(installed, intent.WasActive))
			}
			return nil
		}
		if err = known(); err != nil {
			return done, err
		}
		if err = launcherStage(target); err != nil {
			return done, err
		}
		// Meanwhile the manager may have started the launcher again.
		if state, err = a.launcherManagerInspect(meta, recovering); err != nil {
			return done, err
		}
		if err = known(); err != nil {
			return done, err
		}
		if !intent.WasActive && state.Active != "inactive" {
			// Its user has started it since, and from now on it counts as running. How long
			// the process before it had not said its number does not count for this one.
			_ = root.Remove(launcherDeferredFile)
			intent.WasActive = true
			if err = save(); err != nil {
				return done, err
			}
		}
		// A release that does not stay up is often turned off, which holds for the next.
		off := intent.WasActive && intent.Enabled == "enabled" && state.Enabled == "disabled" && (state.Active == "inactive" || state.Active == "failed")
		intent.Enabled = state.Enabled
		if off || intent.Schema == 1 && state.Active == "failed" {
			// Neither is started. Once a failed state is reset, only this still shows it.
			restarted("", false)
			if err = save(); err != nil {
				return done, err
			}
		}
		if intent.Restarting && state.Active != "inactive" && state.Active != "failed" {
			// That restart has started the launcher, or had not stopped it yet.
			restarted(next.Version, launcherRuns(state.PID, next))
			if err = save(); err != nil {
				return done, err
			}
		} else if intent.Unasked != "" {
			// A later pass that finds the launcher down cannot tell whether our restart
			// or a stop by the user ended it; no line is better than a wrong one.
			intent.Unasked = ""
			if err = save(); err != nil {
				return done, err
			}
		}
		started = !superseded && state.Active == "active" && launcherRuns(state.PID, target.Meta)
		if state.Active == "active" && !started {
			if err = mayRestart(&state); err != nil {
				return done, err
			}
			if (state.Active == "inactive" || state.Active == "failed") && state.Enabled != intent.Enabled {
				intent.Enabled = state.Enabled
				if err = save(); err != nil {
					return done, err
				}
			}
		}
		if superseded {
			if err = ctx.Err(); err != nil {
				return done, err
			}
			// Back to the original, from which this repair can begin. Until the new
			// intent is there, the old one still describes every file.
			back := launcherRepairIntent{OldManifest: intent.NewManifest, NewManifest: intent.OldManifest, OldUnit: intent.NewUnit, NewUnit: intent.OldUnit, WasActive: intent.WasActive, Enabled: intent.Enabled}
			if err = launcherPublishCAS(unitRoot, filepath.Base(meta.UnitPath), back.OldUnit, back.NewUnit); err != nil {
				return done, err
			}
			if err = launcherPublishCAS(root, "install.json", back.OldManifest, back.NewManifest); err != nil {
				return done, err
			}
			if err = reload(&back); err != nil {
				return done, err
			}
			intent = &launcherRepairIntent{OldMetadata: oldRaw, NewMetadata: target.Raw, OldManifest: intent.OldManifest, NewManifest: target.Manifest, OldUnit: intent.OldUnit, NewUnit: target.Unit, WasActive: intent.WasActive, Enabled: intent.Enabled, Restarting: intent.Restarting}
			if err = save(); err != nil {
				return done, err
			}
		}
	}
	if err = ctx.Err(); err != nil {
		return done, err
	}
	if err = launcherPublishCAS(unitRoot, filepath.Base(meta.UnitPath), intent.OldUnit, intent.NewUnit); err != nil {
		return done, err
	}
	if err = launcherPublishCAS(root, "install.json", intent.OldManifest, intent.NewManifest); err != nil {
		return done, err
	}
	if err = reload(intent); err != nil {
		return done, err
	}
	if intent.WasActive && !started {
		// The manager may have started it since, and then already with the new files.
		if state, err = a.launcherManagerInspect(meta, true); err != nil {
			return done, err
		}
		if started = state.Active == "active" && launcherRuns(state.PID, target.Meta); started {
			restarted("", false)
			intent.RestartAt = time.Time{}
		}
	}
	if intent.WasActive && state.Active == "active" && !started {
		// A job may have come in after all, when the steps above took long.
		if err = mayRestart(&state); err != nil {
			return done, err
		}
		if state.Active == "active" {
			if started = launcherRuns(state.PID, target.Meta); started {
				restarted("", false)
				intent.RestartAt = time.Time{}
			} else {
				intent.Unasked = unasked
			}
		} else if state.Active == "inactive" || state.Active == "failed" {
			changed := intent.Restarting || intent.Unasked != "" || intent.Enabled != state.Enabled
			restarted("", false)
			intent.Enabled = state.Enabled
			if changed {
				if err = save(); err != nil {
					return done, err
				}
			}
		}
	}
	// systemd shows a launcher as failed when it ended for good by itself, and when it
	// had to be killed at its stop. Its user may already run it by hand.
	failed := state.Active == "failed" && !intent.Restarting
	stopped := failed || state.Active == "inactive" && !intent.Restarting
	if intent.WasActive && !stopped {
		if !started || intent.RestartAt.IsZero() {
			intent.RestartAt, intent.Restarting = time.Now().UTC(), !started
			if err = save(); err != nil {
				return done, err
			}
		}
		if !started {
			if runtime.GOOS != "windows" && state.Failed {
				// Clear systemd's failed state and start-limit latch right before our
				// restart, after Restarting has been durably recorded above.
				if _, err = a.launcherManager("reset-failed", filepath.Base(target.Meta.UnitPath)); err != nil {
					return done, err
				}
			}
			var oldStart string
			if state.PID != 0 {
				oldStart = procStart(state.PID)
			}
			if err = a.launcherManagerRestart(target.Meta); err != nil {
				if launcherRestartCanceled(err, target.Meta) {
					// systemd cancels our restart job when somebody else stops the unit.
					restarted("", false)
					err = errors.Join(err, save())
				} else if now, e := a.launcherManagerInspect(target.Meta, true); e == nil {
					if state.Active == "active" && state.PID != 0 && now.Active == "active" && now.PID == state.PID && (oldStart == "" || procStart(now.PID) == oldStart) {
						// It still runs, and whoever stops or restarts it later is not this repair.
						restarted("", false)
						err = errors.Join(err, save())
					} else if state.Active == "active" && intent.Unasked != "" {
						// Only report an unasked restart when the old process is known to be gone.
						// When PID is 0 (Windows) and the task is still active, keep Restarting
						// and drop Unasked without a line, as on master.
						if now.Active != "active" || state.PID != 0 && now.PID != 0 {
							sayUnasked(target.Meta.Version)
						}
						intent.Unasked = ""
						err = errors.Join(err, save())
					}
				}
				return done, err
			}
			restarted(target.Meta.Version, true)
			if err = save(); err != nil {
				return done, err
			}
		}
		// The service manager is content as soon as the process exists.
		if err = a.launcherAwaitUp(target.Meta, config, intent.RestartAt, started); err != nil {
			return done, err
		}
	}
	if failed {
		if _, err = a.launcherManager("reset-failed", filepath.Base(meta.UnitPath)); err != nil {
			return done, err
		}
	}
	final, err := a.launcherManagerInspect(target.Meta, false)
	if err != nil {
		return done, err
	}
	wantActive := "active"
	if !intent.WasActive || stopped {
		wantActive = "inactive"
	}
	if final.Active != wantActive || final.Enabled != intent.Enabled || !launcherManagerExec(final, target.Meta) {
		return done, errors.New("launcher final service/software verification failed")
	}
	// Recheck exact files after manager actions, before advancing applied metadata.
	if config, err = launcherManagedRead(root, filepath.Base(meta.ConfigPath)); err != nil {
		return done, err
	}
	if launcherHash(config) != meta.ConfigSHA256 {
		return done, errors.New("launcher config changed during activation")
	}
	if unit, err = launcherManagedRead(unitRoot, filepath.Base(meta.UnitPath)); err != nil {
		return done, err
	}
	if !bytes.Equal(unit, target.Unit) {
		return done, errors.New("launcher unit changed during activation")
	}
	if manifest, err = launcherManagedRead(root, "install.json"); err != nil {
		return done, err
	}
	if !bytes.Equal(manifest, target.Manifest) {
		return done, errors.New("launcher manifest changed during activation")
	}
	if err = launcherValidateSoftware(target.Meta); err != nil {
		return done, err
	}
	history, err := launcherOpenDir(filepath.Join(filepath.Dir(artifact.Path), "repair-history"), filepath.Dir(artifact.Path), true)
	if err != nil {
		return done, err
	}
	err = launcherImmutable(history, launcherHash(oldRaw)+".json", oldRaw, 0o600)
	history.Close()
	if err != nil {
		return done, err
	}
	if err = launcherSyncDir(root); err != nil {
		return done, err
	}
	if err = ctx.Err(); err != nil {
		return done, err
	}
	if err = launcherPublishCAS(root, "managed.json", oldRaw, target.Raw); err != nil {
		return done, err
	}
	if err = root.Remove("repair-pending.json"); err != nil {
		return done, err
	}
	if err = launcherSyncDir(root); err != nil {
		return done, err
	}
	_ = root.Remove(launcherDeferredFile)
	if a.repairNote != nil {
		switch {
		case failed || intent.WasActive && stopped:
			why := "was stopped or ended while its upgrade to %s was pending, so it stays stopped"
			if failed {
				why = "is stopped, and its upgrade to %s did not start it, because it had failed or was killed at its stop; `journalctl --user -u " + filepath.Base(meta.UnitPath) + "` says why"
			}
			a.repairNote(fmt.Sprintf("launcher %s "+why+"; to start it, run %s", meta.Profile, target.Meta.Version, launcherInstallCommand(target.Meta, true)))
		case runtime.GOOS != "windows" && final.Enabled == "enabled" && final.Active != "active":
			a.repairNote(fmt.Sprintf("launcher %s is enabled but not running; to start it, run %s", meta.Profile, launcherInstallCommand(target.Meta, true)))
		}
	}
	launcherPruneManagedTemps(root, unitRoot)
	launcherPruneBinaries(ctx, target.Meta, old.BinarySHA256)
	done.Hash = launcherHash(target.Raw)
	done.Version = target.Meta.Version
	return done, nil
}

func launcherPruneManagedTemps(root, unitRoot *launcherRoot) {
	launcherPruneTempFiles(root, launcherManagedTemp, ".managed-")
	if history, err := root.OpenRoot("repair-history"); err == nil {
		launcherPruneTempFiles(history, launcherImmutableTemp, ".immutable-")
		history.Close()
	}
	if unitRoot != nil && unitRoot.Name() != root.Name() {
		// Shared systemd user unit directory: remove only files carrying vecnet's own prefix.
		launcherPruneTempFiles(unitRoot, launcherManagedTemp)
	}
}

func launcherHasProject(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

// dropLocalLauncher takes the launcher out of the record of a project that is no
// longer in it, unless an installation has added the project again meanwhile. That
// writes its own record first, so an equal row does not hide it.
func (a *app) dropLocalLauncher(root string, seen localArtifact) error {
	return a.updateLocalProject(root, func(p *localProject) error {
		var now launcherManaged
		if raw, err := launcherReadPath(seen.Path, true); err == nil && launcherDecode(raw, &now) == nil && launcherHasProject(now.ProjectRoots, root) {
			return nil
		}
		p.Artifacts = slices.DeleteFunc(p.Artifacts, func(art localArtifact) bool { return sameLocalArtifact(seen, art) })
		return nil
	})
}
