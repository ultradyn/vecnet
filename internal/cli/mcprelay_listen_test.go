package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type relayBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *relayBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *relayBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// bubbleRelay is a relay inside a synctest bubble, with a function in place
// of the hub: its minutes pass at once, and exactly.
type bubbleRelay struct {
	t         *testing.T
	relay     *mcpRelay
	out, errs relayBuffer
	stdin     *io.PipeWriter
	signal    context.CancelFunc
	done      chan struct{}
	err       error

	mu    sync.Mutex
	calls []string // "method id" of each POST
}

type relayWriter func([]byte) (int, error)

func (f relayWriter) Write(p []byte) (int, error) { return f(p) }

type bubbleHub func(ctx context.Context, msg mcpRelayMessage) (*http.Response, error)

func startBubbleRelay(t *testing.T, hub bubbleHub) *bubbleRelay {
	t.Helper()
	return startBubbleRelayOn(t, hub, func(s *bubbleRelay) io.Writer { return &s.out })
}

func startBubbleRelayOn(t *testing.T, hub bubbleHub, stdout func(*bubbleRelay) io.Writer) *bubbleRelay {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	reader, writer := io.Pipe()
	s := &bubbleRelay{t: t, stdin: writer, signal: cancel, done: make(chan struct{})}
	c := newClient("http://localhost", "test")
	c.hc.Transport = relayRoundTrip(func(req *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(req.Body)
		var msg mcpRelayMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Error(err)
		}
		s.mu.Lock()
		s.calls = append(s.calls, msg.Method+" "+string(msg.ID))
		s.mu.Unlock()
		return hub(req.Context(), msg)
	})
	s.relay = &mcpRelay{a: &app{ctx: ctx, stdin: reader, stdout: stdout(s), stderr: &s.errs}, c: c}
	go func() {
		s.err = s.relay.run()
		close(s.done)
	}()
	t.Cleanup(func() { cancel(); writer.Close(); <-s.done })
	return s
}

func (s *bubbleRelay) send(id int, method, params string) {
	s.t.Helper()
	if _, err := fmt.Fprintf(s.stdin, `{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`+"\n", id, method, params); err != nil {
		s.t.Fatal(err)
	}
}

func (s *bubbleRelay) posted(call string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, got := range s.calls {
		if got == call {
			n++
		}
	}
	return n
}

// ended reports whether the relay has returned, once every goroutine idles.
func (s *bubbleRelay) ended() bool {
	synctest.Wait()
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

func bubbleAnswer(msg mcpRelayMessage) *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{}}`, msg.ID)))}
}

// bubbleStream answers with frames and then holds the stream until ctx ends.
func bubbleStream(ctx context.Context, frames string) *http.Response {
	reader, writer := io.Pipe()
	go func() {
		_, _ = io.WriteString(writer, frames)
		<-ctx.Done()
		writer.CloseWithError(ctx.Err())
	}()
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: reader}
}

func bubbleAck(msg mcpRelayMessage) string {
	return fmt.Sprintf(`data: {"jsonrpc":"2.0","method":"notifications/subscriptions/acknowledged","params":{"_meta":{"subscriptionId":%s},"notifications":{"resourceSubscriptions":["vecnet://inbox"]}}}`+"\n\n", msg.ID)
}

const relayUnreachable = `{"error":{"code":-32603,"message":"vecnet relay: hub unreachable"},"id":%d,"jsonrpc":"2.0"}` + "\n"

func TestMCPRelayStalledCallHasDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := startBubbleRelay(t, func(ctx context.Context, msg mcpRelayMessage) (*http.Response, error) {
			if msg.Method == "tools/call" {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return bubbleAnswer(msg), nil
		})
		s.send(1, "tools/call", `{"name":"vecnet_send"}`)
		s.send(2, "ping", `{}`)
		time.Sleep(requestTimeout - time.Second)
		synctest.Wait()
		if out := s.out.String(); out != "" {
			t.Fatalf("answered early: %s", out)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if out := s.out.String(); out != fmt.Sprintf(relayUnreachable, 1)+`{"jsonrpc":"2.0","id":2,"result":{}}`+"\n" {
			t.Fatalf("stdout = %s", out)
		}
		if n := s.posted("tools/call 1"); n != 1 {
			t.Fatalf("the call was sent %d times", n)
		}
	})
}

// The answer is out, but the hub keeps its stream open: the deadline must
// free the relay without a second response for the same id.
func TestMCPRelayDeadlineAfterFinalAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := startBubbleRelay(t, func(ctx context.Context, msg mcpRelayMessage) (*http.Response, error) {
			if msg.Method == "tools/call" {
				return bubbleStream(ctx, `data: {"jsonrpc":"2.0","id":1,"result":{"ok":true}}`+"\n\n"), nil
			}
			return bubbleAnswer(msg), nil
		})
		s.send(1, "tools/call", `{"name":"vecnet_send"}`)
		s.send(2, "ping", `{}`)
		time.Sleep(requestTimeout)
		synctest.Wait()
		if out := s.out.String(); out != `{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`+"\n"+`{"jsonrpc":"2.0","id":2,"result":{}}`+"\n" {
			t.Fatalf("stdout = %s", out)
		}
	})
}

func TestMCPRelayInputEndGrace(t *testing.T) {
	t.Run("stalled call with another behind it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := startBubbleRelay(t, func(ctx context.Context, _ mcpRelayMessage) (*http.Response, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			})
			s.send(1, "tools/call", `{"name":"vecnet_send"}`)
			s.send(2, "tools/call", `{"name":"vecnet_send"}`)
			s.stdin.Close()
			time.Sleep(10*time.Second - time.Millisecond)
			if s.ended() {
				t.Fatal("the running call got no grace after stdin ended")
			}
			time.Sleep(time.Millisecond)
			if !s.ended() {
				t.Fatal("relay still running 10 s after stdin ended")
			}
			if out := s.out.String(); s.err != nil || out != fmt.Sprintf(relayUnreachable, 1)+fmt.Sprintf(relayUnreachable, 2) {
				t.Fatalf("err %v, stdout %s", s.err, out)
			}
			if n := s.posted("tools/call 1") + s.posted("tools/call 2"); n != 1 {
				t.Fatalf("calls sent = %d, want only the first", n)
			}
		})
	})
	t.Run("slow answers", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := startBubbleRelay(t, func(_ context.Context, msg mcpRelayMessage) (*http.Response, error) {
				time.Sleep(8 * time.Second)
				return bubbleAnswer(msg), nil
			})
			for id := 1; id <= 3; id++ {
				s.send(id, "tools/call", `{"name":"vecnet_send"}`)
			}
			s.stdin.Close()
			time.Sleep(24 * time.Second)
			if !s.ended() || s.err != nil {
				t.Fatalf("relay did not end after its last answer: %v", s.err)
			}
			if n := strings.Count(s.out.String(), `"result":{}`); n != 3 {
				t.Fatalf("answers = %d, want 3: %s", n, s.out.String())
			}
		})
	})
}

func TestMCPRelayServesWhileListening(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := startBubbleRelay(t, func(ctx context.Context, msg mcpRelayMessage) (*http.Response, error) {
			if msg.Method == "subscriptions/listen" {
				return bubbleStream(ctx, bubbleAck(msg)), nil
			}
			return bubbleAnswer(msg), nil
		})
		s.send(1, "subscriptions/listen", `{}`)
		synctest.Wait()
		s.send(2, "tools/call", `{"name":"vecnet_whoami"}`)
		synctest.Wait()
		if out := s.out.String(); !strings.Contains(out, "acknowledged") || !strings.Contains(out, `"id":2,"result"`) {
			t.Fatalf("stdout = %s", out)
		}
		// Longer than any ordinary request may take.
		time.Sleep(time.Hour)
		if s.ended() || s.posted("subscriptions/listen 1") != 1 {
			t.Fatal("the subscription did not stay open")
		}
		before := s.out.String()
		s.stdin.Close()
		if !s.ended() || s.err != nil {
			t.Fatalf("the subscription outlived stdin: %v", s.err)
		}
		if s.out.String() != before {
			t.Fatalf("the ended subscription was answered: %s", s.out.String())
		}
	})
}

func TestMCPRelayInputEndStopsListenDuringCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		listenEnded := make(chan time.Time, 1)
		s := startBubbleRelay(t, func(ctx context.Context, msg mcpRelayMessage) (*http.Response, error) {
			if msg.Method == "subscriptions/listen" {
				context.AfterFunc(ctx, func() { listenEnded <- time.Now() })
				return bubbleStream(ctx, bubbleAck(msg)), nil
			}
			time.Sleep(8 * time.Second)
			return bubbleAnswer(msg), nil
		})
		s.send(1, "subscriptions/listen", `{}`)
		s.send(2, "tools/call", `{"name":"vecnet_send"}`)
		synctest.Wait()
		closed := time.Now()
		s.stdin.Close()
		time.Sleep(8 * time.Second)
		if !s.ended() {
			t.Fatal("relay still running after its last answer")
		}
		if at := <-listenEnded; !at.Equal(closed) {
			t.Fatalf("the subscription ended %v after stdin", at.Sub(closed))
		}
		if !strings.Contains(s.out.String(), `"id":2,"result"`) {
			t.Fatalf("stdout = %s", s.out.String())
		}
	})
}

// A slow reader of stdout is not a hub that answers nothing: what waits
// behind the answer it holds up is still sent.
func TestMCPRelayInputEndGraceDuringWrite(t *testing.T) {
	for _, name := range []string{"stdin ends before the write", "stdin ends during the write"} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				first := true
				s := startBubbleRelayOn(t, func(_ context.Context, msg mcpRelayMessage) (*http.Response, error) {
					if string(msg.ID) == "1" {
						time.Sleep(time.Second)
					}
					return bubbleAnswer(msg), nil
				}, func(s *bubbleRelay) io.Writer {
					return relayWriter(func(p []byte) (int, error) {
						if first {
							first = false
							time.Sleep(12 * time.Second)
						}
						return s.out.Write(p)
					})
				})
				for id := 1; id <= 3; id++ {
					s.send(id, "ping", `{}`)
				}
				if name == "stdin ends during the write" {
					time.Sleep(2 * time.Second)
				}
				s.stdin.Close()
				<-s.done
				if out := s.out.String(); s.err != nil || strings.Count(out, `"result":{}`) != 3 {
					t.Fatalf("err %v, stdout %s", s.err, out)
				}
			})
		})
	}
	t.Run("writes do not restart it", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := startBubbleRelay(t, func(ctx context.Context, _ mcpRelayMessage) (*http.Response, error) {
				select {
				case <-time.After(4 * time.Second):
					return nil, errors.New("connection refused")
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			})
			for id := 1; id <= 5; id++ {
				s.send(id, "tools/call", `{"name":"vecnet_send"}`)
			}
			s.stdin.Close()
			time.Sleep(mcpInputGrace)
			if !s.ended() || strings.Count(s.out.String(), "hub unreachable") != 5 {
				t.Fatalf("ended %v, stdout %s", s.ended(), s.out.String())
			}
		})
	})
	t.Run("a call that stalls after the write", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := startBubbleRelayOn(t, func(ctx context.Context, msg mcpRelayMessage) (*http.Response, error) {
				if string(msg.ID) == "1" {
					return bubbleAnswer(msg), nil
				}
				<-ctx.Done()
				return nil, ctx.Err()
			}, func(s *bubbleRelay) io.Writer {
				return relayWriter(func(p []byte) (int, error) {
					time.Sleep(12 * time.Second)
					return s.out.Write(p)
				})
			})
			s.send(1, "ping", `{}`)
			s.send(2, "tools/call", `{"name":"vecnet_send"}`)
			s.stdin.Close()
			time.Sleep(12*time.Second + mcpInputGrace + 12*time.Second)
			if !s.ended() || !strings.HasSuffix(s.out.String(), fmt.Sprintf(relayUnreachable, 2)) {
				t.Fatalf("ended %v, stdout %s", s.ended(), s.out.String())
			}
		})
	})
}

// Many requests wait behind a stalled one: the end of stdin must show all the
// same, or neither the subscription nor the relay ends in time.
func TestMCPRelayInputEndShowsBehindLongQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		listenEnded := make(chan time.Time, 1)
		s := startBubbleRelay(t, func(ctx context.Context, msg mcpRelayMessage) (*http.Response, error) {
			if msg.Method == "subscriptions/listen" {
				context.AfterFunc(ctx, func() { listenEnded <- time.Now() })
				return bubbleStream(ctx, bubbleAck(msg)), nil
			}
			<-ctx.Done()
			return nil, ctx.Err()
		})
		s.send(1, "subscriptions/listen", `{}`)
		synctest.Wait()
		closed := time.Now()
		go func() {
			for id := 2; id <= 1001; id++ {
				_, _ = fmt.Fprintf(s.stdin, `{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"vecnet_send"}}`+"\n", id)
			}
			s.stdin.Close()
		}()
		<-s.done
		if at := <-listenEnded; !at.Equal(closed) {
			t.Errorf("the subscription ended %v after stdin", at.Sub(closed))
		}
		if took := time.Since(closed).Round(time.Second); s.err != nil || took != mcpInputGrace {
			t.Errorf("relay ended %v after stdin: %v", took, s.err)
		}
		if n := strings.Count(s.out.String(), "hub unreachable"); n != 1000 {
			t.Errorf("answers = %d, want 1000", n)
		}
	})
}

// What waits behind a stalled request is bounded, in order and complete.
func TestMCPRelayReadAheadIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const size, count = 64 << 10, 400
		in, out := make(chan []byte), make(chan []byte)
		go mcpReadAhead(t.Context(), in, out)
		var sent atomic.Int32
		go func() {
			defer close(in)
			for i := range count {
				line := make([]byte, size)
				copy(line, fmt.Sprintf("%d ", i))
				in <- line
				sent.Add(1)
			}
		}()
		synctest.Wait()
		if n := sent.Load(); n < mcpInputAhead/size-1 || n > mcpInputAhead/size+1 {
			t.Errorf("lines read ahead = %d, want about %d", n, mcpInputAhead/size)
		}
		next := 0
		for line := range out {
			if len(line) != size || !bytes.HasPrefix(line, fmt.Appendf(nil, "%d ", next)) {
				t.Fatalf("line %d has %d bytes and starts with %q", next, len(line), line[:8])
			}
			next++
		}
		if next != count {
			t.Fatalf("lines = %d, want %d", next, count)
		}
	})
}

// The hub acknowledges the subscription only after stdin ended: nobody is
// left to hear from it.
func TestMCPRelayListenAcknowledgedAfterInputEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := startBubbleRelay(t, func(ctx context.Context, msg mcpRelayMessage) (*http.Response, error) {
			time.Sleep(3 * time.Second)
			return bubbleStream(ctx, bubbleAck(msg)), nil
		})
		s.send(1, "subscriptions/listen", `{}`)
		s.stdin.Close()
		time.Sleep(3 * time.Second)
		if !s.ended() || s.err != nil {
			t.Fatalf("the subscription outlived its acknowledgement: %v", s.err)
		}
		if out := s.out.String(); strings.Count(out, "\n") != 1 || !strings.Contains(out, "acknowledged") {
			t.Fatalf("stdout = %s", out)
		}
	})
}

func TestMCPRelaySignalEndsListen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := startBubbleRelay(t, func(ctx context.Context, msg mcpRelayMessage) (*http.Response, error) {
			return bubbleStream(ctx, bubbleAck(msg)), nil
		})
		s.send(1, "subscriptions/listen", `{}`)
		synctest.Wait()
		before := s.out.String()
		s.signal()
		if !s.ended() || s.err != nil || s.out.String() != before {
			t.Fatalf("ended=%v err=%v stdout=%s", s.ended(), s.err, s.out.String())
		}
	})
}

func TestMCPRelaySignalEndsCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := startBubbleRelay(t, func(ctx context.Context, _ mcpRelayMessage) (*http.Response, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		})
		s.send(1, "tools/call", `{"name":"vecnet_send"}`)
		s.send(2, "tools/call", `{"name":"vecnet_send"}`)
		synctest.Wait()
		s.signal()
		if !s.ended() || s.err != nil || s.out.String() != "" || s.errs.String() != "" {
			t.Fatalf("ended=%v err=%v stdout=%s stderr=%s", s.ended(), s.err, s.out.String(), s.errs.String())
		}
	})
}

// A client that stopped reading stdout holds up the write, but not the exit.
func TestMCPRelaySignalEndsRelayWithStuckStdout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stdin, input := io.Pipe()
		defer input.Close()
		unread, stdout := io.Pipe()
		defer unread.Close()
		c := newClient("http://localhost", "test")
		c.hc.Transport = relayRoundTrip(func(*http.Request) (*http.Response, error) {
			return bubbleAnswer(mcpRelayMessage{ID: json.RawMessage("1")}), nil
		})
		done := make(chan error, 1)
		go func() {
			done <- (&mcpRelay{a: &app{ctx: ctx, stdin: stdin, stdout: stdout, stderr: io.Discard}, c: c}).run()
		}()
		_, _ = io.WriteString(input, `{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n")
		synctest.Wait()
		signalled := time.Now()
		cancel()
		if err := <-done; err != nil || time.Since(signalled) >= 3*time.Second {
			t.Fatalf("run = %v, %v after the signal", err, time.Since(signalled))
		}
	})
}

// The error of a request that a signal cut off must not reach stdout, however
// early that request notices the signal.
func TestMCPRelayWritesNothingAfterSignal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var out bytes.Buffer
	r := &mcpRelay{a: &app{ctx: ctx, stdout: &out, stderr: io.Discard}}
	cancel()
	if err := r.replyError(json.RawMessage("1"), context.Canceled); err == nil || out.Len() != 0 {
		t.Fatalf("err %v, stdout %s", err, out.String())
	}
}

func TestMCPRelayCancelsListen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var open []string
		s := startBubbleRelay(t, func(ctx context.Context, msg mcpRelayMessage) (*http.Response, error) {
			if msg.Method != "subscriptions/listen" {
				return &http.Response{StatusCode: 202, Header: http.Header{}, Body: http.NoBody}, nil
			}
			id := string(msg.ID)
			mu.Lock()
			open = append(open, id)
			mu.Unlock()
			context.AfterFunc(ctx, func() {
				mu.Lock()
				defer mu.Unlock()
				// Only one: the id's next stream may already be listed.
				i := slices.Index(open, id)
				open = slices.Delete(open, i, i+1)
			})
			return bubbleStream(ctx, bubbleAck(msg)), nil
		})
		listening := func(want ...string) {
			t.Helper()
			synctest.Wait()
			mu.Lock()
			defer mu.Unlock()
			slices.Sort(open)
			if !slices.Equal(open, want) {
				t.Fatalf("open subscriptions = %v, want %v", open, want)
			}
		}
		line := func(line string) {
			t.Helper()
			if _, err := io.WriteString(s.stdin, line+"\n"); err != nil {
				t.Fatal(err)
			}
		}
		s.send(1, "subscriptions/listen", `{}`)
		line(`{"jsonrpc":"2.0","id":"a","method":"subscriptions/listen"}`)
		line(`{"jsonrpc":"2.0","id":"1","method":"subscriptions/listen"}`)
		listening(`"1"`, `"a"`, `1`)

		// An id that names no subscription is the hub's business, as before.
		line(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":7}}`)
		listening(`"1"`, `"a"`, `1`)
		if n := s.posted("notifications/cancelled "); n != 1 {
			t.Fatalf("foreign cancellations forwarded = %d", n)
		}
		before := s.out.String()
		line(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1,"reason":"done"}}`)
		listening(`"1"`, `"a"`)
		line(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"a"}}`)
		listening(`"1"`)
		if s.out.String() != before || s.posted("notifications/cancelled ") != 1 {
			t.Fatalf("a cancelled subscription was answered or forwarded: %s", s.out.String())
		}
		// Its id is free again at once.
		line(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"1"}}`)
		line(`{"jsonrpc":"2.0","id":"1","method":"subscriptions/listen"}`)
		listening(`"1"`)
		if strings.Contains(s.out.String(), `"error"`) {
			t.Fatalf("stdout = %s", s.out.String())
		}
	})
}

// Frames of a cancelled stream that are still under way come out before the
// next line is served, so they cannot pass for those of the id's next stream.
func TestMCPRelayCancelWaitsForOldStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const late = `{"jsonrpc":"2.0","method":"notifications/resources/updated","params":{"uri":"vecnet://late"}}`
		streams := 0
		s := startBubbleRelay(t, func(ctx context.Context, msg mcpRelayMessage) (*http.Response, error) {
			streams++
			if streams > 1 {
				return bubbleStream(ctx, bubbleAck(msg)), nil
			}
			reader, writer := io.Pipe()
			go func() {
				_, _ = io.WriteString(writer, bubbleAck(msg))
				<-ctx.Done()
				time.Sleep(time.Second)
				_, _ = io.WriteString(writer, "data: "+late+"\n\n")
				writer.CloseWithError(ctx.Err())
			}()
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: reader}, nil
		})
		s.send(1, "subscriptions/listen", `{}`)
		synctest.Wait()
		if _, err := io.WriteString(s.stdin, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`+"\n"); err != nil {
			t.Fatal(err)
		}
		s.send(1, "subscriptions/listen", `{}`)
		time.Sleep(time.Minute)
		synctest.Wait()
		lines := strings.Split(strings.TrimSpace(s.out.String()), "\n")
		if len(lines) != 3 || lines[1] != late || !strings.Contains(lines[2], "acknowledged") {
			t.Fatalf("stdout = %s", s.out.String())
		}
	})
}

// A client may use the id again as soon as it reads the final answer.
func TestMCPRelayListenIDFreeAtFinalAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		open := -1
		s := startBubbleRelayOn(t, func(ctx context.Context, msg mcpRelayMessage) (*http.Response, error) {
			return bubbleStream(ctx, bubbleAck(msg)+`data: {"jsonrpc":"2.0","id":1,"result":{}}`+"\n\n"), nil
		}, func(s *bubbleRelay) io.Writer {
			return relayWriter(func(p []byte) (int, error) {
				if bytes.Contains(p, []byte(`"result"`)) {
					s.relay.listenMu.Lock()
					open = len(s.relay.listeners)
					s.relay.listenMu.Unlock()
				}
				return s.out.Write(p)
			})
		})
		s.send(1, "subscriptions/listen", `{}`)
		synctest.Wait()
		if open != 0 {
			t.Fatalf("open subscriptions at the final answer = %d; stdout %s", open, s.out.String())
		}
	})
}

// Subscriptions and requests write at the same time, to a stdout that lets
// others run in the middle of a line: each line must still come out whole.
func TestMCPRelayWritesWholeLines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const hint = `data: {"jsonrpc":"2.0","method":"notifications/resources/updated","params":{"uri":"vecnet://inbox"}}` + "\n\n"
		s := startBubbleRelayOn(t, func(ctx context.Context, msg mcpRelayMessage) (*http.Response, error) {
			if msg.Method == "subscriptions/listen" {
				return bubbleStream(ctx, bubbleAck(msg)+strings.Repeat(hint, 50)), nil
			}
			return bubbleAnswer(msg), nil
		}, func(s *bubbleRelay) io.Writer {
			return relayWriter(func(p []byte) (int, error) {
				_, _ = s.out.Write(p[:len(p)/2])
				for range 20 {
					runtime.Gosched()
				}
				_, _ = s.out.Write(p[len(p)/2:])
				return len(p), nil
			})
		})
		for id := 1; id <= 3; id++ {
			s.send(id, "subscriptions/listen", `{}`)
		}
		for id := 4; id <= 53; id++ {
			s.send(id, "ping", `{}`)
		}
		synctest.Wait()
		lines := strings.Split(strings.TrimSpace(s.out.String()), "\n")
		for _, line := range lines {
			if !json.Valid([]byte(line)) {
				t.Fatalf("mixed line: %s", line)
			}
		}
		if len(lines) != 3*51+50 {
			t.Fatalf("lines = %d, want %d", len(lines), 3*51+50)
		}
	})
}

func TestMCPRelayRefusesOpenListenID(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := startBubbleRelay(t, func(ctx context.Context, msg mcpRelayMessage) (*http.Response, error) {
			return bubbleStream(ctx, bubbleAck(msg)), nil
		})
		s.send(1, "subscriptions/listen", `{}`)
		synctest.Wait()
		before := s.out.String()
		s.send(1, "subscriptions/listen", `{}`)
		synctest.Wait()
		want := `{"error":{"code":-32602,"message":"a subscription with this id is already open"},"id":1,"jsonrpc":"2.0"}` + "\n"
		if got := strings.TrimPrefix(s.out.String(), before); got != want {
			t.Fatalf("answer = %s", got)
		}
		if n := s.posted("subscriptions/listen 1"); n != 1 {
			t.Fatalf("subscriptions sent = %d", n)
		}
	})
}

// A subscription the hub refuses ends with that answer and frees its id.
func TestMCPRelayListenRefusedByHub(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := startBubbleRelay(t, func(_ context.Context, msg mcpRelayMessage) (*http.Response, error) {
			return &http.Response{StatusCode: 403, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"forbidden","message":"private"}}`))}, nil
		})
		want := `{"error":{"code":-32603,"message":"vecnet relay: hub answered 403 forbidden"},"id":1,"jsonrpc":"2.0"}` + "\n"
		for i := 1; i <= 2; i++ {
			s.send(1, "subscriptions/listen", `{}`)
			synctest.Wait()
			if got := s.out.String(); got != strings.Repeat(want, i) {
				t.Fatalf("answers = %s", got)
			}
		}
	})
}

func TestMCPRelayReportsOutageOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		down, streams := false, []context.CancelFunc{}
		s := startBubbleRelay(t, func(ctx context.Context, msg mcpRelayMessage) (*http.Response, error) {
			mu.Lock()
			defer mu.Unlock()
			if down {
				return nil, &net.OpError{Op: "dial", Err: errors.New("connection refused")}
			}
			ctx, cancel := context.WithCancel(ctx)
			streams = append(streams, cancel)
			return bubbleStream(ctx, bubbleAck(msg)), nil
		})
		for id := 1; id <= 3; id++ {
			s.send(id, "subscriptions/listen", `{}`)
		}
		synctest.Wait()
		mu.Lock()
		down = true
		for _, end := range streams {
			end()
		}
		mu.Unlock()
		time.Sleep(5 * time.Minute)
		mu.Lock()
		down = false
		mu.Unlock()
		time.Sleep(time.Minute)
		synctest.Wait()
		errs := s.errs.String()
		if strings.Count(errs, "hub unreachable for") != 1 || strings.Count(errs, "reconnected after") != 1 {
			t.Fatalf("stderr = %s", errs)
		}
		// One retry loop at its longest pause (16 to 24 s) reports at most 15
		// times in the four minutes that follow the first one.
		if n := strings.Count(errs, "hub unavailable; reconnecting"); n < 5 || n > 15 {
			t.Fatalf("details printed %d times: %s", n, errs)
		}
		if n := strings.Count(s.out.String(), "notifications/resources/updated"); n != 3 {
			t.Fatalf("catch-up hints = %d, want one per subscription: %s", n, s.out.String())
		}
	})
}

// Piped input ends before the hub has answered: a filter with nothing to
// wait for still gets its acknowledgement and result.
func TestMCPRelayPipedListenIsAnswered(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const ack = `{"jsonrpc":"2.0","method":"notifications/subscriptions/acknowledged","params":{"notifications":{}}}`
		const final = `{"jsonrpc":"2.0","id":1,"result":{}}`
		s := startBubbleRelay(t, func(context.Context, mcpRelayMessage) (*http.Response, error) {
			time.Sleep(3 * time.Second)
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}},
				Body: io.NopCloser(strings.NewReader("data: " + ack + "\n\ndata: " + final + "\n\n"))}, nil
		})
		s.send(1, "subscriptions/listen", `{}`)
		s.stdin.Close()
		time.Sleep(3 * time.Second)
		if !s.ended() || s.err != nil || s.out.String() != ack+"\n"+final+"\n" {
			t.Fatalf("err %v, stdout %s", s.err, s.out.String())
		}
	})
}

// A request that succeeds between the retries of a subscription neither ends
// the outage nor starts another one.
func TestMCPRelayOutageWithWorkingCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := startBubbleRelay(t, func(_ context.Context, msg mcpRelayMessage) (*http.Response, error) {
			if msg.Method == "subscriptions/listen" {
				return &http.Response{StatusCode: 503, Header: http.Header{}, Body: http.NoBody}, nil
			}
			return bubbleAnswer(msg), nil
		})
		s.send(1, "subscriptions/listen", `{}`)
		for id := 2; id <= 31; id++ {
			time.Sleep(2 * time.Second)
			s.send(id, "ping", `{}`)
		}
		synctest.Wait()
		if errs := s.errs.String(); strings.Count(errs, "hub unreachable for") != 1 || strings.Contains(errs, "reconnected") {
			t.Fatalf("stderr = %s", errs)
		}
		// The hub answered the last call, so the outage ends with the
		// subscription.
		if _, err := io.WriteString(s.stdin, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`+"\n"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if n := strings.Count(s.errs.String(), "reconnected after"); n != 1 {
			t.Fatalf("stderr = %s", s.errs.String())
		}
	})
}

// One subscription is back and the other ends while it still retries. That
// ends the outage: the next one must not be counted from this one's start.
func TestMCPRelayOutageEndsWithLastFailingListen(t *testing.T) {
	for _, tc := range []struct {
		name      string
		down      time.Duration // until subscription 2 ends
		refused   bool          // by the hub, else cancelled by the client
		announced int
	}{
		{name: "short", down: 4 * time.Second},
		{name: "cancelled", down: time.Minute, announced: 1},
		{name: "refused", down: time.Minute, refused: true, announced: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var mu sync.Mutex
				var first context.CancelFunc // ends the stream of subscription 1
				var firstDown bool
				second := http.StatusServiceUnavailable
				s := startBubbleRelay(t, func(ctx context.Context, msg mcpRelayMessage) (*http.Response, error) {
					mu.Lock()
					defer mu.Unlock()
					if string(msg.ID) == "2" {
						return &http.Response{StatusCode: second, Header: http.Header{"Content-Type": {"text/event-stream"}},
							Body: io.NopCloser(strings.NewReader(bubbleAck(msg)))}, nil
					}
					if firstDown {
						return nil, &net.OpError{Op: "dial", Err: errors.New("connection refused")}
					}
					ctx, first = context.WithCancel(ctx)
					return bubbleStream(ctx, bubbleAck(msg)), nil
				})
				// blip takes subscription 1 down for half a second.
				blip := func() {
					mu.Lock()
					firstDown = true
					first()
					mu.Unlock()
					time.Sleep(500 * time.Millisecond)
					mu.Lock()
					firstDown = false
					mu.Unlock()
				}
				s.send(1, "subscriptions/listen", `{}`)
				synctest.Wait()
				s.send(2, "subscriptions/listen", `{}`)
				blip()
				time.Sleep(tc.down - 500*time.Millisecond)
				if tc.refused {
					mu.Lock()
					second = http.StatusForbidden
					mu.Unlock()
					time.Sleep(time.Minute)
				} else if _, err := io.WriteString(s.stdin, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":2}}`+"\n"); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				before := s.errs.String()
				if strings.Count(before, "hub unreachable for") != tc.announced || strings.Count(before, "reconnected after") != tc.announced {
					t.Errorf("stderr = %s", before)
				}
				time.Sleep(time.Hour)
				blip()
				time.Sleep(time.Minute)
				synctest.Wait()
				if after := strings.TrimPrefix(s.errs.String(), before); after != "" {
					t.Errorf("half a second an hour later was reported: %s", after)
				}
			})
		})
	}
}

// The end of a subscription says nothing about the hub by itself: an outage
// goes on until the hub answers something.
func TestMCPRelayOutageOutlivesCancelledListen(t *testing.T) {
	for name, streaming := range map[string]bool{"subscription down": false, "requests down": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var up atomic.Bool
				s := startBubbleRelay(t, func(ctx context.Context, msg mcpRelayMessage) (*http.Response, error) {
					if msg.Method == "subscriptions/listen" && streaming {
						return bubbleStream(ctx, bubbleAck(msg)), nil
					}
					if !up.Load() {
						return nil, &net.OpError{Op: "dial", Err: errors.New("connection refused")}
					}
					return bubbleAnswer(msg), nil
				})
				s.send(1, "subscriptions/listen", `{}`)
				if streaming {
					s.send(2, "subscriptions/listen", `{}`)
				}
				synctest.Wait()
				for id := 3; id <= 8; id++ {
					s.send(id, "ping", `{}`)
				}
				time.Sleep(time.Minute)
				if _, err := io.WriteString(s.stdin, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`+"\n"); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if errs := s.errs.String(); strings.Count(errs, "hub unreachable for") != 1 || strings.Contains(errs, "reconnected") {
					t.Fatalf("stderr = %s", errs)
				}
				up.Store(true)
				s.send(9, "ping", `{}`)
				synctest.Wait()
				if n := strings.Count(s.errs.String(), "reconnected after"); n != 1 {
					t.Fatalf("stderr = %s", s.errs.String())
				}
			})
		})
	}
}

// A proxy takes the event stream request and never answers it: the wait must
// give up on that connection after the usual silence and try another.
func TestMCPRelayWaitRetriesStreamWithoutHeaders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var streams []time.Duration
		start := time.Now()
		c := newClient("http://localhost", "test")
		c.hc.Transport = relayRoundTrip(func(req *http.Request) (*http.Response, error) {
			streams = append(streams, time.Since(start))
			if len(streams) == 1 {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			return bubbleStream(req.Context(), `data: {"cursor":"e1.1","type":"delivery","data":{"message":{"priority":"wake"}}}`+"\n\n"), nil
		})
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		r := &mcpRelay{a: &app{ctx: ctx, stdout: io.Discard, stderr: io.Discard}, c: c}
		status, err := r.wait(ctx)
		if err != nil || status != "message_available" {
			t.Fatalf("wait = %q, %v after %v", status, err, time.Since(start))
		}
		// The retry follows the silence limit and one backoff pause.
		if len(streams) != 2 || streams[1] < watchSilence || streams[1] > watchSilence+2*time.Second {
			t.Fatalf("streams opened at %v", streams)
		}
	})
}

// The limit is for the headers only: a stream that keeps sending stays open.
func TestMCPRelayWaitKeepsLiveStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		streams := 0
		c := newClient("http://localhost", "test")
		c.hc.Transport = relayRoundTrip(func(req *http.Request) (*http.Response, error) {
			streams++
			time.Sleep(watchSilence - time.Second)
			reader, writer := io.Pipe()
			go func() {
				for range 20 {
					time.Sleep(15 * time.Second)
					_, _ = io.WriteString(writer, ": hb\n\n")
				}
				_, _ = io.WriteString(writer, `data: {"cursor":"e1.1","type":"delivery","data":{"message":{"priority":"wake"}}}`+"\n\n")
				<-req.Context().Done()
				writer.CloseWithError(req.Context().Err())
			}()
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: reader}, nil
		})
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		r := &mcpRelay{a: &app{ctx: ctx, stdout: io.Discard, stderr: io.Discard}, c: c}
		if status, err := r.wait(ctx); err != nil || status != "message_available" || streams != 1 {
			t.Fatalf("wait = %q, %v with %d streams", status, err, streams)
		}
	})
}

const bubbleWake = `data: {"cursor":"e1.5","type":"delivery","data":{"message":{"priority":"wake"}}}` + "\n\n"

// startBubbleAgy is a relay with the agy opt-in, and events in place of the
// hub's event stream.
func startBubbleAgy(t *testing.T, hub bubbleHub, events func(*http.Request) *http.Response) *bubbleRelay {
	t.Helper()
	s := startBubbleRelay(t, hub)
	s.relay.agy = true
	calls := s.relay.c.hc.Transport
	s.relay.c.hc.Transport = relayRoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet {
			return events(req), nil
		}
		return calls.RoundTrip(req)
	})
	return s
}

// The end of stdin ends a pending vecnet_wait at once, also while a stalled
// call keeps the relay running: a wake that comes then is not answered.
func TestMCPRelayInputEndStopsWaitDuringCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		waitEnded := make(chan time.Time, 1)
		s := startBubbleAgy(t, func(ctx context.Context, _ mcpRelayMessage) (*http.Response, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}, func(req *http.Request) *http.Response {
			context.AfterFunc(req.Context(), func() { waitEnded <- time.Now() })
			reader, writer := io.Pipe()
			go func() {
				select {
				case <-time.After(5 * time.Second):
					_, _ = io.WriteString(writer, bubbleWake)
					<-req.Context().Done()
				case <-req.Context().Done():
				}
				writer.CloseWithError(req.Context().Err())
			}()
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: reader}
		})
		s.send(1, "tools/call", `{"name":"vecnet_wait"}`)
		s.send(2, "tools/call", `{"name":"vecnet_send"}`)
		synctest.Wait()
		closed := time.Now()
		s.stdin.Close()
		<-s.done
		if at := <-waitEnded; !at.Equal(closed) {
			t.Errorf("the wait ended %v after stdin", at.Sub(closed))
		}
		if out := s.out.String(); s.err != nil || out != fmt.Sprintf(relayUnreachable, 2) {
			t.Errorf("err %v, stdout %s", s.err, out)
		}
	})
}

// Only an ack that succeeded, in the scope the waits read, says where the next
// wait starts. The stream's query shows it: a wake already announced is passed
// over in any case.
func TestMCPRelayAgyPlaceAfterAck(t *testing.T) {
	for _, tc := range []struct{ name, arguments, result, after string }{
		{"acked", `{"cursor":"e1.5"}`, `{}`, ""},
		{"refused", `{"cursor":"e1.5"}`, `{"isError":true}`, "e1.5"},
		{"another scope", `{"cursor":"e1.5","peer":"peer_X"}`, `{}`, "e1.5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var places []string
				s := startBubbleAgy(t, func(_ context.Context, msg mcpRelayMessage) (*http.Response, error) {
					answer := bubbleAnswer(msg)
					answer.Body = io.NopCloser(strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":%s}`, msg.ID, tc.result)))
					return answer, nil
				}, func(req *http.Request) *http.Response {
					after := req.URL.Query().Get("after")
					places = append(places, after)
					if after != "" {
						return bubbleStream(req.Context(), "")
					}
					return bubbleStream(req.Context(), bubbleWake)
				})
				s.send(1, "tools/call", `{"name":"vecnet_wait"}`)
				synctest.Wait()
				s.send(2, "tools/call", `{"name":"vecnet_ack","arguments":`+tc.arguments+`}`)
				synctest.Wait()
				s.send(3, "tools/call", `{"name":"vecnet_wait"}`)
				synctest.Wait()
				if out := s.out.String(); strings.Count(out, "message_available") != 1 || !strings.Contains(out, `"id":2`) {
					t.Fatalf("stdout = %s", out)
				}
				if len(places) != 2 || places[0] != "" || places[1] != tc.after {
					t.Fatalf("the waits started after %q, want the second one after %q", places, tc.after)
				}
			})
		})
	}
}
