package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/XertroV/vecnet/internal/envelope"
)

// identityHub is a fake hub whose GET /v1/peers/me answers peer, and whose
// event stream is scripted by the after= value of each poll.
type identityHub struct {
	peer   atomic.Value // string
	whoami atomic.Int32
	pages  map[string][]envelope.Event // after= -> events
	next   map[string]string           // after= -> next_cursor
}

func newIdentityHub(peer string) *identityHub {
	h := &identityHub{pages: map[string][]envelope.Event{}, next: map[string]string{}}
	h.peer.Store(peer)
	return h
}

func (h *identityHub) serve(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/v1/peers/me":
		h.whoami.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]string{"kind": "peer", "peer_id": h.peer.Load().(string)})
	case "/v1/events":
		after := r.URL.Query().Get("after")
		hookPage(w, h.pages[after], h.next[after])
	default:
		http.NotFound(w, r)
	}
}

// identityFixture serves h for profile p (secret vn_peer_test) and returns
// the env, p's state path and the hub's normalized URL.
func identityFixture(t *testing.T, h *identityHub) (map[string]string, string, string) {
	t.Helper()
	env, path := hookFixtureRaw(t, h.serve)
	conf, err := os.ReadFile(env["VECNET_CONFIG"])
	if err != nil {
		t.Fatal(err)
	}
	hub := regexp.MustCompile(`hub = "([^"]+)"`).FindSubmatch(conf)
	return env, path, normalizeHub(string(hub[1]))
}

func seedState(t *testing.T, path string, s hookState) {
	t.Helper()
	if err := (stateFile{path}).update(context.Background(), func(cur *hookState) error { *cur = s; return nil }); err != nil {
		t.Fatal(err)
	}
}

// A state bound to another hub or another peer must not leak its cursor or
// shown ids into this identity's stream: the hook takes the first-run path.
func TestHookStateIdentityMismatchResets(t *testing.T) {
	for _, tc := range []struct{ name, hub, caller string }{
		{"different hub", "http://old-hub.example:8080", "peer_A"},
		{"different peer", "", "peer_OLD"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newIdentityHub("peer_A")
			h.pages["head"], h.next["head"] = nil, "e1.100"
			h.pages[""], h.next[""] = []envelope.Event{hookEvent(1, "backlog one"), hookEvent(2, "backlog two")}, "e1.100"
			h.pages["e1.5"], h.next["e1.5"] = []envelope.Event{hookEvent(6, "old stream event")}, "e1.6"
			env, path, hub := identityFixture(t, h)
			stateHub := tc.hub
			if stateHub == "" {
				stateHub = hub
			}
			// A different credential: re-pointing a profile changes its secret.
			seedState(t, path, hookState{Hub: stateHub, Caller: tc.caller, Cred: "0123456789abcdef", PollCursor: "e1.5", Shown: []string{"dly_9", "dly_1"}})
			out, _ := runHook(t, env, "--event", "user-prompt")
			ctx := contextOf(t, out)
			if strings.Contains(ctx, "old stream event") || !strings.Contains(ctx, "2 unacked deliveries waiting") {
				t.Fatalf("mismatch did not take the first-run path: %q", ctx)
			}
			s := readHookState(t, path)
			want := hookState{Hub: hub, Caller: "peer_A", Cred: hookCredential("vn_peer_test"), PollCursor: "e1.100"}
			if s.Hub != want.Hub || s.Caller != want.Caller || s.Cred != want.Cred || s.As != "" || s.PollCursor != want.PollCursor || len(s.Shown) != 0 {
				t.Fatalf("state not rebound: %+v, want %+v", s, want)
			}
		})
	}
}

// Rotating the same peer's credential keeps its stream position.
func TestHookStateCredentialRotationKeeps(t *testing.T) {
	h := newIdentityHub("peer_A")
	h.pages["e1.5"], h.next["e1.5"] = []envelope.Event{hookEvent(6, "after rotation")}, "e1.6"
	env, path, hub := identityFixture(t, h)
	seedState(t, path, hookState{Hub: hub, Caller: "peer_A", Cred: "0123456789abcdef", PollCursor: "e1.5", Shown: []string{"dly_9"}, Displayed: []string{"dly_9"}})
	out, _ := runHook(t, env, "--event", "user-prompt")
	if ctx := contextOf(t, out); !strings.Contains(ctx, "after rotation") {
		t.Fatalf("rotation lost the stream: %q", ctx)
	}
	s := readHookState(t, path)
	if s.Caller != "peer_A" || s.Cred != hookCredential("vn_peer_test") || s.PollCursor != "e1.6" || !reflect.DeepEqual(s.Shown, []string{"dly_9", "dly_6"}) {
		t.Fatalf("rotation state=%+v", s)
	}
	if h.whoami.Load() != 1 {
		t.Fatalf("whoami calls=%d, want 1 after a credential change", h.whoami.Load())
	}
	// An unchanged binding is trusted without asking the hub again.
	runHook(t, env, "--event", "user-prompt")
	if h.whoami.Load() != 1 {
		t.Fatalf("whoami calls=%d, want no call for an unchanged binding", h.whoami.Load())
	}
}

// A run whose caller the hub cannot confirm shows no message, because it
// could not record proof of having shown it: an unproved id stops every later
// run. The next verified run shows the message instead.
func TestHookUnverifiedCallerClaimsNothing(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state func(hub string) hookState
	}{
		{"no caller recorded", func(hub string) hookState { return hookState{Hub: hub, PollCursor: "e1.0"} }},
		{"credential rotated", func(hub string) hookState {
			return hookState{Hub: hub, Caller: "peer_A", Cred: "0123456789abcdef", PollCursor: "e1.0"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newIdentityHub("peer_A")
			h.pages["e1.0"], h.next["e1.0"] = []envelope.Event{hookEvent(1, "first message")}, "e1.1"
			h.pages["e1.1"], h.next["e1.1"] = []envelope.Event{hookEvent(2, "second message")}, "e1.2"
			var down atomic.Bool
			down.Store(true)
			env, path := hookFixtureRaw(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/peers/me" && down.Load() {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				h.serve(w, r)
			})
			cfg, err := loadConfig(env["VECNET_CONFIG"])
			if err != nil {
				t.Fatal(err)
			}
			seedState(t, path, tc.state(normalizeHub(cfg.Profiles["p"].Hub)))
			out, errs := runHook(t, env, "--event", "user-prompt")
			if s := readHookState(t, path); out != "" || len(s.Shown) != 0 || s.PollCursor != "e1.0" || !strings.Contains(errs, "could not confirm") {
				t.Fatalf("unverified run: out=%q stderr=%q state=%+v", out, errs, s)
			}
			down.Store(false)
			for _, want := range []string{"first message", "second message"} {
				if out, errs := runHook(t, env, "--event", "user-prompt"); out == "" || !strings.Contains(contextOf(t, out), want) {
					t.Fatalf("healthy hub: out=%q stderr=%q, want %q", out, errs, want)
				}
			}
		})
	}
}

// A state an earlier version left with an unproved id names the way out on
// stderr, and saves the caller it verified: without that, inbox and the
// monitor cannot record the missing proof.
func TestHookUnprovedReservationNamesRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, caller, cred string
		inbox              []string
	}{
		{"no caller recorded", "", "", []string{"inbox"}},
		{"credential rotated", "peer_A", "0123456789abcdef", []string{"inbox"}},
		{"already acked", "", "", []string{"inbox", "--since", "e1.0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newIdentityHub("peer_A")
			from := ""
			if len(tc.inbox) > 1 {
				from = tc.inbox[2]
			}
			h.pages[from], h.next[from] = []envelope.Event{hookEvent(1, "printed without proof"), hookEvent(2, "waiting message")}, "e1.2"
			h.pages["e1.1"], h.next["e1.1"] = []envelope.Event{hookEvent(2, "waiting message"), hookEvent(3, "newer message")}, "e1.3"
			env, path, hub := identityFixture(t, h)
			seedState(t, path, hookState{Hub: hub, Caller: tc.caller, Cred: tc.cred, PollCursor: "e1.1", Shown: []string{"dly_1"}})
			out, errs := runHook(t, env, "--event", "user-prompt")
			s := readHookState(t, path)
			if out != "" || s.PollCursor != "e1.1" || !reflect.DeepEqual(s.Shown, []string{"dly_1"}) || len(s.Displayed) != 0 {
				t.Fatalf("unproved reservation was consumed: out=%q state=%+v", out, s)
			}
			if s.Caller != "peer_A" || s.Cred != hookCredential("vn_peer_test") {
				t.Fatalf("verified caller not saved: %+v", s)
			}
			if !strings.Contains(errs, "dly_1") || !strings.Contains(errs, "`vecnet --net p inbox`") || strings.Count(errs, "\n") != 1 {
				t.Fatalf("stderr=%q, want one line naming the delivery and the command", errs)
			}
			var inbox bytes.Buffer
			if code, errs := runDisplayInbox(t, env, &inbox, tc.inbox...); code != 0 || !strings.Contains(inbox.String(), "printed without proof") {
				t.Fatalf("inbox exit=%d out=%q stderr=%q", code, inbox.String(), errs)
			}
			out, errs = runHook(t, env, "--event", "user-prompt")
			if out == "" || !strings.Contains(contextOf(t, out), "newer message") || errs != "" {
				t.Fatalf("hook still stopped after the inbox read: out=%q stderr=%q", out, errs)
			}
		})
	}
}

// One inbox call prints at most 500 events, so the recovery the hook names
// must reach a delivery further back than that, whether it is acked or not.
func TestHookUnprovedReservationFarBack(t *testing.T) {
	const events, lost = 1200, 900
	for _, tc := range []struct {
		name  string
		acked int
		first []string // the reader's first command after inbox alone
	}{
		{"unacked", 0, []string{"inbox"}},
		{"already acked", events, []string{"inbox", "--since", "e1.0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, path := hookFixture(t, func(w http.ResponseWriter, r *http.Request) {
				after := tc.acked
				if raw := r.URL.Query().Get("after"); raw != "" {
					if _, err := fmt.Sscanf(raw, "e1.%d", &after); err != nil {
						t.Error(err)
					}
				}
				var page []envelope.Event
				for n := after + 1; n <= events+1 && len(page) < hookPageLimit; n++ {
					ev := envelope.Event{Cursor: fmt.Sprintf("e1.%d", n), Type: "presence", Data: []byte(`{}`)}
					if n == lost {
						ev = hookEvent(n, "printed without proof")
					} else if n == events+1 {
						ev = hookEvent(n, "waiting message")
					}
					page = append(page, ev)
				}
				hookPage(w, page, fmt.Sprintf("e1.%d", after+len(page)))
			})
			id := fmt.Sprintf("dly_%d", lost)
			seedHook(t, path, fmt.Sprintf("e1.%d", events), id)
			_, errs := runHook(t, env, "--event", "user-prompt")
			for _, want := range []string{id, "`vecnet --net p inbox`", "`vecnet --net p inbox --since e1.0`", "at most 500 events", "--since <the last cursor printed>"} {
				if !strings.Contains(errs, want) {
					t.Fatalf("stderr=%q lacks %q", errs, want)
				}
			}
			for args, calls := tc.first, 1; ; calls++ {
				var inbox bytes.Buffer
				if code, errs := runDisplayInbox(t, env, &inbox, args...); code != 0 {
					t.Fatalf("%v: exit=%d stderr=%q", args, code, errs)
				}
				if strings.Contains(inbox.String(), id) {
					if calls < 2 {
						t.Fatal("one call reached the delivery: the case proves nothing")
					}
					break
				}
				if calls == 5 {
					t.Fatalf("%s not reached in %d calls", id, calls)
				}
				lines := strings.Split(strings.TrimSpace(inbox.String()), "\n")
				last, _, _ := strings.Cut(lines[len(lines)-1], " ")
				args = []string{"inbox", "--since", last}
			}
			if out, errs := runHook(t, env, "--event", "user-prompt"); out == "" || !strings.Contains(contextOf(t, out), "waiting message") || errs != "" {
				t.Fatalf("still paused: out=%q stderr=%q", out, errs)
			}
		})
	}
}

// A legacy reservation is not proof. After explicit verified display proof,
// the hook keeps its predecessor and bootstraps legitimate subsequent output.
func TestHookStateLegacyReservationDefersUntilProof(t *testing.T) {
	h := newIdentityHub("peer_A")
	h.pages["e1.5"], h.next["e1.5"] = []envelope.Event{hookEvent(9, "already shown"), hookEvent(6, "legacy continues")}, "e1.6"
	env, path, hub := identityFixture(t, h)
	seedHook(t, path, "e1.5", "dly_9")
	out, _ := runHook(t, env, "--event", "user-prompt")
	if out != "" || readHookState(t, path).PollCursor != "e1.5" {
		t.Fatal("legacy reservation was silently consumed")
	}
	if err := (stateFile{path}).update(t.Context(), func(s *hookState) error {
		s.bind(hookIdentity{Hub: hub, Caller: "peer_A", Cred: hookCredential("vn_peer_test")})
		s.recordDisplay("dly_9")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	out, _ = runHook(t, env, "--event", "user-prompt")
	ctx := contextOf(t, out)
	if !strings.Contains(ctx, "legacy continues") || strings.Contains(ctx, "already shown") {
		t.Fatalf("legacy state not continued: %q", ctx)
	}
	s := readHookState(t, path)
	if s.Hub != hub || s.Caller != "peer_A" || s.Cred != hookCredential("vn_peer_test") || s.PollCursor != "e1.6" || !reflect.DeepEqual(s.Shown, []string{"dly_9", "dly_6"}) {
		t.Fatalf("legacy state=%+v", s)
	}
}

// Every model-visible command names the profile (and --as), so an agent on a
// non-default profile never acts as the default identity.
func TestHookHintsQualifiedWithProfile(t *testing.T) {
	h := newIdentityHub("peer_A")
	h.pages["head"], h.next["head"] = nil, "e1.10"
	h.pages[""], h.next[""] = []envelope.Event{hookEvent(1, "backlog")}, "e1.10"
	events := make([]envelope.Event, 12)
	for i := range events {
		events[i] = hookEvent(11+i, "new")
	}
	h.pages["e1.10"], h.next["e1.10"] = events, "e1.22"
	env, _, _ := identityFixture(t, h)
	env["VECNET_PROFILE"] = "q" // a session launched as q (a mismatch would silence the hook)
	run := func(env map[string]string) string {
		t.Helper()
		out, _ := runHookFormatting(t, env, "--as", "peer_1", "hook", "--profile", "q", "--event", "user-prompt")
		return contextOf(t, out)
	}
	const cmd = "vecnet --net q --as peer_1 "
	bare := regexp.MustCompile(`vecnet (reply|ack|inbox)`)
	check := func(ctx string, wants ...string) {
		t.Helper()
		for _, want := range wants {
			if !strings.Contains(ctx, want) {
				t.Fatalf("missing %q in %q", want, ctx)
			}
		}
		if bare.MatchString(ctx) {
			t.Fatalf("unqualified command hint in %q", ctx)
		}
		if !strings.Contains(ctx, "VECNET_CONFIG (v.toml)") || strings.Contains(ctx, filepath.Dir(env["VECNET_CONFIG"])) {
			t.Fatalf("config clause must name only the basename: %q", ctx)
		}
	}
	check(run(env), "`"+cmd+"inbox`")
	check(run(env), cmd+`reply <msg> "text"`, cmd+"ack <cursor>", "or run "+cmd+"inbox)")

	// Without an explicit VECNET_CONFIG there is no config clause.
	xdg := filepath.Join(t.TempDir(), "xdg")
	conf, err := os.ReadFile(env["VECNET_CONFIG"])
	if err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureMkdirAll(filepath.Join(xdg, "vecnet"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cliFixtureWriteFile(filepath.Join(xdg, "vecnet", "config.toml"), conf, 0o600); err != nil {
		t.Fatal(err)
	}
	plain := map[string]string{"XDG_CONFIG_HOME": xdg, "XDG_CACHE_HOME": env["XDG_CACHE_HOME"], "HOME": env["HOME"]}
	if ctx := run(plain); strings.Contains(ctx, "VECNET_CONFIG") || !strings.Contains(ctx, "`"+cmd+"inbox`") {
		t.Fatalf("implicit config: %q", ctx)
	}
}
