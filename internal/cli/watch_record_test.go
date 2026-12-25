package cli

import (
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/platform"
)

// onReplaceState answers the attempts to save the record of a printed line.
func onReplaceState(t *testing.T, fn func(attempt int, limit time.Duration, check func() error) error) (limits func() []time.Duration) {
	t.Helper()
	var mu sync.Mutex
	var seen []time.Duration
	t.Cleanup(func() { replaceState = platform.ReplaceIf })
	replaceState = func(old, new string, limit time.Duration, check func() error) error {
		mu.Lock()
		seen = append(seen, limit)
		attempt := len(seen)
		mu.Unlock()
		if err := fn(attempt, limit, check); err != nil {
			return err
		}
		return platform.ReplaceIf(old, new, limit, check)
	}
	return func() []time.Duration {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(seen)
	}
}

// A line that is out cannot be taken back, so the watch waits for its record,
// and prints and acknowledges nothing meanwhile.
func TestWatchWaitsForBusyRecordOfPrintedLine(t *testing.T) {
	free := make(chan struct{})
	release := sync.OnceFunc(func() { close(free) })
	defer release()
	waiting := make(chan struct{})
	limits := onReplaceState(t, func(attempt int, _ time.Duration, _ func() error) error {
		switch attempt {
		case 1:
			return errStateBusy
		case 2:
			close(waiting)
			<-free
		}
		return nil
	})
	f := newDisplayFixture(t)
	out, errs := new(hookWatchOutput), new(hookWatchOutput)
	stream, stop := f.watchErr(t, out, errs, true)
	first := f.delivery()
	second := hookEvent(2, "second delivery")
	stream.frames <- []envelope.Event{first, second}
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatalf("the watch did not go on trying: stdout %q, stderr %q", out.String(), errs.String())
	}
	select {
	case cur := <-f.acks:
		t.Fatalf("acknowledged %q without a record", cur)
	case <-time.After(100 * time.Millisecond):
	}
	if got := out.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "live delivery") {
		t.Fatalf("stdout while waiting = %q", got)
	}
	release()
	for f.ack(t) != second.Cursor {
	}
	stop()
	if got := out.String(); strings.Count(got, "live delivery") != 1 || strings.Count(got, "second delivery") != 1 {
		t.Fatalf("stdout = %q", got)
	}
	if s := readHookState(t, f.path); !slices.Contains(s.Displayed, "dly_1") || !slices.Contains(s.Displayed, "dly_2") {
		t.Fatalf("displayed = %q", s.Displayed)
	}
	if errs.String() != "" {
		t.Fatalf("stderr = %q", errs.String())
	}
	if l := limits(); l[0]+l[1] != 30*time.Second {
		t.Fatalf("waits up to %v, want 30 s together", l[:2])
	}
}

func TestWatchEndsWithoutRecordOfPrintedLine(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		attempts int
		want     string
	}{
		{"busy to the end", errStateBusy, 2, "state file busy; start the watch again"},
		{"missing rights", &os.LinkError{Op: "rename", Old: "a", New: "b", Err: fs.ErrPermission}, 1, "fix the access to "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limits := onReplaceState(t, func(int, time.Duration, func() error) error { return tc.err })
			f := newDisplayFixture(t)
			out, errs := new(hookWatchOutput), new(hookWatchOutput)
			stream, stop := f.watchErr(t, out, errs, true)
			stream.frames <- []envelope.Event{f.delivery()}
			waitHookOutput(t, errs, "display state commit failed")
			if code := stop(); code != 1 || !strings.Contains(errs.String(), tc.want) {
				t.Fatalf("exit %d, stderr %q", code, errs.String())
			}
			if len(limits()) != tc.attempts || strings.Count(out.String(), "\n") != 1 || len(f.acks) != 0 {
				t.Fatalf("%d attempts, %d acks, stdout %q", len(limits()), len(f.acks), out.String())
			}
		})
	}
}

// Stopping the watch does not wait for the record, but an attempt that needs no
// wait is still made.
func TestStoppedWatchLeavesBusyRecord(t *testing.T) {
	for name, tc := range map[string]struct {
		last      error
		displayed int
	}{
		"still busy": {errStateBusy, 0},
		"just freed": {nil, 1},
	} {
		t.Run(name, func(t *testing.T) {
			waiting := make(chan struct{})
			limits := onReplaceState(t, func(attempt int, _ time.Duration, check func() error) error {
				if attempt != 2 {
					if check != nil {
						t.Errorf("attempt %d can be called off", attempt)
					}
					if attempt == 1 {
						return errStateBusy
					}
					return tc.last
				}
				close(waiting)
				for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
					if err := check(); err != nil {
						return err
					}
				}
				return errStateBusy
			})
			f := newDisplayFixture(t)
			out, errs := new(hookWatchOutput), new(hookWatchOutput)
			stream, stop := f.watchErr(t, out, errs, true)
			stream.frames <- []envelope.Event{f.delivery()}
			select {
			case <-waiting:
			case <-time.After(5 * time.Second):
				t.Fatalf("the watch did not go on trying: stdout %q, stderr %q", out.String(), errs.String())
			}
			if code := stop(); code != 0 || errs.String() != "" || len(f.acks) != 0 {
				t.Fatalf("exit %d, %d acks, stderr %q", code, len(f.acks), errs.String())
			}
			if s := readHookState(t, f.path); len(s.Displayed) != tc.displayed {
				t.Fatalf("displayed = %q", s.Displayed)
			}
			if l := limits(); len(l) != 3 || l[2] != 0 {
				t.Fatalf("waits up to %v, want a third attempt without a wait", l)
			}
		})
	}
}
