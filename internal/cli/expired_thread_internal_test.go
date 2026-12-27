package cli

import (
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/envelope"
)

func TestExpiredThreadErrorCallerExpiresAt(t *testing.T) {
	const (
		thrID     = "thr_01ARZ3NDEKTSV4RRFFQ69G5FAV"
		msgID     = "msg_01ARZ3NDEKTSV4RRFFQ69G5FAV"
		parentExp = "2026-11-05T09:30:00.000Z"
		pastExp   = "2026-11-04T08:00:00.000Z"
		futureExp = "2026-11-06T09:30:00.000Z"
	)
	thr := thrID
	msg := msgID

	cases := []struct {
		name     string
		req      envelope.SendRequest
		he       hubError
		wantHint bool
		wantSub  []string
	}{
		{
			name: "open thread send with past caller expires_at stays unmodified",
			req:  envelope.SendRequest{ThreadID: &thr, ExpiresAt: pastExp},
			he: hubError{
				Status:  422,
				Code:    "expired",
				Message: "expires_at has passed",
				Details: map[string]any{"expires_at": pastExp},
			},
			wantHint: false,
		},
		{
			name: "open thread reply with past caller expires_at stays unmodified",
			req:  envelope.SendRequest{ThreadID: &thr, InReplyTo: &msg, ExpiresAt: pastExp},
			he: hubError{
				Status:  422,
				Code:    "expired",
				Message: "expires_at has passed",
				Details: map[string]any{"expires_at": pastExp},
			},
			wantHint: false,
		},
		{
			name: "closed thread with future caller expires_at adds advice",
			req:  envelope.SendRequest{ThreadID: &thr, InReplyTo: &msg, ExpiresAt: futureExp},
			he: hubError{
				Status:  422,
				Code:    "expired",
				Message: "the parent message's expires_at has passed",
				Details: map[string]any{"expires_at": parentExp, "in_reply_to": msgID},
			},
			wantHint: true,
			wantSub:  []string{"closed", parentExp, "new thread"},
		},
		{
			name: "both past (closed thread and past caller expires_at) adds advice with parent expiry",
			req:  envelope.SendRequest{ThreadID: &thr, InReplyTo: &msg, ExpiresAt: pastExp},
			he: hubError{
				Status:  422,
				Code:    "expired",
				Message: "the parent message's expires_at has passed",
				Details: map[string]any{"expires_at": parentExp, "in_reply_to": msgID},
			},
			wantHint: true,
			wantSub:  []string{"closed", parentExp, "new thread"},
		},
		{
			name: "no caller expires_at with sparse older hub details still adds advice",
			req:  envelope.SendRequest{ThreadID: &thr},
			he: hubError{
				Status:  422,
				Code:    "expired",
				Message: "the parent message's expires_at has passed",
				Details: map[string]any{},
			},
			wantHint: true,
			wantSub:  []string{"this thread is closed", "new thread"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			he := tc.he
			_ = expiredThreadError(tc.req, &he)
			if tc.wantHint && he.Hint == "" {
				t.Fatalf("Hint is empty, want closed-thread advice")
			}
			if !tc.wantHint && he.Hint != "" {
				t.Fatalf("Hint = %q, want empty", he.Hint)
			}
			for _, sub := range tc.wantSub {
				if !strings.Contains(he.Hint, sub) {
					t.Errorf("Hint = %q, missing %q", he.Hint, sub)
				}
			}
		})
	}
}
