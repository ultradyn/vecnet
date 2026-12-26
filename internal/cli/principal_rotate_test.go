package cli_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/testhub"
)

// wantCredential requires that the hub takes secret, or refuses it.
func wantCredential(t *testing.T, env *testhub.Env, what, secret string, live bool) {
	t.Helper()
	want := 401
	if live {
		want = 200
	}
	if resp, body := env.Do(secret, "GET", "/v1/peers/me", nil); resp.StatusCode != want {
		t.Errorf("%s: %d %s, want %d", what, resp.StatusCode, body, want)
	}
}

// principal rotate prints the new secret as peer rotate does. It ends the
// principal's credential, and not the ones that its peers hold.
func TestPrincipalRotate(t *testing.T) {
	env := testhub.Start(t)
	op := profileUser(t, env.URL, env.OperatorSecret)
	prn, old := env.NewPrincipal("owner")
	_, token, err := env.Hub.AddPeer(context.Background(), "session", "own secret", prn)
	if err != nil {
		t.Fatal(err)
	}
	_, peerSecret, err := env.Hub.Auth.Enrol(context.Background(), token)
	if err != nil {
		t.Fatal(err)
	}

	code, out, errs := op.run("principal", "rotate", prn)
	next, ok := strings.CutPrefix(strings.TrimSuffix(out, "\n"), "secret ")
	if code != 0 || errs != "" || !ok || !strings.HasPrefix(next, "vn_principal_") || strings.ContainsAny(next, " \n") {
		t.Fatalf("rotate: %d %q %q", code, out, errs)
	}
	wantCredential(t, env, "old secret", old, false)
	wantCredential(t, env, "new secret", next, true)
	wantCredential(t, env, "secret of its peer", peerSecret, true)

	var obj map[string]string
	if err := json.Unmarshal([]byte(op.mustRun("--json", "principal", "rotate", prn)), &obj); err != nil || len(obj) != 1 {
		t.Fatalf("--json = %v, %v; want the secret alone", obj, err)
	}
	wantCredential(t, env, "secret from before --json", next, false)
	wantCredential(t, env, "secret from --json", obj["secret"], true)

	if code, out, errs := op.run("principal", "rotate", "prn_unknown"); code != 2 || out != "" || !strings.HasPrefix(errs, "not_found: ") {
		t.Errorf("unknown id: %d %q %q", code, out, errs)
	}
	for _, args := range [][]string{{}, {prn, prn}, {prn, "--name", "x"}} {
		if code, out, errs := op.run(append([]string{"principal", "rotate"}, args...)...); code != 1 || out != "" || errs == "" {
			t.Errorf("principal rotate %q: %d %q %q, want a usage error", args, code, out, errs)
		}
	}
	wantCredential(t, env, "secret after the refused commands", obj["secret"], true)
}

// The operator's own principal holds the credential that this command runs with,
// and the hub gives out no other: its rotation must be asked for twice.
func TestPrincipalRotateOwnOperator(t *testing.T) {
	env := testhub.Start(t)
	op := profileUser(t, env.URL, env.OperatorSecret)
	prn, err := env.Hub.PeerPrincipal(context.Background(), env.OperatorPeer)
	if err != nil {
		t.Fatal(err)
	}
	code, out, errs := op.run("principal", "rotate", prn)
	if code != 1 || out != "" || !strings.Contains(errs, "--confirm-revoke") || !strings.Contains(errs, "nothing was changed") {
		t.Fatalf("without --confirm-revoke: %d %q %q", code, out, errs)
	}
	wantCredential(t, env, "operator secret after the refusal", env.OperatorSecret, true)

	code, out, errs = op.run("principal", "rotate", prn, "--confirm-revoke")
	next, ok := strings.CutPrefix(strings.TrimSuffix(out, "\n"), "secret ")
	if code != 0 || !ok || !strings.HasPrefix(next, "vn_operator_") {
		t.Fatalf("with --confirm-revoke: %d %q %q", code, out, errs)
	}
	if !strings.Contains(errs, op.conf) || !strings.Contains(errs, "profile p") || strings.Contains(errs, next) {
		t.Errorf("stderr = %q, want where the new secret belongs, without it", errs)
	}
	wantCredential(t, env, "old operator secret", env.OperatorSecret, false)
	wantCredential(t, env, "new operator secret", next, true)
}
