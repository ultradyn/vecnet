package events_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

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
