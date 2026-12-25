package cli_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/cli"
	"github.com/XertroV/vecnet/internal/prefs"
)

// exitsInterrupted cancels a command that waits for input and checks that it
// stops without any more of it.
func exitsInterrupted(t *testing.T, cancel context.CancelFunc, done <-chan int, output func() string) {
	t.Helper()
	select {
	case code := <-done:
		t.Fatalf("exit %d before the interrupt: %q", code, output())
	default:
	}
	cancel()
	select {
	case code := <-done:
		if code != 1 || !strings.HasSuffix(output(), "vecnet: interrupted\n") {
			t.Fatalf("exit %d %q, want 1 and the interrupted line", code, output())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the command still waits for input after the interrupt")
	}
}

func TestInterruptWhileReadingStdin(t *testing.T) {
	const peer = "peer_00000000000000000000000002"
	for _, args := range [][]string{
		{"send", peer, "-", "--hold"},
		{"reply", "msg_00000000000000000000000001", "-", "--hold", "--thread", "thr_00000000000000000000000001"},
		{"enrol", "--hub", "", "--token", "-", "--profile", "new"},
	} {
		t.Run(args[0], func(t *testing.T) {
			var posts atomic.Int32
			srv := httptest.NewServer(cli.OwnRequests(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					posts.Add(1)
				}
				http.NotFound(w, r)
			}))
			defer srv.Close()
			if args[0] == "enrol" {
				args[2] = srv.URL
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			stdin, typed := io.Pipe()
			defer typed.Close() // ends the read that the command left behind
			var out, errs syncBuffer
			done := make(chan int, 1)
			u := profileUser(t, srv.URL, "synthetic-secret")
			go func() { done <- cli.RunContext(ctx, args, stdin, &out, &errs, u.getenv) }()
			// The write returns once the command has read it, so it is waiting.
			if _, err := typed.Write([]byte("half a mess")); err != nil {
				t.Fatal(err)
			}
			exitsInterrupted(t, cancel, done, errs.String)
			if out.String() != "" || posts.Load() != 0 {
				t.Fatalf("the interrupted command printed %q and made %d writes", out.String(), posts.Load())
			}
		})
	}
}

func TestInterruptAtThePrefsPrompt(t *testing.T) {
	s := newPrefsScript(t, "vn_operator_prefs")
	s.preview = prefsFullPreview(t, []prefs.Risk{prefsRisk("retention_apply_existing", "retention.history", "Apply to existing data.")}, retentionImpact())
	u := prefsUser(t, prefsProfile("p", startPrefs(t, s).URL, "vn_operator_prefs"))
	master, stdin, stdout := prefsPTY(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var errs syncBuffer
	done := make(chan int, 1)
	go func() {
		done <- cli.RunContext(ctx, []string{"--net", "p", "prefs", "set", "retention.history", "7d", "--apply-existing"}, stdin, stdout, &errs, u.getenv)
	}()
	defer master.Write([]byte("\n")) // ends the read that the command left behind
	for deadline := time.Now().Add(20 * time.Second); !strings.Contains(errs.String(), "to confirm\n"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no prompt: %q", errs.String())
		}
	}
	exitsInterrupted(t, cancel, done, errs.String)
	if _, _, writes := s.counts(); writes != 0 {
		t.Fatalf("the interrupted prompt made %d writes", writes)
	}
}
