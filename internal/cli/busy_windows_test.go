//go:build windows

package cli

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/XertroV/vecnet/internal/platform"
)

// onBusy replaces the wait between attempts on a busy file with fn, so a test
// decides after how many refusals the other process lets go. It returns the
// waits asked for.
func onBusy(t *testing.T, fn func(attempt int)) *[]time.Duration {
	t.Helper()
	waits := new([]time.Duration)
	saved := platform.BusySleep
	platform.BusySleep = func(d time.Duration) {
		*waits = append(*waits, d)
		fn(len(*waits))
	}
	t.Cleanup(func() { platform.BusySleep = saved })
	return waits
}

// openExclusive holds path the way a replacement in progress does: no other
// open is allowed until it is closed.
func openExclusive(t *testing.T, path string) windows.Handle {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// Every file that vecnet replaces is read through a retry: a read that lands on
// a replacement must neither fail nor be taken for an empty or damaged file.
func TestReadersWaitForReplacement(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	file := func(name, body string) string {
		path := filepath.Join(dir, name)
		if err := writeFileAtomic(path, []byte(body)); err != nil {
			t.Fatal(err)
		}
		return path
	}
	refused := errors.New("read as empty or damaged")
	expect := func(ok bool, err error) error {
		if err == nil && !ok {
			return refused
		}
		return err
	}
	id := hookIdentity{Hub: "http://hub", Caller: "peer_a", Cred: "0123456789abcdef"}
	state := stateFile{file("p.json", `{"hub":"http://hub","caller":"peer_a","cred":"0123456789abcdef","shown":["d1"]}`)}
	bound := stateFile{file("q.json", `{"shown":["d1"]}`)}
	file("q+session.json", `{"session":"s1"}`)
	sessions := file("+sessions.json", `{}`)
	shown := func(f stateFile) error {
		var got []string
		err := f.update(context.Background(), func(s *hookState) error { got = s.Shown; return errPinsReadOnly })
		if errors.Is(err, errPinsReadOnly) {
			err = nil
		}
		return expect(len(got) == 1, err)
	}
	for name, c := range map[string]struct {
		path string
		read func(path string) error
	}{
		"pins": {file("pins.json", `{"p":{"Hub":"http://hub"}}`), func(path string) error {
			records, err := readPins(path)
			return expect(len(records) == 1, err)
		}},
		"config": {file("config.toml", "[profiles.p]\nhub = \"http://hub\"\n"), func(path string) error {
			cfg, err := loadConfig(path)
			return expect(len(cfg.Profiles) == 1, err)
		}},
		"message cache": {file("messages.json", `{"m":"t"}`), func(string) error {
			_, ok := cache{dir: dir}.threadOf("m")
			return expect(ok, nil)
		}},
		"hook state":   {state.path, func(string) error { return shown(state) }},
		"hook binding": {bindingPath(bound.path), func(string) error { return shown(bound) }},
		"display state": {state.path, func(string) error {
			return state.displayState(&hookState{Hub: id.Hub, Caller: id.Caller, Cred: id.Cred}, &id, false)
		}},
		"sessions": {sessions, func(path string) error {
			_, err := registerSession(context.Background(), path, "s", "p", time.Now())
			return err
		}},
		"read-private": {file("private.json", `{}`), func(path string) error {
			var out bytes.Buffer
			err := (&app{stdout: &out}).cmdLocalPlatform([]string{"read-private", path})
			return expect(out.String() == "{}", err)
		}},
		"launcher file": {file("install.json", `{}`), func(path string) error {
			var v map[string]any
			return launcherReadJSON(path, &v)
		}},
		"hook settings": {file("settings.json", `{}`), func(path string) error {
			return expect(string(hookReadSettings(path)) == "{}", nil)
		}},
	} {
		h := openExclusive(t, c.path)
		waits := onBusy(t, func(attempt int) {
			if attempt == 2 {
				windows.CloseHandle(h)
			}
		})
		err := c.read(c.path)
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if len(*waits) < 2 {
			windows.CloseHandle(h)
			t.Errorf("%s: waited %d times, want 2", name, len(*waits))
		}
	}
}
