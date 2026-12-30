# Local sessions: shared interfaces

This file fixes what the plans share, so each can be written alone. The spec is `docs/superpowers/specs/2026-12-24-local-sessions-design.md`; section numbers (§) refer to it. Where a plan and this file differ, this file wins; where this file and the spec differ, the spec wins.

- **S1** messaging and updates, **S2** links, **S3** hosts. Stage 4 (Codex, pi) is only covered where S1 must leave room for it.
- Paths are relative to the repository. `~` is the user's home directory.
- **[tested]** somebody ran it while this was planned. **[read]** it was read in the client's program or documentation, not run. **[untested]** neither.

## 1. Decisions and reasons

| # | Decision | Reason |
|---|---|---|
| 1 | Local tables live in the main schema, in the one migration sequence. | They join `peers` and `deliveries` in the same transaction; empty tables cost a main hub nothing. |
| 2 | The local hub works out who is calling. It takes the caller's pid from the socket and walks `/proc` itself. | One implementation instead of two, and a client cannot send a stale id. [tested: the pid reaches the HTTP handler and the walk finds the ancestor] |
| 3 | Behaviour goes in a new package `internal/localhub`; HTTP in one new file `internal/httpapi/local.go`. | Reuses the error mapping without growing existing files. |
| 4 | `Stack.Run` and `Hub.RunTickers` do not run in local mode. `localhub.Service.Run` has its own timers. | Removes the push worker, Events worker, idle sweeps, expiry and held-wake sweeps with no change to `tickers.go`. |
| 5 | `/v1/events`, `/v1/ack`, `/v1/messages`, `/mcp`, `/healthz` and the UI are not mounted. | §3.2, and it meets §4.3: there is no event read or ack that could omit the peer. |
| 6 | "Waiting mail" is read from `deliveries`, not from the event log. | The log also holds receipts and has cursor-floor errors after deletion. |
| 7 | A wake claims the **oldest** waiting message, not the newest. | If one run cannot show everything, the rest can still wake the session. Each message still wakes it at most once. |
| 8 | A message is cut only if it cannot fit in a run of its own. Otherwise it waits for the next run. | The next run can show it whole. |
| 9 | A cut message is shown by hooks once. It stays in the inbox until read in full, and holds the ack cursor. | Repeating it would add up to 4 KiB at every tool call. |
| 10 | Receipts are not put into the sender's context. The status is visible in `vecnet_thread` and `vecnet local log`. | No receipt state on the wire needs to change. |
| 11 | A failed wake and a new link are told through a small notices table, shown at the next hook run. Notices never wake anyone. | §5.3 and §6 both need "tell this session later". |
| 12 | Presence is not used. State is read from the client when needed. | Presence cannot be switched off, and §4.1 says to read the client's own record. |
| 13 | Paths come from `HOME` only. `XDG_*` and `VECNET_CONFIG` are ignored. | §3.1 and §7.2 give fixed paths, and sessions with different `XDG_*` values must reach the same hub. |
| 14 | The hub, not `enable`, creates the credential. | The CLI does not link `internal/hub`, and a second process must not open a live hub database. |
| 15 | Local requests and responses ignore unknown fields, and carry an API number. | Hooks change version at once, MCP servers only when their session restarts (§8). |
| 16 | With `updates.auto` off, the hub never contacts npm. | Nothing would use the answer. |
| 17 | "Gone from the database" (§12) means no query returns it. Freed pages may keep old bytes. | The file is private to the user, who could read the messages anyway (§3.3). |
| 18 | The host report covers the default list of `vecnet local sessions`: running, or stopped less than 7 days ago. | One list, one rule. |
| 19 | The Hosts page has an "Add host" button and nothing else that acts. Revoking is CLI and API only. | §7.1 needs the invite; §7.4 rules out the rest. |
| 20 | An unused host invite cannot be revoked. It expires. | The host id does not exist until the invite is redeemed. |
| 21 | A Claude or agy `session-start` run shows nothing; the prompt and tool runs do. | Text shown before any turn would count as shown, so it could no longer wake a resumed session. Unshown mail wakes it at once (§12). The §5.3 table also names only the prompt and tool hooks, so "the first run" there means the first run that shows messages. |
| 22 | Callers under a Codex or pi process are refused until stage 4. | Otherwise their messages would be attributed to `terminal` or to an outer session. |
| 23 | A teammate or an agy subagent can send, but cannot read mail or wait. | It has its own context. Mail it marked as shown would never reach its lead or root session. |
| 24 | A request that records something is finished even if its client has gone. | A hook gives up after 300 ms. Without this the hub would roll back a `/clear` or a `/shown` it had already accepted. [tested] |
| 25 | The shell sets the exit code of a Claude hook. The waiter exits 42 for a wake, and only that becomes 2. | Go's fatal errors (no memory, no new thread) exit 2 and cannot be recovered. In Claude Code, 2 blocks a prompt or counts as a wake. [tested] |
| 26 | Waiter entries carry `async` as well as `asyncRewake`, and a waiter is armed only when Claude's stdout is a terminal. | Claude Code runs an `asyncRewake` hook in the foreground when it is not interactive, and a stdout that is not a terminal is enough for that. A waiter without that check held `claude "x" | cat` for 26 to 28 s when it stayed 25 s, and for 31 to 33 s when it stayed 100 s; with the check there was no delay. `claude -p x` in a terminal passes the check and was held as well, so the headless check of 8.1 is needed too. [tested, 2.1.318, 2.1.322, 2.1.333 and 2.1.357] |
| 27 | An ancestor outside the child's process namespace is not its parent. | §6 lists children in such a sandbox as not linked, although the hub, from outside, can see their ancestors. [tested] |

## 2. Files

### 2.1 New packages

| Path | Stage | Responsibility | May import |
|---|---|---|---|
| `internal/localapi/paths.go` | S1 | Every path in section 3 | standard library |
| `internal/localapi/types.go` | S1 | Request and response types, header names, state names, error codes | standard library |
| `internal/localapi/text.go` | S1 | Every fixed user-facing string in section 9, and `NextFor` | standard library |
| `internal/localapi/client.go` | S1 | HTTP client over the Unix socket | standard library |
| `internal/localconfig/localconfig.go` | S1 | Read `local.toml`; change one key and keep comments | `BurntSushi/toml` |
| `internal/localsock/localsock_linux.go`, `localsock_other.go` | S1 | Listen on the socket, refuse other users, give handlers the caller's pid. The `_other` file refuses. | `x/sys/unix` |
| `internal/clientproc/proc_linux.go`, `proc_other.go` | S1 | Process identity and ancestor walk over a `/proc` root that tests can replace | `localapi` |
| `internal/clientproc/launch.go` | S1 | Read headless, teammate and daemon from process arguments | `localapi` |
| `internal/clientproc/claude_linux.go` | S1 | Read Claude's `sessions/<pid>.json` | `localapi` |
| `internal/clientproc/agy_linux.go` | S1 | Find the conversation whose presence lock an agy process holds | `localapi` |
| `internal/agystate/agystate.go` | S1 | Read title and status from agy's `conversation_summaries.db`, read-only. Hub only: `cmd/vecnet` must not import it. | `localapi`, `modernc.org/sqlite` |
| `internal/jsonsplice/jsonsplice.go` | S1 | Insert, replace or delete one JSON member or array element, at any depth, and leave all other bytes alone | standard library |
| `internal/localmcp/localmcp.go` | S1 | The stdio MCP server (section 8) | `localapi`, `clientproc`, `go-sdk` |
| `internal/localhub/` | S1–S3 | The local hub's behaviour (next table) | `hub`, `localapi`, `localconfig`, `clientproc`, `agystate`, `selfupdate`, `opapi` |

`internal/localhub`:

| File | Stage | Responsibility |
|---|---|---|
| `service.go` | S1 | `Service`, `New`, `Run` and its timers |
| `caller.go` | S1 | Turn a request into exactly one peer, or refuse |
| `registry.go` | S1 | Register, the id-change rules, exclusions, ending records |
| `sessions.go` | S1 | Read records for listing, status and address candidates |
| `state.go` | S1 | State, title, version and model from the client's own files |
| `address.go` | S1 | Resolve an address to a record |
| `messages.go` | S1 | Send, reply, inbox, thread, log, shown, leases |
| `wake.go` | S1 | Parked waits, routes, claims, the 10-second check |
| `notices.go` | S1 | Add, read and clear notices |
| `names.go` | S1 | Names such as `astral-golem-k3x9` |
| `update.go` | S1 | `update.json`, automatic updates, the repair pass after one |
| `links.go` | S2 | Ancestry links and launch tokens |
| `scan.go` | S3 | Find sessions that no hook reported |
| `report.go` | S3 | Build and post the host report |

### 2.2 New files in existing packages

| Path | Stage | Responsibility |
|---|---|---|
| `internal/store/migrations/0044_local_sessions.sql` | S1 | Section 4.1 |
| `internal/store/migrations/0041_hosts.sql` | S3 | Section 4.2 |
| `internal/hub/local.go` | S1 | The few hub internals `localhub` needs (section 7.4) |
| `internal/hub/local_prune.go` | S1 | 30-day deletion |
| `internal/hub/hosts.go` | S3 | Host invites, credentials, snapshots, offline sweep |
| `internal/httpapi/local.go` | S1 | `NewLocal`: mux, credential check, decoding for section 5 |
| `internal/httpapi/hosts.go` | S3 | Handlers for section 6 |
| `internal/opapi/hosts.go` | S3 | JSON types for section 6, the only definition |
| `internal/selfupdate/auto.go` | S1 | Automatic start, restart into a newer package, reinstall of the previous version |
| `internal/localruntime/hubunit_linux.go`, `hubunit_other.go` | S1 | Install, preview and remove `vecnet-local.service`. In this package because its lock, atomic write and quoting helpers are private. |
| `internal/testhub/local.go` | S1 | `StartLocal`: a local hub with no operator, a short socket path, a fake clock and a fake process tree |
| `cmd/vecnet-hub/local.go` | S1 | `serveLocal`: lock, open, credential, listen, drain, restart |
| `internal/cli/localhub.go` | S1 | `cmdLocal`, flags, `sessions`, `send`, `reply`, `inbox`, `whoami`, `log`, `status` |
| `internal/cli/localhub_hook.go` | S1 | `vecnet local hook`: payload, 300 ms limit, answer once |
| `internal/cli/localhub_frame.go` | S1 | Build and cut the hook text to 4,096 encoded bytes |
| `internal/cli/localhub_write_linux.go`, `localhub_write_other.go` | S1 | All-or-nothing write to a pipe or a socket |
| `internal/cli/localhub_waiter.go` | S1 | `vecnet local waiter` |
| `internal/cli/localhub_install.go` | S1 | `enable`, `disable`, `refresh`, `install.json` |
| `internal/cli/localhub_clients.go` | S1 | The Claude and agy entries of section 8, and the matcher that recognises ours |
| `internal/cli/localhub_web.go` | S3 | `--web`: redeem the invite, write `host.json` |
| `internal/cli/host.go` | S3 | `vecnet host invite`, `list`, `revoke` |
| `internal/ui/static/hosts.js`, `hosts-model.js`, `hosts.css` | S3 | The page, its pure model, its styles |
| `internal/ui/jstest/hosts.test.mjs`, `scripts/ui/hosts.mjs` | S3 | Model tests; screen script |
| `docs/connectors/local.md` | S1 | User guide |

New files in `internal/cli` start with `localhub`, because `local*` there already means Codex setup and repair. They stay in that package because the escaping, quoting and settings helpers they reuse are private to it and other lanes are editing those files.

### 2.3 Existing files that change

| File | Stage | Change | Lane to wait for |
|---|---|---|---|
| `internal/hub/hub.go` | S1 | Add `Local bool` to `Config` | `hub-reachability-writes`, `hub-notifications-egress`, `hub-input-limits` |
| `internal/hub/hub.go` | S3 | Add an unexported `hosts hostTable` field to `Hub` | same |
| `internal/hub/loop.go` | S1 | A local branch in `buildLoopSnapshot` (section 7.4) | `hub-thread-rules`, `launcher-lost-results` |
| `cmd/vecnet-hub/main.go` | S1 | `--local` flag; `openHub`, `runInit` and `runIdentity` call `hub.CheckMode(…, db, false)`; new `openStoreWith(dataDir, policy)` beside the unchanged `openStore(dataDir)` | `hub-reachability-writes`, `hub-notifications-egress`, `launcher-lost-results`, `cli-commands` |
| `internal/store/migrate.go` | S1 | `UnknownMigrations(ctx, db) ([]string, error)`: applied migrations this build does not contain | none |
| `internal/selfupdate/service.go` | S1 | In `run`: take the prefix lock; when `Rollback` is set, re-check the install found at start, run npm with umask 022, and call `rollback` on failure | `installers-and-rollback` |
| `internal/selfupdate/detect.go` | S1 | Four new `System` functions (7.4); `detect` can be given the executable's path; `ExecRunner` split so that the stop grace can be chosen | none |
| `internal/selfupdate/pgroup_unix.go` | S1 | Let the caller set the stop grace; the default stays 5 s | none |
| `internal/cli/commands.go` | S1, S3 | `usageText`; `case "local"` and `case "host"` in `dispatchOnce`; `local` in the no-follow list in `dispatch`; the wake exit in `exit`; refuse profile `local` in `cmdEnrol` | `cli-commands`, `cli-profile-safety`, `cli-hook-paging`, `windows-file-replace` |
| `internal/cli/hookaudit.go` | S1 | `claudeHookAuditCommand` returns false for `local` | none |
| `internal/cli/hookinstall.go` | S1 | `cmdHookInstall` refuses the name `local` in every spelling, unless the config already has a profile with exactly that spelling | `local-repair-policy`, `installers-and-rollback` |
| `internal/cli/invite.go` | S1 | `peer invite --profile local` is refused before the request. A profile derived from the peer's name that comes out as `local` becomes `local-peer`: by then the hub has made the token. | `cli-commands` |
| `internal/ids/ids.go` | S3 | `Host Prefix = "host"`, in the constants and in `known` | none |
| `internal/hub/activity.go` | S3 | `HostID string` with `json:"host_id,omitempty"`, declared before `At`; add `omitempty` to `thread_id` | none |
| `internal/hub/tickers.go` | S3 | `Tick` calls `h.sweepHosts(now)` first | `hub-delivery-queries`, `hub-retention-blobs` |
| `internal/httpapi/middleware.go` | S3 | `isPublic`: the two host paths, POST only | `hub-reachability-writes`, `hub-writer-gate` |
| `internal/httpapi/ratelimit.go` | S3 | `classify`: enrol is `throttleEach`, report is `throttleFailure`; report joins the `credentialed` exemption | `hub-delivery-queries` |
| `internal/httpapi/server.go` | S3 | `routes` calls `s.hostRoutes(mux)` | `ui-asset-caching` |
| `internal/ui/static/app.js`, `api.js`, `index.html`, `base.css` | S3 | The `#hosts` route, nav entry after Peers, three API methods, layout selectors | `webui-connection`, `webui-thread-performance`, `webui-quick-fixes`, `ui-asset-caching`, `hub-read-transactions` |
| `internal/httpapi/ui_test.go`, `scripts/ui/invite.mjs`, `scripts/ui/prefs.mjs` | S3 | Raise `uiMaxBytes` to the next 16 KiB step; add `nav-hosts` to both id lists | `webui-connection`, `webui-quick-fixes`, `ui-asset-caching` |
| `internal/cli/hookaudit_internal_test.go`, `internal/cli/localsetup_test.go` | S1 | Rows for `local hook`, `local waiter`, `local mcp` | none |
| `docs/PROTOCOL.md`, `docs/OPERATOR.md`, `CHANGELOG.md`, `README.md`, `npm/README.md`, `docs/connectors/agy.md` | S1, S3 | One new PROTOCOL section "Local hub", including the exception to the 18.3 expiry cap; host rows in 1.3, 2.1, 2.12, 2.13, 12 and 20.2 | none |

A lane in this table edits the same file: start that task from its merge, or rebase onto it. Section 12 lists the lanes whose behaviour S1 needs.

The helper scripts of §6 are outside this repository (S2).

## 3. Files on the machine

| Path | Mode | Written by | Content |
|---|---|---|---|
| `~/.local/share/vecnet/local/` | 0700 | hub, CLI | data directory |
| `…/hub.db`, `…/blobs/` | 0600 | hub | store, `synchronous=normal` |
| `…/hub.lock` | 0600 | hub | held while the hub runs; never deleted |
| `…/hub.sock` | 0600 | hub | the socket |
| `…/credential` | 0600 | hub | `vn_principal_…` and a newline |
| `…/update.json` | 0600 | hub | section 3.3 |
| `…/install.json` | 0600 | CLI | section 3.2 |
| `…/host.json` | 0600 | CLI | section 3.4 (S3) |
| `…/waiters/<pid>-<start>.lock` | 0600 | CLI | one waiter per Claude process |
| `~/.local/share/vecnet/local.lock` | 0600 | CLI | held by `enable`, `disable` and `refresh`. Outside the data directory, so that `--purge` does not delete a lock it holds. Never deleted. |
| `~/.config/vecnet/local.toml` | 0600 | CLI, user | section 3.1 |
| `~/.config/systemd/user/vecnet-local.service` | 0644 | CLI | unit |

`enable` refuses when the socket path is longer than 107 bytes. All writes of private files are a temporary file and a rename. `disable --purge` deletes the data directory and `local.toml`, after the service has stopped.

### 3.1 `local.toml`

```toml
# vecnet settings for this machine. All default to false.
[updates]
auto = false   # install new npm releases without asking

[web]
list = false   # report this machine's sessions to the main hub
```

- Missing file, table or key: false. Unknown keys: ignored.
- A file that does not parse counts as all false; `status` reports `config_error`.
- The hub re-reads it when its size or modification time changes, checked at most every 2 seconds. No restart is needed.
- `localconfig.Set` edits one line, then parses the result and refuses to write if any other value changed.
- `enable` sets a key to true when its flag is given and otherwise leaves it alone. Without `--auto-update` it says when `updates.auto` is true, and how to turn it off. `disable` does not touch the file; `--purge` deletes it.

### 3.2 `install.json`

```json
{
  "schema": 1,
  "version": "0.3.0",
  "bin": "/opt/node/lib/node_modules/vecnet/native/linux-x64/vecnet",
  "hub": "/opt/node/lib/node_modules/vecnet/native/linux-x64/vecnet-hub",
  "unit_sha256": "hex",
  "pending_unit_sha256": [],
  "disabled": false,
  "claude_bin": "/home/u/.local/bin/claude",
  "claude": [
    {"config_dir": "/home/u/.claude", "default_dir": true, "settings": "/home/u/.claude/settings.json", "created": ["hooks", "hooks.Stop"]}
  ],
  "agy": {"hooks": "/home/u/.gemini/config/hooks.json", "mcp": "/home/u/.gemini/config/mcp_config.json", "created": ["mcpServers"], "hooks_created": ["."]}
}
```

- `created` lists the JSON containers `enable` had to add, `"{}"` when the file was there but blank, so that the object around everything is new too, and `"."` when the file itself is new. It is saved **before** the client's file is replaced. `disable` removes only those containers, and only if they are empty.
- An entry of `claude` also has `server` while `claude` replaces an MCP server to which the user has added something (8.2): that server as it will be added. It is saved before the old one is removed and dropped once the new one is there.
- `agy` is null when agy was not found. Its `created` is about `mcp`, and `hooks_created` about `hooks`. `claude_bin` is the absolute path of `claude`, because the hub runs `refresh` with a short `PATH`.
- `pending_unit_sha256` lists the hashes of units that were about to be written since `EnsureHub` last succeeded. A unit whose hash is the recorded one or in the list is ours, so the next `enable` repairs any number of failed or interrupted runs, also when each wanted another unit. Before `EnsureHub`, `enable` and `refresh` add the hash from `PreviewHub` if it is not in the list, and leave `unit_sha256` and `version` as they are. After it succeeded they set both and empty the list, in one write. `refresh` runs without a restart, so it empties the list only when no hash other than the wanted one was in it. Otherwise the next `enable` would report no change while the hub still runs an earlier unit.
- `disable` sets `disabled` first, then removes the clients one by one and drops each from the file. It deletes the file only when no client is left. `enable` clears `disabled`.

### 3.3 `update.json`

```json
{"last_version": "0.3.0", "repaired_version": "0.3.0", "failed_version": "", "failed_at": "", "failed_reason": "", "starting_version": "", "start_error": "", "start_error_version": ""}
```

- `starting_version` is a release whose hub was started and does not listen yet. A hub writes it before it restarts into a release, because that one may end before it can write anything, and each hub writes its own version at its start and clears it once it listens. An older hub that finds a newer version there makes it `failed_version`, with the reason `its hub did not start`.
- `start_error` is why the hub cannot use its database, with the way out for a person: the database is damaged, or a newer release has changed it. Then `starting_version` is cleared, because the release is not to blame. `start_error_version` is the version of the hub that wrote it. The next start of that version keeps the text until it knows better, and a start of any other version drops it.
- The way out never names a version that is known to have failed, and one that keeps the messages comes before `disable --purge`. With a `last_version` that is newer than the hub and has not failed, it is to install exactly that one. With only a failed newer version, it is to wait for a release above that. The database is called damaged only when no newer version is in the file.
- The CLI only reads the file. `enable`, when the hub does not answer in time, and `status`, when there is no hub that works, print `start_error` if `start_error_version` is their own version. `enable` says how to go back when the newer vecnet that installed the hub is the `starting_version` or the `failed_version`, or is newer than `last_version` (or `last_version` is empty).

### 3.4 `host.json`

```json
{"hub_url": "https://hub.example", "host_id": "host_01J00000000000000000000000", "secret": "vn_host_…"}
```

## 4. Database

0041 is `0041_hosts.sql` (S3), which has merged. Two fix lanes take a number each before S1, so S1 is planned as 0043. Numbers must be contiguous: check again just before merging, and rename the file if a lane has moved. Never edit a shipped migration.

### 4.1 `0044_local_sessions.sql` (S1, includes what S2 needs)

[tested: created in SQLite 3.46.1 with foreign keys on; the unique indexes and cascades behave as described]

```sql
-- Local sessions (vecnet-hub --local). These tables stay empty on a main hub.
CREATE TABLE local_sessions (
	peer_id        TEXT PRIMARY KEY REFERENCES peers(peer_id),
	client         TEXT NOT NULL CHECK (client IN ('claude', 'agy', 'codex', 'pi', 'terminal')),
	session_id     TEXT NOT NULL,
	role           TEXT NOT NULL DEFAULT 'session' CHECK (role IN ('session', 'teammate')),
	found_by       TEXT NOT NULL DEFAULT 'hook' CHECK (found_by IN ('hook', 'scan')),
	boot_id        TEXT NOT NULL DEFAULT '',
	pid            INT  NOT NULL DEFAULT 0,
	proc_start     TEXT NOT NULL DEFAULT '',
	headless       INT  NOT NULL DEFAULT 0 CHECK (headless IN (0, 1)),
	client_dir     TEXT NOT NULL DEFAULT '',
	cwd            TEXT NOT NULL DEFAULT '',
	version        TEXT NOT NULL DEFAULT '',
	tmux_pane      TEXT NOT NULL DEFAULT '',
	title          TEXT NOT NULL DEFAULT '',
	model          TEXT NOT NULL DEFAULT '',
	parent_peer_id TEXT REFERENCES local_sessions(peer_id) ON DELETE SET NULL,
	parent_via     TEXT CHECK (parent_via IN ('ancestry', 'token', 'teammate')),
	woken_seq      INT  NOT NULL DEFAULT 0,
	woken_at       TEXT,
	created_at     TEXT NOT NULL,
	last_active_at TEXT NOT NULL,
	ended_at       TEXT
) STRICT;
-- One current record per process.
CREATE UNIQUE INDEX local_sessions_process ON local_sessions(boot_id, pid, proc_start)
	WHERE ended_at IS NULL AND client <> 'terminal';
CREATE UNIQUE INDEX local_sessions_terminal ON local_sessions(client) WHERE client = 'terminal';
CREATE INDEX local_sessions_parent ON local_sessions(parent_peer_id) WHERE parent_peer_id IS NOT NULL;

-- Every id a session has had, including the current one: a row for each stay of a process in
-- it. since and until are in the unit of proc_start. since is 0 when the process can have had
-- the id from its start on, until is NULL while it has it.
CREATE TABLE local_session_ids (
	stay       INTEGER PRIMARY KEY,
	client     TEXT NOT NULL,
	session_id TEXT NOT NULL,
	peer_id    TEXT NOT NULL REFERENCES local_sessions(peer_id) ON DELETE CASCADE,
	boot_id    TEXT NOT NULL DEFAULT '',
	pid        INT  NOT NULL DEFAULT 0,
	proc_start TEXT NOT NULL DEFAULT '',
	since      INT  NOT NULL DEFAULT 0,
	until      INT,
	lead_id    TEXT NOT NULL DEFAULT '', -- the session that a teammate's arguments name
	first_seen TEXT NOT NULL
) STRICT;
CREATE INDEX local_session_ids_session ON local_session_ids(client, session_id, peer_id);
CREATE INDEX local_session_ids_process ON local_session_ids(boot_id, pid, proc_start);
CREATE INDEX local_session_ids_lead ON local_session_ids(lead_id) WHERE lead_id <> '';
CREATE INDEX local_session_ids_peer ON local_session_ids(peer_id);

-- A delivery that was shown. full = 0 means it was cut.
CREATE TABLE local_shown (
	dly_id   TEXT PRIMARY KEY REFERENCES deliveries(dly_id) ON DELETE CASCADE,
	shown_at TEXT NOT NULL,
	full     INT  NOT NULL CHECK (full IN (0, 1))
) STRICT;
CREATE INDEX local_shown_cut ON local_shown(dly_id) WHERE full = 0;

-- One line to tell a session at its next hook run. ref is a msg_ or peer_ id.
CREATE TABLE local_notices (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	peer_id    TEXT NOT NULL REFERENCES local_sessions(peer_id) ON DELETE CASCADE,
	kind       TEXT NOT NULL CHECK (kind IN ('wake_failed', 'linked_parent', 'linked_child')),
	ref        TEXT NOT NULL,
	created_at TEXT NOT NULL
) STRICT;
CREATE INDEX local_notices_peer ON local_notices(peer_id, id);

-- Processes started with VECNET_LOCAL=0.
CREATE TABLE local_excluded (
	boot_id    TEXT NOT NULL,
	pid        INT  NOT NULL,
	proc_start TEXT NOT NULL,
	client     TEXT NOT NULL,
	session_id TEXT NOT NULL,
	seen_at    TEXT NOT NULL,
	PRIMARY KEY (boot_id, pid, proc_start)
) STRICT;

CREATE TABLE local_launch_tokens (
	token_hash     TEXT PRIMARY KEY,
	parent_peer_id TEXT NOT NULL REFERENCES local_sessions(peer_id) ON DELETE CASCADE,
	created_at     TEXT NOT NULL,
	expires_at     TEXT NOT NULL,
	used_at        TEXT
) STRICT;
```

- `peers.name` holds the display name and `peers.kind` is `session`, also for `terminal` and teammates.
- `meta` gains `hub_mode` = `local` and `local_machine` = the machine principal's id. The code writes them, not the migration, because an upgrade test compares `meta` row by row.
- Add no columns to `deliveries`, `events`, `messages`, `acks`: two upgrade tests compare whole rows.
- Waiting mail for a peer: `deliveries INDEXED BY deliveries_open` with `recipient = ?` and the literal `state IN ('queued','pushed')`, by `event_seq`. Cut mail: `local_shown INDEXED BY local_shown_cut CROSS JOIN deliveries`. Without `INDEXED BY` SQLite reads the peer's whole history, because vecnet keeps no planner statistics, and `state = 'queued'` cannot use that index. [tested on the real schema with 20,000 rows] Nothing is ever `pushed` locally.
- `woken_at` is set with a claim (10.3) and cleared when its 10-second check has run, so that a hub restart in between does not lose the check.

| Meaning | `deliveries.state` | `local_shown` | JSON `status` |
|---|---|---|---|
| not shown | `queued` | no row | `waiting` |
| shown, cut | `accepted` | `full = 0` | `cut` |
| shown in full | `accepted` | `full = 1` | `shown` |

**Deletion** (`PruneLocal`, at startup and hourly, in bounded slices with 50 ms between them): `events`, `deliveries`, `blob_refs`, `messages`, empty `thread_participants` and `threads`, `audit`, each older than 30 days; then rows of `reaction_ops` older than an hour, used or expired launch tokens, and records whose `ended_at` is over 30 days old **and whose peer is in no thread**, together with their `acks`, `event_retention` and `peers` rows: mail sent yesterday to a session that ended 31 days ago keeps its 30 days. `endGone` deletes exclusions of dead processes. No step writes a directory event. The order for the first group is [tested]. Two things need their own tests: deleting a session peer, and threads that have a row in `thread_history_loop_parents`, which references `threads`.

### 4.2 `0041_hosts.sql` (S3)

```sql
-- Machines that may report their sessions. Only the redeem and report
-- endpoints check credentials against these tables, so a host credential is
-- refused elsewhere.
CREATE TABLE hosts (
	host_id     TEXT PRIMARY KEY,
	label       TEXT NOT NULL,
	secret_hash TEXT NOT NULL UNIQUE,
	created_at  TEXT NOT NULL,
	last_seen   TEXT,
	revoked_at  TEXT
) STRICT;

CREATE TABLE host_invites (
	token_hash TEXT PRIMARY KEY,
	created_at TEXT NOT NULL,
	expires_at TEXT NOT NULL,
	used_at    TEXT,
	host_id    TEXT REFERENCES hosts(host_id)
) STRICT;
```

No title, path or session is ever written to the main hub's database.

## 5. Local endpoints

HTTP/1.1 over the socket. The client uses the base URL `http://vecnet-local`, which is never resolved.

### 5.1 Rules for every request

| Header | Value |
|---|---|
| `Authorization` | `Bearer <contents of credential>` |
| `Vecnet-Local-API` | `1` |
| `Vecnet-Local-Caller` | who is calling, where the table in 5.2 says "caller" |

`Vecnet-Local-Caller` is one of:

| Value | Sent by | Session |
|---|---|---|
| `mcp claude` | Claude's MCP server | the current session of the nearest `claude` ancestor of the connecting process |
| `mcp agy <root> <conversation>` | agy's MCP server | `antigravity.google/root_conversation_id` (or `antigravity.google/conversation_id` if that is absent) and `antigravity.google/conversation_id` from the call's `_meta`. [tested, agy 1.6.1 to 1.6.3] `<root>` must be the conversation whose lock the nearest `agy` ancestor holds. |
| `shell` | `vecnet local` commands | the current session of the nearest client ancestor; the `terminal` peer if there is none |

The hub resolves the header to one peer **before** the handler runs, and hands hub methods this caller:

```go
auth.Caller{Kind: "peer", PrincipalID: machine, PeerID: peer, PeerKind: "session"}
```

- `CredentialID` stays empty and `TouchReachability` is not called. Both would break things, such as a write on every request.
- A teammate resolves to its lead, as §4.5 asks: the session that it is linked to (10.4). Without a link it is the one with the id in `--parent-session-id`: a running one first, then one that has the id now, then the last used. If the lead has no record: 409 `session_not_registered`.
- A teammate, and an agy call whose conversation differs from its root, is a **sub-caller**. It can send, reply, read a thread and ask who it is. `/inbox` and `/wait` answer 403 `not_main_session`. An in-process Claude subagent cannot be told apart from its root; the description of `vecnet_inbox` says that only the main agent should call it.
- `/hook`, `/shown`, `/exclude` and the registering part of `/waiter` run under `context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)`. `/hook` gives its lease back if the client has gone.
- Requests that may register a session run one at a time for each client process, in order of arrival. Otherwise a slow one could overwrite a later `/clear`.
- A pid of 0 or less (the kernel cannot translate it) is refused, never treated as a terminal. A shell in its own pid namespace arrives with its pid outside, so it is resolved like any other. [tested with `bwrap --unshare-pid`]
- Times are UTC with milliseconds, as elsewhere in vecnet. Every 200 body has `"api": 1`.
- A body may be 256 KiB. Unknown fields are ignored.

Errors use the existing envelope:

```json
{"error": {"code": "ambiguous_address", "message": "…", "details": {}}}
```

Any endpoint can answer:

| Status | Code | When |
|---|---|---|
| 401 | `unauthenticated` | wrong or missing credential |
| 409 | `api_unsupported` | API number not supported; `details: {"min": 1, "max": 1}` |
| 400 | `invalid_body` | not JSON, or a field of the wrong type |
| 422 | `invalid_value` | a bad value; `details.field` names it |
| 413 | `payload_too_large` | body or text too long |
| 500 | `internal` | |
| 503 | `storage_busy` | `retry_after_seconds`; a write waited too long for its turn. A send may be repeated with the same `key` |

Endpoints marked "caller" can also answer:

| Status | Code | When |
|---|---|---|
| 403 | `caller_unknown` | the calling process cannot be identified |
| 403 | `opted_out` | the session runs with `VECNET_LOCAL=0` |
| 403 | `unsupported_client` | the nearest client is Codex or pi (until stage 4) |
| 409 | `session_not_registered` | the client process has no record yet |
| 409 | `hidden_conversation` | an agy conversation that is no longer on screen; not from `/wait` |
| 403 | `not_main_session` | a sub-caller, from `/inbox` and `/wait` only |

### 5.2 Index

| Method and path | Peer named by | Stage |
|---|---|---|
| `POST /v1/local/hook` | body and process | S1 |
| `POST /v1/local/shown` | body `peer` | S1 |
| `POST /v1/local/exclude` | process | S1 |
| `POST /v1/local/waiter` | body and process | S1 |
| `POST /v1/local/wait` | caller | S1 |
| `GET /v1/local/whoami` | caller | S1 |
| `POST /v1/local/send` | caller | S1 |
| `POST /v1/local/reply` | caller | S1 |
| `GET /v1/local/inbox` | caller | S1 |
| `GET /v1/local/thread?id=` | caller | S1 |
| `POST /v1/local/launch-token` | caller | S2 |
| `GET /v1/local/sessions` | none; caller optional | S1 |
| `GET /v1/local/status` | none | S1 |
| `GET /v1/local/log` | none; caller optional | S1 |

The last three are the only ones that name no peer. `sessions` and `log` refuse a caller that opted out (403 `opted_out`), and answer every other one, also one that cannot be resolved. This is what a person expects of `VECNET_LOCAL=0`, and no security boundary (§3.3). Only `log` returns message text, and no MCP tool exposes it. Every other path is 404 `not_found`, also one that is not clean (`//`, `..`) and `OPTIONS *`. A client has 3 s to send its body.

### 5.3 `POST /v1/local/hook`

Registers the session if allowed, and returns what to show.

```json
{
  "client": "claude",
  "event": "prompt",
  "session_id": "0b6cf2a4-5a0f-4a53-9c1e-3f6f3a1d2b11",
  "source": "",
  "client_dir": "/home/u/.claude",
  "cwd": "/work/app",
  "title": "",
  "model": "",
  "tmux_pane": "",
  "continuation": false,
  "termination": "",
  "launch_token": "",
  "background": false,
  "teammate": false,
  "retry": false
}
```

| Field | Values |
|---|---|
| `client` | `claude`, `agy`; from the installed `--client`, never from the environment |
| `event` | `session-start`, `prompt`, `tool`, `stop` |
| `source` | Claude `SessionStart` only: `startup`, `resume`, `clear`, `compact`, `fork`. A `/resume` in an open window says `resume`, a `/branch` says `fork` [recorded with 2.1.318, 2.1.322, 2.1.333 and 2.1.357] |
| `client_dir` | Claude: `$CLAUDE_CONFIG_DIR`, else `~/.claude`. agy: empty; the hub takes it from the lock's path. |
| `title` | Claude `session_title`, if present |
| `model` | Claude `model`, agy `modelName`, if present |
| `tmux_pane` | agy: `$TMUX_PANE`. Claude: empty; the hub reads the session row. |
| `continuation`, `termination` | agy `Stop`: `continuationActive`, `terminationReason` |
| `launch_token` | `$VECNET_LAUNCH` (S2; S1 sends it empty) |
| `background` | Claude `Stop` only: true when `background_tasks` has a `running` entry of the type `subagent` or `teammate`. Without the list, or with one in another format, false. [recorded with 2.1.318, 2.1.322, 2.1.333 and 2.1.357] |
| `teammate` | Claude `Stop` only: true when one of these entries is a `teammate`. |
| `retry` | `/waiter` only: true on every attempt but the first (5.6) |

The agy events map as: `SessionStart` to `session-start`; `PreInvocation` to `prompt` when `invocationNum` is 0 and `lastUserInput` is not blank, else `tool`; `Stop` to `stop`. The CLI sends **nothing** for a Claude payload with an `agent_id`, an agy payload whose `rootConversationId` differs from `conversationId`, or a payload it cannot parse or that has no valid id.

200:

```json
{
  "api": 1,
  "registered": true,
  "peer": "peer_01J00000000000000000000000",
  "address": "claude:0b6cf2a4-5a0f-4a53-9c1e-3f6f3a1d2b11",
  "name": "astral-golem-k3x9",
  "lease": "b1946ac92492d234",
  "messages": [
    {
      "message_id": "msg_01J00000000000000000000001",
      "thread_id": "thr_01J00000000000000000000002",
      "delivery_id": "dly_01J00000000000000000000003",
      "in_reply_to": null,
      "from": "agy:17621bcb-c948-4467-97ca-4cccc6891785",
      "from_name": "quiet-lantern-m2d7",
      "to": "claude:0b6cf2a4-5a0f-4a53-9c1e-3f6f3a1d2b11",
      "hold": false,
      "sent_at": "2026-12-24T10:00:00.000Z",
      "text": "Can you check the migration?",
      "truncated": false,
      "status": "waiting"
    }
  ],
  "more": 0,
  "notices": [{"id": 12, "text": "vecnet local: …"}],
  "ask_wait": false
}
```

- `registered: false` with empty lists means: stay silent. It covers a hidden agy conversation, a teammate, an excluded process, and a tool hook from an unknown session.
- `messages` is empty for `session-start`, and for `stop` when the client is Claude. At agy `stop` there are messages only when `termination` is `NO_TOOL_CALL`, agy's normal end, and never one that a `stop` already returned since the session's last `prompt`, unless the `/shown` of that run, or of a later one that got it too, left it out. A `/shown` that comes after another run took the lease does not count for this.
- The hub counts in memory how often it wrote a delivery to a hook that then sent no `/shown`. After three times hooks leave that delivery out for 10 minutes. It stays in the inbox, and `storage_error` in 5.12 says why, if a write failed. The same count applies to a notice. An answer whose client had already gone does not count.
- `notices` holds at most 5, oldest first. One with id 0 is not stored; it names what came with a prompt that may have been cancelled (10.6) and is the first. It is empty for `session-start`, and for `stop` unless there are messages too, so a notice never continues a turn by itself.
- At most 8 messages, oldest first. `text` is at most 4,096 bytes; `truncated` is true when the stored text is longer. `more` counts the rest.
- `lease` is empty when there is nothing to show. While a lease is held (2 seconds, in memory) other runs for that peer get empty lists.
- `ask_wait` is true only for an interactive agy session at `stop`, with `continuation` false, `termination` `NO_TOOL_CALL`, a link in either direction or at least one message, no wait pending for the current conversation, fewer than 64 waits in that process, and a running `vecnet local mcp` below that process (`Tree.HasServer`): a session that was open before `enable` may have the hooks but not the tool. It is false for the first 60 seconds after the hub started, while waits reconnect. After three requests that no wait of that process has followed, there is none until it has parked one or sends a `session-start`: the agent may not have the tool, and each request costs a call of its model.
- A run that shows nothing and changes no field writes nothing.

### 5.4 `POST /v1/local/shown`

```json
{
  "peer": "peer_01J00000000000000000000000",
  "lease": "b1946ac92492d234",
  "items": [{"delivery_id": "dly_01J00000000000000000000003", "full": true}],
  "notices": [12]
}
```

204. Sent only after the text was written in full. `full` is true only if the whole stored text was shown; it can go from false to true, never back. An expired lease is still accepted, because the messages were shown. 403 `not_your_peer` if a delivery belongs to another peer; then nothing is recorded.

### 5.5 `POST /v1/local/exclude`

```json
{"client": "claude", "session_id": "0b6cf2a4-5a0f-4a53-9c1e-3f6f3a1d2b11"}
```

204. The CLI sends this instead of a hook request when `VECNET_LOCAL` is `0`. A waiter then sends nothing. It ends the process's record if it has one. `sessions` and the host report leave out any session named by an exclusion whose process is alive. Until that process ends, the session is not named as a parent or a candidate either, and its ids are `unknown_address`.

### 5.6 `POST /v1/local/waiter` and `POST /v1/local/wait`

`waiter` takes the body of `/hook` (Claude only) and registers in the same way, because it starts in parallel with the answering hook. `wait` takes `{}` and a caller (`mcp agy …` only; others get 422 `invalid_value`).

- A waiter sends its hook's event only on its **first** attempt. Every later one sends `event: "stop"` and an empty `source`. Otherwise a retry after `/clear` would carry the old id with `session-start`, and 10.1 step 3 would make that id current again.
- Every later attempt also sends `retry: true`. The session has done nothing then, so its last activity stays as it is. A hub that does not know the field ignores it, and a waiter that does not send it counts as activity.
- `/waiter` parks on the process even when it has no record yet: after `enable` during a turn, the stop hook arms before any prompt has registered the session.

Both hold the response open with no time limit, and answer 200:

```json
{"api": 1, "result": "wake", "retry_ms": 0}
```

| `result` | Meaning | Waiter | `vecnet_wait` |
|---|---|---|---|
| `wake` | a message is waiting and was claimed for this wake | print the pointer to stderr, exit 42 | return the pointer |
| `not_needed` | headless, teammate, or another wait already serves this session | exit 0 | return the "already waiting" text |
| `restart` | the hub is restarting | reconnect after `retry_ms` | reconnect |

A lost connection is treated as `restart` with backoff from 1 to 30 seconds. On 401 the client reads the credential again and retries the same way, because `enable` may just have replaced it; a waiter exits 0 after three 401s with an unchanged file. On `api_unsupported` a waiter exits 0 at once: that answer does not change, and the waiter of a newer version needs its lock. If `max` is below its own number, the hub is the older one and about to be replaced, and the waiter tries again as after a lost connection. A `vecnet_wait` ends on `api_unsupported` in both cases, with the message of 9.4 as its error. A wait from a hidden agy conversation stays open, is not a route, and is answered only if that conversation becomes current again.

### 5.7 `GET /v1/local/whoami`

```json
{
  "api": 1,
  "address": "agy:17621bcb-c948-4467-97ca-4cccc6891785",
  "name": "quiet-lantern-m2d7",
  "client": "agy",
  "parent": null,
  "wake": true
}
```

### 5.8 `POST /v1/local/send` and `POST /v1/local/reply`

```json
{"to": "agy:17621bcb", "text": "Can you check the migration?", "hold": false, "key": "5f2b7c0e9a"}
```

```json
{"message_id": "msg_01J00000000000000000000001", "text": "Done.", "hold": false, "key": "91c4e07ab2"}
```

`key` is a random string the client makes for each call; repeating a call with the same key does not send twice. 200 for both:

```json
{
  "api": 1,
  "message_id": "msg_01J00000000000000000000004",
  "thread_id": "thr_01J00000000000000000000005",
  "to": "agy:17621bcb-c948-4467-97ca-4cccc6891785",
  "to_name": "quiet-lantern-m2d7",
  "stored": true,
  "next": "waking"
}
```

`next` is one of the five strings in 9.1. A send with `hold` never says `waking`. It uses state and route read just **before** the message is stored, because storing it starts the wake, which ends the route. For 10 seconds after a claim, a session that still reads as idle gives `arriving between steps`, because the state file lags behind the wake. This ends early when a new wait is parked for the session and its last `prompt` event is at least 2 seconds old: then the woken turn is over.

`content.text` in a hub error becomes the field `text`.

| Status | Code | Details |
|---|---|---|
| 404 | `unknown_address` | |
| 409 | `ambiguous_address` | `{"candidates": [{"address": "…", "name": "…", "state": "idle", "cwd": "…", "pid": 4242}]}` |
| 422 | `self_address` | |
| 422 | `not_addressable` | a teammate |
| 404 | `no_parent` | `parent` without a link |
| 404 | `not_found` | reply to a message this session cannot see; the hub's `unknown_thread` and `not_participant` become this |
| 422 | `max_depth_exceeded`, `thread_budget_exhausted` | text from 9.4 |
| 429 | `rate_limited` | `retry_after_seconds` |
| 429 | `upload_quota_exceeded` | `retry_after_seconds`; the hub's daily limit on long texts |

### 5.9 `GET /v1/local/inbox`

Everything not yet shown in full, oldest first, with complete text.

```json
{"api": 1, "peer": "peer_01J00000000000000000000000", "lease": "b1946ac92492d234", "messages": [], "more": 0}
```

Messages have the shape in 5.3, with `status` `waiting` or `cut`. `truncated` is true only when the stored full text cannot be read whole; `text` is then its start. At most 32 KiB of text, but always at least one message. Such cut messages have 32 KiB of their own, so that they do not hide the mail behind them.

It takes the same lease as `/hook`, so the tool hook of the same call does not show the message again. If a hook holds the lease, it waits up to 2 seconds, then reads. The client sends `/shown` only for messages it really handed over, with `full: true` unless the message had `truncated` true: the CLI after printing them, the MCP server after its answer was written, and not when the call was cancelled.

### 5.10 `GET /v1/local/thread?id=<msg_ or thr_ id>&after=<msg_ id>`

```json
{"api": 1, "thread_id": "thr_01J00000000000000000000002", "messages": [], "next_after": null}
```

Same message shape, original line breaks, complete text, 32 KiB per page. `delivery_id` is present only on messages sent to the caller. `status` is the recipient's. This is where a sender sees whether its message was shown. A `msg_` id is resolved to its thread first. Reading a thread does not mark anything as shown. 404 `not_found` for a thread the caller is not in.

### 5.11 `GET /v1/local/sessions?all=1`

```json
{
  "api": 1,
  "you": "claude:0b6cf2a4-5a0f-4a53-9c1e-3f6f3a1d2b11",
  "sessions": [
    {
      "address": "agy:17621bcb-c948-4467-97ca-4cccc6891785",
      "client": "agy",
      "id": "17621bcb-c948-4467-97ca-4cccc6891785",
      "name": "quiet-lantern-m2d7",
      "unnamed": true,
      "title": "Fix the importer",
      "state": "idle",
      "wake": true,
      "headless": false,
      "addressable": true,
      "ambiguous": false,
      "cwd": "/work/app",
      "model": "",
      "version": "",
      "pid": 4242,
      "tmux_pane": "%3",
      "parent": null,
      "last_active_at": "2026-12-24T10:00:00.000Z",
      "ended_at": null
    }
  ]
}
```

Running first, then by last activity. Without `all`, sessions that stopped over 7 days ago are left out. `terminal` is never listed. `you` is null when no caller was sent or it could not be resolved. `parent` is an address.

### 5.12 `GET /v1/local/status`

```json
{
  "api": 1,
  "version": "0.3.0",
  "started_at": "2026-12-24T09:00:00.000Z",
  "sessions": {"running": 3, "listed": 5},
  "formats": {"claude": "ok", "agy": "unsupported version"},
  "updates": {"auto": true, "state": "current", "latest": "0.3.0", "checked_at": "2026-12-24T09:01:00.000Z", "reason": "", "failed_version": "", "failed_reason": ""},
  "web": {"list": false, "state": "off", "hub_url": "", "host_id": "", "last_report_at": null},
  "config_error": "",
  "storage_error": ""
}
```

- `formats` is `ok`, `unsupported version`, or empty if no such session has been read. A Claude row without a status leaves it empty, but is `unsupported version` when the session is not headless and was last active over a minute ago.
- `updates.state`: `off`, `current`, `installing`, `failed`, `unavailable` (then `reason` begins with a `selfupdate.Reason…` code). When several apply, `installing` comes first, until the job has ended, then `off` while updates are off, then `unavailable`, then `failed`. `reason` has all that is wrong, joined with `; `: the error of the last update, which command after an update failed, why a newer package on disk is not started, and since when npm could not be asked. The last two stay until the next look or check succeeds, with `off` too. A failed check leaves the state `current` until npm has not answered for 24 hours, counted from the start of the hub if it never did, and is then `failed`. Their texts are fixed ones with the kind of the error, without addresses and without what a program printed; the error of an update can quote what the new program printed when it did not run.
- `web.state` (S3; S1 always sends `off`): `off`, `reporting`, `retrying`, `refused`, `hub_moved`, `no_credential`.
- `storage_error` is the last failed database write, empty again after the next one that succeeds.
- The CLI adds the unit state, the installed clients from `install.json`, `TextAgyStatus` when agy is installed, and whether lingering is on.
- When the CLI is newer than `version`, it adds a line that names both and `vecnet local enable --write`. It adds none when the hub is newer, or when one of the two is no release version.

### 5.13 `GET /v1/local/log?limit=50`

```json
{"api": 1, "messages": []}
```

Newest last, all sessions, message shape of 5.3 without `delivery_id`. `limit` is 1 to 500, default 50.

### 5.14 `POST /v1/local/launch-token` (S2)

Request `{}`. 200:

```json
{"api": 1, "token": "vn_launch_…", "expires_at": "2026-12-24T11:00:00.000Z"}
```

403 `not_a_session` when the caller is `terminal`.

## 6. Host endpoints on the main hub (S3)

`HostReport`, `HostSession`, `Host` and `HostInvite` are defined only in `internal/opapi/hosts.go`. In `--local` mode none of these routes exist.

| Method and path | Credential | Success |
|---|---|---|
| `POST /v1/hosts/enrol` | the invite, in the body | 200 |
| `POST /v1/hosts/report` | `Bearer vn_host_…` | 204 |
| `POST /v1/admin/hosts/invites` | operator | 201 |
| `GET /v1/admin/hosts` | operator | 200 |
| `GET /v1/admin/hosts/{id}` | operator | 200 |
| `DELETE /v1/admin/hosts/{id}` | operator | 204 |

**Redeem.** Strict body. Sets `Cache-Control: no-store`.

```json
{"token": "vn_hostinvite_…", "label": "workstation"}
```

```json
{"host_id": "host_01J00000000000000000000000", "secret": "vn_host_…"}
```

401 `unauthenticated` for an unknown or used invite; 410 `host_invite_expired`; 422 `invalid_value` for a label that is empty or over 100 characters. In a label, at redeem and in a report, the hub masks credentials (`logging.Redact`) before it checks the length and stores it.

**Report.** Unknown fields are ignored, because a machine may run a newer release than the hub.

```json
{
  "version": "0.3.0",
  "label": "workstation",
  "now": "2026-12-24T10:00:02.000Z",
  "total": 1,
  "sessions": [
    {
      "key": "peer_01J00000000000000000000000",
      "client": "claude",
      "id": "0b6cf2a4-5a0f-4a53-9c1e-3f6f3a1d2b11",
      "name": "astral-golem-k3x9",
      "unnamed": true,
      "title": "Fix the importer",
      "cwd": "/work/app",
      "model": "",
      "state": "working",
      "last_activity": "2026-12-24T10:00:00.000Z",
      "parent": null
    }
  ]
}
```

- `key` is the local peer id. It is unique where a client's id is not (§4.4), and `parent` refers to a `key`. The page must never link it to the main hub's directory.
- `label` is the machine's hostname. It is only a label; the `host_id` identifies the machine.
- `total` is the count before cutting to 200 sessions and 256 KiB. `now` lets the hub correct for clock difference.
- The hub cuts `label` to 100 characters, `title` to 200, `cwd` to 1,024 bytes and the other strings to 200, and maps an unknown `state` to empty. An empty `label` keeps the stored one. The machine applies the same limits, with `(*HostReport).Clip`.
- Switching off sends this body once with `"total": 0, "sessions": []`.
- The hub takes one report per host per second. A faster one is 429 `rate_limited` with `retry_after_seconds` 1, checked after the credential and before the body is read. It changes and publishes nothing. Without this a faulty machine could fill the operator's activity queue, which holds 64 entries.
- Errors: 401 `unauthenticated` (unknown or revoked), 429 `rate_limited`, 400 `invalid_body`, 422 `invalid_value` (over 200 sessions), 413 `payload_too_large`, 410 `hub_moved`.
- A hub without these routes also answers 401, so the reporter keeps its credential on 401 and retries every 10 minutes. On 410 it stops until the next `enable --web`. On any other failure it backs off from 2 to 60 seconds.

**Invite.** Optional body `{"ttl_seconds": 86400}`: 60 seconds to 7 days, default 24 hours.

```json
{
  "token": "vn_hostinvite_…",
  "expires_at": "2026-12-25T10:00:00.000Z",
  "command": "printf %s 'vn_hostinvite_…' | vecnet local enable --web --hub https://hub.example --token - --write"
}
```

The CLI and the page print `command` as it is. Only the hub builds it.

**Read.** The list is `{"now": …, "hosts": [host]}` and one host is `{"now": …, "host": host}`; 404 `unknown_host`.

```json
{
  "host_id": "host_01J00000000000000000000000",
  "label": "workstation",
  "online": true,
  "created_at": "2026-12-01T08:00:00.000Z",
  "last_seen": "2026-12-24T10:00:02.000Z",
  "received_at": "2026-12-24T10:00:02.000Z",
  "version": "0.3.0",
  "total": 1,
  "sessions": []
}
```

`online` is computed at read time: a report in the last 90 seconds. Offline hosts have `sessions: []` and `received_at: null`. Revoked hosts are left out.

**Activity stream.** `event: host` with `{"host_id": "host_…", "at": "…"}`. Published when a report changes anything except times, on going offline, and on revoke.

**Audit actions:** `host_invite`, `host_enrol`, `host_revoke`. Reports are not audited.

## 7. Go names that cross files

### 7.1 `internal/localapi`

```go
package localapi

const (
	API    = 1 // sent by clients
	MinAPI = 1 // oldest the hub accepts; stays at the previous minor release's value

	HeaderAPI    = "Vecnet-Local-API"
	HeaderCaller = "Vecnet-Local-Caller"

	EnvOptOut = "VECNET_LOCAL"  // "0" keeps a session out
	EnvLaunch = "VECNET_LAUNCH" // launch token (S2)

	ClientClaude   = "claude"
	ClientAgy      = "agy"
	ClientCodex    = "codex"
	ClientPi       = "pi"
	ClientTerminal = "terminal"
)

type State string

const (
	StateUnknown    State = "" // the client's file could not be read
	StateWorking    State = "working"
	StateIdle       State = "idle"
	StateWaiting    State = "waiting"
	StateNotRunning State = "not_running"
)

type Paths struct {
	Home, Dir, DB, Socket, Lock, Credential, Install, InstallLock, Update, Host, Waiters, Config, Unit string
}

func PathsFor(home string) (Paths, error) // home must be absolute; checks the socket length

type UpdateFile struct { // update.json, section 3.3
	LastVersion, RepairedVersion, FailedVersion, FailedAt, FailedReason, StartingVersion, StartError, StartErrorVersion string
}

func (p Paths) ReadUpdate() (UpdateFile, error)

func ValidSessionID(s string) bool // ^[A-Za-z0-9._-]{1,128}$, so never contains ':'
func Address(client, id string) string

// NextFor is §5.5. route: a wait is parked for the session now.
func NextFor(s State, route, hold bool) string

type Caller string

const (
	CallerNone      Caller = ""
	CallerShell     Caller = "shell"
	CallerClaudeMCP Caller = "mcp claude"
)

func CallerAgyMCP(root, conversation string) Caller // root falls back to conversation when empty

// The results of a wait (5.6).
const (
	WaitWake      = "wake"
	WaitNotNeeded = "not_needed"
	WaitRestart   = "restart"
)

type Error struct {
	Status        int
	Code, Message string
	Details       map[string]any
}

func (e *Error) Error() string

var ErrDown = errors.New("the local hub is not running")

type Client struct{ /* unexported */ }

// Dial reads the credential and builds a client. Call it for every request
// from a long-lived process: the credential may have been replaced.
func Dial(p Paths) (*Client, error)
func (c *Client) Do(ctx context.Context, method, path string, caller Caller, in, out any) error

// ErrUnsure: the hub may have stored a message, but did not say so.
var ErrUnsure = errors.New(TextSendUnsure)

// Store sends to /send or /reply. When the answer does not say "stored" although
// the hub may have the message, it asks once more with the same key. Each attempt
// may take limit. Any error but ErrUnsure means that nothing was stored.
func Store(ctx context.Context, p Paths, limit time.Duration, path string, caller Caller, in any) (SendResponse, error)
```

Types, with the JSON of section 5: `HookRequest`, `HookResponse`, `Message`, `Notice`, `ShownRequest`, `ShownItem`, `ExcludeRequest`, `WaitResponse`, `Whoami`, `SendRequest`, `ReplyRequest`, `SendResponse`, `Inbox`, `Thread`, `SessionList`, `Session`, `Candidate`, `Status`, `Log`, `LaunchToken`. `Session` also has `Peer` and `ParentPeer` (`json:"-"`), which `Service.Sessions` fills for the host report and never sends. S2 adds `ValidLaunchToken(s string) bool`.

The client never uses a proxy and never follows redirects. `ErrDown` covers a missing credential, a missing socket and a refused connection.

### 7.2 `internal/clientproc`, `internal/agystate`, `internal/localsock`, `internal/localconfig`, `internal/jsonsplice`

```go
package clientproc

type ID struct {
	PID         int
	Start, Boot string
}

func (id ID) Key() string // "<boot>/<pid>/<start>"; also the wake key of a process

type Tree struct {
	Root  string       // "/proc" in production, a fake tree in tests
	Clock func() int64 // for Now; nil is the clock of the system
}

func System() Tree
func (t Tree) ID(pid int) (ID, bool)
func (t Tree) Alive(id ID) bool
func (t Tree) Now() int64 // the time since boot in the unit of ID.Start, 0 when it cannot be read
func (t Tree) Parent(pid int) int
func (t Tree) Client(pid int) string // localapi.Client…, "" when not a client
// Nearest walks up from pid itself, at most 1,024 steps, to the first of the wanted clients.
func (t Tree) Nearest(pid int, want ...string) (ID, string, bool)
// NoClient reports that no process from pid up is a client. It is false when one cannot be read,
// so it tells a plain terminal from a caller that Nearest could not place.
func (t Tree) NoClient(pid int) bool
func (t Tree) WaitExit(ctx context.Context, id ID) error

type Launch struct {
	Headless                 bool
	Unattended               bool   // Claude with --init-only or --sdk-url: nobody sits in front of it either
	Daemon                   bool   // Claude's background daemon: a walk stops here (S2)
	AgentID, ParentSessionID string // Claude teammate
}

func (t Tree) Launch(pid int, client string) (Launch, error)
// StdoutIsTerminal reads the link /proc/<pid>/fd/1: true for /dev/pts/N and
// /dev/tty*, false for anything else or when it cannot be read.
func (t Tree) StdoutIsTerminal(pid int) bool
// HasServer reports a `vecnet local mcp` below pid, at most three levels
// down and not below another client (task/*/children). True when no children
// file can be read.
func (t Tree) HasServer(pid int) bool
// Namespaces counts the pids in the NSpid line of status: 1 for a process in
// the hub's own process namespace, 0 when that cannot be told. (S2)
func (t Tree) Namespaces(pid int) int
// Env returns only the named variables a process started with. (S3)
func (t Tree) Env(pid int, names ...string) (vars map[string]string, ok bool)
type Candidate struct { PID int; Client string }
func (t Tree) Candidates() ([]Candidate, error) // S3: every claude and agy process

type ClaudeRow struct{ SessionID, Cwd, Status, Version, Name, Tmux string } // S3 adds Updated time.Time

// ErrFormat means the file exists but is not in a known format.
var ErrFormat = errors.New("unsupported version")

// ClaudeRow is fs.ErrNotExist also for a row that an earlier process with the same pid left behind.
func (t Tree) ClaudeRow(configDir string, id ID) (ClaudeRow, error)
func ClaudeState(status string) localapi.State // busy, idle, shell, waiting; else unknown

// AgyConversation returns the conversation whose presence lock pid holds and
// agy's data directory, taken from the lock's path.
func (t Tree) AgyConversation(pid int) (id, dataDir string, ok bool)
```

```go
package agystate

type Row struct{ Title, Status string } // S3 adds Updated time.Time

// ErrFormat means the database exists but is not in a known format.
var ErrFormat = errors.New("unsupported version")

func Read(ctx context.Context, dataDir, conversationID string) (Row, error)
func State(status string) localapi.State // CASCADE_RUN_STATUS_RUNNING, …_IDLE; else unknown
```

```go
package localsock

func Listen(path string, uid int) (net.Listener, error) // closes connections from other users
func ConnContext(ctx context.Context, c net.Conn) context.Context // for http.Server.ConnContext
func PeerPID(ctx context.Context) int
func WithPID(ctx context.Context, pid int) context.Context // tests
```

```go
package localconfig

type Config struct{ UpdatesAuto, WebList bool }

func Load(path string) (Config, error)          // missing file: zero value, no error
func Set(path, key string, value bool) error    // key: "updates.auto" or "web.list"
```

```go
package jsonsplice

// A path step is a string (object member) or an int (array index). An index
// must exist; missing members on the way are created and named in created, as
// "hooks.Stop". All four return src unchanged, byte for byte, when there is
// nothing to do, and re-parse the result before returning it.
func SetMember(src []byte, path []any, value []byte) (out []byte, created []string, err error) // or replaces the element at a final index
func RemoveMember(src []byte, path []any) ([]byte, error)
func AppendElement(src []byte, path []any, value []byte) (out []byte, created []string, err error)
func RemoveElements(src []byte, path []any, match func(element []byte) bool) ([]byte, error)
func Split(created string) []any // "hooks.Stop" gives {"hooks", "Stop"}
```

- A Claude process has `comm` = `claude`, or an executable (without ` (deleted)`) in a `claude/versions` directory whose `argv[0]` base name equals the executable's or starts with `claude`. Teammate panes have the version as `comm`, and the same executable also runs as `ugrep`. agy matches by `comm` or executable name, as `agyProcNamed` does.
- Claude is headless with `-p` or `--print`, or with `--input-format` or `--output-format`: programs that embed Claude pass those without `-p`. agy is headless with `-p`, `--print` or `--prompt` (one or two dashes, with or without `=value`), with `--input-format stream-json` (one or two dashes), or with `acp` as its command: the first argument that is neither a flag nor the value of one, so also after other flags and after `--`. `--input-format text`, `--output-format` alone, `-i` and `--prompt-interactive` open its terminal UI and are not headless. [tested, 1.6.4; `--input-format stream-json` only together with `--output-format stream-json`] `echo x | agy` also ends by itself, which the arguments do not show: a known limit. `headless` comes from these arguments alone (§4.1). Whether a waiter may be armed also needs `StdoutIsTerminal`, and neither `--init-only` nor `--sdk-url`.
- `Launch.Daemon`: `argv[1]` is `daemon` or `--bg-pty-host` **[read]**; S2 Task 1 probes it.
- `agystate` opens with `mode=ro&readonly_shm=1` when the `-wal` file exists, otherwise with `mode=ro&immutable=1`: a plain read-only open leaves two new files in agy's directory, and one beside a `-wal` file without its `-shm` file leaves one. [tested with the Go driver]
- `ClaudeRow` copies the final permission rule of lane `cli-claude-registration`. A refused or unknown row leaves fields blank and never stops registration.
- agy's columns are `conversation_id`, `title`, `status` in table `conversation_summaries` [tested, 1.6.3 schema].

### 7.3 `internal/localhub`

```go
package localhub

type Options struct {
	Hub     *hub.Hub
	Machine string // the machine principal
	Paths   localapi.Paths
	Tree    clientproc.Tree
	Version string
	Stop    <-chan struct{} // closed when the server shuts down
	Update  *selfupdate.Service // nil when updates cannot run
	Sibling string // the vecnet beside this hub, for the commands after an update
	Poll, WakeCheck time.Duration // 0 means 2 s and 10 s
	Run     func(ctx context.Context, name string, args ...string) ([]byte, error) // nil runs the program
}

type Service struct{ /* unexported */ }

func New(o Options) *Service
func (s *Service) Run(ctx context.Context)
func (s *Service) RunUpdates(ctx context.Context) // the commands after an update, then RunAuto

// Caller is one resolved session. Hidden is true only for an agy
// conversation that is not on screen; Sub for a teammate and an agy subagent.
type Caller struct {
	Peer, Client, SessionID string
	Proc                    clientproc.ID
	Hidden, Sub             bool
}

func (s *Service) Caller(ctx context.Context, pid int, header localapi.Caller) (Caller, error)

func (s *Service) Hook(ctx context.Context, pid int, r localapi.HookRequest) (localapi.HookResponse, error)
func (s *Service) Shown(ctx context.Context, r localapi.ShownRequest) error
func (s *Service) Exclude(ctx context.Context, pid int, r localapi.ExcludeRequest) error
func (s *Service) Waiter(ctx context.Context, pid int, r localapi.HookRequest) (localapi.WaitResponse, error)
func (s *Service) Wait(ctx context.Context, c Caller) (localapi.WaitResponse, error)
func (s *Service) Whoami(ctx context.Context, c Caller) (localapi.Whoami, error)
func (s *Service) Send(ctx context.Context, c Caller, r localapi.SendRequest) (localapi.SendResponse, error)
func (s *Service) Reply(ctx context.Context, c Caller, r localapi.ReplyRequest) (localapi.SendResponse, error)
func (s *Service) Inbox(ctx context.Context, c Caller) (localapi.Inbox, error)
func (s *Service) Thread(ctx context.Context, c Caller, id, after string) (localapi.Thread, error)
func (s *Service) Sessions(ctx context.Context, all bool) ([]localapi.Session, error)
func (s *Service) Status(ctx context.Context) (localapi.Status, error)
func (s *Service) Log(ctx context.Context, limit int) ([]localapi.Message, error)
func (s *Service) LaunchToken(ctx context.Context, c Caller) (localapi.LaunchToken, error) // S2
```

Internal seams between stages, both called inside the registering transaction:

```go
// links.go. S1 ships a version that only handles teammates; S2 replaces the body.
// It runs once, when a record is created.
func (s *Service) link(ctx context.Context, tx *sql.Tx, child record, launch clientproc.Launch, token string) error

// registry.go. The scan (S3) calls it with foundBy "scan", which may create a
// record but never change the id of an existing one.
func (s *Service) register(ctx context.Context, tx *sql.Tx, r registration, foundBy string) (record, error)

// registry.go. The 60-second check of 10.1; the scan calls it every 10 s.
func (s *Service) endGone(ctx context.Context) error
```

`registration` has a last-activity time: the scan passes the client's own, because a session idle for days must not look active when it is first found. `register(…, "scan")` does nothing for a process that already has a current record. For a record that exists, `register` calls S2's `linkToken` (10.4).

Errors are `*hub.APIError` from `hub.E`, with the codes of section 5.

### 7.4 Hub, HTTP, updates, unit

```go
package hub

const LocalRetention = 30 * 24 * time.Hour

func LocalConfig(dataDir string) Config

// CheckMode keeps local and main databases apart. Call it after the store is
// open and before New, in both modes.
func CheckMode(ctx context.Context, db *store.DB, local bool) error

func (h *Hub) EnsureMachine(ctx context.Context) (prnID string, err error)
func (h *Hub) ReissueMachine(ctx context.Context, prnID string) (secret string, err error)
func (h *Hub) InsertLocalPeer(ctx context.Context, tx *sql.Tx, prnID, name string) (peerID string, err error)
// AcceptShownTx moves the peer's queued deliveries to accepted, appends each
// sender's receipt and returns the peers to notify after commit.
func (h *Hub) AcceptShownTx(ctx context.Context, tx *sql.Tx, peerID string, deliveries []string) (notify []string, err error)
// FullText joins text that was spilled to the blob store.
func (h *Hub) FullText(ctx context.Context, c auth.Caller, m envelope.Message) (string, error)
func (h *Hub) PruneLocal(ctx context.Context) error

// S3, hosts.go
func (h *Hub) CreateHostInvite(ctx context.Context, ttl time.Duration) (opapi.HostInvite, error)
func (h *Hub) RedeemHostInvite(ctx context.Context, token, label string) (hostID, secret string, err error)
func (h *Hub) AuthenticateHost(ctx context.Context, bearer string) (hostID string, err error)
func (h *Hub) TakeHostReport(hostID string) error // 429 rate_limited; called before the body is read
func (h *Hub) ReportHost(ctx context.Context, hostID string, r opapi.HostReport) error
func (h *Hub) Hosts(ctx context.Context) ([]opapi.Host, error)
func (h *Hub) HostByID(ctx context.Context, hostID string) (opapi.Host, error)
func (h *Hub) RevokeHost(ctx context.Context, hostID string) error
```

```go
package httpapi

type LocalDeps struct {
	Hub     *hub.Hub
	Local   *localhub.Service
	Machine string
	Stop    <-chan struct{}
	Drain   *Drain
}

func NewLocal(d LocalDeps) http.Handler
```

```go
package selfupdate

// New Service fields: Rollback bool; NPMStopGrace time.Duration.
// New System fields. A nil LockDir means no lock, so existing test hosts work.
//	LockDir   func(path string) (unlock func(), busy bool, err error)
//	ReadDir   func(path string) ([]string, error)
//	Rename    func(from, to string) error
//	RemoveAll func(path string) error

type AutoOptions struct {
	Enabled   func() bool   // updates.auto, read at every step
	Failed    func() string // the version that failed last, "" for none
	SetFailed func(version, reason string)
	Starting  func(version string) // told right before the hub restarts into version; may be nil
	Every     time.Duration        // looks at the installed package; 0 means 10 minutes
	Between   func(ctx context.Context) // called every 2 s while no update runs, also while Enabled is false; may be nil
}

func (s *Service) RunAuto(ctx context.Context, o AutoOptions)
// RestartIfNewer checks the package on disk at the root that Detect found and
// restarts into it when it is newer than the running hub.
func (s *Service) RestartIfNewer(ctx context.Context) (restarting bool, err error)
// rollback reinstalls version after a failed check and checks it again.
// run calls it only when Rollback is set.
func (s *Service) rollback(ctx context.Context, version string) error
```

```go
package localruntime

const HubUnitName = "vecnet-local.service"

type HubOptions struct {
	Home, Hub, Version, Path string // Hub: native vecnet-hub; Path: PATH for npm and node
	Getenv                   func(string) string
	Run                      func(context.Context, string, ...string) ([]byte, error)
	NoRestart                bool // refresh: the hub is its parent
}

type HubResult struct {
	Unit, UnitSHA256 string
	Changed          bool
}

func EnsureHub(ctx context.Context, o HubOptions) (HubResult, error)
func PreviewHub(ctx context.Context, o HubOptions) (HubResult, error)
func RestartHub(ctx context.Context, o HubOptions) error
func RemoveHub(ctx context.Context, o HubOptions) error
```

Notes:

- `LocalConfig` sets `Local`, `ThreadsPerHour` 200, `PublicURL` `http://vecnet-local.invalid`, and zeroes `agents.auto_archive_after`, `presence.send_warning_after` and `threads.auto_archive_share` through `PreferenceBootstrap` with source `SourceFlag` and origin `--local`.
- In `buildLoopSnapshot`, when `h.Cfg.Local`: `expires_at` is now + `LocalRetention`, a passed parent expiry is not refused, and the parent's expiry is not inherited. Depth, `max_depth` and `sender_chain` are unchanged. `ExpireDeliveries` never runs, so no `expired` receipt is sent.
- `CheckMode`: local mode refuses a database that a main hub has used: no mark, and principals or the `meta` row `event_retention_bootstrap_v1`, which `hub.New` writes. Every other mode of the program, `init` and `identity` included, refuses one that has the mark. In local mode an empty database gets the mark. A main hub checks again after `hub.New`, and `EnsureOperator` refuses the mark in its own transaction, because a local hub can take the database after the first check.
- `serveLocal` order: refuse flags that do not apply and ignore every `VECNET_*` variable; directory and `hub.lock`; over a read-only connection, refuse a database with a migration this build does not contain, naming its own version and the way out of 3.3 (without `update.json` the newer version is that in `meta.local_version`): opening the store writes to it and can fail on what a newer release changed; open the store with `normal`; `CheckMode`; `hub.New`; `EnsureMachine`, and `ReissueMachine` if the credential file is missing or does not resolve; a credential file that is kept gets mode 0600; remove a stale socket; listen; serve; then `Service.Run`, whose timers do not wait for its first prune.
- `run` takes `System.LockDir` on `<prefix>/lib/node_modules` (`platform.TryLock` on the opened directory), so two hubs from one npm install cannot update at once.
- With `Rollback` set, `run` does not ask for the running program's path again: npm has replaced the directory by then, and the path no longer resolves. [tested] It re-checks the prefix, root and npm that `Detect` found, and a refusal does not clear them. `serveLocal` therefore calls `Detect` at start, whatever `updates.auto` says, and its checker always has the 6-hour interval. While `Detect` has found no installation, `RunAuto` runs it again right before each check, so only while `Enabled`: a slow npm at login must not turn updates off for good.
- With `Rollback` set, a self-check of an installed release that did not end in its 15 seconds runs a second time before the release counts as failed.
- With `Rollback` set, npm runs as `/bin/sh -c 'umask 022; exec "$@"' sh <npm> <args…>`. The unit's `UMask=0077` would leave a package that other users of the prefix cannot read. [tested]
- `RunAuto` looks at the installed package every 10 minutes and at npm every 6 hours, both only while `Enabled`. A failed version is skipped until a newer one appears.
- After a start whose version is newer than `repaired_version`, the hub runs the sibling `vecnet repair --background --wait`, then `vecnet local refresh`, once each, with a timeout. It sets `repaired_version` when both worked. Otherwise it runs what failed again every 30 minutes, also while updates are off, and both at the next start (2026-12-30). A command that worked is not run again before that, because a person can have changed since what it did. Before each repeated command it asks the sibling `vecnet --version`, and runs nothing of another version than its own. A first start runs neither. `repair` without `--background` counts as asked for by a person and would replace what a newer vecnet installed. The background pass ends with 0 without any work while another repair runs. With `--wait` it waits up to a minute for that one, and then fails, so the hub does not take work that was not done for done.
- `EnsureHub` refuses to replace a unit recorded by a newer release (`selfupdate.Newer`). The refusal names that exact version to install, not the latest. If its hub did not start or is not known to have run (3.3), the refusal names `disable` and `enable --write` as the way back and not an update. A unit is ours when its hash is the recorded one or a pending one (3.2), never by rendering it again. While a hash other than the wanted one is pending, `EnsureHub` reloads and restarts even if the file is right, because systemd may still have the other unit. Like `Ensure`, it refuses when `XDG_CONFIG_HOME` is set to anything but `~/.config`.
- After `EnsureHub`, `enable` asks the running hub for its version. If it differs from the package's own and is not newer, or the answer is `api_unsupported` with a lower `max`, `enable` calls `RestartHub`. It reports success only when the hub answers with the package's version. A manual `npm install -g vecnet` changes neither the path nor the unit, so nothing else would restart it.
- The unit is `Type=simple`, `KillMode=mixed`, `Restart=on-failure`, `RestartSec=5`, `TimeoutStopSec=90`, with `UMask=0077`, `HOME`, `PATH` and `VECNET_LOCAL_MAINTENANCE=0`. `ExecStart` is `"<hub>" --local`. `enable` waits for `/v1/local/status` before it reports success.
- When the credential file is missing, `enable --write` restarts the unit, and the hub reissues it at startup. The old one is revoked; messages stay (§3.1).

## 8. Clients

### 8.1 Commands

| Command | Notes |
|---|---|
| `enable`, `disable`, `status`, `log`, `sessions`, `send`, `reply`, `inbox`, `whoami` | as in the spec. `--json` prints the response body. `--net` and `--as` are usage errors. `enable` also takes `--claude-config-dir DIR`, repeatable. |
| `launch-token` | S2. Prints only the token; non-zero exit on any failure. |
| `mcp --client claude\|agy` | installed, listed in help |
| `hook --client C --event E`, `waiter --client claude`, `refresh` | installed or run by the hub; not in help |

- `hook` always exits 0. `waiter` exits 42 for a wake and 0 for everything else. Both recover panics in **every** goroutine. The shell around them (8.2) turns 42 into 2 and everything else into 0.
- `hook`: 300 ms for its answer, including reading stdin, then up to 300 ms more for `/shown`, only if it showed something. Claude prints nothing when silent; agy prints `{}`. Only one of worker and timeout may answer.
- `waiter`: **before** connecting, exit 0 when opted out, headless, a teammate, started with `--init-only` or `--sdk-url`, or when Claude's stdout is not a terminal; take the lock file; then loop on `/v1/local/waiter` until a wake. When another waiter has the lock it exits 0, and at `Stop` it first sends its request once to `/v1/local/hook`, within the time limit of a hook and whatever the answer: nothing else tells the hub that a turn has ended. It also exits 0 when Claude or its own parent shell is gone, and when `install.json` is missing or says `disabled`. A `vecnet_wait` stays pending after `disable` instead, because ending it would start a turn.
- A command that sends uses one `key` for the call and retries once with it when the connection breaks or times out. If that fails too it answers `TextSendUnsure`.
- Normal commands keep the CLI's exit codes: 1 usage, 2 refused, including "hub not running".

### 8.2 Claude Code entries

`<bin>` is the native binary's absolute path, quoted by `hookShellWord`. The two forms of a command are exactly these, and `enable`, `disable` and `refresh` recognise ours by them, with any `--flag word` pairs:

```sh
<bin> local hook --client claude --event prompt || exit 0
<bin> local waiter --client claude; [ $? -eq 42 ] && exit 2; exit 0
```

| Event | Matcher | Answering handler, `timeout` 5 | Waiter: `async` true, `asyncRewake` true, `timeout` 604800 |
|---|---|---|---|
| `SessionStart` | none | `local hook --client claude --event session-start` | `local waiter --client claude` |
| `UserPromptSubmit` | none | `… --event prompt` | same |
| `PostToolUse` | `*` | `… --event tool` | none |
| `Stop` | none | none | same |

MCP: `claude mcp add --scope user vecnet-local -- <bin> local mcp --client claude`, once per config directory. For the default directory run it with `CLAUDE_CONFIG_DIR` **unset**. Read `.claude.json` first and do nothing if the entry already matches. An entry is ours if its arguments start with `local mcp`. If it is not ours, refuse and name it. The same rule holds for the group and server in 8.3.

In an entry that is ours, `enable` and `refresh` set only the members that vecnet writes, each where it stands: in a handler `type`, `command`, `timeout`, `async` and `asyncRewake`. Every other member is the user's and stays. When one of ours has another value, ours wins, and `enable` names the member, but not for a `command` that differs only in the path of vecnet. If the MCP entry's command or arguments differ, remove it and add it again, with `claude mcp add-json --scope user vecnet-local -` and the whole entry on stdin if the user added something to it. Claude Code keeps only the names that it knows, of these `env`, `timeout` and `alwaysLoad` [tested]; `enable` names what it dropped. Reading stdin is tested from 2.1.333 on, and 2.1.322 cannot do it. For an older one refuse, name the members and leave the entry: as an argument other users of the machine could see its keys.

`enable` reads `claude --version`. Below the oldest version that S1 Task 10 tested, or when the version is unknown, it leaves the waiter entries out and says so: a client that does not know these keys would run the waiter in the foreground.

Removing: our handlers one by one, then a group only if nothing is left in it but an empty `hooks` and the matcher above. A handler that somebody else put in our group stays.

`enable` and `refresh` refuse a client's file that is not strict JSON or has a name twice, and leave it as it is. vecnet does not support comments or trailing commas, although agy does, and the refusal says so. `disable` refuses such a file only when its text has one of our names: `vecnet-local`, ` local hook --client ` or ` local waiter --client `. Otherwise it leaves the file out, says so in one line and goes on. The same holds for the files in 8.3.

### 8.3 agy entries

`hooks.json` gets one group, `vecnet-local`, with `SessionStart`, `PreInvocation` and `Stop`, each `exec <bin> local hook --client agy --event session-start|pre-invocation|stop`, `timeout` 5. The hook maps `pre-invocation` to `prompt` or `tool` (5.3).

`mcp_config.json` gets `mcpServers.vecnet-local`:

```json
{
  "command": "/opt/node/lib/node_modules/vecnet/native/linux-x64/vecnet",
  "args": ["local", "mcp", "--client", "agy"],
  "timeoutSeconds": -1,
  "tools": {
    "vecnet_sessions": {"eager": true},
    "vecnet_send": {"eager": true},
    "vecnet_reply": {"eager": true},
    "vecnet_inbox": {"eager": true},
    "vecnet_thread": {"eager": true},
    "vecnet_wait": {"eager": true, "background": "always"}
  }
}
```

`-1` (no timeout) is documented and **[untested]**. It covers the whole server, so every tool except `vecnet_wait` has its own 10-second limit. If `-1` fails, use 604800. agy prefixes tool names with the server's (`mcp_<server>_<tool>`) [tested], so a main-hub profile's server with the same tools does not clash.

In a server that is ours, `enable` and `refresh` set only `command`, `args` and `timeoutSeconds`, and in `tools` add only those of the six that are missing. Everything else stays byte for byte, for example `disabledTools`, `enabledTools`, `env` and an entry of the user's for one of the six tools. In our handlers they set only `type`, `command` and `timeout`. `disable` removes the whole server.

An entry that is turned off in agy (`"enabled": false` in the group, `"disabled": true` in the server) stays off, and `enable` says so.

`enable` edits no permission settings. If agy would ask for these tools, it prints rules in the form `agyAdvice` already uses:

- to allow: `mcp(vecnet-local/vecnet_wait)`, `mcp(vecnet-local/vecnet_inbox)`, `mcp(vecnet-local/vecnet_sessions)`
- separately, with `TextSendGate` from 9.3: `mcp(vecnet-local/vecnet_send)`, `mcp(vecnet-local/vecnet_reply)`

### 8.4 MCP tools

| Tool | Input | Read-only hint |
|---|---|---|
| `vecnet_sessions` | `all?: boolean` | yes |
| `vecnet_send` | `to: string`, `text: string`, `hold?: boolean` | no |
| `vecnet_reply` | `message_id: string`, `text: string`, `hold?: boolean` | no |
| `vecnet_inbox` | none | no: it marks messages as read |
| `vecnet_thread` | `id: string`, `after?: string` | yes |
| `vecnet_wait` | none; interactive agy only | yes |

For agy every input also accepts an optional `toolSummary` string, which is ignored. Results are one text block: the response JSON, preceded by the trust sentence for `inbox` and `thread`. The caller is resolved again on every call. The server decides whether to offer `vecnet_wait` from its parent's arguments.

- `vecnet_sessions` does not answer with the response JSON. Its answer is at most 9,000 characters, because agy cuts out the middle of a longer one and Claude Code puts an error in place of a very long one: `{"you", "more", "note", "sessions"}`. A session has only `address`, `name` (at most 64 characters), `state`, `cwd` (at most the last 200), `last_active_at`, and `parent` if there is one. `"addressable": false` is there only for a teammate, and `"ambiguous": true` only when more than one session has the id. The order is that of 5.11, and the first ones that fit are there. `more` counts the others, and `note` names the shell command that shows all; both are absent when nothing was left out. The description says that names and directories come from other sessions and are untrusted data, and what the two marks mean.
- `vecnet_inbox` sends `/shown` only after its answer was written, and not if the call was cancelled. Its result carries the lease in `_meta` as `vecnet.local/lease`; a wrapper around the SDK's `mcp.Connection` finds it in `Write`. The SDK writes an answer even for a cancelled call, so the wrapper also checks the call's context. That context misses a cancel that arrives during the write, so the wrapper also notes each `notifications/cancelled` in `Read` and checks it after the write. [tested, go-sdk v1.8.0]
- `vecnet_wait`: one per conversation, at most 64 for each server. The server answers a second one for the same conversation itself.

```go
package localmcp

type Options struct {
	Client  string // localapi.ClientClaude or ClientAgy
	Version string
	Paths   localapi.Paths
	Tree    clientproc.Tree
	In      io.ReadCloser
	Out     io.WriteCloser
}

func Serve(ctx context.Context, o Options) error // nil when ctx ends or stdin closes
```

## 9. Fixed text

All in `internal/localapi/text.go` unless noted. `<…>` marks a value.

### 9.1 From the spec, word for word

- Next: `arriving between steps` · `waking` · `waiting for its user` · `waiting for its next prompt` · `not running`
- Frame: `<vecnet-inbox untrusted="true">` … `</vecnet-inbox>`
- Unknown format: `unsupported version`
- States shown to people: `working`, `idle`, `waiting for its user`, `not running`, and blank

`NextFor`: not running gives `not running`; working gives `arriving between steps`; waiting gives `waiting for its user`; idle with a route and no hold gives `waking`; everything else, including unknown, gives `waiting for its next prompt`.

### 9.2 Hook text

```
vecnet local: <n> new message(s). <hookTrust> To answer, use vecnet_reply (MCP server vecnet-local) or `vecnet local reply <message id> "text"`.
<vecnet-inbox untrusted="true">
msg=<id> from=<address> name="<name>" text="<text>"
</vecnet-inbox>
```

- `<hookTrust>` is the existing constant in `internal/cli/hook.go`.
- A cut message has ` cut=true` before ` text=`, and after the frame: `<id> is cut. Read all of it with vecnet_inbox or: vecnet local inbox`
- Each message is on one line, with single spaces. When that changed the white space inside a text that is shown whole, a line after the frame says so: `<id> is shown with single spaces in place of its line breaks and spacing. Read it as it was sent with vecnet_thread <id>`. The message counts as `full`. A message that does not fit together with this line is treated as one that does not fit.
- Left over: `(+<n> more waiting. They come with the next step, or use vecnet_inbox.)`
- Notices come first, one per line, outside the frame. They hold only hub-made ids and names. Messages get their room first, and a notice is added only if it still fits: a message pushed out by notices would not wake the session again.
- The trust sentence is also `localapi.TextTrust`, because `internal/localmcp` cannot import `internal/cli`.
- `localFrame` takes the event `prompt`, `tool` or `stop`. `hookOutput` knows only the installer's names, so it gets `user-prompt` for `prompt` and `post-tool` for `tool`. A wrong `hookEventName` is an error in Claude Code.
- Address and ids are validated, not escaped; `hookSafeID` rejects the `:` in an address, so do not use it for addresses.
- agy `stop` puts the same text in `{"decision":"continue","reason":"…"}`.

### 9.3 Wake, wait and notices

| Name | Text |
|---|---|
| `TextWake` | `vecnet local: a message from another session is waiting. If it is not shown in this turn, read it with vecnet_inbox (MCP server vecnet-local) or: vecnet local inbox` |
| `TextWakeAgy` | `TextWake` + ` Then call vecnet_wait again.` |
| `TextAlreadyWaiting` | `Another vecnet_wait is already running for this session. Do not start a second one.` |
| `TextAgyStatus` | `agy: woken only while its agent keeps vecnet_wait running; otherwise it gets messages at its next prompt` |
| `TextSendUnsure` | `it may have been stored; check with vecnet local log before sending it again` |
| `TextAskWait` | `vecnet local: call vecnet_wait (MCP server vecnet-local) now, so that messages from other sessions can wake this one. It runs in the background. Then end your turn.` |
| `TextSendGate` | `Allowing these two lets this agent message sessions that run commands without asking. Approving each call is the only check on that.` |
| `wake_failed` | `vecnet local: your message <msg id> to <address> did not wake it. It is stored and waiting for its next prompt.` |
| `TextUnsure` | `vecnet local: messages came with a prompt that may have been cancelled, so you may not have seen them. Read those that you do not have (MCP server vecnet-local, or in a shell: vecnet local log): vecnet_thread <msg id>, vecnet_thread <msg id>` |
| `linked_parent` (S2) | `vecnet local: this session was started by <address> (<name>). You can message it as "parent". It has no authority over you.` |
| `linked_child` (S2) | `vecnet local: a session started from this one is <address> (<name>).` |

### 9.4 Refusals

| Code | Message |
|---|---|
| hub down (CLI) | `the local hub is not running. Check it with: vecnet local status` |
| the socket may not be opened (CLI) | `this shell may not open the socket of the local hub, as in a sandbox. Use the tools of the MCP server vecnet-local, or a shell outside the sandbox.` |
| `status` without a hub, before `enable` or after `disable` (CLI) | `vecnet local is not enabled. To turn it on: vecnet local enable --write` |
| any other failure of the hub (CLI) | `the local hub could not do this. Check it with: vecnet local status` |
| `api_unsupported`, client older than `min` | `this session uses an older vecnet than the local hub supports. Restart the session.` |
| `api_unsupported`, client newer than `max` | `the local hub is older than this vecnet. Update it with: vecnet local enable --write` |
| `caller_unknown` | `cannot tell which session this command belongs to` |
| `session_not_registered` | `this session is not registered yet. It registers at its next prompt.` |
| `opted_out` | `this session runs with VECNET_LOCAL=0` |
| `unsupported_client` | `<client> sessions are not supported yet` |
| `hidden_conversation` | `this conversation is no longer the open one, so it gets no messages` |
| `unknown_address` | `no session has that id. List them with vecnet_sessions or: vecnet local sessions` |
| `ambiguous_address` | `more than one session matches` + one line per candidate |
| `self_address` | `that is this session` |
| `not_addressable` | `that is a teammate. Message its lead instead.` |
| `not_main_session` | `messages go to the main session` |
| `not_a_session` (S2) | `only a client session can ask for a launch token` |
| `no_parent` | `this session has no linked parent` |
| `max_depth_exceeded` | `this conversation has reached its limit of <n> replies in a row. Start new work with vecnet_send or: vecnet local send` |
| `thread_budget_exhausted` | `this conversation has reached its limit of 500 messages. Start new work with vecnet_send or: vecnet local send` |
| profile `local`, in any spelling, unless the config already has it (CLI) | `the profile name "local" is reserved for vecnet local. Choose another with --profile NAME.` |
| not Linux (CLI) | `vecnet local needs Linux: it identifies sessions through /proc` |
| `--web` alone (CLI, S3) | `this machine has no host credential. Create an invite in the web UI under Hosts, or run: vecnet host invite` |

Send output: `stored <message id> for <address> (<name>): <next>`

## 10. Rules

### 10.1 Registering and changing ids

Eligible to create a record or change its id: Claude `session-start` and `prompt`; for agy any event whose id is the conversation the process holds the lock for. The hub finds the process as the nearest ancestor of the named client. For process P and id X:

1. P's current record already has X as its current id: update changed fields only.
2. Records have X as their current id, and none of them runs: the most recent one moves to P. Same peer. P's current record, if any, ends.
3. P's current record had X earlier: X becomes current again, same peer.
4. The event is a clear, and no record knows X: same peer, X becomes current, the old id is kept. A clear is Claude `source` = `clear`, or an agy `session-start` in a process that has a record.
5. Otherwise P's current record, if any, ends.
6. X is known, no record has it as its current id, and none that had it earlier is running: the most recent one moves to P. Same peer.
7. Otherwise: new record and new peer.

Step 2 comes before 3 and 6 because 10.2 sends a message for X to the record that has X now, before those that had it.

[tested in a model against every row of §4.4]

- `/branch`, `/fork` and `/background` all arrive as `source` = `fork` with a new id (documented), so they reach step 7. After `/background` the old record ends when its process exits or opens another session.

- **Not covered for agy:** "the same id live in two processes" (§4.4). A second agy window on an open conversation holds no lock, so by §4.2 it never registers. That row applies to Claude only. The same goes for `agy acp` and agy's shared server.
- If the hub was down during `/clear`, the next prompt looks like a branch: new peer, and the old one becomes not running. A hub that is only slow finishes the request (5.1).
- `ended_at` is set by steps 2 and 5, by an exclusion, or by a check every 60 seconds that finds the process gone. State is computed at read time and does not wait for it.
- `last_active_at` is kept in memory. It is saved with any other write to the record, or by the 60-second check when it is over 10 minutes behind. A request with `retry` does not change it. The `stop` request of 8.1 does, so for a Claude session it is at the latest the end of the last turn.

### 10.2 Addresses

Forms: `claude:<id>`, `agy:<id>`, a bare id, a prefix of at least 8 characters with or without the client, `parent`, `terminal`. The first group with a match decides, and more than one match in it is ambiguous:

1. the current id of a running session
2. the current id of any session
3. an earlier id

An exact id beats a prefix. `terminal` exists so that a message from a plain terminal has a sender. Its state is always `idle` with no route.

### 10.3 Waking

- A route is a parked wait: a Claude waiter of the session's process, or an agy wait for its current conversation. Routes are in memory; a hub restart clears them and waiters reconnect. A route ends when its connection closes, which covers a waiter that died or timed out.
- Loop: register `Log.Wait` on the peer id and on `ID.Key()`, **then** read, then block. While a message waits and the session is not idle, or a wake is held back by the next rule, read its state again every 2 seconds, because Esc and API errors run no hook. With nothing waiting there is no timer.
- Once a Claude session has started a teammate in a pane, the row of its process can say `busy` for good. So the row is in doubt once the hub knows of the teammate and of its lead, whatever session the process runs later, until the row says `idle` and no teammate of that process runs. The lead is who had the session that the teammate's arguments name when the teammate's process started, or had left it at most 10 seconds before, because Claude opens the pane first. `local_session_ids` holds when each process had each session, so the answer is the same after a restart of the hub and whatever hook comes first. That the row has said `idle` since is not stored: after a restart such a row is in doubt again until it says `idle` once more. When two processes had the session open at that time, both are in doubt. A process whose first hook says `resume`, `clear` or `fork` has had that session only since then. When the hub misses that a process left a session, that process counts as having it until its next `session-start` or `prompt`, and is in doubt for teammates that start meanwhile. When that next one is a `prompt` or a compact, the session that it names counts from when the one before began, so the process is also in doubt for teammates of that session that have started since then. The record of a session that is deleted after 30 days takes its times with it, so a restart after that can give another answer.
- The row also says `busy` while an agent of the session works in the background, although the main conversation is idle. So it is in doubt too when the last `stop` had `background` true. That is forgotten at a restart of the hub, until the next `stop`. While that flag is set, a call without a hook event (which can be the background agent's, since it shares the process) changes neither when the turn ended nor whether a wake had an effect. When the agent reports back, Claude starts a turn by itself, which does run the prompt hook. [tested with 2.1.318 and 2.1.357]
- While the row is in doubt, `busy` counts as `idle` once 3 seconds have passed since the last sign that a turn of the process ended and no other request has come from it since. The sign is a `stop` or `session-start` request about the session that the process runs; one with `retry`, or with `source` = `compact`, changes nothing. Everything that asks for the state follows this rule.
- Claude runs the hook of a prompt when the user types it, also during a turn. So a `stop` that follows two or more `prompt` hooks is no sign: it ends the turn before, and the next one begins. It sets their count to 0. A `tool` hook sets it to 1, because Claude takes the prompts that wait then into the running turn. A waiter's `prompt` does not count. After Esc there is no `stop`, so the turn after it gives no sign either, unless it uses a tool. A prompt typed in a turn without tools that was itself typed ahead gives the same requests as that, so there the `stop` counts as a sign too early. All of this is kept in memory [tested with 2.1.322 and 2.1.357].
- Fire when the state is `idle` and a delivery has `priority = 'wake'`, `state = 'queued'` and `event_seq > woken_seq`. Claim it with `UPDATE … SET woken_seq = ? WHERE peer_id = ? AND woken_seq < ?`. One changed row means this wait won.
- No wake while a lease is held for the session, or within 2 seconds of its last `prompt` event. The waiter starts together with the hook that shows the waiting message, and Claude's row may still say `idle`.
- The claim also sets `woken_at`. At start, the hub runs the check below for every running session that has an unshown message at or below `woken_seq` and a `woken_at` less than an hour old. If it cannot read which those are, it tries again every minute until it can, and then leaves out what it has claimed itself.
- 10 seconds after a claim: if no request has come from that process, a `stop` waiter included, and its state is not `working`, add a `wake_failed` notice for the sender of each waiting `wake` message. The route is already gone, because the claimed wait returned. The state check avoids a false alarm when the first model call is slow. If the row says `busy` and was in doubt at the claim, it proves nothing, and a turn that a teammate's message started runs no prompt hook: then the notice comes 60 seconds after the claim, if no request has come by then. After a restart of the hub both times count from its start.
- `wake_idle` is never used.

### 10.4 Links (S2)

Only when a record is created: first the nearest client ancestor of the client's **parent** process that has a current record, stopping at Claude's daemon; then the token. A valid token is spent when presented, even if ancestry made the link, so a grandchild cannot use it. Links never change afterwards.

- A teammate is linked to its lead (`parent_via` = `teammate`, S1) when its record is created, or at its first hook after that at which the hub knows the lead. When a person resumes its conversation without `--agent-id`, it is an ordinary session, and the link is deleted. What `local_session_ids` holds of the teammate's process stays, so the resume does not end the doubt about the lead's row, and a restart of the hub finds the lead again (10.3). The next `stop` of the lead says `background`, because Claude goes on listing a teammate that has ended [recorded with 2.1.318 and 2.1.357].
- A live token also links, and is used up by, a record that already exists: a resumed session, or one the scan found first. `parent_via IS NULL` is the condition, so a child whose parent was deleted is not linked again. Ancestry is tried only when a record is created.
- The walk stops, with no parent, at the first ancestor with fewer `Namespaces` than the child. A parent and child inside the same sandbox are linked. `Namespaces` 0, for the child or an ancestor, means that nobody can tell, and there is no parent by ancestry either. The child's is read first, and at the end the child has to be the same process still.

### 10.5 Scan (S3)

Every 10 seconds, over live `claude` and `agy` processes. It skips excluded processes, teammates, Claude's daemon, any process whose `HOME` is not the hub's or that started with `VECNET_LOCAL=0`, and any process and session id it first saw less than 30 seconds ago. One pass registers what is due by process start time, oldest first, so that a parent has its record before its child. It may create a record and end one whose process is gone. It never changes an id, so a later hook goes through 10.1 as usual.

### 10.6 Prompts that are taken back

Claude drops a hook's text together with the prompt when its user takes that back (Esc before the first answer, Up on one that was typed ahead), or when another hook blocks it. No hook tells. So the hub remembers, with the process and in memory, at most 24 messages that a `prompt` hook of a Claude session got.

- A `tool` hook of the session says that the model has it. So does a `stop` with at most one `prompt` counted since the last one (10.3), except while the process has teammates that put its row in doubt, or when this `stop` or the one before had `teammate` true, as for one that the hub does not know (a teammate's report starts a turn without a `prompt` hook); after a `stop` with more than one `prompt`, the next `stop` confirms only if no further `prompt` was counted since, until a `tool` hook or `session-start` ends that. A `stop` with `retry` does not.
- If another `prompt` comes first, the answer has the notice `TextUnsure`: a line with the ids and not the text, so that nothing is doubled after a prompt typed ahead. It counts as something that came with this prompt, and comes with three prompts at most.
- The status stays `shown`. The line can name a message that the model has seen after Esc in the middle of an answer, after a prompt typed ahead while the model answers without a tool, or in a lead with a teammate after an answer without a tool. There is none after a restart of the hub or of the client in between, or when a tool of the turn before still ran while the prompt was taken back. There is none either in two orders whose requests are the same as those of an answer without a tool: when another hook blocks a prompt that was typed while one more waited; and when a typed-ahead prompt is taken back in the second turn in a row that was itself typed ahead [recorded with 2.1.357]. [Esc, Esc before a teammate's report, and the other hook tested with 2.1.357; Esc and the other hook with 2.1.318; Up with 2.1.357]

## 11. Reuse

| Use | Do not use, and why |
|---|---|
| `Hub.Send`, `ReplyThread`, `ThreadMessages`, `ReadBlob` with the narrowed caller | `AddPeer`, `CreatePeer`, `RenamePeer`, `SetPeerDisabled`, `SetPresence`: they write directory events |
| `insertPeer` (inside `InsertLocalPeer`), `RotatePrincipal` | `Hub.Ack`: it accepts everything up to a cursor |
| `Log.Append`, `Log.Ack`, `Log.Wait`, `Log.Notify` | `getEvents`, `longPoll`: they resolve the bearer again and cap the wait. Copy the wait order only. |
| `store.OpenWithSynchronous`, `DB.Tx`, `ReadSnapshot` (or `ReadTx` after `hub-read-transactions`) | `PruneEventSlice`, `PruneHistorySlice`: they need an operator to confirm |
| `ExpireIdempotency`, `Blobs.GC` | `Stack.Run`, `RunTickers`, `Tick` |
| `writeJSON`, `writeError`, `limitBody`, `holdOpen`, `Drain`, `ConfigureServer` | `authenticate`, `isPublic`, `throttle` for local; `decodeObject` for local bodies and host reports (it refuses unknown fields) |
| `selfupdate.Detect`, `Start`, `VerifyInstalled`, `SelfCheck`, `Newer` | `ParseVersion` with `Compare`: a development build sorts above every release. `ephemeralPort`: it refuses a socket. |
| `inert`, `hookTrust`, `hookOutput`, `agyHookOutput`, `hookStdin`, `hookWriteNonblock`, `hookCatchSIGPIPE`, `hookShellWord`, `hookResolvePath`, `claudeConfigDir`, `writeHookSettings`, `defaultBin` | `cmdHook`, `hookRun`, `connect`, the session registry, bindings, `lockLegacyHookRecipient`: §5.3 rules them out |
| `platform.TryLock` | `lockPath`: it polls |
| `parseJSONNode` to validate | `mergeHooks`, `mergeAgyHooks`, `(*jsonNode).encode`: they rewrite the whole file. `claudeHookEvents`: adding `Stop` would mark every profile install out of date. |
| Copied into `clientproc`: `procStart`, `procStatParent`, `agyProcNamed`, and a scan of `/proc/<pid>/fdinfo` for the presence lock | `currentProc`, `isClaudeEnvironment`, `isCodexEnvironment`: they trust inherited variables |
| `go-sdk` for the MCP server | `mcprelay.go` |
| `hubid.CheckHubURL` for the report client, with its own transport and HTTP/2 pings | `internal/egress`: it refuses private addresses, where a hub may be |
| `auth.NewSecret("launch" \| "host" \| "hostinvite")`, `HashSecret`, `checkEnrolTTL` | `credentials` and `Resolver.Resolve` for hosts |

`defaultBin` only warns. `enable` must refuse on any warning, on the result `vecnet`, and on an `npx` cache path.

## 12. Order and tests that come first

**Before S1 code that depends on them**, with real clients and a stub model (S1 Task 10):

1. Does a turn started by `asyncRewake` run `UserPromptSubmit`? The upstream list of turns that do so does not include it. If it does not, `TextWake` already tells the agent to call `vecnet_inbox`, and nothing else here changes; but §5.3's sentence that the prompt hook shows the text would be wrong and must be corrected in the docs.
2. Does agy accept `timeoutSeconds: -1`?
3. What kind of stdout do Claude's hooks get, a pipe or a socket?
4. agy's headless flags, and how Claude's daemon appears in `/proc` (S2).
5. Do `async` and `asyncRewake` together wake an idle session, and does `claude "x" | cat` end as fast with a waiter installed as without?
6. Does agy's status column say `…_IDLE` while a `vecnet_wait` is pending? If it says `…_RUNNING`, an agy session counts as idle once its `stop` hook has run and no later hook has.

**Lanes.** S1 needs the behaviour of `hub-delivery-queries` (merged), `hub-thread-rules`, `hub-reachability-writes`, `hub-notifications-egress`, `cli-claude-registration` and `local-repair-policy`. `updates.auto` must not be switched on anywhere before `local-runtime-upgrades`, `launcher-upgrade-repair` and `installers-and-rollback`. S3 waits for `webui-connection`, and the main hub must be deployed before machines report. After `hub-writer-gate`, a direct database write inside a `Tx` callback can deadlock, so write none now. `hub-event-streams` and `client-connection-health` touch files next to these; rebase, no design change. Until `ci-coverage-and-scripts` lands, CI does not run the UI tests: S3 runs `just test-ui` itself.

**Known limits to state in the docs:** a new hub that passes the check but fails to start is not rolled back (§8 covers only the check); a user service stops at the last logout unless lingering is on, so `enable` prints `loginctl enable-linger` when it is off; each session adds an MCP server and each Claude session a waiter with its shell, so S1 must measure memory with 40 sessions.
