//go:build linux

package cli

// What the runtime snapshot and `claude deliver` say when something that
// decides a binding could not be read: neither admitted nor withdrawn.

import (
	"encoding/json"
	"errors"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/XertroV/vecnet/internal/hubid"
)

// claudeUnreadFixture is one admitted binding owned by this test process.
type claudeUnreadFixture struct {
	t                         *testing.T
	env                       map[string]string
	dir, config, pins         string
	sessions, session, socket string
	key, generation           string
	sink                      *deliverSink
}

func newClaudeUnreadFixture(t *testing.T) *claudeUnreadFixture {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	f := &claudeUnreadFixture{t: t}
	f.env, f.dir, f.socket, f.key, f.generation, f.sink = deliverBindingFixtureSink(t)
	f.config = filepath.Join(f.dir, "bind", "vecnet.toml")
	f.pins = filepath.Join(f.dir, "bind", "state", "pins.json")
	f.sessions = filepath.Join(f.dir, "claude-config", "sessions")
	f.session = filepath.Join(f.sessions, strconv.Itoa(os.Getpid())+".json")
	return f
}

func (f *claudeUnreadFixture) chmod(path string, mode os.FileMode) {
	f.t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = os.Chmod(path, st.Mode().Perm()) })
}

// cut leaves the first n bytes of a file, as a save that has only begun.
func (f *claudeUnreadFixture) cut(path string, n int64) {
	f.t.Helper()
	if err := os.Truncate(path, n); err != nil {
		f.t.Fatal(err)
	}
}

// move gives a file another name and returns that.
func (f *claudeUnreadFixture) move(path string) string {
	f.t.Helper()
	if err := os.Rename(path, path+".away"); err != nil {
		f.t.Fatal(err)
	}
	return path + ".away"
}

func (f *claudeUnreadFixture) saveConfig(edit func(*Profile)) {
	f.t.Helper()
	cfg := deliverBindConfig()
	p := cfg.Profiles["p"]
	edit(&p)
	cfg.Profiles["p"] = p
	if err := saveConfig(f.config, cfg); err != nil {
		f.t.Fatal(err)
	}
}

// pinOnFirstUse moves the pin from the config to the saved hub keys.
func (f *claudeUnreadFixture) pinOnFirstUse() {
	f.t.Helper()
	f.saveConfig(func(p *Profile) { p.HubPubkey = "" })
	hub, err := hubid.NormalizeURL("https://hub.example.com")
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(f.pins), 0o700); err != nil {
		f.t.Fatal(err)
	}
	if err := writePins(f.pins, map[string]pinRecord{"p": {Hub: hub, Pubkey: claudeTestHubPin, How: "tofu"}}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *claudeUnreadFixture) rewrite(mutate func(*claudeBindingsFile)) {
	f.t.Helper()
	deliverRewriteBindings(f.t, f.dir, mutate)
}

type claudeUnreadRow struct {
	Key       string         `json:"binding_key"`
	State     string         `json:"state"`
	Reason    string         `json:"reason"`
	Admission map[string]any `json:"admission"`
}

func (r claudeUnreadRow) admitted() bool {
	return r.State == "registered" && r.Admission["live"] == true && r.Admission["policy"] == true &&
		r.Admission["canary"] == true && r.Admission["witness"] == true
}

func (f *claudeUnreadFixture) snapshot() []claudeUnreadRow {
	f.t.Helper()
	code, out, errs := claudeStatusRun(f.t, f.env, "claude", "runtime-snapshot")
	if code != 0 {
		f.t.Fatalf("runtime-snapshot exit %d: %s", code, errs)
	}
	var snap struct {
		Bindings []claudeUnreadRow `json:"bindings"`
	}
	if err := json.Unmarshal([]byte(out), &snap); err != nil {
		f.t.Fatalf("runtime-snapshot output: %q (%v)", out, err)
	}
	return snap.Bindings
}

func (f *claudeUnreadFixture) row() claudeUnreadRow {
	f.t.Helper()
	rows := f.snapshot()
	if len(rows) != 1 {
		f.t.Fatalf("snapshot rows = %+v, want one", rows)
	}
	return rows[0]
}

// claudeUnreadFaults are the faults that tell nothing about the binding, and
// the word the snapshot has for each.
var claudeUnreadFaults = map[string]struct {
	want  string
	fault func(*claudeUnreadFixture)
}{
	"config not readable":          {"config", func(f *claudeUnreadFixture) { f.chmod(f.config, 0) }},
	"config directory closed":      {"config", func(f *claudeUnreadFixture) { f.chmod(filepath.Dir(f.config), 0) }},
	"config half saved":            {"config", func(f *claudeUnreadFixture) { f.cut(f.config, 14) }},
	"config emptied for a save":    {"config", func(f *claudeUnreadFixture) { f.cut(f.config, 0) }},
	"pins not readable":            {"pins", func(f *claudeUnreadFixture) { f.pinOnFirstUse(); f.chmod(f.pins, 0) }},
	"pins half saved":              {"pins", func(f *claudeUnreadFixture) { f.pinOnFirstUse(); f.cut(f.pins, 20) }},
	"session row not readable":     {"session", func(f *claudeUnreadFixture) { f.chmod(f.session, 0) }},
	"session row half saved":       {"session", func(f *claudeUnreadFixture) { f.cut(f.session, 9) }},
	"session directory closed":     {"session", func(f *claudeUnreadFixture) { f.chmod(f.sessions, 0) }},
	"claude config root not known": {"config_root", func(f *claudeUnreadFixture) { f.closeConfigRoot() }},
}

// closeConfigRoot puts the config root behind a directory that cannot be searched.
func (f *claudeUnreadFixture) closeConfigRoot() {
	f.t.Helper()
	shut := filepath.Join(f.dir, "shut")
	if err := os.Mkdir(shut, 0o700); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(f.dir, "claude-config"), filepath.Join(shut, "claude-config")); err != nil {
		f.t.Fatal(err)
	}
	f.rewrite(func(d *claudeBindingsFile) { d.Bindings[0].ConfigRoot = filepath.Join(shut, "claude-config") })
	f.chmod(shut, 0)
}

// TestClaudeSnapshotSaysWhatCouldNotBeRead: a binding is withdrawn only by what
// was read. Any other fault is named, and the command still reports the row.
func TestClaudeSnapshotSaysWhatCouldNotBeRead(t *testing.T) {
	for name, c := range claudeUnreadFaults {
		t.Run(name, func(t *testing.T) {
			f := newClaudeUnreadFixture(t)
			if r := f.row(); !r.admitted() || r.Admission["unread"] != nil {
				t.Fatalf("before the fault: %+v", r)
			}
			c.fault(f)
			r := f.row()
			if r.admitted() {
				t.Fatalf("admitted without its evidence: %+v", r)
			}
			if r.Admission["unread"] != c.want {
				t.Fatalf("unread = %v, want %q: %+v", r.Admission["unread"], c.want, r)
			}
			if strings.Contains(r.Reason, f.dir) || len(r.Reason) > 256 {
				t.Fatalf("the reason names a path or is too long: %q", r.Reason)
			}
		})
	}
}

// TestClaudeSnapshotRefusalWinsOverUnread: what was read and says no withdraws
// the binding, also while its config cannot be read.
func TestClaudeSnapshotRefusalWinsOverUnread(t *testing.T) {
	first := func(edit func(*claudeBinding)) func(*claudeUnreadFixture) {
		return func(f *claudeUnreadFixture) { f.rewrite(func(d *claudeBindingsFile) { edit(&d.Bindings[0]) }) }
	}
	for name, no := range map[string]func(*claudeUnreadFixture){
		"opted out": func(f *claudeUnreadFixture) {
			f.rewrite(func(d *claudeBindingsFile) { d.OptOuts = append(d.OptOuts, d.Bindings[0].claudeScope) })
		},
		"disabled for all": func(f *claudeUnreadFixture) {
			claudeSeedLocalState(f.t, f.env, claudeSettingsName, []byte(`{"version":1,"disabled":true}`))
		},
		"canary withdrawn": func(f *claudeUnreadFixture) {
			f.rewrite(func(d *claudeBindingsFile) { d.Canary = []claudeScope{} })
		},
		"process gone":       first(func(b *claudeBinding) { b.PID = 1 << 30 }),
		"another start time": first(func(b *claudeBinding) { b.ProcessStart = "1" + b.ProcessStart }),
		"another boot":       first(func(b *claudeBinding) { b.BootID = claudeTestOtherBoot }),
		"another session": func(f *claudeUnreadFixture) {
			if err := os.WriteFile(f.session, []byte(`{"sessionId":"0b7c2a7e-0000-4000-8000-000000000001"}`), 0o600); err != nil {
				f.t.Fatal(err)
			}
		},
		"no session row": func(f *claudeUnreadFixture) { f.move(f.session) },
		"session row is a symlink": func(f *claudeUnreadFixture) {
			if err := os.Symlink(f.move(f.session), f.session); err != nil {
				f.t.Fatal(err)
			}
		},
		"session row too large": func(f *claudeUnreadFixture) {
			if err := os.WriteFile(f.session, []byte(strings.Repeat(" ", 64<<10+1)), 0o600); err != nil {
				f.t.Fatal(err)
			}
		},
		"sessions is a file": func(f *claudeUnreadFixture) {
			f.move(f.sessions)
			if err := os.WriteFile(f.sessions, nil, 0o600); err != nil {
				f.t.Fatal(err)
			}
		},
		"no socket": func(f *claudeUnreadFixture) { f.socket = f.move(f.socket) },
		"no socket, claude config root not known": func(f *claudeUnreadFixture) {
			f.socket = f.move(f.socket)
			f.closeConfigRoot()
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newClaudeUnreadFixture(t)
			no(f)
			f.chmod(f.config, 0)
			if r := f.row(); r.admitted() || r.Admission["unread"] != nil {
				t.Fatalf("a refusal that was read is not reported as one: %+v", r)
			}
		})
	}
}

// TestClaudeSnapshotStillWithdrawsWhatWasRead: the files say no themselves.
func TestClaudeSnapshotStillWithdrawsWhatWasRead(t *testing.T) {
	for name, no := range map[string]func(*claudeUnreadFixture){
		"config gone": func(f *claudeUnreadFixture) {
			if err := os.Remove(f.config); err != nil {
				f.t.Fatal(err)
			}
		},
		"config directory gone": func(f *claudeUnreadFixture) {
			if err := os.RemoveAll(filepath.Dir(f.config)); err != nil {
				f.t.Fatal(err)
			}
		},
		"config is a link to nothing": func(f *claudeUnreadFixture) {
			away := f.move(f.config)
			if err := os.Symlink(away+".gone", f.config); err != nil {
				f.t.Fatal(err)
			}
		},
		"config directory is a file": func(f *claudeUnreadFixture) {
			dir := filepath.Dir(f.config)
			f.move(dir)
			if err := os.WriteFile(dir, nil, 0o600); err != nil {
				f.t.Fatal(err)
			}
		},
		"profile gone": func(f *claudeUnreadFixture) {
			if err := saveConfig(f.config, Config{Profiles: map[string]Profile{"r": {Hub: "https://hub.example.com", Secret: "x"}}}); err != nil {
				f.t.Fatal(err)
			}
		},
		"hub moved":      func(f *claudeUnreadFixture) { f.saveConfig(func(p *Profile) { p.Hub = "https://other.example.com" }) },
		"pin changed":    func(f *claudeUnreadFixture) { f.saveConfig(func(p *Profile) { p.HubPubkey = claudeTestHubPinOther }) },
		"caller changed": func(f *claudeUnreadFixture) { f.saveConfig(func(p *Profile) { p.PeerID = claudeTestPeerB }) },
		"pins gone": func(f *claudeUnreadFixture) {
			f.pinOnFirstUse()
			if err := os.Remove(f.pins); err != nil {
				f.t.Fatal(err)
			}
		},
		// The config names the pin itself, so the saved keys decide nothing.
		"pin changed, saved keys not readable": func(f *claudeUnreadFixture) {
			f.pinOnFirstUse()
			f.saveConfig(func(p *Profile) { p.HubPubkey = claudeTestHubPinOther })
			f.chmod(f.pins, 0)
		},
		"caller changed, saved keys not readable": func(f *claudeUnreadFixture) {
			f.pinOnFirstUse()
			f.saveConfig(func(p *Profile) { p.HubPubkey, p.PeerID = "", claudeTestPeerB })
			f.chmod(f.pins, 0)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newClaudeUnreadFixture(t)
			no(f)
			if r := f.row(); r.admitted() || r.Admission["witness"] != false || r.Admission["unread"] != nil {
				t.Fatalf("a withdrawn scope is not reported as one: %+v", r)
			}
		})
	}
}

// TestClaudeSnapshotUnreadStaysWithItsBinding: one unreadable config leaves the
// other rows as they are.
func TestClaudeSnapshotUnreadStaysWithItsBinding(t *testing.T) {
	f := newClaudeUnreadFixture(t)
	other := filepath.Join(f.dir, "bind", "other.toml")
	cfg := deliverBindConfig()
	p := cfg.Profiles["p"]
	p.PeerID = claudeTestPeerB
	if err := saveConfig(other, Config{Profiles: map[string]Profile{"p": p}}); err != nil {
		t.Fatal(err)
	}
	other, err := canonicalLocalSetupPath(other)
	if err != nil {
		t.Fatal(err)
	}
	f.rewrite(func(d *claudeBindingsFile) {
		b := d.Bindings[0]
		b.ConfigPath, b.Caller, b.Recipient = other, claudeTestPeerB, claudeTestPeerB
		b.PID, b.SessionID, b.Generation, b.UpdatedAt = 1<<30, "S2", strings.Repeat("e", 32), time.Now().UTC()
		d.Bindings = append(d.Bindings, b)
	})
	f.chmod(other, 0)
	rows := f.snapshot()
	if len(rows) != 2 || !rows[0].admitted() || rows[0].Key != f.key {
		t.Fatalf("the readable binding is not admitted: %+v", rows)
	}
	// It has no canary record and its process is gone, so it is a plain no.
	if rows[1].admitted() || rows[1].Admission["unread"] != nil {
		t.Fatalf("the other binding: %+v", rows[1])
	}
	f.chmod(other, 0o600)
	f.chmod(f.config, 0)
	if rows = f.snapshot(); len(rows) != 2 || rows[0].Admission["unread"] != "config" || rows[1].Admission["witness"] != true {
		t.Fatalf("with the first config unreadable: %+v", rows)
	}
}

// withoutDescriptors runs check while this process can open no file.
func withoutDescriptors(t *testing.T, check func() error) error {
	t.Helper()
	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &unix.Rlimit{Cur: 0, Max: limit.Max}); err != nil {
		t.Fatal(err)
	}
	err := check()
	if e := unix.Setrlimit(unix.RLIMIT_NOFILE, &limit); e != nil {
		t.Fatal(e)
	}
	return err
}

// TestClaudeRootUnreadIsNotDead: a shortage of descriptors hides the boot id and
// the process entry of a root that lives. A root that is gone stays refused.
func TestClaudeRootUnreadIsNotDead(t *testing.T) {
	root := claudeRoot{ProcessStart: procStart(os.Getpid()), BootID: claudeBootID(), PID: os.Getpid(), UID: os.Geteuid()}
	if err := claudeRootLive(root); err != nil {
		t.Fatal(err)
	}
	gone := root
	gone.PID = 1 << 30
	for name, c := range map[string]struct {
		check func() error
		want  string
	}{
		"boot id": {func() error { return claudeRootLive(root) }, "boot_id"},
		"process": {func() error { return claudeProcessIs(root.PID, root.ProcessStart) }, "process"},
		"gone":    {func() error { return claudeRootLive(gone) }, ""},
	} {
		if err := withoutDescriptors(t, c.check); err == nil || claudeUnreadWhat(err) != c.want {
			t.Errorf("%s: %v is unread %q, want %q", name, err, claudeUnreadWhat(err), c.want)
		}
	}
	// What was read and refuses wins over a process that could not be read.
	f := newClaudeUnreadFixture(t)
	full := root
	full.SessionID, full.ConfigRoot, full.SocketPath = deliverTestSession, filepath.Dir(f.sessions), f.socket
	check := func() error { return validateClaudeRoot(full) }
	if err := withoutDescriptors(t, check); err == nil || claudeUnreadWhat(err) != "boot_id" {
		t.Errorf("socket in place: %v is unread %q, want boot_id", err, claudeUnreadWhat(err))
	}
	f.move(f.socket)
	if err := withoutDescriptors(t, check); err == nil || claudeUnreadWhat(err) != "" {
		t.Errorf("no socket: %v is unread %q, want a refusal", err, claudeUnreadWhat(err))
	}
	// Setup tries again later. It does not call the platform unsupported.
	err := withoutDescriptors(t, func() error { _, err := claudeBootEvidence(); return err })
	if got := claudeSetupResultFor(err); got.State != claudeEnrollmentPending || got.Reason != "cannot read this host's boot id" {
		t.Errorf("setup without a boot id: %+v", got)
	}
}

// TestClaudeStatusSaysWhatItCouldNotRead: status names a failed read as one, not
// as a missing pin or a dead root.
func TestClaudeStatusSaysWhatItCouldNotRead(t *testing.T) {
	f := newClaudeUnreadFixture(t)
	f.env["VECNET_CONFIG"] = f.config
	f.pinOnFirstUse()
	f.chmod(f.pins, 0)
	if r := claudeStatusJSON(t, f.env, "--net", "p", "claude", "status", "--json"); r.Owner != "none" || !strings.Contains(r.Reason, "cannot read the saved hub keys") || !strings.Contains(r.Reason, "not shown") {
		t.Fatalf("with unreadable saved keys: %+v", r)
	}
	f.chmod(f.pins, 0o600)
	host := holdClaudeStatusHost(t, f.dir)
	host.writeLive([]claudeStatusBinding{{BindingKey: f.key, Generation: f.generation, State: "registered"}})
	f.chmod(host.sidecarPath(), 0)
	if r := claudeStatusJSON(t, f.env, "--net", "p", "claude", "status", "--json"); r.Owner != "none" || r.Reason != "cannot read the claude host status: permission denied" {
		t.Fatalf("with an unreadable host status: %+v", r)
	}
	f.chmod(host.sidecarPath(), 0o600)
	f.chmod(host.lock, 0)
	if r := claudeStatusJSON(t, f.env, "--net", "p", "claude", "status", "--json"); r.Owner != "none" || r.Reason != "cannot check the delivery host lease" {
		t.Fatalf("with an unreadable lease: %+v", r)
	}
	f.chmod(host.lock, 0o600)
	f.chmod(f.session, 0)
	row := f.row()
	host.writeLive([]claudeStatusBinding{{BindingKey: f.key, Generation: f.generation, State: row.State, Reason: row.Reason}})
	r := claudeStatusJSON(t, f.env, "--net", "p", "claude", "status", "--json")
	if r.Owner != "none" || strings.Contains(r.Reason, "not live") || !strings.Contains(r.Reason, "cannot read the claude session registry row") {
		t.Fatalf("with an unreadable session row: %+v", r)
	}
}

// deliver runs one attempt and returns its exit code, its stderr and the bytes
// that each connection brought.
func (f *claudeUnreadFixture) deliver() (int, string, [][]byte) {
	f.t.Helper()
	code, _, errs := claudeDeliverRun(f.t, f.env, deliverBindingArgs(f.key, f.generation)...)
	return code, errs, deliverSinkBarrier(f.t, f.sink, f.socket)
}

// TestClaudeDeliverSaysWhatItCouldNotRead: the attempt is refused before any
// write as always, and the first words tell the host that nobody said no.
func TestClaudeDeliverSaysWhatItCouldNotRead(t *testing.T) {
	faults := maps.Clone(claudeUnreadFaults)
	registry := func(f *claudeUnreadFixture) string { return claudeStatePath(f.dir, claudeBindingsName) }
	faults["registry not readable"] = struct {
		want  string
		fault func(*claudeUnreadFixture)
	}{"registry", func(f *claudeUnreadFixture) { f.chmod(registry(f), 0) }}
	faults["settings not readable"] = struct {
		want  string
		fault func(*claudeUnreadFixture)
	}{"settings", func(f *claudeUnreadFixture) {
		claudeSeedLocalState(f.t, f.env, claudeSettingsName, []byte(`{"version":1,"disabled":false}`))
		f.chmod(claudeStatePath(f.dir, claudeSettingsName), 0)
	}}
	faults["registry not private"] = struct {
		want  string
		fault func(*claudeUnreadFixture)
	}{"registry", func(f *claudeUnreadFixture) { f.chmod(registry(f), 0o644) }}
	faults["lock not private"] = struct {
		want  string
		fault func(*claudeUnreadFixture)
	}{"lock", func(f *claudeUnreadFixture) {
		unlock, err := deliverHoldLock(f.t, f.env, time.Second)
		if err != nil {
			f.t.Fatal(err)
		}
		unlock()
		f.chmod(claudeStatePath(f.dir, claudeLockName+".lock"), 0o644)
	}}
	faults["lock held"] = struct {
		want  string
		fault func(*claudeUnreadFixture)
	}{"lock", func(f *claudeUnreadFixture) {
		unlock, err := deliverHoldLock(f.t, f.env, time.Second)
		if err != nil {
			f.t.Fatal(err)
		}
		f.t.Cleanup(unlock)
	}}
	for name, c := range faults {
		t.Run(name, func(t *testing.T) {
			f := newClaudeUnreadFixture(t)
			c.fault(f)
			code, errs, got := f.deliver()
			if code != 5 || !strings.HasPrefix(errs, "vecnet: claude deliver: not checked ("+c.want+"): ") {
				t.Fatalf("exit %d %q, want 5, not checked (%s)", code, errs, c.want)
			}
			if strings.Contains(errs, f.dir) { // An older host logs it.
				t.Fatalf("it names a path: %q", errs)
			}
			if len(got) != 0 {
				t.Fatalf("it connected: %q", got)
			}
		})
	}
	for name, no := range map[string]func(*claudeUnreadFixture){
		"config gone": func(f *claudeUnreadFixture) {
			if err := os.Remove(f.config); err != nil {
				f.t.Fatal(err)
			}
		},
		"opted out, config not readable": func(f *claudeUnreadFixture) {
			f.rewrite(func(d *claudeBindingsFile) { d.OptOuts = append(d.OptOuts, d.Bindings[0].claudeScope) })
			f.chmod(f.config, 0)
		},
		"another start time, config not readable": func(f *claudeUnreadFixture) {
			f.rewrite(func(d *claudeBindingsFile) { d.Bindings[0].ProcessStart = "1" + d.Bindings[0].ProcessStart })
			f.chmod(f.config, 0)
		},
		"no socket, config not readable":      func(f *claudeUnreadFixture) { f.socket = f.move(f.socket); f.chmod(f.config, 0) },
		"no session row, config not readable": func(f *claudeUnreadFixture) { f.move(f.session); f.chmod(f.config, 0) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newClaudeUnreadFixture(t)
			no(f)
			if code, errs, got := f.deliver(); code != 5 || strings.Contains(errs, "not checked") || len(got) != 0 {
				t.Fatalf("exit %d %q %q, want a plain refusal", code, errs, got)
			}
		})
	}
}

// TestClaudeDeliverUnreadBeforeTheWrite: the same on the open connection. Not a
// byte leaves, and the next attempt delivers. A refusal wins there too.
func TestClaudeDeliverUnreadBeforeTheWrite(t *testing.T) {
	f := newClaudeUnreadFixture(t)
	old := claudeDeliverNow
	t.Cleanup(func() { claudeDeliverNow = old })
	deliverAfter := func(fault func()) (int, string, [][]byte) {
		claudeDeliverNow = func() time.Time { // Resolved, not yet connected.
			claudeDeliverNow = old
			fault()
			return time.Now()
		}
		return f.deliver()
	}
	code, errs, got := deliverAfter(func() { f.chmod(f.config, 0) })
	if code != 5 || !strings.Contains(errs, "not checked (config): ") || len(got) != 1 || len(got[0]) != 0 {
		t.Fatalf("exit %d %q %q, want 5, not checked and an empty connection", code, errs, got)
	}
	f.chmod(f.config, 0o600)
	if code, errs, got = f.deliver(); code != 0 || len(got) != 1 || string(got[0]) != deliverWantFrame {
		t.Fatalf("afterwards: exit %d %q %q", code, errs, got)
	}
	code, errs, got = deliverAfter(func() { f.move(f.session); f.chmod(f.config, 0) })
	if code != 5 || strings.Contains(errs, "not checked") || len(got) != 1 || len(got[0]) != 0 {
		t.Fatalf("without a session row: exit %d %q %q, want a plain refusal", code, errs, got)
	}
}

// TestClaudeDeliverConnectionNotChecked: what the attempt itself cannot open or
// look up says nothing about the owner of the socket, and is told without a path.
func TestClaudeDeliverConnectionNotChecked(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can look into every directory")
	}
	_, dir := claudeDeliverFixture(t)
	newDeliverSink(t, dir, "short.sock")
	in := deliverAttemptInput(filepath.Join(dir, "short.sock"))
	conn, err := net.Dial("unix", in.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	shut := in
	shut.socket = filepath.Join(dir, "shut", "short.sock")
	if err := os.Mkdir(filepath.Dir(shut.socket), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Dir(shut.socket), 0o700) })
	attempt := func(in claudeDeliverInput) error {
		return (&app{}).claudeDeliverAttempt(t.Context(), in, []byte("x"), func() error { return nil })
	}
	for name, c := range map[string]struct {
		check func() error
		want  string
	}{
		"no descriptor to connect with":      {func() error { return withoutDescriptors(t, func() error { return attempt(in) }) }, "not checked (socket): cannot open a connection: too many open files"},
		"endpoint behind a closed directory": {func() error { return attempt(shut) }, "not checked (socket): cannot look up the messaging endpoint: permission denied"},
		"process entry of the peer": {func() error {
			return claudeDeliverRefusalOf(withoutDescriptors(t, func() error {
				return claudeDeliverVerifyPeer(conn.(*net.UnixConn), in.expectPID, in.expectUID, in.expectStart)
			}))
		}, "not checked (process): cannot read the start time of the connected process"},
	} {
		var de *claudeDeliverError
		if err := c.check(); !errors.As(err, &de) || de.code != 5 || de.msg != "claude deliver: "+c.want {
			t.Errorf("%s: %v, want exit 5, %q", name, err, c.want)
		}
	}
}

// TestClaudeSnapshotWaitsForNoFile: one snapshot answers for every binding. A
// session row that is a fifo is refused, not waited for.
func TestClaudeSnapshotWaitsForNoFile(t *testing.T) {
	f := newClaudeUnreadFixture(t)
	f.move(f.session)
	if err := unix.Mkfifo(f.session, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan claudeUnreadRow, 1)
	go func() { defer close(done); done <- f.row() }() // Closed also when row() ends the test.
	select {
	case r := <-done:
		if r.State != "blocked" || r.Admission["unread"] != nil {
			t.Fatalf("the binding is not refused: %+v", r)
		}
	case <-time.After(20 * time.Second):
		t.Error("the snapshot waits for the session row")
		if fd, err := unix.Open(f.session, unix.O_WRONLY|unix.O_NONBLOCK, 0); err == nil { // Lets it end.
			unix.Close(fd)
		}
		<-done
	}
}

// TestClaudeRootRefusedLeavesItsFilesAlone: what lies below a root that is
// refused already is not opened. It can be on a mount that hangs.
func TestClaudeRootRefusedLeavesItsFilesAlone(t *testing.T) {
	for name, c := range map[string]struct {
		prepare func(*claudeUnreadFixture)
		opened  bool
	}{
		"the process is gone": {func(f *claudeUnreadFixture) {
			f.rewrite(func(d *claudeBindingsFile) { d.Bindings[0].PID = 1 << 30 })
			f.move(f.session)
			f.session = filepath.Join(f.sessions, strconv.Itoa(1<<30)+".json")
			if err := os.WriteFile(f.session, nil, 0o600); err != nil {
				f.t.Fatal(err)
			}
		}, false},
		"the config root is open to others": {func(f *claudeUnreadFixture) { f.chmod(filepath.Dir(f.sessions), 0o777) }, false},
		"the config root is a symlink": {func(f *claudeUnreadFixture) {
			root := filepath.Dir(f.sessions)
			if err := os.Symlink(f.move(root), root); err != nil {
				f.t.Fatal(err)
			}
		}, false},
		"nothing is wrong": {func(*claudeUnreadFixture) {}, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newClaudeUnreadFixture(t)
			c.prepare(f)
			watch, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
			if err != nil {
				t.Skip("no inotify:", err)
			}
			defer unix.Close(watch)
			if _, err := unix.InotifyAddWatch(watch, f.session, unix.IN_OPEN); errors.Is(err, unix.ENOSPC) {
				t.Skip("no inotify watch left:", err)
			} else if err != nil {
				t.Fatal(err)
			}
			if r := f.row(); r.admitted() != c.opened || r.Admission["unread"] != nil {
				t.Fatalf("the binding: %+v", r)
			}
			n, err := unix.Read(watch, make([]byte, 4096))
			if opened := n > 0; opened != c.opened {
				t.Fatalf("the session row was opened: %v, want %v (%v)", opened, c.opened, err)
			}
		})
	}
}
