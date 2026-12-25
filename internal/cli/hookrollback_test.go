package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

const hookRollbackLegacy = `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"vecnet hook --profile p --event user-prompt","timeout":5}]}]}}`

func hookRollbackRun(t *testing.T, a *app, args ...string) string {
	t.Helper()
	var out, errs bytes.Buffer
	worker := *a
	worker.stdout, worker.stderr = &out, &errs
	if err := worker.cmdHookInstall(append([]string{"--client", "codex"}, args...)); err != nil {
		t.Fatalf("hook install %v: %v\n%s", args, err, errs.String())
	}
	return errs.String()
}

// hookRollback installs the hooks at path and rolls them back.
func hookRollback(t *testing.T, a *app, path string) string {
	t.Helper()
	hookRollbackRun(t, a, "--bin", "vecnet", "--settings", path, "--write")
	backups := hookBackups(t, a.getenv("HOME"))
	if len(backups) == 0 {
		t.Fatal("no backup")
	}
	return hookRollbackRun(t, a, "--settings", path, "--rollback", backups[len(backups)-1], "--write")
}

func hookRollbackRepair(t *testing.T, a *app, args ...string) string {
	t.Helper()
	localPolicyBudget(t)
	var out bytes.Buffer
	worker := *a
	worker.stdout, worker.stderr = &out, &out
	if err := worker.cmdLocalRepair(args); err != nil {
		t.Fatalf("repair %v: %v", args, err)
	}
	return out.String()
}

// A rollback is the user's decision about the file. Only an installation that
// names the file takes it back.
func TestHookRollbackOutlastsRepair(t *testing.T) {
	for _, tc := range []struct{ name, before string }{
		{"handlers of an older version", hookRollbackLegacy},
		{"no file", ""},
		{"only the user's hooks", hookBackupUserFile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, root, _ := localRegistryFixture(t)
			localPolicyVersion(t, "0.3.0")
			path := filepath.Join(root, ".codex", "hooks.json")
			if err := cliFixtureMkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if tc.before != "" {
				if err := cliFixtureWriteFile(path, []byte(tc.before), 0600); err != nil {
					t.Fatal(err)
				}
			}
			started := 0
			a.localRepairStart = func(*exec.Cmd) error { started++; return nil }
			restored := func(after string) {
				t.Helper()
				raw, err := os.ReadFile(path)
				if tc.before == "" && !os.IsNotExist(err) || tc.before != "" && string(raw) != tc.before {
					t.Fatalf("%s undid the rollback: %s %v", after, raw, err)
				}
			}
			install := "vecnet hook install --client codex --settings " + hookShellWord(path) + " --write"
			if said := hookRollback(t, a, path); !strings.Contains(said, install) {
				t.Errorf("rollback does not say how to install again:\n%s", said)
			}
			restored("rollback")
			a.localStartup([]string{"peers"})
			if started != 0 {
				t.Error("an ordinary command scheduled a repair")
			}
			hookRollbackRepair(t, a, "--background")
			restored("background repair")
			if said := hookRollbackRepair(t, a); !strings.Contains(said, "local repair ready") || !strings.Contains(said, install) {
				t.Errorf("repair does not name the file that it left alone:\n%s", said)
			}
			restored("repair")
			projects, err := a.localProjects()
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range projects {
				if len(p.Artifacts) != 0 || p.Status != "" && p.Status != "ready" {
					t.Errorf("project still waits for the file: %#v", p)
				}
			}
			// Editing the file afterwards does not take the decision back.
			if tc.before != "" {
				edited := strings.Replace(tc.before, "{", `{"mine":1,`, 1)
				if err := os.WriteFile(path, []byte(edited), 0600); err != nil {
					t.Fatal(err)
				}
				hookRollbackRepair(t, a)
				if raw, err := os.ReadFile(path); err != nil || string(raw) != edited {
					t.Fatalf("repair changed the edited file: %s %v", raw, err)
				}
			}

			hookRollbackRun(t, a, "--bin", "vecnet", "--settings", path, "--write")
			if err := os.WriteFile(path, []byte(hookRollbackLegacy), 0600); err != nil {
				t.Fatal(err)
			}
			if said := hookRollbackRepair(t, a); strings.Contains(said, install) {
				t.Errorf("repair still leaves the file alone:\n%s", said)
			}
			if raw, err := os.ReadFile(path); err != nil || strings.Contains(string(raw), "--profile") {
				t.Fatalf("repair does not maintain hooks that were installed again: %s %v", raw, err)
			}
		})
	}
}

// Several projects can register the user-level file.
func TestHookRollbackLeavesEveryProject(t *testing.T) {
	a, root, home := localRegistryFixture(t)
	localPolicyVersion(t, "0.3.0")
	path := filepath.Join(home, ".codex", "hooks.json")
	if err := cliFixtureMkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureWriteFile(path, []byte(hookRollbackLegacy), 0600); err != nil {
		t.Fatal(err)
	}
	other := *a
	other.localProjectRoot = filepath.Join(filepath.Dir(root), "other")
	if err := cliFixtureMkdir(other.localProjectRoot, 0700); err != nil {
		t.Fatal(err)
	}
	localPolicyRegister(t, &other, path, "legacy")
	kept := localPolicyHook(t, &other, other.localProjectRoot, "0.3.0")
	hookRollback(t, a, path)
	projects, err := a.localProjects()
	if err != nil || len(projects) != 2 {
		t.Fatalf("%#v %v", projects, err)
	}
	for _, p := range projects {
		if slices.ContainsFunc(p.Artifacts, func(art localArtifact) bool { return art.Path == path }) {
			t.Errorf("%s still lists the file", p.Root)
		}
		if p.Root == other.localProjectRoot && (len(p.Artifacts) != 1 || p.Artifacts[0].Path != kept) {
			t.Errorf("%s lost another file: %#v", p.Root, p.Artifacts)
		}
	}
	// vecnet up to 0.2.8 does not know of the rollback and registers the file again.
	localPolicyRegister(t, &other, path, "legacy")
	if said := hookRollbackRepair(t, a); !strings.Contains(said, "local repair ready") || !strings.Contains(said, path) {
		t.Errorf("repair:\n%s", said)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != hookRollbackLegacy {
		t.Fatalf("repair undid the rollback: %s %v", raw, err)
	}
}

// A repair can read the restored file just before the rollback is complete.
func TestHookRollbackStopsRepairThatWaitedForTheLock(t *testing.T) {
	a, root, _ := localRegistryFixture(t)
	path := filepath.Join(root, "hooks.json")
	if err := cliFixtureWriteFile(path, []byte(hookRollbackLegacy), 0600); err != nil {
		t.Fatal(err)
	}
	hookRollback(t, a, path)
	worker := *a
	worker.stdout, worker.stderr = &bytes.Buffer{}, &bytes.Buffer{}
	write := opts{vals: map[string][]string{"write": {}}}
	if err := worker.installCodexHooksExpected(path, "vecnet", write, hookDigest([]byte(hookRollbackLegacy)), nil); err == nil {
		t.Error("repair installed hooks after the rollback")
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != hookRollbackLegacy {
		t.Fatalf("repair undid the rollback: %s %v", raw, err)
	}
}

func TestHookRollbackIsKeptByEnrollment(t *testing.T) {
	localSetupPlainDirectoryGit(t)
	f := newBindFixture(t)
	if err := cliFixtureChmod(f.env["HOME"], 0700); err != nil {
		t.Fatal(err)
	}
	f.now = time.Now().UTC()
	project, err := canonicalCodexPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(project)
	f.env["CODEX_THREAD_ID"] = bindT1
	f.bind("p", bindT1)
	writeSetupStatus(t, f)
	a := &app{ctx: context.Background(), stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}, getenv: func(k string) string { return f.env[k] }, localRuntime: func(context.Context) error { return nil }}
	path := filepath.Join(project, ".codex", "hooks.json")
	if err := cliFixtureMkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureWriteFile(path, []byte(hookRollbackLegacy), 0600); err != nil {
		t.Fatal(err)
	}
	hookRollback(t, a, path)
	intent := prepareEnrollmentFixture(t, a, "p")
	commitEnrollmentFixture(t, a, intent, "peer_A")
	got := a.reconcileLocalEnrollment(*intent)
	if got.State != "ready" || !strings.Contains(got.Reason, "vecnet hook install --client codex --settings "+hookShellWord(path)+" --write") {
		t.Errorf("enrollment does not say that it left the hooks alone: %#v", got)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != hookRollbackLegacy {
		t.Fatalf("enrollment undid the rollback: %s %v", raw, err)
	}

	// Setup that a person runs is an explicit installation.
	worker := *a
	worker.net = "p"
	if err := worker.cmdCodexSetup([]string{"--settings", path, "--bin", "vecnet"}, time.Now); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) == hookRollbackLegacy {
		t.Fatalf("codex setup did not install the hooks: %s %v", raw, err)
	}
	if a.codexHooksRolledBack(path) {
		t.Error("the file still counts as rolled back")
	}
}

// The user can roll back while a repair is under way: it has read the inventory,
// and waits for the file.
func TestHookRollbackDuringRepair(t *testing.T) {
	for _, tc := range []struct{ name, before string }{
		{"handlers of an older version", hookRollbackLegacy},
		{"no file", ""},
		{"only the user's hooks", hookBackupUserFile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, root, _ := localRegistryFixture(t)
			localPolicyVersion(t, "0.2.8")
			path := filepath.Join(root, "hooks.json")
			if err := cliFixtureWriteFile(path, []byte(hookRollbackLegacy), 0600); err != nil {
				t.Fatal(err)
			}
			localPolicyRegister(t, a, path, "legacy")
			projects, err := a.localProjects()
			if err != nil {
				t.Fatal(err)
			}
			if tc.before == "" {
				err = os.Remove(path)
			} else {
				err = os.WriteFile(path, []byte(tc.before), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			if undo, err := a.markCodexHookRollback(path); err != nil || undo == nil {
				t.Fatal(err)
			}
			art := projects[0].Artifacts[0]
			if _, err := a.repairLocalHooks(root, art, localHookFiles(projects)[path], true); err != errHooksRolledBack {
				t.Fatalf("repair of a file that was rolled back meanwhile: %v", err)
			}
			if _, _, err := a.repairRegisteredProjects(nil, true); err != nil {
				t.Fatalf("rollback made the repair fail: %v", err)
			}
			projects, err = a.localProjects()
			if err != nil || len(projects) != 1 || len(projects[0].Artifacts) != 0 || projects[0].Status != "" && projects[0].Status != "ready" {
				t.Fatalf("%#v %v", projects, err)
			}
			hookBackupRequire(t, path, tc.before)
		})
	}
}

// A repair reports hooks that call a missing executable. Those of a restored file
// are the user's business, also when an older vecnet registered the file again.
func TestHookRollbackToHooksOfAMissingExecutable(t *testing.T) {
	for _, registered := range []bool{false, true} {
		t.Run(fmt.Sprintf("registered again %v", registered), func(t *testing.T) {
			a, root, _ := localRegistryFixture(t)
			localPolicyVersion(t, "0.3.0")
			path := filepath.Join(root, ".codex", "hooks.json")
			if err := cliFixtureMkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			command, err := json.Marshal(hookCommand(filepath.Join(root, "gone", "vecnet"), "p", "user-prompt", false, ""))
			if err != nil {
				t.Fatal(err)
			}
			before := strings.Replace(hookRollbackLegacy, `"vecnet hook --profile p --event user-prompt"`, string(command), 1)
			if err := cliFixtureWriteFile(path, []byte(before), 0600); err != nil {
				t.Fatal(err)
			}
			hookRollback(t, a, path)
			if registered {
				localPolicyRegister(t, a, path, "legacy")
			}
			if said := hookRollbackRepair(t, a); !strings.Contains(said, "local repair ready") {
				t.Errorf("repair:\n%s", said)
			}
			hookBackupRequire(t, path, before)
		})
	}
}

// The saved report outlives the rollback that it was written under.
func TestHookRollbackIsNotReportedAfterAnInstallation(t *testing.T) {
	a, root, _ := localRegistryFixture(t)
	localPolicyVersion(t, "0.3.0")
	path := filepath.Join(root, "hooks.json")
	if err := cliFixtureWriteFile(path, []byte(hookRollbackLegacy), 0600); err != nil {
		t.Fatal(err)
	}
	if said := hookRollbackRepair(t, a, "--status"); strings.Contains(said, "rolled back") {
		t.Errorf("before the rollback:\n%s", said)
	}
	hookRollback(t, a, path)
	for _, args := range [][]string{{"--status"}, {}, {"--status"}} {
		if said := hookRollbackRepair(t, a, args...); strings.Count(said, "was rolled back") != 1 {
			t.Errorf("repair %v while the file is left alone:\n%s", args, said)
		}
	}
	hookRollbackRun(t, a, "--bin", "vecnet", "--settings", path, "--write")
	for _, args := range [][]string{{"--status"}, {}, {"--status"}} {
		if said := hookRollbackRepair(t, a, args...); strings.Contains(said, "rolled back") || strings.HasSuffix(said, "\n\n") {
			t.Errorf("repair %v after the installation:\n%q", args, said)
		}
	}
}

// An installation that finds the hooks current needs no backup, so it can succeed
// while the directory with the mark is refused.
func TestHookRollbackMarkThatStaysIsReported(t *testing.T) {
	a, root, home := localRegistryFixture(t)
	path := filepath.Join(root, "hooks.json")
	projects := filepath.Join(home, ".local", "state", "vecnet", "projects")
	install := []string{"--bin", "vecnet", "--settings", path, "--write"}
	hookRollbackRun(t, a, install...)
	if err := cliFixtureChmod(projects, 0755); err != nil {
		t.Fatal(err)
	}
	if said := hookRollbackRun(t, a, install...); strings.Contains(said, "rolled back") {
		t.Errorf("there was no rollback:\n%s", said)
	}
	if err := cliFixtureChmod(projects, 0700); err != nil {
		t.Fatal(err)
	}
	if undo, err := a.markCodexHookRollback(path); err != nil || undo == nil {
		t.Fatal(err)
	}
	if err := cliFixtureChmod(projects, 0755); err != nil {
		t.Fatal(err)
	}
	if said := hookRollbackRun(t, a, install...); !strings.Contains(said, "still counts as rolled back") || !strings.Contains(said, "hook-rollback-") {
		t.Errorf("the mark stays and nothing says so:\n%s", said)
	}
	if err := cliFixtureChmod(projects, 0700); err != nil {
		t.Fatal(err)
	}
	if said := hookRollbackRun(t, a, install...); strings.Contains(said, "rolled back") || a.codexHooksRolledBack(path) {
		t.Errorf("the next installation left the mark:\n%s", said)
	}
}

// A record that cannot be read protects nothing, but repair says so.
func TestHookRollbackRecordThatCannotBeRead(t *testing.T) {
	a, root, home := localRegistryFixture(t)
	localPolicyVersion(t, "0.3.0")
	path := filepath.Join(root, "hooks.json")
	if err := cliFixtureWriteFile(path, []byte(hookRollbackLegacy), 0600); err != nil {
		t.Fatal(err)
	}
	hookRollback(t, a, path)
	records, err := filepath.Glob(filepath.Join(home, ".local", "state", "vecnet", "projects", "hook-rollback-*.json"))
	if err != nil || len(records) != 1 {
		t.Fatalf("records: %v %v", records, err)
	}
	if err := cliFixtureWriteFile(records[0], []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	localPolicyRegister(t, a, path, "legacy")
	if said := hookRollbackRepair(t, a); !strings.Contains(said, "local repair ready") || !strings.Contains(said, records[0]) {
		t.Errorf("repair does not name the damaged record:\n%s", said)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) == hookRollbackLegacy {
		t.Fatalf("a damaged record stopped the repair: %s %v", raw, err)
	}
	hookRollbackRun(t, a, "--bin", "vecnet", "--settings", path, "--write")
	if _, err := os.Stat(records[0]); !os.IsNotExist(err) {
		t.Errorf("installation left the damaged record: %v", err)
	}
}

// A write that fails leaves the records as they were: no backup of an installation
// that did not happen, no mark of such a rollback, and the mark of an earlier one.
func TestHookRollbackThatFailsIsNotRecorded(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory that refuses new files")
	}
	a, root, home := localRegistryFixture(t)
	dir := filepath.Join(root, ".codex")
	if err := cliFixtureMkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "hooks.json")
	hookRollbackRun(t, a, "--bin", "vecnet", "--settings", path, "--write")
	hookRollbackRun(t, a, "--bin", "/opt/2/vecnet", "--settings", path, "--write")
	backups := hookBackups(t, home)
	if len(backups) != 2 {
		t.Fatalf("backups: %v", backups)
	}
	t.Cleanup(func() { os.Chmod(dir, 0700) })
	fails := func(args ...string) {
		t.Helper()
		if err := os.Chmod(dir, 0500); err != nil {
			t.Fatal(err)
		}
		worker := *a
		worker.stdout, worker.stderr = &bytes.Buffer{}, &bytes.Buffer{}
		if err := worker.cmdHookInstall(append([]string{"--client", "codex", "--settings", path, "--write"}, args...)); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("hook install %v in a read-only directory: %v", args, err)
		}
		if err := os.Chmod(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	fails("--bin", "/opt/3/vecnet")
	if got := hookBackups(t, home); !slices.Equal(got, backups) {
		t.Errorf("an installation that did not happen changed the backups: %v, before it %v", got, backups)
	}
	fails("--rollback", backups[1])
	if records, _ := filepath.Glob(filepath.Join(home, ".local", "state", "vecnet", "projects", "hook-rollback-*.json")); len(records) != 0 {
		t.Fatalf("a rollback that did not happen is recorded: %v", records)
	}
	hookRollbackRun(t, a, "--settings", path, "--rollback", backups[1], "--write")
	fails("--rollback", backups[0])
	if !a.codexHooksRolledBack(path) {
		t.Error("the second rollback failed and took the mark of the first one with it")
	}
}
