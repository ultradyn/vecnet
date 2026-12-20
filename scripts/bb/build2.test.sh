#!/usr/bin/env bash
# Synthetic regression for bin/build2's scope launch: PATH-shadowed systemd
# fakes stand in for the user manager, so no real scopes are created and hosts
# without user systemd (or with a pre-254 systemd-run) are simulated exactly.
set -euo pipefail

bb_build2_test_root=$(mktemp -d "${TMPDIR:-/tmp}/vecnet-bb-build2.XXXXXX")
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

printf "PASS: build2 scope launch (%s assertions)\n" "$bb_build2_test_checks"
