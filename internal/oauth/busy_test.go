package oauth_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/testhub"
)

// A registration that cannot start its write says when to try again, in the
// error body that an OAuth client reads (RFC 7591 §3.2.2).
func TestRegisterOnABusyDatabase(t *testing.T) {
	env := testhub.Start(t)
	register(t, env, chatgptRedirect)
	metadata := map[string]any{"redirect_uris": []string{chatgptRedirect}}
	release := env.LockElsewhere(t)
	resp, raw := env.Do("", "POST", "/oauth/register", metadata)
	var body map[string]string // every member is a string, unlike in the hub's own error body
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode: %v; %s", err, raw)
	}
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") != "1" || resp.Header.Get("Cache-Control") != "no-store" ||
		body["error"] != "temporarily_unavailable" || !strings.HasPrefix(body["error_description"], "storage_busy: ") {
		t.Errorf("answer = %d, Retry-After %q, %s", resp.StatusCode, resp.Header.Get("Retry-After"), raw)
	}
	if strings.Contains(string(raw), "SQLITE") {
		t.Errorf("the answer quotes the database: %s", raw)
	}
	release()
	if resp, raw := env.Do("", "POST", "/oauth/register", metadata); resp.StatusCode != http.StatusCreated {
		t.Errorf("after the lock: %d %s", resp.StatusCode, raw)
	}
}

// oauthLogs collects what the hub logs until the test ends.
func oauthLogs(t *testing.T) *oauthLogBuffer {
	t.Helper()
	logs := &oauthLogBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs
}

// wantLogged requires a log line with cause, and none of secrets in any line.
func wantLogged(t *testing.T, logs *oauthLogBuffer, cause string, secrets ...string) {
	t.Helper()
	got := logs.String()
	if !strings.Contains(got, cause) {
		t.Errorf("the log does not say %q: %s", cause, got)
	}
	for _, s := range secrets {
		if s != "" && strings.Contains(got, s) {
			t.Errorf("the log holds a secret or a URL: %s", got)
		}
	}
}

// A token request that cannot start its write says when to try again, and leaves
// the code or refresh token good for that.
func TestTokenOnABusyDatabase(t *testing.T) {
	env := testhub.Start(t)
	b, _, old := login(t, env)
	code := b.code(verifierB, "")
	for name, tc := range map[string]struct {
		ask    func() tokens
		secret string
	}{
		"code":    {func() tokens { return b.exchange(code, verifierB) }, code},
		"refresh": {func() tokens { return b.refresh(old.RefreshToken) }, old.RefreshToken},
	} {
		t.Run(name, func(t *testing.T) {
			logs := oauthLogs(t)
			release := env.LockElsewhere(t)
			got := tc.ask()
			if got.status != http.StatusServiceUnavailable || got.header.Get("Retry-After") != "1" || got.header.Get("Cache-Control") != "no-store" ||
				got.Error != "temporarily_unavailable" || !strings.HasPrefix(got.Description, "storage_busy: ") || strings.Contains(got.Description, "SQLITE") {
				t.Errorf("answer = %d, Retry-After %q, %q %q", got.status, got.header.Get("Retry-After"), got.Error, got.Description)
			}
			wantLogged(t, logs, "the database is busy", tc.secret, verifierB, env.URL)
			release()
			if got := tc.ask(); got.status != http.StatusOK || got.AccessToken == "" {
				t.Errorf("the same request after the lock: %d %s %s", got.status, got.Error, got.Description)
			}
		})
	}
}

// The pages ask to try again too, and a link code stays unspent.
func TestAuthorizeOnABusyDatabase(t *testing.T) {
	env := testhub.Start(t)
	b := newBrowser(t, env)
	link := linkCode(t, env, newDot(t, env, "my-dot"))
	_, page := b.authorize(b.query(verifierA))
	form := sealedRequest(t, page)
	busy := func(t *testing.T, resp *http.Response, page string) {
		t.Helper()
		if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" || resp.Header.Get("Cache-Control") != "no-store" ||
			!strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") || !strings.Contains(page, "Try again") || strings.Contains(page, "SQLITE") {
			t.Errorf("answer = %d, Retry-After %q\n%s", resp.StatusCode, resp.Header.Get("Retry-After"), page)
		}
	}

	t.Run("approve", func(t *testing.T) {
		logs := oauthLogs(t)
		release := env.LockElsewhere(t)
		resp, page := b.consent(form, link)
		busy(t, resp, page)
		wantLogged(t, logs, "the database is busy", link, form, chatgptRedirect)
		release()
		if resp, page := b.consent(form, link); resp.StatusCode != http.StatusFound || !strings.Contains(resp.Header.Get("Location"), "code=") {
			t.Errorf("the same form after the lock: %d\n%s", resp.StatusCode, page)
		}
	})
	t.Run("new client", func(t *testing.T) {
		docs := map[string]string{}
		srv, _ := cimdServer(t, env, docs)
		id := srv.URL + "/client.json"
		docs["/client.json"] = `{"client_id":"` + id + `","redirect_uris":["` + chatgptRedirect + `"]}`
		b := &browser{t: t, env: env, client: id, redirect: chatgptRedirect}
		logs := oauthLogs(t)
		release := env.LockElsewhere(t)
		resp, page := b.authorize(b.query(verifierA))
		busy(t, resp, page)
		wantLogged(t, logs, "the database is busy", id, srv.URL, chatgptRedirect)
		release()
		if resp, page := b.authorize(b.query(verifierA)); resp.StatusCode != http.StatusOK {
			t.Errorf("after the lock: %d\n%s", resp.StatusCode, page)
		}
	})
}

// A failure of the hub leaves its cause in the log, and nothing of it in the answer.
func TestServerErrorsAreLogged(t *testing.T) {
	env := testhub.Start(t)
	b, _, old := login(t, env)
	_, page := b.authorize(b.query(verifierB))
	form := sealedRequest(t, page)
	for _, stmt := range []string{`ALTER TABLE oauth_tokens RENAME TO tokens_away`, `ALTER TABLE oauth_principals RENAME TO principals_away`} {
		if _, err := env.Hub.DB.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("token", func(t *testing.T) {
		logs := oauthLogs(t)
		if got := b.refresh(old.RefreshToken); got.status != http.StatusInternalServerError || got.Error != "server_error" || got.Description != "internal" {
			t.Errorf("answer = %d %q %q", got.status, got.Error, got.Description)
		}
		wantLogged(t, logs, "no such table: oauth_tokens", old.RefreshToken, env.URL)
		wantLogged(t, logs, `"level":"ERROR"`)
	})
	for name, ask := range map[string]func() (*http.Response, string){
		"authorize": func() (*http.Response, string) { return b.authorize(b.query(verifierB)) },
		"consent":   func() (*http.Response, string) { return b.consent(form, "") },
	} {
		t.Run(name, func(t *testing.T) {
			logs := oauthLogs(t)
			if resp, page := ask(); resp.StatusCode != http.StatusInternalServerError || strings.Contains(page, "no such table") {
				t.Errorf("answer = %d\n%s", resp.StatusCode, page)
			}
			wantLogged(t, logs, "no such table: oauth_principals", form, b.cookie.Value, chatgptRedirect)
			wantLogged(t, logs, `"level":"ERROR"`)
		})
	}
}

// A client that hangs up is no failure of the hub: its request ends without an
// ERROR line, and what it held stays good.
func TestClientHangUpIsNoHubError(t *testing.T) {
	env := testhub.Start(t)
	b, _, old := login(t, env)
	link := linkCode(t, env, newDot(t, env, "other-dot"))
	_, page := b.authorize(b.query(verifierB))
	form := sealedRequest(t, page)
	mux := http.NewServeMux()
	env.OAuth.Mount(mux)
	gone, hangUp := context.WithCancel(context.Background())
	hangUp()
	for name, tc := range map[string]struct {
		path, contentType, body, secret string
	}{
		"token": {"/oauth/token", "application/x-www-form-urlencoded",
			url.Values{"grant_type": {"refresh_token"}, "refresh_token": {old.RefreshToken}, "client_id": {b.client}}.Encode(), old.RefreshToken},
		"register": {"/oauth/register", "application/json", `{"redirect_uris":["` + chatgptRedirect + `"]}`, chatgptRedirect},
		"consent": {"/oauth/authorize", "application/x-www-form-urlencoded",
			url.Values{"request": {form}, "approve": {"1"}, "link_code": {link}}.Encode(), link},
	} {
		t.Run(name, func(t *testing.T) {
			logs := oauthLogs(t)
			r := httptest.NewRequestWithContext(gone, http.MethodPost, tc.path, strings.NewReader(tc.body))
			r.Header.Set("Content-Type", tc.contentType)
			mux.ServeHTTP(httptest.NewRecorder(), r)
			wantLogged(t, logs, "context canceled", tc.secret)
			if got := logs.String(); strings.Contains(got, `"level":"ERROR"`) {
				t.Errorf("a hang-up is logged as an error: %s", got)
			}
		})
	}
	if got := b.refresh(old.RefreshToken); got.status != http.StatusOK {
		t.Errorf("the refresh token after the hang-up: %d %s", got.status, got.Error)
	}
	if resp, page := b.consent(form, link); resp.StatusCode != http.StatusFound {
		t.Errorf("the link code after the hang-up: %d\n%s", resp.StatusCode, page)
	}
}
