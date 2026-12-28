package cli

import (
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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/platform"
	"github.com/XertroV/vecnet/internal/testfixture/cliprogram"
)

// Secret fixtures must have real private permissions before bytes are written:
// os.WriteFile(0600) alone does not prevent inherited Windows ACL access.
func cliFixtureWriteFile(path string, raw []byte, mode os.FileMode) error {
	if runtime.GOOS != "windows" || mode.Perm()&0077 != 0 {
		return os.WriteFile(path, raw, mode)
	}
	f, err := platform.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	return closeErr
}
func cliFixtureMkdirAll(path string, mode os.FileMode) error {
	if runtime.GOOS == "windows" && mode.Perm()&0077 == 0 {
		return platform.MkdirAll(path, mode)
	}
	return os.MkdirAll(path, mode)
}
func cliFixtureMkdir(path string, mode os.FileMode) error {
	if runtime.GOOS != "windows" || mode.Perm()&0077 != 0 {
		return os.Mkdir(path, mode)
	}
	if _, err := os.Lstat(path); err == nil {
		return &os.PathError{Op: "mkdir", Path: path, Err: os.ErrExist}
	} else if !os.IsNotExist(err) {
		return err
	}
	// Preserve Mkdir's missing-parent behavior rather than silently creating it.
	if _, err := os.Stat(filepath.Dir(path)); err != nil {
		return err
	}
	return platform.MkdirAll(path, mode)
}
func cliFixtureRequireMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		if want == 0600 || want == 0700 {
			if err := platform.CheckPath(path, info.IsDir(), true); err != nil {
				t.Fatalf("%s is not owner-private: %v", path, err)
			}
		} else {
			// Windows exposes the writable attribute, not Unix group/execute bits.
			if (info.Mode().Perm()&0200 != 0) != (want&0200 != 0) {
				t.Fatalf("%s writable attribute changed: %v (Unix mode %o)", path, info.Mode(), want)
			}
		}
		return
	}
	if info.Mode().Perm() != want {
		t.Fatal(fmt.Sprintf("%s: mode %o want %o", path, info.Mode().Perm(), want))
	}
}

// Export only in the test build so cli and cli_test use the same installer,
// dispatcher and per-process snapshot.
type CLIFixtureProgramSpec = cliprogram.Spec

type cliFixtureProgramSpec = CLIFixtureProgramSpec

func cliFixtureProgram(t *testing.T, dir, name, script string, spec cliFixtureProgramSpec) {
	t.Helper()
	CLIFixtureProgram(t, dir, name, script, spec)
}

// OwnRequests is the handler of a test hub that counts its requests or fails on
// an unexpected one. Any program on the machine may ask a loopback port, so a
// request with no credential for a path that no hub request has gets a 404 and a
// line in the log. One for a hub path is vecnet's own, also when it lacks the
// credential: the test must see that.
func OwnRequests(t *testing.T, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || strings.Contains(r.URL.Path, "/v1/") || strings.HasSuffix(r.URL.Path, "/mcp") {
			h(w, r)
			return
		}
		strayRequest(t, w, r)
	}
}

// ownPathServer is OwnRequests for a hub whose address a client is told. A client
// may wrongly ask for just that address, and without a path of its own that
// would be another program's "GET /". h sees the request without path.
func ownPathServer(t *testing.T, path string, h http.HandlerFunc) *httptest.Server {
	other := OwnRequests(t, h)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rest, ok := strings.CutPrefix(r.URL.Path, path); ok {
			r.URL.Path = rest
			h(w, r)
			return
		}
		other(w, r)
	}))
	srv.URL += path
	return srv
}

func TestOwnRequests(t *testing.T) {
	var got string
	h := func(w http.ResponseWriter, r *http.Request) { got = r.URL.Path }
	plain := httptest.NewServer(OwnRequests(t, h))
	defer plain.Close()
	below := ownPathServer(t, "/hub", h)
	defer below.Close()
	origin := strings.TrimSuffix(below.URL, "/hub")
	for _, tc := range []struct {
		method, url string
		credential  bool
		want        string // the path that the hub sees, or "stray"
	}{
		{"GET", plain.URL + "/", false, "stray"},
		{"GET", plain.URL + "/healthz", false, "stray"},
		{"POST", plain.URL + "/", false, "stray"},
		{"GET", plain.URL + "/", true, "/"},
		{"GET", plain.URL + "/v1/health", false, "/v1/health"},
		{"POST", plain.URL + "/v1/enrol", false, "/v1/enrol"},
		{"POST", plain.URL + "/mcp", false, "/mcp"},
		{"GET", origin + "/", false, "stray"},
		{"GET", origin + "/v1/health", false, "/v1/health"},
		{"GET", below.URL, false, ""},
		{"GET", below.URL + "/", false, "/"},
		{"GET", below.URL + "/v1/health", false, "/v1/health"},
	} {
		req, err := http.NewRequest(tc.method, tc.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if tc.credential {
			req.Header.Set("Authorization", "Bearer synthetic")
		}
		got = "stray"
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got != tc.want || (resp.StatusCode == http.StatusNotFound) != (tc.want == "stray") {
			t.Errorf("%s %s, credential %t: hub saw %q with status %d, want %q", tc.method, req.URL.Path, tc.credential, got, resp.StatusCode, tc.want)
		}
	}
}

func strayRequest(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Logf("stray request from %s: %s %s %v", r.RemoteAddr, r.Method, r.URL, r.Header)
	http.NotFound(w, r)
}

// ExtendLocalGitProbeBudget raises the per-subprocess Git probe budget for
// one test whose subject is not that deadline. No internal/cli test runs in
// parallel, and the cleanup restores the product value.
func ExtendLocalGitProbeBudget(t *testing.T, budget time.Duration) {
	t.Helper()
	previous := localGitProbeBudget
	localGitProbeBudget = budget
	t.Cleanup(func() { localGitProbeBudget = previous })
}

// localInventoryBudgetProduct is the inventory update limit vecnet ships, read
// before any test changes localInventoryBudget.
var localInventoryBudgetProduct = localInventoryBudget

func setLocalInventoryBudget(t *testing.T, budget time.Duration) {
	t.Helper()
	previous := localInventoryBudget
	localInventoryBudget = budget
	t.Cleanup(func() { localInventoryBudget = previous })
}

// extendLocalInventoryBudget gives one test's inventory updates the time a slow
// runner needs. The fixtures that reach the inventory call it.
func extendLocalInventoryBudget(t *testing.T) {
	t.Helper()
	setLocalInventoryBudget(t, 20*time.Second)
}

// codexHubBudgetProduct is the limit vecnet ships for its questions about a
// Codex binding, read before any test changes codexHubBudget.
var codexHubBudgetProduct = codexHubBudget

// extendCodexHubBudget gives one test's binds the time a slow runner needs.
func extendCodexHubBudget(t *testing.T) {
	t.Helper()
	previous := codexHubBudget
	codexHubBudget = 20 * time.Second
	t.Cleanup(func() { codexHubBudget = previous })
}

// hookBudgetProduct is the hook deadline vecnet ships, read before any test
// changes hookBudget.
var hookBudgetProduct = hookBudget

// setHookBudget sets the hook's deadline for one test, also in the hook
// children it starts.
func setHookBudget(t *testing.T, budget time.Duration) {
	t.Helper()
	previous := hookBudget
	hookBudget = budget
	t.Cleanup(func() { hookBudget = previous })
}

// ExtendHookBudget gives one test's hook runs the time a slow runner needs.
// The shared hook fixtures call it once their directory exists
// (awaitHookWorkers), so a test about the product deadline sets
// hookBudgetProduct after its fixture. Any other budget already set stays.
// CI ends a test process after 50 s, so a stuck hook, or a stuck child with
// hookChildStart added, must fail its own test before that.
func ExtendHookBudget(t *testing.T) {
	t.Helper()
	awaitHookWorkers(t)
	if hookBudget == hookBudgetProduct {
		setHookBudget(t, 20*time.Second)
	}
}

// awaitHookWorkers makes the test wait at its end for the hook goroutines it
// started. A hook that ran out of time leaves one behind, which would still
// write to the test's directories while they are removed. Call it after those
// directories exist: cleanups run last in, first out. Calling it again is fine.
func awaitHookWorkers(t *testing.T) {
	t.Helper()
	var workers sync.WaitGroup
	previous := hookWorker
	hookWorker = func() func() {
		workers.Add(1)
		end := previous()
		return func() { end(); workers.Done() }
	}
	t.Cleanup(func() {
		hookWorker = previous
		ended := make(chan struct{})
		go func() { workers.Wait(); close(ended) }()
		select {
		case <-ended:
		case <-time.After(10 * time.Second):
			t.Error("a hook goroutine was still running 10 s after the test")
		}
	})
}

// hookChildStart is what a hook child may take to start, on top of its budget.
const hookChildStart = 15 * time.Second

// UseProductHookBudget is setHookBudget(t, hookBudgetProduct) for the tests in
// package cli_test.
func UseProductHookBudget(t *testing.T) {
	t.Helper()
	setHookBudget(t, hookBudgetProduct)
}

// A hook child starts with the product budget, so its parent passes its own.
const hookBudgetEnv = "HH_HOOK_BUDGET"

func hookBudgetFromParent() {
	budget, err := time.ParseDuration(os.Getenv(hookBudgetEnv))
	if err != nil {
		fmt.Fprintln(os.Stderr, "hook child budget:", err)
		os.Exit(1)
	}
	hookBudget = budget
}

// CLIFixtureProgram installs a synthetic subprocess, never a real clipboard
// or agent binary. Windows uses a distinct sidecar for each helper pathname.
func CLIFixtureProgram(t *testing.T, dir, name, script string, spec CLIFixtureProgramSpec) {
	t.Helper()
	if runtime.GOOS != "windows" {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
		return
	}
	if filepath.Ext(name) == "" {
		name += ".exe"
	}
	snapshot, err := cliFixtureSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	// Only link the independent snapshot, never the running executable:
	// launcher repair requires the latter to remain single-link. Treat
	// aliases as execute-only fixtures: never write or chmod the shared
	// image through an alias. All per-test state lives outside the image.
	if err := os.Link(snapshot, path); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureWriteFile(path+".cli-fixture.json", raw, 0600); err != nil {
		t.Fatal(err)
	}
}

var (
	cliFixtureSnapshotDir string // owned by TestMain; set only inside OnceValues
	cliFixtureSnapshot    = sync.OnceValues(makeCLIFixtureSnapshot)
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "--ci-launcher-node-fixture" {
		if err := launcherFixtureNodeUtility(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == "local-platform" {
		// A Node that a test started asks its VECNET_BIN about a file.
		os.Exit(RunContext(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr, os.Getenv))
	}
	// The tests let a process die, but never the machine, and what a process has written
	// stays without a flush. Flushing was most of the time of the tests that install hooks.
	// TestDurableWritersFlushBeforeTheyPublish checks that the product does flush.
	platform.SyncFile, platform.ReplaceDurably = func(*os.File) error { return nil }, false
	home, err := isolateCLITests()
	if err != nil {
		fmt.Fprintf(os.Stderr, "hide the real clients and settings: %v\n", err)
		os.RemoveAll(home)
		os.Exit(1)
	}
	if hookInstallOS == "windows" {
		hookInstallOS = "linux" // Most tests write a bare vecnet; those of the rule for Windows choose it.
	}
	if shellOS == "windows" {
		shellOS = "linux" // Most tests expect the quotes of a POSIX shell; those of the rule for Windows choose it.
	}
	// The first signal.Notify of a process starts goroutines that stay. A command writes
	// its output under this guard, also in tests that run in a synctest bubble, and
	// these goroutines must not belong to a bubble, whichever test runs first.
	hookGuardSIGPIPE(func() {})
	code := m.Run()
	if home != "" { // Not in a copy that a test starts, in a directory of its choice.
		if err := strayHooks("."); err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = 1
		}
	}
	for _, dir := range []string{cliFixtureSnapshotDir, launcherFixtureNodeDir, home} {
		if dir == "" {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			fmt.Fprintf(os.Stderr, "remove CLI fixture image directory: %v\n", err)
			code = 1
		}
	}
	os.Exit(code)
}

func makeCLIFixtureSnapshot() (string, error) {
	exe, configured := os.LookupEnv("CI_CLI_FIXTURE_HELPER")
	if !configured {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return "", err
		}
	} else {
		if !filepath.IsAbs(exe) {
			return "", fmt.Errorf("CLI fixture helper must be absolute")
		}
		info, err := os.Lstat(exe)
		if err != nil {
			return "", err
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("CLI fixture helper must be a regular file")
		}
	}
	src, err := os.Open(exe)
	if err != nil {
		return "", err
	}
	defer src.Close()
	base, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		return "", err
	}
	// Use the same temp volume as t.TempDir for hardlinks, but do not depend
	// on any test's cleanup or on the location of the running executable.
	cliFixtureSnapshotDir, err = platform.MkdirTemp(base, "vecnet-cli-fixture-")
	if err != nil {
		return "", err
	}
	path := filepath.Join(cliFixtureSnapshotDir, "helper.exe")
	dst, err := platform.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		return "", err
	}
	_, err = copyFixtureImage(dst, src)
	return path, errors.Join(err, dst.Close())
}

func TestCLIFixtureSnapshotConfiguredImage(t *testing.T) {
	oldDir := cliFixtureSnapshotDir
	t.Cleanup(func() { cliFixtureSnapshotDir = oldDir })
	for _, source := range []string{"", "relative.exe", t.TempDir()} {
		t.Run("invalid source "+source, func(t *testing.T) {
			t.Setenv("CI_CLI_FIXTURE_HELPER", source)
			if _, err := makeCLIFixtureSnapshot(); err == nil {
				t.Fatal("invalid configured image accepted")
			}
		})
	}
	t.Run("unset retains local fallback", func(t *testing.T) {
		t.Setenv("CI_CLI_FIXTURE_HELPER", "restore on cleanup")
		if err := os.Unsetenv("CI_CLI_FIXTURE_HELPER"); err != nil {
			t.Fatal(err)
		}
		path, err := makeCLIFixtureSnapshot()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(filepath.Dir(path)) })
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		a, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(exe)
		if err != nil {
			t.Fatal(err)
		}
		if string(a) != string(b) {
			t.Fatal("unset helper did not copy current executable")
		}
	})
	t.Run("missing configured image fails closed", func(t *testing.T) {
		t.Setenv("CI_CLI_FIXTURE_HELPER", filepath.Join(t.TempDir(), "absent.exe"))
		path, err := makeCLIFixtureSnapshot()
		if path != "" {
			t.Cleanup(func() { os.RemoveAll(filepath.Dir(path)) })
		}
		if err == nil {
			t.Fatal("configured missing helper fell back to test executable")
		}
	})
	t.Run("configured bytes copied independently", func(t *testing.T) {
		source := filepath.Join(t.TempDir(), "helper.exe")
		want := []byte("independent fixture executable image")
		if err := cliFixtureWriteFile(source, want, 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("CI_CLI_FIXTURE_HELPER", source)
		path, err := makeCLIFixtureSnapshot()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(filepath.Dir(path)) })
		got, err := os.ReadFile(path)
		if err != nil || string(got) != string(want) {
			t.Fatal("snapshot did not use configured image")
		}
		a, _ := os.Stat(source)
		b, _ := os.Stat(path)
		if os.SameFile(a, b) {
			t.Fatal("snapshot aliases configured source")
		}
	})
}

func init() {
	if runtime.GOOS != "windows" {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	spec, err := cliprogram.ReadSpec(exe)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		panic(err)
	}
	os.Exit(cliprogram.Run(spec))
}

func cliFixtureShell(t *testing.T) string {
	t.Helper()
	if sh, err := exec.LookPath("sh"); err == nil {
		return sh
	}
	if runtime.GOOS == "windows" {
		for _, root := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)")} {
			sh := filepath.Join(root, "Git", "bin", "sh.exe")
			if _, err := os.Stat(sh); err == nil {
				return sh
			}
		}
	}
	t.Fatal("shell fixture requires sh (Git for Windows provides it)")
	return ""
}

func cliFixtureChdir(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Chdir(dir)
		return
	}
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWD", dir) // Like t.Chdir, changing global cwd forbids t.Parallel.
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(old); err != nil {
			t.Errorf("restore cwd: %v", err)
		}
	})
}
