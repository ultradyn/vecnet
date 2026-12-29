package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/XertroV/vecnet/internal/httpdiag"
	"github.com/XertroV/vecnet/internal/hubid"
	"github.com/XertroV/vecnet/internal/ids"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localconfig"
	"github.com/XertroV/vecnet/internal/opapi"
	"github.com/XertroV/vecnet/internal/platform"
)

const (
	unnamedHostLabel     = "unnamed"
	hostSecretPrefix     = "vn_" + string(ids.Host) + "_" // matches auth.NewSecret("host")
	hostInvitePrefix     = "vn_hostinvite_"
	maxHostInviteBytes   = 4 << 10
	maxHostEnrolResponse = 64 << 10
	hostReserveBytes     = 4 << 10
)

// Seams for tests.
var (
	localHostname        = os.Hostname
	localStdinIsTerminal = isTerminal
	hostEnrolTimeout     = 30 * time.Second
	hostFileCreate       = createHostTemp
	hostFileRename       = os.Rename
	hostDirSync          = syncDir
)

var (
	hostInviteToken   = regexp.MustCompile(`^` + hostInvitePrefix + `[A-Za-z0-9_-]{43}$`)
	hostSecretPattern = regexp.MustCompile(`(?:` + hostSecretPrefix + `|` + hostInvitePrefix + `)[A-Za-z0-9_-]*`)
)

// localWebOptions holds the --web, --hub and --token flags of `vecnet local enable`.
type localWebOptions struct {
	enabled  bool
	hasHub   bool
	hubURL   string
	hasToken bool
	tokenArg string
}

// validate checks flag combinations and the hub URL before anything is read or written.
func (w localWebOptions) validate() (hubURL string, err error) {
	if !w.enabled {
		if w.hasHub || w.hasToken {
			return "", usageErr("local enable: --hub and --token require --web")
		}
		return "", nil
	}
	if w.hasHub != w.hasToken {
		return "", usageErr("local enable: --hub and --token must be given together")
	}
	if !w.hasToken {
		return "", nil
	}
	if w.tokenArg != "-" {
		// Never quote tokenArg: it may be an invite token typed on the command line.
		return "", usageErr("local enable: --token must be - (read the host invite from stdin)")
	}
	if w.hubURL == "" {
		return "", usageErr("local enable: --hub needs a URL")
	}
	if err := hubid.CheckHubURL(w.hubURL); err != nil {
		if errors.Is(err, hubid.ErrPlainHTTP) {
			return "", usageErr("the hub URL is plain http on a public host, so the credential would cross the internet in the clear; use https")
		}
		return "", usageErr(err.Error())
	}
	return strings.TrimRight(w.hubURL, "/"), nil
}

// hostMachineLabel returns this machine's hostname trimmed to opapi.MaxHostLabel
// runes, or "unnamed" when the lookup fails or is blank.
func hostMachineLabel() string {
	name, err := localHostname()
	if err != nil {
		return unnamedHostLabel
	}
	name = strings.TrimSpace(strings.ToValidUTF8(name, "\ufffd"))
	if name == "" {
		return unnamedHostLabel
	}
	name = strings.TrimSpace(firstRunes(name, opapi.MaxHostLabel))
	if name == "" {
		return unnamedHostLabel
	}
	return name
}

// readHostInvite reads a bounded host invite from stdin, trims line endings, and
// checks its shape before anything changes.
func (a *app) readHostInvite() (string, error) {
	if localStdinIsTerminal(a.stdin) {
		fmt.Fprintln(a.stderr, "waiting for the host invite on stdin (paste it and end input with Ctrl-D):")
	}
	a.stdinConsumed = true
	raw, err := a.awaitInput(func() (string, error) {
		b, err := io.ReadAll(io.LimitReader(a.stdin, maxHostInviteBytes+1))
		if err != nil {
			return "", fmt.Errorf("read host invite from stdin: %w", err)
		}
		return string(b), nil
	})
	if err != nil {
		return "", err
	}
	if len(raw) > maxHostInviteBytes {
		return "", usageErr("local enable: stdin input is too long to be a host invite. Pass only the invite token on stdin.")
	}
	tok := strings.TrimRight(raw, "\r\n")
	if tok == "" {
		return "", usageErr("local enable: no host invite on stdin. Create an invite in the web UI under Hosts, or run: vecnet host invite")
	}
	if !hostInviteToken.MatchString(tok) {
		return "", usageErr("local enable: stdin does not hold a valid host invite token. Pass only the invite token, not the whole command.")
	}
	return tok, nil
}

// checkLocalConfigWritable verifies that local.toml parses and is not a broken symlink,
// so enable --web fails before spending a single-use invite.
func checkLocalConfigWritable(path string) (localconfig.Config, error) {
	cfg, err := localconfig.Load(path)
	if err != nil {
		return localconfig.Config{}, &refusedError{msg: fmt.Sprintf("web listing cannot be turned on: %v. Fix %s and try again", err, path)}
	}
	if _, statErr := os.Stat(path); errors.Is(statErr, fs.ErrNotExist) {
		if _, lstatErr := os.Lstat(path); lstatErr == nil {
			return localconfig.Config{}, &refusedError{msg: fmt.Sprintf("%s is a symlink to a file that does not exist. Create that file or remove the link, then try again", path)}
		}
	}
	return cfg, nil
}

// localWebPlan holds validated inputs for the --web part of `local enable`.
type localWebPlan struct {
	enabled  bool
	hasToken bool
	hubURL   string
	token    string
	label    string
	oldHost  localapi.HostFile // previous readable host.json when replacing it
	listed   bool              // current web.list value in local.toml
}

// prepareLocalWeb checks stored credential state and local.toml under the install
// lock (when write is true), before stage 1 or any hub request runs.
func prepareLocalWeb(p localapi.Paths, w localWebOptions, hubURL, token string) (localWebPlan, error) {
	if !w.enabled {
		return localWebPlan{}, nil
	}
	cfg, err := checkLocalConfigWritable(p.Config)
	if err != nil {
		return localWebPlan{}, err
	}
	plan := localWebPlan{
		enabled:  true,
		hasToken: w.hasToken,
		hubURL:   hubURL,
		token:    token,
		label:    hostMachineLabel(),
		listed:   cfg.WebList,
	}
	oldHost, hostErr := p.ReadHost()
	if !w.hasToken {
		switch {
		case errors.Is(hostErr, fs.ErrNotExist):
			return localWebPlan{}, &refusedError{msg: localapi.TextNoHostCredential}
		case errors.Is(hostErr, localapi.ErrHostFile):
			return localWebPlan{}, &refusedError{msg: fmt.Sprintf("%s is damaged or incomplete. Create a new invite in the web UI under Hosts, or run: vecnet host invite, then run: vecnet local enable --web --hub URL --token - --write", p.Host)}
		case hostErr != nil:
			return localWebPlan{}, &refusedError{msg: fmt.Sprintf("cannot read %s: %v", p.Host, hostErr)}
		case hubid.CheckHubURL(oldHost.HubURL) != nil:
			return localWebPlan{}, &refusedError{msg: fmt.Sprintf("%s has an unusable hub URL. Create a new invite in the web UI under Hosts, or run: vecnet host invite, then run: vecnet local enable --web --hub URL --token - --write", p.Host)}
		}
		plan.hubURL = strings.TrimRight(oldHost.HubURL, "/")
		return plan, nil
	}
	if hostErr == nil {
		plan.oldHost = oldHost
	}
	return plan, nil
}

// previewWeb returns the preview change lines and note for --web without touching
// stdin, the network, or the disk.
func (s *localSetup) previewWeb(plan localWebPlan) (changes []string, note string) {
	if !plan.enabled {
		return nil, ""
	}
	if plan.hasToken {
		changes = append(changes, "store the host credential in "+s.p.Host)
		if !plan.listed {
			changes = append(changes, "set web.list = true in "+s.p.Config)
		}
		return changes, fmt.Sprintf("would redeem the invite at %s and list this machine there as %q", plan.hubURL, plan.label)
	}
	if !plan.listed {
		changes = append(changes, "set web.list = true in "+s.p.Config)
		return changes, fmt.Sprintf("would list this machine at %s as %q", plan.hubURL, plan.label)
	}
	return nil, fmt.Sprintf("web listing is already on for %s", plan.hubURL)
}

// applyWeb redeems the invite (when given), stores host.json atomically and durably,
// and turns web.list on last.
func (s *localSetup) applyWeb(plan localWebPlan) error {
	if !plan.enabled {
		return nil
	}
	if _, err := checkLocalConfigWritable(s.p.Config); err != nil {
		return err
	}
	if plan.hasToken {
		if st, err := os.Lstat(s.p.Host); err == nil && st.IsDir() {
			return &refusedError{msg: fmt.Sprintf("cannot write %s because it is a directory. The invite was not used", s.p.Host)}
		}
		f, err := hostFileCreate(filepath.Dir(s.p.Host))
		if err != nil {
			return &refusedError{msg: fmt.Sprintf("cannot create %s: %v. The invite was not used", s.p.Host, err)}
		}
		tmp := f.Name()
		closed, renamed := false, false
		defer func() {
			if !closed {
				_ = f.Close()
			}
			if !renamed {
				_ = os.Remove(tmp)
			}
		}()

		hostID, secret, err := redeemHost(s.a.ctx, plan.hubURL, plan.token, plan.label)
		if err != nil {
			return err
		}

		raw, err := json.Marshal(localapi.HostFile{
			HubURL: plan.hubURL,
			HostID: hostID,
			Secret: secret,
		})
		if err != nil {
			return storeHostFailure(hostID, err)
		}
		raw = append(raw, '\n')

		if err := writeHostFile(f, raw); err != nil {
			closed = true
			return storeHostFailure(hostID, err)
		}
		closed = true
		if err := hostFileRename(tmp, s.p.Host); err != nil {
			return storeHostFailure(hostID, err)
		}
		renamed = true
		if plan.oldHost.HostID != "" && plan.oldHost.HostID != hostID {
			s.say("the previous entry stays listed until you run: %s", hostRevokeCommand(plan.oldHost.HostID))
		}
		if err := syncParentDir(s.p.Host); err != nil {
			return &refusedError{msg: fmt.Sprintf("stored the host credential in %s (%s), but could not sync its directory: %s. The credential may be lost if this machine loses power now, and web.list was left as it was. Run: vecnet local enable --web --write", s.p.Host, hostID, cleanHubText(err.Error(), plan.token))}
		}
		s.say("stored the host credential in %s (%s)", s.p.Host, hostID)
	}

	cfg, err := localconfig.Load(s.p.Config)
	if err != nil {
		return webListNotSetError(s.p, err, plan.hasToken)
	}
	if !cfg.WebList {
		if err := localconfig.Set(s.p.Config, "web.list", true); err != nil {
			return webListNotSetError(s.p, err, plan.hasToken)
		}
		s.say("set web.list = true in %s", s.p.Config)
	}
	return nil
}

func webListNotSetError(p localapi.Paths, err error, saved bool) error {
	if saved {
		return &refusedError{msg: fmt.Sprintf("web listing was not turned on: %s. The host credential is saved in %s; after fixing %s, run: vecnet local enable --web --write", strings.TrimRight(err.Error(), "."), p.Host, p.Config)}
	}
	return &refusedError{msg: fmt.Sprintf("web listing was not turned on: %v", err)}
}

// hostRevokeCommand returns the command that removes hostID from the main hub
// when hostID is a valid host_ id, or the list-then-revoke commands otherwise.
func hostRevokeCommand(hostID string) string {
	if ids.Is(ids.Host, hostID) {
		return "vecnet host revoke " + hostID
	}
	return "vecnet host list and vecnet host revoke <host_id>"
}

// validHostSecret reports whether s has the host secret prefix followed by
// visible ASCII characters with no whitespace.
func validHostSecret(s string) bool {
	if len(s) <= len(hostSecretPrefix) || !strings.HasPrefix(s, hostSecretPrefix) {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

func storeHostFailure(hostID string, err error) error {
	return &refusedError{msg: fmt.Sprintf("the invite was used, but this machine could not store its credential: %s. Remove the entry with: %s, then create a new invite.", cleanHubText(err.Error(), ""), hostRevokeCommand(hostID))}
}

// createHostTemp creates, chmods 0600, reserves space in, and syncs a temporary
// file beside host.json so disk errors happen before a single-use invite is spent.
func createHostTemp(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := platform.CreateTemp(dir, ".host.json.*")
	if err != nil {
		return nil, err
	}
	tmp := f.Name()
	cleanup := func(err error) (*os.File, error) {
		_ = f.Close()
		_ = os.Remove(tmp)
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil {
		return cleanup(err)
	}
	reserve := make([]byte, hostReserveBytes)
	if _, err := rand.Read(reserve); err != nil {
		return cleanup(err)
	}
	if _, err := f.Write(reserve); err != nil {
		return cleanup(err)
	}
	if err := f.Sync(); err != nil {
		return cleanup(err)
	}
	return f, nil
}

func writeHostFile(f *os.File, raw []byte) error {
	_, err := f.Seek(0, io.SeekStart)
	if err == nil {
		_, err = f.Write(raw)
	}
	if err == nil {
		err = f.Truncate(int64(len(raw)))
	}
	if err == nil {
		err = f.Chmod(0o600)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

func syncParentDir(path string) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return hostDirSync(dir)
}

// redeemHost exchanges the invite and returns what host.json must hold.
func redeemHost(ctx context.Context, hubURL, token, label string) (hostID, secret string, err error) {
	base := strings.TrimRight(hubURL, "/")
	payload, err := json.Marshal(struct {
		Token string `json:"token"`
		Label string `json:"label"`
	}{Token: token, Label: label})
	if err != nil {
		return "", "", err
	}

	reqCtx, cancel := context.WithTimeout(ctx, hostEnrolTimeout)
	defer cancel()
	var connected atomic.Bool
	trace := &httptrace.ClientTrace{
		GotConn:      func(httptrace.GotConnInfo) { connected.Store(true) },
		WroteHeaders: func() { connected.Store(true) },
	}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(reqCtx, trace), http.MethodPost, base+"/v1/hosts/enrol", bytes.NewReader(payload))
	if err != nil {
		return "", "", usageErr(hubid.ErrHubForm.Error())
	}
	req.ContentLength = int64(len(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	// Clone DefaultTransport (same proxy behaviour as newClient), disable keep-alives
	// so a single-use enrol never reuses a stale pooled connection or leaves one open,
	// and follow no redirects.
	var tr http.RoundTripper
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		cloned := base.Clone()
		cloned.DisableKeepAlives = true
		tr = cloned
		defer cloned.CloseIdleConnections()
	}
	hc := &http.Client{
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := hc.Do(req)
	if err != nil {
		if requestCanceled(ctx, err) {
			if connected.Load() {
				return "", "", &refusedError{msg: "interrupted after contacting the main hub; the invite may have been used. Check with: vecnet host list, and remove any entry with: vecnet host revoke <host_id>"}
			}
			return "", "", context.Canceled
		}
		why := httpdiag.TransportError(err).Error()
		if connected.Load() {
			return "", "", &refusedError{msg: fmt.Sprintf("the request to the main hub did not finish (%s); the invite may have been used. Check with: vecnet host list, remove any entry with: vecnet host revoke <host_id>, then create a new invite", why)}
		}
		return "", "", &refusedError{msg: fmt.Sprintf("could not reach the main hub (%s); the invite was not used", why)}
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusOK:
		badAnswer := &refusedError{msg: "the main hub returned an unexpected answer, so the invite may be used up. Check with: vecnet host list, remove any entry with: vecnet host revoke <host_id>, then create a new invite."}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxHostEnrolResponse+1))
		if readErr != nil || len(raw) > maxHostEnrolResponse {
			return "", "", badAnswer
		}
		var out struct {
			HostID string `json:"host_id"`
			Secret string `json:"secret"`
		}
		if json.Unmarshal(raw, &out) != nil || !ids.Is(ids.Host, out.HostID) || !validHostSecret(out.Secret) {
			return "", "", badAnswer
		}
		return out.HostID, out.Secret, nil

	case resp.StatusCode == http.StatusUnauthorized:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxHostEnrolResponse))
		return "", "", &refusedError{msg: "the main hub refused the invite. It was already used, or that hub is too old to list hosts."}

	case resp.StatusCode == http.StatusNotFound:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxHostEnrolResponse))
		return "", "", &refusedError{msg: "the main hub answered 404 (not found); that hub may be too old to list hosts. Update the hub, then try again."}

	case resp.StatusCode >= 300 && resp.StatusCode <= 399:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxHostEnrolResponse))
		return "", "", &refusedError{msg: fmt.Sprintf("the main hub answered with redirect %d, which vecnet does not follow for an invite. Check the --hub URL.", resp.StatusCode)}

	case resp.StatusCode == http.StatusGone:
		err := readHubError(resp, false)
		var he *hubError
		if errors.As(err, &he) {
			switch he.Code {
			case "host_invite_expired":
				return "", "", &refusedError{msg: "the invite has expired. Create a new one."}
			case "hub_moved":
				if rawURL, ok := he.Details["new_url"].(string); ok && rawURL != "" {
					if clean := strings.TrimSpace(cleanHubText(rawURL, token)); clean != "" {
						return "", "", &refusedError{msg: fmt.Sprintf("the main hub moved to %s; create a new invite there", clean)}
					}
				}
				return "", "", &refusedError{msg: "the main hub moved; create a new invite at the new hub"}
			}
			return "", "", &refusedError{msg: "the main hub refused the invite: " + cleanHubText(he.format(""), token)}
		}
		return "", "", &refusedError{msg: "the main hub refused the invite (410 Gone)"}

	default:
		err := readHubError(resp, false)
		var he *hubError
		if errors.As(err, &he) {
			return "", "", &refusedError{msg: "the main hub refused the invite: " + cleanHubText(he.format(""), token)}
		}
		return "", "", &refusedError{msg: fmt.Sprintf("the main hub refused the invite (%d)", resp.StatusCode)}
	}
}

// cleanHubText strips terminal controls and bidi overrides, and redacts the invite
// token or any host credential prefix if a hostile server echoed it.
func cleanHubText(s, token string) string {
	if token != "" {
		s = strings.ReplaceAll(s, token, "[redacted]")
	}
	s = hostSecretPattern.ReplaceAllString(s, "[redacted]")
	return displayText(s)
}

// localWebStatus formats Status.Web as a single human-readable status line, or ""
// when an older hub omitted the field.
func localWebStatus(w localapi.StatusWeb) string {
	if w.State == "" && !w.List {
		return ""
	}
	hub := cleanHubText(w.HubURL, "")
	id := cleanHubText(w.HostID, "")
	last := ""
	if w.LastReportAt != nil && *w.LastReportAt != "" {
		last = cleanHubText(*w.LastReportAt, "")
	}
	target := hub
	if id != "" {
		if target != "" {
			target += " (" + id + ")"
		} else {
			target = id
		}
	}
	switch w.State {
	case "off":
		return "off (listing is off)"
	case "reporting":
		msg := "reporting"
		if target != "" {
			msg += " to " + target
		} else {
			msg += " sessions to the main hub"
		}
		if last != "" {
			msg += ", last report " + last
		}
		return msg
	case "retrying":
		where := "the main hub"
		if target != "" {
			where = target
		}
		msg := "retrying (cannot reach " + where + ", trying again"
		if last != "" {
			msg += "; last report " + last
		}
		return msg + ")"
	case "refused":
		where := "the main hub"
		if target != "" {
			where = target
		}
		return "refused (" + where + " refused the host credential; it may be revoked or the hub may be too old. Update the hub, or create a new invite with vecnet host invite and run: vecnet local enable --web --hub URL --token - --write)"
	case "hub_moved":
		where := "the main hub"
		if hub != "" {
			where = hub
		}
		return "hub_moved (" + where + " moved, so reporting stopped. Create a new invite at the new hub and run: vecnet local enable --web --hub URL --token - --write)"
	case "no_credential":
		return "no_credential (listing is on, but this machine has no usable host credential. Create an invite in the web UI under Hosts, or run: vecnet host invite, then run: vecnet local enable --web --hub URL --token - --write)"
	case "":
		return "on"
	default:
		return cleanHubText(w.State, "")
	}
}
