package cli

// Ownership transitions that need no live Claude process, so they run on
// every platform.

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// claudeTransitionRow is a stored row from an earlier boot: its owner is
// provably gone where the platform can tell.
func claudeTransitionRow(t *testing.T, recipient, session string, pid int) claudeBinding {
	t.Helper()
	dir := t.TempDir()
	return claudeBinding{
		claudeScope: claudeScope{ConfigPath: filepath.Join(dir, "v.toml"), Profile: "p", HubIdentity: claudeTestHubPin,
			HubEndpoint: "https://hub.example.com", Caller: recipient, Recipient: recipient},
		claudeRoot: claudeRoot{ConfigRoot: filepath.Join(dir, "claude"), SessionID: session, ProcessStart: "12",
			BootID: "01234567-89ab-cdef-0123-456789abcdef", PID: pid, UID: 1000},
		Generation: strings.Repeat("a1", 16),
		UpdatedAt:  time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}
}

// After a reboot the owner is gone even when the new process has its pid
// number. Only Linux can prove that; elsewhere the row stays as it is.
func TestClaudeRegistrationTransitionAfterReboot(t *testing.T) {
	for _, session := range []string{"S1", "S2"} {
		row := claudeTransitionRow(t, "peer_A", "S1", 4242)
		doc := claudeDocumentEmpty()
		doc.Bindings = append(doc.Bindings, row)
		root := row.claudeRoot
		root.SessionID, root.BootID = session, "fedcba98-7654-3210-fedc-ba9876543210"
		got, transition, err := claudeRegisterTransition(&doc, row.claudeScope, root, time.Now().UTC())
		if runtime.GOOS != "linux" {
			if err == nil || doc.Bindings[0] != row {
				t.Errorf("session %s: an owner not known to be gone was replaced: %+v", session, doc.Bindings[0])
			}
			continue
		}
		if err != nil || transition != "replaced" || got.claudeRoot != root || got.Generation == row.Generation || doc.Bindings[0] != got {
			t.Errorf("session %s after a reboot: %q %+v %v", session, transition, got, err)
		}
	}
}
