//go:build windows

package cli

import (
	"os"

	"github.com/XertroV/vecnet/internal/platform"
)

// hookAuditOpen opens file for the audit's bounded reads. No filesystem path
// on Windows names a pipe, so a plain open cannot wait on one; the caller
// checks the opened handle, not the name, is a regular file before reading.
func hookAuditOpen(file string) (*os.File, error) {
	return platform.Open(file)
}
