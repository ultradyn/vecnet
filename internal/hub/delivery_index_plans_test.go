package hub

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/store"
)

// planProbe records the statements the production helpers run, so these tests
// explain the shipped SQL rather than a copy that could drift from it.
type planProbe struct {
	mu    sync.Mutex
	stmts []planStmt
}

type planStmt struct {
	sql  string
	args []any
}

func (p *planProbe) note(query string, args []driver.NamedValue) {
	s := planStmt{sql: query}
	for _, a := range args {
		s.args = append(s.args, a.Value)
	}
	p.mu.Lock()
	p.stmts = append(p.stmts, s)
	p.mu.Unlock()
}

// find returns the last recorded statement containing every part.
func (p *planProbe) find(t *testing.T, parts ...string) planStmt {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
next:
	for i := len(p.stmts) - 1; i >= 0; i-- {
		for _, part := range parts {
			if !strings.Contains(p.stmts[i].sql, part) {
				continue next
			}
		}
		return p.stmts[i]
	}
	t.Fatalf("no recorded statement contains %q", parts)
	return planStmt{}
}

type planConnector struct {
	driver driver.Driver
	dsn    string
	probe  *planProbe
}

func (c planConnector) Driver() driver.Driver { return c.driver }
func (c planConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return planConn{Conn: conn, probe: c.probe}, nil
}

type planConn struct {
	driver.Conn
	probe *planProbe
}

func (c planConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}

func (c planConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.probe.note(q, args)
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
}

func (c planConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	c.probe.note(q, args)
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, args)
}

// planFixture is a hub whose tables hold far more settled history than open
// work. peer_1 has a verified route; peer_2 to peer_4 only pull.
type planFixture struct {
	t     *testing.T
	db    *store.DB // unrecorded, for fixtures and EXPLAIN
	hub   *Hub      // recorded by probe
	probe *planProbe
	now   time.Time
}

const planSettled = 8000

func newPlanFixture(t *testing.T) *planFixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "plans.db")
	db, err := store.OpenWithSynchronous(path, "normal")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	probe := &planProbe{}
	recorded := sql.OpenDB(planConnector{driver: db.Driver(), dsn: "file:" + path + "?_txlock=immediate&_pragma=busy_timeout(5000)", probe: probe})
	t.Cleanup(func() { recorded.Close() })
	now := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	f := &planFixture{t: t, db: db, probe: probe, now: now}
	f.hub = &Hub{DB: &store.DB{DB: recorded}, Now: func() time.Time { return now }}
	at := envelope.FormatTime(now)
	f.exec(`INSERT INTO principals VALUES ('prn_synthetic','plans',?)`, at)
	f.exec(`INSERT INTO routes(route_id,owner_kind,owner_id,kind,url,verified_at,created_at) VALUES ('route_1','peer','peer_1','http','https://example.test/hook',?1,?1)`, at)
	f.exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<4)
 INSERT INTO peers(peer_id,prn_id,name,kind,enrolled_at,route_id) SELECT 'peer_'||i,'prn_synthetic','synthetic '||i,'session',?1,CASE i WHEN 1 THEN 'route_1' END FROM n`, at)
	f.exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<?2)
 INSERT INTO threads(thr_id,created_by,created_at,last_message_at) SELECT 'thr_'||i,'peer_'||(i%4+1),?1,?1 FROM n`, at, planSettled/20)
	f.hub.Preferences, err = newPreferences(f.hub.DB, Config{}, f.hub.Now)
	if err != nil {
		t.Fatal(err)
	}
	f.deliveries(1, planSettled, "accepted")
	f.deliveries(planSettled+1, 40, "queued")
	return f
}

// deliveries adds n deliveries from event seq first on, dealt over the four
// peers and 400 threads. Only peer_1's carry a route.
func (f *planFixture) deliveries(first, n int, state string) {
	f.t.Helper()
	at := envelope.FormatTime(f.now)
	f.exec(`WITH RECURSIVE n(i) AS (VALUES(?1) UNION ALL SELECT i+1 FROM n WHERE i<?1+?2-1)
 INSERT INTO events(seq,owner,type,at,data) SELECT i,'peer_'||(i%4+1),'delivery',?3,json_object('delivery_id','dly_'||i) FROM n`, first, n, at)
	f.exec(`WITH RECURSIVE n(i) AS (VALUES(?1) UNION ALL SELECT i+1 FROM n WHERE i<?1+?2-1)
 INSERT INTO messages(msg_id,thr_id,seq,sender,kind,created_at,body) SELECT 'msg_'||i,'thr_'||(i%400+1),i,'peer_sender','message',?3,'{}' FROM n`, first, n, at)
	f.exec(`WITH RECURSIVE n(i) AS (VALUES(?1) UNION ALL SELECT i+1 FROM n WHERE i<?1+?2-1)
 INSERT INTO deliveries(dly_id,msg_id,thr_id,recipient,priority,state,attempts_left,route_id,expires_at,created_at,updated_at,event_seq,body_sha256)
 SELECT 'dly_'||i,'msg_'||i,'thr_'||(i%400+1),'peer_'||(i%4+1),'wake',?4,8,CASE i%4 WHEN 0 THEN 'route_1' END,'2026-12-01T00:00:00.000Z',?3,?3,i,'inline-fixture' FROM n`, first, n, at, state)
}

func (f *planFixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.db.Exec(q, args...); err != nil {
		f.t.Fatal(err)
	}
}

// rolledBack runs fn in a recorded transaction and keeps none of its writes.
func (f *planFixture) rolledBack(fn func(tx *sql.Tx) error) {
	f.t.Helper()
	tx, err := f.hub.DB.BeginTx(context.Background(), nil)
	if err != nil {
		f.t.Fatal(err)
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		f.t.Fatal(err)
	}
}

func (f *planFixture) explain(s planStmt) string {
	f.t.Helper()
	rows, err := f.db.Query("EXPLAIN QUERY PLAN "+s.sql, s.args...)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var plan string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			f.t.Fatal(err)
		}
		plan += detail + "\n"
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	return plan
}

// bothPlans runs check with and without planner statistics: the hub never runs
// ANALYZE, but an operator's database may carry them.
func (f *planFixture) bothPlans(check func(t *testing.T)) {
	parent := f.t
	parent.Helper()
	run := func(name string) {
		parent.Run(name, func(t *testing.T) {
			f.t = t
			defer func() { f.t = parent }()
			check(t)
		})
	}
	run("fresh")
	f.exec(`ANALYZE`)
	run("analyzed")
}

func wantPlan(t *testing.T, name, plan string, want ...string) {
	t.Helper()
	t.Logf("%s:\n%s", name, plan)
	for _, w := range want {
		if !strings.Contains(plan, w) {
			t.Errorf("%s: the plan does not contain %q:\n%s", name, w, plan)
		}
	}
}

func TestOpenDeliveryQueriesUseOpenIndex(t *testing.T) {
	f := newPlanFixture(t)
	ctx := context.Background()
	at := envelope.FormatTime(f.now)
	const predecessor = "SEARCH p USING INDEX deliveries_open (recipient=? AND thr_id=? AND event_seq<?)"
	f.bothPlans(func(t *testing.T) {
		f.rolledBack(func(tx *sql.Tx) error {
			due, _, err := claimLegacyPushCandidates(ctx, tx, at, 16)
			if err == nil && len(due) != 10 {
				err = fmt.Errorf("claimed %d of the 10 routed heads", len(due))
			}
			return err
		})
		wantPlan(t, "claim", f.explain(f.probe.find(t, "FROM deliveries d JOIN routes r")), predecessor)

		f.rolledBack(func(tx *sql.Tx) error {
			ordered, err := grokCandidateOrdered(ctx, tx, DueDelivery{DeliveryID: "dly_8004"})
			if err == nil && !ordered {
				err = fmt.Errorf("a thread's first open delivery was not in order")
			}
			return err
		})
		wantPlan(t, "coordinated order", f.explain(f.probe.find(t, "FROM deliveries p JOIN deliveries d")), predecessor)

		f.rolledBack(func(tx *sql.Tx) error {
			got, err := acceptDeliveries(ctx, tx, []string{"peer_2"}, planSettled+40, at)
			if err == nil && len(got) != 10 {
				err = fmt.Errorf("ack accepted %d of 10 open deliveries", len(got))
			}
			return err
		})
		wantPlan(t, "ack", f.explain(f.probe.find(t, "UPDATE deliveries SET state = 'accepted'")), "USING INDEX deliveries_open (recipient=?")
	})
}

func TestHeldDeliveryQueriesUseHeldIndex(t *testing.T) {
	f := newPlanFixture(t)
	ctx := context.Background()
	f.bothPlans(func(t *testing.T) {
		for name, release := range map[string]func() error{
			"sweep":       func() error { return f.hub.releaseStaleHeld(ctx, f.now) },
			"idle report": func() error { return f.hub.OnIdle(ctx, "peer_2") },
		} {
			f.exec(`UPDATE deliveries SET held=1 WHERE recipient='peer_2' AND state='queued'`)
			if err := release(); err != nil {
				t.Fatal(err)
			}
			var held int
			if err := f.db.QueryRow(`SELECT count(*) FROM deliveries WHERE held=1`).Scan(&held); err != nil || held != 0 {
				t.Fatalf("%s left %d deliveries held, err %v", name, held, err)
			}
			wantPlan(t, name+" release", f.explain(f.probe.find(t, "UPDATE deliveries SET held = 0")), "INDEX deliveries_held (recipient=?)")
		}
		wantPlan(t, "sweep probe", f.explain(f.probe.find(t, "FROM peers p", "d.held = 1")), "USING COVERING INDEX deliveries_held (recipient=?)")
	})
}

func TestThreadLimitUsesCreatorIndex(t *testing.T) {
	f := newPlanFixture(t)
	f.bothPlans(func(t *testing.T) {
		f.rolledBack(func(tx *sql.Tx) error {
			refused, err := rateVerdict(context.Background(), tx, "per-peer", "peer_1", 1000, 20, true, f.now)
			if err == nil && refused == nil {
				err = fmt.Errorf("100 new threads this hour passed a limit of 20")
			}
			return err
		})
		plan := f.explain(f.probe.find(t, "FROM threads WHERE created_by"))
		wantPlan(t, "thread limit", plan, "USING COVERING INDEX threads_creator (created_by=? AND created_at>?)")
		if strings.Contains(plan, "TEMP B-TREE") {
			t.Errorf("the thread limit sorts its rows:\n%s", plan)
		}
	})
}

// Pull-only peers keep whole threads queued without a route. The claim must
// drop those rows before it looks for an earlier delivery in the thread.
func TestClaimSkipsUnroutedBeforeOrdering(t *testing.T) {
	f := newPlanFixture(t)
	at := envelope.FormatTime(f.now)
	f.exec(`DELETE FROM deliveries`)
	f.exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<1500)
 INSERT INTO deliveries(dly_id,msg_id,thr_id,recipient,priority,state,attempts_left,expires_at,created_at,updated_at,event_seq,body_sha256)
 SELECT 'dly_'||i,'msg_'||i,'thr_1','peer_'||(i%4+1),'wake','queued',8,'2026-12-01T00:00:00.000Z',?1,?1,i,'inline-fixture' FROM n`, at)
	if due, err := f.hub.ClaimDue(context.Background(), f.now, 16); err != nil || len(due) != 0 {
		t.Fatalf("claimed %d unrouted deliveries, err %v", len(due), err)
	}
	claim := f.probe.find(t, "FROM deliveries d JOIN routes r")
	const filter = "d.route_id IS NOT NULL AND "
	unfiltered := planStmt{sql: strings.Replace(claim.sql, filter, "", 1), args: claim.args}
	if unfiltered.sql == claim.sql {
		t.Fatalf("the claim query has no %q filter:\n%s", filter, claim.sql)
	}
	fastest := func(s planStmt) time.Duration {
		best := time.Hour
		for range 3 {
			start := time.Now()
			rows, err := f.db.Query(s.sql, s.args...)
			if err != nil {
				t.Fatal(err)
			}
			if rows.Next() {
				t.Fatal("the claim query returned an unrouted delivery")
			}
			if err := rows.Close(); err != nil {
				t.Fatal(err)
			}
			best = min(best, time.Since(start))
		}
		return best
	}
	// The same query without the filter is the yardstick, so host load cancels out.
	with, without := fastest(claim), fastest(unfiltered)
	t.Logf("1500 unrouted deliveries: %v with the filter, %v without", with, without)
	if with*5 > without {
		t.Errorf("the route filter does not run before the ordering check: %v with it, %v without", with, without)
	}
}
