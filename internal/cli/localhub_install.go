package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/XertroV/vecnet/internal/buildinfo"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localconfig"
	"github.com/XertroV/vecnet/internal/localruntime"
	"github.com/XertroV/vecnet/internal/platform"
	"github.com/XertroV/vecnet/internal/selfupdate"
)

const (
	localServiceTime = 2 * time.Minute  // for systemctl to stop the hub, which may take 90 s
	localClientTime  = 30 * time.Second // for any other program
)

// localHubWait is how long enable waits for the hub to answer; tests shorten it.
var localHubWait = 15 * time.Second

const localEnableAgain = "vecnet local enable --write"

// localHubRestart is for a hub that systemd calls active and that does not answer.
// enable leaves it alone: it may be busy, and what it does would be cut off.
const localHubRestart = "systemctl --user restart " + localruntime.HubUnitName

// install is install.json: what vecnet put on this machine and has to find again.
type install struct {
	Schema     int    `json:"schema"`
	Version    string `json:"version"`
	Bin        string `json:"bin"`
	Hub        string `json:"hub"`
	UnitSHA256 string `json:"unit_sha256"`
	// PendingUnitSHA256 has the units that were about to be written since the last
	// one that systemd loaded. The one on disk can be any of them.
	PendingUnitSHA256 []string        `json:"pending_unit_sha256"`
	Disabled          bool            `json:"disabled"`
	ClaudeBin         string          `json:"claude_bin"`
	Claude            []claudeInstall `json:"claude"`
	Agy               *agyInstall     `json:"agy"`
}

// claudeInstall is one config directory of Claude Code. DefaultDir is the one it
// uses without CLAUDE_CONFIG_DIR. Created names what enable added to the settings:
// objects and arrays, "{}" for the one around them in a blank file, and "." for the
// file.
type claudeInstall struct {
	ConfigDir  string   `json:"config_dir"`
	DefaultDir bool     `json:"default_dir"`
	Settings   string   `json:"settings"`
	Created    []string `json:"created"`
	// Server is our MCP server with what the user added to it, while claude replaces it:
	// claude can only remove it and add it again. It can hold keys.
	Server json.RawMessage `json:"server,omitempty"`
}

// agyInstall has agy's two files. Created is about MCP and HooksCreated about Hooks, each
// as in claudeInstall.
type agyInstall struct {
	Hooks        string   `json:"hooks"`
	MCP          string   `json:"mcp"`
	Created      []string `json:"created"`
	HooksCreated []string `json:"hooks_created"`
}

const installSchema = 1

// readInstall returns nil when there is no install.json.
func readInstall(p localapi.Paths) (*install, error) {
	raw, err := os.ReadFile(p.Install)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// By itself: in a newer schema the other fields can have another form.
	var form struct {
		Schema int `json:"schema"`
	}
	if json.Unmarshal(raw, &form) == nil && form.Schema > installSchema {
		return nil, &refusedError{msg: p.Install + " was written by a newer vecnet. " + localUpdateAdvice(p, "")}
	}
	in := new(install)
	if err := json.Unmarshal(raw, in); err != nil || slices.ContainsFunc(in.Claude, func(c claudeInstall) bool { return !filepath.IsAbs(c.ConfigDir) || !filepath.IsAbs(c.Settings) }) ||
		in.Agy != nil && (!filepath.IsAbs(in.Agy.Hooks) || !filepath.IsAbs(in.Agy.MCP)) {
		return nil, &refusedError{msg: fmt.Sprintf("%s is damaged. Stop the hub with: systemctl --user disable --now %s. Then move that file and %s away and run: %s", p.Install, localruntime.HubUnitName, p.Unit, localEnableAgain)}
	}
	return in, nil
}

// localLatest is the command that installs the latest release. When a newer one failed
// here, or this is a prerelease, it says to wait for the next.
func localLatest(p localapi.Paths) string {
	const install = "npm install -g vecnet"
	f, _ := p.ReadUpdate()
	bad := f.FailedVersion
	if bad == "" || selfupdate.Newer(f.StartingVersion, bad) {
		bad = f.StartingVersion
	}
	if v := buildinfo.Current().Version; !selfupdate.Newer(bad, v) {
		if selfupdate.Prerelease(v) {
			return install + ", once a release is out that is newer than " + v
		}
		return install
	}
	return install + ", once a release is out that is newer than " + bad + ", which failed here"
}

// localUpdateAdvice says how to update this copy to newer, which runs. With "" it is the
// newer vecnet whose hub ran last, or the latest when nobody knows which that was.
func localUpdateAdvice(p localapi.Paths, newer string) string {
	const advice = "Update this copy with: "
	if newer == "" {
		f, _ := p.ReadUpdate()
		if newer = f.LastVersion; !selfupdate.Newer(newer, buildinfo.Current().Version) || newer == f.FailedVersion || newer == f.StartingVersion {
			return advice + localLatest(p)
		}
	}
	return advice + "npm install -g vecnet@" + newer
}

// localStartError is why the hub of this version cannot use its database, with the way
// out, "" when it has not said so.
func localStartError(p localapi.Paths) string {
	f, err := p.ReadUpdate()
	if err != nil || f.StartErrorVersion != buildinfo.Current().Version {
		return ""
	}
	return f.StartError
}

// localSetup is one run of enable, disable or refresh.
type localSetup struct {
	a         *app
	p         localapi.Paths
	in        *install
	version   string
	refresh   bool
	restarted bool // this run has restarted the hub
}

func (s *localSetup) say(format string, args ...any) {
	fmt.Fprintln(s.a.stdout, oneLine(fmt.Sprintf(format, args...)))
}

// save writes install.json, unless it has this content.
func (s *localSetup) save() error {
	in := *s.in
	in.Schema = installSchema
	in.PendingUnitSHA256 = append([]string{}, in.PendingUnitSHA256...) // [], never null
	in.Claude = append([]claudeInstall{}, in.Claude...)
	for i := range in.Claude {
		in.Claude[i].Created = append([]string{}, in.Claude[i].Created...)
	}
	if in.Agy != nil {
		agy := *in.Agy
		agy.Created, agy.HooksCreated = append([]string{}, agy.Created...), append([]string{}, agy.HooksCreated...)
		in.Agy = &agy
	}
	raw, err := json.MarshalIndent(in, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if old, err := os.ReadFile(s.p.Install); err == nil && bytes.Equal(old, raw) {
		return nil
	}
	if err := os.MkdirAll(s.p.Dir, 0o700); err != nil {
		return err
	}
	return writeHookSettings(s.p.Install, raw, 0o600, nil)
}

// lockInstall keeps other enable, disable and refresh runs out until unlock.
func (a *app) lockInstall(p localapi.Paths) (unlock func(), err error) {
	if err := os.MkdirAll(filepath.Dir(p.InstallLock), 0o700); err != nil {
		return nil, err
	}
	unlock, err = lockPath(a.ctx, p.InstallLock)
	if err != nil && a.ctx.Err() != nil {
		return nil, a.ctx.Err()
	}
	return unlock, err
}

// localInstallTemp matches only temporary file names that platform.CreateTemp
// makes for host.json and install.json (12 random bytes as 24 lowercase hex digits).
var localInstallTemp = regexp.MustCompile(`^\.(?:host|install)\.json\.[0-9a-f]{24}$`)

// sweepLocalInstallTemps removes leftover temporary files that a killed run left
// beside host.json and install.json. Call only while holding lockInstall.
func (a *app) sweepLocalInstallTemps(p localapi.Paths) {
	dirs := []string{filepath.Dir(p.Host)}
	if d := filepath.Dir(p.Install); d != dirs[0] {
		dirs = append(dirs, d)
	}
	for _, dir := range dirs {
		st, err := os.Lstat(dir)
		if err != nil || !st.IsDir() {
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			a.warn("could not read %s to remove leftover temporary files: %v", dir, err)
			continue
		}
		removed := false
		for _, entry := range entries {
			name := entry.Name()
			if !localInstallTemp.MatchString(name) || !entry.Type().IsRegular() {
				continue
			}
			path := filepath.Join(dir, name)
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				a.warn("could not remove temporary file %s: %v", path, err)
				continue
			}
			removed = true
		}
		if removed {
			if d, err := os.Open(dir); err == nil {
				_ = syncDir(d)
				_ = d.Close()
			}
		}
	}
}

// localFind returns the path of a program on the PATH of this command. Its
// directory is resolved: some version managers give each shell a symlink of its own.
func (a *app) localFind(name string) string {
	for _, dir := range filepath.SplitList(a.getenv("PATH")) {
		if !filepath.IsAbs(dir) || !runnable(filepath.Join(dir, name)) {
			continue
		}
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			dir = real
		}
		return filepath.Join(dir, name)
	}
	return ""
}

func runnable(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0
}

func isDir(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

// localProgram runs a program in home with the variables of this command that it
// can need, and more. The error does not have the program's output.
func (a *app) localProgram(home string, limit time.Duration, more []string, path string, args ...string) ([]byte, error) {
	return a.localProgramInput(home, limit, more, nil, path, args...)
}

// localProgramInput is localProgram with something to read on stdin.
func (a *app) localProgramInput(home string, limit time.Duration, more []string, stdin []byte, path string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(a.ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = home
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	cmd.Env = append([]string{"HOME=" + home, "VECNET_LOCAL_MAINTENANCE=0"}, more...)
	for _, name := range []string{
		"PATH", "USER", "LOGNAME", "LANG", "LC_ALL", "TERM", "TMPDIR", "DBUS_SESSION_BUS_ADDRESS",
		"XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME",
	} {
		if v := a.getenv(name); v != "" {
			cmd.Env = append(cmd.Env, name+"="+v)
		}
	}
	out, err := localHubRunner(cmd)
	if err != nil && ctx.Err() == context.DeadlineExceeded {
		err = fmt.Errorf("it did not end within %s", limit)
	}
	return out, err
}

// localSystem runs systemctl or loginctl. The error has what it said.
func (a *app) localSystem(home string, limit time.Duration, name string, args ...string) ([]byte, error) {
	path := a.localFind(name)
	if path == "" {
		return nil, errors.New(name + " is not on your PATH")
	}
	out, err := a.localProgram(home, limit, nil, path, args...)
	if says := strings.TrimSpace(oneLine(string(out))); err != nil && says != "" {
		err = fmt.Errorf("%w: %s", err, firstRunes(says, 300))
	}
	return out, err
}

func (s *localSetup) hubOptions() localruntime.HubOptions {
	return localruntime.HubOptions{
		Home: s.p.Home, Hub: s.in.Hub, Version: s.version, Path: s.a.getenv("PATH"), Getenv: s.a.getenv, NoRestart: s.refresh,
		Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
			s.restarted = s.restarted || slices.Contains(args, "restart")
			return s.a.localSystem(s.p.Home, localServiceTime, name, args...)
		},
	}
}

// localService is what systemd says about the hub's unit.
type localService struct{ active, file, dropIns string }

func (a *app) localService(home string) (s localService, err error) {
	out, err := a.localSystem(home, localClientTime, "systemctl", "--user", "show", "--property=ActiveState,UnitFileState,DropInPaths", "--", localruntime.HubUnitName)
	if err != nil {
		return s, err
	}
	for line := range strings.Lines(string(out)) {
		name, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch name {
		case "ActiveState":
			s.active = value
		case "UnitFileState":
			s.file = value
		case "DropInPaths":
			s.dropIns = value
		}
	}
	return s, nil
}

// notes are what a person should know about the service.
func (s localService) notes() (notes []string) {
	if s.dropIns != "" {
		notes = append(notes, "the service has drop-ins that vecnet did not write: "+s.dropIns)
	}
	return notes
}

// localLinger returns the advice for a user whose services stop at the last
// logout, "" when they do not or when nobody knows.
func (a *app) localLinger(home string) string {
	out, err := a.localSystem(home, localClientTime, "loginctl", "show-user", fmt.Sprint(os.Getuid()), "--property=Linger")
	if err != nil || strings.TrimSpace(string(out)) != "Linger=no" {
		return ""
	}
	return "the local hub stops at your last logout. To keep it running: loginctl enable-linger"
}

// askHub returns "" when the hub answers with this version, else what is wrong with
// it, and whether a restart helps. A newer hub is an error.
func (s *localSetup) askHub(limit time.Duration) (wrong string, restart bool, err error) {
	c, err := localapi.Dial(s.p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "its credential file is missing", true, nil
	case err != nil:
		return "its credential file cannot be used", true, nil
	}
	ctx, cancel := context.WithTimeout(s.a.ctx, max(limit, time.Millisecond))
	defer cancel()
	var st localapi.Status
	err = c.Do(ctx, http.MethodGet, "/v1/local/status", localapi.CallerNone, nil, &st)
	newer := ""
	var refused *localapi.Error
	switch {
	case s.a.ctx.Err() != nil:
		return "", false, s.a.ctx.Err()
	case err == nil && st.Version == s.version:
		return "", false, nil
	case err == nil && selfupdate.Newer(st.Version, s.version):
		newer = "vecnet " + st.Version
	case err == nil:
		return "it runs vecnet " + st.Version, true, nil
	case !errors.As(err, &refused):
		return "it does not answer", false, nil
	case refused.Code == localapi.CodeUnauthenticated:
		return "its credential file does not work", true, nil
	case refused.HubTooOld():
		return "it runs an older vecnet", true, nil
	case refused.Code == localapi.CodeAPIUnsupported:
		newer = "a newer vecnet"
	default:
		return "it reports an error", false, nil
	}
	return "", false, &refusedError{msg: fmt.Sprintf("the local hub runs %s, and this is the older %s. %s", newer, s.version, localUpdateAdvice(s.p, st.Version))}
}

// settle waits until the hub answers with this version. It restarts a hub that
// needs it, but only once, and not one that this run has just restarted. The caller
// has seen EnsureHub succeed, so the unit is vecnet's.
func (s *localSetup) settle() error {
	end := time.Now().Add(localHubWait)
	for {
		wrong, restart, err := s.askHub(min(localCallTime, time.Until(end)))
		if err != nil || wrong == "" {
			return err
		}
		if restart && !s.restarted {
			if err := localruntime.RestartHub(s.a.ctx, s.hubOptions()); err != nil {
				return &refusedError{msg: err.Error()}
			}
			end = time.Now().Add(localHubWait)
			continue
		}
		if !time.Now().Before(end) {
			if why := localStartError(s.p); why != "" {
				return &refusedError{msg: fmt.Sprintf("the local hub does not run as vecnet %s: %s", s.version, why)}
			}
			advice := "Look at: systemctl --user status " + localruntime.HubUnitName
			if !restart && !s.restarted { // then it was active before this run
				advice = "systemd calls it active, so it was not restarted. Run: " + localHubRestart + ". Then run this command again"
			}
			return &refusedError{msg: fmt.Sprintf("the local hub does not run as vecnet %s: %s. %s", s.version, wrong, advice)}
		}
		if !sleepCtx(s.a.ctx, 100*time.Millisecond) {
			return s.a.ctx.Err()
		}
	}
}

// begin finds the programs that enable and refresh write into files. install.json
// is not changed yet.
func (s *localSetup) begin() error {
	bin, err := localHubExecutable()
	if err != nil {
		return err
	}
	hub := filepath.Join(filepath.Dir(bin), "vecnet-hub")
	again := ". Install vecnet again: npm install -g vecnet"
	if selfupdate.ReleaseVersion(s.version) { // the latest can be one that failed
		again += "@" + s.version
	}
	if !runnable(hub) {
		return &refusedError{msg: "there is no program " + hub + again}
	}
	out, err := s.a.localProgram(s.p.Home, localClientTime, nil, hub, "--version")
	if err != nil {
		return &refusedError{msg: fmt.Sprintf("%s does not run: %v%s", hub, err, again)}
	}
	if got := strings.TrimSpace(oneLine(string(out))); got != "vecnet-hub "+s.version {
		return &refusedError{msg: fmt.Sprintf("%s says %q, and this is vecnet %s%s", hub, firstRunes(got, 80), s.version, again)}
	}
	s.in.Bin, s.in.Hub = bin, hub
	return nil
}

// ensureHub installs the unit. install.json has its hash before the unit is written,
// and keeps the old version until systemd has the unit.
func (s *localSetup) ensureHub(plan localruntime.HubResult) error {
	if !slices.Contains(s.in.PendingUnitSHA256, plan.UnitSHA256) {
		s.in.PendingUnitSHA256 = append(s.in.PendingUnitSHA256, plan.UnitSHA256)
	}
	if err := s.save(); err != nil {
		return err
	}
	done, err := localruntime.EnsureHub(s.a.ctx, s.hubOptions())
	if err != nil {
		return &refusedError{msg: err.Error()}
	}
	s.in.UnitSHA256, s.in.Version = done.UnitSHA256, s.version
	left := []string{}
	if s.refresh {
		// The hub was not restarted, and may run with one of these.
		left = slices.DeleteFunc(s.in.PendingUnitSHA256, func(hash string) bool { return hash == done.UnitSHA256 })
	}
	s.in.PendingUnitSHA256 = left
	return s.save()
}

// claudeVersionNumber finds the version with all that belongs to it, so that a
// pre-release does not pass for its release.
var claudeVersionNumber = regexp.MustCompile(`^\d+\.\d+\.\d+[0-9A-Za-z.+-]*`)

// claude is the installer for Claude Code. version asks the program for its version.
// Call it before findClaude: it looks which directories in install.json are away.
func (s *localSetup) claude(version bool) *claudeInstaller {
	c := &claudeInstaller{a: s.a, p: s.p, bin: s.in.Bin, refresh: s.refresh, save: s.save, say: s.say}
	for _, client := range s.in.Claude {
		if !isDir(client.ConfigDir) && !c.isAway(client) {
			c.away = append(c.away, client.ConfigDir)
		}
	}
	if runnable(s.in.ClaudeBin) {
		c.claude = s.in.ClaudeBin
	}
	if found := s.a.localFind("claude"); found != "" && !s.refresh {
		c.claude = found
	}
	if version && c.claude != "" {
		if out, err := s.a.localProgram(s.p.Home, localClientTime, nil, c.claude, "--version"); err == nil {
			c.version = claudeVersionNumber.FindString(strings.TrimSpace(string(out)))
		}
	}
	return c
}

// findClaude adds the config directories of Claude Code to install.json's list. Only
// disable drops one: it can be away for a while, with our hooks in it. A directory
// with two names is there once.
func (s *localSetup) findClaude(installed bool, named []string) error {
	add := func(dir string, isDefault bool) {
		if to, err := os.Readlink(dir); err == nil && !isDir(dir) {
			// The list has the directory that the link led to.
			if !filepath.IsAbs(to) {
				to = filepath.Join(filepath.Dir(dir), to)
			}
			if slices.ContainsFunc(s.in.Claude, claudeInstall{ConfigDir: hookResolvePath(to), DefaultDir: isDefault}.same) {
				return
			}
		}
		dir = hookResolvePath(dir)
		client := claudeInstall{ConfigDir: dir, DefaultDir: isDefault, Settings: filepath.Join(dir, "settings.json")}
		if !slices.ContainsFunc(s.in.Claude, client.same) {
			s.in.Claude = append(s.in.Claude, client)
		}
	}
	usual := filepath.Join(s.p.Home, ".claude")
	set := s.a.getenv("CLAUDE_CONFIG_DIR") != ""
	if isDir(usual) || installed && !set {
		add(usual, true)
	}
	if set {
		// Also when it names ~/.claude: Claude Code then has another .claude.json.
		if dir, ok := claudeConfigDir(s.a.getenv); ok && (isDir(dir) || installed) {
			add(dir, false)
		}
	}
	for _, dir := range named {
		if dir == "" {
			return usageErr("local enable: --claude-config-dir needs a directory")
		}
		dir, err := filepath.Abs(dir)
		if err != nil {
			return err
		}
		if !isDir(dir) {
			return &refusedError{msg: "there is no directory " + dir + ". Give --claude-config-dir the directory that CLAUDE_CONFIG_DIR has for those sessions"}
		}
		// By name, not by file: a session that has this directory in CLAUDE_CONFIG_DIR
		// reads the .claude.json in it, also when ~/.claude is a link to it.
		add(dir, dir == usual)
	}
	return nil
}

// noUpdates returns why the hub cannot update itself, "" when it can. The hub is a
// service, so npm settings from the variables of this command do not count.
func (s *localSetup) noUpdates() string {
	if !selfupdate.ReleaseVersion(s.version) {
		return localUpdateReason(selfupdate.ReasonDevelopment)
	}
	sys := localUpdateSystem()
	sys.Executable = func() (string, error) { return s.in.Hub, nil }
	sys.Getenv = func(name string) string {
		if strings.HasPrefix(strings.ToLower(name), "npm_config_") {
			return ""
		}
		return s.a.getenv(name)
	}
	sys.LookPath = func(name string) (string, error) {
		if path := s.a.localFind(name); path != "" {
			return path, nil
		}
		return "", exec.ErrNotFound
	}
	sys.Run = selfupdate.WithoutNotifier(func(ctx context.Context, name string, args, env []string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Dir, cmd.Env = s.p.Home, env
		return localHubRunner(cmd)
	})
	_, reason := selfupdate.Detect(s.a.ctx, sys, s.version)
	return localUpdateReason(reason)
}

// autoUpdate turns automatic updates on, or says in a preview that it would. It returns
// the change, "" for none, and what a person should know.
func (s *localSetup) autoUpdate(write bool) (change, note string, err error) {
	config, err := localconfig.Load(s.p.Config)
	if err == nil && !config.UpdatesAuto {
		change = "set updates.auto = true in " + s.p.Config
		if write {
			err = localconfig.Set(s.p.Config, "updates.auto", true)
		}
	}
	if err != nil {
		return "", "", fmt.Errorf("automatic updates were not turned on: %w", err)
	}
	if why := s.noUpdates(); why != "" {
		if selfupdate.ReleaseVersion(s.version) {
			why += localLooksAgain
		}
		return change, "automatic updates cannot run here: " + why + ". Update by hand with: " + localLatest(s.p), nil
	}
	var st localapi.Status
	if change != "" {
		note = "the hub installs new vecnet releases from npm by itself. The first time it also downloads the version that runs now, about 75 MB, so that it can go back to it without a network."
	} else if _, err := s.a.localGet("/v1/local/status", &st); err == nil {
		if why, _ := localUnavailable(st.Updates); why != "" { // its next look can be 6 hours away
			note = "the hub could not update itself when it last looked: " + why + localLooksAgain + "."
		}
	}
	return change, note, nil
}

// updatesOn is for an enable without --auto-update: disable keeps the setting, so
// updates can be on from an earlier time. It returns "" when they are off.
func (s *localSetup) updatesOn() string {
	if config, err := localconfig.Load(s.p.Config); err != nil || !config.UpdatesAuto {
		return ""
	}
	return "automatic updates are on. To turn them off, set auto = false under [updates] in " + s.p.Config
}

// agy is the installer for agy. Call it before findAgy, for the same reason as claude.
func (s *localSetup) agy() *agyInstaller {
	g := &agyInstaller{a: s.a, p: s.p, bin: s.in.Bin, save: s.save, say: s.say}
	if s.in.Agy != nil {
		if dir := filepath.Dir(s.in.Agy.Hooks); !isDir(dir) {
			g.away = []string{dir}
		}
	}
	return g
}

// findAgy adds agy to install.json when it has a directory of its own.
func (s *localSetup) findAgy() {
	dir := filepath.Join(s.p.Home, ".gemini", "config")
	if s.in.Agy != nil || !isDir(dir) && !isDir(filepath.Join(s.p.Home, ".gemini", "antigravity-cli")) {
		return
	}
	s.in.Agy = &agyInstall{Hooks: filepath.Join(dir, "hooks.json"), MCP: filepath.Join(dir, "mcp_config.json")}
}

func (a *app) localEnable(write, autoUpdate bool, configDirs []string, web localWebOptions) error {
	hubURL, err := web.validate()
	if err != nil {
		return err
	}
	p, err := a.localPaths()
	if err != nil {
		return err
	}
	s := &localSetup{a: a, p: p, in: &install{}, version: buildinfo.Current().Version}
	if err := s.begin(); err != nil {
		return err
	}
	var webToken string
	if write && web.enabled {
		if _, err := checkLocalConfigWritable(p.Config); err != nil {
			return err
		}
		if web.hasToken {
			if webToken, err = a.readHostInvite(); err != nil {
				return err
			}
		}
	}
	bin, hub := s.in.Bin, s.in.Hub
	if write {
		unlock, err := a.lockInstall(p)
		if err != nil {
			return err
		}
		defer unlock()
		a.sweepLocalInstallTemps(p)
	}
	webPlan, err := prepareLocalWeb(p, web, hubURL, webToken)
	if err != nil {
		return err
	}
	old, err := readInstall(p)
	if err != nil {
		return err
	}
	if old != nil {
		s.in = old
		s.in.Bin, s.in.Hub, s.in.Disabled = bin, hub, false
	}
	plan, err := localruntime.PreviewHub(a.ctx, s.hubOptions())
	if err != nil {
		return &refusedError{msg: err.Error()}
	}
	wrong, restart, err := s.askHub(localCallTime)
	if err != nil {
		return err
	}
	claude := s.claude(true)
	if err := s.findClaude(claude.claude != "", configDirs); err != nil {
		return err
	}
	s.in.ClaudeBin = claude.claude
	agy := s.agy()
	s.findAgy()
	clients := []clientInstaller{claude, agy}
	away := slices.Concat(claude.away, agy.away)

	if !write {
		var changes, open []string // open is what enable cannot do
		if old == nil {
			changes = append(changes, "use "+p.Dir+" for the hub's messages, its credential and install.json")
		}
		if plan.Changed {
			changes = append(changes, "write "+p.Unit+", enable it and restart the hub")
		} else if wrong != "" {
			// Only now, because a preview needs no systemd otherwise.
			if service, err := a.localService(p.Home); err == nil && service.active == "active" && !restart {
				open = append(open, "systemd calls the local hub active, but "+wrong+", and enable does not restart it. First run: "+localHubRestart)
			} else {
				changes = append(changes, "start or restart the hub: "+wrong)
			}
		}
		var problems []error
		for _, c := range clients {
			more, err := c.Preview(s.in)
			changes, problems = append(changes, more...), append(problems, err)
		}
		updates := s.updatesOn()
		if autoUpdate {
			change, note, err := s.autoUpdate(false)
			if change != "" {
				changes = append(changes, change)
			}
			updates, problems = note, append(problems, err)
		}
		webChanges, webNote := s.previewWeb(webPlan)
		changes = append(changes, webChanges...)
		for _, note := range append(open, awayNotes(away)...) {
			s.say("%s", note)
		}
		if len(changes) == 0 && len(open)+len(away) == 0 {
			s.say("vecnet local is enabled, and there is nothing to change")
		} else if len(changes) == 0 {
			s.say("vecnet local is enabled, and there is nothing else to change")
		} else {
			s.say("vecnet local enable would:")
			for _, change := range changes {
				s.say("- %s", change)
			}
		}
		s.clientNotes(claude, agy)
		if updates != "" {
			s.say("%s", updates)
		}
		if webNote != "" {
			s.say("%s", webNote)
		}
		if len(changes) > 0 {
			s.say("Nothing was changed. To do this, run it again with --write.")
		}
		return refuseAll(problems)
	}

	// Before the first write. What it says about drop-ins is right only once
	// systemd has the unit.
	if _, err := a.localService(p.Home); err != nil {
		return &refusedError{msg: fmt.Sprintf("vecnet local runs its hub as a systemd user service, and systemctl --user does not work here: %v", err)}
	}
	// Before install.json names them: one that is missing there has been there, also
	// when this run fails now. Install reports what cannot be made.
	for _, client := range s.in.Claude {
		if !claude.isAway(client) {
			_ = os.MkdirAll(client.ConfigDir, 0o755)
		}
	}
	if s.in.Agy != nil && len(agy.away) == 0 {
		_ = os.MkdirAll(filepath.Dir(s.in.Agy.Hooks), 0o755)
	}
	if err := s.ensureHub(plan); err != nil {
		return err
	}
	if err := s.settle(); err != nil {
		return err
	}
	if plan.Changed {
		s.say("wrote %s", p.Unit)
	}
	s.say("the local hub %s is running", s.version)
	var problems []error
	for _, c := range clients {
		problems = append(problems, c.Install(s.in))
	}
	if autoUpdate {
		change, note, err := s.autoUpdate(true)
		if problems = append(problems, err); change != "" {
			s.say("%s", change)
		}
		if note != "" {
			s.say("%s", note)
		}
	} else if note := s.updatesOn(); note != "" {
		s.say("%s", note)
	}
	for _, note := range awayNotes(away) {
		s.say("%s", note)
	}
	s.clientNotes(claude, agy)
	if service, err := a.localService(p.Home); err == nil {
		for _, note := range service.notes() {
			s.say("%s", note)
		}
	}
	if advice := a.localLinger(p.Home); advice != "" {
		s.say("%s", advice)
	}
	for _, note := range []string{claude.open.note("Claude Code"), agy.open.note("agy")} {
		if note != "" {
			s.say("%s", note)
		}
	}
	if err := refuseAll(problems); err != nil {
		return err
	}
	return s.applyWeb(webPlan)
}

func (s *localSetup) clientNotes(claude *claudeInstaller, agy *agyInstaller) {
	if len(s.in.Claude) == 0 && s.in.Agy == nil {
		s.say("found no client to install hooks for. After you have installed one, run: %s", localEnableAgain)
	}
	for _, note := range append(claude.notes(s.in), agy.notes(s.in)...) {
		s.say("%s", note)
	}
}

// refuseAll joins what went wrong with single clients; the rest was done.
func refuseAll(problems []error) error {
	if err := errors.Join(problems...); err != nil {
		return &refusedError{msg: strings.ReplaceAll(err.Error(), "\n", "\nvecnet: ")}
	}
	return nil
}

// localRefresh points what enable installed at this copy of vecnet. The hub runs it
// after an update, so it does not restart the hub.
func (a *app) localRefresh() error {
	p, err := a.localPaths()
	if err != nil {
		return err
	}
	unlock, err := a.lockInstall(p)
	if err != nil {
		return err
	}
	defer unlock()
	a.sweepLocalInstallTemps(p)
	in, err := readInstall(p)
	if err != nil || in == nil || in.Disabled {
		return err
	}
	s := &localSetup{a: a, p: p, in: in, version: buildinfo.Current().Version, refresh: true}
	if err := s.begin(); err != nil {
		return err
	}
	plan, err := localruntime.PreviewHub(a.ctx, s.hubOptions())
	if err != nil {
		return &refusedError{msg: err.Error()}
	}
	if err := s.ensureHub(plan); err != nil {
		return err
	}
	if len(s.in.PendingUnitSHA256) > 0 {
		s.say("an earlier run did not finish, so the hub may still run an older service. Run: %s", localEnableAgain)
	}
	return refuseAll([]error{s.claude(true).Install(s.in), s.agy().Install(s.in)})
}

func (a *app) localDisable(purge bool) error {
	p, err := a.localPaths()
	if err != nil {
		return err
	}
	unlock, err := a.lockInstall(p)
	if err != nil {
		return err
	}
	defer unlock()
	a.sweepLocalInstallTemps(p)
	in, err := readInstall(p)
	if err != nil {
		return err
	}
	s := &localSetup{a: a, p: p, in: in, version: buildinfo.Current().Version}
	var problems []error
	if in == nil {
		s.in = &install{}
	} else {
		in.Disabled = true
		if err := s.save(); err != nil {
			return err
		}
		problems = append(problems, s.claude(false).Remove(in), s.agy().Remove(in))
	}
	// This needs the hashes in install.json, so that file goes last.
	problems = append(problems, localruntime.RemoveHub(a.ctx, s.hubOptions()))
	if link := localEnabledLink(p); link != "" {
		s.say("the service is still enabled in systemd, although its unit file is gone. Run: systemctl --user disable %s. If systemctl says that there is no such unit, delete %s", localruntime.HubUnitName, link)
	}
	release, err := holdStoppedHub(p)
	if err != nil {
		return refuseAll(append(problems, err))
	}
	defer release()
	if err := refuseAll(problems); err != nil {
		return err
	}
	if !purge {
		if in == nil {
			s.say("vecnet local is not enabled")
			return nil
		}
		if err := os.Remove(p.Install); err != nil {
			return err
		}
		s.say("vecnet local is disabled. Its messages are still in %s. To delete them: vecnet local disable --purge", p.Dir)
		cfg, _ := localconfig.Load(p.Config)
		_, hostStatErr := os.Lstat(p.Host)
		switch {
		case cfg.WebList && hostStatErr == nil:
			s.say("the host credential in %s and web.list in %s were kept. The main hub shows this machine as offline until you run: %s", p.Host, p.Config, localEnableAgain)
		case cfg.WebList:
			s.say("web.list in %s was kept", p.Config)
		case hostStatErr == nil:
			s.say("the host credential in %s was kept. The main hub shows this machine as offline until you run: vecnet local enable --web --write", p.Host)
		}
		return nil
	}
	if st, err := os.Lstat(p.Dir); err == nil && !st.IsDir() {
		return &refusedError{msg: p.Dir + " is not a directory of vecnet's own, so nothing was deleted. Delete it, and what it points to, yourself"}
	}
	host, hostErr := p.ReadHost()
	// The host id is only in p.Dir. If this fails, the next run must still find it.
	if err := os.Remove(p.Config); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	err = os.RemoveAll(p.Dir)
	if err == nil {
		s.say("vecnet local is disabled, and %s and %s are deleted", p.Dir, p.Config)
	} else if _, statErr := os.Lstat(p.Host); !errors.Is(statErr, fs.ErrNotExist) {
		return err
	}
	if hostErr == nil {
		s.say("the previous entry stays listed until you run: %s", hostRevokeCommand(host.HostID))
	} else if !errors.Is(hostErr, fs.ErrNotExist) {
		s.say("%s was damaged, so its host id could not be read. If this machine was listed on a main hub, check with: vecnet host list and remove it with: vecnet host revoke <host_id>", p.Host)
	}
	return err
}

// localEnabledLink returns the link that enables the service when the unit's file is
// gone, else "". RemoveHub does nothing then, and systemd reports no state for such a
// unit. Some releases of systemd 252 to 256 refuse to disable it.
func localEnabledLink(p localapi.Paths) string {
	link := filepath.Join(filepath.Dir(p.Unit), "default.target.wants", localruntime.HubUnitName)
	if _, err := os.Lstat(p.Unit); !errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	if _, err := os.Lstat(link); err != nil {
		return ""
	}
	return link
}

// holdStoppedHub fails while a hub uses the data, and keeps a new one from
// starting until release. RemoveHub does not see a hub whose unit file is gone, and
// a hub that hangs still has its lock.
func holdStoppedHub(p localapi.Paths) (release func(), err error) {
	running := &refusedError{msg: fmt.Sprintf("a local hub is still running, so its data was kept. Stop it with: systemctl --user stop %s. If you started it by hand, end vecnet-hub --local. Then run this command again", localruntime.HubUnitName)}
	if conn, err := net.DialTimeout("unix", p.Socket, time.Second); err == nil {
		conn.Close()
		return nil, running
	}
	f, err := os.OpenFile(p.Lock, os.O_RDWR, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return func() {}, nil // no hub has run here
	}
	if err != nil {
		return nil, err
	}
	free, err := platform.TryLock(f)
	if err == nil && !free {
		err = running
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

// localInstalled are the lines of status about what enable installed, and whether
// systemd calls the hub active and its unit is there. enable restarts any other hub.
func (a *app) localInstalled(p localapi.Paths, in *install) (lines []string, active bool) {
	service, err := a.localService(p.Home)
	if err != nil {
		lines = append(lines, fmt.Sprintf("%s: unknown: %v", localruntime.HubUnitName, err))
	} else {
		lines = append(lines, fmt.Sprintf("%s: %s, %s", localruntime.HubUnitName, cmp.Or(service.active, "unknown"), cmp.Or(service.file, "not installed")))
		lines = append(lines, service.notes()...)
	}
	if in.Disabled {
		lines = append(lines, "vecnet local is disabled, but not everything could be removed. Run: vecnet local disable")
	}
	for _, c := range in.Claude {
		line := "Claude Code: hooks in " + c.Settings
		if !isDir(c.ConfigDir) {
			line += ", but " + c.ConfigDir + localAway
		}
		lines = append(lines, line)
	}
	if in.Agy != nil {
		line := "agy: hooks in " + in.Agy.Hooks
		if dir := filepath.Dir(in.Agy.Hooks); !isDir(dir) {
			line += ", but " + dir + localAway
		}
		lines = append(lines, line, localapi.TextAgyStatus)
	}
	if advice := a.localLinger(p.Home); advice != "" {
		lines = append(lines, advice)
	}
	_, err = os.Lstat(p.Unit)
	return append(lines, "After you upgrade Node, run "+localEnableAgain+" again: the service keeps the directory of the Node it was installed with."), service.active == "active" && err == nil
}
