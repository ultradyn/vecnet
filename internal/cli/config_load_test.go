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
	"testing"
	"time"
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
	remember := func(id string) error { return ch.rememberMessages(map[string]string{id: "thr_" + id}) }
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
	// The config could be written a moment before, so only the backup is refused.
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
