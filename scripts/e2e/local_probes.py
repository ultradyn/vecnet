#!/usr/bin/env python3
"""What the real clients do, for the questions that local messaging depends on.

Each question runs in a sandbox and a lab of its own (local_lab.py), once for every Claude Code
given, or once for agy. An answer holds names, numbers and yes or no, never a path or an id.
--out replaces only the answers that were asked for again, and keeps the rest of the file.

Usage: python3 scripts/e2e/local_probes.py [--only NAME] [--claude PATH ...] [--agy PATH] [--bin-dir DIR]
                                           [--out FILE]
"""

import argparse
import json
import os
import re
import shlex
import signal
import sqlite3
import statistics
import subprocess
import sys
import time
from pathlib import Path

from local_lab import Fail, Lab, Unavailable, call, isolate, isolated, processes, program, send_signal, text, wait_until

QUESTIONS = {}
HOLD = 25  # seconds a waiter stays when nothing wakes it
NOISE = 5  # seconds; a waiter holds a session up for HOLD or not at all


def question(asked):
    """Registers fn(lab), whose name starts with the client it asks about. It returns the answer."""
    def register(fn):
        QUESTIONS[fn.__name__.replace("_", "-")] = (asked, fn)
        return fn
    return register


# ---------------------------------------------------------------- Claude Code

# Records each run. As a waiter it ends with 42 once a file named "wake" appears.
HOOK = r'''#!/usr/bin/python3 -I
import json, os, sys, time
from pathlib import Path

lab, event, flags = Path(__file__).parent, sys.argv[1], sys.argv[2:]


def client_has_terminal():
    shell = os.getppid()
    client = Path(f"/proc/{shell}/stat").read_text().rpartition(")")[2].split()[1]
    return os.readlink(f"/proc/{client}/fd/1").startswith(("/dev/pts/", "/dev/tty"))


if "--if-terminal" in flags and not client_has_terminal():
    sys.exit(0)
with open(lab / "hooks.jsonl", "a") as f:
    f.write(json.dumps({"event": event, "stdout": os.readlink("/proc/self/fd/1").split(":")[0]}) + "\n")
if event == "waiter":
    end = time.monotonic() + HOLD
    while time.monotonic() < end:
        if (lab / "wake").exists():
            (lab / "wake").unlink()
            print("WAKE_ON_STDOUT")
            print("WAKE_ON_STDERR", file=sys.stderr)
            sys.exit(42)
        time.sleep(0.2)
elif event == "agy":
    print("{}")
'''


def write_hook(lab) -> str:
    path = lab.root / "hook"
    path.write_text(HOOK.replace("HOLD", str(HOLD)))
    path.chmod(0o755)
    (lab.root / "hooks.jsonl").write_text("")
    return shlex.quote(str(path))


def hook_runs(lab, event) -> list:
    rows = [json.loads(line) for line in (lab.root / "hooks.jsonl").read_text().splitlines()]
    return [row for row in rows if row["event"] == event]


ASYNC = {"async": True, "asyncRewake": True}


def claude_hooks(lab, waiter="", events=("SessionStart", "UserPromptSubmit", "Stop"), keys=ASYNC) -> None:
    """Install hooks in the form of the local hook's. waiter holds the arguments of the waiter, "" for none."""
    hook = write_hook(lab)
    hooks = {event: [{"hooks": [{"type": "command", "command": f"{hook} {event} || exit 0", "timeout": 5}]}]
             for event in ("SessionStart", "UserPromptSubmit", "PostToolUse")}
    for event in events if waiter else ():
        command = f"{hook} {waiter}; [ $? -eq 42 ] && exit 2; exit 0"
        hooks.setdefault(event, []).append({"hooks": [
            {"type": "command", "command": command, "timeout": 604800, **keys}]})
    set_hooks(lab, hooks)


def set_hooks(lab, hooks) -> None:
    path = lab.home / ".claude/settings.json"
    path.write_text(json.dumps({**json.loads(path.read_text()), "hooks": hooks}))


def wake(lab, waiter, keys) -> dict:
    """Wake an idle session once, through a waiter that its Stop hook armed."""
    claude_hooks(lab, waiter, ("Stop",), keys)
    tui = lab.claude()
    tui.reply_with(text("FIRST_TURN_DONE"))
    tui.prompt("hello")
    tui.wait_for("FIRST_TURN_DONE")
    wait_until(lambda: hook_runs(lab, "waiter"), "the Stop hook to arm a waiter")
    time.sleep(3)  # the session is idle by now
    before, prompts = len(tui.requests()), len(hook_runs(lab, "UserPromptSubmit"))
    (lab.root / "wake").touch()

    def woken():
        return [r for r in tui.requests()[before:] if "WAKE_ON_" in json.dumps(r["body"])]
    try:
        body = json.dumps(wait_until(woken, "a turn started by the wake", 20)[0]["body"])
    except Fail:
        return {"woke": False, "waiter_ended": not (lab.root / "wake").exists()}
    return {"woke": True, "prompt_hook_ran": len(hook_runs(lab, "UserPromptSubmit")) > prompts,
            "output_shown_to_the_model": [s for s in ("stdout", "stderr") if f"WAKE_ON_{s.upper()}" in body]}


@question("Does a turn started by an asyncRewake hook run UserPromptSubmit?")
def claude_wake_prompt(lab):
    return wake(lab, "waiter", {"asyncRewake": True})


@question("Is a Claude hook's stdout a pipe or a socket?")
def claude_hook_stdout(lab):
    claude_hooks(lab, "waiter")
    tui = lab.claude(bypass=True)
    tui.reply_with(call("Bash", command="true", description="Do nothing"), text("TURN_DONE"))
    tui.prompt("hello")
    tui.wait_for("TURN_DONE")
    return {event: sorted({run["stdout"] for run in hook_runs(lab, event)})
            for event in ("SessionStart", "UserPromptSubmit", "PostToolUse", "waiter")}


@question("Which source does SessionStart have in a window that is open already, and in one that resumes a session?")
def claude_start_source(lab):
    seen = lab.root / "starts"
    seen.write_text("")
    set_hooks(lab, {"SessionStart": [{"hooks": [
        {"type": "command", "command": f"cat >> {shlex.quote(str(seen))}; echo >> {shlex.quote(str(seen))}", "timeout": 5}]}]})
    got = {}

    def starts():
        return [json.loads(line) for line in seen.read_text().splitlines() if line.strip()]

    def began(way, do):
        """Which sources come with it, and the id of the session after it."""
        before = len(starts())
        value = do()
        wait_until(lambda: len(starts()) > before, f"SessionStart after {way}", 30)
        time.sleep(2)  # for a second one
        got[way] = [s["source"] for s in starts()[before:]]
        return starts()[-1]["session_id"], value

    def types(line):
        def do():
            tui.keys("-l", "--", line)
            time.sleep(1)  # the menu of commands is open
            tui.keys("Enter")
        return do

    def one_turn():
        tui.reply_with(text("TURN_DONE"))
        tui.prompt("hello")
        tui.wait_for("TURN_DONE")
        time.sleep(1)  # Claude saves the conversation

    first, tui = began("a new window", lab.claude)
    one_turn()
    second, _ = began("/clear", types("/clear"))
    one_turn()
    back, _ = began("/resume in an open window", types(f"/resume {first}"))
    branch, _ = began("/branch", types("/branch"))
    _, tui = began("--resume", lambda: lab.claude("--resume", second))
    return {"sources": got, "ids_as_expected": back == first and len({first, second, branch}) == 3}


@question("Does a hook with both async and asyncRewake still wake an idle session?")
def claude_async_wake(lab):
    # With the terminal check, which shows that the check lets an interactive session through.
    return wake(lab, "waiter --if-terminal", ASYNC)


def seconds_to_end(lab, command, limit=180) -> float:
    """How long a command runs in a terminal. It must show the model's answer, there or in the file "said"."""
    lab.stub.reply_with(text("ANSWER_OF_THE_MODEL"))
    ended, read, said = lab.root / "ended", lab.root / "read", lab.root / "said"
    for path in (ended, read, said):
        path.unlink(missing_ok=True)
    script = f"{command}; touch {ended}; while [ ! -e {read} ]; do sleep 0.1; done"
    start = time.monotonic()
    lab.tmux("new-session", "-d", "-s", "timed", "-c", str(lab.work), "sh", "-c", script)
    try:
        wait_until(ended.exists, "claude to end", limit)
    except Fail:
        raise Fail(f"{command} had not ended after {limit:g} s; still running: {lab.still_running()}") from None
    seconds = round(time.monotonic() - start, 1)
    screen = lab.tmux("capture-pane", "-p", "-t", "=timed:")
    read.touch()
    wait_until(lambda: "timed" not in lab.tmux("list-sessions", "-F", "#S").split(), "the terminal to close")
    if "ANSWER_OF_THE_MODEL" not in (said.read_text() if said.exists() else screen):
        raise Fail(f"claude ended without the model's answer; the screen shows:\n{screen}")
    return seconds


@question(f'Does `claude "x" | cat` end as fast with a {HOLD}-second waiter as with none?')
def claude_piped(lab):
    forms = {"none": "", "waiter": "waiter", "waiter_that_checks_for_a_terminal": "waiter --if-terminal"}
    seconds = {form: [] for form in forms}
    for _ in range(3):
        for form, waiter in forms.items():
            claude_hooks(lab, waiter)
            seconds[form].append(seconds_to_end(lab, f'claude "x" | cat >{lab.root}/said'))
            wait_until(lambda: "hook" not in processes().values(), "the waiters to end")
    return compared(seconds)


def compared(seconds) -> dict:
    """seconds has the runs of each form; "none" is the one without a waiter."""
    median = {form: statistics.median(runs) for form, runs in seconds.items()}
    return {"seconds": seconds,
            "as_fast": {form: median[form] - median["none"] < NOISE for form in seconds if form != "none"}}


def install_vecnet(lab) -> None:
    """The hooks as `vecnet local enable` installs them, with the lab's vecnet and a running local hub."""
    bin = shlex.quote(str(lab.bin / "vecnet"))
    hooks = {}
    for name, event in (("SessionStart", "session-start"), ("UserPromptSubmit", "prompt"), ("PostToolUse", "tool")):
        hooks[name] = [{"hooks": [{"type": "command", "timeout": 5,
                                   "command": f"{bin} local hook --client claude --event {event} || exit 0"}]}]
    for name in ("SessionStart", "UserPromptSubmit", "Stop"):
        hooks.setdefault(name, []).append({"hooks": [{
            "type": "command", "timeout": 604800, **ASYNC,
            "command": f"{bin} local waiter --client claude; [ $? -eq 42 ] && exit 2; exit 0"}]})
    set_hooks(lab, hooks)
    data = lab.home / ".local/share/vecnet/local"
    if not data.exists():
        unit = lab.home / ".config/systemd/user/vecnet-local.service"
        unit.parent.mkdir(parents=True, exist_ok=True)
        unit.write_text(f'[Service]\nEnvironment="HOME={lab.home}"\nExecStart="{lab.bin}/vecnet-hub" --local\nUMask=0077\n')
        lab.run("systemctl", "--user", "start", unit.name)
        wait_until(lambda: (data / "hub.sock").exists(), "the local hub")
        (data / "install.json").write_text('{"schema": 1}')


def sessions(lab) -> list:
    return json.loads(lab.vecnet("local", "sessions", "--json"))["sessions"]


def with_and_without(lab, measure) -> dict:
    """The seconds that measure(form) returns with vecnet's waiter and without any, in turns."""
    seconds = {"none": [], "vecnet": []}
    for _ in range(3):
        for form, runs in seconds.items():
            if form == "none":
                set_hooks(lab, {})
                runs.append(measure(form))
                continue
            install_vecnet(lab)
            known = len(sessions(lab))
            runs.append(measure(form))
            wait_until(lambda: "vecnet" not in processes().values(), "the waiters to end")
            if len(sessions(lab)) != known + 1:
                raise Fail("vecnet's hooks did not register the session, so its time says nothing")
    return compared(seconds)


@question('Does `claude "x" | cat` end as fast with vecnet\'s waiter as with none?')
def claude_piped_vecnet(lab):
    return with_and_without(lab, lambda form: seconds_to_end(lab, f'claude "x" | cat >{lab.root}/said'))


@question("Does `claude -p x` in a terminal end as fast with vecnet's waiter as with none?")
def claude_print_vecnet(lab):
    return with_and_without(lab, lambda form: seconds_to_end(lab, "claude -p x"))


def turn(lab, tui) -> None:
    """One turn, after which vecnet's waiter is parked."""
    tui.reply_with(text("TURN_DONE"))
    tui.prompt("hello")
    tui.wait_for("TURN_DONE")
    if "vecnet" in (lab.home / ".claude/settings.json").read_text():
        time.sleep(3)  # the waiters of the Stop hook have come and gone
        wait_until(lambda: any(s["wake"] for s in sessions(lab)), "a parked waiter")


@question("Does an interactive session quit as fast while vecnet's waiter is armed as with none?")
def claude_quit_vecnet(lab):
    def quit(form):
        tui = lab.claude()
        turn(lab, tui)
        pid = tui.pid()
        tui.keys("-l", "--", "/exit")
        time.sleep(1)  # the menu of commands is open
        start = time.monotonic()
        tui.keys("Enter")
        wait_until(lambda: pid not in processes(), "claude to end", 180, 0.05)
        return round(time.monotonic() - start, 1)
    return with_and_without(lab, quit)


@question("Does vecnet's waiter wake an idle session whose prompt hook then shows the message, once?")
def claude_wake_vecnet(lab):
    install_vecnet(lab)
    tui = lab.claude()
    turn(lab, tui)
    before = len(tui.requests())
    address = next(s["address"] for s in sessions(lab) if s["wake"])
    sent = json.loads(lab.vecnet("local", "send", address, "MESSAGE_FOR_THE_MODEL", "--json"))
    wait_until(lambda: len(tui.requests()) > before, "a turn started by the wake", 30)
    time.sleep(5)
    turns = tui.requests()[before:]
    return {"next": sent["next"], "requests": len(turns),
            "times_shown_in_the_last": json.dumps(turns[-1]["body"]).count("MESSAGE_FOR_THE_MODEL"),
            "armed_again": any(s["wake"] for s in sessions(lab))}


DAEMON_HOOK = r'''#!/usr/bin/python3 -I
import json, os, re, sys
from pathlib import Path

out = Path(__file__).with_name("ancestors.json")
_ = sys.stdin.read()

UUID_RE = re.compile(r"[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}")
HEX_RE = re.compile(r"\b[0-9a-fA-F]{16,}\b")
PATH_RE = re.compile(r"(?<![A-Za-z0-9_.-])/\S+")


def sanitize(s: str) -> str:
    if s.startswith("/"):
        return "<path>"
    s = UUID_RE.sub("<id>", s)
    s = PATH_RE.sub("<path>", s)
    s = HEX_RE.sub("<id>", s)
    return s


ancestors = []
seen = set()
pid = os.getppid()
while pid > 1 and pid not in seen:
    seen.add(pid)
    try:
        stat = Path(f"/proc/{pid}/stat").read_text()
        ppid = int(stat.rpartition(")")[2].split()[1])
        comm = Path(f"/proc/{pid}/comm").read_text().strip()
        raw = Path(f"/proc/{pid}/cmdline").read_bytes()
    except OSError:
        break
    try:
        exe = os.readlink(f"/proc/{pid}/exe").removesuffix(" (deleted)")
    except OSError:
        exe = ""
    args = raw.removesuffix(b"\x00").decode(errors="replace").split("\x00") if raw else []
    argv0 = os.path.basename(args[0]) if args else ""
    argv1 = args[1] if len(args) > 1 else ""
    overwrote = len(args) > 2 and "".join(args[1:]) == ""
    ancestors.append({
        "comm": sanitize(comm),
        "under_claude_versions": str(Path(exe).parent).endswith("/claude/versions") if exe else False,
        "argv0_base": sanitize(argv0),
        "argv1": sanitize(argv1),
        "overwrote_args": overwrote,
    })
    pid = ppid

tmp = out.with_name(f"ancestors.{os.getpid()}.tmp")  # two hooks can run at once
tmp.write_text(json.dumps(ancestors))
tmp.replace(out)
'''


def sanitize_reason(s: str) -> str:
    s = re.sub(r"[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}", "<id>", s)
    s = re.sub(r"(?<![A-Za-z0-9_.-])/\S+", "<path>", s)
    s = re.sub(r"\b[0-9a-fA-F]{16,}\b", "<id>", s)
    return " ".join(s.split())[:300]


def stop_lab_daemons(lab) -> None:
    """Stop any background processes spawned during the probe so none outlive it."""
    def extras():
        return {pid: name for pid, name in processes().items()
                if pid not in lab.before and not name.startswith("tmux")}

    for sig, wait_s in ((signal.SIGTERM, 5), (signal.SIGKILL, 5)):
        found = extras()
        if not found:
            return
        for pid in found:
            send_signal(pid, sig)
        try:
            wait_until(lambda: not extras(), "background daemon processes to end", wait_s, 0.1)
            return
        except Fail:
            pass
    left = extras()
    if left:
        raise Fail(f"daemon processes left behind: {', '.join(sorted(left.values()))}")


@question("What are the ancestors of a Claude background session (`claude --bg`)?")
def claude_daemon(lab):
    hook_path = lab.root / "daemon_hook"
    hook_path.write_text(DAEMON_HOOK)
    hook_path.chmod(0o755)
    out = lab.root / "ancestors.json"
    out.unlink(missing_ok=True)
    set_hooks(lab, {"SessionStart": [{"hooks": [
        {"type": "command", "command": f"{shlex.quote(str(hook_path))} || exit 0", "timeout": 5}]}]})
    lab.stub.reply_with(text("BG_DONE"))

    code_file = lab.root / "bg.code"
    log_file = lab.root / "bg.out"
    script = f'claude --bg "hello" >{shlex.quote(str(log_file))} 2>&1; echo $? >{shlex.quote(str(code_file))}'
    try:
        lab.tmux("new-session", "-d", "-s", "bg", "-c", str(lab.work), "sh", "-c", script)
        deadline = time.monotonic() + 60
        exited_at = None
        while time.monotonic() < deadline:
            if out.exists():
                return {"ancestors": json.loads(out.read_text())}
            if code_file.exists() and code_file.read_text().strip():
                code = int(code_file.read_text().strip())
                if code != 0:
                    if exited_at is None:
                        exited_at = time.monotonic()
                    elif time.monotonic() - exited_at >= 2:
                        msg = log_file.read_text(errors="replace").strip() if log_file.exists() else ""
                        reason = sanitize_reason(msg) or f"claude --bg exited with code {code}"
                        raise Unavailable(reason)
            time.sleep(0.2)
        msg = log_file.read_text(errors="replace").strip() if log_file.exists() else ""
        code = code_file.read_text().strip() if code_file.exists() else "still running"
        reason = sanitize_reason(msg) or f"SessionStart hook did not run within 60 s (exit: {code})"
        raise Unavailable(reason)
    finally:
        lab.run(*lab._tmux, "kill-session", "-t", "bg")
        stop_lab_daemons(lab)


# ------------------------------------------------------------------------ agy

SERVER = r'''
import json, sys, threading, time


def send(mid, result):
    print(json.dumps({"jsonrpc": "2.0", "id": mid, "result": result}), flush=True)


def wait(mid, seconds):
    time.sleep(seconds)
    send(mid, {"content": [{"type": "text", "text": "WAITED_" + sys.argv[1]}]})


for line in sys.stdin:
    m = json.loads(line)
    if m.get("method") == "initialize":
        send(m["id"], {"protocolVersion": m["params"]["protocolVersion"], "capabilities": {"tools": {}},
                       "serverInfo": {"name": sys.argv[1], "version": "1"}})
    elif m.get("method") == "tools/list":
        send(m["id"], {"tools": [{"name": "wait", "description": "Wait.", "inputSchema": {
            "type": "object", "properties": {"seconds": {"type": "number"}}}}]})
    elif m.get("method") == "tools/call":
        threading.Thread(target=wait, args=(m["id"], m["params"]["arguments"]["seconds"]), daemon=True).start()
    elif "id" in m:
        send(m["id"], {})
'''


def agy_with_servers(lab, servers):
    """An agy whose servers, given as name and extra keys, have a background tool `wait`."""
    script = lab.root / "server.py"
    script.write_text(SERVER)
    config = lab.home / ".gemini/config/mcp_config.json"
    config.parent.mkdir(parents=True)
    config.write_text(json.dumps({"mcpServers": {name: {
        "command": sys.executable, "args": ["-I", str(script), name],
        "tools": {"wait": {"eager": True, "background": "always"}}, **keys} for name, keys in servers.items()}}))
    tui = lab.agy("--dangerously-skip-permissions")

    def offered():
        # agy connects to the servers during its first turn.
        tui.reply_with(text("ok"))
        before = len(tui.requests())
        tui.prompt("hello")
        wait_until(lambda: len(tui.requests()) > before, "a model request")
        time.sleep(3)
        return all(f'"mcp_{name}_wait"' in json.dumps(tui.requests()[-1]["body"]["tools"]) for name in servers)
    wait_until(offered, "the servers' tools")
    return tui


def start_waits(tui, seconds, *servers) -> int:
    """Has the model call each server's tool and end its turn. Returns the number of requests until then."""
    calls = [call(f"mcp_{name}_wait", seconds=seconds, toolSummary="Wait") for name in servers]
    tui.reply_with(*calls, text("TURN_DONE"))
    tui.prompt("wait")
    tui.wait_for("TURN_DONE")
    return len(tui.requests())


@question("Does agy accept timeoutSeconds: -1 on a server whose tool takes 200 s?")
def agy_no_timeout(lab):
    tui = agy_with_servers(lab, {"unlimited": {"timeoutSeconds": -1}, "default": {}})
    before, start = start_waits(tui, 200, "unlimited", "default"), time.time()

    def ended():
        found = {}
        for r in tui.requests()[before:]:
            said = " ".join(part.get("text", "") for part in r["body"]["contents"][-1]["parts"])
            for name in ("unlimited", "default"):
                result = ("answered" if f"WAITED_{name}" in said else
                          "timed out" if f'server "{name}" timed out' in said else None)
                if result:
                    found.setdefault(name, {"result": result, "after_seconds": round(r["t"] - start)})
        return found if len(found) == 2 else None
    found = wait_until(ended, "both tools to end", 260)
    return {"timeoutSeconds -1": found["unlimited"], "no timeoutSeconds": found["default"]}


def agy_rows(lab) -> list:
    path = lab.home / ".gemini/antigravity-cli/conversation_summaries.db"
    db = sqlite3.connect(f"file:{path}?mode=ro", uri=True)
    try:
        return db.execute("SELECT status, not_fully_idle FROM conversation_summaries").fetchall()
    finally:
        db.close()


@question("Does agy's status column say ..._IDLE while a background tool call is pending?")
def agy_status(lab):
    tui = agy_with_servers(lab, {"probe": {"timeoutSeconds": -1}})
    before = start_waits(tui, 30, "probe")
    time.sleep(5)  # the row is written about a second after the turn
    pending = agy_rows(lab)
    if len(tui.requests()) != before:
        raise Fail("the tool ended before its row was read")
    wait_until(lambda: len(tui.requests()) > before, "the tool to end")
    time.sleep(5)
    after = agy_rows(lab)
    if len(pending) != 1 or len(after) != 1:
        raise Fail(f"want one conversation, got {len(pending)} and {len(after)}")
    return {when: {"status": row[0], "not_fully_idle": bool(row[1])} for when, row in
            (("while the call is pending", pending[0]), ("after it ended", after[0]))}


AGY_COMMANDS = (
    "agy -p x", "agy --print x", "agy --prompt x", "agy --print=x", "agy -print x", "echo x | agy",
    "agy --output-format json -p x", "agy --output-format json", "agy --input-format text",
    "agy --input-format stream-json --output-format stream-json </dev/null",
    "agy --input-format stream-json --output-format stream-json",
    "agy -i x", "agy --prompt-interactive x", "agy </dev/null", "agy | cat", "agy acp </dev/null", "agy acp",
)


@question("Which agy flags give a process that ends by itself?")
def agy_flags(lab):
    answers = {}
    for n, command in enumerate(AGY_COMMANDS):
        ended, pane = lab.root / f"ended-{n}", f"agy-{n}"
        lab.tmux("new-session", "-d", "-s", pane, "-x", "160", "-y", "45", "-c", str(lab.work),
                 "sh", "-c", f"{command}; echo $? >{ended}; sleep 600")

        def outcome():
            if ended.exists() and ended.read_text().strip():
                return f"ends by itself, exit code {ended.read_text().strip()}"
            if "for shortcuts" in lab.tmux("capture-pane", "-p", "-t", pane):
                return "opens the terminal UI"
        try:
            answers[command] = wait_until(outcome, command, 30)
        except Fail:
            answers[command] = "still runs after 30 s, without the terminal UI"
    return answers


@question("Does an open agy load a new hooks.json?")
def agy_hooks_reload(lab):
    hook = write_hook(lab)
    path = lab.home / ".gemini/config/hooks.json"
    path.parent.mkdir(parents=True)

    def ran_in_a_turn(tui) -> bool:
        runs, before = len(hook_runs(lab, "agy")), len(tui.requests())
        tui.prompt("hello")
        wait_until(lambda: len(tui.requests()) > before, "a model request")
        time.sleep(3)
        return len(hook_runs(lab, "agy")) > runs
    tui = lab.agy()
    if ran_in_a_turn(tui):
        raise Fail("a hook ran before it was installed")
    path.write_text(json.dumps({"vecnet-local": {
        "PreInvocation": [{"type": "command", "command": f"{hook} agy", "timeout": 5}]}}))
    time.sleep(5)
    answer = {"at the next prompt": ran_in_a_turn(tui)}
    tui.prompt("/clear")
    time.sleep(3)
    answer["after /clear"] = ran_in_a_turn(tui)
    answer["in an agy started later"] = ran_in_a_turn(lab.agy())
    return answer


# ----------------------------------------------------------------------- main


def ask(name, claude, agy, bin_dir) -> dict:
    """Runs in the sandbox."""
    with Lab(bin_dir, claude, agy) as lab:
        version = lab.run(name.split("-")[0], "--version").stdout.split()[0]
        try:
            answer = QUESTIONS[name][1](lab)
        except Unavailable as e:
            answer = {"unavailable": str(e)}
    return {"version": version, "answer": answer}


def versions_that_can_wake(questions) -> dict:
    """The Claude Code versions that each form of waiter wakes and does not hold up, oldest first."""
    def answers(name):
        return questions.get(name, {}).get("answers", {})

    def passed(woke, fast, form):
        """fast names the questions that compare seconds."""
        return sorted((v for v, a in answers(woke).items() if (a.get("woke") or a.get("next") == "waking")
                       and all(answers(name).get(v, {}).get("as_fast", {}).get(form) for name in fast)),
                      key=lambda v: [int(n) for n in v.split(".")])
    return {"waiter": passed("claude-async-wake", ["claude-piped"], "waiter"),
            "waiter_that_checks_for_a_terminal":
                passed("claude-async-wake", ["claude-piped"], "waiter_that_checks_for_a_terminal"),
            "vecnet": passed("claude-wake-vecnet",
                             ["claude-piped-vecnet", "claude-print-vecnet", "claude-quit-vecnet"], "vecnet")}


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--only", choices=QUESTIONS, metavar="NAME", help="one of: " + ", ".join(QUESTIONS))
    ap.add_argument("--claude", action="append", metavar="PATH", help="can be repeated, once for each version")
    ap.add_argument("--agy", default="", metavar="PATH")
    ap.add_argument("--bin-dir", type=Path, metavar="DIR", help="holds vecnet and vecnet-hub, for the *-vecnet questions")
    ap.add_argument("--out", type=Path, metavar="FILE")
    a = ap.parse_args()
    claudes, agy = [program("claude", path) for path in a.claude or [""]], program("agy", a.agy)
    if isolated():
        print(json.dumps(ask(a.only, str(claudes[0]), str(agy), a.bin_dir)))
        return 0
    binaries = ["--bin-dir", a.bin_dir.resolve()] if a.bin_dir else []
    doc = json.loads(a.out.read_text()) if a.out and a.out.exists() else {"questions": {}}
    failed = False
    for name in [a.only] if a.only else QUESTIONS:
        if name.endswith("-vecnet") and not binaries:
            failed = True
            print(f"{name}: not asked, because it needs --bin-dir", file=sys.stderr)
            continue
        for claude in claudes if name.startswith("claude") else claudes[:1]:
            r = isolate([__file__, "--only", name, "--claude", claude, "--agy", agy, *binaries], claude, agy,
                        *binaries[1:], stdout=subprocess.PIPE, text=True)
            if r.returncode:
                failed = True
                print(f"{name}: no answer, see the error above", file=sys.stderr)
                continue
            got = json.loads(r.stdout)
            print(name, got["version"], json.dumps(got["answer"]), flush=True)
            entry = doc["questions"].setdefault(name, {"answers": {}})
            entry["question"] = QUESTIONS[name][0]
            entry["answers"][got["version"]] = got["answer"]
            doc["claude_versions_that_can_wake"] = versions_that_can_wake(doc["questions"])
            if a.out:
                a.out.write_text(json.dumps(doc, indent=2, sort_keys=True) + "\n")
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
