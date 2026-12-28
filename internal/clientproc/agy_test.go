//go:build linux

package clientproc

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestAgyConversation(t *testing.T) {
	const (
		data  = "/h/.gemini/antigravity-cli"
		flags = "pos:\t0\nflags:\t02100002\nmnt_id:\t28\nino:\t13\n"
		held  = flags + "lock:\t1: FLOCK  ADVISORY  WRITE 100 fc:06:13 0 EOF\n"
	)
	type fd struct{ target, info string }
	for _, c := range []struct {
		name string
		fds  []fd
		want string
	}{
		{"held", []fd{{"/dev/pts/1", flags}, {data + "/presence/a-1.lock", held}, {"socket:[7]", flags}}, "a-1"},
		{"no descriptor", nil, ""},
		{"open but not locked", []fd{{data + "/presence/a-1.lock", flags}}, ""},
		{"held after one that is not", []fd{{data + "/presence/a-1.lock", flags}, {data + "/presence/b-2.lock", held}}, "b-2"},
		{"shared lock", []fd{{data + "/presence/a-1.lock", strings.Replace(held, "WRITE", "READ ", 1)}}, ""},
		{"another kind of lock", []fd{{data + "/presence/a-1.lock", strings.Replace(held, "FLOCK", "POSIX", 1)}}, ""},
		{"no fdinfo", []fd{{data + "/presence/a-1.lock", ""}}, ""},
		{"lock elsewhere", []fd{{data + "/other/a-1.lock", held}}, ""},
		{"another file", []fd{{data + "/presence/a-1.txt", held}}, ""},
		{"no id", []fd{{data + "/presence/.lock", held}}, ""},
		{"same lock twice", []fd{{data + "/presence/a-1.lock", held}, {data + "/presence/a-1.lock", held}}, "a-1"},
		{"two conversations", []fd{{data + "/presence/a-1.lock", held}, {data + "/presence/b-2.lock", held}}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			tree := fakeProc(t, 100, 1, "agy", "/x/agy", []string{"agy"})
			for n, f := range c.fds {
				link(t, tree.Root, fmt.Sprintf("100/fd/%d", n), f.target)
				if f.info != "" {
					put(t, tree.Root, fmt.Sprintf("100/fdinfo/%d", n), f.info)
				}
			}
			dir := ""
			if c.want != "" {
				dir = data
			}
			id, dataDir, ok := tree.AgyConversation(100)
			if id != c.want || dataDir != dir || ok != (c.want != "") {
				t.Errorf("%q, %q, %v; want %q, %q", id, dataDir, ok, c.want, dir)
			}
		})
	}
}

// A descriptor can be closed, and its number used again, between the reads of its
// two files.
func TestAgyConversationReusedDescriptor(t *testing.T) {
	const lock = "/h/.gemini/antigravity-cli/presence/a-1.lock"
	tree := fakeProc(t, 100, 1, "agy", "/x/agy", []string{"agy"})
	link(t, tree.Root, "100/fd/9", lock)
	put(t, tree.Root, "100/fdinfo/9", "lock:\t1: FLOCK  ADVISORY  WRITE 100 fc:06:13 0 EOF\n")
	recheck(t, func(int) { link(t, tree.Root, "100/fd/9", "/h/another.lock") })
	if id, _, ok := tree.AgyConversation(100); ok {
		t.Errorf("found %q by the lock on another file", id)
	}
}

// The other cases copy the kernel's text by hand; this one reads it.
func TestAgyConversationRealLock(t *testing.T) {
	data, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	put(t, data, "presence/a-1.lock", "")
	f, err := os.OpenFile(filepath.Join(data, "presence/a-1.lock"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if id, _, ok := System().AgyConversation(os.Getpid()); ok {
		t.Fatalf("found %q before the lock was taken", id)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if id, dir, ok := System().AgyConversation(os.Getpid()); !ok || id != "a-1" || dir != data {
		t.Errorf("%q, %q, %v; want a-1, %q", id, dir, ok, data)
	}
}
