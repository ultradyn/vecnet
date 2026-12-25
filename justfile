# vecnet task runner. Recipes grow as the project does.

set shell := ["bash", "-euo", "pipefail", "-c"]

# Recipes resolve `build2` to the repo shim (8 GiB RAM, no swap, 4 CPUs per
# command; see AGENTS.md), ahead of any host build2.
export PATH := justfile_directory() / "scripts/bb/bin" + ":" + env_var("PATH")

default:
    @just --list

# Build both binaries into bin/
build:
    CGO_ENABLED=0 build2 go build -p 2 -ldflags "-X github.com/XertroV/vecnet/internal/mcpserver.Version=$(just version) -X github.com/XertroV/vecnet/internal/buildinfo.Version=$(just version) -X github.com/XertroV/vecnet/internal/buildinfo.CommitDate=$(git show -s --format=%cI HEAD)" -o bin/ ./cmd/...

# Build version (MCP serverInfo.version): UTC date.time + short commit (+dirty)
version:
    @echo "$(date -u +%Y.%m%d.%H%M)+$(git rev-parse --short HEAD)$(git diff --quiet HEAD -- 2>/dev/null || echo .dirty)"

# Run the test suite (two threads, capped by build2)
test:
    build2 go test -p 2 ./...

# Isolated hub benchmark; invoke via BB_HOST=x-boss BB_JOBS=2 just bb GOMAXPROCS=2 just bench ...
# The driver runs inside the build2 cap. Its limited-mode hub gets its own
# stricter 1-CPU / 512 MiB / no-swap scope (a sibling of the build2 scope —
# systemd scopes cannot nest; it is placed in the driver's own slice, and the
# bench is bounded by the two scopes together, the documented benchmark
# exception); unconstrained hubs share the build2 scope instead of escaping it
# in a sibling scope (see docs/BUILDBOX.md).
bench *ARGS:
    CGO_ENABLED=0 build2 go build -p 2 -o bin/vecnet-bench ./bench
    build2 bin/vecnet-bench {{ARGS}}

# Run the dev hub on the generated port; extra flags pass through
# (e.g. `just run --dev-ui-dir internal/ui/static` serves the operator UI from disk)
run *ARGS:
    CGO_ENABLED=0 build2 go run ./cmd/vecnet-hub --listen 127.0.0.1:45752 --data-dir .data --public-url http://127.0.0.1:45752 {{ARGS}}

# Check built binaries carry no x86 ISA-needed stamp (must print 0 for each; see docs/DEPLOY.md)
isa-check: build
    for b in bin/vecnet-hub bin/vecnet; do notes=$(readelf -n "$b"); n=$(grep -c 'x86 ISA needed' <<<"$notes" || true); echo "$b: $n"; [ "$n" = 0 ]; done

# Initialise a local dev hub's operator in .data/ (prints the secret once)
hub-init NAME="Max":
    CGO_ENABLED=0 build2 go run ./cmd/vecnet-hub init --data-dir .data --operator-name {{NAME}}

# Deploy to Fly (builds the image remotely from Dockerfile; Max runs this, tests never do).
# A clean checkout exactly at a release tag deploys as that release version, so the
# hub's update check can compare it with npm; anything else keeps the date+hash version.
fly-deploy:
    #!/usr/bin/env bash
    set -euo pipefail
    commit=$(git rev-parse --short HEAD)
    version=$(just version)
    if git diff --quiet HEAD -- && tag=$(git describe --exact-match --tags --match 'v[0-9]*' HEAD 2>/dev/null); then version=${tag#v}; fi
    ~/.fly/bin/flyctl deploy --remote-only -a vecnet --yes --build-arg VECNET_VERSION="$version" --build-arg VECNET_COMMIT="$commit" --build-arg VECNET_COMMIT_DATE="$(git show -s --format=%cI HEAD)"

# Create the operator on the deployed hub (prints the secret once)
fly-init:
    fly ssh console -C "/vecnet-hub init --data-dir /data --operator-name Max"

# Copy the live hub.db off the Fly volume to backups/ (manual; nightly copy: docs/DEPLOY.md)
fly-backup:
    mkdir -p backups
    fly ssh sftp get /data/hub.db "backups/hub-$(date -u +%Y%m%dT%H%M%SZ).db"

# Show the wayfinder frontier: open, unblocked, unclaimed tickets
frontier:
    #!/usr/bin/env bash
    cd .scratch/vecnet/issues
    for f in *.md; do
        status=$(grep -m1 '^Status:' "$f" | awk '{print $2}')
        [ "$status" = "open" ] || continue
        blocked=$(grep -m1 '^Blocked by:' "$f" | sed 's/^Blocked by:[[:space:]]*//' | tr -d ',')
        ok=1
        for b in $blocked; do
            dep=$(ls "$b"-*.md 2>/dev/null | head -1)
            [ -n "$dep" ] && grep -q '^Status: resolved' "$dep" || ok=0
        done
        [ "$ok" = 1 ] && echo "$f  [$(grep -m1 '^Type:' "$f" | awk '{print $2}')]  $(head -1 "$f" | sed 's/^# //')" || true
    done

# Check the embedded schema copy has not drifted, then validate docs/protocol/examples
# against the envelope schema (the example check needs python3 + jsonschema; skipped without it)
validate-protocol:
    diff -u docs/protocol/envelope.schema.json internal/envelope/schema.json || { echo "internal/envelope/schema.json has drifted from docs/protocol/envelope.schema.json" >&2; exit 1; }
    if python3 -I -c 'import jsonschema' 2>/dev/null; then build2 python3 -I scripts/validate_examples.py docs/protocol; else echo "skip: python3 jsonschema not installed (examples are also checked by go test ./internal/envelope)"; fi
    just validate-blob-fixtures

# R2 worked examples, reference schema and CLI dependency boundary (build box only).
validate-blob-fixtures:
    build2 python3 -I scripts/validate_blob_examples.py

# Show every ticket with status and type
tickets:
    @cd .scratch/vecnet/issues && for f in *.md; do printf '%-36s %-9s %-10s %s\n' "$f" "$(grep -m1 '^Status:' "$f" | awk '{print $2}')" "$(grep -m1 '^Type:' "$f" | awk '{print $2}')" "$(head -1 "$f" | sed 's/^# //')"; done

# Independent demo, seeded once; --reset starts a fresh scenario.
ui-demo *ARGS:
    CGO_ENABLED=0 build2 go run -p 2 ./internal/opseed/demo --listen 127.0.0.1:49575 --data-dir .demo-data --dev-ui-dir internal/ui/static {{ARGS}}

# Pure UI model tests.
test-ui:
    build2 node --test --test-concurrency=2 internal/ui/jstest/

# Opt-in live Codex hook check, coordinator-run on a prepared build box only.
codex-smoke: build
    build2 node scripts/codex/hook-smoke.mjs

# Opt-in live Codex app-server connector check: coordinator-run on xsm only, with
# Max's go-ahead (VECNET_CODEX_APPSERVER_SMOKE=1); otherwise prints `skipped: …`.
codex-appserver-smoke: build
    build2 node --disable-warning=ExperimentalWarning scripts/codex-appserver-smoke.mjs

# Screen scripts run serially; helpers are not executable checks.
ui-shots:
    #!/usr/bin/env bash
    set -euo pipefail
    SHOTS_DIR=$(build2 node scripts/ui/capture-generation.mjs)
    export SHOTS_DIR
    bash scripts/ui/reap-demos.sh
    build2 node --test --test-concurrency=2 scripts/ui/lib.test.mjs scripts/ui/closer.test.mjs
    for script in scripts/ui/*.mjs; do
        case "$script" in */lib.mjs|*/tmux.mjs|*/ansi.mjs|*/shots-index.mjs|*/shot-paths.mjs|*/capture-generation.mjs|*.test.mjs) continue ;; esac
        build2 node "$script"
    done
    build2 node scripts/ui/shots-index.mjs
    printf 'captures: %s\n' "$SHOTS_DIR"

# Publish ignored captures and emit a verified public receipt (docs/EVIDENCE.md).
[positional-arguments]
evidence-publish directory *ARGS:
    build2 node scripts/evidence/publish.mjs "$@"

# Reject staged additions or modifications to evidence media; deletions are allowed.
check-evidence:
    build2 node scripts/evidence/check.mjs

# Run screen scripts N times each, run i into $SHOTS_DIR/<script>/run-<i>, to
# check their PNGs agree. UI_CPU_THROTTLE=4 slows the browser to expose load races.
# e.g. just bb SHOTS_DIR=.scratch/vecnet/mine/rep just ui-repeat 3 sidebar thread
ui-repeat N +SCRIPTS:
    #!/usr/bin/env bash
    set -euo pipefail
    base="${SHOTS_DIR:-.scratch/ui-repeat}"
    bash scripts/ui/reap-demos.sh
    failed=0
    for s in {{SCRIPTS}}; do
        for i in $(seq 1 {{N}}); do
            if SHOTS_DIR="$base/$s/run-$i" build2 node "scripts/ui/$s.mjs"; then echo "ui-repeat: ok $s run-$i"
            else echo "ui-repeat: FAIL $s run-$i"; failed=$((failed + 1)); fi
        done
    done
    exit $((failed > 0))

# Run a command on a build box against this worktree: sync, run, stream,
# pull back SHOTS_DIR + files it wrote, exit with its status (docs/BUILDBOX.md)
[positional-arguments]
bb +ARGS:
    bash {{quote(justfile_directory())}}/scripts/bb/run.sh "$@"

# Remove one lane (a worktree basename) from the build boxes
bb-clean LANE:
    bash {{quote(justfile_directory())}}/scripts/bb/clean.sh {{quote(LANE)}}

tui *ARGS:
    CGO_ENABLED=0 build2 go run -p 2 ./cmd/vecnet tui {{ARGS}}

# launcher: first-time setup in a worktree (dev dependencies only)
ln-setup:
    #!/usr/bin/env bash
    set -euo pipefail
    cd connectors/launcher
    manager=(pnpm)
    command -v pnpm >/dev/null 2>&1 || manager=(corepack pnpm)
    build2 "${manager[@]}" install --frozen-lockfile --child-concurrency=2

# launcher + hub-client: type-check
ln-typecheck:
    #!/usr/bin/env bash
    set -euo pipefail
    cd connectors/launcher
    manager=(pnpm)
    command -v pnpm >/dev/null 2>&1 || manager=(corepack pnpm)
    GOMAXPROCS=2 build2 "${manager[@]}" exec tsc -p tsconfig.json

# launcher + hub-client: unit tests against this checkout's vecnet; pass files to narrow
ln-test *ARGS: build
    #!/usr/bin/env bash
    set -euo pipefail
    shopt -s nullglob
    files=({{ARGS}})
    [ ${#files[@]} -gt 0 ] || files=(connectors/hub-client/test/*.test.ts connectors/launcher/test/*.test.ts connectors/launcher/test/backends/*.test.ts)
    # Without VECNET_BIN the tests run whichever vecnet is on PATH.
    bin={{quote(justfile_directory() / "bin/vecnet")}}
    [ "${VECNET_BIN:-$bin}" = "$bin" ] || echo "ln-test: ignoring VECNET_BIN=$VECNET_BIN; testing $bin" >&2
    VECNET_BIN="$bin" build2 node --disable-warning=ExperimentalWarning --test --test-concurrency=2 "${files[@]}"

ln-check: ln-typecheck ln-test

# launcher: end to end against a real hub and fake backend
ln-e2e: build
    build2 node --disable-warning=ExperimentalWarning --test --test-concurrency=1 connectors/launcher/test/e2e/*.test.ts

ln-run *ARGS:
    node --disable-warning=ExperimentalWarning connectors/launcher/src/main.ts {{ARGS}}

# coordinator/Max only; never enables the unit
ln-install:
    #!/usr/bin/env bash
    set -euo pipefail
    dest="$HOME/.local/share/vecnet-launcher/$(git rev-parse --short HEAD)"
    mkdir -p "$dest"
    rsync -a --delete --exclude node_modules connectors/hub-client connectors/launcher "$dest/"
    ln -sfn "$dest" "$HOME/.local/share/vecnet-launcher/current"
    install -Dm0644 connectors/launcher/systemd/vecnet-launcher.service "$HOME/.config/systemd/user/vecnet-launcher.service"
    echo "installed $dest; run: systemctl --user daemon-reload"

# Check a deployed hub's MCP and OAuth contracts (bearer in VECNET_MCP_TOKEN).
mcp-conformance ORIGIN:
    build2 node scripts/mcp-conformance.mjs {{quote(ORIGIN)}}

# Stage the npm package with CLI + hub binaries for Linux x64/arm64.
npm-build:
    build2 node scripts/npm/build.mjs

# Pack exactly the staged release files; output: dist/vecnet-<version>.tgz.
npm-pack: npm-build
    build2 npm pack ./dist/npm --pack-destination ./dist

# Dogfood: swap freshly built binaries into the existing npm install (restart hub/agents after).
dogfood:
    #!/usr/bin/env bash
    set -euo pipefail
    native="$(npm prefix -g)/lib/node_modules/vecnet/native/$(node -p 'process.platform + "-" + process.arch')"
    [ -x "$native/vecnet" ] || { echo "no npm install at $native; run: just dogfood-packed" >&2; exit 1; }
    just build
    # install(1) replaces the file, so running MCP/hub processes don't hit "text file busy".
    install -m0755 bin/vecnet bin/vecnet-hub "$native/"
    "$native/vecnet-hub" --version
    echo "installed into $native; restart vecnet-hub and agents to pick it up"

# Dogfood the real npm package: pack this checkout and install it (PREFIX defaults to npm's global prefix).
dogfood-packed PREFIX="":
    #!/usr/bin/env bash
    set -euo pipefail
    prefix="{{PREFIX}}"
    [ -n "$prefix" ] || prefix="$(npm prefix -g)"
    version="$(node -p 'require("./npm/package.json").version')"
    just npm-pack
    npm install --global --prefix "$prefix" --no-audit --no-fund "./dist/vecnet-$version.tgz"
    echo "installed vecnet $version (built from $(git rev-parse --short HEAD)) under $prefix; restart vecnet-hub and agents"

# Verify the packed release in an isolated npm prefix and temporary hub.
npm-check:
    build2 node --test --test-concurrency=2 scripts/npm/*.test.mjs

# Bump the npm version on a clean master checkout, then push a release tag to GitHub.
release VERSION:
    #!/usr/bin/env bash
    set -euo pipefail
    if [ -n "$(git status --porcelain)" ] || [ "$(git branch --show-current)" != master ]; then
        echo "run releases from a clean master checkout" >&2
        exit 1
    fi
    release_version={{quote(VERSION)}}
    node --input-type=module - "$release_version" <<'JS'
    import {releaseInfo} from './scripts/npm/release.mjs';
    releaseInfo({name: 'vecnet', version: process.argv[2]});
    JS
    remote_tag=$(git ls-remote gh "refs/tags/v$release_version")
    if git show-ref --verify --quiet "refs/tags/v$release_version" || [ -n "$remote_tag" ]; then
        echo "release tag v$release_version already exists" >&2
        exit 1
    fi
    npm --prefix npm version "$release_version" --no-git-tag-version --ignore-scripts --package-lock=false
    git add npm/package.json
    git commit -m "chore: release v$release_version"
    git tag "v$release_version"
    git push --atomic gh HEAD:refs/heads/master "refs/tags/v$release_version"
