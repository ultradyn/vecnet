package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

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
		{"file of the Node runtime", content, false, func(_ *testing.T, dir string) error {
			return (&app{stdin: bytes.NewReader(content)}).cmdLocalPlatform([]string{"write-private", filepath.Join(dir, name)})
		}},
		{"downloaded blob", content, false, func(t *testing.T, dir string) error {
			return durableTestBlobGet(t, content, filepath.Join(dir, name))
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

// durableTestBlobGet runs "blob get" against a hub that has content as its only blob.
func durableTestBlobGet(t *testing.T, content []byte, out string) error {
	const id = "blo_00000000000000000000000001"
	sum := sha256.Sum256(content)
	sha := hex.EncodeToString(sum[:])
	var hub *httptest.Server
	hub = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/blob-capabilities":
			json.NewEncoder(w).Encode(map[string]any{"backend": "r2", "max_size": 25 << 20, "checksum_profile": "sha256", "download_origins": []string{hub.URL}})
		case "/object":
			w.Write(content)
		default:
			json.NewEncoder(w).Encode(map[string]any{"method": "GET", "url": hub.URL + "/object", "expires_at": time.Now().Add(599 * time.Second).UTC().Format(time.RFC3339Nano), "object_expires_at": nil, "blob_id": id, "sha256": sha, "sha256_verified": true, "integrity": map[string]any{"algorithm": "sha256", "value": sha, "verified": true}, "size": len(content), "retention_class": "keep"})
		}
	}))
	defer hub.Close()
	dir := t.TempDir()
	env := map[string]string{"HOME": dir, "VECNET_CONFIG": filepath.Join(dir, "config", "vecnet.toml"), "VECNET_PROFILE": "p", "VECNET_LOCAL_MAINTENANCE": "0"}
	if err := saveConfigDurable(env["VECNET_CONFIG"], Config{Profiles: map[string]Profile{"p": {Hub: hub.URL, Secret: "vn_peer_test"}}}); err != nil {
		return err
	}
	var errs bytes.Buffer
	if code := RunContext(t.Context(), []string{"blob", "get", sha, "--blob-id", id, "--out", out}, bytes.NewReader(nil), io.Discard, &errs, func(k string) string { return env[k] }); code != 0 {
		return errors.New(errs.String())
	}
	return nil
}
