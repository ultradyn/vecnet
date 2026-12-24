import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync, renameSync, writeFileSync } from 'node:fs';
import { setTimeout as delay } from 'node:timers/promises';
import { CodexRpcError } from '../src/codex/rpc.ts';
import type { AllowedMethod } from '../src/codex/protocol.ts';
import { threadId, hour, harness, active } from './codex-engine-harness.ts';
import type { RecoveryHarness } from './codex-engine-harness.ts';

// Random faults. Once they stop, a wake that waits behind a live status with
// nothing unresolved must be sent within 60 simulated seconds, and every wake
// must reach Codex exactly once. CODEX_FAULT_SEEDS=100-180 runs other seeds.
// Of the default ones, 12, 14 and 48 found a send that hid an uncertain one, 33,
// 35 and 59 a timer that pushed after a config change, and 37 a claim answer of
// the wrong shape. Any change to the faults below gives every seed another story,
// so look for such seeds again.
const seeds = (process.env.CODEX_FAULT_SEEDS ?? '1-4,12,14,33,35,37,48,59').split(',').flatMap(range => {
  const [from, to = from] = range.split('-').map(Number); return Array.from({ length: to - from + 1 }, (_, i) => from + i);
});
const healthy = { retry: false, hookFailure: '', releaseFailure: false, settleFailure: false, guardFailure: '', guardFinishFailure: false, verifyFailure: false };
const outage = { retry: true, releaseFailure: true, settleFailure: true, guardFailure: 'refuse', verifyFailure: true };

function randomFrom(seed: number) {
  let s = seed * 104729 >>> 0;
  return () => {
    s = (s + 0x6D2B79F5) >>> 0; let x = Math.imul(s ^ (s >>> 15), 1 | s);
    x = (x + Math.imul(x ^ (x >>> 7), 61 | x)) ^ x; return ((x ^ (x >>> 14)) >>> 0) / 4294967296;
  };
}

for (const seed of seeds) test(`wakes survive random faults (seed ${seed})`, { timeout: 300_000, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const random = randomFrom(seed), pick = <T>(xs: readonly T[]): T => xs[Math.floor(random() * xs.length)];
  const accepted = new Map<string, number>(), steps: string[] = [], held: string[] = [];
  let reply = '', refusals = 0, rejects = 0, turns = 0, holding = false, ledger = false, during: { method: string; run(): void } | undefined;
  let state: 'idle' | 'active' | 'approval' | 'unloaded' = pick(['idle', 'active']);
  const h: RecoveryHarness = await harness(t, { status: state === 'idle' ? { type: 'idle' } : active, wrap: rpc => ({ ...rpc, async call<T>(method: AllowedMethod, params: any, ms: number): Promise<T> {
    if (method === 'thread/resume' && refusals > 0) { refusals--; throw new CodexRpcError(-32001, 'Server overloaded; retry later.'); }
    const how = method.startsWith('turn/') ? reply : ''; if (how) reply = '';
    if (how === 'request lost') { rpc.close(); throw new CodexRpcError(-1, 'connection_closed', true); }
    const result = await rpc.call<T>(method, params, ms);
    if (during?.method === method) { const { run } = during; during = undefined; run(); }
    if (!method.startsWith('turn/')) return result;
    if (state === 'idle') state = 'active';
    for (const key of Object.keys(params.additionalContext)) accepted.set(key, (accepted.get(key) ?? 0) + 1);
    const late = holding; if (late) { holding = false; held.push(params.clientUserMessageId); }
    // An error for a message that Codex records much later is a known limit.
    if (how === 'reply lost' || (late && how === 'error after receipt')) { rpc.close(); throw new CodexRpcError(-1, 'connection_closed', true); }
    if (how === 'reply late') throw new CodexRpcError(-1, 'response_timeout', true);
    if (how === 'error after receipt') throw new CodexRpcError(-32603, 'internal error');
    return result;
  } }) });
  h.deps.minGapMs = 4900; // The harness takes a timer of 5000 ms for a CLI run.
  // The real ledger returns rows in the order of their hashed keys.
  const { keys, set, delete: remove } = h.kv; if (seed % 2) h.kv.keys = prefix => keys(prefix).reverse();
  const failing = () => { if (!ledger) return false; ledger = false; return true; };
  h.kv.set = (key, value) => { if (failing()) throw new Error('disk full'); set(key, value); };
  h.kv.delete = key => { if (failing()) throw new Error('disk full'); remove(key); };

  const wakes: { key: string; idle: boolean; waited: number }[] = [], beside = { ...healthy, items: [] as object[], events: [] as object[] };
  const saveBeside = () => { writeFileSync(h.plan.trace + '.next', JSON.stringify(beside)); renameSync(h.plan.trace + '.next', h.plan.trace + '.beside'); };
  const fault = (change: object) => { Object.assign(beside, change); saveBeside(); };
  const seen = () => !wakes.length || h.records().some(r => r.watchSeen === wakes.length);
  const wake = async (idle = false) => {
    const id = 'f' + (wakes.length + 1), priority = idle ? 'wake_idle' : 'wake'; wakes.push({ key: 'vecnet_' + id, idle, waited: 0 });
    beside.items.push({ id, priority }); beside.events.push({ type: 'delivery', data: { delivery_id: id, message: { priority } } }); saveBeside();
    // The watch polls on the real clock, if there is one.
    for (let i = 0; i < 20 && !seen(); i++) await delay(10);
    await delay(20);
  };
  const rewriteConfig = () => { const file = h.binding.configPath!; writeFileSync(file + '.same', readFileSync(file)); renameSync(file + '.same', file); };
  const expireAt = (at: number) => { h.binding.expiresAt = at; h.saveAuthority(); };
  const pass = async (ms: number) => {
    await h.tick(ms); for (let i = 0; i < 2000 && h.engine.state() === 'connecting'; i++) await delay(10);
    await h.sync();
  };
  /** Codex records a steered message before the turn ends, but maybe only then. */
  const record = async () => { for (const key of held.splice(0)) h.fake.recordLater(key, h.clock.now()); h.clock.advance(1); await h.sync(); };
  const thread = async (next: typeof state) => {
    if (next === 'idle' || next === 'unloaded') await record();
    const starts = (next === 'active' || next === 'approval') && (state === 'idle' || state === 'unloaded'), ends = next === 'idle' && (state === 'active' || state === 'approval');
    state = next;
    h.fake.setThread({ id: threadId, status: next === 'idle' ? { type: 'idle' } : next === 'unloaded' ? { type: 'notLoaded' } : next === 'active' ? active : { type: 'active', activeFlags: ['waitingOnApproval'] },
      ...(starts ? { activeTurnId: 'busy-' + ++turns } : {}) });
    if (ends && random() < 0.5) h.fake.notifySubscribers(threadId, 'turn/completed', { threadId, turn: { status: 'completed' } });
    await h.sync();
  };

  const faults: Record<string, () => unknown> = {
    wake: () => wake(), 'wake again': () => wake(), 'wake_idle': () => wake(true),
    'claim unsure': () => fault({ retry: true }), 'claim lost': () => fault({ hookFailure: pick(['exit', 'invalid', 'shape']) }),
    'release fails': () => fault({ releaseFailure: true }), 'settle fails': () => fault({ settleFailure: true }),
    'guard fails': () => fault({ guardFailure: pick(['refuse', 'after-marker', 'finish']) }), 'guard lost': () => fault({ guardFinishFailure: true }),
    'verify fails': () => fault({ verifyFailure: true }), 'hub down': () => fault(outage), 'hub up': () => fault(healthy), 'hub up again': () => fault(healthy),
    overload: () => h.fake.failNext(pick(['turn/start', 'turn/steer']), { code: -32001, message: 'Server overloaded; retry later.' }),
    // A fourth rejection in a row waits for an event on purpose.
    reject: () => { if (rejects++ < 3) h.fake.failNext(pick(['turn/start', 'turn/steer']), { code: -32603, message: 'internal error' }); },
    mismatch: () => h.fake.failNext('turn/steer', { code: -32600, message: 'expectedTurnId mismatch' }),
    drop: () => h.fake.failNext(pick(['turn/start', 'turn/steer', 'thread/turns/list', 'thread/read']), 'drop'),
    'odd reply': () => { reply = pick(['request lost', 'reply lost', 'reply late', 'error after receipt']); },
    disconnect: () => h.disconnect(), restart: () => { ledger = false; return h.relaunch(); },
    'refused resumes': () => { refusals = pick([1, 2, 3, 5]); }, reload: async () => { await thread('unloaded'); await pass(pick([10, 3000])); await thread(pick(['idle', 'active'])); },
    idle: () => thread('idle'), busy: () => thread('active'), approval: () => thread('approval'),
    'config rewrite': rewriteConfig, 'config rewrite later': () => { during = { method: pick(['thread/turns/list', 'thread/resume']), run: rewriteConfig }; },
    expiry: () => expireAt(h.clock.now() + pick([0, 2000])), 'expiry later': () => { during = { method: pick(['thread/turns/list', 'thread/resume']), run: () => expireAt(h.clock.now()) }; },
    renewal: () => expireAt(h.clock.now() + 100 * hour), 'ledger fails': () => { ledger = true; },
    // An accepted send whose message Codex has not recorded, then an uncertain one.
    'accepted beside uncertain': async () => {
      if (state !== 'active') await thread('active');
      if (!holding) { holding = true; h.fake.withholdNextItem(); }
      await wake(); await pass(6000); reply = pick(['request lost', 'reply lost']); await wake(); await pass(6000);
      if (random() < 0.7) await thread('idle');
    },
  };
  for (let i = 0; i < 14; i++) {
    const name = pick(Object.keys(faults)); steps.push(name);
    await faults[name](); await pass(pick([10, 500, 1000, 3000, 20_000, 70_000]));
  }

  // The faults stop. The engine hears of it only if the thread was blocked or
  // unloaded, which it must not stay. The last fault may be a config rewrite.
  if (random() < 0.7) { await wake(); await pass(pick([10, 1000])); await wake(); await pass(pick([10, 1000])); rewriteConfig(); steps.push('two wakes and a config rewrite'); }
  reply = ''; refusals = 0; ledger = false; during = undefined; fault(healthy);
  if (h.binding.expiresAt < h.clock.now() + 10 * hour) expireAt(h.clock.now() + 100 * hour);
  if (state === 'approval') await thread('active'); else if (state === 'unloaded') await thread('idle');

  const story = () => JSON.stringify({ steps, live: h.engine.liveness(), connection: h.engine.state(), state, unsent: wakes.filter(w => !accepted.has(w.key)), rows: h.rows().map(r => [r.state, r.method]), log: h.log.entries.slice(-12).map(e => e.msg) });
  const settled = () => h.engine.liveness().live && !h.rows().some(r => r.state === 'unresolved');
  async function quiet(seconds: number, turnEnded: boolean) {
    for (let i = 0; i < seconds; i++) {
      await pass(1000);
      // While a turn runs, a wake_idle waits, and so does a batch that missed its turn.
      const due = wakes.filter(w => !accepted.has(w.key) && (!w.idle || state === 'idle'));
      if (settled() && (turnEnded ? !due.length : !due.length || h.rows().some(r => r.state === 'sending'))) return;
      const counts = settled() && seen() && (turnEnded || !h.rows().some(r => r.state === 'sending'));
      if (counts && due.length) await delay(10);
      for (const w of wakes) w.waited = counts && due.includes(w) ? w.waited + 1 : 0;
      if (!due.some(w => w.waited >= 60)) continue;
      await delay(1000); await pass(1000); // Not a watch line that a busy machine has yet to deliver.
      assert.ok(due.every(w => w.waited < 60 || accepted.has(w.key)), 'a wake waits behind a live status: ' + story());
    }
  }
  await quiet(300, false);
  await thread('idle'); await quiet(1200, true);
  while (wakes.some(w => !accepted.has(w.key))) { // A sent batch starts a turn, which a wake_idle then waits for.
    const before = accepted.size; await thread('idle'); await quiet(1200, true);
    assert.ok(accepted.size > before, 'a wake is never sent: ' + story());
  }
  assert.ok(settled(), 'the status is live again: ' + story());
  assert.deepEqual([...accepted].filter(([, times]) => times > 1), [], 'sent twice: ' + story());
});
