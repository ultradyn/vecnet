//go:build windows

package cli

import (
	"context"
	"io"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// hookPipeInfo is FILE_PIPE_LOCAL_INFORMATION (MS-FSCC 2.4.38). It has the write
// quota that remains on this handle; GetNamedPipeInfo has only the capacity.
type hookPipeInfo struct {
	Type, Configuration, MaximumInstances, CurrentInstances    uint32
	InboundQuota, ReadAvailable, OutboundQuota, WriteAvailable uint32
	State, End                                                 uint32
}

// hookPipeMode is FILE_PIPE_INFORMATION (MS-FSCC 2.4.37).
type hookPipeMode struct{ Read, Completion uint32 }

const (
	hookPipeModeClass = 23 // FilePipeInformation
	hookPipeInfoClass = 24 // FilePipeLocalInformation
	hookPipeNowait    = 1  // FILE_PIPE_COMPLETE_OPERATION: a write returns at once
	hookPipeServerEnd = 1  // FILE_PIPE_SERVER_END
)

// capacity is the whole buffer that this end writes into.
func (i hookPipeInfo) capacity() uint32 {
	if i.End == hookPipeServerEnd {
		return i.OutboundQuota
	}
	return i.InboundQuota
}

func hookWindowsPipeInfo(file *os.File) (hookPipeInfo, error) {
	var info hookPipeInfo
	var ios windows.IO_STATUS_BLOCK
	e := windows.NtQueryInformationFile(windows.Handle(file.Fd()), &ios, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), hookPipeInfoClass)
	return info, e
}

func hookWindowsPipeMode(file *os.File) (hookPipeMode, error) {
	var mode hookPipeMode
	var ios windows.IO_STATUS_BLOCK
	e := windows.NtQueryInformationFile(windows.Handle(file.Fd()), &ios, (*byte)(unsafe.Pointer(&mode)), uint32(unsafe.Sizeof(mode)), hookPipeModeClass)
	return mode, e
}

func hookSetWindowsPipeMode(file *os.File, mode hookPipeMode) error {
	var ios windows.IO_STATUS_BLOCK
	return windows.NtSetInformationFile(windows.Handle(file.Fd()), &ios, (*byte)(unsafe.Pointer(&mode)), uint32(unsafe.Sizeof(mode)), hookPipeModeClass)
}

// hookWindowsPipeRoom reports how many bytes one write can put into the pipe
// without waiting. A hook has exactly one writer and a reader only makes room,
// so a write that fits after this check never stalls halfway.
//
// While a read waits on an empty pipe, Windows takes the size of that read off
// the quota, down to 0, although the whole buffer is free. A Go or Python parent
// that collects the output while the hook runs has such a read waiting. When need
// does not fit, the two cases are told apart as Cygwin does it (select.cc,
// pipe_data_available): Windows refuses to make a pipe nonblocking while it holds
// unread bytes. A pipe that is too small for need is not asked: that would change
// its mode again and again for nothing.
func hookWindowsPipeRoom(file *os.File, need int) (int, error) {
	info, e := hookWindowsPipeInfo(file)
	if e != nil {
		return 0, e
	}
	if int(info.WriteAvailable) >= need || int(info.capacity()) < need {
		return int(info.WriteAvailable), nil
	}
	mode, e := hookWindowsPipeMode(file)
	if e != nil || mode.Completion == hookPipeNowait {
		// Already nonblocking: the change back could be refused, so do not ask.
		return int(info.WriteAvailable), nil
	}
	if hookSetWindowsPipeMode(file, hookPipeMode{Read: mode.Read, Completion: hookPipeNowait}) != nil {
		return int(info.WriteAvailable), nil
	}
	// Only the change to nonblocking can be refused for unread bytes.
	if e := hookSetWindowsPipeMode(file, mode); e != nil {
		return 0, e
	}
	return int(info.capacity()), nil
}
func hookAtomicPipe(w io.Writer) (func(context.Context, []byte) error, bool) {
	file, ok := w.(*os.File)
	if !ok {
		return nil, false
	}
	typ, e := windows.GetFileType(windows.Handle(file.Fd()))
	if e != nil || typ != windows.FILE_TYPE_PIPE {
		return nil, false
	}
	return func(ctx context.Context, data []byte) error {
		return hookGatedWrite(ctx, data, func() (int, error) { return hookWindowsPipeRoom(file, len(data)) }, func(data []byte) (int, error) {
			var n uint32
			e := windows.WriteFile(windows.Handle(file.Fd()), data, &n, nil)
			return int(n), e
		})
	}, true
}
