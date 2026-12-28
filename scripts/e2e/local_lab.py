#!/usr/bin/env python3
"""A lab for real AI clients: Claude Code and agy with stub models, in a sandbox of their own.

The sandbox has its own processes, its own loopback network, and an empty /run, /tmp, /opt and home
directory. Of the machine's files it has only /usr, /etc, the script's directory and the programs
under test, all read-only. So nothing in it can find an account, call a model, or reach a session,
a hub or a tmux server of the user's. A script that uses the lab registers scenarios and calls
main(), which starts the sandbox:

    @scenario
    def claude_idle(lab): ...

    @scenario(seconds=300)  # if it may take longer than SCENARIO_SECONDS
    def claude_long(lab): ...

    @scenario(by_name=True)  # not part of a run that does not name it, such as a measurement
    def claude_time(lab): ...

    @scenario(clients=("agy", "claude"))  # if it is about both; it runs with each version of Claude Code
    def agy_to_claude(lab): ...

    if __name__ == "__main__":
        sys.exit(main())

What a scenario returns is printed with its ok.

Usage: python3 scripts/e2e/<script>.py [NAME ...] [--bin-dir DIR] [--claude PATH ...] [--agy PATH]
"""

import argparse
import collections
import fnmatch
import http.server
import json
import os
import pwd
import shlex
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
import traceback
import uuid
from pathlib import Path

REAL_HOME = Path(pwd.getpwuid(os.getuid()).pw_dir)
START_SECONDS = 120  # for a client to draw its prompt on a busy machine
STOP_SECONDS = 20    # for processes to end by themselves when the lab is left
SCENARIO_SECONDS = 180  # for a scenario that names no limit of its own
VERSION_SECONDS = 60  # for a client to say its version
EXCERPT = 2000  # characters of a request in a failure
API_KEY = "stub-key-for-the-client-lab"
ACCOUNT_MARKS = ("keyring", "cloudcode-pa.googleapis")
IN_SANDBOX = "VECNET_LAB_SANDBOX"  # says only that the sandbox was started, not that it holds
KEPT = "VECNET_LAB_KEPT"  # names the directory that outlives the sandbox if something is in it


class Fail(Exception):
    pass


class Unavailable(Exception):
    """A scenario cannot run here, for example because a client wants a sign-in. Not a pass."""


def wait_until(check, what, seconds=60, interval=0.2):
    end = time.monotonic() + seconds
    while not (value := check()):
        if time.monotonic() > end:
            raise Fail(f"timed out after {seconds:g} s waiting for {what}")
        time.sleep(interval)
    return value


# ------------------------------------------------------------------- sandbox


def not_isolated() -> list:
    """What this process can reach that it could not in the sandbox. No variable can claim that it is in one."""
    networks = [name for _, name in socket.if_nameindex()]
    return [why for why, is_so in (
        ("process 1 is not bwrap", Path("/proc/1/comm").read_text() != "bwrap\n"),
        ("/run is not empty", bool(os.listdir("/run"))),
        (f"there are networks besides lo: {', '.join(networks)}", networks != ["lo"])) if is_so]


def isolated() -> bool:
    return not not_isolated()


def isolate(argv, *read_only, **run) -> subprocess.CompletedProcess:
    """Run a Python script in the sandbox. read_only names what it needs besides /usr and /etc."""
    if IN_SANDBOX in os.environ:  # a sandbox that starts itself again might never stop
        sys.exit("the sandbox does not hold here: " + ("; ".join(not_isolated()) or "it was started inside itself"))
    script = Path(argv[0]).resolve()
    root = tempfile.mkdtemp(prefix="vecnet-lab.", dir="/tmp")
    kept = tempfile.mkdtemp(prefix="vecnet-lab-failed.", dir="/tmp")
    # Not the whole root: a connect to a socket works through a read-only mount.
    cmd = ["bwrap", "--ro-bind", "/usr", "/usr", "--ro-bind", "/etc", "/etc"]
    for path in ("/bin", "/sbin", "/lib", "/lib64"):
        cmd += ["--symlink", os.readlink(path), path] if os.path.islink(path) else ["--ro-bind-try", path, path]
    cmd += ["--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp", "--tmpfs", "/run", "--tmpfs", "/opt",
            "--tmpfs", str(REAL_HOME),
            "--unshare-pid", "--unshare-net", "--unshare-ipc", "--die-with-parent",
            "--new-session"]  # without it a client could draw on the terminal this was started in
    pythons = [path for path in (sys.base_prefix, sys.prefix) if not Path(path).is_relative_to("/usr")]
    for path in (*pythons, script.parent, *read_only):
        cmd += ["--ro-bind", str(path), str(path)]
    cmd += ["--bind", root, root, "--bind", kept, kept, "--chdir", root, "--", sys.executable, *map(str, [script, *argv[1:]])]
    before = signal.signal(signal.SIGTERM, lambda *_: sys.exit(128 + signal.SIGTERM))  # so that finally runs
    try:
        return subprocess.run(cmd, env={"PATH": os.environ["PATH"], "TMPDIR": root, IN_SANDBOX: "1", KEPT: kept}, **run)
    finally:
        signal.signal(signal.SIGTERM, before)
        remove(root)
        if not os.listdir(kept):
            os.rmdir(kept)


def remove(root) -> None:
    """Processes of a sandbox that was stopped can still write for a moment."""
    for _ in range(50):
        shutil.rmtree(root, ignore_errors=True)
        if not os.path.exists(root):
            return
        time.sleep(0.1)
    shutil.rmtree(root)


def processes() -> dict:
    """Name by pid of every process in the sandbox that has not ended."""
    found = {}
    for entry in os.listdir("/proc"):
        if entry.isdigit():
            try:
                name, _, rest = Path("/proc", entry, "stat").read_text().partition("(")[2].rpartition(")")
            except (FileNotFoundError, ProcessLookupError):
                continue
            if rest.split()[0] not in "ZX":
                found[int(entry)] = name
    return found


def send_signal(pid: int, sig: int) -> None:
    try:
        os.kill(pid, sig)
    except ProcessLookupError:
        pass


# ---------------------------------------------------------------- model stub


def text(s) -> dict:
    return {"text": s}


def call(name, /, **args) -> dict:
    return {"name": name, "args": args}


class Stub:
    """A model on loopback that speaks both clients' APIs, so a client started by another shares its replies."""

    def __init__(self):
        self.lock = threading.Lock()
        self.replies = collections.deque()
        self.own_replies = {}  # by a text of the conversation's first message
        self.seen = []
        stub = self

        class Handler(http.server.BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def do_POST(self):
                body = json.loads(self.rfile.read(int(self.headers.get("Content-Length") or 0)) or b"{}")
                if "/count_tokens" in self.path:  # has tools like a turn, but the model does not run
                    return self.answer("application/json", json.dumps({"input_tokens": 1}))
                with stub.lock:
                    stub.seen.append({"t": time.time(), "path": self.path, "body": body})
                    # Requests without tools are side requests, such as titles.
                    replies = stub.replies_for(body) if body.get("tools") else None
                    part = replies.popleft() if replies else text("ok")
                if callable(part):
                    part = part(body)
                if "/v1beta/" in self.path:
                    kind, reply = "text/event-stream", gemini_reply(part)
                elif body.get("stream"):
                    kind, reply = "text/event-stream", claude_stream(part)
                else:
                    kind, reply = "application/json", json.dumps(claude_message(part))
                self.answer(kind, reply)

            def answer(self, kind, reply):
                data = reply.encode()
                self.send_response(200)
                self.send_header("Content-Type", kind)
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

        class Server(http.server.ThreadingHTTPServer):
            def handle_error(self, request, client_address):
                if not isinstance(sys.exception(), ConnectionError):  # a client that was stopped
                    super().handle_error(request, client_address)

        self.server = Server(("127.0.0.1", 0), Handler)
        self.url = f"http://127.0.0.1:{self.server.server_address[1]}"
        threading.Thread(target=self.server.serve_forever, daemon=True).start()

    def requests(self) -> list:
        with self.lock:
            return list(self.seen)

    def replies_for(self, body):
        first = json.dumps((body.get("messages") or body.get("contents") or [None])[0])
        return next((own for mark, own in self.own_replies.items() if mark in first), self.replies)

    def reply_with(self, *parts, to="") -> None:
        """The next replies: of the conversations whose first message has the text `to`, or of all others.
        One can be a function, which gets the request and returns the reply when it is ready."""
        with self.lock:
            (self.own_replies.setdefault(to, collections.deque()) if to else self.replies).extend(parts)

    def close(self) -> None:
        self.server.shutdown()
        self.server.server_close()


def claude_message(part) -> dict:
    if "text" in part:
        block, stop = {"type": "text", "text": part["text"]}, "end_turn"
    else:
        block = {"type": "tool_use", "id": "toolu_" + uuid.uuid4().hex, "name": part["name"], "input": part["args"]}
        stop = "tool_use"
    return {"id": "msg_" + uuid.uuid4().hex, "type": "message", "role": "assistant", "model": "stub",
            "content": [block], "stop_reason": stop, "usage": {"input_tokens": 1, "output_tokens": 1}}


def claude_stream(part) -> str:
    message = claude_message(part)
    block, stop = message["content"][0], message["stop_reason"]
    if block["type"] == "text":
        empty, delta = {"text": ""}, {"type": "text_delta", "text": block["text"]}
    else:
        empty, delta = {"input": {}}, {"type": "input_json_delta", "partial_json": json.dumps(block["input"])}
    events = (
        {"type": "message_start", "message": {**message, "content": [], "stop_reason": None}},
        {"type": "content_block_start", "index": 0, "content_block": {**block, **empty}},
        {"type": "content_block_delta", "index": 0, "delta": delta},
        {"type": "content_block_stop", "index": 0},
        {"type": "message_delta", "delta": {"stop_reason": stop}, "usage": {"output_tokens": 1}},
        {"type": "message_stop"},
    )
    return "".join(f"event: {e['type']}\ndata: {json.dumps(e)}\n\n" for e in events)


def gemini_reply(part) -> str:
    content = {"role": "model", "parts": [part if "text" in part else {"functionCall": part}]}
    return "data: " + json.dumps({
        "candidates": [{"content": content, "finishReason": "STOP"}],
        "usageMetadata": {"promptTokenCount": 1, "candidatesTokenCount": 1, "totalTokenCount": 2},
    }) + "\r\n\r\n"


# ----------------------------------------------------------------------- lab

# Stands in for the user's systemd. It never restarts a unit by itself.
SYSTEMCTL = r'''
import os, shlex, signal, subprocess, sys, time
from pathlib import Path

units = Path(os.environ["HOME"], ".config/systemd/user")
state = Path(os.environ["XDG_RUNTIME_DIR"], "units")
state.mkdir(exist_ok=True)


def main_pid(unit):
    try:
        pid = int((state / f"{unit}.pid").read_text())
        ended = Path(f"/proc/{pid}/stat").read_text().rpartition(")")[2].split()[0] in "ZX"
    except (FileNotFoundError, ProcessLookupError):
        return 0
    return 0 if ended else pid


def start(unit):
    if main_pid(unit):
        return
    # The manager's own environment is the lab's, not that of whoever calls systemctl.
    env = {k: os.environ[k] for k in ("DBUS_SESSION_BUS_ADDRESS", "LANG", "TMPDIR", "XDG_RUNTIME_DIR")}
    command, umask = [], 0o022
    for line in (units / unit).read_text().splitlines():
        key, _, value = line.partition("=")
        if key == "Environment":
            env.update(word.replace("%%", "%").split("=", 1) for word in shlex.split(value))
        elif key == "ExecStart":
            command = [word.replace("%%", "%").replace("$$", "$") for word in shlex.split(value)]
        elif key == "UMask":
            umask = int(value, 8)
    with open(state / f"{unit}.log", "a") as log:
        child = subprocess.Popen(command, env=env, cwd=os.environ["HOME"], umask=umask, start_new_session=True,
                                 stdin=subprocess.DEVNULL, stdout=log, stderr=log)
    (state / f"{unit}.pid").write_text(str(child.pid))


def stop(unit):
    pid = main_pid(unit)
    if not pid:
        return
    os.kill(pid, signal.SIGTERM)
    end = time.monotonic() + 90
    while main_pid(unit) and time.monotonic() < end:
        time.sleep(0.05)
    try:
        os.killpg(pid, signal.SIGKILL)
    except ProcessLookupError:
        pass
    while main_pid(unit):
        time.sleep(0.05)


flags = [a for a in sys.argv[1:] if a.startswith("-")]
op, *names = [a for a in sys.argv[1:] if not a.startswith("-")]
if "--user" not in flags:
    sys.exit("systemctl: the lab has user units only")
if op in ("daemon-reload", "show-environment", "list-units"):
    sys.exit(0)
for unit in names:
    file, wanted = units / unit, units / "default.target.wants" / unit
    if op == "show":
        pid = main_pid(unit)
        values = {"LoadState": "loaded" if file.exists() else "not-found", "DropInPaths": "", "MainPID": pid,
                  "FragmentPath": file if file.exists() else "", "ActiveState": "active" if pid else "inactive",
                  "UnitFileState": "enabled" if wanted.is_symlink() else "disabled" if file.exists() else ""}
        asked = [name for f in flags if f.startswith("--property=") for name in f.partition("=")[2].split(",")]
        print("\n".join(f"{name}={values[name]}" for name in asked or values))
        continue
    if op == "is-active":
        print("active" if main_pid(unit) else "inactive")
        sys.exit(0 if main_pid(unit) else 3)
    if op == "is-enabled":
        print("enabled" if wanted.is_symlink() else "disabled")
        sys.exit(0 if wanted.is_symlink() else 1)
    if op not in ("enable", "disable", "start", "stop", "restart"):
        sys.exit(f"systemctl: the lab does not support {op}")
    if not file.exists() and not main_pid(unit):
        print(f"Unit {unit} not found.", file=sys.stderr)
        sys.exit(5)
    if op == "enable":
        wanted.parent.mkdir(exist_ok=True)
        wanted.unlink(missing_ok=True)
        wanted.symlink_to(file)
    if op == "disable":
        wanted.unlink(missing_ok=True)
    if op in ("stop", "restart") or op == "disable" and "--now" in flags:
        stop(unit)
    if op in ("start", "restart") or op == "enable" and "--now" in flags:
        start(unit)
'''


class Lab:
    """A home, a runtime directory and a tmux socket for clients. Leaving it stops every process it started."""

    def __init__(self, bin_dir, claude, agy):
        if not isolated():
            raise RuntimeError("a Lab must be made in the sandbox; start the script through main() or isolate()")
        os.umask(0o022)  # with the 002 of some systems Claude makes a ~/.config that enable refuses
        self.before = set(processes())
        self.version = ""  # of the client that the scenario is about, the first of two; main sets it
        self.notes = []  # what a scenario met and allows; its ok line has them
        self.kept = Path(os.environ[KEPT])
        self.root = Path(tempfile.mkdtemp(prefix="lab."))
        self.home, self.work = self.root / "home", self.root / "work"
        for name in ("home", "work", "run", "tmp"):
            (self.root / name).mkdir(mode=0o700)
        self.bin = Path(tempfile.mkdtemp(prefix="lab.", dir="/opt"))  # enable refuses programs below /tmp
        for name in ("vecnet", "vecnet-hub") if bin_dir else ():
            shutil.copy2(Path(bin_dir, name), self.bin)
        (self.bin / "claude").symlink_to(claude)
        (self.bin / "agy").symlink_to(agy)
        (self.bin / "systemctl").write_text(f"#!{sys.executable} -I\n{SYSTEMCTL}")
        (self.bin / "systemctl").chmod(0o755)
        self.sock = Path(tempfile.mkdtemp(prefix="tmux-test.", dir="/tmp"), "sock")
        self._tmux = ("tmux", "-f", "/dev/null", "-S", str(self.sock))
        self.stub = Stub()
        self.tuis = []
        # A server without sessions would exit, and a client that starts at that moment fails.
        self.tmux("start-server", ";", "set-option", "-g", "exit-empty", "off")
        self._seed_claude(self.home / ".claude", self.home / ".claude.json")
        self._seed_agy()

    def __enter__(self):
        return self

    def __exit__(self, kind, error, tb):
        for tui in self.tuis:
            tui.stub.close()
        for pid in self.run(*self._tmux, "list-panes", "-a", "-F", "#{pane_pid}").stdout.split():
            send_signal(int(pid), signal.SIGHUP)
        # The tmux server then ends by itself. It gets no signal: some machines guard tmux servers against them.
        self.run(*self._tmux, "set-option", "-g", "exit-empty", "on")
        for pid_file in (self.root / "run").glob("units/*.pid"):
            self.run("systemctl", "--user", "stop", pid_file.stem)
        self.stub.close()
        problems = self._stop_what_is_left()
        logs = list(self.root.rglob("antigravity-cli/log/*"))
        if not logs and any(tui.program == "agy" for tui in self.tuis):
            problems.append("agy ran and left no log, so nothing shows whether it looked for a real account")
        for log in logs:
            found = [mark for mark in ACCOUNT_MARKS if mark in log.read_text(errors="replace")]
            if found:
                problems.append(f"agy log {log.name} names {' and '.join(found)}: agy looked for a real account")
        for path in (self.sock.parent, self.bin, self.root):
            shutil.rmtree(path)
        if problems and error:
            print("\n".join(problems), file=sys.stderr)
        elif problems:
            raise Fail("; ".join(problems))

    def _stop_what_is_left(self) -> list:
        """Returns what was wrong: the processes that did not end by themselves, and those that nothing ended."""
        def left():
            return {pid: name for pid, name in processes().items() if pid not in self.before}

        def wait(what):
            try:
                wait_until(lambda: not left(), what, STOP_SECONDS)
            except Fail:
                pass
            return left()
        found = wait("the lab's processes to end")
        for pid, name in found.items():
            if not name.startswith("tmux"):
                send_signal(pid, signal.SIGKILL)
        stuck = wait("killed processes to end") if found else {}
        return [f"{what}: {', '.join(sorted(names))}" for what, names in (
            ("still running", found.values()),
            ("could not be ended", [f"{name} ({pid})" for pid, name in stuck.items()])) if names]

    def still_running(self) -> str:
        """The commands of the lab's processes, for a failure."""
        found = []
        for pid, name in sorted(processes().items()):
            if pid in self.before or name.startswith("tmux"):
                continue
            try:
                args = Path(f"/proc/{pid}/cmdline").read_bytes().decode(errors="replace").replace("\0", " ").strip()
            except (FileNotFoundError, ProcessLookupError):
                continue
            found.append(f"{(args or name)[:200]} ({pid})")
        return ", ".join(found) or "nothing"

    def excerpt(self, body) -> str:
        """The end of a request's conversation, for a failure, and the file with all of the request."""
        fd, path = tempfile.mkstemp(prefix="request.", suffix=".json", dir=self.kept)
        with open(fd, "w") as f:
            json.dump(body, f)
        conversation = body.get("messages") or body.get("contents") or body
        return f"all of it is in {path}:\n{json.dumps(conversation)[-EXCERPT:]}"

    # The files a first start would write, with every question answered.

    def _seed_claude(self, config: Path, state: Path) -> None:
        config.mkdir(mode=0o700, exist_ok=True)
        if not (config / "settings.json").exists():
            (config / "settings.json").write_text(json.dumps({
                "theme": "dark", "skipDangerousModePermissionPrompt": True, "promptSuggestionEnabled": False}))
        if not state.exists():
            state.write_text(json.dumps({
                "hasCompletedOnboarding": True, "lastOnboardingVersion": "2.1.318", "autoUpdates": False,
                "bypassPermissionsModeAccepted": True, "customApiKeyResponses": {"approved": [API_KEY[-20:]]},
                "projects": {str(self.work): {"hasTrustDialogAccepted": True}}}))

    def _seed_agy(self) -> None:
        config = self.home / ".gemini/antigravity-cli"
        (config / "cache").mkdir(parents=True)
        (config / "cache/onboarding.json").write_text(json.dumps({
            "consumerOnboardingComplete": True, "enterpriseOnboardingComplete": False, "onboardingComplete": True}))
        (config / "settings.json").write_text(json.dumps({
            "modelProvider": "gemini", "colorScheme": "dark", "trustedWorkspaces": [str(self.work)]}))

    def env(self, **extra: str) -> dict:
        """The complete environment of a process in the lab; nothing is inherited."""
        home = Path(extra.get("HOME", self.home))
        if not home.resolve().is_relative_to(self.root):
            raise ValueError(f"HOME {home} is outside the lab")
        return {
            "HOME": str(home),
            "XDG_CONFIG_HOME": f"{home}/.config",
            "XDG_CACHE_HOME": f"{home}/.cache",
            "XDG_DATA_HOME": f"{home}/.local/share",
            "XDG_STATE_HOME": f"{home}/.local/state",
            "XDG_RUNTIME_DIR": f"{self.root}/run",
            "TMPDIR": f"{self.root}/tmp",
            "PATH": f"{self.bin}:/usr/local/bin:/usr/bin:/bin",
            "TERM": "xterm-256color",
            "LANG": "C.UTF-8",
            "DBUS_SESSION_BUS_ADDRESS": "unix:path=/nonexistent",
            "VECNET_LOCAL_MAINTENANCE": "0",
            "DISABLE_AUTOUPDATER": "1",
            "ANTHROPIC_BASE_URL": self.stub.url,
            "ANTHROPIC_API_KEY": API_KEY,
            "GOOGLE_GEMINI_BASE_URL": self.stub.url,
            "GEMINI_API_KEY": API_KEY,
            **extra,
        }

    def run(self, *argv, **kw) -> subprocess.CompletedProcess:
        if Path(argv[0]).name == "tmux" and argv[1:5] != self._tmux[1:]:
            raise ValueError("tmux must be called with the lab's own socket; use Lab.tmux")
        kw = {"env": self.env(), "cwd": self.work, "stdin": subprocess.DEVNULL, "timeout": 120, **kw}
        # The name is looked up in the lab's PATH, not in that of this process.
        program = shutil.which(argv[0], path=kw["env"]["PATH"]) or argv[0]
        return subprocess.run([program, *argv[1:]], capture_output=True, text=True, **kw)

    def tmux(self, *args) -> str:
        r = self.run(*self._tmux, *args)
        if r.returncode:
            raise Fail(f"tmux {args[0]}: {r.stderr.strip()}")
        return r.stdout

    def vecnet(self, *args: str, code: int = 0) -> str:
        r = self.run("vecnet", *args)
        if r.returncode != code:
            raise Fail(f"vecnet {shlex.join(args)}: exit code {r.returncode}, want {code}: {r.stderr.strip()}")
        return r.stdout

    def claude(self, *args: str, bypass: bool = False, config_dir: str = "", cwd: Path = None, **extra: str) -> "Tui":
        """extra goes into its environment. cwd is below lab.work, which Claude trusts."""
        if config_dir:
            self._seed_claude(Path(config_dir), Path(config_dir, ".claude.json"))
            extra["CLAUDE_CONFIG_DIR"] = config_dir
        # Newer versions start in auto mode, which asks the model instead of the user.
        flags = ["--dangerously-skip-permissions"] if bypass else ["--permission-mode", "default"]
        # Claude's questions have the mark of the input box too.
        return Tui(self, ["claude", *flags, *args],
                   lambda screen: "❯" in screen and "enter to confirm" not in screen.lower(), extra, cwd)

    def agy(self, *args: str, cwd: Path = None, **extra: str) -> "Tui":
        """extra and cwd are as for claude. agy trusts single directories, not what is below one."""
        path = self.home / ".gemini/antigravity-cli/settings.json"
        settings = json.loads(path.read_text())
        if cwd and str(cwd) not in settings["trustedWorkspaces"]:
            settings["trustedWorkspaces"].append(str(cwd))
            path.write_text(json.dumps(settings))
        return Tui(self, ["agy", *args], lambda screen: "for shortcuts" in screen, extra, cwd)


class Tui:
    """One client in a pane on the lab's private tmux socket, with a model stub of its own."""

    def __init__(self, lab, argv, ready, extra, cwd=None):
        self.lab, self.stub, self.program = lab, Stub(), argv[0]
        lab.tuis.append(self)
        env = lab.env(ANTHROPIC_BASE_URL=self.stub.url, GOOGLE_GEMINI_BASE_URL=self.stub.url, **extra)
        # By its id, because the client can open more panes in its session.
        self.pane = lab.tmux("new-session", "-d", "-P", "-F", "#{pane_id}", "-x", "160", "-y", "45", "-c", str(cwd or lab.work),
                             *(word for k, v in env.items() for word in ("-e", f"{k}={v}")),
                             "env", *argv).strip()  # one word alone would go through the user's login shell
        self.wait_until(ready, "the input box", START_SECONDS)

    def alive(self) -> bool:
        return self.pane in self.lab.tmux("list-panes", "-a", "-F", "#{pane_id}").split()

    def pid(self) -> int:
        return int(self.lab.tmux("list-panes", "-t", self.pane, "-f", f"#{{==:#{{pane_id}},{self.pane}}}",
                                 "-F", "#{pane_pid}"))

    def screen(self) -> str:
        return self.lab.tmux("capture-pane", "-p", "-t", self.pane)

    def wait_for(self, s: str, seconds: float = 60) -> None:
        self.wait_until(lambda screen: s in screen, repr(s), seconds)

    def wait_until(self, check, what: str, seconds: float = 60) -> None:
        """Wait until check(screen) is true. The error has the last screen."""
        try:
            wait_until(lambda: check(self.screen()), what, seconds)
        except Fail as e:
            screen = self.screen() if self.alive() else "(the client has ended)"
            raise Fail(f"{e}; the screen shows:\n{screen}") from None

    def keys(self, *keys: str) -> None:
        # tmux takes a ";" at the end of an argument for the end of its command.
        self.lab.tmux("send-keys", "-t", self.pane, *(key[:-1] + "\\;" if key.endswith(";") else key for key in keys))

    def prompt(self, text: str) -> None:
        def typed(screen):
            return screen.count(text[:40]) + screen.count("[Pasted text")  # Claude shows that for a long one
        before = typed(self.screen())
        self.keys("-l", "--", text)
        # Enter in the same burst would count as part of a paste.
        self.wait_until(lambda screen: typed(screen) > before, "the prompt to be typed")
        self.keys("Enter")

    def requests(self) -> list:
        return self.stub.requests()

    def reply_with(self, *parts, to="") -> None:
        self.stub.reply_with(*parts, to=to)


# ----------------------------------------------------------------- scenarios

SCENARIOS = {}


class TimeUp(BaseException):
    """Not an Exception, so that nothing in a scenario takes it for a failure that it expects."""


def scenario(fn=None, *, seconds=SCENARIO_SECONDS, by_name=False, clients=()):
    """Registers fn(lab), whose name starts with the client it is about, if clients does not say it. It fails if it
    takes longer. With by_name it runs only when it is named in full."""
    if fn is None:
        return lambda fn: scenario(fn, seconds=seconds, by_name=by_name, clients=clients)
    SCENARIOS[fn.__name__.replace("_", "-")] = fn
    fn.seconds, fn.by_name = seconds, by_name
    fn.clients = clients or ("agy" if fn.__name__.startswith("agy") else "claude",)
    return fn


def run_scenario(fn, lab):
    def time_up(*_):
        raise TimeUp
    before = signal.signal(signal.SIGALRM, time_up)
    signal.setitimer(signal.ITIMER_REAL, fn.seconds)
    try:
        return fn(lab)
    except TimeUp:
        raise Fail(f"it was not done after {fn.seconds:g} s; still running: {lab.still_running()}") from None
    finally:
        signal.setitimer(signal.ITIMER_REAL, 0)
        signal.signal(signal.SIGALRM, before)


def version(client) -> str:
    """The version of a client program. Call it in the sandbox."""
    with tempfile.TemporaryDirectory() as home:
        said = subprocess.run([client, "--version"], env={"HOME": home, "PATH": "/usr/bin:/bin", "DISABLE_AUTOUPDATER": "1"},
                              cwd=home, stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=VERSION_SECONDS).stdout.split()
    return said[0] if said else "unknown"


def exit_code(results: dict) -> int:
    return 0 if results and all(result.partition(": ")[0] == "ok" for result in results.values()) else 1


def program(name: str, path: str) -> Path:
    found = shutil.which(path or name)
    if not found:
        sys.exit(f"{path or name} was not found; pass --{name} PATH")
    return Path(found).resolve()


def main(argv=None) -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("names", nargs="*", metavar="NAME", help="a scenario or a pattern such as 'claude-*'; default: all")
    ap.add_argument("--bin-dir", default=Path(__file__).resolve().parents[2] / "bin", type=Path,
                    help="holds vecnet and vecnet-hub; default: what `just build` writes")
    ap.add_argument("--claude", action="append", metavar="PATH", help="can be repeated, once for each version")
    ap.add_argument("--agy", default="", metavar="PATH")
    a = ap.parse_args(argv)
    claudes, agy, bin_dir = [program("claude", path) for path in a.claude or [""]], program("agy", a.agy), a.bin_dir.resolve()
    if not (bin_dir / "vecnet").exists() or not (bin_dir / "vecnet-hub").exists():
        ap.error(f"no vecnet and vecnet-hub in {bin_dir}; run `just build` or pass --bin-dir")
    usual = [n for n, fn in SCENARIOS.items() if not getattr(fn, "by_name", False)]
    chosen = [n for n in SCENARIOS if n in a.names or n in usual and any(fnmatch.fnmatch(n, p) for p in a.names or "*")]
    unknown = [pattern for pattern in a.names if pattern not in SCENARIOS and not fnmatch.filter(usual, pattern)]
    if unknown or not chosen:
        ap.error(f"no scenario is called {' or '.join(unknown)}; there are: " + ", ".join(SCENARIOS))
    if not isolated():
        return isolate([sys.argv[0], *a.names, "--bin-dir", bin_dir, *(w for c in claudes for w in ("--claude", c)),
                        "--agy", agy], bin_dir, *claudes, agy).returncode
    results = {}
    for name in chosen:
        clients = SCENARIOS[name].clients
        for claude in claudes if "claude" in clients else claudes[:1]:
            label = f"{name} ({', '.join(clients)})"
            try:
                said = [version(agy if client == "agy" else claude) for client in clients]
                label = f"{name} ({', '.join(map(' '.join, zip(clients, said)))})"
                with Lab(bin_dir, str(claude), str(agy)) as lab:
                    lab.version = said[0]
                    note = "; ".join(filter(None, [run_scenario(SCENARIOS[name], lab), *lab.notes]))
                results[label] = f"ok: {note}" if note else "ok"
            except Unavailable as e:
                results[label] = f"unavailable: {e}"
            except Exception as e:
                traceback.print_exc()
                results[label] = f"failed: {e}"
            result, _, reason = results[label].partition(": ")
            print(f"{result} {label}" + (f": {reason}" if reason else ""), flush=True)
    return exit_code(results)
