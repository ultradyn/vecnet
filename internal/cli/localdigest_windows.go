//go:build windows

package cli

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// localDigestIdentity describes the state of an opened executable. A file system
// without file IDs or change times cannot show a replacement.
func localDigestIdentity(f *os.File) (localDigestEntry, bool) {
	h := windows.Handle(f.Fd())
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return localDigestEntry{}, false
	}
	var basic struct { // FILE_BASIC_INFO
		_              [3]int64
		ChangeTime     windows.Filetime
		FileAttributes uint32
		_              uint32
	}
	if err := windows.GetFileInformationByHandleEx(h, windows.FileBasicInfo, (*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic))); err != nil {
		return localDigestEntry{}, false
	}
	id := uint64(info.FileIndexHigh)<<32 | uint64(info.FileIndexLow)
	if id == 0 || basic.ChangeTime == (windows.Filetime{}) {
		return localDigestEntry{}, false
	}
	return localDigestEntry{Size: int64(info.FileSizeHigh)<<32 | int64(info.FileSizeLow), Modified: info.LastWriteTime.Nanoseconds(), Changed: basic.ChangeTime.Nanoseconds(), File: id}, true
}
