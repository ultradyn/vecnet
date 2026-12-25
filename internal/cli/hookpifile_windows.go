//go:build windows

package cli

import (
	"errors"
	"fmt"
	"os"

	"github.com/XertroV/vecnet/internal/platform"
)

// openPiRegular opens the regular file at path. Windows has no FIFOs, but
// the type is checked before the open and again on the handle, so a swapped
// path or a reserved device name is never read blindly. The extension file
// is shared, not private state, so this deliberately does not use
// platform.OpenFile: that enforces the private-state owner and ACL checks,
// which an extension pi itself must load can legitimately fail.
func openPiRegular(path string) (*os.File, error) {
	if info, err := os.Stat(path); err == nil {
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("hook install: %s is not a regular file; move it aside or pass --settings with another path", path)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	f, err := platform.Open(path)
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
