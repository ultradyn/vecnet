package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

const hookBackupUserFile = `{"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"notify --token FAKE-TOKEN","timeout":5}]}]}}`

// hookBackups returns the backups below home, the oldest first.
func hookBackups(t *testing.T, home string) []string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(home, ".local", "state", "vecnet", "projects", "hook-backup-*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

func hookBackupPreimage(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var backup codexHookBackup
	if err := json.Unmarshal(raw, &backup); err != nil {
		t.Fatal(err)
	}
	return string(backup.Before)
}

// A backup holds the user's hooks file, which can contain a secret, and the
// project is a directory whose files get committed.
func TestCodexHookBackupStaysOutOfTheProject(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	if err := cliFixtureWriteFile(path, []byte(hookBackupUserFile), 0600); err != nil {
		t.Fatal(err)
	}
	_, errs, err := migrationRun(t, "--settings", path, "--write")
	if err != nil {
		t.Fatal(err)
	}
	if beside, _ := filepath.Glob(path + ".vecnet-backup-*"); len(beside) != 0 {
		t.Errorf("backup beside the hooks file: %v", beside)
	}
	backups := hookBackups(t, migrationHome(path))
	if len(backups) != 1 || hookBackupPreimage(t, backups[0]) != hookBackupUserFile || !strings.Contains(errs, filepath.Base(backups[0])) {
		t.Fatalf("backups=%v\n%s", backups, errs)
	}
	cliFixtureRequireMode(t, backups[0], 0600)
	cliFixtureRequireMode(t, filepath.Dir(backups[0]), 0700)
}

// The hooks can flip between two executables for a long time. The user's own file
// is in the oldest backup.
func TestCodexHookBackupsKeepTheFirstAndTheNewestFour(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	if err := cliFixtureWriteFile(path, []byte(hookBackupUserFile), 0600); err != nil {
		t.Fatal(err)
	}
	var before []string
	for i := range 9 {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		before = append(before, string(raw))
		if _, _, err := migrationRun(t, "--settings", path, "--write", "--bin", fmt.Sprintf("/opt/%d/vecnet", i)); err != nil {
			t.Fatal(err)
		}
	}
	backups := hookBackups(t, migrationHome(path))
	want := append([]string{before[0]}, before[len(before)-4:]...)
	if len(backups) != len(want) {
		t.Fatalf("%d backups, want %d: %v", len(backups), len(want), backups)
	}
	for i, backup := range backups {
		if got := hookBackupPreimage(t, backup); got != want[i] {
			t.Errorf("backup %d holds %s, want %s", i, got, want[i])
		}
	}
	if _, _, err := migrationRun(t, "--settings", path, "--rollback", backups[len(backups)-1], "--write"); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != before[len(before)-1] {
		t.Fatalf("rollback restored %s: %v", raw, err)
	}
}

func TestOnlyOwnedCodexHooks(t *testing.T) {
	shared, _, err := mergeCodexHooks(nil, "/opt/my tools/vecnet")
	if err != nil {
		t.Fatal(err)
	}
	// An installation leaves the handlers of a vecnet with another name in the file.
	var names []byte
	for _, bin := range []string{"/opt/1/vn-nightly", "/opt/my tools/vn-beta", "/opt/2/vecnet"} {
		if names, _, err = mergeCodexHooks(names, bin); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(string(names), " --event session-start"); n != 3 {
		t.Fatalf("%d handlers for one event, want 3: %s", n, names)
	}
	for _, tc := range []struct {
		raw   string
		want  bool
		worth int
	}{
		{string(shared), true, 0},
		{strings.ReplaceAll(string(shared), " hook --client codex --event ", " hook --profile p --event "), true, 0},
		{strings.ReplaceAll(string(shared), "/vecnet", "/renamed"), false, 1},
		{string(names), false, 1},
		{strings.Replace(string(names), "{", `{"mine":1,`, 1), false, 2},
		{strings.Replace(string(names), `"timeout": 5`, `"timeout": 9`, 1), false, 2},
		{strings.Replace(strings.ReplaceAll(string(shared), "/vecnet", "/renamed"), " --event ", " --other ", 1), false, 2},
		{strings.Replace(string(shared), `"timeout": 5`, `"timeout": 9`, 1), false, 2},
		{strings.Replace(string(shared), "{", `{"mine":1,`, 1), false, 2},
		{strings.Replace(string(shared), `"hooks": {`, `"hooks": {"Stop":[{"hooks":[]}],`, 1), false, 2},
		{hookBackupUserFile, false, 2},
		{`{"hooks":{"Stop":[{"hooks":[]}]}}`, false, 2},
		{`{"hooks":{"Stop":[],"PreToolUse":[{"hooks":[]}]}}`, false, 2},
		{`{"mine":1,"hooks":{}}`, false, 2},
		{`{"hooks":{"Stop":{}}}`, false, 2},
		{`{"hooks":[]}`, false, 2},
		{`{"mine":1}`, false, 2},
		{"[]", false, 2},
		{"not JSON", false, 2},
		{`{"hooks":{"Stop":[]}}`, false, 1},
		{`{"hooks":{}}`, false, 1},
		{"{}", false, 1},
		{" \n", false, 1},
		{"", false, 1},
	} {
		if got := onlyOwnedCodexHooks([]byte(tc.raw), false); got != tc.want {
			t.Errorf("onlyOwnedCodexHooks = %v, want %v: %s", got, tc.want, tc.raw)
		}
		if got := codexHookWorth([]byte(tc.raw)); got != tc.worth {
			t.Errorf("codexHookWorth = %v, want %v: %s", got, tc.worth, tc.raw)
		}
	}
}

// The first backup made here can be of a file that vecnet had written alone.
// The one worth keeping is then the first with something of the user's.
func TestCodexHookFirstBackupIsTheFirstWithForeignContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	if err := cliFixtureWriteFile(path, []byte(hookRollbackLegacy), 0600); err != nil {
		t.Fatal(err)
	}
	for i := range 9 {
		if i == 2 {
			if err := os.WriteFile(path, []byte(hookBackupUserFile), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, err := migrationRun(t, "--settings", path, "--write", "--bin", fmt.Sprintf("/opt/%d/vecnet", i)); err != nil {
			t.Fatal(err)
		}
	}
	backups := hookBackups(t, migrationHome(path))
	if len(backups) != 5 || hookBackupPreimage(t, backups[0]) != hookBackupUserFile {
		t.Fatalf("backups=%v", backups)
	}
}

// Handlers of a vecnet with another name are not the user's. A file with nothing
// else must not keep the place of one that the user writes later, nor of the start.
func TestCodexHookBackupsOfARenamedExecutableGiveWay(t *testing.T) {
	added := `"PreToolUse": [{"hooks": [{"type": "command", "command": "notify --token FAKE", "timeout": 5}]}],`
	for _, names := range [][]string{{"vn-nightly"}, {"vn-nightly", "vn-beta"}} {
		for _, start := range []string{"", "{}", hookRollbackLegacy} {
			for _, own := range []string{"", "a file", "a hook"} {
				path := hookBackupChain(t, start)
				for _, name := range names {
					if _, _, err := migrationRun(t, "--settings", path, "--write", "--bin", "/opt/1/"+name); err != nil {
						t.Fatal(err)
					}
				}
				hookBackupInstalls(t, path, 2)
				want := start
				if own != "" {
					raw, err := os.ReadFile(path)
					if err != nil {
						t.Fatal(err)
					}
					if want = hookBackupUserFile; own == "a hook" {
						want = strings.Replace(string(raw), `"hooks": {`, `"hooks": {`+added, 1)
					}
					if err := os.WriteFile(path, []byte(want), 0600); err != nil {
						t.Fatal(err)
					}
				}
				hookBackupInstalls(t, path, 3, 4, 3, 4, 3, 4)
				backups := hookBackups(t, migrationHome(path))
				if len(backups) != 5 {
					t.Errorf("%v, start %q, own %q: %d backups", names, start, own, len(backups))
				}
				if own == "" && start == hookRollbackLegacy {
					continue // The start has only vecnet's handlers in it, too.
				}
				if got := hookBackupPreimage(t, backups[0]); got != want {
					t.Errorf("%v, start %q, own %q: the first backup holds %s", names, start, own, got)
				}
				if own == "" {
					hookBackupRollBack(t, path, hookBackupsNewestFirst(t, path)...)
					hookBackupRequire(t, path, start)
				}
			}
		}
	}
}

// While every backup has only vecnet's handlers in it, none of them is protected.
func TestCodexHookBackupsOfVecnetsHandlersKeepFour(t *testing.T) {
	path := hookBackupChain(t, hookRollbackLegacy, 1, 2, 3, 4, 5, 6, 7)
	if n := len(hookBackups(t, migrationHome(path))); n != 4 {
		t.Errorf("%d backups are kept", n)
	}
}

// Somebody saves the file between the preparation and the rename.
func TestCodexHooksKeepASaveBeforeTheRename(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		path := hookBackupChain(t, hookBackupUserFile, 1)
		args := []string{"--settings", path, "--write", "--bin", "/opt/2/vecnet"}
		if rollback {
			args = []string{"--settings", path, "--write", "--rollback", hookBackups(t, migrationHome(path))[0]}
		}
		backups := len(hookBackups(t, migrationHome(path)))
		hookBeforeReplace = func() {
			if err := os.WriteFile(path, []byte(`{"saved":1}`), 0600); err != nil {
				t.Error(err)
			}
		}
		_, _, err := migrationRun(t, args...)
		hookBeforeReplace = nil
		if err == nil || !strings.Contains(err.Error(), "settings drift") {
			t.Errorf("rollback %v: %v", rollback, err)
		}
		hookBackupRequire(t, path, `{"saved":1}`)
		if n := len(hookBackups(t, migrationHome(path))); n != backups {
			t.Errorf("rollback %v: %d backups, had %d", rollback, n, backups)
		}
	}
}

func TestCodexHookInstallRefusesToWriteWithoutHome(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	if err := cliFixtureWriteFile(path, []byte(hookBackupUserFile), 0600); err != nil {
		t.Fatal(err)
	}
	var out, errs bytes.Buffer
	a := &app{ctx: t.Context(), stdout: &out, stderr: &errs, getenv: func(string) string { return "" }}
	err := a.cmdHookInstall([]string{"--client", "codex", "--bin", "vecnet", "--settings", path, "--write"})
	if err == nil || !strings.Contains(err.Error(), "HOME") {
		t.Fatalf("install without a home directory: %v", err)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(entries) != 1 {
		t.Fatalf("refused install left %v %v", entries, err)
	}
	if raw, _ := os.ReadFile(path); string(raw) != hookBackupUserFile {
		t.Fatalf("refused install wrote %s", raw)
	}
	if err := a.cmdHookInstall([]string{"--client", "codex", "--bin", "vecnet", "--settings", path}); err != nil {
		t.Fatalf("a preview needs no home directory: %v", err)
	}
}

func TestCodexHookInstallMentionsBackupsBesideTheTarget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	var old []string
	for _, id := range []string{"a", "b"} {
		old = append(old, path+".vecnet-backup-"+id)
		if err := cliFixtureWriteFile(old[len(old)-1], []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	_, errs, err := migrationRun(t, "--settings", path, "--write")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"2 backup(s)", "copy of the hooks file", ".vecnet-backup-*", ".codex/hooks.json*"} {
		if !strings.Contains(errs, want) {
			t.Errorf("missing %q in:\n%s", want, errs)
		}
	}
	for _, p := range old {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("old backup is gone: %v", err)
		}
	}
}

// Without its backup a hooks file is not replaced. The reason names what to change.
func TestCodexHookInstallNeedsItsBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	if err := cliFixtureWriteFile(path, []byte(hookBackupUserFile), 0600); err != nil {
		t.Fatal(err)
	}
	projects := filepath.Join(migrationHome(path), ".local", "state", "vecnet", "projects")
	if err := cliFixtureMkdirAll(projects, 0700); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureChmod(projects, 0755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := migrationRun(t, "--settings", path, "--write"); err == nil || !strings.Contains(err.Error(), "was not changed") || !strings.Contains(err.Error(), "private state") && !strings.Contains(err.Error(), "chmod 700 ") {
		t.Fatalf("install without a private directory: %v", err)
	}
	if raw, _ := os.ReadFile(path); string(raw) != hookBackupUserFile {
		t.Fatalf("refused install wrote %s", raw)
	}
}

// vecnet up to 0.2.8 knows only the lock beside the target.
func TestCodexHookInstallWaitsForBothLocks(t *testing.T) {
	for _, beside := range []bool{true, false} {
		t.Run(map[bool]string{true: "beside the target", false: "in the state directory"}[beside], func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hooks.json")
			if _, _, err := migrationRun(t, "--settings", path, "--write"); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			lock := path + ".vecnet.lock"
			if !beside {
				locks, err := filepath.Glob(filepath.Join(migrationHome(path), ".local", "state", "vecnet", "projects", "hook-target-*.lock"))
				if err != nil || len(locks) != 1 {
					t.Fatalf("locks: %v %v", locks, err)
				}
				lock = locks[0]
			}
			unlock, err := lockPath(t.Context(), lock)
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			var out, errs bytes.Buffer
			a := &app{ctx: ctx, stdout: &out, stderr: &errs, getenv: func(k string) string {
				return map[string]string{"HOME": migrationHome(path)}[k]
			}}
			if err := a.cmdHookInstall([]string{"--client", "codex", "--bin", "/opt/other/vecnet", "--settings", path, "--write"}); !errors.Is(err, errStateBusy) {
				t.Fatalf("install under a held lock: %v", err)
			}
			if raw, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, before) {
				t.Fatalf("install did not wait: %s %v", raw, err)
			}
		})
	}
}

// hookBackupChain writes before to a new hooks file, unless it is empty, and
// installs from each of the numbered paths in turn.
func hookBackupChain(t *testing.T, before string, binaries ...int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hooks.json")
	if before != "" {
		if err := cliFixtureWriteFile(path, []byte(before), 0600); err != nil {
			t.Fatal(err)
		}
	}
	hookBackupInstalls(t, path, binaries...)
	return path
}

func hookBackupInstalls(t *testing.T, path string, binaries ...int) {
	t.Helper()
	for _, binary := range binaries {
		if _, _, err := migrationRun(t, "--settings", path, "--write", "--bin", fmt.Sprintf("/opt/%d/vecnet", binary)); err != nil {
			t.Fatal(err)
		}
	}
}

// hookBackupRollBack tries the backups in turn and returns those that were refused.
func hookBackupRollBack(t *testing.T, path string, backups ...string) (refused []string) {
	t.Helper()
	for _, backup := range backups {
		_, _, err := migrationRun(t, "--settings", path, "--rollback", backup, "--write")
		if err != nil && !strings.Contains(err.Error(), "settings drift") {
			t.Fatal(err)
		}
		if err != nil {
			refused = append(refused, filepath.Base(backup))
		}
	}
	return refused
}

func hookBackupsNewestFirst(t *testing.T, path string) []string {
	t.Helper()
	backups := hookBackups(t, migrationHome(path))
	slices.Reverse(backups)
	return backups
}

func hookBackupRequire(t *testing.T, path, want string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if want == "" && !errors.Is(err, os.ErrNotExist) || want != "" && string(raw) != want {
		t.Errorf("the hooks file holds %q (%v), want %q", raw, err, want)
	}
}

// The first backup is kept to be restored, also when the backups between it and
// the newest four are gone.
func TestCodexHookRollbackReachesTheFirstBackup(t *testing.T) {
	flips := []int{1, 2, 1, 2, 1, 2, 1, 2, 1, 2}
	paths := []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	for _, tc := range []struct {
		name, before string
		installs     []int
		direct       bool
	}{
		{"ten flips, directly", hookBackupUserFile, flips, true},
		{"ten flips, step by step", hookBackupUserFile, flips, false},
		{"six paths, step by step", hookBackupUserFile, paths[:6], false},
		{"ten paths, step by step", hookBackupUserFile, paths, false},
		{"ten paths, no file before", "", paths, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := hookBackupChain(t, tc.before, tc.installs...)
			backups := hookBackupsNewestFirst(t, path)
			if len(backups) != 5 {
				t.Fatalf("backups: %v", backups)
			}
			if tc.direct {
				backups = backups[4:]
			}
			if refused := hookBackupRollBack(t, path, backups...); len(refused) != 0 {
				t.Errorf("refused: %v", refused)
			}
			hookBackupRequire(t, path, tc.before)
		})
	}
}

// After a step back the newest four can lead to the first backup without those
// that were deleted.
func TestCodexHookRollbackReachesTheFirstBackupAfterAStepBack(t *testing.T) {
	path := hookBackupChain(t, hookBackupUserFile, 1, 2)
	if refused := hookBackupRollBack(t, path, hookBackupsNewestFirst(t, path)[0]); len(refused) != 0 {
		t.Fatalf("refused: %v", refused)
	}
	hookBackupInstalls(t, path, 3, 4, 5, 6)
	if refused := hookBackupRollBack(t, path, hookBackupsNewestFirst(t, path)...); len(refused) != 0 {
		t.Errorf("refused: %v", refused)
	}
	hookBackupRequire(t, path, hookBackupUserFile)
}

// hookBackupRolledBack installs once over before, nil for no file, and rolls that back.
func hookBackupRolledBack(t *testing.T, before []byte, mode os.FileMode) string {
	t.Helper()
	path := hookBackupChain(t, "")
	if before != nil {
		if err := cliFixtureWriteFile(path, before, mode); err != nil {
			t.Fatal(err)
		}
	}
	hookBackupInstalls(t, path, 1)
	if refused := hookBackupRollBack(t, path, hookBackupsNewestFirst(t, path)...); len(refused) != 0 {
		t.Fatalf("refused: %v", refused)
	}
	return path
}

// After a rollback to the first backup the next installation starts from the same
// file, so the way back ends there and not at the result of the first installation.
func TestCodexHookRollbackReachesTheFirstBackupAfterARollback(t *testing.T) {
	series := [][]int{{1, 2, 1, 2, 1, 2}, {2, 3, 2, 3}, {2, 3, 2, 3, 2}, {2, 3, 2, 3, 2, 3, 2, 3, 2, 3}, {2, 3, 4, 5, 6}, {2, 5, 4, 2, 3}}
	for _, tc := range []struct {
		name   string
		before []byte
		series [][]int
	}{
		{"the user's hooks", []byte(hookBackupUserFile), series},
		{"no file", nil, series},
		{"an empty file", []byte{}, series[4:]},
	} {
		for _, installs := range tc.series {
			t.Run(fmt.Sprintf("%s, then %v", tc.name, installs), func(t *testing.T) {
				t.Parallel()
				path := hookBackupRolledBack(t, tc.before, 0640)
				hookBackupInstalls(t, path, installs...)
				refused := hookBackupRollBack(t, path, hookBackupsNewestFirst(t, path)...)
				raw, err := os.ReadFile(path)
				if tc.before == nil {
					if !errors.Is(err, os.ErrNotExist) {
						t.Errorf("the hooks file is still there: %s %v; refused: %v", raw, err, refused)
					}
					return
				}
				if err != nil || !bytes.Equal(raw, tc.before) {
					t.Fatalf("the hooks file holds %q (%v), want %q; refused: %v", raw, err, tc.before, refused)
				}
				cliFixtureRequireMode(t, path, 0640)
			})
		}
	}
}

// A backup from before there was anything in the file gives way to the first one
// that holds the user's own file: no other kept backup would have that.
func TestCodexHookBackupsKeepTheFirstFileOfTheUser(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before []byte
	}{{"no file", nil}, {"an empty file", []byte{}}, {"a file without hooks", []byte("{}\n")}} {
		for _, installs := range [][]int{{2, 3, 2, 3}, {2, 5, 4, 2, 3}, {2, 3, 2, 3, 2, 3}, {2, 3, 4, 5, 6, 7}} {
			t.Run(fmt.Sprintf("%s, then %v", tc.name, installs), func(t *testing.T) {
				t.Parallel()
				path := hookBackupRolledBack(t, tc.before, 0644)
				if err := cliFixtureWriteFile(path, []byte(hookBackupUserFile), 0644); err != nil {
					t.Fatal(err)
				}
				hookBackupInstalls(t, path, installs...)
				backups := hookBackupsNewestFirst(t, path)
				if len(backups) > 5 {
					t.Errorf("%d backups are kept", len(backups))
				}
				if !slices.ContainsFunc(backups, func(b string) bool { return hookBackupPreimage(t, b) == hookBackupUserFile }) {
					t.Error("no kept backup holds the user's file")
				}
				for range 2 { // and again from there
					hookBackupRollBack(t, path, backups...)
					hookBackupRequire(t, path, hookBackupUserFile)
				}
			})
		}
	}
}

// While the newest four lead to the user's file by themselves, the first backup
// goes on accepting the result of its own installation.
func TestCodexHookFirstBackupKeepsItsResultWhileItIsNotNeeded(t *testing.T) {
	path := hookBackupChain(t, hookBackupUserFile, 1)
	installed, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	first := hookBackups(t, migrationHome(path))[0]
	if refused := hookBackupRollBack(t, path, first); len(refused) != 0 {
		t.Fatalf("refused: %v", refused)
	}
	hookBackupInstalls(t, path, 2, 3, 2, 3)
	if err := os.WriteFile(path, installed, 0600); err != nil {
		t.Fatal(err)
	}
	if refused := hookBackupRollBack(t, path, first); len(refused) != 0 {
		t.Errorf("refused: %v", refused)
	}
	hookBackupRequire(t, path, hookBackupUserFile)
}

func hookBackupEdit(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	edited := strings.Replace(string(raw), "{", `{"mine":1,`, 1)
	if err := os.WriteFile(path, []byte(edited), 0600); err != nil {
		t.Fatal(err)
	}
	return edited
}

// What somebody changes after the rollback is not in the first backup, so that one
// is refused. No file and an empty file are different files here too.
func TestCodexHookRollbackKeepsAnEditAfterARollback(t *testing.T) {
	edit := func(t *testing.T, path string) { hookBackupEdit(t, path) }
	write := func(content string) func(*testing.T, string) {
		return func(t *testing.T, path string) {
			if err := cliFixtureWriteFile(path, []byte(content), 0644); err != nil {
				t.Fatal(err)
			}
		}
	}
	remove := func(t *testing.T, path string) {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	user := []byte(hookBackupUserFile)
	for _, tc := range []struct {
		name   string
		before []byte
		at     int // how many of the later installations come before the change
		change func(*testing.T, string)
		keep   string
	}{
		{"the user's hooks, edited at once", user, 0, edit, `"mine"`},
		{"the user's hooks, edited after one", user, 1, edit, `"mine"`},
		{"the user's hooks, edited after two", user, 2, edit, `"mine"`},
		{"the user's hooks, edited after four", user, 4, edit, `"mine"`},
		{"no file, edited after one", nil, 1, edit, `"mine"`},
		{"no file, edited after four", nil, 4, edit, `"mine"`},
		{"no file, created empty", nil, 0, write(""), "vecnet"},
		{"an empty file, removed", []byte{}, 0, remove, "vecnet"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// The mode of a new file, so that only the content can be the reason to refuse.
			path := hookBackupRolledBack(t, tc.before, 0644)
			later := []int{2, 5, 4, 2, 3}
			hookBackupInstalls(t, path, later[:tc.at]...)
			tc.change(t, path)
			hookBackupInstalls(t, path, later[tc.at:]...)
			backups := hookBackupsNewestFirst(t, path)
			first := backups[len(backups)-1]
			for range 2 { // and again from where the first time ended
				if refused := hookBackupRollBack(t, path, backups...); !slices.Contains(refused, filepath.Base(first)) {
					t.Error("the first backup was accepted over a change")
				}
				if raw, err := os.ReadFile(path); err != nil || !strings.Contains(string(raw), tc.keep) {
					t.Fatalf("rollback lost the change: %q %v", raw, err)
				}
			}
		})
	}
}

// Rolling back must not lose what somebody wrote into the file.
func TestCodexHookRollbackKeepsAnEdit(t *testing.T) {
	const installs = 7 // two of the backups between the first and the newest four go
	for _, at := range []int{1, 2, 3, installs} {
		t.Run(fmt.Sprintf("after %d of %d", at, installs), func(t *testing.T) {
			t.Parallel()
			path := hookBackupChain(t, hookBackupUserFile)
			edited := ""
			for i := 1; i <= installs; i++ {
				hookBackupInstalls(t, path, i)
				if i == at {
					edited = hookBackupEdit(t, path)
				}
			}
			if refused := hookBackupRollBack(t, path, hookBackupsNewestFirst(t, path)...); len(refused) == 0 {
				t.Error("the first backup was accepted over an edit")
			}
			raw, err := os.ReadFile(path)
			if err != nil || !strings.Contains(string(raw), `"mine"`) {
				t.Errorf("rollback lost the edit: %s %v", raw, err)
			}
			if at == installs {
				hookBackupRequire(t, path, edited)
			}
		})
	}
}

// Deleting a backup takes two steps: the first backup is changed, then the other
// one goes. A process can end between them.
func TestCodexHookRollbackReachesTheFirstBackupAfterAnInterruption(t *testing.T) {
	for _, again := range []bool{false, true} {
		t.Run(fmt.Sprintf("installed again %v", again), func(t *testing.T) {
			t.Parallel()
			path := hookBackupChain(t, hookBackupUserFile, 1, 2, 3, 4, 5)
			second := hookBackups(t, migrationHome(path))[1]
			raw, err := os.ReadFile(second)
			if err != nil {
				t.Fatal(err)
			}
			hookBackupInstalls(t, path, 6)
			if err := cliFixtureWriteFile(second, raw, 0600); err != nil {
				t.Fatal(err)
			}
			want := 6
			if again {
				hookBackupInstalls(t, path, 7)
				want = 5
			}
			backups := hookBackupsNewestFirst(t, path)
			if len(backups) != want {
				t.Fatalf("backups: %v", backups)
			}
			if refused := hookBackupRollBack(t, path, append(backups[:4:4], backups[want-1])...); len(refused) != 0 {
				t.Errorf("refused: %v", refused)
			}
			hookBackupRequire(t, path, hookBackupUserFile)
		})
	}
}

// Backups that cannot be read say nothing about the way back, so the first one
// goes on accepting what it accepted.
func TestCodexHookFirstBackupKeepsItsResultBesideDamagedBackups(t *testing.T) {
	path := hookBackupChain(t, hookBackupUserFile, 1, 2, 1, 2, 1)
	home := migrationHome(path)
	leftover := hookBackups(t, home)[1] // the second: it leads to the result of the first
	raw, err := os.ReadFile(leftover)
	if err != nil {
		t.Fatal(err)
	}
	hookBackupInstalls(t, path, 2, 1)
	// As after a kill during the deletion, so that the next run has one to delete.
	if err := cliFixtureWriteFile(leftover, raw, 0600); err != nil {
		t.Fatal(err)
	}
	backups := hookBackups(t, home)
	for _, newest := range backups[len(backups)-4:] {
		if err := cliFixtureWriteFile(newest, []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	hookBackupInstalls(t, path, 1)
	if _, err := os.Stat(leftover); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the leftover was not deleted: %v", err)
	}
	if refused := hookBackupRollBack(t, path, backups[0]); len(refused) != 0 {
		t.Errorf("refused: %v", refused)
	}
	hookBackupRequire(t, path, hookBackupUserFile)
}

// A process can also end after it saved a backup and before it wrote the hooks.
// No installation starts from the result in that backup, so nothing leads through it.
func TestCodexHookRollbackPassesABackupWithoutItsInstallation(t *testing.T) {
	path := hookBackupChain(t, hookBackupUserFile, 1, 9)
	abandoned := hookBackups(t, migrationHome(path))[1]
	raw, err := os.ReadFile(abandoned)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(hookBackupPreimage(t, abandoned)), 0600); err != nil {
		t.Fatal(err)
	}
	hookBackupInstalls(t, path, 2, 3, 4, 5)
	// It ended before it deleted backups too, so the next one has two to delete.
	if err := cliFixtureWriteFile(abandoned, raw, 0600); err != nil {
		t.Fatal(err)
	}
	hookBackupInstalls(t, path, 6)
	backups := hookBackupsNewestFirst(t, path)
	if len(backups) != 5 {
		t.Fatalf("backups: %v", backups)
	}
	if refused := hookBackupRollBack(t, path, backups...); len(refused) != 0 {
		t.Errorf("refused: %v", refused)
	}
	hookBackupRequire(t, path, hookBackupUserFile)
}

// A process that ends while it writes a backup leaves a copy of the hooks file.
func TestCodexHookBackupLeftoverIsRemoved(t *testing.T) {
	path := hookBackupChain(t, hookBackupUserFile, 1)
	target, err := hookTarget(path)
	if err != nil {
		t.Fatal(err)
	}
	projects := filepath.Join(migrationHome(path), ".local", "state", "vecnet", "projects")
	leftover := filepath.Join(projects, hookStateName("backup", target)+".tmp")
	others := []string{filepath.Join(projects, hookStateName("backup", target+"2")+".tmp"), filepath.Join(projects, ".tmp-0123456789abcdef")}
	for _, binary := range []int{2, 2} { // the second time the hooks are current
		for _, p := range append([]string{leftover}, others...) {
			if err := cliFixtureWriteFile(p, []byte("half a backup"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		hookBackupInstalls(t, path, binary)
		if _, err := os.Stat(leftover); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the leftover is still there: %v", err)
		}
		for _, p := range others {
			if _, err := os.Stat(p); err != nil {
				t.Errorf("a file of another writer is gone: %v", err)
			}
		}
	}
	// Backups are written under that name: while it cannot be used, none is made.
	if err := cliFixtureMkdirAll(filepath.Join(leftover, "taken"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := migrationRun(t, "--settings", path, "--write", "--bin", "/opt/3/vecnet"); err == nil || !strings.Contains(err.Error(), "no backup") {
		t.Errorf("backup written under another name: %v", err)
	}
}

func TestHookInstallNeedsAWritableHome(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory that refuses new files")
	}
	for _, client := range []string{"claude", "agy", "codex"} {
		t.Run(client, func(t *testing.T) {
			home, dir := hookLockFixture(t)
			path := filepath.Join(dir, "hooks.json")
			if err := os.Chmod(home, 0500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(home, 0700) })
			_, err := hookLockInstall(t.Context(), home, client, "p", path)
			if err == nil || !strings.Contains(err.Error(), "set HOME") || !strings.Contains(err.Error(), "write") {
				t.Errorf("the refusal does not say what to do: %v", err)
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 0 {
				t.Errorf("refused write created %v", entries)
			}
		})
	}
}
