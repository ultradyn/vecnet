import { test } from 'node:test';
import type { TestContext } from 'node:test';
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import type { spawn } from 'node:child_process';
import { EventEmitter } from 'node:events';
import { mkdtempSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { setTimeout as delay } from 'node:timers/promises';
import { createWatchPool, createWatchRetry, spawnWatchChild } from '../src/delivery/watch-pool.ts';
import type { WakeEvent, WatchChild, WatchEnd, WatchScope } from '../src/delivery/watch-pool.ts';
import { fakeClock, memoryLog } from '../../hub-client/testing/fixtures.ts';
import { removeTree } from './fixtures/platform.ts';

/** A controllable child standing in for a spawned `watch --json` process. */
type FakeChild = WatchChild & { emit(event: WakeEvent): void; finish(end: WatchEnd): void; readonly closeCount: number };
function fakeChild(): FakeChild {
  const listeners = new Set<(event: WakeEvent) => void>();
  let resolveEnded!: (end: WatchEnd) => void;
  const ended = new Promise<WatchEnd>(resolve => { resolveEnded = resolve; });
  let closeCount = 0;
  const child: FakeChild = {
    get closeCount() { return closeCount; },
    close() { closeCount++; listeners.clear(); },
    ended,
    onEvent(f) { listeners.add(f); return () => { listeners.delete(f); }; },
    emit(event) { for (const f of [...listeners]) f(event); },
    finish(end) { listeners.clear(); resolveEnded(end); },
  };
  return child;
}
const scope = (patch: Partial<WatchScope> = {}): WatchScope => ({
  hubIdentity: 'hub:h1', endpoint: 'https://hub.invalid/hub', streamOwner: 'caller-1', credentialSlot: 'config:1', scope: 'default', ...patch,
});
const wake = { priority: 'wake' } as const;

test('identical verified scopes and revisions share one child; every distinct scope component isolates', () => {
  const pool = createWatchPool({ log: memoryLog() });
  const started: FakeChild[] = [];
  const start = () => { const child = fakeChild(); started.push(child); return child; };
  const a: WakeEvent[] = [], b: WakeEvent[] = [];
  const release1 = pool.subscribe({ scope: scope(), revision: 'r1', start }, e => a.push(e), () => assert.fail('stopped without an end'));
  assert.equal(started.length, 1);
  const release2 = pool.subscribe({ scope: scope(), revision: 'r1', start }, e => b.push(e), () => assert.fail('stopped without an end'));
  assert.equal(started.length, 1, 'identical scope and revision start a single shared child');
  started[0].emit(wake);
  assert.deepEqual(a, [wake]);
  assert.deepEqual(b, [wake], 'both subscribers receive the shared child\'s events');
  // Each component of the scope key isolates: hub identity, endpoint, stream
  // owner, credential slot and the default/narrowed discriminator.
  const variants = [
    { hubIdentity: 'hub:h2' }, { endpoint: 'https://other.invalid/hub' }, { streamOwner: 'caller-2' },
    { credentialSlot: 'config:2' }, { scope: 'as:peer' },
  ] as const;
  const isolated: WakeEvent[][] = variants.map(() => []);
  variants.forEach((patch, i) => {
    pool.subscribe({ scope: scope(patch), revision: 'r1', start }, e => isolated[i].push(e), () => assert.fail('stopped without an end'));
    assert.equal(started.length, 2 + i, 'a distinct scope component starts its own child');
  });
  started[1].emit({ priority: 'wake_idle' });
  assert.deepEqual(isolated[0], [{ priority: 'wake_idle' }]);
  assert.deepEqual(a, [wake], 'an isolated hub identity never reaches the shared subscriber');
  assert.deepEqual(isolated[1], [], 'a different subscriber\'s child never reaches this one');
  release1(); release2();
  void pool.close();
});

test('releasing one subscriber keeps the shared child; releasing the last stops it', () => {
  const pool = createWatchPool({ log: memoryLog() });
  const started: FakeChild[] = [];
  const start = () => { const child = fakeChild(); started.push(child); return child; };
  const a: WakeEvent[] = [], b: WakeEvent[] = [], stopA: WatchEnd[] = [], stopB: WatchEnd[] = [];
  const release1 = pool.subscribe({ scope: scope(), revision: 'r1', start }, e => a.push(e), end => stopA.push(end));
  const release2 = pool.subscribe({ scope: scope(), revision: 'r1', start }, e => b.push(e), end => stopB.push(end));
  const child = started[0];
  release1();
  assert.equal(child.closeCount, 0, 'one remaining subscriber keeps the shared child');
  child.emit(wake);
  assert.equal(a.length, 0);
  assert.deepEqual(b, [wake], 'the remaining subscriber still receives events');
  release2();
  assert.equal(child.closeCount, 1, 'releasing the last subscriber stops the shared child');
  // The orderly stop reaches no former subscriber.
  child.finish({ kind: 'reconnect' });
  assert.deepEqual(stopA, []);
  assert.deepEqual(stopB, []);
  void pool.close();
});

test('credential revision rotation replaces the child, detaches old-revision subscribers and fences late events', () => {
  const pool = createWatchPool({ log: memoryLog() });
  const started: FakeChild[] = [];
  const start = () => { const child = fakeChild(); started.push(child); return child; };
  const a: WakeEvent[] = [], b: WakeEvent[] = [], c: WakeEvent[] = [];
  const stopA: WatchEnd[] = [], stopB: WatchEnd[] = [], stopC: WatchEnd[] = [];
  const release1 = pool.subscribe({ scope: scope(), revision: 'r1', start }, e => a.push(e), end => stopA.push(end));
  const release2 = pool.subscribe({ scope: scope(), revision: 'r1', start }, e => b.push(e), end => stopB.push(end));
  const first = started[0];
  // A verified credential change re-subscribes the same scope at a new revision.
  const release3 = pool.subscribe({ scope: scope(), revision: 'r2', start }, e => c.push(e), end => stopC.push(end));
  assert.equal(started.length, 2, 'rotation replaces the scope\'s child with one start');
  assert.equal(first.closeCount, 1, 'the outdated child is closed');
  assert.deepEqual(stopA, [{ kind: 'reconnect' }], 'old-revision subscribers detach, they are not migrated');
  assert.deepEqual(stopB, [{ kind: 'reconnect' }]);
  assert.deepEqual(stopC, [], 'the rotating subscriber keeps its own subscription');
  // Late events from the retired source generation reach no listener.
  first.emit(wake);
  assert.equal(a.length, 0); assert.equal(b.length, 0); assert.equal(c.length, 0);
  // A detached subscriber re-verifies and rejoins the replacement child.
  release1();
  const release1b = pool.subscribe({ scope: scope(), revision: 'r2', start }, e => a.push(e), end => stopA.push(end));
  assert.equal(started.length, 2, 'rejoining the current child starts nothing');
  started[1].emit({ priority: 'wake_idle' });
  assert.deepEqual(a, [{ priority: 'wake_idle' }]);
  assert.deepEqual(c, [{ priority: 'wake_idle' }]);
  release1b(); release2(); release3();
  void pool.close();
});

test('a rotation naming a different scope detaches rather than migrating existing subscribers', () => {
  const pool = createWatchPool({ log: memoryLog() });
  const started: FakeChild[] = [];
  const start = () => { const child = fakeChild(); started.push(child); return child; };
  const a: WakeEvent[] = [], b: WakeEvent[] = [], stopA: WatchEnd[] = [];
  const release1 = pool.subscribe({ scope: scope(), revision: 'r1', start }, e => a.push(e), end => stopA.push(end));
  const release2 = pool.subscribe({ scope: scope(), revision: 'r1', start }, e => b.push(e), () => assert.fail('stopped without an end'));
  const original = started[0];
  // One engine learns the actual stream identity changed and re-subscribes under
  // a different verified scope, releasing its old subscription first.
  release2();
  const b2: WakeEvent[] = [];
  const release2b = pool.subscribe({ scope: scope({ hubIdentity: 'hub:h2', endpoint: 'https://hub2.invalid/hub' }), revision: 'r1', start },
    e => b2.push(e), () => assert.fail('stopped without an end'));
  assert.equal(started.length, 2, 'the new scope opens its own child');
  assert.equal(original.closeCount, 0, 'the old scope\'s remaining subscriber keeps its verified child');
  assert.deepEqual(stopA, [], 'the old scope\'s subscriber is never detached or migrated by another scope\'s rotation');
  original.emit(wake);
  assert.deepEqual(a, [wake]);
  assert.deepEqual(b2, [], 'the old child never reaches the migrated subscriber');
  started[1].emit({ priority: 'wake_idle' });
  assert.deepEqual(b2, [{ priority: 'wake_idle' }]);
  assert.deepEqual(a, [wake], 'the new child never reaches the old scope\'s subscriber');
  release1(); release2b();
  void pool.close();
});

test('a terminal refusal ends subscriptions without looping reconnects', async () => {
  const pool = createWatchPool({ log: memoryLog() });
  const started: FakeChild[] = [];
  const start = () => { const child = fakeChild(); started.push(child); return child; };
  const stopA: WatchEnd[] = [];
  const release1 = pool.subscribe({ scope: scope(), revision: 'r1', start }, () => assert.fail('no wake after a terminal end'), end => stopA.push(end));
  started[0].finish({ kind: 'terminal', status: 401 });
  await delay(1); // The end is delivered once the child's exit is observed.
  assert.deepEqual(stopA, [{ kind: 'terminal', status: 401 }]);
  release1(); // Releasing an ended subscription stays a no-op.
  await delay(1);
  assert.equal(started.length, 1, 'the pool itself never respawns after a terminal refusal');
  await pool.close();
  assert.equal(started.length, 1);
});

test('pool close closes every owned child and waits for their exit', async () => {
  const pool = createWatchPool({ log: memoryLog() });
  const started: FakeChild[] = [];
  const start = () => { const child = fakeChild(); started.push(child); return child; };
  const stopA: WatchEnd[] = [], stopB: WatchEnd[] = [];
  pool.subscribe({ scope: scope(), revision: 'r1', start }, () => {}, end => stopA.push(end));
  pool.subscribe({ scope: scope({ hubIdentity: 'hub:h2' }), revision: 'r1', start }, () => {}, end => stopB.push(end));
  const closing = pool.close();
  let settled = false;
  void closing.then(() => { settled = true; });
  assert.equal(started[0].closeCount, 1);
  assert.equal(started[1].closeCount, 1);
  await delay(20);
  assert.equal(settled, false, 'close waits for the owned children to exit');
  started[0].finish({ kind: 'reconnect' });
  started[1].finish({ kind: 'terminal', status: 403 });
  await closing;
  assert.deepEqual(stopA, [{ kind: 'reconnect' }]);
  assert.deepEqual(stopB, [{ kind: 'terminal', status: 403 }]);
  await pool.close(); // Idempotent.
  const before = started.length;
  pool.subscribe({ scope: scope(), revision: 'r1', start }, () => assert.fail(), () => assert.fail());
  assert.equal(started.length, before, 'a closed pool starts no child');
});

test('a start that throws tells its subscriber after subscribe() has returned', async () => {
  const pool = createWatchPool({ log: memoryLog() });
  const ends: WatchEnd[] = [], fail = () => { throw new Error('spawn E2BIG'); };
  const release = pool.subscribe({ scope: scope(), revision: 'r1', start: fail }, () => assert.fail('no wake'), end => ends.push(end));
  assert.deepEqual(ends, [], 'the caller has no release to compare with yet');
  await Promise.resolve();
  assert.deepEqual(ends, [{ kind: 'reconnect' }]);
  release();
  // The failure leaves nothing behind that a later start would join.
  const child = fakeChild(), wakes: WakeEvent[] = [];
  pool.subscribe({ scope: scope(), revision: 'r1', start: () => child }, e => wakes.push(e), () => {});
  child.emit(wake); assert.deepEqual(wakes, [wake]); assert.equal(ends.length, 1);
  child.finish({ kind: 'reconnect' }); await pool.close();
});

for (const by of ['its subscriber', 'the end of the pool'] as const) test(`a start that throws tells nobody after ${by} let go of it`, async () => {
  const pool = createWatchPool({ log: memoryLog() });
  const release = pool.subscribe({ scope: scope(), revision: 'r1', start: () => { throw new Error('spawn E2BIG'); } },
    () => assert.fail('no wake'), () => assert.fail('told after it was over'));
  if (by === 'its subscriber') release(); else await pool.close();
  await delay(1);
});

test('a watch child without pipes ends as a reconnect once its error comes', async () => {
  // What spawn() returns when no file descriptor is left: no stdio, no pid, and 'error' on the next tick.
  const bare = Object.assign(new EventEmitter(), { stdin: null, stdout: undefined, stderr: null, pid: undefined, exitCode: null, signalCode: null });
  const child = spawnWatchChild({ command: { file: 'vecnet', args: [] }, env: {}, log: memoryLog(), spawnChild: (() => bare) as unknown as typeof spawn });
  bare.emit('error', new Error('spawn vecnet EMFILE'));
  assert.deepEqual(await child.ended, { kind: 'reconnect' });
  child.close();
});

test('the pool goes on, and its subscriber hears of it, when no file descriptor is left for the pipe', { skip: process.platform === 'win32' && 'ulimit of a POSIX shell' }, () => {
  const src = JSON.stringify(new URL('../src/delivery/watch-pool.ts', import.meta.url).href);
  const run = spawnSync('/bin/sh', ['-c', 'ulimit -n 60; exec "$0" --disable-warning=ExperimentalWarning --input-type=module -e "$1"', process.execPath, `import { openSync } from 'node:fs';
    import { createWatchPool, spawnWatchChild } from ${src};
    const log = { info() {}, warn() {}, error() {} }, ends = [];
    try { for (;;) openSync('/dev/null'); } catch {}
    createWatchPool({ log }).subscribe({ scope: { hubIdentity: 'h', endpoint: 'h', streamOwner: 'o', credentialSlot: 'c', scope: 's' }, revision: 'r',
      start: () => spawnWatchChild({ command: { file: '/bin/true', args: [] }, env: {}, log }) }, () => {}, end => ends.push(end.kind));
    setTimeout(() => console.log(ends.join()), 50);`], { encoding: 'utf8', timeout: 60_000 });
  assert.equal(run.stdout, 'reconnect\n', run.stderr);
});

/** One binding whose watch the test starts and ends itself. */
function retryLab() {
  const clock = fakeClock(), said: [string, object][] = [], due: number[] = []; let config = 'a';
  const retry = createWatchRetry({ clock, config: () => config, retry: () => { due.push(clock.now()); }, warn: (what, meta) => { said.push([what, meta]); } });
  return { clock, retry, said, due, change(to: string) { config = to; },
    /** A watch that ends after `lived` ms, and the time until the next one is due. */
    fail(lived = 0, end: WatchEnd & { kind: 'reconnect' } = { kind: 'reconnect' }) {
      retry.started(); clock.advance(lived); retry.failed(end);
      const from = clock.now(), before = due.length;
      assert.equal(retry.waiting(), true);
      while (due.length === before) clock.advance(500);
      assert.equal(retry.waiting(), false);
      return due.at(-1)! - from;
    } };
}

test('a watch that keeps ending is started again after 1, 2, 4, 8, 15, 30 and 60 s', () => {
  const lab = retryLab();
  assert.deepEqual(Array.from({ length: 9 }, () => lab.fail()), [1000, 2000, 4000, 8000, 15_000, 30_000, 60_000, 60_000, 60_000]);
  // Not a success, however often it is started.
  assert.equal(lab.fail(59_999), 60_000);
  assert.equal(lab.fail(60_000), 1000, 'a watch that lived a minute worked'); assert.equal(lab.fail(), 2000);
  lab.retry.started(); lab.retry.worked(); lab.retry.failed({ kind: 'reconnect' });
  const from = lab.clock.now(), before = lab.due.length; lab.clock.advance(1000);
  assert.deepEqual(lab.due.slice(before), [from + 1000], 'so did one that announced a wake');
});

test('a changed config ends the delay within a second, and the count', () => {
  const lab = retryLab(); for (let i = 0; i < 6; i++) lab.fail();
  lab.retry.started(); lab.retry.failed({ kind: 'reconnect' }); lab.clock.advance(5000); const before = lab.due.length;
  lab.change('b'); assert.equal(lab.retry.waiting(), false, 'whoever asks first may start it');
  lab.retry.started(); lab.clock.advance(5000); assert.equal(lab.due.length, before, 'and it is not started twice');
  assert.equal(lab.fail(), 1000);
  for (let i = 0; i < 5; i++) lab.fail();
  lab.retry.started(); lab.retry.failed({ kind: 'reconnect' }); lab.clock.advance(5000); const then = lab.due.length;
  lab.change('c'); lab.clock.advance(1000); assert.equal(lab.due.length, then + 1, 'nobody has to ask');
  assert.equal(lab.fail(), 1000);
  // The config that this watch was started with is gone when it ends.
  for (let i = 0; i < 3; i++) lab.fail();
  lab.retry.started(); lab.change('d'); lab.retry.failed({ kind: 'reconnect' }); const from = lab.clock.now(), last = lab.due.length;
  lab.clock.advance(1000); assert.deepEqual(lab.due.slice(last), [from + 1000]);
});

test('one warning at the third failure, and one when the watch works again', () => {
  const lab = retryLab(), end = { kind: 'reconnect', code: 1, reason: 'relocation_unverified' } as const;
  lab.fail(0, end); lab.fail(0, end); assert.deepEqual(lab.said, []);
  for (let i = 0; i < 10; i++) lab.fail(0, end);
  const failing: [string, object] = ['failing', { failures: 3, code: 1, reason: 'relocation_unverified' }];
  assert.deepEqual(lab.said, [failing]);
  lab.change('b'); for (let i = 0; i < 4; i++) lab.fail(0, end);
  assert.deepEqual(lab.said, [failing, failing], 'a config that did not help is told, and is no success');
  lab.change('c'); lab.retry.started(); lab.clock.advance(59_999); assert.equal(lab.said.length, 2);
  lab.clock.advance(1); assert.deepEqual(lab.said, [failing, failing, ['recovered', {}]]);
  lab.retry.worked(); lab.clock.advance(120_000); assert.equal(lab.said.length, 3);
  lab.retry.failed({ kind: 'reconnect' }); lab.clock.advance(1000); lab.fail(); lab.fail();
  assert.deepEqual(lab.said.slice(3), [['failing', { failures: 3 }]], 'the next run of failures is told again');
});

test('a watch that its owner closed neither fails nor works again', () => {
  const lab = retryLab(); for (let i = 0; i < 3; i++) lab.fail();
  lab.retry.started(); lab.retry.closed(); lab.clock.advance(120_000);
  assert.deepEqual(lab.said.map(([what]) => what), ['failing']); assert.equal(lab.fail(), 8000);
  lab.retry.started(); lab.retry.failed({ kind: 'reconnect' }); const before = lab.due.length;
  lab.retry.reset(); lab.clock.advance(120_000); assert.equal(lab.due.length, before); assert.equal(lab.fail(), 1000);
});

test('the end of a watch child carries its exit code and the type of its own last line', async t => {
  const dir = mkdtempSync(join(tmpdir(), 'vn-wp-'));
  t.after(() => removeTree(dir));
  const own = { type: 'relocation_unverified', cursor: '', data: { text: 'not following https://other.invalid' } };
  const event = { type: 'delivery', cursor: 'e1.4', data: { message: { priority: 'hold' } } };
  for (const [i, [lines, end]] of ([
    [[event, own], { kind: 'reconnect', code: 3, reason: 'relocation_unverified' }],
    [[own, event], { kind: 'reconnect', code: 3 }],
    [[{ ...own, type: 'Any text https://other.invalid' }], { kind: 'reconnect', code: 3 }],
    [[], { kind: 'reconnect', code: 3 }],
  ] as [object[], WatchEnd][]).entries()) {
    const script = join(dir, `watch-${i}.mjs`);
    writeFileSync(script, `process.stderr.write('hub_identity_changed: secret');
process.stdout.write(${JSON.stringify(lines.map(line => JSON.stringify(line) + '\n').join(''))}, () => process.exit(3));`);
    const child = spawnWatchChild({ command: { file: process.execPath, args: [script] }, env: {}, log: memoryLog() });
    assert.deepEqual(await child.ended, end);
  }
  const missing = spawnWatchChild({ command: { file: join(dir, 'missing'), args: [] }, env: {}, log: memoryLog() });
  assert.deepEqual(await missing.ended, { kind: 'reconnect', reason: 'ENOENT' });
});

test('watch child parsing is bounded and notification-only', async t => {
  const dir = mkdtempSync(join(tmpdir(), 'vn-wp-'));
  t.after(() => removeTree(dir));
  const script = join(dir, 'watch.mjs');
  writeFileSync(script, `
const write = (s) => new Promise((resolve) => process.stdout.write(s, resolve));
const out = async (o) => { await write(JSON.stringify(o) + '\\n'); };
await write('not json\\n');
await out({ type: 'delivery', data: { delivery_id: 'w1', message: { priority: 'wake', text: 'secret body' } } });
await write('x'.repeat(1048577) + '\\n');            // oversized newline-terminated line
await write('y'.repeat(3 * 1048576) + '\\n');         // oversized line across many pipe chunks
await out({ type: 'delivery', data: { delivery_id: 'w2', message: { priority: 'wake_idle' } } });
await out({ type: 'delivery', data: { delivery_id: 'w3', message: { priority: 'hold' } } });
await out({ type: 'watch_stopped', cursor: 'stale', data: { status: 401 } });
await out({ type: 'watch_stopped', cursor: '', data: { status: 401, text: 'not reconnecting: hub answered HTTP 401' } });
process.exit(2);
`);
  const child = spawnWatchChild({ command: { file: process.execPath, args: [script] }, env: {}, log: memoryLog(), context: { threadId: 't1' } });
  const events: WakeEvent[] = [];
  child.onEvent(e => events.push(e));
  assert.deepEqual(await child.ended, { kind: 'terminal', status: 401 });
  assert.deepEqual(events, [{ priority: 'wake' }, { priority: 'wake_idle' }],
    'malformed and oversized lines yield no wake and no message body is ever emitted');
});

test('closing a watch child synchronously fences its events and terminates the process', async t => {
  const dir = mkdtempSync(join(tmpdir(), 'vn-wp-'));
  t.after(() => removeTree(dir));
  const script = join(dir, 'watch.mjs');
  writeFileSync(script, `
const out = (o) => process.stdout.write(JSON.stringify(o) + '\\n');
setInterval(() => out({ type: 'delivery', data: { delivery_id: 'w1', message: { priority: 'wake' } } }), 20);
`);
  const child = spawnWatchChild({ command: { file: process.execPath, args: [script] }, env: {}, log: memoryLog(), context: { threadId: 't1' } });
  const events: WakeEvent[] = [];
  child.onEvent(e => events.push(e));
  for (let i = 0; i < 500 && events.length === 0; i++) await delay(10);
  assert.ok(events.length >= 1, 'events flow before the close');
  child.close();
  const atClose = events.length;
  await delay(150);
  assert.equal(events.length, atClose, 'no event callback fires after the synchronous close fence');
  assert.deepEqual(await child.ended, { kind: 'reconnect' });
});
