package cli_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Text stored by others can hold characters that reorder or hide the rest of
// a terminal line. Every listing prints them as spaces; --json keeps them.
func TestListingsStripInvisibleFormatting(t *testing.T) {
	const (
		hostile = "x\u202egnp.exe\u200b!\x1b[2K"
		shown   = "x gnp.exe ! [2K"
		unseen  = "x\u202egnp.exe\u200b!" // JSON escapes the control characters itself
		message = "msg_00000000000000000000000001"
		thread  = "thr_00000000000000000000000001"
		peer    = "peer_00000000000000000000000001"
	)
	answers := map[string]any{
		"/v1/threads": map[string]any{"threads": []any{map[string]any{"thread_id": thread, "title": hostile, "participants": []string{peer}}}},
		"/v1/threads/" + thread + "/messages": map[string]any{"messages": []any{map[string]any{
			"message_id": message, "thread_id": thread, "sender": peer, "sender_info": map[string]any{"name": hostile}, "content": map[string]any{"text": hostile}}}},
		"/v1/peers":               map[string]any{"peers": []any{map[string]any{"peer_id": peer, "name": hostile, "kind": "session"}}},
		"/v1/admin/principals":    map[string]any{"principals": []any{map[string]any{"principal_id": "prn_1", "name": hostile}}},
		"/v1/admin/teams":         map[string]any{"teams": []any{map[string]any{"team_id": "team_1", "name": hostile}}},
		"/v1/admin/routes":        map[string]any{"routes": []any{map[string]any{"route_id": "rte_1", "host": hostile, "grokbot_transport": hostile}}},
		"/v1/admin/dead-letters":  map[string]any{"dead_letters": []any{map[string]any{"delivery_id": "dly_1", "last_error": hostile}}},
		"/v1/admin/sources":       map[string]any{"sources": []any{map[string]any{"source_id": "src_1", "name": hostile, "event_allow": []string{hostile}}}},
		"/v1/admin/subscriptions": []any{map[string]any{"sub_id": "sub_1", "url": hostile, "expires_at": hostile, "paused_reason": hostile, "last_refresh_at": hostile}},
		"/v1/admin/audit": map[string]any{"entries": []any{map[string]any{"at": "t", "actor": "operator", "action": "peer_rename", "target_ids": []string{peer, hostile},
			"detail": map[string]any{"old_name": hostile + "\nforged line", "new_name": "plain", "nested": []any{hostile}}}}},
		"/v1/diag/mcp": map[string]any{"records": []any{map[string]any{"sequence": 1, "time": "t", "kind": "oauth.client_registered",
			"fields": map[string]any{"client_name": unseen}}}},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body, ok := answers[r.URL.Path]; ok {
			_ = json.NewEncoder(w).Encode(body)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	u := profileUser(t, srv.URL, "vn_operator_synthetic")
	// diag prints its fields as JSON.
	if out := u.mustRun("diag", "mcp"); !strings.Contains(out, `{"client_name":"x gnp.exe !"}`) || strings.ContainsAny(out, "\u202e\u200b") {
		t.Errorf("diag mcp: %q", out)
	}
	if out := u.mustRun("--json", "diag", "mcp"); !strings.Contains(out, unseen) {
		t.Errorf("diag mcp --json changed a value: %q", out)
	}
	for command, fields := range map[string]int{
		"threads": 1, "thread " + thread: 1, "peers": 1, "principal list": 1, "team list": 1,
		"route list": 2, "dead-letters list": 1, "source list": 2, "subscriptions list": 4, "audit": 3,
	} {
		t.Run(command, func(t *testing.T) {
			args := strings.Fields(command)
			out := u.mustRun(args...)
			if n := strings.Count(out, shown); n != fields || strings.ContainsAny(out, "\u202e\u200b\x1b") {
				t.Errorf("%d of %d fields shown as %q: %q", n, fields, shown, out)
			}
			if strings.Contains(out, "\nforged") {
				t.Errorf("a stored value starts a line of its own: %q", out)
			}
			dec := json.NewDecoder(strings.NewReader(u.mustRun(append(args, "--json")...)))
			kept := 0
			for {
				tok, err := dec.Token()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				if text, ok := tok.(string); ok && strings.HasPrefix(text, hostile) {
					kept++
				}
			}
			if kept < fields {
				t.Errorf("--json kept %d of %d fields", kept, fields)
			}
		})
	}
}

// The hub quotes stored names in some of its errors.
func TestHubErrorTextIsOneCleanLine(t *testing.T) {
	const hostile = "x\u202egnp.exe\u200b\x1b[2K\x1b]0;title\x07\r\nforged line"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeHubProblem(w, 422, "name_not_open", "this invite set your name ("+hostile+")")
	}))
	defer srv.Close()
	for _, args := range [][]string{
		{"enrol", "--hub", srv.URL, "--token", "synthetic-token", "--name", "Scout", "--profile", "scout"},
		{"peers"},
		{"send", "peer_00000000000000000000000001", "text", "--hold"},
	} {
		code, out, errs := profileUser(t, srv.URL, "synthetic-secret").run(args...)
		if want := "name_not_open: this invite set your name (x gnp.exe  [2K ]0;title  forged line)\n"; code != 2 || out != "" || errs != want {
			t.Errorf("%s: exit %d %q, stderr %q, want %q", args[0], code, out, errs, want)
		}
	}
}

// A hub that moved is not verified yet when an enrolment learns of it.
func TestMovedHubHintIsOneCleanLine(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSONMap(w, http.StatusGone, map[string]any{"error": map[string]any{"code": "hub_moved", "message": "moved",
			"details": map[string]any{"new_url": "https://new.example/\u202egnp\u009b2K"}}})
	}))
	defer srv.Close()
	code, out, errs := newUser(t).run("enrol", "--hub", srv.URL, "--token", "synthetic-token", "--profile", "scout")
	if want := "hub_moved: hub moved\nhub moved to https://new.example/ gnp 2K; ask for an invite there\n"; code != 2 || out != "" || errs != want {
		t.Errorf("exit %d %q, stderr %q, want %q", code, out, errs, want)
	}
}
