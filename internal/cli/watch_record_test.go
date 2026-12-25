package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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
			dir, err := cacheDir(func(k string) string { return f.env[k] })
			if err != nil {
				t.Fatal(err)
			}
			// The reader has the line already and may answer it by id.
			if thread, _ := (cache{dir: dir}).threadOf("msg_1"); thread != "thr_X" || !strings.Contains(out.String(), "live delivery") {
				t.Fatalf("while the record waits: thread %q, stdout %q", thread, out.String())
			}
			if code := stop(); code != 0 || errs.String() != "" || len(f.acks) != 0 {
				t.Fatalf("exit %d, %d acks, stderr %q", code, len(f.acks), errs.String())
			}
			if thread, _ := (cache{dir: dir}).threadOf("msg_1"); thread != "thr_X" {
				t.Fatalf("after the stop: thread %q", thread)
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

// recordWatch is a monitor watch with a cache and a delivery state of its own.
func recordWatch(t *testing.T, state hookState) (*watcher, *hookWatchOutput, *hookWatchOutput) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "state", "p.json")
	id := hookIdentity{Hub: "http://hub.example", Caller: "peer_test", Cred: hookCredential("test")}
	state.bind(id)
	seedState(t, path, state)
	out, errs := new(hookWatchOutput), new(hookWatchOutput)
	return &watcher{a: &app{ctx: t.Context(), stdout: out, stderr: errs, getenv: func(string) string { return "" }}, c: newClient(id.Hub, "test"), ch: cache{dir: filepath.Join(dir, "cache")},
		forMonitor: true, identityOff: true, autoAck: true, seen: newDedupe(dedupeWindow), shown: &stateFile{path}, identity: &id}, out, errs
}

// The attempt after a stop counts when it succeeds: the watch has handled the
// line, although its context is over.
func TestStoppedWatchCountsItsLastRecord(t *testing.T) {
	w, out, errs := recordWatch(t, hookState{})
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	w.a.ctx = ctx
	limits := onReplaceState(t, func(attempt int, _ time.Duration, check func() error) error {
		switch attempt {
		case 1:
			return errStateBusy
		case 2:
			stop()
			return check()
		}
		return nil
	})
	ev := hookEvent(1, "live delivery")
	raw, _ := json.Marshal(ev)
	if err := w.handle("delivery", string(raw), false); err != nil || len(limits()) != 3 {
		t.Fatalf("after %d attempts: %v", len(limits()), err)
	}
	if _, seen := w.seen.set["dly_1"]; !seen || w.pendingAck != ev.Cursor {
		t.Fatalf("seen = %t, acknowledgement up to %q", seen, w.pendingAck)
	}
	if s := readHookState(t, w.shown.path); !slices.Contains(s.Displayed, "dly_1") {
		t.Fatalf("displayed = %q", s.Displayed)
	}
	if thread, _ := w.ch.threadOf("msg_1"); thread != "thr_X" || strings.Count(out.String(), "live delivery") != 1 || errs.String() != "" {
		t.Fatalf("thread %q, stdout %q, stderr %q", thread, out.String(), errs.String())
	}
}

// One that finds the file still busy does not: the next watch handles the line again.
func TestStoppedWatchDoesNotCountABusyRecord(t *testing.T) {
	w, out, errs := recordWatch(t, hookState{})
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	w.a.ctx = ctx
	limits := onReplaceState(t, func(attempt int, _ time.Duration, check func() error) error {
		if attempt == 2 {
			stop()
			return check()
		}
		return errStateBusy
	})
	raw, _ := json.Marshal(hookEvent(1, "live delivery"))
	if err := w.handle("delivery", string(raw), false); !errors.Is(err, context.Canceled) || len(limits()) != 3 {
		t.Fatalf("after %d attempts: %v", len(limits()), err)
	}
	if _, seen := w.seen.set["dly_1"]; seen || w.pendingAck != "" {
		t.Fatalf("seen = %t, acknowledgement up to %q", seen, w.pendingAck)
	}
	if s := readHookState(t, w.shown.path); len(s.Displayed) != 0 {
		t.Fatalf("displayed = %q", s.Displayed)
	}
	if strings.Count(out.String(), "live delivery") != 1 || errs.String() != "" {
		t.Fatalf("stdout %q, stderr %q", out.String(), errs.String())
	}
}

// A reader can answer a line as soon as it is out, so its id is cached by then.
func TestWatchCachesLiveMessageBeforeItsLine(t *testing.T) {
	w, _, errs := recordWatch(t, hookState{})
	thread := "no line"
	w.a.stdout = &stopOutput{text: "live delivery", stop: func() { thread, _ = w.ch.threadOf("msg_1") }}
	raw, _ := json.Marshal(hookEvent(1, "live delivery"))
	if err := w.handle("delivery", string(raw), false); err != nil {
		t.Fatal(err)
	}
	if thread != "thr_X" || errs.String() != "" {
		t.Fatalf("thread %q when the line was printed, stderr %q", thread, errs.String())
	}
}

// One that a hook showed is cached too: the hook may have found the cache busy.
func TestWatchCachesMessageShownByHook(t *testing.T) {
	w, out, errs := recordWatch(t, hookState{Displayed: []string{"dly_1"}})
	raw, _ := json.Marshal(hookEvent(1, "live delivery"))
	if err := w.handle("delivery", string(raw), false); err != nil {
		t.Fatal(err)
	}
	if thread, _ := w.ch.threadOf("msg_1"); thread != "thr_X" || out.String() != "" || errs.String() != "" {
		t.Fatalf("thread %q, stdout %q, stderr %q", thread, out.String(), errs.String())
	}
}

// A delivery can be held back for hours. Only its first attempt and its line use
// the cache, so one that is busy or cannot be written is not told at each retry.
func TestWatchCachesHeldBackMessage(t *testing.T) {
	for _, freed := range []bool{true, false} {
		t.Run(fmt.Sprintf("freed=%t", freed), func(t *testing.T) {
			setMessageCacheWait(t, time.Millisecond)
			w, _, errs := recordWatch(t, hookState{Claims: []claimRef{{ID: "dly_1"}}})
			release := holdMessageCache(t, w.ch.dir)
			pauses := 0
			w.sleep = func(context.Context, time.Duration) bool {
				if pauses++; pauses == 4 {
					if freed {
						release()
					}
					if err := w.shown.update(t.Context(), func(s *hookState) error { s.Claims = nil; return nil }); err != nil {
						t.Error(err)
					}
				}
				return pauses < 10
			}
			thread := "no line"
			line := &stopOutput{text: "live delivery", stop: func() { thread, _ = w.ch.threadOf("msg_1") }}
			w.a.stdout = line
			raw, _ := json.Marshal(hookEvent(1, "live delivery"))
			if err := w.handle("delivery", string(raw), false); !errors.Is(err, errStateClaimed) {
				t.Fatalf("a claimed delivery: %v", err)
			}
			if err := w.retryDeferred(); err != nil || pauses != 4 || strings.Count(line.String(), "live delivery") != 1 {
				t.Fatalf("after %d pauses: %v, stdout %q", pauses, err, line.String())
			}
			want, warnings := "thr_X", 1
			if !freed {
				want, warnings = "", 2
			}
			if thread != want || strings.Count(errs.String(), "warning: message cache: ") != warnings {
				t.Fatalf("thread %q when the line was printed, stderr %q", thread, errs.String())
			}
		})
	}
}
