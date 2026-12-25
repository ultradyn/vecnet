package localruntime

import (
	"errors"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// ChangeUnitTemplate makes the running build generate a different unit, as a
// later release may, until the test ends.
func ChangeUnitTemplate(t *testing.T, change func(string) string) {
	t.Helper()
	before := makeUnit
	makeUnit = func(home, node, release string) []byte {
		text := string(before(home, node, release))
		if change(text) == text {
			t.Error("the test did not change the template")
		}
		return []byte(change(text))
	}
	t.Cleanup(func() { makeUnit = before })
}

// StageFewAssets makes releases small until the test ends. They hold the name of a directory of this test, so that
// no other test, in this process or another, stages the same release.
func StageFewAssets(t *testing.T) {
	t.Helper()
	before := connectorAssets
	connectorAssets = []assetTree{{fstest.MapFS{"src/codex/delivery-main.ts": {Data: []byte("entry")}, "package.json": {Data: []byte(t.TempDir())}}, "connectors/launcher/"}}
	t.Cleanup(func() { connectorAssets = before })
}

// Age makes everything below path look unchanged for two days.
func Age(t *testing.T, path string) {
	t.Helper()
	then := time.Now().Add(-48 * time.Hour)
	var paths []string
	e := filepath.WalkDir(path, func(p string, _ fs.DirEntry, e error) error {
		paths = append(paths, p)
		return e
	})
	for _, p := range paths {
		e = errors.Join(e, os.Chtimes(p, then, then))
	}
	if e != nil {
		t.Fatal(e)
	}
}

// TestSleepHelper is the program that tests start from a release.
func TestSleepHelper(t *testing.T) {
	if flag.Arg(0) == "sleep" {
		time.Sleep(time.Minute)
	}
}

// ReleaseNames lists the releases that are installed below home. Leftovers of a
// removal are an error, except on Windows, where a scanner can delay it.
func ReleaseNames(t *testing.T, home string) []string {
	t.Helper()
	entries, e := os.ReadDir(root(home))
	if e != nil {
		t.Fatal(e)
	}
	var names []string
	for _, d := range entries {
		if validHash(d.Name()) {
			names = append(names, d.Name())
		}
		if strings.HasPrefix(d.Name(), ".") && runtime.GOOS != "windows" {
			t.Errorf("left behind: %s", d.Name())
		}
	}
	return names
}
