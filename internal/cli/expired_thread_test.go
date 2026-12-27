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
			if args[0] == "send" && len(args) > 2 && args[2] == "--reply-to" {
				if !strings.Contains(errs, "--reply-to") {
					t.Errorf("%v stderr = %q, want advice to mention --reply-to", args, errs)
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
			relayCall(5, "vecnet_send", map[string]any{
				"recipients": []string{peerID}, "in_reply_to": msgID, "content": map[string]any{"text": "ref"}, "priority": "wake", "idempotency_key": "k4",
			}),
		})
		relayIDs(t, replies, 1, 2, 3, 4, 5)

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

		// vecnet_send with in_reply_to mentions in_reply_to in closed-thread advice.
		if !strings.Contains(string(replies[4].Result), "in_reply_to") || !strings.Contains(string(replies[4].Result), "without thread_id or in_reply_to") {
			t.Errorf("vecnet_send(in_reply_to) advice should mention in_reply_to: %s", replies[4].Result)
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

func TestMCPExpiredCallerExpiresAt(t *testing.T) {
	type mcpResult struct {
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
	parseResult := func(t *testing.T, label string, raw json.RawMessage) mcpResult {
		t.Helper()
		var res mcpResult
		if err := json.Unmarshal(raw, &res); err != nil {
			t.Fatalf("%s unmarshal: %v", label, err)
		}
		if !res.IsError || res.StructuredContent.Error.Code != "expired" {
			t.Fatalf("%s = %+v, want isError + expired", label, res)
		}
		if len(res.Content) == 0 {
			t.Fatalf("%s empty content", label)
		}
		return res
	}

	t.Run("real hub: open thread with past expires_at, closed thread, and both past", func(t *testing.T) {
		env := testhub.Start(t)
		a, aSec := env.NewPeer("session", "Alice")
		b, bSec := env.NewPeer("session", "Bob")
		alice := profileUser(t, env.URL, aSec)
		bob := profileUser(t, env.URL, bSec)

		sent := alice.send(b, "open thread", "--wake")
		parentExp := envelope.FormatTime(env.Now.Now().Add(24 * time.Hour))
		openPastExp := envelope.FormatTime(env.Now.Now().Add(-1 * time.Hour))

		// Open thread + caller past expires_at: hub answer must stay unmodified.
		openReplies := relayOK(t, bob, []string{
			relayInit("2025-11-25"),
			`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
			relayCall(2, "vecnet_reply", map[string]any{
				"message_id": sent.MessageID, "text": "stale reply", "priority": "wake",
				"expires_at": openPastExp, "idempotency_key": "s1-open-reply",
			}),
			relayCall(3, "vecnet_send", map[string]any{
				"thread_id": sent.ThreadID, "content": map[string]any{"text": "stale thread send"}, "priority": "wake",
				"expires_at": openPastExp, "idempotency_key": "s1-open-send-thr",
			}),
			relayCall(4, "vecnet_send", map[string]any{
				"recipients": []string{a}, "in_reply_to": sent.MessageID, "content": map[string]any{"text": "stale ref send"}, "priority": "wake",
				"expires_at": openPastExp, "idempotency_key": "s1-open-send-ref",
			}),
		})
		relayIDs(t, openReplies, 1, 2, 3, 4)
		for i, name := range []string{"open vecnet_reply", "open vecnet_send(thread_id)", "open vecnet_send(in_reply_to)"} {
			res := parseResult(t, name, openReplies[i+1].Result)
			if res.StructuredContent.Error.Message != "expires_at has passed" {
				t.Errorf("%s message = %q, want %q", name, res.StructuredContent.Error.Message, "expires_at has passed")
			}
			if res.Content[0].Text != "expired: expires_at has passed" {
				t.Errorf("%s content = %q, want %q", name, res.Content[0].Text, "expired: expires_at has passed")
			}
			if strings.Contains(string(openReplies[i+1].Result), "closed") || strings.Contains(string(openReplies[i+1].Result), "new thread") {
				t.Errorf("%s falsely claimed open thread closed: %s", name, openReplies[i+1].Result)
			}
		}

		// Advance past 24h so the thread is closed.
		env.Now.Advance(24*time.Hour + time.Minute)
		closedFutureExp := envelope.FormatTime(env.Now.Now().Add(1 * time.Hour))
		closedPastExp := envelope.FormatTime(env.Now.Now().Add(-1 * time.Hour))

		closedReplies := relayOK(t, bob, []string{
			relayInit("2025-11-25"),
			`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
			relayCall(2, "vecnet_reply", map[string]any{
				"message_id": sent.MessageID, "text": "closed future", "priority": "wake",
				"expires_at": closedFutureExp, "idempotency_key": "s1-closed-future-reply",
			}),
			relayCall(3, "vecnet_send", map[string]any{
				"thread_id": sent.ThreadID, "content": map[string]any{"text": "closed future"}, "priority": "wake",
				"expires_at": closedFutureExp, "idempotency_key": "s1-closed-future-send",
			}),
			relayCall(4, "vecnet_reply", map[string]any{
				"message_id": sent.MessageID, "text": "both past", "priority": "wake",
				"expires_at": closedPastExp, "idempotency_key": "s1-both-past-reply",
			}),
			relayCall(5, "vecnet_send", map[string]any{
				"thread_id": sent.ThreadID, "content": map[string]any{"text": "both past"}, "priority": "wake",
				"expires_at": closedPastExp, "idempotency_key": "s1-both-past-send",
			}),
			relayCall(6, "vecnet_send", map[string]any{
				"recipients": []string{a}, "in_reply_to": sent.MessageID, "content": map[string]any{"text": "both past ref"}, "priority": "wake",
				"expires_at": closedPastExp, "idempotency_key": "s1-both-past-send-ref",
			}),
		})
		relayIDs(t, closedReplies, 1, 2, 3, 4, 5, 6)
		for i, name := range []string{"closed+future reply", "closed+future send", "both-past reply", "both-past send", "both-past send(in_reply_to)"} {
			res := parseResult(t, name, closedReplies[i+1].Result)
			if res.StructuredContent.Error.Details["in_reply_to"] != sent.MessageID {
				t.Errorf("%s details.in_reply_to = %v, want %s", name, res.StructuredContent.Error.Details["in_reply_to"], sent.MessageID)
			}
			for _, want := range []string{"closed", parentExp, "new thread"} {
				if !strings.Contains(res.StructuredContent.Error.Message, want) {
					t.Errorf("%s message = %q, missing %q", name, res.StructuredContent.Error.Message, want)
				}
				if !strings.Contains(res.Content[0].Text, want) {
					t.Errorf("%s content = %q, missing %q", name, res.Content[0].Text, want)
				}
			}
			if strings.Count(res.StructuredContent.Error.Message, "new thread") != 1 {
				t.Errorf("%s repeated advice: %q", name, res.StructuredContent.Error.Message)
			}
			if strings.Contains(res.StructuredContent.Error.Message, closedPastExp) {
				t.Errorf("%s interpolated caller past expiry instead of parent expiry: %q", name, res.StructuredContent.Error.Message)
			}
		}
	})

	t.Run("older hub: open thread with past expires_at stays unmodified, closed and both-past get advice", func(t *testing.T) {
		const (
			thrID     = "thr_01ARZ3NDEKTSV4RRFFQ69G5FAV"
			msgID     = "msg_01ARZ3NDEKTSV4RRFFQ69G5FAV"
			parentExp = "2026-11-05T09:30:00.000Z"
			pastExp   = "2026-11-04T08:00:00.000Z"
			futureExp = "2026-11-06T09:30:00.000Z"
		)
		threadClosed := false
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
				w.Header().Set("Mcp-Session-Id", "sess-old-exp")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": "2025-11-25"},
				})
			case "notifications/initialized":
				w.WriteHeader(http.StatusAccepted)
			case "tools/call":
				msg := "expires_at has passed"
				details := map[string]any{"expires_at": pastExp}
				if threadClosed {
					msg = "the parent message's expires_at has passed"
					details = map[string]any{"expires_at": parentExp, "in_reply_to": msgID}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0", "id": req.ID,
					"result": map[string]any{
						"isError": true,
						"content": []map[string]string{{"type": "text", "text": "expired: " + msg}},
						"structuredContent": map[string]any{
							"error": map[string]any{"code": "expired", "message": msg, "details": details},
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		u := profileUser(t, srv.URL, "vn_peer_testsecret")

		// Open thread + caller past expires_at (no in_reply_to in details): unmodified.
		openReplies := relayOK(t, u, []string{
			relayInit("2025-11-25"),
			`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
			relayCall(2, "vecnet_reply", map[string]any{
				"message_id": msgID, "text": "hi", "priority": "wake", "expires_at": pastExp, "idempotency_key": "k1",
			}),
			relayCall(3, "vecnet_send", map[string]any{
				"thread_id": thrID, "content": map[string]any{"text": "hi"}, "priority": "wake", "expires_at": pastExp, "idempotency_key": "k2",
			}),
		})
		relayIDs(t, openReplies, 1, 2, 3)
		for i, name := range []string{"older open reply", "older open send"} {
			res := parseResult(t, name, openReplies[i+1].Result)
			if res.StructuredContent.Error.Message != "expires_at has passed" || res.Content[0].Text != "expired: expires_at has passed" {
				t.Errorf("%s was altered on open thread: %+v", name, res)
			}
		}

		// Closed thread (in_reply_to present in details): both future expires_at and past expires_at (both past) get annotated.
		threadClosed = true
		closedReplies := relayOK(t, u, []string{
			relayInit("2025-11-25"),
			`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
			relayCall(2, "vecnet_reply", map[string]any{
				"message_id": msgID, "text": "hi", "priority": "wake", "expires_at": futureExp, "idempotency_key": "k3",
			}),
			relayCall(3, "vecnet_send", map[string]any{
				"thread_id": thrID, "content": map[string]any{"text": "hi"}, "priority": "wake", "expires_at": futureExp, "idempotency_key": "k4",
			}),
			relayCall(4, "vecnet_reply", map[string]any{
				"message_id": msgID, "text": "hi", "priority": "wake", "expires_at": pastExp, "idempotency_key": "k5",
			}),
			relayCall(5, "vecnet_send", map[string]any{
				"thread_id": thrID, "content": map[string]any{"text": "hi"}, "priority": "wake", "expires_at": pastExp, "idempotency_key": "k6",
			}),
		})
		relayIDs(t, closedReplies, 1, 2, 3, 4, 5)
		for i, name := range []string{"older closed+future reply", "older closed+future send", "older both-past reply", "older both-past send"} {
			res := parseResult(t, name, closedReplies[i+1].Result)
			for _, want := range []string{"closed", parentExp, "new thread"} {
				if !strings.Contains(res.StructuredContent.Error.Message, want) {
					t.Errorf("%s message = %q, missing %q", name, res.StructuredContent.Error.Message, want)
				}
				if !strings.Contains(res.Content[0].Text, want) {
					t.Errorf("%s content = %q, missing %q", name, res.Content[0].Text, want)
				}
			}
		}
	})
}

func TestExpiredThreadUnreadableExpiryFallsBackCleanly(t *testing.T) {
	t.Run("real hub with unreadable stored expires_at falls back without interpolating it", func(t *testing.T) {
		env := testhub.Start(t)
		_, aSec := env.NewPeer("session", "Alice")
		b, bSec := env.NewPeer("session", "Bob")
		alice := profileUser(t, env.URL, aSec)
		bob := profileUser(t, env.URL, bSec)

		sent := alice.send(b, "corrupted expiry", "--wake")
		if _, err := env.Hub.DB.Exec(`UPDATE messages SET body = json_set(body, '$.loop.expires_at', 'not-a-timestamp') WHERE msg_id = ?`, sent.MessageID); err != nil {
			t.Fatal(err)
		}

		code, _, errs := bob.run("reply", sent.MessageID, "--thread", sent.ThreadID, "hi", "--wake")
		if code != 2 {
			t.Fatalf("reply = exit %d %q, want 2", code, errs)
		}
		if strings.Contains(errs, "closed at not-a-timestamp") {
			t.Errorf("reply interpolated unreadable expires_at: %q", errs)
		}
		if !strings.Contains(errs, "this thread is closed; start a new thread") || strings.Count(errs, "new thread") != 1 {
			t.Errorf("reply stderr = %q, want single fallback closed-thread message", errs)
		}

		replies := relayOK(t, bob, []string{
			relayInit("2025-11-25"),
			`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
			relayCall(2, "vecnet_reply", map[string]any{
				"message_id": sent.MessageID, "text": "hi", "priority": "wake", "idempotency_key": "s3-mcp-reply",
			}),
		})
		relayIDs(t, replies, 1, 2)
		got := string(replies[1].Result)
		if strings.Contains(got, "closed at not-a-timestamp") {
			t.Errorf("MCP reply interpolated unreadable expires_at: %s", got)
		}
		if !strings.Contains(got, "this thread is closed; start a new thread") || strings.Count(got, "new thread") != 2 {
			// Appears once in content[0].text and once in structuredContent.error.message.
			t.Errorf("MCP reply = %s, want single fallback message in text and structuredContent", got)
		}
	})

	t.Run("a stored expires_at that the hub cannot read is not explained a second time", func(t *testing.T) {
		env := testhub.Start(t)
		_, aSec := env.NewPeer("session", "Alice")
		b, bSec := env.NewPeer("session", "Bob")
		alice := profileUser(t, env.URL, aSec)
		bob := profileUser(t, env.URL, bSec)

		// RFC 3339, but without the milliseconds that the hub writes and requires.
		const stored = "2099-01-01T00:00:00Z"
		sent := alice.send(b, "expiry without milliseconds", "--wake")
		if _, err := env.Hub.DB.Exec(`UPDATE messages SET body = json_set(body, '$.loop.expires_at', ?) WHERE msg_id = ?`, stored, sent.MessageID); err != nil {
			t.Fatal(err)
		}

		code, _, errs := bob.run("reply", sent.MessageID, "--thread", sent.ThreadID, "hi", "--wake")
		if code != 2 || strings.Contains(errs, stored) || strings.Count(errs, "new thread") != 1 {
			t.Errorf("reply = exit %d %q, want 2 and the closed-thread advice once, without %s", code, errs, stored)
		}

		replies := relayOK(t, bob, []string{
			relayInit("2025-11-25"),
			`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
			relayCall(2, "vecnet_reply", map[string]any{
				"message_id": sent.MessageID, "text": "hi", "priority": "wake", "idempotency_key": "no-ms-mcp-reply",
			}),
		})
		relayIDs(t, replies, 1, 2)
		if got := string(replies[1].Result); strings.Contains(got, "closed at "+stored) || strings.Count(got, "new thread") != 2 {
			// Once in content[0].text and once in structuredContent.error.message.
			t.Errorf("MCP reply = %s, want the closed-thread advice once in text and structuredContent", got)
		}
	})

	t.Run("older hub with unreadable expires_at falls back without interpolating it", func(t *testing.T) {
		const (
			thrID = "thr_01ARZ3NDEKTSV4RRFFQ69G5FAV"
			msgID = "msg_01ARZ3NDEKTSV4RRFFQ69G5FAV"
		)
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
						"message": "the parent message's expires_at has passed",
						"details": map[string]any{"expires_at": "not-a-timestamp", "in_reply_to": msgID},
					},
				})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer srv.Close()

		u := profileUser(t, srv.URL, "vn_peer_testsecret")
		code, _, errs := u.run("send", "--thread", thrID, "late", "--wake")
		if code != 2 {
			t.Fatalf("send = exit %d %q, want 2", code, errs)
		}
		if strings.Contains(errs, "closed at not-a-timestamp") {
			t.Errorf("older-hub advice interpolated unreadable expires_at: %q", errs)
		}
		if !strings.Contains(errs, "this thread is closed;") || !strings.Contains(errs, "new thread") {
			t.Errorf("older-hub stderr = %q, want fallback closed-thread advice", errs)
		}
	})
}
