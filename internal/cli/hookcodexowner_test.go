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
