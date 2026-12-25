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
	"strconv"
	"strings"
	"time"

	"github.com/XertroV/vecnet/internal/platform"
)

// The hook installers keep a lock and backups per target in the private state
// directory. The names hold a hash of the resolved target.

// hookNewestBackups is how many backups of a target are kept beside the first.
const hookNewestBackups = 4

func hookStateName(kind, target string) string {
	if runtime.GOOS == "windows" {
		target = strings.ToLower(target) // a missing file has no spelling of its own yet
	}
	return "hook-" + kind + "-" + hookDigest([]byte(target))[:32]
}

// hookTarget resolves the links in path, also while the file or its directory is
// missing: every spelling of one file must lead to one lock and one set of backups.
func hookTarget(path string) (string, error) {
	target, err := canonicalLocalSetupPath(path)
	// Windows denies access to a file at the moment another process replaces it.
	for wait := time.Millisecond; runtime.GOOS == "windows" && errors.Is(err, os.ErrPermission) && wait <= platform.BusyLimit/2; wait *= 2 {
		time.Sleep(wait)
		target, err = canonicalLocalSetupPath(path)
	}
	if err == nil {
		return target, nil
	}
	if st, e := os.Lstat(path); e == nil && st.Mode()&os.ModeSymlink != 0 {
		if _, e := os.Stat(path); errors.Is(e, os.ErrNotExist) {
			return "", fmt.Errorf("hook install: %s is a symlink to a file that does not exist; create that file or remove the link", path)
		}
	}
	return "", fmt.Errorf("hook install: cannot resolve %s: %w", path, err)
}

func (a *app) hookStateHome() (string, error) {
	home := platform.Home(a.getenv)
	if !filepath.IsAbs(home) {
		return "", usageErr("hook install: --write needs a home directory for its lock and backups (~/.local/state/vecnet); set HOME to an absolute path and run the command again")
	}
	return localRegistryCanonical(filepath.Clean(home))
}

// hookStateDirectory opens the directory of the backups. It refuses one that
// others can access.
func (a *app) hookStateDirectory(create bool) (*os.File, error) {
	home, err := a.hookStateHome()
	if err != nil {
		return nil, err
	}
	dir, err := localRegistryOpen(home, create)
	var unsafe *localUnsafeStateError
	if err != nil && !errors.As(err, &unsafe) && (create || !errors.Is(err, os.ErrNotExist)) {
		err = fmt.Errorf("cannot use %s, which must be your own directory and not a link: %w", filepath.Join(home, ".local", "state", "vecnet", "projects"), err)
	}
	return dir, err
}

// lockHookTarget keeps other installers from target. The lock file is empty, so
// other than for a backup it does not matter who can access its directory.
func (a *app) lockHookTarget(target string) (func(), error) {
	home, err := a.hookStateHome()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(home, ".local", "state", "vecnet", "projects")
	if err := platform.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("hook install: cannot create the lock for %s: %w", target, err)
	}
	unlock, err := lockPath(a.localRegistryContext(), filepath.Join(dir, hookStateName("target", target)+".lock"))
	if err != nil {
		return nil, fmt.Errorf("hook install: cannot lock %s: %w", target, err)
	}
	return unlock, nil
}

// lockCodexTarget also takes the lock beside the target, the only one that vecnet
// up to 0.2.8 knows. Taking it second leaves at most one process of this version
// waiting for it.
func (a *app) lockCodexTarget(target string) (func(), error) {
	unlock, err := a.lockHookTarget(target)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(filepath.Dir(target), 0755); err == nil {
		var old func()
		if old, err = lockPath(a.localRegistryContext(), target+".vecnet.lock"); err == nil {
			return func() { old(); unlock() }, nil
		}
	}
	unlock()
	return nil, err
}

type hookBackupFile struct {
	number int
	name   string
}

// hookBackupFiles lists the backups of target in dir, the oldest first.
func hookBackupFiles(dir, target string) ([]hookBackupFile, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var backups []hookBackupFile
	for _, entry := range entries {
		rest, ours := strings.CutPrefix(entry.Name(), hookStateName("backup", target)+"-")
		digits, json := strings.CutSuffix(rest, ".json")
		if number, err := strconv.Atoi(digits); ours && json && err == nil {
			backups = append(backups, hookBackupFile{number, entry.Name()})
		}
	}
	slices.SortFunc(backups, func(a, b hookBackupFile) int { return a.number - b.number })
	return backups, nil
}

// saveCodexHookBackup stores a backup and returns its path. The caller holds the
// target's lock.
func (a *app) saveCodexHookBackup(backup codexHookBackup) (string, error) {
	raw, err := json.MarshalIndent(backup, "", "  ")
	if err != nil {
		return "", err
	}
	dir, err := a.hookStateDirectory(true)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	backups, err := hookBackupFiles(dir.Name(), backup.Target)
	if err != nil {
		return "", err
	}
	number := 1
	if len(backups) > 0 {
		number = backups[len(backups)-1].number + 1
	}
	name := fmt.Sprintf("%s-%06d.json", hookStateName("backup", backup.Target), number)
	if err := localRegistryAtomic(dir, name, raw); err != nil {
		return "", err
	}
	return filepath.Join(dir.Name(), name), nil
}

// pruneCodexHookBackups keeps the newest backups of target and the first that has
// more in it than today's handlers: when hooks change often, only that one still
// holds the user's file as it was. A backup that cannot be read stays.
func (a *app) pruneCodexHookBackups(target string) {
	dir, err := a.hookStateDirectory(false)
	if err != nil {
		return
	}
	defer dir.Close()
	backups, err := hookBackupFiles(dir.Name(), target)
	if err != nil {
		return
	}
	first := false
	for _, file := range backups[:max(0, len(backups)-hookNewestBackups)] {
		backup, err := readCodexHookBackup(dir, file.name)
		if err != nil {
			continue
		}
		if !first && (!backup.Existed || !onlySharedCodexHooks(backup.Before)) {
			first = true
			continue
		}
		_ = os.Remove(filepath.Join(dir.Name(), file.name))
	}
}

func readCodexHookBackup(dir *os.File, name string) (codexHookBackup, error) {
	f, err := localRegistryFile(dir, name, os.O_RDONLY)
	if err != nil {
		return codexHookBackup{}, err
	}
	defer f.Close()
	raw, err := io.ReadAll(f)
	if err != nil {
		return codexHookBackup{}, err
	}
	return parseCodexHookBackup(raw)
}

func parseCodexHookBackup(raw []byte) (codexHookBackup, error) {
	var backup codexHookBackup
	if _, err := parseJSONNode(raw); err != nil {
		return backup, fmt.Errorf("invalid hook backup: %w", err)
	}
	if json.Unmarshal(raw, &backup) != nil || backup.Version != 1 || backup.Mode > 0777 {
		return backup, errors.New("invalid hook backup")
	}
	return backup, nil
}

// onlySharedCodexHooks reports that raw has nothing but the handlers that an
// installation writes today. Those of older versions named the user's profile.
func onlySharedCodexHooks(raw []byte) bool {
	root, err := parseJSONNode(raw)
	if err != nil || root.kind != '{' || len(root.keys) != 1 {
		return false
	}
	hooks := root.member("hooks")
	if hooks == nil || hooks.kind != '{' {
		return false
	}
	handlers := 0
	for _, groups := range hooks.vals {
		for _, group := range groups.vals {
			list := group.member("hooks")
			if list == nil || list.kind != '[' || len(list.vals) == 0 {
				return false
			}
			handlers += len(list.vals)
		}
	}
	owners := codexHookOwners(raw, "vecnet")
	return handlers > 0 && len(owners) == handlers && !slices.ContainsFunc(owners, func(o codexHookOwner) bool { return !o.current })
}

// oldCodexHookBackups counts the backups that vecnet up to 0.2.8 left beside target.
func oldCodexHookBackups(target string) int {
	entries, _ := os.ReadDir(filepath.Dir(target))
	count := 0
	for _, entry := range entries {
		if entry.Type().IsRegular() && strings.HasPrefix(entry.Name(), filepath.Base(target)+".vecnet-backup-") {
			count++
		}
	}
	return count
}

// codexHookRollback marks a hooks file that the user restored from a backup. Only
// an explicit installation writes to it again. The inventory cannot hold the mark:
// earlier versions refuse fields that they do not know.
type codexHookRollback struct {
	Version      int       `json:"version"`
	Target       string    `json:"target"`
	RolledBackAt time.Time `json:"rolled_back_at"`
}

var errHooksRolledBack = errors.New("hooks were rolled back, so only an explicit installation writes them again")

func readCodexHookRollback(dir *os.File, name string) (codexHookRollback, error) {
	var mark codexHookRollback
	f, err := localRegistryFile(dir, name, os.O_RDONLY)
	if err != nil {
		return mark, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 64<<10))
	if err != nil {
		return mark, err
	}
	if json.Unmarshal(raw, &mark) != nil || mark.Version != 1 || hookStateName("rollback", mark.Target)+".json" != name {
		return mark, errors.New("invalid content")
	}
	return mark, nil
}

// codexHooksRolledBack reports that path is marked. A mark that cannot be read
// protects nothing; repair names it.
func (a *app) codexHooksRolledBack(path string) bool {
	target, err := hookTarget(path)
	if err != nil {
		return false
	}
	dir, err := a.localRegistryDirectory(false)
	if err != nil {
		return false
	}
	defer dir.Close()
	_, err = readCodexHookRollback(dir, hookStateName("rollback", target)+".json")
	return err == nil
}

// markCodexHookRollback marks target. The caller holds its lock and calls undo when
// the rollback fails.
func (a *app) markCodexHookRollback(target string) (undo func(), err error) {
	marked := a.codexHooksRolledBack(target)
	dir, err := a.hookStateDirectory(true)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	name := hookStateName("rollback", target) + ".json"
	if err := localRegistryAtomic(dir, name, mustLocalJSON(codexHookRollback{Version: 1, Target: target, RolledBackAt: time.Now().UTC()})); err != nil {
		return nil, err
	}
	return func() {
		if !marked {
			_ = removeHookState(filepath.Join(dir.Name(), name))
		}
	}, nil
}

// removeHookState deletes a state file. Windows refuses that while another
// process reads the file.
func removeHookState(path string) error {
	err := os.Remove(path)
	for wait := time.Millisecond; platform.Busy(err) && wait <= platform.BusyLimit/2; wait *= 2 {
		time.Sleep(wait)
		err = os.Remove(path)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// clearCodexHookRollback ends the effect of a rollback after an explicit installation.
func (a *app) clearCodexHookRollback(target string) {
	dir, err := a.hookStateDirectory(false)
	if err != nil {
		return
	}
	defer dir.Close()
	mark := filepath.Join(dir.Name(), hookStateName("rollback", target)+".json")
	if err := removeHookState(mark); err != nil {
		a.warn("hooks are installed, but %s still counts as rolled back, so vecnet will not keep it up to date; delete %s (%v)", target, mark, err)
	}
}

// codexHookRollbacks lists the marked files, and says which marks cannot be read.
func (a *app) codexHookRollbacks() (targets, damaged []string, err error) {
	dir, err := a.localRegistryDirectory(false)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	defer dir.Close()
	entries, err := os.ReadDir(dir.Name())
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "hook-rollback-") {
			continue
		}
		mark, err := readCodexHookRollback(dir, entry.Name())
		if err == nil {
			targets = append(targets, mark.Target)
		} else if !errors.Is(err, os.ErrNotExist) {
			damaged = append(damaged, "the record of a hook rollback, "+filepath.Join(dir.Name(), entry.Name())+", cannot be read ("+err.Error()+") and has no effect; delete it, and repeat the rollback if repair installed hooks again")
		}
	}
	return targets, damaged, nil
}

// rolledBackHooks says what keeps vecnet from target and how to end that.
func rolledBackHooks(target string) string {
	return target + " was rolled back, so its hooks are left alone; to install them again, run `" + codexHookInstallCommand(target) + "`"
}

// dropLocalHooks takes hooks files out of every project that lists them.
func (a *app) dropLocalHooks(targets []string) error {
	if len(targets) == 0 {
		return nil
	}
	return a.mutateLocalRegistry(false, func(doc *localRegistryDocument) error {
		for i := range doc.Projects {
			p := &doc.Projects[i]
			listed := len(p.Artifacts)
			p.Artifacts = slices.DeleteFunc(p.Artifacts, func(art localArtifact) bool {
				return art.Kind == "codex-hooks" && slices.Contains(targets, art.Path)
			})
			if listed > 0 && len(p.Artifacts) == 0 {
				p.Status, p.Error = "", "" // they were about these files
			}
		}
		return nil
	})
}
