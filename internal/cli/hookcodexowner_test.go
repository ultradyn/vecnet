package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
)

func TestCodexLegacyHookReservesRecipient(t *testing.T) {
	for _, profile := range []string{"p", "q"} {
		for _, expired := range []bool{false, true} {
			t.Run(profile+"/"+map[bool]string{false: "live", true: "expired"}[expired], func(t *testing.T) {
				env, state, polls := sessionHub(t)
				delete(env, "VECNET_PROFILE")
				seedHook(t, state, "e1.0")
				before, _ := os.ReadFile(state)
				path, err := codexBindingsPath(func(k string) string { return env[k] })
				if err != nil {
					t.Fatal(err)
				}
				cfg, err := loadConfig(env["VECNET_CONFIG"])
				if err != nil {
					t.Fatal(err)
				}
				_, p, err := cfg.profile("p")
				if err != nil {
					t.Fatal(err)
				}
				expires := time.Now().Add(time.Hour)
				if expired {
					expires = time.Now().Add(-time.Hour)
				}
				file := codexBindingsFile{Version: 1, Bindings: []codexBinding{{ConfigPath: env["VECNET_CONFIG"], Profile: "p", Hub: p.Hub, Caller: "peer_test", Generation: appHookGeneration, CodexHome: env["HOME"], ThreadID: bindT1, CreatedAt: expires.Add(-24 * time.Hour), ExpiresAt: expires}}}
				raw, _ := json.Marshal(file)
				if err := cliFixtureMkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := cliFixtureWriteFile(path, raw, 0600); err != nil {
					t.Fatal(err)
				}
				out, _ := runHookAs(t, env, "unregistered", profile)
				after, _ := os.ReadFile(state)
				if out != "" || polls.Load() != 0 || !bytes.Equal(before, after) {
					t.Fatalf("legacy hook consumed Codex recipient: output=%q polls=%d", out, polls.Load())
				}
			})
		}
	}
}

func TestCodexLegacyHookLocksBeforeFirstBinding(t *testing.T) {
	env, _, _ := sessionHub(t)
	a := &app{ctx: context.Background(), getenv: func(k string) string { return env[k] }, net: "p"}
	c, _, _, err := a.connect()
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := a.lockLegacyHookRecipient(c)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	path, _ := codexBindingsPath(a.getenv)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if other, err := lockPath(ctx, path+".lock"); err == nil {
		other()
		t.Fatal("first bind can race a running legacy hook")
	}
}

func TestCodexLegacyHookCorruptAuthorityFailsClosed(t *testing.T) {
	env, state, polls := sessionHub(t)
	seedHook(t, state, "e1.0")
	before, _ := os.ReadFile(state)
	path, _ := codexBindingsPath(func(k string) string { return env[k] })
	if err := cliFixtureMkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureWriteFile(path, []byte("{corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	out, _ := runHookAs(t, env, "S1", "p")
	after, _ := os.ReadFile(state)
	if out != "" || polls.Load() != 0 || !bytes.Equal(before, after) {
		t.Fatalf("corrupt authority allowed legacy delivery: %q", out)
	}
}

// A send Codex accepted keeps its claim when the profile is unbound before
// the receipt arrives. Nothing can settle that claim any more, so the hook
// must not promise a command that does: the way out is in the Codex guide.
func TestHookClaimLeftByCodexPointsAtTheGuide(t *testing.T) {
	f := newBindFixture(t)
	f.env["VECNET_LOCAL_MAINTENANCE"] = "0"
	sent := hookEvent(1, "sent to codex")
	sent.Data = bytes.Replace(sent.Data, []byte(`"dly_1"`), []byte(`"dly_claim"`), 1)
	h := newIdentityHub("peer_A")
	h.pages[""], h.next[""] = []envelope.Event{sent, hookEvent(2, "waiting message")}, "e1.2"
	h.pages["e1.1"], h.next["e1.1"] = []envelope.Event{hookEvent(2, "waiting message")}, "e1.2"
	h.next["head"] = "e1.2"
	h.pages["e1.2"], h.next["e1.2"] = []envelope.Event{hookEvent(3, "newer message")}, "e1.3"
	peers := f.server.Config.Handler
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/events" {
			h.serve(w, r)
			return
		}
		peers.ServeHTTP(w, r)
	}))
	t.Cleanup(hub.Close)
	f.hub = hub.URL
	f.config(f.hub)

	f.bind("p", bindT1)
	path := f.seedGuardClaim("send1")
	settle := func() []string {
		return append([]string{"settle", "--outcome", "accepted", "--receipt-key", codexReceiptKey(receiptOwner(t, f), []string{"dly_claim"}), "--delivery-ids", "dly_claim"}, f.guardFlags("send1")...)
	}
	receipt := settle()
	f.ok(append([]string{"guard"}, f.guardFlags("send1")...)...)
	f.ok(append([]string{"settle", "--outcome", "accepted"}, f.guardFlags("send1")...)...)
	f.ok("unbind")
	if err := (stateFile{path}).update(t.Context(), func(s *hookState) error { s.PollCursor = "e1.1"; return nil }); err != nil {
		t.Fatal(err)
	}
	paused := func(when string) {
		t.Helper()
		out, errs := runHook(t, f.env, "--event", "user-prompt")
		if s := readHookState(t, path); out != "" || len(s.Claims) != 1 || s.PollCursor != "e1.1" {
			t.Fatalf("%s: claim was consumed: out=%q state=%+v", when, out, s)
		}
		if strings.Count(errs, "\n") != 1 || !strings.Contains(errs, "dly_claim") || !strings.Contains(errs, "docs/connectors/codex.md") || strings.Contains(errs, "codex status") {
			t.Fatalf("%s: stderr=%q, want one line naming the delivery and the guide", when, errs)
		}
	}
	paused("after unbind")

	// Neither the late receipt, a new binding nor an inbox read ends it.
	if code, _, _ := f.run(receipt...); code == 0 {
		t.Fatal("a receipt was accepted without its binding")
	}
	f.bind("p", bindT1)
	for _, args := range [][]string{receipt, settle()} {
		if code, _, _ := f.run(args...); code == 0 {
			t.Fatal("a new binding settled the old claim")
		}
	}
	f.ok("unbind")
	var inbox bytes.Buffer
	if code, errs := runDisplayInbox(t, f.env, &inbox, "inbox"); code != 0 || !strings.Contains(inbox.String(), "sent to codex") {
		t.Fatalf("inbox exit=%d out=%q stderr=%q", code, inbox.String(), errs)
	}
	paused("after a receipt, a new binding and an inbox read")

	// The guide's way out: a fresh state file.
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"2 unacked deliveries waiting", "newer message"} {
		if out, errs := runHook(t, f.env, "--event", "user-prompt"); out == "" || !strings.Contains(contextOf(t, out), want) {
			t.Fatalf("fresh state: out=%q stderr=%q, want %q", out, errs, want)
		}
	}
}

func writeCodexAuthority(t *testing.T, env map[string]string, rows ...codexBinding) {
	t.Helper()
	path, err := codexBindingsPath(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(codexBindingsFile{Version: 1, Bindings: rows})
	if err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureMkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureWriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
}

func hookFixtureHub(t *testing.T, env map[string]string) string {
	t.Helper()
	cfg, err := loadConfig(env["VECNET_CONFIG"])
	if err != nil {
		t.Fatal(err)
	}
	_, p, err := cfg.profile("p")
	if err != nil {
		t.Fatal(err)
	}
	return p.Hub
}

// codexRow is a binding of caller whose config and Codex home are in a
// directory of their own.
func codexRow(t *testing.T, env map[string]string, caller string, expires time.Time) codexBinding {
	t.Helper()
	dir := filepath.Join(filepath.Dir(env["VECNET_CONFIG"]), "scratch")
	b := codexBinding{ConfigPath: filepath.Join(dir, "conf", "config.toml"), Profile: "p", Hub: hookFixtureHub(t, env), Caller: caller, Generation: appHookGeneration, CodexHome: filepath.Join(dir, "home"), ThreadID: bindT1, CreatedAt: expires.Add(-24 * time.Hour), ExpiresAt: expires}
	for _, d := range []string{filepath.Dir(b.ConfigPath), b.CodexHome} {
		if err := cliFixtureMkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cliFixtureWriteFile(b.ConfigPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	return b
}

// A deleted scratch directory of one binding must not silence the hooks of
// every other profile, and must not free the recipient it reserves.
func TestCodexLegacyHookWithMissingBindingPaths(t *testing.T) {
	for name, target := range missingCodexPaths {
		for _, expired := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "/live", true: "/expired"}[expired], func(t *testing.T) {
				env, state, polls := sessionHub(t)
				noVecnetProfile(env)
				seedSession(t, state, boundTo("S1"))
				expires := time.Now().Add(time.Hour)
				if expired {
					expires = time.Now().Add(-time.Hour)
				}
				row := codexRow(t, env, "peer_test", expires)
				writeCodexAuthority(t, env, row)
				if err := os.RemoveAll(target(row.ConfigPath, row.CodexHome)); err != nil {
					t.Fatal(err)
				}
				for _, profile := range []string{"p", "q"} { // q is another name for the same peer.
					out, errs := runHookAs(t, env, "S1", profile)
					if out != "" || polls.Load() != 0 || !strings.Contains(errs, "vecnet codex bindings") {
						t.Fatalf("%s: out=%q polls=%d stderr=%q, want a refusal", profile, out, polls.Load(), errs)
					}
				}
				row.Caller = "peer_other"
				writeCodexAuthority(t, env, row)
				if out, errs := runHookAs(t, env, "S1", "p"); !strings.Contains(out, "secret text") {
					t.Fatalf("another peer's broken binding stopped delivery: out=%q stderr=%q", out, errs)
				}
			})
		}
	}
}

// Reserving the state file does not depend on the config file that named it.
func TestCodexLegacyHookKeepsStateOfMissingConfigReserved(t *testing.T) {
	env, state, polls := sessionHub(t)
	noVecnetProfile(env)
	seedSession(t, state, boundTo("S1"))
	row := codexRow(t, env, "peer_other", time.Now().Add(time.Hour))
	row.ConfigPath = filepath.Join(filepath.Dir(env["VECNET_CONFIG"]), "renamed.toml")
	writeCodexAuthority(t, env, row)
	if out, _ := runHookAs(t, env, "S1", "p"); out != "" || polls.Load() != 0 {
		t.Fatalf("hook used a reserved state file: out=%q polls=%d", out, polls.Load())
	}
	a := &app{ctx: t.Context(), getenv: func(k string) string { return env[k] }, net: "p"}
	c, _, _, err := a.connect()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.lockLegacyHookRecipient(c); err == nil || !strings.Contains(err.Error(), "codex unbind --thread "+bindT1+" --codex-home "+hookShellWord(row.CodexHome)) {
		t.Fatalf("error %v does not name the unbind command", err)
	}
}

// A file in place of the deleted config directory must not stop the others either.
func TestCodexLegacyHookWithAFileInPlaceOfTheConfigDirectory(t *testing.T) {
	env, state, _ := sessionHub(t)
	noVecnetProfile(env)
	seedSession(t, state, boundTo("S1"))
	row := codexRow(t, env, "peer_other", time.Now().Add(time.Hour))
	writeCodexAuthority(t, env, row)
	dir := filepath.Dir(row.ConfigPath)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureWriteFile(dir, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if out, errs := runHookAs(t, env, "S1", "p"); !strings.Contains(out, "secret text") {
		t.Fatalf("out=%q stderr=%q", out, errs)
	}
	var stdout, stderr bytes.Buffer
	code := RunContext(t.Context(), []string{"codex", "unbind", "--thread", bindT1, "--codex-home", row.CodexHome}, strings.NewReader(""), &stdout, &stderr, func(k string) string { return env[k] })
	if code != 0 || !strings.Contains(stdout.String(), "unbound") {
		t.Fatalf("unbind: exit %d, stderr %q", code, stderr.String())
	}
}
