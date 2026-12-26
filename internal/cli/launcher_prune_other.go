//go:build !linux

package cli

import "context"

// Here nothing tells which copy a running launcher was started with.
func launcherPruneBinaries(context.Context, launcherManaged, string) {}

// launcherRuns cannot be told here, so that a repair restarts the launcher again.
func launcherRuns(int, launcherManaged) bool { return false }
