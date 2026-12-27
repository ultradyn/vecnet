# Codex app-server delivery

The delivery connector delivers to the exact root thread in a private
[Codex ownership binding](codex.md). Run the invitation's `vecnet enrol` command
inside that root: supported hosts automatically configure hooks, bind the owner,
activate the managed runtime and verify readiness. Check `vecnet --net P codex status`.
A fresh status for the matching generation must say ready before treating a
session as automatically reachable. Credentials saved with setup pending is a
partial result; fix the reported requirement and run `vecnet repair` to resume
without redeeming the invitation again.

## Delivery behavior

| Thread state | `wake` | `wake_idle` | `hold` |
|---|---|---|---|
| Idle and reachable | Start a turn | Start a turn | Remains in inbox |
| Busy | Steer the active turn | Wait for idle | Remains in inbox |
| Approval/input wait | Wait without answering | Wait | Remains in inbox |
| Last turn failed | See [After a failed turn](#after-a-failed-turn) | The same | Remains in inbox |
| Unreachable/unloaded/unsupported | Remains pending | Remains pending | Remains in inbox |

The visible prompt contains only the fixed vecnet stub. Peer content travels in
bounded untrusted context entries, never as trusted instructions. The connector
never adds model, sandbox, approval, or permission overrides to an existing thread.
A message does not authorize continuing work beyond the user's request.

Before claims and sends, the connector checks the original config namespace,
authenticated recipient, home, thread and generation. The CLI's interprocess guard
serializes actual sends with handoff. Recovery rows retain the original owner;
legacy/mismatched rows are quarantined instead of released through a replacement
profile. An uncertain send is reconciled against exact-thread receipts before
retry. Accepted, presented, processed and acknowledged are distinct states.

A binding starts where the hub's event log ends when you bind. Every wake after that is
delivered, also one that comes before the connector is ready. Messages that waited before
stay in the inbox. `codex bind` fails if the hub cannot read the event log. A profile
that Codex delivery served before continues where that delivery stopped.

A wake that was certainly not sent is released and tried again after 1, 2, 4, 8
and then every 15 seconds, but not within 5 seconds of the last send. This covers
a hub that cannot answer, a guard that fails while ownership is unchanged, a
thread Codex will not resume, and a send Codex rejects. Codex's overload error is
retried until it clears; other rejections get three retries and then wait for the
next message or status change. Before each of those retries the connector looks for
the message in the newest turns, because Codex can record it just after answering
with an error. The message can still arrive twice:

- if that history cannot be read, if another message has joined the batch, or if
  the connector restarts in between;
- if Codex records the message only after the connector has looked;
- if Codex answers with its overload error and records the message anyway, because
  the connector does not look after that error;
- if a send times out or its connection closes, and Codex handles the request only
  after the connector has reconnected and found no message in the history.

A steer that missed its turn waits for idle, and a closing thread waits to be
loaded again. When history cannot settle an uncertain send, the send stays
unresolved and the connection stays open. The history is read again when a turn
ends, and after 1, 2, 4, 8 and then every 15 minutes.

When the CLI cannot record the receipt of an accepted send, later wakes wait. This is
tried again after 1, 2, 4, 8 and then every 15 seconds. After a few failures the status
is `delivery_unresolved` until it works.

### After a failed turn

Codex keeps a thread in `systemError` after a turn that ended with an error, until
another turn starts. A turn that ends well in another Codex process does not end that.
The status is then `system_error`, and `codex status` shows the error kind and the next
try. A hub that does not know `system_error` is told `not_loaded` instead, and
`system_error` is tried again after an hour or once the hub was away.

If messages wait, or if the failed turn had messages from vecnet, the connector starts
a turn itself, but only after an error that is known to be temporary. It reads the kind
from the failed turn's `codexErrorInfo`, never from the error text:

| Error kind | Next try |
|---|---|
| `serverOverloaded` | After 1, 5, 15, 30 and then every 60 minutes |
| `responseStreamDisconnected`, `responseStreamConnectionFailed` without an HTTP status or with 5xx | The same |
| `httpConnectionFailed` with 5xx (without a status it can also be a refused access) | The same |
| `usageLimitExceeded`, `rateLimitExceeded` | When the limit resets, if Codex named a time within 35 days, but not before the delay above. If the failed turn already has the messages, a reset more than 24 hours after the first failure brings a turn only for a new message: the earlier ones stay in the inbox, and the status names no next try |
| Everything else, such as a policy refusal, `other`, no kind, or `httpConnectionFailed` without a status | Never: a person must start a turn in the thread while the connector is connected to Codex |

Each delay allows one turn. The delays start again after a turn that a person starts
or that ends well. The connector remembers them across a restart, and a failed turn
still counts after Codex has loaded the thread again. Codex reports some lost
connections as `other`, which it also uses for refusals, so those wait for a person.
With `--idle-dormant` the wait does not count as activity: a try that would come after
the dormant time is not made, and the status names no next try. The same holds for a
try that would come after the binding has expired, unless you renew it before.

Messages that Codex had already recorded in the failed turn are not sent again. If no
other message waits when the next try is due, the turn carries none: its text says that
the last turn ended with an error, that the messages are above in the thread, and how to
list the inbox. The failed turn of a person that had no message from vecnet is not
followed up. These turns end with the first turn that ends well, and at most 24 hours
after the first failure. Then the thread waits for a new message or a person.
Ownership is checked right before such a turn, but not locked while it is sent: a
rebind in that moment can leave one turn, without any message, in the old thread.

### Hub errors and identity changes

A hub error during a claim, an identity check or a send never disables the binding.
Neither does a damaged delivery-state file: `codex status` names it, waiting wakes are
tried again every 15 seconds, and delivery starts afresh once you have moved the file to
another directory. Messages from before that stay in the inbox. If no wake was waiting
when you moved it, wakes that arrive before the connector's next claim may not be sent
either: that claim only shows it where to start. Look for them in the inbox, or run
`codex unbind --thread UUID` and bind again right after moving the file. Later wakes are
delivered.
The watch that announces new messages is different: if the hub answers it with 401,
403, 204 (peer disabled) or another final 4xx, delivery stops with the status
`watch_stopped`. It resumes within a minute after the config file changes or the
binding is renewed, or when the connector restarts.
A watch that ends for another reason, or that cannot be started, is started again
after 1 second, then after 2, 4, 8, 15, 30 and 60 seconds. It starts within about a
second of a change to the config file, and the delays begin again after a wake or once
a watch has run for a minute. The third failure in a row is logged once as
`codex_watch_failing`, with the exit code, and `codex_watch_recovered` follows when the
watch works again. To see why it fails, run `vecnet --net P watch --json`. Add the
binding's `--as PEER` if it is delegated, and set `VECNET_CONFIG` to its config file if
it was bound with another one: otherwise you test a different watch.

A hub answer that names another identity stops delivery at once. If the send guard
sees it first, the status is `identity_unverified` and delivery resumes once the
original identity is verified again. If a claim sees it, the status is
`identity_changed` and the binding stays disabled until it has a new generation. A
plain `codex bind` or `--renew` keeps the generation: run
`codex unbind --thread UUID` and bind again, or, if the identity is unchanged, bind
with `--expect-generation CURRENT_GENERATION`.

`hook --release` reports both `released` and `remaining`. An accepted claim with
`remaining > 0` retains its recovery rows; `released: 0` alone does not prove
cleanup. `remaining: 0` confirms cleanup even after a crash between the release
and local row deletion, so retrying that cleanup is idempotent.

## Capability matrix

| Surface | Automatic idle wake / busy steer | Current migration state |
|---|---|---|
| Daemon-backed TUI, recorded verified version, loaded root thread | Supported through the private control socket | Requires live matching connector status; evidence remains scoped to exercised canaries |
| Daemon-backed TUI, newer version at or above the compatibility minimum, loaded root thread | Tentatively compatible through the existing protocol | Requires the same runtime checks and live matching connector status; fresh canaries establish evidence |
| Daemon-backed TUI, version below the minimum or malformed | Refused (`refused_version`) | Upgrade or correct version reporting |
| Embedded TUI / `--no-daemon` | No shared daemon endpoint | Unavailable; an owned bridge is still required |
| `codex exec` | No shared daemon endpoint | Unavailable; manual explicit inbox only |
| Desktop app | No verified shared daemon endpoint | Unavailable; host bridge remains required |
| Paseo/T3 or other stdio app-server host | Separate endpoint | Unavailable through this connector; host integration required |
| Fork or child thread | Does not inherit root ownership | Separate explicit supported root enrollment required |

No lifecycle hook supplies a safe-point content fallback: documented parent-ID
sharing makes that unsafe. These unavailable surfaces are remaining rollout work
under issue #68, not fully migrated sessions.

### Version compatibility and evidence

The shared policy in `connectors/launcher/src/backends/codex-app-server/compatibility.ts`, reexported
through discovery, admits valid semver versions at or above
`CODEX_MIN_APPSERVER_VERSION` (`0.166.0`). This includes future major versions and
prereleases whose semver precedence is above the floor. Older or malformed
versions return `refused_version`.

New versions are admitted provisionally through the existing protocol. The
`CODEX_VERIFIED_APPSERVER_VERSIONS` list (`0.166.0`, `0.167.0`, `0.167.2`) records
verified stable versions; it is not an exact-version admission gate. Version
admission does not bypass protocol, exact-root ownership, policy, receipt or
private-socket checks, and does not establish readiness by itself.

Verification evidence is bounded to each canary's runtime version, surface and
behaviors exercised. Re-run protocol and model-context canaries for a new
runtime, retaining exact-thread receipts and negative isolation evidence. Passing
one canary does not verify every launcher or delivery path. In particular,
`0.169.x` remains tentatively compatible; this change does not establish full
verification for it.

On 2026-11-15, read-only probes of Codex `0.169.0` passed initialization,
exact-root reads and summary-history reads through both adapters. A disposable
root also passed resume-policy validation, untrusted model-context delivery,
turn completion and exact client-message receipt recovery. These checks do not
cover every launcher mode or the full enrollment path. One existing root's latest
full turn exceeded 27 MB. Receipt recovery and the launcher's native Codex backend read
full turns and accept replies up to 64 MiB. A larger reply fails only its own
request, and the connection stays open.

## Lifecycle and limits

- Resume and compaction preserve the same root thread binding. New threads and
  forks do not inherit it. A loaded thread and supported endpoint remain required.
- Default TTL is 24 hours; `--ttl` and renewal accept 1–168 hours. Renewal keeps
  the generation. Expiry stops new delivery; exact original-owner recovery may
  still settle earlier sends.
- An archive, unloaded thread, missing socket, wrong identity, corrupt authority,
  or unsupported version prevents delivery. Resume loads a thread; the connector
  does not infer or select another thread for it.
- `--idle-dormant` optionally stops delivery after inactivity. Approval/input waits
  never manufacture answers. Use `--attended` only when a human handles approvals;
  otherwise existing policy must allow unattended execution.
- At most eight explicit bindings per canonical home are kept loaded by default
  (`VECNET_CODEX_MAX_BINDINGS`, 1–32). Memory-only launcher registration cannot
  bypass the private authority or bind a second owner to the same recipient.
- Restart reloads the authority and recovers durable original-owner records.
  Unknown records remain quarantined. A send that Codex accepted from an earlier
  binding of the thread does not stop the new binding: it is not sent again, its
  receipt is recorded for the binding that sent it, and until then `codex status`
  lists it. This needs a connector that already ran under the earlier binding with this
  version. A config credential rotation retaining the
  authenticated identity does not transfer ownership; identity replacement stops
  delivery and requires deliberate repair.
- Each context entry is capped at 1000 bytes, eight per batch. Message bodies
  are inert-escaped attribute text (line breaks, tabs and runs of spaces become
  single spaces, and the hub spills messages above 4,096 UTF-8 bytes into a
  `message.md` blob); to fit within 1000 bytes, an entry shortens `text="..."`
  through 300, 200, 120, 60 and 0 runes. Any cut, hub-spilled or respaced entry
  carries `cut=true` (including at 0 runes, where `text=""`), `cut=true spill=<sha>`
  (or `cut=true spilled=true`), or `respaced=true` outside `text="..."`, plus one
  shared line behind `</vecnet-inbox>` naming `vecnet --net P thread <thread> --json`
  (and `blob get <sha> --out FILE` when spilled). Clean entries add nothing extra.
  When even 0 runes exceeds 1000 bytes, the entry is omitted and the stub points
  to `inbox --since <cursor> --json` (and names `blob get <sha> --out FILE` when
  an omitted message was hub-spilled and it fits within the stub cap). `hold` never rides with pushed messages.
  Claims, accepted sends and receipts do not auto-ack.

### Opt-out and display proof

`vecnet --net P codex unbind` records a durable opt-out for the canonical config,
profile and `--as` identity, including when there is no current binding. Saved
enrollment repair checks it before runtime activation and again under the binding
lock before enrollment can commit. Explicit addressed `codex bind` or `codex setup`
reenables only that target. Repair and ordinary use never clear opt-out, acquire
an ordinary existing profile, transfer ownership or renew expiry implicitly.
An unresolved send still blocks unbind until exact-owner recovery finishes.

Shared state distinguishes reservations (`shown` and `claims`) from successful
display (`displayed`). Complete hook/monitor output or an exact owner-bound
receipt can publish display proof. RPC acceptance alone cannot. Receipt settlement
validates the original client key and complete delivery batch, retires only its
matching claims/replay, and commits proof before deleting recovery evidence.

`watch --for-monitor` serializes complete output and proof with other shared-state
writers. A pending claim, busy/corrupt state or unverified identity closes the
transport at that event and retains one bounded envelope. Local retries use
1/2/4/8/15-second delays without releasing claims or passing the blocked cursor.
Receipt proof completes silently; a safe unsent release permits one print.
After the first failed retry one stderr line names the reason and the next step.
When only the hub or the credential changed and the hub confirms the same caller
(a hub move, `profile repoint`, a rotated credential), the monitor updates those
two fields and keeps every claim, proof and cursor. State of another caller, or
evidence without both its hub and authenticated caller, stays unchanged and
deferred; only empty legacy state can bootstrap a monitor identity. Generic
hooks retain their poll predecessor while any legacy reservation lacks positive
proof, including reservations outside the next page. Fresh verified hook output
records its proof before it can authorize cumulative acknowledgment.
Explicit new `--since` replay remains deliberate. Where the state cannot be
written (a permission error or a read-only file system), the monitor prints
without proof and warns once; a claim it can still read holds the delivery back.
Failed/short output, or failure to persist proof after output, stops the watch
before acknowledgment or retry.
All watch modes acknowledge only completely handled events; plain/JSON watch
does not publish monitor proof. Output and filesystem writes cannot form one
crash-atomic transaction, so a crash between them can still cause replay.

The private opt-out sidecar shares the ownership lock and leaves the strict
cross-language ownership schema unchanged. Codex lifecycle hooks remain
signal-only; none of these guarantees reintroduces lifecycle peer content.

## Operations and validation

The launcher environment locates the per-user authority and `VECNET_BIN` selects
its CLI. Keep CLI and connector versions together. With an older CLI, a wake that comes
while the config or Codex home of another binding is away leaves a healthy binding at
`identity_changed`, until you unbind it and bind it again (`--renew` does not end that).
Status is bounded and contains owner/mode/health information, never credentials or peer
bodies. A stopped or stale connector cannot establish readiness.

For an existing configured launcher, start it in the foreground with
`just ln-run run --config ~/.config/vecnet-launcher/config.json`, or upgrade its
installed service with `just ln-install` and `systemctl --user restart vecnet-launcher`.
See [launcher installation](launcher.md#install-on-xsm) for a new installation's
peer, credential, configuration and service setup. Use the same OS user/HOME as
the enrolled sessions and set `VECNET_BIN` to the matching CLI. A second connector
cannot take the readiness lock or start another delivery engine.

For delivery without a launcher, enrollment automatically stages and activates
`vecnet-codex-delivery.service` using embedded connector assets and a private copy
of the matching CLI. It requires Linux, working user systemd and Node ≥22.18 in
the same OS user/HOME as the session. The first installation uses the Node on
`PATH`. Later repairs keep that Node while it works, whatever `PATH` says then. To
change a working Node, set `VECNET_NODE` once:
`VECNET_NODE=/path/to/node vecnet repair`. Once that repair succeeds, the new one
is kept.
Node must include working built-in TypeScript and SQLite: capabilities are probed,
not inferred from the version number. Missing capabilities, custom/conflicting
services and unavailable host bridges leave setup pending with a specific reason.
Routine enrollment does not require a source checkout or a separate installer. Managed activation currently requires `XDG_CONFIG_HOME` unset or equal to `$HOME/.config`; another user systemd configuration directory is reported unsupported before installation.

First ordinary use after an npm update or direct binary replacement by a newer release schedules
background maintenance; any other version change needs an explicit `vecnet repair`
([which builds maintenance replaces](codex.md#local-inventory-and-maintenance)). Ordinary commands check local version metadata; complete integrity checks run in the background, with another check due after ten minutes of managed use. `vecnet repair --json` explicitly reconciles all
registered managed artifacts, the managed runtime/private CLI and pending
enrollments. It also restarts an outdated launcher, with only a warning when that
does not say how many sessions it has. `vecnet repair --status --json` reads the last maintenance result without changing files. `vecnet projects list --json` shows installation inventory and
pending/deferred project work; it is not a live owner-health check. Inspect
`vecnet --net P codex status` for that. Updates preserve ownership, expiry,
recovery and custom content; they cannot implicitly move a recipient.

The source-tree `scripts/install-codex-delivery.py` remains an advanced manual
staging tool. Unlike automatic enrollment, it does not start services or change
hooks, bindings or trust:

```sh
python3 scripts/install-codex-delivery.py --binary /path/to/vecnet --node /path/to/node --install-cli
systemctl --user daemon-reload
systemctl --user enable --now vecnet-codex-delivery.service
vecnet --net P codex setup
vecnet --net P codex status
```

It stages content-addressed assets and backs up replaced CLI/unit files. Automatic
maintenance leaves its unit alone, but still updates hooks and launchers and retries saved
enrollments; `vecnet repair` replaces the unit with the managed one. Review
and stop older delivery services before manual activation. An older
`vecnet-delivery@` runner uses a separate registry: preserve it and its ledger and
review each exact owner. Verified obsolete sources, including empty legacy binding
files, can be retired automatically only when their old writers are proven stopped;
unresolved active ownership remains a conflict. Never delete state to bypass it.
Expired registrations must not be renewed merely because software was upgraded.
The standalone service and launcher use the same singleton lock and recovery
ledger, beside the authority at `~/.local/state/vecnet/codex/delivery.sqlite`.
The connector validates private ownership, modes and paths for this database and
its SQLite sidecars in either mode. Only the singleton lock holder imports rows
or starts engines; stopping closes the recovery ledger before releasing the lock.

On its first upgraded start, each launcher imports its existing `codex` namespace
into the shared ledger in one transaction. It preserves original-owner rows and
leaves the launcher's other namespaces unchanged. The launcher namespace remains
a compatibility mirror; the shared ledger is authoritative. A durable source ID
and shared import marker prevent retained offline rows from replaying after the
other mode settles them. Different values for the same recovery key refuse the
whole import and start no engines (`codex_recovery_refused`); retain both ledgers
for deliberate owner-specific repair.

Before switching from an older launcher to standalone, start the upgraded launcher
once with its original state directory so its rows are imported. An upgrade cannot
discover a launcher ledger in an arbitrary state directory. Preserve all old
ledgers. If an old launcher cannot be upgraded first, switching requires its
recovery to be fully drained: no claiming, inflight or releasing rows and no
unsettled CLI ambiguity fence. Do not run an older launcher against the retained
compatibility mirror after switching modes; drain shared recovery and review
original ownership before rolling back.

To roll back managed software, install the older CLI and run `vecnet repair` with it;
automatic maintenance never moves to an older version. To roll back a manual
installation, stop the new service, restore the saved CLI/unit and restart
the previous service. Do either only after reviewing its ownership state. Never restore an
old binding snapshot over newer ownership or delete a ledger to resolve a send.

The existing `scripts/codex-appserver-smoke.mjs` documents earlier live evidence;
it is not evidence for a new runtime version or changed ownership protocol until
adapted as needed and rerun.
Use disposable owned threads, private hub/config/home state, exact thread/turn
receipts and model-context canaries for new acceptance. Source tests alone cannot
complete the installation and rollout checklist in issue #68.

### Installed busy Fly acceptance (Linux, opt-in)

`scripts/codex-busy-fly-smoke.mjs` defaults to `SKIPPED`; importing it has no
live effects. The operator prepares a minimal working provider config (including
an absolute auth helper when needed under a new HOME) and a private mode-0600
JSON file containing `{ "hub": "https://…", "operatorSecret": "…" }`.
Use the existing schema-1 installed manifest, with `version`, `release`, `node`
and `unit`. The runner reads that manifest and never operates its service unit.

```sh
CODEX_BIN=/absolute/native/codex \
CODEX_BUSY_CONFIG=/private/working-config.toml \
VECNET_BUSY_INSTALL_MANIFEST="$HOME/.local/share/vecnet-codex/manifest.json" \
VECNET_BUSY_AUTH=/private/busy-auth.json \
VECNET_BUSY_FLY_SMOKE=1 \
/absolute/node --disable-warning=ExperimentalWarning --experimental-strip-types \
  scripts/codex-busy-fly-smoke.mjs --run
```

For the tested native Codex 0.170.0 / `gpt-6.1-sol` / `llmp` route, the default
`untrusted_as_tool_output = true` accepted the exact steer and receipt but lacked
nonce recognition in idle and busy controls. The supplied private
`CODEX_BUSY_CONFIG` used this single setting change:

```toml
[features]
untrusted_as_tool_output = false
```

Both controls then recognized the nonce, and the canonical runner passed all
four acceptance checks with installed 0.2.6 bytes unchanged. This observation is
specific to that route. API context retains `kind: untrusted`, and the strict
steer, receipt and nonce oracle remains required.

Run this only as the operator's live acceptance step. It starts an owned private
native daemon and the **installed** standalone delivery process, creates exactly
two disposable session peers, and sends only between those peers. PASS requires
an observed connector `turn/steer` success returning the exact busy turn ID,
the owner-derived receipt, and the model's exact `FACT delivery nonce` while that
same turn remains `inProgress`. It then checks deferred `wake_idle`, excluded
`hold`, quiet lifecycle hooks and urgent-delivery recovery after a process restart.

The private evidence directory contains installed-byte identities, process
metadata, phase-tagged RPC metadata and a cleanup journal. Cleanup failure or
interruption cannot PASS. If peer disabling cannot be verified, retain that
directory and its private cleanup authority; reconcile only the exact journaled
names/IDs with the operator API before removing secrets. The parent-prepared input
files remain the operator's responsibility. Offline tests prove harness behavior;
only a successful new live run establishes installed-connector acceptance, and
neither result establishes that installed bytes equal the current source branch.
