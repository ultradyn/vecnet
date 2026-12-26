package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"runtime"
	"strings"
	"sync"
	"time"
)

// maxWriteWait bounds how long a write waits to start: for its turn, and then
// for a lock that another process holds.
const maxWriteWait = 10 * time.Second

// maintenanceWait bounds how long a slice of maintenance waits for its turn. It
// runs again at a later tick anyway.
const maintenanceWait = time.Second

// ErrBusy is a write that took too long to start: behind this process's other
// writes, for a lock that another process holds, or on a slow machine. Its
// transaction did not start, so it stored nothing.
var ErrBusy = errors.New("the database is busy")

// gate gives this process's writes their turns, first come, first served, and
// with the turn the one connection for writes. SQLite's own wait takes a
// connection for each write, and serves whoever polls at the right moment. A nil
// gate lets everyone through.
type gate struct {
	turn    chan struct{} // full while a write has the turn; blocked senders are served in order
	wait    time.Duration
	tryWait time.Duration // the wait of TryWrite

	mu      sync.Mutex // guards the rest
	waiting int
	locked  bool      // the write that has the turn has the write lock too
	idle    time.Time // when this process last gave the write lock back

	nesting bool   // see CheckNesting
	holder  string // with nesting, the goroutine that has the turn
}

func newGate() *gate {
	return &gate{turn: make(chan struct{}, 1), wait: maxWriteWait, tryWait: maintenanceWait}
}

// enter waits for the turn until ctx ends. leave gives it back.
func (g *gate) enter(ctx context.Context) error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	if g.nesting && g.holder == goroutine() {
		g.mu.Unlock()
		panic("store: a write inside a transaction would wait for itself; use the transaction")
	}
	g.waiting++
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		g.waiting--
		g.mu.Unlock()
	}()
	select {
	case g.turn <- struct{}{}:
		g.entered()
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *gate) entered() {
	if g.nesting {
		g.mu.Lock()
		g.holder = goroutine()
		g.mu.Unlock()
	}
}

func (g *gate) gotLock() {
	if g != nil {
		g.mu.Lock()
		g.locked = true
		g.mu.Unlock()
	}
}

func (g *gate) leave() {
	if g == nil {
		return
	}
	g.mu.Lock()
	if g.locked {
		g.locked, g.idle = false, time.Now()
	}
	g.holder = ""
	g.mu.Unlock()
	<-g.turn
}

// goroutine names the calling goroutine, such as "goroutine 18".
func goroutine() string {
	var b [40]byte
	name, _, _ := strings.Cut(string(b[:runtime.Stack(b[:], false)]), " [")
	return name
}

// begin starts a write transaction. The caller calls end once tx is over.
func (db *DB) begin(ctx context.Context) (tx *sql.Tx, end func(), err error) {
	wait := maxWriteWait
	if db.gate != nil {
		wait = db.gate.wait
	}
	// Not a deadline: tx ends with this context, however long it may take by then.
	starting, cancel := context.WithCancelCause(ctx)
	limit := time.AfterFunc(wait, func() { cancel(ErrBusy) })
	defer limit.Stop()
	if err := db.gate.enter(starting); err != nil {
		if context.Cause(starting) == ErrBusy {
			err = fmt.Errorf("%w: waited %v for the writes before it", ErrBusy, wait)
		}
		cancel(nil)
		return nil, nil, err
	}
	end = func() { cancel(nil); db.gate.leave() }
	pool := db.Writer
	if pool == nil {
		pool = db.DB
	}
	tx, err = pool.BeginTx(starting, nil)
	if !limit.Stop() {
		cancel(ErrBusy) // the timer's own call may still be on its way
	}
	switch {
	case sqliteBusy(err):
		err = fmt.Errorf("%w: waited for a lock that another process holds: %w", ErrBusy, err)
	case context.Cause(starting) == ErrBusy:
		if err == nil { // too late by a moment
			db.rollback(tx)
		}
		// A slow machine does this. So does a foreign lock that outlasts wait: the
		// driver then drops SQLite's code, and the text cannot name the lock.
		err = fmt.Errorf("%w: the start of the write took longer than %v", ErrBusy, wait)
	}
	if err != nil {
		end()
		return nil, nil, err
	}
	db.gate.gotLock()
	return tx, end, nil
}

// rollback returns once tx is over and its connection is free, so that whoever has
// the next turn finds both the lock and the connection. When its context ends,
// database/sql rolls tx back by itself and does not say when that is done.
func (db *DB) rollback(tx *sql.Tx) {
	if err := tx.Rollback(); !errors.Is(err, sql.ErrTxDone) || db.Writer == nil {
		return
	}
	if conn, err := db.Writer.Conn(context.Background()); err == nil {
		conn.Close()
	}
}

func sqliteBusy(err error) bool {
	var code interface{ Code() int }
	return errors.As(err, &code) && code.Code()&255 == 5 // SQLITE_BUSY
}

// ExecContext runs one write in a transaction of its own, in turn with the
// others (Tx). The embedded sql.DB's other methods do not wait for a turn: use
// them to read, and for a statement that cannot run in a transaction.
func (db *DB) ExecContext(ctx context.Context, query string, args ...any) (res sql.Result, err error) {
	err = db.Tx(ctx, func(tx *sql.Tx) (err error) {
		res, err = tx.ExecContext(ctx, query, args...)
		return err
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// TryWrite waits for the turn like a write, but not for long, for maintenance: a
// short slice of it delays the writes behind it by no more than itself, and if it
// gave way to all of them, a busy hub would never get to it. The caller begins its
// own transaction, without waiting for the lock, and calls end once that is over.
func (db *DB) TryWrite(ctx context.Context) (end func(), ok bool) {
	if db.gate == nil {
		return func() {}, true
	}
	ctx, cancel := context.WithTimeout(ctx, db.gate.tryWait)
	defer cancel()
	if db.gate.enter(ctx) != nil {
		return nil, false
	}
	db.gate.gotLock()
	return db.gate.leave, true
}

// WritesWaiting is how many writes wait for their turn. Tests order writes by it.
func (db *DB) WritesWaiting() int {
	if db.gate == nil {
		return 0
	}
	db.gate.mu.Lock()
	defer db.gate.mu.Unlock()
	return db.gate.waiting
}

// SinceWrite is how long this process has been without the write lock, 0 while
// it has it. While it grows, a write that waits does so for another process.
func (db *DB) SinceWrite() time.Duration {
	if db.gate == nil {
		return math.MaxInt64
	}
	db.gate.mu.Lock()
	defer db.gate.mu.Unlock()
	if db.gate.locked {
		return 0
	}
	return time.Since(db.gate.idle)
}

// CheckNesting makes a write from inside a Tx callback panic at once, instead of
// waiting for itself until ErrBusy. It costs a stack trace for every write, so
// only tests ask for it.
func (db *DB) CheckNesting() { db.gate.nesting = true }
