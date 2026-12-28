//go:build linux

package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/buildinfo"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/platform"
	"github.com/XertroV/vecnet/internal/testhub"
)

const (
	packageVersion = "0.3.1" // what the installed vecnet is
	secret         = "sk-secret"
)

// fakeProgram stands in for the program it is named after. It uses nothing but
// the shell: it tells the test its arguments, and prints and exits as told.
const fakeProgram = `#!/bin/sh
s=$(printf '\037')
m="${0##*/}$s${HOME-unset}$s${CLAUDE_CONFIG_DIR-unset}"
for a; do m="$m$s$a"; done
case "$1 $2" in "mcp add-json") IFS= read -r j; m="$m$s$(printf '\036')$j" ;; esac
printf '%s\n' "$m" >"@/calls"
while IFS= read -r l; do
	case $l in "exit "*) exit "${l#exit }" ;; esac
	printf '%s\n' "$l"
done <"@/answers"
`

// fakeCall is one run of a fake. ConfigDir is "unset" without CLAUDE_CONFIG_DIR.
type fakeCall struct {
	Program, Home, ConfigDir string
	Args                     string // joined with spaces, then stdin after \x1e if it was read
}

// localUserEnv is a user with Claude Code, systemd and an installed vecnet. The
// programs are fakes, and the home is that of a test hub, which answers only
// while the fake systemd runs it. Commands get Env as their whole environment.
type localUserEnv struct {
	Home, Bin string // Bin is the installed vecnet
	Prefix    string // what npm says that its global one is
	HubSays   string // the version of the installed vecnet-hub
	Env       map[string]string
	Paths     localapi.Paths
	Hub       *testhub.LocalEnv

	Linger  bool
	DropIns string
	Stuck   bool              // a restart does not change what the hub reports
	Mute    bool              // a restart gives a hub without a socket
	Fail    map[string]string // what a program prints before it fails, by the start of "program args"
	Lies    bool              // claude says that it added a server, and does not
	Status  func(*localapi.Status)

	also string // one more directory of fakes

	t         *testing.T
	socket    string // the test hub's own; Paths.Socket has a proxy that changes the version
	stopAfter string
	endAt     int // see EndAt

	mu            sync.Mutex // everything below
	log           []fakeCall
	credential    string // the one that works
	claudeVersion string
	version       string       // what the running hub reports, "" for one that has an older API
	loaded        bool         // the unit
	server        *http.Server // nil when the hub is stopped
	unlock        func()
}

// What the fixture replaces. A test can make more than one user.
var realLocalRunner, realLocalExecutable = localHubRunner, localHubExecutable

// stopped is the panic that ends a command as a crash would.
type stopped struct{}

func localUser(t *testing.T) *localUserEnv {
	t.Helper()
	hub := testhub.StartLocal(t)
	home := hub.Paths.Home
	u := &localUserEnv{
		Home: home, Paths: hub.Paths, Hub: hub, Linger: true, Fail: map[string]string{},
		Bin:           filepath.Join(home, "npm/lib/node_modules/vecnet/native/linux-x64/vecnet"),
		t:             t,
		socket:        filepath.Join(home, "test.sock"),
		claudeVersion: "2.1.357 (Claude Code)",
		HubSays:       packageVersion,
	}
	credential, err := os.ReadFile(hub.Paths.Credential)
	if err = errors.Join(err, os.Rename(hub.Paths.Socket, u.socket)); err != nil {
		t.Fatal(err)
	}
	u.credential = string(credential)

	pipes, bin := t.TempDir(), t.TempDir()
	var ends [2]*os.File
	for i, name := range []string{"calls", "answers"} {
		if err := syscall.Mkfifo(filepath.Join(pipes, name), 0o600); err != nil {
			t.Fatal(err)
		}
		var err error // open at both ends, so that nobody waits for the other to open it
		if ends[i], err = os.OpenFile(filepath.Join(pipes, name), os.O_RDWR, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ends[i].Close() })
	}
	go u.answer(ends[0], ends[1])
	script := strings.ReplaceAll(fakeProgram, "@", pipes)
	for _, path := range []string{filepath.Join(bin, "systemctl"), filepath.Join(bin, "loginctl"), filepath.Join(bin, "claude"), u.Bin, u.Bin + "-hub"} {
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(script), 0o700)); err != nil {
			t.Fatal(err)
		}
	}
	u.Env = map[string]string{"HOME": home, "PATH": bin, "XDG_RUNTIME_DIR": t.TempDir(), "VECNET_LOCAL_MAINTENANCE": "0"}
	// Claude's own file is full of what nobody may see.
	u.Write(".claude.json", `{"oauthAccount": {"token": "`+secret+`"}, "mcpServers": {"other": {"command": "other", "env": {"KEY": "`+secret+`"}}}}`)
	if err := os.Mkdir(filepath.Join(home, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}

	executable, runner, replace, version := localHubExecutable, localHubRunner, replaceSettings, buildinfo.Version
	localHubExecutable = func() (string, error) { return u.Bin, nil } // the real one refuses all below /tmp
	buildinfo.Version = packageVersion
	localHubRunner = func(cmd *exec.Cmd) ([]byte, error) {
		if dir := filepath.Dir(cmd.Path); dir != bin && dir != filepath.Dir(u.Bin) && dir != u.also || cmd.Env == nil {
			t.Errorf("ran %s, which is not one of the test's programs, or without an environment of its own", cmd.Path)
			return nil, errors.New("not a fake")
		}
		u.stop(filepath.Base(cmd.Path), cmd.Args[1:])
		return realLocalRunner(cmd)
	}
	replaceSettings = func(old, new string, limit time.Duration, check func() error) error {
		err := platform.ReplaceIf(old, new, limit, check)
		if err == nil {
			u.replaced(new)
		}
		return err
	}
	t.Cleanup(func() {
		localHubExecutable, localHubRunner, replaceSettings, buildinfo.Version = executable, runner, replace, version
		u.mu.Lock()
		defer u.mu.Unlock()
		u.halt()
	})
	return u
}

// Run runs `vecnet local` and wants this exit code. It returns stdout and then
// stderr. A run that StopAfter or EndAt ends has no exit code.
func (u *localUserEnv) Run(code int, args ...string) string {
	u.t.Helper()
	u.settle()
	defer u.settle()
	var out, errs bytes.Buffer
	got, ended := 0, false
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ended = r.(stopped); !ended {
					panic(r)
				}
			}
		}()
		got = RunContext(context.Background(), append([]string{"local"}, args...), strings.NewReader(""), &out, &errs,
			func(k string) string { return u.Env[k] })
	}()
	text := out.String() + errs.String()
	if u.stopAfter != "" {
		u.t.Fatalf("vecnet local %q did not come to the end of step %s:\n%s", args, u.stopAfter, text)
	}
	if !ended && got != code {
		u.t.Fatalf("vecnet local %q: exit %d, want %d\nstdout: %s\nstderr: %s", args, got, code, out.String(), errs.String())
	}
	if code == 0 && errs.Len() > 0 || code != 0 && !ended && errs.Len() == 0 {
		u.t.Errorf("vecnet local %q: exit %d with stderr %q", args, got, errs.String())
	}
	if strings.Contains(text, secret) {
		u.t.Errorf("vecnet local %q printed a secret:\n%s", args, text)
	}
	return text
}

// settle lets the goroutine of the fakes see what the test has set, and the other
// way round.
func (u *localUserEnv) settle() {
	u.mu.Lock()
	defer u.mu.Unlock()
}

// StopAfter ends the next run right after it has written the unit or the settings
// file, as a crash would. The unit is seen at the daemon-reload that follows it.
func (u *localUserEnv) StopAfter(step string) { u.stopAfter = step }

func (u *localUserEnv) stop(program string, args []string) {
	if u.stopAfter != "unit" || program != "systemctl" || !slices.Contains(args, "daemon-reload") {
		return
	}
	if raw, err := os.ReadFile(u.Paths.Unit); err != nil || !strings.Contains(string(raw), u.Bin) {
		u.t.Errorf("%s is not written yet: %v", u.Paths.Unit, err)
	}
	u.stopAfter = ""
	panic(stopped{})
}

// EndAt ends the next run right after its nth replacement of install.json or a
// settings file. EndAt(0) reports whether that run was too short for it.
func (u *localUserEnv) EndAt(n int) (short bool) {
	short, u.endAt = u.endAt > 0, n
	return short
}

// replaced ends the run before it can do anything else, so that a test sees what it
// had saved by then.
func (u *localUserEnv) replaced(path string) {
	if u.stopAfter == "settings" && path == filepath.Join(u.Home, settingsFile) {
		u.stopAfter = ""
		panic(stopped{})
	}
	if u.endAt > 0 {
		if u.endAt--; u.endAt == 0 {
			panic(stopped{})
		}
	}
}

// Write writes a file below the home; nil removes it.
func (u *localUserEnv) Write(path string, content any) {
	u.t.Helper()
	path = filepath.Join(u.Home, path)
	err := os.MkdirAll(filepath.Dir(path), 0o700)
	if content == nil {
		if e := os.Remove(path); !errors.Is(e, fs.ErrNotExist) {
			err = errors.Join(err, e)
		}
	} else {
		err = errors.Join(err, os.WriteFile(path, []byte(content.(string)), 0o600))
	}
	if err != nil {
		u.t.Fatal(err)
	}
}

// Read returns the content of a file below the home, nil when there is none.
func (u *localUserEnv) Read(path string) any {
	u.t.Helper()
	raw, err := os.ReadFile(filepath.Join(u.Home, path))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		u.t.Fatal(err)
	}
	return string(raw)
}

// Installed is install.json, nil when there is none.
func (u *localUserEnv) Installed() *install {
	u.t.Helper()
	raw, err := os.ReadFile(u.Paths.Install)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	in := new(install)
	if err = errors.Join(err, json.Unmarshal(raw, in)); err != nil {
		u.t.Fatal(err)
	}
	return in
}

// Systemctl returns the runs of systemctl that change something.
func (u *localUserEnv) Systemctl() (runs []string) {
	for _, c := range u.runs("systemctl", "--user ") {
		if c := strings.TrimPrefix(c.Args, "--user "); !strings.HasPrefix(c, "show ") {
			runs = append(runs, strings.TrimSuffix(c, " -- vecnet-local.service"))
		}
	}
	return runs
}

func (u *localUserEnv) Restarts() int { return len(u.runs("systemctl", "--user restart ")) }

// ClaudeRuns returns the runs of claude whose arguments start with prefix.
func (u *localUserEnv) ClaudeRuns(prefix string) []fakeCall { return u.runs("claude", prefix) }

func (u *localUserEnv) runs(program, prefix string) (runs []fakeCall) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, c := range u.log {
		if c.Program == program && strings.HasPrefix(c.Args, prefix) {
			runs = append(runs, c)
		}
	}
	return runs
}

// Forget empties the log of runs.
func (u *localUserEnv) Forget() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.log = nil
}

// ClaudeVersion sets what `claude --version` prints.
func (u *localUserEnv) ClaudeVersion(text string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.claudeVersion = text
}

// HubVersion sets what the running hub reports until its next restart; "" is a
// hub that is too old for this vecnet's requests.
func (u *localUserEnv) HubVersion(version string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.version = version
}

// Running reports whether the fake systemd runs the hub.
func (u *localUserEnv) Running() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.server != nil
}

// answer serves the fakes, one run at a time.
func (u *localUserEnv) answer(calls, answers *os.File) {
	in := bufio.NewReader(calls)
	for {
		line, err := in.ReadString('\n')
		if err != nil {
			return
		}
		part := strings.SplitN(strings.TrimSuffix(line, "\n"), "\x1f", 4)
		c := fakeCall{Program: part[0], Home: part[1], ConfigDir: part[2]}
		var args []string
		if len(part) > 3 {
			args = strings.Split(part[3], "\x1f")
		}
		c.Args = strings.Join(args, " ")
		out, code := u.program(c, args)
		if out != "" && !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
		if _, err := fmt.Fprintf(answers, "%sexit %d\n", out, code); err != nil {
			return
		}
	}
}

func (u *localUserEnv) program(c fakeCall, args []string) (out string, code int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.log = append(u.log, c)
	if c.Home != u.Home {
		u.t.Errorf("%s %s got HOME=%s", c.Program, c.Args, c.Home)
	}
	for start, says := range u.Fail {
		if strings.HasPrefix(c.Program+" "+c.Args, start) {
			return says, 1
		}
	}
	switch c.Program + " " + c.Args {
	case "claude --version":
		return u.claudeVersion, 0
	case "vecnet-hub --version":
		return "vecnet-hub " + u.HubSays, 0
	case "npm prefix -g":
		return u.Prefix, 0
	case fmt.Sprintf("loginctl show-user %d --property=Linger", os.Getuid()):
		return map[bool]string{true: "Linger=yes", false: "Linger=no"}[u.Linger], 0
	}
	switch {
	case c.Program == "systemctl" && args[0] == "--user" && (args[1] == "daemon-reload" || args[len(args)-1] == "vecnet-local.service"):
		return u.systemd(args[1])
	case c.Program == "claude" && strings.HasPrefix(c.Args, "mcp add --scope user vecnet-local -- "):
		return u.claudeServers(c.ConfigDir, map[string]any{"type": "stdio", "command": args[6], "args": args[7:], "env": map[string]any{}})
	case c.Program == "claude" && strings.HasPrefix(c.Args, "mcp add-json --scope user vecnet-local - \x1e"):
		// Seen with 2.1.357: it reads the entry from stdin and keeps only the names it knows.
		var server map[string]any
		if err := json.Unmarshal([]byte(args[6][1:]), &server); err != nil {
			return "Invalid configuration", 1
		}
		maps.DeleteFunc(server, func(name string, _ any) bool {
			return !slices.Contains([]string{"type", "command", "args", "env", "timeout", "alwaysLoad"}, name)
		})
		return u.claudeServers(c.ConfigDir, server)
	case c.Program == "claude" && c.Args == "mcp remove --scope user vecnet-local":
		return u.claudeServers(c.ConfigDir, nil)
	}
	u.t.Errorf("unexpected run: %s %s", c.Program, c.Args)
	return "unexpected", 1
}

func (u *localUserEnv) systemd(verb string) (string, int) {
	switch verb {
	case "daemon-reload":
		_, err := os.Stat(u.Paths.Unit)
		u.loaded = err == nil
	case "show":
		active, file := "inactive", "" // systemd has no word for a unit without a file
		if u.server != nil {
			active = "active"
		}
		if _, err := os.Stat(u.Paths.Unit); err == nil {
			file = "disabled"
			if _, err := os.Lstat(u.wanted()); err == nil {
				file = "enabled"
			}
		}
		dropIns := ""
		if u.loaded {
			dropIns = u.DropIns
		}
		return "ActiveState=" + active + "\nUnitFileState=" + file + "\nDropInPaths=" + dropIns, 0
	case "enable":
		if err := errors.Join(os.MkdirAll(filepath.Dir(u.wanted()), 0o755), os.Symlink(u.Paths.Unit, u.wanted())); err != nil && !errors.Is(err, fs.ErrExist) {
			return err.Error(), 1
		}
	case "disable": // --now
		if err := os.Remove(u.wanted()); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err.Error(), 1
		}
		u.halt()
	case "restart":
		u.halt()
		u.start()
	default:
		u.t.Errorf("unexpected: systemctl --user %s", verb)
		return "unexpected", 1
	}
	return "", 0
}

// wanted is the link that systemctl enable makes. It is what starts the unit at a
// login, and it stays when somebody deletes the unit's file.
func (u *localUserEnv) wanted() string {
	return filepath.Join(filepath.Dir(u.Paths.Unit), "default.target.wants", filepath.Base(u.Paths.Unit))
}

// start does what `vecnet-hub --local` does: it takes the lock, replaces a
// credential that does not work and listens.
func (u *localUserEnv) start() {
	if !u.Stuck {
		u.version = packageVersion
	}
	unlock, err := lockPath(context.Background(), u.Paths.Lock)
	if err != nil {
		u.t.Error(err)
		return
	}
	u.unlock = unlock
	if u.Mute {
		u.server = &http.Server{}
		return
	}
	if raw, _ := os.ReadFile(u.Paths.Credential); string(raw) != u.credential {
		ctx := context.Background()
		machine, err := u.Hub.Hub.EnsureMachine(ctx)
		if err == nil {
			u.credential, err = u.Hub.Hub.ReissueMachine(ctx, machine)
			u.credential += "\n"
			err = errors.Join(err, writeFileAtomic(u.Paths.Credential, []byte(u.credential)))
		}
		if err != nil {
			u.t.Error(err)
		}
	}
	ln, err := net.Listen("unix", u.Paths.Socket)
	if err != nil {
		u.t.Error(err)
		return
	}
	u.server = &http.Server{Handler: http.HandlerFunc(u.serve)}
	go u.server.Serve(ln)
}

func (u *localUserEnv) halt() {
	if u.server != nil {
		_ = u.server.Close()
		u.server = nil
	}
	if u.unlock != nil {
		u.unlock()
		u.unlock = nil
	}
}

// serve passes a request to the test hub and changes the version in its status.
func (u *localUserEnv) serve(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	version := u.version
	u.mu.Unlock()
	status := r.URL.Path == "/v1/local/status"
	if status && version == "" {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":{"code":"api_unsupported","message":"` + localapi.TextHubTooOld + `","details":{"min":0,"max":0}}}`))
		return
	}
	got := httptest.NewRecorder()
	(&httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) { r.Out.URL.Scheme, r.Out.URL.Host = "http", "hub" },
		Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", u.socket)
		}},
	}).ServeHTTP(got, r)
	body := got.Body.Bytes()
	if status && got.Code == http.StatusOK {
		var st localapi.Status
		if err := json.Unmarshal(body, &st); err != nil {
			u.t.Error(err)
		}
		st.Version = version
		if u.Status != nil {
			u.Status(&st)
		}
		body, _ = json.Marshal(st)
	}
	w.WriteHeader(got.Code)
	_, _ = w.Write(body)
}

// claudeServers sets or removes the user's server vecnet-local, as claude does.
func (u *localUserEnv) claudeServers(configDir string, server any) (string, int) {
	file := filepath.Join(u.Home, ".claude.json")
	if configDir != "unset" {
		file = filepath.Join(configDir, ".claude.json")
	}
	all := map[string]any{}
	raw, err := os.ReadFile(file)
	if err == nil {
		err = json.Unmarshal(raw, &all)
	} else if errors.Is(err, fs.ErrNotExist) {
		err = nil
	}
	if err != nil {
		return "cannot parse: " + string(raw), 1 // a client may well say this
	}
	servers, _ := all["mcpServers"].(map[string]any)
	servers = maps.Clone(servers)
	if servers == nil {
		servers = map[string]any{}
	}
	if _, has := servers["vecnet-local"]; has == (server != nil) {
		return "claude refuses: " + secret, 1
	}
	if server != nil && !u.Lies {
		servers["vecnet-local"] = server
	} else {
		delete(servers, "vecnet-local")
	}
	all["mcpServers"] = servers
	if raw, err = json.MarshalIndent(all, "", "  "); err == nil {
		err = writeFileAtomic(file, raw)
	}
	if err != nil {
		return err.Error(), 1
	}
	return "done", 0
}

// Server is the vecnet-local entry of a .claude.json below the home, as "command
// args", empty when there is none.
func (u *localUserEnv) Server(file string) string {
	u.t.Helper()
	raw, _ := u.Read(file).(string)
	var all struct {
		MCPServers map[string]struct {
			Command string
			Args    []string
		}
	}
	if raw == "" {
		return ""
	}
	if err := json.Unmarshal([]byte(raw), &all); err != nil {
		u.t.Fatal(err)
	}
	s, ok := all.MCPServers["vecnet-local"]
	if !ok {
		return ""
	}
	return strings.Join(append([]string{s.Command}, s.Args...), " ")
}

// tree describes everything below dir but a database and the install lock. The inode and the time show
// a file that was written again with the same content.
func tree(t *testing.T, dir string) string {
	t.Helper()
	var out strings.Builder
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || strings.Contains(path, "/hub.db") || strings.HasSuffix(path, "/local.lock") {
			return err
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			_, err = fmt.Fprintln(&out, path, st.Mode())
			return err
		}
		fmt.Fprintln(&out, path, st.Mode(), st.Sys().(*syscall.Stat_t).Ino, st.ModTime().UnixNano())
		if st.Mode().IsRegular() {
			raw, err := platform.ReadFile(path)
			if err != nil {
				return err
			}
			out.Write(raw)
		} else if st.Mode()&fs.ModeSymlink != 0 {
			link, _ := os.Readlink(path)
			fmt.Fprintln(&out, link)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// The programs and directories of the one who runs the tests are not the test's.
// On its own PATH and in the directories that its own variables name, this test
// puts traps, and no command may touch one. Reading one is an error too: it is not JSON.
func TestEnableTouchesOnlyItsEnvironment(t *testing.T) {
	u := localUser(t)
	traps, marks := t.TempDir(), t.TempDir()
	bin := filepath.Join(traps, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"claude", "codex", "agy", "gemini", "systemctl", "loginctl", "vecnet", "vecnet-hub", "npm", "node", "git"} {
		script := "#!/bin/sh\necho \"$0 $*\" >>'" + filepath.Join(marks, name) + "'\nexit 1\n"
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	for name, dir := range map[string]string{
		"HOME": "home", "CLAUDE_CONFIG_DIR": "claude", "CODEX_HOME": "codex", "XDG_CONFIG_HOME": "config", "XDG_DATA_HOME": "data",
		"XDG_STATE_HOME": "state", "XDG_CACHE_HOME": "cache", "XDG_RUNTIME_DIR": "run",
	} {
		dir = filepath.Join(traps, dir)
		for _, file := range []string{"settings.json", ".claude.json", ".claude/settings.json", agyHooksFile, agyServersFile, agySettingsFile} {
			file = filepath.Join(dir, file)
			if err := errors.Join(os.MkdirAll(filepath.Dir(file), 0o700), os.WriteFile(file, []byte("a trap"), 0o600)); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv(name, dir)
	}
	before := tree(t, traps)
	u.Write(agySettingsFile, "{}")

	u.Run(0, "enable")
	u.Run(0, "enable", "--write")
	u.Run(0, "status")
	u.Move("new")
	u.Run(0, "refresh")
	u.Run(0, "disable", "--purge")
	if len(u.ClaudeRuns("mcp ")) != 4 || u.Restarts() != 1 { // the fakes did the work
		t.Errorf("%+v, %q", u.ClaudeRuns(""), u.Systemctl())
	}

	if after := tree(t, traps); after != before {
		t.Errorf("a directory of the process was changed:\n%s\nbefore:\n%s", after, before)
	}
	if ran, err := os.ReadDir(marks); err != nil || len(ran) != 0 {
		t.Errorf("programs of the process ran: %v, %v", ran, err)
	}
}

// Move gives the installed vecnet another path, as another prefix of npm does.
func (u *localUserEnv) Move(name string) {
	u.t.Helper()
	old := u.Bin
	u.Bin = filepath.Join(u.Home, name, "lib/node_modules/vecnet/native/linux-x64/vecnet")
	u.Link(u.Bin, old)
	u.Link(u.Bin+"-hub", old+"-hub")
}

// Link makes a symlink; path is absolute.
func (u *localUserEnv) Link(path, target string) {
	u.t.Helper()
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.Symlink(target, path)); err != nil {
		u.t.Fatal(err)
	}
}
