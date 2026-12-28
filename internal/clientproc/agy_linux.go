//go:build linux

package clientproc

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/XertroV/vecnet/internal/localapi"
)

// AgyConversation returns the conversation whose presence lock pid holds and
// agy's data directory, taken from the lock's path. agy leaves the lock files
// behind, so only a held lock says which conversation is on screen. Locks on
// two conversations do not say it, so ok is false then too.
func (t Tree) AgyConversation(pid int) (id, dataDir string, ok bool) {
	fds, _ := os.ReadDir(t.path(pid, "fd"))
	for _, fd := range fds {
		link := filepath.Join(t.path(pid, "fd"), fd.Name())
		lock, _ := os.Readlink(link)
		presence, file := filepath.Split(lock)
		name, isLock := strings.CutSuffix(file, ".lock")
		if !isLock || filepath.Base(presence) != "presence" || !localapi.ValidSessionID(name) || !t.holdsLock(pid, fd.Name()) {
			continue
		}
		// Its number may have come to mean another file before the lock was read.
		beforeRecheck(pid)
		if now, _ := os.Readlink(link); now != lock {
			continue
		}
		if ok && name != id {
			return "", "", false
		}
		id, dataDir, ok = name, filepath.Dir(filepath.Clean(presence)), true
	}
	return id, dataDir, ok
}

// holdsLock reports an exclusive flock on one of pid's descriptors.
func (t Tree) holdsLock(pid int, fd string) bool {
	raw, _ := read(filepath.Join(t.path(pid, "fdinfo"), fd))
	for line := range strings.Lines(string(raw)) {
		if fields := strings.Fields(line); len(fields) > 0 && fields[0] == "lock:" &&
			slices.Contains(fields, "FLOCK") && slices.Contains(fields, "WRITE") {
			return true
		}
	}
	return false
}
