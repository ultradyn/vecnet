//go:build linux

package localhub_test

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/testhub"
)

func TestCaller(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(100, 1, "claude")
	e.Proc(101, 100, "bash")
	e.Hook(101, start(idA))
	e.Proc(200, 101, "agy") // agy started from Claude's shell
	e.AgyLock(200, idB)
	e.Proc(201, 200, "sh")
	e.Hook(201, localapi.HookRequest{Client: "agy", Event: "prompt", SessionID: idB})
	e.Proc(210, 201, "claude") // and Claude started from agy's
	e.Proc(211, 210, "bash")
	e.Hook(211, start(idC))
	e.Proc(300, 1, "codex")
	e.Proc(301, 300, "bash")
	e.Proc(310, 101, "pi") // its outer session must not stand in for it
	e.Proc(311, 310, "bash")
	e.Proc(400, 1, "bash")
	e.Proc(500, 1, "claude")
	e.Proc(501, 500, "bash")
	for _, c := range []struct {
		pid        int
		as         localapi.Caller
		want, code string
	}{
		{101, "shell", "claude:" + idA, ""},
		{101, "mcp claude", "claude:" + idA, ""},
		{201, "shell", "agy:" + idB, ""},
		{201, localapi.CallerAgyMCP(idB, idB), "agy:" + idB, ""},
		{201, localapi.CallerAgyMCP("", idB), "agy:" + idB, ""},
		{211, "shell", "claude:" + idC, ""},
		{211, "mcp claude", "claude:" + idC, ""},
		{400, "shell", "terminal", ""},
		{301, "shell", "", "unsupported_client"},
		{311, "shell", "", "unsupported_client"},
		{501, "shell", "", "session_not_registered"},
		{501, "mcp claude", "", "session_not_registered"},
		{0, "shell", "", "caller_unknown"},
		{999, "shell", "", "caller_unknown"},
		{400, "mcp claude", "", "caller_unknown"},
		{101, localapi.CallerAgyMCP(idB, idB), "", "caller_unknown"},
		{101, "", "", "caller_unknown"},
		{101, "claude", "", "caller_unknown"},
		{201, "mcp agy", "", "caller_unknown"},
		{201, "mcp agy " + idB, "", "caller_unknown"},
		{201, "mcp agy a:b a:b", "", "caller_unknown"},
	} {
		got, err := e.Service.Caller(ctx, c.pid, c.as)
		if codeOf(err) != c.code || (err == nil && localapi.Address(got.Client, got.SessionID) != c.want) {
			t.Errorf("%+v: %+v %v", c, got, err)
		}
		if err == nil && (got.Peer == "" || got.Hidden || got.Sub) {
			t.Errorf("%+v: %+v", c, got)
		}
	}
	if got, _ := e.Service.Caller(ctx, 101, "shell"); got.Proc.PID != 100 {
		t.Errorf("the session's process is %+v, want 100", got.Proc)
	}
}

func TestAgySubagentCaller(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(200, 1, "agy")
	e.AgyLock(200, idB)
	peer := e.Hook(200, agy("prompt", idB)).Peer
	for conversation, sub := range map[string]bool{idC: true, idB: false} {
		c, err := e.Service.Caller(ctx, 200, localapi.CallerAgyMCP(idB, conversation))
		if err != nil || c.Peer != peer || c.SessionID != idB || c.Sub != sub || c.Hidden {
			t.Errorf("from %s: %+v, %v; want %s with Sub %v", conversation, c, err, idB, sub)
		}
	}
}

// Nearest finds nothing above a process that it cannot read. That one may be a
// session, so its messages must not come from the terminal.
func TestUnreadableProcessIsNoTerminal(t *testing.T) {
	e := testhub.StartLocal(t)
	e.Proc(100, 1, "claude")
	e.Proc(101, 100, "bash")
	e.Hook(100, start(idA))
	comm := filepath.Join(e.Tree.Root, "100/comm")
	must(t, errors.Join(os.Remove(comm), os.Mkdir(comm, 0o700)))
	if c, err := e.Service.Caller(ctx, 101, localapi.CallerShell); codeOf(err) != "caller_unknown" {
		t.Errorf("%+v, %v; want caller_unknown", c, err)
	}
	if n := e.Count(`SELECT count(*) FROM local_sessions WHERE client = 'terminal'`); n != 0 {
		t.Error("it made a record for the terminal")
	}
}

func TestOneTerminal(t *testing.T) {
	e := testhub.StartLocal(t)
	var wg sync.WaitGroup
	peers := make([]string, 10)
	for i := range peers {
		e.Proc(400+i, 1, "bash")
	}
	for i := range peers {
		wg.Go(func() {
			c, err := e.Service.Caller(ctx, 400+i, localapi.CallerShell)
			if err != nil {
				t.Error(err)
			}
			peers[i] = c.Peer
		})
	}
	wg.Wait()
	for _, p := range peers {
		if p == "" || p != peers[0] {
			t.Fatalf("terminals have the peers %q, want one", peers)
		}
	}
	if n := e.Count(`SELECT count(*) FROM peers`); n != 1 {
		t.Errorf("%d peers, want 1", n)
	}
}
