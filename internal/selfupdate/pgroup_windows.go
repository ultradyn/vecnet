//go:build windows

package selfupdate

import (
	"os/exec"
	"time"
)

// ownProcessGroup does nothing on Windows, where one-click update is never
// offered.
func ownProcessGroup(*exec.Cmd, time.Duration) {}
