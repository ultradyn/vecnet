//go:build !linux

package cli

import "os"

func launcherPrivateDir(string, os.FileInfo) bool { return false }
