//go:build unix

package cli

import (
	"os"
	"syscall"
)

// hookAuditOpen opens file for the audit's bounded reads without waiting:
// O_NONBLOCK keeps a FIFO at the path from holding the open until a writer
// comes, and has no effect on a regular file. The caller checks the handle,
// not the name, is a regular file before reading it.
func hookAuditOpen(file string) (*os.File, error) {
	return os.OpenFile(file, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
