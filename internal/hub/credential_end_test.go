package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/eventlog"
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

// An ack whose credential ends before its body has arrived gets what a send of a peer
// stopped meanwhile gets, stores nothing and tells nobody.
func TestAckEndsWithItsCredential(t *testing.T) {
	for _, how := range []string{"stopped", "archived", "rotated"} {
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
			if status != http.StatusForbidden || code != "forbidden" {
				t.Errorf("ack = %d %s, want 403 forbidden", status, body)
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
	}); status != http.StatusForbidden || code != "forbidden" {
		t.Errorf("ack with a rotated principal credential = %d %s, want 403 forbidden", status, body)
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
		for _, how := range []string{"stopped", "archived", "rotated"} {
			t.Run(state+", "+how, func(t *testing.T) {
				env := testhub.Start(t)
				a, aSec := env.NewPeer("grokbot", "a")
				b, bSec := env.NewPeer("session", "b")
				dly := mustSend(t, env, aSec, holdReq("hold-1", b)).Deliveries[0].DeliveryID
				status, code, body := doMeanwhile(t, env, bSec, "POST", "/v1/receipts",
					map[string]string{"delivery_id": dly, "state": state, "note": "late"}, endings(env, b)[how])
				if status != http.StatusForbidden || code != "forbidden" {
					t.Errorf("receipt = %d %s, want 403 forbidden", status, body)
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
	}); status != http.StatusForbidden || code != "forbidden" {
		t.Errorf("receipt with a rotated principal credential = %d %s, want 403 forbidden", status, body)
	}
	if s, _ := deliveryState(t, env, dly); s != "processed" {
		t.Errorf("delivery = %q, want processed", s)
	}
	if rs := receipts(t, env, a); len(rs) != 1 || rs[0].State != "processed" || rs[0].By != b {
		t.Errorf("a's receipts = %+v, want processed by %s alone", rs, b)
	}
}
