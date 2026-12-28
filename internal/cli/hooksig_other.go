//go:build !unix

package cli

import "context"

// hookCatchSIGPIPE: there is no SIGPIPE outside Unix.
func hookCatchSIGPIPE() {}

// hookGuardSIGPIPE: there is no SIGPIPE outside Unix.
func hookGuardSIGPIPE(f func()) { f() }

// waiterSignals: outside Unix there are no signals but those that Run handles.
func waiterSignals(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithCancel(ctx)
}
