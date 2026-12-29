//go:build linux

package clientproc

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/XertroV/vecnet/internal/localapi"
)

const testBoot = "11111111-2222-3333-4444-555555555555"

// put writes one file below dir and makes its parents.
func put(t *testing.T, dir, name, text string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// link makes a symlink below dir, or replaces it.
func link(t *testing.T, dir, name, target string) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

func fakeProc(t *testing.T, pid, ppid int, comm, exe string, argv []string) Tree {
	t.Helper()
	tree := Tree{Root: t.TempDir()}
	put(t, tree.Root, "sys/kernel/random/boot_id", testBoot+"\n")
	addProc(t, tree, pid, ppid, comm, exe, argv)
	return tree
}

func addProc(t *testing.T, tree Tree, pid, ppid int, comm, exe string, argv []string) {
	t.Helper()
	putStat(t, tree, pid, ppid, comm, "S", strconv.Itoa(5000+pid))
	put(t, tree.Root, fmt.Sprintf("%d/comm", pid), comm+"\n")
	put(t, tree.Root, fmt.Sprintf("%d/cmdline", pid), strings.Join(argv, "\x00")+"\x00")
	link(t, tree.Root, fmt.Sprintf("%d/exe", pid), exe)
}

func putStat(t *testing.T, tree Tree, pid, ppid int, comm, state, start string) {
	t.Helper()
	put(t, tree.Root, fmt.Sprintf("%d/stat", pid), fmt.Sprintf(
		"%d (%s) %s %d 1 1 0 -1 4194304 1 0 0 0 2 1 0 0 20 0 1 0 %s 1000 10 0\n", pid, comm, state, ppid, start))
}

// remove takes one file or link out of the tree.
func remove(t *testing.T, tree Tree, name string) {
	t.Helper()
	if err := os.Remove(filepath.Join(tree.Root, name)); err != nil {
		t.Fatal(err)
	}
}

// unreadable puts a directory in a file's place: it opens but cannot be read,
// like a file when the hub has no descriptor left.
func unreadable(t *testing.T, tree Tree, name string) {
	t.Helper()
	path := filepath.Join(tree.Root, name)
	if err := errors.Join(os.Remove(path), os.Mkdir(path, 0o755)); err != nil {
		t.Fatal(err)
	}
}

func TestClient(t *testing.T) {
	const v = "/x/claude/versions/2.1.357"
	for _, c := range []struct {
		comm, exe string
		argv      []string
		want      string
	}{
		{"claude", v, []string{"claude"}, "claude"},
		{"2.1.357", v, []string{v, "--agent-id", "a"}, "claude"},
		{"2.1.357", v + " (deleted)", []string{v}, "claude"},
		{"2.1.357", v, []string{"claude bg-pty-host"}, "claude"},
		{"2.1.357", v, []string{v, strings.Repeat("x", 70<<10)}, "claude"},
		{"2.1.357", v, []string{"ugrep", "x"}, ""},
		{"2.1.357", "/opt/tool/2.1.357", []string{"2.1.357"}, ""},
		{"agy", "/x/agy.179.old", []string{"agy"}, "agy"},
		{"main", "/x/agy", []string{"agy"}, "agy"},
		{"codex", "/x/codex", []string{"codex"}, "codex"},
		{"pi", "/x/node", []string{"pi"}, "pi"},
		{"bash", "/bin/bash", []string{"claude"}, ""},
	} {
		if got := fakeProc(t, 100, 1, c.comm, c.exe, c.argv).Client(100); got != c.want {
			t.Errorf("%s %s %.40q: %q, want %q", c.comm, c.exe, c.argv, got, c.want)
		}
	}
	if got := fakeProc(t, 100, 1, "claude", v, nil).Client(101); got != "" {
		t.Errorf("no such process: %q", got)
	}
	for _, name := range []string{"claude", "agy", "codex", "pi"} {
		tree := fakeProc(t, 100, 1, name, "/x/"+name, []string{name})
		remove(t, tree, "100/exe")
		if got := tree.Client(100); got != name {
			t.Errorf("%s without its exe link: %q", name, got)
		}
	}
}

// The exe link of another user's process, such as sudo, is always refused. That
// is no reason to end a walk.
func TestClientOfAnotherUser(t *testing.T) {
	if _, err := os.Readlink("/proc/1/exe"); !errors.Is(err, fs.ErrPermission) {
		t.Skip("process 1 does not belong to another user")
	}
	if name, err := System().client(1); name != "" || err != nil {
		t.Errorf("process 1: %q, %v", name, err)
	}
}

func TestNearest(t *testing.T) {
	tree := fakeProc(t, 10, 1, "claude", "/x/claude/versions/2.1.357", []string{"claude"})
	// The kernel copies a process's name into stat as it is.
	addProc(t, tree, 11, 10, "sh) S 1 (x", "/bin/sh", []string{"sh"})
	addProc(t, tree, 12, 11, "agy", "/x/agy", []string{"agy"})
	addProc(t, tree, 13, 12, "bash", "/bin/bash", []string{"bash"})

	for _, c := range []struct {
		pid    int
		want   []string
		found  int
		client string
	}{
		{13, nil, 12, "agy"},
		{13, []string{"claude", "agy", "codex", "pi"}, 12, "agy"},
		{13, []string{"claude"}, 10, "claude"},
		{12, []string{"agy"}, 12, "agy"}, // pid itself
		{11, nil, 10, "claude"},
		{13, []string{"codex"}, 0, ""},
		{99, nil, 0, ""},
		{0, nil, 0, ""},
	} {
		id, client, ok := tree.Nearest(c.pid, c.want...)
		if id.PID != c.found || client != c.client || ok != (c.found != 0) {
			t.Errorf("Nearest(%d, %q) = %v, %q, %v; want %d, %q", c.pid, c.want, id, client, ok, c.found, c.client)
		}
		if want, _ := tree.ID(c.found); id != want {
			t.Errorf("Nearest(%d, %q) = %v, want %v", c.pid, c.want, id, want)
		}
	}

	// If the nearest client cannot be read, the one above it is the wrong answer.
	const v = "/x/claude/versions/2.1.357"
	for _, name := range []string{"comm", "stat", "exe"} {
		hidden := fakeProc(t, 10, 1, "claude", "/x/claude", []string{"claude"})
		addProc(t, hidden, 12, 10, "2.1.357", v, []string{v})
		addProc(t, hidden, 13, 12, "bash", "/bin/bash", []string{"bash"})
		if id, _, _ := hidden.Nearest(13); id.PID != 12 {
			t.Fatalf("found %v, want 12", id)
		}
		if name == "exe" { // a process that exits loses it before its children get another parent
			remove(t, hidden, "12/exe")
		} else {
			unreadable(t, hidden, "12/"+name)
		}
		if id, client, ok := hidden.Nearest(13); ok {
			t.Errorf("%s unreadable: found %v %s", name, id, client)
		}
	}

	// In a container the client can be the first process.
	first := fakeProc(t, 1, 0, "claude", "/usr/bin/claude", []string{"claude"})
	addProc(t, first, 2, 1, "bash", "/bin/bash", []string{"bash"})
	if id, _, ok := first.Nearest(2); !ok || id.PID != 1 {
		t.Errorf("a client with pid 1: %v, %v", id, ok)
	}

	deep := fakeProc(t, 1000, 1, "claude", "/x/claude", []string{"claude"})
	for pid := 1001; pid <= 2100; pid++ {
		addProc(t, deep, pid, pid-1, "sh", "/bin/sh", []string{"sh"})
	}
	if id, client, ok := deep.Nearest(2100); ok {
		t.Errorf("1,100 shells: found %v %s", id, client)
	}
	if _, _, ok := deep.Nearest(1900); !ok {
		t.Error("900 shells: found nothing")
	}

	cycle := fakeProc(t, 50, 51, "sh", "/bin/sh", []string{"sh"})
	addProc(t, cycle, 51, 50, "sh", "/bin/sh", []string{"sh"})
	if id, client, ok := cycle.Nearest(50); ok {
		t.Errorf("a parent cycle: found %v %s", id, client)
	}
}

// recheck runs change before a process is looked at again, until the test ends.
func recheck(t *testing.T, change func(pid int)) {
	t.Helper()
	old := beforeRecheck
	beforeRecheck = change
	t.Cleanup(func() { beforeRecheck = old })
}

// A pid can be used again between the reads of one step of the walk.
func TestNearestReusedPID(t *testing.T) {
	for _, c := range []struct{ before, after string }{
		{"claude", "bash"}, // a stranger must not be named as the client
		{"bash", "claude"},
		{"bash", "bash"}, // nor may the walk go on above a stranger
	} {
		tree := fakeProc(t, 1, 0, "systemd", "/sbin/init", []string{"init"})
		addProc(t, tree, 10, 1, "claude", "/x/claude", []string{"claude"})
		addProc(t, tree, 20, 1, "agy", "/x/agy", []string{"agy"})
		addProc(t, tree, 12, 10, c.before, "/x/"+c.before, []string{c.before})
		recheck(t, func(pid int) {
			if pid == 12 {
				addProc(t, tree, 12, 20, c.after, "/x/"+c.after, []string{c.after})
				putStat(t, tree, 12, 20, c.after, "S", "9999")
			}
		})
		if id, client, ok := tree.Nearest(12); ok {
			t.Errorf("%s, then %s: found %v %s", c.before, c.after, id, client)
		}
	}
}

// Between two steps the parent can exit and its pid go to a process of another
// session. The child then has another parent, and the walk must not go on above
// the stranger.
func TestNearestReusedParent(t *testing.T) {
	tree := fakeProc(t, 1, 0, "systemd", "/sbin/init", []string{"init"})
	addProc(t, tree, 10, 1, "bash", "/bin/bash", []string{"bash"})
	addProc(t, tree, 12, 10, "sh", "/bin/sh", []string{"sh"})
	addProc(t, tree, 20, 1, "agy", "/x/agy", []string{"agy"})
	recheck(t, func(pid int) {
		if pid == 12 {
			addProc(t, tree, 10, 20, "bash", "/bin/bash", []string{"bash"})
			addProc(t, tree, 12, 1, "sh", "/bin/sh", []string{"sh"})
		}
	})
	if id, client, ok := tree.Nearest(12); ok {
		t.Errorf("found %v %s, which was never above process 12", id, client)
	}
}

func TestNoClient(t *testing.T) {
	tree := fakeProc(t, 1, 0, "systemd", "/sbin/init", []string{"init"})
	addProc(t, tree, 10, 1, "claude", "/x/claude", []string{"claude"})
	addProc(t, tree, 11, 10, "bash", "/bin/bash", []string{"bash"})
	addProc(t, tree, 20, 1, "bash", "/bin/bash", []string{"bash"})
	addProc(t, tree, 21, 20, "vim", "/bin/vim", []string{"vim"})
	addProc(t, tree, 30, 29, "bash", "/bin/bash", []string{"bash"}) // its parent has just exited
	addProc(t, tree, 40, 41, "bash", "/bin/bash", []string{"bash"})
	addProc(t, tree, 41, 40, "bash", "/bin/bash", []string{"bash"})
	for pid, want := range map[int]bool{
		21: true, 1: true, 11: false, 10: false, 30: false, 40: false, 99: false, 0: false, -1: false,
	} {
		if got := tree.NoClient(pid); got != want {
			t.Errorf("NoClient(%d) = %v, want %v", pid, got, want)
		}
	}
	for _, name := range []string{"20/comm", "20/stat", "20/exe"} {
		tree := fakeProc(t, 1, 0, "systemd", "/sbin/init", []string{"init"})
		addProc(t, tree, 20, 1, "bash", "/bin/bash", []string{"bash"})
		addProc(t, tree, 21, 20, "vim", "/bin/vim", []string{"vim"})
		remove(t, tree, name)
		if tree.NoClient(21) {
			t.Errorf("%s missing: NoClient without having seen every process", name)
		}
	}
}

func TestAlive(t *testing.T) {
	tree := fakeProc(t, 100, 1, "claude", "/x/claude", []string{"claude"})
	id, ok := tree.ID(100)
	if want := (ID{PID: 100, Start: "5100", Boot: testBoot}); !ok || id != want {
		t.Fatalf("ID = %v, %v; want %v", id, ok, want)
	}
	if want := testBoot + "/100/5100"; id.Key() != want {
		t.Errorf("Key = %q, want %q", id.Key(), want)
	}
	if !tree.Alive(id) {
		t.Error("the process itself is not alive")
	}

	putStat(t, tree, 100, 1, "claude", "S", "9999")
	if tree.Alive(id) {
		t.Error("alive after its pid was used again")
	}
	putStat(t, tree, 100, 1, "claude", "Z", id.Start)
	if tree.Alive(id) {
		t.Error("alive although it has exited and only waits for its parent")
	}
	putStat(t, tree, 100, 1, "claude", "S", id.Start)
	put(t, tree.Root, "sys/kernel/random/boot_id", "66666666-2222-3333-4444-555555555555\n")
	if tree.Alive(id) {
		t.Error("alive after another boot")
	}

	if tree.Alive(ID{}) {
		t.Error("the zero ID is alive")
	}

	for _, name := range []string{"sys/kernel/random/boot_id", "100/stat"} {
		unreadable(t, tree, name)
		if got, ok := tree.ID(100); ok {
			t.Errorf("%s unreadable: identity %v", name, got)
		}
		if !tree.Alive(id) {
			t.Errorf("%s unreadable: called dead without evidence", name)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		if err := tree.WaitExit(ctx, id); err == nil || errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s unreadable: WaitExit returned %v, want why", name, err)
		}
		cancel()
	}
	if err := os.RemoveAll(filepath.Join(tree.Root, "100")); err != nil {
		t.Fatal(err)
	}
	if tree.Alive(id) {
		t.Error("alive after its /proc entry went")
	}
}

func TestStdoutIsTerminal(t *testing.T) {
	tree := fakeProc(t, 100, 1, "claude", "/x/claude", []string{"claude"})
	if tree.StdoutIsTerminal(100) {
		t.Error("true without a link")
	}
	for target, want := range map[string]bool{
		"/dev/pts/4": true, "/dev/tty1": true, "/dev/tty": true,
		"pipe:[1]": false, "socket:[1]": false, "/dev/null": false, "/work/out.txt": false,
		"/dev/pts/ptmx": false, "/dev/pts/4 (deleted)": false, "/work/dev/pts/4": false,
	} {
		link(t, tree.Root, "100/fd/1", target)
		if got := tree.StdoutIsTerminal(100); got != want {
			t.Errorf("%s: %v, want %v", target, got, want)
		}
	}
}

func TestNamespaces(t *testing.T) {
	tree := fakeProc(t, 70, 1, "claude", "/x/claude", []string{"claude"})
	if got := tree.Namespaces(70); got != 0 {
		t.Errorf("no status file: %d, want 0", got)
	}
	if got := tree.Namespaces(71); got != 0 {
		t.Errorf("no such process: %d, want 0", got)
	}
	put(t, tree.Root, "0/status", "Name:\tinit\nNSpid:\t1\n")
	put(t, tree.Root, "-1/status", "Name:\tinit\nNSpid:\t1\n")
	if got := tree.Namespaces(0); got != 0 {
		t.Errorf("pid 0: %d, want 0", got)
	}
	if got := tree.Namespaces(-1); got != 0 {
		t.Errorf("pid -1: %d, want 0", got)
	}
	const limit = 64 << 10 // of read
	// The line starts in the first 64 KiB and is cut after the second of its three pids.
	cut := strings.Repeat("x", limit-len("\nNSpid:\t70\t2")) + "\nNSpid:\t70\t2\t3\n"
	for _, c := range []struct {
		name, status string
		want         int
	}{
		{"host namespace", "Name:\tclaude\nPid:\t70\nNStgid:\t70\nNSpid:\t70\nNSpgid:\t70\n", 1},
		{"one nested namespace", "Name:\tclaude\nPid:\t70\nNStgid:\t70\t2\nNSpid:\t70\t2\nNSpgid:\t70\t2\n", 2},
		{"two nested namespaces", "Name:\tclaude\nNSpid:\t70\t2\t1\n", 3},
		{"a kernel without process namespaces", "Name:\tclaude\nPid:\t70\n", 1},
		{"empty NSpid line", "Name:\tclaude\nNSpid:\n", 1},
		{"empty status", "", 0},
		{"very long, after the line", "NSpid:\t70\t2\n" + strings.Repeat("x", limit), 2},
		{"very long, before the line", strings.Repeat("x", limit) + "\nNSpid:\t70\t2\n", 0},
		{"cut in the line", cut, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			put(t, tree.Root, "70/status", c.status)
			if got := tree.Namespaces(70); got != c.want {
				t.Errorf("Namespaces = %d, want %d", got, c.want)
			}
		})
	}
	unreadable(t, tree, "70/status")
	if got := tree.Namespaces(70); got != 0 {
		t.Errorf("unreadable status: %d, want 0", got)
	}
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	line := regexp.MustCompile(`(?m)^NSpid:(.*)$`).FindSubmatch(raw)
	if line == nil {
		t.Skip("this kernel has no process namespaces")
	}
	if got, want := System().Namespaces(os.Getpid()), len(strings.Fields(string(line[1]))); got != want {
		t.Errorf("this process: %d, want %d", got, want)
	}
}

func TestHasServer(t *testing.T) {
	server := []string{"/opt/vecnet", "local", "mcp", "--client", "agy"}
	// children writes the list of one thread; the first thread has the process's own id.
	children := func(t *testing.T, tree Tree, pid, thread int, pids string) {
		put(t, tree.Root, fmt.Sprintf("%d/task/%d/children", pid, thread), pids)
	}
	agy := func(t *testing.T) Tree {
		tree := fakeProc(t, 100, 1, "agy", "/x/agy", []string{"agy"})
		children(t, tree, 100, 100, "")
		return tree
	}
	for _, c := range []struct {
		name string
		want bool
		add  func(*testing.T, Tree)
	}{
		{"no child", false, func(*testing.T, Tree) {}},
		{"child", true, func(t *testing.T, tree Tree) {
			children(t, tree, 100, 100, "300 200 ") // 300 ended meanwhile
			addProc(t, tree, 200, 100, "vecnet", "/opt/vecnet", server)
		}},
		{"child of another thread", true, func(t *testing.T, tree Tree) {
			children(t, tree, 100, 107, "200 ")
			addProc(t, tree, 200, 100, "vecnet", "/opt/vecnet", server)
		}},
		{"below one shell", true, func(t *testing.T, tree Tree) {
			children(t, tree, 100, 100, "200 ")
			addProc(t, tree, 200, 100, "sh", "/bin/sh", []string{"sh", "-c", "vecnet local mcp --client agy; :"})
			children(t, tree, 200, 200, "201 ")
			addProc(t, tree, 201, 200, "vecnet", "/opt/vecnet", server)
		}},
		{"only the shell", false, func(t *testing.T, tree Tree) {
			children(t, tree, 100, 100, "200 ")
			addProc(t, tree, 200, 100, "sh", "/bin/sh", []string{"sh", "-c", "vecnet local mcp --client agy; :"})
			children(t, tree, 200, 200, "")
		}},
		{"three levels down", true, func(t *testing.T, tree Tree) {
			for pid := 200; pid < 202; pid++ {
				addProc(t, tree, pid, pid-1, "sh", "/bin/sh", []string{"sh"})
				children(t, tree, pid, pid, strconv.Itoa(pid+1))
			}
			children(t, tree, 100, 100, "200 ")
			addProc(t, tree, 202, 201, "vecnet", "/opt/vecnet", server)
		}},
		{"four levels down", false, func(t *testing.T, tree Tree) {
			for pid := 200; pid < 203; pid++ {
				addProc(t, tree, pid, pid-1, "sh", "/bin/sh", []string{"sh"})
				children(t, tree, pid, pid, strconv.Itoa(pid+1))
			}
			children(t, tree, 100, 100, "200 ")
			addProc(t, tree, 203, 202, "vecnet", "/opt/vecnet", server)
		}},
		{"the main hub's relay", false, func(t *testing.T, tree Tree) {
			children(t, tree, 100, 100, "200 ")
			addProc(t, tree, 200, 100, "vecnet", "/opt/vecnet", []string{"vecnet", "--net", "p", "mcp"})
			children(t, tree, 200, 200, "")
		}},
		{"below another agy", false, func(t *testing.T, tree Tree) {
			children(t, tree, 100, 100, "200 ")
			addProc(t, tree, 200, 100, "agy", "/x/agy", []string{"agy"})
			children(t, tree, 200, 200, "201 ")
			addProc(t, tree, 201, 200, "vecnet", "/opt/vecnet", server)
		}},
		{"a kernel without children files", true, func(t *testing.T, tree Tree) {
			if err := os.Remove(filepath.Join(tree.Root, "100/task/100/children")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			tree := agy(t)
			c.add(t, tree)
			if got := tree.HasServer(100); got != c.want {
				t.Errorf("%v, want %v", got, c.want)
			}
		})
	}
}

// A FIFO without a writer blocks an ordinary open for ever.
func TestReadsNeverBlock(t *testing.T) {
	tree := fakeProc(t, 100, 1, "claude", "/x/claude", []string{"claude"})
	put(t, tree.Root, "100/status", "NSpid:\t100\t2\n")
	put(t, tree.Root, "100/environ", "HOME=/h\x00")
	for _, name := range []string{"100/stat", "100/comm", "100/cmdline", "100/status", "100/environ"} {
		path := filepath.Join(tree.Root, name)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := unix.Mkfifo(path, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan string, 1)
	go func() {
		_, ok := tree.ID(100)
		_, err := tree.Launch(100, "claude")
		_, envOK := tree.Env(100, "HOME")
		done <- fmt.Sprint(ok, tree.Parent(100), tree.Client(100), err != nil, tree.Namespaces(100), envOK)
	}()
	select {
	case got := <-done:
		if want := fmt.Sprint(false, 0, "", true, 0, false); got != want {
			t.Errorf("ID, Parent, Client, Launch, Namespaces, Env: %s, want %s", got, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a read blocked on a FIFO")
	}
}

// The kernel has no limit on the arguments of a process.
func TestReadsAreLimited(t *testing.T) {
	tree := fakeProc(t, 100, 1, "claude", "/x/claude", []string{"claude"})
	path := filepath.Join(tree.Root, "100/cmdline")
	if err := os.Truncate(path, 256<<20); err != nil { // sparse
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	raw, err := read(path)
	runtime.ReadMemStats(&after)
	if len(raw) != 64<<10 || !errors.Is(err, errTooLong) {
		t.Errorf("%d bytes, %v; want 64 KiB and errTooLong", len(raw), err)
	}
	if n := after.TotalAlloc - before.TotalAlloc; n > 16<<20 {
		t.Errorf("allocated %d MiB for a file of 256 MiB", n>>20)
	}
}

func TestEnvReturnsOnlyNamedVariables(t *testing.T) {
	tree := fakeProc(t, 42, 1, "claude", "/x/claude", []string{"claude"})
	put(t, tree.Root, "42/environ", "HOME=/h\x00VECNET_LOCAL=0\x00API_TOKEN=x\x00VECNET_LOCAL=1\x00")
	got, ok := tree.Env(42, "HOME", "VECNET_LOCAL", "CLAUDE_CONFIG_DIR")
	if want := map[string]string{"HOME": "/h", "VECNET_LOCAL": "0"}; !ok || !maps.Equal(got, want) {
		t.Fatalf("got %v (%v), want %v (true)", got, ok, want)
	}
	if _, ok := tree.Env(43, "HOME"); ok {
		t.Fatal("a missing process must not look like an empty environment")
	}
	if _, ok := tree.Env(0, "HOME"); ok {
		t.Fatal("pid 0 must not succeed")
	}
	if _, ok := tree.Env(-1, "HOME"); ok {
		t.Fatal("negative pid must not succeed")
	}

	// Empty value first wins over a later non-empty entry, and values may contain '='.
	put(t, tree.Root, "42/environ", "CLAUDE_CONFIG_DIR=\x00CLAUDE_CONFIG_DIR=/later\x00HOME=/a=b\x00MALFORMED\x00")
	got, ok = tree.Env(42, "HOME", "CLAUDE_CONFIG_DIR")
	if want := map[string]string{"HOME": "/a=b", "CLAUDE_CONFIG_DIR": ""}; !ok || !maps.Equal(got, want) {
		t.Fatalf("duplicate empty / equals: got %v (%v), want %v", got, ok, want)
	}

	// An empty environ file is readable and returns an empty map.
	put(t, tree.Root, "42/environ", "")
	if got, ok := tree.Env(42, "HOME"); !ok || len(got) != 0 {
		t.Fatalf("empty environ: got %v (%v), want empty true", got, ok)
	}

	// An environ longer than the 64 KiB read limit fails closed so VECNET_LOCAL=0 behind the limit is never missed.
	put(t, tree.Root, "42/environ", "HOME=/h\x00PAD="+strings.Repeat("a", 64<<10)+"\x00VECNET_LOCAL=0\x00")
	if got, ok := tree.Env(42, "HOME", "VECNET_LOCAL"); ok || got != nil {
		t.Fatalf("over-limit environ: got %v (%v), want nil false", got, ok)
	}

	unreadable(t, tree, "42/environ")
	if got, ok := tree.Env(42, "HOME"); ok || got != nil {
		t.Fatalf("unreadable environ: got %v (%v), want nil false", got, ok)
	}
}

func TestEnvChecksFileOwner(t *testing.T) {
	tree := fakeProc(t, 42, 1, "agy", "/x/agy", []string{"agy"})
	put(t, tree.Root, "42/environ", "HOME=/h\x00")
	var st unix.Stat_t
	if err := unix.Stat(filepath.Join(tree.Root, "42/environ"), &st); err != nil {
		t.Fatal(err)
	}

	// Simulate another OS user's process (e.g. a hub running as root reading a
	// non-root user's environ) without needing root in tests.
	var checked []uint32
	other := tree
	other.sameOwner = func(uid uint32) bool {
		checked = append(checked, uid)
		return uid != st.Uid
	}
	if got, ok := other.Env(42, "HOME"); ok || got != nil {
		t.Fatalf("other user's environ: got %v (%v), want nil false", got, ok)
	}
	if !slices.Equal(checked, []uint32{st.Uid}) {
		t.Fatalf("owner check saw uids %v, want [%d]", checked, st.Uid)
	}

	// Ownership is checked on the open file descriptor, not by re-opening the path.
	same := tree
	same.sameOwner = func(uid uint32) bool {
		remove(t, tree, "42/environ")
		return uid == st.Uid
	}
	got, ok := same.Env(42, "HOME")
	if want := map[string]string{"HOME": "/h"}; !ok || !maps.Equal(got, want) {
		t.Fatalf("open-fd owner check: got %v (%v), want %v (true)", got, ok, want)
	}
}

func TestCandidates(t *testing.T) {
	const v = "/x/claude/versions/2.1.357"
	const vDoubleSlash = "/x/claude//versions/2.1.357"
	tree := fakeProc(t, 1, 0, "systemd", "/sbin/init", []string{"init"})
	addProc(t, tree, 101, 1, "claude", v, []string{"claude"})
	addProc(t, tree, 102, 1, "2.1.357", v, []string{v, "--agent-id", "a"})
	addProc(t, tree, 103, 1, "2.1.357", v, []string{"ugrep", "x"}) // Claude's executable, not Claude
	addProc(t, tree, 104, 1, "agy", "/x/agy", []string{"agy"})
	addProc(t, tree, 105, 1, "main", "/x/agy", []string{"agy"})
	addProc(t, tree, 106, 1, "codex", "/x/codex", []string{"codex"})
	addProc(t, tree, 107, 1, "pi", "/x/node", []string{"pi"})
	addProc(t, tree, 108, 1, "bash", "/bin/bash", []string{"claude"})
	addProc(t, tree, 109, 1, "2.1.357", vDoubleSlash, []string{"2.1.357"})
	addProc(t, tree, 110, 1, "2.1.357", vDoubleSlash, []string{"ugrep", "x"})
	put(t, tree.Root, "self/comm", "claude\n")
	put(t, tree.Root, "0/comm", "claude\n")

	got, err := tree.Candidates()
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(got, func(a, b Candidate) int { return a.PID - b.PID })
	want := []Candidate{
		{PID: 101, Client: localapi.ClientClaude},
		{PID: 102, Client: localapi.ClientClaude},
		{PID: 104, Client: localapi.ClientAgy},
		{PID: 105, Client: localapi.ClientAgy},
		{PID: 109, Client: localapi.ClientClaude},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Candidates = %+v, want %+v", got, want)
	}
	// Candidates must agree with Client on every process (including non-canonical paths).
	gotByPID := map[int]string{}
	for _, c := range got {
		gotByPID[c.PID] = c.Client
	}
	for _, pid := range []int{1, 101, 102, 103, 104, 105, 106, 107, 108, 109, 110} {
		wantClient := filterCandidate(tree.Client(pid))
		if gotByPID[pid] != wantClient {
			t.Errorf("pid %d: Candidates=%q, Client=%q", pid, gotByPID[pid], wantClient)
		}
	}

	if _, err := (Tree{Root: filepath.Join(t.TempDir(), "missing")}).Candidates(); err == nil {
		t.Error("missing proc root returned nil error")
	}
}

func TestWaitExit(t *testing.T) {
	tree := System()
	start := func(t *testing.T) (*exec.Cmd, ID) {
		t.Helper()
		child := exec.Command("sleep", "60")
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = child.Process.Kill()
			_ = child.Wait()
		})
		id, ok := tree.ID(child.Process.Pid)
		if !ok || !tree.Alive(id) {
			t.Fatalf("no identity for the child: %v", id)
		}
		return child, id
	}
	wait := func(ctx context.Context, id ID) <-chan error {
		done := make(chan error, 1)
		go func() { done <- tree.WaitExit(ctx, id) }()
		return done
	}
	// waiting gives the call time to block.
	waiting := func(t *testing.T, done <-chan error) {
		t.Helper()
		select {
		case err := <-done:
			t.Fatalf("returned %v while the child was running", err)
		case <-time.After(100 * time.Millisecond):
		}
	}

	t.Run("kill", func(t *testing.T) {
		child, id := start(t)
		done := wait(t.Context(), id)
		waiting(t, done)
		if err := child.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		// Nobody has waited for the child yet, so it still has a /proc entry.
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("still waiting 1 s after the kill")
		}
		if tree.Alive(id) {
			t.Error("alive after WaitExit")
		}
	})
	t.Run("cancel", func(t *testing.T) {
		_, id := start(t)
		ctx, cancel := context.WithCancel(t.Context())
		done := wait(ctx, id)
		waiting(t, done)
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("returned %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("still waiting after the cancel")
		}
	})
	t.Run("dead identity", func(t *testing.T) {
		child, id := start(t)
		earlier := id
		earlier.Start = "1"
		for _, dead := range []ID{earlier, {}} { // the pid now belongs to child; no process at all
			select {
			case err := <-wait(t.Context(), dead):
				if err != nil {
					t.Errorf("%v: %v", dead, err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("waiting for %v", dead)
			}
		}
		if err := child.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		_ = child.Wait()
		if err := tree.WaitExit(t.Context(), id); err != nil {
			t.Errorf("after the child was reaped: %v", err)
		}
	})
	// The descriptor can belong to a process that got the pid after the first check.
	t.Run("pid reused before the descriptor", func(t *testing.T) {
		child, _ := start(t)
		pid := child.Process.Pid
		fake := fakeProc(t, pid, 1, "claude", "/x/claude", []string{"claude"})
		id, _ := fake.ID(pid)
		recheck(t, func(int) { putStat(t, fake, pid, 1, "bash", "S", "9999") })
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		if err := fake.WaitExit(ctx, id); err != nil {
			t.Errorf("%v, want nil: that process is gone", err)
		}
	})
}

// Now has the unit and the origin of ID.Start.
func TestNow(t *testing.T) {
	tree := System()
	before := tree.Now()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	id, ok := tree.ID(cmd.Process.Pid)
	after := tree.Now()
	start, err := strconv.ParseInt(id.Start, 10, 64)
	if !ok || err != nil || start < before || start > after {
		t.Errorf("a process that starts between %d and %d has the start time %q", before, after, id.Start)
	}
	if n := (Tree{Clock: func() int64 { return 7 }}).Now(); n != 7 {
		t.Errorf("Now() = %d, want that of its clock", n)
	}
}
