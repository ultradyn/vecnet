package hub_test

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/testhub"
)

// storedReach is peer's row as written, before any read-time decay.
func storedReach(t *testing.T, env *testhub.Env, peer string) (value, via, lastSeen string) {
	t.Helper()
	if err := env.Hub.DB.QueryRow(`SELECT reachability, COALESCE(reach_via, ''), COALESCE(last_seen, '') FROM peers WHERE peer_id = ?`, peer).
		Scan(&value, &via, &lastSeen); err != nil {
		t.Fatal(err)
	}
	return value, via, lastSeen
}

func wantStored(t *testing.T, env *testhub.Env, peer, value, via string, seen time.Time, when string) {
	t.Helper()
	gotValue, gotVia, gotSeen := storedReach(t, env, peer)
	if want := envelope.FormatTime(seen); gotValue != value || gotVia != via || gotSeen != want {
		t.Fatalf("%s: stored %s/%s at %s, want %s/%s at %s", when, gotValue, gotVia, gotSeen, value, via, want)
	}
}

// PROTOCOL §8: a repeat of the stored observation under 10 s after it was
// written costs no commit, so a poll does not wait on the disk.
func TestRepeatCallIsNotWrittenWithinTenSeconds(t *testing.T) {
	env := testhub.Start(t)
	p, sec := env.NewPeer("session", "poller")
	call := func() { env.Do(sec, "GET", "/v1/peers/me", nil) }

	call()
	first := env.Now.Now()
	wantStored(t, env, p, "reachable", "call", first, "first call")
	if n := env.Commits(t, func() {
		for range 9 {
			env.Now.Advance(time.Second)
			call()
		}
		env.Now.Advance(999 * time.Millisecond)
		call()
	}); n != 0 {
		t.Errorf("ten repeat calls within 10 s made %d commits, want 0", n)
	}
	wantStored(t, env, p, "reachable", "call", first, "9.999 s after the first call")

	env.Now.Advance(time.Millisecond)
	if n := env.Commits(t, call); n != 1 {
		t.Errorf("a call 10 s after the last write made %d commits, want 1", n)
	}
	wantStored(t, env, p, "reachable", "call", env.Now.Now(), "10 s after the first call")

	env.Now.Advance(-time.Hour)
	call()
	wantStored(t, env, p, "reachable", "call", env.Now.Now(), "after the clock went back")
}

// A different value, or the same value from another kind of observation, is
// written at once however recent the last write is.
func TestChangedObservationIsWrittenAtOnce(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	p, _ := env.NewPeer("session", "changer")
	start := env.Now.Now()
	step := func(value, via string, seen time.Time, when string, observe func()) {
		t.Helper()
		env.Now.Advance(time.Millisecond)
		observe()
		wantStored(t, env, p, value, via, seen, when)
	}
	at := func(ms int) time.Time { return start.Add(time.Duration(ms) * time.Millisecond) }
	step("reachable", "call", at(1), "call", func() { env.Hub.TouchReachability(ctx, p, "reachable") })
	step("unreachable", "push", at(1), "failed push", func() { env.Hub.ObservePush(ctx, p, false) })
	step("reachable", "push", at(3), "accepted push", func() { env.Hub.ObservePush(ctx, p, true) })
	step("reachable", "call", at(4), "call after a push", func() { env.Hub.TouchReachability(ctx, p, "reachable") })
	step("connected", "call", at(5), "stream opened", func() { env.Hub.StreamOpened(ctx, p) })
	step("connected", "call", at(5), "call during the stream", func() { env.Hub.TouchReachability(ctx, p, "reachable") })
	step("reachable", "call", at(7), "stream closed", func() { env.Hub.StreamClosed(ctx, p) })
}

// A write that failed is not a stored observation: the next call writes.
func TestFailedReachabilityWriteIsRetried(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	p, _ := env.NewPeer("session", "unlucky")
	env.Hub.TouchReachability(ctx, p, "reachable")
	stored := env.Now.Now()

	archiveExec(t, env, `CREATE TRIGGER refuse_peers BEFORE UPDATE ON peers BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	env.Now.Advance(10 * time.Second)
	env.Hub.TouchReachability(ctx, p, "reachable")
	wantStored(t, env, p, "reachable", "call", stored, "refused write")

	archiveExec(t, env, `DROP TRIGGER refuse_peers`)
	env.Hub.TouchReachability(ctx, p, "reachable")
	wantStored(t, env, p, "reachable", "call", env.Now.Now(), "the call after a refused write")
}

// An error does not prove the row unchanged, so a failed write also forgets the
// stored observation: the next one is written however recent the last success is.
func TestFailedWriteForgetsTheStoredObservation(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	p, _ := env.NewPeer("session", "unlucky")
	env.Hub.TouchReachability(ctx, p, "reachable")
	env.Now.Advance(time.Second)
	refuseReachWrites(t, env, func() { env.Hub.StreamOpened(ctx, p) })
	env.Now.Advance(time.Second)
	env.Hub.StreamClosed(ctx, p)
	wantStored(t, env, p, "reachable", "call", env.Now.Now(), "2 s after the last successful write")
}

// refuseReachWrites runs f while the database refuses every write to a peer.
func refuseReachWrites(t *testing.T, env *testhub.Env, f func()) {
	t.Helper()
	archiveExec(t, env, `CREATE TRIGGER refuse_peers BEFORE UPDATE ON peers BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	f()
	archiveExec(t, env, `DROP TRIGGER refuse_peers`)
}

// Nothing observes a peer again after its last stream closed. When that write
// fails, for all peers of a principal at once, the idle sweep must spare them
// and the next write, whoever makes it, must store them.
func TestFailedCloseIsKeptForTheNextWrite(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	var peers []string
	for _, name := range []string{"a", "b", "c"} {
		p, _ := env.NewPeer("session", name)
		peers = append(peers, p)
	}
	env.Hub.StreamOpened(ctx, peers...)
	opened := env.Now.Now()
	env.Now.Advance(72 * time.Hour)
	closed := env.Now.Now()
	refuseReachWrites(t, env, func() { env.Hub.StreamClosed(ctx, peers...) })
	for _, p := range peers {
		wantStored(t, env, p, "connected", "call", opened, "after the refused close")
	}
	if n, err := env.Hub.ArchiveIdlePeers(ctx, env.Now.Now()); err != nil || n != 0 {
		t.Fatalf("sweep after the refused close archived %d (%v), want 0", n, err)
	}

	env.Now.Advance(time.Minute)
	other, _ := env.NewPeer("session", "other")
	if n := env.Commits(t, func() { env.Hub.TouchReachability(ctx, other, "reachable") }); n != 1 {
		t.Errorf("the next write made %d commits, want 1", n)
	}
	for _, p := range peers {
		wantStored(t, env, p, "reachable", "call", closed, "after another peer's call")
	}
}

// A kept observation is old when it is written at last. It must not replace the
// last_seen that a principal acting as that peer has stored meanwhile, whether it
// is written as it is or a failed push has taken over its last_seen.
func TestKeptObservationLeavesNewerLastSeen(t *testing.T) {
	for _, push := range []bool{false, true} {
		env := testhub.Start(t)
		ctx := context.Background()
		prn, secret := env.NewPrincipal("host")
		p, _, err := env.Hub.AddPeer(ctx, "session", "owned", prn)
		if err != nil {
			t.Fatal(err)
		}
		other, _ := env.NewPeer("session", "other")
		env.Hub.StreamOpened(ctx, p)
		env.Now.Advance(time.Minute)
		refuseReachWrites(t, env, func() { env.Hub.StreamClosed(ctx, p) })

		env.Now.Advance(time.Hour)
		acted := env.Now.Now()
		// Unlike a send, this stores last_seen without observing reachability.
		if resp, raw := env.Do(secret, "POST", "/v1/groups?as="+p, map[string]any{"members": []string{other}}); resp.StatusCode != 201 {
			t.Fatalf("create a group as the peer = %d %s", resp.StatusCode, raw)
		}
		wantStored(t, env, p, "connected", "call", acted, "after creating a group")
		env.Now.Advance(time.Minute)
		if push {
			env.Hub.ObservePush(ctx, p, false)
			wantStored(t, env, p, "unreachable", "push", acted, "after a failed push")
			continue
		}
		env.Hub.TouchReachability(ctx, other, "reachable")
		wantStored(t, env, p, "reachable", "call", acted, "after another peer's call")
	}
}

// Callers that wait for the same write return after its one failure. Each
// trying again would make them wait out a held write lock one after another.
func TestWaitingCallersShareOneFailure(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	var peers []string
	for _, name := range []string{"a", "b", "c", "d"} {
		p, _ := env.NewPeer("session", name)
		peers = append(peers, p)
	}
	var logs t1HubLog
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	refuseReachWrites(t, env, func() {
		release := env.Hub.HoldReachWrites()
		var wg sync.WaitGroup
		for _, p := range peers {
			wg.Go(func() { env.Hub.TouchReachability(ctx, p, "reachable") })
			waitReach(t, env, p, "reachable")
		}
		release()
		wg.Wait()
	})
	if n := strings.Count(logs.String(), "hub: write reachability"); n != 1 {
		t.Errorf("four callers waiting together made %d failed writes, want 1:\n%s", n, logs.String())
	}
}

// The end of a request must not cancel its write, which carries the
// observations of other peers too.
func TestCancelledRequestStillWritesReachability(t *testing.T) {
	env := testhub.Start(t)
	p, _ := env.NewPeer("session", "hung-up")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	env.Hub.TouchReachability(ctx, p, "reachable")
	wantStored(t, env, p, "reachable", "call", env.Now.Now(), "after a cancelled request")
}

// A stream that closes before its opening is written replaces the opening, even
// when the row still holds a fresh "reachable". Skipping the close as a repeat of
// that row would leave the opening to be written, and no stream to end it.
func TestCloseReplacesAnUnwrittenOpening(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	p, _ := env.NewPeer("session", "blink")
	env.Hub.TouchReachability(ctx, p, "reachable")
	stored := env.Now.Now()
	release := env.Hub.HoldReachWrites()
	var wg sync.WaitGroup
	wg.Go(func() { env.Hub.StreamOpened(ctx, p) })
	waitReach(t, env, p, "connected")
	env.Now.Advance(time.Second)
	wg.Go(func() { env.Hub.StreamClosed(ctx, p) })
	waitReach(t, env, p, "reachable")
	release()
	wg.Wait()
	wantStored(t, env, p, "reachable", "call", stored, "after the stream closed")
}

// A stream may close while the write of its opening waits for the database. The
// end of that write, good or bad, must not lose the close.
func TestCloseDuringTheOpeningWrite(t *testing.T) {
	for name, refused := range map[string]bool{"written": false, "refused": true} {
		t.Run(name, func(t *testing.T) {
			env := testhub.Start(t)
			ctx := context.Background()
			peer, _ := env.NewPeer("session", "blink")
			other, _ := env.NewPeer("session", "other")
			tx, err := env.Hub.DB.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			var wg sync.WaitGroup
			wg.Go(func() { env.Hub.StreamOpened(ctx, peer) })
			waitReach(t, env, peer, "connected")
			time.Sleep(300 * time.Millisecond) // the opening has left the queue and waits for the write lock
			env.Now.Advance(time.Second)
			wg.Go(func() { env.Hub.StreamClosed(ctx, peer) })
			waitReach(t, env, peer, "reachable")
			if refused {
				if _, err := tx.Exec(`CREATE TRIGGER refuse_peers BEFORE UPDATE ON peers BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			wg.Wait()
			if refused {
				archiveExec(t, env, `DROP TRIGGER refuse_peers`)
				env.Hub.TouchReachability(ctx, other, "reachable")
			}
			if v, _, _ := storedReach(t, env, peer); v != "reachable" {
				t.Fatalf("the row says %s with no stream open", v)
			}
		})
	}
}

// While one peer's write waits for the database, a peer with nothing to write
// is not held up.
func TestFreshCallDoesNotWaitForAnotherPeersWrite(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	fresh, _ := env.NewPeer("session", "fresh")
	due, _ := env.NewPeer("session", "due")
	env.Hub.TouchReachability(ctx, fresh, "reachable")

	tx, err := env.Hub.DB.BeginTx(ctx, nil) // the DSN makes this take the write lock
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	wrote := make(chan struct{})
	go func() { defer close(wrote); env.Hub.TouchReachability(ctx, due, "reachable") }()
	waitReach(t, env, due, "reachable")

	done := make(chan struct{})
	go func() { defer close(done); env.Hub.TouchReachability(ctx, fresh, "reachable") }()
	select {
	case <-done:
	case <-wrote:
		t.Fatal("the due write finished while the write lock was held")
	case <-time.After(2 * time.Second):
		t.Fatal("a fresh call waited for another peer's write")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	<-wrote
	wantStored(t, env, due, "reachable", "call", env.Now.Now(), "after the lock was released")
}

// Observations that wait for the database share one commit, so a slow disk or
// a held write lock is not paid once per peer.
func TestWaitingObservationsShareOneCommit(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	var peers []string
	for _, name := range []string{"a", "b", "c", "d", "e"} {
		p, _ := env.NewPeer("session", name)
		peers = append(peers, p)
	}
	n := env.Commits(t, func() {
		release := env.Hub.HoldReachWrites()
		var wg sync.WaitGroup
		for _, p := range peers {
			wg.Go(func() { env.Hub.TouchReachability(ctx, p, "reachable") })
			waitReach(t, env, p, "reachable")
		}
		release()
		wg.Wait()
	})
	if n != 1 {
		t.Errorf("five waiting observations made %d commits, want 1", n)
	}
	for _, p := range peers {
		wantStored(t, env, p, "reachable", "call", env.Now.Now(), "after the shared write")
	}
}

// Observations of one peer that wait together leave the newest one stored,
// whichever caller gets to write first.
func TestNewestWaitingObservationWins(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	p, _ := env.NewPeer("session", "reconnector")
	env.Hub.StreamOpened(ctx, p)
	release := env.Hub.HoldReachWrites()
	var wg sync.WaitGroup
	env.Now.Advance(time.Second)
	wg.Go(func() { env.Hub.StreamClosed(ctx, p) })
	waitReach(t, env, p, "reachable")
	env.Now.Advance(time.Second)
	wg.Go(func() { env.Hub.ObservePush(ctx, p, false) })
	waitReach(t, env, p, "unreachable")
	release()
	wg.Wait()
	// The failed push sets no last_seen, but must not lose the closing stream's.
	wantStored(t, env, p, "unreachable", "push", env.Now.Now().Add(-time.Second), "after both writes")
}

// The idle sweep must not archive a peer whose stream has closed but whose
// closing last_seen is not stored yet.
func TestIdleSweepSparesPeerWithUnwrittenClose(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	p, _ := env.NewPeer("session", "long-stream")
	env.Hub.StreamOpened(ctx, p)
	env.Now.Advance(72 * time.Hour)

	release := env.Hub.HoldReachWrites()
	closed := make(chan struct{})
	go func() { defer close(closed); env.Hub.StreamClosed(ctx, p) }()
	waitReach(t, env, p, "reachable")
	n, err := env.Hub.ArchiveIdlePeers(ctx, env.Now.Now())
	release()
	<-closed
	if err != nil || n != 0 {
		t.Fatalf("sweep during the closing write archived %d (%v), want 0", n, err)
	}
	wantStored(t, env, p, "reachable", "call", env.Now.Now(), "after the stream closed")
}

// A call the hub did not write still protects the peer: the sweep sees a
// last_seen at most ReachabilityWriteInterval old.
func TestIdleSweepAfterUnwrittenCall(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	p, _ := env.NewPeer("session", "caller")
	env.Hub.TouchReachability(ctx, p, "reachable")
	env.Now.Advance(hub.ReachabilityWriteInterval - time.Millisecond)
	env.Hub.TouchReachability(ctx, p, "reachable") // not written
	last := env.Now.Now()
	after := 48 * time.Hour // the agents.auto_archive_after default
	for _, tc := range []struct {
		idle time.Duration
		want int
	}{{after - hub.ReachabilityWriteInterval, 0}, {after + time.Millisecond, 1}} {
		if n, err := env.Hub.ArchiveIdlePeers(ctx, last.Add(tc.idle)); err != nil || n != tc.want {
			t.Fatalf("sweep %v after the last call archived %d (%v), want %d", tc.idle, n, err, tc.want)
		}
	}
}

// Streams, calls and pushes racing over the same peers leave each row at the
// state the last of them left, with nothing queued.
func TestConcurrentObservationsSettle(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	a, _ := env.NewPeer("session", "a")
	b, _ := env.NewPeer("session", "b")
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for i := range 25 {
				p := []string{a, b}[i%2]
				env.Hub.StreamOpened(ctx, p)
				env.Hub.TouchReachability(ctx, p, "reachable")
				env.Hub.ObservePush(ctx, p, i%3 == 0)
				env.Now.Advance(time.Second)
				env.Hub.StreamClosed(ctx, p)
			}
		})
	}
	wg.Wait()
	for _, p := range []string{a, b} {
		env.Hub.TouchReachability(ctx, p, "reachable")
		if env.Hub.ReachQueued(p) != "" {
			t.Errorf("%s still has an unwritten observation", p)
		}
		if value, via, _ := storedReach(t, env, p); value != "reachable" || via != "call" {
			t.Errorf("%s stored %s/%s, want reachable/call", p, value, via)
		}
	}
	env.Hub.StreamOpened(ctx, a)
	wantStored(t, env, a, "connected", "call", env.Now.Now(), "a stream after the race")
}

// waitReach waits until the observation of peer waiting to be written is value.
func waitReach(t *testing.T, env *testhub.Env, peer, value string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for env.Hub.ReachQueued(peer) != value {
		if time.Now().After(deadline) {
			t.Fatalf("queued observation of %s = %q, want %q", peer, env.Hub.ReachQueued(peer), value)
		}
		time.Sleep(time.Millisecond)
	}
}

// Closing one of two streams that share a peer leaves that peer connected.
func TestStreamClosedKeepsPeersWithAnotherStream(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	a, _ := env.NewPeer("session", "a")
	b, _ := env.NewPeer("session", "b")
	env.Hub.StreamOpened(ctx, a, b)
	env.Hub.StreamOpened(ctx, b)
	env.Now.Advance(time.Minute)
	env.Hub.StreamClosed(ctx, a, b)
	wantStored(t, env, a, "reachable", "call", env.Now.Now(), "a after its only stream closed")
	wantStored(t, env, b, "connected", "call", env.Now.Now(), "b with a stream left")
	if n := env.Commits(t, func() {
		env.Hub.StreamOpened(ctx)
		env.Hub.StreamClosed(ctx)
	}); n != 0 {
		t.Errorf("a stream without owners made %d commits, want 0", n)
	}
}

// While the hub drains, streams end without a commit each. Their peers stay
// safe from the idle sweep until EndStreams stores when they were last seen.
func TestDrainingStreamsAreWrittenOnce(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	a, _ := env.NewPeer("session", "a")
	b, _ := env.NewPeer("session", "b")
	still, _ := env.NewPeer("session", "still-open")
	pushed, _ := env.NewPeer("session", "pushed")
	for _, p := range []string{a, b, still} {
		env.Hub.StreamOpened(ctx, p)
	}
	env.Hub.ObservePush(ctx, pushed, false)
	env.Now.Advance(72 * time.Hour)
	env.Hub.TouchReachability(ctx, pushed, "reachable")
	env.Hub.ObservePush(ctx, pushed, false)
	seen := env.Now.Now()

	env.Hub.DrainStreams()
	if n := env.Commits(t, func() {
		env.Hub.StreamClosed(ctx, a)
		env.Hub.StreamClosed(ctx, b)
	}); n != 0 {
		t.Errorf("two streams closing during a drain made %d commits, want 0", n)
	}
	if n, err := env.Hub.ArchiveIdlePeers(ctx, env.Now.Now()); err != nil || n != 0 {
		t.Fatalf("sweep during a drain archived %d (%v), want 0", n, err)
	}
	env.Now.Advance(time.Second)
	if n := env.Commits(t, func() {
		if err := env.Hub.EndStreams(ctx); err != nil {
			t.Fatal(err)
		}
	}); n != 1 {
		t.Errorf("EndStreams made %d commits, want 1", n)
	}
	wantStored(t, env, a, "reachable", "call", seen, "a, closed during the drain")
	wantStored(t, env, b, "reachable", "call", seen, "b, closed during the drain")
	wantStored(t, env, still, "reachable", "call", env.Now.Now(), "a stream open to the end")
	wantStored(t, env, pushed, "unreachable", "push", seen, "a peer without a stream")
}

// A stream whose opening could not be written still leaves its closing time at
// shutdown, although its row never said "connected".
func TestEndStreamsStoresFailedObservations(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	p, _ := env.NewPeer("session", "unlucky")
	refuseReachWrites(t, env, func() { env.Hub.StreamOpened(ctx, p) })
	env.Now.Advance(time.Hour)
	env.Hub.DrainStreams()
	env.Hub.StreamClosed(ctx, p)
	if err := env.Hub.EndStreams(ctx); err != nil {
		t.Fatal(err)
	}
	wantStored(t, env, p, "reachable", "call", env.Now.Now(), "after EndStreams")
}
