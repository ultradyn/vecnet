//go:build !windows

package localruntime_test

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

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

// A recorded Node that hangs is given up in time to use the one on PATH.
func TestHangingNodeIsGivenUp(t *testing.T) {
	h, nodes, _, shell := nodeFixture(t, "applied", "pending", "path")
	hangs, used := map[string]bool{}, ""
	from := func(path, named string) localruntime.Options {
		o, run := shell(path), shell(path).Run
		o.Node = nodes[named]
		o.Run = func(ctx context.Context, n string, a ...string) ([]byte, error) {
			if hangs[n] {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			if strings.HasSuffix(n, "node") {
				used = n
			}
			return run(ctx, n, a...)
		}
		return o
	}
	ensure(t, from("applied", ""))
	unfinished := func() {
		h.restartErr = true
		if _, e := localruntime.Ensure(context.Background(), from("path", "pending")); e == nil {
			t.Fatal("failed restart accepted")
		}
		h.restartErr = false
	}
	for _, tc := range []struct {
		name, hang, named, want string
		prepare                 func()
		limit, after            time.Duration
		failed                  bool
	}{
		{name: "applied", hang: "applied", want: "path", after: 10 * time.Second},
		{name: "every one", hang: "applied path", want: "path", after: 30 * time.Second, failed: true},
		{name: "the caller has less time", hang: "applied", limit: 3 * time.Second, want: "applied", after: 3 * time.Second, failed: true},
		{name: "named", hang: "applied", named: "applied", want: "applied", after: 30 * time.Second, failed: true},
		{name: "applied, not pending", hang: "applied", prepare: unfinished, want: "pending", after: 5 * time.Second},
		{name: "applied and pending", hang: "applied pending", want: "path", after: 10 * time.Second},
	} {
		if tc.prepare != nil {
			tc.prepare()
		}
		clear(hangs)
		for _, name := range strings.Fields(tc.hang) {
			hangs[nodes[name]] = true
		}
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), cmp.Or(tc.limit, time.Hour))
			defer cancel()
			start := time.Now()
			_, e := localruntime.Preview(ctx, from("path", tc.named))
			if waited := time.Since(start); (waited - tc.after).Abs() > 100*time.Millisecond {
				t.Errorf("%s: waited %v, want %v", tc.name, waited, tc.after)
			}
			if !tc.failed {
				if e != nil || used != nodes[tc.want] {
					t.Errorf("%s: used %s: %v", tc.name, used, e)
				}
			} else if !errors.Is(e, context.DeadlineExceeded) || !strings.Contains(e.Error(), nodes[tc.want]) || !strings.Contains(e.Error(), "VECNET_NODE") {
				t.Errorf("%s: %v", tc.name, e)
			}
		})
	}
	synctest.Test(t, func(t *testing.T) {
		if r := ensure(t, from("path", "")); !r.Changed || !strings.Contains(string(read(t, r.Unit)), nodes["path"]) {
			t.Errorf("the Node on PATH was not installed: %+v", r)
		}
	})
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
