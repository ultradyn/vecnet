//go:build windows

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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

// The hub issues the secret once. A reader that holds the config for longer
// than an ordinary save waits must not cost it.
func TestEnrolOutlastsReaderOfConfig(t *testing.T) {
	path, env := pinTestEnv(t, "[profiles.other]\nhub = \"http://hub\"\nsecret = \"kept\"\n")
	var reader *os.File
	var redeemed atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/enrol" {
			http.NotFound(w, r)
			return
		}
		redeemed.Add(1)
		var err error
		if reader, err = os.Open(path); err != nil {
			t.Error(err)
		}
		json.NewEncoder(w).Encode(map[string]string{"peer_id": "peer_x", "secret": "vn_issued_once", "name": "x"})
	}))
	t.Cleanup(srv.Close)
	var waited time.Duration
	var waits *[]time.Duration
	waits = onBusy(t, func(attempt int) {
		waited += (*waits)[attempt-1]
		if waited > 9*time.Second {
			reader.Close()
		}
	})
	code, _, errs := pinRun(env, "enrol", "--hub", srv.URL, "--token", "vn_enrol_tok", "--profile", "p")
	reader.Close()
	if code != 0 || redeemed.Load() != 1 {
		t.Fatalf("exit %d, redeemed %d, waited %v: %s", code, redeemed.Load(), waited, errs)
	}
	cfg, err := loadConfig(path)
	if err != nil || cfg.Profiles["p"].Secret != "vn_issued_once" || cfg.Profiles["other"].Secret != "kept" {
		t.Fatalf("profiles: %+v %v", cfg.Profiles, err)
	}
}

// The cache is written back whole, so a read that gave up must not end in a
// file with only the new message.
func TestRememberMessagesKeepsBusyCache(t *testing.T) {
	ch := cache{dir: filepath.Join(t.TempDir(), "private")}
	if err := ch.rememberMessages(t.Context(), map[string]string{"a": "thr_a"}); err != nil {
		t.Fatal(err)
	}
	h := openExclusive(t, filepath.Join(ch.dir, "messages.json"))
	var waited time.Duration
	released := false
	release := func() {
		if !released {
			released = true
			windows.CloseHandle(h)
		}
	}
	var waits *[]time.Duration
	waits = onBusy(t, func(attempt int) {
		// Past the limit of the read, so this wait is the replacement's.
		if waited += (*waits)[attempt-1]; waited > 500*time.Millisecond {
			release()
		}
	})
	err := ch.rememberMessages(t.Context(), map[string]string{"b": "thr_b"})
	release()
	if err == nil {
		t.Error("an unread cache was reported as updated")
	}
	if thread, _ := ch.threadOf("a"); thread != "thr_a" {
		t.Error("remembering one message dropped the others")
	}
}

// editWhileWaiting opens path as a program that is about to save it, and saves
// body while the first replacement of path waits for it.
func editWhileWaiting(t *testing.T, path, body string) {
	t.Helper()
	editor, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { editor.Close() })
	onBusy(t, func(attempt int) {
		if attempt != 2 {
			return
		}
		if err := editor.Truncate(0); err != nil {
			t.Error(err)
		}
		if _, err := editor.WriteAt([]byte(body), 0); err != nil {
			t.Error(err)
		}
		editor.Close()
	})
}

// The wait is for a program that may be saving the file. The command made its
// text from the version before that, so it must not put it on top.
func TestEditMadeWhileWaitingIsKept(t *testing.T) {
	const config = "operator_profile = \"p\"\n[profiles.p]\nhub = \"http://hub\"\nsecret = \"s\"\n[profiles.q]\nhub = \"http://hub\"\nsecret = \"s\"\n"
	installOS := agyInstallOS
	agyInstallOS = "linux" // the installer is refused here, its writing is not special
	t.Cleanup(func() { agyInstallOS = installOS })
	install := func(client string) func(*testing.T, string, func(string) string) (string, error) {
		return func(t *testing.T, path string, env func(string) string) (string, error) {
			code, _, errs := pinRun(env, "hook", "install", "--client", client, "--profile", "p", "--bin", "vecnet", "--settings", path, "--write")
			if code == 0 {
				return errs, nil
			}
			return errs, errors.New(errs)
		}
	}
	for name, c := range map[string]struct {
		before, edited, want string
		save                 func(t *testing.T, path string, env func(string) string) (string, error)
	}{
		"operator profile": {config, config + "# mine\n", "refusing to overwrite", func(_ *testing.T, path string, _ func(string) string) (string, error) {
			return "", setOperatorProfile(path, "q")
		}},
		"profile": {config, config + "# mine\n", "another program changed the config file", func(_ *testing.T, path string, _ func(string) string) (string, error) {
			return "", editProfiles(path, map[string]map[string]string{"p": {"hub": "http://new"}})
		}},
		"claude hooks": {"{}", `{"mine":true}`, "", install("claude")},
		"codex hooks":  {"{}", `{"mine":true}`, "settings drift", install("codex")},
		"agy hooks":    {"{}", `{"mine":{"enabled":true}}`, "", install("agy")},
		"pi extension": {piExtensionMarker + "\n", piExtensionMarker + "\n// mine\n", "another program changed", install("pi")},
		"launcher file": {"old", "mine", "launcher publication changed", func(_ *testing.T, path string, _ func(string) string) (string, error) {
			root, err := launcherOpenDir(filepath.Dir(path), filepath.Dir(path), false)
			if err != nil {
				return "", err
			}
			defer root.Close()
			return "", launcherPublishCAS(root, filepath.Base(path), []byte("old"), []byte("new"))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			conf, env := pinTestEnv(t, config)
			dir := filepath.Join(filepath.Dir(conf), "private")
			if err := cliFixtureMkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "edited.ts") // the ending that pi asks for
			if err := cliFixtureWriteFile(path, []byte(c.before), 0600); err != nil {
				t.Fatal(err)
			}
			editWhileWaiting(t, path, c.edited)
			said, err := c.save(t, path, env)
			if c.want == "" { // merged with the edit
				if got := string(pinRead(t, path)); err != nil || !strings.Contains(got, `"mine"`) || !strings.Contains(got, "--profile p") {
					t.Errorf("error = %v, output %q, content %s", err, said, got)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("error = %v, output %q", err, said)
			}
			if got := string(pinRead(t, path)); got != c.edited {
				t.Errorf("the edit is gone: %q", got)
			}
		})
	}
}

// An enrolment cannot refuse: its secret would be lost. It adds the profile to
// what the other program saved.
func TestEnrolKeepsEditMadeWhileWaiting(t *testing.T) {
	const before = "[profiles.other]\nhub = \"http://hub\"\nsecret = \"kept\"\n"
	const added = before + "[profiles.added]\nhub = \"http://hub\"\nsecret = \"by hand\"\n"
	const taken = added + "[profiles.p]\nhub = \"http://hub\"\nsecret = \"another\"\n"
	for name, edited := range map[string]string{"readable": added, "damaged": "[profiles.other\n", "same profile": taken} {
		t.Run(name, func(t *testing.T) {
			path, env := pinTestEnv(t, before)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/enrol" {
					http.NotFound(w, r)
					return
				}
				editWhileWaiting(t, path, edited)
				json.NewEncoder(w).Encode(map[string]string{"peer_id": "peer_x", "secret": "vn_issued_once", "name": "x"})
			}))
			t.Cleanup(srv.Close)
			code, _, errs := pinRun(env, "enrol", "--hub", srv.URL, "--token", "vn_enrol_tok", "--profile", "p")
			cfg, err := loadConfig(path)
			if code != 0 || err != nil || cfg.Profiles["p"].Secret != "vn_issued_once" || cfg.Profiles["other"].Secret != "kept" {
				t.Fatalf("exit %d: %s; profiles %+v %v", code, errs, cfg.Profiles, err)
			}
			kept, err := filepath.Glob(path + ".edited-*")
			if err != nil {
				t.Fatal(err)
			}
			if name == "readable" {
				if cfg.Profiles["added"].Secret != "by hand" || len(kept) != 0 {
					t.Fatalf("the edit is gone: %+v, kept %q", cfg.Profiles, kept)
				}
				return
			}
			if len(kept) != 1 || string(pinRead(t, kept[0])) != edited || !strings.Contains(errs, kept[0]) {
				t.Fatalf("the edit is gone: kept %q, stderr %q", kept, errs)
			}
			if name == "same profile" && (cfg.Profiles["added"].Secret != "by hand" || !strings.Contains(errs, "another credential in profile p")) {
				t.Fatalf("the edit is gone: %+v, stderr %q", cfg.Profiles, errs)
			}
		})
	}
}

// A program that saves the config in place empties it, writes it and closes it.
// Whatever an enrolment meets of that, the other profiles stay.
func TestEnrolMeetsHalfSavedConfig(t *testing.T) {
	const other = "[profiles.other]\nhub = \"http://hub\"\nsecret = \"kept\"\n"
	const edited = "# mine\n" + other + "[profiles.added]\nhub = \"http://hub\"\nsecret = \"by hand\"\n"
	// enrol saves profile p into a config that was read as other.
	enrol := func(t *testing.T, path string) (aside string, err error) {
		cfg, err := parseConfig(path, []byte(other))
		if err != nil {
			t.Fatal(err)
		}
		aside, _, _, err = saveEnrolled(path, []byte(other), cfg, "p", Profile{Hub: "http://hub", Secret: "vn_issued_once"}, "")
		return aside, err
	}
	onRewrite := func(t *testing.T, fn func()) {
		saved := enrolRewritten
		enrolRewritten = fn
		t.Cleanup(func() { enrolRewritten = saved })
	}
	put := func(t *testing.T, path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Error(err)
		}
	}
	for name, tc := range map[string]struct {
		met  string // what the enrolment finds in the file
		held bool   // the program still has it open
		then string // what the program saves next: when it is waited for, or after a rewrite
	}{
		"emptied, still open":     {"", true, edited},
		"written in two parts":    {"# mine\n", false, edited}, // the first is TOML without profiles
		"emptied after an edit":   {edited, false, ""},
		"stays empty":             {"", false, ""},
		"stays blank":             {"\r\n", false, "\r\n"},
		"is gone after a rewrite": {edited, false, "gone"},
	} {
		t.Run(name, func(t *testing.T) {
			path, _ := pinTestEnv(t, other)
			put(t, path, tc.met)
			var editor *os.File
			if tc.held {
				var err error
				if editor, err = os.OpenFile(path, os.O_RDWR, 0); err != nil {
					t.Fatal(err)
				}
				defer editor.Close()
			}
			next := sync.OnceFunc(func() {
				if tc.held {
					editor.Close()
				}
				if tc.then == "gone" {
					if err := os.Remove(path); err != nil {
						t.Error(err)
					}
					return
				}
				put(t, path, tc.then)
			})
			onRewrite(t, next)
			if tc.held {
				onBusy(t, func(int) { next() })
			}
			if aside, err := enrol(t, path); err != nil || aside != "" {
				t.Fatalf("kept aside %q: %v", aside, err)
			}
			cfg, err := loadConfig(path)
			if err != nil || cfg.Profiles["other"].Secret != "kept" || cfg.Profiles["p"].Secret != "vn_issued_once" {
				t.Fatalf("profiles %+v: %v", cfg.Profiles, err)
			}
			if (tc.met == edited || tc.then == edited) && cfg.Profiles["added"].Secret != "by hand" {
				t.Fatalf("the edit is gone: %+v", cfg.Profiles)
			}
		})
	}
	t.Run("stays open", func(t *testing.T) {
		limit := enrolSaveLimit
		enrolSaveLimit = 200 * time.Millisecond
		t.Cleanup(func() { enrolSaveLimit = limit })
		path, _ := pinTestEnv(t, other)
		editor, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer editor.Close()
		onBusy(t, func(int) {})
		// The text is the expected one, but the program can still write: the check
		// has to refuse it, and not leave that to the replacement, which comes later.
		_, err = enrol(t, path)
		var refused *os.PathError
		if !errors.As(err, &refused) || refused.Op != "open" || refused.Path != path {
			t.Fatalf("error = %#v", err)
		}
	})
	t.Run("never settles", func(t *testing.T) {
		limit := enrolSaveLimit
		enrolSaveLimit = 200 * time.Millisecond
		t.Cleanup(func() { enrolSaveLimit = limit })
		path, _ := pinTestEnv(t, other)
		saves, last := 0, ""
		save := func() {
			saves++
			last = fmt.Sprintf("# save %d\n%s", saves, other)
			put(t, path, last)
		}
		waits := onBusy(t, func(int) {})
		onRewrite(t, save)
		save()
		_, err := enrol(t, path)
		if !errors.Is(err, platform.ErrChanging) || !strings.Contains(err.Error(), "another program keeps changing the file") {
			t.Fatalf("error = %v", err)
		}
		var waited time.Duration
		for _, d := range *waits {
			waited += d
		}
		if waited != enrolSaveLimit {
			t.Errorf("gave up after %v", waited)
		}
		if got := string(pinRead(t, path)); got != last {
			t.Errorf("the last save is gone: %q", got)
		}
		if left, err := os.ReadDir(filepath.Dir(path)); err != nil || len(left) != 1 {
			t.Errorf("files left: %v %v", left, err)
		}
	})
}

// A config that is read-only, or that this user may not replace, never becomes
// writable by waiting, so enrol says so while the invitation is still good.
func TestEnrolRefusesReadOnlyConfig(t *testing.T) {
	setACL := func(t *testing.T, path, sddl string) {
		t.Helper()
		sd, err := windows.SecurityDescriptorFromString(sddl)
		if err != nil {
			t.Fatal(err)
		}
		acl, _, err := sd.DACL()
		if err != nil {
			t.Fatal(err)
		}
		if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
			t.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		deny func(t *testing.T, path string)
		want string
	}{
		"attribute": {func(t *testing.T, path string) {
			if err := os.Chmod(path, 0400); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(path, 0600) })
		}, "read-only"},
		"rights": {func(t *testing.T, path string) {
			user, err := windows.GetCurrentProcessToken().GetTokenUser()
			if err != nil {
				t.Fatal(err)
			}
			allow := "(A;;FA;;;" + user.User.Sid.String() + ")"
			// FILE_DELETE_CHILD for the directory, DELETE and every write for the file.
			for at, denied := range map[string]string{filepath.Dir(path): "0x00000040", path: "0x00010156"} {
				setACL(t, at, "D:P(D;;"+denied+";;;WD)"+allow)
				t.Cleanup(func() { setACL(t, at, "D:P"+allow) })
			}
		}, "replace "},
	} {
		t.Run(name, func(t *testing.T) {
			path, env := pinTestEnv(t, "")
			tc.deny(t, path)
			var redeemed atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { redeemed.Add(1) }))
			t.Cleanup(srv.Close)
			waits := onBusy(t, func(int) {})
			code, _, errs := pinRun(env, "enrol", "--hub", srv.URL, "--token", "vn_enrol_tok", "--profile", "p")
			if code != 1 || redeemed.Load() != 0 || len(*waits) != 0 || !strings.Contains(errs, tc.want) || !strings.Contains(errs, "invitation was not redeemed") {
				t.Fatalf("exit %d, redeemed %d, waited %d times: %s", code, redeemed.Load(), len(*waits), errs)
			}
		})
	}
}

// A state file that is only busy asks nobody to fix access rights.
func TestBusyDisplayStateNamesNoAccessRights(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "p.json")
	id := hookIdentity{Hub: "http://hub.example", Caller: "peer_test", Cred: hookCredential("test")}
	f := stateFile{path}
	if err := f.prepareDisplay(t.Context(), &id, true); err != nil {
		t.Fatal(err)
	}
	onBusy(t, func(int) {})
	var reader *os.File
	err := f.displayFor(t.Context(), &id, "dly_1", false, func() (err error) {
		reader, err = os.Open(path)
		return err
	}, platform.Replace)
	reader.Close()
	if !errors.Is(err, errWatchOutput) || strings.Contains(err.Error(), "fix the access") || !strings.Contains(err.Error(), "start the watch again") {
		t.Fatalf("error = %v", err)
	}
}

// A watch has printed the line already, so it waits longer for the record.
func TestWatchRecordOutlastsReader(t *testing.T) {
	for name, tc := range map[string]struct{ held, least, most time.Duration }{
		"closed after 10 s": {10 * time.Second, 10 * time.Second, 11 * time.Second},
		"never closed":      {time.Hour, 30 * time.Second, 30 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state", "p.json")
			id := hookIdentity{Hub: "http://hub.example", Caller: "peer_test", Cred: hookCredential("test")}
			w := &watcher{a: &app{ctx: t.Context()}, shown: &stateFile{path}, identity: &id}
			if err := w.shown.prepareDisplay(t.Context(), &id, true); err != nil {
				t.Fatal(err)
			}
			var reader *os.File
			var waited time.Duration
			var waits *[]time.Duration
			waits = onBusy(t, func(attempt int) {
				if waited += (*waits)[attempt-1]; waited > tc.held {
					reader.Close()
				}
			})
			printed := 0
			err := w.displayShared("dly_1", false, func() (err error) {
				printed++
				reader, err = os.Open(path)
				return err
			})
			reader.Close()
			recorded := slices.Contains(readHookState(t, path).Displayed, "dly_1")
			if want := tc.held < recordWait; recorded != want || (err == nil) != want || printed != 1 || waited < tc.least || waited > tc.most {
				t.Fatalf("recorded = %t, printed %d times, waited %v: %v", recorded, printed, waited, err)
			}
			if err != nil && !errors.Is(err, errWatchOutput) {
				t.Fatalf("error = %v", err)
			}
		})
	}
}

// Saved keys that another program has open are in no need of repair.
func TestWatchBusyPinsNeedNoRepair(t *testing.T) {
	hub := newPinHub(t, testIdentityKey(t, "1"), nil)
	w, pins, _, errs := provedWatch(t, hub, nil)
	onBusy(t, func(int) {})
	h := openExclusive(t, pins)
	for range 2 {
		if err := w.verifyConnection(); !errors.Is(err, errPinsUnreadable) {
			t.Errorf("busy pins: %v", err)
		}
	}
	windows.CloseHandle(h)
	if got := errs.String(); strings.Count(got, "\n") != 1 || strings.Contains(got, "repair") || !strings.Contains(got, "another program has that file open") {
		t.Errorf("stderr = %q", got)
	}
	damagePins(t, pins)
	if err := w.verifyConnection(); !errors.Is(err, errPinsUnreadable) || strings.Count(errs.String(), "repair that file") != 1 {
		t.Errorf("damaged pins: %v, stderr %q", err, errs.String())
	}
}

// Nor is it an outage of the hub when the key it proved cannot be saved yet.
func TestWatchHoldsTheKeyWhilePinsAreBusy(t *testing.T) {
	hub := newPinHub(t, testIdentityKey(t, "1"), nil)
	w, pins, _, errs := provedWatch(t, hub, nil)
	if err := writePins(pins, map[string]pinRecord{}); err != nil {
		t.Fatal(err)
	}
	reader, err := os.Open(pins)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	onBusy(t, func(int) {})
	for range 2 {
		if err := w.verifyConnection(); err != nil {
			t.Fatal(err)
		}
	}
	if got := errs.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "cannot save the hub's key") || strings.Contains(got, "writable") {
		t.Fatalf("stderr = %q", got)
	}
	reader.Close()
	if err := w.verifyConnection(); err != nil {
		t.Fatal(err)
	}
	if records, err := readPins(pins); err != nil || records["p"].Pubkey != hub.key.Load().Pubkey {
		t.Fatalf("the key was not saved afterwards: %+v %v", records, err)
	}
}
