//go:build linux

package clientproc

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/XertroV/vecnet/internal/localapi"
)

func TestClaudeRow(t *testing.T) {
	const row = `{"pid":100,"sessionId":"0b6cf2a4-5a0f-4a53-9c1e-3f6f3a1d2b11","cwd":"/work/app","procStart":"5100","version":"2.1.357","name":"app","status":"idle","tmux":"t:@0.%2","startedAt":1}`
	want := ClaudeRow{
		SessionID: "0b6cf2a4-5a0f-4a53-9c1e-3f6f3a1d2b11", Cwd: "/work/app", Status: "idle",
		Version: "2.1.357", Name: "app", Tmux: "t:@0.%2",
	}
	tree := fakeProc(t, 100, 1, "claude", "/x/claude", []string{"claude"})
	id, _ := tree.ID(100)

	// config makes a config directory with one row; the modes do not depend on the umask.
	config := func(t *testing.T, text string, dirMode, rowMode os.FileMode) (dir, path string) {
		t.Helper()
		dir = t.TempDir()
		put(t, dir, "sessions/100.json", text)
		path = filepath.Join(dir, "sessions/100.json")
		if err := errors.Join(os.Chmod(path, rowMode), os.Chmod(filepath.Dir(path), dirMode)); err != nil {
			t.Fatal(err)
		}
		return dir, path
	}

	for _, c := range []struct {
		name             string
		dirMode, rowMode os.FileMode
		ok               bool
	}{
		{"private row", 0o755, 0o600, true},
		{"readable row", 0o755, 0o644, true},
		{"group-writable row, closed directory", 0o700, 0o664, true},
		{"group-writable row, open directory", 0o755, 0o664, false},
		{"group-writable row, group directory", 0o750, 0o664, false},
		{"world-writable row, open directory", 0o755, 0o606, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir, _ := config(t, row, c.dirMode, c.rowMode)
			got, err := tree.ClaudeRow(dir, id)
			if c.ok && (err != nil || got != want) {
				t.Errorf("%+v, %v; want %+v", got, err, want)
			}
			if !c.ok && (err == nil || got != (ClaudeRow{}) || errors.Is(err, ErrFormat) || errors.Is(err, fs.ErrNotExist)) {
				t.Errorf("%+v, %v; want a refusal", got, err)
			}
		})
	}

	// Several config directories can share one sessions directory.
	t.Run("linked directory", func(t *testing.T) {
		shared, _ := config(t, row, 0o700, 0o664)
		dir := t.TempDir()
		link(t, dir, "sessions", filepath.Join(shared, "sessions"))
		if got, err := tree.ClaudeRow(dir, id); err != nil || got != want {
			t.Errorf("%+v, %v", got, err)
		}
	})

	for name, text := range map[string]string{
		"another clock":    strings.Replace(row, `"5100"`, `"2026-12-24T10:00:00Z"`, 1),
		"no start time":    strings.Replace(row, `"procStart":"5100",`, "", 1),
		"no session id":    strings.Replace(row, `"sessionId"`, `"session"`, 1),
		"not a session id": strings.Replace(row, "0b6cf2a4-", "a:b ", 1),
		"another type":     strings.Replace(row, `"idle"`, `{"is":"idle"}`, 1),
		"junk":             "junk",
		"empty":            "",
		"over 64 KiB":      strings.Replace(row, `"app"`, `"`+strings.Repeat("a", 64<<10)+`"`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			dir, _ := config(t, text, 0o700, 0o600)
			if got, err := tree.ClaudeRow(dir, id); !errors.Is(err, ErrFormat) || got != (ClaudeRow{}) {
				t.Errorf("%+v, %v; want ErrFormat", got, err)
			}
		})
	}

	// The pid had another process before, and that one's row is still there.
	t.Run("another process", func(t *testing.T) {
		dir, _ := config(t, strings.Replace(row, `"5100"`, `"5099"`, 1), 0o700, 0o600)
		if got, err := tree.ClaudeRow(dir, id); !errors.Is(err, fs.ErrNotExist) || got != (ClaudeRow{}) {
			t.Errorf("%+v, %v; want fs.ErrNotExist", got, err)
		}
	})

	t.Run("missing", func(t *testing.T) {
		dir, path := config(t, row, 0o700, 0o600)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		for _, dir := range []string{dir, t.TempDir()} { // no row, no sessions directory
			if _, err := tree.ClaudeRow(dir, id); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("%v, want fs.ErrNotExist", err)
			}
		}
	})

	for name, replace := range map[string]func(path string) error{
		"link": func(path string) error { return os.Symlink(path+".real", path) },
		"fifo": func(path string) error { return unix.Mkfifo(path, 0o600) },
	} {
		t.Run(name, func(t *testing.T) {
			dir, path := config(t, row, 0o700, 0o600)
			if err := errors.Join(os.Rename(path, path+".real"), replace(path)); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, err := tree.ClaudeRow(dir, id)
				done <- err
			}()
			select {
			case err := <-done:
				if err == nil {
					t.Error("accepted")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("blocked")
			}
		})
	}
}

func TestClaudeRowUpdated(t *testing.T) {
	tree := fakeProc(t, 100, 1, "claude", "/x/claude", []string{"claude"})
	id, _ := tree.ID(100)
	readRow := func(t *testing.T, extra string) ClaudeRow {
		t.Helper()
		dir := t.TempDir()
		body := `{"pid":100,"sessionId":"0b6cf2a4-5a0f-4a53-9c1e-3f6f3a1d2b11","procStart":"5100","status":"idle"` + extra + `}`
		put(t, dir, "sessions/100.json", body)
		got, err := tree.ClaudeRow(dir, id)
		if err != nil {
			t.Fatalf("ClaudeRow(%s): %v", extra, err)
		}
		return got
	}
	t1 := time.Date(2026, 12, 24, 10, 0, 0, 123*int(time.Millisecond), time.UTC)
	t2 := time.Date(2026, 12, 24, 9, 0, 0, 456*int(time.Millisecond), time.UTC)
	if got := readRow(t, fmt.Sprintf(`,"statusUpdatedAt":%d,"updatedAt":%d`, t1.UnixMilli(), t2.UnixMilli())); !got.Updated.Equal(t1) || got.Updated.Location() != time.UTC {
		t.Errorf("both present: %v, want %v UTC", got.Updated, t1)
	}
	if got := readRow(t, fmt.Sprintf(`,"updatedAt":%d`, t2.UnixMilli())); !got.Updated.Equal(t2) || got.Updated.Location() != time.UTC {
		t.Errorf("updatedAt only: %v, want %v UTC", got.Updated, t2)
	}
	if got := readRow(t, fmt.Sprintf(`,"statusUpdatedAt":0,"updatedAt":%d`, t2.UnixMilli())); !got.Updated.Equal(t2) {
		t.Errorf("zero statusUpdatedAt fallback: %v, want %v", got.Updated, t2)
	}
	if got := readRow(t, ""); !got.Updated.IsZero() {
		t.Errorf("absent: %v, want zero", got.Updated)
	}
	if got := readRow(t, `,"statusUpdatedAt":"bad","updatedAt":null`); !got.Updated.IsZero() {
		t.Errorf("unexpected types: %v, want zero", got.Updated)
	}
}

func TestClaudeState(t *testing.T) {
	for status, want := range map[string]localapi.State{
		"busy": localapi.StateWorking, "idle": localapi.StateIdle, "shell": localapi.StateIdle,
		"waiting": localapi.StateWaiting, "dreaming": localapi.StateUnknown, "": localapi.StateUnknown,
	} {
		if got := ClaudeState(status); got != want {
			t.Errorf("%q: %q, want %q", status, got, want)
		}
	}
}
