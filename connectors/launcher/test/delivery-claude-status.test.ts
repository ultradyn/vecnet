import assert from 'node:assert/strict';
import childProcess from 'node:child_process';
import { EventEmitter } from 'node:events';
import { existsSync, lstatSync, mkdtempSync, readFileSync, rmSync, statSync } from 'node:fs';
import { syncBuiltinESMExports } from 'node:module';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import type { TestContext } from 'node:test';
import { fakeClock, memoryLog } from '../../hub-client/testing/fixtures.ts';
import { openDeliveryLease } from '../src/codex/connector-status.ts';
import { createClaudeSnapshots, createClaudeStatus, spawnClaudeSnapshot } from '../src/delivery/claude-status.ts';
import type { ClaudeSnapshot } from '../src/delivery/claude-status.ts';
import { until } from './daemon-harness.ts';

const unix = { skip: process.platform === 'win32' && 'Unix flock and sidecar fixture', timeout: 15_000 };
const euid = process.geteuid?.() ?? -1;

function fixture(t: TestContext) {
  const home = mkdtempSync(join(tmpdir(), 'vn-claude-status-'));
  const authority = join(home, '.local', 'state', 'vecnet', 'codex', 'bindings.json');
  const sidecar = authority + '.claude-status.json';
  const env = { HOME: home, PATH: process.env.PATH, VECNET_BIN: process.execPath };
  const clock = fakeClock(1000), log = memoryLog();
  t.after(() => { rmSync(home, { recursive: true, force: true }); });
  return { home, authority, sidecar, env, clock, log };
}

const snapshot: ClaudeSnapshot = {
  version: 1,
  bindings: [{ binding_key: 'ab'.repeat(32), generation: '01'.repeat(16), state: 'registered' }],
};

test('claude status never elects a lease and publishes only while the singleton is held', unix, async t => {
  const s = fixture(t);
  const status = createClaudeStatus({ ...s, fetchSnapshot: async () => snapshot });
  status.start();
  s.clock.advance(10_000);
  await new Promise(resolve => setTimeout(resolve, 30));
  assert.equal(existsSync(s.sidecar), false, 'no lease means no sidecar');
  assert.ok(s.log.entries.some(e => e.msg === 'claude_status_lease_not_held'), 'the missing lease is reported');
  assert.equal(existsSync(s.authority + '.status.json.lock'), false, 'the adapter never creates the singleton lock');

  // An elected host holds the singleton: now the same adapter publishes.
  const lease = await openDeliveryLease(s.authority, euid, { env: s.env });
  assert.ok(lease);
  t.after(() => lease.close());
  s.clock.advance(10_000);
  await until(() => existsSync(s.sidecar), 'sidecar under the held lease');
  const doc = JSON.parse(readFileSync(s.sidecar, 'utf8'));
  assert.equal(doc.version, 2, 'the sidecar is v2 (native canary marker capable)');
  assert.equal(doc.host_pid, process.pid);
  assert.equal(typeof doc.host_start, 'string');
  assert.match(doc.host_start, /^[0-9]{1,32}$/);
  assert.match(doc.boot_id, /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/);
  assert.equal(doc.updated_at, new Date(s.clock.now()).toISOString());
  assert.deepEqual(doc.bindings, snapshot.bindings);
  assert.equal(statSync(s.sidecar).mode & 0o077, 0, 'the sidecar is owner-only');
  const before = readFileSync(s.sidecar, 'utf8');

  // Losing the singleton fences further heartbeats.
  await lease!.close();
  s.clock.advance(30_000);
  await new Promise(resolve => setTimeout(resolve, 30));
  assert.equal(readFileSync(s.sidecar, 'utf8'), before, 'a fenced host published a new heartbeat');

  // A later host's sidecar is its own: an orderly stop removes exactly the
  // file this adapter last published, and nothing else.
  const again = await openDeliveryLease(s.authority, euid, { env: s.env });
  assert.ok(again);
  t.after(() => again!.close());
  s.clock.advance(10_000);
  await until(() => readFileSync(s.sidecar, 'utf8') !== before, 'the new host publishes');
  await status.stop();
  await new Promise(resolve => setTimeout(resolve, 20));
  assert.equal(existsSync(s.sidecar), false, 'orderly stop removed the owned file');
});

test('claude status sidecar carries only opaque, redacted fields', unix, async t => {
  const s = fixture(t);
  const lease = await openDeliveryLease(s.authority, euid, { env: s.env });
  assert.ok(lease);
  t.after(() => lease!.close());
  // A hostile snapshot carrying fields that must never reach the sidecar.
  const leaky = (async () => ({ version: 1, bindings: [{ binding_key: 'ab'.repeat(32), generation: '01'.repeat(16), state: 'registered',
    reason: 'x', socket_path: '/run/leak.sock', config: 'raw', credential: 'vn_peer_leak' }] })) as unknown as () => Promise<ClaudeSnapshot>;
  const status = createClaudeStatus({ ...s, fetchSnapshot: leaky });
  status.start();
  await until(() => existsSync(s.sidecar), 'sidecar published');
  const raw = readFileSync(s.sidecar, 'utf8');
  for (const marker of ['/run/leak.sock', 'raw', 'vn_peer_leak']) {
    assert.ok(!raw.includes(marker), `sidecar leaked ${marker}`);
  }
  const doc = JSON.parse(raw);
  assert.deepEqual(Object.keys(doc).sort(), ['bindings', 'boot_id', 'host_pid', 'host_start', 'updated_at', 'version']);
  assert.deepEqual(Object.keys(doc.bindings[0]).sort(), ['binding_key', 'generation', 'reason', 'state']);
  const owned = lstatSync(s.sidecar);
  await status.stop();
  assert.equal(existsSync(s.sidecar), false, 'orderly stop removed the owned file');
  assert.notEqual(owned, undefined);
});

test('claude status sidecar never republishes the adapter admission or scope coordinates', unix, async t => {
  const s = fixture(t);
  const lease = await openDeliveryLease(s.authority, euid, { env: s.env });
  assert.ok(lease);
  t.after(() => lease!.close());
  // The task-7 snapshot carries admission booleans and the host's
  // child-spawn coordinates; the strict sidecar must project both away.
  const admitted = (async () => ({ version: 1 as const, bindings: [{
    binding_key: 'ab'.repeat(32), generation: '01'.repeat(16), state: 'registered' as const,
    admission: { live: true, policy: true, version_qualified: true, canary: true, witness: true },
    scope: { profile: 'p', config: '/bind/LEAK-CONFIG/vecnet.toml', hub_identity: 'ed25519:IVL40Zt5HSRFMkLhXy6rbLfP-ntqXtMAl5YOBpiB2xI',
      hub_endpoint: 'https://hub.example', caller: 'peer_A', recipient: 'peer_A' },
  }] })) as unknown as () => Promise<ClaudeSnapshot>;
  const status = createClaudeStatus({ ...s, fetchSnapshot: admitted });
  status.start();
  await until(() => existsSync(s.sidecar), 'sidecar published');
  const raw = readFileSync(s.sidecar, 'utf8');
  for (const marker of ['admission', 'scope', 'profile', 'hub.example', 'peer_A', 'version_qualified',
    'witness', 'LEAK-CONFIG', 'vecnet.toml', 'hub_identity', 'ed25519:', 'config']) {
    assert.ok(!raw.includes(marker), `sidecar leaked ${marker}`);
  }
  assert.deepEqual(Object.keys(JSON.parse(raw).bindings[0]).sort(), ['binding_key', 'generation', 'state']);
  await status.stop();
});

test('an old snapshot without admission.canary stays valid as canary=false and never admits', unix, async t => {
  const s = fixture(t);
  const lease = await openDeliveryLease(s.authority, euid, { env: s.env });
  assert.ok(lease);
  t.after(() => lease!.close());
  // A master-era CLI's snapshot: the admission has no canary flag. A newer
  // launcher keeps the row valid (passive status still publishes) and reads
  // the missing flag as false, so native delivery stays fail-closed — the
  // delivery adapter's own admission check independently refuses the row
  // (see claude-adapter.test.ts, "canary absent").
  const old = (async () => ({ version: 1, bindings: [{
    binding_key: 'ab'.repeat(32), generation: '01'.repeat(16), state: 'registered',
    admission: { live: true, policy: true, version_qualified: true },
  }] })) as unknown as () => Promise<ClaudeSnapshot>;
  const status = createClaudeStatus({ ...s, fetchSnapshot: old });
  status.start();
  await until(() => existsSync(s.sidecar), 'the old snapshot still publishes passive status');
  const doc = JSON.parse(readFileSync(s.sidecar, 'utf8'));
  assert.deepEqual(doc.bindings, [{ binding_key: 'ab'.repeat(32), generation: '01'.repeat(16), state: 'registered' }],
    'the row is republished passively with no native marker');
  await status.stop();
  // A canary that is present but not a boolean still invalidates the row:
  // only a missing flag is read as false.
  for (const bad of [null, 'true', 1]) {
    const row = { binding_key: 'ab'.repeat(32), generation: '01'.repeat(16), state: 'registered',
      admission: { live: true, policy: true, version_qualified: true, canary: bad } };
    const log = s.log.entries.length;
    const other = createClaudeStatus({ ...s, fetchSnapshot: (async () => ({ version: 1, bindings: [row] })) as unknown as () => Promise<ClaudeSnapshot> });
    other.start();
    await until(() => s.log.entries.slice(log).some(e => e.msg === 'claude_snapshot_unavailable'), `canary ${String(bad)} is refused`);
    await other.stop();
    assert.equal(existsSync(s.sidecar), false, `canary ${String(bad)} published a sidecar`);
  }
});

test('what the CLI could not read keeps the row valid and never reaches the strict sidecar', unix, async t => {
  const s = fixture(t), lease = await openDeliveryLease(s.authority, euid, { env: s.env });
  assert.ok(lease); t.after(() => lease!.close());
  const row = { binding_key: 'ab'.repeat(32), generation: '01'.repeat(16), state: 'blocked' as const, reason: 'cannot read the claude session registry row' };
  const status = createClaudeStatus({ ...s, fetchSnapshot: async () => ({ version: 1, bindings: [{ ...row,
    admission: { live: true, policy: true, version_qualified: true, canary: true, witness: true, unread: 'session' } }] }) });
  status.start(); await until(() => existsSync(s.sidecar), 'sidecar published');
  assert.deepEqual(JSON.parse(readFileSync(s.sidecar, 'utf8')).bindings, [row]); await status.stop();
});

test('the status publisher takes the snapshot of the delivery adapter only while that is recent and good', async () => {
  const clock = fakeClock(100_000), good = (generation: string) => ({ version: 1 as const, bindings: [{ binding_key: 'ab'.repeat(32), generation: generation.repeat(32), state: 'registered' as const }] });
  const answers: (() => Promise<ClaudeSnapshot | undefined>)[] = []; let runs = 0;
  const snapshots = createClaudeSnapshots({ clock, run: () => { runs++; return answers.shift()!(); } });
  const answer = (value: unknown) => { answers.push(async () => value as ClaudeSnapshot | undefined); };
  // Nothing to take yet, as when no delivery adapter runs.
  answer(good('1')); assert.deepEqual(await snapshots.recent(), good('1')); answer(good('2')); assert.deepEqual(await snapshots.recent(), good('2')); assert.equal(runs, 2);
  // One that still runs is awaited, and the next one replaces it.
  let done!: (value: ClaudeSnapshot) => void; answers.push(() => new Promise(resolve => { done = resolve; }));
  const fresh = snapshots.fresh(), recent = snapshots.recent(); done(good('3'));
  assert.deepEqual([await fresh, await recent], [good('3'), good('3')]); assert.equal(runs, 3);
  clock.advance(5000); answer(good('4')); assert.deepEqual(await snapshots.fresh(), good('4'), 'the adapter never takes an old one'); assert.equal(runs, 4);
  clock.advance(11_999); assert.deepEqual(await snapshots.recent(), good('4')); assert.equal(runs, 4);
  clock.advance(1); answer(good('5')); assert.deepEqual(await snapshots.recent(), good('5')); assert.equal(runs, 5);
  for (const bad of [undefined, { version: 1, bindings: [{}] }]) {
    answer(bad); await snapshots.fresh(); answer(good('6')); assert.deepEqual(await snapshots.recent(), good('6'));
  }
  assert.equal(runs, 9);
});

test('the status publisher takes no snapshot from the future after the clock was set back', async () => {
  let now = 100_000, runs = 0;
  const snapshots = createClaudeSnapshots({ clock: { now: () => now }, run: async () => { runs++; return snapshot; } });
  await snapshots.fresh(); await snapshots.recent(); assert.equal(runs, 1);
  now -= 1; await snapshots.recent(); assert.equal(runs, 2); now -= 3_600_000; await snapshots.recent(); assert.equal(runs, 3);
});

test('spawnClaudeSnapshot resolves undefined on real EMFILE or missing pipes and leaves no timer', async t => {
  // Cross-platform stand-in: spawn returns a child without stdout (EMFILE shape) or throws.
  for (const mode of ['null-pipes', 'throw'] as const) {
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
    const mocked = t.mock.method(childProcess, 'spawn', () => {
      if (mode === 'throw') throw Object.assign(new Error('spawn EMFILE'), { code: 'EMFILE' });
      const child = Object.assign(new EventEmitter(), { pid: undefined, stdin: undefined, stdout: undefined, stderr: undefined, exitCode: null, signalCode: null });
      process.nextTick(() => { child.emit('error', Object.assign(new Error('spawn EMFILE'), { code: 'EMFILE' })); child.emit('close', -24); });
      return child;
    });
    syncBuiltinESMExports();
    let leaked = 0;
    try {
      const got = await spawnClaudeSnapshot({ HOME: tmpdir(), PATH: process.env.PATH, VECNET_BIN: process.execPath })();
      assert.equal(got, undefined, mode);
      leaked = live.size;
    } finally {
      mocked.mock.restore();
      syncBuiltinESMExports();
      globalThis.setTimeout = origSet;
      globalThis.clearTimeout = origClear;
      for (const id of live) origClear(id);
    }
    assert.equal(leaked, 0, `${mode}: no timer left behind`);
  }
  if (process.platform === 'win32') return;
  // Real FD shortage under ulimit -n 64 in a child process.
  const url = new URL('../src/delivery/claude-status.ts', import.meta.url).href;
  const script = `
    import { openSync, closeSync } from 'node:fs';
    import { tmpdir } from 'node:os';
    import { spawnClaudeSnapshot } from ${JSON.stringify(url)};
    const uncaught = [];
    process.on('uncaughtException', e => uncaught.push(String(e)));
    process.on('unhandledRejection', e => uncaught.push(String(e)));
    const fds = [];
    try { while (true) fds.push(openSync('/dev/null', 'r')); } catch {}
    let got, err = null;
    try { got = await spawnClaudeSnapshot({ HOME: tmpdir(), PATH: process.env.PATH, VECNET_BIN: process.execPath })(); }
    catch (e) { err = String(e); }
    for (const fd of fds) closeSync(fd);
    await new Promise(r => setImmediate(r));
    const activeTimeouts = process.getActiveResourcesInfo().filter(r => r === 'Timeout').length;
    await new Promise(r => setTimeout(r, 50));
    process.stdout.write(JSON.stringify({ got: got === undefined ? 'undefined' : got, err, activeTimeouts, uncaught }));
  `;
  const res = childProcess.spawnSync('bash', ['-c', 'ulimit -n 64 && exec "$@"', '_',
    process.execPath, '--disable-warning=ExperimentalWarning', '--input-type=module', '-e', script],
    { encoding: 'utf8', timeout: 15_000 });
  assert.equal(res.status, 0, res.stderr);
  assert.deepEqual(JSON.parse(res.stdout), { got: 'undefined', err: null, activeTimeouts: 0, uncaught: [] });
});
