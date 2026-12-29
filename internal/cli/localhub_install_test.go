//go:build linux

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/buildinfo"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localconfig"
	"github.com/XertroV/vecnet/internal/localhub"
	"github.com/XertroV/vecnet/internal/selfupdate"
)

// settingsFixtures are settings files as people have them; nil is no file.
func settingsFixtures(t *testing.T) map[string]any {
	t.Helper()
	all := map[string]any{
		"compact":          `{"env":{"API_KEY":"` + secret + `"},"hooks":{"Stop":[{"hooks":[{"type":"command","command":"mine"}]}]}}`,
		"CRLF":             "{\r\n  \"env\": {\r\n    \"a\": \"b\"\r\n  },\r\n  \"hooks\": {\r\n    \"Stop\": []\r\n  }\r\n}\r\n",
		"no final newline": "{\n  \"env\": {}\n}",
		"empty array":      `{"hooks": {"SessionStart": [], "Stop": [ ]}}`,
		"empty hooks":      "{\n  \"hooks\": {}\n}\n",
		"{}":               "{}",
		"empty file":       "",
		"line break":       "\n",
		"white space":      " \r\n\t\r\n",
		"no file":          nil,
	}
	files, err := filepath.Glob("testdata/settings/*.json")
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		all[file] = string(raw)
	}
	return all
}

// claudeEntries are the handlers of vecnet local in a settings file, each as
// "event matcher handler".
func claudeEntries(t *testing.T, settings any) (ours []string) {
	t.Helper()
	text, _ := settings.(string)
	var all struct {
		Hooks map[string][]struct {
			Matcher string
			Hooks   []json.RawMessage
		}
	}
	if err := json.Unmarshal([]byte(text), &all); err != nil {
		t.Fatalf("%v: %q", err, text)
	}
	for event, groups := range all.Hooks {
		for _, group := range groups {
			for _, handler := range group.Hooks {
				if strings.Contains(string(handler), "vecnet local ") {
					ours = append(ours, event+" "+group.Matcher+" "+string(handler))
				}
			}
		}
	}
	slices.Sort(ours)
	return ours
}

func wantClaudeEntries(t *testing.T, settings any, bin string) {
	t.Helper()
	const answer, waiter = `","timeout":5}`, ` local waiter --client claude; [ $? -eq 42 ] && exit 2; exit 0","async":true,"asyncRewake":true,"timeout":604800}`
	start := `{"type":"command","command":"` + bin
	want := []string{
		"PostToolUse * " + start + " local hook --client claude --event tool || exit 0" + answer,
		"SessionStart  " + start + " local hook --client claude --event session-start || exit 0" + answer,
		"SessionStart  " + start + waiter,
		"Stop  " + start + waiter,
		"UserPromptSubmit  " + start + " local hook --client claude --event prompt || exit 0" + answer,
		"UserPromptSubmit  " + start + waiter,
	}
	if got := claudeEntries(t, settings); !slices.Equal(got, want) {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

const settingsFile = ".claude/settings.json"

func TestEnableDisableRoundTrip(t *testing.T) {
	for name, before := range settingsFixtures(t) {
		t.Run(name, func(t *testing.T) {
			u := localUser(t)
			u.Write(settingsFile, before)
			u.Run(0, "enable", "--write")
			first := u.Read(settingsFile)
			wantClaudeEntries(t, first, u.Bin)
			u.Run(0, "enable", "--write")
			if u.Read(settingsFile) != first || u.Restarts() != 1 || len(u.ClaudeRuns("mcp add")) != 1 {
				t.Errorf("the second enable changed something: %q", u.Systemctl())
			}
			u.Run(0, "disable")
			u.Run(0, "disable")
			if got := u.Read(settingsFile); got != before {
				t.Errorf("\n%q\n%q", before, got)
			}
			if u.Running() || u.Read(".config/systemd/user/vecnet-local.service") != nil || u.Installed() != nil || u.Server(".claude.json") != "" {
				t.Errorf("something is left: %+v", u.Installed())
			}
		})
	}
}

func TestPreviewShowsOnlyOurEntries(t *testing.T) {
	u := localUser(t)
	u.Write(settingsFile, `{"env":{"API_KEY":"`+secret+`"}}`)
	before := tree(t, u.Home)
	out := u.Run(0, "enable")
	for _, want := range []string{filepath.Join(u.Home, settingsFile), filepath.Join(u.Home, ".claude.json"), u.Paths.Unit, u.Paths.Dir, "--write"} {
		if !strings.Contains(out, want) {
			t.Errorf("the preview lacks %s:\n%s", want, out)
		}
	}
	if after := tree(t, u.Home); after != before {
		t.Errorf("the preview changed something:\n%s\nbefore:\n%s", after, before)
	}
	if n := len(u.runs("systemctl", "")) + len(u.ClaudeRuns("mcp")); n != 0 {
		t.Errorf("%d runs", n)
	}

	u.Run(0, "enable", "--write")
	if out := u.Run(0, "enable"); strings.Contains(out, settingsFile) || strings.Contains(out, ".claude.json") || strings.Contains(out, u.Paths.Unit) {
		t.Errorf("nothing is left to change:\n%s", out)
	}
}

func TestEnableConfigDirs(t *testing.T) {
	u := localUser(t)
	home := func(path string) string { return filepath.Join(u.Home, path) }
	u.Write("work/settings.json", "{}")
	u.Write("dotfiles/settings.json", "{}")
	u.Write("third/x", "")
	u.Link(home("third/settings.json"), home("dotfiles/settings.json"))
	if err := os.Chmod(home("dotfiles/settings.json"), 0o640); err != nil {
		t.Fatal(err)
	}
	u.Link(home("alias"), "work")
	u.Env["CLAUDE_CONFIG_DIR"] = home("work")
	args := []string{"enable", "--write", "--claude-config-dir", home("alias"), "--claude-config-dir", home("third"), "--claude-config-dir", home(".claude")}
	u.Run(0, args...)
	for _, file := range []string{settingsFile, "work/settings.json", "dotfiles/settings.json"} {
		wantClaudeEntries(t, u.Read(file), u.Bin)
	}
	var dirs []string
	for _, run := range u.ClaudeRuns("mcp add") {
		dirs = append(dirs, run.ConfigDir)
	}
	if want := []string{"unset", home("work"), home("third")}; !slices.Equal(dirs, want) {
		t.Errorf("claude mcp add ran for %q, want %q", dirs, want)
	}
	for _, file := range []string{".claude.json", "work/.claude.json", "third/.claude.json"} {
		if got := u.Server(file); got != u.Bin+" local mcp --client claude" {
			t.Errorf("%s: %q", file, got)
		}
	}
	if link, err := os.Readlink(home("third/settings.json")); link != home("dotfiles/settings.json") {
		t.Errorf("%q, %v", link, err)
	}
	if st, err := os.Stat(home("dotfiles/settings.json")); err != nil || st.Mode().Perm() != 0o640 {
		t.Errorf("%v, %v", st.Mode(), err)
	}

	// Without the flags it still knows them.
	delete(u.Env, "CLAUDE_CONFIG_DIR")
	u.Run(0, "enable", "--write")
	if in := u.Installed(); len(in.Claude) != 3 || !in.Claude[0].DefaultDir || in.Claude[1].DefaultDir {
		t.Errorf("%+v", in.Claude)
	}
	u.Run(0, "disable")
	for _, file := range []string{"work/settings.json", "dotfiles/settings.json"} {
		if got := u.Read(file); got != "{}" {
			t.Errorf("%s: %q", file, got)
		}
	}
	if len(u.ClaudeRuns("mcp remove")) != 3 {
		t.Errorf("%+v", u.ClaudeRuns("mcp remove"))
	}
}

// With CLAUDE_CONFIG_DIR=~/.claude Claude Code has the same settings as without
// it, but another .claude.json.
func TestEnableDefaultDirByName(t *testing.T) {
	u := localUser(t)
	u.Write(settingsFile, "{}")
	dir := filepath.Join(u.Home, ".claude")
	u.Env["CLAUDE_CONFIG_DIR"] = dir
	u.Run(0, "enable", "--write")
	wantClaudeEntries(t, u.Read(settingsFile), u.Bin)
	if runs := u.ClaudeRuns("mcp add"); len(runs) != 2 || runs[0].ConfigDir != "unset" || runs[1].ConfigDir != dir {
		t.Errorf("%+v", runs)
	}
	u.Run(0, "disable")
	if got := u.Read(settingsFile); got != "{}" || u.Server(".claude.json") != "" || u.Server(".claude/.claude.json") != "" {
		t.Errorf("%q", got)
	}
}

// A session with CLAUDE_CONFIG_DIR=work reads work/.claude.json, also when ~/.claude is
// a link to work: the settings are the same file then, and the servers are not.
func TestEnableDirThatTheDefaultLinksTo(t *testing.T) {
	u := localUser(t)
	dir := filepath.Join(u.Home, "work")
	if err := os.Remove(filepath.Join(u.Home, ".claude")); err != nil {
		t.Fatal(err)
	}
	u.Write("work/settings.json", "{}")
	u.Link(filepath.Join(u.Home, ".claude"), dir)
	check := func(when string) {
		t.Helper()
		wantClaudeEntries(t, u.Read("work/settings.json"), u.Bin)
		for _, file := range []string{".claude.json", "work/.claude.json"} {
			if got := u.Server(file); got != u.Bin+" local mcp --client claude" {
				t.Errorf("%s: %s has the server %q", when, file, got)
			}
		}
		if in := u.Installed(); len(in.Claude) != 2 || !in.Claude[0].DefaultDir || in.Claude[1].DefaultDir {
			t.Errorf("%s: %+v", when, in.Claude)
		}
	}
	u.Run(0, "enable", "--claude-config-dir", dir, "--write")
	check("enable")
	if runs := u.ClaudeRuns("mcp add"); len(runs) != 2 || runs[0].ConfigDir != "unset" || runs[1].ConfigDir != dir {
		t.Errorf("%+v", runs)
	}
	u.Move("new")
	u.Run(0, "refresh")
	check("refresh")
	u.Run(0, "disable")
	if got := u.Read("work/settings.json"); got != "{}" || u.Server(".claude.json") != "" || u.Server("work/.claude.json") != "" || u.Installed() != nil {
		t.Errorf("disable left something: %q", got)
	}
}

func TestEnableKeepsOtherHooks(t *testing.T) {
	u := localUser(t)
	command := hookCommand("/opt/vecnet", "work", "user-prompt", true, "vecnet-work")
	before := `{"hooks": {"UserPromptSubmit": [{"hooks": [{"type": "command", "command": "` + command + `", "timeout": 5}]}],
  "Stop": [{"hooks": [{"type": "command", "command": "mine local hook"}]}], "Notification": [{"hooks": []}]}}`
	u.Write(settingsFile, before)
	u.Run(0, "enable", "--write")
	got := u.Read(settingsFile).(string)
	wantClaudeEntries(t, got, u.Bin)
	for event, other := range map[string]string{"UserPromptSubmit": command, "Stop": "mine local hook"} {
		_, groups, _ := strings.Cut(got, `"`+event+`"`)
		if theirs := strings.Index(groups, other); theirs < 0 || theirs > strings.Index(groups, "vecnet local ") {
			t.Errorf("%s is gone or behind ours:\n%s", other, got)
		}
	}
	u.Run(0, "disable")
	if got := u.Read(settingsFile); got != before {
		t.Errorf("%q", got)
	}
}

func TestEnableRefusals(t *testing.T) {
	type user = localUserEnv
	from := func(path string) func(*user) {
		return func(*user) {
			localHubExecutable = realLocalExecutable
			localExecutable = func() (string, error) { return path, nil }
		}
	}
	for name, c := range map[string]struct {
		change func(*user)
		says   string
		args   []string
	}{
		"not Linux":       {change: func(*user) { localHubOS = "darwin" }, says: localapi.TextNeedsLinux},
		"temporary":       {change: from("/tmp/x/vecnet"), says: "npm install -g vecnet"},
		"worktree":        {change: from("/work/app/.worktrees/x/vecnet"), says: "worktree"},
		"npx":             {change: from("/home/u/.npm/_npx/0123/node_modules/vecnet/native/linux-x64/vecnet"), says: "temporary"},
		"no hub":          {change: func(u *user) { _ = os.Remove(u.Bin + "-hub") }, says: "vecnet-hub. Install vecnet again: npm install -g vecnet@" + packageVersion + "\n"},
		"another hub":     {change: func(*user) { buildinfo.Version = "0.3.2" }, says: "0.3.2"},
		"long path":       {change: func(u *user) { u.Env["HOME"] = "/tmp/" + strings.Repeat("x", 90) }, says: "107"},
		"newer installed": {change: func(u *user) { u.Write(".local/share/vecnet/local/install.json", `{"schema":1,"version":"0.4.0"}`) }, says: "Update this copy with: npm install -g vecnet@0.4.0\n"},
		"newer schema":    {change: func(u *user) { u.Write(".local/share/vecnet/local/install.json", `{"schema":2}`) }, says: "newer vecnet"},
		"newer schema of another form": {change: func(u *user) {
			u.Write(".local/share/vecnet/local/install.json", `{"schema":2,"disabled":"no","claude":{"x":1}}`)
		}, says: "written by a newer vecnet. Update this copy with: npm install -g vecnet\n"},
		"newer schema after a hub that ran": {change: func(u *user) {
			u.Write(".local/share/vecnet/local/install.json", `{"schema":2}`)
			u.Write(".local/share/vecnet/local/update.json", `{"last_version":"0.4.0","failed_version":"0.4.9"}`)
		}, says: "Update this copy with: npm install -g vecnet@0.4.0\n"},
		"newer schema of one that failed": {change: func(u *user) {
			u.Write(".local/share/vecnet/local/install.json", `{"schema":2}`)
			u.Write(".local/share/vecnet/local/update.json", `{"last_version":"0.3.1","starting_version":"0.4.9"}`)
		}, says: "Update this copy with: npm install -g vecnet, once a release is out that is newer than 0.4.9, which failed here\n"},
		"config home":  {change: func(u *user) { u.Env["XDG_CONFIG_HOME"] = u.Home + "/x" }, says: "XDG_CONFIG_HOME"},
		"foreign unit": {change: func(u *user) { u.Write(".config/systemd/user/vecnet-local.service", "[Unit]\n") }, says: "vecnet-local.service"},
		"damaged":      {change: func(u *user) { u.Write(".local/share/vecnet/local/install.json", `{`) }, says: "systemctl --user disable --now vecnet-local.service"},
		"damaged agy":  {change: func(u *user) { u.Write(".local/share/vecnet/local/install.json", `{"schema":1,"agy":{}}`) }, says: "is damaged"},
		"newer hub": {change: func(u *user) {
			u.mu.Lock()
			defer u.mu.Unlock()
			u.start()
			u.version = "0.4.0"
		}, says: "Update this copy with: npm install -g vecnet@0.4.0\n"},
		"no such directory": {args: []string{"--claude-config-dir", "/nonexistent/claude"}, says: "/nonexistent/claude"},
	} {
		t.Run(name, func(t *testing.T) {
			system, find := localHubOS, localExecutable
			t.Cleanup(func() { localHubOS, localExecutable = system, find })
			u := localUser(t)
			if c.change != nil {
				c.change(u)
			}
			before := tree(t, u.Home)
			for _, args := range [][]string{{"enable"}, {"enable", "--write"}} {
				if out := u.Run(2, append(args, c.args...)...); !strings.Contains(out, c.says) {
					t.Errorf("%q does not name %q: %s", args, c.says, out)
				}
			}
			if after := tree(t, u.Home); after != before || len(u.Systemctl()) != 0 {
				t.Errorf("something changed: %q\n%s\nbefore:\n%s", u.Systemctl(), after, before)
			}
		})
	}

	t.Run("no user systemd", func(t *testing.T) {
		u := localUser(t)
		before := tree(t, u.Home)
		u.Fail["systemctl --user show"] = "Failed to connect to bus"
		if out := u.Run(2, "enable", "--write"); !strings.Contains(out, "Failed to connect to bus") {
			t.Error(out)
		}
		if after := tree(t, u.Home); after != before {
			t.Errorf("%s\nbefore:\n%s", after, before)
		}
	})
	t.Run("one broken settings file", func(t *testing.T) {
		for _, broken := range []string{`{"env": {"KEY": "` + secret + `" "x"}}`, "\v\n"} { // JSON has no \v
			u := localUser(t)
			u.Write(settingsFile, broken)
			u.Write("work/settings.json", "{}")
			out := u.Run(2, "enable", "--write", "--claude-config-dir", filepath.Join(u.Home, "work"))
			if !strings.Contains(out, filepath.Join(u.Home, settingsFile)) || u.Read(settingsFile) != broken {
				t.Error(out)
			}
			wantClaudeEntries(t, u.Read("work/settings.json"), u.Bin)
			if !u.Running() || u.Server("work/.claude.json") == "" {
				t.Error("the rest is not installed")
			}
		}
	})
}

// R50: a profile that was called local before the name was reserved goes on
// working, and does not stand in the way.
func TestEnableWithAProfileCalledLocal(t *testing.T) {
	u := localUser(t)
	config := "[profiles.local]\nhub = \"https://hub.example\"\nsecret = \"" + secret + "\"\n"
	u.Write(".config/vecnet/config.toml", config)
	u.Write(".claude.json", `{"projects": {"/work/private": {"mcpServers": {"vecnet-local": {"command": "vecnet", "args": ["mcp", "--net", "local"], "env": {"K": "`+secret+`"}}}}}}`)
	out := u.Run(0, "enable", "--write")
	if !strings.Contains(out, "claude mcp remove --scope local vecnet-local") || strings.Contains(out, "/work/private") {
		t.Error(out)
	}
	if u.Read(".config/vecnet/config.toml") != config || u.Server(".claude.json") == "" {
		t.Error("the config changed, or the server is missing")
	}
}

func TestEnableAfterUpgrade(t *testing.T) {
	for _, old := range []string{"0.3.0", ""} { // "" answers api_unsupported
		u := localUser(t)
		u.Run(0, "enable", "--write")
		u.HubVersion(old)
		u.Forget()
		if out := u.Run(0, "enable"); !strings.Contains(out, "restart") || !strings.Contains(out, old) || u.Restarts() != 0 {
			t.Errorf("%q: %s", old, out)
		}
		u.Run(0, "enable", "--write")
		u.Run(0, "enable", "--write")
		if got := u.Systemctl(); !slices.Equal(got, []string{"restart"}) {
			t.Errorf("%q: %q", old, got)
		}

		wait := localHubWait
		t.Cleanup(func() { localHubWait = wait })
		localHubWait = 3 * time.Second // the first answer has to come within it
		u.HubVersion(old)
		u.Stuck = true
		u.Forget()
		if out := u.Run(2, "enable", "--write"); !strings.Contains(out, packageVersion) || !strings.Contains(out, "systemctl --user status") || u.Restarts() != 1 {
			t.Errorf("%q: %d restarts: %s", old, u.Restarts(), out)
		}
		localHubWait = wait
	}
}

// The way back in docs/connectors/local.md from a release whose hub does not start.
func TestDisableLeadsBackToAnOlderVersion(t *testing.T) {
	u := localUser(t)
	u.Run(0, "enable", "--write")
	wait := localHubWait
	t.Cleanup(func() { localHubWait = wait })

	const bad = "0.4.0"
	buildinfo.Version, u.HubSays = bad, bad
	u.Mute, localHubWait = true, 300*time.Millisecond
	u.Run(2, "enable", "--write")
	if in := u.Installed(); in.Version != bad {
		t.Fatalf("install.json has version %s", in.Version)
	}

	buildinfo.Version, u.HubSays = packageVersion, packageVersion
	u.Mute, localHubWait = false, wait
	if out := u.Run(2, "enable", "--write"); !strings.Contains(out, "installed by vecnet "+bad) {
		t.Error(out)
	}
	u.Run(0, "disable")
	u.Run(0, "enable", "--write")
	if in := u.Installed(); in.Version != packageVersion || !u.Running() {
		t.Errorf("version %s, running %v", in.Version, u.Running())
	}
	wantClaudeEntries(t, u.Read(settingsFile), u.Bin)
}

// A release whose hub did not start is no advice, also not as "the newer one" or the latest.
func TestEnableOverAReleaseThatDidNotStart(t *testing.T) {
	const newer = "0.4.0"
	const back = "To go back to " + packageVersion + ", which keeps the messages: vecnet local disable, then vecnet local enable --write\n"
	const update = "Update this copy with: npm install -g vecnet@" + newer + "\n"
	for name, c := range map[string]struct{ update, says, not string }{ // update is update.json
		"no hub started since":    {`{"last_version":"0.3.1","starting_version":"0.4.0"}`, back, "npm install"},
		"the older one has tried": {`{"last_version":"0.3.1","failed_version":"0.4.0"}`, back, "npm install"},
		"it ran before":           {`{"last_version":"0.4.0","starting_version":"0.4.0"}`, back, "npm install"},
		"a later one failed too":  {`{"last_version":"0.3.1","failed_version":"0.4.9"}`, back, "npm install"},
		"none has run":            {`{"failed_version":"0.4.9"}`, back, "npm install"},
		"it ran":                  {`{"last_version":"0.4.0"}`, update, "To go back"},
		"another one failed":      {`{"last_version":"0.4.0","failed_version":"0.4.9"}`, update, "0.4.9"},
		"another one just now":    {`{"last_version":"0.4.0","starting_version":"0.4.9"}`, update, "0.4.9"},
		"no record":               {"", update, "To go back"},
	} {
		t.Run(name, func(t *testing.T) {
			u := localUser(t)
			u.Run(0, "enable", "--write")
			raw := u.Read(".local/share/vecnet/local/install.json").(string)
			u.Write(".local/share/vecnet/local/install.json", strings.Replace(raw, `"version": "`+packageVersion+`"`, `"version": "`+newer+`"`, 1))
			if c.update != "" {
				u.Write(".local/share/vecnet/local/update.json", c.update)
			}
			for _, args := range [][]string{{"enable"}, {"enable", "--write"}} {
				if out := u.Run(2, args...); !strings.Contains(out, "installed by vecnet "+newer) || !strings.Contains(out, "this is the older "+packageVersion) || !strings.Contains(out, c.says) || strings.Contains(out, c.not) {
					t.Errorf("%q: %s", args, out)
				}
			}
			u.Run(0, "disable")
			u.Run(0, "enable", "--write")
		})
	}
}

// The hub saves the way out when it knows one. Any other fault keeps the advice to look
// at the service.
func TestEnableSaysWhyTheHubDoesNotStart(t *testing.T) {
	const look, repair = "systemctl --user status vecnet-local.service", "the local hub does not work. Repair it with: "
	const why = "the database is damaged. Do this: x"
	wait := localHubWait
	t.Cleanup(func() { localHubWait = wait })
	for name, c := range map[string]struct{ update, enable, status, not string }{
		"damaged database": {`{"start_error":"` + why + `","start_error_version":"` + packageVersion + `"}`,
			"the local hub does not run as vecnet " + packageVersion + ": " + why + "\n", "the local hub does not work: " + why + "\n", "systemctl"},
		"of another version":  {`{"start_error":"` + why + `","start_error_version":"0.3.0"}`, look, repair, why},
		"of nobody knows who": {`{"start_error":"` + why + `"}`, look, repair, why},
		"another fault":       {`{"starting_version":"0.3.1","start_error":""}`, look, repair, "damaged"},
		"no record":           {"", look, repair, "damaged"},
	} {
		t.Run(name, func(t *testing.T) {
			localHubWait = wait
			u := localUser(t)
			u.Run(0, "enable", "--write")
			if c.update != "" {
				u.Write(".local/share/vecnet/local/update.json", c.update)
			}
			u.mu.Lock()
			u.halt()
			u.Mute = true
			u.mu.Unlock()
			if out := u.Run(2, "status"); !strings.Contains(out, c.status) || strings.Contains(out, c.not) {
				t.Errorf("status: %s", out)
			}
			localHubWait = 300 * time.Millisecond
			if out := u.Run(2, "enable", "--write"); !strings.Contains(out, c.enable) || strings.Contains(out, c.not) {
				t.Errorf("enable: %s", out)
			}
		})
	}
}

// 0.4.0 changes the database and ends, and 0.3.0 says what to do. Then come a slow good
// 0.4.1 and a 0.4.2 that ends at once. Neither may show 0.3.0's text or --purge.
func TestEnableOfTheNextRelease(t *testing.T) {
	const why = "the local hub's database was changed by a newer vecnet, and vecnet 0.3.0 is too old for it. vecnet 0.4.0 failed here. To start with a new database, which deletes the messages: vecnet local disable --purge, then vecnet local enable --write"
	const look, repair = "systemctl --user status vecnet-local.service", "the local hub does not work. Repair it with: "
	wait := localHubWait
	t.Cleanup(func() { localHubWait = wait })

	refused := func(t *testing.T) *localUserEnv {
		t.Helper()
		localHubWait = wait
		u := localUser(t)
		buildinfo.Version, u.HubSays, u.Stuck = "0.3.0", "0.3.0", true
		u.mu.Lock()
		u.version = "0.3.0"
		u.mu.Unlock()
		u.Run(0, "enable", "--write")
		u.mu.Lock()
		u.halt()
		u.Mute, localHubWait = true, 300*time.Millisecond
		u.mu.Unlock()
		localhub.Starting(u.Paths, "0.4.0")
		localhub.Starting(u.Paths, "0.3.0")
		localhub.Opened(u.Paths, "0.3.0", why)
		for _, args := range [][]string{{"enable", "--write"}, {"status"}} {
			if out := u.Run(2, args...); !strings.Contains(out, why) {
				t.Errorf("%q as 0.3.0: %s", args, out)
			}
		}
		return u
	}

	t.Run("slow good 0.4.1 then 0.4.2", func(t *testing.T) {
		u := refused(t)
		buildinfo.Version, u.HubSays = "0.4.1", "0.4.1"
		for _, when := range []string{"before its hub starts", "while its hub starts"} {
			u.mu.Lock()
			u.halt()
			u.mu.Unlock()
			if out := u.Run(2, "enable", "--write"); strings.Contains(out, why) || strings.Contains(out, "--purge") || !strings.Contains(out, look) {
				t.Errorf("enable as 0.4.1 %s: %s", when, out)
			}
			if out := u.Run(2, "status"); strings.Contains(out, why) || strings.Contains(out, "--purge") || !strings.Contains(out, repair) {
				t.Errorf("status as 0.4.1 %s: %s", when, out)
			}
			localhub.Starting(u.Paths, "0.4.1")
		}
		// 0.4.1 finishes opening the database and listens.
		localhub.Opened(u.Paths, "0.4.1", "")
		u.mu.Lock()
		u.Mute, u.version = false, "0.4.1"
		u.halt()
		u.start()
		u.mu.Unlock()
		u.Run(0, "status")
		u.Run(0, "enable", "--write")

		// 0.4.2 ends at once.
		buildinfo.Version, u.HubSays = "0.4.2", "0.4.2"
		u.mu.Lock()
		u.halt()
		u.Mute = true
		u.mu.Unlock()
		localhub.Starting(u.Paths, "0.4.2")
		if out := u.Run(2, "enable", "--write"); strings.Contains(out, why) || strings.Contains(out, "--purge") || !strings.Contains(out, look) {
			t.Errorf("enable as 0.4.2: %s", out)
		}
		if out := u.Run(2, "status"); strings.Contains(out, why) || strings.Contains(out, "--purge") || !strings.Contains(out, repair) {
			t.Errorf("status as 0.4.2: %s", out)
		}
	})

	t.Run("0.4.2 right after 0.3.0", func(t *testing.T) {
		u := refused(t)
		buildinfo.Version, u.HubSays = "0.4.2", "0.4.2"
		for _, when := range []string{"before its hub starts", "after its hub starts"} {
			u.mu.Lock()
			u.halt()
			u.mu.Unlock()
			if out := u.Run(2, "enable", "--write"); strings.Contains(out, why) || strings.Contains(out, "--purge") || !strings.Contains(out, look) {
				t.Errorf("enable as 0.4.2 %s: %s", when, out)
			}
			if out := u.Run(2, "status"); strings.Contains(out, why) || strings.Contains(out, "--purge") || !strings.Contains(out, repair) {
				t.Errorf("status as 0.4.2 %s: %s", when, out)
			}
			localhub.Starting(u.Paths, "0.4.2")
		}
	})
}

// What disable could not remove is no reason to send the reader to status again.
func TestStatusOfADisabledHub(t *testing.T) {
	u := localUser(t)
	u.Run(0, "enable", "--write")
	good := u.Read(settingsFile)
	u.Write(settingsFile, good.(string)+"}")
	u.Run(2, "disable")
	if out := u.Run(2, "status"); !strings.Contains(out, localapi.TextNotEnabled) || !strings.Contains(out, "Run: vecnet local disable\n") || strings.Contains(out, "vecnet local status") {
		t.Error(out)
	}
}

func TestEnableOldClaude(t *testing.T) {
	for _, version := range []string{
		"2.1.317 (Claude Code)", "2.0.999", "what?", "",
		// Not a release, or not a version that can be compared: no waiter is the safe side.
		claudeWakeMin + "-rc.1 (Claude Code)", "2.1.999-beta.2 (Claude Code)", "2.1.999+7 (Claude Code)", "2.01.999 (Claude Code)", "2.1.999.1",
	} {
		u := localUser(t)
		u.ClaudeVersion(version)
		out := u.Run(0, "enable", "--write")
		got := strings.Join(claudeEntries(t, u.Read(settingsFile)), "\n")
		if strings.Count(got, " local hook ") != 3 || strings.Contains(got, "waiter") || !strings.Contains(out, "idle") || !strings.Contains(out, claudeWakeMin) {
			t.Errorf("%q:\n%s\n%s", version, got, out)
		}
		if number, _, _ := strings.Cut(version, " "); strings.HasPrefix(version, "2.") && !strings.Contains(out, "Claude Code "+number+" is ") {
			t.Errorf("%q is not named: %s", version, out)
		}

		// After an update of Claude Code they come, and after a step back they go.
		u.ClaudeVersion(claudeWakeMin + " (Claude Code)")
		u.Run(0, "enable", "--write")
		wantClaudeEntries(t, u.Read(settingsFile), u.Bin)
		u.ClaudeVersion(version)
		u.Run(0, "enable", "--write")
		if now := strings.Join(claudeEntries(t, u.Read(settingsFile)), "\n"); now != got {
			t.Errorf("%q:\n%s", version, now)
		}
		u.Run(0, "disable")
		if left := u.Read(settingsFile); left != nil {
			t.Errorf("%q: %q", version, left)
		}
	}
}

func TestEnableOtherMCPEntry(t *testing.T) {
	entry := func(command string) string {
		return `{"key": "` + secret + `", "mcpServers": {"vecnet-local": ` + command + `}}`
	}
	u := localUser(t)
	u.Write(".claude.json", entry(`{"command": "/old/vecnet", "args": ["local", "mcp", "--client", "claude"]}`))
	u.Run(0, "enable", "--write")
	if len(u.ClaudeRuns("mcp remove")) != 1 || len(u.ClaudeRuns("mcp add")) != 1 || u.Server(".claude.json") != u.Bin+" local mcp --client claude" {
		t.Errorf("%+v", u.ClaudeRuns("mcp"))
	}

	for _, other := range []string{
		`{"command": "vecnet", "args": ["mcp", "--net", "local"], "env": {"K": "` + secret + `"}}`,
		`{"type": "http", "url": "https://` + secret + `.example"}`,
		`"` + secret + `"`,
	} {
		u := localUser(t)
		u.Write(".claude.json", entry(other))
		for _, args := range [][]string{{"enable"}, {"enable", "--write"}} {
			if out := u.Run(2, args...); !strings.Contains(out, "vecnet-local") || !strings.Contains(out, filepath.Join(u.Home, ".claude.json")) {
				t.Error(out)
			}
		}
		u.Run(0, "disable")
		if len(u.ClaudeRuns("mcp")) != 0 || u.Read(".claude.json") != entry(other) {
			t.Errorf("%s was touched: %+v", other, u.ClaudeRuns("mcp"))
		}
	}
}

// What a person added to our server stays. Claude Code keeps only the names that it
// knows, and vecnet does not edit that file itself.
func TestEnableKeepsAPersonsServerSettings(t *testing.T) {
	entry := func(command, more string) string {
		return `{"mcpServers": {"vecnet-local": {"type": "stdio", "command": "` + command + `", "args": ["local", "mcp", "--client", "claude"]` + more + `}}}`
	}
	read := func(u *localUserEnv) map[string]any {
		var all struct {
			MCPServers map[string]map[string]any
		}
		if err := json.Unmarshal([]byte(u.Read(".claude.json").(string)), &all); err != nil {
			t.Fatal(err)
		}
		return all.MCPServers["vecnet-local"]
	}
	const theirs = `, "env": {"KEY": "` + secret + ` & <b>"}, "timeout": 60000, "alwaysLoad": true, "mine": 1`

	u := localUser(t)
	u.Write(".claude.json", entry(u.Bin, theirs))
	u.Run(0, "enable", "--write")
	if len(u.ClaudeRuns("mcp")) != 0 {
		t.Errorf("nothing of ours differs: %+v", u.ClaudeRuns("mcp"))
	}
	for i, command := range [][]string{{"refresh"}, {"enable", "--write"}} {
		u.Write(".claude.json", entry(u.Bin, theirs))
		u.Move(fmt.Sprint("new", i))
		file := filepath.Join(u.Home, ".claude.json")
		if out := u.Run(0, "enable"); !strings.Contains(out, "change "+file+": ") || !strings.Contains(out, "alwaysLoad, env, mine, timeout") || strings.Contains(out, "claude mcp add ") {
			t.Errorf("the preview: %s", out)
		}
		u.Forget()
		out := u.Run(0, command...)
		want := map[string]any{"type": "stdio", "command": u.Bin, "args": []any{"local", "mcp", "--client", "claude"},
			"env": map[string]any{"KEY": secret + " & <b>"}, "timeout": 60000.0, "alwaysLoad": true}
		if got := read(u); !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %v, want %v", command, got, want)
		}
		if !strings.Contains(out, "did not keep mine ") || strings.Contains(out, "replacing") {
			t.Errorf("%q: %s", command, out)
		}
		for _, run := range u.ClaudeRuns("mcp") {
			if words, _, _ := strings.Cut(run.Args, "\x1e"); strings.Contains(words, secret) {
				t.Errorf("other users can see the arguments: %s", words)
			}
		}
	}

	// Our value wins, and enable names what it replaces.
	u.Write(".claude.json", entry("/opt/wrapper", ""))
	for _, args := range [][]string{{"enable"}, {"enable", "--write"}} {
		if out := u.Run(0, args...); !strings.Contains(out, ", replacing your command\n") {
			t.Errorf("%q: %s", args, out)
		}
	}
	if got := u.Server(".claude.json"); got != u.Bin+" local mcp --client claude" {
		t.Error(got)
	}

	// An older Claude Code takes an entry only as an argument, where others can see it.
	for _, version := range []string{"2.1.322 (Claude Code)", ""} {
		u := localUser(t)
		u.ClaudeVersion(version)
		mine := entry("/old/vecnet", theirs)
		u.Write(".claude.json", mine)
		for _, args := range [][]string{{"enable"}, {"enable", "--write"}} {
			if out := u.Run(2, args...); !strings.Contains(out, "alwaysLoad, env, mine, timeout") || !strings.Contains(out, "2.1.333") || !strings.Contains(out, u.Bin) {
				t.Errorf("%q, %q: %s", version, args, out)
			}
		}
		if u.Read(".claude.json") != mine || len(u.ClaudeRuns("mcp")) != 0 {
			t.Errorf("%q: %+v, %v", version, u.ClaudeRuns("mcp"), u.Read(".claude.json"))
		}
		u.Write(".claude.json", entry("/old/vecnet", `, "env": {}`)) // as claude mcp add writes it
		u.Run(0, "enable", "--write")
		if got := u.Server(".claude.json"); got != u.Bin+" local mcp --client claude" {
			t.Errorf("%q: %s", version, got)
		}
	}

	u = localUser(t)
	twice := entry("/old/vecnet", `, "timeout": 1, "timeout": 2`)
	u.Write(".claude.json", twice)
	for _, args := range [][]string{{"enable"}, {"enable", "--write"}} {
		if out := u.Run(2, args...); !strings.Contains(out, "it has a name twice") || u.Read(".claude.json") != twice {
			t.Errorf("%q: %s", args, out)
		}
	}

	// A run that does not come to the add keeps the entry for the next one.
	for _, then := range []string{"enable", "by hand", "disable"} {
		u = localUser(t)
		u.Write(".claude.json", entry("/old/vecnet", theirs))
		u.Fail["claude mcp add"] = ""
		for range 2 {
			if out := u.Run(2, "enable", "--write"); !strings.Contains(out, u.Paths.Install+" keeps your alwaysLoad, env, mine, timeout") || !strings.Contains(out, "claude mcp add --scope user vecnet-local -- "+u.Bin) {
				t.Error(out)
			}
			if u.Server(".claude.json") != "" || u.Installed().Claude[0].Server == nil {
				t.Errorf("%+v", u.Installed())
			}
		}
		delete(u.Fail, "claude mcp add")
		u.ClaudeVersion("2.1.322 (Claude Code)")
		if out := u.Run(2, "enable", "--write"); !strings.Contains(out, "is not in ") || !strings.Contains(out, "2.1.333") || u.Installed().Claude[0].Server == nil {
			t.Error(out)
		}
		u.ClaudeVersion("2.1.357 (Claude Code)")
		switch then {
		case "by hand":
			u.Write(".claude.json", entry(u.Bin, ""))
			u.Run(0, "enable", "--write")
		case "enable":
			u.Move("new")
			u.Run(0, "enable", "--write")
			if got := read(u); got["command"] != u.Bin || got["timeout"] != 60000.0 || !reflect.DeepEqual(got["env"], map[string]any{"KEY": secret + " & <b>"}) {
				t.Errorf("%v", got)
			}
		case "disable":
			u.Run(0, "disable")
			if u.Installed() != nil || u.Server(".claude.json") != "" {
				t.Errorf("%+v", u.Installed())
			}
			continue
		}
		if raw, _ := os.ReadFile(u.Paths.Install); strings.Contains(string(raw), secret) {
			t.Errorf("%s: install.json still has the entry", then)
		}
	}
}

func TestEnableInterrupted(t *testing.T) {
	for _, step := range []string{"unit", "settings"} {
		for name, before := range map[string]any{"file": "{\n  \"env\": {}\n}", "blank": "\n", "no file": nil} {
			u := localUser(t)
			u.Write(settingsFile, before)
			u.StopAfter(step)
			u.Run(0, "enable", "--write")
			u.Run(0, "enable", "--write")
			wantClaudeEntries(t, u.Read(settingsFile), u.Bin)
			if !u.Running() || u.Server(".claude.json") == "" {
				t.Errorf("%s, %s: not repaired", step, name)
			}
			u.Run(0, "disable")
			if got := u.Read(settingsFile); got != before {
				t.Errorf("%s, %s: %q", step, name, got)
			}

			// disable alone cleans up as well.
			u.StopAfter(step)
			u.Run(0, "enable", "--write")
			u.Run(0, "disable")
			if got := u.Read(settingsFile); got != before || u.Installed() != nil || u.Read(".config/systemd/user/vecnet-local.service") != nil {
				t.Errorf("%s, %s: %q, %+v", step, name, got, u.Installed())
			}
		}
	}
}

func TestInterruptedAtEveryReplacement(t *testing.T) {
	interruptEverywhere(t, map[string]any{settingsFile: nil, agyHooksFile: nil, agyServersFile: nil})
}

func TestInterruptedWithFilesOfTheUser(t *testing.T) {
	interruptEverywhere(t, map[string]any{settingsFile: `{"hooks": {"Stop": [ ]}}`, agyHooksFile: `{"mine": {}}`, agyServersFile: ""})
}

// interruptEverywhere ends enable and disable after each file that they replace.
// Wherever a run ends, install.json has what the next one needs: "created" is saved
// before a client's file is replaced (C3.2). Most of the time goes to fsync, so there
// are two tests, which CI can run in different groups.
func interruptEverywhere(t *testing.T, before map[string]any) {
	u := localUser(t)
	u.Write(agySettingsFile, "{}")
	for file, content := range before {
		u.Write(file, content)
	}
	for _, first := range [][]string{{"enable", "--write"}, {"disable"}} {
		for _, repair := range []bool{true, false} {
			n := 1
			for ; ; n++ {
				if first[0] == "disable" {
					u.Run(0, "enable", "--write")
				}
				u.EndAt(n)
				u.Run(0, first...)
				short := u.EndAt(0)
				if repair {
					u.Run(0, "enable", "--write")
					wantClaudeEntries(t, u.Read(settingsFile), u.Bin)
					wantAgyEntries(t, u)
				}
				u.Run(0, "disable")
				for file, content := range before {
					if got := u.Read(file); got != content {
						t.Errorf("%q ended at replacement %d, repair %v: %s: %q", first, n, repair, file, got)
					}
				}
				if u.Installed() != nil || u.Server(".claude.json") != "" {
					t.Errorf("%q ended at replacement %d, repair %v: %+v", first, n, repair, u.Installed())
				}
				if short {
					break
				}
			}
			t.Logf("%q, repair %v: %d replacements", first, repair, n-1)
			if n < 7 {
				t.Errorf("%q replaced only %d files", first, n-1)
			}
		}
	}
}

// The hash of a unit stays pending until systemd has it (C3.2).
func TestEnableKeepsPendingUnits(t *testing.T) {
	u := localUser(t)
	u.Fail["systemctl --user restart"] = "no such luck"
	if out := u.Run(2, "enable", "--write"); !strings.Contains(out, "no such luck") {
		t.Error(out)
	}
	in := u.Installed()
	if len(in.PendingUnitSHA256) != 1 || in.UnitSHA256 != "" || in.Version != "" || u.Read(settingsFile) != nil {
		t.Errorf("%+v", in)
	}
	first := u.Bin
	u.Move("other")
	u.Run(2, "enable", "--write")
	if in := u.Installed(); len(in.PendingUnitSHA256) != 2 || in.UnitSHA256 != "" || u.Bin == first {
		t.Errorf("%+v", in)
	}
	delete(u.Fail, "systemctl --user restart")
	u.Run(0, "enable", "--write")
	raw := u.Read(".local/share/vecnet/local/install.json").(string)
	if in := u.Installed(); in.UnitSHA256 == "" || in.Version != packageVersion || !strings.Contains(raw, `"pending_unit_sha256": []`) || !strings.Contains(raw, `"agy": null`) {
		t.Error(raw)
	}
	if st, err := os.Stat(u.Paths.Install); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("%v, %v", st.Mode(), err)
	}
}

func TestEnableReportsClaudeFailure(t *testing.T) {
	for name, change := range map[string]func(*localUserEnv){
		"missing": func(u *localUserEnv) { _ = os.Remove(filepath.Join(u.Env["PATH"], "claude")) },
		"failing": func(u *localUserEnv) { u.Fail["claude mcp add"] = "bad: " + secret },
		"lying":   func(u *localUserEnv) { u.Lies = true },
	} {
		u := localUser(t)
		change(u)
		out := u.Run(2, "enable", "--write")
		if !strings.Contains(out, "claude mcp add --scope user vecnet-local -- "+u.Bin+" local mcp --client claude") {
			t.Errorf("%s: %s", name, out)
		}
		if got := claudeEntries(t, u.Read(settingsFile)); len(got) < 3 || !u.Running() {
			t.Errorf("%s: %q", name, got)
		}
	}

	// An old entry is removed by then.
	u := localUser(t)
	u.Write(".claude.json", `{"mcpServers": {"vecnet-local": {"command": "/old/vecnet", "args": ["local", "mcp"]}}}`)
	u.Fail["claude mcp add"] = ""
	if out := u.Run(2, "enable", "--write"); strings.Contains(out, "mcp remove") || u.Server(".claude.json") != "" {
		t.Error(out)
	}
	u.Fail = map[string]string{"claude mcp remove": ""}
	u.Write(".claude.json", `{"mcpServers": {"vecnet-local": {"command": "/old/vecnet", "args": ["local", "mcp"]}}}`)
	if out := u.Run(2, "enable", "--write"); !strings.Contains(out, "claude mcp remove --scope user vecnet-local && claude mcp add ") {
		t.Error(out)
	}

	// The command has to reach the same .claude.json.
	u = localUser(t)
	u.Write("a b/settings.json", "{}")
	u.Env["CLAUDE_CONFIG_DIR"] = filepath.Join(u.Home, "a b")
	u.Fail["claude mcp add"] = ""
	out := u.Run(2, "enable", "--write")
	for _, want := range []string{"env -u CLAUDE_CONFIG_DIR claude mcp add", "CLAUDE_CONFIG_DIR='" + u.Home + "/a b' claude mcp add"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %s in: %s", want, out)
		}
	}
}

func TestEnableRepairsCredential(t *testing.T) {
	u := localUser(t)
	u.Run(0, "enable", "--write")
	localSession(u.Hub, 100, idA)
	localSession(u.Hub, 200, idB)
	u.Hub.Self(100)
	u.Run(0, "send", "claude:"+idB, "still here")
	const file = ".local/share/vecnet/local/credential"
	old := u.Read(file)
	for name, now := range map[string]any{"missing": nil, "of another hub": "vn_principal_x\n", "damaged": "\x01"} {
		u.Forget()
		u.Write(file, now)
		if out := u.Run(0, "enable"); !strings.Contains(out, "credential") {
			t.Errorf("%s: %s", name, out)
		}
		u.Run(0, "enable", "--write")
		if got := u.Read(file); got == nil || got == now || got == old || u.Restarts() != 1 {
			t.Errorf("%s: %d restarts", name, u.Restarts())
		}
	}
	u.Hub.Self(200)
	if out := u.Run(0, "inbox"); !strings.Contains(out, "still here") {
		t.Error(out)
	}
}

// systemd calls a hub active that has lost its socket or that hangs. enable does not
// restart it, so everything that finds it names the command that does.
func TestEnableWithASilentHub(t *testing.T) {
	const restart, repair = "systemctl --user restart vecnet-local.service", "Repair it with: vecnet local enable --write"
	call, wait := localCallTime, localHubWait
	t.Cleanup(func() { localCallTime, localHubWait = call, wait })
	for _, hangs := range []bool{false, true} {
		localCallTime, localHubWait = call, wait
		u := localUser(t)
		u.Run(0, "enable", "--write")
		if err := os.Remove(u.Paths.Socket); err != nil {
			t.Fatal(err)
		}
		if hangs {
			ln, err := net.Listen("unix", u.Paths.Socket) // connects, and never answers
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ln.Close() })
		}
		localCallTime, localHubWait = 300*time.Millisecond, 300*time.Millisecond
		u.Forget()
		for _, c := range []struct {
			code int
			args []string
			not  string // what does not help
		}{
			{0, []string{"enable"}, "start or restart the hub"},
			{2, []string{"enable", "--write"}, repair},
			{2, []string{"status"}, repair},
		} {
			if out := u.Run(c.code, c.args...); !strings.Contains(out, restart) || strings.Contains(out, c.not) {
				t.Errorf("hangs %v, %q: %s", hangs, c.args, out)
			}
		}
		if got := u.Systemctl(); len(got) != 0 {
			t.Errorf("hangs %v: %q", hangs, got)
		}
		// Without its file systemctl may not know the unit, and enable writes it again.
		u.Write(".config/systemd/user/vecnet-local.service", nil)
		if out := u.Run(2, "status"); strings.Contains(out, restart) || !strings.Contains(out, repair) {
			t.Errorf("hangs %v, no unit file: %s", hangs, out)
		}
	}

	// enable does restart these, or has just done so.
	localCallTime, localHubWait = call, wait
	u := localUser(t)
	u.Run(0, "enable", "--write")
	u.Write(".local/share/vecnet/local/credential", nil)
	for code, args := range map[int][]string{0: {"enable"}, 2: {"status"}} {
		if out := u.Run(code, args...); strings.Contains(out, restart) || code == 2 && !strings.Contains(out, repair) {
			t.Errorf("without a credential, %q: %s", args, out)
		}
	}
	u.Run(0, "enable", "--write") // with a credential again, so that only the silence is wrong
	u.mu.Lock()
	u.halt()
	u.mu.Unlock()
	for code, args := range map[int][]string{0: {"enable"}, 2: {"status"}} {
		if out := u.Run(code, args...); strings.Contains(out, restart) || code == 2 && !strings.Contains(out, repair) {
			t.Errorf("stopped, %q: %s", args, out)
		}
	}
	u.Mute, localHubWait = true, 300*time.Millisecond
	u.Forget()
	if out := u.Run(2, "enable", "--write"); strings.Contains(out, restart) || !strings.Contains(out, "systemctl --user status") || u.Restarts() != 1 {
		t.Errorf("%d restarts: %s", u.Restarts(), out)
	}
}

func TestEnableNamesWhatItCannotSettle(t *testing.T) {
	u := localUser(t)
	u.Linger = false
	u.DropIns = "/etc/systemd/user/vecnet-local.service.d/x.conf"
	out := u.Run(0, "enable", "--write")
	if !strings.Contains(out, "loginctl enable-linger") || !strings.Contains(out, u.DropIns) {
		t.Error(out)
	}
	u.Linger, u.DropIns = true, ""
	if out := u.Run(0, "enable", "--write"); strings.Contains(out, "linger") || strings.Contains(out, "drop-in") {
		t.Error(out)
	}
}

func TestEnableWithoutAClient(t *testing.T) {
	u := localUser(t)
	if err := errors.Join(os.Remove(filepath.Join(u.Home, ".claude")), os.Remove(filepath.Join(u.Env["PATH"], "claude"))); err != nil {
		t.Fatal(err)
	}
	if out := u.Run(0, "enable", "--write"); !strings.Contains(out, "no client") || !u.Running() {
		t.Error(out)
	}
	if _, err := os.Stat(filepath.Join(u.Home, ".claude")); !errors.Is(err, fs.ErrNotExist) {
		t.Error("made a directory for a client that is not there")
	}
}

func TestDisableRemovesTheServer(t *testing.T) {
	u := localUser(t)
	u.Write("work/settings.json", "{}")
	u.Write("other/settings.json", "{}")
	u.Run(0, "enable", "--write", "--claude-config-dir", filepath.Join(u.Home, "work"), "--claude-config-dir", filepath.Join(u.Home, "other"))
	const foreign = `{"mcpServers": {"vecnet-local": {"command": "mine", "args": ["mcp"]}}}`
	u.Write("other/.claude.json", foreign)
	u.Run(0, "disable")
	var dirs []string
	for _, run := range u.ClaudeRuns("mcp remove") {
		if run.Args != "mcp remove --scope user vecnet-local" {
			t.Error(run.Args)
		}
		dirs = append(dirs, run.ConfigDir)
	}
	if want := []string{"unset", filepath.Join(u.Home, "work")}; !slices.Equal(dirs, want) || u.Read("other/.claude.json") != foreign {
		t.Errorf("%q, want %q", dirs, want)
	}
}

func TestForeignHandlerInOurGroup(t *testing.T) {
	u := localUser(t)
	u.Write(settingsFile, "{}")
	u.Run(0, "enable", "--write")
	const mine = `{"type":"command","command":"mine"}`
	text := u.Read(settingsFile).(string)
	stop := strings.Index(text, `"Stop"`)
	u.Write(settingsFile, text[:stop]+strings.Replace(text[stop:], `"hooks":[`, `"hooks":[`+mine+`,`, 1))
	u.Move("new")
	u.Run(0, "refresh")
	wantClaudeEntries(t, u.Read(settingsFile), u.Bin)
	if got := u.Read(settingsFile).(string); strings.Count(got, mine) != 1 {
		t.Error(got)
	}
	u.Run(0, "disable")
	if got := u.Read(settingsFile); got != `{"hooks":{"Stop":[{"hooks":[`+mine+`]}]}}` {
		t.Errorf("%s", got)
	}
}

// What a person added to our handlers stays too, but nothing that would keep one from
// doing its work.
func TestEnableKeepsAPersonsHandlerSettings(t *testing.T) {
	u := localUser(t)
	settings := func(bin, more, timeout string) string {
		answer := func(event string) string {
			return "[{\"hooks\": [\r\n{\"statusMessage\": \"mine\", \"command\": \"" + localHookCommand(bin, "claude", event) + "\"" + more + ",  \"type\": \"command\", \"timeout\": " + timeout + ", \"x\": [ 1.0 ]}"
		}
		waiter := "{\"asyncRewake\": true, \"once\": false, \"async\": true, \"type\": \"command\", \"command\": \"" + localWaiterCommand(bin) + "\", \"timeout\": 604800}"
		return "{\"hooks\": {\"SessionStart\": " + answer("session-start") + ", " + waiter + "]}],\n\"UserPromptSubmit\": " + answer("prompt") + ", " + waiter +
			"]}],\n\"PostToolUse\": " + answer("tool") + "], \"matcher\": \"*\"}], \"Stop\": [{\"hooks\": [" + waiter + "]}]}}\n"
	}
	u.Write(settingsFile, settings(u.Bin, "", "5"))
	if out := u.Run(0, "enable", "--write"); strings.Contains(out, "changed ") || u.Read(settingsFile) != settings(u.Bin, "", "5") {
		t.Errorf("nothing of ours differs: %s\n%s", out, u.Read(settingsFile))
	}
	for i, command := range [][]string{{"refresh"}, {"enable", "--write"}} {
		u.Move(fmt.Sprint("new", i))
		if out := u.Run(0, command...); strings.Contains(out, "replacing") {
			t.Errorf("%q: %s", command, out)
		}
		if got, want := u.Read(settingsFile), settings(u.Bin, "", "5"); got != want {
			t.Errorf("%q:\n%s\nwant\n%s", command, got, want)
		}
	}
	u.Write(settingsFile, settings(u.Bin, `, "async": true, "asyncRewake": false`, "9"))
	names := "SessionStart timeout, SessionStart async, UserPromptSubmit timeout, UserPromptSubmit async, PostToolUse timeout, PostToolUse async"
	for _, args := range [][]string{{"enable"}, {"enable", "--write"}} {
		if out := u.Run(0, args...); !strings.Contains(out, ", replacing your "+names+"\n") {
			t.Errorf("%q: %s", args, out)
		}
	}
	if got, want := u.Read(settingsFile), settings(u.Bin, `, "async": false, "asyncRewake": false`, "5"); got != want {
		t.Errorf("%s\nwant\n%s", got, want)
	}
}

// Copies of ours, as a merge of two settings files leaves them.
func TestEnableRemovesCopies(t *testing.T) {
	u := localUser(t)
	old := localHookCommand("/old/vecnet", "claude", "prompt")
	u.Write(settingsFile, `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"`+old+`","timeout":9}]},{"hooks":[{"type":"command","command":"`+old+`"}]},{"hooks":[{"type":"command","command":"mine"}]}],"PreToolUse":[{"hooks":[{"type":"command","command":"`+old+`"}]}]}}`)
	u.Run(0, "enable", "--write")
	got := u.Read(settingsFile).(string)
	wantClaudeEntries(t, got, u.Bin)
	if strings.Contains(got, "/old/") || !strings.HasPrefix(got, `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"`+u.Bin) || !strings.Contains(got, `"PreToolUse":[]`) {
		t.Error(got)
	}
}

func TestDisableContinues(t *testing.T) {
	const broken = `{"env": {"KEY": "` + secret + `",}, "x": "/x/vecnet local hook --client claude"}`
	for _, then := range []string{"disable", "enable"} {
		u := localUser(t)
		u.Write("work/settings.json", "{}")
		u.Run(0, "enable", "--write", "--claude-config-dir", filepath.Join(u.Home, "work"))
		good := u.Read(settingsFile)
		u.Write(settingsFile, broken)
		out := u.Run(2, "disable")
		if !strings.Contains(out, filepath.Join(u.Home, settingsFile)) || u.Read(settingsFile) != broken {
			t.Error(out)
		}
		if u.Read("work/settings.json") != "{}" || u.Running() || u.Read(".config/systemd/user/vecnet-local.service") != nil {
			t.Error("the rest is not removed")
		}
		if in := u.Installed(); in == nil || !in.Disabled || len(in.Claude) != 1 || !in.Claude[0].DefaultDir {
			t.Errorf("%+v", in)
		}
		u.Forget()
		u.Run(0, "refresh")
		if n := len(u.runs("systemctl", "")) + len(u.ClaudeRuns("")); n != 0 {
			t.Errorf("refresh made %d runs", n)
		}

		u.Write(settingsFile, good)
		if then == "enable" {
			u.Run(0, "enable", "--write")
			if in := u.Installed(); in.Disabled || !u.Running() {
				t.Errorf("%+v", in)
			}
			wantClaudeEntries(t, u.Read(settingsFile), u.Bin)
		}
		u.Run(0, "disable")
		if u.Installed() != nil || u.Read(settingsFile) != nil {
			t.Errorf("%+v, %q", u.Installed(), u.Read(settingsFile))
		}
	}
}

// A client that was deleted needs no cleaning.
func TestDisableAfterTheClientIsGone(t *testing.T) {
	u := localUser(t)
	u.Write("work/settings.json", "{}")
	u.Run(0, "enable", "--write", "--claude-config-dir", filepath.Join(u.Home, "work"))
	if err := os.RemoveAll(filepath.Join(u.Home, "work")); err != nil {
		t.Fatal(err)
	}
	u.Run(0, "enable", "--write")
	if in := u.Installed(); len(in.Claude) != 2 { // only disable drops one
		t.Errorf("%+v", in.Claude)
	}
	// A link that leads nowhere is a file that is gone.
	u.Write(settingsFile, nil)
	u.Link(filepath.Join(u.Home, settingsFile), "gone.json")
	u.Write(".claude.json", nil)
	if out := u.Run(0, "disable"); !strings.Contains(out, filepath.Join(u.Home, "work")+" is missing") {
		t.Error(out)
	}
	if u.Installed() != nil {
		t.Errorf("%+v", u.Installed())
	}
	if _, err := os.Stat(filepath.Join(u.Home, "work")); !errors.Is(err, fs.ErrNotExist) {
		t.Error("the directory is back")
	}
}

// A directory can be away for a while, for example on a disk that is not mounted.
// enable leaves it alone and says so, and disable still finds it when it is back.
func TestEnableWhileADirectoryIsAway(t *testing.T) {
	for name, move := range map[string]func(dir string, away bool) error{
		"moved": func(dir string, away bool) error {
			if away {
				return os.Rename(dir, dir+".away")
			}
			return os.Rename(dir+".away", dir)
		},
		"unreadable": func(dir string, away bool) error {
			return os.Chmod(filepath.Dir(dir), map[bool]os.FileMode{true: 0, false: 0o700}[away])
		},
	} {
		if name == "unreadable" && os.Geteuid() == 0 {
			continue // root reads it all the same
		}
		u := localUser(t)
		u.Write("disk/work/settings.json", "{}")
		work := filepath.Join(u.Home, "disk/work")
		u.Run(0, "enable", "--write", "--claude-config-dir", work)
		before := u.Installed()
		u.Forget()

		if err := move(work, true); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(filepath.Dir(work), 0o700) }) // so that the home can be deleted
		for _, args := range [][]string{{"enable"}, {"enable", "--write"}} {
			if out := u.Run(0, args...); strings.Count(out, work+" ") != 1 || strings.Contains(out, "change "+work) {
				t.Errorf("%s: %q does not name the directory: %s", name, args, out)
			}
		}
		// Not "nothing to change" first, and the directory after it.
		if out := u.Run(0, "enable"); strings.Contains(out, "there is nothing to change") || strings.Index(out, work+" ") > strings.Index(out, "nothing else to change") {
			t.Errorf("%s: the preview: %s", name, out)
		}
		const missing = " is missing or cannot be read"
		if out := u.Run(0, "status"); strings.Count(out, missing) != 1 || !strings.Contains(out, work+missing) {
			t.Errorf("%s: status: %s", name, out)
		}
		if in := u.Installed(); !reflect.DeepEqual(in, before) || len(u.ClaudeRuns("mcp")) != 0 {
			t.Errorf("%s: %+v, want %+v; %+v", name, in, before, u.ClaudeRuns("mcp"))
		}
		if _, err := os.Stat(work); err == nil {
			t.Errorf("%s: the directory was made again", name)
		}
		if name == "unreadable" { // not known to be gone, so disable keeps it as well
			if out := u.Run(2, "disable"); !strings.Contains(out, work) || len(u.Installed().Claude) != 1 {
				t.Errorf("%s: %+v: %s", name, u.Installed(), out)
			}
		}
		if err := move(work, false); err != nil {
			t.Fatal(err)
		}

		for _, command := range []string{"enable", "status"} {
			if out := u.Run(0, command); strings.Contains(out, work+" ") || strings.Contains(out, missing) {
				t.Errorf("%s: it is back, %s: %s", name, command, out)
			}
			if name == "unreadable" { // that disable has stopped the hub
				break
			}
		}
		u.Run(0, "disable", "--purge")
		if got := u.Read("disk/work/settings.json"); got != "{}" || u.Server("disk/work/.claude.json") != "" {
			t.Errorf("%s: left behind: %q, %q", name, got, u.Server("disk/work/.claude.json"))
		}
	}
}

// The same for links to such directories: they lead nowhere meanwhile.
func TestEnableWhileALinkLeadsNowhere(t *testing.T) {
	u := localUser(t)
	home := func(path string) string { return filepath.Join(u.Home, path) }
	if err := os.Remove(home(".claude")); err != nil {
		t.Fatal(err)
	}
	u.Write("disk/usual/settings.json", "{}")
	u.Write("disk/work/x", "")
	u.Link(home(".claude"), "disk/usual")
	u.Link(home("work"), home("disk/work"))
	move := func(from, to string) {
		t.Helper()
		if err := os.Rename(home(from), home(to)); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{"", home("work"), home(".claude")} {
		u.Env["CLAUDE_CONFIG_DIR"] = dir
		u.Run(0, "enable", "--write")
		before := u.Installed()
		move("disk", "away")
		out := u.Run(0, "enable", "--write")
		if in := u.Installed(); !reflect.DeepEqual(in, before) || strings.Count(out, home("disk/usual")+" is missing") != 1 {
			t.Errorf("%q: %+v, want %+v\n%s", dir, in, before, out)
		}

		// A disable that cannot finish meanwhile keeps what the next one needs. It
		// drops work, which has nothing outside the directory that is gone.
		if dir != home("work") {
			u.Fail["claude mcp remove"] = ""
			u.Run(2, "disable")
			delete(u.Fail, "claude mcp remove")
		}
		move("away", "disk")
		u.Run(0, "enable", "--write")
		u.Run(0, "disable")
		if u.Read("disk/usual/settings.json") != "{}" || u.Read("disk/work/settings.json") != nil || u.Server(".claude.json") != "" {
			t.Errorf("%q: left behind: %q, %q", dir, u.Read("disk/usual/settings.json"), u.Read("disk/work/settings.json"))
		}
	}
}

// ~/.claude.json is not in ~/.claude, and stays when that is deleted.
func TestEnableAfterTheDefaultDirIsGone(t *testing.T) {
	u := localUser(t)
	u.Run(0, "enable", "--write")
	usual := filepath.Join(u.Home, ".claude")
	remove := func() {
		t.Helper()
		if err := os.RemoveAll(usual); err != nil {
			t.Fatal(err)
		}
	}
	remove()
	u.Write("work/settings.json", "{}")
	u.Env["CLAUDE_CONFIG_DIR"] = filepath.Join(u.Home, "work")
	if out := u.Run(0, "enable", "--write"); !strings.Contains(out, usual+" ") {
		t.Error(out)
	}
	if _, err := os.Stat(usual); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the directory was made again: %v", err)
	}
	u.Run(0, "disable")
	if u.Server(".claude.json") != "" || u.Server("work/.claude.json") != "" || u.Read("work/settings.json") != "{}" {
		t.Error("something is left")
	}

	// Claude Code makes the directory again when it starts. What the user writes there
	// is not what the first run added.
	delete(u.Env, "CLAUDE_CONFIG_DIR")
	for _, mine := range []string{`{}`, `{"hooks":{"Stop":[]}}`} {
		u.Write(settingsFile, nil)
		u.Run(0, "enable", "--write")
		remove()
		if out := u.Run(0, "enable", "--write"); !strings.Contains(out, usual+" ") {
			t.Error(out)
		}
		u.Write(settingsFile, mine)
		if out := u.Run(0, "enable", "--write"); strings.Contains(out, usual+" ") {
			t.Error(out)
		}
		wantClaudeEntries(t, u.Read(settingsFile), u.Bin)
		u.Run(0, "disable")
		if got := u.Read(settingsFile); got != mine {
			t.Errorf("%q, want %q", got, mine)
		}

		// The same without an enable that sees the new file.
		u.Write(settingsFile, nil)
		u.Run(0, "enable", "--write")
		u.Write(settingsFile, mine)
		u.Run(0, "disable")
		if got := u.Read(settingsFile); got != mine {
			t.Errorf("disable alone: %q, want %q", got, mine)
		}
	}
}

// Claude Code that was never started has no directory yet. A first run that fails
// must not make the next one take it for one that is away.
func TestEnableBeforeTheFirstStartOfClaude(t *testing.T) {
	u := localUser(t)
	work := filepath.Join(u.Home, "work")
	u.Env["CLAUDE_CONFIG_DIR"] = work
	if out := u.Run(0, "enable"); !strings.Contains(out, "change "+work+"/settings.json") {
		t.Error(out)
	}
	if _, err := os.Stat(work); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the preview made the directory: %v", err)
	}
	u.Fail["systemctl --user restart"] = "no such luck"
	u.Run(2, "enable", "--write")
	delete(u.Fail, "systemctl --user restart")
	if out := u.Run(0, "enable", "--write"); strings.Contains(out, "missing") {
		t.Error(out)
	}
	wantClaudeEntries(t, u.Read("work/settings.json"), u.Bin)
	if u.Server("work/.claude.json") == "" {
		t.Error("no server")
	}
}

// Without the unit's file there is nothing that systemctl could stop, but the link
// that enabled it is still there.
func TestDisableWithoutTheUnitFile(t *testing.T) {
	u := localUser(t)
	const advice = "systemctl --user disable vecnet-local.service"
	for _, args := range [][]string{{"disable"}, {"disable", "--purge"}} {
		u.Run(0, "enable", "--write")
		if out := u.Run(0, "disable"); strings.Contains(out, advice) {
			t.Errorf("nothing is left: %s", out)
		}
		u.Run(0, "enable", "--write")
		u.Write(".config/systemd/user/vecnet-local.service", nil)
		if out := u.Run(2, args...); !strings.Contains(out, advice) || !strings.Contains(out, "systemctl --user stop") {
			t.Errorf("%q beside a hub: %s", args, out)
		}
		u.mu.Lock()
		u.halt()
		u.mu.Unlock()
		for range 2 { // the second time nothing else is left to do
			if out := u.Run(0, args...); !strings.Contains(out, advice) || !strings.Contains(out, u.wanted()) || u.Installed() != nil {
				t.Errorf("%q: %s", args, out)
			}
		}
		if err := os.Remove(u.wanted()); err != nil {
			t.Fatal(err)
		}
		if out := u.Run(0, args...); strings.Contains(out, advice) {
			t.Errorf("%q, and the link is gone: %s", args, out)
		}
	}
}

// Two directories that came to share a settings file: the first one's removal takes
// our handlers out, and what the second one's enable added goes all the same.
func TestDisableWithASharedSettingsFile(t *testing.T) {
	u := localUser(t)
	u.Write(settingsFile, "{}")
	u.Write("work/x", "")
	u.Run(0, "enable", "--write", "--claude-config-dir", filepath.Join(u.Home, "work"))
	u.Write(settingsFile, nil)
	u.Link(filepath.Join(u.Home, settingsFile), filepath.Join(u.Home, "work/settings.json"))
	u.Run(0, "disable")
	if got := u.Read("work/settings.json"); got != nil || u.Installed() != nil {
		t.Errorf("%q, %+v", got, u.Installed())
	}
}

// Without claude nobody can run the command, so the message names the entry.
func TestDisableWithoutClaude(t *testing.T) {
	u := localUser(t)
	u.Run(0, "enable", "--write")
	if err := os.Remove(filepath.Join(u.Env["PATH"], "claude")); err != nil {
		t.Fatal(err)
	}
	out := u.Run(2, "disable")
	if !strings.Contains(out, "delete the entry "+localServer) || !strings.Contains(out, filepath.Join(u.Home, ".claude.json")) || u.Running() {
		t.Error(out)
	}
	u.Write(".claude.json", "{}")
	u.Run(0, "disable")
	if u.Installed() != nil {
		t.Errorf("%+v", u.Installed())
	}
}

// When only the MCP server could not be removed, what enable added to the settings is
// gone all the same. What has those names later is the user's.
func TestDisableForgetsWhatItRemoved(t *testing.T) {
	for _, mine := range []string{`{}`, `{"hooks":{}}`, `{"hooks":{"Stop":[]}}`, `{"hooks":{"Stop":[]},"x":1}`} {
		for _, again := range []bool{false, true} {
			u := localUser(t)
			u.Run(0, "enable", "--write")
			u.Fail["claude mcp remove"] = ""
			u.Run(2, "disable")
			if in := u.Installed(); in == nil || len(in.Claude) != 1 || len(in.Claude[0].Created) != 0 || u.Read(settingsFile) != nil {
				t.Errorf("%+v, %q", in, u.Read(settingsFile))
			}
			u.Write(settingsFile, mine)
			u.Run(2, "disable")
			if got := u.Read(settingsFile); got != mine {
				t.Errorf("the second disable: %q, want %q", got, mine)
			}
			u.Write(settingsFile, mine)
			if again {
				u.Run(0, "enable", "--write")
			}
			delete(u.Fail, "claude mcp remove")
			u.Run(0, "disable")
			if got := u.Read(settingsFile); got != mine || u.Installed() != nil {
				t.Errorf("enable in between %v: %q, want %q", again, got, mine)
			}
		}
	}
}

// A link that leads nowhere at that moment: nothing was removed there, so the next
// disable still needs to know what enable added.
func TestDisableRemembersAFileThatIsAway(t *testing.T) {
	u := localUser(t)
	const mine = `{"x":1}`
	u.Write("disk/settings.json", mine)
	u.Link(filepath.Join(u.Home, settingsFile), filepath.Join(u.Home, "disk/settings.json"))
	u.Run(0, "enable", "--write")
	disk, away := filepath.Join(u.Home, "disk"), filepath.Join(u.Home, "away")
	if err := os.Rename(disk, away); err != nil {
		t.Fatal(err)
	}
	u.Fail["claude mcp remove"] = ""
	u.Run(2, "disable")
	delete(u.Fail, "claude mcp remove")
	if err := os.Rename(away, disk); err != nil {
		t.Fatal(err)
	}
	u.Run(0, "disable")
	if got := u.Read("disk/settings.json"); got != mine || u.Installed() != nil {
		t.Errorf("%q, %+v", got, u.Installed())
	}
}

func TestDisablePurge(t *testing.T) {
	u := localUser(t)
	u.Write(".config/vecnet/local.toml", "[updates]\nauto = true\n")
	kept := func(when string) {
		t.Helper()
		if _, err := os.Stat(u.Paths.DB); err != nil || u.Read(".config/vecnet/local.toml") == nil {
			t.Errorf("%s: the data is gone: %v", when, err)
		}
	}
	u.Run(0, "enable", "--write")
	u.Run(0, "disable")
	kept("disable")

	u.Run(0, "enable", "--write")
	good := u.Read(settingsFile)
	u.Write(settingsFile, good.(string)+"}")
	u.Run(2, "disable", "--purge")
	kept("a client is left")
	u.Write(settingsFile, good)

	u.Run(0, "enable", "--write")
	u.Fail["systemctl --user disable"] = "timed out"
	if out := u.Run(2, "disable", "--purge"); !strings.Contains(out, "timed out") || u.Installed() == nil {
		t.Error(out)
	}
	kept("the service did not stop")
	delete(u.Fail, "systemctl --user disable")

	// Without the unit's file nothing is there to stop, but the hub runs.
	u.Write(".config/systemd/user/vecnet-local.service", nil)
	for _, args := range [][]string{{"disable"}, {"disable", "--purge"}} {
		if out := u.Run(2, args...); !u.Running() || !strings.Contains(out, "systemctl --user stop vecnet-local.service") {
			t.Error(out)
		}
	}
	// Each of the two signs is enough.
	u.mu.Lock()
	u.unlock()
	u.unlock = nil
	u.mu.Unlock()
	u.Run(2, "disable", "--purge")
	kept("a hub answers")
	unlock, err := lockPath(context.Background(), u.Paths.Lock)
	if err != nil {
		t.Fatal(err)
	}
	u.mu.Lock()
	u.halt()
	u.mu.Unlock()
	u.Run(2, "disable", "--purge")
	kept("a hub has the lock")
	unlock()

	u.Run(0, "disable")
	kept("the second disable")
	u.Run(0, "disable", "--purge") // as the first one's output says
	if _, err := os.Stat(u.Paths.Dir); !errors.Is(err, fs.ErrNotExist) || u.Read(".config/vecnet/local.toml") != nil {
		t.Errorf("not deleted: %v", err)
	}
	if _, err := os.Stat(u.Paths.InstallLock); err != nil {
		t.Errorf("the lock: %v", err)
	}
	u.Run(0, "disable", "--purge")
}

// Somebody moved the data to another disk and left a link. Only the link would go.
func TestDisablePurgeRefusesALink(t *testing.T) {
	u := localUser(t)
	u.Write(".config/vecnet/local.toml", "[updates]\nauto = true\n")
	u.Run(0, "enable", "--write")
	u.Run(0, "disable")
	moved := filepath.Join(u.Home, "disk")
	if err := os.Rename(u.Paths.Dir, moved); err != nil {
		t.Fatal(err)
	}
	u.Link(u.Paths.Dir, moved)
	before := tree(t, u.Home)
	if out := u.Run(2, "disable", "--purge"); !strings.Contains(out, u.Paths.Dir) || !strings.Contains(out, "nothing was deleted") {
		t.Error(out)
	}
	if after := tree(t, u.Home); after != before {
		t.Errorf("something was deleted:\n%s\nbefore:\n%s", after, before)
	}
}

// A disable that is cut off in the first client says so in install.json, or the hub's
// next refresh would put the hooks back (C3.2).
func TestDisableSavesDisabledFirst(t *testing.T) {
	u := localUser(t)
	u.Write(settingsFile, "{}")
	u.Run(0, "enable", "--write")
	u.StopAfter("settings")
	u.Run(0, "disable")
	if in := u.Installed(); in == nil || !in.Disabled || len(in.Claude) != 1 || u.Read(settingsFile) != "{}" {
		t.Errorf("%+v, %q", in, u.Read(settingsFile))
	}
	u.Run(0, "refresh")
	if got := u.Read(settingsFile); got != "{}" {
		t.Errorf("refresh put the hooks back: %q", got)
	}
}

// The user saves the settings while disable is about to delete the file.
func TestDisableLooksAgainBeforeItDeletes(t *testing.T) {
	u := localUser(t)
	u.Run(0, "enable", "--write")
	const mine = `{"model":"mine"}`
	settingsBeforeDelete = func() { u.Write(settingsFile, mine) }
	t.Cleanup(func() { settingsBeforeDelete = nil })
	if out := u.Run(2, "disable"); !strings.Contains(out, filepath.Join(u.Home, settingsFile)) || !strings.Contains(out, "changed the file meanwhile") {
		t.Error(out)
	}
	if got := u.Read(settingsFile); got != mine {
		t.Errorf("%q", got)
	}
	settingsBeforeDelete = nil
	u.Run(0, "disable")
	if got := u.Read(settingsFile); got != mine || u.Installed() != nil {
		t.Errorf("%q, %+v", got, u.Installed())
	}
}

func TestInstallLock(t *testing.T) {
	u := localUser(t)
	u.Run(0, "enable", "--write")
	for _, args := range [][]string{{"disable", "--purge"}, {"enable", "--write"}, {"refresh"}} {
		switch args[0] {
		case "enable":
			// The purge took the hub's database with it.
			u = localUser(t)
			u.Run(0, "enable", "--write")
			u.HubVersion("0.3.0")
		case "refresh":
			u.Move("new")
		}
		unlock, err := lockPath(context.Background(), u.Paths.InstallLock)
		if err != nil {
			t.Fatal(err)
		}
		u.Forget()
		before := tree(t, u.Home)
		done := make(chan string, 1)
		go func() {
			defer close(done) // also when Run ends the test
			done <- u.Run(0, args...)
		}()
		select {
		case out := <-done:
			t.Errorf("%q did not wait: %s", args, out)
		case <-time.After(700 * time.Millisecond):
			if after := tree(t, u.Home); after != before || len(u.Systemctl()) != 0 {
				t.Errorf("%q did not wait: %q", args, u.Systemctl())
			}
			unlock()
			<-done
		}
		if len(u.Systemctl()) == 0 {
			t.Errorf("%q did nothing", args)
		}
	}
}

func TestRefresh(t *testing.T) {
	u := localUser(t)
	if out := u.Run(0, "refresh"); out != "" || len(u.runs("systemctl", "")) != 0 {
		t.Errorf("without install.json: %q", out)
	}
	u.Run(0, "enable", "--write")
	u.Forget()
	u.Write("work/settings.json", "{}")
	u.Env["CLAUDE_CONFIG_DIR"] = filepath.Join(u.Home, "work")
	programs := u.Env["PATH"]
	u.Env["PATH"] = t.TempDir() // the hub's own PATH has no claude
	u.Link(filepath.Join(u.Env["PATH"], "systemctl"), filepath.Join(programs, "systemctl"))
	u.also = u.Env["PATH"]
	u.Move("new")
	u.Run(0, "refresh")
	wantClaudeEntries(t, u.Read(settingsFile), u.Bin)
	if got := u.Systemctl(); !slices.Equal(got, []string{"daemon-reload"}) {
		t.Errorf("%q", got)
	}
	if u.Server(".claude.json") != u.Bin+" local mcp --client claude" || u.Read("work/settings.json") != "{}" || u.Read("work/.claude.json") != nil {
		t.Error("the server is old, or another client was added")
	}
	if in := u.Installed(); in.Bin != u.Bin || in.Hub != u.Bin+"-hub" || len(in.PendingUnitSHA256) != 0 || len(in.Claude) != 1 {
		t.Errorf("%+v", in)
	}
	if unit := u.Read(".config/systemd/user/vecnet-local.service").(string); !strings.Contains(unit, u.Bin+"-hub") {
		t.Error(unit)
	}
	u.Forget()
	u.Run(0, "refresh")
	if len(u.Systemctl())+len(u.ClaudeRuns("mcp")) != 0 {
		t.Error("the second refresh changed something")
	}

	// A version that cannot be read is no reason to stop waking sessions.
	u.ClaudeVersion("what?")
	u.Move("newer")
	u.Run(0, "refresh")
	wantClaudeEntries(t, u.Read(settingsFile), u.Bin)

	// R14: systemd may still have a unit of a failed run.
	raw := u.Read(".local/share/vecnet/local/install.json").(string)
	u.Write(".local/share/vecnet/local/install.json", strings.Replace(raw, `"pending_unit_sha256": []`, `"pending_unit_sha256": ["other"]`, 1))
	if out := u.Run(0, "refresh"); !strings.Contains(out, "vecnet local enable --write") || !slices.Equal(u.Installed().PendingUnitSHA256, []string{"other"}) {
		t.Errorf("%s\n%+v", out, u.Installed())
	}
	u.Forget()
	u.Env["PATH"], u.Env["CLAUDE_CONFIG_DIR"] = programs, ""
	u.Run(0, "enable", "--write")
	if u.Restarts() != 1 || len(u.Installed().PendingUnitSHA256) != 0 {
		t.Errorf("%d restarts, %+v", u.Restarts(), u.Installed())
	}
}

// npmInstalled makes the user's vecnet a global npm install on a machine that is no
// container, whatever runs this test.
func npmInstalled(t *testing.T, u *localUserEnv) *selfupdate.System {
	t.Helper()
	u.Prefix = filepath.Join(u.Home, "npm")
	u.Write("npm/lib/node_modules/vecnet/package.json", `{"name":"vecnet","version":"`+packageVersion+`"}`)
	npm, err := os.ReadFile(filepath.Join(u.Env["PATH"], "systemctl")) // the fakes differ only in their names
	if err = errors.Join(err, os.WriteFile(filepath.Join(u.Env["PATH"], "npm"), npm, 0o700), os.MkdirAll(filepath.Join(u.Prefix, "bin"), 0o700)); err != nil {
		t.Fatal(err)
	}
	sys := selfupdate.DefaultSystem()
	sys.GOARCH = "amd64"
	stat, read := sys.Stat, sys.ReadFile
	sys.Stat = func(path string) (fs.FileInfo, error) {
		if !strings.HasPrefix(path, u.Home+"/") {
			return nil, fs.ErrNotExist
		}
		return stat(path)
	}
	sys.ReadFile = func(path string) ([]byte, error) {
		if !strings.HasPrefix(path, u.Home+"/") {
			return nil, fs.ErrNotExist
		}
		return read(path)
	}
	old := localUpdateSystem
	localUpdateSystem = func() selfupdate.System { return sys }
	t.Cleanup(func() { localUpdateSystem = old })
	return &sys
}

func TestEnableAutoUpdate(t *testing.T) {
	const config, about = ".config/vecnet/local.toml", "about 75 MB"
	const again = ". The hub looks again at its next check. To make it look at once: systemctl --user restart vecnet-local.service."
	auto := func(u *localUserEnv) bool {
		t.Helper()
		c, err := localconfig.Load(u.Paths.Config)
		if err != nil {
			t.Fatal(err)
		}
		return c.UpdatesAuto
	}
	t.Run("sets the key", func(t *testing.T) {
		u := localUser(t)
		npmInstalled(t, u)
		u.Status = func(st *localapi.Status) { st.Updates.State, st.Updates.Reason = "current", "" }
		u.Env["NPM_CONFIG_USERCONFIG"], u.Env["npm_config_prefix"] = "/nonexistent", "/nonexistent" // the service lacks them
		out := u.Run(0, "enable", "--auto-update")
		if !strings.Contains(out, u.Paths.Config) || !strings.Contains(out, about) || strings.Contains(out, "cannot") || u.Read(config) != nil {
			t.Errorf("preview: %s\n%v", out, u.Read(config))
		}
		if out = u.Run(0, "enable", "--write"); u.Read(config) != nil || strings.Contains(out, "update") {
			t.Errorf("without the flag: %s\n%v", out, u.Read(config))
		}
		if out = u.Run(0, "enable", "--auto-update", "--write"); !auto(u) || !strings.Contains(out, about) || strings.Contains(out, "cannot") {
			t.Errorf("%s", out)
		}
		if st, err := os.Stat(u.Paths.Config); err != nil || st.Mode() != 0o600 || u.Restarts() != 1 {
			t.Errorf("%v, %v; %d restarts", st, err, u.Restarts())
		}
		if out = u.Run(0, "enable", "--auto-update"); !strings.Contains(out, "there is nothing to change") {
			t.Errorf("preview with the key set: %s", out)
		}
		u.Write(config, "# mine\n[updates]\nauto = true # yes\n[web]\nlist = true\n")
		u.Run(0, "enable", "--write")
		u.Run(0, "disable")
		if got := u.Read(config); got != "# mine\n[updates]\nauto = true # yes\n[web]\nlist = true\n" {
			t.Errorf("without the flag the file became %q", got)
		}
		if n := len(u.runs("npm", "")) - len(u.runs("npm", "prefix -g")); n != 0 {
			t.Errorf("npm ran %d other commands", n)
		}
	})
	for name, c := range map[string]struct {
		change func(u *localUserEnv, sys *selfupdate.System)
		says   string
	}{
		"container": {func(u *localUserEnv, _ *selfupdate.System) { u.Env["container"] = "podman" }, "container"},
		"development build": {func(u *localUserEnv, _ *selfupdate.System) {
			buildinfo.Version, u.HubSays, u.Stuck = "dev", "dev", true
			u.HubVersion("dev")
		}, "development build"},
		"not writable": {func(_ *localUserEnv, sys *selfupdate.System) {
			sys.Writable = func(path string) bool { return filepath.Base(path) != "node_modules" }
		}, "write"},
		"no npm":         {func(u *localUserEnv, _ *selfupdate.System) { _ = os.Remove(filepath.Join(u.Env["PATH"], "npm")) }, "npm was not found"},
		"another prefix": {func(u *localUserEnv, _ *selfupdate.System) { u.Prefix = "/usr" }, "another directory"},
		"the latest failed": {func(u *localUserEnv, _ *selfupdate.System) {
			u.Prefix = "/usr"
			u.Write(".local/share/vecnet/local/update.json", `{"last_version":"0.3.1","failed_version":"0.4.9"}`)
		}, "npm install -g vecnet, once a release is out that is newer than 0.4.9, which failed here"},
	} {
		t.Run(name, func(t *testing.T) {
			u := localUser(t)
			c.change(u, npmInstalled(t, u))
			for _, args := range [][]string{{"enable", "--auto-update"}, {"enable", "--auto-update", "--write"}} {
				out := u.Run(0, args...)
				_, why, found := strings.Cut(out, "automatic updates cannot run here: ")
				if !found || !strings.Contains(why, c.says) || !strings.Contains(why, "npm install -g vecnet") || strings.Contains(out, about) ||
					strings.Contains(why, again) != (name != "development build") { // that one never looks
					t.Errorf("%q: %s", args, out)
				}
			}
			if !auto(u) || !u.Running() {
				t.Errorf("auto %v, running %v", auto(u), u.Running())
			}
		})
	}
	// The key survives disable, so a later enable finds it.
	t.Run("on from before", func(t *testing.T) {
		u := localUser(t)
		npmInstalled(t, u)
		says := "automatic updates are on. To turn them off, set auto = false under [updates] in " + u.Paths.Config
		count := func(want int, args ...string) {
			t.Helper()
			if out := u.Run(0, args...); strings.Count(out, "automatic updates are on") != want || strings.Count(out, says+"\n") != want {
				t.Errorf("%q: want it %d times: %s", args, want, out)
			}
		}
		count(0, "enable")
		count(0, "enable", "--write")
		count(0, "enable", "--auto-update", "--write")
		u.Run(0, "disable")
		for _, args := range [][]string{{"enable"}, {"enable", "--write"}, {"enable"}, {"enable", "--write"}} {
			count(1, args...)
		}
		for _, text := range []string{"[updates]\nauto = false\n", "[web]\nlist = true\n", "[updates\n"} {
			u.Write(config, text)
			count(0, "enable", "--write")
		}
	})
	t.Run("the hub has not looked again", func(t *testing.T) {
		u := localUser(t)
		npmInstalled(t, u)
		u.Run(0, "enable", "--auto-update", "--write")
		u.Status = func(st *localapi.Status) {
			st.Updates = localapi.StatusUpdates{Auto: true, State: "unavailable", Reason: selfupdate.ReasonNoNPM + "; more"}
		}
		for _, args := range [][]string{{"enable", "--auto-update"}, {"enable", "--auto-update", "--write"}} {
			out := u.Run(0, args...)
			if want := "the hub could not update itself when it last looked: npm was not found or does not work" + again; !strings.Contains(out, want) || strings.Contains(out, about) {
				t.Errorf("%q lacks %q: %s", args, want, out)
			}
		}
		if out := u.Run(0, "enable", "--write"); strings.Contains(out, "npm") {
			t.Errorf("without the flag: %s", out)
		}
	})
	t.Run("damaged file", func(t *testing.T) {
		u := localUser(t)
		npmInstalled(t, u)
		u.Write(config, "[updates\n")
		for _, args := range [][]string{{"enable", "--auto-update"}, {"enable", "--auto-update", "--write"}} {
			if out := u.Run(2, args...); !strings.Contains(out, u.Paths.Config) || strings.Contains(out, about) {
				t.Errorf("%q: %s", args, out)
			}
		}
		wantClaudeEntries(t, u.Read(settingsFile), u.Bin) // the rest is done
		if u.Read(config) != "[updates\n" {
			t.Errorf("%q", u.Read(config))
		}
	})
}

func TestStatusSaysRolledBack(t *testing.T) {
	u := localUser(t)
	u.Run(0, "enable", "--write")
	const why = "installed vecnet-hub binary did not run; the hub keeps running 0.3.1, which is installed again"
	const again = ". The hub looks again at its next check. To make it look at once: systemctl --user restart vecnet-local.service"
	for name, c := range map[string]struct {
		updates localapi.StatusUpdates
		line    string
	}{
		"rolled back": {localapi.StatusUpdates{Auto: true, State: "failed", Latest: "0.3.2", Reason: why, FailedVersion: "0.3.2", FailedReason: why},
			"updates: failed, latest 0.3.2. 0.3.2 failed, and 0.3.1 is running: " + why},
		"and turned off": {localapi.StatusUpdates{State: "off", Latest: "0.3.2", Reason: why, FailedVersion: "0.3.2", FailedReason: why},
			"updates: off, latest 0.3.2. 0.3.2 failed, and 0.3.1 is running: " + why},
		"a later job failed": {localapi.StatusUpdates{Auto: true, State: "failed", Latest: "0.3.3", Reason: "npm install failed", FailedVersion: "0.3.2", FailedReason: why},
			"updates: failed (npm install failed), latest 0.3.3. 0.3.2 failed, and 0.3.1 is running: " + why},
		"unavailable": {localapi.StatusUpdates{Auto: true, State: "unavailable", Reason: selfupdate.ReasonContainer},
			"updates: unavailable (the hub runs in a container)" + again},
		"unavailable after a failure": {localapi.StatusUpdates{Auto: true, State: "unavailable", Latest: "0.3.2", Reason: selfupdate.ReasonNotWritable + "; " + why + "; more", FailedVersion: "0.3.2", FailedReason: why},
			"updates: unavailable (you cannot write to npm's global directory; more), latest 0.3.2" + again + ". 0.3.2 failed, and 0.3.1 is running: " + why},
		"unavailable, and more": {localapi.StatusUpdates{Auto: true, State: "unavailable", Reason: selfupdate.ReasonNoNPM + "; more"},
			"updates: unavailable (npm was not found or does not work; more)" + again},
		"development build": {localapi.StatusUpdates{Auto: true, State: "unavailable", Reason: selfupdate.ReasonDevelopment}, "updates: unavailable (this is a development build)"},
		"unknown reason":    {localapi.StatusUpdates{Auto: true, State: "unavailable", Reason: "new_code"}, "updates: unavailable (new_code)" + again},
		"current":           {localapi.StatusUpdates{Auto: true, State: "current", Latest: "0.3.1"}, "updates: current, latest 0.3.1"},
		"off":               {localapi.StatusUpdates{State: "off"}, "updates: off"},
	} {
		u.Status = func(st *localapi.Status) { st.Updates = c.updates }
		if out := u.Run(0, "status"); !strings.Contains(out, "\n"+c.line+"\n") || !strings.HasPrefix(out, "local hub 0.3.1, ") {
			t.Errorf("%s: no line %q in:\n%s", name, c.line, out)
		}
	}
}

// After `npm install -g vecnet` by hand the hub goes on with the version before.
func TestStatusSaysThatTheHubIsOlder(t *testing.T) {
	u := localUser(t)
	u.Run(0, "enable", "--write")
	off := localapi.StatusUpdates{State: "off"}
	for _, c := range []struct {
		program, hub string
		updates      localapi.StatusUpdates
		says         bool
	}{
		{"0.3.10", "0.3.9", off, true},
		{"0.3.1", "0.3.1", off, false},
		{"0.3.1", "0.3.2", off, false}, // a shell with an old copy of vecnet
		{"dev", "0.3.1", off, false},
		{"0.3.1", "dev", off, false},
		// The hub itself is about to start it, or has found that it does not work.
		{"0.3.2", "0.3.1", localapi.StatusUpdates{Auto: true, State: "installing", Latest: "0.3.2"}, false},
		{"0.3.3", "0.3.1", localapi.StatusUpdates{Auto: true, State: "installing", Latest: "0.3.2"}, true},
		{"0.3.2", "0.3.1", localapi.StatusUpdates{Auto: true, State: "installing", Latest: ""}, true},
		{"0.3.2", "0.3.1", localapi.StatusUpdates{Auto: true, State: "failed", Latest: "0.3.2", FailedVersion: "0.3.2", FailedReason: "it did not run"}, false},
		{"0.3.2", "0.3.1", localapi.StatusUpdates{Auto: true, State: "failed", Latest: "0.3.2", Reason: "npm install failed"}, true},
		{"0.3.2", "0.3.1", localapi.StatusUpdates{Auto: true, State: "unavailable", Reason: "not_writable", FailedVersion: "0.3.2", FailedReason: "it did not run"}, false},
		{"0.3.2", "0.3.1", localapi.StatusUpdates{State: "off", FailedVersion: "0.3.2", FailedReason: "its hub did not start"}, false},
		{"0.3.3", "0.3.1", localapi.StatusUpdates{Auto: true, State: "failed", Latest: "0.3.2", FailedVersion: "0.3.2", FailedReason: "it did not run"}, true},
	} {
		buildinfo.Version = c.program
		u.HubVersion(c.hub)
		u.Status = func(st *localapi.Status) { st.Updates = c.updates }
		out := u.Run(0, "status")
		line := "\nthis vecnet is " + c.program + ", and the hub still runs " + c.hub + ". Run: vecnet local enable --write\n"
		if strings.Contains(out, line) != c.says || strings.Contains(out, "still runs") != c.says {
			t.Errorf("%+v:\n%s", c, out)
		}
	}
}

// `vecnet repair` does not move the hub of vecnet local, so it says when that is older.
func TestRepairNamesAnOlderLocalHub(t *testing.T) {
	u := localUser(t)
	repair := func(args ...string) string {
		t.Helper()
		u.settle()
		defer u.settle()
		var out, errs bytes.Buffer
		if code := RunContext(context.Background(), append([]string{"repair"}, args...), strings.NewReader(""), &out, &errs, func(k string) string { return u.Env[k] }); code != 0 {
			t.Fatalf("vecnet repair %q: exit %d\n%s%s", args, code, out.String(), errs.String())
		}
		return out.String()
	}
	const line = "vecnet local: this vecnet is 0.3.10, and the hub still runs 0.3.9. Run: vecnet local enable --write\n"
	check := func(when string, says bool) {
		t.Helper()
		for _, args := range [][]string{{}, {"--status"}} {
			out := repair(args...)
			if !strings.HasPrefix(out, "local repair ") || strings.Contains(out, line) != says || strings.Contains(out, "vecnet local") != says {
				t.Errorf("%s, repair %q:\n%s", when, args, out)
			}
		}
	}
	buildinfo.Version = "0.3.10"
	u.HubVersion("0.3.9")
	check("not enabled", false)
	buildinfo.Version = packageVersion
	u.HubVersion(packageVersion)
	u.Run(0, "enable", "--write")
	check("same version", false)
	buildinfo.Version = "0.3.10"
	u.HubVersion("0.3.9")
	check("older hub", true)
	if out := repair("--json"); strings.Contains(out, "still runs") || !strings.Contains(out, `"state"`) {
		t.Errorf("--json:\n%s", out)
	}
	// A hub that still runs although a disable did not come to its end, or that nobody enabled.
	const path = ".local/share/vecnet/local/install.json"
	raw := u.Read(path).(string)
	var in map[string]any
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		t.Fatal(err)
	}
	in["disabled"] = true
	off, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	u.Write(path, string(off))
	if in := u.Installed(); in == nil || !in.Disabled {
		t.Fatalf("install.json: %+v", in)
	}
	check("half disabled", false)
	u.Write(path, nil)
	check("no install.json", false)
	u.Write(path, raw)
	check("again", true)
	// A hub that hangs does not hold up the repair, whose work is done.
	socket, note := u.Paths.Socket, localNoteTime
	defer func() { localNoteTime = note }()
	if err := os.Rename(socket, socket+".kept"); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("unix", socket) // connects, and never answers
	if err != nil {
		t.Fatal(err)
	}
	localNoteTime = 100 * time.Millisecond
	start := time.Now()
	check("silent hub", false)
	if took := time.Since(start); took > localCallTime {
		t.Errorf("a silent hub held up two repairs for %s", took)
	}
	localNoteTime = note
	if err := errors.Join(ln.Close(), os.Rename(socket+".kept", socket)); err != nil {
		t.Fatal(err)
	}
	check("answers again", true)
	buildinfo.Version = packageVersion
	u.HubVersion(packageVersion)
	u.Run(0, "disable")
	buildinfo.Version = "0.3.10"
	check("disabled", false)
}

func TestStatusText(t *testing.T) {
	u := localUser(t)
	u.Run(0, "enable", "--write")
	localSession(u.Hub, 100, idA)
	u.Status = func(st *localapi.Status) {
		st.StorageError = "disk full"
		st.Updates = localapi.StatusUpdates{Auto: true, State: "failed", Latest: "0.3.2", FailedVersion: "0.3.2", FailedReason: "it did not run"}
	}
	settings := filepath.Join(u.Home, settingsFile)
	out := u.Run(0, "status")
	for _, want := range []string{
		"local hub " + packageVersion + ", running since ", "sessions: 1 running, 1 listed", "claude: ok", "storage error: disk full",
		"updates: failed", "0.3.2", "it did not run", "vecnet-local.service: active, enabled", settings, "Node",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	for _, not := range []string{localapi.TextAgyStatus, "enable-linger", "drop-in"} {
		if strings.Contains(out, not) {
			t.Errorf("%q in:\n%s", not, out)
		}
	}

	raw := u.Read(".local/share/vecnet/local/install.json").(string)
	u.Write(".local/share/vecnet/local/install.json", strings.Replace(raw, `"agy": null`, `"agy": {"hooks": "/h", "mcp": "/m", "created": []}`, 1))
	u.Linger, u.DropIns = false, "/x/y.conf"
	out = u.Run(0, "status")
	for _, want := range []string{localapi.TextAgyStatus, "loginctl enable-linger", "/x/y.conf"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}

	u.mu.Lock()
	u.halt()
	u.mu.Unlock()
	out = u.Run(2, "status")
	for _, want := range []string{"vecnet-local.service: inactive, enabled", settings, localapi.TextAgyStatus, "vecnet local enable --write"} {
		if !strings.Contains(out, want) {
			t.Errorf("hub down: no %q in:\n%s", want, out)
		}
	}
	u.Fail["systemctl"] = "no bus"
	if out = u.Run(2, "status"); !strings.Contains(out, "vecnet-local.service: unknown") || !strings.Contains(out, settings) {
		t.Error(out)
	}
}

const (
	agyHooksFile    = ".gemini/config/hooks.json"
	agyServersFile  = ".gemini/config/mcp_config.json"
	agySettingsFile = ".gemini/antigravity-cli/settings.json"
)

// agyFixtures are agy's two files as people have them, the hooks first; nil is no file.
var agyFixtures = map[string][2]any{
	"compact": {
		`{"mine":{"PreInvocation":[{"type":"command","command":"mine"}]},"off":{"enabled":false}}`,
		`{"mcpServers":{"other":{"command":"other","env":{"KEY":"` + secret + `"}}}}`,
	},
	"CRLF": {
		"{\r\n  \"mine\": {\r\n    \"Stop\": []\r\n  }\r\n}\r\n",
		"{\r\n  \"mcpServers\": {\r\n    \"other\": {\r\n      \"url\": \"https://" + secret + ".example\"\r\n    }\r\n  }\r\n}\r\n",
	},
	"first start of agy": {nil, ""},
	"no files":           {nil, nil},
	"empty objects":      {"{}", `{"mcpServers": {}}`},
	"other members":      {"\n", "{\n  \"theme\": 1\n}"},
}

// wantAgyEntries wants the group and the server of C8.3 in agy's files, word for word.
func wantAgyEntries(t *testing.T, u *localUserEnv) {
	t.Helper()
	hook := func(event string) string {
		return `[{"type": "command", "command": "exec ` + u.Bin + ` local hook --client agy --event ` + event + `", "timeout": 5}]`
	}
	for file, want := range map[string]string{
		agyHooksFile: `{"SessionStart": ` + hook("session-start") + `, "PreInvocation": ` + hook("pre-invocation") + `, "Stop": ` + hook("stop") + `}`,
		agyServersFile: `{"command": "` + u.Bin + `", "args": ["local", "mcp", "--client", "agy"], "timeoutSeconds": -1, "tools": {
			"vecnet_sessions": {"eager": true}, "vecnet_send": {"eager": true}, "vecnet_reply": {"eager": true},
			"vecnet_inbox": {"eager": true}, "vecnet_thread": {"eager": true}, "vecnet_wait": {"eager": true, "background": "always"}}}`,
	} {
		all := agyObject(t, u, file)
		if file == agyServersFile {
			all, _ = all["mcpServers"].(map[string]any)
		}
		var entry any
		if err := json.Unmarshal([]byte(want), &entry); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(all["vecnet-local"], entry) {
			t.Errorf("%s has %v\nwant %v", file, all["vecnet-local"], entry)
		}
	}
}

func agyObject(t *testing.T, u *localUserEnv, file string) (all map[string]any) {
	t.Helper()
	text, _ := u.Read(file).(string)
	if err := json.Unmarshal([]byte(text), &all); err != nil {
		t.Fatalf("%s: %v: %q", file, err, text)
	}
	return all
}

func TestEnableAgy(t *testing.T) {
	for name, before := range agyFixtures {
		t.Run(name, func(t *testing.T) {
			u := localUser(t)
			u.Write(agySettingsFile, "{}")
			u.Write(agyHooksFile, before[0])
			u.Write(agyServersFile, before[1])
			start := tree(t, u.Home)
			hooks, servers := filepath.Join(u.Home, agyHooksFile), filepath.Join(u.Home, agyServersFile)
			if out := u.Run(0, "enable"); !strings.Contains(out, "change "+hooks+": ") || !strings.Contains(out, "change "+servers+": ") {
				t.Errorf("the preview: %s", out)
			}
			if after := tree(t, u.Home); after != start {
				t.Errorf("the preview changed something:\n%s\nbefore:\n%s", after, start)
			}

			u.Run(0, "enable", "--write")
			wantAgyEntries(t, u)
			for i, all := range []map[string]any{agyObject(t, u, agyHooksFile), agyObject(t, u, agyServersFile)} {
				was := map[string]any{}
				if text, _ := before[i].(string); strings.TrimSpace(text) != "" {
					if err := json.Unmarshal([]byte(text), &was); err != nil {
						t.Fatal(err)
					}
				}
				if i == 1 {
					all, _ = all["mcpServers"].(map[string]any)
					was, _ = was["mcpServers"].(map[string]any)
				}
				delete(all, "vecnet-local")
				if len(all)+len(was) > 0 && !reflect.DeepEqual(all, was) {
					t.Errorf("the other entries are now %v, were %v", all, was)
				}
			}
			first := tree(t, filepath.Join(u.Home, ".gemini"))
			u.Run(0, "enable", "--write")
			if out := u.Run(0, "enable"); strings.Contains(out, "change ") || tree(t, filepath.Join(u.Home, ".gemini")) != first || u.Restarts() != 1 {
				t.Errorf("the second enable changed something: %s", out)
			}

			u.Move("new")
			u.Run(0, "refresh")
			wantAgyEntries(t, u)

			u.Run(0, "disable")
			u.Run(0, "disable")
			if got := [2]any{u.Read(agyHooksFile), u.Read(agyServersFile)}; got != before {
				t.Errorf("\n%q\n%q", before, got)
			}
			if u.Installed() != nil || u.Read(agySettingsFile) != "{}" {
				t.Errorf("%+v, %q", u.Installed(), u.Read(agySettingsFile))
			}
		})
	}
}

func TestAgyFound(t *testing.T) {
	for _, dir := range []string{".gemini/config", ".gemini/antigravity-cli", ".gemini", ""} {
		u := localUser(t)
		found := strings.Contains(dir, "/")
		if err := os.MkdirAll(filepath.Join(u.Home, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		u.Run(0, "enable")
		u.Run(0, "enable", "--write")
		if in := u.Installed(); (in.Agy != nil) != found {
			t.Errorf("%q: %+v", dir, in.Agy)
		}
		out := u.Run(0, "status")
		if strings.Contains(out, localapi.TextAgyStatus) != found || strings.Contains(out, "agy: hooks in "+filepath.Join(u.Home, agyHooksFile)) != found {
			t.Errorf("%q: %s", dir, out)
		}
		if found {
			wantAgyEntries(t, u)
			continue
		}
		if files, _ := os.ReadDir(filepath.Join(u.Home, ".gemini")); len(files) != 0 {
			t.Errorf("%q: %v", dir, files)
		}
		// refresh does not add a client, as for Claude Code. enable does, and says what
		// an agy that is open now gets.
		u.Write(agySettingsFile, "{}")
		u.Run(0, "refresh")
		if u.Installed().Agy != nil || u.Read(agyHooksFile) != nil {
			t.Errorf("%q: refresh added agy", dir)
		}
		if out := u.Run(0, "enable", "--write"); !strings.Contains(out, "join at their next prompt") || !strings.Contains(out, "when they are started again") {
			t.Errorf("%q: %s", dir, out)
		}
		wantAgyEntries(t, u)
	}

	// agy alone is a client too.
	u := localUser(t)
	u.Write(agySettingsFile, "{}")
	if err := errors.Join(os.Remove(filepath.Join(u.Home, ".claude")), os.Remove(filepath.Join(u.Env["PATH"], "claude"))); err != nil {
		t.Fatal(err)
	}
	if out := u.Run(0, "enable", "--write"); strings.Contains(out, "no client") || strings.Contains(out, "Claude Code") {
		t.Error(out)
	}
	wantAgyEntries(t, u)
}

func TestAgyRules(t *testing.T) {
	read := []string{"mcp(vecnet-local/vecnet_wait)", "mcp(vecnet-local/vecnet_inbox)", "mcp(vecnet-local/vecnet_sessions)"}
	send := []string{localapi.TextSendGate, "mcp(vecnet-local/vecnet_send)", "mcp(vecnet-local/vecnet_reply)"}
	all := slices.Concat(read, send)
	for settings, want := range map[string][]string{
		``:                                     all,
		`{"trustedWorkspaces": ["/private"]}`:  all,
		`{"toolPermission": "request-review"}`: all,
		`not JSON`:                             all,
		`{"permissions": "x", "toolPermission": 1}`:                                                all,
		`{"toolPermission": "always-proceed"}`:                                                     nil,
		`{"permissions": {"allow": ["mcp(vecnet-local/*)"]}}`:                                      nil,
		`{"permissions": {"allow": ["mcp(*)"]}}`:                                                   nil,
		`{"permissions": {"allow": ["mcp(vecnet-local/vecnet_wait)", "command(git)"]}}`:            slices.Concat(read[1:], send),
		`{"permissions": {"allow": ["` + strings.Join(read, `", "`) + `"]}}`:                       send,
		`{"permissions": {"allow": ["` + strings.Join(send[1:], `", "`) + `", "` + secret + `"]}}`: read,
	} {
		u := localUser(t)
		u.Write(agySettingsFile, settings)
		for _, args := range [][]string{{"enable"}, {"enable", "--write"}} {
			out := u.Run(0, args...)
			var got []string
			for line := range strings.Lines(out) {
				if line = strings.TrimSpace(line); line == localapi.TextSendGate || strings.HasPrefix(line, "mcp(") {
					got = append(got, line)
				}
			}
			if !slices.Equal(got, want) {
				t.Errorf("%s, %q: %q\nwant %q", settings, args, got, want)
			}
			if strings.Contains(out, filepath.Join(u.Home, agySettingsFile)) != (len(want) > 0) || strings.Contains(out, "/private") {
				t.Errorf("%s, %q: %s", settings, args, out)
			}
		}
		if u.Read(agySettingsFile) != settings {
			t.Errorf("the settings are now %q", u.Read(agySettingsFile))
		}
	}
}

func TestAgyForeignEntry(t *testing.T) {
	hook := func(command string) string { return `[{"type": "command", "command": "` + command + `"}]` }
	const servers = `{"mcpServers": {"vecnet-local": `
	for name, c := range map[string]struct{ file, content string }{
		"another hook":            {agyHooksFile, `{"vecnet-local": {"Stop": ` + hook("mine "+secret) + `}}`},
		"a hook for a tool":       {agyHooksFile, `{"vecnet-local": {"PreToolUse": [{"matcher": "x", "hooks": ` + hook("mine") + `}]}}`},
		"hooks of a profile":      {agyHooksFile, `{"vecnet-local": {"enabled": true, "PreInvocation": ` + hook(agyHookCommand("/opt/vecnet", "local", "pre-invocation", "")) + `}}`},
		"no group":                {agyHooksFile, `{"vecnet-local": "` + secret + `"}`},
		"another server":          {agyServersFile, servers + `{"command": "mine", "args": ["mcp"], "env": {"K": "` + secret + `"}}}}`},
		"the server of a profile": {agyServersFile, servers + `{"command": "/opt/vecnet", "args": ["--net", "local", "mcp"]}}}`},
		"a remote server":         {agyServersFile, servers + `{"url": "https://` + secret + `.example"}}}`},
		"no server":               {agyServersFile, servers + `["` + secret + `"]}}`},
	} {
		u := localUser(t)
		u.Write(agySettingsFile, "{}")
		u.Write(c.file, c.content)
		for _, args := range [][]string{{"enable"}, {"enable", "--write"}} {
			if out := u.Run(2, args...); !strings.Contains(out, " vecnet-local in "+filepath.Join(u.Home, c.file)+" runs something else") {
				t.Errorf("%s, %q: %s", name, args, out)
			}
		}
		other := map[string]string{agyHooksFile: agyServersFile, agyServersFile: agyHooksFile}[c.file]
		if u.Read(c.file) != c.content || u.Read(other) == nil {
			t.Errorf("%s: %q, and the other file %q", name, u.Read(c.file), u.Read(other))
		}
		wantClaudeEntries(t, u.Read(settingsFile), u.Bin)
		u.Run(0, "disable")
		if u.Read(c.file) != c.content || u.Read(other) != nil || u.Installed() != nil {
			t.Errorf("%s, after disable: %q, %q, %+v", name, u.Read(c.file), u.Read(other), u.Installed())
		}
	}

	// What somebody added to our group stays: beside our handler, for an event that we
	// do not use, and in agy's own form of the file.
	u := localUser(t)
	u.Write(agySettingsFile, "{}")
	u.Run(0, "enable", "--write")
	const mine = `{"type":"command","command":"mine"}`
	text := u.Read(agyHooksFile).(string)
	u.Write(agyHooksFile, strings.Replace(strings.Replace(text, `"Stop":[`, `"Stop":[`+mine+`,`, 1), `{"SessionStart"`, `{"PostInvocation":[`+mine+`],"PreToolUse":null,"SessionStart"`, 1))
	u.Move("new")
	u.Run(0, "refresh")
	if got := u.Read(agyHooksFile).(string); strings.Count(got, mine) != 2 || strings.Count(got, u.Bin+" local hook") != 3 || strings.Count(got, " local hook") != 3 {
		t.Error(got)
	}
	u.Run(0, "disable")
	if got := u.Read(agyHooksFile); got != `{"vecnet-local":{"PostInvocation":[`+mine+`],"PreToolUse":null,"Stop":[`+mine+`]}}` {
		t.Errorf("%s", got)
	}
}

// What agy itself makes of our entries: its panel for hooks writes null for an event
// without handlers and "enabled": false for a group that is off, and `agy mcp disable`
// writes "disabled": true.
func TestAgyChangedOurEntries(t *testing.T) {
	u := localUser(t)
	u.Write(agySettingsFile, "{}")
	u.Run(0, "enable", "--write")
	old := localHookCommand("/old/vecnet", "agy", "stop")
	u.Write(agyHooksFile, `{
  "vecnet-local": {
    "SessionStart": null,
    "PreInvocation": [{"type": "command", "command": "`+old+`"}, {"type": "command", "command": "`+old+`"}],
    "PostInvocation": [{"type": "command", "command": "`+old+`"}],
    "PreToolUse": null
  }
}
`)
	u.Write(agyServersFile, `{"mcpServers": {"vecnet-local": {"args": ["local", "mcp"], "command": "/old/vecnet"}}}`)
	u.Run(0, "enable", "--write")
	whole := u.Read(agyHooksFile).(string)
	if !strings.Contains(whole, `"PreToolUse": null`) {
		t.Error(whole)
	}
	u.Write(agyHooksFile, regexp.MustCompile(`,\s*"PreToolUse": null`).ReplaceAllString(whole, ""))
	wantAgyEntries(t, u) // so nothing else is left

	// Off stays off, also in a refresh by the hub, and enable says so. So do the tools that
	// a person took away, and what else they added.
	u.Write(agyHooksFile, strings.Replace(whole, `"PreToolUse": null`, `"PreToolUse": null, "enabled": false`, 1))
	const theirs = `"disabled": true, "disabledTools": ["vecnet_send", "vecnet_reply"], "enabledTools": [ "vecnet_inbox" ], "env": {"KEY": "` + secret + `"}, "unknown": 1.0,  `
	servers := strings.Replace(u.Read(agyServersFile).(string), `"args"`, theirs+`"args"`, 1)
	u.Write(agyServersFile, servers)
	servers = strings.Replace(servers, u.Bin, "BIN", 1)
	u.Move("new")
	u.Run(0, "refresh")
	for _, args := range [][]string{{"enable"}, {"enable", "--write"}} {
		if out := u.Run(0, args...); !strings.Contains(out, "agy mcp enable vecnet-local") || !strings.Contains(out, "/hooks") {
			t.Errorf("%q: %s", args, out)
		}
	}
	if got := u.Read(agyHooksFile).(string); !strings.Contains(got, u.Bin) || !strings.Contains(got, `"enabled": false`) {
		t.Error(got)
	}
	if got, want := u.Read(agyServersFile), strings.Replace(servers, "BIN", u.Bin, 1); got != want {
		t.Errorf("%s\nwant\n%s", got, want)
	}

	// The panel has deleted all of ours: nothing in the group runs, so it goes too.
	u.Write(agyHooksFile, `{"mine": {}, "vecnet-local": {"SessionStart": null, "Stop": [], "enabled": false}}`)
	u.Run(0, "disable")
	if got := u.Read(agyHooksFile); got != `{"mine": {}}` || u.Installed() != nil {
		t.Errorf("%q, %+v", got, u.Installed())
	}
}

// What a person added to our entries stays, byte for byte, or the hub's refresh would
// turn on a tool that they turned off.
func TestAgyKeepsAPersonsSettings(t *testing.T) {
	handler := func(bin, event, more string) string {
		return `{ "note": "mine",` + more + ` "command": "exec ` + bin + ` local hook --client agy --event ` + event + `",  "type": "command" }`
	}
	hooks := func(bin, timeout string) string {
		return "{\"vecnet-local\": {\r\n\t\"by\": {\"me\": 1.50},\r\n\t\"Stop\": [ " + handler(bin, "stop", ` "timeout": `+timeout+`,`) +
			" ],\r\n\t\"SessionStart\": [" + handler(bin, "session-start", ` "timeout": 5,`) + "],\r\n\t\"PreInvocation\": [" + handler(bin, "pre-invocation", ` "timeout": 5,`) + "]\r\n}}\n"
	}
	servers := func(command, args, timeout, thread string) string {
		return "{\"mcpServers\": {\"vecnet-local\": {\r\n\t\"disabledTools\": [\"vecnet_send\", \"vecnet_reply\"],  \"command\": \"" + command + "\",\r\n" +
			"\t\"env\": {\"KEY\": \"" + secret + "\"}, \"args\": " + args + ", \"enabledTools\": [ \"vecnet_inbox\" ],\r\n" +
			"\t\"tools\": {\"mine\": 1E3, \"vecnet_send\": {\"eager\": false, \"timeoutSeconds\": 3}, \"vecnet_reply\": {}, \"vecnet_inbox\": {\"eager\": true}, " +
			"\"vecnet_sessions\": {\"eager\": true}, \"vecnet_wait\": {\"permission\": \"ask\"}" + thread + "},\r\n" +
			"\t\"disabled\": false, \"timeoutSeconds\": " + timeout + ", \"unknown\": { \"x\": [ ] }\r\n}}}"
	}
	const args, thread = `[ "local", "mcp", "--client", "agy" ]`, `, "vecnet_thread":{"eager":true}`

	u := localUser(t)
	u.Write(agySettingsFile, "{}")
	u.Run(0, "enable", "--write")
	want := func(when string) {
		t.Helper()
		if got := u.Read(agyHooksFile); got != hooks(u.Bin, "5") {
			t.Errorf("%s:\n%s\nwant\n%s", when, got, hooks(u.Bin, "5"))
		}
		if got, want := u.Read(agyServersFile), servers(u.Bin, args, "-1", thread); got != want {
			t.Errorf("%s:\n%s\nwant\n%s", when, got, want)
		}
	}
	u.Write(agyHooksFile, hooks(u.Bin, "5"))
	u.Write(agyServersFile, servers(u.Bin, args, "-1", thread))
	start := tree(t, filepath.Join(u.Home, ".gemini"))
	for _, command := range [][]string{{"enable", "--write"}, {"refresh"}} {
		if out := u.Run(0, command...); strings.Contains(out, "changed ") || tree(t, filepath.Join(u.Home, ".gemini")) != start {
			t.Errorf("%q wrote a file in which nothing of ours differs: %s", command, out)
		}
	}
	for i, command := range [][]string{{"refresh"}, {"enable", "--write"}} {
		u.Move(fmt.Sprint("new", i))
		for range 2 {
			if out := u.Run(0, command...); strings.Contains(out, "replacing") { // an earlier path is no person's
				t.Errorf("%q: %s", command, out)
			}
			want(command[0])
		}
	}

	// Our value wins in the members that we set, and enable names them.
	for _, write := range []string{"", "--write"} {
		u.Write(agyHooksFile, hooks(u.Bin, "60"))
		u.Write(agyServersFile, servers("/opt/wrapper", `[ "local", "mcp" ]`, "9", ""))
		out := u.Run(0, strings.Fields("enable "+write)...)
		for file, names := range map[string]string{agyHooksFile: "Stop timeout", agyServersFile: "command, args, timeoutSeconds"} {
			if !regexp.MustCompile(`(?m)chang.*` + regexp.QuoteMeta(filepath.Join(u.Home, file)) + `.*, replacing your ` + names + `$`).MatchString(out) {
				t.Errorf("%q does not name %s: %s", write, names, out)
			}
		}
	}
	if got, want := u.Read(agyHooksFile), hooks(u.Bin, "5"); got != want {
		t.Errorf("%s\nwant\n%s", got, want)
	}
	if got, want := u.Read(agyServersFile), servers(u.Bin, `["local","mcp","--client","agy"]`, "-1", thread); got != want {
		t.Errorf("%s\nwant\n%s", got, want)
	}

	// disable takes the whole server and our handlers, and what else is in the group stays.
	u.Run(0, "disable")
	if got := u.Read(agyHooksFile); got != "{\"vecnet-local\": {\r\n\t\"by\": {\"me\": 1.50}\r\n}}\n" || u.Read(agyServersFile) != nil { // enable made that file
		t.Errorf("%q, %q", got, u.Read(agyServersFile))
	}
}

// Our tools take the place of a "tools" that is no object, and enable names what a person
// had there.
func TestAgyToolsThatAreNoObject(t *testing.T) {
	u := localUser(t)
	u.Write(agySettingsFile, "{}")
	u.Run(0, "enable", "--write")
	for tools, named := range map[string]bool{`"all"`: true, `["vecnet_send"]`: true, `false`: true, `7`: true, `null`: false} {
		servers := `{"mcpServers": {"vecnet-local": {"command": "` + u.Bin + `", "args": ["local", "mcp", "--client", "agy"], "timeoutSeconds": -1, "tools": ` + tools + `}}}`
		for _, command := range []string{"enable", "enable --write", "refresh"} {
			u.Write(agyServersFile, servers)
			if out := u.Run(0, strings.Fields(command)...); strings.Contains(out, "replacing your tools") != named {
				t.Errorf("%s, %s: %s", tools, command, out)
			}
			if command != "enable" {
				wantAgyEntries(t, u)
			} else if got := u.Read(agyServersFile); got != servers {
				t.Errorf("%s: the preview wrote %s", tools, got)
			}
		}
	}
}

// One of agy's files cannot be cleaned: the other one is, and the record stays.
func TestDisableAgyContinues(t *testing.T) {
	const broken = `{"KEY": "` + secret + `", "vecnet-local": {},}`
	for _, file := range []string{agyHooksFile, agyServersFile} {
		u := localUser(t)
		u.Write(agySettingsFile, "{}")
		u.Write(agyServersFile, "")
		u.Run(0, "enable", "--write")
		hooks, servers, good := u.Read(agyHooksFile), u.Read(agyServersFile), u.Read(file)
		u.Write(file, broken)
		if out := u.Run(2, "enable", "--write"); !strings.Contains(out, filepath.Join(u.Home, file)) {
			t.Error(out)
		}
		if out := u.Run(2, "disable", "--purge"); !strings.Contains(out, filepath.Join(u.Home, file)) || u.Read(file) != broken || u.Running() {
			t.Error(out)
		}
		in := u.Installed()
		if in == nil || !in.Disabled || len(in.Claude) != 0 || in.Agy == nil {
			t.Fatalf("%s: %+v", file, in)
		}
		if file == agyHooksFile && u.Read(agyServersFile) != "" || file == agyServersFile && u.Read(agyHooksFile) != nil {
			t.Errorf("%s: the other file is not cleaned", file)
		}
		// What enable added to the file that is clean is gone. A copy that the user puts
		// there later, with our entry in it, is the user's own file.
		other, copied, mine := agyServersFile, servers, `{"mcpServers":{}}`
		created := in.Agy.Created
		if file == agyServersFile {
			other, copied, mine = agyHooksFile, hooks, `{}`
			created = in.Agy.HooksCreated
		}
		if len(created) != 0 {
			t.Errorf("%s: install.json still has %q for the other file", file, created)
		}
		u.Write(other, copied)
		u.Write(file, good)
		u.Run(0, "disable")
		want := map[string]any{agyHooksFile: nil, agyServersFile: "", other: mine}
		if u.Installed() != nil || u.Read(agyHooksFile) != want[agyHooksFile] || u.Read(agyServersFile) != want[agyServersFile] {
			t.Errorf("%s: %+v, %q, %q", file, u.Installed(), u.Read(agyHooksFile), u.Read(agyServersFile))
		}
	}
}

// Files that vecnet does not edit. agy itself reads comments and trailing commas. enable
// refuses each, and disable goes on, because nothing of ours is in it.
func TestDisableLeavesOutWhatItCannotRead(t *testing.T) {
	const (
		unsupported = "vecnet does not support comments or trailing commas"
		structure   = "it has a name twice, or another structure than "
	)
	contents := map[string][2]string{ // the content, and the reason
		"byte order mark":   {"\ufeff{}", "line 1 is not valid JSON. "},
		"comment":           {"{\n  // " + secret + "\n  \"a\": 1\n}", "line 2 is not valid JSON: " + unsupported},
		"comment at an end": {"{\"a\": 1 /* " + secret + " */}", "line 1 is not valid JSON: " + unsupported},
		"trailing comma":    {"{\n  \"a\": \"" + secret + "\",\n}\n", "line 3 is not valid JSON: " + unsupported},
		"comma in a list":   {"{\"a\": [1, ]}", "line 1 is not valid JSON: " + unsupported},
		"half a file":       {"{\"a\": \"[1,]", "line 1 is not valid JSON. "}, // the comma is in a string
		"a name twice":      {"{\"a\": {\"" + secret + "\": 1, \"" + secret + "\": 2}}", structure},
	}
	files := map[string]string{agyHooksFile: "agy", agyServersFile: "agy", settingsFile: "Claude Code", ".claude.json": "Claude Code"}
	for name, c := range contents {
		u := localUser(t)
		u.Write(agySettingsFile, "{}")
		says := map[string]string{}
		for file, client := range files {
			if file == ".claude.json" && c[1] == structure {
				continue // vecnet only reads that file, and encoding/json takes the last one
			}
			u.Write(file, c[0])
			says[file] = filepath.Join(u.Home, file) + " was left as it is: " + c[1]
			if c[1] == structure {
				says[file] += client + " documents. "
			}
		}
		for _, args := range [][]string{{"enable"}, {"enable", "--write"}} {
			out := u.Run(2, args...)
			for file, want := range says {
				if !strings.Contains(out, want) {
					t.Errorf("%s, %s, %q does not say %q: %s", file, name, args, want, out)
				}
			}
		}
		args := []string{"disable"}
		if name == "comment" {
			args = append(args, "--purge")
		}
		out := u.Run(0, args...)
		for file := range says {
			path := filepath.Join(u.Home, file)
			if strings.Count(out, path) != 1 || !strings.Contains(out, path+" cannot be read as JSON, and nothing of vecnet local is in it, so it was left as it is\n") || u.Read(file) != c[0] {
				t.Errorf("%s, %s: %q, %s", file, name, u.Read(file), out)
			}
		}
		if u.Installed() != nil || u.Running() {
			t.Errorf("%s: %+v", name, u.Installed())
		}
	}

	for file := range files {
		// Without our names in it, the others are cleaned.
		u := localUser(t)
		u.Write(agySettingsFile, "{}")
		u.Run(0, "enable", "--write")
		ours := u.Read(file).(string)
		u.Write(file, "{ // mine\n}")
		u.Run(0, "disable")
		for other := range files {
			if text, _ := u.Read(other).(string); strings.Contains(text, "vecnet-local") || strings.Contains(text, " local hook ") || u.Read(file) != "{ // mine\n}" {
				t.Errorf("%s: %s is now %q", file, other, text)
			}
		}
		// With one, only the person can say what it is.
		u.Write(file, nil)
		u.Run(0, "enable", "--write")
		broken := "// mine\n" + ours
		u.Write(file, broken)
		if out := u.Run(2, "disable", "--purge"); !strings.Contains(out, filepath.Join(u.Home, file)+" was left as it is: line 1 is not valid JSON: "+unsupported) || u.Read(file) != broken || u.Installed() == nil {
			t.Errorf("%s: %+v, %s", file, u.Installed(), out)
		}
	}
}

// A file that is read-only is replaced all the same, and stays read-only.
func TestAgyReadOnlyFiles(t *testing.T) {
	u := localUser(t)
	u.Write(agySettingsFile, "{}")
	before := map[string]string{agyHooksFile: `{"mine": {}}`, agyServersFile: "{\n}\n"}
	mode := func(when string) {
		t.Helper()
		for file := range before {
			if st, err := os.Stat(filepath.Join(u.Home, file)); err != nil || st.Mode().Perm() != 0o400 {
				t.Errorf("%s: %s: %v, %v", when, file, st, err)
			}
		}
	}
	for file, content := range before {
		u.Write(file, content)
		if err := os.Chmod(filepath.Join(u.Home, file), 0o400); err != nil {
			t.Fatal(err)
		}
	}
	u.Run(0, "enable", "--write")
	wantAgyEntries(t, u)
	mode("enable")
	u.Run(0, "disable")
	mode("disable")
	for file, content := range before {
		if got := u.Read(file); got != content {
			t.Errorf("%s: %q, want %q", file, got, content)
		}
	}
}

// What enable says about open sessions is about what this run has added.
func TestEnableSaysWhatOpenSessionsGet(t *testing.T) {
	const join, tools = "join at their next prompt", "get the MCP tools when they are started again"
	u := localUser(t)
	enable := func(when string, code int, want map[string][]string) {
		t.Helper()
		out := u.Run(code, "enable", "--write")
		for _, client := range []string{"agy", "Claude Code"} {
			var line string
			for l := range strings.Lines(out) {
				if strings.HasPrefix(l, "Sessions of "+client+" that are open now ") {
					line += l
				}
			}
			for _, says := range []string{join, tools} {
				if strings.Contains(line, says) != slices.Contains(want[client], says) {
					t.Errorf("%s: %s: %q in %q, want %q", when, client, says, line, want[client])
				}
			}
		}
		if strings.Count(out, "open now") != len(want) {
			t.Errorf("%s: %s", when, out)
		}
		// An older Claude Code can miss hooks that are added while it runs.
		if older := slices.Contains(want["Claude Code"], join); strings.Contains(out, "join at their next prompt; one of a release before 2.1.322 that does not has to be started again.") != older {
			t.Errorf("%s: says what an older Claude Code needs: %v, want %v\n%s", when, !older, older, out)
		}
	}
	both := []string{join, tools}
	u.Write(agySettingsFile, "{}")
	u.Write(agyServersFile, "{} // mine")
	enable("servers refused", 2, map[string][]string{"agy": {join}, "Claude Code": both})
	u.Write(agyServersFile, "{}")
	enable("servers corrected", 0, map[string][]string{"agy": {tools}})
	enable("nothing to do", 0, nil)
	u.Move("new") // open sessions have the tools, from the copy before
	enable("another path", 0, nil)
	u.Write(agyServersFile, "{}") // as an agy that takes over an older file
	enable("servers gone", 0, map[string][]string{"agy": {tools}})
	u.Write(agyHooksFile, "[")
	enable("hooks refused", 2, nil)
	u.Write(agyHooksFile, nil)
	enable("hooks gone", 0, map[string][]string{"agy": {join}})
	u.Run(0, "disable")
	u.Fail["claude mcp add"] = ""
	enable("claude fails", 2, map[string][]string{"agy": both, "Claude Code": {join}})
	delete(u.Fail, "claude mcp add")
	enable("claude works", 0, map[string][]string{"Claude Code": {tools}})
}

// agy's directory follows the rules of TestEnableWhileADirectoryIsAway, and its files
// can be links into another directory.
func TestAgyAway(t *testing.T) {
	u := localUser(t)
	home := func(path string) string { return filepath.Join(u.Home, path) }
	u.Write(agySettingsFile, "{}")
	u.Write("disk/config/hooks.json", `{"mine": {}}`)
	u.Write("dotfiles/mcp.json", "{}")
	u.Link(home("disk/config/mcp_config.json"), home("dotfiles/mcp.json"))
	u.Link(home(".gemini/config"), home("disk/config"))
	u.Run(0, "enable", "--write")
	wantAgyEntries(t, u)
	if link, err := os.Readlink(home("disk/config/mcp_config.json")); link != home("dotfiles/mcp.json") {
		t.Errorf("%q, %v", link, err)
	}
	before := u.Installed()

	move := func(from, to string) {
		t.Helper()
		if err := os.Rename(home(from), home(to)); err != nil {
			t.Fatal(err)
		}
	}
	const missing = " is missing or cannot be read"
	move("disk", "away")
	for _, args := range [][]string{{"enable"}, {"enable", "--write"}, {"status"}} {
		if out := u.Run(0, args...); strings.Count(out, home(".gemini/config")+missing) != 1 || strings.Contains(out, "change ") || strings.Contains(out, "there is nothing to change") {
			t.Errorf("%q: %s", args, out)
		}
	}
	u.Run(0, "refresh")
	if in := u.Installed(); !reflect.DeepEqual(in, before) {
		t.Errorf("%+v, want %+v", in, before)
	}
	if out := u.Run(0, "disable"); !strings.Contains(out, home(".gemini/config")+" is missing") || u.Installed() != nil {
		t.Error(out)
	}
	move("away", "disk")
	u.Run(0, "enable", "--write") // the way back that disable has printed
	u.Run(0, "disable")
	if u.Read("disk/config/hooks.json") != `{"mine": {}}` || u.Read("dotfiles/mcp.json") == nil || strings.Contains(u.Read("dotfiles/mcp.json").(string), "vecnet") {
		t.Errorf("%q, %q", u.Read("disk/config/hooks.json"), u.Read("dotfiles/mcp.json"))
	}

	// Unreadable is not known to be gone, so disable keeps the record.
	if os.Geteuid() != 0 { // root reads it all the same
		u.Run(0, "enable", "--write")
		disk := home("disk")
		t.Cleanup(func() { _ = os.Chmod(disk, 0o700) }) // so that the home can be deleted
		if err := os.Chmod(disk, 0); err != nil {
			t.Fatal(err)
		}
		if out := u.Run(2, "disable"); !strings.Contains(out, home(agyHooksFile)) || strings.Contains(out, "nothing was removed") || u.Installed().Agy == nil {
			t.Errorf("%+v: %s", u.Installed(), out)
		}
		if err := os.Chmod(disk, 0o700); err != nil {
			t.Fatal(err)
		}
		u.Run(0, "disable")
		if u.Read("disk/config/hooks.json") != `{"mine": {}}` || u.Installed() != nil {
			t.Errorf("%q, %+v", u.Read("disk/config/hooks.json"), u.Installed())
		}
	}

	// The first run fails, before agy has a config directory.
	u = localUser(t)
	u.Write(agySettingsFile, "{}")
	u.Fail["systemctl --user restart"] = "no such luck"
	u.Run(2, "enable", "--write")
	delete(u.Fail, "systemctl --user restart")
	if out := u.Run(0, "enable", "--write"); strings.Contains(out, "missing") {
		t.Error(out)
	}
	wantAgyEntries(t, u)
}

// The hooks of a profile called local have the same group. In a file that has the
// group of vecnet local they would replace it.
func TestAgyHookInstallKeepsLocalHooks(t *testing.T) {
	system := agyInstallOS
	agyInstallOS = "linux"
	t.Cleanup(func() { agyInstallOS = system })
	u := localUser(t)
	u.Write(agySettingsFile, "{}")
	u.Write(".config/vecnet/config.toml", "[profiles.local]\nhub = \"https://hub.example\"\nsecret = \"vn_peer_x\"\n")
	u.Run(0, "enable", "--write")
	install := func(file string, more ...string) (int, string) {
		var out strings.Builder
		args := append([]string{"hook", "install", "--client", "agy", "--profile", "local", "--settings", filepath.Join(u.Home, file)}, more...)
		code := Run(args, strings.NewReader(""), &out, &out, func(k string) string { return u.Env[k] })
		return code, out.String()
	}
	ours := u.Read(agyHooksFile)
	for _, more := range [][]string{nil, {"--write"}} {
		if code, out := install(agyHooksFile, more...); code != 2 || !strings.Contains(out, "vecnet local disable") || !strings.Contains(out, filepath.Join(u.Home, agyHooksFile)) {
			t.Errorf("%q: exit %d: %s", more, code, out)
		}
	}
	if got := u.Read(agyHooksFile); got != ours {
		t.Errorf("the hooks are now %s", got)
	}
	// Anywhere else it works as before, again and again.
	u.Write("work/.agents/hooks.json", "{}")
	for range 2 {
		if code, out := install("work/.agents/hooks.json", "--write"); code != 0 || !strings.Contains(u.Read("work/.agents/hooks.json").(string), " hook --client agy --profile local ") {
			t.Errorf("exit %d: %s", code, out)
		}
	}
}
