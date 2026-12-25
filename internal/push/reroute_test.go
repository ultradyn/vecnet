package push_test

import (
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/hub"
)

// routeTo gives an owner a verified route to a fresh receiver answering with
// respond.
func (f *fixture) routeTo(ownerKind, ownerID string, respond func(int, hit) reply) (string, *receiver) {
	f.t.Helper()
	rcv := newReceiver(f.t, respond)
	id, _, err := f.env.Hub.AddRoute(f.ctx, ownerKind, ownerID, rcv.srv.URL)
	if err != nil {
		f.t.Fatalf("AddRoute: %v", err)
	}
	if err := f.w.Verify(f.ctx, id); err != nil {
		f.t.Fatalf("Verify: %v", err)
	}
	return id, rcv
}

// peerOf enrols a peer under principal prn and makes it the recipient of msg.
func (f *fixture) peerOf(prn string) {
	f.t.Helper()
	id, _, err := f.env.Hub.AddPeer(f.ctx, "session", "recipient", prn)
	if err != nil {
		f.t.Fatalf("AddPeer: %v", err)
	}
	f.b = id
}

// wake sends one wake to the recipient and returns its delivery id.
func (f *fixture) wake() string {
	f.t.Helper()
	return f.send(f.aSec, f.msg("wake")).Deliveries[0].DeliveryID
}

// claim claims dly, the only delivery due, without pushing it.
func (f *fixture) claim(dly string) hub.DueDelivery {
	f.t.Helper()
	due, err := f.env.Hub.ClaimDue(f.ctx, f.env.Now.Now(), 16)
	if err != nil || len(due) != 1 || due[0].DeliveryID != dly {
		f.t.Fatalf("claimed %+v, err %v, want only %s", due, err, dly)
	}
	return due[0]
}

// result records status as the answer to a claimed push.
func (f *fixture) result(d hub.DueDelivery, status int) {
	f.t.Helper()
	if err := f.env.Hub.PushResult(f.ctx, d, status, 0, nil, f.env.Now.Now()); err != nil {
		f.t.Fatalf("PushResult: %v", err)
	}
}

func (f *fixture) move(peer, prn string) {
	f.t.Helper()
	if err := f.env.Hub.MovePeer(f.ctx, peer, prn); err != nil {
		f.t.Fatalf("MovePeer: %v", err)
	}
}

func (f *fixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.env.Hub.DB.Exec(q, args...); err != nil {
		f.t.Fatalf("%s: %v", q, err)
	}
}

// routeOf is dly's route, "" when it has none.
func (f *fixture) routeOf(dly string) string {
	f.t.Helper()
	var r string
	if err := f.env.Hub.DB.QueryRow(`SELECT coalesce(route_id, '') FROM deliveries WHERE dly_id = ?`, dly).Scan(&r); err != nil {
		f.t.Fatal(err)
	}
	return r
}

// openDelivery puts a delivery that is not finished in one of the states a
// route change can find it in. before runs ahead of the change, after once it
// is made; a push is due within an hour of after.
type openDelivery struct {
	before func(f *fixture, dly string) hub.DueDelivery
	after  func(f *fixture, dly string, d hub.DueDelivery)
}

var openDeliveries = map[string]openDelivery{
	"queued": {},
	"held": {
		before: func(f *fixture, dly string) hub.DueDelivery {
			f.exec(`UPDATE deliveries SET held = 1 WHERE dly_id = ?`, dly)
			return hub.DueDelivery{}
		},
		after: func(f *fixture, dly string, _ hub.DueDelivery) {
			f.exec(`UPDATE deliveries SET held = 0 WHERE dly_id = ?`, dly)
		},
	},
	"backing off": {
		before: func(f *fixture, dly string) hub.DueDelivery {
			f.exec(`UPDATE deliveries SET attempt = 9 WHERE dly_id = ?`, dly)
			d := f.claim(dly)
			f.result(d, http.StatusServiceUnavailable)
			return d
		},
		after: func(f *fixture, dly string, _ hub.DueDelivery) {
			if r := f.row(dly); r.Next != nil {
				f.t.Errorf("still waits until %s for the failures of the route it left", *r.Next)
			}
		},
	},
	"in flight, then refused": {
		before: func(f *fixture, dly string) hub.DueDelivery { return f.claim(dly) },
		after: func(f *fixture, _ string, d hub.DueDelivery) {
			f.result(d, http.StatusServiceUnavailable)
		},
	},
	"claimed by a worker that died": {
		before: func(f *fixture, dly string) hub.DueDelivery { return f.claim(dly) },
		after: func(f *fixture, dly string, _ hub.DueDelivery) {
			if r := f.row(dly); r.State != "pushed" || r.Next == nil {
				f.t.Errorf("claim = %+v, want its lease kept", r)
			}
		},
	},
}

// After a move, no delivery the peer already had goes to the principal it
// left, in whatever state the move finds it; it follows the peer instead.
func TestMovedPeerTakesItsDeliveriesAlong(t *testing.T) {
	states := map[string]openDelivery{
		"dead letter, then retried": {
			before: func(f *fixture, dly string) hub.DueDelivery {
				d := f.claim(dly)
				f.result(d, http.StatusNotFound)
				return d
			},
			after: func(f *fixture, dly string, _ hub.DueDelivery) {
				dead, err := f.env.Hub.DeadLetters(f.ctx)
				if err != nil || len(dead) != 1 || dead[0].UpdatedAt != envelope.FormatTime(f.env.Now.Now().Add(-time.Minute)) {
					f.t.Errorf("dead letters = %+v, %v; want one, still dated when it failed", dead, err)
				}
				if err := f.env.Hub.RetryDeadLetter(f.ctx, dly); err != nil {
					f.t.Fatal(err)
				}
			},
		},
	}
	for name, s := range openDeliveries {
		states[name] = s
	}
	for name, s := range states {
		for _, recorded := range []bool{true, false} {
			for _, newRoute := range []bool{true, false} {
				t.Run(name+map[bool]string{true: "/route recorded", false: "/route by fallback"}[recorded]+
					map[bool]string{true: "/to a route", false: "/to no route"}[newRoute], func(t *testing.T) {
					f := setup(t, nil)
					oldPrn, _ := f.env.NewPrincipal("old")
					newPrn, _ := f.env.NewPrincipal("new")
					var oldRcv, newRcv *receiver
					// A route is recorded on the peers its principal has when it
					// is added; a peer enrolled later uses it by fallback.
					if recorded {
						f.peerOf(oldPrn)
						_, oldRcv = f.routeTo("principal", oldPrn, always(http.StatusOK))
					} else {
						_, oldRcv = f.routeTo("principal", oldPrn, always(http.StatusOK))
						f.peerOf(oldPrn)
					}
					want := ""
					if newRoute {
						want, newRcv = f.routeTo("principal", newPrn, always(http.StatusOK))
					}
					dly := f.wake()
					var d hub.DueDelivery
					if s.before != nil {
						d = s.before(f, dly)
					}
					f.env.Now.Advance(time.Minute)

					f.move(f.b, newPrn)
					if got := f.routeOf(dly); got != want {
						t.Errorf("route after the move = %q, want %q", got, want)
					}
					if s.after != nil {
						s.after(f, dly, d)
					}
					f.env.Now.Advance(time.Hour)
					f.step()
					if n := len(oldRcv.Hits()); n != 0 {
						t.Errorf("the old principal's receiver got %d pushes after the move", n)
					}
					if !newRoute {
						return
					}
					if n := len(newRcv.Hits()); n != 1 || f.row(dly).State != "accepted" {
						t.Errorf("the new principal's receiver got %d pushes, delivery %+v; want 1, accepted", n, f.row(dly))
					}
				})
			}
		}
	}
}

// A route the peer owns moves with it, so what waits on that route stays there.
// A delivery stamped with the principal's route before the peer had its own
// moves to the peer's.
func TestMovedPeerKeepsItsOwnRoute(t *testing.T) {
	t.Run("verified", func(t *testing.T) { testMovedPeerKeepsItsOwnRoute(t, true) })
	t.Run("not verified", func(t *testing.T) { testMovedPeerKeepsItsOwnRoute(t, false) })
}

func testMovedPeerKeepsItsOwnRoute(t *testing.T, verified bool) {
	f := setup(t, nil)
	oldPrn, _ := f.env.NewPrincipal("old")
	newPrn, _ := f.env.NewPrincipal("new")
	f.peerOf(oldPrn)
	f.routeTo("principal", oldPrn, always(http.StatusOK))
	f.routeTo("principal", newPrn, always(http.StatusOK))
	early := f.wake()
	own, ownRcv := f.routeTo("peer", f.b, always(http.StatusOK))
	late := f.wake()
	const backoff = "2099-01-01T00:00:00.000Z"
	f.exec(`UPDATE deliveries SET next_attempt_at = ? WHERE dly_id = ?`, backoff, late)
	if !verified {
		f.exec(`UPDATE routes SET verified_at = NULL WHERE route_id = ?`, own)
	}

	f.move(f.b, newPrn)
	for _, dly := range []string{early, late} {
		if got := f.routeOf(dly); got != own {
			t.Errorf("route of %s = %q, want the peer's own %q", dly, got, own)
		}
	}
	if r := f.row(late); r.Next == nil || *r.Next != backoff {
		t.Errorf("the move ended a backoff against the peer's own route: %+v", r)
	}
	f.step()
	want := 1
	if !verified {
		want = 0
	}
	if n := len(ownRcv.Hits()); n != want {
		t.Errorf("the peer's own receiver got %d pushes, want %d", n, want)
	}
}

// Queued deliveries of a peer that had no route are pushed once it moves to a
// principal that has one. A reaction wake that a notification already carried
// (pushed, no route) is not sent again, and other peers are left alone.
func TestMoveGivesRoutelessDeliveriesARoute(t *testing.T) {
	f := setup(t, nil)
	oldPrn, _ := f.env.NewPrincipal("old")
	newPrn, _ := f.env.NewPrincipal("new")
	f.peerOf(oldPrn)
	bystander := f.b
	other := f.wake()
	f.peerOf(oldPrn)
	queued, sent := f.wake(), f.wake()
	f.exec(`UPDATE deliveries SET state = 'pushed' WHERE dly_id = ?`, sent)
	route, rcv := f.routeTo("principal", newPrn, always(http.StatusOK))

	f.move(f.b, newPrn)
	if got := f.routeOf(queued); got != route {
		t.Errorf("queued delivery's route = %q, want %q", got, route)
	}
	if got := f.routeOf(sent); got != "" {
		t.Errorf("the move gave a wake that was already sent the route %q", got)
	}
	if got := f.routeOf(other); got != "" {
		t.Errorf("the move gave another peer's delivery (%s) the route %q", bystander, got)
	}
	f.env.Now.Advance(time.Hour)
	f.step()
	hits := rcv.Hits()
	if len(hits) != 1 || hits[0].Header.Get("webhook-id") != queued {
		t.Errorf("the new principal's receiver got %d pushes, want only %s", len(hits), queued)
	}
}

// A claim can lose its route and get another one while its push is still out.
// If the push fails, or its worker died, the delivery goes out once more, on the
// route its recipient has by then; if it was accepted, never again.
func TestClaimWithoutARouteGetsTheNextOne(t *testing.T) {
	ok := always(http.StatusOK)
	// Each takes the recipient, a peer of p1 with p1's route, through a time
	// without a route, and returns the route it ends with.
	changes := map[string]func(f *fixture, p1, route string, rcv *receiver) (string, *receiver){
		"moved away and back": func(f *fixture, p1, route string, rcv *receiver) (string, *receiver) {
			p2, _ := f.env.NewPrincipal("p2")
			f.move(f.b, p2)
			f.move(f.b, p1)
			return route, rcv
		},
		"moved on to a third principal": func(f *fixture, _, _ string, _ *receiver) (string, *receiver) {
			p2, _ := f.env.NewPrincipal("p2")
			p3, _ := f.env.NewPrincipal("p3")
			next, rcv := f.routeTo("principal", p3, ok)
			f.move(f.b, p2)
			f.move(f.b, p3)
			return next, rcv
		},
		"route removed, then moved": func(f *fixture, _, route string, _ *receiver) (string, *receiver) {
			p2, _ := f.env.NewPrincipal("p2")
			next, rcv := f.routeTo("principal", p2, ok)
			f.removeRoute(route)
			f.move(f.b, p2)
			return next, rcv
		},
		"moved to a principal that gets a route later": func(f *fixture, _, _ string, _ *receiver) (string, *receiver) {
			p2, _ := f.env.NewPrincipal("p2")
			f.move(f.b, p2)
			return f.routeTo("principal", p2, ok)
		},
		"archived while its route was replaced, then restored": func(f *fixture, p1, route string, _ *receiver) (string, *receiver) {
			archive := func(archived bool) {
				if err := f.env.Hub.SetPeerArchived(f.ctx, f.b, archived); err != nil {
					f.t.Fatal(err)
				}
			}
			archive(true)
			f.removeRoute(route)
			next, rcv := f.routeTo("principal", p1, ok)
			archive(false)
			if err := f.env.Hub.SetPeerDisabled(f.ctx, f.b, false); err != nil {
				f.t.Fatal(err)
			}
			return next, rcv
		},
	}
	ends := map[string]struct {
		status int // 0: the worker died
		pushes int // after the change
	}{
		"then refused":             {http.StatusServiceUnavailable, 1},
		"then accepted":            {http.StatusOK, 0},
		"claimed by a dead worker": {0, 1},
	}
	for changeName, change := range changes {
		for endName, end := range ends {
			t.Run(changeName+"/"+endName, func(t *testing.T) {
				f := setup(t, nil)
				p1, _ := f.env.NewPrincipal("p1")
				f.peerOf(p1)
				route, rcv := f.routeTo("principal", p1, ok)
				dly := f.wake()
				d := f.claim(dly)
				claimed := f.row(dly)
				// What EndDispatch leaves of a wake that a notification carried.
				sent := f.wake()
				f.exec(`UPDATE deliveries SET state = 'pushed', route_id = NULL WHERE dly_id = ?`, sent)

				want, wantRcv := change(f, p1, route, rcv)
				if got := f.routeOf(dly); got != want {
					t.Errorf("the claim's route = %q, want %q", got, want)
				}
				if got := f.row(dly); !reflect.DeepEqual(got, claimed) {
					t.Errorf("the claim changed from %+v to %+v, want its lease and attempt kept", claimed, got)
				}
				if end.status != 0 {
					f.result(d, end.status)
				}
				for range 3 {
					f.env.Now.Advance(time.Hour)
					f.step()
				}
				if r := f.row(dly); r.State != "accepted" || r.Attempt != 1+end.pushes {
					t.Errorf("delivery = %+v, want it accepted at attempt %d", r, 1+end.pushes)
				}
				if n := len(rcv.Hits()); rcv != wantRcv && n != 0 {
					t.Errorf("the first route's receiver got %d pushes", n)
				}
				hits := wantRcv.Hits()
				if len(hits) != end.pushes {
					t.Errorf("the current receiver got %d pushes, want %d", len(hits), end.pushes)
				}
				for _, h := range hits {
					if id := h.Header.Get("webhook-id"); id != dly {
						t.Errorf("pushed %s, want only %s", id, dly)
					}
				}
				if got := f.routeOf(sent); got != "" {
					t.Errorf("a wake that was already sent got the route %q", got)
				}
			})
		}
	}
}

func (f *fixture) removeRoute(id string) {
	f.t.Helper()
	if err := f.env.Hub.RemoveRoute(f.ctx, id); err != nil {
		f.t.Fatalf("RemoveRoute: %v", err)
	}
}

// Removing a route sends what waits on it through the route its peer has left:
// a replacement added first, or the principal's. The order of add and remove
// makes no difference.
func TestRemovedRouteHandsItsDeliveriesOn(t *testing.T) {
	// setup gives the recipient the route to be removed, and returns that and
	// a func that removes it, leaving the route returned with its receiver.
	type swap func(f *fixture, prn string) (old string, oldRcv *receiver, remove func() (string, *receiver))
	swaps := map[string]swap{
		"replacement added first": func(f *fixture, _ string) (string, *receiver, func() (string, *receiver)) {
			old, oldRcv := f.routeTo("peer", f.b, always(http.StatusOK))
			return old, oldRcv, func() (string, *receiver) {
				next, rcv := f.routeTo("peer", f.b, always(http.StatusOK))
				f.removeRoute(old)
				return next, rcv
			}
		},
		"replacement added after": func(f *fixture, _ string) (string, *receiver, func() (string, *receiver)) {
			old, oldRcv := f.routeTo("peer", f.b, always(http.StatusOK))
			return old, oldRcv, func() (string, *receiver) {
				f.removeRoute(old)
				return f.routeTo("peer", f.b, always(http.StatusOK))
			}
		},
		"the principal has a route": func(f *fixture, prn string) (string, *receiver, func() (string, *receiver)) {
			next, rcv := f.routeTo("principal", prn, always(http.StatusOK))
			old, oldRcv := f.routeTo("peer", f.b, always(http.StatusOK))
			return old, oldRcv, func() (string, *receiver) {
				f.removeRoute(old)
				return next, rcv
			}
		},
		"a principal's route replaced": func(f *fixture, prn string) (string, *receiver, func() (string, *receiver)) {
			old, oldRcv := f.routeTo("principal", prn, always(http.StatusOK))
			return old, oldRcv, func() (string, *receiver) {
				next, rcv := f.routeTo("principal", prn, always(http.StatusOK))
				f.removeRoute(old)
				return next, rcv
			}
		},
	}
	for swapName, swap := range swaps {
		for name, s := range openDeliveries {
			t.Run(swapName+"/"+name, func(t *testing.T) {
				f := setup(t, nil)
				prn, _ := f.env.NewPrincipal("owner")
				f.peerOf(prn)
				old, oldRcv, remove := swap(f, prn)
				dly := f.wake()
				if got := f.routeOf(dly); got != old {
					t.Fatalf("sent on route %q, want %q", got, old)
				}
				var d hub.DueDelivery
				if s.before != nil {
					d = s.before(f, dly)
				}

				next, rcv := remove()
				if got := f.routeOf(dly); got != next {
					t.Errorf("route after the removal = %q, want %q", got, next)
				}
				if s.after != nil {
					s.after(f, dly, d)
				}
				f.env.Now.Advance(time.Hour)
				f.step()
				if n := len(oldRcv.Hits()); n != 0 {
					t.Errorf("the removed route's receiver got %d pushes", n)
				}
				if n := len(rcv.Hits()); n != 1 || f.row(dly).State != "accepted" {
					t.Errorf("the remaining receiver got %d pushes, delivery %+v; want 1, accepted", n, f.row(dly))
				}
			})
		}
	}
}

// A principal's route serves many peers. When it goes, each delivery follows
// its own recipient, and one that is finished keeps no trace of the route.
func TestRemovedRouteFollowsEachRecipient(t *testing.T) {
	f := setup(t, nil)
	prn, _ := f.env.NewPrincipal("owner")
	f.peerOf(prn)
	f.routeTo("principal", prn, always(http.StatusOK))
	shared, _ := f.routeTo("principal", prn, always(http.StatusOK))
	f.exec(`UPDATE peers SET route_id = ? WHERE peer_id = ?`, shared, f.b)
	owner := f.b
	withOwn, done := f.wake(), f.wake()
	f.exec(`UPDATE deliveries SET state = 'accepted' WHERE dly_id = ?`, done)
	own, _ := f.routeTo("peer", owner, always(http.StatusOK))
	f.peerOf(prn)
	f.exec(`UPDATE peers SET route_id = ? WHERE peer_id = ?`, shared, f.b)
	fallback := f.wake()
	var first string
	if err := f.env.Hub.DB.QueryRow(`SELECT route_id FROM routes WHERE owner_id = ? AND route_id != ?`, prn, shared).Scan(&first); err != nil {
		t.Fatal(err)
	}

	f.removeRoute(shared)
	for dly, want := range map[string]string{withOwn: own, fallback: first, done: ""} {
		if got := f.routeOf(dly); got != want {
			t.Errorf("route of %s = %q, want %q", dly, got, want)
		}
	}
}

// A new route picks up what waits without one, except a reaction wake that a
// notification has already carried: that is pushed without a route or a lease.
func TestAddRouteLeavesSentWakesAlone(t *testing.T) {
	f := setup(t, nil)
	waiting, sent := f.wake(), f.wake()
	f.exec(`UPDATE deliveries SET state = 'pushed' WHERE dly_id = ?`, sent)
	route, rcv := f.routeTo("peer", f.b, always(http.StatusOK))
	if got := f.routeOf(waiting); got != route {
		t.Errorf("waiting delivery's route = %q, want %q", got, route)
	}
	if got := f.routeOf(sent); got != "" {
		t.Errorf("a wake that was already sent got the route %q", got)
	}
	f.env.Now.Advance(time.Hour)
	f.step()
	if hits := rcv.Hits(); len(hits) != 1 || hits[0].Header.Get("webhook-id") != waiting {
		t.Errorf("the new receiver got %d pushes, want only %s", len(hits), waiting)
	}
}

// wrongRoute gives an owner a route whose receiver does not pass verification.
func (f *fixture) wrongRoute(ownerKind, ownerID string) *receiver {
	f.t.Helper()
	rcv := newReceiver(f.t, always(http.StatusOK))
	rcv.verifyStatus = http.StatusNotFound
	id, _, err := f.env.Hub.AddRoute(f.ctx, ownerKind, ownerID, rcv.srv.URL)
	if err != nil {
		f.t.Fatalf("AddRoute: %v", err)
	}
	if err := f.w.Verify(f.ctx, id); err == nil {
		f.t.Fatal("the wrong URL passed verification")
	}
	return rcv
}

// drainRoute gives an owner a Grok Bot route in drain mode, to a fresh receiver
// answering with respond.
func (f *fixture) drainRoute(ownerKind, ownerID string, respond func(int, hit) reply) (string, *receiver) {
	f.t.Helper()
	old := hub.GrokbotURLPattern
	hub.GrokbotURLPattern = regexp.MustCompile(`^http://127\.0\.0\.1:[0-9]+$`)
	f.t.Cleanup(func() { hub.GrokbotURLPattern = old })
	rcv := newReceiver(f.t, respond)
	id, err := f.env.Hub.AddGrokbotRouteWithTransport(f.ctx, ownerKind, ownerID, rcv.srv.URL, grokKey, hub.GrokbotTransportRecipientDrainV1)
	if err != nil {
		f.t.Fatalf("AddGrokbotRouteWithTransport: %v", err)
	}
	return id, rcv
}

// The recipient's route is removed while another one that cannot push is left,
// and what waited is handed to that. The next route that comes takes it from
// there, so neither it nor the rest of its thread is stuck.
func TestNextRouteTakesWhatIsLeftWhereNothingIsPushed(t *testing.T) {
	leftovers := map[string]struct {
		leave       func(f *fixture, prn string) *receiver // adds the route that cannot push
		replacement bool                                   // added after the current one, for messages that already wait
		next        string                                 // the owner of the next route
	}{
		"a replacement with a wrong URL": {
			leave:       func(f *fixture, _ string) *receiver { return f.wrongRoute("peer", f.b) },
			replacement: true, next: "peer",
		},
		"an older route of its own": {
			leave: func(f *fixture, _ string) *receiver { return f.wrongRoute("peer", f.b) }, next: "peer",
		},
		"an older route of its own, and its principal gets one": {
			leave: func(f *fixture, _ string) *receiver { return f.wrongRoute("peer", f.b) }, next: "principal",
		},
		"its principal's route": {
			leave: func(f *fixture, prn string) *receiver { return f.wrongRoute("principal", prn) }, next: "peer",
		},
		"its principal's route, and its principal gets another": {
			leave: func(f *fixture, prn string) *receiver { return f.wrongRoute("principal", prn) }, next: "principal",
		},
		"a drain-mode route of its own": {
			leave: func(f *fixture, _ string) *receiver { _, rcv := f.drainRoute("peer", f.b, started); return rcv }, next: "peer",
		},
	}
	ways := map[string]struct {
		claimed bool // a push is in flight when the route goes
		answer  int  // its answer once the next route is there; 0: its worker died
		dead    bool // a dead letter, retried before the next route is added
	}{
		"queued":                          {},
		"in flight, then refused":         {claimed: true, answer: http.StatusServiceUnavailable},
		"in flight, then accepted":        {claimed: true, answer: http.StatusOK},
		"claimed by a worker that died":   {claimed: true},
		"dead letter, retried in between": {dead: true},
	}
	for leftName, left := range leftovers {
		for wayName, way := range ways {
			t.Run(leftName+"/"+wayName, func(t *testing.T) {
				f := setup(t, nil)
				prn, _ := f.env.NewPrincipal("owner")
				f.peerOf(prn)
				var leftRcv *receiver
				if !left.replacement {
					leftRcv = left.leave(f, prn)
				}
				current, currentRcv := f.routeTo("peer", f.b, always(http.StatusOK))
				done := f.wake() // accepted before any of this
				f.step()
				sent := f.send(f.aSec, f.msg("wake"))
				dly := sent.Deliveries[0].DeliveryID
				var d hub.DueDelivery
				if way.claimed || way.dead {
					d = f.claim(dly)
				}
				if way.dead {
					f.result(d, http.StatusNotFound)
				}
				if left.replacement {
					leftRcv = left.leave(f, prn)
				}

				f.removeRoute(current)
				if way.dead {
					if err := f.env.Hub.RetryDeadLetter(f.ctx, dly); err != nil {
						t.Fatal(err)
					}
				}
				owner := f.b
				if left.next == "principal" {
					owner = prn
				}
				next, rcv := f.routeTo(left.next, owner, always(http.StatusOK))
				if got := f.routeOf(dly); got != next {
					t.Errorf("route = %q, want the next one, %q", got, next)
				}
				if way.answer != 0 {
					f.result(d, way.answer)
				}
				m := f.msg("wake")
				delete(m, "recipients")
				m["thread_id"] = sent.ThreadID
				later := f.send(f.aSec, m).Deliveries[0].DeliveryID
				for range 3 {
					f.env.Now.Advance(time.Hour)
					f.step()
				}

				want := []string{dly, later}
				if way.answer == http.StatusOK {
					want = want[1:]
				}
				var got []string
				for _, h := range rcv.Hits() {
					got = append(got, h.Header.Get("webhook-id"))
				}
				if !slices.Equal(got, want) {
					t.Errorf("the next route's receiver got %v, want %v in this order", got, want)
				}
				for _, id := range []string{done, dly, later} {
					if r := f.row(id); r.State != "accepted" {
						t.Errorf("delivery %s = %+v, want accepted", id, r)
					}
				}
				if n := len(currentRcv.Hits()); n != 1 {
					t.Errorf("the removed route's receiver got %d pushes, want only %s", n, done)
				}
				if n := len(leftRcv.Hits()); n != 0 {
					t.Errorf("the receiver that was left over got %d pushes", n)
				}
			})
		}
	}
}

// A drain-mode route is pushed to only while it is its peer's current one. So a
// route added beside it takes what waits there, without the wait earned there, and
// what is claimed, unless the bot has been started.
func TestAddedRouteTakesOverFromADrainRoute(t *testing.T) {
	for name, tc := range map[string]struct {
		answer       func(int, hit) reply // to the wake that is out when the route is added; nil: none is
		claimed      bool                 // the wake is claimed, but not sent yet
		drain, added int                  // the pushes each receiver gets
	}{
		"backing off":             {nil, false, 0, 1},
		"claimed":                 {nil, true, 0, 1},
		"the wake is refused":     {answer(http.StatusServiceUnavailable, ""), false, 1, 1},
		"the wake starts the bot": {started, false, 1, 0},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, nil)
			var next string
			var rcv *receiver
			add := func() { next, rcv = f.routeTo("peer", f.b, always(http.StatusOK)) }
			_, drainRcv := f.drainRoute("peer", f.b, func(n int, h hit) reply {
				add()
				return tc.answer(n, h)
			})
			dly := f.wake()
			switch {
			case tc.answer != nil:
				f.w.Push(f.ctx, f.claim(dly))
			case tc.claimed:
				d := f.claim(dly)
				add()
				f.w.Push(f.ctx, d)
			default:
				f.exec(`UPDATE deliveries SET next_attempt_at = '2099-01-01T00:00:00.000Z' WHERE dly_id = ?`, dly)
				add()
				f.step()
			}
			if got := f.routeOf(dly); got != next {
				t.Errorf("route = %q, want the added one, %q", got, next)
			}
			for range 3 {
				f.env.Now.Advance(time.Hour)
				f.step()
			}
			if n, m := len(drainRcv.Hits()), len(rcv.Hits()); n != tc.drain || m != tc.added || f.row(dly).State != "accepted" {
				t.Errorf("the drain-mode receiver got %d pushes and the added one %d, delivery %+v; want %d and %d, accepted", n, m, f.row(dly), tc.drain, tc.added)
			}
		})
	}
}

// A route that can push keeps what waits on it when another one is added, and so
// does a peer of the same principal that the new route is not for.
func TestAddRouteLeavesAWorkingRouteItsDeliveries(t *testing.T) {
	f := setup(t, nil)
	prn, _ := f.env.NewPrincipal("owner")
	shared, _ := f.drainRoute("principal", prn, started)
	f.peerOf(prn)
	bystander := f.wake()
	f.peerOf(prn)
	first, firstRcv := f.routeTo("peer", f.b, always(http.StatusOK))
	queued, claimed := f.wake(), f.wake()
	f.exec(`UPDATE deliveries SET state = 'pushed', attempt = 1, next_attempt_at = '2020-01-01T00:00:00.000Z' WHERE dly_id = ?`, claimed) // its worker died

	_, nextRcv := f.routeTo("peer", f.b, always(http.StatusOK))
	for dly, want := range map[string]string{queued: first, claimed: first, bystander: shared} {
		if got := f.routeOf(dly); got != want {
			t.Errorf("route of %s = %q, want %q still", dly, got, want)
		}
	}
	f.step()
	if n := len(firstRcv.Hits()); n != 2 {
		t.Errorf("the first route's receiver got %d pushes, want 2", n)
	}
	if n := len(nextRcv.Hits()); n != 0 {
		t.Errorf("the added route's receiver got %d pushes, want none", n)
	}
}

// The removal of a later route makes a peer's drain-mode route its current one
// again, also when an older route that cannot push is there.
func TestRemovedRouteBringsADrainRouteBack(t *testing.T) {
	for name, wrong := range map[string]bool{"alone": false, "with an older one that cannot push": true} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, nil)
			if wrong {
				f.wrongRoute("peer", f.b)
				f.env.Now.Advance(time.Second) // routeFor goes by age
			}
			drain, drainRcv := f.drainRoute("peer", f.b, started)
			later, laterRcv := f.routeTo("peer", f.b, always(http.StatusOK))
			waiting := f.wake()
			f.removeRoute(later)
			fresh := f.wake()
			for _, dly := range []string{waiting, fresh} {
				if got := f.routeOf(dly); got != drain {
					t.Errorf("route of %s = %q, want the drain-mode route %q", dly, got, drain)
				}
			}
			f.step()
			// One wake stands for everything that waits; the bot reads the rest.
			if n, m := len(drainRcv.Hits()), len(laterRcv.Hits()); n != 1 || m != 0 {
				t.Errorf("the drain-mode receiver got %d wakes and the removed one %d pushes, want 1 and 0", n, m)
			}
		})
	}
}

// A retried dead letter goes to the route its recipient has now, however the
// operator replaced the one that refused it.
func TestRetriedDeadLetterUsesTheCurrentRoute(t *testing.T) {
	add := func(f *fixture) (string, *receiver) { return f.routeTo("peer", f.b, always(http.StatusOK)) }
	for name, replace := range map[string]func(f *fixture, dly, old string) (string, *receiver){
		"removed, then added": func(f *fixture, _, old string) (string, *receiver) {
			f.removeRoute(old)
			return add(f)
		},
		"added, then removed": func(f *fixture, _, old string) (string, *receiver) {
			next, rcv := add(f)
			f.removeRoute(old)
			return next, rcv
		},
		"added beside the old one": func(f *fixture, _, _ string) (string, *receiver) { return add(f) },
		// What a hub without this fix has left behind.
		"already without a route": func(f *fixture, dly, _ string) (string, *receiver) {
			next, rcv := add(f)
			f.exec(`UPDATE deliveries SET route_id = NULL WHERE dly_id = ?`, dly)
			return next, rcv
		},
		"removed": func(f *fixture, _, old string) (string, *receiver) {
			f.removeRoute(old)
			return "", nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, nil)
			old, oldRcv := f.routeTo("peer", f.b, always(http.StatusNotFound))
			dly := f.wake()
			f.step()
			if r := f.row(dly); r.State != "dead_letter" {
				t.Fatalf("delivery = %+v, want a dead letter", r)
			}
			next, rcv := replace(f, dly, old)
			if err := f.env.Hub.RetryDeadLetter(f.ctx, dly); err != nil {
				t.Fatal(err)
			}
			if got := f.routeOf(dly); got != next {
				t.Errorf("route after the retry = %q, want %q", got, next)
			}
			f.step()
			if n := len(oldRcv.Hits()); n != 1 {
				t.Errorf("the route that refused it got %d pushes, want only the first", n)
			}
			if rcv == nil {
				if r := f.row(dly); r.State != "queued" {
					t.Errorf("delivery without a route = %+v, want it queued to be pulled", r)
				}
				return
			}
			if n := len(rcv.Hits()); n != 1 || f.row(dly).State != "accepted" {
				t.Errorf("the current receiver got %d pushes, delivery %+v; want 1, accepted", n, f.row(dly))
			}
		})
	}
}

// Nothing is pushed on a route that was never verified, so a retry does not take
// a dead letter there from a verified route that is still its recipient's.
func TestRetriedDeadLetterStaysOnAVerifiedRoute(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(f *fixture, old, otherPrn string)
		stays  bool
	}{
		"beside a wrong one": {func(*fixture, string, string) {}, true},
		"no longer verified": {func(f *fixture, old, _ string) {
			f.exec(`UPDATE routes SET verified_at = NULL WHERE route_id = ?`, old)
		}, false},
		"in drain mode, which pushes only as the current one": {func(f *fixture, old, _ string) {
			f.exec(`UPDATE routes SET grokbot_transport = 'recipient_drain_v1' WHERE route_id = ?`, old)
		}, false},
		// A move takes the dead letter along. A hub from before that left it behind.
		"no longer the recipient's": {func(f *fixture, old, otherPrn string) {
			f.move(f.b, otherPrn)
			f.exec(`UPDATE deliveries SET route_id = ?`, old)
		}, false},
		"beside one that is verified later": {func(f *fixture, old, _ string) {
			f.exec(`UPDATE routes SET verified_at = ? WHERE route_id != ?`, envelope.FormatTime(f.env.Now.Now()), old)
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t, nil)
			prn, _ := f.env.NewPrincipal("own")
			otherPrn, _ := f.env.NewPrincipal("other")
			f.peerOf(prn)
			status := http.StatusNotFound
			old, oldRcv := f.routeTo("principal", prn, func(int, hit) reply { return reply{Status: status} })
			dly := f.wake()
			f.step()
			if r := f.row(dly); r.State != "dead_letter" {
				t.Fatalf("delivery = %+v, want a dead letter", r)
			}
			status = http.StatusOK
			f.wrongRoute("peer", f.b)
			tc.change(f, old, otherPrn)
			if err := f.env.Hub.RetryDeadLetter(f.ctx, dly); err != nil {
				t.Fatal(err)
			}
			if stays := f.routeOf(dly) == old; stays != tc.stays {
				t.Errorf("the delivery stays on the old route: %v, want %v", stays, tc.stays)
			}
			f.step()
			want := 1
			if tc.stays {
				want = 2
			}
			if n := len(oldRcv.Hits()); n != want {
				t.Errorf("the old route got %d pushes, want %d", n, want)
			}
		})
	}
}

// The retry ends the wait of the Grok Bot route it will use, not of the route
// that refused the delivery.
func TestRetriedDeadLetterEndsTheWaitOfItsNewRoute(t *testing.T) {
	f := setup(t, always(http.StatusNotFound))
	dly := f.wake()
	f.step()
	routine, err := f.env.Hub.AddGrokbotRouteWithTransport(f.ctx, "peer", f.b,
		"https://api2.cursor.sh/automations/webhook/00000000-0000-0000-0000-000000000000", grokKey, hub.GrokbotTransportRecipientDrainV1)
	if err != nil {
		t.Fatal(err)
	}
	const later = "2099-01-01T00:00:00.000Z"
	for _, route := range []string{f.route, routine} {
		f.exec(`INSERT INTO grokbot_wakes(route_id, recipient, phase, retry_at, failure_ordinal) VALUES (?, ?, 'waiting', ?, 5)`, route, f.b, later)
	}
	if err := f.env.Hub.RetryDeadLetter(f.ctx, dly); err != nil {
		t.Fatal(err)
	}
	for route, want := range map[string]string{f.route: later, routine: ""} {
		var got string
		if err := f.env.Hub.DB.QueryRow(`SELECT retry_at FROM grokbot_wakes WHERE route_id = ? AND recipient = ?`, route, f.b).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("wait of %s = %q, want %q", route, got, want)
		}
	}
}
