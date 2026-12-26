import { test } from 'node:test';
import type { TestContext } from 'node:test';
import assert from 'node:assert/strict';
import { mkdirSync, rmdirSync, writeFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { threadId, minute, hour, harness, active, eventually, ambiguousAfterAccept, deliveryGuards } from './codex-engine-harness.ts';
import type { RecoveryHarness } from './codex-engine-harness.ts';
import type { AllowedMethod } from '../src/codex/protocol.ts';
import { CodexRpcError } from '../src/codex/rpc.ts';
import type { CodexRpc } from '../src/codex/rpc.ts';
import { ownerOf } from '../src/codex/ownership.ts';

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

test('a wake that Codex turns away in this state waits for the next delay, however often', { skip }, async t => {
  const h = await harness(t, { status: active });
  await queue(h, 'wake_idle'); await fail(h, 'serverOverloaded');
  for (let i = 0; i < 6; i++) h.fake.failNext('turn/start', { code: -32603, message: 'internal error' });
  let at = h.clock.now() + minute;
  for (const [n, minutes] of [5, 15, 30, 60, 60, 60, 60].entries()) {
    await startsAt(h, at, `try ${n + 1}`); at = Date.parse((h.engine.liveness() as any).retry_at ?? '') || 0;
    if (n < 6) assert.ok(Math.abs(at - h.clock.now() - minutes * minute) < 5 * second, `try ${n + 1} leaves ${minutes} minutes`);
  }
  assert.equal(new Set(ids(h)).size, 1, 'the same wake each time');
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

test('a delay that goes on while the thread is unloaded still ends in a wake', { skip }, async t => {
  const h = await harness(t, { status: active }), reset = inHours(h, 2);
  await queue(h, 'wake_idle'); await fail(h, 'usageLimitExceeded', { primary: window(100, reset) });
  h.fake.setThread({ id: threadId, status: { type: 'notLoaded' } }); h.fake.notify('thread/closed', { threadId }); await h.sync();
  await h.tick(10 * minute); assert.deepEqual(h.engine.liveness(), { live: false, reason: 'not_loaded' });
  h.fake.setThread({ id: threadId, status: { type: 'idle' } }); await h.sync(); await h.tick(second);
  assert.deepEqual(h.engine.liveness(), failed('usageLimitExceeded', reset));
  await startsAt(h, reset, 'wake at the reset');
});

test('a turn made elsewhere while the thread was unloaded clears the state', { skip }, async t => {
  // A person can resume the thread in a Codex that does not use this app-server.
  const h = await harness(t, { status: active });
  await queue(h, 'wake_idle'); await fail(h, 'cyberPolicy');
  h.fake.setThread({ id: threadId, status: { type: 'notLoaded' } }); h.fake.notify('thread/closed', { threadId }); await h.sync(); await h.tick(minute);
  h.fake.addTurns(threadId, 1); h.fake.setThread({ id: threadId, status: { type: 'idle' } }); await h.sync(); await h.tick(5 * second);
  await eventually(() => starts(h) === 1, 'the waiting message goes out');
});

test('an error that comes while history is read is read as well', { skip }, async t => {
  let during: (() => void) | undefined;
  const h = await harness(t, { status: active, wrap: rpc => ({ ...rpc, async call<T>(m: AllowedMethod, p: unknown, ms: number): Promise<T> {
    const result = await rpc.call<any>(m, p, ms);
    if (m === 'thread/turns/list' && during) {
      const act = during; during = undefined;
      Object.assign(result.data[0], { status: 'interrupted', error: null }); act(); await rpc.call('thread/read', { threadId }, ms);
    }
    return result;
  } }) });
  const turn = 'active'; let notices = 0;
  during = () => { notices++; h.fake.notifySubscribers(threadId, 'turn/completed', { threadId, turn: { id: turn, status: 'failed' } }); };
  await fail(h, 'cyberPolicy'); await h.tick(second);
  assert.equal(notices, 1); assert.deepEqual(h.engine.liveness(), failed('cyberPolicy'), 'without waiting for the heartbeat');
});

test('a turn that a person interrupts is no failed turn', { skip }, async t => {
  const h = await harness(t, { status: active });
  await queue(h, 'wake_idle'); await fail(h, 'cyberPolicy');
  h.fake.personTurn(threadId); await h.sync(); h.fake.interruptTurn(threadId); await h.sync(); await h.tick(second);
  await eventually(() => starts(h) === 1);
});

test('a damaged record or an impossible time does not stop the reports', { skip }, async t => {
  const h = await harness(t, { status: active });
  await queue(h, 'wake_idle'); await fail(h, 'serverOverloaded'); await h.engine.stop();
  const key = h.kv.keys('failed_turn:')[0], saved = JSON.parse(h.kv.get(key)!);
  assert.deepEqual(Object.keys(saved).sort(), ['retryAt', 'since', 'step', 'turnId'], 'no error text and no kind is kept');
  for (const bad of ['{', 'null', '[]', JSON.stringify({ ...saved, step: -1 }), JSON.stringify({ ...saved, retryAt: 1e300 }), JSON.stringify({ ...saved, key: 7 })]) {
    h.kv.set(key, bad); await h.restart();
    const live = h.engine.liveness() as any;
    assert.equal(live.reason, 'system_error', bad); assert.ok(Date.parse(live.retry_at) - h.clock.now() <= minute, bad);
    await h.engine.stop();
  }
  h.fake.addTurns(threadId, 1);
  for (const bad of ['{', 'null', '[]', '{"at":1e300}']) {
    h.fake.setThread({ id: threadId, status: { type: 'idle' } }); // The wake of the round before began a turn.
    h.kv.set(key.replace('failed_turn', 'thread_error'), bad); await h.restart(); assert.deepEqual(h.engine.liveness(), { live: true }, bad); await h.engine.stop();
  }
});

test('an old failure that history still shows during the next turn does not outlive that turn', { skip }, async t => {
  let lag = false, quiet = false;
  const h = await harness(t, { status: active, wrap: rpc => ({ ...rpc,
    onNotification(fn) { rpc.onNotification((m, p) => { if (!quiet || m !== 'turn/completed') fn(m, p); }); },
    async call<T>(m: AllowedMethod, p: unknown, ms: number): Promise<T> {
      const result = await rpc.call<any>(m, p, ms);
      if (m === 'thread/turns/list' && lag) result.data = [{ id: 'active', status: 'failed', items: [], error: { message: '', codexErrorInfo: 'cyberPolicy' } }];
      return result;
    } }) });
  await fail(h, 'cyberPolicy'); assert.deepEqual(h.engine.liveness(), failed('cyberPolicy'));
  lag = quiet = true; h.fake.personTurn(threadId); await h.sync(); await queue(h);
  assert.equal(h.sends().length, 0, 'there is no turn to steer yet'); assert.deepEqual(h.engine.liveness(), { live: true });
  lag = false; h.fake.setThread({ id: threadId, status: { type: 'idle' } }); await h.sync(); await h.tick(20 * second);
  await eventually(() => starts(h) === 1); assert.deepEqual(h.engine.liveness(), { live: true });
});

/** Something that runs before a request goes out, or after its answer. */
type Hook = { before?(m: AllowedMethod, p: any, rpc: CodexRpc): void; after?(m: AllowedMethod, result: any, rpc: CodexRpc): void; notice?(m: string): void };
const wrapped = (hook: Hook) => (rpc: CodexRpc): CodexRpc => ({ ...rpc,
  onNotification(fn) { rpc.onNotification((m, p) => { fn(m, p); hook.notice?.(m); }); },
  async call<T>(m: AllowedMethod, p: unknown, ms: number): Promise<T> {
    hook.before?.(m, p, rpc); const result = await rpc.call<T>(m, p, ms); hook.after?.(m, result, rpc); return result;
  } });
async function unload(h: RecoveryHarness) {
  h.fake.setThread({ id: threadId, status: { type: 'notLoaded' } }); h.fake.notify('thread/closed', { threadId }); await h.sync();
}
async function idle(h: RecoveryHarness) { h.fake.setThread({ id: threadId, status: { type: 'idle' } }); await h.sync(); await h.tick(second); }

for (const held of ['claim', 'guard'] as const) test(`a refusal that comes and goes while the ${held} runs stops the wake`, { skip }, async t => {
  // After too many denials Codex calls the thread idle again, so the status does not tell.
  let ended = 0;
  const h = await harness(t, { wrap: wrapped({ notice: m => { if (m === 'turn/completed') ended++; } }) });
  const gate = join(dirname(h.binding.configPath!), 'gate'), lock = h.plan.trace + '.lock';
  if (held === 'claim') { h.plan.hookGate = gate; h.save(); } else mkdirSync(lock);
  const runs = () => held === 'claim' ? h.records().filter(r => r.hookClaimed).length : deliveryGuards(h).length, before = runs();
  const wake = queue(h); await eventually(() => runs() > before, `${held} runs`);
  h.fake.personTurn(threadId); h.fake.interruptTurn(threadId, 'tooManyDenials'); await eventually(() => ended === 1);
  if (held === 'claim') writeFileSync(gate, 'open'); else rmdirSync(lock);
  await wake; for (const ms of [20 * second, minute, hour]) await h.tick(ms);
  assert.equal(h.sends().length, 0); assert.deepEqual(h.engine.liveness(), failed('tooManyDenials')); assert.deepEqual(h.rows(), []);
  h.fake.personTurn(threadId); await h.sync(); await h.tick(second); await eventually(() => h.sends().length === 1, 'released for the next turn');
});

test('a limit that is hit while the connection is down gets no reset from an earlier one', { skip }, async t => {
  const h = await harness(t, { status: active }), first = inHours(h, 1);
  await queue(h, 'wake_idle'); await fail(h, 'usageLimitExceeded', { primary: window(100, first) }); assert.deepEqual(h.engine.liveness(), failed('usageLimitExceeded', first));
  h.disconnect(); await eventually(() => h.engine.state() === 'unreachable');
  h.fake.personTurn(threadId); h.fake.failTurn(threadId, 'usageLimitExceeded');
  await h.tick(second); await eventually(() => h.engine.state() === 'ready'); await h.sync();
  assert.deepEqual(h.engine.liveness(), failed('usageLimitExceeded')); await h.tick(2 * hour); assert.equal(starts(h), 0);
});

test('a clock that is set back does not stretch a delay', { skip }, async t => {
  const h = await harness(t, { status: active, binding: { expiresAt: 1000 * hour } }), { now } = h.clock; let back = 0; h.clock.now = () => now() - back;
  await h.tick(2 * day); await queue(h, 'wake_idle'); await fail(h, 'serverOverloaded');
  back = day; await h.tick(minute);
  assert.ok(Date.parse((h.engine.liveness() as any).retry_at) - h.clock.now() <= minute, 'the delay is counted from now');
  assert.equal(starts(h), 0); await h.tick(minute); await eventually(() => starts(h) === 1); assert.equal(starts(h), 1);
  // The same for a restart that finds the old time in the ledger.
  await fail(h, 'serverOverloaded'); await queue(h); back += day; await h.restart(); await h.tick(second);
  assert.ok(Date.parse((h.engine.liveness() as any).retry_at) - h.clock.now() <= 5 * minute);
});

for (const restart of [false, true]) test(`a clock that is set back moves the delay after a limit, but not a reset${restart ? ', also over a restart' : ''}`, { skip }, async t => {
  const h = await harness(t, { status: active, binding: { expiresAt: 1000 * hour } }), { now } = h.clock; let back = 0; h.clock.now = () => now() - back;
  const setBack = async (ms: number) => { back += ms; if (restart) await h.restart(); else await h.tick(minute); }; // The running engine looks once a minute.
  await h.tick(2 * day); await queue(h, 'wake_idle');
  await fail(h, 'usageLimitExceeded', { primary: window(100, inHours(h, 0) - minute) }); // Over already, so the first delay counts.
  await setBack(day); assert.ok(Date.parse((h.engine.liveness() as any).retry_at) - h.clock.now() <= minute, 'the delay is counted from now');
  await h.tick(minute + second); await eventually(() => starts(h) === 1);
  const reset = inHours(h, 3); await fail(h, 'usageLimitExceeded', { primary: window(100, reset) }); await queue(h, 'wake_idle'); await setBack(2 * hour);
  assert.deepEqual(h.engine.liveness(), failed('usageLimitExceeded', reset)); await startsAt(h, reset, 'the wake at the reset');
  // The try at the reset leaves a delay again.
  await fail(h, 'usageLimitExceeded', { primary: window(100, reset) }); await queue(h, 'wake_idle'); await setBack(day);
  assert.ok(Date.parse((h.engine.liveness() as any).retry_at) - h.clock.now() <= 15 * minute, 'and that one is counted from now too');
});

for (const last of ['push', 'resume'] as const) test(`a clock that is set back just after a ${last} does not hold the next turn`, { skip }, async t => {
  const h = await harness(t, last === 'push' ? {} : { status: active }), { now } = h.clock; let back = 0; h.clock.now = () => now() - back;
  h.deps.minGapMs = 5 * second + 1; await h.tick(hour); // As in the product. The harness takes a timer of exactly 5 s for a running CLI.
  if (last === 'push') await wokenThenFails(h, 'serverOverloaded'); else { await fail(h, 'serverOverloaded'); await queue(h, 'wake_idle'); await reconnect(h); }
  const before = starts(h); back = 40 * minute; for (let i = 0; i < 12; i++) await h.tick(15 * second);
  await eventually(() => starts(h) === before + 1, 'the turn after the first delay, and not after 40 minutes');
});

test('a reset more than 35 days ahead is no known reset', { skip }, async t => {
  const h = await harness(t, { status: active, binding: { expiresAt: 100 * day } }), near = inHours(h, 34 * 24), far = inHours(h, 36 * 24);
  await fail(h, 'usageLimitExceeded', { primary: window(100, near) }); assert.deepEqual(h.engine.liveness(), failed('usageLimitExceeded', near));
  h.fake.personTurn(threadId); await h.sync(); await fail(h, 'usageLimitExceeded', { primary: window(100, far) });
  assert.deepEqual(h.engine.liveness(), failed('usageLimitExceeded'));
});

for (const [dormant, told] of [[2, false], [3, false], [4, true]] as const) test(`with idle dormancy after ${dormant} hours, a reset in three hours is ${told ? 'a' : 'no'} next try`, { skip }, async t => {
  const h = await harness(t, { status: active, binding: { idleDormantMs: dormant * hour } });
  await queue(h, 'wake_idle'); const at = inHours(h, 3); h.clock.advance(at - 3 * hour - h.clock.now()); await h.sync(); await fail(h, 'usageLimitExceeded', { primary: window(100, at) });
  assert.deepEqual(h.engine.liveness(), failed('usageLimitExceeded', told ? at : undefined));
  await h.tick(3 * hour); await h.tick(5 * second);
  if (told) await eventually(() => starts(h) === 1); else { assert.equal(starts(h), 0); assert.deepEqual(h.engine.liveness(), { live: false, reason: 'idle_stale' }); }
});

for (const [hours, told] of [[2, false], [4, true]] as const) test(`with a binding that ends after ${hours} hours, a reset in three hours is ${told ? 'a' : 'no'} next try`, { skip }, async t => {
  const h = await harness(t, { status: active, binding: { expiresAt: hours * hour } }), at = inHours(h, 3);
  await queue(h, 'wake_idle'); await fail(h, 'usageLimitExceeded', { primary: window(100, at) });
  assert.deepEqual(h.engine.liveness(), failed('usageLimitExceeded', told ? at : undefined));
  if (told) { await startsAt(h, at, 'the wake at the reset'); return; }
  h.binding.expiresAt = at; assert.deepEqual(h.engine.liveness(), failed('usageLimitExceeded'), 'an end at the reset is too early');
  h.binding.expiresAt = at + hour; h.saveAuthority(); assert.deepEqual(h.engine.liveness(), failed('usageLimitExceeded', at), 'renewed');
  await startsAt(h, at, 'the wake at the reset');
});

test('history that cannot be read is asked for once a minute, not every few seconds', { skip }, async t => {
  let broken = false, reads = 0;
  const h = await harness(t, { status: active, wrap: wrapped({ before: m => {
    if (m === 'thread/turns/list' && broken) { reads++; throw new CodexRpcError(-32603, 'internal error'); }
  } }) });
  broken = true; await queue(h, 'wake_idle'); await fail(h, 'serverOverloaded'); reads = 0;
  for (let i = 0; i < 16; i++) await h.tick(15 * second);
  assert.ok(reads >= 3 && reads <= 5, `${reads} reads in four minutes`); assert.equal(h.sends().length, 0);
  broken = false; await h.tick(minute); await h.tick(second); await eventually(() => starts(h) === 1, 'the first delay is long over');
});

for (const last of ['interrupted', 'completed'] as const) test(`an error that history never names holds the thread after a reload too (last turn ${last})`, { skip }, async t => {
  const h = await harness(t, { status: active }); await queue(h, 'wake_idle');
  if (last === 'interrupted') h.fake.interruptTurn(threadId);
  h.fake.setThread({ id: threadId, status: { type: 'systemError' } }); await h.sync(); for (let i = 0; i < 3; i++) await h.tick(minute);
  assert.equal(starts(h), 0); assert.deepEqual(h.engine.liveness(), failed());
  await unload(h); await h.tick(minute); await idle(h); await h.tick(5 * second);
  assert.equal(starts(h), 0); assert.deepEqual(h.engine.liveness(), failed());
  await h.restart(); await h.tick(minute); assert.equal(starts(h), 0); assert.deepEqual(h.engine.liveness(), failed());
  h.fake.personTurn(threadId); await h.sync(); await idle(h); await eventually(() => starts(h) === 1, 'a newer turn ends it');
});

/** While one of these lasts, the connector does not read history. Each returns what ends it. */
const unread: Record<string, (h: RecoveryHarness) => Promise<() => void>> = {
  'the hub is away': async h => { writeFileSync(h.plan.trace + '.beside', JSON.stringify({ verifyFailure: true })); await h.tick(minute); return () => writeFileSync(h.plan.trace + '.beside', '{}'); },
  'the binding is over the limit': async h => { h.engine.setOverLimit(true); await h.sync(); return () => h.engine.setOverLimit(false); },
};
for (const [name, begin] of Object.entries(unread)) {
  /** The thread stops on an error that no turn shows, and is loaded again before history can be read. */
  const missed = async (t: TestContext, meanwhile: (h: RecoveryHarness) => Promise<void> = async () => {}) => {
    const h = await harness(t, { status: active }), end = await begin(h);
    h.fake.interruptTurn(threadId); h.fake.setThread({ id: threadId, status: { type: 'systemError' } }); await h.sync();
    assert.deepEqual(h.engine.liveness(), { live: false, reason: name === 'the hub is away' ? 'identity_unverified' : 'over_limit' });
    await h.tick(minute); await meanwhile(h); await unload(h); await idle(h);
    end(); await h.tick(minute); await queue(h, 'wake_idle'); return h;
  };
  test(`an error that no turn shows counts also when ${name} at that moment`, { skip }, async t => {
    const h = await missed(t); for (const ms of [minute, hour]) await h.tick(ms);
    assert.equal(starts(h), 0); assert.deepEqual(h.engine.liveness(), failed());
    await h.restart(); await h.tick(hour); assert.equal(starts(h), 0); assert.deepEqual(h.engine.liveness(), failed());
    h.fake.personTurn(threadId); await h.sync(); await idle(h); await eventually(() => starts(h) === 1, 'the wake follows the next good turn');
  });
  test(`a newer turn ends that error too when ${name}`, { skip }, async t => {
    const person = await missed(t, async h => { h.fake.personTurn(threadId); await h.sync(); }); await eventually(() => starts(person) === 1, 'a turn in this Codex');
    const other = await missed(t, async h => { h.fake.addTurns(threadId, 1); }); await eventually(() => starts(other) === 1, 'a turn in another one');
  });
}

test('an error that no turn shows survives a restart before history is read', { skip }, async t => {
  const h = await harness(t, { status: active }); h.engine.setOverLimit(true); await h.sync();
  h.fake.interruptTurn(threadId); h.fake.setThread({ id: threadId, status: { type: 'systemError' } }); await h.sync(); await h.engine.stop();
  h.fake.setThread({ id: threadId, status: { type: 'idle' } }); await h.restart(); await queue(h, 'wake_idle'); await h.tick(hour);
  assert.equal(starts(h), 0); assert.deepEqual(h.engine.liveness(), failed());
});

test('history that names the error wins, also when it is read later', { skip }, async t => {
  const h = await harness(t, { status: active }); h.engine.setOverLimit(true); await h.sync(); await fail(h, 'serverOverloaded'); const at = later(h, 1);
  await unload(h); await idle(h); h.engine.setOverLimit(false); await h.sync(); await queue(h, 'wake_idle'); await h.sync();
  assert.equal((h.engine.liveness() as any).error, 'serverOverloaded'); await startsAt(h, at, 'the first delay');
});

// While Codex says systemError, no turn in the history ends that, whenever it began.
/** Start times are whole seconds, so the turn must be a second old to be seen as earlier. */
async function elsewhere(h: RecoveryHarness, ended?: object) { h.fake.addTurns(threadId, 1, ended); await h.tick(second); }
async function reconnect(h: RecoveryHarness) { h.disconnect(); await h.sync(); await h.tick(second); await eventually(() => h.engine.state() === 'ready'); await h.sync(); }
for (const [name, read] of [['reconnect', reconnect], ['restart', h => h.restart()]] as [string, (h: RecoveryHarness) => Promise<void>][]) {
  for (const [what, ended, kind] of [['ended well', {}, undefined], ['failed', { status: 'failed', error: { message: '', codexErrorInfo: 'cyberPolicy' } }, 'cyberPolicy'], ['was interrupted', { status: 'interrupted' }, undefined]] as const) {
    test(`a turn that ${what} in another Codex does not end a refusal after a ${name}`, { skip }, async t => {
      const h = await harness(t, { status: active }); await fail(h, 'cyberPolicy'); await queue(h, 'wake_idle'); await h.tick(minute);
      await elsewhere(h, ended); await read(h); for (const ms of [5 * second, minute, hour]) await h.tick(ms);
      assert.equal(starts(h), 0); assert.deepEqual(h.engine.liveness(), failed(kind));
      await unload(h); await h.tick(minute); await idle(h); await h.tick(hour); assert.equal(starts(h), 0); assert.deepEqual(h.engine.liveness(), failed(kind));
      h.fake.personTurn(threadId); await h.sync(); await idle(h); await eventually(() => starts(h) === 1, 'a turn in this Codex ends it');
    });
  }
}

for (const how of ['reconnect', 'restart'] as const) test(`a good turn does not hide an error that came after it before a ${how}`, { skip }, async t => {
  const h = await harness(t, { status: active }); await fail(h, 'cyberPolicy'); await queue(h, 'wake_idle'); await h.tick(minute); await elsewhere(h);
  if (how === 'restart') await h.engine.stop(); else { h.disconnect(); await eventually(() => h.engine.state() === 'unreachable'); }
  // The app-server starts again, and then there is an error that no turn shows.
  for (const type of ['notLoaded', 'idle', 'systemError']) h.fake.setThread({ id: threadId, status: { type } });
  if (how === 'restart') await h.restart(); else { await h.tick(second); await eventually(() => h.engine.state() === 'ready'); await h.sync(); }
  for (const ms of [5 * second, minute, hour]) await h.tick(ms); assert.equal(starts(h), 0); assert.deepEqual(h.engine.liveness(), failed());
});

test('a refused turn that is missing from history does not end the refusal', { skip }, async t => {
  let missing = false;
  const h = await harness(t, { wrap: wrapped({ after: (m, result) => { if (m === 'thread/turns/list' && missing) result.data = result.data.length > 1 ? result.data.slice(1) : []; } }) });
  h.fake.addTurns(threadId, 1); h.fake.personTurn(threadId); await h.sync(); await h.tick(minute); await fail(h, 'cyberPolicy'); await queue(h, 'wake_idle');
  missing = true; await reconnect(h); for (const ms of [5 * second, minute, hour]) await h.tick(ms);
  assert.equal(starts(h), 0); assert.equal((h.engine.liveness() as any).reason, 'system_error');
});

test('a clock that is set back does not make an old good turn the end of a new error', { skip }, async t => {
  const h = await harness(t), { now } = h.clock; let back = 0; h.clock.now = () => now() - back; await h.tick(2 * hour);
  h.fake.personTurn(threadId); await h.sync(); await idle(h); await h.tick(minute);
  back = 40 * minute; h.fake.setThread({ id: threadId, status: { type: 'systemError' } }); await h.sync(); await queue(h, 'wake_idle');
  for (const ms of [5 * second, minute, hour]) await h.tick(ms); assert.equal(starts(h), 0); assert.deepEqual(h.engine.liveness(), failed());
});

// Once the thread is idle again, a newer good turn ends an error that no turn shows. The id
// says which turn is newer. The start time counts only until history is read.
const skewed = (h: RecoveryHarness) => { const { now } = h.clock, skew = { by: 0 }; h.clock.now = () => now() + skew.by; return skew; };
async function stops(h: RecoveryHarness) { h.fake.setThread({ id: threadId, status: { type: 'systemError' } }); await h.sync(); }
async function reload(h: RecoveryHarness) { await unload(h); await h.tick(minute); await idle(h); }
async function held(h: RecoveryHarness) { for (const ms of [5 * second, minute, hour, 5 * second]) await h.tick(ms); assert.equal(starts(h), 0); assert.deepEqual(h.engine.liveness(), failed()); }

test('a good turn ends an error that was read while the clock was ahead', { skip }, async t => {
  const h = await harness(t, { status: active }), skew = skewed(h); skew.by = 5 * hour; await h.tick(minute); await stops(h); await h.tick(minute); assert.deepEqual(h.engine.liveness(), failed());
  await h.engine.stop(); skew.by = 0; h.fake.personTurn(threadId); h.fake.setThread({ id: threadId, status: { type: 'idle' } });
  await h.restart(); await queue(h, 'wake_idle'); await eventually(() => starts(h) === 1, 'the wake goes out'); assert.deepEqual(h.engine.liveness(), { live: true });
});

test('a turn that history shows as failed is all that counts, also when the clock is set back after it', { skip }, async t => {
  const h = await harness(t, { status: active }), skew = skewed(h); await h.tick(2 * hour); await fail(h, 'cyberPolicy'); await h.tick(second);
  await h.engine.stop(); skew.by = -10 * minute; h.fake.personTurn(threadId); h.fake.setThread({ id: threadId, status: { type: 'idle' } });
  await h.restart(); await queue(h, 'wake_idle'); await eventually(() => starts(h) === 1, 'the wake goes out'); assert.deepEqual(h.engine.liveness(), { live: true });
});

test('a turn that a person starts here and stops, while the connector is away, ends a failed turn that history shows', { skip }, async t => {
  const h = await harness(t, { status: active }); await fail(h, 'cyberPolicy'); await h.tick(minute); assert.deepEqual(h.engine.liveness(), failed('cyberPolicy'));
  await h.engine.stop(); h.fake.personTurn(threadId); h.fake.interruptTurn(threadId); await h.restart(); await queue(h, 'wake_idle');
  await eventually(() => starts(h) === 1, 'the wake goes out'); assert.deepEqual(h.engine.liveness(), { live: true });
});

test('an interrupted or a missing turn does not end an error that no turn shows, and a good one does', { skip }, async t => {
  let empty = false;
  const h = await harness(t, { status: active, wrap: wrapped({ after: (m, result) => { if (m === 'thread/turns/list' && empty) result.data = []; } }) });
  empty = true; await stops(h); await queue(h, 'wake_idle'); await reload(h); await held(h); empty = false; await held(h);
  h.fake.addTurns(threadId, 1, { status: 'interrupted' }); await held(h); await h.restart(); await held(h);
  empty = true; await held(h); empty = false; await held(h);
  h.fake.addTurns(threadId, 1); await h.tick(minute); await h.tick(5 * second); await eventually(() => starts(h) === 1, 'the heartbeat sees the good turn');
});

for (const seen of ['in history', 'as it ran'] as const) test(`a clock that is set back does not make a good turn newer than an unread error (the turn was seen ${seen})`, { skip }, async t => {
  let late = false; // The read during the turn still ends at the one before.
  const h = await harness(t, { wrap: wrapped({ after: (m, result) => { if (m === 'thread/turns/list' && late) result.data = [{ ...result.data[0], id: 'before', status: 'completed', startedAt: 1 }]; } }) }), skew = skewed(h);
  await h.tick(2 * hour);
  if (seen === 'in history') h.fake.addTurns(threadId, 1); else { h.fake.personTurn(threadId); await h.sync(); late = true; }
  await reconnect(h); h.engine.setOverLimit(true); await h.sync(); late = false; if (seen === 'as it ran') await idle(h);
  await h.tick(minute); skew.by = -40 * minute; await stops(h); await reload(h); h.engine.setOverLimit(false); await h.sync(); await queue(h, 'wake_idle'); await held(h);
  h.fake.addTurns(threadId, 1, { startedAt: 2 }); await h.tick(minute); await h.tick(5 * second); await eventually(() => starts(h) === 1, 'the next good turn ends it, whatever its start time');
});

test('a turn that runs in another Codex while the thread is idle here ends the error once it has ended well', { skip }, async t => {
  let runs = false; // Codex calls a turn of another process interrupted while it runs.
  const h = await harness(t, { status: active, wrap: wrapped({ after: (m, result) => { if (m === 'thread/turns/list' && runs) result.data[0].status = 'interrupted'; } }) });
  await stops(h); await queue(h, 'wake_idle'); await reload(h); runs = true; h.fake.addTurns(threadId, 1); await held(h);
  runs = false; await h.tick(minute); await h.tick(5 * second); await eventually(() => starts(h) === 1, 'the wake goes out');
  await idle(h); await h.tick(hour); assert.equal(starts(h), 1); assert.deepEqual(h.engine.liveness(), { live: true });
});

test('a turn that was there while Codex said systemError is not newer once the thread is idle', { skip }, async t => {
  const h = await harness(t, { status: active }); await stops(h); await queue(h, 'wake_idle'); await h.tick(minute);
  h.fake.addTurns(threadId, 1); await h.tick(minute); await reload(h); await held(h); await h.restart(); await held(h);
});

for (const read of [true, false]) test(`a turn that was seen before the error is not newer when the connector restarts and cannot read history (it was ${read ? '' : 'not '}read before)`, { skip }, async t => {
  let broken = false;
  const h = await harness(t, { status: active, wrap: wrapped({ before: m => { if (m === 'thread/turns/list' && broken) throw new CodexRpcError(-32603, 'internal error'); } }) }), skew = skewed(h);
  await h.tick(2 * hour); h.fake.personTurn(threadId); await h.sync(); if (!read) { h.engine.setOverLimit(true); await h.sync(); }
  await stops(h); await h.tick(minute); if (read) { h.fake.addTurns(threadId, 1); await h.tick(minute); } assert.deepEqual(h.engine.liveness(), read ? failed() : { live: false, reason: 'over_limit' });
  skew.by = -40 * minute; broken = true; await h.relaunch(); await eventually(() => h.engine.state() === 'unreachable');
  h.fake.setThread({ id: threadId, status: { type: 'idle' } }); broken = false; await h.tick(second); await eventually(() => h.engine.state() === 'ready'); await queue(h, 'wake_idle'); await held(h);
});

test('reading history again does not write the same error to the ledger again', { skip }, async t => {
  const h = await harness(t), { set, delete: remove } = h.kv; let writes = 0;
  h.kv.set = (key, value) => { if (key.startsWith('thread_error:')) writes++; set(key, value); }; h.kv.delete = key => { if (key.startsWith('thread_error:')) writes++; remove(key); };
  h.fake.addTurns(threadId, 1); await reconnect(h); await reconnect(h); assert.equal(writes, 0, 'there is no error');
  await stops(h); for (let i = 0; i < 5; i++) await h.tick(minute); await reconnect(h); assert.deepEqual(h.engine.liveness(), failed()); assert.equal(writes, 2, 'the error, and then the newest turn');
});

// The ledger can be locked or full at that moment. A restart goes by what it holds.
/** The next `what` of the note fails, once. */
function faultyNote(h: RecoveryHarness, what: 'set' | 'delete') {
  const kv = h.kv as unknown as Record<typeof what, (key: string, value?: string) => void>, fault = { on: false }, real = kv[what];
  kv[what] = (key, value) => { if (fault.on && key.startsWith('thread_error:')) { fault.on = false; throw new Error('database is locked'); } real(key, value); };
  return fault;
}
/** The ledger takes nothing more, so stop() cannot make up for a write either. */
async function crash(h: RecoveryHarness) {
  const { set, delete: remove } = h.kv; h.kv.set = h.kv.delete = () => { throw new Error('gone'); };
  await h.engine.stop(); h.kv.set = set; h.kv.delete = remove;
}
for (const [name, minutes, end] of [['two minutes later', 2, h => h.engine.stop()], ['by a stop right after it', 0, h => h.engine.stop()], ['by a crash right after it', 0, crash]] as [string, number, (h: RecoveryHarness) => Promise<void>][]) {
  test(`a newer error that no turn shows is kept across a restart ${name}, also when the write of it fails`, { skip }, async t => {
    const h = await harness(t, { status: active }), fault = faultyNote(h, 'set'); await stops(h); await h.tick(minute); await h.tick(5 * second);
    h.disconnect(); await eventually(() => h.engine.state() === 'unreachable');
    h.fake.personTurn(threadId); for (const type of ['idle', 'systemError']) h.fake.setThread({ id: threadId, status: { type } });
    fault.on = true; await h.tick(second); await eventually(() => h.engine.state() === 'ready'); await h.sync(); await h.tick(minutes * minute); assert.equal(fault.on, false, 'a write failed');
    await end(h); for (const type of ['notLoaded', 'idle']) h.fake.setThread({ id: threadId, status: { type } });
    await h.restart(); await queue(h, 'wake_idle'); await held(h);
    h.fake.personTurn(threadId); await h.sync(); await idle(h); await eventually(() => starts(h) === 1, 'a good turn here still ends it');
  });
}

for (const minutes of [2, 0]) test(`a refusal that history shows leaves no note behind ${minutes ? 'after a while' : 'at a stop right after it'}, also when the delete of it fails`, { skip }, async t => {
  const h = await harness(t, { status: active }), fault = faultyNote(h, 'delete'); await h.tick(minute);
  fault.on = true; await fail(h, 'cyberPolicy'); await h.tick(minutes * minute); assert.equal(fault.on, false, 'a delete failed');
  if (!minutes) await h.engine.stop(); assert.deepEqual(h.kv.keys('thread_error:'), []);
  await h.engine.stop(); h.fake.personTurn(threadId); h.fake.interruptTurn(threadId); await h.restart(); await queue(h, 'wake_idle');
  await eventually(() => starts(h) === 1, 'the wake goes out'); assert.deepEqual(h.engine.liveness(), { live: true });
});

test('a second error that no turn shows is kept across a crash when the record of its turn is older and the ledger refuses the note', { skip }, async t => {
  let runs = false, refusals = 0;
  const h = await harness(t, { status: active, wrap: rpc => ({ ...rpc, async call<T>(m: AllowedMethod, p: unknown, ms: number): Promise<T> {
    const result = await rpc.call<any>(m, p, ms); if (m === 'thread/turns/list' && runs) result.data[0].status = 'interrupted'; return result; } }) });
  await stops(h); await h.tick(minute); await unload(h); await idle(h); await h.tick(3 * second);
  // A turn in another Codex: history calls it interrupted while it runs, and that is recorded. It ends well, and then the second error comes.
  runs = true; await elsewhere(h); await h.tick(minute); await h.tick(5 * second); runs = false;
  const { set } = h.kv; h.kv.set = (key, value) => { if (key.startsWith('thread_error:')) { refusals++; throw new Error('database is locked'); } set(key, value); };
  await stops(h); await h.tick(second); assert.ok(refusals > 0, 'a write failed'); await crash(h); h.kv.set = set;
  for (const type of ['notLoaded', 'idle']) h.fake.setThread({ id: threadId, status: { type } });
  await h.restart(); await queue(h, 'wake_idle'); await held(h);
  h.fake.personTurn(threadId); await h.sync(); await idle(h); await eventually(() => starts(h) === 1, 'a good turn here still ends it');
});

test('a second error that no turn shows is kept across a crash soon after an outage of the ledger that began before its turn', { skip }, async t => {
  let runs = false, out = false, refusals = 0; // While it runs, history calls the turn of another Codex interrupted.
  const h = await harness(t, { status: active, wrap: wrapped({ after: (m, result) => { if (m === 'thread/turns/list' && runs) result.data[0].status = 'interrupted'; } }) }), { set, delete: remove } = h.kv;
  const works = () => { if (out) { refusals++; throw new Error('database is locked'); } };
  h.kv.set = (key, value) => { works(); set(key, value); }; h.kv.delete = key => { works(); remove(key); };
  await stops(h); await h.tick(minute); await unload(h); await idle(h); await h.tick(3 * second);
  out = true; runs = true; await elsewhere(h); for (let i = 0; i < 13; i++) await h.tick(5 * second); runs = false;
  await stops(h); await h.tick(second); assert.ok(refusals > 1, 'the note and the record were refused'); out = false;
  for (let i = 0; i < 5; i++) await h.tick(second); await crash(h); // Long before the heartbeat.
  for (const type of ['notLoaded', 'idle']) h.fake.setThread({ id: threadId, status: { type } });
  await h.restart(); await queue(h, 'wake_idle'); await held(h);
  h.fake.personTurn(threadId); await h.sync(); await idle(h); await eventually(() => starts(h) === 1, 'a good turn here still ends it');
});

test('a note that reached the ledger although its write failed is deleted once a person starts a turn', { skip }, async t => {
  const h = await harness(t, { status: active }), { set } = h.kv; let failures = 0; // The launcher writes to two ledgers, and the second one can be locked.
  h.kv.set = (key, value) => { set(key, value); if (key.startsWith('thread_error:')) { failures++; throw new Error('database is locked'); } };
  await stops(h); await h.tick(second); assert.ok(failures > 0, 'a write failed'); h.kv.set = set; assert.equal(h.kv.keys('thread_error:').length, 1);
  h.fake.personTurn(threadId); await h.sync(); await h.tick(second); h.fake.interruptTurn(threadId); await h.sync(); await h.tick(minute); assert.deepEqual(h.kv.keys('thread_error:'), []);
  await h.restart(); await queue(h, 'wake_idle'); await eventually(() => starts(h) === 1, 'the wake goes out');
});

// Another connector can take over the thread before the engine of the old one has stopped.
for (const how of ['stop', 'heartbeat'] as const) for (const had of ['no note', 'an older note', 'a note that was not written', 'a note that was not deleted'] as const) {
  test(`an engine with ${had} leaves what another connector noted since (${how})`, { skip }, async t => {
    const h = await harness(t, { status: active }), key = 'thread_error:' + JSON.stringify([h.binding.configPath, h.binding.codexHome, h.binding.threadId]), newer = JSON.stringify({ at: 99_000_000, turnId: 'newer' });
    if (had === 'an older note') await stops(h);
    if (had.startsWith('a note')) { const fault = faultyNote(h, had.endsWith('written') ? 'set' : 'delete'); fault.on = true; if (had.endsWith('written')) await stops(h); else await fail(h, 'cyberPolicy'); assert.equal(fault.on, false, 'a write failed'); }
    h.kv.set(key, newer); if (how === 'stop') await h.engine.stop(); else await h.tick(minute); assert.equal(h.kv.get(key), newer);
  });
}

for (const [name, unread] of [['during the write', false], ['after it, when the ledger cannot be read', true]] as const) {
  test(`an engine whose write failed leaves a note that another connector made ${name}`, { skip }, async t => {
    const h = await harness(t, { status: active }), { set, get } = h.kv, theirs = JSON.stringify({ at: 7, turnId: 'theirs' }); let key = '', broken = false;
    h.kv.set = (k, value) => { if (!k.startsWith('thread_error:')) { set(k, value); return; } key = k; if (!unread) set(k, theirs); throw new Error('database is locked'); };
    h.kv.get = k => { if (broken && k === key) throw new Error('disk I/O error'); return get(k); };
    await stops(h); await h.tick(second); assert.ok(key, 'a write failed'); h.kv.set = set; if (unread) { set(key, theirs); broken = true; }
    await h.tick(minute); assert.equal(get(key), theirs, 'at the heartbeat'); await h.engine.stop(); assert.equal(get(key), theirs, 'at the stop');
  });
}

test('a note that cannot be read at the start is not deleted', { skip }, async t => {
  const h = await harness(t, { status: active }), { get } = h.kv; h.engine.setOverLimit(true); await h.sync(); await stops(h); const saved = h.kv.get(h.kv.keys('thread_error:')[0]); assert.ok(saved);
  await h.engine.stop(); for (const type of ['notLoaded', 'idle']) h.fake.setThread({ id: threadId, status: { type } });
  h.kv.get = key => { if (key.startsWith('thread_error:')) throw new Error('disk I/O error'); return get(key); };
  await assert.rejects(h.relaunch(), /disk I\/O error/, 'the connector starts it again at its next look'); h.kv.get = get;
  assert.equal(h.kv.get(h.kv.keys('thread_error:')[0]), saved); await h.restart(); await queue(h, 'wake_idle'); await held(h);
});

test('a turn without a start time is not newer than an unread error', { skip }, async t => {
  const h = await harness(t, { status: active }); h.engine.setOverLimit(true); await h.sync(); await stops(h); await reload(h);
  h.fake.addTurns(threadId, 1, { startedAt: undefined }); h.engine.setOverLimit(false); await h.sync(); await queue(h, 'wake_idle'); await held(h);
});

// A message that Codex has recorded in a turn is settled, also when that turn fails.
// So these turns bring no message again. They only ask for an answer.
const newest = (h: RecoveryHarness) => h.sends().at(-1)!.params as any;
const carried = (h: RecoveryHarness) => h.sends().flatMap(r => Object.keys((r.params as any).additionalContext ?? {}));
function asks(h: RecoveryHarness) {
  assert.deepEqual(Object.keys(newest(h)).sort(), ['clientUserMessageId', 'input', 'threadId'], 'no context, and no override');
  assert.match(newest(h).input[0].text, /^vecnet: the last turn ended with an error .* above in this thread\. .* run vecnet --net test --as peer inbox\.$/);
}
async function wokenThenFails(h: RecoveryHarness, info: unknown, limits?: unknown) {
  await queue(h); await eventually(() => starts(h) === 1); await fail(h, info, limits); assert.deepEqual(h.rows(), [], 'the message is settled');
}
/** Not in one step: a day at once is past the last try before any of them can run. */
async function aDay(h: RecoveryHarness) { for (const ms of [2 * minute, 6 * minute, hour, day]) await h.tick(ms); }
const later = (h: RecoveryHarness, minutes: number) => h.clock.now() + minutes * minute;

test('one wake whose own turn hits a limit gets one more turn, at the reset', { skip }, async t => {
  const h = await harness(t), reset = inHours(h, 3); await wokenThenFails(h, 'usageLimitExceeded', { primary: window(100, reset) });
  assert.deepEqual(h.engine.liveness(), failed('usageLimitExceeded', reset));
  await startsAt(h, reset, 'the turn at the reset'); asks(h); await idle(h); await aDay(h);
  assert.equal(starts(h), 2); assert.equal(carried(h).length, 1, 'the message goes out once'); assert.equal(new Set(ids(h)).size, 2); assert.deepEqual(h.engine.liveness(), { live: true });
});

for (const [hours, told] of [[23, true], [30, false]] as const) test(`one wake and a limit that resets in ${hours} hours: ${told ? 'a' : 'no'} next try`, { skip }, async t => {
  const h = await harness(t), reset = inHours(h, hours); await wokenThenFails(h, 'usageLimitExceeded', { primary: window(100, reset) });
  assert.deepEqual(h.engine.liveness(), failed('usageLimitExceeded', told ? reset : undefined));
  // The new watch announces the earlier message again, because nobody has acked it.
  await h.restart(); assert.deepEqual(h.engine.liveness(), failed('usageLimitExceeded', told ? reset : undefined), 'after a restart');
  if (told) { await startsAt(h, reset, 'the turn at the reset'); asks(h); return; }
  await h.tick(reset + hour - h.clock.now()); await h.tick(minute); assert.equal(starts(h), 1);
});

test('a new message goes out at a reset that is more than 24 hours away', { skip }, async t => {
  const h = await harness(t), reset = inHours(h, 30); await wokenThenFails(h, 'usageLimitExceeded', { primary: window(100, reset) });
  await queue(h, 'wake_idle'); await startsAt(h, reset, 'the message at the reset'); assert.equal(carried(h).length, 2);
});

test('one wake whose turns keep failing follows the delays, until one ends well', { skip }, async t => {
  const h = await harness(t); await wokenThenFails(h, 'serverOverloaded');
  for (const minutes of [1, 5, 15, 30, 60, 60]) { await startsAt(h, later(h, minutes), `turn after ${minutes} minutes`); asks(h); await fail(h, 'serverOverloaded'); }
  await startsAt(h, later(h, 60), 'the last one'); await idle(h); await aDay(h); assert.equal(starts(h), 8); assert.equal(carried(h).length, 1);
});

test('a restart between the failure and the next turn changes nothing', { skip }, async t => {
  const h = await harness(t); await wokenThenFails(h, 'serverOverloaded'); const first = Date.parse((h.engine.liveness() as any).retry_at); await h.restart();
  await startsAt(h, first, 'after one restart'); asks(h); await fail(h, 'serverOverloaded'); const at = Date.parse((h.engine.liveness() as any).retry_at);
  assert.ok(at - h.clock.now() > 4 * minute); await h.restart(); await startsAt(h, at, 'after the second delay'); asks(h);
});

for (const arrived of [true, false]) test(`a turn whose answer is lost uses its delay (${arrived ? 'it ran' : 'it never ran'})`, { skip }, async t => {
  let n = 0;
  const lose = (rpc: CodexRpc) => { rpc.close(); throw new CodexRpcError(-1, 'connection_closed', true); };
  const h = await harness(t, { wrap: wrapped({ before: (m, _p, rpc) => { if (m === 'turn/start' && ++n === 2 && !arrived) lose(rpc); }, after: (m, _r, rpc) => { if (m === 'turn/start' && n === 2 && arrived) lose(rpc); } }) });
  await wokenThenFails(h, 'serverOverloaded'); const failedAt = h.clock.now();
  await h.tick(minute); await eventually(() => n === 2); await h.tick(2 * second); await eventually(() => h.engine.state() === 'ready'); await h.sync();
  if (arrived) await fail(h, 'serverOverloaded');
  const at = Date.parse((h.engine.liveness() as any).retry_at); assert.ok(at - failedAt > 5 * minute && at - failedAt < 7 * minute);
  await startsAt(h, at, 'the turn after the second delay'); asks(h); assert.equal(n, 3); assert.deepEqual(h.rows(), []);
});

test('one wake is followed up when only history tells that the failed turn has it', { skip }, async t => {
  // The answer and the notice of the message are lost, and the turn fails while the connector is away.
  const h = await harness(t, { wrap: rpc => ambiguousAfterAccept()({ ...rpc, onNotification(fn) { rpc.onNotification((m, p) => { if (!m.startsWith('item/')) fn(m, p); }); } }) });
  await queue(h); await eventually(() => starts(h) === 1); h.fake.failTurn(threadId, 'serverOverloaded'); await h.tick(2 * second); await eventually(() => h.engine.state() === 'ready'); await h.sync();
  assert.deepEqual(h.rows(), [], 'the scan has settled it'); await h.tick(minute); await eventually(() => starts(h) === 2, 'the turn after the first delay'); asks(h); assert.equal(carried(h).length, 1);
});

test('one wake is followed up when Codex records it just after an error', { skip }, async t => {
  let sent = 0;
  const h = await harness(t, { wrap: wrapped({ before: m => { if (m === 'turn/start' && !sent) h.fake.withholdNextItem(); }, after: m => {
    if (m !== 'turn/start' || sent++) return;
    h.fake.recordLater(ids(h)[0], h.clock.now()); h.fake.failTurn(threadId, 'serverOverloaded'); throw new CodexRpcError(-32603, 'internal error');
  } }) });
  await queue(h); assert.equal(starts(h), 1); assert.deepEqual(h.rows(), [], 'released, because Codex did not take it');
  await h.tick(minute); await eventually(() => starts(h) === 2, 'the turn after the first delay'); asks(h); assert.equal(carried(h).length, 1); assert.deepEqual(h.rows(), []);
});

test('a turn of a person ends it, and their own failed turn is not repeated', { skip }, async t => {
  const h = await harness(t); await wokenThenFails(h, 'serverOverloaded');
  h.fake.personTurn(threadId); await h.sync(); await idle(h); await h.tick(2 * hour); assert.equal(starts(h), 1);
  h.fake.personTurn(threadId); await h.sync(); await fail(h, 'serverOverloaded'); await aDay(h); assert.equal(starts(h), 1);
  await queue(h); await eventually(() => starts(h) === 2, 'a message still brings a turn'); assert.equal(carried(h).length, 2);
});

test('a message that was steered into the failed turn is asked for as well', { skip }, async t => {
  const h = await harness(t, { status: active }); await queue(h); await eventually(() => h.sends().length === 1); await fail(h, 'serverOverloaded');
  await startsAt(h, later(h, 1), 'the turn after the first delay'); asks(h);
});

for (const [name, info] of [['a refusal', 'cyberPolicy'], ['a limit without a known reset', 'usageLimitExceeded'], ['an unnamed error', undefined]] as const) test(`${name} ends it`, { skip }, async t => {
  const h = await harness(t); await wokenThenFails(h, 'serverOverloaded'); await startsAt(h, later(h, 1), 'the first'); await fail(h, info); await aDay(h);
  assert.equal(starts(h), 2); assert.deepEqual(h.engine.liveness(), failed(info));
  const other = await harness(t); await wokenThenFails(other, info); await aDay(other); assert.equal(starts(other), 1, 'and never begins it');
});

test('messages that wait at the due time are what this turn brings', { skip }, async t => {
  const h = await harness(t); await wokenThenFails(h, 'serverOverloaded'); const at = later(h, 1); await queue(h, 'wake_idle'); await startsAt(h, at, 'the turn after the first delay');
  assert.equal(Object.keys(newest(h).additionalContext).length, 1); await fail(h, 'serverOverloaded'); await startsAt(h, later(h, 5), 'the next'); asks(h); assert.equal(carried(h).length, 2);
});

test('it ends 24 hours after the first failure, and a new message still goes out', { skip }, async t => {
  const h = await harness(t); await wokenThenFails(h, 'serverOverloaded'); const from = h.clock.now(); let at = from;
  while (h.clock.now() < from + 2 * day) { // From one try to the next: steps of five minutes take half a minute in all.
    const n = starts(h), now = h.engine.liveness() as any, due = Date.parse(now.retry_at) - h.clock.now();
    await h.tick(now.live ? hour : due > 0 ? due + second : 5 * minute); if (starts(h) > n) { at = h.clock.now(); await fail(h, 'serverOverloaded'); }
  }
  assert.ok(at - from > 22 * hour && at - from <= day + 5 * minute, `the last after ${(at - from) / hour} hours`); assert.deepEqual(h.engine.liveness(), { live: true });
  const n = starts(h); await queue(h); await eventually(() => starts(h) === n + 1); assert.equal(carried(h).length, 2);
  await fail(h, 'serverOverloaded'); await startsAt(h, later(h, 60), 'its own failed turn is followed up too'); asks(h);
});

for (const [name, meanwhile] of [['an owner that is no longer verified', h => writeFileSync(h.plan.trace + '.beside', JSON.stringify({ verifyFailure: true }))],
  ['a refusal that comes and goes', h => { h.fake.personTurn(threadId); h.fake.interruptTurn(threadId, 'tooManyDenials'); }]] as [string, (h: RecoveryHarness) => void][]) test(`${name} during the claim stops this turn too`, { skip }, async t => {
  let ended = 0;
  const h = await harness(t, { wrap: wrapped({ notice: m => { if (m === 'turn/completed') ended++; } }) }); await wokenThenFails(h, 'serverOverloaded');
  const gate = join(dirname(h.binding.configPath!), 'gate'), claims = () => h.records().filter(r => r.hookClaimed).length; h.plan.hookGate = gate; h.save();
  await h.tick(30 * second); const before = claims(), done = ended; h.clock.advance(31 * second); await eventually(() => claims() > before, 'the claim runs');
  meanwhile(h); const refused = name.startsWith('a refusal'); if (refused) await eventually(() => ended > done); writeFileSync(gate, 'open');
  for (const ms of [second, minute, hour]) await h.tick(ms);
  assert.equal(starts(h), 1); assert.deepEqual(h.engine.liveness(), refused ? failed('tooManyDenials') : { live: false, reason: 'identity_unverified' });
  if (refused) return;
  writeFileSync(h.plan.trace + '.beside', '{}'); await h.tick(minute); await h.tick(16 * second); await eventually(() => starts(h) === 2, 'the delay was not used'); asks(h);
});

test('a ledger that fails at the due time does not end the tries', { skip }, async t => {
  const h = await harness(t); await wokenThenFails(h, 'serverOverloaded'); const { set } = h.kv; let failures = 0;
  h.kv.set = (key, value) => { if (key.startsWith('failed_turn:') && failures < 2) { failures++; throw new Error('disk full'); } set(key, value); };
  await h.tick(minute); for (let i = 0; i < 4; i++) await h.tick(5 * second);
  assert.equal(failures, 2); await eventually(() => starts(h) === 2, 'the turn follows once the delay is recorded'); asks(h); await h.tick(4 * minute); assert.equal(starts(h), 2);
});

test('messages of an earlier binding of the thread are not asked for', { skip }, async t => {
  const h = await harness(t); await wokenThenFails(h, 'serverOverloaded'); await h.engine.stop();
  h.binding.generation = 'b'.repeat(32); h.plan.owner = ownerOf(h.binding); await h.restart(); await aDay(h); assert.equal(starts(h), 1);
});

// Codex took w1 for the earlier binding, its receipt never came, and Go hands it out again.
for (const state of ['idle', 'serverOverloaded'] as const) test(`a claim with nothing left to send starts no turn and uses up no delay (${state})`, { skip }, async t => {
  const h = await harness(t, { status: active }); h.fake.withholdNextItem(); await h.wake(); assert.equal(h.sends().length, 1); await h.engine.stop();
  Object.assign(h.binding, { generation: 'b'.repeat(32), createdAt: h.clock.now() }); h.plan.owner = ownerOf(h.binding); h.save(); writeFileSync(h.plan.claims, '{}');
  if (state === 'idle') h.fake.setThread({ id: threadId, status: { type: 'idle' } }); else h.fake.failTurn(threadId, state);
  await h.restart(); for (let i = 0; i < 8; i++) await h.tick(15 * second);
  assert.equal(h.sends().length, 1, 'w1 is not sent again'); assert.ok(h.hooks().length > 0, 'it was claimed');
  await queue(h, 'wake_idle'); await h.tick(5 * second); await eventually(() => starts(h) === 1, 'the next message goes out at once');
  assert.deepEqual(carried(h).filter(k => k === 'vecnet_w1').length, 1);
});

test('an error does not say that another client has loaded the thread', { skip }, async t => {
  // A resume that loads the thread itself is given up, and only another client's activity permits the next one.
  const h = await harness(t, { status: { type: 'notLoaded' } }), resumes = () => h.fake.requests.filter(r => r.method === 'thread/resume').length;
  h.fake.setThread({ id: threadId, status: { type: 'idle' } }); h.fake.notify('thread/closed', { threadId }); await h.sync(); await h.tick(3 * second);
  const before = resumes(); h.fake.setThread({ id: threadId, status: { type: 'systemError' } }); await h.sync(); await h.tick(3 * second);
  assert.deepEqual(h.engine.liveness(), { live: false, reason: 'not_loaded' }); assert.equal(resumes(), before);
});

test('a thread that the launcher loads into an error does not count as loaded', { skip }, async t => {
  let loads = 0;
  const h = await harness(t, { binding: { origin: 'launcher', ensureLoaded: async () => { loads++; h.fake.setThread({ id: threadId, status: { type: 'systemError' } }); return true; } } });
  await unload(h); const resumes = () => h.fake.requests.filter(r => r.method === 'thread/resume').length, before = resumes();
  await h.tick(2 * minute); assert.equal(loads, 1); assert.deepEqual(h.engine.liveness(), { live: false, reason: 'not_loaded' }); assert.equal(resumes(), before);
});

test('a turn that begins and ends while history is read counts, not the older answer', { skip }, async t => {
  let during = false, reads = 0;
  const h = await harness(t, { status: active, wrap: rpc => ({ ...rpc,
    onNotification(fn) { rpc.onNotification((m, p) => { if (m !== 'turn/completed') fn(m, p); }); }, // Nothing else asks for another read.
    async call<T>(m: AllowedMethod, p: unknown, ms: number): Promise<T> {
      const result = await rpc.call<T>(m, p, ms);
      if (m === 'thread/turns/list') reads++;
      if (m === 'thread/turns/list' && during) {
        during = false; h.fake.personTurn(threadId); h.fake.setThread({ id: threadId, status: { type: 'idle' } }); await rpc.call('thread/read', { threadId }, ms);
      }
      return result;
    } }) });
  during = true; reads = 0; await fail(h, 'cyberPolicy'); assert.equal(during, false); assert.ok(reads >= 2, 'read again at once');
  assert.deepEqual(h.engine.liveness(), { live: true }, 'the older answer does not hold the thread');
});
