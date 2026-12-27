package hub_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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
	status, code, out, _ := doMeanwhileRaw(t, env, secret, method, path, "application/json", nil, raw, meanwhile)
	return status, code, out
}

// doMeanwhileRaw is doMeanwhile for arbitrary content types and extra headers.
func doMeanwhileRaw(t *testing.T, env *testhub.Env, secret, method, path, ctype string, headers map[string]string, raw []byte, meanwhile func() error) (int, string, string, http.Header) {
	t.Helper()
	r, err := http.NewRequest(method, env.URL+path, &lateBody{bytes.NewReader(raw), meanwhile})
	if err != nil {
		t.Fatal(err)
	}
	r.ContentLength = int64(len(raw))
	if ctype != "" {
		r.Header.Set("Content-Type", ctype)
	}
	r.Header.Set("Authorization", "Bearer "+secret)
	r.Header.Set("Expect", "100-continue")
	r.Header.Set("Accept", "application/json, text/event-stream") // for /mcp
	r.Header.Set("MCP-Protocol-Version", mcpserver.ProtoCurrent)
	for k, v := range headers {
		r.Header.Set(k, v)
	}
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
	return resp.StatusCode, e.Error.Code, string(out), resp.Header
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

func tinyPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 8, 8))
	for y := range 8 {
		for x := range 8 {
			img.Set(x, y, color.NRGBA{40, 120, 200, 255})
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// Admin writes check the operator credential again after reading the body and
// before acting: an operator secret rotated while the request was open gets 401
// and changes nothing. Rotating the operator's own principal with a live
// credential still returns the new secret, and reads stay as they are.
func TestAdminWritesEndWithTheirCredential(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	a, aSec := env.NewPeer("session", "a")
	b, _ := env.NewPeer("session", "b")
	sent := mustSend(t, env, aSec, holdReq("thr-admin", b))
	if _, err := env.Hub.AdminSetAvatar(ctx, a, tinyPNG(t)); err != nil {
		t.Fatal(err)
	}
	var opPrn string
	if err := env.Hub.DB.QueryRow(`SELECT prn_id FROM peers WHERE peer_id = ?`, env.OperatorPeer).Scan(&opPrn); err != nil {
		t.Fatal(err)
	}
	resp, _ := env.Do(env.OperatorSecret, http.MethodGet, "/v1/admin/prefs", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/admin/prefs = %d", resp.StatusCode)
	}
	prefsTag := resp.Header.Get("ETag")

	stateQuery := `SELECT (SELECT count(*) FROM principals) * 100000
		+ (SELECT count(*) FROM peers) * 10000
		+ (SELECT count(*) FROM scopes) * 1000
		+ (SELECT count(*) FROM threads WHERE title = 'late') * 100
		+ (SELECT count(*) FROM hub_preferences) * 10
		+ (SELECT count(*) FROM peers WHERE avatar IS NOT NULL)
		+ (SELECT count(*) FROM audit WHERE action != 'rotate') * 1000000`
	before := count(t, env, stateQuery)

	sec := env.OperatorSecret
	rotateOp := func() (err error) {
		sec, err = env.Hub.RotatePrincipal(ctx, opPrn)
		return err
	}
	cases := []struct {
		name, method, path, ctype string
		headers                   map[string]string
		raw                       []byte
	}{
		{"add principal", "POST", "/v1/admin/principals", "application/json", nil, []byte(`{"name":"late-prn"}`)},
		{"add peer", "POST", "/v1/admin/peers", "application/json", nil, []byte(`{"kind":"session","name":"late-peer"}`)},
		{"set scopes", "PUT", "/v1/admin/peers/" + a + "/scopes", "application/json", nil, []byte(`{"allow":["` + b + `"]}`)},
		{"patch thread", "PATCH", "/v1/admin/threads/" + sent.ThreadID, "application/json", nil, []byte(`{"title":"late"}`)},
		{"patch prefs", "PATCH", "/v1/admin/prefs", "application/json", map[string]string{"If-Match": prefsTag}, []byte(`{"set":{"agents.thread_budget":600}}`)},
		{"put avatar", "PUT", "/v1/admin/peers/" + b + "/avatar", "image/png", nil, tinyPNG(t)},
		{"delete avatar", "DELETE", "/v1/admin/peers/" + a + "/avatar", "application/json", nil, []byte(`{}`)},
		{"rotate operator", "POST", "/v1/admin/principals/" + opPrn + "/rotate", "application/json", nil, []byte(`{}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			oldSec := sec
			status, code, body, hdr := doMeanwhileRaw(t, env, oldSec, tc.method, tc.path, tc.ctype, tc.headers, tc.raw, rotateOp)
			if status != http.StatusUnauthorized || code != "unauthenticated" {
				t.Errorf("%s %s with rotated operator secret = %d %s, want 401 unauthenticated", tc.method, tc.path, status, body)
			}
			if !strings.Contains(hdr.Get("WWW-Authenticate"), "Bearer") {
				t.Errorf("%s %s WWW-Authenticate = %q, want Bearer", tc.method, tc.path, hdr.Get("WWW-Authenticate"))
			}
			if n := count(t, env, stateQuery); n != before {
				t.Errorf("%s %s mutated state: %d != %d", tc.method, tc.path, n, before)
				before = n
			}
			// The newer credential from rotateOp must still work (even after the
			// refused self-rotate case).
			if r, raw := env.Do(sec, http.MethodGet, "/v1/admin/principals", nil); r.StatusCode != http.StatusOK {
				t.Fatalf("GET /v1/admin/principals with fresh operator secret = %d %s", r.StatusCode, raw)
			}
		})
	}

	// An avatar from a URL is fetched between the body and the write, which takes a
	// while: the credential must hold before the fetch and again after it.
	fetches := 0
	var duringFetch func() error
	img := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches++
		if duringFetch != nil {
			if err := duringFetch(); err != nil {
				t.Error(err)
			}
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(tinyPNG(t))
	}))
	defer img.Close()
	for _, tc := range []struct {
		name                  string
		duringBody, duringGet func() error
		fetches               int
	}{
		{"avatar from a URL, rotated during the body", rotateOp, nil, 0},
		{"avatar from a URL, rotated during the fetch", nil, rotateOp, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fetches, duringFetch = 0, tc.duringGet
			status, code, body, _ := doMeanwhileRaw(t, env, sec, "PUT", "/v1/admin/peers/"+b+"/avatar", "application/json", nil,
				[]byte(`{"url":"`+img.URL+`/a.png"}`), tc.duringBody)
			if status != http.StatusUnauthorized || code != "unauthenticated" {
				t.Errorf("status = %d %s, want 401 unauthenticated", status, body)
			}
			if fetches != tc.fetches {
				t.Errorf("%d fetches, want %d", fetches, tc.fetches)
			}
			if n := count(t, env, stateQuery); n != before {
				t.Errorf("mutated state: %d != %d", n, before)
				before = n
			}
		})
	}

	// Self-rotation with a still-live operator credential must still return the
	// new secret and revoke the old one.
	resp, raw := env.Do(sec, http.MethodPost, "/v1/admin/principals/"+opPrn+"/rotate", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("self-rotate = %d %s, want 200", resp.StatusCode, raw)
	}
	var rotated struct {
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(raw, &rotated); err != nil || rotated.Secret == "" || rotated.Secret == sec {
		t.Fatalf("self-rotate body = %s, want new secret", raw)
	}
	if r, b := env.Do(sec, http.MethodGet, "/v1/admin/principals", nil); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("old secret after self-rotate = %d %s, want 401", r.StatusCode, b)
	}
	if r, b := env.Do(rotated.Secret, http.MethodGet, "/v1/admin/principals", nil); r.StatusCode != http.StatusOK {
		t.Errorf("new secret after self-rotate = %d %s, want 200", r.StatusCode, b)
	}
}

// A busy database during an admin write answers 503 storage_busy, never 401.
func TestAdminWriteBusyDatabaseIs503(t *testing.T) {
	t.Run("writer lock", func(t *testing.T) {
		env := testhub.Start(t)
		release := env.LockElsewhere(t)
		defer release()
		resp, raw := env.Do(env.OperatorSecret, http.MethodPost, "/v1/admin/principals", map[string]string{"name": "busy"})
		var e struct{ Error struct{ Code string } }
		_ = json.Unmarshal(raw, &e)
		if resp.StatusCode != http.StatusServiceUnavailable || e.Error.Code != "storage_busy" {
			t.Fatalf("busy admin write = %d %s, want 503 storage_busy", resp.StatusCode, raw)
		}
	})

	t.Run("exclusive lock during recheck", func(t *testing.T) {
		env := testhub.Start(t)
		// Drop the extra writer handle and switch to rollback journal mode with
		// a short busy timeout so another handle's BEGIN EXCLUSIVE blocks the
		// pre-handler recheck read itself.
		env.OneConnection(t)
		if _, err := env.Hub.DB.DB.Exec(`PRAGMA journal_mode=DELETE`); err != nil {
			t.Fatal(err)
		}
		if _, err := env.Hub.DB.DB.Exec(`PRAGMA busy_timeout=50`); err != nil {
			t.Fatal(err)
		}
		other, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(env.Hub.Cfg.DataDir, "hub.db"))+"?_pragma=busy_timeout(50)")
		if err != nil {
			t.Fatal(err)
		}
		defer other.Close()
		other.SetMaxOpenConns(1)
		var locked bool
		defer func() {
			if locked {
				_, _ = other.Exec(`ROLLBACK`)
			}
		}()
		status, code, body, _ := doMeanwhileRaw(t, env, env.OperatorSecret, http.MethodPost, "/v1/admin/principals", "application/json", nil, []byte(`{"name":"busy"}`), func() error {
			if _, err := other.Exec(`BEGIN EXCLUSIVE`); err != nil {
				return err
			}
			locked = true
			return nil
		})
		if status != http.StatusServiceUnavailable || code != "storage_busy" {
			t.Fatalf("exclusive-locked admin recheck = %d %s, want 503 storage_busy", status, body)
		}
	})
}

// PATCH /v1/peers/me refuses a credential that ended while the request was open
// with 401 unauthenticated and leaves subscribe_presence unchanged.
func TestSubscribePresenceEndsWithItsCredential(t *testing.T) {
	for _, how := range []string{"rotated", "stopped", "archived"} {
		t.Run(how, func(t *testing.T) {
			env := testhub.Start(t)
			p, pSec := env.NewPeer("session", "p")
			var before string
			if err := env.Hub.DB.QueryRow(`SELECT subscribe_presence FROM peers WHERE peer_id = ?`, p).Scan(&before); err != nil {
				t.Fatal(err)
			}
			wantVal := "all"
			if before == "all" {
				wantVal = "none"
			}
			status, code, body, hdr := doMeanwhileRaw(t, env, pSec, http.MethodPatch, "/v1/peers/me", "application/json", nil,
				[]byte(`{"subscribe_presence":"`+wantVal+`"}`), endings(env, p)[how])
			if status != http.StatusUnauthorized || code != "unauthenticated" {
				t.Errorf("PATCH /v1/peers/me (%s) = %d %s, want 401 unauthenticated", how, status, body)
			}
			if !strings.Contains(hdr.Get("WWW-Authenticate"), "Bearer") {
				t.Errorf("WWW-Authenticate = %q, want Bearer", hdr.Get("WWW-Authenticate"))
			}
			var after string
			if err := env.Hub.DB.QueryRow(`SELECT subscribe_presence FROM peers WHERE peer_id = ?`, p).Scan(&after); err != nil {
				t.Fatal(err)
			}
			if after != before {
				t.Errorf("subscribe_presence changed from %q to %q", before, after)
			}
		})
	}

	t.Run("busy database", func(t *testing.T) {
		env := testhub.Start(t)
		_, pSec := env.NewPeer("session", "p")
		release := env.LockElsewhere(t)
		defer release()
		resp, raw := env.Do(pSec, http.MethodPatch, "/v1/peers/me", map[string]string{"subscribe_presence": "all"})
		var e struct{ Error struct{ Code string } }
		_ = json.Unmarshal(raw, &e)
		if resp.StatusCode != http.StatusServiceUnavailable || e.Error.Code != "storage_busy" {
			t.Fatalf("busy PATCH /v1/peers/me = %d %s, want 503 storage_busy", resp.StatusCode, raw)
		}
	})
}

// PUT /v1/blobs refuses a credential that ended while the body was arriving,
// stores no row, charges no quota, and leaves no file behind.
func TestPutBlobEndsWithItsCredential(t *testing.T) {
	for _, how := range []string{"rotated", "stopped", "archived"} {
		t.Run(how, func(t *testing.T) {
			env := testhub.Start(t)
			p, pSec := env.NewPeer("session", "p")
			payload := []byte("blob bytes from a credential that ended mid-upload")
			status, code, body, hdr := doMeanwhileRaw(t, env, pSec, http.MethodPut, "/v1/blobs", "text/plain", nil, payload, endings(env, p)[how])
			if status != http.StatusUnauthorized || code != "unauthenticated" {
				t.Errorf("PUT /v1/blobs (%s) = %d %s, want 401 unauthenticated", how, status, body)
			}
			if !strings.Contains(hdr.Get("WWW-Authenticate"), "Bearer") {
				t.Errorf("WWW-Authenticate = %q, want Bearer", hdr.Get("WWW-Authenticate"))
			}
			for _, q := range []string{
				`SELECT count(*) FROM blobs`,
				`SELECT count(*) FROM blob_uploaders`,
				`SELECT count(*) FROM blob_quota`,
			} {
				if n := count(t, env, q); n != 0 {
					t.Errorf("%s = %d, want 0", q, n)
				}
			}
			for _, sub := range []string{"sha256", "tmp"} {
				ents, err := os.ReadDir(filepath.Join(env.Hub.Blobs.Root, sub))
				if err != nil {
					t.Fatal(err)
				}
				if len(ents) != 0 {
					t.Errorf("blobs/%s has %d leftover entries, want 0", sub, len(ents))
				}
			}
		})
	}

	t.Run("principal rotated", func(t *testing.T) {
		env := testhub.Start(t)
		prn, prnSec := env.NewPrincipal("owner")
		status, code, body, _ := doMeanwhileRaw(t, env, prnSec, http.MethodPut, "/v1/blobs", "text/plain", nil, []byte("hello"), func() error {
			_, err := env.Hub.Auth.Rotate(context.Background(), "principal", prn)
			return err
		})
		if status != http.StatusUnauthorized || code != "unauthenticated" {
			t.Errorf("PUT /v1/blobs (principal rotated) = %d %s, want 401 unauthenticated", status, body)
		}
		if n := count(t, env, `SELECT count(*) FROM blobs`); n != 0 {
			t.Errorf("blobs rows = %d, want 0", n)
		}
	})

	t.Run("busy database", func(t *testing.T) {
		env := testhub.Start(t)
		_, pSec := env.NewPeer("session", "p")
		release := env.LockElsewhere(t)
		defer release()
		req, err := http.NewRequest(http.MethodPut, env.URL+"/v1/blobs", strings.NewReader("busy-blob"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+pSec)
		req.Header.Set("Content-Type", "text/plain")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var e struct{ Error struct{ Code string } }
		_ = json.Unmarshal(raw, &e)
		if resp.StatusCode != http.StatusServiceUnavailable || e.Error.Code != "storage_busy" {
			t.Fatalf("busy PUT /v1/blobs = %d %s, want 503 storage_busy", resp.StatusCode, raw)
		}
		ents, err := os.ReadDir(filepath.Join(env.Hub.Blobs.Root, "tmp"))
		if err != nil || len(ents) != 0 {
			t.Errorf("blobs/tmp = %d entries (%v), want 0", len(ents), err)
		}
	})
}
