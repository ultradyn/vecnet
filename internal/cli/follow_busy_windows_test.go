//go:build windows

package cli

import (
	"os"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/XertroV/vecnet/internal/platform"
)

// A reader that keeps one of the two files open for longer than a save waits
// delays the move and does not end the watch.
func TestWatchFollowOutlastsReader(t *testing.T) {
	fastWatchBackoff(t)
	saved := platform.BusySleep
	platform.BusySleep = func(time.Duration) {}
	t.Cleanup(func() { platform.BusySleep = saved })
	for _, busy := range []string{"config", "pins"} {
		t.Run(busy, func(t *testing.T) {
			h := newMovingHubs(t)
			held := h.path
			if busy == "pins" {
				held = h.pins(t)
				if err := writePins(held, map[string]pinRecord{}); err != nil {
					t.Fatal(err)
				}
			}
			reader, err := os.Open(held)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			h.survives(t, func() { reader.Close() })
		})
	}
}

// The same for saved keys that cannot be read at all when the move falls due.
func TestWatchDueMoveWithBusyPins(t *testing.T) {
	onBusy(t, func(int) {})
	dueMoveWithUnreadPins(t, func(pins string) (release func()) {
		h := openExclusive(t, pins)
		return func() { windows.CloseHandle(h) }
	})
}
