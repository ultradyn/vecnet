package cli_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/mcpserver"
	"github.com/XertroV/vecnet/internal/testhub"
)

func relayRevision(id int, method, version string, params map[string]any) string {
	if params == nil {
		params = map[string]any{}
	}
	params["_meta"] = map[string]any{relayMetaKey: version}
	return relayLine(id, method, params)
}

// A client whose newest revision the hub does not serve reads the ones it can
// use from the hub's refusal, so the relay must not hide that.
func TestMCPRelayNegotiatesDown(t *testing.T) {
	env := testhub.Start(t)
	prn, secret := env.NewPrincipal("relay principal")
	peer, _, err := env.Hub.AddPeer(t.Context(), "session", "P1", prn)
	if err != nil {
		t.Fatal(err)
	}
	const unknown = "2027-01-01"
	whoami := map[string]any{"name": "vecnet_whoami", "arguments": map[string]any{}}
	code, out, errs := relayRun(t, profileUser(t, env.URL, secret), strings.Join([]string{
		relayRevision(1, "server/discover", unknown, nil),
		// Under --as the relay asks for the catalogue first; the refusal of
		// that request is the answer to the call.
		relayRevision(2, "tools/call", unknown, whoami),
		relayRevision(3, "server/discover", mcpserver.ProtoCurrent, nil),
		relayRevision(4, "no/such/method", mcpserver.ProtoCurrent, nil),
	}, "\n")+"\n", "--as", peer)
	if code != 0 || errs != "" {
		t.Fatalf("exit %d, stderr %s", code, errs)
	}
	replies := relayReplies(t, out)
	relayIDs(t, replies, 1, 2, 3, 4)
	for i, line := range nonEmptyLines(out)[:2] {
		var r struct {
			Error struct {
				Code int
				Data struct {
					Supported []string
					Requested string
				}
			}
		}
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatal(err)
		}
		if r.Error.Code != -32022 || !slices.Equal(r.Error.Data.Supported, mcpserver.SupportedVersions) || r.Error.Data.Requested != unknown {
			t.Errorf("reply %d = %s", i+1, line)
		}
	}
	if replies[2].Error != nil {
		t.Errorf("discover with a served revision: %+v", replies[2].Error)
	}
	relayError(t, replies[3], -32601, "method not found")
}

// Of a refusal the relay prints the code, a short clean message and the
// version lists. Anything that is not such a refusal of this very request is
// answered as before.
func TestMCPRelayRefusalIsBounded(t *testing.T) {
	const secret = "relay-test-secret"
	reply := func(code int, message, data string) string {
		m, _ := json.Marshal(message)
		return fmt.Sprintf(`{"error":{"code":%d,"message":%s,"data":%s},"id":2,"jsonrpc":"2.0"}`, code, m, data)
	}
	const requested = `"data":{"requested":"2026-07-28"`
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string // the error member
	}{
		{"extra data", 400, reply(-32022, "unsupported", `{"supported":["2026-07-28"],"supportedVersions":["2025-11-25"],"requested":"hub text","note":"hub text"}`),
			`{"code":-32022,` + requested + `,"supported":["2026-07-28"],"supportedVersions":["2025-11-25"]},"message":"unsupported"}`},
		{"odd versions", 400, reply(-32022, "unsupported", `{"supported":["2026-07-28","`+secret+`","two words","","`+strings.Repeat("9", 40)+`"],"supportedVersions":"2025-11-25"}`),
			`{"code":-32022,` + requested + `,"supported":["2026-07-28"]},"message":"unsupported"}`},
		{"many versions", 400, reply(-32022, "unsupported", `{"supported":[`+strings.Repeat(`"1",`, 100)+`"1"]}`),
			`{"code":-32022,` + requested + `,"supported":[` + strings.Repeat(`"1",`, 15) + `"1"]},"message":"unsupported"}`},
		{"no data", 400, `{"jsonrpc":"2.0","id":2,"error":{"code":-32022,"message":"unsupported"}}`,
			`{"code":-32022,` + requested + `},"message":"unsupported"}`},
		{"data elsewhere", 400, reply(-32020, "mismatch", `{"supported":["2026-07-28"]}`),
			`{"code":-32020,"message":"mismatch"}`},
		{"data of another shape", 400, reply(-32022, "unsupported", `"hub text"`),
			`{"code":-32022,` + requested + `},"message":"unsupported"}`},
		{"long message", 404, reply(-32601, "a\x1b[2J\n"+strings.Repeat("é", 500), "null"),
			`{"code":-32601,"message":"a [2J ` + strings.Repeat("é", 194) + `"}`},
		{"secret in message", 400, reply(-32020, "Authorization: Bearer "+secret, "null"),
			`{"code":-32020,"message":"the hub refused the request"}`},
		{"empty message", 400, reply(-32020, "", "null"),
			`{"code":-32020,"message":"the hub refused the request"}`},

		{"no revision in the body", 400, reply(-32602, "server/discover needs it", "null"),
			`{"code":-32602,"message":"server/discover needs it"}`},

		{"another code", 400, reply(-32000, "hub text", "null"), `{"code":-32603,"message":"vecnet relay: hub answered 400 http_400"}`},
		{"another id", 400, strings.Replace(reply(-32022, "hub text", "null"), `"id":2`, `"id":"2"`, 1), `{"code":-32603,"message":"vecnet relay: hub answered 400 http_400"}`},
		{"no id", 400, strings.Replace(reply(-32022, "hub text", "null"), `"id":2`, `"id":null`, 1), `{"code":-32603,"message":"vecnet relay: hub answered 400 http_400"}`},
		{"not 2.0", 400, strings.Replace(reply(-32022, "hub text", "null"), `"2.0"`, `"1.0"`, 1), `{"code":-32603,"message":"vecnet relay: hub answered 400 http_400"}`},
		{"with a result", 400, strings.Replace(reply(-32022, "hub text", "null"), `"id"`, `"result":{},"id"`, 1), `{"code":-32603,"message":"vecnet relay: hub answered 400 http_400"}`},
		{"hub envelope", 400, `{"error":{"code":"bad_request","message":"hub text","details":{}}}`, `{"code":-32603,"message":"vecnet relay: hub answered 400 bad_request"}`},
		{"not JSON", 404, `<html>hub text</html>`, `{"code":-32603,"message":"vecnet relay: hub answered 404 http_404"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := relayFake(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			code, out, errs := relayRun(t, profileUser(t, server.URL, secret), relayCurrent(2, "server/discover", nil)+"\n")
			if want := `{"error":` + tc.want + `,"id":2,"jsonrpc":"2.0"}` + "\n"; code != 0 || errs != "" || out != want {
				t.Fatalf("exit %d, stderr %q\nstdout %s\nwant   %s", code, errs, out, want)
			}
		})
	}
}

// A refused initialize during session recovery says nothing about the request
// that is waiting for it.
func TestMCPRelayRecoveryRefusalIsNotTheAnswer(t *testing.T) {
	calls := 0
	server := relayFake(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		req := relayRequest(t, r)
		switch calls {
		case 1:
			w.Header().Set("Mcp-Session-Id", "s1")
			relayResult(w, req["id"], map[string]any{"protocolVersion": "2025-11-25"})
		case 2:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":{"code":"session_not_found","message":"gone"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"method not found"}}`, req["id"])
		}
	})
	replies := relayOK(t, profileUser(t, server.URL, "relay-test-secret"), []string{relayInit("2025-11-25"), relayLine(2, "ping", nil)})
	relayIDs(t, replies, 1, 2)
	relayError(t, replies[1], -32603, "vecnet relay: hub answered 404 http_404")
	if calls != 3 {
		t.Fatalf("%d requests, want 3", calls)
	}
}

// Nor does a refused tools/list, which only the relay asked for, make the
// client's tools/call an unknown method or its parameters invalid.
func TestMCPRelayCatalogueRefusalIsNotTheAnswer(t *testing.T) {
	for code, status := range map[int]int{-32601: http.StatusNotFound, -32602: http.StatusBadRequest} {
		server := relayFake(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":%d,"message":"hub text"}}`, relayRequest(t, r)["id"], code)
		})
		replies := relayOK(t, profileUser(t, server.URL, "relay-test-secret"), []string{relayCall(2, "vecnet_whoami", map[string]any{})}, "--as", "peer_"+strings.Repeat("0", 26))
		relayIDs(t, replies, 2)
		relayError(t, replies[0], -32603, fmt.Sprintf("vecnet relay: hub answered %d http_%d", status, status))
	}
}
