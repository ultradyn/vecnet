package cli_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/cli"
	"github.com/XertroV/vecnet/internal/testhub"
)

const (
	okPeer   = "peer_01JZZZZZZZZZZZZZZZZZZZZZZA"
	okPrn    = "prn_01JZZZZZZZZZZZZZZZZZZZZZZB"
	okThread = "thr_01JZZZZZZZZZZZZZZZZZZZZZZC"
	okGroup  = "grp_01JZZZZZZZZZZZZZZZZZZZZZZD"
	okDly    = "dly_01JZZZZZZZZZZZZZZZZZZZZZZE"
	okRoute  = "ntf_01JZZZZZZZZZZZZZZZZZZZZZZF"
	okSub    = "sub_01JZZZZZZZZZZZZZZZZZZZZZZG"
	okTeam   = "team_01JZZZZZZZZZZZZZZZZZZZZZZH"
	okHost   = "host_01JZZZZZZZZZZZZZZZZZZZZZZJ"
	okNotice = "ntc_01JZZZZZZZZZZZZZZZZZZZZZZK"
)

// okCommands are the commands that the hub answers without a body: what each prints,
// and what it says was done when that cannot be written ("" for the same words).
var okCommands = []struct {
	args      []string
	out, done string
}{
	{args: []string{"peer", "disable", okPeer}, out: "disabled " + okPeer},
	{args: []string{"peer", "enable", okPeer}, out: "enabled " + okPeer},
	{args: []string{"peer", "archive", okPeer}, out: "archived " + okPeer},
	{args: []string{"peer", "unarchive", okPeer}, out: "unarchived " + okPeer},
	{args: []string{"peer", "rename", okPeer, "Bob"}, out: "renamed " + okPeer + " to Bob"},
	{args: []string{"peer", "move", okPeer, "--principal", okPrn}, out: "moved " + okPeer + " to " + okPrn},
	{args: []string{"peer", "scope", okPeer, "--clear"}, out: "scopes set for " + okPeer + ": allow 0 deny 0: may message everyone"},
	{args: []string{"peer", "limits", okPeer, "--sends-per-min", "1", "--threads-per-hour", "2"}, out: "limits set for " + okPeer},
	{args: []string{"peer", "avatar", okPeer, "--clear"}, out: "avatar cleared for " + okPeer},
	{args: []string{"avatar", "clear"}, out: "avatar cleared"},
	{args: []string{"principal", "limits", okPrn, "--max-peers", "0", "--creates-per-hour", "0", "--kinds", "openclaw"}, out: "limits set for " + okPrn},
	{args: []string{"principal", "scope", okPrn, "--clear"}, out: "scopes set for " + okPrn + ": allow 0 deny 0: peers it creates later may message everyone"},
	{args: []string{"thread", "archive", okThread}, out: "archived " + okThread},
	{args: []string{"thread", "unarchive", okThread}, out: "unarchived " + okThread},
	{args: []string{"thread", "budget", okThread, "7"}, out: "budget " + okThread + " 7", done: "the budget of " + okThread + " was set to 7"},
	{args: []string{"groups", "add", okGroup, okPeer}, out: "ok", done: "the members were added to " + okGroup},
	{args: []string{"groups", "unarchive", okGroup}, out: "unarchived " + okGroup},
	{args: []string{"presence", "set", "idle"}, out: "presence idle", done: "the presence was set to idle"},
	{args: []string{"presence", "subscribe", "teams"}, out: "subscribe_presence teams", done: "the presence subscription was set to teams"},
	{args: []string{"receipt", okDly, "processed"}, out: "receipt processed " + okDly, done: "the receipt processed was recorded for " + okDly},
	{args: []string{"route", "update", okRoute, "--url", "https://example.com/hook"}, out: "updated " + okRoute},
	{args: []string{"route", "remove", okRoute}, out: "removed " + okRoute},
	{args: []string{"route", "verify", okRoute}, out: "verified " + okRoute},
	{args: []string{"team", "members", okTeam, "--add", okPeer}, out: "members added to " + okTeam},
	{args: []string{"dead-letters", "retry", okDly}, out: "retry " + okDly, done: "the delivery " + okDly + " was queued again"},
	{args: []string{"dead-letters", "discard", okDly}, out: "discard " + okDly, done: "the dead letter " + okDly + " was discarded"},
	{args: []string{"subscriptions", "pause", okSub}, out: "paused " + okSub},
	{args: []string{"subscriptions", "resume", okSub}, out: "resumed " + okSub},
	{args: []string{"host", "revoke", okHost}, out: "revoked " + okHost},
	{args: []string{"notice", "clear", okNotice}, out: "notice cleared", done: "notice cleared (" + okNotice + ")"},
	{args: []string{"notice", "clear", "--kind", "restart"}, out: "no active restart notice"},
	{args: []string{"ack", "e1.5"}, out: "acked e1.5"},
}

// A command that changed something and cannot write its output says what it did, and
// ends with 1. The output of one that can write it is what scripts read, and stays.
func TestUnwrittenOkSaysWhatWasDone(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"notices":[],"principals":[]}`)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer hub.Close()
	op := profileUser(t, hub.URL, "vn_operator_stub")
	for _, tc := range okCommands {
		t.Run(strings.Join(tc.args[:2], " "), func(t *testing.T) {
			if out := op.mustRun(tc.args...); out != tc.out+"\n" {
				t.Errorf("stdout = %q, want %q", out, tc.out+"\n")
			}
			wantJSON := `{"ok":true}` + "\n"
			if tc.args[0] == "ack" {
				wantJSON = `{"acked":"e1.5"}` + "\n"
			}
			if out := op.mustRun(append([]string{"--json"}, tc.args...)...); out != wantJSON {
				t.Errorf("--json stdout = %q, want %q", out, wantJSON)
			}
			done := tc.done
			if done == "" {
				done = tc.out
			}
			want := "vecnet: " + done + ", but the output could not be written: no space left on device\n"
			for _, args := range [][]string{tc.args, append([]string{"--json"}, tc.args...)} {
				var disk fullDisk
				var errb bytes.Buffer
				code := cli.Run(args, strings.NewReader(""), &disk, &errb, op.getenv)
				if code != 1 || errb.String() != want {
					t.Errorf("%q: exit %d, stderr %q, want exit 1 and %q", args, code, errb.String(), want)
				}
			}
		})
	}
}

// The same against a real hub: the change is there, and is not made a second time
// by the command itself.
func TestUnwrittenOkChangeIsMade(t *testing.T) {
	env := testhub.Start(t)
	op := profileUser(t, env.URL, env.OperatorSecret)
	peer, _ := env.NewPeer("session", "alice")
	var disk fullDisk
	var errb bytes.Buffer
	if code := cli.Run([]string{"peer", "rename", peer, "renamed-one"}, strings.NewReader(""), &disk, &errb, op.getenv); code != 1 {
		t.Fatalf("exit %d, want 1; stderr %q", code, errb.String())
	}
	wantAll(t, "stderr", errb.String(), "renamed "+peer+" to renamed-one", "could not be written")
	if peers := op.mustRun("peers"); !strings.Contains(peers, "renamed-one") {
		t.Errorf("the peer has its old name: %q", peers)
	}
}
