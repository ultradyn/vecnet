#!/usr/bin/env python3
"""What the list of hosts costs a machine: an idle local hub that looks for sessions and reports them.

It runs in the lab of local_lab.py, with a main hub on loopback that takes every report. A session is a
sleeping copy of bash named claude, with the row of an idle Claude Code; no hook runs, so the scan has to
find it. The scan looks at every process, and the lab has processes of its own only: sleeping ones are
added until there are as many as on the machine.

The check is that the hub uses under 1% of one core over 600 s, after a warm-up of 60 s. With --off it is
the same with listing turned off. The difference is what the reports cost, but only between runs with the
same --processes, because most of the time goes into the scan. The number comes with the load of the
machine; on a busy one it is higher. A run takes about 12 minutes. --seconds 60 is for trying it.

Usage: python3 scripts/e2e/local_hosts_cost.py [--off] [--bin-dir DIR] [--seconds N] [--processes N]
"""

import argparse
import contextlib
import json
import os
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import uuid
from pathlib import Path

from local_cost import CLAUDE, CORE_PERCENT, IDLE_SECONDS, SESSIONS, load, stat
from local_lab import STOP_SECONDS, Fail, Lab, isolate, isolated, processes, wait_until
from local_messaging import LISTED_SECONDS, REPORT_SECONDS, FakeMain, enable_web, found_by, sessions

WARM_UP_SECONDS = 60
REPORT_EVERY = 30  # the longest that a hub which reports is silent


def on_machine() -> int:
    """How many processes there are, without their threads."""
    return sum(name.isdigit() for name in os.listdir("/proc"))


@contextlib.contextmanager
def sleepers(count):
    """This many processes that do nothing."""
    # In a group of their own, so that one signal ends them all.
    shell = subprocess.Popen(["/bin/bash", "-c", 'for ((i = 1; i < $1; i++)); do sleep infinity & done; wait', "-", str(count)],
                             env={"PATH": "/usr/bin:/bin"}, stdin=subprocess.DEVNULL, start_new_session=True)
    try:
        yield
    finally:
        os.killpg(shell.pid, signal.SIGKILL)
        shell.wait(STOP_SECONDS)


@contextlib.contextmanager
def idle_sessions(lab):
    """The ids of sessions that run and do nothing."""
    program, script, rows = lab.root / "stand-in/claude", lab.root / "session.sh", lab.home / ".claude/sessions"
    program.parent.mkdir()
    shutil.copy2("/bin/bash", program)  # the hub knows a client by the name of its process
    script.write_text("read -r _\n")
    rows.mkdir(mode=0o700)
    started, ids = [], set()
    try:
        for n in range(SESSIONS):
            started.append(subprocess.Popen([program, script], env=lab.env(), cwd=lab.work, stdin=subprocess.PIPE))
            pid, session_id = started[-1].pid, str(uuid.uuid4())
            (rows / f"{pid}.json").write_text(json.dumps({
                "sessionId": session_id, "procStart": stat(pid)[19], "cwd": str(lab.work), "status": "idle", "name": f"idle {n}"}))
            ids.add(session_id)
        yield ids
    finally:
        for process in started:
            process.kill()
            process.wait(STOP_SECONDS)
            process.stdin.close()


def hub_pid(lab) -> int:
    shown = lab.run("systemctl", "--user", "show", "--property=MainPID", "vecnet-local.service", check=True).stdout
    return int(shown.strip().partition("=")[2])


def watch(lab, main_hub, ids, seconds, off) -> bool:
    """Whether the idle hub uses little enough."""
    def listed() -> bool:
        return {s["id"] for s in sessions(lab) if s["state"] == "idle"} == ids
    wait_until(listed, f"{SESSIONS} idle sessions in the list", LISTED_SECONDS, 1)
    ways = {by for i in ids for by in found_by(lab, i)}
    if ways != {"scan"}:
        raise Fail(f"the sessions were found by {ways}, want the scan")
    if not off:
        main_hub.report_with(ids)
    time.sleep(WARM_UP_SECONDS)

    pid = hub_pid(lab)
    if processes().get(pid) != "vecnet-hub":
        raise Fail(f"process {pid} is not the hub")

    def used() -> float:
        return sum(map(int, stat(pid)[11:13])) / os.sysconf("SC_CLK_TCK")
    before, there, reports, earlier = load(), on_machine(), len(main_hub.requests()), len(main_hub.reports())
    cpu, start = used(), time.monotonic()
    time.sleep(seconds)
    cpu, took = used() - cpu, time.monotonic() - start
    after, reports = load(), len(main_hub.requests()) - reports

    if hub_pid(lab) != pid or not listed():
        raise Fail("the hub or a session did not last to the end")
    if off and reports:
        raise Fail(f"{reports} reports to the main hub with listing off")
    if not off:
        if reports < int(took / REPORT_EVERY):
            raise Fail(f"{reports} reports in {took:.0f} s, want one every {REPORT_EVERY} s at least")
        if not all(ids <= r.keys() for r in main_hub.reports()[earlier:]):
            raise Fail("a report without some of the sessions")
    percent = 100 * cpu / took
    ok = percent < CORE_PERCENT
    print(f"{'ok' if ok else 'missed'}: with listing {'off' if off else 'on'}, an idle hub with {SESSIONS} sessions uses {percent:.3f}% "
          f"of one core, limit {CORE_PERCENT}% ({cpu:.2f} s in {took:.0f} s)")
    print(f"    {there} processes for the scan to look at, {reports} reports; {before}, then {after}", flush=True)
    return ok


def measure(bin_dir, seconds, count, off) -> bool:
    claude = Path(tempfile.mkdtemp(), "claude")
    claude.write_text(f"#!{sys.executable} -I\n{CLAUDE}")
    claude.chmod(0o755)
    with Lab(bin_dir, claude, "/bin/true") as lab, FakeMain() as main_hub, idle_sessions(lab) as ids:
        with sleepers(max(1, count - on_machine())):
            wait_until(lambda: on_machine() >= count, f"{count} processes", REPORT_SECONDS * 6, 1)
            enable_web(lab, main_hub.url, main_hub.invite)
            if off:
                config = lab.home / ".config/vecnet/local.toml"
                config.write_text(config.read_text().replace("list = true", "list = false"))
            return watch(lab, main_hub, ids, seconds, off)


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--bin-dir", default=Path(__file__).resolve().parents[2] / "bin", type=Path,
                    help="holds vecnet and vecnet-hub; default: what `just build` writes")
    ap.add_argument("--seconds", default=IDLE_SECONDS, type=int, help=f"how long to watch the idle hub; default: {IDLE_SECONDS}")
    ap.add_argument("--processes", default=on_machine(), type=int, help="how many the scan finds; default: as many as the machine has")
    ap.add_argument("--off", action="store_true", help="measure with listing turned off")
    a = ap.parse_args()
    bin_dir = a.bin_dir.resolve()
    if not (bin_dir / "vecnet").exists() or not (bin_dir / "vecnet-hub").exists():
        ap.error(f"no vecnet and vecnet-hub in {bin_dir}; run `just build` or pass --bin-dir")
    if not isolated():
        return isolate([__file__, "--bin-dir", bin_dir, "--seconds", a.seconds, "--processes", a.processes, *["--off"] * a.off],
                       bin_dir).returncode
    try:
        return 0 if measure(bin_dir, a.seconds, a.processes, a.off) else 1
    except Fail as e:
        print(f"failed: {e}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
