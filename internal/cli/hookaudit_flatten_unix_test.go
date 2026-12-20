//go:build unix

package cli

import (
	"path/filepath"
	"strings"
	"testing"
)

// An executable path comes from a settings file. It reaches the terminal as
// one safe line, whatever control characters the file holds: the handler is
// matched, the path is unquoted, and the warning flattens it. (Unix alone:
// Windows refuses a path holding control characters before it can be
// reported missing, so the warning's input cannot carry them there.)
func TestClaudeHookProblemsFlattensExecutable(t *testing.T) {
	_, getenv := hookAuditEnv(t, "p")
	root := t.TempDir()
	t.Chdir(root)
	// The file holds the escapes; the handler's command holds the characters.
	bin := filepath.Join(t.TempDir(), "gone\x1b[31m\nnext line", "vecnet")
	hookAuditProject(t, root, hookAuditStanza(bin, "p", "", hookAuditAll))
	warning := oneHookProblem(t, claudeHookProblems(getenv, "p"))
	hookAuditWant(t, warning, "cannot run:", "gone [31m next line", "vecnet does not exist")
	if strings.ContainsAny(warning, "\n\r\x1b") {
		t.Fatalf("warning carries control characters: %q", warning)
	}
}
