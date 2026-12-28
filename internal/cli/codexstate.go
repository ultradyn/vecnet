package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/XertroV/vecnet/internal/platform"
)

// Go accepts case-insensitive struct fields and null scalars. Neither is safe
// for recovery evidence: accepted:true must not be overridden by accepted:null.
func validateCodexStateJSON(raw []byte) error {
	n, err := parseJSONNode(raw)
	if err != nil || n.kind != '{' {
		return usageErr("corrupt Codex recovery state")
	}
	var valid func(*jsonNode, string) bool
	valid = func(n *jsonNode, key string) bool {
		if bytes.Equal(n.raw, []byte("null")) {
			return key == "shown" || key == "claims" || key == "replay" || key == "noticed"
		}
		seen := []string{}
		for i, child := range n.vals {
			name := ""
			if n.kind == '{' {
				if json.Unmarshal(n.keys[i], &name) != nil {
					return false
				}
				for _, previous := range seen {
					if strings.EqualFold(previous, name) {
						return false
					}
				}
				seen = append(seen, name)
				name = strings.ToLower(name)
			}
			if !valid(child, name) {
				return false
			}
		}
		return true
	}
	if !valid(n, "") {
		return usageErr("ambiguous Codex recovery state")
	}
	return nil
}

// Sync the private temporary inode before replacing the previous snapshot,
// then sync the rename before acknowledging a claim, ownership transfer, or send.
// The first write syncs the ancestors too: the state directory may be new.
func writeCodexDurable(path string, raw []byte) error {
	return writeCodexDurableBy(path, raw, platform.Replace)
}

// writeCodexDurableBy is writeCodexDurable with another way to put the synced
// temporary file in place.
func writeCodexDurableBy(path string, raw []byte, replace func(old, new string) error) error {
	dir := filepath.Dir(path)
	if err := platform.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := platform.CreateTemp(dir, "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(raw)
	}
	if err == nil {
		err = platform.SyncFile(f)
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := replace(tmp, path); err != nil {
		return err
	}
	return syncCodexDirectories(dir)
}

// tempSweeps holds when this process last swept each directory.
var tempSweeps struct {
	sync.Mutex
	last map[string]time.Time
}

// stateTemp is a name that platform.CreateTemp made for the writer of a JSON file, or
// of the opt-outs or a pending send beside the Codex bindings.
var stateTemp = regexp.MustCompile(`^\..+\.json(\.optout|\.[0-9a-f]{32}\.pending)?\.[0-9a-f]{24}$`)

// sweepStateTemps removes temporary files that killed writers left in dir, at
// most once an hour. It holds no lock of the other profiles, so a file has to be a
// day old: a writer needs its own for a moment only. Errors are ignored, because
// the write before the sweep has succeeded.
func sweepStateTemps(dir string, now time.Time) {
	tempSweeps.Lock()
	last, swept := tempSweeps.last[dir]
	due := !swept || now.Sub(last) >= time.Hour
	if due {
		if tempSweeps.last == nil {
			tempSweeps.last = map[string]time.Time{}
		}
		tempSweeps.last[dir] = now
	}
	tempSweeps.Unlock()
	if !due {
		return
	}
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !stateTemp.MatchString(entry.Name()) {
			continue
		}
		if info, err := entry.Info(); err == nil && now.Sub(info.ModTime()) > 24*time.Hour {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}

// Tests replace it.
var syncStateDir = platform.SyncDir

// syncedChains holds the directories whose parents this process has synced. It
// goes by identity, not by path: the parent of a directory that was made anew at
// the same path may not hold its name yet. Each one stays open, because a file
// system gives the number of a removed directory to the next one.
var syncedChains struct {
	sync.Mutex
	dirs []*os.File
}

// syncCodexDirectories syncs dir, and on the first success for dir in this
// process also every directory above it.
func syncCodexDirectories(dir string) error {
	f, err := openSyncedDir(dir)
	if err != nil {
		return err
	}
	// Windows syncs no directories, and an open one could not be removed.
	if runtime.GOOS == "windows" {
		return f.Close()
	}
	syncedChains.Lock()
	defer syncedChains.Unlock()
	if slices.ContainsFunc(syncedChains.dirs, func(done *os.File) bool { return sameOpenFile(done, f) }) {
		return f.Close()
	}
	for at, parent := dir, filepath.Dir(dir); parent != at; at, parent = parent, filepath.Dir(parent) {
		above, err := openSyncedDir(parent)
		if err == nil {
			err = above.Close()
		}
		if err != nil {
			f.Close()
			return err
		}
	}
	syncedChains.dirs = slices.DeleteFunc(syncedChains.dirs, func(done *os.File) bool {
		now, err := os.Stat(done.Name())
		was, _ := done.Stat()
		if err == nil && os.SameFile(now, was) {
			return false
		}
		done.Close() // removed or moved away
		return true
	})
	syncedChains.dirs = append(syncedChains.dirs, f)
	return nil
}

func openSyncedDir(dir string) (*os.File, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	if err := syncStateDir(f); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func sameOpenFile(a, b *os.File) bool {
	x, errX := a.Stat()
	y, errY := b.Stat()
	return errX == nil && errY == nil && os.SameFile(x, y)
}

func removeCodexPending(path string) error {
	if err := os.Remove(path); err != nil {
		return err
	}
	return syncCodexDirectories(filepath.Dir(path))
}
