import { symlinkSync, writePrivate, makePrivateDirectory, removeTree } from './fixtures/platform.ts';
import { test } from 'node:test';
import assert from 'node:assert/strict';
import childProcess, { spawn } from 'node:child_process';
import { EventEmitter, once } from 'node:events';
import { PassThrough } from 'node:stream';
import fs from 'node:fs';
import { syncBuiltinESMExports } from 'node:module';
import { mkdtempSync, readFileSync, existsSync, renameSync, statSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { openStatusPublisher, windowsLock } from '../src/codex/connector-status.ts';

const moduleUrl = new URL('../src/codex/connector-status.ts', import.meta.url).href;
test('readiness lock excludes another process and releases on process death', async t => {
  const root = mkdtempSync(join(tmpdir(), 'vn-cs-')), dir = join(root, 'private'), path = join(dir, 'bindings');
  t.after(() => removeTree(root));
  makePrivateDirectory(dir);
  writePrivate(path, '{}');
  const child = spawn(process.execPath, ['--disable-warning=ExperimentalWarning', '--input-type=module', '-e', `
    import { openStatusPublisher } from ${JSON.stringify(moduleUrl)};
    const publisher = await openStatusPublisher(process.argv[1], (process.geteuid?.() ?? -1));
    if (!publisher) process.exit(2);
    publisher.publish(0, []);
    process.stdout.write('ready');
    process.stdin.resume();
  `, path], { stdio: ['pipe', 'pipe', 'pipe'] });
  t.after(() => child.kill('SIGKILL'));
  const closed = once(child, 'close');
  const ready = await Promise.race([once(child.stdout, 'data'), closed.then(() => { throw new Error('publisher exited'); })]);
  assert.equal(String(ready[0]), 'ready');
  const alias = process.platform === 'win32' ? path.toUpperCase() : join(dir, 'alias');
  if (process.platform !== 'win32') symlinkSync(path, alias);
  assert.equal(await openStatusPublisher(alias, (process.geteuid?.() ?? -1)), undefined, 'canonical authority aliases share the lock');
  const original = readFileSync(path + '.status.json', 'utf8');
  child.kill('SIGKILL'); await closed;
  const next = await openStatusPublisher(path, (process.geteuid?.() ?? -1));
  assert.ok(next, 'OS releases crashed owner lock');
  try {
    next.publish(10_000, []);
    assert.notEqual(readFileSync(path + '.status.json', 'utf8'), original);
    if (process.platform !== 'win32') assert.equal(statSync(path + '.status.json').mode & 0o777, 0o600);
  } finally { await next.close(); }
  assert.equal(existsSync(path + '.status.json'), false);
});

test('stop never deletes a replacement status file owned by someone else', async t => {
  const root = mkdtempSync(join(tmpdir(), 'vn-cs-')), dir = join(root, 'private'), path = join(dir, 'bindings');
  t.after(() => removeTree(root));
  makePrivateDirectory(dir);
  writePrivate(path, '{}');
  const publisher = await openStatusPublisher(path, (process.geteuid?.() ?? -1)); assert.ok(publisher);
  try {
    publisher.publish(0, []);
    const original = statSync(path + '.status.json', { bigint: true });
    writePrivate(path + '.replacement', 'replacement');
    renameSync(path + '.replacement', path + '.status.json');
    const replacement = statSync(path + '.status.json', { bigint: true });
    assert.notEqual(replacement.ino, original.ino, 'replacement must have a distinct exact file ID');
    await publisher.close(); await publisher.close();
    assert.equal(readFileSync(path + '.status.json', 'utf8'), 'replacement');
  } finally { await publisher.close(); }
});

test('stop preserves a replacement whose 64-bit file ID rounds to the old owner ID', async t => {
  const root = mkdtempSync(join(tmpdir(), 'vn-cs-')), dir = join(root, 'private'), path = join(dir, 'bindings');
  t.after(() => removeTree(root));
  makePrivateDirectory(dir); writePrivate(path, '{}');
  // NTFS file IDs are uint64. Keep real files, locks, publication and rename;
  // model only IDs that cannot be represented exactly by number-valued Stats.
  const originalId = 2n ** 60n, replacementId = originalId + 1n;
  assert.equal(Number(originalId), Number(replacementId));
  let identity = originalId;
  const lstat = fs.lstatSync;
  const mock = t.mock.method(fs, 'lstatSync', (...args: Parameters<typeof lstat>) => {
    const st = Reflect.apply(lstat, fs, args);
    if (args[0] !== path + '.status.json') return st;
    return Object.assign(Object.create(Object.getPrototypeOf(st)), st,
      { ino: typeof args[1] === 'object' && args[1]?.bigint ? identity : Number(identity) });
  });
  syncBuiltinESMExports();
  t.after(() => { mock.mock.restore(); syncBuiltinESMExports(); });
  const publisher = await openStatusPublisher(path, (process.geteuid?.() ?? -1)); assert.ok(publisher);
  try {
    publisher.publish(0, []);
    writePrivate(path + '.replacement', 'replacement');
    renameSync(path + '.replacement', path + '.status.json'); identity = replacementId;
    await publisher.close(); await publisher.close();
    assert.equal(readFileSync(path + '.status.json', 'utf8'), 'replacement');
  } finally { await publisher.close(); }
});

test('startup publishes empty readiness before the authority directory exists', async t => {
  const root = mkdtempSync(join(tmpdir(), 'vn-cs-')), dir = join(root, 'private');
  t.after(() => removeTree(root));
  makePrivateDirectory(dir);
  const path = join(dir, 'state', 'codex', 'bindings.json');
  const publisher = await openStatusPublisher(path, (process.geteuid?.() ?? -1));
  assert.ok(publisher);
  try {
    publisher.publish(0, []);
    assert.deepEqual(JSON.parse(readFileSync(path + '.status.json', 'utf8')), {
      version: 1, updated_at: '1970-01-01T00:00:00.000Z', bindings: [],
    });
    assert.equal(existsSync(path), false, 'readiness must never create authority');
  } finally { await publisher.close(); }
});

test('windowsLock resolves undefined instead of throwing when spawn returns missing pipes or throws and leaves no timer', async t => {
  const root = mkdtempSync(join(tmpdir(), 'vn-cs-win-'));
  t.after(() => removeTree(root));
  const path = join(root, 'bindings.json.status.json.lock');
  for (const mode of ['null-pipes', 'missing-stdout', 'error-event', 'throw'] as const) {
    const origSet = globalThis.setTimeout, origClear = globalThis.clearTimeout;
    const live = new Set<ReturnType<typeof setTimeout>>();
    globalThis.setTimeout = ((...args: unknown[]) => {
      const id = Reflect.apply(origSet, globalThis, args) as ReturnType<typeof setTimeout>;
      live.add(id);
      return id;
    }) as typeof setTimeout;
    globalThis.clearTimeout = ((id?: ReturnType<typeof setTimeout>) => {
      if (id !== undefined) live.delete(id);
      return origClear(id);
    }) as typeof clearTimeout;
    const mockSpawn = t.mock.method(childProcess, 'spawn', () => {
      if (mode === 'throw') throw Object.assign(new Error('spawn EMFILE'), { code: 'EMFILE' });
      const child = Object.assign(new EventEmitter(), {
        pid: undefined,
        stdin: mode === 'missing-stdout' || mode === 'error-event' ? new PassThrough() : undefined,
        stdout: mode === 'error-event' ? new PassThrough() : undefined,
        stderr: undefined, exitCode: null, signalCode: null, kill() {},
      });
      if (mode === 'null-pipes' || mode === 'error-event') {
        process.nextTick(() => {
          child.emit('error', Object.assign(new Error('spawn EMFILE'), { code: 'EMFILE' }));
          if (mode === 'null-pipes') child.emit('close', -24);
        });
      }
      return child;
    });
    syncBuiltinESMExports();
    let leaked = 0;
    try {
      const lease = await windowsLock(path, { PATH: process.env.PATH, VECNET_BIN: process.execPath }, () => {});
      assert.equal(lease, undefined, mode);
      leaked = live.size;
    } finally {
      mockSpawn.mock.restore();
      syncBuiltinESMExports();
      globalThis.setTimeout = origSet;
      globalThis.clearTimeout = origClear;
      for (const id of live) origClear(id);
    }
    assert.equal(leaked, 0, `${mode}: no timer left behind`);
  }
  if (process.platform === 'win32') return;
  const script = `
    import { openSync, closeSync } from 'node:fs';
    import { windowsLock } from ${JSON.stringify(moduleUrl)};
    const uncaught = [];
    process.on('uncaughtException', e => uncaught.push(String(e)));
    process.on('unhandledRejection', e => uncaught.push(String(e)));
    const fds = [];
    try { while (true) fds.push(openSync('/dev/null', 'r')); } catch {}
    let lease, err = null;
    try { lease = await windowsLock(${JSON.stringify(path)}, { PATH: process.env.PATH, VECNET_BIN: process.execPath }, () => {}); }
    catch (e) { err = String(e); }
    for (const fd of fds) closeSync(fd);
    await new Promise(r => setImmediate(r));
    const activeTimeouts = process.getActiveResourcesInfo().filter(r => r === 'Timeout').length;
    await new Promise(r => setTimeout(r, 50));
    process.stdout.write(JSON.stringify({ lease: lease === undefined ? 'undefined' : 'defined', err, activeTimeouts, uncaught }));
  `;
  const res = childProcess.spawnSync('bash', ['-c', 'ulimit -n 64 && exec "$@"', '_',
    process.execPath, '--disable-warning=ExperimentalWarning', '--input-type=module', '-e', script],
    { encoding: 'utf8', timeout: 15_000 });
  assert.equal(res.status, 0, res.stderr);
  assert.deepEqual(JSON.parse(res.stdout), { lease: 'undefined', err: null, activeTimeouts: 0, uncaught: [] });
});
