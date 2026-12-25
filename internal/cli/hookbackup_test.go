package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

func TestOnlySharedCodexHooks(t *testing.T) {
	shared, _, err := mergeCodexHooks(nil, "/opt/my tools/vecnet")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{string(shared), true},
		{strings.ReplaceAll(string(shared), " hook --client codex --event ", " hook --profile p --event "), false},
		{strings.ReplaceAll(string(shared), "/vecnet", "/renamed"), false},
		{strings.Replace(string(shared), `"timeout": 5`, `"timeout": 9`, 1), false},
		{strings.Replace(string(shared), "{", `{"mine":1,`, 1), false},
		{strings.Replace(string(shared), `"hooks": {`, `"hooks": {"Stop":[{"hooks":[]}],`, 1), false},
		{hookBackupUserFile, false},
		{`{"hooks":{}}`, false},
		{"{}", false},
		{"", false},
		{"not JSON", false},
	} {
		if got := onlySharedCodexHooks([]byte(tc.raw)); got != tc.want {
			t.Errorf("onlySharedCodexHooks = %v, want %v: %s", got, tc.want, tc.raw)
		}
	}
}

// The first backup made here can be of a file that vecnet had written alone.
// The one worth keeping is then the first with something of the user's.
func TestCodexHookFirstBackupIsTheFirstWithForeignContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	own, _, err := mergeCodexHooks(nil, "/opt/old/vecnet")
	if err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureWriteFile(path, own, 0600); err != nil {
		t.Fatal(err)
	}
	for i := range 9 {
		if i == 2 {
			if err := cliFixtureWriteFile(path, []byte(hookBackupUserFile), 0600); err != nil {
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
