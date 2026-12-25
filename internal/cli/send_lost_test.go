package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/XertroV/vecnet/internal/cli"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/testhub"
)

// lossyFront passes requests to a hub. answer sees each POST /v1/messages
// and may write its own answer or drop the connection; commit passes that
// request to the hub first.
type lossyFront struct {
	*httptest.Server
	mu     sync.Mutex
	bodies []string
	answer func(n int, w http.ResponseWriter, commit func() (int, []byte))
}

func newLossyFront(t *testing.T, hubURL string) *lossyFront {
	t.Helper()
	f := &lossyFront{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		pass := func() (int, []byte) {
			status, _, raw, err := proxyHub(hubURL, r, body)
			if err != nil {
				panic(http.ErrAbortHandler)
			}
			return status, raw
		}
		if r.Method == http.MethodPost && r.URL.Path == "/v1/messages" {
			f.mu.Lock()
			f.bodies = append(f.bodies, string(body))
			n, answer := len(f.bodies), f.answer
			f.mu.Unlock()
			if answer != nil {
				answer(n, w, pass)
				return
			}
		}
		status, raw := pass()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(raw)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *lossyFront) set(answer func(n int, w http.ResponseWriter, commit func() (int, []byte))) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answer, f.bodies = answer, nil
}

func (f *lossyFront) posted() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.bodies...)
}

// drop ends the connection without an answer.
func drop() { panic(http.ErrAbortHandler) }

// dropFirst commits every send and loses the first n answers.
func dropFirst(n int) func(int, http.ResponseWriter, func() (int, []byte)) {
	return func(i int, w http.ResponseWriter, commit func() (int, []byte)) {
		status, raw := commit()
		if i <= n {
			drop()
		}
		w.WriteHeader(status)
		_, _ = w.Write(raw)
	}
}

func messageCount(t *testing.T, env *testhub.Env) (n int) {
	t.Helper()
	if err := env.Hub.DB.QueryRow(`SELECT count(*) FROM messages`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

var hintedKey = regexp.MustCompile(`--idempotency-key '([^']+)'`)

const mayBeCommitted = "may already be committed"

func TestSendLostAnswerSendsOnce(t *testing.T) {
	env := testhub.Start(t)
	aID, aSec := env.NewPeer("session", "A")
	b, bSec := env.NewPeer("session", "B")
	front := newLossyFront(t, env.URL)
	a := profileUser(t, front.URL, aSec)
	direct := profileUser(t, env.URL, bSec)
	question := direct.send(aID, "question", "--hold")
	a.mustRun("inbox")
	file := filepath.Join(t.TempDir(), "note.txt")
	if err := os.WriteFile(file, []byte("attached"), 0o600); err != nil {
		t.Fatal(err)
	}

	for name, args := range map[string][]string{
		"send":   {"send", b, "once", "--hold"},
		"reply":  {"reply", question.MessageID, "once", "--hold"},
		"attach": {"send", b, "once", "--hold", "--attach", file},
	} {
		t.Run(name, func(t *testing.T) {
			before := messageCount(t, env)
			front.set(dropFirst(1))
			code, out, errs := a.run(args...)
			bodies := front.posted()
			if code != 0 || !strings.HasPrefix(out, "sent msg_") || strings.Contains(errs, mayBeCommitted) {
				t.Fatalf("one lost answer: exit %d %q %q", code, out, errs)
			}
			if len(bodies) != 2 || bodies[0] != bodies[1] || messageCount(t, env) != before+1 {
				t.Fatalf("one lost answer: %d messages from %q", messageCount(t, env)-before, bodies)
			}

			front.set(dropFirst(2))
			code, out, errs = a.run(args...)
			key := hintedKey.FindStringSubmatch(errs)
			if code != 3 || out != "" || !strings.Contains(errs, mayBeCommitted) || key == nil || !strings.Contains(errs, "--net 'p'") {
				t.Fatalf("lost answers: exit %d %q %q", code, out, errs)
			}
			if got := strings.Contains(errs, "409 idempotency_conflict"); got != (name == "attach") {
				t.Errorf("the hint mentions the attachment conflict: %v\n%s", got, errs)
			}
			if n := len(front.posted()); n != 2 {
				t.Fatalf("%d attempts, want 2", n)
			}
			front.set(nil)
			out = a.mustRun(append(append([]string(nil), args...), "--idempotency-key", key[1])...)
			if messageCount(t, env) != before+2 || !strings.HasPrefix(out, "sent msg_") {
				t.Fatalf("the hinted repeat left %d messages, want 1: %q", messageCount(t, env)-before-1, out)
			}
		})
	}
}

// A principal's send names its peer in the hint, since a repeat without --as
// is another request.
func TestSendLostAnswerHintNamesTheSender(t *testing.T) {
	env := testhub.Start(t)
	prn, secret := env.NewPrincipal("owner")
	from, _ := env.NewPeer("session", "From")
	to, _ := env.NewPeer("session", "To")
	if _, err := env.Hub.DB.Exec(`UPDATE peers SET prn_id = ? WHERE peer_id = ?`, prn, from); err != nil {
		t.Fatal(err)
	}
	front := newLossyFront(t, env.URL)
	front.set(dropFirst(2))
	u := profileUser(t, front.URL, secret)
	code, _, errs := u.run("--as", from, "send", to, "text", "--hold", "--idempotency-key", "my-key")
	if code != 3 || !strings.Contains(errs, "--net 'p' --as '"+from+"' --idempotency-key 'my-key'") {
		t.Fatalf("exit %d %q", code, errs)
	}
	if n := messageCount(t, env); n != 1 {
		t.Fatalf("%d messages, want 1", n)
	}
}

// The hint is for an unknown outcome only: never for a send that the hub
// refused, nor for one that never left this machine.
func TestSendHintOnlyForAnUnknownOutcome(t *testing.T) {
	const peer = "peer_00000000000000000000000002"
	refuse := func(status int, code string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { writeHubProblem(w, status, code, "refused") }
	}
	gateway := func(status int) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { http.Error(w, "<html>gateway</html>", status) }
	}
	lost := func(http.ResponseWriter) { drop() }
	for _, tc := range []struct {
		name    string
		answers []func(http.ResponseWriter)
		code    int
		hint    bool
	}{
		{"refused", []func(http.ResponseWriter){refuse(403, "scope_denied")}, 2, false},
		{"rate limited", []func(http.ResponseWriter){refuse(429, "rate_limited")}, 2, false},
		{"key already used", []func(http.ResponseWriter){refuse(409, "idempotency_conflict")}, 2, false},
		{"internal error", []func(http.ResponseWriter){refuse(500, "internal")}, 2, false},
		{"refused with a 503 of its own", []func(http.ResponseWriter){refuse(503, "blob_unavailable"), refuse(503, "blob_unavailable")}, 2, false},
		{"lost, then refused", []func(http.ResponseWriter){lost, refuse(403, "scope_denied")}, 2, false},
		{"lost, then refused with a 503", []func(http.ResponseWriter){lost, refuse(503, "blob_unavailable")}, 2, false},
		{"lost, then a refused credential", []func(http.ResponseWriter){lost, refuse(401, "unauthenticated")}, 2, true},
		{"lost, then a disabled sender", []func(http.ResponseWriter){lost, refuse(403, "forbidden")}, 2, true},
		{"lost, then a limited client", []func(http.ResponseWriter){lost, refuse(429, "client_rate_limited")}, 2, true},
		{"lost, then an internal error", []func(http.ResponseWriter){lost, refuse(500, "internal")}, 2, true},
		{"busy database", []func(http.ResponseWriter){refuse(503, "storage_busy"), refuse(503, "storage_busy")}, 2, false},
		{"lost, then a busy database", []func(http.ResponseWriter){lost, refuse(503, "storage_busy")}, 2, true},
		{"gateway status twice", []func(http.ResponseWriter){gateway(502), gateway(504)}, 2, true},
		{"gateway status, then lost", []func(http.ResponseWriter){gateway(503), lost}, 3, true},
		{"unreadable success", []func(http.ResponseWriter){func(w http.ResponseWriter) { io.WriteString(w, "<html>ok</html>") }}, 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			posts := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/messages" {
					http.NotFound(w, r)
					return
				}
				mu.Lock()
				posts++
				n := posts
				mu.Unlock()
				if n > len(tc.answers) {
					t.Errorf("attempt %d, want %d", n, len(tc.answers))
					n = len(tc.answers)
				}
				tc.answers[n-1](w)
			}))
			defer srv.Close()
			code, out, errs := profileUser(t, srv.URL, "synthetic-secret").run("send", peer, "text", "--hold")
			mu.Lock()
			defer mu.Unlock()
			if code != tc.code || out != "" || posts != len(tc.answers) {
				t.Fatalf("exit %d after %d attempts, want %d after %d: %q %q", code, posts, tc.code, len(tc.answers), out, errs)
			}
			if got := strings.Contains(errs, mayBeCommitted); got != tc.hint || got != hintedKey.MatchString(errs) {
				t.Fatalf("hint %v, want %v: %q", got, tc.hint, errs)
			}
		})
	}

	t.Run("no connection", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		u := profileUser(t, srv.URL, "synthetic-secret")
		srv.Close()
		if code, _, errs := u.run("send", peer, "text", "--hold"); code != 3 || strings.Contains(errs, mayBeCommitted) {
			t.Fatalf("exit %d %q", code, errs)
		}
	})
	t.Run("untrusted certificate", func(t *testing.T) {
		srv := httptest.NewUnstartedServer(http.NotFoundHandler())
		srv.Config.ErrorLog = log.New(io.Discard, "", 0)
		srv.StartTLS()
		defer srv.Close()
		if code, _, errs := profileUser(t, srv.URL, "synthetic-secret").run("send", peer, "text", "--hold"); code != 3 || strings.Contains(errs, mayBeCommitted) {
			t.Fatalf("exit %d %q", code, errs)
		}
	})
	t.Run("lost, then no connection", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/messages" {
				http.NotFound(w, r)
				return
			}
			srv.Listener.Close()
			drop()
		}))
		defer srv.Close()
		if code, _, errs := profileUser(t, srv.URL, "synthetic-secret").run("send", peer, "text", "--hold"); code != 3 || !strings.Contains(errs, mayBeCommitted) {
			t.Fatalf("exit %d %q", code, errs)
		}
	})
	// The hub's own 503 is repeated. No repeat below gets a request out.
	for _, tc := range []struct {
		name      string
		early     bool // Ctrl-C before the repeat looks for a connection
		interrupt bool // Ctrl-C while the repeat dials
		reuse     bool // the repeat first takes the kept connection, which is dead
	}{
		{name: "refused, then no connection"},
		{name: "refused, then interrupted at once", early: true},
		{name: "refused, then interrupted while dialling", interrupt: true},
		{name: "refused, then a dead connection and no other", reuse: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts, lateDials, deadWrites atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/messages" {
					http.NotFound(w, r)
					return
				}
				// The body arrives in a write of its own, before the connection dies.
				_, _ = io.Copy(io.Discard, r.Body)
				posts.Add(1)
				writeHubProblem(w, 503, "blob_unavailable", "refused")
			}))
			defer srv.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			transport := &http.Transport{DisableKeepAlives: !tc.reuse, DialContext: func(dialCtx context.Context, network, addr string) (net.Conn, error) {
				if posts.Load() == 0 {
					conn, err := new(net.Dialer).DialContext(dialCtx, network, addr)
					return &deadAfter{Conn: conn, posts: &posts, writes: &deadWrites}, err
				}
				lateDials.Add(1)
				if tc.interrupt {
					cancel()
					<-dialCtx.Done()
					return nil, dialCtx.Err()
				}
				return nil, &net.OpError{Op: "dial", Net: network, Err: errors.New("connection refused")}
			}}
			defer transport.CloseIdleConnections()
			old := http.DefaultTransport
			http.DefaultTransport = beforeRequest{transport, func() {
				if tc.early && posts.Load() > 0 {
					cancel()
				}
			}}
			defer func() { http.DefaultTransport = old }()

			want, message, dials := 3, "vecnet: network", int32(1)
			if tc.interrupt || tc.early {
				want, message = 1, "vecnet: interrupted"
			}
			if tc.early {
				dials = 0
			}
			var out, errs bytes.Buffer
			code := cli.RunContext(ctx, []string{"send", peer, "text", "--hold"}, strings.NewReader(""), &out, &errs, profileUser(t, srv.URL, "synthetic-secret").getenv)
			if code != want || !strings.Contains(errs.String(), message) || posts.Load() != 1 || lateDials.Load() != dials || (deadWrites.Load() > 0) != tc.reuse {
				t.Fatalf("exit %d, %d posts, %d dials and %d dead writes after the refusal: %q", code, posts.Load(), lateDials.Load(), deadWrites.Load(), errs.String())
			}
			if strings.Contains(errs.String(), mayBeCommitted) || hintedKey.MatchString(errs.String()) {
				t.Fatalf("a refused send is called committed: %q", errs.String())
			}
		})
	}
}

// The repeat of a refused send takes the kept connection just as the server
// closes it: nothing is written, and the transport looks for no other one. The
// connection is in memory, so that the bubble knows when the transport has seen
// its end.
func TestSendRefusedThenAConnectionThatClosed(t *testing.T) {
	u := profileUser(t, "http://127.0.0.1:1", "synthetic-secret")
	synctest.Test(t, func(t *testing.T) {
		var posts atomic.Int32
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/messages" {
				http.NotFound(w, r)
				return
			}
			_, _ = io.Copy(io.Discard, r.Body)
			posts.Add(1)
			writeHubProblem(w, 503, "blob_unavailable", "refused")
		})}
		dialled := make(pipeListener)
		go srv.Serve(dialled)
		defer srv.Close()
		var kept net.Conn
		closed := false
		transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
			client, server := net.Pipe()
			kept = server
			dialled <- server
			return client, nil
		}}
		defer transport.CloseIdleConnections()
		old := http.DefaultTransport
		// The connection of the request before goes back to the pool first, so
		// there is only one. It closes once: an attempt too many gets through and
		// is counted.
		http.DefaultTransport = beforeRequest{onConnection{transport, func() {
			if posts.Load() > 0 && !closed {
				closed = true
				kept.Close()
				synctest.Wait()
			}
		}}, synctest.Wait}
		defer func() { http.DefaultTransport = old }()
		var out, errs bytes.Buffer
		code := cli.RunContext(t.Context(), []string{"send", "peer_00000000000000000000000002", "text", "--hold"}, strings.NewReader(""), &out, &errs, u.getenv)
		if n := posts.Load(); n != 1 || code != 3 {
			t.Fatalf("exit %d after %d posts, want 3 after 1: %q", code, n, errs.String())
		}
		if strings.Contains(errs.String(), mayBeCommitted) || hintedKey.MatchString(errs.String()) {
			t.Fatalf("a refused send is called committed: %q", errs.String())
		}
	})
}

// pipeListener accepts the server's ends of in-memory connections.
type pipeListener chan net.Conn

func (l pipeListener) Accept() (net.Conn, error) {
	conn, ok := <-l
	if !ok {
		return nil, net.ErrClosed
	}
	return conn, nil
}
func (l pipeListener) Close() error { close(l); return nil }
func (pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

// onConnection calls do when a request has its connection and before it is written.
type onConnection struct {
	http.RoundTripper
	do func()
}

func (c onConnection) RoundTrip(r *http.Request) (*http.Response, error) {
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { c.do() }}
	return c.RoundTripper.RoundTrip(r.WithContext(httptrace.WithClientTrace(r.Context(), trace)))
}

type beforeRequest struct {
	http.RoundTripper
	do func()
}

func (b beforeRequest) RoundTrip(r *http.Request) (*http.Response, error) {
	b.do()
	return b.RoundTripper.RoundTrip(r)
}

// deadAfter is a connection that sends nothing more once a post was answered.
type deadAfter struct {
	net.Conn
	posts, writes *atomic.Int32
}

func (c *deadAfter) Write(p []byte) (int, error) {
	if c.posts.Load() > 0 {
		c.writes.Add(1)
		return 0, errors.New("broken pipe")
	}
	return c.Conn.Write(p)
}

// A hub that moves between the lost answer and the repeat holds the message
// on its new address: the send that follows it keeps the key.
func TestSendLostAnswerThenMove(t *testing.T) {
	for _, stdin := range []bool{false, true} {
		t.Run(fmt.Sprintf("stdin=%v", stdin), func(t *testing.T) {
			origin := testhub.Start(t)
			_, secret := origin.NewPeer("session", "A")
			b, _ := origin.NewPeer("session", "B")
			key := origin.Hub.IdentityKey()
			var movedTo *testhub.Env
			var front *httptest.Server
			var mu sync.Mutex // the repeat arrives on a second connection
			posts := 0
			front = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				mu.Lock()
				defer mu.Unlock()
				switch r.URL.Path {
				case "/v1/hub/identity":
					sig, err := key.SignChallenge(front.URL, r.URL.Query().Get("challenge"))
					if err != nil {
						writeHubProblem(w, http.StatusBadRequest, "invalid_value", "challenge")
						return
					}
					writeJSONMap(w, http.StatusOK, envelope.HubIdentity{Pubkey: key.Pubkey(), PublicURL: front.URL, ChallengeSig: sig})
				case "/v1/messages":
					if posts++; posts == 1 {
						if status, _, _, err := proxyHub(origin.URL, r, body); err != nil || status != http.StatusAccepted {
							t.Errorf("origin answered %d, %v", status, err)
						}
						movedTo = origin.CloneDB(t)
						drop()
					}
					notice := envelope.HubNotice{NoticeID: "ntc_01ARZ3NDEKTSV4RRFFQ69G5FAV", Kind: "moving", Hub: front.URL, NewURL: movedTo.URL, Message: "move",
						IssuedAt: envelope.FormatTime(time.Now().Add(-time.Second)), ExpiresAt: envelope.FormatTime(time.Now().Add(time.Hour))}
					if err := key.SignNotice(&notice); err != nil {
						t.Error(err)
					}
					writeJSONMap(w, http.StatusGone, map[string]any{"error": map[string]any{"code": "hub_moved", "message": "moved", "details": map[string]any{"notice": notice}}})
				default:
					http.NotFound(w, r)
				}
			}))
			defer front.Close()
			u := profileUser(t, front.URL, secret)
			conf, err := os.ReadFile(u.conf)
			if err != nil {
				t.Fatal(err)
			}
			if err := cliFixtureWriteFile(u.conf, append(conf, fmt.Sprintf("hub_pubkey = %q\n", key.Pubkey())...), 0o600); err != nil {
				t.Fatal(err)
			}
			text := "once"
			if stdin {
				text = "-"
			}
			var out, errs bytes.Buffer
			code := cli.Run([]string{"send", b, text, "--hold"}, strings.NewReader("once"), &out, &errs, u.getenv)
			if code != 0 || strings.Contains(errs.String(), mayBeCommitted) || messageCount(t, movedTo) != 1 {
				t.Fatalf("exit %d with %d messages at the new address, want 1: %q %q", code, messageCount(t, movedTo), out.String(), errs.String())
			}
		})
	}
}

// Ctrl-C while the answer is awaited leaves the same doubt.
func TestSendInterruptedAfterCommit(t *testing.T) {
	env := testhub.Start(t)
	_, secret := env.NewPeer("session", "A")
	b, _ := env.NewPeer("session", "B")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	returned := make(chan struct{})
	front := newLossyFront(t, env.URL)
	front.set(func(_ int, _ http.ResponseWriter, commit func() (int, []byte)) {
		commit()
		cancel()
		<-returned
	})
	var out, errs bytes.Buffer
	code := cli.RunContext(ctx, []string{"send", b, "once", "--hold"}, strings.NewReader(""), &out, &errs, profileUser(t, front.URL, secret).getenv)
	close(returned)
	if code != 1 || !strings.Contains(errs.String(), "vecnet: interrupted") || !strings.Contains(errs.String(), mayBeCommitted) || len(front.posted()) != 1 {
		t.Fatalf("exit %d %q %q", code, out.String(), errs.String())
	}
	var body envelope.SendRequest
	if err := json.Unmarshal([]byte(front.posted()[0]), &body); err != nil || !strings.Contains(errs.String(), "--idempotency-key '"+body.IdempotencyKey+"'") {
		t.Fatalf("the hint does not name key %q: %s", body.IdempotencyKey, errs.String())
	}
}
