package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/XertroV/vecnet/internal/platform"
)

const shownWindow = 1024

// hookState is shared by `vecnet hook` and `watch --for-monitor`. Hub,
// Caller, As and Cred bind it to one identity (PROTOCOL §13.9): Hub is the
// normalized hub URL, Caller the authenticated peer id (the principal id for
// a principal credential) from GET /v1/peers/me, As the --as peer, and Cred
// a fingerprint of the credential that Caller was verified for. A state
// without Hub predates binding.
//
// hookBinding (hooksession.go) binds the profile's hook to one Claude Code
// session (PROTOCOL §13.9, issue 38). It is stored in its own file beside
// the state, never in it: a vecnet from before binding rewrites the state
// file with only the fields it knows, which would silently unbind it.
type hookState struct {
	Hub        string      `json:"hub,omitempty"`
	Caller     string      `json:"caller,omitempty"`
	As         string      `json:"as,omitempty"`
	Cred       string      `json:"cred,omitempty"`
	AppCursor  string      `json:"app_cursor,omitempty"`
	Replay     []replayRef `json:"replay,omitempty"`
	Claims     []claimRef  `json:"claims,omitempty"`
	PollCursor string      `json:"poll_cursor,omitempty"`
	Shown      []string    `json:"shown"`
	// Displayed is positive output/receipt proof. Shown may be only a reservation.
	Displayed []string `json:"displayed,omitempty"`
	// BacklogClear is proof that no undisplayed delivery lies between the hub's
	// acked cursor and PollCursor, so --auto-ack may ack. Absent, as in a state
	// written before this field, means not proved.
	BacklogClear     bool      `json:"backlog_clear,omitempty"`
	LastPostToolPoll time.Time `json:"last_post_tool_poll,omitzero"`
	// PollStalls counts the hook runs in a row that used up their time. It sets
	// how long tool hooks leave the hub alone (hookPause).
	PollStalls int `json:"poll_stalls,omitempty"`
	// PollShort says that the last hook run had no time to read to the end of the
	// log, so the next one asks for a whole page at once.
	PollShort hookMark `json:"poll_short,omitempty"`
	// PollSmall says that a run's time was up before it had one event of such a page:
	// the page was too much for it, or the hub did not answer. The runs then ask for a
	// small one first, whatever PollShort says. AppSmall says it for the claims of the
	// Codex app-server, which read from cursors of their own.
	PollSmall   hookMark `json:"poll_small,omitempty"`
	AppSmall    hookMark `json:"app_small,omitempty"`
	hookBinding `json:"-"`
}

// hookMark is a hint. A value of another type counts as not set: it must not cost
// the state its cursors and shown ids.
type hookMark bool

func (m *hookMark) UnmarshalJSON(raw []byte) error {
	*m = string(raw) == "true"
	return nil
}

// bindingPath is the binding file beside a state file: <key>+session.json.
// '+' never appears in a state key (statePath), so it cannot collide.
func bindingPath(statePath string) string {
	return strings.TrimSuffix(statePath, ".json") + "+session.json"
}

// normalizeHub canonicalises a hub URL for identity comparison: lower-case
// scheme and host, no default port, no trailing slash.
func normalizeHub(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return strings.TrimRight(strings.ToLower(strings.TrimSpace(raw)), "/")
	}
	scheme, host := strings.ToLower(u.Scheme), strings.ToLower(u.Host)
	if (scheme == "https" && strings.HasSuffix(host, ":443")) || (scheme == "http" && strings.HasSuffix(host, ":80")) {
		host = host[:strings.LastIndexByte(host, ':')]
	}
	return scheme + "://" + host + strings.TrimRight(u.Path, "/")
}

// hookCredential fingerprints a secret: a changed fingerprint means the
// caller must be verified again. The secret itself is never stored.
func hookCredential(secret string) string {
	sum := sha256.Sum256([]byte("vecnet-hook-cred\x00" + secret))
	return fmt.Sprintf("%x", sum[:8])
}

func (s *hookState) has(deliveryID string) bool {
	return slices.Contains(s.Shown, deliveryID) || slices.Contains(s.Displayed, deliveryID) ||
		slices.ContainsFunc(s.Claims, func(r claimRef) bool { return r.ID == deliveryID })
}

// recordDisplay records positive proof only. Callers must verify identity and
// complete output (or an exact receipt) under the shared lock first. It does
// not release claims or retire replay: those require their own exact checks.
func (s *hookState) recordDisplay(deliveryID string) {
	if deliveryID == "" {
		return
	}
	s.Displayed = slices.DeleteFunc(s.Displayed, func(id string) bool { return id == deliveryID })
	s.Displayed = append(s.Displayed, deliveryID)
	if n := len(s.Displayed) - shownWindow; n > 0 {
		// A dropped id left in Shown would read as reserved but never printed,
		// which stops the hook for good. One still claimed must stay.
		dropped := s.Displayed[:n]
		s.Shown = slices.DeleteFunc(s.Shown, func(id string) bool {
			return slices.Contains(dropped, id) && !slices.ContainsFunc(s.Claims, func(r claimRef) bool { return r.ID == id })
		})
		s.Displayed = s.Displayed[n:]
	}
}

// claim retains delivery ids in arrival order; cursors are never compared.
func (s *hookState) claim(deliveryID string) bool {
	if s.has(deliveryID) {
		return false
	}
	s.Shown = append(s.Shown, deliveryID)
	if len(s.Shown) > shownWindow {
		s.Shown = s.Shown[len(s.Shown)-shownWindow:]
	}
	return true
}

type stateFile struct{ path string }

var stateComponent = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

func statePath(getenv func(string) string, profile, as string) (string, error) {
	config, err := configPath(getenv)
	if err != nil {
		return "", err
	}
	return statePathForConfig(config, profile, as)
}

// Derive state from the config location before resolving symlinks: a config
// alias can read different credentials while still sharing its neighbor state.
func statePathForConfig(config, profile, as string) (string, error) {
	component := func(s string) string {
		if stateComponent.MatchString(s) {
			return s
		}
		sum := sha256.Sum256([]byte(s))
		return fmt.Sprintf("x-%x", sum[:8])
	}
	base := component(profile)
	if as != "" {
		base += "@" + component(as)
	}
	path, err := filepath.Abs(filepath.Join(filepath.Dir(config), "state", base+".json"))
	if err != nil {
		return "", err
	}
	// Resolve existing ancestors too, so directory aliases share a reservation
	// even before the state file has been created.
	ancestor := path
	suffix := ""
	for {
		canonical, err := filepath.EvalSymlinks(ancestor)
		if err == nil {
			return filepath.Join(canonical, suffix), nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(ancestor)
		if parent == ancestor {
			return "", err
		}
		suffix = filepath.Join(filepath.Base(ancestor), suffix)
		ancestor = parent
	}
}

var errStateBusy = errors.New("vecnet: state file busy")

// update serializes the complete read/modify/atomic-write transaction with
// other processes as well as other stateFile values in this process.
func (f stateFile) update(ctx context.Context, fn func(*hookState) error) error {
	return f.updateMode(ctx, fn, false, true)
}

func (f stateFile) updateMode(ctx context.Context, fn func(*hookState) error, strict, allowMissing bool) error {
	write := writeFileAtomic
	if strict {
		write = writeCodexDurable
	}
	return f.updateBy(ctx, fn, strict, allowMissing, write)
}

// updateBy is updateMode with another writer for the changed files.
func (f stateFile) updateBy(ctx context.Context, fn func(*hookState) error, strict, allowMissing bool, write func(string, []byte) error) error {
	if err := platform.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
		return err
	}
	unlock, err := lockPath(ctx, f.path+".lock")
	if err != nil {
		return err
	}
	defer unlock()
	var s hookState
	raw, err := platform.ReadFile(f.path)
	original := raw
	stateExisted := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if strict {
		if errors.Is(err, os.ErrNotExist) && !allowMissing {
			return err
		}
		if err == nil {
			if validateCodexStateJSON(raw) != nil {
				return usageErr("corrupt delivery state; explicit recovery required")
			}
		}
	}
	if json.Unmarshal(raw, &s) != nil {
		if strict && err == nil {
			return usageErr("corrupt delivery state; explicit recovery required")
		}
		s = hookState{}
	}
	// The binding file wins; without one, adopt a binding that 8631cc0
	// kept inside the state file. Only non-strict callers treat corruption as unbound.
	bpath := bindingPath(f.path)
	braw, err := platform.ReadFile(bpath)
	bindingExisted := err == nil
	switch {
	case err == nil:
		if strict {
			if validateCodexStateJSON(braw) != nil {
				return usageErr("corrupt hook binding; explicit recovery required")
			}
		}
		if json.Unmarshal(braw, &s.hookBinding) != nil {
			if strict {
				return usageErr("corrupt hook binding; explicit recovery required")
			}
			s.hookBinding = hookBinding{}
		}
	case errors.Is(err, os.ErrNotExist):
		if json.Unmarshal(raw, &s.hookBinding) != nil {
			if strict && stateExisted {
				return usageErr("corrupt embedded hook binding; explicit recovery required")
			}
			s.hookBinding = hookBinding{}
		}
	default:
		return err
	}
	beforeBinding, _ := json.Marshal(s.hookBinding)
	if err := fn(&s); err != nil {
		return err
	}
	nb, err := json.Marshal(s.hookBinding)
	if err != nil {
		return err
	}
	if !bytes.Equal(nb, braw) && (!strict || !bindingExisted || !bytes.Equal(nb, beforeBinding)) {
		if err := write(bpath, nb); err != nil {
			return err
		}
	}
	raw, err = json.Marshal(s)
	if err != nil {
		return err
	}
	if strict && stateExisted {
		// Preserve future metadata while updating known fields, including removals
		// encoded by omitempty. Never normalize or discard unread replay metadata.
		var prior, current map[string]json.RawMessage
		if err := json.Unmarshal(original, &prior); err != nil {
			return err
		}
		if err := json.Unmarshal(raw, &current); err != nil {
			return err
		}
		for _, key := range []string{"replay", "claims"} {
			if value, ok := current[key]; ok {
				value, err = preserveStateRefMetadata(stateField(prior, key), value, key == "claims")
				if err != nil {
					return err
				}
				current[key] = value
			}
		}
		for key := range prior {
			for _, known := range []string{"hub", "caller", "as", "cred", "app_cursor", "replay", "claims", "poll_cursor", "shown", "displayed", "backlog_clear", "last_post_tool_poll", "poll_stalls", "poll_short", "poll_small", "app_small"} {
				if strings.EqualFold(key, known) {
					delete(prior, key)
					break
				}
			}
		}
		for key, value := range current {
			prior[key] = value
		}
		raw, err = json.Marshal(prior)
		if err != nil {
			return err
		}
	}
	if err := write(f.path, raw); err != nil {
		return err
	}
	if strict { // a hook's own write is not slowed down
		sweepStateTemps(filepath.Dir(f.path), time.Now())
	}
	return nil
}

func stateField(row map[string]json.RawMessage, name string) json.RawMessage {
	for key, value := range row {
		if strings.EqualFold(key, name) {
			return value
		}
	}
	return nil
}

// Unknown reference metadata follows only the exact existing reference. A new
// claim generation/nonce must not inherit a previous owner's future evidence.
func preserveStateRefMetadata(before, after json.RawMessage, claims bool) (json.RawMessage, error) {
	var old, next []map[string]json.RawMessage
	if len(before) > 0 {
		if err := json.Unmarshal(before, &old); err != nil {
			return nil, err
		}
	}
	if err := json.Unmarshal(after, &next); err != nil {
		return nil, err
	}
	identity := func(row map[string]json.RawMessage) string {
		var id, generation, claim string
		_ = json.Unmarshal(stateField(row, "ID"), &id)
		if claims {
			_ = json.Unmarshal(stateField(row, "Generation"), &generation)
			_ = json.Unmarshal(stateField(row, "Claim"), &claim)
		}
		key, _ := json.Marshal([3]string{id, generation, claim})
		return string(key)
	}
	indexed := map[string]map[string]json.RawMessage{}
	for _, row := range old {
		indexed[identity(row)] = row
	}
	for _, row := range next {
		prior := indexed[identity(row)]
		for key, value := range prior {
			known := false
			fields := []string{"ID", "After", "Priority", "Order"}
			if claims {
				fields = append(fields, "Generation", "Claim", "Accepted")
			}
			for _, field := range fields {
				if strings.EqualFold(key, field) {
					known = true
					break
				}
			}
			if known {
				continue
			}
			if _, exists := row[key]; !exists {
				row[key] = value
			}
		}
	}
	return json.Marshal(next)
}

// claimOne fails open: inability to persist a claim must not lose a delivery.
func (f stateFile) claimOne(ctx context.Context, deliveryID string) bool {
	return f.claimFor(ctx, nil, deliveryID)
}

// claimFor binds the state to id (when non-nil) before claiming, so a
// shown-set left by another identity cannot suppress this one's deliveries.
func (f stateFile) claimFor(ctx context.Context, id *hookIdentity, deliveryID string) bool {
	claimed := false
	err := f.update(ctx, func(s *hookState) error {
		if id != nil {
			s.bind(*id)
		}
		claimed = s.claim(deliveryID)
		return nil
	})
	return err != nil || claimed
}

// hookIdentity is who a hook or watch run reads the stream as.
type hookIdentity struct{ Hub, Caller, As, Cred string }

// bind ties s to id. A different hub or --as, or a different verified
// caller, discards the poll cursor and shown ids, so the hook takes its
// first-run path (summary, then the log head); it reports that reset. A
// state from before binding adopts id once. An unverified caller (id.Caller
// "") neither resets nor records the credential, so the next run asks again.
func (s *hookState) bind(id hookIdentity) bool {
	reset := s.Hub != "" && (s.Hub != id.Hub || s.As != id.As || (s.Caller != "" && id.Caller != "" && s.Caller != id.Caller))
	if reset {
		s.PollCursor, s.Shown, s.Caller, s.Cred = "", nil, "", ""
		s.Displayed = nil
		s.AppCursor, s.Replay, s.Claims = "", nil, nil
		s.BacklogClear = false
		s.PollStalls, s.PollShort, s.PollSmall, s.AppSmall = 0, false, false, false
	}
	s.Hub, s.As = id.Hub, id.As
	if id.Caller != "" {
		s.Caller, s.Cred = id.Caller, id.Cred
	}
	return reset
}

// resolveIdentity returns the identity c reads the stream as. An unchanged
// hub, --as and credential still authenticate the recorded caller, so the
// hub is asked (GET /v1/peers/me) only when one of them changed, or when s
// is nil or has no verified caller.
func (a *app) resolveIdentity(c *client, s *hookState) hookIdentity {
	id := hookIdentity{Hub: normalizeHub(c.base), As: a.as, Cred: hookCredential(c.secret)}
	if s != nil && s.Hub == id.Hub && s.As == id.As && s.Cred == id.Cred && s.Caller != "" {
		id.Caller = s.Caller
		return id
	}
	id.Caller = a.whoami(c)
	return id
}

// whoami is the authenticated subject: the peer id, the principal id for a
// principal credential, or monitorOperatorCaller for the operator, who has no
// id; "" when the hub cannot say (PROTOCOL §2.10).
func (a *app) whoami(c *client) string {
	ctx, cancel := context.WithTimeout(a.ctx, 2*time.Second)
	defer cancel()
	var me struct {
		Kind        string `json:"kind"`
		PeerID      string `json:"peer_id"`
		PrincipalID string `json:"principal_id"`
	}
	if c.do(ctx, http.MethodGet, "/v1/peers/me", nil, nil, &me) != nil {
		return ""
	}
	subject := me.PrincipalID
	if me.Kind == "operator" {
		return monitorOperatorCaller
	} else if me.Kind == "peer" {
		subject = me.PeerID
	} else if me.Kind != "principal" {
		return ""
	}
	if !hookID.MatchString(subject) {
		return ""
	}
	return subject
}
