//go:build unix

package cli_test

import (
	"testing"

	"github.com/XertroV/vecnet/internal/cli"
	"github.com/XertroV/vecnet/internal/testhub"
)

func closedPipe(t *testing.T, u *user, args ...string) string {
	t.Helper()
	return cli.ClosedPipe(t, u.env, args...)
}

func TestUnwrittenOkClosedPipe(t *testing.T) {
	env := testhub.Start(t)
	op := profileUser(t, env.URL, env.OperatorSecret)
	peer, secret := env.NewPeer("session", "alice")
	wantAll(t, "stderr", closedPipe(t, op, "peer", "disable", peer), "disabled "+peer+", but the output could not be written: ", "broken pipe")
	wantAll(t, "stderr", closedPipe(t, op, "--json", "peer", "enable", peer), "enabled "+peer+", but the output could not be written: ", "broken pipe")
	alice := profileUser(t, env.URL, secret)
	wantAll(t, "stderr", closedPipe(t, alice, "ack", "e1.0"), "acked e1.0, but the output could not be written: ", "broken pipe")
}

// An invitation holds a one-time token, so its loss must be told too.
func TestUnwrittenInviteClosedPipe(t *testing.T) {
	env := testhub.Start(t)
	op := profileUser(t, env.URL, env.OperatorSecret)
	for _, form := range []string{"", "--json"} {
		for what, args := range map[string][]string{"the peer was invited (peer_": {"peer", "invite", "--name", "scout"}, "a host invite was issued": {"host", "invite"}} {
			if form != "" {
				args = append([]string{form}, args...)
			}
			errs := closedPipe(t, op, args...)
			wantAll(t, "stderr", errs, what, ", but the output could not be written: ", "broken pipe", " invite")
			if credentialRE.MatchString(errs) {
				t.Errorf("%q: stderr holds a secret: %q", args, errs)
			}
		}
	}
}
