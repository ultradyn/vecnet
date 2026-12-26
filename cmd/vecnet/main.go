// Command vecnet is the vecnet command line client (PROTOCOL §13.7); all
// behaviour lives in internal/cli.
package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/XertroV/vecnet/internal/cli"
)

// A connection that receives nothing for http2PingAfter is sent a PING, and is
// closed when no answer comes within http2PingReply. The first is above the
// hub's 15 s stream heartbeat, so a live stream needs no pings. The second is
// long because a PING waits behind the upload data already queued.
// Two limits bound that queue. sendBuffer is for the kernel's part, which Linux
// otherwise grows to several MiB, over a minute's worth on a slow uplink.
// blobclient.LimitBodyReads is for the frame being written, otherwise up to
// 512 KiB. Linux doubles sendBuffer, and the link's own buffers add to the wait:
// at 256 KiB, a 44 kB/s upload over a link with a 1 MiB buffer was still cut off.
const (
	http2PingAfter = 20 * time.Second
	http2PingReply = 60 * time.Second
	sendBuffer     = 128 << 10
)

// readFrame is the largest HTTP/2 frame the client asks for. It is the smallest
// there may be: a frame is handed on only when all of it has arrived, and a
// server can put a whole page of messages in one of Go's default 1 MiB, which a
// hook on a slow link would then never read.
const readFrame = 16 << 10

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, os.Getenv))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) int {
	enableHTTP2Pings(http2PingAfter, http2PingReply)
	return cli.Run(args, stdin, stdout, stderr, getenv)
}

// enableHTTP2Pings makes every client that uses the default transport drop a
// dead HTTP/2 connection. Without it a timed-out request leaves the connection
// in use, and each retry goes onto it. It also applies sendBuffer and readFrame.
// Call it before the first request.
func enableHTTP2Pings(after, reply time.Duration) {
	if tr, ok := http.DefaultTransport.(*http.Transport); ok {
		tr.HTTP2 = &http.HTTP2Config{SendPingTimeout: after, PingTimeout: reply, MaxReadFrameSize: readFrame}
		dial := tr.DialContext
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := dial(ctx, network, addr)
			if tcp, ok := c.(*net.TCPConn); ok && err == nil {
				_ = tcp.SetWriteBuffer(sendBuffer) // without it the connection still works
			}
			return c, err
		}
	}
}
