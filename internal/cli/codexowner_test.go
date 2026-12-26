package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestCodexAppServerRequiresOwnership(t *testing.T) {
	f := newAppHookFixture(t)
	f.add(t, "wake", "private", "sender")
	out, _ := runHook(t, f.env, "--event", "app-server", "--claim", "unowned", "--priorities", "wake", "--expect-hub", f.hub, "--expect-caller", "peer_test")
	if strings.Contains(out, "private") || len(f.state(t).Claims) != 0 {
		t.Fatalf("unowned delivery: %s", out)
	}
}

func TestCodexAppServerTransferDuringPollFailsClosed(t *testing.T) {
	f := newAppHookFixture(t)
	f.add(t, "wake", "private", "")
	before := f.bytes(t)
	old := hookAfterPoll
	defer func() { hookAfterPoll = old }()
	hookAfterPoll = func() { f.updateOwner(t, func(b *codexBinding) { b.Generation = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" }) }
	_, out, _ := f.run(t, "c1", "wake")
	if strings.Contains(out, "private") || !bytes.Equal(before, f.bytes(t)) {
		t.Fatalf("stale poll committed: %s", out)
	}
}

// The engine keeps a refusal for as long as the binding has its generation, so a
// bindings file that says nothing about its owner must give no answer at all.
func TestCodexAppServerRefusesOnlyAChangedOwner(t *testing.T) {
	mode := func(mode os.FileMode) func(*testing.T, *appHookFixture, string) {
		return func(t *testing.T, _ *appHookFixture, path string) {
			if runtime.GOOS == "windows" || os.Geteuid() == 0 {
				t.Skip("needs file permissions that bind this user")
			}
			if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
		}
	}
	content := func(change func(string) string) func(*testing.T, *appHookFixture, string) {
		return func(t *testing.T, _ *appHookFixture, path string) {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := cliFixtureWriteFile(path, []byte(change(string(raw))), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	owner := func(change func(*codexBinding)) func(*testing.T, *appHookFixture, string) {
		return func(t *testing.T, f *appHookFixture, _ string) { f.updateOwner(t, change) }
	}
	const refused = "{\"version\":1,\"deliveries\":[],\"refused\":\"identity_changed\"}\n"
	for _, tc := range []struct {
		name  string
		spoil func(*testing.T, *appHookFixture, string)
		want  string
	}{
		{"cannot be opened", mode(0), ""},
		{"writable for others", mode(0666), ""},
		{"readable for others", mode(0644), ""},
		{"not a file", func(t *testing.T, _ *appHookFixture, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
		}, ""},
		{"cut", content(func(raw string) string { return raw[:len(raw)/2] }), ""},
		{"empty", content(func(string) string { return "" }), ""},
		{"a row that is not valid", content(func(raw string) string { return strings.Replace(raw, bindT1, "x", 1) }), ""},
		{"gone", func(t *testing.T, _ *appHookFixture, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}, refused},
		{"no owner", content(func(string) string { return `{"version":1,"bindings":[]}` }), refused},
		{"another generation", owner(func(b *codexBinding) { b.Generation = strings.Repeat("b", 32) }), refused},
		{"another thread", owner(func(b *codexBinding) { b.ThreadID = bindT2 }), refused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAppHookFixture(t)
			f.add(t, "wake", "one", "")
			path := f.env["VECNET_CODEX_BINDINGS"]
			good, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			before := f.bytes(t)
			tc.spoil(t, f, path)
			out, _ := runHookFormatting(t, f.env, "hook", "--event", "app-server", "--claim", "c1", "--priorities", "wake", "--expect-hub", f.hub, "--expect-caller", "peer_test", "--thread", bindT1, "--codex-home", f.env["CODEX_HOME"], "--expect-generation", appHookGeneration)
			if out != tc.want || !bytes.Equal(before, f.bytes(t)) {
				t.Fatalf("claim answered %q, want %q; state changed=%v", out, tc.want, !bytes.Equal(before, f.bytes(t)))
			}
			if out, _ := f.releaseOutput(t, "c1"); out != tc.want {
				t.Fatalf("release answered %q, want %q", out, tc.want)
			}
			if tc.want != "" {
				return
			}
			_ = os.Remove(path) // Its mode may keep it from being written.
			if err := cliFixtureWriteFile(path, good, 0600); err != nil {
				t.Fatal(err)
			}
			got, _, _ := f.run(t, "c2", "wake")
			appHookIDs(t, got, "dly_1")
		})
	}
}

func TestCodexAppServerCorruptStateFailsClosed(t *testing.T) {
	f := newAppHookFixture(t)
	f.add(t, "wake", "private", "")
	f.seed(t, "{corrupt")
	_, out, _ := f.run(t, "c1", "wake")
	if strings.Contains(out, "private") || string(f.bytes(t)) != "{corrupt" {
		t.Fatalf("corrupt state overwritten: %s", out)
	}
}

func TestCodexGuardChecksGeneration(t *testing.T) {
	f := newBindFixture(t)
	f.bind("p", bindT1)
	f.seedGuardClaim("claim1")
	generation := bindValue[string](t, f.entries()[0], "generation")
	code, out, _ := f.run("guard", "--thread", bindT1, "--codex-home", f.home, "--expect-generation", generation, "--expect-hub", f.hub, "--expect-caller", "peer_A", "--claim", "claim1", "--attempt", guardAttemptA)
	var got struct {
		Ready bool `json:"ready"`
	}
	_ = json.Unmarshal([]byte(out), &got)
	if code != 0 || !got.Ready {
		t.Fatalf("guard failed: %d %s", code, out)
	}
	f.rejected("unresolved", "bind", "--thread", bindT2, "--expect-generation", generation)
}

func TestCodexHookNeverConsumesAmbiguousContext(t *testing.T) {
	for _, event := range []string{"SessionStart", "UserPromptSubmit", "PostToolUse"} {
		for _, session := range []string{"", bindT1, bindT2} {
			t.Run(event+session, func(t *testing.T) {
				env, path, polls := sessionHub(t)
				seedHook(t, path, "e1.0")
				env["CODEX_THREAD_ID"] = bindT1
				before, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				input := `{"hook_event_name":"` + event + `","session_id":"` + session + `"}`
				out, _ := runHookStdin(t, env, input, "hook", "--profile", "p")
				after, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if out != "" || polls.Load() != 0 || !bytes.Equal(before, after) {
					t.Fatalf("ambiguous Codex hook consumed state: output=%q polls=%d", out, polls.Load())
				}
			})
		}
	}
}

func TestCodexRebindDoesNotOpenTakeoverWindow(t *testing.T) {
	f := newBindFixture(t)
	f.env["CODEX_THREAD_ID"] = bindT1
	var out, errs bytes.Buffer
	code := Run([]string{"hook", "rebind", "--profile", "p"}, bytes.NewReader(nil), &out, &errs, func(k string) string { return f.env[k] })
	if code == 0 {
		t.Fatal("Codex rebind allowed a next-hook-wins window")
	}
}

func TestCodexOwnershipRejectsRecipientAlias(t *testing.T) {
	f := newBindFixture(t)
	cfg, err := loadConfig(f.env["VECNET_CONFIG"])
	if err != nil {
		t.Fatal(err)
	}
	cfg.Profiles["q"] = cfg.Profiles["p"]
	if err := saveConfig(f.env["VECNET_CONFIG"], cfg); err != nil {
		t.Fatal(err)
	}
	f.bind("p", bindT1)
	f.rejected("recipient", "--net", "q", "bind", "--thread", bindT2)
}

func TestCodexOwnershipGenerationAndAddressedHandoff(t *testing.T) {
	f := newBindFixture(t)
	f.bind("p", bindT1)
	original := f.entries()[0]
	generation := bindValue[string](t, original, "generation")
	if len(generation) != 32 {
		t.Fatalf("invalid generation %q", generation)
	}
	if bindValue[string](t, original, "config_path") != f.env["VECNET_CONFIG"] {
		t.Fatal("missing config namespace")
	}
	f.now = f.now.Add(time.Hour)
	f.bind("p", bindT1, "--renew")
	if bindValue[string](t, f.entries()[0], "generation") != generation {
		t.Fatal("renewal changed ownership")
	}
	f.rejected("generation", "bind", "--thread", bindT2, "--expect-generation", "00000000000000000000000000000000")
	f.bind("p", bindT2, "--expect-generation", generation)
	next := f.entries()[0]
	if bindValue[string](t, next, "thread_id") != bindT2 || bindValue[string](t, next, "generation") == generation {
		t.Fatal("handoff did not replace ownership")
	}
	f.rejected("generation", "bind", "--thread", bindT1, "--expect-generation", generation)
}

func TestCodexOwnershipUsesInvokingThread(t *testing.T) {
	f := newBindFixture(t)
	f.env["CODEX_THREAD_ID"] = bindT1
	f.ok("bind")
	if bindValue[string](t, f.entries()[0], "thread_id") != bindT1 {
		t.Fatal("wrong invoking thread")
	}
}

func TestCodexOwnershipRejectsSameThreadOtherHome(t *testing.T) {
	f := newBindFixture(t)
	f.bind("p", bindT1)
	f.rejected("home", "bind", "--thread", bindT1, "--codex-home", f.env["HOME"])
}
