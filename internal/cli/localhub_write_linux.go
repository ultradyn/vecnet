//go:build linux

package cli

import (
	"context"
	"errors"
	"io"
	"os"
)

// localWrite writes data and tries until ctx ends. After an error, untouched says
// that no byte of data was or will be written.
//
// Clients pass a pipe or a Unix socket as stdout and can stop reading. One
// non-blocking write of at most hookPipeAtomicBytes goes into a pipe in whole or
// not at all. A socket takes a part when its buffer is smaller than twice that and
// a little more; it has 208 KiB by default. For the rest see localPlainWrite.
func localWrite(ctx context.Context, w io.Writer, data []byte) (untouched bool, err error) {
	f, ok := w.(*os.File)
	if !ok {
		return localPlainWrite(ctx, w, data)
	}
	info, err := f.Stat()
	if err != nil || info.Mode()&(os.ModeNamedPipe|os.ModeSocket) == 0 {
		return localPlainWrite(ctx, w, data)
	}
	rc, err := f.SyscallConn()
	if err != nil {
		return true, err
	}
	room := func() (int, error) { return len(data), nil } // the write itself tells
	err = hookGatedWrite(ctx, data, room, func(data []byte) (n int, err error) {
		if e := rc.Write(func(fd uintptr) bool {
			n, err = hookWriteNonblock(int(fd), data)
			return true // hookGatedWrite repeats it, not the poller
		}); e != nil {
			return 0, e
		}
		return n, err
	})
	return !errors.Is(err, io.ErrShortWrite), err
}
