package store_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/store"
)

// holdsLock reports whether this process holds a POSIX lock on path. It reads
// fdinfo, not /proc/locks: that table is read in pieces and can miss an entry
// while other processes lock and unlock. It never opens path, which would
// drop the locks it looks for.
func holdsLock(t *testing.T, path string) bool {
	t.Helper()
	want, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range fds {
		// A descriptor can close between the listing and these reads.
		info, err := os.Stat("/proc/self/fd/" + fd.Name())
		if err != nil || !os.SameFile(info, want) {
			continue
		}
		detail, err := os.ReadFile("/proc/self/fdinfo/" + fd.Name())
		if err == nil && strings.Contains(string(detail), "POSIX") {
			return true
		}
	}
	return false
}

// Closing any descriptor on a file drops all of the process's POSIX locks on
// it. Without them another SQLite process takes itself for the last user and
// deletes the live WAL, and with it every later commit.
func TestMaintainKeepsSQLiteFileLocks(t *testing.T) {
	if _, err := os.Stat("/proc/self/fdinfo"); err != nil {
		t.Skip("needs /proc:", err)
	}
	db, path := openUnsyncedFixture(t)
	freedPages(t, db)
	files := []string{path, path + "-shm"}
	for _, file := range files {
		if !holdsLock(t, file) {
			t.Fatalf("open pool holds no lock on %s", file)
		}
	}
	r, err := db.Maintain(context.Background(), store.MaintenanceOptions{
		ReclaimPages: 8, Target: maintenanceUntimed,
		AvailableBytes: func(context.Context) (int64, error) { return 1 << 40, nil },
	})
	if err != nil || r.ReclaimedPages == 0 {
		t.Fatalf("reclaim did not run: %+v %v", r, err)
	}
	for _, file := range files {
		if !holdsLock(t, file) {
			t.Errorf("Maintain dropped the lock on %s", file)
		}
	}
}
