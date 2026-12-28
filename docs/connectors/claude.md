# Claude passive status and the delivery ledger

Claude Code conversations stay on the legacy hook path by default. What exists
today is passive by construction: an exact local session root can be
registered, the shared delivery daemon reports a passive status for one
addressed recipient, and the daemon records durable disposition claims for any
native delivery it attempts. No command here acknowledges the hub, and the
legacy hook path is never removed.

## Linux prerequisites

Build checking is currently disabled: any Claude Code build is admitted.
Registration never inspects or hashes the Claude executable, and status and
the runtime snapshot report `build_check: "disabled"` (the snapshot keeps
`version_qualified: true`) so nothing claims a build was verified. The
build-digest check is implemented but parked for a later re-enable.

A session registers only for a profile with a pinned hub identity: its
`hub_pubkey`, or the key its first hub-contacting command records on first
use. That pinned key, not the URL, is the hub identity the binding is keyed
by, so one hub reached through two URL aliases is one recipient. Until a pin
exists, registration stays pending with the reason `claude registration
needs a pinned hub identity; run a hub-contacting vecnet command for this
profile once (for example vecnet --net PROFILE inbox); claude status and
claude disable do not pin`. The `claude` subcommands read local state only
and never contact the hub, so none of them records a pin.

Registration proves, through the kernel and Claude's own private session
registry, that the registering hook is a child of the exact live Claude
process (`/proc` start identity, boot id, OS-user ownership, the canonical
config root, and a private messaging socket of the right type). Other
platforms stay on the legacy path and report `unsupported`, and missing or
mismatched evidence leaves the root `blocked` or unregistered; nothing is
guessed. The Claude build itself is not checked while build gating is
parked. A new conversation takes over a recipient's registration only when the
process that held it is provably gone (pid, start time and boot id); a live or
unknown owner keeps it. An owner in another pid namespace, such as a container
that shares your home directory, is unknown to every session except one running
directly on the host. If a removed or restarted container still holds the
registration, a session on the host can take it over, unless the container had a
boot id of its own, and so can any session after the host reboots. In a home
that only containers use, the registration of a removed or restarted container
stays until the host reboots: until then no session in a later container, new or
resumed, registers for that profile, and no vecnet command clears it. The same
holds for a registration that vecnet 0.2.8 or older wrote inside a container that
is still running: sessions there cannot replace it, but a session on the host can
once its owner has exited, and so can any session after the host reboots.

A live session can lose its registration, once, in three setups:

- Two machines, or a machine and a VM, share one home. The one that booted after
  the registration was written can take it from a live session on the other, so
  enrol a separate profile on each machine.
- A container has a boot id of its own, and the host's clock is stepped forward
  after the container registered. The registration then looks older than the
  host's boot.
- A container runs in a time namespace with a boot-time offset. The host sees
  another start time for its processes and takes them for exited.

Registration requires the
session host to supply `CLAUDE_PID` and `CLAUDE_CODE_SESSION_ID` in the hook's
environment, and a missing or malformed value leaves registration on the
legacy path. `CLAUDE_CODE_VERSION` is ignored.

The Claude config directory must not be writable by your group or by others.
Under umask 002 Claude Code creates it group-writable (0775), and no session in
it registers until you run `chmod go-w ~/.claude`, or the same on your
`CLAUDE_CONFIG_DIR`. The session hook does not report this; `vecnet enrol` run
inside the session does.

Enrollment arms registration. Unlike Codex, it installs no hooks: the hooks
that deliver on the legacy path are a separate step, run from the session's
own project directory ([Connecting Claude Code](claude-code.md)):

```sh
vecnet enrol --hub https://YOUR-HUB --token - --profile P
vecnet hook install --profile P --mcp --write
```

Run the enrolment inside the intended Claude conversation when you want the
session root registered. When `vecnet enrol` runs where no live Claude host
identity is present (no `CLAUDE_PID`/`CLAUDE_CODE_SESSION_ID`), it
prints `credentials saved; automatic setup unsupported: …` — the profile is
enrolled, but session registration stays on the legacy hook path until a
session hook registers the root. `hook install` writes three hooks. The
silent SessionStart one performs the passive registration when a session
starts (no hub request, no output). Claude Code can write the session's own
registry row a moment after it has started the hook, so the hook waits up to
half a second for it. A session whose row comes later is not registered until its
first prompt. The first verified user prompt can also
register or renew it before the ordinary legacy delivery path,
byte-identically. An install made before the SessionStart hook existed
registers on the first prompt until `hook install` is run again. Vecnet
says so itself: a command run with the profile (other than a hook run) warns
on stderr until the hooks are current ([Stale, broken or unloaded hooks](claude-code.md#stale-broken-or-unloaded-hooks)).

## Status

```sh
vecnet --net P claude status
vecnet --net P claude status --json
```

```json
{"version":1,"owner":"registered","mode":"legacy","generation":"…","pending_count":0,"blocked_pending_limit":false,"canary_opt_in":false,"build_check":"disabled"}
```

- `owner` is `registered` only when the shared delivery daemon holds its
  singleton lease, its heartbeat is fresh (within three 10-second reload
  intervals), its PID/start identity is exactly the live writer, and the
  addressed binding is present at the current generation. Anything else is
  `none` with a `reason`.
- `mode` is `legacy` by default and `opted_out` after a durable disable. It
  is `canary` only when both halves hold: this recipient's durable canary
  record (below) and the live host's report that its delivery adapter
  admitted this exact binding at the current generation. Either half alone
  stays `legacy` and the `reason` names the missing one. Status never
  reports any other native mode.
- `canary_opt_in` reports the durable canary record alone, whether or not a
  host has admitted it.
- `build_check` is `disabled` while build checking is parked.
- `pending_count` is factual, not fixed: it counts the addressed scope's
  unresolved native delivery claims (`reserved`, `attempting` or `uncertain`)
  in the durable ledger, and `blocked_pending_limit` reports whether the
  scope's staging window is latched on the 128-claim pending cap. Both come
  from the ledger and are reported even when no host is live.

The daemon publishes one private sidecar,
`$HOME/.local/state/vecnet/codex/bindings.json.claude-status.json`, next to
the existing Codex v1 status. It carries only opaque binding keys,
generations, passive states and the host's own PID/start/boot identity —
never a socket path, config content or credential. A crashed daemon leaves a
stale file behind; stale heartbeats, dead or reused PIDs, mismatched boot or
start identities, wrong generations, or a released lease never count as a
live owner. Checking the lease never unlinks it.

## Deliveries and resolve

```sh
vecnet --net P claude deliveries            # bounded disposition list
vecnet --net P claude deliveries --json
vecnet --net P claude resolve <delivery-id> --expect-generation G --keep-inbox
vecnet --net P claude resolve <delivery-id> --expect-generation G --retry --confirm-duplicate-risk
```

`claude deliveries` reads only the durable claim ledger the delivery host
owns (`delivery.sqlite` beside the bindings authority): opaque ids, states,
dispositions and reasons for the addressed scope — never message bodies,
credentials or scope coordinates. At most 256 rows are shown; only the oldest
settled rows are hidden and the truncation is noted. `state=released
disposition=attempted` means that the wake was handed to Claude Code; whether
the session took it is not known; the message stays in the inbox until it is
acknowledged.

The ledger is a live SQLite database the delivery daemon writes to. Opening
`delivery.sqlite` read-write while the daemon runs — for example a plain
`sqlite3 delivery.sqlite`, whose default journal handling can checkpoint or
recreate the WAL — can orphan the daemon's WAL and lose or corrupt recent
claims. Inspect a running daemon's ledger with `sqlite3 -readonly
delivery.sqlite` (and read-only queries), or stop the daemon first.

`claude resolve` settles exactly one claim by delivery id. `--keep-inbox`
quarantines it inbox-only (native promotion stops, the delivery stays
readable, nothing is acknowledged). `--retry` re-arms one fresh native
attempt, only after the explicit duplicate-risk confirmation and a fresh
admission check (including the canary record and the stored config
witness); it refuses held or hold-priority claims (hold is inbox-only, full
stop) and claims still owing a native disposition (`reserved` or
`attempting`). Nothing in Go retires a claim tombstone; only the delivery
host does (below). A claim marked by the host's ack observation shows
`hub_ack_observed: true` in JSON and `hub_ack_observed=true` in text.

## Native delivery canary (experimental, default off)

```sh
vecnet --net P claude canary enable    # this profile's own peer inbox only
vecnet --net P claude canary disable
```

The per-profile canary record is the gate on native pointer delivery into a
live Claude session. Without it nothing changes: no native claim is made and
every message flows through the legacy hook path exactly as before. The
record is local and neither verb contacts the hub. It fails closed:

- at most one record per user, for one exact peer scope: a principal
  credential or an `--as` delegation cannot hold it, and a second recipient,
  or the same recipient through another profile or hub URL alias, is refused
  until the first is disabled;
- `claude enable` alone never turns native delivery on, and canary enable
  never clears a durable opt-out (global or addressed); an opt-out still
  withdraws delivery while the record exists;
- a hub identity change withdraws it: enable then refuses until you run
  `claude canary disable` and `claude canary enable` again.

The running delivery daemon rereads its binding snapshot every 10 seconds,
so it picks up an enable or disable on its own; check with
`vecnet --net P claude status` (`mode: canary` once a live Claude session is
registered and admitted). A daemon started before you upgraded vecnet must be
restarted once to load the native-delivery code:
`systemctl --user restart vecnet-codex-delivery.service` for the managed
delivery daemon, or `systemctl --user restart vecnet-launcher` for the
launcher-embedded one. `canary enable` prints these steps.

Claude Code decides whether a message posted to its session socket reaches the
model. In a session that skips permission prompts it holds each one for your
approval in that session, and drops it if you deny it or do not answer in time
(five minutes by default; **Dialog expiry** in `/config`, or `dialogExpiry` in
the settings, changes that). Vecnet still records the claim as `released` /
`attempted`, because the write succeeded; the message itself stays in the
inbox. To deliver without asking, set `crossSessionInbound` to `"accept"` in
your Claude Code user settings (`settings.json` in the Claude config
directory), which covers every session, or start one session with
`claude --settings '{"crossSessionInbound":"accept"}'`. Claude Code ignores
`"accept"` in a project's settings files. The setting accepts messages from
your other sessions too.

Vecnet does not look whether the session is busy: a wake goes out as soon as it
arrives. While only a background command, a background agent or a teammate works,
the message starts a turn of its own beside that work. While a tool runs in the
foreground, Claude Code keeps the message until the tool has ended. Messages sent
with `--wake-idle` are not delivered this way; they come with the hooks.

`VECNET_CLAUDE_DELIVERY_CANARY=0` (exactly `0`) in the delivery daemon's
environment is the host kill switch: no delivery adapter is constructed at
all. It is never an enable. Empty or `1` changes nothing; any other value is
logged once as a warning (`claude_delivery_canary_env_unrecognized`) and does
not disable anything. Off Linux the daemon never constructs the delivery
adapter, whatever the environment says: native delivery is Linux-only.

What an admitted scope does:

- **Admission.** The host admits a scope only from the runtime snapshot:
  registered and live, policy-enabled, canary-opted, the caller's own peer
  inbox, and still witnessed by the config at the binding's own stored path
  (the profile, hub, pinned identity and caller witness). More than one
  qualifying row admits none.
- **A binding that cannot be checked** is neither admitted nor withdrawn. That
  is so when nothing that was read refuses it, but its config, the saved hub
  keys, the boot id, the process entry, the Claude config directory, the session
  row or the socket could not be read, or a file is empty or only half written.
  A file that is gone does refuse it. Until it can be checked the host sends and
  stages nothing for it, and keeps its claims, its cursor and its watch. It logs
  `claude_delivery_binding_unread` once, with a word for what could not be read,
  and `claude_delivery_binding_recovered` when that is over. Then it goes on
  where it was, also with the wakes that came in meanwhile, but first it reads
  the inbox from the hub's acked cursor: a wake whose message was acked in the
  meantime is not sent. The wakes wait for that check, but not for long: when it
  has failed twice or taken 15 seconds since its last answer, or needs more than
  5 reads of at most 200 events, the host logs `claude_delivery_ack_check_given_up` once and sends
  them all in their order, so one whose message was already acked can come once
  more. A runtime snapshot that fails as a whole leads to no such check, so that
  can happen after it too.
- **Pinned children.** Every child the host runs for that scope (the inbox
  read, the watch and the ack-window read) runs with `VECNET_CONFIG` set to
  the binding's own config, never the daemon's default. A binding whose
  config path is missing or not absolute is never admitted.
- **A watch that keeps ending** is started again after 1, 2, 4, 8, 15, 30 and
  then every 60 seconds, while the host still reads the inbox every 10
  seconds. The third failure in a row is logged once as
  `claude_delivery_watch_failing`, with the exit code, and
  `claude_delivery_watch_recovered` follows when the watch works again. To see
  why it fails, run `vecnet --net P watch --json`, with `VECNET_CONFIG` set to
  the binding's config file if that is not your default one.
- **New arrivals only.** Every admission baselines at head. A scope's first
  admission, every re-admission after the canary or policy was withdrawn and
  returned (including a config-witness lapse), and the first admitted pass
  after every daemon start, restart or kill-switch recovery reads
  `inbox --since head`, stores that cursor and stages nothing; the same
  happens after a generation change or with an empty cursor. On that pass a
  `reserved` claim left from before the gap (a stop, crash or outage
  mid-batch) is released with `fenced_scope_not_admitted`, never sent; an
  `attempting` one becomes `uncertain` as always. Deliveries
  already waiting before admission stay on the legacy hook and inbox path:
  wakes that arrive while the scope is not admitted, or while the daemon is
  down, get no native pointer — they stay in the inbox on the legacy path. A
  page that arrives with events on that head read is retried, never
  baselined past. If the hub refuses the stored cursor itself (purged below
  retention, from another epoch after a log rebuild, or malformed), the
  scope rebaselines at the head the same way; any other read failure keeps
  the cursor and retries with backoff.
- **Staging.** Bounded wake candidates, in cursor order, become durable
  claims (`reserved`, then `attempting` before any byte can leave). `hold`
  and `wake_idle` never enter a native batch. At most 128 unresolved claims
  per scope; the cap blocks further native sends only.
- **No auto-ack.** The host never acknowledges the hub and never posts a
  receipt: read/accepted/processed cursors stay untouched. Its inbox reads
  use `vecnet inbox --no-display-proof`, so they record no legacy hook
  display state and a later UserPromptSubmit hook still shows what the host
  merely observed.

### The `claude deliver` helper

`claude deliver` is the host's private single-shot transport child, not a
user command. It takes only `--binding-key`, `--expect-generation` and the
three message ids; there is no explicit socket, session or owner mode. It
resolves the endpoint and expected owner from the live binding registry and
holds the `claude-bindings` lock from resolution through the end of the
write, so no registration can commit a new generation mid-attempt. After
the kernel peer check on the one connection, and before the first byte, it
rechecks admission (canary, opt-outs, generation, liveness), the stored
config witness, and Claude's own session row for that process. It writes one
pointer-only frame of at most 4 KiB within a one-second connect/write
window. Exit codes:

| Exit | Meaning | Recorded disposition |
| ---- | ------- | -------------------- |
| 0 | Full write and EOF flush. Never proof the session showed it. | `released` / `attempted` |
| 3 | Connect failed; zero bytes. | `refused` / `connect_refused_or_timeout` |
| 5 | Refused before any write: resolution, admission, generation, config witness, lock wait (one second), socket type, frame size, peer identity, the pre-write recheck, or the one-second window expiring before the write began; zero bytes. | `refused` / `refused_before_write`, or none if stderr says `not checked` (below) |
| 4 | Write failure, partial write, or a recovered internal fault: bytes may have left. | `uncertain` / `write_failed_or_outcome_unknown` |
| 2 | Flag parsing only. | as 4 |

The host also treats a signal, a timeout or any unmapped code as `uncertain`
(4). If the child cannot be started, for example because the daemon is out of
file descriptors, nothing was sent. The same holds when it exits with 5 and its
stderr begins with `vecnet: claude deliver: not checked`: it could not read
something that decides the binding, get the lock, or open a connection because
the system is short of file descriptors or memory, and nothing that it did read
refuses the binding. The claim stays `reserved` and is tried
again after 1, 2, 4, 8, 15, 30 and then every 60 seconds, and later claims wait
behind it. If it still cannot be started an hour after it was reserved, and
later ones wait, it becomes `expired` with the reason `never_started`; its
message stays in the inbox. The third failure in a row is logged once as
`claude_delivery_start_failing`, and `claude_delivery_start_recovered` follows
when a send starts again. Older claims
may still carry the earlier reason string `write_failed_or_partial`; it
means the same as `write_failed_or_outcome_unknown`. An `uncertain` or
`attempting` claim is never resent automatically.

### Ack observation, tombstones and disable drain

- **Ack observation.** For an admitted scope with unretired claims, at most
  once a minute, the host reads up to 200 events from the hub's acked
  cursor (an ordinary `inbox` read with no `--since`, never `--ack`). When
  that window is complete (fewer than 200 events), every settled claim of
  that scope whose delivery is absent from it is marked `hub_ack_observed`.
  The flag is inferred from absence, so it also covers a delivery the hub
  expired or purged unacked; it is not a confirmation the hub sent. A
  truncated or failed read marks nothing. Live (`reserved`/`attempting`)
  claims are never marked, except that a `reserved` claim whose send cannot
  be started, or that waited while its binding could not be checked, becomes
  `expired` (`gone_before_start`) once its delivery is absent.
- **Retirement.** In the claim's own scope only, a marked claim in a settled
  state (`released`, `refused`, `held` or `expired`) is deleted, and only if
  its stored bytes are unchanged since the host read them, so an operator
  resolution that lands meanwhile always wins. `uncertain` claims keep the
  mark and are never retired; an operator resolves them.
- **Disable drain.** Every pass with a readable snapshot fences the claims of
  every scope that is no longer admitted (disabled, opted out, no longer
  canary-opted, unwitnessed or gone), even when nothing is admitted: a
  `reserved` claim becomes `released` with the reason
  `fenced_scope_not_admitted`, and an `attempting` one becomes `uncertain`
  (`restart_may_have_written`). A pass whose snapshot cannot be read, or says
  that the binding could not be checked, changes nothing, and it does not end an
  admission: if the scope is admitted again on the next readable pass, the host
  resumes its stored cursor rather than rebaselining. A withdrawal hidden
  entirely behind unreadable passes can therefore still be promoted when it
  ends; any pass that proves the scope withdrawn drains it and forces a
  rebaseline.

## Disable and enable

```sh
vecnet claude disable            # global: persists with the versioned Claude settings
vecnet --net P claude disable    # addressed: one recipient's durable opt-out
vecnet --net P claude enable     # clears only the addressed opt-out
vecnet claude enable             # clears the global disable
```

Global disable wins over profile enable: while it is set, an addressed enable
cannot restore registration. Neither action removes the legacy hook path,
deletes a stored binding row, or starts any native promotion. An opt-out
blocks registration and keeps the stored row, so an explicit enable resumes
idempotently with the original generation.

## Repair, hooks and Monitor behavior

`vecnet repair` retries saved Claude enrollment intent for the original root
without redeeming another invitation. The hook and Monitor behavior is
unchanged: lifecycle hooks stay signal-only, delivery still flows through the
legacy hook path, and `vecnet --net P inbox` remains the explicit manual
operation. `vecnet --net P claude status` is read-only and performs no hub
request, so it is always safe to run for diagnosis.
