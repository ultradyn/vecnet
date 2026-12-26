//go:build !linux

package cli

import "context"

// Here nothing tells which copy a running launcher was started with.
func launcherPruneBinaries(context.Context, launcherManaged) {}
