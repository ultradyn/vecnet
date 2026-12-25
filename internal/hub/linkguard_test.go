package hub_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/onboarding"
	"github.com/XertroV/vecnet/internal/testhub"
	"modernc.org/sqlite"
)

func refusedLinkRows(t *testing.T, env *testhub.Env) (n int) {
	t.Helper()
	if err := env.Hub.DB.QueryRow(`SELECT count(*) FROM audit WHERE action = 'dot_link_refused'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// holdWriter keeps the write lock until release is called.
func holdWriter(t *testing.T, env *testhub.Env) (release func()) {
	t.Helper()
	held, let, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- env.Hub.DB.Tx(context.Background(), func(*sql.Tx) error {
			close(held)
			<-let
			return nil
		})
	}()
	<-held
	return func() {
		close(let)
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
}

// A refused link code is audited after its answer. A hub that stops waits for
// those rows, because its store closes next.
func TestEndLinkWritesWaitsForAuditRows(t *testing.T) {
	env := testhub.Start(t)
	release := holdWriter(t, env)
	for range 3 {
		if d := env.Hub.DotLinkFailed(); d != 0 {
			t.Fatalf("locked out for %s", d)
		}
	}
	ended := make(chan struct{})
	go func() {
		env.Hub.EndLinkWrites(context.Background())
		close(ended)
	}()
	select {
	case <-ended:
		t.Error("did not wait for the rows")
	case <-time.After(100 * time.Millisecond):
	}
	release()
	select {
	case <-ended:
	case <-time.After(20 * time.Second):
		t.Fatal("still waiting although the write lock is free")
	}
	if n := refusedLinkRows(t, env); n != 3 {
		t.Fatalf("%d rows, want 3", n)
	}

	// A guess that a last request still makes is refused as before; nothing
	// starts to use the store again.
	if d := env.Hub.DotLinkFailed(); d != 0 {
		t.Fatalf("locked out for %s", d)
	}
	env.Hub.EndLinkWrites(context.Background())
	if n := refusedLinkRows(t, env); n != 3 {
		t.Fatalf("%d rows after the end, want 3", n)
	}
}

// Rows that wait for the write lock use one connection at most. With one each,
// three guesses during a long write used up the pool, and every read of the hub
// waited with them.
func TestRefusedLinkRowsLeaveConnectionsForReads(t *testing.T) {
	env := testhub.Start(t)
	defer holdWriter(t, env)()
	for range hub.DotLinkFailureBudget - 1 {
		if d := env.Hub.DotLinkFailed(); d != 0 {
			t.Fatalf("locked out for %s", d)
		}
	}
	for range 50 { // the writers start in their own time
		if n := env.Hub.DB.Stats().InUse; n > 2 {
			t.Fatalf("%d connections in use, want the held one and one writer", n)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// Rows that wait together are written together. One transaction each made a stop
// on a slow disk miss its deadline, and the hub's last reachability write with it.
func TestWaitingRefusedLinkRowsShareATransaction(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	var commits atomic.Int32
	env.Hub.DB.SetMaxIdleConns(4) // keep every connection, and so its hook
	conns := make([]*sql.Conn, 4)
	for i := range conns {
		var err error
		if conns[i], err = env.Hub.DB.Conn(ctx); err != nil {
			t.Fatal(err)
		}
		if err := conns[i].Raw(func(c any) error {
			c.(sqlite.HookRegisterer).RegisterCommitHook(func() int32 { commits.Add(1); return 0 })
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	for _, conn := range conns {
		conn.Close()
	}
	release := holdWriter(t, env)
	for range hub.DotLinkFailureBudget - 1 {
		env.Hub.DotLinkFailed()
	}
	release()
	env.Hub.EndLinkWrites(ctx)
	if n := refusedLinkRows(t, env); n != hub.DotLinkFailureBudget-1 {
		t.Fatalf("%d rows, want %d", n, hub.DotLinkFailureBudget-1)
	}
	// One is holdWriter's own. The first row to wait may have taken its turn
	// before the others came.
	if n := commits.Load(); n < 2 || n > 3 {
		t.Errorf("%d transactions, want 2 or 3", n)
	}
}

// A write that fails gives up one row, not all that wait with it.
func TestFailedRefusedLinkWriteGivesUpOneRow(t *testing.T) {
	env := testhub.Start(t)
	if _, err := env.Hub.DB.Exec(`CREATE TRIGGER reject_first BEFORE INSERT ON audit WHEN NEW.action = 'dot_link_refused'
		AND json_extract(NEW.detail, '$.failures_in_window') = 1 BEGIN SELECT RAISE(ABORT, 'test failure'); END`); err != nil {
		t.Fatal(err)
	}
	release := holdWriter(t, env)
	for range 3 {
		env.Hub.DotLinkFailed()
	}
	release()
	env.Hub.EndLinkWrites(context.Background())
	if n := refusedLinkRows(t, env); n != 2 {
		t.Fatalf("%d rows, want 2", n)
	}
}

// The hub's own workers can wait for the same write lock with all but one of
// the pool's 4 connections. Refused codes leave that one to reads, also the
// code that spends the budget and waits for its write.
func TestRefusedLinkCodesLeaveTheLastConnection(t *testing.T) {
	for _, guesses := range []int{1, hub.DotLinkFailureBudget} {
		t.Run(fmt.Sprint(guesses), func(t *testing.T) {
			env := testhub.Start(t)
			ctx := context.Background()
			conns := make([]*sql.Conn, 4)
			for i := range 2 {
				var err error
				if conns[i], err = env.Hub.DB.Conn(ctx); err != nil {
					t.Fatal(err)
				}
				defer conns[i].Close()
			}
			release := sync.OnceFunc(holdWriter(t, env))
			answered := make(chan struct{})
			defer func() { release(); <-answered }()
			go func() {
				defer close(answered)
				for range guesses {
					env.Hub.DotLinkFailed()
				}
			}()
			for start := time.Now(); time.Since(start) < 500*time.Millisecond; time.Sleep(time.Millisecond) {
				read, cancel := context.WithTimeout(ctx, 2*time.Second)
				var one int
				err := env.Hub.DB.QueryRowContext(read, `SELECT 1`).Scan(&one)
				cancel()
				if err != nil {
					t.Fatalf("a read got no connection: %v", err)
				}
			}
			release()
			<-answered
			env.Hub.EndLinkWrites(ctx)
			if n := refusedLinkRows(t, env); n != guesses {
				t.Fatalf("%d rows, want %d", n, guesses)
			}

			// Whoever gets the connection next waits for the lock as before.
			for i := range conns {
				if conns[i] == nil {
					var err error
					if conns[i], err = env.Hub.DB.Conn(ctx); err != nil {
						t.Fatal(err)
					}
					defer conns[i].Close()
				}
				var ms int
				if err := conns[i].QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&ms); err != nil {
					t.Fatal(err)
				}
				if ms != 5000 {
					t.Errorf("a connection was left with a busy timeout of %d ms", ms)
				}
			}
		})
	}
}

// A held write lock cannot keep a stopping hub: a row waits for it for 5 s.
func TestEndLinkWritesEndsAtItsDeadline(t *testing.T) {
	env := testhub.Start(t)
	defer holdWriter(t, env)()
	env.Hub.DotLinkFailed()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	env.Hub.EndLinkWrites(ctx)
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("returned after %s", d)
	}
}

// A row that waited for the write lock still says when the code was refused.
func TestRefusedLinkRowsCarryTheTimeOfTheRefusal(t *testing.T) {
	env := testhub.Start(t)
	at := envelope.FormatTime(env.Now.Now())
	release := holdWriter(t, env)
	for range hub.DotLinkFailureBudget - 1 {
		env.Hub.DotLinkFailed()
	}
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		env.Hub.DotLinkFailed()
	}()
	for env.Hub.DotLinkLocked() == 0 {
		time.Sleep(time.Millisecond)
	}
	env.Now.Advance(time.Minute)
	release()
	<-answered
	env.Hub.EndLinkWrites(context.Background())
	for action, want := range map[string]int{"dot_link_refused": hub.DotLinkFailureBudget, "dot_link_lockout": 1} {
		var n int
		if err := env.Hub.DB.QueryRow(`SELECT count(*) FROM audit WHERE action = ? AND at = ?`, action, at).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != want {
			t.Errorf("%d %s rows with the time of the refusal, want %d", n, action, want)
		}
	}
}

// newLinkCode is a fresh link code for a new dot peer.
func newLinkCode(t *testing.T, env *testhub.Env, name string) string {
	t.Helper()
	peer, _, err := env.Hub.AddPeer(context.Background(), "dot", name, "")
	if err != nil {
		t.Fatal(err)
	}
	code, err := env.Hub.DotLink(context.Background(), peer)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

// wantLinkCode checks that both the read and the spend take code, or that both
// refuse it.
func wantLinkCode(t *testing.T, env *testhub.Env, what, code string, works bool) {
	t.Helper()
	if live, err := env.Hub.DotLinkLive(context.Background(), code); err != nil || live != works {
		t.Errorf("%s: DotLinkLive = %v, %v, want %v", what, live, err, works)
	}
	_, err := env.Hub.ConsumeDotLink(context.Background(), code)
	if works && err != nil || !works && !errors.Is(err, hub.ErrDotLink) {
		t.Errorf("%s: ConsumeDotLink = %v, want it to work: %v", what, err, works)
	}
}

func spendLinkBudget(t *testing.T, env *testhub.Env) {
	t.Helper()
	for i := range hub.DotLinkFailureBudget {
		if locked := env.Hub.DotLinkFailed() > 0; locked != (i == hub.DotLinkFailureBudget-1) {
			t.Fatalf("refusal %d: locked out = %v", i+1, locked)
		}
	}
}

// A lockout whose burn cannot be written still cancels the codes, and the next
// code, which ends the lockout, does not bring them back. Neither does another
// such lockout after the clock was set back.
func TestLinkLockoutCancelsCodesItCannotBurn(t *testing.T) {
	env := testhub.Start(t)
	old, other := newLinkCode(t, env, "old"), newLinkCode(t, env, "other")
	op := operatorCaller(t, env)
	mustOnboard(t, env, op, onboardReq("dot", "cancelled", map[string]any{"name": "Cancelled"}))
	wantState := func(what, id, want string) {
		t.Helper()
		if got, err := env.Hub.OnboardingStatus(context.Background(), op, id); err != nil || got.AuthState != want {
			t.Errorf("%s: auth_state = %q, %v, want %q", what, got.AuthState, err, want)
		}
	}
	wantState("before the lockout", "cancelled", onboarding.AuthPending)
	if _, err := env.Hub.DB.Exec(`CREATE TRIGGER reject_lockout BEFORE INSERT ON audit WHEN NEW.action = 'dot_link_lockout' BEGIN SELECT RAISE(ABORT, 'test failure'); END`); err != nil {
		t.Fatal(err)
	}
	spendLinkBudget(t, env)
	env.Now.Advance(time.Millisecond)
	fresh := newLinkCode(t, env, "fresh")
	wantLinkCode(t, env, "old code after a fresh one", old, false)
	wantLinkCode(t, env, "fresh code", fresh, true)
	mustOnboard(t, env, op, onboardReq("dot", "fresh", map[string]any{"name": "Fresh peer"}))
	wantState("a cancelled code", "cancelled", onboarding.AuthUnlinked)
	wantState("a code issued after the lockout", "fresh", onboarding.AuthPending)

	env.Now.Advance(-time.Minute)
	spendLinkBudget(t, env)
	wantLinkCode(t, env, "old code after a lockout with an earlier clock", other, false)
}

// A burn that is written leaves nothing in memory: a code issued in the same
// step of the clock works.
func TestLinkLockoutSparesTheNextCode(t *testing.T) {
	env := testhub.Start(t)
	old := newLinkCode(t, env, "old")
	spendLinkBudget(t, env)
	fresh := newLinkCode(t, env, "fresh")
	wantLinkCode(t, env, "old code", old, false)
	wantLinkCode(t, env, "fresh code", fresh, true)
}
