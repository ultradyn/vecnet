#!/usr/bin/env python3
"""What local messaging costs a machine: the time of a hook, and an idle hub with its waiters.

It runs in the lab of local_lab.py, with the hooks and the MCP server that `vecnet local enable`
installs. No AI client is needed: a session is a copy of bash named claude, which starts what Claude
Code starts. The checks are

- the median of 200 `vecnet local hook` runs that have nothing to show is under 50 ms;
- a hub with 40 idle sessions, each with a parked waiter, uses under 1% of one core over 600 s.

Each number comes with the load of the machine. A busy machine makes the hook slower: compare it with
`vecnet --version`, which is measured in turns with it and is the least that any vecnet command takes.

Usage: python3 scripts/e2e/local_cost.py [--bin-dir DIR] [--seconds N]
"""

import argparse
import json
import os
import pty
import shlex
import shutil
import statistics
import subprocess
import sys
import tempfile
import time
import uuid
from pathlib import Path

from local_lab import STOP_SECONDS, Fail, Lab, isolate, isolated, processes, wait_until

SESSIONS = 40
RUNS = 200
HOOK_MS = 50
IDLE_SECONDS = 600
CORE_PERCENT = 1

# The claude that enable asks. Its version is new enough for a waiter.
CLAUDE = r'''
import json, sys
from pathlib import Path
if sys.argv[1:] == ["--version"]:
    print("999.0.0 (Claude Code)")
elif sys.argv[1:3] == ["mcp", "add"]:
    at = sys.argv.index("--")
    server = {"type": "stdio", "command": sys.argv[at + 1], "args": sys.argv[at + 2:]}
    Path.home().joinpath(".claude.json").write_text(json.dumps({"mcpServers": {sys.argv[at - 1]: server}}))
else:
    sys.exit(f"the lab's claude does not know {sys.argv[1:]}")
'''

# What a session runs: the lines that it gets, until its stdin is closed.
SESSION = 'while IFS= read -r line; do eval "$line"; done\n'

# Times the hook and the least that a vecnet command takes, in turns, so that both meet the same load.
TIME = r'''
hook=$1 floor=$2 payload=$3 said=$4
for ((i = 0; i < RUNS; i++)); do
  a=$EPOCHREALTIME
  /bin/sh -c "$hook" <"$payload" >>"$said"
  b=$EPOCHREALTIME
  /bin/sh -c "$floor" <"$payload" >/dev/null
  c=$EPOCHREALTIME
  echo $((${b/./} - ${a/./})) $((${c/./} - ${b/./}))
done
'''

ASKED = [  # what Claude Code sends to an MCP server at its start
    {"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": {
        "protocolVersion": "2025-06-18", "capabilities": {}, "clientInfo": {"name": "lab", "version": "1"}}},
    {"jsonrpc": "2.0", "method": "notifications/initialized"},
    {"jsonrpc": "2.0", "id": 2, "method": "tools/list"},
]


def load() -> str:
    return f"load {os.getloadavg()[0]:.1f} on {os.cpu_count()} CPUs"


def stat(pid) -> list:
    """The fields of a process's stat file from the third, the state, on."""
    return Path(f"/proc/{pid}/stat").read_text().rpartition(")")[2].split()


class Session:
    """A stand-in for an idle Claude Code in a terminal."""

    def __init__(self, lab, program):
        self.lab, self.id = lab, str(uuid.uuid4())
        self.dir = lab.root / self.id
        self.dir.mkdir()
        self.terminal, stdout = pty.openpty()  # Claude waits for a waiter at its end without one, so then there is none
        self.process = subprocess.Popen([program, lab.root / "session.sh"], env=lab.env(), cwd=lab.work, text=True,
                                        stdin=subprocess.PIPE, stdout=stdout, stderr=stdout)
        os.close(stdout)
        rows = lab.home / ".claude/sessions"
        rows.mkdir(mode=0o700, exist_ok=True)
        (rows / f"{self.process.pid}.json").write_text(json.dumps({
            "sessionId": self.id, "procStart": stat(self.process.pid)[19], "cwd": str(lab.work), "status": "idle"}))

    def payload(self, event, **more) -> Path:
        path = self.dir / event
        path.write_text(json.dumps({"session_id": self.id, "cwd": str(self.lab.work), "hook_event_name": event, **more}))
        return path

    def run(self, line) -> None:
        self.process.stdin.write(line + "\n")
        self.process.stdin.flush()

    def output(self, command, payload, seconds=60) -> str:
        """What a command prints that the session runs as a hook."""
        out, done = self.dir / "out", self.dir / "done"
        self.run(f"{command} <{shlex.quote(str(payload))} >{shlex.quote(str(out))}; echo $? >{shlex.quote(str(done))}")
        code = wait_until(lambda: done.exists() and done.read_text().strip(), "a command in a session", seconds, 0.05)
        done.unlink()
        if code != "0":
            raise Fail(f"exit code {code} in a session from {command}")
        return out.read_text()

    def wait(self, waiter) -> None:
        """Starts the waiter as Claude Code does."""
        self.run(f"/bin/sh -c {shlex.quote(waiter)} <{shlex.quote(str(self.payload('SessionStart', source='startup')))} &")

    def serve(self, server) -> None:
        """Starts the MCP server and asks it for its tools. Only once the waiter is parked: a `>` of the shell moves
        its own output away from the terminal for a moment, and a waiter that sees that ends."""
        self.run(f"coproc MCP {{ exec {server}; }}")
        for message in ASKED:
            self.run(f"printf '%s\\n' {shlex.quote(json.dumps(message))} >&\"${{MCP[1]}}\"")
        answers = shlex.quote(str(self.dir / "answers"))
        self.run(f'for n in 1 2; do IFS= read -r answer <&"${{MCP[0]}}"; printf \'%s\\n\' "$answer"; done >{answers}')

    def served(self) -> bool:
        path = self.dir / "answers"
        return path.exists() and "vecnet_send" in path.read_text()

    def end(self) -> None:
        """Its waiter and its MCP server have to end by themselves then; the lab looks for what is left."""
        self.process.stdin.close()
        self.process.wait(STOP_SECONDS)
        os.close(self.terminal)


def installed(lab) -> tuple:
    """The commands that enable has written for Claude Code: the tool hook, the waiter and the MCP server."""
    lab.vecnet("local", "enable", "--write")
    hooks = json.loads((lab.home / ".claude/settings.json").read_text())["hooks"]

    def command(event, name):
        found = [h["command"] for group in hooks[event] for h in group["hooks"] if f" local {name} " in h["command"]]
        if len(found) != 1:
            raise Fail(f"enable wrote {len(found)} commands with `local {name}` for {event}, want 1")
        return found[0]
    server = json.loads((lab.home / ".claude.json").read_text())["mcpServers"]["vecnet-local"]
    return command("PostToolUse", "hook"), command("SessionStart", "waiter"), shlex.join([server["command"], *server["args"]])


def listed(lab) -> dict:
    """The hub's sessions that are idle and have a parked waiter, by id."""
    found = json.loads(lab.vecnet("local", "sessions", "--json"))["sessions"]
    return {s["id"]: s for s in found if s["state"] == "idle" and s["wake"]}


def all_parked(lab, sessions) -> bool:
    return set(listed(lab)) == {s.id for s in sessions}


def running(command, count) -> list:
    """The processes with this in their command line, shells included."""
    found = []
    for pid in processes():
        try:
            if command in Path(f"/proc/{pid}/cmdline").read_bytes().replace(b"\0", b" ").decode(errors="replace"):
                found.append(pid)
        except (FileNotFoundError, ProcessLookupError):
            pass
    if len(found) != count:
        raise Fail(f"{len(found)} processes run `{command.strip()}`, want {count}")
    return found


def private_mib(pids) -> float:
    """Memory that would be free without these processes."""
    kib = 0
    for pid in pids:
        for line in Path(f"/proc/{pid}/smaps_rollup").read_text().splitlines():
            if line.startswith(("Private_Clean:", "Private_Dirty:")):
                kib += int(line.split()[1])
    return kib / 1024


def time_hook(lab, session, hook) -> bool:
    """Whether the hook is fast enough. A hook says nothing about what goes wrong, so this checks that it works."""
    payload = session.payload("PostToolUse", tool_name="Bash", tool_input={"command": "true"}, tool_response={"stdout": ""})
    lab.vecnet("local", "send", f"claude:{session.id}", "IS_SHOWN", "--hold")
    if "IS_SHOWN" not in session.output(f"/bin/sh -c {shlex.quote(hook)}", payload):
        raise Fail("the hook does not show a message")
    script, said = lab.root / "time.sh", session.dir / "said"
    script.write_text(TIME.replace("RUNS", str(RUNS)))
    before, active = load(), listed(lab)[session.id]["last_active_at"]
    # In the session's own shell: another one would make each start slower.
    line = shlex.join(["source", str(script), hook, shlex.join([str(lab.bin / "vecnet"), "--version"]), str(payload), str(said)])
    rows = [row.split() for row in session.output(line, "/dev/null", 600).splitlines()]
    after = load()
    if len(rows) != RUNS or said.read_text():
        raise Fail(f"{len(rows)} runs, want {RUNS} that print nothing; they printed {said.read_text()[:200]!r}")
    if listed(lab)[session.id]["last_active_at"] <= active:
        raise Fail("the hub has not heard of the runs")
    hooks, floors = ([int(us) / 1000 for us in column] for column in zip(*rows))
    median = statistics.median(hooks)
    ok = median < HOOK_MS
    print(f"{'ok' if ok else 'missed'}: a hook with nothing to show takes {median:.1f} ms, limit {HOOK_MS} ms "
          f"(median of {RUNS}; 95% under {statistics.quantiles(hooks, n=20)[-1]:.1f}, worst {max(hooks):.1f}); {before}, then {after}")
    print(f"    vecnet --version in between takes {statistics.median(floors):.1f} ms (worst {max(floors):.1f})", flush=True)
    return ok


def watch_hub(lab, sessions, seconds) -> bool:
    """Whether the idle hub uses little enough."""
    shown = lab.run("systemctl", "--user", "show", "--property=MainPID", "vecnet-local.service", check=True).stdout
    pid = int(shown.strip().partition("=")[2])

    def used() -> float:
        return sum(map(int, stat(pid)[11:13])) / os.sysconf("SC_CLK_TCK")
    before, cpu, start = load(), used(), time.monotonic()
    time.sleep(seconds)
    cpu, took, after = used() - cpu, time.monotonic() - start, load()
    waiters, servers = running(" local waiter ", 2 * SESSIONS), running(" local mcp ", SESSIONS)
    waiting, serving = private_mib(waiters), private_mib(servers)
    if not all_parked(lab, sessions):
        raise Fail("not all sessions were idle with a parked waiter to the end")
    percent = 100 * cpu / took
    ok = percent < CORE_PERCENT
    print(f"{'ok' if ok else 'missed'}: an idle hub with {SESSIONS} sessions uses {percent:.3f}% of one core, limit "
          f"{CORE_PERCENT}% ({cpu:.2f} s in {took:.0f} s); {before}, then {after}")
    print(f"    private memory: {SESSIONS} waiters with their shells {waiting:.0f} MiB, {SESSIONS} MCP servers {serving:.0f} MiB")
    return ok


def measure(bin_dir, seconds) -> bool:
    claude = Path(tempfile.mkdtemp(), "claude")
    claude.write_text(f"#!{sys.executable} -I\n{CLAUDE}")
    claude.chmod(0o755)
    with Lab(bin_dir, claude, "/bin/true") as lab:
        hook, waiter, server = installed(lab)
        # The hub knows a client by the name of its process.
        program = lab.root / "stand-in/claude"
        program.parent.mkdir()
        shutil.copy2("/bin/bash", program)
        (lab.root / "session.sh").write_text(SESSION)
        sessions = []
        try:
            for _ in range(SESSIONS):
                sessions.append(Session(lab, program))
                sessions[-1].wait(waiter)
            wait_until(lambda: all_parked(lab, sessions), f"{SESSIONS} idle sessions with a waiter")
            for s in sessions:
                s.serve(server)
            wait_until(lambda: all(s.served() for s in sessions), f"{SESSIONS} MCP servers")
            fast = time_hook(lab, sessions[0], hook)
            return watch_hub(lab, sessions, seconds) and fast
        finally:
            for s in sessions:
                s.end()


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--bin-dir", default=Path(__file__).resolve().parents[2] / "bin", type=Path,
                    help="holds vecnet and vecnet-hub; default: what `just build` writes")
    ap.add_argument("--seconds", default=IDLE_SECONDS, type=int, help=f"how long to watch the idle hub; default: {IDLE_SECONDS}")
    a = ap.parse_args()
    bin_dir = a.bin_dir.resolve()
    if not (bin_dir / "vecnet").exists() or not (bin_dir / "vecnet-hub").exists():
        ap.error(f"no vecnet and vecnet-hub in {bin_dir}; run `just build` or pass --bin-dir")
    if not isolated():
        return isolate([__file__, "--bin-dir", bin_dir, "--seconds", a.seconds], bin_dir).returncode
    try:
        return 0 if measure(bin_dir, a.seconds) else 1
    except Fail as e:
        print(f"failed: {e}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
