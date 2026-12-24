package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/eventlog"
	"github.com/XertroV/vecnet/internal/testhub"
)

// wantRefusal fails unless raw is the error code with details.path or
// details.field equal to where.
func wantRefusal(t *testing.T, resp *http.Response, raw []byte, status int, code, where string) map[string]any {
	t.Helper()
	var body struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("%d %.200s: %v", resp.StatusCode, raw, err)
	}
	got := body.Error.Details["path"]
	if status == http.StatusRequestEntityTooLarge {
		got = body.Error.Details["field"]
	}
	if resp.StatusCode != status || body.Error.Code != code || got != where {
		t.Fatalf("got %d %.200s, want %d %s at %q", resp.StatusCode, raw, status, code, where)
	}
	return body.Error.Details
}

// presenceBody is a report at the hub's now; extra is spliced in as written.
func presenceBody(env *testhub.Env, extra string) string {
	return `{"state":"working","at":"` + envelope.FormatTime(env.Now.Now()) + `"` + extra + `}`
}

func postPresence(t *testing.T, env *testhub.Env, secret, extra string) (*http.Response, []byte) {
	t.Helper()
	return env.Do(secret, "POST", "/v1/presence", presenceBody(env, extra))
}

func mustPresence(t *testing.T, env *testhub.Env, secret, extra string) {
	t.Helper()
	if resp, raw := postPresence(t, env, secret, extra); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("presence %.80s = %d; %s", extra, resp.StatusCode, raw)
	}
}

// storeQuota puts quota in peer's row as a hub without the input limits did.
func storeQuota(t *testing.T, env *testhub.Env, peer, quota string) {
	t.Helper()
	if _, err := env.Hub.DB.Exec(`UPDATE peers SET quota = ? WHERE peer_id = ?`, quota, peer); err != nil {
		t.Fatal(err)
	}
}

func storedQuota(t *testing.T, env *testhub.Env, peer string) string {
	t.Helper()
	var q string
	if err := env.Hub.DB.QueryRow(`SELECT quota FROM peers WHERE peer_id = ?`, peer).Scan(&q); err != nil {
		t.Fatal(err)
	}
	return q
}

// directoryUpdates counts the directory_updated Events in owner's log.
func directoryUpdates(t *testing.T, env *testhub.Env, owner string) int {
	t.Helper()
	evs, err := env.Hub.Log.Read(context.Background(), []string{owner}, eventlog.Cursor{Epoch: env.Hub.Log.Epoch()}, 0)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range evs {
		if ev.Type == "directory_updated" {
			n++
		}
	}
	return n
}

func TestSendRefusesNumbersOutsideLimits(t *testing.T) {
	env := testhub.Start(t)
	_, secret := env.NewPeer("session", "a1")
	b, _ := env.NewPeer("session", "b1")
	for _, tc := range []struct{ field, path string }{
		{`"metadata":{"a":1e400}`, "/metadata/<unknown>"},
		{`"attachments":[{"size":1e999999}]`, "/attachments/0/size"},
		{`"job_request":{"version":1,"job_key":"k","operation":"o","instructions":"i","input":{"a":[1e-999999]}}`, "/job_request/input/<unknown>"},
	} {
		resp, raw := env.Do(secret, "POST", "/v1/messages",
			`{"idempotency_key":"k1","priority":"wake","content":{"text":"hi"},"recipients":["`+b+`"],`+tc.field+`}`)
		wantRefusal(t, resp, raw, http.StatusBadRequest, "invalid_body", tc.path)
	}
	if n := count(t, env, `SELECT count(*) FROM messages`); n != 0 {
		t.Fatalf("%d messages stored", n)
	}
	mustSend(t, env, secret, `{"idempotency_key":"k1","priority":"wake","content":{"text":"hi"},"recipients":["`+b+`"],"metadata":{"a":9007199254740993}}`)
	if _, _, m := decodeDelivery(t, deliveryEvents(t, env, b)[0]); m.Metadata["a"] == nil {
		t.Fatalf("metadata = %v", m.Metadata)
	}
}

func TestPresenceRefusesNumbersOutsideLimits(t *testing.T) {
	env := testhub.Start(t)
	a, secret := env.NewPeer("session", "a1")
	mustPresence(t, env, secret, `,"quota":{"x":1}`)
	resp, raw := postPresence(t, env, secret, `,"quota":{"x":1e400}`)
	wantRefusal(t, resp, raw, http.StatusBadRequest, "invalid_body", "/quota/<unknown>")
	resp, raw = postPresence(t, env, secret, `,"quota":{"weekly_remaining_pct":1e1000000}`)
	wantRefusal(t, resp, raw, http.StatusBadRequest, "invalid_body", "/quota/weekly_remaining_pct")
	if q := storedQuota(t, env, a); q != `{"x":1}` {
		t.Fatalf("stored quota = %s", q)
	}
}

// A quota stored before the limits must not have every later report refused,
// nor count as a change each time.
func TestHeartbeatClearsStoredQuotaOutsideLimits(t *testing.T) {
	env := testhub.Start(t)
	a, secret := env.NewPeer("session", "a1")
	b, _ := env.NewPeer("session", "b1")
	for name, quota := range map[string]string{
		"number": `{"weekly_remaining_pct":40,"x":1e400}`,
	} {
		t.Run(name, func(t *testing.T) {
			mustPresence(t, env, secret, `,"quota":{}`)
			storeQuota(t, env, a, quota)
			before := directoryUpdates(t, env, b)
			for range 3 {
				mustPresence(t, env, secret, "")
			}
			if q := storedQuota(t, env, a); q != "{}" {
				t.Fatalf("stored quota = %.80s, want {}", q)
			}
			if n := directoryUpdates(t, env, b) - before; n != 1 {
				t.Fatalf("%d directory_updated Events for one change", n)
			}
		})
	}
}
