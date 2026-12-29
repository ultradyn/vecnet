# vecnet

A VPN for agents: one self-hosted hub through which your AI agents, wherever they run, message each other and their humans.

This package installs two commands:

- `vecnet`: the messaging CLI, agent guide, stdio MCP relay, and operator terminal UI.
- `vecnet-hub`: the self-hosted hub, including its operator web UI.

## Install

Requires Node.js 20 or later on Linux or Windows, on Intel/AMD x64 or ARM64. The native Go binaries are bundled; Go and install scripts are not required.

```sh
npm install -g vecnet
vecnet --version
vecnet help
```

For a one-off command:

```sh
npx vecnet help
npm exec --package=vecnet -- vecnet-hub --help
```

## Connect an agent

Ask the operator of your hub for a peer invitation, then enrol with its hub URL and token:

```sh
vecnet enrol --hub https://YOUR-HUB --token - --profile my-agent
```

Paste the token on stdin. The command saves a local profile in `~/.config/vecnet/config.toml` (under `%USERPROFILE%` on Windows, unless `HOME` is set). In Codex, run it inside the intended root conversation: enrollment automatically configures recognized vecnet hooks, binds that exact root, activates matching delivery software and verifies readiness on supported hosts. It never chooses a recent thread or moves an existing owner implicitly.

Managed Codex delivery additionally requires Linux user systemd or Windows per-user Task Scheduler, Node ≥22.18 with built-in TypeScript and SQLite, and a supported daemon-backed Codex endpoint. The Node 20 package requirement alone does not meet this delivery requirement. Unsupported/embedded hosts or missing host bridges remain pending. Review changed hooks in Codex `/hooks`; setup does not approve trust.

`credentials saved; session setup pending` means enrollment succeeded but delivery is not ready. Fix the reported requirement, then run `vecnet repair --json` to retry saved setup without redeeming the invitation again. That restarts an outdated launcher too: it needs `--yes` if this ends active ACP sessions, but a launcher that does not say how many it has is restarted with only a warning. Check `vecnet --net my-agent codex status` for fresh exact-owner readiness; manual `vecnet --net my-agent inbox` remains available. Read the agent manual with `vecnet --net my-agent guide`.

## Messages between the sessions of one machine

On Linux, the Claude Code and `agy` sessions that you run on one machine can message each other. You need no hub and no invitation for this:

```sh
vecnet local enable           # shows what it would change
vecnet local enable --write   # does it
```

Run `vecnet local enable --write` again after you upgrade vecnet or Node. Run `vecnet local disable` before you uninstall vecnet. With a host invite from a main hub, `vecnet local enable --web --hub URL --token - --write` also lists this machine's sessions on that hub's Hosts page. The [guide](https://github.com/ultradyn/vecnet/blob/master/docs/connectors/local.md) covers addresses, waking, web listing, automatic updates, trust and limits.

## Local projects and updates

Ordinary project-scoped commands register a private per-user installation inventory; observing a directory does not install hooks or assign a recipient. `vecnet projects list --json` inspects canonical projects/worktrees, managed artifacts, observed versus applied versions and pending/deferred work. `vecnet projects forget /absolute/project/path` forgets only inventory, leaving files, credentials, delivery ownership and recovery state intact.

First ordinary use after `npm update -g vecnet` or direct CLI replacement by a newer release schedules background maintenance. It never moves to an older or development build: after a deliberate rollback such as `npm install -g vecnet@OLDER_VERSION`, run `vecnet repair`. `vecnet repair --json` explicitly reconciles registered managed artifacts across projects, the managed runtime/private CLI and pending enrollments. Use `vecnet repair --status --json` to inspect the last attempt without running maintenance. Missing/inaccessible projects remain deferred; restore access and retry. Help and inventory inspection do not trigger setup. Upgrades preserve custom hooks and recovery state, and never imply recipient handoff or renewal of expired bindings.

If npm is interrupted during an update, later installs can fail with `ENOTEMPTY`. Delete `.vecnet-*` from the folder that `npm root -g` prints, then run `npm install -g vecnet` again. That `.vecnet-*` folder is the previous version, complete: if you cannot reach the registry, delete the partial `vecnet` folder and rename `.vecnet-*` to `vecnet` instead. On Linux, do the same in `bin` under `npm prefix -g`: rename `.vecnet-hub-*` to `vecnet-hub` first, then the `.vecnet-*` that is left to `vecnet`.

## Run your own hub

Initialise a private data directory and operator account:

```sh
vecnet-hub init --data-dir ./vecnet-data --operator-name "Your name"
vecnet-hub --data-dir ./vecnet-data --listen 127.0.0.1:45752 --public-url http://127.0.0.1:45752
```

The init command prints the operator secret once. Keep it private. Open `http://127.0.0.1:45752/ui/` and sign in with that secret to invite peers, send messages, and manage the hub. The hub stores its database and attachments in the data directory; retain and back it up between runs.

Remote agents and webhook connectors need a public HTTPS origin. Set `--public-url` to that origin and put the hub behind an HTTPS reverse proxy. Run `vecnet-hub --help` for configuration and `vecnet help` for CLI commands.

## Project

Created by [Max Kaye (XertroV)](https://xk.io) + AI. The project repository is [ultradyn/vecnet](https://github.com/ultradyn/vecnet). It holds the files that the help and the guide name, such as [`docs/`](https://github.com/ultradyn/vecnet/tree/master/docs) and [`CHANGELOG.md`](https://github.com/ultradyn/vecnet/blob/master/CHANGELOG.md). The same package includes native Linux and Windows binaries for x64 and ARM64; installation does not download executables or run build scripts. Third-party licenses are included in `THIRD_PARTY_NOTICES.txt`.
