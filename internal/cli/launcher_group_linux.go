package cli

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// launcherAccountFiles are passwd and group, which list who can be in a group.
var launcherAccountFiles = [2]string{"/etc/passwd", "/etc/group"}

// launcherPrivateDir reports a directory that only its owner's private group may
// write besides the owner, as umask 002 makes them.
func launcherPrivateDir(path string, info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode().Perm()&0o002 != 0 || !launcherPrivateGroup(os.Geteuid(), int(st.Gid)) {
		return false
	}
	// With an access list the group bits stand for everyone whom it names.
	_, err := unix.Lgetxattr(path, "system.posix_acl_access", nil)
	return errors.Is(err, unix.ENODATA) || errors.Is(err, unix.ENOTSUP)
}

// launcherPrivateGroup reports that gid is the primary group of uid, has that
// user's name and no other member. What the files do not list counts as shared.
func launcherPrivateGroup(uid, gid int) bool {
	var lines [2][][]string
	for i, path := range launcherAccountFiles {
		raw, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		for line := range strings.Lines(string(raw)) {
			lines[i] = append(lines[i], strings.Split(strings.TrimSpace(line), ":"))
		}
	}
	name := ""
	for _, f := range lines[0] {
		if len(f) < 4 || f[3] != strconv.Itoa(gid) {
			continue
		}
		if f[2] != strconv.Itoa(uid) || name != "" && f[0] != name {
			return false
		}
		name = f[0]
	}
	if name == "" {
		return false
	}
	found := false
	for _, f := range lines[1] {
		if len(f) < 4 || f[2] != strconv.Itoa(gid) {
			continue
		}
		if f[0] != name || f[3] != "" && f[3] != name {
			return false
		}
		found = true
	}
	return found
}
