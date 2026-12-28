//go:build linux

package cli

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func init() {
	// When `go test` runs inside an agy session (agy -> bash -> go -> cli.test),
	// that outer agy sits within three ancestors of the test binary. Exclude it
	// so unit tests never inspect the outer session's /proc state.
	if p := agyHookProc(); p.PID != 0 {
		agyIgnorePID = p.PID
	}
}

// agyNameSelf makes this test binary identify as the agy process, so the
// sh -c → test-binary launch chain stands in for agy → sh -c → vecnet.
func agyNameSelf(t *testing.T) {
	t.Helper()
	old := agyProcNames
	names := append([]string{filepath.Base(os.Args[0])}, old...)
	agyProcNames = names
	t.Cleanup(func() { agyProcNames = old })
}

// fakeProc is one entry of a fake /proc tree: its parent pid, comm value
// and exe symlink target ("" for none). environ never exists.
type fakeProc struct {
	ppid int
	comm string
	exe  string
}

// fakeProcTree redirects the agy ancestor walk to a throwaway tree.
func fakeProcTree(t *testing.T, procs map[int]fakeProc) {
	t.Helper()
	root := t.TempDir()
	for pid, p := range procs {
		dir := filepath.Join(root, strconv.Itoa(pid))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		stat := fmt.Sprintf("%d (%s) S %d 1 1 0 -1 4194304 1 1 1 0", pid, p.comm, p.ppid)
		if err := os.WriteFile(filepath.Join(dir, "stat"), []byte(stat+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "comm"), []byte(p.comm+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if p.exe != "" {
			if err := os.Symlink(p.exe, filepath.Join(dir, "exe")); err != nil {
				t.Fatal(err)
			}
		}
	}
	old := agyProcFS
	oldIgnore := agyIgnorePID
	agyProcFS = root
	agyIgnorePID = 0
	t.Cleanup(func() {
		agyProcFS = old
		agyIgnorePID = oldIgnore
	})
}

// The agy process is found by name, not by a fixed ancestor depth: bash
// execs the hook in place (agy is the parent), dash keeps an sh parent
// (agy is the grandparent), and anything deeper or unnamed is not agy.
func TestAgyHookProcWalksNamedAncestors(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the agy ancestor walk reads Linux /proc")
	}
	agyBin := filepath.Join(t.TempDir(), "agy")
	if err := os.WriteFile(agyBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Run("dash-style sh then agy", func(t *testing.T) {
		fakeProcTree(t, map[int]fakeProc{
			99: {ppid: 98, comm: "sh", exe: "/usr/bin/dash"},
			98: {ppid: 97, comm: "agy", exe: agyBin},
			97: {ppid: 1, comm: "zsh", exe: "/usr/bin/zsh"},
		})
		if p := agyProcAt(99); p.PID != 98 {
			t.Fatalf("walk found %+v, want the agy pid 98", p)
		}
	})
	t.Run("bash-style agy directly", func(t *testing.T) {
		fakeProcTree(t, map[int]fakeProc{
			98: {ppid: 97, comm: "agy", exe: agyBin},
			97: {ppid: 1, comm: "zsh", exe: "/usr/bin/zsh"},
		})
		if p := agyProcAt(98); p.PID != 98 {
			t.Fatalf("walk found %+v, want the agy pid 98", p)
		}
	})
	t.Run("exe basename only", func(t *testing.T) {
		// A renamed comm must still match through the exe basename.
		fakeProcTree(t, map[int]fakeProc{
			99: {ppid: 98, comm: "sh", exe: "/usr/bin/dash"},
			98: {ppid: 97, comm: "agy-wrapped", exe: agyBin},
		})
		if p := agyProcAt(99); p.PID != 98 {
			t.Fatalf("walk found %+v, want the agy pid 98", p)
		}
	})
	t.Run("exe replaced while running", func(t *testing.T) {
		// Upgrading agy in place appends " (deleted)" to /proc/<pid>/exe.
		fakeProcTree(t, map[int]fakeProc{
			99: {ppid: 98, comm: "sh", exe: "/usr/bin/dash"},
			98: {ppid: 97, comm: "MainThread", exe: agyBin + " (deleted)"},
		})
		if p := agyProcAt(99); p.PID != 98 {
			t.Fatalf("walk found %+v, want the agy pid 98", p)
		}
	})
	t.Run("no agy ancestor", func(t *testing.T) {
		fakeProcTree(t, map[int]fakeProc{
			99: {ppid: 98, comm: "sh", exe: "/usr/bin/dash"},
			98: {ppid: 97, comm: "bash", exe: "/usr/bin/bash"},
			97: {ppid: 1, comm: "zsh", exe: "/usr/bin/zsh"},
		})
		if p := agyProcAt(99); p != (hookProc{}) {
			t.Fatalf("walk matched %+v, want the zero proc", p)
		}
	})
	t.Run("past three ancestors", func(t *testing.T) {
		fakeProcTree(t, map[int]fakeProc{
			99: {ppid: 98, comm: "sh", exe: "/usr/bin/dash"},
			98: {ppid: 97, comm: "bash", exe: "/usr/bin/bash"},
			97: {ppid: 96, comm: "zsh", exe: "/usr/bin/zsh"},
			96: {ppid: 1, comm: "agy", exe: agyBin},
		})
		if p := agyProcAt(99); p != (hookProc{}) {
			t.Fatalf("walk reached past three ancestors: %+v", p)
		}
	})
	if agyProcAt(0).PID != 0 || agyProcAt(1).PID != 0 {
		t.Fatal("a non-process pid must give the zero proc")
	}
}

// The agy process identity is an ancestor found by name: under sh -c this
// test binary stands in for agy, and a reused or unknown pid never matches.
func TestAgyHookProcAncestorUnderSh(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the agy ancestor lookup reads Linux /proc")
	}
	agyNameSelf(t)
	var out bytes.Buffer
	cmd := agyChild(t, "proc", nil, "", "")
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("proc child: %v", err)
	}
	var pid int
	var start, host string
	if _, err := fmt.Sscanf(out.String(), "%d %s %s", &pid, &start, &host); err != nil {
		t.Fatalf("proc child output=%q: %v", out.String(), err)
	}
	self, _ := os.Hostname()
	if pid != os.Getpid() || start != procStart(os.Getpid()) || host != self {
		t.Fatalf("ancestor=(%d,%q,%q), want this test binary (%d,%q,%q)", pid, start, host, os.Getpid(), procStart(os.Getpid()), self)
	}
	if (hookProc{PID: 0}).same(hookProc{PID: 0}) {
		t.Fatal("zero proc must never match")
	}
}

// holdPresenceLock creates <dir>/presence/<conv>.lock and optionally acquires
// an exclusive or shared flock on it for the duration of t.
func holdPresenceLock(t *testing.T, dir, conv string, flockOp int) *os.File {
	t.Helper()
	pdir := filepath.Join(dir, "presence")
	if err := os.MkdirAll(pdir, 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(pdir, conv+".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	if flockOp != 0 {
		if err := syscall.Flock(int(f.Fd()), flockOp|syscall.LOCK_NB); err != nil {
			t.Fatalf("flock %s: %v", conv, err)
		}
	}
	return f
}

// On Linux, agy holds an exclusive flock on presence/<conv>.lock for the
// conversation on screen (including right after /clear before the next prompt,
// and for -p and stream-json runs). A hook for any other conversation (a
// pending vecnet_wait waking an old cleared/forked conversation, or a /btw
// side question) must neither bind nor claim.
func TestHookAgyHiddenConversationRealLocks(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("presence-lock hidden detection reads Linux /proc")
	}

	t.Run("after clear before next prompt old wake is ignored", func(t *testing.T) {
		env, path, polls := agyHub(t)
		seedSession(t, path, func(*hookState) {})
		dir := t.TempDir()
		oldConv := "11111111-1111-1111-1111-111111111111"
		newConv := "22222222-2222-2222-2222-222222222222"

		// Step 1: old conversation is on screen and binds the profile.
		oldLock := holdPresenceLock(t, dir, oldConv, syscall.LOCK_EX)
		out, _ := agyRun(t, env, agyRootStdin("PreInvocation", oldConv, oldConv, 0, "warm"), "--profile p --event pre-invocation")
		if ctx := agyContextOf(t, out); !strings.Contains(ctx, "turn one") {
			t.Fatalf("visible old conv missed turn one: %q", ctx)
		}

		// Step 2: /clear releases old lock and locks the new conversation BEFORE
		// the user types the next prompt.
		oldLock.Close()
		holdPresenceLock(t, dir, newConv, syscall.LOCK_EX)

		// Step 3: pending vecnet_wait wakes oldConv (looks like a turn start,
		// and then mid-turn). Must stay silent and leave turn two unclaimed.
		pollsBefore := polls.Load()
		for _, inv := range []int{0, 1} {
			out, errs := agyRun(t, env, agyRootStdin("PreInvocation", oldConv, oldConv, inv, "GO_WAIT"), "--profile p --event pre-invocation")
			if out != "{}\n" || errs != "" {
				t.Fatalf("hidden old conv (inv=%d) out=%q errs=%q", inv, out, errs)
			}
		}
		if polls.Load() != pollsBefore {
			t.Fatalf("hidden old conv polled the hub (%d -> %d)", pollsBefore, polls.Load())
		}

		// Step 4: user prompts in newConv -> rebinds and receives turn two.
		out, _ = agyRun(t, env, agyRootStdin("PreInvocation", newConv, newConv, 0, "after clear"), "--profile p --event pre-invocation")
		if ctx := agyContextOf(t, out); !strings.Contains(ctx, "turn two") {
			t.Fatalf("visible new conv missed turn two: %q", ctx)
		}
		if s := readHookState(t, path); s.Session != newConv {
			t.Fatalf("binding = %q, want %q", s.Session, newConv)
		}
	})

	t.Run("after clear and prompt old wake and btw cannot steal binding or claim", func(t *testing.T) {
		env, path, polls := agyHub(t)
		seedSession(t, path, func(*hookState) {})
		dir := t.TempDir()
		oldConv := "33333333-3333-3333-3333-333333333333"
		newConv := "44444444-4444-4444-4444-444444444444"
		btwConv := "55555555-5555-5555-5555-555555555555"

		holdPresenceLock(t, dir, newConv, syscall.LOCK_EX)
		out, _ := agyRun(t, env, agyRootStdin("PreInvocation", newConv, newConv, 0, "after clear"), "--profile p --event pre-invocation")
		if ctx := agyContextOf(t, out); !strings.Contains(ctx, "turn one") {
			t.Fatalf("newConv missed turn one: %q", ctx)
		}

		pollsBefore := polls.Load()
		// Old cleared conversation wakes with turn-start payload.
		out, errs := agyRun(t, env, agyRootStdin("PreInvocation", oldConv, oldConv, 0, "GO_WAIT"), "--profile p --event pre-invocation")
		if out != "{}\n" || errs != "" {
			t.Fatalf("hidden oldConv out=%q errs=%q", out, errs)
		}
		// /btw side question runs with its own conversationId == rootConversationId.
		out, errs = agyRun(t, env, agyRootStdin("PreInvocation", btwConv, btwConv, 0, "aside question"), "--profile p --event pre-invocation")
		if out != "{}\n" || errs != "" {
			t.Fatalf("btw conv out=%q errs=%q", out, errs)
		}
		if polls.Load() != pollsBefore {
			t.Fatalf("hidden runs polled the hub (%d -> %d)", pollsBefore, polls.Load())
		}
		if s := readHookState(t, path); s.Session != newConv {
			t.Fatalf("binding stolen: got %q, want %q", s.Session, newConv)
		}
		// Next prompt in visible newConv still gets turn two.
		out, _ = agyRun(t, env, agyRootStdin("PreInvocation", newConv, newConv, 0, "next prompt"), "--profile p --event pre-invocation")
		if ctx := agyContextOf(t, out); !strings.Contains(ctx, "turn two") {
			t.Fatalf("newConv missed turn two after hidden runs: %q", ctx)
		}
	})

	t.Run("unlocked or shared-locked presence file of another process does not hide", func(t *testing.T) {
		env, path, _ := agyHub(t)
		seedSession(t, path, func(*hookState) {})
		dir := t.TempDir()
		// Open another conversation's presence file without LOCK_EX, and another
		// with shared LOCK_SH: neither is an exclusive presence lock held by us.
		holdPresenceLock(t, dir, "other-unlocked", 0)
		holdPresenceLock(t, dir, "other-shared", syscall.LOCK_SH)
		out, _ := agyRun(t, env, agyRootStdin("PreInvocation", "acp-conv", "acp-conv", 0, "acp prompt"), "--profile p --event pre-invocation")
		if ctx := agyContextOf(t, out); !strings.Contains(ctx, "turn one") {
			t.Fatalf("unheld presence file hid conversation: %q", ctx)
		}
	})

	t.Run("shared agy server holding locks of several conversations", func(t *testing.T) {
		env, path, polls := agyHub(t)
		seedSession(t, path, func(*hookState) {})
		dir := t.TempDir()
		convA := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
		convB := "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
		hidden := "cccccccc-cccc-cccc-cccc-cccccccccccc"

		holdPresenceLock(t, dir, convA, syscall.LOCK_EX)
		holdPresenceLock(t, dir, convB, syscall.LOCK_EX)

		// Both locked conversations are visible (neither is hidden by the other).
		out, _ := agyRun(t, env, agyRootStdin("PreInvocation", convB, convB, 0, "from B"), "--profile p --event pre-invocation")
		if ctx := agyContextOf(t, out); !strings.Contains(ctx, "turn one") {
			t.Fatalf("locked convB on shared server was hidden: %q", ctx)
		}
		// A third conversation not among the held locks is hidden.
		pollsBefore := polls.Load()
		out, errs := agyRun(t, env, agyRootStdin("PreInvocation", hidden, hidden, 0, "stale wait"), "--profile p --event pre-invocation")
		if out != "{}\n" || errs != "" || polls.Load() != pollsBefore {
			t.Fatalf("unlocked conv on shared server was not hidden: out=%q errs=%q", out, errs)
		}
		// convA (also locked) is not hidden either (moves binding in same proc).
		out, _ = agyRun(t, env, agyRootStdin("PreInvocation", convA, convA, 0, "from A"), "--profile p --event pre-invocation")
		if ctx := agyContextOf(t, out); !strings.Contains(ctx, "turn two") {
			t.Fatalf("locked convA on shared server was hidden: %q", ctx)
		}
	})
}

func TestAgyHiddenInProcCases(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("presence-lock hidden detection reads Linux /proc")
	}
	const (
		data  = "/h/.gemini/antigravity-cli"
		plain = "pos:\t0\nflags:\t02100002\nmnt_id:\t28\nino:\t13\n"
		held  = plain + "lock:\t1: FLOCK  ADVISORY  WRITE 100 fc:06:13 0 EOF\n"
	)
	type fdSpec struct{ target, info string }
	setup := func(t *testing.T, pids map[int][]fdSpec) string {
		t.Helper()
		root := t.TempDir()
		for pid, fds := range pids {
			fdDir := filepath.Join(root, strconv.Itoa(pid), "fd")
			infoDir := filepath.Join(root, strconv.Itoa(pid), "fdinfo")
			if err := os.MkdirAll(fdDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(infoDir, 0o755); err != nil {
				t.Fatal(err)
			}
			for i, f := range fds {
				num := strconv.Itoa(i + 3)
				if err := os.Symlink(f.target, filepath.Join(fdDir, num)); err != nil {
					t.Fatal(err)
				}
				if f.info != "" {
					if err := os.WriteFile(filepath.Join(infoDir, num), []byte(f.info), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
		return root
	}

	for _, tc := range []struct {
		name string
		fds  []fdSpec
		conv string
		want bool
	}{
		{"visible match (TUI/-p/stream-json)", []fdSpec{{data + "/presence/c1.lock", held}}, "c1", false},
		{"other locked (cleared/forked/btw)", []fdSpec{{data + "/presence/c2.lock", held}}, "c1", true},
		{"no presence fds (agy acp)", []fdSpec{{"/dev/pts/1", plain}, {"socket:[7]", plain}}, "c1", false},
		{"open without flock (another process's file)", []fdSpec{{data + "/presence/c2.lock", plain}}, "c1", false},
		{"shared flock READ ignored", []fdSpec{{data + "/presence/c2.lock", strings.Replace(held, "WRITE", "READ ", 1)}}, "c1", false},
		{"POSIX lock ignored", []fdSpec{{data + "/presence/c2.lock", strings.Replace(held, "FLOCK", "POSIX", 1)}}, "c1", false},
		{"missing fdinfo ignored", []fdSpec{{data + "/presence/c2.lock", ""}}, "c1", false},
		{"deleted lock ignored", []fdSpec{{data + "/presence/c2.lock (deleted)", held}}, "c1", false},
		{"wrong directory ignored", []fdSpec{{data + "/other/c2.lock", held}}, "c1", false},
		{"wrong suffix ignored", []fdSpec{{data + "/presence/c2.txt", held}}, "c1", false},
		{"empty id ignored", []fdSpec{{data + "/presence/.lock", held}}, "c1", false},
		{"shared server multiple locks matches second", []fdSpec{{data + "/presence/c1.lock", held}, {data + "/presence/c2.lock", held}}, "c2", false},
		{"shared server multiple locks hides third", []fdSpec{{data + "/presence/c1.lock", held}, {data + "/presence/c2.lock", held}}, "c3", true},
		{"duplicate fd for same lock", []fdSpec{{data + "/presence/c1.lock", held}, {data + "/presence/c1.lock", held}}, "c1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := setup(t, map[int][]fdSpec{100: tc.fds})
			if got := agyHiddenIn(root, 100, tc.conv); got != tc.want {
				t.Fatalf("agyHiddenIn(%q) = %v, want %v", tc.conv, got, tc.want)
			}
		})
	}

	t.Run("two agy processes isolated", func(t *testing.T) {
		root := setup(t, map[int][]fdSpec{
			100: {{data + "/presence/c1.lock", held}},
			200: {{data + "/presence/c2.lock", held}},
		})
		if agyHiddenIn(root, 100, "c1") || agyHiddenIn(root, 200, "c2") {
			t.Fatal("each process's own visible conversation must not be hidden")
		}
		if !agyHiddenIn(root, 100, "c2") || !agyHiddenIn(root, 200, "c1") {
			t.Fatal("each process must treat the other conversation as hidden")
		}
	})

	t.Run("reused fd between readlink and fdinfo is ignored", func(t *testing.T) {
		root := setup(t, map[int][]fdSpec{
			100: {{data + "/presence/c2.lock", held}},
		})
		old := agyBeforeRecheck
		agyBeforeRecheck = func(pid int, fd string) {
			link := filepath.Join(root, strconv.Itoa(pid), "fd", fd)
			_ = os.Remove(link)
			_ = os.Symlink("/tmp/other.file", link)
		}
		t.Cleanup(func() { agyBeforeRecheck = old })
		if agyHiddenIn(root, 100, "c1") {
			t.Fatal("reused fd must not mark conversation hidden")
		}
	})

	if agyHiddenIn("/nonexistent-proc", 100, "c1") || agyHiddenIn(t.TempDir(), 0, "c1") {
		t.Fatal("unknown pid or unreadable /proc must not be hidden")
	}
}

func TestAgyHeadlessInProc(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("cmdline inspection reads Linux /proc")
	}
	writeCmdline := func(t *testing.T, raw string) string {
		t.Helper()
		root := t.TempDir()
		dir := filepath.Join(root, "100")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cmdline"), []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
		return root
	}
	for _, tc := range []struct {
		name string
		raw  string
		want bool
	}{
		{"interactive", "agy\x00", false},
		{"print flag", "agy\x00-p\x00hello\x00", true},
		{"print flag without trailing NUL", "agy\x00-p", true},
		{"stream-json", "agy\x00--input-format\x00stream-json\x00--output-format\x00stream-json\x00", true},
		{"acp subcommand", "agy\x00acp\x00", true},
		{"oversized prompt after -p", "agy\x00-p\x00" + strings.Repeat("x", 70<<10) + "\x00", true},
		{"overwritten process title", "agy\x00\x00\x00\x00", false},
		{"empty cmdline", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := writeCmdline(t, tc.raw)
			if got := agyHeadlessIn(root, 100); got != tc.want {
				t.Fatalf("agyHeadlessIn = %v, want %v", got, tc.want)
			}
		})
	}
	if agyHeadlessIn("/nonexistent-proc", 100) || agyHeadlessIn(t.TempDir(), 0) {
		t.Fatal("missing process must not report headless")
	}
	// Verify procCmdline reads the real Linux /proc/<pid>/cmdline.
	if args, ok := procCmdline("/proc", os.Getpid()); !ok || len(args) == 0 || args[0] == "" {
		t.Fatalf("procCmdline(self) = %q, %v", args, ok)
	}
}
