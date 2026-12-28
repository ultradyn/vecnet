//go:build linux

package clientproc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/XertroV/vecnet/internal/localapi"
)

const (
	maxRead = 64 << 10 // bytes of one file
	maxWalk = 1024     // processes on the way up
)

// ID is one process. A pid alone can come to mean another one.
type ID struct {
	PID         int
	Start, Boot string
}

// Key is the ID as one string.
func (id ID) Key() string { return fmt.Sprintf("%s/%d/%s", id.Boot, id.PID, id.Start) }

// Tree is a process tree: /proc, or a fake one in tests.
type Tree struct {
	Root  string
	Clock func() int64 // for Now; nil is the clock of the system
}

// System is the tree of this machine.
func System() Tree { return Tree{Root: "/proc"} }

// ID identifies the process that has pid now.
func (t Tree) ID(pid int) (ID, bool) {
	id, _, err := t.identify(pid)
	return id, err == nil
}

// Alive reports whether id is still running. A process that has exited but was
// not yet collected by its parent is not. One that cannot be read may still
// run, so it counts as alive: a session called dead can lose its peer to another.
func (t Tree) Alive(id ID) bool {
	gone, err := t.gone(id)
	return err != nil || !gone
}

func (t Tree) gone(id ID) (bool, error) {
	now, state, err := t.identify(id.PID)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ESRCH) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return now != id || state == "Z" || state == "X", nil
}

func (t Tree) identify(pid int) (id ID, state string, err error) {
	fields, err := t.stat(pid)
	if err != nil {
		return ID{}, "", err
	}
	boot, err := read(filepath.Join(t.Root, "sys/kernel/random/boot_id"))
	if err != nil {
		return ID{}, "", fmt.Errorf("the boot id cannot be read: %v", err) // says nothing about pid
	}
	if len(fields) < 20 || len(bytes.TrimSpace(boot)) == 0 {
		return ID{}, "", fmt.Errorf("process %d cannot be identified", pid)
	}
	return ID{PID: pid, Start: fields[19], Boot: string(bytes.TrimSpace(boot))}, fields[0], nil
}

// Now is the present time in the unit of ID.Start, 10 ms since the boot, or 0 when it is
// not known. /proc/uptime does not do: in a container it can be that of the container.
func (t Tree) Now() int64 {
	if t.Clock != nil {
		return t.Clock()
	}
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &now); err != nil {
		return 0
	}
	return now.Nano() / int64(10*time.Millisecond)
}

// Parent is the parent's pid, or 0 when there is none or it is unknown.
func (t Tree) Parent(pid int) int {
	ppid, _ := t.parent(pid)
	return ppid
}

func (t Tree) parent(pid int) (int, error) {
	fields, err := t.stat(pid)
	if err != nil {
		return 0, err
	}
	if len(fields) < 2 {
		return 0, fmt.Errorf("process %d has no parent field", pid)
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, err
	}
	return max(ppid, 0), nil
}

// stat returns the fields of the stat file from the third, the state, on.
func (t Tree) stat(pid int) ([]string, error) {
	raw, err := read(t.path(pid, "stat"))
	if err != nil {
		return nil, err
	}
	// The command name (field 2) may hold spaces and ')': split after the last.
	return strings.Fields(string(raw[bytes.LastIndexByte(raw, ')')+1:])), nil
}

// Client says which client's process pid is, as a localapi.Client… name, or "".
func (t Tree) Client(pid int) string {
	name, _ := t.client(pid)
	return name
}

func (t Tree) client(pid int) (string, error) {
	raw, err := read(t.path(pid, "comm"))
	if err != nil {
		return "", err
	}
	comm := strings.TrimSpace(string(raw))
	// A process that exits loses this link first, and may have been a client. The
	// link of another user's process, such as sudo, is always refused.
	exe, exeErr := os.Readlink(t.path(pid, "exe"))
	if errors.Is(exeErr, fs.ErrPermission) {
		exeErr = nil
	}
	exe = strings.TrimSuffix(exe, " (deleted)") // an update removes the running version
	if comm == localapi.ClientClaude {
		return localapi.ClientClaude, nil
	}
	// A Claude started by the path of its versioned executable, as teammates
	// are, has the version as comm. The same executable also runs as other
	// tools, such as ugrep, and only argv[0] tells them apart.
	if strings.HasSuffix(filepath.Dir(exe), "/claude/versions") {
		args, err := t.argv(pid)
		if len(args) == 0 {
			return "", err
		}
		if name := filepath.Base(args[0]); name == filepath.Base(exe) || strings.HasPrefix(name, "claude") {
			return localapi.ClientClaude, nil
		}
	}
	// After an update agy's executable has another name, and pi runs in Node.
	for _, name := range []string{localapi.ClientAgy, localapi.ClientCodex, localapi.ClientPi} {
		if comm == name || filepath.Base(exe) == name {
			return name, nil
		}
	}
	return "", exeErr
}

// Nearest walks up from pid itself, at most 1,024 steps, to the first of the
// wanted clients, or to the first client if none is named. It finds nothing when
// a process on the way cannot be read: that one may be the nearest client.
func (t Tree) Nearest(pid int, want ...string) (ID, string, bool) {
	id, client, err := t.nearest(pid, want)
	return id, client, err == nil && client != ""
}

// NoClient reports that no process from pid up is a client. It is false when
// one of them cannot be read, so it tells a plain terminal from a caller that
// Nearest could not place.
func (t Tree) NoClient(pid int) bool {
	_, client, err := t.nearest(pid, nil)
	return err == nil && client == ""
}

// nearest finds no client and no error only when it has seen every process up
// to the first one.
func (t Tree) nearest(pid int, want []string) (ID, string, error) {
	if pid <= 0 {
		return ID{}, "", fmt.Errorf("no process has pid %d", pid)
	}
	child := 0
	for range maxWalk {
		id, client, parent, err := t.step(pid)
		if err != nil {
			return ID{}, "", err
		}
		// The parent may have exited since the child was read, and its pid may
		// belong to a stranger now. The child has another parent then.
		if child != 0 {
			if now, err := t.parent(child); err != nil || now != pid {
				return ID{}, "", errors.Join(fmt.Errorf("process %d has another parent now", child), err)
			}
		}
		if client != "" && (len(want) == 0 || slices.Contains(want, client)) {
			return id, client, nil
		}
		if parent == 0 {
			return ID{}, "", nil
		}
		child, pid = pid, parent
	}
	return ID{}, "", fmt.Errorf("more than %d processes on the way up", maxWalk)
}

// beforeRecheck runs before a process or its descriptor is looked at again to see
// that the number still means the same one. Only tests set it.
var beforeRecheck = func(pid int) {}

// step reads what a walk needs of one process. It is an error when pid came to
// mean another process in between.
func (t Tree) step(pid int) (id ID, client string, parent int, err error) {
	if id, _, err = t.identify(pid); err != nil {
		return ID{}, "", 0, err
	}
	if client, err = t.client(pid); err != nil {
		return ID{}, "", 0, err
	}
	if parent, err = t.parent(pid); err != nil {
		return ID{}, "", 0, err
	}
	beforeRecheck(pid)
	now, _, err := t.identify(pid)
	if err == nil && now != id {
		err = fmt.Errorf("process %d was replaced while it was read", pid)
	}
	if err != nil {
		return ID{}, "", 0, err
	}
	return id, client, parent, nil
}

// WaitExit returns nil when id has exited, at once if it is already gone. It
// asks the kernel, so t must be the tree of this machine.
func (t Tree) WaitExit(ctx context.Context, id ID) error {
	if gone, err := t.gone(id); gone || err != nil {
		return err
	}
	fd, err := unix.PidfdOpen(id.PID, 0)
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("watch process %d: %w", id.PID, err)
	}
	// Go waits for a non-blocking descriptor without holding a thread.
	if err := unix.SetNonblock(fd, true); err != nil {
		unix.Close(fd)
		return err
	}
	f := os.NewFile(uintptr(fd), "pidfd")
	defer f.Close()
	// The descriptor stays with one process. Check that it is the right one.
	beforeRecheck(id.PID)
	if gone, err := t.gone(id); gone || err != nil {
		return err
	}
	conn, err := f.SyscallConn()
	if err != nil {
		return err
	}
	defer context.AfterFunc(ctx, func() { _ = f.SetReadDeadline(time.Unix(1, 0)) })()
	err = conn.Read(func(fd uintptr) bool {
		n, _ := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, 0)
		return n > 0 // a pidfd is readable once its process has exited
	})
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// StdoutIsTerminal reports whether pid's standard output is a terminal, and
// false when that cannot be read.
func (t Tree) StdoutIsTerminal(pid int) bool {
	target, _ := os.Readlink(t.path(pid, "fd/1"))
	if n, ok := strings.CutPrefix(target, "/dev/pts/"); ok {
		_, err := strconv.ParseUint(n, 10, 32)
		return err == nil
	}
	return strings.HasPrefix(target, "/dev/tty")
}

// HasServer reports a `vecnet local mcp` below pid, at most three levels down
// and not below another client. It is true when no children file can be read,
// as on a kernel built without them.
func (t Tree) HasServer(pid int) bool {
	level, known := []int{pid}, false
	for range 3 {
		var next []int
		for _, parent := range level {
			children, ok := t.children(parent)
			known = known || ok
			for _, child := range children {
				args, _ := t.argv(child)
				if len(args) > 2 && filepath.Base(args[0]) == "vecnet" && args[1] == "local" && args[2] == "mcp" {
					return true
				}
				if t.Client(child) == "" {
					next = append(next, child)
				}
			}
		}
		level = next
	}
	return !known
}

// children lists the child processes of all of pid's threads. ok is false when
// no thread's list can be read.
func (t Tree) children(pid int) (pids []int, ok bool) {
	threads, _ := os.ReadDir(t.path(pid, "task"))
	for _, thread := range threads {
		raw, err := read(filepath.Join(t.path(pid, "task"), thread.Name(), "children"))
		if err != nil {
			continue
		}
		ok = true
		for _, field := range strings.Fields(string(raw)) {
			if child, err := strconv.Atoi(field); err == nil {
				pids = append(pids, child)
			}
		}
	}
	return pids, ok
}

// argv returns the arguments a process was started with. With errTooLong it
// returns those that fit.
func (t Tree) argv(pid int) ([]string, error) {
	raw, err := read(t.path(pid, "cmdline"))
	if errors.Is(err, errTooLong) {
		raw = raw[:bytes.LastIndexByte(raw, 0)+1] // the last one is cut
	} else if err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, fmt.Errorf("the arguments of process %d cannot be read", pid)
	}
	return strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00"), err
}

func (t Tree) path(pid int, name string) string {
	return filepath.Join(t.Root, strconv.Itoa(pid), name)
}

var errTooLong = errors.New("longer than 64 KiB")

// read returns the first 64 KiB of a regular file, and errTooLong if there is
// more. It never waits for a FIFO.
func read(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return readStart(f)
}

func readStart(f *os.File) ([]byte, error) {
	raw, err := io.ReadAll(io.LimitReader(f, maxRead+1))
	if err == nil && len(raw) > maxRead {
		return raw[:maxRead], errTooLong
	}
	return raw, err
}
