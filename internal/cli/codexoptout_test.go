package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestCodexUnbindPersistsOptOut(t *testing.T) {
	f := newBindFixture(t)
	f.bind("p", bindT1)
	f.ok("--net", "p", "unbind")
	raw, err := os.ReadFile(f.path + ".optout")
	if err != nil {
		t.Fatal("unbind must persist opt-out independently of authority:", err)
	}
	var data struct {
		Version  int                                    `json:"version"`
		Disabled []struct{ Config, Profile, As string } `json:"disabled"`
	}
	if err := json.Unmarshal(raw, &data); err != nil || data.Version != 1 || len(data.Disabled) != 1 || data.Disabled[0].Profile != "p" {
		t.Fatalf("opt-out = %s, %v", raw, err)
	}
	// The strict authority schema is deliberately unchanged.
	if _, err := readCodexAuthority(f.path); err != nil {
		t.Fatal("opt-out invalidated ownership authority:", err)
	}
	f.bind("p", bindT1)
	raw, err = os.ReadFile(f.path + ".optout")
	if err != nil || json.Unmarshal(raw, &data) != nil || len(data.Disabled) != 0 {
		t.Fatalf("explicit bind did not clear opt-out: %s, %v", raw, err)
	}
}

func TestCodexOptOutAddressedOnly(t *testing.T) {
	f := newBindFixture(t)
	f.ok("--net", "p", "unbind")
	f.ok("--net", "q", "unbind")
	f.bind("p", bindT1)
	file, err := readCodexOptOuts(f.path)
	if err != nil || file.disabled(f.env["VECNET_CONFIG"], "p", "") || !file.disabled(f.env["VECNET_CONFIG"], "q", "") || file.disabled(f.env["VECNET_CONFIG"]+"other", "q", "") || file.disabled(f.env["VECNET_CONFIG"], "q", "peer_other") {
		t.Fatalf("wrong opt-out scope: %+v, %v", file, err)
	}
}

func TestCodexOptOutFencesSavedEnrollment(t *testing.T) {
	for _, duringRuntime := range []bool{false, true} {
		t.Run(map[bool]string{false: "already-unbound", true: "unbind-during-runtime"}[duringRuntime], func(t *testing.T) {
			f := newBindFixture(t)
			f.now = time.Now().UTC()
			if err := cliFixtureChmod(f.env["HOME"], 0700); err != nil {
				t.Fatal(err)
			}
			t.Chdir(t.TempDir())
			f.env["CODEX_THREAD_ID"] = bindT1
			f.bind("p", bindT1)
			var calls atomic.Int32
			a := &app{ctx: t.Context(), stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}, getenv: func(k string) string { return f.env[k] }}
			r, err := a.prepareLocalEnrollment("p")
			if err != nil {
				t.Fatal(err)
			}
			commitEnrollmentFixture(t, a, r, "peer_A")
			a.localRuntime = func(context.Context) error {
				calls.Add(1)
				if duringRuntime {
					f.ok("--net", "p", "unbind")
				}
				return nil
			}
			if !duringRuntime {
				f.ok("--net", "p", "unbind")
			}
			got := a.reconcileLocalEnrollment(*r)
			if !strings.Contains(got.Reason, "disabled by unbind") {
				t.Fatalf("saved intent bypassed opt-out: %+v", got)
			}
			if !duringRuntime && calls.Load() != 0 {
				t.Fatal("disabled enrollment activated runtime")
			}
			if len(f.entries()) != 0 {
				t.Fatal("repair rebound opted-out profile")
			}
			if err := a.retryLocalEnrollments(); err != nil {
				t.Fatalf("disabled enrollment must stop retrying: %v", err)
			}
			if len(f.entries()) != 0 {
				t.Fatal("second retry rebound opted-out profile")
			}
			file, err := readCodexOptOuts(f.path)
			if err != nil || !file.disabled(f.env["VECNET_CONFIG"], "p", "") {
				t.Fatalf("retry cleared opt-out: %+v %v", file, err)
			}
		})
	}
}

func TestCodexOptOutCorruptionRefusesReacquisition(t *testing.T) {
	f := newBindFixture(t)
	f.ok("--net", "p", "unbind")
	before := f.raw()
	for _, raw := range []string{`{}`, `{"version":1}`, `{"version":1,"disabled":null}`, `{"version":1,"disabled":[],"Disabled":[]}`, `{"version":1,"disabled":[],"future":true}`} {
		if err := cliFixtureWriteFile(f.path+".optout", []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		code, _, _ := f.run("--net", "p", "bind", "--thread", bindT1)
		if code == 0 || !bytes.Equal(before, f.raw()) {
			t.Fatalf("unsafe opt-out admitted bind: %s", raw)
		}
	}
}

// changeRow rewrites the first row of a bindings file.
func changeRow(t *testing.T, path string, change func(map[string]any)) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var file map[string]any
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	change(file["bindings"].([]any)[0].(map[string]any))
	raw, _ = json.Marshal(file)
	if err := cliFixtureWriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
}

// runCodexCLI runs a command line through the real entry point.
func runCodexCLI(t *testing.T, env map[string]string, args ...string) (int, string, string) {
	t.Helper()
	var out, errs bytes.Buffer
	code := RunContext(t.Context(), args, strings.NewReader(""), &out, &errs, func(k string) string { return env[k] })
	return code, out.String(), errs.String()
}

// printedUnbind is the command that `codex bindings` prints for a broken row, as
// arguments.
func printedUnbind(t *testing.T, env map[string]string) []string {
	t.Helper()
	code, out, errs := runCodexCLI(t, env, "codex", "bindings")
	_, rest, _ := strings.Cut(out, "`vecnet ")
	command, _, ok := strings.Cut(rest, "`")
	if code != 0 || !ok {
		t.Fatalf("codex bindings: exit %d, %q %q names no command", code, out, errs)
	}
	args := strings.Fields(command)
	for i := range args {
		args[i] = strings.Trim(args[i], "'")
	}
	return args
}

var damagedConfigPaths = map[string]struct {
	change func(map[string]any)
	hint   string
}{
	"none, as before v0.2.2": {func(r map[string]any) { delete(r, "config_path"); delete(r, "generation") }, "the binding has no config path; "},
	"empty":                  {func(r map[string]any) { r["config_path"] = "" }, "the binding has no config path; "},
	"relative":               {func(r map[string]any) { r["config_path"] = "conf/v.toml" }, "config file conf/v.toml is not an absolute path; "},
}

// Unbinding a damaged row must not leave an opt-out file that every later bind and
// unbind of every profile refuses.
func TestCodexUnbindOfADamagedRowKeepsOthersWorking(t *testing.T) {
	for name, c := range damagedConfigPaths {
		t.Run(name, func(t *testing.T) {
			f := newBindFixture(t)
			f.bind("p", bindT1)
			changeRow(t, f.path, c.change)
			if out := f.ok("bindings"); !strings.Contains(out, c.hint) || strings.Contains(out, "restore it") {
				t.Fatalf("bindings: %q, want %q", out, c.hint)
			}
			if code, _, errs := runCodexCLI(t, f.env, printedUnbind(t, f.env)...); code != 0 || len(f.entries()) != 0 {
				t.Fatalf("printed command: exit %d, %q, rows left %v", code, errs, f.threads())
			}
			if file, err := readCodexOptOuts(f.path); err != nil || len(file.Disabled) != 0 {
				t.Fatalf("opt-outs: %+v, %v", file, err)
			}
			f.bind("q", bindT2)
			f.ok("--net", "q", "unbind")
			f.bind("p", bindT1)
		})
	}
}

// An empty or relative path is never the current directory, which is another place
// on every run.
func TestCodexDamagedPathsAreNotTheCurrentDirectory(t *testing.T) {
	f := newBindFixture(t)
	f.bind("p", bindT1)
	t.Chdir(f.home)
	if codexSamePath("", f.home) || codexSamePath(".", f.home) || !codexSamePath(f.home, f.home) {
		t.Fatal("a damaged path was compared as the current directory")
	}
	rows := f.raw()
	for home, hint := range map[string]string{"": "the binding has no Codex home; remove", ".": "Codex home . is not an absolute path; remove"} {
		if err := cliFixtureWriteFile(f.path, rows, 0600); err != nil {
			t.Fatal(err)
		}
		changeRow(t, f.path, func(r map[string]any) { r["codex_home"] = home })
		if out := f.ok("bindings"); !strings.Contains(out, hint) || strings.Contains(out, "leads to") {
			t.Fatalf("bindings: %q, want %q", out, hint)
		}
		f.rejected("codex bindings", "unbind", "--thread", bindT1, "--codex-home", f.home)
		if code, _, errs := runCodexCLI(t, f.env, printedUnbind(t, f.env)...); code != 0 || len(f.entries()) != 0 {
			t.Fatalf("home %q: printed command: exit %d, %q", home, code, errs)
		}
	}
}

// Such a row does not say where its state is. The default config's state can be
// another peer's, and a claim from before generations can be one that Codex took.
func TestCodexUnbindWithoutAConfigPathLeavesOtherState(t *testing.T) {
	f := newBindFixture(t)
	f.bind("p", bindT1)
	changeRow(t, f.path, damagedConfigPaths["none, as before v0.2.2"].change)
	state, err := statePathForConfig(filepath.Join(f.env["XDG_CONFIG_HOME"], "vecnet", "config.toml"), "p", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, caller := range []string{"peer_other", "peer_A"} {
		raw := []byte(`{"hub":"` + f.hub + `","caller":"` + caller + `","shown":["dly_1"],"claims":[{"ID":"dly_1","After":"e1.0","Priority":"wake","Claim":"c1"}]}`)
		if err := cliFixtureMkdirAll(filepath.Dir(state), 0700); err != nil {
			t.Fatal(err)
		}
		if err := cliFixtureWriteFile(state, raw, 0600); err != nil {
			t.Fatal(err)
		}
		rows := f.raw()
		f.ok("unbind", "--thread", bindT1, "--codex-home", f.home)
		if after, _ := os.ReadFile(state); !bytes.Equal(raw, after) {
			t.Fatalf("%s: state changed to %s", caller, after)
		}
		if err := cliFixtureWriteFile(f.path, rows, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

// A binding from v0.1.1 to v0.2.1, from the list through unbind to a delivery.
func TestCodexBindingOfAnEarlyReleaseCanBeReplaced(t *testing.T) {
	f := newAppHookFixture(t)
	changeRow(t, f.env["VECNET_CODEX_BINDINGS"], damagedConfigPaths["none, as before v0.2.2"].change)
	if code, _, errs := f.codexBind(t); code == 0 || !strings.Contains(errs, "codex unbind --thread "+bindT1) {
		t.Fatalf("bind over it: exit %d, %q does not name the command", code, errs)
	}
	if code, _, errs := runCodexCLI(t, f.env, printedUnbind(t, f.env)...); code != 0 {
		t.Fatalf("unbind: exit %d, %s", code, errs)
	}
	if code, _, errs := f.codexBind(t); code != 0 {
		t.Fatalf("bind: exit %d, %s", code, errs)
	}
	f.add(t, "wake", "after the new binding", "")
	got, _, _ := f.run(t, "c1", "wake")
	appHookIDs(t, got, "dly_1")
}

// What disable() writes, the reader takes, whatever a damaged row holds.
func TestCodexOptOutWritesOnlyWhatItReads(t *testing.T) {
	f := newBindFixture(t)
	f.bind("p", bindT1)
	abs := f.env["VECNET_CONFIG"]
	for _, c := range []struct {
		row   codexOptOut
		valid bool
	}{
		{codexOptOut{abs, "p", ""}, true},
		{codexOptOut{abs, "p", "peer_x"}, true},
		{codexOptOut{abs, "two words", ""}, true},
		{codexOptOut{"", "p", ""}, false},
		{codexOptOut{"conf/v.toml", "p", ""}, false},
		{codexOptOut{abs, "", ""}, false},
		{codexOptOut{abs, "p\nq", ""}, false},
		{codexOptOut{abs, "p\rq", ""}, false},
		{codexOptOut{abs, "p\x00", ""}, false},
		{codexOptOut{abs, "p", "peer x"}, false},
		{codexOptOut{abs, "p", strings.Repeat("a", 81)}, false},
	} {
		if c.row.valid() != c.valid {
			t.Fatalf("%q: valid=%v", c.row, !c.valid)
		}
		if err := (codexOptOuts{Version: 1, Disabled: []codexOptOut{c.row}}).write(f.path); err != nil {
			t.Fatal(err)
		}
		if _, err := readCodexOptOuts(f.path); (err == nil) != c.valid || err != nil && !strings.Contains(err.Error(), f.path+".optout") {
			t.Fatalf("%q: the reader says %v", c.row, err)
		}
		file := codexOptOuts{Version: 1, Disabled: []codexOptOut{}}
		file.disable(c.row.Config, c.row.Profile, c.row.As)
		if err := file.write(f.path); err != nil {
			t.Fatal(err)
		}
		if got, err := readCodexOptOuts(f.path); err != nil || slices.Contains(got.Disabled, c.row) != c.valid {
			t.Fatalf("%q: written and read back as %+v, %v", c.row, got, err)
		}
	}
}
