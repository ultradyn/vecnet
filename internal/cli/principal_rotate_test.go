package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/XertroV/vecnet/internal/cli"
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

// rotateCase is one principal rotate. The operator's own principal is a case of its
// own: after its rotation the secret in use here is refused.
type rotateCase struct {
	env      *testhub.Env
	own      bool
	prn, old string
	args     []string
}

func rotateCases(t *testing.T, run func(t *testing.T, tc rotateCase)) {
	for _, own := range []bool{false, true} {
		for _, form := range []string{"text", "--json"} {
			name := "principal " + form
			if own {
				name = "operator " + form
			}
			t.Run(name, func(t *testing.T) {
				tc := rotateCase{env: testhub.Start(t), own: own}
				if own {
					prn, err := tc.env.Hub.PeerPrincipal(context.Background(), tc.env.OperatorPeer)
					if err != nil {
						t.Fatal(err)
					}
					tc.prn, tc.old = prn, tc.env.OperatorSecret
					tc.args = []string{"principal", "rotate", prn, "--confirm-revoke"}
				} else {
					tc.prn, tc.old = tc.env.NewPrincipal("owner")
					tc.args = []string{"principal", "rotate", tc.prn}
				}
				if form == "--json" {
					tc.args = append(tc.args, form)
				}
				run(t, tc)
			})
		}
	}
}

func wantAll(t *testing.T, what, got string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("%s = %q, want %q in it", what, got, w)
		}
	}
}

// fullDisk refuses what is written to it, and keeps it for the test.
type fullDisk struct{ refused bytes.Buffer }

func (d *fullDisk) Write(p []byte) (int, error) {
	d.refused.Write(p)
	return 0, errors.New("no space left on device")
}

var rotatedSecret = regexp.MustCompile(`vn_(principal|operator)_[A-Za-z0-9_-]+`)

// The hub shows a new secret once. When it cannot be written, the old one has ended
// all the same: the error says so, and what to do.
func TestPrincipalRotateUnwrittenSecret(t *testing.T) {
	rotateCases(t, func(t *testing.T, tc rotateCase) {
		backup := tc.env.CloneDB(t)
		op := profileUser(t, tc.env.URL, tc.env.OperatorSecret)
		var disk fullDisk
		var errb bytes.Buffer
		code := cli.Run(tc.args, strings.NewReader(""), &disk, &errb, op.getenv)
		next := rotatedSecret.FindString(disk.refused.String())
		if code != 1 || next == "" {
			t.Fatalf("exit %d with %d bytes refused, want 1 and a secret; %q", code, disk.refused.Len(), errb.String())
		}
		wantUnwrittenNote(t, tc, errb.String())
		if strings.Contains(errb.String(), next) {
			t.Error("stderr holds the new secret")
		}
		wantCredential(t, tc.env, "old secret", tc.old, false)
		wantCredential(t, tc.env, "new secret", next, true)
		// What the error names.
		if tc.own {
			wantCredential(t, backup, "old operator secret at the backup", tc.old, true)
			return
		}
		if again := rotatedSecret.FindString(op.mustRun("--net", "p", "principal", "rotate", tc.prn)); again == "" || again == next {
			t.Errorf("the second rotation gave no new secret")
		}
	})
}

func wantUnwrittenNote(t *testing.T, tc rotateCase, errs string) {
	t.Helper()
	wantAll(t, "stderr", errs, "could not be written", "the old secret has already ended, and the new one is lost unless the output holds all of it")
	if tc.own {
		wantAll(t, "stderr", errs, "no command makes another", "backup")
	} else {
		wantAll(t, "stderr", errs, "`vecnet --net 'p' principal rotate '"+tc.prn+"'` makes another one")
	}
	if strings.Contains(errs, "save the new one") {
		t.Errorf("stderr = %q, which asks to save a secret that nobody has seen", errs)
	}
}

// When the answer to a rotation is lost, the hub may have made it. The CLI says so,
// and how to find out.
func TestPrincipalRotateLostAnswer(t *testing.T) {
	for name, lose := range map[string]struct {
		code   int
		answer func(w http.ResponseWriter, raw []byte)
	}{
		"dropped":   {3, func(http.ResponseWriter, []byte) { panic(http.ErrAbortHandler) }},
		"gateway":   {2, func(w http.ResponseWriter, _ []byte) { w.WriteHeader(http.StatusGatewayTimeout) }},
		"cut off":   {2, func(w http.ResponseWriter, raw []byte) { _, _ = w.Write(raw[:len(raw)-3]) }},
		"no secret": {2, func(w http.ResponseWriter, _ []byte) { _, _ = w.Write([]byte(`{}`)) }},
	} {
		t.Run(name, func(t *testing.T) {
			rotateCases(t, func(t *testing.T, tc rotateCase) {
				var made atomic.Value // the hub's answer to the rotation
				made.Store("")
				front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					body, _ := io.ReadAll(r.Body)
					status, _, raw, err := proxyHub(tc.env.URL, r, body)
					if err != nil {
						panic(http.ErrAbortHandler)
					}
					if strings.HasSuffix(r.URL.Path, "/rotate") {
						made.Store(rotatedSecret.FindString(string(raw)))
						lose.answer(w, raw)
						return
					}
					w.WriteHeader(status)
					_, _ = w.Write(raw)
				}))
				defer front.Close()
				op := profileUser(t, front.URL, tc.env.OperatorSecret)
				code, out, errs := op.run(tc.args...)
				if code != lose.code || out != "" {
					t.Errorf("exit %d, stdout %q, want %d and nothing", code, out, lose.code)
				}
				wantAll(t, "stderr", errs, "the rotation may have happened")
				if next := made.Load().(string); next == "" || strings.Contains(errs, next) {
					t.Errorf("the hub made no secret, or stderr holds it")
				}
				wantCredential(t, tc.env, "old secret", tc.old, false)
				// What the note says to look at tells that it has happened.
				if tc.own {
					wantAll(t, "stderr", errs, "`vecnet --net 'p' whoami`", "unauthenticated", "backup")
					if code, _, errs := op.run("--net", "p", "whoami"); code != 2 || !strings.HasPrefix(errs, "unauthenticated: ") {
						t.Errorf("whoami after the rotation: %d %q", code, errs)
					}
					return
				}
				wantAll(t, "stderr", errs, "`vecnet --net 'p' audit` lists a new rotate", "run the same command again")
				wantAll(t, "audit", op.mustRun("--net", "p", "audit"), " rotate "+tc.prn+" ")
			})
		})
	}
}

// A rotation that the hub refused, or never got, has not happened.
func TestPrincipalRotateNotMade(t *testing.T) {
	env := testhub.Start(t)
	prn, _ := env.NewPrincipal("owner")
	for name, tc := range map[string]struct {
		code   int
		rotate func(w http.ResponseWriter)
	}{
		"refused": {2, func(w http.ResponseWriter) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":"storage_busy","message":"busy","details":{}}}`))
		}},
		"unreachable": {3, nil},
	} {
		t.Run(name, func(t *testing.T) {
			var front *httptest.Server
			front = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost {
					tc.rotate(w)
					return
				}
				if tc.rotate == nil && r.URL.Path == "/v1/admin/peers" { // gone when the rotation comes
					w.Header().Set("Connection", "close")
					_ = front.Listener.Close()
				}
				_, _ = w.Write([]byte(`{"peers":[]}`))
			}))
			defer front.Close()
			code, out, errs := profileUser(t, front.URL, env.OperatorSecret).run("principal", "rotate", prn)
			if tc.rotate == nil && !strings.Contains(errs, "/rotate") {
				t.Fatalf("stderr = %q, want the rotation to be what failed", errs)
			}
			if code != tc.code || out != "" || errs == "" || strings.Contains(errs, "may have happened") {
				t.Errorf("exit %d, stdout %q, stderr %q; want %d and no word of a rotation that may have happened", code, out, errs, tc.code)
			}
		})
	}
}

// firstLine is a reader that has gone after what it got first, as head -1 has.
type firstLine struct{ got bytes.Buffer }

func (f *firstLine) Write(p []byte) (int, error) {
	if f.got.Len() > 0 {
		return 0, io.ErrClosedPipe
	}
	return f.got.Write(p)
}

// A command whose result cannot be written fails in the text form too, as it does with
// --json: the caller would go on with an empty id or secret.
func TestUnwrittenResultFails(t *testing.T) {
	env := testhub.Start(t)
	op := profileUser(t, env.URL, env.OperatorSecret)
	peer, _ := env.NewPeer("session", "A")
	for _, args := range [][]string{
		{"whoami"}, {"peer", "rotate", peer}, {"principal", "add", "--name", "P"},
		{"peer", "add", "--kind", "session", "--name", "B"}, {"team", "add", "--name", "T"},
	} {
		for _, form := range []string{"", "--json"} {
			var disk fullDisk
			var errb bytes.Buffer
			all := args
			if form != "" {
				all = append([]string{form}, args...)
			}
			if code := cli.Run(all, strings.NewReader(""), &disk, &errb, op.getenv); code != 1 || !strings.Contains(errb.String(), "no space left on device") {
				t.Errorf("%q: exit %d %q, want 1 and the cause", all, code, errb.String())
			}
		}
	}
	var out firstLine
	var errb bytes.Buffer
	_, secret := env.NewPeer("session", "two lines")
	reader := profileUser(t, env.URL, secret)
	if code := cli.Run([]string{"whoami"}, strings.NewReader(""), &out, &errb, reader.getenv); code != 0 || !strings.HasPrefix(out.got.String(), "kind peer\npeer_id ") {
		t.Errorf("whoami to a reader of one line: exit %d %q %q", code, out.got.String(), errb.String())
	}
}
