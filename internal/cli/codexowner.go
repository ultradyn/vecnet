package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/XertroV/vecnet/internal/platform"
)

var codexGeneration = regexp.MustCompile(`^[0-9a-f]{32}$`)

func canonicalCodexPath(path string) (string, error) {
	p, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return platform.Canonical(p)
}

// codexOwnerChanged marks the owner errors that no retry can end: the bindings file
// is gone, or was read whole, is valid and does not name the owner. Every other
// error, such as a file that cannot be opened, tells nothing about the owner.
// codexOwner also marks a binding that only expired, unless it is asked for cleanup.
type codexOwnerChanged struct{ error }

func (e codexOwnerChanged) Unwrap() error { return e.error }

func codexReadError(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return codexOwnerChanged{err}
	}
	return err
}

// Caller holds the authority's lock until all effects have completed. Every row
// is validated: an invalid or conflicting authority cannot grant partial access.
func (a *app) codexOwner(o opts, now time.Time, cleanup ...bool) (codexBinding, error) {
	var none codexBinding
	if !codexThreadID.MatchString(o.str("thread")) || !codexGeneration.MatchString(o.str("expect-generation")) || !filepath.IsAbs(o.str("codex-home")) {
		return none, codexOwnerChanged{usageErr("unverifiable Codex ownership; run codex setup")} // No file can name it.
	}
	path, err := codexBindingsPath(a.getenv)
	if err != nil {
		return none, err
	}
	file, err := readCodexAuthority(path)
	if err != nil {
		return none, codexReadError(err)
	}
	config, err := configPath(a.getenv)
	if err != nil {
		return none, err
	}
	config = codexResolvedPath(config)
	recipients, threads := map[string]bool{}, map[string]bool{}
	var found *codexBinding
	for _, b := range file.Bindings {
		if !codexGeneration.MatchString(b.Generation) || !codexThreadID.MatchString(b.ThreadID) || b.Profile == "" || b.Caller == "" || b.Hub == "" || !filepath.IsAbs(b.ConfigPath) || !filepath.IsAbs(b.CodexHome) || b.ExpiresAt.IsZero() {
			return none, usageErr("legacy or invalid Codex binding; explicitly bind again")
		}
		recipient := normalizeHub(b.Hub) + "\n" + codexRecipient(b)
		thread := b.CodexHome + "\n" + b.ThreadID
		if recipients[recipient] || threads[thread] {
			return none, usageErr("conflicting Codex ownership")
		}
		recipients[recipient], threads[thread] = true, true
		if b.ConfigPath == config && b.Profile == a.namedProfile() && b.As == a.as {
			if found != nil {
				return none, usageErr("conflicting Codex profile")
			}
			copy := b
			found = &copy
		}
	}
	if found == nil {
		for _, b := range file.Bindings {
			if b.Generation == o.str("expect-generation") { // Its config now leads elsewhere.
				if err := codexRowUsable(b, config, path); err != nil {
					return none, err
				}
			}
		}
		return none, codexOwnerChanged{usageErr("Codex owner not registered")}
	}
	b := *found
	if b.ConfigPath != config || !codexSamePath(b.CodexHome, o.str("codex-home")) || b.ThreadID != o.str("thread") || b.Generation != o.str("expect-generation") || b.Hub != normalizeHub(o.str("expect-hub")) || b.Caller != o.str("expect-caller") || (!(len(cleanup) > 0 && cleanup[0]) && !now.Before(b.ExpiresAt)) {
		return none, codexOwnerChanged{usageErr("Codex ownership changed or expired")}
	}
	if err := codexRowUsable(b, config, path); err != nil {
		return none, err
	}
	return b, nil
}

// codexEndedOwner is a binding that was removed or replaced, as its connector
// recorded it. It owns nothing any more: the caller may only record a receipt
// for the accepted claim that it left behind.
func (a *app) codexEndedOwner(o opts) (codexBinding, error) {
	var none codexBinding
	if a.namedProfile() == "" || !codexThreadID.MatchString(o.str("thread")) || !codexGeneration.MatchString(o.str("expect-generation")) || !filepath.IsAbs(o.str("codex-home")) || !hookID.MatchString(o.str("expect-caller")) {
		return none, usageErr("incomplete owner of an ended Codex binding")
	}
	path, err := codexBindingsPath(a.getenv)
	if err != nil {
		return none, err
	}
	file, err := readCodexAuthority(path)
	if err != nil {
		return none, err
	}
	for _, b := range file.Bindings {
		if b.Generation == o.str("expect-generation") {
			return none, usageErr("this Codex binding has not ended; settle without --ended")
		}
	}
	config, err := configPath(a.getenv)
	if err != nil {
		return none, err
	}
	return codexBinding{ConfigPath: codexResolvedPath(config), Generation: o.str("expect-generation"), Profile: a.namedProfile(), As: a.as, Hub: normalizeHub(o.str("expect-hub")), Caller: o.str("expect-caller"), CodexHome: o.str("codex-home"), ThreadID: o.str("thread")}, nil
}

// lockCodexAuthority locks the bindings at path. Every user of that lock takes it
// here: hooks with lockShared, everybody else with lockPath. Who waits for it holds
// the gate, so hooks that keep overlapping cannot keep a binding change out. An older
// vecnet knows no gate and takes the lock alone.
func lockCodexAuthority(ctx context.Context, path string, lock func(context.Context, string) (func(), error)) (func(), error) {
	open, err := lockPath(ctx, path+".lock.gate")
	if err == nil {
		defer open()
	} else if !unwritable(err) { // without a gate only the order is lost
		return nil, err
	}
	return lock(ctx, path+".lock")
}

func (a *app) lockCodexOwner() (string, func(), error) {
	path, err := codexBindingsPath(a.getenv)
	if err != nil {
		return "", nil, err
	}
	// Missing authority must not create one through a delivery operation.
	if _, err := readCodexBindings(path); err != nil {
		return "", nil, codexReadError(err)
	}
	unlock, err := lockCodexAuthority(a.ctx, path, lockPath)
	return path, unlock, err
}

type codexPendingSend struct {
	Owner   codexBinding `json:"owner"`
	Claim   string       `json:"claim"`
	Attempt string       `json:"attempt"`
}

func codexUpdateState(ctx context.Context, path string, allowMissing bool, fn func(*hookState) error) error {
	err := (stateFile{path}).updateMode(ctx, fn, true, allowMissing)
	if err != nil {
		if damage := codexStateDamage(path); damage != nil {
			return damage
		}
	}
	return err
}

// codexStateDamage names a delivery state file, or the session file beside it,
// whose content a strict update refuses.
func codexStateDamage(path string) error {
	damaged := func(file string, into any) bool {
		raw, err := platform.ReadFile(file)
		// Missing is a fresh start, and other errors say nothing about the content.
		return err == nil && (validateCodexStateJSON(raw) != nil || json.Unmarshal(raw, into) != nil)
	}
	file := path
	if !damaged(path, new(hookState)) {
		if file = bindingPath(path); !damaged(file, new(hookBinding)) {
			return nil
		}
	}
	return usageErr("delivery state file " + file + " is damaged; move it to another directory to start afresh (no message is lost, but the first ones after that may wake nobody: look for them in the inbox)")
}

func sameCodexOwner(a, b codexBinding) bool {
	return a.ConfigPath == b.ConfigPath && a.Generation == b.Generation && a.Profile == b.Profile && a.As == b.As && a.Hub == b.Hub && a.Caller == b.Caller && a.CodexHome == b.CodexHome && a.ThreadID == b.ThreadID
}

func codexPendingPath(path string, b codexBinding) string {
	return path + "." + b.Generation + ".pending"
}
func codexHasPending(path string, b codexBinding) bool {
	if b.Generation == "" {
		return false
	}
	_, err := os.Lstat(codexPendingPath(path, b))
	return !errors.Is(err, os.ErrNotExist)
}

// errCodexOtherState says that the config of a binding is not where it was, and that the
// state found there is another profile's. It can hold no claim of the binding.
var errCodexOtherState = usageErr("the delivery state there belongs to another profile")

// Under the authority lock, return definitely unsent work to the shared replay
// queue before transferring ownership. Accepted and ambiguous sends stay shown.
func (a *app) codexTransferClaims(b codexBinding) error {
	if !filepath.IsAbs(b.ConfigPath) {
		return nil // Nothing says where its state is, and the default config's is not its own.
	}
	path, err := a.codexOwnerStatePath(b)
	if err != nil {
		if codexConfigProblem(b) != "" {
			return nil // Its state is out of reach too. codexStartCursor hands the claims back if it returns.
		}
		return err
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return codexUpdateState(a.ctx, path, false, func(s *hookState) error {
		// The hub may differ: a monitor moves the state with the hub, and the
		// generation below still names exactly this binding's claims.
		if s.Hub != "" && (s.Caller != b.Caller || s.As != b.As) {
			if codexConfigProblem(b) != "" {
				return errCodexOtherState
			}
			return usageErr("delivery state identity changed; explicit recovery required")
		}
		codexHandBack(s, func(r claimRef) bool { return r.Generation == b.Generation })
		return nil
	})
}

// codexHandBack returns the ended claims that Codex did not accept to the replay
// queue. The caller knows that none of them has an unresolved send.
func codexHandBack(s *hookState, ended func(claimRef) bool) {
	kept := make([]claimRef, 0, len(s.Claims))
	for _, r := range s.Claims {
		if r.Accepted || !ended(r) {
			kept = append(kept, r)
			continue
		}
		s.Shown = slices.DeleteFunc(s.Shown, func(id string) bool { return id == r.ID })
		s.Replay = append(s.Replay, replayRef{ID: r.ID, After: r.After, Priority: r.Priority, Order: r.Order})
	}
	s.Claims = kept
}

func (a *app) codexAcceptClaim(b codexBinding, nonce string) error {
	path, err := a.codexOwnerStatePath(b)
	if err != nil {
		return err
	}
	return codexUpdateState(a.ctx, path, false, func(s *hookState) error {
		if s.Hub != b.Hub || s.Caller != b.Caller || s.As != b.As {
			return usageErr("delivery state identity changed")
		}
		found := false
		for i := range s.Claims {
			if s.Claims[i].Generation == b.Generation && s.Claims[i].Claim == nonce {
				s.Claims[i].Accepted = true
				found = true
			}
		}
		if !found {
			return usageErr("accepted claim missing; explicit recovery required")
		}
		return nil
	})
}

func (a *app) codexOwnerStatePath(b codexBinding) (string, error) {
	return statePath(func(key string) string {
		if key == "VECNET_CONFIG" {
			return b.ConfigPath
		}
		return a.getenv(key)
	}, b.Profile, b.As)
}

func (a *app) codexClaimEligible(b codexBinding, nonce string) error {
	path, err := a.codexOwnerStatePath(b)
	if err != nil {
		return err
	}
	unlock, err := lockPath(a.ctx, path+".lock")
	if err != nil {
		return err
	}
	defer unlock()
	if err := codexStateDamage(path); err != nil {
		return err
	}
	raw, err := platform.ReadFile(path)
	if err != nil {
		return err
	}
	var s hookState
	if err := json.Unmarshal(raw, &s); err != nil {
		return err
	}
	if s.Hub != b.Hub || s.Caller != b.Caller || s.As != b.As {
		return usageErr("delivery state belongs to another identity")
	}
	found := false
	for _, r := range s.Claims {
		if r.Claim == nonce && r.Generation == b.Generation {
			if r.Accepted {
				return usageErr("claim already accepted")
			}
			found = true
		}
	}
	if !found {
		return usageErr("no eligible claim for this owner")
	}
	return nil
}

// guard fences the actual RPC, not just its preceding poll. Its private marker
// survives a lost response or connector crash; an ambiguous send blocks handoff
// until exact-thread receipt recovery settles it. EOF is deliberately ambiguous.
func (a *app) cmdCodexGuard(args []string, nowTime func() time.Time, settle bool) error {
	o, err := parseFlags("codex guard", args, map[string]flagKind{"thread": strFlag, "codex-home": strFlag, "expect-generation": strFlag, "expect-hub": strFlag, "expect-caller": strFlag, "claim": strFlag, "attempt": strFlag, "outcome": strFlag, "receipt-key": strFlag, "delivery-ids": strFlag, "unmarked": boolFlag, "ended": boolFlag})
	if err != nil {
		return err
	}
	if len(o.pos) != 0 || !hookID.MatchString(o.str("claim")) || !hookID.MatchString(o.str("attempt")) {
		return usageErr("invalid Codex guard claim")
	}
	if settle && o.str("outcome") != "accepted" && o.str("outcome") != "rejected" {
		return usageErr("settle requires --outcome accepted or rejected from exact-thread recovery")
	}
	receipt := o.has("receipt-key") || o.has("delivery-ids")
	if receipt && (!settle || o.str("outcome") != "accepted" || !o.has("receipt-key") || !o.has("delivery-ids")) {
		return usageErr("receipt settlement requires accepted outcome, exact key and delivery set")
	}
	if o.has("unmarked") && !receipt {
		return usageErr("--unmarked settles a claim that has no send mark by its receipt; pass --receipt-key and --delivery-ids")
	}
	ended := o.has("ended")
	if ended && (!receipt || o.has("unmarked")) {
		return usageErr("--ended settles an accepted send of a removed binding by its receipt; pass --receipt-key and --delivery-ids")
	}
	ctx, cancel := context.WithTimeout(a.ctx, 30*time.Second)
	defer cancel()
	worker := *a
	worker.ctx = ctx
	worker.inHook = true
	path, unlock, err := worker.lockCodexOwner()
	if err != nil {
		return err
	}
	defer unlock()
	owner := func() (codexBinding, error) { return worker.codexOwner(o, nowTime(), settle) }
	if ended {
		owner = func() (codexBinding, error) { return worker.codexEndedOwner(o) }
	}
	b, err := owner()
	if err != nil {
		return err
	}
	c, _, _, err := worker.connect()
	if err != nil {
		return err
	}
	caller, err := worker.codexBindCaller(c)
	if err != nil {
		return err
	}
	if normalizeHub(c.base) != b.Hub || caller != b.Caller {
		return usageErr("Codex identity changed")
	}
	if _, err := owner(); err != nil {
		return err
	}
	pendingPath := codexPendingPath(path, b)
	if settle {
		raw, err := readPrivateCodexStatus(pendingPath)
		missing := errors.Is(err, os.ErrNotExist)
		if err != nil && !missing {
			return err
		}
		if missing && !receipt {
			return nil
		}
		var pending codexPendingSend
		if !missing {
			if err := validateCodexStateJSON(raw); err != nil {
				return err
			}
			if json.Unmarshal(raw, &pending) != nil || !sameCodexOwner(pending.Owner, b) || pending.Claim != o.str("claim") || pending.Attempt != o.str("attempt") {
				return usageErr("unresolved Codex send belongs to another claim")
			}
		}
		if receipt {
			if err := worker.codexRecordReceipt(b, o.str("claim"), o.str("receipt-key"), o.str("delivery-ids"), missing && !o.has("unmarked")); err != nil {
				if ended && errors.As(err, new(codexUnprovenReceipt)) {
					return hookWrite(ctx, a.stdout, []byte("{\"unproven\":true}\n"))
				}
				return err
			}
		} else if o.str("outcome") == "accepted" {
			if err := worker.codexAcceptClaim(b, o.str("claim")); err != nil {
				return err
			}
		}
		if missing {
			return nil
		}
		return removeCodexPending(pendingPath)
	}
	if codexHasPending(path, b) {
		return usageErr("unresolved Codex send requires receipt recovery")
	}
	if err := worker.codexClaimEligible(b, o.str("claim")); err != nil {
		return err
	}
	raw, _ := json.Marshal(codexPendingSend{Owner: b, Claim: o.str("claim"), Attempt: o.str("attempt")})
	if err := writeCodexDurable(pendingPath, raw); err != nil {
		return err
	}
	if err := hookWrite(ctx, a.stdout, []byte("{\"ready\":true}\n")); err != nil {
		return err
	}
	done := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(a.stdin)
		scanner.Buffer(make([]byte, 128), 1024)
		if scanner.Scan() {
			done <- scanner.Text()
		} else {
			done <- ""
		}
	}()
	select {
	case outcome := <-done:
		if outcome == "accepted" {
			if err := worker.codexAcceptClaim(b, o.str("claim")); err != nil {
				return err
			}
		}
		if outcome == "accepted" || outcome == "rejected" {
			return removeCodexPending(pendingPath)
		}
		return nil
	case <-ctx.Done():
		return fmt.Errorf("Codex guard timed out; send needs receipt recovery")
	}
}
