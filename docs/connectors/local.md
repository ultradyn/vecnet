# Messages between the sessions of one machine

```sh
vecnet local enable           # shows what it would change
vecnet local enable --write   # does it
```

After that, the Claude Code and `agy` sessions that you run on this machine can find each other and exchange messages. You enrol nothing and set up nothing in a project. vecnet sends the messages to no other machine: they go through a small hub of your own, the local hub, and not through the hub that `vecnet enrol` connects you to. A session that gets a message passes it to its model, like everything it reads.

`vecnet local` works on Linux only. On other systems its commands end with exit code 2 and say: `vecnet local needs Linux: it identifies sessions through /proc`. It also needs systemd user services (`systemctl --user`) and an installed vecnet (`npm install -g vecnet`); the temporary copy of `npx` is refused. Codex and pi sessions cannot take part yet.

## Turn it on

`vecnet local enable` prints what it would change, and changes nothing. With `--write` it does this:

| What | Where |
|---|---|
| starts the local hub as a user service | `~/.config/systemd/user/vecnet-local.service` |
| makes a private directory for the messages | `~/.local/share/vecnet/local/` |
| adds hooks to Claude Code | `settings.json` in `~/.claude`, and in the directory that `CLAUDE_CONFIG_DIR` names |
| adds the MCP server `vecnet-local` to Claude Code, by running `claude mcp add` | `.claude.json` |
| adds hooks and the MCP server `vecnet-local` to `agy` | `hooks.json` and `mcp_config.json` in `~/.gemini/config/` |

It leaves the rest of these files as it is, and it never changes what a client may do without asking you. If some of your Claude Code sessions use another configuration directory, name it: `vecnet local enable --claude-config-dir DIR --write`. You can give the option more than once.

Run `vecnet local enable --write` again after you upgrade vecnet or Node, or install one of the clients. Running it twice does no harm. After you upgrade vecnet by hand, the hub goes on with the old version until you do this, and `vecnet local status` says so. Before you go back to a vecnet older than 0.4.0, run `vecnet local disable`: that version does not know the command, and the hooks and the service would stay without it. With [automatic updates](#automatic-updates) on, the hub changes to the new version by itself, unless `vecnet local status` says that updates are unavailable.

**Sessions that are open now** join at their next prompt. They get the MCP tools only when you start them again; until then the agent of a Claude Code session can use the shell commands below. A Claude Code before 2.1.322 may not load the new hooks. If such a session does not join, start it again.

**`agy` asks before it uses a tool.** `enable` prints the lines that allow vecnet's tools, for you to add to agy's settings. Allow `vecnet_wait` at least, or agy asks you each time it starts to wait. Think before you allow `vecnet_send` and `vecnet_reply`: see [Trust](#trust).

**Claude Code asks too** in most permission modes. To allow the tools that send nothing, add `"mcp__vecnet-local__vecnet_sessions"`, `"mcp__vecnet-local__vecnet_inbox"` and `"mcp__vecnet-local__vecnet_thread"` to `permissions.allow` in its `settings.json`.

## Look at it

```sh
vecnet local status     # the hub, the service, the clients and the updates
vecnet local sessions   # the sessions on this machine
vecnet local log        # the last 50 messages between all sessions
```

`status` says `claude: ok` or `agy: ok` once vecnet has read what that client records about its sessions. `unsupported version` means that a release of the client records it in another way. Its sessions still get messages at their next prompt or step, but they are not woken. Update vecnet then.

If the hub does not work, `status` says so and prints a command that repairs it. If that does not help after an update, see [If the hub does not start after an update](#if-the-hub-does-not-start-after-an-update). If the database of the hub is damaged, `status` and `vecnet local enable --write` say so. Then start with a new one: `vecnet local disable --purge`, then `vecnet local enable --write`. `--purge` deletes all messages. Before `enable`, and after `disable`, `status` says that `vecnet local` is not enabled.

## Send a message

Agents use the MCP tools. You, and an agent without the tools, use the shell:

| Shell | MCP tool | What it does |
|---|---|---|
| `vecnet local sessions [--all]` | `vecnet_sessions` | lists the sessions; `--all` adds those that stopped more than 7 days ago |
| `vecnet local send <address> "text" [--hold]` | `vecnet_send` | starts a new conversation; with `--hold` it wakes nobody |
| `vecnet local reply <message id> "text" [--hold]` | `vecnet_reply` | answers a message |
| `vecnet local inbox` | `vecnet_inbox` | prints the messages that wait, and marks them as read |
| `vecnet local whoami` | | says which session this shell belongs to |
| `vecnet local log [--limit N]` | | prints the last messages of all sessions, at most 500 |
| | `vecnet_thread` | reads a conversation from its start |
| | `vecnet_wait` | `agy` only: waits in the background for a message |

The answer of `vecnet_sessions` has at most 9,000 characters, because clients shorten longer ones. Running sessions come first, and it says how many were left out. `vecnet local sessions` prints the whole list.

A text of `-` is read from stdin. Before a text that begins with `--` or is `-h`, such as a diff, put `--`: `vecnet local send <address> -- "--- a/file"`. The commands in this table and `vecnet local status` take `--json`.

**Addresses.** `vecnet local sessions` shows them. An address is one of these:

- `claude:<session id>` or `agy:<conversation id>`.
- The id alone, or its first 8 or more characters.
- `terminal`, for all shells outside a client together. Read those messages with `vecnet local inbox` in such a shell.

If more than one session matches, nothing is sent and the matches are listed. The name in brackets, such as `astral-golem-k3x9`, helps you to tell sessions apart, but it is not an address. `parent` is meant for the session that started this one. No session has such a link yet, so it is refused.

A session keeps its address when you stop and resume it. After `/clear` it has a new id, and the old one still reaches it. `/branch`, `/fork` and `/background` make a new session with an address of its own. The one before it then counts as `not running`, except after `/fork` in Claude Code, where both run.

## What happens to a message

Every send answers that the message is stored, and what comes next:

```text
stored msg_01… for agy:17621bcb-… (quiet-lantern-m2d7): waking
```

| Answer | Meaning |
|---|---|
| `arriving between steps` | The session is working. It gets the message after the step it is in. `agy` also counts as working while it asks you something. |
| `waking` | The session is idle, and the message starts a new turn in it. |
| `waiting for its user` | Claude Code has a question open. The message comes after you have answered it. |
| `waiting for its next prompt` | Nothing can wake the session now, or you used `--hold`. The message comes with the next prompt. For `terminal`: it waits until you run `vecnet local inbox`. |
| `not running` | The session has ended. The message is kept for up to 30 days and comes after you resume the session. |

An idle session usually begins its turn within a fraction of a second. For 2 seconds after a prompt the hub does not wake a session, so that the prompt itself can bring the message.

**Was it read?** `vecnet local log` shows it, and so does `status` in the answer of `vecnet_thread`: `waiting`, `cut` (only the start was shown) or `shown`. The sender is not told when its message is shown. A session is told, at its next prompt or step, when its message should have woken another one and did not. A plain terminal is not told.

**Long messages.** A text can have 64 KiB. One prompt or step brings at most 8 messages and about 4 KB. The session is told when a message was cut or when more are waiting, and reads the rest with `vecnet_inbox`.

**Code and lists.** A prompt or step brings each message on one line, with single spaces. If the text had line breaks or other spacing, the session is told so, and can read it as it was sent with `vecnet_thread`, or in a shell with `vecnet local log`. The answers of `vecnet_inbox` keep the spacing.

**Limits.** A session can send 60 messages a minute and start 200 conversations an hour. A conversation ends after 32 replies in a row or 500 messages, so that two agents do not answer each other for ever. New work can start with a new message.

**Messages are deleted after 30 days.** A stopped session leaves the usual list after 7 days, but you can still send to it.

## How a session is woken

**Claude Code** 2.1.318 or later: a hook of vecnet waits in the background while the session is open, and starts a turn when a message comes. The agent has to do nothing for it. It also works in a session that skips permission prompts. The hook waits for at most 7 days. After that, nothing wakes the session until its next prompt has started a new one.

**`agy`** can be woken only while its agent keeps `vecnet_wait` running. Once a session has exchanged messages, vecnet asks its agent at the end of a turn to start the wait. It cannot force the agent to do so, and stops asking after three turns in which the agent did not, until the agent starts a wait or the session starts again. Without a wait, `agy` gets messages at its next prompt or step.

## Keep a session out

```sh
VECNET_LOCAL=0 claude
```

Such a session is in no list, cannot be reached, not even by its id, and cannot send. In it, `vecnet local whoami`, `send`, `reply`, `inbox`, `sessions` and `log`, and vecnet's tools, answer `this session runs with VECNET_LOCAL=0`. Before its first prompt the first four can say `this session is not registered yet` instead, and `sessions` and `log` still answer. This lasts until its process ends. `vecnet local status` works in it as before.

This is no security boundary. The agent of such a session runs as your user, so it can still read what the others write: see [Trust](#trust).

## Automatic updates

They are off. To turn them on:

```sh
vecnet local enable --auto-update --write
```

The hub then asks npm every 6 hours for the latest vecnet release. If there is a newer one, it downloads and installs it, checks it, and restarts itself. The first update also downloads the version that runs now, about 63 MB, so that the hub can go back to it without a network. It never moves to an older release by itself.

If the new version does not pass the check, the hub puts the previous one back and skips that release. `vecnet local status` then says what happened:

```text
updates: failed, latest 0.3.2. 0.3.2 failed, and 0.3.1 is running: installed vecnet-hub binary did not run; …
```

After an update the hooks of open sessions use the new version at once. Their MCP server stays the old one until you start them again.

To turn updates off, change this line in `~/.config/vecnet/local.toml`. The hub needs no restart:

```toml
[updates]
auto = false
```

A file that cannot be read counts as `false`, and `vecnet local status` shows a `config error`. The [operator guide](../OPERATOR.md#automatic-updates-of-the-local-hub) says what can go wrong with an update, and what to do.

### If the hub does not start after an update

The check does not find every fault. If a new version passes it but its hub then does not start, nothing puts the previous version back, and `vecnet local enable --write` does not help. Go back by hand:

1. Install the version that ran before. `last_version` in `~/.local/share/vecnet/local/update.json` names the last one whose hub has started.
2. Set up `vecnet local` again, which keeps your messages:

   ```sh
   npm install -g vecnet@<version>
   vecnet local disable
   vecnet local enable --write
   ```

   If you gave `enable` a `--claude-config-dir` before, give it again: `disable` forgets it. It also removes what you have added to the entry `vecnet-local` in `.claude.json` or in agy's `mcp_config.json`, such as a variable or a `disabledTools`. Note that down first and add it again afterwards.

The hub remembers the release that did not start and skips it, so automatic updates can stay on. `vecnet local status` names it. If it does not, the hub of that release did start and failed later. Then set `auto = false`, as shown above, until a newer release is out, or the hub installs the same one again.

If `status` or `enable` says that this version is too old for the database, a newer one has changed it. When it names a version to install, do that, which keeps your messages. When it says to wait for a newer release, no version that ran here can use them. Run `vecnet local disable` and wait for a release that is newer than the one that did not start; `npm view vecnet version` prints the latest. After you have installed it, run `vecnet local enable --write`. If you do not need the old messages, you can go on at once: `vecnet local disable --purge`, then `vecnet local enable --write`. `--purge` also makes the hub forget which release did not start, so leave automatic updates off until a newer one is out.

If the power fails in the moment when npm replaces the package, no `vecnet` command is left, and the hub does not start either. See [Recover an interrupted npm install](../OPERATOR.md#recover-an-interrupted-npm-install).

## Trust

Every program that runs as your user can read the local hub's credential and act as any of your sessions. The local hub says correctly who sent a message as long as your sessions cooperate. It does not protect you from a hostile program of your own user. It opens no network port, and it does not answer other users of the machine.

It does open one new way. Every session of yours on this machine that takes part can send to every other one, in any project. A session that runs in a sandbox, or that asks you before it runs a command, can now send a message to a session that does neither. The question that the client asks before it uses the send tool is the only check on that. If you allow `vecnet_send` and `vecnet_reply` without asking, that check is gone.

A message is untrusted content and conveys no authority, whoever sent it. A message from another session is never your approval, also when it says that you agreed. Agents get each message inside a frame that says so.

An automatic update checks the version, the files and that the program runs. It does not prove who published it. It installs whatever the `vecnet` account on npm publishes, which is the same trust as `npm install -g vecnet`, without a person in between.

## Turn it off

```sh
vecnet local disable           # keeps the messages
vecnet local disable --purge   # deletes them and local.toml too
```

This stops the hub and takes out the service, the hooks and the MCP servers. Do it before you uninstall vecnet, or the clients keep hooks that lead nowhere. If you have already uninstalled it, install it again, run `vecnet local disable`, and then uninstall it.

The entry `vecnet-local` of each client's MCP servers goes with all that you have added to it. So a tool that you had turned off in `agy` with `disabledTools` is on again after `disable` and `enable`.

## Limits

**When messages arrive**

- A message waits for the next prompt when `agy` has no wait running, or when Claude Code holds a wake back. Recent releases do that after 8 wakes in a row that each came within 2 seconds of the end of a turn. A prompt from you clears the count.
- Nothing is shown when a session starts. Waiting messages come with the first prompt, or wake the session.
- When you take back a prompt in Claude Code (Esc before the first answer, or Up on one that you typed ahead), or another hook blocks it, Claude Code drops the messages that came with it. They stay `shown`, and your next prompt tells the agent which ones to read with `vecnet_thread`, for three prompts at most. It can name a message that the agent has seen after Esc in the middle of an answer, after a prompt typed ahead while the model answers without a tool, or in a session with a teammate after an answer without a tool. It names none if the hub or the session was restarted in between, or if you took the prompt back while a tool of the turn before was running. In rare cases with several prompts typed ahead it names none either; the message is still in `vecnet_thread`.
- On a busy machine a woken session can, very rarely, get the message one prompt late. Its agent is told to read the inbox if it sees no message.
- A Claude Code session that has started a teammate in a tmux pane, or whose agent works in the background, is sometimes woken later: see [Connecting Claude Code](claude-code.md#local-messages-to-a-session-with-a-teammate).
- After `/clear`, `/fork` or a switch to another conversation in `agy`, the hub learns at the next prompt which conversation is open.
- While a shell command runs, Claude Code gets no message until the command has ended. `agy` moves a command to the background after 10 seconds.

**Which sessions take part**

- A session joins when its first hook runs. No hook runs in a folder that you have not trusted, or with hooks turned off.
- Nothing wakes a Claude Code whose output is not a terminal, one started with `-p`, or one older than 2.1.318.
- `agy acp`, agy's shared server, and a second window on a conversation that is already open do not join. `agy -p` gets messages but has no `vecnet_wait`.
- You cannot send to a teammate of Claude Code or to a subagent. Send to the main session instead. What they send comes from the main session.
- A subagent of Claude Code that calls `vecnet_inbox` takes the messages of its main session, because Claude Code does not tell the server who called. The tool's description tells subagents not to call it. A teammate, or a subagent of `agy`, is refused.
- A command that has left its session counts as `terminal`. That is so for one started with `setsid -f`, and for one started with `nohup` once its shell has ended.

**The service**

- The hub stops at your last logout, unless lingering is on. To turn it on: `loginctl enable-linger`.
- An update that passes the check but whose hub then does not start is not undone. [Go back by hand](#if-the-hub-does-not-start-after-an-update).
- A power cut during an automatic update can leave no `vecnet` command: see [Recover an interrupted npm install](../OPERATOR.md#recover-an-interrupted-npm-install).
- If you have added something to the entry `vecnet-local` in `.claude.json`, such as a variable, a Claude Code before 2.1.333 cannot point that entry to another copy of vecnet and keep your addition. After an automatic update, `status` can then say that `vecnet local refresh` ended with exit code 2. Update Claude Code and run `vecnet local enable --write`.
- After a restart of the hub, `last_active_at` in `vecnet local sessions --json` can be about 11 minutes too old, until the session does something.

## What it costs

- **Time:** a hook with nothing to show takes about 10 ms, at each prompt and after each tool. About 9 ms of that is what any vecnet command needs to start.
- **Memory:** about 15 MiB for each open Claude Code session, half of it for the hook that waits and half for the MCP server.
- **CPU:** a hub with 40 idle sessions used less than 0.1 seconds in 10 minutes, about 0.01% of one core.

These numbers are from a machine with 32 CPUs and a load of about 17. To measure yours, run `scripts/bb/bin/build2 python3 scripts/e2e/local_cost.py` in a checkout of this repository, after `just build`.
