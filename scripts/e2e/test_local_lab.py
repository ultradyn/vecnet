#!/usr/bin/env python3
"""Tests of the client lab. They start no AI client, and all but OutsideTests run inside the lab's sandbox."""

import contextlib
import io
import json
import os
import pwd
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
import unittest
import urllib.request
from pathlib import Path
from unittest import mock

import local_lab
from local_lab import Lab, call, text

ENV_KEYS = {
    "HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_RUNTIME_DIR",
    "DBUS_SESSION_BUS_ADDRESS", "VECNET_LOCAL_MAINTENANCE", "DISABLE_AUTOUPDATER", "TMPDIR",
    "PATH", "TERM", "LANG",
    "ANTHROPIC_BASE_URL", "ANTHROPIC_API_KEY", "GOOGLE_GEMINI_BASE_URL", "GEMINI_API_KEY",
}
REAL_HOME = Path(pwd.getpwuid(os.getuid()).pw_dir)


def lab(bin_dir=None):
    return Lab(bin_dir, "/bin/true", "/bin/true")


def script(text) -> Path:
    """An executable in a directory of its own."""
    path = Path(tempfile.mkdtemp(), "script")
    path.write_text(text)
    path.chmod(0o755)
    return path


# Shows what it is given. A client that is "asking" shows a question first, and one that
# is "pasting" stands for a long text with a mark.
FAKE_CLIENT = rf"""#!{sys.executable} -I
import os, sys, tty
tty.setraw(0)
def show(s): os.write(1, s.replace("\n", "\r\n").encode())
if "asking" in sys.argv:
    show("Trust this folder?\n❯ No, exit\nEnter to confirm\n")
    os.read(0, 1)
    show("\033[2J")
show(sys.argv[0].split("/")[-1] + " for shortcuts\n❯ ")
while key := os.read(0, 65536).decode():
    show("[Pasted text #1]" if len(key) > 800 else key.replace("\r", "\nENTER\n"))
"""


def fake_binaries(root=None):
    """A build directory in a worktree, with a hub that runs until it is stopped. Without root it is in a directory
    of its own, which goes away with the sandbox."""
    bin_dir = Path(root or tempfile.mkdtemp()) / ".worktrees/lane/bin"
    bin_dir.mkdir(parents=True)
    for name, script in (("vecnet", 'echo "vecnet $*"; exit "${1:-0}"'), ("vecnet-hub", "exec sleep 600")):
        (bin_dir / name).write_text(f"#!/bin/sh\n{script}\n")
        (bin_dir / name).chmod(0o755)
    return bin_dir


@unittest.skipIf(local_lab.isolated(), "ran before the sandbox was started")
class OutsideTests(unittest.TestCase):
    def test_reaches_no_socket_outside(self):
        with tempfile.TemporaryDirectory(dir="/var/tmp") as outside, tempfile.TemporaryDirectory() as scripts, \
                socket.socket(socket.AF_UNIX) as listener:
            path, probe = Path(outside, "sock"), Path(scripts, "probe.py")
            listener.bind(str(path))
            listener.listen()
            probe.write_text("import socket, sys\nsocket.socket(socket.AF_UNIX).connect(sys.argv[1])\n")

            def connect(*read_only):
                return local_lab.isolate([probe, path], *read_only, capture_output=True, text=True)
            named = connect(outside)  # a read-only mount does not stop a connect
            self.assertEqual(named.returncode, 0, named.stderr)
            self.assertIn("FileNotFoundError", connect().stderr)

    def test_never_starts_itself_again(self):
        with tempfile.TemporaryDirectory() as scripts:
            probe = Path(scripts, "probe.py")
            shutil.copy(local_lab.__file__, scripts)
            # As on a machine whose kernel adds a network to each namespace.
            probe.write_text("import sys, local_lab\n"
                             "local_lab.socket.if_nameindex = lambda: [(1, 'lo'), (2, 'sit0')]\n"
                             "print('started', flush=True)\n"
                             "sys.exit(local_lab.isolate([__file__]).returncode)\n")
            r = local_lab.isolate([probe], capture_output=True, text=True, timeout=60)
            self.assertEqual((r.returncode, r.stdout), (1, "started\n"), r.stderr)
            self.assertIn("there are networks besides lo: lo, sit0", r.stderr)

    def test_a_stopped_run_leaves_nothing(self):
        with tempfile.TemporaryDirectory() as scripts:
            probe, outer = Path(scripts, "probe.py"), Path(scripts, "outer.py")
            shutil.copy(local_lab.__file__, scripts)
            probe.write_text("import os, time\nprint(os.getcwd(), flush=True)\ntime.sleep(600)\n")
            outer.write_text(f"import local_lab\nlocal_lab.isolate([{str(probe)!r}])\n")
            run = subprocess.Popen([sys.executable, outer], stdout=subprocess.PIPE, text=True)
            root = run.stdout.readline().strip()
            self.assertTrue(Path(root).is_dir(), root)
            run.send_signal(signal.SIGTERM)
            self.assertEqual(run.wait(30), 128 + signal.SIGTERM)
            run.stdout.close()
            self.assertFalse(Path(root).exists())

    def run_script(self, scenario, *argv):
        """A script with this one scenario, started as a person starts it."""
        with tempfile.TemporaryDirectory(dir="/var/tmp") as scripts, tempfile.TemporaryDirectory() as build:
            probe = Path(scripts, "probe.py")
            shutil.copy(local_lab.__file__, scripts)
            probe.write_text(f"import sys\nfrom local_lab import Fail, main, scenario\n{scenario}\nsys.exit(main())\n")
            return subprocess.run([sys.executable, probe, *argv, "--bin-dir", fake_binaries(build), "--claude", "/bin/true",
                                   "--agy", "/bin/true"], capture_output=True, text=True, timeout=120)

    def test_what_a_failure_keeps_outlives_the_sandbox(self):
        r = self.run_script("@scenario\ndef claude_x(lab):\n    raise Fail(lab.excerpt({'first': 'x' * 5000, 'last': 'END'}))")
        self.assertEqual(r.returncode, 1, r.stderr)
        shown = r.stdout.partition("failed claude-x (claude true): ")[2]
        path = Path(shown.partition("all of it is in ")[2].partition(":\n")[0])
        self.assertRegex(str(path), r"^/tmp/vecnet-lab-failed\.\w{8}/request\.\w{8}\.json$")
        try:
            self.assertEqual(json.loads(path.read_text()), {"first": "x" * 5000, "last": "END"})
        finally:
            shutil.rmtree(path.parent)
        self.assertIn('"END"', shown)
        self.assertLess(len(shown), 2200)

    def test_a_run_without_failures_keeps_nothing(self):
        before = set(Path("/tmp").glob("vecnet-lab-failed.*"))
        r = self.run_script("@scenario\ndef claude_x(lab):\n    print('kept in', lab.kept)")
        self.assertEqual(r.returncode, 0, r.stderr)
        kept = Path(r.stdout.partition("kept in ")[2].partition("\n")[0])
        self.assertRegex(str(kept), r"^/tmp/vecnet-lab-failed\.\w{8}$")
        self.assertFalse(kept in before or kept.exists())

    def test_a_python_outside_usr(self):
        with tempfile.TemporaryDirectory(dir="/var/tmp") as env, tempfile.TemporaryDirectory() as scripts:
            subprocess.run([sys.executable, "-m", "venv", "--without-pip", env], check=True)
            probe, outer = Path(scripts, "probe.py"), Path(scripts, "outer.py")
            shutil.copy(local_lab.__file__, scripts)
            probe.write_text("import sys\nprint(sys.prefix)\n")
            outer.write_text(f"import local_lab\nlocal_lab.isolate([{str(probe)!r}])\n")
            r = subprocess.run([Path(env, "bin/python"), outer], capture_output=True, text=True, timeout=60)
            self.assertEqual(r.stdout, env + "\n", r.stderr)


class EnvTests(unittest.TestCase):
    def test_nothing_is_inherited(self):
        outside = {"VECNET_PROFILE": "p", "CLAUDE_CODE_SESSION_ID": "s", "DBUS_SESSION_BUS_ADDRESS": "unix:path=/bus"}
        with mock.patch.dict(os.environ, outside), lab() as l:
            env = l.env()
            self.assertEqual(set(env), ENV_KEYS)
            self.assertEqual(env["DBUS_SESSION_BUS_ADDRESS"], "unix:path=/nonexistent")
            self.assertEqual((env["VECNET_LOCAL_MAINTENANCE"], env["DISABLE_AUTOUPDATER"]), ("0", "1"))
            self.assertEqual(env["XDG_CONFIG_HOME"], env["HOME"] + "/.config")
            for key in ("HOME", "XDG_RUNTIME_DIR", "TMPDIR"):
                self.assertTrue(Path(env[key]).is_dir() and Path(env[key]).is_relative_to(l.root), key)
            self.assertEqual(set(l.env(VECNET_LOCAL="0")), ENV_KEYS | {"VECNET_LOCAL"})
            seen = l.run("env").stdout
            self.assertEqual({line.split("=")[0] for line in seen.splitlines()}, ENV_KEYS)

    def test_has_a_umask_of_its_own(self):
        before = os.umask(0o002)
        try:
            with lab() as l:
                self.assertEqual(l.run("sh", "-c", "umask").stdout, "0022\n")
        finally:
            os.umask(before)

    def test_refuses_a_home_outside_the_lab(self):
        with lab() as l:
            link = l.root / "link"
            link.symlink_to(REAL_HOME)
            for home in (REAL_HOME, link, "/"):
                with self.subTest(home=home), self.assertRaisesRegex(ValueError, "outside the lab"):
                    l.env(HOME=str(home))
            other = l.root / "other"
            self.assertEqual(l.env(HOME=str(other))["XDG_DATA_HOME"], f"{other}/.local/share")


class SandboxTests(unittest.TestCase):
    def test_refused_outside_the_sandbox(self):
        with mock.patch.object(local_lab, "isolated", return_value=False), \
                self.assertRaisesRegex(RuntimeError, "sandbox"):
            lab()

    def test_binaries_are_copied_to_a_lasting_path(self):
        with lab(fake_binaries()) as l:
            for name in ("vecnet", "vecnet-hub"):
                path = Path(shutil.which(name, path=l.env()["PATH"])).resolve()
                self.assertFalse(path.is_relative_to("/tmp"))  # `vecnet local enable` refuses such a program
                self.assertNotIn(".worktrees", path.parts)
            self.assertEqual(l.vecnet("0", "x"), "vecnet 0 x\n")
            self.assertEqual(l.vecnet("2", code=2), "vecnet 2\n")
            with self.assertRaisesRegex(local_lab.Fail, "exit code 2, want 0"):
                l.vecnet("2")
        self.assertFalse(l.bin.exists())

    def test_shares_no_memory_with_the_user(self):
        for kind in ("shm", "sem", "msg"):
            self.assertEqual(len(Path("/proc/sysvipc", kind).read_text().splitlines()), 1, kind)  # the heading

    def test_sees_no_other_process(self):
        with lab() as l:
            seen = l.run("ps", "-e", "-o", "comm=").stdout.splitlines()
            this = Path("/proc/self/comm").read_text().strip()
            self.assertEqual(sorted(seen), sorted(["bwrap", this, "ps", "tmux: server"]))

    def test_reaches_nothing_of_the_user(self):
        self.assertEqual([name for _, name in socket.if_nameindex()], ["lo"])
        self.assertEqual(os.listdir("/run"), [])
        self.assertLessEqual(set(os.listdir("/")), {
            "usr", "etc", "bin", "sbin", "lib", "lib64", "dev", "proc", "run", "tmp", "opt",
            REAL_HOME.parts[1], Path(__file__).resolve().parts[1]})
        for name in (".claude", ".claude.json", ".gemini", ".ssh", ".config", ".local/share/vecnet"):
            self.assertFalse((REAL_HOME / name).exists(), name)
        with self.assertRaises(OSError):
            open("/dev/tty")  # agy draws there, whatever its stdin and stdout are
        with self.assertRaises(OSError):
            Path(local_lab.__file__).with_name("written-from-the-lab").write_text("")

    def test_tmux_needs_the_labs_socket(self):
        with lab() as l:
            for argv in (["tmux", "list-sessions"], ["/usr/bin/tmux", "-L", "x", "list-sessions"],
                         ["tmux", "-f", "/dev/null", "-S", "/tmp/other/sock", "list-sessions"]):
                with self.subTest(argv=argv), self.assertRaisesRegex(ValueError, "socket"):
                    l.run(*argv)
            self.assertRegex(str(l.sock), r"^/tmp/tmux-test\.\w{8}/sock$")
            for _ in range(20):  # one session ends while the next one starts
                l.tmux("new-session", "-d", "true")
            l.tmux("new-session", "-d", "-s", "last", "sleep", "600")  # leaving the lab ends it
            self.assertIn("last: 1 windows", l.tmux("list-sessions"))


class TuiTests(unittest.TestCase):
    def test_a_question_is_not_the_input_box(self):
        with Lab(None, script(FAKE_CLIENT), "/bin/true") as l, mock.patch.object(local_lab, "START_SECONDS", 1):
            with self.assertRaisesRegex(local_lab.Fail, "(?s)the input box.*Trust this folder"):
                l.claude("asking")
            l.claude()

    def test_types_what_it_is_given(self):
        with Lab(None, script(FAKE_CLIENT), "/bin/true") as l:
            tui = l.claude()
            for prompt, shown in (("ends with;", "ends with;"), ("a;b", "a;b"), (";", ";"),
                                  ("x" * 2000, "[Pasted text #1]")):
                tui.prompt(prompt)
                tui.wait_for(f"{shown}\nENTER")
            with self.assertRaisesRegex(local_lab.Fail, "(?s)to be typed.*for shortcuts"), \
                    mock.patch.object(tui, "keys"), \
                    mock.patch.object(local_lab, "wait_until", lambda *a, wait=local_lab.wait_until: wait(*a[:2], 1)):
                tui.prompt("lost")

    def test_a_second_pane_is_not_the_client(self):
        with Lab(None, script(FAKE_CLIENT), "/bin/true") as l:
            tui = l.claude()
            pid = tui.pid()
            l.tmux("split-window", "-t", tui.pane, "sleep", "600")  # as Claude does for a teammate
            self.assertEqual(tui.pid(), pid)
            tui.prompt("typed")
            tui.wait_for("typed\nENTER")
            self.assertTrue(tui.alive())
            os.kill(pid, signal.SIGKILL)
            local_lab.wait_until(lambda: not tui.alive(), "the client to end")
            for use in (tui.screen, tui.pid, lambda: tui.keys("x")):
                with self.assertRaisesRegex(local_lab.Fail, "can't find"):
                    use()

    def test_claude_asks_unless_it_is_told_not_to(self):
        with Lab(None, script(FAKE_CLIENT), "/bin/true") as l:
            for bypass, flags in ((False, b"--permission-mode\0default"), (True, b"--dangerously-skip-permissions")):
                tui = l.claude("--resume", "x", bypass=bypass, VECNET_LOCAL="0")
                self.assertTrue(Path(f"/proc/{tui.pid()}/cmdline").read_bytes().endswith(flags + b"\0--resume\0x\0"))
                self.assertIn(b"\0VECNET_LOCAL=0\0", Path(f"/proc/{tui.pid()}/environ").read_bytes())

    def test_a_client_in_another_directory(self):
        with Lab(None, script(FAKE_CLIENT), script(FAKE_CLIENT)) as l:
            other = l.work / "other"
            other.mkdir()
            for client in l.claude, l.agy:
                for cwd, want in ((None, l.work), (other, other)):
                    tui = client(cwd=cwd, VECNET_PROFILE="x")
                    self.assertEqual(os.readlink(f"/proc/{tui.pid()}/cwd"), str(want))
                    self.assertIn(b"\0VECNET_PROFILE=x\0", Path(f"/proc/{tui.pid()}/environ").read_bytes())
            settings = json.loads((l.home / ".gemini/antigravity-cli/settings.json").read_text())
            self.assertEqual(settings["trustedWorkspaces"], [str(l.work), str(other)])
            # The lab would miss the log that a real agy leaves.
            l.tuis = [tui for tui in l.tuis if tui.program != "agy"]


class LeavingTests(unittest.TestCase):
    def test_fails_when_agy_left_no_log(self):
        with self.assertRaisesRegex(local_lab.Fail, "agy ran and left no log"):
            with Lab(None, "/bin/true", script(FAKE_CLIENT)) as l:
                l.agy()
        with Lab(None, "/bin/true", script(FAKE_CLIENT)) as l:
            l.agy()
            log = Path(l.env()["HOME"], ".gemini/antigravity-cli/log/cli.log")
            log.parent.mkdir(parents=True)
            log.write_text("start\n")

    def test_fails_when_agy_looked_for_an_account(self):
        for line in ("no keyring found", "POST https://cloudcode-pa.googleapis.com/v1"):
            with self.subTest(line=line), self.assertRaisesRegex(local_lab.Fail, "agy log"):
                with lab() as l:
                    log = Path(l.env()["HOME"], ".gemini/antigravity-cli/log/cli.log")
                    log.parent.mkdir(parents=True)
                    log.write_text(f"start\n{line}\n")

    def test_fails_when_a_process_is_left(self):
        with mock.patch.object(local_lab, "STOP_SECONDS", 1), \
                self.assertRaisesRegex(local_lab.Fail, "still running: sleep"):
            with lab() as l:
                l.run("sh", "-c", "setsid sleep 600 >/dev/null 2>&1 &")
        with lab() as l:  # it was killed, so the next lab starts clean
            self.assertNotIn("sleep", l.run("ps", "-e", "-o", "comm=").stdout)

    def test_names_what_it_could_not_end(self):
        with mock.patch.object(local_lab, "STOP_SECONDS", 1), mock.patch.object(local_lab, "send_signal"), \
                self.assertRaises(local_lab.Fail) as end:
            with lab() as l:
                l.run("sh", "-c", "setsid sleep 600 >/dev/null 2>&1 & echo $! >pid")
                pid = int((l.work / "pid").read_text())
        os.kill(pid, signal.SIGKILL)
        self.assertEqual(str(end.exception), f"still running: sleep; could not be ended: sleep ({pid})")
        self.assertFalse(l.root.exists())

    def test_keeps_the_first_error(self):
        with mock.patch.object(local_lab, "STOP_SECONDS", 1), contextlib.redirect_stderr(io.StringIO()) as err, \
                self.assertRaisesRegex(KeyError, "first"):
            with lab() as l:
                l.run("sh", "-c", "setsid sleep 600 >/dev/null 2>&1 &")
                raise KeyError("first")
        self.assertIn("still running: sleep", err.getvalue())


class SystemctlTests(unittest.TestCase):
    def test_starts_and_stops_the_unit(self):
        with lab(fake_binaries()) as l:
            unit = Path(l.env()["XDG_CONFIG_HOME"], "systemd/user/vecnet-local.service")
            unit.parent.mkdir(parents=True)
            unit.write_text(f'[Service]\nEnvironment="A=100%% \\"b\\""\nExecStart="{l.bin}/vecnet-hub" --local\n')

            def ctl(*args):
                return l.run("systemctl", "--user", *args)

            def main_pid():
                return int(ctl("show", "--property=MainPID", "--", unit.name).stdout.strip().removeprefix("MainPID="))

            self.assertEqual(ctl("daemon-reload").returncode, 0)
            self.assertEqual((ctl("is-active", unit.name).returncode, main_pid()), (3, 0))
            self.assertEqual(ctl("restart", unit.name).returncode, 0)
            first = main_pid()
            self.assertIn(b'A=100% "b"\0', Path(f"/proc/{first}/environ").read_bytes())
            self.assertEqual(ctl("is-active", unit.name).stdout, "active\n")
            ctl("restart", unit.name)
            self.assertNotIn(main_pid(), (0, first))
            self.assertFalse(Path(f"/proc/{first}").exists())
            ctl("disable", "--now", unit.name)
            self.assertEqual(main_pid(), 0)
            self.assertNotEqual(ctl("start", "other.service").returncode, 0)
            self.assertNotEqual(ctl("mask", unit.name).returncode, 0)
            self.assertEqual(ctl("start", unit.name).returncode, 0)  # leaving the lab stops it


class StubTests(unittest.TestCase):
    def post(self, base, path, **body):
        req = urllib.request.Request(base + path, json.dumps(body).encode(), {"Content-Type": "application/json"})
        with urllib.request.urlopen(req, timeout=30) as r:
            return r.read().decode()

    def test_replies_in_order_to_requests_with_tools(self):
        with lab() as l:
            claude, agy = l.env()["ANTHROPIC_BASE_URL"], l.env()["GOOGLE_GEMINI_BASE_URL"]
            gemini = "/v1beta/models/m:streamGenerateContent?alt=sse"
            l.stub.reply_with(call("Bash", command="true"), text("second"), text("third"))
            self.assertNotIn("Bash", self.post(claude, "/v1/messages", messages=[]))  # a side request, such as a title
            first = self.post(claude, "/v1/messages", tools=[{}], stream=True)
            self.assertIn('"name": "Bash"', first)
            self.assertIn(r'{\"command\": \"true\"}', first)
            second = json.loads(self.post(claude, "/v1/messages", tools=[{}]))
            self.assertEqual((second["content"][0]["text"], second["stop_reason"]), ("second", "end_turn"))
            self.assertIn("third", self.post(agy, gemini, tools=[{}]))
            self.assertIn('"ok"', self.post(claude, "/v1/messages", tools=[{}]))  # nothing scripted is left
            seen = l.stub.requests()
            self.assertEqual([r["path"] for r in seen], ["/v1/messages"] * 3 + [gemini, "/v1/messages"])
            self.assertEqual(seen[1]["body"], {"tools": [{}], "stream": True})
            self.assertLessEqual(seen[0]["t"], seen[4]["t"])

    def test_a_reply_that_is_a_function(self):
        with lab() as l:
            for path in "/v1/messages", "/v1beta/models/m:streamGenerateContent":
                gate = l.root / path.rpartition("/")[2]
                def when_ready(body):
                    local_lab.wait_until(gate.exists, "the gate")
                    return text(f"after {body['said']}")
                l.stub.reply_with(when_ready)
                threading.Timer(0.5, gate.touch).start()
                start = time.monotonic()
                self.assertIn("after hello", self.post(l.stub.url, path, tools=[{}], said="hello"))
                self.assertGreater(time.monotonic() - start, 0.4)

    def test_an_argument_can_be_called_name(self):
        self.assertEqual(call("Agent", name="mate"), {"name": "Agent", "args": {"name": "mate"}})

    def test_a_conversation_with_replies_of_its_own(self):
        def claude(*said):
            return self.post(l.env()["ANTHROPIC_BASE_URL"], "/v1/messages", tools=[{}],
                             messages=[{"role": "user", "content": s} for s in said])
        with lab() as l:
            l.stub.reply_with(text("root one"), text("root two"))
            l.stub.reply_with(text("sub one"), to="SUBAGENT")
            self.assertIn("root one", claude("hello"))
            self.assertIn("sub one", claude("You are SUBAGENT 1"))
            self.assertIn('"ok"', claude("You are SUBAGENT 1", "sub one"))  # never one of the root's
            self.assertIn("root two", claude("hello", "I started SUBAGENT 1"))
            l.stub.reply_with(text("agy's"), to="SUBAGENT")
            self.assertIn("agy's", self.post(l.env()["GOOGLE_GEMINI_BASE_URL"], "/v1beta/models/m:streamGenerateContent",
                                             tools=[{}], contents=[{"parts": [{"text": "SUBAGENT"}]}]))

    def test_a_token_count_takes_no_reply(self):
        with lab() as l:
            claude = l.env()["ANTHROPIC_BASE_URL"]
            l.stub.reply_with(text("scripted"))
            count = self.post(claude, "/v1/messages/count_tokens?beta=true", messages=[], tools=[{}])
            self.assertEqual(json.loads(count), {"input_tokens": 1})
            self.assertIn("scripted", self.post(claude, "/v1/messages?beta=true", tools=[{}]))
            self.assertEqual([r["path"] for r in l.stub.requests()], ["/v1/messages?beta=true"])


class MainTests(unittest.TestCase):
    def test_exit_code(self):
        self.assertEqual(local_lab.exit_code({"a": "ok", "b": "ok: with a note"}), 0)
        for results in ({"a": "ok", "b": "unavailable"}, {"a": "unavailable: no sign-in"}, {"a": "failed: x"}, {}):
            self.assertEqual(local_lab.exit_code(results), 1, results)

    def run_main(self, *argv, **scenarios):
        """Returns the exit code of main and what it printed."""
        with mock.patch.dict(local_lab.SCENARIOS, clear=True), contextlib.redirect_stdout(io.StringIO()) as out, \
                contextlib.redirect_stderr(io.StringIO()):
            for name, (fn, how) in scenarios.items():
                fn.__name__ = name
                local_lab.scenario(**how)(fn) if how else local_lab.scenario(fn)
            return local_lab.main([*argv, "--bin-dir", str(fake_binaries())]), out.getvalue()

    def test_runs_the_named_scenarios(self):
        ran = []

        def claude_idle(l):
            ran.append(l.root)

        def claude_background(l):
            ran.append(l.root)
            raise local_lab.Unavailable("no sign-in")

        def agy_idle(l):
            raise AssertionError("not asked for")

        claude = script("#!/bin/sh\necho '2.1.9 (Claude Code)'\n")
        code, out = self.run_main("claude-*", "--claude", str(claude), "--agy", "/bin/true", claude_idle=(claude_idle, {}),
                                  claude_background=(claude_background, {}), agy_idle=(agy_idle, {}))
        self.assertEqual((code, out), (1, "ok claude-idle (claude 2.1.9)\n"
                                          "unavailable claude-background (claude 2.1.9): no sign-in\n"))
        self.assertEqual(len(set(ran)), 2)

    def test_a_scenario_can_say_what_it_saw(self):
        code, out = self.run_main("--claude", "/bin/true", "--agy", "/bin/true", claude_idle=(lambda l: "one: two", {}))
        self.assertEqual((code, out), (0, "ok claude-idle (claude true): one: two\n"))

        def claude_idle(l):
            l.notes.append("late")
            return "one"
        for fn, said in (claude_idle, "one; late"), (lambda l: l.notes.append("late"), "late"):
            code, out = self.run_main("--claude", "/bin/true", "--agy", "/bin/true", claude_idle=(fn, {}))
            self.assertEqual((code, out), (0, f"ok claude-idle (claude true): {said}\n"))

    def test_a_measurement_runs_only_by_its_name(self):
        argv = ("--claude", "/bin/true", "--agy", "/bin/true")
        both = {"claude_idle": (lambda l: None, {}), "claude_time": (lambda l: None, {"by_name": True})}
        for names, ran in (((), ["claude-idle"]), (("claude-*",), ["claude-idle"]), (("claude-time",), ["claude-time"])):
            code, out = self.run_main(*names, *argv, **both)
            self.assertEqual((code, [line.split()[1] for line in out.splitlines()]), (0, ran), names)

    def test_a_client_without_a_version_fails_its_scenario_only(self):
        broken, client = script("#!/bin/sh\nexec sleep 60\n"), script("#!/bin/sh\necho 2.1.9\n")
        seen = []
        with mock.patch.object(local_lab, "VERSION_SECONDS", 0.5):
            code, out = self.run_main("--claude", str(broken), "--claude", str(client), "--agy", "/bin/true",
                                      claude_idle=(lambda l: seen.append(l.version), {}))
        self.assertEqual(code, 1)
        self.assertRegex(out, r"^failed claude-idle \(claude\): .*timed out after 0.5 seconds\nok claude-idle \(claude 2.1.9\)\n$")
        self.assertEqual(seen, ["2.1.9"])

    def test_runs_each_version_of_claude(self):
        clients = [script(f"#!/bin/sh\necho {version}\n") for version in ("2.1.9", "2.1.10", "1.6.4")]
        code, out = self.run_main("--claude", str(clients[0]), "--claude", str(clients[1]), "--agy", str(clients[2]),
                                  claude_idle=(lambda l: None, {}), agy_idle=(lambda l: None, {}))
        self.assertEqual((code, out), (0, "ok claude-idle (claude 2.1.9)\nok claude-idle (claude 2.1.10)\n"
                                          "ok agy-idle (agy 1.6.4)\n"))

    def test_a_scenario_of_two_clients(self):
        clients, seen = [script(f"#!/bin/sh\necho {version}\n") for version in ("2.1.9", "2.1.10", "1.6.4")], []
        code, out = self.run_main("--claude", str(clients[0]), "--claude", str(clients[1]), "--agy", str(clients[2]),
                                  agy_to_claude=(lambda l: seen.append(l.version), {"clients": ("agy", "claude")}))
        self.assertEqual((code, out), (0, "ok agy-to-claude (agy 1.6.4, claude 2.1.9)\n"
                                          "ok agy-to-claude (agy 1.6.4, claude 2.1.10)\n"))
        self.assertEqual(seen, ["1.6.4", "1.6.4"])

    def test_a_scenario_has_a_time_limit(self):
        def slow(l):
            l.tmux("new-session", "-d", "sh", "-c", "sleep 600; echo end")
            try:
                time.sleep(60)
            except local_lab.Fail:
                pass  # as a scenario does for what may fail

        start = time.monotonic()
        silent = script("#!/bin/sh\n")
        code, out = self.run_main("--claude", str(silent), "--agy", "/bin/true", slow=(slow, {"seconds": 0.5}),
                                  next=(lambda l: time.sleep(1), {}))
        self.assertEqual(code, 1)
        self.assertRegex(out, r"^failed slow \(claude unknown\): it was not done after 0.5 s; still running: "
                              r"sh -c sleep 600; echo end \(\d+\), sleep 600 \(\d+\)\nok next \(claude unknown\)\n$")
        self.assertLess(time.monotonic() - start, 30)

    def test_refuses_a_name_that_matches_nothing(self):
        argv = ["claude-idle", "claude-bsuy", "--bin-dir", str(fake_binaries()), "--claude", "/bin/true", "--agy", "/bin/true"]
        with mock.patch.dict(local_lab.SCENARIOS, {"claude-idle": lambda l: self.fail("ran")}, clear=True), \
                contextlib.redirect_stderr(io.StringIO()) as err, self.assertRaises(SystemExit) as end:
            local_lab.main(argv)
        self.assertEqual(end.exception.code, 2)
        self.assertIn("no scenario is called claude-bsuy; there are: claude-idle", err.getvalue())


if __name__ == "__main__":
    if not local_lab.isolated():
        outside = unittest.TextTestRunner().run(unittest.defaultTestLoader.loadTestsFromTestCase(OutsideTests))
        inside = local_lab.isolate([__file__, *sys.argv[1:]])  # it ends if the sandbox does not hold
        sys.exit(inside.returncode or not outside.wasSuccessful())
    unittest.main()
