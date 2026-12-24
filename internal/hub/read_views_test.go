package hub_test

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/testhub"
)

// The writer keeps its lock for the whole test, so a view that needed the lock
// could only end in SQLITE_BUSY.
func TestReadViewsNeedNoWriteLock(t *testing.T) {
	ctx := context.Background()
	env := testhub.Start(t)
	_, secret := env.NewPeer("session", "sender")
	member := provisionCaller(t, env, secret)
	thr := mustSend(t, env, secret, req("first", env.OperatorPeer)).ThreadID

	views := map[string]func() (any, error){
		"ListThreads": func() (any, error) {
			threads, _, err := env.Hub.ListThreads(ctx, member, "", "", "", time.Time{}, 0, "")
			return threads, err
		},
		"ThreadMessages": func() (any, error) {
			messages, _, err := env.Hub.ThreadMessages(ctx, member, thr, "", 0)
			return messages, err
		},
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
