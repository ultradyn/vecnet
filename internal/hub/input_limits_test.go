package hub_test

import (
	"context"
	"encoding/json"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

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

func wantCode(t *testing.T, resp *http.Response, raw []byte, status int, code string) {
	t.Helper()
	if got, _ := apiError(t, raw); resp.StatusCode != status || got != code {
		t.Fatalf("got %d %.200s, want %d %s", resp.StatusCode, raw, status, code)
	}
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

// nested is n arrays inside one another.
func nested(n int) string { return strings.Repeat("[", n) + strings.Repeat("]", n) }

func TestSendNestingLimit(t *testing.T) {
	env := testhub.Start(t)
	_, secret := env.NewPeer("session", "a1")
	b, _ := env.NewPeer("session", "b1")
	send := func(key, field string) (*http.Response, []byte) {
		return env.Do(secret, "POST", "/v1/messages",
			`{"idempotency_key":"`+key+`","priority":"wake","content":{"text":"hi"},"recipients":["`+b+`"],`+field+`}`)
	}
	// The body and metadata objects are the first two levels.
	most := envelope.MaxNesting - 2
	if resp, raw := send("fits", `"metadata":{"a":`+nested(most)+`}`); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("%d levels = %d; %s", envelope.MaxNesting, resp.StatusCode, raw)
	}
	for _, n := range []int{most + 1, 900, 1100, 4000} {
		resp, raw := send("deep", `"metadata":{"a":`+nested(n)+`}`)
		wantRefusal(t, resp, raw, http.StatusBadRequest, "invalid_body", "/metadata/<unknown>")
	}
	resp, raw := send("deep", `"job_request":{"version":1,"job_key":"k","operation":"o","instructions":"i","input":{"a":`+nested(1100)+`}}`)
	wantRefusal(t, resp, raw, http.StatusBadRequest, "invalid_body", "/job_request/input/<unknown>")
	// The later member hides the deep one from every check that decodes the
	// body into a map, so the walk over the raw text has to refuse it.
	resp, raw = send("deep", `"metadata":{"a":`+nested(1100)+`},"metadata":{}`)
	wantRefusal(t, resp, raw, http.StatusBadRequest, "invalid_body", "")
	if n := count(t, env, `SELECT count(*) FROM messages`); n != 1 {
		t.Fatalf("%d messages stored, want 1", n)
	}
}

func TestSendDeepBodyIsCheap(t *testing.T) {
	env := testhub.Start(t)
	_, secret := env.NewPeer("session", "a1")
	for name, body := range map[string]string{
		"objects": strings.Repeat(`{"kkkkkkkkkkkkkkkkkkkk":`, 9_990) + "1" + strings.Repeat("}", 9_990),
		"escaped": strings.Repeat(`{"~~~~~~~~~~~~~~~~~~~~":`, 9_990) + "1" + strings.Repeat("}", 9_990),
		"open":    strings.Repeat("[", 40_000),
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		resp, raw := env.Do(secret, "POST", "/v1/messages", body)
		runtime.ReadMemStats(&after)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s = %d; %.200s", name, resp.StatusCode, raw)
		}
		if n := (after.TotalAlloc - before.TotalAlloc) >> 20; n > 64 {
			t.Errorf("%s: refusing a %d-byte body allocated %d MB", name, len(body), n)
		}
	}
}

func TestSendRepeatedNamePath(t *testing.T) {
	env := testhub.Start(t)
	_, secret := env.NewPeer("session", "a1")
	for body, path := range map[string]string{
		`{"priority":"wake","priority":"wake"}`:         "/priority",
		`{"metadata":{"a/b":[1,{"~":{"x":1,"x":2}}]}}`:  "/metadata/a~1b/1/~0/x",
		`{"content":{"text":"a"},"content":{"text":1}}`: "/content",
	} {
		resp, raw := env.Do(secret, "POST", "/v1/messages", body)
		wantRefusal(t, resp, raw, http.StatusBadRequest, "invalid_body", path)
	}
}

func TestPresenceNestingLimit(t *testing.T) {
	env := testhub.Start(t)
	a, secret := env.NewPeer("session", "a1")
	most := envelope.MaxNesting - 2
	mustPresence(t, env, secret, `,"quota":{"x":`+nested(most)+`}`)
	kept := storedQuota(t, env, a)
	for _, n := range []int{most + 1, 1100, 9000} {
		resp, raw := postPresence(t, env, secret, `,"quota":{"x":`+nested(n)+`}`)
		wantRefusal(t, resp, raw, http.StatusBadRequest, "invalid_body", "/quota/<unknown>")
	}
	// The deepest accepted quota is still there after a report without one.
	mustPresence(t, env, secret, "")
	if q := storedQuota(t, env, a); q != kept {
		t.Fatalf("stored quota = %.80s, want %.80s", q, kept)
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

// quotaOf is a quota object whose stored text is n bytes long.
func quotaOf(n int) string { return `{"x":"` + strings.Repeat("q", n-len(`{"x":""}`)) + `"}` }

func TestPresenceQuotaByteCap(t *testing.T) {
	env := testhub.Start(t)
	a, secret := env.NewPeer("session", "a1")
	b, _ := env.NewPeer("session", "b1")
	mustPresence(t, env, secret, `,"quota":`+quotaOf(4096))
	for _, quota := range []string{
		quotaOf(4097),
		quotaOf(200_000),
		`{"x":"` + strings.Repeat("<", 700) + `"}`, // stored as six bytes each
	} {
		resp, raw := postPresence(t, env, secret, `,"quota":`+quota)
		details := wantRefusal(t, resp, raw, http.StatusRequestEntityTooLarge, "payload_too_large", "quota")
		if details["limit"] != 4096.0 {
			t.Fatalf("details = %v", details)
		}
	}
	// The largest accepted quota survives reports without one, unchanged.
	before := directoryUpdates(t, env, b)
	mustPresence(t, env, secret, "")
	mustPresence(t, env, secret, `,"quota":`+quotaOf(4096))
	if q := storedQuota(t, env, a); q != quotaOf(4096) {
		t.Fatalf("stored quota is %d bytes", len(q))
	}
	if n := directoryUpdates(t, env, b) - before; n != 0 {
		t.Fatalf("%d directory_updated Events for an unchanged quota", n)
	}
}

func TestUnchangedQuotaIsNoDirectoryChange(t *testing.T) {
	env := testhub.Start(t)
	_, secret := env.NewPeer("session", "a1")
	b, _ := env.NewPeer("session", "b1")
	for _, tc := range []struct {
		quota string
		want  int
	}{
		{`{"n":9007199254740993,"f":1.0,"e":1e308}`, 1},
		{`{"e":1e308,"f":1,"n":9007199254740993}`, 0}, // another spelling
		{`{"e":1e308,"f":2,"n":9007199254740993}`, 1},
	} {
		before := directoryUpdates(t, env, b)
		for range 3 {
			mustPresence(t, env, secret, `,"quota":`+tc.quota)
		}
		if n := directoryUpdates(t, env, b) - before; n != tc.want {
			t.Errorf("%s three times: %d directory_updated Events, want %d", tc.quota, n, tc.want)
		}
	}
}

// The report is checked before the write transaction, but the answers that
// come first are still given first.
func TestPresenceRefusalOrder(t *testing.T) {
	env := testhub.Start(t)
	other, peerSecret := env.NewPeer("session", "a1")
	_, principal := env.NewPrincipal("owner")
	bad := map[string]string{
		"number": `,"quota":{"x":1e400}`,
		"deep":   `,"quota":{"x":` + nested(1100) + `}`,
		"large":  `,"quota":` + quotaOf(5000),
		"range":  `,"quota":{"weekly_remaining_pct":101}`,
		"note":   `,"note":"` + strings.Repeat("n", 513) + `"`,
	}
	for name, extra := range bad {
		t.Run(name, func(t *testing.T) {
			body := presenceBody(env, extra)
			resp, raw := env.Do(principal, "POST", "/v1/presence", body)
			wantCode(t, resp, raw, http.StatusUnprocessableEntity, "as_required")
			resp, raw = env.Do(principal, "POST", "/v1/presence?as="+other, body)
			wantCode(t, resp, raw, http.StatusForbidden, "forbidden")

			// A report the operator's other client overtook changes nothing,
			// whatever it holds.
			mustPresence(t, env, env.OperatorSecret, "")
			stale := strings.Replace(body, envelope.FormatTime(env.Now.Now()), envelope.FormatTime(env.Now.Now().Add(-time.Minute)), 1)
			if resp, raw = env.Do(env.OperatorSecret, "POST", "/v1/presence", stale); resp.StatusCode != http.StatusNoContent {
				t.Fatalf("stale operator report = %d; %s", resp.StatusCode, raw)
			}

			status, code := http.StatusBadRequest, "invalid_body"
			if name == "large" {
				status, code = http.StatusRequestEntityTooLarge, "payload_too_large"
			}
			resp, raw = env.Do(peerSecret, "POST", "/v1/presence", body)
			wantCode(t, resp, raw, status, code)
		})
	}
	if got := directoryPresence(t, env, other); got != "unknown" {
		t.Fatalf("a refused report was stored: presence %q", got)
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
		"deep":   `{"weekly_remaining_pct":40,"x":` + nested(envelope.MaxNesting-1) + `}`,
		"large":  quotaOf(200_000),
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
