//go:build !linux

package localsock

import (
	"context"
	"errors"
	"net"
)

// The declarations are those of localsock_linux.go. No process is known here.

func Listen(string, int) (net.Listener, error) {
	return nil, errors.New("localsock: the local hub needs Linux")
}

func ConnContext(ctx context.Context, _ net.Conn) context.Context { return ctx }
func PeerPID(context.Context) int                                 { return 0 }
func WithPID(ctx context.Context, _ int) context.Context          { return ctx }
