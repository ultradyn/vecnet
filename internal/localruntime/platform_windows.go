//go:build windows

package localruntime

import (
	"context"
	"errors"
	"os"
	"runtime"
	"unsafe"

	"github.com/XertroV/vecnet/internal/platform"
	"golang.org/x/sys/windows"
)

// FileInfo has no trustworthy Windows SID or DACL. Never accept a mode-only
// ownership check: all Windows paths use descriptor checks in windows_files.go.
func owned(os.FileInfo) error {
	return errors.New("Windows runtime requires native descriptor ownership checks")
}

// commandLine asks Windows for the command line of a process. Tests replace it
// where the system cannot tell, as Wine.
var commandLine = func(process windows.Handle) (string, error) {
	// The answer is a string header followed by the text it points to, which has at
	// most 32767 characters. The element type has no pointers, because the garbage
	// collector would take the text for some.
	raw := make([]uint64, 1<<16/8+4)
	if e := windows.NtQueryInformationProcess(process, windows.ProcessCommandLineInformation, unsafe.Pointer(&raw[0]), uint32(len(raw)*8), nil); e != nil {
		return "", e
	}
	line := (*windows.NTUnicodeString)(unsafe.Pointer(&raw[0])).String()
	runtime.KeepAlive(raw)
	return line, nil
}

// eachProcess calls visit with the program and the command line of each running
// process, as far as this user may see them. Those of this user are visible, and no
// other can use a private release.
var eachProcess = func(ctx context.Context, visit func(string)) error {
	// Without command lines a release that Node runs would look unused.
	if _, e := commandLine(windows.CurrentProcess()); e != nil {
		return e
	}
	snapshot, e := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if e != nil {
		return e
	}
	defer windows.CloseHandle(snapshot)
	path := make([]uint16, 1<<15)
	entry := windows.ProcessEntry32{Size: uint32(unsafe.Sizeof(windows.ProcessEntry32{}))}
	for e = windows.Process32First(snapshot, &entry); e == nil; e = windows.Process32Next(snapshot, &entry) {
		if e := ctx.Err(); e != nil {
			return e
		}
		process, e := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, entry.ProcessID)
		if e != nil {
			continue
		}
		if n := uint32(len(path)); windows.QueryFullProcessImageName(process, 0, &path[0], &n) == nil {
			visit(windows.UTF16ToString(path[:n]))
		}
		if line, e := commandLine(process); e == nil {
			visit(line)
		}
		windows.CloseHandle(process)
	}
	if !errors.Is(e, windows.ERROR_NO_MORE_FILES) {
		return e
	}
	return nil
}

func lock(ctx context.Context, path string) (func(), error) {
	f, e := platform.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return nil, e
	}
	unlock, e := platform.Lock(ctx, f)
	if e != nil {
		f.Close()
		return nil, e
	}
	return func() { unlock(); _ = f.Close() }, nil
}
