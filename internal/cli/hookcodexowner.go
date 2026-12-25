package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/XertroV/vecnet/internal/platform"
)

func (a *app) codexReservedBy(b codexBinding) string {
	by := fmt.Sprintf("profile %s is bound to thread %s", b.Profile, b.ThreadID)
	config, _ := configPath(a.getenv)
	authority, _ := codexBindingsPath(a.getenv)
	if hint := codexRowHint(b, codexResolvedPath(config), authority); hint != "" {
		return by + ": " + hint
	}
	return by + "; see `vecnet codex bindings`"
}

// legacyHookCaller is who c reads as. An earlier run's verified answer stands while
// the hub, --as and credential are the same, so a run that is rate limited or does
// not own the profile makes no request. Only a peer id will do: a principal without
// --as reads the inboxes of all its peers, and codexBindCaller refuses that.
func (a *app) legacyHookCaller(c *client, state string) (string, error) {
	var s hookState
	raw, err := platform.ReadFile(state) // Replaced atomically, so this needs no lock.
	if err == nil && json.Unmarshal(raw, &s) == nil &&
		s.Hub == normalizeHub(c.base) && s.As == a.as && s.Cred == hookCredential(c.secret) &&
		strings.HasPrefix(s.Caller, "peer_") && (a.as == "" || a.as == s.Caller) {
		return s.Caller, nil
	}
	return a.codexBindCaller(c)
}

// Legacy hooks cannot identify their host reliably. Reserve registered Codex
// recipients even after expiry, and serialize legacy delivery with first bind.
// The caller holds this lock through publication, state commit and auto-ack. A
// hook passes lockShared: the state of its own profile has a lock of its own.
func (a *app) lockLegacyHookRecipient(c *client, lock func(context.Context, string) (func(), error)) (func(), error) {
	path, err := codexBindingsPath(a.getenv)
	if err != nil {
		return nil, err
	}
	if err := platform.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	unlock, err := lockCodexAuthority(a.ctx, path, lock)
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
		// A path that cannot be resolved now is not the one that this run just resolved.
		if reserved, err := statePathForConfig(b.ConfigPath, b.Profile, b.As); err == nil && reserved == state {
			return nil, usageErr("delivery state reserved for Codex; " + a.codexReservedBy(b))
		}
		r := normalizeHub(b.Hub) + "\n" + codexRecipient(b)
		recipients[r] = b
		if normalizeHub(b.Hub) == normalizeHub(c.base) {
			checkIdentity = true
		}
	}
	if checkIdentity {
		caller, err := a.legacyHookCaller(c, state)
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
