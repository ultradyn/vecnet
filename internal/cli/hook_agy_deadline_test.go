package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
)

// setHookBudget shortens the hook's deadline for one test.
func setHookBudget(t *testing.T, d time.Duration) {
	t.Helper()
	old := hookBudget
	hookBudget = d
	t.Cleanup(func() { hookBudget = old })
}

// neverAnswers holds every event poll until the client gives up.
func neverAnswers(t *testing.T) (map[string]string, string) {
	t.Helper()
	env, path := hookFixture(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	})
	seedSession(t, path, func(*hookState) {})
	return env, path
}

// agy needs JSON whenever the hook exits 0, also when the time runs out.
func TestHookAgyAnswersWhenTimeRunsOut(t *testing.T) {
	prompt := func() io.Reader { return strings.NewReader(agyStdin("PreInvocation", "conv-1", 0, "hello")) }
	t.Run("hub never answers", func(t *testing.T) {
		env, _ := neverAnswers(t)
		setHookBudget(t, 100*time.Millisecond)
		if out, _ := runAgyHook(t, env, prompt(), "--profile", "p"); out != "{}\n" {
			t.Fatalf("out=%q, want {}", out)
		}
	})
	t.Run("state locked", func(t *testing.T) {
		env, path, _ := agyHub(t)
		seedSession(t, path, func(*hookState) {})
		unlock, err := lockPath(t.Context(), path+".lock")
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		setHookBudget(t, 100*time.Millisecond)
		if out, _ := runAgyHook(t, env, prompt(), "--profile", "p"); out != "{}\n" {
			t.Fatalf("out=%q, want {}", out)
		}
	})
	t.Run("stdin stays open", func(t *testing.T) {
		env, _, _ := agyHub(t)
		r, w := io.Pipe()
		defer r.Close()
		defer w.Close()
		setHookBudget(t, 30*time.Millisecond)
		if out, _ := runAgyHook(t, env, r, "--profile", "p"); out != "{}\n" {
			t.Fatalf("out=%q, want {}", out)
		}
	})
	t.Run("native pipe", func(t *testing.T) {
		env, _ := neverAnswers(t)
		if out, _ := agyRun(t, env, agyStdin("PreInvocation", "conv-1", 0, "hello"), "--profile p"); out != "{}\n" {
			t.Fatalf("out=%q, want {}", out)
		}
	})
	t.Run("claude stays silent", func(t *testing.T) {
		env, _ := neverAnswers(t)
		setHookBudget(t, 100*time.Millisecond)
		if out, _ := runHookAs(t, env, "S1", "p"); out != "" {
			t.Fatalf("out=%q, want nothing", out)
		}
	})
}

// lockedBuffer accepts a write that outlives the hook run.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// Wherever the deadline falls, stdout never holds a second object, and a
// delivery is recorded as shown only if it was printed.
func TestHookAgyOneAnswerAtTheDeadline(t *testing.T) {
	env, path := hookFixture(t, func(w http.ResponseWriter, r *http.Request) {
		hookPage(w, []envelope.Event{hookEvent(1, "turn one")}, "e1.1")
	})
	full := 0
	for i := range 80 {
		seedState(t, path, hookState{PollCursor: "e1.0", hookBinding: hookBinding{Session: "conv-1", SessionHow: bindRebind}})
		setHookBudget(t, time.Duration(i)*250*time.Microsecond)
		var out lockedBuffer
		if code := RunContext(context.Background(), []string{"hook", "--client", "agy", "--profile", "p"}, strings.NewReader(agyStdin("PreInvocation", "conv-1", 0, "hello")), &out, io.Discard, func(k string) string { return env[k] }); code != 0 {
			t.Fatalf("exit=%d", code)
		}
		// The worker may still hold the lock; what it commits is what counts.
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		unlock, err := lockPath(ctx, path+".lock")
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		s := readHookState(t, path)
		unlock()
		got := out.String()
		if strings.Count(got, "\n") > 1 || (got != "" && !json.Valid([]byte(got))) {
			t.Fatalf("budget %s: out=%q, want at most one object", hookBudget, got)
		}
		printed := strings.Contains(got, "delivery=dly_1 ")
		if printed {
			full++
		}
		if slices.Contains(s.Shown, "dly_1") && !printed {
			t.Fatalf("budget %s: recorded as shown but printed %q", hookBudget, got)
		}
	}
	t.Logf("%d of 80 runs printed the delivery", full)
}
