package egress

import (
	"context"
	"crypto/x509"
	"net"
	"net/http"
	"slices"
	"syscall"
	"testing"
	"time"
)

// DialSilent is the dial function of p.Client(timeout) in a network where the
// silent addresses drop every packet: a connect to one ends only when its
// time is up.
func DialSilent(p Policy, timeout time.Duration, silent ...string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return DialSlow(p, timeout, 0, silent...)
}

// DialSlow is DialSilent where a connect to any other address takes delay.
func DialSlow(p Policy, timeout, delay time.Duration, silent ...string) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return p.dialContext(&net.Dialer{Timeout: timeout, ControlContext: func(ctx context.Context, network, address string, c syscall.RawConn) error {
		if host, _, _ := net.SplitHostPort(address); slices.Contains(silent, host) {
			<-ctx.Done()
			return ctx.Err()
		}
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return ctx.Err()
		}
		return p.control(ctx, network, address, c)
	}})
}

// SetDial replaces the dial function of a Client from Policy.Client.
func SetDial(t *testing.T, c *http.Client, dial func(ctx context.Context, network, addr string) (net.Conn, error)) {
	t.Helper()
	g, ok := c.Transport.(*guard)
	if !ok {
		t.Fatalf("Client transport is %T, want *guard", c.Transport)
	}
	g.base.DialContext = dial
}

// SetRootCAs makes a Client from Policy.Client trust pool, so a test can
// talk TLS to an httptest server through the pinned transport.
func SetRootCAs(t *testing.T, c *http.Client, pool *x509.CertPool) {
	t.Helper()
	g, ok := c.Transport.(*guard)
	if !ok {
		t.Fatalf("Client transport is %T, want *guard", c.Transport)
	}
	g.base.TLSClientConfig.RootCAs = pool
}
