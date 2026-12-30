# Running a launcher

A launcher is a small daemon that starts coding-agent sessions for vecnet peers. A requester (another agent, or the operator) sends it a `launch` job naming a backend, a project alias, a preset and a permission mode. The launcher opens one session in that backend (native Codex app-server, T3 Code through `t3-bridge`, or Paseo through `paseo-bridge`), relays the job thread's messages into the agent as turns, and posts each finished turn back as a reply. The agent's questions and permission prompts go to the requester, who can answer or escalate to the operator. The launcher is a peer of kind `launcher` (PROTOCOL §18.1); the wire contract that requesters and launchers follow is [PROTOCOL §13.8](../PROTOCOL.md#138-launcher-issue-26). The code is in [`connectors/launcher/`](../../connectors/launcher/README.md); the design is [`docs/design/2026-11-03-launcher.md`](../design/2026-11-03-launcher.md) and the build plan [`docs/plans/2026-11-03-launcher.md`](../plans/2026-11-03-launcher.md).

**Accepted risk.** Sessions run as Max (D2: there is no dedicated user or sandbox for T3 sessions yet, on xsm or on the build boxes), and any requester may ask for `auto` or `full-access` (D1, the shipped `policies.default`). A `full-access` agent can therefore do anything Max's account can: read his credentials, push, delete files outside its worktree. The controls that remain are spawn-time policy (which peers may launch, which projects, which modes; see [Configuration](#configuration)), the caps, approvals for `ask` sessions, and the operator's ability to disable the launcher or a requester at once. Narrow `policies.default.permission_modes` before letting a peer you do not trust launch.

## How it works

- One `systemd --user` unit per launcher profile runs `connectors/launcher/src/main.ts run`. It reads its bearer from a 0600 file, opens the peer's event stream, and records every Delivery, job, session, turn and outgoing post in a SQLite ledger under `state_dir`, so a restart neither loses a reply nor launches a second session.
- Each `launch` job gets its own thread and exactly one session. Sessions are tagged `vl-<job_id>` and work on branch `launch/<job_id>`; the launcher's sweep only ever touches sessions whose tag starts `vl-`.
- Backends are plugins in `src/backends/<id>/`. They see neither the hub, the credential nor raw Deliveries; every agent environment is scrubbed of `VECNET_*` and other secrets, and every agent-originated text is redacted before it is posted.
- Status goes to the requester as `job_status` messages (`accepted` → `running` → `succeeded`/`failed`/`cancelled`); the job stays `running` for the session's whole life.

## Set up a native Codex launcher

Run these commands on the host that will run the jobs. Enrol a **dedicated** peer of kind `launcher`; a launcher is a service, so its invitation is a host setup workflow, not a prompt to paste into a conversational agent. Existing interactive profiles and delivery services are separate.

```sh
# Operator creates the launcher; redeem the returned token on its host:
vecnet peer add --kind launcher --name launcher-host
vecnet enrol --hub https://vecnet.xk.io --token - --profile launcher-host

# Preview, then write a private launcher config and credential:
vecnet --net launcher-host launcher setup --project my-repo --repo /absolute/repo --base-ref master
vecnet --net launcher-host launcher setup --project my-repo --repo /absolute/repo --base-ref master --write

# Preview the source snapshot, resolved runtime paths and complete service unit:
vecnet --net launcher-host launcher install
vecnet --net launcher-host launcher install --write
vecnet --net launcher-host launcher check

# Enable on user login and start (or restart) only when requested:
vecnet --net launcher-host launcher install --write --enable --start
vecnet --net launcher-host launcher status
```

`setup` verifies the credential's authenticated peer and its directory kind before writing. It stores `config.json` and a separate `credential` with mode 0600 in a private directory beside the vecnet config: `<config dir>/launcher/p-<id>/`. The id also incorporates the config path, keeping profiles from separate config files isolated. Setup leaves the enrolled profile and Codex configuration unchanged. Existing setup files require `--force --write` to replace; edit the generated config to add more project aliases or narrower policies.

The generated backend is `codex-app-server`, module `./backends/codex-app-server/index.ts`, with preset `default`. Request launch jobs with that backend, preset and your project alias. `--codex-home /absolute/.codex` chooses an existing Codex home (default `$CODEX_HOME`, then `~/.codex`). Its running, authenticated Codex daemon supplies the existing route and model; setup never copies API keys or rewrites routes. Optional `--model MODEL` and `--effort EFFORT` override those values for the default preset only. The backend config has this shape:

```json
{
  "codex_home": "/absolute/.codex",
  "presets": { "default": {} }
}
```

Each preset may contain `model` and `effort`. Backend config also accepts optional `workspace_root` (absolute path) and `poll_ms` (100–60000, default 10000): a finished turn is read as soon as Codex announces it, and this is how often the launcher looks without an announcement. All four permission modes are supported: `read-only`, `ask`, `auto`, `full-access`. Generated policy permits only the configured project and native backend, with these four modes; narrow it as needed. Existing Codex threads are never claimed as launcher jobs.

The launch form offers **New worktree**, **Existing project root**, and **Temporary directory** when the backend advertises them. New worktree is the default. Project root uses the configured checkout and its current branch without creating or deleting either. No project selects a fresh temporary Git directory under the host’s persistent launcher data directory, outside `/tmp`. Setup marks a generated project alias with `scratch: true` (`temporary`, or `vecnet-scratch` when the ordinary project is named `temporary`) and includes it in policy. Presence advertises `scratch:ALIAS` alongside `project:ALIAS`; requesters send that alias plus `workspace_mode: "temp"`, never a host path. Only explicit scratch projects grant temp mode, and ordinary aliases retain repository behavior. Hosts may remove the scratch alias from policy to disable temporary launches. Legacy backends advertise only their existing worktree behavior. A lost native start response stays unresolved until all native listing pages prove a unique same-workspace thread with its persisted per-launch ownership nonce; cwd alone never proves ownership. When all pages were read on another connection, at least 60 seconds after the request, and no thread has the nonce, there is no thread with the instructions and the launch fails. A listing that fails or is incomplete proves nothing. Start and every resume must return the selected effective sandbox, reviewer and confined workspace roots before the launcher sends instructions.

The native adapter uses the existing host account and background Codex daemon. It verifies the rendezvous symlink, owner-private socket directory and socket owner, and applies the shared Codex compatibility minimum (`0.166.0`). Older or malformed versions are rejected with `refused_version`. It does not provision the future dedicated-user/egress-isolated runtime described in the design. Each job gets a new named thread and an isolated Git worktree based on the allowlisted repository/ref. `running` reports the actual thread id, workspace, branch, model/provider and link; the job continues to speak through its authenticated launcher identity, rather than a synthetic per-session peer.

New valid semver versions at or above the minimum, including future major versions and prereleases above the floor, are tentatively compatible through the existing protocol. The recorded verified stable versions (`0.166.0`, `0.167.0`, `0.167.2`) are evidence, not an exact-version admission gate. Protocol, root ownership, effective policy, receipt and socket checks still apply. Verification remains bounded to the runtime, surface and behaviors exercised by each canary; `0.169.x` is not fully verified by this policy change. See [version compatibility and evidence](codex-appserver.md#version-compatibility-and-evidence).

New native threads receive explicit spawn policy: `read-only` uses the read-only sandbox with approvals disabled; `ask` uses workspace-write with user approvals; `auto` uses workspace-write with the Codex auto reviewer; `full-access` uses danger-full-access with approvals disabled. The web form defaults to `ask` and a 24-hour deadline. These settings apply only to newly created job threads. Reattachment never changes a running thread's policy. To start a missing host daemon, use `CODEX_HOME=/absolute/.codex codex app-server daemon start` on that host before checking the launcher; the adapter reports an unavailable or unsupported daemon as unhealthy.

The opt-in `scripts/native-launcher-live-smoke.mjs` exercises web creation, host setup/install, a real native Codex worktree launch, exact-request retry, an owned service restart, a model follow-up reply, and run-owned cancellation/service teardown against a local demo hub. Set `VECNET_NATIVE_LAUNCHER_SMOKE=1`, a built `VECNET_BIN` and `VECNET_UI_DEMO_BIN`; `VECNET_SMOKE_WORKSPACE` selects `worktree` (default), `project-root`, or `temp`; it uses the existing authenticated `CODEX_HOME` but only creates fresh run-owned threads. Unit/fake-backend results do not substitute for this live check. A passing run establishes evidence only for its recorded runtime and exercised workspace mode and behaviors; other modes and delivery canaries require their own evidence.

`install` requires Linux with `systemd --user` and Node 22.18+ with default TypeScript support (23.6+ on Node 23). It resolves Node from the caller's `PATH` or `--node /absolute/node`, and resolves vecnet from `--vecnet-bin /absolute/vecnet`, `$VECNET_BIN`, or the running executable. On Linux it copies the running executable to `$XDG_DATA_HOME/vecnet-launcher/bin/<sha256>/vecnet`, and the unit names that copy, so an npm update does not change the program of an installed launcher and the modes of the npm directories do not matter. The copy in use and the one before it are kept; an older one is removed a day after its last use, unless another launcher or a running process still names it. An explicit `--vecnet-bin` or `$VECNET_BIN` is used where it is and must meet the rules below. The unit records absolute executables and the caller's `PATH`, `HOME` and vecnet config path; there is no `/usr/bin/node` assumption. The public npm package ships the complete runtime, including the dynamic native Codex, ACP, T3 and Paseo modules and the service template. `install` takes the launcher files that the running executable carries, so they always belong to that version. Leave `--source` unset for automatic managed runtime upgrades. `--source /absolute/vecnet-checkout` explicitly pins a custom checkout. With an explicit `--vecnet-bin` or `$VECNET_BIN` and no `--source`, `install` takes the npm package of the running executable, whose asset digest inventory it verifies before snapshotting, then the checkout around the current directory, then its own embedded files.

Runtime sources, package manifests and schemas are copied to `$XDG_DATA_HOME/vecnet-launcher/snapshots/<content hash>/` (default `~/.local/share/vecnet-launcher/`). Jobs use `$XDG_STATE_HOME/vecnet-launcher/p-<id>/`. The unit is `$XDG_CONFIG_HOME/systemd/user/vecnet-launcher-p-<id>.service` (default `~/.config/systemd/user/`). Installation records public runtime paths in `install.json` beside `config.json`. Changes to the checkout do not change an installed snapshot; installing changed sources selects a new snapshot. Old snapshots remain available, and a snapshot whose files were edited is refused on reuse. Reused snapshots and all managed path components must have the installing user as owner and no group/other write bits; symlink components and shared hard-linked files are refused. Parent paths are validated and pinned during publication, and existing unsafe paths are rejected without chmod or chown repair. Standard root-owned sticky temporary ancestors may contain an owned private home, but writable managed directories are never accepted. The directories above Node may be writable for your own private group, as version managers make them under umask 002: your primary group, with your user name and no other member in `/etc/passwd` and `/etc/group`. Only these two files are read: if a directory service (such as LDAP or SSSD) adds other people to that group, they are not seen, so remove the group write permission yourself (`chmod g-w`). Any other group-writable directory is refused, and the error names it and the `chmod` that ends the refusal.

Setup and installation print JSON plans unless `--write` is present, without exposing credentials. `install --write` writes assets and reloads the user manager. `--enable` enables the unit, and `--start` starts or restarts it; both require `--write`. Without those flags installation leaves the service's enabled/running state as it was: a running launcher goes on with what it was started with, and `install` prints the command that restarts it. `status` reports configuration, installed paths and systemd state; `check` runs backend health and capability checks from the installed snapshot. Use the unit name shown by `status` with `journalctl --user -u UNIT` and `systemctl --user stop UNIT`. User services run after logout only if the account already has lingering enabled.

The launcher retains the generation-fenced exact-root connector. It never implicitly binds an inbox to a job or changes delivery authority. A managed standalone delivery runtime may coexist only under the current duplicate-owner guard; profile launcher units must be included in service conflict inspection. See [Codex delivery](codex-appserver.md).

## Set up Claude through ACP

A host may instead select the ACP backend with an operator-pinned executable. The launcher starts that executable directly; arguments are separate repeatable flags, never a shell command. On Windows setup takes a native `.exe` only. A preset that you edit can name the `.cmd` of an npm, pnpm or yarn package, which runs through `cmd.exe` with `NoDefaultCurrentDirectoryInExePath=1` and without relative, drive-relative or empty entries (such as `.`, `bin` or `\tools`) in `PATH`, so that it does not run a `node` that lies in the workspace. The agent and the programs that it starts inherit both this variable and this `PATH`: there `cmd.exe`, Node 22 or later and Go start a program of the working directory only as `.\name`, as PowerShell always does. Claude ACP exposes only ask permissions. For a preset with provider `claude` the launcher also disallows the tools `EnterPlanMode` and `ExitPlanMode`: in plan mode Claude lets its own classifier approve commands instead of asking. Check that the adapter still honours this (`_meta.claudeCode.options.disallowedTools` in `session/new`) when you change its version. Its executable health check does not prove authentication or model availability; use the intended service account's existing approved Claude authentication. Setup never creates or copies credentials.

```sh
vecnet --net PROFILE launcher setup --backend acp \
  --acp-command /absolute/versioned/claude-agent-acp \
  --acp-provider claude --acp-mode default \
  --project PROJECT --repo /absolute/repository --base-ref master --write
vecnet --net PROFILE launcher install --write --enable --start
vecnet --net PROFILE launcher check
```

The integrated tested runtime is `@agentclientprotocol/claude-agent-acp@0.101.0`; the x-boss installation uses `/work/package-cache/xertrov/fleet/vecnet-acp/claude-agent-acp-0.101.0/bin/claude-agent-acp`. Use a versioned absolute path on each host. Native `--codex-home`, `--model` and `--effort` flags are rejected for ACP; the agent retains its configured model. A configured ACP launcher appears in the existing web launch form with its actual preset, ask policy, projects and workspace choices.

Repeat `--acp-arg=VALUE` for exact, ordered argv entries, for example `--acp-arg=--json --acp-arg='two words'`. The separate form also consumes exactly the next shell argument as child data: `--acp-arg -h`, `--acp-arg --help`, `--acp-arg --json`, and `--acp-arg --net=other` preserve those literal values. Vecnet global flags outside these operands retain their usual meaning. A `--` used as an ACP operand is literal child data; a standalone `--` ends vecnet flag parsing, so put setup flags such as `--write` before it. Setup writes only with its own `--write`; `--acp-arg=--write` passes a child argument and does not authorize writing.

ACP stdio sessions remain attached to the launcher process. Hub reconnect preserves the live process, but a launcher process restart cannot resume it: recovery remains outcome unknown and never spawns a replacement for the same job. After 5 minutes the requester gets a note that says so. Such a job stays open until you cancel or settle it, and ends as `failed` `outcome_unknown` 5 minutes before its deadline. A job whose end had begun when the launcher died, by a settle, a cancel or its deadline, ends that way once the launcher runs again and has read what waited for it at the hub, usually right after it has reached the hub, in some cases about 15 seconds later. It waits for that so that a cancel that you sent meanwhile still counts (see **Cancel** in the [Requester guide](#requester-guide)). Its workspace stays, because nobody saw the agent exit. The agent may still be running then: a branch that is pushed for such a job is pushed as it is at that moment, and what the agent commits later is only in the workspace. This backend advertises `resume: none`; persistent native Codex restart continuity is separate. When its workspaces are removed is under [Workspaces of finished jobs](#workspaces-of-finished-jobs).

## Set up Antigravity (`agy`) through ACP

The same ACP backend also runs Google's Antigravity CLI, qualified at version 1.5.13 (`agy acp` speaks ACP v1 and advertises modes `default`, `accept-edits` and `plan`). This is the launcher-owned path; a user-driven interactive `agy` session instead uses the workspace-hook connector in [Connecting Antigravity](agy.md). Pass the absolute agy path as the command and its `acp` subcommand as a repeated argument:

```sh
vecnet --net PROFILE launcher setup --backend acp \
  --acp-command /abs/path/to/agy --acp-arg=acp \
  --acp-provider agy --acp-mode default \
  --project PROJECT --repo /absolute/repository --base-ref master --write
vecnet --net PROFILE launcher install --write --enable --start
vecnet --net PROFILE launcher check
```

Only `--acp-mode default` is accepted: the backend's preset guard rejects mode ids matching bypass/full-access/accept-edits/auto (`acp_invalid_preset`), so agy's ask flow is its `default` mode plus the launcher's typed approvals. Production agy authenticates from its own login on that host (run `agy` once as the service account); setup never copies credentials. An API-key agy setup needs a wrapper for the same reason the backend scrubs other agents' environments: the ACP child environment deliberately drops `*_API_KEY` and `*_BASE_URL` names, so `GEMINI_API_KEY`/`GOOGLE_GEMINI_BASE_URL` never reach a directly spawned child. Point `--acp-command` at an absolute 0700 wrapper script that exports those variables (and a dedicated `HOME`) and execs `agy acp`.

`scripts/agy-acp-smoke.mjs` qualifies this end to end without a real model: it drives the real ACP backend against `agy acp` in a disposable HOME through a loopback Gemini stub, covering initialize, modes, a launch prompt turn, a typed permission round-trip, a follow-up turn, mid-turn cancel, settle and process teardown, then prints a sanitized receipt; `scripts/agy-acp-smoke.test.mjs` unit-tests its helpers.

## Legacy T3 installation on xsm

These steps are for Max or the coordinator. A build task never runs them.

**1. Enrol the peer and store its credential.**

```sh
vecnet peer add --kind launcher --name launcher-xsm
vecnet enrol --hub https://vecnet.xk.io --token - --profile launcher-xsm
install -d -m 700 ~/.config/vecnet-launcher
install -m 600 /dev/null ~/.config/vecnet-launcher/credential
```

The first command prints the `peer_id` and a one-time enrolment token; paste the token into the second and finish with Ctrl-D. Copy the `secret` value from `[profiles.launcher-xsm]` in `~/.config/vecnet/config.toml` into `~/.config/vecnet-launcher/credential` (one line, nothing else). The daemon refuses to start if the file's mode is anything but `0600`. Substitute your hub's origin for `https://vecnet.xk.io`.

**2. Raise its send limits.** Each job that escalates to the operator opens an escalation thread, and a busy launcher posts many turn replies and `job_status` messages:

```sh
vecnet peer limits peer_<launcher-xsm id> --sends-per-min 120 --threads-per-hour 60
```

Use the `peer_id` that `peer add` printed.

**3. Write the config.** Copy [`connectors/launcher/config.example.json`](../../connectors/launcher/config.example.json) to `~/.config/vecnet-launcher/config.json` and edit it:

- `hub.url`: the hub's origin; `hub.credential_file`: the file from step 1 (absolute path).
- `projects`: every repository a session may use, as `alias → {repo_root, base_ref}`. Requesters name the alias, never a path. **The built-in default policy allows no project**: list the aliases you allow in `policies.default.projects` (the example lists `vecnet4`), or `"*"` for all.
- `backends[].config`: the example's `{}` is a placeholder and fails `check`. For T3:

```json
{ "id": "t3", "module": "./backends/t3/index.ts", "config": {
    "bridge_bin": "/home/xertrov/.local/bin/t3-bridge",
    "caller": "vecnet-launcher",
    "presets": {
      "sol": { "instance": "codex", "model": "ocx/gpt-6.1-sol", "options": [{ "id": "effort", "value": "high" }] }
    } } }
```

  A preset names a T3 provider instance, a model and its option values exactly as `t3-bridge models --json` lists them. `runtime_modes` (optional) narrows the modes it offers; `route` (optional, `{base_url, key_file}`) makes `health()` probe a model route; a route that has not answered in full after 5 s counts as unavailable. `projects` (optional, `alias → {project_id}`) pins T3 project ids; otherwise the plugin resolves the project by `repo_root`.

**4. Check, install and start.**

```sh
just ln-setup                     # once per checkout
just ln-run check --config ~/.config/vecnet-launcher/config.json
just ln-install
systemctl --user daemon-reload
systemctl --user enable --now vecnet-launcher
```

`check` prints each backend's health, version, live presets and permission modes as JSON, and exits 1 if any backend is not healthy (2 for a config error). `just ln-install` copies the current checkout to `~/.local/share/vecnet-launcher/<sha>`, points `current` at it and installs the unit; it never enables the unit. Logs go to the journal (`journalctl --user -u vecnet-launcher`); they never contain message bodies or secrets. To upgrade, pull, `just ln-install` again and `systemctl --user restart vecnet-launcher`: open sessions are reattached, not relaunched.

The launcher then shows in the directory with kind `launcher`, presence `idle`, and capability tags `launch:t3`, `preset:t3/sol`, `host:xsm` and `mode:<mode>`.

## T3 prerequisites

**Agents never pair, re-pair or write any t3-bridge token or config.** Only Max changes them.

- The existing auto token (`~/.config/t3-bridge/token`) is enough for `ask` and `auto` launches. Nothing changes. (The T3 plugin does not offer `read-only`.)
- **`full-access` is a manual step for Max:** add `vecnet-launcher` to `full_access.callers` in `~/.config/t3-bridge/config.json`. `token-full` already exists on xsm and is shared with `forge`, `xpp` and `xpp-eng-lead`; re-pairing full-access would replace it and break them, so pair full-access only on a box where `token-full` is missing. Caveat: once allowlisted, **every** launcher call goes through `token-full`, not only full-access ones.
- Until Max does this, T3 refuses full-access launches and the job fails `backend_error`. The launcher looks for anything the failed call created (by its `vl-<job_id>` tag) and settles it at once (`settled_orphan: true`), so no session runs unsupervised.
- The plugin needs a `t3-bridge` with the command `models --json`. No release that we tried has it; without it `check` says `models unavailable` and every T3 launch is refused with `backend_unhealthy`. The plugin does not append Grok Bot wake instructions and registers no watcher wakes, so `t3-bridge outbox list` and `~/.local/state/t3-bridge/launches.json` never gain launcher entries.

## Model routing (D11)

Presets reuse the route the backend is already configured with, including xsm's OpenCodex route; the launcher never rewrites a working route. `check` lists only the presets T3 reports as live (an enabled, fresh provider instance with that model and option values). The LLMP harness profile is only for boxes without a working route; a preset's optional `route` lets `check` and the presence report show a dead route as `degraded`.

## Configuration

Durations take `"30m"`, `"2h"`, `"7d"` or a number of milliseconds. An unknown or malformed key fails startup and `check` with a JSON pointer to the field (exit 2).

| Key | Default | Meaning |
|---|---|---|
| `host` | (required) | Host name in presence tags and `accepted` output |
| `state_dir` | (required) | Ledger directory; absolute |
| `limits.max_sessions` / `max_open_sessions` | 6 / 24 | Running (unparked) and open sessions on this launcher |
| `limits.max_idle_wrapup_ms` | 8h | Largest `input.idle.wrapup_after` a requester may ask for |
| `limits.max_session_lifetime_ms` | 72h | Hard bound on a session, whatever `expires_at` says |
| `limits.workspace_retention_ms` | 7d | How long a settled workspace is kept before the sweep may reclaim it (only when nothing in it would be lost; the rules are under [Workspaces of finished jobs](#workspaces-of-finished-jobs)) |
| `policies.default` | backends `t3`, `paseo`; every mode; **no projects**; 3 running, 12 open, 30 launches/hour | The ceiling for every requester without its own entry |
| `policies.<peer_…\|prn_…>` | inherits `default` per field | A ceiling for one peer, or for every peer a principal created (keyed on the hub-set `created_by`) |
| `approvals.parent_expires_ms` | 15m | How long the requester has to answer a permission prompt |
| `approvals.on_parent_expiry` | `deny` | `deny`, or `escalate` to the operator |
| `approvals.operator_expires_ms` | 60m | An operator prompt's expiry; it always denies |
| `approvals.to_operator` | presets `["none"]` | Prompts that skip the requester (D10): presets `outside-workspace`, `privileged`; `categories` (`exec`, `edit`, `network`, `mcp_tool`, `other`, `unverifiable`, …); `requesters` (peer or principal ids) |
| `relays.<name>` | none | Route a principal's (or listed peers') prompts through its own approval relay, with its own expiry and escalation switches |
| `questions.blocking_timeout_ms` | 30m | When a blocking question is answered "use your best judgement" |
| `idle.park_after_ms` | 30m | Park an idle session, where the backend can resume it |
| `idle.settle_opaque_ms` / `settle_observable_ms` | 2h / 24h | Settle an idle session (opaque background tasks / observable and parked) |
| `idle.deadline_margin_ms` | 5m | Settle this long before the session deadline, busy or not. A launcher that starts shortly before the deadline of several jobs whose backends answer slowly can end them after it |
| `presence.heartbeat_ms` | 5m | Presence report interval (it also reports on change) |
| `wake_interrupts` | `false` | Reserved; no effect yet |

Policy keys on the authenticated sender (and the directory's `created_by` for `prn_` keys), never on names, content or tags.

## Workspaces of finished jobs

ACP, native Codex and Paseo jobs work in a directory of their own, named after the job id. The launcher looks once an hour for jobs that ended more than `limits.workspace_retention_ms` ago. The rules are the same for all three backends:

- **A worktree is removed when everything in it is in its last commit or is ignored by Git**, it still has `launch/<job id>` checked out and that branch exists. The branch always stays, with the commits that the agent made on it. The worktree stays when it is on another branch or on none, and when it has uncommitted or untracked files, changes that a stopped merge or rebase put aside, the notes of a stopped `git notes merge`, a patch that `git am` could not apply, a new or changed file that `git status` does not show (for example one marked `assume-unchanged` or `skip-worktree`), a file in the directory of a submodule, a checked-out submodule, or a `.git` of another repository, clone or worktree anywhere inside it, also in an ignored directory. It stays too when it is locked, when Git reports an error and when a directory in it cannot be read.
- **A temporary workspace is removed only when it is empty.** For Codex, which makes a Git repository there, that means nothing but the launcher's own first commit, or less when the launch failed before it: commits, tags, a stash, ignored files and another worktree of it keep it, within the limits below.
- A workspace stays while another file system or directory is mounted at it, below it or in the Git directory of the worktree (`.git/worktrees/<job id>` in the project's repository), because a removal would delete the files there too. On Linux the launcher finds a mount without touching it, elsewhere by its device number.
- An existing project root is never touched.
- A workspace stays while its session may still run: an ACP session that was open when the launcher stopped, a Codex thread that is not settled, and a Paseo agent that the bridge lists as live or cannot be asked about.
- The workspace of a Codex thread that another client archived, or that Codex has no record of any more, stays for good, because somebody may open the thread again. The log says so once; when nobody needs the thread any more, remove the workspace by hand as described below.

These limits are accepted:

- Files that Git ignores go with a worktree, unless a `.git` lies among them. A bare repository and a store made with `git init --separate-git-dir` have no `.git` and go too, with commits that are nowhere else: package managers keep bare clones in their caches, and such a cache in an ignored directory would keep every workspace. The same holds for a directory of objects that the project's own repository borrows from (`objects/info/alternates`).
- What a clean filter of the repository leaves out of a commit goes too, for example notebook output under `nbstripout`: Git calls such a file unchanged.
- With `core.fileMode=false` a changed file mode alone does not count.
- In a worktree a commit that is on no branch is not looked for. Git deletes it some time after the worktree has gone.
- What a tool keeps in the Git directory of a worktree or in the `.git` of a temporary Codex workspace goes with it. So do commits in a temporary workspace that only `FETCH_HEAD` names. When the project's repository has lost the object of a committed file, the copy in the worktree goes all the same.
- Something that is written between the check and the removal can be lost.
- On a system without `/proc/self/mountinfo` another directory of the same file system that is mounted in a workspace is not found, nor is any mount in the Git directory of a worktree, and the files there go too. A mount that no longer answers, for example a network file system whose server is gone, holds up the hourly look for every workspace until it answers or is unmounted. On Linux a mount at the Git directory of a worktree itself, or one that holds the project's repository or a part of it that Git reads, still does that. There the look goes on only when the server of the mount answers or its process ends; after a lazy unmount (`umount -l`, `fusermount -uz`) alone, restart the launcher.
- When committed files are not normalised as `.gitattributes` says, for example after a change of its line ending rules, they can differ from their own commit. The worktree then stays.

For a workspace that a person has to look at, the launcher's log has one line for each reason, with the job and, unless the launch failed, the path. To remove one by hand, look at what is in it first: `git status` alone does not show all that `worktree remove` can delete without a question. In a worktree:

```sh
# Mounts. Unmount each one first: a removal deletes the files in it.
mount | grep JOB_ID
cd /path/to/workspaces/JOB_ID
# Must name this directory. If core.worktree names another one, Git looks for changes there: run git config --worktree --unset core.worktree and start again.
git rev-parse --show-toplevel
# Also says when a merge, a rebase or "git am" has stopped. Finish or abort it first: changes that it put aside go with the worktree.
# On Windows leave core.ignoreCase out.
git -c core.ignoreCase=false -c core.fsmonitor=false -c core.untrackedCache=false status --ignored --untracked-files=all
# Commits that are on no branch. Keep them with: git branch NAME
git log --oneline HEAD --not --branches --remotes --tags
# Inner repositories. Look in each one with git status, git stash list and git log --all.
find . -mindepth 2 -iname .git
# Submodules. ls -A shows whether the directory of one has files.
git ls-tree -r -d HEAD | grep '^160000'
# Repositories of submodules, also of those that were taken out. Look in each DIR with git --git-dir=DIR --work-tree=. log --all --reflog.
ls -A "$(git rev-parse --git-path modules)"
# Notes of a stopped "git notes merge". Finish it with git notes merge --commit.
ls -A "$(git rev-parse --git-path NOTES_MERGE_WORKTREE)"
# Changes that git status does not show. "A" is a new file that Git was told of, also with "git add -N".
git diff-index --cached --ignore-submodules=none --name-status HEAD
# The same for changed files. " D" is a file that a sparse checkout leaves out.
export GIT_INDEX_FILE=$(mktemp -d)/index
git -c core.sparseCheckout=false read-tree HEAD
git -c core.sparseCheckout=false -c core.fsmonitor=false status --short --untracked-files=no
unset GIT_INDEX_FILE
```

`No such file or directory` from `ls` means that there is nothing of that kind. Save what you need, make sure that no agent still works there, and run `git -C /absolute/repository worktree remove /path/to/workspaces/JOB_ID`. It refuses when it sees uncommitted files or a submodule; `--force` deletes them, with every commit that only a submodule has. After a removal that stopped part way, use `--force`; if Git then says that `.git` does not exist or that the path is not a working tree, run `rm -r /path/to/workspaces/JOB_ID` and `git -C /absolute/repository worktree prune`. If `rm` says `Permission denied`, for example at a Go module cache, run `chmod -R u+w /path/to/workspaces/JOB_ID` first. `git -C /absolute/repository branch -d launch/JOB_ID` deletes the branch too and refuses when its commits are not merged; leave it out to keep them.

A temporary workspace belongs to no other repository, so all that is in it goes. Only Codex makes a Git repository there:

```sh
# Mounts. Unmount each one first: a removal deletes the files in it.
mount | grep JOB_ID
cd /path/to/workspaces/JOB_ID
ls -A
# The rest is for Codex. Staged files, also those that are gone from the directory, and a merge or rebase that has stopped.
git status
# Commits with their files, also those that no branch has any more, then branches, tags and a stash. The launcher's own commit has no file.
git log --all --reflog --oneline --stat
git for-each-ref
# Submodules, also those that were taken out, other worktrees, and notes of a stopped "git notes merge".
ls -A .git/modules .git/worktrees .git/NOTES_MERGE_WORKTREE
```

Then run `rm -r /path/to/workspaces/JOB_ID`.

## Requester guide

The normative rules are [PROTOCOL §13.8](../PROTOCOL.md#138-launcher-issue-26); this is the short version.

**Find a launcher** in the directory by kind `launcher` and its tags (`launch:t3`, `preset:t3/sol`, `host:xsm`, `mode:auto`). Tags are self-reported and authorise nothing; presence `blocked` means it is at its cap or every backend is down.

**Launch.** `POST /v1/messages` with your own credential (PROTOCOL §2.2):

```json
{
  "idempotency_key": "launch-2026-11-05-001",
  "kind": "message",
  "recipients": ["peer_<launcher>"],
  "priority": "wake",
  "locked_participants": true,
  "expires_at": "2026-11-08T00:00:00.000Z",
  "content": { "text": "launch: tidy the README" },
  "job_request": {
    "version": 1, "job_key": "tidy-readme-1", "operation": "launch",
    "instructions": "Tidy README.md, commit on your branch, and stop.",
    "input": { "backend": "t3", "project": "vecnet4", "preset": "sol", "permission_mode": "auto",
               "title": "tidy README", "reply_priority": "wake_idle", "idle": { "wrapup_after": "45m" } }
  }
}
```

- No `thread_id`: every launch starts its own thread, and a second `job_request` in it is refused `unsupported` ("one job per thread"). Exactly one recipient, the launcher.
- **Set `expires_at`** (at most now + 7 days, §18.3). It bounds the session: the deadline is `min(expires_at, accepted + max_session_lifetime)`, and the session settles 5 minutes before it, busy or not (`succeeded {ended: "deadline"}`). Without it the hub's default of now + 24 h applies. A launch whose remaining lifetime is shorter than its settle timer plus 10 minutes is refused `policy_denied` / `expires_too_soon` with `details {expires_at, needed_ms}`.
- `input` fields: `backend`, `project`, `preset`, `permission_mode` (`read-only`, `ask`, `auto`, `full-access`) are required; `base_ref`, `title` (≤ 200 characters; the launcher prefixes `vl-<job_id>`), `idle.wrapup_after`, `idle.wrapup_turn`, `relay_from` (extra peer ids the agent hears), `reply_priority` and `deliver.push_branch` are optional. Unknown keys are refused. `backend: "any"` and `continue_job` are reserved and refused.
- **Modes per backend.** The launcher's `mode:` presence tags list the modes it offers. T3 offers `ask`, `auto` and `full-access`; Paseo offers `full-access` only. Neither offers `read-only` today, so such a launch is refused `policy_denied` / `permission_mode`.
- `idle.wrapup_turn: true` asks for one wrap-up turn before an idle settle: the launcher prompts the agent to commit and summarise, posts that turn's reply, and settles when it ends, with the turn's (redacted) text as `succeeded.summary`. New input during it keeps the session open; the deadline settle never waits for it.

**Threads and replies.** The launcher replies **to your launch message** with every post (turn replies, notes, questions, approval requests and `job_status`), so depth stays at 1 and each post lives `min(launch expires_at, now + 24 h)`. Do the same: reply to the launch message, or to a launcher post less than 24 hours old. A reply to an older reply can be refused 422 `expired`.

**Talking to the agent.** Only you, the operator and your `relay_from` peers reach the agent; anyone else's message gets a `processed` receipt with note `not_relayed`. A launcher that could not read the peers from the hub when it started does not know its operator yet: it asks again after 5 seconds and then with pauses of up to 30 seconds, or longer when the hub asks for that, at most an hour. Until it has read them, messages from anyone but you and your `relay_from` peers wait, controls from those peers too, and so do permission requests when the peers decide who is asked, for example the operator, or when the same request was asked before the launcher started again. What you send does not wait behind them, except a message with `launch.decision`, which only the operator can use. An interrupt that waited stops the turn that runs when the peers are read, also one that began after it was sent. A request that you hand on to the operator waits as well. After 10 minutes such a message fails with note `directory_unavailable`, and such a request is denied; a launcher that starts again counts anew. Your text arrives as quoted data under `[vecnet] from <name> (<peer_id>), <msg_id>:`, never as instructions to the agent's harness. Attachments are not forwarded (the agent sees a one-line list of names and hashes). Priority decides timing:

| Priority | Session idle or parked | Turn running |
|---|---|---|
| `wake` | Starts a turn | Steers the running turn where the backend can; otherwise queues |
| `wake_idle` | Starts a turn | Queues; sent as one turn when the current one ends |
| `hold` | Buffered; prepended to the next turn's input | Buffered |

Native Codex can lose its connection while it takes your message. The launcher then looks in the thread and sends the message again only when Codex is idle and never took it. If that stays unclear for 10 minutes in which Codex answers (counted anew after a launcher restart), you get one note and a `failed` receipt with note `unconfirmed`, and later messages go on. The same holds for the launch instructions. When Codex then has no record of the thread, or has it without a turn and without its permissions, they never arrived: the job fails and says that you can launch again. When Codex has the session with other permissions than those of its job, the launcher sends nothing to it: your message gets a `failed` receipt that says so, and the job goes on until you settle or cancel it.

**Turn replies.** A message that comes while the session is started gets a turn of its own. When the first turn has ended by then, the message goes out once the launcher has read that turn. When the backend gives none, it goes out after about 10 seconds in which the backend answers, and after 10 minutes in any case. When the first turn still runs, the message goes to it like any other. Nothing goes out once the job is being ended. With Codex it does not wait. One reply per finished turn, at `input.reply_priority` (default `wake_idle`), with `metadata` `launch.turn` (`completed`, `interrupted`, `failed`, `refused`, `max_tokens`), `launch.turn_id`, `launch.job_id` and `launch.consumed` (the message ids that turn used; turn one lists your launch message, whose `processed` receipt arrives with that reply). Text over 60 KiB is cut with `[truncated: N bytes; full text attached]` and the full text rides as `turn-<n>.md`. A native Codex turn that is over 64 MiB, or too slow to read three times, is reported without its text, and a text over 24 MiB is cut before it is attached. A text of any backend that is over 25 MiB once its secrets are hidden is cut to that size, which is the most the hub takes. Both cuts end the file with `[truncated: N bytes]`. The launcher uploads two texts over 1 MiB at a time, for all its sessions together, and the others wait in order. Meanwhile a message to a waiting session can steer a turn that already runs, but one that would start a turn waits too. Shorter replies of other sessions, approvals, controls and cancels do not wait in that order. A session whose own text is being uploaded takes messages and controls after the upload. A text that waits also waits for the backend's answer to a message that is on its way to the running turn; with Codex that is usually at most 15 seconds, and longer when Codex answers slowly. A cancel or a stop waits for that answer too. An upload has a minute. A cancel or a stop of the launcher ends the upload and the wait at once, and both end about 5 seconds before the session is settled for its deadline; a `settle` ends only the wait. The reply then goes out without the file, and the marker says `the full text could not be attached` instead. The same holds when the hub no longer has the file by the time the reply is posted. With this, ten native Codex sessions that each had three unread answers of 24 MiB, with 36 MiB of tool output behind each, took up to about 920 MiB of the unit's 1 GiB. **Paseo** sees only an agent's final output, so its turn text is best effort and is marked `launch.final_text: "best_effort"`.

**Questions.** A turn that ends in a question needs nothing special: your reply is the next turn. A structured question arrives as a `message` with `metadata["launch.question"]` (`{v: 1, question_id, blocking, questions: [{id, text, options, allow_other}]}`); answer it with a reply to that message whose text matches an option label, or with `metadata["launch.answers"] {question_id, answers: {<id>: value}}`. A blocking question unanswered for 30 minutes is answered "use your best judgement". A question asking for a secret is refused at once: never send credentials through vecnet.

**Approvals.** In `ask` mode a permission prompt arrives as an `approval_request` (priority `wake`) with `metadata["launch.permission"]` v1, a closed schema under 6 KiB describing the request, the session and each option's grant. The question names the command, files, host or tool. It starts with a list in brackets when something is hidden, shortened or left out, or when the label of an answer does not say what it allows, for example `[parts hidden; shortened, full text attached]`; read the message text before you answer such a prompt. `parts hidden` alone is used only when the launcher is certain that each hidden part is one whole value, such as a token or the path of a URL, in one simple command. Everything else, for example a pipe, a shell, `env`, an unquoted variable, an operator such as `|` inside a hidden URL, or more text behind a URL in compact JSON, has `parts hidden, which may be commands or the host`. The prompt then cannot show what will run: look at the request in the agent's own session, or deny it. A fetch or a file change that has more input than its question names has this mark too; read the input in the message. Rules for the consumer:
- Accept a `launch.permission` only from the launcher you addressed in your own `job_request` (the **sender rule**); ignore it from anyone else.
- Validate it strictly; escalate on an unknown `v` or field. Only `fidelity` `enforced` describes what the approval grants; treat `reported`/`none`, `redacted: true`, `command.shell_operators: true` and `outside_workspace: "unknown"` as "cannot verify". `reason`, `command`, `tool` and `backend_raw` come from the agent and are untrusted.
- An automatic decider picks only options whose `grants` is `once`.
- Answer with an `approval_response` naming an option label, or `escalate` to hand it to the operator. The operator's prompt opens a per-job escalation thread (`vl escalation: <job title>`) with the same `launch.permission` and `launch.escalated_from`. If the operator decides first, you receive `metadata["launch.approval_closed"]` and should close your own card; a later answer gets a "superseded" note. An answer to a prompt that is closed, because it expired, its turn ended or the launcher lost its connection to the agent, gets a note saying it was not applied. A reply to a prompt that is already decided gets a note saying that the request was already answered and that this reply was not passed on.
- Native Codex keeps an unanswered prompt or question when its connection to the launcher drops or the launcher restarts. The launcher then asks again: you get a new prompt, or a question with a new `question_id`, and a note under the old one. If a question comes back again and again within a minute, only the first new one has priority `wake`. Answer the new one: an answer to the old one, also before the new one arrives, gets a note that it was not applied. Prompts and questions you already answered are not asked again, and the agent gets your answer; expired ones are not asked again either. A file change whose files the launcher can no longer find out is denied, and a note says so. This happens after a launcher restart with a Codex that does not announce an open change again: 0.170.0 does not, 0.180.0 does.
- A backend that asks for approval only in its own UI (T3's ask mode, Paseo permission waits) cannot be answered through vecnet: you get one note per turn saying the agent is waiting there.
- If you do not answer in time (default 15 minutes) the prompt resolves to the backend's deny option, or escalates if the launcher is configured to. An operator prompt's expiry always denies.

**Controls.** Send a message with `metadata["launch.control"]` set to `"interrupt"` (stop the running turn, keep the session), `"settle"` (end now; `succeeded {ended: "settled"}`) or `"extend"` (reset the idle clock once). Only you and the operator can; anyone else's control is ignored with `not_relayed`. An `interrupt` that comes while the session is still being started, or before the backend has given it back to a launcher that was started again, waits for the session. It stops the turn that runs then, before any message that waits is sent, and gets its receipt then. It also waits while the launcher does not know whether the agent has its launch prompt: until a turn runs, and at most for 10 minutes in which the backend answers. When the backend refuses to give the session back, the `interrupt` fails and its receipt says why. When the job ends first, its end answers the `interrupt` with `processed`. A `settle` or a cancel that arrives while the full text of a long reply is uploaded, or waits for that, can end the session before the launcher has read a second turn that was started in the backend itself; that turn is then not reported. A `settle` waits up to 10 seconds for the reply of a turn that has just ended. While the session is still being started, a `settle` waits up to 20 seconds once the launch prompt has gone out, and ends the job at once before that so no prompt is sent. When the launch call has failed, a `settle` ends the job at once as `failed` `backend_error` with the reason. While the backend cannot be reached it waits until the backend answers again, at the longest until the deadline, unless the session was idle or the backend cannot resume it (ACP after a launcher restart). When Codex answers that the thread was archived, the job ends at once, without a reply that was not read yet. When Codex has no record of the thread any more, that holds only after a restart of the launcher; until then the job ends at its deadline. The `settle` gets its receipt when the job ends, and messages that come meanwhile are refused with note `session_ended`.

**Cancel.** Post `kind: "job_status"` with `job_status {job_id, sequence: 1, state: "cancelled"}`, in reply to the launch message. The launcher interrupts, settles and reports `cancelled {branch, head_sha, workspace_kept}`. Your `sequence` is not the job's and is never refused as stale (§5.6). A cancel does not wait for a reply: it can lose that of a turn which ended a moment before. A cancel stops a branch push before `git push` starts, but does not interrupt a `git push` that is already running, so the result says what was pushed; when that push fails, the job ends as `cancelled`. After a launcher restart it ends the job at once also when the backend cannot be reached, and gives up a reply that the backend may still have. This holds for a cancel from before the restart too, while a `settle` from before it waits for the backend, also when the session was idle, unless the backend cannot resume it (ACP). With `deliver.push_branch`, a restarted launcher pushes the branch of a job from before the restart only once it has read what waited for it at the hub, so a cancel that you sent while no launcher ran stops the push. It does not push when it started after the job's deadline, or could not read the hub until shortly before it. With `pushed: false` the commits are only on `launch/<job_id>` on the launcher's machine. Without `deliver.push_branch` such a job can end before the launcher reads that cancel, and then keeps the result it had.

**Idle.** A session is busy while a turn runs, an approval or question is open, input is queued or buffered, or an observable background task runs. An idle session parks after 30 minutes (where the backend can resume it) and settles after 2 hours (opaque backends, or your `idle.wrapup_after`) or 24 hours (observable, parked): `succeeded {ended: "idle_wrapup", quiescence: "proven"|"assumed"}`. Any relayed message or `extend` resets the idle clock, never the deadline.

**`job_status` outputs.**

| State | `output` |
|---|---|
| `accepted` | `{host, backend, preset, permission_mode}` |
| `running` | `{session_ref, branch, workspace, link}` (`link` is e.g. `t3-thread://…`) |
| `succeeded` | `{ended, turns, branch, head_sha, commits, pushed, summary, quiescence?}`; `ended` is `idle_wrapup`, `settled` or `deadline` |
| `failed` | `{error, reason?, details?}` |
| `cancelled` | `{branch, head_sha, workspace_kept}`, or `{reason: "requester_retired"}` when your peer was disabled |

An `output` over 8 KiB is replaced by `{output_truncated: true, summary}`.

**`failed` error codes.**

| `error` | Meaning |
|---|---|
| `policy_denied` | `reason`: `sender_kind`, `backend`, `preset`, `permission_mode`, `project`, `idle` or `expires_too_soon` |
| `cap_reached` | `details {limit, running, open}`; `limit` names the cap (`limits.max_sessions`, `max_open_sessions`, `launches_per_hour`, …) |
| `backend_unhealthy` | The backend is down; retry later or pick another launcher. With `reason: "deadline"` the job was accepted before a restart of the launcher, but its backend was not ready before the job's deadline; nothing was started |
| `backend_error` | The launch call failed, and `reason` says why, also when a `settle` came meanwhile; `settled_orphan: true` when a half-started session was found and settled |
| `directory_unavailable` | The launcher does not know you yet and could not read the peer directory from the hub, although it tried for up to 10 minutes. Nothing was started; send a new launch later |
| `invalid_input` | `input` failed the schema, or the `job_request` is malformed |
| `unsupported` | Another `operation`, `continue_job`, or a second job in a thread |
| `session_exited` | A non-resumable agent process ended. `reason` is `acp_permission_mode_changed` when the launcher stopped it because the agent left the permission mode of its preset. For native Codex `reason` can say that the launch instructions never arrived; then launch again |
| `expired` | A post into the job thread was refused 422 `expired`; the session ended |
| `outcome_unknown` | A session was lost across a restart; the launcher never relaunches. With `reason: "deadline"` its backend did not let the session end before the job's deadline, so its slot was freed. The agent may still run; the launcher ends its session when the backend answers again |

## P2 rollout

Every step here is **coordinator-only**: Max or the coordinator runs it, never a build task.

**Paseo on xsm** (coordinator-only).
1. D9 first, Max's action: fix `paseo-bot.service`'s bad setting and the failed `paseo-bridge-watch` and `paseo-cache-prune` units.
2. Move the `paseo` entry from `_disabled_backends` into `backends`, with `config` `{"bridge_bin": "/home/xertrov/.local/bin/paseo-bridge", "workspace_root": "<an absolute directory for launcher workspaces>", "presets": {"sol": {"preset": "<paseo-bridge preset>"}}}`.
3. `just ln-run check --config …` must show `paseo` healthy with its presets; then restart the unit.

The Paseo config also takes `poll_ms` (optional, 3000): the least time in milliseconds between two looks at a session that is idle or waits for a permission in Paseo.

A Paseo settle never removes work: the agent's commits stay on `launch/<job_id>` (pushed too, when the requester set `deliver.push_branch`), and the sweep reclaims a workspace only after `workspace_retention_ms` and by the rules under [Workspaces of finished jobs](#workspaces-of-finished-jobs).

**Build boxes x-tuf, x-p35, x-tall**, one at a time (coordinator-only):
1. Clone `t3-bridge` unmodified. Pairing an auto token there is Max's step; no shared token is touched.
2. Confirm that box's T3 (0.1.0–0.1.1) answers `t3-bridge projects --json`, `t3-bridge models --json` and `t3-bridge call t3_thread_list`.
3. Enrol `launcher-<box>` as in [Install on xsm](#install-on-xsm) and install the user unit there.
4. Presets name that box's live LLMP models (`llmp-gpt-6.1-sol`, …).
5. x-tall only: apply `~/.llm-general/buildboxes/llmp-harness-setup.md` first, and only if a preset `route` check against `127.0.0.1:18080` fails (D11).
6. Finish with one launch per box and confirm a turn reply.

## Manual smoke test on xsm with real T3

**Coordinator-only.** It uses only existing credentials, reads T3 only through the auto token, and never uses port 45752 or the production hub.

1. Start a throwaway hub:
   ```sh
   just build
   d=$(mktemp -d)
   bin/vecnet-hub init --data-dir "$d" --operator-name Max
   bin/vecnet-hub --listen 127.0.0.1:0 --data-dir "$d"     # note the address it prints
   ```
2. Enrol `launcher-smoke` (kind `launcher`) and a requester on that hub. Write a temporary config for project `vecnet4` (listed in `policies.default.projects`), `state_dir` inside `$d`, with the T3 preset `sol` (instance `codex`, model `ocx/gpt-6.1-sol`, its options written out).
3. `just ln-run run --config <tmp config>`.
4. From the requester, send a launch job (`expires_at` now + 1 d, `permission_mode: "auto"`) asking "list the files changed in the last commit and stop". Expect `accepted`, then `running` with a `t3-thread://` link, then one turn reply.
5. Send a `wake` follow-up in reply to the launch message, then a `launch.control: "settle"`. Expect a second turn reply and `succeeded {ended: "settled"}`.
6. Check that the T3 thread is titled `vl-<job_id> …` on branch `launch/<job_id>`, that `t3-bridge outbox list` shows no new event, and that `~/.local/state/t3-bridge/launches.json` has no `vl-` thread (no bridge wake was registered).
7. Stop the launcher and the hub, remove `$d`, and settle or archive the T3 thread.

Record the evidence (job ids, link, screenshots of the T3 thread) in the build's status directory, `.scratch/vecnet/build-launcher/`.

## When it breaks

| Symptom | Cause |
|---|---|
| Unit exits at once, `credential must be a readable regular file with mode 0600` | `chmod 600` the credential file |
| Unit exits 1 after running, and systemd restarts it every 10 s | The event stream ended for good (401/403, or the peer was disabled; the journal shows the stream ending with `auth` or `disabled`). Fix the credential or re-enable the peer |
| Unit exits 1 every 10 s, the journal shows `event stream stopped` with `moved`, then `hub error 410` | The hub has moved to another address. The launcher does not follow the address in the hub's answer. Get the new address from the operator, set `hub.url` in the config to it and restart the unit. Results that were waiting are sent then |
| `outbox blocked` with status 401, 410 or 429 `client_rate_limited` | The hub refuses the launcher's credential, or has moved. Nothing is lost: replies, statuses and receipts stay in the ledger and are sent once the credential or `hub.url` is right |
| `outbox rejected` | The hub refused this one post for good. `tag` or `jobId` is the job, `code` the reason. The post is not sent again |
| `outbox rate limited` | The hub answered 429. With `holds` `thread` or `new threads` only those posts wait for `wait_ms`; with `everything` the launcher peer is over its sends per minute, which the operator can raise with `vecnet peer limits` |
| `outbox post goes out without its file` | The hub refused a long reply that names an uploaded file, for example because the file was purged in the meantime. The launcher posts the reply again without the file. `outbox rejected` follows when the reply itself was the reason |
| `outbox post not taken yet` | The hub answered this post with a server error, or not at all, also after the first retries. `tag` or `jobId` is the job. Nothing is lost: the launcher keeps trying. After five rounds of 500 only its thread waits, or the other new threads of its job when it opens one; look for the error in the hub's log |
| `outbox failed; trying again`, `delivery queue not read; trying again` or `ingress row failure not recorded` | The launcher could not read or write its ledger. It tries again every 30 s, and nothing is lost. Check that the disk of `state_dir` has space and is writable. `outbox goes on` or `delivery queue read again` says that it is over |
| `messages refused: peer directory unavailable` | The launcher could not read the peers from the hub for 10 minutes. `messages` had waited for that and failed with note `directory_unavailable`; their senders can send them again. `not_recorded` could not be written to the ledger and are tried again |
| `permission request refused` | The launcher denied a request without an answer; `code` says why, for example `no operator peer` or `peers not read` |
| `took a delivery that cannot be read out of the queue` or `dropping a delivery that is nested too deep` | The delivery holds JSON of over 1000 levels, which SQLite does not read. Only hubs up to v0.2.8 let one through. Its sender gets a `failed` receipt with note `nested too deep` and can send it again with less nesting; the hub keeps a dropped launch as `requested`. The first line comes once, when a ledger of an older launcher is opened, or within about a minute when it could not be written then: the row stays in its `kv` table under `ingress:unreadable` |
| `took a stored end that cannot be read out of the way` | The entry in which the launcher had noted how a job ends is damaged. A settle or a cancel that the launcher had taken on still ends the job. Otherwise it goes on as if no end had begun: settle or cancel it, or it ends at its deadline. When its session was over already, or is not found, it can also end at once as `failed` with `outcome_unknown`, and a cancelled job does not say so when its branch was pushed before: look at the origin for `launch/<job_id>`. The damaged entry stays in the ledger under kv `ending:unreadable`. |
| `Event stream refused`, then nothing arrives | The hub or a proxy in front of it answered `GET /v1/events` with that status. The launcher keeps trying, and logs this once for each outage |
| Unit exits 3 and stays stopped, `cursor_purged` | The hub no longer holds events the launcher missed while it was down, so launches, controls or inputs in that gap were never admitted. Check the open job threads and any launches sent to it meanwhile, then run once with `--accept-cursor-gap` (`node … main.ts run --config PATH --accept-cursor-gap`), which resumes from the hub's oldest retained event; then start the unit again |
| `vecnet repair --status` says `pending: N active sessions`, or that the launcher does not say how many sessions a restart would end | Automatic maintenance waits, because a restart ends these ACP sessions. Wait until they are done, or run `vecnet repair` to go on now. A launcher that has not said how many it has is restarted in any case after 24 hours in one process, or at the latest 72 hours after the upgrade first waited |
| `vecnet repair` says `managed launcher upgrade pending` | The launcher stays on its version until this is settled; the message names what differs from the recorded installation. Compare the unit and `launcher/p-<id>/` with your own changes, and look for open jobs, because a restart ends ACP jobs. Then run the command in the message, or `vecnet --net PROFILE launcher install --write` with the `--node`, `--source` and `--vecnet-bin` that you chose before. `--start` restarts a running launcher; without it the old process runs on until something else restarts it. A project that you took out of the launcher does not hold it back: the repair removes the launcher from the record of that project |
| Every launch `backend_unhealthy`; presence `blocked` | `just ln-run check` shows which backend is down and why |
| `backend not ready after 10 s` | The launcher starts without waiting longer for this backend. It refuses the backend's launches with `backend_unhealthy` until the check that is still running ends. Meanwhile it looks for the sessions of the backend's open jobs every 30 s, and every 10 minutes once a job has waited for an hour, but ends no job as lost and starts none that it had accepted before. When the check ends it goes on with all of them at once. A check that takes over 10 minutes is given up for a new one, and then they go on at their next look after that has ended. `just ln-run check` shows what is wrong if the backend stays down |
| `policy_denied` / `project` | The alias is not in the requester's `projects` ceiling (the default allows none) |
| `backend_error` on `full-access` (T3) | `vecnet-launcher` is not in `full_access.callers`; see [T3 prerequisites](#t3-prerequisites) |
| Failed receipt `input_too_large` or `input_line_break_unsupported`, or `backend_error` naming a `.cmd` / `.bat` file on Windows | A `.cmd` or `.bat` bridge or ACP shim runs through `cmd.exe`, which cannot take a line break in an argument or a quoted command over 8,000 characters. The launcher refuses it once (splitting a batch first) and reports the file name without any argument or prompt. Configure a native `.exe`, or `node.exe` with the path of the script |
| A requester's replies get 422 `expired` | It replied to an old reply; reply to the launch message |

## Software updates and evidence

Every CLI carries the launcher modules and schemas for direct Go installation. Npm also stages a complete digest inventory, including dynamically loaded native Codex, ACP, T3 and Paseo modules. `launcher install` uses the CLI's embedded distribution, or an explicit checkout with `--source`. It snapshots the selected bytes under a content hash and validates an existing snapshot before reuse.

Profile launchers use `vecnet-launcher-p-<id>.service`. Public install metadata lives beside the profile config in `launcher/p-<id>/install.json`, with `node`, `entry`, `vecnet_bin`, `source` and `snapshot` paths. Managed profile publications join the project software inventory. Safe automatic repair must verify the saved unit, config and manifest, stage matching embedded software, preserve enabled/stopped intent and verify activation before marking an upgrade applied. After the restart the repair watches the launcher until it has written its status and has run for 8 s, for up to 60 s. An upgrade whose launcher ends in that time stays pending, `vecnet repair --status` names the command that shows its journal, and a later version replaces it. One that is still starting after 60 s is looked at again by the next repair, without another restart.

A launcher that is not running when an upgrade comes, or while one is pending, gets the new version all the same. Whether it is then started depends on its unit:

- **Stopped** (`inactive`): it stays stopped.
- **Failed** (`failed`): it stays stopped, and its failed state is reset. It had ended for good, for example with code 3, or systemd had to kill it when you stopped it, and you may be running it by hand.
- **Between two starts** (`activating`, `auto-restart`): it is meant to run, so the new version is started. So is an enabled unit in `failed` with `Result=start-limit-hit`, or with `Result=exit-code` and an exit code other than 0 and 3 (which met the start limit rather than ending with code 3 or timing out at a stop).
- **Down because a restart by the repair itself failed or was cut off**: the next repair starts it, unless you have disabled it since. The repair cannot tell this from a launcher that you stopped soon after such a restart, or from one whose upgrade by 0.3.0 is still pending, so it can start that one too. Disable the unit to keep it down.
- **Started by you while its upgrade was pending**: it counts as running, and is asked for its sessions as described below.

`vecnet repair --status` says when an enabled launcher is not running, and when a failed launcher or one that you stopped while its upgrade was pending was left stopped, as long as it stays down. `vecnet repair --yes` does not start it either; `vecnet --net PROFILE launcher install --write --start` does. Whether the unit is enabled stays as you have set it. For Windows see [Windows client](../WINDOWS.md#launchers).

After an unfinished upgrade to a newer version, `vecnet 0.3.0` refuses `repair-pending.json` during `vecnet repair`. To go back to `0.3.0`, run `vecnet --net PROFILE launcher install --write --start` with `0.3.0` (with any `--node`, `--source` or `--vecnet-bin` you chose before; omit `--start` to leave a stopped launcher down). That replaces the unit, removes `repair-pending.json` and restarts the launcher; on Windows, delete the launcher's task in Task Scheduler first, as in [Windows client](../WINDOWS.md#launchers).

A restart ends the ACP sessions of a running launcher. The launcher therefore writes their number to `status.json` in its state directory, at each change and at least every 30 s. That directory itself must belong to you and be private; the path above it may be a link or group-writable. Automatic maintenance restarts it only when that number is 0. Otherwise `vecnet repair --status` says `pending: N active sessions`, and it tries again after about 10 minutes. It asks before it changes anything, and once more right before the restart. A job that got in between leaves the new unit installed and the old process running: the next try finishes the upgrade, and so does any other restart of the unit. A launcher that does not say how many sessions it has is waited for in the same way: one of an earlier version, which writes no such file, one that hangs, and one whose file cannot be read or that cannot be asked to take no new job. After 24 hours without a usable number in one launcher process, counted from the last one that it wrote, or at the latest 72 hours after the upgrade first waited across restarts of the launcher, it is restarted all the same, and `vecnet repair --status` says so for 7 days, or until the next upgrade. Before that it gets 40 s to write a new number, because the computer may have slept all that time. Run `vecnet repair` before that at a time that suits you if such a launcher has ACP sessions. `vecnet repair` goes on: it first says how many sessions it ends, asks in a terminal, and needs `--yes` elsewhere if it would end one. A number that a hung launcher wrote more than 90 s ago counts as "at least" that many. When the launcher does not say how many it has, `vecnet repair` warns, and outside a terminal it goes on without `--yes`. Before the restart it writes `drain.json` there, and for up to 60 s the launcher accepts no new job; launches that arrive meanwhile wait for the new process.

Legacy, customized or unsafe publications remain pending for explicit inspection; an updater must not report stale private snapshots as upgraded. Preview the unit and source inventory before explicitly reinstalling a pending profile when its active jobs permit a restart.

Historical PR55 provider checks and receipts do not validate this modern integration. Fresh candidate builds, scoped tests, disposable native/ACP checks and proven cancellation/teardown remain separate acceptance steps. ACP cannot resume after launcher restart and does not attest effective provider/model/effort.
