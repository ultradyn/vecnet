package mcpserver_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/mcpserver"
	"github.com/XertroV/vecnet/internal/testhub"
	"github.com/XertroV/vecnet/internal/webhook"
)

// repeatJSON is a JSON array of n copies of item.
func repeatJSON(item string, n int) string {
	return "[" + strings.TrimSuffix(strings.Repeat(item+",", n), ",") + "]"
}

// wantInvalidAt fails unless r is a -32602 answer naming path.
func wantInvalidAt(t *testing.T, status int, r rpcResp, path string) {
	t.Helper()
	if status != http.StatusOK || r.Error == nil || r.Error.Code != mcpserver.ErrInvalidParams {
		t.Fatalf("HTTP %d, error %+v, want -32602 at %q", status, r.Error, path)
	}
	var data struct {
		Path *string `json:"path"`
	}
	if err := json.Unmarshal(r.Error.Data, &data); err != nil || data.Path == nil || *data.Path != path {
		t.Fatalf("data %s, want path %q", r.Error.Data, path)
	}
}

func TestToolArgumentsOutsideLimits(t *testing.T) {
	env := testhub.Start(t)
	a, secret := env.NewPeer("session", "a1")
	deep := strings.Repeat("[", 1100) + strings.Repeat("]", 1100)
	send := `{"idempotency_key":"k1","priority":"wake","content":{"text":"hi"},"recipients":["` + a + `"],`
	for _, tc := range []struct{ tool, args, path string }{
		{"vecnet_inbox", `{"limit":1e999999}`, "/limit"},
		{"vecnet_inbox", `{"limit":1e9999999}`, "/limit"},
		{"vecnet_send", send + `"attachments":` + repeatJSON(`{"size":1e999999}`, 16) + `}`, "/attachments/0/size"},
		{"vecnet_send", send + `"attachments":` + repeatJSON(`{"size":1e999999}`, 200) + `}`, "/attachments"},
		{"vecnet_send", send + `"metadata":{"private-key":1e400}}`, "/metadata/<unknown>"},
		{"vecnet_group_create", `{"members":` + repeatJSON("0", 125_000) + `}`, "/members"},
		{"vecnet_presence", `{"state":"idle","at":"2026-01-01T00:00:00.000Z","capabilities":` + repeatJSON("0", 60_000) + `}`, "/capabilities"},
		{"vecnet_presence", `{"state":"idle","at":"2026-01-01T00:00:00.000Z","quota":{"x":1e400}}`, "/quota/<unknown>"},
		{"vecnet_presence", `{"state":"idle","at":"2026-01-01T00:00:00.000Z","quota":{"x":` + deep + `}}`, "/quota/<unknown>"},
		{"vecnet_send", send + `"metadata":{"private-key":` + deep + `}}`, "/metadata/<unknown>"},
		{"vecnet_send", send + `"job_request":{"version":1,"job_key":"k","operation":"o","instructions":"i","input":{"x":` + deep + `}}}`, "/job_request/input/<unknown>"},
	} {
		status, r := rpcVerbatim(t, env, secret, tc.tool, tc.args)
		wantInvalidAt(t, status, r, tc.path)
	}
}

func TestPresenceToolQuotaByteCap(t *testing.T) {
	env := testhub.Start(t)
	_, secret := env.NewPeer("session", "a1")
	res := callTool(t, env, secret, "vecnet_presence", map[string]any{
		"state": "idle", "at": "2026-01-01T00:00:00.000Z", "quota": map[string]any{"x": strings.Repeat("q", 4096)},
	})
	var body struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(res.StructuredContent, &body); err != nil {
		t.Fatal(err)
	}
	if !res.IsError || body.Error.Code != "payload_too_large" || body.Error.Details["field"] != "quota" || body.Error.Details["limit"] != 4096.0 {
		t.Fatalf("result = %s", res.StructuredContent)
	}
}

// The schema library panics while hashing more than 20 unique items when one
// is a number math/big refuses; the client then saw a dropped connection.
func TestSubscribeTypesHugeExponent(t *testing.T) {
	env := testhub.Start(t)
	_, secret := env.NewPeer("session", "d")
	cb := testhub.NewCallback(t)
	for _, n := range []int{20, 21} {
		for _, method := range []string{"events/subscribe", "events/unsubscribe"} {
			t.Run(fmt.Sprint(method, n), func(t *testing.T) {
				r := rpc2026(t, env, secret, method, subParams(cb.URL, webhook.NewSecret(),
					map[string]any{"arguments": map[string]any{"types": json.RawMessage(repeatJSON("1e9999999", n))}}))
				wantInvalidAt(t, http.StatusOK, r, "/types/0")
			})
		}
	}
}
