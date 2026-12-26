//go:build linux

package cli

// Linux (the initial qualified baseline, Claude Code 2.1.322) supplies the
// live process evidence for a claimed Claude root: PID liveness plus start
// identity from /proc, boot identity, OS-user ownership, the canonical
// config root with its session registry row, and the private messaging
// socket's type and ownership. Every check is read-only: nothing here
// connects to, or writes through, the socket.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// claudeBootID is this host's current boot identity.
func claudeBootID() string {
	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// claudeBootEvidence is claudeBootID, or why there is none.
func claudeBootEvidence() (string, error) {
	boot := claudeBootID()
	if boot == "" {
		return "", claudeUnreadErr("boot_id", "cannot read this host's boot id")
	}
	return boot, nil
}

// claudeBootTime is when this host booted, or the zero time when unknown.
func claudeBootTime() time.Time {
	raw, err := os.ReadFile("/proc/stat")
	if err != nil {
		return time.Time{}
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, "btime "); ok {
			if at, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil && at > 0 {
				return time.Unix(at, 0)
			}
			break
		}
	}
	return time.Time{}
}

// validateClaudeRoot proves the claimed root is anchored to this host:
// same boot, a live process with the claimed start identity owned by the
// claimed user, its canonical config root, the session registry row for
// that exact pid, and (when supplied) a socket of the right type and
// ownership. CLAUDE_PID alone is never proof of any of this.
func validateClaudeRoot(root claudeRoot) error {
	if err := claudeRootShape(root); err != nil {
		return err
	}
	if root.UID != os.Geteuid() {
		return usageErr("claude root claims another OS user")
	}
	// What lies below a root that is refused already is not looked at: it can be
	// on a mount that hangs, and one snapshot answers for every binding.
	refused := func(err error) bool { return err != nil && claudeUnreadWhat(err) == "" }
	live := claudeRootLive(root)
	if refused(live) {
		return live
	}
	config := claudeConfigRootValid(root.ConfigRoot, root.UID)
	if refused(config) {
		return config
	}
	var socket error
	if root.SocketPath != "" {
		socket = claudeSocketValid(root.SocketPath, root.UID)
	}
	return claudeVerdict(live, config, claudeSessionRecordValid(root), socket)
}

// claudeRootLive proves the root's process: this boot, a live pid with the
// claimed start identity, owned by the claimed user.
func claudeRootLive(root claudeRoot) error {
	id, boot := claudeBootEvidence()
	if boot == nil && id != root.BootID {
		boot = usageErr("claude root boot identity is not this host's")
	}
	return claudeVerdict(boot, claudeProcessIs(root.PID, root.ProcessStart), claudeProcUser(root.PID, root.UID))
}

// claudeProcessIs proves that pid is live and is the process that started then.
func claudeProcessIs(pid int, start string) error {
	if pid <= 1 { // Zero and below name process groups.
		return usageErr("claimed claude process is not live")
	}
	alive, known := procAlive(pid)
	now, err := readProcStart(pid)
	switch {
	case known && !alive || claudeProcGone(err):
		return usageErr("claimed claude process is not live")
	case !known || err != nil:
		return claudeUnreadErr("process", "cannot read the claimed claude process")
	case now != start:
		return usageErr("claimed claude process start identity mismatch (pid reuse?)")
	}
	return nil
}

// claudeProcGone tells a process that is gone by the error of its /proc entry,
// which is ESRCH when it exits between the open and the read.
func claudeProcGone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ESRCH)
}

func claudeProcUser(pid, uid int) error {
	var st unix.Stat_t
	if err := unix.Stat("/proc/"+strconv.Itoa(pid), &st); claudeProcGone(err) {
		return usageErr("claimed claude process is not live")
	} else if err != nil {
		return claudeUnreadErr("process", "cannot read the owner of the claimed claude process")
	}
	if int(st.Uid) != uid {
		return usageErr("claimed claude process belongs to another OS user")
	}
	return nil
}

// claudeConfigRootValid rejects symlinks, foreign owners and group- or
// world-writable roots: the config root must be a private directory.
func claudeConfigRootValid(path string, uid int) error {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); claudePathGone(err) {
		return usageErr("claude config root is unavailable")
	} else if err != nil {
		return claudeUnreadErr("config_root", "cannot look up the claude config root: "+err.Error())
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return usageErr("claude config root must be a directory (no symlinks)")
	}
	if int(st.Uid) != uid {
		return usageErr("claude config root belongs to another OS user")
	}
	if st.Mode&0o022 != 0 {
		// The runtime snapshot carries this text, so it never names the path.
		return usageErr("claude config root is writable by other users; run chmod go-w on it (CLAUDE_CONFIG_DIR, or ~/.claude)")
	}
	return nil
}

// claudePathGone tells a path that leads nowhere from one that cannot be looked up.
func claudePathGone(err error) bool {
	return errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR)
}

// claudeSessionRecordValid ties the invocation to its root: Claude Code's
// own session registry under the config root must hold a private row for
// the exact pid reporting this conversation (and endpoint, when it names
// one). This is the "invocation targets its root" evidence.
//
// Claude Code creates the row under the user's umask, so umask 002 leaves it
// group-writable. That is still private when only the user can enter the
// directory that holds it. The sessions directory may be a symlink, so the
// row is opened through the directory that was checked, never by path again.
func claudeSessionRecordValid(root claudeRoot) error {
	missing := func(err error) error {
		if errors.Is(err, unix.ENOENT) {
			return errClaudeRowMissing
		}
		return usageErr(errClaudeRowMissing.Error()) // Something else is in its place.
	}
	unread := func(err error) error {
		return claudeUnreadErr("session", "cannot read the claude session registry row: "+err.Error())
	}
	dir, err := unix.Open(filepath.Join(root.ConfigRoot, "sessions"), unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if claudePathGone(err) {
		return missing(err)
	} else if err != nil {
		return unread(err)
	}
	defer unix.Close(dir)
	name := strconv.Itoa(root.PID) + ".json"
	// O_NONBLOCK: a fifo is refused by its type below, not waited for.
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if claudePathGone(err) || errors.Is(err, unix.ELOOP) { // ELOOP: the row is a symlink.
		return missing(err)
	} else if err != nil {
		return unread(err)
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return unread(err)
	} else if st.Mode&unix.S_IFMT != unix.S_IFREG || int(st.Uid) != root.UID {
		return usageErr("claude session registry row must be a regular file owned by this user")
	}
	if st.Mode&0o022 != 0 {
		var holder unix.Stat_t
		if err := unix.Fstat(dir, &holder); err != nil {
			return unread(err)
		} else if int(holder.Uid) != root.UID || holder.Mode&0o077 != 0 {
			return usageErr("claude session registry row is writable by other users; make the config root's sessions directory owner-only (chmod 700)")
		}
	}
	raw, err := io.ReadAll(io.LimitReader(f, 64<<10+1))
	if err != nil {
		return unread(errors.New("read failed")) // The error itself names the row's file.
	}
	if len(raw) > 64<<10 {
		return usageErr("claude session registry row is too large")
	}
	var record struct {
		SessionID           string `json:"sessionId"`
		MessagingSocketPath string `json:"messagingSocketPath"`
	}
	if !json.Valid(raw) { // Claude Code may be writing it.
		return unread(errors.New("it is not complete"))
	}
	if err := json.Unmarshal(raw, &record); err != nil || record.SessionID != root.SessionID {
		return usageErr("claude session registry does not report this session for this process")
	}
	if record.MessagingSocketPath != "" && root.SocketPath != "" && record.MessagingSocketPath != root.SocketPath {
		return usageErr("claude session registry reports a different messaging endpoint")
	}
	return nil
}

// claudeSocketValid accepts only a unix socket owned by the claimed user
// with owner-only permissions. A symlink or any other file type refuses:
// the endpoint must be exactly what Claude bound.
func claudeSocketValid(path string, uid int) error {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); claudePathGone(err) {
		return usageErr("claude messaging socket is unavailable")
	} else if err != nil {
		return claudeUnreadErr("socket", "cannot look up the claude messaging socket: "+err.Error())
	}
	if st.Mode&unix.S_IFMT != unix.S_IFSOCK {
		return usageErr("claude messaging endpoint must be a socket (symlinks and other types refuse)")
	}
	if int(st.Uid) != uid || st.Mode&0o022 != 0 {
		return usageErr("claude messaging socket must be owner-only")
	}
	return nil
}

// claudeRootAncestry requires the registering process to be a descendant
// of the claimed Claude process: a hook or in-session registration is a
// child of the session that owns it. CLAUDE_PID alone proves nothing.
func claudeRootAncestry(root claudeRoot) error {
	if root.PID <= 1 {
		return usageErr("claude root requires a real ancestor process")
	}
	pid := os.Getppid() // the claimed process may not be the registrant itself
	for hops := 0; pid > 1; hops++ {
		if hops >= 1024 {
			break
		}
		if pid == root.PID {
			return nil
		}
		next, err := claudePPid(pid)
		if err != nil {
			break
		}
		pid = next
	}
	return usageErr("registration is not a child of the claimed claude process")
}

func claudePPid(pid int) (int, error) {
	return claudeProcStatusPID(pid, "PPid:")
}

// claudeProcStatusPID is the last pid on one line of /proc/<pid>/status. NSpid
// lists the process's pid in each nested namespace, its own namespace last.
func claudeProcStatusPID(pid int, key string) (int, error) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if v, ok := strings.CutPrefix(line, key); ok {
			fields := strings.Fields(v)
			if len(fields) == 0 {
				break
			}
			n, err := strconv.Atoi(fields[len(fields)-1])
			if err != nil || n < 0 {
				return 0, fmt.Errorf("invalid %s", key)
			}
			return n, nil
		}
	}
	return 0, fmt.Errorf("no %s", key)
}

// claudeInitialPIDNamespace is the kernel's fixed id for the pid namespace the
// system boots in. Every process of the host is visible from there.
const claudeInitialPIDNamespace = "effffffc"

// claudePIDNamespace is the id of the pid namespace this process checks other
// processes in, or "" when it is unknown. A /proc mounted for another
// namespace describes other processes, so that is unknown too.
func claudePIDNamespace() string {
	if self, err := os.Readlink("/proc/self"); err != nil || self != strconv.Itoa(os.Getpid()) {
		return ""
	}
	link, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		return ""
	}
	var id uint32
	if _, err := fmt.Sscanf(link, "pid:[%d]", &id); err != nil {
		return ""
	}
	return fmt.Sprintf("%08x", id)
}

// claudeProcessFenced reports whether the previous owner is provably gone:
// a row from before this boot, a dead pid, or a pid now belonging to a later
// process (start identity). Unknown means not fenced.
func claudeProcessFenced(b claudeBinding) bool {
	return claudeProcessFencedFrom(claudePIDNamespace(), claudeBootTime(), b)
}

// claudeProcessFencedFrom is claudeProcessFenced as seen from one pid
// namespace. A container that shares the home shares the registry too, but the
// owner's pid means nothing there: only the owner's own namespace can look the
// pid up, and only the initial one can search every process for it. A container
// or another machine may have a boot id of its own, so a different one proves a
// reboot only for a row written before this host booted.
func claudeProcessFencedFrom(namespace string, booted time.Time, b claudeBinding) bool {
	if b.PID <= 1 || b.ProcessStart == "" || b.BootID == "" {
		return false
	}
	if boot := claudeBootID(); boot != b.BootID {
		// The pid belongs to another boot or machine, so it is not looked up.
		return boot != "" && b.UpdatedAt.Before(booted)
	}
	if namespace == "" {
		return false
	}
	if !strings.HasSuffix(b.Generation, namespace) {
		return namespace == claudeInitialPIDNamespace && claudeProcessAbsent(b.PID, b.ProcessStart)
	}
	alive, known := procAlive(b.PID)
	if known && !alive {
		return true
	}
	if now := procStart(b.PID); now != "" && now != b.ProcessStart {
		return true
	}
	return false
}

// claudeProcessAbsent reports that no visible process has this pid in its own
// namespace and this start time. A process it cannot read might be the one.
func claudeProcessAbsent(pid int, start string) bool {
	// A /proc that hides other users' processes hides pid 1, so what it leaves
	// out is unknown. The pid's own entry saves reading every process.
	if procStart(1) == "" || procStart(pid) == start {
		return false
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	for _, e := range entries {
		n, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		now := procStart(n)
		if now != "" && now != start {
			continue
		}
		if own, err := claudeProcStatusPID(n, "NSpid:"); err == nil && now != "" && own != pid {
			continue
		}
		if alive, known := procAlive(n); alive || !known {
			return false
		}
	}
	return true
}

// claudeSingletonHeld gathers evidence that the shared delivery singleton is
// held, without ever unlinking or creating the lock: a fresh read-only
// descriptor must fail flock. known is false when the probe itself failed.
func claudeSingletonHeld(lock string) (held, known bool) {
	fd, err := unix.Open(lock, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, claudePathGone(err)
	}
	defer unix.Close(fd)
	err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
	held = errors.Is(err, unix.EWOULDBLOCK)
	return held, held || err == nil // Acquired by the probe: no host holds it.
}
