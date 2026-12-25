package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/XertroV/vecnet/internal/localruntime"
	"github.com/XertroV/vecnet/internal/platform"
)

// The forms an explicit `vecnet repair` uses.
func (a *app) repairLocalProjects() error { return a.repairLocalProjectsAfterRuntime(nil) }
func (a *app) repairLocalProjectsAfterRuntime(runtimeErr error) error {
	_, _, err := a.repairRegisteredProjects(runtimeErr, false)
	return err
}
func (a *app) retryLocalEnrollments() error {
	_, err := a.retrySavedEnrollments(false)
	return err
}
func (a *app) repairLauncherArtifact(projectRoot string, artifact localArtifact) (localArtifact, error) {
	return a.repairLauncherArtifactFor(projectRoot, artifact, false)
}

const localPolicyHooks = `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"vecnet hook --client codex --event user-prompt","timeout":5}]}]}}`

// localPolicyVersion runs the test as a CLI of the given version.
func localPolicyVersion(t *testing.T, version string) {
	t.Helper()
	localSoftwareVersion()
	previous := localVersion
	localVersion = version
	t.Cleanup(func() { localVersion = previous })
}

// localPolicySetup repeats a setup step that ran past the fixed two seconds of
// an inventory update, which then changed nothing.
func localPolicySetup(t *testing.T, step func() error) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); ; {
		err := step()
		if err == nil {
			return
		}
		if !errors.Is(err, context.DeadlineExceeded) || time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
}

func localPolicyRegister(t *testing.T, a *app, path, version string) {
	t.Helper()
	localPolicySetup(t, func() error { return a.registerLocalArtifact(path, "codex-hooks", version, time.Now()) })
}

func localPolicyObserve(t *testing.T, a *app) {
	t.Helper()
	localPolicySetup(t, func() error { _, err := a.observeLocalProject("v1", time.Now()); return err })
}

// localPolicyHook registers a hook file as another copy's installation.
func localPolicyHook(t *testing.T, a *app, root, version string) string {
	t.Helper()
	path := filepath.Join(root, "hooks.json")
	if err := cliFixtureWriteFile(path, []byte(localPolicyHooks), 0600); err != nil {
		t.Fatal(err)
	}
	localPolicyRegister(t, a, path, version)
	return path
}

// localPolicyBudget keeps a slow disk from looking like a repair in progress,
// which makes background work return without doing anything.
func localPolicyBudget(t *testing.T) {
	t.Helper()
	previous := localScheduleBudgetOverride
	localScheduleBudgetOverride = 10 * time.Second
	t.Cleanup(func() { localScheduleBudgetOverride = previous })
}

func localPolicyBackground(t *testing.T, a *app) error {
	t.Helper()
	localPolicyBudget(t)
	return a.cmdLocalRepair([]string{"--background"})
}

func localPolicyReport(t *testing.T, a *app) localRepairReport {
	t.Helper()
	raw, err := a.readLocalState("repair-status.json")
	if err != nil {
		t.Fatal(err)
	}
	var report localRepairReport
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	return report
}

func TestBackgroundRepairOnlyMovesHooksToNewerRelease(t *testing.T) {
	for _, tc := range []struct {
		name, installed, running string
		replaced                 bool
	}{
		{"newer release", "0.2.8", "0.2.9", true},
		{"adopted hooks", "legacy", "0.2.9", true},
		{"adopted hooks, development build", "legacy", "dev+0123456789abcdef", false},
		{"adopted hooks, stamped build", "legacy", "2026.1224.1405+7d14ca2f", false},
		{"older release", "0.2.9", "0.2.3", false},
		{"development build over a release", "0.2.9", "dev+0123456789abcdef", false},
		{"release over a stamped build", "2026.1224.1405+7d14ca2f", "0.2.9", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, root, _ := localRegistryFixture(t)
			path := localPolicyHook(t, a, root, tc.installed)
			before, err := a.localProjects()
			if err != nil {
				t.Fatal(err)
			}
			localPolicyVersion(t, tc.running)
			if err := localPolicyBackground(t, a); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			after, err := a.localProjects()
			if err != nil {
				t.Fatal(err)
			}
			if tc.replaced {
				if string(raw) == localPolicyHooks || after[0].AppliedVersion != tc.running {
					t.Fatalf("newer release did not take over the hooks: %s %#v", raw, after)
				}
				return
			}
			if string(raw) != localPolicyHooks {
				t.Fatalf("automatic repair replaced hooks of %s with %s: %s", tc.installed, tc.running, raw)
			}
			if string(mustLocalJSON(after)) != string(mustLocalJSON(before)) {
				t.Fatalf("automatic repair changed the record of another build:\n%#v\n%#v", before, after)
			}
			if err := a.cmdLocalRepair(nil); err != nil {
				t.Fatal(err)
			}
			if raw, err := os.ReadFile(path); err != nil || string(raw) == localPolicyHooks {
				t.Fatalf("explicit repair did not take over the hooks: %s %v", raw, err)
			}
		})
	}
}

// localPolicySharedHook registers one user-level hook file in two projects, at
// the version each of them recorded last, as earlier CLI versions left it.
func localPolicySharedHook(t *testing.T, a *app, root, hooks, first, second string) (path, other string) {
	t.Helper()
	base := filepath.Dir(root)
	path, other = filepath.Join(base, "home", ".codex", "hooks.json"), filepath.Join(base, "second")
	for _, dir := range []string{filepath.Dir(path), other} {
		if err := cliFixtureMkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cliFixtureWriteFile(path, []byte(hooks), 0600); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct{ root, version string }{{root, first}, {other, second}} {
		worker := *a
		worker.localProjectRoot = row.root
		localPolicyRegister(t, &worker, path, row.version)
	}
	return path, other
}

// localPolicyCopyHooks returns current hooks that call another vecnet, which exists.
func localPolicyCopyHooks(t *testing.T) string {
	t.Helper()
	other := filepath.Join(t.TempDir(), "vecnet")
	if err := cliFixtureWriteFile(other, []byte("other copy"), 0700); err != nil {
		t.Fatal(err)
	}
	command, err := json.Marshal(codexHookWord(other) + " hook --client codex --event user-prompt")
	if err != nil {
		t.Fatal(err)
	}
	return `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":` + string(command) + `,"timeout":5}]}]}}`
}

func TestHooksSharedByProjectsFollowEveryRow(t *testing.T) {
	for _, tc := range []struct {
		name, first, second, running string
		copyHooks, replaced          bool
	}{
		{name: "newer release in one project", first: "0.3.0", second: "0.2.3", running: "0.2.9"},
		{name: "development build in one project", first: "dev+0123456789abcdef", second: "0.2.9", running: "0.3.0"},
		{name: "adopted in one project", first: "0.3.0", second: "legacy", running: "0.2.9"},
		{name: "another copy of this version in one project", first: "0.3.0", second: "0.2.9", running: "0.3.0", copyHooks: true},
		{name: "older in both", first: "0.2.8", second: "0.2.3", running: "0.2.9", replaced: true},
	} {
		// The stale row must not win, whichever project comes first.
		for _, order := range []string{"", ", other order"} {
			t.Run(tc.name+order, func(t *testing.T) {
				a, root, _ := localRegistryFixture(t)
				first, second, hooks := tc.first, tc.second, localPolicyHooks
				if order != "" {
					first, second = second, first
				}
				if tc.copyHooks {
					hooks = localPolicyCopyHooks(t)
				}
				path, _ := localPolicySharedHook(t, a, root, hooks, first, second)
				before, err := a.localProjects()
				if err != nil {
					t.Fatal(err)
				}
				localPolicyVersion(t, tc.running)
				starts := 0
				if !tc.copyHooks { // whose copy it is takes reading the hooks, which repair does
					synctest.Test(t, func(t *testing.T) {
						worker := *a
						worker.ctx = t.Context()
						// Only the shared file is of interest, not adoption by this project.
						worker.localRepairStart = func(*exec.Cmd) error { starts++; return nil }
						worker.localStartup([]string{"peers"})
					})
					if want := map[bool]int{true: 1}[tc.replaced]; starts != want {
						t.Fatalf("scheduled %d repairs, want %d", starts, want)
					}
				}
				if err := localPolicyBackground(t, a); err != nil {
					t.Fatal(err)
				}
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if tc.replaced {
					if string(raw) == hooks {
						t.Fatal("newer release did not take over the hooks")
					}
					return
				}
				if string(raw) != hooks {
					t.Fatalf("%s replaced hooks that %s installed: %s", tc.running, tc.first, raw)
				}
				after, err := a.localProjects()
				if err != nil {
					t.Fatal(err)
				}
				for i := range before {
					if string(mustLocalJSON(after[i].Artifacts)) != string(mustLocalJSON(before[i].Artifacts)) {
						t.Fatalf("automatic repair changed the record of another build:\n%#v\n%#v", before[i], after[i])
					}
				}
			})
		}
	}
}

// localPolicyStaleRow makes root's row describe hooks that were replaced since,
// as CLI versions left it that updated only the projects they could finish.
func localPolicyStaleRow(t *testing.T, a *app, root string) {
	t.Helper()
	localPolicySetup(t, func() error {
		return a.updateLocalProject(root, func(p *localProject) error {
			p.Artifacts[0].Hash = strings.Repeat("a", 64)
			return nil
		})
	})
}

// A row that no longer describes the file must not decide about it while
// another one does.
func TestSharedHooksFollowRowsOfPresentContent(t *testing.T) {
	const dev = "dev+0123456789abcdef"
	for _, tc := range []struct {
		name, present, stale, running string
		noneMatch, replaced           bool
	}{
		{name: "development build replaced by a release", present: "0.2.8", stale: dev, running: "0.3.0", replaced: true},
		{name: "newer release replaced by an older one", present: "0.2.8", stale: "0.3.1", running: "0.3.0", replaced: true},
		{name: "release replaced by a newer one", present: "0.3.0", stale: "0.2.3", running: "0.2.9"},
		{name: "release replaced by a development build", present: dev, stale: "0.2.9", running: "0.3.0"},
		{name: "edited since", present: "0.2.8", stale: dev, running: "0.3.0", noneMatch: true},
		// Adoption does not tell who wrote the content.
		{name: "adopted after an edit", present: "legacy", stale: "0.3.0", running: "0.2.9"},
	} {
		for _, project := range []string{"deleted", "present", "cannot finish"} {
			t.Run(tc.name+", stale project "+project, func(t *testing.T) {
				a, root, _ := localRegistryFixture(t)
				path, other := localPolicySharedHook(t, a, root, localPolicyHooks, tc.present, tc.stale)
				localPolicyStaleRow(t, a, other)
				if tc.noneMatch {
					localPolicyStaleRow(t, a, root)
				}
				switch project {
				case "deleted":
					if err := os.Remove(other); err != nil {
						t.Fatal(err)
					}
				case "cannot finish":
					worker := *a
					worker.localProjectRoot = other
					if err := os.Remove(localPolicyHook(t, &worker, other, tc.stale)); err != nil {
						t.Fatal(err)
					}
				}
				localPolicyVersion(t, tc.running)
				if err := localPolicyBackground(t, a); err != nil && project != "cannot finish" {
					t.Fatal(err)
				}
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if replaced := string(raw) != localPolicyHooks; replaced != tc.replaced {
					t.Fatalf("%s replaced hooks of %s: %t, want %t", tc.running, tc.present, replaced, tc.replaced)
				}
				projects, err := a.localProjects()
				if err != nil {
					t.Fatal(err)
				}
				want := tc.present
				if tc.replaced {
					want = tc.running
				}
				if got := projects[0].Artifacts[0].Version; projects[0].Root != root || got != want {
					t.Fatalf("%s records %s, want %s", projects[0].Root, got, want)
				}
			})
		}
	}
}

// localPolicyUserHook registers the user-level hook file in one project for each
// version and deletes those projects. The current one has no record of the file.
func localPolicyUserHook(t *testing.T, a *app, root, hooks string, versions ...string) string {
	t.Helper()
	base := filepath.Dir(root)
	path := filepath.Join(base, "home", ".codex", "hooks.json")
	if err := cliFixtureMkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureWriteFile(path, []byte(hooks), 0600); err != nil {
		t.Fatal(err)
	}
	for i, version := range versions {
		worker := *a
		worker.localProjectRoot = filepath.Join(base, fmt.Sprint("gone-", i))
		if err := cliFixtureMkdir(worker.localProjectRoot, 0700); err != nil {
			t.Fatal(err)
		}
		localPolicyRegister(t, &worker, path, version)
		if err := os.Remove(worker.localProjectRoot); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// The user-level hooks do not go away with the project that recorded them. They
// follow the usual rule, although the copy that they call still works.
func TestUserHooksOfDeletedProjectFollowTheirRecord(t *testing.T) {
	const dev = "dev+0123456789abcdef"
	for _, tc := range []struct {
		name               string
		installed          []string
		explicit, replaced bool
	}{
		{name: "older release", installed: []string{"0.2.8"}, replaced: true},
		{name: "older releases", installed: []string{"0.2.8", "0.2.3"}, replaced: true},
		{name: "newer release", installed: []string{"0.3.1"}},
		{name: "development build", installed: []string{dev}},
		{name: "older release and development build", installed: []string{"0.2.8", dev}},
		{name: "another copy of this version", installed: []string{"0.3.0"}},
		{name: "older release and another copy of this version", installed: []string{"0.2.8", "0.3.0"}},
		{name: "adopted", installed: []string{"legacy"}},
		{name: "older release and adopted", installed: []string{"0.2.8", "legacy"}},
		{name: "older release, explicit repair", installed: []string{"0.2.8"}, explicit: true, replaced: true},
		{name: "newer release, explicit repair", installed: []string{"0.3.1"}, explicit: true, replaced: true},
		{name: "development build, explicit repair", installed: []string{dev}, explicit: true, replaced: true},
		{name: "adopted, explicit repair", installed: []string{"legacy"}, explicit: true, replaced: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, root, _ := localRegistryFixture(t)
				a.ctx = t.Context()
				hooks := localPolicyCopyHooks(t)
				path := localPolicyUserHook(t, a, root, hooks, tc.installed...)
				starts := 0
				a.localRepairStart = func(*exec.Cmd) error { starts++; return nil }
				// use runs a command and the repair it schedules, if any.
				use := func(version string) int {
					t.Helper()
					localPolicyVersion(t, version)
					time.Sleep(time.Minute) // past the marker that limits repairs
					starts = 0
					a.localStartup([]string{"peers"})
					if starts > 0 {
						if err := localPolicyBackground(t, a); err != nil {
							t.Fatal(err)
						}
					}
					return starts
				}
				if tc.explicit {
					localPolicyVersion(t, "0.3.0")
					if err := a.cmdLocalRepair(nil); err != nil {
						t.Fatal(err)
					}
				} else {
					// The second command registers hooks that now call this copy with
					// the current project, which takes one more repair.
					use("0.3.0")
					use("0.3.0")
					if n := use("0.3.0"); n != 0 {
						t.Fatal("0.3.0 goes on scheduling repairs")
					}
				}
				after, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if replaced := string(after) != hooks; replaced != tc.replaced {
					t.Fatalf("0.3.0 replaced the hooks: %t, want %t", replaced, tc.replaced)
				}
				if !tc.replaced {
					return
				}
				if report := localPolicyReport(t, a); report.State != "ready" || len(report.Deferred) != len(tc.installed) {
					t.Fatalf("%#v", report)
				}
				// The older copy still works. Without the report of 0.3.0 only the
				// record of the hooks can refuse it.
				before := use("0.2.8") + use("0.2.8")
				report := localRepairReport{localSetupResult: localSetupResult{State: "ready"}, Version: dev, BinarySHA256: strings.Repeat("a", 64), AttemptedAt: time.Now().Add(-time.Hour)}
				if err := a.writeLocalState("repair-status.json", mustLocalJSON(report)); err != nil {
					t.Fatal(err)
				}
				if n := before + use("0.2.8") + use("0.2.8"); n != 0 {
					t.Fatalf("0.2.8 started %d repairs", n)
				}
				if err := localPolicyBackground(t, a); err != nil {
					t.Fatal(err)
				}
				if raw, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, after) {
					t.Fatalf("0.2.8 replaced hooks of 0.3.0: %s %v", raw, err)
				}
			})
		})
	}
}

// Repair must not say ready when it could not update the hooks, and need not say
// anything about a file that has no vecnet hooks any more.
func TestExplicitRepairNamesUserHooksItLeft(t *testing.T) {
	for _, tc := range []struct {
		name, hooks string
		wantErr     bool
	}{
		{"too large", localPolicyCopyHooks(t) + strings.Repeat(" ", 1<<20), true},
		{"removed by the user", `{"hooks":{}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, root, _ := localRegistryFixture(t)
			path := localPolicyUserHook(t, a, root, tc.hooks, "0.2.8")
			localPolicyVersion(t, "0.3.0")
			err := a.cmdLocalRepair(nil)
			if tc.wantErr != (err != nil && strings.Contains(err.Error(), path)) || !tc.wantErr && err != nil {
				t.Fatalf("repair error=%v, want one that names %s: %t", err, path, tc.wantErr)
			}
			if report := localPolicyReport(t, a); (report.State == "pending") != tc.wantErr {
				t.Fatalf("%#v", report)
			}
			if raw, err := os.ReadFile(path); err != nil || string(raw) != tc.hooks {
				t.Fatalf("hooks changed: %v", err)
			}
		})
	}
}

// Hooks name the path of a CLI, not its build, so the rows of two builds that ran
// from one path match the file equally well. Hooks that cannot run protect nobody.
func TestSharedHooksOfDeletedExecutableAreOpenToReleases(t *testing.T) {
	for _, deleted := range []bool{true, false} {
		t.Run(map[bool]string{true: "deleted", false: "still there"}[deleted], func(t *testing.T) {
			a, root, _ := localRegistryFixture(t)
			hooks := localPolicyCopyHooks(t)
			path, gone := localPolicySharedHook(t, a, root, hooks, "0.2.8", "dev+0123456789abcdef")
			if err := os.Remove(gone); err != nil {
				t.Fatal(err)
			}
			if deleted {
				if err := os.Remove(codexHookOwners([]byte(hooks), "vecnet")[0].binary); err != nil {
					t.Fatal(err)
				}
			}
			localPolicyVersion(t, "0.3.0")
			if err := localPolicyBackground(t, a); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if replaced := string(raw) != hooks; replaced != deleted {
				t.Fatalf("release replaced the hooks: %t, want %t", replaced, deleted)
			}
			projects, err := a.localProjects()
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range projects {
				if own := p.Artifacts[0].Version == "0.3.0"; own != deleted {
					t.Fatalf("%s records %s", p.Root, p.Artifacts[0].Version)
				}
			}
			if report := localPolicyReport(t, a); report.State != "ready" {
				t.Fatalf("%#v", report)
			}
		})
	}
}

// Once a release took the shared hooks over, the outdated row must not come back
// into force because the project with the right row could not finish.
func TestReplacedSharedHooksStayOpenToReleases(t *testing.T) {
	a, root, _ := localRegistryFixture(t)
	path, gone := localPolicySharedHook(t, a, root, localPolicyHooks, "0.2.8", "dev+0123456789abcdef")
	localPolicyStaleRow(t, a, gone)
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(localPolicyHook(t, a, root, "0.2.8")); err != nil {
		t.Fatal(err)
	}
	localPolicyVersion(t, "0.2.9")
	if err := localPolicyBackground(t, a); err == nil {
		t.Fatal("the project with a missing hook file was finished")
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) == localPolicyHooks {
		t.Fatalf("release did not take over the hooks: %s %v", raw, err)
	}
	projects, err := a.localProjects()
	if err != nil {
		t.Fatal(err)
	}
	localPolicyVersion(t, "0.3.0")
	if localHookFiles(projects)[path].kept {
		t.Fatalf("the next release may not maintain the hooks: %#v", projects)
	}
}

// localPolicyExecutable runs the test as an installed CLI in dir, below the root
// directory. Nothing exists there.
func localPolicyExecutable(t *testing.T, dir ...string) string {
	t.Helper()
	exe := filepath.Join(filepath.VolumeName(os.TempDir())+string(filepath.Separator), filepath.Join(dir...), platform.Exe("vecnet"))
	previous := localExecutable
	localExecutable = func() (string, error) { return exe, nil }
	t.Cleanup(func() { localExecutable = previous })
	return exe
}

// The hooks that a release wrote are its hooks, also in a project that it could
// not finish: an older release must not take them for its predecessor's.
func TestHooksOfUnfinishedProjectBelongToTheReleaseThatWroteThem(t *testing.T) {
	for _, tc := range []struct {
		name, why string
		obstruct  func(t *testing.T, a *app, root, home string)
	}{
		{"launcher of the source installer", "vecnet-launcher.service", func(t *testing.T, _ *app, _, home string) {
			unit := filepath.Join(home, ".config", "systemd", "user", "vecnet-launcher.service")
			if err := cliFixtureMkdirAll(filepath.Dir(unit), 0700); err != nil {
				t.Fatal(err)
			}
			if err := cliFixtureWriteFile(unit, []byte("[Service]\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"another hook file is missing", "managed hook file is missing", func(t *testing.T, a *app, root, _ string) {
			dir := filepath.Join(root, "sub")
			if err := cliFixtureMkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(localPolicyHook(t, a, dir, "0.2.8")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, root, home := localRegistryFixture(t)
			path := localPolicyHook(t, a, root, "0.2.8")
			tc.obstruct(t, a, root, home)
			localPolicyVersion(t, "0.3.0")
			if err := localPolicyBackground(t, a); err == nil {
				t.Fatal("the project was finished")
			}
			hooks, err := os.ReadFile(path)
			if err != nil || string(hooks) == localPolicyHooks {
				t.Fatalf("release did not take over the hooks: %s %v", hooks, err)
			}
			projects, err := a.localProjects()
			if err != nil {
				t.Fatal(err)
			}
			if p := projects[0]; p.Status == "ready" || !strings.Contains(p.Error, tc.why) || p.AppliedVersion != "" {
				t.Fatalf("the project does not wait for its real reason: %#v", p)
			}
			for _, art := range projects[0].Artifacts {
				if art.Path == path && art.Version != "0.3.0" {
					t.Errorf("hooks of 0.3.0 are recorded as those of %s", art.Version)
				}
			}
			// A development build's report says nothing about the hooks.
			report := localRepairReport{localSetupResult: localSetupResult{State: "pending"}, Version: "dev+0123456789abcdef", BinarySHA256: strings.Repeat("a", 64), AttemptedAt: time.Now().Add(-time.Hour)}
			if err := a.writeLocalState("repair-status.json", mustLocalJSON(report)); err != nil {
				t.Fatal(err)
			}
			localPolicyVersion(t, "0.2.9")
			localPolicyExecutable(t, "opt", "old")
			_ = localPolicyBackground(t, a)
			if raw, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, hooks) {
				t.Fatalf("0.2.9 replaced hooks that 0.3.0 wrote: %s %v", raw, err)
			}
		})
	}
}

// A newer CLI can install hooks while an older one's automatic pass is under way.
// Hook installation does not take the repair lock.
func TestBackgroundRepairLeavesHooksInstalledMeanwhile(t *testing.T) {
	for _, waiting := range []bool{false, true} {
		t.Run(map[bool]string{false: "in a later project", true: "while the pass waits for the file"}[waiting], func(t *testing.T) {
			a, root, _ := localRegistryFixture(t)
			paths := map[string]string{}
			for _, name := range []string{"1-done", "2-busy", "3-later"} {
				worker := *a
				worker.localProjectRoot = filepath.Join(filepath.Dir(root), name)
				if err := cliFixtureMkdir(worker.localProjectRoot, 0700); err != nil {
					t.Fatal(err)
				}
				paths[name] = localPolicyHook(t, &worker, worker.localProjectRoot, "0.2.8")
			}
			unlock, err := lockPath(t.Context(), paths["2-busy"]+".vecnet.lock")
			if err != nil {
				t.Fatal(err)
			}
			unlock = sync.OnceFunc(unlock)
			defer unlock()
			localPolicyVersion(t, "0.2.9")
			localPolicyBudget(t)
			done := make(chan error, 1)
			go func() { done <- a.cmdLocalRepair([]string{"--background"}) }()
			// The backup of the first file shows that the pass has read its rows.
			// Reading the inventory here would make its replacement fail on Windows.
			for working := false; !working; time.Sleep(time.Millisecond) {
				entries, err := os.ReadDir(filepath.Dir(paths["1-done"]))
				if err != nil {
					t.Fatal(err)
				}
				working = slices.ContainsFunc(entries, func(e os.DirEntry) bool { return strings.Contains(e.Name(), ".vecnet-backup-") })
				select {
				case err := <-done:
					t.Fatalf("repair did not wait for the hook file in use: %v", err)
				default:
				}
			}
			name, hooks := "3-later", localPolicyCopyHooks(t)
			if waiting {
				// Written before the pass read it, recorded before the lock is released.
				name, hooks = "2-busy", localPolicyHooks
			} else if err := os.WriteFile(paths[name], []byte(hooks), 0600); err != nil {
				t.Fatal(err)
			}
			localPolicySetup(t, func() error {
				return a.registerLocalArtifactForProject(filepath.Dir(paths[name]), paths[name], "codex-hooks", "0.3.0", time.Now())
			})
			unlock()
			if err := <-done; err != nil {
				t.Fatalf("hooks of a newer CLI failed the repair: %v", err)
			}
			if raw, err := os.ReadFile(paths[name]); err != nil || string(raw) != hooks {
				t.Fatalf("0.2.9 replaced hooks that 0.3.0 installed meanwhile: %s %v", raw, err)
			}
			projects, err := a.localProjects()
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range projects {
				want := "0.2.9"
				if p.Root == filepath.Dir(paths[name]) {
					want = "0.3.0"
				}
				if p.Artifacts[0].Version != want || p.Status != "ready" {
					t.Fatalf("%s: records %s, %s, want %s", p.Root, p.Artifacts[0].Version, p.Status, want)
				}
			}
		})
	}
}

// A project that repair cannot finish must not go on protecting the build that
// an explicit repair has just replaced.
func TestExplicitRepairReleasesSharedHooks(t *testing.T) {
	a, root, _ := localRegistryFixture(t)
	path, gone := localPolicySharedHook(t, a, root, localPolicyHooks, "0.2.8", "dev+0123456789abcdef")
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	localPolicyVersion(t, "0.2.9")
	if err := localPolicyBackground(t, a); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != localPolicyHooks {
		t.Fatalf("automatic repair replaced hooks of a development build: %s %v", raw, err)
	}
	if err := a.cmdLocalRepair(nil); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) == localPolicyHooks {
		t.Fatalf("explicit repair left the hooks: %s %v", raw, err)
	}
	projects, err := a.localProjects()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range projects {
		if len(p.Artifacts) != 1 || p.Artifacts[0].Version != "0.2.9" {
			t.Fatalf("%s still records the replaced build: %#v", p.Root, p.Artifacts)
		}
	}
	localPolicyVersion(t, "0.3.0")
	if !localArtifactReplaceable(localHookFiles(projects), projects[0].Artifacts[0]) {
		t.Fatal("the next release may not maintain the hooks")
	}
}

// A pass that leaves hooks alone is complete, but says so, and does not repeat
// itself because of them.
func TestBackgroundRepairNamesHooksItLeft(t *testing.T) {
	const dev = "dev+0123456789abcdef"
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, a *app, root string) string
		build string // named as the one that keeps the hooks
	}{
		{"development build", func(t *testing.T, a *app, root string) string { return localPolicyHook(t, a, root, dev) }, dev},
		{"development build in one of two projects", func(t *testing.T, a *app, root string) string {
			path, _ := localPolicySharedHook(t, a, root, localPolicyHooks, "0.2.8", dev)
			return path
		}, dev},
		{"newer release beside an outdated record", func(t *testing.T, a *app, root string) string {
			path, _ := localPolicySharedHook(t, a, root, localPolicyHooks, dev, "0.3.1")
			localPolicyStaleRow(t, a, root)
			return path
		}, "0.3.1"},
		{"deleted project", func(t *testing.T, a *app, root string) string {
			return localPolicyUserHook(t, a, root, localPolicyHooks, dev)
		}, dev},
		{"deleted projects, one without a version", func(t *testing.T, a *app, root string) string {
			return localPolicyUserHook(t, a, root, localPolicyCopyHooks(t), "0.2.8", "legacy")
		}, "no recorded version"},
		{"older release", func(t *testing.T, a *app, root string) string { return localPolicyHook(t, a, root, "0.2.8") }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, root, _ := localRegistryFixture(t)
				a.ctx = t.Context()
				path := tc.setup(t, a, root)
				time.Sleep(time.Minute) // hooks registered at the time of an attempt count as new
				localPolicyVersion(t, "0.3.0")
				if err := localPolicyBackground(t, a); err != nil {
					t.Fatal(err)
				}
				report := localPolicyReport(t, a)
				if report.State != "ready" || (tc.build == "") != (report.Reason == "") ||
					tc.build != "" && (strings.Count(report.Reason, "hooks ") != 1 || !strings.Contains(report.Reason, "hooks "+path+" ("+tc.build+")") || !strings.Contains(report.Reason, "`vecnet repair`")) {
					t.Fatalf("%#v, want the hooks named as those of %q", report, tc.build)
				}
				starts := 0
				a.localRepairStart = func(*exec.Cmd) error { starts++; return nil }
				for range 3 {
					time.Sleep(time.Minute) // past the marker that limits repairs
					a.localStartup([]string{"peers"})
				}
				if starts != 0 {
					t.Fatalf("scheduled %d repairs", starts)
				}
				if err := a.cmdLocalRepair(nil); err != nil {
					t.Fatal(err)
				}
				if report := localPolicyReport(t, a); report.State != "ready" || report.Reason != "" {
					t.Fatalf("after an explicit repair: %#v", report)
				}
			})
		})
	}
}

// Another installer may have written the file since, or the same content; its
// record must stand.
func TestClaimLocalHooksLeavesLaterInstallation(t *testing.T) {
	for name, wrote := range map[string]string{"other content": "what this CLI wrote", "same content": localPolicyHooks} {
		t.Run(name, func(t *testing.T) {
			a, root, _ := localRegistryFixture(t)
			path, _ := localPolicySharedHook(t, a, root, localPolicyHooks, "0.2.8", "0.2.8")
			known, err := a.localProjects()
			if err != nil {
				t.Fatal(err)
			}
			localPolicyRegister(t, a, path, "0.3.0")
			before, err := a.localProjects()
			if err != nil {
				t.Fatal(err)
			}
			localPolicyVersion(t, "0.2.9")
			if err := a.claimLocalHooks(path, hookDigest([]byte(wrote)), known); err != nil {
				t.Fatal(err)
			}
			after, err := a.localProjects()
			if err != nil {
				t.Fatal(err)
			}
			if string(mustLocalJSON(after)) != string(mustLocalJSON(before)) {
				t.Fatalf("claimed hooks that another build wrote:\n%#v\n%#v", before, after)
			}
		})
	}
}

// Installing on request in one project moves the shared file for all of them.
func TestHookInstallReleasesSharedHooks(t *testing.T) {
	a, root, _ := localRegistryFixture(t)
	path, _ := localPolicySharedHook(t, a, root, localPolicyHooks, "0.2.8", "dev+0123456789abcdef")
	localPolicyVersion(t, "0.2.9")
	if err := a.installCodexHooks(path, "vecnet", opts{vals: map[string][]string{"write": {}}}); err != nil {
		t.Fatal(err)
	}
	projects, err := a.localProjects()
	if err != nil {
		t.Fatal(err)
	}
	localPolicyVersion(t, "0.3.0")
	if !localArtifactReplaceable(localHookFiles(projects), projects[0].Artifacts[0]) {
		t.Fatalf("the replaced build still keeps the next release from the hooks: %#v", projects)
	}
}

// Hooks found without a record may belong to the installed release.
func TestLocalStartupLeavesUnrecordedHooksToReleases(t *testing.T) {
	const outdated = `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"vecnet hook --profile p --event user-prompt","timeout":5}]}]}}`
	const fromPath = `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"vecnet hook --client codex --event user-prompt","timeout":5}]}]}}`
	for name, hooks := range map[string]string{"outdated": outdated, "vecnet from PATH": fromPath} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, root, _ := localRegistryFixture(t)
				path := filepath.Join(root, ".codex", "hooks.json")
				if err := cliFixtureMkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := cliFixtureWriteFile(path, []byte(hooks), 0600); err != nil {
					t.Fatal(err)
				}
				starts := 0
				a.localRepairStart = func(*exec.Cmd) error { starts++; return nil }
				for _, version := range []string{"dev+0123456789abcdef", "2026.1224.1405+7d14ca2f"} {
					localPolicyVersion(t, version)
					a.localStartup([]string{"peers"})
					if starts != 0 {
						t.Fatalf("%s scheduled a repair of hooks it may not replace", version)
					}
				}
				localPolicyVersion(t, "0.2.9")
				a.localStartup([]string{"peers"})
				if starts != 1 {
					t.Fatalf("release started %d repairs, want 1", starts)
				}
			})
		})
	}
}

func TestBackgroundRepairLeavesHooksOfAnotherCopyOfThisVersion(t *testing.T) {
	a, root, _ := localRegistryFixture(t)
	other := filepath.Join(t.TempDir(), "vecnet")
	if err := cliFixtureWriteFile(other, []byte("other copy"), 0700); err != nil {
		t.Fatal(err)
	}
	command, err := json.Marshal(codexHookWord(other) + " hook --client codex --event user-prompt")
	if err != nil {
		t.Fatal(err)
	}
	hooks := `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":` + string(command) + `,"timeout":5}]}]}}`
	path := filepath.Join(root, "hooks.json")
	if err := cliFixtureWriteFile(path, []byte(hooks), 0600); err != nil {
		t.Fatal(err)
	}
	localPolicyRegister(t, a, path, localSoftwareVersion())
	if err := localPolicyBackground(t, a); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != hooks {
		t.Fatalf("hooks moved between two copies of one version: %s %v", raw, err)
	}
	// A copy that is gone cannot run them.
	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}
	if err := localPolicyBackground(t, a); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) == hooks {
		t.Fatalf("hooks still call a deleted copy: %s %v", raw, err)
	}
}

func TestLocalStartupDoesNotScheduleForRefusedCopy(t *testing.T) {
	for _, tc := range []struct {
		name, reported, running string
		otherBytes              bool
		setup                   bool
		starts                  int
	}{
		{"newer release", "0.2.8", "0.2.9", false, false, 1},
		{"older release", "0.2.9", "0.2.3", false, true, 0},
		{"same version with other bytes", "0.2.9", "0.2.9", true, true, 0},
		{"development build", "0.2.9", "dev+0123456789abcdef", false, false, 0},
		{"release after a stamped build", "2026.1224.1405+7d14ca2f", "0.2.9", false, false, 0},
		// Nothing here belongs to another build's runtime, so saved setup proceeds.
		{"development build with saved setup", "0.2.9", "dev+0123456789abcdef", false, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Logical time: disk speed must not use up the 200ms startup budget.
			synctest.Test(t, func(t *testing.T) {
				a, root, _ := localRegistryFixture(t)
				localPolicyHook(t, a, root, tc.reported)
				localPolicyVersion(t, tc.running)
				digest := localBinarySHA256()
				if tc.otherBytes {
					digest = strings.Repeat("a", 64)
				}
				// Old enough for the periodic check.
				report := localRepairReport{localSetupResult: localSetupResult{State: "ready"}, Version: tc.reported, BinarySHA256: digest, AttemptedAt: time.Now().Add(-time.Hour)}
				if err := a.writeLocalState("repair-status.json", mustLocalJSON(report)); err != nil {
					t.Fatal(err)
				}
				if tc.setup {
					if err := a.saveLocalEnrollment(localEnrollment{IntentID: "id", Config: filepath.Join(root, "config.toml"), Profile: "p", Directory: root, ThreadID: bindT1, CodexHome: root, State: "pending", UpdatedAt: time.Now()}); err != nil {
						t.Fatal(err)
					}
				}
				starts := 0
				a.localRepairStart = func(*exec.Cmd) error { starts++; return nil }
				a.localStartup([]string{"peers"})
				if starts != tc.starts {
					t.Fatalf("%s with an installation kept by %s started %d repairs, want %d", tc.running, tc.reported, starts, tc.starts)
				}
			})
		})
	}
}

// localPolicyRuntime installs a managed runtime of the given version without a
// service manager.
func localPolicyRuntime(t *testing.T, home, version string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("managed systemd runtime")
	}
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(t.TempDir(), "vecnet")
	if err := cliFixtureWriteFile(binary, []byte("installed"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := localruntime.Ensure(t.Context(), localPolicyRuntimeOptions(home, binary, version, "active")); err != nil {
		t.Fatal(err)
	}
}

func localPolicyRuntimeOptions(home, binary, version, state string) localruntime.Options {
	run := func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch command := strings.Join(args, " "); {
		case strings.Contains(command, "--version"):
			return []byte("v22.18.0"), nil
		case strings.Contains(command, " show "):
			return []byte("LoadState=loaded\nActiveState=" + state + "\nUnitFileState=enabled\n"), nil
		}
		return nil, nil
	}
	return localruntime.Options{Home: home, Binary: binary, Node: "/opt/node/bin/node", Version: version, Getenv: func(string) string { return "" }, Run: run}
}

// localPolicyManualUnit leaves the unit that scripts/install-codex-delivery.py
// writes, which has no manifest.
func localPolicyManualUnit(t *testing.T, home string) (path string, unit []byte) {
	t.Helper()
	localPolicyRuntime(t, home, "0.2.8")
	installed, err := localruntime.Read(home)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(installed.Unit)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for old, new := range map[string]string{
		"# vecnet managed standalone delivery v1\n":    "",
		"Environment=\"VECNET_LOCAL_MAINTENANCE=0\"\n": "",
		installed.Release: filepath.Join(filepath.Dir(installed.Release), "0123456789abcdefabcd"),
	} {
		if !strings.Contains(text, old) {
			t.Fatalf("unit has no %q:\n%s", old, text)
		}
		text = strings.ReplaceAll(text, old, new)
	}
	if err := os.WriteFile(installed.Unit, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(filepath.Dir(installed.Release), "manifest.json")); err != nil {
		t.Fatal(err)
	}
	return installed.Unit, []byte(text)
}

// A manual unit has no recorded version, so it stays. Hooks have records of
// their own.
func TestBackgroundRepairMaintainsHooksBesideManualUnit(t *testing.T) {
	for _, tc := range []struct{ name, installed, running, service, state string }{
		{"older hooks", "0.2.8", "0.2.9", "active", "ready"},
		{"newer hooks", "0.3.0", "0.2.9", "active", "ready"},
		{"stopped service", "0.2.8", "0.2.9", "inactive", "pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, root, home := localRegistryFixture(t)
			unitPath, unit := localPolicyManualUnit(t, home)
			path := localPolicyHook(t, a, root, tc.installed)
			localPolicyVersion(t, tc.running)
			binary := filepath.Join(t.TempDir(), "vecnet")
			if err := cliFixtureWriteFile(binary, []byte("running"), 0700); err != nil {
				t.Fatal(err)
			}
			a.localRuntime = func(ctx context.Context) error {
				o := localPolicyRuntimeOptions(home, binary, tc.running, tc.service)
				o.Automatic = true
				_, err := localruntime.Ensure(ctx, o)
				return err
			}
			starts := 0
			// Logical time: disk speed must not use up the 200ms startup budget.
			synctest.Test(t, func(t *testing.T) {
				worker := *a
				worker.ctx = t.Context()
				worker.localRepairStart = func(*exec.Cmd) error { starts++; return nil }
				worker.localStartup([]string{"peers"})
			})
			if starts != 1 {
				t.Fatalf("scheduled %d repairs beside a manual unit, want 1", starts)
			}
			if err := localPolicyBackground(t, a); (err == nil) != (tc.state == "ready") {
				t.Fatalf("repair beside a manual unit: %v", err)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if replaced := string(raw) != localPolicyHooks; replaced != (tc.installed == "0.2.8") {
				t.Fatalf("%s replaced hooks of %s: %t", tc.running, tc.installed, replaced)
			}
			if got, err := os.ReadFile(unitPath); err != nil || !bytes.Equal(got, unit) {
				t.Fatalf("manual unit changed: %s %v", got, err)
			}
			report := localPolicyReport(t, a)
			if report.State != tc.state || report.Version != tc.running || !strings.Contains(report.Reason, "stays at a build with no recorded version") {
				t.Fatalf("%#v", report)
			}
			projects, err := a.localProjects()
			if err != nil || projects[0].Status == "pending" {
				t.Fatalf("project waits for a runtime that stays as it is: %#v %v", projects, err)
			}
		})
	}
}

// Recorded versions cannot tell two builds of one version apart, so the runtime
// decides under its own lock. The report it leaves is what stops the refused
// copy from scheduling the same repair again.
func TestBackgroundRepairStopsAtRuntimeOfAnotherBuild(t *testing.T) {
	a, root, home := localRegistryFixture(t)
	path := localPolicyHook(t, a, root, "legacy")
	localPolicyRuntime(t, home, "0.2.9")
	localPolicyVersion(t, "0.2.9")
	kept := &localruntime.KeptError{Installed: localruntime.Result{Version: "0.2.9", BinarySHA256: hookDigest([]byte("installed"))}, Running: "0.2.9", Active: true}
	a.localRuntime = func(context.Context) error { return kept }
	temporary := localRepairAttempt{Version: "0.3.0", AttemptedAt: time.Now().UTC()}
	if err := a.writeLocalState("repair-status.json", mustLocalJSON(localRepairReport{Temporary: &temporary})); err != nil {
		t.Fatal(err)
	}
	starts := 0
	a.localRepairStart = func(*exec.Cmd) error { starts++; return nil }
	startup := func() {
		t.Helper()
		// Logical time: disk speed must not use up the 200ms startup budget.
		synctest.Test(t, func(t *testing.T) {
			worker := *a
			worker.ctx = t.Context()
			worker.localStartup([]string{"peers"})
		})
	}
	startup()
	if starts != 1 {
		t.Fatalf("started %d repairs before the runtime was asked, want 1", starts)
	}
	if err := localPolicyBackground(t, a); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != localPolicyHooks {
		t.Fatalf("refused copy went on to change hooks: %s %v", raw, err)
	}
	report := localPolicyReport(t, a)
	if report.State != "ready" || report.Version != "0.2.9" || report.BinarySHA256 != hookDigest([]byte("installed")) || !strings.Contains(report.Reason, "vecnet repair") {
		t.Fatalf("report does not name the build that is kept: %#v", report)
	}
	if report.Temporary == nil || *report.Temporary != temporary {
		t.Fatalf("refused copy cleared a temporary copy's attempt: %#v", report.Temporary)
	}
	state := filepath.Dir(localRegistryInventory(home))
	if err := os.Remove(filepath.Join(state, "repair-requested.json")); err != nil {
		t.Fatal(err)
	}
	startup()
	if starts != 1 {
		t.Fatal("refused copy scheduled the same repair again")
	}
	if err := os.Remove(filepath.Join(state, "repair-status.json")); err != nil {
		t.Fatal(err)
	}
	kept.Active = false
	if err := localPolicyBackground(t, a); err != nil {
		t.Fatal(err)
	}
	if report := localPolicyReport(t, a); report.State != "pending" {
		t.Fatalf("a runtime that is not running was reported ready: %#v", report)
	}
	startup()
	if starts != 1 {
		t.Fatal("refused copy keeps retrying another build's unfinished activation")
	}
}

// localPolicyInstalls records what callers ask of the runtime installer.
func localPolicyInstalls(t *testing.T, result error) *[]localruntime.Options {
	t.Helper()
	previous := installLocalRuntime
	t.Cleanup(func() { installLocalRuntime = previous })
	asked := &[]localruntime.Options{}
	installLocalRuntime = func(_ context.Context, o localruntime.Options) error {
		*asked = append(*asked, o)
		return result
	}
	return asked
}

// Only a repair that the user asked for by name may replace any build.
func TestOnlyExplicitRepairReplacesAnyRuntime(t *testing.T) {
	asked := func(t *testing.T, installs *[]localruntime.Options, automatic bool) {
		t.Helper()
		if len(*installs) != 1 {
			t.Fatalf("asked for %d installations, want 1", len(*installs))
		}
		if o := (*installs)[0]; o.Automatic != automatic || o.Version != localSoftwareVersion() || o.Home == "" || o.Binary == "" {
			t.Fatalf("asked for %#v, want automatic=%t", o, automatic)
		}
	}
	for name, args := range map[string][]string{"background repair": {"--background"}, "explicit repair": nil} {
		t.Run(name, func(t *testing.T) {
			a, _, home := localRegistryFixture(t)
			unit := filepath.Join(home, ".config/systemd/user/vecnet-codex-delivery.service")
			if err := cliFixtureMkdirAll(filepath.Dir(unit), 0700); err != nil {
				t.Fatal(err)
			}
			if err := cliFixtureWriteFile(unit, []byte("[Service]\n"), 0600); err != nil {
				t.Fatal(err)
			}
			installs := localPolicyInstalls(t, nil)
			localPolicyBudget(t)
			if err := a.cmdLocalRepair(args); err != nil {
				t.Fatal(err)
			}
			asked(t, installs, args != nil)
		})
	}
	t.Run("enrollment", func(t *testing.T) {
		localSetupPlainDirectoryGit(t)
		f := newBindFixture(t)
		if err := cliFixtureChmod(f.env["HOME"], 0700); err != nil {
			t.Fatal(err)
		}
		f.now = time.Now().UTC()
		t.Chdir(t.TempDir())
		f.env["CODEX_THREAD_ID"] = bindT1
		f.bind("p", bindT1)
		writeSetupStatus(t, f)
		installs := localPolicyInstalls(t, nil)
		a := &app{ctx: context.Background(), stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}, getenv: func(k string) string { return f.env[k] }}
		intent := prepareEnrollmentFixture(t, a, "p")
		commitEnrollmentFixture(t, a, intent, "peer_A")
		if got := a.reconcileLocalEnrollment(*intent); got.State != "ready" {
			t.Fatalf("%#v", got)
		}
		asked(t, installs, true)
	})
	for _, active := range []bool{true, false} {
		t.Run(map[bool]string{true: "Claude setup beside another build", false: "Claude setup beside a stopped build"}[active], func(t *testing.T) {
			kept := &localruntime.KeptError{Installed: localruntime.Result{Version: "0.3.0"}, Running: "0.2.9", Active: active}
			installs := localPolicyInstalls(t, kept)
			f := newClaudeSetupFixture(t)
			// Outside the session: whether this one registers is not the subject.
			f.enroll()
			delete(f.env, "CLAUDECODE")
			*installs = nil
			want := claudeEnrollmentArmed
			if !active {
				want = claudeEnrollmentPending
			}
			if got := f.app().reconcileClaudeEnrollment(t.Context(), f.enrollments()[0]); got.State != want || !active && !strings.Contains(got.Reason, kept.Error()) {
				t.Fatalf("setup beside runtime 0.3.0, active=%t: %#v", active, got)
			}
			asked(t, installs, true)
		})
	}
}

// On Windows only the report names the runtime's version before a repair runs.
func TestRepairRefusedByReportedRuntime(t *testing.T) {
	_, _, home := localRegistryFixture(t)
	unit := filepath.Join(home, ".config/systemd/user/vecnet-codex-delivery.service")
	if err := cliFixtureMkdirAll(filepath.Dir(unit), 0700); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureWriteFile(unit, []byte("[Service]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	localPolicyVersion(t, "0.2.9")
	for installed, refused := range map[string]bool{"0.2.8": false, "0.2.9": false, "0.3.0": true, "dev+0123456789abcdef": true} {
		if got := localRepairRefused(home, localRepairReport{Runtime: &localRepairRuntime{Version: installed}}); got != refused {
			t.Errorf("runtime %s refuses 0.2.9: %t, want %t", installed, got, refused)
		}
	}
}

// Nobody can use a kept runtime that does not verify, so repair is not done.
func TestKeptRuntimeThatCannotBeVerifiedIsPending(t *testing.T) {
	a, _, home := localRegistryFixture(t)
	localPolicyRuntime(t, home, "0.2.9")
	kept := &localruntime.KeptError{Installed: localruntime.Result{Version: "0.2.9"}, Running: "0.2.3", Active: true}
	if err := a.reportKeptRuntime(kept); err != nil {
		t.Fatal(err)
	}
	if report := localPolicyReport(t, a); report.State != "ready" {
		t.Fatalf("a runtime that verifies is not ready: %#v", report)
	}
	installed, err := localruntime.Read(home)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(installed.Release, "vecnet")); err != nil {
		t.Fatal(err)
	}
	if err := a.reportKeptRuntime(kept); err != nil {
		t.Fatal(err)
	}
	if report := localPolicyReport(t, a); report.State != "pending" || !strings.Contains(report.Reason, "cannot be verified") {
		t.Fatalf("a damaged runtime was reported ready: %#v", report)
	}
}

// A newer copy may have repaired after this one was scheduled.
func TestBackgroundRepairRechecksRefusal(t *testing.T) {
	a, root, _ := localRegistryFixture(t)
	path := localPolicyHook(t, a, root, "0.2.8")
	localPolicyVersion(t, "0.2.9")
	newer := localRepairReport{localSetupResult: localSetupResult{State: "ready"}, Version: "0.3.0", BinarySHA256: strings.Repeat("a", 64), AttemptedAt: time.Now().UTC()}
	if err := a.writeLocalState("repair-status.json", mustLocalJSON(newer)); err != nil {
		t.Fatal(err)
	}
	if err := localPolicyBackground(t, a); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != localPolicyHooks {
		t.Fatalf("older copy repaired after a newer one: %s %v", raw, err)
	}
	if report := localPolicyReport(t, a); report.Version != "0.3.0" {
		t.Fatalf("older copy replaced the newer one's report: %#v", report)
	}
}

func TestLocalStartupDoesNotAdoptHooksOfAnotherCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, root, _ := localRegistryFixture(t)
		localPolicyVersion(t, "0.2.9")
		path := filepath.Join(root, ".codex", "hooks.json")
		if err := cliFixtureMkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := cliFixtureWriteFile(path, []byte(localPolicyCopyHooks(t)), 0600); err != nil {
			t.Fatal(err)
		}
		starts := 0
		a.localRepairStart = func(*exec.Cmd) error { starts++; return nil }
		adopted := func() int {
			t.Helper()
			a.localStartup([]string{"peers"})
			projects, err := a.localProjects()
			if err != nil || len(projects) != 1 {
				t.Fatalf("%#v %v", projects, err)
			}
			return len(projects[0].Artifacts)
		}
		if n := adopted(); n != 0 || starts != 0 {
			t.Fatalf("adopted %d hook files of a working copy, started %d repairs", n, starts)
		}
		// Hooks that nobody can run are open to adoption.
		if err := cliFixtureWriteFile(path, []byte(strings.Replace(localPolicyHooks, "vecnet hook", filepath.ToSlash(filepath.Join(root, "gone", "vecnet"))+" hook", 1)), 0600); err != nil {
			t.Fatal(err)
		}
		if n := adopted(); runtime.GOOS != "windows" && (n != 1 || starts != 1) {
			t.Fatalf("adopted %d broken hook files, started %d repairs", n, starts)
		}
	})
}

// Hooks without a record, for example after `vecnet projects forget`, stay with
// the working copy that they call until somebody runs repair.
func TestExplicitRepairTakesOverUnrecordedHooks(t *testing.T) {
	for _, tc := range []struct {
		name, dir                     string
		explicit, temporary, replaced bool
	}{
		{name: "user level", dir: "home", explicit: true, replaced: true},
		{name: "project", dir: "project", explicit: true, replaced: true},
		{name: "user level, automatic", dir: "home"},
		{name: "project, automatic", dir: "project"},
		{name: "user level, build in a worktree", dir: "home", explicit: true, temporary: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, root, _ := localRegistryFixture(t)
			localPolicyVersion(t, "0.3.0")
			if tc.temporary {
				localPolicyWorktree(t)
			}
			path := filepath.Join(filepath.Dir(root), tc.dir, ".codex", "hooks.json")
			if err := cliFixtureMkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			hooks := localPolicyCopyHooks(t)
			if err := cliFixtureWriteFile(path, []byte(hooks), 0600); err != nil {
				t.Fatal(err)
			}
			repair := func() error { return localPolicyBackground(t, a) }
			if tc.explicit {
				repair = func() error { return a.cmdLocalRepair(nil) }
			}
			if err := repair(); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if replaced := string(raw) != hooks; replaced != tc.replaced {
				t.Fatalf("replaced the hooks: %t, want %t", replaced, tc.replaced)
			}
			projects, err := a.localProjects()
			if err != nil {
				t.Fatal(err)
			}
			if !tc.replaced {
				if len(projects) != 0 {
					t.Fatalf("registered %#v", projects)
				}
				return
			}
			if len(projects) != 1 || projects[0].Root != root || projects[0].Status != "ready" || len(projects[0].Artifacts) != 1 || projects[0].Artifacts[0].Path != path || projects[0].Artifacts[0].Version != "0.3.0" {
				t.Fatalf("%#v", projects)
			}
		})
	}
}

// Without a directory to register hooks for, repair must not say that it is done.
func TestExplicitRepairNamesUnrecordedHooksItCannotRegister(t *testing.T) {
	a, root, _ := localRegistryFixture(t)
	localPolicyVersion(t, "0.3.0")
	a.localProjectRoot = filepath.Join(root, "gone")
	if err := a.cmdLocalRepair(nil); err != nil {
		t.Fatalf("nothing to register: %v", err)
	}
	path := filepath.Join(filepath.Dir(root), "home", ".codex", "hooks.json")
	if err := cliFixtureMkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureWriteFile(path, []byte(localPolicyCopyHooks(t)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.cmdLocalRepair(nil); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("repair error=%v, want one that names %s", err, path)
	}
}

func TestLocalStartupReadsInstalledRuntimeVersion(t *testing.T) {
	a, _, home := localRegistryFixture(t)
	localPolicyRuntime(t, home, "0.2.9")
	synctest.Test(t, func(t *testing.T) {
		starts := 0
		a := *a
		a.ctx = t.Context()
		a.localRepairStart = func(*exec.Cmd) error { starts++; return nil }
		// No report exists yet, so only the runtime's own record can refuse.
		localPolicyVersion(t, "0.2.3")
		a.localStartup([]string{"peers"})
		if starts != 0 {
			t.Fatal("older copy scheduled a repair of a newer runtime")
		}
		localPolicyVersion(t, "0.3.0")
		a.localStartup([]string{"peers"})
		if starts != 1 {
			t.Fatalf("newer copy started %d repairs of an older runtime", starts)
		}
	})
}

func TestEnrollmentAcceptsActiveRuntimeOfAnotherBuild(t *testing.T) {
	localSetupPlainDirectoryGit(t)
	for _, active := range []bool{true, false} {
		t.Run(map[bool]string{true: "active", false: "stopped"}[active], func(t *testing.T) {
			f := newBindFixture(t)
			if err := cliFixtureChmod(f.env["HOME"], 0700); err != nil {
				t.Fatal(err)
			}
			f.now = time.Now().UTC()
			t.Chdir(t.TempDir())
			f.env["CODEX_THREAD_ID"] = bindT1
			f.bind("p", bindT1)
			writeSetupStatus(t, f)
			kept := &localruntime.KeptError{Installed: localruntime.Result{Version: "0.3.0"}, Running: "0.2.9", Active: active}
			a := &app{ctx: context.Background(), stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}, getenv: func(k string) string { return f.env[k] }, localRuntime: func(context.Context) error { return kept }}
			intent := prepareEnrollmentFixture(t, a, "p")
			commitEnrollmentFixture(t, a, intent, "peer_A")
			got := a.reconcileLocalEnrollment(*intent)
			if active && got.State != "ready" {
				t.Fatalf("enrollment refused a running newer runtime: %#v", got)
			}
			if !active && (got.State != "pending" || got.Reason != kept.Error()) {
				t.Fatalf("enrollment accepted a stopped runtime: %#v", got)
			}
		})
	}
}

// The retry that enrollment prints is `vecnet repair`, which would downgrade here.
func TestPendingEnrollmentSaysThatRepairReplacesRuntime(t *testing.T) {
	localSetupPlainDirectoryGit(t)
	for _, tc := range []struct {
		name          string
		kept, expired bool
	}{{"kept runtime", true, false}, {"own runtime", false, false}, {"expired binding", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBindFixture(t)
			if err := cliFixtureChmod(f.env["HOME"], 0700); err != nil {
				t.Fatal(err)
			}
			// Logical time counts only the waits, not a slow disk.
			synctest.Test(t, func(t *testing.T) {
				transport := http.DefaultTransport
				http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					f.server.Config.Handler.ServeHTTP(w, req)
					return w.Result(), nil
				})
				t.Cleanup(func() { http.DefaultTransport = transport })
				f.now = time.Now().UTC()
				if tc.expired {
					f.now = f.now.Add(-48 * time.Hour)
				}
				f.bind("p", bindT1)
				f.env["CODEX_THREAD_ID"] = bindT1
				t.Chdir(t.TempDir())
				a := &app{ctx: t.Context(), stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}, getenv: func(k string) string { return f.env[k] }, localRuntime: func(context.Context) error {
					if tc.kept {
						return &localruntime.KeptError{Installed: localruntime.Result{Version: "0.3.0"}, Running: "0.2.9", Active: true}
					}
					return nil
				}}
				localPolicyVersion(t, "0.2.9")
				intent := prepareEnrollmentFixture(t, a, "p")
				commitEnrollmentFixture(t, a, intent, "peer_A")
				got := a.reconcileLocalEnrollment(*intent)
				if got.State != "pending" || !tc.expired && !strings.HasPrefix(got.Reason, "connector status unavailable") || tc.expired && got.Reason != codexNoActiveBinding {
					t.Fatalf("%#v", got)
				}
				if hint := strings.Contains(got.Reason, "`vecnet repair` with this CLI (0.2.9) would replace the delivery runtime in use (0.3.0)"); hint != (tc.kept && !tc.expired) {
					t.Fatalf("reason=%q", got.Reason)
				}
			})
		})
	}
}

// localPolicyWorktree runs the test as a CLI built in a git worktree.
func localPolicyWorktree(t *testing.T) string {
	t.Helper()
	return localPolicyExecutable(t, "opt", "repo", ".worktrees", "wip")
}

func TestRepairFromWorktreeLeavesHooks(t *testing.T) {
	const working = `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"vecnet hook --client codex --event user-prompt","timeout":5}]}]}}`
	const outdated = `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"vecnet hook --profile p --event user-prompt","timeout":5}]}]}}`
	for _, tc := range []struct {
		name, hooks string
		args        []string
		wantErr     string
	}{
		{name: "automatic", hooks: working, args: []string{"--background"}},
		{name: "automatic with outdated hooks", hooks: outdated, args: []string{"--background"}},
		{name: "explicit", hooks: working},
		{name: "explicit with outdated hooks", hooks: outdated, wantErr: "vecnet hook install --client codex --settings "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, root, _ := localRegistryFixture(t)
			path := filepath.Join(root, "hooks.json")
			if err := cliFixtureWriteFile(path, []byte(tc.hooks), 0600); err != nil {
				t.Fatal(err)
			}
			localPolicyRegister(t, a, path, "0.2.8")
			localPolicyVersion(t, "0.2.9")
			localPolicyWorktree(t)
			localPolicyBudget(t)
			err := a.cmdLocalRepair(tc.args)
			if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("repair error=%v, want %q", err, tc.wantErr)
			}
			if raw, err := os.ReadFile(path); err != nil || string(raw) != tc.hooks {
				t.Fatalf("hooks now call a build that will disappear: %s %v", raw, err)
			}
			projects, err := a.localProjects()
			if err != nil || projects[0].Artifacts[0].Version != "0.2.8" || projects[0].AppliedVersion != "" {
				t.Fatalf("hooks recorded as updated: %#v %v", projects, err)
			}
			report := localPolicyReport(t, a)
			if !strings.Contains(report.Reason, "worktree") {
				t.Fatalf("report does not say why hooks were left: %#v", report)
			}
			// Nothing of this copy was installed, so it must not hold off others.
			if report.Version != "" || report.BinarySHA256 != "" || !report.AttemptedAt.IsZero() {
				t.Fatalf("temporary copy claimed the installation: %#v", report)
			}
		})
	}
}

// localPolicyTemporary runs the test as a CLI in the shared temporary directory,
// in a process that has a TMPDIR of its own.
func localPolicyTemporary(t *testing.T) {
	t.Helper()
	t.Setenv("TMPDIR", "/opt/agent-1")
	previous := localExecutable
	localExecutable = func() (string, error) { return "/tmp/x1/vecnet", nil }
	t.Cleanup(func() { localExecutable = previous })
}

func TestRepairFromSharedTemporaryDirectoryLeavesHooks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no shared temporary directory")
	}
	a, root, _ := localRegistryFixture(t)
	hooks := localPolicyCopyHooks(t)
	path := filepath.Join(root, "hooks.json")
	if err := cliFixtureWriteFile(path, []byte(hooks), 0600); err != nil {
		t.Fatal(err)
	}
	localPolicyRegister(t, a, path, "0.2.9")
	localPolicyVersion(t, "0.3.0")
	localPolicyTemporary(t)
	synctest.Test(t, func(t *testing.T) {
		worker := *a
		worker.ctx = t.Context()
		worker.localRepairStart = func(*exec.Cmd) error {
			t.Error("scheduled a repair that must leave the hooks alone")
			return nil
		}
		worker.localStartup([]string{"peers"})
	})
	if err := localPolicyBackground(t, a); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != hooks {
		t.Fatalf("hooks moved off the installed copy: %s %v", raw, err)
	}
}

// A copy that will disappear and the installed CLI, used in turn, each repair
// once and not on every command.
func TestTemporaryCopyKeepsInstalledAttempt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("launcher unit is a systemd file here")
	}
	synctest.Test(t, func(t *testing.T) {
		a, _, home := localRegistryFixture(t)
		unit := filepath.Join(home, ".config/systemd/user/vecnet-launcher-p-0123456789abcdef.service")
		if err := cliFixtureMkdirAll(filepath.Dir(unit), 0700); err != nil {
			t.Fatal(err)
		}
		if err := cliFixtureWriteFile(unit, []byte("[Service]\n"), 0600); err != nil {
			t.Fatal(err)
		}
		starts := 0
		a.localRepairStart = func(*exec.Cmd) error { starts++; return nil }
		installed := localExecutable
		localPolicyVersion(t, "0.2.9")
		use := func(temporary bool) int {
			t.Helper()
			// Past the 30 s that hold off any repair, within the ten-minute check.
			time.Sleep(40 * time.Second)
			localVersion, localExecutable = "0.2.9", installed
			if temporary {
				localVersion = "0.3.0"
				localPolicyWorktree(t)
			}
			before := starts
			a.localStartup([]string{"peers"})
			if starts > before {
				// The launcher is not registered, so the attempt fails each time.
				if err := localPolicyBackground(t, a); err == nil {
					t.Fatal("unregistered launcher repaired")
				}
			}
			return starts - before
		}
		var got []int
		for range 3 {
			got = append(got, use(true), use(false))
		}
		if !slices.Equal(got, []int{1, 1, 0, 0, 0, 0}) {
			t.Fatalf("repairs per command, temporary and installed copy in turn: %v", got)
		}
		before := localPolicyReport(t, a)
		time.Sleep(11 * time.Minute)
		if use(true) != 1 {
			t.Fatal("temporary copy skipped the periodic check")
		}
		after := localPolicyReport(t, a)
		if after.Temporary == nil || after.Temporary.Version != "0.3.0" || !after.Temporary.AttemptedAt.After(before.Temporary.AttemptedAt) {
			t.Fatalf("temporary copy's own attempt not recorded: %#v", after.Temporary)
		}
		if before.Version != "0.2.9" || after.Version != before.Version || after.BinarySHA256 != before.BinarySHA256 || !after.AttemptedAt.Equal(before.AttemptedAt) {
			t.Fatalf("temporary copy changed the installed copy's attempt:\n%#v\n%#v", before, after)
		}
	})
}

// A copy that leaves registered work to the installed one must not report that
// work as done.
func TestTemporaryCopyKeepsWhatTheInstalledCopyFound(t *testing.T) {
	const customized = `{"hooks":{}}`
	for _, tc := range []struct{ name, damage string }{{"missing hook file", ""}, {"customized hooks", customized}} {
		t.Run(tc.name, func(t *testing.T) {
			a, root, home := localRegistryFixture(t)
			missing := filepath.Join(filepath.Dir(home), "missing")
			if err := cliFixtureMkdir(missing, 0700); err != nil {
				t.Fatal(err)
			}
			worker := *a
			worker.localProjectRoot = missing
			if err := os.Remove(localPolicyHook(t, &worker, missing, "0.2.9")); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(missing); err != nil {
				t.Fatal(err)
			}
			path := localPolicyHook(t, a, root, "0.2.9")
			localPolicyVersion(t, "0.2.9")
			localPolicyBudget(t)
			installed := localExecutable
			use := func(temporary bool, args ...string) localRepairReport {
				t.Helper()
				localVersion, localExecutable = "0.2.9", installed
				if temporary {
					localVersion = "0.3.0"
					localPolicyWorktree(t)
				}
				_ = a.cmdLocalRepair(args)
				report := localPolicyReport(t, a)
				if len(report.Deferred) != 1 || report.Deferred[0].Root != missing {
					t.Fatalf("missing project not listed: %#v", report)
				}
				return report
			}
			if report := use(false); report.State != "ready" {
				t.Fatalf("%#v", report)
			}
			if report := use(true, "--background"); report.State != "ready" {
				t.Fatalf("%#v", report)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if tc.damage != "" {
				if err := cliFixtureWriteFile(path, []byte(tc.damage), 0600); err != nil {
					t.Fatal(err)
				}
			}
			before := use(false)
			if before.State != "pending" || !strings.Contains(before.Reason, root+": ") {
				t.Fatalf("installed copy did not report the hooks: %#v", before)
			}
			kept := use(true, "--background")
			if kept.State != "pending" || !strings.HasPrefix(kept.Reason, before.Reason) {
				t.Fatalf("temporary copy hid what the installed copy found: %#v", kept)
			}
			// What it finds itself is added, and goes away again.
			unit := filepath.Join(home, ".config/systemd/user/vecnet-launcher.service")
			if err := cliFixtureMkdirAll(filepath.Dir(unit), 0700); err != nil {
				t.Fatal(err)
			}
			if err := cliFixtureWriteFile(unit, []byte("[Service]\n"), 0600); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				report := use(true, "--background")
				if report.State != "pending" || !strings.HasPrefix(report.Reason, before.Reason) || strings.Count(report.Reason, "vecnet-launcher.service installation needs") != 1 {
					t.Fatalf("temporary copy's own finding is not added once: %#v", report)
				}
			}
			if err := os.Remove(unit); err != nil {
				t.Fatal(err)
			}
			if report := use(true, "--background"); report.State != "pending" || report.Reason != kept.Reason {
				t.Fatalf("temporary copy's own finding stayed: %#v", report)
			}
			// An explicit repair looks at every hook file, so its result stands.
			if err := cliFixtureWriteFile(path, []byte(localPolicyHooks), 0600); err != nil {
				t.Fatal(err)
			}
			if report := use(true); report.State != "ready" {
				t.Fatalf("explicit repair kept a failure that is gone: %#v", report)
			}
			if report := use(false); report.State != "ready" {
				t.Fatalf("%#v", report)
			}
			if report := use(true, "--background"); report.State != "ready" {
				t.Fatalf("temporary copy brought an old failure back: %#v", report)
			}
		})
	}
}

// Setup that the installed copy has to run is work left alone too.
func TestTemporaryCopyKeepsPendingSetup(t *testing.T) {
	for _, tc := range []struct {
		state, want string
		deferred    int
	}{
		{"pending", "pending", 0},
		// Not a failure, and nothing else is left alone.
		{localEnrollmentUnavailable, "ready", 1},
	} {
		t.Run(tc.state, func(t *testing.T) {
			a, root, _ := localRegistryFixture(t)
			if err := a.saveLocalEnrollment(localEnrollment{IntentID: "id", Config: filepath.Join(root, "config.toml"), Profile: "p", Directory: root, ThreadID: bindT1, CodexHome: root, State: tc.state, Reason: "waiting", UpdatedAt: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			if err := a.writeLocalState("repair-status.json", mustLocalJSON(localRepairReport{localSetupResult: localSetupResult{State: "pending", Reason: "p: waiting"}})); err != nil {
				t.Fatal(err)
			}
			localPolicyWorktree(t)
			if err := localPolicyBackground(t, a); err != nil {
				t.Fatal(err)
			}
			report := localPolicyReport(t, a)
			if report.State != tc.want || strings.HasPrefix(report.Reason, "p: waiting") != (tc.want == "pending") || len(report.Deferred) != tc.deferred {
				t.Fatalf("report on setup that waits for the installed copy: %#v", report)
			}
		})
	}
}

// A copy that stops at another build's runtime has looked at nothing else.
func TestKeptRuntimeKeepsPendingReport(t *testing.T) {
	a, root, home := localRegistryFixture(t)
	localPolicyRuntime(t, home, "0.2.9")
	last := localRepairReport{localSetupResult: localSetupResult{State: "pending", Reason: "p: waiting"}, Version: "0.2.8", Deferred: []localRepairDeferred{{Root: root, Reason: "missing"}}}
	if err := a.writeLocalState("repair-status.json", mustLocalJSON(last)); err != nil {
		t.Fatal(err)
	}
	if err := a.reportKeptRuntime(&localruntime.KeptError{Installed: localruntime.Result{Version: "0.2.9"}, Running: "0.2.9", Active: true}); err != nil {
		t.Fatal(err)
	}
	if report := localPolicyReport(t, a); report.State != "pending" || !strings.HasPrefix(report.Reason, "p: waiting") || !strings.Contains(report.Reason, "stays at 0.2.9") || len(report.Deferred) != 1 {
		t.Fatalf("%#v", report)
	}
}

// The report can be older than the removal of the build that hooks call.
func TestRepairStatusChecksHooks(t *testing.T) {
	a, root, _ := localRegistryFixture(t)
	copyDir, err := localRegistryCanonical(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	build := filepath.Join(copyDir, platform.Exe("vecnet"))
	if err := cliFixtureWriteFile(build, []byte("development build"), 0700); err != nil {
		t.Fatal(err)
	}
	command, err := json.Marshal(codexHookWord(build) + " hook --client codex --event user-prompt")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "hooks.json")
	if err := cliFixtureWriteFile(path, []byte(`{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":`+string(command)+`,"timeout":5}]}]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	localPolicyRegister(t, a, path, "dev+0123456789abcdef")
	var out bytes.Buffer
	a.stdout, a.json = &out, true
	status := func() localRepairReport {
		t.Helper()
		out.Reset()
		if err := a.cmdLocalRepair([]string{"--status"}); err != nil {
			t.Fatal(err)
		}
		var report localRepairReport
		if err := json.Unmarshal(out.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		return report
	}
	if report := status(); report.State != "not_run" || report.Reason != "" {
		t.Fatalf("%#v", report)
	}
	saved := mustLocalJSON(localRepairReport{localSetupResult: localSetupResult{State: "ready"}, Version: "dev+0123456789abcdef"})
	if err := a.writeLocalState("repair-status.json", saved); err != nil {
		t.Fatal(err)
	}
	if report := status(); report.State != "ready" || report.Reason != "" {
		t.Fatalf("working hooks reported: %#v", report)
	}
	if err := os.Remove(build); err != nil {
		t.Fatal(err)
	}
	broken := status()
	if broken.State != "pending" || !strings.Contains(broken.Reason, root+": managed hooks call "+build+", which is missing") {
		t.Fatalf("hooks of a deleted build reported as ready: %#v", broken)
	}
	if raw, err := a.readLocalState("repair-status.json"); err != nil || !bytes.Equal(raw, saved) {
		t.Fatalf("status changed the report: %s %v", raw, err)
	}
	// Repair may have reported the same already.
	if err := a.writeLocalState("repair-status.json", mustLocalJSON(broken)); err != nil {
		t.Fatal(err)
	}
	if report := status(); report.Reason != broken.Reason {
		t.Fatalf("named the hooks twice: %s", report.Reason)
	}
}

func TestLocalStartupFromWorktreeDoesNotScheduleForHooks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, root, _ := localRegistryFixture(t)
		localPolicyHook(t, a, root, "0.2.8")
		// Setup writes hooks too, so it waits for an installed copy.
		if err := a.saveLocalEnrollment(localEnrollment{IntentID: "id", Config: filepath.Join(root, "config.toml"), Profile: "p", Directory: root, ThreadID: bindT1, CodexHome: root, State: "pending", UpdatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		localPolicyVersion(t, "0.2.9")
		installed := localExecutable
		localPolicyWorktree(t)
		starts := 0
		a.localRepairStart = func(*exec.Cmd) error { starts++; return nil }
		a.localStartup([]string{"peers"})
		if starts != 0 {
			t.Fatal("scheduled a repair that must leave the hooks alone")
		}
		localExecutable = installed
		a.localStartup([]string{"peers"})
		if starts != 1 {
			t.Fatalf("installed copy started %d repairs, want 1", starts)
		}
	})
}

// Setup writes hooks, so a copy that will disappear must not run it for repair.
func TestRepairFromWorktreeLeavesSavedSetup(t *testing.T) {
	a, root, _ := localRegistryFixture(t)
	record := localEnrollment{IntentID: "id", Config: filepath.Join(root, "config.toml"), Profile: "p", Directory: root, ThreadID: bindT1, CodexHome: root, State: "pending", Reason: "waiting", UpdatedAt: time.Now().UTC()}
	if err := a.saveLocalEnrollment(record); err != nil {
		t.Fatal(err)
	}
	unavailable := record
	unavailable.Profile, unavailable.State = "q", localEnrollmentUnavailable
	if err := a.saveLocalEnrollment(unavailable); err != nil {
		t.Fatal(err)
	}
	before, err := a.localEnrollments()
	if err != nil {
		t.Fatal(err)
	}
	localPolicyWorktree(t)
	unchanged := func() {
		t.Helper()
		if after, err := a.localEnrollments(); err != nil || string(mustLocalJSON(after)) != string(mustLocalJSON(before)) {
			t.Fatalf("temporary copy ran saved setup: %#v %v", after, err)
		}
	}
	if err := localPolicyBackground(t, a); err != nil {
		t.Fatal(err)
	}
	unchanged()
	err = a.cmdLocalRepair(nil)
	unchanged()
	if err == nil || !strings.Contains(err.Error(), "p: saved setup was not run") || !strings.Contains(err.Error(), "run `vecnet repair` with the installed CLI") {
		t.Fatalf("explicit repair does not name the next step: %v", err)
	}
	if report := localPolicyReport(t, a); report.State != "pending" || len(report.Deferred) != 1 {
		t.Fatalf("%#v", report)
	}
}

func TestRepairChildSharesTemporaryDirectory(t *testing.T) {
	a, _, home := localRegistryFixture(t)
	a.getenv = func(k string) string { return map[string]string{"HOME": home, "TMPDIR": "/private/tmp"}[k] }
	localPolicyBudget(t)
	var env []string
	a.localRepairStart = func(cmd *exec.Cmd) error { env = cmd.Env; return nil }
	a.scheduleLocalRepair()
	if len(env) == 0 {
		t.Fatal("no repair started")
	}
	if !slices.Contains(env, "TMPDIR=/private/tmp") {
		t.Fatalf("child judges temporary executables by another directory: %v", env)
	}
}

// Repair must not say ready while registered hooks cannot run.
func TestRepairReportsHooksThatCallMissingExecutable(t *testing.T) {
	const missing = `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"/opt/gone/vecnet hook --client codex --event user-prompt","timeout":5}]}]}}`
	if runtime.GOOS == "windows" {
		t.Skip("hooks call a Unix path")
	}
	for _, tc := range []struct {
		name, installed string
		args            []string
		change          func(*testing.T, *app, string)
	}{
		{name: "runtime kept", installed: "0.2.8", args: []string{"--background"}, change: func(t *testing.T, a *app, home string) {
			localPolicyRuntime(t, home, "0.2.9")
			a.localRuntime = func(context.Context) error {
				return &localruntime.KeptError{Installed: localruntime.Result{Version: "0.2.9", BinarySHA256: hookDigest([]byte("installed"))}, Running: "0.2.9", Active: true}
			}
		}},
		{name: "hooks of another build", installed: "0.3.0", args: []string{"--background"}},
		{name: "worktree build", installed: "0.2.8", args: []string{"--background"}, change: func(t *testing.T, _ *app, _ string) { localPolicyWorktree(t) }},
		{name: "explicit from worktree build", installed: "0.2.8", change: func(t *testing.T, _ *app, _ string) { localPolicyWorktree(t) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, root, home := localRegistryFixture(t)
			path := filepath.Join(root, "hooks.json")
			if err := cliFixtureWriteFile(path, []byte(missing), 0600); err != nil {
				t.Fatal(err)
			}
			localPolicyRegister(t, a, path, tc.installed)
			localPolicyVersion(t, "0.2.9")
			localPolicyBudget(t)
			if tc.change != nil {
				tc.change(t, a, home)
			}
			_ = a.cmdLocalRepair(tc.args)
			report := localPolicyReport(t, a)
			if report.State != "pending" || strings.Count(report.Reason, root+": ") != 1 {
				t.Fatalf("report does not name the project with broken hooks once: %#v", report)
			}
			// The command it names works whatever copy this is.
			args := []string{"hook", "install", "--client", "codex", "--settings", path, "--write"}
			if !strings.Contains(report.Reason, "`vecnet "+strings.Join(args, " ")+"`") {
				t.Fatalf("report does not name a command that fixes the hooks: %s", report.Reason)
			}
			if err := a.cmdHookInstall(args[2:]); err != nil {
				t.Fatal(err)
			}
			if raw, err := os.ReadFile(path); err != nil || strings.Contains(string(raw), "/opt/gone/vecnet") {
				t.Fatalf("hooks still call the missing executable: %s %v", raw, err)
			}
		})
	}
}

func TestRepairDropsDeletedProjectWithoutArtifacts(t *testing.T) {
	a, _, home := localRegistryFixture(t)
	localPolicyObserve(t, a)
	gone := filepath.Join(filepath.Dir(home), "gone")
	if err := cliFixtureMkdir(gone, 0700); err != nil {
		t.Fatal(err)
	}
	a.localProjectRoot = gone
	localPolicyObserve(t, a)
	a.localProjectRoot = ""
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	if err := a.cmdLocalRepair(nil); err != nil {
		t.Fatalf("a deleted project with nothing installed failed the repair: %v", err)
	}
	if report := localPolicyReport(t, a); report.State != "ready" || len(report.Deferred) != 0 {
		t.Fatalf("%#v", report)
	}
	projects, err := a.localProjects()
	if err != nil || len(projects) != 1 || projects[0].Root == gone {
		t.Fatalf("deleted project was not dropped: %#v %v", projects, err)
	}
}

// Something can be installed while a repair is under way.
func TestDropLocalProjectsKeepsNewInstallation(t *testing.T) {
	a, root, _ := localRegistryFixture(t)
	localPolicyHook(t, a, root, "0.3.0")
	if err := a.dropLocalProjects([]string{root}); err != nil {
		t.Fatal(err)
	}
	if projects, err := a.localProjects(); err != nil || len(projects) != 1 {
		t.Fatalf("forgot a project with managed files: %#v %v", projects, err)
	}
}

// Only a directory that is certainly gone is dropped.
func TestRepairKeepsUnreadableProjectWithoutArtifacts(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs directory permissions that apply to this user")
	}
	a, _, home := localRegistryFixture(t)
	parent := filepath.Join(filepath.Dir(home), "parent")
	root := filepath.Join(parent, "project")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	a.localProjectRoot = root
	localPolicyObserve(t, a)
	a.localProjectRoot = ""
	if err := os.Chmod(parent, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0700) })
	if err := a.cmdLocalRepair(nil); err != nil {
		t.Fatalf("an unreadable project with nothing installed failed the repair: %v", err)
	}
	if projects, err := a.localProjects(); err != nil || len(projects) != 1 {
		t.Fatalf("unreadable project was dropped: %#v %v", projects, err)
	}
}

func TestRepairListsMissingProjectWithoutFailing(t *testing.T) {
	a, root, home := localRegistryFixture(t)
	missing := filepath.Join(filepath.Dir(home), "missing")
	if err := cliFixtureMkdir(missing, 0700); err != nil {
		t.Fatal(err)
	}
	a.localProjectRoot = missing
	path := localPolicyHook(t, a, missing, localSoftwareVersion())
	a.localProjectRoot = ""
	for _, name := range []string{path, missing} {
		if err := os.Remove(name); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	a.stdout, a.json = &out, true
	if err := a.cmdLocalRepair(nil); err != nil {
		t.Fatalf("a missing project failed the repair: %v", err)
	}
	report := localPolicyReport(t, a)
	if report.State != "ready" || len(report.Deferred) != 1 || report.Deferred[0].Root != missing || !strings.Contains(out.String(), "deferred") {
		t.Fatalf("missing project not listed separately: %#v %s", report, out.String())
	}
	projects, err := a.localProjects()
	if err != nil || len(projects) != 1 || projects[0].Status != "deferred" {
		t.Fatalf("missing project not kept for its return: %#v %v", projects, err)
	}
	// A failure in a project that exists still fails the repair.
	localPolicyObserve(t, a)
	localPolicyHook(t, a, root, localSoftwareVersion())
	if err := os.Remove(filepath.Join(root, "hooks.json")); err != nil {
		t.Fatal(err)
	}
	if err := a.cmdLocalRepair(nil); err == nil || strings.Contains(err.Error(), missing) {
		t.Fatalf("failure in an existing project: %v", err)
	}
}

func TestLocalStartupLeavesLastingFailuresToPeriodicCheck(t *testing.T) {
	for _, tc := range []struct {
		name, installed, state string
		change                 func(*localRepairReport)
		starts                 int
	}{
		{"failed a minute ago", "0.2.9", "pending", func(*localRepairReport) {}, 0},
		{"failed to update a minute ago", "0.2.8", "pending", func(*localRepairReport) {}, 0},
		{"failed eleven minutes ago", "0.2.9", "pending", func(r *localRepairReport) { r.AttemptedAt = r.AttemptedAt.Add(-10 * time.Minute) }, 1},
		{"failed for an older release", "0.2.9", "pending", func(r *localRepairReport) { r.Version = "0.2.8" }, 1},
		{"ready a minute ago", "0.2.9", "ready", func(*localRepairReport) {}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, root, _ := localRegistryFixture(t)
				localPolicyVersion(t, "0.2.9")
				localPolicyHook(t, a, root, tc.installed)
				if err := a.updateLocalProject(root, func(p *localProject) error {
					p.Status = "deferred"
					p.Artifacts[0].InstalledAt = time.Now().Add(-time.Hour)
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				report := localRepairReport{localSetupResult: localSetupResult{State: tc.state}, Version: "0.2.9", BinarySHA256: localBinarySHA256(), AttemptedAt: time.Now().Add(-time.Minute)}
				tc.change(&report)
				if err := a.writeLocalState("repair-status.json", mustLocalJSON(report)); err != nil {
					t.Fatal(err)
				}
				starts := 0
				a.localRepairStart = func(*exec.Cmd) error { starts++; return nil }
				a.localStartup([]string{"peers"})
				if starts != tc.starts {
					t.Fatalf("started %d repairs, want %d", starts, tc.starts)
				}
			})
		})
	}
}

// Windows can stamp an adoption and an earlier repair with the same time.
func TestLocalStartupRepairsHooksAdoptedAtTheTimeOfTheLastAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, root, _ := localRegistryFixture(t)
		localPolicyVersion(t, "0.2.9")
		localPolicyHook(t, a, root, "legacy")
		report := localRepairReport{localSetupResult: localSetupResult{State: "ready"}, Version: "0.2.9", BinarySHA256: localBinarySHA256(), AttemptedAt: time.Now()}
		if err := a.writeLocalState("repair-status.json", mustLocalJSON(report)); err != nil {
			t.Fatal(err)
		}
		starts := 0
		a.localRepairStart = func(*exec.Cmd) error { starts++; return nil }
		a.localStartup([]string{"peers"})
		if starts != 1 {
			t.Fatalf("started %d repairs, want 1", starts)
		}
	})
}

// The newest installation by an older release counts, wherever it is listed: an
// attempt covers only what was installed before it.
func TestLocalStartupRepairsTheNewestOlderInstallation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ages   [2]time.Duration
		starts int
	}{
		{"both before the last attempt", [2]time.Duration{time.Hour, 2 * time.Minute}, 0},
		{"the second after it", [2]time.Duration{time.Hour, 30 * time.Second}, 1},
		{"the first after it", [2]time.Duration{30 * time.Second, time.Hour}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, root, _ := localRegistryFixture(t)
				localPolicyVersion(t, "0.2.9")
				localPolicyHook(t, a, root, "0.2.8")
				other := filepath.Join(root, "other-hooks.json")
				if err := cliFixtureWriteFile(other, []byte(localPolicyHooks), 0600); err != nil {
					t.Fatal(err)
				}
				localPolicyRegister(t, a, other, "0.2.8")
				if err := a.updateLocalProject(root, func(p *localProject) error {
					if len(p.Artifacts) != 2 {
						t.Errorf("%d installations, want 2", len(p.Artifacts))
						return nil
					}
					for i, age := range tc.ages {
						p.Artifacts[i].InstalledAt = time.Now().Add(-age)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				report := localRepairReport{localSetupResult: localSetupResult{State: "pending"}, Version: "0.2.9", BinarySHA256: localBinarySHA256(), AttemptedAt: time.Now().Add(-time.Minute)}
				if err := a.writeLocalState("repair-status.json", mustLocalJSON(report)); err != nil {
					t.Fatal(err)
				}
				starts := 0
				a.localRepairStart = func(*exec.Cmd) error { starts++; return nil }
				a.localStartup([]string{"peers"})
				if starts != tc.starts {
					t.Fatalf("started %d repairs, want %d", starts, tc.starts)
				}
			})
		})
	}
}

func TestEnrollmentForMissingDirectoryWaitsForExplicitRepair(t *testing.T) {
	localSetupPlainDirectoryGit(t)
	f := newBindFixture(t)
	if err := cliFixtureChmod(f.env["HOME"], 0700); err != nil {
		t.Fatal(err)
	}
	f.now = time.Now().UTC()
	base, err := canonicalCodexPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project, elsewhere := filepath.Join(base, "project"), filepath.Join(base, "elsewhere")
	for _, dir := range []string{project, elsewhere} {
		if err := cliFixtureMkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	cliFixtureChdir(t, project)
	f.env["CODEX_THREAD_ID"] = bindT1
	f.bind("p", bindT1)
	writeSetupStatus(t, f)
	runs := 0
	a := &app{ctx: context.Background(), stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}, getenv: func(k string) string { return f.env[k] }, localLauncherTasks: func(context.Context) ([]string, error) { return nil, nil }, localRuntime: func(context.Context) error { runs++; return nil }}
	intent := prepareEnrollmentFixture(t, a, "p")
	commitEnrollmentFixture(t, a, intent, "peer_A")
	if err := os.Chdir(elsewhere); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(project); err != nil {
		t.Fatal(err)
	}
	state := func() string {
		t.Helper()
		records, err := a.localEnrollments()
		if err != nil || len(records) != 1 {
			t.Fatalf("saved setup lost: %#v %v", records, err)
		}
		return records[0].State
	}
	if err := localPolicyBackground(t, a); err != nil {
		t.Fatalf("setup for a missing directory failed the repair: %v", err)
	}
	if got := state(); got != "unavailable" || localEnrollmentRetryable(got) {
		t.Fatalf("state=%q", got)
	}
	if report := localPolicyReport(t, a); report.State != "ready" || len(report.Deferred) != 1 || report.Deferred[0].Root != project {
		t.Fatalf("missing setup directory not listed: %#v", report)
	}
	// The directory may return, for example on a disk that was not mounted.
	if err := cliFixtureMkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	if err := localPolicyBackground(t, a); err != nil {
		t.Fatal(err)
	}
	if got := state(); got != "unavailable" || runs != 0 {
		t.Fatalf("unattended repair retried: state=%q runs=%d", got, runs)
	}
	if err := a.cmdLocalRepair(nil); err != nil {
		t.Fatal(err)
	}
	if got := state(); got != "ready" {
		t.Fatalf("explicit repair did not resume setup: %q", got)
	}
}

// A copy that will disappear writes hooks that call vecnet from PATH. npx puts
// its own cache there, which is gone when the hooks run.
func TestEnrollmentSaysWhenHooksCannotFindVecnet(t *testing.T) {
	localSetupPlainDirectoryGit(t)
	for _, tc := range []struct {
		name string
		dirs []string
		warn bool
	}{
		{"nowhere", []string{"empty"}, true},
		{"only in the npx cache", []string{"_npx/0123/node_modules/.bin", "empty"}, true},
		{"installed too", []string{"_npx/0123/node_modules/.bin", "installed"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBindFixture(t)
			if err := cliFixtureChmod(f.env["HOME"], 0700); err != nil {
				t.Fatal(err)
			}
			f.now = time.Now().UTC()
			project := t.TempDir()
			t.Chdir(project)
			tools := t.TempDir()
			var search []string
			for _, dir := range tc.dirs {
				dir = filepath.Join(tools, filepath.FromSlash(dir))
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if filepath.Base(dir) != "empty" {
					if err := cliFixtureWriteFile(filepath.Join(dir, platform.Exe("vecnet")), []byte("vecnet"), 0700); err != nil {
						t.Fatal(err)
					}
				}
				search = append(search, dir)
			}
			f.env["PATH"] = strings.Join(search, string(os.PathListSeparator))
			f.env["CODEX_THREAD_ID"] = bindT1
			f.bind("p", bindT1)
			writeSetupStatus(t, f)
			previous := localExecutable
			localExecutable = func() (string, error) {
				return filepath.Join(tools, "_npx", "0123", "node_modules", "vecnet", "native", platform.Exe("vecnet")), nil
			}
			t.Cleanup(func() { localExecutable = previous })
			var errs bytes.Buffer
			a := &app{ctx: context.Background(), stdout: &bytes.Buffer{}, stderr: &errs, getenv: func(k string) string { return f.env[k] }, localRuntime: func(context.Context) error { return nil }}
			intent := prepareEnrollmentFixture(t, a, "p")
			commitEnrollmentFixture(t, a, intent, "peer_A")
			got := a.reconcileLocalEnrollment(*intent)
			if got.State != "ready" {
				t.Fatalf("%#v", got)
			}
			if raw, err := os.ReadFile(filepath.Join(project, ".codex/hooks.json")); err != nil || !strings.Contains(string(raw), `"vecnet hook --client codex`) {
				t.Fatalf("hooks do not call vecnet from PATH: %s %v", raw, err)
			}
			const want = "npm install -g vecnet"
			if strings.Contains(got.Reason, want) != tc.warn || strings.Count(errs.String(), want) != map[bool]int{true: 1}[tc.warn] {
				t.Fatalf("reason=%q stderr=%q, want a warning: %t", got.Reason, errs.String(), tc.warn)
			}
		})
	}
}

// Hooks written by a build in a worktree stop working when it is deleted, and the
// installed CLI does not move them by itself.
func TestEnrollmentSaysWhenHooksCallWorktreeBuild(t *testing.T) {
	localSetupPlainDirectoryGit(t)
	const inWorktree, notOnPath = "hooks call this executable, which is in a worktree", "npm install -g vecnet"
	for _, tc := range []struct {
		name     string
		worktree bool
		hooks    string // there before
		warning  string
	}{
		{name: "worktree", worktree: true, warning: inWorktree},
		{name: "worktree beside hooks of a working copy", worktree: true, hooks: localPolicyCopyHooks(t)},
		{name: "worktree beside hooks that need PATH", worktree: true, hooks: localPolicyHooks, warning: notOnPath},
		{name: "installed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBindFixture(t)
			if err := cliFixtureChmod(f.env["HOME"], 0700); err != nil {
				t.Fatal(err)
			}
			f.now = time.Now().UTC()
			project := t.TempDir()
			t.Chdir(project)
			f.env["CODEX_THREAD_ID"] = bindT1
			f.bind("p", bindT1)
			writeSetupStatus(t, f)
			path := filepath.Join(project, ".codex", "hooks.json")
			if tc.hooks != "" {
				if err := cliFixtureMkdir(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := cliFixtureWriteFile(path, []byte(tc.hooks), 0600); err != nil {
					t.Fatal(err)
				}
			}
			exe := localPolicyExecutable(t, "opt", "installed")
			if tc.worktree {
				exe = localPolicyWorktree(t)
			}
			var errs bytes.Buffer
			a := &app{ctx: context.Background(), stdout: &bytes.Buffer{}, stderr: &errs, getenv: func(k string) string { return f.env[k] }, localRuntime: func(context.Context) error { return nil }}
			intent := prepareEnrollmentFixture(t, a, "p")
			commitEnrollmentFixture(t, a, intent, "peer_A")
			got := a.reconcileLocalEnrollment(*intent)
			if got.State != "ready" {
				t.Fatalf("%#v", got)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			owners := codexHookOwners(raw, exe)
			if len(owners) == 0 || (owners[0].binary == exe) != (tc.hooks == "") {
				t.Fatalf("hooks call %#v", owners)
			}
			for _, warning := range []string{inWorktree, notOnPath} {
				want := 0
				if warning == tc.warning {
					want = 1
				}
				if strings.Count(got.Reason, warning) != want || strings.Count(errs.String(), warning) != want {
					t.Fatalf("reason=%q stderr=%q, want %q %d times", got.Reason, errs.String(), warning, want)
				}
			}
		})
	}
}

// Enrollment installs hooks as a side effect, so it follows the same rule.
func TestEnrollmentKeepsHooksOfAnotherBuild(t *testing.T) {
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
	newer := filepath.Join(t.TempDir(), "vecnet")
	if err := cliFixtureWriteFile(newer, []byte("newer copy"), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(project, ".codex/hooks.json")
	if err := cliFixtureMkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := a.installCodexHooks(path, newer, opts{vals: map[string][]string{"write": {}}}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	localPolicyRegister(t, a, path, "0.3.0")
	enroll := func() []byte {
		t.Helper()
		intent := prepareEnrollmentFixture(t, a, "p")
		commitEnrollmentFixture(t, a, intent, "peer_A")
		if got := a.reconcileLocalEnrollment(*intent); got.State != "ready" {
			t.Fatalf("%#v", got)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	if raw := enroll(); !bytes.Equal(raw, before) {
		t.Fatalf("enrollment replaced hooks of a newer build: %s", raw)
	}
	t.Run("worktree build", func(t *testing.T) {
		localPolicyRegister(t, a, path, localSoftwareVersion())
		localPolicyWorktree(t)
		if raw := enroll(); !bytes.Equal(raw, before) {
			t.Fatalf("enrollment pointed working hooks at a build that will disappear: %s", raw)
		}
	})
	if err := os.Remove(newer); err != nil {
		t.Fatal(err)
	}
	if raw := enroll(); bytes.Equal(raw, before) {
		t.Fatal("enrollment kept hooks that call a deleted copy")
	}
}

// Enrollment through an older copy follows the records, so they must name the
// release that wrote the hooks although the project could not finish.
func TestEnrollmentKeepsHooksOfUnfinishedProject(t *testing.T) {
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
	a := &app{ctx: context.Background(), stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}, getenv: func(k string) string { return f.env[k] }, localLauncherTasks: func(context.Context) ([]string, error) { return nil, nil }, localRuntime: func(context.Context) error { return nil }}
	dir := filepath.Join(project, ".codex")
	if err := cliFixtureMkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := localPolicyHook(t, a, dir, "0.2.8")
	if err := os.Remove(localPolicyHook(t, a, project, "0.2.8")); err != nil {
		t.Fatal(err)
	}
	localPolicyVersion(t, "0.3.0")
	if err := localPolicyBackground(t, a); err == nil {
		t.Fatal("the project with a missing hook file was finished")
	}
	before, err := os.ReadFile(path)
	if err != nil || string(before) == localPolicyHooks {
		t.Fatalf("release did not take over the hooks: %s %v", before, err)
	}
	localPolicyVersion(t, "0.2.9")
	localPolicyExecutable(t, "opt", "old")
	intent := prepareEnrollmentFixture(t, a, "p")
	commitEnrollmentFixture(t, a, intent, "peer_A")
	if got := a.reconcileLocalEnrollment(*intent); got.State != "ready" {
		t.Fatalf("%#v", got)
	}
	if raw, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, before) {
		t.Fatalf("enrollment through 0.2.9 replaced hooks that 0.3.0 wrote: %s %v", raw, err)
	}
}

func TestBackgroundRepairLeavesLauncherOfAnotherBuild(t *testing.T) {
	for _, tc := range []struct {
		name, running string
		sameVersion   bool
	}{{name: "older release", running: "0.0.1"}, {name: "same version with other bytes", sameVersion: true}} {
		t.Run(tc.name, func(t *testing.T) {
			_, a, root, art, state := launcherRepairFixture(t, true)
			raw := launcherTestRead(t, art.Path)
			var meta launcherManaged
			if err := json.Unmarshal(raw, &meta); err != nil {
				t.Fatal(err)
			}
			if tc.sameVersion {
				meta.BinarySHA256 = strings.Repeat("a", 64)
			} else {
				meta.Version = "0.2.9"
			}
			raw = launcherManagedJSON(meta)
			if err := os.WriteFile(art.Path, raw, 0600); err != nil {
				t.Fatal(err)
			}
			if err := a.registerLocalArtifactForProject(root, art.Path, "launcher-profile", meta.Version, time.Now()); err != nil {
				t.Fatal(err)
			}
			if !tc.sameVersion {
				localPolicyVersion(t, tc.running)
			}
			a.localLauncherTasks = nil
			if err := localPolicyBackground(t, a); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(launcherTestRead(t, art.Path), raw) {
				t.Fatal("automatic repair replaced the launcher of another build")
			}
			if commands := launcherTestRead(t, filepath.Join(state, "commands")); len(commands) != 0 {
				t.Fatalf("automatic repair touched the launcher service: %s", commands)
			}
			if report := localPolicyReport(t, a); report.State != "ready" || !strings.Contains(report.Reason, "launcher "+art.Path) || !strings.Contains(report.Reason, "`vecnet repair`") {
				t.Fatalf("report does not say that the launcher was left alone: %#v", report)
			}
		})
	}
}
