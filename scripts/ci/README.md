# Release CI scheduling and acceptance

The workflow preserves full native Linux x64 / Windows x64 / Windows ARM64
Go, Node and E2E coverage. Five Linux lanes execute two complete whole-root
groups each (10 Linux partitions) and four Windows lanes per platform execute
five complete whole-root groups each (20 Windows partitions per platform). Three independent
Linux producer jobs cross-compile platform-selected test packages once in six
bounded groups, after cold-dependency stages; source/hash-bound bundles include
native test2json. Consumers validate/copy to private physical temp, discover
root names natively, then execute binaries with original package cwd—no native
toolchain setup, relinking or repeated go test driver. Test binaries and native
test2json use normal Go linker stripping (`-s -w`), without changing production
binaries or weakening source/hash receipts. Packages with20+roots are partitioned
whole-root. Smaller packages also split when they have at least two roots and
whole-package process elapsed >8s. On Windows, if no whole measurement is
available, the sum of root hints is used instead. Cheap, unknown-small,
single-root and no-test packages remain whole. The 8s split threshold and
packet caps are scheduling policy,
not a measured speedup or a claim that the native budget passes.

Finalized Go test bundles travel as one solid `go-tests.tar.zst` archive of the
contents of `dist/go-tests`, encoded on Linux with `zstd -9 --long=27 -T4`
inside the existing 53s command owner. Artifact upload uses compression level 0
to avoid recompressing it. Consumers download to `dist/go-test-archive`, then
expand with native `tar` in a separate one-minute step before source restore;
the restore bootstrap is inside the archive. Source/hash validation, native
discovery and execution retain their existing order. The parent's R31 Linux
probe reduced the 275,969,980-byte R30 ZIP to 117,595,459 bytes in 4.190s;
decoding took 0.644s with all 55 files byte-identical, and a truncated archive
failed. These are local codec measurements; network savings, native Windows
tar support and the strict full-run <300s / step <60s acceptance remain unproven.

`go-timings.json` started with complete PASS root maxima from all 14 native Go jobs
in R12 (run 44271362850, attempt 1, source `6845842d`): Windows used four
workers with `GOMAXPROCS=1` and independent fixture executable copies. Windows
weights use the maximum observed PASS across x64 and ARM64. Whole-package
elapsed is distinct from filtered packet elapsed.
Unknown roots use the median complete PASS root cost for their package, or
0.1s when entirely unobserved. Failed, skipped and unfinished observations are
censored; a root that passed on x64 can still have a censored ARM64 record.
Startup uses the median nonnegative package PASS elapsed minus summed root
elapsed, excluding overlapping same-package processes because test2json does
not identify which process emitted an event. Go leaves parallel subtests out of a
root's elapsed time, so the importer takes the time from the root's start to its end,
less its pauses, where that is longer.

Windows root weights retain the prior refreshes, including R31's measured
replacement of the interrupted-publication root after its directory-walk fix.
The R38 refresh takes the maximum of each retained hint and complete PASS root
times from R37 runs 44415327162 and 44416023762 at source `9645a20c` (x64/ARM64).
It adds nine previously unweighted roots and raises 733 existing hints; no hint
decreases. Failed, skipped and unfinished observations contribute no timing.
Linux, package fallbacks, whole-package costs and startup hints remain unchanged.
Whole-package costs require a successful non-overlapping process covering the
exact discovered root set; these new imports supply root costs only.
The next refresh applies the same rule to run 50614477275, attempt 1, source
`53760c7d`, for both platforms: it adds 202 Windows and 282 Linux roots and
raises 1,133 and 559 hints; no hint decreases and no other field changes.
`rootRefreshes` records the run and its log hashes. Replaying that run's own
costs lowers the modeled worst Windows group from 36.2s to 26.1s on x64 and from
40.7s to 27.9s on ARM64. Slow hosted runners can still exceed the 53s owner.
Three Claude CLI hints predate fixtures that no longer wait on the disk or on
PowerShell; reset them only from a native run of the new fixtures.
The refresh after that is for Windows only, from run 51540743027, attempt 1, source
`cf80a40b`: it adds 52 roots, raises 729 and drops one removed test. Replaying
that run's costs lowers the modeled latest ARM64 lane end from 281s to 259s and
its worst group from 47.8s to 34.7s (measured: 287s and 50s); x64 stays near
230s. The six roots that shared the slowest group now have six groups, but their
hints include the disk stall described below: reset them from a run of the
cheaper fixtures.
The refresh after that is also for Windows only, from three runs, attempt 1 of each:
51600770011 (`05ec5eef`), 51601782536 (`97019e64`) and 51611271430 (`efa4ec0d`).
It adds 62 roots and raises 874. It also lowers 55 hints, the first refresh to do
so: a hint is replaced by the slowest of the six passes (three runs, two
platforms) when all six were below half of it less one second. Those tests had
become cheaper, or had stalled once, and their old hints kept space free that the
slower tests needed. Attempt 2 of the last run was not used for the refresh.
Replaying its costs lowers the modeled longest lane from 111s to 92s on x64 and
from 109s to 92s on ARM64; the worst group stays near 33s and 30s.
The refresh after that was for both platforms, from the first two complete runs after
the Windows tests moved to the work disk, attempt 1 of each: 51740756785
(`00db9bd6`) and 51741311268 (`98d6668c`). It kept the larger of hint and
measurement for each root, and no hint fell. Each run was replayed with hints
refreshed from the other one, so that no run judged its own times. The modeled
longest Windows lanes fell from 58s and 54s to 54s and 45s on x64, and from 49s and
54s to 48s and 47s on ARM64. Replacing all Windows hints by the new times did worse
than keeping the larger from only two runs, because times of single runs
vary: a tenth of the roots over half a second took at least 44% longer in the
second run than in the first.
The hints of 67 newer tests, those of hooks and claims on a slow line, came from a
development machine and not from CI: the slowest of three passes, for Windows under
Wine. These tests consist mostly of fixed waits.
The newest refresh replaces both platforms' hints from five complete work-disk runs,
attempt 1 of each: 52159579456 (`df09485b`), 52160742165 (`bf1255ea`), 52161336309
(`ae833d66`), 52167651883 (`cf7b1ee6`) and 52168421608 (`cf7b1ee6`). Each root that
ran takes the second largest of its complete PASS times (Windows: x64 and ARM64
together, up to ten passes; Linux: up to five passes), floored at 0.01s; absent
roots and all other fields stay unchanged. This adds 52 Windows and 64 Linux roots,
raises 432 and 1,086, and intentionally lowers 2,655 Windows and 1,355 Linux hints
whose stale system-disk maxima (roughly three times too high and unevenly so) skewed
lane totals. Together with lane-first Windows placement (`windowsGroupTargetSeconds`
= 20s in `schedule.mjs`), held-out replay (four runs planning the fifth) lowers the
longest Windows x64 lane from 79, 79, 71, 74, 100s to 62, 59, 58, 59, 68s and ARM64
from 81, 84, 82, 80, 67s to 57, 62, 55, 60, 56s, with the longest single Windows
group unchanged at 36s (48.5s at 1.35x, below the 51.5s step owner).
The last two refreshes are small and take times of native runs for Windows only. Run
52303713134 (`b507df0a`) gave 2 roots without a hint, and 9 that took more than twice
their hint and 2s, most of them because their parallel subtests had not been counted.
Run 52322201065 raised 9 more by the same rule and replaced the estimates of three
tests, two of which had become shorter. Tests that were newer than that run have
estimates from a development machine. Six Linux hints are such estimates as well: the
changed ones of `TestAutomaticEnrollmentWaitsForNextConnectorStatus`,
`TestRetentionOneRowSliceIndependentOfPolicyHistory` and
`TestLinkCodeLockoutOutlastsTheWriteLock`, and the new ones of
`TestLocalProjectIdentityIsWhatGitSays`, `TestInstallAdviceOfAPrerelease` and
`TestPrerelease`. Reset them all from a native run.
The file retains source/run/attempt, log SHA256 and metadata receipts. Placement
estimates do not establish native throughput or waive the strict acceptance gates.

Lane 0 group 1 of each platform prints how many discovered roots have no hint,
and raises a workflow warning, not a failure, from 5%. To refresh, import complete
recent runs and either keep the larger hint per root or, when refreshing from at
least five runs on the current runner disk, take the second largest complete PASS
per root as above. Never replace `go-timings.json` with a single raw run: that drops
retained metadata and `rootHintAdjustments` and amplifies single-run variance.

Replay with `node scripts/ci/go-profile.mjs DIRECTORY OUTPUT SOURCE_SHA RUN_ID
ATTEMPT [INVENTORY_JSON]`. Without inventory the importer emits root costs only,
not whole-package elapsed. Inventory JSON binds `sha`, `run`, `attempt` and a
`platforms` map (`linux`, `windows-x64`, `windows-arm` → package/root arrays).
The importer requires the exact Go lane names and unique job IDs of
one complete geometry: historical 6+6+6, 2+6+6 and 5+5+5 or current 5+4+4. Job metadata must
match source/run/attempt and completion; the current archive also requires
matching `run.json` and each indexed log's SHA256 and byte length. The output
retains the raw log hashes. R12 supplies 2,557 Linux and 2,548 Windows observed
PASS roots, with 89 censored records. Of 2,559 Linux and 2,592 Windows discovered
roots, 2 Linux and 44 Windows roots have no PASS weight. The profile never
selects coverage.

The reduced `TestStateConcurrentWriters` fixture changed at `4db57b7a` from
1,600 claim attempts to 128, retaining eight competing writers and its property
assertions. Its Windows hint is reset from 21.69s for the old workload to the
2.21s complete-PASS maximum (x64 1.93s / ARM 2.21s) in source-bound run
`44471440331`, attempt 1, source `5946a271`. `rootHintAdjustments` records the
exact root, raw log hashes/lengths and fixture hash unchanged since that change;
all other hints, Linux values, censored records and original source metadata
remain intact. The run itself failed on two other x64 group deadlines.

With existing six Windows lanes, four groups and 33 jobs, replay over all 2,629
Windows roots reduces modeled maximum group load from 50.087s to 41.803s
(8.284s more headroom); worst lane rises from 129.140s to 135.273s. Forty-four
roots lack PASS weights and 101 observations remain censored. These are
execution placement estimates, excluding queue/setup/acceptance, and require
fresh strict native evidence.

Deterministic weighted
placement balances whole roots, then forms package packets within a partition:
at most8 roots and4 estimated root seconds, plus one observed startup hint.
An indivisible expensive root may exceed that placement cap; it is never split
or dropped. Spare workers can now execute multiple packets of the same package.
Every process receives independent private physical HOME/USERPROFILE, APPDATA/LOCALAPPDATA,
TMPDIR/TMP/TEMP and XDG config/cache/data/state/runtime directories, removed after it exits.
Original cwd, binary filenames and native assertions/hooks/cleanup remain intact. It is not a coverage allowlist: discovery alone supplies the inventory,
and unknown/new roots always receive a positive cost. Only the GitHub Actions
native Go group opts into six ordinary packets on Windows and four on Linux.
R16 showed genuine Node admission contention at six Windows packets before
the three exact caller exclusions below. The remaining ordinary callers and
throughput at this width still require native validation. The hosted runners
were observed with four CPUs.
Local Go execution, Node and other default pool callers use two.
A failure stops all queued work, drains every already-running worker and preserves
the first rejection. Compilation and bundle discovery have separate
capacity policies. The enclosing budget owns the
entire group and all descendants; no per-child budget multiplication.

Windows Go jobs prepare one genuine private, single-link Node image after native
bundle discovery, before the packet pool. An explicit CLI test-binary utility
copies the source, checks private ownership and independent source-matching
bytes, and runs the original real `--version` preparation with its 12s context.
Only success publishes a path. Read-only packet fixtures validate and borrow
that job image; they never remove it or fall back after an invalid path. Real
installation admission and its 15s version probe still run. Cold admission keeps
an independent never-executed copy. Security mutation cases prepare their own
independent mutable copy before valid setup; they never modify the job image.
An `always()` step
removes only the fixed fixture child of the native bundle, ignoring the published
path as a cleanup target. Both new Windows-only steps retain the 53s owner and
one-minute step deadline. This deduplicates preparation; the cause of the R35 ARM
and R36 x64 stalls and a native performance benefit remain unproven.

On Windows only, these discovered roots use exclusive singleton packets:
`TestSlowSSEConsumerDoesNotBlockSend`,
`TestCodexHookWindowsInstalledCommandPreservesArgv`, and
`TestLauncherWindowsManagedRepairPreservesServiceIntent`, plus the three CLI
roots that failed cold Node admission in R16: `TestLauncherWindowsInstallPreviewAndExplicitIntent`,
`TestLauncherWindowsInstallRejectsUnsafeDACLAndHardlinks`, and
`TestLauncherWindowsRepairPendingDriftUnit`, and the exact R21 failure
`TestLauncherWindowsInstallRejectsUnsafeExecutableBeforeExecution`. In the R21
full run its first valid cold Node probe failed under the ARM64 ordinary pool;
the same root passed in isolation in a separate diagnostic, after other tests.
It still runs all five original cases with independently isolated, prepared
mutable images; cold admission is covered separately. Each exclusive root runs serially
before the ordinary packet pool in its assigned group, with the same process
isolation, root filter and deadlines. The repair root still runs all four
original cases together, alone in its existing group slot: R16 recorded a
27.95s repair PASS, then the ordinary tail ran out of the 53s group budget.
Windows placement evaluates the serial prefix plus a six-worker packet
makespan, balancing whole lane totals first while each group stays within a
soft 20s target (`windowsGroupTargetSeconds`) so lanes finish together without
pushing any step near the 51.5s Windows owner. A root longer than the target takes
its group past it; work that fits beside that root still goes there. This is not a limit
or a forecast. All-15 launcher-fixture caller serialization was rejected in
replay because its stressed bins exceed the owner. Untested contention and
native queue/acceptance remain open; Linux placement is unchanged. The R21
archive replay did not establish a critical-path benefit from refreshing the
shared Windows timing profile or using separate architecture profiles, so the
existing timing profile and packet caps remain. The added isolation is a
functional admission candidate, not a CI budget fix.

Diagnostic runs 44294556720, 44295400381 and 44297999615 exercised these
roots under different loads with `GOMAXPROCS=2`, not Release Windows' `1`.
Earlier isolated repair samples from diagnostic run 44282441492 used `1`,
but were taken after other work in the same job. They support testing this
policy, not assuming the cold Release bin will pass or meet the budget.

Each platform's consumers wait only for its matching producers, not the
slowest of all three compile jobs or all four target jobs. YAML step/strategy anchors share identical
commands, not coverage exceptions. There are 45 executed jobs including acceptance
(44 before it); `schedule.mjs` supplies the audit cardinality. R12 completed
in 351s, with a 60s Linux Node artifact download and a failing ARM Go group.
The critical path was ARM Go lane 4, then acceptance; Linux Go started up to
49s after its producer and also finished late. Replaying the same R12 PASS
costs, the refreshed weights reduce the modeled worst ARM execution lane
from 161s to 142s versus stale placement. With archived producer times,
consumer setup/post, observed queue delay and acceptance, the model still
lands around 352s. Linux 4/6 and Windows 8 lanes did not support a sub-300s
run in the queue model, and alternative packet caps offered little ARM gain.
Job count, packet caps, isolation and all deadlines are unchanged. These
models are not a native pass or evidence that the clipboard failure is fixed.
Source producers retain full discovery. Native Go, package, acceptance and
Windows Node/E2E consumers restore source from their producer artifacts; Linux
Node/E2E retain sparse checkouts. Non-tag assembly checkout is shallow; pushed
version tags retain full ancestry. Actual native
completion under 300s and every step under 60s remain mandatory and unproven.
New roots/examples/fuzz seeds and small/no-test packages remain conserved.
Disposable testhub/preference stores copy a closed fully migrated image into
independent files, then regenerate identity material. FreshStore and the named
OpenFixtureStore explicitly select per-database NORMAL, including testhub clone
reopens: these fixtures assert logical state/rollback, not power-loss durability.
StartFull is reserved for FULL maintenance/diagnostic contracts; those assertions
remain unchanged. Direct store/default/migration and real packaged binary E2E
retain FULL. Production store.Open and operator policy are unchanged; no process
environment override or t.Setenv under parallel tests.

A test that flushes a lot of data slows every test beside it. In run 51540743027
TestSeedScale took 22s to checkpoint a 91 MB log on ARM64, and its group took
50s against 25s on x64. The large seed and backfill fixtures, and the compaction
tests of page accounting and fault handling, therefore run without fsync, and
testhub closes a finished store without fsync. Timing hints cannot show this
cost, because the time is charged to the neighbours: a new fixture that writes
tens of megabytes should not flush them.

Test processes get `-test.parallel=4`. Go's default is GOMAXPROCS, which is 1 on
Windows, and parallel tests that only wait would run one after the other.

The hosted Windows runners have a slow system disk (C:) and a faster work disk
(D:). `windows-temp.mjs` points TEMP and TMP of the Windows Go, Node and e2e jobs
to a private directory at the root of the work disk. It is not below the
workspace, because the launcher tests refuse a parent directory that other users
can write to. A runner with one disk keeps its system directory. The package
tests keep it too, because they install as a user would; only npm's cache and the
package that a test unpacks to read go to the work disk. The twelve Windows Go
lanes took 60s to 95s in run 51737857787, with this change, and 90s to 150s in
run 51734304442, before it. Two things are no longer covered outside the package
tests: a launcher or runtime below C:\Users, and in the Node and e2e jobs a
temporary path with a short 8.3 name.
Windows timing hints were refreshed from five work-disk runs using the second
largest complete PASS across x64 and ARM64 (up to ten passes per root, floored
at 0.01s) and paired with lane-first Windows placement (`windowsGroupTargetSeconds`
= 20s): stale system-disk maxima were roughly three times too high and unevenly
so, which left trial 2's longest x64 Go lane at 156s while the others finished
in 71 to 101s. Changing the planner without refreshing the hints makes lane
balance worse. In held-out replay (four runs planning the fifth), both together
lower the longest x64 lane from 79, 79, 71, 74, 100s to 62, 59, 58, 59, 68s and
ARM64 from 81, 84, 82, 80, 67s to 57, 62, 55, 60, 56s, keeping the longest
single group unchanged at 36s.

Node file discovery remains exhaustive. Measured file costs place whole files
across twelve groups with a positive fallback for unknown files. A hosted Linux or
Windows group runs three files at once, every other place two (`nodeWorkers`).
Files too long for one group have registration shards, at most one for each
group; the `split` map
in node-schedule.test.mjs lists them. In node-timings.json `seconds` is the cost
of the whole file, spread evenly over its `shards`, or a list with one cost for
each shard, for files whose shards differ much. The CI-only loader wraps actual node:test registration,
including parameterized/new roots; ordinal modulo selects each root once, while
nested assertions and hooks stay with the selected root. No source-name parser,
case allowlist, connector edits or suite timeout changes. A future suite-shaped
registration fails closed for review, not silently losing coverage. Each child
reports registered/selected counts and file elapsed time; all errors drain the
other worker and propagate. E2E files stay whole, two at
a time in each of two groups: one file in a group left a worker without work.

The web UI tests (`internal/ui/jstest/`) run in their own Linux job
(`test-node-ui (ubuntu-24.04)`) with no upstream dependency, using the idle
runners beside `target` and `test-compile-*`. The UI is plain JavaScript and
the same on every platform, so Windows does not repeat it.

Four independent target builds produce exact-source/version/toolchain/hash
receipts and all eight CLI/hub binaries. Node/E2E reuse those fresh matching
artifacts instead of repeating Go setup/builds. `build.mjs --assemble DIR`
validates the complete target set before packaging runtime, licenses and
BUILD_INFO. No-argument `build.mjs` still performs the original sequential local
build. Every native package gate verifies the same tarball checksum; publish
retains matching master/tag guard, npm12 trusted publishing/OIDC/provenance.

The four package artifact consumers restore the producer's committed
`scripts/ci`, `scripts/npm`, `npm` and complete `connectors` trees, plus root
and ancestor files. Package tests compare shipped launcher source against
those exact bytes; installed runtime, schemas and the systemd template come
from the tarball. Build stages this source archive beside the npm tool and
tested tarball in `npm-release`, outside the published payload and checksums.
Acceptance restores the same verified archive; the GitHub Release CLI uses
explicit `GH_REPO` without requiring a checkout. Source producers retain all
build and test inputs and the tag/master ancestry check.

The installed package is tested in two files, each in a step of its own:
`package.test.mjs` (commands, wrapper, messages) and `package-launcher.test.mjs`
(launcher install). Each installs the tarball for itself, on the slow system disk
of the Windows runners. Beside each other they took up to 53s there. Both print the time of
each phase to stderr as it ends, and npm prints its own, so a step that is cut off
still shows how far it got and what was slow. To install the 73 MB package npm
writes 365 MB to its cache and 183 MB to the installation (measured on Linux). In run 52452944100
an install took 5.5s on x64 and 7.9s on ARM64 (medians of 12), and 4.1s and 5.6s
with the cache on the work disk. The step itself needed 13s to 28s in 44 of 46 runs
on x64, 50s in one, and was cut off in run 52449604595 before npm had ended.

The Linux build stages the already-pinned npm 12.0.1 package after packing
vecnet. `npm-release` carries it as `npm-tool/npm.tgz` next to the exact
vecnet tarball and `SHA256SUMS`, not inside either published payload. The
nested archive avoids unpacking the npm tree on Linux and in acceptance.
Windows consumers extract it with native tar, validate its manifest, execute
its CLI to confirm the version, and set `npm_execpath` for the package test.
The real npm installation of the checked vecnet tarball and generated `.cmd`
shims are still tested. Linux package tests and OIDC publishing keep the
global pin. R13 measured a 28s global npm pin on each Windows package runner;
the replacement's net savings and any queue improvement need native evidence.

The three Linux-hosted test-bundle producers explicitly request
`CI_GO_COMPILE_JOBS=4`. One shared policy validates canonical integers1..6,
caps explicit requests by `os.availableParallelism()`, and applies the same
effective value to both Go `-p` and the producer Go subprocess `GOMAXPROCS`.
Unset requests preserve the existing two-job default and inherited environment.
All cold dependency build stages, six bundle compile groups and event-tool
finalization use this policy; malformed overrides fail before producer work.
Other target/assembly builds and discovery are unchanged. For native execution,
`GOMAXPROCS` stays `1` per Windows process and `2` per Linux process; wider
Release packet pools do not change the per-process setting.
Parent's actual ubuntu-24.04 capacity probe run44264657616, heada573c13b,
`capacity-probe/capacity.json` verified availableParallelism4, cpus4 and
16464306176 bytes totalMemory. This is allocation evidence, not speedup or memory
acceptance. The runtime cap also handles future lower-CPU allocations. BB checks
retain two jobs; full native time/memory and300s/60s acceptance remain parent-owned.

Discovery's real compiled helper prepares one reusable native test2json before
packet execution. Go1.27 can compile tool commands into GOCACHE on demand;
invoking `go tool test2json` after each packet changes HOME/XDG would rebuild the
tool repeatedly in private caches. Bundle consumers already use the hash-bound
native event tool; discovery now likewise avoids invoking the Go driver during
private packet execution, without changing assertions or root selection.

Cold dependency stages: module download, standard library, SQLite, remaining
large UI/schema/MCP dependencies. All compilation uses matching `-trimpath`
flags. The pinned official Go1.27.4 archive is checksum verified; download and
native-tar extraction are distinct bounded steps, avoiding ARM .NET ZIP
extraction. Reproduce cold state with private empty GOCACHE/GOMODCACHE, never
by deleting shared caches. Native cold/ARM timings still require actual CI.

The four target producers and three Linux-hosted test-bundle producers use
private `GOCACHE` and `GOMODCACHE` directories under `runner.temp/ci-go-cache`
(`build` and `modules`). Explicit `actions/cache/restore@v4` runs after pinned
Go extraction and before all four unchanged dependency stages. Keys separate
schema `go-compile-v1`, Linux host OS/architecture, exact Go 1.27.4, target
GOOS/GOARCH, target versus tests role, `go.mod`/`go.sum` hash and checked-out
Go source hash. The first fallback retains the full dependency prefix for
source edits; a second fallback drops only the dependency hash so updates reuse
standard-library and other unchanged build objects. Go checks actual changed
inputs, including embedded files, before it reuses a build object. It does not
check a restored module against `go.sum` again. The source hash is deliberately
coarse; it does not replace Go input validation. Neither fallback crosses
compiler, host, target or role boundaries.

Release producers only restore; their private caches remain writable for the
current job. A 315 MB save in the Release run once stalled past the 60s guard
after the required Windows ARM test bundle had uploaded, and blocked its
consumers. `.github/workflows/go-cache.yml` therefore saves the entries in a run
of its own, on each push to master that changes a file the key hashes or the
workflow itself, which holds the Go version in the key. It can also be started by
hand on master. A slow or failed save there cannot fail a Release run directly.
It shares the runners with the Release run for the same push and can delay it by
some seconds, so it runs one job at a time, the `tests` role first.

Each entry is built from an empty cache, so entries do not grow from one to the
next. If the exact key exists already, the job stops. A `tests` entry holds the
dependency stages and the six bundle compile groups. A `target` entry holds the
dependency stages only. A release build can therefore take three things from the
cache: the compiled standard library, compiled dependencies and dependency
source. It compiles every vecnet package itself.

Every pull request and every release build reads these entries, and nothing
checks them again, so the workflow must never check out, build or run anything
from a pull request. Only a push to master or a start by hand on master runs it,
and it checks out `github.sha`. GitHub lets those two events write the cache of
master and gives events that outsiders can cause, `workflow_run` among them, a
read-only token. Do not lift that with `cache-mode`: release builds read the result.
`audit.test.mjs` fails if one of these rules is dropped, if the workflow gets a
key that the test does not list, or if the cache keys, paths or checkout lists
differ from the restore steps in `release.yml`. Change both files together.

One set of seven entries takes about 1.6 GB (about 278 MB for each `tests` entry
and 195 MB for each `target` entry), and a master commit that changes Go source
adds a set. GitHub keeps 10 GB per repository, about six sets, and deletes the entries
that were used longest ago first; it also deletes any entry unused for 7 days.
Restores take the newest match, so the old sets go first. A miss still runs
every cold dependency and compilation stage. Reuse replaces no build, compile,
discovery or native execution command. Strict overall <300s and every-step <60s
acceptance, including restores, remains mandatory for warm and cold runs.

A restore that fails logs a warning and exits 0, also when it has unpacked only
part of the archive. The action names a matched key only after a complete restore,
so without one the next step removes the cache directory and the job compiles
everything. An entry that is damaged fails this way in every run until it is
deleted from the repository's caches.

By default the action waits 10 minutes for a stalled download, so the 60s step
guard would fail the run. `SEGMENT_DOWNLOAD_TIMEOUT_MINS` makes it give up after
15s for each 128 MiB part, also with a warning. That run is then slower than a
cold one by those seconds and must still meet both limits. The setting covers only
the download. If the cache service does not answer the key lookup or the size
request before it, the step still ends at its 60s limit and the run fails.

Artifact downloads stall now and then. `actions/download-artifact` is pinned to
v8.0.2 because of that: after 30s without a byte it waits 5s and downloads the
whole artifact again, which fits in the 60s step, and a wrong digest fails the
step. The v5 used before reported such a transfer as a success with part of the
files, and only warned about the digest. Two kinds of stall still end the step at
its 60s limit and fail the run: a transfer that slows to a trickle, because every
byte restarts the 30s, and a server that never answers the request. A limit for
each whole attempt is not possible here. Most downloads run in jobs without a
checkout, so none of our scripts is there yet, GitHub gives the artifact token to
actions but not to commands, and step limits are whole minutes.

`actions/checkout` stalls too: its `git fetch` hung until the 60s limit in runs
52436653129 (attempt 2) and 52438819322 (attempt 1). The action tries a failed fetch
again after 10 to 20s, but Git waits for a silent server for good. The checkout steps
of `release.yml` and `release-budget.yml` therefore set `GIT_HTTP_LOW_SPEED_LIMIT` and
`GIT_HTTP_LOW_SPEED_TIME`: below 1,000 bytes a second for 10s Git gives up, and one
retry fits in the step.

`budget.mjs 53000 command [args...]` owns the complete command, not one child
at a time. Linux uses a kernel child-subreaper: adopted descendants are killed
and reaped on early success/failure, deadline or cancellation. Windows creates
the leader suspended, assigns a kill-on-close JobObject, resumes it, terminates
and drains the Job on all exits. Parent control pipe closure cancels ownership;
no PID-ancestry sampling or host-wide process cleanup. argv is shell-free,
including existing npmInvocation resolution on Windows. Tests cover early
exit0/7 with detached grandchildren, inherited/ignored pipes, cancellation,
timeout, literal arguments, and actual discovered Go execution conservation.

Windows target artifacts and Go bundles also carry a CI-only native Go owner,
with separate source, SHA-256 and PE architecture checks. It is excluded from
the npm package. Consumers stage validated bytes into a fresh temp directory
and export `CI_WINDOWS_OWNER` before the first budgeted command. Go uses
`windows-owner.mjs use-go`; Node/E2E and Windows package tests use
`native.mjs --owner-only`. The same containment and drain contract applies.
Only an unset owner selects the PowerShell bootstrap; an invalid configured
owner fails. This removes repeated PowerShell and C# compilation from those
steps; exact native lifecycle and full-run timing still require validation.

`accept` selects verified cached native Node 24 after restoring its source. This
uses the same identity-checking selector as Windows consumers instead of
repeating package-manager discovery: the first merged-master run spent 11s
in setup-node, versus 1s in the preceding PR run. Source restoration uses the
hosted runner's existing Node for plain JavaScript, as on Windows. Tagged
publication still pins npm 12.0.1 explicitly. Native timing remains required.

A run must not queue behind another commit, because the audit counts that wait.
A new push to a pull request cancels the run it replaces, so the old commit ends
with a failed budget status. Pushes to `master` and tags get a concurrency group
per ref and commit and are never cancelled by a newer commit.

The audit includes setup/post/action and queue time, fails on any
missing/failed/incomplete evidence, reserves8s
after non-tag preflight (R5 audit4s/posts0s; verification unmeasured) or61s for tags
(40s npm +14s GitHub publication caps plus7s verification/cleanup), and exports an absolute overall deadline.
All remaining commands cap themselves to that deadline with cleanup reserve;
npm publication additionally has a40s cap and GitHub Release creation a14s cap.
The upload of the package to GitHub took 3 to 9 s for the releases until 0.3.1, whose own
run did not finish it in time. After 12 s, or 1.5 s before the run's own deadline ends
the step, `github-release.mjs` stops waiting for GitHub and leaves a draft.
The npm helper shares a38s internal deadline across lookup/upload/verification;
after one successful upload it polls only registry visibility for at most5s,
within that deadline. Publication is never retried. No retries mask failures.

After "Re-run failed jobs" GitHub takes some seconds to list the jobs carried
into the new attempt. The audit reads a list that is still short again, for at
most 10s, which counts against the run. It refuses a list that stays short.

## Extended checks

`.github/workflows/extended-checks.yml` runs what does not fit in the Release run.
**It is not part of `accept`, and the 300s audit does not cover it.** A green
Release run says nothing about it, so look at it before a merge like at every
other check.

The `scripts` job runs for every pull request and every push to master, on Linux:
the connector type check and every test file under `scripts/` that no other workflow
runs. `coverage.test.mjs` fails when a test file under `scripts/` is in no workflow.
Name a new file in a workflow, or add it to the exceptions in that test with a
reason. A file counts as run when any `run:` command names it, whatever the `if:`
of that step or job says. The other tests there keep the workflow read-only: no
secret, no cache, actions pinned to a commit.

A hosted runner has no `just`, `tmux` or `bubblewrap`, so the job installs them, and
the Playwright of `scripts/bb/playwright` with its headless Chromium. Its `build2`
only runs the command: the runner is the limit there. Ubuntu 24.04 lets no program
without root make a user namespace, and the sandbox tests skip themselves then, so
the job lifts that restriction on its runner and fails when `bwrap` still does not
work. The job holds one runner beside Release; in a simulation that made Release 0
to 4 s longer.

The `race` job runs the Go race detector once a day and when started by hand, never
for a pull request or a push, because it would hold runners that Release needs. A
scheduled run tests master, so a data race is found up to a day after its merge. To
check a branch first, start the workflow by hand on it, but not while a Release run
is going: its three runners made Release 24 to 31 s longer in a simulation. When the
job fails, look for `WARNING: DATA RACE` in the log. Without it, the likely cause is a
test that is too slow under the detector: run it again, and treat a second failure
as a bug. It covers `hub`, `cli`,
`store`, `oauth`, `httpapi`, `mcpserver`, `blob`, `localhub` and `localmcp` under
`internal/`: the packages with the most shared state, and those that serve requests.
Every other package is left out to save time, among them `tui`, `push`, `events`,
`opview` and `cmd/vecnet-hub`; run `go test -race` for those by hand after a change to
their concurrency. One hub test is skipped there as well,
`TestRetentionOneRowSliceIndependentOfPolicyHistory`: it starts no goroutine of its
own and took 14 of the hub's 25 minutes.

## npm publication recovery

Immediately after a successful upload, before any visibility request, the
Actions summary records a full `accepted` receipt binding source, version,
tarball and integrity. Verification failures append a failure indication while
retaining that receipt and failing the step, without pending/verified output.
Pre-upload lookup failures or failed uploads do not record acceptance.

A successful upload followed only by404 responses through that visibility
window now returns **pending**, rather than failing or claiming npm availability.
The publication step emits `state=pending` or `state=verified` for the GitHub
Release step and records a JSON receipt in its existing Actions summary. The
receipt binds the full source commit, package version, tested tarball filename,
and SHA-512 integrity. `verified` means registry metadata matches that integrity;
upload errors, lookup/transport errors and conflicting integrity still fail.
The summary is the receipt store; there is no new job or artifact transfer.

Pending publication creates a clearly described **draft** GitHub Release, with
the tested assets and no claim that npm is available. Existing drafts remain
drafts even on verified recovery: the controller must verify actual public
tarball bytes before finalizing them or installing. Pending state against an
existing public GitHub Release fails for controller review.

Every GitHub Release starts as a draft with `SHA256SUMS` and notes that begin with
"This draft is not finished". It gets its package, and only then other notes, and it
becomes public when npm is verified. If GitHub takes too long once the draft has these
notes, the step ends green with a warning: the draft stays as it is, and the Actions
summary names the commands that download the run's tested artifact and upload it. Run
them before the steps below. The step fails when GitHub refuses a request or takes too
long before that, when several releases have the tag, and when a public release lacks a
tested file. It does not change a release that is public when it begins. Leave the
release alone while the step runs: it does not notice a change in these seconds.

A green pending upload result does not change an earlier failed run or establish public npm
availability; the completed-run budget acceptance status remains required.

Do not rerun the publish command or a tagged workflow while that version is
pending: the summary receipt is evidence, not a cross-run upload lock. Keep the
same version and wait for registry visibility. Once metadata appears, the
existing exact-integrity recovery path skips uploading, but do not invoke it
while the version still returns404. There is no reason to reauthenticate merely
because an accepted version is processing.

Controller recovery uses the original source/run's tested `npm-release`
artifact, not a repacked archive. Confirm its version/source/integrity against
the Actions receipt and its `SHA256SUMS`. From the directory containing `dist`,
these bounded, read-only commands compare the public tarball with those bytes
(set `version` from the receipt;404 remains pending):

```bash
version=VERSION_FROM_RECEIPT
public_archive=$(mktemp)
(cd dist && sha256sum --check SHA256SUMS) &&
  curl --fail --silent --show-error --max-time 15 \
    "https://registry.npmjs.org/vecnet/-/vecnet-$version.tgz" --output "$public_archive" &&
  cmp "dist/vecnet-$version.tgz" "$public_archive"
```

Only after that comparison succeeds and the exact-source budget acceptance
passes may the controller finalize an existing draft. That evidence can come
from accepted source CI; recovery does not require a new successful tag run to
replace a failed upload attempt. Replace notes that call the draft pending or not
finished with verified release notes:
`gh release edit "v$version" --repo ultradyn/vecnet --draft=false --notes-file VERIFIED_RELEASE_NOTES.md`.
Remove the temporary public archive after inspection. None of these recovery
commands upload to npm, create a new version, or repair an earlier failed run.

The completed-run `Release budget acceptance` workflow checks the entire run
including acceptance/publication/post steps under the same strict <300s and
<60s policy. It publishes the explicit commit status **Release budget acceptance** on the
triggering tested SHA (not default-branch HEAD), pending then success/failure,
linked to exact source run/attempt; API/source/audit errors fail closed. Require
that exact status context for release/branch acceptance; an ordinary
Release green badge alone is insufficient. Its policy runs from the trusted
default branch, not arbitrary privileged PR checkout code; only statuses:write
is added for binding. Until this listener is on master, parent external audit
remains mandatory.

Five-minute job ceilings are cancellation guards, not a longer allowed overall
budget. Native evidence and final acceptance audit must be green before release
acceptance. Cold compilation, scheduling/queue limits and indivisible tests can
still make a candidate RED; never raise user limits or drop coverage.

R12 controlled comparison (run44268049956) replayed three previously failing
Windows groups against the same R11 test bundle. With four workers, GOMAXPROCS1
completed retention and OAuth groups below the existing deadline; GOMAXPROCS2
timed out retention on x64. Two workers/GOMAXPROCS1 passed all three groups,
but took longer. The four-worker runs exposed a separate fixture hardlink
race: synthetic CLI helpers linked the shared running test image while managed
repair correctly required a single-link image. Fixture helpers now copy their
Windows image; guards and every original repair assertion remain intact.
That comparison used one Go scheduler thread per packet and four independent
workers; the current hosted ordinary pool is documented above. Producer compilation, Node/E2E, Linux
and all time/coverage/source gates are unchanged. Full native acceptance is
required; these focused comparisons do not establish the overall300s budget.

Linux connector and E2E checkouts retain `connectors`, `docs/protocol`,
`internal/envelope`, `npm` and `scripts` plus root files. `test-node-linux`
checks out `.github/workflows`, `connectors`, `internal/testfixture`, `npm` and
`scripts` (running the pinned Go toolchain and `Test compiled Go execution
conservation`, moved out of `test-compile-linux` so Linux Go lanes start
earlier); `test-node-ui` retains `connectors`, `docs/protocol`, `internal` and
`scripts` because its contract tests read fixtures across `internal/`
subpackages. Windows `test-node` (`test-node-windows-x64` and
`test-node-windows-arm`), `test-node-windows-extra` and Windows `test-e2e` skip
`actions/checkout` (saving 8–10s on x64 and 14–18s on ARM64) and restore the
`node` scope (`.github/workflows`, `connectors`, `docs/protocol`,
`internal/envelope`, `npm` and `scripts`, plus root and ancestor files) from
`dist/node-source/<platform>` inside their matching `native-win32-*` artifact,
preserving `git config --global core.autocrlf false` and revision/SHA-256
verification. Discovery still sees all connector test files, backend fixtures,
embedded protocol schemas and cross-platform scripts; unrelated Go packages and
documentation screenshots are omitted from connector consumers. Target producers
retain `.github/workflows`, `cmd`, `internal`, `connectors`, `docs/protocol`,
`scripts` and `npm` (mirrored in `go-cache.yml`) so Windows `target` jobs stage
the `node` source archive beside `dist/targets` without remote fetches, while
`build` downloads `native-*` into `dist`, assembles only `dist/targets` and
never ships `dist/node-source`. Test producers retain `bench`, `cmd`, `internal`,
`connectors`, `docs/connectors`, `docs/protocol`, `scripts/ci` and `scripts/npm`. Every Go package
and embedded asset remains present, and the source archive still selects from
the complete committed Git tree. Root files and cone ancestors are retained.
At R26 these producer checkouts contain 20–27 MB of the 155 MB tree; full
checkout included 86 MB of documentation and 42 MB of scratch files. This
reduces transferred input, without establishing a native runtime guarantee.


R16 source staging replaces each native Go consumer checkout (and now Windows
Node/E2E checkouts) with a producer-created archive of the same sparse source
trees, ancestor files and root files. The archive uses the immutable source
revision and preserves Git blob bytes, including hidden root fixtures. The
same-run artifact carries a standalone Node bootstrap and a receipt binding the
archive's revision and SHA-256; restore rejects mismatches before native tar
extraction. Git remains installed for tests which create their own repositories
and worktrees. The source checkout's `.git` directory is not required by the
native Go or Windows Node/E2E tests.

Windows Go consumers use the runner's existing Node for this plain JavaScript
source restore, then `native-node.mjs` selects a cached canonical Node 24 and
verifies its actual version, native architecture and platform before publishing
PATH. `test-node-ui`, `test-node-linux-extra`, `test-node-windows-extra` and
`test-e2e` (like `accept` and Windows package tests) use the same selector,
while `test-node-linux`, `test-node-windows-x64` and `test-node-windows-arm`
keep `actions/setup-node` (before download and source restore on Windows) for
their npm guard tests. This avoids npm/yarn version discovery in jobs that only
require Node. A missing or mismatched cache fails explicitly. Earlier unloaded
measurements were 8–9s for selection versus 6–7s for setup-node; R23's critical
setup-node steps took 29s and 22s. The change targets that startup variance and
does not establish a median speedup or a successful overall budget.

On Linux, `test-node-linux` (helper guards, offline Codex busy tests and the
compiled Go execution conservation tests moved from `test-compile-linux`),
`test-node-ui` (web UI tests) and six `test-node-linux-extra` jobs
(groups 0 to 10) run with no upstream dependency, using runners that otherwise
sit idle beside `target` and `test-compile-*`. Only
`connectors/launcher/test/windows-platform.test.ts` invokes `vecnet` during
Linux connector unit tests; `node-schedule.mjs` pins it on Linux to the group
of `test-e2e (ubuntu-24.04)` (group 11), which still installs the fresh
`native-linux-x64` binary. On Windows x64, groups 0 and 1 run in
`test-node (windows-2025)` with the guards, groups 2 to 7 run in three
two-group `test-node-windows-extra` jobs, and groups 8 to 11 follow E2E. On
Windows ARM64, groups 0 to 3 run in `test-node (windows-11-arm)` with the
guards, groups 4 to 7 run in two two-group `test-node-windows-extra` jobs, and
groups 8 to 11 follow E2E. There were four groups until 2026-12-26, when a slow
Linux runner took 50 of the 53 seconds for one, five until 2026-12-27, when one
ran out of time (run 52041830589), and six until 2026-12-28, when a slow
Windows x64 runner cut off group 3 of 6 at 51.5s (run 52146757493) and a slow
Linux `test-e2e` job stretched run 52146024279 to 278s. Moving to twelve groups
left `test-e2e (windows-2025)`, `test-e2e (windows-11-arm)` and
`test-node (windows-11-arm)` long enough that preflight audit started at
250–252s (runs 52159579456 at 252s, 52160742165 at 251s and 52161336309 at
250s), past the 239s cutoff needed by the 61s tag publication reserve. Moving
non-binary Linux jobs to Wave 1 leaves only six `target`-dependent jobs beside
the Go wave (`build`, `test-e2e` on three runners, and the two Windows
`test-node` jobs) once the short Wave-1 Linux jobs drain (with brief overlap
when compiles finish early), allowing 14 of the 15 Go lanes to run concurrently
on 20 runners instead of 13. All groups, platforms, shards and assertions
remain admitted once, and `audit.mjs` enforces every required Node/E2E job name
and completed group step alongside the Go lanes.

Two hosted trials of the initial 45-job layout (`cf7b1ee6`) showed large
job-to-job variance (up to ~50% between runs): trial 1 (run 52167651883) began
its preflight audit at 215s, whereas trial 2 (run 52168421608) began at 234s
(with `test-go-windows-x64 (4)` running 156s against 71–101s on the other x64
lanes), which on a version tag would be refused after the 4–5s global npm pin.
The 46-job layout adds five targeted changes on top of that split: lane-first
Windows Go balancing with refreshed five-run hints; source archive restore in
Windows Node/E2E jobs; moving Go execution conservation out of
`test-compile-linux` into `test-node (ubuntu-24.04)`; deferring
`test-artifact-linux` until both `build` and `test-go-linux` complete so the
two 24s Linux package jobs do not claim runners ahead of long Windows jobs; and
replacing `test-node-windows-x64` as the post-Go gate with a lightweight Ubuntu
gate job `test-go-queued` (`name: go-queued`, avoiding `audit.mjs`'s
`test-go-*` lane prefix, needs all three `test-compile-*` jobs, no checkout).
Both `test-artifact-windows` (`needs: [build, test-go-queued]`) and
`test-node-windows-extra` (`needs: [build, test-go-queued]`) wait for
that gate so all Go lanes enter GitHub's queue before the seven post-Go
Windows jobs even on cold-compile runs (eliminating the cold-compile tie where
a fast `test-node (windows-2025)` finished before a 105s compile).

Two hosted trials of the 46-job layout (`1022ace8`) began their preflight audit
at 194s (run 52176812217) and 217s (run 52177382943).

The four `target-*` jobs were one matrix until 2026-12-29, and a job that needs a
matrix waits for all of it. In run 52303713134 the compile jobs were done first, so
the 15 Go lanes entered the queue before the long Windows jobs did, and
`test-e2e (windows-11-arm)`, 155s long, got its runner only at 101s and ended last.
Now each connector and e2e job needs only the target of its own platform, and the Go
lanes of a platform need that target too. They do not use it: this only puts them
behind the long jobs in the queue. Only `build` needs all four targets. Connector
group 10 moved from `test-e2e (ubuntu-24.04)` to a sixth `test-node-linux-extra` job,
which runs while runners are still free.

With the shorter Go tests each Windows platform has four lanes in place of five (45
jobs). A lane takes some 25s to set up, and in the queue model the runners that two
lanes held go to the last wave: with 19 runners and a full Go cache a tag run is
refused in 7% of the cases with four lanes and in 19% with five. With three lanes it
is 11%, and the Go jobs end last. The model has the job times of seven runs, two of
them with four lanes.

In random-speed queue simulations calibrated to the first two trials (4,000
runs), tag runs refused at 20 runners / 19 runners / 20 runners with a cold Go
cache / normal runs over 300s with a cold Go cache fall from 48% / 66% / 97% /
11.5% on the 45-job layout to 11% / 27% / 79% / 1.2% with all five changes.
With a cold Go cache most tag runs are still refused (nothing is published then
and the run can be repeated); push a version tag only after the `go-cache.yml`
run for its commit has finished. Actual GitHub allocation, full native
correctness, and overall <300s / per-step <60s acceptance remain required; the
dependency graph does not guarantee a queue order.
