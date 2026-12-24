# Build-box lane (`just bb`)

Run tests and gates on a LAN build box instead of xsm. `just bb <command…>`, from any vecnet worktree:

1. picks a box (see Box choice below);
2. rsyncs the worktree to `~/bb-src/vecnet4/<lane>/src/` on the box (lane = worktree basename, lowercased);
3. installs the pinned toolchain on first use (about a minute, once per box);
4. runs the command there under `build2` (8 GiB RAM, no swap, 4 CPUs), with output streamed;
5. pulls back `SHOTS_DIR` and any source files the command wrote;
6. exits with the command's status, or with 74 when the command succeeded but the files it wrote could not be pulled back.

```sh
just bb go test -count=1 ./...
just bb CGO_ENABLED=1 CC=/usr/bin/gcc go test -race ./internal/hub/
just bb build2 node --test --test-concurrency=2 internal/ui/jstest/
shots=".scratch/evidence/ui-$(date -u +%Y%m%dT%H%M%S)-$$"
BB_JOBS=2 just bb "SHOTS_DIR=$shots" just ui-shots
BB_JOBS=2 just bb UI_CPU_THROTTLE=4 "SHOTS_DIR=$shots-repeat" just ui-repeat 3 sidebar thread
just bb just validate-protocol
just bb bash -c '[ ! -f connectors/launcher/package.json ] || (just ln-setup && just ln-check)'
```

Commands are argv, not a shell string: use `bash -c '…'` for `||`, `&&`, pipes or globs. `NAME=VALUE` words in front of the command set the remote environment, and so do the allowlisted names (below) when they are set in the caller's environment, so `CGO_ENABLED=0 just bb go test ./...` works too.

## What runs where

| On xsm | On the box |
|---|---|
| `scripts/bb/bin/build2 <cmd>`: an 8 GiB / 4-CPU scope inside the host's 2-core `agent-build.slice` | the whole command runs in one 8 GiB / 4-CPU scope via `<lane>/bb/bin/build2`; `build2` calls inside it share that scope |
| `go … -p 2` | `build2 go … -p N` is rewritten to `-p $BB_JOBS` (1–4, default 4); `GOFLAGS=-p=$BB_JOBS` covers commands without `-p` |
| Go 1.27.1 (CachyOS) | Go 1.27.1 (upstream tarball) |
| Node 22.23.3 | Node 22.23.3 (pinned tarball; the box's own Node is not used) |
| Playwright from the headless-browser-screenshots skill | Playwright 1.61.1 from `scripts/bb/playwright/package-lock.json`, chromium-headless-shell 1228 |
| python3 + jsonschema 4.26.0 | a uv-built venv with the same pins, so `validate-protocol` checks the examples |
| Inter 4.1, JetBrains Mono 2.304 (system packages) | the same font files (byte-identical upstream releases), linked into the lane HOME for fontconfig |

Everything runs under `nice -n 10` with `timeout $BB_TIMEOUT` (default 7200 s) and the `build2` caps below. `-race` needs cgo: pass `CGO_ENABLED=1 CC=/usr/bin/gcc`; every candidate box has gcc at `/usr/bin/gcc`.

For the full blob/hub race gate on x-p35, allow an explicit 45-minute package
timeout. The existing hub backfill fixtures insert 100,000 unrelated events and
deliveries repeatedly; race instrumentation of pure-Go SQLite can exceed Go's
default 10-minute package timeout. Keep their bounded-scan assertions and run
both full packages to completion:

```sh
BB_HOST=x-p35 BB_JOBS=4 just bb CGO_ENABLED=1 CC=/usr/bin/gcc build2 go test -race -p 2 -count=1 -timeout=45m ./internal/blob/ ./internal/hub/
```

The remote command gets a clean environment (`env -i`): lane-private `HOME`, `TMPDIR` and `TMUX_TMPDIR`, shared `GOCACHE`/`GOMODCACHE`, `GOTOOLCHAIN=local`, and `VECNET_BB=1`. Nothing reads or writes the box user's dotfiles.

The wrapper resolves the existing `~/bb-src/vecnet4` base physically before deriving lane, toolchain and cache paths, so `HOME`, `TMPDIR`, XDG and other runtime paths use the target volume when `bb-src` is a symlink.

## Box choice and fallback

`BB_HOST=<host>` pins a box. Otherwise the first reachable host in `BB_HOSTS` wins; the default is `x-boss x-tall x-p35 x-tuf x-19`. When the first box fails its probe (an mDNS miss costs about 7 s), the fallback is cached for 10 minutes in `$XDG_RUNTIME_DIR/vecnet-bb/host`, so a burst of checks does not pay the probe each time. `BB_HOSTS` is also the host list for `just bb-clean`.

- **x-boss** (32 threads, ~200 GB free) is the preferred box from 2026-11-05 (Max: "use x-boss for builds instead"); it is first in the default list. x-p35's disk is shared with other projects and filled up that day.
- **x-alpha** (48 threads) is the preferred box once it is back. It was down on 2026-11-04 for a few days, so it is left out of the default to avoid a failed probe on every run. From xsm, `x-alpha.local` did not resolve, and `x-alpha.lan` (10.100.0.160) and 10.100.0.161 gave no ARP reply. The IPv6 link-local fallback cannot work while xsm is on Wi-Fi. When it returns, put it first: `BB_HOSTS="x-alpha x-tall x-p35 x-tuf"`, or change the default in `scripts/bb/run.sh` and `clean.sh`. The first run bootstraps it.
- **x-tall** (12 cores, 15 GiB, load about 3): the default. The proof runs below used it.
- **x-p35** (8 cores, 7.5 GiB free, load under 1 on 2026-11-04): has every required tool; not yet bootstrapped.
- **x-tuf** (8 cores, 23 GiB free): has the tools but is busy (load 13 on 2026-11-04).
- **x-19**: no ssh config entry and does not resolve; kept last.

## From a worktree without `scripts/bb`

The wrapper copies its own `scripts/bb` to `<lane>/bb/` on the box, so it can test any vecnet checkout, including branches cut before it existed. The tested checkout is the git top level of the current directory (`BB_ROOT` overrides it):

```sh
just -f /path/to/checkout-with-bb/justfile -d /path/to/other-worktree bb go test ./...
```

Use `BB_JOBS=<n>` (1–4) to change the Go `-p` cap.

## Resource caps (`build2`)

`scripts/bb/bin/build2 <command…>` runs the command in a transient systemd user scope: `MemoryMax=8G`, `MemorySwapMax=0`, `CPUQuota=400%`, `OOMPolicy=continue`. Every process the command starts is charged to the scope, including `go test` package binaries, Node workers, Chromium and demo hubs (the one exception, `just bench`'s limited-mode hub, gets its own stricter scope — see below). The 4 CPUs are a ceiling on CPU *time*, not a visible CPU count: `nproc`, Node's `os.availableParallelism()` and Go's default `GOMAXPROCS` report 4 on x-boss/xsm (cgroup-aware tools with nothing else restricting them), but an affinity-pinned run still reports the pin — a one-CPU pin reports 1 — a cgroup-unaware tool reports the host's CPUs, and an explicit `GOMAXPROCS` always wins.

- **Where it applies.** The justfile prepends `scripts/bb/bin` to `PATH`, so every recipe's `build2` is the shim, and every local build, test, lint, screen, packaging, publish and conformance step in the justfile is wrapped (`build`, `test`, `bench`, `validate-protocol`, `validate-blob-fixtures`, `test-ui`, `ui-shots`, `ui-repeat`, `codex-smoke`, `codex-appserver-smoke`, `check-evidence`, `evidence-publish`, `mcp-conformance`, `npm-build`, `npm-pack`, `npm-check`, `ln-setup`, `ln-typecheck`, `ln-test`, `ln-e2e`). The named exceptions are operator and interactive actions, not checks: `fly-deploy`/`fly-init`/`fly-backup`, `release`, `dogfood`, `dogfood-packed`, `ln-install`, `ln-run`, plus trivial one-shot probes inside otherwise capped recipes (`diff`, `readelf`, `command -v`, version reads, the jsonschema availability probe). `remote.sh` runs each `just bb` command through `<lane>/bb/bin/build2`. A `build2` call made from inside a build2 scope (for example `scripts/ui/lib.mjs` building the demo) runs directly and shares the outer cap. `just bench` is covered too: its driver runs in the scope, its unconstrained hub runs directly in the scope instead of escaping it in a sibling scope, and its limited-mode hub keeps its own stricter 512 MiB / no-swap / 1-CPU scope — the constraint that mode measures. systemd scopes cannot nest, so that scope is a sibling of the build2 scope, not a child, and it is started with `--slice` set to the driver's own user-manager slice (derived from the driver's cgroup; a user scope without `--slice` always lands in the default `app.slice`, which on xsm would escape the shared `agent-build.slice` budget): the bench is bounded by the two scopes together (at most 8.5 GiB and 5 CPUs' time where nothing tighter applies; on xsm `agent-build.slice` bounds both scopes, and the bench verifies at start-up that the hub's scope really sits in the driver's slice). That aggregate is the documented benchmark exception. Running `bin/vecnet-bench` directly, outside the capped helpers, leaves the hub in its own uncapped scope — not the path agents should use.
- **xsm.** When the user manager has `agent-build.slice`, the scope is placed in it, so the host-wide 2-core / 12 GiB limit shared by every agent still holds. The bare `build2` on xsm's `PATH` is the host helper, which has only that shared limit. Call the repo shim by path outside `just`.
- **At the cap** the kernel OOM-kills the largest process in the scope, which surfaces as exit 137 or a Go package reported `signal: killed`. That is a symptom, not proof — a plain `exit 137` and an externally SIGKILLed process look identical. Confirm with a kernel OOM line naming the `build2-*.scope` (`journalctl -k`), or the scope's `memory.events` `oom_kill` counter while the scope still exists. `OOMPolicy=continue` keeps the runner alive to report it. `build2` also moves an unset or `/dev/shm` `TMPDIR` to disk-backed `/tmp/build2-$USER`, because tmpfs pages count against the cap. That directory is created mode 700 and validated on every use: a regular file, a symlink, or an entry owned by another user at that path is refused with exit 73 (a pre-created attacker or leftover entry cannot redirect or brick temp files); an explicit `TMPDIR` elsewhere is kept as-is.
- **No user systemd** (no `systemd-run`, or no reachable user bus): `build2` exits 69 instead of running uncapped. Under `just bb`'s `env -i`, it derives `XDG_RUNTIME_DIR` and the bus address from `/run/user/$UID`. GitHub Actions is unaffected: the release workflow's sparse checkouts exclude the justfile and `scripts/bb` (they take only `cmd`, `internal`, `connectors`, `scripts/ci` and `scripts/npm`), and the evidence workflow runs `node scripts/evidence/check.mjs` directly on its full checkout — so CI never invokes `build2` or the justfile.
- `systemd-run` runs with `--expand-environment=no` where the host's binary supports it (systemd 254+), so `$VAR` and `${x##*/}` in arguments reach the command verbatim. Older `systemd-run` would reject the flag outright — every wrapped command would die — and never expanded arguments anyway, so `build2` probes `--help` and passes the flag only when it is advertised. A reachable user manager says nothing about the version.

Verify on a host: `scripts/bb/bin/build2 bash -c 'c=$(sed -n "s/^0:://p" /proc/self/cgroup); cat /sys/fs/cgroup$c/memory.max /sys/fs/cgroup$c/memory.swap.max /sys/fs/cgroup$c/cpu.max; nproc'` prints `8589934592`, `0`, `400000 100000`, `4` on x-boss (the `nproc` reading depends on the host, as above). `bash scripts/bb/remote.test.sh` checks the same caps plus nested-scope sharing through the `just bb` remote path; `bash scripts/bb/build2.test.sh` checks the launch itself (flag probing, caps, slice nesting, exit 69, `TMPDIR` validation in a private mount namespace) against PATH-shadowed systemd fakes.

## Lanes, locking and isolation

```
~/bb-src/vecnet4/
├── .toolchain/   go-1.27.1, node-v22.23.3, uv, py venv, playwright-1.61.1, ms-playwright
├── .cache/       go-build, gomod, npm, uv (shared; safe for concurrent use)
└── <lane>/
    ├── src/      synced worktree (rsync --delete confined here)
    ├── bb/       the wrapper's own scripts/bb (remote.sh, bootstrap.sh, bin/build2)
    ├── home/     lane HOME
    ├── tmp/      TMPDIR + TMUX_TMPDIR; demo builds, data dirs, tmux sockets
    ├── shots/    unique remote capture generations (retained with the lane)
    └── owner     host:path of the worktree that owns the lane
```

- One run per lane at a time: a local `flock` (`$XDG_RUNTIME_DIR/vecnet-bb/<host>-<lane>.lock`) serialises runs from the same worktree, so a second sync never rewrites a tree under a running command. Different worktrees use different lanes and run in parallel.
- A lane remembers its owner and refuses another checkout with the same basename. Set `BB_LANE=<name>` to pick a different lane.
- The screen scripts' tmux servers (`-L oui-<pid>`), demo hubs (`127.0.0.1:0`), build dirs and `reap-demos.sh` (`REAP_ROOTS=$TMPDIR`) all stay inside `<lane>/tmp`. Two lanes ran screen scripts on x-tall at the same time without touching each other.
- If the ssh session ends (Ctrl-C, dropped link), `remote.sh` notices it has been reparented and stops the command's process group.

## Sync rules

Sent: the worktree minus `.git`, `node_modules/`, `.worktrees/`, `.data/`, `.demo-data/`, `.scratch/`, `bin/`, `backups/`, `__pycache__`, and secret-shaped files (`.env*`, `*.pem`, `*.key`, `auth.json`, `.netrc`, `credentials*`). No test needs the source's `.git`: the hook-install tests `git init` their own repositories in `t.TempDir()`. Box-side `node_modules` (from `just ln-setup`) and `bin/` survive between runs.

Environment forwarded: `CGO_ENABLED CC CXX GOFLAGS GORACE GOEXPERIMENT GODEBUG UPDATE_GOLDEN SHOTS_DIR REAP_MIN_AGE BB_JOBS BB_TIMEOUT NODE_OPTIONS`, plus names listed in `BB_ENV`. Names containing KEY, TOKEN, SECRET, PASS, CRED, AUTH, COOKIE or SESSION are refused. Nothing from `~/.config/vecnet`, no LLMP key, no ssh agent (`-a`).

## Coming back

- **SHOTS_DIR**: a new local path (relative to the worktree root or absolute) maps to a unique `<lane>/shots/capture-…` on the box. Existing local destinations are refused without deletion. After a successful command, rsync copies into fresh `.shots-transfer.*` staging beside the destination; only a successful transfer promotes it to the requested path and prints `captures: PATH`. Transfer failure returns nonzero; failed staging remains for inspection, with no completed destination. A failed remote command is not handed off. Remote generations remain until lane cleanup.
- **Files the command wrote** (goldens with `UPDATE_GOLDEN=1`, a `go.sum`): pulled back when their content differs, unless the local copy changed during the run (it is then left alone, with a message). If the transfer fails, the files are still in `<lane>/src/` on the box, and `just bb` exits 74 unless the command itself failed. The next run's sync overwrites them there, so copy them by hand first or run the command again. `BB_PULLBACK=0` turns this off. `just ui-shots` creates fresh ignored output by default; `.scratch/` is excluded from automatic source-file pull-back, so pass a new `SHOTS_DIR` explicitly as above to retrieve captures. Individual screen helpers and standalone index checks retain the `.scratch/evidence/ui` default. Box shots use the same Inter and JetBrains Mono as xsm, so layout and line breaks match. The pixels still differ, because the box has different font rasterisation and fallback fonts (DejaVu, where xsm has Noto). Keep historical committed PNGs; publish exactly the completed local `captures: PATH` with `just evidence-publish PATH` and commit a verified public receipt (see [the evidence guide](EVIDENCE.md)). `just check-evidence` rejects staged new or modified evidence media while allowing removals and application assets.

## First-run bootstrap

`scripts/bb/bootstrap.sh` runs on every call. Once the toolchain exists, it only checks stamps. The first time on a box it downloads Go, Node, uv and the two fonts (checksums pinned in the script), builds the Python venv, runs `npm ci` for Playwright, and installs the chromium headless shell. That took about a minute on x-tall, under a lock so that concurrent lanes do not race. It needs `curl tar xz sha256sum tmux` on the box. It warns when `just` or `gcc` is missing. It never uses sudo or installs packages. Before bootstrapping, `run.sh` checks that `remote.sh`, `bootstrap.sh` and an executable `bin/build2` exist both locally and in `<lane>/bb/` after the sync. If any are missing it stops with exit 78, rather than letting every `build2` call fail with 127. The repo's `bin/` gitignore once dropped the shim; `!scripts/bb/bin/` now keeps it tracked.

To upgrade a pin, change the version and checksum in `bootstrap.sh` (or the lockfile in `scripts/bb/playwright/`). The next run installs the new version beside the old one.

## Cleanup

```sh
just bb-clean <lane>          # removes ~/bb-src/vecnet4/<lane> on every reachable box
BB_HOST=x-tall just bb-clean <lane>
```

It removes only that full path. It leaves a box alone, and exits 1 after cleaning the others, while a local run holds the lane's lock or any process on the box has its cwd inside the lane. The lock files stay: they are empty, and deleting one would let a second run into a lane that is in use. The shared `.toolchain` and `.cache` are never removed by a recipe. Remove them by hand, by full path, only when no lane is running.

## Timings (x-tall, 2026-11-04)

| Command | Run time on the box | Notes |
|---|---|---|
| first-run bootstrap | 58 s, plus 8 s for fonts | once per box |
| `go test ./...` | 182 s cold (module download + compile), 52 s warm with `-count=1` | `-p 8` |
| `CGO_ENABLED=1 CC=/usr/bin/gcc go test -race -count=1 ./internal/store/ ./internal/hub/` | 204 s | |
| `just ui-shots` | 247 s; 93 PNGs | the pull of 93 PNGs over Wi-Fi adds 7–13 s |
| `build2 node --test --test-concurrency=2 internal/ui/jstest/` | 1.9 s | 141 tests |
| `just validate-protocol` | 1.4 s | runs the jsonschema example check |
| wrapper overhead, warm lane | 1–1.6 s | the first sync of a new lane takes about 10 s |

Fixed flake (2026-11-04): `scripts/ui/tui-subs.mjs` waited to see a subscription's `expired` health after `advance('3m')`. That row's token expires at the same instant, so the demo hub's events worker (a 1 s real-time step) pauses it as `token_expired` within a second. This is by design, not a hub bug: PROTOCOL §4.4 clamps a dot subscription's TTL to its access-token expiry, so a lapsing subscription and its token usually expire together; the connectors plan pauses token-expired subscriptions (re-subscribe lifts it, nothing is dropped); and the operator-ui plan ranks paused reasons before `expired` in health. On a slower box, the reload and capture lost that race. The script now waits for the hub to pause the row, then checks the settled `paused_token` row and its hub-clock `expired Nm ago` cell. A second flake, in `scripts/ui/rx-thread.mjs`, measured the thread before the delivery-matrix load had drawn the question's receipts line (24 px). It now waits for all four receipts first. Delaying the matrix response by 4 s reproduces the old failure every time; the fixed script passes with the same delay.
