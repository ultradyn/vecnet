import contextlib
import importlib.util
import io
import json
import os
import pwd
import re
import secrets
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
import warnings
from pathlib import Path
from unittest import mock

spec = importlib.util.spec_from_file_location('harness', Path(__file__).with_name('claude-delivery-e2e.py'))
harness = importlib.util.module_from_spec(spec)
spec.loader.exec_module(harness)


class ProofTests(unittest.TestCase):
    def test_lifecycle_requires_order_and_exact_delivery(self):
        admission = dict(msg='claude_delivery_scope_admitted', scope='scope', generation='gen')
        reserved, attempting, disposition = [
            dict(msg='claude_delivery_' + event, scope='scope', deliveryId='dly_1')
            for event in ('claim_reserved', 'claim_attempting', 'disposition')
        ]
        self.assertEqual(harness.ordered_lifecycle([admission, reserved, attempting, disposition],
                                                   'scope', 'gen', 'dly_1'),
                         [admission, reserved, attempting, disposition])
        for events in ([admission, attempting, reserved, disposition],
                       [admission, reserved, dict(attempting, deliveryId='dly_10'), disposition],
                       [dict(admission, generation='old'), reserved, attempting, disposition],
                       [admission, reserved, attempting, disposition, attempting]):
            with self.assertRaises(harness.Fail):
                harness.ordered_lifecycle(events, 'scope', 'gen', 'dly_1')

    def test_transcript_requires_one_enqueue_and_one_successful_pair(self):
        msg, cmd, marker = 'msg_1', '/lab/vec.sh inbox --json --limit 8', 'WAKE-E2E-test'
        body = f'Vecnet message available.\nFind {msg} in thread thr_1'
        enqueue = dict(type='queue-operation', operation='enqueue', content=body)
        peer = dict(type='user', origin=dict(kind='peer', body=body))
        call = dict(type='assistant', message=dict(content=[dict(type='tool_use', name='Bash',
                    id='toolu_1', input=dict(command=cmd))]))
        data = {'events': [{'data': {'message': {'message_id': msg, 'content': {'text': marker}}}}]}
        result = dict(type='user', message=dict(content=[dict(type='tool_result',
                      tool_use_id='toolu_1', content=json.dumps(data), is_error=False)]))
        rows = [enqueue, peer, call, result]
        self.assertEqual(harness.transcript_proof(rows, msg, cmd, marker)[1], 'toolu_1')
        mismatched = dict(type='user', message=dict(content=[dict(result['message']['content'][0],
                                                                  tool_use_id='toolu_other')]))
        for bad in ([enqueue, enqueue, peer, call, result], [*rows, call], [*rows, result],
                    [enqueue, peer, call, mismatched], [enqueue, peer, result, call]):
            with self.assertRaises(harness.Fail):
                harness.transcript_proof(bad, msg, cmd, marker)

        second_call = dict(type='assistant', message=dict(content=[dict(type='tool_use', name='Bash',
                           id='toolu_2', input=dict(command=cmd + ' '))]))
        second_result = result['message']['content'][0] | {'tool_use_id': 'toolu_2'}
        for content in (second_result['content'], second_result['content'].replace(marker, 'other text'),
                        [{'type': 'text', 'text': second_result['content']}],
                        'tool warning\n' + second_result['content']):
            with self.subTest(content=content), self.assertRaisesRegex(harness.Fail, 'successful fetch'):
                harness.transcript_proof([*rows, second_call, dict(type='user', message=dict(content=[
                    second_result | {'content': content}]))], msg, cmd, marker)
        for block in (second_result | {'is_error': True},
                      second_result | {'content': json.dumps(data).replace('msg_1', 'msg_10')},
                      second_result | {'content': 'not inbox JSON'}):
            self.assertEqual(harness.transcript_proof([*rows, second_call,
                dict(type='user', message=dict(content=[block]))], msg, cmd, marker)[0], rows)

    def test_control_pointer_in_early_frame_fails_even_without_body(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / 'frame-0000.txt').write_text('Vecnet message available.\nFind msg_1 in thread thr_1')
            (root / 'frame-0001.txt').write_text('No pointer on screen now')
            with self.assertRaisesRegex(harness.Fail, 'frame-0000'):
                harness.verify_control_frames(sorted(root.glob('*.txt')), 'msg_1', 'HOLD-E2E-test')
            harness.verify_control_frames(sorted(root.glob('*.txt')), 'msg_10', 'HOLD-E2E-test')

    def test_default_disposes_raw_material_but_keeps_evidence(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for name in ('evidence', 'frames', 'hub', 'home', 'logs'):
                (root / name).mkdir()
            (root / 'ca.key').write_text('private')
            self.assertEqual(harness.dispose_run(root, keep_evidence=False), 'disposed')
            self.assertEqual({p.name for p in root.iterdir()}, {'evidence', 'frames'})
            (root / 'logs').mkdir()
            self.assertEqual(harness.dispose_run(root, keep_evidence=True), 'retained privately')
            self.assertTrue((root / 'logs').is_dir())

    def test_what_is_written_meanwhile_is_not_reported_as_disposed(self):
        with tempfile.TemporaryDirectory() as tmp:
            root, remove = Path(tmp), shutil.rmtree
            (root / 'logs').mkdir()

            def rmtree(path):
                remove(path)
                (root / 'ca.key').write_text('private')
            with mock.patch.object(harness.shutil, 'rmtree', rmtree), self.assertRaisesRegex(harness.Fail, 'ca.key'):
                harness.dispose_run(root, keep_evidence=False)


class CommandTests(unittest.TestCase):
    def test_output_and_failure(self):
        self.assertEqual(harness.must('echo out; echo err >&2', 'it'), 'out\nerr\n')
        with self.assertRaisesRegex(harness.Fail, r'it failed \(rc=3\): why'):
            harness.must('echo why; exit 3', 'it')

    def test_an_interrupted_command_ends_with_all_it_started(self):
        class Stop(BaseException):
            pass

        def stop(*_):
            raise Stop
        self.addCleanup(signal.signal, signal.SIGUSR1, signal.signal(signal.SIGUSR1, stop))
        with tempfile.TemporaryDirectory() as tmp:
            started, go_on, late = (Path(tmp) / name for name in ('started', 'go-on', 'late'))

            def interrupt():
                harness.wait_until(started.exists, 'the command', timeout=30, interval=0.05)
                os.kill(os.getpid(), signal.SIGUSR1)
            thread = threading.Thread(target=interrupt)
            thread.start()
            with self.assertRaises(Stop):
                harness.must(f'(echo > {started}; for i in $(seq 100); do [ -e {go_on} ] || sleep 0.1; done; echo > {late}); true', 'it')
            thread.join()
            go_on.touch()
            time.sleep(0.5)
            self.assertFalse(late.exists())


class ProvisionFreeTests(unittest.TestCase):
    def test_meta_lists_no_provisions(self):
        meta = harness.run_meta('n', 'vecnet-test-n', 'c', '2.1.322', 'now')
        self.assertEqual(meta['provisions'], [])
        self.assertEqual(meta['canary_opt_in'], 'vecnet --net claude-rx claude canary enable')
        self.assertNotIn('claude_code_version_provision', meta)
        launch = harness.claude_launch_env('/h', '/c', '/s', '/r', '/cfg')
        self.assertFalse(any(e.startswith('CLAUDE_CODE_VERSION=') for e in launch))
        for kwargs in ({}, {'seam': True}):
            env = harness.daemon_env('/h', '/cfg', '/bin/vecnet', **kwargs)
            self.assertFalse(any(e.startswith('VECNET_CLAUDE_DELIVERY_CANARY=') for e in env), env)
        self.assertIn('VECNET_CLAUDE_DELIVERY_CRASH_BEFORE_WRITE=1', harness.daemon_env('/h', '/c', '/b', seam=True))
        self.assertIn('VECNET_CLAUDE_DELIVERY_CANARY=0', harness.daemon_env('/h', '/c', '/b', kill_switch=True))
        self.assertNotIn('VECNET_CLAUDE_DELIVERY_CANARY=1', harness.daemon_env('/h', '/c', '/b', kill_switch=True))

    def test_build_check_disabled_and_no_provision(self):
        environ = b'HOME=/h\0CLAUDE_CONFIG_DIR=/c\0'
        status = dict(mode='canary', canary_opt_in=True, build_check='disabled')
        self.assertEqual(harness.check_no_provision(environ, status)['build_check'], 'disabled')
        for env in (environ + b'CLAUDE_CODE_VERSION=2.1.322\0', b'CLAUDE_CODE_VERSION=\0' + environ):
            with self.assertRaisesRegex(harness.Fail, 'CLAUDE_CODE_VERSION'):
                harness.check_no_provision(env, status)
        # A value merely mentioning the name is not the variable.
        harness.check_no_provision(environ + b'NOTE=CLAUDE_CODE_VERSION\0', status)
        for bad in (status | {'build_check': 'enabled'}, status | {'mode': 'legacy'},
                    status | {'canary_opt_in': False}, {k: v for k, v in status.items() if k != 'build_check'}):
            with self.assertRaises(harness.Fail):
                harness.check_no_provision(environ, bad)

    def test_canary_off_control_requires_no_claim_and_legacy_mode(self):
        fenced = dict(delivery_id='fence-0000', state='released', reason='fenced_scope_not_admitted')
        held = dict(delivery_id='dly_hold', state='held', reason='inbox_only')
        status = dict(mode='legacy', canary_opt_in=False, build_check='disabled')
        doc = dict(deliveries=[fenced, held])
        self.assertEqual(harness.check_canary_off(doc, status, 'dly_off', 'fence-0000')['mode'], 'legacy')
        bad_docs = (dict(deliveries=[fenced, dict(delivery_id='dly_off', state='reserved')]),
                    dict(deliveries=[held]),
                    dict(deliveries=[fenced | dict(state='reserved', reason=None)]),
                    dict(deliveries=[fenced | dict(reason='fenced_generation_changed')]),
                    dict(deliveries=[fenced, dict(delivery_id='other', state='attempting')]))
        for bad in bad_docs:
            with self.subTest(doc=bad), self.assertRaises(harness.Fail):
                harness.check_canary_off(bad, status, 'dly_off', 'fence-0000')
        for bad in (status | {'mode': 'canary'}, status | {'canary_opt_in': True}):
            with self.subTest(status=bad), self.assertRaises(harness.Fail):
                harness.check_canary_off(doc, bad, 'dly_off', 'fence-0000')

    def test_pre_admission_backlog_must_never_be_pointered(self):
        with tempfile.TemporaryDirectory() as tmp:
            frame = Path(tmp) / 'frame-0000.txt'
            frame.write_text('BACKLOG-E2E-x body seen in a fetch, but no pointer')
            harness.check_backlog([frame], [], [], 'msg_b', 'dly_b')
            frame.write_text('Vecnet message available.\nFind msg_b in thread thr_1')
            with self.assertRaisesRegex(harness.Fail, 'pointered'):
                harness.check_backlog([frame], [], [], 'msg_b', 'dly_b')
            frame.write_text('')
            with self.assertRaisesRegex(harness.Fail, 'claim lifecycle'):
                harness.check_backlog([frame], [], [dict(msg='claude_delivery_claim_reserved', deliveryId='dly_b')],
                                      'msg_b', 'dly_b')

    def test_rejected_cursor_rebaselines_once(self):
        rej = dict(msg='claude_delivery_cursor_rejected', scope='s')
        base = dict(msg='claude_delivery_scope_baselined', scope='s', generation='g')
        self.assertEqual(harness.check_rebaseline([rej, base], 's', 'g')[1], base['msg'])
        for bad in ([base], [rej], [rej, base, rej, base], [rej, base | {'generation': 'old'}],
                    [rej, base, dict(msg='claude_delivery_reconcile_failed')]):
            with self.subTest(events=bad), self.assertRaises(harness.Fail):
                harness.check_rebaseline(bad, 's', 'g')


class UnreadConfigTests(unittest.TestCase):
    def setUp(self):
        self.acked, self.waiting = (dict(delivery_id=f'dly_{n}', message_id=f'msg_{n}') for n in (1, 2))
        self.life = [dict(msg=event, scope='s', deliveryId='dly_2') for event in harness.CLAIM_EVENTS]
        self.life[-1].update(exit=0, state='released', disposition='attempted')
        self.events = [dict(msg='claude_delivery_binding_unread', scope='s', unread='config'),
                       dict(msg='claude_delivery_binding_recovered', scope='s', admitted=True), *self.life]
        body = 'Vecnet message available.\nFind msg_2 in thread thr_1'
        self.rows = [dict(type='queue-operation', operation='enqueue', content=body),
                     dict(type='user', origin=dict(kind='peer', body=body))]

    def check(self, events, rows):
        return harness.check_unread_config(events, rows, 's', self.acked, self.waiting)

    def test_the_waiting_wake_comes_once_and_the_acked_one_never(self):
        self.assertEqual(self.check(self.events, self.rows)['pointers'], {'acked': 0, 'waiting': 1})

    def test_anything_else_fails(self):
        unread, recovered, *life = self.events
        first = json.loads(json.dumps(self.rows).replace('msg_2', 'msg_1'))
        bad = {
            'the waiting wake was lost': ([unread, recovered], []),
            'it was written but not shown': (self.events, []),
            'it came twice': (self.events, self.rows * 2),
            'it was sent twice': ([*self.events, *life], self.rows),
            'the acked one was shown': (self.events, [*first, *self.rows]),
            'the acked one was sent': ([*self.events, life[1] | dict(deliveryId='dly_1')], self.rows),
            'it was sent while the config could not be read': ([unread, *life, recovered], self.rows),
            'the ack check was given up': ([*self.events, dict(msg='claude_delivery_ack_check_given_up', scope='s')], self.rows),
            'the binding was never unread': ([recovered, *life], self.rows),
            'the binding was admitted anew': ([unread, recovered, dict(msg='claude_delivery_scope_baselined', scope='s'), *life],
                                              self.rows),
        }
        for what, (events, rows) in bad.items():
            with self.subTest(what), self.assertRaises(harness.Fail):
                self.check(events, rows)


    def test_the_screen_shows_each_wake_once(self):
        one, acked = 'x\n' + harness.PREVIEW, 'ACK: acknowledge\nAcknowledged.\n'
        for frames in (['', one, one + acked, acked + harness.PREVIEW], ['', one, one, one + acked + harness.PREVIEW],
                       ['', one, one + acked + harness.PREVIEW, one]):
            harness.check_previews(frames, 2)
        for frames in (['', one * 2, one, acked + harness.PREVIEW], ['', '', '', acked + harness.PREVIEW], ['', one, one, one + acked],
                       ['', one, one, one], ['', one, one, acked + harness.PREVIEW * 2], ['', one],
                       ['', one, one * 2, acked + harness.PREVIEW], ['', one, one * 2 + acked, acked + harness.PREVIEW],
                       ['', one, one + acked + one + acked + harness.PREVIEW, acked + harness.PREVIEW]):
            with self.subTest(frames=frames), self.assertRaises(harness.Fail):
                harness.check_previews(frames, 2)


class BypassTests(unittest.TestCase):
    """What a session that skips permission prompts did with one pointer, as far as the proof may say it."""

    def setUp(self):
        self.claim = dict(delivery_id='dly_1', message_id='msg_1', state='released', disposition='attempted')
        body = 'Vecnet message available.\nFind msg_1 in thread thr_1'
        self.rows = [dict(type='queue-operation', operation='enqueue', content=body),
                     dict(type='user', origin=dict(kind='peer', body=body))]
        self.request = json.dumps(dict(messages=[dict(role='user', content=body)]))

    def seen(self, **change):
        held = dict(dialog=True, requests=[], rows=[], claim=self.claim, in_inbox=True)
        return harness.bypass_outcome(**(held | change))

    def test_held_and_delivered_are_told_apart(self):
        self.assertEqual(self.seen(), dict(outcome='held for approval', model_requests=0, turns=0, claim='released/attempted',
                                           in_inbox=True))
        delivered = self.seen(dialog=False, requests=[self.request, self.request], rows=self.rows)
        self.assertEqual((delivered['outcome'], delivered['model_requests'], delivered['turns']), ('delivered', 2, 1))

    def test_only_a_binding_of_a_dead_session_is_a_missed_start(self):
        row = dict(state='blocked', reason='claimed claude process is not live', scope=dict(caller='peer_1'))
        self.assertTrue(harness.start_hook_missed(dict(bindings=[row]), 'peer_1'))
        for bad in (dict(bindings=[]), dict(bindings=[row | dict(state='registered')]), dict(bindings=[row | dict(scope=dict(caller='peer_2'))]),
                    dict(bindings=[row | dict(reason='claude messaging socket is unavailable')])):
            with self.subTest(snapshot=bad):
                self.assertFalse(harness.start_hook_missed(bad, 'peer_1'))

    def test_each_missed_start_is_named_and_eight_in_a_row_end_the_run(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        run = harness.Harness(Path('/repo'), root, Path('/nonexistent'), Path('/claude'), Path('/node'))
        run.cconfig.mkdir()
        (run.cconfig / 'settings.json').write_text('{}')
        run.start_bypass = mock.Mock(return_value=None)
        out = io.StringIO()
        with contextlib.redirect_stdout(out), self.assertRaisesRegex(harness.Fail, 'no start hook'):
            run.bypass_session('unset')
        self.assertEqual(run.start_bypass.call_count, 8)
        self.assertEqual(re.findall(r'did not register session (\d) of unset', out.getvalue()), list('12345678'))

    def test_what_fits_neither_is_not_given_a_name(self):
        for change in (dict(dialog=False), dict(requests=[self.request]), dict(rows=self.rows),
                       dict(dialog=False, requests=[self.request]), dict(dialog=False, requests=[self.request], rows=self.rows * 2)):
            with self.subTest(change=change), self.assertRaises(harness.Fail):
                self.seen(**change)


class StubTests(unittest.TestCase):
    """The scripted model answers what came last, however long the conversation is."""

    def setUp(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        with socket.socket() as free:
            free.bind(('127.0.0.1', 0))
            self.port = free.getsockname()[1]
        (root / 'stub.py').write_text(harness.STUB_PY)
        stub = subprocess.Popen([sys.executable, '-I', str(root / 'stub.py'), str(self.port), str(root / 'log'),
                                 'fetch', 'enrol', 'ack'])
        self.addCleanup(stub.wait)
        self.addCleanup(stub.kill)
        self.messages = []

    def say(self, *content):
        self.messages.append(dict(role='user', content=list(content)))
        body = json.dumps(dict(messages=self.messages, tools=[{}])).encode()
        url = f'http://127.0.0.1:{self.port}/v1/messages'

        def ask():
            with urllib.request.urlopen(urllib.request.Request(url, body), timeout=10) as answer:
                return json.load(answer)['content']
        blocks = harness.wait_until(ask, 'the stub', timeout=30, interval=0.1)
        self.messages.append(dict(role='assistant', content=blocks))
        return blocks[-1]

    def test_each_pointer_is_fetched_and_each_result_answered(self):
        def text(s):
            return dict(type='text', text=s)

        def result(call, s):
            return dict(type='tool_result', tool_use_id=call['id'], content=s)
        call = self.say(text('SETUP: enroll the disposable receiver.'))
        self.assertEqual(call['input']['command'], 'enrol')
        self.assertIn('enrollment finished', self.say(result(call, 'done'))['text'])
        self.assertIn('READY: e2e receiver idle', self.say(text('READY: acknowledge and stay idle.'))['text'])
        fetched = []
        for n in (1, 2):
            call = self.say(text(f'Vecnet message available.\nFind msg_{n} in thread thr_1'), text('a reminder'))
            self.assertEqual(call['input']['command'], 'fetch')
            fetched.append(call['id'])
            self.assertIn(f'inbox {n}', self.say(result(call, f'inbox {n}'))['text'])
            call = self.say(text('ACK: acknowledge the first waiting message.'))
            self.assertEqual(call['input']['command'], 'ack')
            self.assertIn('Acknowledged', self.say(result(call, 'acked'))['text'])
        self.assertEqual(fetched, ['toolu_e2e_fetch_1', 'toolu_e2e_fetch_2'])


class TmuxTests(unittest.TestCase):
    """Every call names the run's own socket, whatever server this test was started in."""

    def setUp(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.tmux_dir = Path(tempfile.mkdtemp(prefix='tmux-test.', dir='/tmp'))
        self.addCleanup(shutil.rmtree, self.tmux_dir, ignore_errors=True)
        self.sock = f'{self.tmux_dir}/sock'
        self.calls = root / 'calls'
        fake = root / 'bin/tmux'
        fake.parent.mkdir()
        fake.write_text(f"""#!/bin/sh
printf '%s|TMUX=%s|%s|%s\\n' "$*" "${{TMUX-}}" "${{SSH_AUTH_SOCK-}}" "$PATH" >> {self.calls}
case "$4" in list-sessions) echo "no server running on $2" >&2; exit 1;; esac
""")
        fake.chmod(0o755)
        self.enterContext(mock.patch.dict(os.environ, {
            'PATH': f'{fake.parent}:{os.environ["PATH"]}', 'TMUX': '/tmp/tmux-0/default,1,0', 'SSH_AUTH_SOCK': '/agent'}))
        run = root / 'run'
        run.mkdir()
        self.harness = harness.Harness(Path('/repo'), run, self.tmux_dir, '/claude', '/node')

    def recorded(self):
        return self.calls.read_text().splitlines() if self.calls.exists() else []

    def test_only_a_private_socket_is_accepted(self):
        self.assertEqual(harness.private_socket(self.tmux_dir), self.sock)
        link = Path(f'/tmp/tmux-test.{secrets.token_hex(4)}')
        link.symlink_to(self.tmux_dir)
        self.addCleanup(link.unlink)
        for bad in ('', '.', '/', '/tmp', f'/tmp/tmux-{os.getuid()}', self.tmux_dir.name, '/tmp/tmux-test.',
                    f'{self.tmux_dir}/..', f'{self.tmux_dir}/../tmux-0', f'{self.tmux_dir}\n',
                    f'/tmp/tmux-test.{secrets.token_hex(4)}', None, link):
            with self.subTest(directory=bad), self.assertRaises(harness.Fail):
                harness.private_socket(bad)
        self.tmux_dir.chmod(0o755)
        with self.assertRaises(harness.Fail):
            harness.private_socket(self.tmux_dir)

    def test_every_call_names_the_socket_and_inherits_nothing(self):
        self.harness.tmux('new-window', '-d')
        self.harness.stop_tmux()
        # Not the user's PATH either: tmux hands that of its caller to each new window.
        self.assertEqual(self.recorded(), [f'-S {self.sock} -N {call}|TMUX=||/usr/bin:/bin' for call in
                                           ('new-window -d', 'kill-server', 'list-sessions')])

    def test_no_call_without_a_private_socket(self):
        for bad in ('', '/tmp', f'/tmp/tmux-{os.getuid()}'):
            self.harness.tmux_dir = bad
            for call in (self.harness.stop_tmux, self.harness.server_command,
                         lambda: self.harness.tmux('list-sessions', check=False)):
                with self.subTest(directory=bad), self.assertRaises(harness.Fail):
                    call()
        self.assertEqual(self.recorded(), [])

    def test_teardown_asks_no_other_server(self):
        self.harness.evidence.mkdir()
        self.harness.teardown(keep_evidence=False)
        self.assertTrue(self.recorded())
        for call in self.recorded():
            self.assertTrue(call.startswith(f'-S {self.sock} -N '), call)
        self.assertFalse(self.tmux_dir.exists())
        self.assertTrue(self.harness.results['teardown']['private_server_stopped'])

    def test_the_teardown_says_first_that_it_runs_and_what_it_would_leave(self):
        self.harness.evidence.mkdir()
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            self.harness.teardown(keep_evidence=False)
        first = out.getvalue().splitlines()[0]
        for part in ('teardown', 'Ctrl-C', str(self.harness.run), str(self.tmux_dir)):
            self.assertIn(part, first)

    def test_teardown_waits_for_the_last_process_of_the_sandbox(self):
        self.harness.evidence.mkdir()
        late = self.harness.run / 'late'
        self.harness.sandbox = subprocess.Popen(['sh', '-c', f'sleep 0.5; echo > {late}'])
        self.harness.teardown(keep_evidence=False)
        self.assertIsNotNone(self.harness.sandbox.returncode)
        self.assertFalse(late.exists())

    def test_a_server_that_does_not_listen_yet_is_stopped_later(self):
        self.calls.touch()
        self.harness.sandbox = subprocess.Popen(
            ['sh', '-c', f'until [ "$(grep -c kill-server {self.calls})" -ge 2 ]; do sleep 0.05; done'])
        self.addCleanup(self.harness.sandbox.wait)
        self.addCleanup(self.harness.sandbox.kill)
        self.assertIn('no server running', self.harness.stop_tmux())
        self.assertIsNotNone(self.harness.sandbox.returncode)

    def test_the_server_reads_no_configuration_of_the_user(self):
        command = self.harness.server_command()
        at = command.index('tmux')
        self.assertEqual(command[at:], ['tmux', '-D', '-f', '/dev/null', '-S', self.sock])
        self.assertIn(str(self.tmux_dir), command[:at])

    def test_everything_in_the_sandbox_gets_a_named_environment(self):
        command = self.harness.server_command()
        at = command.index('env')
        self.assertEqual(command[at + 1], '-i')
        env = dict(word.split('=', 1) for word in command[at + 2:command.index('sh')])
        self.assertEqual(env, {'HOME': str(self.harness.home), 'PATH': f'{self.harness.bin}:/usr/bin:/bin',
                               'TERM': 'xterm-256color', 'LC_ALL': 'C.UTF-8',
                               'VECNET_LOCAL_MAINTENANCE': '0', 'DISABLE_AUTOUPDATER': '1'})

    def test_the_sandbox_is_started_without_the_users_environment(self):
        names = self.calls.with_name('names')
        fake = self.calls.with_name('bin') / 'bwrap'  # process 1 of the sandbox, whose environment the client can read
        fake.write_text(f"#!/bin/sh\ntr '\\0' '\\n' < /proc/$$/environ | sed 's/=.*//' > {names}\n")
        fake.chmod(0o755)
        self.harness.logs.mkdir()
        with mock.patch.dict(os.environ, VE2E_TOKEN='x'):
            self.assertEqual(self.harness.start_sandbox().wait(timeout=30), 0)
        self.assertEqual(names.read_text().split(), ['PATH'])


class ReportTests(unittest.TestCase):
    stops = (signal.SIGINT, signal.SIGTERM, signal.SIGHUP)

    def report(self, out=None, **steps):
        for number in self.stops:
            self.addCleanup(signal.signal, number, signal.getsignal(number))
        run = mock.MagicMock(**steps)
        run.finish.return_value = dict(run_dir='/run', results={})
        out = out or io.StringIO()
        with mock.patch.multiple(harness, Harness=mock.Mock(return_value=run), find_program=mock.Mock()), \
                mock.patch.object(harness.tempfile, 'mkdtemp', return_value='/nonexistent'), \
                mock.patch.object(sys, 'argv', ['e2e']), contextlib.redirect_stdout(out), contextlib.redirect_stderr(out):
            try:
                code = harness.main()
            except SystemExit as e:
                code = e.code
        run.teardown.assert_called_once()
        run.finish.assert_called_once()
        if not out.getvalue():
            return code, None
        return code, json.loads(out.getvalue()[out.getvalue().index('{\n'):])['exit']

    def test_only_a_run_that_reached_its_end_reports_0(self):
        self.assertEqual(self.report(), (0, 0))
        self.assertEqual(self.report(**{'hold_control.side_effect': harness.Fail('no')}), (1, 1))
        self.assertEqual(self.report(**{'teardown.side_effect': harness.Fail('no')}), (2, 2))
        code, reported = self.report(**{'hold_control.side_effect': SystemExit(143)})
        self.assertEqual(code, 143)
        self.assertNotEqual(reported, 0)

    def test_a_stopped_run_ends_its_teardown(self):
        def unhandled(*_):
            raise AssertionError('the signal has its default effect')
        for number in self.stops:
            ended = []

            def teardown(_):  # a closed terminal can send it twice: from the kernel and from the shell
                for again in self.stops:
                    signal.raise_signal(again)
                # Ctrl-C also reaches the commands that the teardown runs.
                self.assertEqual(subprocess.run(['sh', '-c', 'kill -INT $$; echo on'], capture_output=True).stdout, b'on\n')
                ended.append(True)
            for at in ('hold_control', 'finalize_proof'):
                with self.subTest(signal=number, at=at):
                    for each in self.stops:
                        signal.signal(each, unhandled)
                    code, reported = self.report(**{f'{at}.side_effect': lambda: signal.raise_signal(number),
                                                    'teardown.side_effect': teardown})
                    self.assertEqual((code, reported), (128 + number, 1))
                    self.assertTrue(ended.pop())
        for first, second in ((signal.SIGHUP, signal.SIGTERM), (signal.SIGINT, signal.SIGINT)):
            with self.subTest('a second signal while the stopped step cleans up', first=first):
                def step():
                    try:
                        signal.raise_signal(first)
                    finally:
                        signal.raise_signal(second)
                for each in self.stops:
                    signal.signal(each, unhandled)
                self.assertEqual(self.report(**{'hold_control.side_effect': step}), (128 + first, 1))
        with self.subTest('a signal that comes during the teardown'):
            for each in self.stops:
                signal.signal(each, unhandled)
            self.assertEqual(self.report(**{'teardown.side_effect': teardown}), (0, 0))

    def test_nohup_is_respected(self):
        signal.signal(signal.SIGHUP, signal.SIG_IGN)
        self.assertEqual(self.report(**{'hold_control.side_effect': lambda: signal.raise_signal(signal.SIGHUP)}), (0, 0))

    def test_the_teardown_runs_without_a_terminal(self):
        class Gone(io.StringIO):
            def write(self, _):
                raise OSError(5, 'Input/output error')
        self.enterContext(warnings.catch_warnings(action='ignore', category=ResourceWarning))  # the replaced sys.stdout
        self.assertEqual(self.report(out=Gone(), **{'teardown.side_effect': lambda _: harness.log('phase 13')}), (0, None))


class SourceTests(unittest.TestCase):
    def setUp(self):
        self.root = Path(self.enterContext(tempfile.TemporaryDirectory())).resolve()

    def git(self, repo, *argv):
        """Git with no repository and no configuration of whoever runs this test in reach."""
        env = harness.git_env() | dict(GIT_CONFIG_GLOBAL='/dev/null', GIT_CONFIG_SYSTEM='/dev/null',
                                       GIT_CEILING_DIRECTORIES=str(self.root))
        return subprocess.run(['git', '-C', str(repo), '-c', 'user.name=t', '-c', 'user.email=t@example.invalid', '-c',
                               'core.hooksPath=/dev/null', *argv], check=True, capture_output=True, text=True, env=env).stdout

    def repository(self, name):
        repo = self.root / name
        repo.mkdir()
        self.git(repo, 'init', '-q')
        (repo / 'adapter.ts').write_text(name)
        self.git(repo, 'add', '.')
        self.git(repo, 'commit', '-q', '-m', name)
        return repo

    def test_a_tree_with_changes_is_not_reported_as_its_commit(self):
        repo = self.repository('one')
        clean = harness.source_state(repo)
        self.assertRegex(clean['commit'], '^[0-9a-f]{40}$')
        self.assertIs(clean['modified'], False)
        (repo / 'adapter.ts').write_text('two')
        self.assertEqual(harness.source_state(repo), clean | dict(modified=True))
        self.git(repo, 'checkout', '-q', '.')
        (repo / 'new.go').write_text('package main')
        self.assertIs(harness.source_state(repo)['modified'], True)
        self.git(repo, 'config', 'status.showUntrackedFiles', 'no')  # go build compiles the file all the same
        self.assertIs(harness.source_state(repo)['modified'], True)

    def test_a_repository_named_in_the_environment_is_neither_read_nor_changed(self):
        # As git sets them for hooks, aliases and `rebase --exec` in a linked worktree. They beat -C.
        other = self.repository('other')

        def state():
            return [self.git(other, *argv) for argv in (('for-each-ref',), ('ls-files', '-s'), ('status', '--porcelain'))]
        (other / 'staged').write_text('mine')
        self.git(other, 'add', 'staged')
        before = state()
        with mock.patch.dict(os.environ, GIT_DIR=f'{other}/.git', GIT_INDEX_FILE=f'{other}/.git/index', GIT_WORK_TREE=str(other)):
            repo = self.repository('one')
            source = harness.source_state(repo)
        self.assertEqual(state(), before)
        self.assertEqual(source, dict(commit=self.git(repo, 'rev-parse', 'HEAD').strip(), modified=False))


class ClientTests(unittest.TestCase):
    def test_only_scripted_versions_are_driven(self):
        for version in ('2.1.322', '2.1.357'):
            self.assertEqual(harness.client_version(f'{version} (Claude Code)\n'), version)
        for text in ('2.1.333 (Claude Code)', '2.1.3570 (Claude Code)', '2.1.357-beta', 'warning: 2.1.357', ''):
            with self.subTest(text=text), self.assertRaisesRegex(harness.Fail, r'2\.1\.322 or 2\.1\.357.*--claude'):
                harness.client_version(text)

    def test_the_client_is_not_started_in_a_sandbox_that_does_not_hold(self):
        run = harness.Harness(Path('/repo'), Path('/nonexistent'), Path('/nonexistent'), Path('/claude'), Path('/node'))
        for answer in ((1, 'it has /run'), (0, 'it has /run'), (1, '')):
            calls = []
            run.in_netns = lambda snippet, **_: calls.append(snippet) or answer
            with self.subTest(answer=answer):
                with self.assertRaisesRegex(harness.Fail, 'the client was not started'):
                    run.client_check()
                self.assertEqual(len(calls), 1)
                self.assertNotIn(harness.LAB_CLAUDE, calls[0])

    def test_a_session_skips_prompts_only_when_told_to(self):
        self.assertEqual(harness.claude_command('/s'), ['/lab/claude', '--messaging-socket-path', '/s/claude.sock'])
        self.assertEqual(harness.claude_command('/s', bypass=True),
                         ['/lab/claude', '--messaging-socket-path', '/s/claude.sock', '--dangerously-skip-permissions'])

    def test_the_default_client_is_the_installed_one(self):
        with tempfile.TemporaryDirectory() as tmp:
            installed = Path(tmp).resolve() / 'claude'
            other = installed.with_name('other')
            for path in (installed, other):
                path.write_text('#!/bin/sh\n')
                path.chmod(0o755)
            with mock.patch.dict(os.environ, PATH=tmp):
                self.assertEqual(harness.find_program('claude', ''), installed)
                self.assertEqual(harness.find_program('claude', str(other)), other)
                for name, given in (('node', ''), ('claude', f'{tmp}/missing')):
                    with self.subTest(name=name), self.assertRaisesRegex(harness.Fail, f'--{name} PATH'):
                        harness.find_program(name, given)


class SandboxTests(unittest.TestCase):
    def setUp(self):
        # Not under /tmp, which the sandbox replaces anyway.
        temporary = tempfile.TemporaryDirectory(prefix='ve2e-sandbox-', dir='/var/tmp')
        self.addCleanup(temporary.cleanup)
        root = Path(temporary.name).resolve()
        self.run_dir, self.outside, tools = root / 'run', root / 'outside', root / 'tools'
        for directory in (self.run_dir, self.outside, tools / 'versions', tools / 'source'):
            directory.mkdir(parents=True)
        (self.run_dir / 'hosts').write_text('127.0.0.1 fixture-host\n')
        (self.outside / 'private').write_text('private')
        (tools / 'source/adapter.mjs').write_text('source')
        tool = tools / 'tool'
        (tools / 'versions/1.0').write_text('#!/bin/sh\necho tool\n')
        (tools / 'versions/1.0').chmod(0o755)
        tool.symlink_to(tools / 'versions/1.0')
        self.reads = {'/lab/tool': tool, '/lab/source': tools / 'source'}

    def test_shares_only_named_host_directories(self):
        command = harness.sandbox_command(self.run_dir, self.reads)
        shared = {(command[i + 1], command[i + 2]) for i, word in enumerate(command) if word in ('--bind', '--ro-bind')}
        self.assertEqual({pair for pair in shared if pair[0] not in ('/usr', '/etc', '/bin', '/sbin', '/lib', '/lib32', '/lib64')}, {
            (str(self.run_dir), str(self.run_dir)), (str(self.run_dir / 'hosts'), '/etc/hosts'),
            (str(self.reads['/lab/tool'].resolve()), '/lab/tool'), (str(self.reads['/lab/source']), '/lab/source')})
        self.assertEqual([command[i + 1] for i, word in enumerate(command) if word == '--bind'], [str(self.run_dir)])
        for name in ('net', 'pid', 'ipc', 'uts'):
            self.assertIn(f'--unshare-{name}', command)

    def need_bubblewrap(self):
        probe = subprocess.run(['bwrap', '--ro-bind', '/', '/', '--unshare-net', '--unshare-pid', 'true'], capture_output=True) \
            if shutil.which('bwrap') else None
        if probe is None or probe.returncode:
            self.skipTest('this host has no usable bubblewrap')

    def host_socket(self):
        listener = self.enterContext(socket.socket(socket.AF_UNIX))
        listener.bind(str(self.outside / 'host.sock'))
        listener.listen()
        return listener.getsockname()

    def test_programs_run_but_cannot_reach_host_sockets(self):
        self.need_bubblewrap()
        address = self.host_socket()

        def inside(*argv):
            return subprocess.run([*harness.sandbox_command(self.run_dir, self.reads), '--', *argv],
                                  capture_output=True, text=True)
        connect = 'import socket, sys; socket.socket(socket.AF_UNIX).connect(sys.argv[1])'
        self.assertNotEqual(inside('python3', '-I', '-c', connect, address).returncode, 0)
        self.assertNotEqual(inside('cat', self.outside / 'private').returncode, 0)
        self.assertNotEqual(inside('kill', '-0', str(os.getpid())).returncode, 0)
        for argv, output in ((('/lab/tool',), 'tool\n'), (('cat', '/lab/source/adapter.mjs'), 'source'),
                             (('cat', '/etc/hosts'), '127.0.0.1 fixture-host\n'), (('uname', '-n'), 'vecnet-lab\n')):
            result = inside(*argv)
            self.assertEqual((result.returncode, result.stdout), (0, output), result.stderr)
        self.assertEqual(inside('touch', self.run_dir / 'written').returncode, 0)
        self.assertTrue((self.run_dir / 'written').exists())
        for path in ('/written', '/etc/written', '/lab/source/written'):
            self.assertNotEqual(inside('touch', path).returncode, 0, path)

    def test_a_sandbox_that_does_not_hold_is_told_from_inside(self):
        self.need_bubblewrap()
        self.host_socket()
        command = harness.sandbox_command(self.run_dir, self.reads)
        home = pwd.getpwuid(os.getuid()).pw_dir

        def told(command, *env, start=harness.SANDBOX_ENV):
            result = subprocess.run([*command, '--', 'env', '-i', 'PATH=/usr/bin:/bin', *env, *harness.sandbox_check(self.run_dir)],
                                    capture_output=True, text=True, env=start)
            self.assertEqual(result.returncode, 1 if result.stdout else 0, result.stderr)
            return result.stdout
        self.assertEqual(told(command), '')
        extra = command.index('--remount-ro')
        for change, reason in (
                ([word for word in command if word != '--unshare-net'], 'network'),
                ([word for word in command if word != '--unshare-pid'], "host's processes"),
                ([*command[:extra], '--ro-bind', str(self.outside), '/outside', *command[extra:]], '/outside/host.sock'),
                ([*command[:extra], '--dir', home, *command[extra:]], 'home directory'),
                ([*command[:extra], '--dir', '/run', *command[extra:]], '/run')):
            with self.subTest(reason=reason):
                self.assertIn(reason, told(change))
        self.assertIn('DBUS_SESSION_BUS_ADDRESS', told(command, 'DBUS_SESSION_BUS_ADDRESS=unix:path=/x'))
        leak = told(command, start=harness.SANDBOX_ENV | {'VE2E_TOKEN': 'the-value'})
        self.assertIn('VE2E_TOKEN', leak)
        self.assertNotIn('the-value', leak)


class PageTests(unittest.TestCase):
    builder = Path(__file__).with_name('build-e2e-page.py')

    def setUp(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.run = root / 'run'
        self.page = root / 'page'
        self.evidence = self.run / 'evidence'
        self.frames = self.run / 'frames'
        self.evidence.mkdir(parents=True)
        self.frames.mkdir()
        scope, generation, recipient = 'test-scope', 'test-gen', 'peer_01M7S8M4PGR1RFW0DJSPDFMXEP'
        ids = {name: (f'dly_{name}', f'msg_{name}') for name in
               ('positive', 'hold', 'crash', 'cap', 'backlog', 'canary_off', 'kill_switch')}
        states = [dict(dly_id=dly, recipient=recipient, state='queued') for dly, _ in ids.values()]
        claims = {name: dict(delivery_id=dly, message_id=msg, scope=scope, generation=generation)
                  for name, (dly, msg) in ids.items()}
        positive = claims['positive'] | dict(state='released', disposition='attempted', enqueues=1,
                    fetch_pairs=1, tool_use_id='toolu_1', lifecycle=[harness.ADMISSION, *harness.CLAIM_EVENTS])
        hold = claims['hold'] | dict(state='held', disposition='held')
        crash = claims['crash'] | dict(state='uncertain', disposition='uncertain', reason='restart_may_have_written')
        waited = [dict(marker=f'UNREAD-{n}-E2E-test', message_id=f'msg_{n}', delivery_id=f'dly_{n}') for n in ('acked', 'waiting')]
        delivered = dict(outcome='delivered', model_requests=2, turns=1, claim='released/attempted', in_inbox=True)
        results = dict(build=dict(commit='test-commit', modified=False, claude='2.1.322'), enrollment=dict(phase='registered'),
                       admission=dict(binding_key=scope, generation=generation), positive=positive,
                       hold=hold, crash=crash | dict(final_state='uncertain'),
                       cap=claims['cap'] | dict(pending=129, blocked=True),
                       no_ack=dict(acks=0, deliveries=states),
                       no_provision=dict(claude_code_version_present=False, mode='canary',
                                         canary_opt_in=True, build_check='disabled'),
                       baseline=dict(stored_cursor='e1.2', head_cursor='e1.2', backlog_cursor='e1.1'),
                       backlog=claims['backlog'] | dict(pointer_frames=0),
                       rebaseline=dict(events=['claude_delivery_cursor_rejected', 'claude_delivery_scope_baselined'],
                                       stored_before='e1.5', stored_after='e2.9'),
                       canary_off=claims['canary_off'] | dict(mode='legacy', canary_opt_in=False,
                                                              fenced='fence-0000', claims_for_wake=0),
                       kill_switch=claims['kill_switch'] | dict(adapter_events=0, mode='legacy', canary_opt_in=True),
                       unread_config=dict(unread='config', pointers=dict(acked=0, waiting=1), unreadable_seconds=14.0,
                                          acked=waited[0], waiting=waited[1], first_frame=2),
                       bypass=dict(accept=delivered, unset=dict(
                           outcome='held for approval', model_requests=0, turns=0, claim='released/attempted', in_inbox=True,
                           preselected='Deny', after_approval=delivered)),
                       teardown=dict(private_server_stopped=True, raw_disposition='disposed'))
        self.put('98-summary.json', dict(results=results, nonce='test', frames=3, run_dir=str(self.run)))
        self.put('00-run-meta.json', harness.run_meta('test', 'vecnet-test-test', 'c', '2.1.322',
                                                      '2026-11-19T00:00:00+00:00'))
        self.put('32-runtime-snapshot.json', dict(bindings=[dict(binding_key=scope, generation=generation,
                   state='registered', admission=dict(live=True, policy=True, version_qualified=True,
                                                      build_check='disabled', canary=True, witness=True),
                   scope=dict(caller=recipient))]))
        for name, filename in zip(ids, ('40-send-wake.json', '70-hold-send.json', '80-crash-send.json', '90-cap-send.json',
                                        '26-backlog-send.json', '94-off-send.json', '100-kill-send.json')):
            dly, msg = ids[name]
            self.put(filename, dict(message_id=msg, deliveries=[dict(delivery_id=dly, recipient=recipient, state='queued')]))
        self.put('41-hub-delivery.json', states[:1])
        self.put('62-claude-deliveries.json', dict(deliveries=[positive], pending_count=0))
        self.put('73-hub-acks.json', [])
        self.put('74-hub-delivery-states.json', states)
        admission = dict(msg=harness.ADMISSION, scope=scope, generation=generation)
        baselined = dict(msg='claude_delivery_scope_baselined', scope=scope, generation=generation)
        life = [admission] + [dict(msg=event, scope=scope, deliveryId=positive['delivery_id'])
                              for event in harness.CLAIM_EVENTS]
        life[-1].update(exit=0, state='released', disposition='attempted')
        crash_attempt = dict(msg='claude_delivery_claim_attempting', scope=scope, deliveryId=crash['delivery_id'])
        rejected = dict(msg='claude_delivery_cursor_rejected', scope=scope)
        rebased = dict(baselined, at='later')
        fence = dict(msg='claude_delivery_claim_fenced', deliveryId='fence-0000', scope=scope, state='released')
        control_events = [dict(msg='claude_delivery_claim_held', scope=scope, deliveryId=hold['delivery_id']),
                          rejected, rebased,
                          crash_attempt, dict(msg='claude_delivery_uncertain_restart', scope=scope),
                          dict(msg='claude_delivery_blocked_pending_limit', scope=scope, limit=128), fence]
        paused = [dict(msg='claude_delivery_binding_unread', scope=scope, unread='config'),
                  dict(msg='claude_delivery_binding_recovered', scope=scope, admitted=True),
                  *(dict(msg=event, scope=scope, deliveryId='dly_waiting') for event in harness.CLAIM_EVENTS)]
        paused[-1].update(exit=0, state='released', disposition='attempted')
        self.log_rows = [admission, baselined, *life[1:], *control_events, *paused]
        pointer = 'Vecnet message available.\nFind msg_waiting in thread thr_test'
        self.put('110-unread-acks.json', [dict(owner=recipient, scope='*', seq=11, epoch=2)])
        self.put('111-unread-config.json', dict(
            unreadable_seconds=14.0, acked=waited[0], waiting=waited[1], acked_cursor='e2.11', events=paused,
            transcript_rows=[dict(type='queue-operation', operation='enqueue', content=pointer),
                             dict(type='user', origin=dict(kind='peer', body=pointer))]))
        self.put('112-unread-deliveries.json', dict(deliveries=[]))
        for name, seen in (('unset', results['bypass']['unset']), ('unset-approved', results['bypass']['unset']['after_approval']),
                           ('accept', results['bypass']['accept'])):
            pointer = 'Vecnet message available.\nFind msg_bypass in thread thr_test'
            self.put(f'121-bypass-{name}.json', seen | dict(claim_row=dict(message_id='msg_bypass'), transcript_rows=[
                dict(type='user', origin=dict(kind='peer', body=pointer))] * seen['turns']))
            (self.evidence / f'120-bypass-{name}-screen.txt').write_text(harness.HELD if name == 'unset' else harness.PREVIEW)
        for filename, events in [('50-daemon.log', self.log_rows), ('51-daemon-chain.txt', life)]:
            (self.evidence / filename).write_text(''.join(json.dumps(e) + '\n' for e in events))
        (self.evidence / '81-crash-attempting.txt').write_text(json.dumps(crash_attempt) + '\ndaemon exit rc=137\n')
        self.put('82-crash-claim.json', dict(at_crash=crash | dict(state='attempting'), after_restart=crash, transcript_rows=0))
        self.put('91-cap-seed.json', dict(seeded=128, scope=scope, generation=generation))
        self.put('92-cap-deliveries.json', dict(deliveries=[positive, hold, crash], pending_count=129, blocked_pending_limit=True))
        self.put('93-cap-status.json', dict(generation=generation, pending_count=129, blocked_pending_limit=True))
        message = dict(message_id=positive['message_id'], content=dict(text='WAKE-E2E-test: wake'))
        fetched = dict(events=[dict(data=dict(message=message, delivery_id=positive['delivery_id']))])
        held_message = dict(message_id=hold['message_id'], priority='hold', content=dict(text='HOLD-E2E-test: hold'))
        self.put('71-hold-inbox.json', dict(events=[dict(data=dict(message=held_message, delivery_id=hold['delivery_id']))]))
        body = f'Vecnet message available.\nFind {message["message_id"]} in thread thr_test'
        call = dict(type='tool_use', name='Bash', id='toolu_1', input=dict(command=f'{self.run}/vec.sh inbox --json --limit 8'))
        result = dict(type='tool_result', tool_use_id='toolu_1', content=json.dumps(fetched))
        observations = [dict(role='assistant', content=[call]), dict(role='user', content=[result])]
        self.put('60-transcript-rows.json', [dict(type='queue-operation', operation='enqueue', content=body),
                 dict(type='user', origin=dict(kind='peer', body=body)),
                 *(dict(type=m['role'], message=m) for m in observations)])
        self.observations = observations
        self.stub_requests(observations, observations)  # Messages API repeats history.
        self.acknowledgement = states[0]
        (self.frames / 'index.json').write_text(json.dumps([
            dict(n=n, t=n, file=f'frame-{n:04d}.txt') for n in range(3)]))
        (self.frames / 'frame-0000.txt').write_text(harness.PREVIEW)
        (self.frames / 'frame-0001.txt').write_text(body + '\nWAKE-E2E-test: wake')
        (self.frames / 'frame-0002.txt').write_text('Acknowledged.\n' + harness.PREVIEW)
        (self.evidence / '21-enrol-claude-rx.txt').write_text('credentials saved; claude setup registered: fixture\n')
        (self.evidence / '23-runtime-stage.txt').write_text('Automatic enrollment staged the embedded delivery runtime\n')
        (self.evidence / '99-teardown.txt').write_text('private server: no server running\n')
        for name in ('10-hub-init.txt', '11-hub-serve.log', '20-enrol-sender.txt', '40b-send-wake-cli.txt',
                     '33b-head-read-cli.txt'):
            (self.evidence / name).touch()
        (self.evidence / '24-claude-environ-names.txt').write_text(
            '/proc/<disposable claude pid>/environ variable names (values withheld)\n'
            'CLAUDE_CONFIG_DIR is the disposable config root: true\nCLAUDE_CODE_VERSION present: false\n'
            'CLAUDE_CONFIG_DIR\nHOME\n')
        (self.evidence / '25-canary-enable.txt').write_text(
            '$ vecnet --net claude-rx claude canary enable\nclaude native canary enabled\n')
        (self.evidence / '30-daemon-env.txt').write_text('HOME=/h\nVECNET_LOCAL_MAINTENANCE=0\n')
        self.put('33-baseline.json', dict(baselined=baselined, stored_cursor='e1.2', cli_head_next_cursor='e1.2',
                                          cli_head_events=[], backlog_cursor='e1.1',
                                          backlog_delivery_id=ids['backlog'][0]))
        self.put('34-status-canary.json', dict(version=1, owner='registered', mode='canary', generation=generation,
                                               pending_count=0, blocked_pending_limit=False,
                                               canary_opt_in=True, build_check='disabled'))
        self.put('75-rebaseline.json', dict(stored_before='e1.5', rebuilt_epoch=2,
                                            real_cli_refusal='cursor_purged: cursor is from another epoch or below retention',
                                            stored_after='e2.9', events=[rejected, rebased]))
        self.put('95-off-deliveries.json', dict(deliveries=[dict(delivery_id='fence-0000', state='released',
                                                                 reason='fenced_scope_not_admitted'), hold]))
        self.put('96-off-status.json', dict(mode='legacy', canary_opt_in=False, build_check='disabled'))
        (self.evidence / '97-off-fence.txt').write_text(json.dumps(fence) + '\n')
        self.put('101-kill-status.json', dict(mode='legacy', canary_opt_in=True, build_check='disabled',
                  reason='canary opted in; the delivery host has not admitted this binding'))
        (self.evidence / '102-kill-env.txt').write_text('HOME=/h\nVECNET_CLAUDE_DELIVERY_CANARY=0\n')
        (self.evidence / '22-config.toml.redacted').write_text(''.join(
            f'[profiles.{name}]\nhub="loopback"\nhub_pubkey="key"\npeer_id="{recipient}"\nallow_insecure_http=true\n'
            for name in ('claude-rx', 'sender')))

    def put(self, name, value):
        (self.evidence / name).write_text(json.dumps(value))

    def stub_requests(self, *requests):
        (self.evidence / '31-stub-observed.jsonl').write_text(''.join(json.dumps(dict(
            path='/v1/messages', body=json.dumps(dict(messages=messages)))) + '\n' for messages in requests))

    def build(self):
        return subprocess.run([sys.executable, '-I', str(self.builder), str(self.run), str(self.page)],
                              text=True, capture_output=True)

    def assert_failed_build(self, gate):
        built = self.build()
        self.assertNotEqual(built.returncode, 0, built.stdout)
        self.assertIn(gate, built.stderr)
        self.assertFalse((self.page / 'assets').exists(), 'failed build exposed evidence')
        self.assertFalse((self.page / 'player.html').exists(), 'failed build left the player live')
        index = self.page / 'index.html'
        if index.exists():
            self.assertIn('Proof failed', index.read_text())
            self.assertIn(gate, index.read_text())

    def test_passing_build_publishes_proof(self):
        built = self.build()
        self.assertEqual(built.returncode, 0, built.stderr)
        self.assertIn('proven end to end', (self.page / 'index.html').read_text())
        self.assertIn('WAKE-E2E-test', (self.page / 'assets/frames/frame-0001.txt').read_text())

    def test_late_control_pointer_withholds_all_excerpts_even_on_rebuild(self):
        built = self.build()
        self.assertEqual(built.returncode, 0, built.stderr)
        path = self.frames / 'frame-0001.txt'
        path.write_text(path.read_text() + '\nVecnet message available.\nFind msg_hold in thread thr_control')
        self.assert_failed_build('control frames')

    def test_contains_no_success_page_for_failed_lifecycle(self):
        path = self.evidence / '50-daemon.log'
        rows = path.read_text().splitlines()
        rows[2], rows[3] = rows[3], rows[2]  # reserved <-> attempting
        path.write_text('\n'.join(rows))
        self.assert_failed_build('ordered lifecycle')

    def test_duplicate_fetch_in_stub_history_is_not_hidden_by_selected_transcript(self):
        first, second = self.observations
        call = first['content'][0]
        duplicate = [dict(role='assistant', content=[call | dict(id='toolu_2', input=dict(
                         command=call['input']['command'] + ' '))]),
                     dict(role='user', content=[second['content'][0] | dict(tool_use_id='toolu_2')])]
        self.stub_requests(self.observations, [*self.observations, *duplicate])
        self.assert_failed_build('exactly-one fetch')

    def test_nonempty_ack_query_withholds_proof(self):
        self.put('73-hub-acks.json', [self.acknowledgement])
        self.assert_failed_build('hub acknowledgements')

    def test_wrong_control_final_state_withholds_proof(self):
        path = self.evidence / '82-crash-claim.json'
        claim = json.loads(path.read_text())
        claim['after_restart']['state'] = 'released'
        self.put(path.name, claim)
        self.assert_failed_build('control final states')

    def change_results(self, **changes):
        summary = json.loads((self.evidence / '98-summary.json').read_text())
        for name, change in changes.items():
            summary['results'][name] |= change
        self.put('98-summary.json', summary)

    def test_a_run_of_changed_code_withholds_proof(self):
        self.change_results(build=dict(modified=True))
        self.assert_failed_build('unchanged source')

    def test_each_control_has_its_heading(self):
        self.assertEqual(self.build().returncode, 0)
        controls = (self.page / 'index.html').read_text().partition('<dl>')[2].partition('</dl>')[0]
        self.assertEqual(re.findall(r'<(dt|dd)>', controls), ['dt', 'dd'] * controls.count('<dd>'))

    def test_provisioned_meta_withholds_proof(self):
        meta = json.loads((self.evidence / '00-run-meta.json').read_text())
        self.put('00-run-meta.json', meta | {'provisions': ['CLAUDE_CODE_VERSION=2.1.322']})
        self.assert_failed_build('no provision')

    def test_canary_env_on_daemon_withholds_proof(self):
        (self.evidence / '30-daemon-env.txt').write_text('HOME=/h\nVECNET_CLAUDE_DELIVERY_CANARY=1\n')
        self.assert_failed_build('no provision')

    def test_claim_before_baseline_withholds_proof(self):
        rows = list(self.log_rows)
        rows.insert(1, dict(msg='claude_delivery_claim_reserved', scope='test-scope', deliveryId='dly_early'))
        (self.evidence / '50-daemon.log').write_text(''.join(json.dumps(e) + '\n' for e in rows))
        self.assert_failed_build('baseline before any send')

    def test_pointered_backlog_withholds_proof(self):
        (self.frames / 'frame-0000.txt').write_text(harness.PREVIEW + '\nVecnet message available.\nFind msg_backlog in thread thr_x')
        self.assert_failed_build('control frames')

    def test_canary_off_claim_withholds_proof(self):
        doc = json.loads((self.evidence / '95-off-deliveries.json').read_text())
        doc['deliveries'].append(dict(delivery_id='dly_canary_off', state='reserved'))
        self.put('95-off-deliveries.json', doc)
        self.assert_failed_build('canary off')

    def test_kill_switch_admission_withholds_proof(self):
        self.put('101-kill-status.json', dict(mode='canary', canary_opt_in=True, build_check='disabled', reason=''))
        self.assert_failed_build('kill switch')

    def test_rebaseline_loop_withholds_proof(self):
        doc = json.loads((self.evidence / '75-rebaseline.json').read_text())
        doc['events'] = doc['events'] * 2
        self.put('75-rebaseline.json', doc)
        self.assert_failed_build('rejected-cursor rebaseline')

    def test_unreadable_config_gate(self):
        path = self.evidence / '111-unread-config.json'
        good = json.loads(path.read_text())
        for change in (dict(unreadable_seconds=3), dict(acked_cursor='e2.12'), dict(transcript_rows=[]), dict(events=good['events'][:2])):
            with self.subTest(change=change):
                self.put(path.name, good | change)
                self.assert_failed_build('unreadable config')

    def test_an_acked_wake_on_the_screen_withholds_proof(self):
        path = self.frames / 'frame-0002.txt'
        path.write_text(path.read_text() + '\nVecnet message available.\nFind msg_acked in thread thr_1')
        self.assert_failed_build('unreadable config')

    def test_a_wake_sent_after_its_control_withholds_proof(self):
        good = (self.evidence / '50-daemon.log').read_text()
        for wake in ('dly_waiting', 'dly_acked'):
            with self.subTest(wake=wake):
                (self.evidence / '50-daemon.log').write_text(good + json.dumps(self.sent(wake)) + '\n')
                self.assert_failed_build('unreadable config')

    def test_a_wake_sent_after_its_control_fails_the_run(self):
        self.finalize()
        for wake in ('dly_waiting', 'dly_acked'):
            with self.subTest(wake=wake), self.assertRaisesRegex(harness.Fail, wake):
                self.finalize(self.sent(wake))

    def sent(self, delivery_id):
        return dict(msg='claude_delivery_claim_attempting', scope='test-scope', deliveryId=delivery_id)

    def finalize(self, *late):
        """The last step of the run itself, on the same evidence and with more lines at the end of the daemon's log."""
        results = json.loads((self.evidence / '98-summary.json').read_text())['results']
        run = harness.Harness(Path('/repo'), self.run, Path('/nonexistent'), Path('/claude'), Path('/node'))
        run.logs.mkdir(exist_ok=True)
        (run.logs / 'daemon.log').write_text(''.join(
            json.dumps(row | dict(at='2026-11-19T00:00:00Z')) + '\n' for row in (*self.log_rows, *late)))
        run.transcript = run.logs / 'transcript'
        run.transcript.write_text(''.join(json.dumps(row) + '\n' for row in json.loads(
            (self.evidence / '60-transcript-rows.json').read_text())))
        run.results, run.unread_frame = results, 2
        run.frame_index = json.loads((self.frames / 'index.json').read_text())
        run.binding_key, run.generation = 'test-scope', 'test-gen'
        run.delivery_id, run.message_id, run.marker = 'dly_positive', 'msg_positive', 'WAKE-E2E-test'
        run.backlog_delivery, run.backlog_message = 'dly_backlog', 'msg_backlog'
        for name in ('hold', 'crash', 'cap', 'off', 'kill'):
            setattr(run, name + '_marker', name.upper() + '-E2E-test')
        with contextlib.redirect_stdout(io.StringIO()):
            run.finalize_proof()

    def test_skipped_prompts_gate(self):
        path = self.evidence / '121-bypass-accept.json'
        good = path.read_text()
        path.write_text(json.dumps(json.loads(good) | dict(transcript_rows=[])))
        self.assert_failed_build('skipped permission prompts')
        path.write_text(good)
        (self.evidence / '120-bypass-unset-screen.txt').write_text('an empty prompt')
        self.assert_failed_build('skipped permission prompts')

    def test_a_pointer_held_in_spite_of_accept_withholds_proof(self):
        for name in ('121-bypass-{}.json', '120-bypass-{}-screen.txt'):  # its files agree with each other
            shutil.copy(self.evidence / name.format('unset'), self.evidence / name.format('accept'))
        self.change_results(bypass=dict(accept=json.loads((self.evidence / '121-bypass-unset.json').read_text())))
        self.assert_failed_build('skipped permission prompts')

    def test_rebaseline_in_the_old_epoch_withholds_proof(self):
        doc = json.loads((self.evidence / '75-rebaseline.json').read_text())
        self.put('75-rebaseline.json', doc | {'stored_after': 'e1.9'})
        self.assert_failed_build('rejected-cursor rebaseline')

    def test_api_key_dialog_value_is_masked_in_published_frames(self):
        index = json.loads((self.frames / 'index.json').read_text())
        (self.frames / 'frame-0003.txt').write_text('Acknowledged.\n' + harness.PREVIEW + '\nDetected a custom API key\n  ANTHROPIC_API_KEY: sk-ant-...dummy-e2e-key\n')
        (self.frames / 'index.json').write_text(json.dumps(index + [dict(n=3, t=3, file='frame-0003.txt')]))
        summary = json.loads((self.evidence / '98-summary.json').read_text())
        self.put('98-summary.json', summary | dict(frames=4))
        built = self.build()
        self.assertEqual(built.returncode, 0, built.stderr)
        text = (self.page / 'assets/frames/frame-0003.txt').read_text()
        self.assertIn('ANTHROPIC_API_KEY: <redacted>', text)
        self.assertNotIn('dummy-e2e-key', text)
