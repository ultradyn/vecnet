//go:build linux

package localhub_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localconfig"
	"github.com/XertroV/vecnet/internal/opapi"
	"github.com/XertroV/vecnet/internal/testhub"
)

// The whole way of a session to the operator: the process, the scan or a hook, the
// report, and the list that the web UI reads. Both hubs are real, and share one time.
func TestMachineAppearsOnTheMainHub(t *testing.T) {
	const idOther = "eeeeeeee-0000-4000-8000-000000000005"
	main, env := testhub.Start(t), testhub.StartLocal(t)
	t.Cleanup(env.Service.CloseReportIdle)

	// do sends a request to the main hub and wants this status.
	do := func(secret, method, path string, in any, status int, out any) (body string) {
		t.Helper()
		resp, raw := main.Do(secret, method, path, in)
		if resp.StatusCode != status {
			t.Fatalf("%s %s: %d %s, want %d", method, path, resp.StatusCode, raw, status)
		}
		if out != nil {
			must(t, json.Unmarshal(raw, out))
		}
		return string(raw)
	}
	advance := func(d time.Duration) {
		main.Now.Advance(d)
		env.Clock.Advance(d)
	}
	// pass is what the local hub does d later.
	pass := func(d time.Duration) {
		t.Helper()
		advance(d)
		must(t, env.Service.ScanOnce(ctx, env.Clock.Now()))
		env.Service.ReportOnce(ctx, env.Clock.Now())
	}
	// host is the only one in the operator's list, with this many sessions. Nothing in the
	// list may come from a session that has to stay out of it.
	host := func(online bool, total int) opapi.Host {
		t.Helper()
		var list struct{ Hosts []opapi.Host }
		body := do(main.OperatorSecret, "GET", "/v1/admin/hosts", nil, http.StatusOK, &list)
		for _, hidden := range []string{idD, "row-400", idOther, "row-500"} {
			if strings.Contains(body, hidden) {
				t.Fatalf("the list has %s, which is of a session that must not be listed:\n%s", hidden, body)
			}
		}
		if len(list.Hosts) != 1 {
			t.Fatalf("%d hosts, want 1:\n%s", len(list.Hosts), body)
		}
		if h := list.Hosts[0]; h.Online != online || h.Total != total || len(h.Sessions) != total {
			t.Fatalf("online %v with %d of %d sessions, want %v with %d:\n%s", h.Online, len(h.Sessions), h.Total, online, total, body)
		}
		return list.Hosts[0]
	}

	home := "HOME=" + env.Paths.Home
	env.Proc(50, 1, "tmux: server")
	liveClaude(t, env, claudeProc{PID: 100, PPID: 50, ID: idA, Env: []string{home}})
	env.Hook(100, start(idA))
	liveClaude(t, env, claudeProc{PID: 200, PPID: 50, ID: idB, Env: []string{home}, Args: []string{"--agent-id", "t", "--parent-session-id", idA}})
	env.Hook(200, start(idB))
	liveClaude(t, env, claudeProc{PID: 300, ID: idC, Env: []string{home}})
	liveClaude(t, env, claudeProc{PID: 400, ID: idD, Env: []string{home, "VECNET_LOCAL=0"}})
	liveClaude(t, env, claudeProc{PID: 500, ID: idOther, Env: []string{"HOME=/elsewhere", "CLAUDE_CONFIG_DIR=" + env.Paths.Home + "/.claude"}})

	var invite opapi.HostInvite
	do(main.OperatorSecret, "POST", "/v1/admin/hosts/invites", nil, http.StatusCreated, &invite)
	enrol := map[string]string{"token": invite.Token, "label": "workstation"}
	var refused struct{ Code string }
	if code := env.Post(100, localapi.CallerNone, "/v1/hosts/enrol", enrol, &refused); code != http.StatusNotFound || refused.Code != "not_found" {
		t.Fatalf("enrol at the local hub: %d %s, want 404 not_found", code, refused.Code)
	}
	var credential struct {
		HostID string `json:"host_id"`
		Secret string
	}
	do("", "POST", "/v1/hosts/enrol", enrol, http.StatusOK, &credential)
	writeHostWith(t, env.Paths.Host, localapi.HostFile{HubURL: main.URL, HostID: credential.HostID, Secret: credential.Secret}, 0o600)

	pass(0)
	host(false, 0) // the switch is still off
	must(t, localconfig.Set(env.Paths.Config, "web.list", true))
	pass(0)
	host(true, 2) // those with a hook
	pass(28 * time.Second)
	host(true, 2) // the scan knows the third one for less than 30 s
	pass(2 * time.Second)
	got := host(true, 3)
	if got.HostID != credential.HostID {
		t.Fatalf("host %s, want %s", got.HostID, credential.HostID)
	}
	byID := map[string]opapi.HostSession{}
	for _, s := range got.Sessions {
		byID[s.ID] = s
	}
	parent, mate, scanned := byID[idA], byID[idB], byID[idC]
	if parent.Key == "" || scanned.Key == "" || mate.Parent == nil || *mate.Parent != parent.Key || parent.Parent != nil || scanned.Parent != nil {
		t.Fatalf("parent %+v\nteammate %+v\nscanned %+v\nwant the first as the parent of the second, and no other link", parent, mate, scanned)
	}

	// Switching off empties the list at the next pass, and then nothing more comes.
	must(t, localconfig.Set(env.Paths.Config, "web.list", false))
	pass(2 * time.Second)
	emptied := host(true, 0)
	env.ClaudeRow(300, idC, "busy")
	pass(30 * time.Second)
	if after := host(true, 0); *after.ReceivedAt != *emptied.ReceivedAt {
		t.Fatalf("a report at %s, after the switch was turned off and the empty one of %s", *after.ReceivedAt, *emptied.ReceivedAt)
	}

	// A machine that says nothing is offline after 90 s, and its sessions are gone.
	must(t, localconfig.Set(env.Paths.Config, "web.list", true))
	pass(2 * time.Second)
	host(true, 3)
	advance(89 * time.Second)
	host(true, 3)
	advance(time.Second)
	host(false, 0)
	pass(0)
	host(true, 3)

	do(main.OperatorSecret, "DELETE", "/v1/admin/hosts/"+credential.HostID, nil, http.StatusNoContent, nil)
	env.ClaudeRow(300, idC, "idle") // not the lead: its row is not believed while it has a teammate
	pass(2 * time.Second)
	if state := webState(t, env); state != "refused" {
		t.Fatalf("state %q after the host was revoked, want refused", state)
	}
	var list struct{ Hosts []opapi.Host }
	if body := do(main.OperatorSecret, "GET", "/v1/admin/hosts", nil, http.StatusOK, &list); list.Hosts == nil || len(list.Hosts) != 0 {
		t.Fatalf("the list after the host was revoked, want it empty:\n%s", body)
	}
}
