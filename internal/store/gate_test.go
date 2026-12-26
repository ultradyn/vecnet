package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"modernc.org/sqlite"
)

func gateDB(t *testing.T) (db *DB, path string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "hub.db")
	db, err := OpenWithSynchronous(path, "normal")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db, path
}

func addCounter(ctx context.Context, tx *sql.Tx, name string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO counters(name, value) VALUES (?, 1)`, name)
	return err
}

func gateCounters(t *testing.T, db *DB) (names []string) {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM counters ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return names
}

// holdWrite starts a write that keeps the lock until release is called.
func holdWrite(t *testing.T, db *DB) (release func()) {
	t.Helper()
	held, let, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- db.Tx(context.Background(), func(*sql.Tx) error {
			close(held)
			<-let
			return nil
		})
	}()
	select {
	case <-held:
	case err := <-done:
		t.Fatalf("held write: %v", err)
	}
	return func() {
		t.Helper()
		close(let)
		if err := <-done; err != nil {
			t.Errorf("held write: %v", err)
		}
	}
}

// foreignLock takes the write lock as another process would.
func foreignLock(t *testing.T, path string) (release func()) {
	t.Helper()
	other, err := sql.Open("sqlite", "file:"+uriPathEscaper.Replace(path)+"?_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := other.Begin()
	if err != nil {
		t.Fatal(err)
	}
	release = func() { _ = tx.Rollback(); other.Close() }
	t.Cleanup(release)
	return release
}

// waitWaiting waits until n writes are in line for their turn. A write is counted a
// moment before it is in line, and until then the next one can still get before it.
func waitWaiting(t *testing.T, db *DB, n int) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); db.WritesWaiting() != n || !countedWritesInLine(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d writes wait, want %d", db.WritesWaiting(), n)
		}
	}
}

// countedWritesInLine reports whether no write is on its way into the line.
func countedWritesInLine() bool {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	for _, g := range strings.Split(string(buf), "\n\n") {
		if _, state, _ := strings.Cut(g, " ["); strings.Contains(g, "store.(*gate).enter(") && !strings.HasPrefix(state, "select") {
			return false
		}
	}
	return true
}

func TestQueuedWritesLeaveReadsTheirConnections(t *testing.T) {
	ctx := t.Context()
	db, _ := gateDB(t)
	release := holdWrite(t, db)
	const queued = maxOpenConns + 1
	done := make(chan error, queued)
	for i := range queued {
		go func() {
			name := fmt.Sprint(i)
			if i%2 == 0 {
				_, err := db.ExecContext(ctx, `INSERT INTO counters(name, value) VALUES (?, 1)`, name)
				done <- err
				return
			}
			done <- db.Tx(ctx, func(tx *sql.Tx) error { return addCounter(ctx, tx, name) })
		}()
	}
	waitWaiting(t, db, queued)
	if n := db.Stats().InUse; n != 0 {
		t.Errorf("writes use %d of the connections for reads, want none", n)
	}
	read, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for range maxOpenConns - 1 {
		conn, err := db.Conn(read)
		if err != nil {
			t.Fatalf("a connection for a read: %v", err)
		}
		defer conn.Close()
	}
	var n int
	if err := db.QueryRowContext(read, `SELECT count(*) FROM counters`).Scan(&n); err != nil {
		t.Errorf("read beside %d queued writes: %v", queued, err)
	}
	if err := db.ReadTx(read, func(tx *sql.Tx) error { return tx.QueryRow(`SELECT count(*) FROM counters`).Scan(&n) }); err != nil {
		t.Errorf("ReadTx beside %d queued writes: %v", queued, err)
	}
	release()
	for range queued {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if got := gateCounters(t, db); len(got) != queued {
		t.Errorf("stored %v, want %d writes", got, queued)
	}
}

// The pool gives a free connection to a random waiter. A write that drew lots with
// the reads for one could lose for longer than it may wait.
func TestReadsDoNotHoldUpWrites(t *testing.T) {
	db, _ := gateDB(t)
	db.gate.wait = 5 * time.Second
	for range maxOpenConns {
		conn, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		var n int
		if _, err := conn.ExecContext(t.Context(), `BEGIN DEFERRED`); err != nil {
			t.Fatal(err)
		}
		defer conn.ExecContext(context.Background(), `ROLLBACK`)
		if err := conn.QueryRowContext(t.Context(), `SELECT count(*) FROM counters`).Scan(&n); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Tx(t.Context(), func(tx *sql.Tx) error { return addCounter(t.Context(), tx, "tx") }); err != nil {
		t.Errorf("Tx while reads have every connection: %v", err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO counters(name, value) VALUES ('exec', 1)`); err != nil {
		t.Errorf("ExecContext while reads have every connection: %v", err)
	}
}

func TestWritesStartInTheOrderTheyCame(t *testing.T) {
	ctx := t.Context()
	db, _ := gateDB(t)
	release := holdWrite(t, db)
	var want []string
	done := make(chan error)
	for i := range 20 {
		name := fmt.Sprintf("w%02d", i)
		want = append(want, name)
		go func() {
			if i%2 == 0 {
				_, err := db.ExecContext(ctx, `INSERT INTO counters(name, value) VALUES (?, 1)`, name)
				done <- err
				return
			}
			done <- db.Tx(ctx, func(tx *sql.Tx) error { return addCounter(ctx, tx, name) })
		}()
		waitWaiting(t, db, i+1)
	}
	release()
	for range want {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if got := gateCounters(t, db); !reflect.DeepEqual(got, want) {
		t.Errorf("stored in the order %v, want %v", got, want)
	}
}

// holdConn takes the connection for writes, so that a begin gets nowhere while
// nobody has the lock.
func holdConn(t *testing.T, db *DB) (release func()) {
	t.Helper()
	conn, err := db.Writer.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return func() { conn.Close() }
}

// Every way a write can fail to start. Nothing is stored, and the next write
// starts at once.
func TestAWriteThatCannotStart(t *testing.T) {
	const wait = 300 * time.Millisecond
	const tooSlow = "the database is busy: the start of the write took longer than 300ms"
	busyCode := func(err error) bool { return sqliteBusy(err) }
	for name, tc := range map[string]struct {
		block  func(t *testing.T, db *DB, path string) (release func())
		busy   time.Duration // busy_timeout, when not the ordinary one
		cancel bool
		want   error
		is     func(error) bool
		text   string
	}{
		"behind this process's writes": {block: func(t *testing.T, db *DB, _ string) func() { return holdWrite(t, db) }, want: ErrBusy, text: "the database is busy: waited 300ms for the writes before it"},
		"cancelled behind them":        {block: func(t *testing.T, db *DB, _ string) func() { return holdWrite(t, db) }, cancel: true, want: context.Canceled},
		"another process has the lock": {block: func(t *testing.T, _ *DB, path string) func() { return foreignLock(t, path) }, busy: 50 * time.Millisecond, want: ErrBusy, is: busyCode, text: "the database is busy: waited for a lock that another process holds: "},
		"it has it for longer":         {block: func(t *testing.T, _ *DB, path string) func() { return foreignLock(t, path) }, want: ErrBusy, text: tooSlow},
		"the start is slow":            {block: func(t *testing.T, db *DB, _ string) func() { return holdConn(t, db) }, want: ErrBusy, text: tooSlow},
		"cancelled while it has it":    {block: func(t *testing.T, _ *DB, path string) func() { return foreignLock(t, path) }, cancel: true, want: context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			db, path := gateDB(t)
			if tc.busy > 0 {
				if _, err := db.Writer.Exec(fmt.Sprintf(`PRAGMA busy_timeout=%d`, tc.busy.Milliseconds())); err != nil {
					t.Fatal(err)
				}
			}
			release := tc.block(t, db, path)
			db.gate.wait = wait
			if tc.cancel {
				db.gate.wait = time.Hour
			}
			for name, write := range map[string]func(context.Context) error{
				"Tx": func(ctx context.Context) error {
					return db.Tx(ctx, func(tx *sql.Tx) error { t.Error("the transaction started"); return nil })
				},
				"ExecContext": func(ctx context.Context) error {
					res, err := db.ExecContext(ctx, `INSERT INTO counters(name, value) VALUES ('x', 1)`)
					if res != nil {
						t.Errorf("result %v with error %v", res, err)
					}
					return err
				},
			} {
				ctx, cancel := context.WithCancel(t.Context())
				if tc.cancel {
					time.AfterFunc(wait, cancel)
				}
				start := time.Now()
				err := write(ctx)
				cancel()
				if !errors.Is(err, tc.want) || errors.Is(err, ErrBusy) != (tc.want == ErrBusy) || tc.is != nil && !tc.is(err) {
					t.Errorf("%s: %v, want %v", name, err, tc.want)
				}
				if tc.text != "" && !strings.Contains(fmt.Sprint(err), tc.text) {
					t.Errorf("%s: %q does not say %q", name, err, tc.text)
				}
				if took := time.Since(start); took > 4*time.Second {
					t.Errorf("%s gave up after %v", name, took)
				}
			}
			if n := db.WritesWaiting(); n != 0 {
				t.Errorf("%d writes still wait", n)
			}
			release()
			db.gate.wait = maxWriteWait
			if _, err := db.ExecContext(t.Context(), `INSERT INTO counters(name, value) VALUES ('next', 1)`); err != nil {
				t.Errorf("next write: %v", err)
			}
			if got := gateCounters(t, db); !reflect.DeepEqual(got, []string{"next"}) {
				t.Errorf("stored %v, want only the next write", got)
			}
		})
	}
}

func TestAStartedWriteHasNoLimit(t *testing.T) {
	db, _ := gateDB(t)
	db.gate.wait = 200 * time.Millisecond
	if err := db.Tx(t.Context(), func(tx *sql.Tx) error {
		time.Sleep(3 * db.gate.wait)
		return addCounter(t.Context(), tx, "slow")
	}); err != nil {
		t.Fatal(err)
	}
	if got := gateCounters(t, db); len(got) != 1 {
		t.Errorf("stored %v", got)
	}
}

// A write that starts just as its time is up either runs whole or says ErrBusy
// and stores nothing.
func TestAWriteAtTheEndOfItsWait(t *testing.T) {
	db, _ := gateDB(t)
	var want []string
	busy := 0
	for i := range 400 {
		db.gate.wait = time.Duration(i) * time.Microsecond
		name := fmt.Sprintf("w%03d", i)
		err := db.Tx(t.Context(), func(tx *sql.Tx) error {
			time.Sleep(time.Millisecond) // a cancellation still to come arrives now
			return addCounter(t.Context(), tx, name)
		})
		switch {
		case err == nil:
			want = append(want, name)
		case errors.Is(err, ErrBusy) && !errors.Is(err, context.Canceled):
			busy++
		default:
			t.Fatalf("wait %v: %v", db.gate.wait, err)
		}
	}
	t.Logf("%d started, %d busy", len(want), busy)
	db.gate.wait = maxWriteWait
	if got := gateCounters(t, db); !reflect.DeepEqual(got, want) {
		t.Errorf("stored %v, want %v", got, want)
	}
}

func TestAFailedWriteGivesItsTurnBack(t *testing.T) {
	db, _ := gateDB(t)
	db.gate.wait = 5 * time.Second
	boom := errors.New("boom")
	if err := db.Tx(t.Context(), func(*sql.Tx) error { return boom }); !errors.Is(err, boom) {
		t.Errorf("Tx = %v, want boom", err)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("Tx swallowed the panic")
			}
		}()
		_ = db.Tx(t.Context(), func(*sql.Tx) error { panic("boom") })
	}()
	if res, err := db.ExecContext(t.Context(), `INSERT INTO no_such_table VALUES (1)`); err == nil || res != nil {
		t.Errorf("ExecContext = %v, %v", res, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	if err := db.Tx(ctx, func(*sql.Tx) error { cancel(); return ctx.Err() }); !errors.Is(err, context.Canceled) {
		t.Errorf("Tx = %v, want canceled", err)
	}
	if err := db.Tx(t.Context(), func(tx *sql.Tx) error { return addCounter(t.Context(), tx, "next") }); err != nil {
		t.Errorf("next write: %v", err)
	}
}

func TestCloseClosesTheWriteConnectionToo(t *testing.T) {
	db, _ := gateDB(t)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for name, pool := range map[string]*sql.DB{"reads": db.DB, "writes": db.Writer} {
		if n := pool.Stats().OpenConnections; n != 0 || pool.Ping() == nil {
			t.Errorf("%d connections for %s after Close", n, name)
		}
	}
	if err := db.SetMeta(t.Context(), "k", "v"); err == nil || errors.Is(err, ErrBusy) {
		t.Errorf("a write after Close: %v", err)
	}
}

func TestADBWithoutAGateWrites(t *testing.T) {
	gated, _ := gateDB(t)
	db := &DB{DB: gated.DB}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO counters(name, value) VALUES ('exec', 1)`); err != nil {
		t.Error(err)
	}
	if err := db.Tx(t.Context(), func(tx *sql.Tx) error { return addCounter(t.Context(), tx, "tx") }); err != nil {
		t.Error(err)
	}
	end, ok := db.TryWrite(t.Context())
	if !ok {
		t.Fatal("TryWrite refused without a gate")
	}
	end()
	if db.WritesWaiting() != 0 || db.SinceWrite() < time.Hour {
		t.Errorf("waiting %d, since %v", db.WritesWaiting(), db.SinceWrite())
	}
}

func TestTryWriteWaitsForItsTurnForAWhile(t *testing.T) {
	db, _ := gateDB(t)
	release := holdWrite(t, db)
	db.gate.tryWait = 50 * time.Millisecond
	if _, ok := db.TryWrite(t.Context()); ok {
		t.Error("took the turn beside a write")
	}
	db.gate.tryWait = 20 * time.Second
	ctx, stop := context.WithCancel(t.Context())
	time.AfterFunc(50*time.Millisecond, stop)
	start := time.Now()
	if _, ok := db.TryWrite(ctx); ok {
		t.Error("took the turn beside a write once the hub stops")
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("held up a stop for %v", took)
	}
	if n := db.WritesWaiting(); n != 0 {
		t.Errorf("%d still wait", n)
	}
	time.AfterFunc(50*time.Millisecond, release)
	end, ok := db.TryWrite(t.Context())
	if !ok {
		t.Fatal("refused although the write before it is over")
	}
	done := make(chan error, 1)
	go func() {
		_, err := db.ExecContext(context.Background(), `INSERT INTO counters(name, value) VALUES ('x', 1)`)
		done <- err
	}()
	waitWaiting(t, db, 1)
	end()
	if err := <-done; err != nil {
		t.Error(err)
	}
}

// Reclaiming pages waits for its turn, also behind a write that does not have
// SQLite's lock yet, and that wait is not part of the slice's time. Writes that
// come meanwhile wait for their turn like for any other write.
func TestMaintainTakesTurnsWithWrites(t *testing.T) {
	db, _ := gateDB(t)
	freed := func() {
		t.Helper()
		if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS big(body BLOB); INSERT INTO big VALUES (zeroblob(1000000)); DELETE FROM big`); err != nil {
			t.Fatal(err)
		}
	}
	freed()
	opts := MaintenanceOptions{ReclaimPages: 8, Target: time.Minute, AvailableBytes: func(context.Context) (int64, error) { return 1 << 40, nil }}
	end, ok := db.TryWrite(t.Context())
	if !ok {
		t.Fatal("the turn is taken")
	}
	db.gate.tryWait = 50 * time.Millisecond
	r, err := db.Maintain(t.Context(), opts)
	if err != nil || r.PausedReason != "lock_pressure" || r.ReclaimedPages != 0 {
		t.Errorf("beside a write: %+v, %v", r, err)
	}
	db.gate.tryWait = 20 * time.Second
	ctx, stop := context.WithCancel(t.Context())
	time.AfterFunc(50*time.Millisecond, stop)
	start := time.Now()
	if r, err = db.Maintain(ctx, opts); err == nil || r.ReclaimedPages != 0 {
		t.Errorf("a stop while it waits: %+v, %v", r, err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("held up a stop for %v", took)
	}
	const slice = 3 * time.Second
	opts.Target = slice
	time.AfterFunc(slice+500*time.Millisecond, end)
	if r, err = db.Maintain(t.Context(), opts); err != nil || r.PausedReason != "" || r.ReclaimedPages == 0 {
		t.Errorf("after a wait longer than the slice: %+v, %v", r, err)
	}
	if took := time.Duration(r.ElapsedNanos); took > slice {
		t.Errorf("a slice of %v, want one without the wait", took)
	}
	opts.Target = time.Minute
	freed()

	probes := 0
	written := make(chan error, 1)
	opts.AvailableBytes = func(context.Context) (int64, error) {
		if probes++; probes == 2 { // the first inside the transaction
			go func() { written <- db.SetMeta(context.Background(), "k", "v") }()
			waitWaiting(t, db, 1)
			if n := db.Stats().InUse; n != 1 {
				t.Errorf("%d connections in use, want maintenance's own", n)
			}
		}
		return 1 << 40, nil
	}
	if r, err = db.Maintain(t.Context(), opts); err != nil || r.PausedReason != "" || r.ReclaimedPages == 0 {
		t.Errorf("alone: %+v, %v", r, err)
	}
	if err := <-written; err != nil {
		t.Error(err)
	}

	// A failed slice gives the turn back too.
	freed()
	probes = 0
	opts.AvailableBytes = func(context.Context) (int64, error) {
		if probes++; probes == 2 {
			return 0, errors.New("no answer")
		}
		return 1 << 40, nil
	}
	if r, err := db.Maintain(t.Context(), opts); err == nil {
		t.Errorf("with a failing probe: %+v", r)
	}
	if end, ok := db.TryWrite(t.Context()); !ok {
		t.Error("a failed slice kept the turn")
	} else {
		end()
	}
}

// keepWriting keeps a queue of writes that never empties, until the test ends.
func keepWriting(t *testing.T, db *DB) {
	t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	var writers sync.WaitGroup
	t.Cleanup(func() { stop(); writers.Wait() })
	for range 4 {
		writers.Go(func() {
			for ctx.Err() == nil {
				if err := db.Tx(ctx, func(*sql.Tx) error { time.Sleep(5 * time.Millisecond); return nil }); err != nil && ctx.Err() == nil {
					t.Error(err)
				}
			}
		})
	}
	waitWaiting(t, db, 3)
}

// Maintenance runs once an hour. If it gave way to every write, a busy hub would
// never get to it.
func TestMaintainGetsATurnBesideSteadyWrites(t *testing.T) {
	db, _ := gateDB(t)
	if _, err := db.Exec(`CREATE TABLE big(body BLOB); INSERT INTO big VALUES (zeroblob(1000000)); DELETE FROM big`); err != nil {
		t.Fatal(err)
	}
	keepWriting(t, db)
	opts := MaintenanceOptions{ReclaimPages: 8, Target: 5 * time.Second, AvailableBytes: func(context.Context) (int64, error) { return 1 << 40, nil }}
	paused := map[string]int{}
	for range 100 { // a writer's own snapshot can hold back a checkpoint
		r, err := db.Maintain(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		if r.ReclaimedPages > 0 {
			return
		}
		paused[r.PausedReason]++
	}
	t.Errorf("no slice reclaimed a page: %v", paused)
}

// The end of a stop tells by this whether a write waits for another process.
func TestSinceWriteKnowsWhoseWriteItIs(t *testing.T) {
	db, path := gateDB(t)
	const pause = 100 * time.Millisecond
	release := holdWrite(t, db)
	time.Sleep(pause)
	if d := db.SinceWrite(); d != 0 {
		t.Errorf("%v during a write of this process", d)
	}
	release()
	if d := db.SinceWrite(); d > 10*time.Second {
		t.Errorf("%v just after it", d)
	}
	unlock := foreignLock(t, path)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- db.Tx(ctx, func(*sql.Tx) error { return nil }) }()
	for db.Writer.Stats().InUse == 0 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(pause)
	if d := db.SinceWrite(); d < pause/2 {
		t.Errorf("%v while a write waits for another process's lock", d)
	}
	cancel()
	<-done
	unlock()
}

// database/sql rolls back by itself when the context of a write ends. Until that
// is over the write has its turn: nobody else could write yet.
func TestAWriteKeepsItsTurnUntilItIsRolledBack(t *testing.T) {
	db, _ := gateDB(t)
	conn, err := db.Writer.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	rolling, let := make(chan struct{}), make(chan struct{})
	if err := conn.Raw(func(c any) error {
		c.(sqlite.HookRegisterer).RegisterRollbackHook(func() { close(rolling); <-let })
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	conn.Close()
	ctx, cancel := context.WithCancel(t.Context())
	first, next := make(chan error, 1), make(chan error, 1)
	go func() {
		first <- db.Tx(ctx, func(tx *sql.Tx) error {
			if err := addCounter(ctx, tx, "cancelled"); err != nil {
				return err
			}
			cancel()
			<-rolling // database/sql has begun to roll back
			return ctx.Err()
		})
	}()
	<-rolling
	go func() { next <- db.SetMeta(context.Background(), "k", "v") }()
	waitWaiting(t, db, 1)
	time.Sleep(50 * time.Millisecond)
	if d, n := db.SinceWrite(), db.WritesWaiting(); d != 0 || n != 1 {
		t.Errorf("during the rollback: %v since a write, %d waiting; want 0 and 1", d, n)
	}
	close(let)
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Errorf("the cancelled write: %v", err)
	}
	if err := <-next; err != nil {
		t.Errorf("the next write: %v", err)
	}
	if got := gateCounters(t, db); len(got) != 0 {
		t.Errorf("stored %v", got)
	}
}

func TestCheckNestingNamesAWriteInsideATransaction(t *testing.T) {
	db, _ := gateDB(t)
	db.CheckNesting()
	for name, write := range map[string]func() error{
		"Tx":          func() error { return db.Tx(t.Context(), func(*sql.Tx) error { return nil }) },
		"ExecContext": func() error { return db.SetMeta(t.Context(), "k", "v") },
	} {
		func() {
			defer func() {
				if msg := fmt.Sprint(recover()); !strings.Contains(msg, "inside a transaction") {
					t.Errorf("%s inside a transaction: %s", name, msg)
				}
			}()
			_ = db.Tx(t.Context(), func(*sql.Tx) error { return write() })
		}()
		if err := write(); err != nil {
			t.Errorf("%s after it: %v", name, err)
		}
	}
	// Another goroutine's write waits its turn as ever.
	release := holdWrite(t, db)
	done := make(chan error, 1)
	go func() { done <- db.SetMeta(context.Background(), "k", "w") }()
	waitWaiting(t, db, 1)
	release()
	if err := <-done; err != nil {
		t.Error(err)
	}
}
