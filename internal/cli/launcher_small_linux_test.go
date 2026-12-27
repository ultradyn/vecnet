package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/platform"
)

// The managed launcher file is replaced only while it is what the repair read.
func TestLauncherRenameIfAsksCheck(t *testing.T) {
	edited := errors.New("edited")
	for name, tc := range map[string]struct {
		answers []error // of the check, the last one from then on
		want    error
	}{
		"unchanged":             {[]error{nil}, nil},
		"edited":                {[]error{edited}, edited},
		"changing, then not":    {[]error{platform.ErrChanging, platform.ErrChanging, nil}, nil},
		"changing, then edited": {[]error{platform.ErrChanging, edited}, edited},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for _, file := range []string{"next", "target"} {
				if err := os.WriteFile(filepath.Join(dir, file), []byte(file), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			raw, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			root := &launcherRoot{Root: raw}
			defer root.Close()
			asked := 0
			err = root.RenameIf("next", "target", func() error {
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
			if got := string(launcherTestRead(t, filepath.Join(dir, "target"))); got != want {
				t.Fatalf("the file holds %q, want %q", got, want)
			}
		})
	}
}

// systemd takes $$ in the path of a program as two dollars, and finds no program.
func TestLauncherUnitKeepsADollarInTheNodePath(t *testing.T) {
	template := launcherTestRead(t, "../../connectors/launcher/systemd/vecnet-launcher-profile.service.in")
	unit, err := launcherUnit(template, launcherInstall{Node: "/opt/$node/node", Entry: "/data/$x/main.ts", VecnetBin: "/opt/$bin/vecnet"}, "/etc/$c/config.json", "/etc/$c/config.toml", "/home/a", "/usr/bin")
	if err != nil {
		t.Fatal(err)
	}
	want := `ExecStart="/opt/$node/node" --disable-warning=ExperimentalWarning "/data/$$x/main.ts" run --config "/etc/$$c/config.json"`
	if !strings.Contains(unit, want+"\n") {
		t.Fatalf("want %s in\n%s", want, unit)
	}
}

func TestLauncherSetupSaysWhyItRefusesTheACPCommand(t *testing.T) {
	f := newLauncherFixture(t, "launcher")
	dir := filepath.Join(t.TempDir(), "agent")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	agent := filepath.Join(dir, "agent-acp")
	if err := os.WriteFile(agent, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	launcherTestChmod(t, dir, 0o775)
	args := append(append([]string{}, f.setup[:len(f.setup)-2]...), "--backend", "acp", "--acp-command", agent)
	if code, _, errs := f.run(t, args...); code == 0 || !strings.Contains(errs, "--acp-command") || !strings.Contains(errs, "chmod go-w '"+dir+"'") {
		t.Fatalf("%d %s", code, errs)
	}
	launcherTestChmod(t, dir, 0o755)
	if code, _, errs := f.run(t, args...); code != 0 {
		t.Fatalf("after the chmod: %s", errs)
	}
}

// Values observed from real systemd 259 `systemctl --user show --property=ExecStart`.
func TestLauncherManagerExecMatchesSystemdShow(t *testing.T) {
	for name, tc := range map[string]struct {
		node, entry, cfg string
		execProp         string
		want             bool
	}{
		"dollar in node entry config": {
			node: "/tmp/n$1/node", entry: "/tmp/e$1/main.ts", cfg: "/tmp/c$1/config.json",
			execProp: `{ path=/tmp/n$1/node ; argv[]=/tmp/n$1/node --disable-warning=ExperimentalWarning /tmp/e$$1/main.ts run --config /tmp/c$$1/config.json ; ignore_errors=no ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }`,
			want:     true,
		},
		"percent in node entry config": {
			node: "/tmp/n%h/node", entry: "/tmp/e%n/main.ts", cfg: "/tmp/c%u/config.json",
			execProp: `{ path=/tmp/n%h/node ; argv[]=/tmp/n%h/node --disable-warning=ExperimentalWarning /tmp/e%n/main.ts run --config /tmp/c%u/config.json ; ignore_errors=no ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }`,
			want:     true,
		},
		"space in node entry config": {
			node: "/tmp/n 1/node", entry: "/tmp/e 1/main.ts", cfg: "/tmp/c 1/config.json",
			execProp: `{ path=/tmp/n 1/node ; argv[]=/tmp/n 1/node --disable-warning=ExperimentalWarning /tmp/e 1/main.ts run --config /tmp/c 1/config.json ; ignore_errors=no ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }`,
			want:     true,
		},
		"backslash in entry config": {
			node: "/tmp/nb/node", entry: `/tmp/e\1/main.ts`, cfg: `/tmp/c\1/config.json`,
			execProp: `{ path=/tmp/nb/node ; argv[]=/tmp/nb/node --disable-warning=ExperimentalWarning /tmp/e\1/main.ts run --config /tmp/c\1/config.json ; ignore_errors=no ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }`,
			want:     true,
		},
		"quote in entry config": {
			node: "/tmp/nq/node", entry: `/tmp/e"1/main.ts`, cfg: `/tmp/c"1/config.json`,
			execProp: `{ path=/tmp/nq/node ; argv[]=/tmp/nq/node --disable-warning=ExperimentalWarning /tmp/e"1/main.ts run --config /tmp/c"1/config.json ; ignore_errors=no ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }`,
			want:     true,
		},
		"all special chars combined": {
			node: "/tmp/n $% 1/node", entry: `/tmp/e $% \ " ' 1/main.ts`, cfg: `/tmp/c $% \ " ' 1/config.json`,
			execProp: `{ path=/tmp/n $% 1/node ; argv[]=/tmp/n $% 1/node --disable-warning=ExperimentalWarning /tmp/e $$% \ " ' 1/main.ts run --config /tmp/c $$% \ " ' 1/config.json ; ignore_errors=no ; start_time=[n/a] ; stop_time=[n/a] ; pid=0 ; code=(null) ; status=0/0 }`,
			want:     true,
		},
		"single dollar in entry rejected": {
			node: "/tmp/n$1/node", entry: "/tmp/e$1/main.ts", cfg: "/tmp/c$1/config.json",
			execProp: `{ path=/tmp/n$1/node ; argv[]=/tmp/n$1/node --disable-warning=ExperimentalWarning /tmp/e$1/main.ts run --config /tmp/c$$1/config.json ; ignore_errors=no ; }`,
			want:     false,
		},
		"doubled dollar in node rejected for current format": {
			node: "/tmp/n$1/node", entry: "/tmp/e$1/main.ts", cfg: "/tmp/c$1/config.json",
			execProp: `{ path=/tmp/n$$1/node ; argv[]=/tmp/n$$1/node --disable-warning=ExperimentalWarning /tmp/e$$1/main.ts run --config /tmp/c$$1/config.json ; ignore_errors=no ; }`,
			want:     false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			meta := launcherManaged{Node: tc.node, ConfigPath: tc.cfg, Runtime: launcherInstall{Node: tc.node, Entry: tc.entry}}
			got := launcherManagerExec(launcherManagerState{Exec: tc.execProp}, meta)
			if got != tc.want {
				t.Fatalf("launcherManagerExec=%t want %t", got, tc.want)
			}
		})
	}
}

// A "$" in XDG_DATA_HOME / XDG_CONFIG_HOME (entry and config paths) must not
// break repair when systemd preserves "$$" in systemctl show ExecStart.
func TestLauncherRepairWithDollarInEntryAndConfig(t *testing.T) {
	localPolicyVersion(t, "0.2.8")
	base := t.TempDir()
	dollarHome := filepath.Join(base, "u$1")
	if err := os.MkdirAll(dollarHome, 0o700); err != nil {
		t.Fatal(err)
	}
	f := newLauncherFixture(t, "launcher")
	origCfg := f.env["VECNET_CONFIG"]
	f.env["HOME"] = dollarHome
	f.env["XDG_CONFIG_HOME"] = filepath.Join(dollarHome, "cfg$1")
	f.env["XDG_DATA_HOME"] = filepath.Join(dollarHome, "data$1")
	f.env["XDG_STATE_HOME"] = filepath.Join(dollarHome, "state$1")
	f.env["VECNET_CONFIG"] = filepath.Join(dollarHome, "cfg$1", "vecnet", "config.toml")
	if err := os.MkdirAll(filepath.Dir(f.env["VECNET_CONFIG"]), 0o700); err != nil {
		t.Fatal(err)
	}
	cfgBytes := launcherTestRead(t, origCfg)
	if err := os.WriteFile(f.env["VECNET_CONFIG"], cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	a := &app{net: "launcher/test", ctx: context.Background(), getenv: func(k string) string { return f.env[k] }, stdout: io.Discard, stderr: io.Discard}
	p, err := a.launcherPaths()
	if err != nil {
		t.Fatal(err)
	}
	f.paths = p
	if code, _, errs := f.run(t, append(f.setup, "--write")...); code != 0 {
		t.Fatal(errs)
	}
	source := launcherTestSource(t)
	binDir := filepath.Join(base, "bin$1")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"node": "#!/bin/sh\necho v22.23.3\n", "vecnet": "#!/bin/sh\nexit 0\n", "systemctl": "#!/bin/sh\nexit 0\n"} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	f.env["PATH"] = binDir
	if code, _, errs := f.run(t, "install", "--source", source, "--vecnet-bin", filepath.Join(binDir, "vecnet"), "--write"); code != 0 {
		t.Fatal(errs)
	}
	projects, err := a.localProjects()
	if err != nil {
		t.Fatal(err)
	}
	var project string
	var art localArtifact
	for _, pr := range projects {
		for _, v := range pr.Artifacts {
			if v.Kind == "launcher-profile" {
				project, art = pr.Root, v
			}
		}
	}
	var meta launcherManaged
	if err := json.Unmarshal(launcherTestRead(t, art.Path), &meta); err != nil {
		t.Fatal(err)
	}
	meta.SourceDefault = true
	if err := os.WriteFile(art.Path, launcherManagedJSON(meta), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.registerLocalArtifactForProject(project, art.Path, "launcher-profile", art.Version, time.Now()); err != nil {
		t.Fatal(err)
	}
	art.Hash = launcherHash(launcherTestRead(t, art.Path))

	state := filepath.Join(filepath.Dir(f.paths.Manifest), "manager-test")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string]string{"active": "active", "enabled": "enabled", "dropins": "", "fragment": f.paths.Unit, "pid": strconv.Itoa(os.Getpid())} {
		if err := os.WriteFile(filepath.Join(state, name), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	launcherTestSessions(t, f, 0)
	launcherTestWatch(t, 0, 20*time.Second)
	statusPath := filepath.Join(f.paths.State, launcherStatusFile)
	script := `#!/bin/sh
state=` + shellLauncherTestQuote(state) + `
unit=` + shellLauncherTestQuote(f.paths.Unit) + `
status=` + shellLauncherTestQuote(statusPath) + `
case "$2" in
 show)
  active=$(/bin/cat "$state/active")
  printf 'LoadState=loaded\nActiveState=%s\n' "$active"
  if [ "$active" = active ]; then echo SubState=running; else echo SubState=dead; fi
  printf 'UnitFileState=%s\nFragmentPath=%s\nDropInPaths=\n' "$(/bin/cat "$state/enabled")" "$unit"
  command=$(/bin/sed -n 's/^ExecStart=//p' "$unit" | /bin/sed 's/"//g')
  node=${command%% *}
  printf 'ExecStart={ path=%s ; argv[]=%s ; ignore_errors=no ; }\n' "$node" "$command"
  if [ "$active" = active ]; then echo "MainPID=$(/bin/cat "$state/pid")"; else echo MainPID=0; fi
  echo Result=success
  echo ExecMainCode=0
  echo ExecMainStatus=0
  ;;
 daemon-reload) ;;
 restart)
  printf active > "$state/active"
  umask 077; /bin/mkdir -p "${status%/*}"
  printf '{"schema":1,"pid":%s,"process_start":"","started_at":1,"written_at":%s,"sessions":0}\n' "$(/bin/cat "$state/pid")" "$(/bin/date +%s%3N)" > "$status"
  ;;
 *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "systemctl"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	localVersion = "0.3.1"
	done, err := a.repairLauncherArtifactFor(project, art, true)
	if err != nil || done.Version != "0.3.1" {
		t.Fatalf("repair with $ in entry/config failed: %+v %v", done, err)
	}
	// Steady-state repair must also pass.
	if _, err := a.repairLauncherArtifactFor(project, done, true); err != nil {
		t.Fatalf("second repair with $ in entry/config failed: %v", err)
	}
}

// launcher install refuses Linux Node paths with characters systemd will not start,
// before writing any files.
func TestLauncherInstallRefusesUnstartableNodePaths(t *testing.T) {
	for name, dirName := range map[string]string{
		"quote":      `node"bad`,
		"apostrophe": `o'connor`,
		"backslash":  `node\bad`,
		"tab":        "node\tbad",
		"del":        "node\x7fbad",
	} {
		t.Run(name, func(t *testing.T) {
			f := newLauncherFixture(t, "launcher")
			if code, _, errs := f.run(t, append(f.setup, "--write")...); code != 0 {
				t.Fatal(errs)
			}
			source := launcherTestSource(t)
			binDir := t.TempDir()
			for binName, body := range map[string]string{"vecnet": "#!/bin/sh\nexit 0\n", "systemctl": "#!/bin/sh\nexit 0\n"} {
				if err := os.WriteFile(filepath.Join(binDir, binName), []byte(body), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			f.env["PATH"] = binDir
			badDir := filepath.Join(t.TempDir(), dirName)
			if err := os.Mkdir(badDir, 0o700); err != nil {
				t.Fatal(err)
			}
			badNode := filepath.Join(badDir, "node")
			if err := os.WriteFile(badNode, []byte("#!/bin/sh\necho v22.23.3\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			code, _, errs := f.run(t, "install", "--source", source, "--vecnet-bin", filepath.Join(binDir, "vecnet"), "--node", badNode, "--write")
			if code == 0 || !strings.Contains(errs, "systemd starts no such program") || !strings.Contains(errs, "--node") {
				t.Fatalf("expected unstartable Node refusal, got code=%d stderr=%q", code, errs)
			}
			for _, path := range []string{f.paths.Unit, f.paths.Manifest, filepath.Join(filepath.Dir(f.paths.Manifest), "managed.json"), filepath.Join(f.paths.Data, "snapshots")} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Errorf("refused install wrote %s", path)
				}
			}
		})
	}
}

// vecnet repair refuses a managed launcher whose Linux Node path has a character
// systemd will not start, says what to do, and leaves the running launcher alone.
func TestLauncherRepairRefusesUnstartableNodePaths(t *testing.T) {
	for name, dirName := range map[string]string{
		"quote":      `node"bad`,
		"apostrophe": `o'connor`,
		"backslash":  `node\bad`,
		"tab":        "node\tbad",
		"del":        "node\x7fbad",
	} {
		t.Run(name, func(t *testing.T) {
			f, a, project, art, state := launcherUpgradeFixture(t, true)
			badDir := filepath.Join(t.TempDir(), dirName)
			if err := os.Mkdir(badDir, 0o700); err != nil {
				t.Fatal(err)
			}
			badNode := filepath.Join(badDir, "node")
			if err := os.WriteFile(badNode, []byte("#!/bin/sh\necho v22.23.3\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			var meta launcherManaged
			if err := json.Unmarshal(launcherTestRead(t, art.Path), &meta); err != nil {
				t.Fatal(err)
			}
			oldNode := meta.Node
			meta.Node = badNode
			meta.Runtime.Node = badNode
			manifest := launcherManagedJSON(meta.Runtime)
			if err := os.WriteFile(f.paths.Manifest, manifest, 0o600); err != nil {
				t.Fatal(err)
			}
			meta.ManifestSHA256 = launcherHash(manifest)
			unit := strings.Replace(string(launcherTestRead(t, f.paths.Unit)), oldNode, badNode, 1)
			if err := os.WriteFile(f.paths.Unit, []byte(unit), 0o600); err != nil {
				t.Fatal(err)
			}
			meta.UnitSHA256 = launcherHash([]byte(unit))
			if err := os.WriteFile(art.Path, launcherManagedJSON(meta), 0o600); err != nil {
				t.Fatal(err)
			}
			art.Hash = launcherHash(launcherTestRead(t, art.Path))
			unitBefore := launcherTestRead(t, f.paths.Unit)
			manifestBefore := launcherTestRead(t, f.paths.Manifest)
			metaBefore := launcherTestRead(t, art.Path)
			if err := os.WriteFile(filepath.Join(state, "commands"), nil, 0o600); err != nil {
				t.Fatal(err)
			}

			_, err := a.repairLauncherArtifactFor(project, art, false)
			if err == nil || !strings.Contains(err.Error(), "systemd starts no such program") || !strings.Contains(err.Error(), "launcher install --write --start") || !strings.Contains(err.Error(), "--node /absolute/path/to/node") {
				t.Fatalf("expected refusal with recovery command, got %v", err)
			}
			if got := launcherTestCommands(t, state); got != "" {
				t.Fatalf("repair touched service manager for unstartable Node: %s", got)
			}
			if !bytes.Equal(unitBefore, launcherTestRead(t, f.paths.Unit)) || !bytes.Equal(manifestBefore, launcherTestRead(t, f.paths.Manifest)) || !bytes.Equal(metaBefore, launcherTestRead(t, art.Path)) {
				t.Fatal("repair modified files for unstartable Node")
			}
		})
	}
}

// A v0.3.0 launcher whose Node path has "$" doubled it in ExecStart. Repair accepts
// that exact v0.3.0 unit text (and nothing weaker) and upgrades it to the fixed unit.
func TestLauncherRepairAcceptsV030DollarNodeUnitExactly(t *testing.T) {
	setup := func(t *testing.T) (launcherFixture, *app, string, localArtifact, string, string) {
		t.Helper()
		localPolicyVersion(t, "0.3.0")
		f := newLauncherFixture(t, "launcher")
		if code, _, errs := f.run(t, append(f.setup, "--write")...); code != 0 {
			t.Fatal(errs)
		}
		source := launcherTestSource(t)
		binDir := filepath.Join(t.TempDir(), "n$1")
		if err := os.Mkdir(binDir, 0o700); err != nil {
			t.Fatal(err)
		}
		for name, body := range map[string]string{"node": "#!/bin/sh\necho v22.23.3\n", "vecnet": "#!/bin/sh\nexit 0\n", "systemctl": "#!/bin/sh\nexit 0\n"} {
			if err := os.WriteFile(filepath.Join(binDir, name), []byte(body), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		f.env["PATH"] = binDir
		if code, _, errs := f.run(t, "install", "--source", source, "--vecnet-bin", filepath.Join(binDir, "vecnet"), "--write"); code != 0 {
			t.Fatal(errs)
		}
		a := &app{ctx: context.Background(), getenv: func(k string) string { return f.env[k] }, stdout: io.Discard, stderr: io.Discard}
		projects, err := a.localProjects()
		if err != nil {
			t.Fatal(err)
		}
		var project string
		var art localArtifact
		for _, pr := range projects {
			for _, v := range pr.Artifacts {
				if v.Kind == "launcher-profile" {
					project, art = pr.Root, v
				}
			}
		}
		var meta launcherManaged
		if err := json.Unmarshal(launcherTestRead(t, art.Path), &meta); err != nil {
			t.Fatal(err)
		}
		// Rewrite the unit file and recorded hash to the exact text v0.3.0 wrote (doubling $ in NODE).
		currentUnit := string(launcherTestRead(t, f.paths.Unit))
		v030Unit := strings.Replace(currentUnit, `ExecStart="`+meta.Node+`"`, `ExecStart="`+strings.ReplaceAll(meta.Node, "$", "$$")+`"`, 1)
		if v030Unit == currentUnit {
			t.Fatalf("failed to build v0.3.0 unit from:\n%s", currentUnit)
		}
		if err := os.WriteFile(f.paths.Unit, []byte(v030Unit), 0o600); err != nil {
			t.Fatal(err)
		}
		meta.SourceDefault = true
		meta.UnitSHA256 = launcherHash([]byte(v030Unit))
		if err := os.WriteFile(art.Path, launcherManagedJSON(meta), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := a.registerLocalArtifactForProject(project, art.Path, "launcher-profile", art.Version, time.Now()); err != nil {
			t.Fatal(err)
		}
		art.Hash = launcherHash(launcherTestRead(t, art.Path))

		state := filepath.Join(filepath.Dir(f.paths.Manifest), "manager-test")
		if err := os.Mkdir(state, 0o700); err != nil {
			t.Fatal(err)
		}
		for name, raw := range map[string]string{"active": "inactive", "enabled": "disabled"} {
			if err := os.WriteFile(filepath.Join(state, name), []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		script := `#!/bin/sh
state=` + shellLauncherTestQuote(state) + `
unit=` + shellLauncherTestQuote(f.paths.Unit) + `
case "$2" in
 show)
  active=$(/bin/cat "$state/active")
  printf 'LoadState=loaded\nActiveState=%s\nSubState=dead\nUnitFileState=%s\nFragmentPath=%s\nDropInPaths=\n' "$active" "$(/bin/cat "$state/enabled")" "$unit"
  command=$(/bin/sed -n 's/^ExecStart=//p' "$unit" | /bin/sed 's/"//g')
  node=${command%% *}
  printf 'ExecStart={ path=%s ; argv[]=%s ; ignore_errors=no ; }\nMainPID=0\nResult=success\nExecMainCode=0\nExecMainStatus=0\n' "$node" "$command"
  ;;
 daemon-reload) ;;
 *) exit 1 ;;
esac
`
		if err := os.WriteFile(filepath.Join(binDir, "systemctl"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		localVersion = "0.3.1"
		return f, a, project, art, state, v030Unit
	}

	t.Run("exact v0.3.0 unit is upgraded", func(t *testing.T) {
		f, a, project, art, _, _ := setup(t)
		done, err := a.repairLauncherArtifactFor(project, art, true)
		if err != nil || done.Version != "0.3.1" {
			t.Fatalf("repair of exact v0.3.0 $ node unit failed: %+v %v", done, err)
		}
		upgraded := string(launcherTestRead(t, f.paths.Unit))
		if strings.Contains(upgraded, `n$$1/node`) || !strings.Contains(upgraded, `ExecStart="`+launcherTestMetaAt(t, art.Path).Node+`"`) {
			t.Fatalf("upgraded unit still doubled $ in NODE:\n%s", upgraded)
		}
		// Subsequent steady-state repair must also pass.
		if _, err := a.repairLauncherArtifactFor(project, done, true); err != nil {
			t.Fatalf("steady-state repair failed: %v", err)
		}
	})

	mutations := map[string]func(string) string{
		"extra directive":       func(u string) string { return u + "Nice=5\n" },
		"extra node option":     func(u string) string { return strings.Replace(u, " --disable-warning=", " --inspect --disable-warning=", 1) },
		"dollar doubled in env": func(u string) string { return strings.Replace(u, `n$1`, `n$$1`, 2) }, // also hits ENV_PATH
		"triple dollar in node": func(u string) string { return strings.Replace(u, `n$$1/node`, `n$$$1/node`, 1) },
	}
	for name, mutate := range mutations {
		t.Run("refuses "+name, func(t *testing.T) {
			f, a, project, art, _, v030Unit := setup(t)
			bad := mutate(v030Unit)
			if bad == v030Unit {
				t.Fatalf("mutation %q did not change unit:\n%s", name, v030Unit)
			}
			if err := os.WriteFile(f.paths.Unit, []byte(bad), 0o600); err != nil {
				t.Fatal(err)
			}
			var meta launcherManaged
			if err := json.Unmarshal(launcherTestRead(t, art.Path), &meta); err != nil {
				t.Fatal(err)
			}
			meta.UnitSHA256 = launcherHash([]byte(bad))
			if err := os.WriteFile(art.Path, launcherManagedJSON(meta), 0o600); err != nil {
				t.Fatal(err)
			}
			art.Hash = launcherHash(launcherTestRead(t, art.Path))
			_, err := a.repairLauncherArtifactFor(project, art, true)
			if err == nil || !strings.Contains(err.Error(), "the recorded launcher service is not what this version writes for it") {
				t.Fatalf("refuses %s: got err=%v, want launcherValidateSoftwareWith refusal", name, err)
			}
		})
	}

	setupSuperseded := func(t *testing.T, mutate func(string) string) (launcherFixture, *app, string, localArtifact, launcherManaged, []byte) {
		t.Helper()
		f, a, project, art, _, _ := setup(t)
		oldRaw := launcherTestRead(t, art.Path)
		oldManifest := launcherTestRead(t, f.paths.Manifest)
		oldUnit := launcherTestRead(t, f.paths.Unit)
		var oldMeta launcherManaged
		if err := json.Unmarshal(oldRaw, &oldMeta); err != nil {
			t.Fatal(err)
		}
		// Stage a distinct snapshot for the interrupted v0.3.0 upgrade so the
		// unit on disk runs next.Runtime.Entry, not oldMeta.Runtime.Entry.
		template := launcherTestRead(t, filepath.Join(oldMeta.Runtime.Snapshot, "connectors/launcher/systemd/vecnet-launcher-profile.service.in"))
		nextSnap := filepath.Join(oldMeta.DataPath, "snapshots", strings.Repeat("b", 64))
		tmplPath := filepath.Join(nextSnap, "connectors/launcher/systemd/vecnet-launcher-profile.service.in")
		if err := os.MkdirAll(filepath.Dir(tmplPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(tmplPath, template, 0o600); err != nil {
			t.Fatal(err)
		}
		nextMeta := oldMeta
		nextMeta.Version = "0.3.0"
		nextMeta.BinarySHA256 = strings.Repeat("c", 64)
		nextMeta.Runtime = launcherRuntime(nextMeta, nextSnap)
		nextManifest := launcherManagedJSON(nextMeta.Runtime)
		nextMeta.ManifestSHA256 = launcherHash(nextManifest)
		v030NewUnit, err := launcherUnitWith(template, nextMeta.Runtime, nextMeta.ConfigPath, nextMeta.VecnetConfig, nextMeta.Home, nextMeta.Path, true)
		if err != nil {
			t.Fatal(err)
		}
		newUnit := v030NewUnit
		if mutate != nil {
			newUnit = mutate(v030NewUnit)
			if newUnit == v030NewUnit {
				t.Fatalf("mutation did not change superseded v0.3.0 unit:\n%s", v030NewUnit)
			}
		}
		nextMeta.UnitSHA256 = launcherHash([]byte(newUnit))
		nextRaw := launcherManagedJSON(nextMeta)
		intent := launcherRepairIntent{
			Schema:      1,
			OldMetadata: oldRaw,
			NewMetadata: nextRaw,
			OldManifest: oldManifest,
			NewManifest: nextManifest,
			OldUnit:     oldUnit,
			NewUnit:     []byte(newUnit),
			WasActive:   false,
			Enabled:     "disabled",
		}
		intent.Checksum = intent.checksum()
		if err := os.WriteFile(filepath.Join(filepath.Dir(art.Path), "repair-pending.json"), launcherManagedJSON(intent), 0o600); err != nil {
			t.Fatal(err)
		}
		// Simulate v0.3.0 having published the new unit and manifest before stopping.
		if err := os.WriteFile(f.paths.Unit, []byte(newUnit), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.paths.Manifest, nextManifest, 0o600); err != nil {
			t.Fatal(err)
		}
		return f, a, project, art, nextMeta, []byte(newUnit)
	}

	t.Run("superseded repair-pending exact v0.3.0 unit is upgraded", func(t *testing.T) {
		f, a, project, art, nextMeta, newUnit := setupSuperseded(t, nil)
		if !launcherIsV030DollarUnit(nextMeta, newUnit) {
			t.Fatal("launcherIsV030DollarUnit rejected exact v0.3.0 unit")
		}
		done, err := a.repairLauncherArtifactFor(project, art, true)
		if err != nil || done.Version != "0.3.1" {
			t.Fatalf("superseded repair of exact v0.3.0 $ node unit failed: %+v %v", done, err)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(art.Path), "repair-pending.json")); !os.IsNotExist(err) {
			t.Fatalf("repair-pending.json remained: %v", err)
		}
		upgraded := string(launcherTestRead(t, f.paths.Unit))
		if strings.Contains(upgraded, `n$$1/node`) || !strings.Contains(upgraded, `ExecStart="`+launcherTestMetaAt(t, art.Path).Node+`"`) {
			t.Fatalf("upgraded unit still doubled $ in NODE:\n%s", upgraded)
		}
		if _, err := a.repairLauncherArtifactFor(project, done, true); err != nil {
			t.Fatalf("steady-state repair after superseded upgrade failed: %v", err)
		}
	})

	for name, mutate := range mutations {
		t.Run("superseded repair-pending refuses "+name, func(t *testing.T) {
			_, a, project, art, nextMeta, newUnit := setupSuperseded(t, mutate)
			if launcherIsV030DollarUnit(nextMeta, newUnit) {
				t.Fatalf("launcherIsV030DollarUnit accepted mutated unit (%s)", name)
			}
			_, err := a.repairLauncherArtifactFor(project, art, true)
			if err == nil || !strings.Contains(err.Error(), "the launcher service runs another program than the pending repair knows") {
				t.Fatalf("superseded refuses %s: got err=%v, want pending-program refusal", name, err)
			}
		})
	}
}

// launcherPruneBinaries reads the profiles directory directly instead of globbing
// a user path, so glob metacharacters like "[1]" or "[a" do not hide other
// profiles' pending upgrades; when the directory cannot be read, nothing is deleted.
func TestLauncherPruneBinariesWithGlobMetacharAndUnreadableDir(t *testing.T) {
	setup := func(t *testing.T, parentName string) (meta launcherManaged, profilesDir, pendingHash, garbageHash, newestHash string) {
		t.Helper()
		base := t.TempDir()
		unitsDir := filepath.Join(base, "units")
		profilesDir = filepath.Join(base, parentName, "launcher")
		profA := filepath.Join(profilesDir, "p-aaaaaaaaaaaaaaaa")
		profB := filepath.Join(profilesDir, "p-bbbbbbbbbbbbbbbb")
		dataDir := filepath.Join(base, "data")
		binDir := filepath.Join(dataDir, "bin")
		for _, d := range []string{unitsDir, profA, profB, binDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		pendingHash = strings.Repeat("a", 64)
		garbageHash = strings.Repeat("b", 64)
		newestHash = strings.Repeat("c", 64)
		oldTime := time.Now().Add(-48 * time.Hour)
		newerOldTime := time.Now().Add(-36 * time.Hour)
		for _, item := range []struct {
			hash string
			when time.Time
		}{
			{pendingHash, oldTime},
			{garbageHash, oldTime},
			{newestHash, newerOldTime},
		} {
			d := filepath.Join(binDir, item.hash)
			if err := os.Mkdir(d, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(d, "vecnet"), []byte("x"), 0o500); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(d, item.when, item.when); err != nil {
				t.Fatal(err)
			}
		}
		intent := launcherRepairIntent{
			Schema:  2,
			NewUnit: []byte("Environment=\"VECNET_BIN=" + filepath.Join(binDir, pendingHash, "vecnet") + "\"\n"),
		}
		if err := os.WriteFile(filepath.Join(profA, "repair-pending.json"), launcherManagedJSON(intent), 0o600); err != nil {
			t.Fatal(err)
		}
		meta = launcherManaged{
			ConfigPath: filepath.Join(profB, "config.json"),
			UnitPath:   filepath.Join(unitsDir, "vecnet-launcher-p-bbbbbbbbbbbbbbbb.service"),
			DataPath:   dataDir,
		}
		return meta, profilesDir, pendingHash, garbageHash, newestHash
	}

	for _, dirName := range []string{"cfg[1]", "cfg[a"} {
		t.Run(dirName, func(t *testing.T) {
			meta, _, pendingHash, garbageHash, newestHash := setup(t, dirName)
			launcherPruneBinaries(t.Context(), meta, "")
			if _, err := os.Stat(filepath.Join(meta.DataPath, "bin", pendingHash)); err != nil {
				t.Fatalf("pending binary was deleted under %s: %v", dirName, err)
			}
			if _, err := os.Stat(filepath.Join(meta.DataPath, "bin", newestHash)); err != nil {
				t.Fatalf("newest unreferenced binary was deleted under %s: %v", dirName, err)
			}
			if _, err := os.Stat(filepath.Join(meta.DataPath, "bin", garbageHash)); !os.IsNotExist(err) {
				t.Fatalf("stale unreferenced binary was not pruned under %s: err=%v", dirName, err)
			}
		})
	}

	t.Run("unreadable profiles dir deletes nothing", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses chmod 0000")
		}
		meta, profilesDir, pendingHash, garbageHash, _ := setup(t, "plain")
		if err := os.Chmod(profilesDir, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(profilesDir, 0o700) })
		launcherPruneBinaries(t.Context(), meta, "")
		for _, h := range []string{pendingHash, garbageHash} {
			if _, err := os.Stat(filepath.Join(meta.DataPath, "bin", h)); err != nil {
				t.Fatalf("deleted %s when profiles dir could not be read: %v", h, err)
			}
		}
	})
}
