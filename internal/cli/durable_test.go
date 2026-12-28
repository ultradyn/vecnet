package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/XertroV/vecnet/internal/platform"
)

// TestMain stops the flushes of this package's tests: they let a process die, but
// never the machine. So this test alone sees that the product still flushes: the
// complete content before it gets its name, and then, outside Windows, the directory.
func TestDurableWritersFlushBeforeTheyPublish(t *testing.T) {
	const name = "published.json"
	private := func(t *testing.T) string {
		dir := filepath.Join(t.TempDir(), "private")
		if err := platform.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	opened := func(t *testing.T, path string) *os.File {
		dir, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { dir.Close() })
		return dir
	}
	content := []byte(`{"hooks":{}}`)
	config := Config{Profiles: map[string]Profile{"p": {Hub: "https://hub.invalid", Secret: "vn_peer_test"}}}
	encoded, err := encodeConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name      string
		want      []byte
		directory bool // flushed after the rename
		write     func(t *testing.T, dir string) error
	}{
		{"hook settings", content, false, func(_ *testing.T, dir string) error {
			return writeHookSettings(filepath.Join(dir, name), content, 0600, nil)
		}},
		{"codex state", content, true, func(_ *testing.T, dir string) error {
			return writeCodexDurable(filepath.Join(dir, name), content)
		}},
		{"config", encoded, true, func(_ *testing.T, dir string) error {
			return saveConfigDurable(filepath.Join(dir, name), config)
		}},
		{"project registry", content, true, func(t *testing.T, dir string) error {
			return localRegistryAtomic(opened(t, dir), name, content)
		}},
		{"hook backup", content, true, func(t *testing.T, dir string) error {
			return writeCodexHookBackup(opened(t, dir), name, filepath.Join(dir, "hooks.json"), content)
		}},
		{"launcher file", content, true, func(t *testing.T, dir string) error {
			opened, err := os.OpenRoot(dir)
			if err != nil {
				return err
			}
			defer opened.Close()
			return launcherDurableWrite(&launcherRoot{Root: opened}, name, content, 0600)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := private(t)
			sync := platform.SyncFile
			t.Cleanup(func() { platform.SyncFile = sync })
			var before, after bool
			platform.SyncFile = func(f *os.File) error {
				_, err := os.Lstat(filepath.Join(dir, name))
				published := err == nil
				if st, err := f.Stat(); err != nil {
					return err
				} else if st.IsDir() {
					after = after || published
					return nil
				}
				raw := make([]byte, len(tc.want)+1)
				// The writers open their file for writing only.
				path := f.Name()
				if !filepath.IsAbs(path) {
					path = filepath.Join(dir, path)
				}
				held, err := os.Open(path)
				if err != nil {
					return err
				}
				defer held.Close()
				n, _ := held.Read(raw)
				before = before || !published && bytes.Equal(raw[:n], tc.want)
				return nil
			}
			if err := tc.write(t, dir); err != nil {
				t.Fatal(err)
			}
			if raw, err := os.ReadFile(filepath.Join(dir, name)); err != nil || !bytes.Equal(raw, tc.want) {
				t.Fatalf("published %q, %v", raw, err)
			}
			if !before {
				t.Error("published without a flush of the complete content")
			}
			if tc.directory && runtime.GOOS != "windows" && !after {
				t.Error("no flush of the directory after the rename")
			}
		})
	}
}
