//go:build linux

package localruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/selfupdate"
)

// HubUnitName is the user service that runs the local hub.
const HubUnitName = "vecnet-local.service"

// HubOptions says what to install. A nil Getenv uses os.Getenv, and a nil Run
// runs the command with a small explicit environment.
//
// Nothing here locks or writes install.json: the caller holds
// localapi.Paths.InstallLock from before PreviewHub until it has saved the hash.
// It adds PreviewHub's hash to the pending ones before EnsureHub, and drops them
// only after EnsureHub succeeded: the unit on disk can be from any failed run.
type HubOptions struct {
	Home, Hub, Version, Path string // Hub: native vecnet-hub; Path: PATH for npm and node
	Getenv                   func(string) string
	Run                      func(context.Context, string, ...string) ([]byte, error)
	NoRestart                bool // refresh: the hub is its parent
}

// HubResult is the unit's path and hash, and whether anything was done.
type HubResult struct {
	Unit, UnitSHA256 string
	Changed          bool
}

// hubState is the part of install.json that concerns the unit, and the unit
// itself, nil when there is none.
type hubState struct {
	Version           string   `json:"version"`
	UnitSHA256        string   `json:"unit_sha256"`
	PendingUnitSHA256 []string `json:"pending_unit_sha256"`
	unit              []byte
}

// EnsureHub writes, enables and starts the unit, as far as that is needed.
func EnsureHub(ctx context.Context, o HubOptions) (HubResult, error) {
	o = hubDefaults(o)
	p, state, unit, e := planHub(o)
	if e != nil {
		return HubResult{}, e
	}
	r := hubResult(p, state, unit)
	commands := [][]string{}
	if r.Changed {
		commands = append(commands, []string{"daemon-reload"})
	}
	if !o.NoRestart {
		// Asked before the write, so that nothing changes without a user systemd.
		out, e := hubSystemctl(ctx, o, "show", "--property=ActiveState,UnitFileState", "--", HubUnitName)
		if e != nil {
			return HubResult{}, e
		}
		service := strings.Split(string(out), "\n")
		if !slices.Contains(service, "UnitFileState=enabled") {
			commands = append(commands, []string{"enable", "--", HubUnitName})
		}
		if r.Changed || !slices.Contains(service, "ActiveState=active") {
			commands = append(commands, []string{"restart", "--", HubUnitName})
		}
	}
	if string(state.unit) != string(unit) {
		if e = mkdirSafe(p.Home, filepath.Dir(p.Unit), 0755); e != nil {
			return HubResult{}, e
		}
		if e = atomicWrite(p.Unit, unit, 0644); e != nil {
			return HubResult{}, e
		}
	}
	for _, args := range commands {
		if _, e = hubSystemctl(ctx, o, args...); e != nil {
			return HubResult{}, e
		}
	}
	r.Changed = len(commands) > 0
	return r, nil
}

// PreviewHub makes the checks of EnsureHub and returns the unit it would
// install. It does not ask systemd, so Changed is about the unit file only.
func PreviewHub(_ context.Context, o HubOptions) (HubResult, error) {
	p, state, unit, e := planHub(hubDefaults(o))
	if e != nil {
		return HubResult{}, e
	}
	return hubResult(p, state, unit), nil
}

// RestartHub restarts the hub with the unit it has.
func RestartHub(ctx context.Context, o HubOptions) error {
	_, e := hubSystemctl(ctx, hubDefaults(o), "restart", "--", HubUnitName)
	return e
}

// RemoveHub stops the hub and deletes its unit. It returns after the hub has
// stopped, and does nothing when there is no unit file.
func RemoveHub(ctx context.Context, o HubOptions) error {
	o = hubDefaults(o)
	p, e := localapi.PathsFor(o.Home)
	if e != nil {
		return e
	}
	state, e := readHub(p)
	if e != nil || state.unit == nil {
		return e
	}
	if _, e = hubSystemctl(ctx, o, "disable", "--now", "--", HubUnitName); e != nil {
		return e
	}
	if e = os.Remove(p.Unit); e != nil {
		return e
	}
	if e = syncDir(filepath.Dir(p.Unit)); e != nil {
		return e
	}
	_, e = hubSystemctl(ctx, o, "daemon-reload")
	return e
}

func hubDefaults(o HubOptions) HubOptions {
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	if o.Run == nil {
		o.Run = runner(Options{Home: o.Home, Getenv: o.Getenv})
	}
	return o
}

func hubSystemctl(ctx context.Context, o HubOptions, args ...string) ([]byte, error) {
	out, e := o.Run(ctx, "systemctl", append([]string{"--user"}, args...)...)
	if e != nil {
		return nil, fmt.Errorf("systemctl --user %s failed: %w. Look at: systemctl --user status %s", args[0], e, HubUnitName)
	}
	return out, nil
}

// planHub makes every check that needs no systemd and returns what is
// installed and the unit that should be.
func planHub(o HubOptions) (p localapi.Paths, state hubState, unit []byte, e error) {
	if p, e = localapi.PathsFor(o.Home); e != nil {
		return
	}
	if _, e = homePath(p.Home); e != nil {
		e = fmt.Errorf("cannot use the home directory %s: %w", p.Home, e)
		return
	}
	if xdg := o.Getenv("XDG_CONFIG_HOME"); xdg != "" && filepath.Clean(xdg) != filepath.Join(p.Home, ".config") {
		e = fmt.Errorf("XDG_CONFIG_HOME is %s, and the local hub's user service has to be in %s. Unset XDG_CONFIG_HOME and try again", xdg, filepath.Dir(p.Unit))
		return
	}
	if !filepath.IsAbs(o.Hub) || unsafeString(o.Path) {
		e = fmt.Errorf("the path of vecnet-hub %q must be absolute, and PATH must not contain a line break", o.Hub)
		return
	}
	// systemd does not load a unit with such a path, however it is escaped.
	if !utf8.ValidString(o.Hub) || strings.ContainsFunc(o.Hub, func(r rune) bool { return r < ' ' || r == 0x7f || strings.ContainsRune(`"'\`, r) }) {
		e = fmt.Errorf("systemd cannot run %q: the path contains a quote, an apostrophe, a backslash, a control character or invalid UTF-8. Install vecnet in a directory without them", o.Hub)
		return
	}
	if state, e = readHub(p); e != nil {
		return
	}
	if selfupdate.Newer(state.Version, o.Version) {
		e = fmt.Errorf("the local hub was installed by vecnet %s, and this is the older %s. Update this copy with: npm install -g vecnet@%s", state.Version, o.Version, state.Version)
		// With an older or blank last_version its hub never ran, or an older one has run since.
		if f, err := p.ReadUpdate(); err == nil && (f.StartingVersion == state.Version || f.FailedVersion == state.Version || f.LastVersion == "" || selfupdate.Newer(state.Version, f.LastVersion)) {
			e = fmt.Errorf("the local hub was installed by vecnet %s, and this is the older %s. To go back to %s, which keeps the messages: vecnet local disable, then vecnet local enable --write", state.Version, o.Version, o.Version)
		}
		return
	}
	if e = checkPath(p.Home, filepath.Dir(p.Unit)); e != nil {
		e = fmt.Errorf("cannot use %s: %w. Every directory on the way there from your home must be yours, writable only by you, and not a symlink", filepath.Dir(p.Unit), e)
		return
	}
	return p, state, makeHubUnit(p.Home, o.Hub, hubPath(o.Path)), nil
}

// hubResult counts a unit that is not recorded, or any other pending one, as a
// change: after a failed run systemd may have another unit than the one on disk.
func hubResult(p localapi.Paths, state hubState, unit []byte) HubResult {
	r := HubResult{Unit: p.Unit, UnitSHA256: sum(unit)}
	r.Changed = string(state.unit) != string(unit) || state.UnitSHA256 != r.UnitSHA256 ||
		slices.ContainsFunc(state.PendingUnitSHA256, func(hash string) bool { return hash != r.UnitSHA256 })
	return r
}

// readHub refuses a unit whose hash is not in install.json. It never renders
// the unit to compare: a release with another template would refuse its own.
func readHub(p localapi.Paths) (hubState, error) {
	var state hubState
	b, e := os.ReadFile(p.Install)
	if e == nil {
		if e = json.Unmarshal(b, &state); e != nil {
			return state, fmt.Errorf("%s is damaged: %w. Repair it, or move it away and run this command again", p.Install, e)
		}
	} else if !errors.Is(e, fs.ErrNotExist) {
		return state, e
	}
	st, e := os.Lstat(p.Unit)
	if errors.Is(e, fs.ErrNotExist) {
		return state, nil
	}
	if e != nil {
		return state, e
	}
	if st.Mode().IsRegular() {
		if state.unit, e = os.ReadFile(p.Unit); e != nil {
			return state, e
		}
		if hash := sum(state.unit); hash == state.UnitSHA256 || slices.Contains(state.PendingUnitSHA256, hash) {
			return state, nil
		}
	}
	return state, fmt.Errorf("%s is not the file that vecnet wrote, so it was left alone. Stop it with: systemctl --user disable --now %s. Then move the file away and run this command again", p.Unit, HubUnitName)
}

// hubPath is the service's PATH. Updates need npm and node, and a user service
// does not get the PATH that a Node version manager sets up in a shell.
//
// Given its own result it returns the same, so a refresh by the service changes
// nothing: the directories keep their order, and the system ones are searched too.
func hubPath(search string) string {
	const system = "/usr/local/bin:/usr/bin:/bin"
	search += ":" + system
	npm, _ := findExecutable("npm", search)
	node, _ := findExecutable("node", search)
	var dirs []string
	for _, dir := range filepath.SplitList(search) {
		if npm != filepath.Join(dir, "npm") && node != filepath.Join(dir, "node") {
			continue
		}
		// Some version managers give each shell its own symlink to one directory.
		if real, e := filepath.EvalSymlinks(dir); e == nil && !strings.Contains(real, ":") && !unsafeString(real) {
			dir = real
		}
		if !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	return strings.Join(append(dirs, system), ":")
}

func makeHubUnit(home, hub, path string) []byte {
	return []byte(strings.Join([]string{
		"# vecnet managed local hub v1",
		"[Unit]",
		"Description=vecnet local hub",
		"[Service]",
		"Type=simple",
		"UMask=0077",
		"Environment=" + quote("HOME="+home, false),
		"Environment=" + quote("PATH="+path, false),
		"Environment=" + quote("VECNET_LOCAL_MAINTENANCE=0", false),
		// systemd expands $ in arguments but not in the program's path, where
		// a doubled $ would stay doubled.
		"ExecStart=" + quote(hub, false) + " --local",
		"KillMode=mixed", // the hub stops npm itself
		"Restart=on-failure",
		"RestartSec=5",
		"TimeoutStopSec=90",
		"[Install]",
		"WantedBy=default.target",
		"",
	}, "\n"))
}
