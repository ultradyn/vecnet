package hub_test

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/onboarding"
	"github.com/XertroV/vecnet/internal/testhub"
)

// The writer keeps its lock for the whole test, so a view that needed the lock
// could only end in SQLITE_BUSY.
func TestReadViewsNeedNoWriteLock(t *testing.T) {
	ctx := context.Background()
	env := testhub.Start(t)
	op := operatorCaller(t, env)
	peer, secret := env.NewPeer("session", "sender")
	member := provisionCaller(t, env, secret)
	thr := mustSend(t, env, secret, req("first", env.OperatorPeer)).ThreadID
	if _, err := env.Hub.CreateGroup(ctx, member, "", []string{env.OperatorPeer}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.Hub.CreateTeam(ctx, op, "team", []string{peer}); err != nil {
		t.Fatal(err)
	}
	onboard := onboardReq("session", "onboarded", map[string]any{"name": "Onboarded", "enrol_ttl_seconds": 604800})
	mustOnboard(t, env, op, onboard)
	normalized, err := onboarding.Normalize(onboard)
	if err != nil {
		t.Fatal(err)
	}

	views := map[string]func() (any, error){
		"ListThreads": func() (any, error) {
			threads, _, err := env.Hub.ListThreads(ctx, member, "", "", "", time.Time{}, 0, "")
			return threads, err
		},
		"ThreadMessages": func() (any, error) {
			messages, _, err := env.Hub.ThreadMessages(ctx, member, thr, "", 0)
			return messages, err
		},
		"ListGroups":              func() (any, error) { return env.Hub.ListGroups(ctx, member) },
		"ListTeams":               func() (any, error) { return env.Hub.ListTeams(ctx, op) },
		"Principals":              func() (any, error) { return env.Hub.Principals(ctx) },
		"OnboardingStatus":        func() (any, error) { return env.Hub.OnboardingStatus(ctx, op, onboard.RequestID) },
		"OnboardingDigestMatches": func() (any, error) { return env.Hub.OnboardingDigestMatches(ctx, op, normalized) },
		"PeerPrincipal":           func() (any, error) { return env.Hub.PeerPrincipal(ctx, peer) },
		"OnboardReplay":           func() (any, error) { return env.Hub.OnboardReplay(ctx, op, normalized) },
	}
	want := map[string]any{}
	for name, view := range views {
		v, err := view()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if reflect.ValueOf(v).IsZero() || reflect.ValueOf(v).Kind() == reflect.Slice && reflect.ValueOf(v).Len() == 0 {
			t.Fatalf("%s returned nothing to compare: %+v", name, v)
		}
		want[name] = v
	}
	writer, err := env.Hub.DB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	for name, view := range views {
		t.Run(name, func(t *testing.T) {
			got, err := view()
			if err != nil {
				t.Fatalf("beside an open writer: %v", err)
			}
			if !reflect.DeepEqual(got, want[name]) {
				t.Fatalf("beside an open writer = %+v, want %+v", got, want[name])
			}
		})
	}
}
