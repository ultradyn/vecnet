# Local sessions, parent links and hosts: design

**Date:** 2026-12-24 · **Status:** approved by the operator on 2026-12-24, including waking Claude Code with an `asyncRewake` hook. Nothing here is built yet.

**Evidence.** *(tested)* means observed with agy 1.6.3 or Claude Code 2.1.333 and 2.1.357, in isolated homes and with stub models. Stub models show what a client does, not how a real model reacts.

## 1. What was asked for

1. Any two supported sessions on one machine can message each other without registration, addressed by something unique to the session such as its session id. agy ↔ Claude Code comes first.
2. A session started by another session is linked to it automatically, including across clients.
3. The web UI lists every host running a vecnet daemon or session, and gives access to those sessions. The setting is per machine, off by default.
4. The local install stays up to date from npm releases.

**Success looks like this.** The operator runs one command on a machine, with a host invite if it should appear in the web UI. From then on an agy session and a Claude Code session on it can find each other and exchange messages, and a message wakes an idle recipient that has a wake route (section 5.3). A child session knows its parent, and the main hub's web UI shows the machine and what is running on it. Nobody enrols a session or runs an install in a project.

**Decided in chat**

- Each machine runs a small local hub. Local messages stay on the machine.
- "Access" in the web UI means listing and status in this release. Sending messages to sessions and reading transcripts wait until web sign-in expires.
- Machines follow npm releases, not master.
- From issue 99: the operator always sees a session's working directory, and auto-generated names look like `astral-golem-k3x9` and are flagged as unnamed.

**Consequences to accept by approving this spec**

- Local messages do not appear in the main hub's web UI. `vecnet local log` shows them on the machine.
- Session titles and working directories go to the main hub when a machine reports. Titles can quote a conversation.
- agy can be woken only while its agent keeps a wait running. Vecnet prompts for that but cannot force it.

## 2. Overview

```
 Claude Code ── local hook, local MCP ──┐
 agy ────────── local hook, local MCP ──┤   vecnet-hub --local         main hub
 shell ──────── vecnet local … ─────────┴─> Unix socket, this user ──> Hosts page
                                            registry, messages   report (operator only)
                                            links, wake routes   only
```

- **Local hub.** The existing `vecnet-hub` binary in a new `--local` mode, one per OS user, as a user service. It is its own network: its peers never appear in the main hub's directory.
- **Registry.** The local hub keeps one record per session, and it is the only session map on the machine.
- **Host report.** The local hub posts a snapshot of its sessions to the main hub when the machine's switch is on. Nothing comes back on that connection.

**Why a local hub.** Sending local messages through the main hub would need less new code. It would also move them off the machine, stop when that hub is unreachable, and add a peer to a directory where every change is written to every other peer's log. A new broker without the hub would need threads, receipts, replay and loop limits rebuilt.

## 3. The local hub

### 3.1 Turning it on

```sh
vecnet local enable [--auto-update] [--web --hub URL --token -]   # preview; add --write to apply
vecnet local status [--json]
vecnet local log [--limit N]                                      # recent messages between sessions
vecnet local disable [--purge]
```

`enable` lists each file it will change, then:

1. Creates `~/.local/share/vecnet/local/` (mode 0700) and a database holding one **machine principal**. Its credential goes in a 0600 file. There is no operator.
2. Installs and starts the user service `vecnet-local.service`.
3. Installs user-level hooks and an MCP server named `vecnet-local` for each client it finds (section 5.4).

`disable` removes the hooks, the MCP entries and the service, and keeps the data unless `--purge` is given. Both are idempotent. If the credential file is missing, `enable` issues a new credential and revokes the old one without losing messages. The profile name `local` becomes reserved, because such a profile's MCP server would have the same name.

This release supports Linux. Session identity relies on `/proc`, so `enable` refuses elsewhere and says why.

### 3.2 Transport and service

- The hub listens on a Unix socket in its private directory and checks that the caller is the same OS user. It opens no TCP port. A port could be taken over by another local user while the hub restarts, and web pages could reach it.
- Local mode serves only what this design uses. The web UI, OAuth, `/mcp`, enrolment and inbound webhooks are off.
- The unit runs the native `vecnet-hub` inside the npm package. Only `enable`, `disable` and an update may rewrite or restart it.
- SQLite runs with `synchronous=normal`. A crash of the hub loses nothing; a power cut can lose the last moments of messages.
- Messages, their events and audit rows are deleted after 30 days. No operator step is needed.
- A hook run that shows nothing writes nothing.

### 3.3 Trust

Any process running as the same OS user can read the credential and act as any local session. The local hub promises correct attribution between cooperating sessions, not protection from a hostile local process.

It does add one route that did not exist. A session whose shell is sandboxed, or that asks before running commands, can now message a session that does neither. The client's own approval of the send tool is the gate. The existing rule stands: a message is untrusted content and conveys no authority, whoever sent it, parents included.

## 4. Sessions

### 4.1 Record

| Field | Source |
|---|---|
| client, current session id, earlier ids | hook payload |
| process: pid, start time, boot id | `/proc` |
| headless or interactive | the client's process arguments only; Claude's own fields are wrong for this *(tested)* |
| working directory, client version, tmux pane | hook payload; Claude's `sessions/<pid>.json` |
| title | Claude's session row; the title in agy's `conversation_summaries.db`; otherwise blank |
| model | hook payload where the client gives one; otherwise blank |
| state | below |
| parent | section 6 |
| wake route | section 5.3 |

State comes from the client's own record, read when needed. Hooks alone leave a session looking busy after Esc *(tested)*.

| State | Claude `status` | agy |
|---|---|---|
| working | `busy` | status column in `conversation_summaries.db`, opened read-only |
| idle | `idle`, `shell` | same |
| waiting for its user | `waiting` | not detected; shown as working |
| not running | process gone | process gone |

Each record owns one peer of kind `session` on the local hub, belonging to the machine principal. The hub creates it through a local-only endpoint, so the wire format for principal-created peers (PROTOCOL §18.4, frozen) does not change. Creating or retiring a local session writes no directory events. The hub's idle sweep, presence expiry and not-seen warnings are off in local mode.

### 4.2 Registration

A session registers when its first eligible hook runs. For Claude Code that is a session-start or prompt hook without an `agent_id`. For agy it is any hook from the conversation whose presence lock the process holds. Other hooks never create a session or change its id.

Running Claude sessions pick up new hooks *(tested on 2.1.333)*, so a session that was open before `enable` registers at its next prompt. An agy session has no id until its first prompt. Whether a running agy picks up new hooks is untested.

The Hosts stage adds a scan that lists live sessions no hook has reported. It adds sessions and marks ended ones, and never changes an id that a hook set.

`VECNET_LOCAL=0` in a session's environment keeps it out. Its hook records the exclusion, and the scan ignores excluded processes and any session it first saw less than 30 seconds ago.

### 4.3 Whose session is it?

A nested client inherits its parent's variables, so inherited variables never identify the current session *(tested: they can name the wrong one)*.

| Caller | Identity comes from |
|---|---|
| Hook | the installed `--client`, plus the id in the payload |
| Claude's local MCP server | its parent process's current session, looked up on each call |
| agy's local MCP server | the conversation ids in each call's `_meta` |
| Shell command | the nearest client process among its ancestors, then that process's current session |
| Plain terminal | a per-machine `terminal` peer |

If the session cannot be identified, the call is refused with the reason. Every request to the local hub names exactly one peer. The hub refuses event reads and acknowledgements that do not, because the machine credential could otherwise read every session's mail.

### 4.4 When the id changes

| Event | Result |
|---|---|
| resume in a new process | same peer, new process |
| compact | nothing changes |
| `/clear` | same peer, new current id; the old id still reaches it |
| Claude `/branch`, agy `/fork` | new peer, current for this process; the original becomes not running |
| Claude `/fork` | new peer in a new process; the original is unchanged |
| Claude `/background` | new peer in a new process; the original becomes not running |
| in-app resume of a known session | that session's peer becomes current for the process |
| the same id live in two processes | the second gets its own peer, and that id is ambiguous |

When Claude's session row and a hook payload disagree, the payload wins; the row lags during `/branch` *(tested)*. For agy the held presence lock wins.

### 4.5 Subagents and teammates

In-process subagents are not peers. They share their parent's process, and in Claude Code its session id. A message sent from inside one is attributed to its root session, and hooks that run inside one show nothing.

A Claude teammate in its own tmux pane is treated the same way. It is recognised by `--agent-id` in its arguments and recorded as a child of the session named by `--parent-session-id`. It is not addressable and does not wait for messages, because Claude Code already gives it a channel to its lead.

### 4.6 Ending

A session that is not running keeps its peer, its address and its mail for the 30 days that messages are kept. After 7 days it is hidden from the default list. Running it again brings it back.

On the local hub a message does not expire before it is deleted, and a reply starts a new deadline. The main hub's 24-hour default would otherwise close every conversation a day after its first message.

## 5. Messaging

### 5.1 Addressing

`claude:<session id>` and `agy:<conversation id>` are addresses. A bare id works, and so does a unique prefix of 8 or more characters. `parent` means the caller's linked parent. An ambiguous address is refused with the candidates listed. Names are for display and are never accepted as addresses.

### 5.2 Commands and tools

```sh
vecnet local sessions [--all] [--json]
vecnet local send <address> "text" [--hold]     # starts a new thread
vecnet local reply <message id> "text" [--hold] # continues one
vecnet local inbox
vecnet local whoami
```

A message wakes an idle recipient unless it is sent with `--hold`. Both kinds are shown at the recipient's next hook run.

`vecnet local mcp` is a small MCP server with its own tools: `vecnet_sessions`, `vecnet_send`, `vecnet_reply`, `vecnet_inbox` and `vecnet_thread`, plus `vecnet_wait` for interactive agy. It does not forward the hub's `/mcp`. The set is short because every session on the machine carries it.

### 5.3 Delivery

| Recipient | Working | Idle |
|---|---|---|
| Claude Code | prompt and tool hooks, between steps | woken by its waiter |
| agy | the hook before each model call; the stop hook catches messages that arrive during the last one | woken if a `vecnet_wait` is pending, otherwise shown at its next prompt |
| approval prompt open | after the user answers | – |
| not running | stored until it runs again | – |

**The local hook** is a separate entry point, `vecnet local hook`. It reuses the existing message framing. It does not use profile binding, the shared session registry, rebind windows or `VECNET_PROFILE`, and it takes no lock that another session holds. Those are built on one profile belonging to one session. Reusing them would silence both the local hook and a main-hub profile's hook in the same session *(tested)*.

- The first run shows waiting messages in full, like any other run.
- One run writes at most 4,096 bytes, oldest message first, so that the write succeeds or fails as a whole. A message that does not fit is cut and says how to read the rest.
- The hub records for each message whether it was shown in full. It acknowledges up to the first one that was not, and later messages already shown are not repeated.

**Waking.** The hub records the newest message it has woken each session for. A waiter fires when its session is idle and has a message that is neither shown nor already woken for, including one that arrived before the waiter started. One message wakes a session at most once. The wake is a fixed pointer; the prompt hook in the same turn shows the text inside the existing `<vecnet-inbox untrusted="true">` frame.

**Claude Code** uses a hook with the documented `asyncRewake` option. It waits on the local hub and exits when a message arrives. It works in sessions that skip permission prompts *(tested in the terminal on both versions)*.

- The session-start, prompt and stop hooks each try to arm it. Stop alone misses sessions that have not had a prompt, and turns ended by Esc or an API error *(tested)*.
- One waiter per Claude process survives, held by a lock on pid and start time. It exits when that process does, and serves whichever session is current there.
- Its timeout is set to 7 days. The default of 10 minutes would leave a session unreachable after a short idle. A long timeout was accepted, but a wait of days is untested.
- It is not armed in `claude -p`, where it delays exit.
- After about ten wakes in a row with no tool call, Claude Code sometimes ignored one *(tested)*. If no hook runs within 10 seconds of a wake, the hub clears the route, keeps the message, and tells the sender it is waiting for the next prompt.

Posting to Claude's session socket is not used here. Claude Code holds a post from an outside process for approval in sessions that skip permission prompts, and the documentation does not say whether an MCP server counts as inside. Vecnet does not change `crossSessionInbound` and does not claim a permission mode.

**agy** wakes when a background `vecnet_wait` call returns. The agent must make that call and repeat it after each wake.

- When a session that has a link or has exchanged messages ends a turn with no wait pending, the stop hook continues the turn once to ask for it.
- The local wait has no deadline of its own, so an idle session does not spend a turn every 15 minutes to renew it.
- After `/clear`, a wait belongs to a hidden conversation. The hub leaves it pending, does not count it as a route, and returns no mail to that conversation.
- It is not offered in `agy -p`, which would never exit.

A background shell command that exits on a message also wakes agy *(tested)*. It needs the same repeated action from the agent and is blocked where agy's terminal sandbox works, so it is not used.

### 5.4 What is installed, and where

| Client | Hooks | MCP server |
|---|---|---|
| Claude Code | `settings.json` in each config directory: session start, prompt, after tool, stop | `claude mcp add --scope user`, run once per config directory |
| agy | `~/.gemini/config/hooks.json`: session start, before model call, stop | `~/.gemini/config/mcp_config.json` |

Claude Code reads only the config directory a session was started with, and one user can have several. `enable` finds `~/.claude` and `$CLAUDE_CONFIG_DIR`, resolves symlinks so that each is handled once, and accepts `--claude-config-dir` for others. It never edits `.claude.json` itself, because running sessions rewrite that file. In `settings.json` and the agy files, everything vecnet does not own stays byte-identical.

Claude sessions that are already running do not start a new MCP server *(tested on 2.1.333)*. They can use the shell commands until they restart.

Per-project installs for main-hub profiles keep working beside this.

Vecnet does not edit either client's permission settings. If agy would prompt for these tools, `enable` prints an allow rule for the wait, inbox and session-list tools. It mentions the send and reply tools separately, because allowing those removes the gate described in 3.3.

### 5.5 What the sender learns

Every send returns two facts: the message is stored, and what will happen next.

- `arriving between steps`: the recipient is working.
- `waking`: the recipient is idle and has a wake route.
- `waiting for its user`: an approval prompt is open.
- `waiting for its next prompt`: the recipient is idle with no wake route.
- `not running`: stored until the session runs again, for up to 30 days.

A receipt follows when the message has been shown. A successful write to a client is never reported as delivery.

### 5.6 Loops

The hub's existing limits apply: reply depth, thread budget and sends per minute. A local session may start 200 threads an hour. Two sessions answering each other stop at the depth limit, and the refusal says why and that new work can start with `send`.

## 6. Parent and child links

A link records where a session came from. It gives the parent no authority over the child.

Two kinds of evidence create a link, tried in this order:

1. **Process ancestry.** The nearest ancestor process that is a client with a live session is the parent. This covers children started directly from a client's shell tool, across clients *(tested)*. The walk stops at Claude's background daemon, which belongs to whichever session first started it.
2. **A launch token.** A child in a tmux pane has no such ancestor. `vecnet local launch-token`, run by the parent, asks the hub for a single-use token valid for one hour. The launcher passes it with `tmux split-window -e VECNET_LAUNCH=…`. The first session to present it is linked to the session that asked for it, so grandchildren that inherit the variable are not.

Inherited session variables alone never create a link. A tmux server started inside one session hands that session's id to panes opened by another *(tested)*.

**Not linked:** children detached with `nohup` or `setsid`, started as a systemd service, started inside a sandbox that hides outside processes, opened in tmux without the token, and Claude background sessions. They can still be addressed by id.

**Helper scripts.** A script that starts a client in tmux passes the token in its `split-window` call when `vecnet local` is enabled. It behaves as before when it is not, or when the command fails. Such scripts live outside this repository.

**On linking.** The child is told its parent's address with its first prompt. The parent is told the child's address at its next step, without being woken. A child started by a Claude Code subagent links to the main session.

## 7. Hosts in the web UI

### 7.1 Connecting a machine

The operator creates a host invite in the web UI or with `vecnet host invite`. On the machine, `vecnet local enable --web --hub URL --token -` redeems it and stores a **host credential**. `--web` without a stored credential or a token fails and prints the command to run.

A host credential can only post that host's report. Host credentials and invites have their own tables, which only the redeem and report endpoints check, so every other endpoint answers 401. The operator can revoke a host. A host is identified by the id issued at enrolment; its hostname is a label, so two machines with the same name stay separate.

### 7.2 The switch

`web.list` in `~/.config/vecnet/local.toml` decides whether the machine reports. It is `false` unless `--web` sets it. The local hub reads it, so the main hub cannot turn it on. Turning it off sends one empty report and then stops.

Messaging and transcripts will get their own switches when they exist. Neither is implied by `web.list`.

### 7.3 Report

- A full snapshot on change, at most every 2 seconds, and at least every 30 seconds. A new last-activity time alone is not a change.
- Contents: host label, vecnet version, and for each session the client, id, name, title, working directory, model, state, last activity and parent.
- No message text, prompt text, transcript content, command lines or environment. A title may quote the conversation.
- At most 200 sessions and 256 KiB. A larger list is cut to the most recently active, and the page says so.

The main hub keeps the latest snapshot in memory only. The database holds the host's id, label, credential and last-seen time, saved at most once a minute. After 90 seconds without a report the host is shown as offline and its session list is dropped. There is no history.

### 7.4 Page

A **Hosts** entry in the navigation opens `#hosts`: one section per host, with its sessions as a table and children indented under their parents. Columns are client, name and title, state, working directory, model and last activity. The existing operator activity stream carries only the id of a host that changed, and the page then reads that host from an operator-only endpoint. Nothing on the page can be acted on in this release. Titles and paths are rendered as text.

Anyone holding the operator secret can read every host's report.

### 7.5 Later, not in this release

Messaging sessions from the web UI, then live transcripts (issues 100 to 103). Both need web sign-in that expires first. Sessions can run without permission prompts, so either would turn a stolen operator secret into control of the machine.

## 8. Staying up to date

The hub already checks npm for new releases and can install one: an exact version, with install scripts disabled, followed by a check and a restart. The local hub reuses that with `updates.auto`, set by `enable --auto-update` and off otherwise.

- It checks every 6 hours. It then installs the release, restarts itself, and runs one repair pass for the other managed pieces. The repair keeps the Node path each service already uses.
- If the installed package is already newer than the running hub, it checks that package and restarts into it.
- It never downgrades, and an older vecnet copy on the machine must not either. Today an old copy's maintenance can replace a newer daemon; that fix comes first.
- Hooks use the new version at their next run. MCP servers in running sessions keep the old one until the session restarts, so the local hub must work with the previous minor version.
- If the check fails, it reinstalls the previous version, and `vecnet local status` says so.

The check covers the version, the binary format and that it runs. It does not prove who published it. An automatic update runs whatever the `vecnet` npm account publishes, which is the same trust as `npm install -g vecnet` without a person in between.

## 9. Failure behaviour

| Failure | Behaviour |
|---|---|
| Local hub down | hooks stay silent within 300 ms and never block a turn; sends fail with the reason |
| Main hub down or slow | local messaging is unaffected; reports resume when it returns |
| Client changes an undocumented file format | the affected fields go blank and `status` reports `unsupported version`; hooks still register sessions |
| Waiter dies or times out | the route is cleared, and senders see `waiting for its next prompt` |
| Client killed | its waiter exits, and its session becomes not running |

## 10. Work this depends on

These come from the review and land first:

- Background maintenance restarting services or replacing a newer version with an older one (stage 1).
- Claude session rows being refused when group-writable (stage 1).
- Hooks for Claude, agy or pi doing nothing when a Codex variable is inherited (stage 4).

## 11. Stages

Each stage is reviewed, merged on green CI, and ends with an npm release.

1. **Messaging and updates:** sections 3 to 5 and 8, for Claude Code and agy, without the scan.
2. **Links:** section 6, with the helper scripts.
3. **Hosts:** section 7 and the scan. The main hub must be deployed before machines report.
4. **Codex and pi:** pi through its existing hook. Codex can send and read at once, and receives pushes when its thread is bound.

## 12. Tests and acceptance

Automated, with real clients, stub models, isolated homes, no access to the desktop keyring, and a private tmux server:

- agy → Claude and Claude → agy, each with the recipient working, idle, waiting on an approval and stopped, and Claude both with and without permission prompts.
- Every row of the tables in 4.3 and 4.4, including `/clear` with a wait pending and one client nested in another.
- One session with a main-hub profile hook and the local hook, with and without `VECNET_PROFILE`, receives one message from each hub. The same with the main hub accepting connections and never answering.
- A message too long to show causes one wake, and the session then stays idle. Fifteen wakes in a row that need no reply lose no message.
- A session killed and resumed still wakes. A session open before `enable` can be woken after its next prompt.
- Links for headless and tmux children in both directions, a stale tmux server, a reused token, and a Claude background session.
- `enable` twice, `disable`, and `enable` over existing hooks, leaving unrelated settings byte-identical.
- An opted-out session never appears in `sessions` or in a report. A host credential is refused on every other endpoint. No report is sent while the switch is off.
- A message older than 30 days is gone from the database.

Measured on a machine that is not overloaded: a hook run with nothing to deliver adds under 50 ms at the median, and an idle local hub with 40 sessions uses under 1% of one core.

Before stage 1 is called done, real agy and Claude Code sessions with real models exchange messages in both directions on one machine, each waking the other, including after several idle hours. If real models do not keep `vecnet_wait` running, stage 1 still ships, and the release notes and `status` say that agy receives messages at its next prompt.

## 13. Out of scope

Bridging local sessions to peers on the main hub, or between two machines. macOS and Windows. Launching, interrupting or approving from the web UI. Listing in-process subagents. Notifying a parent when its child finishes a turn. Isolation between processes of one OS user.
