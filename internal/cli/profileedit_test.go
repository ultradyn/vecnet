package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/platform"
)

func TestEditProfilePreservesCommentsAndUnknownKeys(t *testing.T) {
	original := "# preserve\nunknown = \"future\"\n[profiles.first]\nhub = \"https://first.example\"\nsecret = \"one\"\n[profiles.\"a.b\"] # dotted name\n  hub = \"https://old.example\" # hub comment\nsecret = \"two\"\nfuture = 9\n[profiles.last]\nhub = \"https://last.example\"\nsecret = \"three\"\n"
	path, _ := pinTestEnv(t, original)
	if e := editProfiles(path, map[string]map[string]string{"a.b": {"hub": "https://new.example", "hub_pubkey": "key"}}); e != nil {
		t.Fatal(e)
	}
	want := strings.Replace(original, "  hub = \"https://old.example\" # hub comment", "  hub = \"https://new.example\" # hub comment", 1)
	want = strings.Replace(want, "[profiles.last]", "hub_pubkey = \"key\"\n[profiles.last]", 1)
	if got := string(pinRead(t, path)); got != want {
		t.Fatalf("line diff:\ngot %q\nwant %q", got, want)
	}
	if string(pinRead(t, path+".bak")) != original {
		t.Fatal("backup differs")
	}
	for _, p := range []string{path, path + ".bak"} {
		cliFixtureRequireMode(t, p, 0600)
	}
}
func TestEditProfileRefusesUnsafe(t *testing.T) {
	for _, body := range []string{
		`profiles = { p = { hub = "https://old.example", secret = "s" } }`,
		"[profiles.other]\nhub = \"https://old.example\"\nsecret = \"s\"\n",
		"[profiles.p]\nhub = \"\"\"https://old.example\n/path\"\"\"\nsecret = \"s\"\n",
	} {
		t.Run(body, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if e := cliFixtureWriteFile(path, []byte(body), 0600); e != nil {
				t.Fatal(e)
			}
			if e := editProfiles(path, map[string]map[string]string{"p": {"hub": "https://new.example"}}); e == nil {
				t.Fatal("unsafe edit accepted")
			}
			if string(pinRead(t, path)) != body {
				t.Fatal("unsafe edit changed bytes")
			}
			if _, e := os.Stat(path + ".bak"); !os.IsNotExist(e) {
				t.Fatalf("backup created: %v", e)
			}
		})
	}
}

// linkedConfig moves the config at path into another directory and puts a link
// in its place.
func linkedConfig(t *testing.T, path string) (real string) {
	t.Helper()
	dir := filepath.Join(filepath.Dir(path), "dotfiles")
	if err := cliFixtureMkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	dir, err := platform.Canonical(dir)
	if err != nil {
		t.Fatal(err)
	}
	real = filepath.Join(dir, "vecnet.toml")
	if err := os.Rename(path, real); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureSymlink(t, real, path); err != nil {
		t.Fatal(err)
	}
	return real
}

// A config can be a link into a directory of tracked files. The edit belongs in
// the real file, and the link stays.
func TestProfileEditsKeepLinkedConfig(t *testing.T) {
	for name, edit := range map[string]func(t *testing.T, h *movingHubs){
		"pin": func(t *testing.T, h *movingHubs) {
			if code, _, errs := pinRun(h.env, "profile", "pin"); code != 0 {
				t.Fatalf("exit %d: %s", code, errs)
			}
		},
		"repoint": func(t *testing.T, h *movingHubs) {
			if code, _, errs := pinRun(h.env, "profile", "repoint", h.to); code != 0 {
				t.Fatalf("exit %d: %s", code, errs)
			}
		},
		"follow": func(t *testing.T, h *movingHubs) {
			h.moved.Store(true)
			if code, _, errs := pinRun(h.env, "peers"); code != 0 {
				t.Fatalf("exit %d: %s", code, errs)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newMovingHubs(t)
			if name == "pin" {
				body := strings.Replace(string(pinRead(t, h.path)), "hub_pubkey", "# hub_pubkey", 1)
				if err := cliFixtureWriteFile(h.path, []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			real := linkedConfig(t, h.path)
			before := pinRead(t, real)
			edit(t, h)
			if st, err := os.Lstat(h.path); err != nil || st.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("the link is gone: %v %v", st, err)
			}
			cfg, err := loadConfig(real)
			wantHub := h.to
			if name == "pin" {
				wantHub = h.from
			}
			if err != nil || cfg.Profiles["p"].Hub != wantHub || cfg.Profiles["p"].HubPubkey == "" {
				t.Fatalf("the real file: %+v %v", cfg.Profiles, err)
			}
			if string(pinRead(t, real+".bak")) != string(before) {
				t.Fatal("the backup beside the real file differs")
			}
			cliFixtureRequireMode(t, real+".bak", 0600)
			if _, err := os.Lstat(h.path + ".bak"); !os.IsNotExist(err) {
				t.Fatalf("a backup beside the link: %v", err)
			}
		})
	}
}

// enrol locks the real file, so an edit through a link has to wait for that lock.
func TestProfileEditLocksLinkedConfigLikeEnrol(t *testing.T) {
	path, _ := pinTestEnv(t, "[profiles.p]\nhub = \"https://old.example\"\nsecret = \"s\"\n")
	real := linkedConfig(t, path)
	unlock, err := lockPath(context.Background(), real+".lock")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- editProfiles(path, map[string]map[string]string{"p": {"hub": "https://new.example"}})
	}()
	select {
	case err := <-done:
		t.Errorf("the edit did not wait for the lock: %v", err)
		done <- err
	case <-time.After(100 * time.Millisecond):
	}
	unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestProfileEditRefusesDanglingLink(t *testing.T) {
	path, _ := pinTestEnv(t, "[profiles.p]\nhub = \"https://old.example\"\nsecret = \"s\"\n")
	real := linkedConfig(t, path)
	if err := os.Remove(real); err != nil {
		t.Fatal(err)
	}
	if err := editProfiles(path, map[string]map[string]string{"p": {"hub": "https://new.example"}}); err == nil {
		t.Fatal("an edit of a missing config was accepted")
	}
	if _, err := os.Lstat(real); !os.IsNotExist(err) {
		t.Fatalf("the edit created the real file: %v", err)
	}
	if st, err := os.Lstat(path); err != nil || st.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("the link is gone: %v", err)
	}
}
