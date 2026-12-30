package cli

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/hubid"
	"github.com/XertroV/vecnet/internal/ids"
	"github.com/XertroV/vecnet/internal/onboarding"
)

// guideText is the agent manual `vecnet guide` prints, the one document an
// invited agent reads (docs/connectors link it). It needs no config.
//
//go:embed guide.md
var guideText string

// profileRE is the profile shape the hook prints verbatim (PROTOCOL §13.9).
var profileRE = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._-]{0,63}$`)

// cmdGuide prints the agent manual. Given a profile (--net or
// $VECNET_PROFILE) of a safe shape it fills that in, and the hub and peer id
// when the config holds the profile; otherwise the placeholders stay.
func (a *app) cmdGuide(args []string) error {
	if len(args) != 0 {
		return usageErr("usage: vecnet [--net PROFILE] guide")
	}
	_, err := fmt.Fprint(a.stdout, renderGuide(a.namedProfile(), a.guideProfile))
	return err
}

// guideProfile reads profile name from the config, quietly: the guide must
// work with none.
func (a *app) guideProfile(name string) (Profile, bool) {
	path, err := configPath(a.getenv)
	if err != nil {
		return Profile{}, false
	}
	cfg, err := loadConfig(path)
	if err != nil {
		return Profile{}, false
	}
	p, ok := cfg.Profiles[name]
	return p, ok
}

var peerIDRE = regexp.MustCompile(`^[A-Za-z0-9_]{1,80}$`)

// renderGuide fills the guide for profile; lookup finds its hub and peer.
func renderGuide(profile string, lookup func(string) (Profile, bool)) string {
	if !profileRE.MatchString(profile) {
		return guideText
	}
	r := []string{"<profile>", profile}
	if p, ok := lookup(profile); ok {
		if hub, ok := printableHub(p.Hub, p.AllowInsecureHTTP); ok && safeURL(hub) {
			r = append(r, "<hub>", hub)
		}
		if peerIDRE.MatchString(p.PeerID) {
			r = append(r, "<peer_id>", p.PeerID)
		}
	}
	return strings.NewReplacer(r...).Replace(guideText)
}

// safeURL holds an http(s) URL with no spaces or shell or markup characters.
func safeURL(u string) bool {
	return (strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://")) && !strings.ContainsAny(u, " \t\n'\"`$;<>|&")
}

// inviteSlug turns a peer name into a profile name. The registry owns the
// rule; internal/ui/static/invite-model.js mirrors it, and testdata/invite.json
// pins both.
func inviteSlug(name string) string {
	return onboarding.Slug(name)
}

// invite is what the paste block says. Name is set only for an invite that
// leaves the display name to the agent: the suggestion, or "" for none.
type invite struct {
	Owner, HubURL, Profile, Token, Expires string
	Open                                   bool
	Name                                   string
}

// inviteBlock is the short paste-ready text for an invited agent. The
// registry renders it; internal/ui/static/invite-model.js and
// testdata/invite.json pin the same words. The command is one plain
// pipeline: no variables, ";" or "$(…)", which agents' shell guards refuse.
func inviteBlock(in invite) string {
	open := "false"
	if in.Open {
		open = "true"
	}
	text, err := onboarding.RenderPrompt("session", onboarding.PhaseInvite, map[string]string{
		"owner": in.Owner, "hub_url": in.HubURL, "profile": in.Profile,
		"token": in.Token, "expires": in.Expires, "open": open, "name": in.Name,
	})
	if err != nil {
		return ""
	}
	return text
}

// parseTTL reads --ttl as a Go duration or a whole number of days ("7d"),
// in whole seconds; "" is 0, the hub's default (24 h).
func parseTTL(s string) (int, error) {
	if s == "" {
		return 0, nil
	}
	if d, ok := strings.CutSuffix(s, "d"); ok {
		if n, err := strconv.Atoi(d); err == nil && n > 0 {
			return n * 86400, nil
		}
	} else if d, err := time.ParseDuration(s); err == nil && d >= time.Second && d%time.Second == 0 {
		return int(d / time.Second), nil
	}
	return 0, usageErr("--ttl must be a duration such as 1h, 24h or 7d (at most 7d)")
}

const peerInviteUsage = "usage: vecnet peer invite [--name N [--open-name]] [--kind K] [--principal PRN] [--ttl 24h] [--profile P] [--copy] | " +
	"peer invite <peer> [--ttl 24h] [--copy]   (re-issue for a peer that has not enrolled) | peer invite status|revoke <peer>"

// inviteAnswer is the hub's answer to a peer create or a token re-issue.
type inviteAnswer struct {
	PeerID         string `json:"peer_id"`
	Name           string `json:"name"`
	NameOpen       bool   `json:"name_open"`
	PrincipalID    string `json:"principal_id"`
	EnrolToken     string `json:"enrol_token"`
	EnrolExpiresAt string `json:"enrol_expires_at"`
	HubURL         string `json:"hub_url"`
	HubOwner       string `json:"hub_owner"`
}

// peerInvite creates a peer (or, given an existing peer id, re-issues its
// token) and prints the paste block on stdout, alone; the peer id and expiry
// go to stderr. --copy also puts the block on the clipboard. Without --name,
// or with --open-name, the agent picks its name at enrol and --name is only
// a suggestion.
func (a *app) peerInvite(o opts) error {
	if len(o.pos) >= 2 && (o.pos[1] == "status" || o.pos[1] == "revoke") {
		if err := rejectForeignFlags("peer invite "+o.pos[1], o, nil); err != nil {
			return err
		}
		if len(o.pos) != 3 {
			return usageErr(inviteUsage)
		}
		return a.inviteState(o.pos[1], o.pos[2])
	}
	if len(o.pos) == 2 {
		if err := rejectForeignFlags("peer invite", o, map[string]flagKind{"ttl": strFlag, "profile": strFlag, "copy": boolFlag}); err != nil {
			return err
		}
	}
	ttl, err := parseTTL(o.str("ttl"))
	if err != nil {
		return err
	}
	badProfile := usageErr("peer invite: --profile must match " + profileRE.String())
	profile := o.str("profile")
	// Before any hub call: a create or a re-issue cannot be taken back, and
	// its token would not be shown.
	if profile != "" && !profileRE.MatchString(profile) {
		return badProfile
	}
	if isLocalReserved(profile) {
		return errLocalReserved
	}
	var out inviteAnswer
	var c *client
	issue := func(path string, body any) (err error) {
		if c, _, _, err = a.connect(); err != nil {
			return err
		}
		if err = a.checkInviteURL(c); err != nil {
			return err
		}
		return c.do(a.ctx, http.MethodPost, path, nil, body, &out)
	}
	suggested := false
	switch {
	case len(o.pos) == 1:
		kind := o.str("kind")
		if kind == "" {
			kind = "session"
		}
		if slices.Contains(allowedPeerKinds, kind) && !slices.Contains(allowedInviteKinds, kind) {
			return usageErr("peer invite: kind " + kind + " cannot be invited; use `vecnet peer add`")
		}
		open := o.str("name") == "" || o.has("open-name")
		suggested = open && o.str("name") != ""
		body := map[string]any{"kind": kind}
		if n := o.str("name"); n != "" {
			body["name"] = n
		}
		if open {
			body["name_open"] = true
		}
		if p := o.str("principal"); p != "" {
			body["principal_id"] = p
		}
		if ttl > 0 {
			body["enrol_ttl_seconds"] = ttl
		}
		if err := issue("/v1/admin/peers", body); err != nil {
			return addUnknownKindHint(err, "kind", []string{kind}, "allowed invite kinds", allowedInviteKinds)
		}
	case len(o.pos) == 2:
		var body any
		if ttl > 0 {
			body = map[string]any{"enrol_ttl_seconds": ttl}
		}
		if err := issue("/v1/admin/peers/"+pathEscape(o.pos[1])+"/enrol-token", body); err != nil {
			return err
		}
		suggested = out.NameOpen && !strings.HasPrefix(out.Name, placeholderPrefix)
	default:
		return usageErr(peerInviteUsage)
	}
	if profile == "" {
		profile = inviteSlug(out.Name) // an open invite's suggestion or placeholder
		if profile == localReserved {
			profile = "local-peer" // too late to refuse: the hub has made the token
		}
	}
	if !profileRE.MatchString(profile) {
		return badProfile
	}
	hubURL := out.HubURL
	if hubURL == "" { // an older hub: fall back to this profile's hub
		hubURL = c.base
	}
	peer, done := hubID(ids.Peer, out.PeerID), "the peer was invited"+inParens(hubID(ids.Peer, out.PeerID), hubID(ids.Prn, out.PrincipalID))
	if len(o.pos) == 2 {
		peer = o.pos[1]
		done = "a new invitation was issued for " + peer + ", and any earlier one has ended"
	}
	again, missing := a.nextCommand("peer invite", peer, "PEER", o, "ttl", "profile")
	again += " issues a new one for the same peer"
	// Check the effective URL without normalizing it or contacting its hub. It can be a
	// bad one when the hub did not tell it to checkInviteURL.
	if reason := badInviteURL(hubURL, c.allowHTTP); reason != "" {
		return usageErr(displayText(done) + ", but its token is not shown: " + reason + "; then " + again + missing)
	}
	in := invite{Owner: out.HubOwner, HubURL: hubURL, Profile: profile, Token: out.EnrolToken, Expires: out.EnrolExpiresAt, Open: out.NameOpen}
	if suggested {
		in.Name = out.Name
	}
	block := inviteBlock(in)
	if block == "" {
		return usageErr(displayText(done) + ", but its token is not shown: the hub's answer is incomplete; " + again + missing)
	}
	lost := func(err error) error {
		return a.lostOutput(done, err, "its token"+lostSecret+"; "+again+endedSecret+missing)
	}
	if a.json {
		return lost(a.emitValue(map[string]any{"peer_id": out.PeerID, "principal_id": out.PrincipalID, "name": out.Name, "name_open": out.NameOpen,
			"profile": profile, "hub_url": hubURL, "enrol_token": out.EnrolToken, "enrol_expires_at": out.EnrolExpiresAt, "invite": block}))
	}
	if err := lost(a.writeStdout([]byte(block))); err != nil {
		return err
	}
	fmt.Fprintf(a.stderr, "invited peer %s (profile %s); the token works once and expires %s\n", out.PeerID, profile, out.EnrolExpiresAt)
	if o.has("copy") {
		if tool, err := copyClipboard(a.ctx, a.getenv, block); err != nil {
			fmt.Fprintf(a.stderr, "not copied: %v\n", err)
		} else {
			fmt.Fprintf(a.stderr, "copied to the clipboard (%s)\n", tool)
		}
	}
	return nil
}

// checkInviteURL refuses an invitation whose hub URL could not be used, before the hub
// makes its token: a token cannot be taken back, and a new one ends the one before it.
// When the hub does not tell its URL, that is left to the answer with the token.
func (a *app) checkInviteURL(c *client) error {
	ctx, cancel := context.WithTimeout(a.ctx, hubIdentityLimit)
	defer cancel()
	var doc envelope.HubIdentity
	if newClient(c.base, "").do(ctx, http.MethodGet, "/v1/hub/identity", nil, nil, &doc) != nil || doc.PublicURL == "" {
		return nil
	}
	reason := badInviteURL(doc.PublicURL, c.allowHTTP)
	if reason == "" {
		return nil
	}
	// The URL is not what stops someone when the hub has moved, or does not know them.
	var me struct {
		Kind string `json:"kind"`
	}
	if err := c.do(a.ctx, http.MethodGet, "/v1/peers/me", nil, nil, &me); err != nil {
		return err
	}
	if me.Kind != "operator" {
		return nil // The hub refuses the invitation itself and says why.
	}
	return usageErr("no invitation was made: " + reason)
}

// badInviteURL says why the hub's own URL cannot stand in an invitation and what to do,
// or "" when it can. It names no part of the URL.
func badInviteURL(raw string, allowHTTP bool) string {
	const fix = "start the hub with --public-url set to the URL that agents use"
	err := hubid.CheckHubURL(raw)
	switch {
	case checkHubURL(raw, allowHTTP) == nil:
		return ""
	case hubid.UnspecifiedHost(raw): // Also with the opt-in no other machine could reach it.
		return "the hub's public URL is an unspecified address, which agents cannot use; " + fix
	case errors.Is(err, hubid.ErrPlainHTTP):
		return "the hub's public URL is plain http with a host outside the local network, which agents refuse because their credential would be sent in the clear; " + fix + ", or set " + insecureEnv + "=1 if you mean it (the agent then needs --allow-insecure-http with enrol)"
	}
	return "the hub's public URL is not one that an agent can use; " + fix
}

// placeholderPrefix starts the name the hub gives an open invite with no
// suggestion (hub.AddPeerWith).
const placeholderPrefix = "invited-"

// clipboardTools are tried in order: Wayland, X11, macOS.
var clipboardTools = [][]string{{"wl-copy"}, {"xclip", "-selection", "clipboard"}, {"pbcopy"}}

// copyClipboard pipes text into the first clipboard tool found on $PATH.
func copyClipboard(ctx context.Context, getenv func(string) string, text string) (string, error) {
	tools := clipboardTools
	if runtime.GOOS == "windows" {
		tools = [][]string{{"clip.exe"}}
	}
	searchPath := getenv("PATH")
	skippedRelative := false
	for _, t := range tools {
		bin, rel, err := lookPath(t[0], searchPath)
		if err != nil {
			skippedRelative = skippedRelative || rel
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		cmd := exec.CommandContext(cctx, bin, t[1:]...)
		if runtime.GOOS == "windows" {
			// clip.exe consumes UTF-16 with a BOM without relying on the active
			// console code page, preserving non-ASCII invitation text.
			units := utf16.Encode([]rune(text))
			data := []byte{0xff, 0xfe}
			for _, u := range units {
				data = append(data, byte(u), byte(u>>8))
			}
			cmd.Stdin = bytes.NewReader(data)
		} else {
			cmd.Stdin = strings.NewReader(text)
		}
		cmd.WaitDelay = 100 * time.Millisecond
		err = cmd.Run()
		cancel()
		if err != nil {
			return "", fmt.Errorf("%s: %w", t[0], err)
		}
		return t[0], nil
	}
	if skippedRelative {
		return "", errors.New("no clipboard tool found (clip.exe, wl-copy, xclip or pbcopy; relative entries of PATH are not searched)")
	}
	return "", errors.New("no clipboard tool found (clip.exe, wl-copy, xclip or pbcopy)")
}

// lookPath finds name in absolute entries of the PATH list path (the CLI
// resolves its environment only through getenv). skippedRelative reports
// whether a non-empty relative entry of PATH was skipped before returning.
func lookPath(name, path string) (found string, skippedRelative bool, err error) {
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			continue
		}
		if !filepath.IsAbs(dir) {
			skippedRelative = true
			continue
		}
		names := []string{name}
		if runtime.GOOS == "windows" && filepath.Ext(name) == "" {
			names = append(names, name+".exe")
		}
		for _, n := range names {
			p := filepath.Join(dir, n)
			if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && (runtime.GOOS == "windows" || st.Mode()&0111 != 0) {
				return p, skippedRelative, nil
			}
		}
	}
	return "", skippedRelative, exec.ErrNotFound
}

const inviteUsage = "usage: vecnet invite status <peer> | invite revoke <peer>   (also: vecnet peer invite status|revoke <peer>)"

// inviteStatus is GET or DELETE /v1/admin/peers/{id}/enrol-token: an
// invite's state, never its token.
type inviteStatus struct {
	PeerID    string `json:"peer_id"`
	State     string `json:"state"`
	ExpiresAt string `json:"expires_at"`
	RevokedAt string `json:"revoked_at"`
	Revoked   *bool  `json:"revoked,omitempty"`
}

// cmdInvite is `vecnet invite status|revoke <peer>`, the same commands as
// `vecnet peer invite status|revoke <peer>`.
func (a *app) cmdInvite(args []string) error {
	o, err := parseFlags("invite", args, map[string]flagKind{})
	if err != nil {
		return err
	}
	if len(o.pos) != 2 || (o.pos[0] != "status" && o.pos[0] != "revoke") {
		return usageErr(inviteUsage)
	}
	return a.inviteState(o.pos[0], o.pos[1])
}

// inviteState reads (status) or withdraws (revoke) peer's invite. A revoke
// with nothing live is a no-op that says so and exits 0; an enrolled peer's
// credential is never touched (that is `peer disable` or `peer rotate`).
func (a *app) inviteState(verb, peer string) error {
	path := "/v1/admin/peers/" + pathEscape(peer) + "/enrol-token"
	method := http.MethodGet
	if verb == "revoke" {
		method = http.MethodDelete
	}
	var st inviteStatus
	if err := a.call(method, path, nil, &st); err != nil {
		return err
	}
	if verb == "revoke" {
		revoked := st.Revoked != nil && *st.Revoked
		human := fmt.Sprintf("%s has no live invite (%s); nothing to revoke", st.PeerID, st.State)
		done := peer + " has no live invite; nothing to revoke"
		if revoked {
			human = fmt.Sprintf("revoked the invite of %s; its token no longer enrols", st.PeerID)
			done = "revoked the invite of " + peer + "; its token no longer enrols"
		}
		if a.json {
			return unwritten(done, a.emitValue(st))
		}
		if err := unwritten(done, a.writeStdout([]byte(human+"\n"))); err != nil {
			return err
		}
		if !revoked && st.State == "claimed" {
			fmt.Fprintf(a.stderr, "it has enrolled: stop it with `vecnet peer disable %s` or replace its secret with `vecnet peer rotate %s`\n", displayText(peer), displayText(peer))
		}
		return nil
	}
	if a.json {
		return a.emitValue(st)
	}
	line := st.PeerID + "  " + st.State
	switch st.State {
	case "pending":
		line += "  expires " + st.ExpiresAt
	case "expired":
		line += "  at " + st.ExpiresAt + "; re-issue with `vecnet peer invite " + st.PeerID + "`"
	case "revoked":
		line += "  at " + st.RevokedAt + "; re-issue with `vecnet peer invite " + st.PeerID + "`"
	case "claimed":
		line += "  (enrolled)"
	case "linked":
		line += "  (an OAuth login; see `vecnet peer link`)"
	case "none":
		line += "  (no enrolment token issued)"
	}
	_, err := fmt.Fprintln(a.stdout, line)
	return err
}
