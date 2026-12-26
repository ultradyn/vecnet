package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/XertroV/vecnet/internal/blobclient"
	"github.com/XertroV/vecnet/internal/opclient"
)

// cutForwarder is a TCP path that can go silent. After cut it discards what
// arrives on the connections open at that moment without closing them, and
// carries new connections normally.
type cutForwarder struct {
	net.Listener
	target string
	dials  atomic.Int32
	mu     sync.Mutex
	open   []*atomic.Bool
	conns  []net.Conn
}

func newCutForwarder(t *testing.T, target string) *cutForwarder {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &cutForwarder{Listener: ln, target: target}
	t.Cleanup(func() {
		ln.Close()
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, c := range f.conns {
			c.Close()
		}
	})
	go func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			server, err := net.Dial("tcp", target)
			if err != nil {
				client.Close()
				continue
			}
			f.dials.Add(1)
			dead := new(atomic.Bool)
			f.mu.Lock()
			f.open = append(f.open, dead)
			f.conns = append(f.conns, client, server)
			f.mu.Unlock()
			go forward(server, client, dead)
			go forward(client, server, dead)
		}
	}()
	return f
}

func forward(dst, src net.Conn, dead *atomic.Bool) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 && !dead.Load() {
			if _, err := dst.Write(buf[:n]); err != nil {
				return
			}
		}
		if err != nil {
			if !dead.Load() {
				dst.Close()
			}
			return
		}
	}
}

func (f *cutForwarder) cut() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, dead := range f.open {
		dead.Store(true)
	}
}

func TestHTTP2PingsReplaceDeadConnection(t *testing.T) {
	var protos sync.Map
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		protos.Store(r.Proto, true)
		io.WriteString(w, "{}")
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	path := newCutForwarder(t, srv.Listener.Addr().String())

	// Both clients leave Transport unset, so replacing the default transport
	// reaches them exactly as the process-wide setting does.
	old := http.DefaultTransport
	tr := old.(*http.Transport).Clone()
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	tr.TLSClientConfig = &tls.Config{RootCAs: roots}
	http.DefaultTransport = tr
	defer func() {
		http.DefaultTransport = old
		tr.CloseIdleConnections()
	}()
	enableHTTP2Pings(200*time.Millisecond, 2*time.Second) // a busy machine may answer late

	base := "https://" + path.Addr().String()
	op := opclient.New(base, "secret")
	for name, get := range map[string]func(context.Context) error{
		"operator client": func(ctx context.Context) error {
			_, err := op.Counters(ctx)
			return err
		},
		"client without a transport": func(ctx context.Context) error {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, base, nil)
			if err != nil {
				return err
			}
			resp, err := new(http.Client).Do(req)
			if err != nil {
				return err
			}
			return resp.Body.Close()
		},
	} {
		t.Run(name, func(t *testing.T) {
			try := func(limit time.Duration) error {
				ctx, cancel := context.WithTimeout(t.Context(), limit)
				defer cancel()
				return get(ctx)
			}
			if err := try(30 * time.Second); err != nil {
				t.Fatalf("request before the cut: %v", err)
			}
			before := path.dials.Load()
			path.cut()
			var err error
			for end := time.Now().Add(30 * time.Second); time.Now().Before(end); {
				if err = try(time.Second); err == nil {
					break
				}
			}
			if err != nil {
				t.Fatalf("no request succeeded after the cut (%d new connections): %v", path.dials.Load()-before, err)
			}
			if path.dials.Load() == before {
				t.Fatal("the cut did not take the old connection away")
			}
		})
	}
	if _, ok := protos.Load("HTTP/2.0"); !ok {
		t.Fatal("the requests did not use HTTP/2")
	}
}

func TestEnableHTTP2PingsLeavesOtherTransportsAlone(t *testing.T) {
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	http.DefaultTransport = http.NewFileTransport(http.Dir(t.TempDir()))
	enableHTTP2Pings(time.Second, time.Second)
}

// shippedTransport returns a copy of the default transport as a run of the
// program leaves it.
func shippedTransport(t *testing.T) *http.Transport {
	t.Helper()
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	tr := old.(*http.Transport).Clone()
	http.DefaultTransport = tr
	if code := run([]string{"help"}, new(bytes.Buffer), io.Discard, io.Discard, func(string) string { return "" }); code != 0 {
		t.Fatalf("help: exit %d", code)
	}
	if tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout == 0 {
		t.Fatal("the program does not turn on HTTP/2 pings")
	}
	return tr
}

// slowUplink sends through a queue that empties at uplinkRate, as the kernel's
// send buffer does on a slow link. What it receives is not delayed. The queue
// holds more than the server's 1 MiB window: a Write that blocked would hold the
// lock a PING waits for, and synctest's clock stands still during a lock wait.
type slowUplink struct {
	net.Conn
	queue  chan []byte
	closed chan struct{}
	once   sync.Once
}

const uplinkRate = 16_000 // bytes a second

func newSlowUplink(c net.Conn) *slowUplink {
	u := &slowUplink{Conn: c, queue: make(chan []byte, 2<<10), closed: make(chan struct{})}
	go func() {
		for {
			select {
			case <-u.closed:
				return
			case b := <-u.queue:
				select {
				case <-u.closed: // a sleep would outlive the synctest bubble
					return
				case <-time.After(time.Duration(len(b)) * time.Second / uplinkRate):
				}
				if _, err := u.Conn.Write(b); err != nil {
					return
				}
			}
		}
	}()
	return u
}

func (u *slowUplink) Write(p []byte) (int, error) {
	sent := 0
	for sent < len(p) {
		b := bytes.Clone(p[sent:min(len(p), sent+1<<10)])
		select {
		case <-u.closed:
			return sent, net.ErrClosed
		case u.queue <- b:
			sent += len(b)
		}
	}
	return sent, nil
}

func (u *slowUplink) Close() error {
	u.once.Do(func() { close(u.closed) })
	return u.Conn.Close()
}

// connListener accepts the connections sent on it until it is closed.
type connListener chan net.Conn

func (l connListener) Accept() (net.Conn, error) {
	if c, ok := <-l; ok {
		return c, nil
	}
	return nil, net.ErrClosed
}
func (l connListener) Close() error { close(l); return nil }
func (connListener) Addr() net.Addr { return &net.TCPAddr{} }

// A PING waits behind the upload data already queued, so on a slow uplink a
// healthy connection answers late.
func TestSlowUploadOutlivesHTTP2Pings(t *testing.T) {
	shipped := shippedTransport(t).HTTP2
	synctest.Test(t, func(t *testing.T) {
		const size = 4 << 20
		var protocols http.Protocols
		protocols.SetUnencryptedHTTP2(true)
		ln := make(connListener)
		srv := &http.Server{Protocols: &protocols, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPut {
				http.NotFound(w, r) // no capabilities: a hub that stores blobs itself
				return
			}
			n, _ := io.Copy(io.Discard, r.Body)
			fmt.Fprintf(w, `{"sha256":%q,"size":%d}`, r.Proto, n)
		})}
		go srv.Serve(ln)
		tr := &http.Transport{Protocols: &protocols, HTTP2: shipped, DialContext: func(context.Context, string, string) (net.Conn, error) {
			client, server := net.Pipe()
			ln <- server
			return newSlowUplink(client), nil
		}}
		old := http.DefaultTransport
		http.DefaultTransport = tr
		defer func() {
			http.DefaultTransport = old
			tr.CloseIdleConnections()
			srv.Close()
		}()

		start := time.Now()
		got, err := opclient.New("http://127.0.0.1", "secret").Upload(t.Context(), bytes.NewReader(make([]byte, size)), size, "text/plain", "f")
		if err != nil {
			t.Fatalf("the upload failed after %s: %v", time.Since(start).Round(time.Second), err)
		}
		if got.Size != size || got.SHA256 != "HTTP/2.0" {
			t.Fatalf("the hub got %d of %d bytes over %s", got.Size, size, got.SHA256)
		}
		if took := time.Since(start); took < size/uplinkRate*time.Second {
			t.Fatalf("the upload took %s, so the uplink was not slow", took)
		}
	})
}

// A server can send a whole page of messages as one HTTP/2 frame, and the client
// hands a frame on only when all of it is there. A hook on a slow link keeps
// what arrived in its time, so the frames must be small.
func TestSlowPageArrivesInPieces(t *testing.T) {
	shipped := shippedTransport(t).HTTP2
	synctest.Test(t, func(t *testing.T) {
		const size = 256 << 10 // 16 s at uplinkRate
		var protocols http.Protocols
		protocols.SetUnencryptedHTTP2(true)
		ln := make(connListener)
		srv := &http.Server{Protocols: &protocols, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write(make([]byte, size))
		})}
		go srv.Serve(ln)
		tr := &http.Transport{Protocols: &protocols, HTTP2: shipped, DialContext: func(context.Context, string, string) (net.Conn, error) {
			client, server := net.Pipe()
			ln <- newSlowUplink(server)
			return client, nil
		}}
		defer srv.Close()
		defer tr.CloseIdleConnections()

		resp, err := (&http.Client{Transport: tr}).Get("http://127.0.0.1")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		start := time.Now()
		if _, err := io.ReadFull(resp.Body, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		first := time.Since(start)
		if n, err := io.Copy(io.Discard, resp.Body); err != nil || n != size-1 || resp.Proto != "HTTP/2.0" {
			t.Fatalf("read %d more bytes over %s: %v", n, resp.Proto, err)
		}
		whole := time.Since(start)
		if whole < size/uplinkRate*time.Second {
			t.Fatalf("the page took %s, so the link was not slow", whole)
		}
		if first > whole/8 {
			t.Fatalf("the first bytes came after %s of %s", first, whole)
		}
	})
}

// stuckListener accepts connections that stop reading once an upload has begun,
// as a link does that is slower than the client. What the client still takes
// from the upload then waits in the kernel's buffers or in the frame being
// written.
type stuckListener struct {
	net.Listener
	stuck func() // called when a connection stops reading
}

type stuckConn struct {
	net.Conn
	left   int // bytes to read before it stops
	stuck  func()
	closed chan struct{}
	once   sync.Once
}

func (l stuckListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	c.(*net.TCPConn).SetReadBuffer(64 << 10) // keep the queue on the client's side
	return &stuckConn{Conn: c, left: stuckAfter, stuck: l.stuck, closed: make(chan struct{})}, nil
}

// net/http writes at most 512 KiB as one frame. Stopping late in the first one
// lets its rest fit in the kernel's buffers, so that a second frame waits too.
const stuckAfter = 384 << 10

func (c *stuckConn) Read(p []byte) (int, error) {
	if c.left <= 0 {
		c.stuck()
		<-c.closed
		return 0, net.ErrClosed
	}
	n, err := c.Conn.Read(p[:min(len(p), c.left)])
	c.left -= n
	return n, err
}

func (c *stuckConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// countingReader counts the zeros it has handed out. What a Read returns
// includes the frame being written, so that is counted too.
type countingReader struct{ n atomic.Int64 }

func (r *countingReader) Read(p []byte) (int, error) {
	clear(p)
	r.n.Add(int64(len(p)))
	return len(p), nil
}

func (r *countingReader) Seek(int64, int) (int64, error) { return 0, nil }

// With a large window and large frames only the client bounds what a PING waits
// behind on this side. At uplinkRate that may take half the reply limit; the
// rest is for the link's own buffers, which hold more of the upload.
func TestUploadQueueIsShortEnoughForHTTP2Pings(t *testing.T) {
	const window, frame = 64 << 20, 1<<24 - 1 // the largest frame there is, which nginx announces
	const size = 24 << 20
	for name, upload := range map[string]func(ctx context.Context, base string, body io.ReadSeeker) error{
		"operator client": func(ctx context.Context, base string, body io.ReadSeeker) error {
			_, err := opclient.New(base, "secret").Upload(ctx, body, size, "text/plain", "f")
			return err
		},
		"blob client": func(ctx context.Context, base string, body io.ReadSeeker) error {
			_, err := blobclient.New(base, nil, nil, nil).Upload(ctx, body, size, "text/plain", "")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			var protocols http.Protocols
			protocols.SetUnencryptedHTTP2(true)
			tcp, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			stuck := make(chan struct{})
			ln := stuckListener{tcp, sync.OnceFunc(func() { close(stuck) })}
			proto := make(chan string, 1)
			srv := &http.Server{
				Protocols: &protocols,
				HTTP2:     &http.HTTP2Config{MaxReceiveBufferPerConnection: window, MaxReceiveBufferPerStream: window, MaxReadFrameSize: frame},
				Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodPut {
						http.NotFound(w, r) // no capabilities: a hub that stores blobs itself
						return
					}
					proto <- r.Proto
					<-r.Context().Done()
				}),
			}
			go srv.Serve(ln)
			defer srv.Close()
			tr := shippedTransport(t)
			tr.Protocols = &protocols
			old := http.DefaultTransport
			http.DefaultTransport = tr
			defer func() {
				http.DefaultTransport = old
				tr.CloseIdleConnections()
			}()

			ctx, cancel := context.WithCancel(t.Context())
			body := new(countingReader)
			ended := make(chan error, 1)
			go func() { ended <- upload(ctx, "http://"+tcp.Addr().String(), body) }()
			defer func() { cancel(); <-ended }()
			select {
			case <-stuck:
			case err := <-ended:
				ended <- err
				t.Fatalf("the upload ended early: %v", err)
			case <-time.After(30 * time.Second):
				t.Fatal("the upload did not start")
			}
			if got := <-proto; got != "HTTP/2.0" {
				t.Fatalf("the upload used %s", got)
			}
			sent := body.n.Load()
			for last := int64(-1); sent != last; sent = body.n.Load() {
				last = sent
				time.Sleep(time.Second)
			}
			queued, limit := sent-stuckAfter, int64(uplinkRate*http2PingReply/time.Second/2)
			t.Logf("queued %d bytes", queued)
			if queued > limit {
				t.Fatalf("%d bytes wait to be sent, %d s at %d bytes a second; want at most half of %s", queued, queued/uplinkRate, uplinkRate, http2PingReply)
			}
		})
	}
}

// The exit code and the agent add retry are chosen by the type of a dial error.
func TestDialErrorKeepsItsType(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	_, err = (&http.Client{Transport: shippedTransport(t)}).Get("http://" + ln.Addr().String())
	var op *net.OpError
	if !errors.As(err, &op) || op.Op != "dial" {
		t.Fatalf("error %v, want a failed dial", err)
	}
}
