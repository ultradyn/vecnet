package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// All credentials and URLs in this file are synthetic. Tests use RunContext,
// a fresh pinTestEnv profile, and a real local HTTP response. The recording
// transport permits only that source fixture; it never dials a received URL.
// Like the other DefaultTransport fixtures in this package, do not parallelize.
const (
	inviteURLPeer   = "peer_00000000000000000000000047"
	inviteURLPrn    = "prn_00000000000000000000000048"
	inviteURLToken  = "vn_enrol_issue47_SYNTHETIC_ONLY"
	inviteURLSecret = "vn_operator_issue47_SYNTHETIC_ONLY"
	inviteURLExpiry = "2030-01-10T12:00:00.000Z"
	inviteURLCanary = "I47_RECEIVED_URL_CANARY"
	inviteURLPrefix = "/selected-prefix"
)

type inviteURLMode struct {
	name       string
	json, copy bool
}

var inviteURLModes = []inviteURLMode{
	{name: "human"},
	{name: "json", json: true},
	{name: "copy", copy: true},
	{name: "json-copy", json: true, copy: true},
}

type inviteURLPolicy struct {
	name    string
	profile bool
	env     string
}

var inviteURLPolicies = []inviteURLPolicy{
	{name: "no-opt-in"},
	{name: "profile-opt-in", profile: true},
	{name: "environment-opt-in", env: "1"},
}

type inviteURLClipboardMode uint8

const (
	inviteURLClipboardHelper inviteURLClipboardMode = iota
	inviteURLClipboardRefusal
)

type inviteURLResponseFixture struct {
	responseMu sync.Mutex
	received   string
	responseT  *testing.T
	close      func()

	getenv         func(string) string
	hub            string
	config         string
	configBody     string
	clipboard      string
	clipboardCalls string

	issuances, completed, probes, unexpected, destinations atomic.Int32
	pathLookups                                            atomic.Int32
}

func newInviteURLResponseFixture(t *testing.T, verb, received, profileHub string, policy inviteURLPolicy, clipboard inviteURLClipboardMode) *inviteURLResponseFixture {
	t.Helper()
	f := &inviteURLResponseFixture{received: received, responseT: t}
	issuancePath := inviteURLPrefix + "/v1/admin/peers"
	if verb == "reissue" {
		issuancePath += "/" + inviteURLPeer + "/enrol-token"
	}
	source := httptest.NewServer(OwnRequests(t, func(w http.ResponseWriter, r *http.Request) {
		f.responseMu.Lock()
		defer f.responseMu.Unlock()
		t, received := f.responseT, f.received
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == inviteURLPrefix+"/v1/hub/identity" {
			f.probes.Add(1)
			if r.Header.Get("Authorization") != "" || r.Header.Get("X-Vecnet-Client") != "" {
				t.Error("identity preflight carried a credential or client label")
			}
			// Existing best-effort TOFU permits an older hub's identity 404.
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodPost && (r.URL.Path == inviteURLPrefix+"/v1/admin/peers" ||
			r.URL.Path == inviteURLPrefix+"/v1/admin/peers/"+inviteURLPeer+"/enrol-token") {
			f.issuances.Add(1)
		}
		if r.Method != http.MethodPost || r.URL.Path != issuancePath || r.URL.RawQuery != "" {
			f.unexpected.Add(1)
			t.Error("unexpected source request; invitation must not be repaired/retried")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+inviteURLSecret || r.Header.Get("Content-Type") != "application/json" {
			t.Error("issuance did not use the selected synthetic operator profile")
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error("issuance body was not JSON")
		} else if body["enrol_ttl_seconds"] != float64(7200) {
			t.Error("issuance changed the requested token TTL")
		}
		if verb == "create" && (body["kind"] != "session" || body["name"] != "Scout") {
			t.Error("create did not preserve invitation kind/name")
		}
		if verb == "create" {
			w.WriteHeader(http.StatusCreated)
		}
		answer := map[string]any{
			"peer_id": inviteURLPeer, "principal_id": inviteURLPrn,
			"name": "Scout", "name_open": false, "hub_owner": "Fixture Owner",
			"enrol_token": inviteURLToken, "enrol_expires_at": inviteURLExpiry,
		}
		if received != "" {
			answer["hub_url"] = received
		}
		if err := json.NewEncoder(w).Encode(answer); err != nil {
			t.Error("could not complete the synthetic issuance response")
			return
		}
		f.completed.Add(1)
	}))
	closeSource := sync.OnceFunc(source.Close)
	t.Cleanup(closeSource)
	f.hub = source.URL + inviteURLPrefix
	if profileHub == "" {
		profileHub = f.hub
	}
	f.configBody = fmt.Sprintf("[profiles.p]\nhub = %q\nsecret = %q\nallow_insecure_http = %t\n", profileHub, inviteURLSecret, policy.profile)
	var baseEnv func(string) string
	f.config, baseEnv = pinTestEnv(t, f.configBody)
	bin := filepath.Join(filepath.Dir(f.config), "bin")
	if err := cliFixtureMkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	f.clipboard = filepath.Join(filepath.Dir(f.config), "clipboard.txt")
	f.clipboardCalls = filepath.Join(filepath.Dir(f.config), "clipboard-calls.txt")
	// Refusal cases keep an empty private PATH and the same lookup and
	// artifact checks; a premature copy attempt cannot reach a real tool.
	if clipboard != inviteURLClipboardRefusal {
		quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
		// Only shell builtins: this fixture PATH cannot find a real clipboard tool.
		// Invitation blocks end in a newline; read/printf preserves their bytes.
		script := "#!/bin/sh\nprintf 'called\\n' >> " + quote(f.clipboardCalls) + "\n" +
			"while IFS= read -r line; do printf '%s\\n' \"$line\"; done > " + quote(f.clipboard) + "\n"
		tool := "wl-copy"
		if runtime.GOOS == "windows" {
			tool = "clip.exe"
		}
		cliFixtureProgram(t, bin, tool, script, cliFixtureProgramSpec{Kind: "clipboard", Log: f.clipboard, Calls: f.clipboardCalls})
	}
	f.getenv = func(k string) string {
		switch k {
		case "PATH":
			f.pathLookups.Add(1)
			return bin
		case "VECNET_CODEX_AUTO_DELIVERY", "VECNET_LOCAL_MAINTENANCE":
			return "0" // The project inventory runs Git and syncs files for every case.
		case insecureEnv:
			return policy.env
		default:
			return baseEnv(k)
		}
	}
	// No ambient proxy or non-fixture destination is reachable, even if a
	// regression tries to follow/verify the URL supplied in the response.
	wire := &http.Transport{}
	t.Cleanup(wire.CloseIdleConnections)
	previous := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "http" || r.URL.Host != strings.TrimPrefix(source.URL, "http://") {
			f.destinations.Add(1)
			return nil, errors.New("invitation fixture blocked a received destination request")
		}
		return wire.RoundTrip(r)
	})
	f.close = sync.OnceFunc(func() {
		http.DefaultTransport = previous
		wire.CloseIdleConnections()
		closeSource()
	})
	t.Cleanup(f.close)
	return f
}

// Reused refusal fixtures change only the next real response and counters.
// Keep config and clipboard artifacts intact so earlier side effects stay visible.
func (f *inviteURLResponseFixture) prepareResponse(t *testing.T, received string) {
	f.responseMu.Lock()
	defer f.responseMu.Unlock()
	f.responseT, f.received = t, received
	f.issuances.Store(0)
	f.completed.Store(0)
	f.probes.Store(0)
	f.unexpected.Store(0)
	f.destinations.Store(0)
	f.pathLookups.Store(0)
}

func (f *inviteURLResponseFixture) run(verb string, mode inviteURLMode) (int, string, string) {
	args := []string{"--net", "p"}
	if mode.json {
		args = append(args, "--json")
	}
	args = append(args, "peer", "invite")
	if verb == "reissue" {
		args = append(args, inviteURLPeer)
	} else {
		args = append(args, "--name", "Scout")
	}
	args = append(args, "--profile", "issued", "--ttl", "2h")
	if mode.copy {
		args = append(args, "--copy")
	}
	var out, errs bytes.Buffer
	code := RunContext(context.Background(), args, strings.NewReader(""), &out, &errs, f.getenv)
	// Reading the response can finish before the handler increments completed.
	// Join that handler before checking or resetting per-case counters.
	f.responseMu.Lock()
	f.responseMu.Unlock()
	return code, out.String(), errs.String()
}

func (f *inviteURLResponseFixture) checkRequests(t *testing.T, want int32) {
	t.Helper()
	if f.issuances.Load() != want || f.completed.Load() != want {
		t.Errorf("issuance requests/completed responses = %d/%d, want %d/%d (identity probes counted separately: %d)",
			f.issuances.Load(), f.completed.Load(), want, want, f.probes.Load())
	}
	if f.destinations.Load() != 0 || f.unexpected.Load() != 0 {
		t.Errorf("received-destination/unexpected source requests = %d/%d, want 0/0", f.destinations.Load(), f.unexpected.Load())
	}
	if string(pinRead(t, f.config)) != f.configBody {
		t.Error("invitation rewrote the selected synthetic profile")
	}
}

func (f *inviteURLResponseFixture) checkNoCopy(t *testing.T) {
	t.Helper()
	if f.pathLookups.Load() != 0 {
		t.Error("invitation looked up a clipboard tool before refusal or in a no-copy mode")
	}
	for _, path := range []string{f.clipboardCalls, f.clipboard} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Error("clipboard invocation/output artifact exists or could not be checked")
		}
	}
}

// Expected new-behavior RED on the pinned base: received nonempty hub_url is
// rendered/emitted/copied without checkHubURL. This is not a guard unit test.
func TestInviteHubURLResponseRefusesUnsafe(t *testing.T) {
	cases := []struct {
		name, hub  string
		publicHTTP bool
	}{
		{"userinfo-password", "https://alice:" + inviteURLCanary + "@returned.example/vecnet", false},
		{"userinfo-username-only", "https://" + inviteURLCanary + "@returned.example/vecnet", false},
		{"query", "https://returned.example/vecnet?token=" + inviteURLCanary, false},
		{"empty-query", "https://returned.example/" + inviteURLCanary + "?", false},
		{"fragment", "https://returned.example/vecnet#" + inviteURLCanary, false},
		{"empty-fragment", "https://returned.example/" + inviteURLCanary + "#", false},
		{"malformed-authority", "https://returned.example:" + inviteURLCanary + "/vecnet", false},
		{"malformed-ipv6", "https://[2001:db8::" + inviteURLCanary + "/vecnet", false},
		{"opaque", "https:" + inviteURLCanary, false},
		{"relative", inviteURLCanary + "/vecnet", false},
		{"scheme-relative", "//" + inviteURLCanary + ".example/vecnet", false},
		{"invalid-scheme", "ftp://returned.example/" + inviteURLCanary, false},
		{"public-http", "http://returned.example/" + inviteURLCanary, true},
	}
	for _, verb := range []string{"create", "reissue"} {
		for _, policy := range inviteURLPolicies {
			// Finish each fixture before installing another DefaultTransport.
			func() {
				f := newInviteURLResponseFixture(t, verb, "", "", policy, inviteURLClipboardRefusal)
				defer f.close()
				for _, tc := range cases {
					if tc.publicHTTP && policy.name != "no-opt-in" {
						continue // Explicit HTTP opt-ins are preservation controls below.
					}
					for _, mode := range inviteURLModes {
						t.Run(verb+"/"+tc.name+"/"+policy.name+"/"+mode.name, func(t *testing.T) {
							f.prepareResponse(t, tc.hub)
							code, out, errs := f.run(verb, mode)
							// This hub did not tell its URL beforehand, so the token was made.
							done := "the peer was invited (" + inviteURLPeer + ", " + inviteURLPrn + ")"
							if verb == "reissue" {
								done = "a new invitation was issued for " + inviteURLPeer + ", and any earlier one has ended"
							}
							reason := "is not one that an agent can use; start the hub with --public-url set to the URL that agents use"
							if tc.publicHTTP {
								reason = "is plain http with a host outside the local network, which agents refuse because their credential would be sent in the clear; " +
									"start the hub with --public-url set to the URL that agents use, or set " + insecureEnv + "=1 if you mean it (the agent then needs --allow-insecure-http with enrol)"
							}
							again := "`vecnet --net 'p' peer invite '" + inviteURLPeer + "' --ttl '2h' --profile 'issued'` issues a new one for the same peer\n"
							if code != exitUsage || errs != "vecnet: "+done+", but its token is not shown: the hub's public URL "+reason+"; then "+again {
								t.Errorf("want what was done, why there is no invitation and the next command/exit 1; got exit %d, stderr %q", code, errs)
							}
							if out != "" {
								t.Error("refused invitation emitted stdout/JSON/a paste block")
							}
							for _, banned := range []string{tc.hub, inviteURLCanary, inviteURLToken, "You're invited to vecnet", "vecnet enrol"} {
								if strings.Contains(out+errs, banned) {
									t.Error("rejected URL/canary/token/invitation reached output")
								}
							}
							f.checkRequests(t, 1) // Refusal cannot undo or repeat issuance.
							f.checkNoCopy(t)
						})
					}
				}
			}()
		}
	}
}

// A hub that answers for any peer: what was typed is shown on one line, without what a
// terminal would obey.
func TestInviteHubURLRefusalShowsTypedTextClean(t *testing.T) {
	for name, answer := range map[string]map[string]any{
		"bad URL":    {"enrol_expires_at": inviteURLExpiry, "hub_url": "ftp://returned.example"},
		"incomplete": {"hub_url": "https://returned.example"},
	} {
		t.Run(name, func(t *testing.T) { inviteRefusalShowsTypedTextClean(t, answer) })
	}
}

func inviteRefusalShowsTypedTextClean(t *testing.T, answer map[string]any) {
	answer["peer_id"], answer["name"], answer["enrol_token"] = inviteURLPeer, "Scout", inviteURLToken
	srv := httptest.NewServer(OwnRequests(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	defer srv.Close()
	_, env := pinTestEnv(t, fmt.Sprintf("[profiles.p]\nhub = %q\nsecret = %q\n", srv.URL, inviteURLSecret))
	code, out, errs := pinRun(env, "peer", "invite", "peer_\x1b[31m\nx\u202e")
	if code != exitUsage || out != "" || !strings.Contains(errs, "its token is not shown") {
		t.Errorf("%d %q %q", code, out, errs)
	}
	if !strings.Contains(errs, "; for PEER put ") {
		t.Errorf("it does not say what belongs in the place of PEER: %q", errs)
	}
	if strings.ContainsAny(errs, "\x1b\u202e") || strings.Count(errs, "\n") != 1 || strings.Contains(errs, inviteURLToken) {
		t.Errorf("stderr %q", errs)
	}
}

// What the hub answers can be incomplete, and its identity can be missing, empty or slow:
// then only the answer with the token shows that there is no invitation.
func TestInviteIncompleteAnswers(t *testing.T) {
	saved := hubIdentityLimit
	t.Cleanup(func() { hubIdentityLimit = saved })
	hubIdentityLimit = 50 * time.Millisecond
	for _, tc := range []struct{ name, identity, peer, expires, hub, want string }{
		{"identity without a URL", "{}", inviteURLPeer, inviteURLExpiry, "https://returned.example", ""},
		{"no identity", "null", inviteURLPeer, inviteURLExpiry, "https://returned.example", ""},
		{"slow identity", "", inviteURLPeer, inviteURLExpiry, "https://returned.example", ""},
		{"no expiry", "{}", inviteURLPeer, "", "https://returned.example", "the peer was invited (" + inviteURLPeer + "), but its token is not shown: the hub's answer is incomplete; " +
			"`vecnet --net 'p' peer invite '" + inviteURLPeer + "'` issues a new one for the same peer\n"},
		{"no peer and a bad URL", "{}", "wrong", inviteURLExpiry, "ftp://returned.example", "the peer was invited, but its token is not shown: the hub's public URL is not one that an agent can use; " +
			"start the hub with --public-url set to the URL that agents use; then `vecnet --net 'p' peer invite PEER` issues a new one for the same peer; the hub gave no valid id for PEER\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(OwnRequests(t, func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost:
					_ = json.NewEncoder(w).Encode(map[string]any{"peer_id": tc.peer, "name": "Scout", "enrol_token": inviteURLToken, "enrol_expires_at": tc.expires, "hub_url": tc.hub})
				case strings.HasSuffix(r.URL.Path, "/v1/peers/me"):
					_, _ = io.WriteString(w, `{"kind":"operator"}`)
				case tc.identity == "" && !r.URL.Query().Has("challenge"):
					<-r.Context().Done() // The hub never answers.
				default:
					_, _ = io.WriteString(w, tc.identity)
				}
			}))
			defer srv.Close()
			_, env := pinTestEnv(t, fmt.Sprintf("[profiles.p]\nhub = %q\nsecret = %q\n", srv.URL, inviteURLSecret))
			from := time.Now()
			code, out, errs := pinRun(env, "peer", "invite", "--name", "Scout")
			if tc.want == "" && (code != 0 || !strings.Contains(out, "--hub https://returned.example --token - ")) || tc.want != "" && (code != exitUsage || out != "" || errs != "vecnet: "+tc.want) {
				t.Errorf("%d %q %q", code, out, errs)
			}
			if took := time.Since(from); took > 30*time.Second {
				t.Errorf("it took %s", took)
			}
		})
	}
}

// Existing controls: accepted strings, token fields, old-hub fallback and
// JSON's early return before --copy must survive the new response guard.
func TestInviteHubURLResponsePreservesSafeOutput(t *testing.T) {
	cases := []struct {
		name, hub string
		policy    inviteURLPolicy
	}{
		{"https-prefix", "https://returned.example/Vecnet/%2Fexact/", inviteURLPolicies[0]},
		{"https-ipv6-prefix", "https://[2001:db8::7]:8443/Vecnet/%2Fexact/", inviteURLPolicies[0]},
		{"public-http-profile-opt-in", "http://returned.example/Vecnet/%2Fexact/", inviteURLPolicies[1]},
		{"public-http-environment-opt-in", "http://returned.example/Vecnet/%2Fexact/", inviteURLPolicies[2]},
		{"older-hub-empty-fallback", "", inviteURLPolicies[0]},
	}
	for _, verb := range []string{"create", "reissue"} {
		for _, tc := range cases {
			for _, mode := range inviteURLModes {
				t.Run(verb+"/"+tc.name+"/"+mode.name, func(t *testing.T) {
					f := newInviteURLResponseFixture(t, verb, tc.hub, "", tc.policy, inviteURLClipboardHelper)
					code, out, errs := f.run(verb, mode)
					if code != exitOK {
						t.Errorf("safe response failed: exit %d, stderr %q", code, errs)
					}
					wantHub, block := tc.hub, out
					if wantHub == "" {
						wantHub = f.hub
					}
					if mode.json {
						var result struct {
							PeerID         string `json:"peer_id"`
							PrincipalID    string `json:"principal_id"`
							HubURL         string `json:"hub_url"`
							EnrolToken     string `json:"enrol_token"`
							EnrolExpiresAt string `json:"enrol_expires_at"`
							Profile        string `json:"profile"`
							Invite         string `json:"invite"`
						}
						if err := json.Unmarshal([]byte(out), &result); err != nil {
							t.Errorf("safe response did not emit one complete JSON object: %v", err)
						}
						if result.HubURL != wantHub || result.EnrolToken != inviteURLToken || result.EnrolExpiresAt != inviteURLExpiry ||
							result.PeerID != inviteURLPeer || result.PrincipalID != inviteURLPrn || result.Profile != "issued" {
							t.Error("JSON changed accepted hub URL bytes or issuance/token fields")
						}
						block = result.Invite
						if errs != "" {
							t.Errorf("JSON mode printed a human/copy diagnostic: %q", errs)
						}
					} else if !strings.Contains(errs, "invited peer "+inviteURLPeer+" (profile issued); the token works once and expires "+inviteURLExpiry+"\n") {
						t.Error("human output lost the issuance/expiry summary")
					}
					if !strings.Contains(block, "--hub "+wantHub+" --token - --profile issued\n") ||
						strings.Count(block, "printf %s '"+inviteURLToken+"'") != 1 || !strings.HasSuffix(block, "\n") {
						t.Error("paste block changed the exact accepted hub or one-time token command")
					}
					if mode.copy && !mode.json {
						if got := f.pathLookups.Load(); got != 1 {
							t.Errorf("--copy clipboard PATH lookups = %d, want 1", got)
						}
						// Read independently so a missing artifact does not mask the
						// subprocess diagnostic or later request/output checks.
						if got, err := os.ReadFile(f.clipboardCalls); err != nil || string(got) != "called\n" {
							t.Errorf("--copy did not invoke the fixture exactly once: call log %q, error %v", got, err)
						}
						if got, err := os.ReadFile(f.clipboard); err != nil || string(got) != block {
							t.Errorf("--copy did not send the full paste block to the fixture: %v", err)
						}
						tool := "wl-copy"
						if runtime.GOOS == "windows" {
							tool = "clip.exe"
						}
						if !strings.Contains(errs, "copied to the clipboard ("+tool+")\n") {
							t.Errorf("--copy did not report the fixture clipboard tool: stderr %q", errs)
						}
					} else {
						f.checkNoCopy(t) // Includes --json --copy: no lookup or invocation.
					}
					f.checkRequests(t, 1)
				})
			}
		}
	}
}

// With an unchanged selected profile, an unsafe fallback is unreachable
// after issuance: connect/useStoredHub rejects it first. This control proves
// that earlier public boundary, not post-response fallback validation; do not
// bypass it by injecting an app/client or mutating config during a response.
func TestInviteHubURLResponseUnsafeFallbackStopsBeforeIssuance(t *testing.T) {
	for _, hub := range []struct{ name, url string }{
		{"userinfo", "https://" + inviteURLCanary + "@returned.example/vecnet"},
		{"public-http", "http://returned.example/" + inviteURLCanary},
	} {
		for _, verb := range []string{"create", "reissue"} {
			for _, mode := range inviteURLModes {
				t.Run(verb+"/"+hub.name+"/"+mode.name, func(t *testing.T) {
					f := newInviteURLResponseFixture(t, verb, "", hub.url, inviteURLPolicies[0], inviteURLClipboardHelper)
					code, out, errs := f.run(verb, mode)
					if code != exitUsage || out != "" || !strings.Contains(errs, "profile \"p\" is unusable; edit the config:") {
						t.Errorf("want earlier selected-profile refusal, got exit %d, stdout %q, stderr %q", code, out, errs)
					}
					if strings.Contains(out+errs, inviteURLCanary) || strings.Contains(out+errs, inviteURLToken) {
						t.Error("earlier fallback/profile refusal exposed URL or token bytes")
					}
					if f.probes.Load() != 0 {
						t.Error("unsafe selected profile attempted identity preflight")
					}
					f.checkRequests(t, 0)
					f.checkNoCopy(t)
				})
			}
		}
	}
}
