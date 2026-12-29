//go:build linux

package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/XertroV/vecnet/internal/localapi"
)

// TestLauncherSnippet takes the bash block that defines launch_token() out of
// docs/connectors/local.md and runs it unchanged under set -euo pipefail with
// stand-in vecnet and tmux binaries.
func TestLauncherSnippet(t *testing.T) {
	bashBin, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found")
	}
	timeoutBin, err := exec.LookPath("timeout")
	if err != nil {
		t.Skip("timeout not found")
	}
	sleepBin, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep not found")
	}

	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "connectors", "local.md"))
	if err != nil {
		t.Fatal(err)
	}
	snippet, err := extractBashBlock(string(raw), "launch_token()")
	if err != nil {
		t.Fatal(err)
	}

	token := "vn_launch_" + strings.Repeat("Az09_-", 7) + "Z"
	if !localapi.ValidLaunchToken(token) {
		t.Fatalf("test token %q is not valid", token)
	}

	cases := []struct {
		name     string
		home     string // a directory below the usual home, if it is not that one
		socket   bool
		file     bool   // a plain file where the socket belongs
		vecnet   string // script body without shebang; empty means no vecnet binary
		wantArgs []string
		maxTime  time.Duration
	}{
		{
			name:   "valid token",
			socket: true,
			vecnet: `if [ "$#" -ne 2 ] || [ "$1" != "local" ] || [ "$2" != "launch-token" ]; then exit 99; fi
printf '%s\n' '` + token + `'`,
			wantArgs: []string{"split-window", "-e", "VECNET_LAUNCH=" + token, "run it"},
		},
		{
			name:     "no socket",
			socket:   false,
			vecnet:   "printf '%s\\n' '" + token + "'",
			wantArgs: []string{"split-window", "run it"},
		},
		{
			name:     "plain file in place of the socket",
			file:     true,
			vecnet:   "printf '%s\\n' '" + token + "'",
			wantArgs: []string{"split-window", "run it"},
		},
		{
			name:     "token too short",
			socket:   true,
			vecnet:   "printf '%s\\n' '" + token[:len(token)-1] + "'",
			wantArgs: []string{"split-window", "run it"},
		},
		{
			name:     "token too long",
			socket:   true,
			vecnet:   "printf '%s\\n' '" + token + "A'",
			wantArgs: []string{"split-window", "run it"},
		},
		{
			name:     "token with a wrong character",
			socket:   true,
			vecnet:   "printf '%s\\n' '" + token[:len(token)-1] + ".'",
			wantArgs: []string{"split-window", "run it"},
		},
		{
			name:     "vecnet missing",
			socket:   true,
			vecnet:   "",
			wantArgs: []string{"split-window", "run it"},
		},
		{
			name:   "vecnet prints usage and exits 1",
			socket: true,
			vecnet: `printf 'usage: vecnet local ...\n'
printf 'usage: vecnet local ...\n' >&2
exit 1`,
			wantArgs: []string{"split-window", "run it"},
		},
		{
			name:     "vecnet prints a token and exits 1",
			socket:   true,
			vecnet:   "printf '%s\\n' '" + token + "'\nexit 1",
			wantArgs: []string{"split-window", "run it"},
		},
		{
			name:     "home with a space",
			home:     "a home",
			socket:   true,
			vecnet:   "printf '%s\\n' '" + token + "'",
			wantArgs: []string{"split-window", "-e", "VECNET_LAUNCH=" + token, "run it"},
		},
		{
			name:     "vecnet prints note then token",
			socket:   true,
			vecnet:   "printf 'note\\n%s\\n' '" + token + "'",
			wantArgs: []string{"split-window", "run it"},
		},
		{
			name:     "vecnet sleeps 30s",
			socket:   true,
			vecnet:   "exec '" + sleepBin + "' 30",
			wantArgs: []string{"split-window", "run it"},
			maxTime:  10 * time.Second,
		},
	}

	script := "set -euo pipefail\ncommand='run it'\n" + snippet + "\n"

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := localHome(t)
			if tc.home != "" {
				var err error
				if p, err = localapi.PathsFor(filepath.Join(p.Home, tc.home)); err != nil {
					t.Fatal(err)
				}
			}
			if tc.file {
				if err := errors.Join(os.MkdirAll(p.Dir, 0o700), os.WriteFile(p.Socket, nil, 0o600)); err != nil {
					t.Fatal(err)
				}
			}
			if tc.socket {
				if err := os.MkdirAll(p.Dir, 0o700); err != nil {
					t.Fatal(err)
				}
				ln, err := net.Listen("unix", p.Socket)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = ln.Close() })
			}

			binDir := t.TempDir()
			if err := os.Symlink(timeoutBin, filepath.Join(binDir, "timeout")); err != nil {
				t.Fatal(err)
			}
			tmuxScript := "#!/bin/sh\nprintf '%s\\n' \"$@\"\n"
			if err := os.WriteFile(filepath.Join(binDir, "tmux"), []byte(tmuxScript), 0o755); err != nil {
				t.Fatal(err)
			}
			if tc.vecnet != "" {
				body := "#!/bin/sh\n" + tc.vecnet + "\n"
				if err := os.WriteFile(filepath.Join(binDir, "vecnet"), []byte(body), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bashBin, "-c", script)
			cmd.WaitDelay = 2 * time.Second
			cmd.Env = []string{"HOME=" + p.Home, "PATH=" + binDir}
			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr

			start := time.Now()
			err := cmd.Run()
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("snippet failed after %s: %v\nstdout: %q\nstderr: %q", elapsed, err, stdout.String(), stderr.String())
			}
			if stderr.Len() != 0 {
				t.Errorf("stderr = %q, want empty", stderr.String())
			}
			if tc.maxTime > 0 && elapsed >= tc.maxTime {
				t.Errorf("snippet took %s, want under %s", elapsed, tc.maxTime)
			}
			gotOut := stdout.String()
			if !strings.HasSuffix(gotOut, "\n") {
				t.Fatalf("stdout %q lacks trailing newline", gotOut)
			}
			gotArgs := strings.Split(strings.TrimSuffix(gotOut, "\n"), "\n")
			if !slices.Equal(gotArgs, tc.wantArgs) {
				t.Errorf("tmux args = %q, want %q", gotArgs, tc.wantArgs)
			}
		})
	}
}

// extractBashBlock returns the unique fenced ```bash block in doc that contains
// needle.
func extractBashBlock(doc, needle string) (string, error) {
	lines := strings.Split(strings.ReplaceAll(doc, "\r\n", "\n"), "\n")
	var matches []string
	for i := 0; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) != "```bash" {
			continue
		}
		var body []string
		closed := false
		for i++; i < len(lines); i++ {
			if strings.TrimSpace(lines[i]) == "```" {
				closed = true
				break
			}
			body = append(body, lines[i])
		}
		if !closed {
			continue
		}
		block := strings.Join(body, "\n")
		if strings.Contains(block, needle) {
			matches = append(matches, block)
		}
	}
	if len(matches) != 1 {
		return "", fmt.Errorf("docs/connectors/local.md: found %d bash blocks containing %q, want 1", len(matches), needle)
	}
	return matches[0], nil
}
