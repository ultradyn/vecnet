//go:build !windows

package localruntime

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The refusal says what is wrong with the directory and how to end it.
func TestUnsafeDirectorySaysWhy(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "it's shared")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0775); err != nil {
		t.Fatal(err)
	}
	err := checkPath(home, filepath.Join(dir, "runtime"))
	if err == nil || !strings.Contains(err.Error(), "unsafe runtime directory "+dir) || !strings.Contains(err.Error(), "other users can write to it") || !strings.Contains(err.Error(), `chmod go-w '`+home+`/it'"'"'s shared'`) {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := checkPath(home, filepath.Join(dir, "runtime")); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if err := checkPath(home, link); err == nil || !strings.Contains(err.Error(), "symbolic link") || strings.Contains(err.Error(), "chmod") {
		t.Fatal(err)
	}
}
