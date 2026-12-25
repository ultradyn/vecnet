package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/XertroV/vecnet/internal/platform"
)

func TestCodexStrictStateRefusesAmbiguousClaims(t *testing.T) {
	for _, raw := range []string{`{"claims":[{"Accepted":true,"accepted":false}]}`, `{"claims":[{"Accepted":null}]}`, `{"caller":"one","Caller":"two"}`, `{"Claims":[],"Claimſ":[]}`} {
		path := filepath.Join(t.TempDir(), "state.json")
		if err := cliFixtureWriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		called := false
		err := codexUpdateState(t.Context(), path, false, func(*hookState) error { called = true; return nil })
		after, _ := os.ReadFile(path)
		if err == nil || called || string(after) != raw {
			t.Fatalf("ambiguous state mutated: %s", after)
		}
	}
}

func TestCodexStrictStateMigratesLegacyBinding(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := cliFixtureWriteFile(path, []byte(`{"shown":null,"session":"legacy-root","session_how":"rebind"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := codexUpdateState(t.Context(), path, false, func(s *hookState) error { s.AppCursor = "e1.0"; return nil }); err != nil {
		t.Fatal(err)
	}
	state := readHookState(t, path)
	if state.Session != "legacy-root" || state.SessionHow != "rebind" {
		t.Fatalf("lost legacy binding: %+v", state.hookBinding)
	}
}

func TestCodexStrictStatePreservesMalformedLegacyBinding(t *testing.T) {
	for _, raw := range []string{
		`{"shown":null,"session":17}`,
		`{"shown":null,"session":"root","session_at":"invalid"}`,
		`{"shown":null,"session":"root","claude_proc":{"pid":"invalid"}}`,
	} {
		t.Run(raw, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			if err := cliFixtureWriteFile(path, []byte(raw), 0600); err != nil {
				t.Fatal(err)
			}
			called := false
			err := codexUpdateState(t.Context(), path, false, func(*hookState) error { called = true; return nil })
			after, readErr := os.ReadFile(path)
			if err == nil || called || readErr != nil || string(after) != raw {
				t.Fatalf("malformed legacy binding changed: err=%v called=%v state=%s readErr=%v", err, called, after, readErr)
			}
			if _, err := os.Stat(bindingPath(path)); !os.IsNotExist(err) {
				t.Fatalf("refusal created sidecar: %v", err)
			}
		})
	}
}

func TestCodexStrictStateInitializesMissingState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "new", "state.json")
	if err := codexUpdateState(t.Context(), path, true, func(s *hookState) error { s.AppCursor = "e1.0"; return nil }); err != nil {
		t.Fatal(err)
	}
	if state := readHookState(t, path); state.AppCursor != "e1.0" {
		t.Fatalf("missing initial state: %+v", state)
	}
}

func TestCodexStrictStatePreservesUnchangedSidecar(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := cliFixtureWriteFile(path, []byte(`{"shown":null}`), 0600); err != nil {
		t.Fatal(err)
	}
	original := []byte("{\n  \"session\": \"S1\", \"operator_annotation\": \"keep\"\n}\n")
	if err := cliFixtureWriteFile(bindingPath(path), original, 0600); err != nil {
		t.Fatal(err)
	}
	if err := codexUpdateState(t.Context(), path, false, func(s *hookState) error { s.AppCursor = "e1.0"; return nil }); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(bindingPath(path))
	if err != nil || !bytes.Equal(original, after) {
		t.Fatalf("sidecar was rewritten: %s %v", after, err)
	}
}

func TestCodexDurableWriteReplacesPrivateSnapshot(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := cliFixtureWriteFile(path, []byte("old"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := writeCodexDurable(path, []byte("new")); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "new" {
		t.Fatalf("snapshot not replaced: %s %v", raw, err)
	}
	cliFixtureRequireMode(t, path, 0600)
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("temporary file left behind: %v %v", entries, err)
	}
}

func TestCodexDurableWriteCleansUpFailedRename(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := cliFixtureMkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeCodexDurable(path, []byte("new")); err == nil {
		t.Fatal("replaced directory with snapshot")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "state.json" || !entries[0].IsDir() {
		t.Fatalf("failed replacement changed destination or left temporary file: %v %v", entries, err)
	}
}

// The directories above a state file are synced once, because they may be new;
// after that each write syncs only the directory that holds the file.
func TestCodexDurableWriteSyncsAncestorsOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows syncs no directories")
	}
	var synced []string
	var fail string
	t.Cleanup(func() { syncStateDir = platform.SyncDir })
	syncStateDir = func(f *os.File) error {
		synced = append(synced, f.Name())
		if f.Name() == fail {
			return errors.New("sync failed")
		}
		return nil
	}
	chain := func(dir string) (all []string) {
		for {
			all = append(all, dir)
			if parent := filepath.Dir(dir); parent != dir {
				dir = parent
				continue
			}
			return all
		}
	}
	root := t.TempDir()
	dir := filepath.Join(root, "config", "state")
	other := filepath.Join(root, "other")
	write := func(when, dir, name string, want []string) {
		t.Helper()
		synced = nil
		err := writeCodexDurable(filepath.Join(dir, name), []byte("new"))
		if (err != nil) != (fail != "") {
			t.Fatalf("%s: %v", when, err)
		}
		if !slices.Equal(synced, want) {
			t.Fatalf("%s: synced %q, want %q", when, synced, want)
		}
	}
	fail = root
	write("a parent fails", dir, "p.json", []string{dir, filepath.Dir(dir), root})
	fail = ""
	write("after the failure", dir, "p.json", chain(dir))
	write("again", dir, "p.json", []string{dir})
	write("another file", dir, "q.json", []string{dir})
	write("another directory", other, "p.json", chain(other))
	fail = dir
	write("the directory fails", dir, "p.json", []string{dir})
	fail = ""
	synced = nil
	if err := removeCodexPending(filepath.Join(dir, "q.json")); err != nil || !slices.Equal(synced, []string{dir}) {
		t.Fatalf("removal: synced %q, %v", synced, err)
	}
	// The same path, but a new directory that its parent may not name yet.
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	write("a new directory at the path", dir, "p.json", chain(dir))
}

// A file system can give a new directory the inode number of a removed one.
func TestCodexDurableWriteSyncsAncestorsOfRecreatedDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows syncs no directories")
	}
	synced := 0
	t.Cleanup(func() { syncStateDir = platform.SyncDir })
	syncStateDir = func(*os.File) error { synced++; return nil }
	dir := filepath.Join(t.TempDir(), "state")
	for i := range 50 {
		synced = 0
		if err := writeCodexDurable(filepath.Join(dir, "p.json"), []byte("new")); err != nil {
			t.Fatal(err)
		}
		if synced < 2 {
			t.Fatalf("directory %d: its parents were not synced", i)
		}
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
	}
	syncedChains.Lock()
	defer syncedChains.Unlock()
	gone := slices.DeleteFunc(slices.Clone(syncedChains.dirs), func(f *os.File) bool { return f.Name() != dir })
	if len(gone) > 1 {
		t.Fatalf("%d removed directories are still open", len(gone))
	}
}
