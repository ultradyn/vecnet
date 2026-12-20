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

// The audit's own open never waits, even when the name it is handed became
// a FIFO after any check of the name: the open itself is non-blocking, and
// the handle it returns is then set aside for not being a regular file. A
// plain open would block here until a writer came.
func TestHookAuditOpenDoesNotWaitOnAFifo(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "settings.local.json")
	if err := unix.Mkfifo(fifo, 0644); err != nil {
		t.Fatal(err)
	}
	done := make(chan *os.File, 1)
	go func() {
		f, err := hookAuditOpen(fifo)
		if err != nil {
			t.Errorf("open: %v", err)
			return
		}
		done <- f
	}()
	select {
	case f := <-done:
		if info, err := f.Stat(); err != nil || info.Mode().IsRegular() {
			t.Fatalf("a FIFO passed as a regular settings file: %v %v", info, err)
		}
		f.Close()
	case <-time.After(10 * time.Second):
		t.Fatal("waited on a FIFO at the open")
	}
}
