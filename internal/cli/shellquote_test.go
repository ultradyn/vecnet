package cli

import (
	"bytes"
	"encoding/json"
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
		"again, odd flags": {hint("p", func(a *app) {
			command, missing := a.nextCommand("peer invite", "peer_1", "PEER", opts{vals: map[string][]string{"ttl": {"5%"}, "profile": {"a$b"}}}, "ttl", "profile")
			a.stderr.Write([]byte(command + missing))
		}), "`vecnet --net p peer invite peer_1`; pass the original --ttl; pass the original --profile"},
		"recovery":     {hint("my hub", func(a *app) { a.noteLostAgentSubmit("req_1", &netError{err: errors.New("lost")}) }), "recover with `vecnet --net \"my hub\" agent status req_1` or the same agent add with --net \"my hub\" --request-id req_1\n"},
		"install":      {launcherInstallCommand(launcherManaged{Profile: "launcher/test", Node: node, SourceDefault: true, PublicBinDefault: true}, true), "vecnet --net launcher/test launcher install --write --start --node \"" + node + "\""},
		"install, odd": {launcherInstallCommand(launcherManaged{Profile: "p", Node: odd, SourceDefault: true, PublicBinDefault: true}, false), "vecnet --net p launcher install --write --node NODE (for NODE put " + odd + " in the quotes of your shell)"},
	} {
		if !strings.HasSuffix(tc.got, tc.want) || tc.want == "" && tc.got != "" {
			t.Errorf("%s: %q, want %q", name, tc.got, tc.want)
		}
	}
}

// pathCommandCases are the paths of the commands about hooks and Codex, with what stands
// in the command and behind it. In a POSIX shell a word that needs no quotes has none.
var pathCommandCases = []struct{ name, goos, dir string }{
	{"linux", "linux", "plain"},
	{"linux space", "linux", "a b"},
	{"linux dollar", "linux", "a$b"},
	{"linux joiner", "linux", "\u0647\u200c\u0647-\U0001F469\u200d\U0001F4BB"},
	{"linux soft hyphen", "linux", "a\u00adb"},
	{"darwin", "darwin", "plain"},
	{"windows", "windows", "plain"},
	{"windows space", "windows", "a b"},
	{"windows joiner", "windows", "a\u200db"},
	{"windows dollar", "windows", "a$b"}, // No quotes keep it from both shells.
}

func TestCommandsAboutHooksAndCodexAreForTheShellsOfTheSystem(t *testing.T) {
	for _, tc := range pathCommandCases {
		t.Run(tc.name, func(t *testing.T) {
			if runtime.GOOS == "windows" && tc.goos != "windows" {
				t.Skip("a path of Windows always has quotes in a POSIX shell")
			}
			setShellOS(t, tc.goos)
			// word is path in a command; note stands behind the command, when name is there
			// in its place.
			word := func(path, name string) (word, note string) {
				switch {
				case tc.goos == "windows" && strings.Contains(path, "$"):
					return name, " (for " + name + " put " + path + " in the quotes of your shell)"
				case !strings.ContainsAny(path, " $~=\u00ad\u200c\u200d"): // A temporary directory of Windows can hold a ~.
					return path, ""
				case tc.goos == "windows":
					return `"` + path + `"`, ""
				}
				return "'" + path + "'", ""
			}
			want := func(what, got, want string) {
				t.Helper()
				if !strings.Contains(got, want) {
					t.Errorf("%s: %q, want %q in it", what, got, want)
				}
			}
			a, root, _ := localRegistryFixture(t)
			dir := filepath.Join(root, tc.dir)
			if err := cliFixtureMkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "hooks.json")
			file, note := word(path, "FILE")
			a.getenv = func(k string) string { // The backups are below the home directory.
				if k == "HOME" {
					return dir
				}
				return ""
			}
			said := hookRollbackRun(t, a, "--bin", "vecnet", "--settings", path, "--write")
			backups := hookBackups(t, a.getenv("HOME"))
			if len(backups) != 1 {
				t.Fatalf("backups %q", backups)
			}
			backup, backupNote := word(backups[0], "BACKUP")
			want("rollback", said, "; rollback: vecnet hook install --client codex --settings "+file+" --rollback "+backup+" --write"+note+backupNote+"\n")
			want("install again", codexHookInstallCommand(path)+"\n", "vecnet hook install --client codex --settings "+file+" --write"+note+"\n")
			want("audit", hookRepairAdvice("p", path, hookInstallState{})+"\n", "`vecnet hook install --profile p --write --settings "+file+"`"+note+"\n")

			home := filepath.Join(dir, "gone")
			codexHome, note := word(home, "DIR")
			config := filepath.Join(root, "config.toml")
			hint := codexRowHint(codexBinding{ThreadID: bindT1, CodexHome: home, ConfigPath: config}, config, filepath.Join(root, "bindings.json"))
			want("clear a binding", hint+"\n", "remove the binding with `vecnet codex unbind --thread "+bindT1+" --codex-home "+codexHome+"`"+note+"\n")

			var errs bytes.Buffer
			a.stderr = &errs
			bin, conf := filepath.Join(dir, "vecnet"), filepath.Join(dir, "v.toml")
			program, note := word(bin, "VECNET")
			setting, confNote := word("VECNET_CONFIG="+conf, "SETTING")
			dashes := `"--"` // PowerShell takes a bare one away from a script such as npm's claude.ps1.
			if tc.goos != "windows" {
				setting, _ = word(conf, "")
				setting, dashes = "VECNET_CONFIG="+setting, "--"
			}
			a.printMCPRegistration([]string{"mcp", "add", "--scope", "local", "vecnet-p", "--env", "VECNET_CONFIG=" + conf, "--", bin, "--net", "p", "mcp"})
			want("MCP registration", errs.String(), ": claude mcp add --scope local vecnet-p --env "+setting+" "+dashes+" "+program+" --net p mcp"+confNote+note+"\n")
		})
	}
}

// A terminal obeys some characters, puts others in another order and shows U+FFFD for
// what is not UTF-8. A command does not hold those, and the note does not pretend to
// show the path as it is.
func TestPrintedCommandsHideNothing(t *testing.T) {
	const refused = "\x00\t\n\x1b\x1f\x7f\u0080\u009b\u009f\u2028\u2029" +
		"\u061c\u200e\u200f\u202a\u202b\u202c\u202d\u202e\u2066\u2067\u2068\u2069"
	paths := map[string]string{"/a/b\xffc": "/a/b\ufffdc", "/a/b\xc2": "/a/b\ufffd"}
	for _, r := range refused {
		paths["/a/b"+string(r)+"c"] = "/a/b c"
	}
	for _, goos := range []string{"linux", "windows"} {
		setShellOS(t, goos)
		for path, shown := range paths {
			word, note := pathWord(path, "FILE")
			if want := " (for FILE put the original, which has characters that are not shown here: " + shown + ")"; word != "FILE" || note != want {
				t.Errorf("%s: %q: %q %q, want FILE and %q", goos, path, word, note, want)
			}
			a := &app{net: path, getenv: func(string) string { return "" }}
			command, missing := a.nextCommand("peer invite", path, "PEER", opts{vals: map[string][]string{"profile": {path}}}, "profile")
			if want := "; for PEER put the original, which has characters that are not shown here: " + shown + "; pass the original --net selection; pass the original --profile"; command != "`vecnet peer invite PEER`" || missing != want {
				t.Errorf("%s: %q: %q %q, want %q", goos, path, command, missing, want)
			}
		}
	}
}

// What a terminal shows as nothing belongs to names in some scripts and to emoji. In the
// quotes it is copied with the rest.
func TestPrintedCommandsKeepJoiners(t *testing.T) {
	for _, r := range "\u00ad\u200b\u200c\u200d\u2060\u206a\ufeff\U000e0061" {
		value := "a" + string(r) + "b"
		for goos, quoted := range map[string]string{"linux": hookShellWord(value), "windows": `"` + value + `"`} {
			setShellOS(t, goos)
			if word, note := pathWord(value, "FILE"); word != quoted || note != "" {
				t.Errorf("%s: %q: %q %q, want %q", goos, value, word, note, quoted)
			}
			one, _ := shellQuote("e1")
			var errs bytes.Buffer
			a := &app{net: value, as: value, stderr: &errs, getenv: func(string) string { return "" }}
			a.noteNextPage("more", "inbox --since", "e1")
			if want := "more: vecnet --net " + quoted + " --as " + quoted + " inbox --since " + one + "\n"; errs.String() != want {
				t.Errorf("%s: %q, want %q", goos, errs.String(), want)
			}
			a.as = ""
			command, missing := a.nextCommand("peer invite", value, "PEER", opts{vals: map[string][]string{"profile": {value}}}, "profile")
			if want := "`vecnet --net " + quoted + " peer invite " + quoted + " --profile " + quoted + "`"; command != want || missing != "" {
				t.Errorf("%s: %q %q, want %q", goos, command, missing, want)
			}
		}
	}
	// A word that is refused for something else says that it holds more than is shown.
	setShellOS(t, "windows")
	if word, note := pathWord("a\u200db$c", "FILE"); word != "FILE" || note != " (for FILE put the original, which has characters that are not shown here: a b$c)" {
		t.Errorf("%q %q", word, note)
	}
}

func TestCodexInboxCommandIsForTheShellsOfTheSystem(t *testing.T) {
	for _, tc := range []struct{ goos, profile, want string }{
		{"linux", "p", "`vecnet --net p inbox`"},
		{"linux", "my hub", "`vecnet --net 'my hub' inbox`"},
		{"windows", "p", "`vecnet --net p inbox`"},
		{"windows", "my hub", "`vecnet --net \"my hub\" inbox`"},
		{"windows", "a$b", "`vecnet --net PROFILE inbox` (for PROFILE put a$b in the quotes of your shell)"},
	} {
		t.Run(tc.goos+" "+tc.profile, func(t *testing.T) {
			setShellOS(t, tc.goos)
			f := newBindFixture(t)
			if err := saveConfig(f.env["VECNET_CONFIG"], Config{Profiles: map[string]Profile{tc.profile: {Hub: f.hub, Secret: "vn_peer_test"}}}); err != nil {
				t.Fatal(err)
			}
			f.env["VECNET_PROFILE"] = tc.profile
			f.ok("bind", "--thread", bindT1)
			writeSetupStatus(t, f)
			raw, err := os.ReadFile(f.path + ".status.json")
			if err != nil {
				t.Fatal(err)
			}
			raw = bytes.Replace(raw, []byte(`"state":"ready"`), []byte(`"state":"ready","set_aside":["dly_1"]`), 1)
			if err := cliFixtureWriteFile(f.path+".status.json", raw, 0600); err != nil {
				t.Fatal(err)
			}
			var report codexSetupReport
			if err := json.Unmarshal([]byte(f.ok("--json", "status", "--thread", bindT1)), &report); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(report.Reason, "if it was this one, with "+tc.want+"): dly_1") {
				t.Errorf("status: %q, want %s", report.Reason, tc.want)
			}
			pending := f.path + "." + bindValue[string](t, f.entries()[0], "generation") + ".pending"
			if err := cliFixtureWriteFile(pending, []byte("{}"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(f.home); err != nil {
				t.Fatal(err)
			}
			f.rejected("check it yourself with "+tc.want+"\n", "unbind", "--thread", bindT1)
		})
	}
}
