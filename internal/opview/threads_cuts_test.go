package opview_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/opapi"
	"github.com/XertroV/vecnet/internal/opview"
	"github.com/XertroV/vecnet/internal/testhub"
)

// statementCounter opens the hub's database through its real driver and counts
// the queries that contain match.
type statementCounter struct {
	driver     driver.Driver
	dsn, match string
	n          atomic.Int64
}

func (c *statementCounter) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return countedConn{conn, c}, nil
}
func (c *statementCounter) Driver() driver.Driver { return c.driver }

type countedConn struct {
	driver.Conn
	counter *statementCounter
}

func (c countedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}
func (c countedConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, args)
}
func (c countedConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(q, c.counter.match) {
		c.counter.n.Add(1)
	}
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
}

func countStatements(t *testing.T, env *testhub.Env, match string) *statementCounter {
	t.Helper()
	original := *env.Hub.DB
	c := &statementCounter{driver: original.Driver(), match: match,
		dsn: "file:" + filepath.Join(env.Hub.Cfg.DataDir, "hub.db") + "?_txlock=immediate&_pragma=busy_timeout(5000)"}
	counted := sql.OpenDB(c)
	env.Hub.DB.DB, env.Hub.DB.Writer = counted, nil // writes go through it too
	t.Cleanup(func() { env.Hub.DB.DB, env.Hub.DB.Writer = original.DB, original.Writer; counted.Close() })
	return c
}

// The list reads the cuts of its page at once and the detail view reads those
// of one thread. Both must name the same cut.
func TestThreadsListShowsTheCutOfEachThread(t *testing.T) {
	env := testhub.Start(t)
	peer, secret := env.NewPeer("session", "sender")
	thread := func() string {
		return threadSend(t, env, secret, "", []string{env.OperatorPeer}, nil).ThreadID
	}
	repeated, tied, shared, exhausted, old, uncut, offPage := thread(), thread(), thread(), thread(), thread(), thread(), thread()
	now := env.Now.Now()
	cut := func(ago time.Duration, reason string, targets ...string) {
		t.Helper()
		ids, err := json.Marshal(targets)
		if err != nil {
			t.Fatal(err)
		}
		threadExecFixture(t, env, `INSERT INTO audit(at,actor,action,target_ids,detail) VALUES(?,?,'loop_cut',?,json_object('reason',?))`,
			envelope.FormatTime(now.Add(-ago)), peer, string(ids), reason)
	}
	cut(2*time.Hour, "newest", repeated)
	cut(3*time.Hour, "older, recorded later", repeated)
	cut(time.Hour, "tied, first", tied)
	cut(time.Hour, "tied, last", tied)
	cut(5*time.Hour, "shared", shared, tied, repeated)
	cut(24*time.Hour+time.Millisecond, "outside the window", old)
	cut(24*time.Hour, "on its edge", exhausted)
	cut(time.Minute, "on another page", offPage)
	threadExecFixture(t, env, `UPDATE threads SET budget_remaining=0 WHERE thr_id IN (?,?)`, exhausted, old)
	threadExecFixture(t, env, `UPDATE threads SET last_message_at='2020-01-01T00:00:00.000Z' WHERE thr_id=?`, offPage)

	cuts := countStatements(t, env, "loop_cut")
	page, err := opview.New(env.Hub).Threads(threadCtx, opapi.ThreadQuery{Limit: 6})
	if err != nil {
		t.Fatal(err)
	}
	if n := cuts.n.Load(); n != 1 {
		t.Errorf("a page of %d threads read the loop cuts %d times, want once", len(page.Threads), n)
	}
	if _, err := opview.New(env.Hub).Threads(threadCtx, opapi.ThreadQuery{Q: "no such title"}); err != nil {
		t.Fatal(err)
	}
	if n := cuts.n.Load(); n != 1 {
		t.Errorf("an empty page read the loop cuts")
	}
	at := func(ago time.Duration) string { return envelope.FormatTime(now.Add(-ago)) }
	want := map[string]*opapi.CutInfo{
		repeated:  {Reason: "newest", At: at(2 * time.Hour)},
		tied:      {Reason: "tied, last", At: at(time.Hour)},
		shared:    {Reason: "shared", At: at(5 * time.Hour)},
		exhausted: {Reason: "on its edge", At: at(24 * time.Hour)},
		old:       {Reason: "thread_budget_exhausted", At: envelope.FormatTime(now)},
		uncut:     nil,
	}
	got := map[string]*opapi.CutInfo{}
	for _, row := range page.Threads {
		got[row.Thread.ThreadID] = row.Cut
		if detail := threadDetail(t, env, row.Thread.ThreadID).Row; !reflect.DeepEqual(row, detail) {
			t.Errorf("list row %+v differs from the detail view's %+v", row, detail)
		}
	}
	if !reflect.DeepEqual(got, want) {
		raw, _ := json.MarshalIndent([]any{got, want}, "", " ")
		t.Fatalf("cuts, got then want: %s", raw)
	}
}
