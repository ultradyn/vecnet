package oauth_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/events"
	"github.com/XertroV/vecnet/internal/mcpdiag"
	"github.com/XertroV/vecnet/internal/testhub"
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
