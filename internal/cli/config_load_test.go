package cli

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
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
