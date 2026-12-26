package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// hookInstallOSProduct is the system vecnet installs hooks for, read before
// TestMain changes hookInstallOS.
var hookInstallOSProduct = hookInstallOS

func setHookInstallOS(t *testing.T, goos string) {
	t.Helper()
	previous := hookInstallOS
	hookInstallOS = goos
	t.Cleanup(func() { hookInstallOS = previous })
}

func TestHooksAreInstalledForThisSystem(t *testing.T) {
	if hookInstallOSProduct != runtime.GOOS {
		t.Fatalf("hooks are installed for %s on %s", hookInstallOSProduct, runtime.GOOS)
	}
}

// windowsHookProject lets the test install hooks as on Windows, in a project
// with planted programs. Only root/temp is a temporary directory for it.
func windowsHookProject(t *testing.T) (root, project string) {
	t.Helper()
	root, err := localRegistryCanonical(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project = filepath.Join(root, "project")
	for _, name := range []string{"vecnet", "vecnet.exe", "vecnet.com", "vecnet.cmd", "tools/vecnet.exe", "node_modules/.bin/vecnet.exe"} {
		hookBinFile(t, filepath.Join(project, filepath.FromSlash(name)))
	}
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, filepath.Join(root, "temp"))
	}
	cliFixtureChdir(t, project)
	setHookInstallOS(t, "windows")
	return root, project
}

func hookBinFile(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not started"), 0700); err != nil {
		t.Fatal(err)
	}
}

// npmVecnet is what `npm install -g vecnet` leaves in a prefix on Windows.
func npmVecnet(t *testing.T, prefix string) (native string) {
	t.Helper()
	native = filepath.Join(prefix, "node_modules", "vecnet", "native", "win32-"+map[string]string{"amd64": "x64", "arm64": "arm64"}[runtime.GOARCH], "vecnet.exe")
	for _, path := range []string{filepath.Join(prefix, "vecnet"), filepath.Join(prefix, "vecnet.cmd"), filepath.Join(prefix, "vecnet.ps1"), native} {
		hookBinFile(t, path)
	}
	return native
}

// The table of windowsPathEntries in connectors/hub-client/test/platform.test.ts.
func TestWindowsPathEntries(t *testing.T) {
	for _, tc := range []struct {
		path string
		want []string
	}{
		{`C:\a;D:\b c\`, []string{`C:\a`, `D:\b c\`}}, {`;;C:\a;;`, []string{`C:\a`}}, {``, nil},
		{`"C:\b c";D:\d`, []string{`C:\b c`, `D:\d`}}, {`'C:\b c';D:\d`, []string{`C:\b c`, `D:\d`}},
		{`C:\b c";D:\d`, []string{`C:\b c`, `D:\d`}}, {`"C:\b c;D:\d`, []string{`C:\b c`, `D:\d`}},
		{`"C:\semi;colon";D:\d`, []string{`C:\semi;colon`, `D:\d`}}, {`'C:\semi;colon';D:\d`, []string{`C:\semi;colon`, `D:\d`}},
		{`C:\it's;D:\d`, []string{`C:\it's`, `D:\d`}}, {`"";D:\d`, []string{`D:\d`}},
		{`C:\a";D:\b"`, []string{`C:\a`, `D:\b`}}, {`"C:\a"\b;D:\d`, []string{`C:\a"\b`, `D:\d`}}, {`"C:\it's;x";D:\d`, []string{`C:\it's;x`, `D:\d`}},
		{`""C:\a"";D:\d`, []string{`"C:\a"`, `D:\d`}}, {` C:\a ;D:\d`, []string{` C:\a `, `D:\d`}},
	} {
		if got := windowsPathEntries(tc.path); !slices.Equal(got, tc.want) {
			t.Errorf("windowsPathEntries(%q)=%q, want %q", tc.path, got, tc.want)
		}
	}
}

func TestWindowsHooksNameAnAbsoluteProgram(t *testing.T) {
	root, project := windowsHookProject(t)
	at := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
	for _, name := range []string{"installed/vecnet.exe", "second/vecnet.exe", "with space/vecnet.exe", "semi;colon/vecnet.exe", "installed/vecnet-dev.exe",
		"temp/x/vecnet.exe", "cache/_npx/01/node_modules/.bin/vecnet.exe", "above/node_modules/.bin/vecnet.exe", "directory/vecnet.exe/file",
		"unknown shim/vecnet.cmd", "script/vecnet", "com/vecnet.com"} {
		hookBinFile(t, at(name))
	}
	native := npmVecnet(t, at("npm"))
	npmVecnet(t, at("temp/npm"))
	hookBinFile(t, at("no command/node_modules/vecnet/native/win32-x64/vecnet.exe"))
	hookBinFile(t, at("no command/node_modules/vecnet/native/win32-arm64/vecnet.exe"))

	installed := at("installed/vecnet.exe")
	for _, tc := range []struct {
		name, bin string
		search    []string
		want      string // empty: refused
	}{
		{"installed", "vecnet", []string{at("installed"), at("second")}, installed},
		{"with the extension", "vecnet.exe", []string{at("installed")}, installed},
		{"after everything that does not count", "vecnet", []string{"", ".", "tools", project, project + string(filepath.Separator), at("project/node_modules/.bin"), at("above/node_modules/.bin"),
			at("temp/x"), at("temp/npm"), at("cache/_npx/01/node_modules/.bin"), at("directory"), at("unknown shim"), at("no command"), at("script"), at("com"), at("missing"), at("installed")}, installed},
		{"npm package", "vecnet", []string{at("npm"), at("installed")}, native},
		{"npm package by its command", "vecnet.cmd", []string{at("npm")}, native},
		{"another name", "vecnet-dev", []string{at("npm"), at("installed")}, at("installed/vecnet-dev.exe")},
		{"quoted", "vecnet", []string{`"` + at("with space") + `"`}, at("with space/vecnet.exe")},
		{"stray quote", "vecnet", []string{at("with space") + `"`}, at("with space/vecnet.exe")},
		{"semicolon in quotes", "vecnet", []string{`"` + at("semi;colon") + `"`}, at("semi;colon/vecnet.exe")},
		{"absolute", at("anywhere/vecnet.exe"), nil, at("anywhere/vecnet.exe")},

		{"no PATH", "vecnet", nil, ""},
		{"empty entry", "vecnet", []string{"", ""}, ""},
		{"working directory", "vecnet", []string{"."}, ""},
		{"working directory by its path", "vecnet", []string{project}, ""},
		{"relative entry", "vecnet", []string{"tools"}, ""},
		{"packages of the project", "vecnet", []string{at("project/node_modules/.bin")}, ""},
		{"packages above the project", "vecnet", []string{at("above/node_modules/.bin")}, ""},
		{"packages with a separator at the end", "vecnet", []string{at("above/node_modules/.bin") + string(filepath.Separator)}, ""},
		{"temporary", "vecnet", []string{at("temp/x")}, ""},
		{"temporary npm prefix", "vecnet", []string{at("temp/npm")}, ""},
		{"npx cache", "vecnet", []string{at("cache/_npx/01/node_modules/.bin")}, ""},
		{"directory of that name", "vecnet", []string{at("directory")}, ""},
		{"command without its package", "vecnet", []string{at("unknown shim")}, ""},
		{"package without its command", "vecnet", []string{at("no command")}, ""},
		{"other files of that name", "vecnet", []string{at("script"), at("com")}, ""},
		{"another name in the npm package", "vecnet-dev", []string{at("npm")}, ""},
		{"relative path", "tools/vecnet.exe", []string{at("installed")}, ""},
		{"relative path of Windows", `.\vecnet.exe`, []string{at("installed")}, ""},
		{"working directory of a drive", "C:vecnet.exe", []string{at("installed")}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := hookInstallBin(tc.bin, strings.Join(tc.search, ";"))
			if tc.want != "" {
				if err != nil || got != tc.want {
					t.Fatalf("got %q %v, want %q", got, err, tc.want)
				}
				return
			}
			var refused *refusedError
			if !errors.As(err, &refused) || got != "" {
				t.Fatalf("got %q %v, want a refusal", got, err)
			}
			for _, part := range []string{"absolute path", "project", `--bin C:\...\vecnet.exe`} {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("%q does not say %q", err, part)
				}
			}
		})
	}
}

// Other systems do not look for a bare name in the working directory.
func TestHooksKeepTheNameElsewhere(t *testing.T) {
	root, _ := windowsHookProject(t)
	hookBinFile(t, filepath.Join(root, "installed", "vecnet"))
	for _, goos := range []string{"linux", "darwin"} {
		setHookInstallOS(t, goos)
		for _, bin := range []string{"vecnet", "vecnet.exe", "./vecnet", "tools/vecnet", "/opt/vecnet"} {
			if got, err := hookInstallBin(bin, filepath.Join(root, "installed")); err != nil || got != bin {
				t.Errorf("%s: %q became %q %v", goos, bin, got, err)
			}
		}
	}
}

// windowsHookInstall runs `hook install` with PATH search and returns all it said.
func windowsHookInstall(root string, search []string, args ...string) (string, error) {
	var said bytes.Buffer
	env := map[string]string{"HOME": filepath.Join(root, "home"), "PATH": strings.Join(search, ";")}
	a := &app{ctx: context.Background(), stdout: &said, stderr: &said, getenv: func(k string) string { return env[k] }}
	err := a.cmdHookInstall(args)
	return said.String(), err
}

func requireHookRefusal(t *testing.T, err error, path string, before []byte) {
	t.Helper()
	var refused *refusedError
	if !errors.As(err, &refused) || !strings.Contains(err.Error(), "npm install -g vecnet") {
		t.Fatalf("got %v, want a refusal that names the way out", err)
	}
	after, err := os.ReadFile(path)
	if before == nil && !os.IsNotExist(err) || !bytes.Equal(after, before) {
		t.Fatalf("a refused installation wrote %s: %q %v", path, after, err)
	}
}

func TestWindowsPiExtensionNamesAnAbsoluteProgram(t *testing.T) {
	root, _ := windowsHookProject(t)
	npm, empty := filepath.Join(root, "npm"), filepath.Join(root, "empty")
	native := npmVecnet(t, npm)
	path := filepath.Join(root, "vecnet-p.ts")
	install := func(search string, args ...string) (string, error) {
		return windowsHookInstall(root, []string{search}, append([]string{"--client", "pi", "--profile", "p", "--settings", path}, args...)...)
	}
	quoted, err := json.Marshal(native)
	if err != nil {
		t.Fatal(err)
	}
	want := `"bin": ` + string(quoted)
	// The test binary is not called vecnet, so both ways begin with the bare name.
	for _, args := range [][]string{nil, {"--bin", "vecnet"}} {
		for _, write := range [][]string{nil, {"--write"}} {
			_, err := install(empty, append(write, args...)...)
			requireHookRefusal(t, err, path, nil)
		}
		if said, err := install(npm, args...); err != nil || !strings.Contains(said, want) {
			t.Fatalf("preview %q: %v\n%s", args, err, said)
		}
	}
	// An extension of an earlier version, which starts vecnet by its bare name.
	old, err := renderPiExtension("vecnet", "p", func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, old, 0600); err != nil {
		t.Fatal(err)
	}
	_, err = install(empty, "--write")
	requireHookRefusal(t, err, path, old)
	if said, err := install(npm, "--write"); err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	if raw, err := os.ReadFile(path); err != nil || !bytes.Contains(raw, []byte(want)) {
		t.Fatalf("the extension does not name %s: %v\n%s", native, err, raw)
	}
}
