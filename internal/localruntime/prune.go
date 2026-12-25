package localruntime

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	pruneLimit  = 2 * time.Second
	pruneAge    = 24 * time.Hour
	keepBackups = 3
	// A release is staged under this name. A killed upgrade leaves it behind.
	staged    = ".release-"
	stagedAge = time.Hour
	// A directory of this name is no release, so nothing needs it to be complete.
	discarded     = ".old-release-"
	repairBackups = "repair-backups"
)

var releaseName = regexp.MustCompile(`[0-9a-f]{64}|\.release-[0-9a-z]+`)

// prune removes the releases before previous, what killed upgrades staged, and old
// backups. It runs under install.lock once release is active, and only for a new
// release: a repair of the same one does not know which came before. Whatever is in
// use, was changed recently or cannot be judged stays for a later upgrade, and so
// does what the time limit leaves. Nothing is reported, because the upgrade itself
// is done.
func prune(ctx context.Context, home, release, previous string) {
	ctx, cancel := context.WithTimeout(ctx, pruneLimit)
	defer cancel()
	used, e := releasesInUse(ctx)
	if e != nil {
		return
	}
	for _, d := range list(home, root(home)) {
		if !d.IsDir() || used[strings.ToLower(d.Name())] {
			continue
		}
		if validHash(d.Name()) && d.Name() != filepath.Base(release) && d.Name() != filepath.Base(previous) {
			discard(ctx, home, filepath.Join(root(home), d.Name()), pruneAge)
		}
		if strings.HasPrefix(d.Name(), staged) {
			discard(ctx, home, filepath.Join(root(home), d.Name()), stagedAge)
		}
	}
	kept := []string{}
	for _, d := range list(home, root(home)) {
		// The manual installer's releases have 20 digits. They are never removed.
		if _, e := hex.DecodeString(d.Name()); e == nil && (len(d.Name()) == 64 || len(d.Name()) == 20) {
			kept = append(kept, d.Name())
		}
	}
	pruneBackups(ctx, home, kept)
	for _, d := range list(home, root(home)) {
		if d.IsDir() && strings.HasPrefix(d.Name(), discarded) {
			removeTree(ctx, filepath.Join(root(home), d.Name()))
		}
	}
}

// releasesInUse returns the names of the releases that a running process was
// started from or names on its command line, as Node does. Asking about a process
// can hang with that process, so the answer is not waited for beyond ctx.
func releasesInUse(ctx context.Context) (map[string]bool, error) {
	type answer struct {
		used map[string]bool
		e    error
	}
	done := make(chan answer, 1)
	go func() {
		used := map[string]bool{}
		e := eachProcess(ctx, func(text string) {
			for _, name := range releaseName.FindAllString(strings.ToLower(text), -1) {
				used[name] = true
			}
		})
		done <- answer{used, e}
	}()
	select {
	case a := <-done:
		return a.used, a.e
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// pruneBackups keeps the newest backups and those that name a kept release.
func pruneBackups(ctx context.Context, home string, kept []string) {
	type backup struct {
		path, names string
		changed     time.Time
	}
	old := func(backups []backup) (drop []backup) {
		slices.SortFunc(backups, func(a, b backup) int { return b.changed.Compare(a.changed) })
		for _, b := range backups[min(keepBackups, len(backups)):] {
			if !slices.ContainsFunc(kept, func(name string) bool { return strings.Contains(b.names, name) }) {
				drop = append(drop, b)
			}
		}
		return drop
	}
	var units, trees []backup
	dir := filepath.Join(root(home), unitBackups)
	for _, d := range list(home, dir) {
		hash, ok := strings.CutSuffix(d.Name(), unitBackupSuffix)
		st, e := d.Info()
		if !ok || !validHash(hash) || e != nil {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		if raw, e := readPrivate(filepath.Join(dir, d.Name()), 64<<10); e == nil {
			units = append(units, backup{filepath.Join(dir, d.Name()), string(raw), st.ModTime()})
		}
	}
	for _, b := range old(units) {
		if ctx.Err() == nil && time.Since(b.changed) >= pruneAge {
			_ = os.Remove(b.path)
		}
	}
	dir = filepath.Join(root(home), repairBackups)
	for _, d := range list(home, dir) {
		hash, _, ok := strings.Cut(d.Name(), "-")
		if st, e := d.Info(); ok && validHash(hash) && e == nil && d.IsDir() {
			trees = append(trees, backup{filepath.Join(dir, d.Name()), hash, st.ModTime()})
		}
	}
	for _, b := range old(trees) {
		discard(ctx, home, b.path, pruneAge)
	}
}

// discard renames a tree that is safe to remove and unchanged for age. A release
// is whole or gone under its name: with files missing it would block every return
// to that version, and Windows does not delete a file that is open.
func discard(ctx context.Context, home, path string, age time.Duration) {
	changed, e := safeBackupTree(ctx, path)
	if e == nil && time.Since(changed) >= age && ctx.Err() == nil {
		_ = os.Rename(path, filepath.Join(root(home), discarded+rand.Text()))
	}
}

// stampBackup dates a moved release from its backup, which is what prune goes by.
func stampBackup(path string) {
	now := time.Now()
	_ = os.Chtimes(path, now, now)
}

// removeTree removes links, never what they lead to.
func removeTree(ctx context.Context, path string) {
	entries, _ := os.ReadDir(path)
	for _, d := range entries {
		if ctx.Err() != nil {
			return
		}
		if p := filepath.Join(path, d.Name()); d.IsDir() {
			removeTree(ctx, p)
		} else {
			_ = os.Remove(p)
		}
	}
	_ = os.Remove(path)
}

func list(home, dir string) []os.DirEntry {
	if checkPath(home, dir) != nil {
		return nil
	}
	entries, _ := os.ReadDir(dir)
	return entries
}
