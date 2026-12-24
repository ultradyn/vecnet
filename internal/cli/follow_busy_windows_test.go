//go:build windows

package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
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

// A config that another program saved while the follow waited for it is kept, and
// the follow can be tried again on what is there now.
func TestFollowKeepsEditMadeWhileWaiting(t *testing.T) {
	h := newMovingHubs(t)
	a := &app{ctx: context.Background(), getenv: h.env, stderr: new(bytes.Buffer)}
	cfg, err := loadConfig(h.path)
	if err != nil {
		t.Fatal(err)
	}
	edited := string(pinRead(t, h.path)) + "# mine\n"
	editWhileWaiting(t, h.path, edited)
	if _, err := a.follow(a.ctx, "p", cfg.Profiles["p"], h.notice); !errors.Is(err, errMoveUnsaved) {
		t.Fatalf("first follow: %v", err)
	}
	if got := string(pinRead(t, h.path)); got != edited {
		t.Fatalf("the edit is gone: %q", got)
	}
	if _, err := a.follow(a.ctx, "p", cfg.Profiles["p"], h.notice); err != nil {
		t.Fatalf("second follow: %v", err)
	}
	h.followed(t)
	if got := string(pinRead(t, h.path)); !strings.HasSuffix(got, "# mine\n") {
		t.Fatalf("the edit is gone: %q", got)
	}
}
