//go:build unix

package cli

import (
	"fmt"
	"os"
	"syscall"
)

// openPiRegular opens path read-only without ever blocking: O_NONBLOCK
// keeps a FIFO (or a device) from holding the open until a writer appears,
// and the type is then checked on the handle itself, so a path swapped
// between a stat and the open cannot reintroduce the hang.
func openPiRegular(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("hook install: %s is not a regular file; move it aside or pass --settings with another path", path)
	}
	return f, nil
}
