package cli_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/testhub"
)

func TestCLIAndMCPRelayAddExpiredThreadAdviceForOlderHub(t *testing.T) {
	const (
		expAt  = "2026-11-05T09:30:00.000Z"
		thrID  = "thr_01ARZ3NDEKTSV4RRFFQ69G5FAV"
		msgID  = "msg_01ARZ3NDEKTSV4RRFFQ69G5FAV"
		peerID = "peer_01ARZ3NDEKTSV4RRFFQ69G5FAV"
	)

	t.Run("reply and send --thread add advice by code expired, not by message text", func(t *testing.T) {
		var details map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/hub/identity" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if r.Method == http.MethodPost && r.URL.Path == "/v1/messages" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnprocessableEntity)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{
						"code":    "expired",
						"message": "legacy prose with different words",
						"details": details,
					},
				})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		u := profileUser(t, srv.URL, "vn_peer_testsecret")

		details = map[string]any{"expires_at": expAt, "in_reply_to": msgID}
		for _, args := range [][]string{
			{"reply", msgID, "--thread", thrID, "late reply", "--wake"},
			{"send", "--thread", thrID, "late followup", "--wake"},
			{"send", peerID, "--reply-to", msgID, "late ref", "--wake"},
		} {
			code, _, errs := u.run(args...)
			if code != 2 {
				t.Fatalf("%v = exit %d %q, want 2", args, code, errs)
			}
			for _, want := range []string{"expired:", "closed", expAt, "new thread"} {
				if !strings.Contains(errs, want) {
					t.Errorf("%v stderr = %q, missing %q", args, errs, want)
				}
			}
		}

		// Missing expires_at still gives closed-thread advice.
		details = map[string]any{}
		code, _, errs := u.run("send", "--thread", thrID, "late", "--wake")
		if code != 2 || !strings.Contains(errs, "closed") || !strings.Contains(errs, "new thread") {
			t.Fatalf("missing expires_at = exit %d %q", code, errs)
		}

		// Hostile control characters in expires_at are sanitized.
		details = map[string]any{"expires_at": "2026-11-05\x1b[31m\nfake"}
		code, _, errs = u.run("send", "--thread", thrID, "late", "--wake")
		if code != 2 || strings.Contains(errs, "\x1b") || strings.Contains(errs, "\nfake") {
			t.Fatalf("unsanitized expires_at = exit %d %q", code, errs)
		}

		// Fresh send without --thread or --reply-to does not get closed-thread advice.
		details = map[string]any{"expires_at": expAt}
		code, _, errs = u.run("send", peerID, "fresh", "--wake")
		if code != 2 || strings.Contains(errs, "new thread") {
			t.Fatalf("fresh send = exit %d %q, should not claim thread closed", code, errs)
		}
	})

	t.Run("MCP relay adds advice by code expired for vecnet_reply and threaded vecnet_send", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/hub/identity" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if r.Method != http.MethodPost || r.URL.Path != "/mcp" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			switch req.Method {
			case "initialize":
				w.Header().Set("Mcp-Session-Id", "sess-old")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result":  map[string]any{"protocolVersion": "2025-11-25"},
				})
			case "notifications/initialized":
				w.WriteHeader(http.StatusAccepted)
			case "tools/call":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"isError": true,
						"content": []map[string]string{
							{"type": "text", "text": "expired: legacy prose with different words"},
						},
						"structuredContent": map[string]any{
							"error": map[string]any{
								"code":    "expired",
								"message": "legacy prose with different words",
								"details": map[string]any{"expires_at": expAt, "in_reply_to": msgID},
							},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		u := profileUser(t, srv.URL, "vn_peer_testsecret")
		replies := relayOK(t, u, []string{
			relayInit("2025-11-25"),
			`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
			relayCall(2, "vecnet_reply", map[string]any{
				"message_id": msgID, "text": "hi", "priority": "wake", "idempotency_key": "k1",
			}),
			relayCall(3, "vecnet_send", map[string]any{
				"thread_id": thrID, "content": map[string]any{"text": "hi"}, "priority": "wake", "idempotency_key": "k2",
			}),
			relayCall(4, "vecnet_send", map[string]any{
				"recipients": []string{peerID}, "content": map[string]any{"text": "fresh"}, "priority": "wake", "idempotency_key": "k3",
			}),
		})
		relayIDs(t, replies, 1, 2, 3, 4)

		for idx, name := range []string{"vecnet_reply", "vecnet_send threaded"} {
			var res struct {
				IsError bool `json:"isError"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
				StructuredContent struct {
					Error struct {
						Code    string         `json:"code"`
						Message string         `json:"message"`
						Details map[string]any `json:"details"`
					} `json:"error"`
				} `json:"structuredContent"`
			}
			if err := json.Unmarshal(replies[idx+1].Result, &res); err != nil {
				t.Fatalf("%s unmarshal: %v", name, err)
			}
			if !res.IsError || res.StructuredContent.Error.Code != "expired" {
				t.Fatalf("%s result = %+v, want isError + expired", name, res)
			}
			if res.StructuredContent.Error.Details["expires_at"] != expAt || res.StructuredContent.Error.Details["in_reply_to"] != msgID {
				t.Errorf("%s details altered: %+v", name, res.StructuredContent.Error.Details)
			}
			if len(res.Content) == 0 {
				t.Fatalf("%s empty content", name)
			}
			for _, want := range []string{"closed", expAt, "new thread"} {
				if !strings.Contains(res.Content[0].Text, want) {
					t.Errorf("%s content text = %q, missing %q", name, res.Content[0].Text, want)
				}
				if !strings.Contains(res.StructuredContent.Error.Message, want) {
					t.Errorf("%s structured message = %q, missing %q", name, res.StructuredContent.Error.Message, want)
				}
			}
		}

		// Fresh vecnet_send without thread_id or in_reply_to is left unchanged.
		if strings.Contains(string(replies[3].Result), "new thread") {
			t.Errorf("fresh vecnet_send should not receive closed-thread advice: %s", replies[3].Result)
		}
	})

	t.Run("end to end with real hub after 24h", func(t *testing.T) {
		env := testhub.Start(t)
		_, aSec := env.NewPeer("session", "Alice")
		b, bSec := env.NewPeer("session", "Bob")
		alice := profileUser(t, env.URL, aSec)
		bob := profileUser(t, env.URL, bSec)

		sent := alice.send(b, "initial", "--wake")
		wantExpiry := envelope.FormatTime(env.Now.Now().Add(24 * time.Hour))
		env.Now.Advance(24*time.Hour + time.Minute)

		for _, args := range [][]string{
			{"reply", sent.MessageID, "--thread", sent.ThreadID, "too late", "--wake"},
			{"send", "--thread", sent.ThreadID, "too late", "--wake"},
		} {
			code, _, errs := bob.run(args...)
			if code != 2 {
				t.Fatalf("%v = exit %d %q, want 2", args, code, errs)
			}
			for _, want := range []string{"expired:", "closed", wantExpiry, "new thread"} {
				if !strings.Contains(errs, want) {
					t.Errorf("%v stderr = %q, missing %q", args, errs, want)
				}
			}
			if strings.Count(errs, "new thread") != 1 {
				t.Errorf("%v stderr repeated advice: %q", args, errs)
			}
		}

		replies := relayOK(t, bob, []string{
			relayInit("2025-11-25"),
			`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
			relayCall(2, "vecnet_reply", map[string]any{
				"message_id": sent.MessageID, "text": "late", "priority": "wake", "idempotency_key": "e2e-mcp-reply",
			}),
			relayCall(3, "vecnet_send", map[string]any{
				"thread_id": sent.ThreadID, "content": map[string]any{"text": "late thread"}, "priority": "wake", "idempotency_key": "e2e-mcp-send",
			}),
		})
		relayIDs(t, replies, 1, 2, 3)
		for idx, name := range []string{"vecnet_reply", "vecnet_send"} {
			got := string(replies[idx+1].Result)
			for _, want := range []string{`"isError":true`, `"code":"expired"`, "closed", wantExpiry, "new thread"} {
				if !strings.Contains(got, want) {
					t.Errorf("e2e MCP %s = %s, missing %q", name, got, want)
				}
			}
			var parsed struct {
				StructuredContent struct {
					Error struct {
						Message string `json:"message"`
					} `json:"error"`
				} `json:"structuredContent"`
			}
			if err := json.Unmarshal(replies[idx+1].Result, &parsed); err != nil {
				t.Fatalf("e2e MCP %s unmarshal: %v", name, err)
			}
			if strings.Count(parsed.StructuredContent.Error.Message, "new thread") != 1 {
				t.Errorf("e2e MCP %s repeated advice: %q", name, parsed.StructuredContent.Error.Message)
			}
		}
	})
}
