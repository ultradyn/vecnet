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
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/platform"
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
	if runtime.GOOS == "windows" { // All tests share it, so it is made before this one changes TEMP.
		if _, err := cliFixtureSnapshot(); err != nil {
			t.Fatal(err)
		}
	}
	root, err := localRegistryCanonical(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project = filepath.Join(root, "project")
	for _, name := range []string{"vecnet", "vecnet.exe", "vecnet.com", "vecnet.cmd", "tools/vecnet.exe", "node_modules/.bin/vecnet.exe"} {
		hookBinFile(t, filepath.Join(project, filepath.FromSlash(name)))
	}
	temp := filepath.Join(root, "temp")
	if err := os.Mkdir(temp, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, temp)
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
		"unknown shim/vecnet.cmd", "unknown shim/vecnet", "unknown shim/vecnet.ps1", "script/vecnet", "com/vecnet.com", "tool/other", "tool/other.exe", "tool/other.js.exe", "tool/lone", "tool/lone.cmd"} {
		hookBinFile(t, at(name))
	}
	native := npmVecnet(t, at("npm"))
	npmVecnet(t, at("temp/npm"))
	hookBinFile(t, at("npm/vecnet.bat"))
	hookBinFile(t, at("npm/other.cmd"))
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
		{"npm package in other letters", "Vecnet", []string{at("npm")}, native},
		{"npm package by its command in other letters", "VECNET.CMD", []string{at("npm")}, native},
		{"another name", "vecnet-dev", []string{at("npm"), at("installed")}, at("installed/vecnet-dev.exe")},
		{"quoted", "vecnet", []string{`"` + at("with space") + `"`}, at("with space/vecnet.exe")},
		{"stray quote", "vecnet", []string{at("with space") + `"`}, at("with space/vecnet.exe")},
		{"semicolon in quotes", "vecnet", []string{`"` + at("semi;colon") + `"`}, at("semi;colon/vecnet.exe")},
		{"absolute", at("anywhere/vecnet.exe"), nil, at("anywhere/vecnet.exe")},
		{"npm package by the path of its command", at("npm/vecnet.cmd"), nil, native},
		{"npm package by that path in other letters", at("npm/Vecnet.CMD"), nil, native},
		{"npm package by that path with a dot that Windows drops", at("npm/vecnet.cmd."), nil, native},
		{"npm package by the path of its script", at("npm/vecnet"), nil, native},
		{"npm package by the path of its script in other letters", at("npm/VECNET"), nil, native},
		{"npm package by the path of its script for PowerShell", at("npm/vecnet.ps1"), nil, native},
		{"npm package by its script for PowerShell", "vecnet.ps1", []string{at("npm")}, native},
		{"absolute in other letters", at("anywhere/Vecnet.EXE"), nil, at("anywhere/Vecnet.EXE")},
		{"absolute with a dot that Windows drops", at("anywhere/vecnet.exe."), nil, at("anywhere/vecnet.exe")},
		{"absolute with dots and spaces that Windows drops", at("anywhere/vecnet.exe. . "), nil, at("anywhere/vecnet.exe")},
		{"absolute without the extension", at("tool/other"), nil, at("tool/other.exe")},
		{"absolute vecnet without the extension", at("installed/vecnet"), nil, installed},

		{"no PATH", "vecnet", nil, ""},
		{"empty entry", "vecnet", []string{"", ""}, ""},
		{"working directory", "vecnet", []string{"."}, ""},
		{"working directory by its path", "vecnet", []string{project}, ""},
		{"relative entry", "vecnet", []string{"tools"}, ""},
		{"relative entry outside the project", "vecnet", []string{filepath.Join("..", "installed")}, ""},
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
		{"another kind of program", "vecnet.com", []string{at("com"), at("installed")}, ""},
		{"relative path", "tools/vecnet.exe", []string{at("installed")}, ""},
		{"relative path below an entry", "installed/vecnet.exe", []string{root}, ""},
		{"relative path of Windows", `.\vecnet.exe`, []string{at("installed")}, ""},
		{"working directory of a drive", "C:vecnet.exe", []string{at("installed")}, ""},
		{"batch file without the package", at("unknown shim/vecnet.cmd"), []string{at("npm")}, ""},
		{"another batch file beside the package", at("npm/other.cmd"), []string{at("npm")}, ""},
		{"batch file with the other extension", at("npm/vecnet.bat"), []string{at("npm")}, ""},
		{"batch file in capitals", at("installed/VECNET.BAT"), []string{at("npm")}, ""},
		{"batch file with a dot that Windows drops", at("npm/other.cmd."), []string{at("npm")}, ""},
		{"script without the package", at("unknown shim/vecnet"), []string{at("npm")}, ""},
		{"script for PowerShell without the package", at("unknown shim/vecnet.ps1"), []string{at("npm")}, ""},
		{"another name without an extension", at("tool/lone"), []string{at("npm")}, ""},
		{"another name in the npm package by its path", at("npm/other"), []string{at("npm")}, ""},
		{"another kind of program by its path", at("com/vecnet.com"), []string{at("npm")}, ""},
		{"script of another kind beside a program", at("tool/other.js"), []string{at("npm")}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := windowsHookBin(root, tc.bin, tc.search...)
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
			why := "absolute path"
			if filepath.IsAbs(tc.bin) {
				why = " is no .exe"
			}
			for _, part := range []string{tc.bin, why, "project", `--bin C:\...\vecnet.exe`} {
				if !strings.Contains(err.Error(), part) {
					t.Errorf("%q does not say %q", err, part)
				}
			}
		})
	}
}

// windowsHookBin resolves bin for hooks in the default file, with PATH search.
func windowsHookBin(root, bin string, search ...string) (string, error) {
	env := map[string]string{"HOME": filepath.Join(root, "home"), "PATH": strings.Join(search, ";")}
	a := &app{stderr: io.Discard, getenv: func(k string) string { return env[k] }}
	return a.hookBin(bin, "", false)
}

// The refusal names what was typed, not a file name made from it.
func TestWindowsHookRefusalNamesWhatWasTyped(t *testing.T) {
	root, _ := windowsHookProject(t)
	for _, bin := range []string{"vecnet", "vecnet.com", "vecnet.bat", "VECNET.cmd", "vecnet-0.3.1"} {
		_, err := windowsHookBin(root, bin)
		if err == nil || !strings.Contains(err.Error(), " .exe for "+bin+" ") {
			t.Errorf("%s: %v", bin, err)
		}
	}
}

type hookProjectRow struct {
	name, cwd, session, settings string // home is HOME, and profile is USERPROFILE
	clients, skipped             []string
}

// linkedHookRows are settings that a link leads to or away from. The project is
// where the person named them and where they are.
func linkedHookRows(t *testing.T, at func(string) string) []hookProjectRow {
	t.Helper()
	for _, name := range []string{"inside/bin/vecnet.exe", "inside/conf/other", "repo/bin/vecnet.exe", "repo/pkg/other", "far/pkg/other", "to/bin/vecnet.exe", "half/bin/vecnet.exe",
		"dotfiles/pi/extensions/other", "home/dotfiles/claude/other", "deep/er/beside/bin/vecnet.exe", "deep/er/worktree/other"} {
		hookBinFile(t, at(name))
	}
	for name, text := range map[string]string{"dotfiles/x.json": "{}\n", "to/.codex/x.json": "{}\n", "dotfiles/x.ts": piExtensionMarker + "\n", "to/.codex/x.ts": piExtensionMarker + "\n",
		"deep/er/worktree/.git": "gitdir: ../beside/.git/worktrees/worktree\n"} {
		hookBinFile(t, at(name))
		if err := os.WriteFile(at(name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"repo/.git", "home/dotfiles/.git"} {
		if err := os.Mkdir(at(name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, link := range [][2]string{
		{"inside/.codex", "inside/conf"}, {"repo/pkg/.pi", "dotfiles/pi"}, {"repo/far", "far/pkg"}, {"short", "repo/pkg"}, {"deep/er/worktree/far", "far/pkg"}, {"short worktree", "deep/er/worktree"}, {"home/.claude", "home/dotfiles/claude"},
		{"repo/pkg/.claude/x.json", "dotfiles/x.json"}, {"repo/pkg/.claude/x.ts", "dotfiles/x.ts"}, {"from/x.json", "to/.codex/x.json"}, {"from/x.ts", "to/.codex/x.ts"},
		{"half/.codex/x.json", "dotfiles/x.json"}, {"half/.codex/x.ts", "dotfiles/x.ts"}, {"half codex", "half/.codex"},
	} {
		if err := os.MkdirAll(filepath.Dir(at(link[0])), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(at(link[1]), at(link[0])); err != nil {
			t.Fatal(err)
		}
	}
	all := []string{"pi", "claude", "codex"}
	rows := []hookProjectRow{
		{"elsewhere for a client directory linked inside the project", "elsewhere", "", "inside/.codex/x.ts", all, []string{at("inside/bin"), at("elsewhere")}},
		{"in that directory for a relative path", "inside/.codex", "", "./x.ts", all, []string{at("inside/bin")}},
		{"elsewhere for that directory itself", "elsewhere", "", "inside/.codex/", []string{"pi"}, []string{at("inside/bin"), at("elsewhere")}},
		{"elsewhere for a client directory linked out of the project", "elsewhere", "", "repo/pkg/.pi/extensions/x.ts", all, []string{at("repo/bin"), at("elsewhere")}},
		{"elsewhere for that directory through a link to the project", "elsewhere", "", "short/.pi/extensions/x.ts", all, []string{at("repo/bin"), at("elsewhere")}},
		{"elsewhere for a linked project below a repository", "elsewhere", "", "repo/far/.codex/x.ts", all, []string{at("repo/bin"), at("elsewhere")}},
		{"in a linked project below a repository", "repo/far", "", "", all, []string{at("repo/bin")}},
		// The .git of a worktree names the main checkout from where it is, not from the link.
		{"elsewhere for a linked project in a worktree behind a link", "elsewhere", "", "short worktree/far/.codex/x.ts", all, []string{at("deep/er/beside/bin"), at("elsewhere")}},
		// As people keep their dotfiles, in a repository below their own directory.
		{"elsewhere for linked settings of the user", "elsewhere", "", "home/.claude/x.ts", all, []string{at("home"), at("elsewhere")}},
	}
	for ext, clients := range map[string][]string{".json": {"claude", "codex"}, ".ts": {"pi"}} {
		rows = append(rows,
			hookProjectRow{"elsewhere for a linked file below a repository", "elsewhere", "", "repo/pkg/.claude/x" + ext, clients, []string{at("repo/bin"), at("elsewhere")}},
			hookProjectRow{"elsewhere for a link to a file of a project", "elsewhere", "", "from/x" + ext, clients, []string{at("to/bin"), at("elsewhere")}},
			hookProjectRow{"elsewhere for a linked file through a link to its directory", "elsewhere", "", "half codex/x" + ext, clients, []string{at("half/bin"), at("elsewhere")}})
	}
	return rows
}

// All of the project can hold a planted program, not only the directory that the
// installer was started in.
func TestWindowsHooksSkipProgramsOfTheProject(t *testing.T) {
	root, project := windowsHookProject(t)
	at := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
	for _, name := range []string{"project/sub/deep/vecnet.exe", "plain/vecnet.exe", "plain/bin/vecnet.exe", "elsewhere/vecnet.exe", "elsewhere/bin/vecnet.exe",
		"beside/vecnet.exe", "project-tools/vecnet.exe", "home/vecnet.exe", "home/bin/vecnet.exe", "profile/vecnet.exe", "profile/bin/vecnet.exe",
		"home/.pi/extensions/tool/bin/vecnet.exe"} {
		hookBinFile(t, at(name))
	}
	npmVecnet(t, at("project/npm"))
	native := npmVecnet(t, at("home/AppData/Roaming/npm"))
	// The second is no repository, and git goes on above it.
	for _, name := range []string{"project/.git", "project/sub/.git", "home/.git"} {
		if err := os.Mkdir(at(name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	hookBinFile(t, at("linked/vecnet.exe"))
	if err := os.WriteFile(at("linked/.git"), []byte("gitdir: "+at("project/.git/worktrees/linked")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ofProject := []string{project, at("project/tools"), at("project/sub/deep"), at("project/npm")}
	links := os.Symlink(at("project/tools"), at("link")) == nil // Windows can refuse it.
	if links {
		hookBinFile(t, at("links/other"))
		if err := os.Symlink(at("project/vecnet.exe"), at("links/vecnet.exe")); err != nil {
			t.Fatal(err)
		}
		ofProject = append(ofProject, at("link"), at("links"))
	}
	t.Setenv("PATH", t.TempDir()) // Without git, which would answer that project is no repository.
	ofBoth := append(slices.Clone(ofProject), at("elsewhere"), at("elsewhere/bin"))
	all := []string{"pi", "claude", "codex"}
	rows := []hookProjectRow{
		{"at the top", "project", "", "", all, ofProject},
		{"in a subdirectory", "project/sub", "", "", all, ofProject},
		{"in a linked worktree", "linked", "", "", all, append(slices.Clone(ofProject), at("linked"))},
		{"elsewhere for the project of a session", "elsewhere", "project/sub", "", []string{"claude"}, ofBoth},
		{"elsewhere for a file of the project", "elsewhere", "", "project/.x/hooks.ts", all, ofBoth},
		{"elsewhere for a directory without a repository", "elsewhere", "", "plain/.codex/hooks.json", []string{"claude", "codex"}, []string{at("plain"), at("plain/bin"), at("elsewhere")}},
		{"elsewhere for the extensions of a directory", "elsewhere", "", "plain/.pi/extensions/x.ts", []string{"pi"}, []string{at("plain"), at("plain/bin"), at("elsewhere")}},
		{"elsewhere for an extension with a directory of its own", "elsewhere", "", "plain/.pi/extensions/vecnet/index.ts", []string{"pi"}, []string{at("plain"), at("plain/bin"), at("elsewhere")}},
		{"elsewhere for the extensions of another client", "elsewhere", "", "plain/.claude/extensions/x.ts", all, []string{at("plain"), at("plain/bin"), at("elsewhere")}},
		{"elsewhere for a project that is an extension", "elsewhere", "", "home/.pi/extensions/tool/.claude/x.ts", all, []string{at("home/.pi/extensions/tool/bin"), at("elsewhere")}},
		{"elsewhere for an extension of an extension", "elsewhere", "", "home/.pi/extensions/tool/.pi/extensions/vecnet/index.ts", all, []string{at("home/.pi/extensions/tool/bin"), at("elsewhere")}},
		{"elsewhere for a project in the extensions of a directory", "elsewhere", "", "plain/.pi/extensions/tool/.claude/x.ts", all, []string{at("plain"), at("plain/bin"), at("elsewhere")}},
		{"elsewhere for an ordinary directory beside a program", "elsewhere", "", "home/AppData/Roaming/tool/x.ts", all, []string{at("elsewhere")}},
		{"elsewhere for a directory of extensions", "elsewhere", "", "project", []string{"pi"}, ofBoth},
		{"without a repository", "plain", "", "", all, []string{at("plain"), at("plain/bin")}},
		// Programs are installed below the user's own directory, so it is no project.
		{"at home", "home", "", "user.ts", all, []string{at("home")}},
		{"at home with another HOME", "profile", "", "user.ts", all, []string{at("profile")}},
		{"at home for the settings of the user", "home", "", "home/.codex/hooks.json", []string{"claude", "codex"}, []string{at("home")}},
		{"elsewhere for a session at home", "elsewhere", "home", "user.ts", []string{"claude"}, []string{at("home"), at("elsewhere")}},
	}
	// A project chooses the letters of its directories, and Windows ignores case.
	for i, dir := range []string{".Claude", ".Codex", ".pi/Extensions"} {
		top := fmt.Sprintf("letters%d/", i)
		hookBinFile(t, at(top+"bin/vecnet.exe"))
		hookBinFile(t, at(top+dir+"/other"))
		rows = append(rows, hookProjectRow{"elsewhere for " + dir, "elsewhere", "", top + dir + "/x.ts", all, []string{at(top + "bin"), at("elsewhere")}})
	}
	if links && hookRegularFile(at("link/vecnet.exe")) { // Under Wine they lead nowhere.
		rows = append(rows, linkedHookRows(t, at)...)
	}
	for _, tc := range rows {
		for _, client := range tc.clients {
			t.Run(tc.name+" "+client, func(t *testing.T) {
				cliFixtureChdir(t, at(tc.cwd))
				env := map[string]string{"HOME": at("home"), "USERPROFILE": at("profile")}
				if tc.session != "" {
					env["CLAUDE_PROJECT_DIR"] = at(tc.session)
				}
				install := func(search ...string) (string, error) {
					var said bytes.Buffer
					env["PATH"] = strings.Join(search, ";")
					a := &app{ctx: context.Background(), stdout: &said, stderr: &said, getenv: func(k string) string { return env[k] }}
					args := []string{"--client", client}
					if client != "codex" {
						args = append(args, "--profile", "p")
					}
					if strings.HasPrefix(tc.settings, "./") {
						args = append(args, "--settings", tc.settings)
					} else if tc.settings != "" { // at would drop a separator at the end
						args = append(args, "--settings", root+string(filepath.Separator)+filepath.FromSlash(tc.settings))
					}
					err := a.cmdHookInstall(args)
					return said.String(), err
				}
				for _, dir := range tc.skipped {
					var refused *refusedError
					if said, err := install(dir); !errors.As(err, &refused) {
						t.Errorf("PATH %s: got %v, want a refusal\n%.400s", dir, err, said)
					}
				}
				installed := map[string]string{"beside": at("beside/vecnet.exe"), "project-tools": at("project-tools/vecnet.exe"), "home/AppData/Roaming/npm": native,
					"home/bin": at("home/bin/vecnet.exe"), "profile/bin": at("profile/bin/vecnet.exe")}
				for dir, want := range installed {
					quoted, err := json.Marshal(want)
					if err != nil {
						t.Fatal(err)
					}
					said, err := install(append(slices.Clone(tc.skipped), at(dir))...)
					if err != nil || !strings.Contains(said, strings.Trim(string(quoted), `"`)) {
						t.Errorf("PATH with %s at its end: %v\n%.400s", dir, err, said)
					}
				}
			})
		}
	}
	// What a person names is taken as it is.
	named := at("project/vecnet.exe")
	if got, err := windowsHookBin(root, named); err != nil || got != named {
		t.Errorf("--bin %s became %q %v", named, got, err)
	}
}

// Other systems do not look for a bare name in the working directory.
func TestHooksKeepTheNameElsewhere(t *testing.T) {
	root, _ := windowsHookProject(t)
	hookBinFile(t, filepath.Join(root, "installed", "vecnet"))
	for _, goos := range []string{"linux", "darwin"} {
		setHookInstallOS(t, goos)
		for _, bin := range []string{"vecnet", "vecnet.exe", "./vecnet", "tools/vecnet", "/opt/vecnet", "/opt/vecnet.cmd", "/opt/vecnet.bat", "/opt/vecnet.", "/opt/vecnet. . "} {
			if got, err := windowsHookBin(root, bin, filepath.Join(root, "installed")); err != nil || got != bin {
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

// The file keeps what PATH led to, so the installer says it, also with --write.
func TestWindowsHooksSayWhatPathLedTo(t *testing.T) {
	root, _ := windowsHookProject(t)
	npm := filepath.Join(root, "npm")
	native := npmVecnet(t, npm)
	env := map[string]string{"HOME": filepath.Join(root, "home"), "PATH": npm}
	for _, goos := range []string{"windows", "linux", "darwin"} {
		setHookInstallOS(t, goos)
		for _, client := range []string{"pi", "claude", "codex"} {
			for _, bin := range []string{"", "vecnet", native} {
				path := filepath.Join(t.TempDir(), "hooks.ts")
				for _, write := range [][]string{nil, {"--write"}} {
					args := append([]string{"--client", client, "--settings", path}, write...)
					if client != "codex" {
						args = append(args, "--profile", "p")
					}
					if bin != "" {
						args = append(args, "--bin", bin)
					}
					var stdout, stderr bytes.Buffer
					a := &app{ctx: context.Background(), stdout: &stdout, stderr: &stderr, getenv: func(k string) string { return env[k] }}
					if err := a.cmdHookInstall(args); err != nil {
						t.Fatalf("%s %q: %v", goos, args, err)
					}
					want := 0
					if goos == "windows" && bin != native {
						want = 1
					}
					if got := strings.Count(stderr.String(), "using "+native+", found through PATH\n"); got != want || strings.Count(stderr.String(), "found through PATH") != want || strings.Contains(stdout.String(), "found through PATH") {
						t.Errorf("%s %q says it %d times, want %d\n%s%s", goos, args, got, want, stderr.String(), stdout.String())
					}
				}
			}
		}
	}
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

// hookPrograms are the programs of all vecnet handlers in a settings file.
func hookPrograms(t *testing.T, raw []byte) []string {
	t.Helper()
	var file struct{ Hooks map[string][]hookGroup }
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
	var programs []string
	for _, groups := range file.Hooks {
		for _, group := range groups {
			for _, handler := range group.Hooks {
				programs = append(programs, codexHookBinary(handler.Command))
			}
		}
	}
	return programs
}

func TestWindowsSettingsNameAnAbsoluteProgram(t *testing.T) {
	root, _ := windowsHookProject(t)
	npm, renamed, empty := filepath.Join(root, "npm"), filepath.Join(root, "renamed"), filepath.Join(root, "empty")
	native, dev := npmVecnet(t, npm), filepath.Join(renamed, "vecnet-dev.exe")
	hookBinFile(t, dev)
	moved := func(name string) string { return filepath.Join(root, "moved", name) }
	for _, client := range []string{"claude", "codex"} {
		for _, tc := range []struct{ bin, old, search, want string }{
			{"", "vecnet", npm, native},
			{"vecnet", "vecnet.exe", npm, native},
			{"vecnet", "vecnet.cmd", npm, native},
			{"vecnet-dev", "vecnet-dev", renamed, dev},
			{"vecnet-dev.exe", "vecnet-dev", renamed, dev},
			{dev, "vecnet-dev.exe", empty, dev},
			{"", "VECNET", npm, native},
			{"", moved("VECNET.exe"), npm, native},
			{"", moved("vecnet.cmd"), npm, native},
			{"", moved("Vecnet.BAT"), npm, native},
			{"", moved("vecnet"), npm, native},
			{"", moved("Vecnet.ps1"), npm, native},
			{"", `.\vecnet.exe`, npm, native},
			{"VECNET", moved("vecnet.exe"), npm, native},
			{"vecnet-dev", `.\vecnet-dev.exe`, renamed, dev},
			{"vecnet-dev", "tools/vecnet-dev", renamed, dev},
			{"vecnet-dev", moved("vecnet-dev.exe"), renamed, dev},
			{"vecnet-dev", moved("Vecnet-Dev.cmd"), renamed, dev},
		} {
			t.Run(client+" "+filepath.Base(tc.bin)+" over "+strings.TrimPrefix(tc.old, root), func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "sub", "hooks.json")
				args := []string{"--client", client, "--settings", path}
				if client == "claude" {
					args = append(args, "--profile", "p")
				}
				if tc.bin != "" {
					args = append(args, "--bin", tc.bin)
				}
				if tc.search != empty {
					_, preview := windowsHookInstall(root, []string{empty}, args...)
					requireHookRefusal(t, preview, path, nil)
					_, write := windowsHookInstall(root, []string{empty}, append(args, "--write")...)
					requireHookRefusal(t, write, path, nil)
					if preview.Error() != write.Error() {
						t.Errorf("the preview says %q, --write says %q", preview, write)
					}
					if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
						t.Errorf("a refused installation made %s", filepath.Dir(path))
					}
				}
				// What an earlier version wrote.
				old, _, err := mergeHooks(nil, tc.old, "p", false, "", claudeHookEvents)
				if client == "codex" {
					old, _, err = mergeCodexHooks(nil, tc.old)
				}
				if err != nil {
					t.Fatal(err)
				}
				hookBinFile(t, path)
				if err := os.WriteFile(path, old, 0600); err != nil {
					t.Fatal(err)
				}
				if said, err := windowsHookInstall(root, []string{tc.search}, args...); err != nil || !strings.Contains(said, filepath.Base(tc.want)) {
					t.Fatalf("preview: %v\n%s", err, said)
				}
				if said, err := windowsHookInstall(root, []string{tc.search}, append(args, "--write")...); err != nil {
					t.Fatalf("%v\n%s", err, said)
				}
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if got := hookPrograms(t, raw); !slices.Equal(got, []string{tc.want, tc.want, tc.want}) {
					t.Fatalf("hooks call %q, want only %s", got, tc.want)
				}
			})
		}
	}
}

// Windows drops a dot or a space at the end, and the next installation has to know
// the handlers as its own.
func TestWindowsHooksDropWhatWindowsDrops(t *testing.T) {
	root, _ := windowsHookProject(t)
	installed := filepath.Join(root, "installed", "vecnet.exe")
	hookBinFile(t, installed)
	for _, client := range []string{"claude", "codex"} {
		for _, end := range []string{".", " ", ". ."} {
			path := filepath.Join(t.TempDir(), "hooks.json")
			args := []string{"--client", client, "--settings", path, "--write"}
			if client == "claude" {
				args = append(args, "--profile", "p")
			}
			for _, more := range [][]string{{"--bin", installed + end}, nil} {
				if said, err := windowsHookInstall(root, []string{filepath.Dir(installed)}, append(args, more...)...); err != nil {
					t.Fatalf("%v\n%s", err, said)
				}
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if got := hookPrograms(t, raw); !slices.Equal(got, []string{installed, installed, installed}) {
					t.Errorf("%s with %q at the end, then %q: hooks call %q, want only %s", client, end, more, got, installed)
				}
			}
		}
	}
}

// A file with hooks of a program of another name keeps them.
func TestWindowsSettingsKeepOtherPrograms(t *testing.T) {
	setHookInstallOS(t, "windows")
	old, _, err := mergeHooks(nil, "other", "p", false, "", claudeHookEvents)
	if err != nil {
		t.Fatal(err)
	}
	bin, err := filepath.Abs("vecnet.exe")
	if err != nil {
		t.Fatal(err)
	}
	raw, _, err := mergeHooks(old, bin, "p", false, "", claudeHookEvents)
	if err != nil {
		t.Fatal(err)
	}
	if got := hookPrograms(t, raw); len(got) != 6 || !slices.Contains(got, "other") {
		t.Fatalf("hooks call %q", got)
	}
}

func TestWindowsMCPServerIsAnAbsoluteProgram(t *testing.T) {
	root, _ := windowsHookProject(t)
	npm, empty, tools, log := filepath.Join(root, "npm"), filepath.Join(root, "empty"), filepath.Join(root, "tools"), filepath.Join(root, "claude.log")
	native := npmVecnet(t, npm)
	if err := os.MkdirAll(tools, 0700); err != nil {
		t.Fatal(err)
	}
	cliFixtureProgram(t, tools, "claude", "#!/bin/sh\nprintf 'argv=%s\\n' \"$*\" >> '"+log+"'\n", cliFixtureProgramSpec{Kind: "claude", Log: log})
	t.Setenv("PATH", tools)
	path := filepath.Join(root, "settings.json")
	args := []string{"--profile", "p", "--mcp", "--settings", path}
	_, err := windowsHookInstall(root, []string{empty}, append(args, "--write")...)
	requireHookRefusal(t, err, path, nil)
	if raw, err := os.ReadFile(log); !os.IsNotExist(err) {
		t.Fatalf("a refused installation ran claude: %s %v", raw, err)
	}
	if said, err := windowsHookInstall(root, []string{npm}, args...); err != nil || !strings.Contains(said, " vecnet-p -- "+hookShellWord(native)+" --net p mcp\n") {
		t.Fatalf("preview: %v\n%s", err, said)
	}
	if said, err := windowsHookInstall(root, []string{npm}, append(args, "--write")...); err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	if raw, err := os.ReadFile(log); err != nil || !strings.Contains(string(raw), "argv=mcp add --scope local vecnet-p -- "+native+" --net p mcp\n") {
		t.Fatalf("claude ran with %s %v", raw, err)
	}
}

// npm's vecnet.cmd runs a bare node, which can be planted too, and Windows can take it
// for the vecnet beside it. pi can start neither.
func TestWindowsHooksNameOnlyAnExe(t *testing.T) {
	root, _ := windowsHookProject(t)
	npm, tools, log := filepath.Join(root, "npm"), filepath.Join(root, "tools"), filepath.Join(root, "claude.log")
	native, other := npmVecnet(t, npm), filepath.Join(root, "other")
	for _, name := range []string{"vecnet.BAT", "tool", "vecnet"} {
		hookBinFile(t, filepath.Join(other, name))
	}
	if err := os.MkdirAll(tools, 0700); err != nil {
		t.Fatal(err)
	}
	cliFixtureProgram(t, tools, "claude", "#!/bin/sh\nprintf 'argv=%s\\n' \"$*\" >> '"+log+"'\n", cliFixtureProgramSpec{Kind: "claude", Log: log})
	t.Setenv("PATH", tools)
	for _, client := range [][]string{{"pi", "--profile", "p"}, {"claude", "--profile", "p"}, {"claude", "--profile", "p", "--mcp"}, {"codex"}} {
		t.Run(strings.Join(client, " "), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sub", "hooks.ts")
			if client[0] == "pi" { // which needs the directory
				hookBinFile(t, filepath.Join(filepath.Dir(path), "other"))
			}
			install := func(bin string, more ...string) (string, error) {
				return windowsHookInstall(root, []string{npm}, append(append([]string{"--client"}, client...), append(more, "--settings", path, "--bin", bin)...)...)
			}
			for _, name := range []string{"vecnet.BAT", "tool", "vecnet"} {
				_, preview := install(filepath.Join(other, name))
				requireHookRefusal(t, preview, path, nil)
				_, write := install(filepath.Join(other, name), "--write")
				requireHookRefusal(t, write, path, nil)
				if preview.Error() != write.Error() {
					t.Errorf("the preview says %q, --write says %q", preview, write)
				}
				if raw, err := os.ReadFile(log); !os.IsNotExist(err) {
					t.Fatalf("a refused installation ran claude: %s %v", raw, err)
				}
			}
			for _, name := range []string{"vecnet.CMD", "vecnet", "vecnet.ps1"} {
				for _, more := range [][]string{nil, {"--write"}} {
					if said, err := install(filepath.Join(npm, name), more...); err != nil || !strings.Contains(said, "using "+native+",") {
						t.Fatalf("%s %q: %v\n%s", name, more, err, said)
					}
				}
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				quoted, err := json.Marshal(native)
				if err != nil {
					t.Fatal(err)
				}
				if client[0] == "pi" && !bytes.Contains(raw, append([]byte(`"bin": `), quoted...)) {
					t.Errorf("%s: the extension does not name %s\n%s", name, native, raw)
				}
				if client[0] != "pi" {
					if got := hookPrograms(t, raw); !slices.Equal(got, []string{native, native, native}) {
						t.Errorf("%s: hooks call %q, want only %s", name, got, native)
					}
				}
				if slices.Contains(client, "--mcp") {
					if raw, err := os.ReadFile(log); err != nil || !strings.Contains(string(raw), " vecnet-p -- "+native+" --net p mcp\n") {
						t.Errorf("%s: claude ran with %s %v", name, raw, err)
					}
					if err := os.Remove(log); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// Repair calls the installer below `hook install`. The test binary is not called
// vecnet, so it asks for the bare name.
func TestWindowsRepairNamesAnAbsoluteProgram(t *testing.T) {
	root, _ := windowsHookProject(t)
	native := npmVecnet(t, filepath.Join(root, "npm"))
	a, project, _ := localRegistryFixture(t)
	search, getenv := filepath.Join(root, "empty"), a.getenv
	a.getenv = func(k string) string {
		if k == "PATH" {
			return search
		}
		return getenv(k)
	}
	path := localPolicyHook(t, a, project, "0.2.9")
	if err := a.repairLocalProjects(); err == nil || !strings.Contains(err.Error(), "npm install -g vecnet") {
		t.Fatalf("repair without an installed vecnet: %v", err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != localPolicyHooks {
		t.Fatalf("a refused repair changed the hooks: %s %v", raw, err)
	}
	if _, err := os.Stat(path + ".vecnet.lock"); !os.IsNotExist(err) {
		t.Errorf("a refused repair left a lock: %v", err)
	}
	search = filepath.Join(root, "npm")
	if err := a.repairLocalProjects(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := hookPrograms(t, raw); !slices.Equal(got, []string{native, native, native}) {
		t.Fatalf("hooks call %q, want only %s", got, native)
	}
}

// Nobody reads a warning of repair, so it leaves out a build that will disappear.
func TestWindowsRepairSkipsAProgramInAWorktree(t *testing.T) {
	root, _ := windowsHookProject(t)
	worktree, npm := filepath.Join(root, ".worktrees", "x"), filepath.Join(root, "npm")
	hookBinFile(t, filepath.Join(worktree, "vecnet.exe"))
	native := npmVecnet(t, npm)
	a, project, _ := localRegistryFixture(t)
	search, getenv := worktree, a.getenv
	a.getenv = func(k string) string {
		if k == "PATH" {
			return search
		}
		return getenv(k)
	}
	path := localPolicyHook(t, a, project, "0.2.9")
	if err := a.repairLocalProjects(); err == nil || !strings.Contains(err.Error(), "npm install -g vecnet") {
		t.Errorf("repair with only a build in a worktree: %v", err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != localPolicyHooks {
		t.Fatalf("a refused repair changed the hooks: %s %v", raw, err)
	}
	// Nor does it take a program of the project whose hooks it repairs.
	hookBinFile(t, filepath.Join(project, "vecnet.exe"))
	elsewhere := filepath.Join(root, "elsewhere")
	if err := os.Mkdir(elsewhere, 0700); err != nil {
		t.Fatal(err)
	}
	cliFixtureChdir(t, elsewhere)
	search += ";" + project + ";" + npm
	if err := a.repairLocalProjects(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := hookPrograms(t, raw); !slices.Equal(got, []string{native, native, native}) {
		t.Fatalf("hooks call %q, want only %s", got, native)
	}
}

// The background repair does not know in which project the command ran that started
// it. That one is in the inventory, and its program must not get into other hooks.
func TestWindowsRepairSkipsProgramsOfEveryProject(t *testing.T) {
	windowsHookProject(t)
	a, one, home := localRegistryFixture(t)
	two := filepath.Join(filepath.Dir(one), "two")
	planted := filepath.Join(two, "tools", "vecnet.exe")
	hookBinFile(t, planted)
	if err := cliFixtureMkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	prefix := filepath.Join(home, "AppData", "Roaming", "npm")
	native, getenv := npmVecnet(t, prefix), a.getenv
	a.getenv = func(k string) string {
		if k == "PATH" {
			return filepath.Dir(planted) + ";" + prefix
		}
		return getenv(k)
	}
	top := filepath.VolumeName(one) + string(filepath.Separator)
	inTwo, atHome, atTop := *a, *a, *a
	inTwo.localProjectRoot, atHome.localProjectRoot, atTop.localProjectRoot = two, home, top
	user := a.userCodexHooks()
	if err := cliFixtureMkdirAll(filepath.Dir(user), 0700); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureWriteFile(user, []byte(localPolicyHooks), 0600); err != nil {
		t.Fatal(err)
	}
	localPolicyRegister(t, a, user, "0.2.8")
	files := []string{user, localPolicyHook(t, a, one, "0.2.8"), localPolicyHook(t, &inTwo, two, "0.2.8")}
	localPolicyObserve(t, &atHome) // Programs are installed below these two.
	localPolicyObserve(t, &atTop)
	localPolicyVersion(t, "0.2.9")
	cliFixtureChdir(t, top)
	if err := localPolicyBackground(t, a); err != nil {
		t.Fatal(err)
	}
	for _, path := range files {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := hookPrograms(t, raw); !slices.Equal(got, []string{native, native, native}) {
			t.Errorf("hooks in %s call %q, want only %s", path, got, native)
		}
	}
	a.stderr = io.Discard
	// Saved setup runs in the background too. Who installs hooks sees what they call.
	for _, saved := range []bool{true, false} {
		a.localEnrollmentRetry = saved
		want := map[bool]string{true: native, false: planted}[saved]
		if got, err := a.hookBin("vecnet", files[1], saved); err != nil || got != want {
			t.Errorf("saved setup %t: got %q %v, want %s", saved, got, err, want)
		}
	}
	search, atHomeItself := a.getenv, filepath.Join(home, "vecnet.exe")
	hookBinFile(t, atHomeItself)
	a.getenv = func(k string) string {
		if k == "PATH" {
			return home
		}
		return search(k)
	}
	if got, err := a.hookBin("vecnet", files[1], true); err != nil || got != atHomeItself {
		t.Errorf("the user's own directory counts as a project: %q %v", got, err)
	}
	a.getenv = search
	if err := os.WriteFile(localRegistryInventory(home), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := a.hookBin("vecnet", files[1], true); err != nil || got != planted {
		t.Errorf("without a readable inventory: %q %v, want %s", got, err, planted)
	}
}

// A link on PATH is as dead as the build that it leads to.
func TestWindowsRepairSkipsALinkToAWorktree(t *testing.T) {
	root, _ := windowsHookProject(t)
	built, links, npm := filepath.Join(root, ".worktrees", "x", "vecnet.exe"), filepath.Join(root, "links"), filepath.Join(root, "npm")
	hookBinFile(t, built)
	hookBinFile(t, filepath.Join(links, "other"))
	native := npmVecnet(t, npm)
	link := filepath.Join(links, "vecnet.exe")
	if err := os.Symlink(built, link); err != nil || !hookRegularFile(link) {
		if runtime.GOOS == "windows" {
			t.Skip("links do not work here:", err)
		}
		t.Fatal(err)
	}
	var said bytes.Buffer
	env := map[string]string{"HOME": filepath.Join(root, "home"), "PATH": links + ";" + npm}
	a := &app{stderr: &said, getenv: func(k string) string { return env[k] }}
	if got, err := a.hookBin("vecnet", "", true); err != nil || got != native || said.Len() != 0 {
		t.Errorf("unattended: %q %v, want %s\n%s", got, err, native, said.String())
	}
	if got, err := a.hookBin("vecnet", "", false); err != nil || got != link || strings.Count(said.String(), worktreeBinWarning) != 1 {
		t.Errorf("on request: %q %v, want %s and a warning\n%s", got, err, link, said.String())
	}
}

// The background repair starts in the root of a drive. Programs elsewhere on that
// drive are not planted because of it. They can be if the hooks are for the root.
func TestWindowsHooksTakeProgramsBelowTheRootOfADrive(t *testing.T) {
	root, project := windowsHookProject(t)
	installed := filepath.Join(root, "installed", "vecnet.exe")
	hookBinFile(t, installed)
	t.Setenv("PATH", t.TempDir()) // Without git.
	top := filepath.VolumeName(root) + string(filepath.Separator)
	ofProject, ofUser := filepath.Join(project, ".codex", "hooks.json"), filepath.Join(root, "home", ".codex", "hooks.json")
	inTop := root // or what is above it, directly in the root
	for filepath.Dir(inTop) != top {
		inTop = filepath.Dir(inTop)
	}
	link := filepath.Join(root, "link")
	linked := os.Symlink(inTop, link) == nil && hookSamePath(link, inTop) // Windows can refuse it.
	for _, tc := range []struct {
		name, cwd, target, session, saved string
		refused                           bool
	}{
		{"file of a project", top, ofProject, "", "", false},
		{"file of the user", top, ofUser, "", "", false},
		{"file of a project for its session", top, ofProject, project, project, false},
		{"default file", top, "", "", "", true},
		{"file for Claude Code in the root", top, filepath.Join(top, ".claude", "settings.local.json"), "", "", true},
		{"file for Codex in the root", top, filepath.Join(top, ".codex", "hooks.json"), "", "", true},
		{"file for pi in the root", top, filepath.Join(top, ".pi", "extensions", "x.ts"), "", "", true},
		{"another file in the root", top, filepath.Join(top, "x.ts"), "", "", true},
		{"link into the root", top, link, "", "", linked},
		{"file in the root from elsewhere", project, filepath.Join(top, ".codex", "hooks.json"), "", "", true},
		{"session in the root", project, ofProject, top, "", true},
		{"saved project in the root", project, ofProject, "", top, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cliFixtureChdir(t, tc.cwd)
			env := map[string]string{"PATH": filepath.Dir(installed), "CLAUDE_PROJECT_DIR": tc.session} // The user's own directory is on another drive.
			a := &app{stderr: io.Discard, localProjectRoot: tc.saved, getenv: func(k string) string { return env[k] }}
			got, err := a.hookBin("vecnet", tc.target, false)
			if !tc.refused {
				if err != nil || got != installed {
					t.Fatalf("got %q %v, want %s", got, err, installed)
				}
				return
			}
			var refused *refusedError
			if !errors.As(err, &refused) || got != "" || !strings.Contains(err.Error(), "--bin") {
				t.Fatalf("got %q %v, want a refusal", got, err)
			}
		})
	}
	cliFixtureChdir(t, top)
	a := &app{getenv: func(string) string { return "" }}
	planted := a.hookProjectPrograms(ofProject, false)
	for dir, want := range map[string]bool{top: true, filepath.Join(project, "tools"): true, filepath.Join(root, "installed"): false} {
		if got := planted(dir, filepath.Join(dir, "vecnet.exe")); got != want {
			t.Errorf("a program in %s is the project's: %t", dir, got)
		}
	}
	// All clients write their default file into the root, and pi's global one elsewhere.
	for _, tc := range []struct {
		args    []string
		refused bool
	}{
		{[]string{"pi"}, true},
		{[]string{"claude"}, true},
		{[]string{"codex"}, true},
		{[]string{"pi", "--global"}, false},
		{[]string{"claude", "--settings", ofUser}, false},
		// Claude Code runs the MCP server in sessions in the root.
		{[]string{"claude", "--settings", ofUser, "--mcp"}, true},
		{[]string{"claude", "--settings", ofUser, "--mcp", "--settings-only"}, false},
	} {
		env := map[string]string{"PATH": filepath.Dir(installed), "PI_CODING_AGENT_DIR": filepath.Join(root, "agent")}
		a := &app{ctx: context.Background(), stdout: io.Discard, stderr: io.Discard, getenv: func(k string) string { return env[k] }}
		args := append([]string{"--client"}, tc.args...)
		if tc.args[0] != "codex" {
			args = append(args, "--profile", "p")
		}
		var refused *refusedError
		if err := a.cmdHookInstall(args); !tc.refused && err != nil || tc.refused && !errors.As(err, &refused) {
			t.Errorf("%q: %v", tc.args, err)
		}
	}
}

func TestWindowsHooksWarnOfAProgramInAWorktree(t *testing.T) {
	root, _ := windowsHookProject(t)
	dir := filepath.Join(root, ".worktrees", "x")
	hookBinFile(t, filepath.Join(dir, "vecnet.exe"))
	for _, client := range []string{"pi", "claude", "codex"} {
		args := []string{"--client", client, "--settings", filepath.Join(root, "hooks.ts")}
		if client != "codex" {
			args = append(args, "--profile", "p")
		}
		if said, err := windowsHookInstall(root, []string{dir}, args...); err != nil || strings.Count(said, worktreeBinWarning) != 1 {
			t.Errorf("%s: %v\n%s", client, err, said)
		}
	}
}

// Handlers of one program that an earlier version left side by side are counted once.
func TestWindowsBackupOfOneProgramByTwoNames(t *testing.T) {
	setHookInstallOS(t, "linux")
	var raw []byte
	for _, bin := range []string{"vecnet-dev", filepath.Join(t.TempDir(), "vecnet-dev.exe"), "tools/Vecnet-Dev.exe", "VECNET", "vecnet"} {
		var err error
		if raw, _, err = mergeCodexHooks(raw, bin); err != nil {
			t.Fatal(err)
		}
	}
	if got := hookPrograms(t, raw); len(got) != 15 {
		t.Fatalf("hooks call %q", got)
	}
	for _, goos := range []string{"linux", "windows"} {
		setHookInstallOS(t, goos)
		if got := codexHookWorth(raw); got != 1 {
			t.Errorf("%s: worth %d, want 1", goos, got)
		}
		if got := codexHookWorth([]byte(strings.Replace(string(raw), "{", `{"mine":1,`, 1))); got != 2 {
			t.Errorf("%s: worth %d with a key of the user, want 2", goos, got)
		}
	}
}

// The user's own file outlives a backup of one program under two names. That one is
// a risk only while it is the older: the first of equal worth is kept.
func TestWindowsBackupOfTheUserOutlivesOneProgramByTwoNames(t *testing.T) {
	for _, userFirst := range []bool{false, true} {
		setHookInstallOS(t, "linux") // Windows would replace the first name.
		dir := t.TempDir()
		names, _, err := mergeCodexHooks(nil, "vecnet-dev")
		if err != nil {
			t.Fatal(err)
		}
		if names, _, err = mergeCodexHooks(names, filepath.Join(dir, "vecnet-dev.exe")); err != nil {
			t.Fatal(err)
		}
		if got := hookPrograms(t, names); len(got) != 6 {
			t.Fatalf("hooks call %q", got)
		}
		setHookInstallOS(t, "windows")
		starts := []string{string(names), hookBackupUserFile}
		if userFirst {
			slices.Reverse(starts)
		}
		path := hookBackupChain(t, starts[0])
		for i := range 8 {
			if i == 1 {
				if err := os.WriteFile(path, []byte(starts[i]), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if _, _, err := migrationRun(t, "--settings", path, "--write", "--bin", filepath.Join(dir, fmt.Sprint(i), "vecnet.exe")); err != nil {
				t.Fatal(err)
			}
		}
		var kept []string
		for _, backup := range hookBackups(t, migrationHome(path)) {
			kept = append(kept, hookBackupPreimage(t, backup))
		}
		if len(kept) != 5 || kept[0] != hookBackupUserFile {
			t.Errorf("user first %t: the backups hold %q", userFirst, kept)
		}
	}
}

// Hooks that a person copies from the guide run in the shell of the client, and
// the installer knows them as its own. CI's Go jobs have the files directly in
// docs, not docs/connectors.
func TestDocumentedWindowsHooksAreTheInstalledForm(t *testing.T) {
	const bin = `C:\path\to\vecnet.exe`
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "WINDOWS.md"))
	if err != nil {
		t.Fatal(err)
	}
	rest := string(raw)
	for _, want := range []string{
		hookCommand(bin, "P", "user-prompt", false, ""),
		"& '" + bin + "' hook --client codex --event user-prompt", // as codexHookWord on Windows
	} {
		_, rest, _ = strings.Cut(rest, "`\"command\": ")
		quoted, _, _ := strings.Cut(rest, "`")
		var command string
		if err := json.Unmarshal([]byte(quoted), &command); err != nil || command != want {
			t.Errorf("the guide shows %s (%v), want the command %s", quoted, err, want)
		}
	}
}

// A rollback names no program, so it needs none.
func TestWindowsHookRollbackNeedsNoProgram(t *testing.T) {
	root, _ := windowsHookProject(t)
	npm, path := filepath.Join(root, "npm"), filepath.Join(root, "hooks.json")
	npmVecnet(t, npm)
	before := []byte("{\"mine\": true}\n")
	if err := os.WriteFile(path, before, 0600); err != nil {
		t.Fatal(err)
	}
	said, err := windowsHookInstall(root, []string{npm}, "--client", "codex", "--settings", path, "--write")
	if err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	_, rest, _ := strings.Cut(said, "backup ")
	backup, _, found := strings.Cut(rest, "; rollback: ")
	if !found {
		t.Fatalf("no backup in %s", said)
	}
	if said, err := windowsHookInstall(root, nil, "--client", "codex", "--settings", path, "--rollback", backup, "--write"); err != nil {
		t.Fatalf("%v\n%s", err, said)
	}
	if raw, err := os.ReadFile(path); err != nil || !bytes.Equal(raw, before) {
		t.Fatalf("rolled back to %s %v", raw, err)
	}
}

// Saved setup leaves working or rolled back hooks alone, and needs no program for that.
func TestWindowsSavedSetupLeavesHooksWithoutAProgram(t *testing.T) {
	for _, rolledBack := range []bool{false, true} {
		root, _ := windowsHookProject(t)
		path, installed := filepath.Join(root, "hooks.json"), filepath.Join(root, "installed", "vecnet.exe")
		hookBinFile(t, installed)
		if said, err := windowsHookInstall(root, nil, "--client", "codex", "--bin", installed, "--settings", path, "--write"); err != nil {
			t.Fatalf("%v\n%s", err, said)
		}
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var said bytes.Buffer
		home := filepath.Join(root, "home")
		a := &app{ctx: context.Background(), stdout: &said, stderr: &said, localEnrollmentRetry: true, getenv: func(k string) string {
			return map[string]string{"HOME": home}[k]
		}}
		if rolledBack {
			target, err := hookTarget(path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.markCodexHookRollback(target); err != nil {
				t.Fatal(err)
			}
		}
		previous := localExecutable
		localExecutable = func() (string, error) { return filepath.Join(root, "temp", platform.Exe("vecnet")), nil }
		for _, write := range [][]string{nil, {"--write"}} {
			if err := a.cmdHookInstall(append([]string{"--client", "codex", "--settings", path}, write...)); err != nil {
				t.Errorf("rolled back %t, %q: %v\n%s", rolledBack, write, err, said.String())
			}
		}
		localExecutable = previous
		if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, before) {
			t.Errorf("rolled back %t: hooks changed: %s %v", rolledBack, after, err)
		}
	}
}

// savedSetupByATemporaryCopy runs saved setup for the project as npx would, from a
// copy that will disappear.
func savedSetupByATemporaryCopy(t *testing.T, root string) (setup func(search string) localSetupResult) {
	t.Helper()
	previous := localExecutable
	localExecutable = func() (string, error) { return filepath.Join(root, "temp", platform.Exe("vecnet")), nil }
	t.Cleanup(func() { localExecutable = previous })
	f := newBindFixture(t)
	if err := cliFixtureChmod(f.env["HOME"], 0700); err != nil {
		t.Fatal(err)
	}
	f.now = time.Now().UTC()
	f.env["CODEX_THREAD_ID"] = bindT1
	f.bind("p", bindT1)
	writeSetupStatus(t, f)
	a := &app{ctx: context.Background(), stdout: io.Discard, stderr: io.Discard, getenv: func(k string) string { return f.env[k] }, localRuntime: func(context.Context) error { return nil }}
	intent := prepareEnrollmentFixture(t, a, "p")
	commitEnrollmentFixture(t, a, intent, "peer_A")
	return func(search string) localSetupResult {
		f.env["PATH"] = search
		return a.reconcileLocalEnrollment(*intent)
	}
}

// oldCodexHooks writes the hooks of an earlier version that call bin.
func oldCodexHooks(t *testing.T, path, bin string) []byte {
	t.Helper()
	raw, _, err := mergeCodexHooks(nil, bin)
	if err != nil {
		t.Fatal(err)
	}
	hookBinFile(t, path)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	return raw
}

// Saved setup looks for the installed program, also where hooks of an earlier
// version call vecnet by its name.
func TestWindowsSavedSetupNamesTheInstalledProgram(t *testing.T) {
	localSetupPlainDirectoryGit(t)
	for _, old := range []string{"", "vecnet", "vecnet.exe", "tools/vecnet.exe", "npm's vecnet.cmd", "npm's vecnet", "npm's vecnet.ps1"} {
		t.Run("over "+old, func(t *testing.T) {
			root, project := windowsHookProject(t)
			native := npmVecnet(t, filepath.Join(root, "npm"))
			built := filepath.Join(root, ".worktrees", "x") // Nobody reads a warning of saved setup.
			hookBinFile(t, filepath.Join(built, "vecnet.exe"))
			if name, ofNPM := strings.CutPrefix(old, "npm's "); ofNPM {
				old = filepath.Join(root, "npm", name)
			}
			setup := savedSetupByATemporaryCopy(t, root)
			path := filepath.Join(project, ".codex", "hooks.json")
			var before []byte
			if old != "" {
				before = oldCodexHooks(t, path, old)
			}
			if got := setup(built); got.State != "pending" || !strings.Contains(got.Reason, "npm install -g vecnet") {
				t.Errorf("without an installed vecnet: %#v", got)
			}
			if after, err := os.ReadFile(path); old == "" && !os.IsNotExist(err) || !bytes.Equal(after, before) {
				t.Fatalf("a refused setup wrote hooks: %s %v", after, err)
			}
			if got := setup(built + ";" + filepath.Join(root, "npm")); got.State != "ready" || got.Reason != "" {
				t.Fatalf("with an installed vecnet: %#v", got)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := hookPrograms(t, raw); !slices.Equal(got, []string{native, native, native}) {
				t.Fatalf("hooks call %q, want only %s", got, native)
			}
		})
	}
}

// Elsewhere a name means vecnet from PATH, and such hooks work.
func TestSavedSetupLeavesABareNameElsewhere(t *testing.T) {
	localSetupPlainDirectoryGit(t)
	root, project := windowsHookProject(t)
	hookBinFile(t, filepath.Join(root, "installed", platform.Exe("vecnet")))
	setup := savedSetupByATemporaryCopy(t, root)
	path := filepath.Join(project, ".codex", "hooks.json")
	before := oldCodexHooks(t, path, "vecnet")
	for _, goos := range []string{"linux", "darwin"} {
		setHookInstallOS(t, goos)
		if got := setup(filepath.Join(root, "installed")); got.State != "ready" || got.Reason != "" {
			t.Errorf("%s: %#v", goos, got)
		}
		if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, before) {
			t.Errorf("%s: hooks changed: %s %v", goos, after, err)
		}
	}
}

func TestWindowsHooksOfNoExeDoNotWork(t *testing.T) {
	dir := t.TempDir()
	for _, goos := range []string{"linux", "windows"} {
		setHookInstallOS(t, goos)
		for _, name := range []string{"vecnet.exe", "vecnet.cmd", "vecnet.ps1", "vecnet"} {
			bin, works := filepath.Join(dir, name), goos != "windows" || name == "vecnet.exe"
			hookBinFile(t, bin)
			raw, _, err := mergeCodexHooks(nil, bin)
			if err != nil {
				t.Fatal(err)
			}
			if got := codexHooksWork(raw, bin); got != works {
				t.Errorf("%s: hooks of %s work: %t", goos, bin, got)
			}
			// Another copy keeps its hooks only while they work.
			if got := codexHooksOfOtherCopy(raw, filepath.Join(filepath.Dir(bin), "other")); goos == "windows" && got != works {
				t.Errorf("%s: hooks of %s are left to it: %t", goos, bin, got)
			}
		}
	}
}

// Hooks that call vecnet by its name are not left alone for the build that wrote
// them, and a copy that will disappear asks for the installed one.
func TestWindowsBareHooksDoNotWork(t *testing.T) {
	localPolicyVersion(t, "0.2.8")
	a, project, _ := localRegistryFixture(t)
	path := localPolicyHook(t, a, project, "0.2.9")
	temporary := filepath.Join(t.TempDir(), platform.Exe("vecnet"))
	previous := localExecutable
	t.Cleanup(func() { localExecutable = previous })
	for _, goos := range []string{"linux", "darwin", "windows"} {
		setHookInstallOS(t, goos)
		works := goos != "windows"
		localExecutable = previous
		if got := a.enrollmentKeepsHooks(path, localBinary()); got != works {
			t.Errorf("%s: saved setup keeps hooks of a newer version: %t", goos, got)
		}
		localExecutable = func() (string, error) { return temporary, nil }
		if got := a.enrollmentKeepsHooks(path, localBinary()); got != works {
			t.Errorf("%s: saved setup by a temporary copy keeps hooks: %t", goos, got)
		}
		if err := a.repairLocalProjects(); works && err != nil || !works && (err == nil || !strings.Contains(err.Error(), "run `vecnet repair` with the installed CLI")) {
			t.Errorf("%s: repair by a temporary copy: %v", goos, err)
		}
		if raw, err := os.ReadFile(path); err != nil || string(raw) != localPolicyHooks {
			t.Fatalf("%s: hooks changed: %s %v", goos, raw, err)
		}
	}
}
