//go:build windows

package platform

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func currentSID() (*windows.SID, error) {
	u, e := windows.GetCurrentProcessToken().GetTokenUser()
	if e != nil {
		return nil, e
	}
	return u.User.Sid, nil
}

// Windows servicing owns standard Program Files/System32 executables. It is
// trusted only for shared-readable software, never private client authority.
func trustedInstaller(sid *windows.SID) bool {
	return sid.String() == "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"
}
func privateSD() (*windows.SECURITY_DESCRIPTOR, error) {
	sid, e := currentSID()
	if e != nil {
		return nil, e
	}
	return windows.SecurityDescriptorFromString("O:" + sid.String() + "D:P(A;OICI;FA;;;" + sid.String() + ")(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)")
}

// CheckFile validates the opened object, never a second pathname lookup. Reparse
// points, device files and hard-linked authority files cannot become trusted.
func CheckFile(f *os.File, directory, private bool) error {
	h := windows.Handle(f.Fd())
	typ, e := windows.GetFileType(h)
	if e != nil {
		return e
	}
	if typ != windows.FILE_TYPE_DISK {
		return fmt.Errorf("private state must be on a local disk")
	}
	var info windows.ByHandleFileInformation
	if e = windows.GetFileInformationByHandle(h, &info); e != nil {
		return e
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return fmt.Errorf("reparse points are not private state")
	}
	isDir := info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
	if isDir != directory || !directory && info.NumberOfLinks != 1 {
		return &os.PathError{Op: "check private state", Path: f.Name(), Err: fmt.Errorf("private state requires a single-link regular file or directory: want_directory=%t is_directory=%t links=%d attributes=%#x private=%t", directory, isDir, info.NumberOfLinks, info.FileAttributes, private)}
	}
	sd, e := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if e != nil {
		return e
	}
	owner, _, e := sd.Owner()
	if e != nil {
		return e
	}
	sid, e := currentSID()
	if e != nil {
		return e
	}
	trustedOwner := windows.EqualSid(owner, sid) || !private && (owner.IsWellKnown(windows.WinLocalSystemSid) || owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) || trustedInstaller(owner))
	if !trustedOwner {
		return fmt.Errorf("private state is owned by another Windows user")
	}
	acl, _, e := sd.DACL()
	if e != nil {
		return e
	}
	if acl == nil {
		return fmt.Errorf("private state has an unrestricted DACL")
	}
	// Unknown allow ACE types fail closed. INHERIT_ONLY entries do not grant
	// access to this object. Deny entries only restrict access further.
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if e = windows.GetAce(acl, i, &ace); e != nil {
			return e
		}
		if ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 || ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE {
			continue
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return fmt.Errorf("unsupported private-state ACL entry")
		}
		trustee := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		trusted := windows.EqualSid(trustee, sid) || trustee.IsWellKnown(windows.WinLocalSystemSid) || trustee.IsWellKnown(windows.WinBuiltinAdministratorsSid) || !private && trustedInstaller(trustee)
		mask := uint32(ace.Mask)
		dangerous := mask != 0
		if !private {
			dangerous = mask&(windows.GENERIC_WRITE|windows.GENERIC_ALL|windows.FILE_WRITE_DATA|windows.FILE_APPEND_DATA|windows.FILE_WRITE_EA|windows.FILE_WRITE_ATTRIBUTES|windows.DELETE|windows.WRITE_DAC|windows.WRITE_OWNER|0x40) != 0
		}
		if !trusted && dangerous {
			return fmt.Errorf("private state is accessible to another Windows user")
		}
	}
	return nil
}

func ntError(e error) error {
	var status windows.NTStatus
	if errors.As(e, &status) {
		return status.Errno()
	}
	return e
}

// OpenAt resolves one safe name relative to a pinned directory handle. Both
// directories and files omit FILE_SHARE_DELETE so a held lock cannot be unlinked
// and replaced by a second lock. Directory-relative opens also prevent junction
// swaps in the inventory's authority namespace.
func openAt(dir *os.File, name string, flags int, directory, create bool) (*os.File, error) {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\:\x00") {
		return nil, fmt.Errorf("invalid private state name")
	}
	object, e := windows.NewNTUnicodeString(name)
	if e != nil {
		return nil, e
	}
	oa := windows.OBJECT_ATTRIBUTES{Length: uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})), RootDirectory: windows.Handle(dir.Fd()), ObjectName: object, Attributes: windows.OBJ_CASE_INSENSITIVE | windows.OBJ_DONT_REPARSE}
	access := uint32(windows.GENERIC_READ | windows.SYNCHRONIZE | windows.READ_CONTROL)
	if flags&(os.O_WRONLY|os.O_RDWR) != 0 {
		access |= windows.GENERIC_WRITE | windows.WRITE_DAC
	}
	disposition := uint32(windows.FILE_OPEN)
	if create || flags&os.O_CREATE != 0 {
		disposition = windows.FILE_OPEN_IF
	}
	if flags&os.O_EXCL != 0 && flags&os.O_CREATE != 0 {
		disposition = windows.FILE_CREATE
	}
	// Windows gives the descriptor to a new object and ignores it when it opens one
	// that exists. Making it takes a third of the time of an open.
	if disposition != windows.FILE_OPEN {
		if oa.SecurityDescriptor, e = privateSD(); e != nil {
			return nil, e
		}
	}
	options := uint32(windows.FILE_OPEN_REPARSE_POINT | windows.FILE_SYNCHRONOUS_IO_NONALERT)
	if directory {
		options |= windows.FILE_DIRECTORY_FILE
	} else {
		options |= windows.FILE_NON_DIRECTORY_FILE
	}
	// Only a read of an existing file can meet a replacement in progress.
	limit := time.Duration(0)
	if !directory && !create && flags == os.O_RDONLY {
		limit = BusyLimit
	}
	var h windows.Handle
	e = whileBusy(filepath.Join(dir.Name(), name), limit, windows.FILE_ATTRIBUTE_DIRECTORY, access, func() error {
		var ios windows.IO_STATUS_BLOCK
		return ntError(windows.NtCreateFile(&h, access, &oa, &ios, nil, windows.FILE_ATTRIBUTE_NORMAL, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, disposition, options, 0, 0))
	})
	if e != nil {
		return nil, &os.PathError{Op: "open", Path: filepath.Join(dir.Name(), name), Err: e}
	}
	f := os.NewFile(uintptr(h), filepath.Join(dir.Name(), name))
	var info windows.ByHandleFileInformation
	if e = windows.GetFileInformationByHandle(h, &info); e != nil || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		f.Close()
		if e == nil {
			e = fmt.Errorf("reparse point refused")
		}
		return nil, e
	}
	return f, nil
}
func OpenAt(dir *os.File, name string, flags int, mode os.FileMode) (*os.File, error) {
	f, e := openAt(dir, name, flags, false, false)
	if e != nil {
		return nil, e
	}
	if e = CheckFile(f, false, true); e != nil {
		f.Close()
		return nil, e
	}
	// Validate owner, ACL, type and link count BEFORE any destructive action.
	if flags&os.O_TRUNC != 0 {
		if e = f.Truncate(0); e != nil {
			f.Close()
			return nil, e
		}
	}
	return f, nil
}

func openDir(path string, create bool) (*os.File, error) {
	abs, e := filepath.Abs(path)
	if e != nil {
		return nil, e
	}
	volume := filepath.VolumeName(abs)
	if volume == "" || strings.HasPrefix(volume, "\\\\") {
		return nil, fmt.Errorf("private state requires an absolute local disk path")
	}
	root := volume + string(filepath.Separator)
	p, e := windows.UTF16PtrFromString(root)
	if e != nil {
		return nil, e
	}
	h, e := windows.CreateFile(p, windows.GENERIC_READ|windows.READ_CONTROL, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if e != nil {
		return nil, e
	}
	dir := os.NewFile(uintptr(h), root)
	rel := strings.TrimPrefix(abs, root)
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		next, err := openAt(dir, part, os.O_RDONLY, true, create)
		dir.Close()
		if err != nil {
			return nil, err
		}
		dir = next
	}
	return dir, nil
}
func OpenDir(path string) (*os.File, error) { return openDir(path, false) }

// OpenWindowsDirAt opens one existing directory component relative to a held parent.
// It refuses reparse points and omits delete sharing, like OpenDir. The caller
// must check the returned handle's owner/permissions for its trust policy.
func OpenWindowsDirAt(parent *os.File, name string) (*os.File, error) {
	return openAt(parent, name, os.O_RDONLY, true, false)
}

func MkdirAll(path string, mode os.FileMode) error {
	dir, e := openDir(path, true)
	if e != nil {
		return e
	}
	return dir.Close()
}

// MkdirTemp creates a new directory with an explicit TokenUser owner and
// protected private DACL. Inheriting a parent's DACL alone does not set its owner.
func MkdirTemp(dir, pattern string) (string, error) {
	if strings.ContainsAny(pattern, `/\`) {
		return "", errors.New("temporary directory pattern contains a separator")
	}
	if dir == "" {
		dir = os.TempDir()
	}
	parent, err := OpenDir(dir)
	if err != nil {
		return "", err
	}
	defer parent.Close()
	for range 100 {
		name := pattern + rand.Text()
		if i := strings.LastIndexByte(pattern, '*'); i >= 0 {
			name = pattern[:i] + rand.Text() + pattern[i+1:]
		}
		f, err := openAt(parent, name, os.O_CREATE|os.O_EXCL, true, true)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		err = CheckFile(f, true, true)
		closeErr := f.Close()
		if err != nil {
			return "", err
		}
		if closeErr != nil {
			return "", closeErr
		}
		return filepath.Join(dir, name), nil
	}
	return "", os.ErrExist
}
func OpenFile(path string, flags int, mode os.FileMode) (*os.File, error) {
	dir, e := OpenDir(filepath.Dir(path))
	if e != nil {
		return nil, e
	}
	defer dir.Close()
	return OpenAt(dir, filepath.Base(path), flags, mode)
}
func CheckPath(path string, directory, private bool) error {
	var f *os.File
	var e error
	if directory {
		f, e = OpenDir(path)
	} else {
		dir, err := OpenDir(filepath.Dir(path))
		if err != nil {
			return err
		}
		defer dir.Close()
		f, e = openAt(dir, filepath.Base(path), os.O_RDONLY, false, false)
	}
	if e != nil {
		return e
	}
	defer f.Close()
	return CheckFile(f, directory, private)
}
func TryLock(f *os.File) (bool, error) { return tryLock(f, windows.LOCKFILE_EXCLUSIVE_LOCK) }
func tryLock(f *os.File, mode uint32) (bool, error) {
	e := windows.LockFileEx(windows.Handle(f.Fd()), mode|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &windows.Overlapped{})
	if errors.Is(e, windows.ERROR_LOCK_VIOLATION) || errors.Is(e, windows.ERROR_IO_PENDING) {
		return false, nil
	}
	return e == nil, e
}
func Unlock(f *os.File) error {
	return windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &windows.Overlapped{})
}
func Lock(ctx context.Context, f *os.File) (func(), error) {
	return lock(ctx, f, windows.LOCKFILE_EXCLUSIVE_LOCK)
}

// LockShared is Lock for holders that do not exclude each other, only those of Lock.
func LockShared(ctx context.Context, f *os.File) (func(), error) { return lock(ctx, f, 0) }

func lock(ctx context.Context, f *os.File, mode uint32) (func(), error) {
	for {
		if e := ctx.Err(); e != nil {
			return nil, e
		}
		ok, e := tryLock(f, mode)
		if e != nil {
			return nil, e
		}
		if ok {
			return func() { _ = Unlock(f) }, nil
		}
		t := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
	}
}
func SyncDir(f *os.File) error { return nil }

// BusySleep waits between two attempts on a busy file. Tests replace it.
var BusySleep = time.Sleep

func isBusy(e error) bool {
	return errors.Is(e, windows.ERROR_ACCESS_DENIED) || errors.Is(e, windows.ERROR_SHARING_VIOLATION) || errors.Is(e, ErrChanging)
}

// ntPath returns the name that the NT calls use for path.
func ntPath(path string) (string, error) {
	path, e := filepath.Abs(path)
	if e != nil {
		return "", e
	}
	switch {
	case strings.HasPrefix(path, `\\?\`), strings.HasPrefix(path, `\\.\`):
		path = path[4:]
	case strings.HasPrefix(path, `\\`):
		path = `UNC\` + path[2:]
	}
	return `\??\` + path, nil
}

// openStatus opens path for access, sharing everything, closes it and returns
// the NT status. A Win32 error is the same for missing rights and for a file
// that is just being replaced; the status is not. The directory stays closed,
// because the user can lack the rights to that too.
func openStatus(path string, access uint32) error {
	path, e := ntPath(path)
	if e != nil {
		return e
	}
	name, e := windows.NewNTUnicodeString(path)
	if e != nil {
		return e
	}
	oa := windows.OBJECT_ATTRIBUTES{Length: uint32(unsafe.Sizeof(windows.OBJECT_ATTRIBUTES{})), ObjectName: name, Attributes: windows.OBJ_CASE_INSENSITIVE}
	options := uint32(windows.FILE_SYNCHRONOUS_IO_NONALERT)
	if access&windows.DELETE != 0 {
		options |= windows.FILE_OPEN_REPARSE_POINT // a link is replaced itself
	}
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	var h windows.Handle
	var ios windows.IO_STATUS_BLOCK
	if e = windows.NtCreateFile(&h, access|windows.SYNCHRONIZE, &oa, &ios, nil, 0, share, windows.FILE_OPEN, options, 0, 0); e == nil {
		windows.CloseHandle(h)
	}
	return e
}

// hasAttribute reports whether path exists with one of the given attributes.
func hasAttribute(path string, attributes uint32) bool {
	p, e := windows.UTF16PtrFromString(path)
	if e != nil {
		return false
	}
	found, e := windows.GetFileAttributes(p)
	return e == nil && found&attributes != 0
}

// whileBusy repeats op while Windows refuses it because another process has
// path open. A path with one of the final attributes, or without the right to
// the access that op needs, is refused with the same error and stays so, which
// ends the attempts. The limit counts the waits, not the clock, so a process that
// was stopped for a while still gets all of them.
func whileBusy(path string, limit time.Duration, final, access uint32, op func() error) error {
	asked := false
	for pause := time.Millisecond; ; pause = min(2*pause, 50*time.Millisecond) {
		e := op()
		if limit <= 0 || !isBusy(e) || hasAttribute(path, final) {
			return e
		}
		if !asked && errors.Is(e, windows.ERROR_ACCESS_DENIED) {
			asked = true
			if openStatus(path, access) == windows.STATUS_ACCESS_DENIED {
				return e
			}
		}
		pause = min(pause, limit)
		BusySleep(pause)
		limit -= pause
	}
}

// Replace renames old over new. Windows refuses that while any process has new
// open, even for reading, so a refusal is retried for BusyLimit.
func Replace(old, new string) error { return ReplaceIf(old, new, BusyLimit, nil) }

// ReplaceIf is Replace with another limit and, for a file that other programs
// write too, a check. The program that new is waited for may be changing it, so
// check runs before each attempt, and its error ends them. While check itself
// finds the file busy, or returns ErrChanging, the wait goes on, so it needs no
// retry of its own.
func ReplaceIf(old, new string, limit time.Duration, check func() error) error {
	a, e := windows.UTF16PtrFromString(old)
	if e != nil {
		return e
	}
	b, e := windows.UTF16PtrFromString(new)
	if e != nil {
		return e
	}
	checked, access := false, uint32(windows.DELETE)
	if check != nil {
		access |= windows.GENERIC_READ // the check reads new
	}
	e = whileBusy(new, limit, windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_READONLY, access, func() error {
		if check != nil {
			if e := check(); e != nil {
				checked = !isBusy(e)
				return e
			}
		}
		return windows.MoveFileEx(a, b, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
	})
	if e == nil || checked {
		return e
	}
	if errors.Is(e, windows.ERROR_ACCESS_DENIED) {
		e = whyDenied(new, access, e)
	}
	return &os.LinkError{Op: "rename", Old: old, New: new, Err: e}
}

// whyDenied tells what kept path from being replaced. Windows denies access for
// a read-only file and for one that another process has open, as it does for
// missing rights. Only missing rights also deny an open for access.
func whyDenied(path string, access uint32, denied error) error {
	if hasAttribute(path, windows.FILE_ATTRIBUTE_DIRECTORY) {
		return denied
	}
	if hasAttribute(path, windows.FILE_ATTRIBUTE_READONLY) {
		return errReadOnly
	}
	switch openStatus(path, access) {
	case nil, windows.STATUS_SHARING_VIOLATION, windows.STATUS_DELETE_PENDING:
		return windows.ERROR_SHARING_VIOLATION
	}
	return denied
}

// Busy reports that a file could not be read or replaced because another program
// had it open, which nobody has to repair.
func Busy(e error) bool { return errors.Is(e, windows.ERROR_SHARING_VIOLATION) }

var errReadOnly = fmt.Errorf("the file is read-only: %w", windows.ERROR_ACCESS_DENIED)

// Replaceable reports a file that Replace can never replace. A file that is
// missing, or only busy now, is no such file.
func Replaceable(path string) error {
	if hasAttribute(path, windows.FILE_ATTRIBUTE_READONLY) && !hasAttribute(path, windows.FILE_ATTRIBUTE_DIRECTORY) {
		return &os.PathError{Op: "replace", Path: path, Err: errReadOnly}
	}
	if openStatus(path, windows.DELETE) == windows.STATUS_ACCESS_DENIED {
		return &os.PathError{Op: "replace", Path: path, Err: windows.ERROR_ACCESS_DENIED}
	}
	return nil
}

// Open is os.Open for a file that vecnet replaces. Windows refuses to open it
// at the moment of the replacement, so a refusal is retried like Replace's.
func Open(path string) (f *os.File, e error) {
	e = whileBusy(path, BusyLimit, windows.FILE_ATTRIBUTE_DIRECTORY, windows.GENERIC_READ, func() error {
		f, e = os.Open(path)
		return e
	})
	return f, e
}

// ReadFile is os.ReadFile with the retry of Open.
func ReadFile(path string) (raw []byte, e error) {
	e = whileBusy(path, BusyLimit, windows.FILE_ATTRIBUTE_DIRECTORY, windows.GENERIC_READ, func() error {
		raw, e = os.ReadFile(path)
		return e
	})
	return raw, e
}

// ReadSettled is one os.ReadFile, without a retry, that finds the file busy while
// a program has it open for writing: one that saves in place empties it first.
func ReadSettled(path string) ([]byte, error) {
	p, e := windows.UTF16PtrFromString(path)
	if e != nil {
		return nil, e
	}
	h, e := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if e != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: e}
	}
	f := os.NewFile(uintptr(h), path)
	defer f.Close()
	return io.ReadAll(f)
}

// Background avoids a console flash for noninteractive maintenance.
func Background(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
}

// Canonical resolves junctions as well as symlinks and normalizes the actual
// filesystem spelling, matching Node realpath. filepath.EvalSymlinks on Windows
// can leave mount-point junctions unresolved.
func Canonical(path string) (string, error) {
	p, e := windows.UTF16PtrFromString(path)
	if e != nil {
		return "", e
	}
	h, e := windows.CreateFile(p, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if e != nil {
		return "", &os.PathError{Op: "canonical", Path: path, Err: e}
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, 512)
	for {
		n, e := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
		if e != nil {
			return "", e
		}
		if int(n) < len(buf) {
			result := windows.UTF16ToString(buf[:n])
			if strings.HasPrefix(result, `\\?\UNC\`) {
				result = `\\` + strings.TrimPrefix(result, `\\?\UNC\`)
			} else {
				result = strings.TrimPrefix(result, `\\?\`)
			}
			return filepath.Clean(result), nil
		}
		buf = make([]uint16, n+1)
	}
}

func IsReparse(path string) (bool, error) {
	p, e := windows.UTF16PtrFromString(path)
	if e != nil {
		return false, e
	}
	attributes, e := windows.GetFileAttributes(p)
	if e != nil {
		return false, &os.PathError{Op: "attributes", Path: path, Err: e}
	}
	return attributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0, nil
}

// CancelTree makes the end of cmd's context stop the processes cmd started as
// well. By itself os/exec stops only cmd: git on Windows is a launcher that
// starts the real git and waits, so the real one would run on and keep its
// working directory from being deleted. Call it before cmd starts; cmd must
// come from exec.CommandContext.
func CancelTree(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		var killed error
		// The handle keeps cmd's process id from being given to another process
		// until its children have been looked up.
		err := cmd.Process.WithHandle(func(h uintptr) {
			killed = cmd.Process.Kill()
			killChildren(windows.Handle(h), uint32(cmd.Process.Pid), time.Now().Add(time.Second))
		})
		if err != nil {
			return cmd.Process.Kill()
		}
		return killed
	}
}

// killChildren waits for pid, whose open handle is parent and which has been
// told to end, and then ends its children and theirs. It waits until the given
// time at most, for all of them together. Left alone is what cannot be looked
// at or ended, and a process whose own parent had ended before.
func killChildren(parent windows.Handle, pid uint32, until time.Time) {
	// Ending a process takes a moment, and until then it may start another.
	_, _ = windows.WaitForSingleObject(parent, uint32(max(0, time.Until(until).Milliseconds())))
	life, ok := processLife(parent)
	if !ok {
		return
	}
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return
	}
	defer windows.CloseHandle(snapshot)
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		if entry.ParentProcessID == pid {
			killChild(entry.ProcessID, pid, life, until)
		}
	}
}

// killChild ends pid and what is below it if it is a child of parent, which
// lived for life. Windows reuses process ids, so the snapshot's word is not
// enough: the open process has to name the parent itself, and one that started
// outside the parent's life is the child of another process with the same id.
func killChild(pid, parent uint32, life lifetime, until time.Time) {
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, pid)
	if err != nil {
		return
	}
	defer windows.CloseHandle(h)
	var info windows.PROCESS_BASIC_INFORMATION
	if windows.NtQueryInformationProcess(h, windows.ProcessBasicInformation, unsafe.Pointer(&info), uint32(unsafe.Sizeof(info)), nil) != nil ||
		info.InheritedFromUniqueProcessId != uintptr(parent) {
		return
	}
	if own, ok := processLife(h); !ok || own.born < life.born || own.born > life.ended {
		return
	}
	_ = windows.TerminateProcess(h, 1)
	killChildren(h, pid, until)
}

// lifetime is when a process started and ended, in nanoseconds. One that still
// runs ends at the largest number.
type lifetime struct{ born, ended int64 }

func processLife(h windows.Handle) (lifetime, bool) {
	var created, exited, kernel, user windows.Filetime
	if windows.GetProcessTimes(h, &created, &exited, &kernel, &user) != nil {
		return lifetime{}, false
	}
	life := lifetime{born: created.Nanoseconds(), ended: math.MaxInt64}
	// The exit time means nothing before the process has ended.
	if state, err := windows.WaitForSingleObject(h, 0); err == nil && state == windows.WAIT_OBJECT_0 {
		life.ended = exited.Nanoseconds()
	}
	return life, true
}
