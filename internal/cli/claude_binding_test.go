package cli

// Ownership transitions that need no live Claude process, so they run on
// every platform.

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// claudeTestOtherBoot is a boot id that is neither this host's nor a stored
// row's.
const claudeTestOtherBoot = "fedcba98-7654-3210-fedc-ba9876543210"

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
		UpdatedAt:  time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC),
	}
}

// After a reboot the owner is gone even when the new process has its pid
// number. Only Linux can prove that; elsewhere the row stays as it is. A row
// written since this boot under another boot id belongs to a container or
// another machine that shares the home, so its owner may be live.
func TestClaudeRegistrationTransitionAfterReboot(t *testing.T) {
	for _, session := range []string{"S1", "S2"} {
		for _, rebooted := range []bool{true, false} {
			row := claudeTransitionRow(t, "peer_A", "S1", 4242)
			if !rebooted {
				row.UpdatedAt = time.Now().UTC()
			}
			doc := claudeDocumentEmpty()
			doc.Bindings = append(doc.Bindings, row)
			root := row.claudeRoot
			root.SessionID, root.BootID = session, claudeTestOtherBoot
			got, transition, err := claudeRegisterTransition(&doc, row.claudeScope, root, time.Now().UTC())
			if runtime.GOOS != "linux" || !rebooted {
				if err == nil || doc.Bindings[0] != row {
					t.Errorf("session %s, rebooted %v: an owner not known to be gone was replaced: %+v", session, rebooted, doc.Bindings[0])
				}
				continue
			}
			if err != nil || transition != "replaced" || got.claudeRoot != root || got.Generation == row.Generation || doc.Bindings[0] != got {
				t.Errorf("session %s after a reboot: %q %+v %v", session, transition, got, err)
			}
		}
	}
}

// claudeFullDocument holds one row per slot, oldest last, and gives the
// recipient in slot 9 the canary.
func claudeFullDocument(t *testing.T) claudeBindingsFile {
	t.Helper()
	doc := claudeDocumentEmpty()
	for i := range claudeBindingsMax {
		row := claudeTransitionRow(t, fmt.Sprintf("peer_%026d", i+1), fmt.Sprintf("S%d", i), 4200+i)
		row.UpdatedAt = row.UpdatedAt.Add(-time.Duration(i) * time.Hour)
		doc.Bindings = append(doc.Bindings, row)
	}
	doc.Canary = append(doc.Canary, doc.Bindings[9].claudeScope)
	if err := claudeDocumentValidate(doc); err != nil {
		t.Fatalf("the full fixture is itself invalid: %v", err)
	}
	return doc
}

// A full registry makes room by dropping the oldest row whose process is
// gone, and keeps live owners and the canary holder.
func TestClaudeRegistrationFullRegistry(t *testing.T) {
	newcomer := claudeTransitionRow(t, "peer_00000000000000000000000099", "NEW", 9999)
	claim := func(doc *claudeBindingsFile) error {
		_, _, err := claudeRegisterTransition(doc, newcomer.claudeScope, newcomer.claudeRoot, time.Now().UTC())
		if err == nil {
			err = claudeDocumentValidate(*doc)
		}
		return err
	}
	has := func(doc claudeBindingsFile, recipient string) bool {
		for _, b := range doc.Bindings {
			if b.Recipient == recipient {
				return true
			}
		}
		return false
	}
	const full = "claude registry is full"

	if runtime.GOOS != "linux" {
		doc := claudeFullDocument(t)
		if err := claim(&doc); err == nil || !strings.Contains(err.Error(), full) || len(doc.Bindings) != claudeBindingsMax {
			t.Fatalf("a full registry with no provably exited owner = %v, %d rows", err, len(doc.Bindings))
		}
		return
	}

	// The oldest row belongs to a live process, so the next oldest goes.
	doc := claudeFullDocument(t)
	last := &doc.Bindings[claudeBindingsMax-1]
	last.PID, last.ProcessStart, last.BootID = os.Getpid(), procStart(os.Getpid()), claudeBootID()
	live, evicted := last.Recipient, doc.Bindings[claudeBindingsMax-2].Recipient
	if err := claim(&doc); err != nil {
		t.Fatalf("a full registry with exited owners refused a new recipient: %v", err)
	}
	if len(doc.Bindings) != claudeBindingsMax || has(doc, evicted) || !has(doc, live) || !has(doc, newcomer.Recipient) {
		t.Fatalf("the wrong row was dropped: %+v", doc.Bindings)
	}

	// Rows written since this boot under another boot id may have live owners.
	doc = claudeFullDocument(t)
	for i := range doc.Bindings {
		doc.Bindings[i].UpdatedAt = time.Now().UTC().Add(-time.Duration(i) * time.Millisecond)
	}
	if err := claim(&doc); err == nil || !strings.Contains(err.Error(), full) || len(doc.Bindings) != claudeBindingsMax {
		t.Fatalf("a full registry of owners with another boot id = %v, %d rows", err, len(doc.Bindings))
	}

	// Below the limit nothing is dropped.
	doc = claudeFullDocument(t)
	doc.Bindings = doc.Bindings[:claudeBindingsMax-1]
	if err := claim(&doc); err != nil || len(doc.Bindings) != claudeBindingsMax {
		t.Fatalf("a registry with room = %v, %d rows", err, len(doc.Bindings))
	}

	// Only the canary holder has exited: refuse, and change nothing.
	doc = claudeFullDocument(t)
	for i := range doc.Bindings {
		if i != 9 {
			doc.Bindings[i].PID, doc.Bindings[i].ProcessStart, doc.Bindings[i].BootID = os.Getpid(), procStart(os.Getpid()), claudeBootID()
		}
	}
	if err := claim(&doc); err == nil || !strings.Contains(err.Error(), full) || !has(doc, doc.Canary[0].Recipient) || len(doc.Bindings) != claudeBindingsMax {
		t.Fatalf("a registry of live owners and the canary holder = %v, %d rows", err, len(doc.Bindings))
	}
}
