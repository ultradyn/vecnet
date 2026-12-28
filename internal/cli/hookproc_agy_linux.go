//go:build linux

package cli

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/XertroV/vecnet/internal/clientproc"
)

// agyProcFS is the process tree the agy ancestor walk reads: /proc in
// production, a fake tree in tests.
var agyProcFS = "/proc"

// agyProcNames identifies the agy process by comm value or exe basename.
// agy 1.5.13 reports comm "agy" and exe basename "agy" (observed with the
// hooks probe of scripts/agy-canary-probe.py; the hook launch chain is
// agy → sh -c → vecnet). Tests add stand-in names.
var agyProcNames = []string{"agy"}

// agyHookProc is the Antigravity process that ran this hook. agy exports no
// PID variable to hooks (evidence H3) but launches them through sh -c, so
// the agy process is an ancestor of the hook: walk up from the hook's
// parent, at most three ancestors, and take the first whose /proc identity
// names agy. /bin/sh being bash execs the hook in place, making agy the
// parent itself; under dash the hook keeps its sh parent and agy is the
// grandparent. A fixed depth would misidentify the user's shell as agy when
// /bin/sh is bash. Unknown stays the zero value, which never matches, and
// /proc/<pid>/environ is never read.
func agyHookProc() hookProc {
	return agyProcAt(procStatParent(agyProcFS, os.Getpid()))
}

// agyIgnorePID is a test-only PID excluded from agyProcAt so running `go test`
// from inside an outer agy session never mistakes that session for a test's
// own agy process. Always 0 in production binaries.
var agyIgnorePID int

// agyProcAt walks up from pid, at most three ancestors (pid, its parent and
// grandparent), returning the first agy process; the zero hookProc when
// none matches.
func agyProcAt(pid int) hookProc {
	for i := 0; i < 3 && pid > 1; i++ {
		if pid != agyIgnorePID && agyProcNamed(procComm(agyProcFS, pid), procExeBase(agyProcFS, pid)) {
			host, _ := os.Hostname()
			return hookProc{PID: pid, Start: procStart(pid), Host: host}
		}
		pid = procStatParent(agyProcFS, pid)
	}
	return hookProc{}
}

// agyProcNamed reports whether a comm value or exe basename identifies agy.
func agyProcNamed(comm, exeBase string) bool {
	for _, name := range agyProcNames {
		if name != "" && (comm == name || exeBase == name) {
			return true
		}
	}
	return false
}

// procStatParent reads pid's parent pid from <root>/<pid>/stat field 4.
func procStatParent(root string, pid int) int {
	if pid <= 0 {
		return 0
	}
	raw, err := os.ReadFile(root + "/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0
	}
	// The command name (field 2) may hold spaces and ')': split after the last.
	i := bytes.LastIndexByte(raw, ')')
	if i < 0 {
		return 0
	}
	fields := strings.Fields(string(raw[i+1:]))
	// fields[0] is field 3 (state), so field 4 (ppid) is fields[1].
	if len(fields) < 2 {
		return 0
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil || ppid <= 0 {
		return 0
	}
	return ppid
}

// procComm reads pid's comm value (Linux caps it at 15 bytes).
func procComm(root string, pid int) string {
	raw, err := os.ReadFile(root + "/" + strconv.Itoa(pid) + "/comm")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// procExeBase reads the basename of pid's exe symlink, stripping the Linux
// kernel's " (deleted)" suffix when the binary was replaced while running.
func procExeBase(root string, pid int) string {
	exe, err := os.Readlink(root + "/" + strconv.Itoa(pid) + "/exe")
	if err != nil {
		return ""
	}
	return filepath.Base(strings.TrimSuffix(exe, " (deleted)"))
}

// procParent is pid's parent pid from /proc, or 0 when unknown.
func procParent(pid int) int { return procStatParent(agyProcFS, pid) }

// agyBeforeRecheck is a test seam called between reading fdinfo and re-reading
// the fd symlink in agyHiddenIn to exercise fd reuse races.
var agyBeforeRecheck = func(int, string) {}

// agyHidden reports whether the agy process that ran this hook holds an
// exclusive presence lock for some other conversation and not conv's.
//
// agy holds an exclusive flock on presence/<conversation>.lock for the visible
// conversation (and for -p and --input-format stream-json runs), leaving the
// lock files on disk after release. Checking fdinfo for FLOCK+WRITE ignores
// descriptors opened without holding an exclusive lock (such as probing
// another process's presence file). When no presence lock is held (e.g. agy
// acp) or /proc cannot be read, the state is unknown and treated as not hidden.
// A shared agy server may hold locks for several visible conversations; conv
// is hidden only if at least one other conversation is locked and conv is not.
func agyHidden(conv string) bool {
	return agyHiddenIn(agyProcFS, agyHookProc().PID, conv)
}

func agyHiddenIn(root string, pid int, conv string) bool {
	if pid <= 0 || conv == "" {
		return false
	}
	fdDir := root + "/" + strconv.Itoa(pid) + "/fd"
	fds, err := os.ReadDir(fdDir)
	if err != nil {
		return false
	}
	other := false
	for _, fd := range fds {
		name := fd.Name()
		link := fdDir + "/" + name
		path, err := os.Readlink(link)
		if err != nil || filepath.Base(filepath.Dir(path)) != "presence" {
			continue
		}
		id, ok := strings.CutSuffix(filepath.Base(path), ".lock")
		if !ok || id == "" {
			continue
		}
		if !procHoldsFlockWrite(root, pid, name) {
			continue
		}
		agyBeforeRecheck(pid, name)
		if now, err := os.Readlink(link); err != nil || now != path {
			continue
		}
		if id == conv {
			return false
		}
		other = true
	}
	return other
}

// procHoldsFlockWrite reports whether pid holds an exclusive flock on fd,
// read from <root>/<pid>/fdinfo/<fd>.
func procHoldsFlockWrite(root string, pid int, fd string) bool {
	raw, err := os.ReadFile(root + "/" + strconv.Itoa(pid) + "/fdinfo/" + fd)
	if err != nil {
		return false
	}
	for line := range strings.Lines(string(raw)) {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[0] == "lock:" &&
			slices.Contains(fields, "FLOCK") && slices.Contains(fields, "WRITE") {
			return true
		}
	}
	return false
}

// agyCmdlineCap bounds /proc/<pid>/cmdline reads so an oversized prompt does
// not allocate unboundedly while still capturing leading flags.
const agyCmdlineCap = 64 << 10

// agyHeadless reports whether the agy ancestor that started this process was
// launched non-interactively (-p/--print/--prompt, --input-format stream-json,
// or `agy acp`). Unknown (no agy ancestor, or unreadable/overwritten cmdline)
// returns false.
func agyHeadless() bool {
	return agyHeadlessIn(agyProcFS, agyHookProc().PID)
}

func agyHeadlessIn(root string, pid int) bool {
	args, ok := procCmdline(root, pid)
	return ok && clientproc.AgyHeadlessArgs(args)
}

// procCmdline reads pid's NUL-separated arguments from <root>/<pid>/cmdline.
func procCmdline(root string, pid int) ([]string, bool) {
	if pid <= 0 {
		return nil, false
	}
	f, err := os.Open(root + "/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		return nil, false
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, agyCmdlineCap+1))
	if err != nil || len(raw) == 0 {
		return nil, false
	}
	if len(raw) > agyCmdlineCap {
		i := bytes.LastIndexByte(raw[:agyCmdlineCap], 0)
		if i < 0 {
			return nil, false
		}
		raw = raw[:i+1]
	}
	args := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
	// A process that overwrote its title leaves empty NUL-separated arguments.
	if len(args) > 2 && strings.Join(args[1:], "") == "" {
		return nil, false
	}
	return args, true
}
