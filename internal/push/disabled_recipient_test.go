package push_test

import (
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/hub"
)

// coordinate moves the hub to the coordinated claim path, as any drain-mode
// Grok route does, without giving that route a delivery.
func (f *fixture) coordinate() {
	f.t.Helper()
	at := envelope.FormatTime(f.env.Now.Now())
	if _, err := f.env.Hub.DB.Exec(`INSERT INTO routes(route_id,owner_kind,owner_id,kind,url,verified_at,created_at,grokbot_transport) VALUES ('route_other','peer',?1,'grokbot','https://example.test/routine',?2,?2,'recipient_drain_v1')`, f.a, at); err != nil {
		f.t.Fatal(err)
	}
}

// An operator who disables or archives a peer stops its host from receiving
// message bodies, whichever claim query serves its route (PROTOCOL §3.6).
func TestPushHeldForDisabledRecipient(t *testing.T) {
	routes := map[string]func(t *testing.T, f *fixture){
		"http":                       func(t *testing.T, f *fixture) { f.addRoute(always(200)) },
		"http, coordinated":          func(t *testing.T, f *fixture) { f.addRoute(always(200)); f.coordinate() },
		"grok delivery":              func(t *testing.T, f *fixture) { f.addGrokbot(started) },
		"grok delivery, coordinated": func(t *testing.T, f *fixture) { f.addGrokbot(started); f.coordinate() },
		"grok drain":                 func(t *testing.T, f *fixture) { f.addGrokbot(started); optIn(t, f) },
	}
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for name, addRoute := range routes {
		for _, action := range []string{"disabled", "archived"} {
			t.Run(name+"/"+action, func(t *testing.T) {
				f := setup(t, nil)
				addRoute(t, f)
				before := f.send(f.aSec, f.msg("wake")).Deliveries[0].DeliveryID
				if action == "disabled" {
					must(t, f.env.Hub.SetPeerDisabled(f.ctx, f.b, true))
				} else {
					must(t, f.env.Hub.SetPeerArchived(f.ctx, f.b, true))
				}
				after := f.send(f.aSec, f.msg("wake")).Deliveries[0].DeliveryID
				held := func(when string) {
					t.Helper()
					f.step()
					if n := len(f.rcv.Hits()); n != 0 {
						t.Fatalf("%s: %d pushes reached the receiver", when, n)
					}
					for _, id := range []string{before, after} {
						if r := f.row(id); r.State != "queued" || r.Attempt != 0 || r.AttemptsLeft != hub.PushAttempts {
							t.Fatalf("%s: delivery = %+v, want queued with no attempt spent", when, r)
						}
					}
				}
				held(action)
				if action == "archived" {
					// Archived alone is enough, whatever the disabled flag says.
					if _, err := f.env.Hub.DB.Exec(`UPDATE peers SET disabled=0 WHERE peer_id=?`, f.b); err != nil {
						t.Fatal(err)
					}
					held("archived but not disabled")
					must(t, f.env.Hub.SetPeerArchived(f.ctx, f.b, false))
					must(t, f.env.Hub.SetPeerDisabled(f.ctx, f.b, true))
					held("unarchived but disabled")
				}
				must(t, f.env.Hub.SetPeerDisabled(f.ctx, f.b, false))
				f.env.Now.Advance(2 * time.Minute) // past a drain route's deferral
				f.step()
				if len(f.rcv.Hits()) == 0 || f.row(before).State != "accepted" {
					t.Fatalf("re-enabling did not release the backlog: %d pushes, %+v", len(f.rcv.Hits()), f.row(before))
				}
			})
		}
	}
}

func TestPushToDisabledRecipientExpires(t *testing.T) {
	f := setup(t, always(200))
	if err := f.env.Hub.SetPeerDisabled(f.ctx, f.b, true); err != nil {
		t.Fatal(err)
	}
	dly := f.send(f.aSec, f.msg("wake")).Deliveries[0].DeliveryID
	f.step()
	f.env.Now.Advance(24*time.Hour + time.Second)
	if n, err := f.env.Hub.ExpireDeliveries(f.ctx, f.env.Now.Now()); err != nil || n != 1 {
		t.Fatalf("expired %d, err %v", n, err)
	}
	if err := f.env.Hub.SetPeerDisabled(f.ctx, f.b, false); err != nil {
		t.Fatal(err)
	}
	f.step()
	if rs := f.receiptsFor(f.a, dly); len(f.rcv.Hits()) != 0 || len(rs) != 1 || rs[0].State != "expired" {
		t.Fatalf("%d pushes, sender receipts %+v, want one expired receipt and no push", len(f.rcv.Hits()), rs)
	}
}
