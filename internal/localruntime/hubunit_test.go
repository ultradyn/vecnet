//go:build linux

package localruntime_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localruntime"
)

// hubFixture is a home with npm and node in it, and a fake systemctl. It is
// directly under /tmp because t.TempDir() can be too deep for a socket path.
func hubFixture(t *testing.T) (localruntime.HubOptions, *host) {
	t.Helper()
	dir, e := os.MkdirTemp("/tmp", "vn-hubunit-")
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		if e := os.RemoveAll(dir); e != nil {
			t.Errorf("remove test home: %v", e)
		}
	})
	home := filepath.Join(dir, "a b%c")
	for _, p := range []string{"npm/npm", "node/node"} {
		p = filepath.Join(home, p)
		write(t, p, "")
		if e := os.Chmod(p, 0700); e != nil {
			t.Fatal(e)
		}
	}
	h := &host{}
	return localruntime.HubOptions{
		Home:    home,
		Hub:     "/opt/node/lib/node_modules/vecnet/native/linux-x64/vecnet-hub",
		Version: "0.3.0",
		Path:    "/nonexistent:" + home + "/node:" + home + "/npm",
		Getenv:  func(string) string { return "" },
		Run:     h.run,
	}, h
}

func hubPaths(t *testing.T, o localruntime.HubOptions) localapi.Paths {
	t.Helper()
	p, e := localapi.PathsFor(o.Home)
	if e != nil {
		t.Fatal(e)
	}
	return p
}

// recordHub writes install.json, as enable does around EnsureHub.
func recordHub(t *testing.T, o localruntime.HubOptions, version, unit string, pending ...string) {
	t.Helper()
	list := ""
	if len(pending) > 0 {
		list = `"` + strings.Join(pending, `", "`) + `"`
	}
	write(t, hubPaths(t, o).Install, fmt.Sprintf(`{"schema": 1, "version": %q, "hub": "/old/vecnet-hub", "unit_sha256": %q, "pending_unit_sha256": [%s], "disabled": false, "claude": [], "agy": null}`, version, unit, list))
}

func ensureHub(t *testing.T, o localruntime.HubOptions) localruntime.HubResult {
	t.Helper()
	r, e := localruntime.EnsureHub(context.Background(), o)
	if e != nil {
		t.Fatal(e)
	}
	return r
}

// installHub installs and records the unit, and forgets the calls that took.
func installHub(t *testing.T, o localruntime.HubOptions, h *host) localruntime.HubResult {
	t.Helper()
	r := ensureHub(t, o)
	recordHub(t, o, o.Version, r.UnitSHA256)
	h.calls = nil
	return r
}

// changes returns the systemctl calls that change something.
func changes(h *host) []string {
	var out []string
	for _, c := range h.calls {
		if !strings.Contains(c, " show ") {
			out = append(out, strings.TrimPrefix(c, "systemctl --user "))
		}
	}
	return out
}

func wantChanges(t *testing.T, h *host, want ...string) {
	t.Helper()
	if got := changes(h); !slices.Equal(got, want) {
		t.Errorf("systemctl calls %q, want %q", got, want)
	}
}

// files describes everything below dir. The inode shows a file that was
// written again with the same content.
func files(t *testing.T, dir string) string {
	t.Helper()
	var out strings.Builder
	e := filepath.WalkDir(dir, func(p string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		st, e := d.Info()
		if e != nil {
			return e
		}
		fmt.Fprintln(&out, p, st.Mode(), st.Sys().(*syscall.Stat_t).Ino)
		if st.Mode().IsRegular() {
			out.Write(read(t, p))
		}
		return nil
	})
	if e != nil {
		t.Fatal(e)
	}
	return out.String()
}

func hash(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

func TestHubUnit(t *testing.T) {
	o, _ := hubFixture(t)
	o.Hub = "/opt/a b%c$d/vecnet-hub"
	r := ensureHub(t, o)
	home := strings.ReplaceAll(o.Home, "%", "%%")
	want := `# vecnet managed local hub v1
[Unit]
Description=vecnet local hub
[Service]
Type=simple
UMask=0077
Environment="HOME=` + home + `"
Environment="PATH=` + home + `/node:` + home + `/npm:/usr/local/bin:/usr/bin:/bin"
Environment="VECNET_LOCAL_MAINTENANCE=0"
ExecStart="/opt/a b%%c$d/vecnet-hub" --local
KillMode=mixed
Restart=on-failure
RestartSec=5
TimeoutStopSec=90
[Install]
WantedBy=default.target
`
	if r.Unit != hubPaths(t, o).Unit {
		t.Errorf("unit path %q", r.Unit)
	}
	got := read(t, r.Unit)
	if string(got) != want {
		t.Errorf("unit:\n%s\nwant:\n%s", got, want)
	}
	if r.UnitSHA256 != hash(got) {
		t.Errorf("hash %q is not the hash of the file", r.UnitSHA256)
	}
	st, e := os.Stat(r.Unit)
	if e != nil {
		t.Fatal(e)
	}
	if st.Mode().Perm() != 0644 {
		t.Errorf("unit mode %v", st.Mode())
	}
}

func TestHubUnitPath(t *testing.T) {
	const system = "/usr/local/bin:/usr/bin:/bin"
	o, h := hubFixture(t)
	dir := filepath.Dir(o.Home)
	for _, p := range []string{"both/npm", "both/node", "npm/npm", "node/node", "a:b/npm", "a:b/node"} {
		p = filepath.Join(dir, p)
		write(t, p, "")
		if e := os.Chmod(p, 0700); e != nil {
			t.Fatal(e)
		}
	}
	for link, target := range map[string]string{"shell1": "both", "shell2": "both", "colon": "a:b"} {
		if e := os.Symlink(filepath.Join(dir, target), filepath.Join(dir, link)); e != nil {
			t.Fatal(e)
		}
	}
	for _, c := range []struct{ path, want string }{
		{"DIR/both:/nonexistent", "DIR/both:"},
		{"DIR/npm:DIR/node", "DIR/npm:DIR/node:"},
		{"DIR/node:DIR/both", "DIR/node:DIR/both:"}, // the shell's node, not the one next to npm
		{"DIR/shell1", "DIR/both:"},                 // a link that only one shell has
		{"DIR/shell2", "DIR/both:"},
		{"DIR/shell1/", "DIR/both:"},
		{"DIR/colon", "DIR/colon:"}, // PATH cannot hold the target
		// The rest depends on what this machine has in the system directories.
		{"DIR/npm", "DIR/npm:"},
		{"/nonexistent", ""},
		{"", ""},
	} {
		o.Path = strings.ReplaceAll(c.path, "DIR", dir)
		r := ensureHub(t, o)
		_, path, _ := strings.Cut(string(read(t, r.Unit)), `"PATH=`)
		path, _, _ = strings.Cut(path, `"`)
		found, ok := strings.CutPrefix(path, strings.ReplaceAll(c.want, "DIR", dir))
		if !ok || !strings.HasSuffix(found, system) || strings.Contains(found, dir) {
			t.Errorf("PATH %q: the service has %q, want %q and the system directories", c.path, path, c.want)
		}
		recordHub(t, o, o.Version, r.UnitSHA256)
		h.calls = nil
		o.Path = path // a refresh has the PATH of the service
		if ensureHub(t, o).Changed {
			t.Errorf("PATH %q: a refresh changes the unit to\n%s", c.path, read(t, r.Unit))
		}
		wantChanges(t, h)
		recordHub(t, o, o.Version, hash(read(t, r.Unit)))
	}
}

func TestEnsureHubTwice(t *testing.T) {
	o, h := hubFixture(t)
	r := ensureHub(t, o)
	if !r.Changed {
		t.Error("the first run reports no change")
	}
	wantChanges(t, h, "daemon-reload", "enable -- vecnet-local.service", "restart -- vecnet-local.service")

	// enable saves the hash as pending before every run, also when nothing changes.
	for _, pending := range [][]string{nil, {r.UnitSHA256}} {
		recordHub(t, o, o.Version, r.UnitSHA256, pending...)
		before := files(t, o.Home)
		h.calls = nil
		again := ensureHub(t, o)
		if again.Changed || again.UnitSHA256 != r.UnitSHA256 || again.Unit != r.Unit {
			t.Errorf("second run: %+v, first %+v", again, r)
		}
		wantChanges(t, h)
		if files(t, o.Home) != before {
			t.Error("the second run wrote a file")
		}
	}

	h.active = false
	if !ensureHub(t, o).Changed {
		t.Error("starting a stopped hub reports no change")
	}
	wantChanges(t, h, "restart -- vecnet-local.service")
}

func TestEnsureHubNeverDowngrades(t *testing.T) {
	o, h := hubFixture(t)
	r := installHub(t, o, h)
	recordHub(t, o, "0.4.0", r.UnitSHA256)
	o.Hub = "/older/vecnet-hub"
	before := files(t, o.Home)
	for name, run := range map[string]func(context.Context, localruntime.HubOptions) (localruntime.HubResult, error){"ensure": localruntime.EnsureHub, "preview": localruntime.PreviewHub} {
		_, e := run(context.Background(), o)
		if e == nil || !strings.Contains(e.Error(), "npm install -g vecnet@0.4.0") || !strings.Contains(e.Error(), "0.3.0") {
			t.Errorf("%s: an older vecnet was not refused with exact version: %v", name, e)
		}
	}
	wantChanges(t, h)
	if files(t, o.Home) != before {
		t.Error("an older vecnet changed a file")
	}
}

func TestEnsureHubForeignUnit(t *testing.T) {
	for _, kind := range []string{"no first line", "symlink", "other hash"} {
		t.Run(kind, func(t *testing.T) {
			o, h := hubFixture(t)
			r := installHub(t, o, h)
			ours := string(read(t, r.Unit))
			switch kind {
			case "no first line":
				_, rest, _ := strings.Cut(ours, "\n")
				write(t, r.Unit, rest)
			case "symlink": // to a file with the recorded hash
				target := filepath.Join(o.Home, "unit")
				if e := os.Rename(r.Unit, target); e != nil {
					t.Fatal(e)
				}
				if e := os.Symlink(target, r.Unit); e != nil {
					t.Fatal(e)
				}
			case "other hash":
				write(t, r.Unit, ours+"# edited\n")
			}
			recordHub(t, o, o.Version, r.UnitSHA256, hash([]byte("pending")))
			before := files(t, o.Home)
			_, ensured := localruntime.EnsureHub(context.Background(), o)
			_, previewed := localruntime.PreviewHub(context.Background(), o)
			removed := localruntime.RemoveHub(context.Background(), o)
			for name, e := range map[string]error{"ensure": ensured, "preview": previewed, "remove": removed} {
				if e == nil || !strings.Contains(e.Error(), r.Unit) || !strings.Contains(e.Error(), "systemctl --user disable --now vecnet-local.service") {
					t.Errorf("%s: no refusal with the path and what to do: %v", name, e)
				}
			}
			wantChanges(t, h)
			if files(t, o.Home) != before {
				t.Error("a refused run changed a file")
			}
		})
	}
}

func TestEnsureHubAfterACrash(t *testing.T) {
	for _, recorded := range []string{"", hash([]byte("the unit before"))} {
		for _, moved := range []bool{false, true} {
			t.Run(fmt.Sprintf("recorded=%.4s moved=%v", recorded, moved), func(t *testing.T) {
				o, h := hubFixture(t)
				r := installHub(t, o, h) // the hub from before the crash still runs
				recordHub(t, o, o.Version, recorded, r.UnitSHA256)
				if moved {
					o.Hub = "/moved/vecnet-hub"
				}
				before := files(t, o.Home)
				again := ensureHub(t, o)
				if !again.Changed {
					t.Error("the repair reports no change")
				}
				wantChanges(t, h, "daemon-reload", "restart -- vecnet-local.service")
				if wrote := files(t, o.Home) != before; wrote != moved {
					t.Errorf("wrote the unit: %v, want %v", wrote, moved)
				}
				if got := read(t, r.Unit); hash(got) != again.UnitSHA256 || !strings.Contains(string(got), o.Hub) {
					t.Errorf("unit after the repair:\n%s", got)
				}
			})
		}
	}
}

// Each run is the hub it wants and the step that fails, if any, and it does
// what enable does around EnsureHub. "record" is a crash right after EnsureHub.
// Whatever failed before, the last run must accept the unit on disk and leave
// systemd running the one it wants.
func TestEnsureHubAfterFailedRuns(t *testing.T) {
	for _, runs := range [][]string{
		{"x", "y restart", "z"},
		{"x", "y restart", "z show", "y"},
		{"x", "y restart", "x daemon-reload", "x"},
		{"x", "y record", "x daemon-reload", "x"},
		{"x", "y daemon-reload", "z restart", "x"},
		{"x", "y restart", "z show", "remove"},
	} {
		t.Run(strings.Join(runs, ","), func(t *testing.T) {
			o, h := hubFixture(t)
			unit := hubPaths(t, o).Unit
			var fails, loaded, running string
			o.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
				switch args[1] {
				case fails:
					return nil, errors.New("failed")
				case "daemon-reload":
					b, _ := os.ReadFile(unit) // RemoveHub has deleted it
					loaded = string(b)
				case "restart":
					running = loaded
				}
				return h.run(ctx, name, args...)
			}
			var recorded string
			var pending []string
			for _, run := range runs {
				if run == "remove" {
					fails = ""
					if e := localruntime.RemoveHub(context.Background(), o); e != nil {
						t.Fatal(e)
					}
					return
				}
				o.Hub, fails, _ = strings.Cut("/"+run, " ")
				preview, e := localruntime.PreviewHub(context.Background(), o)
				if e != nil {
					t.Fatalf("%s: %v", run, e)
				}
				if !slices.Contains(pending, preview.UnitSHA256) {
					pending = append(pending, preview.UnitSHA256)
				}
				recordHub(t, o, o.Version, recorded, pending...)
				_, e = localruntime.EnsureHub(context.Background(), o)
				if fails == "record" && e == nil {
					continue
				}
				if fails != "" {
					if e == nil || !strings.Contains(e.Error(), "systemctl --user "+fails+" failed") {
						t.Fatalf("%s: %v", run, e)
					}
					continue
				}
				if e != nil {
					t.Fatalf("%s: %v", run, e)
				}
				recorded, pending = preview.UnitSHA256, nil
				recordHub(t, o, o.Version, recorded)
			}
			if disk := string(read(t, unit)); hash([]byte(disk)) != recorded || loaded != disk || running != disk {
				t.Errorf("on disk:\n%s\nloaded:\n%s\nrunning:\n%s", disk, loaded, running)
			}
		})
	}
}

func TestEnsureHubConfigHome(t *testing.T) {
	o, h := hubFixture(t)
	config := filepath.Join(o.Home, "other")
	o.Getenv = func(k string) string {
		if k == "XDG_CONFIG_HOME" {
			return config
		}
		return ""
	}
	before := files(t, o.Home)
	_, ensured := localruntime.EnsureHub(context.Background(), o)
	_, previewed := localruntime.PreviewHub(context.Background(), o)
	for name, e := range map[string]error{"ensure": ensured, "preview": previewed} {
		if e == nil || !strings.Contains(e.Error(), "XDG_CONFIG_HOME") {
			t.Errorf("%s: no refusal that names the variable: %v", name, e)
		}
	}
	wantChanges(t, h)
	if files(t, o.Home) != before {
		t.Error("a refused run changed a file")
	}
	config = o.Home + "/.config/"
	ensureHub(t, o)
}

func TestEnsureHubNoRestart(t *testing.T) {
	o, h := hubFixture(t)
	installHub(t, o, h)
	h.enabled = false // the user's choice, which a refresh keeps
	o.Hub = "/moved/vecnet-hub"
	o.NoRestart = true
	r := ensureHub(t, o)
	wantChanges(t, h, "daemon-reload")
	if !r.Changed || !strings.Contains(string(read(t, r.Unit)), o.Hub) {
		t.Errorf("the unit was not replaced: %+v", r)
	}
	recordHub(t, o, o.Version, r.UnitSHA256)
	h.calls = nil
	if ensureHub(t, o).Changed {
		t.Error("the second refresh reports a change")
	}
	wantChanges(t, h)
}

// The unit is written only when systemd answers, and a failure names the
// command and where to look.
func TestEnsureHubSystemctlFails(t *testing.T) {
	o, h := hubFixture(t)
	before := files(t, o.Home)
	o.Run = func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("no bus") }
	if _, e := localruntime.EnsureHub(context.Background(), o); e == nil || !strings.Contains(e.Error(), "systemctl --user show") {
		t.Errorf("without a user systemd: %v", e)
	}
	if files(t, o.Home) != before {
		t.Error("changed a file without a user systemd")
	}
	o.Run = h.run
	h.restartErr = true
	if _, e := localruntime.EnsureHub(context.Background(), o); e == nil || !strings.Contains(e.Error(), "systemctl --user restart") || !strings.Contains(e.Error(), "systemctl --user status vecnet-local.service") {
		t.Errorf("a failed restart: %v", e)
	}
}

func TestEnsureHubRefusesBadInput(t *testing.T) {
	for name, change := range map[string]func(*localruntime.HubOptions){
		"relative hub":        func(o *localruntime.HubOptions) { o.Hub = "vecnet-hub" },
		"line break in hub":   func(o *localruntime.HubOptions) { o.Hub += "\nExecStartPre=/x" },
		"quote in hub":        func(o *localruntime.HubOptions) { o.Hub = `/opt/a"b/vecnet-hub` },
		"apostrophe in hub":   func(o *localruntime.HubOptions) { o.Hub = "/opt/it's/vecnet-hub" },
		"backslash in hub":    func(o *localruntime.HubOptions) { o.Hub = `/opt/a\b/vecnet-hub` },
		"tab in hub":          func(o *localruntime.HubOptions) { o.Hub = "/opt/a\tb/vecnet-hub" },
		"DEL in hub":          func(o *localruntime.HubOptions) { o.Hub = "/opt/a\x7fb/vecnet-hub" },
		"hub not in UTF-8":    func(o *localruntime.HubOptions) { o.Hub = "/opt/a\xffb/vecnet-hub" },
		"line break in PATH":  func(o *localruntime.HubOptions) { o.Path += "\n" },
		"broken install.json": func(o *localruntime.HubOptions) { write(t, hubPaths(t, *o).Install, "{") },
		"home others can write to": func(o *localruntime.HubOptions) {
			if e := os.Chmod(o.Home, 0777); e != nil {
				t.Fatal(e)
			}
		},
		"symlinked .config": func(o *localruntime.HubOptions) {
			config := filepath.Join(o.Home, ".config")
			if e := os.Rename(config, config+"2"); e != nil {
				t.Fatal(e)
			}
			if e := os.Symlink(config+"2", config); e != nil {
				t.Fatal(e)
			}
		},
	} {
		o, h := hubFixture(t)
		installHub(t, o, h) // a hub that works, and has to stay
		change(&o)
		before := files(t, o.Home)
		_, e := localruntime.EnsureHub(context.Background(), o)
		if e == nil {
			t.Errorf("%s: accepted", name)
			continue
		}
		named := map[string]string{
			"apostrophe in hub":        o.Hub,
			"broken install.json":      hubPaths(t, o).Install,
			"home others can write to": o.Home,
			"symlinked .config":        filepath.Dir(hubPaths(t, o).Unit),
		}[name]
		if !strings.Contains(e.Error(), named) {
			t.Errorf("%s: the error does not name %s: %v", name, named, e)
		}
		wantChanges(t, h)
		if files(t, o.Home) != before {
			t.Errorf("%s: changed a file", name)
		}
	}
}

func TestPreviewHub(t *testing.T) {
	o, h := hubFixture(t)
	before := files(t, o.Home)
	preview, e := localruntime.PreviewHub(context.Background(), o)
	if e != nil {
		t.Fatal(e)
	}
	if len(h.calls) != 0 || files(t, o.Home) != before {
		t.Errorf("the preview changed a file or ran %q", h.calls)
	}
	if r := ensureHub(t, o); preview != r {
		t.Errorf("preview %+v, installed %+v", preview, r)
	}
	recordHub(t, o, o.Version, preview.UnitSHA256)
	if preview, e = localruntime.PreviewHub(context.Background(), o); e != nil || preview.Changed {
		t.Errorf("preview of an installed hub: %+v %v", preview, e)
	}
}

func TestRestartHub(t *testing.T) {
	o, h := hubFixture(t)
	if e := localruntime.RestartHub(context.Background(), o); e != nil {
		t.Fatal(e)
	}
	wantChanges(t, h, "restart -- vecnet-local.service")
}

func TestRemoveHub(t *testing.T) {
	o, h := hubFixture(t)
	r := installHub(t, o, h)
	if e := localruntime.RemoveHub(context.Background(), o); e != nil {
		t.Fatal(e)
	}
	wantChanges(t, h, "disable --now -- vecnet-local.service", "daemon-reload")
	if _, e := os.Lstat(r.Unit); !errors.Is(e, os.ErrNotExist) {
		t.Errorf("the unit is still there: %v", e)
	}
	h.calls = nil
	if e := localruntime.RemoveHub(context.Background(), o); e != nil {
		t.Fatal(e)
	}
	if len(h.calls) != 0 {
		t.Errorf("the second call ran %q", h.calls)
	}
}
