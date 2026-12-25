package localruntime

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func processes(t *testing.T, list func(context.Context, func(string)) error) {
	t.Helper()
	before := eachProcess
	eachProcess = list
	t.Cleanup(func() { eachProcess = before })
}

// pruneHome is a home with one file in each of the given directories below the
// runtime root, all of them unchanged for two days.
func pruneHome(t *testing.T, dirs ...string) string {
	t.Helper()
	home := t.TempDir()
	if e := os.Chmod(home, 0700); e != nil {
		t.Fatal(e)
	}
	home, e := homePath(home)
	if e != nil {
		t.Fatal(e)
	}
	for _, dir := range dirs {
		dir = filepath.Join(root(home), dir, "sub")
		if e := errors.Join(mkdirSafe(home, dir, 0700), atomicWrite(filepath.Join(dir, "file"), []byte("content"), 0600)); e != nil {
			t.Fatal(e)
		}
	}
	Age(t, root(home))
	return home
}

func hash(digit string) string { return strings.Repeat(digit, 64) }

func TestPruneKeepsWhatIsNeeded(t *testing.T) {
	manual := strings.Repeat("a", 20)
	keep := []string{hash("1"), hash("2"), hash("c"), hash("4"), manual, "notes", discarded[1:] + "x"}
	drop := []string{hash("5"), hash("6"), discarded + "left"}
	home := pruneHome(t, append(append([]string{}, keep...), drop...)...)
	now := time.Now()
	touch := func(name string) {
		t.Helper()
		if e := os.Chtimes(filepath.Join(root(home), name), now, now); e != nil {
			t.Fatal(e)
		}
	}
	touch(filepath.Join(hash("4"), "sub", "file"))
	outside := t.TempDir()
	if e := os.WriteFile(filepath.Join(outside, "file"), nil, 0600); e != nil {
		t.Fatal(e)
	}
	if runtime.GOOS != "windows" { // Windows refuses links in the tree, and needs a privilege for them.
		if e := errors.Join(os.Symlink(outside, filepath.Join(root(home), hash("7"))), os.Symlink(outside, filepath.Join(root(home), discarded+"left", "link"))); e != nil {
			t.Fatal(e)
		}
		keep = append(keep, hash("7"))
	}

	// Backups, from the oldest to the newest. The three newest name no kept release.
	var keepBackup, dropBackup []string
	for i, b := range []struct {
		release string
		keep    bool
	}{{hash("1"), true}, {hash("6"), false}, {manual, true}, {hash("c"), true}, {hash("8"), false}, {hash("9"), true}, {hash("9"), true}, {hash("9"), true}} {
		when := now.Add(time.Duration(i-100) * time.Hour)
		unit := "release " + b.release + strings.Repeat(" ", i)
		file := filepath.Join(unitBackups, sum([]byte(unit))+unitBackupSuffix)
		names := []string{file}
		if e := errors.Join(mkdirSafe(home, filepath.Join(root(home), unitBackups), 0700), atomicWrite(filepath.Join(root(home), file), []byte(unit), 0600)); e != nil {
			t.Fatal(e)
		}
		if len(b.release) == 64 {
			tree := filepath.Join(repairBackups, b.release+"-"+string(rune('a'+i)))
			if e := errors.Join(mkdirSafe(home, filepath.Join(root(home), tree), 0700), atomicWrite(filepath.Join(root(home), tree, "vecnet"), nil, 0600), os.Chtimes(filepath.Join(root(home), tree, "vecnet"), when, when)); e != nil {
				t.Fatal(e)
			}
			names = append(names, tree)
		}
		for _, name := range names {
			if e := os.Chtimes(filepath.Join(root(home), name), when, when); e != nil {
				t.Fatal(e)
			}
		}
		if b.keep {
			keepBackup = append(keepBackup, names...)
		} else {
			dropBackup = append(dropBackup, names...)
		}
	}
	custom := filepath.Join(unitBackups, "mine.txt")
	if e := atomicWrite(filepath.Join(root(home), custom), []byte("mine"), 0600); e != nil {
		t.Fatal(e)
	}
	old := now.Add(-1000 * time.Hour)
	if e := os.Chtimes(filepath.Join(root(home), custom), old, old); e != nil {
		t.Fatal(e)
	}

	processes(t, func(_ context.Context, visit func(string)) error {
		visit("node " + filepath.Join(root(home), strings.ToUpper(hash("c")), "entry"))
		return nil
	})
	prune(context.Background(), home, filepath.Join(root(home), hash("1")), filepath.Join(root(home), hash("2")))
	for _, name := range slices.Concat(keep, keepBackup, []string{custom}) {
		if _, e := os.Lstat(filepath.Join(root(home), name)); e != nil {
			t.Errorf("removed %s: %v", name, e)
		}
	}
	for _, name := range slices.Concat(drop, dropBackup) {
		if _, e := os.Lstat(filepath.Join(root(home), name)); !errors.Is(e, fs.ErrNotExist) {
			t.Errorf("kept %s: %v", name, e)
		}
	}
	if _, e := os.Stat(filepath.Join(outside, "file")); e != nil {
		t.Errorf("followed a link: %v", e)
	}
	ReleaseNames(t, home) // reports what the removal left behind
}

// A killed upgrade leaves the release that it was staging.
func TestPruneRemovesStagedReleases(t *testing.T) {
	stale, used, recent := staged+"1234567890", staged+"ABCDEFGHIJ", staged+"0987654321"
	home := pruneHome(t, hash("1"), stale, used, recent)
	now := time.Now()
	for name, age := range map[string]time.Duration{stale: 2 * time.Hour, recent: 30 * time.Minute} {
		if e := os.Chtimes(filepath.Join(root(home), name, "sub", "file"), now, now.Add(-age)); e != nil {
			t.Fatal(e)
		}
	}
	run := func() { prune(context.Background(), home, filepath.Join(root(home), hash("1")), "") }
	processes(t, func(context.Context, func(string)) error { return errors.New("not permitted") })
	run()
	if _, e := os.Lstat(filepath.Join(root(home), stale)); e != nil {
		t.Errorf("removed without a process list: %v", e)
	}
	processes(t, func(_ context.Context, visit func(string)) error {
		visit(filepath.Join(root(home), used, "vecnet"))
		return nil
	})
	run()
	if _, e := os.Lstat(filepath.Join(root(home), stale)); !errors.Is(e, fs.ErrNotExist) {
		t.Errorf("kept %s: %v", stale, e)
	}
	for _, name := range []string{used, recent} {
		if _, e := os.Lstat(filepath.Join(root(home), name)); e != nil {
			t.Errorf("removed %s: %v", name, e)
		}
	}
}

func TestPruneKeepsBackupsOfToday(t *testing.T) {
	home := pruneHome(t, hash("1"))
	processes(t, func(context.Context, func(string)) error { return nil })
	dir := filepath.Join(root(home), unitBackups)
	if e := mkdirSafe(home, dir, 0700); e != nil {
		t.Fatal(e)
	}
	for i := range keepBackups + 2 {
		unit := strings.Repeat("x", i)
		path := filepath.Join(dir, sum([]byte(unit))+unitBackupSuffix)
		when := time.Now().Add(-time.Duration(i+1) * time.Hour)
		if e := errors.Join(atomicWrite(path, []byte(unit), 0600), os.Chtimes(path, when, when)); e != nil {
			t.Fatal(e)
		}
	}
	prune(context.Background(), home, filepath.Join(root(home), hash("1")), "")
	if left, e := os.ReadDir(dir); e != nil || len(left) != keepBackups+2 {
		t.Fatalf("%d backups left: %v", len(left), e)
	}
}

func TestPruneWithoutProcessListRemovesNothing(t *testing.T) {
	home := pruneHome(t, hash("1"), hash("2"), hash("3"))
	run := func() { prune(context.Background(), home, filepath.Join(root(home), hash("1")), "") }
	processes(t, func(context.Context, func(string)) error { return errors.New("not permitted") })
	run()
	if got := ReleaseNames(t, home); len(got) != 3 {
		t.Fatalf("removed releases that may be in use: %v", got)
	}
	// Asking about one process can hang. That may cost the upgrade two seconds.
	synctest.Test(t, func(t *testing.T) {
		hang := make(chan struct{})
		eachProcess = func(context.Context, func(string)) error { <-hang; return nil }
		start := time.Now()
		run()
		if waited := time.Since(start); waited > 2100*time.Millisecond {
			t.Errorf("waited %v", waited)
		}
		close(hang)
	})
	if got := ReleaseNames(t, home); len(got) != 3 {
		t.Fatalf("removed releases that may be in use: %v", got)
	}
}
