package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/localruntime"
)

func launcherRepairFixture(t *testing.T, active bool) (launcherFixture, *app, string, localArtifact, string) {
	t.Helper()
	f, _, log := launcherInstalledFixture(t)
	a := &app{ctx: context.Background(), getenv: func(k string) string { return f.env[k] }, stdout: io.Discard, stderr: io.Discard}
	projects, err := a.localProjects()
	if err != nil {
		t.Fatal(err)
	}
	var project string
	var art localArtifact
	for _, p := range projects {
		for _, v := range p.Artifacts {
			if v.Kind == "launcher-profile" {
				project = p.Root
				art = v
			}
		}
	}
	if project == "" {
		t.Fatal("fixture not registered")
	}
	// The small fixture source stands in for a previous normally discovered
	// bundled release. Record that normal selection explicitly in ownership
	// evidence; the installer tests separately cover real selector recording.
	var fixtureMeta launcherManaged
	if err := json.Unmarshal(launcherTestRead(t, art.Path), &fixtureMeta); err != nil {
		t.Fatal(err)
	}
	fixtureMeta.SourceDefault = true
	if err := os.WriteFile(art.Path, launcherManagedJSON(fixtureMeta), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := a.registerLocalArtifactForProject(project, art.Path, "launcher-profile", art.Version, time.Now()); err != nil {
		t.Fatal(err)
	}
	art.Hash = launcherHash(launcherTestRead(t, art.Path))

	state := filepath.Join(filepath.Dir(f.paths.Manifest), "manager-test")
	log = filepath.Join(state, "commands")
	if err = os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	value := "inactive"
	if active {
		value = "active"
	}
	for name, raw := range map[string]string{"active": value, "enabled": "disabled", "dropins": "", "fragment": f.paths.Unit, "pid": strconv.Itoa(os.Getpid())} {
		if err = os.WriteFile(filepath.Join(state, name), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// This replaces only the external systemd boundary. All ownership, CAS,
	// snapshots, staging and durable publications execute against real files.
	if active {
		launcherTestSessions(t, f, 0)
	}
	launcherTestWatch(t, 0, 20*time.Second)
	script := fmt.Sprintf(`#!/bin/sh
state=%s
unit=%s
manifest=%s
status=%s
printf '%%s\n' "$*" >> %s
case "$2" in
 show)
  if [ -f "$state/uncertain" ]; then exit 1; fi
  active=$(/bin/cat "$state/active")
  printf 'LoadState=loaded\nActiveState=%%s\n' "$active"
  if [ "$active" = active ]; then echo SubState=running; elif [ "$active" = failed ]; then echo SubState=failed; elif [ "$active" = activating ]; then echo SubState=auto-restart; else echo SubState=dead; fi
  printf 'UnitFileState=%%s\nFragmentPath=%%s\nDropInPaths=%%s\n' "$(/bin/cat "$state/enabled")" "$(/bin/cat "$state/fragment")" "$(/bin/cat "$state/dropins")"
  command=$(/bin/sed -n 's/^ExecStart=//p' "$unit" | /bin/sed 's/"//g')
  node=${command%%%% *}
  printf 'ExecStart={ path=%%s ; argv[]=%%s ; ignore_errors=no ; }\n' "$node" "$command"
  if [ "$active" = active ]; then echo "MainPID=$(/bin/cat "$state/pid")"; else echo MainPID=0; fi
  if [ -f "$state/result" ]; then echo "Result=$(/bin/cat "$state/result")"; else echo Result=success; fi
  if [ -f "$state/exec_code" ]; then echo "ExecMainCode=$(/bin/cat "$state/exec_code")"; else echo ExecMainCode=0; fi
  if [ -f "$state/exec_status" ]; then echo "ExecMainStatus=$(/bin/cat "$state/exec_status")"; else echo ExecMainStatus=0; fi
  if [ -f "$state/on-show" ]; then . "$state/on-show"; fi
  ;;
 daemon-reload) if [ -f "$state/on-reload" ]; then . "$state/on-reload"; fi; if [ -f "$state/fail-reload" ]; then exit 1; fi ;;
 restart) if [ -f "$state/fail-restart" ]; then if [ -s "$state/fail-restart" ]; then /bin/cat "$state/fail-restart" >&2; fi; if [ -f "$state/fail-restart-active" ]; then /bin/cat "$state/fail-restart-active" > "$state/active"; else printf failed > "$state/active"; fi; exit 1; fi
  if [ "$(/bin/cat "$state/active")" = failed ]; then
   res=""; if [ -f "$state/result" ]; then res=$(/bin/cat "$state/result"); fi
   code=0; if [ -f "$state/exec_code" ]; then code=$(/bin/cat "$state/exec_code"); fi
   st=0; if [ -f "$state/exec_status" ]; then st=$(/bin/cat "$state/exec_status"); fi
   if [ "$res" = start-limit-hit ] || { [ "$res" = exit-code ] && [ "$code" = 1 ] && [ "$st" != 0 ] && [ "$st" != 3 ]; }; then
    echo "Job for $3 failed because start of the service was attempted too often." >&2
    exit 1
   fi
  fi
  printf active > "$state/active"
  if [ -f "$state/on-restart" ]; then . "$state/on-restart"; else
   umask 077; /bin/mkdir -p "${status%%/*}"
   printf '{"schema":1,"pid":%%s,"process_start":"","started_at":1,"written_at":%%s,"sessions":0}\n' "$(/bin/cat "$state/pid")" "$(/bin/date +%%s%%3N)" > "$status"
  fi ;;
 reset-failed) if [ -f "$state/fail-reset" ]; then exit 1; fi
  if [ "$(/bin/cat "$state/active")" = failed ]; then
   printf inactive > "$state/active"
   printf success > "$state/result"
   printf 0 > "$state/exec_code"
   printf 0 > "$state/exec_status"
  fi ;;
 *) exit 1 ;;
esac
`, shellLauncherTestQuote(state), shellLauncherTestQuote(f.paths.Unit), shellLauncherTestQuote(f.paths.Manifest), shellLauncherTestQuote(filepath.Join(f.paths.State, launcherStatusFile)), shellLauncherTestQuote(log))
	if err = os.WriteFile(filepath.Join(f.env["PATH"], "systemctl"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(log, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return f, a, project, art, state
}

// launcherTestWatch sets how long a restarted launcher is watched.
func launcherTestWatch(t *testing.T, settle, limit time.Duration) {
	t.Helper()
	oldSettle, oldLimit, oldPoll := launcherSettle, launcherUpLimit, launcherUpPoll
	launcherSettle, launcherUpLimit, launcherUpPoll = settle, limit, 20*time.Millisecond
	t.Cleanup(func() { launcherSettle, launcherUpLimit, launcherUpPoll = oldSettle, oldLimit, oldPoll })
}

// launcherTestSessions has this process be the running launcher, with n sessions.
func launcherTestSessions(t *testing.T, f launcherFixture, n int) {
	t.Helper()
	if err := os.MkdirAll(f.paths.State, 0o700); err != nil {
		t.Fatal(err)
	}
	status := launcherSessions{Schema: 1, PID: os.Getpid(), ProcessStart: procStart(os.Getpid()), WrittenAt: time.Now().UnixMilli(), Sessions: n}
	if err := os.WriteFile(filepath.Join(f.paths.State, launcherStatusFile), launcherManagedJSON(status), 0o600); err != nil {
		t.Fatal(err)
	}
}
func shellLauncherTestQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
func launcherTestRead(t *testing.T, path string) []byte {
	t.Helper()
	raw, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	return raw
}

// Starting stopped services or omitting active restarts breaks the user's intent.
func TestLauncherManagedRepairPreservesServiceIntent(t *testing.T) {
	for _, active := range []bool{false, true} {
		t.Run(fmt.Sprint(active), func(t *testing.T) {
			f, a, project, art, state := launcherRepairFixture(t, active)
			if active {
				if err := os.WriteFile(filepath.Join(state, "enabled"), []byte("enabled"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.MkdirAll(f.paths.State, 0o700); err != nil {
				t.Fatal(err)
			}
			sentinel := filepath.Join(f.paths.State, "jobs.json")
			if err := os.WriteFile(sentinel, []byte("existing jobs/authority sentinel"), 0o600); err != nil {
				t.Fatal(err)
			}
			protected := map[string][]byte{}
			for _, path := range []string{sentinel, f.env["VECNET_CONFIG"], filepath.Join(f.setup[len(f.setup)-1], "config.toml")} {
				protected[path] = launcherTestRead(t, path)
			}
			config := launcherTestRead(t, f.paths.Config)
			credential := launcherTestRead(t, f.paths.Credential)
			registryBefore, err := a.localProjects()
			if err != nil {
				t.Fatal(err)
			}
			done, err := a.repairLauncherArtifact(project, art)
			if err != nil {
				t.Fatal(err)
			}
			if done.Hash == art.Hash || done.Version == "" {
				t.Fatalf("not refreshed: %+v", done)
			}
			var manifest launcherInstall
			if err = json.Unmarshal(launcherTestRead(t, f.paths.Manifest), &manifest); err != nil {
				t.Fatal(err)
			}
			if manifest.Source != "embedded" || manifest.VecnetBin == art.Path {
				t.Fatalf("not upgraded: %+v", manifest)
			}
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(launcherTestRead(t, manifest.VecnetBin), launcherTestRead(t, executable)) {
				t.Fatal("private CLI differs from repairing executable")
			}
			info, err := os.Stat(manifest.VecnetBin)
			if err != nil || info.Mode().Perm() != 0o500 {
				t.Fatalf("private CLI permissions: %v %v", info, err)
			}
			log := string(launcherTestRead(t, filepath.Join(state, "commands")))
			if strings.Contains(log, "--user restart ") != active {
				t.Fatalf("restart intent mismatch: %s", log)
			}
			if strings.Contains(log, "--user enable ") || strings.Contains(log, "--user disable ") {
				t.Fatal("changed enablement")
			}
			// Repair must not race MAIN's registry CAS by updating it itself.
			after, err := a.localProjects()
			if err != nil {
				t.Fatal(err)
			}
			beforeJSON, _ := json.Marshal(registryBefore)
			afterJSON, _ := json.Marshal(after)
			if !bytes.Equal(beforeJSON, afterJSON) {
				t.Fatal("repair mutated registry")
			}
			if !bytes.Equal(config, launcherTestRead(t, f.paths.Config)) || !bytes.Equal(credential, launcherTestRead(t, f.paths.Credential)) {
				t.Fatal("repair mutated config/credential")
			}
			for path, before := range protected {
				if !bytes.Equal(before, launcherTestRead(t, path)) {
					t.Fatalf("mutated unrelated state %s", path)
				}
			}
			// Both current and stale project artifacts must converge without publication.
			os.WriteFile(filepath.Join(state, "commands"), nil, 0o600)
			unitInfo, _ := os.Stat(f.paths.Unit)
			manifestInfo, _ := os.Stat(f.paths.Manifest)
			metaInfo, _ := os.Stat(art.Path)
			before := launcherTestRead(t, f.paths.Manifest)
			again, err := a.repairLauncherArtifact(project, art)
			if err != nil || again.Hash != done.Hash {
				t.Fatalf("stale root convergence: %+v %v", again, err)
			}
			if _, err = a.repairLauncherArtifact(project, done); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, launcherTestRead(t, f.paths.Manifest)) {
				t.Fatal("no-op rewrote manifest")
			}
			for path, info := range map[string]os.FileInfo{f.paths.Unit: unitInfo, f.paths.Manifest: manifestInfo, art.Path: metaInfo} {
				after, e := os.Stat(path)
				if e != nil || !os.SameFile(info, after) {
					t.Fatalf("no-op replaced %s", path)
				}
			}
			if log := string(launcherTestRead(t, filepath.Join(state, "commands"))); strings.Contains(log, "daemon-reload") || strings.Contains(log, "restart") {
				t.Fatalf("no-op changed manager: %s", log)
			}
		})
	}
}

func TestLauncherManagedRepairRefusesDrift(t *testing.T) {
	for _, kind := range []string{"unit", "config", "manifest", "metadata", "snapshot", "dropins", "fragment", "uncertain", "binary", "wrong-root"} {
		t.Run(kind, func(t *testing.T) {
			f, a, project, art, state := launcherRepairFixture(t, true)
			var manifest launcherInstall
			json.Unmarshal(launcherTestRead(t, f.paths.Manifest), &manifest)
			switch kind {
			case "unit":
				os.WriteFile(f.paths.Unit, []byte("custom unit\n"), 0o600)
			case "config":
				file, _ := os.OpenFile(f.paths.Config, os.O_APPEND|os.O_WRONLY, 0)
				file.WriteString(" ")
				file.Close()
			case "manifest":
				os.WriteFile(f.paths.Manifest, []byte("{}"), 0o600)
			case "metadata":
				os.WriteFile(art.Path, []byte("{}"), 0o600)
			case "snapshot":
				os.WriteFile(manifest.Entry, []byte("custom\n"), 0o600)
			case "dropins":
				os.WriteFile(filepath.Join(state, "dropins"), []byte("/custom.conf"), 0o600)
			case "fragment":
				os.WriteFile(filepath.Join(state, "fragment"), []byte("/custom.service"), 0o600)
			case "uncertain":
				os.WriteFile(filepath.Join(state, "uncertain"), nil, 0o600)
			case "binary":
				os.WriteFile(manifest.VecnetBin, []byte("custom binary"), 0o700)
			case "wrong-root":
				project = filepath.Dir(project)
			}
			beforeUnit := launcherTestRead(t, f.paths.Unit)
			beforeManifest := launcherTestRead(t, f.paths.Manifest)
			beforeMeta := launcherTestRead(t, art.Path)
			if _, err := a.repairLauncherArtifact(project, art); err == nil {
				t.Fatal("accepted drift")
			}
			if !bytes.Equal(beforeUnit, launcherTestRead(t, f.paths.Unit)) || !bytes.Equal(beforeManifest, launcherTestRead(t, f.paths.Manifest)) || !bytes.Equal(beforeMeta, launcherTestRead(t, art.Path)) {
				t.Fatal("drift refusal mutated publication")
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(art.Path), "repair-pending.json")); !os.IsNotExist(err) {
				t.Fatalf("drift created intent: %v", err)
			}
		})
	}
}

// launcherUnrecordedRepair leaves what vecnet 0.2.8 left when its repair moved
// the launcher but could not finish the project: a newer generation on disk, its
// receipt, and an inventory row that still has the generation before it.
func launcherUnrecordedRepair(t *testing.T, active bool) (launcherFixture, *app, string, localArtifact, string) {
	t.Helper()
	localPolicyVersion(t, "0.2.7")
	f, a, project, art, state := launcherRepairFixture(t, active)
	localVersion = "0.2.8"
	if _, err := a.repairLauncherArtifact(project, art); err != nil {
		t.Fatal(err)
	}
	if art.Hash == launcherHash(launcherTestRead(t, art.Path)) {
		t.Fatal("the fixture did not move the launcher")
	}
	localVersion = "0.3.0"
	if err := os.WriteFile(filepath.Join(state, "commands"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return f, a, project, art, state
}

// A launcher that nothing can upgrade stays on the release whose bugs the
// upgrade is for.
func TestLauncherRepairUpgradesAGenerationMissingFromTheInventory(t *testing.T) {
	for _, background := range []bool{false, true} {
		t.Run(fmt.Sprintf("background=%t", background), func(t *testing.T) {
			active := background
			_, a, project, art, state := launcherUnrecordedRepair(t, active)
			between := launcherTestRead(t, art.Path)
			done, err := a.repairLauncherArtifactFor(project, art, background)
			if err != nil {
				t.Fatal(err)
			}
			raw := launcherTestRead(t, art.Path)
			var meta launcherManaged
			if err := json.Unmarshal(raw, &meta); err != nil {
				t.Fatal(err)
			}
			if meta.Version != "0.3.0" || done.Version != "0.3.0" || done.Hash != launcherHash(raw) {
				t.Fatalf("not upgraded: %s, %+v", meta.Version, done)
			}
			if strings.Contains(string(launcherTestRead(t, filepath.Join(state, "commands"))), "--user restart ") != active {
				t.Fatal("the upgrade did not keep the service as it was")
			}
			history := filepath.Join(filepath.Dir(art.Path), "repair-history")
			if !bytes.Equal(between, launcherTestRead(t, filepath.Join(history, launcherHash(between)+".json"))) {
				t.Fatal("no receipt of the replaced generation")
			}
		})
	}
}

// Only what a repair itself replaces may differ from the recorded generation.
func TestLauncherRepairRefusesAnUnrecordedChange(t *testing.T) {
	f, a, project, art, state := launcherUnrecordedRepair(t, true)
	repaired := launcherTestRead(t, art.Path)
	for name, change := range map[string]func(*launcherManaged){
		"node":          func(m *launcherManaged) { m.Node = "/usr/bin/other"; m.Runtime.Node = m.Node },
		"path":          func(m *launcherManaged) { m.Path += ":/opt/bin" },
		"config":        func(m *launcherManaged) { m.ConfigSHA256 = strings.Repeat("a", 64) },
		"projects":      func(m *launcherManaged) { m.ProjectRoots = append(m.ProjectRoots, "/zzz") },
		"source choice": func(m *launcherManaged) { m.SourceDefault = false },
		"cli choice":    func(m *launcherManaged) { m.PublicBinDefault = !m.PublicBinDefault },
		"public cli":    func(m *launcherManaged) { m.PublicBin = "/usr/bin/other" },
		"source":        func(m *launcherManaged) { m.Source = "/other" },
		"own runtime":   func(m *launcherManaged) { m.Runtime.Source = "/other" },
		"public binary": func(m *launcherManaged) { m.Runtime.VecnetBin = m.PublicBin },
	} {
		t.Run(name, func(t *testing.T) {
			var meta launcherManaged
			if err := json.Unmarshal(repaired, &meta); err != nil {
				t.Fatal(err)
			}
			change(&meta)
			raw := launcherManagedJSON(meta)
			if err := os.WriteFile(art.Path, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			unit, manifest := launcherTestRead(t, f.paths.Unit), launcherTestRead(t, f.paths.Manifest)
			_, err := a.repairLauncherArtifact(project, art)
			if err == nil || !strings.Contains(err.Error(), "managed metadata differs from verified target") {
				t.Fatalf("accepted a change that no repair makes: %v", err)
			}
			if !strings.Contains(err.Error(), "launcher install --write") {
				t.Fatalf("no way out named: %v", err)
			}
			if !bytes.Equal(raw, launcherTestRead(t, art.Path)) || !bytes.Equal(unit, launcherTestRead(t, f.paths.Unit)) || !bytes.Equal(manifest, launcherTestRead(t, f.paths.Manifest)) {
				t.Fatal("the refusal changed a file")
			}
			if len(launcherTestRead(t, filepath.Join(state, "commands"))) != 0 {
				t.Fatal("the refusal asked the service manager")
			}
		})
	}
}

// What is on disk is still checked against the generation that is found there.
func TestLauncherRepairChecksAnUnrecordedGeneration(t *testing.T) {
	f, a, project, art, state := launcherUnrecordedRepair(t, true)
	raw := launcherTestRead(t, art.Path)
	var meta launcherManaged
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"unit", "manifest", "config", "snapshot", "binary", "dropins"} {
		t.Run(kind, func(t *testing.T) {
			path := map[string]string{"unit": f.paths.Unit, "manifest": f.paths.Manifest, "config": f.paths.Config, "snapshot": meta.Runtime.Entry, "binary": meta.Runtime.VecnetBin, "dropins": filepath.Join(state, "dropins")}[kind]
			before := launcherTestRead(t, path)
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			write := func(raw []byte) {
				t.Helper()
				if err := errors.Join(os.Chmod(path, 0o700), os.WriteFile(path, raw, 0o700), os.Chmod(path, info.Mode())); err != nil {
					t.Fatal(err)
				}
			}
			write([]byte("changed by hand\n"))
			defer write(before)
			if _, err := a.repairLauncherArtifact(project, art); err == nil {
				t.Fatal("replaced a customized launcher")
			}
			if !bytes.Equal(raw, launcherTestRead(t, art.Path)) || string(launcherTestRead(t, path)) != "changed by hand\n" {
				t.Fatal("the refusal changed a file")
			}
		})
	}
}

// An older copy of vecnet must not take the launcher back by the same way.
func TestLauncherAutomaticRepairKeepsANewerUnrecordedGeneration(t *testing.T) {
	_, a, project, art, _ := launcherUnrecordedRepair(t, true)
	raw := launcherTestRead(t, art.Path)
	localVersion = "0.2.7"
	kept, err := a.repairLauncherArtifactFor(project, art, true)
	if err != errLauncherKept {
		t.Fatalf("automatic repair by an older release: %v", err)
	}
	if kept.Version != "0.2.8" || kept.Hash != launcherHash(raw) {
		t.Fatalf("the record names another launcher: %+v", kept)
	}
	if !bytes.Equal(raw, launcherTestRead(t, art.Path)) {
		t.Fatal("an older release replaced the launcher")
	}
	// The inventory gets that launcher too, or the next release meets the old row.
	if _, _, err := a.repairRegisteredProjects(nil, true); err != nil {
		t.Fatal(err)
	}
	projects, err := a.localProjects()
	if err != nil {
		t.Fatal(err)
	}
	if len(projects) != 1 || len(projects[0].Artifacts) != 1 || projects[0].Artifacts[0].Hash != launcherHash(raw) || projects[0].Artifacts[0].Version != "0.2.8" {
		t.Fatalf("recorded %+v", projects)
	}
}

// A crash of 0.2.8 or of this repair in the middle is finished by the next one.
func TestLauncherRepairResumesFromAnUnrecordedGeneration(t *testing.T) {
	for _, failure := range []string{"fail-reload", "fail-restart"} {
		t.Run(failure, func(t *testing.T) {
			_, a, project, art, state := launcherUnrecordedRepair(t, true)
			if err := os.WriteFile(filepath.Join(state, failure), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := a.repairLauncherArtifact(project, art); err == nil {
				t.Fatal("a failed service manager counted as done")
			}
			if err := os.Remove(filepath.Join(state, failure)); err != nil {
				t.Fatal(err)
			}
			done, err := a.repairLauncherArtifact(project, art)
			if err != nil {
				t.Fatal(err)
			}
			if done.Version != "0.3.0" || done.Hash != launcherHash(launcherTestRead(t, art.Path)) || string(launcherTestRead(t, filepath.Join(state, "active"))) != "active" {
				t.Fatalf("not finished: %+v", done)
			}
		})
	}
}

// A restart that failed must not block every later release, and the command that
// the refusal names must end it.
func TestLauncherInstallEndsAPendingRepairOfAnotherVersion(t *testing.T) {
	for _, active := range []bool{true, false} {
		t.Run(fmt.Sprintf("active=%t", active), func(t *testing.T) {
			localPolicyVersion(t, "0.2.8")
			f, a, project, art, state := launcherRepairFixture(t, active)
			failure := filepath.Join(state, map[bool]string{true: "fail-restart", false: "fail-reload"}[active])
			if err := os.WriteFile(failure, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := a.repairLauncherArtifact(project, art); err == nil {
				t.Fatal("a failed service manager counted as done")
			}
			if err := os.Remove(failure); err != nil {
				t.Fatal(err)
			}
			localVersion = "0.3.0"
			command := []string{"install", "--write"}
			if active {
				command = append(command, "--start")
			}
			unit := launcherTestRead(t, f.paths.Unit)
			if err := os.WriteFile(f.paths.Unit, append(unit, "# by hand\n"...), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := a.repairLauncherArtifact(project, art)
			if err == nil || !strings.Contains(err.Error(), "run vecnet --net 'launcher/test' launcher "+strings.Join(command, " ")) || strings.Contains(err.Error(), "--start") != active {
				t.Fatalf("no way out named: %v", err)
			}
			if code, _, errs := f.run(t, command...); code != 0 {
				t.Fatal(errs)
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(art.Path), "repair-pending.json")); !os.IsNotExist(err) {
				t.Fatalf("the reinstall left the pending repair: %v", err)
			}
			if err := a.repairLocalProjectsAfterRuntime(nil); err != nil {
				t.Fatalf("repair after the reinstall: %v", err)
			}
			var meta launcherManaged
			if err := json.Unmarshal(launcherTestRead(t, art.Path), &meta); err != nil {
				t.Fatal(err)
			}
			if got := string(launcherTestRead(t, filepath.Join(state, "active"))); meta.Version != "0.3.0" || got != map[bool]string{true: "active", false: "inactive"}[active] {
				t.Fatalf("launcher %s is %s", meta.Version, got)
			}
		})
	}
}

// launcherFailedUpgrade leaves an upgrade to 0.2.9 whose restart failed, of a
// launcher that 0.2.8 installed, and runs 0.3.0 from then on. The unit of 0.2.9
// differs from both others, as with a real program of its own.
func launcherFailedUpgrade(t *testing.T, active bool) (launcherFixture, *app, string, localArtifact, string, launcherRepairIntent) {
	t.Helper()
	localPolicyVersion(t, "0.2.8")
	f, a, project, art, state := launcherRepairFixture(t, active)
	failure := filepath.Join(state, map[bool]string{true: "fail-restart", false: "fail-reload"}[active])
	if err := os.WriteFile(failure, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	launcherTestBinary(t, []byte("the program of 0.2.9"))
	localVersion = "0.2.9"
	if _, err := a.repairLauncherArtifact(project, art); err == nil {
		t.Fatal("a failed service manager counted as done")
	}
	if err := os.Remove(failure); err != nil {
		t.Fatal(err)
	}
	launcherTestBinary(t, []byte("the program of 0.3.0"))
	localVersion = "0.3.0"
	var intent launcherRepairIntent
	if err := json.Unmarshal(launcherTestRead(t, filepath.Join(filepath.Dir(art.Path), "repair-pending.json")), &intent); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(intent.NewUnit, intent.OldUnit) || !bytes.Equal(intent.NewUnit, launcherTestRead(t, f.paths.Unit)) {
		t.Fatal("the failed upgrade published no unit of its own")
	}
	return f, a, project, art, state, intent
}

// launcherTestBinary has the running CLI be a program with these bytes.
func launcherTestBinary(t *testing.T, raw []byte) {
	t.Helper()
	previous := launcherCurrentBinary
	launcherCurrentBinary = func() ([]byte, error) { return raw, nil }
	t.Cleanup(func() { launcherCurrentBinary = previous })
}

// The release that repairs a broken one must not be kept out by it.
func TestLauncherRepairSupersedesAFailedUpgrade(t *testing.T) {
	for _, active := range []bool{true, false} {
		for _, automatic := range []bool{true, false} {
			t.Run(fmt.Sprintf("active=%t automatic=%t", active, automatic), func(t *testing.T) {
				f, a, project, art, state, _ := launcherFailedUpgrade(t, active)
				original := launcherTestRead(t, art.Path)
				done, err := a.repairLauncherArtifactFor(project, art, automatic)
				if err != nil {
					t.Fatal(err)
				}
				meta := launcherTestMetaAt(t, art.Path)
				if meta.Version != "0.3.0" || done.Version != "0.3.0" || done.Hash != launcherHash(launcherTestRead(t, art.Path)) {
					t.Fatalf("not upgraded: %s %+v", meta.Version, done)
				}
				if got := string(launcherTestRead(t, filepath.Join(state, "active"))); got != map[bool]string{true: "active", false: "inactive"}[active] {
					t.Fatalf("the launcher is %s", got)
				}
				if launcherHash(launcherTestRead(t, f.paths.Unit)) != meta.UnitSHA256 || launcherHash(launcherTestRead(t, f.paths.Manifest)) != meta.ManifestSHA256 {
					t.Fatal("the published files are not those of the record")
				}
				dir := filepath.Dir(art.Path)
				if _, err := os.Stat(filepath.Join(dir, "repair-pending.json")); !os.IsNotExist(err) {
					t.Fatalf("the failed upgrade is still pending: %v", err)
				}
				if !bytes.Equal(original, launcherTestRead(t, filepath.Join(dir, "repair-history", launcherHash(original)+".json"))) {
					t.Fatal("no receipt of the generation that was replaced")
				}
				if _, err := a.repairLauncherArtifact(project, done); err != nil {
					t.Fatalf("the next repair: %v", err)
				}
			})
		}
	}
}

// A release that repairs a broken launcher always has other launcher files.
func TestLauncherRepairSupersedesOtherLauncherFiles(t *testing.T) {
	const main = "connectors/launcher/src/main.ts"
	for name, change := range map[string]func(map[string][]byte){
		"one changed":   func(files map[string][]byte) { files[main] = append([]byte("// 0.2.9\n"), files[main]...) },
		"one file more": func(files map[string][]byte) { files["connectors/launcher/src/added.ts"] = []byte("export {};\n") },
		"one file less": func(files map[string][]byte) { delete(files, "connectors/launcher/package.json") },
	} {
		for _, automatic := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s automatic=%t", name, automatic), func(t *testing.T) {
				f, a, project, art, _, intent := launcherFailedUpgrade(t, true)
				var next launcherManaged
				if err := json.Unmarshal(intent.NewMetadata, &next); err != nil {
					t.Fatal(err)
				}
				files, _, err := launcherAssets("embedded")
				if err != nil {
					t.Fatal(err)
				}
				change(files)
				_, digest, err := launcherAssetDigest(files)
				if err != nil {
					t.Fatal(err)
				}
				next.Assets = map[string]string{}
				for name, raw := range files {
					next.Assets[name] = launcherHash(raw)
				}
				next.Runtime = launcherRuntime(next, filepath.Join(next.DataPath, "snapshots", digest))
				unit, err := launcherUnit(files["connectors/launcher/systemd/vecnet-launcher-profile.service.in"], next.Runtime, next.ConfigPath, next.VecnetConfig, next.Home, next.Path)
				if err != nil {
					t.Fatal(err)
				}
				intent.NewUnit, intent.NewManifest = []byte(unit), launcherManagedJSON(next.Runtime)
				next.UnitSHA256, next.ManifestSHA256 = launcherHash(intent.NewUnit), launcherHash(intent.NewManifest)
				intent.NewMetadata = launcherManagedJSON(next)
				intent.Checksum = intent.checksum()
				for path, raw := range map[string][]byte{f.paths.Unit: intent.NewUnit, f.paths.Manifest: intent.NewManifest, filepath.Join(filepath.Dir(art.Path), "repair-pending.json"): launcherManagedJSON(intent)} {
					if err := os.WriteFile(path, raw, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := a.repairLauncherArtifactFor(project, art, automatic); err != nil {
					t.Fatal(err)
				}
				meta := launcherTestMetaAt(t, art.Path)
				if err := launcherValidateSoftware(meta); err != nil || meta.Version != "0.3.0" {
					t.Fatalf("installed %s: %v", meta.Version, err)
				}
			})
		}
	}
}

// systemd starts a release that ends at its start again and again, which is no
// failed state: that release must not keep the next one out either.
func TestLauncherRepairSupersedesAReleaseThatKeepsEnding(t *testing.T) {
	_, a, project, art, state, _ := launcherFailedUpgrade(t, true)
	active := filepath.Join(state, "active")
	if err := os.WriteFile(active, []byte("activating"), 0o600); err != nil {
		t.Fatal(err)
	}
	done, err := a.repairLauncherArtifactFor(project, art, true)
	if err != nil {
		t.Fatal(err)
	}
	if launcherTestMetaAt(t, art.Path).Version != "0.3.0" || string(launcherTestRead(t, active)) != "active" {
		t.Fatal("not upgraded")
	}
	for i, down := range []string{"activating", "failed"} { // failed: ended for good
		if err := os.WriteFile(active, []byte(down), 0o600); err != nil {
			t.Fatal(err)
		}
		// The same version has nothing better to start.
		if _, err := a.repairLauncherArtifact(project, done); err == nil || !strings.Contains(err.Error(), "launcher install --write --start") {
			t.Fatalf("%s: no way out named: %v", down, err)
		}
		// Up to 0.3.0 such a release was recorded as done, with no intent left.
		before := localVersion
		localVersion = fmt.Sprintf("0.3.%d", i+1)
		launcherTestBinary(t, []byte("the program of "+localVersion))
		again, err := a.repairLauncherArtifactFor(project, done, true)
		if err != nil {
			t.Fatalf("%s: %s after %s: %v", down, localVersion, before, err)
		}
		if got := string(launcherTestRead(t, active)); again.Version != localVersion || got != map[string]string{"activating": "active", "failed": "inactive"}[down] {
			t.Fatalf("%s: not upgraded, or %s: %+v", down, got, again)
		}
		done = again
	}
}

// launcherTestOnRestart has the fake service manager run this shell text, for which
// it is in the state directory of the test, after it has noted a start.
func launcherTestOnRestart(t *testing.T, state, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(state, name), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The service manager is content once the process exists. A release that ends after
// that is not installed, and does not keep the next one out.
func TestLauncherRepairWatchesTheNewLauncher(t *testing.T) {
	for name, dies := range map[string]string{
		"before its status": `n=$(($(/bin/cat "$state/shows" 2>/dev/null || echo 0)+1)); echo $n > "$state/shows"; if [ -f "$state/dies" ] && [ $n -gt 3 ]; then printf activating > "$state/active"; fi`,
		"in the next start": `n=$(($(/bin/cat "$state/shows" 2>/dev/null || echo 0)+1)); echo $n > "$state/shows"; if [ -f "$state/dies" ] && [ $n -gt 3 ]; then echo $((1000+n)) > "$state/pid"; fi`,
	} {
		for _, automatic := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s automatic=%t", name, automatic), func(t *testing.T) {
				f, a, project, art, state := launcherUpgradeFixture(t, true)
				// Long enough for a slow machine to look four times.
				launcherTestWatch(t, time.Minute, 2*time.Minute)
				before := launcherTestRead(t, art.Path)
				launcherTestOnRestart(t, state, "on-show", dies)
				launcherTestOnRestart(t, state, "on-restart", `echo 0 > "$state/shows"; : > "$state/dies"`)
				_, err := a.repairLauncherArtifactFor(project, art, automatic)
				unit := filepath.Base(f.paths.Unit)
				if err == nil || !strings.Contains(err.Error(), "does not stay up") || !strings.Contains(err.Error(), "journalctl --user -u "+unit) {
					t.Fatalf("recorded a release that does not stay up, or did not say so: %v", err)
				}
				if !bytes.Equal(before, launcherTestRead(t, art.Path)) {
					t.Fatal("the record names a release that does not stay up")
				}
				pending := filepath.Join(filepath.Dir(art.Path), "repair-pending.json")
				if _, err := os.Stat(pending); err != nil {
					t.Fatalf("no intent left: %v", err)
				}
				// The next release starts, and stays.
				for _, name := range []string{"on-show", "on-restart", "dies"} {
					os.Remove(filepath.Join(state, name))
				}
				os.WriteFile(filepath.Join(state, "active"), []byte("activating"), 0o600)
				os.WriteFile(filepath.Join(state, "pid"), []byte(strconv.Itoa(os.Getpid())), 0o600)
				launcherTestWatch(t, 0, 20*time.Second)
				localVersion = "0.3.1"
				launcherTestBinary(t, []byte("the program of 0.3.1"))
				done, err := a.repairLauncherArtifactFor(project, art, automatic)
				if err != nil || done.Version != "0.3.1" {
					t.Fatalf("the next release: %+v %v", done, err)
				}
				if _, err := os.Stat(pending); !os.IsNotExist(err) {
					t.Fatalf("still pending: %v", err)
				}
			})
		}
	}
}

// Whatever a crash leaves on the way back to the original, the next repair
// finishes it.
func TestLauncherRepairSupersedesAfterACrash(t *testing.T) {
	for _, step := range []string{"unit back", "unit and manifest back", "new intent written", "new unit published", "record published"} {
		t.Run(step, func(t *testing.T) {
			f, a, project, art, state, intent := launcherFailedUpgrade(t, true)
			write := func(path string, raw []byte) {
				t.Helper()
				if err := os.WriteFile(path, raw, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			pending := filepath.Join(filepath.Dir(art.Path), "repair-pending.json")
			switch step {
			case "unit back":
				write(f.paths.Unit, intent.OldUnit)
			case "unit and manifest back":
				write(f.paths.Unit, intent.OldUnit)
				write(f.paths.Manifest, intent.OldManifest)
			case "record published":
				// Then the process ended before it removed the intent.
				history := filepath.Join(filepath.Dir(art.Path), "repair-history")
				if err := os.Mkdir(history, 0o700); err != nil {
					t.Fatal(err)
				}
				write(filepath.Join(history, launcherHash(intent.OldMetadata)+".json"), intent.OldMetadata)
				write(art.Path, intent.NewMetadata)
				write(filepath.Join(state, "active"), []byte("active"))
			default:
				old := launcherTestMetaAt(t, art.Path)
				target, err := launcherDesired(old)
				if err != nil {
					t.Fatal(err)
				}
				write(f.paths.Unit, intent.OldUnit)
				write(f.paths.Manifest, intent.OldManifest)
				next := launcherRepairIntent{Schema: 2, OldMetadata: intent.OldMetadata, NewMetadata: target.Raw, OldManifest: intent.OldManifest, NewManifest: target.Manifest, OldUnit: intent.OldUnit, NewUnit: target.Unit, WasActive: true, Enabled: intent.Enabled, RestartAt: intent.RestartAt, Restarting: true}
				next.Checksum = next.checksum()
				write(pending, launcherManagedJSON(next))
				if step == "new unit published" {
					write(f.paths.Unit, target.Unit)
				}
			}
			done, err := a.repairLauncherArtifact(project, art)
			if err != nil {
				t.Fatal(err)
			}
			if done.Version != "0.3.0" || launcherTestMetaAt(t, art.Path).Version != "0.3.0" || string(launcherTestRead(t, filepath.Join(state, "active"))) != "active" {
				t.Fatalf("not finished: %+v", done)
			}
			if _, err := os.Stat(pending); !os.IsNotExist(err) {
				t.Fatalf("still pending: %v", err)
			}
		})
	}
}

// Only what the failed upgrade itself wrote may be taken back.
func TestLauncherRepairSupersedesNothingThatWasChanged(t *testing.T) {
	for _, kind := range []string{"unit", "manifest", "record", "config", "saved unit", "saved manifest", "original software"} {
		t.Run(kind, func(t *testing.T) {
			f, a, project, art, state, intent := launcherFailedUpgrade(t, true)
			pending := filepath.Join(filepath.Dir(art.Path), "repair-pending.json")
			custom := []byte("changed by hand\n")
			switch kind {
			case "unit":
				os.WriteFile(f.paths.Unit, custom, 0o600)
			case "manifest":
				os.WriteFile(f.paths.Manifest, custom, 0o600)
			case "record":
				meta := launcherTestMetaAt(t, art.Path)
				meta.Path += ":/opt/bin"
				os.WriteFile(art.Path, launcherManagedJSON(meta), 0o600)
			case "config":
				os.WriteFile(f.paths.Config, append(launcherTestRead(t, f.paths.Config), ' '), 0o600)
			case "original software":
				os.WriteFile(launcherTestMetaAt(t, art.Path).Runtime.Entry, custom, 0o600)
			default:
				if kind == "saved unit" {
					intent.OldUnit = custom
				} else {
					intent.OldManifest = custom
				}
				intent.Checksum = intent.checksum()
				os.WriteFile(pending, launcherManagedJSON(intent), 0o600)
			}
			paths := []string{f.paths.Unit, f.paths.Manifest, art.Path, pending}
			var before [][]byte
			for _, path := range paths {
				before = append(before, launcherTestRead(t, path))
			}
			os.WriteFile(filepath.Join(state, "commands"), nil, 0o600)
			_, err := a.repairLauncherArtifact(project, art)
			if err == nil {
				t.Fatal("went over a change")
			}
			for i, path := range paths {
				if !bytes.Equal(before[i], launcherTestRead(t, path)) {
					t.Errorf("the refusal changed %s", path)
				}
			}
			if log := string(launcherTestRead(t, filepath.Join(state, "commands"))); strings.Contains(log, "restart") || strings.Contains(log, "daemon-reload") {
				t.Fatalf("the refusal went to the service manager: %s", log)
			}
		})
	}
}

// An older copy of vecnet that maintains the machine by itself does not take back
// the upgrade that a newer one has begun.
func TestLauncherAutomaticRepairKeepsANewerUnfinishedUpgrade(t *testing.T) {
	f, a, project, art, _, _ := launcherFailedUpgrade(t, true)
	pending := filepath.Join(filepath.Dir(art.Path), "repair-pending.json")
	unit, intent := launcherTestRead(t, f.paths.Unit), launcherTestRead(t, pending)
	localVersion = "0.2.8"
	// The program that installed the launcher and the older copy are the same one.
	localDigest.Lock()
	previous := localDigest.localDigestState
	localDigest.known, localDigest.sum = true, launcherTestMetaAt(t, art.Path).BinarySHA256
	localDigest.Unlock()
	t.Cleanup(func() { localDigest.Lock(); localDigest.localDigestState = previous; localDigest.Unlock() })
	if _, err := a.repairLauncherArtifactFor(project, art, true); err != errLauncherKept {
		t.Fatalf("automatic repair by an older release: %v", err)
	}
	if !bytes.Equal(unit, launcherTestRead(t, f.paths.Unit)) || !bytes.Equal(intent, launcherTestRead(t, pending)) {
		t.Fatal("an older release took the upgrade back")
	}
}

func launcherTestMetaAt(t *testing.T, path string) launcherManaged {
	t.Helper()
	var meta launcherManaged
	if err := json.Unmarshal(launcherTestRead(t, path), &meta); err != nil {
		t.Fatal(err)
	}
	return meta
}

// One deleted project must not stop the reinstall after it has replaced the unit.
func TestLauncherInstallGoesOnWithoutADeletedProject(t *testing.T) {
	f, a, project, art, _ := launcherRepairFixture(t, false)
	var config map[string]any
	if err := json.Unmarshal(launcherTestRead(t, f.paths.Config), &config); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(f.env["HOME"], "deleted-project")
	config["projects"].(map[string]any)["gone"] = map[string]any{"repo_root": gone, "base_ref": "HEAD"}
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.paths.Config, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errs := f.run(t, "install", "--write")
	if code != 0 || !strings.Contains(errs, gone) {
		t.Fatalf("exit %d: %s", code, errs)
	}
	var meta launcherManaged
	if err := json.Unmarshal(launcherTestRead(t, art.Path), &meta); err != nil {
		t.Fatal(err)
	}
	if len(meta.ProjectRoots) != 1 || meta.ProjectRoots[0] != project {
		t.Fatalf("recorded projects %v", meta.ProjectRoots)
	}
	if err := a.repairLocalProjectsAfterRuntime(nil); err != nil {
		t.Fatalf("repair after the reinstall: %v", err)
	}
	// With no project left there would be no record that a repair could go by.
	config["projects"] = map[string]any{"gone": map[string]any{"repo_root": gone, "base_ref": "HEAD"}}
	if raw, err = json.Marshal(config); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.paths.Config, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	unit := launcherTestRead(t, f.paths.Unit)
	if code, _, _ := f.run(t, "install", "--write"); code == 0 {
		t.Fatal("installed a launcher without any project")
	}
	if !bytes.Equal(unit, launcherTestRead(t, f.paths.Unit)) {
		t.Fatal("the refused reinstall replaced the unit")
	}
}

// A project that was taken out of the launcher keeps nothing to upgrade there. Its
// record must go, or repair refuses for good; its other records stay.
func TestLauncherRepairLetsGoOfAProjectThatLeftTheLauncher(t *testing.T) {
	for _, unrecorded := range []bool{false, true} {
		for _, automatic := range []bool{false, true} {
			t.Run(fmt.Sprintf("unrecorded=%t automatic=%t", unrecorded, automatic), func(t *testing.T) {
				localPolicyVersion(t, "0.2.7")
				f, a, project, art, _ := launcherRepairFixture(t, false)
				install := func(change func(projects map[string]any)) {
					t.Helper()
					var config map[string]any
					if err := json.Unmarshal(launcherTestRead(t, f.paths.Config), &config); err != nil {
						t.Fatal(err)
					}
					change(config["projects"].(map[string]any))
					raw, err := json.Marshal(config)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(f.paths.Config, raw, 0o600); err != nil {
						t.Fatal(err)
					}
					if code, _, errs := f.run(t, "install", "--write"); code != 0 {
						t.Fatal(errs)
					}
				}
				rows := func() map[string][]localArtifact {
					t.Helper()
					projects, err := a.localProjects()
					if err != nil {
						t.Fatal(err)
					}
					found := map[string][]localArtifact{}
					for _, p := range projects {
						if p.Status == "pending" || p.Status == "deferred" {
							t.Errorf("%s is %s: %s", p.Root, p.Status, p.Error)
						}
						found[p.Root] = p.Artifacts
					}
					return found
				}
				left := filepath.Join(f.env["HOME"], "left-project")
				hooks := filepath.Join(left, ".codex", "hooks.json")
				if err := os.MkdirAll(filepath.Dir(hooks), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(hooks, []byte(localPolicyCopyHooks(t)), 0o600); err != nil {
					t.Fatal(err)
				}
				install(func(projects map[string]any) {
					projects["left"] = map[string]any{"repo_root": left, "base_ref": "HEAD"}
				})
				if err := a.registerLocalArtifactForProject(left, hooks, "codex-hooks", "0.2.7", time.Now()); err != nil {
					t.Fatal(err)
				}
				if got := rows(); len(got[left]) != 2 || len(got[project]) != 1 {
					t.Fatalf("setup recorded %+v", got)
				}
				localVersion = "0.2.8"
				if unrecorded {
					if _, err := a.repairLauncherArtifact(project, rows()[project][0]); err != nil {
						t.Fatal(err)
					}
				}
				install(func(projects map[string]any) { delete(projects, "left") })
				// An older release decides nothing about this launcher by itself.
				localVersion = "0.2.7"
				if _, _, err := a.repairRegisteredProjects(nil, true); err != nil {
					t.Fatal(err)
				}
				if got := rows(); len(got[left]) != 2 {
					t.Fatalf("an older release changed the record: %+v", got[left])
				}
				localVersion = "0.3.0"
				for range 2 {
					if _, _, err := a.repairRegisteredProjects(nil, automatic); err != nil {
						t.Fatal(err)
					}
				}
				got := rows()
				if len(got[left]) != 1 || got[left][0].Path != hooks {
					t.Fatalf("records of the project that left: %+v", got[left])
				}
				if len(got[project]) != 1 || got[project][0].Version != "0.3.0" || got[project][0].Hash != launcherHash(launcherTestRead(t, art.Path)) {
					t.Fatalf("records of the project that stayed: %+v", got[project])
				}
				// Back in the launcher, it is recorded again.
				install(func(projects map[string]any) {
					projects["left"] = map[string]any{"repo_root": left, "base_ref": "HEAD"}
				})
				if got := rows(); len(got[left]) != 2 {
					t.Fatalf("records of the project that came back: %+v", got[left])
				}
			})
		}
	}
}

// A record that names none of the registered projects leaves nothing to go by. The
// first repair must say so, not only the next one.
func TestLauncherRepairReportsALauncherWithoutProjects(t *testing.T) {
	f, _, _, art, state := launcherRepairFixture(t, false)
	// A repair looks for units in the home directory only.
	f.env["XDG_CONFIG_HOME"] = filepath.Join(f.env["HOME"], ".config")
	unit := filepath.Join(f.env["XDG_CONFIG_HOME"], "systemd", "user", filepath.Base(f.paths.Unit))
	if err := os.Mkdir(f.env["XDG_CONFIG_HOME"], 0o700); err != nil {
		t.Fatal(err)
	}
	manager := filepath.Join(f.env["PATH"], "systemctl")
	script := bytes.ReplaceAll(launcherTestRead(t, manager), []byte(f.paths.Unit), []byte(unit))
	for path, raw := range map[string][]byte{manager: script, filepath.Join(state, "fragment"): []byte(unit)} {
		if err := os.WriteFile(path, raw, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if code, _, errs := f.run(t, "install", "--write"); code != 0 {
		t.Fatal(errs)
	}
	repair := func() (int, string) {
		t.Helper()
		var out, errs bytes.Buffer
		code := RunContext(t.Context(), []string{"repair"}, strings.NewReader(""), &out, &errs, func(k string) string { return f.env[k] })
		return code, out.String() + errs.String()
	}
	if code, text := repair(); code != 0 {
		t.Fatal(text)
	}
	meta := launcherTestMetaAt(t, art.Path)
	meta.ProjectRoots = []string{filepath.Join(f.env["HOME"], "another-project")}
	if err := os.WriteFile(art.Path, launcherManagedJSON(meta), 0o600); err != nil {
		t.Fatal(err)
	}
	for pass := 1; pass <= 2; pass++ {
		if code, text := repair(); code == 0 || strings.Count(text, "is not registered") != 2 || !strings.Contains(text, "run "+launcherInstallCommand(meta, false)) {
			t.Errorf("pass %d: exit %d %s", pass, code, text)
		}
	}
	if code, _, errs := f.run(t, "install", "--write", "--node", meta.Node); code != 0 {
		t.Fatal(errs)
	}
	if code, text := repair(); code != 0 {
		t.Fatalf("after the command: %s", text)
	}
}

// An installation may add the project again while a repair is still deciding.
func TestLauncherRecordOfANewerInstallationStays(t *testing.T) {
	_, a, project, art, _ := launcherRepairFixture(t, false)
	other := art
	other.Hash = strings.Repeat("a", 64)
	projects, err := a.localProjects()
	if err != nil {
		t.Fatal(err)
	}
	// The same version from the same files writes the very record that was there.
	for name, seen := range map[string]localArtifact{"another record": other, "an equal record": projects[0].Artifacts[0]} {
		if err := a.dropLocalLauncher(project, seen); err != nil {
			t.Fatal(err)
		}
		projects, err := a.localProjects()
		if err != nil {
			t.Fatal(err)
		}
		if len(projects) != 1 || len(projects[0].Artifacts) != 1 {
			t.Fatalf("%s: dropped what an installation had written: %+v", name, projects)
		}
	}
}

// The command in a refusal must end it, with the Node that was chosen before.
func TestLauncherRepairNamesACommandThatHelps(t *testing.T) {
	_, a, project, art, _ := launcherUnrecordedRepair(t, true)
	raw := launcherTestRead(t, art.Path)
	var meta launcherManaged
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	meta.Path += ":/opt/bin"
	if err := os.WriteFile(art.Path, launcherManagedJSON(meta), 0o600); err != nil {
		t.Fatal(err)
	}
	command := "launcher install --write --node '" + meta.Node + "'"
	if _, err := a.repairLauncherArtifact(project, art); err == nil || !strings.Contains(err.Error(), "differs from verified target") || !strings.Contains(err.Error(), command) {
		t.Fatalf("the chosen Node is not named: %v", err)
	}
	// An installation that stopped before it recorded itself leaves no receipt.
	lost := art
	lost.Hash = strings.Repeat("a", 64)
	if _, err := a.repairLauncherArtifact(project, lost); err == nil || !strings.Contains(err.Error(), "no exact generation receipt") || !strings.Contains(err.Error(), command) {
		t.Fatalf("no way out without a receipt: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(filepath.Dir(art.Path), "repair-history")); err != nil {
		t.Fatal(err)
	}
	if _, err := a.repairLauncherArtifact(project, lost); err == nil || !strings.Contains(err.Error(), command) {
		t.Fatalf("no way out without any receipts: %v", err)
	}
}

// An installation that stopped before the inventory leaves an older record. The
// printed command must keep what was chosen last, or it replaces that code.
func TestLauncherRepairCommandFollowsTheInstalledLauncher(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"stopped before the inventory", "differs from verified target"},
		{"stopped before the old upgrade was cleared", "an earlier upgrade was not finished"},
		{"stopped there, with the same version", "changed during pending repair"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, a, project, art, state := launcherUnrecordedRepair(t, true)
			dir := filepath.Dir(art.Path)
			pending := filepath.Join(dir, "repair-pending.json")
			row := art
			if tc.name != "stopped before the inventory" {
				if tc.name == "stopped before the old upgrade was cleared" {
					localVersion = "0.2.9"
				}
				if err := os.WriteFile(filepath.Join(state, "fail-restart"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				row.Hash = launcherHash(launcherTestRead(t, art.Path))
				if _, err := a.repairLauncherArtifact(project, row); err == nil {
					t.Fatal("a failed service manager counted as done")
				}
				if err := os.Remove(filepath.Join(state, "fail-restart")); err != nil {
					t.Fatal(err)
				}
				localVersion = "0.3.0"
			}
			var unfinished []byte
			if row.Hash != art.Hash {
				unfinished = launcherTestRead(t, pending)
			}
			own := launcherTestSource(t)
			if code, _, errs := f.run(t, "install", "--write", "--source", own); code != 0 {
				t.Fatal(errs)
			}
			if unfinished != nil {
				if err := os.WriteFile(pending, unfinished, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := a.repairLauncherArtifact(project, row)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "launcher install --write") || !strings.Contains(err.Error(), " --source '"+own+"'") {
				t.Fatalf("the own source is not named: %v", err)
			}
			// The launcher was running when the unfinished upgrade began.
			if restart := strings.Contains(err.Error(), "launcher install --write --start "); restart != (unfinished != nil) {
				t.Fatalf("restarts the launcher: %t: %v", restart, err)
			}
		})
	}
	// Without a readable record of the installed launcher the older one has to do.
	t.Run("damaged", func(t *testing.T) {
		_, a, project, art, _ := launcherUnrecordedRepair(t, true)
		var meta launcherManaged
		if err := json.Unmarshal(launcherTestRead(t, art.Path), &meta); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(art.Path, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := a.repairLauncherArtifact(project, art); err == nil || !strings.Contains(err.Error(), "vecnet --net 'launcher/test' launcher install --write --node '"+meta.Node+"'") {
			t.Fatalf("no way out named: %v", err)
		}
	})
}

// A choice that the command left out would be undone by the installation.
func TestLauncherInstallCommandKeepsTheChoices(t *testing.T) {
	node, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	quote := func(value string) string {
		quoted, ok := shellQuote(value)
		if !ok {
			t.Skipf("no safe quotes for %s", value)
		}
		return quoted
	}
	gone := filepath.Join(t.TempDir(), "gone")
	for name, tc := range map[string]struct {
		meta  launcherManaged
		start bool
		want  string
	}{
		"defaults":    {launcherManaged{Node: gone, Source: "embedded", SourceDefault: true, PublicBin: "/opt/vecnet", PublicBinDefault: true}, false, ""},
		"start":       {launcherManaged{Node: gone, SourceDefault: true, PublicBinDefault: true}, true, " --start"},
		"node":        {launcherManaged{Node: node, SourceDefault: true, PublicBinDefault: true}, false, " --node " + quote(node)},
		"own source":  {launcherManaged{Node: gone, Source: "/opt/own source", PublicBinDefault: true}, false, " --source '/opt/own source'"},
		"own program": {launcherManaged{Node: gone, SourceDefault: true, PublicBin: "/opt/vecnet"}, false, " --vecnet-bin '/opt/vecnet'"},
	} {
		t.Run(name, func(t *testing.T) {
			tc.meta.Profile = "launcher/test"
			if got := launcherInstallCommand(tc.meta, tc.start); got != "vecnet --net 'launcher/test' launcher install --write"+tc.want {
				t.Fatal(got)
			}
		})
	}
}

func TestLauncherManagedRepairResume(t *testing.T) {
	for _, failure := range []string{"fail-reload", "fail-restart"} {
		t.Run(failure, func(t *testing.T) {
			f, a, project, art, state := launcherRepairFixture(t, true)
			beforeMeta := launcherTestRead(t, art.Path)
			os.WriteFile(filepath.Join(state, failure), nil, 0o600)
			if _, err := a.repairLauncherArtifact(project, art); err == nil {
				t.Fatal("manager failure reported complete")
			}
			if !bytes.Equal(beforeMeta, launcherTestRead(t, art.Path)) {
				t.Fatal("advanced metadata before verification")
			}
			var intent map[string]any
			if err := json.Unmarshal(launcherTestRead(t, filepath.Join(filepath.Dir(art.Path), "repair-pending.json")), &intent); err != nil {
				t.Fatal(err)
			}
			os.Remove(filepath.Join(state, failure))
			// A failed restart may leave the service stopped; that it was begun, not
			// this new observation, must decide whether to restart. Before a restart
			// only the user can have stopped it.
			os.WriteFile(filepath.Join(state, "active"), []byte("inactive"), 0o600)
			if _, err := a.repairLauncherArtifact(project, art); err != nil {
				t.Fatal(err)
			}
			want := map[string]string{"fail-reload": "inactive", "fail-restart": "active"}[failure]
			if got := string(launcherTestRead(t, filepath.Join(state, "active"))); got != want {
				t.Fatalf("the launcher is %s, want %s", got, want)
			}
			_ = f
		})
	}
}

// A launcher that is stopped while its upgrade is pending was stopped by the user,
// unless a restart by the repair itself was under way.
func TestLauncherRepairLeavesAStoppedLauncherStopped(t *testing.T) {
	broken := func(t *testing.T, _ launcherFixture, state string) {
		launcherTestWatch(t, 400*time.Millisecond, 20*time.Second)
		launcherTestOnRestart(t, state, "on-restart", `printf activating > "$state/active"`)
	}
	for name, tc := range map[string]struct {
		prepare func(t *testing.T, f launcherFixture, state string)
		says    string
		starts  bool
	}{
		"a release that ends at its start": {broken, "does not stay up", false},
		"a late session": {func(t *testing.T, f launcherFixture, state string) {
			launcherTestSessions(t, f, 1)
			one := launcherTestRead(t, filepath.Join(f.paths.State, launcherStatusFile))
			launcherTestSessions(t, f, 0)
			if err := os.WriteFile(filepath.Join(state, "one"), one, 0o600); err != nil {
				t.Fatal(err)
			}
			launcherTestOnRestart(t, state, "on-reload", `/bin/cp -p "$state/one" "$status"`)
		}, "pending: 1 active session", false},
		"a restart that failed": {func(t *testing.T, _ launcherFixture, state string) {
			launcherTestOnRestart(t, state, "fail-restart", "")
		}, "restart", true},
		// The process ends between the stop and the start of the restart.
		"a repair that was killed": {func(t *testing.T, _ launcherFixture, state string) {
			launcherTestOnRestart(t, state, "on-restart", `printf inactive > "$state/active"; kill -9 $$`)
		}, "killed", true},
	} {
		for _, later := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s later=%t", name, later), func(t *testing.T) {
				f, a, project, art, state := launcherUpgradeFixture(t, true)
				var notes []string
				a.repairNote = func(note string) { notes = append(notes, note) }
				tc.prepare(t, f, state)
				if _, err := a.repairLauncherArtifactFor(project, art, true); err == nil || !strings.Contains(err.Error(), tc.says) {
					t.Fatalf("not interrupted as expected: %v", err)
				}
				for _, name := range []string{"on-restart", "on-reload", "fail-restart"} {
					os.Remove(filepath.Join(state, name))
				}
				if err := os.WriteFile(filepath.Join(state, "active"), []byte("inactive"), 0o600); err != nil {
					t.Fatal(err)
				}
				if later {
					localVersion = "0.3.1"
					launcherTestBinary(t, []byte("the program of 0.3.1"))
				}
				before := strings.Count(launcherTestCommands(t, state), "--user restart ")
				done, err := a.repairLauncherArtifactFor(project, art, true)
				if err != nil || done.Version != localVersion || launcherTestMetaAt(t, art.Path).Version != localVersion {
					t.Fatalf("not upgraded: %+v %v", done, err)
				}
				if starts := strings.Count(launcherTestCommands(t, state), "--user restart ") - before; starts != map[bool]int{true: 1}[tc.starts] {
					t.Fatalf("started %d times", starts)
				}
				if got := string(launcherTestRead(t, filepath.Join(state, "active"))); got != map[bool]string{true: "active", false: "inactive"}[tc.starts] {
					t.Fatalf("the launcher is %s", got)
				}
				if _, err := os.Stat(filepath.Join(filepath.Dir(art.Path), "repair-pending.json")); !os.IsNotExist(err) {
					t.Fatalf("still pending: %v", err)
				}
				if said := strings.Contains(strings.Join(notes, "\n"), "stays stopped") && strings.Contains(strings.Join(notes, "\n"), "launcher install --write --start"); said == tc.starts {
					t.Fatalf("notes: %q", notes)
				}
			})
		}
	}
}

// systemd shows a launcher as failed when its user stopped it and it had to be killed,
// and when it ended for good by itself. Neither is to run again unasked: its user may
// already run it by hand, on the same state directory.
func TestLauncherRepairLeavesAFailedLauncherDown(t *testing.T) {
	for _, tc := range []struct {
		name   string
		was    string // when the pending upgrade began; empty when none is pending
		schema int
		later  bool // another version comes, by an explicit repair
		cut    bool // right after the failed state was reset
	}{
		{"nothing pending", "", 2, false, false},
		{"nothing pending, cut off", "", 2, false, true},
		{"was running", "active", 2, false, false},
		{"was running, and a later one comes", "active", 2, true, false},
		{"was stopped", "inactive", 2, false, false},
		{"was stopped, and a later one comes", "inactive", 2, true, false},
		{"was failed, and a later one comes", "failed", 2, true, false},
		{"of an earlier version", "active", 1, false, false},
		{"of an earlier version, a later one comes, cut off", "active", 1, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, a, project, art, state := launcherUpgradeFixture(t, true)
			write := func(path string, raw []byte) {
				t.Helper()
				if err := os.WriteFile(path, raw, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			pending, active := filepath.Join(filepath.Dir(art.Path), "repair-pending.json"), filepath.Join(state, "active")
			var notes []string
			a.repairNote = func(note string) { notes = append(notes, note) }
			if tc.was != "" {
				write(active, []byte(tc.was))
				launcherTestOnRestart(t, state, "fail-reload", "")
				if _, err := a.repairLauncherArtifactFor(project, art, true); err == nil {
					t.Fatal("a failed service manager counted as done")
				}
				os.Remove(filepath.Join(state, "fail-reload"))
				var intent launcherRepairIntent
				if err := json.Unmarshal(launcherTestRead(t, pending), &intent); err != nil {
					t.Fatal(err)
				}
				intent.Schema = tc.schema
				intent.Checksum = intent.checksum()
				write(pending, launcherManagedJSON(intent))
			}
			// Somebody runs it by hand, and it has a session.
			launcherTestSessions(t, f, 1)
			write(active, []byte("failed"))
			write(filepath.Join(state, "commands"), nil)
			if tc.later {
				localVersion = "0.3.1"
				launcherTestBinary(t, []byte("the program of 0.3.1"))
			}
			if tc.cut {
				launcherTestOnRestart(t, state, "fail-reset", "")
				if _, err := a.repairLauncherArtifactFor(project, art, !tc.later); err == nil || !strings.Contains(err.Error(), "reset-failed") {
					t.Fatalf("not cut off: %v", err)
				}
				os.Remove(filepath.Join(state, "fail-reset"))
			}
			done, err := a.repairLauncherArtifactFor(project, art, !tc.later)
			if err != nil || done.Version != localVersion || launcherTestMetaAt(t, art.Path).Version != localVersion {
				t.Fatalf("not upgraded: %+v %v", done, err)
			}
			if _, err := a.repairLauncherArtifactFor(project, done, !tc.later); err != nil {
				t.Fatalf("the next repair: %v", err)
			}
			if log, got := launcherTestCommands(t, state), string(launcherTestRead(t, active)); strings.Contains(log, "--user restart ") || got != "inactive" {
				t.Fatalf("the launcher is %s\n%s", got, log)
			}
			if _, err := os.Stat(pending); !os.IsNotExist(err) {
				t.Fatalf("still pending: %v", err)
			}
			said := strings.Join(notes, "\n")
			if len(notes) != 1 || !strings.Contains(said, "stopped") || !strings.Contains(said, "launcher install --write --start") {
				t.Fatalf("notes: %q", notes)
			}
			if !tc.cut && !strings.Contains(said, "journalctl --user -u "+filepath.Base(f.paths.Unit)) {
				t.Fatalf("does not say where to look: %s", said)
			}
		})
	}
}

// systemd refuses the sixth start in 10 s, and shows the launcher as failed. Whoever
// asked for that start wants it to run, unless it was turned off since, exited 3,
// timed out on stop, or ended on a signal.
func TestLauncherRepairStartsALauncherAtTheStartLimit(t *testing.T) {
	for _, tc := range []struct {
		name, result, code, status, enabled, want string
	}{
		{"start-limit-hit enabled", "start-limit-hit", "2", "15", "enabled", "active"},
		{"start-limit-hit disabled", "start-limit-hit", "2", "15", "disabled", "inactive"},
		{"exit-code 1 enabled", "exit-code", "1", "1", "enabled", "active"},
		{"exit-code 2 enabled", "exit-code", "1", "2", "enabled", "active"},
		{"exit-code 203 enabled", "exit-code", "1", "203", "enabled", "active"},
		{"exit-code 1 disabled", "exit-code", "1", "1", "disabled", "inactive"},
		{"exit-code 3 enabled", "exit-code", "1", "3", "enabled", "inactive"},
		{"exit-code 0 enabled", "exit-code", "1", "0", "enabled", "inactive"},
		{"exit-code non-exited code", "exit-code", "2", "1", "enabled", "inactive"},
		{"timeout enabled", "timeout", "2", "9", "enabled", "inactive"},
		{"signal enabled", "signal", "2", "9", "enabled", "inactive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, a, project, art, state := launcherUpgradeFixture(t, true)
			for name, value := range map[string]string{
				"active": "failed", "result": tc.result, "exec_code": tc.code, "exec_status": tc.status, "enabled": tc.enabled,
			} {
				if err := os.WriteFile(filepath.Join(state, name), []byte(value), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			done, err := a.repairLauncherArtifactFor(project, art, true)
			if err != nil || done.Version != "0.3.0" {
				t.Fatalf("not upgraded: %+v %v", done, err)
			}
			if got := string(launcherTestRead(t, filepath.Join(state, "active"))); got != tc.want {
				t.Fatalf("the launcher is %s, want %s", got, tc.want)
			}
			if tc.want == "active" {
				log := launcherTestCommands(t, state)
				resetAt := strings.Index(log, "--user reset-failed ")
				restartAt := strings.Index(log, "--user restart ")
				if resetAt < 0 || restartAt < 0 || resetAt >= restartAt {
					t.Fatalf("expected reset-failed before restart:\n%s", log)
				}
			}
		})
	}
	t.Run("superseded broken release at start limit", func(t *testing.T) {
		_, a, project, art, state, intent := launcherFailedUpgrade(t, true)
		// Previous broken release was restarted once, left Restarting=false, then hit start limit on exit 1.
		intent.Restarting = false
		intent.Checksum = intent.checksum()
		if err := os.WriteFile(filepath.Join(filepath.Dir(art.Path), "repair-pending.json"), launcherManagedJSON(intent), 0o600); err != nil {
			t.Fatal(err)
		}
		for name, value := range map[string]string{
			"active": "failed", "result": "exit-code", "exec_code": "1", "exec_status": "1", "enabled": "enabled",
		} {
			if err := os.WriteFile(filepath.Join(state, name), []byte(value), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		localVersion = "0.3.1"
		done, err := a.repairLauncherArtifactFor(project, art, true)
		if err != nil || done.Version != "0.3.1" {
			t.Fatalf("later version did not repair: %+v %v", done, err)
		}
		if got := string(launcherTestRead(t, filepath.Join(state, "active"))); got != "active" {
			t.Fatalf("later version left launcher %s, want active", got)
		}
	})
	t.Run("reset-failed runs behind stored Restarting intent", func(t *testing.T) {
		for _, tc := range []struct {
			name, result, code, status string
		}{
			{"exit-code", "exit-code", "1", "1"},
			{"start-limit-hit", "start-limit-hit", "2", "15"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				_, a, project, art, state := launcherUpgradeFixture(t, true)
				for name, value := range map[string]string{
					"active": "failed", "result": tc.result, "exec_code": tc.code, "exec_status": tc.status, "enabled": "enabled", "fail-reset": "",
				} {
					if err := os.WriteFile(filepath.Join(state, name), []byte(value), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := a.repairLauncherArtifactFor(project, art, true); err == nil || !strings.Contains(err.Error(), "reset-failed") {
					t.Fatalf("expected reset-failed error, got: %v", err)
				}
				if strings.Contains(launcherTestCommands(t, state), "--user restart ") {
					t.Fatalf("called restart after reset-failed error:\n%s", launcherTestCommands(t, state))
				}
				var intent launcherRepairIntent
				if err := json.Unmarshal(launcherTestRead(t, filepath.Join(filepath.Dir(art.Path), "repair-pending.json")), &intent); err != nil {
					t.Fatal(err)
				}
				if !intent.Restarting {
					t.Fatalf("Restarting was not stored before reset-failed: %+v", intent)
				}
				if err := os.Remove(filepath.Join(state, "fail-reset")); err != nil {
					t.Fatal(err)
				}
				done, err := a.repairLauncherArtifactFor(project, art, true)
				if err != nil || done.Version != "0.3.0" {
					t.Fatalf("retry after reset-failed error failed: %+v %v", done, err)
				}
				if got := string(launcherTestRead(t, filepath.Join(state, "active"))); got != "active" {
					t.Fatalf("after retry active=%s, want active", got)
				}
			})
		}
	})
}

// Up to 0.3.0 an upgrade noted no restart, and stayed pending mostly because that
// had failed. The launcher is started then, unless it was turned off since.
func TestLauncherRepairStartsWhatAnEarlierVersionLeftStopped(t *testing.T) {
	for _, off := range []bool{false, true} {
		t.Run(fmt.Sprintf("turned off since=%t", off), func(t *testing.T) {
			_, a, project, art, state, intent := launcherFailedUpgrade(t, true)
			intent.Schema, intent.RestartAt, intent.Restarting, intent.Enabled = 1, time.Time{}, false, "enabled"
			intent.Checksum = intent.checksum()
			if err := os.WriteFile(filepath.Join(filepath.Dir(art.Path), "repair-pending.json"), launcherManagedJSON(intent), 0o600); err != nil {
				t.Fatal(err)
			}
			for name, value := range map[string]string{"active": "inactive", "enabled": map[bool]string{true: "disabled", false: "enabled"}[off]} {
				if err := os.WriteFile(filepath.Join(state, name), []byte(value), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			done, err := a.repairLauncherArtifactFor(project, art, true)
			if err != nil || done.Version != "0.3.0" {
				t.Fatalf("not upgraded: %+v %v", done, err)
			}
			if got := string(launcherTestRead(t, filepath.Join(state, "active"))); (got == "active") == off {
				t.Fatalf("the launcher is %s", got)
			}
		})
	}
}

// The project says it too, until the next repair, and counts as repaired.
func TestLauncherRepairSaysThatALauncherStaysStopped(t *testing.T) {
	for down, says := range map[string]string{"inactive": "stays stopped", "failed": "is stopped"} {
		t.Run(down, func(t *testing.T) {
			_, a, _, art, state := launcherUpgradeFixture(t, true)
			if down == "inactive" {
				failure := filepath.Join(state, "fail-reload")
				if err := os.WriteFile(failure, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				if _, _, err := a.repairRegisteredProjects(nil, true); err == nil {
					t.Fatal("a failed service manager counted as done")
				}
				if err := os.Remove(failure); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(state, "active"), []byte(down), 0o600); err != nil {
				t.Fatal(err)
			}
			for pass, said := range []bool{true, false} {
				if _, _, err := a.repairRegisteredProjects(nil, true); err != nil {
					t.Fatalf("pass %d: %v", pass, err)
				}
				projects, err := a.localProjects()
				if err != nil {
					t.Fatal(err)
				}
				for _, p := range projects {
					if !slices.ContainsFunc(p.Artifacts, func(v localArtifact) bool { return v.Path == art.Path && v.Version == "0.3.0" }) {
						continue
					}
					if p.Status != "ready" || strings.Contains(p.Error, says) != said || !said && p.Error != "" {
						t.Fatalf("pass %d: %s: %s", pass, p.Status, p.Error)
					}
					art.Version = p.Artifacts[0].Version
				}
				if art.Version != "0.3.0" {
					t.Fatalf("pass %d: no project has the new launcher", pass)
				}
			}
		})
	}
}

// A release that ends at its start is turned off with "disable --now". The version
// that repairs it is installed all the same, and stays off.
func TestLauncherRepairTakesOverWhetherTheLauncherIsEnabled(t *testing.T) {
	for _, tc := range []struct {
		was, now, active string
		later            bool
	}{
		{"enabled", "disabled", "inactive", true},
		{"enabled", "disabled", "inactive", false},
		{"disabled", "enabled", "inactive", true},
		{"enabled", "disabled", "activating", true}, // without --now it goes on
		{"enabled", "disabled", "failed", true},     // which --now does not change
	} {
		t.Run(fmt.Sprintf("%s then %s %s later=%t", tc.was, tc.now, tc.active, tc.later), func(t *testing.T) {
			_, a, project, art, state := launcherUpgradeFixture(t, true)
			write := func(name, value string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(state, name), []byte(value), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			write("enabled", tc.was)
			launcherTestWatch(t, 400*time.Millisecond, 20*time.Second)
			launcherTestOnRestart(t, state, "on-restart", `printf activating > "$state/active"`)
			if _, err := a.repairLauncherArtifactFor(project, art, true); err == nil || !strings.Contains(err.Error(), "does not stay up") {
				t.Fatalf("not pending: %v", err)
			}
			os.Remove(filepath.Join(state, "on-restart"))
			write("active", tc.active)
			write("enabled", tc.now)
			if tc.later {
				localVersion = "0.3.1"
				launcherTestBinary(t, []byte("the program of 0.3.1"))
			}
			before := strings.Count(launcherTestCommands(t, state), "--user restart ")
			done, err := a.repairLauncherArtifactFor(project, art, true)
			if err != nil || done.Version != localVersion {
				t.Fatalf("kept out: %+v %v", done, err)
			}
			log := launcherTestCommands(t, state)
			if starts := strings.Count(log, "--user restart ") - before; starts != map[string]int{"activating": 1}[tc.active] {
				t.Fatalf("started %d times", starts)
			}
			if got := string(launcherTestRead(t, filepath.Join(state, "enabled"))); got != tc.now || strings.Contains(log, "able ") {
				t.Fatalf("%s now: %s", got, log)
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(art.Path), "repair-pending.json")); !os.IsNotExist(err) {
				t.Fatalf("still pending: %v", err)
			}
			if _, err := a.repairLauncherArtifact(project, done); err != nil {
				t.Fatalf("the next repair: %v", err)
			}
		})
	}
	// Also when the restart by the repair itself was what failed.
	t.Run("a failed restart", func(t *testing.T) {
		_, a, project, art, state := launcherUpgradeFixture(t, true)
		if err := os.WriteFile(filepath.Join(state, "enabled"), []byte("enabled"), 0o600); err != nil {
			t.Fatal(err)
		}
		launcherTestOnRestart(t, state, "fail-restart", "")
		if _, err := a.repairLauncherArtifactFor(project, art, true); err == nil {
			t.Fatal("a failed service manager counted as done")
		}
		os.Remove(filepath.Join(state, "fail-restart"))
		for name, value := range map[string]string{"active": "inactive", "enabled": "disabled", "commands": ""} {
			if err := os.WriteFile(filepath.Join(state, name), []byte(value), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		done, err := a.repairLauncherArtifactFor(project, art, true)
		if err != nil || done.Version != "0.3.0" || strings.Contains(launcherTestCommands(t, state), "--user restart ") {
			t.Fatalf("%+v %v\n%s", done, err, launcherTestCommands(t, state))
		}
	})
}

func TestLauncherManagedRepairCancellation(t *testing.T) {
	f, a, project, art, _ := launcherRepairFixture(t, false)
	before := launcherTestRead(t, f.paths.Manifest)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a.ctx = ctx
	start := time.Now()
	if _, err := a.repairLauncherArtifact(project, art); err == nil {
		t.Fatal("ignored cancellation")
	}
	if time.Since(start) > time.Second {
		t.Fatal("slow cancellation")
	}
	if !bytes.Equal(before, launcherTestRead(t, f.paths.Manifest)) {
		t.Fatal("cancelled repair mutated files")
	}
}

// A package upgrade replaces the public executable before repair starts. That
// replacement is expected only at this process's exact executable path; an
// arbitrary replacement of an explicitly selected CLI must still be refused.
func TestLauncherManagedRepairAdoptsCurrentPublicExecutable(t *testing.T) {
	for _, defaultCLI := range []bool{false, true} {
		t.Run(fmt.Sprint(defaultCLI), func(t *testing.T) {
			f, a, project, art, _ := launcherRepairFixture(t, false)
			var meta launcherManaged
			if err := json.Unmarshal(launcherTestRead(t, art.Path), &meta); err != nil {
				t.Fatal(err)
			}
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			meta.PublicBinDefault = defaultCLI
			meta.PublicBin = exe
			meta.Runtime.VecnetBin = exe
			manifest := launcherManagedJSON(meta.Runtime)
			meta.ManifestSHA256 = launcherHash(manifest)
			template := launcherTestRead(t, filepath.Join(meta.Runtime.Snapshot, "connectors/launcher/systemd/vecnet-launcher-profile.service.in"))
			unit, err := launcherUnit(template, meta.Runtime, meta.ConfigPath, meta.VecnetConfig, meta.Home, meta.Path)
			if err != nil {
				t.Fatal(err)
			}
			meta.UnitSHA256 = launcherHash([]byte(unit))
			// BinarySHA256 still records the old package's bytes, as a real upgrade does.
			raw := launcherManagedJSON(meta)
			art.Hash = launcherHash(raw)
			for path, data := range map[string][]byte{art.Path: raw, f.paths.Manifest: manifest, f.paths.Unit: []byte(unit)} {
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			_, err = a.repairLauncherArtifact(project, art)
			if defaultCLI && err != nil {
				t.Fatal(err)
			}
			if !defaultCLI && err == nil {
				t.Fatal("adopted changed explicitly selected CLI")
			}
		})
	}
}

func TestLauncherManagedRepairLockContention(t *testing.T) {
	f, a, project, art, _ := launcherRepairFixture(t, false)
	lock, err := os.OpenFile(f.paths.Manifest+".lock", os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	held, err := launcherTryLock(lock)
	if err != nil || !held {
		t.Fatalf("fixture lock %v %v", held, err)
	}
	before := launcherTestRead(t, art.Path)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	a.ctx = ctx
	if _, err = a.repairLauncherArtifact(project, art); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("contention did not respect cancellation: %v", err)
	}
	if !bytes.Equal(before, launcherTestRead(t, art.Path)) {
		t.Fatal("contended repair published metadata")
	}
}

func TestLauncherManagedRepairResumesEveryAuthorizedPublication(t *testing.T) {
	for _, active := range []bool{false, true} {
		for _, mask := range []int{0, 1, 2, 3} {
			t.Run(fmt.Sprintf("active=%t/partial=%d", active, mask), func(t *testing.T) {
				f, a, project, art, state := launcherRepairFixture(t, active)
				before := launcherTestRead(t, art.Path)
				os.WriteFile(filepath.Join(state, "fail-reload"), nil, 0o600)
				if _, err := a.repairLauncherArtifact(project, art); err == nil {
					t.Fatal("expected pending reload")
				} else {
					t.Logf("first repair error: %v", err)
					if !strings.Contains(err.Error(), "systemctl daemon-reload failed:") {
						t.Fatalf("repair did not reach pending reload: %v", err)
					}
				}
				var intent launcherRepairIntent
				if err := json.Unmarshal(launcherTestRead(t, filepath.Join(filepath.Dir(art.Path), "repair-pending.json")), &intent); err != nil {
					t.Fatal(err)
				}
				unit, manifest := intent.OldUnit, intent.OldManifest
				if mask&1 != 0 {
					unit = intent.NewUnit
				}
				if mask&2 != 0 {
					manifest = intent.NewManifest
				}
				os.WriteFile(f.paths.Unit, unit, 0o600)
				os.WriteFile(f.paths.Manifest, manifest, 0o600)
				if !bytes.Equal(before, launcherTestRead(t, art.Path)) {
					t.Fatal("metadata advanced before activation")
				}
				os.Remove(filepath.Join(state, "fail-reload"))
				done, err := a.repairLauncherArtifact(project, art)
				if err != nil {
					t.Fatal(err)
				}
				if done.Hash == art.Hash {
					t.Fatal("resumed stage not applied")
				}
				if string(launcherTestRead(t, filepath.Join(state, "active"))) == "active" != active {
					t.Fatal("resume changed original stopped intent")
				}
			})
		}
	}
}

func TestLauncherManagedRepairPendingDriftPreserved(t *testing.T) {
	for _, kind := range []string{"unit", "manifest", "intent", "config", "metadata", "private-cli"} {
		t.Run(kind, func(t *testing.T) {
			f, a, project, art, state := launcherRepairFixture(t, true)
			os.WriteFile(filepath.Join(state, "fail-reload"), nil, 0o600)
			if _, err := a.repairLauncherArtifact(project, art); err == nil {
				t.Fatal("expected pending reload")
			}
			os.Remove(filepath.Join(state, "fail-reload"))
			target := f.paths.Unit
			switch kind {
			case "manifest":
				target = f.paths.Manifest
			case "intent":
				target = filepath.Join(filepath.Dir(art.Path), "repair-pending.json")
			case "config":
				target = f.paths.Config
			case "metadata":
				target = art.Path
			case "private-cli":
				var m launcherInstall
				json.Unmarshal(launcherTestRead(t, f.paths.Manifest), &m)
				target = m.VecnetBin
				os.Chmod(target, 0o700)
			}
			if err := os.WriteFile(target, []byte("customized during repair\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			before := launcherTestRead(t, target)
			if _, err := a.repairLauncherArtifact(project, art); err == nil {
				t.Fatal("accepted pending drift")
			}
			if !bytes.Equal(before, launcherTestRead(t, target)) {
				t.Fatal("overwrote pending customization")
			}
		})
	}
}

func TestLauncherManagedRepairUnsafePathsPreserved(t *testing.T) {
	for _, kind := range []string{"unit-mode", "config-mode", "metadata-mode", "snapshot-mode", "unit-symlink", "manifest-symlink", "metadata-symlink", "snapshot-symlink", "config-symlink", "node-symlink", "node-mode"} {
		t.Run(kind, func(t *testing.T) {
			f, a, project, art, _ := launcherRepairFixture(t, false)
			target := f.paths.Unit
			switch strings.Split(kind, "-")[0] {
			case "config":
				target = f.paths.Config
			case "metadata":
				target = art.Path
			case "manifest":
				target = f.paths.Manifest
			case "node":
				var m launcherInstall
				json.Unmarshal(launcherTestRead(t, f.paths.Manifest), &m)
				target = m.Node
			case "snapshot":
				var m launcherInstall
				json.Unmarshal(launcherTestRead(t, f.paths.Manifest), &m)
				target = m.Entry
			}
			if strings.HasSuffix(kind, "mode") {
				if err := os.Chmod(target, 0o640); err != nil {
					t.Fatal(err)
				}
			} else {
				launcherTestMoveToSymlink(t, target)
			}
			before := launcherTestRead(t, target)
			if _, err := a.repairLauncherArtifact(project, art); err == nil {
				t.Fatal("accepted unsafe ownership path")
			}
			if !bytes.Equal(before, launcherTestRead(t, target)) {
				t.Fatal("modified unsafe path")
			}
		})
	}
}

func TestLauncherManagedRepairDefaultCLIMoves(t *testing.T) {
	for _, oldMissing := range []bool{false, true} {
		t.Run(fmt.Sprint(oldMissing), func(t *testing.T) {
			f, a, project, art, _ := launcherRepairFixture(t, false)
			var meta launcherManaged
			if err := json.Unmarshal(launcherTestRead(t, art.Path), &meta); err != nil {
				t.Fatal(err)
			}
			meta.PublicBinDefault = true
			raw := launcherManagedJSON(meta)
			art.Hash = launcherHash(raw)
			if err := os.WriteFile(art.Path, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			// Current executable lives elsewhere. The old package location may already
			// have been removed, or may contain a newer package's bytes.
			if oldMissing {
				if err := os.Remove(meta.PublicBin); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.WriteFile(meta.PublicBin, []byte("#!/bin/sh\nexit 42\n"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := a.repairLauncherArtifact(project, art); err != nil {
				t.Fatal(err)
			}
			var manifest launcherInstall
			if err := json.Unmarshal(launcherTestRead(t, f.paths.Manifest), &manifest); err != nil {
				t.Fatal(err)
			}
			executable, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(launcherTestRead(t, manifest.VecnetBin), launcherTestRead(t, executable)) {
				t.Fatal("default path migration did not stage current CLI")
			}
		})
	}
}

// launcherTestSecondProject adds a project to the launcher and enrolls it.
func launcherTestSecondProject(t *testing.T, f launcherFixture, a *app) {
	t.Helper()
	var config map[string]any
	if err := json.Unmarshal(launcherTestRead(t, f.paths.Config), &config); err != nil {
		t.Fatal(err)
	}
	extra := filepath.Join(f.env["HOME"], "another-project")
	if err := os.Mkdir(extra, 0o700); err != nil {
		t.Fatal(err)
	}
	config["projects"].(map[string]any)["second"] = map[string]any{"repo_root": extra, "base_ref": "HEAD"}
	raw, _ := json.Marshal(config)
	if err := os.WriteFile(f.paths.Config, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	var old launcherInstall
	if err := json.Unmarshal(launcherTestRead(t, f.paths.Manifest), &old); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := f.run(t, "install", "--source", old.Source, "--vecnet-bin", old.VecnetBin, "--write"); code != 0 {
		t.Fatal(errs)
	}
	// This second explicit fixture install likewise models a previous normal
	// release rather than custom code; enroll both roots with that evidence.
	path := filepath.Join(filepath.Dir(f.paths.Manifest), "managed.json")
	var fixtureMeta launcherManaged
	if err := json.Unmarshal(launcherTestRead(t, path), &fixtureMeta); err != nil {
		t.Fatal(err)
	}
	fixtureMeta.SourceDefault = true
	if err := os.WriteFile(path, launcherManagedJSON(fixtureMeta), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, root := range fixtureMeta.ProjectRoots {
		if err := a.registerLocalArtifactForProject(root, path, "launcher-profile", fixtureMeta.Version, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLauncherManagedRepairConvergesMultipleRegisteredRoots(t *testing.T) {
	f, a, _, _, _ := launcherRepairFixture(t, false)
	launcherTestSecondProject(t, f, a)
	projects, err := a.localProjects()
	if err != nil {
		t.Fatal(err)
	}
	refreshed := ""
	count := 0
	for _, p := range projects {
		for _, art := range p.Artifacts {
			if art.Kind != "launcher-profile" {
				continue
			}
			done, err := a.repairLauncherArtifact(p.Root, art)
			if err != nil {
				t.Fatal(err)
			}
			if refreshed != "" && done.Hash != refreshed {
				t.Fatal("shared profile generations diverged")
			}
			refreshed = done.Hash
			count++
		}
	}
	if count != 2 {
		t.Fatalf("expected two independently registered roots, got %d", count)
	}
	// The helper intentionally leaves the registry unchanged. The complete
	// maintenance caller must adopt the verified new generation for both roots.
	for attempt := 0; attempt < 2; attempt++ {
		if err := a.repairLocalProjectsAfterRuntime(nil); err != nil {
			t.Fatalf("caller attempt %d: %v", attempt, err)
		}
		projects, err := a.localProjects()
		if err != nil {
			t.Fatal(err)
		}
		found := 0
		for _, project := range projects {
			for _, artifact := range project.Artifacts {
				if artifact.Kind != "launcher-profile" {
					continue
				}
				found++
				if artifact.Hash != refreshed || project.Status != "ready" || project.AppliedDigest == "" {
					t.Fatalf("shared project did not converge: %#v", project)
				}
			}
		}
		if found != 2 {
			t.Fatalf("lost registered roots: %d", found)
		}
	}
}

func TestLauncherManagedRepairPreservesExplicitCustomSource(t *testing.T) {
	f, a, project, art, state := launcherRepairFixture(t, true)
	var meta launcherManaged
	if err := json.Unmarshal(launcherTestRead(t, art.Path), &meta); err != nil {
		t.Fatal(err)
	}
	// This source fixture deliberately differs from the embedded runtime.
	meta.SourceDefault = false
	raw := launcherManagedJSON(meta)
	art.Hash = launcherHash(raw)
	if err := os.WriteFile(art.Path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	beforeUnit := launcherTestRead(t, f.paths.Unit)
	beforeManifest := launcherTestRead(t, f.paths.Manifest)
	if _, err := a.repairLauncherArtifact(project, art); err == nil {
		t.Fatal("replaced explicitly selected custom source with embedded assets")
	}
	if !bytes.Equal(beforeUnit, launcherTestRead(t, f.paths.Unit)) || !bytes.Equal(beforeManifest, launcherTestRead(t, f.paths.Manifest)) || !bytes.Equal(raw, launcherTestRead(t, art.Path)) {
		t.Fatal("modified explicit custom-source installation")
	}
	if log := string(launcherTestRead(t, filepath.Join(state, "commands"))); strings.Contains(log, "daemon-reload") || strings.Contains(log, "restart") {
		t.Fatal("activated custom-source replacement")
	}
}

func TestLauncherManagedRepairExplicitBundledSource(t *testing.T) {
	f, a, project, _, _ := launcherRepairFixture(t, false)
	source, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	var old launcherInstall
	if err := json.Unmarshal(launcherTestRead(t, f.paths.Manifest), &old); err != nil {
		t.Fatal(err)
	}
	// Explicit selection is safe to adopt only while the recorded complete
	// source inventory is byte-identical to this executable's embedded bundle.
	if code, _, errs := f.run(t, "install", "--source", source, "--vecnet-bin", old.VecnetBin, "--write"); code != 0 {
		t.Fatal(errs)
	}
	projects, err := a.localProjects()
	if err != nil {
		t.Fatal(err)
	}
	var art localArtifact
	for _, p := range projects {
		if p.Root == project {
			for _, v := range p.Artifacts {
				if v.Kind == "launcher-profile" {
					art = v
				}
			}
		}
	}
	if _, err := a.repairLauncherArtifact(project, art); err != nil {
		t.Fatal(err)
	}
}

// A real restart can stop the old process and leave failed/failed. Retrying
// must use the validated original active intent, without an external reset.
func TestLauncherManagedRepairResumesFailedRestart(t *testing.T) {
	_, a, project, art, state := launcherRepairFixture(t, true)
	before := launcherTestRead(t, art.Path)
	if err := os.WriteFile(filepath.Join(state, "fail-restart"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.repairLauncherArtifact(project, art); err == nil {
		t.Fatal("failed restart advanced repair")
	}
	if got := string(launcherTestRead(t, filepath.Join(state, "active"))); got != "failed" {
		t.Fatalf("restart fixture did not enter failed state: %s", got)
	}
	if !bytes.Equal(before, launcherTestRead(t, art.Path)) {
		t.Fatal("failed restart advanced metadata")
	}
	if err := os.Remove(filepath.Join(state, "fail-restart")); err != nil {
		t.Fatal(err)
	}
	done, err := a.repairLauncherArtifact(project, art)
	if err != nil {
		t.Fatalf("validated failed/failed restart could not resume: %v", err)
	}
	if done.Hash == art.Hash || string(launcherTestRead(t, filepath.Join(state, "active"))) != "active" {
		t.Fatal("failed restart did not recover original active intent")
	}
}

func TestLauncherManagedRepairRefusesUnrelatedFailedState(t *testing.T) {
	for _, scenario := range []string{"no-intent", "dropins", "fragment", "publication"} {
		t.Run(scenario, func(t *testing.T) {
			f, a, project, art, state := launcherRepairFixture(t, true)
			if scenario != "no-intent" {
				if err := os.WriteFile(filepath.Join(state, "fail-reload"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err := a.repairLauncherArtifact(project, art); err == nil {
					t.Fatal("fixture did not leave pending repair")
				}
				if err := os.Remove(filepath.Join(state, "fail-reload")); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(state, "active"), []byte("failed"), 0o600); err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "dropins":
				os.WriteFile(filepath.Join(state, "dropins"), []byte("/custom.conf"), 0o600)
			case "fragment":
				os.WriteFile(filepath.Join(state, "fragment"), []byte("/custom.service"), 0o600)
			case "publication":
				os.WriteFile(f.paths.Unit, []byte("custom unit after failed startup\n"), 0o600)
			}
			unit := launcherTestRead(t, f.paths.Unit)
			manifest := launcherTestRead(t, f.paths.Manifest)
			meta := launcherTestRead(t, art.Path)
			if err := os.WriteFile(filepath.Join(state, "commands"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := a.repairLauncherArtifact(project, art); err == nil {
				t.Fatal("accepted unrelated or drifted failed state")
			}
			if !bytes.Equal(unit, launcherTestRead(t, f.paths.Unit)) || !bytes.Equal(manifest, launcherTestRead(t, f.paths.Manifest)) || !bytes.Equal(meta, launcherTestRead(t, art.Path)) {
				t.Fatal("failed-state refusal changed publications")
			}
			log := string(launcherTestRead(t, filepath.Join(state, "commands")))
			if strings.Contains(log, "restart") || strings.Contains(log, "daemon-reload") {
				t.Fatalf("unrelated failed state triggered manager changes: %s", log)
			}
		})
	}
}

// All projects of a launcher share its restart, so one that is not up is waited for
// once in a pass, and each project says why it is pending.
func TestLauncherRepairWaitsOnceForAllProjects(t *testing.T) {
	localPolicyVersion(t, "0.2.8")
	f, a, _, _, state := launcherRepairFixture(t, true)
	launcherTestSecondProject(t, f, a)
	localVersion = "0.3.0"
	launcherTestOnRestart(t, state, "on-restart", `printf activating > "$state/active"`)
	if err := a.repairLocalProjectsAfterRuntime(nil); err == nil || !strings.Contains(err.Error(), "does not stay up") {
		t.Fatalf("no failure: %v", err)
	}
	projects, err := a.localProjects()
	if err != nil {
		t.Fatal(err)
	}
	waiting := 0
	for _, p := range projects {
		if len(p.Artifacts) > 0 && p.Status == "pending" && strings.Contains(p.Error, "does not stay up") {
			waiting++
		}
	}
	if n := strings.Count(launcherTestCommands(t, state), "--user restart "); n != 1 || waiting != 2 {
		t.Fatalf("%d restarts, %d pending projects", n, waiting)
	}
}

// An enabled launcher that is not running keeps its start command in
// repair --status across later background repairs until it runs again; a
// disabled launcher is not mentioned; a failed unit says so and names journalctl.
func TestLauncherRepairKeepsStoppedLauncherNoteAcrossBackgroundPasses(t *testing.T) {
	localPolicyBudget(t)
	f, _, _, _, state := launcherUpgradeFixture(t, true)
	write := func(name, val string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(state, name), []byte(val), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) (int, string, string) {
		t.Helper()
		var out, errs bytes.Buffer
		code := RunContext(t.Context(), args, strings.NewReader(""), &out, &errs, func(k string) string { return f.env[k] })
		return code, out.String(), errs.String()
	}
	write("enabled", "enabled")
	write("active", "failed")

	// First pass upgrades the failed enabled launcher, resets failed -> inactive, and records the note.
	if code, _, errs := run("repair", "--background"); code != 0 {
		t.Fatalf("first repair exit %d: %s", code, errs)
	}
	code, status1, errs := run("repair", "--status")
	if code != 0 || !strings.Contains(status1, "launcher install --write --start") || !strings.Contains(status1, "journalctl --user -u "+filepath.Base(f.paths.Unit)) {
		t.Fatalf("after first repair (exit %d, err=%s):\n%s", code, errs, status1)
	}
	if n := strings.Count(status1, "launcher install --write --start"); n != 1 {
		t.Fatalf("expected 1 start command line after upgrade, got %d:\n%s", n, status1)
	}

	// Next periodic background repair (current == target, inactive & enabled) must keep the start command.
	if code, _, errs := run("repair", "--background"); code != 0 {
		t.Fatalf("second repair exit %d: %s", code, errs)
	}
	code, status2, errs := run("repair", "--status")
	if code != 0 || !strings.Contains(status2, "is enabled but not running") || !strings.Contains(status2, "launcher install --write --start") {
		t.Fatalf("after second repair (exit %d, err=%s):\n%s", code, errs, status2)
	}
	if n := strings.Count(status2, "launcher install --write --start"); n != 1 {
		t.Fatalf("expected 1 start command line on steady-state repair, got %d:\n%s", n, status2)
	}

	// Once the launcher runs, the next background repair drops the note.
	write("active", "active")
	if code, _, errs := run("repair", "--background"); code != 0 {
		t.Fatalf("running repair exit %d: %s", code, errs)
	}
	code, status3, _ := run("repair", "--status")
	if code != 0 || strings.Contains(status3, "launcher install --write --start") || strings.Contains(status3, "not running") {
		t.Fatalf("while running, note stayed (exit %d):\n%s", code, status3)
	}

	// A disabled stopped launcher is not mentioned.
	write("enabled", "disabled")
	write("active", "inactive")
	if code, _, errs := run("repair", "--background"); code != 0 {
		t.Fatalf("disabled repair exit %d: %s", code, errs)
	}
	code, status4, _ := run("repair", "--status")
	if code != 0 || strings.Contains(status4, "launcher install --write --start") || strings.Contains(status4, "not running") {
		t.Fatalf("disabled launcher was mentioned (exit %d):\n%s", code, status4)
	}

	// A failed unit at current version says so and names journalctl, once.
	write("enabled", "enabled")
	write("active", "failed")
	_, _, _ = run("repair", "--background")
	code, status5, _ := run("repair", "--status")
	if code != 0 || !strings.Contains(status5, "failed") || !strings.Contains(status5, "journalctl --user -u "+filepath.Base(f.paths.Unit)) || !strings.Contains(status5, "launcher install --write --start") {
		t.Fatalf("failed unit at current version (exit %d):\n%s", code, status5)
	}
	if n := strings.Count(status5, "launcher install --write --start"); n != 1 {
		t.Fatalf("expected 1 start command line for failed unit, got %d:\n%s", n, status5)
	}

	// Upgrade of an enabled launcher stopped before vs during pending upgrade emits one line, never two.
	for wasActive, want := range map[bool]string{true: "stays stopped", false: "is enabled but not running"} {
		t.Run(fmt.Sprintf("one_line_wasActive=%t", wasActive), func(t *testing.T) {
			_, a2, proj2, art2, st2 := launcherUpgradeFixture(t, wasActive)
			if err := os.WriteFile(filepath.Join(st2, "enabled"), []byte("enabled"), 0o600); err != nil {
				t.Fatal(err)
			}
			var notes []string
			a2.repairNote = func(note string) { notes = append(notes, note) }
			if wasActive {
				launcherTestOnRestart(t, st2, "fail-reload", "")
				if _, err := a2.repairLauncherArtifactFor(proj2, art2, true); err == nil {
					t.Fatal("expected fail-reload")
				}
				os.Remove(filepath.Join(st2, "fail-reload"))
				if err := os.WriteFile(filepath.Join(st2, "active"), []byte("inactive"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := a2.repairLauncherArtifactFor(proj2, art2, true); err != nil {
				t.Fatal(err)
			}
			if len(notes) != 1 || !strings.Contains(notes[0], want) || !strings.Contains(notes[0], "launcher install --write --start") {
				t.Fatalf("notes=%q want 1 containing %q", notes, want)
			}
		})
	}
}

// One launcher produces one note per repair pass even when multiple projects
// enroll it, keeping the first note; two launchers still produce two notes.
func TestLauncherRepairNotePerLauncherAcrossProjects(t *testing.T) {
	enrollSecondProject := func(t *testing.T, a *app, proj1, proj2 string, art localArtifact) {
		t.Helper()
		var meta launcherManaged
		if err := json.Unmarshal(launcherTestRead(t, art.Path), &meta); err != nil {
			t.Fatal(err)
		}
		roots := append(append([]string(nil), meta.ProjectRoots...), proj2)
		slices.Sort(roots)
		meta.ProjectRoots = roots
		if err := os.WriteFile(art.Path, launcherManagedJSON(meta), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, pr := range []string{proj1, proj2} {
			w := *a
			w.localProjectRoot = pr
			if _, err := w.observeLocalProject(meta.Version, time.Now()); err != nil {
				t.Fatal(err)
			}
			if err := w.registerLocalArtifactForProject(pr, art.Path, "launcher-profile", meta.Version, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
	}

	for _, tc := range []struct {
		name      string
		wasActive bool
		wantFirst string
	}{
		{name: "failed", wasActive: true, wantFirst: "because it had failed"},
		{name: "stopped_while_pending", wasActive: true, wantFirst: "stays stopped"},
		{name: "already_stopped", wasActive: false, wantFirst: "is enabled but not running"},
	} {
		t.Run("one_launcher_two_projects/"+tc.name, func(t *testing.T) {
			localPolicyBudget(t)
			f, a, proj1, art, state := launcherUpgradeFixture(t, tc.wasActive)
			proj2 := t.TempDir()
			if err := os.Chmod(proj2, 0o700); err != nil {
				t.Fatal(err)
			}
			enrollSecondProject(t, a, proj1, proj2, art)

			write := func(name, val string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(state, name), []byte(val), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			run := func(args ...string) (int, string, string) {
				t.Helper()
				var out, errs bytes.Buffer
				code := RunContext(t.Context(), args, strings.NewReader(""), &out, &errs, func(k string) string { return f.env[k] })
				return code, out.String(), errs.String()
			}

			write("enabled", "enabled")
			switch tc.name {
			case "failed":
				write("active", "failed")
			case "stopped_while_pending":
				launcherTestOnRestart(t, state, "fail-reload", "")
				if code, _, _ := run("repair", "--background"); code == 0 {
					t.Fatal("expected fail-reload to leave pending repair")
				}
				os.Remove(filepath.Join(state, "fail-reload"))
				write("active", "inactive")
			case "already_stopped":
				write("active", "inactive")
			}

			// Pass 1: upgrade finishes while stopped; first note wins, one line total.
			if code, out, errs := run("repair", "--background"); code != 0 {
				t.Fatalf("first repair exit %d: stdout=%q stderr=%q", code, out, errs)
			}
			code, status1, errs := run("repair", "--status")
			if code != 0 {
				t.Fatalf("first status exit %d: %s", code, errs)
			}
			if n := strings.Count(status1, "launcher install --write --start"); n != 1 {
				t.Fatalf("pass 1: want 1 start command line for 1 launcher across 2 projects, got %d:\n%s", n, status1)
			}
			if !strings.Contains(status1, tc.wantFirst) {
				t.Fatalf("pass 1: want first note %q in:\n%s", tc.wantFirst, status1)
			}
			if tc.name != "already_stopped" && strings.Contains(status1, "is enabled but not running") {
				t.Fatalf("pass 1: second project overwrote or added steady-state note:\n%s", status1)
			}

			// Pass 2: steady-state background repair keeps one line for that launcher.
			if code, out, errs := run("repair", "--background"); code != 0 {
				t.Fatalf("second repair exit %d: stdout=%q stderr=%q", code, out, errs)
			}
			code, status2, errs := run("repair", "--status")
			if code != 0 {
				t.Fatalf("second status exit %d: %s", code, errs)
			}
			if n := strings.Count(status2, "launcher install --write --start"); n != 1 {
				t.Fatalf("pass 2: want 1 kept start command line, got %d:\n%s", n, status2)
			}
			if !strings.Contains(status2, "is enabled but not running") {
				t.Fatalf("pass 2: want kept stopped note in:\n%s", status2)
			}
		})
	}

	t.Run("two_launchers_two_projects_keep_two_lines", func(t *testing.T) {
		localPolicyBudget(t)
		localPolicyVersion(t, "0.2.8")
		f, a, proj1, art1, state := launcherRepairFixture(t, true)
		proj2 := t.TempDir()
		if err := os.Chmod(proj2, 0o700); err != nil {
			t.Fatal(err)
		}

		// Add a second launcher profile to the same config and install it at 0.2.8.
		cfg, err := loadConfig(f.env["VECNET_CONFIG"])
		if err != nil {
			t.Fatal(err)
		}
		cfg.Profiles["launcher/second"] = cfg.Profiles["launcher/test"]
		if err := saveConfig(f.env["VECNET_CONFIG"], cfg); err != nil {
			t.Fatal(err)
		}
		run := func(args ...string) (int, string, string) {
			t.Helper()
			var out, errs bytes.Buffer
			code := RunContext(t.Context(), args, strings.NewReader(""), &out, &errs, func(k string) string { return f.env[k] })
			return code, out.String(), errs.String()
		}
		// Temporarily accept install's systemctl calls cleanly.
		if err := os.WriteFile(filepath.Join(f.env["PATH"], "systemctl"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		setup2 := append([]string{"--net", "launcher/second", "launcher"}, append(f.setup, "--write")...)
		if code, _, errs := run(setup2...); code != 0 {
			t.Fatalf("setup second launcher exit %d: %s", code, errs)
		}
		source := launcherTestSource(t)
		if code, _, errs := run("--net", "launcher/second", "launcher", "install", "--source", source, "--vecnet-bin", filepath.Join(f.env["PATH"], "vecnet"), "--write"); code != 0 {
			t.Fatalf("install second launcher exit %d: %s", code, errs)
		}
		projects, err := a.localProjects()
		if err != nil {
			t.Fatal(err)
		}
		var art2 localArtifact
		for _, p := range projects {
			for _, v := range p.Artifacts {
				if v.Kind == "launcher-profile" && v.Path != art1.Path {
					art2 = v
				}
			}
		}
		if art2.Path == "" {
			t.Fatal("second launcher artifact not registered")
		}
		var meta2 launcherManaged
		if err := json.Unmarshal(launcherTestRead(t, art2.Path), &meta2); err != nil {
			t.Fatal(err)
		}
		meta2.SourceDefault = true
		if err := os.WriteFile(art2.Path, launcherManagedJSON(meta2), 0o600); err != nil {
			t.Fatal(err)
		}
		// Enroll both projects in both launchers.
		enrollSecondProject(t, a, proj1, proj2, art1)
		enrollSecondProject(t, a, proj1, proj2, art2)

		unit1, unit2 := filepath.Base(f.paths.Unit), filepath.Base(meta2.UnitPath)
		unitsDir := filepath.Dir(f.paths.Unit)
		writeUnit := func(unitName, field, val string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(state, unitName+"."+field), []byte(val), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		writeUnit(unit1, "enabled", "enabled")
		writeUnit(unit1, "active", "failed")
		writeUnit(unit2, "enabled", "enabled")
		writeUnit(unit2, "active", "inactive")

		script := fmt.Sprintf(`#!/bin/sh
state=%s
units=%s
case "$2" in
 show)
  u="$3"
  unit="$units/$u"
  active=$(/bin/cat "$state/$u.active")
  printf 'LoadState=loaded\nActiveState=%%s\n' "$active"
  if [ "$active" = active ]; then echo SubState=running; elif [ "$active" = failed ]; then echo SubState=failed; else echo SubState=dead; fi
  printf 'UnitFileState=%%s\nFragmentPath=%%s\nDropInPaths=\n' "$(/bin/cat "$state/$u.enabled")" "$unit"
  command=$(/bin/sed -n 's/^ExecStart=//p' "$unit" | /bin/sed 's/"//g')
  node=${command%%%% *}
  printf 'ExecStart={ path=%%s ; argv[]=%%s ; ignore_errors=no ; }\n' "$node" "$command"
  if [ "$active" = active ]; then echo "MainPID=$$"; else echo MainPID=0; fi
  echo Result=success
  echo ExecMainCode=0
  echo ExecMainStatus=0
  ;;
 daemon-reload) ;;
 reset-failed)
  u="$3"
  if [ "$(/bin/cat "$state/$u.active")" = failed ]; then printf inactive > "$state/$u.active"; fi
  ;;
 *) exit 1 ;;
esac
`, shellLauncherTestQuote(state), shellLauncherTestQuote(unitsDir))
		if err := os.WriteFile(filepath.Join(f.env["PATH"], "systemctl"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}

		localVersion = "0.3.0"
		// Pass 1: upgrade both launchers; 2 projects each, still 2 lines total (1 per launcher).
		if code, out, errs := run("repair", "--background"); code != 0 {
			t.Fatalf("pass 1 repair exit %d: stdout=%q stderr=%q", code, out, errs)
		}
		code, status1, errs := run("repair", "--status")
		if code != 0 {
			t.Fatalf("pass 1 status exit %d: %s", code, errs)
		}
		if n := strings.Count(status1, "launcher install --write --start"); n != 2 {
			t.Fatalf("pass 1: want 2 lines for 2 launchers, got %d:\n%s", n, status1)
		}
		if !strings.Contains(status1, "launcher launcher/test is stopped, and its upgrade") || !strings.Contains(status1, "launcher launcher/second is enabled but not running") {
			t.Fatalf("pass 1: unexpected notes for two launchers:\n%s", status1)
		}

		// Pass 2: steady-state background repair keeps 2 lines (1 per launcher).
		if code, out, errs := run("repair", "--background"); code != 0 {
			t.Fatalf("pass 2 repair exit %d: stdout=%q stderr=%q", code, out, errs)
		}
		code, status2, errs := run("repair", "--status")
		if code != 0 {
			t.Fatalf("pass 2 status exit %d: %s", code, errs)
		}
		if n := strings.Count(status2, "launcher install --write --start"); n != 2 {
			t.Fatalf("pass 2: want 2 kept lines for 2 launchers, got %d:\n%s", n, status2)
		}
		if !strings.Contains(status2, "launcher launcher/test is enabled but not running") || !strings.Contains(status2, "launcher launcher/second is enabled but not running") {
			t.Fatalf("pass 2: unexpected kept notes for two launchers:\n%s", status2)
		}
	})
}

// When systemd cancels our restart job because the user stopped the launcher,
// the next repair must install without starting it and without an unasked note.
func TestLauncherRepairClearsRestartingWhenRestartJobIsCanceled(t *testing.T) {
	for _, tc := range []struct {
		name, active, result string
		automatic            bool
	}{
		{"explicit stopped after timeout", "failed", "timeout", false},
		{"automatic stopped after timeout", "failed", "timeout", true},
		{"automatic stopped cleanly", "inactive", "success", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, a, project, art, state := launcherUpgradeFixture(t, true)
			if err := os.WriteFile(filepath.Join(state, "enabled"), []byte("enabled"), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.automatic {
				// Make an automatic repair overdue so Unasked is set before the restart.
				if err := os.Remove(filepath.Join(f.paths.State, launcherStatusFile)); err != nil {
					t.Fatal(err)
				}
				oldDefer := launcherDeferred{Schema: 1, At: time.Now().Add(-launcherDeferral - time.Minute), Sessions: -1, Why: "this version does not say how many", Since: time.Now().Add(-launcherUnknownLimit - time.Hour)}
				if err := os.WriteFile(filepath.Join(filepath.Dir(art.Path), launcherDeferredFile), launcherManagedJSON(oldDefer), 0o600); err != nil {
					t.Fatal(err)
				}
				oldSpeak := launcherSpeakLimit
				launcherSpeakLimit = 0
				t.Cleanup(func() { launcherSpeakLimit = oldSpeak })
			}

			var unasked []launcherUnasked
			a.repairUnasked = func(u launcherUnasked) { unasked = append(unasked, u) }

			msg := fmt.Sprintf("Job for %s canceled.\n", filepath.Base(f.paths.Unit))
			if err := os.WriteFile(filepath.Join(state, "fail-restart"), []byte(msg), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(state, "fail-restart-active"), []byte(tc.active), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(state, "result"), []byte(tc.result), 0o600); err != nil {
				t.Fatal(err)
			}

			if _, err := a.repairLauncherArtifactFor(project, art, tc.automatic); err == nil {
				t.Fatal("canceled restart counted as done")
			}

			var intent launcherRepairIntent
			if err := json.Unmarshal(launcherTestRead(t, filepath.Join(filepath.Dir(art.Path), "repair-pending.json")), &intent); err != nil {
				t.Fatal(err)
			}
			if intent.Restarting || intent.Unasked != "" {
				t.Fatalf("canceled restart left Restarting=%t Unasked=%q", intent.Restarting, intent.Unasked)
			}

			if err := os.Remove(filepath.Join(state, "fail-restart")); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(state, "fail-restart-active")); err != nil {
				t.Fatal(err)
			}
			done, err := a.repairLauncherArtifactFor(project, art, true)
			if err != nil || done.Version != "0.3.0" {
				t.Fatalf("next repair failed: %+v %v", done, err)
			}
			if got := string(launcherTestRead(t, filepath.Join(state, "active"))); got != "inactive" {
				t.Fatalf("next repair started the stopped launcher: %s", got)
			}
			if len(unasked) != 0 {
				t.Fatalf("unexpected unasked notice: %+v", unasked)
			}
		})
	}
}

// When a failed restart changes nothing and the same process runs on, a later stop
// by the user must leave the launcher stopped on the next repair.
func TestLauncherRepairClearsRestartingWhenRestartLeavesSameProcess(t *testing.T) {
	for _, tc := range []struct {
		name      string
		overdue   bool
		userStops bool
	}{
		{"plain then user stops", false, true},
		{"overdue then user stops", true, true},
		{"plain and still running", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, a, project, art, state := launcherUpgradeFixture(t, true)
			if err := os.WriteFile(filepath.Join(state, "enabled"), []byte("enabled"), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.overdue {
				if err := os.Remove(filepath.Join(f.paths.State, launcherStatusFile)); err != nil {
					t.Fatal(err)
				}
				oldDefer := launcherDeferred{Schema: 1, At: time.Now().Add(-launcherDeferral - time.Minute), Sessions: -1, Why: "this version does not say how many", Since: time.Now().Add(-launcherUnknownLimit - time.Hour)}
				if err := os.WriteFile(filepath.Join(filepath.Dir(art.Path), launcherDeferredFile), launcherManagedJSON(oldDefer), 0o600); err != nil {
					t.Fatal(err)
				}
				oldSpeak := launcherSpeakLimit
				launcherSpeakLimit = 0
				t.Cleanup(func() { launcherSpeakLimit = oldSpeak })
			}

			var unasked []launcherUnasked
			a.repairUnasked = func(u launcherUnasked) { unasked = append(unasked, u) }

			if err := os.WriteFile(filepath.Join(state, "fail-restart"), []byte("Failed to restart: Connection timed out\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(state, "fail-restart-active"), []byte("active"), 0o600); err != nil {
				t.Fatal(err)
			}

			if _, err := a.repairLauncherArtifactFor(project, art, true); err == nil {
				t.Fatal("failed restart counted as done")
			}

			var intent launcherRepairIntent
			if err := json.Unmarshal(launcherTestRead(t, filepath.Join(filepath.Dir(art.Path), "repair-pending.json")), &intent); err != nil {
				t.Fatal(err)
			}
			if intent.Restarting || intent.Unasked != "" {
				t.Fatalf("no-effect restart left Restarting=%t Unasked=%q", intent.Restarting, intent.Unasked)
			}

			if err := os.Remove(filepath.Join(state, "fail-restart")); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(state, "fail-restart-active")); err != nil {
				t.Fatal(err)
			}
			if tc.userStops {
				if err := os.WriteFile(filepath.Join(state, "active"), []byte("inactive"), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			done, err := a.repairLauncherArtifactFor(project, art, true)
			if err != nil || done.Version != "0.3.0" {
				t.Fatalf("next repair failed: %+v %v", done, err)
			}
			wantActive := "active"
			if tc.userStops {
				wantActive = "inactive"
			}
			if got := string(launcherTestRead(t, filepath.Join(state, "active"))); got != wantActive {
				t.Fatalf("after next repair active=%s, want %s", got, wantActive)
			}
			if len(unasked) != 0 {
				t.Fatalf("unexpected unasked notice: %+v", unasked)
			}
		})
	}
}

// A killed repair can leave dot-prefixed temp files beside the managed files.
// The next repair removes only stale regular files matching vecnet's temp pattern
// and leaves newer files, non-regular entries, hard links, and unrelated files alone.
func TestLauncherRepairPrunesStaleTempFiles(t *testing.T) {
	f, a, project, art, _ := launcherUpgradeFixture(t, false)
	managedDir := filepath.Dir(art.Path)
	historyDir := filepath.Join(managedDir, "repair-history")
	if err := os.MkdirAll(historyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	unitDir := filepath.Dir(f.paths.Unit)

	oldTime := time.Now().Add(-2 * time.Hour)
	recentTime := time.Now().Add(-30 * time.Minute)
	touch := func(path string, when time.Time) {
		t.Helper()
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
	}
	writeAged := func(path string, when time.Time) {
		t.Helper()
		if err := os.WriteFile(path, []byte("tmp"), 0o600); err != nil {
			t.Fatal(err)
		}
		touch(path, when)
	}

	// Files that MUST be removed during the upgrade pass.
	removed := []string{
		filepath.Join(managedDir, ".vecnet-managed-0123456789abcdef01234567"),
		filepath.Join(managedDir, ".managed-fedcba9876543210fedcba98"),
		filepath.Join(historyDir, ".vecnet-immutable-0123456789abcdef01234567"),
		filepath.Join(historyDir, ".immutable-fedcba9876543210fedcba98"),
		filepath.Join(unitDir, ".vecnet-managed-0123456789abcdef01234567"),
	}
	for _, p := range removed {
		writeAged(p, oldTime)
	}

	// Files/entries that MUST be kept.
	userTarget := filepath.Join(managedDir, "user-note.txt")
	writeAged(userTarget, oldTime)
	hardTarget := filepath.Join(managedDir, "user-hard.txt")
	writeAged(hardTarget, oldTime)

	kept := []string{
		filepath.Join(managedDir, ".vecnet-managed-111111111111111111111111"), // too recent
		filepath.Join(managedDir, ".managed-222222222222222222222222"),        // too recent
		filepath.Join(managedDir, ".user-dotfile"),                            // unrelated dotfile
		filepath.Join(managedDir, ".vecnet-managed-short"),                    // wrong length
		filepath.Join(managedDir, ".vecnet-managed-0123456789abcdef0123456G"), // non-hex
		filepath.Join(managedDir, ".vecnet-managed-0123456789abcdef0123456A"), // uppercase hex
		filepath.Join(historyDir, ".vecnet-immutable-111111111111111111111111"),
		filepath.Join(historyDir, ".other-history"),
		filepath.Join(unitDir, ".managed-333333333333333333333333"),        // no vecnet prefix in shared unit dir
		filepath.Join(unitDir, ".vecnet-managed-444444444444444444444444"), // too recent in unit dir
		filepath.Join(unitDir, ".other-unit-file"),
		userTarget,
		hardTarget,
	}
	writeAged(kept[0], recentTime)
	writeAged(kept[1], recentTime)
	writeAged(kept[2], oldTime)
	writeAged(kept[3], oldTime)
	writeAged(kept[4], oldTime)
	writeAged(kept[5], oldTime)
	writeAged(kept[6], recentTime)
	writeAged(kept[7], oldTime)
	writeAged(kept[8], oldTime)
	writeAged(kept[9], recentTime)
	writeAged(kept[10], oldTime)

	dirEntry := filepath.Join(managedDir, ".vecnet-managed-555555555555555555555555")
	if err := os.Mkdir(dirEntry, 0o700); err != nil {
		t.Fatal(err)
	}
	touch(dirEntry, oldTime)
	kept = append(kept, dirEntry)

	symEntry := filepath.Join(managedDir, ".vecnet-managed-666666666666666666666666")
	if err := os.Symlink(userTarget, symEntry); err != nil {
		t.Fatal(err)
	}
	kept = append(kept, symEntry)

	hardEntry := filepath.Join(managedDir, ".vecnet-managed-777777777777777777777777")
	if err := os.Link(hardTarget, hardEntry); err != nil {
		t.Fatal(err)
	}
	kept = append(kept, hardEntry)

	// Pass 1: upgrade pass cleans stale temp files.
	done, err := a.repairLauncherArtifactFor(project, art, true)
	if err != nil || done.Version != "0.3.0" {
		t.Fatalf("upgrade failed: %+v %v", done, err)
	}
	for _, p := range removed {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("upgrade pass did not remove stale temp %s: %v", p, err)
		}
	}
	for _, p := range kept {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("upgrade pass removed %s: %v", p, err)
		}
	}

	// Pass 2: steady-state pass (already at 0.3.0) also cleans newly aged temp files.
	laterTemp := filepath.Join(managedDir, ".vecnet-managed-888888888888888888888888")
	writeAged(laterTemp, oldTime)
	laterUnitTemp := filepath.Join(unitDir, ".vecnet-managed-999999999999999999999999")
	writeAged(laterUnitTemp, oldTime)
	if _, err := a.repairLauncherArtifactFor(project, done, true); err != nil {
		t.Fatalf("steady-state repair failed: %v", err)
	}
	for _, p := range []string{laterTemp, laterUnitTemp} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("steady-state pass did not remove stale temp %s: %v", p, err)
		}
	}
	for _, p := range kept {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("steady-state pass removed %s: %v", p, err)
		}
	}
}

// When the unit or manifest was edited outside repair, the refusal names the exact
// install command for the installation's saved choices, quoted for the target shell.
func TestLauncherRepairRefusesChangedUnitOrManifestWithCommand(t *testing.T) {
	for _, goos := range []string{"linux", "windows"} {
		for _, target := range []string{"unit", "manifest"} {
			t.Run(goos+"/"+target, func(t *testing.T) {
				setShellOS(t, goos)
				f, a, project, art, _ := launcherUpgradeFixture(t, false)
				meta := launcherTestMetaAt(t, art.Path)
				// Add a choice with spaces so shellQuote differences between POSIX and Windows are exercised.
				meta.PublicBinDefault = false
				meta.PublicBin = filepath.Join(filepath.Dir(art.Path), "my vecnet")
				meta.Runtime.VecnetBin = meta.PublicBin
				rawMeta := launcherManagedJSON(meta)
				if err := os.WriteFile(art.Path, rawMeta, 0o600); err != nil {
					t.Fatal(err)
				}
				art.Hash = launcherHash(rawMeta)

				if target == "unit" {
					unit := append(launcherTestRead(t, f.paths.Unit), []byte("# custom edit\n")...)
					if err := os.WriteFile(f.paths.Unit, unit, 0o600); err != nil {
						t.Fatal(err)
					}
				} else {
					manifest := append(launcherTestRead(t, f.paths.Manifest), []byte(" \n")...)
					if err := os.WriteFile(f.paths.Manifest, manifest, 0o600); err != nil {
						t.Fatal(err)
					}
				}

				wantCmd := launcherInstallCommand(meta, false)
				if goos == "linux" && !strings.Contains(wantCmd, "'"+meta.PublicBin+"'") {
					t.Fatalf("expected POSIX quotes in %s", wantCmd)
				}
				if goos == "windows" && !strings.Contains(wantCmd, `"`+meta.PublicBin+`"`) {
					t.Fatalf("expected Windows quotes in %s", wantCmd)
				}
				_, err := a.repairLauncherArtifactFor(project, art, true)
				if err == nil {
					t.Fatal("changed unit/manifest was not refused")
				}
				got := err.Error()
				want := "launcher unit or manifest changed; preserve custom installation; review the launcher, then run " + wantCmd
				if !strings.Contains(got, want) {
					t.Fatalf("got %q, want substring %q", got, want)
				}
			})
		}
	}
}

// repair --status (text and --json) drops stopped-launcher notes once the unit is
// active again, without modifying repair-status.json or starting anything. Legacy
// 0.3.1 reports without the structured field stay untouched until the next repair,
// and failed or timed-out unit looks keep the note.
func TestLauncherRepairStatusOmitsActiveLauncherNotes(t *testing.T) {
	runWith := func(t *testing.T, ctx context.Context, env map[string]string, args ...string) (int, string, string) {
		t.Helper()
		var out, errs bytes.Buffer
		code := RunContext(ctx, args, strings.NewReader(""), &out, &errs, func(k string) string { return env[k] })
		return code, out.String(), errs.String()
	}

	for _, tc := range []struct {
		name      string
		wasActive bool
		setup     func(t *testing.T, state string, run func(...string) (int, string, string))
		wantNote  string
	}{
		{
			name:      "enabled_not_running",
			wasActive: false,
			setup: func(t *testing.T, state string, _ func(...string) (int, string, string)) {
				if err := os.WriteFile(filepath.Join(state, "active"), []byte("inactive"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantNote: "is enabled but not running",
		},
		{
			name:      "stopped_for_good_failed",
			wasActive: true,
			setup: func(t *testing.T, state string, _ func(...string) (int, string, string)) {
				if err := os.WriteFile(filepath.Join(state, "active"), []byte("failed"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantNote: "because it had failed",
		},
		{
			name:      "stopped_while_pending",
			wasActive: true,
			setup: func(t *testing.T, state string, run func(...string) (int, string, string)) {
				launcherTestOnRestart(t, state, "fail-reload", "")
				if code, _, _ := run("repair", "--background"); code == 0 {
					t.Fatal("expected fail-reload to leave pending repair")
				}
				if err := os.Remove(filepath.Join(state, "fail-reload")); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(state, "active"), []byte("inactive"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantNote: "stays stopped",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			localPolicyBudget(t)
			f, a, _, _, state := launcherUpgradeFixture(t, tc.wasActive)
			if err := os.WriteFile(filepath.Join(state, "enabled"), []byte("enabled"), 0o600); err != nil {
				t.Fatal(err)
			}
			run := func(args ...string) (int, string, string) {
				return runWith(t, t.Context(), f.env, args...)
			}
			tc.setup(t, state, run)

			if code, out, errs := run("repair", "--background"); code != 0 {
				t.Fatalf("repair exit %d: out=%q err=%q", code, out, errs)
			}
			savedBefore, err := a.readLocalState("repair-status.json")
			if err != nil {
				t.Fatal(err)
			}

			// While stopped, both text and JSON --status show the note.
			code, textDown, errs := run("repair", "--status")
			if code != 0 || !strings.Contains(textDown, tc.wantNote) || !strings.Contains(textDown, "launcher install --write --start") {
				t.Fatalf("down text --status (exit %d, err=%q):\n%s", code, errs, textDown)
			}
			code, jsonDown, errs := run("repair", "--status", "--json")
			if code != 0 || !strings.Contains(jsonDown, tc.wantNote) || !strings.Contains(jsonDown, "launcher install --write --start") {
				t.Fatalf("down json --status (exit %d, err=%q):\n%s", code, errs, jsonDown)
			}

			// Once the launcher is active, --status drops the note without another repair,
			// without editing repair-status.json, and without starting or changing the unit.
			if err := os.WriteFile(filepath.Join(state, "active"), []byte("active"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(state, "commands"), nil, 0o600); err != nil {
				t.Fatal(err)
			}

			code, textUp, errs := run("repair", "--status")
			if code != 0 || strings.Contains(textUp, tc.wantNote) || strings.Contains(textUp, "launcher install --write --start") {
				t.Fatalf("active text --status kept stale note (exit %d, err=%q):\n%s", code, errs, textUp)
			}
			code, jsonUp, errs := run("repair", "--status", "--json")
			if code != 0 || strings.Contains(jsonUp, tc.wantNote) || strings.Contains(jsonUp, "launcher install --write --start") {
				t.Fatalf("active json --status kept stale note (exit %d, err=%q):\n%s", code, errs, jsonUp)
			}
			var decoded localRepairReport
			if err := json.Unmarshal([]byte(jsonUp), &decoded); err != nil {
				t.Fatalf("decode json --status: %v\n%s", err, jsonUp)
			}
			if decoded.State != "ready" {
				t.Fatalf("json --status state=%q, want ready", decoded.State)
			}

			savedAfter, err := a.readLocalState("repair-status.json")
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(savedBefore, savedAfter) {
				t.Fatalf("--status modified repair-status.json:\nbefore: %s\nafter:  %s", savedBefore, savedAfter)
			}
			for _, line := range strings.Split(strings.TrimSpace(launcherTestCommands(t, state)), "\n") {
				if line != "" && !strings.HasPrefix(line, "--user show ") {
					t.Fatalf("--status ran non-read-only systemctl command: %q", line)
				}
			}
		})
	}

	t.Run("two_launchers_only_active_omitted", func(t *testing.T) {
		localPolicyBudget(t)
		localPolicyVersion(t, "0.2.8")
		f, a, _, art1, state := launcherRepairFixture(t, false)
		cfg, err := loadConfig(f.env["VECNET_CONFIG"])
		if err != nil {
			t.Fatal(err)
		}
		cfg.Profiles["launcher/second"] = cfg.Profiles["launcher/test"]
		if err := saveConfig(f.env["VECNET_CONFIG"], cfg); err != nil {
			t.Fatal(err)
		}
		run := func(args ...string) (int, string, string) {
			return runWith(t, t.Context(), f.env, args...)
		}
		if err := os.WriteFile(filepath.Join(f.env["PATH"], "systemctl"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		setup2 := append([]string{"--net", "launcher/second", "launcher"}, append(f.setup, "--write")...)
		if code, _, errs := run(setup2...); code != 0 {
			t.Fatalf("setup second launcher exit %d: %s", code, errs)
		}
		source := launcherTestSource(t)
		if code, _, errs := run("--net", "launcher/second", "launcher", "install", "--source", source, "--vecnet-bin", filepath.Join(f.env["PATH"], "vecnet"), "--write"); code != 0 {
			t.Fatalf("install second launcher exit %d: %s", code, errs)
		}
		projects, err := a.localProjects()
		if err != nil {
			t.Fatal(err)
		}
		var art2 localArtifact
		for _, p := range projects {
			for _, v := range p.Artifacts {
				if v.Kind == "launcher-profile" && v.Path != art1.Path {
					art2 = v
				}
			}
		}
		if art2.Path == "" {
			t.Fatal("second launcher artifact not registered")
		}
		meta2 := launcherTestMetaAt(t, art2.Path)
		meta2.SourceDefault = true
		if err := os.WriteFile(art2.Path, launcherManagedJSON(meta2), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := a.registerLocalArtifactForProject(meta2.ProjectRoots[0], art2.Path, "launcher-profile", meta2.Version, time.Now()); err != nil {
			t.Fatal(err)
		}
		unit1, unit2 := filepath.Base(f.paths.Unit), filepath.Base(meta2.UnitPath)
		unitsDir := filepath.Dir(f.paths.Unit)
		writeUnit := func(unitName, field, val string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(state, unitName+"."+field), []byte(val), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		writeUnit(unit1, "enabled", "enabled")
		writeUnit(unit1, "active", "inactive")
		writeUnit(unit2, "enabled", "enabled")
		writeUnit(unit2, "active", "inactive")

		script := fmt.Sprintf(`#!/bin/sh
state=%s
units=%s
case "$2" in
 show)
  u="$3"
  unit="$units/$u"
  active=$(/bin/cat "$state/$u.active")
  printf 'LoadState=loaded\nActiveState=%%s\n' "$active"
  if [ "$active" = active ]; then echo SubState=running; else echo SubState=dead; fi
  printf 'UnitFileState=%%s\nFragmentPath=%%s\nDropInPaths=\n' "$(/bin/cat "$state/$u.enabled")" "$unit"
  command=$(/bin/sed -n 's/^ExecStart=//p' "$unit" | /bin/sed 's/"//g')
  node=${command%%%% *}
  printf 'ExecStart={ path=%%s ; argv[]=%%s ; ignore_errors=no ; }\n' "$node" "$command"
  if [ "$active" = active ]; then echo "MainPID=$$"; else echo MainPID=0; fi
  echo Result=success
  echo ExecMainCode=0
  echo ExecMainStatus=0
  ;;
 daemon-reload) ;;
 *) exit 1 ;;
esac
`, shellLauncherTestQuote(state), shellLauncherTestQuote(unitsDir))
		if err := os.WriteFile(filepath.Join(f.env["PATH"], "systemctl"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}

		localVersion = "0.3.0"
		if code, out, errs := run("repair", "--background"); code != 0 {
			t.Fatalf("repair exit %d: out=%q err=%q", code, out, errs)
		}
		// Start only the first launcher.
		writeUnit(unit1, "active", "active")
		for _, args := range [][]string{{"repair", "--status"}, {"repair", "--status", "--json"}} {
			code, out, errs := run(args...)
			if code != 0 || strings.Contains(out, "launcher launcher/test") || !strings.Contains(out, "launcher launcher/second") {
				t.Fatalf("%v (exit %d, err=%q): want only launcher/second:\n%s", args, code, errs, out)
			}
		}
		// Start the second launcher too.
		writeUnit(unit2, "active", "active")
		for _, args := range [][]string{{"repair", "--status"}, {"repair", "--status", "--json"}} {
			code, out, errs := run(args...)
			if code != 0 || strings.Contains(out, "launcher launcher/test") || strings.Contains(out, "launcher launcher/second") {
				t.Fatalf("%v (exit %d, err=%q): want neither launcher:\n%s", args, code, errs, out)
			}
		}
	})

	t.Run("legacy_031_report_without_field_kept_until_next_repair", func(t *testing.T) {
		localPolicyBudget(t)
		f, a, _, _, state := launcherUpgradeFixture(t, true)
		if err := os.WriteFile(filepath.Join(state, "enabled"), []byte("enabled"), 0o600); err != nil {
			t.Fatal(err)
		}
		run := func(args ...string) (int, string, string) {
			return runWith(t, t.Context(), f.env, args...)
		}
		// Seed a 0.3.1-format repair-status.json (note only in reason, no structured field).
		legacyReason := "launcher launcher/test is enabled but not running; to start it, run vecnet --net launcher/test launcher install --write --start"
		legacy := fmt.Sprintf(`{"state":"ready","reason":%q,"version":"0.3.0","attempted_at":%q}`, legacyReason, time.Now().UTC().Format(time.RFC3339Nano))
		if err := a.writeLocalState("repair-status.json", []byte(legacy)); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(state, "commands"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		// Even though the unit is active, do not guess the launcher from reason text.
		for _, args := range [][]string{{"repair", "--status"}, {"repair", "--status", "--json"}} {
			code, out, errs := run(args...)
			if code != 0 || !strings.Contains(out, legacyReason) {
				t.Fatalf("legacy %v dropped note without field (exit %d, err=%q):\n%s", args, code, errs, out)
			}
		}
		if cmds := strings.TrimSpace(launcherTestCommands(t, state)); cmds != "" {
			t.Fatalf("legacy report without field invoked systemctl:\n%s", cmds)
		}
		// Next repair clears it.
		if code, out, errs := run("repair", "--background"); code != 0 {
			t.Fatalf("next repair exit %d: out=%q err=%q", code, out, errs)
		}
		for _, args := range [][]string{{"repair", "--status"}, {"repair", "--status", "--json"}} {
			code, out, errs := run(args...)
			if code != 0 || strings.Contains(out, "is enabled but not running") {
				t.Fatalf("after next repair %v kept note (exit %d, err=%q):\n%s", args, code, errs, out)
			}
		}
	})

	t.Run("failed_unit_look_keeps_note", func(t *testing.T) {
		localPolicyBudget(t)
		f, _, _, _, state := launcherUpgradeFixture(t, false)
		if err := os.WriteFile(filepath.Join(state, "enabled"), []byte("enabled"), 0o600); err != nil {
			t.Fatal(err)
		}
		run := func(args ...string) (int, string, string) {
			return runWith(t, t.Context(), f.env, args...)
		}
		if code, out, errs := run("repair", "--background"); code != 0 {
			t.Fatalf("repair exit %d: out=%q err=%q", code, out, errs)
		}
		if err := os.WriteFile(filepath.Join(state, "uncertain"), []byte("1"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"repair", "--status"}, {"repair", "--status", "--json"}} {
			code, out, errs := run(args...)
			if code != 0 || !strings.Contains(out, "is enabled but not running") {
				t.Fatalf("failed look %v dropped note (exit %d, err=%q):\n%s", args, code, errs, out)
			}
		}
		// Also when systemctl is missing from PATH.
		noPath := map[string]string{}
		for k, v := range f.env {
			noPath[k] = v
		}
		noPath["PATH"] = t.TempDir()
		code, out, errs := runWith(t, t.Context(), noPath, "repair", "--status")
		if code != 0 || !strings.Contains(out, "is enabled but not running") {
			t.Fatalf("missing systemctl dropped note (exit %d, err=%q):\n%s", code, errs, out)
		}
	})

	t.Run("hanging_systemctl_returns_within_limit_and_keeps_note", func(t *testing.T) {
		localPolicyBudget(t)
		f, _, _, _, state := launcherUpgradeFixture(t, false)
		if err := os.WriteFile(filepath.Join(state, "enabled"), []byte("enabled"), 0o600); err != nil {
			t.Fatal(err)
		}
		run := func(args ...string) (int, string, string) {
			return runWith(t, t.Context(), f.env, args...)
		}
		if code, out, errs := run("repair", "--background"); code != 0 {
			t.Fatalf("repair exit %d: out=%q err=%q", code, out, errs)
		}
		// Replace systemctl with a hanging command (exec so SIGKILL leaves no sleeper).
		if err := os.WriteFile(filepath.Join(f.env["PATH"], "systemctl"), []byte("#!/bin/sh\nexec /bin/sleep 60\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		began := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		code, out, errs := runWith(t, ctx, f.env, "repair", "--status")
		elapsed := time.Since(began)
		if code != 0 || !strings.Contains(out, "is enabled but not running") {
			t.Fatalf("hanging systemctl (exit %d, elapsed=%s, err=%q):\n%s", code, elapsed, errs, out)
		}
		if elapsed > 10*time.Second {
			t.Fatalf("--status took %s on hanging systemctl, expected prompt timeout", elapsed)
		}
	})

	t.Run("reportKeptRuntime_filters_active_stopped_notes", func(t *testing.T) {
		localPolicyBudget(t)
		f, a, _, _, state := launcherUpgradeFixture(t, false)
		if err := os.WriteFile(filepath.Join(state, "enabled"), []byte("enabled"), 0o600); err != nil {
			t.Fatal(err)
		}
		run := func(args ...string) (int, string, string) {
			return runWith(t, t.Context(), f.env, args...)
		}
		if code, out, errs := run("repair", "--background"); code != 0 {
			t.Fatalf("repair exit %d: out=%q err=%q", code, out, errs)
		}
		if err := os.WriteFile(filepath.Join(state, "active"), []byte("active"), 0o600); err != nil {
			t.Fatal(err)
		}
		kept := &localruntime.KeptError{
			Installed: localruntime.Result{Version: "9.9.9", BinarySHA256: strings.Repeat("a", 64), Release: "/rel", Unit: "vecnet-codex-delivery.service"},
			Active:    true,
		}
		if err := a.reportKeptRuntime(kept); err != nil {
			t.Fatal(err)
		}
		raw, err := a.readLocalState("repair-status.json")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "is enabled but not running") {
			t.Fatalf("reportKeptRuntime kept active launcher's stopped note: %s", raw)
		}
	})
}
