package cli

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/hubid"
	"github.com/XertroV/vecnet/internal/platform"
)

// Pins are local trust state, separate from the operator's handwritten config.
type pinRecord struct {
	Hub, Pubkey, PinnedAt, How string
	TofuTriedAt                string      `json:",omitempty"`
	LastMove                   *moveRecord `json:",omitempty"`
}
type moveRecord struct{ From, To, NoticeID, IssuedAt string }

func pinsPath(getenv func(string) string) (string, error) {
	path, err := configPath(getenv)
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(path), "state", "pins.json"), nil
}
func readPins(path string) (map[string]pinRecord, error) {
	m := map[string]pinRecord{}
	raw, err := platform.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]pinRecord{}
	}
	return m, nil
}

// pinsLockWait bounds the wait for another process that holds the pins lock.
// Tests replace it.
var pinsLockWait = 2 * time.Second

func (a *app) updatePins(fn func(map[string]pinRecord) error) error {
	path, err := pinsPath(a.getenv)
	if err != nil {
		return err
	}
	if err = platform.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if err = os.Chmod(filepath.Dir(path), 0700); err != nil {
		return err
	}
	ctx := a.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, pinsLockWait)
	defer cancel()
	unlock, err := lockPath(ctx, path+".lock")
	if err != nil {
		return err
	}
	defer unlock()
	records, err := readPins(path)
	if err != nil {
		return err
	}
	if err = fn(records); err != nil {
		return err
	}
	return writePins(path, records)
}
func writePins(path string, records map[string]pinRecord) error {
	raw, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, raw)
}

// savedPins reads the pins. A caller that decides what a hub has to prove must
// not take its error, which names the file, for "no pin".
func (a *app) savedPins() (map[string]pinRecord, error) {
	path, err := pinsPath(a.getenv)
	if err != nil {
		return nil, err
	}
	records, err := readPins(path)
	if err != nil {
		var file *os.PathError
		if errors.As(err, &file) {
			err = file.Err
		}
		return nil, fmt.Errorf("cannot read the saved hub keys in %s: %w", path, err)
	}
	return records, nil
}
func (a *app) effectivePin(name string, p Profile) (pubkey, how string) {
	records, _ := a.savedPins()
	return pinFrom(records, name, p)
}

// pinFrom is effectivePin for a caller that must tell unreadable pins from
// absent ones and has read them itself.
func pinFrom(records map[string]pinRecord, name string, p Profile) (pubkey, how string) {
	hub, err := hubid.NormalizeURL(p.Hub)
	if err != nil {
		return p.HubPubkey, "config"
	}
	r := records[name]
	if p.HubPubkey != "" {
		if r.Hub == hub && r.Pubkey == p.HubPubkey && r.How != "" {
			return p.HubPubkey, r.How
		}
		return p.HubPubkey, "config"
	}
	if r.Hub == hub && r.Pubkey != "" {
		return r.Pubkey, r.How
	}
	return "", ""
}

// leftHub reports that the profile name has moved since p was read. A first-use
// pin saved then, for the hub of p, would replace the record of that move, which
// other commands look for. The caller holds the pins lock.
func leftHub(config, name string, p Profile) (bool, error) {
	cfg, err := loadConfig(config)
	if err != nil {
		return false, err
	}
	latest, ok := cfg.Profiles[name]
	return ok && latest.Hub != p.Hub, nil
}

func (a *app) ensurePin(name string, p Profile) {
	if a.inHook {
		return
	}
	if pub, _ := a.effectivePin(name, p); pub != "" {
		return
	}
	hub, err := hubid.NormalizeURL(p.Hub)
	if err != nil {
		return
	}
	config, err := configPath(a.getenv)
	if err != nil {
		return
	}
	ctx := a.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	worker := *a
	worker.ctx = ctx
	// Keep the lock while fetching: concurrent commands get one TOFU attempt.
	_ = worker.updatePins(func(records map[string]pinRecord) error {
		r := records[name]
		if r.Hub == hub {
			if r.Pubkey != "" {
				return nil
			}
			if tried, e := time.Parse(time.RFC3339Nano, r.TofuTriedAt); e == nil && time.Since(tried) < 24*time.Hour {
				return nil
			}
		}
		if left, e := leftHub(config, name, p); e != nil || left {
			return e
		}
		now := time.Now().UTC().Format(time.RFC3339Nano)
		doc, _, e := verifyHub(ctx, hub, "", p.AllowInsecureHTTP || a.getenv(insecureEnv) == "1")
		if e != nil {
			records[name] = pinRecord{Hub: hub, TofuTriedAt: now}
			return nil
		}
		records[name] = pinRecord{Hub: hub, Pubkey: doc.Pubkey, PinnedAt: now, How: "tofu"}
		return nil
	})
}

// ensureRelayPin runs only after the relay's request-free startup checks.
// Re-read the profile to preserve its explicit pin and insecure-HTTP opt-in,
// and skip best-effort TOFU if it no longer matches the connected client.
func (a *app) ensureRelayPin(name string, c *client) {
	path, err := configPath(a.getenv)
	if err != nil {
		return
	}
	cfg, err := loadConfig(path)
	if err != nil {
		return
	}
	p, exists := cfg.Profiles[name]
	if !exists || strings.TrimRight(p.Hub, "/") != c.base || p.Secret != c.secret {
		return
	}
	a.ensurePin(name, p)
}

type relocationError struct {
	Code, Reason string
	Err          error // errMoveUnsaved with its cause, errMoveOvertaken, or nil for any other refusal
}

func (e *relocationError) Error() string {
	if errors.Is(e.Err, errMoveUnsaved) {
		return e.Code + ": " + e.Reason + "; retry the command"
	}
	return e.Code + ": " + e.Reason
}
func (e *relocationError) Unwrap() error { return e.Err }

// identityAway reports that a hub gave verifyHub no identity to check, as in an
// outage.
func identityAway(err error) bool {
	var re *relocationError
	return errors.As(err, &re) && (re.Reason == "hub identity unavailable" || re.Reason == "hub did not serve an identity")
}

// hubIdentityLimit bounds one identity request. Tests replace it.
var hubIdentityLimit = 2 * time.Second

// verifyHub uses only public identity data. No redirects or bearer credentials
// can escape to a candidate destination. An empty pin performs first-use proof.
func verifyHub(ctx context.Context, rawURL, pin string, allowInsecure bool) (doc envelope.HubIdentity, rotated bool, err error) {
	return verifyHubAt(ctx, rawURL, pin, allowInsecure, true)
}

// verifyHubAt with matchURL false accepts a served public_url other than
// rawURL (a pinned profile on an alias URL); the challenge proof is still
// checked against the served public_url and the key against the pin.
func verifyHubAt(ctx context.Context, rawURL, pin string, allowInsecure, matchURL bool) (doc envelope.HubIdentity, rotated bool, err error) {
	refuse := func(reason string) (envelope.HubIdentity, bool, error) {
		return envelope.HubIdentity{}, false, &relocationError{Code: "relocation_unverified", Reason: reason}
	}
	if err = checkHubURL(rawURL, allowInsecure); err != nil {
		return refuse("hub URL is not allowed")
	}
	normalized, err := hubid.NormalizeURL(rawURL)
	if err != nil {
		return refuse("invalid hub URL")
	}
	challenge := make([]byte, 32)
	if _, err = rand.Read(challenge); err != nil {
		return refuse("cannot generate identity challenge")
	}
	encoded := base64.RawURLEncoding.EncodeToString(challenge)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, normalized+"/v1/hub/identity?challenge="+url.QueryEscape(encoded), nil)
	if err != nil {
		return refuse("cannot create identity request")
	}
	hc := &http.Client{Timeout: hubIdentityLimit, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := hc.Do(req)
	if err != nil {
		return refuse("hub identity unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return refuse("hub did not serve an identity")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024+1))
	if err != nil || len(raw) > 64*1024 {
		return refuse("invalid hub identity response")
	}
	if err = json.Unmarshal(raw, &doc); err != nil {
		return refuse("invalid hub identity response")
	}
	publicURL, e := hubid.NormalizeURL(doc.PublicURL)
	if e != nil || matchURL && publicURL != normalized {
		return refuse("hub public URL does not match destination")
	}
	if err = hubid.VerifyChallenge(doc.Pubkey, doc.PublicURL, encoded, doc.ChallengeSig); err != nil {
		return refuse("invalid hub identity challenge proof")
	}
	if pin == "" || doc.Pubkey == pin {
		return doc, false, nil
	}
	if doc.Previous != nil && doc.Previous.Pubkey == pin && hubid.VerifyEndorsement(*doc.Previous, doc.Pubkey) == nil {
		return doc, true, nil
	}
	return refuse("hub key does not match the pin")
}
