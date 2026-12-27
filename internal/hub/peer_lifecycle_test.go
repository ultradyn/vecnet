package hub_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/prefs"
	"github.com/XertroV/vecnet/internal/store"
	"github.com/XertroV/vecnet/internal/testhub"
)

// An archived peer comes back through unarchive only. Enabling it would leave a
// peer that is archived and usable, which the next archive took for done.
func TestEnableArchivedPeerRefused(t *testing.T) {
	env, c, _ := provisionSetup(t, 2, 60)
	ctx := context.Background()
	peer := createProvisioned(t, env, c, "archived").Peer.PeerID
	if err := env.Hub.SetPeerArchived(ctx, peer, true); err != nil {
		t.Fatal(err)
	}
	// The operator can unarchive the peer and is told to. Its principal cannot, and
	// gets the same answer as for any other stop of the operator.
	operatorRefused := func(when string) {
		t.Helper()
		if e := provisionError(t, env.Hub.SetPeerDisabled(ctx, peer, false), 422, "invalid_value"); !strings.Contains(e.Message, "unarchive it first") {
			t.Errorf("%s, operator: message = %q", when, e.Message)
		}
	}
	refused := func(when string) {
		t.Helper()
		operatorRefused(when)
		_, err := env.Hub.SetOwnPeerDisabled(ctx, c, peer, false)
		if e := provisionError(t, err, 403, "operator_disabled"); len(e.Details) != 1 || e.Details["peer_id"] != peer {
			t.Errorf("%s, principal: details = %v, want peer_id alone", when, e.Details)
		}
	}
	refused("archived")
	if n := count(t, env, `SELECT count(*) FROM peers WHERE peer_id = ? AND disabled = 1 AND archived_at IS NOT NULL`, peer); n != 1 {
		t.Fatal("the refused enable changed the peer")
	}
	// An older hub could leave a peer archived and enabled. "Already enabled" is no
	// answer for the operator, who can put that right. For the principal it is a
	// request that changes nothing, as for any enabled peer.
	archiveExec(t, env, `UPDATE peers SET disabled = 0 WHERE peer_id = ?`, peer)
	operatorRefused("archived and enabled")
	audits := count(t, env, `SELECT count(*) FROM audit`)
	if r, err := env.Hub.SetOwnPeerDisabled(ctx, c, peer, false); err != nil || r.Disabled {
		t.Fatalf("archived and enabled, principal: %+v, %v; want the peer unchanged", r, err)
	}
	if n := count(t, env, `SELECT count(*) FROM audit`); n != audits {
		t.Fatalf("a request that changes nothing wrote %d audit rows", n-audits)
	}
	// Its own disable of such a peer is no stop that it can undo.
	if _, err := env.Hub.SetOwnPeerDisabled(ctx, c, peer, true); err != nil {
		t.Fatal(err)
	}
	refused("archived, then stopped by its principal")
}

// Archiving again repairs a peer that is archived and enabled at once.
func TestArchiveAgainRepairsEnabledPeer(t *testing.T) {
	env, _, _ := provisionSetup(t, 2, 60)
	ctx := context.Background()
	peer, secret := env.NewPeer("session", "archived and enabled")
	archiveExec(t, env, `UPDATE peers SET archived_at = '2026-11-01T00:00:00.000Z' WHERE peer_id = ?`, peer)
	if resp, _ := env.Do(secret, "GET", "/v1/peers/me", nil); resp.StatusCode != 200 {
		t.Fatalf("setup: the credential should still work, got %d", resp.StatusCode)
	}
	if err := env.Hub.SetPeerArchived(ctx, peer, true); err != nil {
		t.Fatal(err)
	}
	if resp, _ := env.Do(secret, "GET", "/v1/peers/me", nil); resp.StatusCode != 401 {
		t.Fatalf("the credential still works after archiving again: %d", resp.StatusCode)
	}
	if n := count(t, env, `SELECT count(*) FROM peers WHERE peer_id = ? AND disabled = 1 AND archived_at > '2026-11-01T00:00:00.000Z'`, peer); n != 1 {
		t.Fatal("the row was not repaired")
	}
	// A peer that is archived and disabled stays as it is.
	audits := count(t, env, `SELECT count(*) FROM audit WHERE action = 'peer_archive'`)
	if err := env.Hub.SetPeerArchived(ctx, peer, true); err != nil {
		t.Fatal(err)
	}
	if n := count(t, env, `SELECT count(*) FROM audit WHERE action = 'peer_archive'`); n != audits || audits != 1 {
		t.Fatalf("peer_archive audits = %d, then %d; want 1 and 1", audits, n)
	}
}

// Unarchive revives no credential, also none that the peer got while an older hub
// had it archived and enabled at once, whether or not it was disabled since.
func TestUnarchiveEndsAccessGotWhileArchived(t *testing.T) {
	for name, disabled := range map[string]bool{"still enabled": false, "disabled since": true} {
		t.Run(name, func(t *testing.T) {
			env, _, _ := provisionSetup(t, 2, 60)
			ctx := context.Background()
			peer, secret := env.NewPeer("session", "archived and enabled")
			archiveExec(t, env, `UPDATE peers SET archived_at = '2026-11-01T00:00:00.000Z' WHERE peer_id = ?`, peer)
			if disabled {
				if err := env.Hub.SetPeerDisabled(ctx, peer, true); err != nil {
					t.Fatal(err)
				}
			}
			if err := env.Hub.SetPeerArchived(ctx, peer, false); err != nil {
				t.Fatal(err)
			}
			// It left the directory once, by the disable or by the unarchive.
			provisionDirectoryEvent(t, env, env.OperatorPeer, peer, "removed", 1)
			if err := env.Hub.SetPeerDisabled(ctx, peer, false); err != nil {
				t.Fatal(err)
			}
			if resp, _ := env.Do(secret, "GET", "/v1/peers/me", nil); resp.StatusCode != 401 {
				t.Fatalf("the credential works again after unarchive and enable: %d", resp.StatusCode)
			}
		})
	}
}

// The date a peer was added survives an archive, and one that is unknown is null
// rather than an empty string.
func TestUnarchiveKeepsEnrolledAt(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	peer, _ := env.NewPeer("session", "comes back")
	enrolledAt := func() *string {
		t.Helper()
		dir, err := env.Hub.Directory(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range dir {
			if e.PeerID == peer {
				return e.EnrolledAt
			}
		}
		t.Fatal("the peer is not in the directory")
		return nil
	}
	before := enrolledAt()
	env.Now.Advance(time.Hour)
	for _, step := range []func() error{
		func() error { return env.Hub.SetPeerArchived(ctx, peer, true) },
		func() error { return env.Hub.SetPeerArchived(ctx, peer, false) },
		func() error { return env.Hub.SetPeerDisabled(ctx, peer, false) },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	if after := enrolledAt(); before == nil || after == nil || *after != *before {
		t.Fatalf("enrolled_at = %v after unarchive, want %v", after, before)
	}
	archiveExec(t, env, `UPDATE peers SET enrolled_at = '' WHERE peer_id = ?`, peer)
	if at := enrolledAt(); at != nil {
		t.Fatalf("an unknown enrolled_at = %q, want null", *at)
	}
}

// A principal undoes its own stop of a peer it created, and no other. Whoever
// stopped the peer is the one whose stop came last, except that a principal's
// disable does not take over the operator's.
func TestOperatorStopIsFinalForPrincipal(t *testing.T) {
	ctx := context.Background()
	type act func(*testing.T, *testhub.Env, auth.Caller, string)
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	own := func(disabled bool) act {
		return func(t *testing.T, env *testhub.Env, c auth.Caller, peer string) {
			t.Helper()
			_, err := env.Hub.SetOwnPeerDisabled(ctx, c, peer, disabled)
			must(t, err)
		}
	}
	operator := func(disabled bool) act {
		return func(t *testing.T, env *testhub.Env, _ auth.Caller, peer string) {
			t.Helper()
			must(t, env.Hub.SetPeerDisabled(ctx, peer, disabled))
		}
	}
	archive := func(archived bool) act {
		return func(t *testing.T, env *testhub.Env, _ auth.Caller, peer string) {
			t.Helper()
			must(t, env.Hub.SetPeerArchived(ctx, peer, archived))
		}
	}
	sweep := func(t *testing.T, env *testhub.Env, _ auth.Caller, peer string) {
		t.Helper()
		old := envelope.FormatTime(env.Now.Now().Add(-72 * time.Hour))
		archiveExec(t, env, `UPDATE peers SET kind='session', last_seen=?1, enrolled_at=?1 WHERE peer_id=?2`, old, peer)
		if n, err := env.Hub.ArchiveIdlePeers(ctx, env.Now.Now()); err != nil || n != 1 {
			t.Fatalf("sweep=%d %v", n, err)
		}
	}
	unknown := func(t *testing.T, env *testhub.Env, _ auth.Caller, peer string) {
		t.Helper()
		archiveExec(t, env, `UPDATE peers SET disabled=1, disabled_by=NULL WHERE peer_id=?`, peer)
	}
	// What a hub from before disabled_by writes, whoever asks it: after a rollback
	// it runs on this database.
	older := func(sql string) act {
		return func(t *testing.T, env *testhub.Env, _ auth.Caller, peer string) {
			t.Helper()
			archiveExec(t, env, sql, peer)
		}
	}
	olderDisable, olderEnable := older(`UPDATE peers SET disabled = 1 WHERE peer_id = ?`), older(`UPDATE peers SET disabled = 0 WHERE peer_id = ?`)
	olderArchive := older(`UPDATE peers SET archived_at='2026-11-01T00:00:00.000Z', disabled=1 WHERE peer_id=?`)
	olderUnarchive := older(`UPDATE peers SET archived_at=NULL, disabled=1, enrolled_at='',unarchived_at='2026-11-01T00:00:00.000Z' WHERE peer_id=?`)
	for name, tc := range map[string]struct {
		acts    []act
		refused bool
	}{
		"its own, again after its enable":         {acts: []act{own(true), own(false), own(true)}},
		"its own, after an older hub's enable":    {acts: []act{own(true), olderEnable, own(true)}},
		"its own, older hub enables, disables":    {acts: []act{own(true), olderEnable, olderDisable}, refused: true},
		"its own, older hub archives":             {acts: []act{own(true), olderArchive, archive(false)}, refused: true},
		"its own, older hub archives, unarchives": {acts: []act{own(true), olderArchive, olderUnarchive}, refused: true},
		"operator, older hub enables, disables":   {acts: []act{operator(true), olderEnable, olderDisable}, refused: true},
		"its own stop":                            {acts: []act{own(true)}},
		"its own stop, twice":                     {acts: []act{own(true), own(true)}},
		"its own after the operator's":            {acts: []act{operator(true), operator(false), own(true)}},
		"operator":                                {acts: []act{operator(true)}, refused: true},
		"operator, then its own":                  {acts: []act{operator(true), own(true)}, refused: true},
		"its own, then the operator":              {acts: []act{own(true), operator(true)}, refused: true},
		"archived and unarchived":                 {acts: []act{archive(true), archive(false)}, refused: true},
		"its own, archived, unarchived":           {acts: []act{own(true), archive(true), archive(false)}, refused: true},
		"archived by the sweep":                   {acts: []act{sweep, archive(false)}, refused: true},
		"disabled before it was recorded":         {acts: []act{unknown}, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			env, c, _ := provisionSetup(t, 2, 60)
			peer := createProvisioned(t, env, c, "stopped").Peer.PeerID
			for _, act := range tc.acts {
				act(t, env, c, peer)
			}
			r, err := env.Hub.SetOwnPeerDisabled(ctx, c, peer, false)
			if !tc.refused {
				if err != nil || r.Disabled {
					t.Fatalf("enable = %+v, %v", r, err)
				}
				if n := count(t, env, `SELECT count(*) FROM peers WHERE peer_id = ? AND disabled = 0 AND disabled_by IS NULL`, peer); n != 1 {
					t.Fatal("an enabled peer still names who stopped it")
				}
				return
			}
			e := provisionError(t, err, 403, "operator_disabled")
			if len(e.Details) != 1 || e.Details["peer_id"] != peer {
				t.Fatalf("details = %v, want peer_id alone", e.Details)
			}
			provisionAudit(t, env, "peer_patch_refused", c.PrincipalID, "operator_disabled", 1)
			if n := count(t, env, `SELECT count(*) FROM peers WHERE peer_id = ? AND disabled = 1`, peer); n != 1 {
				t.Fatal("the refused enable changed the peer")
			}
			// The operator's enable hands the peer back to its principal.
			operator(false)(t, env, c, peer)
			own(true)(t, env, c, peer)
			own(false)(t, env, c, peer)
		})
	}
}

// The refusal does not depend on the peer cap: a full principal learns who has to
// act, not that it should disable another peer.
func TestOperatorStopBeforePeerCap(t *testing.T) {
	env, c, _ := provisionSetup(t, 1, 60)
	ctx := context.Background()
	peer := createProvisioned(t, env, c, "stopped").Peer.PeerID
	if err := env.Hub.SetPeerDisabled(ctx, peer, true); err != nil {
		t.Fatal(err)
	}
	createProvisioned(t, env, c, "replacement")
	_, err := env.Hub.SetOwnPeerDisabled(ctx, c, peer, false)
	provisionError(t, err, 403, "operator_disabled")
}

// The operator's disable of a peer its principal had stopped changes only whose
// stop it is. That is audited once, and the directory hears nothing new.
func TestOperatorTakesOverPrincipalStop(t *testing.T) {
	env, c, _ := provisionSetup(t, 2, 60)
	ctx := context.Background()
	peer := createProvisioned(t, env, c, "stopped").Peer.PeerID
	if _, err := env.Hub.SetOwnPeerDisabled(ctx, c, peer, true); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := env.Hub.SetPeerDisabled(ctx, peer, true); err != nil {
			t.Fatal(err)
		}
	}
	for _, actor := range []string{c.PrincipalID, "operator"} {
		if n := count(t, env, `SELECT count(*) FROM audit WHERE action = 'peer_disable' AND actor = ? AND target_ids = json_array(?)`, actor, peer); n != 1 {
			t.Errorf("peer_disable audits by %s = %d, want 1", actor, n)
		}
	}
	provisionDirectoryEvent(t, env, env.OperatorPeer, peer, "removed", 1)
}

// A quiet peer whose push route works is not idle: its messages still arrive. A
// route that stopped working, or was never proven, does not keep a dead peer.
func TestIdleSweepSparesWorkingRoute(t *testing.T) {
	ctx := context.Background()
	const day = 24 * time.Hour
	type push struct {
		ago     time.Duration
		outcome string
	}
	for name, tc := range map[string]struct {
		owner    string        // "peer", "principal" or "other"
		verified time.Duration // how long ago; negative for never
		pushes   []push
		want     int // peers archived
	}{
		"verified lately, no push yet":       {owner: "peer", verified: day},
		"verified long ago, no push":         {owner: "peer", verified: 9 * day, want: 1},
		"never verified":                     {owner: "peer", verified: -1, want: 1},
		"accepted a push lately":             {owner: "peer", verified: 9 * day, pushes: []push{{3 * day, "fail"}, {day, "ok"}}},
		"the principal's route works":        {owner: "principal", verified: 9 * day, pushes: []push{{day, "ok"}}},
		"another peer's route works":         {owner: "other", verified: 9 * day, pushes: []push{{day, "ok"}}, want: 1},
		"accepted long ago":                  {owner: "peer", verified: 9 * day, pushes: []push{{3 * day, "ok"}}, want: 1},
		"accepted long ago, failing since":   {owner: "peer", verified: 9 * day, pushes: []push{{3 * day, "ok"}, {day, "fail"}}, want: 1},
		"verified lately, failing since":     {owner: "peer", verified: day, pushes: []push{{time.Hour, "refused"}}, want: 1},
		"failed, then verified at a new URL": {owner: "peer", verified: day, pushes: []push{{3 * day, "fail"}, {2 * day, "fail"}}},
		"accepted at exactly the idle time":  {owner: "peer", verified: 9 * day, pushes: []push{{2 * day, "ok"}}},
		"accepted just before the idle time": {owner: "peer", verified: 9 * day, pushes: []push{{2*day + time.Millisecond, "ok"}}, want: 1},
	} {
		t.Run(name, func(t *testing.T) {
			env := testhub.Start(t)
			now := env.Now.Now()
			at := func(ago time.Duration) string { return envelope.FormatTime(now.Add(-ago)) }
			peer, _ := env.NewPeer("session", "quiet")
			owner, kind := peer, tc.owner
			switch tc.owner {
			case "principal":
				var err error
				if owner, err = env.Hub.PeerPrincipal(ctx, peer); err != nil {
					t.Fatal(err)
				}
			case "other":
				owner, _ = env.NewPeer("dot", "other")
				kind = "peer"
			}
			route, _, err := env.Hub.AddRoute(ctx, kind, owner, env.URL)
			if err != nil {
				t.Fatal(err)
			}
			if tc.verified >= 0 {
				archiveExec(t, env, `UPDATE routes SET verified_at=? WHERE route_id=?`, at(tc.verified), route)
			}
			for _, p := range tc.pushes {
				archiveExec(t, env, `INSERT INTO route_attempts(route_id,delivery_id,at,outcome,error_class,body_bytes,latency_ms)
					VALUES(?1,'dly_x',?2,?3,CASE WHEN ?3!='ok' THEN 'http_5xx' END,1,1)`, route, at(p.ago), p.outcome)
			}
			archiveExec(t, env, `UPDATE peers SET last_seen=?1,enrolled_at=?1 WHERE peer_id=?2`, at(5*day), peer)
			if n, err := env.Hub.ArchiveIdlePeers(ctx, now); err != nil || n != tc.want {
				t.Fatalf("archived %d, %v; want %d", n, err, tc.want)
			}
		})
	}
}

// Peers that their route protects do not use up the sweep's 200 changes.
func TestIdleSweepLimitCountsArchivedPeers(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	now := env.Now.Now()
	peer, _ := env.NewPeer("session", "protected")
	prn, err := env.Hub.PeerPrincipal(ctx, peer)
	if err != nil {
		t.Fatal(err)
	}
	route, _, err := env.Hub.AddRoute(ctx, "principal", prn, env.URL)
	if err != nil {
		t.Fatal(err)
	}
	archiveExec(t, env, `UPDATE routes SET verified_at=? WHERE route_id=?`, envelope.FormatTime(now), route)
	other, _ := env.NewPrincipal("idle")
	old := envelope.FormatTime(now.Add(-5 * 24 * time.Hour))
	// The protected peers sort first.
	for prefix, owner := range map[string]string{"peer_0a": prn, "peer_0b": other} {
		archiveExec(t, env, `WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM c WHERE n<201)
			INSERT INTO peers(peer_id,prn_id,name,kind,enrolled_at) SELECT printf('%s%03d',?1,n),?2,?1||n,'session',?3 FROM c`, prefix, owner, old)
	}
	for _, want := range []int{200, 1, 0} {
		if n, err := env.Hub.ArchiveIdlePeers(ctx, now); err != nil || n != want {
			t.Fatalf("archived %d, %v; want %d", n, err, want)
		}
	}
	if n := archiveCount(t, env, `SELECT count(*) FROM peers WHERE prn_id=? AND archived_at IS NOT NULL`, prn); n != 0 {
		t.Fatalf("%d protected peers were archived", n)
	}
}

// A route's newest accepted push survives the 7-day and 1,000-row prunes in
// InsertRouteAttempt so ArchiveIdlePeers spares peers on a working principal
// route up to agents.auto_archive_after, without letting an accepted push from
// before a URL change and re-verification count or falsifying RouteStats.
func TestIdleSweepSparesWorkingRoutePastPrune(t *testing.T) {
	ctx := context.Background()
	const day = 24 * time.Hour
	failClass := "http_5xx"
	status503 := 503

	setAutoArchiveAfter := func(t *testing.T, env *testhub.Env, d time.Duration) {
		t.Helper()
		runtimePatch(t, env.Hub, map[string]prefs.Value{"agents.auto_archive_after": prefs.Duration(int64(d / time.Second))})
	}

	setup := func(t *testing.T, autoAfter, verifiedAgo time.Duration) (*testhub.Env, string, string, string, time.Time) {
		t.Helper()
		env := testhub.Start(t)
		now := env.Now.Now()
		setAutoArchiveAfter(t, env, autoAfter)
		prn, _ := env.NewPrincipal("shared")
		peerA, enrolTok, err := env.Hub.AddPeer(ctx, "session", "quiet-a", prn)
		if err != nil {
			t.Fatal(err)
		}
		_, secretA, err := env.Hub.Auth.Enrol(ctx, enrolTok)
		if err != nil {
			t.Fatal(err)
		}
		route, _, err := env.Hub.AddRoute(ctx, "principal", prn, env.URL)
		if err != nil {
			t.Fatal(err)
		}
		archiveExec(t, env, `UPDATE routes SET verified_at=? WHERE route_id=?`, envelope.FormatTime(now.Add(-verifiedAgo)), route)
		archiveExec(t, env, `UPDATE peers SET last_seen=?1,enrolled_at=?1 WHERE peer_id=?2`, envelope.FormatTime(now.Add(-35*day)), peerA)
		return env, route, peerA, secretA, now
	}

	t.Run("older than 7 days", func(t *testing.T) {
		env, route, _, secretA, now := setup(t, 30*day, 40*day)
		if err := store.InsertRouteAttempt(ctx, env.Hub.DB, store.RouteAttemptInsert{
			RouteID: route, DeliveryID: "dly_ok", At: envelope.FormatTime(now.Add(-10 * day)), Outcome: "ok",
		}, now.Add(-10*day)); err != nil {
			t.Fatal(err)
		}
		if err := store.InsertRouteAttempt(ctx, env.Hub.DB, store.RouteAttemptInsert{
			RouteID: route, DeliveryID: "dly_fail", At: envelope.FormatTime(now.Add(-day)),
			Outcome: "fail", HTTPStatus: &status503, ErrorClass: &failClass,
		}, now.Add(-day)); err != nil {
			t.Fatal(err)
		}
		if n, err := env.Hub.ArchiveIdlePeers(ctx, now); err != nil || n != 0 {
			t.Fatalf("archived %d, %v; want 0", n, err)
		}
		if resp, body := env.Do(secretA, http.MethodGet, "/v1/peers/me", nil); resp.StatusCode != http.StatusOK {
			t.Fatalf("peerA auth after sweep: %d %s", resp.StatusCode, body)
		}
		// RouteStats still reports only the in-window failure.
		opCaller, err := env.Hub.Auth.Resolve(ctx, env.OperatorSecret)
		if err != nil {
			t.Fatal(err)
		}
		stats, err := env.Hub.RouteStats(ctx, opCaller, route)
		if err != nil {
			t.Fatal(err)
		}
		if len(stats.Routes) != 1 || stats.Routes[0].Requests != 1 || stats.Routes[0].OK != 0 || stats.Routes[0].Fail != 1 {
			t.Fatalf("RouteStats = %+v, want 1 fail in 168h window", stats.Routes)
		}
	})

	t.Run("more than 1000 later failures", func(t *testing.T) {
		env, route, _, secretA, now := setup(t, 30*day, 40*day)
		if err := store.InsertRouteAttempt(ctx, env.Hub.DB, store.RouteAttemptInsert{
			RouteID: route, DeliveryID: "dly_ok", At: envelope.FormatTime(now.Add(-2 * day)), Outcome: "ok",
		}, now.Add(-2*day)); err != nil {
			t.Fatal(err)
		}
		// Seed 1,005 failures then run one real InsertRouteAttempt to trigger prune.
		archiveExec(t, env, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<1005)
			INSERT INTO route_attempts(route_id,delivery_id,at,outcome,http_status,error_class,body_bytes,latency_ms)
			SELECT ?,'dly_f'||i,?,'fail',503,'http_5xx',1,1 FROM n`, route, envelope.FormatTime(now.Add(-day)))
		if err := store.InsertRouteAttempt(ctx, env.Hub.DB, store.RouteAttemptInsert{
			RouteID: route, DeliveryID: "dly_flast", At: envelope.FormatTime(now.Add(-time.Hour)),
			Outcome: "fail", HTTPStatus: &status503, ErrorClass: &failClass,
		}, now.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		if n, err := env.Hub.ArchiveIdlePeers(ctx, now); err != nil || n != 0 {
			t.Fatalf("archived %d, %v; want 0", n, err)
		}
		if resp, body := env.Do(secretA, http.MethodGet, "/v1/peers/me", nil); resp.StatusCode != http.StatusOK {
			t.Fatalf("peerA auth after sweep: %d %s", resp.StatusCode, body)
		}
		opCaller, err := env.Hub.Auth.Resolve(ctx, env.OperatorSecret)
		if err != nil {
			t.Fatal(err)
		}
		stats, err := env.Hub.RouteStats(ctx, opCaller, route)
		if err != nil {
			t.Fatal(err)
		}
		if len(stats.Routes) != 1 || stats.Routes[0].Requests != 1000 || stats.Routes[0].OK != 0 || stats.Routes[0].Fail != 1000 {
			t.Fatalf("RouteStats = %+v, want 1000 fails (capped sample)", stats.Routes)
		}
	})

	t.Run("url changed and verified again", func(t *testing.T) {
		env, route, _, _, now := setup(t, 30*day, 40*day)
		// Accepted push 10 days ago, then URL changed and re-verified 5 days ago, then a failure 1 day ago.
		if err := store.InsertRouteAttempt(ctx, env.Hub.DB, store.RouteAttemptInsert{
			RouteID: route, DeliveryID: "dly_old_ok", At: envelope.FormatTime(now.Add(-10 * day)), Outcome: "ok",
		}, now.Add(-10*day)); err != nil {
			t.Fatal(err)
		}
		newURL := env.URL + "/moved"
		if err := env.Hub.UpdateRoute(ctx, route, hub.RouteUpdate{URL: &newURL}); err != nil {
			t.Fatal(err)
		}
		archiveExec(t, env, `UPDATE routes SET verified_at=? WHERE route_id=?`, envelope.FormatTime(now.Add(-5*day)), route)
		if err := store.InsertRouteAttempt(ctx, env.Hub.DB, store.RouteAttemptInsert{
			RouteID: route, DeliveryID: "dly_fail", At: envelope.FormatTime(now.Add(-day)),
			Outcome: "fail", HTTPStatus: &status503, ErrorClass: &failClass,
		}, now.Add(-day)); err != nil {
			t.Fatal(err)
		}
		// The old accepted push is still in route_attempts, but came before re-verification so does not count.
		if n := archiveCount(t, env, `SELECT count(*) FROM route_attempts WHERE route_id=? AND delivery_id='dly_old_ok'`, route); n != 1 {
			t.Fatalf("preserved old ok rows = %d, want 1", n)
		}
		if n, err := env.Hub.ArchiveIdlePeers(ctx, now); err != nil || n != 1 {
			t.Fatalf("archived %d, %v; want 1", n, err)
		}
	})
}

// Archiving an already archived, disabled peer runs endPeerAccessTx to clear
// any leftover OAuth login, credentials, unspent codes or bearer subscriptions
// from an older hub, audits when something was ended, leaves archived_at,
// disabled_by and the directory unchanged, writes nothing when nothing was
// left to end, and leaves link refused for a disabled peer. The idle sweep
// writes nothing for already-archived peers.
func TestArchiveAgainOnArchivedDisabledPeerEndsLeftoverAccess(t *testing.T) {
	ctx := context.Background()
	const archivedAt = "2026-11-01T00:00:00.000Z"

	dirEvents := func(t *testing.T, env *testhub.Env) int {
		t.Helper()
		return count(t, env, `SELECT count(*) FROM events WHERE type = 'directory_updated'`)
	}
	assertPeerUnchanged := func(t *testing.T, env *testhub.Env, peer, wantDisabledBy string) {
		t.Helper()
		var gotArchived, gotDisabledBy string
		var disabled int
		if err := env.Hub.DB.QueryRow(`SELECT coalesce(archived_at,''), disabled, coalesce(disabled_by,'') FROM peers WHERE peer_id = ?`, peer).
			Scan(&gotArchived, &disabled, &gotDisabledBy); err != nil {
			t.Fatal(err)
		}
		if gotArchived != archivedAt || disabled != 1 || gotDisabledBy != wantDisabledBy {
			t.Fatalf("peer = (archived_at=%q disabled=%d disabled_by=%q), want (%q, 1, %q)",
				gotArchived, disabled, gotDisabledBy, archivedAt, wantDisabledBy)
		}
	}

	t.Run("oauth login", func(t *testing.T) {
		env := testhub.Start(t)
		now := env.Now.Now()
		prn, _ := env.NewPrincipal("oauth-owner")
		peer, _, err := env.Hub.AddPeer(ctx, "dot", "stuck-dot", prn)
		if err != nil {
			t.Fatal(err)
		}
		// Simulate migration 0043 leaving an archived+disabled dot peer with a live OAuth login.
		archiveExec(t, env, `UPDATE peers SET archived_at=?, disabled=1, disabled_by='operator', enrolled_at=? WHERE peer_id=?`,
			archivedAt, "2026-10-01T00:00:00.000Z", peer)
		exp := envelope.FormatTime(now.Add(time.Hour))
		created := envelope.FormatTime(now.Add(-time.Hour))
		archiveExec(t, env, `INSERT INTO oauth_principals(prn_id, subject, peer_id, created_at) VALUES (?, 'sub-stuck', ?, ?)`, prn, peer, created)
		archiveExec(t, env, `INSERT INTO oauth_tokens(token_hash, kind, client_id, principal_id, scope, resource, expires_at, created_at) VALUES
			('hash-acc', 'access', 'cli-1', ?, 'vecnet', 'https://hub.example/mcp', ?, ?),
			('hash-ref', 'refresh', 'cli-1', ?, 'vecnet', 'https://hub.example/mcp', ?, ?)`,
			prn, exp, created, prn, exp, created)
		archiveExec(t, env, `INSERT INTO oauth_codes(code_hash, client_id, redirect_uri, scope, code_challenge, resource, principal_id, expires_at) VALUES
			('hash-code', 'cli-1', 'https://client.example/cb', 'vecnet', 'chal', 'https://hub.example/mcp', ?, ?)`, prn, exp)

		// Link stays refused for a disabled peer.
		if _, err := env.Hub.DotLink(ctx, peer); err == nil {
			t.Fatal("DotLink unexpectedly succeeded on disabled peer")
		} else {
			provisionError(t, err, http.StatusUnprocessableEntity, "invalid_value")
		}

		// Idle sweep must write nothing for already-archived peers (even with all kinds enabled).
		runtimePatch(t, env.Hub, map[string]prefs.Value{"agents.auto_archive_all_kinds": prefs.Bool(true)})
		auditsBefore := count(t, env, `SELECT count(*) FROM audit`)
		if n, err := env.Hub.ArchiveIdlePeers(ctx, now); err != nil || n != 0 {
			t.Fatalf("ArchiveIdlePeers = %d, %v; want 0", n, err)
		}
		if got := count(t, env, `SELECT count(*) FROM audit`); got != auditsBefore {
			t.Fatalf("ArchiveIdlePeers wrote %d audit rows for already-archived peer", got-auditsBefore)
		}
		if n := count(t, env, `SELECT count(*) FROM oauth_principals WHERE peer_id = ?`, peer); n != 1 {
			t.Fatalf("ArchiveIdlePeers unbound already-archived peer's OAuth login")
		}

		// Archiving again ends the leftover OAuth login without altering archived_at, disabled_by or directory.
		dirBefore := dirEvents(t, env)
		env.Now.Advance(2 * time.Hour)
		if err := env.Hub.SetPeerArchived(ctx, peer, true); err != nil {
			t.Fatalf("SetPeerArchived(true): %v", err)
		}
		if n := count(t, env, `SELECT count(*) FROM oauth_principals WHERE peer_id = ?`, peer); n != 0 {
			t.Fatalf("oauth_principals still bound after archive again: %d", n)
		}
		if n := count(t, env, `SELECT count(*) FROM oauth_tokens WHERE principal_id = ? AND revoked_at IS NULL`, prn); n != 0 {
			t.Fatalf("oauth_tokens still live after archive again: %d", n)
		}
		if n := count(t, env, `SELECT count(*) FROM oauth_codes WHERE principal_id = ? AND used_at IS NULL`, prn); n != 0 {
			t.Fatalf("oauth_codes still unspent after archive again: %d", n)
		}
		assertPeerUnchanged(t, env, peer, "operator")
		if got := dirEvents(t, env); got != dirBefore {
			t.Fatalf("directory_updated events changed from %d to %d", dirBefore, got)
		}
		if n := count(t, env, `SELECT count(*) FROM audit WHERE action = 'oauth_principal_retire' AND target_ids LIKE ?`, "%"+peer+"%"); n != 1 {
			t.Fatalf("oauth_principal_retire audits = %d, want 1", n)
		}
		if n := count(t, env, `SELECT count(*) FROM audit WHERE actor = 'operator' AND action = 'peer_archive' AND target_ids LIKE ?`, "%"+peer+"%"); n != 1 {
			t.Fatalf("peer_archive audits = %d, want 1", n)
		}

		// Archiving a third time has nothing left to end and writes nothing.
		auditsAfter := count(t, env, `SELECT count(*) FROM audit`)
		if err := env.Hub.SetPeerArchived(ctx, peer, true); err != nil {
			t.Fatalf("third SetPeerArchived(true): %v", err)
		}
		if got := count(t, env, `SELECT count(*) FROM audit`); got != auditsAfter {
			t.Fatalf("archive with nothing left to end wrote %d audit rows", got-auditsAfter)
		}
		assertPeerUnchanged(t, env, peer, "operator")
		if got := dirEvents(t, env); got != dirBefore {
			t.Fatalf("directory_updated events changed on no-op archive: %d -> %d", dirBefore, got)
		}
	})

	t.Run("bearer, enrol token and subscription", func(t *testing.T) {
		env := testhub.Start(t)
		now := env.Now.Now()
		prn, _ := env.NewPrincipal("owner")
		peer, enrolTok, err := env.Hub.AddPeer(ctx, "session", "stuck-session", prn)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := env.Hub.Auth.Enrol(ctx, enrolTok); err != nil {
			t.Fatal(err)
		}
		// Add an unspent enrol token and an unpaused bearer subscription, then mark peer archived+disabled.
		archiveExec(t, env, `INSERT INTO enrol_tokens(token_hash, peer_id, expires_at) VALUES ('hash-enrol', ?, ?)`,
			peer, envelope.FormatTime(now.Add(time.Hour)))
		nowS := envelope.FormatTime(now)
		archiveExec(t, env, `INSERT INTO event_subscriptions(sub_id,principal_kind,principal_id,peer_id,name,arguments,url,secret_enc,cursor_epoch,cursor_seq,types,expires_at,verified_at,created_at,updated_at)
			VALUES('sub_stuck','vecnet',?,?,'vecnet.message','{}','https://example.test/cb','enc',1,0,'["delivery"]',?,?,?,?)`,
			peer, peer, envelope.FormatTime(now.Add(time.Hour)), nowS, nowS, nowS)
		archiveExec(t, env, `UPDATE peers SET archived_at=?, disabled=1, disabled_by=?, enrolled_at=? WHERE peer_id=?`,
			archivedAt, prn, "2026-10-01T00:00:00.000Z", peer)

		// Idle sweep must leave already-archived peers alone.
		auditsBefore := count(t, env, `SELECT count(*) FROM audit`)
		if n, err := env.Hub.ArchiveIdlePeers(ctx, now); err != nil || n != 0 {
			t.Fatalf("ArchiveIdlePeers = %d, %v; want 0", n, err)
		}
		if got := count(t, env, `SELECT count(*) FROM audit`); got != auditsBefore {
			t.Fatalf("ArchiveIdlePeers wrote %d audit rows", got-auditsBefore)
		}

		dirBefore := dirEvents(t, env)
		if err := env.Hub.SetPeerArchived(ctx, peer, true); err != nil {
			t.Fatalf("SetPeerArchived(true): %v", err)
		}
		if n := count(t, env, `SELECT count(*) FROM credentials WHERE subject_id = ? AND revoked_at IS NULL`, peer); n != 0 {
			t.Fatalf("live credentials remaining = %d, want 0", n)
		}
		if n := count(t, env, `SELECT count(*) FROM enrol_tokens WHERE peer_id = ? AND used_at IS NULL`, peer); n != 0 {
			t.Fatalf("unspent enrol_tokens remaining = %d, want 0", n)
		}
		if n := count(t, env, `SELECT count(*) FROM event_subscriptions WHERE sub_id = 'sub_stuck' AND paused_reason = 'credential_rotated'`); n != 1 {
			t.Fatalf("bearer subscription was not paused as credential_rotated")
		}
		assertPeerUnchanged(t, env, peer, prn)
		if got := dirEvents(t, env); got != dirBefore {
			t.Fatalf("directory_updated events changed from %d to %d", dirBefore, got)
		}
		if n := count(t, env, `SELECT count(*) FROM audit WHERE actor = 'operator' AND action = 'peer_archive' AND target_ids LIKE ?`, "%"+peer+"%"); n != 1 {
			t.Fatalf("peer_archive audits = %d, want 1", n)
		}

		// Calling archive again writes nothing once everything is ended.
		auditsAfter := count(t, env, `SELECT count(*) FROM audit`)
		if err := env.Hub.SetPeerArchived(ctx, peer, true); err != nil {
			t.Fatal(err)
		}
		if got := count(t, env, `SELECT count(*) FROM audit`); got != auditsAfter {
			t.Fatalf("second archive wrote %d audit rows", got-auditsAfter)
		}
	})

	t.Run("dot link code only", func(t *testing.T) {
		env := testhub.Start(t)
		peer, _ := env.NewPeer("dot", "stuck-link")
		archiveExec(t, env, `UPDATE peers SET archived_at=?, disabled=1, disabled_by='operator' WHERE peer_id=?`, archivedAt, peer)
		archiveExec(t, env, `INSERT INTO dot_links(code_hash, peer_id, expires_at) VALUES ('hash-link', ?, ?)`,
			peer, envelope.FormatTime(env.Now.Now().Add(time.Hour)))
		dirBefore := dirEvents(t, env)
		if err := env.Hub.SetPeerArchived(ctx, peer, true); err != nil {
			t.Fatal(err)
		}
		if n := count(t, env, `SELECT count(*) FROM dot_links WHERE peer_id = ? AND used_at IS NULL`, peer); n != 0 {
			t.Fatalf("unspent dot_links remaining = %d, want 0", n)
		}
		assertPeerUnchanged(t, env, peer, "operator")
		if got := dirEvents(t, env); got != dirBefore {
			t.Fatalf("directory_updated events changed from %d to %d", dirBefore, got)
		}
		if n := count(t, env, `SELECT count(*) FROM audit WHERE actor = 'operator' AND action = 'peer_archive' AND target_ids LIKE ?`, "%"+peer+"%"); n != 1 {
			t.Fatalf("peer_archive audits = %d, want 1", n)
		}
		auditsAfter := count(t, env, `SELECT count(*) FROM audit`)
		if err := env.Hub.SetPeerArchived(ctx, peer, true); err != nil {
			t.Fatal(err)
		}
		if got := count(t, env, `SELECT count(*) FROM audit`); got != auditsAfter {
			t.Fatalf("no-op archive wrote %d audit rows", got-auditsAfter)
		}
	})
}
