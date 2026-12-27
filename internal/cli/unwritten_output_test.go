package cli_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/XertroV/vecnet/internal/cli"
	"github.com/XertroV/vecnet/internal/testhub"
)

var (
	notifyIDRE  = regexp.MustCompile(`ntf_[0-9A-HJKMNP-TV-Z]+`)
	whsecRE     = regexp.MustCompile(`whsec_[A-Za-z0-9+/=_-]+`)
	groupIDRE   = regexp.MustCompile(`grp_[0-9A-HJKMNP-TV-Z]+`)
	msgIDRE     = regexp.MustCompile(`msg_[0-9A-HJKMNP-TV-Z]+`)
	thrIDRE     = regexp.MustCompile(`thr_[0-9A-HJKMNP-TV-Z]+`)
	noticeIDRE  = regexp.MustCompile(`ntc_[0-9A-HJKMNP-TV-Z]+`)
	peerIDRE    = regexp.MustCompile(`peer_[0-9A-HJKMNP-TV-Z]+`)
	peerSecRE   = regexp.MustCompile(`vn_peer_[A-Za-z0-9_-]+`)
	enrolTokRE  = regexp.MustCompile(`vn_enrol_[A-Za-z0-9_-]+`)
	linkCodeRE  = regexp.MustCompile(`[A-Z0-9]{4}-[A-Z0-9]{4}-[A-Z0-9]{4}`)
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
				wantAll(t, "stderr", errs, id, "no space left on device", "run the same command again")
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
					"VECNET_CONFIG":            cfg,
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
				wantAll(t, "stderr", errs, reqSession, "no space left on device", "do not add it again", "agent status")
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
				wantAll(t, "stderr", errs, reqGrok, "no space left on device", "do not add it again")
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
				wantAll(t, "stderr", errs, dotID, reqDot, "no space left on device", "do not add it again", "link code was not written")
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
