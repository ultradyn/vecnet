package cli_test

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/onboarding"
	"github.com/XertroV/vecnet/internal/testhub"
)

func TestPeerSubcommandsRefuseForeignFlags(t *testing.T) {
	env := testhub.Start(t)
	op := profileUser(t, env.URL, env.OperatorSecret)
	peer, _ := env.NewPeer("session", "target")
	dot, _ := env.NewPeer("dot", "dot-target")
	prn, _ := env.NewPrincipal("dest")

	// Prepare an unredeemed peer so `peer invite <peer>` would succeed if not refused.
	invitedOut := op.mustRun("--json", "peer", "invite", "--name", "Unredeemed")
	if !strings.Contains(invitedOut, "peer_") {
		t.Fatalf("peer invite setup = %q", invitedOut)
	}
	var unredeemed string
	if err := env.Hub.DB.QueryRow(`SELECT peer_id FROM peers WHERE name = 'Unredeemed'`).Scan(&unredeemed); err != nil {
		t.Fatal(err)
	}

	peersBefore := rowCountCLI(t, env, `SELECT count(*) FROM peers`)

	cases := []struct {
		name string
		args []string
		want string
	}{
		{"add --ttl", []string{"peer", "add", "--kind", "session", "--name", "x", "--ttl", "1h"}, "peer add: unknown flag --ttl"},
		{"add --profile", []string{"peer", "add", "--kind", "session", "--name", "x", "--profile", "p"}, "peer add: unknown flag --profile"},
		{"add --open-name", []string{"peer", "add", "--kind", "session", "--name", "x", "--open-name"}, "peer add: unknown flag --open-name"},
		{"add --copy", []string{"peer", "add", "--kind", "session", "--name", "x", "--copy"}, "peer add: unknown flag --copy"},
		{"add flag before sub", []string{"peer", "--profile", "p", "add", "--kind", "session", "--name", "x"}, "peer add: unknown flag --profile"},

		{"invite reissue --kind", []string{"peer", "invite", unredeemed, "--kind", "session"}, "peer invite: unknown flag --kind"},
		{"invite reissue --principal", []string{"peer", "invite", unredeemed, "--principal", prn}, "peer invite: unknown flag --principal"},
		{"invite reissue --name", []string{"peer", "invite", unredeemed, "--name", "other"}, "peer invite: unknown flag --name"},
		{"invite reissue --open-name", []string{"peer", "invite", unredeemed, "--open-name"}, "peer invite: unknown flag --open-name"},
		{"invite status --ttl", []string{"peer", "invite", "status", unredeemed, "--ttl", "1h"}, "peer invite status: unknown flag --ttl"},
		{"invite revoke --profile", []string{"peer", "invite", "revoke", unredeemed, "--profile", "p"}, "peer invite revoke: unknown flag --profile"},

		{"move --ttl", []string{"peer", "move", peer, "--principal", prn, "--ttl", "1h"}, "peer move: unknown flag --ttl"},
		{"move --name", []string{"peer", "move", peer, "--principal", prn, "--name", "n"}, "peer move: unknown flag --name"},
		{"link --ttl", []string{"peer", "link", dot, "--ttl", "1h"}, "peer link: unknown flag --ttl"},
		{"link --name", []string{"peer", "link", dot, "--name", "n"}, "peer link: unknown flag --name"},
		{"avatar --name", []string{"peer", "avatar", peer, "--clear", "--name", "n"}, "peer avatar: unknown flag --name"},
		{"avatar --ttl", []string{"peer", "avatar", peer, "--clear", "--ttl", "1h"}, "peer avatar: unknown flag --ttl"},
		{"rotate --name", []string{"peer", "rotate", peer, "--name", "n"}, "peer rotate: unknown flag --name"},
		{"rotate --ttl", []string{"peer", "rotate", peer, "--ttl", "1h"}, "peer rotate: unknown flag --ttl"},
		{"scope --ttl", []string{"peer", "scope", peer, "--allow", env.OperatorPeer, "--ttl", "1h"}, "peer scope: unknown flag --ttl"},
		{"limits --ttl", []string{"peer", "limits", peer, "--sends-per-min", "5", "--threads-per-hour", "5", "--ttl", "1h"}, "peer limits: unknown flag --ttl"},
		{"rename --ttl", []string{"peer", "rename", peer, "newname", "--ttl", "1h"}, "peer rename: unknown flag --ttl"},
		{"rename --name", []string{"peer", "rename", peer, "newname", "--name", "n"}, "peer rename: unknown flag --name"},
		{"disable --ttl", []string{"peer", "disable", peer, "--ttl", "1h"}, "peer disable: unknown flag --ttl"},
		{"disable flag before sub", []string{"peer", "--ttl", "1h", "disable", peer}, "peer disable: unknown flag --ttl"},
		{"enable --name", []string{"peer", "enable", peer, "--name", "n"}, "peer enable: unknown flag --name"},
		{"enable --principal", []string{"peer", "enable", peer, "--principal", prn}, "peer enable: unknown flag --principal"},
		{"archive --ttl", []string{"peer", "archive", peer, "--ttl", "1h"}, "peer archive: unknown flag --ttl"},
		{"unarchive --name", []string{"peer", "unarchive", peer, "--name", "n"}, "peer unarchive: unknown flag --name"},

		// Existing helpful scope and limits messages stay intact.
		{"disable --allow keeps scope hint", []string{"peer", "disable", peer, "--allow", env.OperatorPeer}, "sets no scopes here"},
		{"disable --sends-per-min keeps limits hint", []string{"peer", "disable", peer, "--sends-per-min", "5"}, "sets no limits here"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, out, errs := op.run(tc.args...)
			if code != 1 || out != "" || !strings.Contains(errs, tc.want) {
				t.Errorf("%v = exit %d stdout %q stderr %q; want exit 1 containing %q", tc.args, code, out, errs, tc.want)
			}
		})
	}

	// None of the refused commands mutated hub state.
	if got := rowCountCLI(t, env, `SELECT count(*) FROM peers`); got != peersBefore {
		t.Fatalf("peers = %d, want %d", got, peersBefore)
	}
	if disabled := peerDisabled(t, env, peer); disabled != 0 {
		t.Fatalf("peer disabled = %d, want 0", disabled)
	}
}

func TestRouteAndSourceSubcommandsRefuseForeignFlags(t *testing.T) {
	env := testhub.Start(t)
	op := profileUser(t, env.URL, env.OperatorSecret)
	owner, _ := env.NewPeer("grokbot", "route-owner")
	routeID, err := env.Hub.AddGrokbotRoute(context.Background(), "peer", owner, routineURL, "crsr_route_flags_test_key")
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "key")
	if err := cliFixtureWriteFile(keyPath, []byte("crsr_route_flags_next_key\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		args []string
		want string
	}{
		{"route list --owner", []string{"route", "list", "--owner", owner}, "route list: unknown flag --owner"},
		{"route list --url", []string{"route", "list", "--url", routineURL}, "route list: unknown flag --url"},
		{"route verify --url", []string{"route", "verify", routeID, "--url", routineURL}, "route verify: unknown flag --url"},
		{"route remove --owner", []string{"route", "remove", routeID, "--owner", owner}, "route remove: unknown flag --owner"},
		{"route rotate --url", []string{"route", "rotate", routeID, "--key-file", keyPath, "--url", routineURL}, "route rotate: unknown flag --url"},
		{"route rotate --owner", []string{"route", "rotate", routeID, "--key-file", keyPath, "--owner", owner}, "route rotate: unknown flag --owner"},
		{"route update --owner", []string{"route", "update", routeID, "--url", routineURL, "--owner", owner}, "route update: unknown flag --owner"},
		{"route update --kind", []string{"route", "update", routeID, "--url", routineURL, "--kind", "grokbot"}, "route update: unknown flag --kind"},

		{"source list --kind", []string{"source", "list", "--kind", "github"}, "source list: unknown flag --kind"},
		{"source list --name", []string{"source", "list", "--name", "gh"}, "source list: unknown flag --name"},
		{"source list --route", []string{"source", "list", "--route", owner}, "source list: unknown flag --route"},
		{"source list --events", []string{"source", "list", "--events", "push"}, "source list: unknown flag --events"},
		{"source list --priority", []string{"source", "list", "--priority", "hold"}, "source list: unknown flag --priority"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, out, errs := op.run(tc.args...)
			if code != 1 || out != "" || !strings.Contains(errs, tc.want) {
				t.Errorf("%v = exit %d stdout %q stderr %q; want exit 1 containing %q", tc.args, code, out, errs, tc.want)
			}
		})
	}

	if got := routeCount(t, env); got != 1 {
		t.Fatalf("routes = %d, want 1", got)
	}
}

func TestAgentAddRefusesConfirmRevokeWhenNoLink(t *testing.T) {
	h := newAgentHub(t, func() []onboarding.KindSpec { return onboarding.Specs() })
	h.onPost = func(n int, body map[string]any, w http.ResponseWriter) {
		writeAgentResult(w, http.StatusCreated, createdResult(body, "peer_x", ""))
	}
	u := agentOperator(t, h.srv.URL)
	keyPath := writeModeFile(t, "key", "crsr_agent_flags_test_key\n", 0o600)

	cases := []struct {
		name string
		args []string
	}{
		{"session", []string{"agent", "add", "--kind", "session", "--name", "s", "--confirm-revoke"}},
		{"dot", []string{"agent", "add", "--kind", "dot", "--name", "d", "--confirm-revoke"}},
		{"grokbot skip-mcp", []string{"agent", "add", "--kind", "grokbot", "--name", "g", "--url", routineURL, "--key-file", keyPath, "--skip-mcp", "--confirm-revoke"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, out, errs := u.run(tc.args...)
			if code != 1 || out != "" || !strings.Contains(errs, "--confirm-revoke") {
				t.Errorf("%v = exit %d stdout %q stderr %q; want exit 1 mentioning --confirm-revoke", tc.args, code, out, errs)
			}
		})
	}
	if len(h.posts()) != 0 {
		t.Fatalf("refused agent add sent %d POSTs, want 0", len(h.posts()))
	}
}
