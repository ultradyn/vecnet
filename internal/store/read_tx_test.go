package store_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/store"
)

func counterRows(t *testing.T, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) int {
	t.Helper()
	var n int
	if err := q.QueryRowContext(context.Background(), `SELECT count(*) FROM counters`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func insertCounter(ctx context.Context, db *store.DB, name string) error {
	return db.Tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO counters(name, value) VALUES (?, 1)`, name)
		return err
	})
}

// The writer keeps its lock until ReadTx has returned, so a ReadTx that needed
// the lock could only end in SQLITE_BUSY.
func TestReadTxNeedsNoWriteLock(t *testing.T) {
	ctx := context.Background()
	db := openMigratedFixture(t)
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(ctx, `INSERT INTO counters(name, value) VALUES ('uncommitted', 1)`); err != nil {
		t.Fatal(err)
	}
	if err := db.ReadTx(ctx, func(tx *sql.Tx) error {
		if n := counterRows(t, tx); n != 0 {
			t.Errorf("read %d rows of an open write transaction, want 0", n)
		}
		return nil
	}); err != nil {
		t.Fatalf("ReadTx beside an open writer: %v", err)
	}
}

func TestReadTxKeepsOneSnapshot(t *testing.T) {
	ctx := context.Background()
	db := openMigratedFixture(t)
	if err := db.ReadTx(ctx, func(tx *sql.Tx) error {
		before := counterRows(t, tx)
		if err := insertCounter(ctx, db, "meanwhile"); err != nil {
			return err
		}
		if after := counterRows(t, tx); before != 0 || after != 0 {
			t.Errorf("rows in one ReadTx = %d then %d, want 0 and 0", before, after)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n := counterRows(t, db); n != 1 {
		t.Fatalf("rows after ReadTx = %d, want the 1 committed meanwhile", n)
	}
}

// One connection for reads, and the writes go through that pool instead of the
// writer, so each one runs on the connection that ReadTx used. Maintenance and
// backfill write there too.
func TestReadTxRefusesWritesAndLeavesTheConnectionWritable(t *testing.T) {
	ctx := context.Background()
	db := openMigratedFixture(t)
	db.SetMaxOpenConns(1)
	want := 0
	stillWritable := func(name string) {
		t.Helper()
		if _, err := db.DB.ExecContext(ctx, `INSERT INTO counters(name, value) VALUES (?, 1)`, name); err != nil {
			t.Fatalf("write after %s: %v", name, err)
		}
		want++
		if n := counterRows(t, db); n != want {
			t.Fatalf("rows after %s = %d, want %d", name, n, want)
		}
	}

	for _, write := range []string{
		`INSERT INTO counters(name, value) VALUES ('inside', 1)`,
		`UPDATE meta SET value = 'x'`,
		`DELETE FROM meta`,
		`CREATE TABLE inside(x)`,
	} {
		if err := db.ReadTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, write)
			return err
		}); err == nil {
			t.Errorf("ReadTx ran %q without an error", write)
		}
	}
	stillWritable("a refused write")

	boom := errors.New("boom")
	if err := db.ReadTx(ctx, func(*sql.Tx) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("ReadTx err = %v, want boom", err)
	}
	stillWritable("an error")

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("ReadTx swallowed the panic")
			}
		}()
		_ = db.ReadTx(ctx, func(*sql.Tx) error { panic("boom") })
	}()
	stillWritable("a panic")

	canceled, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := db.ReadTx(canceled, func(tx *sql.Tx) error {
		counterRows(t, tx)
		cancel()
		return canceled.Err()
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReadTx err = %v, want context.Canceled", err)
	}
	stillWritable("a cancellation")
}

// readTxFaults opens connections on which one step of ReadTx fails.
type readTxFaults struct {
	maintenanceConnector
	opened       int
	loseBegin    bool // the transaction begins, and only the answer is lost
	failRollback bool
}

func (c *readTxFaults) Connect(ctx context.Context) (driver.Conn, error) {
	c.opened++
	conn, err := c.maintenanceConnector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return readTxFaultConn{conn.(*maintenanceConn), c}, nil
}

type readTxFaultConn struct {
	*maintenanceConn
	faults *readTxFaults
}

// The real driver has these two, and without them database/sql closes the
// connection of every canceled transaction itself.
func (c readTxFaultConn) ResetSession(ctx context.Context) error {
	return c.Conn.(driver.SessionResetter).ResetSession(ctx)
}
func (c readTxFaultConn) IsValid() bool { return c.Conn.(driver.Validator).IsValid() }

func (c readTxFaultConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.maintenanceConn.BeginTx(ctx, opts)
	if err == nil && c.faults.loseBegin {
		c.faults.loseBegin = false
		return nil, errors.New("injected begin failure")
	}
	return readTxFaultTx{tx, c.faults}, err
}

type readTxFaultTx struct {
	driver.Tx
	faults *readTxFaults
}

func (tx readTxFaultTx) Rollback() error {
	if tx.faults.failRollback {
		tx.faults.failRollback = false
		return errors.New("injected rollback failure")
	}
	return tx.Tx.Rollback()
}

func TestReadTxDiscardsAConnectionItCannotReset(t *testing.T) {
	ctx := context.Background()
	for _, step := range []string{"PRAGMA query_only=ON", "begin", "PRAGMA query_only=OFF", "rollback", "rollback after a cancellation"} {
		t.Run(step, func(t *testing.T) {
			independent, path := openUnsyncedFixture(t)
			failing := true
			fail := func(_ context.Context, query string) error {
				if failing && query == step {
					failing = false
					return errors.New("injected pragma failure")
				}
				return nil
			}
			faults := &readTxFaults{
				maintenanceConnector: maintenanceConnector{driver: independent.Driver(), dsn: "file:" + path + unsyncedParams},
				loseBegin:            step == "begin",
				failRollback:         strings.HasPrefix(step, "rollback"),
			}
			if step == "PRAGMA query_only=ON" {
				faults.after = fail // it took effect, and only the answer was lost
			} else {
				faults.before = fail
			}
			pool := sql.OpenDB(faults)
			defer pool.Close()
			pool.SetMaxOpenConns(1)
			db := &store.DB{DB: pool}

			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			if err := db.ReadTx(ctx, func(tx *sql.Tx) error {
				counterRows(t, tx)
				if step != "rollback after a cancellation" {
					return nil
				}
				cancel()
				// database/sql rolls back on its own now. Wait until it has.
				for tx.QueryRow(`SELECT 1`).Err() != sql.ErrTxDone {
					time.Sleep(time.Millisecond)
				}
				return ctx.Err()
			}); err == nil {
				t.Fatal("ReadTx hid the failure")
			}
			ctx = context.Background()
			if err := insertCounter(ctx, db, "after"); err != nil {
				t.Fatalf("write after the failure: %v", err)
			}
			if faults.opened != 2 {
				t.Fatalf("opened %d connections, want a second one in place of the first", faults.opened)
			}
		})
	}
}

// The reset has a context of its own: with the caller's, every read that ends
// early would close its connection.
func TestReadTxKeepsConnectionsOfCanceledReads(t *testing.T) {
	independent, path := openUnsyncedFixture(t)
	faults := &readTxFaults{maintenanceConnector: maintenanceConnector{driver: independent.Driver(), dsn: "file:" + path + unsyncedParams}}
	pool := sql.OpenDB(faults)
	defer pool.Close()
	pool.SetMaxOpenConns(1)
	db := &store.DB{DB: pool}
	const reads = 40
	for range reads {
		ctx, cancel := context.WithCancel(context.Background())
		if err := db.ReadTx(ctx, func(tx *sql.Tx) error { counterRows(t, tx); cancel(); return ctx.Err() }); !errors.Is(err, context.Canceled) {
			t.Fatalf("ReadTx err = %v, want context.Canceled", err)
		}
	}
	// Some are given up all the same, when database/sql rolls back first.
	if faults.opened > reads/2 {
		t.Fatalf("%d canceled reads opened %d connections", reads, faults.opened)
	}
}

// database/sql keeps 2 idle connections unless told otherwise, and closes the
// rest as they are released.
func TestOpenKeepsEveryPooledConnectionIdle(t *testing.T) {
	ctx := context.Background()
	db := openMigratedFixture(t)
	var conns []*sql.Conn
	for range db.Stats().MaxOpenConnections {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, conn)
	}
	for _, conn := range conns {
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if s := db.Stats(); s.MaxIdleClosed != 0 || s.Idle != len(conns) {
		t.Fatalf("after releasing %d connections: %d closed, %d idle; want all of them idle", len(conns), s.MaxIdleClosed, s.Idle)
	}
}
