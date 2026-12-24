package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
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

// http2Shipped returns the HTTP/2 settings that a run of the program leaves on
// the default transport.
func http2Shipped(t *testing.T) *http.HTTP2Config {
	t.Helper()
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	tr := new(http.Transport)
	http.DefaultTransport = tr
	if code := run([]string{"help"}, new(bytes.Buffer), io.Discard, io.Discard, func(string) string { return "" }); code != 0 {
		t.Fatalf("help: exit %d", code)
	}
	if tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout == 0 {
		t.Fatal("the program does not turn on HTTP/2 pings")
	}
	return tr.HTTP2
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
	shipped := http2Shipped(t)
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
