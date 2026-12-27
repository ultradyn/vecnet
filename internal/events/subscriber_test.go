package events_test

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/eventlog"
	"github.com/XertroV/vecnet/internal/events"
	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/testhub"
	"github.com/XertroV/vecnet/internal/webhook"
)

// subscriberStands enforces peer existence, enabled state and ownership for a
// principal caller on Upsert, SetCursor and MarkVerifiedAt, while Delete stays
// open so a principal can still remove subscriptions for a stopped/moved peer.
func TestPrincipalSubscriberStands(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name      string
		mutate    func(*testing.T, *testhub.Env, string)
		wantError func(*testing.T, error)
	}{
		{
			name: "disabled",
			mutate: func(t *testing.T, env *testhub.Env, peer string) {
				if err := env.Hub.SetPeerDisabled(ctx, peer, true); err != nil {
					t.Fatal(err)
				}
			},
			wantError: func(t *testing.T, err error) {
				if !errors.Is(err, hub.ErrPeerDisabled) {
					t.Fatalf("err = %v, want hub.ErrPeerDisabled", err)
				}
			},
		},
		{
			name: "archived",
			mutate: func(t *testing.T, env *testhub.Env, peer string) {
				if err := env.Hub.SetPeerArchived(ctx, peer, true); err != nil {
					t.Fatal(err)
				}
			},
			wantError: func(t *testing.T, err error) {
				if !errors.Is(err, hub.ErrPeerDisabled) {
					t.Fatalf("err = %v, want hub.ErrPeerDisabled", err)
				}
			},
		},
		{
			name: "moved",
			mutate: func(t *testing.T, env *testhub.Env, peer string) {
				other, _ := env.NewPrincipal("other")
				if err := env.Hub.MovePeer(ctx, peer, other); err != nil {
					t.Fatal(err)
				}
			},
			wantError: func(t *testing.T, err error) {
				var api *hub.APIError
				if !errors.As(err, &api) || api.Status != http.StatusForbidden || api.Code != "not_your_peer" {
					t.Fatalf("err = %v, want 403 not_your_peer", err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testhub.Start(t)
			st := events.NewStore(env.Hub)
			prn, secret := env.NewPrincipal("owner")
			peer, _, err := env.Hub.AddPeer(ctx, "grokbot", "dot", prn)
			if err != nil {
				t.Fatal(err)
			}
			caller, err := env.Hub.Auth.Resolve(ctx, secret)
			if err != nil {
				t.Fatal(err)
			}
			subCtx := events.WithSubscriber(ctx, caller)
			args := map[string]any{"peer_id": peer}
			sub, _, err := st.Upsert(subCtx, events.Subscription{
				PrincipalKind: events.KindVecnet,
				PrincipalID:   prn,
				PeerID:        peer,
				Name:          events.Name,
				URL:           "https://example.test/cb",
				Arguments:     args,
			}, webhook.NewSecret(), time.Hour, time.Time{})
			if err != nil {
				t.Fatalf("initial Upsert: %v", err)
			}

			tc.mutate(t, env, peer)

			// Upsert refuses.
			if _, _, err := st.Upsert(subCtx, events.Subscription{
				PrincipalKind: events.KindVecnet,
				PrincipalID:   prn,
				PeerID:        peer,
				Name:          events.Name,
				URL:           "https://example.test/cb2",
				Arguments:     args,
			}, webhook.NewSecret(), time.Hour, time.Time{}); err == nil {
				t.Fatalf("Upsert succeeded after %s", tc.name)
			} else {
				tc.wantError(t, err)
			}

			// SetCursor refuses.
			if err := st.SetCursor(subCtx, sub.ID, eventlog.Cursor{Epoch: env.Hub.Log.Epoch(), Seq: 1}, true); err == nil {
				t.Fatalf("SetCursor succeeded after %s", tc.name)
			} else {
				tc.wantError(t, err)
			}

			// MarkVerifiedAt refuses.
			if err := st.MarkVerifiedAt(subCtx, sub.ID, env.Now.Now()); err == nil {
				t.Fatalf("MarkVerifiedAt succeeded after %s", tc.name)
			} else {
				tc.wantError(t, err)
			}

			// Delete still succeeds while the principal's credential stands.
			if err := st.Delete(subCtx, events.KindVecnet, prn, "https://example.test/cb", events.Name, args); err != nil {
				t.Fatalf("Delete after %s: %v", tc.name, err)
			}
		})
	}

	// Missing peer on Upsert also fails with not_your_peer.
	t.Run("missing", func(t *testing.T) {
		env := testhub.Start(t)
		st := events.NewStore(env.Hub)
		prn, secret := env.NewPrincipal("owner")
		caller, err := env.Hub.Auth.Resolve(ctx, secret)
		if err != nil {
			t.Fatal(err)
		}
		subCtx := events.WithSubscriber(ctx, caller)
		_, _, err = st.Upsert(subCtx, events.Subscription{
			PrincipalKind: events.KindVecnet,
			PrincipalID:   prn,
			PeerID:        "peer_missing",
			Name:          events.Name,
			URL:           "https://example.test/cb",
			Arguments:     map[string]any{"peer_id": "peer_missing"},
		}, webhook.NewSecret(), time.Hour, time.Time{})
		var api *hub.APIError
		if !errors.As(err, &api) || api.Status != http.StatusForbidden || api.Code != "not_your_peer" {
			t.Fatalf("missing peer Upsert err = %v, want 403 not_your_peer", err)
		}
	})
}

// A subscription can be removed as soon as the write of Upsert is committed. So Upsert
// returns what it has written, and reads nothing after that.
func TestUpsertReadsBackInItsTransaction(t *testing.T) {
	ctx := context.Background()
	env := testhub.Start(t)
	st := events.NewStore(env.Hub)
	peer, _ := env.NewPeer("session", "agent")
	want := events.Subscription{
		PrincipalKind: events.KindVecnet, PrincipalID: peer, PeerID: peer, Name: events.Name,
		URL: "https://example.test/callback", Arguments: map[string]any{"peer_id": peer},
	}
	noReads := *env.Hub.DB
	closed, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	noReads.DB = closed
	st.DB = &noReads
	for _, wantNew := range []bool{true, false} {
		got, created, err := st.Upsert(ctx, want, webhook.NewSecret(), time.Hour, time.Time{})
		if err != nil || created != wantNew || got.ID == "" || got.URL != want.URL || got.PeerID != peer {
			t.Fatalf("Upsert with created %t: %+v, %t, %v", wantNew, got, created, err)
		}
	}
}

// MarkVerifiedAt, MarkVerified, SetCursor and ClearTruncated must return
// ErrNotFound once a subscription row is gone, and still return
// auth.ErrUnauthenticated when the caller's credential has ended.
func TestRemovedSubscriptionRefusesWrites(t *testing.T) {
	ctx := context.Background()
	env := testhub.Start(t)
	st := events.NewStore(env.Hub)
	prn, prnSecret := env.NewPrincipal("owner")
	peer, _, err := env.Hub.AddPeer(ctx, "grokbot", "dot", prn)
	if err != nil {
		t.Fatal(err)
	}
	caller, err := env.Hub.Auth.Resolve(ctx, prnSecret)
	if err != nil {
		t.Fatal(err)
	}
	subCtx := events.WithSubscriber(ctx, caller)
	sub, _, err := st.Upsert(subCtx, events.Subscription{
		PrincipalKind: events.KindVecnet,
		PrincipalID:   prn,
		PeerID:        peer,
		Name:          events.Name,
		URL:           "https://example.test/removed",
		Arguments:     map[string]any{"peer_id": peer},
	}, webhook.NewSecret(), time.Hour, time.Time{})
	if err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if err := st.Remove(ctx, sub.ID); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	cur := eventlog.Cursor{Epoch: env.Hub.Log.Epoch(), Seq: 1}
	for label, callCtx := range map[string]context.Context{"with_subscriber": subCtx, "without_subscriber": ctx} {
		if err := st.MarkVerifiedAt(callCtx, sub.ID, env.Now.Now()); !errors.Is(err, events.ErrNotFound) {
			t.Errorf("%s MarkVerifiedAt err = %v, want ErrNotFound", label, err)
		}
		if err := st.MarkVerified(callCtx, sub.ID); !errors.Is(err, events.ErrNotFound) {
			t.Errorf("%s MarkVerified err = %v, want ErrNotFound", label, err)
		}
		if err := st.SetCursor(callCtx, sub.ID, cur, true); !errors.Is(err, events.ErrNotFound) {
			t.Errorf("%s SetCursor err = %v, want ErrNotFound", label, err)
		}
		if err := st.ClearTruncated(callCtx, sub.ID); !errors.Is(err, events.ErrNotFound) {
			t.Errorf("%s ClearTruncated err = %v, want ErrNotFound", label, err)
		}
	}

	// Revoking the principal's credential still returns ErrUnauthenticated.
	if _, err := env.Hub.RotatePrincipal(ctx, prn); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkVerifiedAt(subCtx, sub.ID, env.Now.Now()); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Errorf("revoked principal MarkVerifiedAt err = %v, want ErrUnauthenticated", err)
	}
	if err := st.SetCursor(subCtx, sub.ID, cur, true); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Errorf("revoked principal SetCursor err = %v, want ErrUnauthenticated", err)
	}

	// Peer caller: removed sub returns ErrNotFound while enabled, and
	// ErrUnauthenticated once the peer is disabled.
	peer2, peer2Secret := env.NewPeer("session", "peer-caller")
	peerCaller, err := env.Hub.Auth.Resolve(ctx, peer2Secret)
	if err != nil {
		t.Fatal(err)
	}
	peerCtx := events.WithSubscriber(ctx, peerCaller)
	sub2, _, err := st.Upsert(peerCtx, events.Subscription{
		PrincipalKind: events.KindVecnet,
		PrincipalID:   peer2,
		PeerID:        peer2,
		Name:          events.Name,
		URL:           "https://example.test/removed-peer",
		Arguments:     map[string]any{},
	}, webhook.NewSecret(), time.Hour, time.Time{})
	if err != nil {
		t.Fatalf("peer Upsert: %v", err)
	}
	if err := st.Remove(ctx, sub2.ID); err != nil {
		t.Fatalf("Remove sub2: %v", err)
	}
	if err := st.MarkVerifiedAt(peerCtx, sub2.ID, env.Now.Now()); !errors.Is(err, events.ErrNotFound) {
		t.Errorf("peer MarkVerifiedAt err = %v, want ErrNotFound", err)
	}
	if err := st.SetCursor(peerCtx, sub2.ID, cur, true); !errors.Is(err, events.ErrNotFound) {
		t.Errorf("peer SetCursor err = %v, want ErrNotFound", err)
	}
	if err := env.Hub.SetPeerDisabled(ctx, peer2, true); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkVerifiedAt(peerCtx, sub2.ID, env.Now.Now()); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Errorf("disabled peer MarkVerifiedAt err = %v, want ErrUnauthenticated", err)
	}
	if err := st.SetCursor(peerCtx, sub2.ID, cur, true); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Errorf("disabled peer SetCursor err = %v, want ErrUnauthenticated", err)
	}
}
