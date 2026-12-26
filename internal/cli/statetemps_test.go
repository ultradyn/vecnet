package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const tempHex = ".0123456789abcdef01234567"

// plantTemps puts files of a killed writer, and names that only look like them,
// into dir. It returns the names that a sweep has to leave.
func plantTemps(t *testing.T, dir string) (keep []string) {
	t.Helper()
	if err := cliFixtureMkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-25 * time.Hour)
	for name, at := range map[string]time.Time{
		".other.json" + tempHex:           old,
		".other@peer_a.json" + tempHex:    old,
		".other+session.json" + tempHex:   old,
		".fresh.json" + tempHex:           time.Now().Add(-22 * time.Hour),
		"other.json":                      old,
		"other.json.lock":                 old,
		"other.json" + tempHex:            old,
		".other.json.0123456789abcdef":    old,
		".other.json" + tempHex + ".keep": old,
		".other.toml" + tempHex:           old,
	} {
		path := filepath.Join(dir, name)
		if err := cliFixtureWriteFile(path, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
		if name != ".other.json"+tempHex && name != ".other@peer_a.json"+tempHex && name != ".other+session.json"+tempHex {
			keep = append(keep, name)
		}
	}
	name := ".directory.json" + tempHex
	if err := cliFixtureMkdir(filepath.Join(dir, name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(dir, name), old, old); err != nil {
		t.Fatal(err)
	}
	return append(keep, name)
}

// tempsLeft reports whether the files of the killed writer are still in dir,
// and fails when anything else is gone.
func tempsLeft(t *testing.T, dir string, keep []string) bool {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	for _, name := range keep {
		if !slices.Contains(names, name) {
			t.Errorf("%s was removed", name)
		}
	}
	return slices.Contains(names, ".other.json"+tempHex) || slices.Contains(names, ".other@peer_a.json"+tempHex) || slices.Contains(names, ".other+session.json"+tempHex)
}

func forgetTempSweeps(t *testing.T) {
	t.Helper()
	tempSweeps.Lock()
	defer tempSweeps.Unlock()
	clear(tempSweeps.last)
}

func TestStrictStateWriteSweepsOldTemps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "p.json")
	dir := filepath.Dir(path)
	keep := plantTemps(t, dir)
	refused := errors.New("refused")
	for name, step := range map[string]func() error{
		"ordinary write": func() error {
			return stateFile{path}.update(t.Context(), func(s *hookState) error { return nil })
		},
		"refused strict write": func() error {
			err := codexUpdateState(t.Context(), path, true, func(s *hookState) error { return refused })
			if errors.Is(err, refused) {
				return nil
			}
			return err
		},
	} {
		if err := step(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !tempsLeft(t, dir, keep) {
			t.Fatalf("%s swept the directory", name)
		}
	}
	strict := func() {
		t.Helper()
		if err := codexUpdateState(t.Context(), path, true, func(s *hookState) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	strict()
	if tempsLeft(t, dir, keep) {
		t.Fatal("old temporary files are left after a strict write")
	}
	plantAgain := filepath.Join(dir, ".other.json"+tempHex)
	if err := cliFixtureWriteFile(plantAgain, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(plantAgain, old, old); err != nil {
		t.Fatal(err)
	}
	strict()
	sweepStateTemps(dir, time.Now().Add(59*time.Minute))
	if !tempsLeft(t, dir, keep) {
		t.Fatal("swept twice within an hour")
	}
	sweepStateTemps(dir, time.Now().Add(61*time.Minute))
	if tempsLeft(t, dir, keep) {
		t.Fatal("not swept after an hour")
	}
	sweepStateTemps(filepath.Join(dir, "missing"), time.Now()) // no error to report
}

// The inbox writes its proof without updateMode.
func TestInboxSweepsOldStateTemps(t *testing.T) {
	f := newAppHookFixture(t)
	f.add(t, "wake_idle", "printed", "")
	f.run(t, "busy", "wake")
	dir := filepath.Dir(f.path)
	keep := plantTemps(t, dir)
	forgetTempSweeps(t)
	var out bytes.Buffer
	if code, stderr := runDisplayInbox(t, f.env, &out, "inbox", "--since", "e1.0"); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if s := readHookState(t, f.path); !slices.Contains(s.Displayed, "dly_1") {
		t.Fatalf("the fixture wrote no display proof: %+v", s)
	}
	if tempsLeft(t, dir, keep) {
		t.Fatal("old temporary files are left")
	}
}

func TestCacheWriteSweepsOldTemps(t *testing.T) {
	ch := cache{dir: filepath.Join(t.TempDir(), "cache")}
	keep := plantTemps(t, ch.dir)
	if err := ch.rememberMessages(t.Context(), map[string]string{"msg_a": "thr_a"}); err != nil {
		t.Fatal(err)
	}
	if tempsLeft(t, ch.dir, keep) {
		t.Fatal("old temporary files are left")
	}
}

// The bindings, the opt-outs and the pending sends come from the same writer.
func TestCodexBindingWriteSweepsOldTemps(t *testing.T) {
	for _, command := range []string{"bind", "unbind"} {
		t.Run(command, func(t *testing.T) {
			f := newBindFixture(t)
			f.bind("p", bindT1)
			dir, pending := filepath.Dir(f.path), "bindings.json."+strings.Repeat("a", 32)+".pending"
			keep := plantTemps(t, dir)
			temps := []string{".bindings.json" + tempHex, ".bindings.json.optout" + tempHex, "." + pending + tempHex}
			old := time.Now().Add(-25 * time.Hour)
			for _, name := range append([]string{pending, ".bindings.json.other" + tempHex}, temps...) {
				if err := cliFixtureWriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(filepath.Join(dir, name), old, old); err != nil {
					t.Fatal(err)
				}
			}
			forgetTempSweeps(t)
			if command == "bind" {
				f.bind("q", bindT2)
			} else {
				f.ok("unbind")
			}
			if tempsLeft(t, dir, append(keep, pending, ".bindings.json.other"+tempHex, "bindings.json")) {
				t.Error("old temporary files are left")
			}
			for _, name := range temps {
				if _, err := os.Lstat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s is left: %v", name, err)
				}
			}
		})
	}
}
