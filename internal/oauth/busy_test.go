package oauth_test

import (
	"encoding/json"
	"net/http"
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
