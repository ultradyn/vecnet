package localruntime

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/XertroV/vecnet/internal/platform"
)

// The tests let a process die, but never the machine, and what a process has written
// stays without a flush. Flushing was most of the time of these tests.
func TestMain(m *testing.M) {
	platform.SyncFile, platform.ReplaceDurably = func(*os.File) error { return nil }, false
	os.Exit(m.Run())
}

// This test alone sees that the product still flushes: every complete file before it,
// or the release that holds it, gets its name, and then, outside Windows, the directory.
func TestRuntimeWritersFlushBeforeTheyPublish(t *testing.T) {
	files := map[string][]byte{"vecnet": []byte("program"), "src/codex/entry.ts": []byte("entry")}
	for _, tc := range []struct {
		name  string
		files map[string][]byte // below the published path
		write func(home, published string) error
	}{
		{"file", map[string][]byte{"": []byte("state")}, func(_, published string) error {
			return atomicWrite(published, []byte("state"), 0600)
		}},
		{"release", files, func(home, published string) error {
			_, err := stage(context.Background(), home, published, files, false, nil)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := mkdirSafe(home, root(home), 0700); err != nil {
				t.Fatal(err)
			}
			published := filepath.Join(root(home), "published")
			sync := platform.SyncFile
			t.Cleanup(func() { platform.SyncFile = sync })
			flushed, directory := map[string]bool{}, false
			platform.SyncFile = func(f *os.File) error {
				_, err := os.Lstat(published)
				late := err == nil
				st, err := f.Stat()
				if err != nil {
					return err
				}
				if st.IsDir() {
					directory = directory || late
					return nil
				}
				raw, err := os.ReadFile(f.Name())
				if !late {
					flushed[string(raw)] = true
				}
				return err
			}
			if err := tc.write(home, published); err != nil {
				t.Fatal(err)
			}
			for name, want := range tc.files {
				if raw, err := os.ReadFile(filepath.Join(published, filepath.FromSlash(name))); err != nil || !bytes.Equal(raw, want) {
					t.Fatalf("published %s = %q, %v", name, raw, err)
				}
				if !flushed[string(want)] {
					t.Errorf("%q was published without a flush of its complete content", name)
				}
			}
			if runtime.GOOS != "windows" && !directory {
				t.Error("no flush of the directory after the rename")
			}
		})
	}
}
