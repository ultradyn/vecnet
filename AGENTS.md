# vecnet agent rules

## Builds and tests: always through the capped helpers

Run every build, test, lint and screen script through the repo helpers. They cap each command at **8 GiB of RAM (no swap) and 4 CPUs**:

- **`just <recipe>`** (`just test`, `just build`, `just test-ui`, `just ln-check`, `just ui-shots`, …). Recipes call `build2`, and the justfile puts this repo's `scripts/bb/bin/build2` first on `PATH`.
- **`just bb <command>`** runs the whole command in one capped scope on a build box. `BB_JOBS` is 1–4 and defaults to 4.
- **Anything without a recipe** gets the shim as a prefix: `scripts/bb/bin/build2 go test -p 4 -run TestX ./internal/hub/`. This covers one-off `go test`/`go build`/`go vet`, `node --test`, `python3` checks and `node scripts/ui/<name>.mjs`. Use the path, not a bare `build2`: on xsm the bare name resolves to the host's shared helper, which has no per-command memory cap.

Keep parallelism at 4 or below: `go … -p 4`, `node --test --test-concurrency=4`, `-j4`. This overrides the x-boss `-j6` default for vecnet. The 4 CPUs are a CPU-time quota, not a visible CPU count: on x-boss/xsm `nproc`, Node's `availableParallelism()` and Go's default `GOMAXPROCS` report 4, but a pinned run reports its pin and a cgroup-unaware tool reports the host's CPUs, so pass an explicit `-p`/`--test-concurrency` instead of trusting what a tool reports.

When a command exits 137, or Go reports a package as `signal: killed`, that is how hitting the 8 GiB cap usually looks — but it is a symptom, not proof: a command can exit 137 on its own, and an externally SIGKILLed process looks the same. Before blaming the cap, check for a kernel OOM line naming the `build2-*.scope` (`journalctl -k`), or the scope's `memory.events` `oom_kill` counter while the scope still exists. When it is the cap, find the test or build step that grows and fix it, keeping the cap. When `build2` exits 69, the host has no user systemd to enforce the caps; stop and ask Max. When it exits 73, `/tmp/build2-$USER` exists but is not a directory owned by you (remove it, or set `TMPDIR` elsewhere).

How the shim works and how to verify it: [docs/BUILDBOX.md](docs/BUILDBOX.md#resource-caps-build2).
