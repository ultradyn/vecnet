// Package selfupdatetest is an in-memory host for tests of the hub's own
// updates: a global npm install of vecnet that Detect and Redetect accept, a
// fake npm with a cache that swaps the package as the real one does, and the
// new binary's --version self-check. Nothing touches the real filesystem, runs
// a command or reaches npm.
package selfupdatetest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/XertroV/vecnet/internal/selfupdate"
)

// Paths of the fake install.
const (
	Prefix  = "/p"
	Modules = Prefix + "/lib/node_modules"
	Root    = Modules + "/vecnet"
	Exe     = Root + "/native/linux-x64/vecnet-hub"
	NPM     = Prefix + "/bin/npm"
	// Retired is where npm moves the old package while it installs another.
	Retired = Modules + "/.vecnet-x"
)

// LongPath is a file of the package, whose path is as long as the longest in a release.
const LongPath = "connectors/launcher/src/backends/codex-app-server/compatibility.ts"

// Host is a fake Linux x64 host with vecnet installed globally at Prefix.
type Host struct {
	mu        sync.Mutex
	files     map[string]string
	locked    map[string]bool
	installs  [][]string
	downloads []string
	cache     map[string]bool // versions in npm's cache
	broken    map[string]bool
	failing   map[string]bool
	killed    map[string]map[string]string // by version, what npm had written at Root
	offline   bool
	swapped   bool
}

// New returns a host whose installed package is version.
func New(version string) *Host {
	h := &Host{
		files:  map[string]string{NPM: "#!/usr/bin/env node"},
		locked: map[string]bool{}, cache: map[string]bool{}, broken: map[string]bool{},
		failing: map[string]bool{}, killed: map[string]map[string]string{},
	}
	h.put(version)
	h.link()
	return h
}

// put writes the whole package at Root.
func (h *Host) put(version string) {
	for p, content := range Package(version) {
		h.files[Root+"/"+p] = content
	}
}

// commands are npm's links to the package's programs, and where it moves them while
// it installs another version.
var commands = map[string]string{
	Prefix + "/bin/vecnet":     Prefix + "/bin/.vecnet-x",
	Prefix + "/bin/vecnet-hub": Prefix + "/bin/.vecnet-hub-x",
}

// link writes the commands, the last thing that npm install does.
func (h *Host) link() {
	for command, retired := range commands {
		h.files[command] = "link"
		h.remove(retired)
	}
}

// Package is the whole package of version, by path below Root. Its BUILD_INFO.json
// names the programs and the launcher's files, as that of a release does.
func Package(version string) map[string]string {
	binaries := map[string]string{
		strings.TrimPrefix(Exe, Root+"/"): elfX8664 + version,
		"native/linux-x64/vecnet":         elfX8664 + "cli " + version,
		"native/win32-arm64/vecnet.exe":   "MZ " + version,
	}
	assets := map[string]string{
		"connectors/hub-client/package.json": `{"type":"module"}`,
		"connectors/launcher/src/main.ts":    "// " + version,
		LongPath:                             "// long " + version,
	}
	files := map[string]string{
		"package.json": pkg(version), "bin/run.cjs": "// " + version,
		"bin/vecnet.cjs": "#!/usr/bin/env node", "bin/vecnet-hub.cjs": "#!/usr/bin/env node",
	}
	inventory := func(contents map[string]string) map[string]string {
		sums := map[string]string{}
		for p, content := range contents {
			sum := sha256.Sum256([]byte(content))
			files[p], sums[p] = content, hex.EncodeToString(sum[:])
		}
		return sums
	}
	info, err := json.Marshal(map[string]any{
		"version": version, "binaries": inventory(binaries), "launcher": map[string]any{"assets": inventory(assets)},
	})
	if err != nil {
		panic(err)
	}
	files["BUILD_INFO.json"] = string(info)
	return files
}

// Break makes the self-check of version fail.
func (h *Host) Break(version string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.broken[version] = true
}

// FailInstall makes npm install of version fail before it changes anything.
func (h *Host) FailInstall(version string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.failing[version] = true
}

// KillInstall makes npm install of version die after it moved the old package to
// Retired and the commands aside, and wrote partial, whose keys are paths below Root;
// "" is Root itself, an empty directory.
func (h *Host) KillInstall(version string, partial map[string]string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.killed[version] = partial
}

// SetOffline takes the registry away from npm, or gives it back.
func (h *Host) SetOffline(offline bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.offline = offline
}

// Replace swaps the package for version, as npm run by hand does.
func (h *Host) Replace(version string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.remove(Root)
	h.put(version)
	h.link()
	h.swapped = true
}

func pkg(version string) string { return `{"name":"vecnet","version":"` + version + `"}` }

// elfX8664 is the start of a little-endian ELF64 x86-64 executable.
var elfX8664 = string([]byte{0x7f, 'E', 'L', 'F', 2, 1, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2, 0, 62, 0})

// Install is the fake npm install: it records argv and swaps the package for
// the requested vecnet@<version>. Like npm, it refuses to when an earlier run
// left the old package at Retired, and without the registry it needs the version
// in its cache and --prefer-offline.
func (h *Host) Install(_ context.Context, name string, args, _ []string) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.installs = append(h.installs, append([]string{name}, args...))
	last := args[len(args)-1]
	v, ok := strings.CutPrefix(last, "vecnet@")
	if !ok {
		return nil, errors.New("unexpected package")
	}
	switch {
	case h.failing[v]:
		return []byte("npm error code E500"), errors.New("exit status 1")
	case h.offline && !(h.cache[v] && slices.Contains(args, "--prefer-offline")):
		return []byte("npm error code ENOTFOUND"), errors.New("exit status 1")
	case h.exists(Root) && h.exists(Retired):
		return []byte("npm error code ENOTEMPTY"), errors.New("exit status 190")
	}
	partial, killed := h.killed[v]
	h.move(Root, Retired)
	for command, retired := range commands {
		h.move(command, retired)
	}
	h.swapped = true
	if killed {
		for p, content := range partial {
			h.files[Root+"/"+p] = content
		}
		return nil, errors.New("signal: killed")
	}
	h.put(v)
	h.link()
	h.remove(Retired)
	return nil, nil
}

// download is the fake npm cache add.
func (h *Host) download(spec string) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.downloads = append(h.downloads, spec)
	if h.offline {
		return []byte("npm error code ENOTFOUND"), errors.New("exit status 1")
	}
	h.cache[strings.TrimPrefix(spec, "vecnet@")] = true
	return nil, nil
}

// Downloads returns the packages npm cache add was asked for.
func (h *Host) Downloads() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.downloads)
}

// exists reports whether p is a file or a directory with files.
func (h *Host) exists(p string) bool {
	for f := range h.files {
		if f == p || strings.HasPrefix(f, p+"/") {
			return true
		}
	}
	return false
}

func (h *Host) move(from, to string) {
	for f, content := range h.files {
		if f == from || strings.HasPrefix(f, from+"/") {
			delete(h.files, f)
			h.files[to+strings.TrimPrefix(f, from)] = content
		}
	}
}

func (h *Host) remove(p string) {
	for f := range h.files {
		if f == p || strings.HasPrefix(f, p+"/") {
			delete(h.files, f)
		}
	}
}

// Installs returns the recorded install argv lists.
func (h *Host) Installs() [][]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([][]string(nil), h.installs...)
}

// Install returns the Install Detect finds on this host.
func Install() *selfupdate.Install {
	return &selfupdate.Install{Prefix: Prefix, Root: Root, Exe: Exe, NPM: NPM}
}

func (h *Host) read(p string) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s, ok := h.files[p]; ok {
		return []byte(s), nil
	}
	return nil, os.ErrNotExist
}

// executable is what Linux reports for a running program: once npm has moved
// its directory, the path there, which is gone as soon as npm deletes it.
func (h *Host) executable() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.swapped {
		return Retired + strings.TrimPrefix(Exe, Root)
	}
	return Exe
}

// Write puts a file on the host.
func (h *Host) Write(p, content string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.files[p] = content
}

// System is the host as a selfupdate.System. Its Run answers only
// `npm prefix -g`, `npm cache add` and the installed binary's --version.
func (h *Host) System() selfupdate.System {
	return selfupdate.System{
		GOOS: "linux", GOARCH: "amd64",
		Executable: func() (string, error) { return h.executable(), nil },
		EvalSymlinks: func(p string) (string, error) {
			if strings.HasPrefix(p, Retired+"/") {
				return "", os.ErrNotExist
			}
			return path.Clean(p), nil
		},
		Getenv: func(string) string { return "" },
		Stat: func(p string) (fs.FileInfo, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			if !h.exists(p) {
				return nil, os.ErrNotExist
			}
			_, file := h.files[p]
			return info{path.Base(p), !file}, nil
		},
		ReadFile: h.read,
		Open: func(p string) (io.ReadCloser, error) {
			b, err := h.read(p)
			return io.NopCloser(bytes.NewReader(b)), err
		},
		ReadHead: func(p string, n int) ([]byte, error) {
			b, err := h.read(p)
			if len(b) > n {
				b = b[:n]
			}
			return b, err
		},
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
		Writable: func(string) bool { return true },
		Run: func(_ context.Context, name string, args, _ []string) ([]byte, error) {
			argv := append([]string{name}, args...)
			if i := slices.Index(argv, NPM); i > 0 {
				argv = argv[i:] // npm started by a shell
			}
			switch {
			case argv[0] == NPM && strings.Join(argv[1:], " ") == "prefix -g":
				return []byte(Prefix + "\n"), nil
			case argv[0] == NPM && len(argv) > 3 && argv[1] == "cache" && argv[2] == "add":
				return h.download(argv[len(argv)-1])
			case name == Exe && strings.Join(args, " ") == "--version":
				raw, err := h.read(Root + "/package.json")
				if err != nil {
					return nil, err
				}
				var p struct{ Version string }
				_ = json.Unmarshal(raw, &p)
				h.mu.Lock()
				defer h.mu.Unlock()
				if h.broken[p.Version] {
					return nil, errors.New("exit status 127")
				}
				return []byte("vecnet-hub " + p.Version + "\n"), nil
			}
			return nil, errors.New("selfupdatetest: unexpected command " + name)
		},
		LockDir: func(p string) (func(), bool, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.locked[p] {
				return nil, true, nil
			}
			h.locked[p] = true
			return func() {
				h.mu.Lock()
				defer h.mu.Unlock()
				delete(h.locked, p)
			}, false, nil
		},
		ReadDir: func(p string) ([]string, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			var names []string
			for f := range h.files {
				if rest, ok := strings.CutPrefix(f, p+"/"); ok && rest != "" {
					name, _, _ := strings.Cut(rest, "/")
					names = append(names, name)
				}
			}
			if len(names) == 0 && !h.exists(p) {
				return nil, os.ErrNotExist
			}
			slices.Sort(names)
			return slices.Compact(names), nil
		},
		Rename: func(from, to string) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			if !h.exists(from) {
				return os.ErrNotExist
			}
			if h.exists(to) {
				return os.ErrExist
			}
			h.move(from, to)
			return nil
		},
		RemoveAll: func(p string) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.remove(p)
			return nil
		},
	}
}

type info struct {
	name string
	dir  bool
}

func (i info) Name() string { return i.name }
func (i info) Size() int64  { return 0 }
func (i info) Mode() fs.FileMode {
	if i.dir {
		return fs.ModeDir | 0o755
	}
	return 0o755
}
func (i info) ModTime() time.Time { return time.Time{} }
func (i info) IsDir() bool        { return i.dir }
func (i info) Sys() any           { return nil }
