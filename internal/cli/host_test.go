package cli_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/cli"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/opapi"
	"github.com/XertroV/vecnet/internal/testhub"
)

func TestHostCommands(t *testing.T) {
	env := testhub.Start(t)
	ctx := context.Background()
	u := profileUser(t, env.URL, env.OperatorSecret)
	code, out, errs := u.run("host", "invite", "--ttl", "1h")
	if code != 0 || !strings.HasPrefix(out, "printf %s 'vn_hostinvite_") || !strings.HasSuffix(out, " --token - --write\n") ||
		strings.Contains(errs, "vn_hostinvite_") || !strings.Contains(errs, "Shown once.") ||
		!strings.Contains(errs, "needs a vecnet version that has `vecnet local enable --web`; no released version has it yet") {
		t.Fatal(code, errs)
	}
	if want := envelope.FormatTime(env.Now.Now().Add(time.Hour)); !strings.Contains(errs, want) {
		t.Fatalf("stderr %q lacks the expiry %s", errs, want)
	}
	bidi := string(rune(0x202e))
	id, _, err := env.Hub.RedeemHostInvite(ctx, strings.Split(out, "'")[1], "bad\x1b[31m"+bidi+"label")
	if err != nil {
		t.Fatal(err)
	}
	line := u.mustRun("host", "list")
	if !strings.HasPrefix(line, id+" ") || !strings.Contains(line, " offline sessions=0 last_seen=never version=-") || strings.ContainsAny(line, "\x1b"+bidi) {
		t.Fatalf("%q", line)
	}

	// A label with spaces cannot pass for the fields after it.
	report := opapi.HostReport{Version: "0.3.0", Label: "x offline sessions=9", Total: 3, Sessions: []opapi.HostSession{{Key: "k", Client: "claude"}}}
	if err := env.Hub.ReportHost(ctx, id, report); err != nil {
		t.Fatal(err)
	}
	if line, want := u.mustRun("host", "list"), id+" x_offline_sessions=9 online sessions=3 last_seen="+envelope.FormatTime(env.Now.Now())+" version=0.3.0\n"; line != want {
		t.Fatalf("list = %q, want %q", line, want)
	}

	for _, args := range [][]string{
		{"host"}, {"host", "revoke"}, {"host", "revoke", env.OperatorPeer}, {"host", "invite", "x"}, {"host", "list", "x"},
		{"host", "invite", "--ttl", "soon"}, {"host", "list", "--copy"}, {"host", "revoke", id, "--ttl", "1h"}, {"host", "rename", id},
	} {
		if code, out, errs := u.run(args...); code != 1 || out != "" || strings.Contains(errs, "unknown command") {
			t.Errorf("%v: exit %d, stdout %q, stderr %q", args, code, out, errs)
		}
	}
	if out := u.mustRun("host", "revoke", id); out != "revoked "+id+"\n" {
		t.Fatal(out)
	}
	if out := u.mustRun("host", "list"); out != "" {
		t.Fatal(out)
	}
	if code, _, errs := u.run("host", "revoke", id); code != 2 || !strings.HasPrefix(errs, "unknown_host: ") {
		t.Errorf("second revoke: exit %d, stderr %q", code, errs)
	}
	if code, _, errs := u.run("thread", id); code != 1 || !strings.Contains(errs, "looks like a host ID") {
		t.Errorf("a host id as a thread: exit %d, stderr %q", code, errs)
	}
	if !strings.Contains(u.mustRun("--help"), "host invite [--ttl 24h]") {
		t.Error("help")
	}
}

func TestHostCommandsJSON(t *testing.T) {
	env := testhub.Start(t)
	u := profileUser(t, env.URL, env.OperatorSecret)
	var inv opapi.HostInvite
	if err := json.Unmarshal([]byte(u.mustRun("host", "invite", "--json")), &inv); err != nil {
		t.Fatal(err)
	}
	if want := envelope.FormatTime(env.Now.Now().Add(24 * time.Hour)); inv.ExpiresAt != want || !strings.Contains(inv.Command, "'"+inv.Token+"'") {
		t.Fatalf("expires_at %s, want %s; command names the token: %t", inv.ExpiresAt, want, strings.Contains(inv.Command, inv.Token))
	}
	id, _, err := env.Hub.RedeemHostInvite(context.Background(), inv.Token, "workstation")
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Now   string       `json:"now"`
		Hosts []opapi.Host `json:"hosts"`
	}
	if err := json.Unmarshal([]byte(u.mustRun("host", "list", "--json")), &list); err != nil {
		t.Fatal(err)
	}
	if list.Now == "" || len(list.Hosts) != 1 || list.Hosts[0].HostID != id {
		t.Fatalf("list --json = %+v", list)
	}
	if out := u.mustRun("host", "revoke", id, "--json"); out != "{\"ok\":true}\n" {
		t.Fatalf("revoke --json = %q", out)
	}
}

// Every field comes from a server, and the copied command is pasted into a
// shell, where a line break would run what stands before it.
func TestHostTextIsOneCleanLine(t *testing.T) {
	const hostile = "x\u202e\u200b\x1b[2K\u009b\r\ny"
	const shown = "x   [2K  y"
	const column = "x___[2K__y"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			writeJSONMap(w, http.StatusCreated, map[string]any{"token": "vn_hostinvite_synthetic", "expires_at": hostile, "command": "vn_hostinvite_synthetic " + hostile})
			return
		}
		writeJSONMap(w, http.StatusOK, map[string]any{"hosts": []any{map[string]any{"host_id": hostile, "label": hostile, "last_seen": hostile, "version": hostile}}})
	}))
	defer srv.Close()
	u := profileUser(t, srv.URL, "vn_operator_synthetic")
	if got, want := u.mustRun("host", "list"), shown+" "+column+" offline sessions=0 last_seen="+shown+" version="+shown+"\n"; got != want {
		t.Errorf("list = %q, want %q", got, want)
	}

	// The script fails when its arguments hold more than the tool's own flags:
	// other users of the machine can read them.
	bin, clip, tool := t.TempDir(), filepath.Join(t.TempDir(), "clip"), "xclip"
	if runtime.GOOS == "windows" {
		tool = "clip.exe"
	}
	cli.CLIFixtureProgram(t, bin, tool, "#!/bin/sh\n[ \"$*\" = '-selection clipboard' ] && cat > '"+clip+"'\n", cli.CLIFixtureProgramSpec{Kind: "clipboard", Log: clip})
	command := "vn_hostinvite_synthetic " + shown
	for path, note := range map[string]string{bin: "copied to the clipboard (" + tool + ")\n", t.TempDir(): "not copied: no clipboard tool found"} {
		u.env["PATH"] = path
		code, out, errs := u.run("host", "invite", "--copy")
		if code != 0 || out != command+"\n" || !strings.Contains(errs, shown) || !strings.Contains(errs, note) {
			t.Errorf("invite --copy: exit %d, stdout %q, stderr %q", code, out, errs)
		}
		if strings.Contains(errs, "vn_hostinvite_") || strings.ContainsAny(errs, "\u202e\u200b\u009b\x1b\r") {
			t.Errorf("stderr holds the token or a control character: %q", errs)
		}
	}
	if got, err := os.ReadFile(clip); err != nil || string(got) != command {
		t.Errorf("clipboard = %q (%v), want %q", got, err, command)
	}
}

// An older hub, or a proxy in front of it, must not look like a success or
// leave the operator without a next step.
func TestHostCommandsWithoutAnAnswer(t *testing.T) {
	status, body := 0, ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	u := profileUser(t, srv.URL, "vn_operator_synthetic")
	const id = "host_01M00000000000000000000000"
	status, body = http.StatusNotFound, `{"error":{"code":"not_found","message":"no such endpoint","details":{}}}`
	for _, args := range [][]string{{"host", "invite"}, {"host", "list"}, {"host", "revoke", id}} {
		if code, out, errs := u.run(args...); code != 2 || out != "" || !strings.Contains(errs, "update the hub") {
			t.Errorf("%v on an older hub: exit %d, stdout %q, stderr %q", args, code, out, errs)
		}
	}
	body = `{"error":{"code":"unknown_host","message":"no such host","details":{}}}`
	if _, _, errs := u.run("host", "revoke", id); strings.Contains(errs, "update the hub") {
		t.Errorf("an unknown host: %q", errs)
	}
	status = http.StatusOK
	for _, args := range [][]string{{"host", "invite"}, {"host", "invite", "--json"}, {"host", "list"}, {"host", "list", "--json"}} {
		for _, body = range []string{"{}", "null", "<html>"} {
			if code, out, errs := u.run(args...); code != 2 || out != "" || !strings.HasPrefix(errs, "bad_response: ") {
				t.Errorf("%v with the answer %s: exit %d, stdout %q, stderr %q", args, body, code, out, errs)
			}
		}
	}
}
