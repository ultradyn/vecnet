package cli_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/cli"
	"github.com/XertroV/vecnet/internal/testhub"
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

// The old session stays gone, so only a later recovery can repair the relay:
// one failed private initialize must not leave it without session headers.
func TestMCPRelayRecoversAfterFailedReinit(t *testing.T) {
	for name, status := range map[string]int{"proxy": http.StatusServiceUnavailable, "rate-limit": http.StatusTooManyRequests, "no-version": http.StatusOK} {
		t.Run(name, func(t *testing.T) {
			var inits atomic.Int32
			server := relayFake(t, func(w http.ResponseWriter, r *http.Request) {
				req := relayRequest(t, r)
				if string(req["method"]) == `"initialize"` {
					switch n := inits.Add(1); {
					case n != 2:
						w.Header().Set("Mcp-Session-Id", fmt.Sprintf("session-%d", n))
						relayResult(w, req["id"], map[string]any{"protocolVersion": "2025-11-25"})
					case status == http.StatusOK:
						relayResult(w, req["id"], map[string]any{})
					default:
						w.WriteHeader(status)
					}
					return
				}
				session := r.Header.Get("Mcp-Session-Id")
				switch {
				case session == "" || r.Header.Get("MCP-Protocol-Version") == "":
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"error":{"code":"bad_request","message":"no session"}}`)
				case session != "session-3":
					w.WriteHeader(http.StatusNotFound)
					fmt.Fprint(w, `{"error":{"code":"session_not_found","message":"gone"}}`)
				default:
					relayResult(w, req["id"], map[string]any{"ok": true})
				}
			})
			replies := relayOK(t, profileUser(t, server.URL, "relay-test-secret"), []string{
				relayInit("2025-11-25"),
				relayCall(2, "vecnet_peers", map[string]any{}),
				relayCall(3, "vecnet_peers", map[string]any{}),
				relayLine(4, "tools/call", map[string]any{"name": "vecnet_peers"}),
			})
			relayIDs(t, replies, 1, 2, 3, 4)
			if replies[1].Error == nil {
				t.Fatalf("call 2 was answered without a session: %+v", replies[1])
			}
			for _, r := range replies[2:] {
				if r.Error != nil || string(r.Result) != `{"ok":true}` {
					t.Fatalf("call after the failed initialize: %+v", r.Error)
				}
			}
			if n := inits.Load(); n != 3 {
				t.Fatalf("initializes = %d, want 3", n)
			}
		})
	}
}

func TestMCPRelayOverlongLine(t *testing.T) {
	server := relayFake(t, func(w http.ResponseWriter, r *http.Request) {
		relayResult(w, relayRequest(t, r)["id"], map[string]any{"ok": true})
	})
	code, out, errs := relayRun(t, profileUser(t, server.URL, "relay-test-secret"), relayLine(1, "ping", nil)+"\n"+strings.Repeat("x", 300<<10)+"\n")
	if code != 1 || !strings.Contains(errs, "mcp: cannot read input") {
		t.Fatalf("exit %d, stderr %q", code, errs)
	}
	relayIDs(t, relayReplies(t, out), 1)
}

// A real hub's subscription: calls are answered beside it, its hints arrive,
// a cancelled one is closed on the hub, and the end of stdin ends the rest.
func TestMCPRelayListenOnHub(t *testing.T) {
	env := testhub.Start(t)
	a, secret := env.NewPeer("session", "A")
	_, bSecret := env.NewPeer("session", "B")
	inbox := map[string]any{"notifications": map[string]any{"resourceSubscriptions": []string{"vecnet://peer/" + a + "/inbox"}}}
	s := openRelayRun(t, profileUser(t, env.URL, secret))
	// The hub allows 16 open subscriptions per credential.
	for id := 1; id <= 16; id++ {
		s.send(relayCurrent(id, "subscriptions/listen", inbox))
		waitLine(t, &s.out, regexp.MustCompile(fmt.Sprintf(`acknowledged.*"io.modelcontextprotocol/subscriptionId":%d[,}]`, id)), 10*time.Second)
	}
	s.send(relayCurrent(20, "tools/call", map[string]any{"name": "vecnet_whoami", "arguments": map[string]any{}}))
	waitLine(t, &s.out, regexp.MustCompile(`"id":20,"result"`), 10*time.Second)
	profileUser(t, env.URL, bSecret).send(a, "hello", "--hold")
	waitLine(t, &s.out, regexp.MustCompile(`notifications/resources/updated`), 10*time.Second)
	s.send(relayCurrent(21, "subscriptions/listen", inbox))
	waitLine(t, &s.out, regexp.MustCompile(`"id":21,.*too many open listen streams|too many open listen streams.*"id":21`), 10*time.Second)
	s.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`)
	// The hub notices the closed stream on its own time.
	deadline := time.Now().Add(10 * time.Second)
	for id := 22; ; id++ {
		s.send(relayCurrent(id, "subscriptions/listen", inbox))
		line := waitLine(t, &s.out, regexp.MustCompile(fmt.Sprintf(`"id":%d,|acknowledged.*"io.modelcontextprotocol/subscriptionId":%d[,}]`, id, id)), 10*time.Second)
		if strings.Contains(line, "acknowledged") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the cancelled subscription still holds its place: %s", line)
		}
		time.Sleep(50 * time.Millisecond)
	}
	s.stdin.Close()
	s.exits(5 * time.Second) // well inside the grace for ordinary requests
	if s.errs.String() != "" {
		t.Fatalf("stderr = %q", s.errs.String())
	}
	relayReplies(t, s.out.String())
}
