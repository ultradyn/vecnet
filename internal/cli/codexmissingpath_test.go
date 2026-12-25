package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// secondBinding binds q to bindT2 from a config directory of its own, with a
// Codex home of its own, and returns both. The fixture's config is current again
// afterwards.
func (f *bindFixture) secondBinding() (config, home string) {
	f.t.Helper()
	first := f.env["VECNET_CONFIG"]
	config = filepath.Join(f.env["HOME"], "second", "config.toml")
	home = filepath.Join(f.env["HOME"], "second-home")
	if err := cliFixtureMkdir(home, 0700); err != nil {
		f.t.Fatal(err)
	}
	f.env["VECNET_CONFIG"] = config
	f.config(f.hub)
	f.bind("q", bindT2, "--codex-home", home)
	f.env["VECNET_CONFIG"] = first
	return config, home
}

func (f *bindFixture) verifyFlags(row int) []string {
	f.t.Helper()
	e := f.entries()[row]
	return []string{"--net", bindValue[string](f.t, e, "profile"), "verify", "--thread", bindValue[string](f.t, e, "thread_id"), "--codex-home", bindValue[string](f.t, e, "codex_home"),
		"--expect-generation", bindValue[string](f.t, e, "generation"), "--expect-hub", f.hub, "--expect-caller", bindValue[string](f.t, e, "caller")}
}

func (f *bindFixture) threads() []string {
	f.t.Helper()
	var ids []string
	for _, e := range f.entries() {
		ids = append(ids, bindValue[string](f.t, e, "thread_id"))
	}
	return ids
}

var missingCodexPaths = map[string]func(config, home string) string{
	"config file":      func(config, _ string) string { return config },
	"config directory": func(config, _ string) string { return filepath.Dir(config) },
	"codex home":       func(_, home string) string { return home },
}

// One row whose directory was deleted must not stop the others, and its own
// recipient stays reserved.
func TestCodexMissingPathBlocksOnlyItsOwnBinding(t *testing.T) {
	for name, target := range missingCodexPaths {
		for _, expired := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "/live", true: "/expired"}[expired], func(t *testing.T) {
				f := newBindFixture(t)
				config, home := f.secondBinding()
				if expired {
					f.now = f.now.Add(48 * time.Hour)
				}
				f.bind("p", bindT1)
				healthy, broken := f.verifyFlags(1), f.verifyFlags(0)
				f.ok(healthy...)
				if err := os.RemoveAll(target(config, home)); err != nil {
					t.Fatal(err)
				}
				f.ok(healthy...)
				if code, _, _ := f.run(broken...); code == 0 {
					t.Fatal("a binding with a missing path was verified")
				}
				// The same recipient from the healthy config.
				f.rejected(bindT2, "--net", "q", "bind", "--thread", bindID(7))
			})
		}
	}
}

func TestCodexMissingPathNamesTheCommandThatClearsIt(t *testing.T) {
	for name, target := range missingCodexPaths {
		t.Run(name, func(t *testing.T) {
			f := newBindFixture(t)
			config, home := f.secondBinding()
			f.bind("p", bindT1)
			if err := os.RemoveAll(target(config, home)); err != nil {
				t.Fatal(err)
			}
			_, _, errs := f.run("--net", "q", "bind", "--thread", bindID(7))
			want := "codex unbind --thread " + bindT2 + " --codex-home " + hookShellWord(home)
			if !strings.Contains(errs, want) || !strings.Contains(errs, "q") {
				t.Fatalf("stderr=%q, want the row and %q", errs, want)
			}
			if name == "codex home" { // Its config still works, so only that config may unbind it.
				if !strings.Contains(errs, config) {
					t.Fatalf("stderr=%q, want the config %s", errs, config)
				}
				f.env["VECNET_CONFIG"] = config
			}
			f.ok("unbind", "--thread", bindT2, "--codex-home", home)
			if got := f.threads(); len(got) != 1 || got[0] != bindT1 {
				t.Fatalf("bindings left: %v", got)
			}
		})
	}
}

func TestCodexUnbindWithTheConfigDirectoryGone(t *testing.T) {
	f := newBindFixture(t)
	config, _ := f.secondBinding()
	f.bind("p", bindT1)
	if err := os.RemoveAll(filepath.Dir(config)); err != nil {
		t.Fatal(err)
	}
	f.env["VECNET_CONFIG"] = config
	f.ok("--net", "q", "unbind")
	if got := f.threads(); len(got) != 1 || got[0] != bindT1 {
		t.Fatalf("bindings left: %v", got)
	}
}

// Dotfile managers replace the config file by a symlink.
func TestCodexUnbindAfterTheConfigBecameASymlink(t *testing.T) {
	for _, args := range [][]string{{"--net", "p", "unbind"}, {"unbind", "--thread", bindT1}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			f := newBindFixture(t)
			f.bind("p", bindT1)
			moved := filepath.Join(f.env["HOME"], "dotfiles", "v.toml")
			if err := cliFixtureMkdirAll(filepath.Dir(moved), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(f.env["VECNET_CONFIG"], moved); err != nil {
				t.Fatal(err)
			}
			if err := cliFixtureSymlink(t, moved, f.env["VECNET_CONFIG"]); err != nil {
				t.Skip("symlinks are not available:", err)
			}
			f.ok(args...)
			if got := f.threads(); len(got) != 0 {
				t.Fatalf("bindings left: %v", got)
			}
			f.bind("p", bindT1)
		})
	}
}

// p's config became a symlink, and p now has another peer. A second row for the same
// profile of the same config is one too many, whatever the first row calls that config.
func TestCodexBindRefusesASecondRowBehindASymlink(t *testing.T) {
	f := newBindFixture(t)
	f.bind("p", bindT1)
	f.now = f.now.Add(48 * time.Hour)
	moved := filepath.Join(f.env["HOME"], "dotfiles", "v.toml")
	if err := cliFixtureMkdirAll(filepath.Dir(moved), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(f.env["VECNET_CONFIG"], moved); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureSymlink(t, moved, f.env["VECNET_CONFIG"]); err != nil {
		t.Skip("symlinks are not available:", err)
	}
	f.peer.Store("peer_NEW")
	f.rejected("`vecnet codex unbind --thread "+bindT1+" --codex-home "+hookShellWord(f.home)+"`", "bind", "--thread", bindID(7))
	f.ok("unbind", "--thread", bindT1, "--codex-home", f.home)
	f.bind("p", bindID(7))
}

// The state file of a removed binding, still with its claims: unbind could not reach
// it. A claim that Codex never got is delivered by the next binding.
func TestCodexBindHandsBackClaimsThatUnbindCouldNotReach(t *testing.T) {
	f := newBindFixture(t)
	config, home := f.secondBinding() // q, bindT2
	f.bind("p", bindT1)
	generation := bindValue[string](t, f.entries()[0], "generation")
	unresolved := strings.Repeat("e", 32)
	state, err := statePathForConfig(config, "q", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := (stateFile{state}).update(t.Context(), func(s *hookState) error {
		s.Shown = []string{"dly_unsent", "dly_accepted", "dly_unresolved", "dly_early"}
		s.Claims = []claimRef{{ID: "dly_unsent", After: "e1.0", Priority: "wake", Claim: "c1", Generation: generation},
			{ID: "dly_accepted", After: "e1.1", Priority: "wake", Claim: "c2", Generation: generation, Accepted: true},
			{ID: "dly_unresolved", After: "e1.2", Priority: "wake", Claim: "c3", Generation: unresolved},
			{ID: "dly_early", After: "e1.3", Priority: "wake", Claim: "c4"}} // From a release without generations.
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureWriteFile(codexPendingPath(f.path, codexBinding{Generation: unresolved}), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(config)
	if err := os.Rename(dir, dir+".away"); err != nil {
		t.Fatal(err)
	}
	f.ok("unbind", "--thread", bindT2, "--codex-home", home)
	if err := os.Rename(dir+".away", dir); err != nil {
		t.Fatal(err)
	}
	f.env["VECNET_CONFIG"] = config
	f.bind("q", bindT2, "--codex-home", home)
	s := readHookState(t, state)
	left := []string{}
	for _, r := range s.Claims {
		left = append(left, r.ID)
	}
	if want := []string{"dly_accepted", "dly_unresolved", "dly_early"}; !slices.Equal(left, want) || !slices.Equal(s.Shown, want) {
		t.Fatalf("claims %v, shown %v, want %v", left, s.Shown, want)
	}
	if len(s.Replay) != 1 || s.Replay[0].ID != "dly_unsent" || s.Replay[0].After != "e1.0" {
		t.Fatalf("replay %+v", s.Replay)
	}
}

// The home of one binding became a symlink to the home of another one with the same
// thread. The command that is printed for the first must not end the second as well.
func TestCodexUnbindTakesTheRowThatWasNamed(t *testing.T) {
	f := newBindFixture(t)
	other := filepath.Join(f.env["HOME"], "other-home")
	if err := cliFixtureMkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	f.bind("p", bindT1)
	f.bind("q", bindT1, "--codex-home", other)
	if err := os.Remove(f.home); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureSymlink(t, other, f.home); err != nil {
		t.Skip("symlinks are not available:", err)
	}
	args := printedUnbind(t, f.env)
	if args[len(args)-1] != f.home {
		t.Fatalf("printed command %q, want the home %s", args, f.home)
	}
	if code, _, errs := runCodexCLI(t, f.env, args...); code != 0 {
		t.Fatalf("exit %d, %s", code, errs)
	}
	if rows := f.entries(); len(rows) != 1 || bindValue[string](t, rows[0], "profile") != "q" {
		t.Fatalf("bindings left: %v", rows)
	}
	config := f.env["VECNET_CONFIG"]
	if file, err := readCodexOptOuts(f.path); err != nil || !file.disabled(config, "p", "") || file.disabled(config, "q", "") {
		t.Fatalf("opt-outs: %+v, %v", file, err)
	}
	// No row has this path as it is written any more, so where it leads decides.
	f.ok("unbind", "--thread", bindT1, "--codex-home", f.home)
	if got := f.threads(); len(got) != 0 {
		t.Fatalf("bindings left: %v", got)
	}
}

// The same for the config: the directory of another one became a symlink to it, and both
// have a binding for a profile of that name.
func TestCodexUnbindTakesTheProfileOfItsOwnConfig(t *testing.T) {
	f := newBindFixture(t)
	config, _ := f.secondBinding()
	first := filepath.Join(f.env["HOME"], "first", "config.toml")
	f.env["VECNET_CONFIG"] = first
	f.config(f.hub)
	f.peer.Store("peer_B")
	f.bind("q", bindT1)
	dir := filepath.Dir(config)
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureSymlink(t, filepath.Dir(first), dir); err != nil {
		t.Skip("symlinks are not available:", err)
	}
	f.ok("--net", "q", "unbind")
	if got := f.threads(); len(got) != 1 || got[0] != bindT2 {
		t.Fatalf("bindings left: %v", got)
	}
}

// The same, but with the path that now leads to the other config: the binding that was made
// through this path is meant, and the healthy one of the other config stays.
func TestCodexUnbindTakesTheRowOfTheConfigAsGiven(t *testing.T) {
	for _, link := range []string{"directory", "file"} {
		t.Run(link, func(t *testing.T) {
			f := newBindFixture(t)
			config, _ := f.secondBinding() // q, bindT2
			first := filepath.Join(f.env["HOME"], "first", "config.toml")
			f.env["VECNET_CONFIG"] = first
			f.config(f.hub)
			f.peer.Store("peer_B")
			f.bind("q", bindT1)
			from, to := config, first
			if link == "directory" {
				from, to = filepath.Dir(config), filepath.Dir(first)
			}
			if err := os.Rename(from, from+".old"); err != nil {
				t.Fatal(err)
			}
			if err := cliFixtureSymlink(t, to, from); err != nil {
				t.Skip("symlinks are not available:", err)
			}
			f.env["VECNET_CONFIG"] = config
			f.ok("--net", "q", "unbind")
			if got := f.threads(); len(got) != 1 || got[0] != bindT1 {
				t.Fatalf("bindings left: %v", got)
			}
			if file, err := readCodexOptOuts(f.path); err != nil || !file.disabled(config, "q", "") || file.disabled(first, "q", "") {
				t.Fatalf("opt-outs: %+v, %v", file, err)
			}
			// No row was made through this path any more, so where it leads decides.
			f.ok("--net", "q", "unbind")
			if got := f.threads(); len(got) != 0 {
				t.Fatalf("bindings left: %v", got)
			}
			if file, err := readCodexOptOuts(f.path); err != nil || !file.disabled(first, "q", "") {
				t.Fatalf("opt-outs: %+v, %v", file, err)
			}
		})
	}
}

// Only the config file is a symlink to the one of another binding. The state beside it is
// the binding's own then, but the other binding stays, and so does its enrollment.
func TestCodexUnbindKeepsTheEnrollmentOfABindingThatStays(t *testing.T) {
	f := newBindFixture(t)
	config, home := f.secondBinding() // q, bindT2
	first := f.env["VECNET_CONFIG"]
	f.peer.Store("peer_B")
	f.bind("q", bindT1)
	if err := os.Rename(config, config+".old"); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureSymlink(t, first, config); err != nil {
		t.Skip("symlinks are not available:", err)
	}
	args := printedUnbind(t, f.env)
	if want := []string{"codex", "unbind", "--thread", bindT2, "--codex-home", home}; !slices.Equal(args, want) {
		t.Fatalf("printed command %q, want %q", args, want)
	}
	if code, _, errs := runCodexCLI(t, f.env, args...); code != 0 {
		t.Fatalf("exit %d, %s", code, errs)
	}
	if got := f.threads(); len(got) != 1 || got[0] != bindT1 {
		t.Fatalf("bindings left: %v", got)
	}
	if file, err := readCodexOptOuts(f.path); err != nil || !file.disabled(config, "q", "") || file.disabled(first, "q", "") {
		t.Fatalf("opt-outs: %+v, %v", file, err)
	}
}

// The config of a removed binding became a symlink, and nothing else is bound there. Hooks
// look under the place it leads to, so the opt-out has to be there as well.
func TestCodexUnbindOptsOutWhereTheConfigLeads(t *testing.T) {
	f := newBindFixture(t)
	config, home := f.secondBinding() // q, bindT2
	first := f.env["VECNET_CONFIG"]
	if err := os.Rename(config, config+".old"); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureSymlink(t, first, config); err != nil {
		t.Skip("symlinks are not available:", err)
	}
	f.ok("unbind", "--thread", bindT2, "--codex-home", home)
	if got := f.threads(); len(got) != 0 {
		t.Fatalf("bindings left: %v", got)
	}
	if file, err := readCodexOptOuts(f.path); err != nil || !file.disabled(config, "q", "") || !file.disabled(first, "q", "") {
		t.Fatalf("opt-outs: %+v, %v", file, err)
	}
}

// linkedConfigs binds q in two configs and makes the second one a symlink to the first.
func linkedConfigs(t *testing.T) (f *bindFixture, first, second string) {
	t.Helper()
	f = newBindFixture(t)
	second, _ = f.secondBinding() // q, bindT2
	first = f.env["VECNET_CONFIG"]
	f.peer.Store("peer_B")
	f.bind("q", bindT1)
	linkConfig(t, first, second)
	return f, first, second
}

func linkConfig(t *testing.T, to, config string) {
	t.Helper()
	if err := os.Rename(config, config+".old"); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureSymlink(t, to, config); err != nil {
		t.Skip("symlinks are not available:", err)
	}
}

// Whatever way the path is written, it names the binding that was made through it, and
// a path that no binding was made through names the config that it leads to.
func TestCodexUnbindFindsTheConfigHoweverItIsWritten(t *testing.T) {
	for _, c := range []struct{ name, left string }{{"relative", bindT1}, {"through a linked parent", bindT1}, {"a third link", bindT2}} {
		t.Run(c.name, func(t *testing.T) {
			f, first, second := linkedConfigs(t)
			switch c.name {
			case "relative":
				t.Chdir(filepath.Dir(second))
				f.env["VECNET_CONFIG"] = filepath.Base(second)
			case "through a linked parent":
				alias := filepath.Join(t.TempDir(), "home")
				if err := cliFixtureSymlink(t, f.env["HOME"], alias); err != nil {
					t.Skip("symlinks are not available:", err)
				}
				rel, err := filepath.Rel(f.env["HOME"], second)
				if err != nil {
					t.Fatal(err)
				}
				f.env["VECNET_CONFIG"] = filepath.Join(alias, rel)
			case "a third link":
				third := filepath.Join(f.env["HOME"], "third.toml")
				if err := cliFixtureSymlink(t, first, third); err != nil {
					t.Skip("symlinks are not available:", err)
				}
				f.env["VECNET_CONFIG"] = third
			}
			f.ok("--net", "q", "unbind")
			if got := f.threads(); len(got) != 1 || got[0] != c.left {
				t.Fatalf("bindings left: %v, want %s", got, c.left)
			}
		})
	}
}

// The same for a Codex home whose parent is a symlink.
func TestCodexUnbindFindsTheHomeThroughALinkedParent(t *testing.T) {
	f := newBindFixture(t)
	other := filepath.Join(f.env["HOME"], "other-home")
	if err := cliFixtureMkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	f.bind("p", bindT1)
	f.bind("q", bindT1, "--codex-home", other)
	if err := os.Remove(f.home); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "home")
	for link, to := range map[string]string{f.home: other, alias: f.env["HOME"]} {
		if err := cliFixtureSymlink(t, to, link); err != nil {
			t.Skip("symlinks are not available:", err)
		}
	}
	f.ok("unbind", "--thread", bindT1, "--codex-home", filepath.Join(alias, filepath.Base(f.home)))
	if rows := f.entries(); len(rows) != 1 || bindValue[string](t, rows[0], "profile") != "q" {
		t.Fatalf("bindings left: %v", rows)
	}
}

// Automatic enrollment looks for the opt-out where the config leads, also when nothing
// is bound, and when the state there belongs to another peer.
func TestCodexUnbindOptsOutTheConfigThatEnrollmentSees(t *testing.T) {
	t.Run("nothing bound", func(t *testing.T) {
		f := newBindFixture(t)
		config, link := f.env["VECNET_CONFIG"], filepath.Join(f.env["HOME"], "link.toml")
		if err := cliFixtureSymlink(t, config, link); err != nil {
			t.Skip("symlinks are not available:", err)
		}
		f.env["VECNET_CONFIG"] = link
		f.ok("--net", "p", "unbind")
		if file, err := readCodexOptOuts(f.path); err != nil || !file.disabled(config, "p", "") {
			t.Fatalf("opt-outs: %+v, %v", file, err)
		}
	})
	t.Run("another peer's state", func(t *testing.T) {
		f := newBindFixture(t)
		config, _ := f.secondBinding() // q, bindT2
		first := filepath.Join(f.env["HOME"], "first", "config.toml")
		f.env["VECNET_CONFIG"] = first
		f.config(f.hub)
		state, err := statePathForConfig(first, "q", "")
		if err != nil {
			t.Fatal(err)
		}
		if err := cliFixtureMkdirAll(filepath.Dir(state), 0700); err != nil {
			t.Fatal(err)
		}
		if err := cliFixtureWriteFile(state, []byte(`{"hub":"`+f.hub+`","caller":"peer_B_q","app_cursor":"e1.0"}`), 0600); err != nil {
			t.Fatal(err)
		}
		linkConfig(t, filepath.Dir(first), filepath.Dir(config))
		f.env["VECNET_CONFIG"] = config
		f.ok("--net", "q", "unbind")
		if file, err := readCodexOptOuts(f.path); err != nil || len(f.threads()) != 0 || !file.disabled(config, "q", "") || !file.disabled(first, "q", "") {
			t.Fatalf("opt-outs: %+v, %v, bindings %v", file, err, f.threads())
		}
	})
}

// A binding that stays keeps the enrollment only of its own profile and --as.
func TestCodexUnbindOptsOutBesideAnotherProfile(t *testing.T) {
	for _, stays := range [][]string{{"--net", "p"}, {"--net", "q", "--as", "peer_x"}} {
		f := newBindFixture(t)
		config, home := f.secondBinding() // q, bindT2
		first := f.env["VECNET_CONFIG"]
		f.peer.Store("peer_B")
		f.ok(append(stays, "bind", "--thread", bindT1)...)
		linkConfig(t, first, config)
		f.ok("unbind", "--thread", bindT2, "--codex-home", home)
		if file, err := readCodexOptOuts(f.path); err != nil || !file.disabled(first, "q", "") || !file.disabled(config, "q", "") {
			t.Fatalf("%v stays bound: opt-outs %+v, %v", stays, file, err)
		}
	}
}

// The same where enrollment looks: the config leads to one where the profile has the
// state of another peer, and what stays bound there is another profile or --as.
func TestCodexUnbindOptsOutWhereAnotherProfileStays(t *testing.T) {
	for _, stays := range [][]string{{"--net", "p"}, {"--net", "q", "--as", "peer_x"}} {
		t.Run(strings.Join(stays, " "), func(t *testing.T) {
			f := newBindFixture(t)
			config, _ := f.secondBinding() // q, bindT2
			first := filepath.Join(f.env["HOME"], "first", "config.toml")
			f.env["VECNET_CONFIG"] = first
			f.config(f.hub)
			f.peer.Store("peer_B")
			f.ok(append(slices.Clone(stays), "bind", "--thread", bindT1)...)
			state, err := statePathForConfig(first, "q", "")
			if err != nil {
				t.Fatal(err)
			}
			if err := cliFixtureMkdirAll(filepath.Dir(state), 0700); err != nil {
				t.Fatal(err)
			}
			if err := cliFixtureWriteFile(state, []byte(`{"hub":"`+f.hub+`","caller":"peer_B_q","app_cursor":"e1.0"}`), 0600); err != nil {
				t.Fatal(err)
			}
			linkConfig(t, filepath.Dir(first), filepath.Dir(config))
			f.env["VECNET_CONFIG"] = config
			f.ok("--net", "q", "unbind")
			if file, err := readCodexOptOuts(f.path); err != nil || !file.disabled(first, "q", "") || !slices.Equal(f.threads(), []string{bindT1}) {
				t.Fatalf("opt-outs: %+v, %v, bindings %v", file, err, f.threads())
			}
		})
	}
}

// Both configs were deleted, the directory of the second leads to that of the first, and
// the path passes a linked parent: it still names the second.
func TestCodexUnbindFindsADeletedConfigThroughALinkedParent(t *testing.T) {
	f := newBindFixture(t)
	second, _ := f.secondBinding() // q, bindT2
	first := filepath.Join(f.env["HOME"], "first", "config.toml")
	f.env["VECNET_CONFIG"] = first
	f.config(f.hub)
	f.peer.Store("peer_B")
	f.bind("q", bindT1)
	linkConfig(t, filepath.Dir(first), filepath.Dir(second))
	if err := os.Remove(first); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "home")
	if err := cliFixtureSymlink(t, f.env["HOME"], alias); err != nil {
		t.Skip("symlinks are not available:", err)
	}
	f.env["VECNET_CONFIG"] = filepath.Join(alias, "second", "config.toml")
	f.ok("--net", "q", "unbind")
	if got := f.threads(); !slices.Equal(got, []string{bindT1}) {
		t.Fatalf("bindings left: %v", got)
	}
}

// The config became a link to a place that no binding was made through. An old row of the
// profile has no config path; that empty path must not be taken for the given one.
func TestCodexUnbindBesideARowWithoutAConfig(t *testing.T) {
	f := newBindFixture(t)
	f.secondBinding() // q, bindT2
	f.peer.Store("peer_B")
	f.bind("q", bindT1)
	changeRow(t, f.path, func(r map[string]any) { r["config_path"] = "" }) // the row of bindT2
	config, moved := f.env["VECNET_CONFIG"], filepath.Join(f.env["HOME"], "dotfiles.toml")
	if err := os.Rename(config, moved); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureSymlink(t, moved, config); err != nil {
		t.Skip("symlinks are not available:", err)
	}
	f.env["VECNET_CONFIG"] = moved
	f.ok("--net", "q", "unbind")
	if got := f.threads(); !slices.Equal(got, []string{bindT2}) {
		t.Fatalf("bindings left: %v", got)
	}
}

// One thread is bound in two homes, and the first became a link to the second. A relative
// path takes the same binding as the full one.
func TestCodexUnbindFindsARelativeHome(t *testing.T) {
	slash := string(filepath.Separator)
	for _, c := range []struct{ given, left string }{
		{"codex-home", "q"}, {"codex-home" + slash, "q"}, {"." + slash + "codex-home", "q"}, {"other-home", "p"},
	} {
		t.Run(c.given, func(t *testing.T) {
			f := newBindFixture(t)
			other := filepath.Join(f.env["HOME"], "other-home")
			if err := cliFixtureMkdir(other, 0700); err != nil {
				t.Fatal(err)
			}
			f.bind("p", bindT1)
			f.bind("q", bindT1, "--codex-home", other)
			if err := os.Remove(f.home); err != nil {
				t.Fatal(err)
			}
			if err := cliFixtureSymlink(t, other, f.home); err != nil {
				t.Skip("symlinks are not available:", err)
			}
			t.Chdir(filepath.Dir(f.home))
			f.ok("unbind", "--thread", bindT1, "--codex-home", c.given)
			if rows := f.entries(); len(rows) != 1 || bindValue[string](t, rows[0], "profile") != c.left {
				t.Fatalf("bindings left: %v, want that of %s", rows, c.left)
			}
		})
	}
}

// A home alone names no binding: without its thread it would be ignored, and the
// profile's binding in another home would go.
func TestCodexUnbindRefusesAHomeWithoutItsThread(t *testing.T) {
	f := newBindFixture(t)
	f.bind("p", bindT1)
	f.rejected("--codex-home needs --thread", "--net", "p", "unbind", "--codex-home", f.home)
}

// What makes a row the named one: a home counts together with its thread, and a config
// together with the profile and its --as. Another row with the same path is not it.
func TestCodexUnbindLooksForTheWholeName(t *testing.T) {
	t.Run("home of another thread", func(t *testing.T) {
		f := newBindFixture(t)
		other := filepath.Join(f.env["HOME"], "other-home")
		if err := cliFixtureMkdir(other, 0700); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(f.env["HOME"], "link-home")
		if err := cliFixtureMkdir(link, 0700); err != nil {
			t.Fatal(err)
		}
		f.bind("p", bindT1, "--codex-home", other)
		f.bind("q", bindT2, "--codex-home", link)
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		if err := cliFixtureSymlink(t, other, link); err != nil {
			t.Skip("symlinks are not available:", err)
		}
		f.ok("unbind", "--thread", bindT1, "--codex-home", link)
		if got := f.threads(); len(got) != 1 || got[0] != bindT2 {
			t.Fatalf("bindings left: %v", got)
		}
	})
	for name, bound := range map[string][2]string{"profile": {"p", ""}, "as": {"q", "peer_x"}} {
		t.Run("config of another "+name, func(t *testing.T) {
			f := newBindFixture(t)
			config, _ := f.secondBinding() // q, bindT2
			first := f.env["VECNET_CONFIG"]
			f.peer.Store("peer_B")
			args := []string{"--net", bound[0], "bind", "--thread", bindT1}
			if bound[1] != "" {
				args = append(args, "--as", bound[1])
			}
			f.ok(args...)
			if err := os.Rename(config, config+".old"); err != nil {
				t.Fatal(err)
			}
			if err := cliFixtureSymlink(t, first, config); err != nil {
				t.Skip("symlinks are not available:", err)
			}
			f.ok("--net", "q", "unbind")
			if got := f.threads(); len(got) != 1 || got[0] != bindT1 {
				t.Fatalf("bindings left: %v", got)
			}
		})
	}
}

// A shell completes a directory with a slash at its end.
func TestCodexUnbindTakesAHomeWithASlash(t *testing.T) {
	f := newBindFixture(t)
	other := filepath.Join(f.env["HOME"], "other-home")
	if err := cliFixtureMkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	f.bind("p", bindT1)
	f.bind("q", bindT1, "--codex-home", other)
	if err := os.Remove(f.home); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureSymlink(t, other, f.home); err != nil {
		t.Skip("symlinks are not available:", err)
	}
	f.ok("unbind", "--thread", bindT1, "--codex-home", f.home+string(filepath.Separator))
	if rows := f.entries(); len(rows) != 1 || bindValue[string](t, rows[0], "profile") != "q" {
		t.Fatalf("bindings left: %v", rows)
	}
}

// The config directory of a binding became a symlink to the one of another config, which
// has a profile of that name with a peer of its own. The state there is not the binding's,
// so the printed command must work without it, and leave it as it is.
func TestCodexUnbindOfARowThatLeadsToAnotherConfig(t *testing.T) {
	for _, c := range []struct {
		name                string
		expired, otherBound bool
	}{{"live", false, false}, {"expired", true, false}, {"both bound", false, true}} {
		t.Run(c.name, func(t *testing.T) {
			f := newBindFixture(t)
			config, home := f.secondBinding() // q, bindT2
			if c.expired {
				f.now = f.now.Add(48 * time.Hour)
			}
			other := filepath.Join(f.env["HOME"], "other", "config.toml")
			f.env["VECNET_CONFIG"] = other
			f.config(f.hub)
			f.peer.Store("peer_B")
			generation := strings.Repeat("c", 32)
			if c.otherBound {
				f.bind("q", bindT1)
				generation = bindValue[string](t, f.entries()[1], "generation")
			}
			state, err := statePathForConfig(other, "q", "")
			if err != nil {
				t.Fatal(err)
			}
			raw := []byte(`{"hub":"` + f.hub + `","caller":"peer_B_q","app_cursor":"e1.0","shown":["dly_1"],"claims":[{"ID":"dly_1","After":"e1.0","Priority":"wake","Claim":"c1","Generation":"` + generation + `"}]}`)
			if err := cliFixtureMkdirAll(filepath.Dir(state), 0700); err != nil {
				t.Fatal(err)
			}
			if err := cliFixtureWriteFile(state, raw, 0600); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Dir(config)
			if err := os.Rename(dir, dir+".old"); err != nil {
				t.Fatal(err)
			}
			if err := cliFixtureSymlink(t, filepath.Dir(other), dir); err != nil {
				t.Skip("symlinks are not available:", err)
			}
			if c.otherBound {
				if code, _, _ := f.run(f.verifyFlags(1)...); code == 0 {
					t.Fatal("control: two bindings share one state, and one of them was verified")
				}
			}
			args := printedUnbind(t, f.env)
			if want := []string{"codex", "unbind", "--thread", bindT2, "--codex-home", home}; !slices.Equal(args, want) {
				t.Fatalf("printed command %q, want %q", args, want)
			}
			if code, _, errs := runCodexCLI(t, f.env, args...); code != 0 {
				t.Fatalf("exit %d, %s", code, errs)
			}
			if after, err := os.ReadFile(state); err != nil || !bytes.Equal(raw, after) {
				t.Fatalf("the state of the other profile changed: %s, %v", after, err)
			}
			if file, err := readCodexOptOuts(f.path); err != nil || !file.disabled(config, "q", "") || file.disabled(other, "q", "") {
				t.Fatalf("opt-outs: %+v, %v", file, err)
			}
			if !c.otherBound {
				if got := f.threads(); len(got) != 0 {
					t.Fatalf("bindings left: %v", got)
				}
				return
			}
			if got := f.threads(); len(got) != 1 || got[0] != bindT1 {
				t.Fatalf("bindings left: %v", got)
			}
			f.ok(f.verifyFlags(0)...)
		})
	}
}

// While the config is in place, the state beside it is the binding's own. Another
// identity there is not explained by a path, so unbind still refuses.
func TestCodexUnbindRefusesAnotherIdentityBesideItsConfig(t *testing.T) {
	f := newBindFixture(t)
	f.bind("p", bindT1)
	state := f.seedGuardClaim("send1")
	if err := (stateFile{state}).update(t.Context(), func(s *hookState) error { s.Caller = "peer_other"; return nil }); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(state)
	f.rejected("delivery state identity changed", "unbind", "--thread", bindT1, "--codex-home", f.home)
	if after, _ := os.ReadFile(state); !bytes.Equal(before, after) || len(f.threads()) != 1 {
		t.Fatalf("state %s, bindings %v", after, f.threads())
	}
}

// A thread that no row of this config has must not be reported as unbound.
func TestCodexUnbindThreadReportsNoMatch(t *testing.T) {
	f := newBindFixture(t)
	config, home := f.secondBinding()
	f.bind("p", bindT1)
	f.rejected("codex bindings", "unbind", "--thread", bindID(9))
	f.rejected("codex bindings", "unbind", "--thread", bindT1, "--codex-home", filepath.Join(f.env["HOME"], "never"))
	// Another config that still works keeps its row, with either form.
	f.rejected(config, "unbind", "--thread", bindT2)
	f.rejected(config, "unbind", "--thread", bindT2, "--codex-home", home)
	// Without the home, a row of a deleted config is named, not removed.
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	f.rejected("--codex-home "+hookShellWord(home), "unbind", "--thread", bindT2)
}

func TestCodexUnbindMissingPathKeepsPendingSend(t *testing.T) {
	f := newBindFixture(t)
	config, home := f.secondBinding()
	f.bind("p", bindT1)
	pending := f.path + "." + bindValue[string](t, f.entries()[0], "generation") + ".pending"
	if err := cliFixtureWriteFile(pending, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Dir(config)); err != nil {
		t.Fatal(err)
	}
	f.rejected("config file "+config+" is missing; restore it", "unbind", "--thread", bindT2, "--codex-home", home)
}

// Only a thread in that home can show whether Codex has the message.
func TestCodexUnbindMissingHomeKeepsPendingSend(t *testing.T) {
	f := newBindFixture(t)
	f.bind("p", bindT1)
	pending := f.path + "." + bindValue[string](t, f.entries()[0], "generation") + ".pending"
	if err := cliFixtureWriteFile(pending, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(f.home); err != nil {
		t.Fatal(err)
	}
	if out := f.ok("bindings"); !strings.Contains(out, "refused while its last send is unresolved") {
		t.Fatalf("bindings: %q does not say that unbind is refused", out)
	}
	for _, want := range []string{"Codex home " + f.home + " is missing; restore it", "gone for good", "vecnet --net p inbox"} {
		f.rejected(want, "unbind", "--thread", bindT1, "--codex-home", f.home)
	}
}

func TestCodexStatusNamesItsMissingHome(t *testing.T) {
	f := newBindFixture(t)
	f.env["CODEX_THREAD_ID"] = bindT1
	f.bind("p", bindT1)
	away := f.home + ".away"
	if err := os.Rename(f.home, away); err != nil {
		t.Fatal(err)
	}
	f.rejected("codex unbind --thread "+bindT1+" --codex-home "+hookShellWord(f.home), "status")
	// Not the binding's fault: it has another home, and that one is there.
	if err := os.Rename(away, f.home); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := f.run("status", "--codex-home", away); code == 0 || strings.Contains(errs, "unbind") {
		t.Fatalf("exit %d, stderr %q", code, errs)
	}
}

// The config file alone is gone: its state directory still holds a claim that
// Codex never got, and unbind hands it back.
func TestCodexUnbindMissingConfigTransfersClaims(t *testing.T) {
	f := newBindFixture(t)
	f.bind("p", bindT1)
	state := f.seedGuardClaim("send1")
	if err := os.Remove(f.env["VECNET_CONFIG"]); err != nil {
		t.Fatal(err)
	}
	f.env["VECNET_CONFIG"] = filepath.Join(f.env["HOME"], "other", "config.toml")
	f.config(f.hub)
	f.ok("unbind", "--thread", bindT1, "--codex-home", f.home)
	if s := readHookState(t, state); len(s.Claims) != 0 || len(s.Replay) != 1 {
		t.Fatalf("claim was not handed back: %+v", s)
	}
}

func TestCodexBindingsShowsMissingPaths(t *testing.T) {
	f := newBindFixture(t)
	config, home := f.secondBinding()
	f.bind("p", bindT1)
	if err := os.RemoveAll(filepath.Dir(config)); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(f.ok("bindings")), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], "codex unbind --thread "+bindT2+" --codex-home "+hookShellWord(home)) || strings.Contains(lines[1], "unbind") {
		t.Fatalf("bindings: %q", lines)
	}
	var list []struct {
		ThreadID string `json:"thread_id"`
		State    string `json:"state"`
		Problem  string `json:"problem"`
	}
	if err := json.Unmarshal([]byte(f.ok("--json", "bindings")), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].State != "active" || !strings.Contains(list[0].Problem, config) || list[1].Problem != "" {
		t.Fatalf("bindings --json: %+v", list)
	}
}

// A deleted config or home is not a new identity: the engine must keep trying,
// because the path can come back under the same generation.
func TestHookAppServerRetriesWhileItsHomeIsMissing(t *testing.T) {
	f := newAppHookFixture(t)
	f.seed(t, `{"app_cursor":"e1.0"}`)
	f.add(t, "wake", "one", "")
	home := f.env["CODEX_HOME"]
	if err := os.Rename(home, home+".away"); err != nil {
		t.Fatal(err)
	}
	if got, out, _ := f.run(t, "c1", "wake"); !got.Retry || got.Refused != "" {
		t.Fatalf("home missing: %s", out)
	}
	if err := os.Rename(home+".away", home); err != nil {
		t.Fatal(err)
	}
	got, _, _ := f.run(t, "c2", "wake")
	appHookIDs(t, got, "dly_1")
}

// So must a config that leads elsewhere for a moment. It is looked up by its path, so no
// row matches while it does.
func TestHookAppServerRetriesWhileItsConfigLeadsElsewhere(t *testing.T) {
	f := newAppHookFixture(t)
	f.add(t, "wake", "one", "")
	config := f.env["VECNET_CONFIG"]
	if err := os.Rename(config, config+".away"); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureSymlink(t, config+".away", config); err != nil {
		t.Skip("symlinks are not available:", err)
	}
	if got, out, _ := f.run(t, "c1", "wake"); !got.Retry || got.Refused != "" {
		t.Fatalf("config leads elsewhere: %s", out)
	}
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(config+".away", config); err != nil {
		t.Fatal(err)
	}
	got, _, _ := f.run(t, "c2", "wake")
	appHookIDs(t, got, "dly_1")
}

// Rows are compared by where their paths lead now. A home that was moved, with a
// symlink left behind, is still the same home.
func TestCodexConflictsFollowMovedPaths(t *testing.T) {
	f := newBindFixture(t)
	f.bind("p", bindT1)
	moved := f.home + "-moved"
	if err := os.Rename(f.home, moved); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureSymlink(t, moved, f.home); err != nil {
		t.Skip("symlinks are not available:", err)
	}
	f.rejected("codex unbind --thread "+bindT1, "--net", "q", "bind", "--thread", bindT1, "--codex-home", moved)

	// The same two rows, written before the move, have no owner either reader may pick.
	rows := f.entries()
	other := map[string]json.RawMessage{}
	for k, v := range rows[0] {
		other[k] = v
	}
	other["profile"], other["caller"], other["generation"] = json.RawMessage(`"q"`), json.RawMessage(`"peer_A_q"`), json.RawMessage(`"`+strings.Repeat("b", 32)+`"`)
	home, _ := json.Marshal(moved)
	other["codex_home"] = home
	raw, _ := json.Marshal(map[string]any{"version": 1, "bindings": append(rows, other)})
	if err := cliFixtureWriteFile(f.path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readCodexAuthority(f.path); err == nil || !strings.Contains(err.Error(), "profiles p and q") || !strings.Contains(err.Error(), "vecnet codex bindings") {
		t.Fatalf("error %v, want both rows named", err)
	}
}

// The binding's own profile gets the same help as another one.
func TestCodexBindOverItsOwnMissingHomeNamesUnbind(t *testing.T) {
	f := newBindFixture(t)
	f.bind("p", bindT1)
	if err := os.RemoveAll(f.home); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(f.env["HOME"], "new-home")
	if err := cliFixtureMkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	for _, thread := range []string{bindT1, bindT2} {
		f.rejected("`vecnet codex unbind --thread "+bindT1+" --codex-home "+hookShellWord(f.home)+"`", "bind", "--thread", thread, "--codex-home", other)
	}
	_, _, errs := f.run("bind", "--thread", bindT2, "--codex-home", other)
	if strings.Contains(errs, "VECNET_CONFIG") {
		t.Fatalf("stderr=%q asks for the config that is already in use", errs)
	}
	f.ok("unbind", "--thread", bindT1, "--codex-home", f.home)
	f.bind("p", bindT2, "--codex-home", other)
}

var damagedStates = map[string]string{
	"empty": "", "truncated": `{"hub":"http`, "not an object": "[]", "wrong type": `{"shown":42}`, "two values": `{"shown":[],"Shown":["dly_1"]}`,
}

// A damaged state file is no new identity. That refusal would disable the
// binding until it has a new generation, and say nothing about the file.
func TestHookAppServerDamagedStateHasItsOwnRefusal(t *testing.T) {
	for name, raw := range damagedStates {
		t.Run(name, func(t *testing.T) {
			f := newAppHookFixture(t)
			f.add(t, "wake", "one", "")
			f.seed(t, raw)
			if got, out, _ := f.run(t, "c1", "wake"); got.Refused != "state_damaged" || !got.Retry || len(got.Deliveries) != 0 {
				t.Fatalf("claim: %s", out)
			}
			if out, _ := f.releaseOutput(t, "c1"); !strings.Contains(out, `"refused":"state_damaged"`) {
				t.Fatalf("release: %s", out)
			}
			if string(f.bytes(t)) != raw {
				t.Fatal("the damaged file was changed")
			}
		})
	}
	t.Run("session file", func(t *testing.T) {
		f := newAppHookFixture(t)
		f.seed(t, `{"app_cursor":"e1.0"}`)
		if err := cliFixtureWriteFile(bindingPath(f.path), []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
		if got, out, _ := f.run(t, "c1", "wake"); got.Refused != "state_damaged" || !got.Retry {
			t.Fatalf("claim: %s", out)
		}
	})
}

// `codex status` says to move the damaged file away. A rejected send whose release met
// that file has nothing left to release, and must not wait for it for good.
func TestHookAppServerReleaseAfterTheStateFileWasMoved(t *testing.T) {
	f := newAppHookFixture(t)
	f.add(t, "wake", "one", "")
	got, _, _ := f.run(t, "c1", "wake")
	appHookIDs(t, got, "dly_1")
	f.seed(t, "{")
	if out, _ := f.releaseOutput(t, "c1"); !strings.Contains(out, "state_damaged") {
		t.Fatalf("damaged: %s", out)
	}
	if err := os.Rename(f.path, f.path+".damaged"); err != nil {
		t.Fatal(err)
	}
	if out, errs := f.releaseOutput(t, "c1"); out != "{\"released\":0,\"remaining\":0}\n" {
		t.Fatalf("moved away: %q, stderr %q", out, errs)
	}
	if _, err := os.Stat(f.path); !os.IsNotExist(err) {
		t.Fatal("a release made a state file", err)
	}
	f.run(t, "c2", "wake") // Takes its place in the event log.
	f.add(t, "wake", "two", "")
	got, _, _ = f.run(t, "c3", "wake")
	appHookIDs(t, got, "dly_2")
}

func TestCodexStatusNamesDamagedState(t *testing.T) {
	f := newBindFixture(t)
	f.env["CODEX_THREAD_ID"] = bindT1
	f.bind("p", bindT1)
	path := f.seedGuardClaim("send1")
	writeSetupStatus(t, f)
	if out, err := setupStatus(t, f); err != nil || !strings.Contains(out, "delivery ready") {
		t.Fatalf("intact: %s %v", out, err)
	}
	if err := cliFixtureWriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := setupStatus(t, f)
	if err != nil || strings.Contains(out, "delivery ready") || !strings.Contains(out, path) {
		t.Fatalf("damaged: %s %v", out, err)
	}
	// The new file has no place in the event log before the first claim.
	if want := "move it to another directory to start afresh (no message is lost, but the first ones after that may wake nobody: look for them in the inbox)"; !strings.Contains(out, want) {
		t.Fatalf("damaged: %s, want %q", out, want)
	}
	f.rejected(path, "unbind")
	f.rejected(path, "bind", "--thread", bindT1, "--expect-generation", bindValue[string](t, f.entries()[0], "generation"))
	code, _, errs := f.run(append([]string{"guard"}, f.guardFlags("send1")...)...)
	if code == 0 || !strings.Contains(errs, path) {
		t.Fatalf("guard: exit %d, stderr %q", code, errs)
	}
	if err := os.Rename(path, path+".damaged"); err != nil {
		t.Fatal(err)
	}
	if out, err := setupStatus(t, f); err != nil || !strings.Contains(out, "delivery ready") {
		t.Fatalf("moved away: %s %v", out, err)
	}
	f.ok("unbind")
}
