package cli

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/XertroV/vecnet/internal/buildinfo"
)

// localDigestCLI is an executable file that the test runs as.
type localDigestCLI struct {
	t     *testing.T
	path  string
	reads int                       // how often processes read the file
	copy  func(io.Writer, *os.File) // replaces reading it, if set
}

func newLocalDigestCLI(t *testing.T, version string) *localDigestCLI {
	t.Helper()
	c := &localDigestCLI{t: t, path: filepath.Join(t.TempDir(), "vecnet")}
	c.write(c.path, "first build")
	build, software, digest, executable, read := buildinfo.Version, localVersion, localDigest.localDigestState, localDigestExecutable, localDigestCopy
	t.Cleanup(func() {
		buildinfo.Version, localVersion, localDigest.localDigestState, localDigestExecutable, localDigestCopy = build, software, digest, executable, read
	})
	buildinfo.Version = version
	localDigestExecutable = func() (string, error) { return c.path, nil }
	localDigestCopy = func(w io.Writer, r io.Reader) (int64, error) {
		c.reads++
		if c.copy != nil {
			c.copy(w, r.(*os.File))
		}
		return io.Copy(w, r)
	}
	c.start()
	return c
}

func (c *localDigestCLI) write(path, content string) {
	c.t.Helper()
	if err := cliFixtureWriteFile(path, []byte(content), 0700); err != nil {
		c.t.Fatal(err)
	}
}

// start makes what follows run as a new process, and forgets earlier reads.
func (c *localDigestCLI) start() {
	localVersion, localDigest.localDigestState, c.reads = "", localDigestState{}, 0
}

// use runs a command in a new process and returns the number of repairs that it
// started.
func (c *localDigestCLI) use(a *app) int {
	c.start()
	starts := 0
	a.localRepairStart = func(*exec.Cmd) error { starts++; return nil }
	a.localStartup([]string{"peers"})
	return starts
}

func (c *localDigestCLI) identity() localDigestEntry {
	c.t.Helper()
	f, err := os.Open(c.path)
	if err != nil {
		c.t.Fatal(err)
	}
	defer f.Close()
	identity, ok := localDigestIdentity(f)
	if !ok {
		c.t.Fatal("this file system does not identify files")
	}
	return identity
}

func (c *localDigestCLI) digest() string {
	c.t.Helper()
	raw, err := os.ReadFile(c.path)
	if err != nil {
		c.t.Fatal(err)
	}
	return hookDigest(raw)
}

// poison saves a digest for the present file that it does not have, to show who
// uses the cache.
func (c *localDigestCLI) poison(a *app) string {
	c.t.Helper()
	entry := c.identity()
	entry.Path, entry.SHA256 = c.path, strings.Repeat("a", 64)
	if err := a.writeLocalState(localDigestName, mustLocalJSON([]localDigestEntry{entry})); err != nil {
		c.t.Fatal(err)
	}
	return entry.SHA256
}

func localDigestFile(home string) string {
	return filepath.Join(filepath.Dir(localRegistryInventory(home)), localDigestName)
}

func localDigestSaveReport(t *testing.T, a *app, report localRepairReport) {
	t.Helper()
	if err := a.writeLocalState("repair-status.json", mustLocalJSON(report)); err != nil {
		t.Fatal(err)
	}
}

// Logical time lets the 200 ms startup budget stand still, and is years before
// the change times of the files, which are then not too fresh for the cache.
func TestLocalStartupReadsExecutableOnlyIfItMatters(t *testing.T) {
	const own, other, unknown = "own", "other", "unknown"
	for _, tc := range []struct {
		name      string
		installed string // version of the hooks, or empty
		report    string // whose the last report is, or empty
		age       time.Duration
		state     string // of a saved enrollment, or empty
		reads     int
		starts    int
	}{
		{name: "nothing managed"},
		{name: "nothing managed after a repair", report: own, age: time.Hour},
		{name: "nothing managed after a repair by another build", report: other, age: time.Hour},
		{name: "finished enrollment", report: own, age: time.Hour, state: "ready"},
		{name: "checked a minute ago", installed: "0.2.9", report: own, age: time.Minute},
		{name: "checked a minute ago by another build", installed: "0.2.9", report: other, age: time.Minute},
		{name: "never checked", installed: "0.2.9", starts: 1},
		{name: "check is due", installed: "0.2.9", report: own, age: time.Hour, reads: 1, starts: 1},
		{name: "check is due for another build", installed: "0.2.9", report: other, age: time.Hour, reads: 1},
		{name: "older hooks after an own attempt", installed: "0.2.8", report: own, age: time.Minute, reads: 1},
		{name: "older hooks after an attempt of another build", installed: "0.2.8", report: other, age: time.Minute, reads: 1},
		{name: "older hooks after an attempt without a digest", installed: "0.2.8", report: unknown, age: time.Minute},
		{name: "saved enrollment", report: own, age: time.Minute, state: "pending", reads: 1, starts: 1},
		{name: "saved enrollment beside another build", report: other, age: time.Minute, state: "pending", reads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, root, _ := localRegistryFixture(t)
				cli := newLocalDigestCLI(t, "0.2.9")
				if tc.installed != "" {
					localPolicyHook(t, a, root, tc.installed)
					if err := a.updateLocalProject(root, func(p *localProject) error {
						p.Artifacts[0].InstalledAt = time.Now().Add(-2 * time.Hour)
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				if tc.report != "" {
					digest := cli.digest()
					switch tc.report {
					case other:
						digest = strings.Repeat("b", 64)
					case unknown:
						digest = ""
					}
					localDigestSaveReport(t, a, localRepairReport{localSetupResult: localSetupResult{State: "ready"}, Version: "0.2.9", BinarySHA256: digest, AttemptedAt: time.Now().Add(-tc.age)})
				}
				if tc.state != "" {
					if err := a.saveLocalEnrollment(localEnrollment{IntentID: "id", Config: filepath.Join(root, "config.toml"), Profile: "p", Directory: root, ThreadID: bindT1, CodexHome: root, State: tc.state, UpdatedAt: time.Now()}); err != nil {
						t.Fatal(err)
					}
				}
				for _, reads := range []int{tc.reads, 0} { // the second process finds the digest
					time.Sleep(31 * time.Second) // past the marker that limits repairs
					if starts := cli.use(a); starts != tc.starts || cli.reads != reads {
						t.Fatalf("read the executable %d times and started %d repairs, want %d and %d", cli.reads, starts, reads, tc.starts)
					}
				}
			})
		})
	}
}

// The version of a development build contains its digest.
func TestLocalStartupOfDevelopmentBuildReadsExecutableOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, _, home := localRegistryFixture(t)
		cli := newLocalDigestCLI(t, "dev")
		var saved os.FileInfo
		for i, reads := range []int{1, 0, 0} {
			cli.use(a)
			if cli.reads != reads {
				t.Fatalf("process %d read the executable %d times, want %d", i, cli.reads, reads)
			}
			projects, err := a.localProjects()
			if err != nil || len(projects) != 1 || projects[0].ObservedVersion != "dev+"+cli.digest()[:16] {
				t.Fatalf("%#v %v", projects, err)
			}
			info, err := localRepairFileIdentity(localDigestFile(home))
			if err != nil {
				t.Fatal(err)
			}
			if saved != nil && !os.SameFile(saved, info) {
				t.Fatal("unchanged digest was saved again")
			}
			saved = info
		}
	})
}

func TestLocalDigestCacheMissesReplacedExecutable(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replace func(*localDigestCLI)
	}{
		{"new file", func(c *localDigestCLI) {
			next := c.path + ".next"
			c.write(next, "other build")
			if err := os.Rename(next, c.path); err != nil {
				c.t.Fatal(err)
			}
		}},
		{"written in place", func(c *localDigestCLI) {
			// The clock of the file system can stand still for some milliseconds.
			for before := c.identity().Changed; c.identity().Changed == before; {
				c.write(c.path, "other build")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, _, _ := localRegistryFixture(t)
				cli := newLocalDigestCLI(t, "dev")
				cli.use(a)
				before, first := cli.identity(), cli.digest()
				tc.replace(cli)
				modified := time.Unix(0, before.Modified)
				if err := os.Chtimes(cli.path, modified, modified); err != nil {
					t.Fatal(err)
				}
				if after := cli.identity(); after.Size != before.Size || after.Modified != before.Modified || cli.digest() == first {
					t.Fatalf("replacement is easy to see: %+v, before %+v", after, before)
				}
				cli.use(a)
				projects, err := a.localProjects()
				if err != nil || cli.reads != 1 || projects[0].ObservedVersion != "dev+"+cli.digest()[:16] {
					t.Fatalf("replaced executable was read %d times and recorded as %#v %v", cli.reads, projects, err)
				}
				if cli.use(a); cli.reads != 0 {
					t.Fatal("new digest was not saved")
				}
			})
		})
	}
}

func TestLocalDigestCacheKeepsSeveralExecutables(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, _, _ := localRegistryFixture(t)
		cli := newLocalDigestCLI(t, "dev")
		paths := []string{cli.path, cli.path + "-2"}
		cli.write(paths[1], "second copy")
		for round := range 3 {
			for _, path := range paths {
				cli.path = path
				cli.use(a)
				if want := map[int]int{0: 1}[round]; cli.reads != want {
					t.Fatalf("round %d read %s %d times, want %d", round, path, cli.reads, want)
				}
			}
		}
		for i := range 2 * localDigestLimit {
			cli.path = paths[0] + "-" + time.Duration(i).String()
			cli.write(cli.path, "another copy")
			cli.use(a)
		}
		if n := len(a.localDigests()); n != localDigestLimit {
			t.Fatalf("cache holds %d digests, want %d", n, localDigestLimit)
		}
		if cli.use(a); cli.reads != 0 {
			t.Fatal("the newest digest was dropped")
		}
	})
}

func TestUnusableLocalDigestCacheIsIgnored(t *testing.T) {
	entry := func(c *localDigestCLI, change func(*localDigestEntry)) []byte {
		e := c.identity()
		e.Path, e.SHA256 = c.path, strings.Repeat("a", 64)
		change(&e)
		return mustLocalJSON([]localDigestEntry{e})
	}
	for _, tc := range []struct {
		name string
		make func(*testing.T, *localDigestCLI, string)
	}{
		{"missing", func(*testing.T, *localDigestCLI, string) {}},
		{"not JSON", func(t *testing.T, _ *localDigestCLI, path string) { localDigestWrite(t, path, []byte("{"), 0600) }},
		{"other JSON", func(t *testing.T, _ *localDigestCLI, path string) {
			localDigestWrite(t, path, []byte(`{"path":7}`), 0600)
		}},
		{"null", func(t *testing.T, _ *localDigestCLI, path string) { localDigestWrite(t, path, []byte(`null`), 0600) }},
		{"no digest", func(t *testing.T, c *localDigestCLI, path string) {
			localDigestWrite(t, path, entry(c, func(e *localDigestEntry) { e.SHA256 = "" }), 0600)
		}},
		{"short digest", func(t *testing.T, c *localDigestCLI, path string) {
			localDigestWrite(t, path, entry(c, func(e *localDigestEntry) { e.SHA256 = "abc" }), 0600)
		}},
		{"other path", func(t *testing.T, c *localDigestCLI, path string) {
			localDigestWrite(t, path, entry(c, func(e *localDigestEntry) { e.Path += "-2" }), 0600)
		}},
		{"other size", func(t *testing.T, c *localDigestCLI, path string) {
			localDigestWrite(t, path, entry(c, func(e *localDigestEntry) { e.Size++ }), 0600)
		}},
		{"other modification time", func(t *testing.T, c *localDigestCLI, path string) {
			localDigestWrite(t, path, entry(c, func(e *localDigestEntry) { e.Modified++ }), 0600)
		}},
		{"other change time", func(t *testing.T, c *localDigestCLI, path string) {
			localDigestWrite(t, path, entry(c, func(e *localDigestEntry) { e.Changed++ }), 0600)
		}},
		{"other file", func(t *testing.T, c *localDigestCLI, path string) {
			localDigestWrite(t, path, entry(c, func(e *localDigestEntry) { e.File++ }), 0600)
		}},
		{"directory", func(t *testing.T, _ *localDigestCLI, path string) {
			if err := cliFixtureMkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
		}},
		{"readable by others", func(t *testing.T, c *localDigestCLI, path string) {
			if runtime.GOOS == "windows" {
				t.Skip("POSIX mode")
			}
			localDigestWrite(t, path, entry(c, func(*localDigestEntry) {}), 0644)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, _, home := localRegistryFixture(t)
				var errs strings.Builder
				a.stderr = &errs
				cli := newLocalDigestCLI(t, "dev")
				if _, err := a.observeLocalProject("v1", time.Now()); err != nil {
					t.Fatal(err)
				}
				tc.make(t, cli, localDigestFile(home))
				cli.use(a)
				projects, err := a.localProjects()
				if err != nil || cli.reads != 1 || projects[0].ObservedVersion != "dev+"+cli.digest()[:16] || errs.Len() != 0 {
					t.Fatalf("read the executable %d times, recorded %#v %v, warned %q", cli.reads, projects, err, errs.String())
				}
			})
		})
	}
}

func localDigestWrite(t *testing.T, path string, raw []byte, mode os.FileMode) {
	t.Helper()
	if err := cliFixtureWriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if mode != 0600 {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
}

// What an enrollment or a repair installs and records is the file itself.
func TestOnlyLocalStartupUsesSavedDigest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, _, home := localRegistryFixture(t)
		cli := newLocalDigestCLI(t, "dev")
		if _, err := a.observeLocalProject("v1", time.Now()); err != nil {
			t.Fatal(err)
		}
		saved := cli.poison(a)
		cli.use(a)
		projects, err := a.localProjects()
		if err != nil || projects[0].ObservedVersion != "dev+"+saved[:16] {
			t.Fatalf("startup did not use the saved digest: %#v %v", projects, err)
		}
		// The same process goes on to the command itself.
		if got := localSoftwareVersion(); got != "dev+"+cli.digest()[:16] || localBinarySHA256() != cli.digest() {
			t.Fatalf("command runs as %s with digest %s", got, localBinarySHA256())
		}
		cli.start()
		if err := a.cmdLocalRepair(nil); err != nil {
			t.Fatal(err)
		}
		if report := localPolicyReport(t, a); report.BinarySHA256 != cli.digest() || report.Version != "dev+"+cli.digest()[:16] {
			t.Fatalf("repair recorded a saved digest: %#v", report)
		}
		// Repair read the file, so what it found replaces the wrong digest.
		if entries := a.localDigests(); len(entries) != 1 || entries[0].SHA256 != cli.digest() {
			t.Fatalf("%#v", entries)
		}
		before, err := localRepairFileIdentity(localDigestFile(home))
		if err != nil {
			t.Fatal(err)
		}
		cli.start()
		if err := a.cmdLocalRepair(nil); err != nil || cli.reads != 1 {
			t.Fatalf("repair read the executable %d times: %v", cli.reads, err)
		}
		if after, err := localRepairFileIdentity(localDigestFile(home)); err != nil || !os.SameFile(before, after) {
			t.Fatalf("repair saved an unchanged digest again: %v", err)
		}
	})
}

// The report names the build that did the work, not one that replaced it meanwhile.
func TestLocalRepairRecordsDigestFromItsStart(t *testing.T) {
	a, _, _ := localRegistryFixture(t)
	cli := newLocalDigestCLI(t, "0.2.9")
	before := cli.digest()
	a.localLauncherTasks = func(context.Context) ([]string, error) { // in the middle of a repair
		cli.write(cli.path, "other build")
		return nil, nil
	}
	if err := a.cmdLocalRepair(nil); err != nil {
		t.Fatal(err)
	}
	if cli.digest() == before {
		t.Fatal("the executable was not replaced")
	}
	if report := localPolicyReport(t, a); report.BinarySHA256 != before {
		t.Fatalf("recorded %s, want %s", report.BinarySHA256, before)
	}
}

func TestUnknownDigestIsNotAnotherBuild(t *testing.T) {
	cli := newLocalDigestCLI(t, "0.2.9")
	own, other := cli.digest(), strings.Repeat("b", 64)
	check := func(digest string, want bool) {
		t.Helper()
		if got := localOtherBinary(digest); got != want {
			t.Fatalf("digest %q of another build: %t, want %t", digest, got, want)
		}
		if got := localRepairRefused(t.TempDir(), localRepairReport{Version: "0.2.9", BinarySHA256: digest}); got != want {
			t.Fatalf("digest %q refused: %t, want %t", digest, got, want)
		}
	}
	check(own, false)
	check(other, true)
	check("", false)
	cli.start()
	if err := os.Remove(cli.path); err != nil {
		t.Fatal(err)
	}
	check(own, false)
	check(other, false)
	check("", false)
}

// The digest is that of the opened file, whatever happens to its path, and the
// cache never holds it for another file.
func TestLocalDigestOfExecutableReplacedWhileItIsRead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replace func(*localDigestCLI)
	}{
		{"new file", func(c *localDigestCLI) {
			next := c.path + ".next"
			c.write(next, "other build")
			if err := os.Rename(next, c.path); err != nil {
				c.t.Skip("this system keeps an open file at its path:", err)
			}
		}},
		{"deleted", func(c *localDigestCLI) {
			if err := os.Remove(c.path); err != nil {
				c.t.Skip("this system keeps an open file at its path:", err)
			}
		}},
		{"written in place", func(c *localDigestCLI) {
			for before := c.identity().Changed; c.identity().Changed == before; {
				c.write(c.path, "other build")
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, _, _ := localRegistryFixture(t)
				cli := newLocalDigestCLI(t, "dev")
				before := cli.digest()
				cli.copy = func(w io.Writer, r *os.File) {
					if _, err := io.Copy(w, r); err != nil {
						t.Fatal(err)
					}
					tc.replace(cli)
				}
				cli.use(a)
				if got := localBinarySHA256(); got != before {
					t.Fatalf("digest %s is not that of the opened file %s", got, before)
				}
				if entries := a.localDigests(); len(entries) != 0 {
					t.Fatalf("saved a digest of a changing file: %+v", entries)
				}
			})
		})
	}
}

// Times on disk can be coarse, so a file that changed just now can change again
// and look the same.
func TestLocalDigestOfFreshExecutableIsNotSaved(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, _, _ := localRegistryFixture(t)
		cli := newLocalDigestCLI(t, "dev")
		time.Sleep(time.Until(time.Unix(0, cli.identity().Changed).Add(time.Second)))
		if cli.use(a); len(a.localDigests()) != 0 {
			t.Fatal("digest of a fresh file was saved")
		}
		time.Sleep(2 * time.Second)
		if cli.use(a); cli.reads != 1 || len(a.localDigests()) != 1 {
			t.Fatal("digest was not saved")
		}
	})
}

func TestLocalDigestEntryRoundTrip(t *testing.T) {
	cli := newLocalDigestCLI(t, "dev")
	want := cli.identity()
	if want.Size != int64(len("first build")) || want.File == 0 || time.Since(time.Unix(0, want.Modified)).Abs() > time.Hour || time.Since(time.Unix(0, want.Changed)).Abs() > time.Hour {
		t.Fatalf("%+v", want)
	}
	want.Path, want.SHA256 = cli.path, cli.digest()
	var got localDigestEntry
	if err := json.Unmarshal(mustLocalJSON(want), &got); err != nil || got != want {
		t.Fatalf("%+v, want %+v: %v", got, want, err)
	}
}

// Two builds can share size and times, so the number must be of the file.
func TestLocalDigestIdentityTellsFilesApart(t *testing.T) {
	cli := newLocalDigestCLI(t, "dev")
	first := cli.identity()
	cli.path += "-2"
	cli.write(cli.path, "first build")
	if second := cli.identity(); second.File == first.File {
		t.Fatalf("two files have the number %d", first.File)
	}
}
