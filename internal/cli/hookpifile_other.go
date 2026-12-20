//go:build !unix && !windows

package cli

import (
	"fmt"
	"os"
)

// openPiRegular opens the regular file at path. These platforms have no
// qualified installer path, but the type is still checked on the handle.
func openPiRegular(path string) (*os.File, error) {
	f, err := os.Open(path)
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
