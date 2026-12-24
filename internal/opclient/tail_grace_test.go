package opclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// A hub that announces a restart and does not come back is offline once the
// hinted wait and restartGrace have passed, however long each attempt takes.
func TestTailRestartGraceIsElapsedTime(t *testing.T) {
	const hint = 5 * time.Second
	for _, tt := range []struct {
		name string
		fail time.Duration // how long a request takes to fail
	}{
		{"refused at once", 0},
		{"dial timeout", 30 * time.Second},
		{"silent host", time.Hour}, // the client's own 35 s limit ends it
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := New("https://hub.example", "secret")
				var hinted time.Time
				c.hc.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if hinted.IsZero() {
						hinted = time.Now()
						return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"events":[],"next_cursor":"e1.1","hub_restarting":{"retry_after_ms":5000}}`)), Request: r}, nil
					}
					select {
					case <-r.Context().Done():
						return nil, r.Context().Err()
					case <-time.After(tt.fail):
						return nil, errors.New("unreachable")
					}
				})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var offline time.Duration
				err := c.Tail(ctx, nil, func(s string) {
					if s == "offline" {
						offline = time.Since(hinted)
						cancel()
					}
				})
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("Tail: %v", err)
				}
				// The hint is jittered by 20%, and an attempt in flight when the
				// grace ends still has to finish.
				earliest, latest := hint*4/5+restartGrace, hint*6/5+restartGrace+min(tt.fail, 35*time.Second)+time.Second
				if offline < earliest || offline > latest {
					t.Errorf("offline %s after the hint, want between %s and %s", offline, earliest, latest)
				}
			})
		})
	}
}
