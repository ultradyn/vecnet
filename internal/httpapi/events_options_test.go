package httpapi_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/opapi"
	"github.com/XertroV/vecnet/internal/testhub"
)

// appendRaw appends one event for each [type, data] pair to owner's log, in one
// commit, and wakes its readers.
func appendRaw(t *testing.T, env *testhub.Env, owner string, events ...[2]string) {
	t.Helper()
	ctx := context.Background()
	if err := env.Hub.DB.Tx(ctx, func(tx *sql.Tx) error {
		for _, ev := range events {
			if _, err := env.Hub.Log.Append(ctx, tx, owner, ev[0], env.Now.Now(), json.RawMessage(ev[1])); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	env.Hub.Log.Notify(owner)
}

func receipts(from, n int) [][2]string {
	var out [][2]string
	for i := range n {
		out = append(out, [2]string{"receipt", fmt.Sprintf(`{"thread_id":"thr_%d","state":"accepted"}`, from+i)})
	}
	return out
}

func TestPollLimit(t *testing.T) {
	env := testhub.Start(t)
	b, secret := env.NewPeer("session", "b")
	appendRaw(t, env, b, receipts(0, 5)...)
	all := mustPoll(t, env, secret, "?after="+zeroCursor(env)+"&wait=0")
	if len(all.Events) != 5 {
		t.Fatalf("poll without a limit = %d events, want 5", len(all.Events))
	}
	after, got := zeroCursor(env), []envelope.Event(nil)
	for _, want := range []int{2, 2, 1, 0} {
		p := mustPoll(t, env, secret, "?wait=0&limit=2&after="+after)
		if len(p.Events) != want {
			t.Fatalf("page after %s = %d events, want %d", after, len(p.Events), want)
		}
		if want > 0 && p.NextCursor != p.Events[want-1].Cursor {
			t.Fatalf("next_cursor = %s, want the last event's %s", p.NextCursor, p.Events[want-1].Cursor)
		}
		after, got = p.NextCursor, append(got, p.Events...)
	}
	if !reflect.DeepEqual(got, all.Events) {
		t.Fatalf("pages of two = %v, want %v", got, all.Events)
	}
	if p := mustPoll(t, env, secret, "?wait=0&limit=500&after="+zeroCursor(env)); len(p.Events) != 5 {
		t.Fatalf("limit=500 = %d events, want 5", len(p.Events))
	}

	// The read after a wait keeps to it too.
	done := make(chan pollResp, 1)
	go func() {
		_, body, _ := getEvents(t, env, secret, "?wait=25&limit=2&after="+after, nil)
		var p pollResp
		_ = json.Unmarshal(body, &p)
		done <- p
	}()
	for deadline := time.Now().Add(10 * time.Second); env.Hub.Log.Waiters(b) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("long-poll never parked")
		}
	}
	appendRaw(t, env, b, receipts(5, 3)...)
	if p := <-done; len(p.Events) != 2 || p.NextCursor != p.Events[1].Cursor {
		t.Fatalf("woken poll = %+v, want two events", p)
	}
}

func TestPollOptionsRefused(t *testing.T) {
	env := testhub.Start(t)
	_, secret := env.NewPeer("session", "b")
	for _, tc := range []struct{ query, field string }{
		{"limit=0", "limit"}, {"limit=-1", "limit"}, {"limit=501", "limit"}, {"limit=ten", "limit"}, {"limit=1.5", "limit"},
		{"limit=99999999999999999999", "limit"},
		{"detail=full", "detail"}, {"detail=REFS", "detail"}, {"detail=refs,full", "detail"},
	} {
		resp, body, _ := getEvents(t, env, secret, "?wait=0&"+tc.query, nil)
		e := mustErr(t, resp, body, http.StatusUnprocessableEntity, "invalid_value")
		if e.Error.Details["field"] != tc.field {
			t.Errorf("%s: field = %v, want %s", tc.query, e.Error.Details["field"], tc.field)
		}
	}
}

// refsCases are events of every kind with what detail=refs leaves of their data.
var refsCases = []struct{ typ, data, want string }{
	{"delivery", `{"delivery_id":"dly_1","thread":{"thread_id":"thr_a","title":"t"},"message":{"message_id":"msg_1","thread_id":"thr_a","content":{"text":"private words"},"metadata":{"reason":"x"}}}`, `{"message":{"thread_id":"thr_a"}}`},
	{"receipt", `{"delivery_id":"dly_1","message_id":"msg_1","thread_id":"thr_b","state":"accepted","note":"private words"}`, `{"thread_id":"thr_b"}`},
	{"presence", `{"peer_id":"peer_1","state":"online","quota":{"thread_id":"no"}}`, `{"peer_id":"peer_1"}`},
	{"directory_updated", `{"peer_id":"peer_1","change":"enrolled","fields":["name"]}`, `{"peer_id":"peer_1"}`},
	{"thread_updated", `{"thread_id":"thr_c","title":"private words","participants":["peer_1"]}`, `{"thread_id":"thr_c"}`},
	{"operator_view", `{"reason":"subscription","thread_id":null}`, `{"reason":"subscription","thread_id":null}`},
	{"operator_view", `{"reason":"thread","thread_id":"thr_d"}`, `{"reason":"thread","thread_id":"thr_d"}`},
	{"operator_view", `{"reason":"thread"}`, `{"reason":"thread"}`},
	{"receipt", `{"thread_id":"thr_e","message":null,"peer_id":null}`, `{"message":null,"peer_id":null,"thread_id":"thr_e"}`},
	{"receipt", `{"thread_id":"thr_e","message":{"thread_id":null,"content":{"text":"private words"}}}`, `{"message":{"thread_id":null},"thread_id":"thr_e"}`},
	{"receipt", `{"Thread_ID":"thr_f","message":{"content":{"text":"private words"}}}`, `{}`},
	{"hub_notice", `{"change":"posted","notice":{"notice_id":"ntc_1","message":"restarting soon"}}`, `{"change":"posted","notice":{"notice_id":"ntc_1","message":"restarting soon"}}`},
}

func TestPollRefs(t *testing.T) {
	env := testhub.Start(t)
	b, secret := env.NewPeer("session", "b")
	var raw [][2]string
	for _, c := range refsCases {
		raw = append(raw, [2]string{c.typ, c.data})
	}
	appendRaw(t, env, b, raw...)
	full := mustPoll(t, env, secret, "?wait=0&after="+zeroCursor(env))
	_, body, _ := getEvents(t, env, secret, "?wait=0&detail=refs&after="+zeroCursor(env), nil)
	var refs struct {
		Events     []map[string]json.RawMessage `json:"events"`
		NextCursor string                       `json:"next_cursor"`
	}
	if err := json.Unmarshal(body, &refs); err != nil {
		t.Fatal(err)
	}
	if len(refs.Events) != len(refsCases) || len(full.Events) != len(refsCases) || refs.NextCursor != full.NextCursor {
		t.Fatalf("refs poll = %s", body)
	}
	for i, c := range refsCases {
		ev, f := refs.Events[i], full.Events[i]
		if string(f.Data) != c.data {
			t.Errorf("%s: the default answer changed: %s, want %s", c.typ, f.Data, c.data)
		}
		var cursor, typ, at string
		_ = json.Unmarshal(ev["cursor"], &cursor)
		_ = json.Unmarshal(ev["type"], &typ)
		_ = json.Unmarshal(ev["at"], &at)
		if len(ev) != 4 || cursor != f.Cursor || typ != f.Type || at != f.At {
			t.Errorf("%s: refs event = %v, want the cursor, type, at and data of %+v", c.typ, ev, f)
		}
		var got, want any
		if json.Unmarshal(ev["data"], &got) != nil || json.Unmarshal([]byte(c.want), &want) != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s %s:\nrefs data = %s\nwant        %s", c.typ, c.data, ev["data"], c.want)
		}
	}
}

// What a view reloads for an event is the same whichever form it arrives in,
// for real deliveries in both storage forms and for the frozen event corpus.
func TestPollRefsInvalidateTheSame(t *testing.T) {
	for _, mode := range deliveryModes {
		t.Run(mode.name, func(t *testing.T) {
			env := testhub.StartWith(t, func(cfg *hub.Config) { cfg.DeliveryReferences = mode.refs })
			_, aSec := env.NewPeer("grokbot", "a")
			b, secret := env.NewPeer("session", "b")
			body := sendBody("one", b)
			body["content"] = map[string]any{"text": "private words"}
			postSend(t, env, aSec, body, http.StatusAccepted)
			var raw [][2]string
			for _, f := range guardFixtures(t) {
				raw = append(raw, [2]string{f.Type, f.Data})
			}
			appendRaw(t, env, b, raw...)
			full := mustPoll(t, env, secret, "?wait=0&after="+zeroCursor(env)).Events
			_, answer, _ := getEvents(t, env, secret, "?wait=0&detail=refs&after="+zeroCursor(env), nil)
			if strings.Contains(string(answer), "private words") || strings.Contains(string(answer), "blob_states") {
				t.Fatalf("detail=refs sent a message body or blob states: %s", answer)
			}
			refs := mustPoll(t, env, secret, "?wait=0&detail=refs&after="+zeroCursor(env)).Events
			if len(refs) != len(full) || len(full) <= len(raw) {
				t.Fatalf("%d events in full, %d as refs, %d appended", len(full), len(refs), len(raw))
			}
			tagged := 0
			for i := range full {
				got, want := opapi.Tags(refs[i]), opapi.Tags(full[i])
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s: tags from refs %v = %v, want %v", full[i].Type, string(refs[i].Data), got, want)
				}
				if len(want) > 0 {
					tagged++
				}
			}
			if tagged == 0 {
				t.Fatal("no event in the corpus invalidates anything")
			}
		})
	}
}

// requestSSE asks for a stream and returns the answer unread.
func requestSSE(t *testing.T, env *testhub.Env, secret, query string) *http.Response {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, env.URL+"/v1/events"+query, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+secret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); resp.Body.Close() })
	return resp
}

// A stream takes neither option. It says so, for a client that relied on one
// would get whole events without a bound.
func TestSSERefusesPollOptions(t *testing.T) {
	env := testhub.Start(t)
	b, secret := env.NewPeer("session", "b")
	appendRaw(t, env, b, receipts(0, 1)...)
	for _, tc := range []struct{ query, field string }{
		{"limit=1", "limit"}, {"limit=500", "limit"}, {"limit=0", "limit"}, {"detail=refs", "detail"}, {"detail=everything", "detail"}, {"limit=1&detail=refs", "limit"},
	} {
		resp := requestSSE(t, env, secret, "?after="+zeroCursor(env)+"&"+tc.query)
		if resp.StatusCode == http.StatusOK { // an open stream has no end to read to
			t.Errorf("%s: the stream opened", tc.query)
			continue
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		e := mustErr(t, resp, body, http.StatusUnprocessableEntity, "invalid_value")
		if e.Error.Details["field"] != tc.field || !strings.Contains(e.Error.Message, "stream") {
			t.Errorf("%s: error = %+v, want field %s and a word about the stream", tc.query, e.Error, tc.field)
		}
	}
	// An empty value counts as none here too.
	s := openSSE(t, env, secret, "?limit=&detail=&after="+zeroCursor(env), nil).start()
	s.expectPreamble(t, zeroCursor(env))
	if f := s.nextEvent(t, 5*time.Second); f.Event != "receipt" {
		t.Fatalf("frame = %+v, want the receipt", f)
	}
	s.cancel()
}
