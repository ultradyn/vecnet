package cli

// Agent onboarding commands (PROTOCOL §§2.12, 12, 13.7 and 20.1).
// Kinds, submit and status go through the operator HTTP service. This file
// does not import the hub or the store, and it does not special-case any peer.
// Send and reply still require an explicit priority; nothing here supplies one.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"regexp"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/oklog/ulid/v2"

	"github.com/XertroV/vecnet/internal/ids"
	"github.com/XertroV/vecnet/internal/onboarding"
	"github.com/XertroV/vecnet/internal/platform"
)

const agentUsage = "usage: vecnet agent kinds [--kind KIND] | " +
	"agent add --kind KIND [--name N] [--open-name] [--ttl 24h] [--principal PRN] [--url URL] [--key-file PATH] [--connector-name NAME] [--skip-mcp] [--grokbot-transport delivery_v1|recipient_drain_v1] [--request-id ID] [--confirm-revoke] | " +
	"agent link <peer> [--confirm-revoke] | agent status REQUEST_ID"

const (
	modeCLIBearer = "credential mode: CLI bearer; no link was requested"
	modeHosted    = "credential mode: hosted OAuth"
)

// connectorNameRE is the locked connector override. The hub applies the same
// rule; the CLI refuses a mismatch before it reads a key file.
var connectorNameRE = regexp.MustCompile(`^vecnet-[a-z0-9-]{1,48}$`)

var requestIDRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

func (a *app) cmdAgent(args []string) error {
	o, err := parseFlags("agent", args, map[string]flagKind{
		"kind": strFlag, "name": strFlag, "open-name": boolFlag, "ttl": strFlag,
		"principal": strFlag, "url": strFlag, "key-file": strFlag,
		"connector-name": strFlag, "grokbot-transport": strFlag, "skip-mcp": boolFlag, "request-id": strFlag,
		"confirm-revoke": boolFlag,
	})
	if err != nil {
		return err
	}
	sub := ""
	if len(o.pos) > 0 {
		sub = o.pos[0]
		o.pos = o.pos[1:]
	}
	switch sub {
	case "kinds":
		return a.agentKinds(o)
	case "add":
		return a.agentAdd(o)
	case "link":
		return a.agentLink(o)
	case "status":
		return a.agentStatus(o)
	default:
		return usageErr(agentUsage)
	}
}

func (a *app) agentKinds(o opts) error {
	if err := rejectAgentFlags(o, "kind"); err != nil {
		return err
	}
	if len(o.pos) != 0 {
		return usageErr(agentUsage)
	}
	specs, err := a.fetchAgentKinds()
	if err != nil {
		return err
	}
	if kind := o.str("kind"); kind != "" {
		spec, ok := findAgentKind(specs, kind)
		if !ok {
			return unknownAgentKind("agent kinds", kind, specs)
		}
		if a.json {
			return a.emitValue(spec)
		}
		fmt.Fprintf(a.stdout, "%s %s %s %s\n", spec.Kind, spec.SpecVersion, spec.SubmitAction, spec.Label)
		if spec.PromptTemplate != "" {
			fmt.Fprintln(a.stdout, spec.PromptTemplate)
		}
		return nil
	}
	if a.json {
		return a.emitValue(struct {
			Kinds []onboarding.KindSpec `json:"kinds"`
		}{Kinds: specs})
	}
	for _, spec := range specs {
		fmt.Fprintf(a.stdout, "%s %s %s %s\n", spec.Kind, spec.SpecVersion, spec.SubmitAction, spec.Label)
	}
	return nil
}

func (a *app) agentAdd(o opts) error {
	if err := rejectAgentFlags(o, "kind", "name", "open-name", "ttl", "principal", "url", "key-file", "connector-name", "skip-mcp", "grokbot-transport", "request-id", "confirm-revoke"); err != nil {
		return err
	}
	if len(o.pos) != 0 || o.str("kind") == "" {
		return usageErr(agentUsage)
	}
	specs, err := a.fetchAgentKinds()
	if err != nil {
		return err
	}
	spec, ok := findAgentKind(specs, o.str("kind"))
	if !ok {
		return unknownAgentKind("agent add", o.str("kind"), specs)
	}
	inputs, key, routine, err := a.agentInputs(o, spec)
	if err != nil {
		return err
	}
	if o.has("confirm-revoke") && !wantsGuidedLink(spec, inputs, "created") {
		return usageErr("agent add: --confirm-revoke applies only when requesting a link")
	}
	id := o.str("request-id")
	if id == "" {
		id = a.retainedRequestID
	}
	if id == "" {
		id = "req-" + ulid.Make().String()
	}
	if !requestIDRE.MatchString(id) {
		return usageErr("agent add: --request-id must be 1 to 128 characters: letters, digits, and . _ : -")
	}
	// Keep this id for a relocation redispatch of the same command. A new
	// id after a verified follow would create a second peer.
	a.retainedRequestID = id
	body := map[string]any{
		"kind": spec.Kind, "spec_version": spec.SpecVersion, "request_id": id, "inputs": inputs,
	}
	// The id is on stderr before the POST so a committed submit with a lost
	// response can still be recovered. Automatic redispatch reuses this same id.
	if err := a.exposeAgentRequestID(id); err != nil {
		return err
	}
	var res onboarding.SubmitResult
	if err := a.postAgent(body, &res); err != nil {
		err = redactAgentError(err, key, routine)
		var he *hubError
		if errors.As(err, &he) && he.Code == onboarding.CodeStaleSpec {
			return a.reportStaleSpec(spec.Kind, spec.SpecVersion, he)
		}
		return a.noteLostAgentSubmit(id, err)
	}
	if res.Status != "created" {
		res.HumanOutput = ""
		a.noteAgentReplay(spec, inputs, res)
	}
	mode := credentialModeLine(spec.SubmitAction, inputs["skip_mcp"] == true)
	keepHuman := res.HumanOutput != ""
	lostInvite := keepHuman && spec.SubmitAction == onboarding.ActionInvite
	lostLink := keepHuman && spec.SubmitAction == onboarding.ActionOAuthLink
	if !wantsGuidedLink(spec, inputs, res.Status) {
		if err := a.showAgent(res, mode, keepHuman); err != nil {
			return a.agentAddWriteErr(o, res, lostInvite, lostLink, "", err)
		}
		return nil
	}
	if err := a.confirmBearerRevoke(res.PeerID, o.has("confirm-revoke")); err != nil {
		if showErr := a.showAgent(res, mode, keepHuman); showErr != nil {
			return a.agentAddWriteErr(o, res, lostInvite, lostLink, "", showErr)
		}
		return err
	}
	var link map[string]any
	if err := a.call(http.MethodPost, "/v1/admin/dot-links", map[string]string{"peer_id": res.PeerID}, &link); err != nil {
		if showErr := a.showAgent(res, mode, keepHuman); showErr != nil {
			return a.agentAddWriteErr(o, res, lostInvite, lostLink, "", showErr)
		}
		return err
	}
	expires, _ := link["expires_at"].(string)
	if a.json {
		if err := a.emitValue(agentView(res, mode, keepHuman, link)); err != nil {
			return a.agentAddWriteErr(o, res, lostInvite, true, expires, err)
		}
		return nil
	}
	if err := a.showAgent(res, mode, keepHuman); err != nil {
		return a.agentAddWriteErr(o, res, lostInvite, true, expires, err)
	}
	if err := a.emitObject(link, "code", "expires_at"); err != nil {
		return a.agentAddWriteErr(o, res, false, true, expires, err)
	}
	return nil
}

func (a *app) agentLink(o opts) error {
	if err := rejectAgentFlags(o, "confirm-revoke"); err != nil {
		return err
	}
	if len(o.pos) != 1 || o.pos[0] == "" {
		return usageErr(agentUsage)
	}
	if err := a.confirmBearerRevoke(o.pos[0], o.has("confirm-revoke")); err != nil {
		return err
	}
	return a.peerLink(o.pos[0])
}

func (a *app) agentStatus(o opts) error {
	if err := rejectAgentFlags(o); err != nil {
		return err
	}
	if len(o.pos) != 1 || !requestIDRE.MatchString(o.pos[0]) {
		return usageErr(agentUsage)
	}
	var res onboarding.SubmitResult
	if err := a.call(http.MethodGet, "/v1/admin/agents/onboarding/"+pathEscape(o.pos[0]), nil, &res); err != nil {
		return err
	}
	res.HumanOutput = ""
	if err := a.showAgent(res, "", false); err != nil {
		return fmt.Errorf("agent status (%s) could not be written: %w", o.pos[0], err)
	}
	return nil
}

func (a *app) fetchAgentKinds() ([]onboarding.KindSpec, error) {
	var body struct {
		Kinds []onboarding.KindSpec `json:"kinds"`
	}
	if err := a.call(http.MethodGet, "/v1/admin/agent-kinds", nil, &body); err != nil {
		return nil, err
	}
	if body.Kinds == nil {
		body.Kinds = []onboarding.KindSpec{}
	}
	return body.Kinds, nil
}

func (a *app) exposeAgentRequestID(id string) error {
	_, err := fmt.Fprintf(a.stderr, "request_id %s\n", id)
	return err
}

// noteLostAgentSubmit tells the operator how to recover one id when the
// submit's outcome is ambiguous. Retry eligibility is separate: a malformed
// success, a deadline or a lost connection is not redriven, but each can follow
// a commit. A definite hub rejection is unchanged.
func (a *app) noteLostAgentSubmit(id string, err error) error {
	if err == nil || !ambiguousAgentSubmit(err) {
		return err
	}
	fmt.Fprintf(a.stderr, "request_id %s was not answered and may already be committed; recover with %s\n", id, a.agentRecoveryHint(id))
	return err
}

// agentRecoveryHint is the copy-paste status command and the same-id retry.
// The selected profile (--net, else VECNET_PROFILE) is quoted into
// both so a later run does not refuse or query another hub. A value that
// cannot be quoted safely is not interpolated; the operator must pass the
// original --net selection.
func (a *app) agentRecoveryHint(id string) string {
	profile := a.namedProfile()
	if profile == "" {
		return fmt.Sprintf("`vecnet agent status %s` or the same agent add with --request-id %s", id, id)
	}
	qp, okP := shellQuote(profile)
	qid, okID := shellQuote(id)
	if !okP || !okID {
		return fmt.Sprintf("`vecnet agent status %s` or the same agent add with --request-id %s; pass the original --net selection", id, id)
	}
	return fmt.Sprintf("`vecnet --net %s agent status %s` or the same agent add with --net %s --request-id %s", qp, qid, qp, qid)
}

// commandSelection is the " --net P --as X" of a suggested command, each
// value one shell word. A name that cannot be quoted is left out, and missing
// says to pass it.
func (a *app) commandSelection() (flags, missing string) {
	for _, f := range []struct{ name, value string }{{"--net", a.namedProfile()}, {"--as", a.as}} {
		if f.value == "" {
			continue
		}
		if word, ok := shownWord(f.value); ok {
			flags += " " + f.name + " " + word
		} else {
			missing += "; pass the original " + f.name + " selection"
		}
	}
	return flags, missing
}

// commandWord is value as one word of a suggested command, or name in its place when it
// cannot be quoted, and then missing says what to put there.
func commandWord(value, name string) (word, missing string) {
	if word, ok := shellQuote(value); ok {
		return word, ""
	}
	return name, putInQuotes(value, name)
}

// putInQuotes says what belongs in the place of name in a command.
func putInQuotes(value, name string) string {
	shown := displayText(value)
	if shown != value {
		return "; for " + name + " put the original, which has characters that are not shown here: " + shown
	}
	return "; for " + name + " put " + shown + " in the quotes of your shell"
}

// copiesAsShown is false for text with a character that a terminal obeys or that puts
// others in another order, and for text that is not UTF-8, which is copied as U+FFFD.
// A joiner or a soft hyphen can belong to a name and is copied with it.
func copiesAsShown(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsControl(r) || r == '\u2028' || r == '\u2029' || unicode.Is(unicode.Bidi_Control, r)
	})
}

// shownWord is shellQuote for a word that a person copies from a terminal.
func shownWord(value string) (string, bool) {
	if !copiesAsShown(value) {
		return "", false
	}
	return shellQuote(value)
}

// pathWord is commandWord for the commands about hooks and Codex, whose words have no
// quotes in a POSIX shell that needs none. note stands behind the command.
func pathWord(value, name string) (word, note string) {
	if shellOS != "windows" && hookShellSafe.MatchString(value) {
		return value, ""
	}
	if word, ok := shownWord(value); ok {
		return word, ""
	}
	return name, " (" + strings.TrimPrefix(putInQuotes(value, name), "; ") + ")"
}

// noteAgentReplay says how to replace the one-time output, which a replay
// leaves out. The first answer may have been lost behind a gateway status that
// postAgent retried. A connected peer no longer needs it.
func (a *app) noteAgentReplay(spec onboarding.KindSpec, inputs map[string]any, res onboarding.SubmitResult) {
	what, command := "invitation", "peer invite"
	switch {
	case spec.SubmitAction == onboarding.ActionInvite:
	case spec.SubmitAction == onboarding.ActionOAuthLink, wantsGuidedLink(spec, inputs, "created"):
		what, command = "link code", "agent link"
	default:
		return
	}
	peer, ok := shellQuote(res.PeerID)
	if !ok || res.PeerID == "" || res.AuthState == onboarding.AuthVerified {
		return
	}
	vecnet, selection := "vecnet", ""
	if profile := a.namedProfile(); profile != "" {
		if qp, ok := shellQuote(profile); ok {
			vecnet += " --net " + qp
		} else {
			selection = "; pass the original --net selection"
		}
	}
	fmt.Fprintf(a.stderr, "request_id %s was already committed, and its one-time %s is not shown again; if you do not have it, issue a new one with `%s %s %s`%s\n",
		res.RequestID, what, vecnet, command, peer, selection)
}

// shellQuote returns s as one word of a command that vecnet prints for a person to
// copy: single-quoted for a POSIX shell, and on Windows a word that cmd.exe and
// PowerShell read alike. Control characters are refused so the one-line hint cannot
// embed a break, and on Windows what no quotes keep from both shells.
//
// It is for arguments. PowerShell runs a quoted program only behind &, which cmd.exe
// does not take, so printed commands begin with vecnet.
func shellQuote(s string) (string, bool) { return shellQuoteFor(shellOS, s) }

// shellOS is the system whose shells the printed commands are for; tests choose it.
var shellOS = runtime.GOOS

var windowsBareWord = regexp.MustCompile(`^[A-Za-z0-9_./:\\][A-Za-z0-9_./:\\-]*$`)

func shellQuoteFor(goos, s string) (string, bool) {
	if strings.IndexFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return "", false
	}
	if goos == "windows" {
		// PowerShell splits a bare -a.b, drops an empty word and takes typographic
		// double quotes for plain ones. For npm's vecnet.cmd it leaves the quotes out,
		// and cmd.exe then reads & | < > and ^ as its own.
		if windowsBareWord.MatchString(s) {
			return s, true
		}
		if s == "" || strings.ContainsAny(s, "\"%!$`&|<>^\u201c\u201d\u201e") || strings.HasSuffix(s, `\`) {
			return "", false
		}
		return `"` + s + `"`, true
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'", true
}

// ambiguousAgentSubmit reports an outcome that may already be committed.
// It is wider than retryAgent: bad_response, a request deadline, a lost
// connection and cancellation are not redriven, and they still need the same-id
// recovery instructions.
func ambiguousAgentSubmit(err error) bool {
	if err == nil {
		return false
	}
	var ne *netError
	if retryAgent(err) || errors.As(err, &ne) {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	var he *hubError
	return errors.As(err, &he) && he.Code == "bad_response"
}

func (a *app) postAgent(body, out any) error {
	var last error
	for attempt := 0; attempt < 2; attempt++ {
		last = a.call(http.MethodPost, "/v1/admin/agents", body, out)
		if last == nil || !retryAgent(last) || attempt == 1 {
			return last
		}
	}
	return last
}

// retryAgent reports a submit that is sent again: a failed dial, which sent
// nothing, or a gateway status. After any other transport failure the hub may
// have acted, and a replay succeeds without the one-time invitation.
func retryAgent(err error) bool {
	var ne *netError
	if errors.As(err, &ne) {
		var op *net.OpError
		return !ne.deadline && errors.As(err, &op) && op.Op == "dial"
	}
	var he *hubError
	if errors.As(err, &he) {
		switch he.Status {
		case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return true
		}
	}
	return false
}

func (a *app) reportStaleSpec(kind, sent string, he *hubError) error {
	fresh := "unknown"
	if specs, err := a.fetchAgentKinds(); err == nil {
		if spec, ok := findAgentKind(specs, kind); ok {
			fresh = spec.SpecVersion
		}
	}
	he.Hint = "kind " + kind + " spec_version " + sent + " is stale; the hub now serves " + fresh + "; not resubmitted"
	return he
}

func (a *app) agentInputs(o opts, spec onboarding.KindSpec) (map[string]any, string, string, error) {
	known := map[string]onboarding.FieldSpec{}
	for _, f := range spec.Fields {
		if !supportedAgentType(f.Type) {
			return nil, "", "", usageErr(fmt.Sprintf("agent add: kind %s spec_version %s field %s has unsupported type %s", spec.Kind, spec.SpecVersion, f.Name, f.Type))
		}
		if _, ok := agentFieldFlag[f.Name]; !ok {
			return nil, "", "", usageErr(fmt.Sprintf("agent add: kind %s spec_version %s field %s is not supported by this CLI", spec.Kind, spec.SpecVersion, f.Name))
		}
		known[f.Name] = f
	}
	for flag, field := range agentFlagField {
		if o.has(flag) {
			if _, ok := known[field]; !ok {
				return nil, "", "", usageErr(fmt.Sprintf("agent add: --%s is not a field of kind %s spec_version %s", flag, spec.Kind, spec.SpecVersion))
			}
		}
	}
	inputs := map[string]any{}
	if _, ok := known["name"]; ok && o.has("name") {
		inputs["name"] = o.str("name")
	}
	if _, ok := known["name_open"]; ok && o.has("open-name") {
		inputs["name_open"] = true
	}
	if _, ok := known["enrol_ttl_seconds"]; ok && o.has("ttl") {
		secs, err := parseTTL(o.str("ttl"))
		if err != nil {
			return nil, "", "", err
		}
		inputs["enrol_ttl_seconds"] = secs
	}
	if _, ok := known["principal_id"]; ok && o.str("principal") != "" {
		inputs["principal_id"] = o.str("principal")
	}
	if f, ok := known["connector_name"]; ok && o.has("connector-name") {
		name := o.str("connector-name")
		if !connectorNameRE.MatchString(name) {
			return nil, "", "", usageErr("agent add: --connector-name must match " + connectorNameRE.String())
		}
		inputs[f.Name] = name
	}
	if f, ok := known["grokbot_transport"]; ok && o.has("grokbot-transport") {
		value := o.str("grokbot-transport")
		allowed := false
		for _, choice := range f.Enum {
			if value == choice {
				allowed = true
			}
		}
		if f.Type != onboarding.FieldEnum || !allowed {
			return nil, "", "", usageErr("agent add: --grokbot-transport is not an allowed value")
		}
		inputs[f.Name] = value
	}
	routine := ""
	if _, ok := known["webhook_url"]; ok {
		routine = o.str("url")
		if routine == "" {
			return nil, "", "", usageErr("agent add: --url is required for kind " + spec.Kind)
		}
		inputs["webhook_url"] = routine
	}
	if _, ok := known["skip_mcp"]; ok && o.has("skip-mcp") {
		inputs["skip_mcp"] = true
	}
	for _, f := range spec.Fields {
		if !f.Required {
			continue
		}
		if _, ok := inputs[f.Name]; ok {
			continue
		}
		if f.Name == "webhook_key" {
			continue
		}
		return nil, "", "", usageErr(fmt.Sprintf("agent add: --%s is required for kind %s", agentFieldFlag[f.Name], spec.Kind))
	}
	key := ""
	if _, ok := known["webhook_key"]; ok {
		if o.str("key-file") == "" {
			return nil, "", "", usageErr("agent add: --key-file is required for kind " + spec.Kind)
		}
		var err error
		key, err = a.readOnboardingKey(o.str("key-file"))
		if err != nil {
			return nil, "", "", err
		}
		inputs["webhook_key"] = key
	}
	return inputs, key, routine, nil
}

// readOnboardingKey reads one routine key for agent add. It is separate from
// route add/rotate: those commands still require a raw crsr_ value and refuse
// a Bearer prefix. Onboarding accepts one leading Bearer prefix, trims paste
// whitespace, and never puts the bytes in an error. The file is bounded to
// the same 4 KiB cap. Mode 0600 is recommended.
func (a *app) readOnboardingKey(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxKeyFile+1))
	if err != nil {
		return "", err
	}
	if len(raw) > maxKeyFile {
		return "", usageErr("key file is larger than 4 KiB")
	}
	key, err := normalizeOnboardingKey(string(raw))
	if err != nil {
		return "", err
	}
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "windows" {
		if e := platform.CheckFile(f, false, true); e != nil {
			a.warn("key file %s is readable by others or has unsafe ownership; restrict its Windows permissions", path)
		}
	}
	if mode := info.Mode().Perm(); mode&0o077 != 0 && runtime.GOOS != "windows" {
		a.warn("key file %s has mode %04o, readable by others; use chmod 600", path, mode)
	}
	return key, nil
}

func normalizeOnboardingKey(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", usageErr("key file is empty")
	}
	const prefix = "bearer "
	if len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) {
		s = s[len(prefix):]
		if len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix) {
			return "", usageErr("key file does not hold a routine key")
		}
	}
	rest, ok := strings.CutPrefix(s, "crsr_")
	if !ok || rest == "" {
		return "", usageErr("key file does not hold a routine key")
	}
	for i := 0; i < len(rest); i++ {
		if rest[i] <= ' ' || rest[i] > '~' {
			return "", usageErr("key file does not hold a routine key")
		}
	}
	return s, nil
}

func (a *app) confirmBearerRevoke(peer string, confirm bool) error {
	cred, err := a.peerBearer(peer)
	if err != nil {
		return err
	}
	if cred != "active" {
		return nil
	}
	if !confirm {
		return usageErr("peer " + peer + " has a live bearer; the bearer will be revoked. Re-run with --confirm-revoke to link. There is no keep-bearer option.")
	}
	fmt.Fprintf(a.stderr, "linking %s; the bearer will be revoked\n", peer)
	return nil
}

func (a *app) peerBearer(peer string) (string, error) {
	var body struct {
		Peers []struct {
			Credential string `json:"credential"`
			Peer       struct {
				PeerID string `json:"peer_id"`
			} `json:"peer"`
		} `json:"peers"`
	}
	if err := a.call(http.MethodGet, "/v1/admin/peers", nil, &body); err != nil {
		return "", err
	}
	for _, row := range body.Peers {
		if row.Peer.PeerID == peer {
			return row.Credential, nil
		}
	}
	return "none", nil
}

func wantsGuidedLink(spec onboarding.KindSpec, inputs map[string]any, status string) bool {
	if status != "created" || spec.SubmitAction != onboarding.ActionGrokbotSetup {
		return false
	}
	return inputs["skip_mcp"] != true
}

func credentialModeLine(action string, skip bool) string {
	if action != onboarding.ActionGrokbotSetup {
		return ""
	}
	if skip {
		return modeCLIBearer
	}
	return modeHosted
}

func outcomeLine(res onboarding.SubmitResult) string {
	state := ""
	if res.Setup != nil {
		state = res.Setup.State
	}
	if state == onboarding.SetupQueued || state == onboarding.SetupHeld {
		return "outcome: queued, not connected"
	}
	if res.AuthState == onboarding.AuthVerified && (res.Setup == nil || state == onboarding.SetupProcessed) {
		return "outcome: connected"
	}
	return "outcome: not connected"
}

type agentJSON struct {
	GrokbotTransport string                `json:"grokbot_transport,omitempty"`
	RequestID        string                `json:"request_id,omitempty"`
	Kind             string                `json:"kind,omitempty"`
	PeerID           string                `json:"peer_id,omitempty"`
	PrincipalID      string                `json:"principal_id,omitempty"`
	RouteID          string                `json:"route_id,omitempty"`
	ConnectorName    string                `json:"connector_name,omitempty"`
	Setup            *onboarding.SetupInfo `json:"setup,omitempty"`
	AuthState        string                `json:"auth_state,omitempty"`
	SendDefaults     map[string]string     `json:"send_defaults,omitempty"`
	Status           string                `json:"status,omitempty"`
	WebPath          string                `json:"web_path,omitempty"`
	HumanOutput      string                `json:"human_output,omitempty"`
	Outcome          string                `json:"outcome,omitempty"`
	CredentialMode   string                `json:"credential_mode,omitempty"`
	LinkCode         string                `json:"link_code,omitempty"`
	LinkExpiresAt    string                `json:"link_expires_at,omitempty"`
}

func agentView(res onboarding.SubmitResult, mode string, keepHuman bool, link map[string]any) agentJSON {
	if !keepHuman {
		res.HumanOutput = ""
	}
	view := agentJSON{
		GrokbotTransport: agentTransport(res),
		RequestID:        res.RequestID, Kind: res.Kind, PeerID: res.PeerID, PrincipalID: res.PrincipalID,
		RouteID: res.RouteID, ConnectorName: res.ConnectorName, Setup: res.Setup, AuthState: res.AuthState,
		SendDefaults: res.SendDefaults, Status: res.Status, WebPath: res.WebPath, HumanOutput: res.HumanOutput,
		Outcome: outcomeLine(res), CredentialMode: mode,
	}
	if link != nil {
		view.LinkCode, _ = link["code"].(string)
		view.LinkExpiresAt, _ = link["expires_at"].(string)
	}
	return view
}

// agentAddWriteErr says what an agent add has done whose output could not be written.
// expires is when the link code expires, if the answer says so.
func (a *app) agentAddWriteErr(o opts, res onboarding.SubmitResult, lostInvite, lostLink bool, expires string, err error) error {
	id := a.retainedRequestID // as this run sent it
	peer, route := hubID(ids.Peer, res.PeerID), hubID("route", res.RouteID)
	if route != "" {
		route = "route " + route
	}
	about := inParens(peer, "request "+id, route)
	inspect, missing := a.nextCommand("agent status", id, "REQUEST_ID", opts{})
	extra := " (inspect with " + inspect + ")"
	command := ""
	switch {
	case lostInvite:
		command, missing = a.nextCommand("peer invite", peer, "PEER", o, "ttl")
		extra += "; its one-time token" + lostSecret + "; " + command + " issues a new one" + endedSecret
	case lostLink:
		command, missing = a.nextCommand("peer link", peer, "PEER", opts{})
		extra += "; the link code" + lostSecret + "; " + command + " issues a new one" + usableSecret(expires)
	}
	if res.Status == "created" {
		return a.lostOutput("the agent was added"+about, err, "do not add it again"+extra+missing)
	}
	return fmt.Errorf("%w%s%s", unwritten("the agent already exists"+about, err), extra, missing)
}

func (a *app) showAgent(res onboarding.SubmitResult, mode string, keepHuman bool) error {
	if !keepHuman {
		res.HumanOutput = ""
	}
	if a.json {
		return a.emitValue(agentView(res, mode, keepHuman, nil))
	}
	if res.HumanOutput != "" {
		text := res.HumanOutput
		if !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		if err := a.writeStdout([]byte(text)); err != nil {
			return err
		}
		_ = a.writeAgentLines(a.stderr, res, mode)
		return nil
	}
	return a.writeAgentLines(a.stdout, res, mode)
}

func (a *app) writeAgentLines(w io.Writer, res onboarding.SubmitResult, mode string) error {
	var b bytes.Buffer
	fmt.Fprintf(&b, "request_id %s\n", res.RequestID)
	if res.PeerID != "" {
		fmt.Fprintf(&b, "peer_id %s\n", res.PeerID)
	}
	if res.PrincipalID != "" {
		fmt.Fprintf(&b, "principal_id %s\n", res.PrincipalID)
	}
	if res.RouteID != "" {
		fmt.Fprintf(&b, "route_id %s\n", res.RouteID)
	}
	if res.ConnectorName != "" {
		fmt.Fprintf(&b, "connector_name %s\n", res.ConnectorName)
	}
	if transport := agentTransport(res); transport != "" {
		fmt.Fprintf(&b, "grokbot_transport %s\n", transport)
	}
	if res.AuthState != "" {
		fmt.Fprintf(&b, "auth_state %s\n", res.AuthState)
	}
	if res.Setup != nil {
		fmt.Fprintf(&b, "setup thread_id %s message_id %s delivery_id %s state %s\n",
			res.Setup.ThreadID, res.Setup.MessageID, res.Setup.DeliveryID, res.Setup.State)
	}
	fmt.Fprintln(&b, outcomeLine(res))
	if mode != "" {
		fmt.Fprintln(&b, mode)
	}
	if w == a.stdout {
		return a.writeStdout(b.Bytes())
	}
	_, err := w.Write(b.Bytes())
	return err
}

func redactAgentError(err error, secrets ...string) error {
	var he *hubError
	if !errors.As(err, &he) {
		return err
	}
	blob := he.Message + fmt.Sprint(he.Details)
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		if strings.Contains(blob, secret) || strings.Contains(strings.ToLower(blob), strings.ToLower("bearer "+secret)) {
			he.Message = "the hub rejected the onboarding request"
			he.Details = nil
			return he
		}
	}
	return he
}

func supportedAgentType(t string) bool {
	switch t {
	case onboarding.FieldString, onboarding.FieldSecret, onboarding.FieldBoolean, onboarding.FieldInteger, onboarding.FieldEnum:
		return true
	default:
		return false
	}
}

var agentFieldFlag = map[string]string{
	"name": "name", "name_open": "open-name", "enrol_ttl_seconds": "ttl",
	"principal_id": "principal", "webhook_url": "url", "webhook_key": "key-file",
	"connector_name": "connector-name", "skip_mcp": "skip-mcp", "grokbot_transport": "grokbot-transport",
}

var agentFlagField = map[string]string{
	"name": "name", "open-name": "name_open", "ttl": "enrol_ttl_seconds",
	"principal": "principal_id", "url": "webhook_url", "key-file": "webhook_key",
	"connector-name": "connector_name", "skip-mcp": "skip_mcp", "grokbot-transport": "grokbot_transport",
}

func findAgentKind(specs []onboarding.KindSpec, kind string) (onboarding.KindSpec, bool) {
	for _, spec := range specs {
		if spec.Kind == kind {
			return spec, true
		}
	}
	return onboarding.KindSpec{}, false
}

// unknownAgentKind formats an unknown-kind error on one safe terminal line,
// naming the hub's allowed kinds after sanitizing them.
func unknownAgentKind(cmd, kind string, specs []onboarding.KindSpec) error {
	allowed := make([]string, 0, len(specs))
	seen := map[string]bool{}
	for _, spec := range specs {
		safe := strings.TrimSpace(displayText(spec.Kind))
		if safe == "" || seen[safe] {
			continue
		}
		seen[safe] = true
		allowed = append(allowed, safe)
	}
	msg := cmd + ": unknown kind"
	if safe := strings.TrimSpace(displayText(kind)); safe != "" {
		msg += " " + safe
	}
	if len(allowed) > 0 {
		msg += "; allowed: " + strings.Join(allowed, ", ")
	}
	return usageErr(msg)
}

func rejectAgentFlags(o opts, allowed ...string) error {
	ok := map[string]bool{}
	for _, name := range allowed {
		ok[name] = true
	}
	for name := range o.vals {
		if !ok[name] {
			return usageErr("agent: unknown flag --" + name)
		}
	}
	return nil
}

// Historical Grok status responses omitted the selection and mean legacy.
func agentTransport(res onboarding.SubmitResult) string {
	if res.Kind == "grokbot" && res.GrokbotTransport == "" {
		return "delivery_v1"
	}
	return res.GrokbotTransport
}
