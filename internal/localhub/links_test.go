//go:build linux

package localhub_test

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localhub"
	"github.com/XertroV/vecnet/internal/testhub"
)

const idX = "eeeeeeee-0000-4000-8000-000000000005"

type node struct {
	comm string
	args []string // without argv[0]
	id   string
}

func startChain(t *testing.T, e *testhub.LocalEnv, chain []node) {
	t.Helper()
	ppid, depth := 1, 1
	for i, n := range chain {
		pid := (i + 1) * 100
		argv := append([]string{n.comm}, n.args...)
		if n.comm == "2.1.357" {
			argv[0] = "/x/claude/versions/2.1.357"
		}
		e.Proc(pid, ppid, n.comm, argv...)
		if n.comm == "2.1.357" {
			e.Exe(pid, "/x/claude/versions/2.1.357")
		}
		if depth > 1 {
			e.Namespace(pid, depth)
		}
		if n.comm == "bwrap" {
			depth++
		}
		if n.id != "" {
			client := n.comm
			if client == "2.1.357" {
				client = localapi.ClientClaude
			}
			if client == localapi.ClientAgy {
				e.AgyLock(pid, n.id)
			}
			e.Proc(pid+1, pid, "vecnet")
			e.Hook(pid+1, localapi.HookRequest{Client: client, Event: "session-start", Source: "startup", SessionID: n.id, Cwd: "/work/payload"})
		}
		ppid = pid
	}
}

func parentOf(t *testing.T, e *testhub.LocalEnv, sessionID string) (parent, via string) {
	t.Helper()
	err := e.Hub.DB.QueryRow(`SELECT coalesce(p.client || ':' || p.session_id, ''), coalesce(c.parent_via, '')
		FROM local_sessions c LEFT JOIN local_sessions p ON p.peer_id = c.parent_peer_id
		WHERE c.session_id = ? ORDER BY c.created_at DESC, c.peer_id DESC LIMIT 1`, sessionID).Scan(&parent, &via)
	if err != nil {
		t.Fatalf("parentOf(%s): %v", sessionID, err)
	}
	return parent, via
}

func wantParent(t *testing.T, e *testhub.LocalEnv, sessionID, wantAddr, wantVia string) {
	t.Helper()
	parent, via := parentOf(t, e, sessionID)
	if parent != wantAddr || via != wantVia {
		t.Fatalf("%s: parent %q via %q, want %q via %q", sessionID, parent, via, wantAddr, wantVia)
	}
}

func startIn(t *testing.T, e *testhub.LocalEnv, comm, id string, pid int, token string) localapi.HookResponse {
	t.Helper()
	if _, ok := e.Tree.ID(50); !ok {
		e.Proc(50, 1, "tmux: server")
	}
	if _, ok := e.Tree.ID(pid); !ok { // else it registers late
		e.Proc(pid, 50, comm)
	}
	if comm == localapi.ClientAgy {
		e.AgyLock(pid, id)
	}
	e.Proc(pid+1, pid, "vecnet")
	return e.Hook(pid+1, localapi.HookRequest{
		Client: comm, Event: "session-start", Source: "startup", SessionID: id, Cwd: "/work/payload", LaunchToken: token,
	})
}

func ask(t *testing.T, e *testhub.LocalEnv, pid int) string {
	t.Helper()
	c, err := e.Service.Caller(ctx, pid, localapi.CallerShell)
	must(t, err)
	tok, err := e.Service.LaunchToken(ctx, c)
	must(t, err)
	return tok.Token
}

func TestLaunchToken(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(100, 1, "claude")
	e.Proc(101, 100, "vecnet")
	lead := e.Hook(101, start(idA))

	c, err := e.Service.Caller(ctx, 101, localapi.CallerShell)
	must(t, err)
	auditBefore := e.Count(`SELECT count(*) FROM audit`)

	tok, err := e.Service.LaunchToken(ctx, c)
	must(t, err)
	if tok.API != localapi.API || !localapi.ValidLaunchToken(tok.Token) {
		t.Fatalf("got %+v", tok)
	}
	wantExp := envelope.FormatTime(e.Clock.Now().Add(time.Hour))
	if tok.ExpiresAt != wantExp {
		t.Fatalf("expires_at %s, want %s", tok.ExpiresAt, wantExp)
	}
	if n := e.Count(`SELECT count(*) FROM local_launch_tokens WHERE token_hash = ? AND parent_peer_id = ? AND expires_at = ? AND used_at IS NULL`,
		auth.HashSecret(tok.Token), lead.Peer, wantExp); n != 1 {
		t.Fatalf("%d rows hold hash", n)
	}
	if after := e.Count(`SELECT count(*) FROM audit`); after != auditBefore {
		t.Fatalf("%d audit rows written, want 0", after-auditBefore)
	}

	// Uses the hub clock, not wall time.
	e.Clock.Advance(15 * time.Minute)
	tok2, err := e.Service.LaunchToken(ctx, c)
	must(t, err)
	if tok2.Token == tok.Token || tok2.ExpiresAt != envelope.FormatTime(e.Clock.Now().Add(time.Hour)) {
		t.Fatalf("second token %+v", tok2)
	}

	// Terminal, hidden, and unregistered callers are refused and store nothing.
	before := e.Count(`SELECT count(*) FROM local_launch_tokens`)
	e.Proc(400, 1, "bash")
	term, err := e.Service.Caller(ctx, 400, localapi.CallerShell)
	must(t, err)
	if _, err := e.Service.LaunchToken(ctx, term); codeOf(err) != localapi.CodeNotASession {
		t.Fatalf("terminal: %v, want %s", err, localapi.CodeNotASession)
	}
	if _, err := e.Service.LaunchToken(ctx, localhub.Caller{Client: localapi.ClientAgy, Hidden: true}); codeOf(err) != localapi.CodeHiddenConversation {
		t.Fatalf("hidden: %v, want %s", err, localapi.CodeHiddenConversation)
	}
	if _, err := e.Service.LaunchToken(ctx, localhub.Caller{Client: localapi.ClientClaude}); codeOf(err) != localapi.CodeSessionNotRegistered {
		t.Fatalf("unregistered: %v, want %s", err, localapi.CodeSessionNotRegistered)
	}
	if after := e.Count(`SELECT count(*) FROM local_launch_tokens`); after != before {
		t.Fatalf("refused calls stored %d rows", after-before)
	}

	// Concurrent token requests produce distinct valid tokens.
	const n = 8
	tokens := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			got, err := e.Service.LaunchToken(ctx, c)
			if err != nil {
				t.Errorf("concurrent %d: %v", i, err)
				return
			}
			tokens[i] = got.Token
		})
	}
	wg.Wait()
	seen := map[string]bool{}
	for _, s := range tokens {
		if !localapi.ValidLaunchToken(s) || seen[s] {
			t.Errorf("bad or duplicate token %q", s)
		}
		seen[s] = true
	}
}

func TestLinkByAncestry(t *testing.T) {
	sh := node{comm: "bash"}
	daemon := node{comm: "2.1.357", args: []string{"daemon", "run"}}
	box := node{comm: "bwrap"} // everything below it is one process namespace deeper
	host := node{comm: "2.1.357", args: []string{"--bg-pty-host", "/s", "80", "24", "--", "f"}}
	for _, c := range []struct {
		name  string
		chain []node
		want  string
	}{
		{"claude starts agy", []node{{"claude", nil, idA}, sh, {"agy", nil, idX}}, "claude:" + idA},
		{"agy starts claude", []node{{"agy", nil, idA}, sh, {"claude", nil, idX}}, "agy:" + idA},
		{"claude starts claude", []node{{"claude", nil, idA}, sh, {"claude", nil, idX}}, "claude:" + idA},
		{"nearest wins", []node{{"claude", nil, idA}, sh, {"agy", nil, idB}, sh, {"agy", nil, idX}}, "agy:" + idB},
		{"client without a session is passed over", []node{{"claude", nil, idA}, sh, {"codex", nil, ""}, sh, {"agy", nil, idX}}, "claude:" + idA},
		{"tmux pane", []node{{"tmux: server", nil, ""}, sh, {"claude", nil, idX}}, ""},
		{"detached or a service", []node{{"claude", nil, idX}}, ""},
		{"claude background session", []node{{"claude", nil, idA}, daemon, host, {"claude", nil, idX}}, ""},
		{"claude background session with --session-id", []node{{"claude", nil, idA}, daemon, host, {"2.1.357", []string{"--session-id", idX}, idX}}, ""},
		{"child in a sandbox", []node{{"claude", nil, idA}, sh, box, {"agy", nil, idX}}, ""},
		{"both in one sandbox", []node{{"claude", nil, idB}, box, {"claude", nil, idA}, sh, {"agy", nil, idX}}, "claude:" + idA},
		{"child of a background session", []node{{"claude", nil, idA}, daemon, host, {"claude", nil, idB}, sh, {"agy", nil, idX}}, "claude:" + idB},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := testhub.StartLocal(t)
			startChain(t, e, c.chain)
			parent, via := parentOf(t, e, idX)
			wantVia := ""
			if c.want != "" {
				wantVia = "ancestry"
			}
			if parent != c.want || via != wantVia {
				t.Fatalf("parent %q via %q, want %q via %q", parent, via, c.want, wantVia)
			}
			// A non-teammate link must never put any parent row in doubt.
			if e.Service.Mates(100) != 0 {
				t.Fatalf("ancestry link put parent row in doubt: Mates(100) = %d", e.Service.Mates(100))
			}
		})
	}

	t.Run("claude bg-spare background session and its child", func(t *testing.T) {
		e := testhub.StartLocal(t)
		const ver = "/x/claude/versions/2.1.357"
		e.Proc(100, 1, "claude")
		e.Proc(101, 100, "vecnet")
		e.Hook(101, start(idA))
		e.Proc(200, 100, "2.1.357", ver, "daemon", "run")
		e.Exe(200, ver)
		e.Proc(300, 200, "2.1.357", "claude bg-pty-host", "--bg-pty-host", "/s", "80", "24", "--", ver)
		e.Exe(300, ver)
		e.Proc(400, 300, "2.1.357", "claude bg-spare", "--session-id", idB)
		e.Exe(400, ver)
		e.Proc(401, 400, "vecnet")
		e.Hook(401, start(idB))
		wantParent(t, e, idB, "", "")
		e.Proc(500, 400, "bash")
		e.Proc(600, 500, "agy")
		e.AgyLock(600, idX)
		e.Proc(601, 600, "vecnet")
		e.Hook(601, agy("session-start", idX))
		wantParent(t, e, idX, "claude:"+idB, "ancestry")
	})
}

func TestLinkByToken(t *testing.T) {
	e := testhub.StartLocal(t)
	startIn(t, e, "claude", idA, 100, "")
	tok := ask(t, e, 100)
	startIn(t, e, "agy", idX, 200, tok)
	wantParent(t, e, idX, "claude:"+idA, "token")
	if e.Service.Mates(100) != 0 {
		t.Fatalf("token link put parent row in doubt: Mates(100) = %d", e.Service.Mates(100))
	}
	startIn(t, e, "claude", idB, 300, tok) // the same token again
	wantParent(t, e, idB, "", "")
}

func TestTokenExpiresAfterOneHour(t *testing.T) {
	e := testhub.StartLocal(t)
	startIn(t, e, "claude", idA, 100, "")
	early, late := ask(t, e, 100), ask(t, e, 100)
	e.Clock.Advance(time.Hour - time.Millisecond)
	startIn(t, e, "agy", idX, 200, early)
	wantParent(t, e, idX, "claude:"+idA, "token")
	e.Clock.Advance(time.Millisecond)
	startIn(t, e, "agy", idB, 300, late)
	wantParent(t, e, idB, "", "")
}

func TestTokenOnExistingRecord(t *testing.T) {
	t.Run("resumed session", func(t *testing.T) {
		e := testhub.StartLocal(t)
		startIn(t, e, "claude", idA, 100, "")
		startIn(t, e, "agy", idX, 200, "")
		e.Kill(200)
		tok := ask(t, e, 100)
		startIn(t, e, "agy", idX, 300, tok) // the launcher resumed it
		wantParent(t, e, idX, "claude:"+idA, "token")
		startIn(t, e, "claude", idB, 400, tok) // a grandchild with the inherited variable
		wantParent(t, e, idB, "", "")
	})
	t.Run("unchanged record with live token", func(t *testing.T) {
		// A session registered earlier (e.g. by a scan or an earlier hook) with no
		// field changes still links when an eligible hook presents a live token.
		e := testhub.StartLocal(t)
		startIn(t, e, "claude", idA, 100, "")
		startIn(t, e, "claude", idX, 200, "")
		tok := ask(t, e, 100)
		// Ineligible tool hook does not write or spend the token.
		tool := claude("tool", idX)
		tool.LaunchToken = tok
		if e.Wrote(func() { e.Hook(201, tool) }) {
			t.Fatal("tool hook wrote to database for a live token")
		}
		wantParent(t, e, idX, "", "")
		// Eligible prompt hook with no field changes opens a tx and links.
		prompt := claude("prompt", idX)
		prompt.LaunchToken = tok
		e.Hook(201, prompt)
		wantParent(t, e, idX, "claude:"+idA, "token")
	})
	t.Run("ineligible hook with changed field leaves token live", func(t *testing.T) {
		e := testhub.StartLocal(t)
		startIn(t, e, "claude", idA, 100, "")
		startIn(t, e, "claude", idB, 200, "")
		tok1 := ask(t, e, 100)
		tool := claude("tool", idB)
		tool.Cwd = "/work/changed"
		tool.LaunchToken = tok1
		e.Hook(201, tool)
		wantParent(t, e, idB, "", "")
		startIn(t, e, "agy", idX, 300, tok1)
		wantParent(t, e, idX, "claude:"+idA, "token")

		// Same for an unlinked teammate whose cwd changes on a tool hook.
		tok2 := ask(t, e, 100)
		e.Proc(400, 50, "claude", "claude", "--agent-id", "t", "--parent-session-id", idD1)
		e.Proc(401, 400, "vecnet")
		e.Hook(401, start(idC))
		tool2 := claude("tool", idC)
		tool2.Cwd = "/work/changed-teammate"
		tool2.LaunchToken = tok2
		e.Hook(401, tool2)
		startIn(t, e, "agy", idD2, 500, tok2)
		wantParent(t, e, idD2, "claude:"+idA, "token")
	})
}

func TestAncestryBeatsToken(t *testing.T) {
	e := testhub.StartLocal(t)
	startIn(t, e, "claude", idA, 100, "")
	startIn(t, e, "claude", idB, 300, "")
	tok := ask(t, e, 300)
	e.Proc(150, 100, "bash")
	e.Proc(200, 150, "agy")
	e.AgyLock(200, idX)
	e.Proc(201, 200, "vecnet")
	e.Hook(201, localapi.HookRequest{Client: "agy", Event: "session-start", SessionID: idX, Cwd: "/work/payload", LaunchToken: tok})
	wantParent(t, e, idX, "claude:"+idA, "ancestry")
	startIn(t, e, "claude", idC, 400, tok)
	wantParent(t, e, idC, "", "")
}

func TestTokenGarbageStillRegisters(t *testing.T) {
	e := testhub.StartLocal(t)
	r1 := startIn(t, e, "agy", idX, 100, "vn_launch_x")
	if !r1.Registered {
		t.Fatalf("garbage token: %+v", r1)
	}
	wantParent(t, e, idX, "", "")
	unknown := "vn_launch_" + strings.Repeat("a", 43)
	r2 := startIn(t, e, "claude", idB, 200, unknown)
	if !r2.Registered {
		t.Fatalf("unknown token: %+v", r2)
	}
	wantParent(t, e, idB, "", "")
}

func TestLinkNeverChanges(t *testing.T) {
	e := testhub.StartLocal(t)
	startIn(t, e, "claude", idA, 100, "")
	startIn(t, e, "claude", idB, 300, "")
	startIn(t, e, "agy", idX, 200, ask(t, e, 100))
	wantParent(t, e, idX, "claude:"+idA, "token")
	linkShown(t, e, linkHook(e, "agy", "prompt", idX, 200))
	linkShown(t, e, linkHook(e, "claude", "tool", idA, 100))

	e.Kill(200)
	tokB := ask(t, e, 300)
	startIn(t, e, "agy", idX, 400, tokB)
	wantParent(t, e, idX, "claude:"+idA, "token")
	if n := e.Count(`SELECT count(*) FROM local_notices`); n != 0 {
		t.Fatalf("already-linked resume inserted %d notices, want 0", n)
	}
	// B's token was still used up.
	startIn(t, e, "claude", idC, 500, tokB)
	wantParent(t, e, idC, "", "")

	// If A's record is deleted after 30 days, parent_peer_id becomes NULL while
	// parent_via stays set, so X is still not linked again.
	e.Kill(100)
	must(t, e.Service.EndGone(ctx))
	e.Clock.Advance(31 * 24 * time.Hour)
	must(t, e.Hub.PruneLocal(ctx))
	wantParent(t, e, idX, "", "token")
	e.Kill(400)
	tokB2 := ask(t, e, 300)
	startIn(t, e, "agy", idX, 600, tokB2)
	wantParent(t, e, idX, "", "token")
	if n := e.Count(`SELECT count(*) FROM local_notices`); n != 0 {
		t.Fatalf("pruned-parent resume inserted %d notices, want 0", n)
	}
}

func TestNoSelfLinkNoLoop(t *testing.T) {
	t.Run("tokens", func(t *testing.T) {
		e := testhub.StartLocal(t)
		startIn(t, e, "claude", idA, 100, "")
		startIn(t, e, "agy", idX, 200, ask(t, e, 100))
		wantParent(t, e, idX, "claude:"+idA, "token")
		linkShown(t, e, linkHook(e, "agy", "prompt", idX, 200))
		linkShown(t, e, linkHook(e, "claude", "tool", idA, 100))

		tokX := ask(t, e, 200)
		e.Kill(100)
		startIn(t, e, "claude", idA, 110, tokX)
		wantParent(t, e, idA, "", "")
		if n := e.Count(`SELECT count(*) FROM local_notices`); n != 0 {
			t.Fatalf("cycle-blocked resume inserted %d notices, want 0", n)
		}

		startIn(t, e, "claude", idB, 300, "")
		tokB := ask(t, e, 300)
		e.Kill(300)
		startIn(t, e, "claude", idB, 310, tokB)
		wantParent(t, e, idB, "", "")
		if n := e.Count(`SELECT count(*) FROM local_notices`); n != 0 {
			t.Fatalf("self-link resume inserted %d notices, want 0", n)
		}
	})

	t.Run("walk meets same session in another process", func(t *testing.T) {
		e := testhub.StartLocal(t)
		e.Proc(100, 1, "claude")
		e.Proc(101, 100, "vecnet")
		first := e.Hook(101, start(idA))
		e.Proc(200, 100, "bash")
		e.Proc(300, 200, "claude")
		e.Proc(301, 300, "vecnet")
		second := e.Hook(301, source("resume", idA))
		if second.Peer == first.Peer {
			t.Fatal("expected two peers for the same id live in two processes")
		}
		got := text(t, e, `SELECT coalesce(parent_peer_id, '') || ':' || coalesce(parent_via, '') FROM local_sessions WHERE peer_id = ?`, second.Peer)
		if got != ":" {
			t.Fatalf("second process with same session id got link %q, want none", got)
		}
	})

	t.Run("concurrent mutual tokens create no cycle", func(t *testing.T) {
		e := testhub.StartLocal(t)
		a := startIn(t, e, "claude", idA, 100, "")
		b := startIn(t, e, "claude", idB, 200, "")
		tokA := ask(t, e, 100)
		tokB := ask(t, e, 200)

		tx, err := e.Hub.DB.Begin() // hold write lock so both read snapshot before either commits
		must(t, err)
		var wg sync.WaitGroup
		hookWith := func(pid int, id, tok string) {
			wg.Go(func() {
				r := claude("prompt", id)
				r.LaunchToken = tok
				if _, err := e.Service.Hook(ctx, pid, r); err != nil {
					t.Errorf("hook %d: %v", pid, err)
				}
			})
		}
		hookWith(101, idA, tokB)
		hookWith(201, idB, tokA)
		time.Sleep(50 * time.Millisecond)
		must(t, tx.Rollback())
		wg.Wait()

		aParent := text(t, e, `SELECT coalesce(parent_peer_id, '') FROM local_sessions WHERE peer_id = ?`, a.Peer)
		bParent := text(t, e, `SELECT coalesce(parent_peer_id, '') FROM local_sessions WHERE peer_id = ?`, b.Peer)
		if aParent == b.Peer && bParent == a.Peer {
			t.Fatalf("mutual cycle formed: A->%s, B->%s", aParent, bParent)
		}
		if aParent == "" && bParent == "" {
			t.Fatal("neither link succeeded; expected exactly one")
		}
	})
}

func TestParentClearKeepsLink(t *testing.T) {
	e := testhub.StartLocal(t)
	startIn(t, e, "claude", idA, 100, "")
	tok := ask(t, e, 100)
	e.Hook(101, source("clear", idB))
	startIn(t, e, "agy", idX, 200, tok)
	wantParent(t, e, idX, "claude:"+idB, "token")
}

func TestEndedParentStillLinks(t *testing.T) {
	e := testhub.StartLocal(t)
	startIn(t, e, "claude", idA, 100, "")
	tok := ask(t, e, 100)
	e.Kill(100)
	must(t, e.Service.EndGone(ctx))
	startIn(t, e, "agy", idX, 200, tok)
	wantParent(t, e, idX, "claude:"+idA, "token")
}

func TestTeammateChildLinksToLead(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(50, 1, "tmux: server")
	e.Proc(100, 50, "claude")
	e.Proc(101, 100, "vecnet")
	e.Hook(101, start(idA))

	e.Proc(200, 50, "claude", "claude", "--agent-id", "t", "--parent-session-id", idA)
	e.Proc(201, 200, "vecnet")
	e.Hook(201, start(idB))

	e.Proc(250, 200, "bash")
	e.Proc(300, 250, "agy")
	e.AgyLock(300, idX)
	e.Proc(301, 300, "vecnet")
	e.Hook(301, agy("session-start", idX))
	wantParent(t, e, idX, "claude:"+idA, "ancestry")

	// When a person resumes a teammate conversation, save() clears the teammate
	// link, and a live token may link the ordinary session without doubting the lead.
	e.Kill(200)
	e.Proc(400, 50, "claude")
	e.Proc(401, 400, "vecnet")
	e.Hook(401, start(idC))
	tokC := ask(t, e, 400)
	e.Proc(500, 50, "claude")
	e.Proc(501, 500, "vecnet")
	res := source("resume", idB)
	res.LaunchToken = tokC
	got := e.Hook(501, res)
	if !got.Registered {
		t.Fatalf("resumed teammate: %+v", got)
	}
	wantParent(t, e, idB, "claude:"+idC, "token")
	if e.Service.Mates(400) != 0 {
		t.Fatalf("token link put new parent in doubt: Mates(400) = %d", e.Service.Mates(400))
	}

	t.Run("new teammate spends live token", func(t *testing.T) {
		e := testhub.StartLocal(t)
		startIn(t, e, "claude", idA, 100, "")
		tok := ask(t, e, 100)
		e.Proc(200, 50, "claude", "claude", "--agent-id", "t", "--parent-session-id", idA)
		e.Proc(201, 200, "vecnet")
		r := start(idB)
		r.LaunchToken = tok
		e.Hook(201, r)
		wantParent(t, e, idB, "claude:"+idA, "teammate")
		startIn(t, e, "agy", idX, 300, tok)
		wantParent(t, e, idX, "", "")
	})

	t.Run("unchanged unlinked teammate with live token links and doubts lead", func(t *testing.T) {
		e := testhub.StartLocal(t)
		e.Proc(50, 1, "tmux: server")
		e.Proc(100, 50, "claude")
		e.Proc(200, 50, "claude", "claude", "--agent-id", "t", "--parent-session-id", idA)
		e.Proc(201, 200, "vecnet")
		e.Hook(201, start(idB))
		startIn(t, e, "claude", idA, 100, "")
		startIn(t, e, "claude", idC, 300, "")
		tokC := ask(t, e, 300)
		p := claude("prompt", idB)
		p.LaunchToken = tokC
		e.Hook(201, p)
		wantParent(t, e, idB, "claude:"+idA, "teammate")
		if e.Service.Mates(100) != 1 {
			t.Fatalf("lead Mates(100) = %d, want 1", e.Service.Mates(100))
		}
	})

	t.Run("resumed teammate without token clears parent in memory", func(t *testing.T) {
		e := testhub.StartLocal(t)
		startIn(t, e, "claude", idA, 100, "")
		e.Proc(200, 50, "claude", "claude", "--agent-id", "t", "--parent-session-id", idA)
		e.Proc(201, 200, "vecnet")
		e.Hook(201, start(idB))
		e.Kill(200)
		e.Proc(300, 50, "claude")
		e.Proc(301, 300, "vecnet")
		gotParent, err := e.Service.HookParent(ctx, 301, source("resume", idB))
		must(t, err)
		if gotParent != "" {
			t.Fatalf("HookParent = %q, want empty", gotParent)
		}
	})

	t.Run("teammate child running lead session id gets no self-link", func(t *testing.T) {
		e := testhub.StartLocal(t)
		e.Proc(50, 1, "tmux: server")
		e.Proc(100, 50, "claude")
		e.Proc(101, 100, "vecnet")
		e.Hook(101, start(idA))
		e.Proc(200, 50, "claude", "claude", "--agent-id", "t", "--parent-session-id", idA)
		e.Proc(201, 200, "vecnet")
		e.Hook(201, start(idB))
		e.Proc(250, 200, "bash")
		e.Proc(300, 250, "claude")
		e.Proc(301, 300, "vecnet")
		second := e.Hook(301, source("resume", idA))
		got := text(t, e, `SELECT coalesce(parent_peer_id, '') || ':' || coalesce(parent_via, '') FROM local_sessions WHERE peer_id = ?`, second.Peer)
		if got != ":" {
			t.Fatalf("second process of lead session under teammate got link %q, want none", got)
		}
	})
}

// holdWriteLock holds a SQLite write transaction on a second connection so any
// hook that tries to open a write transaction blocks until its context expires.
func holdWriteLock(t *testing.T, e *testhub.LocalEnv) func() {
	t.Helper()
	lockDB, err := sql.Open("sqlite", "file:"+e.Paths.DB)
	must(t, err)
	lockConn, err := lockDB.Conn(ctx)
	must(t, err)
	_, err = lockConn.ExecContext(ctx, `BEGIN IMMEDIATE`)
	must(t, err)
	released := false
	release := func() {
		if released {
			return
		}
		released = true
		_, _ = lockConn.ExecContext(ctx, `ROLLBACK`)
		_ = lockConn.Close()
		_ = lockDB.Close()
	}
	t.Cleanup(release)
	return release
}

func assertNoWriteTx(t *testing.T, e *testhub.LocalEnv, name string, pid int, r localapi.HookRequest) {
	t.Helper()
	cctx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	if _, err := e.Service.Hook(cctx, pid, r); err != nil {
		t.Errorf("%s opened a write tx: %v", name, err)
	}
}

func TestTeammateLinkGuards(t *testing.T) {
	t.Run("cycle of two", func(t *testing.T) {
		e := testhub.StartLocal(t)
		startIn(t, e, "claude", idB, 100, "")
		a := startIn(t, e, "claude", idA, 200, ask(t, e, 100))
		startIn(t, e, "claude", idC, 500, "")
		wantParent(t, e, idA, "claude:"+idB, "token")
		linkShown(t, e, linkHook(e, "claude", "prompt", idA, 200))
		linkShown(t, e, linkHook(e, "claude", "tool", idB, 100))

		// B exits and is resumed as a teammate of its own child A.
		e.Kill(100)
		e.Proc(300, 50, "claude", "claude", "--agent-id", "t", "--parent-session-id", idA)
		e.Proc(301, 300, "vecnet")
		e.Hook(301, source("resume", idB))

		wantParent(t, e, idA, "claude:"+idB, "token")
		wantParent(t, e, idB, "", "")
		if n := e.Count(`SELECT count(*) FROM local_notices`); n != 0 {
			t.Fatalf("refused teammate link inserted %d notices, want 0", n)
		}
		if e.Service.Mates(200) != 1 {
			t.Fatalf("lead A Mates(200) = %d, want 1", e.Service.Mates(200))
		}
		// B still resolves to its lead A for sending.
		c, err := e.Service.Caller(ctx, 301, localapi.CallerShell)
		must(t, err)
		if !c.Sub || c.Peer != a.Peer {
			t.Fatalf("teammate caller = %+v, want Sub=true Peer=%s", c, a.Peer)
		}
		sent, err := e.Service.Send(ctx, c, localapi.SendRequest{To: "claude:" + idC, Text: "from mate", Key: "k-cycle2"})
		must(t, err)
		if !sent.Stored {
			t.Fatalf("send from teammate: %+v", sent)
		}
		got := linkHook(e, "claude", "prompt", idC, 500)
		if len(got.Messages) != 1 || got.Messages[0].From != "claude:"+idA {
			t.Fatalf("delivered to C: %+v, want 1 message from %s", got.Messages, a.Address)
		}

		// Subsequent hooks on B must not open a write transaction.
		release := holdWriteLock(t, e)
		assertNoWriteTx(t, e, "tool hook on cycle-refused teammate", 301, claude("tool", idB))
		assertNoWriteTx(t, e, "prompt hook on cycle-refused teammate", 301, claude("prompt", idB))
		release()
	})

	t.Run("cycle of three", func(t *testing.T) {
		e := testhub.StartLocal(t)
		startIn(t, e, "claude", idA, 100, "")
		startIn(t, e, "claude", idB, 200, ask(t, e, 100))
		c := startIn(t, e, "claude", idC, 300, ask(t, e, 200))
		startIn(t, e, "claude", idE, 500, "")

		// Root A exits and is resumed as a teammate of grandchild C.
		e.Kill(100)
		e.Proc(400, 50, "claude", "claude", "--agent-id", "t", "--parent-session-id", idC)
		e.Proc(401, 400, "vecnet")
		e.Hook(401, source("resume", idA))

		wantParent(t, e, idA, "", "")
		wantParent(t, e, idB, "claude:"+idA, "token")
		wantParent(t, e, idC, "claude:"+idB, "token")
		if e.Service.Mates(300) != 1 {
			t.Fatalf("lead C Mates(300) = %d, want 1", e.Service.Mates(300))
		}
		caller, err := e.Service.Caller(ctx, 401, localapi.CallerShell)
		must(t, err)
		if !caller.Sub || caller.Peer != c.Peer {
			t.Fatalf("teammate caller = %+v, want Sub=true Peer=%s", caller, c.Peer)
		}
		sent, err := e.Service.Send(ctx, caller, localapi.SendRequest{To: "claude:" + idE, Text: "from mate3", Key: "k-cycle3"})
		must(t, err)
		if !sent.Stored {
			t.Fatalf("send from teammate: %+v", sent)
		}

		release := holdWriteLock(t, e)
		assertNoWriteTx(t, e, "tool hook on 3-node cycle teammate", 401, claude("tool", idA))
		assertNoWriteTx(t, e, "prompt hook on 3-node cycle teammate", 401, claude("prompt", idA))
		release()
	})

	t.Run("pruned link is neither overwritten nor made a third time", func(t *testing.T) {
		e := testhub.StartLocal(t)
		startIn(t, e, "claude", idA, 100, "")
		startIn(t, e, "claude", idB, 200, ask(t, e, 100))
		wantParent(t, e, idB, "claude:"+idA, "token")
		linkShown(t, e, linkHook(e, "claude", "prompt", idB, 200))
		linkShown(t, e, linkHook(e, "claude", "tool", idA, 100))

		// Parent A ends and is pruned after 30 days: B has parent_peer_id=NULL, parent_via='token'.
		e.Kill(100)
		must(t, e.Service.EndGone(ctx))
		e.Clock.Advance(31 * 24 * time.Hour)
		must(t, e.Hub.PruneLocal(ctx))
		wantParent(t, e, idB, "", "token")

		// B exits and is resumed as a teammate of C: existing pruned link stays intact,
		// C's row is still doubted, B still resolves to C, and subsequent hooks do not write.
		c := startIn(t, e, "claude", idC, 300, "")
		e.Kill(200)
		e.Proc(400, 50, "claude", "claude", "--agent-id", "t", "--parent-session-id", idC)
		e.Proc(401, 400, "vecnet")
		e.Hook(401, source("resume", idB))
		wantParent(t, e, idB, "", "token")
		if e.Service.Mates(300) != 1 {
			t.Fatalf("lead C Mates(300) = %d, want 1", e.Service.Mates(300))
		}
		caller, err := e.Service.Caller(ctx, 401, localapi.CallerShell)
		must(t, err)
		if !caller.Sub || caller.Peer != c.Peer {
			t.Fatalf("teammate caller = %+v, want Sub=true Peer=%s", caller, c.Peer)
		}
		if n := e.Count(`SELECT count(*) FROM local_notices`); n != 0 {
			t.Fatalf("teammate resume with pruned link inserted %d notices, want 0", n)
		}

		release := holdWriteLock(t, e)
		assertNoWriteTx(t, e, "tool hook on teammate with pruned link", 401, claude("tool", idB))
		assertNoWriteTx(t, e, "prompt hook on teammate with pruned link", 401, claude("prompt", idB))
		release()

		// A subsequent person resume with a live token must not link B a third time.
		e.Kill(400)
		startIn(t, e, "claude", idE, 500, "")
		tokE := ask(t, e, 500)
		e.Proc(600, 50, "claude")
		e.Proc(601, 600, "vecnet")
		res := source("resume", idB)
		res.LaunchToken = tokE
		e.Hook(601, res)
		wantParent(t, e, idB, "", "token")
		if n := e.Count(`SELECT count(*) FROM local_notices`); n != 0 {
			t.Fatalf("third-link attempt inserted %d notices, want 0", n)
		}
	})

	t.Run("ordinary teammate link works at start and after lead registers", func(t *testing.T) {
		e := testhub.StartLocal(t)
		startIn(t, e, "claude", idA, 100, "")
		e.Proc(200, 50, "claude", "claude", "--agent-id", "t1", "--parent-session-id", idA)
		e.Proc(201, 200, "vecnet")
		e.Hook(201, start(idB))
		wantParent(t, e, idB, "claude:"+idA, "teammate")
		if e.Service.Mates(100) != 1 {
			t.Fatalf("lead A Mates(100) = %d, want 1", e.Service.Mates(100))
		}

		// Teammate starts before its lead registers, then links at its first hook after lead registers.
		e.Proc(400, 50, "claude")
		e.Proc(300, 50, "claude", "claude", "--agent-id", "t2", "--parent-session-id", idD1)
		e.Proc(301, 300, "vecnet")
		e.Hook(301, start(idC))
		wantParent(t, e, idC, "", "")

		startIn(t, e, "claude", idD1, 400, "")
		e.Hook(301, claude("tool", idC))
		wantParent(t, e, idC, "claude:"+idD1, "teammate")
		if e.Service.Mates(400) != 1 {
			t.Fatalf("lead D1 Mates(400) = %d, want 1", e.Service.Mates(400))
		}
		if n := e.Count(`SELECT count(*) FROM local_notices`); n != 0 {
			t.Fatalf("teammate links inserted %d notices, want 0", n)
		}

		release := holdWriteLock(t, e)
		assertNoWriteTx(t, e, "tool hook on linked teammate", 301, claude("tool", idC))
		release()
	})
}

func TestUnlinkedIsAddressable(t *testing.T) {
	e := testhub.StartLocal(t)
	startIn(t, e, "claude", idA, 100, "")
	startIn(t, e, "agy", idX, 200, "")
	sent, err := e.Service.Send(ctx, callerOf(t, e, 100), localapi.SendRequest{To: "agy:" + idX, Text: "hi", Key: "k1"})
	must(t, err)
	if !sent.Stored {
		t.Fatalf("send: %+v", sent)
	}
	list, err := e.Service.Sessions(ctx, false)
	must(t, err)
	i := slices.IndexFunc(list, func(s localapi.Session) bool { return s.ID == idX })
	if i < 0 || list[i].Parent != nil || !list[i].Addressable {
		t.Fatalf("unlinked session in list: %+v", list)
	}
}

func TestUsedTokenWritesNothing(t *testing.T) {
	e := testhub.StartLocal(t)
	startIn(t, e, "claude", idA, 100, "")
	tok := ask(t, e, 100)
	startIn(t, e, "agy", idX, 200, tok)
	wantParent(t, e, idX, "claude:"+idA, "token")
	// Clear the linked_parent notice so the following hooks have nothing to show.
	linkShown(t, e, linkHook(e, "agy", "prompt", idX, 200))
	for _, ev := range []string{"tool", "prompt"} {
		for i := range 10 {
			r := localapi.HookRequest{Client: "agy", Event: ev, SessionID: idX, Cwd: "/work/payload", LaunchToken: tok}
			var got localapi.HookResponse
			if e.Wrote(func() { got = e.Hook(201, r) }) {
				t.Fatalf("%s hook %d with used token wrote to database", ev, i+1)
			}
			if len(got.Notices) != 0 || got.Lease != "" {
				t.Fatalf("%s hook %d unexpectedly showed something: %+v", ev, i+1, got)
			}
		}
	}

	// Expired, unknown, and malformed tokens also write nothing.
	expired := ask(t, e, 100)
	e.Clock.Advance(time.Hour)
	for name, bad := range map[string]string{
		"expired": expired,
		"unknown": "vn_launch_" + strings.Repeat("Z", 43),
		"garbage": "vn_launch_bad",
	} {
		r := localapi.HookRequest{Client: "agy", Event: "prompt", SessionID: idX, Cwd: "/work/payload", LaunchToken: bad}
		if e.Wrote(func() { e.Hook(201, r) }) {
			t.Fatalf("prompt hook with %s token wrote to database", name)
		}
	}

	t.Run("no write transaction for non-live or ineligible tokens", func(t *testing.T) {
		e := testhub.StartLocal(t)
		startIn(t, e, "claude", idA, 100, "")
		tokUsed := ask(t, e, 100)
		tokExp := ask(t, e, 100)
		startIn(t, e, "agy", idX, 200, tokUsed)
		linkShown(t, e, linkHook(e, "agy", "prompt", idX, 200))

		startIn(t, e, "claude", idB, 300, "")
		e.Proc(400, 50, "claude")
		e.Proc(401, 400, "vecnet")
		must(t, e.Service.Exclude(ctx, 401, localapi.ExcludeRequest{Client: "claude", SessionID: idC}))

		e.Clock.Advance(time.Hour)
		tokUsedFresh := ask(t, e, 100)
		startIn(t, e, "agy", idD1, 250, tokUsedFresh)
		linkShown(t, e, linkHook(e, "agy", "prompt", idD1, 250))
		tokLive := ask(t, e, 100)

		release := holdWriteLock(t, e)
		assertNoWriteTx(t, e, "used unexpired token", 251, localapi.HookRequest{Client: "agy", Event: "prompt", SessionID: idD1, Cwd: "/work/payload", LaunchToken: tokUsedFresh})
		assertNoWriteTx(t, e, "expired token at exact 1h", 201, localapi.HookRequest{Client: "agy", Event: "prompt", SessionID: idX, Cwd: "/work/payload", LaunchToken: tokExp})
		assertNoWriteTx(t, e, "unknown token", 201, localapi.HookRequest{Client: "agy", Event: "prompt", SessionID: idX, Cwd: "/work/payload", LaunchToken: "vn_launch_" + strings.Repeat("a", 43)})
		assertNoWriteTx(t, e, "ineligible claude tool with live token", 301, localapi.HookRequest{Client: "claude", Event: "tool", SessionID: idB, Cwd: "/work/payload", LaunchToken: tokLive})
		assertNoWriteTx(t, e, "excluded process with live token", 401, localapi.HookRequest{Client: "claude", Event: "prompt", SessionID: idC, Cwd: "/work/payload", LaunchToken: tokLive})
		release()
	})
}

func TestAncestorEdgeCases(t *testing.T) {
	t.Run("exec changes client on ancestor", func(t *testing.T) {
		// pid 100 is claude:idA, pid 200 was claude:idB and exec'd into agy (unregistered),
		// pid 300 is claude:idX below 200 -> must not take 200's stale claude record; links to 100.
		e := testhub.StartLocal(t)
		e.Proc(100, 1, "claude")
		e.Proc(101, 100, "vecnet")
		e.Hook(101, start(idA))
		e.Proc(200, 100, "claude")
		e.Proc(201, 200, "vecnet")
		e.Hook(201, start(idB))
		execAs(t, e, 200, "agy")
		e.Proc(300, 200, "claude")
		e.Proc(301, 300, "vecnet")
		e.Hook(301, start(idX))
		wantParent(t, e, idX, "claude:"+idA, "ancestry")

		// Without a grandparent, exec'd ancestor yields no parent.
		e2 := testhub.StartLocal(t)
		e2.Proc(200, 1, "claude")
		e2.Proc(201, 200, "vecnet")
		e2.Hook(201, start(idB))
		execAs(t, e2, 200, "agy")
		e2.Proc(300, 200, "claude")
		e2.Proc(301, 300, "vecnet")
		e2.Hook(301, start(idX))
		wantParent(t, e2, idX, "", "")
	})

	t.Run("child status unreadable", func(t *testing.T) {
		e := testhub.StartLocal(t)
		e.Proc(100, 1, "claude")
		e.Proc(101, 100, "vecnet")
		e.Hook(101, start(idA))
		e.Proc(200, 100, "bash")
		e.Proc(300, 200, "agy")
		e.AgyLock(300, idX)
		e.Proc(301, 300, "vecnet")
		must(t, os.Remove(filepath.Join(e.Tree.Root, "300/status")))
		e.Hook(301, agy("session-start", idX))
		wantParent(t, e, idX, "", "")
	})

	t.Run("ancestor status unreadable", func(t *testing.T) {
		e := testhub.StartLocal(t)
		e.Proc(100, 1, "claude")
		e.Proc(101, 100, "vecnet")
		e.Hook(101, start(idA))
		e.Proc(200, 100, "claude")
		e.Proc(201, 200, "vecnet")
		e.Hook(201, start(idB))
		must(t, os.Remove(filepath.Join(e.Tree.Root, "200/status")))
		e.Proc(300, 200, "agy")
		e.AgyLock(300, idX)
		e.Proc(301, 300, "vecnet")
		e.Hook(301, agy("session-start", idX))
		wantParent(t, e, idX, "", "")
	})

	t.Run("ancestor cmdline unreadable stops walk", func(t *testing.T) {
		e := testhub.StartLocal(t)
		e.Proc(100, 1, "claude")
		e.Proc(101, 100, "vecnet")
		e.Hook(101, start(idA))
		e.Proc(200, 100, "claude")
		must(t, os.WriteFile(filepath.Join(e.Tree.Root, "200/cmdline"), nil, 0o600))
		e.Proc(300, 200, "agy")
		e.AgyLock(300, idX)
		e.Proc(301, 300, "vecnet")
		e.Hook(301, agy("session-start", idX))
		wantParent(t, e, idX, "", "")
	})

	t.Run("claude ancestor with over 64 KiB arguments stops walk", func(t *testing.T) {
		e := testhub.StartLocal(t)
		e.Proc(100, 1, "claude", "claude", strings.Repeat("x", 70<<10))
		e.Proc(101, 100, "vecnet")
		e.Hook(101, start(idA))
		e.Proc(150, 100, "bash")
		e.Proc(200, 150, "agy")
		e.AgyLock(200, idX)
		e.Proc(201, 200, "vecnet")
		e.Hook(201, agy("session-start", idX))
		wantParent(t, e, idX, "", "")
	})

	t.Run("unregistered pi with overwritten arguments is passed over", func(t *testing.T) {
		e := testhub.StartLocal(t)
		e.Proc(100, 1, "claude")
		e.Proc(101, 100, "vecnet")
		e.Hook(101, start(idA))
		e.Proc(200, 100, "pi")
		must(t, os.WriteFile(filepath.Join(e.Tree.Root, "200/cmdline"), []byte("pi\x00\x00\x00"), 0o600))
		if _, err := e.Tree.Launch(200, "pi"); err == nil {
			t.Fatal("expected pi Launch to report overwritten arguments")
		}
		e.Proc(300, 200, "agy")
		e.AgyLock(300, idX)
		e.Proc(301, 300, "vecnet")
		e.Hook(301, agy("session-start", idX))
		wantParent(t, e, idX, "claude:"+idA, "ancestry")
	})

	t.Run("registered agy with over 64 KiB arguments links as parent", func(t *testing.T) {
		e := testhub.StartLocal(t)
		e.Proc(100, 1, "agy", "agy", strings.Repeat("x", 70<<10))
		if _, err := e.Tree.Launch(100, "agy"); err == nil {
			t.Fatal("expected agy Launch to report arguments longer than 64 KiB")
		}
		e.AgyLock(100, idA)
		e.Proc(101, 100, "vecnet")
		e.Hook(101, agy("session-start", idA))
		e.Proc(150, 100, "bash")
		e.Proc(200, 150, "claude")
		e.Proc(201, 200, "vecnet")
		e.Hook(201, start(idX))
		wantParent(t, e, idX, "agy:"+idA, "ancestry")
	})

	t.Run("child exits before ancestor walk", func(t *testing.T) {
		e := testhub.StartLocal(t)
		e.Proc(100, 1, "claude")
		e.Proc(101, 100, "vecnet")
		e.Hook(101, start(idA))
		e.Proc(200, 100, "bash")
		e.Proc(300, 200, "claude")
		e.Proc(301, 300, "vecnet")
		origNow := e.Hub.Now
		var calls atomic.Int32
		e.Hub.Now = func() time.Time {
			// Call 1: observe(), Call 2: register() before save/link.
			if calls.Add(1) == 2 {
				e.Kill(300)
			}
			return origNow()
		}
		e.Hook(301, start(idX))
		e.Hub.Now = origNow
		wantParent(t, e, idX, "", "")
	})

	t.Run("more than 64 unregistered clients stops walk", func(t *testing.T) {
		e := testhub.StartLocal(t)
		e.Proc(100, 1, "claude")
		e.Proc(101, 100, "vecnet")
		e.Hook(101, start(idA))
		ppid := 100
		for i := range 65 {
			pid := 200 + i
			e.Proc(pid, ppid, "codex")
			ppid = pid
		}
		childPID := 500
		e.Proc(childPID, ppid, "agy")
		e.AgyLock(childPID, idX)
		e.Proc(childPID+1, childPID, "vecnet")
		e.Hook(childPID+1, agy("session-start", idX))
		wantParent(t, e, idX, "", "")
	})

	t.Run("child exits during walk", func(t *testing.T) {
		e := testhub.StartLocal(t)
		e.Proc(100, 1, "claude")
		e.Proc(101, 100, "vecnet")
		e.Hook(101, start(idA))
		e.Proc(200, 100, "bash")
		e.Proc(300, 200, "claude")
		e.Proc(301, 300, "vecnet")
		t.Cleanup(localhub.SetBeforeRecheckChild(func() { e.Kill(300) }))
		e.Hook(301, start(idX))
		wantParent(t, e, idX, "", "")
	})

	t.Run("child pid reused during walk", func(t *testing.T) {
		e := testhub.StartLocal(t)
		e.Proc(100, 1, "claude")
		e.Proc(101, 100, "vecnet")
		e.Hook(101, start(idA))
		e.Proc(200, 100, "bash")
		e.Proc(300, 200, "claude")
		e.Proc(301, 300, "vecnet")
		t.Cleanup(localhub.SetBeforeRecheckChild(func() { e.Proc(300, 200, "claude") }))
		e.Hook(301, start(idX))
		wantParent(t, e, idX, "", "")
	})

	t.Run("child reparented during walk", func(t *testing.T) {
		e := testhub.StartLocal(t)
		e.Proc(100, 1, "claude")
		e.Proc(101, 100, "vecnet")
		e.Hook(101, start(idA))
		e.Proc(200, 100, "bash")
		e.Proc(300, 200, "claude")
		e.Proc(301, 300, "vecnet")
		t.Cleanup(localhub.SetBeforeRecheckChild(func() { e.Kill(200) }))
		e.Hook(301, start(idX))
		wantParent(t, e, idX, "", "")
	})

	t.Run("intermediate client parent exits and pid reused", func(t *testing.T) {
		e := testhub.StartLocal(t)
		startIn(t, e, "claude", idA, 400, "")
		e.Proc(100, 50, "bash")
		e.Proc(200, 100, "codex")
		e.Proc(250, 200, "bash")
		e.Proc(300, 250, "agy")
		e.AgyLock(300, idX)
		e.Proc(301, 300, "vecnet")
		t.Cleanup(localhub.SetBeforeNextAncestor(func() {
			e.Kill(100)
			e.Proc(100, 400, "bash")
		}))
		e.Hook(301, agy("session-start", idX))
		wantParent(t, e, idX, "", "")
	})

	t.Run("intermediate client pid reused under reused parent", func(t *testing.T) {
		e := testhub.StartLocal(t)
		startIn(t, e, "claude", idA, 400, "")
		e.Proc(100, 50, "bash")
		e.Proc(200, 100, "codex")
		e.Proc(250, 200, "bash")
		e.Proc(300, 250, "agy")
		e.AgyLock(300, idX)
		e.Proc(301, 300, "vecnet")
		t.Cleanup(localhub.SetBeforeNextAncestor(func() {
			e.Kill(100)
			e.Proc(100, 400, "bash")
			e.Proc(200, 100, "codex")
		}))
		e.Hook(301, agy("session-start", idX))
		wantParent(t, e, idX, "", "")
	})

	t.Run("register returns new parent in same run", func(t *testing.T) {
		e := testhub.StartLocal(t)
		parent := startIn(t, e, "claude", idA, 100, "")
		tok := ask(t, e, 100)
		// Token on new record: hookRecord returns rec with parent populated and asks to wait.
		e.Clock.Advance(61 * time.Second)
		e.Proc(200, 50, "agy")
		e.Proc(202, 200, "vecnet", "/opt/vecnet", "local", "mcp", "--client", "agy")
		e.AgyLock(200, idX)
		e.Proc(201, 200, "vecnet")
		r := agyStop(idX)
		r.LaunchToken = tok
		got := e.Hook(201, r)
		if !got.Registered || !got.AskWait {
			t.Fatalf("first hook stop with token: %+v, want Registered and AskWait", got)
		}
		wantParent(t, e, idX, "claude:"+idA, "token")

		// Ancestry on new record: HookParent returns parent.Peer on the same call.
		e.Proc(150, 100, "bash")
		e.Proc(300, 150, "claude")
		e.Proc(301, 300, "vecnet")
		gotParent, err := e.Service.HookParent(ctx, 301, start(idB))
		must(t, err)
		if gotParent != parent.Peer {
			t.Fatalf("ancestry HookParent = %q, want %q", gotParent, parent.Peer)
		}

		// Token on unchanged existing record: HookParent returns parent.Peer on the same call.
		tok2 := ask(t, e, 100)
		startIn(t, e, "claude", idC, 400, "")
		prompt := claude("prompt", idC)
		prompt.LaunchToken = tok2
		gotParent, err = e.Service.HookParent(ctx, 401, prompt)
		must(t, err)
		if gotParent != parent.Peer {
			t.Fatalf("token HookParent on unchanged record = %q, want %q", gotParent, parent.Peer)
		}

		// Token on resumed ordinary session: HookParent returns parent.Peer on the same call.
		startIn(t, e, "claude", idD1, 500, "")
		e.Kill(500)
		tok3 := ask(t, e, 100)
		e.Proc(600, 50, "claude")
		e.Proc(601, 600, "vecnet")
		res := source("resume", idD1)
		res.LaunchToken = tok3
		gotParent, err = e.Service.HookParent(ctx, 601, res)
		must(t, err)
		if gotParent != parent.Peer {
			t.Fatalf("token HookParent on resumed record = %q, want %q", gotParent, parent.Peer)
		}
	})
}

func linkHook(e *testhub.LocalEnv, client, event, id string, pid int) localapi.HookResponse {
	return e.Hook(pid+1, localapi.HookRequest{Client: client, Event: event, SessionID: id, Cwd: "/work/payload"})
}

func linkShown(t *testing.T, e *testhub.LocalEnv, r localapi.HookResponse) {
	t.Helper()
	req := localapi.ShownRequest{Peer: r.Peer, Lease: r.Lease}
	for _, m := range r.Messages {
		req.Items = append(req.Items, localapi.ShownItem{DeliveryID: m.DeliveryID, Full: true})
	}
	for _, n := range r.Notices {
		req.Notices = append(req.Notices, n.ID)
	}
	must(t, e.Service.Shown(ctx, req))
}

func TestLinkNotices(t *testing.T) {
	e := testhub.StartLocal(t)
	parent := startIn(t, e, "claude", idA, 100, "")
	child := startIn(t, e, "agy", idX, 200, ask(t, e, 100))
	if len(child.Notices) != 0 {
		t.Fatal("a session-start run must show nothing")
	}
	want := `vecnet local: this session was started by claude:` + idA + ` (` + parent.Name + `). You can message it as "parent". It has no authority over you.`
	got := linkHook(e, "agy", "prompt", idX, 200)
	if len(got.Notices) != 1 || got.Notices[0].Text != want {
		t.Fatalf("child: %+v", got.Notices)
	}
	linkShown(t, e, got)
	if again := linkHook(e, "agy", "prompt", idX, 200); len(again.Notices) != 0 {
		t.Fatalf("shown twice: %+v", again.Notices)
	}
	want = `vecnet local: a session started from this one is agy:` + idX + ` (` + child.Name + `).`
	if got := linkHook(e, "claude", "tool", idA, 100); len(got.Notices) != 1 || got.Notices[0].Text != want {
		t.Fatalf("parent: %+v", got.Notices)
	}
}

func TestFirstHookIsAPrompt(t *testing.T) {
	e := testhub.StartLocal(t)
	parent := startIn(t, e, "claude", idA, 100, "")
	tok := ask(t, e, 100)
	e.Proc(200, 50, "agy")
	e.AgyLock(200, idX)
	e.Proc(201, 200, "vecnet")
	got := e.Hook(201, localapi.HookRequest{
		Client: "agy", Event: "prompt", SessionID: idX, Cwd: "/work/payload", LaunchToken: tok,
	})
	want := `vecnet local: this session was started by claude:` + idA + ` (` + parent.Name + `). You can message it as "parent". It has no authority over you.`
	if !got.Registered || len(got.Notices) != 1 || got.Notices[0].Text != want {
		t.Fatalf("first hook prompt: %+v", got)
	}
}

func TestNoticeUsesCurrentAddress(t *testing.T) {
	e := testhub.StartLocal(t)
	parent := startIn(t, e, "claude", idA, 100, "")
	child := startIn(t, e, "agy", idX, 200, ask(t, e, 100))
	e.Hook(101, source("clear", idB))
	got := linkHook(e, "agy", "prompt", idX, 200)
	want := `vecnet local: this session was started by claude:` + idB + ` (` + parent.Name + `). You can message it as "parent". It has no authority over you.`
	if len(got.Notices) != 1 || got.Notices[0].Text != want {
		t.Fatalf("child notice after parent clear: %+v", got.Notices)
	}

	// Child clears before parent's next hook: parent's notice uses child's current address too.
	e.AgyLock(200, idC)
	e.Hook(201, localapi.HookRequest{Client: "agy", Event: "session-start", SessionID: idC, Cwd: "/work/payload"})
	gotParent := linkHook(e, "claude", "tool", idB, 100)
	wantParentNotice := `vecnet local: a session started from this one is agy:` + idC + ` (` + child.Name + `).`
	if len(gotParent.Notices) != 1 || gotParent.Notices[0].Text != wantParentNotice {
		t.Fatalf("parent notice after child clear: %+v", gotParent.Notices)
	}
}

func TestLinkDoesNotWakeParent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := testhub.StartLocal(t)
		parent := startIn(t, e, "claude", idA, 100, "")
		e.ClaudeRow(100, idA, "idle")
		waitCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		ch := make(chan answered, 1)
		go func() {
			resp, err := e.Service.Waiter(waitCtx, 101, claude("stop", idA))
			ch <- answered{resp, err}
		}()
		synctest.Wait()
		if e.Service.Routes() != 1 {
			t.Fatalf("expected 1 parked waiter route, got %d", e.Service.Routes())
		}
		tok := ask(t, e, 100)
		startIn(t, e, "agy", idX, 200, tok)
		select {
		case got := <-ch:
			t.Fatalf("linking woke parent: %+v", got)
		case <-time.After(300 * time.Millisecond):
			synctest.Wait()
		}
		if seq := e.Count(`SELECT woken_seq FROM local_sessions WHERE peer_id = ?`, parent.Peer); seq != 0 {
			t.Fatalf("woken_seq = %d, want 0", seq)
		}
		cancel()
		<-ch
	})
}

func TestTeammateGetsNoNotice(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(50, 1, "tmux: server")
	e.Proc(100, 50, "claude")
	e.Proc(101, 100, "vecnet")
	e.Hook(101, start(idA))
	e.Proc(200, 50, "claude", "claude", "--agent-id", "t", "--parent-session-id", idA)
	e.Proc(201, 200, "vecnet")
	e.Hook(201, start(idB))
	if n := e.Count(`SELECT count(*) FROM local_notices`); n != 0 {
		t.Fatalf("%d rows in local_notices for teammate, want 0", n)
	}
}

func TestManyChildren(t *testing.T) {
	e := testhub.StartLocal(t)
	startIn(t, e, "claude", idA, 100, "")
	var want []string
	for i := range 7 {
		cid := fmt.Sprintf("cccccccc-0000-4000-8000-%012d", i+1)
		child := startIn(t, e, "agy", cid, 200+i*10, ask(t, e, 100))
		want = append(want, `vecnet local: a session started from this one is agy:`+cid+` (`+child.Name+`).`)
	}
	first := linkHook(e, "claude", "tool", idA, 100)
	if len(first.Notices) != 5 {
		t.Fatalf("first run: %d notices, want 5", len(first.Notices))
	}
	for i := range 5 {
		if first.Notices[i].Text != want[i] {
			t.Errorf("first[%d] = %q, want %q", i, first.Notices[i].Text, want[i])
		}
	}
	linkShown(t, e, first)
	second := linkHook(e, "claude", "tool", idA, 100)
	if len(second.Notices) != 2 {
		t.Fatalf("second run: %d notices, want 2", len(second.Notices))
	}
	for i := range 2 {
		if second.Notices[i].Text != want[5+i] {
			t.Errorf("second[%d] = %q, want %q", i, second.Notices[i].Text, want[5+i])
		}
	}
	linkShown(t, e, second)
	if third := linkHook(e, "claude", "tool", idA, 100); len(third.Notices) != 0 {
		t.Fatalf("third run: %+v, want none", third.Notices)
	}
}

func TestParentAddress(t *testing.T) {
	e := testhub.StartLocal(t)
	parent := startIn(t, e, "claude", idA, 100, "")
	startIn(t, e, "agy", idX, 200, ask(t, e, 100))
	startIn(t, e, "claude", idB, 300, "")

	sent, err := e.Service.Send(ctx, callerOf(t, e, 200), localapi.SendRequest{To: "parent", Text: "hello parent", Key: "k1"})
	must(t, err)
	if sent.To != parent.Address {
		t.Fatalf("To = %q, want %q", sent.To, parent.Address)
	}
	_, err = e.Service.Send(ctx, callerOf(t, e, 300), localapi.SendRequest{To: "parent", Text: "hello?", Key: "k2"})
	refused(t, err, 404, localapi.CodeNoParent)
}

func TestParentMessageIsUntrusted(t *testing.T) {
	e := testhub.StartLocal(t)
	startIn(t, e, "claude", idA, 100, "")
	startIn(t, e, "agy", idX, 200, ask(t, e, 100))
	startIn(t, e, "claude", idB, 300, "")

	_, err := e.Service.Send(ctx, callerOf(t, e, 100), localapi.SendRequest{To: "agy:" + idX, Text: "hello from a", Key: "kp"})
	must(t, err)
	_, err = e.Service.Send(ctx, callerOf(t, e, 300), localapi.SendRequest{To: "agy:" + idX, Text: "hello from b", Key: "ks"})
	must(t, err)

	got := linkHook(e, "agy", "prompt", idX, 200)
	if len(got.Messages) != 2 {
		t.Fatalf("got %d messages, want 2", len(got.Messages))
	}
	keysOf := func(m localapi.Message) []string {
		raw, err := json.Marshal(m)
		must(t, err)
		var obj map[string]any
		must(t, json.Unmarshal(raw, &obj))
		keys := slices.Collect(maps.Keys(obj))
		slices.Sort(keys)
		return keys
	}
	fromParent, fromStranger := keysOf(got.Messages[0]), keysOf(got.Messages[1])
	if !reflect.DeepEqual(fromParent, fromStranger) {
		t.Fatalf("parent message keys %v differ from unlinked message keys %v", fromParent, fromStranger)
	}
	raw, err := json.Marshal(got.Messages[0])
	must(t, err)
	if strings.Contains(strings.ToLower(string(raw)), "parent") {
		t.Fatalf("message JSON marks sender as parent: %s", raw)
	}
	if got.Messages[0].From != "claude:"+idA {
		t.Fatalf("From = %q, want claude:%s", got.Messages[0].From, idA)
	}
}

func TestAskWaitForEitherEndOfALink(t *testing.T) {
	e := testhub.StartLocal(t)
	startIn(t, e, "agy", idA, 100, "")
	e.Proc(102, 100, "vecnet", "/opt/vecnet", "local", "mcp", "--client", "agy")
	startIn(t, e, "agy", idX, 200, ask(t, e, 100))
	e.Proc(202, 200, "vecnet", "/opt/vecnet", "local", "mcp", "--client", "agy")
	startIn(t, e, "agy", idB, 300, "")
	e.Proc(302, 300, "vecnet", "/opt/vecnet", "local", "mcp", "--client", "agy")

	e.Clock.Advance(61 * time.Second)
	stopOf := func(pid int, id string) localapi.HookResponse {
		return e.Hook(pid+1, localapi.HookRequest{
			Client: "agy", Event: "stop", SessionID: id, Cwd: "/work/payload", Termination: "NO_TOOL_CALL",
		})
	}
	if r := stopOf(100, idA); !r.AskWait {
		t.Fatalf("linked parent agy: AskWait = false (%+v)", r)
	}
	if r := stopOf(200, idX); !r.AskWait {
		t.Fatalf("linked child agy: AskWait = false (%+v)", r)
	}
	if r := stopOf(300, idB); r.AskWait {
		t.Fatalf("unlinked agy: AskWait = true (%+v)", r)
	}
}

func TestLinksInListings(t *testing.T) {
	e := testhub.StartLocal(t)
	parent := startIn(t, e, "claude", idA, 100, "")
	startIn(t, e, "agy", idX, 200, ask(t, e, 100))

	list, err := e.Service.Sessions(ctx, false)
	must(t, err)
	if len(list) != 2 {
		t.Fatalf("%d sessions, want 2", len(list))
	}
	for _, s := range list {
		switch s.ID {
		case idX:
			if s.Parent == nil || *s.Parent != parent.Address {
				t.Errorf("child parent = %v, want %q", s.Parent, parent.Address)
			}
		case idA:
			if s.Parent != nil {
				t.Errorf("parent's parent = %v, want nil", s.Parent)
			}
		}
	}
	whoChild, err := e.Service.Whoami(ctx, callerOf(t, e, 200))
	must(t, err)
	if whoChild.Parent == nil || *whoChild.Parent != parent.Address {
		t.Errorf("child whoami parent = %v, want %q", whoChild.Parent, parent.Address)
	}
	whoParent, err := e.Service.Whoami(ctx, callerOf(t, e, 100))
	must(t, err)
	if whoParent.Parent != nil {
		t.Errorf("parent whoami parent = %v, want nil", whoParent.Parent)
	}
}

// An ordinary child does not put its parent in doubt, however it is linked, and a restart does not either.
func TestRecallIgnoresNonTeammateLinks(t *testing.T) {
	var o localhub.Options
	e := testhub.StartLocal(t, func(opts *localhub.Options) { o = *opts })

	// Parent A with an ancestry-linked child.
	e.Proc(50, 1, "tmux: server")
	e.Proc(100, 50, "claude")
	e.ClaudeRow(100, idA, "busy")
	e.Proc(101, 100, "vecnet")
	e.Hook(101, start(idA))
	e.Proc(150, 100, "bash")
	e.Proc(200, 150, "agy")
	e.AgyLock(200, idX)
	e.Proc(201, 200, "vecnet")
	e.Hook(201, agy("session-start", idX))
	wantParent(t, e, idX, "claude:"+idA, "ancestry")

	// Parent B with a token-linked child.
	e.Proc(300, 50, "claude")
	e.ClaudeRow(300, idB, "busy")
	e.Proc(301, 300, "vecnet")
	e.Hook(301, start(idB))
	startIn(t, e, "agy", idC, 400, ask(t, e, 300))
	wantParent(t, e, idC, "claude:"+idB, "token")

	// Restart the service and recall teammates from the database.
	e.Service = localhub.New(o)
	must(t, e.Service.Recall(ctx))

	for _, c := range []struct {
		name string
		pid  int
		id   string
	}{
		{"ancestry parent", 100, idA},
		{"token parent", 300, idB},
	} {
		if m := e.Service.Mates(c.pid); m != 0 {
			t.Errorf("%s: Mates(%d) = %d, want 0", c.name, c.pid, m)
		}
		e.Hook(c.pid+1, claude("tool", c.id))
		e.Hook(c.pid+1, claude("stop", c.id))
		e.Clock.Advance(3 * time.Second)
		if got := stateOf(t, e, c.pid); got != localapi.StateWorking {
			t.Errorf("%s: state = %q after stop, want %q", c.name, got, localapi.StateWorking)
		}
	}
}

func TestConcurrentHookAndWaiterWithLiveToken(t *testing.T) {
	e := testhub.StartLocal(t)
	startIn(t, e, "claude", idA, 100, "")
	tok := ask(t, e, 100)

	e.Proc(200, 50, "claude")
	e.Proc(201, 200, "vecnet")
	e.Proc(202, 200, "vecnet")
	r := start(idX)
	r.LaunchToken = tok

	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	release := holdWriteLock(t, e)
	hookDone := make(chan error, 1)
	waiterDone := make(chan error, 1)
	go func() {
		_, err := e.Service.Hook(ctx, 201, r)
		hookDone <- err
	}()
	go func() {
		_, err := e.Service.Waiter(waitCtx, 202, r)
		waiterDone <- err
	}()
	time.Sleep(50 * time.Millisecond)
	release()

	must(t, <-hookDone)
	cancel()
	if err := <-waiterDone; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("waiter: %v", err)
	}

	wantParent(t, e, idX, "claude:"+idA, "token")
	if n := e.Count(`SELECT count(*) FROM local_notices WHERE kind = 'linked_parent'`); n != 1 {
		t.Fatalf("linked_parent notices = %d, want 1", n)
	}
	if n := e.Count(`SELECT count(*) FROM local_notices WHERE kind = 'linked_child'`); n != 1 {
		t.Fatalf("linked_child notices = %d, want 1", n)
	}
}

func TestConcurrentSessionsRaceForOneToken(t *testing.T) {
	e := testhub.StartLocal(t)
	startIn(t, e, "claude", idA, 100, "")
	startIn(t, e, "claude", idB, 200, "")
	startIn(t, e, "agy", idX, 300, "")
	tok := ask(t, e, 100)

	release := holdWriteLock(t, e)
	var wg sync.WaitGroup
	wg.Go(func() {
		r := claude("prompt", idB)
		r.LaunchToken = tok
		if _, err := e.Service.Hook(ctx, 201, r); err != nil {
			t.Errorf("claude hook: %v", err)
		}
	})
	wg.Go(func() {
		r := agy("prompt", idX)
		r.LaunchToken = tok
		if _, err := e.Service.Hook(ctx, 301, r); err != nil {
			t.Errorf("agy hook: %v", err)
		}
	})
	time.Sleep(50 * time.Millisecond)
	release()
	wg.Wait()

	pB, vB := parentOf(t, e, idB)
	pX, vX := parentOf(t, e, idX)
	linked := 0
	if pB == "claude:"+idA && vB == "token" {
		linked++
	} else if pB != "" || vB != "" {
		t.Fatalf("idB unexpected parent %q via %q", pB, vB)
	}
	if pX == "claude:"+idA && vX == "token" {
		linked++
	} else if pX != "" || vX != "" {
		t.Fatalf("idX unexpected parent %q via %q", pX, vX)
	}
	if linked != 1 {
		t.Fatalf("linked = %d (idB=%q/%q, idX=%q/%q), want exactly 1", linked, pB, vB, pX, vX)
	}
	if n := e.Count(`SELECT count(*) FROM local_notices WHERE kind = 'linked_parent'`); n != 1 {
		t.Fatalf("linked_parent notices = %d, want 1", n)
	}
	if n := e.Count(`SELECT count(*) FROM local_notices WHERE kind = 'linked_child'`); n != 1 {
		t.Fatalf("linked_child notices = %d, want 1", n)
	}
}

// A teammate that started before its lead, which is now its child: there is no
// link, but the lead's row is in doubt as for any other teammate.
func TestLateLeadInACycleIsDoubted(t *testing.T) {
	e := testhub.StartLocal(t)
	startIn(t, e, "claude", idB, 100, "")
	tokB := ask(t, e, 100)
	e.Kill(100)

	// B is resumed as a teammate of idA before A has registered.
	e.Proc(200, 50, "claude")
	e.Proc(300, 50, "claude", "claude", "--agent-id", "t", "--parent-session-id", idA)
	e.Proc(301, 300, "vecnet")
	e.Hook(301, source("resume", idB))
	wantParent(t, e, idB, "", "")

	// A registers using B's earlier launch token -> A.parent = B.
	a := startIn(t, e, "claude", idA, 200, tokB)
	wantParent(t, e, idA, "claude:"+idB, "token")

	// B runs its next hooks after A registered: must open no write tx and must
	// not create a cycle, while still resolving to A and doubting A's row.
	release := holdWriteLock(t, e)
	assertNoWriteTx(t, e, "tool hook on late-lead cycle teammate", 301, claude("tool", idB))
	assertNoWriteTx(t, e, "prompt hook on late-lead cycle teammate", 301, claude("prompt", idB))
	release()

	wantParent(t, e, idB, "", "")
	c, err := e.Service.Caller(ctx, 301, localapi.CallerShell)
	must(t, err)
	if !c.Sub || c.Peer != a.Peer {
		t.Fatalf("caller = %+v, want Sub=true Peer=%s", c, a.Peer)
	}
	if got := e.Service.Mates(200); got != 1 {
		t.Fatalf("late-lead cycle teammate did not doubt lead A: Mates(200) = %d, want 1", got)
	}
}

// The hook of a teammate that has no teammate link puts its lead's row in doubt,
// also when the hook changes the record and when the hub does not know of it yet.
func TestTeammateWithoutALinkDoubtsItsLead(t *testing.T) {
	// A is B's child and registers after B was resumed as its teammate.
	lateLead := func(t *testing.T) *testhub.LocalEnv {
		e := testhub.StartLocal(t)
		startIn(t, e, "claude", idB, 100, "")
		token := ask(t, e, 100)
		e.Kill(100)
		e.Proc(200, 50, "claude")
		e.Proc(300, 50, "claude", "claude", "--agent-id", "t", "--parent-session-id", idA)
		e.Proc(301, 300, "vecnet")
		e.Hook(301, source("resume", idB))
		startIn(t, e, "claude", idA, 200, token)
		wantParent(t, e, idA, "claude:"+idB, "token")
		return e
	}
	wantMates := func(t *testing.T, e *testhub.LocalEnv, pid, want int) {
		t.Helper()
		if got := e.Service.Mates(pid); got != want {
			t.Errorf("Mates(%d) = %d, want %d", pid, got, want)
		}
	}
	t.Run("a hook that changes the record", func(t *testing.T) {
		e := lateLead(t)
		h := claude("tool", idB)
		h.Model = "claude-opus-4-6"
		e.Hook(301, h)
		wantMates(t, e, 200, 1)
		wantParent(t, e, idB, "", "")
	})
	t.Run("a prompt that spends a token", func(t *testing.T) {
		e := lateLead(t)
		startIn(t, e, "claude", idC, 400, "")
		p := claude("prompt", idB)
		p.LaunchToken = ask(t, e, 400)
		e.Hook(301, p)
		wantMates(t, e, 200, 1)
		wantMates(t, e, 400, 0)
		wantParent(t, e, idB, "", "")
	})
	t.Run("another parent, after a restart of the hub", func(t *testing.T) {
		var o localhub.Options
		e := testhub.StartLocal(t, func(opts *localhub.Options) { o = *opts })
		startIn(t, e, "claude", idA, 100, "")
		startIn(t, e, "claude", idB, 200, ask(t, e, 100))
		startIn(t, e, "claude", idC, 300, "")
		e.Kill(200)
		e.Proc(400, 50, "claude", "claude", "--agent-id", "t", "--parent-session-id", idC)
		e.Proc(401, 400, "vecnet")
		e.Hook(401, source("resume", idB))
		wantMates(t, e, 300, 1)

		e.Service = localhub.New(o)
		must(t, e.Service.Recall(ctx))
		release := holdWriteLock(t, e)
		assertNoWriteTx(t, e, "tool hook after the restart", 401, claude("tool", idB))
		release()
		wantMates(t, e, 300, 1)
		wantMates(t, e, 100, 0)
		wantParent(t, e, idB, "claude:"+idA, "token")
	})
}

// A teammate names its lead by the session, which another process can run later. Only the
// process that started the teammate has a row that can be wrong because of it.
func TestOnlyTheProcessThatStartedATeammateIsDoubted(t *testing.T) {
	for _, c := range []struct {
		name string
		then func(e *testhub.LocalEnv) // process 500 gets the lead's session idC
		lead int                       // Mates of process 300, the lead, 0 once it has ended
	}{
		{"the lead has ended", func(e *testhub.LocalEnv) {
			e.Kill(300)
			e.Proc(500, 50, "claude")
			e.Hook(500, source("resume", idC))
		}, 0},
		{"the lead has ended and is forgotten", func(e *testhub.LocalEnv) {
			e.Kill(300)
			must(t, e.Service.EndGone(ctx))
			e.Proc(500, 50, "claude")
			e.Hook(500, source("resume", idC))
		}, 0},
		{"the lead has another session", func(e *testhub.LocalEnv) {
			e.Hook(301, source("fork", idD))
			e.Proc(500, 50, "claude")
			e.Hook(500, source("resume", idC))
		}, 1},
		{"a second process beside the lead", func(e *testhub.LocalEnv) {
			e.Clock.Advance(time.Second)
			e.Proc(500, 50, "claude")
			e.Hook(500, source("resume", idC))
		}, 1},
		{"an older process beside the lead", func(e *testhub.LocalEnv) {
			e.Clock.Advance(time.Second)
			e.Hook(500, source("resume", idC))
		}, 1},
		{"an older process, and the lead has ended", func(e *testhub.LocalEnv) {
			e.Kill(300)
			must(t, e.Service.EndGone(ctx))
			e.Hook(500, source("resume", idC))
		}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := testhub.StartLocal(t)
			startIn(t, e, "claude", idA, 100, "")
			startIn(t, e, "claude", idB, 200, ask(t, e, 100))
			if strings.HasPrefix(c.name, "an older process") { // the hub has not heard of it yet
				e.Proc(500, 50, "claude")
			}
			startIn(t, e, "claude", idC, 300, "")
			e.Kill(200)
			e.Proc(400, 50, "claude", "claude", "--agent-id", "t", "--parent-session-id", idC)
			e.Hook(400, source("resume", idB))
			wantParent(t, e, idB, "claude:"+idA, "token")
			if got := e.Service.Mates(300); got != 1 {
				t.Fatalf("Mates of the lead = %d, want 1", got)
			}
			c.then(e)
			e.Hook(400, claude("tool", idB))
			moved := claude("tool", idB)
			moved.Cwd = "/work/moved"
			e.Hook(400, moved)
			if got := e.Service.Mates(500); got != 0 {
				t.Errorf("Mates of the other process = %d, want 0", got)
			}
			if c.lead == 1 && e.Service.Mates(300) != 1 {
				t.Errorf("Mates of the lead = %d, want 1", e.Service.Mates(300))
			}
		})
	}
	t.Run("nothing is kept of a lead that has ended", func(t *testing.T) {
		e := testhub.StartLocal(t)
		startIn(t, e, "claude", idA, 100, "")
		startIn(t, e, "claude", idB, 200, ask(t, e, 100))
		startIn(t, e, "claude", idC, 300, "")
		e.Kill(200)
		e.Proc(400, 50, "claude", "claude", "--agent-id", "t", "--parent-session-id", idC)
		e.Hook(400, source("resume", idB))
		e.Kill(300)
		must(t, e.Service.EndGone(ctx))
		e.Hook(400, claude("tool", idB))
		before := e.Service.Processes()
		e.Hook(400, claude("tool", idB))
		must(t, e.Service.EndGone(ctx))
		if got := e.Service.Processes(); got != before {
			t.Errorf("%d processes, %d after those that have ended are gone", before, got)
		}
	})
}

// When two processes ran the session before the teammate started, nothing tells which of them
// started it. A lead that is not in doubt would not be woken, so both are.
func TestTheLeadIsDoubtedWhateverElseRunsItsSession(t *testing.T) {
	for _, c := range []struct {
		name        string
		first, then string // before and after the start of the teammate
		other       int    // Mates of process 500, which is older than the lead
	}{
		{"it was used last", "resume", "", 1},
		{"it was used last, and the hub restarts", "resume", "restart", 1},
		{"the lead has another session, and the hub restarts", "", "fork restart", 0},
		{"it comes later, and the hub restarts", "", "resume restart", 0},
	} {
		for _, parent := range []string{"", "token"} {
			t.Run(c.name+", parent by "+cmp.Or(parent, "teammate"), func(t *testing.T) {
				var o localhub.Options
				e := testhub.StartLocal(t, func(opts *localhub.Options) { o = *opts })
				startIn(t, e, "claude", idA, 100, "")
				if parent != "" { // the teammate's conversation has another parent
					startIn(t, e, "claude", idB, 200, ask(t, e, 100))
					e.Kill(200)
				}
				startIn(t, e, "claude", idD, 500, "")
				startIn(t, e, "claude", idC, 300, "")
				do := func(steps string) {
					for _, step := range strings.Fields(steps) {
						e.Clock.Advance(time.Second)
						switch step {
						case "resume":
							e.Hook(500, source("resume", idC))
							e.Hook(500, claude("prompt", idC))
						case "fork":
							e.Hook(300, source("fork", idE))
						case "restart":
							e.Service = localhub.New(o)
							must(t, e.Service.Recall(ctx))
						}
					}
				}
				do(c.first)
				e.Proc(400, 50, "claude", "claude", "--agent-id", "t", "--parent-session-id", idC)
				e.Hook(400, source(map[bool]string{true: "startup", false: "resume"}[parent == ""], idB))
				do(c.then)
				for _, when := range []string{"at once", "after a tool of the teammate"} {
					if lead, other := e.Service.Mates(300), e.Service.Mates(500); lead != 1 || other != c.other {
						t.Errorf("%s: Mates of the lead = %d, of the other process = %d, want 1 and %d", when, lead, other, c.other)
					}
					e.Hook(400, claude("tool", idB))
				}
			})
		}
	}
}

// Nobody can address a teammate, so its child is not linked to it either when
// the teammate has no lead.
func TestUnlinkedTeammateChildGetsNoParent(t *testing.T) {
	t.Run("teammate before lead registers", func(t *testing.T) {
		e := testhub.StartLocal(t)
		e.Proc(50, 1, "tmux: server")
		e.Proc(200, 50, "claude", "claude", "--agent-id", "t", "--parent-session-id", idA)
		e.Proc(201, 200, "vecnet")
		e.Hook(201, start(idB))

		e.Proc(250, 200, "bash")
		e.Proc(300, 250, "agy")
		e.AgyLock(300, idX)
		e.Proc(301, 300, "vecnet")
		e.Hook(301, agy("session-start", idX))
		wantParent(t, e, idX, "", "")
	})

	t.Run("teammate with existing non-teammate link", func(t *testing.T) {
		e := testhub.StartLocal(t)
		startIn(t, e, "claude", idA, 100, "")
		startIn(t, e, "claude", idB, 200, ask(t, e, 100))
		startIn(t, e, "claude", idC, 300, "")
		e.Kill(200)
		e.Proc(400, 50, "claude", "claude", "--agent-id", "t", "--parent-session-id", idC)
		e.Proc(401, 400, "vecnet")
		e.Hook(401, source("resume", idB))
		wantParent(t, e, idB, "claude:"+idA, "token")

		e.Proc(450, 400, "bash")
		e.Proc(500, 450, "agy")
		e.AgyLock(500, idX)
		e.Proc(501, 500, "vecnet")
		e.Hook(501, agy("session-start", idX))
		wantParent(t, e, idX, "", "")
	})
}

// A session with a parent becomes a teammate of another lead and then a person's
// session again: the parent stays the same, also in what the hook is told.
func TestLinkedSessionKeepsItsParentAsATeammate(t *testing.T) {
	e := testhub.StartLocal(t)
	a := startIn(t, e, "claude", idA, 100, "")
	startIn(t, e, "claude", idB, 200, ask(t, e, 100))
	c := startIn(t, e, "claude", idC, 300, "")
	wantParent(t, e, idB, "claude:"+idA, "token")

	// Resume B as a teammate of C.
	e.Kill(200)
	e.Proc(400, 50, "claude", "claude", "--agent-id", "t", "--parent-session-id", idC)
	e.Proc(401, 400, "vecnet")
	e.Hook(401, source("resume", idB))
	wantParent(t, e, idB, "claude:"+idA, "token")

	// Caller resolves to C, not A.
	caller, err := e.Service.Caller(ctx, 401, localapi.CallerShell)
	must(t, err)
	if !caller.Sub || caller.Peer != c.Peer {
		t.Fatalf("caller = %+v, want Sub=true Peer=%s (not %s)", caller, c.Peer, a.Peer)
	}

	// Child X started under B (while B is a teammate with non-teammate parent A)
	// must NOT falsely link to A.
	e.Proc(450, 400, "bash")
	e.Proc(500, 450, "agy")
	e.AgyLock(500, idX)
	e.Proc(501, 500, "vecnet")
	e.Hook(501, agy("session-start", idX))
	wantParent(t, e, idX, "", "")

	// Person resumes B -> keeps A as parent in DB and in memory (HookParent).
	e.Kill(400)
	e.Proc(600, 50, "claude")
	e.Proc(601, 600, "vecnet")
	gotParent, err := e.Service.HookParent(ctx, 601, source("resume", idB))
	must(t, err)
	if gotParent != a.Peer {
		t.Fatalf("HookParent = %q, want %q", gotParent, a.Peer)
	}
	wantParent(t, e, idB, "claude:"+idA, "token")
}

// Two clients can use the same session id. They are two sessions.
func TestSameSessionIDOfAnotherClientLinks(t *testing.T) {
	e := testhub.StartLocal(t)
	startIn(t, e, "claude", idA, 100, "")
	e.Proc(150, 100, "bash")
	e.Proc(200, 150, "agy")
	e.AgyLock(200, idA)
	e.Proc(201, 200, "vecnet")
	e.Hook(201, agy("session-start", idA))
	got := text(t, e, `SELECT coalesce(p.client, '') || ':' || coalesce(s.parent_via, '') FROM local_sessions s
		LEFT JOIN local_sessions p ON p.peer_id = s.parent_peer_id WHERE s.client = 'agy'`)
	if got != "claude:ancestry" {
		t.Fatalf("agy with the session id of its parent: link %q, want claude:ancestry", got)
	}
}
