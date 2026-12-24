// Command vecnet is the vecnet command line client (PROTOCOL §13.7); all
// behaviour lives in internal/cli.
package main

import (
	"net/http"
	"os"
	"time"

	"github.com/XertroV/vecnet/internal/cli"
)

// A connection that receives nothing for http2PingAfter is sent a PING, and is
// closed when no answer comes within http2PingReply. The first is above the
// hub's 15 s stream heartbeat, so a live stream needs no pings.
const (
	http2PingAfter = 20 * time.Second
	http2PingReply = 10 * time.Second
)

func main() {
	enableHTTP2Pings(http2PingAfter, http2PingReply)
	os.Exit(cli.Run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, os.Getenv))
}

// enableHTTP2Pings makes every client that uses the default transport drop a
// dead HTTP/2 connection. Without it a timed-out request leaves the connection
// in use, and each retry goes onto it. Call it before the first request.
func enableHTTP2Pings(after, reply time.Duration) {
	if tr, ok := http.DefaultTransport.(*http.Transport); ok {
		tr.HTTP2 = &http.HTTP2Config{SendPingTimeout: after, PingTimeout: reply}
	}
}
