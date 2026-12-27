package cli

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// npm makes its directories and the program group-writable under umask 002. The
// same tests must pass from there, so they run once more in such a copy.
func TestLauncherUpgradesFromAGroupWritablePackage(t *testing.T) {
	const child = "VECNET_TEST_GROUP_WRITABLE"
	if os.Getenv(child) != "" {
		t.Skip("this is the copy")
	}
	base, err := os.MkdirTemp(launcherTestTempBase(), "vecnet-launcher-npm-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	dir := filepath.Join(base, "node_modules", "vecnet", "native")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	program := filepath.Join(dir, "vecnet.test")
	source, err := os.Open("/proc/self/exe")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	target, err := os.OpenFile(program, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o700)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = io.Copy(target, source); err != nil {
		t.Fatal(err)
	}
	if err = target.Close(); err != nil {
		t.Fatal(err)
	}
	// Somebody who may write there has changed a file and the list that names it.
	files, _, err := launcherAssets("embedded")
	if err != nil {
		t.Fatal(err)
	}
	var info struct {
		Launcher struct {
			Entry  string            `json:"entry"`
			Assets map[string]string `json:"assets"`
		} `json:"launcher"`
	}
	info.Launcher.Entry, info.Launcher.Assets = "connectors/launcher/src/main.ts", map[string]string{}
	files[info.Launcher.Entry] = []byte("// planted\n")
	for name, raw := range files {
		info.Launcher.Assets[name] = launcherHash(raw)
		path := filepath.Join(filepath.Dir(dir), filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(dir), "BUILD_INFO.json"), launcherManagedJSON(info), 0o600); err != nil {
		t.Fatal(err)
	}
	for path := program; path != base; path = filepath.Dir(path) {
		launcherTestChmod(t, path, 0o775)
	}
	tests := []string{"TestLauncherInstallTakesTheFilesOfTheRunningProgram", "TestLauncherManagedRepairPreservesServiceIntent", "TestLauncherManagedInstallationRecordsDefaultCLISelection"}
	cmd := exec.CommandContext(t.Context(), program, "-test.v", "-test.run", "^("+strings.Join(tests, "|")+")$")
	cmd.Env = append(os.Environ(), child+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, name := range tests {
		if !strings.Contains(string(out), "--- PASS: "+name+" ") {
			t.Errorf("%s did not run:\n%s", name, out)
		}
	}
}

// The package or the checkout around the program can hold other files than those
// that it was built with. Only an explicit choice takes those.
func TestLauncherInstallTakesTheFilesOfTheRunningProgram(t *testing.T) {
	f, _, _ := launcherInstalledFixture(t)
	if code, _, errs := f.run(t, "install", "--write"); code != 0 {
		t.Fatal(errs)
	}
	files, _, err := launcherAssets("embedded")
	if err != nil {
		t.Fatal(err)
	}
	meta := launcherTestMeta(t, f)
	if meta.Source != "embedded" || !meta.SourceDefault || !bytes.Equal(launcherTestRead(t, meta.Runtime.Entry), files["connectors/launcher/src/main.ts"]) {
		t.Fatalf("installed files from %s", meta.Source)
	}
}

func launcherTestMeta(t *testing.T, f launcherFixture) launcherManaged {
	t.Helper()
	var meta launcherManaged
	if err := json.Unmarshal(launcherTestRead(t, filepath.Join(filepath.Dir(f.paths.Manifest), "managed.json")), &meta); err != nil {
		t.Fatal(err)
	}
	return meta
}

// The next npm update replaces the program in its package directory, and the unit
// must not run that one before the launcher itself was upgraded.
func TestLauncherInstallRunsAPrivateCopyOfTheDefaultCLI(t *testing.T) {
	f, args, _ := launcherInstalledFixture(t)
	args = args[:len(args)-2] // without --vecnet-bin
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if executable, err = filepath.EvalSymlinks(executable); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(f.paths.Data, "bin", launcherHash(launcherTestRead(t, executable)), "vecnet")
	code, out, errs := f.run(t, args...)
	if code != 0 || !strings.Contains(out, want) {
		t.Fatalf("preview %d %s\n%s", code, errs, out)
	}
	if _, err := os.Stat(filepath.Join(f.paths.Data, "bin")); !os.IsNotExist(err) {
		t.Fatalf("the preview wrote a copy: %v", err)
	}
	if code, _, errs := f.run(t, append(args, "--write")...); code != 0 {
		t.Fatal(errs)
	}
	meta := launcherTestMeta(t, f)
	if meta.Runtime.VecnetBin != want || meta.PublicBin != executable || !meta.PublicBinDefault {
		t.Fatalf("recorded %+v", meta)
	}
	if !strings.Contains(string(launcherTestRead(t, f.paths.Unit)), "VECNET_BIN="+want) {
		t.Fatal("the unit does not name the private copy")
	}
	if !bytes.Equal(launcherTestRead(t, want), launcherTestRead(t, executable)) {
		t.Fatal("the private copy differs from the running program")
	}
	for path, mode := range map[string]os.FileMode{want: 0o500, filepath.Dir(want): 0o700} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != mode {
			t.Fatalf("%s: %v %v", path, info, err)
		}
	}
}

// An explicit choice is used as it is, so it must be safe as it is.
func TestLauncherInstallRefusesAGroupWritableExplicitCLI(t *testing.T) {
	for _, selector := range []string{"--vecnet-bin", "VECNET_BIN"} {
		t.Run(selector, func(t *testing.T) {
			f, args, _ := launcherInstalledFixture(t)
			args = args[:len(args)-2]
			dir := filepath.Join(t.TempDir(), "own bin")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			own := filepath.Join(dir, "vecnet")
			if err := os.WriteFile(own, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			launcherTestChmod(t, dir, 0o775)
			if selector == "VECNET_BIN" {
				f.env["VECNET_BIN"] = own
			} else {
				args = append(args, selector, own)
			}
			unit := launcherTestRead(t, f.paths.Unit)
			code, _, errs := f.run(t, append(args, "--write")...)
			if code == 0 || !strings.Contains(errs, "chmod go-w '"+dir+"'") {
				t.Fatalf("%d %s", code, errs)
			}
			if !bytes.Equal(unit, launcherTestRead(t, f.paths.Unit)) {
				t.Fatal("the refused installation replaced the unit")
			}
		})
	}
}

// launcherTestGroups answers the question for the user's groups in a test.
func launcherTestGroups(t *testing.T, passwd, group string) {
	t.Helper()
	dir := t.TempDir()
	previous := launcherAccountFiles
	launcherAccountFiles = [2]string{filepath.Join(dir, "passwd"), filepath.Join(dir, "group")}
	t.Cleanup(func() { launcherAccountFiles = previous })
	for i, raw := range []string{passwd, group} {
		if err := os.WriteFile(launcherAccountFiles[i], []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLauncherPrivateGroup(t *testing.T) {
	const me = "root:x:0:0::/root:/bin/sh\nada:x:1000:1000::/home/ada:/bin/sh\n"
	for name, tc := range map[string]struct {
		passwd, group string
		gid           int
		want          bool
	}{
		"own":                      {me, "root:x:0:\nada:x:1000:\n", 1000, true},
		"own, listed":              {me, "ada:x:1000:ada\n", 1000, true},
		"another member":           {me, "ada:x:1000:ada,bob\n", 1000, false},
		"another user's primary":   {me + "bob:x:1001:1000::/home/bob:/bin/sh\n", "ada:x:1000:\n", 1000, false},
		"another name":             {me, "users:x:1000:\n", 1000, false},
		"a second name of the gid": {me, "ada:x:1000:\nstaff:x:1000:bob\n", 1000, false},
		"not the primary group":    {me, "ada:x:1000:\ndev:x:1002:ada\n", 1002, false},
		"group not listed":         {me, "root:x:0:\n", 1000, false},
		"user not listed":          {"root:x:0:0::/root:/bin/sh\n", "ada:x:1000:\n", 1000, false},
		"damaged":                  {"ada:x:1000\n", "ada:x:1000:\n", 1000, false},
	} {
		t.Run(name, func(t *testing.T) {
			launcherTestGroups(t, tc.passwd, tc.group)
			if got := launcherPrivateGroup(1000, tc.gid); got != tc.want {
				t.Fatal(got)
			}
		})
	}
	previous := launcherAccountFiles
	launcherAccountFiles = [2]string{filepath.Join(t.TempDir(), "none"), "/etc/group"}
	t.Cleanup(func() { launcherAccountFiles = previous })
	if launcherPrivateGroup(1000, 1000) {
		t.Fatal("accepted a group that nothing lists")
	}
}

// With an access list the group bits stand for everyone whom the list names.
func TestLauncherPrivateDirRefusesAnAccessList(t *testing.T) {
	dir := t.TempDir()
	launcherTestChmod(t, dir, 0o775)
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	me, group := os.Geteuid(), int(info.Sys().(*syscall.Stat_t).Gid)
	launcherTestGroups(t, fmt.Sprintf("ada:x:%d:%d::/home/ada:/bin/sh\n", me, group), fmt.Sprintf("ada:x:%d:\n", group))
	if !launcherPrivateDir(dir, info) {
		t.Fatal("refused a directory of the user's own group")
	}
	list := binary.LittleEndian.AppendUint32(nil, 2) // the version
	for _, entry := range [][3]uint32{{1, 7, ^uint32(0)}, {2, 7, 12345}, {4, 7, ^uint32(0)}, {16, 7, ^uint32(0)}, {32, 5, ^uint32(0)}} {
		list = binary.LittleEndian.AppendUint16(list, uint16(entry[0])) // owner, a user, group, mask, others
		list = binary.LittleEndian.AppendUint16(list, uint16(entry[1]))
		list = binary.LittleEndian.AppendUint32(list, entry[2])
	}
	if err := unix.Lsetxattr(dir, "system.posix_acl_access", list, 0); errors.Is(err, unix.ENOTSUP) {
		t.Skip("this file system has no access lists")
	} else if errors.Is(err, unix.EINVAL) {
		t.Skip("this user namespace, for example a rootless container, has no user 12345 to put into an access list")
	} else if err != nil {
		t.Fatal(err)
	}
	if info, err = os.Lstat(dir); err != nil || info.Mode().Perm() != 0o775 {
		t.Fatalf("%v %v", info, err)
	}
	if launcherPrivateDir(dir, info) {
		t.Fatal("accepted a directory that another user may write to")
	}
}

// A version manager makes the directories of Node group-writable under umask 002.
// That is safe only while nobody else is in the group.
func TestLauncherNodeInAGroupWritableDirectory(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(map[bool]string{false: "own group", true: "shared group"}[shared], func(t *testing.T) {
			f, a, project, art, _ := launcherRepairFixture(t, false)
			meta := launcherTestMeta(t, f)
			meta.PublicBinDefault = true
			raw := launcherManagedJSON(meta)
			if err := os.WriteFile(art.Path, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			art.Hash = launcherHash(raw)
			args := []string{"install", "--write"}
			node := meta.Node
			dir := filepath.Dir(node)
			info, err := os.Stat(dir)
			if err != nil {
				t.Fatal(err)
			}
			uid, gid := os.Geteuid(), int(info.Sys().(*syscall.Stat_t).Gid)
			members := ""
			if shared {
				members = "bob"
			}
			launcherTestGroups(t, fmt.Sprintf("ada:x:%d:%d::/home/ada:/bin/sh\n", uid, gid), fmt.Sprintf("ada:x:%d:%s\n", gid, members))
			// The other programs of the fixture are not Node, so they move away.
			own := t.TempDir()
			launcherTestChmod(t, own, 0o755)
			for _, name := range []string{"systemctl", "vecnet"} {
				raw := launcherTestRead(t, filepath.Join(dir, name))
				if err := os.WriteFile(filepath.Join(own, name), raw, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			f.env["PATH"] = own
			launcherTestChmod(t, dir, 0o775)
			_, err = a.repairLauncherArtifact(project, art)
			code, _, errs := f.run(t, append(args, "--node", node)...)
			if !shared {
				if err != nil || code != 0 {
					t.Fatalf("repair: %v\ninstall: %d %s", err, code, errs)
				}
				return
			}
			want := "chmod go-w '" + dir + "'"
			if err == nil || !strings.Contains(err.Error(), want) || code == 0 || !strings.Contains(errs, want) {
				t.Fatalf("repair: %v\ninstall: %d %s", err, code, errs)
			}
		})
	}
}

// Every upgrade adds a copy of about 20 MB. The one in use and the one before it
// stay, and so does what another launcher or a running process still needs.
func TestLauncherUpgradeRemovesOldPrivateCopies(t *testing.T) {
	f, a, project, art, _ := launcherRepairFixture(t, false)
	bin := filepath.Join(f.paths.Data, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	digest := func(c string) string { return strings.Repeat(c, 64) }
	add := func(name string, age time.Duration) string {
		t.Helper()
		dir := filepath.Join(bin, name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "vecnet"), []byte(name), 0o500); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-age)
		if err := os.Chtimes(dir, at, at); err != nil {
			t.Fatal(err)
		}
		return filepath.Join(dir, "vecnet")
	}
	add(digest("1"), 96*time.Hour)
	add(digest("2"), 72*time.Hour)
	running := add(digest("3"), 90*time.Hour)
	other := add(digest("4"), 90*time.Hour)
	add(digest("5"), 48*time.Hour) // the one before
	add(digest("6"), 90*time.Hour) // an unfinished repair of another profile
	add(launcherCopyTemp+"killed", 72*time.Hour)
	add(launcherCopyTemp+"working", time.Minute)
	add("notes", 96*time.Hour)
	unit := filepath.Join(filepath.Dir(f.paths.Unit), "vecnet-launcher-p-0123456789abcdef.service")
	if err := os.WriteFile(unit, []byte("Environment=\"VECNET_BIN="+other+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pending := filepath.Join(filepath.Dir(filepath.Dir(art.Path)), "p-0123456789abcdef", "repair-pending.json")
	if err := os.Mkdir(filepath.Dir(pending), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pending, launcherManagedJSON(launcherRepairIntent{NewUnit: []byte(filepath.Join(bin, digest("6"), "vecnet"))}), 0o600); err != nil {
		t.Fatal(err)
	}
	// It waits for input that never comes.
	child := exec.Command("/bin/sh", "-c", "read line", filepath.Join(f.paths.Data, "snapshots", digest("7"), "connectors/launcher/src/main.ts"), "run")
	child.Env = []string{"VECNET_BIN=" + running}
	if _, err := child.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })

	if _, err := a.repairLauncherArtifact(project, art); err != nil {
		t.Fatal(err)
	}
	current := filepath.Base(filepath.Dir(launcherTestMeta(t, f).Runtime.VecnetBin))
	entries, err := os.ReadDir(bin)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, entry := range entries {
		got = append(got, entry.Name())
	}
	want := []string{current, digest("3"), digest("4"), digest("5"), digest("6"), launcherCopyTemp + "working", "notes"}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("left\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A failed release leaves a newer copy than the one that ran before.
func TestLauncherUpgradeKeepsTheCopyThatRanBefore(t *testing.T) {
	f, a, project, art, state := launcherUpgradeFixture(t, true)
	bin := filepath.Join(f.paths.Data, "bin")
	upgrade := func(version string, fails bool) string {
		t.Helper()
		program := []byte("the program of " + version)
		launcherTestBinary(t, program)
		localVersion = version
		failure := filepath.Join(state, "fail-restart")
		if fails {
			if err := os.WriteFile(failure, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			defer os.Remove(failure)
		}
		done, err := a.repairLauncherArtifact(project, art)
		if (err != nil) != fails {
			t.Fatalf("%s: %v", version, err)
		}
		if err == nil {
			art = done
		}
		return launcherHash(program)
	}
	before := upgrade("0.3.0", false)
	old := time.Now().Add(-30 * 24 * time.Hour)
	if err := os.Chtimes(filepath.Join(bin, before), old, old); err != nil {
		t.Fatal(err)
	}
	upgrade("0.3.1", true)
	current := upgrade("0.3.2", false)
	for name, digest := range map[string]string{"0.3.0, which ran before": before, "0.3.2, which runs": current} {
		if _, err := os.Stat(filepath.Join(bin, digest, "vecnet")); err != nil {
			t.Errorf("the copy of %s: %v", name, err)
		}
	}
}

// Nothing restarts the launcher after such an installation, so it is said.
func TestLauncherInstallNamesARunningLauncher(t *testing.T) {
	const hint = "is still running what it was started with"
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, state string)
		args    []string
		want    bool
	}{
		{"running", nil, nil, true},
		{"restarted", nil, []string{"--start"}, false},
		{"stopped", func(t *testing.T, state string) {
			if err := os.WriteFile(filepath.Join(state, "active"), []byte("inactive"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, nil, false},
		{"unknown", func(t *testing.T, state string) {
			if err := os.WriteFile(filepath.Join(state, "uncertain"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, _, _, state := launcherUpgradeFixture(t, true)
			t.Chdir(t.TempDir())
			if tc.prepare != nil {
				tc.prepare(t, state)
			}
			code, out, errs := f.run(t, append([]string{"install", "--write"}, tc.args...)...)
			if code != 0 || !json.Valid([]byte(out)) {
				t.Fatalf("exit %d %s", code, errs)
			}
			if got := strings.Contains(errs, hint) && strings.Contains(errs, "vecnet --net 'launcher/test' launcher install --write --start --node "); got != tc.want {
				t.Fatalf("said %t, want %t: %s", got, tc.want, errs)
			}
			if restarted := strings.Contains(launcherTestCommands(t, state), "--user restart "); restarted != (len(tc.args) > 0) {
				t.Fatalf("restarted: %t", restarted)
			}
		})
	}
}

// launcherTestProcess starts a process that looks like the launcher which a repair
// by the running version starts, and returns its id. It waits for input.
func launcherTestProcess(t *testing.T, f launcherFixture) int {
	t.Helper()
	target, err := launcherDesired(launcherTestMeta(t, f))
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command("/bin/sh", "-c", "read line", "node", target.Meta.Runtime.Entry, "run", "--config", target.Meta.ConfigPath)
	child.Env = []string{"HOME=/", "VECNET_BIN=" + target.Meta.Runtime.VecnetBin}
	if _, err := child.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
	return child.Process.Pid
}

// A start that takes long is no failure: the next pass finds the launcher up, and
// does not start it a second time.
func TestLauncherRepairLooksAgainAtASlowStart(t *testing.T) {
	for _, tc := range []struct{ automatic, second bool }{{true, false}, {false, false}, {true, true}} {
		automatic := tc.automatic
		t.Run(fmt.Sprintf("automatic=%t second restart=%t", automatic, tc.second), func(t *testing.T) {
			f, a, project, art, state := launcherUpgradeFixture(t, true)
			launcherTestWatch(t, 200*time.Millisecond, 600*time.Millisecond)
			before := launcherTestRead(t, art.Path)
			pid := launcherTestProcess(t, f)
			pending := filepath.Join(filepath.Dir(art.Path), "repair-pending.json")
			restarts := 1
			if tc.second {
				// The first one failed an hour ago, and its time is not that of the second.
				restarts = 2
				launcherTestOnRestart(t, state, "fail-restart", "")
				if _, err := a.repairLauncherArtifactFor(project, art, automatic); err == nil {
					t.Fatal("a failed service manager counted as done")
				}
				os.Remove(filepath.Join(state, "fail-restart"))
				var intent launcherRepairIntent
				if err := json.Unmarshal(launcherTestRead(t, pending), &intent); err != nil {
					t.Fatal(err)
				}
				if !intent.Restarting || intent.RestartAt.IsZero() {
					t.Fatalf("no restart noted: %+v", intent)
				}
				intent.RestartAt = intent.RestartAt.Add(-time.Hour)
				intent.Checksum = intent.checksum()
				if err := os.WriteFile(pending, launcherManagedJSON(intent), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			launcherTestOnRestart(t, state, "on-restart", fmt.Sprintf(`echo %d > "$state/pid"`, pid))
			// The upgrade can have waited for its restart much longer than the launcher
			// has had for its start.
			launcherTestOnRestart(t, state, "on-reload", `/bin/touch -d '1 hour ago' '`+pending+`'`)
			for look := range 2 {
				_, err := a.repairLauncherArtifactFor(project, art, automatic)
				if err == nil || !strings.Contains(err.Error(), "is not up yet") || !strings.Contains(err.Error(), "journalctl") {
					t.Fatalf("look %d: %v", look, err)
				}
				if _, err := os.Stat(pending); err != nil || !bytes.Equal(before, launcherTestRead(t, art.Path)) {
					t.Fatalf("look %d recorded a launcher that is not up: %v", look, err)
				}
			}
			if automatic {
				status := launcherSessions{Schema: 1, PID: pid, ProcessStart: procStart(pid), WrittenAt: time.Now().UnixMilli(), Sessions: 2}
				if err := os.WriteFile(filepath.Join(f.paths.State, launcherStatusFile), launcherManagedJSON(status), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				// It cannot write one, but it runs on.
				var intent launcherRepairIntent
				if err := json.Unmarshal(launcherTestRead(t, pending), &intent); err != nil {
					t.Fatal(err)
				}
				intent.RestartAt = intent.RestartAt.Add(-launcherUpLate)
				intent.Checksum = intent.checksum()
				if err := os.WriteFile(pending, launcherManagedJSON(intent), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			done, err := a.repairLauncherArtifactFor(project, art, automatic)
			if err != nil || done.Version != "0.3.0" {
				t.Fatalf("up, with sessions of its own: %+v %v", done, err)
			}
			if _, err := os.Stat(pending); !os.IsNotExist(err) {
				t.Fatalf("still pending: %v", err)
			}
			if n := strings.Count(launcherTestCommands(t, state), "--user restart "); n != restarts {
				t.Fatalf("%d restarts", n)
			}
		})
	}
}

// Once the new unit is loaded the service manager itself starts the new version of a
// launcher that was down. It needs no other restart, whatever sessions it has.
func TestLauncherRepairKeepsANewLauncherThatCameUpByItself(t *testing.T) {
	f, a, project, art, state := launcherUpgradeFixture(t, true)
	if err := os.WriteFile(filepath.Join(state, "active"), []byte("activating"), 0o600); err != nil {
		t.Fatal(err)
	}
	pid := launcherTestProcess(t, f)
	launcherTestOnRestart(t, state, "on-reload", fmt.Sprintf(`umask 077; printf active > "$state/active"; echo %d > "$state/pid"; printf '{"schema":1,"pid":%d,"process_start":"","started_at":1,"written_at":%%s,"sessions":2}\n' "$(/bin/date +%%s%%3N)" > "$status"`, pid, pid))
	done, err := a.repairLauncherArtifactFor(project, art, true)
	if err != nil || done.Version != "0.3.0" {
		t.Fatalf("%+v %v", done, err)
	}
	if strings.Contains(launcherTestCommands(t, state), "--user restart ") {
		t.Fatal("restarted a launcher that already runs the new version")
	}
}

// A launcher that was stopped when its upgrade began may be started before the
// upgrade is done, after a crash of the repair or by hand. That holds no version out.
func TestLauncherRepairTakesOverThatTheLauncherWasStarted(t *testing.T) {
	for _, tc := range []struct {
		name     string
		runs     bool // the process already has the files of the pending version
		sessions int
		later    bool
		restarts int
	}{
		{"runs the pending version", true, 2, false, 0},
		{"runs the version before it", false, 0, false, 1},
		{"runs the pending version, and a later one comes", true, 0, true, 1},
		{"a session, and a later one comes", true, 1, true, 0},
		{"a session of the version before it", false, 1, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, a, project, art, state := launcherUpgradeFixture(t, false)
			launcherTestOnRestart(t, state, "fail-reload", "")
			if _, err := a.repairLauncherArtifactFor(project, art, true); err == nil {
				t.Fatal("a failed service manager counted as done")
			}
			if err := os.Remove(filepath.Join(state, "fail-reload")); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(state, "active"), []byte("active"), 0o600); err != nil {
				t.Fatal(err)
			}
			launcherTestSessions(t, f, tc.sessions)
			if tc.runs {
				pid := launcherTestProcess(t, f)
				if err := os.WriteFile(filepath.Join(state, "pid"), []byte(strconv.Itoa(pid)), 0o600); err != nil {
					t.Fatal(err)
				}
				launcherTestStatus(t, f, func(s *launcherSessions) { s.PID, s.ProcessStart = pid, procStart(pid) })
			}
			if tc.later {
				localVersion = "0.3.1"
				launcherTestBinary(t, []byte("the program of 0.3.1"))
			}
			before := strings.Count(launcherTestCommands(t, state), "--user restart ")
			done, err := a.repairLauncherArtifactFor(project, art, true)
			if n := strings.Count(launcherTestCommands(t, state), "--user restart ") - before; n != tc.restarts {
				t.Fatalf("%d restarts, %v", n, err)
			}
			if tc.sessions > 0 && (tc.later || !tc.runs) {
				var deferred *launcherDeferredError
				if !errors.As(err, &deferred) || deferred.sessions != tc.sessions {
					t.Fatalf("not deferred: %v", err)
				}
				return
			}
			if err != nil || done.Version != localVersion {
				t.Fatalf("kept out: %+v %v", done, err)
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(art.Path), "repair-pending.json")); !os.IsNotExist(err) {
				t.Fatalf("still pending: %v", err)
			}
		})
	}
}

// An enabled launcher that was stopped comes up with the next boot, also when the
// machine went down within its upgrade. Neither that upgrade nor a later one is kept out.
func TestLauncherRepairFinishesAfterABoot(t *testing.T) {
	for _, published := range []bool{false, true} {
		for _, later := range []bool{false, true} {
			t.Run(fmt.Sprintf("published=%t later=%t", published, later), func(t *testing.T) {
				f, a, project, art, state := launcherUpgradeFixture(t, false)
				write := func(path, value string) {
					t.Helper()
					if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				write(filepath.Join(state, "enabled"), "enabled")
				unit, manifest := launcherTestRead(t, f.paths.Unit), launcherTestRead(t, f.paths.Manifest)
				launcherTestOnRestart(t, state, "fail-reload", "")
				if _, err := a.repairLauncherArtifactFor(project, art, true); err == nil {
					t.Fatal("a failed service manager counted as done")
				}
				os.Remove(filepath.Join(state, "fail-reload"))
				if !published {
					write(f.paths.Unit, string(unit))
					write(f.paths.Manifest, string(manifest))
				}
				write(filepath.Join(state, "active"), "active")
				launcherTestSessions(t, f, 0)
				versions := []string{"0.3.0", "0.3.1"}
				if later {
					versions = versions[1:]
				}
				for _, version := range versions {
					localVersion = version
					launcherTestBinary(t, []byte("the program of "+version))
					done, err := a.repairLauncherArtifactFor(project, art, version == "0.3.0" || later)
					if err != nil || done.Version != version || string(launcherTestRead(t, filepath.Join(state, "active"))) != "active" {
						t.Fatalf("%s is kept out: %+v %v", version, done, err)
					}
					art = done
				}
			})
		}
	}
}

// launcherTestStoppedPending leaves the upgrade of a stopped launcher to 0.3.0 pending.
func launcherTestStoppedPending(t *testing.T, a *app, project string, art localArtifact, state string) {
	t.Helper()
	launcherTestOnRestart(t, state, "fail-reload", "")
	if _, err := a.repairLauncherArtifactFor(project, art, true); err == nil {
		t.Fatal("a failed service manager counted as done")
	}
	os.Remove(filepath.Join(state, "fail-reload"))
}

// A launcher that its user started again has its own 24 hours to say how many
// sessions it has. Those of the process before it do not count.
func TestLauncherRepairGivesAStartedLauncherItsOwnTime(t *testing.T) {
	f, a, project, art, state := launcherUpgradeFixture(t, true)
	launcherTestSpeaks(t, 100*time.Millisecond, nil)
	if err := os.Remove(filepath.Join(f.paths.State, launcherStatusFile)); err != nil {
		t.Fatal(err)
	}
	var deferred *launcherDeferredError
	if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) {
		t.Fatalf("not deferred: %v", err)
	}
	launcherTestDeferredFor(t, art, 25*time.Hour)
	active := filepath.Join(state, "active")
	if err := os.WriteFile(active, []byte("inactive"), 0o600); err != nil {
		t.Fatal(err)
	}
	launcherTestStoppedPending(t, a, project, art, state)
	if err := os.WriteFile(active, []byte("active"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := a.repairLauncherArtifactFor(project, art, true)
	if !errors.As(err, &deferred) || strings.Contains(launcherTestCommands(t, state), "--user restart ") {
		t.Fatalf("not deferred: %v", err)
	}
	if left := time.Until(deferred.until); left < 23*time.Hour || left > launcherUnknownLimit || !strings.Contains(err.Error(), deferred.until.Local().Format("2006-01-02 15:04")) {
		t.Fatalf("%v left: %v", left, err)
	}
}

// A launcher that was stopped when its upgrade began, was started since and does not
// stay up is to run, like one that was running then.
func TestLauncherRepairTakesOverALauncherThatDoesNotStayUp(t *testing.T) {
	for _, later := range []bool{false, true} {
		t.Run(fmt.Sprintf("later=%t", later), func(t *testing.T) {
			_, a, project, art, state := launcherUpgradeFixture(t, false)
			launcherTestStoppedPending(t, a, project, art, state)
			if err := os.WriteFile(filepath.Join(state, "active"), []byte("activating"), 0o600); err != nil {
				t.Fatal(err)
			}
			if later {
				localVersion = "0.3.1"
				launcherTestBinary(t, []byte("the program of 0.3.1"))
			}
			done, err := a.repairLauncherArtifactFor(project, art, true)
			if err != nil || done.Version != localVersion {
				t.Fatalf("kept out: %+v %v", done, err)
			}
			if n := strings.Count(launcherTestCommands(t, state), "--user restart "); n != 1 || string(launcherTestRead(t, filepath.Join(state, "active"))) != "active" {
				t.Fatalf("%d restarts", n)
			}
		})
	}
}

// That it was started holds only until its user stops it again.
func TestLauncherRepairLeavesALauncherThatWasStartedAndStopped(t *testing.T) {
	for _, schema := range []int{1, 2} {
		t.Run(fmt.Sprintf("schema=%d", schema), func(t *testing.T) {
			f, a, project, art, state := launcherUpgradeFixture(t, false)
			var notes []string
			a.repairNote = func(note string) { notes = append(notes, note) }
			launcherTestStoppedPending(t, a, project, art, state)
			pending := filepath.Join(filepath.Dir(art.Path), "repair-pending.json")
			var intent launcherRepairIntent
			if err := json.Unmarshal(launcherTestRead(t, pending), &intent); err != nil {
				t.Fatal(err)
			}
			intent.Schema = schema
			intent.Checksum = intent.checksum()
			if err := os.WriteFile(pending, launcherManagedJSON(intent), 0o600); err != nil {
				t.Fatal(err)
			}
			active := filepath.Join(state, "active")
			if err := os.WriteFile(active, []byte("active"), 0o600); err != nil {
				t.Fatal(err)
			}
			launcherTestSessions(t, f, 1)
			var deferred *launcherDeferredError
			if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) {
				t.Fatalf("not deferred: %v", err)
			}
			if err := os.WriteFile(active, []byte("inactive"), 0o600); err != nil {
				t.Fatal(err)
			}
			done, err := a.repairLauncherArtifactFor(project, art, true)
			if err != nil || done.Version != "0.3.0" {
				t.Fatalf("not upgraded: %+v %v", done, err)
			}
			if got := string(launcherTestRead(t, active)); got != "inactive" || strings.Contains(launcherTestCommands(t, state), "--user restart ") {
				t.Fatalf("the launcher is %s", got)
			}
			if len(notes) != 1 || !strings.Contains(notes[0], "stays stopped") {
				t.Fatalf("notes: %q", notes)
			}
			if _, err := os.Stat(pending); !os.IsNotExist(err) {
				t.Fatalf("still pending: %v", err)
			}
		})
	}
}

// The report names a restart without a number of sessions once, and only when the
// process with those sessions is gone.
func TestLauncherRepairSaysOnlyWhatItRestarted(t *testing.T) {
	const said = "had not said for 24 hours how many it has"
	for name, tc := range map[string]struct {
		fails        string // what the restart does at first
		cut          bool   // the repair ended with it, before it could say anything
		stop         string // if non-empty, state the launcher is down in before the next pass
		runs         bool   // the new version runs then, without a restart by the next repair
		duringReload bool   // the new version comes up during daemon-reload on the next pass
		later        bool   // a later version (0.3.1) supersedes the failed/cut-off 0.3.0 upgrade
		failLines    int    // lines after the failed pass(es)
		want         int
	}{
		"it did not happen":                                   {"exit 1", false, "", false, false, false, 0, 1},
		"it did not happen, its user does":                    {"exit 1", false, "", true, false, false, 0, 0},
		"it ended the launcher":                               {`printf failed > "$state/active"; exit 1`, false, "", false, false, false, 1, 1},
		"it ended the launcher, later version":                {`printf failed > "$state/active"; exit 1`, false, "", false, false, true, 1, 0},
		"it ended the launcher, came up during reload":        {`printf failed > "$state/active"; exit 1`, false, "", false, true, false, 1, 1},
		"it was cut off before it":                            {"exit 1", true, "", false, false, false, 0, 1},
		"it was cut off after the start":                      {"exit 1", true, "", true, false, false, 0, 1},
		"it was cut off before it, then stopped":              {"exit 1", true, "inactive", false, false, false, 0, 0},
		"it was cut off before it, then failed":               {"exit 1", true, "failed", false, false, false, 0, 0},
		"it was cut off before it, then stopped, later":       {"exit 1", true, "inactive", false, false, true, 0, 0},
		"it was cut off before it, failed, came up on reload": {"exit 1", true, "failed", false, true, false, 0, 0},
	} {
		t.Run(name, func(t *testing.T) {
			localPolicyBudget(t)
			f, a, project, art, state := launcherUpgradeFixture(t, true)
			launcherTestSpeaks(t, 100*time.Millisecond, nil)
			launcherTestStatus(t, f, func(s *launcherSessions) { s.PID = 1 << 30; s.WrittenAt = 1 })
			var deferred *launcherDeferredError
			if _, err := a.repairLauncherArtifactFor(project, art, true); !errors.As(err, &deferred) {
				t.Fatalf("not deferred: %v", err)
			}
			launcherTestDeferredFor(t, art, 25*time.Hour)
			script := filepath.Join(f.env["PATH"], "systemctl")
			raw := bytes.Replace(launcherTestRead(t, script), []byte(" restart) "), []byte(` restart) if [ -f "$state/refuse" ]; then . "$state/refuse"; fi; `), 1)
			if err := os.WriteFile(script, raw, 0o700); err != nil {
				t.Fatal(err)
			}
			run := func(args ...string) (int, string) {
				var out bytes.Buffer
				return RunContext(t.Context(), append([]string{"repair"}, args...), strings.NewReader(""), &out, io.Discard, func(k string) string { return f.env[k] }), out.String()
			}
			lines := func() int {
				t.Helper()
				code, out := run("--status")
				if code != 0 {
					t.Fatalf("exit %d: %s", code, out)
				}
				return strings.Count(out, said)
			}
			pending := filepath.Join(filepath.Dir(art.Path), "repair-pending.json")
			launcherTestOnRestart(t, state, "refuse", fmt.Sprintf("/bin/cp '%s' \"$state/begun\"; %s", pending, tc.fails))
			for pass := range 2 {
				if code, _ := run("--background"); code == 0 || lines() != tc.failLines {
					t.Fatalf("failed pass %d: exit %d, %d lines (want %d)", pass, code, lines(), tc.failLines)
				}
				if tc.cut {
					break
				}
			}
			os.Remove(filepath.Join(state, "refuse"))
			if tc.cut {
				if err := os.Rename(filepath.Join(state, "begun"), pending); err != nil {
					t.Fatal(err)
				}
			}
			if tc.stop != "" {
				if err := os.WriteFile(filepath.Join(state, "active"), []byte(tc.stop), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.runs {
				child := launcherTestProcess(t, f)
				if err := os.WriteFile(filepath.Join(state, "pid"), []byte(strconv.Itoa(child)), 0o600); err != nil {
					t.Fatal(err)
				}
				launcherTestSessions(t, f, 0)
				launcherTestStatus(t, f, func(s *launcherSessions) { s.PID, s.ProcessStart = child, procStart(child) })
			}
			if tc.duringReload {
				child := launcherTestProcess(t, f)
				launcherTestOnRestart(t, state, "on-reload", fmt.Sprintf(`umask 077; printf active > "$state/active"; echo %d > "$state/pid"; printf '{"schema":1,"pid":%d,"process_start":%q,"started_at":1,"written_at":%%s,"sessions":0}\n' "$(/bin/date +%%s%%3N)" > "$status"`, child, child, procStart(child)))
			}
			if tc.later {
				localVersion = "0.3.1"
			}
			// The line is on the disk before the repair waits for the new process.
			dir, err := a.localRegistryDirectory(false)
			if err != nil {
				t.Fatal(err)
			}
			report := filepath.Join(dir.Name(), "repair-status.json")
			dir.Close()
			launcherTestOnRestart(t, state, "on-show", `/bin/cp '`+report+`' "$state/report"`)
			before := strings.Count(launcherTestCommands(t, state), "--user restart ")
			for pass := range 3 {
				if code, _ := run("--background"); code != 0 || lines() != tc.want {
					t.Fatalf("pass %d: exit %d, %d lines (want %d)", pass, code, lines(), tc.want)
				}
				wantWait := tc.want
				if pass == 0 && tc.later && tc.failLines > 0 {
					// The earlier version's notice stays on disk until 0.3.1 finishes and retires it.
					wantWait = tc.failLines
				}
				if n := strings.Count(string(launcherTestRead(t, filepath.Join(state, "report"))), said); n != wantWait {
					t.Fatalf("pass %d: %d lines while it waited (want %d)", pass, n, wantWait)
				}
			}
			noRestart := tc.runs || tc.duringReload
			if n := strings.Count(launcherTestCommands(t, state), "--user restart ") - before; (n == 0) != noRestart || n > 1 {
				t.Fatalf("%d restarts", n)
			}
		})
	}
}

// systemd goes on with a restart when the call that asked for it has given up.
func TestLauncherRepairAcceptsASlowRestart(t *testing.T) {
	f, a, project, art, state := launcherUpgradeFixture(t, true)
	previous := launcherStopLimit
	launcherStopLimit = 500 * time.Millisecond
	t.Cleanup(func() { launcherStopLimit = previous })
	pid := launcherTestProcess(t, f)
	launcherTestOnRestart(t, state, "on-restart", fmt.Sprintf(`umask 077; echo %d > "$state/pid"; printf '{"schema":1,"pid":%d,"process_start":"","started_at":1,"written_at":1,"sessions":0}\n' > "$status"; exec /bin/sleep 20`, pid, pid))
	done, err := a.repairLauncherArtifactFor(project, art, true)
	if err != nil || done.Version != "0.3.0" {
		t.Fatalf("%+v %v", done, err)
	}
	if n := strings.Count(launcherTestCommands(t, state), "--user restart "); n != 1 {
		t.Fatalf("%d restarts", n)
	}
}

// The environment of a process can hold secrets. Only that of a launcher of the same
// data directory is read, whatever else the user runs.
func TestLauncherReadsNoOtherEnvironment(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	entry := func(data string) string {
		return filepath.Join(data, "snapshots", strings.Repeat("7", 64), "connectors/launcher/src/main.ts")
	}
	start := func(args ...string) int {
		t.Helper()
		child := exec.Command("/bin/sh", append([]string{"-c", "read line", "node"}, args...)...)
		child.Env = []string{"HOME=/"}
		if _, err := child.StdinPipe(); err != nil {
			t.Fatal(err)
		}
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = child.Process.Kill(); _ = child.Wait() })
		return child.Process.Pid
	}
	launcher := start(entry(data), "run", "--config", "/c")
	others := map[int]string{
		start(): "no launcher", start(entry(data)): "an editor of its files", start(entry(data), "check"): "another command",
		start(entry(data+"2"), "run"): "another data directory", start("--config="+entry(data), "run"): "a path within an argument",
	}
	previous := launcherEnvironment
	t.Cleanup(func() { launcherEnvironment = previous })
	var read []int
	launcherEnvironment = func(pid int) ([]byte, error) { read = append(read, pid); return nil, nil }
	if !launcherProcessTexts(t.Context(), data, func([]byte) {}) {
		t.Fatal("not all processes were seen")
	}
	if !slices.Equal(read, []int{launcher}) {
		for _, pid := range read {
			t.Errorf("read the environment of %d: %s", pid, others[pid])
		}
		t.Fatalf("read %v, want only %d", read, launcher)
	}
	read = nil
	meta := launcherManaged{ConfigPath: "/c", Runtime: launcherInstall{Entry: entry(data)}}
	for pid := range others {
		launcherRuns(pid, meta)
	}
	launcherRuns(os.Getpid(), meta)
	if len(read) != 0 {
		t.Fatalf("read %v", read)
	}
}

func TestLauncherRunsOnlyWithItsOwnFilesAndProgram(t *testing.T) {
	f, _, _, _, _ := launcherRepairFixture(t, true)
	pid := launcherTestProcess(t, f)
	target, err := launcherDesired(launcherTestMeta(t, f))
	if err != nil {
		t.Fatal(err)
	}
	if !launcherRuns(pid, target.Meta) {
		t.Fatal("not recognized")
	}
	for name, change := range map[string]func(*launcherManaged){
		"other files":   func(m *launcherManaged) { m.Runtime.Entry += "x" },
		"other program": func(m *launcherManaged) { m.Runtime.VecnetBin += "x" },
		"other profile": func(m *launcherManaged) { m.ConfigPath += "x" },
	} {
		meta := target.Meta
		change(&meta)
		if launcherRuns(pid, meta) {
			t.Errorf("%s counted as the same", name)
		}
	}
	if launcherRuns(os.Getpid(), target.Meta) || launcherRuns(0, target.Meta) {
		t.Error("another process counted as the launcher")
	}
}

// launcherTestDrainEvents returns a function that lists what happened to the drain
// and status files of the launcher since then, in order.
func launcherTestDrainEvents(t *testing.T, f launcherFixture) func() []string {
	t.Helper()
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Close(fd) })
	if _, err := unix.InotifyAddWatch(fd, f.paths.State, unix.IN_MOVED_TO|unix.IN_DELETE|unix.IN_CLOSE_WRITE); err != nil {
		t.Fatal(err)
	}
	return func() (events []string) {
		raw := make([]byte, 1<<16)
		n, err := unix.Read(fd, raw)
		if err != nil {
			t.Fatal(err)
		}
		for raw = raw[:n]; len(raw) >= unix.SizeofInotifyEvent; {
			mask, size := binary.NativeEndian.Uint32(raw[4:]), binary.NativeEndian.Uint32(raw[12:])
			name := string(bytes.TrimRight(raw[unix.SizeofInotifyEvent:unix.SizeofInotifyEvent+size], "\x00"))
			raw = raw[unix.SizeofInotifyEvent+size:]
			switch {
			case name == launcherDrainFile && mask&unix.IN_MOVED_TO != 0:
				events = append(events, "asked")
			case name == launcherDrainFile && mask&unix.IN_DELETE != 0:
				events = append(events, "taken back")
			case name == launcherStatusFile && mask&unix.IN_CLOSE_WRITE != 0:
				events = append(events, "restarted")
			}
		}
		return events
	}
}

// A launcher that finds no request goes on with new jobs at once, so the request
// stands without a gap until the restart, which would end them.
func TestLauncherRepairAsksForNoNewJobUntilTheRestart(t *testing.T) {
	for _, automatic := range []bool{true, false} {
		t.Run(fmt.Sprintf("automatic=%t", automatic), func(t *testing.T) {
			f, a, project, art, state := launcherUpgradeFixture(t, true)
			drain := filepath.Join(f.paths.State, launcherDrainFile)
			launcherTestOnRestart(t, state, "on-reload", `/bin/cp '`+drain+`' "$state/at-reload"`)
			script := launcherTestRead(t, filepath.Join(f.env["PATH"], "systemctl"))
			script = bytes.Replace(script, []byte(" restart) "), []byte(` restart) /bin/cp '`+drain+`' "$state/at-restart"; `), 1)
			if err := os.WriteFile(filepath.Join(f.env["PATH"], "systemctl"), script, 0o700); err != nil {
				t.Fatal(err)
			}
			events := launcherTestDrainEvents(t, f)
			if _, err := a.repairLauncherArtifactFor(project, art, automatic); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"at-reload", "at-restart"} {
				var d launcherDrain
				if err := json.Unmarshal(launcherTestRead(t, filepath.Join(state, name)), &d); err != nil || d.Schema != 1 || d.PID != os.Getpid() || time.Since(time.UnixMilli(d.WrittenAt)).Abs() > launcherDrainRenew {
					t.Fatalf("%s: %+v %v", name, d, err)
				}
			}
			if got := events(); !slices.Equal(got, []string{"asked", "asked", "asked", "restarted", "taken back"}) {
				t.Fatalf("%v", got)
			}
		})
	}
}

// The launcher runs with any path above its state directory, so an upgrade must not
// ask more of it. What it cannot read there is an unknown number, and no refusal.
func TestLauncherRepairBelowAnyStatePath(t *testing.T) {
	for _, kind := range []string{"group-writable above", "link above", "itself group-writable", "itself a link"} {
		for _, sessions := range []int{0, 2} {
			t.Run(fmt.Sprintf("%s sessions=%d", kind, sessions), func(t *testing.T) {
				f, a, project, art, state := launcherUpgradeFixture(t, true)
				launcherTestSessions(t, f, sessions)
				above := filepath.Dir(filepath.Dir(f.paths.State))
				switch kind {
				case "group-writable above":
					launcherTestChmod(t, above, 0o775)
				case "link above":
					launcherTestMoveToSymlink(t, above)
				case "itself group-writable":
					launcherTestChmod(t, f.paths.State, 0o775)
				case "itself a link":
					launcherTestMoveToSymlink(t, f.paths.State)
				}
				_, err := a.repairLauncherArtifactFor(project, art, true)
				restarted := strings.Contains(launcherTestCommands(t, state), "--user restart ")
				if _, e := os.Lstat(filepath.Join(f.paths.State, launcherDrainFile)); !os.IsNotExist(e) {
					t.Errorf("a request is left: %v", e)
				}
				if strings.HasSuffix(kind, "above") && sessions == 0 {
					if err != nil || !restarted {
						t.Fatalf("an idle launcher was not upgraded: %v", err)
					}
					return
				}
				var deferred *launcherDeferredError
				if !errors.As(err, &deferred) || restarted {
					t.Fatalf("restarted %t: %v", restarted, err)
				}
				want := map[string]string{"itself group-writable": "run chmod go-w '" + f.paths.State + "'", "itself a link": "unsafe launcher path type"}[kind]
				if (deferred.sessions == sessions) != strings.HasSuffix(kind, "above") || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "managed launcher upgrade pending") {
					t.Fatal(err)
				}
			})
		}
	}
}

// launcherTestTerminal returns the user's end of a terminal and the end of a command.
func launcherTestTerminal(t *testing.T) (user, command *os.File) {
	t.Helper()
	user, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { user.Close() })
	if err := unix.IoctlSetPointerInt(int(user.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	n, err := unix.IoctlGetInt(int(user.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	command, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { command.Close() })
	return user, command
}

// In a terminal only a yes restarts a launcher with sessions, and the launcher takes
// no new job while the question stands.
func TestLauncherExplicitRepairAsksInATerminal(t *testing.T) {
	for name, tc := range map[string]struct {
		answer string // empty: the user interrupts the command
		ok     bool
	}{
		"yes": {"y\n", true}, "yes in full": {"YES\n", true}, "no": {"n\n", false}, "enter": {"\n", false}, "other": {"yess\n", false},
		"end of input": {"\x04", false}, "interrupt": {"", false},
	} {
		t.Run(name, func(t *testing.T) {
			f, _, _, art, state := launcherUpgradeFixture(t, true)
			launcherTestSessions(t, f, 2)
			drain := filepath.Join(f.paths.State, launcherDrainFile)
			paths := []string{f.paths.Unit, f.paths.Manifest, art.Path}
			var before [][]byte
			for _, path := range paths {
				before = append(before, launcherTestRead(t, path))
			}
			user, terminal := launcherTestTerminal(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			reader, errs := io.Pipe()
			code := make(chan int, 1)
			go func() {
				code <- RunContext(ctx, []string{"repair"}, terminal, terminal, errs, func(k string) string { return f.env[k] })
				errs.Close()
			}()
			said, asked := "", bytes.NewBuffer(nil)
			for buf := make([]byte, 4096); !strings.Contains(said, "restart it now? [y/N] "); said = asked.String() {
				n, err := reader.Read(buf)
				if asked.Write(buf[:n]); err != nil {
					t.Fatalf("no question: %v %q", err, asked)
				}
			}
			if !strings.Contains(said, "ends 2 active sessions") {
				t.Errorf("the question does not say what ends: %q", said)
			}
			if _, err := os.Stat(drain); err != nil {
				t.Errorf("the launcher takes jobs while the question stands: %v", err)
			}
			go io.Copy(io.Discard, reader)
			if tc.answer == "" {
				cancel()
				defer user.Write([]byte("\n")) // ends the read that the command left behind
			} else if _, err := user.WriteString(tc.answer); err != nil {
				t.Fatal(err)
			}
			got := <-code
			restarted := strings.Contains(launcherTestCommands(t, state), "--user restart ")
			if (got == 0) != tc.ok || restarted != tc.ok {
				t.Fatalf("exit %d, restarted %t", got, restarted)
			}
			for i, path := range paths {
				if bytes.Equal(before[i], launcherTestRead(t, path)) == tc.ok {
					t.Errorf("%s: changed %t", path, !tc.ok)
				}
			}
			for _, path := range []string{drain, filepath.Join(filepath.Dir(art.Path), "repair-pending.json")} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Errorf("%s is left: %v", path, err)
				}
			}
		})
	}
}

// sayUnasked names whether the 24-hour per-process limit or the 72-hour
// cross-restart cap forced an automatic restart, without adding a new JSON field
// to repair-pending.json.
func TestLauncherUnaskedNoticeNamesWhichLimitFired(t *testing.T) {
	const (
		said24 = "had not said for 24 hours how many it has: this version does not say how many"
		said72 = "had not said for 72 hours across restarts how many it has: this version does not say how many"
	)
	spawnSleeper := func(t *testing.T) int {
		t.Helper()
		cmd := exec.Command("/bin/sleep", "60")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		})
		return cmd.Process.Pid
	}
	seedDefer := func(t *testing.T, art localArtifact, sinceAge, firstAge time.Duration, pid int, start string) {
		t.Helper()
		now := time.Now().UTC()
		d := launcherDeferred{
			Schema:       1,
			At:           now.Add(-launcherDeferral - time.Minute),
			Target:       "old",
			Sessions:     -1,
			Why:          "this version does not say how many",
			Since:        now.Add(-sinceAge),
			FirstSince:   now.Add(-firstAge),
			PID:          pid,
			ProcessStart: start,
		}
		if err := os.WriteFile(filepath.Join(filepath.Dir(art.Path), launcherDeferredFile), launcherManagedJSON(d), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("24h per-process limit", func(t *testing.T) {
		f, a, project, art, _ := launcherUpgradeFixture(t, true)
		launcherTestSpeaks(t, 100*time.Millisecond, nil)
		if err := os.Remove(filepath.Join(f.paths.State, launcherStatusFile)); err != nil {
			t.Fatal(err)
		}
		var notes []string
		a.repairUnasked = func(u launcherUnasked) { notes = append(notes, u.Reason) }
		seedDefer(t, art, 25*time.Hour, 25*time.Hour, os.Getpid(), procStart(os.Getpid()))
		if done, err := a.repairLauncherArtifactFor(project, art, true); err != nil || done.Version != "0.3.0" {
			t.Fatalf("repair failed: %+v %v", done, err)
		}
		if len(notes) != 1 || !strings.Contains(notes[0], said24) || strings.Contains(notes[0], "72 hours") {
			t.Fatalf("notes = %q, want %q", notes, said24)
		}
	})

	t.Run("24h per-process limit when single process silent over 72h", func(t *testing.T) {
		f, a, project, art, _ := launcherUpgradeFixture(t, true)
		launcherTestSpeaks(t, 100*time.Millisecond, nil)
		if err := os.Remove(filepath.Join(f.paths.State, launcherStatusFile)); err != nil {
			t.Fatal(err)
		}
		var notes []string
		a.repairUnasked = func(u launcherUnasked) { notes = append(notes, u.Reason) }
		seedDefer(t, art, 73*time.Hour, 73*time.Hour, os.Getpid(), procStart(os.Getpid()))
		if done, err := a.repairLauncherArtifactFor(project, art, true); err != nil || done.Version != "0.3.0" {
			t.Fatalf("repair failed: %+v %v", done, err)
		}
		if len(notes) != 1 || !strings.Contains(notes[0], said24) || strings.Contains(notes[0], "72 hours") {
			t.Fatalf("notes = %q, want %q", notes, said24)
		}
	})

	t.Run("72h cross-restart cap", func(t *testing.T) {
		f, a, project, art, state := launcherUpgradeFixture(t, true)
		launcherTestSpeaks(t, 100*time.Millisecond, nil)
		if err := os.Remove(filepath.Join(f.paths.State, launcherStatusFile)); err != nil {
			t.Fatal(err)
		}
		var notes []string
		a.repairUnasked = func(u launcherUnasked) { notes = append(notes, u.Reason) }
		seedDefer(t, art, 2*time.Hour, 73*time.Hour, os.Getpid(), procStart(os.Getpid()))
		child := spawnSleeper(t)
		if err := os.WriteFile(filepath.Join(state, "pid"), []byte(strconv.Itoa(child)), 0o600); err != nil {
			t.Fatal(err)
		}
		if done, err := a.repairLauncherArtifactFor(project, art, true); err != nil || done.Version != "0.3.0" {
			t.Fatalf("repair failed: %+v %v", done, err)
		}
		if len(notes) != 1 || !strings.Contains(notes[0], said72) || strings.Contains(notes[0], "24 hours") {
			t.Fatalf("notes = %q, want %q", notes, said72)
		}
	})

	t.Run("72h cap survives interrupted restart with master-compatible repair-pending.json", func(t *testing.T) {
		f, a, project, art, state := launcherUpgradeFixture(t, true)
		launcherTestSpeaks(t, 100*time.Millisecond, nil)
		if err := os.Remove(filepath.Join(f.paths.State, launcherStatusFile)); err != nil {
			t.Fatal(err)
		}
		seedDefer(t, art, 2*time.Hour, 73*time.Hour, os.Getpid(), procStart(os.Getpid()))
		child := spawnSleeper(t)
		if err := os.WriteFile(filepath.Join(state, "pid"), []byte(strconv.Itoa(child)), 0o600); err != nil {
			t.Fatal(err)
		}
		pending := filepath.Join(filepath.Dir(art.Path), "repair-pending.json")
		script := filepath.Join(f.env["PATH"], "systemctl")
		raw := bytes.Replace(launcherTestRead(t, script), []byte(" restart) "), []byte(` restart) if [ -f "$state/capture" ]; then . "$state/capture"; fi; `), 1)
		if err := os.WriteFile(script, raw, 0o700); err != nil {
			t.Fatal(err)
		}
		launcherTestOnRestart(t, state, "capture", fmt.Sprintf("/bin/cp '%s' \"$state/begun\"; exit 1", pending))
		if _, err := a.repairLauncherArtifactFor(project, art, true); err == nil {
			t.Fatal("pass 1 unexpectedly succeeded")
		}
		os.Remove(filepath.Join(state, "capture"))
		savedRaw := launcherTestRead(t, filepath.Join(state, "begun"))
		var keys map[string]any
		if err := json.Unmarshal(savedRaw, &keys); err != nil {
			t.Fatal(err)
		}
		masterKeys := map[string]bool{
			"schema": true, "old_metadata": true, "new_metadata": true,
			"old_manifest": true, "new_manifest": true, "old_unit": true, "new_unit": true,
			"was_active": true, "enabled": true, "restart_at": true,
			"restarting": true, "unasked": true, "checksum": true,
		}
		for k := range keys {
			if !masterKeys[k] {
				t.Fatalf("repair-pending.json has new field %q unreadable by master: %v", k, keys)
			}
		}
		// Simulate the cut-off restart having brought up the upgraded launcher.
		if err := os.WriteFile(pending, savedRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		upgraded := launcherTestProcess(t, f)
		if err := os.WriteFile(filepath.Join(state, "pid"), []byte(strconv.Itoa(upgraded)), 0o600); err != nil {
			t.Fatal(err)
		}
		launcherTestSessions(t, f, 0)
		launcherTestStatus(t, f, func(s *launcherSessions) { s.PID, s.ProcessStart = upgraded, procStart(upgraded) })
		var notes []string
		a.repairUnasked = func(u launcherUnasked) { notes = append(notes, u.Reason) }
		if done, err := a.repairLauncherArtifactFor(project, art, true); err != nil || done.Version != "0.3.0" {
			t.Fatalf("pass 2 failed: %+v %v", done, err)
		}
		if len(notes) != 1 || !strings.Contains(notes[0], said72) || strings.Contains(notes[0], "24 hours") {
			t.Fatalf("pass 2 notes = %q, want %q", notes, said72)
		}
	})

	t.Run("master repair-pending.json without cap prefix formats 24h text", func(t *testing.T) {
		f, a, project, art, state := launcherUpgradeFixture(t, true)
		launcherTestSpeaks(t, 100*time.Millisecond, nil)
		if err := os.Remove(filepath.Join(f.paths.State, launcherStatusFile)); err != nil {
			t.Fatal(err)
		}
		seedDefer(t, art, 25*time.Hour, 25*time.Hour, os.Getpid(), procStart(os.Getpid()))
		pending := filepath.Join(filepath.Dir(art.Path), "repair-pending.json")
		script := filepath.Join(f.env["PATH"], "systemctl")
		raw := bytes.Replace(launcherTestRead(t, script), []byte(" restart) "), []byte(` restart) if [ -f "$state/capture" ]; then . "$state/capture"; fi; `), 1)
		if err := os.WriteFile(script, raw, 0o700); err != nil {
			t.Fatal(err)
		}
		launcherTestOnRestart(t, state, "capture", fmt.Sprintf("/bin/cp '%s' \"$state/begun\"; exit 1", pending))
		if _, err := a.repairLauncherArtifactFor(project, art, true); err == nil {
			t.Fatal("pass 1 unexpectedly succeeded")
		}
		os.Remove(filepath.Join(state, "capture"))
		var intent launcherRepairIntent
		if err := json.Unmarshal(launcherTestRead(t, filepath.Join(state, "begun")), &intent); err != nil {
			t.Fatal(err)
		}
		intent.Unasked = "this version does not say how many"
		intent.Checksum = intent.checksum()
		if err := os.WriteFile(pending, launcherManagedJSON(intent), 0o600); err != nil {
			t.Fatal(err)
		}
		upgraded := launcherTestProcess(t, f)
		if err := os.WriteFile(filepath.Join(state, "pid"), []byte(strconv.Itoa(upgraded)), 0o600); err != nil {
			t.Fatal(err)
		}
		launcherTestSessions(t, f, 0)
		launcherTestStatus(t, f, func(s *launcherSessions) { s.PID, s.ProcessStart = upgraded, procStart(upgraded) })
		var notes []string
		a.repairUnasked = func(u launcherUnasked) { notes = append(notes, u.Reason) }
		if done, err := a.repairLauncherArtifactFor(project, art, true); err != nil || done.Version != "0.3.0" {
			t.Fatalf("pass 2 failed: %+v %v", done, err)
		}
		if len(notes) != 1 || !strings.Contains(notes[0], said24) || strings.Contains(notes[0], "72 hours") {
			t.Fatalf("pass 2 notes = %q, want %q", notes, said24)
		}
	})
}
