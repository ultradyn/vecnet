//go:build linux

// Package localsock is the local hub's Unix socket: only its own user gets an
// answer, and a handler learns which process has connected.
package localsock

import (
	"context"
	"fmt"
	"net"
	"os"

	"golang.org/x/sys/unix"
)

// Listen listens at path, which must not exist, with mode 0600. It closes
// connections of processes that do not run as uid. Closing the listener deletes
// the socket.
func Listen(path string, uid int) (net.Listener, error) {
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return listener{ln, uid}, nil
}

type listener struct {
	*net.UnixListener
	uid int
}

func (l listener) Accept() (net.Conn, error) {
	for {
		c, err := l.AcceptUnix()
		if err != nil {
			return nil, err
		}
		if from, err := peer(c); err == nil && int(from.Uid) == l.uid {
			return c, nil
		}
		c.Close()
	}
}

// peer is the process that connected, as the kernel noted it then.
func peer(c *net.UnixConn) (from *unix.Ucred, err error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return nil, err
	}
	ctlErr := raw.Control(func(fd uintptr) {
		from, err = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	})
	if ctlErr != nil {
		return nil, ctlErr
	}
	if err != nil {
		return nil, fmt.Errorf("localsock: read the peer's identity: %w", err)
	}
	return from, nil
}

type pidKey struct{}

// ConnContext is for http.Server.ConnContext. It gives handlers PeerPID.
func ConnContext(ctx context.Context, c net.Conn) context.Context {
	if u, ok := c.(*net.UnixConn); ok {
		if from, err := peer(u); err == nil {
			return WithPID(ctx, int(from.Pid))
		}
	}
	return ctx
}

// PeerPID is the pid of the process that connected. It is 0 when that is not
// known, also for a process that has no pid in the hub's own pid namespace.
func PeerPID(ctx context.Context) int {
	pid, _ := ctx.Value(pidKey{}).(int)
	return pid
}

// WithPID sets PeerPID. Tests call handlers with it.
func WithPID(ctx context.Context, pid int) context.Context {
	return context.WithValue(ctx, pidKey{}, pid)
}
