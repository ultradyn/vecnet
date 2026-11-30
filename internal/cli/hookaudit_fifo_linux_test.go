package cli

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Nothing the audit opens may hold a run up: a FIFO where a settings file or
// a repository's .git belongs is passed over without waiting for a writer.
func TestClaudeHookProblemsDoesNotWaitOnAFifo(t *testing.T) {
	_, getenv := hookAuditEnv(t, "p")
	root := t.TempDir()
	t.Chdir(root)
	dir := filepath.Join(root, ".claude")
	hookMkdir(t, dir)
	for _, tc := range []struct{ name, fifo string }{
		{"settings file", filepath.Join(dir, "settings.local.json")},
		{".git entry", filepath.Join(root, ".git")},
	} {
		if err := unix.Mkfifo(tc.fifo, 0644); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		done := make(chan []string, 1)
		go func() { done <- claudeHookProblems(getenv, "p") }()
		select {
		case got := <-done:
			if got != nil {
				t.Fatalf("%s: problems=%v", tc.name, got)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: waited on a FIFO", tc.name)
		}
		if err := os.Remove(tc.fifo); err != nil {
			t.Fatal(err)
		}
	}
}
