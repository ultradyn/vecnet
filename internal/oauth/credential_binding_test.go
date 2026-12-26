package oauth_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/oauth"
	"github.com/XertroV/vecnet/internal/testhub"
)

// Exercise the real authenticator with an access token minted by the OAuth
// flow: MCP handlers pass Caller alone into the hub transfer boundary.
func TestTokenAuthCarriesTypedCredentialBinding(t *testing.T) {
	env := testhub.Start(t)
	b, peer, tokens := login(t, env)
	req, err := http.NewRequest(http.MethodPost, env.URL+"/mcp", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tokens.AccessToken)
	principal, err := (&oauth.TokenAuth{S: env.OAuth}).Authenticate(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	c := principal.Caller
	if c.CredentialID != "" || c.Kind != "principal" || c.PeerID != peer || c.PeerKind != "dot" || c.OAuth == (auth.OAuthCredential{}) {
		t.Fatal("TokenAuth did not carry a distinct OAuth credential into Caller")
	}
	binding := c.OAuth
	if binding.TokenHash != auth.HashSecret(tokens.AccessToken) || binding.TokenHash != principal.OAuth.TokenHash ||
		binding.ClientID != b.client || binding.Resource != env.OAuth.Issuer+"/mcp" ||
		binding.Scope != oauth.AuthorizationScopes || binding.RequiredScope != oauth.Scope ||
		!binding.ExpiresAt.Equal(principal.OAuth.Expires) || c.PrincipalID != principal.OAuth.PrincipalID {
		t.Fatal("Caller lost the authenticated token identity or authorization binding")
	}
	if !auth.OAuthCallerActive(context.Background(), env.Hub.DB, c, env.Now.Now()) {
		t.Fatal("fresh TokenAuth caller failed revalidation")
	}
	// MCP session lookup uses Caller equality on later HTTP requests, and must
	// accept a new authentication of this same token rather than compare pointer
	// allocations. The GET stream regression exercises that lookup end to end.
	repeated, err := (&oauth.TokenAuth{S: env.OAuth}).Authenticate(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if repeated.Caller != c {
		t.Fatal("repeated TokenAuth resolutions must have equal Caller values")
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), binding.TokenHash) || strings.Contains(string(raw), tokens.AccessToken) {
		t.Fatal("serialized Caller exposed OAuth credential identity")
	}
	if _, err := env.Hub.DB.Exec(`UPDATE oauth_tokens SET revoked_at=? WHERE token_hash=?`, envelope.FormatTime(env.Now.Now()), binding.TokenHash); err != nil {
		t.Fatal(err)
	}
	if auth.OAuthCallerActive(context.Background(), env.Hub.DB, c, env.Now.Now()) {
		t.Fatal("Caller revalidation missed OAuth revocation")
	}
}

// Recheck of an access token answers as the next request with it would.
func TestRecheckAccessToken(t *testing.T) {
	ctx := context.Background()
	for name, end := range map[string]func(*testing.T, *testhub.Env, string){
		"stands": nil,
		"expired": func(_ *testing.T, env *testhub.Env, _ string) {
			env.Now.Advance(2 * time.Hour)
		},
		"peer disabled": func(t *testing.T, env *testhub.Env, peer string) {
			if err := env.Hub.SetPeerDisabled(ctx, peer, true); err != nil {
				t.Fatal(err)
			}
		},
		"revoked": func(t *testing.T, env *testhub.Env, _ string) {
			if _, err := env.Hub.DB.Exec(`UPDATE oauth_tokens SET revoked_at='2026-11-01T00:00:00.000Z'`); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := testhub.Start(t)
			_, peer, tokens := login(t, env)
			req, err := http.NewRequest(http.MethodPost, env.URL+"/mcp", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+tokens.AccessToken)
			front := &oauth.TokenAuth{S: env.OAuth}
			p, err := front.Authenticate(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if end != nil {
				end(t, env, peer)
			}
			_, next := front.Authenticate(ctx, req)
			err = env.Hub.DB.Tx(ctx, func(tx *sql.Tx) error { return env.Hub.Auth.Recheck(ctx, tx, p.Caller) })
			for what, err := range map[string]error{"recheck": err, "next request": next} {
				if (err == nil) != (end == nil) || (err != nil && !errors.Is(err, auth.ErrUnauthenticated)) {
					t.Errorf("%s = %v", what, err)
				}
			}
		})
	}
}
