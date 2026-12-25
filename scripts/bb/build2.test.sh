#!/usr/bin/env bash
# Synthetic regression for bin/build2's scope launch: PATH-shadowed systemd
# fakes stand in for the user manager, so no real scopes are created and hosts
# without user systemd (or with a pre-254 systemd-run) are simulated exactly.
set -euo pipefail

# Not under /tmp: the TMPDIR cases below mount an empty one over it, which would
# hide the fakes.
bb_build2_test_root=$(mktemp -d /var/tmp/vecnet-bb-build2.XXXXXX)
trap 'rm -rf -- "$bb_build2_test_root"' EXIT
bb_build2_test_root=$(cd "$bb_build2_test_root" && pwd -P)
bb_build2_test_bin="$bb_build2_test_root/bin"
mkdir -p "$bb_build2_test_bin"
bb_build2_test_self=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)/bin/build2

bb_build2_test_checks=0
bb_build2_test_fail() {
  printf "FAIL: %s\n" "$1" >&2
  exit 1
}
bb_build2_test_equal() {
  [[ $2 == "$3" ]] || bb_build2_test_fail "$1: expected <$3>, got <$2>"
  bb_build2_test_checks=$((bb_build2_test_checks + 1))
}
bb_build2_test_member() {
  grep -qF -- "$3" "$2" || bb_build2_test_fail "$1: <$3> missing from $2"
  bb_build2_test_checks=$((bb_build2_test_checks + 1))
}
bb_build2_test_absent() {
  ! grep -qF -- "$3" "$2" || bb_build2_test_fail "$1: <$3> unexpectedly in $2"
  bb_build2_test_checks=$((bb_build2_test_checks + 1))
}

# fake systemctl: answers only the agent-build.slice probe build2 makes.
cat >"$bb_build2_test_bin/systemctl" <<'EOF'
#!/usr/bin/env bash
[[ -n ${FAKE_NO_USER_SYSTEMD:-} ]] && exit 1
[[ ${1:-} == --user && ${2:-} == show && ${*: -1} == agent-build.slice ]] || exit 1
if [[ -n ${FAKE_SLICE_LIMITS:-} ]]; then
  printf 'FragmentPath=/home/u/.config/systemd/user/agent-build.slice\nMemoryMax=12884901888\nCPUQuotaPerSecUSec=2000000\n'
else
  printf 'FragmentPath=\nMemoryMax=infinity\nCPUQuotaPerSecUSec=infinity\n'
fi
EOF
# fake systemd-run: FAKE_EXPAND=out advertises --expand-environment in --help
# (systemd 254+); anything else simulates older systemd-run, which rejects the
# flag outright. Every other invocation is logged, then the command after --
# runs.
cat >"$bb_build2_test_bin/systemd-run" <<'EOF'
#!/usr/bin/env bash
if [[ ${1:-} == --help ]]; then
  echo "systemd-run [OPTIONS...] COMMAND [ARGS...]"
  [[ ${FAKE_EXPAND:-} == out ]] && echo "     --expand-environment[=BOOL]"
  exit 0
fi
if [[ ${FAKE_EXPAND:-} != out ]]; then
  for a in "$@"; do
    [[ $a == --expand-environment=* ]] && { echo "systemd-run: unrecognized option '$a'" >&2; exit 1; }
  done
fi
printf '%s ' "$@" >"$FAKE_LOG"
args=("$@")
for ((i = 0; i < ${#args[@]}; i++)); do
  [[ ${args[i]} == -- ]] && exec "${args[@]:i+1}"
done
echo "systemd-run (fake): no -- separator" >&2
exit 1
EOF
# fake go: logs its argv on one line so the -p rewrite is observable.
cat >"$bb_build2_test_bin/go" <<'EOF'
#!/usr/bin/env bash
printf '%s ' "$@" >"$FAKE_GO_LOG"
EOF
chmod +x "$bb_build2_test_bin/systemctl" "$bb_build2_test_bin/systemd-run" "$bb_build2_test_bin/go"

bb_build2_test_run() {
  PATH="$bb_build2_test_bin:$PATH" "$bb_build2_test_self" "$@"
}

# 1. Modern systemd-run (advertises --expand-environment): the flag is passed
#    so $VAR arguments stay literal, next to the full cap set.
bb_build2_test_out=$(FAKE_EXPAND=out FAKE_LOG="$bb_build2_test_root/new.log" \
  bb_build2_test_run bash -c 'printf "got:%s" "$1"' probe '$HOME ${x##*/}' \
  2>"$bb_build2_test_root/new.err") \
  || bb_build2_test_fail "new-systemd: build2 failed: $(cat "$bb_build2_test_root/new.err")"
bb_build2_test_equal "new-systemd command output" "$bb_build2_test_out" 'got:$HOME ${x##*/}'
bb_build2_test_member "new-systemd flag" "$bb_build2_test_root/new.log" "--expand-environment=no"
bb_build2_test_member "new-systemd memory cap" "$bb_build2_test_root/new.log" "-p MemoryMax=8G"
bb_build2_test_member "new-systemd swap cap" "$bb_build2_test_root/new.log" "-p MemorySwapMax=0"
bb_build2_test_member "new-systemd cpu cap" "$bb_build2_test_root/new.log" "-p CPUQuota=400%"
bb_build2_test_member "new-systemd oom policy" "$bb_build2_test_root/new.log" "-p OOMPolicy=continue"
bb_build2_test_member "new-systemd user scope" "$bb_build2_test_root/new.log" "--user"
bb_build2_test_member "new-systemd unit" "$bb_build2_test_root/new.log" "--unit=build2-"
bb_build2_test_absent "new-systemd slice" "$bb_build2_test_root/new.log" "--slice="

# 2. Old systemd-run (pre-254: no --expand-environment, and it would reject
#    the flag): build2 must omit the flag and the command must still run.
bb_build2_test_out=$(FAKE_EXPAND=missing FAKE_LOG="$bb_build2_test_root/old.log" \
  bb_build2_test_run bash -c 'printf "got:%s" "$1"' probe 'literal $VAR' \
  2>"$bb_build2_test_root/old.err") \
  || bb_build2_test_fail "old-systemd: build2 failed: $(cat "$bb_build2_test_root/old.err")"
bb_build2_test_equal "old-systemd command output" "$bb_build2_test_out" 'got:literal $VAR'
bb_build2_test_absent "old-systemd flag" "$bb_build2_test_root/old.log" "--expand-environment=no"
bb_build2_test_member "old-systemd memory cap" "$bb_build2_test_root/old.log" "-p MemoryMax=8G"
bb_build2_test_member "old-systemd cpu cap" "$bb_build2_test_root/old.log" "-p CPUQuota=400%"

# 3. Host slice with real limits: the scope is nested inside it.
FAKE_EXPAND=out FAKE_SLICE_LIMITS=1 FAKE_LOG="$bb_build2_test_root/slice.log" \
  bb_build2_test_run true 2>"$bb_build2_test_root/slice.err" \
  || bb_build2_test_fail "slice: build2 failed: $(cat "$bb_build2_test_root/slice.err")"
bb_build2_test_member "slice nesting" "$bb_build2_test_root/slice.log" "--slice=agent-build.slice"

# 4. No reachable user manager: build2 refuses (exit 69) instead of running.
bb_build2_test_rc=0
FAKE_NO_USER_SYSTEMD=1 FAKE_LOG="$bb_build2_test_root/none.log" \
  bb_build2_test_run bash -c 'echo should-not-run' >"$bb_build2_test_root/none.out" 2>"$bb_build2_test_root/none.err" \
  || bb_build2_test_rc=$?
bb_build2_test_equal "no-user-systemd exit" "$bb_build2_test_rc" 69
grep -q "no user systemd" "$bb_build2_test_root/none.err" || bb_build2_test_fail "no-user-systemd: diagnostic missing"
[[ ! -s $bb_build2_test_root/none.out ]] || bb_build2_test_fail "no-user-systemd: command output leaked"
[[ ! -e $bb_build2_test_root/none.log ]] || bb_build2_test_fail "no-user-systemd: command ran anyway"
bb_build2_test_checks=$((bb_build2_test_checks + 3))

# 5. The command's exit status reaches the caller through the exec chain.
bb_build2_test_rc=0
FAKE_EXPAND=out FAKE_LOG="$bb_build2_test_root/status.log" \
  bb_build2_test_run bash -c 'exit 42' 2>"$bb_build2_test_root/status.err" \
  || bb_build2_test_rc=$?
bb_build2_test_equal "status propagation" "$bb_build2_test_rc" 42

# 6. go … -p N is rewritten to -p $BB_JOBS inside the launch.
FAKE_EXPAND=out FAKE_LOG="$bb_build2_test_root/p.log" FAKE_GO_LOG="$bb_build2_test_root/p-go.log" \
  BB_JOBS=3 bb_build2_test_run go test -p 9 ./internal/hub/ 2>"$bb_build2_test_root/p.err" \
  || bb_build2_test_fail "p-rewrite: build2 failed: $(cat "$bb_build2_test_root/p.err")"
bb_build2_test_member "p rewrite jobs" "$bb_build2_test_root/p-go.log" "test -p 3 ./internal/hub/"
bb_build2_test_absent "p rewrite old value" "$bb_build2_test_root/p-go.log" "-p 9"

# 7. TMPDIR handling. An unset or /dev/shm TMPDIR moves to the per-user
#    /tmp/build2-<user>, which must be a real directory owned by the user with
#    mode 700: a regular file, a symlink (even to a usable directory), or a
#    foreign-owned entry at that path must be refused, not silently used or
#    allowed to brick every later invocation. Each case runs in a private
#    user+mount namespace with a fresh tmpfs on /tmp, so the obstruction cases
#    cannot disturb the host's real /tmp/build2-$USER or concurrent builds.
if unshare -rm true >/dev/null 2>&1; then
  # Runs its argument inside the namespace: fresh tmpfs /tmp, fake systemd on
  # PATH, build2 and the fakes addressed by absolute path.
  bb_build2_test_ns() {
    BB2_NS_BODY=$1 BUILD2=$bb_build2_test_self \
      FAKE_LOG=/dev/null FAKE_EXPAND=out PATH="$bb_build2_test_bin:$PATH" \
      unshare -rm bash -c 'set -euo pipefail; mount -t tmpfs tmpfs /tmp; eval "$BB2_NS_BODY"'
  }
  bb_build2_test_ns_case() {
    if bb_build2_test_ns "$2"; then
      bb_build2_test_checks=$((bb_build2_test_checks + 1))
    else
      bb_build2_test_fail "tmpdir/$1: see the diagnostics above"
    fi
  }

  # 7a. Unset TMPDIR: the per-user directory is created, exported to the
  #     command, a plain directory, and mode 700.
  bb_build2_test_ns_case unset-created '
    want="/tmp/build2-$(id -un)"
    out=$(env -u TMPDIR "$BUILD2" printenv TMPDIR)
    [[ $out == "$want" ]] || { echo "unset: command saw TMPDIR=<$out>, want <$want>" >&2; exit 1; }
    [[ -d $want && ! -L $want ]] || { echo "unset: $want is not a plain directory" >&2; exit 1; }
    [[ $(stat -c %a "$want") == 700 ]] || { echo "unset: mode is $(stat -c %a "$want"), want 700" >&2; exit 1; }
  '
  # 7b. A regular file already sits at the path: refuse (exit 73) without
  #     running the command.
  bb_build2_test_ns_case file-refused '
    want="/tmp/build2-$(id -un)"
    : >"$want"
    rc=0
    env -u TMPDIR "$BUILD2" touch /tmp/should-not-run 2>/tmp/refused.err || rc=$?
    [[ $rc -eq 73 ]] || { echo "file: exit $rc, want 73 ($(cat /tmp/refused.err))" >&2; exit 1; }
    [[ ! -e /tmp/should-not-run ]] || { echo "file: command ran anyway" >&2; exit 1; }
    grep -q "refus" /tmp/refused.err || { echo "file: diagnostic missing: $(cat /tmp/refused.err)" >&2; exit 1; }
  '
  # 7c. A symlink to a mode-0777 usable directory sits at the path: refused
  #     rather than accepted (mkdir -p alone accepts it).
  bb_build2_test_ns_case symlink-refused '
    want="/tmp/build2-$(id -un)"
    mkdir -m 777 /tmp/elsewhere
    ln -s /tmp/elsewhere "$want"
    rc=0
    env -u TMPDIR "$BUILD2" touch /tmp/should-not-run 2>/tmp/refused.err || rc=$?
    [[ $rc -eq 73 ]] || { echo "symlink: exit $rc, want 73 ($(cat /tmp/refused.err))" >&2; exit 1; }
    [[ ! -e /tmp/should-not-run ]] || { echo "symlink: command ran anyway" >&2; exit 1; }
    [[ -L $want ]] || { echo "symlink: obstruction was altered" >&2; exit 1; }
  '
  # 7d. A pre-existing own directory with a loose mode is used and tightened
  #     to 700.
  bb_build2_test_ns_case mode-tightened '
    want="/tmp/build2-$(id -un)"
    mkdir -m 777 "$want"
    env -u TMPDIR "$BUILD2" stat -c %a "$want" >/tmp/mode.out 2>/dev/null
    [[ $(cat /tmp/mode.out) == 700 ]] || { echo "mode: $(cat /tmp/mode.out), want 700" >&2; exit 1; }
  '
  # 7e. TMPDIR pointing at /dev/shm (RAM-backed) is moved to the per-user dir.
  bb_build2_test_ns_case shm-moved '
    want="/tmp/build2-$(id -un)"
    out=$(TMPDIR=/dev/shm "$BUILD2" printenv TMPDIR)
    [[ $out == "$want" ]] || { echo "shm: command saw TMPDIR=<$out>, want <$want>" >&2; exit 1; }
  '
  # 7f. An explicit TMPDIR elsewhere is kept untouched, and no per-user
  #     directory is created.
  bb_build2_test_ns_case explicit-kept '
    out=$(TMPDIR=/var/tmp "$BUILD2" printenv TMPDIR)
    [[ $out == /var/tmp ]] || { echo "explicit: command saw TMPDIR=<$out>, want </var/tmp>" >&2; exit 1; }
    [[ ! -e /tmp/build2-$(id -un) ]] || { echo "explicit: per-user dir created anyway" >&2; exit 1; }
  '
else
  echo "skip: unprivileged user namespaces unavailable; TMPDIR validation cases not run" >&2
fi

printf "PASS: build2 scope launch (%s assertions)\n" "$bb_build2_test_checks"
