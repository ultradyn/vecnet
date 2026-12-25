//go:build unix

package cli

import (
	"os"

	"golang.org/x/sys/unix"
)

// localDigestIdentity describes the state of an opened executable.
func localDigestIdentity(f *os.File) (localDigestEntry, bool) {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return localDigestEntry{}, false
	}
	return localDigestEntry{Size: st.Size, Modified: st.Mtim.Nano(), Changed: st.Ctim.Nano(), File: st.Ino}, true
}
