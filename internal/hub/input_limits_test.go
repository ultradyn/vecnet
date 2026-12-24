package hub_test

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/eventlog"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/ids"
	"github.com/XertroV/vecnet/internal/mcpserver"
	"github.com/XertroV/vecnet/internal/opapi"
	"github.com/XertroV/vecnet/internal/opclient"
	"github.com/XertroV/vecnet/internal/store"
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

// A stored text that the decoder refuses still equals itself.
func TestJSONEqual(t *testing.T) {
	for _, tc := range []struct {
		stored, fresh string
		want          bool
	}{
		{`{"x":1e400}`, `{"x":1e400}`, true},
		{`{"x":1e400}`, `{"x":1e401}`, false},
		{`{"a":1.0,"b":2}`, `{"b":2,"a":1}`, true},
		{`{"a":1}`, `{"a":2}`, false},
	} {
		if got := hub.JSONEqual(tc.stored, []byte(tc.fresh)); got != tc.want {
			t.Errorf("%s and %s: equal = %v, want %v", tc.stored, tc.fresh, got, tc.want)
		}
	}
}

// writeProbe opens a write transaction whenever it is encoded.
type writeProbe struct {
	db   *store.DB
	errs *[]error
}

func (p writeProbe) MarshalJSON() ([]byte, error) {
	*p.errs = append(*p.errs, p.db.Tx(context.Background(), func(*sql.Tx) error { return nil }))
	return []byte("1"), nil
}

// The hub has one write lock. A report that takes long to refuse must not hold
// it, or every other peer's request waits.
func TestPresenceIsCheckedOutsideTheWriteLock(t *testing.T) {
	env := testhub.Start(t)
	_, secret := env.NewPeer("session", "a1")
	var errs []error
	err := env.Hub.SetPresence(context.Background(), provisionCaller(t, env, secret), "", hub.PresenceReport{
		State: "idle", At: env.Now.Now(),
		Quota: map[string]any{"weekly_remaining_pct": 101, "probe": writeProbe{env.Hub.DB, &errs}},
	})
	var bad *envelope.SchemaError
	if !errors.As(err, &bad) {
		t.Fatalf("SetPresence = %v, want a schema violation", err)
	}
	if len(errs) == 0 {
		t.Fatal("the quota was not checked")
	}
	if err := errors.Join(errs...); err != nil {
		t.Fatalf("another writer was locked out during the check: %v", err)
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

// Quotas stored before the limits must not break a read of the directory for
// everyone, before the peer reports again.
func TestDirectoryReadsStoredQuotaOutsideLimits(t *testing.T) {
	env := testhub.Start(t)
	good, _ := env.NewPeer("session", "good")
	storeQuota(t, env, good, `{"weekly_remaining_pct":40,"n":9007199254740993}`)
	a, secret := env.NewPeer("session", "a1")
	for name, quota := range map[string]string{
		"number": `{"weekly_remaining_pct":40,"x":1e400}`,
		"tiny":   `{"x":1e-999999}`,
		"deep":   `{"x":` + nested(900) + `}`,
		"large":  quotaOf(200_000),
		"array":  `[1]`,
	} {
		t.Run(name, func(t *testing.T) {
			storeQuota(t, env, a, quota)
			want := map[string]string{a: "{}", good: `{"n":9007199254740993,"weekly_remaining_pct":40}`}
			for path, credential := range map[string]string{"/v1/peers": secret, "/v1/admin/peers": env.OperatorSecret} {
				resp, raw := env.Do(credential, "GET", path, nil)
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("%s = %d; %.200s", path, resp.StatusCode, raw)
				}
				for peer, quota := range want {
					if !strings.Contains(string(raw), `"quota":`+quota) {
						t.Errorf("%s: %s has no quota %s", path, peer, quota)
					}
				}
				if len(raw) > 20_000 {
					t.Errorf("%s returned %d bytes", path, len(raw))
				}
			}
			// The client of the terminal UI decodes numbers as float64.
			rows, err := opclient.New(env.URL, env.OperatorSecret).Peers(context.Background())
			if err != nil || len(rows) != 3 {
				t.Fatalf("opclient.Peers = %d rows, %v", len(rows), err)
			}
		})
	}
}

// Messages stored before the limits must not break the reads and replies that
// include them.
func TestStoredMessageOutsideLimits(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	_, secret := env.NewPeer("session", "a1")
	caller, err := env.Hub.Auth.Resolve(ctx, secret)
	if err != nil {
		t.Fatal(err)
	}
	// send stores one message to the operator, as an older hub accepted it.
	send := func(key, extra string) *hub.SendResponse {
		t.Helper()
		sent, err := env.Hub.SendUnchecked(ctx, caller, []byte(`{"idempotency_key":"`+key+
			`","priority":"hold","content":{"text":"hi"},"recipients":["`+env.OperatorPeer+`"],`+extra+`}`))
		if err != nil {
			t.Fatal(err)
		}
		return sent
	}
	approval := func(key, metadata string) string {
		apr := ids.New(ids.Apr)
		send(key, `"kind":"approval_request","approval_request":{"approval_id":"`+apr+
			`","question":"ship it?","options":["yes","no"],"expires_at":"`+envelope.FormatTime(env.Now.Now().Add(time.Hour))+`"},"metadata":`+metadata)
		return apr
	}
	send("first", `"metadata":{"a":1}`)
	bad := send("bad", `"metadata":{"a":1e999999,"blob_id":1e400}`)
	send("deep", `"metadata":{"a":`+nested(900)+`}`)
	badApproval := approval("bad-approval", `{"a":1e400}`)
	goodApproval := approval("good-approval", `{}`)
	last := send("last", `"metadata":{}`)

	t.Run("feed", func(t *testing.T) {
		resp, raw := env.Do(env.OperatorSecret, "GET", "/v1/events?wait=0", nil)
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), last.MessageID) {
			t.Fatalf("feed = %d; %.300s", resp.StatusCode, raw)
		}
		if !strings.Contains(string(raw), `"a":1e999999`) {
			t.Error("the stored number was rewritten")
		}
	})
	t.Run("stream", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		r, err := http.NewRequestWithContext(ctx, "GET", env.URL+"/v1/events?after="+
			url.QueryEscape(eventlog.Cursor{Epoch: env.Hub.Log.Epoch()}.String()), nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer "+env.OperatorSecret)
		r.Header.Set("Accept", "text/event-stream")
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		lines := bufio.NewScanner(resp.Body)
		for lines.Scan() {
			if strings.Contains(lines.Text(), last.MessageID) {
				return
			}
		}
		t.Fatalf("the stream ended before the last message: %v", lines.Err())
	})
	t.Run("mcp inbox", func(t *testing.T) {
		r, err := http.NewRequest("POST", env.URL+"/mcp", strings.NewReader(
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"vecnet_inbox","arguments":{}}}`))
		if err != nil {
			t.Fatal(err)
		}
		for name, value := range map[string]string{
			"Authorization": "Bearer " + env.OperatorSecret, "Content-Type": "application/json",
			"Accept": "application/json, text/event-stream", "MCP-Protocol-Version": mcpserver.ProtoCurrent,
		} {
			r.Header.Set(name, value)
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil || !strings.Contains(string(raw), last.MessageID) || strings.Contains(string(raw), `"isError":true`) {
			t.Fatalf("vecnet_inbox = %d; %.300s, %v", resp.StatusCode, raw, err)
		}
	})
	t.Run("operator", func(t *testing.T) {
		client := opclient.New(env.URL, env.OperatorSecret)
		inbox, err := client.Inbox(ctx, opapi.InboxQuery{})
		if err != nil || len(inbox.Deliveries) != 4 || len(inbox.Approvals) != 2 {
			t.Fatalf("inbox: %d deliveries, %d approvals, %v", len(inbox.Deliveries), len(inbox.Approvals), err)
		}
		matrix, err := client.Matrix(ctx, bad.ThreadID, "", 0)
		if err != nil || len(matrix.Rows) != 1 || matrix.Rows[0].Excerpt != "hi" {
			t.Fatalf("deliveries matrix = %+v, %v", matrix, err)
		}
	})
	t.Run("dead letter", func(t *testing.T) {
		if _, err := env.Hub.DB.Exec(`UPDATE deliveries SET state = 'dead_letter' WHERE dly_id = ?`, bad.Deliveries[0].DeliveryID); err != nil {
			t.Fatal(err)
		}
		inbox, err := opclient.New(env.URL, env.OperatorSecret).Inbox(ctx, opapi.InboxQuery{})
		if err != nil || len(inbox.DeadLetters) != 1 || inbox.DeadLetters[0].Excerpt != "hi" {
			t.Fatalf("dead letters = %+v, %v", inbox.DeadLetters, err)
		}
	})
	t.Run("reply", func(t *testing.T) {
		mustSend(t, env, env.OperatorSecret, map[string]any{"idempotency_key": "reply", "priority": "hold",
			"content": map[string]any{"text": "re"}, "thread_id": bad.ThreadID, "in_reply_to": bad.MessageID})
		if thr, err := env.Hub.ReplyThread(ctx, caller, "", bad.MessageID); err != nil || thr != bad.ThreadID {
			t.Fatalf("ReplyThread = %q, %v", thr, err)
		}
	})
	t.Run("expiry", func(t *testing.T) {
		env.Now.Advance(2 * time.Hour)
		if n, err := env.Hub.ExpireApprovals(ctx, env.Now.Now()); err != nil || n != 2 {
			t.Fatalf("ExpireApprovals = %d, %v", n, err)
		}
		for _, apr := range []string{badApproval, goodApproval} {
			if loadApproval(t, env, apr).closed == nil {
				t.Errorf("approval %s is still open", apr)
			}
		}
	})
}
