package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
)

// A hub move or `profile repoint` changes only the hub a stored identity was
// verified at. A watch started afterwards keeps the state and delivers.
func TestWatchKeepsStateWhenOnlyHubOrCredentialChanged(t *testing.T) {
	for _, tc := range []struct{ name, hub, cred string }{
		{"hub", "http://previous-hub.example", hookCredential("vn_peer_test")},
		{"hub-and-credential", "http://previous-hub.example", "0123456789abcdef"},
		{"credential", "", "0123456789abcdef"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDisplayFixture(t)
			hub := tc.hub
			if hub == "" {
				hub = f.hub
			}
			before := hookState{Hub: hub, Caller: "peer_test", Cred: tc.cred, AppCursor: "e1.0", PollCursor: "e1.0",
				Shown: []string{"dly_before"}, Displayed: []string{"dly_before"}, BacklogClear: true,
				Claims: []claimRef{{ID: "dly_claimed", Claim: "nonce", Generation: "generation"}},
				Replay: []replayRef{{ID: "dly_unread", After: "e1.0"}}}
			seedState(t, f.path, before)
			out := new(hookWatchOutput)
			stream, stop := f.watch(t, out, true)
			ev := f.delivery()
			stream.frames <- []envelope.Event{ev}
			if got := f.ack(t); got != ev.Cursor {
				t.Fatalf("ack = %s, want %s", got, ev.Cursor)
			}
			stop()
			if strings.Count(out.String(), "live delivery") != 1 {
				t.Fatalf("monitor output = %q", out.String())
			}
			want := before
			want.Hub, want.Cred = f.hub, hookCredential("vn_peer_test")
			want.Displayed = []string{"dly_before", "dly_1"}
			got, _ := json.Marshal(readHookState(t, f.path))
			if wantRaw, _ := json.Marshal(want); string(got) != string(wantRaw) {
				t.Fatalf("state after the move:\n got %s\nwant %s", got, wantRaw)
			}
		})
	}
}

// The operator is named by role, the same on every hub. With another credential
// as well, the log may be another hub's, and a cursor kept from the old one
// would make the hook skip messages.
func TestWatchOperatorCursorsNeedTheSameHub(t *testing.T) {
	id := hookIdentity{Hub: "http://new.example", Caller: monitorOperatorCaller, Cred: hookCredential("new")}
	for _, tc := range []struct {
		name, hub, cred string
		keep            bool
	}{
		{"moved hub", "http://old.example", id.Cred, true},
		{"rotated credential", id.Hub, hookCredential("old"), true},
		{"another hub", "http://old.example", hookCredential("old"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := stateFile{filepath.Join(t.TempDir(), "state.json")}
			seedState(t, f.path, hookState{Hub: tc.hub, Caller: id.Caller, Cred: tc.cred, PollCursor: "e1.900", AppCursor: "e1.900",
				BacklogClear: true, Shown: []string{"dly_1"}, Displayed: []string{"dly_1"}, Claims: []claimRef{{ID: "dly_2", Claim: "nonce"}}})
			if err := f.prepareDisplay(t.Context(), &id, false); err != nil {
				t.Fatal(err)
			}
			s := readHookState(t, f.path)
			if s.Hub != id.Hub || s.Cred != id.Cred || len(s.Shown) != 1 || len(s.Displayed) != 1 || len(s.Claims) != 1 {
				t.Fatalf("state lost its proof or claims: %+v", s)
			}
			if kept := s.PollCursor != "" && s.AppCursor != "" && s.BacklogClear; kept != tc.keep || (!tc.keep && s.PollCursor+s.AppCursor != "") {
				t.Fatalf("cursors kept = %t, want %t: %+v", kept, tc.keep, s)
			}
		})
	}
}

// A state that names no caller and holds no evidence protects nothing, so
// another hub in it does not hold deliveries back.
func TestDisplayStateWithoutEvidenceBindsToAnotherHub(t *testing.T) {
	f := stateFile{filepath.Join(t.TempDir(), "state.json")}
	seedState(t, f.path, hookState{Hub: "http://old.example"})
	id := hookIdentity{Hub: "http://new.example", Caller: "peer_test", Cred: hookCredential("new")}
	if err := f.prepareDisplay(t.Context(), &id, false); err != nil {
		t.Fatal(err)
	}
	if s := readHookState(t, f.path); s.Hub != id.Hub || s.Caller != id.Caller || s.Cred != id.Cred {
		t.Fatalf("state = %+v", s)
	}
}

// A cause whose text changes with every retry, such as a temporary file name,
// is still told once.
func TestDeferralCauseIgnoresErrorText(t *testing.T) {
	for _, name := range []string{".p.json.1", ".p.json.2"} {
		err := fmt.Errorf("%w: %w", errDisplayDeferred, &os.PathError{Op: "open", Path: name, Err: errors.New("no space left on device")})
		if got := deferralCause(err); got != errDisplayDeferred {
			t.Fatalf("cause = %v", got)
		}
	}
}

// watchDeferral runs a monitor until it holds back one delivery, and returns
// the stderr line that explains it.
func watchDeferral(t *testing.T, f *displayFixture, block func()) string {
	t.Helper()
	fastWatchBackoff(t)
	out, errs := new(hookWatchOutput), new(hookWatchOutput)
	stream, stop := f.watchErr(t, out, errs, true)
	block()
	stream.frames <- []envelope.Event{f.delivery()}
	waitDisplayBlocked(t, f, stream, out)
	waitHookOutput(t, errs, "\n")
	time.Sleep(700 * time.Millisecond) // more retries, which must not repeat the line
	stop()
	if out.String() != "" {
		t.Fatalf("held-back delivery was printed: %q", out.String())
	}
	if lines := strings.Count(errs.String(), "\n"); lines != 1 {
		t.Fatalf("held-back delivery reported in %d stderr lines, want 1: %q", lines, errs.String())
	}
	return errs.String()
}

// A held-back delivery is never silent: stderr says why it waits and what to do.
func TestWatchDeferralNamesItsReason(t *testing.T) {
	write := func(t *testing.T, path, raw string) {
		if err := cliFixtureWriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name  string
		seed  func(*testing.T, *displayFixture) // before the watch starts
		block func(*testing.T, *displayFixture) // once its stream is open
		want  []string
	}{
		{name: "another peer", seed: func(t *testing.T, f *displayFixture) {
			seedState(t, f.path, hookState{Hub: f.hub, Caller: "peer_other", Cred: "0123456789abcdef", Claims: []claimRef{{ID: "dly_theirs", Claim: "nonce"}}})
		}, want: []string{"belongs to another peer", "move ", "start the watch again"}},
		{name: "claim", block: func(t *testing.T, f *displayFixture) {
			if err := (stateFile{f.path}).update(t.Context(), func(s *hookState) error {
				s.Claims = []claimRef{{ID: "dly_1", Claim: "nonce"}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}, want: []string{"claimed for Codex", "docs/connectors/codex.md"}},
		{name: "busy", block: func(t *testing.T, f *displayFixture) {
			unlock, err := lockPath(t.Context(), f.path+".lock")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(unlock)
		}, want: []string{"another vecnet process", ".lock"}},
		{name: "corrupt", block: func(t *testing.T, f *displayFixture) { write(t, f.path, `{"hub":`) },
			want: []string{"p.json cannot be read", "move ", "start the watch again"}},
		{name: "corrupt binding", block: func(t *testing.T, f *displayFixture) { write(t, bindingPath(f.path), `{"session":`) },
			want: []string{"p+session.json cannot be read", "move "}},
		{name: "unnamed", block: func(t *testing.T, f *displayFixture) { write(t, f.path, `{"shown":[],"displayed":["dly_1"]}`) },
			want: []string{"does not say which hub and peer", "move ", "start the watch again"}},
		{name: "removed", block: func(t *testing.T, f *displayFixture) {
			if err := os.Remove(f.path); err != nil {
				t.Fatal(err)
			}
		}, want: []string{"was removed", "start the watch again"}},
		{name: "unverified", seed: func(_ *testing.T, f *displayFixture) { f.unverified.Store(true) },
			want: []string{"could not confirm which peer"}},
		{name: "unverified without a state", seed: func(t *testing.T, f *displayFixture) {
			f.unverified.Store(true)
			if err := os.Remove(f.path); err != nil {
				t.Fatal(err)
			}
		}, want: []string{"could not confirm which peer"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDisplayFixture(t)
			if tc.seed != nil {
				tc.seed(t, f)
			}
			before, err := os.ReadFile(f.path)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			line := watchDeferral(t, f, func() {
				if tc.block != nil {
					tc.block(t, f)
				}
			})
			if missing := slices.IndexFunc(append(tc.want, "vecnet: watch: ", "dly_1", "read new messages with `vecnet --net p inbox`"), func(s string) bool { return !strings.Contains(line, s) }); missing >= 0 {
				t.Fatalf("stderr = %q, want all of %q", line, tc.want)
			}
			if after, afterErr := os.ReadFile(f.path); tc.block == nil && ((afterErr == nil) != (err == nil) || string(after) != string(before)) {
				t.Fatalf("waiting changed the state: %s, %v -> %s, %v", before, err, after, afterErr)
			}
		})
	}
}

// The step named for another peer's state works: with that file out of the
// way a new watch delivers, and the other peer's claims are still in it.
func TestWatchDeliversOnceForeignStateIsMovedAway(t *testing.T) {
	f := newDisplayFixture(t)
	seedState(t, f.path, hookState{Hub: f.hub, Caller: "peer_other", Claims: []claimRef{{ID: "dly_theirs", Claim: "nonce"}}})
	if line := watchDeferral(t, f, func() {}); !strings.Contains(line, "belongs to another peer") {
		t.Fatalf("stderr = %q", line)
	}
	aside := f.path + ".aside"
	if err := os.Rename(f.path, aside); err != nil {
		t.Fatal(err)
	}
	out := new(hookWatchOutput)
	_, stop := f.watch(t, out, false)
	waitHookOutput(t, out, "live delivery")
	stop()
	if s := readHookState(t, aside); s.Caller != "peer_other" || len(s.Claims) != 1 {
		t.Fatalf("the other peer's state changed: %+v", s)
	}
}

// After a hub move `codex bind` says to unbind first. A monitor that has
// already moved the state to the new hub must not block that.
func TestCodexUnbindAfterWatchMovedTheState(t *testing.T) {
	f := newBindFixture(t)
	f.bind("p", bindT1)
	path := f.seedGuardClaim("send1")
	s := readHookState(t, path)
	moved := hookIdentity{Hub: "http://new.example", Caller: s.Caller, As: s.As, Cred: hookCredential("rotated")}
	if err := (stateFile{path}).prepareDisplay(t.Context(), &moved, false); err != nil {
		t.Fatal(err)
	}
	f.ok("unbind")
	s = readHookState(t, path)
	if len(f.entries()) != 0 || len(s.Claims) != 0 || len(s.Replay) != 1 || s.Hub != moved.Hub {
		t.Fatalf("unbind left the claim: %+v", s)
	}
}

// A wake that another consumer already displayed does not end a one-shot
// waiter: its caller would see a wake with no content. The next one does.
func TestWatchOnceWaitsPastAWakeShownElsewhere(t *testing.T) {
	wake := func(n int, text string) envelope.Event {
		ev := hookEvent(n, text)
		var body map[string]any
		_ = json.Unmarshal(ev.Data, &body)
		body["message"].(map[string]any)["priority"] = "wake"
		ev.Data, _ = json.Marshal(body)
		return ev
	}
	f := newDisplayFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	out, errs := new(hookWatchOutput), new(hookWatchOutput)
	done := make(chan int, 1)
	go func() {
		done <- RunContext(ctx, []string{"watch", "--once", "--for-monitor", "--since", "e1.0"}, strings.NewReader(""), out, errs, func(k string) string { return f.env[k] })
	}()
	var stream displayStream
	select {
	case stream = <-f.open:
	case <-time.After(10 * time.Second):
		t.Fatalf("watch did not open its stream: %s", errs.String())
	}
	first := wake(1, "shown by the hook")
	f.mu.Lock()
	f.evs = []envelope.Event{first}
	f.mu.Unlock()
	if got, _ := runHook(t, f.env, "--event", "user-prompt"); !strings.Contains(got, "shown by the hook") {
		t.Fatalf("hook did not display the delivery: %s", got)
	}
	stream.frames <- []envelope.Event{first}
	select {
	case code := <-done:
		t.Fatalf("one-shot watch ended without printing: exit %d, stdout %q", code, out.String())
	case <-time.After(300 * time.Millisecond):
	}
	stream.frames <- []envelope.Event{wake(2, "still unseen")}
	select {
	case code := <-done:
		if code != 0 || strings.Count(out.String(), "\n") != 1 || !strings.Contains(out.String(), "still unseen") {
			t.Fatalf("exit = %d, stdout = %q, stderr = %q", code, out.String(), errs.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("one-shot watch did not end at the wake it printed")
	}
}
