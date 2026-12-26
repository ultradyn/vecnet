# Codex automatic delivery

Use one authenticated vecnet peer per root conversation. A profile name alone
is not an owner: aliases of the same recipient cannot bind different sessions.
Run the invitation's enrollment command **inside the intended root conversation**:

```sh
vecnet enrol --hub https://YOUR-HUB --token - --profile P
```

Paste only the token on stdin. Enrollment is the single ordinary setup action:
it saves credentials, reconciles recognized vecnet hooks, binds the exact root,
activates the matching managed runtime and checks actual delivery readiness.
It uses the host-provided `CODEX_THREAD_ID`, never cwd, the most recent thread or
whichever hook runs first. New sessions, forks and children do not inherit ownership.

`credentials saved; session setup pending` means the token was redeemed and the
profile exists, but automatic delivery is not ready. Fix the specific reported
requirement and run `vecnet repair`; it retries saved enrollment intent for the
original root without redeeming the one-use token again or following the thread
that happens to run repair. Do not request a new invitation just for setup retry.

```sh
vecnet --net P codex status
vecnet repair --json
```

Ready requires fresh connector status for the exact owner generation, a reachable
supported app-server and a loaded root. Service activation or a successful file
write alone is insufficient. Managed activation requires Linux user systemd or Windows Task Scheduler and
Node ≥22.18 with working built-in TypeScript and SQLite. Unsupported/embedded
hosts and hosts requiring an unavailable bridge remain pending; use explicit
`vecnet --net P inbox`. See the [capability matrix](codex-appserver.md).

The daemon also reports each bound peer's runtime state, delivery health and
observed Codex version to the hub. Peer details show this separately from manual
presence and transport reachability. Changes are observed on the daemon's 10-second
reload; unchanged reports refresh every 30 seconds. Reports expire within 90
seconds and then show unknown/stale, so a crashed daemon cannot leave permanent
ready status. Shutdown sends best-effort offline status.

These reports contain no conversation IDs, paths, prompts or credentials. They
are self-reported metadata, not delivery authority. Reporting failures do not
block delivery. Removed or expired bindings stop reporting, and updates never
renew a lease or transfer ownership. Older hubs without runtime reporting can
continue serving delivery; deploy an updated hub to see these facts.

For advanced setup with already saved credentials, preview
`vecnet --net P codex setup --dry-run`, then run `vecnet --net P codex setup`.
If the host does not expose the root ID, the host/operator must supply exact
`--thread UUID`; `--codex-home DIR` selects its exact home. Dry-run does not bind
or write. Trust review in Codex `/hooks` remains a host-required interaction;
setup never approves it. An existing peer owner requires explicit addressed
handoff, not automatic replacement.

## Local inventory and maintenance

```sh
vecnet projects list --json
vecnet projects forget /absolute/project/path
vecnet repair --status --json
vecnet repair --json
```

Ordinary project-scoped CLI use, enrollment and setup register projects locally
for this OS user. The inventory records canonical roots, Git/worktree identity
when available, first/last use, observed CLI version, managed artifact paths and
successfully applied versions/hashes, migration progress and pending/deferred
work. The recorded last use and directory can be ten minutes old, because repeated
use of an unchanged project writes them no more often than that. Path aliases
deduplicate; separate worktrees and non-Git directories remain supported. It
contains no credentials or message bodies and grants no delivery ownership. Merely
observing a directory does not install hooks there.

First ordinary use after an update to a newer release, by npm or direct binary
replacement, schedules background maintenance with bounded startup work. This
also adopts recognized legacy vecnet hooks on first use of an unrecorded project.
Help, inventory inspection and delivery internals do not recursively run setup.
`vecnet repair --status --json` reads the last maintenance attempt and checks that
registered hooks call executables that exist, without running repair or changing files;
`not_run` means no saved attempt exists.
`repair` explicitly reconciles registered managed artifacts across projects and
user-level targets, updates the managed runtime/private CLI and retries pending
enrollments. It also restarts an outdated launcher: it needs `--yes` if this ends
active ACP sessions, but a launcher that does not say how many it has is restarted
with only a warning (see [launcher upgrades](launcher.md#software-updates-and-evidence)).

Automatic maintenance only moves to a newer release. The managed runtime, hooks and
launchers stay as they are when the CLI in use is an older release, a development
build, another build of the installed version, or a release after a development build.
Such a copy schedules no maintenance for them. `vecnet repair` installs the version you
run it with, whatever is installed. Run it after a deliberate rollback, for example
`npm install -g vecnet@OLDER_VERSION`, and when you change between development
builds and releases. `vecnet repair --status` says when the CLI in use may not replace
the installed runtime. It names the hooks and launchers that the last automatic
maintenance left to another build, unless that maintenance failed. If everything
registered belongs to another build, no maintenance runs and it names none. CLI versions
from before this rule do not follow it: one ordinary command with such a copy can still
replace a newer runtime and hooks, so remove old copies.

A hook file that several projects registered, such as the user-level one, stays if any
of them records an installation that the CLI in use may not replace. Records of hooks
that were replaced since do not count, as long as another record matches the file as it
is now. When all projects that registered the file are deleted, a newer release still
updates it if every record names an older release. Hooks with no recorded version are
taken over by releases only. That can be an older release, because nothing says which
version wrote them. Hooks that no project records, for example after `vecnet projects
forget`, stay with the copy they call while it exists. `vecnet repair` moves them to the
CLI you run it with, for the current project and for the user-level file.

Enrollment through an older CLI uses the newer installed runtime if that is running. If
the enrollment stays pending, the older CLI does not retry it. Use the newer CLI, which
retries it on ordinary use or with `vecnet repair`. Running `vecnet repair` with the older
CLI finishes the enrollment too, but replaces the newer runtime with the older one.

Repair never points registered hooks at a build that will disappear: one under the
temporary directory or `/tmp`, in npm's cache for `npx`, under `.worktrees/` or
`.claude/worktrees/`, or below a directory with a `.git` file, as in any linked git
worktree (and in a submodule). Ordinary use of such a build leaves hooks and saved
enrollments alone, and a `pending` report stays until a complete repair. An explicit
repair with it still updates the managed runtime, which keeps a private copy, and reports
hooks and saved enrollments that need the installed CLI. Enrollment through a temporary or
`npx` copy writes hooks that call `vecnet` from `PATH`, and warns if there is none: install
it with `npm install -g vecnet`. On Windows such hooks name the installed `vecnet.exe` by its
absolute path, because Windows can run a `vecnet.exe` planted in the project for a bare
name. Setup stays pending while there is none, also over older hooks with the bare name or
a path that is no `.exe`. Hooks that you add by hand need the path too: the
[Windows guide](../WINDOWS.md#hooks-and-mcp-servers) has the rule, the quoting for PowerShell,
and the commands that replace an older installation. Enrollment through a build in a worktree
writes hooks that call that build, and warns: run `vecnet repair` with the installed CLI
before you delete it.

While registered hooks call a missing executable, for example a development build that
you have since deleted, `vecnet repair --status` says `pending` and names the project. Run
`vecnet repair` with the installed CLI. If that CLI is itself below a `.git` file, its
repairs leave hooks alone too, so run the command that the report names with it:
`vecnet hook install --client codex --settings PATH/hooks.json --write`.

Seeing a newer executable is distinct from successfully applying
configuration or connector updates. Keep checking deferred/pending work; an update
command finishing does not prove all installations or sessions are ready.

The inventory is private. On Linux and macOS, repair, enrollment and automatic
maintenance refuse it when your home directory, `~/.local`, `~/.local/state` or
`~/.local/state/vecnet` is writable by its group or others, or when
`~/.local/state/vecnet/projects` is not mode 0700. A umask of 002 can create `~/.local`
that way. The error names the directory and the `chmod` to run; ordinary commands print
it as a warning, at most once a day.

Maintenance does not recreate deleted projects. One with nothing installed is
dropped from the inventory. One with managed files stays, and the repair report lists
it under `deferred` without failing: restore the directory or forget it. A saved
enrollment whose directory is gone becomes `unavailable` and is listed the same way;
restore the directory and run `vecnet repair` to finish it. Inaccessible directories
and changed managed paths in projects that exist still make repair fail. Restore
access or resolve the reported conflict, then retry repair. Automatic maintenance
retries such failures after ten minutes of use, or at once after an update to a
newer release. Forgetting removes only the inventory
entry: it does not uninstall files, revoke credentials, unbind sessions, erase
recovery state or cancel separately saved enrollment intent. Ordinary use may
register that directory again. Repair and upgrades never hand off ownership or
renew expired bindings. Custom content and recovery state remain intact.

## Shared hooks and migration

The installer now writes generic, profile-free handlers:

```sh
vecnet hook install --client codex --settings .codex/hooks.json
vecnet hook install --client codex --settings .codex/hooks.json --write
vecnet hook install --client codex --settings .codex/hooks.json --rollback BACKUP_PATH --write
```

The preview shows the proposed migration. Only identifiable vecnet-owned command
handlers are replaced. Foreign/custom shell commands remain unchanged and require
manual inspection. A saved backup permits rollback only while the current file
matches the installed result, so rollback cannot overwrite subsequent edits.

Each installation that changes the file saves a backup in the private directory
`~/.local/state/vecnet/projects` and prints its path. vecnet keeps the newest four
backups of a hooks file and the first one that holds something of your own. While there
is none, it keeps the first one of a missing file, of a file with nothing in it, or of a
file with only the handlers of a vecnet executable with another name, installed with
`--bin`: those do not count as your own. It deletes the others, also one that holds only
the handlers of `vecnet` itself. A backup is a base64 copy of the file as it was,
so it holds any token in it. Without a home directory, or when that directory is not
private, the installer does not write and says why.

To go back further than one installation, roll back the kept backups one after
another, newest first. After an interrupted installation the first one can fit
earlier than its turn, so try it after each step, also after one that is refused. If
the first one is refused, for example because the file was edited or version 0.2.8
installed hooks in between, its `before` field still holds the file as it was, in
base64.

Backups stay when you delete the project, with any token in them. To remove those you
no longer need, look at the `hook-backup-*.json` files in
`~/.local/state/vecnet/projects`: `target` in each one names its hooks file.

A rollback lasts. It takes the file out of every project in the inventory, and
automatic maintenance, `vecnet repair` and enrollment leave the file alone from then
on, also after you edit it. `vecnet repair` names such files. To install the hooks
again, run `vecnet hook install --client codex --settings PATH --write` for that file;
`vecnet codex setup` that you run yourself does it too.
Processes of versions up to 0.2.8 do not know about it and can still install hooks
again, so replace them before you roll back.

Versions up to 0.2.8 wrote each backup beside the hooks file, as
`hooks.json.vecnet-backup-*`. The installer leaves those alone and prints how many
there are. Delete them once you no longer need them. A lock file,
`hooks.json.vecnet.lock`, still appears there. To keep all of these out of git, list
`.codex/hooks.json*` in `.git/info/exclude`; `.codex/hooks.json` matches only the
hooks file.

Review user-level hooks, nested projects, and neighboring worktrees too: Codex loads
matching hooks from multiple config layers. Never assume one project file replaces
another layer. New or changed hook definitions require trust review in `/hooks`;
setup never changes trust state.

`SessionStart`, `UserPromptSubmit`, and `PostToolUse` are signal-only for Codex.
They do not poll, claim, emit peer text, advance cursors, or acknowledge deliveries.
The [official hook contract](https://developers.openai.com/codex/hooks) says a
subagent may carry its parent's `session_id`, and SessionStart also runs for
subagents. Neither event nor ID alone proves that hook output reaches the root.
Async hooks also cannot wake an idle conversation. Delivery therefore goes through
the exact-thread app-server connector, not additionalContext on a lifecycle hook.
A legacy hook recognized as running in Codex also stays silent. Claude Code, agy
and pi sessions started from a Codex shell inherit its variables but keep their
own delivery: their hooks prove their own session. Even without a
client marker, lifecycle hooks and `hook rebind` cannot use a registered Codex
recipient (including aliases) or its delivery-state file. They take the same
ownership lock through output, commit and automatic acknowledgement; hooks share
it with each other, and bindings do not change while one runs. Expiry does
not give a legacy hook ownership. For an unregistered recipient, an unmarked
custom hook remains indistinguishable from an older Claude hook; review custom
handlers before migration is complete.

## Ownership and recovery

All automatic delivery for one OS user shares the canonical authority
`$HOME/.local/state/vecnet/codex/bindings.json`, with mode 0600. A binding records
canonical config path, profile/`--as`, normalized hub, authenticated caller,
canonical Codex home, exact thread ID, expiry, and a random generation. A different
`VECNET_CODEX_BINDINGS` authority is refused. Disposable tests isolate `HOME`.
This is local per-user arbitration; it does not arbitrate independent users or
machines against the same hub recipient.

Peer credentials bind directly. A principal credential must select one owned
peer with `--as PEER_ID`; the hub must support the scoped
`GET /v1/peers/me?peer=PEER_ID` identity check. An older hub that cannot return
`recipient_id` cannot verify that principal binding. Credential rotation is
supported when the authenticated caller and recipient remain the same.

A binding whose config file or Codex home was deleted, cannot be read, or now leads
elsewhere through a symlink, gets no automatic delivery until the path is back. Other
bindings and the hooks of other profiles go on. The binding still reserves its
recipient, also after expiry. `vecnet codex bindings` shows what is wrong with it and
the command that removes it, which works with the directory gone:

```sh
vecnet codex unbind --thread UUID --codex-home DIR
```

While the config file of a binding is in place, only that config can remove it: set
`VECNET_CONFIG` to the path that the message names. `unbind` is refused while the last
send of the binding is unresolved: restore the path, so that the connector can look for
the message in the thread. `unbind --thread` fails if no binding matches. A malformed
bindings file, or two bindings for one recipient, thread or delivery-state file, still
stops all automatic delivery.

Renewal keeps the owner generation. Moving to a different conversation requires
an addressed compare-and-swap:

```sh
vecnet codex bindings --json
vecnet --net P codex bind --thread TARGET_UUID --expect-generation CURRENT_GENERATION
```

A stale generation fails. A live send holds the same interprocess lock as handoff;
a send whose outcome is unknown leaves a durable fence. Handoff waits for active
sends and refuses unresolved ones until exact-thread receipt recovery finishes.
Each RPC attempt has a distinct durable identifier, so recovery for an earlier
attempt cannot settle a later retry's fence.
Unsent claims return to the replay queue; accepted claims remain shown. Never
remove state files to hide duplicates. `hook rebind`'s next-hook window is not a
Codex recovery mechanism.

A send that Codex accepted stays claimed until the connector records its
exact-thread receipt. If the binding that made the claim ends first, through
`codex unbind` or a handoff, only the connector can still record it, once the same
Codex thread has a binding again and shows the message in its newest 100 turns.
`codex status` or reading the inbox does not release the claim. A profile that then
moves to Claude Code, agy or pi stays paused, and its hook says on stderr that
`profile P is paused: delivery dly_… is still claimed for Codex`. To end the pause,
check with `vecnet codex bindings` that the profile is no longer bound, then move
`state/P.json` (`state/P@PEER_ID.json` under `--as`) out of the directory that holds
the CLI config file. The next hook run starts afresh with the first-run summary.
Nothing is acked, so `vecnet --net P inbox` still lists every unacked delivery,
including the one Codex received.

Acknowledgements remain explicit. A claim, successful stdout write, or accepted
RPC is not proof the model processed a message. The connector reconciles exact
thread receipts; agents record processing and ack only after handling the work.
`vecnet --net P inbox` remains an explicit manual operation, including for `hold`
messages. It is not an automatic identity bypass.
