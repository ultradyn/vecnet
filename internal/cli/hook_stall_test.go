package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stallHub is a pagingHub that can stop answering. A run that meets it then ends
// at once, as if its time were over, so no test waits for a real limit.
type stallHub struct {
	pagingHub
	hung func(n int) bool
	end  context.CancelFunc
}

func newStallHub() *stallHub {
	h := &stallHub{hung: func(int) bool { return false }}
	h.answer = func(n int, _ http.ResponseWriter, r *http.Request) bool {
		if h.hung(n) {
			h.end()
			<-r.Context().Done()
			return true
		}
		return false
	}
	return h
}

// run is one hook run at now, and reports how many polls it made.
func (h *stallHub) run(t *testing.T, env map[string]string, now time.Time, event string, args ...string) (polls int, out string) {
	t.Helper()
	previous := hookNow
	hookNow = func() time.Time { return now }
	defer func() { hookNow = previous }()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h.mu.Lock()
	h.end, h.polls = cancel, nil
	h.mu.Unlock()
	var stdout, stderr bytes.Buffer
	if code := RunContext(ctx, append([]string{"hook", "--event", event}, args...), strings.NewReader(""), &stdout, &stderr, func(k string) string { return env[k] }); code != 0 {
		t.Fatalf("hook exit %d, stderr=%q", code, stderr.String())
	}
	return len(h.asked()), stdout.String()
}

// settled is the state once the worker of a stalled run, which outlives the run,
// has let go of it.
func (h *stallHub) settled(t *testing.T, path string) hookState {
	t.Helper()
	unlock, err := lockPath(t.Context(), path+".lock")
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	return readHookState(t, path)
}

func TestHookPause(t *testing.T) {
	for stalls, want := range map[int]time.Duration{-1: 5, 0: 5, 1: 5, 2: 10, 3: 20, 4: 40, 5: 60, 6: 60, 1 << 30: 60} {
		if got := hookPause(stalls); got != want*time.Second {
			t.Errorf("pause after %d stalls = %s, want %s", stalls, got, want*time.Second)
		}
	}
}

func TestHookPausesWhileTheHubDoesNotAnswer(t *testing.T) {
	h := newStallHub()
	env, path := hookFixture(t, h.serve)
	seedHook(t, path, "e1.0")
	h.hung = func(int) bool { return true }
	now := time.Now()
	for i, pause := range []time.Duration{5, 10, 20, 40, 60, 60} {
		pause *= time.Second
		if polls, _ := h.run(t, env, now, "post-tool"); polls != 1 {
			t.Fatalf("stall %d: %d polls, want 1", i+1, polls)
		}
		if polls, _ := h.run(t, env, now.Add(pause-time.Second), "post-tool"); polls != 0 {
			t.Fatalf("polled again within %s after %d stalls", pause, i+1)
		}
		now = now.Add(pause)
	}
	// A prompt always polls, and its stall counts too.
	if polls, _ := h.run(t, env, now.Add(-time.Second), "user-prompt"); polls != 1 {
		t.Fatalf("a prompt made %d polls during the pause, want 1", polls)
	}
	if polls, _ := h.run(t, env, now.Add(50*time.Second), "post-tool"); polls != 0 {
		t.Fatal("the prompt's stall did not start another pause")
	}
	// Once the hub answers a prompt, tool calls poll at the ordinary rate.
	h.hung = func(int) bool { return false }
	h.mu.Lock()
	h.deliveries(1, "text")
	h.mu.Unlock()
	if _, out := h.run(t, env, now.Add(51*time.Second), "user-prompt"); !strings.Contains(out, "delivery=dly_1 ") {
		t.Fatalf("out=%q", out)
	}
	if polls, _ := h.run(t, env, now.Add(56*time.Second), "post-tool"); polls != 1 {
		t.Fatal("still paused after the hub answered")
	}
	if raw, err := os.ReadFile(path); err != nil || strings.Contains(string(raw), "poll_stalls") {
		t.Fatalf("state=%s, %v", raw, err)
	}
}

// A failure that costs no time is no reason to wait.
func TestHookQuickFailureEndsThePause(t *testing.T) {
	purged := func(w http.ResponseWriter, oldest string) {
		w.WriteHeader(http.StatusConflict)
		fmt.Fprintf(w, `{"error":{"code":"cursor_purged","details":{"oldest_cursor":%q}}}`, oldest)
	}
	for name, answer := range map[string]func(w http.ResponseWriter){
		"401":       func(w http.ResponseWriter) { http.Error(w, "unauthorized", http.StatusUnauthorized) },
		"503":       func(w http.ResponseWriter) { http.Error(w, "unavailable", http.StatusServiceUnavailable) },
		"no answer": func(http.ResponseWriter) { panic(http.ErrAbortHandler) },
		"garbage":   func(w http.ResponseWriter) { fmt.Fprint(w, "garbage") },
		"purged":    func(w http.ResponseWriter) { purged(w, "") },
	} {
		t.Run(name, func(t *testing.T) {
			h := newStallHub()
			h.answer = func(_ int, w http.ResponseWriter, _ *http.Request) bool { answer(w); return true }
			env, path := hookFixture(t, h.serve)
			now := time.Now()
			seedState(t, path, hookState{PollCursor: "e1.0", Shown: []string{}, PollStalls: 4, LastPostToolPoll: now.Add(-time.Minute)})
			if polls, _ := h.run(t, env, now, "post-tool"); polls == 0 {
				t.Fatal("no poll after the pause")
			}
			if s := readHookState(t, path); s.PollStalls != 0 {
				t.Fatalf("state=%+v, want no stalls", s)
			}
			if polls, _ := h.run(t, env, now.Add(5*time.Second), "post-tool"); polls == 0 {
				t.Fatal("paused after a quick failure")
			}
		})
	}
}

// The new place in the log is saved although the poll from there stalled, and
// that does not make the run a success.
func TestHookStallAfterAPurgedCursorCounts(t *testing.T) {
	h := newStallHub()
	h.hung = func(n int) bool { return n == 2 }
	stall := h.answer
	h.answer = func(n int, w http.ResponseWriter, r *http.Request) bool {
		if n == 1 {
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"error":{"code":"cursor_purged","details":{"oldest_cursor":"e1.7"}}}`)
			return true
		}
		return stall(n, w, r)
	}
	env, path := hookFixture(t, h.serve)
	seedHook(t, path, "e1.3")
	h.run(t, env, time.Now(), "user-prompt")
	if s := h.settled(t, path); s.PollCursor != "e1.7" || s.PollStalls != 1 {
		t.Fatalf("state=%+v, want the resumption point and one stall", s)
	}
}

// A hook is a process that ends with its time. A run that learns that a cursor is
// purged must save that before, or the next one would start at the same cursor.
func TestHookProcessSavesItsPlaceAfterAPurgedCursor(t *testing.T) {
	const slower = 4 // than the product, for a slow runner
	setHookBudget(t, slower*hookBudgetProduct)
	type run struct {
		name  string
		cmd   *exec.Cmd
		check func(t *testing.T, out string)
	}
	var runs []run
	dir := t.TempDir()
	add := func(name string, cmd *exec.Cmd, check func(t *testing.T, out string)) {
		out, err := os.Create(filepath.Join(dir, fmt.Sprint(len(runs)))) // under Wine a hook cannot write to a pipe
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { out.Close() })
		cmd.Stdout = out
		runs = append(runs, run{name, cmd, check})
	}
	for _, wait := range []struct{ purged, next time.Duration }{{300 * time.Millisecond, 3 * time.Second}, {1100 * time.Millisecond, 600 * time.Millisecond}} {
		answer := func(n int, w http.ResponseWriter, r *http.Request) bool {
			if n > 1 {
				return !sleepCtx(r.Context(), slower*wait.next)
			}
			time.Sleep(slower * wait.purged)
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"error":{"code":"cursor_purged","details":{"oldest_cursor":"e1.1"}}}`)
			return true
		}
		when := fmt.Sprintf(", 409 after %s and the next answer after %s", wait.purged, wait.next)
		h := (&pagingHub{answer: answer}).deliveries(3, "text")
		env, path := hookFixture(t, h.serve)
		seedHook(t, path, "e1.0")
		add("hook"+when, hookProcess(t, env), func(t *testing.T, out string) {
			if s := readHookState(t, path); s.PollCursor != "e1.1" || out != "" {
				t.Fatalf("state=%+v out=%q", s, out)
			}
		})
		const gone, waits = `{"ID":"dly_gone","After":"e1.0","Priority":"wake"}`, `{"ID":"dly_2","After":"e1.1","Priority":"wake"}`
		for _, tc := range []struct{ name, state, cursor, replay string }{
			{"claim", `{"app_cursor":"e1.0"}`, "e1.1", ""},
			{"claim with a message that waits", `{"app_cursor":"e1.2","replay":[` + gone + `]}`, "e1.2", ""},
			{"claim with two messages that wait", `{"app_cursor":"e1.2","replay":[` + gone + `,` + waits + `]}`, "e1.2", "dly_2"},
		} {
			f := newAppHookFixture(t)
			for range 3 {
				f.add(t, "wake", "text", "")
			}
			f.answerWith(answer)
			f.seed(t, tc.state)
			add(tc.name+when, hookProcess(t, f.env, f.claimArgs("c1", "wake")...), func(t *testing.T, out string) {
				replay := ""
				s := f.state(t)
				for _, r := range s.Replay {
					replay += r.ID
				}
				// On a busy machine the time can end between the save and the output.
				if s.AppCursor != tc.cursor || replay != tc.replay || len(s.Claims) != 0 || out != "" && !strings.Contains(out, `"again":true`) {
					t.Fatalf("state=%+v out=%q", s, out)
				}
			})
		}
	}
	for _, r := range runs { // all at once: each takes the whole time of a hook
		if err := r.cmd.Start(); err != nil {
			t.Fatal(err)
		}
	}
	for i, r := range runs {
		t.Run(r.name, func(t *testing.T) {
			if err := r.cmd.Wait(); err != nil {
				t.Fatal(err)
			}
			out, err := os.ReadFile(filepath.Join(dir, fmt.Sprint(i)))
			if err != nil {
				t.Fatal(err)
			}
			r.check(t, string(out))
		})
	}
}

// A clock that was set back must not stop tool hooks until it has caught up.
func TestHookPollsAfterTheClockWasSetBack(t *testing.T) {
	h := newStallHub()
	env, path := hookFixture(t, h.serve)
	now := time.Now()
	seedState(t, path, hookState{PollCursor: "e1.0", Shown: []string{}, LastPostToolPoll: now.Add(time.Hour)})
	if polls, _ := h.run(t, env, now, "post-tool"); polls != 1 {
		t.Fatalf("%d polls, want 1", polls)
	}
	if polls, _ := h.run(t, env, now.Add(4*time.Second), "post-tool"); polls != 0 {
		t.Fatal("the rate limit does not count from the new time")
	}
}

// The messages are out by the time of the check before an ack, but a tool call
// waits for it all the same.
func TestHookStallInTheAckCheckCounts(t *testing.T) {
	for name, request := range map[string]string{"check": "/v1/events", "ack": "/v1/ack"} {
		t.Run(name, func(t *testing.T) {
			h := newStallHub()
			h.deliveries(1, "text")
			hang := true
			env, path := hookFixture(t, func(w http.ResponseWriter, r *http.Request) {
				h.mu.Lock()
				hung, end := hang && r.URL.Path == request && r.URL.Query().Get("after") == "", h.end
				h.mu.Unlock()
				if hung {
					_, _ = io.Copy(io.Discard, r.Body) // else the server does not see the client go
					end()
					<-r.Context().Done()
					return
				}
				h.serve(w, r)
			})
			now := time.Now()
			seedState(t, path, hookState{PollCursor: "e1.0", Shown: []string{}, PollStalls: 2})
			if _, out := h.run(t, env, now, "post-tool", "--auto-ack"); !strings.Contains(out, "delivery=dly_1 ") {
				t.Fatalf("out=%q", out)
			}
			if s := h.settled(t, path); s.PollStalls != 3 || s.PollCursor != "e1.1" || len(s.Displayed) != 1 {
				t.Fatalf("state=%+v, want the message and one more stall", s)
			}
			if polls, _ := h.run(t, env, now.Add(19*time.Second), "post-tool", "--auto-ack"); polls != 0 {
				t.Fatal("no pause after the third stall")
			}
			h.mu.Lock()
			hang = false
			h.mu.Unlock()
			// The ack comes a run later, and nothing is shown a second time.
			_, out := h.run(t, env, now.Add(20*time.Second), "post-tool", "--auto-ack")
			if s := h.settled(t, path); out != "" || s.PollStalls != 0 || len(h.acks) != 1 {
				t.Fatalf("out=%q state=%+v acks=%q, want an ack alone and no stalls", out, s, h.acks)
			}
		})
	}
	// A check that ends in time without an ack is no stall.
	t.Run("check finds an unread message", func(t *testing.T) {
		h := newStallHub()
		h.deliveries(2, "text")
		env, path := hookFixture(t, h.serve)
		seedState(t, path, hookState{PollCursor: "e1.1", Shown: []string{}, PollStalls: 2})
		h.run(t, env, time.Now(), "post-tool", "--auto-ack")
		if s := h.settled(t, path); s.PollStalls != 0 || s.BacklogClear || len(h.acks) != 0 {
			t.Fatalf("state=%+v acks=%q", s, h.acks)
		}
	})
}

// Another hub owes nothing for the old one's stalls, and the key must not stay
// behind in a strictly updated state file.
func TestHookStallsResetWithIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.json")
	id := hookIdentity{Hub: "http://hub", Caller: "peer_a", Cred: "0123456789abcdef"}
	seedState(t, path, hookState{Hub: id.Hub, Caller: id.Caller, Cred: id.Cred, PollCursor: "e1.5", PollStalls: 3})
	id.Hub = "http://other"
	if err := (stateFile{path}).updateMode(t.Context(), func(s *hookState) error { s.bind(id); return nil }, true, false); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(path); err != nil || strings.Contains(string(raw), "poll_stalls") {
		t.Fatalf("stalls survived the reset: %s, %v", raw, err)
	}
}
