package events_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/events"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/testhub"
)

// hangingCallback accepts every POST and answers none until release is called,
// at the latest when the test ends.
func hangingCallback(t *testing.T) (cb *testhub.Callback, release func()) {
	t.Helper()
	cb = testhub.NewCallback(t)
	held := make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(held) }) }
	t.Cleanup(release) // before the server closes, which waits for its handlers
	cb.OnPost(func(int, http.ResponseWriter) { <-held })
	return cb, release
}

// eventually waits for ok, failing with what after 15 s.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(15 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
	}
}

// posted reports whether cb has received n POSTs.
func posted(cb *testhub.Callback, n int) func() bool {
	return func() bool { return len(cb.Posts()) >= n }
}

// One callback that hangs holds up its own subscription and nothing else, and
// its own subscription is never served twice at once.
func TestHangingCallbackHoldsUpOnlyItself(t *testing.T) {
	env := testhub.Start(t)
	stuckDot, _ := env.NewPeer("dot", "stuck")
	dot, _ := env.NewPeer("dot", "d")
	_, sender := env.NewPeer("session", "s")
	stuck, release := hangingCallback(t)
	stuckSub := subscribe(t, env, stuck, stuckDot, nil, time.Time{})
	cb := testhub.NewCallback(t)
	subscribe(t, env, cb, dot, nil, time.Time{})
	expiring := subscribe(t, env, testhub.NewCallback(t), dot, nil, env.Now.Now().Add(time.Hour))

	env.StartWorkers()
	first := send(t, env, sender, stuckDot, "stuck-1", "wake", "a")
	eventually(t, "the hanging callback's first POST", posted(stuck, 1))
	second := send(t, env, sender, stuckDot, "stuck-2", "wake", "b")
	for i := 1; i <= 3; i++ {
		send(t, env, sender, dot, fmt.Sprintf("free-%d", i), "wake", "x")
		eventually(t, "a delivery to the healthy callback", posted(cb, i))
	}
	// What a pass does besides sending goes on too.
	env.Now.Advance(2 * time.Hour)
	eventually(t, "the pause of an expired token", func() bool {
		return get(t, env, expiring.ID).PausedReason == events.PausedTokenExpired
	})
	// A Step leaves the subscription that Run is serving alone.
	step(t, env)
	wantPosts(t, stuck, 1)

	release()
	eventually(t, "the hanging callback's second POST", posted(stuck, 2))
	eventually(t, "both rows to settle", func() bool {
		var open int
		if err := env.Hub.DB.QueryRow(`SELECT count(*) FROM event_outbox WHERE sub_id = ? AND done_at IS NULL`, stuckSub.ID).Scan(&open); err != nil {
			t.Fatal(err)
		}
		return open == 0
	})
	posts := wantPosts(t, stuck, 2)
	if posts[0].ID != first || posts[1].ID != second {
		t.Fatalf("POSTs = %s, %s; want %s, %s", posts[0].ID, posts[1].ID, first, second)
	}
}

// As many hanging callbacks as are served at once do not keep out the next.
func TestHangingCallbacksDoNotStarveTheRest(t *testing.T) {
	env := testhub.Start(t)
	_, sender := env.NewPeer("session", "s")
	var hanging []*testhub.Callback
	for i := range events.StepParallel {
		dot, _ := env.NewPeer("dot", fmt.Sprintf("stuck-%d", i))
		cb, _ := hangingCallback(t)
		subscribe(t, env, cb, dot, nil, time.Time{})
		send(t, env, sender, dot, fmt.Sprintf("stuck-%d", i), "wake", "a")
		hanging = append(hanging, cb)
	}
	dot, _ := env.NewPeer("dot", "d")
	cb := testhub.NewCallback(t)
	subscribe(t, env, cb, dot, nil, time.Time{})
	env.StartWorkers()
	for _, h := range hanging {
		eventually(t, "every hanging callback's POST", posted(h, 1))
	}
	send(t, env, sender, dot, "free", "wake", "x")
	eventually(t, "a delivery past the hanging callbacks", posted(cb, 1))
	for _, h := range hanging {
		wantPosts(t, h, 1)
	}
}

// Every subscription gets its turn in each round, however many there are: a
// finished one makes room for the next at once, not at the next interval.
func TestRoundServesEverySubscription(t *testing.T) {
	env := testhub.Start(t)
	from, sender := env.NewPeer("session", "s")
	env.SetLimits(from, 1000, 1000)
	const n = 3*events.StepParallel + 1
	var mu sync.Mutex
	var at []time.Time
	for i := range n {
		dot, _ := env.NewPeer("dot", fmt.Sprintf("d-%d", i))
		cb := testhub.NewCallback(t)
		cb.OnPost(func(int, http.ResponseWriter) { mu.Lock(); at = append(at, time.Now()); mu.Unlock() })
		subscribe(t, env, cb, dot, nil, time.Time{})
		send(t, env, sender, dot, fmt.Sprintf("m-%d", i), "wake", "x")
	}
	const interval = 3 * time.Second // four rounds of eight would take 9 s
	w := &events.Worker{Hub: env.Hub, Store: env.Events.Store, Now: env.Now.Now, Interval: interval}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(at) }
	eventually(t, "a delivery to every callback", func() bool { return count() >= n })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(at, time.Time.Compare)
	if spread := at[n-1].Sub(at[0]); len(at) != n || spread > 2*interval {
		t.Fatalf("%d POSTs over %v, want %d in one round", len(at), spread, n)
	}
}

// Stopping the worker cuts a hanging POST short, waits for it to be put away,
// and does not count it as an attempt.
func TestRunWaitsForWhatIsInFlight(t *testing.T) {
	env := testhub.Start(t)
	dot, _ := env.NewPeer("dot", "d")
	_, sender := env.NewPeer("session", "s")
	cb, _ := hangingCallback(t)
	sub := subscribe(t, env, cb, dot, nil, time.Time{})
	dly := send(t, env, sender, dot, "one", "wake", "x")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	w := &events.Worker{Hub: env.Hub, Store: env.Events.Store, Now: env.Now.Now, Interval: 20 * time.Millisecond}
	go func() { done <- w.Run(ctx) }()
	eventually(t, "the POST", posted(cb, 1))
	if n := w.InFlight(); n != 1 {
		t.Fatalf("in flight = %d, want 1", n)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run still waiting 10 s after its context ended")
	}
	if n := w.InFlight(); n != 0 {
		t.Fatalf("Run returned with %d in flight", n)
	}
	if attempts, settled, _ := outbox(t, env, sub.ID, dly); attempts != 0 || settled {
		t.Fatalf("outbox = %d attempts, settled %v; want the row untouched", attempts, settled)
	}
}

func TestRoundCarriesOnAfterTheLastServed(t *testing.T) {
	subs := []events.Subscription{{ID: "b"}, {ID: "d"}, {ID: "f"}}
	for last, want := range map[string]string{"": "bdf", "a": "bdf", "b": "dfb", "c": "dfb", "d": "fbd", "f": "bdf", "g": "bdf"} {
		got := ""
		for _, s := range events.RoundAfter(subs, last) {
			got += s.ID
		}
		if got != want {
			t.Errorf("round after %q = %s, want %s", last, got, want)
		}
	}
	if got := events.RoundAfter(nil, "b"); len(got) != 0 {
		t.Errorf("round of no subscriptions = %v", got)
	}
}

// Subscriptions that always have more to send take turns with the rest: each
// round carries on where the last one stopped.
func TestBusySubscriptionsTakeTurns(t *testing.T) {
	env := testhub.Start(t)
	ctx, cancel := context.WithCancel(context.Background())
	type served struct {
		sub, peer string
		cb        *testhub.Callback
	}
	var all []served
	for i := range events.StepParallel + 1 {
		dot, _ := env.NewPeer("dot", fmt.Sprintf("d-%d", i))
		cb := testhub.NewCallback(t)
		sub := subscribe(t, env, cb, dot, map[string]any{"types": []string{"thread_updated"}}, time.Time{})
		all = append(all, served{sub.ID, dot, cb})
	}
	more := func(peer string) {
		if _, err := env.Hub.Log.Append(context.Background(), nil, peer, "thread_updated", env.Now.Now(), map[string]any{}); err != nil {
			t.Error(err)
		}
	}
	slices.SortFunc(all, func(a, b served) int { return strings.Compare(a.sub, b.sub) })
	last := all[len(all)-1]
	var others atomic.Int64
	for i, s := range all[:len(all)-1] {
		s.cb.OnPost(func(n int, _ http.ResponseWriter) {
			others.Add(1)
			more(s.peer) // too late for this drain, so the subscription is due again after it
			// Apart by more than an interval, so that a round starts between any
			// two, and shorter than SlotHold, which would let the last one in.
			if n == 1 {
				time.Sleep(time.Duration(i) * 25 * time.Millisecond)
			}
			time.Sleep(events.SlotHold / 5)
		})
		more(s.peer)
	}
	before := make(chan int64, 1)
	last.cb.OnPost(func(int, http.ResponseWriter) { before <- others.Load() })
	more(last.peer)

	w := &events.Worker{Hub: env.Hub, Store: env.Events.Store, Now: env.Now.Now, Interval: 10 * time.Millisecond}
	done := make(chan error, 1)
	go func() { done <- w.Run(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case n := <-before:
		if n > 2*events.StepParallel {
			t.Fatalf("%d POSTs went to busy callbacks before the last subscription had its turn", n)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the last subscription never had its turn")
	}
}

// A row the client reports as received while the drain waits for a callback is
// not sent after it.
func TestRowDroppedMidDrainNotPosted(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	dot, _ := env.NewPeer("dot", "d")
	_, sender := env.NewPeer("session", "s")
	cb := testhub.NewCallback(t)
	sub := subscribe(t, env, cb, dot, nil, time.Time{})
	cb.OnPost(func(n int, _ http.ResponseWriter) {
		if n != 1 {
			return
		}
		head, err := env.Hub.Log.Current(ctx, []string{dot})
		if err == nil {
			err = env.Events.Store.SetCursor(ctx, sub.ID, head, true)
		}
		if err != nil {
			t.Error(err)
		}
	})
	send(t, env, sender, dot, "one", "wake", "a")
	send(t, env, sender, dot, "two", "wake", "b")
	if n := step(t, env); n != 1 {
		t.Fatalf("Step sent %d, want 1", n)
	}
	wantPosts(t, cb, 1)
}

// A subscription gives up its slot for the time its callback takes, and for
// nothing else: many that write to the database at once would hold up the hub's
// own writes.
func TestOnlyTheCallbackFreesTheSlot(t *testing.T) {
	env := testhub.Start(t)
	dot, _ := env.NewPeer("dot", "d")
	_, sender := env.NewPeer("session", "s")
	cb := testhub.NewCallback(t)
	subscribe(t, env, cb, dot, nil, time.Time{})
	w := env.Events
	answered := make(chan int, 1)
	var held *sql.Tx // the write lock, taken before the answer goes out
	cb.OnPost(func(n int, _ http.ResponseWriter) {
		if n == 1 {
			var err error
			if held, err = env.Hub.DB.BeginTx(context.Background(), nil); err != nil {
				t.Error(err)
			}
			answered <- w.Waiting()
		}
	})
	send(t, env, sender, dot, "one", "wake", "x")
	done := make(chan error, 1)
	go func() { _, err := w.Step(context.Background()); done <- err }()
	if n := <-answered; n != 1 {
		t.Errorf("%d subscriptions wait during the POST, want 1", n)
	}
	if held == nil {
		t.FailNow()
	}
	// The outcome cannot be stored yet, so the subscription is still served.
	for end := time.Now().Add(2 * time.Second); w.Waiting() != 0 && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	if waiting, all := w.Waiting(), w.InFlight(); waiting != 0 || all != 1 {
		t.Errorf("while the outcome is stored %d of %d wait for a callback, want 0 of 1", waiting, all)
	}
	if err := held.Rollback(); err != nil {
		t.Error(err)
	}
	if err := <-done; err != nil {
		t.Error(err)
	}
}

// A stop stores the outcomes of the callbacks just answered together: one or two
// commits for each would take a slow disk past the end of the stop.
func TestStopStoresCallbackOutcomesTogether(t *testing.T) {
	env := testhub.Start(t)
	_, sender := env.NewPeer("session", "s")
	cb, release := hangingCallback(t)
	n := events.StepParallel
	for i := range n {
		dot, _ := env.NewPeer("dot", fmt.Sprintf("d-%d", i))
		subscribe(t, env, cb, dot, nil, time.Time{})
		send(t, env, sender, dot, fmt.Sprintf("k-%d", i), "wake", "x")
	}
	ctx, stop := context.WithCancelCause(t.Context())
	defer stop(nil)
	done := make(chan error, 1)
	go func() {
		_, err := env.Events.Step(ctx)
		done <- err
	}()
	eventually(t, "a POST to every callback", posted(cb, n))
	if commits := env.Commits(t, func() {
		held, let := make(chan struct{}), make(chan struct{})
		go env.Hub.DB.Tx(context.Background(), func(*sql.Tx) error { close(held); <-let; return nil })
		<-held
		release()
		time.Sleep(300 * time.Millisecond) // every outcome waits for its turn
		stop(hub.StopCause{By: time.Now().Add(2 * time.Second)})
		close(let)
		<-done
	}); commits > 6 {
		t.Errorf("%d commits for %d callbacks, want a few for all", commits, n)
	}
	for q, want := range map[string]int{
		`SELECT count(*) FROM event_outbox WHERE done_at IS NOT NULL AND terminal IS NULL`: n,
		`SELECT count(*) FROM deliveries WHERE state = 'accepted'`:                         n,
	} {
		var got int
		if err := env.Hub.DB.QueryRow(q).Scan(&got); err != nil || got != want {
			t.Errorf("%s = %d, %v; want %d", q, got, err, want)
		}
	}
}
