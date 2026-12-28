#!/usr/bin/env bash
# Two sessions of one machine message each other through a real local hub.
#
# The sessions are copies of bash named claude and agy: the hub knows a client by
# the name of its process. Each registers as a client's hook would, and then uses
# only `vecnet local`. The hub is killed once in between. A third shell, below no
# client, is a plain terminal.
#
# Everything runs in a temporary home. No tmux and no real client is needed.
# Usage: scripts/bb/bin/build2 bash scripts/e2e/local_shells.sh
set -euo pipefail

for tool in go curl flock setsid; do
  command -v "$tool" >/dev/null || { echo "local_shells.sh needs $tool" >&2; exit 1; }
done
cd "$(dirname "${BASH_SOURCE[0]}")/../.."

# Directly under /tmp: $TMPDIR can be too long for the path of a socket.
dir=$(mktemp -d /tmp/vecnet-shells.XXXXXXXX)
hub=
cleanup() {
  trap - EXIT
  [[ -z $hub ]] || kill -9 "$hub" 2>/dev/null || true
  for pid in "$dir"/*.pid; do
    [[ ! -e $pid ]] || kill -9 "$(<"$pid")" 2>/dev/null || true
  done
  wait 2>/dev/null || true
  rm -rf "$dir"
}
trap cleanup EXIT
trap 'exit 1' INT TERM

fail() {
  echo "failed: $1" >&2
  [[ ! -s $dir/hub.log ]] || { echo "--- the hub's log ends with:" >&2; tail -n 20 "$dir/hub.log" >&2; }
  exit 1
}

mkdir -p "$dir"/{bin,home,work}
go build -p 2 -o "$dir/bin/" ./cmd/vecnet ./cmd/vecnet-hub
cp "$(command -v bash)" "$dir/bin/claude"
cp "$(command -v bash)" "$dir/bin/agy"

# What stands before a program so that it sees nothing of the caller's home,
# profiles or session. It is no function: $! would then be a shell around the hub,
# and killing that one leaves the hub alive.
clean=(env -i HOME="$dir/home" PATH="$dir/bin:/usr/bin:/bin" LANG=C.UTF-8
  DBUS_SESSION_BUS_ADDRESS=unix:path=/nonexistent VECNET_LOCAL_MAINTENANCE=0)

start_hub() {
  "${clean[@]}" vecnet-hub --local >>"$dir/hub.log" 2>&1 &
  hub=$!
  for ((i = 0; i < 300; i++)); do
    if "${clean[@]}" vecnet local status >/dev/null 2>&1; then return; fi
    kill -0 "$hub" 2>/dev/null || fail "the hub ended"
    sleep 0.1
  done
  fail "the hub does not answer"
}

# A session runs one command for each line it gets. It ends when this script does.
cat >"$dir/session.sh" <<'EOF'
name=$1 dir=$2
echo $$ >"$dir/$name.pid"
cd "$dir/work"
while IFS= read -r line; do
  eval "$line" >"$dir/$name.out" 2>&1 </dev/null
  echo $? >"$dir/$name.code"
done <"$dir/$name.in"
EOF

# start <name> <shell>: setsid -f returns when the shell has lost its parent, so
# nothing above this script can be taken for its client.
declare -A to from
start() {
  mkfifo "$dir/$1.in" "$dir/$1.code"
  "${clean[@]}" setsid -f "$2" "$dir/session.sh" "$1" "$dir" >/dev/null 2>&1 </dev/null
  # Both for reading and writing: opening one end of a pipe waits for the other.
  exec {fd}<>"$dir/$1.in"
  to[$1]=$fd
  exec {fd}<>"$dir/$1.code"
  from[$1]=$fd
}

# run <name> <command...>: runs it in that shell and puts its output in $out.
run() {
  local name=$1 code
  shift
  printf '%q ' "$@" >&"${to[$name]}"
  echo >&"${to[$name]}"
  read -r -t 60 code <&"${from[$name]}" || fail "$name does not answer: $*"
  out=$(<"$dir/$name.out")
  [[ $code == 0 ]] || fail "$name: $* gave exit code $code: $out"
}

has() { [[ $out == *"$1"* ]] || fail "no \"$1\" in: $out"; }

# register <name> <event> <session id>
register() {
  run "$1" curl --silent --show-error --fail-with-body --max-time 20 \
    --unix-socket "$dir/home/.local/share/vecnet/local/hub.sock" --header "@$dir/headers" \
    --data "{\"client\":\"$1\",\"event\":\"$2\",\"source\":\"startup\",\"session_id\":\"$3\",\"client_dir\":\"$dir/home/.claude\",\"cwd\":\"$dir/work\"}" \
    http://vecnet-local/v1/local/hook
  has '"registered":true'
}

# message <from> <to> <address> <text> [message id]: sends the text, or answers a
# message with it, and lets the other side read it once. The new id is in $id.
message() {
  local sender=$1 reader=$2 address=$3 text=$4
  if [[ $# -gt 4 ]]; then
    run "$sender" vecnet local reply "$5" "$text"
  else
    run "$sender" vecnet local send "$address" "$text"
  fi
  has " for $address ("
  id=$(awk '{print $2}' <<<"$out")
  [[ -z ${after_send:-} ]] || "$after_send"
  run "$reader" vecnet local inbox
  has "msg=$id "
  has "  $text"
  run "$reader" vecnet local inbox
  [[ $out == "no waiting messages" ]] || fail "$reader got a message twice: $out"
}

# stored <count>: that many messages are in the log, all of them shown.
stored() {
  run terminal vecnet local log
  [[ $(grep -c '^msg=.* status=shown$' <<<"$out") == "$1" && $(grep -c '^msg=' <<<"$out") == "$1" ]] ||
    fail "the log should have $1 messages, all shown: $out"
}

restart_hub() {
  kill -9 "$hub"
  wait "$hub" 2>/dev/null || true
  if "${clean[@]}" vecnet local status >/dev/null 2>&1; then fail "the hub survived SIGKILL"; fi
  start_hub
}

start_hub
printf 'Authorization: Bearer %s\nVecnet-Local-API: 1\nContent-Type: application/json\n' \
  "$(<"$dir/home/.local/share/vecnet/local/credential")" >"$dir/headers"

a=aaaaaaaa-0000-4000-8000-000000000001
b=bbbbbbbb-0000-4000-8000-000000000002
start claude claude
start agy agy
start terminal bash
register claude session-start "$a"
# agy holds a lock on the conversation that is on its screen.
presence=$dir/home/.gemini/antigravity-cli/presence
mkdir -p "$presence"
run agy eval "exec 9>'$presence/$b.lock' && flock --nonblock 9"
register agy prompt "$b"
for who in "claude claude:$a" "agy agy:$b" "terminal terminal"; do
  run "${who%% *}" vecnet local whoami
  has "${who#* }"
done

after_send=restart_hub message claude agy "agy:$b" "Can you check the migration?"
message agy claude "claude:$a" "It is fine." "$id"
message agy claude "claude:$a" "Which branch is it on?"
message claude agy "agy:$b" "On main." "$id"
stored 4

message terminal claude "claude:$a" "Please stop."
message claude terminal terminal "Stopped." "$id"
stored 6
echo "ok: a terminal, 2 messages"
echo "ok: 2 sessions, 4 messages"
