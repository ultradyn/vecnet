package oauth_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/eventlog"
	"github.com/XertroV/vecnet/internal/events"
	"github.com/XertroV/vecnet/internal/mcpdiag"
	"github.com/XertroV/vecnet/internal/mcpserver"
	"github.com/XertroV/vecnet/internal/testhub"
	"github.com/XertroV/vecnet/internal/webhook"
)

// wantLinkNeeded requires that this browser's cookie approves nobody.
func wantLinkNeeded(t *testing.T, b *browser) {
	t.Helper()
	resp, page := b.authorize(b.query(verifierB))
	if resp.StatusCode != http.StatusOK || !strings.Contains(page, `name="link_code"`) || strings.Contains(page, "my-dot") {
		t.Fatalf("authorize: %d\n%s", resp.StatusCode, page)
	}
	if resp, body := b.consent(sealedRequest(t, page), ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("approve without a link code: %d %s", resp.StatusCode, body)
	}
}

// Archiving ends the whole OAuth login: its tokens, a code approved just before,
// and the consent cookie. Unarchiving and enabling bring none of them back.
func TestArchiveEndsOAuthLogin(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	b, peer, old := login(t, env)
	early, late := b.code(verifierB, ""), b.code(verifierB, "")
	if err := env.Hub.SetPeerArchived(ctx, peer, true); err != nil {
		t.Fatal(err)
	}
	wantError(t, b.exchange(early, verifierB), "invalid_grant")
	wantLinkNeeded(t, b)

	if err := env.Hub.SetPeerArchived(ctx, peer, false); err != nil {
		t.Fatal(err)
	}
	if err := env.Hub.SetPeerDisabled(ctx, peer, false); err != nil {
		t.Fatal(err)
	}
	wantError(t, b.exchange(early, verifierB), "invalid_grant")
	wantError(t, b.exchange(late, verifierB), "invalid_grant")
	wantError(t, b.refresh(old.RefreshToken), "invalid_grant")
	if resp, body := discover(t, env, old.AccessToken); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old access token: %d %s", resp.StatusCode, body)
	}
	wantLinkNeeded(t, b)
	// A code that the archive ended was never spent, so this is not reuse.
	var reused int
	if err := env.Hub.DB.QueryRow(`SELECT count(*) FROM audit WHERE action = 'oauth_token_reuse'`).Scan(&reused); err != nil || reused != 0 {
		t.Fatalf("oauth_token_reuse audits = %d, %v", reused, err)
	}

	again := b.exchange(b.code(verifierA, linkCode(t, env, peer)), verifierA)
	if again.status != http.StatusOK {
		t.Fatalf("a new link: %d %s", again.status, again.Error)
	}
	if resp, body := discover(t, env, again.AccessToken); resp.StatusCode != http.StatusOK {
		t.Fatalf("a new link: %d %s", resp.StatusCode, body)
	}
}

// A code is worth no more than the login it stands for: while the peer is
// stopped or is another principal's, it is refused. The refusal leaves it
// unspent, as the stop leaves the tokens.
func TestCodeOfStoppedPeerRefused(t *testing.T) {
	ctx := context.Background()
	for name, stop := range map[string]func(*testing.T, *testhub.Env, string) (undo func() error){
		"disabled": func(t *testing.T, env *testhub.Env, peer string) func() error {
			if err := env.Hub.SetPeerDisabled(ctx, peer, true); err != nil {
				t.Fatal(err)
			}
			return func() error { return env.Hub.SetPeerDisabled(ctx, peer, false) }
		},
		"moved away": func(t *testing.T, env *testhub.Env, peer string) func() error {
			own, err := env.Hub.PeerPrincipal(ctx, peer)
			if err != nil {
				t.Fatal(err)
			}
			prn, _ := env.NewPrincipal("elsewhere")
			if err := env.Hub.MovePeer(ctx, peer, prn); err != nil {
				t.Fatal(err)
			}
			return func() error { return env.Hub.MovePeer(ctx, peer, own) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := testhub.Start(t)
			b, peer, _ := login(t, env)
			code := b.code(verifierB, "")
			undo := stop(t, env, peer)
			wantError(t, b.exchange(code, verifierB), "invalid_grant")
			if err := undo(); err != nil {
				t.Fatal(err)
			}
			if got := b.exchange(code, verifierB); got.status != http.StatusOK {
				t.Fatalf("after the stop ended: %d %s", got.status, got.Error)
			}
		})
	}
}

// pausesLogged counts the events.pause records of subscription id.
func pausesLogged(id string) (n int) {
	for _, r := range mcpdiag.Snapshot(mcpdiag.Filter{}) {
		if r.Kind == "events.pause" && r.Fields["subscription_id"] == id && r.Fields["reason"] == events.PausedCredentialRotated {
			n++
		}
	}
	return n
}

// A link code and an archive cut off whoever held the peer's bearer, and with it
// the callback that bearer chose. The peer's next messages do not go there, not
// even once the peer is back.
func TestOldBearerSubscriptionStops(t *testing.T) {
	ctx := context.Background()
	back := func(t *testing.T, env *testhub.Env, peer string) {
		t.Helper()
		if err := env.Hub.SetPeerArchived(ctx, peer, false); err != nil {
			t.Fatal(err)
		}
		if err := env.Hub.SetPeerDisabled(ctx, peer, false); err != nil {
			t.Fatal(err)
		}
	}
	for name, cut := range map[string]func(*testing.T, *testhub.Env, string){
		"link": func(t *testing.T, env *testhub.Env, peer string) {
			b := newBrowser(t, env)
			if got := b.exchange(b.code(verifierA, linkCode(t, env, peer)), verifierA); got.status != http.StatusOK {
				t.Fatalf("exchange: %d %s", got.status, got.Error)
			}
		},
		"archive": func(t *testing.T, env *testhub.Env, peer string) {
			if err := env.Hub.SetPeerArchived(ctx, peer, true); err != nil {
				t.Fatal(err)
			}
			back(t, env, peer)
		},
		"idle sweep": func(t *testing.T, env *testhub.Env, peer string) {
			old := envelope.FormatTime(env.Now.Now().Add(-72 * time.Hour))
			// The sweep takes sessions only, unless the operator widens it.
			if _, err := env.Hub.DB.Exec(`UPDATE peers SET kind = 'session', last_seen = ?1, enrolled_at = ?1 WHERE peer_id = ?2`, old, peer); err != nil {
				t.Fatal(err)
			}
			if n, err := env.Hub.ArchiveIdlePeers(ctx, env.Now.Now()); err != nil || n != 1 {
				t.Fatalf("sweep archived %d, %v", n, err)
			}
			back(t, env, peer)
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := testhub.Start(t)
			peer, bearer := env.NewPeer("grokbot", "my-dot")
			_, sender := env.NewPeer("session", "sender")
			cb, stopped := testhub.NewCallback(t), testhub.NewCallback(t)
			id := subscribeDot(t, env, bearer, cb)
			byOperator := subscribeDot(t, env, bearer, stopped)
			store := events.NewStore(env.Hub)
			if err := store.Pause(ctx, byOperator); err != nil {
				t.Fatal(err)
			}
			wakeDot(t, env, sender, peer, "before")
			if n := len(cb.Posts()); n != 1 {
				t.Fatalf("before: %d posts, want 1", n)
			}

			cut(t, env, peer)
			wakeDot(t, env, sender, peer, "after")
			if n := len(cb.Posts()); n != 1 {
				t.Fatalf("the old holder's callback got %d posts, want 1", n)
			}
			if sub, err := store.Get(ctx, id); err != nil || sub.PausedReason != events.PausedCredentialRotated {
				t.Fatalf("paused = %q, %v", sub.PausedReason, err)
			}
			if sub, err := store.Get(ctx, byOperator); err != nil || sub.PausedReason != events.PausedOperator {
				t.Fatalf("the operator's own pause = %q, %v", sub.PausedReason, err)
			}
			if n := pausesLogged(id); n != 1 {
				t.Fatalf("events.pause records = %d, want 1", n)
			}
			if n := pausesLogged(byOperator); n != 0 {
				t.Fatalf("events.pause records of the operator's pause = %d, want 0", n)
			}
		})
	}
}

// A subscription that a principal made with its own credential is not the old
// bearer's. It ends because the link moves the peer away, and its reason says so.
func TestLinkLeavesPrincipalSubscription(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	prn, secret := env.NewPrincipal("owner")
	peer, _, err := env.Hub.AddPeer(ctx, "grokbot", "my-dot", prn)
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := env.Hub.AddPeer(ctx, "grokbot", "other", prn)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, id := range []string{peer, other} {
		ids[id] = subscribeAs(t, env, secret, testhub.NewCallback(t), map[string]any{"peer_id": id})
	}
	b := newBrowser(t, env)
	if got := b.exchange(b.code(verifierA, linkCode(t, env, peer)), verifierA); got.status != http.StatusOK {
		t.Fatalf("exchange: %d %s", got.status, got.Error)
	}
	for id, sub := range ids {
		if s, err := events.NewStore(env.Hub).Get(ctx, sub); err != nil || s.PausedReason != "" {
			t.Errorf("the link paused the principal's subscription for %s: %q, %v", id, s.PausedReason, err)
		}
	}
}

type subscribeAnswer struct {
	*http.Response
	body string
}

// subscribeParams are the params of an events/subscribe to cb; cursor "" sends none.
func subscribeParams(cb *testhub.Callback, args map[string]any, secret, cursor string) map[string]any {
	p := map[string]any{
		"name":      events.Name,
		"arguments": args,
		"delivery":  map[string]any{"mode": "webhook", "url": cb.URL, "secret": secret},
	}
	if cursor != "" {
		p["cursor"] = cursor
	}
	return p
}

// letIn sends an events call and returns once the hub has authenticated it:
// the hub asks for the body (100 Continue) only after that. The answer follows.
func letIn(t *testing.T, env *testhub.Env, access, method string, params map[string]any) <-chan subscribeAnswer {
	t.Helper()
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	in := make(chan struct{})
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{Got100Continue: func() { close(in) }})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, env.URL+"/mcp", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", mcpserver.ProtoCurrent)
	req.Header.Set("Authorization", "Bearer "+access)
	req.Header.Set("Expect", "100-continue")
	client := &http.Client{Transport: &http.Transport{ExpectContinueTimeout: time.Minute, DisableKeepAlives: true}}
	answer := make(chan subscribeAnswer, 1)
	go func() {
		defer close(answer)
		resp, err := client.Do(req)
		if err != nil {
			t.Errorf("%s: %v", method, err)
			return
		}
		defer resp.Body.Close()
		out, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Errorf("%s: %v", method, err)
			return
		}
		answer <- subscribeAnswer{resp, string(out)}
	}()
	select {
	case <-in:
	case <-time.After(time.Minute):
		t.Fatalf("the hub did not let the %s in", method)
	}
	return answer
}

// A subscribe waits for its callback, and longer behind another one for the same
// callback. If the credential that asked ends meanwhile, the subscribe ends with
// it: 401, as the next request gets, and nothing goes to that callback. An
// unsubscribe waits behind it too, and deletes nothing then.
func TestSubscribeInFlightEndsWithItsCredential(t *testing.T) {
	ctx := context.Background()
	admin := func(t *testing.T, env *testhub.Env, path string) {
		t.Helper()
		if resp, body := env.Do(env.OperatorSecret, "POST", "/v1/admin/"+path, nil); resp.StatusCode >= 300 {
			t.Fatalf("%s: %d %s", path, resp.StatusCode, body)
		}
	}
	bearer := func(t *testing.T, env *testhub.Env) (string, string) { return env.NewPeer("grokbot", "my-dot") }
	oauth := func(t *testing.T, env *testhub.Env) (string, string) {
		_, peer, got := login(t, env)
		return peer, got.AccessToken
	}
	principal := func(t *testing.T, env *testhub.Env) (string, string) {
		prn, secret := env.NewPrincipal("owner")
		peer, _, err := env.Hub.AddPeer(ctx, "grokbot", "my-dot", prn)
		if err != nil {
			t.Fatal(err)
		}
		return peer, secret
	}
	link := func(t *testing.T, env *testhub.Env, peer string) {
		b := newBrowser(t, env)
		if got := b.exchange(b.code(verifierA, linkCode(t, env, peer)), verifierA); got.status != http.StatusOK {
			t.Fatalf("exchange: %d %s", got.status, got.Error)
		}
	}
	archive := func(t *testing.T, env *testhub.Env, peer string) {
		for _, action := range []string{"archive", "unarchive", "enable"} {
			admin(t, env, "peers/"+peer+"/"+action)
		}
	}
	for name, tc := range map[string]struct {
		start func(*testing.T, *testhub.Env) (peer, access string)
		cut   func(*testing.T, *testhub.Env, string)
	}{
		"bearer, link":    {bearer, link},
		"bearer, archive": {bearer, archive},
		"bearer, rotate": {bearer, func(t *testing.T, env *testhub.Env, peer string) {
			admin(t, env, "peers/"+peer+"/rotate")
		}},
		"principal, rotate": {principal, func(t *testing.T, env *testhub.Env, peer string) {
			prn, err := env.Hub.PeerPrincipal(ctx, peer)
			if err != nil {
				t.Fatal(err)
			}
			admin(t, env, "principals/"+prn+"/rotate")
		}},
		"OAuth login, link":    {oauth, link},
		"OAuth login, archive": {oauth, archive},
	} {
		// The credential has subscriptions at the callback already, or these are
		// its first.
		for _, refresh := range []bool{false, true} {
			t.Run(name+map[bool]string{false: ", new", true: ", refresh"}[refresh], func(t *testing.T) {
				env := testhub.Start(t)
				store := events.NewStore(env.Hub)
				peer, access := tc.start(t, env)
				_, sender := env.NewPeer("session", "sender")
				cb := testhub.NewCallback(t)
				one, two := map[string]any{"peer_id": peer}, map[string]any{"peer_id": peer, "types": []string{"delivery"}}
				secret, cursor := webhook.NewSecret(), ""
				if refresh {
					for _, args := range []map[string]any{one, two} {
						if resp, body := mcp(t, env, access, "events/subscribe", subscribeParams(cb, args, secret, "")); resp.StatusCode != http.StatusOK || strings.Contains(body, `"error"`) {
							t.Fatalf("subscribe: %d %s", resp.StatusCode, body)
						}
					}
					cursor = "head"
				}
				before := map[string]eventlog.Cursor{}
				had, err := store.Active(ctx, env.Now.Now())
				if err != nil {
					t.Fatal(err)
				}
				for _, s := range had {
					before[s.ID] = s.Cursor
				}
				// Not pushed yet: the head is past where the subscriptions stand.
				if resp, body := env.Do(sender, "POST", "/v1/messages", map[string]any{
					"idempotency_key": "unread", "priority": "wake", "recipients": []string{peer}, "content": map[string]any{"text": "unread"},
				}); resp.StatusCode != http.StatusAccepted {
					t.Fatalf("send: %d %s", resp.StatusCode, body)
				}
				held, release := make(chan struct{}), make(chan struct{})
				var first, last sync.Once
				answerAll := func() { last.Do(func() { close(release) }) }
				t.Cleanup(answerAll)
				cb.OnChallenge(func(challenge string, w http.ResponseWriter, _ *http.Request) {
					first.Do(func() { close(held) })
					<-release
					_ = json.NewEncoder(w).Encode(map[string]string{"challenge": challenge})
				})
				// The new secret asks for a challenge; the old one would need none.
				challenged := letIn(t, env, access, "events/subscribe", subscribeParams(cb, one, webhook.NewSecret(), cursor))
				select {
				case <-held:
				case <-time.After(time.Minute):
					t.Fatal("no challenge")
				}
				waiting := map[string]<-chan subscribeAnswer{
					"challenged subscribe": challenged,
					"queued subscribe":     letIn(t, env, access, "events/subscribe", subscribeParams(cb, two, secret, "")),
					"queued unsubscribe": letIn(t, env, access, "events/unsubscribe", map[string]any{
						"name": events.Name, "arguments": two, "delivery": map[string]any{"mode": "webhook", "url": cb.URL},
					}),
				}

				tc.cut(t, env, peer)
				answerAll()
				for which, answer := range waiting {
					resp, ok := <-answer
					if !ok {
						continue // reported
					}
					if which == "queued subscribe" && strings.Contains(resp.body, `"not_linked"`) {
						continue // the login ended before the hub looked up its peer
					}
					if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(resp.Header.Get("WWW-Authenticate"), "resource_metadata=") {
						t.Errorf("%s: %d %s; want the 401 of the next request", which, resp.StatusCode, resp.body)
					}
				}
				subs, err := store.Active(ctx, env.Now.Now())
				if err != nil {
					t.Fatal(err)
				}
				if len(subs) != len(before) {
					t.Errorf("%d subscriptions, want the %d from before", len(subs), len(before))
				}
				for _, s := range subs {
					if s.Cursor != before[s.ID] {
						t.Errorf("cursor = %s, want %s: the next holder would miss a message", s.Cursor, before[s.ID])
					}
				}
				wakeDot(t, env, sender, peer, "after")
				if n := len(cb.Posts()); n != 0 {
					t.Errorf("the old holder's callback got %d posts, want 0", n)
				}
				for id := range before {
					// An unverified one gets no pushes until a challenge passes.
					if s, err := store.Get(ctx, id); err != nil || (s.Verified && s.PausedReason == "") {
						t.Errorf("subscription %s still stands: %v", id, err)
					}
				}
			})
		}
	}
}
