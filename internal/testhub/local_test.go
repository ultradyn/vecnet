//go:build linux

package testhub

import (
	"os"
	"testing"

	"github.com/XertroV/vecnet/internal/localapi"
)

func TestLocalTree(t *testing.T) {
	e := StartLocal(t)
	e.Proc(100, 1, "agy")
	if e.Tree.HasServer(100) || !e.Tree.StdoutIsTerminal(100) {
		t.Error("a new process has a server, or no terminal")
	}
	e.Proc(101, 100, "vecnet", "/opt/vecnet", "local", "mcp")
	if !e.Tree.HasServer(100) {
		t.Error("the children file of 100 lacks its new child")
	}
	first, _ := e.Tree.ID(100)
	e.Proc(100, 1, "2.1.357")
	if e.Tree.Alive(first) || e.Tree.HasServer(100) || e.Tree.Parent(101) != 1 {
		t.Error("a new process with the same pid took over from the one before")
	}
	e.Exe(100, "/x/claude/versions/2.1.357")
	if got := e.Tree.Client(100); got != localapi.ClientClaude {
		t.Errorf("client %q after Exe", got)
	}
	e.Environ(100, "HOME=/h", "A=b")
	if raw, err := os.ReadFile(e.proc(100, "environ")); err != nil || string(raw) != "HOME=/h\x00A=b\x00" {
		t.Errorf("environ %q, %v", raw, err)
	}
	if got := e.Tree.Namespaces(100); got != 1 {
		t.Errorf("default Namespaces = %d, want 1", got)
	}
	e.Namespace(100, 2)
	if got := e.Tree.Namespaces(100); got != 2 {
		t.Errorf("Namespaces after Namespace(100, 2) = %d, want 2", got)
	}
	e.Namespace(100, 3)
	if got := e.Tree.Namespaces(100); got != 3 {
		t.Errorf("Namespaces after Namespace(100, 3) = %d, want 3", got)
	}
	e.Namespace(100, 1)
	if got := e.Tree.Namespaces(100); got != 1 {
		t.Errorf("Namespaces after Namespace(100, 1) = %d, want 1", got)
	}
	e.Kill(101)
	if _, ok := e.Tree.ID(101); ok {
		t.Error("101 is there after Kill")
	}
}

func TestLocalWrote(t *testing.T) {
	e := StartLocal(t)
	read := func() { e.Count(`SELECT count(*) FROM local_sessions`) }
	write := func() {
		if _, err := e.Hub.DB.Exec(`INSERT INTO audit(at, actor, action) VALUES ('', 'test', 'test')`); err != nil {
			t.Fatal(err)
		}
	}
	if e.Wrote(read) || !e.Wrote(write) {
		t.Error("Wrote does not tell a write from a read")
	}
}
