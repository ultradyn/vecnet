package cli

import (
	"bytes"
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
	path, err := hookPathWithoutParents(path)
	if err != nil {
		return "", fmt.Errorf("hook install: cannot resolve %s: %w", path, err)
	}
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

// hookPathWithoutParents returns path without its .. elements. After a link, ..
// leads out of the directory that the link names, which filepath.Clean and the
// spelling of the working directory in $PWD do not know.
func hookPathWithoutParents(path string) (string, error) {
	if runtime.GOOS == "windows" {
		return path, nil // Windows itself takes .. as text
	}
	given := path
	if !filepath.IsAbs(path) {
		cwd, err := os.Getwd()
		if err != nil {
			return given, err
		}
		path = cwd + "/" + path
	}
	for {
		i := strings.Index(path+"/", "/../")
		if i < 0 {
			return path, nil
		}
		before, err := canonicalLocalSetupPath(path[:i] + "/")
		if err != nil {
			return given, err
		}
		path = filepath.Dir(before) + path[i+len("/.."):]
	}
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
		return nil, fmt.Errorf("hook install: cannot create the lock for %s: %w; %s", target, err, hookHomeAdvice)
	}
	unlock, err := lockPath(a.localRegistryContext(), filepath.Join(dir, hookStateName("target", target)+".lock"))
	if errors.Is(err, errStateBusy) {
		return nil, fmt.Errorf("hook install: cannot lock %s: %w", target, err)
	}
	if err != nil {
		return nil, fmt.Errorf("hook install: cannot lock %s: %w; %s", target, err, hookHomeAdvice)
	}
	return unlock, nil
}

const hookHomeAdvice = "vecnet keeps this lock in ~/.local/state/vecnet and must be able to write there; correct that, or set HOME to a directory that you can write to for this command"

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
		digits, complete := strings.CutSuffix(rest, ".json")
		if number, err := strconv.Atoi(digits); ours && complete && err == nil {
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
	if err := writeCodexHookBackup(dir, name, backup.Target, raw); err != nil {
		return "", err
	}
	return filepath.Join(dir.Name(), name), nil
}

// codexHookBackupTemporary is where a backup of target is written before it gets
// its name. An interrupted process leaves it, with a copy of the hooks file in it;
// who holds the target's lock may delete it.
func codexHookBackupTemporary(dir *os.File, target string) string {
	return filepath.Join(dir.Name(), hookStateName("backup", target)+".tmp")
}

// writeCodexHookBackup replaces the backup called name. The caller holds the
// target's lock.
func writeCodexHookBackup(dir *os.File, name, target string, raw []byte) error {
	temporary := codexHookBackupTemporary(dir, target)
	if err := removeHookState(temporary); err != nil {
		return err
	}
	f, err := localRegistryFile(dir, filepath.Base(temporary), os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return err
	}
	defer os.Remove(temporary)
	_, err = f.Write(raw)
	if err == nil {
		err = platform.SyncFile(f)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := platform.Replace(temporary, filepath.Join(dir.Name(), name)); err != nil {
		return err
	}
	return platform.SyncDir(dir)
}

// pruneCodexHookBackups keeps the newest backups of target and the first that has
// something of the user's in it: when hooks change often, only that one still holds
// the user's file as it was. While there is none, it keeps the first of no file, of
// one with nothing in it, or of one with only the handlers of a renamed vecnet
// (codexHookWorth). A backup that cannot be read stays. The caller holds the
// target's lock.
func (a *app) pruneCodexHookBackups(target string) {
	dir, err := a.hookStateDirectory(false)
	if err != nil {
		return
	}
	defer dir.Close()
	_ = removeHookState(codexHookBackupTemporary(dir, target))
	backups, err := hookBackupFiles(dir.Name(), target)
	if err != nil || len(backups) <= hookNewestBackups {
		return
	}
	older, newest := backups[:len(backups)-hookNewestBackups], backups[len(backups)-hookNewestBackups:]
	firstName, first, worth := "", codexHookBackup{}, 0
	var unneeded []hookBackupFile
	for _, file := range older {
		backup, err := readCodexHookBackup(dir, file.name)
		if err != nil {
			continue
		}
		if w := codexHookWorth(backup.Before); w > worth {
			firstName, first, worth = file.name, backup, w
		}
		unneeded = append(unneeded, file)
	}
	unneeded = slices.DeleteFunc(unneeded, func(file hookBackupFile) bool { return file.name == firstName })
	// A rollback accepts only the result of its own installation. If the way from
	// the newest back to the first leads through backups that go now, the first must
	// accept the result at which the newest end, before the others are gone. That way
	// has only files that vecnet wrote, and it can end at the first's own result or,
	// after an earlier rollback to the first, at the very file that the first restores.
	end := codexHookRollbackEnd(dir, newest, "", "")
	leadsTo := func(file string) bool { return codexHookRollbackEnd(dir, unneeded, end, file) == file }
	// Reachable without those that go. If none of the newest can be read, nothing is known.
	reachable := end == "" || end == first.AfterSHA256 || end == first.start()
	if firstName != "" && !reachable && (leadsTo(first.AfterSHA256) || leadsTo(first.start())) {
		first.AfterSHA256 = end
		raw, err := json.MarshalIndent(first, "", "  ")
		if err != nil || writeCodexHookBackup(dir, firstName, target, raw) != nil {
			return
		}
	}
	for _, file := range unneeded {
		_ = os.Remove(filepath.Join(dir.Name(), file.name))
	}
}

// start identifies the file before the installation, as AfterSHA256 does the one
// after it. No file and an empty file have the same digest and are not the same.
func (b codexHookBackup) start() string {
	if !b.Existed {
		return "no file"
	}
	return hookDigest(b.Before)
}

// codexHookRollbackEnd follows a rollback of each of backups that fits, the newest
// first, and returns the start of the last one. It begins with a file of digest
// from, or with the result of the newest, and ends early at the file to.
func codexHookRollbackEnd(dir *os.File, backups []hookBackupFile, from, to string) string {
	for _, file := range slices.Backward(backups) {
		if from != "" && from == to {
			break
		}
		if backup, err := readCodexHookBackup(dir, file.name); err == nil && (from == "" || backup.AfterSHA256 == from) {
			from = backup.start()
		}
	}
	return from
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

// codexHookWorth says what a hooks file has in it: 2 something of the user's, 1
// nothing at all, 0 only vecnet's own handlers. Handlers of vecnet's form that name
// another executable count as 1: they are those of a renamed vecnet, or very
// unlikely the user's, so they give way to what is certain and to an earlier start.
func codexHookWorth(raw []byte) int {
	if len(bytes.TrimSpace(raw)) == 0 {
		return 1
	}
	root, err := parseJSONNode(raw)
	if err != nil || root.kind != '{' {
		return 2
	}
	hooks := root.member("hooks")
	empty := func(event *jsonNode) bool { return event.kind == '[' && len(event.vals) == 0 }
	switch {
	case len(root.keys) == 0, len(root.keys) == 1 && hooks != nil && hooks.kind == '{' && !slices.ContainsFunc(hooks.vals, func(event *jsonNode) bool { return !empty(event) }):
		return 1
	case onlyOwnedCodexHooks(raw, false):
		return 0
	case onlyOwnedCodexHooks(raw, true):
		return 1
	}
	return 2
}

// onlyOwnedCodexHooks reports that raw has vecnet's handlers, of any version, and
// nothing else. With renamed their executables can have any name.
func onlyOwnedCodexHooks(raw []byte, renamed bool) bool {
	root, err := parseJSONNode(raw)
	if err != nil || root.kind != '{' || len(root.keys) != 1 {
		return false
	}
	hooks := root.member("hooks")
	if hooks == nil || hooks.kind != '{' {
		return false
	}
	handlers := 0
	bins := []string{"vecnet"}
	for _, groups := range hooks.vals {
		for _, group := range groups.vals {
			list := group.member("hooks")
			if list == nil || list.kind != '[' || len(list.vals) == 0 {
				return false
			}
			handlers += len(list.vals)
			for _, handler := range list.vals {
				if bin := codexHookBinary(handler.member("command").scalarString()); renamed && bin != "" && !slices.ContainsFunc(bins, func(known string) bool { return hookSameProgram(bin, known) }) {
					bins = append(bins, bin)
				}
			}
		}
	}
	// Each executable's handlers are counted with those that are called vecnet.
	named := len(codexHookOwners(raw, "vecnet"))
	owned := named
	for _, bin := range bins[1:] {
		owned += len(codexHookOwners(raw, bin)) - named
	}
	return handlers > 0 && owned == handlers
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
	home, err := a.hookStateHome()
	if err != nil {
		return
	}
	mark := filepath.Join(home, ".local", "state", "vecnet", "projects", hookStateName("rollback", target)+".json")
	if _, err := os.Lstat(mark); errors.Is(err, os.ErrNotExist) {
		return
	}
	dir, err := a.hookStateDirectory(false)
	if err == nil {
		dir.Close()
		err = removeHookState(mark)
	}
	if err != nil {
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

// hookRollbackNotes is what a repair report says about rollbacks. It is not saved:
// an installation can end a rollback at any time.
func (a *app) hookRollbackNotes() string {
	targets, notes, _ := a.codexHookRollbacks()
	for _, target := range targets {
		if _, err := os.Stat(filepath.Dir(target)); err == nil {
			notes = append(notes, rolledBackHooks(target))
		}
	}
	return strings.Join(notes, "\n")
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
