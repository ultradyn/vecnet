//go:build !windows

package cli

import (
	"os"

	"github.com/XertroV/vecnet/internal/platform"
)

func createHookTemporary(dir, pattern string) (*os.File, error) {
	return platform.CreateTemp(dir, pattern)
}

// copyHookAccess is for Windows: here the mode has all permissions.
func copyHookAccess(from, to string) error { return nil }
