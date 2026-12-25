package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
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
	unlock, err := a.lockLegacyHookRecipient(c, lockShared)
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
// the receipt arrives. Only a new binding of the same Codex thread can settle
// that claim, so the hook must not promise a command that does: the way out is in
// the Codex guide.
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
	if _, err = a.lockLegacyHookRecipient(c, lockShared); err == nil || !strings.Contains(err.Error(), "codex unbind --thread "+bindT1+" --codex-home "+hookShellWord(row.CodexHome)) {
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

// unresolvableConfigDirs are config directories that are there, but that nobody
// can look into.
var unresolvableConfigDirs = map[string]func(t *testing.T, dir string){
	"no permission": func(t *testing.T, dir string) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("needs a mode that keeps this user out")
		}
		if err := os.Chmod(dir, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0700) })
	},
	"symlink loop": func(t *testing.T, dir string) {
		if err := os.RemoveAll(dir); err != nil {
			t.Fatal(err)
		}
		if err := cliFixtureSymlink(t, dir, dir); err != nil {
			t.Skip("symlinks are not available:", err)
		}
	},
}

// Such a directory of one binding stops nobody else, its recipient stays reserved,
// and the command that `codex bindings` prints removes the row.
func TestCodexConfigDirectoryThatCannotBeResolved(t *testing.T) {
	for name, damage := range unresolvableConfigDirs {
		t.Run(name, func(t *testing.T) {
			env, state, polls := sessionHub(t)
			noVecnetProfile(env)
			seedSession(t, state, boundTo("S1"))
			row := codexRow(t, env, "peer_test", time.Now().Add(-time.Hour))
			writeCodexAuthority(t, env, row)
			damage(t, filepath.Dir(row.ConfigPath))
			for _, profile := range []string{"p", "q"} { // q is another name for the same peer.
				if out, errs := runHookAs(t, env, "S1", profile); out != "" || polls.Load() != 0 || !strings.Contains(errs, "vecnet codex bindings") {
					t.Fatalf("%s: out=%q polls=%d stderr=%q, want a refusal", profile, out, polls.Load(), errs)
				}
			}
			row.Caller = "peer_other"
			writeCodexAuthority(t, env, row)
			if out, errs := runHookAs(t, env, "S1", "p"); !strings.Contains(out, "secret text") {
				t.Fatalf("another peer's binding stopped delivery: out=%q stderr=%q", out, errs)
			}
			if code, out, errs := runCodexCLI(t, env, printedUnbind(t, env)...); code != 0 || !strings.Contains(out, "unbound") {
				t.Fatalf("printed command: exit %d, %q", code, errs)
			}
			if _, out, _ := runCodexCLI(t, env, "codex", "bindings"); out != "" {
				t.Fatalf("rows left: %s", out)
			}
		})
	}
}

func runPostTool(t *testing.T, env map[string]string, session string, args ...string) (string, string) {
	t.Helper()
	var out, errs bytes.Buffer
	stdin := strings.NewReader(`{"hook_event_name":"PostToolUse","session_id":"` + session + `"}`)
	if code := RunContext(t.Context(), append([]string{"hook", "--profile", "p", "--event", "post-tool"}, args...), stdin, &out, &errs, func(k string) string { return env[k] }); code != 0 {
		t.Fatalf("hook exit %d, stderr=%q", code, errs.String())
	}
	return out.String(), errs.String()
}

// verifiedState is a state file whose caller an earlier run has verified, bound
// to session S1.
func verifiedState(hub, caller string) hookState {
	s := hookState{Hub: hub, Caller: caller, Cred: hookCredential("vn_peer_test"), PollCursor: "e1.0"}
	boundTo("S1")(&s)
	return s
}

// A binding of any peer on this hub, also an expired one, must not cost every
// tool call of every other profile a request to the hub.
func TestCodexLegacyHookAsksForNoKnownIdentity(t *testing.T) {
	h := newIdentityHub("peer_A")
	h.pages["e1.0"], h.next["e1.0"] = []envelope.Event{hookEvent(1, "secret text")}, "e1.1"
	env, path, hub := identityFixture(t, h)
	noVecnetProfile(env)
	writeCodexAuthority(t, env, codexRow(t, env, "peer_other", time.Now().Add(-time.Hour)))
	limited := verifiedState(hub, "peer_A")
	limited.LastPostToolPoll, limited.PollStalls = time.Now(), 5 // A minute's pause: the clock is not under test.
	seedState(t, path, limited)
	for _, session := range []string{"S1", "S2"} { // Rate limited, and a session that does not own the profile.
		if out, errs := runPostTool(t, env, session); out != "" || errs != "" || h.whoami.Load() != 0 {
			t.Fatalf("%s: out=%q stderr=%q identity requests=%d", session, out, errs, h.whoami.Load())
		}
	}
	seedState(t, path, verifiedState(hub, "peer_A"))
	if out, errs := runPostTool(t, env, "S1"); !strings.Contains(out, "secret text") || h.whoami.Load() != 0 {
		t.Fatalf("out=%q stderr=%q identity requests=%d", out, errs, h.whoami.Load())
	}
	// The stored caller still finds the recipient reserved.
	seedState(t, path, verifiedState(hub, "peer_A"))
	writeCodexAuthority(t, env, codexRow(t, env, "peer_A", time.Now().Add(-time.Hour)))
	if out, errs := runPostTool(t, env, "S1"); out != "" || !strings.Contains(errs, "vecnet codex bindings") || h.whoami.Load() != 0 {
		t.Fatalf("reserved: out=%q stderr=%q identity requests=%d", out, errs, h.whoami.Load())
	}
}

// Anything but the peer that was verified for exactly this hub, --as and
// credential is asked again: here the state names peer_old, and the hub answers
// peer_A, which is reserved.
func TestCodexLegacyHookVerifiesAnyOtherCaller(t *testing.T) {
	for name, change := range map[string]func(*hookState){
		"no caller":        func(s *hookState) { s.Caller = "" },
		"other credential": func(s *hookState) { s.Cred = hookCredential("vn_peer_before") },
		"other hub":        func(s *hookState) { s.Hub = "https://old-hub.example" },
		"other --as":       func(s *hookState) { s.As = "peer_old" },
		"not a peer":       func(s *hookState) { s.Caller = "prn_old" },
	} {
		t.Run(name, func(t *testing.T) {
			h := newIdentityHub("peer_A")
			h.pages["e1.0"], h.next["e1.0"] = []envelope.Event{hookEvent(1, "secret text")}, "e1.1"
			env, path, hub := identityFixture(t, h)
			noVecnetProfile(env)
			writeCodexAuthority(t, env, codexRow(t, env, "peer_A", time.Now().Add(time.Hour)))
			s := verifiedState(hub, "peer_old")
			change(&s)
			seedState(t, path, s)
			if out, errs := runPostTool(t, env, "S1"); out != "" || !strings.Contains(errs, "refused") || h.whoami.Load() != 1 {
				t.Fatalf("out=%q stderr=%q identity requests=%d", out, errs, h.whoami.Load())
			}
		})
	}
	t.Run("--as is not the caller", func(t *testing.T) {
		h := newIdentityHub("peer_A")
		h.pages["e1.0"], h.next["e1.0"] = []envelope.Event{hookEvent(1, "secret text")}, "e1.1"
		env, _, hub := identityFixture(t, h)
		noVecnetProfile(env)
		writeCodexAuthority(t, env, codexRow(t, env, "peer_other", time.Now().Add(time.Hour)))
		path, err := statePath(func(k string) string { return env[k] }, "p", "peer_B")
		if err != nil {
			t.Fatal(err)
		}
		s := verifiedState(hub, "peer_A")
		s.As = "peer_B"
		seedState(t, path, s)
		if out, errs := runPostTool(t, env, "S1", "--as", "peer_B"); out != "" || !strings.Contains(errs, "refused") || h.whoami.Load() != 1 {
			t.Fatalf("out=%q stderr=%q identity requests=%d", out, errs, h.whoami.Load())
		}
	})
}

// A principal without --as reads the inboxes of all its peers. Its stored id says
// nothing about that, so it must never stand in for a recipient.
func TestCodexLegacyHookRefusesUnscopedPrincipal(t *testing.T) {
	var polls atomic.Int32
	env, path := hookFixtureRaw(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/peers/me" {
			_, _ = w.Write([]byte(`{"kind":"principal","principal_id":"prn_A"}`))
			return
		}
		polls.Add(1)
		hookPage(w, []envelope.Event{hookEvent(1, "secret text")}, "e1.1")
	})
	noVecnetProfile(env)
	row := codexRow(t, env, "prn_A", time.Now().Add(time.Hour))
	row.As = "peer_A"
	writeCodexAuthority(t, env, row)
	seedState(t, path, verifiedState(normalizeHub(row.Hub), "prn_A"))
	if out, errs := runPostTool(t, env, "S1"); out != "" || polls.Load() != 0 || !strings.Contains(errs, "refused") {
		t.Fatalf("a peer reserved for Codex was read: out=%q stderr=%q polls=%d", out, errs, polls.Load())
	}
}
