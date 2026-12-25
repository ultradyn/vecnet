package hub_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/testhub"
)

// used_by of GET /v1/admin/routes names the route that a new delivery takes, after
// every change that can move a peer to another one.
func TestListRoutesNamesTheRouteInUse(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	peer, _ := env.NewPeer("session", "routed")
	sibling, _ := env.NewPeer("session", "sibling")
	_, sender := env.NewPeer("session", "sender")
	principal := func(id string) string {
		t.Helper()
		var prn string
		if err := env.Hub.DB.QueryRow(`SELECT prn_id FROM peers WHERE peer_id = ?`, id).Scan(&prn); err != nil {
			t.Fatal(err)
		}
		return prn
	}
	prn := principal(peer)
	if _, err := env.Hub.DB.Exec(`UPDATE peers SET prn_id = ? WHERE peer_id = ?`, prn, sibling); err != nil {
		t.Fatal(err)
	}
	add := func(kind, owner string) string {
		t.Helper()
		env.Now.Advance(time.Second)
		id, _, err := env.Hub.AddRoute(ctx, kind, owner, "http://127.0.0.1:9/hook")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	remove := func(id string) {
		t.Helper()
		if err := env.Hub.RemoveRoute(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	verify := func(id string) {
		t.Helper()
		if err := env.Hub.MarkRouteVerified(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	sends := 0
	check := func(step, want, wantSibling string) {
		t.Helper()
		routes, err := env.Hub.ListRoutes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for id, want := range map[string]string{peer: want, sibling: wantSibling} {
			sends++
			sent := mustSend(t, env, sender, req(fmt.Sprintf("in-use-%d", sends), id))
			var took string
			if err := env.Hub.DB.QueryRow(`SELECT coalesce(route_id, '') FROM deliveries WHERE dly_id = ?`, sent.Deliveries[0].DeliveryID).Scan(&took); err != nil {
				t.Fatal(err)
			}
			named := []string{}
			for _, r := range routes {
				if slices.Contains(r.UsedBy, id) {
					named = append(named, r.RouteID)
				}
			}
			if took != want || (want == "" && len(named) != 0) || (want != "" && !slices.Equal(named, []string{want})) {
				t.Errorf("%s: a delivery took %q and the list names %q, want %q", step, took, named, want)
			}
		}
		// A route that no peer uses has no used_by at all, not an empty one.
		var listed struct {
			Routes []map[string]json.RawMessage `json:"routes"`
		}
		if resp, raw := env.Do(env.OperatorSecret, "GET", "/v1/admin/routes", nil); resp.StatusCode != 200 || json.Unmarshal(raw, &listed) != nil || len(listed.Routes) != len(routes) {
			t.Fatalf("%s: GET /v1/admin/routes %d %s", step, resp.StatusCode, raw)
		}
		for i, r := range listed.Routes {
			if used, ok := r["used_by"]; ok != (len(routes[i].UsedBy) > 0) {
				t.Errorf("%s: used_by of %s is %s in the answer, want it only for a route in use", step, routes[i].RouteID, used)
			}
		}
	}

	check("no route", "", "")
	a, b, c := add("peer", peer), add("peer", peer), add("peer", peer)
	check("three of its own", c, "")
	remove(c)
	check("the newest removed, none verified", a, "")
	verify(b)
	check("a newer one verified", a, "")
	p := add("principal", prn)
	check("the principal gets one while none is recorded", p, p)
	remove(p)
	check("the principal's removed", b, "")
	p, q := add("principal", prn), add("principal", prn)
	check("two of the principal's", b, p)
	remove(b)
	remove(a)
	check("none of its own left", p, p)
	remove(p)
	check("the principal's older one removed", q, q)
	if _, err := env.Hub.DB.Exec(`UPDATE peers SET archived_at = ? WHERE peer_id = ?`, "2026-11-01T00:00:00.000Z", sibling); err != nil {
		t.Fatal(err)
	}
	if routes, err := env.Hub.ListRoutes(ctx); err != nil || len(routes) != 1 || !slices.Equal(routes[0].UsedBy, []string{peer}) {
		t.Fatalf("with the sibling archived: %+v, %v", routes, err)
	}
}
