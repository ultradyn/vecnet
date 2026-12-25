//go:build !windows

package localruntime_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/localruntime"
)

// nodeFixture has a node in each of the named directories. The function returns
// options for a shell whose PATH starts with that directory; versions overrides
// what a node says about itself.
func nodeFixture(t *testing.T, names ...string) (*host, map[string]string, map[string]string, func(string) localruntime.Options) {
	t.Helper()
	o, h := upgradeFixture(t)
	nodes, versions := map[string]string{}, map[string]string{}
	for _, name := range names {
		nodes[name] = filepath.Join(t.TempDir(), name, "node")
		write(t, nodes[name], "never executed")
		if e := os.Chmod(nodes[name], 0700); e != nil {
			t.Fatal(e)
		}
	}
	o.Node = ""
	o.Run = func(ctx context.Context, n string, a ...string) ([]byte, error) {
		if v := versions[n]; v != "" && a[0] == "--version" {
			h.mu.Lock()
			h.calls = append(h.calls, n+" --version")
			h.mu.Unlock()
			return []byte(v), nil
		}
		return h.run(ctx, n, a...)
	}
	return h, nodes, versions, func(name string) localruntime.Options {
		o := o
		o.Getenv = func(k string) string {
			if k == "PATH" {
				return filepath.Dir(nodes[name])
			}
			return ""
		}
		return o
	}
}

func (h *host) count(call string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return strings.Count(strings.Join(h.calls, "\n")+"\n", call)
}

func TestNodeInUseIsKeptWhateverPathSays(t *testing.T) {
	h, nodes, versions, shell := nodeFixture(t, "first", "second", "old")
	versions[nodes["old"]] = "v20.1.0"
	unit := ensure(t, shell("first")).Unit
	installed := string(read(t, unit))
	for _, name := range []string{"second", "first", "second", "old"} {
		o := shell(name)
		o.Automatic = name != "old"
		probes := h.count(" --version\n")
		if ensure(t, o).Changed || string(read(t, unit)) != installed {
			t.Fatalf("a shell with %s on PATH changed the unit", name)
		}
		if n := h.count(" --version\n") - probes; n != 1 {
			t.Errorf("%d version probes in one call", n)
		}
	}
	if n := h.count(" restart "); n != 1 {
		t.Fatalf("%d restarts", n)
	}

	// Naming another Node once changes it for good.
	o := shell("first")
	o.Node = nodes["second"]
	if !ensure(t, o).Changed || ensure(t, shell("first")).Changed || !strings.Contains(string(read(t, unit)), nodes["second"]) {
		t.Fatal("the named Node was not kept")
	}
}

func TestUnusableRecordedNodeIsReplacedFromPath(t *testing.T) {
	for _, tc := range []struct {
		name  string
		spoil func(node string, versions map[string]string) error
	}{
		{"missing", func(node string, _ map[string]string) error { return os.Remove(node) }},
		{"not executable", func(node string, _ map[string]string) error { return os.Chmod(node, 0600) }},
		{"a directory", func(node string, _ map[string]string) error {
			return errors.Join(os.Remove(node), os.Mkdir(node, 0700))
		}},
		{"too old", func(node string, versions map[string]string) error { versions[node] = "v20.1.0"; return nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, nodes, versions, shell := nodeFixture(t, "first", "second")
			unit := ensure(t, shell("first")).Unit
			if e := tc.spoil(nodes["first"], versions); e != nil {
				t.Fatal(e)
			}
			if r, e := localruntime.Preview(context.Background(), shell("second")); e != nil || !r.Changed {
				t.Fatalf("preview: %+v %v", r, e)
			}
			if !ensure(t, shell("second")).Changed || !strings.Contains(string(read(t, unit)), nodes["second"]) {
				t.Fatal("unusable Node was kept")
			}
		})
	}
}

// Another process can change the recorded Node while this one waits for the lock.
func TestNodeChangedWhileWaitingIsKept(t *testing.T) {
	for _, installed := range []bool{true, false} {
		h, nodes, _, shell := nodeFixture(t, "first", "second")
		if installed {
			ensure(t, shell("first"))
		}
		o, run := shell("first"), shell("first").Run
		done := false
		o.Run = func(ctx context.Context, n string, a ...string) ([]byte, error) {
			if !done && len(a) > 1 && a[1] == "list-units" {
				done = true
				other := shell("second")
				other.Node = nodes["second"]
				if _, e := localruntime.Ensure(ctx, other); e != nil {
					t.Errorf("other process: %v", e)
				}
			}
			return run(ctx, n, a...)
		}
		restarts := h.count(" restart ")
		if ensure(t, o).Changed || h.count(" restart ") != restarts+1 {
			t.Fatalf("installed=%t: the other process's Node was replaced", installed)
		}
	}
}

func TestMissingNodeNamesTheOverride(t *testing.T) {
	_, nodes, _, shell := nodeFixture(t, "gone")
	if e := os.Remove(nodes["gone"]); e != nil {
		t.Fatal(e)
	}
	if _, e := localruntime.Ensure(context.Background(), shell("gone")); e == nil || !strings.Contains(e.Error(), "VECNET_NODE") {
		t.Fatalf("missing Node: %v", e)
	}
}
