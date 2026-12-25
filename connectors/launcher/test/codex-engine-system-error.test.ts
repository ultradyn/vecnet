import { test } from 'node:test';
import assert from 'node:assert/strict';
import { mkdirSync, rmdirSync, writeFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { threadId, minute, hour, harness, active, eventually, ambiguousAfterAccept, deliveryGuards } from './codex-engine-harness.ts';
import type { RecoveryHarness } from './codex-engine-harness.ts';
import type { AllowedMethod } from '../src/codex/protocol.ts';
import { CodexRpcError } from '../src/codex/rpc.ts';
import type { CodexRpc } from '../src/codex/rpc.ts';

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
  assert.deepEqual(Object.keys(saved).sort(), ['retryAt', 'step', 'turnId'], 'no error text and no kind is kept');
  for (const bad of ['{', 'null', '[]', JSON.stringify({ ...saved, step: -1 }), JSON.stringify({ ...saved, retryAt: 1e300 }), JSON.stringify({ ...saved, key: 7 })]) {
    h.kv.set(key, bad); await h.restart();
    const live = h.engine.liveness() as any;
    assert.equal(live.reason, 'system_error', bad); assert.ok(Date.parse(live.retry_at) - h.clock.now() <= minute, bad);
    await h.engine.stop();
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

test('a reset more than 35 days ahead is no known reset', { skip }, async t => {
  const h = await harness(t, { status: active }), near = inHours(h, 34 * 24), far = inHours(h, 36 * 24);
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
