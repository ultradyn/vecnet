import importlib.util
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest


SCRIPT = Path(__file__).with_name('install-codex-delivery.py')
spec = importlib.util.spec_from_file_location('installer', SCRIPT)
installer = importlib.util.module_from_spec(spec)
spec.loader.exec_module(installer)


class Installation(unittest.TestCase):
    def test_systemd_escaping(self):
        self.assertEqual(installer.unit_quote('/home/a%u/"x"'), '"/home/a%%u/\\"x\\""')

    def test_unit_keeps_dollar_signs_in_paths(self):
        with tempfile.TemporaryDirectory() as temporary:
            home = Path(temporary) / 'home $HOME %h'
            node = Path(temporary) / 'a ${NODE} $x %n/node'
            home.mkdir()
            node.parent.mkdir()
            node.write_text(f'#!/bin/sh\nexec "{shutil.which("node")}" "$@"\n')
            node.chmod(0o700)
            result = subprocess.run([
                'python3', str(SCRIPT), '--binary', str(node), '--node', str(node),
            ], env={**os.environ, 'HOME': str(home)}, capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            unit = home / '.config/systemd/user/vecnet-codex-delivery.service'
            lines = unit.read_text().splitlines()
            start, = (line for line in lines if line.startswith('ExecStart='))
            # systemd expands $ in the arguments, and neither in the program path nor in Environment=.
            self.assertTrue(start.startswith('ExecStart="' + str(node).replace('%', '%%') + '" '), start)
            self.assertIn(' "' + str(home).replace('%', '%%').replace('$', '$$') + '/.local/share/vecnet-codex/', start)
            self.assertIn('Environment="HOME=' + str(home).replace('%', '%%') + '"', lines)
            self.verify_program(unit, node)

    def test_refuses_node_paths_that_systemd_does_not_start(self):
        with tempfile.TemporaryDirectory() as temporary:
            home = Path(temporary) / 'home'
            home.mkdir()

            def install(node):
                return subprocess.run([
                    'python3', str(SCRIPT), '--binary', str(node), '--node', str(node), '--install-cli',
                ], env={**os.environ, 'HOME': str(home)}, capture_output=True, text=True)

            for directory, name in (('a "q" b', 'a quote (")'), ("it's", "an apostrophe (')"), ('b\\s', 'a backslash (\\)'),
                                    ('a tab\there', 'a control character'), ('del\x7fete', 'a control character'), ("it's\x1b[2J", "an apostrophe (')")):
                node = Path(temporary) / directory / 'node'
                node.parent.mkdir()
                node.write_text(f'#!/bin/sh\nexec "{shutil.which("node")}" "$@"\n')
                node.chmod(0o700)
                link = node.parent.with_name(f'link to {len(name)} {len(directory)}')  # the unit names what it points to
                link.symlink_to(node)
                for given in (node, link):
                    with self.subTest(given=given.name, directory=directory):
                        result = install(given)
                        self.assertEqual(result.returncode, 2, result.stdout)
                        shown = str(node) if str(node).isprintable() else repr(str(node))
                        for want in (name, f'program: {shown};', 'nothing was installed', 'Pass a Node'):
                            self.assertIn(want, result.stderr)
                        self.assertTrue(result.stderr.replace('\n', '').isprintable(), repr(result.stderr))
                        self.assertEqual(list(home.iterdir()), [])

            link = Path(temporary) / 'b\\s' / 'link'
            link.symlink_to(shutil.which('node'))
            result = install(link)
            self.assertEqual(result.returncode, 0, result.stderr)

    def verify_program(self, unit, node):
        """systemd's own parser, without the user's manager, has to find the program."""
        analyze = shutil.which('systemd-analyze')
        if not analyze:
            self.skipTest('no systemd-analyze')
        with tempfile.TemporaryDirectory() as directory:
            def verify(text):
                file = Path(directory) / 'vecnet-test.service'
                file.write_text(text)
                return subprocess.run([analyze, '--user', '--man=no', 'verify', str(file)], env={
                    'PATH': os.environ['PATH'], 'LC_ALL': 'C', 'HOME': directory, 'XDG_CONFIG_HOME': directory,
                    'XDG_DATA_HOME': directory, 'XDG_RUNTIME_DIR': directory,
                    'SYSTEMD_UNIT_PATH': directory + ':/usr/lib/systemd/user',
                }, capture_output=True, text=True).stderr  # its exit status also judges the host's own units
            missing = 'is not executable'
            if missing not in verify('[Service]\nExecStart=/nonexistent/node\n'):
                self.skipTest('systemd-analyze does not look for the program here')
            self.assertNotIn(missing, verify(unit.read_text()))

    def test_refuses_distribution_node_without_typescript_before_installing(self):
        with tempfile.TemporaryDirectory() as temporary:
            home = Path(temporary)
            node = home / 'node'
            node.write_text('#!/bin/sh\nif [ "$1" = "--version" ]; then echo v22.22.1; else exit 1; fi\n')
            node.chmod(0o700)
            result = subprocess.run([
                'python3', str(SCRIPT), '--binary', str(node), '--node', str(node),
            ], env={**os.environ, 'HOME': str(home)}, capture_output=True, text=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn('TypeScript and SQLite support', result.stderr)
            self.assertFalse((home / '.local').exists())

    def test_staging_preserves_state_and_saves_previous_cli(self):
        with tempfile.TemporaryDirectory(prefix='vecnet install % ') as temporary:
            home = Path(temporary)
            binary = home / 'new-vecnet'
            binary.write_text('#!/bin/sh\nexit 0\n')
            binary.chmod(0o700)
            installed = home / '.local/bin/vecnet'
            installed.parent.mkdir(parents=True)
            installed.write_text('previous binary')
            authority = home / '.local/state/vecnet/codex/bindings.json'
            authority.parent.mkdir(parents=True)
            authority.write_text('preserve even corrupt state')
            result = subprocess.run([
                'python3', str(SCRIPT), '--binary', str(binary),
                '--node', shutil.which('node'), '--install-cli',
            ], env={**os.environ, 'HOME': str(home)}, capture_output=True, text=True)
            self.assertEqual(result.returncode, 0, result.stderr)
            self.assertEqual(authority.read_text(), 'preserve even corrupt state')
            self.assertEqual(installed.read_bytes(), binary.read_bytes())
            backups = list(installed.parent.glob('vecnet.before-codex-*'))
            self.assertEqual(len(backups), 1)
            self.assertEqual(backups[0].read_text(), 'previous binary')
            unit = home / '.config/systemd/user/vecnet-codex-delivery.service'
            self.assertIn('%%', unit.read_text())
            self.assertEqual(unit.stat().st_mode & 0o777, 0o600)
            self.assertFalse((unit.parent / 'default.target.wants').exists())
            self.assertEqual(len(list((home / '.local/share/vecnet-codex').glob('*/connectors/launcher/src/codex/delivery-main.ts'))), 1)

    def test_same_build_can_be_staged_again_while_it_runs(self):
        with tempfile.TemporaryDirectory() as temporary:
            home = Path(temporary)
            binary = home / 'new-vecnet'
            # A script would not do: only a running executable refuses to be opened.
            shutil.copy2(sys.executable, binary)
            command = ['python3', str(SCRIPT), '--binary', str(binary), '--node', shutil.which('node')]
            environment = {**os.environ, 'HOME': str(home)}
            subprocess.run(command, env=environment, capture_output=True, check=True)
            staged, = (home / '.local/share/vecnet-codex').glob('*/vecnet')
            entry = staged.parent / 'connectors/launcher/src/codex/delivery-main.ts'
            damaged = staged.parent / 'connectors/launcher/package.json'
            source = damaged.read_bytes()
            damaged.write_bytes(source[:10])
            staged.chmod(0o755)
            before = entry.stat()
            child = subprocess.Popen([str(staged), '-c', 'import sys; print("up", flush=True); sys.stdin.read()'],
                                     env={**environment, 'PYTHONHOME': sys.base_prefix},
                                     stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
            try:
                self.assertEqual(child.stdout.readline(), 'up\n')
                result = subprocess.run(command, env=environment, capture_output=True, text=True)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIsNone(child.poll())
            finally:
                child.communicate('')
            self.assertEqual((entry.stat().st_ino, entry.stat().st_mtime_ns), (before.st_ino, before.st_mtime_ns))
            self.assertEqual(damaged.read_bytes(), source)
            self.assertEqual(staged.stat().st_mode & 0o777, 0o700)
            self.assertEqual([p for p in staged.parent.rglob('*') if '.before-codex-' in p.name or p.name.startswith('tmp')], [])



if __name__ == '__main__':
    unittest.main()
