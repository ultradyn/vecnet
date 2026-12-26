package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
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
	for path := program; path != base; path = filepath.Dir(path) {
		launcherTestChmod(t, path, 0o775)
	}
	tests := []string{"TestLauncherManagedRepairPreservesServiceIntent", "TestLauncherManagedInstallationRecordsDefaultCLISelection"}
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
