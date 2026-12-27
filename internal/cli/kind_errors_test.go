package cli_test

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/onboarding"
	"github.com/XertroV/vecnet/internal/testhub"
)

func TestUnknownKindErrorsNameAllowedValues(t *testing.T) {
	t.Run("agent kinds and agent add list allowed kinds on one line", func(t *testing.T) {
		h := newAgentHub(t, func() []onboarding.KindSpec { return onboarding.Specs() })
		u := agentOperator(t, h.srv.URL)

		for _, args := range [][]string{
			{"agent", "kinds", "--kind", "bogus"},
			{"agent", "add", "--kind", "bogus", "--name", "n"},
		} {
			code, out, errs := u.run(args...)
			if code != 1 || out != "" {
				t.Fatalf("%v = exit %d stdout %q stderr %q, want exit 1", args, code, out, errs)
			}
			line := strings.TrimSuffix(errs, "\n")
			if strings.Contains(line, "\n") {
				t.Errorf("%v stderr is not one line: %q", args, errs)
			}
			for _, want := range []string{"unknown kind", "bogus", "session", "launcher", "openclaw", "pagchat-bot", "grokbot", "dot"} {
				if !strings.Contains(line, want) {
					t.Errorf("%v stderr = %q, missing %q", args, errs, want)
				}
			}
		}
		if len(h.posts()) != 0 {
			t.Fatalf("unknown kind sent %d POSTs, want 0", len(h.posts()))
		}
	})

	t.Run("agent kinds sanitizes hostile hub kind names", func(t *testing.T) {
		hostile := []onboarding.KindSpec{
			{Kind: "good"},
			{Kind: "bad\x1b[31m\r\nline2\u202e\u0085\u2028\u2029tail"},
			{Kind: "   "},
		}
		h := newAgentHub(t, func() []onboarding.KindSpec { return hostile })
		u := agentOperator(t, h.srv.URL)

		for _, args := range [][]string{
			{"agent", "kinds", "--kind", "x\x1b[2J\ny"},
			{"agent", "add", "--kind", "x\x1b[2J\ny", "--name", "n"},
		} {
			code, _, errs := u.run(args...)
			if code != 1 {
				t.Fatalf("%v = exit %d %q, want 1", args, code, errs)
			}
			line := strings.TrimSuffix(errs, "\n")
			if strings.ContainsAny(line, "\r\n\x1b\u202e\u0085\u2028\u2029") {
				t.Errorf("%v stderr carries unsafe terminal characters: %q", args, errs)
			}
			if !strings.Contains(line, "good") || !strings.Contains(line, "bad") {
				t.Errorf("%v stderr = %q, want sanitized kinds", args, errs)
			}
		}
	})

	t.Run("a blank kind leaves no gap in the message", func(t *testing.T) {
		h := newAgentHub(t, func() []onboarding.KindSpec { return onboarding.Specs() })
		u := agentOperator(t, h.srv.URL)
		for _, args := range [][]string{
			{"agent", "kinds", "--kind", "   "},
			{"agent", "kinds", "--kind", "\n"},
			{"agent", "add", "--kind", "   ", "--name", "n"},
		} {
			if code, _, errs := u.run(args...); code != 1 || !strings.Contains(errs, ": unknown kind; allowed: session") {
				t.Errorf("%q = exit %d %q, want 1 and no gap before the allowed kinds", args, code, errs)
			}
		}
	})

	t.Run("agent kinds empty list omits empty allowed suffix", func(t *testing.T) {
		h := newAgentHub(t, func() []onboarding.KindSpec { return nil })
		u := agentOperator(t, h.srv.URL)
		code, _, errs := u.run("agent", "kinds", "--kind", "bogus")
		if code != 1 || !strings.Contains(errs, "unknown kind") || strings.Contains(errs, "allowed:") {
			t.Fatalf("empty kinds = exit %d %q", code, errs)
		}
	})

	t.Run("notice clear and notice post name allowed notice kinds", func(t *testing.T) {
		env := testhub.Start(t)
		op := profileUser(t, env.URL, env.OperatorSecret)

		code, out, errs := op.run("notice", "clear", "--kind", "bogus")
		if code != 1 || out != "" {
			t.Fatalf("notice clear = exit %d stdout %q stderr %q, want 1", code, out, errs)
		}
		line := strings.TrimSuffix(errs, "\n")
		if strings.Contains(line, "\n") {
			t.Errorf("notice clear stderr is not one line: %q", errs)
		}
		for _, want := range []string{"unknown notice kind", "moving", "restart", "maintenance"} {
			if !strings.Contains(line, want) {
				t.Errorf("notice clear stderr = %q, missing %q", errs, want)
			}
		}

		code, _, errs = op.run("notice", "clear", "--kind", "bad\x1b[31m\nkind")
		if code != 1 || strings.ContainsAny(strings.TrimSuffix(errs, "\n"), "\r\n\x1b") {
			t.Errorf("notice clear hostile kind = exit %d %q", code, errs)
		}

		for _, empty := range []string{"", "   "} {
			code, _, errs = op.run("notice", "clear", "--kind", empty)
			if code != 1 {
				t.Fatalf("notice clear --kind %q = exit %d %q, want 1", empty, code, errs)
			}
			want := "vecnet: notice clear: unknown notice kind; allowed: moving, restart, maintenance\n"
			if errs != want {
				t.Errorf("notice clear --kind %q stderr = %q, want %q", empty, errs, want)
			}
		}

		code, _, errs = op.run("notice", "post", "--kind", "bogus", "--message", "hi")
		if code != 2 {
			t.Fatalf("notice post unknown kind = exit %d %q, want 2", code, errs)
		}
		for _, want := range []string{"moving", "restart", "maintenance"} {
			if !strings.Contains(errs, want) {
				t.Errorf("notice post stderr = %q, missing %q", errs, want)
			}
		}
	})

	t.Run("peer add and peer invite name allowed peer kinds on hub rejection", func(t *testing.T) {
		env := testhub.Start(t)
		op := profileUser(t, env.URL, env.OperatorSecret)

		code, _, errs := op.run("peer", "add", "--kind", "bogus", "--name", "n")
		if code != 2 {
			t.Fatalf("peer add unknown kind = exit %d %q, want 2", code, errs)
		}
		wantPeerKinds := "allowed peer kinds: " + strings.Join(slices.Sorted(maps.Keys(hub.PeerKinds)), ", ")
		if !strings.Contains(errs, wantPeerKinds) {
			t.Errorf("peer add stderr = %q, want %q", errs, wantPeerKinds)
		}

		code, _, errs = op.run("peer", "invite", "--kind", "bogus", "--name", "n")
		if code != 2 {
			t.Fatalf("peer invite unknown kind = exit %d %q, want 2", code, errs)
		}
		for _, want := range []string{"session", "launcher", "grokbot", "openclaw", "pagchat-bot"} {
			if !strings.Contains(errs, want) {
				t.Errorf("peer invite stderr = %q, missing %q", errs, want)
			}
		}

		// A valid kind rejected for another reason must not be followed by the
		// allowed-kinds list (for example, operator without the operator principal).
		code, _, errs = op.run("peer", "add", "--kind", "operator", "--name", "ExtraOp")
		if code != 2 {
			t.Fatalf("peer add --kind operator = exit %d %q, want 2", code, errs)
		}
		if !strings.Contains(errs, "reserved to the operator principal") {
			t.Errorf("peer add --kind operator stderr = %q, want reserved error", errs)
		}
		if strings.Contains(errs, "allowed peer kinds:") {
			t.Errorf("peer add --kind operator attached misleading unknown-kind hint: %q", errs)
		}
	})

	t.Run("source add names allowed source kinds", func(t *testing.T) {
		env := testhub.Start(t)
		op := profileUser(t, env.URL, env.OperatorSecret)
		target, _ := env.NewPeer("session", "Target")

		code, _, errs := op.run("source", "add", "--kind", "bogus", "--name", "s1", "--route", target)
		if code != 2 {
			t.Fatalf("source add unknown kind = exit %d %q, want 2", code, errs)
		}
		if !strings.Contains(errs, "allowed source kinds: github") {
			t.Errorf("source add stderr = %q, want allowed source kinds: github", errs)
		}

		// Confirm the named source kind is accepted by the hub.
		code, _, errs = op.run("source", "add", "--kind", "github", "--name", "s1", "--route", target)
		if code != 0 {
			t.Fatalf("source add --kind github = exit %d %q, want 0", code, errs)
		}
	})

	t.Run("principal limits names allowed provisionable peer kinds", func(t *testing.T) {
		env := testhub.Start(t)
		op := profileUser(t, env.URL, env.OperatorSecret)

		code, out, errs := op.run("--json", "principal", "add", "--name", "Provisioner")
		if code != 0 {
			t.Fatalf("principal add = exit %d stdout %q stderr %q", code, out, errs)
		}
		var created struct {
			PrincipalID string `json:"principal_id"`
		}
		if err := json.Unmarshal([]byte(out), &created); err != nil || created.PrincipalID == "" {
			t.Fatalf("principal add json = %q err %v", out, err)
		}

		var prov []string
		for k := range hub.PeerKinds {
			if !hub.NeverProvisionable[k] {
				prov = append(prov, k)
			}
		}
		slices.Sort(prov)
		wantHint := "allowed provisionable peer kinds: " + strings.Join(prov, ", ")

		for _, bad := range []string{"bogus", "session", "grokbot,bogus"} {
			code, _, errs = op.run("principal", "limits", created.PrincipalID, "--max-peers", "1", "--creates-per-hour", "1", "--kinds", bad)
			if code != 2 {
				t.Fatalf("principal limits --kinds %q = exit %d %q, want 2", bad, code, errs)
			}
			if !strings.Contains(errs, wantHint) {
				t.Errorf("principal limits --kinds %q stderr = %q, want %q", bad, errs, wantHint)
			}
		}

		code, _, errs = op.run("principal", "limits", created.PrincipalID, "--max-peers", "1", "--creates-per-hour", "1", "--kinds", strings.Join(prov, ","))
		if code != 0 {
			t.Fatalf("principal limits valid kinds = exit %d %q, want 0", code, errs)
		}
	})

	t.Run("valid kind rejected on field kind gets no allowed-kinds hint", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/hub/identity" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			field := "kind"
			if strings.HasSuffix(r.URL.Path, "/limits") {
				field = "kinds"
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{
					"code":    "invalid_value",
					"message": "kind rejected for another policy reason",
					"details": map[string]any{"field": field},
				},
			})
		}))
		defer srv.Close()

		op := profileUser(t, srv.URL, "vn_operator_testsecret")
		for _, args := range [][]string{
			{"peer", "add", "--kind", "session", "--name", "n"},
			{"peer", "invite", "--kind", "session", "--name", "n"},
			{"notice", "post", "--kind", "maintenance", "--message", "hi"},
			{"source", "add", "--kind", "github", "--name", "s1", "--route", "peer_01ARZ3NDEKTSV4RRFFQ69G5FAV"},
			{"principal", "limits", "prn_01ARZ3NDEKTSV4RRFFQ69G5FAV", "--max-peers", "1", "--creates-per-hour", "1", "--kinds", "grokbot"},
		} {
			code, _, errs := op.run(args...)
			if code != 2 {
				t.Fatalf("%v = exit %d %q, want 2", args, code, errs)
			}
			if strings.Contains(errs, "allowed ") {
				t.Errorf("%v stderr attached allowed-kinds hint for valid kind: %q", args, errs)
			}
		}
	})
}

func TestAgentAddDotEndsWithNewlineAndKeepsJSONClean(t *testing.T) {
	env := testhub.Start(t)
	op := profileUser(t, env.URL, env.OperatorSecret)

	code, out, errs := op.run("agent", "add", "--kind", "dot", "--name", "Dot One")
	if code != 0 {
		t.Fatalf("agent add dot = exit %d stdout %q stderr %q", code, out, errs)
	}
	if !strings.HasSuffix(out, "\n") {
		t.Fatalf("agent add dot stdout %q has no trailing newline", out)
	}
	if strings.Count(out, "\n") != 1 {
		t.Fatalf("agent add dot stdout %q should be one bare code line", out)
	}
	trimmed := strings.TrimSuffix(out, "\n")
	if !linkCodeRe.MatchString(trimmed) {
		t.Fatalf("agent add dot stdout line %q is not a bare link code", trimmed)
	}
	if !strings.Contains(errs, "peer_id ") {
		t.Fatalf("agent add dot stderr %q missing metadata", errs)
	}

	// --json keeps human_output as the bare code without a newline.
	code, jout, jerrs := op.run("--json", "agent", "add", "--kind", "dot", "--name", "Dot Two")
	if code != 0 {
		t.Fatalf("agent add dot --json = exit %d stdout %q stderr %q", code, jout, jerrs)
	}
	var parsed struct {
		HumanOutput string `json:"human_output"`
	}
	if err := json.Unmarshal([]byte(jout), &parsed); err != nil {
		t.Fatalf("unmarshal %q: %v", jout, err)
	}
	if !linkCodeRe.MatchString(parsed.HumanOutput) {
		t.Fatalf("json human_output = %q, want bare link code without newline", parsed.HumanOutput)
	}

	// Kinds whose human_output already ends with a newline do not get a second one.
	h := newAgentHub(t, func() []onboarding.KindSpec { return onboarding.Specs() })
	h.onPost = func(n int, body map[string]any, w http.ResponseWriter) {
		writeAgentResult(w, http.StatusCreated, createdResult(body, "peer_s", "invite line\n"))
	}
	u := agentOperator(t, h.srv.URL)
	code, sout, serrs := u.run("agent", "add", "--kind", "session", "--name", "Sess")
	if code != 0 || sout != "invite line\n" {
		t.Fatalf("agent add session = exit %d stdout %q stderr %q, want single trailing newline", code, sout, serrs)
	}
}
