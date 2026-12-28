package localconfig_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/localconfig"
)

func TestLocalConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vecnet", "local.toml")
	if c, err := localconfig.Load(path); c != (localconfig.Config{}) || err != nil {
		t.Errorf("no file: %+v, %v", c, err)
	}
	for text, want := range map[string]localconfig.Config{
		"":                         {},
		"[updates]\nauto = true\n": {UpdatesAuto: true},
		"web.list = true\nother = 1\n[more]\nx=2": {WebList: true},
	} {
		put(t, path, text)
		if c, err := localconfig.Load(path); c != want || err != nil {
			t.Errorf("%q: %+v, %v", text, c, err)
		}
	}
	for _, text := range []string{"[updates]\nauto = true\n[web\n", "[updates]\nauto = true\n[web]\nlist = \"yes\"\n", "updates = true"} {
		put(t, path, text)
		c, err := localconfig.Load(path)
		if c != (localconfig.Config{}) || err == nil || !strings.Contains(err.Error(), path) {
			t.Errorf("%q: %+v, %v", text, c, err)
		}
		if err := localconfig.Set(path, "updates.auto", true); err == nil || get(t, path) != text {
			t.Errorf("%q was edited: %v", text, err)
		}
	}
}

func TestLocalConfigSet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vecnet", "local.toml")
	for _, value := range []bool{true, false} { // the first one makes the file
		if err := localconfig.Set(path, "updates.auto", value); err != nil {
			t.Fatal(err)
		}
		if c, err := localconfig.Load(path); c != (localconfig.Config{UpdatesAuto: value}) || err != nil {
			t.Errorf("%+v, %v", c, err)
		}
	}
	if st, err := os.Stat(path); err != nil || runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Errorf("%v, %v", st.Mode(), err)
	}
	if err := localconfig.Set(path, "updates.often", true); err == nil {
		t.Error("an unknown key was accepted")
	}

	for before, want := range map[string]string{
		"# mine\r\n[updates]\r\n  auto=false # why\r\nother = [1,\r\n 2]\r\n[web]\r\nlist = false\r\n": "# mine\r\n[updates]\r\n  auto=true # why\r\nother = [1,\r\n 2]\r\n[web]\r\nlist = false\r\n",
		"[web]\nauto = false\n[updates] # here\n[more]\nauto = false":                                  "[web]\nauto = false\n[updates] # here\nauto = true\n[more]\nauto = false",
		"[updates]\r\nother = 1": "[updates]\r\nauto = true\r\nother = 1",
		"[updates]":              "[updates]\nauto = true\n",
		"x = 1":                  "x = 1\n\n[updates]\nauto = true\n",
		"":                       "[updates]\nauto = true\n",
		"[updates]\nauto = true": "[updates]\nauto = true",
	} {
		put(t, path, before)
		if err := localconfig.Set(path, "updates.auto", true); err != nil || get(t, path) != want {
			t.Errorf("%q: %v\ngot  %q\nwant %q", before, err, get(t, path), want)
		}
	}
	// What one line cannot say is left to its owner.
	for _, text := range []string{"updates.auto = false\n", "updates = {auto = false}\n", "x = '''\n[updates]\nauto = false\n'''\n[updates]\nauto = false\n"} {
		put(t, path, text)
		if err := localconfig.Set(path, "updates.auto", true); err == nil || !strings.Contains(err.Error(), path) || get(t, path) != text {
			t.Errorf("%q: %v, now %q", text, err, get(t, path))
		}
	}
}

func TestLocalConfigSetKeepsLinkAndMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs symlinks and modes")
	}
	dir := t.TempDir()
	path, target := filepath.Join(dir, "local.toml"), filepath.Join(dir, "dotfiles.toml")
	put(t, target, "")
	if err := os.Chmod(target, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("dotfiles.toml", path); err != nil {
		t.Fatal(err)
	}
	if err := localconfig.Set(path, "web.list", true); err != nil {
		t.Fatal(err)
	}
	link, _ := os.Readlink(path)
	st, err := os.Stat(target)
	if link != "dotfiles.toml" || err != nil || st.Mode().Perm() != 0o640 || get(t, target) != "[web]\nlist = true\n" {
		t.Errorf("link %q, %v, %v, %q", link, st.Mode(), err, get(t, target))
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Errorf("left behind: %v", entries)
	}
}

func put(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func get(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
