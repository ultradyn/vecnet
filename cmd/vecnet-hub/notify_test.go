package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/webhook"
)

// flakyNotify refuses the first operator notification with a 503 and accepts
// the rest after a moment, so that a stop which does not wait for the answer
// cuts them off. ids are the webhook-ids it answered, in order.
func flakyNotify(t *testing.T) (url string, ids func() []string) {
	t.Helper()
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) // r.Context ends with the connection only once the body is read
		mu.Lock()
		defer mu.Unlock()
		if len(got) > 0 {
			select {
			case <-time.After(300 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
		}
		if got = append(got, r.Header.Get(webhook.HeaderID)); len(got) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(got)
	}
}

// alertOperator makes url the operator's notification route on the hub at
// base and sends the operator a wake message from a new peer.
func alertOperator(t *testing.T, base, opSecret, url string) {
	t.Helper()
	do := func(method, path, secret string, body, into any) {
		t.Helper()
		resp, raw := hubDo(t, method, base+path, secret, body)
		if resp.StatusCode/100 != 2 {
			t.Fatalf("%s %s = %d %s", method, path, resp.StatusCode, raw)
		}
		if into != nil {
			if err := json.Unmarshal(raw, into); err != nil {
				t.Fatalf("%s %s: %v; %s", method, path, err, raw)
			}
		}
	}
	do("PUT", "/v1/admin/notify", opSecret, map[string]any{"routes": []map[string]string{{"url": url, "filter": "wake"}}}, nil)
	var peer struct {
		EnrolToken string `json:"enrol_token"`
	}
	do("POST", "/v1/admin/peers", opSecret, map[string]string{"kind": "session", "name": "sender"}, &peer)
	var cred struct {
		Secret string `json:"secret"`
	}
	do("POST", "/v1/enrol", "", map[string]string{"token": peer.EnrolToken}, &cred)
	var dir struct {
		Peers []struct {
			PeerID string `json:"peer_id"`
			Kind   string `json:"kind"`
		} `json:"peers"`
	}
	do("GET", "/v1/peers", cred.Secret, nil, &dir)
	var operator []string
	for _, p := range dir.Peers {
		if p.Kind == "operator" {
			operator = append(operator, p.PeerID)
		}
	}
	do("POST", "/v1/messages", cred.Secret, map[string]any{
		"idempotency_key": "alert", "priority": "wake", "recipients": operator,
		"content": map[string]any{"text": "look"},
	}, nil)
}

// wantSentAtStop checks that the refused notification was sent again, under
// the same webhook-id, before the hub finished stopping.
func wantSentAtStop(t *testing.T, ids []string) {
	t.Helper()
	if len(ids) != 2 || ids[0] == "" || ids[0] != ids[1] {
		t.Fatalf("the receiver answered notifications %q, want the refused one once more before the hub stopped", ids)
	}
}

// A notification that waits to be retried when the hub stops gets one last
// attempt: nothing stores it for the next start.
func TestShutdownRetriesPendingNotification(t *testing.T) {
	url, ids := flakyNotify(t)
	dataDir, op := initHub(t)
	boot := bootHubFromDisk(t, []string{"--listen", "127.0.0.1:0", "--data-dir", dataDir, "--allow-private-egress"}, noEnv)
	alertOperator(t, boot.base, op, url)
	waitUntil(t, 5*time.Second, "the first notification", func() bool { return len(ids()) > 0 })
	if err := boot.stop(); err != nil {
		t.Fatal(err)
	}
	wantSentAtStop(t, ids())
}

// The restart after a one-click update replaces the process, so it must send
// them first too.
func TestUpdateRestartRetriesPendingNotification(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	url, ids := flakyNotify(t)
	base, op, _, done := oneClickHub(t, ctx, nil)
	alertOperator(t, base, op, url)
	waitUntil(t, 5*time.Second, "the first notification", func() bool { return len(ids()) > 0 })
	if resp, raw := hubDo(t, "POST", base+"/v1/admin/update", op, nil); resp.StatusCode != 202 {
		t.Fatalf("POST = %d %s", resp.StatusCode, raw)
	}
	select {
	case err := <-done:
		var re *restartError
		if !errors.As(err, &re) {
			t.Fatalf("run = %v, want a restart", err)
		}
	case <-time.After(smokeShutdownBudget):
		t.Fatal("hub did not drain for the restart")
	}
	wantSentAtStop(t, ids())
}

// A URL that never answers must not hold up the stop.
func TestShutdownCutsOffHangingNotification(t *testing.T) {
	arrived := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		arrived <- struct{}{}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	dataDir, op := initHub(t)
	boot := bootHubFromDisk(t, []string{"--listen", "127.0.0.1:0", "--data-dir", dataDir, "--allow-private-egress"}, noEnv)
	alertOperator(t, boot.base, op, srv.URL)
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("the notification never arrived")
	}
	started := time.Now()
	if err := boot.stop(); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(started); took >= ShutdownGrace {
		t.Fatalf("the stop took %v, want about %v", took, endNotifiesGrace)
	}
}
