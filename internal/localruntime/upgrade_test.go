//go:build !windows

package localruntime_test

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/localruntime"
)

// upgradeFixture is fixture with a small release, for tests of several upgrades.
func upgradeFixture(t *testing.T) (localruntime.Options, *host) {
	t.Helper()
	localruntime.StageFewAssets(t)
	return fixture(t)
}

func slowerStop(unit string) string {
	return strings.Replace(unit, "TimeoutStopSec=45", "TimeoutStopSec=60", 1)
}

func TestUpgradeAcrossUnitTemplateChange(t *testing.T) {
	o, h := upgradeFixture(t)
	old := ensure(t, o)
	localruntime.ChangeUnitTemplate(t, slowerStop)
	if r, e := localruntime.Read(o.Home); e != nil || r.Version != "v1" {
		t.Fatalf("installation of an earlier template is unreadable: %+v %v", r, e)
	}
	o.Version = "v2"
	h.restartErr = true
	if _, e := localruntime.Ensure(context.Background(), o); e == nil || !strings.Contains(e.Error(), "restart") {
		t.Fatalf("upgrade stopped before activation: %v", e)
	}
	h.restartErr = false
	r := ensure(t, o)
	if !r.Changed || r.Release == old.Release || !strings.Contains(string(read(t, r.Unit)), "TimeoutStopSec=60") {
		t.Fatalf("upgrade kept the earlier unit: %+v", r)
	}
	if ensure(t, o).Changed {
		t.Fatal("repeat changed the installation")
	}
	// The recorded hash, not the template, decides what counts as an edit.
	write(t, r.Unit, slowerStop(string(read(t, r.Unit)))+"Environment=EDITED=1\n")
	if _, e := localruntime.Read(o.Home); e == nil {
		t.Fatal("edited unit reported current")
	}
	if _, e := localruntime.Ensure(context.Background(), o); e == nil || !strings.Contains(e.Error(), r.Unit) {
		t.Fatalf("refusal does not name the edited unit: %v", e)
	}
}

func TestStandaloneUnitIsAdoptedAfterTemplateChange(t *testing.T) {
	o, _ := upgradeFixture(t)
	localruntime.ChangeUnitTemplate(t, slowerStop)
	unit := filepath.Join(o.Home, ".config/systemd/user/vecnet-codex-delivery.service")
	write(t, unit, standaloneUnit(o.Home))
	if r := ensure(t, o); !r.Changed || !strings.Contains(string(read(t, unit)), "TimeoutStopSec=60") {
		t.Fatalf("standalone installation was not adopted: %+v", r)
	}
}

func TestManifestWithMalformedUnitHashIsRefused(t *testing.T) {
	for _, hash := range []string{"", "abc", strings.Repeat("z", 64), strings.Repeat("a", 66)} {
		o, _ := upgradeFixture(t)
		r := ensure(t, o)
		manifest := filepath.Join(filepath.Dir(r.Release), "manifest.json")
		text := string(read(t, manifest))
		i := strings.Index(text, `"unit_sha256": "`) + len(`"unit_sha256": "`)
		if e := os.WriteFile(manifest, []byte(text[:i]+hash+text[i+64:]), 0600); e != nil {
			t.Fatal(e)
		}
		if _, e := localruntime.Ensure(context.Background(), o); e == nil || !strings.Contains(e.Error(), "manifest") {
			t.Fatalf("unit hash %q accepted: %v", hash, e)
		}
	}
}

// A refusal says which file to look at and what to run next.
func TestUnitThatSystemdDoesNotLoadIsNamed(t *testing.T) {
	const elsewhere = "/run/user/1/systemd/user/vecnet-codex-delivery.service"
	for _, tc := range []struct{ load, fragment, next string }{
		{"masked", "", "systemctl --user unmask"},
		{"masked", elsewhere, "systemctl --user daemon-reload"},
		{"bad-setting", "", "systemctl --user daemon-reload"},
	} {
		o, h := fixture(t)
		h.load, h.fragment = tc.load, tc.fragment
		unit := cmp.Or(tc.fragment, filepath.Join(o.Home, ".config/systemd/user/vecnet-codex-delivery.service"))
		_, e := localruntime.Ensure(context.Background(), o)
		if e == nil {
			t.Fatalf("%s unit accepted", tc.load)
		}
		for _, want := range []string{unit, tc.next, "`vecnet repair`"} {
			if !strings.Contains(e.Error(), want) {
				t.Errorf("%s unit, error without %q: %v", tc.load, want, e)
			}
		}
	}
}

// One upgrade fails after it wrote its unit, and the next one stops before that.
// The unit on disk then belongs to neither manifest, but is still vecnet's own.
func TestUpgradeRecoversAfterTwoInterruptions(t *testing.T) {
	for _, stopped := range []string{"before pending.json", "after pending.json"} {
		t.Run(stopped, func(t *testing.T) {
			o, h := upgradeFixture(t)
			root := filepath.Join(o.Home, ".local/share/vecnet-codex")
			unit := ensure(t, o).Unit
			next := func(version string) localruntime.Options {
				o := o
				o.Version = version
				return o
			}
			h.restartErr = true
			if _, e := localruntime.Ensure(context.Background(), next("v2")); e == nil {
				t.Fatal("failed restart accepted")
			}
			h.restartErr = false
			left := read(t, unit)

			var restore func() error
			if stopped == "before pending.json" {
				backups := filepath.Join(root, "unit-backups")
				if e := os.Rename(backups, backups+".aside"); e != nil {
					t.Fatal(e)
				}
				write(t, backups, "in the way")
				restore = func() error { return os.Rename(backups+".aside", backups) }
			} else {
				if os.Geteuid() == 0 {
					t.Skip("root writes into a read-only directory")
				}
				if e := os.Chmod(filepath.Dir(unit), 0500); e != nil {
					t.Fatal(e)
				}
				restore = func() error { return os.Chmod(filepath.Dir(unit), 0700) }
			}
			if _, e := localruntime.Ensure(context.Background(), next("v3")); e == nil {
				t.Fatal("upgrade was not interrupted")
			}
			if stopped == "before pending.json" {
				if e := os.Remove(filepath.Join(root, "unit-backups")); e != nil {
					t.Fatal(e)
				}
			}
			if e := restore(); e != nil {
				t.Fatal(e)
			}
			if string(read(t, unit)) != string(left) {
				t.Fatal("interrupted upgrade replaced the unit")
			}

			for _, version := range []string{"v1", "v2", "v3", "v4"} {
				if _, e := localruntime.Preview(context.Background(), next(version)); e != nil {
					t.Errorf("%s: %v", version, e)
				}
			}
			edited := string(left) + "Environment=EDITED=1\n"
			write(t, unit, edited)
			// A backup counts by what is in it, not by its name.
			planted := filepath.Join(root, "unit-backups", fmt.Sprintf("%x.service", sha256.Sum256([]byte(edited))))
			for _, content := range []string{"", string(left)} {
				if content != "" {
					write(t, planted, content)
				}
				if _, e := localruntime.Ensure(context.Background(), next("v3")); e == nil || !strings.Contains(e.Error(), unit) {
					t.Errorf("edited unit, backup %q: %v", content, e)
				}
			}
			write(t, unit, string(left))
			if r := ensure(t, next("v4")); !r.Changed || r.Version != "v4" {
				t.Fatalf("not recovered: %+v", r)
			}
			// With nothing unfinished, another unit is somebody's choice, even an old one of ours.
			write(t, unit, string(left))
			if _, e := localruntime.Ensure(context.Background(), next("v4")); e == nil {
				t.Error("a unit put back by hand was replaced")
			}
		})
	}
}

func sameNames(got []string, want ...string) bool {
	for i, path := range want {
		want[i] = filepath.Base(path)
	}
	slices.Sort(got)
	slices.Sort(want)
	return slices.Equal(got, want)
}

func TestUpgradesKeepTwoReleases(t *testing.T) {
	o, _ := upgradeFixture(t)
	root := filepath.Join(o.Home, ".local/share/vecnet-codex")
	install := func(version string) string {
		o := o
		o.Version = version
		release := ensure(t, o).Release
		if _, e := localruntime.Read(o.Home); e != nil {
			t.Fatal(e)
		}
		localruntime.Age(t, root)
		return release
	}
	v1, v2 := install("v1"), install("v2")
	if names := localruntime.ReleaseNames(t, o.Home); !sameNames(names, v1, v2) {
		t.Fatalf("after one upgrade: %v", names)
	}
	v3 := install("v3")
	if names := localruntime.ReleaseNames(t, o.Home); !sameNames(names, v2, v3) {
		t.Fatalf("after two upgrades: %v", names)
	}
	// A repair of the same release does not know what came before it.
	if e := os.WriteFile(filepath.Join(v3, "vecnet"), []byte("damaged"), 0700); e != nil {
		t.Fatal(e)
	}
	repaired := o
	repaired.Version = "v3"
	ensure(t, repaired)
	if names := localruntime.ReleaseNames(t, o.Home); !sameNames(names, v2, v3) {
		t.Fatalf("after a repair: %v", names)
	}
	// The backup counts from the repair, not from the time the release was made.
	backups, e := os.ReadDir(filepath.Join(root, "repair-backups"))
	if e != nil || len(backups) != 1 {
		t.Fatalf("backups %v %v", backups, e)
	}
	if st, e := backups[0].Info(); e != nil || time.Since(st.ModTime()) > time.Hour {
		t.Errorf("backup dated %v: %v", st.ModTime(), e)
	}
	localruntime.Age(t, root)
	// Going back to a removed release installs it again.
	install("v1")
	if names := localruntime.ReleaseNames(t, o.Home); !sameNames(names, v1, v3) {
		t.Fatalf("after going back: %v", names)
	}
}

func TestReleasesOfRunningProcessesAreKept(t *testing.T) {
	o, _ := upgradeFixture(t)
	small := read(t, o.Binary)
	binary := func(content []byte) {
		if e := os.WriteFile(o.Binary, content, 0700); e != nil {
			t.Fatal(e)
		}
	}
	install := func(version string) string {
		o := o
		o.Version = version
		release := ensure(t, o).Release
		localruntime.Age(t, filepath.Dir(release))
		return release
	}
	// The CLI of the first release is this test, so that it can be started.
	binary(read(t, os.Args[0]))
	v1 := install("v1")
	binary(small)
	v2 := install("v2")
	started := exec.Command(filepath.Join(v1, "vecnet"), "-test.run=^TestSleepHelper$", "sleep")
	started.Args[0] = "vecnet"
	// Like Node, this one names the release on its command line only.
	named := exec.Command(os.Args[0], "-test.run=^TestSleepHelper$", "sleep", v2)
	for _, c := range []*exec.Cmd{started, named} {
		if e := c.Start(); e != nil {
			t.Fatal(e)
		}
	}
	stop := sync.OnceFunc(func() {
		for _, c := range []*exec.Cmd{started, named} {
			_ = c.Process.Kill()
			_ = c.Wait()
		}
	})
	defer stop()
	v3, v4 := install("v3"), install("v4")
	if names := localruntime.ReleaseNames(t, o.Home); !sameNames(names, v1, v2, v3, v4) {
		t.Fatalf("while two old releases are in use: %v", names)
	}
	stop()
	v5 := install("v5")
	if names := localruntime.ReleaseNames(t, o.Home); !sameNames(names, v4, v5) {
		t.Fatalf("after their processes ended: %v", names)
	}
}
