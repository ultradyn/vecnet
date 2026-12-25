//go:build !unix && !windows

package cli

import "os"

// Without an identity every process reads the executable.
func localDigestIdentity(*os.File) (localDigestEntry, bool) { return localDigestEntry{}, false }
