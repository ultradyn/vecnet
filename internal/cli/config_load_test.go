package cli

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/platform"
)

// Only what the decoder refuses is a parse error. A file that cannot be read
// says so, or the user goes looking for a mistake that is not in it.
func TestLoadConfigTellsReadFromParseErrors(t *testing.T) {
	dir := t.TempDir()
	_, err := loadConfig(dir)
	var parse *configParseError
	var read *os.PathError
	if err == nil || errors.As(err, &parse) || !errors.As(err, &read) || !strings.Contains(err.Error(), dir) {
		t.Fatalf("unreadable config: %v", err)
	}

	const secret = "vn_operator_DO_NOT_PRINT"
	path := filepath.Join(dir, "config.toml")
	for name, body := range map[string]string{
		"syntax":      "[profiles.p]\nhub = \"http://hub\"\nsecret = \"" + secret + "\n",
		"bare value":  "[profiles.p]\nsecret = " + secret + "\n",
		"wrong type":  "[profiles]\np = \"" + secret + "\"\n",
		"bad key":     "[profiles.p]\n" + secret + "\n",
		"not utf-8":   "[profiles.p]\nsecret = \"" + secret + "\xff\"\n",
		"twice":       "[profiles.p]\nsecret = \"" + secret + "\"\nsecret = \"" + secret + "\"\n",
		"out of type": "default = 1\n[profiles.p]\nsecret = \"" + secret + "\"\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := loadConfig(path)
		if !errors.As(err, &parse) || !strings.HasPrefix(err.Error(), "config.toml: parse error") {
			t.Errorf("%s: %v", name, err)
		}
		for e := err; e != nil; e = errors.Unwrap(e) {
			if strings.Contains(e.Error(), "DO_NOT_PRINT") {
				t.Errorf("%s: the error quotes the file: %v", name, e)
			}
		}
	}
}

// The cache is read, added to and written back whole. One that cannot be read
// is left as it is; one that is missing or damaged starts anew.
func TestRememberMessagesKeepsUnreadableCache(t *testing.T) {
	ch := cache{dir: t.TempDir()}
	path := filepath.Join(ch.dir, "messages.json")
	remember := func(id string) error { return ch.rememberMessages(t.Context(), map[string]string{id: "thr_" + id}) }
	if err := remember("a"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{damaged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := remember("b"); err != nil {
		t.Fatal(err)
	}
	if thread, _ := ch.threadOf("b"); thread != "thr_b" {
		t.Fatalf("a damaged cache was not replaced: %q", thread)
	}
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		return // no mode bits stop this user; busy_windows_test.go has its own case
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	err := remember("c")
	if cerr := os.Chmod(path, 0o600); cerr != nil {
		t.Fatal(cerr)
	}
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("error does not name the cache: %v", err)
	}
	if thread, _ := ch.threadOf("b"); thread != "thr_b" {
		t.Error("remembering one message dropped the others")
	}
}

// The hub issues the secret once, so a config that cannot be written is refused
// while the invitation is still good.
func TestEnrolChecksConfigBeforeRedeeming(t *testing.T) {
	path, env := pinTestEnv(t, "")
	// The lock file exists, so that only a new file is refused.
	if err := cliFixtureWriteFile(path+".lock", nil, 0600); err != nil {
		t.Fatal(err)
	}
	readOnlyDir(t, filepath.Dir(path))
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	t.Cleanup(srv.Close)
	code, _, errs := pinRun(env, "enrol", "--hub", srv.URL, "--token", "vn_enrol_tok", "--profile", "p")
	if code != 1 || requests.Load() != 0 || !strings.Contains(errs, "invitation was not redeemed") || !strings.Contains(errs, filepath.Dir(path)) {
		t.Fatalf("exit %d, %d requests, stderr %q", code, requests.Load(), errs)
	}
}

// enrolHub answers every enrolment with a new credential, or with status.
func enrolHub(t *testing.T, status int) (url string, requests *atomic.Int32) {
	t.Helper()
	requests = new(atomic.Int32)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		fmt.Fprintf(w, `{"peer_id":"peer_0000000000000000000000000%d","secret":"vn_peer_DO_NOT_PRINT_%d","name":"x"}`, n, n)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, requests
}

func enrolBackupsOf(t *testing.T, path string) []string {
	t.Helper()
	path, err := canonicalLocalSetupPath(path) // as enrol prints it
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(path + ".enrol-*.bak")
	if err != nil {
		t.Fatal(err)
	}
	return files
}

const enrolOldProfile = "# mine\n[profiles.p]\nhub = \"http://hub\"\nsecret = \"vn_peer_DO_NOT_PRINT_old\"\npeer_id = \"peer_0000000000000000000000000A\"\n"

// A program that saves the config in place, in more than one write, can be met
// halfway: what it has written so far reads as an edit without the rest.
func TestEnrolKeepsCredentialsOfHalfWrittenConfig(t *testing.T) {
	const first = "[profiles.a]\nhub = \"http://hub\"\nsecret = \"vn_peer_DO_NOT_PRINT_a\"\n"
	const rest = "[profiles.b]\nhub = \"http://hub\"\nsecret = \"vn_peer_DO_NOT_PRINT_b\"\n"
	for name, tc := range map[string]struct {
		profile, found string
		kept           string // pattern of the one file that has the config from before
	}{
		"new profile":      {"p", first, ".before-*"},
		"replaced profile": {"a", first, ".enrol-*.bak"},
		"renamed profile":  {"p", first + strings.Replace(rest, "profiles.b", "profiles.c", 1), ""},
	} {
		t.Run(name, func(t *testing.T) {
			path, env := pinTestEnv(t, first+rest)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := cliFixtureWriteFile(path, []byte(tc.found), 0600); err != nil {
					t.Error(err)
				}
				fmt.Fprint(w, `{"peer_id":"peer_00000000000000000000000001","secret":"vn_peer_DO_NOT_PRINT_1","name":"x"}`)
			}))
			t.Cleanup(srv.Close)
			code, out, errs := pinRun(env, "enrol", "--hub", srv.URL, "--token", "vn_enrol_tok", "--profile", tc.profile)
			cfg, err := loadConfig(path)
			if code != 0 || err != nil || cfg.Profiles[tc.profile].Secret != "vn_peer_DO_NOT_PRINT_1" || strings.Contains(out+errs, "DO_NOT_PRINT") {
				t.Fatalf("exit %d, output %q %q: %v", code, out, errs, err)
			}
			var kept []string
			for _, pattern := range []string{".before-*", ".edited-*", ".enrol-*.bak"} {
				found, err := filepath.Glob(path + pattern)
				if err != nil {
					t.Fatal(err)
				}
				kept = append(kept, found...)
			}
			if tc.kept == "" {
				if len(kept) != 0 {
					t.Errorf("no credential is missing, but kept: %v", kept)
				}
				return
			}
			if len(kept) != 1 {
				t.Fatalf("kept %v, want one file", kept)
			}
			if ok, _ := filepath.Match(path+tc.kept, kept[0]); !ok || string(pinRead(t, kept[0])) != first+rest || !strings.Contains(errs, filepath.Base(kept[0])) {
				t.Errorf("the config from before is not kept and named: %v, stderr %q", kept, errs)
			}
		})
	}
}

// meetEdits enrols profile while another program saves the config: edits[0] during
// the request, and each further one after enrol has made its text anew. It returns
// the files that enrol leaves beside the config.
func meetEdits(t *testing.T, config, profile string, edits ...string) (path string, code int, errs string, kept []string) {
	t.Helper()
	path, env := pinTestEnv(t, config)
	path, err := canonicalLocalSetupPath(path) // as enrol prints it
	if err != nil {
		t.Fatal(err)
	}
	put := func() {
		if len(edits) > 0 {
			if err := cliFixtureWriteFile(path, []byte(edits[0]), 0600); err != nil {
				t.Error(err)
			}
			edits = edits[1:]
		}
	}
	rewritten := enrolRewritten
	t.Cleanup(func() { enrolRewritten = rewritten })
	enrolRewritten = func() { put(); rewritten() }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		put()
		fmt.Fprint(w, `{"peer_id":"peer_00000000000000000000000001","secret":"vn_peer_DO_NOT_PRINT_1","name":"x"}`)
	}))
	t.Cleanup(srv.Close)
	code, out, errs := pinRun(env, "enrol", "--hub", srv.URL, "--token", "vn_enrol_tok", "--profile", profile)
	if strings.Contains(out+errs, "DO_NOT_PRINT") {
		t.Errorf("a secret is printed: %q %q", out, errs)
	}
	files, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if !strings.HasPrefix(file.Name(), filepath.Base(path)+".") || strings.HasSuffix(file.Name(), ".lock") {
			continue
		}
		if info, err := file.Info(); err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
			t.Errorf("%s has mode %v: %v", file.Name(), info.Mode(), err)
		}
		kept = append(kept, filepath.Join(filepath.Dir(path), file.Name()))
	}
	return path, code, errs, kept
}

// savedProfile is one profile of a config, with a secret unless that is empty.
func savedProfile(name, secret string) string {
	text := "[profiles." + name + "]\nhub = \"http://hub\"\n"
	if secret != "" {
		text += "secret = \"vn_peer_DO_NOT_PRINT_" + secret + "\"\n"
	}
	return text
}

func TestEnrolKeepsOnlyFilesThatAreNeeded(t *testing.T) {
	a, b := savedProfile("a", "a"), savedProfile("b", "b")
	for name, tc := range map[string]struct {
		config string
		edits  []string
	}{
		"half-written, then complete":        {a + b, []string{a, a + b}},
		"another credential, then the known": {a + b, []string{a + b + savedProfile("p", "other"), a + b}},
		"a profile without a secret goes":    {a + savedProfile("n", ""), []string{a}},
	} {
		t.Run(name, func(t *testing.T) {
			path, code, errs, kept := meetEdits(t, tc.config, "p", tc.edits...)
			cfg, err := loadConfig(path)
			if code != 0 || errs != "" || err != nil || cfg.Profiles["p"].Secret != "vn_peer_DO_NOT_PRINT_1" || len(kept) != 0 {
				t.Fatalf("exit %d, kept %v, stderr %q: %v", code, kept, errs, err)
			}
		})
	}
}

// The file made for the replaced credential is then the only copy of another one.
func TestEnrolNamesBackupWithAnotherCredential(t *testing.T) {
	a, b, p := savedProfile("a", "a"), savedProfile("b", "b"), savedProfile("p", "old")
	for name, tc := range map[string]struct {
		edits []string
		says  bool
	}{
		"b is missing":                {[]string{a + p}, true},
		"p is missing":                {[]string{a + b}, false},
		"half-written, then complete": {[]string{a, a + b + p}, false},
	} {
		t.Run(name, func(t *testing.T) {
			_, code, errs, kept := meetEdits(t, a+b+p, "p", tc.edits...)
			if code != 0 || len(kept) != 1 || string(pinRead(t, kept[0])) != a+b+p {
				t.Fatalf("exit %d, kept %v, stderr %q", code, kept, errs)
			}
			if said := strings.Contains(errs, "without a credential that it had before"); said != tc.says || strings.Count(errs, kept[0]) != map[bool]int{true: 2, false: 1}[tc.says] {
				t.Errorf("stderr %q", errs)
			}
		})
	}
}

// The save can fail before the config is replaced and after it. Only in the first
// case is a file with the credentials from before of no use.
func TestEnrolKeepsFilesOfFailedSave(t *testing.T) {
	a, b := savedProfile("a", "a"), savedProfile("b", "b")
	t.Run("after the replacement", func(t *testing.T) {
		sync := syncDir
		t.Cleanup(func() { syncDir = sync })
		syncDir = func(*os.File) error { return syscall.EIO }
		path, code, errs, kept := meetEdits(t, a+b, "p", a+savedProfile("p", "other"))
		if cfg, err := loadConfig(path); code != 1 || err != nil || cfg.Profiles["p"].Secret != "vn_peer_DO_NOT_PRINT_1" || len(kept) != 2 {
			t.Fatalf("exit %d, kept %v, stderr %q: %v", code, kept, errs, err)
		}
		for _, file := range kept {
			if !strings.Contains(errs, file) {
				t.Errorf("%s is not named: %q", file, errs)
			}
		}
	})
	t.Run("after it, and the config cannot be read", func(t *testing.T) {
		sync := syncDir
		t.Cleanup(func() { syncDir = sync })
		syncDir = func(dir *os.File) error {
			return errors.Join(syscall.EIO, os.WriteFile(filepath.Join(dir.Name(), "config.toml"), []byte("[half"), 0600))
		}
		_, code, errs, kept := meetEdits(t, a+b, "p", a)
		if code != 1 || len(kept) != 1 || string(pinRead(t, kept[0])) != a+b || !strings.Contains(errs, kept[0]) {
			t.Fatalf("exit %d, kept %v, stderr %q", code, kept, errs)
		}
	})
	t.Run("before it", func(t *testing.T) {
		write := writeSynced
		t.Cleanup(func() { writeSynced = write })
		writeSynced = func(f *os.File, raw []byte) error {
			if bytes.Contains(raw, []byte("PRINT_1")) && !bytes.Contains(raw, []byte("profiles.b")) {
				f.Close()
				return syscall.EIO
			}
			return write(f, raw)
		}
		path, code, errs, kept := meetEdits(t, a+b, "p", a)
		if code != 1 || string(pinRead(t, path)) != a || len(kept) != 0 {
			t.Fatalf("exit %d, kept %v, stderr %q", code, kept, errs)
		}
	})
	t.Run("in a directory that is read-only by then", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("no directory permission keeps this user from deleting the file")
		}
		rewritten := enrolRewritten
		t.Cleanup(func() { enrolRewritten = rewritten })
		var dir string
		enrolRewritten = func() { readOnlyDir(t, dir) }
		write := writeSynced
		t.Cleanup(func() { writeSynced = write })
		writeSynced = func(f *os.File, raw []byte) error { dir = filepath.Dir(f.Name()); return write(f, raw) }
		_, code, errs, kept := meetEdits(t, a+b, "p", a)
		// It can be the only copy of a credential, so nobody is told to delete it unread.
		if code != 1 || len(kept) != 1 || !strings.Contains(errs, kept[0]+" holds live credentials and could not be deleted: compare it with ") {
			t.Fatalf("exit %d, kept %v, stderr %q", code, kept, errs)
		}
	})
}

// A file that somebody else has deleted is not one that enrol could not delete.
func TestEnrolFileThatIsGone(t *testing.T) {
	a, b := savedProfile("a", "a"), savedProfile("b", "b")
	rewritten, write := enrolRewritten, writeSynced
	t.Cleanup(func() { enrolRewritten, writeSynced = rewritten, write })
	var dir string
	writeSynced = func(f *os.File, raw []byte) error { dir = filepath.Dir(f.Name()); return write(f, raw) }
	gone := 0
	enrolRewritten = func() {
		files, _ := filepath.Glob(filepath.Join(dir, "config.toml.before-*"))
		for _, file := range files {
			if err := os.Remove(file); err != nil {
				t.Error(err)
			}
			gone++
		}
	}
	_, code, errs, kept := meetEdits(t, a+b, "p", a, a+b)
	if code != 0 || errs != "" || len(kept) != 0 || gone != 1 {
		t.Fatalf("exit %d, kept %v, %d deleted, stderr %q", code, kept, gone, errs)
	}
}

// The hub issued the old secret once, so enrolling over its profile keeps it.
func TestEnrolKeepsReplacedCredential(t *testing.T) {
	// Two enrolments in one second must not share a backup.
	at := time.Now()
	saved := enrolBackupTime
	enrolBackupTime = func() time.Time { return at }
	t.Cleanup(func() { enrolBackupTime = saved })
	path, env := pinTestEnv(t, enrolOldProfile)
	hub, _ := enrolHub(t, http.StatusOK)
	known := map[string]bool{}
	for _, peer := range []string{"peer_0000000000000000000000000A", "peer_00000000000000000000000001"} {
		before := pinRead(t, path)
		code, out, errs := pinRun(env, "enrol", "--hub", hub, "--token", "vn_enrol_tok", "--profile", "p")
		if code != 0 || strings.Contains(out+errs, "DO_NOT_PRINT") {
			t.Fatalf("exit %d: %q %q", code, out, errs)
		}
		var kept string
		for _, file := range enrolBackupsOf(t, path) {
			if !known[file] {
				kept = file
			}
			known[file] = true
		}
		if kept == "" || !bytes.Equal(pinRead(t, kept), before) {
			t.Fatalf("the config from before is not in a backup of its own: %v, stderr %q", known, errs)
		}
		cliFixtureRequireMode(t, kept, 0600)
		if strings.Count(errs, "\n") != 1 || !strings.Contains(errs, peer) || !strings.Contains(errs, kept) || !strings.Contains(errs, "live credential") {
			t.Fatalf("stderr %q does not name %s and %s", errs, peer, kept)
		}
	}
	if len(known) != 2 {
		t.Fatalf("backups: %v", known)
	}
	if _, err := os.Stat(path + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("the backup of profile edits was used: %v", err)
	}
}

func TestEnrolWithoutReplacedCredentialMakesNoBackup(t *testing.T) {
	for name, tc := range map[string]struct {
		config string
		status int
		want   int
	}{
		"new profile":        {strings.ReplaceAll(enrolOldProfile, "profiles.p", "profiles.other"), http.StatusOK, 0},
		"no config":          {"", http.StatusOK, 0},
		"profile, no secret": {"[profiles.p]\nhub = \"http://hub\"\n", http.StatusOK, 0},
		"invitation refused": {enrolOldProfile, http.StatusUnauthorized, 2},
	} {
		t.Run(name, func(t *testing.T) {
			path, env := pinTestEnv(t, tc.config)
			hub, requests := enrolHub(t, tc.status)
			code, _, errs := pinRun(env, "enrol", "--hub", hub, "--token", "vn_enrol_tok", "--profile", "p")
			if code != tc.want || requests.Load() != 1 || strings.Contains(errs, "credential") {
				t.Fatalf("exit %d, %d requests, stderr %q", code, requests.Load(), errs)
			}
			if files := enrolBackupsOf(t, path); len(files) != 0 {
				t.Fatalf("backups: %v", files)
			}
			if tc.status != http.StatusOK && string(pinRead(t, path)) != tc.config {
				t.Fatal("a refused invitation changed the config")
			}
		})
	}
}

// The peer id comes from a file that people edit, so only an id is printed.
func TestEnrolDoesNotQuoteReplacedProfile(t *testing.T) {
	path, env := pinTestEnv(t, strings.Replace(enrolOldProfile, "peer_0000000000000000000000000A", "DO_NOT_PRINT", 1))
	hub, _ := enrolHub(t, http.StatusOK)
	code, out, errs := pinRun(env, "enrol", "--hub", hub, "--token", "vn_enrol_tok", "--profile", "p")
	files := enrolBackupsOf(t, path)
	if code != 0 || len(files) != 1 || !strings.Contains(errs, files[0]) || strings.Contains(out+errs, "DO_NOT_PRINT") {
		t.Fatalf("exit %d, backups %v, output %q %q", code, files, out, errs)
	}
}

func TestEnrolNeedsBackupBeforeRedeeming(t *testing.T) {
	path, env := pinTestEnv(t, enrolOldProfile)
	// The lock is taken by then, so only the backup is refused.
	saved := enrolBackupTime
	enrolBackupTime = func() time.Time { readOnlyDir(t, filepath.Dir(path)); return time.Now() }
	t.Cleanup(func() { enrolBackupTime = saved })
	hub, requests := enrolHub(t, http.StatusOK)
	code, _, errs := pinRun(env, "enrol", "--hub", hub, "--token", "vn_enrol_tok", "--profile", "p")
	if code != 1 || requests.Load() != 0 || !strings.Contains(errs, "backed up; invitation was not redeemed") || strings.Contains(errs, "DO_NOT_PRINT") {
		t.Fatalf("exit %d, %d requests, stderr %q", code, requests.Load(), errs)
	}
	if string(pinRead(t, path)) != enrolOldProfile {
		t.Fatal("the config changed")
	}
}

// The old credential is gone from the config here and the new one was not saved:
// the backup is the only copy.
func TestEnrolKeepsBackupWhenSaveFails(t *testing.T) {
	path, env := pinTestEnv(t, enrolOldProfile)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := os.Remove(path); err != nil {
			t.Error(err)
		}
		if err := cliFixtureMkdir(path, 0700); err != nil {
			t.Error(err)
		}
		fmt.Fprint(w, `{"peer_id":"peer_00000000000000000000000001","secret":"vn_peer_DO_NOT_PRINT_1","name":"x"}`)
	}))
	t.Cleanup(srv.Close)
	code, _, errs := pinRun(env, "enrol", "--hub", srv.URL, "--token", "vn_enrol_tok", "--profile", "p")
	files := enrolBackupsOf(t, path)
	if code != 1 || len(files) != 1 || string(pinRead(t, files[0])) != enrolOldProfile || !strings.Contains(errs, files[0]) || strings.Contains(errs, "DO_NOT_PRINT") {
		t.Fatalf("exit %d, backups %v, stderr %q", code, files, errs)
	}
}

// A backup that nothing needs is still a file with a live credential.
func TestEnrolNamesBackupItCannotDelete(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("no directory permission keeps this user from deleting the file")
	}
	path, env := pinTestEnv(t, enrolOldProfile)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		readOnlyDir(t, filepath.Dir(path))
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	code, _, errs := pinRun(env, "enrol", "--hub", srv.URL, "--token", "vn_enrol_tok", "--profile", "p")
	files := enrolBackupsOf(t, path)
	if code != 2 || len(files) != 1 || !strings.Contains(errs, files[0]) || !strings.Contains(errs, "live credential") {
		t.Fatalf("exit %d, backups %v, stderr %q", code, files, errs)
	}
}

// fullDisk makes the directory of path a disk of size bytes for everything that
// an enrolment writes there.
func fullDisk(t *testing.T, path string, size int) {
	t.Helper()
	dir, write := filepath.Dir(path), writeSynced
	t.Cleanup(func() { writeSynced = write })
	writeSynced = func(f *os.File, raw []byte) error {
		used := len(raw)
		files, err := os.ReadDir(dir)
		if err != nil {
			t.Error(err)
		}
		for _, file := range files {
			if info, err := file.Info(); err == nil && info.Mode().IsRegular() {
				used += int(info.Size())
			}
		}
		if used > size {
			f.Close()
			return &os.PathError{Op: "write", Path: f.Name(), Err: syscall.ENOSPC}
		}
		return write(f, raw)
	}
}

// Whatever space is left, an invitation is redeemed only when the new secret can
// be saved. The backup must not use up what the save needs.
func TestEnrolReservesSpaceBeforeRedeeming(t *testing.T) {
	const full = "no space left on device"
	other := strings.ReplaceAll(enrolOldProfile, "profiles.p", "profiles.other")
	// What the reserve takes. The save, and the config from before beside it, fit
	// only once that is given back.
	reserve := func(config string) int {
		cfg, err := parseConfig("", []byte(config))
		if err != nil {
			t.Fatal(err)
		}
		raw, err := encodeConfig(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return len(config) + len(raw) + enrolProfileRoom
	}
	for name, tc := range map[string]struct {
		config string
		free   int
		want   string // in the refusal, or "" when the enrolment goes through
	}{
		"no space for the backup":     {enrolOldProfile, len(enrolOldProfile) - 1, "backed up; invitation was not redeemed"},
		"space for the backup only":   {enrolOldProfile, len(enrolOldProfile), "written; invitation was not redeemed"},
		"a byte short":                {enrolOldProfile, len(enrolOldProfile) + reserve(enrolOldProfile) - 1, "written; invitation was not redeemed"},
		"space for both":              {enrolOldProfile, len(enrolOldProfile) + reserve(enrolOldProfile), ""},
		"new profile, no space":       {other, 0, "written; invitation was not redeemed"},
		"new profile, a byte short":   {other, reserve(other) - 1, "written; invitation was not redeemed"},
		"new profile, space for that": {other, reserve(other), ""},
	} {
		t.Run(name, func(t *testing.T) {
			path, env := pinTestEnv(t, tc.config)
			hub, requests := enrolHub(t, http.StatusOK)
			fullDisk(t, path, len(tc.config)+tc.free)
			code, _, errs := pinRun(env, "enrol", "--hub", hub, "--token", "vn_enrol_tok", "--profile", "p")
			if left, err := os.ReadDir(filepath.Dir(path)); err != nil {
				t.Fatal(err)
			} else {
				for _, file := range left {
					if strings.Contains(file.Name(), "reserve") || tc.want != "" && strings.HasSuffix(file.Name(), ".bak") {
						t.Errorf("left behind: %s", file.Name())
					}
				}
			}
			if tc.want != "" {
				if code != 1 || requests.Load() != 0 || !strings.Contains(errs, tc.want) || !strings.Contains(errs, full) || strings.Contains(errs, "DO_NOT_PRINT") {
					t.Fatalf("exit %d, %d requests, stderr %q", code, requests.Load(), errs)
				}
				if string(pinRead(t, path)) != tc.config {
					t.Fatal("the config changed")
				}
				return
			}
			cfg, err := loadConfig(path)
			if code != 0 || err != nil || cfg.Profiles["p"].Secret != "vn_peer_DO_NOT_PRINT_1" {
				t.Fatalf("exit %d, stderr %q: %v", code, errs, err)
			}
		})
	}
}

// What an enrolment can need is all in its reserve, the config from before as well.
func TestEnrolReservesSpaceForConfigFromBefore(t *testing.T) {
	var all string
	for i := range 120 {
		all += savedProfile(fmt.Sprintf("n%d", i), fmt.Sprintf("n%d", i))
	}
	half := all[:strings.LastIndex(all, "[profiles.")]
	cfg, err := parseConfig("", []byte(all))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := encodeConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		free int
		code int
	}{"no room for it": {len(raw) + enrolProfileRoom, 1}, "room for both": {len(all) + len(raw) + enrolProfileRoom, 0}} {
		t.Run(name, func(t *testing.T) {
			path, env := pinTestEnv(t, all)
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if err := cliFixtureWriteFile(path, []byte(half), 0600); err != nil {
					t.Error(err)
				}
				fmt.Fprint(w, `{"peer_id":"peer_00000000000000000000000001","secret":"vn_peer_DO_NOT_PRINT_1","name":"x"}`)
			}))
			t.Cleanup(srv.Close)
			fullDisk(t, path, len(all)+tc.free)
			code, _, errs := pinRun(env, "enrol", "--hub", srv.URL, "--token", "vn_enrol_tok", "--profile", "p")
			if code != tc.code || int(requests.Load()) != 1-tc.code {
				t.Fatalf("exit %d, %d requests, stderr %q", code, requests.Load(), errs)
			}
		})
	}
}

// The reserve stays during the request. One that a killed enrolment left behind
// goes with the next.
func TestEnrolReserveLastsForTheRequest(t *testing.T) {
	path, env := pinTestEnv(t, enrolOldProfile)
	if err := cliFixtureWriteFile(path+".enrol-reserve-old", []byte("left behind"), 0600); err != nil {
		t.Fatal(err)
	}
	reserves := func() []string {
		files, err := filepath.Glob(path + ".enrol-reserve-*")
		if err != nil {
			t.Error(err)
		}
		return files
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer w.WriteHeader(http.StatusUnauthorized)
		files := reserves()
		if len(files) != 1 {
			t.Errorf("reserves: %v", files)
			return
		}
		if info, err := os.Stat(files[0]); err != nil || info.Size() < int64(len(enrolOldProfile)+enrolProfileRoom) {
			t.Errorf("too little is reserved: %v", err)
		}
		if err := platform.PrivateFile(files[0]); err != nil {
			t.Error(err)
		}
	}))
	t.Cleanup(srv.Close)
	if code, _, errs := pinRun(env, "enrol", "--hub", srv.URL, "--token", "vn_enrol_tok", "--profile", "p"); code != 2 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	if files := reserves(); len(files) != 0 {
		t.Fatalf("still there: %v", files)
	}
}

// Another program can save the config while the hub answers. Neither its edit nor
// the new secret can be had again.
func TestEnrolKeepsEditMadeDuringRequest(t *testing.T) {
	const added = enrolOldProfile + "[profiles.added]\nhub = \"http://hub\"\nsecret = \"vn_peer_DO_NOT_PRINT_added\"\n"
	for name, tc := range map[string]struct {
		edited string
		aside  bool // that version is kept as a file as well
	}{
		"another profile": {added, false},
		"same profile":    {strings.Replace(added, "PRINT_old", "PRINT_newer", 1), true},
		"damaged":         {"[profiles.p\n", true},
	} {
		t.Run(name, func(t *testing.T) {
			path, env := pinTestEnv(t, enrolOldProfile)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := cliFixtureWriteFile(path, []byte(tc.edited), 0600); err != nil {
					t.Error(err)
				}
				fmt.Fprint(w, `{"peer_id":"peer_00000000000000000000000001","secret":"vn_peer_DO_NOT_PRINT_1","name":"x"}`)
			}))
			t.Cleanup(srv.Close)
			code, out, errs := pinRun(env, "enrol", "--hub", srv.URL, "--token", "vn_enrol_tok", "--profile", "p")
			cfg, err := loadConfig(path)
			if code != 0 || err != nil || cfg.Profiles["p"].Secret != "vn_peer_DO_NOT_PRINT_1" || strings.Contains(out+errs, "DO_NOT_PRINT") {
				t.Fatalf("exit %d, output %q %q: %v", code, out, errs, err)
			}
			if name != "damaged" && cfg.Profiles["added"].Secret != "vn_peer_DO_NOT_PRINT_added" {
				t.Error("the edit is gone from the config")
			}
			aside, err := filepath.Glob(path + ".edited-*")
			if err != nil {
				t.Fatal(err)
			}
			if !tc.aside {
				if len(aside) != 0 {
					t.Errorf("kept aside: %v", aside)
				}
			} else if len(aside) != 1 || string(pinRead(t, aside[0])) != tc.edited || !strings.Contains(errs, filepath.Base(aside[0])) {
				t.Errorf("the edit is not kept: %v, stderr %q", aside, errs)
			}
		})
	}
}
