package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func hookLockInstall(ctx context.Context, home, client, profile, path string, more ...string) (string, error) {
	var out, errs bytes.Buffer
	a := &app{ctx: ctx, stdout: &out, stderr: &errs, getenv: func(k string) string {
		return map[string]string{"HOME": home}[k]
	}}
	err := a.cmdHookInstall(append([]string{"--client", client, "--profile", profile, "--bin", "vecnet", "--settings", path, "--write"}, more...))
	return errs.String(), err
}

func hookLockFixture(t *testing.T) (home, dir string) {
	t.Helper()
	installOS := agyInstallOS
	agyInstallOS = "linux" // the installer is refused on Windows, its writing is not special
	t.Cleanup(func() { agyInstallOS = installOS })
	base, err := localRegistryCanonical(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home, dir = filepath.Join(base, "home"), filepath.Join(base, "project")
	for _, d := range []string{home, dir} {
		if err := cliFixtureMkdir(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	return home, dir
}

// Every installation reports success, so none may lose its profile to another.
func TestConcurrentHookInstallsKeepEveryProfile(t *testing.T) {
	for _, client := range []string{"claude", "agy"} {
		t.Run(client, func(t *testing.T) {
			home, dir := hookLockFixture(t)
			link := filepath.Join(filepath.Dir(dir), "link")
			linked := os.Symlink(dir, link) == nil
			if _, err := os.Stat(link); err != nil {
				linked = false // Wine reports success without making a link
			}
			for round := range 8 {
				name := fmt.Sprintf("hooks-%d.json", round)
				var more []string
				if client == "agy" {
					more = []string{"--mcp"}
				}
				start := make(chan struct{})
				var wg sync.WaitGroup
				const installs = 6
				for i := range installs {
					path := filepath.Join(dir, name)
					if linked && i%2 == 1 {
						path = filepath.Join(link, name)
					}
					wg.Go(func() {
						<-start
						if said, err := hookLockInstall(t.Context(), home, client, fmt.Sprintf("p%d", i), path, more...); err != nil {
							t.Errorf("p%d: %v\n%s", i, err, said)
						}
					})
				}
				close(start)
				wg.Wait()
				files := []string{name}
				if client == "agy" {
					files = append(files, "mcp_config.json")
				}
				for _, file := range files {
					raw, err := os.ReadFile(filepath.Join(dir, file))
					if err != nil {
						t.Fatal(err)
					}
					for i := range installs {
						if !strings.Contains(string(raw), fmt.Sprintf("p%d", i)) {
							t.Errorf("round %d: %s lost profile p%d", round, file, i)
						}
					}
				}
				if t.Failed() {
					return
				}
			}
		})
	}
}

// The lock stops only vecnet. An editor can save between the read and the write.
func TestHookInstallMergesAgainAfterAnEdit(t *testing.T) {
	for _, client := range []string{"claude", "agy"} {
		for _, edits := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s, %d edits", client, edits), func(t *testing.T) {
				home, dir := hookLockFixture(t)
				path := filepath.Join(dir, "hooks.json")
				if err := cliFixtureWriteFile(path, []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
				edited := ""
				seen := 0
				hookBeforeReplace = func() {
					if seen++; seen <= edits {
						edited = fmt.Sprintf(`{"mine":{"edit":%d}}`, seen)
						if err := os.WriteFile(path, []byte(edited), 0600); err != nil {
							t.Error(err)
						}
					}
				}
				t.Cleanup(func() { hookBeforeReplace = nil })
				_, err := hookLockInstall(t.Context(), home, client, "p", path)
				raw, readErr := os.ReadFile(path)
				if readErr != nil {
					t.Fatal(readErr)
				}
				if edits == 1 {
					if err != nil || !strings.Contains(string(raw), `"edit": 1`) || !strings.Contains(string(raw), "--profile p") {
						t.Fatalf("the edit was not merged: %v\n%s", err, raw)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), "another program changed") || string(raw) != edited {
					t.Fatalf("a file that keeps changing was written: %v\n%s", err, raw)
				}
			})
		}
	}
}

func TestHookInstallPreviewCreatesNoState(t *testing.T) {
	for _, client := range []string{"claude", "agy"} {
		t.Run(client, func(t *testing.T) {
			home, dir := hookLockFixture(t)
			path := filepath.Join(dir, "hooks.json")
			var out, errs bytes.Buffer
			a := &app{ctx: t.Context(), stdout: &out, stderr: &errs, getenv: func(k string) string {
				return map[string]string{"HOME": home}[k]
			}}
			if err := a.cmdHookInstall([]string{"--client", client, "--profile", "p", "--bin", "vecnet", "--settings", path}); err != nil {
				t.Fatal(err)
			}
			for _, d := range []string{home, dir} {
				if entries, err := os.ReadDir(d); err != nil || len(entries) != 0 {
					t.Errorf("preview created %v in %s: %v", entries, d, err)
				}
			}
			if _, err := hookLockInstall(t.Context(), "", client, "p", path); err == nil || !strings.Contains(err.Error(), "HOME") {
				t.Errorf("write without a home directory: %v", err)
			}
			if entries, _ := os.ReadDir(dir); len(entries) != 0 {
				t.Errorf("refused write created %v", entries)
			}
		})
	}
}

func TestHookInstallWaitsForItsLock(t *testing.T) {
	for _, client := range []string{"claude", "agy"} {
		t.Run(client, func(t *testing.T) {
			home, dir := hookLockFixture(t)
			path := filepath.Join(dir, "hooks.json")
			holder := &app{ctx: t.Context(), getenv: func(k string) string { return map[string]string{"HOME": home}[k] }}
			unlock, err := holder.lockHookTarget(path)
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			if _, err := hookLockInstall(ctx, home, client, "p", path); !errors.Is(err, errStateBusy) {
				t.Fatalf("install under a held lock: %v", err)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("install did not wait: %v", err)
			}
		})
	}
}

// The system follows a link before it goes up from it. Taken as text, link/..
// is another directory.
func TestHookInstallWritesTheFileThatThePathNames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows itself takes .. as text")
	}
	for _, client := range []string{"claude", "agy", "codex"} {
		for _, tc := range []struct{ name, start, settings, want string }{
			{"up from a linked directory", "link", "../shared/hooks.json", "disk/shared/hooks.json"},
			{"up from a link in the path", ".", "link/../shared/hooks.json", "disk/shared/hooks.json"},
			{"absolute", ".", "/link/../shared/hooks.json", "disk/shared/hooks.json"},
			{"twice", "link", "../../disk/project/../shared/hooks.json", "disk/shared/hooks.json"},
			{"no link", "disk/project", "../shared/hooks.json", "disk/shared/hooks.json"},
		} {
			for _, existed := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s, %s, existed %v", client, tc.name, existed), func(t *testing.T) {
					home, dir := hookLockFixture(t)
					for _, d := range []string{"disk/project", "disk/shared", "shared"} {
						if err := cliFixtureMkdirAll(filepath.Join(dir, d), 0700); err != nil {
							t.Fatal(err)
						}
					}
					if err := os.Symlink("disk/project", filepath.Join(dir, "link")); err != nil {
						t.Fatal(err)
					}
					want := filepath.Join(dir, tc.want)
					if existed {
						if err := cliFixtureWriteFile(want, []byte(`{"mine":{"enabled":true}}`), 0600); err != nil {
							t.Fatal(err)
						}
					}
					settings := tc.settings
					if strings.HasPrefix(settings, "/") {
						settings = dir + settings
					}
					t.Chdir(filepath.Join(dir, tc.start))
					var more []string
					if client == "agy" {
						more = []string{"--mcp"}
					}
					if said, err := hookLockInstall(t.Context(), home, client, "p", settings, more...); err != nil {
						t.Fatalf("%v\n%s", err, said)
					}
					if raw, err := os.ReadFile(want); err != nil || !strings.Contains(string(raw), "vecnet hook") || existed && !strings.Contains(string(raw), "mine") {
						t.Errorf("no hooks in the named file: %s %v", raw, err)
					}
					if _, err := os.Stat(filepath.Join(filepath.Dir(want), "mcp_config.json")); client == "agy" && err != nil {
						t.Errorf("no MCP server beside the named file: %v", err)
					}
					if entries, err := os.ReadDir(filepath.Join(dir, "shared")); err != nil || len(entries) != 0 {
						t.Errorf("hooks went to another directory: %v %v", entries, err)
					}
				})
			}
		}
	}
}
