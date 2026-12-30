package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/cli"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/testhub"
)

var (
	notifyIDRE = regexp.MustCompile(`ntf_[0-9A-HJKMNP-TV-Z]+`)
	whsecRE    = regexp.MustCompile(`whsec_[A-Za-z0-9+/=_-]+`)
	groupIDRE  = regexp.MustCompile(`grp_[0-9A-HJKMNP-TV-Z]+`)
	msgIDRE    = regexp.MustCompile(`msg_[0-9A-HJKMNP-TV-Z]+`)
	thrIDRE    = regexp.MustCompile(`thr_[0-9A-HJKMNP-TV-Z]+`)
	noticeIDRE = regexp.MustCompile(`ntc_[0-9A-HJKMNP-TV-Z]+`)
	peerIDRE   = regexp.MustCompile(`peer_[0-9A-HJKMNP-TV-Z]+`)
	peerSecRE  = regexp.MustCompile(`vn_peer_[A-Za-z0-9_-]+`)
	enrolTokRE = regexp.MustCompile(`vn_enrol_[A-Za-z0-9_-]+`)
	linkCodeRE = regexp.MustCompile(`[A-Z0-9]{4}-[A-Z0-9]{4}-[A-Z0-9]{4}`)
)

// Every command that creates or prints an id or secret exits 1 when stdout
// cannot be written (in both text and --json modes), explains on stderr that
// the hub already did the work with the relevant id and next step, and never
// leaks a secret to stderr.
func TestUnwrittenOutputExitsOneAndExplainsWorkDone(t *testing.T) {
	forms := []struct {
		name string
		flag string
	}{
		{"text", ""},
		{"json", "--json"},
	}

	runFull := func(u *user, form string, args ...string) (int, string, string) {
		var disk fullDisk
		var errb bytes.Buffer
		all := args
		if form != "" {
			all = append([]string{form}, args...)
		}
		code := cli.Run(all, strings.NewReader(""), &disk, &errb, u.getenv)
		return code, disk.refused.String(), errb.String()
	}

	t.Run("notify set", func(t *testing.T) {
		for _, f := range forms {
			t.Run(f.name, func(t *testing.T) {
				env := testhub.Start(t)
				op := profileUser(t, env.URL, env.OperatorSecret)
				u := "https://example.com/hook-" + f.name
				code, refused, errs := runFull(op, f.flag, "notify", "set", "--url", u, "--filter", "all")
				if code != 1 {
					t.Fatalf("exit = %d, want 1 (refused=%q stderr=%q)", code, refused, errs)
				}
				id := notifyIDRE.FindString(refused)
				sec := whsecRE.FindString(refused)
				if id == "" || sec == "" {
					t.Fatalf("refused stdout missing id or whsec: %q", refused)
				}
				if want := "vecnet: notification routes were set (" + id + "), but the output could not be written: no space left on device; run the same command again to print their signing secrets\n"; errs != want {
					t.Errorf("stderr = %q, want %q", errs, want)
				}
				if strings.Contains(errs, sec) || whsecRE.MatchString(errs) {
					t.Errorf("stderr leaked signing secret: %q", errs)
				}
				// Running the same command again prints the same route id and whsec.
				again := op.mustRun("notify", "set", "--url", u, "--filter", "all")
				if !strings.Contains(again, id) || !strings.Contains(again, sec) {
					t.Fatalf("re-running notify set gave %q, want same id %s and secret", again, id)
				}

				// --clear also exits 1 on unwritable stdout.
				code, _, errs = runFull(op, f.flag, "notify", "set", "--clear")
				if code != 1 {
					t.Fatalf("notify set --clear exit = %d, want 1 (stderr=%q)", code, errs)
				}
				wantAll(t, "stderr", errs, "cleared", "no space left on device")
			})
		}
	})

	t.Run("groups create", func(t *testing.T) {
		for _, f := range forms {
			t.Run(f.name, func(t *testing.T) {
				env := testhub.Start(t)
				peerA, secA := env.NewPeer("session", "alice")
				peerB, _ := env.NewPeer("session", "bob")
				u := profileUser(t, env.URL, secA)
				code, refused, errs := runFull(u, f.flag, "groups", "create", peerA, peerB)
				if code != 1 {
					t.Fatalf("exit = %d, want 1 (refused=%q stderr=%q)", code, refused, errs)
				}
				gid := groupIDRE.FindString(refused)
				if gid == "" {
					t.Fatalf("refused stdout missing group id: %q", refused)
				}
				wantAll(t, "stderr", errs, gid, "no space left on device", "do not create it again")
				if list := u.mustRun("groups", "list"); !strings.Contains(list, gid) {
					t.Fatalf("group %s not found in groups list: %q", gid, list)
				}
			})
		}
	})

	t.Run("send and reply", func(t *testing.T) {
		for _, f := range forms {
			t.Run(f.name, func(t *testing.T) {
				env := testhub.Start(t)
				_, secA := env.NewPeer("session", "alice")
				peerB, _ := env.NewPeer("session", "bob")
				u := profileUser(t, env.URL, secA)

				code, refused, errs := runFull(u, f.flag, "send", "--wake", peerB, "hello world")
				if code != 1 {
					t.Fatalf("send exit = %d, want 1 (refused=%q stderr=%q)", code, refused, errs)
				}
				mid := msgIDRE.FindString(refused)
				tid := thrIDRE.FindString(refused)
				if mid == "" || tid == "" {
					t.Fatalf("refused send stdout missing ids: %q", refused)
				}
				wantAll(t, "stderr", errs, mid, tid, "no space left on device", "do not send it again")

				code, refused, errs = runFull(u, f.flag, "reply", "--thread", tid, "--wake", mid, "reply body")
				if code != 1 {
					t.Fatalf("reply exit = %d, want 1 (refused=%q stderr=%q)", code, refused, errs)
				}
				rmid := msgIDRE.FindString(refused)
				if rmid == "" {
					t.Fatalf("refused reply stdout missing message id: %q", refused)
				}
				wantAll(t, "stderr", errs, rmid, tid, "no space left on device", "do not send it again")
			})
		}
	})

	t.Run("react", func(t *testing.T) {
		for _, f := range forms {
			t.Run(f.name, func(t *testing.T) {
				env := testhub.Start(t)
				_, secA := env.NewPeer("session", "alice")
				peerB, secB := env.NewPeer("session", "bob")
				uA := profileUser(t, env.URL, secA)
				uB := profileUser(t, env.URL, secB)
				sentOut := uA.mustRun("send", "--wake", peerB, "hi")
				mid := msgIDRE.FindString(sentOut)
				if mid == "" {
					t.Fatalf("send output missing msg id: %q", sentOut)
				}

				code, refused, errs := runFull(uB, f.flag, "react", mid, "eyes")
				if code != 1 {
					t.Fatalf("react exit = %d, want 1 (refused=%q stderr=%q)", code, refused, errs)
				}
				wantAll(t, "stderr", errs, mid, "no space left on device", "do not")

				code, refused, errs = runFull(uB, f.flag, "react", "--remove", mid, "eyes")
				if code != 1 {
					t.Fatalf("react --remove exit = %d, want 1 (refused=%q stderr=%q)", code, refused, errs)
				}
				wantAll(t, "stderr", errs, mid, "removed", "no space left on device")
			})
		}
	})

	t.Run("notice post", func(t *testing.T) {
		for _, f := range forms {
			t.Run(f.name, func(t *testing.T) {
				env := testhub.Start(t)
				op := profileUser(t, env.URL, env.OperatorSecret)
				code, refused, errs := runFull(op, f.flag, "notice", "post", "--kind", "maintenance", "--message", "planned work")
				if code != 1 {
					t.Fatalf("notice post exit = %d, want 1 (refused=%q stderr=%q)", code, refused, errs)
				}
				nid := noticeIDRE.FindString(refused)
				if nid == "" {
					t.Fatalf("refused notice stdout missing id: %q", refused)
				}
				wantAll(t, "stderr", errs, nid, "no space left on device", "do not post it again")
			})
		}
	})

	t.Run("enrol", func(t *testing.T) {
		for _, f := range forms {
			t.Run(f.name, func(t *testing.T) {
				env := testhub.Start(t)
				prn, _ := env.NewPrincipal("p")
				peerID, tok, err := env.Hub.AddPeer(context.Background(), "session", "new-agent", prn)
				if err != nil {
					t.Fatal(err)
				}
				dir := t.TempDir()
				cfg := filepath.Join(dir, "config.toml")
				envMap := map[string]string{
					"VECNET_CONFIG":              cfg,
					"VECNET_ALLOW_INSECURE_HTTP": "1",
				}
				getenv := func(k string) string { return envMap[k] }
				var disk fullDisk
				var errb bytes.Buffer
				args := []string{"enrol", "--hub", env.URL, "--token", tok, "--profile", "enrolled1", "--allow-insecure-http"}
				if f.flag != "" {
					args = append([]string{f.flag}, args...)
				}
				code := cli.Run(args, strings.NewReader(""), &disk, &errb, getenv)
				errs := errb.String()
				if code != 1 {
					t.Fatalf("enrol exit = %d, want 1 (refused=%q stderr=%q)", code, disk.refused.String(), errs)
				}
				wantAll(t, "stderr", errs, peerID, "saved", "enrolled1", "no space left on device", "do not enrol again")
				if peerSecRE.MatchString(errs) {
					t.Errorf("stderr leaked peer secret: %q", errs)
				}
				// Verify the credentials were genuinely saved and work.
				rawCfg, err := os.ReadFile(cfg)
				if err != nil || !strings.Contains(string(rawCfg), "enrolled1") {
					t.Fatalf("config not saved: %v", err)
				}
				var whoOut, whoErr bytes.Buffer
				if wcode := cli.Run([]string{"--net", "enrolled1", "whoami"}, strings.NewReader(""), &whoOut, &whoErr, getenv); wcode != 0 || !strings.Contains(whoOut.String(), peerID) {
					t.Fatalf("whoami with saved credentials: exit=%d out=%q err=%q", wcode, whoOut.String(), whoErr.String())
				}
			})
		}
	})

	t.Run("agent add and status", func(t *testing.T) {
		for _, f := range forms {
			t.Run(f.name, func(t *testing.T) {
				env := testhub.Start(t)
				op := profileUser(t, env.URL, env.OperatorSecret)

				// 1. agent add with HumanOutput (session kind prints one-time enrol invite).
				reqSession := "req-unwritten-sess-" + f.name
				code, refused, errs := runFull(op, f.flag, "agent", "add", "--kind", "session", "--name", "Scout-"+f.name, "--request-id", reqSession)
				if code != 1 {
					t.Fatalf("agent add (session) exit = %d, want 1 (refused=%q stderr=%q)", code, refused, errs)
				}
				wantAll(t, "stderr", errs, reqSession, "no space left on device", "do not add it again", "agent status",
					"; its one-time token is lost unless the output holds all of it; ", " issues a new one, and one in the output then no longer works")
				if enrolTokRE.MatchString(errs) {
					t.Errorf("stderr leaked enrol token: %q", errs)
				}

				// 2. agent add replay (HumanOutput == "", exercises writeAgentLines on stdout).
				code, refused, errs = runFull(op, f.flag, "agent", "add", "--kind", "session", "--name", "Scout-"+f.name, "--request-id", reqSession)
				if code != 1 {
					t.Fatalf("agent add (replay) exit = %d, want 1 (refused=%q stderr=%q)", code, refused, errs)
				}
				pid := peerIDRE.FindString(refused)
				if pid == "" {
					t.Fatalf("refused agent replay stdout missing peer_id: %q", refused)
				}
				wantAll(t, "stderr", errs, pid, reqSession, "no space left on device")

				// 3. agent status (HumanOutput == "", exercises writeAgentLines on stdout).
				code, refused, errs = runFull(op, f.flag, "agent", "status", reqSession)
				if code != 1 {
					t.Fatalf("agent status exit = %d, want 1 (refused=%q stderr=%q)", code, refused, errs)
				}
				wantAll(t, "stderr", errs, reqSession, "no space left on device")

				// 4. agent add grokbot with guided link (issues a one-time link code).
				reqGrok := "req-unwritten-grok-" + f.name
				keyFile := filepath.Join(t.TempDir(), "key")
				if err := os.WriteFile(keyFile, []byte("crsr_secretkey\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				code, refused, errs = runFull(op, f.flag, "agent", "add", "--kind", "grokbot", "--name", "Grok-"+f.name,
					"--url", "https://api2.cursor.sh/automations/webhook/aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
					"--key-file", keyFile, "--connector-name", "vecnet-grok-"+f.name, "--request-id", reqGrok)
				if code != 1 {
					t.Fatalf("agent add (grokbot) exit = %d, want 1 (refused=%q stderr=%q)", code, refused, errs)
				}
				wantAll(t, "stderr", errs, reqGrok, "no space left on device", "do not add it again",
					"; the link code is lost unless the output holds all of it; ", " issues a new one, and one in the output can still be used until "+envelope.FormatTime(env.Now.Now().Add(10*time.Minute)))
				if link := linkCodeRE.FindString(refused); link != "" && strings.Contains(errs, link) {
					t.Errorf("stderr leaked link code %s: %q", link, errs)
				}
				if strings.Contains(errs, "crsr_secretkey") {
					t.Errorf("stderr leaked webhook key: %q", errs)
				}

				// 5. agent add dot (HumanOutput holds a one-time OAuth link code, not an invite).
				reqDot := "req-unwritten-dot-" + f.name
				code, refused, errs = runFull(op, f.flag, "agent", "add", "--kind", "dot", "--name", "Dot-"+f.name, "--request-id", reqDot)
				if code != 1 {
					t.Fatalf("agent add (dot) exit = %d, want 1 (refused=%q stderr=%q)", code, refused, errs)
				}
				dotID := peerIDRE.FindString(errs)
				if dotID == "" {
					t.Fatalf("agent add (dot) stderr missing peer_id: %q", errs)
				}
				wantAll(t, "stderr", errs, dotID, reqDot, "no space left on device", "do not add it again", "; the link code is lost unless the output holds all of it; ", " issues a new one, and one in the output can still be used until it expires")
				if strings.Contains(errs, "invitation") || strings.Contains(errs, "peer invite") {
					t.Errorf("agent add (dot) stderr wrongly mentions invitation/peer invite: %q", errs)
				}
				if link := linkCodeRE.FindString(refused); link == "" {
					t.Fatalf("agent add (dot) refused stdout missing link code: %q", refused)
				} else if strings.Contains(errs, link) || linkCodeRE.MatchString(errs) {
					t.Errorf("agent add (dot) stderr leaked link code: %q", errs)
				}
				cmds := backtickVecnetCommands(errs)
				var linkCmd []string
				for _, cmd := range cmds {
					args := parseShellWords(t, cmd)
					if len(args) >= 3 && (args[len(args)-3] == "peer" || args[len(args)-3] == "agent") && args[len(args)-2] == "link" {
						linkCmd = args[1:]
					}
				}
				if len(linkCmd) == 0 {
					t.Fatalf("agent add (dot) stderr missing link command: %q", errs)
				}
				lcode, lout, lerr := op.run(linkCmd...)
				if lcode != 0 || !linkCodeRE.MatchString(lout) {
					t.Fatalf("running printed link command %q: exit=%d out=%q err=%q", linkCmd, lcode, lout, lerr)
				}
			})
		}
	})
}

func backtickVecnetCommands(s string) []string {
	var out []string
	for {
		i := strings.IndexByte(s, '`')
		if i < 0 {
			break
		}
		s = s[i+1:]
		j := strings.IndexByte(s, '`')
		if j < 0 {
			break
		}
		cmd := s[:j]
		s = s[j+1:]
		if strings.HasPrefix(cmd, "vecnet ") || cmd == "vecnet" {
			out = append(out, cmd)
		}
	}
	return out
}

// parseShellWords splits a single-quoted/double-quoted POSIX command line into argv.
func parseShellWords(t *testing.T, cmd string) []string {
	t.Helper()
	var words []string
	var cur strings.Builder
	inWord := false
	for i := 0; i < len(cmd); {
		c := cmd[i]
		switch {
		case c == ' ' || c == '\t':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
			i++
		case c == '\'':
			inWord = true
			i++
			end := strings.IndexByte(cmd[i:], '\'')
			if end < 0 {
				t.Fatalf("unterminated single quote in %q", cmd)
			}
			cur.WriteString(cmd[i : i+end])
			i += end + 1
		case c == '"':
			inWord = true
			i++
			end := strings.IndexByte(cmd[i:], '"')
			if end < 0 {
				t.Fatalf("unterminated double quote in %q", cmd)
			}
			cur.WriteString(cmd[i : i+end])
			i += end + 1
		default:
			inWord = true
			cur.WriteByte(c)
			i++
		}
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words
}

// Every command printed by agentAddWriteErr carries the active profile
// selection and POSIX shell quoting, so copying it into a shell without
// VECNET_PROFILE set works as printed.
func TestAgentAddWriteErrCommandsWorkAsPrinted(t *testing.T) {
	env := testhub.Start(t)
	_, otherSec := env.NewPeer("session", "other")
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	profileName := "op's"
	cfgBody := "[profiles.other]\nhub = \"" + env.URL + "\"\nsecret = \"" + otherSec + "\"\n\n" +
		"[profiles.\"op's\"]\nhub = \"" + env.URL + "\"\nsecret = \"" + env.OperatorSecret + "\"\n"
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
		t.Fatal(err)
	}
	baseEnv := map[string]string{
		"VECNET_CONFIG":              cfgPath,
		"VECNET_ALLOW_INSECURE_HTTP": "1",
		"VECNET_HOME":                dir,
	}
	getenv := func(k string) string { return baseEnv[k] }

	keyFile := filepath.Join(dir, "key")
	if err := os.WriteFile(keyFile, []byte("crsr_secretkey\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	runCopy := func(t *testing.T, cmd string, envFn func(string) string) string {
		t.Helper()
		argv := parseShellWords(t, cmd)
		if len(argv) < 2 || argv[0] != "vecnet" {
			t.Fatalf("unexpected printed command %q -> %v", cmd, argv)
		}
		var out, errb bytes.Buffer
		if code := cli.Run(argv[1:], strings.NewReader(""), &out, &errb, envFn); code != 0 {
			t.Fatalf("printed command %q failed: exit=%d out=%q err=%q", cmd, code, out.String(), errb.String())
		}
		return out.String()
	}

	wantNetFlag := "--net 'op'\"'\"'s'"
	cases := []struct {
		name     string
		kind     string
		extra    []string
		wantSub  []string // expected subcommand keywords across printed commands
		checkOut func(t *testing.T, cmd, out string)
	}{
		{
			name:    "session",
			kind:    "session",
			extra:   []string{"--ttl", "1h"},
			wantSub: []string{"agent status", "peer invite"},
			checkOut: func(t *testing.T, cmd, out string) {
				if strings.Contains(cmd, "peer invite") && !strings.HasSuffix(cmd, "' --ttl '1h'") {
					t.Errorf("printed %q without the --ttl of the run", cmd)
				}
				if strings.Contains(cmd, "peer invite") && !enrolTokRE.MatchString(out) {
					t.Errorf("printed %q output missing enrol token: %q", cmd, out)
				}
			},
		},
		{
			name:    "dot",
			kind:    "dot",
			wantSub: []string{"agent status", "peer link"},
			checkOut: func(t *testing.T, cmd, out string) {
				if strings.Contains(cmd, "peer link") && !linkCodeRE.MatchString(out) {
					t.Errorf("printed %q output missing link code: %q", cmd, out)
				}
			},
		},
		{
			name: "grokbot",
			kind: "grokbot",
			extra: []string{
				"--url", "https://api2.cursor.sh/automations/webhook/aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
				"--key-file", keyFile,
			},
			wantSub: []string{"agent status", "peer link"},
			checkOut: func(t *testing.T, cmd, out string) {
				if strings.Contains(cmd, "peer link") && !linkCodeRE.MatchString(out) {
					t.Errorf("printed %q output missing link code: %q", cmd, out)
				}
			},
		},
	}

	for _, tc := range cases {
		for _, form := range []struct{ name, flag string }{{"text", ""}, {"json", "--json"}} {
			t.Run(tc.name+"/"+form.name, func(t *testing.T) {
				reqID := "req-copy-" + tc.name + "-" + form.name
				args := []string{"--net", profileName, "agent", "add", "--kind", tc.kind, "--name", "Copy-" + tc.name + "-" + form.name, "--request-id", reqID}
				args = append(args, tc.extra...)
				if tc.kind == "grokbot" {
					args = append(args, "--connector-name", "vecnet-copy-"+form.name)
				}
				if form.flag != "" {
					args = append([]string{form.flag}, args...)
				}
				var disk fullDisk
				var errb bytes.Buffer
				code := cli.Run(args, strings.NewReader(""), &disk, &errb, getenv)
				errs := errb.String()
				if code != 1 {
					t.Fatalf("exit = %d, want 1 (stderr=%q)", code, errs)
				}
				cmds := backtickVecnetCommands(errs)
				if len(cmds) < len(tc.wantSub) {
					t.Fatalf("expected at least %d printed commands in stderr %q, got %v", len(tc.wantSub), errs, cmds)
				}
				for _, want := range tc.wantSub {
					found := false
					for _, cmd := range cmds {
						if strings.Contains(cmd, want) {
							found = true
							if !strings.Contains(cmd, wantNetFlag) {
								t.Errorf("command %q missing %q", cmd, wantNetFlag)
							}
						}
					}
					if !found {
						t.Errorf("stderr %q missing printed %q command", errs, want)
					}
				}
				// Execute every printed command verbatim with VECNET_PROFILE unset.
				for _, cmd := range cmds {
					out := runCopy(t, cmd, getenv)
					if strings.Contains(cmd, "agent status") && !strings.Contains(out, reqID) {
						t.Errorf("printed %q output missing %s: %q", cmd, reqID, out)
					}
					tc.checkOut(t, cmd, out)
				}
			})
		}
	}

	t.Run("replay_and_env_profile", func(t *testing.T) {
		envWithProfile := map[string]string{
			"VECNET_CONFIG":              cfgPath,
			"VECNET_ALLOW_INSECURE_HTTP": "1",
			"VECNET_HOME":                dir,
			"VECNET_PROFILE":             profileName,
		}
		getenvProf := func(k string) string { return envWithProfile[k] }
		reqID := "req-copy-replay"
		// First call commits the agent; second call replays with unwritable stdout.
		var out1, err1 bytes.Buffer
		if code := cli.Run([]string{"agent", "add", "--kind", "session", "--name", "ReplayCopy", "--request-id", reqID}, strings.NewReader(""), &out1, &err1, getenvProf); code != 0 {
			t.Fatalf("initial add: exit=%d err=%q", code, err1.String())
		}
		var disk fullDisk
		var err2 bytes.Buffer
		code := cli.Run([]string{"agent", "add", "--kind", "session", "--name", "ReplayCopy", "--request-id", reqID}, strings.NewReader(""), &disk, &err2, getenvProf)
		errs := err2.String()
		if code != 1 {
			t.Fatalf("replay exit = %d, want 1 (stderr=%q)", code, errs)
		}
		cmds := backtickVecnetCommands(errs)
		if len(cmds) < 2 {
			t.Fatalf("expected replay and status commands in stderr %q, got %v", errs, cmds)
		}
		for _, cmd := range cmds {
			if !strings.Contains(cmd, wantNetFlag) {
				t.Errorf("command %q missing %q", cmd, wantNetFlag)
			}
			// Run WITHOUT VECNET_PROFILE set in env to confirm the printed command is self-contained.
			runCopy(t, cmd, getenv)
		}
	})

	t.Run("bare_operator_profile", func(t *testing.T) {
		bareDir := t.TempDir()
		bareCfg := filepath.Join(bareDir, "config.toml")
		bareBody := "operator_profile = \"op\"\n\n[profiles.op]\nhub = \"" + env.URL + "\"\nsecret = \"" + env.OperatorSecret + "\"\n"
		if err := os.WriteFile(bareCfg, []byte(bareBody), 0o600); err != nil {
			t.Fatal(err)
		}
		bareEnvMap := map[string]string{
			"VECNET_CONFIG":              bareCfg,
			"VECNET_ALLOW_INSECURE_HTTP": "1",
			"VECNET_HOME":                bareDir,
			"VECNET_HUMAN":               "1",
		}
		bareGetenv := func(k string) string { return bareEnvMap[k] }
		reqID := "req-copy-bare"
		var disk fullDisk
		var errb bytes.Buffer
		code := cli.Run([]string{"agent", "add", "--kind", "dot", "--name", "BareDot", "--request-id", reqID}, strings.NewReader(""), &disk, &errb, bareGetenv)
		errs := errb.String()
		if code != 1 {
			t.Fatalf("bare exit = %d, want 1 (stderr=%q)", code, errs)
		}
		cmds := backtickVecnetCommands(errs)
		if len(cmds) != 2 {
			t.Fatalf("expected 2 commands in stderr %q, got %v", errs, cmds)
		}
		for _, cmd := range cmds {
			if strings.Contains(cmd, "--net") {
				t.Errorf("bare run should not add --net in %q", cmd)
			}
			if strings.Contains(cmd, "agent status") && !strings.Contains(cmd, "'"+reqID+"'") {
				t.Errorf("bare status command not quoted: %q", cmd)
			}
			runCopy(t, cmd, bareGetenv)
		}
	})
}

const (
	okPeer   = "peer_01JZZZZZZZZZZZZZZZZZZZZZZA"
	okPrn    = "prn_01JZZZZZZZZZZZZZZZZZZZZZZB"
	okThread = "thr_01JZZZZZZZZZZZZZZZZZZZZZZC"
	okGroup  = "grp_01JZZZZZZZZZZZZZZZZZZZZZZD"
	okDly    = "dly_01JZZZZZZZZZZZZZZZZZZZZZZE"
	okRoute  = "ntf_01JZZZZZZZZZZZZZZZZZZZZZZF"
	okSub    = "sub_01JZZZZZZZZZZZZZZZZZZZZZZG"
	okTeam   = "team_01JZZZZZZZZZZZZZZZZZZZZZZH"
	okHost   = "host_01JZZZZZZZZZZZZZZZZZZZZZZJ"
	okNotice = "ntc_01JZZZZZZZZZZZZZZZZZZZZZZK"
)

// okCommands are the commands that the hub answers without a body: what each prints,
// and what it says was done when that cannot be written ("" for the same words).
var okCommands = []struct {
	args      []string
	out, done string
}{
	{args: []string{"peer", "disable", okPeer}, out: "disabled " + okPeer},
	{args: []string{"peer", "enable", okPeer}, out: "enabled " + okPeer},
	{args: []string{"peer", "archive", okPeer}, out: "archived " + okPeer},
	{args: []string{"peer", "unarchive", okPeer}, out: "unarchived " + okPeer},
	{args: []string{"peer", "rename", okPeer, "Bob"}, out: "renamed " + okPeer + " to Bob"},
	{args: []string{"peer", "move", okPeer, "--principal", okPrn}, out: "moved " + okPeer + " to " + okPrn},
	{args: []string{"peer", "scope", okPeer, "--clear"}, out: "scopes set for " + okPeer + ": allow 0 deny 0: may message everyone"},
	{args: []string{"peer", "limits", okPeer, "--sends-per-min", "1", "--threads-per-hour", "2"}, out: "limits set for " + okPeer},
	{args: []string{"peer", "avatar", okPeer, "--clear"}, out: "avatar cleared for " + okPeer},
	{args: []string{"avatar", "clear"}, out: "avatar cleared"},
	{args: []string{"principal", "limits", okPrn, "--max-peers", "0", "--creates-per-hour", "0", "--kinds", "openclaw"}, out: "limits set for " + okPrn},
	{args: []string{"principal", "scope", okPrn, "--clear"}, out: "scopes set for " + okPrn + ": allow 0 deny 0: peers it creates later may message everyone"},
	{args: []string{"thread", "archive", okThread}, out: "archived " + okThread},
	{args: []string{"thread", "unarchive", okThread}, out: "unarchived " + okThread},
	{args: []string{"thread", "budget", okThread, "7"}, out: "budget " + okThread + " 7", done: "the budget of " + okThread + " was set to 7"},
	{args: []string{"groups", "add", okGroup, okPeer}, out: "ok", done: "the members were added to " + okGroup},
	{args: []string{"groups", "unarchive", okGroup}, out: "unarchived " + okGroup},
	{args: []string{"presence", "set", "idle"}, out: "presence idle", done: "the presence was set to idle"},
	{args: []string{"presence", "subscribe", "teams"}, out: "subscribe_presence teams", done: "the presence subscription was set to teams"},
	{args: []string{"receipt", okDly, "processed"}, out: "receipt processed " + okDly, done: "the receipt processed was recorded for " + okDly},
	{args: []string{"route", "update", okRoute, "--url", "https://example.com/hook"}, out: "updated " + okRoute},
	{args: []string{"route", "remove", okRoute}, out: "removed " + okRoute},
	{args: []string{"route", "verify", okRoute}, out: "verified " + okRoute},
	{args: []string{"team", "members", okTeam, "--add", okPeer}, out: "members added to " + okTeam},
	{args: []string{"dead-letters", "retry", okDly}, out: "retry " + okDly, done: "the delivery " + okDly + " was queued again"},
	{args: []string{"dead-letters", "discard", okDly}, out: "discard " + okDly, done: "the dead letter " + okDly + " was discarded"},
	{args: []string{"subscriptions", "pause", okSub}, out: "paused " + okSub},
	{args: []string{"subscriptions", "resume", okSub}, out: "resumed " + okSub},
	{args: []string{"host", "revoke", okHost}, out: "revoked " + okHost},
	{args: []string{"notice", "clear", okNotice}, out: "notice cleared", done: "notice cleared (" + okNotice + ")"},
	{args: []string{"notice", "clear", "--kind", "restart"}, out: "no active restart notice"},
	{args: []string{"ack", "e1.5"}, out: "acked e1.5"},
}

// A command that changed something and cannot write its output says what it did, and
// ends with 1. The output of one that can write it is what scripts read, and stays.
func TestUnwrittenOkSaysWhatWasDone(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"notices":[],"principals":[]}`)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer hub.Close()
	op := profileUser(t, hub.URL, "vn_operator_stub")
	for _, tc := range okCommands {
		t.Run(strings.Join(tc.args[:2], " "), func(t *testing.T) {
			if out := op.mustRun(tc.args...); out != tc.out+"\n" {
				t.Errorf("stdout = %q, want %q", out, tc.out+"\n")
			}
			wantJSON := `{"ok":true}` + "\n"
			if tc.args[0] == "ack" {
				wantJSON = `{"acked":"e1.5"}` + "\n"
			}
			if out := op.mustRun(append([]string{"--json"}, tc.args...)...); out != wantJSON {
				t.Errorf("--json stdout = %q, want %q", out, wantJSON)
			}
			done := tc.done
			if done == "" {
				done = tc.out
			}
			want := "vecnet: " + done + ", but the output could not be written: no space left on device\n"
			for _, args := range [][]string{tc.args, append([]string{"--json"}, tc.args...)} {
				var disk fullDisk
				var errb bytes.Buffer
				code := cli.Run(args, strings.NewReader(""), &disk, &errb, op.getenv)
				if code != 1 || errb.String() != want {
					t.Errorf("%q: exit %d, stderr %q, want exit 1 and %q", args, code, errb.String(), want)
				}
			}
		})
	}
}

// The same against a real hub: the change is there, and is not made a second time
// by the command itself.
func TestUnwrittenOkChangeIsMade(t *testing.T) {
	env := testhub.Start(t)
	op := profileUser(t, env.URL, env.OperatorSecret)
	peer, _ := env.NewPeer("session", "alice")
	var disk fullDisk
	var errb bytes.Buffer
	if code := cli.Run([]string{"peer", "rename", peer, "renamed-one"}, strings.NewReader(""), &disk, &errb, op.getenv); code != 1 {
		t.Fatalf("exit %d, want 1; stderr %q", code, errb.String())
	}
	wantAll(t, "stderr", errb.String(), "renamed "+peer+" to renamed-one", "could not be written")
	if peers := op.mustRun("peers"); !strings.Contains(peers, "renamed-one") {
		t.Errorf("the peer has its old name: %q", peers)
	}
}

// credentialRE matches what must never be on stderr: a credential of the hub, a link
// code, or the secret of a source.
var credentialRE = regexp.MustCompile(`(vn_[a-z]+|whsec)_[A-Za-z0-9+/=_-]{6,}|\b[A-Z0-9]{4}-[A-Z0-9]{4}-[A-Z0-9]{4}\b|\b[0-9a-f]{64}\b`)

// A command that prints an id or a secret once says, when it cannot, what the hub has
// done and how to go on. The commands in its words work as printed.
func TestUnwrittenSecretNamesTheNextStep(t *testing.T) {
	const (
		cause  = ", but the output could not be written: no space left on device; "
		lost   = " is lost unless the output holds all of it"
		ended  = ", and one in the output then no longer works"
		usable = ", and one in the output can still be used until "
	)
	type fixture struct {
		env  *testhub.Env
		peer string // a session that has not enrolled
		dot  string
		key  string // a file with a routine key
	}
	added := func(kind, id string) string { return "the " + kind + " was added (" + id + ")" }
	for _, tc := range []struct {
		name   string
		args   func(f fixture) []string
		secret bool                                    // the output holds one
		want   func(f fixture, out string) string      // the whole of stderr
		next   *regexp.Regexp                          // what the printed command prints
		check  func(t *testing.T, f fixture, op *user) // after the printed command
	}{
		{name: "principal add", secret: true, next: rotatedSecret,
			args: func(fixture) []string { return []string{"principal", "add", "--name", "owner"} },
			want: func(_ fixture, out string) string {
				id := regexp.MustCompile(`prn_\w+`).FindString(out)
				return added("principal", id) + cause + "do not add it again: its secret" + lost + "; `vecnet --net 'p' principal rotate '" + id + "'` makes another one" + ended
			}},
		{name: "peer add", secret: true, next: enrolTokRE,
			args: func(fixture) []string { return []string{"peer", "add", "--kind", "session", "--name", "scout"} },
			want: func(_ fixture, out string) string {
				id, prn := peerIDRE.FindString(out), regexp.MustCompile(`prn_\w+`).FindString(out)
				return added("peer", id+", "+prn) + cause + "do not add it again: its enrolment token" + lost + "; `vecnet --net 'p' peer invite '" + id + "'` issues a new one" + ended
			}},
		{name: "peer add dot", next: linkCodeRE,
			args: func(fixture) []string { return []string{"peer", "add", "--kind", "dot", "--name", "dot"} },
			want: func(_ fixture, out string) string {
				id, prn := peerIDRE.FindString(out), regexp.MustCompile(`prn_\w+`).FindString(out)
				return added("peer", id+", "+prn) + cause + "do not add it again: `vecnet --net 'p' peer link '" + id + "'` connects it"
			}},
		{name: "peer rotate", secret: true, next: peerSecRE,
			args: func(f fixture) []string { return []string{"peer", "rotate", f.peer} },
			want: func(f fixture, _ string) string {
				return "the secret of " + f.peer + " was replaced" + cause + "the old one has already ended, and the new one is lost unless the output holds all of it; `vecnet --net 'p' peer rotate '" + f.peer + "'` makes another one"
			}},
		{name: "peer link", secret: true, next: linkCodeRE,
			args: func(f fixture) []string { return []string{"peer", "link", f.dot} },
			want: func(f fixture, _ string) string {
				return "a link code was issued for " + f.dot + cause + "it" + lost + "; `vecnet --net 'p' peer link '" + f.dot + "'` issues a new one" + usable + envelope.FormatTime(f.env.Now.Now().Add(10*time.Minute))
			}},
		{name: "agent link", secret: true, next: linkCodeRE,
			args: func(f fixture) []string { return []string{"agent", "link", f.dot} },
			want: func(f fixture, _ string) string {
				return "a link code was issued for " + f.dot + cause + "it" + lost + "; `vecnet --net 'p' peer link '" + f.dot + "'` issues a new one" + usable + envelope.FormatTime(f.env.Now.Now().Add(10*time.Minute))
			}},
		{name: "peer invite", secret: true, next: enrolTokRE,
			args: func(fixture) []string { return []string{"peer", "invite", "--name", "scout"} },
			want: func(_ fixture, out string) string {
				return "the peer was invited (<ids>)" + cause + "its token" + lost + "; `vecnet --net 'p' peer invite '<peer>'` issues a new one for the same peer" + ended
			}},
		{name: "peer invite again", secret: true, next: enrolTokRE,
			args: func(f fixture) []string {
				return []string{"peer", "invite", f.peer, "--ttl", "1h", "--profile", "other"}
			},
			want: func(f fixture, _ string) string {
				return "a new invitation was issued for " + f.peer + ", and any earlier one has ended" + cause + "its token" + lost + "; `vecnet --net 'p' peer invite '" + f.peer + "' --ttl '1h' --profile 'other'` issues a new one for the same peer" + ended
			}},
		{name: "route add", secret: true,
			args: func(f fixture) []string {
				return []string{"route", "add", "--owner", f.peer, "--url", "https://example.com/hook"}
			},
			want: func(_ fixture, out string) string {
				id := regexp.MustCompile(`route_[0-9A-Z]+`).FindString(out)
				return added("route", id) + cause + "its signing secret" + lost + ", and no command shows it again; to get a new one, remove the route with `vecnet --net 'p' route remove '" + id + "'`, which ends that secret, then add the route again"
			},
			next: regexp.MustCompile(`^removed route_`),
			check: func(t *testing.T, _ fixture, op *user) {
				if list := op.mustRun("route", "list"); list != "" {
					t.Errorf("the route is still there: %q", list)
				}
			}},
		{name: "route add grokbot",
			args: func(f fixture) []string {
				return []string{"route", "add", "--owner", f.peer, "--kind", "grokbot", "--url", "https://api2.cursor.sh/automations/webhook/aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", "--key-file", f.key}
			},
			want: func(_ fixture, out string) string {
				return added("route", regexp.MustCompile(`route_[0-9A-Z]+`).FindString(out)) + cause + "do not add it again"
			}},
		{name: "source add", secret: true,
			args: func(f fixture) []string {
				return []string{"source", "add", "--kind", "github", "--name", "gh", "--route", f.peer}
			},
			want: func(_ fixture, out string) string {
				return added("source", regexp.MustCompile(`src_[0-9A-Z]+`).FindString(out)) + cause + "its secret" + lost + ", and no command shows, replaces or ends it: add another source, and leave this one unused; a secret in the output stays valid"
			}},
		{name: "team add",
			args: func(fixture) []string { return []string{"team", "add", "--name", "crew"} },
			want: func(_ fixture, out string) string {
				return added("team", regexp.MustCompile(`team_[0-9A-Z]+`).FindString(out)) + cause + "do not add it again"
			}},
		{name: "host invite", secret: true, next: regexp.MustCompile(`vn_hostinvite_`),
			args: func(fixture) []string { return []string{"host", "invite", "--ttl", "1h"} },
			want: func(f fixture, _ string) string {
				return "a host invite was issued" + cause + "its token" + lost + "; `vecnet --net 'p' host invite --ttl '1h'` makes another one" + usable + envelope.FormatTime(f.env.Now.Now().Add(time.Hour))
			}},
	} {
		for _, form := range []string{"text", "--json"} {
			t.Run(tc.name+" "+form, func(t *testing.T) {
				f := fixture{env: testhub.Start(t), key: filepath.Join(t.TempDir(), "key")}
				if err := cliFixtureWriteFile(f.key, []byte("crsr_secretkey\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				prn, _ := f.env.NewPrincipal("owner")
				var err error
				if f.peer, _, err = f.env.Hub.AddPeer(context.Background(), "session", "waiting", prn); err != nil {
					t.Fatal(err)
				}
				if f.dot, _, err = f.env.Hub.AddPeer(context.Background(), "dot", "a dot", ""); err != nil {
					t.Fatal(err)
				}
				op := profileUser(t, f.env.URL, f.env.OperatorSecret)
				before := op.mustRun("peers")
				args := tc.args(f)
				if form == "--json" {
					args = append([]string{form}, args...)
				}
				var disk fullDisk
				var errb bytes.Buffer
				code := cli.Run(args, strings.NewReader(""), &disk, &errb, op.getenv)
				out, errs := disk.refused.String(), errb.String()
				if code != 1 || credentialRE.MatchString(out) != tc.secret {
					t.Fatalf("exit %d, want 1; %d bytes refused; stderr %q", code, len(out), errs)
				}
				if got := credentialRE.FindString(errs); got != "" || strings.Contains(errs, "crsr_") {
					t.Errorf("stderr holds a secret: %q", errs)
				}
				want := tc.want(f, out)
				if strings.Contains(want, "<ids>") { // The text of an invitation holds no id.
					for _, line := range strings.Split(op.mustRun("peers"), "\n") {
						if id := peerIDRE.FindString(line); id != "" && !strings.Contains(before, id) {
							prn, err := f.env.Hub.PeerPrincipal(context.Background(), id)
							if err != nil {
								t.Fatal(err)
							}
							want = strings.NewReplacer("<ids>", id+", "+prn, "<peer>", id).Replace(want)
						}
					}
				}
				if errs != "vecnet: "+want+"\n" {
					t.Errorf("stderr = %q\nwant     %q", errs, "vecnet: "+want+"\n")
				}
				printed := backtickVecnetCommands(errs)
				if tc.next == nil {
					if len(printed) != 0 {
						t.Errorf("stderr names a command: %q", printed)
					}
					return
				}
				if len(printed) != 1 {
					t.Fatalf("stderr names the commands %q, want one", printed)
				}
				if got := op.mustRun(parseShellWords(t, printed[0])[1:]...); !tc.next.MatchString(got) {
					t.Errorf("%s printed %d bytes without %s", printed[0], len(got), tc.next)
				}
				if tc.check != nil {
					tc.check(t, f, op)
				}
			})
		}
	}
}

// What stdout could not take does not go to the clipboard either.
func TestUnwrittenInviteIsNotCopied(t *testing.T) {
	env := testhub.Start(t)
	op := profileUser(t, env.URL, env.OperatorSecret)
	bin, clip, tool := t.TempDir(), filepath.Join(t.TempDir(), "clip"), "xclip"
	if runtime.GOOS == "windows" {
		tool = "clip.exe"
	}
	cli.CLIFixtureProgram(t, bin, tool, "#!/bin/sh\ncat > '"+clip+"'\n", cli.CLIFixtureProgramSpec{Kind: "clipboard", Log: clip})
	op.env["PATH"] = bin
	for _, args := range [][]string{{"peer", "invite", "--name", "scout", "--copy"}, {"host", "invite", "--copy"}} {
		var disk fullDisk
		var errb bytes.Buffer
		if code := cli.Run(args, strings.NewReader(""), &disk, &errb, op.getenv); code != 1 || strings.Contains(errb.String(), "clipboard") {
			t.Errorf("%q: exit %d, stderr %q", args, code, errb.String())
		}
		if _, err := os.Stat(clip); !os.IsNotExist(err) {
			t.Errorf("%q used the clipboard: %v", args, err)
		}
	}
}

// Other commands that change something and print more than one word about it.
func TestUnwrittenChangesSayWhatWasDone(t *testing.T) {
	const cause = ", but the output could not be written: no space left on device\n"
	for _, form := range []string{"text", "--json"} {
		full := func(t *testing.T, u *user, args ...string) string {
			t.Helper()
			if form == "--json" {
				args = append([]string{form}, args...)
			}
			var disk fullDisk
			var errb bytes.Buffer
			if code := cli.Run(args, strings.NewReader(""), &disk, &errb, u.getenv); code != 1 {
				t.Errorf("%q: exit %d, want 1; stderr %q", args, code, errb.String())
			}
			return errb.String()
		}
		t.Run("avatar set "+form, func(t *testing.T) {
			env := testhub.Start(t)
			peer, secret := env.NewPeer("session", "alice")
			file := writeAvatarFile(t, "a.png", color.NRGBA{0, 200, 0, 255})
			if got := full(t, profileUser(t, env.URL, secret), "avatar", "set", file); got != "vecnet: avatar set"+cause {
				t.Errorf("stderr = %q", got)
			}
			if avatarOf(t, env, peer) == "" {
				t.Error("no avatar was set")
			}
			if got := full(t, profileUser(t, env.URL, env.OperatorSecret), "peer", "avatar", peer, file); got != "vecnet: avatar set for "+peer+cause {
				t.Errorf("stderr = %q", got)
			}
		})
		t.Run("invite revoke "+form, func(t *testing.T) {
			env := testhub.Start(t)
			prn, _ := env.NewPrincipal("owner")
			peer, _, err := env.Hub.AddPeer(context.Background(), "session", "waiting", prn)
			if err != nil {
				t.Fatal(err)
			}
			op := profileUser(t, env.URL, env.OperatorSecret)
			if got := full(t, op, "peer", "invite", "revoke", peer); got != "vecnet: revoked the invite of "+peer+"; its token no longer enrols"+cause {
				t.Errorf("stderr = %q", got)
			}
			if got := full(t, op, "invite", "revoke", peer); got != "vecnet: "+peer+" has no live invite; nothing to revoke"+cause {
				t.Errorf("stderr = %q", got)
			}
		})
		t.Run("prefs set "+form, func(t *testing.T) {
			s := newPrefsScript(t, "vn_operator_prefs")
			u := prefsUser(t, prefsProfile("p", startPrefs(t, s).URL, "vn_operator_prefs"))
			if got := full(t, u, "--net", "p", "prefs", "set", "events.refresh_interval", "30m"); got != "vecnet: the preference events.refresh_interval was set to 30m"+cause {
				t.Errorf("stderr = %q", got)
			}
			if got := full(t, u, "--net", "p", "prefs", "set", "--reset", "events.refresh_interval"); got != "vecnet: the preference events.refresh_interval was reset"+cause {
				t.Errorf("stderr = %q", got)
			}
			if _, _, patches := s.counts(); patches != 2 {
				t.Errorf("%d changes were sent, want 2", patches)
			}
		})
	}
}

// The hub's answer can be wrong. What stands in the place of an id or a time goes to
// stderr only when it has that form: it could be the secret.
func TestUnwrittenNamesOnlyIDsAndTimes(t *testing.T) {
	type field struct {
		name, value string
	}
	added := 0
	key := filepath.Join(t.TempDir(), "key")
	if err := cliFixtureWriteFile(key, []byte("crsr_secretkey\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args func(peer, dot string) []string
		// what the command names in the place of an id that the answer does not hold
		instead map[string]string
	}{
		{"principal add", func(_, _ string) []string { return []string{"principal", "add", "--name", "x"} }, map[string]string{"principal_id": "PRINCIPAL"}},
		{"peer add", func(_, _ string) []string { return []string{"peer", "add", "--kind", "session", "--name", "x"} }, map[string]string{"peer_id": "PEER"}},
		{"peer add dot", func(_, _ string) []string { return []string{"peer", "add", "--kind", "dot", "--name", "x"} }, map[string]string{"peer_id": "PEER"}},
		{"peer rotate", func(peer, _ string) []string { return []string{"peer", "rotate", peer} }, nil},
		{"peer link", func(_, dot string) []string { return []string{"peer", "link", dot} }, nil},
		{"peer invite", func(_, _ string) []string { return []string{"peer", "invite", "--name", "x"} }, map[string]string{"peer_id": "PEER"}},
		{"peer invite again", func(peer, _ string) []string { return []string{"peer", "invite", peer} }, nil},
		{"route add", func(peer, _ string) []string {
			return []string{"route", "add", "--owner", peer, "--url", "https://example.com/hook"}
		}, map[string]string{"route_id": "ROUTE"}},
		{"source add", func(peer, _ string) []string {
			return []string{"source", "add", "--kind", "github", "--name", "x", "--route", peer}
		}, nil},
		{"team add", func(_, _ string) []string { return []string{"team", "add", "--name", "x"} }, nil},
		{"host invite", func(_, _ string) []string { return []string{"host", "invite"} }, nil},
		{"agent add", func(_, _ string) []string { return []string{"agent", "add", "--kind", "session", "--name", "Scout"} }, map[string]string{"peer_id": "PEER"}},
		{"agent add dot", func(_, _ string) []string { return []string{"agent", "add", "--kind", "dot", "--name", "Dot"} }, map[string]string{"peer_id": "PEER"}},
		{"agent add grokbot", func(_, _ string) []string {
			added++ // Each needs a connector name of its own.
			return []string{"agent", "add", "--kind", "grokbot", "--name", "Grok", "--url", routineURL, "--key-file", key, "--skip-mcp",
				"--connector-name", "vecnet-grok-" + strconv.Itoa(added)}
		}, nil},
		{"notify set", func(_, _ string) []string {
			return []string{"notify", "set", "--url", "https://example.com/hook", "--filter", "all"}
		}, nil},
		{"invite revoke", func(peer, _ string) []string { return []string{"invite", "revoke", peer} }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testhub.Start(t)
			prn, _ := env.NewPrincipal("owner")
			var wrong field // is put into the answer
			var answer map[string]any
			front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				status, _, raw, err := proxyHub(env.URL, r, body)
				if err != nil {
					panic(http.ErrAbortHandler)
				}
				if r.Method != http.MethodGet {
					var whole map[string]any
					if json.Unmarshal(raw, &whole) == nil {
						answer = whole
						if routes, ok := whole["routes"].([]any); ok { // of notify set
							answer = routes[0].(map[string]any)
						}
						if wrong.name != "" {
							answer[wrong.name] = wrong.value
							raw, _ = json.Marshal(whole)
						}
					}
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_, _ = w.Write(raw)
			}))
			defer front.Close()
			op := profileUser(t, front.URL, env.OperatorSecret)
			peer, _, err := env.Hub.AddPeer(context.Background(), "session", "waiting", prn)
			if err != nil {
				t.Fatal(err)
			}
			dot, _, err := env.Hub.AddPeer(context.Background(), "dot", "a dot", "")
			if err != nil {
				t.Fatal(err)
			}
			run := func(form string) string {
				t.Helper()
				if tc.name == "invite revoke" { // So that there is one to revoke.
					if _, _, err := env.Hub.ReissueEnrolToken(context.Background(), peer, 0); err != nil {
						t.Fatal(err)
					}
				}
				args := tc.args(peer, dot)
				if form != "" {
					args = append([]string{form}, args...)
				}
				var disk fullDisk
				var errb bytes.Buffer
				code := cli.Run(args, strings.NewReader(""), &disk, &errb, op.getenv)
				errs := errb.String()
				if refused := strings.Contains(errs, "bad_response: "); code != 1 && !(refused && code == 2 && wrong.name != "") {
					t.Fatalf("%s is %q: exit %d, want 1; stderr %q", wrong.name, wrong.value, code, errs)
				}
				return errs
			}
			wrong = field{}
			run("")
			var names []string
			for name := range answer {
				names = append(names, name)
			}
			if len(names) == 0 {
				t.Fatal("the hub gave no answer to change")
			}
			const secret = "vn_peer_Zq8Wv3Lk7Xc5Rt9Yb2Nm4Hd6"
			for _, name := range names {
				// The last is an id, but of no kind that is asked for.
				for i, value := range []string{secret, "x\n\x1b[2J" + secret, "peer_" + secret, "prn_" + secret, "route_" + secret, okDly} {
					wrong = field{name, value}
					errs := run([]string{"", "--json"}[i%2])
					if strings.Contains(errs, secret[8:]) || strings.Contains(errs, okDly) || strings.Contains(errs, "\x1b") {
						t.Errorf("%s is %q: stderr %q", name, value, errs)
					}
					for line := range strings.Lines(errs) { // agent add has notes that begin with request_id.
						if !strings.HasPrefix(line, "vecnet: ") && !strings.HasPrefix(line, "request_id ") && !strings.HasPrefix(line, "bad_response: ") {
							t.Errorf("%s is %q: the line %q on stderr", name, value, line)
						}
					}
					if name == "expires_at" && (tc.name == "peer link" || tc.name == "host invite") {
						wantAll(t, "no time: stderr", errs, "can still be used until it expires")
					}
					if instead := tc.instead[name]; instead != "" {
						wantAll(t, name+" is no id: stderr", errs, " "+instead+"`", "; the hub gave no valid id for "+instead)
					}
				}
			}
		})
	}
}

// Two answers without the ids that the commands ask for.
func TestUnwrittenWithoutAnID(t *testing.T) {
	const secret = "vn_peer_Zq8Wv3Lk7Xc5Rt9Yb2Nm4Hd6"
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"routes":[{"url":"https://example.com/hook","whsec":"`+secret+`"}],"request_id":"`+secret+`"}`)
	}))
	defer hub.Close()
	op := profileUser(t, hub.URL, "vn_operator_stub")
	for want, args := range map[string][]string{
		"notification routes were set, but the output could not be written: no space left on device; run the same command again to print their signing secrets": {"notify", "set", "--url", "https://example.com/hook", "--filter", "all"},
		"agent status (req-1) could not be written: no space left on device":                                                                                    {"agent", "status", "req-1"},
	} {
		for _, form := range []string{"text", "--json"} {
			if form == "--json" {
				args = append([]string{form}, args...)
			}
			var disk fullDisk
			var errb bytes.Buffer
			if code := cli.Run(args, strings.NewReader(""), &disk, &errb, op.getenv); code != 1 || errb.String() != "vecnet: "+want+"\n" {
				t.Errorf("%q: exit %d, stderr %q, want %q", args, code, errb.String(), want)
			}
		}
	}
}

// notice clear --kind takes the ids from the hub too.
func TestUnwrittenNoticeClearNamesOnlyIDs(t *testing.T) {
	const good, secret = "ntc_01JZZZZZZZZZZZZZZZZZZZZZZK", "vn_peer_Zq8Wv3Lk7Xc5Rt9Yb2Nm4Hd6"
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"notices":[{"notice_id":"`+good+`","kind":"restart","hub":"https://hub.example.com"},{"notice_id":"`+secret+`","kind":"restart","hub":"https://hub.example.com"}]}`)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer hub.Close()
	op := profileUser(t, hub.URL, "vn_operator_stub")
	var disk fullDisk
	var errb bytes.Buffer
	code := cli.Run([]string{"notice", "clear", "--kind", "restart"}, strings.NewReader(""), &disk, &errb, op.getenv)
	if want := "vecnet: notice cleared (" + good + "), but the output could not be written: no space left on device\n"; code != 1 || errb.String() != want {
		t.Errorf("exit %d, stderr %q, want 1 and %q", code, errb.String(), want)
	}
}

// stdout gets what a person typed as it is. On stderr it stays on one line, with
// nothing invisible in it, and a command holds no word that the terminal does not show.
func TestUnwrittenMessagesAreOneSafeLine(t *testing.T) {
	const odd = "a\x1b[2Jb\u202ec\u009bd\ne"
	const shown = "a [2Jb c d e"
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/rotate") {
			_, _ = io.WriteString(w, `{"secret":"vn_peer_Zq8Wv3Lk7Xc5Rt9Yb2Nm4Hd6"}`)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer hub.Close()
	op := profileUser(t, hub.URL, "vn_operator_stub")
	if out := op.mustRun("peer", "rename", okPeer, odd); out != "renamed "+okPeer+" to "+odd+"\n" {
		t.Errorf("stdout = %q", out)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"peer", "rename", okPeer, odd}, "renamed " + okPeer + " to " + shown + ", but the output could not be written: no space left on device"},
		{[]string{"peer", "rotate", "x\u202ey"}, "`vecnet --net 'p' peer rotate PEER` makes another one; for PEER put the original, which has characters that are not shown here: x y"},
	} {
		var disk fullDisk
		var errb bytes.Buffer
		if code := cli.Run(tc.args, strings.NewReader(""), &disk, &errb, op.getenv); code != 1 || !strings.HasSuffix(errb.String(), tc.want+"\n") {
			t.Errorf("%q: exit %d, stderr %q, want %q", tc.args, code, errb.String(), tc.want)
		}
	}
}

// partDisk takes a part of what is written to it, as a disk does that runs full.
type partDisk struct {
	take func(size int) int
	got  bytes.Buffer
}

func (d *partDisk) Write(p []byte) (int, error) {
	n := d.take(len(p))
	d.got.Write(p[:n])
	if n == len(p) {
		return n, nil
	}
	return n, errors.New("no space left on device")
}

// A disk that runs full can hold the whole secret all the same. The message never
// denies that, and what it says about a secret in the output is so at the hub.
func TestUnwrittenSecretCanBeInTheOutput(t *testing.T) {
	ctx := context.Background()
	principalLive := func(env *testhub.Env, _, secret string) bool {
		resp, _ := env.Do(secret, "GET", "/v1/peers/me", nil)
		return resp.StatusCode == http.StatusOK
	}
	tokenLive := func(env *testhub.Env, _, token string) bool { return env.Hub.Auth.Spendable(ctx, token) == nil }
	codeLive := func(env *testhub.Env, _, code string) bool {
		live, err := env.Hub.DotLinkLive(ctx, code)
		return err == nil && live
	}
	routeRE, sourceRE, hexRE := regexp.MustCompile(`route_[0-9A-Z]{26}`), regexp.MustCompile(`src_[0-9A-Z]{26}`), regexp.MustCompile(`\b[0-9a-f]{64}\b`)
	for _, tc := range []struct {
		name   string
		args   func(peer, dot string) []string
		secret *regexp.Regexp
		live   func(env *testhub.Env, out, secret string) bool // is it good at the hub?
		ended  string                                          // what says that the next step ends it
		stays  string                                          // or that it stays
	}{
		{"principal add", func(_, _ string) []string { return []string{"principal", "add", "--name", "x"} }, rotatedSecret, principalLive, "then no longer works", ""},
		{"peer add", func(_, _ string) []string { return []string{"peer", "add", "--kind", "session", "--name", "x"} }, enrolTokRE, tokenLive, "then no longer works", ""},
		{"peer invite", func(_, _ string) []string { return []string{"peer", "invite", "--name", "x"} }, enrolTokRE, tokenLive, "then no longer works", ""},
		{"peer invite again", func(peer, _ string) []string { return []string{"peer", "invite", peer} }, enrolTokRE, tokenLive, "then no longer works", ""},
		{"agent add session", func(_, _ string) []string { return []string{"agent", "add", "--kind", "session", "--name", "Scout"} }, enrolTokRE, tokenLive, "then no longer works", ""},
		{"route add", func(peer, _ string) []string {
			return []string{"route", "add", "--owner", peer, "--url", "https://example.com/hook"}
		}, whsecRE, func(env *testhub.Env, out, secret string) bool {
			keys, _ := env.Hub.RouteKeys(ctx, routeRE.FindString(out), env.Now.Now())
			return slices.Contains(keys, secret)
		}, "which ends that secret", ""},
		{"source add", func(peer, _ string) []string {
			return []string{"source", "add", "--kind", "github", "--name", "x", "--route", peer}
		}, hexRE, func(env *testhub.Env, out, secret string) bool {
			_, stored, err := env.Hub.SourceSecret(ctx, sourceRE.FindString(out))
			return err == nil && stored == secret
		}, "", "a secret in the output stays valid"},
		{"peer link", func(_, dot string) []string { return []string{"peer", "link", dot} }, linkCodeRE, codeLive, "", "can still be used until "},
		{"agent add dot", func(_, _ string) []string { return []string{"agent", "add", "--kind", "dot", "--name", "Dot"} }, linkCodeRE, codeLive, "", "can still be used until "},
		{"host invite", func(_, _ string) []string { return []string{"host", "invite"} }, regexp.MustCompile(`vn_hostinvite_[A-Za-z0-9_-]+`), func(env *testhub.Env, _, token string) bool {
			var good bool
			err := env.Hub.DB.QueryRowContext(ctx, `SELECT used_at IS NULL AND expires_at > ? FROM host_invites WHERE token_hash = ?`,
				envelope.FormatTime(env.Now.Now()), auth.HashSecret(token)).Scan(&good)
			return err == nil && good
		}, "", "can still be used until "},
	} {
		env := testhub.Start(t)
		op := profileUser(t, env.URL, env.OperatorSecret)
		prn, _ := env.NewPrincipal("owner")
		peer, _, err := env.Hub.AddPeer(ctx, "session", "waiting", prn)
		if err != nil {
			t.Fatal(err)
		}
		dot, _, err := env.Hub.AddPeer(ctx, "dot", "a dot", "")
		if err != nil {
			t.Fatal(err)
		}
		for _, form := range []string{"text", "--json"} {
			for size, take := range map[string]func(int) int{
				"nothing": func(int) int { return 0 }, "a piece": func(n int) int { return min(n, 10) }, "half": func(n int) int { return n / 2 },
				"all but a byte": func(n int) int { return n - 1 },
			} {
				t.Run(tc.name+" "+form+" "+size, func(t *testing.T) {
					args := tc.args(peer, dot)
					if form == "--json" {
						args = append([]string{form}, args...)
					}
					disk := partDisk{take: take}
					var errb bytes.Buffer
					code := cli.Run(args, strings.NewReader(""), &disk, &errb, op.getenv)
					out, errs := disk.got.String(), errb.String()
					if code != 1 {
						t.Fatalf("exit %d, want 1; stderr %q", code, errs)
					}
					wantAll(t, "stderr", errs, " is lost unless the output holds all of it")
					// The text around a token is longer than the token: a piece of it can be enough.
					if strings.Contains(tc.name, "invite") || tc.name == "agent add session" {
						wantAll(t, "stderr", errs, " token is lost unless")
					}
					if strings.Contains(errs, "not written") || (tc.ended != "") != strings.Contains(errs, "no longer works") && tc.name != "route add" {
						t.Errorf("stderr = %q", errs)
					}
					wantAll(t, "stderr", errs, tc.ended, tc.stays)
					if got := credentialRE.FindString(errs); got != "" {
						t.Errorf("stderr holds a secret: %q", errs)
					}
					if size != "all but a byte" {
						return
					}
					secret := tc.secret.FindString(out)
					if secret == "" || !tc.live(env, out, secret) {
						t.Fatalf("the output holds no secret that is good: %d bytes", len(out))
					}
					for _, command := range backtickVecnetCommands(errs) {
						op.mustRun(parseShellWords(t, command)[1:]...)
					}
					if got, want := tc.live(env, out, secret), tc.stays != ""; got != want {
						t.Errorf("after the advice the secret in the output is good: %t, but stderr says %q", got, errs)
					}
				})
			}
		}
	}
}

// In text the link code of a Grok Bot is a second write. The agent stands in the output
// by then, and what is lost is the code.
func TestUnwrittenLinkCodeAfterTheAgent(t *testing.T) {
	env := testhub.Start(t)
	op := profileUser(t, env.URL, env.OperatorSecret)
	key := filepath.Join(t.TempDir(), "key")
	if err := cliFixtureWriteFile(key, []byte("crsr_k123456\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, take := range map[string]func(int) int{
		"nothing": func(int) int { return 0 }, "half": func(n int) int { return n / 2 }, "all-but-a-byte": func(n int) int { return n - 1 },
	} {
		t.Run(name, func(t *testing.T) {
			writes := 0
			disk := partDisk{take: func(size int) int {
				if writes++; writes == 1 {
					return size
				}
				return take(size)
			}}
			id := "req-" + name
			var errb bytes.Buffer
			code := cli.Run([]string{"agent", "add", "--kind", "grokbot", "--name", "Grok", "--url", routineURL, "--key-file", key,
				"--connector-name", "vecnet-" + name, "--request-id", id}, strings.NewReader(""), &disk, &errb, op.getenv)
			out, errs := disk.got.String(), errb.String()
			if code != 1 || writes != 2 {
				t.Fatalf("exit %d after %d writes, want 1 after 2; stderr %q", code, writes, errs)
			}
			peer, route := regexp.MustCompile(`peer_[0-9A-Z]+`).FindString(out), regexp.MustCompile(`route_[0-9A-Z]+`).FindString(out)
			link := "`vecnet --net 'p' peer link '" + peer + "'`"
			want := "request_id " + id + "\nvecnet: the agent was added (" + peer + ", request " + id + ", route " + route + "), but the output could not be written: no space left on device; " +
				"do not add it again (inspect with `vecnet --net 'p' agent status '" + id + "'`); the link code is lost unless the output holds all of it; " +
				link + " issues a new one, and one in the output can still be used until " + envelope.FormatTime(env.Now.Now().Add(10*time.Minute)) + "\n"
			if peer == "" || route == "" || errs != want {
				t.Errorf("stderr = %q, want %q", errs, want)
			}
			if again := op.mustRun(parseShellWords(t, strings.Trim(link, "`"))[1:]...); !linkCodeRE.MatchString(again) {
				t.Errorf("%s gives no code: %q", link, again)
			}
		})
	}
}

// The note for a peer that has enrolled goes to stderr too, and names the peer that the
// person typed.
func TestInviteRevokeNoteNamesTheTypedPeer(t *testing.T) {
	const secret = "vn_peer_Zq8Wv3Lk7Xc5Rt9Yb2Nm4Hd6"
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"peer_id":"`+secret+`","state":"claimed","revoked":false}`)
	}))
	defer hub.Close()
	op := profileUser(t, hub.URL, "vn_operator_stub")
	want := "it has enrolled: stop it with `vecnet peer disable " + okPeer + "` or replace its secret with `vecnet peer rotate " + okPeer + "`\n"
	if code, _, errs := op.run("invite", "revoke", okPeer); code != 0 || errs != want {
		t.Errorf("exit %d, stderr %q, want 0 and %q", code, errs, want)
	}
}
