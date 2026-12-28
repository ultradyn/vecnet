//go:build linux

package clientproc

import (
	"strings"
	"testing"
)

func TestLaunch(t *testing.T) {
	headless, teammate := Launch{Headless: true}, Launch{AgentID: "t", ParentSessionID: "s"}
	for _, c := range []struct {
		argv []string
		want Launch
	}{
		{[]string{"claude"}, Launch{}},
		{[]string{"claude", "-p", "x"}, headless},
		{[]string{"claude", "x", "--print"}, headless},
		{[]string{"claude", "--output-format=json"}, headless},
		{[]string{"claude", "--input-format", "stream-json"}, headless},
		{[]string{"claude", "explain -p"}, Launch{}},
		{[]string{"claude", "--", "-p"}, Launch{}},
		{[]string{"claude", "--prompt-suggestions"}, Launch{}},
		{[]string{"-p"}, Launch{}}, // the program's own name
		{[]string{"claude", "--agent-id", "t", "--parent-session-id", "s"}, teammate},
		{[]string{"claude", "--agent-id=t", "--parent-session-id=s", "--model", "x"}, teammate},
		{[]string{"claude", "--agent-id"}, Launch{}},
		{[]string{"claude", "--init-only"}, Launch{Unattended: true}},
		{[]string{"claude", "--sdk-url=x"}, Launch{Unattended: true}},
		{[]string{"claude", "--sdk-url", "x"}, Launch{Unattended: true}},
		{[]string{"claude", "--", "--init-only"}, Launch{}},
		{[]string{"claude", "acp"}, Launch{}},
		{[]string{"agy"}, Launch{}},
		{[]string{"agy", "-p", "x"}, headless},
		{[]string{"agy", "-print", "x"}, headless},
		{[]string{"agy", "--print=x"}, headless},
		{[]string{"agy", "--prompt", "x"}, headless},
		{[]string{"agy", "-prompt=x"}, headless},
		{[]string{"agy", "--p", "x"}, headless},
		{[]string{"agy", "--p=x"}, headless},
		{[]string{"agy", "--input-format", "stream-json", "--output-format", "stream-json"}, headless},
		{[]string{"agy", "--input-format=stream-json"}, headless},
		{[]string{"agy", "-input-format", "stream-json", "-output-format", "stream-json"}, headless},
		{[]string{"agy", "-input-format=stream-json", "-output-format=stream-json"}, headless},
		{[]string{"agy", "-input-format", "text"}, Launch{}},
		{[]string{"agy", "-output-format", "stream-json"}, Launch{}},
		{[]string{"agy", "acp"}, headless},
		{[]string{"agy", "--dangerously-skip-permissions", "acp"}, headless},
		{[]string{"agy", "-c", "acp"}, headless},
		{[]string{"agy", "--model", "m", "acp"}, headless},
		{[]string{"agy", "--model=m", "acp"}, headless},
		{[]string{"agy", "-i", "x", "acp"}, headless},
		{[]string{"agy", "--", "acp"}, headless},
		{[]string{"agy", "-i", "acp"}, Launch{}}, // a prompt
		{[]string{"agy", "--prompt-interactive", "acp"}, Launch{}},
		{[]string{"agy", "--model", "acp"}, Launch{}},
		{[]string{"agy", "-model", "acp"}, Launch{}},
		{[]string{"agy", "-r", "acp"}, Launch{}},
		{[]string{"agy", "--output-format", "json"}, Launch{}},
		{[]string{"agy", "--output-format", "stream-json"}, Launch{}},
		{[]string{"agy", "--input-format", "text"}, Launch{}},
		{[]string{"agy", "-i", "x"}, Launch{}},
		{[]string{"agy", "--prompt-interactive", "x"}, Launch{}},
		{[]string{"agy", "-i", "x", "--print-timeout", "5m"}, Launch{}},
		{[]string{"agy", "--", "-p"}, Launch{}},
		{[]string{"agy", "-i", "-p"}, Launch{}},
		{[]string{"agy", "--prompt-interactive", "--print"}, Launch{}},
		{[]string{"agy", "--model", "-p"}, Launch{}},
		{[]string{"agy", "--resume", "--print"}, Launch{}},
		{[]string{"agy", "--add-dir", "-p"}, Launch{}},
		{[]string{"agy", "--settings", "--input-format=stream-json"}, Launch{}},
		{[]string{"agy", "--input-format", "-p"}, Launch{}},
		{[]string{"agy", "server", "run"}, Launch{}},
		{[]string{"agy", "--agent-id", "t"}, Launch{}},
		{[]string{"agy", "--init-only"}, Launch{}},
	} {
		client := "claude"
		if c.argv[0] == "agy" {
			client = "agy"
		}
		got, err := fakeProc(t, 100, 1, client, "/x/"+client, c.argv).Launch(100, client)
		if err != nil || got != c.want {
			t.Errorf("%q: %+v, %v; want %+v", c.argv, got, err, c.want)
		}
	}
}

// Flags that were not read may say that this is a teammate, so that is an error.
func TestLaunchUnknown(t *testing.T) {
	tree := fakeProc(t, 100, 1, "claude", "/x/claude", []string{"claude", "-p", strings.Repeat("x", 70<<10), "--agent-id", "t"})
	if l, err := tree.Launch(100, "claude"); err == nil || !l.Headless {
		t.Errorf("arguments over 64 KiB: %+v, %v; want an error and what was read", l, err)
	}
	if _, err := tree.Launch(101, "claude"); err == nil {
		t.Error("no error for a missing process")
	}
	put(t, tree.Root, "100/cmdline", "claude\x00-p") // it wrote over the last NUL
	if l, err := tree.Launch(100, "claude"); err != nil || !l.Headless {
		t.Errorf("no NUL at the end: %+v, %v", l, err)
	}
	put(t, tree.Root, "100/cmdline", "claude\x00\x00\x00\x00") // it wrote its title over them
	if _, err := tree.Launch(100, "claude"); err == nil {
		t.Error("no error for overwritten arguments")
	}
	put(t, tree.Root, "100/cmdline", "claude\x00\x00") // one empty argument
	if l, err := tree.Launch(100, "claude"); err != nil || l != (Launch{}) {
		t.Errorf("an empty prompt: %+v, %v", l, err)
	}
	put(t, tree.Root, "100/cmdline", "") // a process that is ending
	if _, err := tree.Launch(100, "claude"); err == nil {
		t.Error("no error for a process without arguments")
	}
}
