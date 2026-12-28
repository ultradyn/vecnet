//go:build linux

package localsock

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// clientOf names the socket that this test program calls when it runs as a
// client of its own.
const clientOf = "LOCALSOCK_TEST_CLIENT_OF"

func TestMain(m *testing.M) {
	if path := os.Getenv(clientOf); path != "" {
		if err := get(path); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// get sends one request to the socket at path.
func get(path string) error {
	c := http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
	}}
	resp, err := c.Get("http://local/")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, err = io.Copy(io.Discard, resp.Body)
	return err
}

// serve listens for uid and keeps the pid of the last request.
func serve(t *testing.T, uid int) (path string, requests, pid *atomic.Int64) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "vecnet-local-") // t.TempDir can be too long for a socket
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path = filepath.Join(dir, "hub.sock")
	ln, err := Listen(path, uid)
	if err != nil {
		t.Fatal(err)
	}
	requests, pid = new(atomic.Int64), new(atomic.Int64)
	srv := &http.Server{ConnContext: ConnContext, Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		pid.Store(int64(PeerPID(r.Context())))
		requests.Add(1)
	})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		<-done
		if _, err := os.Lstat(path); err == nil {
			t.Error("the socket is still there after the listener was closed")
		}
	})
	return path, requests, pid
}

func TestListen(t *testing.T) {
	path, requests, pid := serve(t, os.Getuid())
	if st, err := os.Stat(path); err != nil || st.Mode() != os.ModeSocket|0o600 {
		t.Errorf("the socket has mode %v, %v; want 0600", st.Mode(), err)
	}
	client := exec.Command(os.Args[0])
	client.Env = append(os.Environ(), clientOf+"="+path)
	if out, err := client.CombinedOutput(); err != nil {
		t.Fatalf("the client process: %v\n%s", err, out)
	}
	if got := pid.Load(); requests.Load() != 1 || got != int64(client.Process.Pid) {
		t.Errorf("%d requests, the last from process %d; want 1 from %d", requests.Load(), got, client.Process.Pid)
	}
	if err := get(path); err != nil || pid.Load() != int64(os.Getpid()) {
		t.Errorf("a request of this process: %v, from %d; want %d", err, pid.Load(), os.Getpid())
	}
}

// To a listener for another user this process is the stranger.
func TestListenRefusesOtherUsers(t *testing.T) {
	path, requests, _ := serve(t, os.Getuid()+1)
	for range 2 { // the first refusal must not end the listener
		var failed *net.OpError
		if err := get(path); err == nil {
			t.Error("another user got an answer")
		} else if errors.As(err, &failed) && failed.Op == "dial" {
			t.Errorf("nobody listens: %v", err)
		}
	}
	if n := requests.Load(); n != 0 {
		t.Errorf("the handler ran %d times", n)
	}
}

func TestPeerPIDWithoutASocket(t *testing.T) {
	ctx := context.Background()
	if got := PeerPID(ctx); got != 0 {
		t.Errorf("PeerPID = %d without a connection, want 0", got)
	}
	if got := PeerPID(WithPID(ctx, 42)); got != 42 {
		t.Errorf("PeerPID = %d, want 42", got)
	}
}
