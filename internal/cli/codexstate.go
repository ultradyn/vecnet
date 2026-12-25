package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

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
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := platform.Replace(tmp, path); err != nil {
		return err
	}
	return syncCodexDirectories(dir)
}

// Tests replace it.
var syncStateDir = platform.SyncDir

// syncedChains holds the directories whose parents this process has synced. It
// goes by identity, not by path: the parent of a directory that was made anew at
// the same path may not hold its name yet.
var syncedChains struct {
	sync.Mutex
	dirs []os.FileInfo
}

// syncCodexDirectories syncs dir, and on the first success for dir in this
// process also every directory above it.
func syncCodexDirectories(dir string) error {
	self, err := syncDirectoryAt(dir)
	if err != nil {
		return err
	}
	same := func(done os.FileInfo) bool { return os.SameFile(done, self) }
	syncedChains.Lock()
	done := slices.ContainsFunc(syncedChains.dirs, same)
	syncedChains.Unlock()
	if done {
		return nil
	}
	for parent := filepath.Dir(dir); parent != dir; parent = filepath.Dir(dir) {
		if _, err := syncDirectoryAt(parent); err != nil {
			return err
		}
		dir = parent
	}
	syncedChains.Lock()
	defer syncedChains.Unlock()
	if !slices.ContainsFunc(syncedChains.dirs, same) {
		syncedChains.dirs = append(syncedChains.dirs, self)
	}
	return nil
}

func syncDirectoryAt(dir string) (os.FileInfo, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil {
		err = syncStateDir(f)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return info, err
}

func removeCodexPending(path string) error {
	if err := os.Remove(path); err != nil {
		return err
	}
	return syncCodexDirectories(filepath.Dir(path))
}
