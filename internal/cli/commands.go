// Package cli is the `vecnet` command line client (PROTOCOL §13.7). It
// talks to a hub over HTTP only. Its internal dependencies are envelope and,
// for `vecnet tui`, the operator client and TUI packages; none of them links
// the hub.
//
// Exit codes: 0 ok, 1 usage (or a local error such as an unreadable file),
// 2 the hub answered with an error (printed as "code: message"), 3 network.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/oklog/ulid/v2"

	"github.com/XertroV/vecnet/internal/buildinfo"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/hubid"
	"github.com/XertroV/vecnet/internal/hubnotice"
	"github.com/XertroV/vecnet/internal/ids"
	"github.com/XertroV/vecnet/internal/inboxview"
	"github.com/XertroV/vecnet/internal/opapi"
	"github.com/XertroV/vecnet/internal/platform"
)

// Exit codes.
const (
	exitOK      = 0
	exitUsage   = 1
	exitHub     = 2
	exitNetwork = 3
)

// uploadTimeout bounds one attachment upload (blobs are up to 25 MiB).
const uploadTimeout = 10 * time.Minute

const usageText = `usage: vecnet [--net PROFILE] [--as PEER_ID] [--json] <command> [args]

messaging:
  send <recipient…> "text" (--wake|--wake-idle|--hold) [--thread ID] [--reply-to MSG]
       [--attach FILE]… [--title T] [--idempotency-key K]       text "-" reads stdin
       recipients are peer ids (or group/team ids); names are refused
  send --thread <thr_ID> "text" (--wake|--wake-idle|--hold)
       existing thread participants are the recipients; priority has no default
  reply <message_id> "text" (--wake|--wake-idle|--hold) [--thread ID] [--attach FILE]…
  react <message_id> <emoji|name> [--remove] [--wake|--wake-idle|--hold]
       default priority depends on the emoji: ✅ ❓ ❗ wake_idle, others hold
  mcp                                 stdio MCP relay to the hub's /mcp as this profile [--as X]; needs --net P
  inbox [--since CURSOR] [--ack] [--limit N] [--include-sender-chain] [--no-display-proof]
  blob get SHA [--blob-id ID] --out PATH [--json]
       URLs are short-lived; call get again whenever you need the file, as long as it hasn't expired.
  ack <cursor>
  watch [--for-monitor] [--since CURSOR] [--auto-ack] [--deliveries-only] [--once]
       does not ack; use --auto-ack or vecnet ack <cursor> to avoid replaying
       the log after a restart. No --auto-ack in a Claude Code Monitor: it can
       cut or drop lines, which would then be acked unseen
       --once exits 0 right after the first printed wake/wake_idle delivery;
       never with --auto-ack
  hook [--event user-prompt|post-tool|session-start|app-server] [--profile P] [--auto-ack] [--mcp vecnet-P]
       Claude Code hook: always exits 0; --mcp names the registered MCP server in its hints
  hook --client pi [--profile P]      pi extension hook: JSON payload on stdin, {"additionalContext"} on stdout
  hook --client codex --event user-prompt|post-tool|session-start
       generic shared Codex hook: no peer content or claims; delivery uses the exact-thread connector
  hook --event app-server --claim NONCE --priorities wake[,wake_idle] --expect-hub URL --expect-caller PEER_ID
  hook --release --claim NONCE
  hook install [--client claude|codex|agy|pi] [--profile P] [--write] [--settings PATH] [--auto-ack] [--mcp]
       claude: .claude/settings.local.json (SessionStart, UserPromptSubmit, PostToolUse); SessionStart only registers the session
       a default target that is Claude Code's own settings.local.json (<config dir>, else ~/.claude) is refused: only a session started above it loads it
       --mcp: the hooks name MCP server vecnet-P; claude registers it (claude mcp add), agy merges .agents/mcp_config.json
       --settings-only (Claude, with --settings PATH): do not change MCP registration
  hook install --client agy [--profile P] [--mcp] [--dry-run|--write]
       agy workspace hooks: .agents/hooks.json group vecnet-P (SessionStart, PreInvocation); each git worktree needs its own
  hook install --client pi [--profile P] [--global|--settings PATH] [--dry-run|--write]
       pi extension vecnet-P.ts in ./.pi/extensions (or ~/.pi/agent/extensions with --global): prompt and post-tool delivery
  hook install --client codex [--settings PATH] [--bin PATH] [--dry-run|--write] [--rollback BACKUP]
       generic hook migration; default previews a diff; --write saves a rollback backup; custom hooks survive
       rollback refuses drift; review trust in Codex /hooks yourself (never changed automatically)
  codex setup [--thread UUID] [--codex-home DIR] [--settings PATH] [--bin PATH] [--dry-run]
       [--ttl DUR] [--idle-dormant DUR] [--attended] [--renew] [--expect-generation GENERATION]
       existing --net profile; defaults to CODEX_THREAD_ID, never a recent thread; dry-run does not bind
  codex status [--thread UUID] [--codex-home DIR] [--json]
       read-only: ready requires fresh (30s), matching-owner, ready/live connector status; unresolved legacy bindings block readiness
       enrollment automatically stages/activates supported standalone delivery; retry pending setup with vecnet repair
       requires Node >=22.18, Linux user systemd or Windows Task Scheduler, and a supported app-server host; docs/connectors/codex-appserver.md
  claude canary enable|disable                    needs --net P; per-profile native canary opt-in (local record, no hub request)
       one peer recipient per user, never --as or a principal; never clears an opt-out
  claude deliveries [--json]                      needs --net P; the wakes tried for this profile's Claude sessions, from the local record
       state=released disposition=attempted means that the wake was handed to Claude Code; whether the session took it
       is not known; the message stays in the inbox until it is acknowledged
  projects list [--json] | projects forget PATH
       private local installation inventory; forgetting leaves hooks and ownership intact
  repair [--status] [--yes] [--json]
       reconcile all registered managed files/runtime and retry pending enrollment; --status reads the last result
       --yes also ends active launcher sessions when it upgrades a launcher; without it repair asks,
       and outside a terminal it refuses if it knows of such a session; a launcher that does not say how many it has is restarted with a warning
  hook rebind [--profile P] [--client pi|claude]
       hand off the profile's hook to this agent session (run from its tool)
  codex bind [--thread UUID] [--codex-home DIR] [--ttl DUR] [--idle-dormant DUR] [--attended] [--renew]
       [--expect-generation GENERATION]; thread defaults to CODEX_THREAD_ID; handoff requires expected generation
       opt in to app-server delivery; ttl defaults to 24h (1h–168h); unattended needs -a never or auto reviewer
  codex unbind [--thread UUID [--codex-home DIR]] | codex bindings [--json]
  launcher setup --project ALIAS --repo PATH --base-ref REF [--backend codex-app-server|acp] [--write] [--force]
       native: [--codex-home DIR] [--model M] [--effort E]; ACP: --acp-command PATH [--acp-arg ARG]… [--acp-provider claude] [--acp-mode default]
  launcher install [--source CHECKOUT] [--node PATH] [--vecnet-bin PATH] [--write] [--enable] [--start]
  launcher status | launcher check                 selected --net profile; setup/install preview unless --write
  threads [--limit N]
  thread <id> [--after MESSAGE_ID] [--limit N]
  thread budget <id> <n>                          set budget_remaining
  thread archive <id>                             archive in the operator view
  thread unarchive <id>                           unarchive in the operator view
  peers
  whoami [--json]                      authenticated credential kind and identity
  groups create <peer…> | groups add <grp> <peer…> | groups list | groups unarchive <grp>
  presence set <idle|working|blocked|offline> [--note T]
  presence subscribe <all|teams|none>
  avatar set <FILE|https://URL> | avatar clear       PNG, JPEG, GIF or WebP, at most 2 MiB;
       the hub crops it square and stores 128x128; a URL is fetched by the hub
  receipt <delivery_id> <processed|read|failed> [--note T]
  enrol --hub URL --token (T|-) --profile NAME      "-" reads the token from stdin;
       [--allow-insecure-http]                   http:// is refused off loopback/LAN without it
       (preferred: keeps it out of shell history and ps); else $VECNET_ENROL_TOKEN
       --name N picks your display name when the invite leaves it open (once);
       the profile then defaults to its lowercase slug
       a credential that profile NAME already holds is replaced; the config from
       before is kept as config.toml.enrol-<time>.bak, which holds live credentials
  profile show | pin [--accept FP] | repoint URL [--force] | follow
       inspect or pin the hub identity, or verify a new hub URL before repointing
  guide [--net P]                                    the agent manual, filled in for profile P; needs no config

between the AI sessions of this machine (Linux; through vecnet-hub --local, without --net and --as):
  local enable [--claude-config-dir DIR]… [--auto-update] [--web [--hub URL --token -]] [--write]
       installs the local hub as a systemd user service, and the hooks and the MCP server
       in Claude Code and agy; a preview without --write; run it again after an upgrade.
       --claude-config-dir names a directory that some sessions have in CLAUDE_CONFIG_DIR;
       --auto-update lets the hub install new releases from npm by itself;
       --web lists this machine's sessions in a main hub's web UI (with --hub URL --token -
       to redeem a host invite from stdin)
  local disable [--purge]             removes all that again and keeps the messages; --purge
       deletes them too
  local sessions [--all]              address, state and directory of each; --all adds those
       that stopped over 7 days ago
  local send <address> "text" [--hold]          starts a thread; text "-" reads stdin
       an address is claude:<id>, agy:<id>, an id alone, its first 8 or more characters,
       terminal, or parent (the session that started this one);
       wakes an idle session if it can, unless --hold is given; put -- before a text
       that begins with -- or is -h, after all flags
  local reply <message_id> "text" [--hold]      answers a message in its thread; text "-" reads stdin
  local inbox                         prints waiting messages and marks them as read
       --json prints the hub's whole answer at once, for scripts; agents use the text form
  local whoami                        the session that this shell belongs to, or terminal
  local log [--limit N]               the last messages of all sessions (50, at most 500)
  local status                        the local hub itself
  local launch-token                  print a one-hour, single-use token that links a session you start
  local mcp --client claude|agy       stdio MCP server for these messages, started by the client

admin (operator credential):
  notice post --kind K --message TEXT [--at TIME] [--new-url URL] [--expires DUR|TIME]
  notice list | clear (ID | --kind K)
  principal add --name N
  principal limits <prn> --max-peers N --creates-per-hour N --kinds K[,K]
  principal scope <prn> (--allow IDS|--deny IDS|--allow IDS --deny IDS|--clear)
       default scopes for peers it creates later; replaces both lists, as peer scope does
  principal list
  principal rotate <prn> [--confirm-revoke]
       prints a new secret, once; the old one, its open streams and the event subscriptions
       made with it end at once. OAuth logins and secrets that its peers hold themselves stay.
       The operator's own principal holds the secret in use here and asks for --confirm-revoke
  peer add --kind K --name N [--principal PRN]
  peer invite [--name N [--open-name]] [--kind K] [--principal PRN] [--ttl 24h] [--profile P] [--copy]
       adds the peer and prints a short block to paste to the agent (token valid --ttl,
       max 7d); --copy also puts it on the clipboard; without --name, or with
       --open-name, the agent picks its name at enrol
  peer invite <peer> [--ttl 24h] [--copy]             re-issues a token for a peer not yet enrolled
  invite status <peer> | invite revoke <peer>         an invite's state (never its token), or withdraw it:
       the unredeemed token stops enrolling; no-op when none is live; never touches
       an enrolled peer's secret (peer disable / peer rotate). Also: peer invite status|revoke
  peer move <peer> --principal PRN
  peer link <peer>                                    prints a peer's 12-character OAuth link code
  agent kinds [--kind KIND]
       onboarding kinds and prompt templates from the hub
  agent add --kind KIND [--name N] [--open-name] [--ttl 24h] [--principal PRN]
       [--url URL] [--key-file PATH] [--connector-name NAME] [--skip-mcp]
       [--grokbot-transport delivery_v1|recipient_drain_v1] [--request-id ID] [--confirm-revoke]
       one hub submit; a routine key is read only from --key-file, never argv or the environment
       --skip-mcp selects CLI bearer and does not request a link
       the guided link revokes a live bearer and asks for --confirm-revoke first
  agent link <peer> [--confirm-revoke]
       guided link step, with the same bearer warning before peer link
  agent status REQUEST_ID
       safe onboarding status; queued is not connected
  peer avatar <peer> (FILE|https://URL|--clear)       set or clear any peer's avatar
  peer rotate <peer>
  peer scope <peer> (--allow IDS|--deny IDS|--allow IDS --deny IDS|--clear)
       IDS: comma-separated or repeated; replaces both lists, so --deny alone ends an allow-list;
       --clear removes both: the peer may then message everyone
  peer limits <peer> --sends-per-min N --threads-per-hour N
  peer rename <id> <name>
  peer disable <id> | peer enable <id> | peer archive <id> | peer unarchive <id>
  host invite [--ttl 24h] [--copy]    prints the command to run on the machine, once
  host list                           machines that may report, and when each last did
  host revoke <host_id>
  route add --owner ID --url URL | route verify <route_id>
  route add --owner ID --kind grokbot --url URL --key-file PATH [--grokbot-transport delivery_v1|recipient_drain_v1]
  route list [--json] | route rotate <route_id> --key-file PATH | route remove <route_id>
  route update <route_id> [--url URL] [--key-file PATH] [--grokbot-transport delivery_v1|recipient_drain_v1]
  route stats <peer_id|route_id|sub_id> [--json]
       the crsr_ key is read only from a file, 0600, never from argv
  source add --kind github --name N --route ID [--events A,B] [--priority P]
       prints the ingress URL and the secret, once
  source list
  subscriptions list | subscriptions pause <id> | subscriptions resume <id>
  team add --name N [--members IDS]
  team list | team members <id> --add IDS         adds only; IDS: comma-separated or repeated
  dead-letters list | dead-letters retry <dly> | dead-letters discard <dly>
  notify set (--url URL --filter F [--url URL --filter F]…|--clear)
       replaces every notification route; --clear removes them all
  diag mcp [--peer ID] [--method M] [--limit N] [--follow]
  audit [--limit N]
  prefs list | prefs get KEY | prefs set KEY VALUE [--preview] [--apply-existing]
       [--confirm-risk CODE]… | prefs set --reset KEY
       operator preferences; durations are whole seconds or a number plus s/m/h/d;
       a conflict is not retried, and --confirm-risk names each required risk
  tui                                                 the operator's terminal client

  --version | version                                 print the version

flags may appear anywhere; "--" ends flag parsing, so text that looks like a
flag is sent as is: vecnet send PEER --wake -- -h

config: $VECNET_CONFIG, else $XDG_CONFIG_HOME/vecnet/config.toml, else ~/.config/vecnet/config.toml
cache:  $XDG_CACHE_HOME/vecnet/, else ~/.cache/vecnet/
exit:   0 ok, 1 usage, 2 hub error, 3 network
`

// Run is the CLI entry point: args exclude the program name; config and
// cache paths are resolved only through getenv. SIGINT/SIGTERM end a
// running watch cleanly.
func Run(args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return RunContext(ctx, args, stdin, stdout, stderr, getenv)
}

// RunContext is Run under ctx: cancelling it ends `watch` with exit 0 and
// aborts any other command.
func RunContext(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) int {
	a := &app{ctx: ctx, stdin: stdin, stdout: stdout, stderr: stderr, getenv: getenv}
	// A client starts these at each step and reads their output, so they come
	// before all startup work and before flags that print the help.
	if len(args) > 1 && args[0] == "local" {
		switch args[1] {
		case "hook":
			a.localHook(args[2:])
			return exitOK
		case "waiter":
			return a.exit(a.localWaiter(args[2:]))
		}
	}
	rest, help, err := a.parseGlobal(args)
	if err != nil {
		return a.exit(err)
	}
	if help || (len(rest) > 0 && rest[0] == "help") {
		fmt.Fprint(stdout, usageText)
		return exitOK
	}
	if len(rest) == 0 {
		fmt.Fprint(stderr, usageText)
		return exitUsage
	}
	if len(rest) == 1 && (rest[0] == "--version" || rest[0] == "version") {
		fmt.Fprintln(stdout, "vecnet "+buildinfo.Current().Version)
		return exitOK
	}
	return a.exit(a.runCommand(rest))
}

// runCommand checks explicit typed arguments before startup can observe local
// installations or schedule repair. Handlers use the same parser/checks, also
// protecting internal callers and retries without a second flag grammar.
func (a *app) runCommand(rest []string) error {
	a.command = rest[0]
	if _, scoped := idCommandFlags[rest[0]]; scoped {
		if _, err := a.parseIDFlags(rest[0], rest[1:]); err != nil {
			return err
		}
	}
	a.localStartup(rest)
	a.auditClaudeHooks(rest)
	err := a.dispatch(rest[0], rest[1:])
	a.noteLostSend()
	return err
}

// app is one invocation.
type app struct {
	ctx            context.Context
	stdin          io.Reader
	stdout, stderr io.Writer
	getenv         func(string) string

	net, as       string // --net, --as
	asSet         bool   // explicit empty --as is different from omission
	command       string // trusted command name for schema-help guidance
	json          bool   // --json
	inHook        bool   // hooks never TOFU or rewrite trust state
	stdinConsumed bool   // a retry cannot consume stdin again
	inMCP         bool   // stdio relay startup refusals must make no requests
	// retainedRequestID is the agent-add id for this process, generated or
	// explicit, so a verified hub follow redispatches the same submission.
	retainedRequestID string
	// lostSend is the request of a send that may be stored although no answer
	// says so. A verified hub follow posts it again unchanged.
	lostSend *envelope.SendRequest
	// sent is the profile that this command first used, see sendAs. When the command
	// runs again after a hub move (rerun), it must not act as another peer.
	sent             sentProfile
	rerun            bool
	prefsCmd         bool // preferences exit codes and JSON errors
	claudeDeliverCmd bool // claude deliver's private 0/2/3/4/5 exit contract
	// claudeDeliverParsed marks claude deliver's flags parsed: a later usage
	// error is a pre-write refusal (5), not a flag-parse failure (2).
	claudeDeliverParsed bool
	localRuntime        func(context.Context) error // runtime port for disposable setup fixtures
	// An explicit per-app inventory also enters the task check on other OSes
	// for isolated repair fixtures. Nil retains native platform selection.
	localLauncherTasks func(context.Context) ([]string, error)
	localRepairStart   func(*exec.Cmd) error // process port for isolated maintenance tests
	// launcherEnds is asked before an explicit repair restarts a launcher that says
	// this. Nil agrees.
	launcherEnds         func(meta launcherManaged, says launcherSays) error
	repairNote           func(string) // takes what a repair did that its report has to say
	repairStopped        func(launcherStoppedNote)
	repairUnasked        func(launcherUnasked)
	localProjectRoot     string // saved enrollment target during repair; never ownership
	localEnrollmentRetry bool   // saved intent must never clear durable unbind opt-out
}

// exit prints err and maps it to an exit code. Preferences commands use the
// preferences contract (usage 2, validation/conflict/refusal 1); every other
// command keeps the mapping below.
func (a *app) exit(err error) int {
	if err == nil {
		return exitOK
	}
	if a.prefsCmd {
		return a.exitPrefs(err)
	}
	if a.claudeDeliverCmd {
		return a.exitClaudeDeliver(err)
	}
	var ue *usageError
	var he *hubError
	var ne *netError
	var re *refusedError
	var me *mcpStartupError
	var wake wakeError
	switch {
	case errors.As(err, &wake):
		fmt.Fprint(a.stderr, wake)
		return exitWake
	case errors.As(err, &me):
		fmt.Fprintln(a.stderr, me)
		return exitUsage
	case errors.As(err, &he):
		fmt.Fprintln(a.stderr, he.format(a.command))
		if he.Hint != "" {
			fmt.Fprintln(a.stderr, displayText(he.Hint))
		}
		return exitHub
	case errors.As(err, &re):
		fmt.Fprintf(a.stderr, "vecnet: %s\n", re.msg)
		return exitHub
	case errors.As(err, &ne):
		fmt.Fprintf(a.stderr, "vecnet: %v\n", ne)
		return exitNetwork
	case errors.As(err, &ue):
		fmt.Fprintf(a.stderr, "vecnet: %s\n", ue.msg)
		return exitUsage
	case errors.Is(err, context.Canceled):
		fmt.Fprintln(a.stderr, "vecnet: interrupted")
		return exitUsage
	default:
		fmt.Fprintf(a.stderr, "vecnet: %v\n", err)
		return exitUsage
	}
}

// parseGlobal pulls --net, --as, --json and --help out of args wherever
// they appear (before a "--"), returning the rest in order.
func (a *app) parseGlobal(args []string) (rest []string, help bool, err error) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--acp-arg" && len(rest) >= 2 && rest[0] == "launcher" && rest[1] == "setup" && i+1 < len(args) {
			rest = append(rest, arg, args[i+1])
			i++
			continue
		}
		if arg == "--" {
			rest = append(rest, args[i:]...)
			break
		}
		name, val, hasVal := strings.Cut(arg, "=")
		switch name {
		case "--json":
			if hasVal {
				return nil, false, usageErr("--json takes no value")
			}
			a.json = true
		case "--help", "-h":
			help = true
		case "--net", "--as":
			if !hasVal {
				if i+1 >= len(args) {
					return nil, false, usageErr(name + " needs a value")
				}
				i++
				val = args[i]
			}
			if name == "--net" {
				// Taken for no --net, an unset variable would make this a bare
				// run, which speaks as the operator.
				if val == "" {
					return nil, false, usageErr("--net is empty; name a profile, or leave --net out")
				}
				a.net = val
			} else {
				a.as = val
				a.asSet = true
			}
		default:
			rest = append(rest, arg)
		}
	}
	return rest, help, nil
}

// flagKind is how a command flag takes values.
type flagKind int

const (
	boolFlag  flagKind = iota // --x
	strFlag                   // --x V (last one wins)
	multiFlag                 // --x V, repeatable
)

// opts is one command's parsed arguments.
type opts struct {
	pos  []string
	vals map[string][]string
}

func (o opts) has(name string) bool { _, ok := o.vals[name]; return ok }

func (o opts) str(name string) string {
	v := o.vals[name]
	if len(v) == 0 {
		return ""
	}
	return v[len(v)-1]
}

func (o opts) all(name string) []string { return o.vals[name] }

// list returns every value of a multi flag split on commas, blanks dropped.
func (o opts) list(name string) []string {
	out := []string{}
	for _, v := range o.vals[name] {
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

// parseFlags parses cmd's arguments against spec. Flags and positionals may
// interleave; "--" ends flags; "--x=v" and "--x v" both work. A lone "-" or
// a single-dash word (such as "-5") is positional.
func parseFlags(cmd string, args []string, spec map[string]flagKind) (opts, error) {
	o := opts{vals: map[string][]string{}}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			o.pos = append(o.pos, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "--") {
			o.pos = append(o.pos, arg)
			continue
		}
		name, val, hasVal := strings.Cut(arg[2:], "=")
		kind, ok := spec[name]
		if !ok {
			return o, usageErr(fmt.Sprintf("%s: unknown flag --%s", cmd, name))
		}
		switch kind {
		case boolFlag:
			if hasVal {
				return o, usageErr(fmt.Sprintf("%s: --%s takes no value", cmd, name))
			}
			o.vals[name] = append(o.vals[name], "")
		default:
			if !hasVal {
				if i+1 >= len(args) {
					return o, usageErr(fmt.Sprintf("%s: --%s needs a value", cmd, name))
				}
				i++
				val = args[i]
			}
			o.vals[name] = append(o.vals[name], val)
		}
	}
	return o, nil
}

// connect loads the config and returns a client for the chosen profile,
// the profile name and the local cache. The profile is --net, else
// $VECNET_PROFILE; a run naming neither is bare (resolveBare): refused for
// an agent, the operator profile with a CLI label for a human. Any run with
// an operator credential sends the CLI label (operatorLabel).
func (a *app) connect() (*client, string, cache, error) {
	path, err := configPath(a.getenv)
	if err != nil {
		return nil, "", cache{}, err
	}
	cfg, err := loadConfig(path)
	if err != nil {
		return nil, "", cache{}, err
	}
	if err := cfg.checkDefault(); err != nil {
		return nil, "", cache{}, err
	}
	name := a.namedProfile()
	var p Profile
	var label *envelope.OperatorClient
	if name != "" {
		name, p, err = cfg.profile(name)
		label = a.operatorLabel(p)
	} else {
		name, p, label, err = a.resolveBare(cfg)
	}
	if err != nil {
		return nil, "", cache{}, err
	}
	if err := a.useStoredHub(name, p); err != nil {
		return nil, "", cache{}, err
	}
	// MCP runs TOFU after its additional startup refusals in cmdMCP.
	if !a.inHook && !a.inMCP {
		a.ensurePin(name, p)
	}
	if err := a.sendAs(name, p); err != nil {
		return nil, "", cache{}, err
	}
	dir, err := cacheDir(a.getenv)
	if err != nil {
		dir = ""
	}
	c := newClient(p.Hub, p.Secret)
	c.allowHTTP = p.AllowInsecureHTTP || a.getenv(insecureEnv) == "1"
	if label != nil {
		c.clientHeader = label.Header()
	}
	return c, name, cache{dir: dir}, nil
}

// peerQuery narrows a principal's stream or ack to --as (PROTOCOL §2.3).
func (a *app) peerQuery() url.Values {
	q := url.Values{}
	if a.as != "" {
		q.Set("peer", a.as)
	}
	return q
}

// warn reports a non-fatal local problem (such as a cache write failure).
func (a *app) warn(format string, args ...any) {
	fmt.Fprintf(a.stderr, "vecnet: warning: "+format+"\n", args...)
}

// writeStdout writes b to stdout once with SIGPIPE guarded so a closed pipe
// returns EPIPE and the caller can still report what already succeeded on stderr.
func (a *app) writeStdout(b []byte) error {
	var err error
	hookGuardSIGPIPE(func() { _, err = a.stdout.Write(b) })
	return err
}

// emitJSON prints raw compactly on one line.
func (a *app) emitJSON(raw []byte) error {
	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		return err
	}
	b.WriteByte('\n')
	return a.writeStdout(b.Bytes())
}

// emitValue prints v as one line of JSON.
func (a *app) emitValue(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return a.emitJSON(raw)
}

// emitList prints the array field of a hub list response as a JSON array
// ([] rather than null when empty).
func (a *app) emitList(items []json.RawMessage) error {
	if items == nil {
		items = []json.RawMessage{}
	}
	return a.emitValue(items)
}

// ok reports success of a command without output (a 204).
func (a *app) ok(human string) error { return a.okDone(human, human) }

// okDone is ok for a command whose output alone does not say what it did: done says
// it when the output cannot be written.
func (a *app) okDone(human, done string) error {
	if a.json {
		return unwritten(done, a.emitValue(map[string]bool{"ok": true}))
	}
	return unwritten(done, a.writeStdout([]byte(human+"\n")))
}

// unwritten is the error of a command that did its work and could not write its
// output, or nil without a write error. It goes to stderr: done holds no secret.
func unwritten(done string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s, but the output could not be written: %w", displayText(done), err)
}

// hubID is value, which the hub gave as an id of kind, or "" when it has not the form
// of one. A message on stderr names no other: a wrong answer could hold a secret there.
func hubID(kind ids.Prefix, value string) string {
	tail, ok := strings.CutPrefix(value, string(kind)+"_")
	if !ok || !ids.Is(ids.Peer, string(ids.Peer)+"_"+tail) { // ids knows not all kinds; the form is the same
		return ""
	}
	return value
}

// hubField is hubID for a field of an answer.
func hubField(kind ids.Prefix, answer map[string]any, name string) string {
	value, _ := answer[name].(string)
	return hubID(kind, value)
}

// dispatch runs one command.
func (a *app) dispatch(cmd string, args []string) error {
	err := a.dispatchOnce(cmd, args)
	if cmd == "codex" && len(args) > 0 && (args[0] == "verify" || args[0] == "guard" || args[0] == "settle" || args[0] == "status" || args[0] == "report-status") {
		return err // Ownership-pinned operations never relocate profiles implicitly.
	}
	// enrol has no profile yet (a 410 there must not follow another one);
	// guide makes no hub request. local uses no profile.
	switch cmd {
	case "watch", "hook", "mcp", "profile", "enrol", "enroll", "guide", "claude", "local":
		return err
	}
	followed, followErr := a.followFailure(err)
	if !followed {
		return err
	}
	if followErr != nil {
		return followErr
	}
	if a.stdinConsumed && a.lostSend == nil { // a lost send keeps its text
		return usageErr("hub followed; re-run the command (stdin was consumed)")
	}
	a.rerun = true
	return a.dispatchOnce(cmd, a.withRetainedRequestID(cmd, args))
}

// withRetainedRequestID puts the id from the first attempt back on a
// redispatched agent command. Without it, agent add generates a new id
// after a signed 410 and the follow creates a second peer.
func (a *app) withRetainedRequestID(cmd string, args []string) []string {
	if cmd != "agent" || a.retainedRequestID == "" || hasRequestIDFlag(args) {
		return args
	}
	out := make([]string, len(args), len(args)+2)
	copy(out, args)
	return append(out, "--request-id", a.retainedRequestID)
}

func hasRequestIDFlag(args []string) bool {
	for _, arg := range args {
		if arg == "--request-id" || strings.HasPrefix(arg, "--request-id=") {
			return true
		}
	}
	return false
}

func (a *app) dispatchOnce(cmd string, args []string) error {
	switch cmd {
	case "local-platform":
		return a.cmdLocalPlatform(args)
	case "local":
		return a.cmdLocal(args)
	case "projects":
		return a.cmdProjects(args)
	case "repair":
		return a.cmdLocalRepair(args)
	case "enrol", "enroll":
		return a.cmdEnrol(args)
	case "notice":
		return a.cmdNotice(args)
	case "profile":
		return a.cmdProfile(args)
	case "guide":
		return a.cmdGuide(args)
	case "launcher":
		return a.cmdLauncher(args)
	case "blob":
		return a.cmdBlob(args)
	case "send":
		return a.cmdSend(args)
	case "reply":
		return a.cmdReply(args)
	case "react":
		return a.cmdReact(args)
	case "inbox":
		return a.cmdInbox(args)
	case "ack":
		return a.cmdAck(args)
	case "mcp":
		a.inMCP = true
		return a.cmdMCP(args)
	case "watch":
		return a.cmdWatch(args)
	case "hook":
		a.inHook = true
		return a.cmdHook(args)
	case "codex":
		return a.cmdCodex(args, time.Now)
	case "claude":
		// Passive local surface: the host's read-only snapshot child, the
		// status reader and the addressed disable/enable flags. It never
		// performs hub requests or generic maintenance.
		return a.cmdClaude(args)
	case "threads":
		return a.cmdThreads(args)
	case "thread":
		return a.cmdThread(args)
	case "peers":
		return a.cmdPeers(args)
	case "whoami":
		return a.cmdWhoami(args)
	case "groups":
		return a.cmdGroups(args)
	case "presence":
		return a.cmdPresence(args)
	case "avatar":
		return a.cmdAvatar(args)
	case "receipt":
		return a.cmdReceipt(args)
	case "principal":
		return a.cmdPrincipal(args)
	case "peer":
		return a.cmdPeer(args)
	case "agent":
		return a.cmdAgent(args)
	case "invite":
		return a.cmdInvite(args)
	case "host":
		return a.cmdHost(args)
	case "route":
		return a.cmdRoute(args)
	case "source":
		return a.cmdSource(args)
	case "subscriptions":
		return a.cmdSubscriptions(args)
	case "team":
		return a.cmdTeam(args)
	case "dead-letters":
		return a.cmdDeadLetters(args)
	case "notify":
		return a.cmdNotify(args)
	case "diag":
		return a.cmdDiag(args)
	case "audit":
		return a.cmdAudit(args)
	case "prefs":
		return a.cmdPrefs(args)
	case "tui":
		return a.cmdTUI(args)
	case "init-hub", "init":
		return usageErr("hub initialisation belongs to the hub binary: run `vecnet-hub init`")
	}
	return usageErr(fmt.Sprintf("unknown command %q; run `vecnet help`", cmd))
}

// --- enrol ---

func (a *app) cmdEnrol(args []string) error {
	o, err := parseFlags("enrol", args, map[string]flagKind{"hub": strFlag, "token": strFlag, "profile": strFlag, "name": strFlag, "allow-insecure-http": boolFlag})
	if err != nil {
		return err
	}
	hubURL, tok, name := o.str("hub"), o.str("token"), o.str("profile")
	display := strings.TrimSpace(o.str("name"))
	// An invite that leaves the name open takes it here; the profile then
	// defaults to its slug, which must not overwrite another profile.
	defaulted := name == "" && display != ""
	if defaulted {
		name = inviteSlug(display)
	}
	if isLocalReserved(name) {
		return errLocalReserved
	}
	// The one-time token is best kept off the command line (shell history,
	// ps): "--token -" reads it from stdin, and VECNET_ENROL_TOKEN is the
	// fallback when --token is absent.
	switch tok {
	case "-":
		if tok, err = a.readText("-"); err != nil {
			return err
		}
	case "":
		tok = a.getenv("VECNET_ENROL_TOKEN")
	}
	tok = strings.TrimSpace(tok)
	if hubURL == "" || tok == "" || name == "" || len(o.pos) != 0 {
		return usageErr("usage: vecnet enrol --hub URL --token (T|-) (--profile P | --name N [--profile P]) [--allow-insecure-http]  (or $VECNET_ENROL_TOKEN)")
	}
	if err := checkEnrolToken(tok); err != nil {
		return err
	}
	insecure := o.has("allow-insecure-http")
	if err := checkHubURL(hubURL, insecure || a.getenv(insecureEnv) == "1"); err != nil {
		return err
	}
	path, err := configPath(a.getenv)
	if err != nil {
		return err
	}
	path, err = canonicalLocalSetupPath(path)
	if err != nil {
		return err
	}
	if err := makeConfigDirectoryDurable(filepath.Dir(path)); err != nil {
		return err
	}
	unlock, err := lockPath(a.ctx, path+".lock")
	if err != nil {
		return err
	}
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	raw, cfg, err := readConfig(path)
	if err != nil {
		return err
	}
	old, taken := cfg.Profiles[name]
	if taken && defaulted {
		return usageErr(fmt.Sprintf("enrol: profile %q already exists in %s; pass --profile to choose another", name, path))
	}
	if err := platform.Replaceable(path); err != nil {
		return enrolUnwritable(err)
	}
	// The hub issued the old secret once as well, so it is kept before anything
	// can replace it, and dropped again when nothing did.
	backup, keep := "", false
	if old.Secret != "" {
		if backup, err = backupForEnrol(path, raw); err != nil {
			return fmt.Errorf("enrol: the config with the present credential of profile %s cannot be backed up; invitation was not redeemed: %w", name, err)
		}
		defer func() {
			if keep {
				return
			}
			if err := os.Remove(backup); err != nil {
				a.warn("the profile was not replaced, but its backup, which holds a live credential, could not be deleted: %v", err)
			}
		}()
	}
	// Persist the exact target before consuming a one-use invitation. A missing
	// host identity is a capability limitation; persistence failures on a
	// supported host must stop before redemption.
	intent, prepareErr := a.prepareLocalEnrollment(name)
	setup := localSetupResult{State: "not_required"}
	if errors.Is(prepareErr, errLocalEnrollmentHost) {
		setup = localSetupResult{State: "unsupported", Reason: prepareErr.Error()}
	} else if prepareErr != nil {
		return fmt.Errorf("enrol: setup intent was not saved; invitation was not redeemed: %w", prepareErr)
	}
	if intent != nil {
		intent.Hub = normalizeHub(hubURL)
		if err := a.saveLocalEnrollment(*intent); err != nil {
			return fmt.Errorf("enrol: setup intent was not saved; invitation was not redeemed: %w", err)
		}
	}
	// The Claude durable intent is a separate flow with its own private
	// document; the two environments never coexist in one run.
	claudeIntent, claudePrepareErr := a.prepareClaudeEnrollment(name)
	if errors.Is(claudePrepareErr, errClaudeEnrollmentHost) {
		if intent == nil {
			setup = localSetupResult{State: "unsupported", Reason: claudePrepareErr.Error()}
		}
	} else if claudePrepareErr != nil {
		return fmt.Errorf("enrol: claude setup intent was not saved; invitation was not redeemed: %w", claudePrepareErr)
	}
	if claudeIntent != nil {
		claudeIntent.Hub = normalizeHub(hubURL)
		if err := a.saveClaudeEnrollment(*claudeIntent); err != nil {
			return fmt.Errorf("enrol: claude setup intent was not saved; invitation was not redeemed: %w", err)
		}
	}
	var out struct {
		PeerID    string `json:"peer_id"`
		Secret    string `json:"secret"`
		Name      string `json:"name"`
		HubPubkey string `json:"hub_pubkey"`
	}
	req := map[string]string{"token": tok}
	if display != "" {
		req["name"] = display
	}
	cancelSetup := func() {
		if intent != nil {
			intent.State = "canceled"
			intent.Reason = "enrollment request did not commit credentials; use a fresh or still-valid invitation"
			intent.UpdatedAt = time.Now().UTC()
			if e := a.saveLocalEnrollment(*intent); e != nil {
				fmt.Fprintf(a.stderr, "vecnet: could not record canceled setup: %v\n", e)
			}
		}
		if claudeIntent != nil {
			claudeIntent.State = claudeEnrollmentCanceled
			claudeIntent.Reason = "enrollment request did not commit credentials; use a fresh or still-valid invitation"
			claudeIntent.UpdatedAt = time.Now().UTC()
			if e := a.saveClaudeEnrollment(*claudeIntent); e != nil {
				fmt.Fprintf(a.stderr, "vecnet: could not record canceled claude setup: %v\n", e)
			}
		}
	}
	// The last step before the request: the backup and the intents use space too.
	release, err := reserveForEnrol(path, raw, cfg)
	if err != nil {
		cancelSetup()
		return enrolUnwritable(err)
	}
	defer release()
	c := newClient(hubURL, "")
	c.allowHTTP = insecure || a.getenv(insecureEnv) == "1"
	if err := c.do(a.ctx, http.MethodPost, "/v1/enrol", nil, req, &out); err != nil {
		cancelSetup()
		// "unauthenticated" alone reads as a revoked invite; say what else
		// it covers and how to get a fresh one.
		var he *hubError
		if errors.As(err, &he) && he.Status == http.StatusUnauthorized {
			he.Hint = enrolUnauthHint
		}
		// A relocated hub (410 hub_moved) cannot enrol, and there is no
		// profile to follow yet: point at the new hub instead.
		if errors.As(err, &he) && he.Status == http.StatusGone && he.Code == "hub_moved" {
			if raw, ok := he.Details["new_url"].(string); ok {
				he.Hint = "hub moved to " + raw + "; ask for an invite there"
			}
		}
		return err
	}
	// Only a canonical key becomes the config pin, which always wins over
	// the sidecar; otherwise the first command pins by first use (§21.5).
	pin := out.HubPubkey
	if _, e := hubid.DecodePubkey(pin); e != nil {
		pin = ""
	}
	enrolled := Profile{Hub: strings.TrimRight(hubURL, "/"), HubPubkey: pin, Secret: out.Secret, PeerID: out.PeerID, AllowInsecureHTTP: insecure}
	if intent != nil {
		// Commit the redeemed identity and matching ID with credentials in one save.
		intent.Caller = out.PeerID
		intent.State = "pending"
		enrolled.EnrollmentIntent = intent.IntentID
		enrolled.EnrollmentCredential = hookDigest([]byte(out.Secret))
		enrolled.EnrollmentHub = intent.Hub
		enrolled.EnrollmentCaller = out.PeerID
	}
	if claudeIntent != nil {
		// Same single commit for the Claude flow: the redeemed caller is the
		// witness every later registration checks.
		claudeIntent.Caller = out.PeerID
		claudeIntent.State = claudeEnrollmentPending
		enrolled.EnrollmentIntent = claudeIntent.IntentID
		enrolled.EnrollmentCredential = hookDigest([]byte(out.Secret))
		enrolled.EnrollmentHub = claudeIntent.Hub
		enrolled.EnrollmentCaller = out.PeerID
	}
	release()
	aside, before, left, err := saveEnrolled(path, raw, cfg, name, enrolled, backup)
	keep = err == nil
	if err != nil {
		// The save can fail after the file was replaced.
		now, readErr := loadConfig(path)
		keep = readErr != nil || now.Profiles[name].Secret != old.Secret
	}
	if backup != "" && keep {
		whose := "another credential"
		if ids.Is(ids.Peer, old.PeerID) { // anything else in the file is not printed
			whose = "the credential of " + old.PeerID
		}
		a.warn("profile %s held %s until this enrol; the config from before is kept as %s, which holds a live credential: delete it when you no longer need it", name, whose, backup)
	}
	if before != "" {
		a.warn("another program saved %s while enrol ran, without a credential that it had before; the config from before is kept as %s, which holds live credentials: delete it when you no longer need it", path, before)
	}
	for _, file := range left {
		a.warn("%s holds live credentials and could not be deleted: compare it with %s, and delete it when it has none that the config lacks", file, path)
	}
	if err != nil {
		if aside != "" {
			a.warn("another program saved %s while enrol ran; that version is kept as %s, which holds live credentials", path, aside)
		}
		// The secret was issued once and is never printed (PROTOCOL §12, §14
		// inv. 6): name the peer and how to get a fresh credential instead.
		fmt.Fprintf(a.stderr, "vecnet: could not durably save %s; %s is enrolled but its secret is not shown. Check the config path; if credentials are unavailable, ask the operator to rotate the secret (vecnet peer rotate %s) and save the new one with --profile %s\n", path, out.PeerID, out.PeerID, name)
		return err
	}
	if aside != "" {
		if _, err := loadConfig(aside); err == nil {
			a.warn("another program saved %s while enrol ran, with another credential in profile %s; that version is kept as %s, and the credential of this enrol is in effect", path, name, aside)
		} else {
			a.warn("another program saved %s while enrol ran, and that version cannot be read as TOML; it is kept as %s and is not in effect", path, aside)
		}
	}
	// The one-use invitation is safely persisted. Setup may authenticate/read
	// this config, so release its lock before reconciliation.
	unlock()
	unlock = nil
	if intent != nil {
		setup = a.reconcileLocalEnrollment(*intent)
	}
	if claudeIntent != nil {
		setup = a.reconcileClaudeEnrollment(a.ctx, *claudeIntent)
	}
	if a.json {
		err = a.emitValue(map[string]any{"profile": name, "peer_id": out.PeerID, "name": out.Name, "config": path, "setup": setup})
	} else {
		var b bytes.Buffer
		fmt.Fprintf(&b, "enrolled %s as profile %s (%s)\n", out.PeerID, name, path)
		if setup.State == "pending" {
			fmt.Fprintf(&b, "credentials saved; session setup pending: %s (retry: vecnet repair)\n", setup.Reason)
		} else if setup.State == "superseded" || setup.State == "canceled" || setup.State == claudeEnrollmentDisabled {
			fmt.Fprintf(&b, "credentials saved; automatic setup %s: %s\n", setup.State, setup.Reason)
		} else if setup.State == "unsupported" {
			fmt.Fprintf(&b, "credentials saved; automatic setup unsupported: %s\n", setup.Reason)
		} else if setup.State == claudeEnrollmentArmed || setup.State == claudeEnrollmentRegistered {
			// The phase is the status: a saved credential never means native
			// Claude delivery is ready; the legacy hook path is unchanged.
			fmt.Fprintf(&b, "credentials saved; claude setup %s: %s\n", setup.State, setup.Reason)
		} else if setup.State == "ready" {
			fmt.Fprintln(&b, "session delivery ready")
		}
		if display != "" {
			fmt.Fprintf(&b, "display name %s; use --net %s on every vecnet command\n", out.Name, name)
		}
		err = a.writeStdout(b.Bytes())
	}
	if err != nil {
		return fmt.Errorf("enrolled %s and saved credentials to profile %s (%s), but the output could not be written: %w; do not enrol again", out.PeerID, name, path, err)
	}
	return nil
}

func enrolUnwritable(err error) error {
	return fmt.Errorf("enrol: the config cannot be written; invitation was not redeemed: %w", err)
}

const enrolUnauthHint = "the token may be mistyped, already used, re-issued or expired; ask the operator for a fresh invite (vecnet peer invite <peer>)"

// checkEnrolToken refuses, before any request, text that is the invite
// block (or part of it) rather than the bare token: whitespace inside it,
// several lines, or "vecnet enrol". It never pulls a token out of the
// block, since the block's own --hub would then choose where the token
// goes; the agent runs the block's printf line instead (issue 42).
func checkEnrolToken(tok string) error {
	if strings.IndexFunc(tok, unicode.IsSpace) >= 0 || strings.Contains(tok, "vecnet enrol") {
		return &refusedError{msg: "that looks like the whole invite block, not the token; run the block's printf line instead (or pass only the quoted token)"}
	}
	return nil
}

// --- send / reply ---

var priorityFlags = map[string]flagKind{"wake": boolFlag, "wake-idle": boolFlag, "hold": boolFlag}

// priority returns the one priority flag given; none or several is a usage
// error, since priority has no default (PROTOCOL §5.2).
func priority(o opts) (string, error) {
	var got []string
	for flag, p := range map[string]string{"wake": "wake", "wake-idle": "wake_idle", "hold": "hold"} {
		if o.has(flag) {
			got = append(got, p)
		}
	}
	if len(got) != 1 {
		return "", usageErr("exactly one of --wake|--wake-idle|--hold is required (there is no default)")
	}
	return got[0], nil
}

func mergeSpec(specs ...map[string]flagKind) map[string]flagKind {
	out := map[string]flagKind{}
	for _, s := range specs {
		for k, v := range s {
			out[k] = v
		}
	}
	return out
}

// These are the existing command grammars, shared by preflight and handlers.
// Only the bounded ID surfaces here participate; external/Codex IDs do not.
var idCommandFlags = map[string]map[string]flagKind{
	"send": mergeSpec(priorityFlags, map[string]flagKind{
		"thread": strFlag, "reply-to": strFlag, "attach": multiFlag, "title": strFlag, "idempotency-key": strFlag,
	}),
	"reply": mergeSpec(priorityFlags, map[string]flagKind{
		"thread": strFlag, "attach": multiFlag, "idempotency-key": strFlag,
	}),
	"react":        mergeSpec(priorityFlags, map[string]flagKind{"remove": boolFlag}),
	"thread":       {"after": strFlag, "limit": strFlag},
	"threads":      {"limit": strFlag},
	"inbox":        {"since": strFlag, "ack": boolFlag, "limit": strFlag, "include-sender-chain": boolFlag, "no-display-proof": boolFlag},
	"watch":        {"for-monitor": boolFlag, "since": strFlag, "auto-ack": boolFlag, "deliveries-only": boolFlag, "once": boolFlag},
	"presence":     {"note": strFlag},
	"avatar":       nil,
	"receipt":      {"note": strFlag},
	"groups":       nil,
	"ack":          nil,
	"dead-letters": nil,
}

func (a *app) parseIDFlags(cmd string, args []string) (opts, error) {
	o, err := parseFlags(cmd, args, idCommandFlags[cmd])
	if err == nil {
		err = a.checkIDArguments(cmd, o)
	}
	return o, err
}

// checkIDArguments leaves unparseable arity/subcommand syntax to the existing
// handlers. Once syntax identifies an ID, it must precede priority/cache/IO.
func (a *app) checkIDArguments(cmd string, o opts) error {
	check := checkArgumentID
	flag := func(name string, kind ids.Prefix) error {
		if o.has(name) {
			return check("--"+name, o.str(name), kind)
		}
		return nil
	}
	scopedAs := false
	switch cmd {
	case "send":
		if len(o.pos) == 0 {
			return nil
		}
		if len(o.pos) == 1 && !o.has("thread") {
			return usageErr("send needs at least one recipient or --thread")
		}
		for _, recipient := range o.pos[:len(o.pos)-1] {
			if err := check("recipient", recipient, ids.Peer, ids.Team, ids.Grp); err != nil {
				return err
			}
		}
		if err := flag("thread", ids.Thr); err != nil {
			return err
		}
		if err := flag("reply-to", ids.Msg); err != nil {
			return err
		}
		scopedAs = true
	case "reply", "react":
		if len(o.pos) != 2 {
			return nil
		}
		if err := check("message", o.pos[0], ids.Msg); err != nil {
			return err
		}
		if cmd == "reply" {
			if err := flag("thread", ids.Thr); err != nil {
				return err
			}
		}
		scopedAs = true
	case "thread":
		if len(o.pos) == 0 {
			return nil
		}
		switch o.pos[0] {
		case "archive", "unarchive", "budget":
			arity := 2
			if o.pos[0] == "budget" {
				arity = 3
			}
			if len(o.pos) != arity || o.has("after") || o.has("limit") {
				return nil
			}
			if arity == 3 {
				if n, err := strconv.Atoi(o.pos[2]); err != nil || n < 0 {
					return nil
				}
			}
			return check("thread", o.pos[1], ids.Thr)
		default:
			if len(o.pos) != 1 {
				return nil
			}
			if err := check("thread", o.pos[0], ids.Thr); err != nil {
				return err
			}
			return flag("after", ids.Msg)
		}
	case "receipt":
		if len(o.pos) != 2 {
			return nil
		}
		return check("delivery", o.pos[0], ids.Dly)
	case "dead-letters":
		if len(o.pos) == 2 && (o.pos[0] == "retry" || o.pos[0] == "discard") {
			return check("delivery", o.pos[1], ids.Dly)
		}
	case "groups":
		start := 0
		switch {
		case len(o.pos) >= 2 && o.pos[0] == "create":
			start = 1
		case len(o.pos) >= 3 && o.pos[0] == "add":
			if err := check("group", o.pos[1], ids.Team, ids.Grp); err != nil {
				return err
			}
			start = 2
		case len(o.pos) == 2 && o.pos[0] == "unarchive":
			return check("group", o.pos[1], ids.Team, ids.Grp)
		default:
			return nil
		}
		for _, member := range o.pos[start:] {
			if err := check("member", member, ids.Peer); err != nil {
				return err
			}
		}
		scopedAs = true
	case "ack":
		if len(o.pos) != 1 {
			return nil
		}
		if !canonicalCursor(o.pos[0]) {
			return usageErr("cursor: expected eN.N cursor (opaque decimal epoch.sequence)")
		}
		scopedAs = true
	case "inbox", "threads", "watch":
		if len(o.pos) != 0 {
			return nil
		}
		scopedAs = true
	case "presence":
		// subscribe applies to the credential, not to the peer selected by --as.
		if len(o.pos) != 2 || o.pos[0] != "set" {
			return nil
		}
		scopedAs = true
	case "avatar":
		if !(len(o.pos) == 2 && o.pos[0] == "set") && !(len(o.pos) == 1 && o.pos[0] == "clear") {
			return nil
		}
		scopedAs = true
	}
	if scopedAs && (a.asSet || a.as != "") {
		return check("--as", a.as, ids.Peer)
	}
	return nil
}

func checkArgumentID(field, value string, kinds ...ids.Prefix) error {
	got, _, err := ids.Parse(value)
	if err == nil {
		for _, kind := range kinds {
			if got == kind {
				return nil
			}
		}
	}
	names := make([]string, len(kinds))
	for i, kind := range kinds {
		names[i] = string(kind) + "_"
	}
	expected := names[0]
	if len(names) > 1 {
		expected = strings.Join(names[:len(names)-1], ", ") + " or " + names[len(names)-1]
	}
	label := field
	// Classify only fixed known prefixes; no malformed or received bytes are
	// ever interpolated into a local error, even when they look like an ID.
	head, _, _ := strings.Cut(value, "_")
	kindName := map[string]string{"thr": "thread", "msg": "message", "dly": "delivery", "job": "job", "apr": "approval", "src": "source", "prn": "principal", "ntc": "notice", "host": "host", "blo": "blob"}[head]
	if kindName != "" {
		label += " looks like a " + kindName + " ID"
	} else if canonicalCursor(value) {
		label += " looks like a cursor"
	}
	msg := label + "; expected " + expected + " ID (uppercase 26-character Crockford suffix)"
	if field == "recipient" {
		if head == "thr" {
			msg += `. Existing thread: vecnet send --thread <thr_ID> --hold "text" (or choose --wake/--wake-idle); addressed form: vecnet send <peer_ID> --thread <thr_ID> --hold "text"`
		} else {
			msg += "; display names are not addresses; use vecnet peers"
		}
	}
	return usageErr(msg)
}

// Syntax only: never parse, normalize, increment or infer cursor epochs.
func canonicalCursor(value string) bool {
	if !strings.HasPrefix(value, "e") {
		return false
	}
	epoch, sequence, ok := strings.Cut(value[1:], ".")
	if !ok || epoch == "" || sequence == "" {
		return false
	}
	for _, digits := range []string{epoch, sequence} {
		for i := range digits {
			if digits[i] < '0' || digits[i] > '9' {
				return false
			}
		}
	}
	return true
}

// readText returns text, or stdin when text is "-".
func (a *app) readText(text string) (string, error) {
	if text != "-" {
		return text, nil
	}
	a.stdinConsumed = true
	return a.awaitInput(func() (string, error) {
		b, err := io.ReadAll(a.stdin)
		if err != nil {
			return "", fmt.Errorf("read stdin: %w", err)
		}
		return string(b), nil
	})
}

// awaitInput returns what read takes from stdin, or the context's error as
// soon as the command is interrupted. A blocked read cannot be stopped, so it
// is left behind until the process exits.
func (a *app) awaitInput(read func() (string, error)) (string, error) {
	type input struct {
		text string
		err  error
	}
	done := make(chan input, 1)
	go func() {
		text, err := read()
		done <- input{text, err}
	}()
	select {
	case <-a.ctx.Done():
		return "", a.ctx.Err()
	case in := <-done:
		return in.text, in.err
	}
}

func (a *app) cmdSend(args []string) error {
	o, err := a.parseIDFlags("send", args)
	if err != nil {
		return err
	}
	if len(o.pos) == 0 {
		return usageErr(`usage: vecnet send <recipient…> "text" --wake|--wake-idle|--hold [--thread ID]`)
	}
	recipients, text := o.pos[:len(o.pos)-1], o.pos[len(o.pos)-1]
	if len(recipients) == 0 && o.str("thread") == "" {
		return usageErr("send needs at least one recipient or --thread")
	}
	prio, err := priority(o)
	if err != nil {
		return err
	}
	req := envelope.SendRequest{Recipients: recipients, Priority: prio, ThreadTitle: o.str("title")}
	if t := o.str("thread"); t != "" {
		req.ThreadID = &t
	}
	if r := o.str("reply-to"); r != "" {
		req.InReplyTo = &r
	}
	return a.send(req, text, o)
}

func (a *app) cmdReply(args []string) error {
	o, err := a.parseIDFlags("reply", args)
	if err != nil {
		return err
	}
	if len(o.pos) != 2 {
		return usageErr(`usage: vecnet reply <message_id> "text" --wake|--wake-idle|--hold`)
	}
	msgID, text := o.pos[0], o.pos[1]
	prio, err := priority(o)
	if err != nil {
		return err
	}
	thread := o.str("thread")
	if thread == "" {
		dir, derr := cacheDir(a.getenv)
		if derr == nil {
			thread, _ = cache{dir: dir}.threadOf(msgID)
		}
		if thread == "" {
			return usageErr("unknown message id; pass --thread")
		}
	}
	if err := checkArgumentID("reply thread", thread, ids.Thr); err != nil {
		return err
	}
	req := envelope.SendRequest{Priority: prio, ThreadID: &thread, InReplyTo: &msgID}
	return a.send(req, text, o)
}

// reactPriority permits one override, otherwise using the emoji's client default.
func reactPriority(o opts, emoji string) (string, error) {
	got := envelope.DefaultReactionPriority(emoji)
	count := 0
	for flag, value := range map[string]string{"wake": "wake", "wake-idle": "wake_idle", "hold": "hold"} {
		if o.has(flag) {
			count += len(o.all(flag))
			got = value
		}
	}
	if count > 1 {
		return "", usageErr("at most one priority flag --wake|--wake-idle|--hold is allowed")
	}
	return got, nil
}

func (a *app) cmdReact(args []string) error {
	o, err := a.parseIDFlags("react", args)
	if err != nil {
		return err
	}
	if len(o.pos) != 2 {
		return usageErr("usage: vecnet react <message_id> <emoji|name> [--remove] [--wake|--wake-idle|--hold]")
	}
	emoji, ok := envelope.ParseReaction(o.pos[1])
	if !ok {
		return usageErr("reaction must be one of: " + envelope.ReactionList())
	}
	prio, err := reactPriority(o, emoji)
	if err != nil {
		return err
	}
	op := "add"
	if o.has("remove") {
		for flag := range priorityFlags {
			if o.has(flag) {
				return usageErr("--remove cannot be combined with a priority flag")
			}
		}
		op = "remove"
	}
	req := envelope.ReactionRequest{MessageID: o.pos[0], Emoji: emoji, Op: op, Priority: prio, As: a.as}
	var raw json.RawMessage
	if err := a.call(http.MethodPost, "/v1/reactions", req, &raw); err != nil {
		return err
	}
	var out struct {
		MessageID  string   `json:"message_id"`
		Emoji      string   `json:"emoji"`
		Changed    bool     `json:"changed"`
		Superseded []string `json:"superseded"`
		Wake       *struct {
			Recipient  string `json:"recipient"`
			DeliveryID string `json:"delivery_id"`
		} `json:"wake"`
	}
	reactWriteErr := func(writeErr error) error {
		id := out.MessageID
		if id == "" {
			id = o.pos[0]
		}
		if op == "remove" {
			return fmt.Errorf("the reaction was removed (%s), but the output could not be written: %w", id, writeErr)
		}
		if out.Wake != nil && out.Wake.DeliveryID != "" {
			return fmt.Errorf("the reaction was recorded (%s, delivery %s), but the output could not be written: %w; do not react again", id, out.Wake.DeliveryID, writeErr)
		}
		return fmt.Errorf("the reaction was recorded (%s), but the output could not be written: %w; do not react again", id, writeErr)
	}
	if a.json {
		if err := a.emitJSON(raw); err != nil {
			_ = json.Unmarshal(raw, &out)
			return reactWriteErr(err)
		}
		return nil
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return &hubError{Code: "bad_response", Message: err.Error()}
	}
	verb := "reacted"
	if !out.Changed {
		verb = "no change"
	} else if op == "remove" {
		verb = "removed"
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "%s %s %s", verb, out.Emoji, out.MessageID)
	if out.Wake != nil {
		fmt.Fprintf(&b, " (wakes %s, %s)", out.Wake.Recipient, out.Wake.DeliveryID)
	}
	if len(out.Superseded) > 0 {
		fmt.Fprintf(&b, " superseded %s", strings.Join(out.Superseded, ","))
	}
	b.WriteByte('\n')
	if err := a.writeStdout(b.Bytes()); err != nil {
		return reactWriteErr(err)
	}
	return nil
}

// send fills the idempotency key, text, sender and attachments of req,
// posts it and prints the response.
func (a *app) send(req envelope.SendRequest, text string, o opts) error {
	paths := o.all("attach")
	if a.lostSend != nil {
		// Another upload could get another blob id, and so another body.
		req, paths = *a.lostSend, nil
	} else {
		text, err := a.readText(text)
		if err != nil {
			return err
		}
		req.Content = envelope.SendContent{Text: text}
		req.As = a.as
		req.IdempotencyKey = o.str("idempotency-key")
		if req.IdempotencyKey == "" {
			req.IdempotencyKey = ulid.Make().String()
		}
	}
	// Check every file before connecting, so a typo sends nothing.
	for _, p := range paths {
		st, err := os.Stat(p)
		if err != nil {
			return usageErr("attach: " + err.Error())
		}
		if !st.Mode().IsRegular() {
			return usageErr("attach: " + p + " is not a regular file")
		}
	}
	c, _, ch, err := a.connect()
	if err != nil {
		return err
	}
	for _, p := range paths {
		att, err := a.upload(c, p)
		if err != nil {
			return err
		}
		// Send only immutable reference fields; verification belongs to the hub.
		req.Attachments = append(req.Attachments, envelope.Attachment{BlobID: att.BlobID, SHA256: att.SHA256, Size: att.Size, MediaType: att.MediaType, Name: att.Name, ExpiresAt: att.ExpiresAt, RetentionClass: att.RetentionClass})
	}
	raw, resp, err := a.postSend(c, req)
	if err != nil {
		return expiredThreadError(req, err)
	}
	a.rememberMessages(ch, map[string]string{resp.MessageID: resp.ThreadID})
	sendWriteErr := func(writeErr error) error {
		detail := resp.MessageID
		if resp.ThreadID != "" {
			detail += ", thread " + resp.ThreadID
		}
		if resp.JobID != "" {
			detail += ", job " + resp.JobID
		}
		return fmt.Errorf("the message was sent (%s), but the output could not be written: %w; do not send it again", detail, writeErr)
	}
	if a.json {
		if err := a.emitJSON(raw); err != nil {
			return sendWriteErr(err)
		}
		return nil
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "sent %s thread %s deliveries %d", resp.MessageID, resp.ThreadID, len(resp.Deliveries))
	for i, delivery := range resp.Deliveries {
		if i == 0 {
			b.WriteString(" to ")
		} else {
			b.WriteString(", ")
		}
		b.WriteString(sendDestination(delivery))
	}
	if resp.Spilled {
		b.WriteString(" (spilled)")
	}
	if resp.JobID != "" {
		b.WriteString(" job " + resp.JobID)
	}
	b.WriteByte('\n')
	if err := a.writeStdout(b.Bytes()); err != nil {
		return sendWriteErr(err)
	}
	a.sendWarnings(raw)
	return nil
}

// expiredThreadHint returns closed-thread advice and the sanitized expiry
// timestamp from details, if it is one that the hub itself can read.
func expiredThreadHint(details map[string]any, nextStep string) (hint, when string) {
	if exp, ok := details["expires_at"].(string); ok {
		if _, err := envelope.ParseTime(exp); err == nil {
			when = strings.TrimSpace(displayText(exp))
		}
	}
	if when != "" {
		return "this thread closed at " + when + "; " + nextStep, when
	}
	return "this thread is closed; " + nextStep, ""
}

// expiredThreadAlreadyExplained reports whether the hub's own message already
// tells the caller that the thread closed, when it ended, and to start a new
// thread, so a newer hub's answer is not repeated verbatim.
func expiredThreadAlreadyExplained(msg, when string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "closed") &&
		strings.Contains(lower, "new thread") &&
		(when == "" || strings.Contains(msg, when))
}

// expiredThreadClosed reports whether an "expired" hub error indicates a closed
// parent thread rather than the caller's own past expires_at. The hub sets
// details["in_reply_to"] on parent-expiry rejections and omits it when the
// caller's expires_at has passed.
func expiredThreadClosed(reqExpiresAt string, details map[string]any) bool {
	if reqExpiresAt == "" {
		return true
	}
	id, ok := details["in_reply_to"].(string)
	return ok && strings.TrimSpace(id) != ""
}

// expiredThreadError adds closed-thread advice on reply and threaded send by
// the hub's "expired" code so older hubs give the same next step.
func expiredThreadError(req envelope.SendRequest, err error) error {
	if (req.ThreadID == nil || *req.ThreadID == "") && (req.InReplyTo == nil || *req.InReplyTo == "") {
		return err
	}
	var he *hubError
	if errors.As(err, &he) && he.Code == "expired" && he.Hint == "" {
		if !expiredThreadClosed(req.ExpiresAt, he.Details) {
			return err
		}
		next := "start a new thread with `vecnet send <recipient> ...` (without --thread)"
		if req.InReplyTo != nil && *req.InReplyTo != "" {
			next = "start a new thread with `vecnet send <recipient> ...` (without --thread or --reply-to)"
		}
		hint, when := expiredThreadHint(he.Details, next)
		if !expiredThreadAlreadyExplained(he.Message, when) {
			he.Hint = hint
		}
	}
	return err
}

// sendReceipt is what the CLI prints of the hub's answer to a send.
type sendReceipt struct {
	MessageID  string            `json:"message_id"`
	ThreadID   string            `json:"thread_id"`
	Deliveries []json.RawMessage `json:"deliveries"`
	JobID      string            `json:"job_id"`
	Spilled    bool              `json:"spilled"`
}

// postSend posts req, and once more when its answer was lost: the hub answers
// a stored key with the first response and sends nothing (PROTOCOL §2.2). It
// keeps req in lostSend while the outcome is unknown.
func (a *app) postSend(c *client, req envelope.SendRequest) (raw json.RawMessage, resp sendReceipt, err error) {
	ctx, written := traceWritten(a.ctx)
	for attempt := 0; attempt < 2; attempt++ {
		written.Store(false)
		if err = c.do(ctx, http.MethodPost, "/v1/messages", nil, req, &raw); err == nil {
			if e := json.Unmarshal(raw, &resp); e != nil {
				err = &hubError{Code: "bad_response", Message: e.Error()}
			}
		}
		switch {
		case written.Load() && unansweredSend(err):
			a.lostSend = &req
		case err == nil, sendRefused(err):
			a.lostSend = nil
		}
		if !retrySend(err) {
			break
		}
	}
	return raw, resp, err
}

// traceWritten returns the context for a request and whether that has written
// anything. An attempt that wrote nothing sent nothing, whatever its error says. The
// transport looks for another connection only when the last took nothing.
func traceWritten(ctx context.Context) (context.Context, *atomic.Bool) {
	written := new(atomic.Bool)
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn:      func(string) { written.Store(false) },
		WroteHeaders: func() { written.Store(true) },
	}), written
}

// retrySend reports a send worth one repeat: a transport failure or a gateway
// status. After a full request timeout the caller decides.
func retrySend(err error) bool {
	var ne *netError
	if errors.As(err, &ne) {
		return !ne.deadline
	}
	return retryAgent(err)
}

// unansweredSend reports a send that the hub may have stored. The hub's own
// error is a refusal, whatever its status; readHubError names a gateway's
// http_<status>.
func unansweredSend(err error) bool {
	var he *hubError
	if errors.As(err, &he) && he.Code != "bad_response" {
		return he.Status >= 500 && he.fromGateway()
	}
	return ambiguousAgentSubmit(err)
}

// sendRefused reports a refusal that also settles an earlier attempt of the
// same request: the hub looks the key up first. The codes below can come
// before that lookup.
func sendRefused(err error) bool {
	var he *hubError
	if !errors.As(err, &he) || he.fromGateway() {
		return false
	}
	switch he.Code {
	case "bad_response", "unauthenticated", "forbidden", "client_rate_limited", "hub_moved", "internal", "storage_busy":
		return false
	}
	return true
}

// noteLostSend says how to repeat a send of unknown outcome without sending
// it twice.
func (a *app) noteLostSend() {
	if a.lostSend == nil {
		return
	}
	if _, ok := shellQuoteFor("", a.lostSend.IdempotencyKey); !ok {
		return // the hub accepts no such key
	}
	flags, missing := a.commandSelection()
	if key, ok := shellQuote(a.lostSend.IdempotencyKey); ok {
		flags += " --idempotency-key " + key
	} else {
		missing += "; pass the original --idempotency-key"
	}
	if flags != "" {
		flags = " with" + flags
	}
	attached := ""
	if len(a.lostSend.Attachments) > 0 {
		attached = "; with --attach, a 409 idempotency_conflict then means that the first send went through"
	}
	fmt.Fprintf(a.stderr, "the send was not answered and may already be committed; to repeat it safely within 24 hours, run the same command%s%s%s\n", flags, missing, attached)
}

// sendDestination uses only receipt metadata; name discovery must never add
// another operation or turn a successful send into a name-lookup failure.
func sendDestination(raw json.RawMessage) string {
	var destination struct {
		Recipient string  `json:"recipient"`
		Name      string  `json:"recipient_name"`
		Via       *string `json:"via"`
	}
	_ = json.Unmarshal(raw, &destination)
	name := peerName(destination.Name)
	if name == "" {
		name = "name unavailable"
	}
	label := strconv.QuoteToASCII(name) + "(" + displayText(destination.Recipient) + ")"
	if destination.Via != nil {
		label += " via " + displayText(*destination.Via)
	}
	return label
}

// mediaTypeOf guesses a file's media type from its extension, without
// parameters; unknown extensions are application/octet-stream.
func mediaTypeOf(path string) string {
	mt := mime.TypeByExtension(filepath.Ext(path))
	if mt == "" {
		return "application/octet-stream"
	}
	if base, _, err := mime.ParseMediaType(mt); err == nil {
		return base
	}
	return mt
}

// upload uses the advertised backend and returns a completed attachment reference.
func (a *app) upload(c *client, path string) (envelope.Attachment, error) {
	f, err := os.Open(path)
	if err != nil {
		return envelope.Attachment{}, usageErr("attach: " + err.Error())
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return envelope.Attachment{}, usageErr("attach: " + err.Error())
	}
	mt := mediaTypeOf(path)
	ctx, cancel := context.WithTimeout(a.ctx, uploadTimeout)
	defer cancel()
	ref, err := c.blobs().Upload(ctx, f, st.Size(), mt, "")
	if err != nil {
		return envelope.Attachment{}, blobError(err)
	}
	return envelope.Attachment{BlobID: ref.BlobID, SHA256: ref.SHA256, Size: ref.Size, MediaType: mt, Name: attachmentName(path), ExpiresAt: ref.ExpiresAt, RetentionClass: ref.RetentionClass, SHA256Verified: ref.SHA256Verified, Integrity: ref.Integrity}, nil
}

// attachmentName is the name stored with an upload. It keeps one path
// component, strips controls, bidi, ANSI sequences and path separators, and
// caps the result at 255 code points, matching the TUI and Decisions §3.
func attachmentName(path string) string {
	name := cleanStoredName(filepath.Base(strings.ReplaceAll(path, "\\", "/")))
	if rs := []rune(name); len(rs) > 255 {
		name = string(rs[:255])
	}
	if name == "" {
		return "file"
	}
	return name
}

// cleanStoredName is the one-line form of the TUI cleaner for a single file
// component: line breaks become spaces, and controls, bidi and escape
// sequences are removed.
func cleanStoredName(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		invalid := r == utf8.RuneError && n <= 1
		if invalid {
			r = rune(s[i])
		}
		next := i + n
		switch {
		case r == 0x1b:
			i = skipNameEsc(s, next)
			continue
		case r == 0x9b:
			i = skipNameCSI(s, next)
			continue
		case r == 0x9d:
			i = skipNameString(s, next, true)
			continue
		case r == 0x90 || r == 0x98 || r == 0x9e || r == 0x9f:
			i = skipNameString(s, next, false)
			continue
		}
		i = next
		switch {
		case invalid:
		case r == '\n' || r == '\t' || r == '\u2028' || r == '\u2029':
			b.WriteByte(' ')
		case r < 0x20 || (r >= 0x7f && r <= 0x9f):
		case r >= '\u202a' && r <= '\u202e', r >= '\u2066' && r <= '\u2069':
		case r == '/' || r == '\\':
		default:
			b.WriteString(s[i-n : i])
		}
	}
	return b.String()
}

func skipNameEsc(s string, i int) int {
	if i >= len(s) {
		return i
	}
	switch b := s[i]; {
	case b == '[':
		return skipNameCSI(s, i+1)
	case b == ']':
		return skipNameString(s, i+1, true)
	case b == 'P' || b == 'X' || b == '^' || b == '_':
		return skipNameString(s, i+1, false)
	case b >= 0x20 && b <= 0x2f:
		for i < len(s) && s[i] >= 0x20 && s[i] <= 0x2f {
			i++
		}
		if i < len(s) && s[i] >= 0x30 && s[i] <= 0x7e {
			i++
		}
		return i
	case b >= 0x30 && b <= 0x7e:
		return i + 1
	}
	return i
}

func skipNameCSI(s string, i int) int {
	for i < len(s) && s[i] >= 0x30 && s[i] <= 0x3f {
		i++
	}
	for i < len(s) && s[i] >= 0x20 && s[i] <= 0x2f {
		i++
	}
	if i < len(s) && s[i] >= 0x40 && s[i] <= 0x7e {
		i++
	}
	return i
}

func skipNameString(s string, i int, osc bool) int {
	for j := i; j < len(s); {
		r, n := utf8.DecodeRuneInString(s[j:])
		if r == utf8.RuneError && n <= 1 {
			r = rune(s[j])
		}
		switch {
		case r == 0x07 && osc, r == 0x18, r == 0x1a, r == 0x9c:
			return j + n
		case r == 0x1b:
			if j+1 < len(s) && s[j+1] == '\\' {
				return j + 2
			}
			return j
		}
		j += n
	}
	return i
}

// --- inbox / ack ---

// pollBody is the long-poll response of GET /v1/events.
type pollBody struct {
	Events        []envelope.Event `json:"events"`
	NextCursor    string           `json:"next_cursor"`
	HubRestarting *restartHint     `json:"hub_restarting,omitempty"`
}

// poll reads the stream once (wait seconds) after cursor. An empty cursor
// leaves out ?after=, so the hub starts at the stream's shared acked cursor
// (or its oldest retained event when nothing was acked) [PROTOCOL §2.3];
// the CLI never builds a cursor of its own (§1.3: cursors are opaque).
func (a *app) poll(c *client, after string, wait, limit int) (pollBody, error) {
	var body pollBody
	ctx, cancel := context.WithTimeout(a.ctx, requestTimeout+time.Duration(wait)*time.Second)
	defer cancel()
	err := c.doNoTimeout(ctx, http.MethodGet, "/v1/events", a.pollQuery(after, wait, limit), nil, &body)
	if err == nil {
		err = hubnotice.ValidateBatch(body.Events, a.receivedHTTP(c))
	}
	if err != nil {
		return pollBody{}, err
	}
	return body, nil
}

// pollQuery asks for at most limit events; 0 leaves the limit to the hub, and a
// hub from before the parameter ignores it.
func (a *app) pollQuery(after string, wait, limit int) url.Values {
	q := a.peerQuery()
	if after != "" {
		q.Set("after", after)
	}
	q.Set("wait", strconv.Itoa(wait))
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	return q
}

// oldestCursor returns details.oldest_cursor of a 409 cursor_purged.
func oldestCursor(err error) (string, bool) {
	var he *hubError
	if !errors.As(err, &he) || he.Code != "cursor_purged" {
		return "", false
	}
	s, ok := he.Details["oldest_cursor"].(string)
	return s, ok && s != ""
}

func (a *app) cmdInbox(args []string) error {
	o, err := a.parseIDFlags("inbox", args)
	if err != nil {
		return err
	}
	if len(o.pos) != 0 {
		return usageErr("usage: vecnet inbox [--since CURSOR] [--ack] [--limit N] [--include-sender-chain] [--no-display-proof]")
	}
	limit := 0
	if o.has("limit") {
		if limit, err = strconv.Atoi(o.str("limit")); err != nil || limit < 1 {
			return usageErr("inbox: --limit must be a positive whole number")
		}
	}
	c, name, ch, err := a.connect()
	if err != nil {
		return err
	}
	ask := 0
	if limit > 0 {
		// One more than is printed shows whether there are more. The hub refuses
		// to be asked for more than its cap.
		ask = min(limit, hookPageLimit-1) + 1
	}
	after, explicit := o.str("since"), o.has("since")
	body, err := a.poll(c, after, 0, ask)
	if oldest, ok := oldestCursor(err); ok && !explicit {
		// The hub's acked cursor is below retention or from a rebuilt log.
		a.warn("acked cursor is no longer valid; reading from %s (re-sync threads with `vecnet thread`)", oldest)
		body, err = a.poll(c, oldest, 0, ask)
	}
	if err != nil {
		return err
	}
	evs, next := body.Events, body.NextCursor
	more := ""
	switch {
	case limit > 0 && len(evs) > limit:
		evs, more = evs[:limit], "more"
	case len(evs) >= hookPageLimit: // the hub's cap; the log may also end here
		more = "there may be more"
	}
	if len(evs) > 0 {
		next = evs[len(evs)-1].Cursor
	}
	a.rememberEvents(ch, evs)
	view, err := inboxview.Project(evs, o.has("include-sender-chain"))
	if err != nil {
		return err
	}
	var output bytes.Buffer
	if a.json {
		raw, err := json.Marshal(pollBody{Events: view, NextCursor: next})
		if err != nil {
			return err
		}
		output.Write(raw)
		output.WriteByte('\n')
	} else {
		fmt.Fprintln(&output, inboxHeader)
		names := ch.peerNames()
		for _, ev := range view {
			line := inboxLine(ev, names)
			if o.has("include-sender-chain") && ev.Type == "delivery" {
				var data struct {
					Message struct {
						Loop struct {
							SenderChain []string `json:"sender_chain"`
						} `json:"loop"`
					} `json:"message"`
				}
				if err := json.Unmarshal(ev.Data, &data); err != nil {
					return err
				}
				chain := data.Message.Loop.SenderChain
				if chain == nil {
					chain = []string{}
				}
				raw, err := json.Marshal(chain)
				if err != nil {
					return err
				}
				line += " sender_chain=" + string(raw)
			}
			fmt.Fprintln(&output, line)
		}
	}
	if o.has("no-display-proof") {
		// The delivery host's machine read: the same bounded page, but no
		// display proof is ever recorded, so the legacy hook state is
		// untouched and a later UserPromptSubmit hook still shows the page.
		if _, err := a.stdout.Write(output.Bytes()); err != nil {
			return err
		}
	} else if err := a.displayInbox(c, name, evs, output.Bytes()); err != nil {
		return err
	}
	if o.has("ack") && len(evs) > 0 {
		if err := a.ack(c, next); err != nil {
			return err
		}
		fmt.Fprintf(a.stderr, "acked %s\n", next)
	}
	if more != "" {
		a.noteNextPage(more, "inbox --since", next)
	}
	return nil
}

// noteNextPage prints the command that reads on after the cursor or id after.
func (a *app) noteNextPage(label, command, after string) {
	word, instead := commandWord(displayText(after), "ID")
	selection, missing := a.commandSelection()
	fmt.Fprintf(a.stderr, "%s: vecnet%s %s %s%s%s\n", label, selection, command, word, instead, missing)
}

// ack posts cur to /v1/ack. The acked cursor is kept by the hub, per stream
// owner and scope, and shared by every consumer (PROTOCOL §2.3).
func (a *app) ack(c *client, cur string) error {
	return c.do(a.ctx, http.MethodPost, "/v1/ack", a.peerQuery(), map[string]string{"cursor": cur}, nil)
}

func (a *app) cmdAck(args []string) error {
	o, err := a.parseIDFlags("ack", args)
	if err != nil {
		return err
	}
	if len(o.pos) != 1 {
		return usageErr("usage: vecnet ack <cursor>")
	}
	c, _, _, err := a.connect()
	if err != nil {
		return err
	}
	if err := a.ack(c, o.pos[0]); err != nil {
		return err
	}
	done := "acked " + o.pos[0]
	if a.json {
		return unwritten(done, a.emitValue(map[string]string{"acked": o.pos[0]}))
	}
	return unwritten(done, a.writeStdout([]byte(done+"\n")))
}

// rememberMessages caches message → thread for reply. That a stopped command did not
// wait for a busy cache is no news for its reader.
func (a *app) rememberMessages(ch cache, pairs map[string]string) {
	if err := ch.rememberMessages(a.ctx, pairs); err != nil && !errors.Is(err, a.ctx.Err()) {
		a.warn("message cache: %v", err)
	}
}

// rememberEvents caches message → thread for every delivery in evs.
func (a *app) rememberEvents(ch cache, evs []envelope.Event) {
	// Defensive seam for callers outside poll; HTTP policy is checked at admission.
	if hubnotice.ValidateBatch(evs, true) != nil {
		return
	}
	pairs := map[string]string{}
	for _, ev := range evs {
		if ev.Type != "delivery" {
			continue
		}
		f := eventFieldsOf(ev)
		pairs[f.messageID] = f.thread
	}
	a.rememberMessages(ch, pairs)
}

// --- threads / thread / peers / groups ---

// listField decodes field of a hub list response as raw items.
func listField(raw json.RawMessage, field string) ([]json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, &hubError{Code: "bad_response", Message: err.Error()}
	}
	var items []json.RawMessage
	if v, ok := m[field]; ok && string(v) != "null" {
		if err := json.Unmarshal(v, &items); err != nil {
			return nil, &hubError{Code: "bad_response", Message: err.Error()}
		}
	}
	return items, nil
}

// getList GETs path and returns the array under field.
func (a *app) getList(path string, q url.Values, field string) ([]json.RawMessage, error) {
	c, _, _, err := a.connect()
	if err != nil {
		return nil, err
	}
	var raw json.RawMessage
	if err := c.do(a.ctx, http.MethodGet, path, q, nil, &raw); err != nil {
		return nil, err
	}
	return listField(raw, field)
}

func limitQuery(o opts, q url.Values) error {
	if o.has("limit") {
		n, err := strconv.Atoi(o.str("limit"))
		if err != nil || n < 1 {
			return usageErr("--limit must be a positive whole number")
		}
		q.Set("limit", strconv.Itoa(n))
	}
	return nil
}

func (a *app) cmdThreads(args []string) error {
	o, err := a.parseIDFlags("threads", args)
	if err != nil {
		return err
	}
	if len(o.pos) != 0 {
		return usageErr("usage: vecnet threads [--limit N]")
	}
	q := url.Values{}
	if err := limitQuery(o, q); err != nil {
		return err
	}
	if a.as != "" {
		q.Set("participant", a.as)
	}
	items, err := a.getList("/v1/threads", q, "threads")
	if err != nil || a.json {
		if err != nil {
			return err
		}
		return a.emitList(items)
	}
	for _, it := range items {
		var t envelope.ThreadSummary
		if json.Unmarshal(it, &t) != nil {
			continue
		}
		title := "-"
		if t.Title != nil && *t.Title != "" {
			title = displayText(*t.Title)
		}
		fmt.Fprintf(a.stdout, "%s msgs=%d participants=%s %s\n", t.ThreadID, t.MessageCount, strings.Join(t.Participants, ","), title)
	}
	return nil
}

func (a *app) cmdThread(args []string) error {
	o, err := a.parseIDFlags("thread", args)
	if err != nil {
		return err
	}
	if len(o.pos) > 0 && (o.pos[0] == "archive" || o.pos[0] == "unarchive") {
		action := o.pos[0]
		if len(o.pos) != 2 || o.has("after") || o.has("limit") {
			return usageErr("usage: vecnet thread " + action + " <id>")
		}
		if err := a.call(http.MethodPost, "/v1/admin/threads/"+pathEscape(o.pos[1])+"/"+action, nil, nil); err != nil {
			return err
		}
		return a.ok(action + "d " + o.pos[1])
	}
	if len(o.pos) > 0 && o.pos[0] == "budget" {
		return a.threadBudget(o)
	}
	if len(o.pos) != 1 {
		return usageErr("usage: vecnet thread <id> [--after MESSAGE_ID] [--limit N] | thread budget <id> <n> | thread archive|unarchive <id>")
	}
	q := url.Values{}
	if err := limitQuery(o, q); err != nil {
		return err
	}
	if v := o.str("after"); v != "" {
		q.Set("after", v)
	}
	c, _, ch, err := a.connect()
	if err != nil {
		return err
	}
	var raw json.RawMessage
	if err := c.do(a.ctx, http.MethodGet, "/v1/threads/"+pathEscape(o.pos[0])+"/messages", q, nil, &raw); err != nil {
		return err
	}
	var body opapi.History
	if err := json.Unmarshal(raw, &body); err != nil {
		return &hubError{Code: "bad_response", Message: err.Error()}
	}
	pairs := map[string]string{}
	for _, m := range body.Messages {
		pairs[m.MessageID] = m.ThreadID
	}
	a.rememberMessages(ch, pairs)
	if a.json {
		if err := a.emitJSON(raw); err != nil {
			return err
		}
		if body.NextAfter != nil {
			a.noteNextPage("more", "thread "+o.pos[0]+" --json --after", *body.NextAfter)
		}
		return nil
	}
	for _, m := range body.Messages {
		from := m.Sender
		if m.SenderInfo != nil {
			if name := peerName(m.SenderInfo.Name); name != "" {
				from = name + "(" + m.Sender + ")" // the send-time name, as in inbox lines
			}
		}
		fmt.Fprintf(a.stdout, "%s %s %s %s\n", m.MessageID, m.CreatedAt, from, displayText(m.Content.Text)+spillMark(m.Content, m.Attachments))
		for _, label := range blobLabels(m.Attachments, body.BlobStates) {
			fmt.Fprintln(a.stdout, label)
		}
		if len(m.Reactions) > 0 {
			groups := make([]string, 0, len(m.Reactions))
			for _, group := range m.Reactions {
				groups = append(groups, fmt.Sprintf("%s %d", group.Emoji, len(group.Peers)))
			}
			fmt.Fprintf(a.stdout, "  reactions: %s\n", strings.Join(groups, "  "))
		}
	}
	if body.NextAfter != nil {
		a.noteNextPage("more", "thread "+o.pos[0]+" --after", *body.NextAfter)
	}
	return nil
}

// threadBudget is `thread budget <id> <n>`: PATCH /v1/admin/threads/{id}
// {"budget_remaining": n} (adminPatchThread). n is a non-negative integer.
func (a *app) threadBudget(o opts) error {
	const usage = "usage: vecnet thread budget <id> <n>"
	if len(o.pos) != 3 || o.has("after") || o.has("limit") {
		return usageErr(usage)
	}
	n, err := strconv.Atoi(o.pos[2])
	if err != nil || n < 0 {
		return usageErr(usage)
	}
	if err := a.call(http.MethodPatch, "/v1/admin/threads/"+pathEscape(o.pos[1]), map[string]int{"budget_remaining": n}, nil); err != nil {
		return err
	}
	return a.okDone("budget "+o.pos[1]+" "+strconv.Itoa(n), "the budget of "+o.pos[1]+" was set to "+strconv.Itoa(n))
}

func (a *app) cmdPeers(args []string) error {
	o, err := parseFlags("peers", args, nil)
	if err != nil {
		return err
	}
	if len(o.pos) != 0 {
		return usageErr("usage: vecnet peers")
	}
	items, err := a.getList("/v1/peers", nil, "peers")
	if err != nil {
		return err
	}
	if a.json {
		return a.emitList(items)
	}
	for _, it := range items {
		var p struct {
			PeerID       string `json:"peer_id"`
			Name         string `json:"name"`
			Kind         string `json:"kind"`
			Presence     string `json:"presence"`
			Reachability string `json:"reachability"`
		}
		if json.Unmarshal(it, &p) != nil {
			continue
		}
		fmt.Fprintf(a.stdout, "%s %s %s presence=%s reach=%s\n", p.PeerID, p.Kind, displayText(p.Name), p.Presence, p.Reachability)
	}
	return nil
}

func (a *app) cmdGroups(args []string) error {
	o, err := a.parseIDFlags("groups", args)
	if err != nil {
		return err
	}
	sub := ""
	if len(o.pos) > 0 {
		sub = o.pos[0]
	}
	// A principal profile acts for the peer named by --as (PROTOCOL §2.1).
	var asQ url.Values
	if a.as != "" {
		asQ = url.Values{"as": {a.as}}
	}
	switch {
	case sub == "create" && len(o.pos) >= 2:
		var out map[string]string
		if err := a.callQuery(http.MethodPost, "/v1/groups", asQ, map[string][]string{"members": o.pos[1:]}, &out); err != nil {
			return err
		}
		var writeErr error
		if a.json {
			writeErr = a.emitValue(out)
		} else {
			writeErr = a.writeStdout([]byte(out["group_id"] + "\n"))
		}
		if writeErr != nil {
			if id := out["group_id"]; id != "" {
				return fmt.Errorf("the group was created (%s), but the output could not be written: %w; do not create it again", id, writeErr)
			}
			return fmt.Errorf("the group was created, but the output could not be written: %w; do not create it again", writeErr)
		}
		return nil
	case sub == "add" && len(o.pos) >= 3:
		if err := a.callQuery(http.MethodPost, "/v1/groups/"+pathEscape(o.pos[1])+"/members", asQ, map[string][]string{"members": o.pos[2:]}, nil); err != nil {
			return err
		}
		return a.okDone("ok", "the members were added to "+o.pos[1])
	case sub == "unarchive" && len(o.pos) == 2:
		// Operator only: POST /v1/admin/groups/{id}/unarchive (204).
		if err := a.call(http.MethodPost, "/v1/admin/groups/"+pathEscape(o.pos[1])+"/unarchive", nil, nil); err != nil {
			return err
		}
		return a.ok("unarchived " + o.pos[1])
	case sub == "list" && len(o.pos) == 1:
		items, err := a.getList("/v1/groups", nil, "groups")
		if err != nil {
			return err
		}
		if a.json {
			return a.emitList(items)
		}
		for _, it := range items {
			var g struct {
				GroupID   string   `json:"group_id"`
				Members   []string `json:"members"`
				CreatedBy string   `json:"created_by"`
				Archived  bool     `json:"archived"`
			}
			if json.Unmarshal(it, &g) != nil {
				continue
			}
			arch := ""
			if g.Archived {
				arch = " archived"
			}
			fmt.Fprintf(a.stdout, "%s members=%s by=%s%s\n", g.GroupID, strings.Join(g.Members, ","), g.CreatedBy, arch)
		}
		return nil
	}
	return usageErr("usage: vecnet groups create <peer…> | groups add <grp> <peer…> | groups list | groups unarchive <grp>")
}

// call sends one request with the profile's credential.
func (a *app) call(method, path string, body, out any) error {
	return a.callQuery(method, path, nil, body, out)
}

// callQuery is call with query parameters.
func (a *app) callQuery(method, path string, q url.Values, body, out any) error {
	c, _, _, err := a.connect()
	if err != nil {
		return err
	}
	return c.do(a.ctx, method, path, q, body, out)
}

// --- presence / receipt ---

func (a *app) cmdPresence(args []string) error {
	o, err := a.parseIDFlags("presence", args)
	if err != nil {
		return err
	}
	switch {
	case len(o.pos) == 2 && o.pos[0] == "set":
		body := map[string]string{"state": o.pos[1], "at": envelope.FormatTime(time.Now())}
		if o.has("note") {
			body["note"] = o.str("note")
		}
		// A principal names the peer it reports for with ?as= (PROTOCOL §2.6).
		var q url.Values
		if a.as != "" {
			q = url.Values{"as": {a.as}}
		}
		if err := a.callQuery(http.MethodPost, "/v1/presence", q, body, nil); err != nil {
			return err
		}
		return a.okDone("presence "+o.pos[1], "the presence was set to "+o.pos[1])
	case len(o.pos) == 2 && o.pos[0] == "subscribe" && !o.has("note"):
		if err := a.call(http.MethodPatch, "/v1/peers/me", map[string]string{"subscribe_presence": o.pos[1]}, nil); err != nil {
			return err
		}
		return a.okDone("subscribe_presence "+o.pos[1], "the presence subscription was set to "+o.pos[1])
	}
	return usageErr("usage: vecnet presence set <idle|working|blocked|offline> [--note T] | presence subscribe <all|teams|none>")
}

func (a *app) cmdReceipt(args []string) error {
	o, err := a.parseIDFlags("receipt", args)
	if err != nil {
		return err
	}
	if len(o.pos) != 2 {
		return usageErr("usage: vecnet receipt <delivery_id> <processed|read|failed> [--note T]")
	}
	body := map[string]string{"delivery_id": o.pos[0], "state": o.pos[1]}
	if o.has("note") {
		body["note"] = o.str("note")
	}
	if err := a.call(http.MethodPost, "/v1/receipts", body, nil); err != nil {
		return err
	}
	return a.okDone("receipt "+o.pos[1]+" "+o.pos[0], "the receipt "+o.pos[1]+" was recorded for "+o.pos[0])
}

// --- admin ---

// emitObject prints an admin response: JSON as-is, else "key value" lines
// in keys order. They go out in one write, so that a reader which stops after the
// first line does not make the rest fail.
func (a *app) emitObject(out map[string]any, keys ...string) error {
	if a.json {
		return a.emitValue(out)
	}
	var b bytes.Buffer
	for _, k := range keys {
		if v, ok := out[k]; ok {
			fmt.Fprintf(&b, "%s %v\n", k, v)
		}
	}
	return a.writeStdout(b.Bytes())
}

func (a *app) cmdPrincipal(args []string) error {
	const usage = "usage: vecnet principal add --name N | principal limits <prn> --max-peers N --creates-per-hour N --kinds K[,K] | principal scope <prn> (--allow IDS|--deny IDS|--allow IDS --deny IDS|--clear) | principal list | principal rotate <prn> [--confirm-revoke]"
	specs := map[string]map[string]flagKind{
		"add":    {"name": strFlag},
		"limits": {"max-peers": strFlag, "creates-per-hour": strFlag, "kinds": strFlag},
		"scope":  {"allow": multiFlag, "deny": multiFlag, "clear": boolFlag},
		"list":   {},
		"rotate": {"confirm-revoke": boolFlag},
	}
	// Parse the complete slice so flag values cannot be mistaken for a
	// subcommand, and flags may appear before or after any positional.
	allFlags := map[string]flagKind{}
	for _, spec := range specs {
		for name, kind := range spec {
			allFlags[name] = kind
		}
	}
	o, err := parseFlags("principal", args, allFlags)
	if err != nil {
		return err
	}
	if len(o.pos) == 0 {
		return usageErr(usage)
	}
	sub := o.pos[0]
	spec, ok := specs[sub]
	if !ok {
		return usageErr(usage)
	}
	for name := range o.vals {
		if _, ok := spec[name]; !ok {
			return usageErr(fmt.Sprintf("principal %s: unknown flag --%s", sub, name))
		}
	}
	o.pos = o.pos[1:]
	switch sub {
	case "add":
		if len(o.pos) != 0 || o.str("name") == "" {
			return usageErr(usage)
		}
		var out map[string]any
		if err := a.call(http.MethodPost, "/v1/admin/principals", map[string]string{"name": o.str("name")}, &out); err != nil {
			return err
		}
		id := hubField(ids.Prn, out, "principal_id")
		command, missing := a.nextCommand("principal rotate", id, "PRINCIPAL", opts{})
		return a.lostOutput("the principal was added"+inParens(id), a.emitObject(out, "principal_id", "secret"),
			"do not add it again: its secret"+lostSecret+"; "+command+" makes another one"+endedSecret+missing)
	case "limits":
		max, errMax := strconv.Atoi(o.str("max-peers"))
		rate, errRate := strconv.Atoi(o.str("creates-per-hour"))
		if len(o.pos) != 1 || errMax != nil || errRate != nil || !o.has("kinds") {
			return usageErr(usage)
		}
		id := o.pos[0]
		kinds := o.list("kinds")
		body := map[string]any{"max_peers": max, "creates_per_hour": rate, "kinds": kinds}
		if err := a.call(http.MethodPut, "/v1/admin/principals/"+pathEscape(id)+"/limits", body, nil); err != nil {
			return addUnknownKindHint(err, "kinds", kinds, "allowed provisionable peer kinds", allowedProvisionablePeerKinds)
		}
		// Read after the update so the warning reflects the operator's current policy.
		if max > 0 {
			rows, err := a.principalRows()
			if err != nil {
				return err
			}
			for _, p := range rows {
				if p.PrincipalID == id && p.ScopedPeers > 0 && len(p.DefaultAllow) == 0 && len(p.DefaultDeny) == 0 {
					fmt.Fprintf(a.stderr, "warning: %s has scoped peers but no default scopes; peers it creates will be unscoped (vecnet principal scope)\n", id)
				}
			}
		}
		return a.ok("limits set for " + id)
	case "scope":
		if len(o.pos) != 1 {
			return usageErr(usage)
		}
		body, err := scopeLists("principal scope", o)
		if err != nil {
			return err
		}
		if err := a.call(http.MethodPut, "/v1/admin/principals/"+pathEscape(o.pos[0])+"/default-scopes", body, nil); err != nil {
			return err
		}
		return a.ok("scopes set for " + o.pos[0] + ": " + scopeSummary(body, "peers it creates later may message"))
	case "list":
		if len(o.pos) != 0 {
			return usageErr(usage)
		}
		rows, err := a.principalRows()
		if err != nil {
			return err
		}
		if a.json {
			return a.emitValue(rows)
		}
		for _, p := range rows {
			scopes := "none"
			if len(p.DefaultAllow)+len(p.DefaultDeny) > 0 {
				scopes = fmt.Sprintf("allow %d deny %d", len(p.DefaultAllow), len(p.DefaultDeny))
			}
			fmt.Fprintf(a.stdout, "%s  %s  active %d/%d  disabled %d  creates/h %d/%d  kinds %s  default-scopes %s\n",
				p.PrincipalID, displayText(p.Name), p.Active, p.MaxPeers, p.Disabled, p.CreatesLastHour, p.CreatesPerHour, strings.Join(p.Kinds, ","), scopes)
		}
		return nil
	case "rotate":
		if len(o.pos) != 1 {
			return usageErr(usage)
		}
		return a.principalRotate(o.pos[0], o.has("confirm-revoke"))
	}
	return usageErr(usage)
}

// principalRotate prints id's new secret. The operator's own principal holds the
// credential that this command runs with, and the hub gives out no other: whoever
// loses that answer is locked out, so its rotation needs confirm.
func (a *app) principalRotate(id string, confirm bool) error {
	var body struct {
		Peers []opapi.PeerRow `json:"peers"`
	}
	if err := a.call(http.MethodGet, "/v1/admin/peers", nil, &body); err != nil {
		return err
	}
	own := slices.ContainsFunc(body.Peers, func(p opapi.PeerRow) bool { return p.Peer.Kind == "operator" && p.PrincipalID == id })
	if own && !confirm {
		return usageErr(id + " is the operator's own principal, and its secret is the one in use here; nothing was changed. " +
			"The new secret is shown once, and without it nobody can administer the hub. Re-run with --confirm-revoke, and save what it prints")
	}
	out, err := a.postRotate(id, own)
	if err != nil {
		return err
	}
	// A closed pipe must not end the process before it has said what is lost.
	hookGuardSIGPIPE(func() { err = a.emitObject(out, "secret") })
	if err != nil {
		next := a.rotateAgain(id)
		if own {
			next = "without it nobody can administer the hub, and no command makes another operator secret; " +
				"a backup of the hub's database from before the rotation still takes the old one"
		}
		return fmt.Errorf("the new secret could not be written (%w): the old secret has already ended, and the new one"+lostSecret+"; %s", err, next)
	}
	if own {
		where := "the config"
		if path, name, _, err := a.profileSelection(); err == nil {
			where = "profile " + name + " in " + path
		}
		fmt.Fprintf(a.stderr, "the operator secret from before no longer works; save the new one in %s, and use it wherever else the old one was, such as the web UI\n", where)
	}
	return nil
}

// rotateAgain says how to replace a secret that is lost.
func (a *app) rotateAgain(id string) string {
	command, missing := a.nextCommand("principal rotate", id, "PRINCIPAL", opts{})
	return command + " makes another one" + missing
}

// nextCommand is a command to go on with, in backquotes: words, id, and those flags
// of keep that this run was given. name stands for an id that cannot be quoted or that
// the hub did not give, and missing then says so.
func (a *app) nextCommand(words, id, name string, o opts, keep ...string) (command, missing string) {
	selection, missing := a.commandSelection()
	command = "vecnet" + selection + " " + words
	if name != "" {
		word, ok := shownWord(id)
		switch {
		case id == "":
			word, missing = name, "; the hub gave no valid id for "+name+missing
		case !ok:
			word, missing = name, putInQuotes(id, name)+missing
		}
		command += " " + word
	}
	for _, flag := range keep {
		if !o.has(flag) {
			continue
		}
		if word, ok := shownWord(o.str(flag)); ok {
			command += " --" + flag + " " + word
		} else {
			missing += "; pass the original --" + flag
		}
	}
	return "`" + command + "`", missing
}

// lostOutput is unwritten for output that cannot be asked for again: next says how
// to go on. Like done, it holds no secret.
func (a *app) lostOutput(done string, err error, next string) error {
	if err = unwritten(done, err); err == nil {
		return nil
	}
	return fmt.Errorf("%w; %s", err, next)
}

// A write can fail after a part of the output, or all of it, has gone out. So no message
// says that a secret was not written, and each says what becomes of one that was.
const (
	lostSecret  = " is lost unless the output holds all of it"
	endedSecret = ", and one in the output then no longer works"
)

// usableSecret is for a secret that the next step does not end. expires is the hub's.
func usableSecret(expires string) string {
	if _, err := envelope.ParseTime(expires); err != nil {
		expires = "it expires"
	}
	return ", and one in the output can still be used until " + expires
}

// inParens is the ids that are there, in parentheses after a space, or "".
func inParens(ids ...string) string {
	ids = slices.DeleteFunc(ids, func(id string) bool { return id == "" })
	if len(ids) == 0 {
		return ""
	}
	return " (" + strings.Join(ids, ", ") + ")"
}

// postRotate asks the hub for id's new secret. When no answer says whether it was
// made, it tells how to find out.
func (a *app) postRotate(id string, own bool) (out map[string]any, err error) {
	c, _, _, err := a.connect()
	if err != nil {
		return nil, err
	}
	ctx, written := traceWritten(a.ctx)
	err = c.do(ctx, http.MethodPost, "/v1/admin/principals/"+pathEscape(id)+"/rotate", nil, nil, &out)
	if secret, _ := out["secret"].(string); err == nil && secret == "" {
		err = &hubError{Code: "bad_response", Message: "the hub answered without a secret"}
	}
	if written.Load() && unansweredSend(err) {
		selection, missing := a.commandSelection()
		check := fmt.Sprintf("`vecnet%s audit` lists a new rotate of this principal if it has, and then the old secret has ended and the new one is lost; run the same command again for a new one%s", selection, missing)
		if own {
			check = fmt.Sprintf("`vecnet%s whoami` answers `unauthenticated` if it has, and then the new secret is lost, nobody can administer the hub, and only a backup of its database from before the rotation still takes the old one; if whoami works, run the same command again%s", selection, missing)
		}
		fmt.Fprintf(a.stderr, "the rotation may have happened, although no answer says so: %s\n", check)
	}
	return out, err
}

func (a *app) principalRows() ([]opapi.PrincipalRow, error) {
	var body struct {
		Principals []opapi.PrincipalRow `json:"principals"`
	}
	if err := a.call(http.MethodGet, "/v1/admin/principals", nil, &body); err != nil {
		return nil, err
	}
	if body.Principals == nil {
		body.Principals = []opapi.PrincipalRow{}
	}
	return body.Principals, nil
}

// scopeLists returns the --allow and --deny lists of cmd. The hub replaces both,
// and two empty lists let a peer message everyone, so an unset shell variable or
// a bare command must not send them: only --clear does.
func scopeLists(cmd string, o opts) (map[string][]string, error) {
	lists := map[string][]string{"allow": o.list("allow"), "deny": o.list("deny")}
	given := false
	for _, name := range []string{"allow", "deny"} {
		if !o.has(name) {
			continue
		}
		given = true
		for _, id := range strings.Split(strings.Join(o.all(name), ","), ",") {
			if strings.TrimSpace(id) == "" { // an unset variable beside a set one: the rest is not what was meant
				return nil, usageErr(fmt.Sprintf("%s: --%s has an empty id; nothing was changed (to remove both lists, pass --clear alone)", cmd, name))
			}
		}
	}
	switch {
	case given && o.has("clear"):
		return nil, usageErr(cmd + ": --clear removes both lists; pass it without --allow and --deny")
	case !given && !o.has("clear"):
		return nil, usageErr(cmd + ": pass --allow IDS, --deny IDS or both, or --clear to remove both lists; nothing was changed")
	}
	return lists, nil
}

// scopeSummary says what lists now permit; may names who they apply to.
func scopeSummary(lists map[string][]string, may string) string {
	count := func(ids []string) int { // as the hub stores them, each id once
		seen := map[string]bool{}
		for _, id := range ids {
			seen[id] = true
		}
		return len(seen)
	}
	allow, deny := count(lists["allow"]), count(lists["deny"])
	whom := "everyone"
	switch {
	case allow > 0 && deny > 0:
		whom = "only the allowed, never the denied"
	case allow > 0:
		whom = "only the allowed"
	case deny > 0:
		whom = "everyone except the denied"
	}
	return fmt.Sprintf("allow %d deny %d: %s %s", allow, deny, may, whom)
}

// rejectForeignFlags refuses any parsed flag not in allowed, naming the
// subcommand in the same form as cmdPrincipal.
func rejectForeignFlags(cmd string, o opts, allowed map[string]flagKind) error {
	var extra []string
	for name := range o.vals {
		if _, ok := allowed[name]; !ok {
			extra = append(extra, name)
		}
	}
	if len(extra) == 0 {
		return nil
	}
	sort.Strings(extra)
	return usageErr(fmt.Sprintf("%s: unknown flag --%s", cmd, extra[0]))
}

// Known hub kind allowlists, kept in one place in the CLI for unknown-kind
// hints and pinned against internal/hub in kind_errors_test.go.
var (
	allowedPeerKinds              = []string{"dot", "grokbot", "launcher", "openclaw", "operator", "pagchat-bot", "session", "source"}
	allowedInviteKinds            = []string{"grokbot", "launcher", "openclaw", "pagchat-bot", "session"}
	allowedProvisionablePeerKinds = []string{"grokbot", "launcher", "openclaw", "pagchat-bot"}
	allowedSourceKinds            = []string{"github"}
	allowedNoticeKinds            = []string{"moving", "restart", "maintenance"}
)

// addUnknownKindHint attaches a hint naming allowed when the hub rejects field
// with invalid_value and at least one supplied value is not in allowed. It
// leaves errors about already-allowed kinds (such as peer add --kind operator
// without the operator principal) without a contradictory list.
func addUnknownKindHint(err error, field string, given []string, label string, allowed []string) error {
	var he *hubError
	if !errors.As(err, &he) || he.Code != "invalid_value" || he.Details["field"] != field || he.Hint != "" {
		return err
	}
	if !slices.ContainsFunc(given, func(k string) bool { return !slices.Contains(allowed, k) }) {
		return err
	}
	he.Hint = label + ": " + strings.Join(allowed, ", ")
	return err
}

func (a *app) cmdPeer(args []string) error {
	specs := map[string]map[string]flagKind{
		"add":       {"kind": strFlag, "name": strFlag, "principal": strFlag},
		"invite":    {"kind": strFlag, "name": strFlag, "open-name": boolFlag, "principal": strFlag, "ttl": strFlag, "profile": strFlag, "copy": boolFlag},
		"move":      {"principal": strFlag},
		"link":      {},
		"avatar":    {"clear": boolFlag},
		"rotate":    {},
		"scope":     {"allow": multiFlag, "deny": multiFlag, "clear": boolFlag},
		"limits":    {"sends-per-min": strFlag, "threads-per-hour": strFlag},
		"rename":    {},
		"disable":   {},
		"enable":    {},
		"archive":   {},
		"unarchive": {},
	}
	allFlags := map[string]flagKind{}
	for _, spec := range specs {
		for name, kind := range spec {
			allFlags[name] = kind
		}
	}
	o, err := parseFlags("peer", args, allFlags)
	if err != nil {
		return err
	}
	sub := ""
	if len(o.pos) > 0 {
		sub = o.pos[0]
	}
	// Ignored without a word, these would leave a peer unrestricted that the
	// operator believes to be restricted.
	for _, name := range []string{"allow", "deny", "clear"} {
		if o.has(name) && sub != "scope" && !(name == "clear" && sub == "avatar") {
			return usageErr("peer: --" + name + " sets no scopes here and nothing was done; use `vecnet peer scope <peer>` for an existing peer")
		}
	}
	for _, name := range []string{"sends-per-min", "threads-per-hour"} {
		if o.has(name) && sub != "limits" {
			return usageErr("peer: --" + name + " sets no limits here and nothing was done; use `vecnet peer limits <peer>` for an existing peer")
		}
	}
	if spec, ok := specs[sub]; ok {
		if err := rejectForeignFlags("peer "+sub, o, spec); err != nil {
			return err
		}
	}
	switch {
	case sub == "invite":
		return a.peerInvite(o)
	case sub == "add" && len(o.pos) == 1 && o.str("kind") != "" && o.str("name") != "":
		body := map[string]string{"kind": o.str("kind"), "name": o.str("name")}
		if p := o.str("principal"); p != "" {
			body["principal_id"] = p
		}
		var out map[string]any
		if err := a.call(http.MethodPost, "/v1/admin/peers", body, &out); err != nil {
			return addUnknownKindHint(err, "kind", []string{o.str("kind")}, "allowed peer kinds", allowedPeerKinds)
		}
		id := hubField(ids.Peer, out, "peer_id")
		done := "the peer was added" + inParens(id, hubField(ids.Prn, out, "principal_id"))
		if out["enrol_token"] == "" { // a dot: it holds no vecnet secret
			delete(out, "enrol_token")
			command, missing := a.nextCommand("peer link", id, "PEER", opts{})
			next := "do not add it again: " + command + " connects it" + missing
			if a.json {
				return a.lostOutput(done, a.emitValue(out), next)
			}
			var b bytes.Buffer
			for _, k := range []string{"peer_id", "principal_id"} {
				if v, ok := out[k]; ok {
					fmt.Fprintf(&b, "%s %v\n", k, v)
				}
			}
			fmt.Fprintf(&b, "dots have no enrolment token; run `vecnet peer link %v` to connect it\n", out["peer_id"])
			return a.lostOutput(done, a.writeStdout(b.Bytes()), next)
		}
		command, missing := a.nextCommand("peer invite", id, "PEER", opts{})
		return a.lostOutput(done, a.emitObject(out, "peer_id", "enrol_token", "principal_id"),
			"do not add it again: its enrolment token"+lostSecret+"; "+command+" issues a new one"+endedSecret+missing)
	case sub == "move" && len(o.pos) == 2 && o.str("principal") != "":
		if err := a.call(http.MethodPost, "/v1/admin/peers/"+pathEscape(o.pos[1])+"/move",
			map[string]string{"principal_id": o.str("principal")}, nil); err != nil {
			return err
		}
		return a.ok("moved " + o.pos[1] + " to " + o.str("principal"))
	case sub == "link" && len(o.pos) == 2:
		return a.peerLink(o.pos[1])
	case sub == "avatar" && (len(o.pos) == 2 || len(o.pos) == 3):
		return a.peerAvatar(o.pos[1], strings.Join(o.pos[2:], ""), o.has("clear"))
	case sub == "rotate" && len(o.pos) == 2:
		var out map[string]any
		if err := a.call(http.MethodPost, "/v1/admin/peers/"+pathEscape(o.pos[1])+"/rotate", nil, &out); err != nil {
			return err
		}
		command, missing := a.nextCommand("peer rotate", o.pos[1], "PEER", opts{})
		return a.lostOutput("the secret of "+o.pos[1]+" was replaced", a.emitObject(out, "secret"),
			"the old one has already ended, and the new one"+lostSecret+"; "+command+" makes another one"+missing)
	case sub == "scope" && len(o.pos) == 2:
		body, err := scopeLists("peer scope", o)
		if err != nil {
			return err
		}
		if err := a.call(http.MethodPut, "/v1/admin/peers/"+pathEscape(o.pos[1])+"/scopes", body, nil); err != nil {
			return err
		}
		return a.ok("scopes set for " + o.pos[1] + ": " + scopeSummary(body, "may message"))
	case sub == "limits" && len(o.pos) == 2:
		perMin, err1 := strconv.Atoi(o.str("sends-per-min"))
		perHour, err2 := strconv.Atoi(o.str("threads-per-hour"))
		if err1 != nil || err2 != nil {
			return usageErr("usage: vecnet peer limits <peer> --sends-per-min N --threads-per-hour N")
		}
		body := map[string]int{"sends_per_min": perMin, "threads_per_hour": perHour}
		if err := a.call(http.MethodPut, "/v1/admin/peers/"+pathEscape(o.pos[1])+"/limits", body, nil); err != nil {
			return err
		}
		return a.ok("limits set for " + o.pos[1])
	case sub == "rename" && len(o.pos) == 3:
		// PATCH /v1/admin/peers/{id} {"name"} (204).
		if err := a.call(http.MethodPatch, "/v1/admin/peers/"+pathEscape(o.pos[1]),
			map[string]string{"name": o.pos[2]}, nil); err != nil {
			return err
		}
		return a.ok("renamed " + o.pos[1] + " to " + o.pos[2])
	case (sub == "disable" || sub == "enable" || sub == "archive" || sub == "unarchive") && len(o.pos) == 2:
		// POST /v1/admin/peers/{id}/disable|enable (204).
		if err := a.call(http.MethodPost, "/v1/admin/peers/"+pathEscape(o.pos[1])+"/"+sub, nil, nil); err != nil {
			return err
		}
		verb := map[string]string{"disable": "disabled", "enable": "enabled", "archive": "archived", "unarchive": "unarchived"}[sub]
		return a.ok(verb + " " + o.pos[1])
	}
	return usageErr("usage: vecnet peer add --kind K --name N [--principal PRN] | peer invite [--name N] [--ttl 24h] | peer move <peer> --principal PRN | " +
		"peer link <peer> | peer avatar <peer> (FILE|URL|--clear) | peer rotate <peer> | peer scope <peer> (--allow IDS|--deny IDS|--allow IDS --deny IDS|--clear) | peer limits <peer> --sends-per-min N --threads-per-hour N | " +
		"peer rename <id> <name> | peer disable <id> | peer enable <id> | peer archive <id> | peer unarchive <id>")
}

func (a *app) cmdRoute(args []string) error {
	if len(args) > 1 && args[0] == "--" && args[1] == "stats" {
		return a.cmdRouteStats(append([]string{"--"}, args[2:]...))
	}
	if len(args) > 0 && args[0] == "stats" {
		return a.cmdRouteStats(args[1:])
	}
	specs := map[string]map[string]flagKind{
		"add":    {"owner": strFlag, "url": strFlag, "kind": strFlag, "grokbot-transport": strFlag, "key-file": strFlag},
		"list":   {},
		"rotate": {"key-file": strFlag},
		"update": {"url": strFlag, "key-file": strFlag, "grokbot-transport": strFlag},
		"remove": {},
		"verify": {},
	}
	allFlags := map[string]flagKind{}
	for _, spec := range specs {
		for name, kind := range spec {
			allFlags[name] = kind
		}
	}
	o, err := parseFlags("route", args, allFlags)
	if err != nil {
		return err
	}
	if len(o.pos) > 0 {
		if spec, ok := specs[o.pos[0]]; ok {
			if err := rejectForeignFlags("route "+o.pos[0], o, spec); err != nil {
				return err
			}
		}
	}
	switch {
	case len(o.pos) == 1 && o.pos[0] == "add" && o.str("owner") != "" && o.str("url") != "":
		body, err := a.routeAddBody(o)
		if err != nil {
			return err
		}
		var out map[string]any
		if err := a.call(http.MethodPost, "/v1/admin/routes", body, &out); err != nil {
			return err
		}
		id := hubField("route", out, "route_id")
		next := "do not add it again"
		if _, ok := out["whsec"]; ok {
			command, missing := a.nextCommand("route remove", id, "ROUTE", opts{})
			next = "its signing secret" + lostSecret + ", and no command shows it again; to get a new one, remove the route with " + command + ", which ends that secret, then add the route again" + missing
		}
		return a.lostOutput("the route was added"+inParens(id), a.emitObject(out, "route_id", "whsec"), next)
	case len(o.pos) == 1 && o.pos[0] == "list":
		items, err := a.getList("/v1/admin/routes", nil, "routes")
		if err != nil {
			return err
		}
		if a.json {
			return a.emitList(items)
		}
		for _, item := range items {
			var route struct {
				RouteID          string  `json:"route_id"`
				OwnerKind        string  `json:"owner_kind"`
				OwnerID          string  `json:"owner_id"`
				Kind             string  `json:"kind"`
				Host             string  `json:"host"`
				VerifiedAt       *string `json:"verified_at"`
				RunsPerHour      int     `json:"runs_per_hour"`
				GrokbotTransport *string `json:"grokbot_transport"`
			}
			if err := json.Unmarshal(item, &route); err != nil {
				return err
			}
			verified := "-"
			if route.VerifiedAt != nil {
				verified = *route.VerifiedAt
			}
			fmt.Fprintf(a.stdout, "%s owner=%s:%s kind=%s host=%s verified_at=%s runs_per_hour=%d\n",
				route.RouteID, route.OwnerKind, route.OwnerID, route.Kind, displayText(route.Host), verified, route.RunsPerHour)
			if route.GrokbotTransport != nil {
				fmt.Fprintf(a.stdout, "  grokbot_transport=%s\n", displayText(*route.GrokbotTransport))
			}
		}
		return nil
	case len(o.pos) == 2 && o.pos[0] == "rotate" && o.str("key-file") != "":
		key, err := a.readKeyFile(o.str("key-file"))
		if err != nil {
			return err
		}
		if err := a.call(http.MethodPost, "/v1/admin/routes/"+pathEscape(o.pos[1])+"/rotate", map[string]string{"key": key}, nil); err != nil {
			return err
		}
		return a.ok("rotated " + o.pos[1])
	case len(o.pos) == 2 && o.pos[0] == "update" && (o.str("url") != "" || o.str("key-file") != "" || o.has("grokbot-transport")):
		// PATCH /v1/admin/routes/{id}: change a route in place. An http
		// route's new URL needs route verify before it pushes again.
		body := map[string]string{}
		if o.has("grokbot-transport") {
			transport, err := routeTransport(o)
			if err != nil {
				return err
			}
			body["grokbot_transport"] = transport
		}
		if u := o.str("url"); u != "" {
			body["url"] = u
		}
		if o.str("key-file") != "" {
			key, err := a.readKeyFile(o.str("key-file"))
			if err != nil {
				return err
			}
			body["key"] = key
		}
		if err := a.call(http.MethodPatch, "/v1/admin/routes/"+pathEscape(o.pos[1]), body, nil); err != nil {
			return err
		}
		return a.ok("updated " + o.pos[1])
	case len(o.pos) == 2 && o.pos[0] == "remove":
		if err := a.call(http.MethodDelete, "/v1/admin/routes/"+pathEscape(o.pos[1]), nil, nil); err != nil {
			return err
		}
		return a.ok("removed " + o.pos[1])
	case len(o.pos) == 2 && o.pos[0] == "verify":
		if err := a.call(http.MethodPost, "/v1/admin/routes/"+pathEscape(o.pos[1])+"/verify", nil, nil); err != nil {
			return err
		}
		return a.ok("verified " + o.pos[1])
	}
	return usageErr("usage: vecnet route add --owner ID --url URL | " +
		"route add --owner ID --kind grokbot --url URL --key-file PATH [--grokbot-transport delivery_v1|recipient_drain_v1] | route verify <route_id> | route list [--json] | route rotate <route_id> --key-file PATH | " +
		"route update <route_id> [--url URL] [--key-file PATH] [--grokbot-transport delivery_v1|recipient_drain_v1] | route remove <route_id> | route stats <peer_id|route_id|sub_id> [--json]")
}

func (a *app) cmdTeam(args []string) error {
	const usage = "usage: vecnet team add --name N [--members IDS] | team list | team members <id> --add IDS"
	o, err := parseFlags("team", args, map[string]flagKind{"name": strFlag, "members": multiFlag, "add": multiFlag})
	if err != nil {
		return err
	}
	sub := ""
	if len(o.pos) > 0 {
		sub = o.pos[0]
	}
	switch sub {
	case "add":
		if len(o.pos) != 1 || o.str("name") == "" || o.has("add") {
			return usageErr(usage)
		}
		body := map[string]any{"name": o.str("name"), "members": o.list("members")}
		var out map[string]any
		if err := a.call(http.MethodPost, "/v1/admin/teams", body, &out); err != nil {
			return err
		}
		return a.lostOutput("the team was added"+inParens(hubField(ids.Team, out, "team_id")), a.emitObject(out, "team_id"), "do not add it again")
	case "list":
		if len(o.pos) != 1 || o.has("name") || o.has("members") || o.has("add") {
			return usageErr(usage)
		}
		return a.teamList()
	case "members":
		// POST /v1/admin/teams/{id}/members {"members"} (adminTeamMembers).
		// The hub adds these peers and leaves existing members in place;
		// there is no remove or replace-roster endpoint yet. --add matches team
		// add's --members: comma-separated or repeated.
		if len(o.pos) != 2 || o.has("name") || o.has("members") || len(o.list("add")) == 0 {
			return usageErr(usage)
		}
		id := o.pos[1]
		body := map[string][]string{"members": o.list("add")}
		if err := a.call(http.MethodPost, "/v1/admin/teams/"+pathEscape(id)+"/members", body, nil); err != nil {
			return err
		}
		return a.ok("members added to " + id)
	}
	return usageErr(usage)
}

// teamList is `team list`: GET /v1/admin/teams.
func (a *app) teamList() error {
	items, err := a.getList("/v1/admin/teams", nil, "teams")
	if err != nil {
		return err
	}
	if a.json {
		return a.emitList(items)
	}
	for _, it := range items {
		var t struct {
			TeamID  string   `json:"team_id"`
			Name    string   `json:"name"`
			Members []string `json:"members"`
		}
		if json.Unmarshal(it, &t) != nil {
			continue
		}
		fmt.Fprintf(a.stdout, "%s %s members=%s\n", t.TeamID, displayText(t.Name), strings.Join(t.Members, ","))
	}
	return nil
}

func (a *app) cmdDeadLetters(args []string) error {
	o, err := a.parseIDFlags("dead-letters", args)
	if err != nil {
		return err
	}
	switch {
	case len(o.pos) == 1 && o.pos[0] == "list":
		items, err := a.getList("/v1/admin/dead-letters", nil, "dead_letters")
		if err != nil {
			return err
		}
		if a.json {
			return a.emitList(items)
		}
		for _, it := range items {
			var d struct {
				DeliveryID string  `json:"delivery_id"`
				Recipient  string  `json:"recipient"`
				ThreadID   string  `json:"thread_id"`
				Attempt    int     `json:"attempt"`
				LastStatus *int    `json:"last_status"`
				LastError  *string `json:"last_error"`
				UpdatedAt  string  `json:"updated_at"`
			}
			if json.Unmarshal(it, &d) != nil {
				continue
			}
			status, lastErr := "-", "-"
			if d.LastStatus != nil {
				status = strconv.Itoa(*d.LastStatus)
			}
			if d.LastError != nil {
				lastErr = displayText(*d.LastError)
			}
			fmt.Fprintf(a.stdout, "%s %s %s attempt=%d status=%s %s %s\n", d.DeliveryID, d.Recipient, d.ThreadID, d.Attempt, status, d.UpdatedAt, lastErr)
		}
		return nil
	case len(o.pos) == 2 && (o.pos[0] == "retry" || o.pos[0] == "discard"):
		if err := a.call(http.MethodPost, "/v1/admin/dead-letters/"+pathEscape(o.pos[1])+"/"+o.pos[0], nil, nil); err != nil {
			return err
		}
		done := "the delivery " + o.pos[1] + " was queued again"
		if o.pos[0] == "discard" {
			done = "the dead letter " + o.pos[1] + " was discarded"
		}
		return a.okDone(o.pos[0]+" "+o.pos[1], done)
	}
	return usageErr("usage: vecnet dead-letters list | dead-letters retry <dly> | dead-letters discard <dly>")
}

func (a *app) cmdNotify(args []string) error {
	o, err := parseFlags("notify", args, map[string]flagKind{"url": multiFlag, "filter": multiFlag, "clear": boolFlag})
	if err != nil {
		return err
	}
	urls, filters := o.all("url"), o.all("filter")
	if len(o.pos) != 1 || o.pos[0] != "set" || len(urls) != len(filters) {
		return usageErr("usage: vecnet notify set (--url URL --filter F [--url URL --filter F]…|--clear) (one --filter per --url)")
	}
	switch {
	case o.has("clear") && len(urls) > 0:
		return usageErr("notify set: --clear removes every route; pass it without --url and --filter")
	case !o.has("clear") && len(o.list("url")) == 0:
		return usageErr("notify set: pass --url URL --filter F, or --clear to remove every route; nothing was changed")
	}
	routes := make([]map[string]string, len(urls))
	for i := range urls {
		routes[i] = map[string]string{"url": urls[i], "filter": filters[i]}
	}
	var raw json.RawMessage
	if err := a.call(http.MethodPut, "/v1/admin/notify", map[string]any{"routes": routes}, &raw); err != nil {
		return err
	}
	notifyWriteErr := func(routeIDs []string, writeErr error) error {
		if len(routes) == 0 {
			return unwritten("notification routes were cleared", writeErr)
		}
		// PUT /v1/admin/notify keeps an unchanged URL's id and whsec_.
		for i, id := range routeIDs {
			routeIDs[i] = hubID("ntf", id)
		}
		return a.lostOutput("notification routes were set"+inParens(routeIDs...), writeErr, "run the same command again to print their signing secrets")
	}
	if a.json {
		if err := a.emitJSON(raw); err != nil {
			var routeIDs []string
			if items, lerr := listField(raw, "routes"); lerr == nil {
				for _, it := range items {
					var r struct {
						ID string `json:"id"`
					}
					if json.Unmarshal(it, &r) == nil && r.ID != "" {
						routeIDs = append(routeIDs, r.ID)
					}
				}
			}
			return notifyWriteErr(routeIDs, err)
		}
		return nil
	}
	items, err := listField(raw, "routes")
	if err != nil {
		return err
	}
	var b bytes.Buffer
	var routeIDs []string
	for _, it := range items {
		var r struct {
			ID     string `json:"id"`
			URL    string `json:"url"`
			Filter string `json:"filter"`
			Whsec  string `json:"whsec"`
		}
		if json.Unmarshal(it, &r) == nil {
			if r.ID != "" {
				routeIDs = append(routeIDs, r.ID)
			}
			fmt.Fprintf(&b, "%s %s filter=%s whsec=%s\n", r.ID, r.URL, r.Filter, r.Whsec)
		}
	}
	if len(items) == 0 {
		fmt.Fprintln(&b, "no notification routes")
	}
	if err := a.writeStdout(b.Bytes()); err != nil {
		return notifyWriteErr(routeIDs, err)
	}
	return nil
}

func (a *app) cmdAudit(args []string) error {
	o, err := parseFlags("audit", args, map[string]flagKind{"limit": strFlag})
	if err != nil {
		return err
	}
	if len(o.pos) != 0 {
		return usageErr("usage: vecnet audit [--limit N]")
	}
	q := url.Values{}
	if err := limitQuery(o, q); err != nil {
		return err
	}
	items, err := a.getList("/v1/admin/audit", q, "entries")
	if err != nil {
		return err
	}
	if a.json {
		return a.emitList(items)
	}
	for _, it := range items {
		var e struct {
			At      string         `json:"at"`
			Actor   string         `json:"actor"`
			Action  string         `json:"action"`
			Targets []string       `json:"target_ids"`
			Detail  map[string]any `json:"detail"`
		}
		if json.Unmarshal(it, &e) != nil {
			continue
		}
		keys := make([]string, 0, len(e.Detail))
		for k := range e.Detail {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var det []string
		for _, k := range keys {
			det = append(det, fmt.Sprintf("%s=%v", k, e.Detail[k]))
		}
		// Targets and details can hold names that others chose.
		fmt.Fprintln(a.stdout, displayText(fmt.Sprintf("%s %s %s %s %s", e.At, e.Actor, e.Action, strings.Join(e.Targets, ","), strings.Join(det, " "))))
	}
	return nil
}
