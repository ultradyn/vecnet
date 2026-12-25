package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/XertroV/vecnet/internal/platform"
)

func (a *app) codexReservedBy(b codexBinding) string {
	by := fmt.Sprintf("profile %s is bound to thread %s", b.Profile, b.ThreadID)
	config, _ := configPath(a.getenv)
	if hint := codexRowHint(b, codexResolvedPath(config)); hint != "" {
		return by + ": " + hint
	}
	return by + "; see `vecnet codex bindings`"
}

// Legacy hooks cannot identify their host reliably. Reserve registered Codex
// recipients even after expiry, and serialize legacy delivery with first bind.
// The caller holds this lock through publication, state commit and auto-ack.
func (a *app) lockLegacyHookRecipient(c *client) (func(), error) {
	path, err := codexBindingsPath(a.getenv)
	if err != nil {
		return nil, err
	}
	if err := platform.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	unlock, err := lockPath(a.ctx, path+".lock")
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			unlock()
		}
	}()
	file, err := readCodexAuthority(path)
	if errors.Is(err, os.ErrNotExist) {
		ok = true
		return unlock, nil
	}
	if err != nil {
		return nil, err
	}
	checkIdentity := false
	recipients := map[string]codexBinding{}
	state, err := statePath(a.getenv, a.namedProfile(), a.as)
	if err != nil {
		return nil, err
	}
	for _, b := range file.Bindings {
		reserved, err := statePathForConfig(b.ConfigPath, b.Profile, b.As)
		if err != nil && !errors.Is(err, syscall.ENOTDIR) { // Under a file there is no state to share.
			return nil, fmt.Errorf("cannot tell whether delivery state is reserved for Codex: %w; %s", err, a.codexReservedBy(b))
		}
		if reserved == state {
			return nil, usageErr("delivery state reserved for Codex; " + a.codexReservedBy(b))
		}
		r := normalizeHub(b.Hub) + "\n" + codexRecipient(b)
		recipients[r] = b
		if normalizeHub(b.Hub) == normalizeHub(c.base) {
			checkIdentity = true
		}
	}
	if checkIdentity {
		caller, err := a.codexBindCaller(c)
		if err != nil {
			return nil, err
		}
		recipient := caller
		if a.as != "" {
			recipient = a.as
		}
		if b, ok := recipients[normalizeHub(c.base)+"\n"+recipient]; ok {
			return nil, usageErr("recipient reserved for Codex automatic delivery; " + a.codexReservedBy(b))
		}
	}
	ok = true
	return unlock, nil
}
