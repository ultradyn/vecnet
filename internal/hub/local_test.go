package hub_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/eventlog"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/prefs"
	"github.com/XertroV/vecnet/internal/store"
	"github.com/XertroV/vecnet/internal/testhub"
)

// localEnv is a local hub on a fake clock with three sessions: a, b and c.
type localEnv struct {
	t       *testing.T
	hub     *hub.Hub
	clock   *testhub.FakeClock
	prn     string
	a, b, c string
	sends   int
}

func localHub(t *testing.T) *localEnv {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	db := testhub.FreshStore(t, filepath.Join(dir, "hub.db"))
	if err := hub.CheckMode(ctx, db, true); err != nil {
		t.Fatal(err)
	}
	l := &localEnv{t: t, clock: testhub.NewFakeClock(time.Now().UTC().Truncate(time.Millisecond))}
	var err error
	if l.hub, err = hub.New(db, hub.LocalConfig(dir), l.clock.Now); err != nil {
		t.Fatal(err)
	}
	if l.prn, err = l.hub.EnsureMachine(ctx); err != nil {
		t.Fatal(err)
	}
	l.a, l.b, l.c = l.peer("a"), l.peer("b"), l.peer("c")
	return l
}

func (l *localEnv) peer(name string) (id string) {
	l.t.Helper()
	err := l.hub.DB.Tx(context.Background(), func(tx *sql.Tx) (err error) {
		id, err = l.hub.InsertLocalPeer(context.Background(), tx, l.prn, name)
		return err
	})
	if err != nil {
		l.t.Fatal(err)
	}
	return id
}

func (l *localEnv) caller(peer string) auth.Caller {
	return auth.Caller{Kind: "peer", PrincipalID: l.prn, PeerID: peer, PeerKind: "session"}
}

// post sends body as peer from, under a key of its own.
func (l *localEnv) post(from, text string, body map[string]any) (*hub.SendResponse, error) {
	l.t.Helper()
	l.sends++
	body["idempotency_key"] = fmt.Sprintf("local-%d", l.sends)
	body["priority"] = "wake"
	body["content"] = map[string]any{"text": text}
	raw, err := json.Marshal(body)
	if err != nil {
		l.t.Fatal(err)
	}
	resp, _, err := l.hub.Send(context.Background(), l.caller(from), raw, "http_send")
	return resp, err
}

func (l *localEnv) mustPost(from, text string, body map[string]any) *hub.SendResponse {
	l.t.Helper()
	resp, err := l.post(from, text, body)
	if err != nil {
		l.t.Fatal(err)
	}
	return resp
}

// send starts a thread and returns its message id.
func (l *localEnv) send(from, to, text string) string {
	l.t.Helper()
	return l.mustPost(from, text, map[string]any{"recipients": []string{to}}).MessageID
}

func (l *localEnv) replyBody(id string) map[string]any {
	l.t.Helper()
	return map[string]any{"thread_id": l.message(id).ThreadID, "in_reply_to": id}
}

func (l *localEnv) reply(from, id string) string {
	l.t.Helper()
	return l.mustPost(from, "reply", l.replyBody(id)).MessageID
}

// replyCode answers id and returns the code of the refusal, "" if there is none.
func (l *localEnv) replyCode(from, id string) string {
	l.t.Helper()
	_, err := l.post(from, "reply", l.replyBody(id))
	return l.refusal(err)
}

func (l *localEnv) refusal(err error) string {
	l.t.Helper()
	if err == nil {
		return ""
	}
	var refused *hub.APIError
	if !errors.As(err, &refused) {
		l.t.Fatal(err)
	}
	return refused.Code
}

func (l *localEnv) message(id string) envelope.Message {
	l.t.Helper()
	var body string
	if err := l.hub.DB.QueryRow(`SELECT body FROM messages WHERE msg_id = ?`, id).Scan(&body); err != nil {
		l.t.Fatal(err)
	}
	var m envelope.Message
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		l.t.Fatal(err)
	}
	return m
}

func (l *localEnv) count(query string, args ...any) (n int) {
	l.t.Helper()
	if err := l.hub.DB.QueryRow(query, args...).Scan(&n); err != nil {
		l.t.Fatal(err)
	}
	return n
}

func (l *localEnv) exec(query string, args ...any) {
	l.t.Helper()
	if _, err := l.hub.DB.Exec(query, args...); err != nil {
		l.t.Fatal(err)
	}
}

// audit adds one audit row with the time at.
func (l *localEnv) audit(at time.Time) {
	l.t.Helper()
	l.exec(`INSERT INTO audit(at, actor, action) VALUES (?, 'test', 'test')`, envelope.FormatTime(at))
}

func TestLocalReplyNeverExpires(t *testing.T) {
	l := localHub(t)
	id := l.send(l.a, l.b, "hi")
	for i, days := range []int{8, 21} { // day 8, then day 29
		l.clock.Advance(time.Duration(days) * 24 * time.Hour)
		id = l.reply([]string{l.b, l.a}[i], id) // fails the test on any refusal
		if got, want := l.message(id).Loop.ExpiresAt, envelope.FormatTime(l.clock.Now().Add(hub.LocalRetention)); got != want {
			t.Fatal(got, want)
		}
	}
	// Later than any deadline so far: the thread's messages are due for
	// deletion, but one that is still there takes a reply.
	l.clock.Advance(hub.LocalRetention + time.Hour)
	l.reply(l.b, id)
}

func TestLocalDepthLimitStays(t *testing.T) {
	l := localHub(t)
	id := l.send(l.a, l.b, "hi")
	peers := []string{l.b, l.a}
	for i := range 32 {
		id = l.reply(peers[i%2], id)
	}
	_, err := l.post(l.b, "one too many", l.replyBody(id))
	var refused *hub.APIError
	if !errors.As(err, &refused) || refused.Code != "max_depth_exceeded" {
		t.Fatalf("reply 33: %v, want max_depth_exceeded", err)
	}
}

func TestCheckMode(t *testing.T) {
	ctx := context.Background()
	refused := func(t *testing.T, err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("got %v, want an error containing %q", err, want)
		}
	}
	t.Run("local", func(t *testing.T) {
		db := testhub.FreshStore(t, filepath.Join(t.TempDir(), "hub.db"))
		if err := hub.CheckMode(ctx, db, true); err != nil {
			t.Fatal(err)
		}
		if mode, err := db.Meta(ctx, "hub_mode"); err != nil || mode != "local" {
			t.Fatalf("hub_mode = %q, %v; want local", mode, err)
		}
		refused(t, hub.CheckMode(ctx, db, false), "belongs to a local hub")
	})
	t.Run("local restart", func(t *testing.T) {
		if err := hub.CheckMode(ctx, localHub(t).hub.DB, true); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("main", func(t *testing.T) {
		db := testhub.FreshStore(t, filepath.Join(t.TempDir(), "hub.db"))
		if err := hub.CheckMode(ctx, db, false); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := hub.InitOperator(ctx, db, "operator", nil); err != nil {
			t.Fatal(err)
		}
		if err := hub.CheckMode(ctx, db, false); err != nil {
			t.Fatal(err)
		}
		refused(t, hub.CheckMode(ctx, db, true), "belongs to a main hub")
		if mode, err := db.Meta(ctx, "hub_mode"); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("a main hub's database has the mark %q, %v", mode, err)
		}
	})
	// docs/DEPLOY.md starts the hub first and runs init later.
	t.Run("main before init", func(t *testing.T) {
		dir := t.TempDir()
		db := testhub.FreshStore(t, filepath.Join(dir, "hub.db"))
		cfg := hub.DefaultConfig()
		cfg.DataDir = dir
		if _, err := hub.New(db, cfg, nil); err != nil {
			t.Fatal(err)
		}
		refused(t, hub.CheckMode(ctx, db, true), "belongs to a main hub")
		if err := hub.CheckMode(ctx, db, false); err != nil {
			t.Fatal(err)
		}
		if _, _, created, err := hub.InitOperator(ctx, db, "operator", nil); err != nil || !created {
			t.Fatalf("init after the refused local start: created %v, %v", created, err)
		}
	})
	t.Run("local start between the check and init", func(t *testing.T) {
		db := testhub.FreshStore(t, filepath.Join(t.TempDir(), "hub.db"))
		for _, local := range []bool{false, true} {
			if err := hub.CheckMode(ctx, db, local); err != nil {
				t.Fatal(err)
			}
		}
		_, secret, created, err := hub.InitOperator(ctx, db, "operator", nil)
		refused(t, err, "belongs to a local hub")
		var rows int
		if err := db.QueryRow(`SELECT (SELECT count(*) FROM principals) + (SELECT count(*) FROM peers) + (SELECT count(*) FROM credentials)`).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if secret != "" || created || rows != 0 {
			t.Fatalf("refused init: secret returned %v, created %v, %d rows left", secret != "", created, rows)
		}
	})
	t.Run("read-only empty file without tables", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "hub.db")
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		ro, err := store.OpenReadOnly(path)
		if err != nil {
			t.Fatal(err)
		}
		defer ro.Close()
		for _, local := range []bool{false, true} {
			if err := hub.CheckModeReadOnly(ctx, ro, local); err != nil {
				t.Errorf("CheckModeReadOnly(local=%v) on empty db: %v", local, err)
			}
		}
	})
	t.Run("read-only refuses wrong mode", func(t *testing.T) {
		localPath := filepath.Join(t.TempDir(), "local.db")
		ldb := testhub.FreshStore(t, localPath)
		if err := hub.CheckMode(ctx, ldb, true); err != nil {
			t.Fatal(err)
		}
		roLocal, err := store.OpenReadOnly(localPath)
		if err != nil {
			t.Fatal(err)
		}
		defer roLocal.Close()
		if err := hub.CheckModeReadOnly(ctx, roLocal, true); err != nil {
			t.Errorf("local on local: %v", err)
		}
		refused(t, hub.CheckModeReadOnly(ctx, roLocal, false), "belongs to a local hub")

		mainPath := filepath.Join(t.TempDir(), "main.db")
		mdb := testhub.FreshStore(t, mainPath)
		if _, _, _, err := hub.InitOperator(ctx, mdb, "operator", nil); err != nil {
			t.Fatal(err)
		}
		roMain, err := store.OpenReadOnly(mainPath)
		if err != nil {
			t.Fatal(err)
		}
		defer roMain.Close()
		if err := hub.CheckModeReadOnly(ctx, roMain, false); err != nil {
			t.Errorf("main on main: %v", err)
		}
		refused(t, hub.CheckModeReadOnly(ctx, roMain, true), "belongs to a main hub")
	})
}

func TestMachineCredential(t *testing.T) {
	l := localHub(t)
	ctx := context.Background()
	if again, err := l.hub.EnsureMachine(ctx); err != nil || again != l.prn {
		t.Fatalf("second EnsureMachine = %q, %v; want %q", again, err, l.prn)
	}
	if n := l.count(`SELECT count(*) FROM principals`); n != 1 {
		t.Fatalf("%d principals, want 1", n)
	}
	reissue := func() string {
		t.Helper()
		secret, err := l.hub.ReissueMachine(ctx, l.prn)
		if err != nil {
			t.Fatal(err)
		}
		c, err := l.hub.Auth.Resolve(ctx, secret)
		if err != nil || c.Kind != "principal" || c.PrincipalID != l.prn {
			t.Fatalf("the new credential resolves to %+v, %v", c, err)
		}
		return secret
	}
	first := reissue()
	l.send(l.a, l.b, "hi")
	reissue()
	if _, err := l.hub.Auth.Resolve(ctx, first); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("the old credential: %v, want ErrUnauthenticated", err)
	}
	if peers, messages := l.count(`SELECT count(*) FROM peers`), l.count(`SELECT count(*) FROM messages`); peers != 3 || messages != 1 {
		t.Fatalf("%d peers and %d messages after a new credential, want 3 and 1", peers, messages)
	}
}

func TestLocalPeersAreQuiet(t *testing.T) {
	l := localHub(t)
	if n := l.count(`SELECT count(*) FROM events WHERE type = 'directory_updated'`); n != 0 {
		t.Errorf("%d directory events, want none", n)
	}
	if n := l.count(`SELECT count(*) FROM peers WHERE kind = 'session' AND threads_per_hour = 200`); n != 3 {
		t.Errorf("%d of 3 peers are sessions that may start 200 threads an hour", n)
	}
	for _, key := range []string{"agents.auto_archive_after", "presence.send_warning_after", "threads.auto_archive_share"} {
		prefValue(t, l.hub.Preferences.Current(), key, 0, prefs.SourceFlag, "--local")
	}
	l.send(l.a, l.c, "before")
	l.clock.Advance(21 * 24 * time.Hour)
	l.hub.Tick(context.Background(), true)
	if n := l.count(`SELECT count(*) FROM peers WHERE disabled = 0 AND archived_at IS NULL`); n != 3 {
		t.Errorf("%d of 3 peers are enabled after three weeks", n)
	}
	if got := l.mustPost(l.a, "after", map[string]any{"recipients": []string{l.c}}).Warnings; len(got) != 0 {
		t.Errorf("warnings %+v, want none", got)
	}
}

func TestAcceptShownTx(t *testing.T) {
	l := localHub(t)
	ctx := context.Background()
	toB := map[string]any{"recipients": []string{l.b}}
	first := l.mustPost(l.a, "first", toB).Deliveries[0].DeliveryID
	sent := l.mustPost(l.c, "second", toB)
	second := sent.Deliveries[0].DeliveryID
	accept := func(peer string, want ...string) {
		t.Helper()
		var notify []string
		err := l.hub.DB.Tx(ctx, func(tx *sql.Tx) (err error) {
			notify, err = l.hub.AcceptShownTx(ctx, tx, peer, []string{second})
			return err
		})
		if err != nil || !slices.Equal(notify, want) {
			t.Fatalf("AcceptShownTx(%s) = %v, %v; want %v", peer, notify, err, want)
		}
	}
	state := func(dly string) (s string) {
		t.Helper()
		if err := l.hub.DB.QueryRow(`SELECT state FROM deliveries WHERE dly_id = ?`, dly).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	accept(l.a) // not a's delivery
	if got := state(second); got != "queued" {
		t.Fatalf("another peer moved the delivery to %q", got)
	}
	failed := errors.New("the caller's own write failed")
	if err := l.hub.DB.Tx(ctx, func(tx *sql.Tx) error {
		if _, err := l.hub.AcceptShownTx(ctx, tx, l.b, []string{second}); err != nil {
			return err
		}
		return failed
	}); !errors.Is(err, failed) {
		t.Fatalf("rolled back transaction: %v", err)
	}
	if got := state(second); got != "queued" {
		t.Fatalf("after a rollback the delivery is %q", got)
	}
	accept(l.b, l.c)
	accept(l.b)
	if a, b := state(first), state(second); a != "queued" || b != "accepted" {
		t.Fatalf("deliveries are %q and %q, want queued and accepted", a, b)
	}
	events, err := l.hub.Log.Read(ctx, []string{l.a, l.b, l.c}, eventlog.Cursor{Epoch: l.hub.Log.Epoch()}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []envelope.Receipt
	for _, ev := range events {
		if ev.Type != "receipt" {
			continue
		}
		var r envelope.Receipt
		if err := json.Unmarshal(ev.Data, &r); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	want := envelope.Receipt{DeliveryID: second, MessageID: sent.MessageID, ThreadID: sent.ThreadID, State: "accepted", By: l.b, At: envelope.FormatTime(l.clock.Now())}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("receipts %+v, want one: %+v", got, want)
	}
	if n := l.count(`SELECT count(*) FROM events WHERE type = 'receipt' AND owner = ?`, l.c); n != 1 {
		t.Fatalf("%d receipts in the sender's log, want 1", n)
	}
}

func TestFullText(t *testing.T) {
	l := localHub(t)
	ctx := context.Background()
	long := strings.Repeat("one line of text\n", 353)[:6000]
	for _, text := range []string{"short", long} {
		m := l.message(l.send(l.a, l.b, text))
		if m.Content.Truncated != (text == long) {
			t.Fatalf("a text of %d bytes: truncated = %v", len(text), m.Content.Truncated)
		}
		if got, err := l.hub.FullText(ctx, l.caller(l.b), m); err != nil || got != text {
			t.Fatalf("recipient got %d of %d bytes, %v", len(got), len(text), err)
		}
		if text == long {
			if got, err := l.hub.FullText(ctx, l.caller(l.c), m); err == nil {
				t.Fatalf("a third peer read %d bytes", len(got))
			}
		}
	}
}
