package cli_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/cli"
)

// openRelay is a running `vecnet mcp` whose stdin stays open until the test
// closes it, and whose context stands in for SIGINT and SIGTERM.
type openRelay struct {
	t      *testing.T
	out    syncBuffer
	errs   syncBuffer
	stdin  *io.PipeWriter
	signal context.CancelFunc
	done   chan int
}

func openRelayRun(t *testing.T, u *user, args ...string) *openRelay {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	reader, writer := io.Pipe()
	s := &openRelay{t: t, stdin: writer, signal: cancel, done: make(chan int, 1)}
	go func() {
		s.done <- cli.RunContext(ctx, append(append([]string(nil), args...), "mcp"), reader, &s.out, &s.errs, u.getenv)
	}()
	t.Cleanup(func() { cancel(); writer.Close() })
	return s
}

func (s *openRelay) send(line string) {
	s.t.Helper()
	sent := make(chan error, 1)
	go func() { _, err := io.WriteString(s.stdin, line+"\n"); sent <- err }()
	select {
	case err := <-sent:
		if err != nil {
			s.t.Fatalf("write relay stdin: %v", err)
		}
	case <-time.After(10 * time.Second):
		s.t.Fatalf("the relay did not read %s", line)
	}
}

// exits waits for the relay to end by itself with exit 0.
func (s *openRelay) exits(d time.Duration) {
	s.t.Helper()
	select {
	case code := <-s.done:
		if code != 0 {
			s.t.Fatalf("relay exit = %d; stderr: %s", code, s.errs.String())
		}
	case <-time.After(d):
		s.t.Fatalf("relay still running after %v; stdout: %s", d, s.out.String())
	}
}

// Stdin still open, as when a supervisor stops the relay: a signal must end
// it rather than leave a process that fails every later call.
func TestMCPRelaySignalEndsIdleRelay(t *testing.T) {
	server := relayFake(t, func(w http.ResponseWriter, r *http.Request) {
		relayResult(w, relayRequest(t, r)["id"], map[string]any{"ok": true})
	})
	s := openRelayRun(t, profileUser(t, server.URL, "relay-test-secret"))
	s.send(relayLine(1, "ping", nil))
	waitLine(t, &s.out, regexp.MustCompile(`"id":1`), 10*time.Second)
	s.signal()
	s.exits(3 * time.Second)
	if s.errs.String() != "" || strings.Count(s.out.String(), "\n") != 1 {
		t.Fatalf("stdout %q, stderr %q", s.out.String(), s.errs.String())
	}
}

func TestMCPRelaySignalEndsRequestInFlight(t *testing.T) {
	started := make(chan struct{}, 1)
	server := relayFake(t, func(w http.ResponseWriter, r *http.Request) {
		relayRequest(t, r)
		started <- struct{}{}
		<-r.Context().Done()
	})
	s := openRelayRun(t, profileUser(t, server.URL, "relay-test-secret"))
	s.send(relayCall(1, "vecnet_peers", map[string]any{}))
	<-started
	s.signal()
	s.exits(3 * time.Second)
	// The hub was reachable: a local shutdown must not be blamed on it.
	if s.out.String() != "" || s.errs.String() != "" {
		t.Fatalf("stdout %q, stderr %q", s.out.String(), s.errs.String())
	}
}

// stuckWriter is the stdout of a client that stopped reading: a write blocks
// until release, and later writes are counted.
type stuckWriter struct {
	entered chan struct{}
	release chan struct{}
	writes  chan string
}

func (w *stuckWriter) Write(p []byte) (int, error) {
	w.writes <- string(p)
	select {
	case w.entered <- struct{}{}:
	default:
	}
	<-w.release
	return len(p), nil
}

func TestMCPRelaySignalEndsRelayWithStuckStdout(t *testing.T) {
	server := relayFake(t, func(w http.ResponseWriter, r *http.Request) {
		relayResult(w, relayRequest(t, r)["id"], map[string]any{"ok": true})
	})
	u := profileUser(t, server.URL, "relay-test-secret")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reader, writer := io.Pipe()
	defer writer.Close()
	out := &stuckWriter{entered: make(chan struct{}, 1), release: make(chan struct{}), writes: make(chan string, 8)}
	defer close(out.release)
	done := make(chan int, 1)
	go func() {
		var errs bytes.Buffer
		done <- cli.RunContext(ctx, []string{"mcp"}, reader, out, &errs, u.getenv)
	}()
	if _, err := io.WriteString(writer, relayLine(1, "ping", nil)+"\n"); err != nil {
		t.Fatal(err)
	}
	<-out.entered
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("relay exit = %d", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a client that stopped reading stdout kept the signalled relay alive")
	}
}
