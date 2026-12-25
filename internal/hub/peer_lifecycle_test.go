package hub_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/envelope"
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
	enable := map[string]func() error{
		"operator": func() error { return env.Hub.SetPeerDisabled(ctx, peer, false) },
		"principal": func() error {
			_, err := env.Hub.SetOwnPeerDisabled(ctx, c, peer, false)
			return err
		},
	}
	for name, call := range enable {
		e := provisionError(t, call(), 422, "invalid_value")
		if !strings.Contains(e.Message, "unarchive it first") {
			t.Errorf("%s: message = %q", name, e.Message)
		}
	}
	if n := count(t, env, `SELECT count(*) FROM peers WHERE peer_id = ? AND disabled = 1 AND archived_at IS NOT NULL`, peer); n != 1 {
		t.Fatal("the refused enable changed the peer")
	}
	// A row that an older hub left archived and enabled is refused the same way:
	// "already enabled" is no answer for it.
	archiveExec(t, env, `UPDATE peers SET disabled = 0 WHERE peer_id = ?`, peer)
	for name, call := range enable {
		if e := provisionError(t, call(), 422, "invalid_value"); !strings.Contains(e.Message, "unarchive it first") {
			t.Errorf("%s on an enabled archived row: message = %q", name, e.Message)
		}
	}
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
	for name, tc := range map[string]struct {
		acts    []act
		refused bool
	}{
		"its own stop":                    {acts: []act{own(true)}},
		"its own stop, twice":             {acts: []act{own(true), own(true)}},
		"its own after the operator's":    {acts: []act{operator(true), operator(false), own(true)}},
		"operator":                        {acts: []act{operator(true)}, refused: true},
		"operator, then its own":          {acts: []act{operator(true), own(true)}, refused: true},
		"its own, then the operator":      {acts: []act{own(true), operator(true)}, refused: true},
		"archived and unarchived":         {acts: []act{archive(true), archive(false)}, refused: true},
		"its own, archived, unarchived":   {acts: []act{own(true), archive(true), archive(false)}, refused: true},
		"archived by the sweep":           {acts: []act{sweep, archive(false)}, refused: true},
		"disabled before it was recorded": {acts: []act{unknown}, refused: true},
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
