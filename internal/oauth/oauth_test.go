package oauth_test

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/egress"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/mcpserver"
	"github.com/XertroV/vecnet/internal/oauth"
	"github.com/XertroV/vecnet/internal/testhub"
)

const (
	chatgptRedirect = "https://chatgpt.com/connector_platform_oauth_redirect"
	verifierA       = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	verifierB       = "Vz3-9xQp2Lm7Tn0Rk4Yb8Hc6Fd1Gs5Ja.Wq~Ue_Xi2Oo"
	cookieName      = "vecnet_oauth_sub"
)

// noFollow keeps a 302 visible to the test.
var noFollow = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}}

func challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// browser is one ChatGPT user: a registered client plus the consent cookie.
type browser struct {
	t        *testing.T
	env      *testhub.Env
	client   string
	redirect string
	cookie   *http.Cookie
}

// tokens is a /oauth/token response, success or error.
type tokens struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
	Error        string `json:"error"`
	Description  string `json:"error_description"`
	status       int
	header       http.Header
}

func postForm(t *testing.T, env *testhub.Env, path string, form url.Values, cookie *http.Cookie) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, env.URL+path, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp, err := noFollow.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

func get(t *testing.T, rawURL string, cookie *http.Cookie) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp, err := noFollow.Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

// register runs RFC 7591 registration for redirects, requiring success.
func register(t *testing.T, env *testhub.Env, redirects ...string) string {
	t.Helper()
	resp, body := env.Do("", "POST", "/oauth/register", map[string]any{
		"client_name": "ChatGPT", "redirect_uris": redirects,
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
		"token_endpoint_auth_method": "none",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("register: %d %s", resp.StatusCode, body)
	}
	var out struct {
		ClientID     string   `json:"client_id"`
		RedirectURIs []string `json:"redirect_uris"`
		AuthMethod   string   `json:"token_endpoint_auth_method"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("register body %s: %v", body, err)
	}
	if out.ClientID == "" || !slices.Equal(out.RedirectURIs, redirects) || out.AuthMethod != "none" {
		t.Fatalf("register returned %s", body)
	}
	return out.ClientID
}

func newBrowser(t *testing.T, env *testhub.Env) *browser {
	t.Helper()
	return &browser{t: t, env: env, client: register(t, env, chatgptRedirect), redirect: chatgptRedirect}
}

func (b *browser) query(verifier string) url.Values {
	return url.Values{
		"response_type": {"code"}, "client_id": {b.client}, "redirect_uri": {b.redirect},
		"code_challenge": {challenge(verifier)}, "code_challenge_method": {"S256"},
		"state": {"st-123"}, "resource": {b.env.OAuth.Issuer + "/mcp"}, "scope": {"vecnet"},
	}
}

func (b *browser) authorize(q url.Values) (*http.Response, string) {
	b.t.Helper()
	return get(b.t, b.env.URL+"/oauth/authorize?"+q.Encode(), b.cookie)
}

var requestField = regexp.MustCompile(`name="request"\s+value="([^"]*)"`)

// sealedRequest pulls the consent form's hidden request field out of a page.
func sealedRequest(t *testing.T, page string) string {
	t.Helper()
	m := requestField.FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("no request field in page:\n%s", page)
	}
	return html.UnescapeString(m[1])
}

// consent posts the consent form, returning the response. link "" sends no
// link_code field.
func (b *browser) consent(request, link string) (*http.Response, string) {
	b.t.Helper()
	form := url.Values{"request": {request}, "approve": {"1"}}
	if link != "" {
		form.Set("link_code", link)
	}
	return postForm(b.t, b.env, "/oauth/authorize", form, b.cookie)
}

// code runs authorize and consent, keeps the cookie and returns the code.
func (b *browser) code(verifier, link string) string {
	b.t.Helper()
	resp, page := b.authorize(b.query(verifier))
	if resp.StatusCode != http.StatusOK {
		b.t.Fatalf("authorize: %d %s", resp.StatusCode, page)
	}
	resp, body := b.consent(sealedRequest(b.t, page), link)
	if resp.StatusCode != http.StatusFound {
		b.t.Fatalf("consent: %d %s", resp.StatusCode, body)
	}
	for _, c := range resp.Cookies() {
		if c.Name == cookieName {
			b.cookie = c
		}
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		b.t.Fatal(err)
	}
	if got := loc.Query().Get("state"); got != "st-123" {
		b.t.Fatalf("state = %q in %s", got, loc)
	}
	code := loc.Query().Get("code")
	if code == "" {
		b.t.Fatalf("no code in %s", loc)
	}
	return code
}

func token(t *testing.T, env *testhub.Env, form url.Values) tokens {
	t.Helper()
	resp, body := postForm(t, env, "/oauth/token", form, nil)
	var out tokens
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("token body %q: %v", body, err)
	}
	out.status, out.header = resp.StatusCode, resp.Header
	return out
}

func (b *browser) exchange(code, verifier string) tokens {
	b.t.Helper()
	return token(b.t, b.env, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {b.redirect},
		"client_id": {b.client}, "code_verifier": {verifier}, "resource": {b.env.URL + "/mcp"},
	})
}

func (b *browser) refresh(rt string) tokens {
	b.t.Helper()
	return token(b.t, b.env, url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {rt}, "client_id": {b.client},
		"resource": {b.env.URL + "/mcp"},
	})
}

func wantError(t *testing.T, got tokens, code string) {
	t.Helper()
	if got.status != http.StatusBadRequest || got.Error != code {
		t.Fatalf("token: %d error=%q, want 400 %s", got.status, got.Error, code)
	}
	if got.AccessToken != "" || got.RefreshToken != "" {
		t.Fatalf("an error carried tokens: %+v", got)
	}
}

// newDot pre-creates a dot peer through the operator API.
func newDot(t *testing.T, env *testhub.Env, name string) string {
	t.Helper()
	resp, body := env.Do(env.OperatorSecret, "POST", "/v1/admin/peers", map[string]string{"kind": "dot", "name": name})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("add peer: %d %s", resp.StatusCode, body)
	}
	var out struct {
		PeerID string `json:"peer_id"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	return out.PeerID
}

// linkCode asks the operator API for a link code.
func linkCode(t *testing.T, env *testhub.Env, peer string) string {
	t.Helper()
	resp, body := env.Do(env.OperatorSecret, "POST", "/v1/admin/dot-links", map[string]string{"peer_id": peer})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("dot link: %d %s", resp.StatusCode, body)
	}
	var out struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatal(err)
	}
	return out.Code
}

func TestAuthorizeRedirectCarriesIss(t *testing.T) {
	for _, action := range []string{"approve", "deny", "invalid scope"} {
		t.Run(action, func(t *testing.T) {
			env := testhub.Start(t)
			b := newBrowser(t, env)
			q := b.query(verifierA)
			if action == "invalid scope" {
				q.Set("scope", "other")
			}
			resp, body := b.authorize(q)
			if action != "invalid scope" {
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("authorize: %d %s", resp.StatusCode, body)
				}
				request := sealedRequest(t, body)
				if action == "approve" {
					peer := newDot(t, env, "iss-dot")
					resp, body = b.consent(request, linkCode(t, env, peer))
				} else {
					resp, body = postForm(t, env, "/oauth/authorize", url.Values{"request": {request}}, nil)
				}
			}
			if resp.StatusCode != http.StatusFound {
				t.Fatalf("redirect: %d %s", resp.StatusCode, body)
			}
			loc, err := url.Parse(resp.Header.Get("Location"))
			if err != nil {
				t.Fatal(err)
			}
			query := loc.Query()
			if query.Get("iss") != env.OAuth.Issuer || query.Get("state") != "st-123" {
				t.Errorf("redirect iss/state = %v, want iss %s and state st-123", query, env.OAuth.Issuer)
			}
			switch action {
			case "approve":
				if query.Get("code") == "" || query.Get("error") != "" {
					t.Fatalf("approve redirect = %v", query)
				}
			case "deny":
				if query.Get("error") != "access_denied" || query.Get("code") != "" {
					t.Fatalf("deny redirect = %v", query)
				}
			case "invalid scope":
				if query.Get("error") != "invalid_scope" || query.Get("code") != "" {
					t.Fatalf("scope redirect = %v", query)
				}
			}
		})
	}
}

func TestASMetadataAdvertisesIss(t *testing.T) {
	env := testhub.Start(t)
	resp, body := env.Do("", "GET", "/.well-known/oauth-authorization-server", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("metadata: %d %s", resp.StatusCode, body)
	}
	var metadata map[string]any
	if err := json.Unmarshal(body, &metadata); err != nil {
		t.Fatal(err)
	}
	if metadata["authorization_response_iss_parameter_supported"] != true {
		t.Fatalf("authorization_response_iss_parameter_supported = %v, want true", metadata["authorization_response_iss_parameter_supported"])
	}
}

// login runs the whole first-login flow and returns the browser, its peer
// and a fresh token pair.
func login(t *testing.T, env *testhub.Env) (*browser, string, tokens) {
	t.Helper()
	b := newBrowser(t, env)
	peer := newDot(t, env, "my-dot")
	got := b.exchange(b.code(verifierA, linkCode(t, env, peer)), verifierA)
	if got.status != http.StatusOK {
		t.Fatalf("exchange: %d %s", got.status, got.Error)
	}
	return b, peer, got
}

// mcp posts one 2026-era JSON-RPC request with the access token.
func mcp(t *testing.T, env *testhub.Env, access, method string, params any) (*http.Response, string) {
	t.Helper()
	body := map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params}
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, env.URL+"/mcp", strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", mcpserver.ProtoCurrent)
	req.Header.Set("Authorization", "Bearer "+access)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(out)
}

func discover(t *testing.T, env *testhub.Env, access string) (*http.Response, string) {
	t.Helper()
	return mcp(t, env, access, "server/discover", map[string]any{
		"_meta": map[string]any{"protocolVersion": mcpserver.ProtoCurrent},
	})
}

// tool calls a tool with the access token, requiring a non-error result, and
// returns its structured JSON text.
func tool(t *testing.T, env *testhub.Env, access, name string, args any) map[string]any {
	t.Helper()
	resp, body := mcp(t, env, access, "tools/call", map[string]any{"name": name, "arguments": args})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s: %d %s", name, resp.StatusCode, body)
	}
	var r struct {
		Error  *json.RawMessage `json:"error"`
		Result struct {
			IsError           bool           `json:"isError"`
			StructuredContent map[string]any `json:"structuredContent"`
			Content           []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		t.Fatalf("%s: %q: %v", name, body, err)
	}
	if r.Error != nil || r.Result.IsError {
		t.Fatalf("%s failed: %s", name, body)
	}
	if r.Result.StructuredContent != nil {
		return r.Result.StructuredContent
	}
	var out map[string]any
	if len(r.Result.Content) == 0 || json.Unmarshal([]byte(r.Result.Content[0].Text), &out) != nil {
		t.Fatalf("%s: no JSON result in %s", name, body)
	}
	return out
}

func sendAs(t *testing.T, env *testhub.Env, access, key, to string) string {
	t.Helper()
	res := tool(t, env, access, "vecnet_send", map[string]any{
		"idempotency_key": key, "recipients": []string{to}, "priority": "hold",
		"content": map[string]any{"text": "hello"},
	})
	id, _ := res["message_id"].(string)
	if id == "" {
		t.Fatalf("no message_id in %v", res)
	}
	return id
}

func senderOf(t *testing.T, env *testhub.Env, msg string) string {
	t.Helper()
	var sender string
	if err := env.Hub.DB.QueryRow(`SELECT sender FROM messages WHERE msg_id = ?`, msg).Scan(&sender); err != nil {
		t.Fatalf("message %s: %v", msg, err)
	}
	return sender
}

func TestMetadataDocuments(t *testing.T) {
	env := testhub.Start(t)

	resp, body := get(t, env.URL+"/.well-known/oauth-authorization-server", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("AS metadata: %d %s", resp.StatusCode, body)
	}
	var as struct {
		Issuer                string   `json:"issuer"`
		AuthorizationEndpoint string   `json:"authorization_endpoint"`
		TokenEndpoint         string   `json:"token_endpoint"`
		RegistrationEndpoint  string   `json:"registration_endpoint"`
		ResponseTypes         []string `json:"response_types_supported"`
		GrantTypes            []string `json:"grant_types_supported"`
		ChallengeMethods      []string `json:"code_challenge_methods_supported"`
		AuthMethods           []string `json:"token_endpoint_auth_methods_supported"`
		Scopes                []string `json:"scopes_supported"`
		CIMD                  bool     `json:"client_id_metadata_document_supported"`
	}
	if err := json.Unmarshal([]byte(body), &as); err != nil {
		t.Fatalf("AS metadata %s: %v", body, err)
	}
	if as.Issuer != env.URL || as.AuthorizationEndpoint != env.URL+"/oauth/authorize" ||
		as.TokenEndpoint != env.URL+"/oauth/token" || as.RegistrationEndpoint != env.URL+"/oauth/register" {
		t.Fatalf("AS endpoints: %s", body)
	}
	if !slices.Equal(as.ResponseTypes, []string{"code"}) ||
		!slices.Equal(as.GrantTypes, []string{"authorization_code", "refresh_token"}) ||
		!slices.Equal(as.ChallengeMethods, []string{"S256"}) ||
		!slices.Equal(as.AuthMethods, []string{"none"}) ||
		!slices.Equal(as.Scopes, strings.Fields(oauth.AuthorizationScopes)) || !as.CIMD {
		t.Fatalf("AS capabilities: %s", body)
	}

	// The root path is PROTOCOL §4.5; the /mcp suffix is what RFC 9728 §3.1
	// derives from the resource URL.
	for _, path := range []string{"/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp"} {
		resp, body := get(t, env.URL+path, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %s", path, resp.StatusCode, body)
		}
		var rs struct {
			Resource string   `json:"resource"`
			AS       []string `json:"authorization_servers"`
			Scopes   []string `json:"scopes_supported"`
			Bearer   []string `json:"bearer_methods_supported"`
		}
		if err := json.Unmarshal([]byte(body), &rs); err != nil {
			t.Fatalf("resource metadata %s: %v", body, err)
		}
		if rs.Resource != env.URL+"/mcp" || !slices.Equal(rs.AS, []string{env.URL}) ||
			!slices.Equal(rs.Scopes, strings.Fields(oauth.AuthorizationScopes)) || !slices.Equal(rs.Bearer, []string{"header"}) {
			t.Fatalf("resource metadata: %s", body)
		}
	}
}

func TestDCRAndFullCodeFlow(t *testing.T) {
	env := testhub.Start(t)
	b := newBrowser(t, env)

	resp, page := b.authorize(b.query(verifierA))
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("authorize: %d %s\n%s", resp.StatusCode, resp.Header.Get("Content-Type"), page)
	}
	if !strings.Contains(page, `name="link_code"`) {
		t.Fatalf("no link_code field:\n%s", page)
	}
	request := sealedRequest(t, page)

	resp, bad := b.consent(request, "ZZZZZZZZ")
	if resp.StatusCode != http.StatusBadRequest || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("wrong code: %d %s", resp.StatusCode, bad)
	}
	if resp.Header.Get("Location") != "" || len(resp.Cookies()) != 0 {
		t.Fatalf("wrong code redirected or set a cookie: %v", resp.Header)
	}
	if !strings.Contains(bad, `name="link_code"`) {
		t.Fatalf("400 page has no retry field:\n%s", bad)
	}

	peer := newDot(t, env, "my-dot")
	link := linkCode(t, env, peer)
	code := b.code(verifierA, link)

	if b.cookie == nil || !b.cookie.HttpOnly || b.cookie.MaxAge != 30*24*3600 {
		t.Fatalf("consent cookie = %+v", b.cookie)
	}
	if b.cookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie SameSite = %v, want Lax", b.cookie.SameSite)
	}

	// The link code is single use, even from a fresh browser.
	other := newBrowser(t, env)
	r2, p2 := other.authorize(other.query(verifierA))
	if r2.StatusCode != http.StatusOK {
		t.Fatalf("authorize: %d", r2.StatusCode)
	}
	if r3, body := other.consent(sealedRequest(t, p2), link); r3.StatusCode != http.StatusBadRequest {
		t.Fatalf("second use of a link code: %d %s", r3.StatusCode, body)
	}

	wantError(t, b.exchange(code, verifierB), "invalid_grant") // wrong verifier

	got := b.exchange(code, verifierA)
	if got.status != http.StatusOK {
		t.Fatalf("exchange: %d %s", got.status, got.Error)
	}
	if !strings.HasPrefix(got.AccessToken, "vat_") || !strings.HasPrefix(got.RefreshToken, "vrt_") ||
		got.TokenType != "Bearer" || got.ExpiresIn != 3600 || got.Scope != oauth.AuthorizationScopes {
		t.Fatalf("token response: %+v", got)
	}
	if got.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("token response Cache-Control = %q", got.header.Get("Cache-Control"))
	}

	wantError(t, b.exchange(code, verifierB), "invalid_grant") // wrong verifier, spent code
	wantError(t, b.exchange(code, verifierA), "invalid_grant") // code reuse

	// RFC 6749 §4.1.2: tokens issued from a replayed code are revoked.
	if resp, body := discover(t, env, got.AccessToken); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("access token survived code replay: %d %s", resp.StatusCode, body)
	}
	wantError(t, b.refresh(got.RefreshToken), "invalid_grant")

	// A code is bound to its redirect_uri and client.
	peer2 := newDot(t, env, "dot-two")
	c2 := newBrowser(t, env)
	code2 := c2.code(verifierA, linkCode(t, env, peer2))
	wantError(t, token(t, env, url.Values{
		"grant_type": {"authorization_code"}, "code": {code2}, "client_id": {c2.client},
		"redirect_uri": {"https://chatgpt.com/connector/oauth/other"}, "code_verifier": {verifierA},
	}), "invalid_grant")
	wantError(t, token(t, env, url.Values{
		"grant_type": {"authorization_code"}, "code": {code2}, "client_id": {b.client},
		"redirect_uri": {chatgptRedirect}, "code_verifier": {verifierA},
	}), "invalid_grant")

	// A code lives 10 minutes.
	env.Now.Advance(10*time.Minute + time.Second)
	wantError(t, c2.exchange(code2, verifierA), "invalid_grant")
}

func TestTokenAuthOnMcp(t *testing.T) {
	env := testhub.Start(t)
	_, peer, got := login(t, env)
	other, _ := env.NewPeer("session", "other")

	resp, body := discover(t, env, got.AccessToken)
	if resp.StatusCode != http.StatusOK || !strings.Contains(body, `"result"`) {
		t.Fatalf("discover: %d %s", resp.StatusCode, body)
	}

	msg := sendAs(t, env, got.AccessToken, "k1", other)
	if s := senderOf(t, env, msg); s != peer {
		t.Fatalf("sender = %s, want bound dot peer %s", s, peer)
	}
	// Reading tools act as the bound peer without `as` too.
	threads := tool(t, env, got.AccessToken, "vecnet_threads", map[string]any{})
	if list, _ := threads["threads"].([]any); len(list) != 1 {
		t.Fatalf("vecnet_threads = %v, want the one thread", threads)
	}

	env.Now.Advance(2 * time.Hour)
	resp, body = discover(t, env, got.AccessToken)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expired token: %d %s", resp.StatusCode, body)
	}
	want := `resource_metadata="` + env.URL + `/.well-known/oauth-protected-resource"`
	if h := resp.Header.Get("WWW-Authenticate"); !strings.Contains(h, want) {
		t.Fatalf("WWW-Authenticate = %q, want %s", h, want)
	}

	// A vecnet bearer still works on the same endpoint.
	_, peerSecret := env.NewPeer("session", "bearer")
	if resp, body := discover(t, env, peerSecret); resp.StatusCode != http.StatusOK {
		t.Fatalf("bearer on /mcp: %d %s", resp.StatusCode, body)
	}
}

func TestRefreshRotation(t *testing.T) {
	env := testhub.Start(t)
	b, _, first := login(t, env)

	second := b.refresh(first.RefreshToken)
	if second.status != http.StatusOK {
		t.Fatalf("refresh: %d %s", second.status, second.Error)
	}
	if second.AccessToken == first.AccessToken || second.RefreshToken == first.RefreshToken ||
		!strings.HasPrefix(second.AccessToken, "vat_") || !strings.HasPrefix(second.RefreshToken, "vrt_") ||
		second.ExpiresIn != 3600 || second.Scope != oauth.AuthorizationScopes {
		t.Fatalf("refresh response: %+v (first %+v)", second, first)
	}
	if second.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("refresh Cache-Control = %q", second.header.Get("Cache-Control"))
	}
	var rotatedFrom, oldRevoked *string
	db := env.Hub.DB
	if err := db.QueryRow(`SELECT rotated_from FROM oauth_tokens WHERE token_hash = ?`, hash(second.RefreshToken)).Scan(&rotatedFrom); err != nil {
		t.Fatal(err)
	}
	if rotatedFrom == nil || *rotatedFrom != hash(first.RefreshToken) {
		t.Fatalf("rotated_from = %v", rotatedFrom)
	}
	if err := db.QueryRow(`SELECT revoked_at FROM oauth_tokens WHERE token_hash = ?`, hash(first.RefreshToken)).Scan(&oldRevoked); err != nil {
		t.Fatal(err)
	}
	if oldRevoked == nil {
		t.Fatal("old refresh token not revoked")
	}
	if resp, body := discover(t, env, second.AccessToken); resp.StatusCode != http.StatusOK {
		t.Fatalf("new access token: %d %s", resp.StatusCode, body)
	}

	third := b.refresh(second.RefreshToken)
	if third.status != http.StatusOK {
		t.Fatalf("refresh: %d %s", third.status, third.Error)
	}

	// A second login of the same principal is another family.
	apart := b.exchange(b.code(verifierB, ""), verifierB)
	if apart.status != http.StatusOK {
		t.Fatalf("exchange: %d %s", apart.status, apart.Error)
	}

	// Reuse of a mid-chain token revokes every descendant and sibling.
	wantError(t, b.refresh(first.RefreshToken), "invalid_grant")
	wantError(t, b.refresh(third.RefreshToken), "invalid_grant")
	for name, tok := range map[string]string{"first": first.AccessToken, "second": second.AccessToken, "third": third.AccessToken} {
		if resp, body := discover(t, env, tok); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s access token after reuse: %d %s", name, resp.StatusCode, body)
		}
	}
	if resp, body := discover(t, env, apart.AccessToken); resp.StatusCode != http.StatusOK {
		t.Fatalf("another family's access token after reuse: %d %s", resp.StatusCode, body)
	}
	if again := b.refresh(apart.RefreshToken); again.status != http.StatusOK {
		t.Fatalf("another family's refresh token after reuse: %d %s", again.status, again.Error)
	}

	// A refresh token lives 30 days, and a stranger's client_id cannot use it.
	fresh := b.exchange(b.code(verifierB, ""), verifierB)
	if fresh.status != http.StatusOK {
		t.Fatalf("exchange: %d %s", fresh.status, fresh.Error)
	}
	wantError(t, token(t, env, url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {fresh.RefreshToken}, "client_id": {"someone-else"},
	}), "invalid_grant")
	env.Now.Advance(30*24*time.Hour + time.Minute)
	wantError(t, b.refresh(fresh.RefreshToken), "invalid_grant")
}

func hash(plain string) string {
	sum := sha256.Sum256([]byte(plain))
	return fmt.Sprintf("%x", sum)
}

func TestReturningPrincipalSkipsLinkCode(t *testing.T) {
	env := testhub.Start(t)
	b, peer, first := login(t, env)
	other, _ := env.NewPeer("session", "other")

	var principals int
	if err := env.Hub.DB.QueryRow(`SELECT count(*) FROM oauth_principals`).Scan(&principals); err != nil || principals != 1 {
		t.Fatalf("oauth_principals = %d (%v)", principals, err)
	}

	resp, page := b.authorize(b.query(verifierB))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authorize: %d %s", resp.StatusCode, page)
	}
	// The page names the peer it would approve and offers a link code. Approve
	// with the code omitted still reuses the cookie (PROTOCOL §4.5).
	if !strings.Contains(page, peer) || !strings.Contains(page, "my-dot") || !strings.Contains(page, "use a link code instead") || !strings.Contains(page, "Approve") {
		t.Fatalf("returning page:\n%s", page)
	}
	if strings.Contains(page, `name="link_code" required`) {
		t.Fatalf("returning page requires a link code:\n%s", page)
	}
	second := b.exchange(b.code(verifierB, ""), verifierB)
	if second.status != http.StatusOK {
		t.Fatalf("exchange: %d %s", second.status, second.Error)
	}
	if s := senderOf(t, env, sendAs(t, env, second.AccessToken, "k2", other)); s != peer {
		t.Fatalf("sender = %s, want %s", s, peer)
	}
	if err := env.Hub.DB.QueryRow(`SELECT count(*) FROM oauth_principals`).Scan(&principals); err != nil || principals != 1 {
		t.Fatalf("oauth_principals after return = %d (%v)", principals, err)
	}
	if first.AccessToken == second.AccessToken {
		t.Fatal("same access token twice")
	}

	// The same cookie works from a newly registered client: same peer.
	c := &browser{t: t, env: env, client: register(t, env, chatgptRedirect), redirect: chatgptRedirect, cookie: b.cookie}
	third := c.exchange(c.code(verifierA, ""), verifierA)
	if third.status != http.StatusOK {
		t.Fatalf("exchange: %d %s", third.status, third.Error)
	}
	if s := senderOf(t, env, sendAs(t, env, third.AccessToken, "k3", other)); s != peer {
		t.Fatalf("sender = %s, want %s", s, peer)
	}

	// A tampered cookie, or none, asks for a link code again and POST refuses.
	flipped := []byte(b.cookie.Value)
	flipped[len(flipped)-4] ^= 1
	for name, ck := range map[string]*http.Cookie{"tampered": {Name: cookieName, Value: string(flipped)}, "none": nil} {
		x := &browser{t: t, env: env, client: b.client, redirect: b.redirect, cookie: ck}
		resp, page := x.authorize(x.query(verifierA))
		if resp.StatusCode != http.StatusOK || !strings.Contains(page, `name="link_code"`) {
			t.Fatalf("%s cookie: %d\n%s", name, resp.StatusCode, page)
		}
		if resp, body := x.consent(sealedRequest(t, page), ""); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s cookie: consent without link code: %d %s", name, resp.StatusCode, body)
		}
	}

	// The cookie lasts 30 days.
	env.Now.Advance(30*24*time.Hour + time.Minute)
	if _, page := b.authorize(b.query(verifierA)); !strings.Contains(page, `name="link_code" required`) {
		t.Fatalf("expired cookie still recognised:\n%s", page)
	}
}

// TestConsentCodePrecedesCookie: a browser that already holds bot A's consent
// cookie can submit bot B's link code. The code wins, whoami returns B, and
// the cookie is replaced with B (Decisions §5, PROTOCOL §§4.5 and 20.1).
func TestConsentCodePrecedesCookie(t *testing.T) {
	env := testhub.Start(t)
	redirect := "https://www.cursor.com/agents/mcp/oauth/callback"
	peerA, _ := env.NewPeer("grokbot", "bot-a")
	a := &browser{t: t, env: env, client: register(t, env, redirect), redirect: redirect}
	tokA := a.exchange(a.code(verifierA, linkCode(t, env, peerA)), verifierA)
	if tokA.status != http.StatusOK {
		t.Fatalf("exchange A: %d %s", tokA.status, tokA.Error)
	}
	if a.cookie == nil {
		t.Fatal("no consent cookie for A")
	}
	cookieA := a.cookie.Value

	wantPeer := func(access, peer string) {
		t.Helper()
		me := tool(t, env, access, "vecnet_whoami", map[string]any{})
		if me["kind"] != "peer" || me["id"] != peer || me["peer_id"] != peer {
			t.Fatalf("whoami = %v, want kind peer id/peer_id %s", me, peer)
		}
	}
	wantPeer(tokA.AccessToken, peerA)

	// A new client in the same browser: the page shows A and offers a code.
	b := &browser{t: t, env: env, client: register(t, env, redirect), redirect: redirect, cookie: a.cookie}
	resp, page := b.authorize(b.query(verifierB))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authorize: %d %s", resp.StatusCode, page)
	}
	if !strings.Contains(page, "bot-a") || !strings.Contains(page, peerA) || !strings.Contains(page, "use a link code instead") {
		t.Fatalf("consent page:\n%s", page)
	}
	if strings.Contains(page, `name="link_code" required`) {
		t.Fatalf("returning page requires a link code:\n%s", page)
	}
	request := sealedRequest(t, page)

	// A wrong code is refused. The live cookie is not a fallback, and the
	// refusal does not spend the §20.1 budget (that counts only with no cookie).
	resp, bad := b.consent(request, "ZZZZZZZZ")
	if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Location") != "" || len(resp.Cookies()) != 0 {
		t.Fatalf("wrong code: %d cookies=%d location=%q\n%s", resp.StatusCode, len(resp.Cookies()), resp.Header.Get("Location"), bad)
	}
	if !strings.Contains(bad, "bot-a") || !strings.Contains(bad, peerA) || !strings.Contains(bad, "use a link code instead") {
		t.Fatalf("wrong-code page:\n%s", bad)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		var n int
		if err := env.Hub.DB.QueryRow(`SELECT count(*) FROM audit WHERE action = 'dot_link_refused'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("dot_link_refused rows = %d, want 0 with a live cookie", n)
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Approve with no code, and a blank code, still reuse A's cookie.
	still := b.exchange(b.code(verifierB, ""), verifierB)
	if still.status != http.StatusOK {
		t.Fatalf("approve without code: %d %s", still.status, still.Error)
	}
	wantPeer(still.AccessToken, peerA)
	blank := b.exchange(b.code(verifierB, "   "), verifierB)
	if blank.status != http.StatusOK {
		t.Fatalf("blank code: %d %s", blank.status, blank.Error)
	}
	wantPeer(blank.AccessToken, peerA)

	// Bot B's code is bound even though the browser still holds A's cookie.
	peerB, _ := env.NewPeer("grokbot", "bot-b")
	resp, page = b.authorize(b.query(verifierA))
	if resp.StatusCode != http.StatusOK || !strings.Contains(page, "bot-a") || !strings.Contains(page, peerA) || !strings.Contains(page, "use a link code instead") {
		t.Fatalf("page before B's code:\n%s", page)
	}
	before := b.cookie.Value
	resp, body := b.consent(sealedRequest(t, page), linkCode(t, env, peerB))
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("consent with B's code: %d %s", resp.StatusCode, body)
	}
	var replaced *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == cookieName {
			replaced = c
		}
	}
	if replaced == nil || replaced.Value == "" || replaced.Value == before || replaced.Value == cookieA {
		t.Fatalf("replacement cookie = %v, A's was kept", replaced)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	tokB := b.exchange(loc.Query().Get("code"), verifierA)
	if tokB.status != http.StatusOK {
		t.Fatalf("exchange B: %d %s", tokB.status, tokB.Error)
	}
	wantPeer(tokB.AccessToken, peerB)

	// The next consent in this browser uses the replacement cookie and approves B.
	b.cookie = replaced
	resp, page = b.authorize(b.query(verifierB))
	if resp.StatusCode != http.StatusOK || !strings.Contains(page, "bot-b") || !strings.Contains(page, peerB) || strings.Contains(page, peerA) {
		t.Fatalf("next consent after replacement:\n%s", page)
	}
	next := b.exchange(b.code(verifierB, ""), verifierB)
	if next.status != http.StatusOK {
		t.Fatalf("approve with replacement cookie: %d %s", next.status, next.Error)
	}
	wantPeer(next.AccessToken, peerB)

	// A's own token and the pre-replacement cookie still name A. Linking B
	// must not retire an unrelated connector.
	wantPeer(tokA.AccessToken, peerA)
	held := &browser{t: t, env: env, client: b.client, redirect: redirect, cookie: &http.Cookie{Name: cookieName, Value: cookieA}}
	resp, page = held.authorize(held.query(verifierB))
	if resp.StatusCode != http.StatusOK || !strings.Contains(page, "bot-a") || !strings.Contains(page, peerA) {
		t.Fatalf("pre-replacement cookie:\n%s", page)
	}
	heldTok := held.exchange(held.code(verifierB, ""), verifierB)
	if heldTok.status != http.StatusOK {
		t.Fatalf("pre-replacement cookie approve: %d %s", heldTok.status, heldTok.Error)
	}
	wantPeer(heldTok.AccessToken, peerA)

	// No cookie still requires a code, and approve alone is refused.
	none := &browser{t: t, env: env, client: b.client, redirect: redirect}
	resp, page = none.authorize(none.query(verifierA))
	if resp.StatusCode != http.StatusOK || !strings.Contains(page, `name="link_code" required`) {
		t.Fatalf("absent cookie:\n%s", page)
	}
	if resp, body := none.consent(sealedRequest(t, page), ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("absent cookie approve without code: %d %s", resp.StatusCode, body)
	}
}

// TestTwoTabStaleConsentRefusesReplacedCookie: tab 1 shows peer A, tab 2
// replaces the shared consent cookie with B, and tab 1's approve-without-code
// must not issue B. The response refreshes the form to the peer the cookie
// now names. An explicit link code on the stale form still wins.
func TestTwoTabStaleConsentRefusesReplacedCookie(t *testing.T) {
	env := testhub.Start(t)
	redirect := "https://www.cursor.com/agents/mcp/oauth/callback"
	peerA, _ := env.NewPeer("grokbot", "bot-a")
	b := &browser{t: t, env: env, client: register(t, env, redirect), redirect: redirect}
	tokA := b.exchange(b.code(verifierA, linkCode(t, env, peerA)), verifierA)
	if tokA.status != http.StatusOK {
		t.Fatalf("exchange A: %d %s", tokA.status, tokA.Error)
	}
	wantPeer := func(access, peer string) {
		t.Helper()
		me := tool(t, env, access, "vecnet_whoami", map[string]any{})
		if me["kind"] != "peer" || me["id"] != peer || me["peer_id"] != peer {
			t.Fatalf("whoami = %v, want kind peer id/peer_id %s", me, peer)
		}
	}
	wantPeer(tokA.AccessToken, peerA)

	resp, page := b.authorize(b.query(verifierB))
	if resp.StatusCode != http.StatusOK || !strings.Contains(page, "bot-a") || !strings.Contains(page, peerA) {
		t.Fatalf("tab 1:\n%s", page)
	}
	tab1 := sealedRequest(t, page)

	peerB, _ := env.NewPeer("grokbot", "bot-b")
	resp, page = b.authorize(b.query(verifierA))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tab 2 authorize: %d", resp.StatusCode)
	}
	resp, body := b.consent(sealedRequest(t, page), linkCode(t, env, peerB))
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("tab 2 consent: %d %s", resp.StatusCode, body)
	}
	for _, c := range resp.Cookies() {
		if c.Name == cookieName {
			b.cookie = c
		}
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	tokB := b.exchange(loc.Query().Get("code"), verifierA)
	if tokB.status != http.StatusOK {
		t.Fatalf("exchange B: %d %s", tokB.status, tokB.Error)
	}
	wantPeer(tokB.AccessToken, peerB)

	var before int
	if err := env.Hub.DB.QueryRow(`SELECT count(*) FROM oauth_codes`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	resp, stale := b.consent(tab1, "")
	if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Location") != "" || len(resp.Cookies()) != 0 {
		t.Fatalf("stale approve: %d cookies=%d location=%q\n%s", resp.StatusCode, len(resp.Cookies()), resp.Header.Get("Location"), stale)
	}
	if !strings.Contains(stale, "The peer this browser would approve changed.") || !strings.Contains(stale, "bot-b") || !strings.Contains(stale, peerB) || strings.Contains(stale, peerA) {
		t.Fatalf("stale page:\n%s", stale)
	}
	var after int
	if err := env.Hub.DB.QueryRow(`SELECT count(*) FROM oauth_codes`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("oauth_codes = %d, want %d", after, before)
	}
	refreshed := sealedRequest(t, stale)
	if refreshed == tab1 {
		t.Fatal("stale form was not refreshed")
	}
	if resp, again := b.consent(tab1, ""); resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Location") != "" {
		t.Fatalf("second stale approve: %d location=%q\n%s", resp.StatusCode, resp.Header.Get("Location"), again)
	}

	// The refreshed form shows B. Approving it without a code issues B.
	approved := b.exchange(b.code(verifierB, ""), verifierB)
	if approved.status != http.StatusOK {
		t.Fatalf("approve refreshed form: %d %s", approved.status, approved.Error)
	}
	wantPeer(approved.AccessToken, peerB)
	// b.code authorizes again; also approve the exact refreshed seal.
	resp, body = b.consent(refreshed, "")
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") == "" {
		t.Fatalf("approve refreshed seal: %d %s", resp.StatusCode, body)
	}
	loc, err = url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	fromRefresh := b.exchange(loc.Query().Get("code"), verifierB)
	if fromRefresh.status != http.StatusOK {
		t.Fatalf("exchange refreshed seal: %d %s", fromRefresh.status, fromRefresh.Error)
	}
	wantPeer(fromRefresh.AccessToken, peerB)

	// A typed code on the stale form still binds that code's peer.
	peerC, _ := env.NewPeer("grokbot", "bot-c")
	resp, body = b.consent(tab1, linkCode(t, env, peerC))
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("code on stale form: %d %s", resp.StatusCode, body)
	}
	loc, err = url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	tokC := b.exchange(loc.Query().Get("code"), verifierB)
	if tokC.status != http.StatusOK {
		t.Fatalf("exchange C: %d %s", tokC.status, tokC.Error)
	}
	wantPeer(tokC.AccessToken, peerC)
	wantPeer(tokA.AccessToken, peerA)
}

// TestInvalidCodeRetrySealsThePeerItShows: an invalid-code retry that displays
// peer B must not keep A's sealed subject. A delayed Set-Cookie that restores
// A afterwards must not make that B page issue A's authorization.
func TestInvalidCodeRetrySealsThePeerItShows(t *testing.T) {
	env := testhub.Start(t)
	redirect := "https://www.cursor.com/agents/mcp/oauth/callback"
	peerA, _ := env.NewPeer("grokbot", "bot-a")
	b := &browser{t: t, env: env, client: register(t, env, redirect), redirect: redirect}
	tokA := b.exchange(b.code(verifierA, linkCode(t, env, peerA)), verifierA)
	if tokA.status != http.StatusOK {
		t.Fatalf("exchange A: %d %s", tokA.status, tokA.Error)
	}

	resp, page := b.authorize(b.query(verifierB))
	if resp.StatusCode != http.StatusOK || !strings.Contains(page, "bot-a") || !strings.Contains(page, peerA) {
		t.Fatalf("A form:\n%s", page)
	}
	formA := sealedRequest(t, page)

	// An approval of A whose Set-Cookie has not reached the browser yet.
	resp, body := b.consent(formA, "")
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("held A approval: %d %s", resp.StatusCode, body)
	}
	var delayed *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == cookieName {
			delayed = c
		}
	}
	if delayed == nil {
		t.Fatal("held approval set no consent cookie")
	}

	peerB, _ := env.NewPeer("grokbot", "bot-b")
	resp, page = b.authorize(b.query(verifierA))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tab 2 authorize: %d", resp.StatusCode)
	}
	resp, body = b.consent(sealedRequest(t, page), linkCode(t, env, peerB))
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("replace cookie with B: %d %s", resp.StatusCode, body)
	}
	for _, c := range resp.Cookies() {
		if c.Name == cookieName {
			b.cookie = c
		}
	}

	resp, retry := b.consent(formA, "ZZZZZZZZ")
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(retry, "bot-b") || !strings.Contains(retry, peerB) || strings.Contains(retry, peerA) {
		t.Fatalf("invalid-code retry:\nstatus %d\n%s", resp.StatusCode, retry)
	}
	retryForm := sealedRequest(t, retry)

	// The delayed A cookie arrives. Approving the B page must not mint A.
	b.cookie = delayed
	var before int
	if err := env.Hub.DB.QueryRow(`SELECT count(*) FROM oauth_codes`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	resp, refused := b.consent(retryForm, "")
	if resp.StatusCode == http.StatusFound || resp.Header.Get("Location") != "" {
		t.Fatalf("B page authorized after A's cookie returned: %d location=%q\n%s", resp.StatusCode, resp.Header.Get("Location"), refused)
	}
	var after int
	if err := env.Hub.DB.QueryRow(`SELECT count(*) FROM oauth_codes`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("oauth_codes = %d, want %d", after, before)
	}
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(refused, "The peer this browser would approve changed.") {
		t.Fatalf("changed identity: %d\n%s", resp.StatusCode, refused)
	}
}

// cimdServer serves client metadata documents over TLS on loopback and points
// the hub's CIMD egress at it. docs maps a path to a document, in which
// "{self}" stands for the URL it is served at.
func cimdServer(t *testing.T, env *testhub.Env, docs map[string]string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		doc, ok := docs[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, strings.ReplaceAll(doc, "{self}", srv.URL+r.URL.Path))
	}))
	t.Cleanup(srv.Close)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	env.OAuth.Egress = egress.Policy{AllowPrivate: true, RootCAs: pool}
	return srv, &hits
}

func TestCIMD(t *testing.T) {
	env := testhub.Start(t)
	doc := func(redirect string) string {
		return `{"client_id":"{self}","client_name":"ChatGPT <cimd>","redirect_uris":["` + redirect + `"],` +
			`"grant_types":["authorization_code","refresh_token"],"token_endpoint_auth_method":"none"}`
	}
	srv, hits := cimdServer(t, env, map[string]string{
		"/good.json":   doc(chatgptRedirect),
		"/other.json":  doc("https://chatgpt.com/connector/oauth/abc"),
		"/liar.json":   `{"client_id":"https://elsewhere.example/x.json","redirect_uris":["` + chatgptRedirect + `"]}`,
		"/secret.json": `{"client_id":"{self}","token_endpoint_auth_method":"client_secret_basic","redirect_uris":["` + chatgptRedirect + `"]}`,
		"/notjson":     `<html>`,
		// ChatGPT's real document (2026-11-05): it prefers private_key_jwt but
		// also lists none, the only method this hub advertises.
		"/chatgpt.json": `{"client_id":"{self}","client_uri":"https://chatgpt.com/","redirect_uris":["` + chatgptRedirect + `"],` +
			`"token_endpoint_auth_method":"private_key_jwt","token_endpoint_auth_methods_supported":["none","private_key_jwt"],` +
			`"grant_types":["authorization_code","refresh_token"],"response_types":["code"],"client_name":"ChatGPT",` +
			`"token_endpoint_auth_signing_alg":"RS256","jwks_uri":"https://chatgpt.com/oauth/jwks.json"}`,
		"/pkjwt.json": `{"client_id":"{self}","token_endpoint_auth_method":"private_key_jwt","token_endpoint_auth_methods_supported":["private_key_jwt"],"redirect_uris":["` + chatgptRedirect + `"]}`,
	})

	b := &browser{t: t, env: env, client: srv.URL + "/good.json", redirect: chatgptRedirect}
	resp, page := b.authorize(b.query(verifierA))
	if resp.StatusCode != http.StatusOK || !strings.Contains(page, `name="link_code"`) {
		t.Fatalf("authorize with CIMD client: %d\n%s", resp.StatusCode, page)
	}
	if !strings.Contains(page, "ChatGPT &lt;cimd&gt;") {
		t.Fatalf("client_name not shown escaped:\n%s", page)
	}
	if hits.Load() != 1 {
		t.Fatalf("fetches = %d, want 1", hits.Load())
	}

	// Cached for an hour, then fetched again.
	b.authorize(b.query(verifierA))
	if hits.Load() != 1 {
		t.Fatalf("fetches after a cached authorize = %d, want 1", hits.Load())
	}
	env.Now.Advance(time.Hour + time.Second)
	b.authorize(b.query(verifierA))
	if hits.Load() != 2 {
		t.Fatalf("fetches after an hour = %d, want 2", hits.Load())
	}

	// The whole flow works.
	peer := newDot(t, env, "cimd-dot")
	if got := b.exchange(b.code(verifierA, linkCode(t, env, peer)), verifierA); got.status != http.StatusOK {
		t.Fatalf("CIMD exchange: %d %s", got.status, got.Error)
	}

	// A document that prefers client authentication but accepts none is a
	// public client here; the whole flow works and it is stored as "none".
	cg := &browser{t: t, env: env, client: srv.URL + "/chatgpt.json", redirect: chatgptRedirect}
	if resp, page := cg.authorize(cg.query(verifierA)); resp.StatusCode != http.StatusOK || !strings.Contains(page, `name="link_code"`) {
		t.Fatalf("authorize with ChatGPT's document: %d\n%s", resp.StatusCode, page)
	}
	if got := cg.exchange(cg.code(verifierA, linkCode(t, env, newDot(t, env, "chatgpt-dot"))), verifierA); got.status != http.StatusOK {
		t.Fatalf("ChatGPT document exchange: %d %s", got.status, got.Error)
	}
	var meta string
	if err := env.Hub.DB.QueryRow(`SELECT metadata FROM oauth_clients WHERE client_id = ?`, srv.URL+"/chatgpt.json").Scan(&meta); err != nil ||
		!strings.Contains(meta, `"token_endpoint_auth_method":"none"`) {
		t.Fatalf("stored ChatGPT client metadata = %s (%v), want auth method none", meta, err)
	}

	for _, path := range []string{"/other.json", "/liar.json", "/secret.json", "/pkjwt.json", "/notjson", "/missing.json"} {
		x := &browser{t: t, env: env, client: srv.URL + path, redirect: chatgptRedirect}
		resp, page := x.authorize(x.query(verifierA))
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(page, "invalid_request") {
			t.Fatalf("%s: %d\n%s", path, resp.StatusCode, page)
		}
		if resp.Header.Get("Location") != "" {
			t.Fatalf("%s: redirected to an unvalidated URI: %v", path, resp.Header)
		}
	}

	// A document naming another client caches nothing under that name.
	var stored int
	if err := env.Hub.DB.QueryRow(`SELECT count(*) FROM oauth_clients WHERE client_id = 'https://elsewhere.example/x.json'`).Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("stored a client it did not fetch: %d (%v)", stored, err)
	}

	// The production policy never reaches a loopback address.
	before := hits.Load()
	env.OAuth.Egress = egress.Policy{}
	x := &browser{t: t, env: env, client: srv.URL + "/fresh.json", redirect: chatgptRedirect}
	if resp, page := x.authorize(x.query(verifierA)); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("production egress: %d\n%s", resp.StatusCode, page)
	}
	if hits.Load() != before {
		t.Fatal("production policy connected to a private address")
	}
}

// A CIMD document must not redirect the hub anywhere.
func TestCIMDRedirectRefused(t *testing.T) {
	env := testhub.Start(t)
	var target atomic.Int32
	inner := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { target.Add(1) }))
	t.Cleanup(inner.Close)
	srv := cimdServerRedirecting(t, env, inner.URL)
	x := &browser{t: t, env: env, client: srv.URL + "/c.json", redirect: chatgptRedirect}
	if resp, page := x.authorize(x.query(verifierA)); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("redirecting CIMD: %d\n%s", resp.StatusCode, page)
	}
	if target.Load() != 0 {
		t.Fatal("the hub followed a redirect")
	}
}

// cimdServerRedirecting is a TLS server trusted by the hub's CIMD egress that
// answers everything with a redirect to target.
func cimdServerRedirecting(t *testing.T, env *testhub.Env, target string) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target, http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	env.OAuth.Egress = egress.Policy{AllowPrivate: true, RootCAs: pool}
	return srv
}

func TestResourceMismatch(t *testing.T) {
	env := testhub.Start(t)
	b := newBrowser(t, env)
	peer := newDot(t, env, "res-dot")
	code := b.code(verifierA, linkCode(t, env, peer))

	wantError(t, token(t, env, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {b.redirect},
		"client_id": {b.client}, "code_verifier": {verifierA}, "resource": {"https://other/mcp"},
	}), "invalid_target")

	// The refused request did not spend the code.
	got := b.exchange(code, verifierA)
	if got.status != http.StatusOK {
		t.Fatalf("exchange: %d %s", got.status, got.Error)
	}

	// Refresh checks it too, without burning the token.
	wantError(t, token(t, env, url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {got.RefreshToken}, "resource": {"https://other/mcp"},
	}), "invalid_target")
	if again := b.refresh(got.RefreshToken); again.status != http.StatusOK {
		t.Fatalf("refresh after a refused resource: %d %s", again.status, again.Error)
	}

	// authorize refuses it through the validated redirect.
	q := b.query(verifierA)
	q.Set("resource", "https://other/mcp")
	resp, body := b.authorize(q)
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("authorize resource: %d %s", resp.StatusCode, body)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || loc.Query().Get("error") != "invalid_target" || loc.Query().Get("state") != "st-123" {
		t.Fatalf("Location = %v", resp.Header.Get("Location"))
	}

	// An access token bound to another resource is refused on /mcp.
	if _, err := env.Hub.DB.Exec(`UPDATE oauth_tokens SET resource = 'https://other/mcp' WHERE kind = 'access'`); err != nil {
		t.Fatal(err)
	}
	if resp, body := discover(t, env, got.AccessToken); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("token for another resource: %d %s", resp.StatusCode, body)
	}
}

func TestPKCERequired(t *testing.T) {
	env := testhub.Start(t)
	b := newBrowser(t, env)
	for name, edit := range map[string]func(url.Values){
		"no challenge": func(q url.Values) { q.Del("code_challenge") },
		"no method":    func(q url.Values) { q.Del("code_challenge_method") },
		"plain":        func(q url.Values) { q.Set("code_challenge_method", "plain") },
		"short":        func(q url.Values) { q.Set("code_challenge", "abc") },
		"not base64":   func(q url.Values) { q.Set("code_challenge", strings.Repeat("!", 43)) },
	} {
		q := b.query(verifierA)
		edit(q)
		resp, body := b.authorize(q)
		if resp.StatusCode != http.StatusFound {
			t.Fatalf("%s: %d %s", name, resp.StatusCode, body)
		}
		loc, err := url.Parse(resp.Header.Get("Location"))
		if err != nil || loc.Query().Get("error") != "invalid_request" {
			t.Fatalf("%s: Location = %v", name, resp.Header.Get("Location"))
		}
	}
	q := b.query(verifierA)
	q.Set("response_type", "token")
	resp, _ := b.authorize(q)
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if loc == nil || loc.Query().Get("error") != "unsupported_response_type" {
		t.Fatalf("response_type=token: Location = %v", resp.Header.Get("Location"))
	}
	q = b.query(verifierA)
	q.Set("scope", "vecnet admin")
	resp, _ = b.authorize(q)
	loc, _ = url.Parse(resp.Header.Get("Location"))
	if loc == nil || loc.Query().Get("error") != "invalid_scope" {
		t.Fatalf("scope: Location = %v", resp.Header.Get("Location"))
	}

	// A malformed verifier never matches, even when its hash does.
	peer := newDot(t, env, "pkce-dot")
	short := "short"
	b2 := newBrowser(t, env)
	resp, page := b2.authorize(b2.query(short))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authorize: %d %s", resp.StatusCode, page)
	}
	cresp, body := b2.consent(sealedRequest(t, page), linkCode(t, env, peer))
	if cresp.StatusCode != http.StatusFound {
		t.Fatalf("consent: %d %s", cresp.StatusCode, body)
	}
	cloc, _ := url.Parse(cresp.Header.Get("Location"))
	wantError(t, b2.exchange(cloc.Query().Get("code"), short), "invalid_grant")
}

func TestRedirectURIRules(t *testing.T) {
	env := testhub.Start(t)

	// testhub adds the loopback pattern; these all stay refused.
	for _, uri := range []string{
		"https://evil.example/cb",
		"https://chatgpt.com/connector_platform_oauth_redirect/extra",
		"https://chatgpt.com/connector/oauth/a/b",
		"https://chatgpt.com/connector/oauth/",
		"https://chatgpt.com/connector/oauth/..",
		"https://chatgpt.com/connector/oauth/a%2fb",
		"https://chatgpt.com.evil.example/connector/oauth/abc",
		"http://chatgpt.com/connector_platform_oauth_redirect",
		"http://127.0.0.1:8080@evil.example/cb",
		"http://user@127.0.0.1:8080/cb",
		"http://127.0.0.1/cb",
		"http://127.0.0.1:/cb",
		"http://127.0.0.1:99999/cb",
		"http://127.0.0.1:0x50/cb",
		"http://127.0.0.1.evil.example:80/cb",
		"http://localhost:8080/cb",
		"https://127.0.0.1:8080/cb",
		"http://127.0.0.1:8080/cb#frag",
	} {
		resp, body := env.Do("", "POST", "/oauth/register", map[string]any{"redirect_uris": []string{chatgptRedirect, uri}})
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "invalid_redirect_uri") {
			t.Errorf("register %s: %d %s", uri, resp.StatusCode, body)
		}
	}
	for _, uri := range []string{
		chatgptRedirect,
		"https://chatgpt.com/connector/oauth/abc_DEF-123",
		"http://127.0.0.1:54321/callback",
	} {
		register(t, env, uri)
	}

	// The production list has no loopback pattern.
	env.OAuth.AllowedRedirects = oauth.DefaultRedirects
	if resp, body := env.Do("", "POST", "/oauth/register", map[string]any{"redirect_uris": []string{"http://127.0.0.1:54321/callback"}}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("production loopback: %d %s", resp.StatusCode, body)
	}

	// An unregistered redirect_uri never redirects, even one on the allow list.
	b := newBrowser(t, env)
	q := b.query(verifierA)
	q.Set("redirect_uri", "https://chatgpt.com/connector/oauth/other")
	resp, page := b.authorize(q)
	if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Location") != "" {
		t.Fatalf("unregistered redirect: %d %v", resp.StatusCode, resp.Header)
	}
	if !strings.Contains(page, "invalid_request") {
		t.Fatalf("page:\n%s", page)
	}

	// Registration refuses machine-to-machine grants (PROTOCOL §4.5).
	dresp, dbody := env.Do("", "POST", "/oauth/register", map[string]any{
		"redirect_uris": []string{chatgptRedirect}, "grant_types": []string{"client_credentials"},
	})
	if dresp.StatusCode != http.StatusBadRequest || !strings.Contains(string(dbody), "invalid_client_metadata") {
		t.Fatalf("client_credentials: %d %s", dresp.StatusCode, dbody)
	}
	dresp, dbody = env.Do("", "POST", "/oauth/register", map[string]any{"redirect_uris": []string{}})
	if dresp.StatusCode != http.StatusBadRequest {
		t.Fatalf("no redirects: %d %s", dresp.StatusCode, dbody)
	}

	// The token endpoint offers no other grant.
	got := token(t, env, url.Values{"grant_type": {"client_credentials"}, "client_id": {b.client}})
	if got.status != http.StatusBadRequest || got.Error != "unsupported_grant_type" {
		t.Fatalf("client_credentials token: %d %s", got.status, got.Error)
	}
}

func TestDeniedConsent(t *testing.T) {
	env := testhub.Start(t)
	b := newBrowser(t, env)
	resp, page := b.authorize(b.query(verifierA))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authorize: %d", resp.StatusCode)
	}
	rresp, body := postForm(t, env, "/oauth/authorize", url.Values{"request": {sealedRequest(t, page)}}, nil)
	if rresp.StatusCode != http.StatusFound {
		t.Fatalf("deny: %d %s", rresp.StatusCode, body)
	}
	loc, err := url.Parse(rresp.Header.Get("Location"))
	if err != nil || loc.Query().Get("error") != "access_denied" || loc.Query().Get("state") != "st-123" ||
		!strings.HasPrefix(rresp.Header.Get("Location"), chatgptRedirect+"?") {
		t.Fatalf("Location = %v", rresp.Header.Get("Location"))
	}

	// The form is sealed: no field of it can be forged, and it expires.
	if resp, body := postForm(t, env, "/oauth/authorize", url.Values{
		"request": {"v1:AAAA"}, "approve": {"1"}, "link_code": {"ABCDEFGH"},
	}, nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("forged request: %d %s", resp.StatusCode, body)
	}

	// A consent cookie is sealed with the same key; it is no request.
	x := newBrowser(t, env)
	x.code(verifierA, linkCode(t, env, newDot(t, env, "purpose-dot")))
	if resp, body := postForm(t, env, "/oauth/authorize", url.Values{
		"request": {x.cookie.Value}, "approve": {"1"},
	}, nil); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("sealed value of another purpose: %d %s", resp.StatusCode, body)
	}

	// An expired form is refused even with a good link code, which stays
	// unspent.
	env.Now.Advance(16 * time.Minute)
	good := linkCode(t, env, newDot(t, env, "late-dot"))
	if resp, body := b.consent(sealedRequest(t, page), good); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expired request: %d %s", resp.StatusCode, body)
	}
	fresh := newBrowser(t, env)
	fresh.code(verifierA, good)
}

func TestConsentCursorCanonicalOrigin(t *testing.T) {
	const cursor = "https://www.cursor.com/agents/mcp/oauth/callback"
	for _, tc := range []struct {
		name, redirect string
		extend         bool
		origins        []string
	}{
		{"Cursor", cursor, false, []string{"'self'", "https://www.cursor.com", "https://cursor.com"}},
		{"ChatGPT", chatgptRedirect, false, []string{"'self'", "https://chatgpt.com"}},
		{"other www", "https://www.example.com/cb", true, []string{"'self'", "https://www.example.com"}},
		{"lookalike", "https://www.cursor.com.evil.example/cb", true, []string{"'self'", "https://www.cursor.com.evil.example"}},
		{"explicit default port", "https://www.cursor.com:443/cb", true, []string{"'self'", "https://www.cursor.com:443"}},
		{"other port", "https://www.cursor.com:8443/cb", true, []string{"'self'", "https://www.cursor.com:8443"}},
		{"apex extension without inverse", "https://cursor.com/cb", true, []string{"'self'", "https://cursor.com"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testhub.Start(t)
			if tc.extend {
				// An explicit operator extension must not acquire inferred hosts.
				env.OAuth.AllowedRedirects = append(env.OAuth.AllowedRedirects, tc.redirect)
			}
			b := &browser{t: t, env: env, client: register(t, env, tc.redirect), redirect: tc.redirect}
			resp, page := b.authorize(b.query(verifierA))
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("consent HTTP %d", resp.StatusCode)
			}
			want := "default-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action " + strings.Join(tc.origins, " ")
			if resp.Header.Get("Content-Security-Policy") != want {
				t.Error("consent policy differs from exact permitted origin set and hardening directives")
			}
			if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("Referrer-Policy") != "no-referrer" {
				t.Error("consent cache or referrer protection changed")
			}
			// Denial still returns automatically to exactly the registered URI,
			// even when the form policy includes a canonical navigation companion.
			denied, _ := postForm(t, env, "/oauth/authorize", url.Values{"request": {sealedRequest(t, page)}}, nil)
			loc, err := url.Parse(denied.Header.Get("Location"))
			if err != nil || denied.StatusCode != http.StatusFound {
				t.Fatal("denial did not retain the automatic 302 contract")
			}
			q := loc.Query()
			loc.RawQuery = ""
			if loc.String() != tc.redirect || q.Get("error") != "access_denied" || q.Get("code") != "" || q.Get("state") != "st-123" || q.Get("iss") != env.OAuth.Issuer {
				t.Error("denial changed exact destination, error, state, or issuer")
			}
		})
	}
}

func TestConsentCursorCompanionDoesNotAuthorizeRedirects(t *testing.T) {
	env := testhub.Start(t)
	const cursor = "https://www.cursor.com/agents/mcp/oauth/callback"
	b := &browser{t: t, env: env, client: register(t, env, cursor), redirect: cursor}
	for _, redirect := range []string{
		"https://cursor.com/agents/mcp/oauth/callback",
		"http://www.cursor.com/agents/mcp/oauth/callback",
		"https://www.cursor.com:8443/agents/mcp/oauth/callback",
		"https://www.cursor.com.evil.example/agents/mcp/oauth/callback",
		"https://www.cursor.com/agents/mcp/oauth/callback/extra",
	} {
		resp, _ := env.Do("", "POST", "/oauth/register", map[string]any{
			"redirect_uris": []string{redirect}, "token_endpoint_auth_method": "none",
		})
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("unlisted redirect registration HTTP %d", resp.StatusCode)
		}
		q := b.query(verifierA)
		q.Set("redirect_uri", redirect)
		resp, page := b.authorize(q)
		if resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Location") != "" || len(resp.Cookies()) != 0 || requestField.MatchString(page) {
			t.Error("unregistered redirect gained a navigation, cookie, or sealed consent form")
		}
		if resp.Header.Get("Content-Security-Policy") != "default-src 'self'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'; form-action 'self'" {
			t.Error("refused redirect widened dead-end form policy")
		}
	}
}

func TestConsentPageHardening(t *testing.T) {
	env := testhub.Start(t)
	b := newBrowser(t, env)
	resp, page := b.authorize(b.query(verifierA))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authorize: %d", resp.StatusCode)
	}
	csp := resp.Header.Get("Content-Security-Policy")
	for _, want := range []string{"default-src 'self'", "frame-ancestors 'none'", "base-uri 'none'", "form-action 'self' https://chatgpt.com"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q lacks %q", csp, want)
		}
	}
	if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("headers: %v", resp.Header)
	}
	low := strings.ToLower(page)
	for _, bad := range []string{"<script", "<style", " style=", "onclick=", "onsubmit="} {
		if strings.Contains(low, bad) {
			t.Errorf("page contains %q:\n%s", bad, page)
		}
	}
	if !strings.Contains(low, `method="post"`) {
		t.Errorf("no POST form:\n%s", page)
	}
	if !strings.Contains(page, "formnovalidate") {
		t.Errorf("Deny would be blocked by the required link code:\n%s", page)
	}
	if !strings.Contains(page, `href="/oauth/consent.css"`) {
		t.Errorf("no stylesheet link:\n%s", page)
	}
	css, cssBody := get(t, env.URL+"/oauth/consent.css", nil)
	if css.StatusCode != http.StatusOK || !strings.HasPrefix(css.Header.Get("Content-Type"), "text/css") || cssBody == "" {
		t.Fatalf("stylesheet: %d %s", css.StatusCode, css.Header.Get("Content-Type"))
	}

	// Page text is escaped.
	r2, body := env.Do("", "POST", "/oauth/register", map[string]any{
		"client_name": `<img src=x onerror=alert(1)>`, "redirect_uris": []string{chatgptRedirect},
	})
	if r2.StatusCode != http.StatusCreated {
		t.Fatalf("register: %d %s", r2.StatusCode, body)
	}
	var reg struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(body, &reg); err != nil {
		t.Fatal(err)
	}
	x := &browser{t: t, env: env, client: reg.ClientID, redirect: chatgptRedirect}
	if resp, p := x.authorize(x.query(verifierA)); resp.StatusCode != http.StatusOK || strings.Contains(p, "<img") || !strings.Contains(p, "&lt;img") {
		t.Fatalf("client_name not shown escaped: %d\n%s", resp.StatusCode, p)
	}
}

func TestSecretsStoredHashed(t *testing.T) {
	env := testhub.Start(t)
	b := newBrowser(t, env)
	peer := newDot(t, env, "hash-dot")
	link := linkCode(t, env, peer)
	code := b.code(verifierA, link)
	got := b.exchange(code, verifierA)
	if got.status != http.StatusOK {
		t.Fatalf("exchange: %d %s", got.status, got.Error)
	}

	var n int
	check := func(what, q string, hashes ...string) {
		t.Helper()
		for _, h := range hashes {
			if err := env.Hub.DB.QueryRow(q, h).Scan(&n); err != nil || n != 1 {
				t.Fatalf("%s: no row for its hash (%d, %v)", what, n, err)
			}
		}
	}
	check("code", `SELECT count(*) FROM oauth_codes WHERE code_hash = ?`, hash(code))
	check("tokens", `SELECT count(*) FROM oauth_tokens WHERE token_hash = ?`, hash(got.AccessToken), hash(got.RefreshToken))
	// The code is shown grouped ("ABCD-EFGH-JKMN") and stored ungrouped.
	stored := strings.ReplaceAll(link, "-", "")
	check("link", `SELECT count(*) FROM dot_links WHERE code_hash = ?`, hash(stored))

	// No plaintext anywhere, audit included.
	for _, table := range []string{"oauth_codes", "oauth_tokens", "dot_links", "audit"} {
		rows, err := env.Hub.DB.Query(`SELECT * FROM ` + table)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		for rows.Next() {
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			line := fmt.Sprint(vals...)
			for _, secret := range []string{code, link, stored, got.AccessToken, got.RefreshToken} {
				if strings.Contains(line, secret) {
					t.Fatalf("%s holds a plaintext secret: %s", table, line)
				}
			}
		}
		rows.Close()
	}
}

func TestPeerStateEndsAccess(t *testing.T) {
	env := testhub.Start(t)
	b, peer, got := login(t, env)
	ctx := context.Background()

	if err := env.Hub.SetPeerDisabled(ctx, peer, true); err != nil {
		t.Fatal(err)
	}
	if resp, body := discover(t, env, got.AccessToken); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("disabled peer: %d %s", resp.StatusCode, body)
	}
	if err := env.Hub.SetPeerDisabled(ctx, peer, false); err != nil {
		t.Fatal(err)
	}
	if resp, body := discover(t, env, got.AccessToken); resp.StatusCode != http.StatusOK {
		t.Fatalf("re-enabled peer: %d %s", resp.StatusCode, body)
	}

	// The consent cookie stops counting too: the page asks for a link code
	// and Approve alone is refused.
	wantLinkCode := func(when string) {
		t.Helper()
		resp, page := b.authorize(b.query(verifierB))
		if resp.StatusCode != http.StatusOK || !strings.Contains(page, `name="link_code"`) {
			t.Fatalf("%s: %d\n%s", when, resp.StatusCode, page)
		}
		if resp, body := b.consent(sealedRequest(t, page), ""); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: approve without link code: %d %s", when, resp.StatusCode, body)
		}
	}
	if err := env.Hub.SetPeerDisabled(ctx, peer, true); err != nil {
		t.Fatal(err)
	}
	wantLinkCode("disabled peer")
	if err := env.Hub.SetPeerDisabled(ctx, peer, false); err != nil {
		t.Fatal(err)
	}

	// The operator moving the peer away ends the binding.
	prn, _ := env.NewPrincipal("elsewhere")
	if err := env.Hub.MovePeer(ctx, peer, prn); err != nil {
		t.Fatal(err)
	}
	if resp, body := discover(t, env, got.AccessToken); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("moved peer: %d %s", resp.StatusCode, body)
	}
	wantLinkCode("moved peer")

	// A fresh link code binds it again, to a new account (see
	// TestLinkCodeEndsPreviousAccount): the token from before the move is dead.
	again := b.exchange(b.code(verifierB, linkCode(t, env, peer)), verifierB)
	if again.status != http.StatusOK {
		t.Fatalf("relink exchange: %d %s", again.status, again.Error)
	}
	if resp, body := discover(t, env, again.AccessToken); resp.StatusCode != http.StatusOK {
		t.Fatalf("relinked peer: %d %s", resp.StatusCode, body)
	}
	if resp, body := discover(t, env, got.AccessToken); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("token from before the move: %d %s", resp.StatusCode, body)
	}
}

func TestBoundPeerMovesToDotPrincipal(t *testing.T) {
	env := testhub.Start(t)
	_, peer, _ := login(t, env)
	var name, oauthPrn, subject string
	if err := env.Hub.DB.QueryRow(
		`SELECT pr.name, o.prn_id, o.subject FROM oauth_principals o
		 JOIN peers p ON p.peer_id = o.peer_id JOIN principals pr ON pr.prn_id = p.prn_id
		 WHERE o.peer_id = ?`, peer).Scan(&name, &oauthPrn, &subject); err != nil {
		t.Fatal(err)
	}
	if name != "dot:my-dot" {
		t.Fatalf("principal name = %q", name)
	}
	if !strings.HasPrefix(subject, "oauth:") {
		t.Fatalf("subject = %q", subject)
	}
	var got string
	if err := env.Hub.DB.QueryRow(`SELECT prn_id FROM peers WHERE peer_id = ?`, peer).Scan(&got); err != nil || got != oauthPrn {
		t.Fatalf("peer principal = %s (%v), want %s", got, err, oauthPrn)
	}
}

func TestTokenEndpointRejectsMalformed(t *testing.T) {
	env := testhub.Start(t)
	for name, form := range map[string]url.Values{
		"no grant":      {},
		"repeated code": {"grant_type": {"authorization_code"}, "code": {"a", "b"}, "client_id": {"c"}, "redirect_uri": {"r"}, "code_verifier": {verifierA}},
		"no verifier":   {"grant_type": {"authorization_code"}, "code": {"a"}, "client_id": {"c"}, "redirect_uri": {"r"}},
		"no refresh":    {"grant_type": {"refresh_token"}},
	} {
		t.Run(name, func(t *testing.T) { wantError(t, token(t, env, form), "invalid_request") })
	}
	// Parameters in the query are not parameters.
	resp, body := postForm(t, env, "/oauth/token?grant_type=refresh_token&refresh_token=x", url.Values{}, nil)
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(body, "invalid_request") {
		t.Fatalf("query params: %d %s", resp.StatusCode, body)
	}
}

// Nothing about a ChatGPT login reaches the hub, so a link code cannot tell the
// account already bound to its peer from another one. It always starts a new
// account, and the one before it loses everything it held.
func TestLinkCodeEndsPreviousAccount(t *testing.T) {
	for name, moved := range map[string]bool{"still bound": false, "operator moved the peer first": true} {
		t.Run(name, func(t *testing.T) {
			env := testhub.Start(t)
			ctx := context.Background()
			a, peer, old := login(t, env)
			other, _ := env.NewPeer("session", "other")
			unspent := a.code(verifierB, "") // approved, not yet exchanged
			var oldPrn string
			if err := env.Hub.DB.QueryRow(`SELECT prn_id FROM oauth_principals`).Scan(&oldPrn); err != nil {
				t.Fatal(err)
			}
			if moved {
				prn, _ := env.NewPrincipal("elsewhere")
				if err := env.Hub.MovePeer(ctx, peer, prn); err != nil {
					t.Fatal(err)
				}
			}

			b := newBrowser(t, env)
			fresh := b.exchange(b.code(verifierA, linkCode(t, env, peer)), verifierA)
			if fresh.status != http.StatusOK {
				t.Fatalf("exchange: %d %s", fresh.status, fresh.Error)
			}

			if resp, body := discover(t, env, old.AccessToken); resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("old access token: %d %s", resp.StatusCode, body)
			}
			wantError(t, a.refresh(old.RefreshToken), "invalid_grant")
			wantError(t, a.exchange(unspent, verifierB), "invalid_grant")
			resp, page := a.authorize(a.query(verifierB))
			if resp.StatusCode != http.StatusOK || !strings.Contains(page, `name="link_code"`) {
				t.Fatalf("old cookie: %d\n%s", resp.StatusCode, page)
			}
			if resp, body := a.consent(sealedRequest(t, page), ""); resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("old cookie: approve without link code: %d %s", resp.StatusCode, body)
			}

			// The new account is whole, and none of that touched its tokens.
			if s := senderOf(t, env, sendAs(t, env, fresh.AccessToken, "k1", other)); s != peer {
				t.Fatalf("sender = %s, want %s", s, peer)
			}
			rotated := b.refresh(fresh.RefreshToken)
			if rotated.status != http.StatusOK {
				t.Fatalf("new account refresh: %d %s", rotated.status, rotated.Error)
			}
			if resp, body := discover(t, env, rotated.AccessToken); resp.StatusCode != http.StatusOK {
				t.Fatalf("new account: %d %s", resp.StatusCode, body)
			}

			// One row per account: the old one stays, unbound, and owns nothing.
			var rows, oldPeers, audited int
			var newPrn string
			if err := env.Hub.DB.QueryRow(
				`SELECT (SELECT count(*) FROM oauth_principals),
				        (SELECT prn_id FROM oauth_principals WHERE peer_id = ?),
				        (SELECT count(*) FROM peers WHERE prn_id = ?),
				        (SELECT count(*) FROM audit WHERE action = 'oauth_principal_retire')`,
				peer, oldPrn).Scan(&rows, &newPrn, &oldPeers, &audited); err != nil {
				t.Fatal(err)
			}
			if rows != 2 || newPrn == oldPrn || oldPeers != 0 || audited != 1 {
				t.Fatalf("rows=%d new=%s old=%s oldPeers=%d audited=%d", rows, newPrn, oldPrn, oldPeers, audited)
			}
			var owner string
			if err := env.Hub.DB.QueryRow(`SELECT prn_id FROM peers WHERE peer_id = ?`, peer).Scan(&owner); err != nil || owner != newPrn {
				t.Fatalf("peer principal = %s (%v), want %s", owner, err, newPrn)
			}
		})
	}
}

// Only a code or refresh token that was really spent is audited as reuse when
// it is presented again. A newer link code, an archived peer and reuse
// elsewhere in the family also end unspent ones, and a client that goes on
// retrying one of those is not a stolen login.
func TestOnlySpentGrantsAuditedAsReuse(t *testing.T) {
	const (
		tries       = 3
		revokedText = "was revoked; authorize again"
		spentText   = "was already used"
	)
	relink := func(t *testing.T, env *testhub.Env, peer string) {
		t.Helper()
		b := newBrowser(t, env)
		if got := b.exchange(b.code(verifierA, linkCode(t, env, peer)), verifierA); got.status != http.StatusOK {
			t.Fatalf("relink: %d %s", got.status, got.Error)
		}
	}
	archive := func(t *testing.T, env *testhub.Env, peer string) {
		t.Helper()
		if resp, body := env.Do(env.OperatorSecret, "POST", "/v1/admin/peers/"+peer+"/archive", nil); resp.StatusCode != http.StatusNoContent {
			t.Fatalf("archive: %d %s", resp.StatusCode, body)
		}
	}
	rotate := func(t *testing.T, b *browser, rt string) string {
		t.Helper()
		got := b.refresh(rt)
		if got.status != http.StatusOK {
			t.Fatalf("refresh: %d %s", got.status, got.Error)
		}
		return got.RefreshToken
	}
	// Each case ends a grant and returns the call that presents it again.
	for name, c := range map[string]struct {
		end  func(t *testing.T, env *testhub.Env, b *browser, peer, rt string) func() tokens
		rows int
		text string
	}{
		"unspent refresh token, relinked": {func(t *testing.T, env *testhub.Env, b *browser, peer, rt string) func() tokens {
			relink(t, env, peer)
			return func() tokens { return b.refresh(rt) }
		}, 0, revokedText},
		"unspent refresh token, peer archived": {func(t *testing.T, env *testhub.Env, b *browser, peer, rt string) func() tokens {
			archive(t, env, peer)
			return func() tokens { return b.refresh(rt) }
		}, 0, revokedText},
		"unspent refresh token, family reused": {func(t *testing.T, env *testhub.Env, b *browser, peer, rt string) func() tokens {
			latest := rotate(t, b, rt)
			wantError(t, b.refresh(rt), "invalid_grant")
			return func() tokens { return b.refresh(latest) }
		}, 0, revokedText},
		"unspent code, relinked": {func(t *testing.T, env *testhub.Env, b *browser, peer, rt string) func() tokens {
			code := b.code(verifierB, "")
			relink(t, env, peer)
			return func() tokens { return b.exchange(code, verifierB) }
		}, 0, revokedText},
		"spent refresh token": {func(t *testing.T, env *testhub.Env, b *browser, peer, rt string) func() tokens {
			rotate(t, b, rt)
			return func() tokens { return b.refresh(rt) }
		}, tries, spentText},
		"spent refresh token, relinked": {func(t *testing.T, env *testhub.Env, b *browser, peer, rt string) func() tokens {
			rotate(t, b, rt)
			relink(t, env, peer)
			return func() tokens { return b.refresh(rt) }
		}, tries, spentText},
		"spent code, relinked": {func(t *testing.T, env *testhub.Env, b *browser, peer, rt string) func() tokens {
			code := b.code(verifierB, "")
			if got := b.exchange(code, verifierB); got.status != http.StatusOK {
				t.Fatalf("exchange: %d %s", got.status, got.Error)
			}
			relink(t, env, peer)
			return func() tokens { return b.exchange(code, verifierB) }
		}, tries, spentText},
	} {
		t.Run(name, func(t *testing.T) {
			env := testhub.Start(t)
			b, peer, tok := login(t, env)
			present := c.end(t, env, b, peer, tok.RefreshToken)
			audited := func() (n int) {
				t.Helper()
				if err := env.Hub.DB.QueryRow(`SELECT count(*) FROM audit WHERE action = 'oauth_token_reuse'`).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n
			}
			before := audited()
			for range tries {
				got := present()
				wantError(t, got, "invalid_grant")
				if !strings.HasSuffix(got.Description, c.text) {
					t.Errorf("error_description = %q, want it to end %q", got.Description, c.text)
				}
			}
			if n := audited() - before; n != c.rows {
				t.Errorf("%d presentations added %d oauth_token_reuse rows, want %d", tries, n, c.rows)
			}
		})
	}
}

// A token whose row lacks the scope is refused on every call, whatever else
// about it is good (PROTOCOL §4.5).
func TestScopeCheckedOnEveryCall(t *testing.T) {
	env := testhub.Start(t)
	_, _, got := login(t, env)
	if resp, body := discover(t, env, got.AccessToken); resp.StatusCode != http.StatusOK {
		t.Fatalf("discover: %d %s", resp.StatusCode, body)
	}
	if _, err := env.Hub.DB.Exec(`UPDATE oauth_tokens SET scope = 'other' WHERE kind = 'access'`); err != nil {
		t.Fatal(err)
	}
	if resp, body := discover(t, env, got.AccessToken); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("token without the scope: %d %s", resp.StatusCode, body)
	}
}

// resource is optional at both endpoints (RFC 8707 §2): a request without one
// gets a token bound to /mcp just the same.
func TestResourceOptional(t *testing.T) {
	env := testhub.Start(t)
	b := newBrowser(t, env)
	peer := newDot(t, env, "no-resource")
	q := b.query(verifierA)
	q.Del("resource")
	resp, page := b.authorize(q)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authorize: %d %s", resp.StatusCode, page)
	}
	resp, body := b.consent(sealedRequest(t, page), linkCode(t, env, peer))
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("consent: %d %s", resp.StatusCode, body)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	got := token(t, env, url.Values{
		"grant_type": {"authorization_code"}, "code": {loc.Query().Get("code")}, "redirect_uri": {b.redirect},
		"client_id": {b.client}, "code_verifier": {verifierA},
	})
	if got.status != http.StatusOK {
		t.Fatalf("exchange: %d %s", got.status, got.Error)
	}
	again := token(t, env, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {got.RefreshToken}})
	if again.status != http.StatusOK {
		t.Fatalf("refresh: %d %s", again.status, again.Error)
	}
	if resp, body := discover(t, env, again.AccessToken); resp.StatusCode != http.StatusOK {
		t.Fatalf("discover: %d %s", resp.StatusCode, body)
	}
	var unbound int
	if err := env.Hub.DB.QueryRow(`SELECT count(*) FROM oauth_tokens WHERE resource != ?`, env.OAuth.Issuer+"/mcp").Scan(&unbound); err != nil || unbound != 0 {
		t.Fatalf("tokens for another resource: %d (%v)", unbound, err)
	}
}

// wantDeadEnd requires the 400 page, naming code, and no redirect anywhere.
func wantDeadEnd(t *testing.T, resp *http.Response, page, code string) {
	t.Helper()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(page, code) {
		t.Fatalf("%d, want a 400 page naming %s:\n%s", resp.StatusCode, code, page)
	}
	if resp.Header.Get("Location") != "" {
		t.Fatalf("redirected: %v", resp.Header)
	}
}

// A CIMD document is attacker-written: what it says of itself is not enough.
func TestCIMDRefusals(t *testing.T) {
	env := testhub.Start(t)
	const evil = "https://evil.example/cb"
	listing := func(extra, redirect string) string {
		return `{"client_id":"{self}",` + extra + `"redirect_uris":["` + redirect + `"]}`
	}
	srv, hits := cimdServer(t, env, map[string]string{
		"/evil.json":      listing(``, evil),
		"/m2m.json":       listing(`"grant_types":["client_credentials"],`, chatgptRedirect),
		"/big.json":       listing(``, chatgptRedirect) + strings.Repeat(" ", 17<<10),
		"/":               listing(``, chatgptRedirect),
		"/a/../good.json": listing(``, chatgptRedirect),
		"/./good.json":    listing(``, chatgptRedirect),
	})

	// Listed by the document, and still not an address the hub redirects to.
	x := &browser{t: t, env: env, client: srv.URL + "/evil.json", redirect: evil}
	resp, page := x.authorize(x.query(verifierA))
	wantDeadEnd(t, resp, page, "invalid_request")

	for _, path := range []string{"/m2m.json", "/big.json"} {
		x := &browser{t: t, env: env, client: srv.URL + path, redirect: chatgptRedirect}
		resp, page := x.authorize(x.query(verifierA))
		wantDeadEnd(t, resp, page, "invalid_request")
	}

	// A path that is not plain is refused before anything is fetched.
	before := hits.Load()
	for _, id := range []string{srv.URL, srv.URL + "/", srv.URL + "/a/../good.json", srv.URL + "/./good.json"} {
		x := &browser{t: t, env: env, client: id, redirect: chatgptRedirect}
		resp, page := x.authorize(x.query(verifierA))
		wantDeadEnd(t, resp, page, "invalid_request")
	}
	if hits.Load() != before {
		t.Fatalf("fetched %d unplain client ids", hits.Load()-before)
	}
}

// fillClients stores n DCR rows nothing has ever used, made now.
func fillClients(t *testing.T, env *testhub.Env, n int) {
	t.Helper()
	if _, err := env.Hub.DB.Exec(
		`WITH RECURSIVE i(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM i WHERE n < ?)
		 INSERT INTO oauth_clients(client_id, kind, metadata, redirect_uris, created_at)
		 SELECT 'dcr_fill_' || n, 'dcr', '{}', '[]', ? FROM i`,
		n, envelope.FormatTime(env.Now.Now())); err != nil {
		t.Fatal(err)
	}
}

func registerStatus(t *testing.T, env *testhub.Env) int {
	t.Helper()
	resp, _ := env.Do("", "POST", "/oauth/register", map[string]any{"redirect_uris": []string{chatgptRedirect}})
	return resp.StatusCode
}

// Anyone may register, so the cap can be reached by anyone. It refuses new
// clients while the rows are young, then gives up the ones nothing ever used.
func TestClientCap(t *testing.T) {
	env := testhub.Start(t)
	a, _, got := login(t, env)
	pending := newBrowser(t, env)
	pending.code(verifierA, linkCode(t, env, newDot(t, env, "pending-dot")))
	srv, _ := cimdServer(t, env, map[string]string{
		"/c.json": `{"client_id":"{self}","redirect_uris":["` + chatgptRedirect + `"]}`,
	})
	if _, err := env.Hub.DB.Exec(
		`INSERT INTO oauth_clients(client_id, kind, metadata, redirect_uris, created_at) VALUES ('static_x', 'static', '{}', '[]', ?)`,
		envelope.FormatTime(env.Now.Now())); err != nil {
		t.Fatal(err)
	}
	var have int
	if err := env.Hub.DB.QueryRow(`SELECT count(*) FROM oauth_clients`).Scan(&have); err != nil {
		t.Fatal(err)
	}
	fillClients(t, env, oauth.MaxClients-have)

	if code := registerStatus(t, env); code != http.StatusServiceUnavailable {
		t.Fatalf("register at the cap: %d", code)
	}
	x := &browser{t: t, env: env, client: srv.URL + "/c.json", redirect: chatgptRedirect}
	resp, page := x.authorize(x.query(verifierA))
	wantDeadEnd(t, resp, page, "temporarily_unavailable")

	// Clients already stored, and their tokens, carry on.
	if resp, page := a.authorize(a.query(verifierB)); resp.StatusCode != http.StatusOK {
		t.Fatalf("stored client at the cap: %d\n%s", resp.StatusCode, page)
	}
	if resp, body := discover(t, env, got.AccessToken); resp.StatusCode != http.StatusOK {
		t.Fatalf("token at the cap: %d %s", resp.StatusCode, body)
	}

	// A client with a code or a token keeps its row however old it gets.
	env.Now.Advance(oauth.ClientIdleAge + time.Minute)
	if _, err := env.Hub.DB.Exec(`DELETE FROM oauth_codes WHERE client_id = ?`, a.client); err != nil { // as mintCode prunes
		t.Fatal(err)
	}
	if code := registerStatus(t, env); code != http.StatusCreated {
		t.Fatalf("register after the idle age: %d", code)
	}
	var idle, used, static int
	if err := env.Hub.DB.QueryRow(
		`SELECT (SELECT count(*) FROM oauth_clients WHERE client_id LIKE 'dcr_fill_%'),
		        (SELECT count(*) FROM oauth_clients WHERE client_id IN (?, ?)),
		        (SELECT count(*) FROM oauth_clients WHERE client_id = 'static_x')`,
		a.client, pending.client).Scan(&idle, &used, &static); err != nil {
		t.Fatal(err)
	}
	if idle != 0 || used != 2 || static != 1 {
		t.Fatalf("after eviction: idle=%d used=%d static=%d", idle, used, static)
	}
	if resp, page := x.authorize(x.query(verifierA)); resp.StatusCode != http.StatusOK {
		t.Fatalf("new CIMD client after eviction: %d\n%s", resp.StatusCode, page)
	}
}

// The consent cookie is Secure exactly when the hub is served over https.
func TestConsentCookieSecure(t *testing.T) {
	for issuer, want := range map[string]bool{"": false, "https://hub.example": true} {
		t.Run(fmt.Sprint(want), func(t *testing.T) {
			env := testhub.Start(t)
			if issuer != "" {
				env.OAuth.Issuer = issuer
			}
			b := newBrowser(t, env)
			b.code(verifierA, linkCode(t, env, newDot(t, env, "secure-dot")))
			if b.cookie == nil || b.cookie.Secure != want || !b.cookie.HttpOnly {
				t.Fatalf("cookie = %+v, want Secure %v and HttpOnly", b.cookie, want)
			}
		})
	}
}

// The two kinds of sealed value share a key. The fields of a sealed request
// line up with a cookie's (its scope falls where the subject goes), and a page
// hands one to anybody, so only the purpose tells them apart.
func TestSealedValuesKeepTheirPurpose(t *testing.T) {
	env := testhub.Start(t)
	b, _, _ := login(t, env)
	_, page := b.authorize(b.query(verifierB))
	sealed := sealedRequest(t, page)
	if _, err := env.Hub.DB.Exec(`UPDATE oauth_principals SET subject = ?`, oauth.Scope); err != nil {
		t.Fatal(err)
	}
	x := &browser{t: t, env: env, client: b.client, redirect: b.redirect, cookie: &http.Cookie{Name: cookieName, Value: sealed}}
	if resp, page := x.authorize(x.query(verifierA)); resp.StatusCode != http.StatusOK || !strings.Contains(page, `name="link_code"`) {
		t.Fatalf("a request used as the cookie: %d\n%s", resp.StatusCode, page)
	}
	resp, page := b.consent(b.cookie.Value, "")
	wantDeadEnd(t, resp, page, "invalid_request")
}

var (
	formTag   = regexp.MustCompile(`<form\b[^>]*>`)
	buttonTag = regexp.MustCompile(`(?s)<button\b([^>]*)>([^<]*)</button>`)
)

// The page a browser renders does what the tests' direct POSTs assume.
func TestConsentPageControls(t *testing.T) {
	env := testhub.Start(t)
	b := newBrowser(t, env)
	resp, page := b.authorize(b.query(verifierA))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authorize: %d", resp.StatusCode)
	}
	if h := resp.Header; h.Get("X-Content-Type-Options") != "nosniff" || h.Get("X-Frame-Options") != "DENY" {
		t.Errorf("headers: %v", h)
	}
	form := formTag.FindString(page)
	if !strings.Contains(form, `method="post"`) || !strings.Contains(form, `action="/oauth/authorize"`) {
		t.Errorf("form tag = %q", form)
	}
	if !strings.Contains(page, "<strong>chatgpt.com</strong>") {
		t.Errorf("page does not name the redirect host:\n%s", page)
	}
	seen := map[string]string{}
	for _, m := range buttonTag.FindAllStringSubmatch(page, -1) {
		seen[strings.TrimSpace(m[2])] = m[1]
	}
	if a := seen["Approve"]; !strings.Contains(a, `name="approve"`) || !strings.Contains(a, `value="1"`) {
		t.Errorf("Approve button = %q", a)
	}
	if d, ok := seen["Deny"]; !ok || strings.Contains(d, "approve") || !strings.Contains(d, "formnovalidate") {
		t.Errorf("Deny button = %q (present %v); it must not submit approve", d, ok)
	}
}

// The default https port only, outside the dev override: no DNS, no fetch.
func TestCIMDPortRule(t *testing.T) {
	env := testhub.Start(t)
	var lookups atomic.Int32
	env.OAuth.Egress = egress.Policy{Resolver: func(context.Context, string) ([]net.IP, error) {
		lookups.Add(1)
		return nil, errors.New("no such host")
	}}
	x := &browser{t: t, env: env, client: "https://client.example:8443/c.json", redirect: chatgptRedirect}
	resp, page := x.authorize(x.query(verifierA))
	wantDeadEnd(t, resp, page, "invalid_request")
	if n := lookups.Load(); n != 0 {
		t.Fatalf("resolved a refused port %d times", n)
	}
	x = &browser{t: t, env: env, client: "https://client.example:443/c.json", redirect: chatgptRedirect}
	resp, page = x.authorize(x.query(verifierA))
	wantDeadEnd(t, resp, page, "invalid_request")
	if n := lookups.Load(); n != 1 {
		t.Fatalf("port 443 resolved %d times, want it tried", n)
	}
}

// A URL that failed is not fetched again for a while.
func TestCIMDFailureRemembered(t *testing.T) {
	env := testhub.Start(t)
	srv, hits := cimdServer(t, env, map[string]string{})
	x := &browser{t: t, env: env, client: srv.URL + "/gone.json", redirect: chatgptRedirect}
	for range 3 {
		resp, page := x.authorize(x.query(verifierA))
		wantDeadEnd(t, resp, page, "invalid_request")
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("fetches = %d, want 1", n)
	}
	env.Now.Advance(2 * time.Minute)
	x.authorize(x.query(verifierA))
	if n := hits.Load(); n != 2 {
		t.Fatalf("fetches after the wait = %d, want 2", n)
	}
}

func TestCIMDFetchesCapped(t *testing.T) {
	var g oauth.CIMDGate
	now := time.Now()
	for i := range oauth.CIMDMaxFetches {
		if !g.Enter(fmt.Sprint("u", i), now) {
			t.Fatalf("fetch %d refused", i)
		}
	}
	if g.Enter("over", now) {
		t.Fatal("a fetch past the cap ran")
	}
	g.Leave("u0", true, now)
	if !g.Enter("over", now) {
		t.Fatal("a slot freed and the fetch was still refused")
	}
}

// A returning principal's cookie approves any client, and the client's name
// is its own, so the page warns when the client is not the one it approved.
func TestReturningPrincipalWarnedOfNewClient(t *testing.T) {
	const warning = "You have not approved this application"
	env := testhub.Start(t)
	b, peer, _ := login(t, env)
	if _, page := b.authorize(b.query(verifierB)); strings.Contains(page, warning) {
		t.Fatalf("warned on the client it approved:\n%s", page)
	}
	c := &browser{t: t, env: env, client: register(t, env, chatgptRedirect), redirect: chatgptRedirect, cookie: b.cookie}
	_, page := c.authorize(c.query(verifierB))
	if !strings.Contains(page, warning) {
		t.Fatalf("no warning for another client:\n%s", page)
	}
	// A wrong link code brings the form back, still able to approve the peer
	// it names, so it still warns.
	resp, retry := c.consent(sealedRequest(t, page), "ABCD-EFGH-JKMN")
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(retry, "That link code is not valid.") || !strings.Contains(retry, peer) {
		t.Fatalf("retry page: %d\n%s", resp.StatusCode, retry)
	}
	if !strings.Contains(retry, warning) {
		t.Fatalf("no warning on the retry page:\n%s", retry)
	}
	// So does the page for a form that showed another peer.
	first := &browser{t: t, env: env, client: c.client, redirect: chatgptRedirect}
	_, page = first.authorize(first.query(verifierB))
	first.cookie = b.cookie
	resp, changed := first.consent(sealedRequest(t, page), "")
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(changed, "The peer this browser would approve changed.") || !strings.Contains(changed, warning) {
		t.Fatalf("refreshed page: %d\n%s", resp.StatusCode, changed)
	}
	_, page = b.authorize(b.query(verifierB))
	if _, retry := b.consent(sealedRequest(t, page), "ABCD-EFGH-JKMN"); strings.Contains(retry, warning) {
		t.Fatalf("retry page warned on the client it approved:\n%s", retry)
	}
	n := newBrowser(t, env)
	_, page = n.authorize(n.query(verifierB))
	if strings.Contains(page, warning) {
		t.Fatalf("warned at a first login:\n%s", page)
	}
	if _, retry := n.consent(sealedRequest(t, page), "ABCD-EFGH-JKMN"); strings.Contains(retry, warning) {
		t.Fatalf("retry page warned at a first login:\n%s", retry)
	}
}

// A guess costs a read, not the store's write lock: it is refused with the same
// reusable form without opening a transaction, which a held lock would stall.
func TestLinkGuessTakesNoWriteLock(t *testing.T) {
	env := testhub.Start(t)
	b := newBrowser(t, env)
	_, page := b.authorize(b.query(verifierA))
	request := sealedRequest(t, page)

	unlock := make(chan struct{})
	locked := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- env.Hub.DB.Tx(context.Background(), func(*sql.Tx) error {
			close(locked)
			<-unlock
			return nil
		})
	}()
	<-locked
	defer func() {
		close(unlock)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	for _, guess := range []string{"", "short", "ABCDEFGH", "ILO01ILO"} {
		finished := make(chan int, 1)
		go func() {
			resp, _ := b.consent(request, guess)
			finished <- resp.StatusCode
		}()
		select {
		case status := <-finished:
			if status != http.StatusBadRequest {
				t.Fatalf("guess %q = %d, want 400", guess, status)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("guess %q waited on the write lock", guess)
		}
	}
}

// A parameter given twice has no one meaning, at either end of the flow.
func TestAuthorizeRefusesRepeatedParameters(t *testing.T) {
	env := testhub.Start(t)
	b := newBrowser(t, env)
	q := b.query(verifierA)
	q["state"] = []string{"one", "two"}
	resp, page := b.authorize(q)
	wantDeadEnd(t, resp, page, "invalid_request")

	_, page = b.authorize(b.query(verifierA))
	resp, page = postForm(t, env, "/oauth/authorize", url.Values{
		"request": {sealedRequest(t, page)}, "approve": {"1"}, "link_code": {"ABCDEFGH", "HGFEDCBA"},
	}, nil)
	wantDeadEnd(t, resp, page, "invalid_request")
}

func TestRefreshRefusesAnotherScope(t *testing.T) {
	env := testhub.Start(t)
	b, _, tok := login(t, env)
	got := token(t, env, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tok.RefreshToken}, "scope": {"admin"}})
	wantError(t, got, "invalid_scope")
	// Refused before it could spend the token.
	if fresh := b.refresh(tok.RefreshToken); fresh.status != http.StatusOK {
		t.Fatalf("refresh after the refusal: %d %s", fresh.status, fresh.Error)
	}
}

// A CIMD client_id is an attacker-chosen URL that may carry a credential in its
// path or query. Refresh-token reuse names the client in the log and the
// append-only audit table by host and hash, never by that URL.
func TestCIMDRefreshReuseNeverRecordsClientURL(t *testing.T) {
	env := testhub.Start(t)
	secret := "vn_peer_" + strings.Repeat("A", 43)
	doc := `{"client_id":"{self}?k=` + secret + `","client_name":"CIMD reuse","redirect_uris":["` + chatgptRedirect + `"],` +
		`"grant_types":["authorization_code","refresh_token"],"token_endpoint_auth_method":"none"}`
	srv, _ := cimdServer(t, env, map[string]string{"/c.json": doc})
	var logs strings.Builder
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })

	b := &browser{t: t, env: env, client: srv.URL + "/c.json?k=" + secret, redirect: chatgptRedirect}
	peer := newDot(t, env, "cimd-reuse")
	first := b.exchange(b.code(verifierA, linkCode(t, env, peer)), verifierA)
	if first.status != http.StatusOK {
		t.Fatalf("CIMD exchange: %d %s", first.status, first.Error)
	}
	if second := b.refresh(first.RefreshToken); second.status != http.StatusOK {
		t.Fatalf("refresh: %d %s", second.status, second.Error)
	}
	wantError(t, b.refresh(first.RefreshToken), "invalid_grant") // reuse

	rows, err := env.Hub.DB.Query(`SELECT target_ids FROM audit WHERE action = 'oauth_token_reuse'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var targets string
		if err := rows.Scan(&targets); err != nil {
			t.Fatal(err)
		}
		n++
		if strings.Contains(targets, secret) || strings.Contains(targets, "/c.json") {
			t.Fatalf("audit target names the client URL: %s", targets)
		}
		if !strings.Contains(targets, "cimd:") {
			t.Fatalf("audit target lost the client: %s", targets)
		}
	}
	if n != 1 {
		t.Fatalf("oauth_token_reuse audit rows = %d, want 1", n)
	}
	if strings.Contains(logs.String(), secret) || !strings.Contains(logs.String(), "token reuse") {
		t.Fatalf("reuse log names the client URL or is missing:\n%s", logs.String())
	}
}

// A Cursor-hosted Grok Bot can complete DCR + PKCE using its own peer kind.
func TestGrokbotOAuthLink(t *testing.T) {
	env := testhub.Start(t)
	peer, oldBearer := env.NewPeer("grokbot", "oauth-grok")
	redirect := "https://www.cursor.com/agents/mcp/oauth/callback"
	b := &browser{t: t, env: env, client: register(t, env, redirect), redirect: redirect}
	tok := b.exchange(b.code(verifierA, linkCode(t, env, peer)), verifierA)
	if tok.status != http.StatusOK {
		t.Fatalf("exchange: HTTP %d", tok.status)
	}
	me := tool(t, env, tok.AccessToken, "vecnet_whoami", map[string]any{})
	if me["kind"] != "peer" || me["id"] != peer || me["peer_id"] != peer {
		t.Fatalf("wrong linked identity: %v", me)
	}
	guide := tool(t, env, tok.AccessToken, "vecnet_guide", map[string]any{})
	text, _ := guide["text"].(string)
	if guide["caller_kind"] != "grokbot" || !strings.Contains(text, "webhook-triggered Grok Bot routine") {
		t.Fatal("wrong Grok Bot guide")
	}
	for _, forbidden := range []string{"ChatGPT", "Work chat", "Cloud", "Rescan"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("Grok Bot guide contains %q", forbidden)
		}
	}
	// Binding revokes the previous bearer just as it does for dots.
	if resp, _ := env.Do(oldBearer, "GET", "/v1/peers/me", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("old bearer: HTTP %d", resp.StatusCode)
	}
	// The normal OAuth inbox and send handlers retain their existing semantics.
	recipient, _ := env.NewPeer("session", "grok-recipient")
	sendAs(t, env, tok.AccessToken, "grok-oauth-send", recipient)
	tool(t, env, tok.AccessToken, "vecnet_inbox", map[string]any{})
	fresh := b.refresh(tok.RefreshToken)
	if fresh.status != http.StatusOK {
		t.Fatalf("refresh: HTTP %d", fresh.status)
	}
	me = tool(t, env, fresh.AccessToken, "vecnet_whoami", map[string]any{})
	if me["id"] != peer {
		t.Fatal("refresh changed linked identity")
	}
	if err := env.Hub.SetPeerDisabled(context.Background(), peer, true); err != nil {
		t.Fatal(err)
	}
	if resp, _ := discover(t, env, fresh.AccessToken); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("disabled OAuth peer: HTTP %d", resp.StatusCode)
	}
}
