package events

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

// Reading a log holds a slot however long it takes; waiting for a callback
// gives it up, short of the ceiling on everything in flight.
func TestWorkerRoom(t *testing.T) {
	for _, tc := range []struct {
		name             string
		reading, waiting int
		want             bool
	}{
		{"idle", 0, 0, true},
		{"one slot left", stepParallel - 1, 20, true},
		{"every slot reading", stepParallel, 0, false},
		{"every callback hanging", 0, stepParallel, true},
		{"at the ceiling", 0, maxInFlight, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := &Worker{flight: map[string]time.Time{}}
				for i := range tc.reading {
					w.begin(fmt.Sprintf("reading-%d", i))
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
