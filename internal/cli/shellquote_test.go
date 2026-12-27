package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/envelope"
)

// shellOSProduct is the system whose shells vecnet writes commands for, read before
// TestMain changes shellOS.
var shellOSProduct = shellOS

func setShellOS(t *testing.T, goos string) {
	t.Helper()
	previous := shellOS
	shellOS = goos
	t.Cleanup(func() { shellOS = previous })
}

func TestCommandsAreForTheShellsOfThisSystem(t *testing.T) {
	if shellOSProduct != runtime.GOOS {
		t.Fatalf("commands are for %s on %s", shellOSProduct, runtime.GOOS)
	}
}

// shellQuoteCases are the words for cmd.exe and PowerShell; an empty one is a refusal.
var shellQuoteCases = map[string]string{
	"p":                             `p`,
	"launcher/test":                 `launcher/test`,
	"e1.5":                          `e1.5`,
	"msg_01-a:b":                    `msg_01-a:b`,
	"007":                           `007`,
	`C:\Users\me\node.exe`:          `C:\Users\me\node.exe`,
	`C:\Users\me\`:                  `C:\Users\me\`,
	`C:\Program Files\nodejs\n.exe`: `"C:\Program Files\nodejs\n.exe"`,
	"it's":                          `"it's"`,
	"a(g),h;i=j @k #l ~*?":          `"a(g),h;i=j @k #l ~*?"`,
	"größe":                         `"größe"`,
	"a\u2018b":                      "\"a\u2018b\"",
	"-a.b":                          `"-a.b"`, // PowerShell makes two words of the bare one
	"-":                             `"-"`,
	`C:\Program Files\`:             "",
	`-a\`:                           "",
	`a"b`:                           "",
	"50%":                           "",
	"now!":                          "",
	"$HOME":                         "",
	"a`b":                           "",
	"a&b":                           "", // cmd.exe reads these behind npm's vecnet.cmd
	"a|b":                           "",
	"a<b":                           "",
	"a>b":                           "",
	"a ^b":                          "",
	"a\u201cb":                      "", // PowerShell takes these for double quotes
	"a\u201db":                      "",
	"a\u201eb":                      "",
	"":                              "", // PowerShell leaves it out
	"a\nb":                          "",
	"a\x7fb":                        "",
}

func TestShellQuoteForWindows(t *testing.T) {
	for value, want := range shellQuoteCases {
		if got, ok := shellQuoteFor("windows", value); got != want || ok != (want != "") {
			t.Errorf("%q: %s %t, want %s", value, got, ok, want)
		}
	}
}

func TestShellQuoteForPOSIX(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		for value, want := range map[string]string{
			"p": `'p'`, "": `''`, "it's": `'it'"'"'s'`, "$HOME": `'$HOME'`, `a"b%c!d` + "`\\": `'a"b%c!d` + "`\\'", "-a b": `'-a b'`, "a\u201cb": "'a\u201cb'",
			"a\nb": "", "a\x00b": "", "a\x7fb": "",
		} {
			if got, ok := shellQuoteFor(goos, value); got != want || ok != (want != "") {
				t.Errorf("%s: %q: %s %t, want %s", goos, value, got, ok, want)
			}
		}
	}
}

// A value that cannot be quoted for both shells of Windows must not leave a hole in
// the command, or take the whole hint away.
func TestPrintedCommandsOnWindows(t *testing.T) {
	setShellOS(t, "windows")
	node := filepath.Join(t.TempDir(), "with a space", "node")
	odd := filepath.Join(t.TempDir(), "a$b & c", "node")
	for _, path := range []string{node, odd} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	hint := func(net string, print func(*app)) string {
		var errs bytes.Buffer
		print(&app{net: net, stderr: &errs, getenv: func(string) string { return "" }})
		return errs.String()
	}
	lost := func(key string) func(*app) {
		return func(a *app) { a.lostSend = &envelope.SendRequest{IdempotencyKey: key}; a.noteLostSend() }
	}
	rotated := func(id string) func(*app) {
		return func(a *app) { a.stderr.Write([]byte(a.rotateAgain(id))) }
	}
	for name, tc := range map[string]struct{ got, want string }{
		"send":                  {hint("p", lost("my key")), "run the same command with --net p --idempotency-key \"my key\"\n"},
		"send, odd key":         {hint("p", lost("50%")), "run the same command with --net p; pass the original --idempotency-key\n"},
		"send, only an odd key": {hint("", lost("50%")), "run the same command; pass the original --idempotency-key\n"},
		"send, odd profile":     {hint("a$b", lost("k")), "run the same command with --idempotency-key k; pass the original --net selection\n"},
		"send, no such key":     {hint("p", lost("a\nb")), ""},
		"next page":             {hint("my hub", func(a *app) { a.noteNextPage("more", "inbox --since", "e1.5") }), "more: vecnet --net \"my hub\" inbox --since e1.5\n"},
		"next page, odd":        {hint("p", func(a *app) { a.noteNextPage("more", "inbox --since", "e$1") }), "more: vecnet --net p inbox --since ID; for ID put e$1 in the quotes of your shell\n"},
		"next page, and":        {hint("p", func(a *app) { a.noteNextPage("more", "inbox --since", "e&1") }), "more: vecnet --net p inbox --since ID; for ID put e&1 in the quotes of your shell\n"},
		"recovery, odd":         {hint("a&b", func(a *app) { a.noteLostAgentSubmit("req_1", &netError{err: errors.New("lost")}) }), "--request-id req_1; pass the original --net selection\n"},
		"rotate":                {hint("p", rotated("prn_1")), "`vecnet --net p principal rotate prn_1` makes another one"},
		"rotate, odd":           {hint("p", rotated("prn$1")), "`vecnet --net p principal rotate PRINCIPAL` makes another one; for PRINCIPAL put prn$1 in the quotes of your shell"},
		"recovery":              {hint("my hub", func(a *app) { a.noteLostAgentSubmit("req_1", &netError{err: errors.New("lost")}) }), "recover with `vecnet --net \"my hub\" agent status req_1` or the same agent add with --net \"my hub\" --request-id req_1\n"},
		"install":               {launcherInstallCommand(launcherManaged{Profile: "launcher/test", Node: node, SourceDefault: true, PublicBinDefault: true}, true), "vecnet --net launcher/test launcher install --write --start --node \"" + node + "\""},
		"install, odd":          {launcherInstallCommand(launcherManaged{Profile: "p", Node: odd, SourceDefault: true, PublicBinDefault: true}, false), "vecnet --net p launcher install --write --node NODE (for NODE put " + odd + " in the quotes of your shell)"},
	} {
		if !strings.HasSuffix(tc.got, tc.want) || tc.want == "" && tc.got != "" {
			t.Errorf("%s: %q, want %q", name, tc.got, tc.want)
		}
	}
}
