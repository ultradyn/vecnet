package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/platform"
)

func TestHookInstallCaseFoldedProbeDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	a := &app{ctx: ctx}
	root := t.TempDir()
	const rel = ".codex/hooks.json"
	err := a.checkUntrackedCaseFolded(root, rel, filepath.Join(root, rel), "")
	if err == nil || !strings.Contains(err.Error(), "case-insensitive index probe failed: git timed out: context deadline exceeded") {
		t.Fatalf("case-folded probe deadline: %v", err)
	}
}

func TestParseEncodeRoundTrip(t *testing.T) {
	files, err := filepath.Glob("testdata/settings/*.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("fixtures=%v: %v", files, err)
	}
	for _, file := range files {
		t.Run(filepath.Base(file), func(t *testing.T) {
			src, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			src = bytes.ReplaceAll(src, []byte("\r\n"), []byte("\n"))
			node, err := parseJSONNode(src)
			if err != nil {
				t.Fatal(err)
			}
			if got := node.encode(detectIndent(src)); !bytes.Equal(got, src) {
				t.Fatalf("round trip:\n%s\nwant:\n%s", got, src)
			}
		})
	}
	for _, src := range []string{"{} {}", "{} junk", `{"a":1,}`, `{"a" 1}`, "[1,]"} {
		if _, err := parseJSONNode([]byte(src)); err == nil {
			t.Errorf("accepted %q", src)
		}
	}
	for _, src := range []string{"1e400", "1e400\n", "{}", "[]\n", "{\n  \"a\": 1.0,\n  \"b\": [\n    true,\n    null,\n    \"\\u00e9\"\n  ]\n}"} {
		node, err := parseJSONNode([]byte(src))
		if err != nil {
			t.Fatalf("parse %q: %v", src, err)
		}
		if got := string(node.encode(detectIndent([]byte(src)))); got != src {
			t.Errorf("got=%q want=%q", got, src)
		}
	}
}

func TestHookInstallRefusesTempBinary(t *testing.T) {
	root := filepath.VolumeName(os.TempDir()) + string(filepath.Separator)
	opt := filepath.Join(root, "opt")
	bin := platform.Exe("vecnet")
	temporary := filepath.Join(opt, "tmp")
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, temporary)
	}
	type binCase struct{ exe, want, warning string }
	cases := []binCase{
		{filepath.Join(temporary, "go-build123", "exe", bin), "vecnet", "temporary"},
		{filepath.Join(opt, "cache", "_npx", "0123456789abcdef", "node_modules", "vecnet", "native", bin), "vecnet", "temporary"},
		{filepath.Join(opt, "my_npx", bin), filepath.Join(opt, "my_npx", bin), ""},
		{filepath.Join(opt, "project", ".worktrees", "x", "bin", bin), filepath.Join(opt, "project", ".worktrees", "x", "bin", bin), "worktree"},
		{filepath.Join(opt, "project", ".claude", "worktrees", "x", bin), filepath.Join(opt, "project", ".claude", "worktrees", "x", bin), "worktree"},
		{filepath.Join(opt, "bin", bin), filepath.Join(opt, "bin", bin), ""},
		{filepath.Join(opt, "bin", "other"), "vecnet", ""},
		{filepath.Join(temporary+"-other", bin), filepath.Join(temporary+"-other", bin), ""},
	}
	if runtime.GOOS != "windows" {
		// The shared directory stays temporary for a process with its own TMPDIR.
		cases = append(cases, binCase{"/tmp/x1/vecnet", "vecnet", "temporary"}, binCase{"/private/tmp/x1/vecnet", "vecnet", "temporary"}, binCase{"/tmpfoo/vecnet", "/tmpfoo/vecnet", ""})
	}
	for _, tc := range cases {
		got, warning := defaultBin(tc.exe)
		if got != tc.want || (tc.warning == "" && warning != "") || (tc.warning != "" && !strings.Contains(warning, tc.warning)) {
			t.Errorf("defaultBin(%q)=(%q,%q), want (%q, %q)", tc.exe, got, warning, tc.want, tc.warning)
		}
	}
}

func TestInWorktreeRecognizesLinkedWorktree(t *testing.T) {
	root := t.TempDir()
	linked, checkout := filepath.Join(root, "linked"), filepath.Join(root, "checkout")
	for _, dir := range []string{filepath.Join(linked, "bin"), filepath.Join(checkout, ".git"), filepath.Join(checkout, "bin")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(linked, ".git"), []byte("gitdir: "+filepath.ToSlash(checkout)+"/.git/worktrees/linked\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for dir, want := range map[string]bool{linked: true, checkout: false} {
		exe := filepath.Join(dir, "bin", platform.Exe("vecnet"))
		if got := inWorktree(exe); got != want {
			t.Errorf("inWorktree(%q)=%t, want %t", exe, got, want)
		}
	}
}

func TestHookPathBelowResolvesSymlinks(t *testing.T) {
	root := t.TempDir()
	real, alias := filepath.Join(root, "real"), filepath.Join(root, "alias")
	if err := os.Mkdir(real, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	for _, tc := range []struct {
		path, dir string
		want      bool
	}{
		{filepath.Join(real, "x", "vecnet"), real, true},
		{filepath.Join(real, "x", "vecnet"), alias, true},
		{filepath.Join(alias, "x", "vecnet"), real, true},
		{real + "foo", real, false},
		{filepath.Join(root, "vecnet"), real, false},
	} {
		if got := hookPathBelow(tc.path, tc.dir); got != tc.want {
			t.Errorf("hookPathBelow(%q, %q)=%t, want %t", tc.path, tc.dir, got, tc.want)
		}
	}
}

// The shared temporary directory stays temporary for a process with another TMPDIR.
func TestHookInstallFromSharedTemporaryDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no shared temporary directory")
	}
	a, root, _ := localRegistryFixture(t)
	localPolicyTemporary(t)
	var errs bytes.Buffer
	a.stderr = &errs
	path := filepath.Join(root, "hooks.json")
	if err := a.cmdHookInstall([]string{"--client", "codex", "--settings", path, "--write"}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "/tmp/") || !strings.Contains(string(raw), `"vecnet hook --client codex`) || !strings.Contains(errs.String(), "executable is temporary") {
		t.Fatalf("hooks call a temporary copy: %s\n%s", raw, errs.String())
	}
}

func TestHookInstallCommandQuotesBinary(t *testing.T) {
	for _, tc := range []struct{ bin, want string }{
		{"/opt/bin/vecnet", "/opt/bin/vecnet hook --profile p --event user-prompt"},
		{"/opt/my tools/vecnet", "'/opt/my tools/vecnet' hook --profile p --event user-prompt"},
		{"/opt/it's/vecnet", "'/opt/it'\"'\"'s/vecnet' hook --profile p --event user-prompt"},
		{"$(unsafe)/vecnet", "'$(unsafe)/vecnet' hook --profile p --event user-prompt"},
	} {
		if got := hookCommand(tc.bin, "p", "user-prompt", false, ""); got != tc.want {
			t.Errorf("command=%q, want %q", got, tc.want)
		}
	}
	if got := hookCommand("vecnet", "q", "post-tool", true, ""); got != "vecnet hook --profile q --event post-tool --auto-ack" {
		t.Fatal(got)
	}
}

func TestOursHookArgumentBoundaries(t *testing.T) {
	for _, command := range []string{
		"vecnet hook --profile p-other --event user-prompt --as peer_other",
		"vecnet hook --profile p --event user-prompt-extra --auto-ack --auto-ack",
		"vecnet hook --profile p --event post-tool --as peer_other",
		"vecnet hook --profile p --event user-prompt --profile q",
		"vecnet hook --profile p --event user-prompt --event post-tool",
		"vecnet hook --profile p --event user-prompt --unsupported",
		"vecnet hook --profile p --event user-prompt --as",
		"vecnet hook --profile p --event user-prompt --auto-ack=false",
		"vecnet hook --profile p --event user-prompt --help",
		"vecnet hook --profile p --event user-prompt && foreign",
		"vecnet hook install --profile p --event user-prompt",
		"vecnet echo hook --profile p --event user-prompt",
		"vecnet hook --profile p --event 'user-prompt",
		"C2C_CONFIG=/foreign/vecnet hook --profile p --event user-prompt",
		"C2C_CONFIG='/foreign/vecnet' hook --profile p --event user-prompt",
		"X=1 vecnet hook --profile p --event user-prompt",
		"vecnet hook --profile=p --event user-prompt",
		"vecnet hook --profile p --event user-prompt --as peer_1",
		"vecnet --net p hook --profile p --event user-prompt",
		" vecnet hook --profile p --event user-prompt",
		"'vecnet' hook --profile p --event user-prompt",
		"'/opt/it's/vecnet' hook --profile p --event user-prompt",
		"/opt/bin/vn hook --profile p --event user-prompt",
		"vecnet hook --profile p --event post-tool",
		"vecnet hook --profile q --event user-prompt",
	} {
		raw, err := json.Marshal(hookHandler{Type: "command", Command: command})
		if err != nil {
			t.Fatal(err)
		}
		handler, err := parseJSONNode(raw)
		if err != nil {
			t.Fatal(err)
		}
		if oursHook(handler, "vecnet", "p", "user-prompt") {
			t.Errorf("claimed foreign or invalid command: %q", command)
		}
	}
}

func TestOursHookExactForms(t *testing.T) {
	for _, tc := range []struct{ bin, command string }{
		{"vecnet", "vecnet hook --profile p --event user-prompt"},
		{"vecnet", "vecnet hook --profile p --event user-prompt --auto-ack"},
		{"vecnet", "/usr/local/bin/vecnet hook --profile p --event user-prompt"},
		{"vecnet", "/opt/vecnet.exe hook --profile p --event user-prompt"},
		{"vecnet", "'/opt/my tools/vecnet' hook --profile p --event user-prompt"},
		{"/opt/it's tools/vn", "'/opt/it'\"'\"'s tools/vn' hook --profile p --event user-prompt --auto-ack"},
		{"/opt/bin/vn", "/opt/bin/vn hook --profile p --event user-prompt"},
		{"vecnet", hookCommand("/opt/$(x);'\"/vecnet", "p", "user-prompt", true, "")},
	} {
		raw, err := json.Marshal(hookHandler{Type: "command", Command: tc.command})
		if err != nil {
			t.Fatal(err)
		}
		handler, err := parseJSONNode(raw)
		if err != nil {
			t.Fatal(err)
		}
		if !oursHook(handler, tc.bin, "p", "user-prompt") {
			t.Errorf("did not recognise exact form %q (bin %q)", tc.command, tc.bin)
		}
	}
}

func TestCodexContextLimitCoversCaps(t *testing.T) {
	if hookCodexContextLimit < 3*hookMaxUnits || hookCodexContextLimit < hookPipeAtomicBytes {
		t.Fatalf("Codex context limit %d does not cover UTF-8 cap %d or pipe cap %d", hookCodexContextLimit, 3*hookMaxUnits, hookPipeAtomicBytes)
	}
}

func TestMergeHookSettingsMatchesClaudeEvents(t *testing.T) {
	for _, fixture := range []string{"nohooks.json", "mixed.json", "tabs.json"} {
		t.Run(fixture, func(t *testing.T) {
			src, err := os.ReadFile(filepath.Join("testdata", "settings", fixture))
			if err != nil {
				t.Fatal(err)
			}
			for _, mcp := range []string{"", "vecnet-p"} {
				want, wantChanged, wantErr := mergeHookSettings(src, "vecnet", "p", true, mcp)
				got, changed, err := mergeHooks(src, "vecnet", "p", true, mcp, claudeHookEvents)
				if wantErr != nil || err != nil {
					t.Fatalf("merge errors: %v %v", wantErr, err)
				}
				if !bytes.Equal(got, want) || changed != wantChanged {
					t.Fatalf("Claude delegation differs:\n%s\nwant:\n%s", got, want)
				}
				if bytes.Contains(got, []byte("additionalContextLimit")) {
					t.Fatal("Claude gained additionalContextLimit")
				}
				if mcp != "" && !bytes.Contains(got, []byte(" --auto-ack --mcp vecnet-p")) {
					t.Fatalf("MCP suffix missing: %s", got)
				}
			}
		})
	}
}
