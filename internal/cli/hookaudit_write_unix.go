//go:build unix

package cli

import (
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// Write once without waiting for a native pipe/terminal/socket to drain.
// Do not use os.File.Write: Go may wait in its poller even on O_NONBLOCK.
// The status flags are shared with duplicates of the descriptor, so restore
// them before dispatch, and do not retry or wait with the flag set.
func hookAuditWrite(w io.Writer, data []byte) {
	f, ok := w.(*os.File)
	if !ok {
		_, _ = w.Write(data)
		return
	}
	rc, err := f.SyscallConn()
	if err != nil {
		return
	}
	hookGuardSIGPIPE(func() {
		_ = rc.Write(func(raw uintptr) bool {
			flags, err := unix.FcntlInt(raw, unix.F_GETFL, 0)
			if err != nil {
				return true
			}
			if flags&unix.O_NONBLOCK == 0 {
				if _, err := unix.FcntlInt(raw, unix.F_SETFL, flags|unix.O_NONBLOCK); err != nil {
					return true
				}
				defer unix.FcntlInt(raw, unix.F_SETFL, flags)
			}
			_, _ = unix.Write(int(raw), data)
			return true
		})
	})
}
