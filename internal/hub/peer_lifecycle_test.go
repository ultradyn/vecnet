package hub_test

import (
	"context"
	"strings"
	"testing"
	"time"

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
