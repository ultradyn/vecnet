//go:build !linux

package cli

// Nonqualified platforms return a typed refusal with no partially trusted
// binding: every platform needs its own qualified peer identity and
// lifecycle evidence before registration can exist there.
func validateClaudeRoot(root claudeRoot) error { return errClaudeUnsupported }

func claudeRootAncestry(root claudeRoot) error { return errClaudeUnsupported }

// claudeSessionRecordValid has no session registry evidence to check here.
func claudeSessionRecordValid(root claudeRoot) error { return errClaudeUnsupported }

// claudeProcessFenced fails closed: without qualified platform evidence no
// transition that requires fencing may proceed.
func claudeProcessFenced(b claudeBinding) bool { return false }

// claudePIDNamespace is a Linux notion.
func claudePIDNamespace() string { return "" }

// claudeBootID reports no boot identity here, so the setup path's evidence
// builder returns the same typed unsupported refusal as validateClaudeRoot.
func claudeBootID() string { return "" }

// Without qualified platform evidence no heartbeat can name a live writer
// and no singleton probe can confirm the shared host, so status fails closed.
func claudeProcessIs(pid int, start string) error { return errClaudeUnsupported }

func claudeSingletonHeld(lock string) (held, known bool) { return false, true }

// Without platform process evidence no root is proven, which is a refusal and
// not something that could not be read for a moment.
func claudeRootLive(root claudeRoot) error { return errClaudeUnsupported }
