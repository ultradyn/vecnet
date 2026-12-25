//go:build windows

package platform

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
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

// openExclusive holds path the way a replacement in progress does: no other
// open is allowed until it is closed.
func openExclusive(t *testing.T, path string) windows.Handle {
	t.Helper()
	p, e := windows.UTF16PtrFromString(path)
	if e != nil {
		t.Fatal(e)
	}
	h, e := windows.CreateFile(p, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if e != nil {
		t.Fatal(e)
	}
	return h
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
		"longer":  {func() error { return ReplaceIf(next, target, 10*time.Second, nil) }, 10 * time.Second},
	} {
		waits := onBusy(t, func(int) {})
		e := c.replace()
		// Not the denied access that Windows answers: nobody has to fix rights.
		if !errors.Is(e, windows.ERROR_SHARING_VIOLATION) || errors.Is(e, os.ErrPermission) {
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

// The error tells a file in use from missing rights, which Windows does not.
func TestReplaceTellsBusyFromDenied(t *testing.T) {
	next, target := busyFiles(t)
	onBusy(t, func(int) {})
	p, e := windows.UTF16PtrFromString(target)
	if e != nil {
		t.Fatal(e)
	}
	h, e := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, 0, 0)
	if e != nil {
		t.Fatal(e)
	}
	// Some versions of Windows replace a file whose reader allows deletion.
	if e := Replace(next, target); e != nil && !Busy(e) {
		t.Errorf("a reader that allows deletion: %v", e)
	}
	windows.CloseHandle(h)
	dir := filepath.Join(filepath.Dir(target), "dir")
	if e := os.Mkdir(dir, 0700); e != nil {
		t.Fatal(e)
	}
	if e := Replace(target, dir); e == nil || Busy(e) || !errors.Is(e, os.ErrPermission) {
		t.Errorf("a directory in the way: %v", e)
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

func TestReadWaitsForReplacement(t *testing.T) {
	_, target := busyFiles(t)
	for name, read := range map[string]func() error{
		"ReadFile": func() error {
			raw, e := ReadFile(target)
			if e == nil && string(raw) != "target" {
				t.Fatalf("read %q", raw)
			}
			return e
		},
		"OpenFile": func() error {
			f, e := OpenFile(target, os.O_RDONLY, 0)
			if e == nil {
				f.Close()
			}
			return e
		},
		"CheckPath": func() error { return CheckPath(target, false, true) },
	} {
		h := openExclusive(t, target)
		waits := onBusy(t, func(attempt int) {
			if attempt == 2 {
				windows.CloseHandle(h)
			}
		})
		if e := read(); e != nil {
			t.Fatalf("%s failed although the replacement finished: %v", name, e)
		}
		if len(*waits) != 2 {
			t.Fatalf("%s waited %d times, want 2", name, len(*waits))
		}
	}
}

func TestReadGivesUpWithinItsLimit(t *testing.T) {
	_, target := busyFiles(t)
	h := openExclusive(t, target)
	defer windows.CloseHandle(h)
	waits := onBusy(t, func(int) {})
	if _, e := ReadFile(target); !errors.Is(e, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("error %v", e)
	}
	if got := sum(*waits); got != 500*time.Millisecond {
		t.Fatalf("waited %v", got)
	}
}

// What a wait cannot change is reported at once, and a lock file is opened
// for writing: its holder is asked through the lock, never through a retry.
func TestReadReturnsAtOnce(t *testing.T) {
	_, target := busyFiles(t)
	waits := onBusy(t, func(int) {})
	if _, e := ReadFile(target + ".absent"); !errors.Is(e, os.ErrNotExist) {
		t.Fatalf("absent file: %v", e)
	}
	if _, e := ReadFile(filepath.Dir(target)); e == nil {
		t.Fatal("read a directory")
	}
	if _, e := OpenFile(filepath.Dir(target), os.O_RDONLY, 0); e == nil {
		t.Fatal("opened a directory as a file")
	}
	h := openExclusive(t, target)
	defer windows.CloseHandle(h)
	if _, e := OpenFile(target, os.O_CREATE|os.O_RDWR, 0600); !errors.Is(e, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("open for writing: %v", e)
	}
	if len(*waits) != 0 {
		t.Fatalf("waited %v", sum(*waits))
	}
}

// So is a read-only target, and the error says that it is one.
func TestReplaceReadOnlyTargetReturnsAtOnce(t *testing.T) {
	next, target := busyFiles(t)
	if e := Replaceable(target); e != nil {
		t.Fatalf("an ordinary file: %v", e)
	}
	if e := os.Chmod(target, 0400); e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { os.Chmod(target, 0600) })
	waits := onBusy(t, func(int) {})
	for name, e := range map[string]error{"Replace": Replace(next, target), "Replaceable": Replaceable(target)} {
		if !errors.Is(e, os.ErrPermission) || !strings.Contains(e.Error(), "read-only") || !strings.Contains(e.Error(), target) {
			t.Errorf("%s: %v", name, e)
		}
	}
	if len(*waits) != 0 {
		t.Fatalf("waited %v for a read-only file", sum(*waits))
	}
	if e := Replaceable(target + ".absent"); e != nil {
		t.Fatalf("missing file: %v", e)
	}
}

// The program that a replacement waits for may be saving the file. What it
// saved stays when the check refuses it.
func TestReplaceIfKeepsEditMadeWhileWaiting(t *testing.T) {
	next, target := busyFiles(t)
	edited := errors.New("edited")
	check := Unchanged(target, []byte("target"), true, edited)
	for name, exclusive := range map[string]bool{"shared": false, "exclusive": true} {
		if e := os.WriteFile(target, []byte("target"), 0600); e != nil {
			t.Fatal(e)
		}
		p, e := windows.UTF16PtrFromString(target)
		if e != nil {
			t.Fatal(e)
		}
		share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE)
		if exclusive { // the check cannot read the file either
			share = 0
		}
		h, e := windows.CreateFile(p, windows.GENERIC_WRITE, share, nil, windows.OPEN_EXISTING, 0, 0)
		if e != nil {
			t.Fatal(e)
		}
		editor := os.NewFile(uintptr(h), target)
		waits := onBusy(t, func(attempt int) {
			if attempt == 2 {
				if _, e := editor.WriteString("edited by hand"); e != nil {
					t.Error(e)
				}
				editor.Close()
			}
		})
		if e := ReplaceIf(next, target, BusyLimit, check); e != edited {
			t.Errorf("%s: error %v", name, e)
		}
		editor.Close()
		if len(*waits) != 2 {
			t.Errorf("%s: waited %d times, want 2", name, len(*waits))
		}
		if raw, e := os.ReadFile(target); e != nil || string(raw) != "edited by hand" {
			t.Errorf("%s: the edit is gone: %q %v", name, raw, e)
		}
	}
}

// A file that a program may be saving is busy to ReadSettled, whatever is in it,
// and one that is only read is not.
func TestReadSettledRefusesOpenForWriting(t *testing.T) {
	_, target := busyFiles(t)
	reader, e := os.Open(target)
	if e != nil {
		t.Fatal(e)
	}
	defer reader.Close()
	if raw, e := ReadSettled(target); e != nil || string(raw) != "target" {
		t.Fatalf("read %q: %v", raw, e)
	}
	editor, e := os.OpenFile(target, os.O_WRONLY|os.O_TRUNC, 0)
	if e != nil {
		t.Fatal(e)
	}
	defer editor.Close()
	if raw, e := ReadSettled(target); !Busy(e) {
		t.Fatalf("read %q of a file being saved: %v", raw, e)
	}
	if _, e := ReadSettled(target + ".absent"); !errors.Is(e, os.ErrNotExist) {
		t.Fatalf("absent file: %v", e)
	}
}

// denyRights takes rights to path from everybody. The ACL is changed through a
// handle opened before, because Wine opens nothing without the right to read.
func denyRights(t *testing.T, path string) (deny func(rights string)) {
	t.Helper()
	p, e := windows.UTF16PtrFromString(path)
	if e != nil {
		t.Fatal(e)
	}
	h, e := windows.CreateFile(p, windows.READ_CONTROL|windows.WRITE_DAC, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if e != nil {
		t.Fatal(e)
	}
	sid, e := currentSID()
	if e != nil {
		t.Fatal(e)
	}
	set := func(denied string) {
		t.Helper()
		sd, e := windows.SecurityDescriptorFromString("D:P" + denied + "(A;;FA;;;" + sid.String() + ")")
		if e != nil {
			t.Fatal(e)
		}
		acl, _, e := sd.DACL()
		if e != nil {
			t.Fatal(e)
		}
		if e = windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); e != nil {
			t.Fatal(e)
		}
	}
	t.Cleanup(func() {
		set("")
		windows.CloseHandle(h)
	})
	return func(rights string) { set("(D;;" + rights + ";;;WD)") }
}

// Missing rights do not come by waiting either, and the error says no more than
// that. A file in the middle of a replacement is refused with the same error.
func TestMissingRightsReturnAtOnce(t *testing.T) {
	next, target := busyFiles(t)
	// Wine replaces without asking for any right unless a reader is there.
	reader, e := os.Open(target)
	if e != nil {
		t.Fatal(e)
	}
	defer reader.Close()
	// The right to delete a file also comes from its directory. Wine knows only the
	// rights to read and write, and shows a file without the second as read-only.
	denyFile, denyDir := denyRights(t, target), denyRights(t, filepath.Dir(target))
	denyDir("0x00000040")  // FILE_DELETE_CHILD
	denyFile("0x00010089") // DELETE and every read
	waits := onBusy(t, func(int) {})
	for name, e := range map[string]error{"Replace": Replace(next, target), "Replaceable": Replaceable(target)} {
		if !errors.Is(e, os.ErrPermission) || Busy(e) || !strings.Contains(e.Error(), target) {
			t.Errorf("%s: %v", name, e)
		}
	}
	reader.Close()
	denyFile("FR")
	for _, dir := range []string{"0x00000040", "FA"} { // the file only, then its directory too
		denyDir(dir)
		for name, read := range map[string]func() error{
			"ReadFile": func() error { _, e := ReadFile(target); return e },
			"Open":     func() error { _, e := Open(target); return e },
			"OpenFile": func() error { _, e := OpenFile(target, os.O_RDONLY, 0); return e },
		} {
			if e := read(); !errors.Is(e, os.ErrPermission) || Busy(e) {
				t.Errorf("%s, directory without %s: %v", name, dir, e)
			}
		}
	}
	if len(*waits) != 0 {
		t.Errorf("waited %v for missing rights", sum(*waits))
	}
}

func TestNTPath(t *testing.T) {
	for path, want := range map[string]string{
		`C:\a\b`:             `\??\C:\a\b`,
		`C:/a/../b`:          `\??\C:\b`,
		`\\server\share\a`:   `\??\UNC\server\share\a`,
		`\\?\C:\a`:           `\??\C:\a`,
		`\\?\UNC\server\s\a`: `\??\UNC\server\s\a`,
	} {
		if got, e := ntPath(path); e != nil || got != want {
			t.Errorf("%s: %s, want %s (%v)", path, got, want, e)
		}
	}
	_, target := busyFiles(t)
	t.Chdir(filepath.Dir(target))
	for _, path := range []string{target, filepath.Base(target)} {
		if e := openStatus(path, windows.GENERIC_READ); e != nil {
			t.Errorf("open %s: %v", path, e)
		}
	}
}

// A file that waits for its last handle to be deleted is refused as if rights
// were missing, but it goes away.
func TestReadWaitsForDeletion(t *testing.T) {
	_, target := busyFiles(t)
	p, e := windows.UTF16PtrFromString(target)
	if e != nil {
		t.Fatal(e)
	}
	h, e := windows.CreateFile(p, windows.GENERIC_READ|windows.DELETE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, 0, 0)
	if e != nil {
		t.Fatal(e)
	}
	remove := byte(1)
	if e = windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, &remove, 1); e != nil {
		t.Fatal(e)
	}
	waits := onBusy(t, func(attempt int) {
		if attempt == 2 {
			windows.CloseHandle(h)
			if e := os.WriteFile(target, []byte("new"), 0600); e != nil {
				t.Error(e)
			}
		}
	})
	if raw, e := ReadFile(target); e != nil || string(raw) != "new" || len(*waits) != 2 {
		t.Fatalf("read %q after %d waits: %v", raw, len(*waits), e)
	}
}
