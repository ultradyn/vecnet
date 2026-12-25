package oauth_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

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
