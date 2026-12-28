// Package platform provides the OS-specific primitives used by private client
// state. Windows permissions are ACLs, not the synthetic Unix mode bits in Stat.
package platform

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// BusyLimit is how long Windows is asked again for a file that another process
// has open. State locks are held meanwhile, and a whole hook run has 1.5 s.
const BusyLimit = 500 * time.Millisecond

// ErrChanging is what a check for ReplaceIf returns to be asked again, within the
// limit, because path changed once more while the check prepared for it.
var ErrChanging = errors.New("another program keeps changing the file")

// Unchanged is a check for ReplaceIf when the new content was made from before:
// it returns edited once path holds anything else. existed tells an empty file
// from a missing one.
func Unchanged(path string, before []byte, existed bool, edited error) func() error {
	return func() error {
		now, e := os.ReadFile(path)
		if e != nil && !errors.Is(e, os.ErrNotExist) {
			return e
		}
		if (e == nil) != existed || !bytes.Equal(now, before) {
			return edited
		}
		return nil
	}
}

// Home honors an explicit HOME (also useful for isolated installations), then the
// native Windows profile. All configuration remains injectable through getenv.
func Home(getenv func(string) string) string {
	if h := getenv("HOME"); h != "" {
		return h
	}
	if runtime.GOOS == "windows" {
		return getenv("USERPROFILE")
	}
	return ""
}

func Exe(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// SyncFile returns when what f holds is on the disk, so that it outlives a power
// cut. Tests replace it.
var SyncFile = (*os.File).Sync

// ReplaceDurably lets Replace return on Windows only when the new name is on the
// disk. Tests clear it.
var ReplaceDurably = true

// SyncDir is separate from SyncFile: Windows cannot FlushFileBuffers on a
// directory. Replace uses MOVEFILE_WRITE_THROUGH there instead.
func PrivateFile(path string) error { return CheckPath(path, false, true) }

// CreateTemp creates an exclusive owner-private inode even when its parent has
// permissive inherited Windows ACLs. The inode is private before any bytes exist.
func CreateTemp(dir, pattern string) (*os.File, error) {
	for range 100 {
		var nonce [12]byte
		if _, e := rand.Read(nonce[:]); e != nil {
			return nil, e
		}
		name := pattern + hex.EncodeToString(nonce[:])
		if i := strings.LastIndexByte(pattern, '*'); i >= 0 {
			name = pattern[:i] + hex.EncodeToString(nonce[:]) + pattern[i+1:]
		}
		f, e := OpenFile(filepath.Join(dir, name), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
		if os.IsExist(e) {
			continue
		}
		return f, e
	}
	return nil, os.ErrExist
}
