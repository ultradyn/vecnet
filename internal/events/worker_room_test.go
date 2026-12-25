package events

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

// A subscription at work holds a slot however long it takes; one that waits for
// its callback gives it up, short of the ceiling on everything in flight.
func TestWorkerRoom(t *testing.T) {
	for _, tc := range []struct {
		name             string
		working, waiting int
		want             bool
	}{
		{"idle", 0, 0, true},
		{"one slot left", stepParallel - 1, 20, true},
		{"every slot at work", stepParallel, 0, false},
		{"every callback hanging", 0, stepParallel, true},
		{"at the ceiling", 0, maxInFlight, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := &Worker{flight: map[string]time.Time{}}
				for i := range tc.working {
					w.begin(fmt.Sprintf("working-%d", i))
				}
				for i := range tc.waiting {
					id := fmt.Sprintf("waiting-%d", i)
					w.begin(id)
					w.sending(id)
				}
				time.Sleep(2 * slotHold)
				if got := w.room(); got != tc.want {
					t.Errorf("room = %v, want %v", got, tc.want)
				}
			})
		})
	}
}
