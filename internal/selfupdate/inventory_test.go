package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

// writePackage writes a package of 0.3.0 with an inventory, after change has had it.
func writePackage(t *testing.T, change func(files map[string]string, info *buildInfo)) string {
	t.Helper()
	files := map[string]string{
		"bin/run.cjs": "run", "bin/vecnet.cjs": "cli", "bin/vecnet-hub.cjs": "hub",
		"native/linux-x64/vecnet-hub": strings.Repeat("hub", 100_000), "native/win32-x64/vecnet.exe": "MZ",
		"connectors/launcher/src/main.ts": "main", "connectors/hub-client/src/client.ts": "client",
	}
	info := &buildInfo{Version: "0.3.0", Binaries: map[string]string{}}
	info.Launcher.Assets = map[string]string{}
	for p, content := range files {
		sum := sha256.Sum256([]byte(content))
		switch {
		case strings.HasPrefix(p, "native/"):
			info.Binaries[p] = hex.EncodeToString(sum[:])
		case strings.HasPrefix(p, "connectors/"):
			info.Launcher.Assets[p] = hex.EncodeToString(sum[:])
		}
	}
	if change != nil {
		change(files, info)
	}
	if _, ok := files["BUILD_INFO.json"]; !ok {
		raw, err := json.Marshal(info)
		if err != nil {
			t.Fatal(err)
		}
		files["BUILD_INFO.json"] = string(raw)
	}
	root := filepath.Join(t.TempDir(), "vecnet")
	for p, content := range files {
		file := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.ToSlash(root)
}

// padded is info as a file of size bytes.
func padded(info *buildInfo, size int) string {
	raw, err := json.Marshal(info)
	if err != nil {
		panic(err)
	}
	return string(raw) + strings.Repeat(" ", size-len(raw))
}

func TestVerifyFiles(t *testing.T) {
	type files = map[string]string
	const client, exe = "connectors/hub-client/src/client.ts", "native/win32-x64/vecnet.exe"
	for name, tc := range map[string]struct {
		change func(files, *buildInfo)
		want   string // in the error, "" for a whole package
	}{
		"whole":                   {nil, ""},
		"no inventory":            {func(f files, _ *buildInfo) { f["BUILD_INFO.json"] = "" }, "BUILD_INFO.json"},
		"inventory cut off":       {func(f files, _ *buildInfo) { f["BUILD_INFO.json"] = `{"version":"0.3.0","binaries":{` }, "BUILD_INFO.json"},
		"of another version":      {func(_ files, i *buildInfo) { i.Version = "0.3.1" }, "BUILD_INFO.json"},
		"inventory of 1 MiB":      {func(f files, i *buildInfo) { f["BUILD_INFO.json"] = padded(i, 1<<20) }, ""},
		"inventory too large":     {func(f files, i *buildInfo) { f["BUILD_INFO.json"] = padded(i, 1<<20+1) }, "BUILD_INFO.json"},
		"names no programs":       {func(_ files, i *buildInfo) { i.Binaries = nil }, "BUILD_INFO.json"},
		"names no launcher files": {func(_ files, i *buildInfo) { i.Launcher.Assets = nil }, "BUILD_INFO.json"},
		"connector missing":       {func(f files, _ *buildInfo) { delete(f, client) }, client},
		"other platform missing":  {func(f files, _ *buildInfo) { delete(f, exe) }, exe},
		"program cut off":         {func(f files, _ *buildInfo) { f["native/linux-x64/vecnet-hub"] = "hub" }, "vecnet-hub"},
		"connector changed":       {func(f files, _ *buildInfo) { f[client] = "tneilc" }, client},
		"a directory":             {func(f files, _ *buildInfo) { delete(f, client); f[client+"/x"] = "client" }, client},
		"run.cjs missing":         {func(f files, _ *buildInfo) { delete(f, "bin/run.cjs") }, "bin/run.cjs"},
		"vecnet.cjs empty":        {func(f files, _ *buildInfo) { f["bin/vecnet.cjs"] = "" }, "bin/vecnet.cjs"},
		"vecnet-hub.cjs missing":  {func(f files, _ *buildInfo) { delete(f, "bin/vecnet-hub.cjs") }, "bin/vecnet-hub.cjs"},
		"absolute path":           {func(_ files, i *buildInfo) { i.Launcher.Assets["/"+client] = i.Launcher.Assets[client] }, "outside"},
		"path leaves the package": {func(f files, i *buildInfo) {
			f["../x"] = "client"
			i.Launcher.Assets["../x"] = i.Launcher.Assets[client]
		}, "outside"},
		"path leaves it and returns": {func(_ files, i *buildInfo) {
			i.Binaries["../vecnet/"+client] = i.Launcher.Assets[client]
		}, "outside"},
	} {
		t.Run(name, func(t *testing.T) {
			sys := DefaultSystem()
			sys.Open = func(p string) (io.ReadCloser, error) {
				if fi, err := os.Stat(p); err != nil || !fi.Mode().IsRegular() {
					t.Errorf("opened %s, which could wait for ever if it was a pipe", p)
				}
				return os.Open(p)
			}
			err := verifyFiles(context.Background(), sys, writePackage(t, tc.change), "0.3.0")
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("%v, want %q", err, tc.want)
			}
			if notKnown(err) {
				t.Fatalf("%v: the package is damaged", err)
			}
		})
	}
}

// oddFile is a file of another kind or size.
type oddFile struct {
	fs.FileInfo
	mode fs.FileMode
	size int64
}

func (f oddFile) Mode() fs.FileMode { return f.mode }
func (f oddFile) Size() int64       { return f.size }

// Reading a pipe can wait for ever, and a file of some GB takes that much memory.
func TestInventoryIsNotReadBlindly(t *testing.T) {
	for name, odd := range map[string]oddFile{
		"pipe":   {mode: fs.ModeNamedPipe | 0o644},
		"device": {mode: fs.ModeDevice | fs.ModeCharDevice | 0o644},
		"3 GB":   {mode: 0o644, size: 3 << 30},
		"grows":  {mode: 0o644, size: 1}, // after Stat
	} {
		t.Run(name, func(t *testing.T) {
			sys := DefaultSystem()
			sys.Stat = func(p string) (fs.FileInfo, error) {
				fi, err := os.Stat(p)
				if strings.HasSuffix(p, "/BUILD_INFO.json") {
					odd.FileInfo = fi
					return odd, err
				}
				return fi, err
			}
			sys.ReadFile = func(p string) ([]byte, error) { t.Errorf("read all of %s", p); return os.ReadFile(p) }
			head := sys.ReadHead
			sys.ReadHead = func(p string, n int) ([]byte, error) {
				if name != "grows" || n > 2<<20 {
					t.Errorf("read %d bytes of %s", n, p)
				}
				return head(p, n)
			}
			root := writePackage(t, func(f map[string]string, i *buildInfo) { f["BUILD_INFO.json"] = padded(i, 3<<20) })
			if err := verifyFiles(context.Background(), sys, root, "0.3.0"); err == nil || !strings.Contains(err.Error(), "BUILD_INFO.json") {
				t.Fatalf("%v", err)
			}
		})
	}
}

// Only what is missing, of another kind or changed is damage. Every other error leaves
// it open, whichever file and call it comes from.
func TestUnreadableIsNotDamaged(t *testing.T) {
	const client, exe = "connectors/hub-client/src/client.ts", "native/linux-x64/vecnet-hub"
	for cause, damaged := range map[error]bool{
		fs.ErrNotExist: true, syscall.ENOENT: true, syscall.ENOTDIR: true, syscall.EISDIR: true,
		syscall.EMFILE: false, syscall.EIO: false, fs.ErrPermission: false, context.DeadlineExceeded: false,
	} {
		for _, at := range []string{"package.json", exe, "BUILD_INFO.json", "bin/vecnet.cjs", client} {
			for _, call := range []string{"stat", "open"} {
				if at == "package.json" && call == "stat" {
					continue // it is only read
				}
				t.Run(fmt.Sprintf("%v, %s %s", cause, call, at), func(t *testing.T) {
					sys := DefaultSystem()
					sys.GOARCH = "amd64"
					root := writePackage(t, func(f map[string]string, i *buildInfo) {
						f["package.json"] = `{"name":"vecnet","version":"0.3.0"}`
						f[exe] = "\x7fELF\x02\x01\x01" + strings.Repeat("\x00", 9) + "\x02\x00\x3e\x00"
						sum := sha256.Sum256([]byte(f[exe]))
						i.Binaries[exe] = hex.EncodeToString(sum[:])
					})
					fails := func(p, c string) error {
						if p == root+"/"+at && c == call {
							return &fs.PathError{Op: c, Path: p, Err: cause}
						}
						return nil
					}
					stat, open, read, head := sys.Stat, sys.Open, sys.ReadFile, sys.ReadHead
					sys.Stat = func(p string) (fs.FileInfo, error) {
						fi, err := stat(p)
						return oddFile{fi, 0o755, 1}, errors.Join(err, fails(p, "stat"))
					}
					sys.Open = func(p string) (io.ReadCloser, error) {
						if err := fails(p, "open"); err != nil {
							return nil, err
						}
						return open(p)
					}
					sys.ReadFile = func(p string) ([]byte, error) {
						if err := fails(p, "open"); err != nil {
							return nil, err
						}
						return read(p)
					}
					sys.ReadHead = func(p string, n int) ([]byte, error) {
						if err := fails(p, "open"); err != nil {
							return nil, err
						}
						return head(p, n)
					}
					s := &Service{Sys: sys, Rollback: true}
					err := s.whole(context.Background(), &Install{Root: root, Exe: root + "/" + exe}, "0.3.0")
					if err == nil || notKnown(err) == damaged {
						t.Fatalf("%v: not known %v, want %v", err, notKnown(err), !damaged)
					}
				})
			}
		}
	}
}

// endlessFile is a file that never ends and counts what was read of it.
type endlessFile struct {
	read int
	each func()
}

func (f *endlessFile) Read(p []byte) (int, error) { f.read += len(p); f.each(); return len(p), nil }
func (f *endlessFile) Close() error               { return nil }

// A file is not read into memory, and a hub that stops does not wait for its end.
func TestVerifyFilesEndsWithItsContext(t *testing.T) {
	root := writePackage(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &endlessFile{}
	f.each = func() {
		if f.read > 1<<20 {
			cancel()
		}
	}
	sys := DefaultSystem()
	sys.Open = func(string) (io.ReadCloser, error) { return f, nil }
	if err := verifyFiles(ctx, sys, root, "0.3.0"); !errors.Is(err, context.Canceled) || !notKnown(err) || f.read > 2<<20 {
		t.Fatalf("%v after %d bytes", err, f.read)
	}
}

// countedFile tells when it is closed.
type countedFile struct {
	io.ReadCloser
	open *int
}

func (f countedFile) Close() error { *f.open--; return f.ReadCloser.Close() }

// A hub checks some 90 files each time, and would run out of open files.
func TestVerifyFilesClosesFiles(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(files map[string]string, info *buildInfo)
		fails  bool // reading does
	}{
		"whole":        {},
		"damaged":      {change: func(f map[string]string, _ *buildInfo) { f["connectors/hub-client/src/client.ts"] = "x" }},
		"reading ends": {fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			opened, open := 0, 0
			sys := DefaultSystem()
			sys.Open = func(p string) (io.ReadCloser, error) {
				f, err := os.Open(p)
				if err != nil {
					return nil, err
				}
				opened++
				open++
				if tc.fails {
					return countedFile{struct {
						io.Reader
						io.Closer
					}{iotest.ErrReader(syscall.EIO), f}, &open}, nil
				}
				return countedFile{f, &open}, nil
			}
			_ = verifyFiles(context.Background(), sys, writePackage(t, tc.change), "0.3.0")
			if opened == 0 || open != 0 {
				t.Fatalf("%d of %d files are still open", open, opened)
			}
		})
	}
}

// The checks of a hub that goes on running end as well.
func TestOutliveEnds(t *testing.T) {
	for name, tc := range map[string]struct {
		stop time.Duration // of the hub, 0 for never
		want time.Duration
	}{
		"running hub":            {0, 5 * time.Minute},
		"hub stops":              {time.Minute, time.Minute + 10*time.Second},
		"hub stops at the end":   {5*time.Minute - time.Second, 5 * time.Minute},
		"hub has stopped before": {-1, 10 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				hub, stop := context.WithCancel(t.Context())
				defer stop()
				switch {
				case tc.stop < 0:
					stop()
				case tc.stop > 0:
					time.AfterFunc(tc.stop, stop)
				}
				start := time.Now()
				ctx, cancel := outlive(hub)
				defer cancel()
				select {
				case <-ctx.Done():
				case <-time.After(24 * time.Hour):
				}
				if took := time.Since(start); took != tc.want {
					t.Fatalf("ended after %v, want %v", took, tc.want)
				}
			})
		})
	}
}
