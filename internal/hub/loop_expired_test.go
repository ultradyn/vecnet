package hub_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/testhub"
)

func TestExpiredThreadErrorExplainsClosedThreadAndNextStep(t *testing.T) {
	env := testhub.Start(t)
	a, aSec := env.NewPeer("session", "Alice")
	b, bSec := env.NewPeer("session", "Bob")

	// Start a thread; default TTL is 24h from now.
	resp, raw := env.Do(aSec, http.MethodPost, "/v1/messages", map[string]any{
		"recipients":      []string{b},
		"content":         map[string]any{"text": "initial question"},
		"priority":        "wake",
		"idempotency_key": "exp-msg-1",
	})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("initial send = %d %s", resp.StatusCode, raw)
	}
	var sent struct {
		MessageID string `json:"message_id"`
		ThreadID  string `json:"thread_id"`
	}
	if err := json.Unmarshal(raw, &sent); err != nil {
		t.Fatal(err)
	}
	wantExpiry := envelope.FormatTime(env.Now.Now().Add(24 * time.Hour))

	// Advance past the 24h deadline.
	env.Now.Advance(24*time.Hour + time.Minute)

	cases := []struct {
		name string
		body map[string]any
	}{
		{
			name: "reply to expired message",
			body: map[string]any{
				"thread_id":       sent.ThreadID,
				"in_reply_to":     sent.MessageID,
				"content":         map[string]any{"text": "late reply"},
				"priority":        "wake",
				"idempotency_key": "exp-reply-1",
			},
		},
		{
			name: "send into expired thread",
			body: map[string]any{
				"thread_id":       sent.ThreadID,
				"content":         map[string]any{"text": "late followup"},
				"priority":        "wake",
				"idempotency_key": "exp-thread-1",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, raw := env.Do(bSec, http.MethodPost, "/v1/messages", tc.body)
			if resp.StatusCode != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want 422 (%s)", resp.StatusCode, raw)
			}
			var body struct {
				Error struct {
					Code    string         `json:"code"`
					Message string         `json:"message"`
					Details map[string]any `json:"details"`
				} `json:"error"`
			}
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatalf("unmarshal %s: %v", raw, err)
			}
			if body.Error.Code != "expired" {
				t.Fatalf("code = %q, want expired", body.Error.Code)
			}
			if body.Error.Details["expires_at"] != wantExpiry {
				t.Errorf("details.expires_at = %v, want %s", body.Error.Details["expires_at"], wantExpiry)
			}
			if body.Error.Details["in_reply_to"] != sent.MessageID {
				t.Errorf("details.in_reply_to = %v, want %s", body.Error.Details["in_reply_to"], sent.MessageID)
			}
			msg := body.Error.Message
			for _, want := range []string{"closed", wantExpiry, "new thread"} {
				if !strings.Contains(msg, want) {
					t.Errorf("message = %q, missing %q", msg, want)
				}
			}
		})
	}

	// Operator reply still renews the thread (guard).
	resp, raw = env.Do(env.OperatorSecret, http.MethodPost, "/v1/messages", map[string]any{
		"thread_id":       sent.ThreadID,
		"in_reply_to":     sent.MessageID,
		"content":         map[string]any{"text": "operator renews"},
		"priority":        "wake",
		"idempotency_key": "exp-op-renew",
	})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("operator reply = %d %s, want 202 (sender %s)", resp.StatusCode, raw, a)
	}
}

func TestExpiredThreadUnreadableStoredExpiryFallsBackCleanly(t *testing.T) {
	env := testhub.Start(t)
	_, aSec := env.NewPeer("session", "Alice")
	b, bSec := env.NewPeer("session", "Bob")

	resp, raw := env.Do(aSec, http.MethodPost, "/v1/messages", map[string]any{
		"recipients":      []string{b},
		"content":         map[string]any{"text": "corrupted expiry"},
		"priority":        "wake",
		"idempotency_key": "exp-unreadable-1",
	})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("initial send = %d %s", resp.StatusCode, raw)
	}
	var sent struct {
		MessageID string `json:"message_id"`
		ThreadID  string `json:"thread_id"`
	}
	if err := json.Unmarshal(raw, &sent); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Hub.DB.Exec(`UPDATE messages SET body = json_set(body, '$.loop.expires_at', 'not-a-timestamp') WHERE msg_id = ?`, sent.MessageID); err != nil {
		t.Fatal(err)
	}

	resp, raw = env.Do(bSec, http.MethodPost, "/v1/messages", map[string]any{
		"thread_id":       sent.ThreadID,
		"in_reply_to":     sent.MessageID,
		"content":         map[string]any{"text": "reply"},
		"priority":        "wake",
		"idempotency_key": "exp-unreadable-reply",
	})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 (%s)", resp.StatusCode, raw)
	}
	var body struct {
		Error struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
	if body.Error.Code != "expired" {
		t.Fatalf("code = %q, want expired", body.Error.Code)
	}
	if body.Error.Message != "this thread is closed; start a new thread" {
		t.Errorf("message = %q, want %q", body.Error.Message, "this thread is closed; start a new thread")
	}
	if body.Error.Details["expires_at"] != "not-a-timestamp" || body.Error.Details["in_reply_to"] != sent.MessageID {
		t.Errorf("details = %+v, want expires_at=not-a-timestamp and in_reply_to=%s", body.Error.Details, sent.MessageID)
	}
}
