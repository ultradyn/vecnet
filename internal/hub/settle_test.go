package hub_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/store"
)

// The outcome of an attempt may be stored for as long as the stop that cut it
// off has time, less a moment to finish the last write.
func TestSettleContextEndsWithTheStop(t *testing.T) {
	for name, tc := range map[string]struct {
		cause func() error
		want  time.Duration
	}{
		"most of the stop is left":   {func() error { return hub.StopCause{By: time.Now().Add(10 * time.Second)} }, 9900 * time.Millisecond},
		"the drain used up its time": {func() error { return hub.StopCause{By: time.Now().Add(2 * time.Second)} }, 1900 * time.Millisecond},
		"no time was given":          {func() error { return nil }, 500 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				worker, stop := context.WithCancelCause(context.Background())
				attempt, cancel := context.WithCancel(worker)
				defer cancel()
				settle, done := (&hub.Hub{DB: &store.DB{}}).SettleContext(attempt)
				defer done()
				time.Sleep(time.Hour)
				if settle.Err() != nil {
					t.Fatal("ended while the hub was running")
				}
				start := time.Now()
				stop(tc.cause())
				<-settle.Done()
				if got := time.Since(start); got != tc.want {
					t.Errorf("ended %v after the stop, want %v", got, tc.want)
				}
			})
		})
	}
}
