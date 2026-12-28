import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { chmod, copyFile, lstat, mkdir, readFile, stat, writeFile } from 'node:fs/promises';
import path from 'node:path';
import test from 'node:test';
import { installPackage, root, windows } from './package-fixture.mjs';

// In a file of its own so that CI can give it a step of its own. In one step with
// package.test.mjs it came too close to the 60 seconds on a slow Windows ARM runner.
test('packed npm installation installs a launcher from its own files', { timeout: 180_000 }, async t => {
  const { temporary, env, installedRoot, cli, native, state, phase, run, mustRun, diagnose, startHub } = await installPackage(t, 'packed launcher');
  const { base, operatorConfig } = await startHub(native.hub);

  // Bootstrap using only the actually npm-installed CLI and assets, outside
  // the checkout. Linux fakes systemctl; Windows registers a real, disabled
  // per-user task, so no background agent survives this test.
  const added = JSON.parse(mustRun(native.cli, ['--net', 'op', '--json', 'peer', 'add', '--kind', 'launcher', '--name', 'packed-launcher'], {
    env: { ...env, VECNET_CONFIG: operatorConfig },
  }));
  const launcherEnv = { ...env, VECNET_CONFIG: path.join(temporary, 'launcher.toml') };
  // Hosted toolcaches may have writable ancestors. Install a byte-identical
  // real Node in our private fixture rather than weakening executable checks.
  const nodeDir = path.join(temporary, 'private node');
  await assert.rejects(lstat(nodeDir), { code: 'ENOENT' }, 'private Node directory must be fresh');
  mustRun(native.cli, ['local-platform', 'mkdir-private', nodeDir]);
  const node = path.join(nodeDir, windows ? 'node.exe' : 'node');
  // Inheriting a private DACL does not set TokenUser ownership on elevated
  // Windows tokens. Seed an empty native-owned file within this fresh private
  // directory, then populate that same file without creating or replacing it.
  await assert.rejects(lstat(node), { code: 'ENOENT' }, 'private Node target must be fresh');
  mustRun(native.cli, ['local-platform', 'write-private', node], { input: '' });
  mustRun(native.cli, ['local-platform', 'check-private', node]);
  const emptyNode = await stat(node, { bigint: true });
  assert.equal(emptyNode.size, 0n, 'native private seed is empty');
  const nodeBytes = await readFile(process.execPath);
  await writeFile(node, nodeBytes, { flag: 'r+' });
  if (!windows) await chmod(node, 0o500);
  const populatedNode = await stat(node, { bigint: true });
  assert.equal(populatedNode.dev, emptyNode.dev, 'Node population preserves the private file device');
  assert.equal(populatedNode.ino, emptyNode.ino, 'Node population preserves the native-owned file');
  mustRun(native.cli, ['local-platform', 'check-private', node]);
  assert.ok(nodeBytes.equals(await readFile(node)), 'private Node preserves the actual executable bytes');
  const nodeProbe = JSON.parse(execFileSync(node, ['-e',
    'console.log(JSON.stringify({execPath:process.execPath,version:process.version}))'], {
    cwd: temporary, env: launcherEnv, encoding: 'utf8', timeout: 10_000, windowsHide: true,
  }));
  assert.equal(nodeProbe.execPath, node);
  assert.equal(nodeProbe.version, process.version, 'private executable runs the real Node runtime');
  phase('private Node');
  const managerDir = path.join(temporary, 'fake-manager'), managerLog = path.join(temporary, 'manager.log');
  await mkdir(managerDir, { mode: 0o700 });
  if (!windows) await writeFile(path.join(managerDir, 'systemctl'), '#!/bin/sh\nprintf \'%s\\n\' "$*" >> "$LAUNCHER_MANAGER_LOG"\n', { mode: 0o700 });
  launcherEnv.PATH = managerDir + path.delimiter + nodeDir + path.delimiter + env.PATH;
  launcherEnv.LAUNCHER_MANAGER_LOG = managerLog;
  launcherEnv.VECNET_BIN = native.cli;
  const repo = path.join(temporary, 'launcher repo with spaces');
  execFileSync('git', ['init', '-q', repo], { cwd: temporary, env: launcherEnv });
  execFileSync('git', ['-C', repo, '-c', 'user.name=Package test', '-c', 'user.email=package@example.invalid', 'commit', '--allow-empty', '-qm', 'initial'], { cwd: temporary, env: launcherEnv });
  mustRun(native.cli, ['enrol', '--hub', base, '--token', '-', '--profile', 'packed-launcher'], { env: launcherEnv, input: added.enrol_token + '\n' });
  mustRun(native.cli, ['--net', 'packed-launcher', 'launcher', 'setup', '--project', 'packed', '--repo', repo, '--base-ref', 'HEAD', '--write'], { env: launcherEnv });
  phase('enrol and setup');
  const installArgs = ['--net', 'packed-launcher', 'launcher', 'install', '--node', node];
  const plan = JSON.parse(mustRun(native.cli, installArgs, { env: launcherEnv }));
  assert.equal(plan.runtime.node, node, 'preview pins the private Node through the real ancestry checks');
  assert.equal(plan.runtime.source, installedRoot, 'installed executable discovers its own package outside the checkout');
  await assert.rejects(readFile(managerLog), { code: 'ENOENT' }, 'preview must not touch the manager');
  if (!windows) {
    // Model the hosted toolcache permission failure without relying on /opt
    // or changing any shared directory. Safe executable bytes are insufficient
    // when an ancestor can be replaced by another user. Mode 0770 would not do:
    // the group can be the user's own, which is accepted.
    const writable = path.join(temporary, 'writable toolcache');
    const unsafeBin = path.join(writable, 'bin');
    await mkdir(unsafeBin, { recursive: true, mode: 0o700 });
    const unsafeNode = path.join(unsafeBin, 'node');
    await copyFile(node, unsafeNode);
    await chmod(writable, 0o777);
    const refused = run(native.cli, [...installArgs.slice(0, -1), unsafeNode, '--write'], { env: launcherEnv });
    assert.equal(refused.status, 1, 'install rejects a real Node below writable ancestry');
    assert.ok(refused.stderr.includes(`launcher directory ${writable}: unsafe writable launcher path`), refused.stderr);
    await assert.rejects(readFile(managerLog), { code: 'ENOENT' }, 'unsafe Node must not touch the manager');
    await assert.rejects(readFile(plan.unit_path), { code: 'ENOENT' }, 'unsafe Node must not publish a unit');
  }
  phase('launcher preview');
  let taskName;
  if (windows) {
    taskName = JSON.parse(plan.unit).name;
    assert.match(taskName, /^vecnet-launcher-p-[a-f0-9]{16}$/);
    // Set cleanup before publication to cover partial installations as well.
    state.cleanupTask = () => {
      const removed = spawnSync('schtasks.exe', ['/Delete', '/TN', taskName, '/F'], { encoding: 'utf8', windowsHide: true });
      assert.equal(removed.status, 0, 'remove disposable launcher task: ' + removed.stderr);
    };
  }
  const writeArgs = [...installArgs, '--write', ...(windows ? [] : ['--enable', '--start'])];
  // Through the wrapper, as a user installs it. The other calls start the native
  // binary directly: the wrapper has its own tests in package.test.mjs.
  // On Windows the command gives one call of the Task Scheduler 20 s. It gets more than that here, so that it can say what was slow.
  const installed = JSON.parse(mustRun(cli, writeArgs, { env: launcherEnv, timeout: 30_000 }));
  phase('launcher install');
  assert.equal(installed.runtime.node, node);
  assert.ok(installed.runtime.entry.startsWith(launcherEnv.XDG_DATA_HOME + path.sep));
  if (windows) {
    const state = JSON.parse(mustRun(native.cli, ['--net', 'packed-launcher', 'launcher', 'status'], { env: launcherEnv }));
    assert.equal(state.manager, 'windows-task-scheduler');
    assert.equal(state.installed, true);
    assert.equal(state.active, 'inactive');
    assert.equal(state.enabled, 'disabled', 'package smoke must not enable a logon task');
  } else assert.match(await readFile(managerLog, 'utf8'), /--user daemon-reload\n--user enable vecnet-launcher-.*\.service\n--user restart vecnet-launcher-.*\.service\n/);
  phase('launcher status');
  const unit = await readFile(installed.unit_path, 'utf8');
  if (windows) {
    const task = JSON.parse(unit);
    assert.equal(task.executable, node);
    assert.ok(task.args.includes(installed.runtime.entry), 'task executes the private installed snapshot');
    assert.equal(task.environment.VECNET_BIN, launcherEnv.VECNET_BIN);
  } else {
    assert.ok(unit.includes(node), 'service executes the private Node');
    assert.ok(unit.includes(installed.runtime.entry), 'service executes the private installed snapshot');
  }
  // A developer's inherited PATH may contain a toolchain in the checkout;
  // runtime code must still come only from the installed package.
  const escaped = value => windows ? JSON.stringify(value).slice(1, -1) : value;
  const runtimeUnit = [node, launcherEnv.PATH].reduce((text, tool) => text.replaceAll(escaped(tool), '<trusted-tool>'), unit);
  assert.ok(!runtimeUnit.includes(escaped(root)), 'manager runtime must not reference the source checkout');
  const builtins = JSON.parse(await readFile(path.join(installedRoot, 'BUILD_INFO.json'), 'utf8')).launcher.backends;
  for (const id of ['t3', 'paseo', 'codex-app-server', 'acp']) assert.ok(builtins.includes(id));
  const graph = execFileSync(node, ['--disable-warning=ExperimentalWarning', '--input-type=module', '-e',
    'import {pathToFileURL} from "node:url"; import path from "node:path"; const ids=JSON.parse(process.argv[2]); for (const id of ids) { const m=await import(pathToFileURL(path.join(process.argv[1],"connectors/launcher/src/backends",id,"index.ts"))); const plugin=m.default ?? Object.values(m).find(p=>p?.id===id); if(plugin?.id!==id) throw new Error("wrong backend"); } console.log(JSON.stringify(ids));',
    installed.runtime.snapshot, JSON.stringify(builtins)], { cwd: temporary, env: launcherEnv, encoding: 'utf8', timeout: 10000, windowsHide: true });
  assert.deepEqual(JSON.parse(graph), builtins);
  const checked = run(native.cli, ['--net', 'packed-launcher', 'launcher', 'check'], { env: launcherEnv });
  assert.equal(checked.status, 1, 'missing private Codex endpoint is an unhealthy backend, not a module/config failure');
  if (!/^\s*\{/.test(checked.stdout)) diagnose(native.cli, checked, { env: launcherEnv });
  assert.match(checked.stdout, /^\s*\{/, 'launcher check must return its backend report: ' + checked.stderr);
  const report = JSON.parse(checked.stdout);
  assert.equal(report.backends.length, 1);
  assert.equal(report.backends[0].id, 'codex-app-server');
  assert.equal(report.backends[0].ok, false);
  assert.deepEqual(report.backends[0].presets, ['default']);
  assert.deepEqual(report.backends[0].permission_modes, ['read-only', 'ask', 'auto', 'full-access']);
  phase('launcher check');
  const managerState = () => windows
    ? execFileSync('schtasks.exe', ['/Query', '/TN', taskName, '/XML'], { encoding: 'utf8', windowsHide: true })
    : readFile(managerLog, 'utf8');
  const managerBefore = await managerState(), unitBefore = await readFile(installed.unit_path, 'utf8');
  const changedModule = path.join(installedRoot, 'connectors/launcher/src/backends/codex-app-server/index.ts');
  await writeFile(changedModule, (await readFile(changedModule, 'utf8')) + '\n// changed after packaging\n');
  const refused = run(native.cli, writeArgs, { env: launcherEnv });
  assert.notEqual(refused.status, 0, 'changed packaged source must not become an installed runtime');
  assert.match(refused.stderr, /packaged launcher asset digest mismatch/);
  assert.equal(await managerState(), managerBefore, 'digest refusal must not change the manager');
  assert.equal(await readFile(installed.unit_path, 'utf8'), unitBefore, 'digest refusal must not publish a unit');
  phase('refused install');
  await state.stopHub();
  phase('shutdown');
  state.completed = true;
});
