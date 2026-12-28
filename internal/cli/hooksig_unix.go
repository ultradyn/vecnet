//go:build unix

package cli

import (
	"context"
	"os"
	"os/signal"
	"sync"
	"syscall"
)

var hookSIGPIPEOnce sync.Once

// hookCatchSIGPIPE makes a write to a closed stdout or stderr fail with
// EPIPE instead of killing the hook: Go raises SIGPIPE for fds 1 and 2
// unless the program is notified of it. The hook is the process's final
// act, so the notification is kept rather than stopped, which would let a
// write still blocked at the deadline die after cmdHook returns.
func hookCatchSIGPIPE() {
	hookSIGPIPEOnce.Do(func() {
		signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	})
}

// hookGuardSIGPIPE runs f with a write to a closed stdout or stderr failing
// with EPIPE instead of killing the process: Go raises SIGPIPE for fds 1 and
// 2 unless the program is notified of the signal. The default disposition is
// restored when f returns, so the code that follows keeps its own behavior on
// a broken pipe; hookCatchSIGPIPE's registration, which the hook keeps for
// its lifetime, is independent and survives.
func hookGuardSIGPIPE(f func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGPIPE)
	defer signal.Stop(ch)
	f()
}

// waiterSignals returns a context that also ends at the signals that Run leaves to
// Go. Go exits 2 for some of them, which no waiter may, and prints all its stacks.
func waiterSignals(ctx context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(ctx, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGABRT)
}
