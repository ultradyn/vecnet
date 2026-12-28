package platform

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestMkdirTempCreatesPrivateUniqueDirectories(t *testing.T) {
	parent := t.TempDir()
	seen := map[string]bool{}
	for range 2 {
		dir, err := MkdirTemp(parent, "release-*-suffix")
		if err != nil {
			t.Fatal(err)
		}
		if filepath.Dir(dir) != parent || !strings.HasPrefix(filepath.Base(dir), "release-") || !strings.HasSuffix(dir, "-suffix") || seen[dir] {
			t.Fatalf("unexpected temporary directory %q", dir)
		}
		seen[dir] = true
		if err := CheckPath(dir, true, true); err != nil {
			t.Fatal(err)
		}
		f, err := OpenFile(filepath.Join(dir, "state"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := MkdirTemp(parent, "missing/child"); err == nil {
		t.Fatal("directory separator in pattern accepted")
	}
}

// Tests of other packages replace these two. The product must have the real ones.
func TestFlushesReachTheDiskByDefault(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "file"))
	if err != nil {
		t.Fatal(err)
	}
	if err := SyncFile(f); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := SyncFile(f); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("SyncFile of a closed file = %v, so it does not flush", err)
	}
	if !ReplaceDurably {
		t.Fatal("Replace does not wait for the disk")
	}
}

func TestHomePrecedence(t *testing.T) {
	env := map[string]string{"HOME": "explicit", "USERPROFILE": "native"}
	get := func(k string) string { return env[k] }
	if Home(get) != "explicit" {
		t.Fatal("explicit HOME ignored")
	}
	delete(env, "HOME")
	want := ""
	if runtime.GOOS == "windows" {
		want = "native"
	}
	if Home(get) != want {
		t.Fatal("native fallback differs")
	}
	delete(env, "USERPROFILE")
	if Home(get) != "" {
		t.Fatal("missing environment used real user home")
	}
}

// A check runs right before the replacement on every system. Its error keeps the
// file, and ErrChanging has it asked again within the limit.
func TestReplaceIfAsksCheck(t *testing.T) {
	edited := errors.New("edited")
	for name, tc := range map[string]struct {
		limit   time.Duration
		answers []error // of the check, the last one from then on
		want    error
	}{
		"unchanged":             {time.Second, []error{nil}, nil},
		"edited":                {time.Second, []error{edited}, edited},
		"changing, then not":    {time.Second, []error{ErrChanging, ErrChanging, nil}, nil},
		"changing, then edited": {time.Second, []error{ErrChanging, edited}, edited},
		"keeps changing":        {5 * time.Millisecond, []error{ErrChanging}, ErrChanging},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			next, target := filepath.Join(dir, "next"), filepath.Join(dir, "target")
			for _, path := range []string{next, target} {
				if err := os.WriteFile(path, []byte(filepath.Base(path)), 0600); err != nil {
					t.Fatal(err)
				}
			}
			asked := 0
			err := ReplaceIf(next, target, tc.limit, func() error {
				asked++
				return tc.answers[min(asked, len(tc.answers))-1]
			})
			if !errors.Is(err, tc.want) || asked < len(tc.answers) {
				t.Fatalf("asked %d times: %v, want %v", asked, err, tc.want)
			}
			want := "target"
			if tc.want == nil {
				want = "next"
			}
			if got, err := os.ReadFile(target); err != nil || string(got) != want {
				t.Fatalf("the file holds %q, want %q: %v", got, want, err)
			}
		})
	}
}

// The check of an enrolment writes the file anew each time, which can take longer
// than the pauses. The limit is for all of it.
func TestReplaceIfLimitCountsTheCheck(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("whileBusy counts its waits only")
	}
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		err := ReplaceIf(filepath.Join(dir, "next"), filepath.Join(dir, "target"), 100*time.Millisecond, func() error {
			time.Sleep(40 * time.Millisecond)
			return ErrChanging
		})
		if took := time.Since(start); !errors.Is(err, ErrChanging) || took < 100*time.Millisecond || took > 150*time.Millisecond {
			t.Fatalf("gave up after %v: %v", took, err)
		}
		// One slow answer is no file that keeps changing.
		if err := os.WriteFile(filepath.Join(dir, "next"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		asked := 0
		if err := ReplaceIf(filepath.Join(dir, "next"), filepath.Join(dir, "target"), 100*time.Millisecond, func() error {
			if asked++; asked > 1 {
				return nil
			}
			time.Sleep(200 * time.Millisecond)
			return ErrChanging
		}); err != nil {
			t.Fatalf("asked %d times: %v", asked, err)
		}
	})
}
