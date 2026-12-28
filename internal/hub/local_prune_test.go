package hub_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/eventlog"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/testhub"
)

func (l *localEnv) prune() {
	l.t.Helper()
	if err := l.hub.PruneLocal(context.Background()); err != nil {
		l.t.Fatal(err)
	}
}

func (l *localEnv) wantCounts(want map[string]int) {
	l.t.Helper()
	for q, n := range want {
		if got := l.count(q); got != n {
			l.t.Errorf("%s = %d, want %d", q, got, n)
		}
	}
}

// copies adds n copies of message id to its thread, each with a delivery, an
// event, an audit row and a send key of its own.
func (l *localEnv) copies(id string, n int) {
	l.t.Helper()
	const numbers = `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i < ?2) `
	for _, q := range []string{
		`INSERT INTO messages(msg_id, thr_id, seq, sender, kind, created_at, body)
			SELECT msg_id||'-'||i, thr_id, seq+i, sender, kind, created_at, body FROM n, messages WHERE msg_id = ?1`,
		`INSERT INTO deliveries(dly_id, msg_id, thr_id, recipient, priority, state, attempts_left, expires_at, created_at, updated_at, event_seq, body_sha256)
			SELECT dly_id||'-'||i, msg_id||'-'||i, thr_id, recipient, priority, state, attempts_left, expires_at, created_at, updated_at, event_seq, body_sha256
			FROM n, deliveries WHERE msg_id = ?1`,
		`INSERT INTO events(owner, type, at, data)
			SELECT owner, type, at, data FROM n, events WHERE seq = (SELECT event_seq FROM deliveries WHERE msg_id = ?1)`,
		`INSERT INTO audit(at, actor, action) SELECT created_at, sender, 'send' FROM n, messages WHERE msg_id = ?1`,
		`INSERT INTO idempotency(sender, key, body_sha256, response, created_at)
			SELECT sender, 'copy-'||i, '', '{}', created_at FROM n, messages WHERE msg_id = ?1`,
	} {
		l.exec(numbers+q, id, n)
	}
}

func TestPruneLocal(t *testing.T) {
	l := localHub(t)
	l.send(l.a, l.b, strings.Repeat("x", 6000)) // stored outside the row, never read
	l.clock.Advance(2 * 24 * time.Hour)
	young := l.send(l.a, l.c, "keep")
	l.clock.Advance(28*24*time.Hour + time.Minute)
	limit := l.clock.Now().Add(-hub.LocalRetention)
	// The hub's own audit rows carry the real time, at which the clock started.
	l.audit(limit.Add(-time.Minute))
	l.audit(limit.Add(time.Minute))
	l.prune()
	l.wantCounts(map[string]int{
		`SELECT count(*) FROM messages`:                                               1,
		`SELECT count(*) FROM deliveries`:                                             1,
		`SELECT count(*) FROM threads`:                                                1,
		`SELECT count(*) FROM thread_participants`:                                    2,
		`SELECT count(*) FROM blob_refs`:                                              0,
		`SELECT count(*) FROM blobs`:                                                  0,
		`SELECT count(*) FROM idempotency`:                                            0,
		`SELECT count(*) FROM events`:                                                 1,
		`SELECT count(*) FROM events WHERE at < '` + envelope.FormatTime(limit) + `'`: 0,
		`SELECT count(*) FROM audit`:                                                  1,
		`SELECT count(*) FROM peers`:                                                  3,
	})
	if code := l.replyCode(l.c, young); code != "" {
		t.Errorf("a reply in the young thread: %s", code)
	}
}

// An old message goes although its thread is still in use. The two messages
// share one stored text.
func TestPruneLocalThreadInUse(t *testing.T) {
	l := localHub(t)
	long := strings.Repeat("x", 6000)
	old := l.send(l.a, l.b, long)
	l.clock.Advance(10 * 24 * time.Hour)
	young := l.mustPost(l.b, long, l.replyBody(old)).MessageID
	l.clock.Advance(20 * 24 * time.Hour)
	l.prune() // exactly 30 days: not older
	l.wantCounts(map[string]int{`SELECT count(*) FROM messages`: 2, `SELECT count(*) FROM events`: 2})
	l.clock.Advance(time.Millisecond)
	l.prune()
	l.wantCounts(map[string]int{
		`SELECT count(*) FROM messages`:            1,
		`SELECT count(*) FROM deliveries`:          1,
		`SELECT count(*) FROM events`:              1,
		`SELECT count(*) FROM threads`:             1,
		`SELECT count(*) FROM thread_participants`: 2,
	})
	if got, err := l.hub.FullText(context.Background(), l.caller(l.a), l.message(young)); err != nil || got != long {
		t.Errorf("the young message has %d of %d bytes, %v", len(got), len(long), err)
	}
	if code := l.replyCode(l.a, young); code != "" {
		t.Errorf("a reply to the young message: %s", code)
	}
}

// The clock was ahead for the first message, so the thread's last message is
// the older one. The thread stays as long as it has a message. The event of the
// old message holds its text, so it goes too, although a newer one precedes it.
func TestPruneLocalClockSetBack(t *testing.T) {
	l := localHub(t)
	first := l.send(l.a, l.b, "ahead")
	l.clock.Advance(-10 * 24 * time.Hour)
	l.reply(l.b, first)
	l.clock.Advance(hub.LocalRetention + time.Minute)
	l.prune()
	l.wantCounts(map[string]int{
		`SELECT count(*) FROM messages`: 1,
		`SELECT count(*) FROM threads`:  1,
		`SELECT count(*) FROM events`:   1,
		`SELECT count(*) FROM events WHERE json_extract(data, '$.message.message_id') = '` + first + `'`: 1,
	})
	if code := l.replyCode(l.b, first); code != "" {
		t.Errorf("a reply to the message that is left: %s", code)
	}
}

func TestPruneLocalRefusesMainHub(t *testing.T) {
	env := testhub.Start(t)
	_, secret := env.NewPeer("session", "a")
	b, _ := env.NewPeer("session", "b")
	mustSend(t, env, secret, req("k", b))
	env.Now.Advance(hub.LocalRetention + 24*time.Hour)
	tables := []string{"messages", "deliveries", "events", "threads", "thread_participants", "audit", "idempotency", "peers"}
	before := map[string]int{}
	for _, table := range tables {
		if before[table] = count(t, env, `SELECT count(*) FROM `+table); before[table] == 0 {
			t.Fatalf("%s is empty before the call", table)
		}
	}
	if err := env.Hub.PruneLocal(context.Background()); err == nil || !strings.Contains(err.Error(), "main hub") {
		t.Errorf("PruneLocal on a main hub: %v, want a refusal", err)
	}
	for _, table := range tables {
		if got := count(t, env, `SELECT count(*) FROM `+table); got != before[table] {
			t.Errorf("%s has %d rows, want the %d from before", table, got, before[table])
		}
	}
}

func TestPruneLocalInSlices(t *testing.T) {
	l := localHub(t)
	l.copies(l.send(l.a, l.b, "old"), 1199)
	l.wantCounts(map[string]int{`SELECT count(*) FROM messages`: 1200, `SELECT count(*) FROM deliveries`: 1200, `SELECT count(*) FROM events`: 1200})
	l.clock.Advance(hub.LocalRetention + time.Hour)
	l.prune()
	for _, table := range []string{"messages", "deliveries", "events", "threads", "thread_participants", "audit", "idempotency"} {
		l.wantCounts(map[string]int{`SELECT count(*) FROM ` + table: 0})
	}
}

func TestPruneLocalLoopParent(t *testing.T) {
	l := localHub(t)
	loopParent := func(id string) {
		l.exec(`INSERT INTO thread_history_loop_parents(thr_id, msg_id, seq, loop)
			SELECT thr_id, 'msg_gone', seq, json_extract(body, '$.loop') FROM messages WHERE msg_id = ?`, id)
	}
	loopParent(l.send(l.a, l.b, "old"))
	l.clock.Advance(2 * 24 * time.Hour)
	young := l.send(l.a, l.b, "young")
	loopParent(young)
	l.clock.Advance(29 * 24 * time.Hour)
	l.prune()
	l.wantCounts(map[string]int{
		`SELECT count(*) FROM threads`:                     1,
		`SELECT count(*) FROM thread_history_loop_parents`: 1,
		`SELECT count(*) FROM thread_history_loop_parents WHERE thr_id = '` + l.message(young).ThreadID + `'`: 1,
	})
}

// record makes peer a session that ended at the given time, or runs if at is zero.
func (l *localEnv) record(peer string, at time.Time) {
	l.t.Helper()
	var ended any
	if !at.IsZero() {
		ended = envelope.FormatTime(at)
	}
	now := envelope.FormatTime(l.clock.Now())
	l.exec(`INSERT INTO local_sessions(peer_id, client, session_id, created_at, last_active_at, ended_at) VALUES (?1, 'claude', ?1, ?2, ?2, ?3)`, peer, now, ended)
	l.exec(`INSERT INTO local_session_ids(client, session_id, peer_id, first_seen) VALUES ('claude', ?1, ?1, ?2)`, peer, now)
}

func TestPruneLocalRecords(t *testing.T) {
	l := localHub(t)
	ctx := context.Background()
	gone, waiting, recent, running := l.peer("gone"), l.peer("waiting"), l.peer("recent"), l.peer("running")
	day := func(n int) time.Duration { return time.Duration(n) * 24 * time.Hour }
	start := l.clock.Now()
	sent := l.mustPost(gone, "hi", map[string]any{"recipients": []string{l.b}})
	if err := l.hub.Log.Ack(ctx, nil, gone, "*", eventlog.Cursor{Epoch: l.hub.Log.Epoch(), Seq: 1}); err != nil {
		t.Fatal(err)
	}
	l.record(gone, start.Add(day(1)))
	l.record(waiting, start.Add(day(1)))
	l.record(recent, start.Add(day(3)))
	l.record(running, time.Time{})
	l.exec(`UPDATE local_sessions SET parent_peer_id = ?, parent_via = 'ancestry' WHERE peer_id = ?`, gone, running)
	// The message is read late, so its receipt is younger than 30 days when
	// the message and the session that sent it go.
	l.clock.Advance(day(27))
	if err := l.hub.DB.Tx(ctx, func(tx *sql.Tx) error {
		_, err := l.hub.AcceptShownTx(ctx, tx, l.b, []string{sent.Deliveries[0].DeliveryID})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	l.clock.Advance(day(3))
	mail := l.send(l.a, waiting, "wait")
	l.clock.Advance(day(2)) // day 32
	l.prune()
	for _, table := range []string{"local_sessions", "local_session_ids", "peers"} {
		for _, p := range []struct {
			name, id string
			want     int
		}{{"gone", gone, 0}, {"waiting", waiting, 1}, {"recent", recent, 1}, {"running", running, 1}} {
			if got := l.count(`SELECT count(*) FROM `+table+` WHERE peer_id = ?`, p.id); got != p.want {
				t.Errorf("%s has %d rows of the session %q, want %d", table, got, p.name, p.want)
			}
		}
	}
	for _, table := range []string{"acks", "event_retention", "events"} {
		if got := l.count(`SELECT count(*) FROM `+table+` WHERE owner = ?`, gone); got != 0 {
			t.Errorf("%s has %d rows of the session that is gone", table, got)
		}
	}
	l.wantCounts(map[string]int{
		`SELECT count(*) FROM events WHERE type = 'directory_updated'`:                       0,
		`SELECT count(*) FROM local_sessions WHERE parent_peer_id IS NOT NULL`:               0,
		`SELECT count(*) FROM deliveries WHERE state = 'queued' AND msg_id = '` + mail + `'`: 1,
		`SELECT count(*) FROM thread_participants WHERE peer_id = '` + waiting + `'`:         1,
	})
}

func TestPruneLocalLaunchTokens(t *testing.T) {
	l := localHub(t)
	l.record(l.a, time.Time{})
	now := l.clock.Now()
	token := func(name string, expires time.Time, used any) {
		l.exec(`INSERT INTO local_launch_tokens(token_hash, parent_peer_id, created_at, expires_at, used_at) VALUES (?, ?, ?, ?, ?)`,
			name, l.a, envelope.FormatTime(now), envelope.FormatTime(expires), used)
	}
	token("used", now.Add(time.Hour), envelope.FormatTime(now))
	token("expired", now, nil)
	token("live", now.Add(time.Millisecond), nil)
	l.prune()
	l.wantCounts(map[string]int{
		`SELECT count(*) FROM local_launch_tokens`:                           1,
		`SELECT count(*) FROM local_launch_tokens WHERE token_hash = 'live'`: 1,
	})
}

func TestPruneLocalReactionOps(t *testing.T) {
	l := localHub(t)
	now := l.clock.Now()
	op := func(at time.Time) {
		l.exec(`INSERT INTO reaction_ops(peer_id, at) VALUES (?, ?)`, l.a, envelope.FormatTime(at))
	}
	for range 1201 {
		op(now.Add(-time.Hour - time.Millisecond))
	}
	op(now.Add(-time.Hour))
	op(now)
	l.prune()
	l.wantCounts(map[string]int{`SELECT count(*) FROM reaction_ops`: 2})
}

// A send into the thread that arrives between two transactions is refused or
// keeps the thread with its participants. It names no message, because one that
// names a deleted message is refused anyway.
func TestPruneLocalSendInBetween(t *testing.T) {
	accepted, refused := 0, 0
	for k := 0; ; k++ {
		l := localHub(t)
		body := map[string]any{"thread_id": l.message(l.send(l.a, l.b, "old")).ThreadID}
		l.clock.Advance(hub.LocalRetention + time.Minute)
		var begun atomic.Int64
		code := "none sent"
		sent := make(chan string, 1)
		send := func() {
			_, err := l.post(l.b, "new", body)
			sent <- l.refusal(err)
		}
		if k == 0 {
			send()
		}
		probeRetentionSQL(t, l.hub, &retentionProbe{begin: func(context.Context, driver.TxOptions) error {
			// The send reads before transaction k and gets the next turn to write.
			if begun.Add(1) == int64(k) {
				go send()
				for l.hub.DB.WritesWaiting() == 0 && len(sent) == 0 {
					time.Sleep(time.Millisecond)
				}
			}
			return nil
		}})
		l.prune()
		if k == 0 || begun.Load() >= int64(k) {
			code = <-sent
		}
		want := 0
		switch code {
		case "":
			accepted++
			want = 1
		case "unknown_thread": // the thread is gone
			refused++
		case "none sent": // k is past the last transaction
			if accepted < 2 || refused == 0 {
				t.Fatalf("%d sends accepted and %d refused, want one before the events go, one before the message goes and one after", accepted, refused)
			}
			return
		default:
			t.Fatalf("a send after transaction %d: %s", k, code)
		}
		l.wantCounts(map[string]int{
			`SELECT count(*) FROM messages`:            want,
			`SELECT count(*) FROM deliveries`:          want,
			`SELECT count(*) FROM events`:              want,
			`SELECT count(*) FROM threads`:             want,
			`SELECT count(*) FROM thread_participants`: 2 * want,
		})
		if t.Failed() {
			t.Fatalf("the send came after transaction %d and got %q", k, code)
		}
	}
}
