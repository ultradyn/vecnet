package cli

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/XertroV/vecnet/internal/buildinfo"
	"github.com/XertroV/vecnet/internal/clientproc"
	"github.com/XertroV/vecnet/internal/localapi"
	"github.com/XertroV/vecnet/internal/localmcp"
	"github.com/XertroV/vecnet/internal/platform"
	"github.com/XertroV/vecnet/internal/selfupdate"
)

// localReserved is the profile name that no command may create: the MCP server
// of such a profile would be called vecnet-local too.
const localReserved = "local"

var errLocalReserved = usageErr(localapi.TextReservedProfile)

// isLocalReserved holds for every spelling: vecnet-Local beside vecnet-local
// would be as confusing as two servers with one name.
func isLocalReserved(profile string) bool { return strings.EqualFold(profile, localReserved) }

// localHooksAllowed refuses `hook install` for profile, a spelling of the
// reserved name, unless the config has that profile from before: its hooks still
// run, and the audit asks for this command when they are out of date. Its MCP
// server stays refused.
func (a *app) localHooksAllowed(profile string, mcp bool) error {
	path, err := configPath(a.getenv)
	if err != nil {
		return err
	}
	cfg, err := loadConfig(path)
	if err != nil {
		return err
	}
	if _, ok := cfg.Profiles[profile]; !ok {
		return errLocalReserved
	}
	if mcp {
		return usageErr(fmt.Sprintf("%s To install the hooks of the profile %q that you have, leave out --mcp.", localapi.TextReservedProfile, profile))
	}
	return nil
}

// Seams for tests.
var (
	localHubOS   = runtime.GOOS
	localHubTree = clientproc.System()

	// localHubRunner runs systemctl, loginctl, claude and vecnet-hub. The command has
	// the program's path and its whole environment.
	localHubRunner = func(cmd *exec.Cmd) ([]byte, error) {
		cmd.WaitDelay = time.Second // what the program leaves behind can hold its output open
		out, err := cmd.CombinedOutput()
		if errors.Is(err, exec.ErrWaitDelay) {
			err = nil
		}
		return out, err
	}

	// localHubExecutable is the path of this program for a unit or a client's
	// settings. It refuses a copy that will disappear, by the rule of localTemporary.
	localHubExecutable = func() (string, error) {
		exe, err := localExecutable()
		if err != nil {
			return "", err
		}
		bin, warning := defaultBin(exe)
		if warning == "" && bin != "vecnet" {
			return bin, nil
		}
		why, _, _ := strings.Cut(cmp.Or(warning, "executable is not the vecnet command"), ";")
		install := ". Install vecnet first: npm install -g vecnet"
		if v := buildinfo.Current().Version; selfupdate.Prerelease(v) { // the latest may not know this command
			install += "@" + v
		}
		return "", &refusedError{msg: why + ": " + exe + install}
	}

	// localUpdateSystem is the machine that enable looks at to tell if the hub can
	// update itself.
	localUpdateSystem = selfupdate.DefaultSystem

	// localCallTime is how long a command waits for the hub. A send has half of it
	// for each of its two attempts.
	localCallTime = 10 * time.Second
	// localNoteTime is that for a note of `vecnet repair`, whose work is done by then.
	localNoteTime = 2 * time.Second
)

const (
	localPageBytes = 24 << 10 // Claude Code gives its model 30,000 characters of a command's output
	localMaxLog    = 500
)

const localUsage = "vecnet local enable|disable|status|sessions|send|reply|inbox|whoami|log|launch-token|mcp; see vecnet help"

// cmdLocal runs the commands for messages between the sessions of this machine.
// They use the local hub and no profile.
func (a *app) cmdLocal(args []string) error {
	if a.net != "" || a.asSet {
		return usageErr("vecnet local uses no profile; leave out --net and --as")
	}
	if len(args) == 0 {
		return usageErr("usage: " + localUsage)
	}
	cmd := args[0]
	parse := func(positional int, usage string, flags map[string]flagKind) (opts, error) {
		o, err := parseFlags("local "+cmd, args[1:], flags)
		if err == nil && len(o.pos) != positional {
			err = usageErr("usage: vecnet local " + usage)
		}
		return o, err
	}
	// parseText is parse for a command whose second word is a text, such as a diff.
	parseText := func(first string) (opts, error) {
		flags := map[string]flagKind{"hold": boolFlag}
		for _, arg := range args[1:] {
			name, isFlag := strings.CutPrefix(arg, "--")
			if arg == "--" {
				break
			}
			if name, _, _ = strings.Cut(name, "="); isFlag && name != "hold" {
				return opts{}, usageErr(fmt.Sprintf(`local %s: unknown flag %s. If this is the text, put -- before it, after all flags: vecnet local %s %s -- "text"`,
					cmd, firstRunes(oneLine(arg), 80), cmd, first))
			}
		}
		return parse(2, cmd+" "+first+` "text" [--hold]; put -- before a text that begins with -- or is -h, after all flags`, flags)
	}
	switch cmd {
	case "enable":
		o, err := parse(0, "enable [--claude-config-dir DIR]... [--auto-update] [--web [--hub URL --token -]] [--write]", map[string]flagKind{
			"claude-config-dir": multiFlag,
			"auto-update":       boolFlag,
			"web":               boolFlag,
			"hub":               strFlag,
			"token":             strFlag,
			"write":             boolFlag,
		})
		if err != nil {
			return err
		}
		web := localWebOptions{
			enabled:  o.has("web"),
			hasHub:   o.has("hub"),
			hubURL:   o.str("hub"),
			hasToken: o.has("token"),
			tokenArg: o.str("token"),
		}
		return a.localEnable(o.has("write"), o.has("auto-update"), o.all("claude-config-dir"), web)
	case "disable":
		o, err := parse(0, "disable [--purge]", map[string]flagKind{"purge": boolFlag})
		if err != nil {
			return err
		}
		return a.localDisable(o.has("purge"))
	case "refresh": // for the hub, so it is not in the help
		if _, err := parse(0, "refresh", nil); err != nil {
			return err
		}
		return a.localRefresh()
	case "sessions":
		o, err := parse(0, "sessions [--all]", map[string]flagKind{"all": boolFlag})
		if err != nil {
			return err
		}
		return a.localSessions(o.has("all"))
	case "send":
		o, err := parseText("<address>")
		if err != nil {
			return err
		}
		text, err := a.readText(o.pos[1])
		if err != nil {
			return err
		}
		return a.localPost("/v1/local/send", localapi.SendRequest{To: o.pos[0], Text: text, Hold: o.has("hold"), Key: rand.Text()})
	case "reply":
		o, err := parseText("<message_id>")
		if err != nil {
			return err
		}
		text, err := a.readText(o.pos[1])
		if err != nil {
			return err
		}
		return a.localPost("/v1/local/reply", localapi.ReplyRequest{MessageID: o.pos[0], Text: text, Hold: o.has("hold"), Key: rand.Text()})
	case "inbox":
		if _, err := parse(0, "inbox", nil); err != nil {
			return err
		}
		return a.localInbox()
	case "whoami":
		if _, err := parse(0, "whoami", nil); err != nil {
			return err
		}
		return a.localWhoami()
	case "log":
		o, err := parse(0, "log [--limit N]", map[string]flagKind{"limit": strFlag})
		if err != nil {
			return err
		}
		path := "/v1/local/log"
		if o.has("limit") {
			n, err := strconv.Atoi(o.str("limit"))
			if err != nil || n < 1 || n > localMaxLog {
				return usageErr(fmt.Sprintf("local log: --limit must be 1 to %d", localMaxLog))
			}
			path += "?limit=" + strconv.Itoa(n)
		}
		return a.localLog(path)
	case "status":
		if _, err := parse(0, "status", nil); err != nil {
			return err
		}
		return a.localStatus()
	case "launch-token":
		if _, err := parse(0, "launch-token", nil); err != nil {
			return err
		}
		return a.localLaunchTokenCmd()
	case "mcp":
		o, err := parse(0, "mcp --client claude|agy", map[string]flagKind{"client": strFlag})
		if err != nil {
			return err
		}
		client := o.str("client")
		if client != localapi.ClientClaude && client != localapi.ClientAgy {
			return usageErr("local mcp: --client must be claude or agy")
		}
		return a.localMCP(client)
	}
	return usageErr(fmt.Sprintf("local: unknown command %q; use %s", cmd, localUsage))
}

// localPaths are the files of this user's local hub.
func (a *app) localPaths() (localapi.Paths, error) {
	if localHubOS != "linux" {
		return localapi.Paths{}, &refusedError{msg: localapi.TextNeedsLinux}
	}
	p, err := localapi.PathsFor(platform.Home(a.getenv))
	if err != nil {
		return localapi.Paths{}, &refusedError{msg: err.Error()}
	}
	return p, nil
}

// localClient is a client of the local hub. It does not tell whether one runs.
func (a *app) localClient() (*localapi.Client, localapi.Paths, error) {
	p, err := a.localPaths()
	if err != nil {
		return nil, p, err
	}
	c, err := localapi.Dial(p)
	return c, p, err
}

// localDo makes one request for the calling session.
func (a *app) localDo(ctx context.Context, method, path string, in, out any) error {
	c, _, err := a.localClient()
	if err != nil {
		return localFailure(err)
	}
	ctx, cancel := context.WithTimeout(ctx, localCallTime)
	defer cancel()
	return localFailure(c.Do(ctx, method, path, localapi.CallerShell, in, out))
}

// localGet reads path into out. raw is the hub's answer as it came, for --json.
func (a *app) localGet(path string, out any) (raw json.RawMessage, err error) {
	if err := a.localDo(a.ctx, http.MethodGet, path, nil, &raw); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return nil, &refusedError{msg: localapi.TextHubFailed}
	}
	return raw, nil
}

// localJSON is emitJSON for text of other sessions. JSON allows DEL, C1 controls
// and direction characters in a string, where a terminal would act on them, so
// they are written as \uXXXX. The value stays the same.
func (a *app) localJSON(raw []byte) error {
	var safe strings.Builder
	for _, r := range string(raw) {
		if r >= 0x7f && (unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)) {
			fmt.Fprintf(&safe, `\u%04x`, r)
		} else {
			safe.WriteRune(r)
		}
	}
	return a.emitJSON([]byte(safe.String()))
}

// localFailure says what err means to the one who runs the command. What the
// hub refused or did not answer has exit code 2.
func localFailure(err error) error {
	var refused *localapi.Error
	switch {
	case errors.Is(err, localapi.ErrUnsure):
		return &refusedError{msg: localapi.TextSendUnsure}
	case errors.Is(err, localapi.ErrDown) && errors.Is(err, fs.ErrPermission):
		return &refusedError{msg: localapi.TextHubBlocked}
	case errors.Is(err, localapi.ErrDown), errors.Is(err, context.DeadlineExceeded):
		return &refusedError{msg: localapi.TextHubDown}
	case !errors.As(err, &refused):
		return err
	case refused.Code == "", refused.Code == localapi.CodeInternal, refused.Code == localapi.CodeUnauthenticated:
		return &refusedError{msg: localapi.TextHubFailed}
	}
	text := refused.Message
	var candidates []localapi.Candidate
	if raw, err := json.Marshal(refused.Details["candidates"]); err == nil {
		_ = json.Unmarshal(raw, &candidates)
	}
	for _, c := range candidates {
		text += "\n  " + localLine(localTitle(c.Address, c.Name), localapi.TextState(c.State), fmt.Sprintf("pid=%d", c.PID), localField("dir", c.Cwd))
	}
	return &refusedError{msg: text}
}

func (a *app) localPost(path string, in any) error {
	p, err := a.localPaths()
	if err != nil {
		return err
	}
	sent, err := localapi.Store(a.ctx, p, localCallTime/2, path, localapi.CallerShell, in)
	if err != nil {
		return localFailure(err)
	}
	if a.json {
		raw, err := json.Marshal(sent)
		if err != nil {
			return err
		}
		return a.localJSON(raw)
	}
	_, err = fmt.Fprintln(a.stdout, oneLine(localapi.TextStored(sent.MessageID, sent.To, sent.ToName, sent.Next)))
	return err
}

func (a *app) localSessions(all bool) error {
	path := "/v1/local/sessions"
	if all {
		path += "?all=1"
	}
	var list localapi.SessionList
	raw, err := a.localGet(path, &list)
	if err != nil {
		return err
	}
	if a.json {
		return a.localJSON(raw)
	}
	if len(list.Sessions) == 0 {
		_, err := fmt.Fprintln(a.stdout, "no sessions. A session registers at its next prompt.")
		return err
	}
	var out strings.Builder
	for _, s := range list.Sessions {
		var you, kind, ambiguous string
		if list.You != nil && *list.You == s.Address {
			you = "this session"
		}
		if !s.Addressable {
			kind = "teammate"
		}
		if s.Ambiguous {
			ambiguous = "ambiguous"
		}
		out.WriteString(localLine(localTitle(s.Address, s.Name), localapi.TextState(s.State), you, kind, ambiguous,
			localParent(s.Parent), localField("dir", s.Cwd), localField("title", s.Title)) + "\n")
	}
	_, err = io.WriteString(a.stdout, out.String())
	return err
}

func (a *app) localWhoami() error {
	var who localapi.Whoami
	raw, err := a.localGet("/v1/local/whoami", &who)
	if err != nil {
		return err
	}
	if a.json {
		return a.localJSON(raw)
	}
	title := who.Address
	if who.Client != localapi.ClientTerminal {
		title = localTitle(who.Address, who.Name)
	}
	_, err = fmt.Fprintln(a.stdout, localLine(title, localParent(who.Parent)))
	return err
}

func (a *app) localLaunchTokenCmd() error {
	var raw json.RawMessage
	if err := a.localDo(a.ctx, http.MethodPost, "/v1/local/launch-token", struct{}{}, &raw); err != nil {
		return err
	}
	var tok localapi.LaunchToken
	if err := json.Unmarshal(raw, &tok); err != nil || !localapi.ValidLaunchToken(tok.Token) {
		return &refusedError{msg: localapi.TextHubFailed}
	}
	if a.json {
		return a.localJSON(raw)
	}
	_, err := fmt.Fprintln(a.stdout, tok.Token)
	return err
}

// localStatus prints what the hub says about itself, and what enable installed.
// The second part comes without a hub too. --json has only the first.
func (a *app) localStatus() error {
	var st localapi.Status
	raw, err := a.localGet("/v1/local/status", &st)
	err = a.localNotEnabled(err)
	if a.json {
		if err != nil {
			return err
		}
		return a.localJSON(raw)
	}
	var installed []string
	if p, e := a.localPaths(); e == nil {
		in, e := readInstall(p)
		if e != nil {
			installed = []string{e.Error()}
		}
		if in != nil {
			var active bool
			installed, active = a.localInstalled(p, in)
			// These two send the reader to this command.
			var refused *refusedError
			if !in.Disabled && errors.As(err, &refused) && (refused.msg == localapi.TextHubDown || refused.msg == localapi.TextHubFailed) {
				repair := localEnableAgain
				if _, e := localapi.Dial(p); e == nil && active && refused.msg == localapi.TextHubDown {
					repair = localHubRestart // it has its credential, so enable would not restart it
				}
				advice := ". Repair it with: " + repair
				if why := localStartError(p); why != "" {
					advice = ": " + why
				}
				err = &refusedError{msg: "the local hub does not work" + advice}
			}
		}
	}
	if err != nil {
		for _, line := range installed {
			fmt.Fprintln(a.stdout, oneLine(line))
		}
		return err
	}
	lines := []string{
		fmt.Sprintf("local hub %s, running since %s", st.Version, st.StartedAt),
		fmt.Sprintf("sessions: %d running, %d listed", st.Sessions.Running, st.Sessions.Listed),
	}
	if older := localHubOlder(st); older != "" {
		lines = append(lines, "this vecnet is "+older)
	}
	for _, line := range [][2]string{
		{localapi.ClientClaude, st.Formats[localapi.ClientClaude]},
		{localapi.ClientAgy, st.Formats[localapi.ClientAgy]},
		{"updates", localUpdates(st.Version, st.Updates)},
		{"web", localWebStatus(st.Web)},
		{"config error", st.ConfigError},
		{"storage error", st.StorageError},
	} {
		if line[1] != "" {
			lines = append(lines, line[0]+": "+line[1])
		}
	}
	lines = append(lines, installed...)
	for i := range lines {
		lines[i] = oneLine(lines[i])
	}
	_, err = fmt.Fprintln(a.stdout, strings.Join(lines, "\n"))
	return err
}

// localHubOlder says that the hub still runs an older version than this vecnet, and what to
// do. It is "" when the hub does not, installs this version, or has found that this one
// does not work.
func localHubOlder(st localapi.Status) string {
	own := buildinfo.Current().Version
	if !selfupdate.Newer(own, st.Version) || st.Updates.State == "installing" && st.Updates.Latest == own || own == st.Updates.FailedVersion {
		return ""
	}
	return fmt.Sprintf("%s, and the hub still runs %s. Run: %s", own, st.Version, localEnableAgain)
}

// repairLocalHubNote is that for `vecnet repair`, which does not move the hub of vecnet
// local. It is "" where that is not enabled or does not answer.
func (a *app) repairLocalHubNote() string {
	if localHubOS != "linux" {
		return ""
	}
	p, err := a.localPaths()
	if err != nil {
		return ""
	}
	if in, err := readInstall(p); err != nil || in == nil || in.Disabled {
		return ""
	}
	ctx, cancel := context.WithTimeout(a.ctx, localNoteTime)
	defer cancel()
	var st localapi.Status
	if a.localDo(ctx, http.MethodGet, "/v1/local/status", nil, &st) != nil {
		return ""
	}
	if older := localHubOlder(st); older != "" {
		return "vecnet local: this vecnet is " + older
	}
	return ""
}

// localNotEnabled replaces TextHubDown, which sends people to status, when there is no
// hub because vecnet local is not enabled.
func (a *app) localNotEnabled(err error) error {
	var refused *refusedError
	if !errors.As(err, &refused) || refused.msg != localapi.TextHubDown {
		return err
	}
	p, e := a.localPaths()
	if e != nil {
		return err
	}
	if in, e := readInstall(p); e != nil || in != nil && !in.Disabled {
		return err
	}
	return &refusedError{msg: localapi.TextNotEnabled}
}

// localUpdates is the state of automatic updates, "" from a hub without them. running
// is the hub's version.
func localUpdates(running string, u localapi.StatusUpdates) string {
	text := u.State
	code, reason := localUnavailable(u)
	// It can begin with the reason of the failed version, which comes at the end.
	reason = strings.TrimPrefix(strings.TrimPrefix(reason, u.FailedReason), "; ")
	if code != "" && reason != "" {
		code += "; "
	}
	if reason = code + reason; reason != "" {
		text += " (" + reason + ")"
	}
	if u.Latest != "" {
		text += ", latest " + u.Latest
	}
	if u.State == "unavailable" && u.Reason != selfupdate.ReasonDevelopment {
		text += localLooksAgain
	}
	if u.FailedVersion != "" {
		text += fmt.Sprintf(". %s failed, and %s is running: %s", u.FailedVersion, running, u.FailedReason)
	}
	return text
}

// localLooksAgain follows why updates are unavailable, except in a development build,
// which never looks.
const localLooksAgain = ". The hub looks again at its next check. To make it look at once: " + localHubRestart

// localUnavailable splits the reason of u into why updates are unavailable, "" when
// they are not, and the rest.
func localUnavailable(u localapi.StatusUpdates) (why, rest string) {
	if u.State != "unavailable" {
		return "", u.Reason
	}
	code, rest, _ := strings.Cut(u.Reason, "; ")
	return localUpdateReason(code), rest
}

// localUpdateReason says what a code of package selfupdate means. Any other text stays.
func localUpdateReason(code string) string {
	switch code {
	case selfupdate.ReasonUnsupportedOS:
		return "there are no automatic updates for this system"
	case selfupdate.ReasonContainer:
		return "the hub runs in a container"
	case selfupdate.ReasonNotNPMGlobal:
		return "this vecnet is no global npm install"
	case selfupdate.ReasonVersion:
		return "the installed npm package has another version than the hub"
	case selfupdate.ReasonNoNPM:
		return "npm was not found or does not work"
	case selfupdate.ReasonPrefix:
		return "npm installs global packages in another directory than the one with this vecnet"
	case selfupdate.ReasonNotWritable:
		return "you cannot write to npm's global directory"
	case selfupdate.ReasonDetectFailed:
		return "the hub could not look at its installation"
	case selfupdate.ReasonDevelopment:
		return "this is a development build"
	}
	return code
}

func (a *app) localLog(path string) error {
	var log localapi.Log
	raw, err := a.localGet(path, &log)
	if err != nil {
		return err
	}
	if a.json {
		return a.localJSON(raw)
	}
	if len(log.Messages) == 0 {
		_, err := fmt.Fprintln(a.stdout, "no messages")
		return err
	}
	var out strings.Builder
	out.WriteString(localapi.TextTrust + "\n")
	for _, m := range log.Messages {
		out.WriteString(localMessage(m, "to="+m.To, "sent="+m.SentAt, "status="+m.Status))
	}
	_, err = io.WriteString(a.stdout, out.String())
	return err
}

// localInbox prints waiting messages and then reports them as shown.
func (a *app) localInbox() error {
	var box localapi.Inbox
	raw, err := a.localGet("/v1/local/inbox", &box)
	if err != nil {
		return err
	}
	printed := box.Messages
	switch {
	case a.json:
		err = a.localJSON(raw)
	case len(box.Messages) == 0:
		_, err = fmt.Fprintln(a.stdout, "no waiting messages")
	default:
		var page string
		page, printed = localInboxPage(box, a.localUnnamed(box))
		_, err = io.WriteString(a.stdout, page)
	}
	if err != nil || len(printed) == 0 {
		return err
	}
	shown := localapi.ShownRequest{Peer: box.Peer, Lease: box.Lease}
	for _, m := range printed {
		shown.Items = append(shown.Items, localapi.ShownItem{DeliveryID: m.DeliveryID, Full: !m.Truncated})
	}
	// The messages are printed, so a signal that comes now must not stop this.
	if err := a.localDo(context.WithoutCancel(a.ctx), http.MethodPost, "/v1/local/shown", shown, nil); err != nil {
		a.warn("these messages may come again: %v", err)
	}
	return nil
}

// localUnnamed returns the ids of the mail that box only counts, when no later
// inbox will have it either: with nothing but lost texts among the oldest mail
// that the hub looks at, it always answers with the same ones. The log has the
// ids. It is oldest first, so mail that came after box is left out. It holds the
// last messages of the whole machine, so an older one has no id here.
func (a *app) localUnnamed(box localapi.Inbox) (ids []string) {
	if box.More == 0 || slices.ContainsFunc(box.Messages, func(m localapi.Message) bool { return !m.Truncated }) {
		return nil
	}
	var log localapi.Log
	if _, err := a.localGet(fmt.Sprintf("/v1/local/log?limit=%d", localMaxLog), &log); err != nil {
		return nil // the page still has their number
	}
	for _, m := range log.Messages {
		known := slices.ContainsFunc(box.Messages, func(b localapi.Message) bool { return b.MessageID == m.MessageID })
		if m.To == box.Messages[0].To && m.Status != "shown" && !known && len(ids) < box.More {
			ids = append(ids, m.MessageID)
		}
	}
	return ids
}

// localInboxPage returns the text for the messages of box that fit in one page,
// at least one, and those messages. One whose full text is lost comes again each
// time, so it gets only the room that the others leave. The page asks for another
// run only if that can bring a whole message. If not, it names what is left out,
// of which unnamed is the part that is not in box.
func localInboxPage(box localapi.Inbox, unnamed []string) (page string, printed []localapi.Message) {
	blocks := make([]string, len(box.Messages))
	take := make([]bool, len(box.Messages))
	var lost []string
	for _, m := range box.Messages {
		if m.Truncated {
			lost = append(lost, m.MessageID)
		}
	}
	again := box.More > 0 && len(lost) < len(box.Messages) // the hub can have more whole ones
	total := box.More + len(box.Messages)
	size := len(localapi.TextTrust) + 1 + max(len(localMore(total)), len(localLeftOut(total, slices.Concat(lost, unnamed))))
	count := 0
	for _, cut := range []bool{false, true} {
		for i, m := range box.Messages {
			if m.Truncated != cut {
				continue
			}
			blocks[i] = localMessage(m, "sent="+m.SentAt)
			if count > 0 && size+len(blocks[i]) > localPageBytes {
				break
			}
			take[i] = true
			size += len(blocks[i])
			count++
		}
	}
	var out strings.Builder
	out.WriteString(localapi.TextTrust + "\n")
	var left []string
	for i, m := range box.Messages {
		switch {
		case take[i]:
			out.WriteString(blocks[i])
			printed = append(printed, m)
		case m.Truncated:
			left = append(left, m.MessageID)
		default:
			again = true
		}
	}
	if size > localPageBytes { // then it is the only one
		fmt.Fprintf(&out, "This is long. If your client shortened it, read the file it names, or use vecnet_thread %s.\n", printed[0].MessageID)
	}
	switch more := total - len(printed); {
	case more == 0:
	case again:
		out.WriteString(localMore(more))
	default:
		out.WriteString(localLeftOut(more, slices.Concat(left, unnamed)))
	}
	return out.String(), printed
}

func localMore(n int) string { return fmt.Sprintf("(+%d more. Run this again.)\n", n) }

// localLeftOut is for n messages that no other run prints.
func localLeftOut(n int, ids []string) string {
	names := ""
	if len(ids) > 0 {
		names = ": " + oneLine(strings.Join(ids, " "))
	}
	return fmt.Sprintf("(+%d more did not fit%s. Read them with vecnet_thread, or see vecnet local log --limit %d.)\n", n, names, localMaxLog)
}

// localMessage is a header line and the text of m. The text is indented, so that
// no line of it can pass for a header or for a line of vecnet's own.
func localMessage(m localapi.Message, fields ...string) string {
	header := slices.Concat([]string{"msg=" + m.MessageID, "from=" + m.From, `name="` + m.FromName + `"`}, fields)
	if m.Truncated {
		header = append(header, "cut=true")
	}
	return oneLine(strings.Join(header, " ")) + "\n  " + strings.ReplaceAll(cleanText(m.Text), "\n", "\n  ") + "\n"
}

// localLine joins the parts that are not empty.
func localLine(parts ...string) string {
	return oneLine(strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), "  "))
}

func localTitle(address, name string) string { return address + " (" + name + ")" }

func localParent(address *string) string {
	if address == nil {
		return ""
	}
	return localField("parent", *address)
}

func localField(name, value string) string {
	if value == "" {
		return ""
	}
	return name + "=" + value
}

// cleanText makes text of another session safe for a terminal. Line breaks, all
// written as \n, and tabs stay. All other control characters go, and those that
// change the direction of writing.
func cleanText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\t':
			return r
		case r == '\n', r == '\r', r == '\u0085', r == '\u2028', r == '\u2029':
			return '\n'
		case unicode.IsControl(r), unicode.Is(unicode.Bidi_Control, r):
			return -1
		}
		return r
	}, s)
}

// oneLine is cleanText on one line.
func oneLine(s string) string {
	return strings.NewReplacer("\n", " ", "\t", " ").Replace(cleanText(s))
}

// localMCP serves the client that started this process until it closes stdin, or
// until a signal ends the context. It starts without a hub too: one can come later.
func (a *app) localMCP(client string) error {
	p, err := a.localPaths()
	if err != nil {
		return err
	}
	in, canRead := a.stdin.(io.ReadCloser)
	out, canWrite := a.stdout.(io.WriteCloser)
	if !canRead || !canWrite { // Serve closes both to end a call that blocks
		return errors.New("local mcp: stdin and stdout must be files or pipes")
	}
	return localmcp.Serve(a.ctx, localmcp.Options{
		Client: client, Version: buildinfo.Current().Version, Paths: p, Tree: localHubTree, In: in, Out: out,
	})
}
