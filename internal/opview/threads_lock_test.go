package opview_test

import (
	"reflect"
	"testing"

	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/opapi"
	"github.com/XertroV/vecnet/internal/opview"
	"github.com/XertroV/vecnet/internal/testhub"
)

// The writer keeps its lock for the whole test, so a view that needed the lock
// could only end in SQLITE_BUSY.
func TestThreadViewsNeedNoWriteLock(t *testing.T) {
	env := testhub.Start(t)
	_, secret := env.NewPeer("session", "sender")
	thr := threadSend(t, env, secret, "", []string{env.OperatorPeer}, nil).ThreadID
	r := opview.New(env.Hub)
	views := map[string]func() (any, error){
		"threads": func() (any, error) { return r.Threads(threadCtx, opapi.ThreadQuery{}) },
		"thread": func() (any, error) {
			return r.Thread(threadCtx, auth.Caller{Kind: "operator", PeerID: env.OperatorPeer}, thr)
		},
		"matrix": func() (any, error) { return r.Matrix(threadCtx, thr, "", 0) },
	}
	want := map[string]any{}
	for name, view := range views {
		v, err := view()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		want[name] = v
	}
	writer, err := env.Hub.DB.BeginTx(threadCtx, nil)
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
