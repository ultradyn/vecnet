package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/eventlog"
	"github.com/XertroV/vecnet/internal/mcpserver"
	"github.com/XertroV/vecnet/internal/testhub"
)

// lateBody runs meanwhile before its first byte.
type lateBody struct {
	io.Reader
	meanwhile func() error
}

func (b *lateBody) Read(p []byte) (int, error) {
	if f := b.meanwhile; f != nil {
		b.meanwhile = nil
		if err := f(); err != nil {
			return 0, err
		}
	}
	return b.Reader.Read(p)
}

// doMeanwhile sends a request whose body follows only when the hub asks for it
// (100 Continue), which is after it has authenticated the request; meanwhile runs
// in between.
func doMeanwhile(t *testing.T, env *testhub.Env, secret, method, path string, body any, meanwhile func() error) (int, string, string) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	r, err := http.NewRequest(method, env.URL+path, &lateBody{bytes.NewReader(raw), meanwhile})
	if err != nil {
		t.Fatal(err)
	}
	r.ContentLength = int64(len(raw))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+secret)
	r.Header.Set("Expect", "100-continue")
	r.Header.Set("Accept", "application/json, text/event-stream") // for /mcp
	r.Header.Set("MCP-Protocol-Version", mcpserver.ProtoCurrent)
	tr := &http.Transport{ExpectContinueTimeout: time.Minute, DisableKeepAlives: true}
	resp, err := tr.RoundTrip(r)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var e struct {
		Error struct{ Code string }
	}
	_ = json.Unmarshal(out, &e) // a 204 has no body
	return resp.StatusCode, e.Error.Code, string(out)
}

// refusals are the answers to a request whose credential has ended that way.
var refusals = map[string]struct {
	status int
	code   string
}{
	"stopped":  {http.StatusForbidden, "forbidden"}, // as for any send of a stopped peer
	"archived": {http.StatusForbidden, "forbidden"},
	"rotated":  {http.StatusUnauthorized, "unauthenticated"}, // as for the next request
}

// endings are the ways in which the operator ends a peer's credential.
func endings(env *testhub.Env, peer string) map[string]func() error {
	ctx := context.Background()
	return map[string]func() error{
		"stopped":  func() error { return env.Hub.SetPeerDisabled(ctx, peer, true) },
		"archived": func() error { return env.Hub.SetPeerArchived(ctx, peer, true) },
		"rotated": func() error {
			_, err := env.Hub.Auth.Rotate(ctx, "peer", peer)
			return err
		},
	}
}

// An ack whose credential ends before its body has arrived stores nothing and tells
// nobody.
func TestAckEndsWithItsCredential(t *testing.T) {
	for how, want := range refusals {
		t.Run(how, func(t *testing.T) {
			env := testhub.Start(t)
			a, aSec := env.NewPeer("grokbot", "a")
			b, bSec := env.NewPeer("session", "b")
			dly := mustSend(t, env, aSec, holdReq("hold-1", b)).Deliveries[0].DeliveryID
			evs, err := env.Hub.Log.Read(context.Background(), []string{b}, eventlog.Cursor{Epoch: env.Hub.Log.Epoch()}, 0)
			if err != nil || len(evs) != 1 {
				t.Fatalf("b's log = %d events, %v", len(evs), err)
			}
			status, code, body := doMeanwhile(t, env, bSec, "POST", "/v1/ack", map[string]string{"cursor": evs[0].Cursor}, endings(env, b)[how])
			if status != want.status || code != want.code {
				t.Errorf("ack = %d %s, want %d %s", status, body, want.status, want.code)
			}
			if s, _ := deliveryState(t, env, dly); s != "queued" {
				t.Errorf("delivery = %q, want queued", s)
			}
			if acked, ok, err := env.Hub.Log.Acked(context.Background(), b, "*"); err != nil || ok {
				t.Errorf("Acked(b, *) = %v %v %v, want none", acked, ok, err)
			}
			if rs := receipts(t, env, a); len(rs) != 0 {
				t.Errorf("a's receipts = %+v, want none", rs)
			}
			if n := count(t, env, `SELECT count(*) FROM audit WHERE action = 'ack'`); n != 0 {
				t.Errorf("ack audit rows = %d, want 0", n)
			}
		})
	}
}

// The principal of a peer stopped meanwhile still acknowledges its mail (PROTOCOL,
// peer lifecycle administration), until its own credential ends.
func TestPrincipalAckOutlivesPeer(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	_, aSec := env.NewPeer("grokbot", "a")
	prn, prnSec := env.NewPrincipal("owner")
	b, _ := peerUnder(t, env, "session", "b", prn)
	dly := mustSend(t, env, aSec, holdReq("hold-1", b)).Deliveries[0].DeliveryID
	evs, err := env.Hub.Log.Read(ctx, []string{b}, eventlog.Cursor{Epoch: env.Hub.Log.Epoch()}, 0)
	if err != nil || len(evs) != 1 {
		t.Fatalf("b's log = %d events, %v", len(evs), err)
	}
	ack := map[string]string{"cursor": evs[0].Cursor}
	if status, code, body := doMeanwhile(t, env, prnSec, "POST", "/v1/ack", ack, func() error {
		_, err := env.Hub.Auth.Rotate(ctx, "principal", prn)
		return err
	}); status != http.StatusUnauthorized || code != "unauthenticated" {
		t.Errorf("ack with a rotated principal credential = %d %s, want 401 unauthenticated", status, body)
	}
	if s, _ := deliveryState(t, env, dly); s != "queued" {
		t.Errorf("delivery = %q, want queued", s)
	}
	fresh, err := env.Hub.Auth.Rotate(ctx, "principal", prn)
	if err != nil {
		t.Fatal(err)
	}
	if status, _, body := doMeanwhile(t, env, fresh, "POST", "/v1/ack", ack, endings(env, b)["stopped"]); status != http.StatusNoContent {
		t.Errorf("ack for a peer stopped meanwhile = %d %s, want 204", status, body)
	}
	if s, _ := deliveryState(t, env, dly); s != "accepted" {
		t.Errorf("delivery = %q, want accepted", s)
	}
}

// A receipt ends with its credential as an ack does.
func TestReceiptEndsWithItsCredential(t *testing.T) {
	for _, state := range []string{"processed", "read", "failed"} {
		for how, want := range refusals {
			t.Run(state+", "+how, func(t *testing.T) {
				env := testhub.Start(t)
				a, aSec := env.NewPeer("grokbot", "a")
				b, bSec := env.NewPeer("session", "b")
				dly := mustSend(t, env, aSec, holdReq("hold-1", b)).Deliveries[0].DeliveryID
				status, code, body := doMeanwhile(t, env, bSec, "POST", "/v1/receipts",
					map[string]string{"delivery_id": dly, "state": state, "note": "late"}, endings(env, b)[how])
				if status != want.status || code != want.code {
					t.Errorf("receipt = %d %s, want %d %s", status, body, want.status, want.code)
				}
				if n := count(t, env, `SELECT count(*) FROM deliveries WHERE dly_id = ? AND state = 'queued' AND read_at IS NULL`, dly); n != 1 {
					t.Error("the refused receipt changed the delivery")
				}
				if rs := receipts(t, env, a); len(rs) != 0 {
					t.Errorf("a's receipts = %+v, want none", rs)
				}
				if n := count(t, env, `SELECT count(*) FROM audit WHERE action = 'receipt'`); n != 0 {
					t.Errorf("receipt audit rows = %d, want 0", n)
				}
			})
		}
	}
}

// The principal of a peer stopped meanwhile still posts receipts for it, until its
// own credential ends.
func TestPrincipalReceiptOutlivesPeer(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	a, aSec := env.NewPeer("grokbot", "a")
	prn, prnSec := env.NewPrincipal("owner")
	b, _ := peerUnder(t, env, "session", "b", prn)
	dly := mustSend(t, env, aSec, holdReq("hold-1", b)).Deliveries[0].DeliveryID
	receipt := func(state string) map[string]string { return map[string]string{"delivery_id": dly, "state": state} }
	if status, _, body := doMeanwhile(t, env, prnSec, "POST", "/v1/receipts", receipt("processed"), endings(env, b)["stopped"]); status != http.StatusNoContent {
		t.Errorf("receipt for a peer stopped meanwhile = %d %s, want 204", status, body)
	}
	if status, code, body := doMeanwhile(t, env, prnSec, "POST", "/v1/receipts", receipt("failed"), func() error {
		_, err := env.Hub.Auth.Rotate(ctx, "principal", prn)
		return err
	}); status != http.StatusUnauthorized || code != "unauthenticated" {
		t.Errorf("receipt with a rotated principal credential = %d %s, want 401 unauthenticated", status, body)
	}
	if s, _ := deliveryState(t, env, dly); s != "processed" {
		t.Errorf("delivery = %q, want processed", s)
	}
	if rs := receipts(t, env, a); len(rs) != 1 || rs[0].State != "processed" || rs[0].By != b {
		t.Errorf("a's receipts = %+v, want processed by %s alone", rs, b)
	}
}

// Every other write for a peer ends with the credential too. A stop was refused
// already; a rotation leaves the peer as it is.
func TestPeerWritesEndWithTheirCredential(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	a, sec := env.NewPeer("grokbot", "a")
	b, bSec := env.NewPeer("session", "b")
	msg := mustSend(t, env, bSec, holdReq("hold-b", a)).MessageID
	rows := `SELECT (SELECT count(*) FROM messages) + (SELECT count(*) FROM reactions) + (SELECT count(*) FROM groups)
		+ (SELECT count(*) FROM peer_runtime_status) + (SELECT count(*) FROM peers WHERE presence_at IS NOT NULL) + (SELECT count(*) FROM audit WHERE action != 'rotate')`
	before := count(t, env, rows)
	for _, tc := range []struct {
		path string
		body any
	}{
		{"/v1/messages", holdReq("late", b)},
		{"/v1/reactions", map[string]any{"message_id": msg, "emoji": "\U0001F44D", "op": "add"}},
		{"/v1/presence", map[string]any{"state": "working", "at": envelope.FormatTime(env.Now.Now())}},
		{"/v1/runtime-status", map[string]any{"runtime": "codex", "state": "idle", "delivery": "ready", "ttl_seconds": 60}},
		{"/v1/groups", map[string]any{"members": []string{b}}},
	} {
		next := ""
		status, code, body := doMeanwhile(t, env, sec, "POST", tc.path, tc.body, func() (err error) {
			next, err = env.Hub.Auth.Rotate(ctx, "peer", a)
			return err
		})
		if status != http.StatusUnauthorized || code != "unauthenticated" {
			t.Errorf("%s with a rotated credential = %d %s, want 401 unauthenticated", tc.path, status, body)
		}
		if n := count(t, env, rows); n != before {
			t.Errorf("%s stored something", tc.path)
			before = n
		}
		sec = next
		if resp, raw := env.Do(sec, "POST", tc.path, tc.body); resp.StatusCode >= 300 {
			t.Errorf("%s with the new credential = %d %s", tc.path, resp.StatusCode, raw)
		}
		before = count(t, env, rows)
	}
}

// So does what a principal does to its own peers.
func TestPrincipalWritesEndWithTheirCredential(t *testing.T) {
	env, c, sec := provisionSetup(t, 5, 60)
	peer := createProvisioned(t, env, c, "first").Peer.PeerID
	rows := `SELECT (SELECT count(*) FROM peers WHERE disabled = 0) * 1000 + (SELECT count(*) FROM audit WHERE action != 'rotate')`
	before := count(t, env, rows)
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{"POST", "/v1/peers", map[string]any{"kind": "pagchat-bot", "name": "late", "idempotency_key": "late"}},
		{"PATCH", "/v1/peers/" + peer, map[string]any{"disabled": true}},
	} {
		next := ""
		status, code, body := doMeanwhile(t, env, sec, tc.method, tc.path, tc.body, func() (err error) {
			next, err = env.Hub.Auth.Rotate(context.Background(), "principal", c.PrincipalID)
			return err
		})
		if status != http.StatusUnauthorized || code != "unauthenticated" {
			t.Errorf("%s %s with a rotated credential = %d %s, want 401 unauthenticated", tc.method, tc.path, status, body)
		}
		if n := count(t, env, rows); n != before {
			t.Errorf("%s %s stored something", tc.method, tc.path)
			before = n
		}
		sec = next
	}
}

// The MCP tools share these writes: a rotated bearer is the 401 of the endpoint, no
// internal error.
func TestToolCallEndsWithItsCredential(t *testing.T) {
	env := testhub.Start(t)
	_, aSec := env.NewPeer("grokbot", "a")
	b, bSec := env.NewPeer("session", "b")
	dly := mustSend(t, env, aSec, holdReq("hold-1", b)).Deliveries[0].DeliveryID
	status, _, body := doMeanwhile(t, env, bSec, "POST", "/mcp", map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "vecnet_receipt", "arguments": map[string]any{"delivery_id": dly, "state": "processed"}},
	}, endings(env, b)["rotated"])
	if status != http.StatusUnauthorized {
		t.Errorf("vecnet_receipt with a rotated credential = %d %s, want 401", status, body)
	}
	if s, _ := deliveryState(t, env, dly); s != "queued" {
		t.Errorf("delivery = %q, want queued", s)
	}
}
