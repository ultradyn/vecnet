//go:build !windows

package cli

import "syscall"

// errReadOnlyFS is what a write to a read-only file system fails with.
const errReadOnlyFS = syscall.EROFS
