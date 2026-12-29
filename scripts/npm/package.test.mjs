import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { chmod, copyFile, mkdir, mkdtemp, readFile, realpath, stat, writeFile } from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { installPackage, manifest, removeFixture, root, scratch, tarball, windows } from './package-fixture.mjs';
import { nativeTargets } from './platforms.mjs';

const commands = ['vecnet', 'vecnet-hub'];
// What the wrapper tests need: they bring a program of their own.
const wrapper = ['package/package.json', 'package/bin'];

test('release contains only runtime files and complete native binaries', async t => {
  const packed = execFileSync('tar', ['-tzf', tarball], { encoding: 'utf8' }).trim().split(/\r?\n/).sort();
  const binaries = nativeTargets.flatMap(({ platform, suffix }) => commands.map(command => `native/${platform}/${command}${suffix}`));
  const expected = [
    'package.json', 'README.md', 'BUILD_INFO.json', 'THIRD_PARTY_NOTICES.txt',
    'bin/run.cjs', 'bin/vecnet.cjs', 'bin/vecnet-hub.cjs', ...binaries,
  ].map(file => `package/${file}`).sort();
  const runtime = packed.filter(file => file.startsWith('package/connectors/'));
  for (const file of runtime) assert.match(file, /^package\/connectors\/(launcher|hub-client)\/(package\.json|src\/[A-Za-z0-9_./-]+\.ts|schema\/launch-(input|permission|question|answers|approval-closed)\.v1\.schema\.json|systemd\/vecnet-launcher-profile\.service\.in)$/);
  assert.deepEqual(packed.filter(file => !file.startsWith('package/connectors/')), expected);
  const extracted = await mkdtemp(path.join(scratch, 'vecnet-npm-inspect-'));
  t.after(() => removeFixture(extracted));
  execFileSync('tar', ['-xzf', tarball, '-C', extracted]);
  const contents = path.join(extracted, 'package');
  const packedManifest = JSON.parse(await readFile(path.join(contents, 'package.json'), 'utf8'));
  assert.equal(packedManifest.name, 'vecnet');
  assert.equal(packedManifest.version, manifest.version);
  assert.deepEqual(packedManifest.os, ['linux', 'win32']);
  assert.deepEqual(packedManifest.cpu, ['x64', 'arm64']);
  const metadata = JSON.parse(await readFile(path.join(contents, 'BUILD_INFO.json'), 'utf8'));
  assert.equal(metadata.version, manifest.version);
  assert.deepEqual(Object.keys(metadata.binaries).sort(), binaries.sort());
  for (const file of binaries) {
    const bytes = await readFile(path.join(contents, file));
    assert.equal(createHash('sha256').update(bytes).digest('hex'), metadata.binaries[file], file);
    if (!windows) assert.ok((await stat(path.join(contents, file))).mode & 0o111, file + ' is executable');
    if (file.includes('/linux-')) {
      assert.equal(bytes.subarray(0, 4).toString('hex'), '7f454c46', file + ' ELF signature');
      assert.equal(bytes.readUInt16LE(18), file.includes('-x64/') ? 62 : 183, file + ' ELF machine');
    } else {
      assert.equal(bytes.subarray(0, 2).toString(), 'MZ', file + ' DOS signature');
      const pe = bytes.readUInt32LE(0x3c);
      assert.equal(bytes.subarray(pe, pe + 4).toString('hex'), '50450000', file + ' PE signature');
      assert.equal(bytes.readUInt16LE(pe + 4), file.includes('-x64/') ? 0x8664 : 0xaa64, file + ' PE machine');
    }
  }
  assert.equal(packedManifest.scripts, undefined, 'installation needs no lifecycle scripts');
  assert.equal(packedManifest.dependencies, undefined, 'runtime has no npm dependencies');
  const notices = await readFile(path.join(contents, 'THIRD_PARTY_NOTICES.txt'), 'utf8');
  assert.match(notices, /modernc\.org\/sqlite/);
  assert.match(notices, /github\.com\/charmbracelet\/x\/windows/, 'Windows-only linked dependencies are licensed');
  assert.match(notices, /copyright/i);
});

test('packed npm installation runs both commands and exchanges messages through its hub', { timeout: 180_000 }, async t => {
  const { temporary, prefix, env, cli, hubBin, state, phase, run, mustRun, startHub } = await installPackage(t, 'packed commands');
  // npm must also have generated the public command shims.
  for (const command of commands) {
    const shim = windows ? path.join(prefix, command + '.cmd') : path.join(prefix, 'bin', command);
    assert.ok((await stat(shim)).isFile(), command + ' npm command shim exists');
    if (windows) {
      // This command line is constant, with no caller-controlled shell text.
      // npm's generated .cmd shim requires cmd.exe; all actual CLI arguments
      // below go straight to Node/the native executable instead.
      const output = execFileSync(path.join(env.SystemRoot || env.SYSTEMROOT || 'C:\\Windows', 'System32', 'cmd.exe'),
        ['/d', '/s', '/c', command + ' --version'], { cwd: temporary, env, encoding: 'utf8', timeout: 15_000, windowsHide: true });
      assert.equal(output.trim(), command + ' ' + manifest.version);
    } else assert.equal(execFileSync(shim, ['--version'], { cwd: temporary, env, encoding: 'utf8', timeout: 15_000 }).trim(), command + ' ' + manifest.version);
  }
  for (const [binary, command] of [[cli, 'vecnet'], [hubBin, 'vecnet-hub']]) {
    assert.equal(mustRun(binary, ['--version']).trim(), `${command} ${manifest.version}`);
  }
  assert.match(mustRun(cli, ['help']), /usage: vecnet/);
  assert.equal(run(cli, ['--definitely-invalid-flag']).status, 1, 'native usage exit code passes through');
  assert.match(run(hubBin, ['--help']).stderr, /data-dir/, 'hub arguments reach the native binary');
  phase('shims and wrapper');

  const { base, dataDir, operatorConfig } = await startHub(hubBin);
  const health = await fetch(`${base}/healthz`, { signal: AbortSignal.timeout(5000) });
  assert.equal(health.status, 200);
  await health.text();
  const ui = await fetch(`${base}/ui/`, { signal: AbortSignal.timeout(5000) });
  assert.equal(ui.status, 200);
  assert.match(await ui.text(), /<html/);

  const users = [];
  for (const name of ['sender', 'receiver']) {
    const added = JSON.parse(mustRun(cli, ['--net', 'op', '--json', 'peer', 'add', '--kind', 'session', '--name', name], {
      env: { ...env, VECNET_CONFIG: operatorConfig },
    }));
    const userEnv = { ...env, VECNET_CONFIG: path.join(temporary, `${name}.toml`) };
    mustRun(cli, ['enrol', '--hub', base, '--token', '-', '--profile', name], {
      env: userEnv, input: `${added.enrol_token}\n`,
    });
    users.push({ name, id: added.peer_id, env: userEnv });
  }
  const [sender, receiver] = users;
  const message = 'hello from npm with spaces & | ^ %PATH% "quotes" $(echo not-a-shell)';
  const sent = JSON.parse(mustRun(cli, ['--net', sender.name, '--json', 'send', receiver.id, message, '--hold'], { env: sender.env }));
  const inbox = JSON.parse(mustRun(cli, ['--net', receiver.name, '--json', 'inbox'], { env: receiver.env }));
  assert.ok(inbox.events.some(event => event.data?.message?.message_id === sent.message_id && event.data.message.content.text === message));
  // A command spends 200 ms at most on the registration, and on a slow machine git alone
  // can take longer. The next command tries again, so go on using the CLI for a while.
  const projectRoot = await realpath(temporary);
  const registered = () => JSON.parse(mustRun(cli, ['projects', 'list', '--json']))
    .find(entry => windows ? entry.root.toLowerCase() === projectRoot.toLowerCase() : entry.root === projectRoot);
  const more = [], until = performance.now() + 15_000;
  let project = registered();
  while (!project && performance.now() < until) {
    const started = performance.now();
    mustRun(cli, ['--net', receiver.name, '--json', 'inbox'], { env: receiver.env });
    more.push(Math.round(performance.now() - started));
    project = registered();
  }
  if (more.length) console.error(`packed commands: ${more.length} more until the project was registered, in ms: ${more.join(' ')}`);
  assert.ok(project, 'packed CLI ordinary use registers the disposable project');
  assert.equal(project.observed_version, manifest.version, 'installed native CLI records the npm release version');
  phase('messages');

  await state.stopHub();
  await assert.rejects(fetch(base + '/healthz', { signal: AbortSignal.timeout(2000) }), 'shutdown leaves no native hub listening');
  assert.match(mustRun(hubBin, ['init', '--data-dir', dataDir, '--operator-name', 'npm-smoke']), /already initialised/, 'database is reusable after shutdown');
  phase('shutdown');
  state.completed = true;
});

test('real native wrapper preserves arguments and arbitrary nonzero exit codes', async t => {
  const fixture = await mkdtemp(path.join(os.tmpdir(), 'vecnet npm native child & '));
  t.after(() => removeFixture(fixture));
  execFileSync('tar', ['-xzf', tarball, '-C', fixture, ...wrapper]);
  const binary = path.join(fixture, 'package', 'native', process.platform + '-' + process.arch, 'vecnet' + (windows ? '.exe' : ''));
  await mkdir(path.dirname(binary), { recursive: true });
  await copyFile(process.execPath, binary);
  await chmod(binary, 0o755);
  const args = ['a b', 'c&d', 'e|f', '%PATH%', 'a"b', '$(echo no-shell)', 'trailing\\'];
  const result = spawnSync(process.execPath, [path.join(fixture, 'package', 'bin', 'vecnet.cjs'), '-e',
    'console.log(JSON.stringify(process.argv.slice(1))); process.exit(37);', '--', ...args], {
    encoding: 'utf8', timeout: 10000, windowsHide: true,
  });
  assert.equal(result.status, 37, result.stderr || result.error?.message);
  assert.deepEqual(JSON.parse(result.stdout), args);
});

test('wrapper preserves failure when a native process is killed by SIGPIPE', { skip: windows ? 'POSIX signals; Windows process-tree shutdown is tested in the live installation test' : false }, async t => {
  const fixture = await mkdtemp(path.join(os.tmpdir(), 'vecnet-npm-signal-'));
  t.after(() => removeFixture(fixture));
  execFileSync('tar', ['-xzf', tarball, '-C', fixture, ...wrapper]);
  const binary = path.join(fixture, 'package', 'native', `${process.platform}-${process.arch}`, 'vecnet');
  await mkdir(path.dirname(binary), { recursive: true });
  await writeFile(binary, '#!/bin/sh\nkill -PIPE "$$"\n', { mode: 0o755 });
  const result = spawnSync(process.execPath, [path.join(fixture, 'package', 'bin', 'vecnet.cjs')], {
    encoding: 'utf8', timeout: 5000,
  });
  assert.ok(result.signal === 'SIGPIPE' || result.status === 141, `unexpected wrapper exit ${result.status}/${result.signal}: ${result.stderr}`);
});


test('npm package includes complete launcher runtime and dynamic builtins', async t => {
  const extracted = await mkdtemp(path.join(os.tmpdir(),'vecnet-npm-launcher-assets-'));
  t.after(() => removeFixture(extracted));
  execFileSync('tar',['-xzf',tarball,'-C',extracted,'package/BUILD_INFO.json','package/connectors']);
  const contents = path.join(extracted,'package');
  const metadata = JSON.parse(await readFile(path.join(contents,'BUILD_INFO.json'),'utf8'));
  assert.equal(metadata.launcher?.entry,'connectors/launcher/src/main.ts');
  for (const file of ['src/main.ts','src/daemon.ts','src/plugins.ts','src/backends/t3/index.ts','src/backends/paseo/index.ts','src/backends/codex-app-server/index.ts','src/backends/acp/index.ts','systemd/vecnet-launcher-profile.service.in']) {
    const key='connectors/launcher/'+file;
    assert.ok(metadata.launcher.assets[key],'missing launcher asset '+key);
    assert.deepEqual(await readFile(path.join(contents,key)),await readFile(path.join(root,key)),'exact shipped source '+key);
  }
  for (const [file,digest] of Object.entries(metadata.launcher.assets)) {
    assert.equal(createHash('sha256').update(await readFile(path.join(contents,file))).digest('hex'),digest,file);
  }
  const packed = execFileSync('tar',['-tzf',tarball],{encoding:'utf8'}).trim().split(/\r?\n/);
  const runtime = packed.filter(file=>file.startsWith('package/connectors/')).map(file=>file.slice('package/'.length)).sort();
  assert.deepEqual(runtime,[...new Set([...Object.keys(metadata.launcher.assets)])].sort(),'every runtime artifact has recorded provenance');
});
