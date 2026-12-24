package hub

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/store"
)

// expiredKeysHub is a hub on a stopped clock holding n expired send keys and
// one that is still live.
func expiredKeysHub(t *testing.T, n int) (*Hub, func() int) {
	t.Helper()
	db, err := store.OpenWithSynchronous(filepath.Join(t.TempDir(), "keys.db"), "normal")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	now := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	h, err := New(db, Config{DataDir: t.TempDir()}, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<?1)
 INSERT INTO idempotency SELECT 'peer_old','key-'||i,'synthetic-hash','{}',?2 FROM n`, n, envelope.FormatTime(now.Add(-25*time.Hour))); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO idempotency VALUES ('peer_old','live','synthetic-hash','{}',?)`, envelope.FormatTime(now)); err != nil {
		t.Fatal(err)
	}
	return h, func() int {
		t.Helper()
		var left int
		if err := db.QueryRow(`SELECT count(*)-1 FROM idempotency WHERE EXISTS(SELECT 1 FROM idempotency WHERE key='live')`).Scan(&left); err != nil {
			t.Fatal(err)
		}
		return left
	}
}

func TestSlowTickExpiresIdempotencyBacklog(t *testing.T) {
	const keys = 10 * idempotencySlice
	h, left := expiredKeysHub(t, keys)
	h.Tick(context.Background(), false)
	if n := left(); n != keys {
		t.Fatalf("a fast tick left %d expired keys, want all %d", n, keys)
	}
	// A loaded host can spend one tick's time budget on a single slice, so any
	// of a few ticks may be the one that shows the loop.
	most := 0
	for before := keys; before > 0 && most <= idempotencySlice; {
		h.Tick(context.Background(), true)
		after := left()
		if after == before {
			t.Fatalf("a slow tick removed none of %d expired keys", before)
		}
		most, before = max(most, before-after), after
	}
	if most <= idempotencySlice {
		t.Fatalf("no slow tick removed more than %d of %d expired keys", most, keys)
	}
}

func TestExpireIdempotencyBacklogBounds(t *testing.T) {
	const keys = 2*idempotencySlice + 10
	t.Run("drains and keeps live keys", func(t *testing.T) {
		h, left := expiredKeysHub(t, keys)
		if err := h.expireIdempotencyBacklog(context.Background(), time.Hour, time.Millisecond); err != nil || left() != 0 {
			t.Fatalf("left %d expired keys, err %v", left(), err)
		}
	})
	// The hub's own clock is stopped here, so only a real one can end the job.
	// One pause uses up the budget, whatever the resolution of that clock, so
	// at most two of the three slices run.
	t.Run("budget", func(t *testing.T) {
		h, left := expiredKeysHub(t, keys)
		if err := h.expireIdempotencyBacklog(context.Background(), 60*time.Millisecond, 50*time.Millisecond); err != nil || left() == 0 {
			t.Fatalf("left %d of %d expired keys after the budget, err %v", left(), keys, err)
		}
	})
	t.Run("cancelled during a pause", func(t *testing.T) {
		h, left := expiredKeysHub(t, keys)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- h.expireIdempotencyBacklog(ctx, 2*time.Hour, time.Hour) }()
		for deadline := time.Now().Add(30 * time.Second); left() == keys && time.Now().Before(deadline); {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
		select {
		case err := <-done:
			if err == nil || left() != keys-idempotencySlice {
				t.Fatalf("left %d of %d expired keys, err %v", left(), keys, err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("the pause ignored its context")
		}
	})
	t.Run("error", func(t *testing.T) {
		h, _ := expiredKeysHub(t, keys)
		h.DB.Close()
		if err := h.expireIdempotencyBacklog(context.Background(), time.Hour, time.Hour); err == nil {
			t.Fatal("a failed slice reported success")
		}
	})
}
