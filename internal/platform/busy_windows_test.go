//go:build windows

package platform

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// busyFiles makes a private directory with a target and its replacement.
func busyFiles(t *testing.T) (next, target string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "private")
	if e := MkdirAll(dir, 0700); e != nil {
		t.Fatal(e)
	}
	next, target = filepath.Join(dir, "next"), filepath.Join(dir, "target")
	for _, p := range []string{next, target} {
		f, e := OpenFile(p, os.O_CREATE|os.O_WRONLY, 0600)
		if e != nil {
			t.Fatal(e)
		}
		if _, e = f.WriteString(filepath.Base(p)); e != nil {
			t.Fatal(e)
		}
		if e = f.Close(); e != nil {
			t.Fatal(e)
		}
	}
	return next, target
}

// onBusy replaces the wait between attempts with fn, so a test decides after
// how many refusals the other process lets go. It returns the waits asked for.
func onBusy(t *testing.T, fn func(attempt int)) *[]time.Duration {
	t.Helper()
	waits := new([]time.Duration)
	saved := BusySleep
	BusySleep = func(d time.Duration) {
		*waits = append(*waits, d)
		fn(len(*waits))
	}
	t.Cleanup(func() { BusySleep = saved })
	return waits
}

func sum(waits []time.Duration) (total time.Duration) {
	for _, d := range waits {
		total += d
	}
	return total
}

func TestReplaceWaitsForReader(t *testing.T) {
	next, target := busyFiles(t)
	reader, e := os.Open(target)
	if e != nil {
		t.Fatal(e)
	}
	defer reader.Close()
	waits := onBusy(t, func(attempt int) {
		if attempt == 3 {
			reader.Close()
		}
	})
	if e = Replace(next, target); e != nil {
		t.Fatalf("replace failed although the reader let go: %v", e)
	}
	if len(*waits) != 3 {
		t.Fatalf("waited %d times, want 3", len(*waits))
	}
	if raw, e := os.ReadFile(target); e != nil || string(raw) != "next" {
		t.Fatalf("target: %q %v", raw, e)
	}
}

// Replace runs under state locks, so a reader that never lets go has to cost
// less than a hook's budget. An explicit limit is the caller's own.
func TestReplaceGivesUpWithinItsLimit(t *testing.T) {
	next, target := busyFiles(t)
	reader, e := os.Open(target)
	if e != nil {
		t.Fatal(e)
	}
	defer reader.Close()
	for name, c := range map[string]struct {
		replace func() error
		limit   time.Duration
	}{
		"default": {func() error { return Replace(next, target) }, 500 * time.Millisecond},
		"longer":  {func() error { return ReplaceWithin(next, target, 10*time.Second) }, 10 * time.Second},
	} {
		waits := onBusy(t, func(int) {})
		e := c.replace()
		if !errors.Is(e, windows.ERROR_ACCESS_DENIED) && !errors.Is(e, windows.ERROR_SHARING_VIOLATION) {
			t.Fatalf("%s: error %v", name, e)
		}
		var link *os.LinkError
		if !errors.As(e, &link) || link.New != target {
			t.Fatalf("%s: the error does not name the file: %v", name, e)
		}
		if got := sum(*waits); got != c.limit {
			t.Fatalf("%s: waited %v, want %v", name, got, c.limit)
		}
	}
	if raw, e := os.ReadFile(target); e != nil || string(raw) != "target" {
		t.Fatalf("target: %q %v", raw, e)
	}
}

// A directory in the way is refused with the same code but never clears.
func TestReplaceDirectoryTargetReturnsAtOnce(t *testing.T) {
	next, _ := busyFiles(t)
	waits := onBusy(t, func(int) {})
	if e := Replace(next, t.TempDir()); e == nil {
		t.Fatal("replaced a directory")
	}
	if len(*waits) != 0 {
		t.Fatalf("waited %v for a directory", sum(*waits))
	}
}
