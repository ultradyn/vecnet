import { nodeCommand, removeTree } from './fixtures/platform.ts';
import { test } from 'node:test';
import assert from 'node:assert/strict';
import childProcess from 'node:child_process';
import { EventEmitter } from 'node:events';
import { PassThrough } from 'node:stream';
import { syncBuiltinESMExports } from 'node:module';
import { fakeClock, memoryLog } from '../../hub-client/testing/fixtures.ts';
import { createRuntimeStatusReporter } from '../src/codex/runtime-status.ts';
import type { RuntimeSnapshot, RuntimeStatusPost } from '../src/codex/runtime-status.ts';
import type { Binding } from '../src/codex/engine.ts';
import { runtimeStatusPost } from '../src/codex/runtime-status.ts';
import { existsSync, mkdtempSync, readFileSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';

const flush = async () => { for (let i = 0; i < 12; i++) await Promise.resolve(); };
function entry(n: number) {
  const binding: Binding = { profile: `p${n}`, as: '', caller: `peer_${n}`, hub: 'https://hub.invalid', codexHome: '/private/codex',
    threadId: `thread${n}`, configPath: '/private/config.toml', generation: n.toString(16).padStart(32, '0'),
    createdAt: 0, expiresAt: 1000000, attended: true, origin: 'explicit' };
  let snapshot: RuntimeSnapshot = { state: 'idle', delivery: 'ready', version: '0.169.0' };
  return { binding, engine: { runtimeStatus: () => snapshot }, set(s: RuntimeSnapshot) { snapshot = s; } };
}

test('runtime reporter sends changes, 30s heartbeats and retries only on later ticks', async () => {
  const clock = fakeClock(), log = memoryLog(), e = entry(1), reports: RuntimeSnapshot[] = [];
  let ok = true;
  const post: RuntimeStatusPost = async (_b, s) => { reports.push(s); return ok; };
  const r = createRuntimeStatusReporter({ clock, log, post });
  r.sync([e]); await flush(); assert.equal(reports.length, 1);
  clock.advance(10000); r.sync([e]); await flush(); assert.equal(reports.length, 1);
  clock.advance(20000); r.sync([e]); await flush(); assert.equal(reports.length, 2);
  ok = false; e.set({ state: 'working', delivery: 'ready', version: '0.169.0' });
  r.sync([e]); await flush(); assert.equal(reports.length, 3);
  await flush(); assert.equal(reports.length, 3, 'failure must not spin');
  ok = true; clock.advance(10000); r.sync([e]); await flush();
  assert.equal(reports.length, 4); assert.equal(reports[3].state, 'working');
  await r.stop(); assert.equal(reports.at(-1)?.reason, 'stopped');
});

test('runtime reporter bounds concurrency, coalesces queued snapshots and cancels removed owners', async () => {
  const clock = fakeClock(), log = memoryLog(), entries = [entry(1), entry(2), entry(3), entry(4)];
  const calls: { binding: Binding; snapshot: RuntimeSnapshot; signal: AbortSignal; finish(ok: boolean): void }[] = [];
  let active = 0, max = 0;
  const post: RuntimeStatusPost = (binding, snapshot, signal) => new Promise(resolve => {
    active++; max = Math.max(max, active);
    let done = false;
    const finish = (ok: boolean) => { if (!done) { done = true; active--; resolve(ok); } };
    signal.addEventListener('abort', () => finish(false), { once: true });
    calls.push({ binding, snapshot, signal, finish });
  });
  const r = createRuntimeStatusReporter({ clock, log, post });
  r.sync(entries); await flush(); assert.equal(calls.length, 2);
  entries[2].set({ state: 'working', delivery: 'ready' });
  r.sync(entries.slice(1, 3)); await flush();
  assert.equal(calls[0].signal.aborted, true);
  assert.equal(calls.length, 3); assert.equal(calls[2].binding, entries[2].binding);
  assert.equal(calls[2].snapshot.state, 'working', 'queued report reads latest status');
  assert.equal(calls.some(c => c.binding === entries[3].binding), false, 'removed queued owner never reports');
  calls[1].finish(true); calls[2].finish(true); await flush(); assert.equal(max, 2);
  r.sync([]); await r.stop();
});

test('runtime reporter stops replaced and expired owners and bounds total shutdown', async () => {
  const clock = fakeClock(), log = memoryLog(), e = entry(1), signals: AbortSignal[] = [];
  const post: RuntimeStatusPost = async (_b, _s, signal) => { signals.push(signal); return new Promise(() => {}); };
  const r = createRuntimeStatusReporter({ clock, log, post });
  r.sync([e]); await flush();
  const replacement = entry(1); replacement.binding.generation = 'f'.repeat(32);
  r.sync([replacement]); await flush(); assert.equal(signals[0].aborted, true);
  replacement.binding.expiresAt = clock.now(); r.sync([replacement]); await flush();
  assert.equal(signals[1].aborted, true);
  const stop = r.stop(); clock.advance(5000); await stop;
  const count = signals.length; r.sync([entry(2)]); await flush(); assert.equal(signals.length, count);
});

test('runtime reporter coalesces changes observed during an active report', async () => {
  const clock = fakeClock(), e = entry(1), calls: RuntimeSnapshot[] = [], finish: ((ok: boolean) => void)[] = [];
  const r = createRuntimeStatusReporter({ clock, log: memoryLog(), post: async (_b, snapshot) => {
    calls.push(snapshot); return new Promise<boolean>(resolve => finish.push(resolve));
  } });
  r.sync([e]); await flush();
  e.set({ state: 'working', delivery: 'ready' }); r.sync([e]);
  e.set({ state: 'blocked', delivery: 'unavailable', reason: 'waiting_input' }); r.sync([e]);
  assert.equal(calls.length, 1);
  finish[0](true); await flush();
  assert.equal(calls.length, 2); assert.equal(calls[1].reason, 'waiting_input');
  finish[1](true); await flush(); r.sync([]); await r.stop();
});

test('runtime POST helper pins owner/config, scrubs the environment and sends only status metadata', async t => {
  const dir = mkdtempSync(join(tmpdir(), 'vn-status-'));
  t.after(() => removeTree(dir));
  const trace = join(dir, 'report.json');
  const bin = nodeCommand(join(dir, 'vecnet'), `const fs = require('node:fs');
fs.writeFileSync(${JSON.stringify(trace)}, JSON.stringify({ args: process.argv.slice(2), env: process.env, body: JSON.parse(fs.readFileSync(0, 'utf8')) }));
`);
  const e = entry(1); e.binding.as = 'peer_child';
  const post = runtimeStatusPost(bin, { ...Object.fromEntries(Object.entries(process.env).filter((v): v is [string,string] => v[1] !== undefined)), HOME: dir, PATH: process.env.PATH || '', VECNET_CONFIG: '/wrong/config',
    CODEX_HOME: '/private/secret', VECNET_TOKEN: 'private', UNRELATED: 'private' });
  const snapshot = { ...e.engine.runtimeStatus(), thread_id: 'private', note: 'private' };
  assert.equal(await post(e.binding, snapshot, new AbortController().signal), true);
  const got = JSON.parse(readFileSync(trace, 'utf8'));
  assert.deepEqual(got.body, e.engine.runtimeStatus());
  assert.equal(got.env.VECNET_CONFIG, e.binding.configPath);
  for (const key of ['CODEX_HOME', 'VECNET_TOKEN', 'UNRELATED']) assert.equal(got.env[key], undefined);
  assert.deepEqual(got.args, ['--net', 'p1', '--as', 'peer_child', 'codex', 'report-status', '--thread', 'thread1',
    '--codex-home', '/private/codex', '--expect-generation', '0'.repeat(31) + '1', '--expect-hub', 'https://hub.invalid', '--expect-caller', 'peer_1']);
});

test('runtime POST helper aborts a stuck child and treats failure as best effort', async t => {
  const dir = mkdtempSync(join(tmpdir(), 'vn-status-abort-'));
  t.after(() => removeTree(dir));
  const bin = nodeCommand(join(dir, 'vecnet'), 'setInterval(()=>{},1000);');
  const post = runtimeStatusPost(bin, { ...Object.fromEntries(Object.entries(process.env).filter((v): v is [string,string] => v[1] !== undefined)), HOME: dir, PATH: process.env.PATH || '' }), e = entry(1), controller = new AbortController();
  const pending = post(e.binding, e.engine.runtimeStatus(), controller.signal); controller.abort();
  assert.equal(await pending, false);
  assert.equal(await runtimeStatusPost(join(dir, 'missing'), {})(e.binding, e.engine.runtimeStatus(), new AbortController().signal), false);
});

// The npm command is a wrapper, and what it started can outlive it with the output still open.
for (const [what, tail, want] of [['ends by itself', '', true], ['is refused', `process.stdout.write('{"refused":"reason"}', () => process.exit(2));`, 'reason_refused'],
  ['is cancelled', 'setInterval(() => {}, 1000);', false]] as const) {
  test(`runtime POST helper does not wait for a process that holds the output when the command ${what}`, async t => {
    const dir = mkdtempSync(join(tmpdir(), 'vn-status-held-')), file = join(dir, 'pid');
    const holder = () => existsSync(file) ? Number(readFileSync(file, 'utf8')) : 0;
    const alive = () => { try { process.kill(holder(), 0); return true; } catch { return false; } };
    t.after(async () => { if (holder() && alive()) process.kill(holder(), 'SIGKILL'); await removeTree(dir); });
    const bin = nodeCommand(join(dir, 'vecnet'), `const { spawn } = require('node:child_process'), { writeFileSync, renameSync } = require('node:fs');
const holder = spawn(process.execPath, ['-e', 'setTimeout(() => {}, 20000)'], { detached: true, windowsHide: true, stdio: ['ignore', 'inherit', 'ignore'] });
writeFileSync(${JSON.stringify(file + '.new')}, String(holder.pid)); renameSync(${JSON.stringify(file + '.new')}, ${JSON.stringify(file)}); holder.unref(); ${tail}`);
    const env = { ...Object.fromEntries(Object.entries(process.env).filter((v): v is [string,string] => v[1] !== undefined)), HOME: dir, PATH: process.env.PATH || '' };
    const e = entry(1), controller = new AbortController(), pending = runtimeStatusPost(bin, env)(e.binding, e.engine.runtimeStatus(), controller.signal);
    let ended = false; void pending.finally(() => { ended = true; });
    while (!holder() && !ended) await new Promise(resolve => setTimeout(resolve, 10));
    assert.ok(holder(), 'the command ended before it started the holder');
    if (!want) controller.abort();
    assert.equal(await pending, want);
    // taskkill ends the whole tree while the command still runs.
    if (want || process.platform !== 'win32') assert.ok(alive(), 'it waited for the holder');
  });
}

for (const duringStop of [false, true]) {
  test(`runtime reporter fences all writes on singleton loss${duringStop ? ' during graceful stop' : ''}`, async () => {
    const clock = fakeClock(), e = entry(1), calls: { snapshot: RuntimeSnapshot; signal: AbortSignal }[] = [];
    const r = createRuntimeStatusReporter({ clock, log: memoryLog(), post: (_b, snapshot, signal) => new Promise(resolve => {
      calls.push({ snapshot, signal });
      signal.addEventListener('abort', () => resolve(false), { once: true });
    }) });
    r.sync([e]); await flush(); assert.equal(calls.length, 1);
    const stopping = duringStop ? r.stop() : undefined;
    r.fence(); // also before a queued offline post can invoke the adapter
    await (stopping ?? r.stop());
    assert.ok(calls.every(c => c.signal.aborted));
    assert.equal(calls.some(c => c.snapshot.reason === 'stopped'), false, 'no offline write after singleton loss');
    r.sync([e]); await flush(); assert.equal(calls.length, 1, 'fence cannot be reopened');
  });
}

// A hub from before system_error answers 400 for it, and never sees the thread's
// state unless the connector falls back to a reason that hub knows.
test('runtime reporter falls back to not_loaded once the hub refuses system_error', async () => {
  const clock = fakeClock(), log = memoryLog(), e = entry(1), reports: RuntimeSnapshot[] = [];
  const post: RuntimeStatusPost = async (_b, s) => { reports.push(s); return s.reason === 'system_error' ? 'reason_refused' : true; };
  const r = createRuntimeStatusReporter({ clock, log, post });
  const failed: RuntimeSnapshot = { state: 'blocked', delivery: 'unavailable', reason: 'system_error', version: '0.170.0' };
  const old = { state: 'offline', delivery: 'unavailable', reason: 'not_loaded', version: '0.170.0' };
  e.set(failed); r.sync([e]); await flush();
  assert.deepEqual(reports, [failed, old], 'the fallback follows at once');
  clock.advance(10000); r.sync([e]); await flush(); assert.equal(reports.length, 2, 'an unchanged state is not sent again');
  clock.advance(20000); r.sync([e]); await flush(); assert.deepEqual(reports.slice(2), [old], 'a heartbeat does not try the refused value');
  const ready: RuntimeSnapshot = { state: 'idle', delivery: 'ready', version: '0.170.0' };
  e.set(ready); r.sync([e]); await flush(); e.set(failed); r.sync([e]); await flush();
  assert.deepEqual(reports.slice(3), [ready, old], 'the next error does not try it either');
  assert.equal(log.entries.filter(x => x.msg === 'codex_runtime_status_reason_refused').length, 1);
  assert.equal(log.entries.filter(x => x.msg === 'codex_runtime_status_failed').length, 0);
  // Another owner starts without that verdict.
  const next = entry(2); next.set(failed); r.sync([next]); await flush(); assert.deepEqual(reports.slice(-2), [failed, old]);
  await r.stop();
});

const systemError: RuntimeSnapshot = { state: 'blocked', delivery: 'unavailable', reason: 'system_error' };
/** Reloads as the connector does, every 10 s; gives the reasons that were reported meanwhile. */
function reloads(answer: (reason?: string) => boolean | 'reason_refused') {
  const clock = fakeClock(), e = entry(1), sent: (string | undefined)[] = []; e.set(systemError); e.binding.expiresAt = 1e9;
  const r = createRuntimeStatusReporter({ clock, log: memoryLog(), post: async (_b, s) => { sent.push(s.reason ?? s.state); return answer(s.reason); } });
  return { e, r, async run(ms: number) { const from = sent.length; for (const end = clock.now() + ms; clock.now() < end; clock.advance(10_000)) { r.sync([e]); await flush(); } return sent.slice(from); } };
}

test('runtime reporter tries system_error again an hour after the refusal', async () => {
  let upgraded = false; const { r, run } = reloads(reason => reason === 'system_error' && !upgraded ? 'reason_refused' : true);
  assert.equal((await run(3_600_000)).filter(x => x === 'system_error').length, 1);
  assert.deepEqual(await run(30_000), ['system_error', 'not_loaded'], 'a hub that is still old costs one refused report');
  assert.deepEqual([...new Set(await run(3_500_000))], ['not_loaded']);
  upgraded = true; const last = await run(120_000); assert.equal(last.at(-1), 'system_error'); await r.stop();
});

test('runtime reporter tries system_error again once the hub was away', async () => {
  let hub: 'old' | 'away' | 'new' = 'old'; const { r, run } = reloads(reason => hub === 'away' ? false : hub === 'old' && reason === 'system_error' ? 'reason_refused' : true);
  await run(60_000); hub = 'away'; await run(60_000); hub = 'new';
  assert.deepEqual([...new Set(await run(60_000))], ['system_error']); await r.stop();
});

test('runtime reporter tells an older CLI not_loaded once for each error', async () => {
  // It refuses the reason itself, which looks like a hub that is away.
  const { e, r, run } = reloads(reason => reason !== 'system_error'); const old = async () => (await run(300_000)).filter(x => x === 'not_loaded').length;
  assert.deepEqual(await run(10_000), ['system_error', 'not_loaded'], 'at once'); assert.equal(await old(), 0, 'and not with every reload');
  e.set({ state: 'idle', delivery: 'ready' }); await run(10_000); e.set(systemError); assert.equal(await old(), 1); await r.stop();
});

test('runtime reporter does not spin when a hub refuses the fallback too', async () => {
  const clock = fakeClock(), log = memoryLog(), e = entry(1), reports: RuntimeSnapshot[] = [];
  const r = createRuntimeStatusReporter({ clock, log, post: async (_b, s) => { reports.push(s); return 'reason_refused'; } });
  e.set({ state: 'blocked', delivery: 'unavailable', reason: 'system_error' }); r.sync([e]); await flush(); await flush();
  assert.equal(reports.length, 2); assert.equal(log.entries.filter(x => x.msg === 'codex_runtime_status_failed').length, 1);
  await r.stop();
});

test('runtime POST helper tells a refused reason from other failures', async t => {
  const dir = mkdtempSync(join(tmpdir(), 'vn-status-refused-'));
  t.after(() => removeTree(dir));
  const env = { ...Object.fromEntries(Object.entries(process.env).filter((v): v is [string,string] => v[1] !== undefined)), HOME: dir, PATH: process.env.PATH || '' };
  for (const [n, output, code, want] of [
    [0, '{"reported":false,"refused":"reason"}', 2, 'reason_refused'], [1, '', 2, false], [2, '{"reported":false}', 2, false],
    [3, 'not json', 2, false], [4, 'x'.repeat(100_000), 2, false], [5, '{"reported":true}', 0, true],
  ] as const) {
    const bin = nodeCommand(join(dir, 'vecnet' + n), `require('node:fs').readFileSync(0); process.stdout.write(${JSON.stringify(output)}, () => process.exit(${code}));`);
    const e = entry(1);
    assert.equal(await runtimeStatusPost(bin, env)(e.binding, e.engine.runtimeStatus(), new AbortController().signal), want, `case ${n}`);
  }
});

test('runtimeStatusPost resolves false on real EMFILE or missing pipes and leaves no timer', async t => {
  const e = entry(1);
  for (const mode of ['null-pipes', 'missing-stdout', 'missing-stdin', 'throw'] as const) {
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
      const child = Object.assign(new EventEmitter(), {
        pid: undefined,
        stdin: mode === 'missing-stdout' ? new PassThrough() : undefined,
        stdout: mode === 'missing-stdin' ? new PassThrough() : undefined,
        stderr: undefined, exitCode: null, signalCode: null,
      });
      if (mode === 'null-pipes') {
        process.nextTick(() => { child.emit('error', Object.assign(new Error('spawn EMFILE'), { code: 'EMFILE' })); child.emit('close', -24); });
      }
      return child;
    });
    syncBuiltinESMExports();
    let leaked = 0;
    try {
      const ok = await runtimeStatusPost(process.execPath, { HOME: tmpdir(), PATH: process.env.PATH || '' })(
        e.binding, e.engine.runtimeStatus(), new AbortController().signal);
      assert.equal(ok, false, mode);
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
  const url = new URL('../src/codex/runtime-status.ts', import.meta.url).href;
  const script = `
    import { openSync, closeSync } from 'node:fs';
    import { tmpdir } from 'node:os';
    import { runtimeStatusPost } from ${JSON.stringify(url)};
    const uncaught = [];
    process.on('uncaughtException', e => uncaught.push(String(e)));
    process.on('unhandledRejection', e => uncaught.push(String(e)));
    const binding = { profile: 'p1', as: '', caller: 'peer_1', hub: 'https://hub.invalid', codexHome: '/private/codex',
      threadId: 'thread1', configPath: '/private/config.toml', generation: '0'.repeat(31) + '1',
      createdAt: 0, expiresAt: 1000000, attended: true, origin: 'explicit' };
    const fds = [];
    try { while (true) fds.push(openSync('/dev/null', 'r')); } catch {}
    let ok, err = null;
    try { ok = await runtimeStatusPost(process.execPath, { HOME: tmpdir(), PATH: process.env.PATH || '' })(binding, { state: 'idle', delivery: 'ready' }, new AbortController().signal); }
    catch (e) { err = String(e); }
    for (const fd of fds) closeSync(fd);
    await new Promise(r => setImmediate(r));
    const activeTimeouts = process.getActiveResourcesInfo().filter(r => r === 'Timeout').length;
    await new Promise(r => setTimeout(r, 50));
    process.stdout.write(JSON.stringify({ ok, err, activeTimeouts, uncaught }));
  `;
  const res = childProcess.spawnSync('bash', ['-c', 'ulimit -n 64 && exec "$@"', '_',
    process.execPath, '--disable-warning=ExperimentalWarning', '--input-type=module', '-e', script],
    { encoding: 'utf8', timeout: 15_000 });
  assert.equal(res.status, 0, res.stderr);
  assert.deepEqual(JSON.parse(res.stdout), { ok: false, err: null, activeTimeouts: 0, uncaught: [] });
});
