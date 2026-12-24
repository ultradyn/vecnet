package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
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
