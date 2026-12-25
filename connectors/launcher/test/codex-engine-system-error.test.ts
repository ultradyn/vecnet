import { test } from 'node:test';
import assert from 'node:assert/strict';
import { threadId, minute, hour, harness, active, eventually, ambiguousAfterAccept } from './codex-engine-harness.ts';
import type { RecoveryHarness } from './codex-engine-harness.ts';
import type { AllowedMethod } from '../src/codex/protocol.ts';

const skip = process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts';
const day = 24 * hour, second = 1000;
const failed = (error?: string, retryAt?: number) => ({ live: false, reason: 'system_error', ...(error ? { error } : {}),
  ...(retryAt !== undefined ? { retry_at: new Date(retryAt).toISOString() } : {}) });
const window = (usedPercent: number, resetsAtMs: number) => ({ usedPercent, windowDurationMins: 300, resetsAt: resetsAtMs / 1000 });
const inHours = (h: RecoveryHarness, n: number) => Math.ceil(h.clock.now() / second) * second + n * hour; // Codex names whole seconds.
let wakes = 0;
const queue = (h: RecoveryHarness, priority = 'wake') => h.wake([{ id: `q${++wakes}`, priority }]);
const starts = (h: RecoveryHarness) => h.sends().filter(r => r.method === 'turn/start').length;
const ids = (h: RecoveryHarness) => h.sends().map(r => (r.params as any).clientUserMessageId);
async function fail(h: RecoveryHarness, info: unknown, limits?: unknown) { h.fake.failTurn(threadId, info, limits); await h.sync(); }
/** No turn starts until `at`, and exactly one does then. */
async function startsAt(h: RecoveryHarness, at: number, what: string) {
  const before = starts(h);
  await h.tick(at - h.clock.now() - 10 * second); assert.equal(starts(h), before, `${what}: too early`);
  await h.tick(11 * second); await eventually(() => starts(h) === before + 1, what);
  await h.tick(second); assert.equal(starts(h), before + 1, `${what}: only one`);
}

for (const [name, info, kind] of [['a policy refusal', 'cyberPolicy', 'cyberPolicy'], ['an unnamed error', 'other', 'other'], ['a missing kind', undefined, undefined],
  ['a refused access', { httpConnectionFailed: { httpStatusCode: 403 } }, 'httpConnectionFailed'], ['a limit without a known reset', 'usageLimitExceeded', 'usageLimitExceeded']] as const) {
  test(`${name} is reported and never woken, until a person starts a turn`, { skip }, async t => {
    const h = await harness(t, { status: active });
    await queue(h, 'wake_idle'); await fail(h, info); await queue(h);
    for (const ms of [minute, hour, day]) await h.tick(ms);
    assert.equal(h.sends().length, 0); assert.deepEqual(h.rows(), []);
    assert.deepEqual(h.engine.liveness(), failed(kind));
    assert.deepEqual(h.engine.runtimeStatus(), { state: 'blocked', delivery: 'unavailable', reason: 'system_error', version: '0.166.0' });
    h.fake.personTurn(threadId); await h.sync(); await h.tick(second);
    await eventually(() => h.sends().length === 1, 'the running turn takes the wake');
    assert.equal(h.sends()[0].method, 'turn/steer'); assert.equal(h.engine.runtimeStatus().state, 'working');
    h.fake.setThread({ id: threadId, status: { type: 'idle' } }); await h.sync(); await h.tick(second);
    await eventually(() => starts(h) === 1, 'and idle takes the wake_idle');
    assert.deepEqual(h.engine.liveness(), { live: true });
  });
}

test('a temporary error is woken once after 1, 5, 15, 30 and then every 60 minutes', { skip }, async t => {
  const h = await harness(t, { status: active });
  const kinds = ['serverOverloaded', { responseStreamDisconnected: { httpStatusCode: null } }, { httpConnectionFailed: { httpStatusCode: 502 } },
    { responseStreamConnectionFailed: { httpStatusCode: 503 } }, 'serverOverloaded', 'serverOverloaded'];
  for (const [n, minutes] of [1, 5, 15, 30, 60, 60].entries()) {
    await queue(h, 'wake_idle'); await fail(h, kinds[n]);
    const at = h.clock.now() + minutes * minute, live = h.engine.liveness() as any;
    assert.equal(live.reason, 'system_error'); assert.ok(Math.abs(Date.parse(live.retry_at) - at) < second, `${live.retry_at} is not ${minutes} minutes away`);
    assert.equal(h.engine.subscribed(), true, 'the next error can only be read while subscribed');
    await queue(h); // A new message does not bring the wake forward.
    await startsAt(h, at, `wake after ${minutes} minutes`);
  }
  assert.equal(new Set(ids(h)).size, ids(h).length, 'no wake is sent twice');
  const warned = h.log.entries.filter(e => e.msg === 'codex_turn_failed'); assert.equal(warned.length, 6);
  // This one ends well: the count starts again.
  h.fake.setThread({ id: threadId, status: { type: 'idle' } }); await h.sync(); await h.tick(second);
  await queue(h); await h.tick(second); await eventually(() => starts(h) === 7);
  await fail(h, 'serverOverloaded'); await queue(h); await startsAt(h, h.clock.now() + minute - 2 * second, 'the first delay again');
});

test('a turn that a person starts begins the delays again', { skip }, async t => {
  const h = await harness(t, { status: active });
  await fail(h, 'serverOverloaded'); await queue(h); await h.tick(minute); await eventually(() => starts(h) === 1);
  await fail(h, 'serverOverloaded'); assert.equal(Date.parse((h.engine.liveness() as any).retry_at) - h.clock.now() > 4 * minute, true);
  h.fake.personTurn(threadId); await h.sync(); await fail(h, 'serverOverloaded');
  await queue(h); await startsAt(h, h.clock.now() + minute - 2 * second, 'one minute after the person\'s turn');
  // Their refused turn ends vecnet's own waiting too.
  h.fake.setThread({ id: threadId, status: { type: 'idle' } }); await h.sync();
  h.fake.personTurn(threadId); await h.sync(); await fail(h, 'cyberPolicy'); await queue(h); await h.tick(2 * hour);
  assert.equal(starts(h), 2); assert.deepEqual(h.engine.liveness(), failed('cyberPolicy'));
});

test('a usage limit is woken at its reset, and not before the delay that is due', { skip }, async t => {
  const h = await harness(t, { status: active }), first = inHours(h, 2);
  await queue(h, 'wake_idle'); await fail(h, 'usageLimitExceeded', { primary: window(100, first), secondary: window(40, first + 5 * day) });
  assert.deepEqual(h.engine.liveness(), failed('usageLimitExceeded', first));
  await startsAt(h, first, 'wake at the reset');
  // Still refused, and the reset it names is over: the second delay counts.
  await fail(h, 'usageLimitExceeded', { primary: window(100, first) }); await queue(h);
  await startsAt(h, h.clock.now() + 5 * minute - 2 * second, 'wake after five minutes');
  // Limits of an earlier turn say nothing about this one.
  await fail(h, 'usageLimitExceeded'); await queue(h); await h.tick(day);
  assert.equal(starts(h), 2); assert.deepEqual(h.engine.liveness(), failed('usageLimitExceeded'));
});

test('a restart keeps the delay, the reset and the count, and reads the kind from history', { skip }, async t => {
  const h = await harness(t, { status: active }), reset = inHours(h, 3);
  await queue(h, 'wake_idle'); await fail(h, 'usageLimitExceeded', { primary: window(100, reset) });
  await h.tick(minute); await h.restart();
  assert.deepEqual(h.engine.liveness(), failed('usageLimitExceeded', reset)); assert.equal(starts(h), 0);
  await startsAt(h, reset, 'wake at the reset after a restart');
  await fail(h, 'serverOverloaded'); const at = (h.engine.liveness() as any).retry_at;
  await queue(h); await h.restart();
  assert.deepEqual(h.engine.liveness(), { ...failed('serverOverloaded'), retry_at: at }, 'the second delay goes on');
  await startsAt(h, Date.parse(at), 'wake after the second delay');
});

test('a failure that happened while the connector was away counts from its end', { skip }, async t => {
  const h = await harness(t, { status: active }); await h.engine.stop();
  h.fake.failTurn(threadId, 'serverOverloaded'); h.clock.advance(hour);
  h.plan.items.push({ id: 'late', priority: 'wake' }); await h.restart();
  await h.tick(3 * second); await eventually(() => starts(h) === 1, 'the first delay is long over');
  await h.tick(minute); assert.equal(starts(h), 1);
});

test('loading the thread again does not let a wake through after a refusal', { skip }, async t => {
  // A loaded thread has forgotten the error: Codex calls it idle.
  let loads = 0;
  const h = await harness(t, { status: active, binding: { origin: 'launcher', ensureLoaded: async () => {
    loads++; h.fake.setThread({ id: threadId, status: { type: 'idle' } }); return true; } } });
  await queue(h, 'wake_idle'); await fail(h, 'cyberPolicy');
  h.fake.setThread({ id: threadId, status: { type: 'notLoaded' } }); h.fake.notify('thread/closed', { threadId }); await h.sync();
  for (let i = 0; i < 4; i++) await h.tick(minute);
  assert.equal(loads, 1); assert.equal(h.sends().length, 0); assert.deepEqual(h.engine.liveness(), failed('cyberPolicy'));
  await h.restart(); await h.tick(hour);
  assert.equal(h.sends().length, 0); assert.deepEqual(h.engine.liveness(), failed('cyberPolicy'));
});

test('a send whose answer is lost uses its delay, and is not repeated', { skip }, async t => {
  const h = await harness(t, { status: active, wrap: ambiguousAfterAccept() });
  await queue(h, 'wake_idle'); await fail(h, 'serverOverloaded'); await h.tick(minute);
  await eventually(() => starts(h) === 1); await h.tick(2 * second); await eventually(() => h.engine.state() === 'ready');
  await fail(h, 'serverOverloaded'); await queue(h);
  await startsAt(h, h.clock.now() + 5 * minute - 2 * second, 'the next wake after the second delay');
  assert.equal(new Set(ids(h)).size, 2); assert.deepEqual(h.rows().filter(r => r.state !== 'pending'), []);
});

test('a wake that Codex turns away in this state waits for the next delay', { skip }, async t => {
  const h = await harness(t, { status: active });
  await queue(h, 'wake_idle'); await fail(h, 'serverOverloaded'); h.fake.failNext('turn/start', { code: -32603, message: 'internal error' });
  await h.tick(minute); await eventually(() => starts(h) === 1); await h.tick(4 * minute); assert.equal(starts(h), 1);
  await h.tick(minute); await eventually(() => starts(h) === 2, 'the same wake after five minutes');
  assert.equal(ids(h)[0], ids(h)[1]); assert.equal(h.fake.requests.filter(r => r.method === 'turn/start').length, 2);
});

test('a Codex without context entries still gets the wake of this delay', { skip }, async t => {
  const h = await harness(t, { status: active });
  await queue(h, 'wake_idle'); await fail(h, 'serverOverloaded'); h.fake.failNext('turn/start', { code: -32602, message: 'unknown field additionalContext' });
  await h.tick(minute); await eventually(() => starts(h) === 2, 'the pointer follows at once');
  assert.equal((h.sends()[1].params as any).additionalContext, undefined);
  await h.sync(); await fail(h, 'serverOverloaded');
  assert.ok(Date.parse((h.engine.liveness() as any).retry_at) - h.clock.now() > 4 * minute, 'one delay is used, not two');
  assert.ok(Date.parse((h.engine.liveness() as any).retry_at) - h.clock.now() <= 5 * minute);
});

test('history that shows the failed turn late is read again', { skip }, async t => {
  let early = 0;
  const h = await harness(t, { status: active, wrap: rpc => ({ ...rpc, async call<T>(m: AllowedMethod, p: unknown, ms: number): Promise<T> {
    const result = await rpc.call<any>(m, p, ms);
    // As 0.170.0 answers between the error and the end of the turn.
    if (m === 'thread/turns/list' && early > 0 && result.data[0]?.status === 'failed') { early--; Object.assign(result.data[0], { status: 'interrupted', error: null, completedAt: null }); }
    return result;
  } }) });
  early = 6; await queue(h, 'wake_idle'); await fail(h, 'serverOverloaded');
  assert.equal(h.sends().length, 0);
  for (let i = 0; i < 8 && early; i++) await h.tick(minute);
  assert.equal(early, 0); await h.tick(minute); await eventually(() => starts(h) === 1);
});

test('a refusal that comes in just before the wake stops it', { skip }, async t => {
  let refuse = false;
  const h = await harness(t, { status: active, wrap: rpc => ({ ...rpc, async call<T>(m: AllowedMethod, p: unknown, ms: number): Promise<T> {
    const result = await rpc.call<any>(m, p, ms);
    if (m === 'thread/turns/list' && refuse) result.data.unshift({ id: 'newer', status: 'failed', items: [], error: { message: '', codexErrorInfo: 'cyberPolicy' } });
    return result;
  } }) });
  await queue(h, 'wake_idle'); await fail(h, 'serverOverloaded'); refuse = true; await h.tick(hour);
  assert.equal(h.sends().length, 0); assert.deepEqual(h.engine.liveness(), failed('cyberPolicy'));
});

test('an error inside the resume guard still leaves the wake a next try', { skip }, async t => {
  const h = await harness(t);
  h.disconnect(); await h.sync(); await h.tick(1000); await eventually(() => h.engine.state() === 'ready'); await h.sync();
  h.fake.setThread({ id: threadId, status: { type: 'notLoaded' } }); h.fake.notify('thread/closed', { threadId }); await h.sync();
  h.fake.attachOther(threadId); h.fake.personTurn(threadId); await h.sync(); await fail(h, 'serverOverloaded');
  await queue(h); await h.tick(2 * minute);
  await eventually(() => starts(h) === 1, 'the wake after the first delay');
});
