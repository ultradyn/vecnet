package hub

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestInSlices(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls, begin := 0, time.Now()
		err := inSlices(t.Context(), func() (bool, error) { calls++; return calls < 3, nil })
		if took := time.Since(begin); err != nil || calls != 3 || took != 2*localPrunePause {
			t.Errorf("%d slices in %s, %v; want 3 with a pause between them", calls, took, err)
		}

		ctx, cancel := context.WithCancel(t.Context())
		calls = 0
		if err := inSlices(ctx, func() (bool, error) { calls++; cancel(); return calls < 3, nil }); !errors.Is(err, context.Canceled) || calls != 1 {
			t.Errorf("cancelled during the first slice: %d slices, %v", calls, err)
		}

		calls = 0
		failed := errors.New("failed")
		if err := inSlices(t.Context(), func() (bool, error) { calls++; return true, failed }); err != failed || calls != 1 {
			t.Errorf("a slice that fails: %d slices, %v", calls, err)
		}
	})
}
