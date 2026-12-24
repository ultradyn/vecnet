//go:build windows

package cli

import "golang.org/x/sys/windows"

// errReadOnlyFS is what a write to a write-protected volume fails with. Windows
// never returns its syscall.EROFS.
const errReadOnlyFS = windows.ERROR_WRITE_PROTECT
