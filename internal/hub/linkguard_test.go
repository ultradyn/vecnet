package hub_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/testhub"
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

// Rows that wait for the write lock share one connection. With one each, three
// guesses during a long write used up the pool, and every read of the hub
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

// A held write lock cannot keep a stopping hub: the busy timeout is 5 s.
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
