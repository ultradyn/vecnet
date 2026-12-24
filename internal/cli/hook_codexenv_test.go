package cli

import (
	"os"
	"strings"
	"testing"
)

// The variables Codex sets for its tools, which every client started from a
// Codex shell inherits.
var codexShellVars = []string{"CODEX_THREAD_ID", "CODEX_CI", "CODEX_SANDBOX", "CODEX_SANDBOX_NETWORK_DISABLED"}

// A client started from a Codex shell proves itself by its own payload, so
// the inherited variables must not silence its hook.
func TestHookDeliversUnderCodexShell(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, env map[string]string) string
	}{
		{"agy", func(t *testing.T, env map[string]string) string {
			out, _ := runAgyHook(t, env, strings.NewReader(agyStdin("PreInvocation", "conv-1", 0, "hello")), "--profile", "p")
			return out
		}},
		{"pi", func(t *testing.T, env map[string]string) string {
			out, _ := runPiHook(t, env, piStdin("user-prompt", piSess, "tui", 0), "--profile", "p")
			return out
		}},
		{"claude", func(t *testing.T, env map[string]string) string {
			env["CLAUDE_CODE_SESSION_ID"] = "S1"
			out, _ := runHookAs(t, env, "S1", "p")
			return out
		}},
		{"claude named", func(t *testing.T, env map[string]string) string {
			env["CLAUDE_CODE_SESSION_ID"] = "S1"
			out, _ := runHookStdin(t, env, sessionStdin("S1"), "hook", "--client", "claude", "--profile", "p")
			return out
		}},
	} {
		for _, key := range codexShellVars {
			t.Run(tc.name+"/"+key, func(t *testing.T) {
				env, path, polls := agyHub(t)
				seedSession(t, path, func(*hookState) {})
				env[key] = "01234567-89ab-cdef-0123-456789abcdef"
				if out := tc.run(t, env); !strings.Contains(out, "turn one") || polls.Load() != 1 {
					t.Fatalf("out=%q polls=%d, want the delivery", out, polls.Load())
				}
			})
		}
	}
}

// Codex's own hooks stay silent, also when Codex itself was started from a
// Claude Code shell and inherited that session's id.
func TestHookCodexOwnRunStaysSilent(t *testing.T) {
	const thread = "01234567-89ab-cdef-0123-456789abcdef"
	for _, tc := range []struct {
		name, claude, stdin string
		args                []string
	}{
		{"codex payload under a claude shell", "S1", sessionStdin(thread), nil},
		{"no claude session exported", "", sessionStdin("S1"), nil},
		{"payload without a session", "S1", sessionStdin(""), nil},
		{"manual run", "S1", "", nil},
		{"manual run, no claude session exported", "", "", nil},
		{"codex named", "S1", sessionStdin("S1"), []string{"--client", "codex"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, path, polls := agyHub(t)
			env["CODEX_THREAD_ID"] = thread
			if tc.claude != "" {
				env["CLAUDE_CODE_SESSION_ID"] = tc.claude
			}
			out, errs := runHookStdin(t, env, tc.stdin, append([]string{"hook", "--profile", "p", "--event", "user-prompt"}, tc.args...)...)
			if out != "" || errs != "" || polls.Load() != 0 {
				t.Fatalf("out=%q stderr=%q polls=%d, want silence", out, errs, polls.Load())
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("touched the delivery state: %v", err)
			}
		})
	}
}

// The command a refused session is told to run must work from that session's
// own tool. Codex itself still gets no next-hook window.
func TestHookRebindUnderCodexShell(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		args []string
		// refusal is text the error must contain; "" means the rebind works.
		refusal string
	}{
		{"pi", map[string]string{"PI_SESSION_ID": "c2-target"}, []string{"--client", "pi"}, ""},
		{"pi without its session", nil, []string{"--client", "pi"}, "PI_SESSION_ID is not set"},
		{"claude", map[string]string{"CLAUDE_CODE_SESSION_ID": "S2"}, []string{"--client", "claude"}, ""},
		{"claude without its session", nil, []string{"--client", "claude"}, "CLAUDE_CODE_SESSION_ID is not set"},
		{"unnamed", nil, nil, "vecnet codex bind"},
		{"empty name under a claude shell", map[string]string{"CLAUDE_CODE_SESSION_ID": "S2"}, []string{"--client", ""}, "add --client claude"},
		{"unnamed under a claude shell", map[string]string{"CLAUDE_CODE_SESSION_ID": "S2"}, nil, "add --client claude"},
	} {
		for _, key := range codexShellVars {
			t.Run(tc.name+"/"+key, func(t *testing.T) {
				env, path, _ := agyHub(t)
				noVecnetProfile(env)
				seedSession(t, path, boundTo("S1"))
				env[key] = "01234567-89ab-cdef-0123-456789abcdef"
				for k, v := range tc.env {
					env[k] = v
				}
				code, _, errs := runCLI(env, append([]string{"hook", "rebind", "--profile", "p"}, tc.args...)...)
				s := readHookState(t, path)
				if tc.refusal != "" {
					if code == 0 || !strings.Contains(errs, tc.refusal) || s.Session != "S1" || !s.RebindUntil.IsZero() {
						t.Fatalf("exit=%d stderr=%q state=%+v, want a refusal", code, errs, s)
					}
					return
				}
				took := s.Session == "S2"
				if tc.name == "pi" {
					took = s.Session == "S1" && s.RebindFor == "c2-target"
				}
				if code != 0 || !took {
					t.Fatalf("exit=%d stderr=%q state=%+v", code, errs, s)
				}
			})
		}
	}
}

// A refused Claude session under a Codex shell is told the form that works.
func TestHookNoticeUnderCodexShell(t *testing.T) {
	env, path, _ := agyHub(t)
	noVecnetProfile(env)
	seedSession(t, path, boundTo("S1"))
	env["CODEX_THREAD_ID"], env["CLAUDE_CODE_SESSION_ID"] = "01234567-89ab-cdef-0123-456789abcdef", "S2"
	out, _ := runHookAs(t, env, "S2", "p")
	if ctx := contextOf(t, out); !strings.Contains(ctx, "run: vecnet hook rebind --profile p --client claude.") {
		t.Fatalf("notice=%q", ctx)
	}
}
