//go:build unix

package cli_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// A FIFO named like another profile's extension must not hang the
// installer's advisory scan of the extension directory, and a FIFO at the
// destination is refused instead of blocking the existing-file check — for
// previews as well as writes.
func TestHookInstallPiFIFORefused(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	u, root := piInstallRepo(t)
	dir := filepath.Join(root, ".pi", "extensions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "vecnet-q.ts"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The scan skips the FIFO; the install itself completes.
	installRun(t, u, "--client", "pi", "--profile", "p", "--write")
	if _, err := os.Stat(filepath.Join(dir, "vecnet-p.ts")); err != nil {
		t.Fatalf("install did not complete: %v", err)
	}
	if st, err := os.Stat(filepath.Join(dir, "vecnet-q.ts")); err != nil || st.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("the FIFO was disturbed: %v", err)
	}
	// A FIFO at the destination is refused, fast, in preview and write.
	if err := os.Remove(filepath.Join(dir, "vecnet-p.ts")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "vecnet-p.ts"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{nil, {"--write"}} {
		code, _, errs := u.run(append([]string{"hook", "install", "--bin", "vecnet", "--client", "pi", "--profile", "p"}, args...)...)
		if code == 0 || !strings.Contains(errs, "not a regular file") {
			t.Fatalf("fifo destination %v: code=%d errs=%q", args, code, errs)
		}
	}
}

// A FIFO at an explicit --settings target is refused as well.
func TestHookInstallPiSettingsFIFORefused(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	u, _ := piInstallRepo(t)
	path := filepath.Join(t.TempDir(), "vecnet-p.ts")
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, errs := u.run("hook", "install", "--bin", "vecnet", "--client", "pi", "--profile", "p", "--settings", path, "--write")
	if code == 0 || !strings.Contains(errs, "not a regular file") {
		t.Fatalf("fifo --settings: code=%d errs=%q", code, errs)
	}
}
