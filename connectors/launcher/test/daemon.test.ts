import { writePrivate, makePublicReadable, removeTree, symlinkSync } from './fixtures/platform.ts';
import test, { after } from 'node:test';
import type { TestContext } from 'node:test';
import assert from 'node:assert/strict';
import childProcess, { execFile, execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import fs, { cpSync, existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, realpathSync, rmSync, statSync, writeFileSync } from 'node:fs';
import { syncBuiltinESMExports } from 'node:module';
import { tmpdir } from 'node:os';
import { dirname, join, resolve } from 'node:path';
import { fileURLToPath } from 'node:url';
import { DatabaseSync } from 'node:sqlite';
import { LaunchNotStarted, SettleUnfinished } from '../src/backend.ts';
import type { BackendCapabilities, BackendHealth, PermissionDecision } from '../src/backend.ts';
import { createHubClient } from '../../hub-client/src/client.ts';
import type { HubApi } from '../../hub-client/src/ports.ts';
import { cursorPurgedHook, DaemonError, RECOVERY_EXIT, startDaemon, startFailure } from '../src/daemon.ts';
import { HubError } from '../../hub-client/src/errors.ts';
import { setUnreadableEndsAside } from '../src/session.ts';
import t3 from '../src/backends/t3/index.ts';
import { openLedger } from '../src/ledger.ts';
import { pluginContext } from '../src/plugins.ts';
import { createFakeBackend } from './fake-backend.ts';
import { failReads, failWrites, harness, launch, launched, message, settle, until, LAUNCHER, OPERATOR, REQUESTER, T0, gateWrites, STRANGER } from './daemon-harness.ts';
import type { Harness } from './daemon-harness.ts';
import type { Delivery } from '../../hub-client/src/wire.ts';
import { directoryEntry, fakeClock, memoryLog } from '../../hub-client/testing/fixtures.ts';

/** For what waits for a real git: on a busy Windows machine one push can take longer than the 5 s of until(). */
const GIT_MS = 20_000;

test('a launch that is nested too deep gets a failed receipt at once, although nothing else wakes the outbox', async t => {
  const h = await harness(t), d = launch(h.clock.now()); let value: unknown = 1; for (let i = 0; i < 1000; i++) value = [value];
  d.message.metadata = { ...d.message.metadata, value }; await settle(); await h.push('delivery', d);
  await until(() => h.receipts().length > 0, 'the receipt'); assert.deepEqual(h.receipts(), [{ delivery_id: d.delivery_id, state: 'failed', note: 'nested too deep' }]); assert.equal(h.launches(), 0);
});

for (const [which, busy] of [['the first look', 1], ['a later look', 2]] as const) {
  test(`the sender of a delivery that ${which} at the queue sets aside gets its receipt, although nothing else wakes the outbox`, async t => {
    const h = await harness(t); await settle(); h.daemon.crash(); const db = new DatabaseSync(join(h.dir, 'ledger.sqlite')), exec = DatabaseSync.prototype.exec; let left: number = busy;
    db.exec(`DROP INDEX ingress_kind; DROP INDEX ingress_state; INSERT INTO ingress VALUES ('dly_torn', '{"state":')`); db.close();
    // Another process writes, at the opening too.
    DatabaseSync.prototype.exec = function (sql) { if (left > 0 && sql === 'BEGIN IMMEDIATE' && new Error().stack!.includes('setUnreadableAside')) { left--; throw Object.assign(new Error('database is locked'), { errcode: 5 }); } exec.call(this, sql); };
    t.after(() => { DatabaseSync.prototype.exec = exec; }); await h.restart(); await settle();
    for (let n = 0; n < 9 && !h.receipts().length; n++) await tick(h, 10_000);
    assert.equal(left, 0); assert.deepEqual(h.receipts(), [{ delivery_id: 'dly_torn', state: 'failed', note: 'not readable' }]);
  });
}
test('a crash after the accept tx and before startLaunch → restart launches exactly once', async t => {
  const h = await harness(t);
  // After startup, hang the launch path's capability read: the accept tx has
  // committed, startLaunch has not claimed the job, and the process then dies.
  const caps = h.backend.capabilities.bind(h.backend);
  let hang = true;
  h.backend.capabilities = () => hang ? new Promise<BackendCapabilities>(() => {}) : caps();
  const d = launch(h.clock.now());
  const jobId = d.message.metadata['vecnet.job_id'] as string;
  await h.push('delivery', d);
  await until(() => h.statuses(jobId).some(s => s.state === 'accepted'), 'accepted job_status');
  await settle();
  h.inspect(l => {
    assert.equal(l.job(jobId)!.state, 'accepted');
    assert.equal(l.queued(10).length, 0);
  });
  assert.equal(h.launches(), 0);
  hang = false;
  await h.restart();
  await until(() => h.statuses(jobId).some(s => s.state === 'running'), 'running after restart');
  await settle();
  assert.equal(h.launches(), 1);
  assert.equal(h.backend.sessions().length, 1);
  assert.deepEqual(h.statuses(jobId).map(s => [s.sequence, s.state]), [[1, 'accepted'], [2, 'running']]);
  // The relaunched session's turn posts once, through the new daemon.
  h.backend.finishTurn(jobId, 'done after restart');
  await until(() => h.replies(d.message.thread_id).length === 1, 'turn reply');
  await settle();
  assert.equal(h.replies(d.message.thread_id).length, 1);
});

test('a kill between launch and recording the ref adopts the session by tag on restart', async t => {
  let die = true;
  // A launcher that lives on would adopt the session itself.
  const h: Harness = await harness(t, { beforeRecordRef: () => { if (die) { h.daemon.crash(); throw new Error('process died'); } } });
  const d = launch(h.clock.now());
  const jobId = d.message.metadata['vecnet.job_id'] as string;
  await h.push('delivery', d);
  await until(() => h.launches() === 1, 'launch call');
  await settle();
  assert.equal(h.inspect(l => l.job(jobId)!.sessionRef), null);
  die = false;
  await h.restart();
  await until(() => h.statuses(jobId).some(s => s.state === 'running'), 'adopted running');
  assert.equal(h.launches(), 1);
  assert.equal(h.inspect(l => l.job(jobId)!.sessionRef!.id), jobId);
});

test('a crash after HTTP status acceptance but before durable acknowledgement replays the same outbox row and lifecycle sequence', async t => {
  const h = await harness(t);
  const push = h.hub.requests.push.bind(h.hub.requests);
  let crashed = false;
  // Stop synchronously at the fake hub's request boundary, before the HTTP
  // response can acknowledge the running report in the launcher's ledger.
  h.hub.requests.push = (...rows) => {
    const count = push(...rows);
    if (!crashed && rows.some(row => row.path === '/v1/messages'
      && (row.body as { job_status?: { state?: string } })?.job_status?.state === 'running')) {
      crashed = true;
      h.daemon.crash();
    }
    return count;
  };
  const d = launch(h.clock.now()), jobId = d.message.metadata['vecnet.job_id'] as string; // Not launched(): that waits for the acknowledgement.
  await h.push('delivery', d); await until(() => h.statuses(jobId).some(s => s.state === 'running'), 'running job_status');
  assert.equal(crashed, true);
  const snapshot = () => {
    const db = new DatabaseSync(join(h.dir, 'ledger.sqlite'), { readOnly: true });
    try {
      return {
        statusSeq: h.inspect(l => l.job(jobId)!.statusSeq),
        rows: db.prepare("SELECT id, key, payload, state FROM outbox WHERE kind = 'send' AND json_extract(payload, '$.job_status.job_id') = ? ORDER BY id").all(jobId),
      };
    } finally { db.close(); }
  };
  const before = snapshot();
  assert.equal(before.statusSeq, 2);
  assert.equal(before.rows.length, 2);
  assert.deepEqual(before.rows.map(row => row.state), ['sent', 'pending']);
  await h.restart();
  await until(() => h.statuses(jobId).length >= 3, 'the pending status retried');
  await until(() => !h.inspect(l => l.pendingOutbox(100, Number.MAX_SAFE_INTEGER).some(row =>
    row.kind === 'send' && 'job_status' in row.payload && row.payload.job_status?.job_id === jobId)), 'durable status acknowledgement');
  await settle();
  const after = snapshot();
  const attempts = h.sends().filter(row => row.job_status?.job_id === jobId);
  assert.equal(attempts.length, 3);
  assert.deepEqual(attempts[1], attempts[2], 'retry preserves the exact key and request body');
  assert.deepEqual(attempts.map(row => row.job_status!.sequence), [1, 2, 2]);
  assert.equal(new Set(attempts.map(row => row.idempotency_key)).size, 2);
  assert.equal(after.statusSeq, 2);
  assert.equal(after.rows.length, 2);
  const identity = ({ id, key, payload }: typeof before.rows[number]) => ({ id, key, payload });
  assert.deepEqual(after.rows.map(identity), before.rows.map(identity), 'same persisted outbox rows, keys and serialized payloads');
  assert.deepEqual(after.rows.map(row => row.state), ['sent', 'sent']);
  assert.equal(h.launches(), 1);
  assert.equal(h.backend.sessions().length, 1);
});

test('crash() then a new daemon on the same ledger: open job reattached, no duplicate launch; a backend down at start keeps the job running and reattaches when it returns', async t => {
  const h = await harness(t);
  const { jobId, thread } = await launched(h);
  // This case restarts an acknowledged running job. launched() observes HTTP
  // arrival only; the separate pre-ack crash case above covers exact retries.
  await until(() => !h.inspect(l => l.pendingOutbox(Number.MAX_SAFE_INTEGER, Number.MAX_SAFE_INTEGER).some(row =>
    row.kind === 'send' && 'job_status' in row.payload && row.payload.job_status?.job_id === jobId)), 'running status durably acknowledged before restart');
  await h.restart();
  await settle();
  assert.equal(h.launches(), 1);
  assert.equal(h.backend.sessions().length, 1);
  h.backend.finishTurn(jobId, 'turn one');
  await until(() => h.replies(thread).length === 1, 'reply after reattach');
  assert.equal(h.statuses(jobId).length, 2);

  // The backend is down when the next daemon starts.
  const health = h.backend.health.bind(h.backend);
  let down = true;
  h.backend.health = async (): Promise<BackendHealth> => down ? { ok: false, version: 'fake-1' } : health();
  h.backend.failReattach(1);
  await h.restart();
  await settle();
  h.inspect(l => {
    const job = l.job(jobId)!;
    assert.equal(job.state, 'running'); assert.equal(job.terminal, null); assert.equal(job.reattachPending, true);
  });
  assert.equal(h.statuses(jobId).some(s => s.state === 'failed'), false);
  down = false;
  h.clock.advance(30_000);
  await until(() => h.inspect(l => !l.job(jobId)!.reattachPending), 'reattached after the backend returned');
  h.backend.startTurn(jobId);
  h.backend.finishTurn(jobId, 'turn two');
  await until(() => h.replies(thread).length === 2, 'reply after the backend returned');
  assert.equal(h.launches(), 1);
  assert.equal(h.backend.sessions().length, 1);
  assert.deepEqual(h.statuses(jobId).map(s => s.state), ['accepted', 'running']);
});

test('a backend whose capabilities() fails at restart: the lane keeps its last known input cap and splits relayed input at it', async t => {
  const cap = 2000;
  const h = await harness(t, { backend: createFakeBackend({ caps: { maxInputBytes: cap } }) });
  const { jobId, thread } = await launched(h);
  h.backend.finishTurn(jobId, 'turn one');
  await until(() => h.replies(thread).length === 1, 'first turn reply');

  // A slow backend start: no capabilities and no reattach when the daemon starts.
  const caps = h.backend.capabilities.bind(h.backend);
  let down = true;
  h.backend.capabilities = async (): Promise<BackendCapabilities> => { if (down) throw new Error('bridge not up'); return caps(); };
  h.backend.failReattach(1);
  await h.restart();
  await until(() => h.inspect(l => l.job(jobId)!.reattachPending), 'reattach pending');
  down = false;
  h.clock.advance(30_000);
  await until(() => h.inspect(l => !l.job(jobId)!.reattachPending), 'reattached after the backend returned');

  const big = message(thread, REQUESTER, 'x'.repeat(5 * cap));
  await h.push('delivery', big);
  await until(() => h.backend.sessions()[0].sent.length >= 1, 'relayed input');
  const items = h.backend.sessions()[0].sent.flatMap(s => s.items);
  assert.equal(items[0].deliveryId, `${big.delivery_id}.part.1`);
  for (const item of items) assert.ok(Buffer.byteLength(item.text) <= cap, `${Buffer.byteLength(item.text)} bytes exceeds the backend cap`);
});

const MARGIN = 5 * 60_000, DAY = 86_400_000;
/** Lets ms pass. A periodic task runs once in it, however long it is, and is armed again for after it. */
async function tick(h: Awaited<ReturnType<typeof harness>>, ms = 30_000, real = 20) { h.clock.advance(ms); await settle(real); }
/** Ticks through the time of a job until it is done: a day in minutes takes Windows 20 s, so only its last hour goes in minutes. */
async function untilDeadline(h: Awaited<ReturnType<typeof harness>>, jobId: string, done: () => boolean) {
  const { deadlineAt } = h.inspect(l => l.job(jobId)!); while (h.clock.now() < deadlineAt && !done()) await tick(h, deadlineAt - h.clock.now() > 3_600_000 ? 600_000 : 60_000, 3);
}

const twoBackends = {
  backends: [{ id: 'fake', module: '../test/fake-backend-plugin.ts', config: {} }, { id: 'slow', module: '../test/fake-backend-plugin.ts', config: {} }],
  policies: { default: { backends: ['fake', 'slow'], permission_modes: ['ask'], projects: ['repo'], max_sessions: 5, max_open_sessions: 9, launches_per_hour: 30 } },
};
test('the start waits 10 s for all backends together: one that is not ready then is down until it answers, and holds up no other', async t => {
  const h = await harness(t, { cfg: twoBackends });
  const { jobId, thread } = await launched(h);
  h.backend.finishTurn(jobId, 'while the launcher was down');
  const slow = createFakeBackend({ id: 'slow' }), caps = slow.capabilities.bind(slow);
  let asked = 0, answer!: () => void, started = false;
  const ready = new Promise<void>(resolve => { answer = resolve; });
  slow.capabilities = async () => { asked++; await ready; return caps(); };
  const restart = h.restart({ backends: new Map([['slow', slow], ['fake', h.backend]]) }).then(() => { started = true; });
  await until(() => asked === 1, 'the slow backend asked');
  h.clock.advance(9_999); await settle();
  assert.equal(started, false);
  h.clock.advance(1); await restart;
  await until(() => h.replies(thread).length === 1, 'the job of the other backend goes on');
  await until(() => h.presence().some(p => JSON.stringify(p.quota).includes('"slow":"down"')), 'the slow backend reported down');
  assert.match(h.log.text(), /backend not ready after 10 s.*"slow"/);
  const refused = launch(h.clock.now(), { backend: 'slow' }), refusedId = refused.message.metadata['vecnet.job_id'] as string;
  await h.push('delivery', refused);
  await until(() => h.statuses(refusedId).length === 1, 'the refusal');
  assert.deepEqual(h.statuses(refusedId)[0].output, { error: 'backend_unhealthy', reason: 'backend unavailable' });
  answer();
  await until(() => JSON.stringify(h.presence().at(-1)?.quota).includes('"slow":"ok"'), 'reported ok without a wait for the heartbeat');
  assert.equal(asked, 1, 'the check of the start counts, no second one ran beside it');
  const { jobId: taken } = await launched(h, { backend: 'slow' });
  assert.equal(slow.sessions()[0].spec.jobId, taken);
});

/** Two jobs of a second backend, one that runs and one whose launch had not begun when the launcher ended. */
async function twoWaiting(t: TestContext, caps: Partial<BackendCapabilities> = {}) {
  const h = await harness(t, { cfg: twoBackends }), slow = createFakeBackend({ id: 'slow', caps }), both = new Map([['slow', slow], ['fake', h.backend]]);
  await h.restart({ backends: both });
  const { jobId: running } = await launched(h, { backend: 'slow' });
  const answered = slow.capabilities.bind(slow); let asked = 0, hold = new Promise<void>(() => {});
  slow.capabilities = async () => { asked++; await hold; return answered(); };
  const d = launch(h.clock.now(), { backend: 'slow' }), accepted = d.message.metadata['vecnet.job_id'] as string;
  await h.push('delivery', d);
  await until(() => asked === 1, 'the capabilities asked for the launch');
  await until(() => h.statuses(accepted).some(s => s.state === 'accepted'), 'accepted');
  await until(() => h.inspect(l => l.pendingOutbox(1, Number.MAX_SAFE_INTEGER)).length === 0, 'the post noted as sent');
  /** Restarts the launcher, 10 s of its start included; the first check of the slow backend goes on when answer() is called. */
  async function begin(): Promise<{ answer(): void; restarted: Promise<void> }> {
    let answer!: () => void; hold = new Promise(resolve => { answer = resolve; }); asked = 0;
    const restarted = h.restart({ backends: both });
    await until(() => asked === 1, 'the slow backend asked'); h.clock.advance(10_000);
    return { answer, restarted };
  }
  async function restart(): Promise<() => void> { const { answer, restarted } = await begin(); await restarted; return answer; }
  const left = () => T0 + DAY - h.clock.now(), state = (id: string) => h.inspect(l => l.job(id)!);
  return { h, slow, running, accepted, begin, restart, left, state };
}
test('a job of a backend that is not ready at the start waits for the end of its check, and does not hold up the start', async t => {
  const { h, slow, running, accepted, restart, state } = await twoWaiting(t);
  // All its other calls fail at once while the first check waits.
  const { launch: start, reattach, findByTag } = slow; let up = false, launches = 0;
  slow.launch = (...args) => { launches++; return up ? start(...args) : Promise.reject(new Error('not up')); };
  slow.reattach = (...args) => up ? reattach(...args) : Promise.resolve({ found: 'none' });
  slow.findByTag = tag => up ? findByTag(tag) : Promise.resolve(null);
  const answer = await restart();
  for (let n = 0; n < 4; n++) await tick(h);
  for (const id of [running, accepted]) { assert.equal(state(id).reattachPending, true); assert.equal(state(id).terminal, null); }
  assert.equal(launches, 0);
  up = true; answer(); // Both go on at once: the clock stands still from here.
  await until(() => h.statuses(accepted).some(s => s.state === 'running'), 'the waiting job launched');
  await until(() => !state(running).reattachPending, 'the other one attached');
  assert.equal(launches, 1); assert.equal(slow.sessions().length, 2);
  assert.deepEqual(h.statuses(accepted).map(s => s.state), ['accepted', 'running']);
});

test('the jobs of a backend whose check never ends stay open until their deadline, and say truly why they end', async t => {
  const { h, slow, running, accepted, restart, left, state } = await twoWaiting(t);
  slow.reattach = async () => ({ found: 'none' }); let launches = 0;
  slow.launch = async () => { launches++; throw new Error('not up'); };
  await restart();
  for (let n = 0; n < 50; n++) await tick(h, 30_000, 5); // The check is given up in this time, and another one begins.
  await tick(h, left() - MARGIN - 30_000);
  for (const id of [running, accepted]) assert.equal(state(id).terminal, null);
  await tick(h); await tick(h);
  for (const id of [running, accepted]) await until(() => h.statuses(id).some(s => s.state === 'failed'), 'the end');
  assert.ok(left() > 120_000);
  assert.deepEqual(h.statuses(running).at(-1)!.output, { error: 'outcome_unknown', reason: 'deadline' });
  assert.deepEqual(h.statuses(accepted).at(-1)!.output, { error: 'backend_unhealthy', reason: 'deadline' }, 'nothing was started, so nothing about it is unknown');
  assert.equal(launches, 0);
});

test('a job that has waited for over an hour goes on when the late first check ends, not ten minutes later', async t => {
  const { h, slow, running, restart, state } = await twoWaiting(t), reattach = slow.reattach; let away = true;
  slow.reattach = (...args) => away ? Promise.reject(new Error('away')) : reattach(...args);
  (await restart())(); await until(() => state(running).reattachPending, 'pending');
  await tick(h, 70 * 60_000); away = false;
  const began = h.clock.now(), answer = await restart(); h.clock.advance(2000);
  await settle(); assert.equal(state(running).reattachPending, true);
  answer(); await until(() => !state(running).reattachPending, 'attached');
  assert.equal(h.clock.now() - began, 12_000);
});

test('a late first check that ends during a reattach pass, or while the start is at another job, gets the next pass, never one beside it', async t => {
  const { h, slow, running, begin, state } = await twoWaiting(t), { jobId: other } = await launched(h);
  const asked: string[] = []; let letGo = () => {}, now = 0, most = 0;
  for (const [name, b] of [['slow', slow], ['other', h.backend]] as const) {
    const reattach = b.reattach.bind(b);
    b.reattach = async (...args) => {
      asked.push(name); most = Math.max(most, ++now);
      try { if (name === 'other') await new Promise<void>(resolve => { letGo = resolve; }); return await reattach(...args); } finally { now--; }
    };
  }
  let start = await begin(); await until(() => asked.length === 1, 'the start at the job of the other backend');
  start.answer(); await settle(); assert.deepEqual(asked, ['other']);
  letGo(); await start.restarted;
  await until(() => !state(running).reattachPending, 'attached right after the start'); assert.deepEqual(asked, ['other', 'slow']);
  // Again, and the check ends in a pass that has asked for the job of the slow backend already.
  asked.length = 0; h.backend.failReattach(1); start = await begin(); await until(() => asked.length === 1, 'the second start');
  letGo(); await start.restarted;
  slow.failReattach(1); h.clock.advance(30_000); await until(() => asked.length === 3, 'both asked for');
  start.answer(); await until(() => JSON.stringify(h.presence().at(-1)?.quota).includes('"slow":"ok"'), 'the check over'); await settle();
  assert.deepEqual(asked, ['other', 'slow', 'other']); letGo();
  await until(() => !state(running).reattachPending && !state(other).reattachPending, 'both attached');
  assert.deepEqual(asked, ['other', 'slow', 'other', 'slow']); assert.equal(most, 1);
});

test('a T3 server that is up 80 s after the start gets the job that was accepted before it', async t => {
  const dir = mkdtempSync(join(tmpdir(), 'launcher-t3-')); t.after(() => removeTree(dir));
  const up = join(dir, 'up'), calls = join(dir, 'calls'), state = join(dir, 'state.json');
  const fixture = new URL('./fixtures/fake-t3-bridge.mjs', import.meta.url).href;
  // Like t3-bridge, it waits for a server that takes the connection and does not answer.
  const bridge = join(dir, 'bridge.cjs'); writeFileSync(bridge, `const fs = require('node:fs'); fs.appendFileSync(${JSON.stringify(calls)}, 'x');
    (function wait() { if (fs.existsSync(${JSON.stringify(up)})) import(${JSON.stringify(fixture)}); else if (fs.existsSync(${JSON.stringify(dir)})) setTimeout(wait, 10); })();`);
  writeFileSync(state, JSON.stringify({ projects: [{ id: 'project', name: 'repo', cwd: '/repo' }], threads: [], models: [{ providerInstanceId: 'provider', enabled: true, source: 'live', stale: false,
    runtimeModes: ['approval-required', 'auto'], models: [{ id: 'model', hidden: false, options: [] }] }] }));
  const count = () => existsSync(calls) ? readFileSync(calls, 'utf8').length : 0;
  const h = await harness(t, { cfg: { backends: [{ id: 'fake', module: '../test/fake-backend-plugin.ts', config: {} }, { id: 't3', module: './backends/t3/index.ts', config: {} }],
    policies: { default: { backends: ['fake', 't3'], permission_modes: ['ask'], projects: ['repo'] } } } });
  const ledger = openLedger(':memory:', h.clock); t.after(() => ledger.close());
  const ctx = pluginContext({ host: 'test-host', log: h.log, ledger, id: 't3', clock: h.clock }), env = { FAKE_T3_STATE: state, FAKE_T3_LOG: join(dir, 'argv.jsonl') };
  const backend = async () => await t3.create({ bridge_bin: 't3-bridge', caller: 'vecnet-launcher', projects: { repo: { project_id: 'project' } }, wait_ms: 10,
    presets: { test: { instance: 'provider', model: 'model', options: [] } } }, { ...ctx, exec: (argv, opts) => ctx.exec([process.execPath, bridge, ...argv.slice(1)], { ...opts, env }) });
  writeFileSync(up, ''); await h.restart({ backends: new Map([['fake', h.backend], ['t3', await backend()]]) });
  rmSync(up); let seen = count();
  const d = launch(h.clock.now(), { backend: 't3' }), jobId = d.message.metadata['vecnet.job_id'] as string;
  await h.push('delivery', d);
  await until(() => count() === seen + 1 && h.statuses(jobId).some(s => s.state === 'accepted'), 'accepted, and the launch waits for the server', 15_000);
  await until(() => h.inspect(l => l.pendingOutbox(1, Number.MAX_SAFE_INTEGER)).length === 0, 'the post noted as sent');
  seen = count(); const began = h.clock.now();
  const restart = h.restart({ backends: new Map([['fake', h.backend], ['t3', await backend()]]) });
  // The three calls of a check have 30 s each.
  await until(() => count() === seen + 1, 'the catalog asked for the capabilities', 15_000); h.clock.advance(10_000); await restart;
  h.clock.advance(20_000); await until(() => count() === seen + 2, 'the catalog asked for the health', 15_000);
  h.clock.advance(30_000); await until(() => count() === seen + 3, 'the projects asked', 15_000);
  h.clock.advance(20_000); await settle();
  assert.deepEqual(h.statuses(jobId).map(s => s.state), ['accepted']); assert.equal(h.inspect(l => l.job(jobId)!.state), 'accepted');
  writeFileSync(up, '');
  await until(() => h.statuses(jobId).some(s => s.state === 'running'), 'the job runs', 15_000);
  assert.equal(h.clock.now() - began, 80_000);
  assert.deepEqual(h.statuses(jobId).map(s => s.state), ['accepted', 'running']);
});

test('a backend check that never ends gets another one, and does not stop the checks of the others', async t => {
  const h = await harness(t, { cfg: twoBackends }), slow = createFakeBackend({ id: 'slow' }), caps = slow.capabilities.bind(slow), other = h.backend.health.bind(h.backend);
  let hung = 0, others = 0;
  slow.capabilities = () => ++hung === 1 ? new Promise<BackendCapabilities>(() => {}) : caps();
  h.backend.health = () => { others++; return other(); };
  const restart = h.restart({ backends: new Map([['slow', slow], ['fake', h.backend]]) });
  await until(() => others === 1, 'checked at the start'); h.clock.advance(10_000); await restart;
  for (const [beat, asked] of [[2, 1], [3, 2]]) {
    h.clock.advance(300_000);
    await until(() => others === beat, `heartbeat ${beat}`); await settle(); h.clock.advance(10_000); await settle();
    assert.equal(hung, asked);
  }
  await until(() => JSON.stringify(h.presence().at(-1)?.quota).includes('"slow":"ok"'), 'ready after the second check');
});

test('a check that was given up changes nothing when it fails after all, neither while the next one is out nor after its answer', async t => {
  const { h, slow, running, accepted, state } = await twoWaiting(t), { launch: start, reattach } = slow, fresh = createFakeBackend({ id: 'slow' }), other = h.backend.health.bind(h.backend);
  const fail: (() => void)[] = []; let up = false, asked = 0, launches = 0, beats = 0;
  slow.capabilities = () => ++asked < 3 ? new Promise((_, reject) => { fail.push(() => reject(new Error('late'))); }) : fresh.capabilities();
  slow.health = () => up ? fresh.health() : Promise.reject(new Error('not up'));
  slow.launch = (...args) => { launches++; return start(...args); };
  slow.reattach = (...args) => up ? reattach(...args) : Promise.resolve({ found: 'none' });
  h.backend.health = () => { beats++; return other(); };
  const shown = () => (h.presence().at(-1)!.quota as { backends: Record<string, string> }).backends.slow;
  const heartbeat = async () => { const before = beats; h.clock.advance(300_000); await until(() => beats > before, 'the heartbeat'); h.clock.advance(10_000); await settle(); };
  const restart = h.restart({ backends: new Map([['slow', slow], ['fake', h.backend]]) });
  await until(() => beats === 1, 'checked at the start'); h.clock.advance(10_000); await restart;
  await heartbeat(); assert.equal(asked, 1); await heartbeat(); assert.equal(asked, 2, 'the first check is given up');

  fail[0](); await settle(); await tick(h);
  for (const id of [running, accepted]) { assert.equal(state(id).reattachPending, true); assert.equal(state(id).terminal, null); }
  assert.equal(launches, 0);
  await heartbeat(); assert.equal(asked, 2, 'no third check beside the second'); assert.equal(shown(), 'down');

  up = true; await heartbeat(); assert.equal(asked, 3, 'the second check is given up');
  await until(() => shown() === 'ok', 'the answer of the third check'); await tick(h);
  await until(() => h.statuses(accepted).some(s => s.state === 'running') && !state(running).reattachPending, 'both jobs go on');
  assert.equal(launches, 1);
  up = false; fail[1](); await settle(); assert.equal(shown(), 'ok');
});

test('the launcher starts on a ledger whose indexes cannot be made, and logs it', async t => {
  const h = await harness(t), exec = DatabaseSync.prototype.exec;
  DatabaseSync.prototype.exec = function (sql) { if (/CREATE INDEX IF/.test(sql)) throw Object.assign(new Error('database or disk is full'), { errcode: 13 }); exec.call(this, sql); };
  try { await h.restart(); } finally { DatabaseSync.prototype.exec = exec; }
  assert.match(h.log.text(), /ledger opened without its indexes.*"disk full"/); await launched(h);
});

test('a requester that was removed is retired although the refresh for its directory event failed; a stop ends the wait for the second request', async t => {
  const h = await harness(t), { jobId, thread } = await launched(h), failures = () => h.log.entries.filter(e => e.msg === 'directory refresh failed').length;
  h.hub.setPeers([directoryEntry({ peer_id: LAUNCHER, name: 'launcher-test', kind: 'launcher' })]);
  h.hub.failNext('/v1/peers', 503); await h.push('directory_updated', {}); await until(() => failures() > 0, 'the failed refresh');
  h.clock.advance(5000);
  await until(() => h.replies(thread).some(r => /^The requester was retired/.test(r.content.text)), 'the note of the retirement');
  assert.equal(h.backend.sessions().find(s => s.spec.jobId === jobId)!.interrupts, 1);
  h.hub.failNext('/v1/peers', 503); const before = failures();
  await h.push('directory_updated', {}); await until(() => failures() > before, 'another failed refresh');
  const calls = h.peersCalls(); await h.daemon.stop();
  h.clock.advance(5000); await settle(); assert.equal(h.peersCalls(), calls);
});

test('a fatal event stream end stops the daemon: stopped settles, exit code 1, offline presence', async t => {
  const h = await harness(t);
  await h.daemon.stop();
  const previous = process.exitCode;
  t.after(() => { process.exitCode = previous; });
  const client: HubApi & { me(): Promise<unknown> } = { ...createHubClient({ baseUrl: h.hub.url, credential: h.hub.bearer }), me: async () => ({ kind: 'peer', peer_id: LAUNCHER }) };
  const daemon = await startDaemon({ cfg: h.cfg, hub: client, clock: h.clock, log: h.log, env: { VECNET_CODEX_BINDINGS: join(h.dir, 'codex-bindings.json') }, backends: new Map([['fake', h.backend]]),
    stream: { run: async () => ({ reason: 'auth', status: 401 }) } });
  t.after(() => daemon.stop());
  await daemon.stopped;
  assert.equal(process.exitCode, 1);
  process.exitCode = previous;
  // One offline report from the harness daemon's stop, one from this daemon stopping itself.
  assert.equal(h.presence().filter(p => p.state === 'offline').length, 2);
});

for (const [status, code, reason] of [[401, 'unauthenticated', 'auth'], [410, 'hub_moved', 'moved']] as const) {
  test(`a turn that ends while the hub answers ${status} ${code} is kept: the daemon stops with ${reason}, and a restart sends the reply and its receipt once`, async t => {
    const h = await harness(t);
    const { d, jobId, thread } = await launched(h);
    await until(() => h.inspect(l => l.pendingOutbox(10, Number.MAX_SAFE_INTEGER).length === 0), 'running status acknowledged');
    await h.daemon.stop();
    const previous = process.exitCode;
    t.after(() => { process.exitCode = previous; });
    const body = { error: { code, details: { new_url: 'https://elsewhere.invalid' } } };
    h.hub.failNext('/v1/events', 503); for (let n = 0; n < 2; n++) h.hub.failNext('/v1/events', status, body); // A first poll and the stream: only the stream's refusal counts.
    h.hub.failNext('/v1/messages', status, body);
    h.backend.finishTurn(jobId, 'the result');
    // The real client and event stream, against the fake hub.
    const credential = join(h.dir, 'credential'); writePrivate(credential, h.hub.bearer);
    const client: HubApi & { me(): Promise<unknown> } = { ...createHubClient({ baseUrl: h.hub.url, credential: h.hub.bearer }), me: async () => ({ kind: 'peer', peer_id: LAUNCHER }) };
    const daemon = await startDaemon({ cfg: { ...h.cfg, hub: { url: h.hub.url, credential_file: credential } }, hub: client, clock: h.clock, log: h.log,
      env: { VECNET_CODEX_BINDINGS: join(h.dir, 'codex-bindings.json') }, backends: new Map([['fake', h.backend]]) });
    t.after(() => daemon.stop());
    await until(() => h.log.entries.some(e => e.msg === 'outbox blocked'), 'the outbox to be refused');
    let stopped = false; void daemon.stopped.then(() => { stopped = true; });
    for (let n = 0; n < 20 && !stopped; n++) { h.clock.advance(1000); await settle(20); }
    await until(() => stopped, 'the daemon to stop itself');
    assert.equal(process.exitCode, 1); process.exitCode = previous;
    assert.deepEqual(h.log.entries.find(e => e.msg === 'event stream stopped'), { level: 'error', msg: 'event stream stopped', meta: { reason } });
    assert.ok(!h.log.text().includes('elsewhere'));
    const before = h.replies(thread).length;
    assert.equal(before, 1, 'only the refused attempt');
    assert.deepEqual(h.inspect(l => l.pendingOutbox(10, h.clock.now()).map(r => r.kind)), ['send', 'receipt']);
    // The clock stands still: a restart does not wait out the last refusal.
    await h.restart();
    await until(() => h.receipts().some(r => r.delivery_id === d.delivery_id), 'the receipt after the restart');
    await settle();
    assert.equal(h.replies(thread).length, before + 1);
    assert.equal(h.replies(thread).at(-1)!.content.text, 'the result');
    assert.deepEqual(h.receipts().filter(r => r.delivery_id === d.delivery_id).map(r => r.state), ['processed']);
  });
}

test('a reply over the hub\'s daily quota for long text holds its own job only; the other job\'s reply and receipt go out', async t => {
  const h = await harness(t);
  const held = await launched(h), other = await launched(h);
  await until(() => h.inspect(l => l.pendingOutbox(10, Number.MAX_SAFE_INTEGER).length === 0), 'running statuses acknowledged');
  h.hub.failNext('/v1/messages', 429, { error: { code: 'upload_quota_exceeded', message: 'quota', details: { field: 'content.text', retry_after_seconds: 1200 } } }, { 'Retry-After': '1200' });
  h.backend.finishTurn(held.jobId, 'long reply');
  await until(() => h.log.entries.some(e => e.msg === 'outbox rate limited'), 'the refusal');
  h.backend.finishTurn(other.jobId, 'short reply');
  await until(() => h.receipts().some(r => r.delivery_id === other.d.delivery_id), 'the other job\'s receipt'); await settle();
  assert.deepEqual(h.replies().map(r => r.content.text), ['long reply', 'short reply']);
  assert.equal(h.receipts().some(r => r.delivery_id === held.d.delivery_id), false, 'the receipt stays behind its reply');
  h.clock.advance(1_200_000);
  await until(() => h.receipts().some(r => r.delivery_id === held.d.delivery_id), 'the held job\'s receipt');
  assert.deepEqual(h.replies(held.thread).map(r => r.content.text), ['long reply', 'long reply']);
});

test('jobs that cannot be reattached end as outcome_unknown before their deadline and free their slots; a late session is still settled', async t => {
  const h = await harness(t);
  const jobs = [await launched(h), await launched(h), await launched(h)];
  // A status not yet acknowledged would be sent again after the crash.
  await until(() => h.inspect(l => l.pendingOutbox(10, Number.MAX_SAFE_INTEGER).length === 0), 'running statuses acknowledged');
  const reattach = h.backend.reattach.bind(h.backend);
  h.backend.reattach = async () => { throw new Error('fake backend unreachable'); };
  await h.restart();
  // Each launch expires a day after T0, and the clock has not moved.
  await tick(h, DAY - MARGIN - 30_000);
  for (const { jobId } of jobs) assert.equal(h.inspect(l => l.job(jobId)!.state), 'running');
  const refused = launch(h.clock.now()), refusedId = refused.message.metadata['vecnet.job_id'] as string;
  await h.push('delivery', refused);
  await until(() => h.statuses(refusedId).length > 0, 'cap_reached while the slots are held');
  assert.equal((h.statuses(refusedId)[0].output as { error: string }).error, 'cap_reached');
  await tick(h);
  for (const { jobId } of jobs) {
    await until(() => h.statuses(jobId).some(s => s.state === 'failed'), 'failed job_status');
    assert.deepEqual(h.statuses(jobId).at(-1)!.output, { error: 'outcome_unknown', reason: 'deadline' });
  }
  assert.equal(h.clock.now(), T0 + DAY - MARGIN, 'posted while the hub still takes a reply to the launch');
  h.inspect(l => { assert.equal(l.counts().open, 0); for (const { jobId } of jobs) assert.equal(l.job(jobId)!.reattachPending, true); });
  const next = await launched(h);
  // The backend returns after the jobs have ended: their sessions are settled, and nothing is reported again.
  h.backend.reattach = reattach;
  const settled = () => h.backend.sessions().filter(s => s.settles === 1).map(s => s.spec.jobId).sort();
  for (let n = 0; n < 100 && settled().length < 3; n++) await tick(h);
  assert.deepEqual(settled(), jobs.map(j => j.jobId).sort());
  for (const { jobId } of jobs) {
    assert.deepEqual(h.statuses(jobId).map(s => s.state), ['accepted', 'running', 'failed']);
    assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), false);
  }
  assert.equal(h.inspect(l => l.job(next.jobId)!.state), 'running');
});

/** A running job whose launcher has restarted without its backend, and whose turn has finished meanwhile. */
async function unattached(t: TestContext, opts: Parameters<typeof harness>[1] = {}) {
  const h = await harness(t, opts), { d, jobId, thread } = await launched(h);
  await until(() => h.inspect(l => l.pendingOutbox(10, Number.MAX_SAFE_INTEGER).length === 0), 'running status acknowledged');
  h.backend.failReattach(Infinity);
  await h.restart();
  h.backend.finishTurn(jobId, 'the finished result');
  return { h, d, jobId, thread, left: () => T0 + DAY - h.clock.now(),
    outcome: () => ({ statuses: h.statuses(jobId).map(s => s.state), replies: h.replies(thread).map(r => r.content.text).filter(text => !/^backend unreachable/.test(text)),
      receipts: h.receipts().filter(r => r.delivery_id === d.delivery_id).map(r => r.state), settles: h.backend.sessions()[0].settles }) };
}
const DELIVERED = { statuses: ['accepted', 'running', 'succeeded'], replies: ['the finished result'], receipts: ['processed'], settles: 1 };
const GIVEN_UP = { statuses: ['accepted', 'running', 'failed'], replies: [], receipts: ['failed'], settles: 1 };

// The last try before the return sets the phase: the next one is due ten minutes later.
for (const [phase, lastTry] of [['2 minutes before the deadline', 12], ['at the deadline', 10]] as const) {
  test(`a backend that returns 4 minutes before the margin delivers its finished result, with the next retry due ${phase}`, async t => {
    const j = await unattached(t);
    await tick(j.h, DAY - lastTry * 60_000);
    while (j.left() > 9 * 60_000) await tick(j.h);
    j.h.backend.failReattach(0);
    while (j.left() > 0) await tick(j.h);
    await settle();
    assert.deepEqual(j.outcome(), DELIVERED);
  });
}

/**
 * Jobs whose backend is away until `back` s before their deadline, with their turn finished meanwhile. A try takes `away` s
 * while it is away and `own` s after that; `neighbour` adds a job whose backend stays away, at that many seconds a try.
 */
async function slowReattach(t: TestContext, o: { jobs?: number; away?: number; own?: number; neighbour?: number; back: number; phase: number }) {
  const h = await harness(t), jobs: Awaited<ReturnType<typeof launched>>[] = [];
  const other = o.neighbour ? await launched(h) : undefined; // Launched first, so it is asked first.
  for (let n = 0; n < (o.jobs ?? 1); n++) jobs.push(await launched(h));
  await until(() => h.inspect(l => l.pendingOutbox(10, Number.MAX_SAFE_INTEGER).length === 0), 'running statuses acknowledged');
  const left = () => T0 + DAY - h.clock.now(), reattach = h.backend.reattach.bind(h.backend);
  let starting = true;
  h.backend.reattach = async (ref, hooks) => {
    const mine = ref.id !== other?.jobId, reachable = mine && !starting && left() <= o.back * 1000;
    if (!starting) await h.clock.sleep((!mine ? o.neighbour! : reachable ? o.own ?? 0 : o.away ?? 0) * 1000);
    if (!reachable) throw new Error('fake backend unreachable');
    return reattach(ref, hooks);
  };
  await h.restart(); starting = false;
  for (const { jobId } of jobs) h.backend.finishTurn(jobId, 'the finished result');
  h.clock.advance(DAY - 900_000 - o.phase * 1000); await settle(20);
  const posted = new Map<string, number>();
  while (left() > 0) {
    h.clock.advance(10_000); await settle(5);
    for (const { jobId, thread } of jobs) if (!posted.has(jobId) && h.replies(thread).some(r => r.content.text === 'the finished result')) posted.set(jobId, left());
  }
  await settle();
  for (const { d, jobId, thread } of jobs) {
    assert.ok((posted.get(jobId) ?? 0) > 0, `the reply was posted before the deadline; the job ended as ${h.statuses(jobId).at(-1)!.state}`);
    assert.equal(h.replies(thread).filter(r => r.content.text === 'the finished result').length, 1);
    assert.deepEqual(h.statuses(jobId).map(s => s.state), ['accepted', 'running', 'succeeded']);
    assert.deepEqual(h.receipts().filter(r => r.delivery_id === d.delivery_id).map(r => r.state), ['processed']);
  }
  return h;
}
for (const [name, opts] of [
  ['another job\'s tries take 90 s', { neighbour: 90 }], ['its own reattach takes 60 s', { own: 60 }], ['its own reattach takes 90 s', { own: 90 }],
  ['two jobs share a backend whose tries take 90 s while it is away', { jobs: 2, away: 90 }],
] as const) for (const phase of [0, 40, 80]) { // A test each, so that CI can share them out.
  test(`a finished result is delivered when its backend is back 40 s before the margin, although ${name} (phase ${phase} s)`, async t => { await slowReattach(t, { ...opts, back: 340, phase }); });
}

for (const phase of [0, 10, 20]) test(`a finished result is delivered when its backend is back at the margin, although its own reattach takes 90 s (phase ${phase} s)`, async t => {
  await slowReattach(t, { own: 90, back: 300, phase });
});

test('a pass that began in the last two minutes has 30 s to find the session before the look beside it ends the job', async t => {
  const j = await unattached(t, { cfg: { idle: { park_after_ms: '30m', settle_opaque_ms: '1h', settle_observable_ms: '2h', check_every_ms: '60s', deadline_margin_ms: '1s' } } });
  const { h } = j, reattach = h.backend.reattach.bind(h.backend);
  await tick(h, DAY - 170_000);
  // A try of 10 s puts the next pass between two looks: they come 110 and 80 s before the deadline, the pass begins at 100 s.
  h.backend.reattach = async () => { await h.clock.sleep(10_000); throw new Error('fake backend unreachable'); };
  await tick(h); await tick(h, 10_000);
  let asked = 0; h.backend.failReattach(0);
  h.backend.reattach = async (...args) => { asked = j.left(); await h.clock.sleep(25_000); return reattach(...args); };
  await tick(h, 20_000); await tick(h, 10_000); assert.equal(asked, 100_000);
  await tick(h, 20_000); assert.deepEqual(j.outcome().statuses, ['accepted', 'running']);
  await tick(h, 5000); await until(() => j.outcome().replies.length === 1, 'the reply');
  await tick(h); await tick(h, j.left() - 1000); // Attached now, so it ends at its own margin.
  await until(() => j.outcome().statuses.length === 3, 'the end'); await settle(); assert.deepEqual(j.outcome(), DELIVERED);
});

test('a session resumed in the last minute is ended 30 s before its deadline, after its reply', async t => {
  const h = await harness(t), { jobId, thread } = await launched(h);
  await until(() => h.inspect(l => l.pendingOutbox(10, Number.MAX_SAFE_INTEGER).length === 0), 'running status acknowledged');
  await h.daemon.stop();
  h.backend.finishTurn(jobId, 'the finished result');
  h.clock.advance(DAY - 45_000);
  await h.restart(); await until(() => h.replies(thread).length === 1, 'the reply');
  await tick(h, 14_000); assert.equal(h.statuses(jobId).length, 2);
  await tick(h, 1000); await until(() => h.statuses(jobId).length === 3, 'the end');
  assert.equal(h.statuses(jobId)[2].state, 'succeeded');
});

test('a reattach pass asks for the job with the nearest deadline first, and for ended jobs last', async t => {
  const h = await harness(t), late = await launched(h), ended = await launched(h);
  h.clock.advance(1000);
  const d = launch(h.clock.now() - DAY / 2), soon = d.message.metadata['vecnet.job_id'] as string;
  await h.push('delivery', d); await until(() => h.statuses(soon).some(s => s.state === 'running'), 'the job with the nearer deadline');
  await until(() => h.inspect(l => l.pendingOutbox(10, Number.MAX_SAFE_INTEGER).length === 0), 'running statuses acknowledged');
  const asked: string[] = [];
  h.backend.reattach = async ref => { asked.push(ref.id); throw new Error('fake backend unreachable'); };
  await h.restart();
  h.inspect(l => l.updateJob(ended.jobId, { state: 'ended', terminal: 'cancelled', endedAt: h.clock.now(), deadlineAt: h.clock.now() }));
  asked.length = 0; await tick(h);
  assert.deepEqual(asked, [soon, late.jobId, ended.jobId]);
});

test('a job cancelled while a reattach pass is at another job gets no note that its backend is unreachable', async t => {
  const h = await harness(t), first = await launched(h), second = await launched(h);
  await until(() => h.inspect(l => l.pendingOutbox(10, Number.MAX_SAFE_INTEGER).length === 0), 'running statuses acknowledged');
  h.backend.failReattach(Infinity);
  await h.restart();
  await tick(h, 280_000); // A note is due 5 minutes after the outage began.
  const asked: string[] = [];
  h.backend.reattach = async ref => { asked.push(ref.id); await h.clock.sleep(90_000); throw new Error('fake backend unreachable'); };
  await tick(h); assert.deepEqual(asked, [first.jobId]);
  const cancel = message(second.thread, REQUESTER, 'cancel');
  cancel.message.kind = 'job_status'; cancel.message.job_status = { job_id: second.jobId, sequence: 1, state: 'cancelled' };
  await h.push('delivery', cancel); await until(() => h.statuses(second.jobId).some(s => s.state === 'cancelled'), 'the cancelled status');
  await tick(h, 90_000); await settle();
  assert.deepEqual(h.replies(second.thread), []);
  assert.equal(h.replies(first.thread).length, 1, 'the open job has its note');
});

test('a launcher that starts within the margin asks its backend again before it ends the job', async t => {
  const h = await harness(t), { jobId, thread } = await launched(h);
  await until(() => h.inspect(l => l.pendingOutbox(10, Number.MAX_SAFE_INTEGER).length === 0), 'running status acknowledged');
  await h.daemon.stop();
  h.backend.finishTurn(jobId, 'the finished result'); h.backend.failReattach(1);
  h.clock.advance(DAY - 4 * 60_000);
  await h.restart(); await settle();
  assert.deepEqual(h.statuses(jobId).map(s => s.state), ['accepted', 'running']);
  await tick(h); await until(() => h.replies(thread).length === 1, 'the reply');
  await tick(h); await until(() => h.statuses(jobId).length === 3, 'the end'); await settle();
  assert.equal(h.statuses(jobId)[2].state, 'succeeded'); assert.deepEqual(h.replies(thread).map(r => r.content.text), ['the finished result']);
});

// The second margin is shorter than the launcher needs, so it takes 2 minutes; its looks do not fall on the end itself.
for (const [margin, end, phase] of [['5m', 300_000, 0], ['1s', 120_000, 10_000]] as const) {
  // Seconds from the look that ends the job at which the backend is back; that look asks the backend first.
  for (const [back, expected] of [[-60, DELIVERED], [-30, DELIVERED], [0, DELIVERED], [30, GIVEN_UP]] as const) {
    test(`a backend back ${back} s from the last look at an unattached job (margin ${margin}): one end, at most one reply`, async t => {
      const j = await unattached(t, { cfg: { idle: { park_after_ms: '30m', settle_opaque_ms: '1h', settle_observable_ms: '2h', check_every_ms: '60s', deadline_margin_ms: margin } } });
      await tick(j.h, DAY - end - 600_000 - phase);
      while (j.left() - end > 30_000 - back * 1000) await tick(j.h);
      j.h.backend.failReattach(0);
      while (j.left() > -DAY / 24) await tick(j.h, j.left() > 0 ? 30_000 : 600_000);
      await settle();
      assert.deepEqual(j.outcome(), expected);
      j.h.inspect(l => { assert.equal(l.counts().open, 0); assert.equal(l.job(j.jobId)!.reattachPending, false); });
    });
  }
  test(`a backend that stays away ends the job before the deadline (margin ${margin})`, async t => {
    const j = await unattached(t, { cfg: { idle: { park_after_ms: '30m', settle_opaque_ms: '1h', settle_observable_ms: '2h', check_every_ms: '60s', deadline_margin_ms: margin } } });
    await tick(j.h, DAY - end - 600_000 - phase);
    while (j.h.inspect(l => l.job(j.jobId)!.state) !== 'ended' && j.left() > 0) await tick(j.h);
    await until(() => j.h.statuses(j.jobId).length === 3, 'the failed status');
    assert.ok(j.left() >= 60_000 && j.left() <= end, `${j.left()} ms left`);
    assert.deepEqual(j.h.statuses(j.jobId).at(-1), { job_id: j.jobId, sequence: 3, state: 'failed', output: { error: 'outcome_unknown', reason: 'deadline' } });
  });
}

for (const minutes of [600, 10, 4]) {
  test(`a turn that ended while the launcher was down is delivered although its backend needs time to read it (${minutes} minutes before the deadline)`, async t => {
    const h = await harness(t), { d, jobId, thread } = await launched(h);
    await until(() => h.inspect(l => l.pendingOutbox(10, Number.MAX_SAFE_INTEGER).length === 0), 'running status acknowledged');
    await h.daemon.stop();
    h.backend.finishTurn(jobId, 'the finished result');
    const reattach = h.backend.reattach.bind(h.backend);
    h.backend.reattach = async (...args) => {
      const result = await reattach(...args);
      if (result.found !== 'none') {
        const turns = result.handle.turns.bind(result.handle);
        result.handle.turns = async function* (after, signal) { await settle(50); yield* turns(after, signal); };
      }
      return result;
    };
    h.clock.advance(DAY - minutes * 60_000); // Longer than the session may be idle.
    await h.restart();
    for (let n = 0; n < 30; n++) { h.clock.advance(10); await settle(5); }
    await until(() => h.receipts().some(r => r.delivery_id === d.delivery_id), 'the receipt');
    for (let n = 0; n < 12; n++) await tick(h);
    await settle();
    assert.deepEqual(h.replies(thread).map(r => r.content.text), ['the finished result']);
    assert.deepEqual(h.receipts().filter(r => r.delivery_id === d.delivery_id).map(r => r.state), ['processed']);
    assert.deepEqual(h.statuses(jobId).map(s => s.state), ['accepted', 'running', ...(minutes <= 10 ? ['succeeded'] : [])]);
  });
}

test('a reattach that hangs does not hold the result of a job reattached before it', async t => {
  const h = await harness(t), first = await launched(h), second = await launched(h);
  await until(() => h.inspect(l => l.pendingOutbox(10, Number.MAX_SAFE_INTEGER).length === 0), 'running statuses acknowledged');
  const reattach = h.backend.reattach.bind(h.backend);
  h.backend.failReattach(2);
  await h.restart();
  h.backend.finishTurn(first.jobId, 'the finished result');
  h.backend.reattach = (ref, hooks) => ref.id === second.jobId ? new Promise(() => {}) : reattach(ref, hooks);
  await tick(h);
  await until(() => h.replies(first.thread).length === 1, 'the reply of the first job');
  assert.equal(h.inspect(l => l.job(second.jobId)!.reattachPending), true);
  await until(() => h.receipts().some(r => r.delivery_id === first.d.delivery_id), 'its receipt');
});

test('an unattached job that ends closes the approval its backend asked for on the way', async t => {
  const h = await harness(t), { jobId } = await launched(h);
  const options = [{ id: 'allow', label: 'Allow once', grants: 'once' as const }, { id: 'deny', label: 'Deny', grants: 'deny' as const }];
  let answer: PermissionDecision | undefined;
  h.backend.reattach = async (_ref, hooks) => {
    if (!answer && h.inspect(l => l.openApprovals(jobId).length === 0)) void hooks.onPermissionRequest({ requestId: 'p1', summary: 'Write', options, defaultOnExpiry: 'deny',
      permission: { kind: 'edit', backend_method: 'file/edit', scope: 'once', options, paths: [{ path: '/repo/file', access: 'write' }],
        fidelity: { kind: 'enforced', command: 'none', paths: 'enforced', host: 'none' }, backend_raw: {} } }, new AbortController().signal).then(d => { answer = d; });
    throw new Error('fake backend unreachable');
  };
  await tick(h, DAY - MARGIN - 60_000); await h.daemon.stop(); await h.restart();
  await until(() => h.inspect(l => l.openApprovals(jobId).length === 1), 'the open approval');
  // Looked at as soon as the job has ended: a later retry of its session would close it as well.
  let open: number | undefined;
  const ended = () => h.inspect(l => { if (l.job(jobId)!.state === 'ended') open = l.openApprovals(jobId).length; return open !== undefined; });
  for (let n = 0; n < 6 && !ended(); n++) await tick(h);
  assert.equal(open, 0); await settle(); assert.equal(answer?.optionId, 'deny');
});

test('a finished job that an earlier version left running gives its slot back at the start, and its session is settled', async t => {
  const h = await harness(t, { cfg: { limits: { max_sessions: 1, max_open_sessions: 1 } } }), { jobId } = await launched(h);
  await until(() => h.inspect(l => l.pendingOutbox(10, Number.MAX_SAFE_INTEGER).length === 0), 'running status acknowledged');
  await h.daemon.stop();
  h.inspect(l => l.updateJob(jobId, { state: 'running', terminal: 'cancelled', endedAt: h.clock.now() }));
  await h.restart();
  assert.equal(h.inspect(l => l.counts().open), 0);
  await launched(h);
  await tick(h); await until(() => h.backend.sessions()[0].settles === 1, 'the settled session'); await settle();
  assert.deepEqual(h.statuses(jobId).map(s => s.state), ['accepted', 'running']);
  h.inspect(l => { const job = l.job(jobId)!; assert.deepEqual([job.state, job.reattachPending], ['ended', false]); });
});

test('while the ledger takes no write at all the outbox sends nothing again: the hub forgets a key after a day', async t => {
  const h = await harness(t), { d, jobId, thread } = await launched(h);
  await until(() => h.inspect(l => l.pendingOutbox(10, Number.MAX_SAFE_INTEGER).length === 0), 'running status acknowledged');
  const heal = failWrites(h, 'UPDATE ON outbox'), healKv = failWrites(h, 'INSERT ON kv', "NEW.key = 'outbox.retried'");
  h.backend.finishTurn(jobId, 'the result');
  await until(() => outboxLines(h).length === 1, 'the failed write');
  for (let n = 1; n <= 4; n++) await tick(h);
  assert.equal(h.replies(thread).length, 1);
  heal(); healKv();
  await tick(h); await until(() => h.receipts().some(r => r.delivery_id === d.delivery_id), 'the receipt');
  assert.equal(h.replies(thread).length, 2); assert.equal(h.replies(thread)[0].idempotency_key, h.replies(thread)[1].idempotency_key);
});

/** What the outbox logged about its ledger. */
const outboxLines = (h: Harness) => h.log.entries.filter(e => /^outbox (failed|goes on)/.test(e.msg)).map(e => [e.level, e.msg, e.meta]);
for (const [name, on, reply] of [['the write after a send', 'UPDATE ON outbox', true], ['the read of the waiting posts', undefined, false]] as const) {
  test(`${name} fails ten times: one line names the job, the posts go out without a restart, and one line says that it is over`, async t => {
    const h = await harness(t), { d, jobId, thread } = await launched(h);
    await until(() => h.inspect(l => l.pendingOutbox(10, Number.MAX_SAFE_INTEGER).length === 0), 'running status acknowledged');
    const key = `vl.tr.${jobId}.${createHash('sha256').update('turn-1').digest('hex').slice(0, 24)}`;
    for (let outage = 1; outage <= 2; outage++) {
      const heal = on ? failWrites(h, on) : failReads(/^SELECT \* FROM outbox/);
      t.after(() => { try { heal(); } catch { /* Healed below. */ } });
      if (outage === 1) h.backend.finishTurn(jobId, 'the result'); else { h.backend.startTurn(jobId); h.backend.finishTurn(jobId, 'the second result'); }
      await until(() => outboxLines(h).length === 2 * outage - 1, 'the first failure');
      for (let n = 0; n < 9; n++) await tick(h);
      assert.equal(outboxLines(h).length, 2 * outage - 1, 'one line for the outage');
      heal();
      await tick(h); await until(() => new Set(h.replies(thread).map(r => r.idempotency_key)).size === outage, 'the reply');
      await until(() => h.inspect(l => l.pendingOutbox(10, Number.MAX_SAFE_INTEGER).length === 0), 'nothing left'); await settle();
    }
    assert.deepEqual(outboxLines(h).slice(0, 2), [['error', 'outbox failed; trying again', reply ? { key, tag: jobId } : undefined], ['info', 'outbox goes on', undefined]]);
    assert.equal(outboxLines(h).length, 4);
    assert.deepEqual(h.receipts().filter(r => r.delivery_id === d.delivery_id).map(r => r.state), ['processed']);
  });
}

test('a long turn that cannot be recorded for 5 minutes is uploaded once, and is posted once when the ledger takes it', async t => {
  const h = await harness(t), { jobId, thread } = await launched(h);
  await settle(); // The start of the turn is read.
  const heal = failWrites(h, 'INSERT ON turns'), uploads = () => h.hub.requests.filter(r => r.method === 'PUT' && r.path === '/v1/blobs').length;
  const before = h.log.entries.length; h.backend.finishTurn(jobId, 'x'.repeat(100 * 1024));
  await until(() => h.log.entries.length > before, 'the first failure'); // The hub has answered: from here the clock may move.
  for (let s = 0; s < 300; s++) await tick(h, 1000, 2);
  assert.equal(uploads(), 1); assert.deepEqual(h.replies(thread), []);
  heal(); await tick(h, 1000);
  await until(() => h.replies(thread).length > 0, 'the reply'); await tick(h); await settle();
  assert.equal(h.replies(thread).length, 1); assert.deepEqual(h.replies(thread)[0].attachments?.map(a => a.name), ['turn-1.md']); assert.equal(uploads(), 1);
  assert.deepEqual(h.log.entries.slice(before).map(e => e.msg).filter(m => m !== 'turn consumed mismatch'), ['session turn stream failed; retrying', 'session turn stream goes on']);
});

for (const [what, rows] of [['the requester settles', [[10, 1], [40, 5], [100, 20]]], ['the requester cancels', [[10, 2], [40, 20]]],
  ['the job is settled for its deadline', [[45, 10], [100, 20]]], ['the launcher stops, and its backend loses the session', [[10, 2], [40, 10]]]] as const) {
  for (const [down, after] of rows) test(`a turn that the ledger did not take for ${down} s is posted although ${what} ${after} s after it works again`, async t => {
    const h = await harness(t), { d, jobId, thread } = await launched(h); await settle();
    if (/deadline/.test(what)) { h.clock.advance(DAY - 5 * 60_000 - (down + after) * 1000); await settle(); }
    const heal = failWrites(h, 'INSERT ON turns'); h.backend.finishTurn(jobId, 'the finished result'); await settle(20);
    for (let s = 0; s < down; s++) await tick(h, 1000, 2);
    assert.deepEqual(h.replies(thread), []); heal();
    for (let s = 0; s < after; s++) await tick(h, 1000, 3);
    const m = message(thread, REQUESTER, 'end');
    if (/settles$/.test(what)) m.message.metadata['launch.control'] = 'settle';
    else Object.assign(m.message, { kind: 'job_status', job_status: { job_id: jobId, sequence: 1, state: 'cancelled' } });
    if (/requester/.test(what)) await h.push('delivery', m);
    if (/stops/.test(what)) { await h.daemon.stop(); h.backend.lose(jobId); await h.restart(); }
    await until(() => h.statuses(jobId).length === 3, 'the final status'); await until(() => h.receipts().some(r => r.delivery_id === d.delivery_id), 'the receipt'); await settle();
    // A stop can cut off the answer to a post, which then goes out again with its key.
    assert.deepEqual([...new Map(h.replies(thread).map(r => [r.idempotency_key, r.content.text])).values()], ['the finished result']);
    assert.deepEqual([...new Set(h.receipts().filter(r => r.delivery_id === d.delivery_id).map(r => `${r.state} ${r.note}`))], ['processed undefined']);
  });
}

/** For a harness made after it: every upload is refused, or gets no answer. Returns how many there were. */
function failUploads(t: TestContext, answer: 'refused' | 'unanswered'): () => number {
  const real = globalThis.fetch; let uploads = 0;
  t.after(() => { globalThis.fetch = real; });
  globalThis.fetch = (url, init) => {
    // No request of an upload reaches the hub, so none is under way while the clock moves.
    if (new URL(String(url)).pathname === '/v1/blob-capabilities') return Promise.resolve(new Response('{}', { status: 404 }));
    if (init?.method !== 'PUT') return real(url, init);
    uploads++;
    if (answer === 'refused') return Promise.resolve(new Response('{"error":{"code":"blob_unavailable"}}', { status: 503 }));
    return new Promise((_, reject) => init.signal!.addEventListener('abort', () => reject(new Error('aborted')), { once: true }));
  };
  return () => uploads;
}
for (const answer of ['refused', 'unanswered'] as const) for (const margin of [1, 20, 30]) for (const before of [5, 20]) {
  test(`the reply is out before the deadline although its upload is ${answer} (margin ${margin} s, the turn ends ${before} s before it)`, async t => {
    const uploads = failUploads(t, answer), h = await harness(t, { cfg: { idle: { settle_opaque_ms: '1h', settle_observable_ms: '2h', deadline_margin_ms: `${margin}s` } } });
    const { jobId, thread } = await launched(h);
    await settle(); h.clock.advance(DAY - (margin + before) * 1000); await settle();
    h.backend.finishTurn(jobId, 'x'.repeat(100 * 1024)); await until(() => uploads() > 0, 'the upload');
    h.backend.startTurn(jobId); h.backend.finishTurn(jobId, 'the second result');
    let left = 0;
    for (let n = 0; n < 2 * (before + 40) && h.statuses(jobId).length < 3; n++) {
      await tick(h, 500, 5);
      if (left || !h.log.entries.some(e => e.msg === 'turn text attachment upload failed')) continue;
      left = T0 + DAY - h.clock.now(); await until(() => h.replies(thread).length > 0, 'the reply');
    }
    assert.ok(left > margin * 1000, `${left} ms left`); await until(() => h.statuses(jobId).length === 3, 'the final status');
    assert.match(h.replies(thread)[0].content.text, /the full text could not be attached\]$/); assert.equal(h.replies(thread)[1]?.content.text, 'the second result');
  });
}

for (const what of ['stop', 'cancel'] as const) for (const answer of ['refused', 'unanswered'] as const) for (const waiting of [false, true]) {
  test(`a ${what} ends an upload that is ${answer} at once${waiting ? ', also when a follow-up waits for the session' : ''}`, async t => {
    const uploads = failUploads(t, answer), h = await harness(t), { d, jobId, thread } = await launched(h); await settle();
    // The clock does not move. A daemon that waits for it could not stop at the end of the test either.
    const soon = (cond: () => boolean, name: string) => until(cond, name).catch(err => { h.daemon.crash(); throw err; });
    h.backend.finishTurn(jobId, 'x'.repeat(100 * 1024)); await until(() => uploads() > 0, 'the upload');
    const m = message(thread, REQUESTER, 'next'), c = message(thread, REQUESTER, 'cancel');
    Object.assign(c.message, { kind: 'job_status', job_status: { job_id: jobId, sequence: 1, state: 'cancelled' } });
    if (waiting) { await h.push('delivery', m); await settle(); }
    let expected: string[] = [];
    if (what === 'cancel') { await h.push('delivery', c); await soon(() => h.statuses(jobId).length === 3, 'the final status'); expected = ['cancelled']; }
    else {
      let stopped = false; void h.daemon.stop().then(() => { stopped = true; }); await soon(() => stopped, 'the stop');
      await h.restart(); await until(() => h.replies(thread).length > 0, 'the reply');
      if (waiting) { h.backend.finishTurn(jobId, 'the second result'); await until(() => h.replies(thread).length > 1, 'the second reply'); expected = ['the second result']; }
    }
    await settle(); const [reply, ...rest] = h.sends().filter(s => s.thread_id === thread).slice(2);
    assert.match(reply.content.text, /the full text could not be attached\]$/); assert.deepEqual(rest.map(s => s.job_status?.state ?? s.content.text), expected);
    const receipts = (id: string) => [...new Set(h.receipts().filter(r => r.delivery_id === id).map(r => `${r.state} ${r.note ?? ''}`.trim()))];
    assert.deepEqual([receipts(d.delivery_id), receipts(m.delivery_id)], [['processed'], !waiting ? [] : what === 'cancel' ? ['failed session_ended'] : ['processed']]);
  });
}

test('a long reply is posted although its file is deleted on the hub before the ledger takes the turn', async t => {
  const real = globalThis.fetch; let gone = false; t.after(() => { globalThis.fetch = real; });
  globalThis.fetch = (url, init) => gone && /"turn-1\.md"/.test(String(init?.body)) ? Promise.resolve(new Response('{"error":{"code":"unknown_blob"}}', { status: 422 })) : real(url, init);
  const h = await harness(t), { d, jobId, thread } = await launched(h); await settle();
  const heal = failWrites(h, 'INSERT ON turns'), before = h.log.entries.length; h.backend.finishTurn(jobId, 'x'.repeat(100 * 1024));
  await until(() => h.log.entries.length > before, 'the first failure'); gone = true; heal(); await tick(h, 1000);
  await until(() => h.replies(thread).length > 0, 'the reply'); await until(() => h.receipts().some(r => r.delivery_id === d.delivery_id), 'the receipt');
  assert.match(h.replies(thread)[0].content.text, /the full text could not be attached\]$/); assert.equal(h.replies(thread)[0].attachments, undefined);
  h.backend.startTurn(jobId); h.backend.finishTurn(jobId, 'the second result'); await until(() => h.replies(thread).length > 1, 'the second reply');
  assert.deepEqual(h.replies(thread).slice(1).map(r => r.content.text), ['the second result']);
});

for (const answer of ['refused', 'unanswered'] as const) {
  test(`a cancel behind a follow-up also ends an upload that has not begun when it comes and is then ${answer}`, async t => {
    let go: (() => void) | undefined, held: Promise<void> | undefined, asked = 0;
    const uploads = failUploads(t, answer), backend = createFakeBackend(), start = backend.launch.bind(backend);
    backend.launch = async (...args) => { const s = await start(...args), activity = s.activity.bind(s); s.activity = async () => { if (held) { asked++; await held; } return activity(); }; return s; };
    const h = await harness(t, { backend }), { jobId, thread } = await launched(h); await settle();
    held = new Promise(resolve => { go = resolve; }); h.clock.advance(60_000); await until(() => asked > 0, 'the idle probe'); // The lane waits for the backend.
    h.backend.finishTurn(jobId, 'x'.repeat(100 * 1024)); await settle(); await h.push('delivery', message(thread, REQUESTER, 'next')); await settle();
    const c = message(thread, REQUESTER, 'cancel'); Object.assign(c.message, { kind: 'job_status', job_status: { job_id: jobId, sequence: 1, state: 'cancelled' } });
    await h.push('delivery', c); await settle(); assert.equal(uploads(), 0); held = undefined; go!(); // From here the clock does not move.
    await until(() => h.statuses(jobId).length === 3, 'the final status').catch(err => { h.daemon.crash(); throw err; });
    assert.deepEqual(h.sends().filter(s => s.thread_id === thread).slice(2).map(s => s.job_status?.state ?? /the full text could not be attached\]$/.test(s.content.text)), [true, 'cancelled']);
  });
}

for (const when of ['before the turn ends', 'during the upload'] as const) {
  test(`a follow-up that came ${when} is not sent to the backend while the launcher stops, but at the next start`, async t => {
    const uploads = failUploads(t, 'unanswered'), h = await harness(t), { d, jobId, thread } = await launched(h); await settle();
    const m = message(thread, REQUESTER, 'next'); m.message.priority = 'wake_idle';
    if (/before/.test(when)) { await h.push('delivery', m); await settle(); }
    h.backend.finishTurn(jobId, 'x'.repeat(100 * 1024)); await until(() => uploads() > 0, 'the upload');
    if (/during/.test(when)) { await h.push('delivery', m); await settle(); }
    let stopped = false; void h.daemon.stop().then(() => { stopped = true; });
    await until(() => stopped, 'the stop').catch(err => { h.daemon.crash(); throw err; });
    assert.equal(h.backend.sessions()[0].sent.length, 0); assert.deepEqual(h.inspect(l => l.inputs(jobId, ['buffered', 'sending', 'sent']).map(i => [i.deliveryId, i.state])), [[m.delivery_id, 'buffered']]);
    await h.restart(); await until(() => h.backend.sessions()[0].sent.length > 0, 'the follow-up'); h.backend.finishTurn(jobId, 'the second result');
    await until(() => h.replies(thread).length > 1, 'the second reply'); await until(() => h.receipts().some(r => r.delivery_id === m.delivery_id), 'its receipt'); await settle();
    assert.equal(h.backend.sessions()[0].sent.length, 1); assert.equal(h.replies(thread)[1].content.text, 'the second result');
    for (const id of [d.delivery_id, m.delivery_id]) assert.deepEqual([...new Set(h.receipts().filter(r => r.delivery_id === id).map(r => `${r.state} ${r.note ?? ''}`.trim()))], ['processed']);
  });
}

test('ten sessions with long results: two upload at once, and those that wait hold up no short reply, message, approval or cancel', async t => {
  let uploading = 0, most = 0, release!: () => void; const held = new Promise<void>(resolve => { release = resolve; }), send = globalThis.fetch;
  t.after(() => release()); // Before the harness stops its daemon, which waits for the uploads.
  t.mock.method(globalThis, 'fetch', async (url: Parameters<typeof fetch>[0], init?: RequestInit) => {
    if (init?.method !== 'PUT') return send(url, init);
    most = Math.max(most, ++uploading); try { await held; return await send(url, init); } finally { uploading--; }
  });
  const h = await harness(t, { cfg: { limits: { max_sessions: 12, max_open_sessions: 12 }, policies: { default: { backends: ['fake'], permission_modes: ['ask'], projects: ['repo'], max_sessions: 12, max_open_sessions: 12, launches_per_hour: 60 } } } });
  const jobs: Awaited<ReturnType<typeof launched>>[] = []; for (let n = 0; n < 10; n++) jobs.push(await launched(h));
  await settle(); const text = 'x'.repeat(1024 * 1024 + 1), turns = (n: number) => h.replies(jobs[n].thread).filter(r => r.metadata?.['launch.turn_id']);
  for (const { jobId } of jobs.slice(0, 9)) h.backend.finishTurn(jobId, text);
  await until(() => uploading === 2, 'two uploads'); h.backend.finishTurn(jobs[9].jobId, 'short');
  await until(() => turns(9).length === 1, 'the short reply'); assert.equal(turns(9)[0].content.text, 'short');
  // A waiting session takes its messages, asks for an approval, and is cancelled.
  const waiting = [0, 1, 2, 3, 4, 5, 6, 7, 8].filter(n => h.inspect(l => l.job(jobs[n].jobId)!.turns) === 0).slice(-2), [a, b] = waiting;
  const d = message(jobs[a].thread, REQUESTER, 'go on'); await h.push('delivery', d);
  await until(() => h.inspect(l => l.inputs(jobs[a].jobId, ['buffered']).length === 1), 'the stored message');
  const options = [{ id: 'allow', label: 'Allow once', grants: 'once' as const }, { id: 'deny', label: 'Deny', grants: 'deny' as const }];
  void h.backend.requestPermission(jobs[a].jobId, { requestId: 'p1', summary: 'Run', options, defaultOnExpiry: 'deny', permission: { kind: 'exec', backend_method: 'exec', scope: 'once', options, command: { line: 'make' },
    fidelity: { kind: 'enforced', command: 'line', paths: 'none', host: 'none' }, backend_raw: {} } });
  await until(() => h.sends().some(s => s.kind === 'approval_request' && s.thread_id === jobs[a].thread), 'the approval request');
  const cancel = message(jobs[b].thread, REQUESTER, 'stop'); cancel.message.kind = 'job_status'; cancel.message.job_status = { job_id: jobs[b].jobId, sequence: 1, state: 'cancelled' };
  await h.push('delivery', cancel); await until(() => h.statuses(jobs[b].jobId).some(s => s.state === 'cancelled'), 'the cancelled job');
  await until(() => turns(b).length === 1, 'the reply of the cancelled job'); assert.match(turns(b)[0].content.text, /the full text could not be attached\]$/);
  assert.equal(uploading, 2); release();
  await until(() => jobs.every((_, n) => turns(n).length === 1), 'every reply'); assert.equal(most, 2);
  for (let n = 0; n < 9; n++) if (n !== b) assert.equal(turns(n)[0].attachments?.length, 1);
  await until(() => h.backend.sessions().find(s => s.spec.jobId === jobs[a].jobId)!.sent.length === 1, 'the message that waited');
});

test('a stop while the outbox waits after a failed write ends at once, and the next start sends the post', async t => {
  const h = await harness(t), { d, jobId, thread } = await launched(h);
  await until(() => h.inspect(l => l.pendingOutbox(10, Number.MAX_SAFE_INTEGER).length === 0), 'running status acknowledged');
  const heal = failWrites(h, 'UPDATE ON outbox'); h.backend.finishTurn(jobId, 'the result');
  await until(() => outboxLines(h).length === 1, 'the failed write');
  let stopped = false; void h.daemon.stop().then(() => { stopped = true; });
  await until(() => stopped, 'the stop, without the clock moving');
  heal(); await h.restart(); await until(() => h.receipts().some(r => r.delivery_id === d.delivery_id), 'the receipt');
  assert.equal(new Set(h.replies(thread).map(r => r.idempotency_key)).size, 1);
});

test('an unattached job also ends in time when its reattach hangs, and at once when the launcher starts in the last minute', async t => {
  const h = await harness(t);
  const { jobId } = await launched(h);
  let hang = false;
  h.backend.reattach = () => hang ? new Promise(() => {}) : Promise.reject(new Error('fake backend unreachable'));
  await h.restart();
  hang = true;
  await tick(h); // The retry task now waits for ever.
  // The pass may still find the session, so the job is not ended at its margin but two minutes before its deadline.
  await tick(h, DAY - MARGIN - 30_000);
  while (T0 + DAY - h.clock.now() > 150_000) await tick(h);
  assert.deepEqual(h.statuses(jobId).map(s => s.state), ['accepted', 'running']);
  await tick(h); await until(() => h.statuses(jobId).some(s => s.state === 'failed'), 'the job of the hanging reattach');

  hang = false;
  const late = await launched(h);
  await h.daemon.stop();
  h.clock.advance(DAY - 59_000);
  await h.restart();
  await until(() => h.statuses(late.jobId).some(s => s.state === 'failed'), 'the job with less than a minute left');
  assert.deepEqual(h.statuses(late.jobId).at(-1)!.output, { error: 'outcome_unknown', reason: 'deadline' });
});

test('an ended job on a backend that never resumes is not looked up for ever', async t => {
  const h = await harness(t, { backend: createFakeBackend({ caps: { resume: 'none' } }) });
  const { jobId } = await launched(h);
  let calls = 0;
  h.backend.reattach = async () => { calls++; throw new Error('acp_reconnect_outcome_unknown: stdio owner unavailable'); };
  await h.restart();
  await tick(h, DAY - MARGIN); await tick(h);
  await until(() => h.statuses(jobId).some(s => s.state === 'failed'), 'failed job_status');
  await tick(h, DAY - 90_000); await tick(h);
  assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), true, 'kept for a day');
  await tick(h); await tick(h);
  assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), false);
  assert.deepEqual(h.log.entries.filter(e => e.msg === 'ended session given up').map(e => e.meta), [{ jobId, backend: 'fake' }]);
  const before = calls;
  for (let n = 0; n < 3; n++) await tick(h, 600_000);
  assert.equal(calls, before);
});

test('daemon idle clock parks at 2 s and settles at 4 s of logical time', async t => {
  const h = await harness(t, { cfg: {
    idle: { park_after: '2s', settle_opaque: '4s', settle_observable: '4s', check_every: '250ms', deadline_margin: '1s' },
  } });
  const { jobId } = await launched(h);
  h.backend.finishTurn(jobId, 'all done');
  await until(() => h.inspect(l => l.job(jobId)!.sessionKind === 'idle'), 'persisted idle turn');
  const start = h.clock.now();
  assert.equal(h.inspect(l => l.job(jobId)!.lastActivityAt), start);

  // Real I/O may take time, but the injected Clock stays fixed while we wait.
  // Unlike the wall-clock E2E ceiling, a park at 5 s or settle at 7 s cannot pass.
  h.clock.advance(0);
  await settle();
  h.clock.advance(1999);
  await settle();
  assert.equal(h.backend.sessions()[0].parks, 0, 'does not park before 2 s');
  assert.equal(h.backend.sessions()[0].settles, 0);
  h.clock.advance(1);
  await until(() => h.inspect(l => l.job(jobId)!.sessionKind === 'parked'), 'park at exactly 2 s');
  assert.equal(h.clock.now() - start, 2000);
  assert.equal(h.backend.sessions()[0].parks, 1);
  assert.equal(h.inspect(l => l.job(jobId)!.parkedAt), start + 2000);
  await settle();

  h.clock.advance(1999);
  await settle();
  assert.equal(h.backend.sessions()[0].settles, 0, 'does not settle before 4 s');
  h.clock.advance(1);
  await until(() => h.inspect(l => l.job(jobId)!.state === 'ended'), 'settle at exactly 4 s');
  assert.equal(h.clock.now() - start, 4000);
  assert.equal(h.backend.sessions()[0].settles, 1);
  assert.equal(h.backend.sessions()[0].parks, 1);
  await until(() => h.statuses(jobId).some(s => s.state === 'succeeded'), 'idle terminal report');
  const done = h.statuses(jobId).find(s => s.state === 'succeeded')!;
  const out = done.output as { ended: string; quiescence: string; turns: number };
  assert.equal(out.ended, 'idle_wrapup');
  assert.equal(out.quiescence, 'proven');
  assert.equal(out.turns, 1);
});

test('stop() posts offline presence and leaves open jobs for the next start', async t => {
  const h = await harness(t);
  const { jobId } = await launched(h);
  await until(() => h.presence().some(p => p.state === 'working'), 'working presence');
  const first = h.presence()[0];
  assert.equal(first.state, 'idle');
  assert.ok((first.capabilities as string[]).includes('launch:fake'));
  assert.ok((first.capabilities as string[]).includes('preset:fake/test'));
  assert.ok((first.capabilities as string[]).includes('host:test-host'));
  await h.daemon.stop();
  assert.equal(h.presence().at(-1)!.state, 'offline');
  assert.equal(h.inspect(l => l.job(jobId)!.state), 'running');
  assert.equal(h.backend.sessions()[0].settles, 0);
});

function run(args: string[]): Promise<{ code: number; stdout: string; stderr: string }> {
  const main = fileURLToPath(new URL('../src/main.ts', import.meta.url));
  return new Promise(resolve => {
    execFile(process.execPath, ['--disable-warning=ExperimentalWarning', main, ...args], { timeout: 60_000 }, (err, stdout, stderr) => {
      const code = err ? (typeof (err as { code?: unknown }).code === 'number' ? (err as { code: number }).code : 1) : 0;
      resolve({ code, stdout, stderr });
    });
  });
}

test('main check prints health JSON and exits 1 when a backend is unhealthy', async t => {
  const dir = mkdtempSync(join(tmpdir(), 'launcher-main-'));
  t.after(() => removeTree(dir));
  const credential = join(dir, 'credential');
  writePrivate(credential, 'vn_test_secret\n');
  const sick = join(dir, 'sick-plugin.mjs');
  writeFileSync(sick, `export default { id: 'sick', configSchema: {}, async create() { return { id: 'sick',
    async capabilities() { return { presets: [{ id: 'p1', provider: 'x', model: 'y' }], permissionModes: ['ask'] }; },
    async health() { return { ok: false, version: 'sick-2', degraded: ['bridge down'] }; } }; } };\n`);
  const base = { host: 'test-host', hub: { url: 'http://127.0.0.1:9', credential_file: credential }, state_dir: dir, projects: {} };
  const healthy = join(dir, 'healthy.json'), unhealthy = join(dir, 'unhealthy.json');
  writeFileSync(healthy, JSON.stringify({ ...base, backends: [{ id: 'fake', module: '../test/fake-backend-plugin.ts', config: {} }] }));
  writeFileSync(unhealthy, JSON.stringify({ ...base, backends: [{ id: 'fake', module: '../test/fake-backend-plugin.ts', config: {} }, { id: 'sick', module: sick, config: {} }] }));

  const ok = await run(['check', '--config', healthy]);
  assert.equal(ok.code, 0, ok.stderr);
  const okReport = JSON.parse(ok.stdout);
  assert.deepEqual(okReport.backends.map((b: { id: string; ok: boolean }) => [b.id, b.ok]), [['fake', true]]);
  assert.deepEqual(okReport.backends[0].presets, ['test']);

  const bad = await run(['check', '--config', unhealthy]);
  assert.equal(bad.code, 1);
  const report = JSON.parse(bad.stdout);
  assert.deepEqual(report.backends.map((b: { id: string; ok: boolean }) => [b.id, b.ok]), [['fake', true], ['sick', false]]);
  assert.equal(report.backends[1].version, 'sick-2');
  assert.deepEqual(report.backends[1].degraded, ['bridge down']);
  assert.deepEqual(report.backends[1].presets, ['p1']);
  assert.doesNotMatch(bad.stdout + bad.stderr, /vn_test_secret/);

  // A credential readable by others refuses to start, and usage errors exit 2.
  writePrivate(join(dir, 'loose'), 'x'); makePublicReadable(join(dir, 'loose'));
  writeFileSync(join(dir, 'loose.json'), JSON.stringify({ ...base, hub: { ...base.hub, credential_file: join(dir, 'loose') }, backends: [] }));
  const loose = await run(['check', '--config', join(dir, 'loose.json')]);
  assert.equal(loose.code, 2);
  assert.match(loose.stderr, /credential/);
  assert.equal((await run(['bogus'])).code, 2);
});

test('the systemd unit runs main.ts from the installed tree with the planned limits', () => {
  const unit = readFileSync(new URL('../systemd/vecnet-launcher.service', import.meta.url), 'utf8');
  assert.match(unit, /^ExecStart=\/usr\/bin\/node --disable-warning=ExperimentalWarning %h\/\.local\/share\/vecnet-launcher\/current\/launcher\/src\/main\.ts run --config %h\/\.config\/vecnet-launcher\/config\.json$/m);
  for (const line of ['Restart=on-failure', 'RestartSec=10', 'UMask=0077', 'MemoryMax=1G', 'After=network-online.target t3code.service', 'WantedBy=default.target']) {
    assert.match(unit, new RegExp(`^${line.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}$`, 'm'));
  }
});

test('permission prompts are classified against the session worktree recorded at launch, not the project repo root', async t => {
  const backend = createFakeBackend({ clock: fakeClock(T0) });
  const launch = backend.launch.bind(backend);
  backend.launch = async (spec, hooks, signal) => {
    const handle = await launch(spec, hooks, signal);
    (handle.ref.extra as Record<string, unknown>).workspace = `/worktrees/${spec.jobId}`;
    return handle;
  };
  const h = await harness(t, { backend });
  const { jobId } = await launched(h);
  const options = [{ id: 'allow', label: 'Allow once', grants: 'once' as const }, { id: 'deny', label: 'Deny', grants: 'deny' as const }];
  void h.backend.requestPermission(jobId, { requestId: 'p1', summary: 'Write in the main checkout', options, defaultOnExpiry: 'deny',
    permission: { kind: 'edit', backend_method: 'file/edit', scope: 'once', options, paths: [{ path: '/repo/file', access: 'write' }],
      fidelity: { kind: 'enforced', command: 'none', paths: 'enforced', host: 'none' }, backend_raw: {} } });
  await until(() => h.sends().some(s => s.kind === 'approval_request'), 'approval_request');
  const permission = h.sends().find(s => s.kind === 'approval_request')!.metadata!['launch.permission'] as
    { workspace_root: string; outside_workspace: unknown; paths: Array<{ in_workspace: boolean }> };
  assert.equal(permission.workspace_root, resolve(`/worktrees/${jobId}`));
  assert.equal(permission.outside_workspace, true);
  assert.equal(permission.paths[0].in_workspace, false);
});

test('a plugin approval wait reported through hooks.onEvent reaches the requester as a note', async t => {
  const h = await harness(t);
  const { jobId, thread } = await launched(h);
  h.backend.hookEvent(jobId, { type: 'progress', turnId: 'run-1', summary: 'waiting for approval in T3' });
  await until(() => h.replies(thread).some(r => /waiting for approval in T3/.test(r.content.text)), 'approval wait note');
});

test('the backend-unreachable note is sent after five minutes with no other event to wake the outbox', async t => {
  const h = await harness(t);
  const { jobId, thread } = await launched(h);
  h.backend.failReattach(1000);
  await h.restart();
  await settle();
  const before = h.sends().length;
  for (let i = 0; i < 11; i++) { h.clock.advance(30_000); await settle(20); }
  await until(() => h.replies(thread).some(r => r.content.text.startsWith('backend unreachable')), 'unreachable note sent');
  assert.equal(h.replies(thread).filter(r => r.content.text.startsWith('backend unreachable')).length, 1);
  assert.ok(h.sends().length > before);
  h.inspect(l => assert.equal(l.job(jobId)!.terminal, null));
});

test('deliver.push_branch pushes only the launch branch to the operator checkout\'s origin, running none of the workspace\'s hooks or remotes', async t => {
  const root = mkdtempSync(join(tmpdir(), 'launcher-push-'));
  t.after(() => removeTree(root));
  const git = (...args: string[]) => execFileSync('git', ['-c', 'user.name=t', '-c', 'user.email=t@example.invalid', '-c', 'commit.gpgsign=false', ...args], { encoding: 'utf8' }).trim();
  const bare = join(root, 'origin.git'), decoy = join(root, 'decoy.git'), repo = join(root, 'repo'), marker = join(root, 'hook-ran');
  git('init', '-q', '--bare', bare); git('init', '-q', '--bare', decoy);
  git('init', '-q', '-b', 'master', repo); writeFileSync(join(repo, 'f'), 'x'); git('-C', repo, 'add', 'f'); git('-C', repo, 'commit', '-qm', 'base');
  git('-C', repo, 'remote', 'add', 'origin', bare);
  const backend = createFakeBackend({ clock: fakeClock(T0) });
  const launchOriginal = backend.launch.bind(backend);
  backend.launch = async (spec, hooks, signal) => {
    const handle = await launchOriginal(spec, hooks, signal);
    const ws = join(root, `ws-${spec.jobId}`);
    git('clone', '-q', repo, ws); git('-C', ws, 'checkout', '-qb', spec.branch);
    // What an agent could plant: a hook, and a remote of its choosing.
    git('-C', ws, 'remote', 'set-url', 'origin', decoy);
    writeFileSync(join(ws, '.git', 'hooks', 'pre-push'), `#!/bin/sh\ntouch ${marker}\n`, { mode: 0o755 });
    (handle.ref.extra as Record<string, unknown>).workspace = ws;
    return handle;
  };
  const h = await harness(t, { backend, cfg: { projects: { repo: { repo_root: repo, base_ref: 'master' } } } });
  const { jobId, thread } = await launched(h, { deliver: { push_branch: true } });
  const control = message(thread, REQUESTER, 'settle');
  control.message.metadata['launch.control'] = 'settle';
  await h.push('delivery', control);
  await until(() => h.statuses(jobId).some(s => s.state === 'succeeded'), 'succeeded', 20_000);
  assert.equal((h.statuses(jobId).at(-1)!.output as { pushed: boolean }).pushed, true);
  assert.match(git('--git-dir', bare, 'show-ref'), new RegExp(`refs/heads/launch/${jobId}`));
  assert.equal(git('--git-dir', decoy, 'for-each-ref'), '');
  assert.throws(() => readFileSync(marker), /ENOENT/);
});

test('a purged event cursor is a durable recovery condition: the hook rejects, restarts refuse, and only --accept-cursor-gap resumes from the oldest cursor', async t => {
  const h = await harness(t);
  const log = memoryLog();
  const kv = new Map<string, string>();
  await assert.rejects(cursorPurgedHook({ set: (k, v) => { kv.set(k, v); } }, log, h.clock)({ oldestCursor: 'e1.500' }),
    (err: unknown) => err instanceof DaemonError && err.code === 'cursor_purged' && err.exitCode === RECOVERY_EXIT);
  assert.equal(JSON.parse(kv.get('recovery')!).oldest_cursor, 'e1.500');
  // The real daemon records it in its ledger; a restart then refuses to start.
  h.daemon.crash();
  h.inspect(l => l.kv('daemon').set('recovery', kv.get('recovery')!));
  await assert.rejects(h.restart(), (err: unknown) => err instanceof DaemonError && err.code === 'cursor_purged' && /--accept-cursor-gap/.test(err.message));
  await h.restart({ acceptCursorGap: true });
  h.inspect(l => { assert.equal(l.kv('daemon').get('recovery'), undefined); assert.equal(l.cursor(), 'e1.500'); });
  assert.match(startFailure(new DaemonError('cursor_purged', 'cursor_purged: fixed text', RECOVERY_EXIT)).line, /fixed text/);
  assert.equal(startFailure(new DaemonError('x', 'm', RECOVERY_EXIT)).code, RECOVERY_EXIT);
  assert.deepEqual(startFailure(new Error('/home/secret/path: vn_peer_x')), { line: 'launcher failed to start', code: 1 });
  const unit = readFileSync(new URL('../systemd/vecnet-launcher.service', import.meta.url), 'utf8');
  assert.match(unit, new RegExp(`^RestartPreventExitStatus=${RECOVERY_EXIT}$`, 'm'));
});

test('a pinned identity survives a hub 5xx or 429 at startup, but not a 401 or a different peer', async t => {
  const h = await harness(t);
  for (const status of [502, 503, 429]) await h.restart({ me: async () => { throw new HubError(status, 'whoami_failed'); } });
  await assert.rejects(h.restart({ me: async () => { throw new HubError(401, 'whoami_failed'); } }), (err: unknown) => err instanceof HubError && err.status === 401);
  await assert.rejects(h.restart({ me: async () => ({ kind: 'peer', peer_id: 'peer_01JD3Q2K8M4N6P8R0T2V4X6Z8E' }) }),
    (err: unknown) => err instanceof DaemonError && err.code === 'identity_changed');
});

test('requesters retired while the daemon was down are found by the first successful refresh after a failed startup refresh', async t => {
  const h = await harness(t);
  const { jobId, thread } = await launched(h);
  h.hub.setPeers([
    directoryEntry({ peer_id: LAUNCHER, name: 'launcher-test', kind: 'launcher' }),
    directoryEntry({ peer_id: 'peer_01JD3Q2K8M4N6P8R0T2V4X6Z8D', name: 'operator', kind: 'operator' }),
  ]);
  h.hub.failNext('/v1/peers', 401);
  await h.restart();
  await settle();
  assert.equal(h.backend.sessions()[0].interrupts, 0);
  await h.push('directory_updated', { change: 'updated', peer_id: LAUNCHER });
  await until(() => h.backend.sessions()[0].interrupts === 1, 'interrupt after the first good refresh');
  await until(() => h.replies(thread).some(r => /retired/.test(r.content.text)), 'retirement note');
  h.clock.advance(10 * 60_000);
  await until(() => h.statuses(jobId).some(s => s.state === 'cancelled'), 'cancelled requester_retired');
});


test('scoped backend modes honor the same configured policy union as global discovery', async t => {
  const h = await harness(t, { cfg: { policies: { default: { backends: ['fake'], permission_modes: ['read-only'], projects: ['repo'] } } },
    backend: createFakeBackend({ caps: { permissionModes: ['read-only', 'ask', 'auto', 'full-access'] } }) });
  await until(() => h.presence().length > 0, 'first discovery report');
  const tags = h.presence()[0].capabilities as string[];
  assert.deepEqual(tags.filter(x => x.startsWith('mode:')).sort(), ['mode:fake/read-only','mode:read-only']);
  const d = launch(h.clock.now(), { permission_mode: 'read-only' });
  await h.push('delivery', d);
  await until(() => h.launches() === 1, 'advertised read-only launch accepted');
});

test('the daemon routes on the path as requested, so a link out of ~/.config still goes to the operator', async t => {
  const home = realpathSync.native(mkdtempSync(join(tmpdir(), 'vl-daemon-home-')));
  t.after(() => removeTree(home));
  mkdirSync(join(home, '.config')); mkdirSync(join(home, 'dotfiles')); symlinkSync(join(home, 'dotfiles'), join(home, '.config', 'fish'));
  const h = await harness(t, { env: { HOME: home, VECNET_CODEX_BINDINGS: join(home, 'codex-bindings.json') }, cfg: { approvals: { to_operator: { presets: ['privileged'] } } } });
  const { jobId } = await launched(h);
  const options = [{ id: 'allow', label: 'Allow once', grants: 'once' as const }, { id: 'deny', label: 'Deny', grants: 'deny' as const }];
  void h.backend.requestPermission(jobId, { requestId: 'p1', summary: 'Write', options, defaultOnExpiry: 'deny',
    permission: { kind: 'edit', backend_method: 'file/edit', scope: 'once', options, paths: [{ path: '~/.config/fish/config.fish', access: 'write' }],
      fidelity: { kind: 'reported', command: 'none', paths: 'reported', host: 'none' }, backend_raw: {} } });
  await until(() => h.sends().some(s => s.kind === 'approval_request'), 'approval_request');
  assert.deepEqual(h.sends().find(s => s.kind === 'approval_request')!.recipients, [OPERATOR]);
});

const JOB_ENDS = "json_extract(NEW.data, '$.sessionKind') = 'ended'";
for (const restart of [false, true]) {
  test(`a settle whose end the ledger did not take ends the job once${restart ? ' after a restart' : ''}, with one receipt for the settle and one for later input`, async t => {
    const h = await harness(t), { jobId, thread } = await launched(h); h.backend.finishTurn(jobId, 'the result'); await until(() => h.replies(thread).length === 1, 'the reply');
    const heal = failWrites(h, 'UPDATE ON jobs', JOB_ENDS), control = message(thread, REQUESTER, 'settle'), late = message(thread, REQUESTER, 'go on');
    control.message.metadata = { 'launch.control': 'settle' }; await h.push('delivery', control); await until(() => h.backend.sessions()[0].settles === 1, 'the settle'); await h.push('delivery', late); await settle();
    await until(() => h.inspect(l => l.pendingOutbox(1, Number.MAX_SAFE_INTEGER)).length === 0, 'the receipt noted as sent'); // Else a restart posts it again, with the same key.
    assert.equal(h.statuses(jobId).length, 2); if (restart) await h.restart(); heal();
    for (let n = 0; n < 40 && h.statuses(jobId).length < 3; n++) { h.clock.advance(1000); await settle(10); }
    assert.deepEqual(h.statuses(jobId).slice(2).map(s => [s.state, (s.output as Record<string, unknown>).ended]), [['succeeded', 'settled']]);
    await until(() => h.receipts().filter(r => [control.delivery_id, late.delivery_id].includes(r.delivery_id)).length === 2, 'the receipts'); h.clock.advance(120_000); await settle();
    const of = (d: Delivery) => h.receipts().filter(r => r.delivery_id === d.delivery_id).map(r => [r.state, r.note]);
    assert.deepEqual([of(control), of(late)], [[['processed', undefined]], [['failed', 'session_ended']]]); assert.equal(h.statuses(jobId).length, 3); assert.equal(h.backend.sessions()[0].settles, 1);
  });
}
/** A settle or a cancel of the requester. */
function control(thread: string, jobId: string, what: 'settle' | 'cancel'): Delivery {
  const d = message(thread, REQUESTER, what);
  if (what === 'settle') d.message.metadata = { 'launch.control': 'settle' };
  else Object.assign(d.message, { kind: 'job_status', job_status: { job_id: jobId, sequence: 1, state: 'cancelled' } });
  return d;
}
const finals = (h: Harness, d: Delivery) => [...new Map(h.receipts().filter(r => r.delivery_id === d.delivery_id).map(r => [`${r.state} ${r.note}`, r])).keys()];
for (const how of ['a turn is unread after a restart', 'its first write failed'] as const) {
  test(`a settle that a cancel overtakes while ${how} has one final receipt, and so has the cancel`, async t => {
    const h = await harness(t), { jobId, thread } = await launched(h), first = control(thread, jobId, 'settle'), second = control(thread, jobId, 'cancel');
    if (how === 'its first write failed') {
      h.backend.finishTurn(jobId, 'the result'); await until(() => h.replies(thread).length === 1, 'the reply');
      const heal = failWrites(h, 'UPDATE ON jobs', `NEW.data LIKE '%"state":"settling"%'`); await h.push('delivery', first); await settle(); heal();
    } else {
      let slow = true; const reattach = h.backend.reattach.bind(h.backend);
      h.backend.reattach = async (...args) => {
        const r = await reattach(...args); if (r.found === 'none') return r;
        const turns = r.handle.turns.bind(r.handle);
        r.handle.turns = async function* (after, signal) { while (slow && !signal?.aborted) await settle(5); yield* turns(after, signal); }; return r;
      };
      h.daemon.crash(); h.backend.finishTurn(jobId, 'the result'); await h.restart();
      await h.push('delivery', first); await settle(); assert.deepEqual(finals(h, first), []); t.after(() => { slow = false; });
      // The cancel waits 10 s of the launcher's clock for the turn, which comes after two of them.
      await h.push('delivery', second); await tick(h, 2000); assert.equal(h.statuses(jobId).length, 2); slow = false; await until(() => h.replies(thread).length === 1, 'the reply');
    }
    if (how === 'its first write failed') await h.push('delivery', second);
    for (let n = 0; n < 40 && h.statuses(jobId).length < 3; n++) { h.clock.advance(1000); await settle(10); }
    assert.deepEqual(h.statuses(jobId).slice(2).map(x => x.state), ['cancelled']); await until(() => finals(h, first).length + finals(h, second).length === 2, 'the receipts'); await settle();
    assert.deepEqual([finals(h, first), finals(h, second)], [['processed undefined'], ['processed undefined']]); assert.deepEqual(h.replies(thread).map(r => r.content.text), ['the result']);
    assert.equal(h.inspect(l => l.queued(9).length), 0);
  });
}
/** Makes the nth ledger statement fail that a function of the launcher, named by `from`, asks for. Says whether there was one. */
function failNth(nth: number, from: RegExp) {
  const proto = DatabaseSync.prototype as unknown as Record<'prepare' | 'exec', (this: DatabaseSync, sql: string) => unknown>, own = { prepare: proto.prepare, exec: proto.exec }; let left = nth;
  for (const key of ['prepare', 'exec'] as const) proto[key] = function (sql) {
    if (left > 0 && !/^(?:COMMIT|ROLLBACK|RELEASE|SAVEPOINT|PRAGMA)/.test(sql) && from.test(new Error().stack!) && --left === 0) throw new Error('injected');
    return own[key].call(this, sql);
  };
  return { hit: () => left === 0, end() { Object.assign(proto, own); } };
}
for (const first of [1, 2, 3]) test(`one failed ledger call anywhere in the start of a job: it is started once and its result is posted once, or it fails and says so (every third call from ${first})`, { timeout: 120_000 }, async t => {
  let nth = first, failed = 0;
  for (; ; nth += 3) {
    const h = await harness(t), d = launch(h.clock.now()), jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id, fault = failNth(nth, /startJob|startAgain|startLaunch/);
    t.after(() => fault.end()); await h.push('delivery', d);
    try { await until(() => { h.clock.advance(1000); return h.statuses(jobId).length > 1; }, `the start with statement ${nth} failed`); } finally { fault.end(); }
    if (h.statuses(jobId)[1].state === 'failed') { failed++; assert.equal(h.launches(), 0, `statement ${nth}`); assert.equal((h.statuses(jobId)[1].output as Record<string, unknown>).error, 'backend_error'); }
    else {
      h.backend.finishTurn(jobId, 'the result'); await until(() => { h.clock.advance(1000); return h.replies(thread).length > 0; }, `the result with statement ${nth} failed`);
      for (let n = 0; n < 24 * 60 && h.statuses(jobId).length < 3; n++) { h.clock.advance(60_000); if (n % 10 === 0) await settle(5); }
      assert.deepEqual(h.statuses(jobId).slice(1).map(x => [x.state, (x.output as Record<string, unknown>).ended]), [['running', undefined], ['succeeded', 'idle_wrapup']], `statement ${nth}`);
      assert.equal(h.launches(), 1); assert.deepEqual(h.replies(thread).map(r => r.content.text), ['the result']);
    }
    await until(() => finals(h, d).length === 1, 'the receipt'); assert.equal(finals(h, d)[0], h.launches() ? 'processed undefined' : 'failed session_ended'); await h.daemon.stop();
    if (!fault.hit()) break;
  }
  assert.ok(nth > 10, `${nth} places`); assert.ok(failed <= 1, `${failed} failed`); // The branch is read and written before the backend is asked: two calls in a row.
});
/** A job whose turn has ended while the launcher was down, and whose backend cannot be asked for its session until `back()`. */
async function sessionAway(t: TestContext, caps: Partial<BackendCapabilities> = {}) {
  const h = await harness(t, { backend: createFakeBackend({ clock: fakeClock(T0), caps }) }), job = await launched(h), reattach = h.backend.reattach.bind(h.backend);
  h.daemon.crash(); h.backend.finishTurn(job.jobId, 'the result'); h.backend.reattach = async () => { throw new Error('unreachable'); }; await h.restart(); await settle();
  return { h, ...job, back() { h.backend.reattach = reattach; }, end: () => h.statuses(job.jobId).slice(2).map(x => [x.state, (x.output as Record<string, unknown>).ended ?? (x.output as Record<string, unknown>).error]) };
}
for (const seconds of [5, 40]) {
  test(`a settle while the backend is away for ${seconds} s behind a restart waits for the session, and posts the result of its finished turn`, async t => {
    const s = await sessionAway(t), { h, thread, jobId } = s, first = control(thread, jobId, 'settle'), second = control(thread, jobId, 'settle');
    await h.push('delivery', first); await tick(h, seconds * 500); await h.push('delivery', second); await tick(h, seconds * 500); assert.deepEqual([finals(h, first), finals(h, second), s.end()], [[], [], []]);
    if (seconds === 40) { await h.restart(); await settle(); } // The settle is in the ledger.
    s.back(); for (let n = 0; n < 60 && !s.end().length; n++) await tick(h, 2000, 5); assert.deepEqual(s.end(), [['succeeded', 'settled']]); assert.deepEqual(h.replies(thread).map(r => r.content.text), ['the result']);
    await until(() => [first, second, s.d].every(d => finals(h, d).length === 1), 'the receipts'); for (let n = 0; n < 5; n++) await tick(h, 60_000, 5);
    assert.deepEqual([first, second, s.d].map(d => finals(h, d)), [['processed undefined'], ['processed undefined'], ['processed undefined']]); assert.equal(s.end().length, 1); assert.equal(h.backend.sessions()[0].settles, 1);
  });
}
test('a settle that waits for its session is kept over a restart although the ledger did not take it at first', async t => {
  const s = await sessionAway(t), { h, thread, jobId } = s, heal = failWrites(h, 'INSERT ON kv', "NEW.key = 'ending'"), stop = control(thread, jobId, 'settle'); await h.push('delivery', stop); await settle(); await tick(h, 1000); heal();
  for (let n = 0; n < 8; n++) await tick(h, 5000, 5); await h.restart(); s.back(); for (let n = 0; n < 60 && !s.end().length; n++) await tick(h, 2000, 5);
  assert.deepEqual(s.end(), [['succeeded', 'settled']]); assert.deepEqual(h.replies(thread).map(r => r.content.text), ['the result']); await until(() => finals(h, stop).length > 0, 'the receipt'); assert.deepEqual(finals(h, stop), ['processed undefined']);
});
for (const how of ['the machine sleeps over the deadline', 'the launcher starts behind the deadline'] as const) {
  test(`a session that waits for a turn which never comes is settled for its deadline when ${how}`, async t => {
    const h = await harness(t), { jobId, thread } = await launched(h), now = h.clock.now; h.backend.setActivity(jobId, { turnRunning: false }); await tick(h, 1000);
    const d = message(thread, REQUESTER, 'for later', {}); d.message.priority = 'hold'; await h.push('delivery', d); await settle(); await tick(h, 30_000); // The idle clock then looks half a minute behind the last call.
    if (how === 'the machine sleeps over the deadline') h.clock.now = () => now() + 2 * DAY; // A timer does not count that time.
    else { h.daemon.crash(); h.clock.advance(2 * DAY); await h.restart(); await settle(); }
    for (let n = 0; n < 90 && h.statuses(jobId).length < 3; n++) await tick(h, 1000, 10);
    assert.deepEqual(h.statuses(jobId).slice(2).map(x => [x.state, (x.output as Record<string, unknown>).ended]), [['succeeded', 'deadline']]); assert.equal(h.backend.sessions()[0].settles, 1);
  });
}
test('a settle whose backend stays away ends with the job at its deadline, with one receipt', async t => {
  const s = await sessionAway(t), { h, thread, jobId } = s, stop = control(thread, jobId, 'settle'), late = message(thread, REQUESTER, 'go on'); await h.push('delivery', stop); await h.push('delivery', late); await until(() => finals(h, late).length > 0, 'the refusal');
  await untilDeadline(h, jobId, () => s.end().length > 0); const job = h.inspect(l => l.job(jobId)!); assert.ok(h.clock.now() < job.deadlineAt);
  assert.deepEqual(s.end(), [['failed', 'outcome_unknown']]); await until(() => finals(h, stop).length > 0, 'the receipt'); assert.deepEqual([finals(h, stop), finals(h, late)], [['processed undefined'], ['failed session_ended']]);
  s.back(); await until(() => { h.clock.advance(600_000); return h.backend.sessions()[0].settles === 1; }, 'the end of the late session'); assert.equal(s.end().length, 1);
});
for (const [name, what, caps, idle] of [['a cancel', 'cancel', {}, false], ['a settle of a session that cannot come back', 'settle', { resume: 'none' }, false], ['a settle of an idle session', 'settle', {}, true]] as Array<[string, 'settle' | 'cancel', Partial<BackendCapabilities>, boolean]>) {
  test(`${name} ends the job at once while the backend is away behind a restart`, async t => {
    const s = await sessionAway(t, caps), { h, thread, jobId } = s;
    if (idle) { s.back(); await until(() => { h.clock.advance(5000); return h.replies(thread).length === 1; }, 'the result'); await settle(); h.backend.reattach = async () => { throw new Error('unreachable'); }; await h.restart(); await settle(); }
    const d = control(thread, jobId, what); await h.push('delivery', d); await until(() => finals(h, d).length > 0, 'the receipt'); assert.deepEqual(s.end().map(([state]) => state), [what === 'cancel' ? 'cancelled' : 'succeeded']); assert.deepEqual(finals(h, d), ['processed undefined']);
  });
}
for (const resume of ['transcript', 'none'] as const) for (const turn of ['is over', 'runs'] as const) {
  test(`a stored cancel ends the job at once when the launcher starts again and the backend (resume: ${resume}) gives no answer, and its turn ${turn}`, async t => {
    const backend = createFakeBackend({ clock: fakeClock(T0), caps: { resume } }), launchIt = backend.launch.bind(backend), reattach = backend.reattach.bind(backend); let away = false; const gone = () => { if (away) throw new SettleUnfinished('connection_closed'); };
    backend.launch = async (...args) => { const x = await launchIt(...args), { settle: end, interrupt } = x; x.settle = async mode => { gone(); return end.call(x, mode); }; x.interrupt = async why => { gone(); return interrupt.call(x, why); }; return x; };
    backend.reattach = async (...args) => { gone(); return reattach(...args); };
    const h = await harness(t, { backend }), { d, jobId, thread } = await launched(h), stop = control(thread, jobId, 'cancel'); if (turn === 'is over') { backend.finishTurn(jobId, 'the result'); await until(() => h.replies(thread).length === 1, 'the reply'); }
    away = true; await h.push('delivery', stop); await tick(h, 3000, 20); assert.equal(h.statuses(jobId).length, 2); await until(() => h.inspect(l => l.pendingOutbox(1, Number.MAX_SAFE_INTEGER)).length === 0, 'the posts noted as sent');
    await h.restart(); await until(() => h.statuses(jobId).length > 2, 'the end'); assert.deepEqual(h.statuses(jobId).slice(2).map(x => x.state), ['cancelled']); const sent = backend.sessions()[0].sent.length;
    away = false; for (let n = 0; n < 4; n++) await tick(h, 30_000, 10); await until(() => finals(h, stop).length > 0 && finals(h, d).length > 0, 'the receipts');
    assert.deepEqual([finals(h, stop), finals(h, d)], [['processed undefined'], [turn === 'is over' ? 'processed undefined' : 'failed session_ended']]); assert.equal(h.statuses(jobId).length, 3);
    if (resume !== 'none') assert.deepEqual([backend.sessions()[0].settles, backend.sessions()[0].sent.length], [1, sent], 'the late session is ended, and nothing is sent to it');
  });
}
test('a stored cancel does not wait for the first check of its backend either, and the late session is ended', async t => {
  const { h, slow, running, restart, state } = await twoWaiting(t), { threadId } = state(running), stop = control(threadId, running, 'cancel');
  // The write of the end fails, so the cancel stays stored over the restart.
  const heal = failWrites(h, 'UPDATE ON jobs', "json_extract(NEW.data, '$.state') = 'settling'"); await h.push('delivery', stop); await until(() => /session (?:end not finished|cancel failed)/.test(h.log.text()), 'the first try'); await settle();
  h.daemon.crash(); heal(); assert.equal(state(running).terminal, null); const answer = await restart(); await until(() => state(running).terminal === 'cancelled', 'the end');
  answer(); await until(() => slow.sessions()[0].settles === 1, 'the end of the late session'); await until(() => !state(running).reattachPending, 'nothing left to ask for'); await until(() => h.statuses(running).length > 2 && finals(h, stop).length > 0, 'the posts');
  assert.deepEqual(h.statuses(running).slice(2).map(x => x.state), ['cancelled']); assert.deepEqual(finals(h, stop), ['processed undefined']);
});
test('a stored settle of an idle session waits for its backend behind a restart, and ends when that answers', async t => {
  const backend = createFakeBackend({ clock: fakeClock(T0) }), launchIt = backend.launch.bind(backend), reattach = backend.reattach.bind(backend); let away = false; const gone = () => { if (away) throw new SettleUnfinished('connection_closed'); };
  backend.launch = async (...args) => { const x = await launchIt(...args), end = x.settle; x.settle = async mode => { gone(); return end.call(x, mode); }; return x; }; backend.reattach = async (...args) => { gone(); return reattach(...args); };
  const h = await harness(t, { backend }), { jobId, thread } = await launched(h), stop = control(thread, jobId, 'settle'); backend.finishTurn(jobId, 'the result'); await until(() => h.replies(thread).length === 1, 'the reply');
  away = true; await h.push('delivery', stop); await tick(h, 3000, 20); await h.restart(); for (let n = 0; n < 6; n++) await tick(h, 60_000, 5); assert.deepEqual([h.statuses(jobId).length, finals(h, stop)], [2, []]);
  away = false; for (let n = 0; n < 4 && h.statuses(jobId).length < 3; n++) await tick(h, 30_000, 20); assert.deepEqual(h.statuses(jobId).slice(2).map(x => x.state), ['succeeded']); await until(() => finals(h, stop).length > 0, 'the receipt'); assert.equal(backend.sessions()[0].settles, 1);
});
for (const before of ['', 'a message, '] as const) {
  test(`a launcher that died while it ended a session which cannot come back: ${before}then a settle ends the job at once, with one receipt, also before the first check of the backend has ended`, async t => {
    const backend = createFakeBackend({ clock: fakeClock(T0), caps: { resume: 'none' } }), launchIt = backend.launch.bind(backend);
    backend.launch = async (...args) => { const x = await launchIt(...args); x.settle = () => new Promise(() => {}); return x; };
    const h = await harness(t, { backend }), { jobId, thread } = await launched(h), stop = control(thread, jobId, 'settle'), refused = [message(thread, REQUESTER, 'go on'), message(thread, REQUESTER, 'interrupt'), message(thread, REQUESTER, 'extend')];
    refused[1].message.metadata = { 'launch.control': 'interrupt' }; refused[2].message.metadata = { 'launch.control': 'extend' };
    h.backend.finishTurn(jobId, 'the result'); await until(() => h.replies(thread).length === 1, 'the reply');
    for (let n = 0; n < 180 && h.inspect(l => l.job(jobId)!.state) !== 'settling'; n++) await tick(h, 60_000, 3); assert.equal(h.inspect(l => l.job(jobId)!.state), 'settling');
    backend.reattach = async () => { throw new Error('acp_reconnect_outcome_unknown'); };
    // Behind that check the stored end goes on by itself.
    const { capabilities } = backend; let answer!: () => void, asked = false; const hold = new Promise<void>(resolve => { answer = resolve; }); t.after(() => answer());
    backend.capabilities = async () => { asked = true; await hold; return capabilities.call(backend); };
    const restarted = h.restart(); await until(() => asked, 'the backend asked'); h.clock.advance(10_000); await restarted; await settle(); assert.equal(h.statuses(jobId).length, 2);
    if (before) for (const d of refused) { await h.push('delivery', d); await until(() => finals(h, d).length === 1, 'the refusal'); assert.deepEqual(finals(h, d), ['failed session_ended']); }
    await h.push('delivery', stop); await until(() => h.statuses(jobId).length === 3, 'the end');
    assert.deepEqual([h.statuses(jobId)[2].state, (h.statuses(jobId)[2].output as Record<string, unknown>).ended], ['succeeded', 'settled']);
    answer(); for (let n = 0; n < 5; n++) await tick(h, 60_000, 5); assert.deepEqual(finals(h, stop), ['processed undefined']); assert.equal(h.statuses(jobId).length, 3); assert.equal(h.inspect(l => l.counts().open), 0);
  });
}
for (const what of ['settle', 'cancel'] as const) for (const fault of ['one write fails', 'the ledger fails', 'the launcher dies'] as const) {
  test(`a ${what} has one final receipt when ${fault} right behind the end of the job`, async t => {
    const h = await harness(t), { jobId, thread } = await launched(h), d = control(thread, jobId, what);
    h.backend.finishTurn(jobId, 'the result'); await until(() => h.replies(thread).length === 1, 'the reply');
    // Everything that the launcher would write for this delivery behind the end of its job.
    const later = "(SELECT json_extract(data, '$.state') FROM jobs WHERE json_extract(data, '$.jobId') = '" + jobId + "') = 'ended'";
    const heals = fault === 'one write fails' ? [failWrites(h, 'INSERT ON outbox', `NEW.key = 'vl.rc.${d.delivery_id}.processed' AND ${later}`)]
      : [failWrites(h, 'INSERT ON outbox', `NEW.key LIKE 'vl.rc.${d.delivery_id}%' AND ${later}`), failWrites(h, 'UPDATE ON ingress', later)];
    // The commit that ends the job writes both before it.
    await h.push('delivery', d); await until(() => h.inspect(l => l.job(jobId)!.state === 'ended'), 'the end'); await settle();
    // A post that the crash cuts off would go out again with its key.
    if (fault === 'the launcher dies') { await until(() => h.inspect(l => l.pendingOutbox(1, Number.MAX_SAFE_INTEGER)).length === 0, 'the posts noted as sent'); h.daemon.crash(); for (const heal of heals) heal(); await h.restart(); } else for (const heal of heals) heal();
    for (let n = 0; n < 5; n++) { h.clock.advance(30_000); await settle(10); }
    await until(() => finals(h, d).length > 0, 'the receipt'); await settle(); assert.deepEqual(finals(h, d), ['processed undefined']); assert.equal(h.statuses(jobId).length, 3);
    assert.equal(h.inspect(l => l.queued(9).length), 0);
  });
}
for (const what of ['interrupt', 'settle'] as const) {
  test(`${what === 'interrupt' ? 'an interrupt' : 'a settle'} that the backend answers only behind the deadline has one final receipt`, async t => {
    const backend = createFakeBackend({ clock: fakeClock(T0) }), launchIt = backend.launch.bind(backend); let answer = () => {}, asked = 0;
    backend.launch = async (...args) => { const x = await launchIt(...args), own = x[what].bind(x) as (...a: unknown[]) => Promise<never>; Object.assign(x, { [what]: async (...a: unknown[]) => { asked++; await new Promise<void>(resolve => { answer = resolve; }); return own(...a); } }); return x; };
    const h = await harness(t, { backend }), { jobId, thread } = await launched(h), d = message(thread, REQUESTER, what); d.message.metadata = { 'launch.control': what };
    await tick(h, h.inspect(l => l.job(jobId)!.deadlineAt) - 6 * 60_000 - h.clock.now()); await h.push('delivery', d); await until(() => asked > 0, 'the call to the backend');
    for (let n = 0; n < 90 && h.statuses(jobId).length < 3; n++) await tick(h, 5000, 5);
    assert.deepEqual(h.statuses(jobId).slice(2).map(x => x.output), [{ error: 'outcome_unknown', reason: 'deadline' }]); await until(() => finals(h, d).length > 0, 'the receipt');
    answer(); for (let n = 0; n < 5; n++) await tick(h, 5000); assert.deepEqual(finals(h, d), ['processed undefined']); assert.equal(h.inspect(l => l.queued(9).length), 0);
  });
}
for (const when of ['before the ledger works again', 'before the exit'] as const) {
  test(`a session that exited for good ends its job by itself, with its last result, also when a message came ${when}`, async t => {
    const h = await harness(t), { d, jobId, thread } = await launched(h), heal = failWrites(h, 'INSERT ON turns'), late = message(thread, REQUESTER, 'go on');
    h.backend.finishTurn(jobId, 'the result'); await settle(); if (when === 'before the exit') await h.push('delivery', late);
    h.backend.exitProcess(jobId, false); await settle(); if (when !== 'before the exit') await h.push('delivery', late); await settle(); const sent = h.backend.sessions()[0].sent.length; heal();
    for (let n = 0; n < 60 && h.statuses(jobId).length < 3; n++) { h.clock.advance(1000); await settle(10); }
    assert.deepEqual(h.statuses(jobId).slice(2).map(x => [x.state, (x.output as Record<string, unknown>).error]), [['failed', 'session_exited']]);
    assert.deepEqual(h.replies(thread).map(r => r.content.text), ['the result']); await until(() => finals(h, late).length > 0, 'the receipt'); h.clock.advance(120_000); await settle();
    assert.deepEqual([finals(h, d), finals(h, late)], [['processed undefined'], ['failed session_ended']]); assert.equal(h.backend.sessions()[0].sent.length, sent);
  });
}
for (const then of ['ends', 'runs on'] as const) {
  test(`a job whose wrap-up turn was overtaken by a message ends ${then === 'ends' ? 'when it is idle again' : 'at its deadline when that turn runs on'}`, async t => {
    const h = await harness(t), { jobId, thread } = await launched(h, { idle: { wrapup_turn: true } }), deadline = h.inspect(l => l.job(jobId)!.deadlineAt);
    const sent = () => h.backend.sessions()[0].sent.length, more = message(thread, REQUESTER, 'wait, more'); more.message.priority = 'wake_idle';
    h.backend.finishTurn(jobId, 'one'); await until(() => h.replies(thread).length === 1, 'the first reply');
    for (let n = 0; n < 180 && !sent(); n++) await tick(h, 60_000, 3); assert.equal(sent(), 1, 'the wrap-up turn');
    await h.push('delivery', more); await settle(20); h.backend.finishTurn(jobId, 'wrapped'); await until(() => sent() === 2, 'the message');
    if (then === 'ends') { h.backend.finishTurn(jobId, 'more done'); await until(() => h.replies(thread).length === 3, 'the last reply'); }
    if (then === 'ends') for (let n = 0; n < 180 && h.statuses(jobId).length < 3; n++) await tick(h, 60_000, 3); else await untilDeadline(h, jobId, () => h.statuses(jobId).length > 2);
    assert.deepEqual(h.statuses(jobId).slice(2).map(x => [x.state, (x.output as Record<string, unknown>).ended]), [['succeeded', then === 'ends' ? 'idle_wrapup' : 'deadline']]);
    assert.ok(h.inspect(l => l.job(jobId)!.endedAt!) < deadline); assert.equal(sent(), 2); await until(() => finals(h, more).length === 1, 'the receipt');
  });
}
/** An idle job whose wrap-up prompt is on its way when the launcher dies. `had`: the backend took the prompt before that. */
async function diesWrappingUp(t: TestContext, had: boolean, parked = false) {
  const backend = createFakeBackend({ clock: fakeClock(T0) }), launchIt = backend.launch.bind(backend); let asked = false;
  backend.launch = async (...args) => { const x = await launchIt(...args), send = x.send.bind(x); x.send = async (...input) => { asked = true; if (had) await send(...input); return new Promise(() => {}); }; return x; };
  const h = await harness(t, { backend, ...(parked ? {} : { cfg: { idle: { park_after_ms: '10h', settle_opaque_ms: '1h', settle_observable_ms: '1h', check_every_ms: '60s', deadline_margin_ms: '5m' } } }) });
  const job = await launched(h, { idle: { wrapup_turn: true } }), { jobId, thread } = job, session = () => h.backend.sessions()[0]; h.backend.finishTurn(jobId, 'the result'); await until(() => h.replies(thread).length === 1, 'the reply');
  for (let n = 0; n < 180 && !asked; n++) await tick(h, 60_000, 3); assert.ok(asked, 'the wrap-up prompt'); assert.deepEqual([session().parks, session().sent.length], [parked ? 1 : 0, had ? 1 : 0]);
  return { h, ...job, session, end: () => h.statuses(jobId).slice(2).map(x => [x.state, (x.output as Record<string, unknown>).ended, (x.output as Record<string, unknown>).summary]),
    /** The next 90 s, in which the lane takes its session back and the idle clock looks again. */
    async soon(done: () => boolean) { for (let n = 0; n < 90 && !done(); n++) await tick(h, 1000, 3); assert.ok(done()); } };
}
for (const [name, had, parked] of [['before the backend has the wrap-up prompt', false, false], ['before it, and the session was parked', false, true], ['behind it', true, false], ['behind it, and the session was parked', true, true]] as const) {
  test(`a launcher that dies ${name} asks for the summary once and ends the job with it`, async t => {
    const s = await diesWrappingUp(t, had, parked), { h, jobId, thread } = s; await h.restart(); await s.soon(() => s.session().sent.length === 1 && s.session().state.kind === 'turn_running');
    await tick(h, 90_000); assert.deepEqual([s.end(), s.session().sent.length], [[], 1], 'the job waits for that turn'); h.backend.finishTurn(jobId, 'the summary');
    await s.soon(() => s.end().length > 0); assert.deepEqual(s.end(), [['succeeded', 'idle_wrapup', 'the summary']]); await settle();
    assert.deepEqual([h.replies(thread).map(r => r.content.text), s.session().sent.length], [['the result', 'the summary'], 1]);
  });
}
test('a wrap-up turn that ended while the launcher was down is read, and not asked for again', async t => {
  const s = await diesWrappingUp(t, true), { h, jobId, thread } = s; h.daemon.crash(); h.backend.finishTurn(jobId, 'the summary'); await h.restart(); await s.soon(() => s.end().length > 0);
  assert.deepEqual([s.end(), h.replies(thread).map(r => r.content.text), s.session().sent.length], [[['succeeded', 'idle_wrapup', 'the summary']], ['the result', 'the summary'], 1]);
});
for (const then of ['a message', 'a settle'] as const) for (const when of ['while the launcher is down', '3 s after its start'] as const) {
  test(`${then} that comes ${when} is answered soon when the launcher died before the backend had the wrap-up prompt`, async t => {
    const s = await diesWrappingUp(t, false), { h, jobId, thread } = s, d = then === 'a settle' ? control(thread, jobId, 'settle') : message(thread, REQUESTER, 'one more thing');
    if (when === 'while the launcher is down') { h.daemon.crash(); await h.restart(); await h.push('delivery', d); } else { await h.restart(); for (let n = 0; n < 3; n++) await tick(h, 1000, 3); await h.push('delivery', d); }
    if (then === 'a message') {
      await s.soon(() => s.session().state.kind === 'turn_running'); h.backend.finishTurn(jobId, 'the summary'); await s.soon(() => s.session().sent.length === 2 || s.session().state.kind === 'turn_running' || finals(h, d).length > 0);
      if (!finals(h, d).length) h.backend.finishTurn(jobId, 'the answer'); await s.soon(() => finals(h, d).length > 0); assert.deepEqual(finals(h, d), ['processed undefined']);
      assert.equal(s.session().sent.flatMap(x => x.items).filter(i => i.text.includes('one more thing')).length, 1);
    } else { if (s.session().state.kind === 'turn_running') h.backend.finishTurn(jobId, 'the summary'); await s.soon(() => finals(h, d).length > 0); assert.deepEqual([finals(h, d), s.end().map(x => x[1])], [['processed undefined'], ['settled']]); }
    for (let n = 0; n < 180 && !s.end().length; n++) await tick(h, 60_000, 3); assert.equal(s.end().length, 1); assert.equal(s.end()[0][0], 'succeeded');
  });
}
test('a wrap-up turn is noted as done together with its result, so no failed write behind it keeps the job open', async t => {
  const h = await harness(t), { jobId, thread } = await launched(h, { idle: { wrapup_turn: true } }); h.backend.finishTurn(jobId, 'the result'); await until(() => h.replies(thread).length === 1, 'the reply');
  const sent = () => h.backend.sessions()[0].sent.length; for (let n = 0; n < 180 && !sent(); n++) await tick(h, 60_000, 3);
  const heal = failWrites(h, 'INSERT ON kv', `NEW.key = 'wrapup' AND NEW.value LIKE '%"done"%'`); h.backend.finishTurn(jobId, 'the summary'); await settle(40); heal();
  for (let n = 0; n < 60 && h.statuses(jobId).length < 3; n++) await tick(h, 1000, 3);
  assert.deepEqual(h.statuses(jobId).slice(2).map(x => [(x.output as Record<string, unknown>).ended, (x.output as Record<string, unknown>).summary]), [['idle_wrapup', 'the summary']]); assert.deepEqual(h.replies(thread).map(r => r.content.text), ['the result', 'the summary']);
});
test('a cancel does not wait behind replies that may answer a question whose post the hub has not answered', async t => {
  let hold = false; const posts: Array<() => void> = []; t.after(() => { hold = false; for (const answer of posts) answer(); }); // Before the launcher stops.
  const h = await harness(t, { answered: async (req, res) => { if (hold && req.metadata?.['launch.question']) await new Promise<void>(resolve => posts.push(resolve)); return res; } });
  const { jobId, thread } = await launched(h); hold = true;
  void h.backend.ask(jobId, { requestId: 'q1', blocking: true, questions: [{ id: 'a', text: 'Which?', options: [], allowOther: true, secret: false }] }).catch(() => {}); await until(() => posts.length === 1, 'the post');
  const replies = [1, 2, 3, 4].map(n => { const d = message(thread, REQUESTER, `reply ${n}`); d.message.in_reply_to = 'msg_unknown'; return d; }), stop = control(thread, jobId, 'cancel');
  for (const d of replies) await h.push('delivery', d); await settle(); assert.equal(h.backend.sessions()[0].sent.length, 0);
  await h.push('delivery', stop); await until(() => h.inspect(l => l.job(jobId)!.state === 'ended'), 'the end'); for (const answer of posts) answer();
  await until(() => [stop, ...replies].every(d => finals(h, d).length === 1), 'the receipts'); assert.deepEqual(finals(h, stop), ['processed undefined']);
});
test('a cancel that is stored has no failed receipt when the write of its receipt fails', async t => {
  const backend = createFakeBackend({ clock: fakeClock(T0) }), launchIt = backend.launch.bind(backend); let refused = 0;
  backend.launch = async (...args) => { const x = await launchIt(...args), end = x.settle.bind(x); x.settle = async mode => { if (!refused++) throw new Error('busy'); return end(mode); }; return x; };
  const h = await harness(t, { backend }), { jobId, thread } = await launched(h), d = control(thread, jobId, 'cancel');
  const heal = failWrites(h, 'INSERT ON outbox', `NEW.key = 'vl.rc.${d.delivery_id}.processed'`); await h.push('delivery', d); await settle(); heal();
  for (let n = 0; n < 60 && h.statuses(jobId).length < 3; n++) { h.clock.advance(1000); await settle(10); }
  assert.deepEqual(h.statuses(jobId).slice(2).map(x => x.state), ['cancelled']); await until(() => finals(h, d).length > 0, 'the receipt'); assert.deepEqual(finals(h, d), ['processed undefined']);
});
test('a launcher that dies between the end of the session and its record reports the end that was asked for, not an unknown outcome', async t => {
  const h = await harness(t), { jobId, thread } = await launched(h); h.backend.finishTurn(jobId, 'the result'); await until(() => h.replies(thread).length === 1, 'the reply');
  const heal = failWrites(h, 'INSERT ON kv', "NEW.key = 'ending' AND json_extract(NEW.value, '$.result') IS NOT NULL"), healJob = failWrites(h, 'UPDATE ON jobs', JOB_ENDS);
  const control = message(thread, REQUESTER, 'settle'); control.message.metadata = { 'launch.control': 'settle' };
  await h.push('delivery', control); await until(() => h.backend.sessions()[0].settles === 1, 'the settle'); await settle(); h.daemon.crash(); heal(); healJob(); await h.restart();
  await until(() => h.statuses(jobId).length === 3, 'the final status'); assert.deepEqual([h.statuses(jobId)[2].state, (h.statuses(jobId)[2].output as Record<string, unknown>).ended], ['succeeded', 'settled']);
  await until(() => h.receipts().some(r => r.delivery_id === control.delivery_id), 'the receipt'); assert.deepEqual(h.receipts().filter(r => r.delivery_id === control.delivery_id).map(r => r.state), ['processed']);
});

for (const resume of ['transcript', 'none'] as const) for (const times of [1, 2]) for (const row of ['done', 'still queued'] as const) {
  if (times === 2 && row === 'still queued') continue; // The second would wait behind it.
  test(`a settle whose end the ledger refused goes on when the launcher dies before its next try (resume: ${resume}, ${times === 2 ? 'sent twice' : 'sent once'}, its delivery is ${row})`, async t => {
    const h = await harness(t, { backend: createFakeBackend({ clock: fakeClock(T0), caps: { resume } }) }), { jobId, thread } = await launched(h); h.backend.finishTurn(jobId, 'the result'); await until(() => h.replies(thread).length === 1, 'the reply');
    const stops = Array.from({ length: times }, () => control(thread, jobId, 'settle')), queued = () => h.inspect(l => l.queued(9).length);
    const heals = [failWrites(h, 'INSERT ON kv', "NEW.key = 'ending'"), ...(row === 'done' ? [] : [failWrites(h, 'INSERT ON ingress', "json_extract(NEW.data, '$.state') <> 'queued'")])];
    for (const d of stops) { await h.push('delivery', d); await until(() => h.inspect(l => l.kv(`lane:${jobId}`).get(`control:${d.delivery_id}`)) !== undefined && (row !== 'done' || queued() === 0), 'the claim'); }
    await settle(); assert.deepEqual([h.inspect(l => l.kv(`lane:${jobId}`).get('ending')), h.statuses(jobId).length, queued()], [undefined, 2, row === 'done' ? 0 : 1]); await until(() => h.inspect(l => l.pendingOutbox(1, Number.MAX_SAFE_INTEGER)).length === 0, 'the posts noted as sent');
    h.daemon.crash(); for (const heal of heals) heal(); if (resume === 'none') h.backend.reattach = async () => { throw new Error('acp_reconnect_outcome_unknown'); };
    await h.restart(); await tick(h, 15_000); await until(() => h.statuses(jobId).length > 2, 'the end of the job'); await until(() => stops.every(d => finals(h, d).length > 0), 'the receipts'); for (let n = 0; n < 5; n++) await tick(h, 60_000, 5);
    assert.deepEqual(h.statuses(jobId).slice(2).map(x => [x.state, (x.output as Record<string, unknown>).ended]), [['succeeded', 'settled']]); assert.deepEqual(stops.map(d => finals(h, d)), stops.map(() => ['processed undefined']));
    assert.deepEqual([h.backend.sessions()[0].settles, queued(), h.inspect(l => l.counts().open)], [resume === 'none' ? 0 : 1, 0, 0]);
  });
}
test('a settle that the backend refused is not taken up again behind a restart: its requester was told that it failed', async t => {
  const backend = createFakeBackend({ clock: fakeClock(T0) }), launchIt = backend.launch.bind(backend); backend.launch = async (...args) => { const x = await launchIt(...args); x.settle = async () => { throw new Error('busy'); }; return x; };
  const h = await harness(t, { backend }), { jobId, thread } = await launched(h), stop = control(thread, jobId, 'settle'); backend.finishTurn(jobId, 'the result'); await until(() => h.replies(thread).length === 1, 'the reply');
  await h.push('delivery', stop); await until(() => finals(h, stop).length > 0, 'the receipt'); assert.deepEqual(finals(h, stop), ['failed internal_error']);
  await h.restart(); for (let n = 0; n < 3; n++) await tick(h, 60_000, 10); assert.deepEqual([h.statuses(jobId).length, backend.sessions()[0].settles, h.inspect(l => l.job(jobId)!.state)], [2, 0, 'running']);
});

/** What `vecnet repair` reads before it restarts the launcher. */
function restartStatus(h: Harness): { sessions: number; written_at: number; pid: number; process_start: string } {
  return JSON.parse(readFileSync(join(h.dir, 'status.json'), 'utf8'));
}
const endsWithLauncher = () => createFakeBackend({ caps: { resume: 'none' } });

test('the status file counts the sessions that a restart ends, at each change and at least every 30 s', async t => {
  const h = await harness(t, { backend: endsWithLauncher() });
  assert.equal(restartStatus(h).sessions, 0);
  assert.equal(restartStatus(h).pid, process.pid);
  if (process.platform === 'linux') {
    const stat = readFileSync('/proc/self/stat', 'utf8');
    assert.equal(restartStatus(h).process_start, stat.slice(stat.lastIndexOf(')') + 2).split(' ')[19]);
  }
  if (process.platform !== 'win32') assert.equal(statSync(join(h.dir, 'status.json')).mode & 0o7777, 0o600);
  const { jobId } = await launched(h);
  assert.equal(restartStatus(h).sessions, 1);
  const before = restartStatus(h).written_at;
  await tick(h);
  assert.equal(restartStatus(h).written_at, before + 30_000);
  assert.equal(restartStatus(h).sessions, 1);
  // The next process has not this session, and nothing is left to end.
  h.backend.failReattach(1);
  await h.restart();
  assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), true);
  assert.equal(restartStatus(h).sessions, 0);
});

test('a session that the backend can resume does not count for a restart', async t => {
  const h = await harness(t);
  await launched(h);
  assert.equal(restartStatus(h).sessions, 0);
});

test('a drain file holds back a new job, at most 60 s, and only one for this process', async t => {
  const h = await harness(t, { backend: endsWithLauncher() });
  const drain = (pid: number, at: number) => writePrivate(join(h.dir, 'drain.json'), JSON.stringify({ schema: 1, pid, written_at: at }));
  const waits = async () => {
    const d = launch(h.clock.now()), jobId = d.message.metadata['vecnet.job_id'] as string;
    await h.push('delivery', d); await settle();
    return { jobId, held: h.statuses(jobId).length === 0 };
  };
  drain(process.pid, h.clock.now());
  const first = await waits();
  assert.equal(first.held, true);
  assert.equal(restartStatus(h).sessions, 0, 'a job that waits is not running');
  for (let n = 0; n < 59; n++) { h.clock.advance(1000); await settle(0); }
  assert.equal(h.statuses(first.jobId).length, 0);
  for (let n = 0; n < 2; n++) { h.clock.advance(1000); await settle(0); }
  await until(() => h.statuses(first.jobId).some(s => s.state === 'running'), 'the job after the drain');
  assert.equal(restartStatus(h).sessions, 1);
  drain(process.pid + 1, h.clock.now());
  const other = await waits();
  await until(() => h.statuses(other.jobId).some(s => s.state === 'running'), 'a drain for another process');
});

/** Returns the numbers of sessions that status files name from now on. */
function writtenNumbers(t: TestContext, h: Harness): number[] {
  const numbers: number[] = [], rename = fs.renameSync;
  fs.renameSync = (from, to) => {
    if (to === join(h.dir, 'status.json')) numbers.push(JSON.parse(readFileSync(from, 'utf8')).sessions);
    rename(from, to);
  };
  syncBuiltinESMExports();
  t.after(() => { fs.renameSync = rename; syncBuiltinESMExports(); });
  return numbers;
}

for (const drained of [false, true]) {
  test(`200 launches at a cap of 3 ${drained ? 'while a drain is asked for' : 'at once'}: the number never holds one that is refused`, async t => {
    const h = await harness(t, { backend: endsWithLauncher(), cfg: {
      policies: { default: { backends: ['fake'], permission_modes: ['ask'], projects: ['repo'], max_sessions: 3, max_open_sessions: 3, launches_per_hour: 1000 } } } });
    const numbers = writtenNumbers(t, h), drain = join(h.dir, 'drain.json');
    if (drained) writePrivate(drain, JSON.stringify({ schema: 1, pid: process.pid, written_at: h.clock.now() }));
    const requests = Array.from({ length: 200 }, () => launch(h.clock.now()));
    await Promise.all(requests.map(d => h.push('delivery', d)));
    if (drained) {
      await settle();
      assert.equal(h.sends().length, 0);
      for (let n = 0; n < 5; n++) { h.clock.advance(1000); await settle(0); }
      assert.deepEqual(numbers, [], 'the jobs that wait are not announced');
      rmSync(drain);
      for (let n = 0; n < 2; n++) { h.clock.advance(1000); await settle(0); }
    }
    const ids = requests.map(d => d.message.metadata['vecnet.job_id'] as string);
    const reports = () => { const by = new Map<string, string[]>(); for (const s of h.statuses()) by.set(s.job_id, [...by.get(s.job_id) ?? [], s.state]); return by; };
    // The hub closes a connection that was idle for 5 s, as after 200 slow requests.
    // The post that finds it closed is sent again when the clock moves on.
    const moving = setInterval(() => h.clock.advance(1000), 200);
    try { await until(() => { const by = reports(); return ids.every(id => ['running', 'failed'].includes(by.get(id)?.at(-1) ?? '')); }, 'an answer to each request', 60_000); }
    finally { clearInterval(moving); }
    const answers = [...reports().values()].map(states => states.join());
    assert.equal(answers.filter(a => a === 'accepted,running').length, 3);
    assert.equal(answers.filter(a => a === 'failed').length, 197);
    assert.equal(h.launches(), 3);
    assert.deepEqual([...new Set(numbers)], [1, 2, 3], 'each session is announced once, and nothing else');
  });
}

test('a drain asked for while a job is announced holds that job back too', async t => {
  const h = await harness(t, { backend: endsWithLauncher() }), rename = fs.renameSync, drain = join(h.dir, 'drain.json');
  let announced = 0;
  // The repair asks when the launcher has looked already, and reads the number after that.
  fs.renameSync = (from, to) => {
    if (to === join(h.dir, 'status.json') && JSON.parse(readFileSync(from, 'utf8')).sessions === 1 && announced++ === 0) {
      writePrivate(drain, JSON.stringify({ schema: 1, pid: process.pid, written_at: h.clock.now() }));
    }
    rename(from, to);
  };
  syncBuiltinESMExports();
  t.after(() => { fs.renameSync = rename; syncBuiltinESMExports(); });
  const d = launch(h.clock.now()), jobId = d.message.metadata['vecnet.job_id'] as string;
  await h.push('delivery', d); await settle();
  assert.equal(announced, 1);
  assert.equal(h.statuses(jobId).length, 0); assert.equal(h.launches(), 0);
  assert.equal(restartStatus(h).sessions, 0);
  rmSync(drain);
  for (let n = 0; n < 2; n++) { h.clock.advance(1000); await settle(0); }
  await until(() => h.statuses(jobId).some(s => s.state === 'running'), 'the job after the drain');
});

test('a drain file from the future counts only within 5 s, the difference of two clock readings', async t => {
  const h = await harness(t, { backend: endsWithLauncher() });
  const ask = (at: number) => writePrivate(join(h.dir, 'drain.json'), JSON.stringify({ schema: 1, pid: process.pid, written_at: at }));
  ask(h.clock.now() + 3_600_000);
  await launched(h); // The clock was set back an hour: the request would hold for that hour.
  ask(h.clock.now() + 2000);
  const d = launch(h.clock.now());
  await h.push('delivery', d); await settle();
  assert.equal(h.statuses(d.message.metadata['vecnet.job_id'] as string).length, 0);
});

test('a session that ends is taken off the number at once', async t => {
  const h = await harness(t, { backend: endsWithLauncher() });
  const { jobId } = await launched(h), at = h.clock.now();
  assert.equal(restartStatus(h).sessions, 1);
  h.backend.exitProcess(jobId, false);
  await until(() => h.statuses(jobId).some(s => ['failed', 'succeeded', 'cancelled'].includes(s.state)), 'the end');
  await settle();
  assert.equal(h.clock.now(), at, 'not by the write of every 30 s');
  assert.equal(restartStatus(h).sessions, 0);
});

test('a job from before the start is not launched while a repair is about to restart the launcher', async t => {
  const { h, slow, accepted, restart, state } = await twoWaiting(t, { resume: 'none' }), launchSlow = slow.launch.bind(slow);
  slow.reattach = async () => { throw new Error('away'); };
  let launches = 0; slow.launch = (...args) => { launches++; return launchSlow(...args); };
  const answer = await restart(), drain = join(h.dir, 'drain.json');
  writePrivate(drain, JSON.stringify({ schema: 1, pid: process.pid, written_at: h.clock.now() }));
  const numbers = writtenNumbers(t, h);
  answer(); await until(() => numbers.length >= 2, 'announced and taken back'); await settle();
  assert.equal(launches, 0); assert.equal(state(accepted).state, 'accepted'); assert.equal(state(accepted).terminal, null);
  assert.deepEqual(numbers.slice(0, 2), [1, 0]); assert.equal(restartStatus(h).sessions, 0);
  rmSync(drain); await tick(h); await tick(h);
  await until(() => h.statuses(accepted).some(s => s.state === 'running'), 'launched after the drain');
  assert.equal(launches, 1); assert.equal(restartStatus(h).sessions, 1);
});

test('a job that a drain held back is accepted by the launcher that starts next', async t => {
  const h = await harness(t, { backend: endsWithLauncher() });
  writePrivate(join(h.dir, 'drain.json'), JSON.stringify({ schema: 1, pid: process.pid, written_at: h.clock.now() }));
  const d = launch(h.clock.now()), jobId = d.message.metadata['vecnet.job_id'] as string;
  await h.push('delivery', d); await settle();
  assert.equal(h.statuses(jobId).length, 0);
  await h.restart();
  await until(() => h.statuses(jobId).some(s => s.state === 'running'), 'the held job');
  assert.equal(h.launches(), 1);
});

test('the note about a lost session of a backend without resume promises no reattach', async t => {
  const h = await harness(t, { backend: endsWithLauncher() });
  const { thread } = await launched(h);
  h.backend.failReattach(100);
  await h.restart();
  for (let n = 0; n < 11; n++) await tick(h);
  await until(() => h.replies(thread).length === 1, 'the note');
  const text = h.replies(thread)[0].content.text!;
  assert.match(text, /cannot resume a session/); assert.match(text, /cancel it/); assert.doesNotMatch(text, /reattached/);
});

for (const how of ['cancel, then the launcher dies, the turn ends meanwhile', 'launcher away, the turn ends, cancel at its start', 'stream lost, the turn ends, then the cancel'] as const) {
  test(`a stored cancel decides how the job ends when the wrap-up turn finishes (${how})`, async t => {
    const backend = createFakeBackend({ clock: fakeClock(T0), caps: { backgroundTasks: 'opaque' } });
    let broken = false, slow = false;
    const patch = (x: Awaited<ReturnType<typeof backend.launch>>) => {
      const turns = x.turns.bind(x), interrupt = x.interrupt.bind(x);
      x.turns = async function* (a, s) { if (broken) throw new Error('lost'); for await (const e of turns(a, s)) { if (broken) throw new Error('lost'); yield e; } };
      x.interrupt = async r => { if (slow) throw new Error('no answer'); return interrupt(r); };
      return x;
    };
    const launch0 = backend.launch.bind(backend), reattach0 = backend.reattach.bind(backend);
    backend.launch = async (...a) => patch(await launch0(...a));
    backend.reattach = async (...a) => { const x = await reattach0(...a); if (x.found !== 'none') patch(x.handle); return x; };
    const root = mkdtempSync(join(tmpdir(), 'launcher-cancel-wrapup-'));
    t.after(() => removeTree(root));
    const repo = join(root, 'repo'), origin = join(root, 'origin.git');
    const git = (...a: string[]) => execFileSync('git', ['-c', 'user.name=t', '-c', 'user.email=t@example.invalid', '-c', 'commit.gpgsign=false', ...a],
      { encoding: 'utf8', env: { PATH: process.env.PATH, HOME: root, GIT_CONFIG_NOSYSTEM: '1', GIT_CONFIG_GLOBAL: process.platform === 'win32' ? 'NUL' : '/dev/null' } }).trim();
    git('init', '-q', '--bare', origin); git('init', '-q', '-b', 'master', repo);
    git('-C', repo, 'commit', '-q', '--allow-empty', '-m', 'base'); git('-C', repo, 'remote', 'add', 'origin', origin);
    const h = await harness(t, { backend, cfg: { projects: { repo: { repo_root: repo, base_ref: 'master' } },
      idle: { park_after_ms: '10h', settle_opaque_ms: '1h', settle_observable_ms: '1h', check_every_ms: '60s', deadline_margin_ms: '5m' } } });
    const { jobId, thread } = await launched(h, { idle: { wrapup_turn: true }, deliver: { push_branch: true } });
    const session = () => backend.sessions()[0];
    git('-C', repo, 'branch', 'launch/' + jobId);
    backend.finishTurn(jobId, 'the result');
    await until(() => h.replies(thread).length === 1, 'the result');
    await until(() => h.inspect(l => l.pendingOutbox(1, Number.MAX_SAFE_INTEGER).length === 0), 'posted');
    for (let k = 0; k < 80 && !session().sent.length; k++) { h.clock.advance(60_000); await settle(3); }
    assert.equal(session().sent.length, 1, 'the wrap-up turn');
    await settle(20);
    const stop = control(thread, jobId, 'cancel');
    const stored = () => h.inspect(l => l.kv('lane:' + jobId).get('cancel') !== undefined || l.job(jobId)!.state === 'ended');
    if (how.startsWith('cancel')) {
      slow = true; void h.push('delivery', stop).catch(() => {}); await until(stored, 'the stored cancel');
      h.daemon.crash(); slow = false; backend.finishTurn(jobId, 'last text'); await h.restart();
    } else if (how.startsWith('launcher')) {
      h.daemon.crash(); backend.finishTurn(jobId, 'last text'); broken = true; await h.restart();
      void h.push('delivery', stop).catch(() => {}); await until(stored, 'the stored cancel'); await settle(20); broken = false;
    } else {
      broken = true; backend.hookEvent(jobId, { type: 'progress', turnId: 'x', summary: 'x' });
      backend.finishTurn(jobId, 'last text'); await settle(20);
      void h.push('delivery', stop).catch(() => {}); await until(stored, 'the stored cancel'); await settle(20); broken = false;
    }
    const over = () => h.statuses(jobId).filter(s => ['succeeded', 'failed', 'cancelled'].includes(s.state));
    for (let k = 0; k < 40 && !over().length; k++) { h.clock.advance(1000); await settle(4); }
    await until(() => finals(h, stop).length > 0, 'the cancel receipt');
    assert.deepEqual(over().map(s => [s.state, (s.output as Record<string, unknown>).ended, (s.output as Record<string, unknown>).pushed]), [['cancelled', undefined, undefined]]);
    assert.deepEqual(h.replies(thread).map(r => r.content.text), ['the result', 'last text']);
    assert.deepEqual(finals(h, stop), ['processed undefined']);
    assert.equal(git('-C', origin, 'for-each-ref', '--format=%(refname:short)'), '');
    assert.equal(session().sent.length, 1);
  });
}

for (const by of ['idle clock', 'deadline'] as const) {
  test(`the ${by} ends a job with a stored cancel as cancelled and pushes nothing when interrupt is refused`, async t => {
    const backend = createFakeBackend({ clock: fakeClock(T0), caps: { backgroundTasks: 'opaque' } });
    let refuse = false;
    const launch0 = backend.launch.bind(backend);
    backend.launch = async (...a) => {
      const x = await launch0(...a), interrupt = x.interrupt.bind(x);
      x.interrupt = async r => { if (refuse) throw new Error('refused'); return interrupt(r); };
      return x;
    };
    const root = mkdtempSync(join(tmpdir(), 'launcher-cancel-clock-'));
    t.after(() => removeTree(root));
    const repo = join(root, 'repo'), origin = join(root, 'origin.git');
    const git = (...a: string[]) => execFileSync('git', ['-c', 'user.name=t', '-c', 'user.email=t@example.invalid', '-c', 'commit.gpgsign=false', ...a],
      { encoding: 'utf8', env: { PATH: process.env.PATH, HOME: root, GIT_CONFIG_NOSYSTEM: '1', GIT_CONFIG_GLOBAL: process.platform === 'win32' ? 'NUL' : '/dev/null' } }).trim();
    git('init', '-q', '--bare', origin); git('init', '-q', '-b', 'master', repo);
    git('-C', repo, 'commit', '-q', '--allow-empty', '-m', 'base'); git('-C', repo, 'remote', 'add', 'origin', origin);
    const h = await harness(t, { backend, cfg: { projects: { repo: { repo_root: repo, base_ref: 'master' } },
      idle: { park_after_ms: '10h', settle_opaque_ms: '1h', settle_observable_ms: '1h', check_every_ms: '60s', deadline_margin_ms: '5m' } } });
    const { jobId, thread } = await launched(h, { deliver: { push_branch: true } });
    git('-C', repo, 'branch', 'launch/' + jobId);
    if (by === 'idle clock') { backend.finishTurn(jobId, 'the result'); await until(() => h.replies(thread).length === 1, 'the result'); }
    const stop = control(thread, jobId, 'cancel');
    refuse = true;
    void h.push('delivery', stop).catch(() => {});
    await until(() => h.inspect(l => l.kv('lane:' + jobId).get('cancel') !== undefined), 'stored cancel');
    const over = () => h.statuses(jobId).filter(s => ['succeeded', 'failed', 'cancelled'].includes(s.state));
    if (by === 'idle clock') { for (let k = 0; k < 120 && !over().length; k++) { h.clock.advance(60_000); await settle(3); } }
    else await untilDeadline(h, jobId, () => over().length > 0);
    await until(() => over().length > 0, 'the end');
    await until(() => finals(h, stop).length > 0, 'the cancel receipt');
    assert.deepEqual(over().map(s => [s.state, (s.output as Record<string, unknown>).ended, (s.output as Record<string, unknown>).pushed]), [['cancelled', undefined, undefined]]);
    assert.deepEqual(finals(h, stop), ['processed undefined']);
    assert.equal(git('-C', origin, 'for-each-ref', '--format=%(refname:short)'), '');
  });
}

for (const fault of ['its sender is told', 'it stays queued'] as const) {
  test(`a cancel that could not be stored, and then the end of the wrap-up turn: ${fault}`, async t => {
    const root = mkdtempSync(join(tmpdir(), 'launcher-cancel-queued-'));
    t.after(() => removeTree(root));
    const repo = join(root, 'repo'), origin = join(root, 'origin.git');
    const git = (...a: string[]) => execFileSync('git', ['-c', 'user.name=t', '-c', 'user.email=t@example.invalid', '-c', 'commit.gpgsign=false', ...a],
      { encoding: 'utf8', env: { PATH: process.env.PATH, HOME: root, GIT_CONFIG_NOSYSTEM: '1', GIT_CONFIG_GLOBAL: process.platform === 'win32' ? 'NUL' : '/dev/null' } }).trim();
    git('init', '-q', '--bare', origin); git('init', '-q', '-b', 'master', repo);
    git('-C', repo, 'commit', '-q', '--allow-empty', '-m', 'base'); git('-C', repo, 'remote', 'add', 'origin', origin);
    const h = await harness(t, { cfg: { projects: { repo: { repo_root: repo, base_ref: 'master' } },
      idle: { park_after_ms: '10h', settle_opaque_ms: '1h', settle_observable_ms: '1h', check_every_ms: '60s', deadline_margin_ms: '5m' } } });
    const { jobId, thread } = await launched(h, { idle: { wrapup_turn: true }, deliver: { push_branch: true } });
    git('-C', repo, 'branch', 'launch/' + jobId);
    h.backend.finishTurn(jobId, 'the result');
    await until(() => h.replies(thread).length === 1, 'the result');
    for (let k = 0; k < 80 && !h.backend.sessions()[0].sent.length; k++) { h.clock.advance(60_000); await settle(3); }
    assert.equal(h.backend.sessions()[0].sent.length, 1, 'the wrap-up turn');
    const stop = control(thread, jobId, 'cancel');
    const heals = [failWrites(h, 'INSERT ON kv', "NEW.key = 'cancel'")];
    if (fault === 'it stays queued') heals.push(failWrites(h, 'UPDATE ON ingress')); // Not even the failure can be recorded.
    await h.push('delivery', stop);
    await until(() => h.log.entries.some(e => e.msg === 'ingress row failed'), 'the failed cancel write');
    await settle(20);
    for (const heal of heals) heal();
    h.backend.finishTurn(jobId, 'the summary');
    const over = () => h.statuses(jobId).filter(s => ['succeeded', 'failed', 'cancelled'].includes(s.state));
    for (let k = 0; k < 20 && !over().length; k++) { h.clock.advance(1000); await settle(5); } // Less than the 30 s that the launcher gives git.
    await until(() => over().length > 0 && finals(h, stop).length > 0, 'the end and cancel receipt', GIT_MS);
    const told = fault === 'its sender is told';
    assert.deepEqual(over().map(s => [s.state, (s.output as Record<string, unknown>).ended, (s.output as Record<string, unknown>).pushed]), [told ? ['succeeded', 'idle_wrapup', true] : ['cancelled', undefined, undefined]]);
    assert.deepEqual(finals(h, stop), [told ? 'failed internal_error' : 'processed undefined']);
    assert.deepEqual(h.replies(thread).map(r => r.content.text), ['the result', 'the summary']);
    assert.equal(git('-C', origin, 'for-each-ref', '--format=%(refname:short)'), told ? 'launch/' + jobId : '');
  });
}

for (const by of ['a settle', 'a queued cancel'] as const) {
  test(`an end that got no answer is not taken back when ${by} overtakes it and the backend then refuses`, async t => {
    const backend = createFakeBackend({ clock: fakeClock(T0) }), launchIt = backend.launch.bind(backend); let answer: 'none' | 'refuses' | 'ends' = 'none', tries = 0;
    backend.launch = async (...args) => {
      const x = await launchIt(...args), end = x.settle;
      x.settle = async mode => { tries++; if (answer === 'none') throw new SettleUnfinished('lost_answer'); if (answer === 'refuses') throw new Error('refused'); return end.call(x, mode); };
      return x;
    };
    const h = await harness(t, { backend, cfg: { idle: { park_after_ms: '10h', settle_opaque_ms: '1h', settle_observable_ms: '1h', check_every_ms: '60s', deadline_margin_ms: '5m' } } });
    const { jobId, thread } = await launched(h), stored = () => h.inspect(l => l.kv(`lane:${jobId}`).get('ending')), over = () => h.statuses(jobId).slice(2).map(x => x.state);
    backend.finishTurn(jobId, 'the result'); await until(() => h.replies(thread).length === 1, 'the result');
    const settled = control(thread, jobId, 'settle'), stop = control(thread, jobId, 'cancel');
    if (by === 'a settle') for (let n = 0; n < 80 && !stored(); n++) await tick(h, 60_000, 3);
    else { for (let n = 0; n < 59; n++) await tick(h, 60_000, 2); await tick(h, 50_000, 5); await h.push('delivery', settled); await until(() => stored() !== undefined, 'the stored end'); }
    assert.ok(stored(), 'the end without an answer');
    const heals = by === 'a settle' ? [] : [failWrites(h, 'INSERT ON kv', "NEW.key = 'cancel'"), failWrites(h, 'UPDATE ON ingress')];
    if (by === 'a queued cancel') { await h.push('delivery', stop); await until(() => h.log.entries.some(e => e.msg === 'ingress row failed'), 'the queued cancel'); await settle(); }
    for (const heal of heals) heal();
    answer = 'refuses'; const before = tries;
    if (by === 'a settle') await h.push('delivery', settled); else await tick(h, 11_000, 20);
    await until(() => tries > before, 'the refused end'); await settle(40);
    assert.ok(stored(), 'the end stays stored');
    const late = message(thread, REQUESTER, 'go on'); if (by === 'a settle') { await h.push('delivery', late); await until(() => finals(h, late).length > 0, 'the refused message'); assert.deepEqual(finals(h, late), ['failed session_ended']); }
    answer = 'ends'; for (let n = 0; n < 40 && !over().length; n++) await tick(h, 5000, 10);
    assert.deepEqual(over(), [by === 'a settle' ? 'succeeded' : 'cancelled']); assert.equal(backend.sessions()[0].sent.length, 0, 'nothing is sent to that session');
    await until(() => finals(h, by === 'a settle' ? settled : stop).length > 0, 'the receipt'); assert.deepEqual(finals(h, by === 'a settle' ? settled : stop), ['processed undefined']);
  });
}

for (const how of ['cancel', 'settle'] as const) {
  test(`a job ended by ${how} while still accepted (never started launching) gets no pending mark`, async t => {
    const backend = createFakeBackend({ clock: fakeClock(T0) });
    const capsOrig = backend.capabilities.bind(backend);
    let gate!: () => void, holdCaps = false;
    const entered = new Promise<void>(r => { gate = r; });
    let release!: () => void;
    const wait = new Promise<void>(r => { release = r; });
    backend.capabilities = async () => {
      if (!holdCaps) return capsOrig();
      gate(); await wait; return capsOrig();
    };
    const h = await harness(t, { backend });
    holdCaps = true;
    const d = launch(h.clock.now()), jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id;
    await h.push('delivery', d);
    await entered;
    assert.equal(h.inspect(l => l.job(jobId)!.state), 'accepted');
    await h.push('delivery', control(thread, jobId, how));
    const wanted = how === 'cancel' ? 'cancelled' : 'succeeded';
    await until(() => h.statuses(jobId).some(s => s.state === wanted), 'ended while accepted');
    assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), false, 'accepted job gets no pending mark');
    assert.equal(h.inspect(l => l.kv('reattach').get(jobId)), undefined);
    release();
    await settle(30);
    assert.equal(h.launches(), 0, 'never launched');
  });

  test(`a job ended by ${how} while launching keeps its pending mark across empty looks until its session appears and is settled`, async t => {
    const backend = createFakeBackend({ clock: fakeClock(T0) });
    const launchOrig = backend.launch.bind(backend);
    let inLaunch!: () => void, releaseLaunch!: () => void;
    const launchEntered = new Promise<void>(r => { inLaunch = r; });
    const launchRelease = new Promise<void>(r => { releaseLaunch = r; });
    backend.launch = async (...args) => {
      inLaunch();
      await launchRelease;
      return launchOrig(args[0], args[1]);
    };
    const h = await harness(t, { backend });
    const d = launch(h.clock.now()), jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id;
    await h.push('delivery', d);
    await launchEntered;
    assert.equal(h.inspect(l => l.job(jobId)!.state), 'launching');
    await h.push('delivery', control(thread, jobId, how));
    const wanted = how === 'cancel' ? 'cancelled' : 'succeeded';
    await until(() => h.statuses(jobId).some(s => s.state === wanted), 'ended while launching');
    // Neither the immediate onEnded wakeup nor a 30s timer tick may clear the mark while launch is running.
    await tick(h, 30_000, 20);
    assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), true, 'mark survives while launch is still running');
    // Crash before launch returns, then hide the tag on the first look after restart.
    await h.restart();
    await tick(h, 30_000, 20);
    assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), true, 'a single empty look behind the end must not clear the mark');
    // Now the late session appears on the backend; the next retry settles it and clears the mark.
    releaseLaunch();
    await until(() => backend.sessions().length === 1, 'late session materialized');
    for (let n = 0; n < 10 && backend.sessions()[0].settles === 0; n++) await tick(h, 30_000, 10);
    assert.equal(backend.sessions()[0].settles, 1, 'late session settled after restart');
    await until(() => !h.inspect(l => l.job(jobId)!.reattachPending), 'mark cleared once settled');
  });
}

test('a cancel arriving while handle.settle is in flight stops deliver push and ends the job as cancelled', async t => {
  const root = mkdtempSync(join(tmpdir(), 'launcher-158-'));
  t.after(() => removeTree(root));
  const repo = join(root, 'repo'), origin = join(root, 'origin.git');
  const git = (...a: string[]) => execFileSync('git', ['-c', 'user.name=t', '-c', 'user.email=t@example.invalid', '-c', 'commit.gpgsign=false', ...a],
    { encoding: 'utf8', env: { PATH: process.env.PATH, HOME: root, GIT_CONFIG_NOSYSTEM: '1', GIT_CONFIG_GLOBAL: '/dev/null' } }).trim();
  git('init', '-q', '--bare', origin); git('init', '-q', '-b', 'master', repo);
  git('-C', repo, 'commit', '-q', '--allow-empty', '-m', 'base'); git('-C', repo, 'remote', 'add', 'origin', origin);
  const backend = createFakeBackend({ clock: fakeClock(T0), caps: { backgroundTasks: 'opaque' } });
  let inSettle = false, releaseSettle!: () => void;
  const settleHold = new Promise<void>(r => { releaseSettle = r; });
  const origLaunch = backend.launch.bind(backend);
  backend.launch = async (...a) => {
    const x = await origLaunch(...a);
    const origSettle = x.settle.bind(x);
    x.settle = async m => { inSettle = true; await settleHold; return origSettle(m); };
    return x;
  };
  const h = await harness(t, { backend, cfg: { projects: { repo: { repo_root: repo, base_ref: 'master' } },
    idle: { park_after_ms: '10h', settle_opaque_ms: '1h', settle_observable_ms: '1h', check_every_ms: '60s', deadline_margin_ms: '5m' } } });
  const { jobId, thread } = await launched(h, { deliver: { push_branch: true } });
  git('-C', repo, 'branch', 'launch/' + jobId);
  backend.finishTurn(jobId, 'the result');
  await until(() => h.replies(thread).length === 1, 'first result');
  // The idle clock looks once a minute, and a look that is late costs a step more.
  await until(() => { if (!inSettle) h.clock.advance(60_000); return inSettle; }, 'the end by the idle clock');
  const stop = control(thread, jobId, 'cancel');
  await h.push('delivery', stop);
  await settle(30);
  releaseSettle();
  const over = () => h.statuses(jobId).filter(s => ['succeeded', 'failed', 'cancelled'].includes(s.state));
  await until(() => over().length > 0 && finals(h, stop).length > 0, 'terminal status and cancel receipt');
  assert.deepEqual(over().map(s => s.state), ['cancelled']);
  assert.deepEqual(finals(h, stop), ['processed undefined']);
  assert.equal(git('-C', origin, 'for-each-ref', '--format=%(refname:short)'), '', 'branch must not be pushed');
});

test('a cancel queued in ingress before restart stops reattachAll from launching an accepted job and ends gone, failed-launch, wrapup and deadline jobs as cancelled', async t => {
  // P2: accepted job with queued cancel in ingress before crash -> reattachAll ends it as cancelled without launching.
  {
    const backend = createFakeBackend({ clock: fakeClock(T0) });
    let holdCaps = false, inCaps!: () => void, releaseCaps!: () => void;
    const capsEntered = new Promise<void>(r => { inCaps = r; }), capsRelease = new Promise<void>(r => { releaseCaps = r; });
    const origCaps = backend.capabilities.bind(backend);
    backend.capabilities = async () => { if (holdCaps) { holdCaps = false; inCaps(); await capsRelease; } return origCaps(); };
    const h = await harness(t, { backend });
    holdCaps = true;
    const d = launch(h.clock.now()), jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id;
    await h.push('delivery', d); await capsEntered;
    const c = control(thread, jobId, 'cancel');
    h.inspect(l => l.admit({ deliveryId: c.delivery_id, cursor: 'c-p2', threadId: thread, messageId: c.message.message_id, sender: REQUESTER, delivery: c, receivedAt: h.clock.now() }));
    h.daemon.crash(); releaseCaps();
    await h.restart();
    const over = () => h.statuses(jobId).filter(s => ['succeeded', 'failed', 'cancelled'].includes(s.state));
    await until(() => over().length > 0 && finals(h, c).length > 0, 'P2 cancelled');
    assert.equal(backend.sessions().length, 0, 'P2: accepted job must not be launched');
    assert.deepEqual(over().map(s => s.state), ['cancelled']);
    assert.deepEqual(finals(h, c), ['processed undefined']);
  }

  // F1c: accepted job in startJob capabilities() with queued cancel -> startLaunch does not launch.
  {
    const backend = createFakeBackend({ clock: fakeClock(T0) });
    let holdCaps = false, inCaps!: () => void, releaseCaps!: () => void;
    const capsEntered = new Promise<void>(r => { inCaps = r; }), capsRelease = new Promise<void>(r => { releaseCaps = r; });
    const origCaps = backend.capabilities.bind(backend);
    backend.capabilities = async () => { if (holdCaps) { holdCaps = false; inCaps(); await capsRelease; } return origCaps(); };
    const h = await harness(t, { backend });
    holdCaps = true;
    const d = launch(h.clock.now()), jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id;
    await h.push('delivery', d); await capsEntered;
    const c = control(thread, jobId, 'cancel');
    h.inspect(l => l.admit({ deliveryId: c.delivery_id, cursor: 'c-f1c', threadId: thread, messageId: c.message.message_id, sender: REQUESTER, delivery: c, receivedAt: h.clock.now() }));
    releaseCaps(); await settle(60);
    assert.equal(h.launches(), 0, 'F1c: startLaunch must not launch when cancel is queued in ingress');
  }

  // P3: session gone on restart with queued cancel in ingress -> lost() ends as cancelled.
  {
    const backend = createFakeBackend({ clock: fakeClock(T0) });
    const h = await harness(t, { backend });
    const { jobId, thread } = await launched(h);
    const c = control(thread, jobId, 'cancel');
    h.inspect(l => l.admit({ deliveryId: c.delivery_id, cursor: 'c-p3', threadId: thread, messageId: c.message.message_id, sender: REQUESTER, delivery: c, receivedAt: h.clock.now() }));
    h.daemon.crash(); backend.lose(jobId);
    await h.restart();
    const over = () => h.statuses(jobId).filter(s => ['succeeded', 'failed', 'cancelled'].includes(s.state));
    await until(() => over().length > 0 && finals(h, c).length > 0, 'P3 cancelled');
    assert.deepEqual(over().map(s => s.state), ['cancelled']);
    assert.deepEqual(finals(h, c), ['processed undefined']);
  }

  // F1b: failed-launch recovery on restart with queued cancel in ingress -> ends as cancelled, not failed.
  {
    const backend = createFakeBackend({ clock: fakeClock(T0) });
    let findMode: 'throw' | 'null' = 'throw';
    backend.launch = async () => { throw new Error('boom'); };
    backend.findByTag = async () => { if (findMode === 'throw') throw new Error('away'); return null; };
    const h = await harness(t, { backend });
    const d = launch(h.clock.now()), jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id;
    await h.push('delivery', d);
    for (let k = 0; k < 40 && !h.inspect(l => l.job(jobId)?.reattachPending); k++) { h.clock.advance(2_000); await settle(5); }
    const c = control(thread, jobId, 'cancel');
    h.inspect(l => l.admit({ deliveryId: c.delivery_id, cursor: 'c-f1b', threadId: thread, messageId: c.message.message_id, sender: REQUESTER, delivery: c, receivedAt: h.clock.now() }));
    h.daemon.crash(); findMode = 'null';
    await h.restart();
    const over = () => h.statuses(jobId).filter(s => ['succeeded', 'failed', 'cancelled'].includes(s.state));
    await until(() => over().length > 0 && finals(h, c).length > 0, 'F1b cancelled');
    assert.deepEqual(over().map(s => s.state), ['cancelled']);
    assert.deepEqual(finals(h, c), ['processed undefined']);
  }

  // P4: unsure wrapup on restart with queued cancel in ingress -> wrapupAgain sends nothing, job ends as cancelled.
  {
    const backend = createFakeBackend({ clock: fakeClock(T0) });
    const h = await harness(t, { backend, cfg: { idle: { park_after_ms: '10h', settle_opaque_ms: '1h', settle_observable_ms: '1h', check_every_ms: '60s', deadline_margin_ms: '5m' } } });
    const { jobId, thread } = await launched(h, { idle: { wrapup_turn: true } });
    backend.finishTurn(jobId, 'the result');
    await until(() => h.replies(thread).length === 1, 'first result');
    const c = control(thread, jobId, 'cancel');
    h.inspect(l => {
      l.kv(`lane:${jobId}`).set('wrapup', JSON.stringify({ state: 'sent', extra: { quiescence: 'assumed' } }));
      l.admit({ deliveryId: c.delivery_id, cursor: 'c-p4', threadId: thread, messageId: c.message.message_id, sender: REQUESTER, delivery: c, receivedAt: h.clock.now() });
    });
    h.daemon.crash();
    await h.restart();
    const over = () => h.statuses(jobId).filter(s => ['succeeded', 'failed', 'cancelled'].includes(s.state));
    await until(() => over().length > 0 && finals(h, c).length > 0, 'P4 cancelled');
    assert.equal(backend.sessions()[0].sent.length, 0, 'P4: wrapup prompt must not be sent');
    assert.deepEqual(over().map(s => s.state), ['cancelled']);
  }

  // P7: unattached job at deadline on restart with queued cancel in ingress -> endUnattached ends as cancelled.
  {
    const backend = createFakeBackend({ clock: fakeClock(T0) });
    const h = await harness(t, { backend, cfg: { idle: { park_after_ms: '10h', settle_opaque_ms: '10h', settle_observable_ms: '10h', check_every_ms: '60s', deadline_margin_ms: '5m' } } });
    const { jobId, thread } = await launched(h);
    const c = control(thread, jobId, 'cancel');
    const deadline = h.inspect(l => l.job(jobId)!.deadlineAt);
    h.inspect(l => l.admit({ deliveryId: c.delivery_id, cursor: 'c-p7', threadId: thread, messageId: c.message.message_id, sender: REQUESTER, delivery: c, receivedAt: h.clock.now() }));
    h.daemon.crash(); backend.failReattach(100);
    h.clock.advance(deadline - h.clock.now() - 30_000);
    await h.restart();
    const over = () => h.statuses(jobId).filter(s => ['succeeded', 'failed', 'cancelled'].includes(s.state));
    await until(() => over().length > 0 && finals(h, c).length > 0, 'P7 cancelled');
    assert.deepEqual(over().map(s => s.state), ['cancelled']);
    assert.deepEqual(finals(h, c), ['processed undefined']);
  }
});

test('a cancel queued in ingress stops flush and wrapupAgain from sending another prompt', async t => {
  // P5: buffered input does not flush when a cancel is queued in ingress.
  {
    const backend = createFakeBackend({ clock: fakeClock(T0) });
    const h = await harness(t, { backend });
    const { jobId, thread } = await launched(h);
    const m = message(thread, REQUESTER, 'follow up'); m.message.priority = 'wake_idle';
    await h.push('delivery', m);
    await until(() => h.inspect(l => l.inputs(jobId, ['buffered']).length === 1), 'buffered');
    const c = control(thread, jobId, 'cancel');
    h.inspect(l => l.admit({ deliveryId: c.delivery_id, cursor: 'c-p5', threadId: thread, messageId: c.message.message_id, sender: REQUESTER, delivery: c, receivedAt: h.clock.now() }));
    backend.finishTurn(jobId, 'turn 1 done');
    await until(() => h.replies(thread).length === 1, 'turn 1 reply');
    await settle(40);
    assert.equal(backend.sessions()[0].sent.length, 0, 'P5: buffered input must not be sent while cancel is queued');
  }

  // P9: unsure wrap-up prompt is not resent by reconcile while a cancel is queued in ingress.
  {
    const backend = createFakeBackend({ clock: fakeClock(T0) });
    let failSend = true;
    const origLaunch = backend.launch.bind(backend);
    backend.launch = async (...a) => {
      const x = await origLaunch(...a), origSend = x.send.bind(x);
      x.send = async (inp, mode) => { if (failSend && inp.items.some(i => i.deliveryId.startsWith('vl-wrapup'))) { failSend = false; throw new Error('network lost'); } return origSend(inp, mode); };
      return x;
    };
    const h = await harness(t, { backend, cfg: { idle: { park_after_ms: '10h', settle_opaque_ms: '1h', settle_observable_ms: '1h', check_every_ms: '60s', deadline_margin_ms: '5m' } } });
    const { jobId, thread } = await launched(h, { idle: { wrapup_turn: true } });
    backend.finishTurn(jobId, 'the result');
    await until(() => h.replies(thread).length === 1, 'first result');
    await until(() => { if (failSend) h.clock.advance(60_000); return !failSend; }, 'first sendWrapup failed');
    const c = control(thread, jobId, 'cancel');
    h.inspect(l => l.admit({ deliveryId: c.delivery_id, cursor: 'c-p9', threadId: thread, messageId: c.message.message_id, sender: REQUESTER, delivery: c, receivedAt: h.clock.now() }));
    h.clock.advance(5_000); await settle(40);
    assert.equal(backend.sessions()[0].sent.length, 0, 'P9: wrapup prompt must not be resent while cancel is queued');
  }
});

test('an accepted launch skipped for a queued cancel still launches if that cancel write fails and is refused', async t => {
  const h = await harness(t);
  const bot = 'peer_01JD3Q2K8M4N6P8R0T2V4X6Z8H';
  h.hub.setPeers([
    directoryEntry({ peer_id: LAUNCHER, name: 'launcher-test', kind: 'launcher' }),
    directoryEntry({ peer_id: REQUESTER, name: 'requester', kind: 'session' }),
    directoryEntry({ peer_id: OPERATOR, name: 'operator', kind: 'operator' }),
    directoryEntry({ peer_id: bot, name: 'new bot', kind: 'session' }),
  ]);
  const d = launch(h.clock.now()), jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id;
  d.message.sender = bot;
  h.hub.failNext('/v1/peers', 503);
  await h.push('delivery', d);
  await until(() => h.log.entries.some(e => e.msg === 'launch waits for the peer directory' && e.meta!.jobId === jobId), 'the wait');
  const cancel = message(thread, bot, 'cancelled');
  cancel.message.kind = 'job_status'; cancel.message.job_status = { job_id: jobId, sequence: 1, state: 'cancelled' };
  const heal = failWrites(h, 'INSERT ON kv', "NEW.key = 'cancel'");
  await h.push('delivery', cancel);
  h.clock.advance(1000);
  await until(() => finals(h, cancel).length > 0, 'cancel refused');
  assert.deepEqual(finals(h, cancel), ['failed internal_error']);
  assert.equal(h.launches(), 0, 'startLaunch must skip while cancel is queued');
  heal();
  // Because the cancel was refused, retryPending must pick up the accepted job and launch it.
  for (let k = 0; k < 2 && !h.statuses(jobId).some(s => s.state === 'running'); k++) { h.clock.advance(30_000); await settle(10); }
  await until(() => h.statuses(jobId).some(s => s.state === 'running'), 'accepted job launched after refused cancel');
  assert.equal(h.launches(), 1);
});

test('a queued cancel committed in finishEnd gets a processed receipt even if lane.cancel kv write later fails, while an uncommitted cancel gets failed and nothing acts on it later', async t => {
  // 1. Committed cancel end (hits SettleUnfinished) -> cancel kv was persisted in same tx -> dispatcher answers processed, job ends cancelled.
  {
    const backend = createFakeBackend({ clock: fakeClock(T0) });
    const h = await harness(t, { backend });
    const { jobId, thread } = await launched(h);
    backend.finishTurn(jobId, 'done');
    await until(() => h.replies(thread).length === 1, 'turn 1');
    const c = control(thread, jobId, 'cancel');
    h.inspect(l => l.admit({ deliveryId: c.delivery_id, cursor: 'c-f5-ok', threadId: thread, messageId: c.message.message_id, sender: REQUESTER, delivery: c, receivedAt: h.clock.now() }));
    h.daemon.crash();
    let failSettle = true, heal: (() => void) | undefined;
    const origReattach = backend.reattach.bind(backend);
    backend.reattach = async (...a) => {
      const res = await origReattach(...a);
      if (res.found !== 'none') {
        const origS = res.handle.settle.bind(res.handle);
        res.handle.settle = async m => {
          if (failSettle) { failSettle = false; heal = failWrites(h, 'INSERT ON kv', "NEW.key = 'cancel'"); throw new SettleUnfinished('lost'); }
          return origS(m);
        };
      }
      return res;
    };
    await h.restart({ backends: new Map([['fake', backend]]) });
    await until(() => finals(h, c).length > 0, 'cancel receipt');
    heal?.();
    h.clock.advance(5_000);
    await until(() => h.statuses(jobId).some(s => ['succeeded', 'failed', 'cancelled'].includes(s.state)), 'terminal');
    assert.deepEqual(finals(h, c), ['processed undefined']);
    assert.deepEqual(h.statuses(jobId).filter(s => ['succeeded', 'failed', 'cancelled'].includes(s.state)).map(s => s.state), ['cancelled']);
  }
  // 2. Uncommitted cancel end (kv key='cancel' fails during finishEnd tx and lane.cancel) -> failed receipt, and nothing cancels the job later once ledger heals.
  {
    const backend = createFakeBackend({ clock: fakeClock(T0) });
    const h = await harness(t, { backend });
    const { jobId, thread } = await launched(h);
    backend.finishTurn(jobId, 'done');
    await until(() => h.replies(thread).length === 1, 'turn 1');
    const c = control(thread, jobId, 'cancel');
    h.inspect(l => l.admit({ deliveryId: c.delivery_id, cursor: 'c-f5-fail', threadId: thread, messageId: c.message.message_id, sender: REQUESTER, delivery: c, receivedAt: h.clock.now() }));
    h.daemon.crash();
    const heal = failWrites(h, 'INSERT ON kv', "NEW.key = 'cancel'");
    await h.restart({ backends: new Map([['fake', backend]]) });
    await until(() => finals(h, c).length > 0, 'cancel failed receipt');
    assert.deepEqual(finals(h, c), ['failed internal_error']);
    heal();
    for (let k = 0; k < 5; k++) { h.clock.advance(5_000); await settle(20); }
    assert.equal(h.inspect(l => l.job(jobId)!.state), 'running', 'refused cancel must not cancel job later');
    assert.equal(h.statuses(jobId).some(s => s.state === 'cancelled'), false);
    assert.equal(backend.sessions()[0].settles, 0);
  }
});

test('reattachAll re-reads each job before reattach so a job ended during an earlier reattach is not processed with a stale snapshot', async t => {
  // 1. Launching job ended by noAnswer while an earlier job reattaches: keeps reattachPending=true and never gets a second terminal outcome.
  {
    const b1 = createFakeBackend({ clock: fakeClock(T0) }), b2 = createFakeBackend({ clock: fakeClock(T0) });
    Object.defineProperty(b1, 'id', { value: 'b1' }); Object.defineProperty(b2, 'id', { value: 'b2' });
    let holdB1Reattach!: () => void, b1Entered = false;
    const b1Wait = new Promise<void>(r => { holdB1Reattach = r; });
    let holdB2Check = false, releaseB2Check!: () => void, b2CheckEntered!: () => void;
    const b2CheckIn = new Promise<void>(r => { b2CheckEntered = r; }), b2CheckWait = new Promise<void>(r => { releaseB2Check = r; });
    const origB2Health = b2.health.bind(b2);
    b2.health = async () => { if (holdB2Check) { b2CheckEntered(); await b2CheckWait; } return origB2Health(); };

    const h = await harness(t, { cfg: {
      backends: [{ id: 'b1', module: 'unused', config: {} }, { id: 'b2', module: 'unused', config: {} }],
      policies: { default: { backends: ['b1', 'b2'], permission_modes: ['ask'], projects: ['repo'], max_sessions: 4, max_open_sessions: 4, launches_per_hour: 30 } },
    } });
    await h.restart({ backends: new Map([['b1', b1], ['b2', b2]]) });
    const d1 = launch(h.clock.now(), { backend: 'b1' }), j1 = d1.message.metadata['vecnet.job_id'] as string;
    await h.push('delivery', d1); await until(() => h.statuses(j1).some(s => s.state === 'running'), 'j1 running');

    let b2LaunchEntered!: () => void, releaseB2Launch!: () => void;
    const b2In = new Promise<void>(r => { b2LaunchEntered = r; }), b2Rel = new Promise<void>(r => { releaseB2Launch = r; });
    t.after(() => { releaseB2Launch(); releaseB2Check(); holdB1Reattach(); });
    const origB2Launch = b2.launch.bind(b2);
    b2.launch = async (...a) => { b2LaunchEntered(); await b2Rel; return origB2Launch(...a); };
    const d2 = launch(h.clock.now() + 10_000, { backend: 'b2' }), j2 = d2.message.metadata['vecnet.job_id'] as string, th2 = d2.message.thread_id;
    await h.push('delivery', d2); await b2In;
    const c2 = control(th2, j2, 'cancel');
    h.inspect(l => l.admit({ deliveryId: c2.delivery_id, cursor: 'c-f6', threadId: th2, messageId: c2.message.message_id, sender: REQUESTER, delivery: c2, receivedAt: h.clock.now() }));
    h.daemon.crash();

    holdB2Check = true;
    const origB1Reattach = b1.reattach.bind(b1);
    b1.reattach = async (...a) => { b1Entered = true; await b1Wait; return origB1Reattach(...a); };
    b2.findByTag = async () => null;
    const restarting = h.restart({ backends: new Map([['b1', b1], ['b2', b2]]) });
    await b2CheckIn;
    // The start goes on without the check of b2 after 10 s.
    await until(() => { if (!b1Entered) h.clock.advance(1000); return b1Entered; }, 'the reattach of j1');
    await until(() => h.inspect(l => l.job(j2)!.state === 'ended' && l.job(j2)!.reattachPending === true), 'noAnswer ended j2');
    holdB2Check = false; releaseB2Check(); await settle(20);
    holdB1Reattach(); await restarting; await settle(40);
    const j2After = h.inspect(l => l.job(j2)!);
    assert.equal(j2After.state, 'ended');
    assert.equal(j2After.terminal, 'cancelled');
    assert.equal(j2After.reattachPending, true);
  }
  // 2. Accepted job ended by noAnswer while an earlier job reattaches: skipped without calling startLaunch or findByTag.
  {
    const b1 = createFakeBackend({ clock: fakeClock(T0) }), b2 = createFakeBackend({ clock: fakeClock(T0) });
    Object.defineProperty(b1, 'id', { value: 'b1' }); Object.defineProperty(b2, 'id', { value: 'b2' });
    let holdB1Reattach!: () => void, b1Entered = false;
    const b1Wait = new Promise<void>(r => { holdB1Reattach = r; });
    let holdB2Check = false, releaseB2Check!: () => void, b2CheckEntered!: () => void;
    const b2CheckIn = new Promise<void>(r => { b2CheckEntered = r; }), b2CheckWait = new Promise<void>(r => { releaseB2Check = r; });
    const origB2Health = b2.health.bind(b2);
    b2.health = async () => { if (holdB2Check) { b2CheckEntered(); await b2CheckWait; } return origB2Health(); };

    const h = await harness(t, { cfg: {
      backends: [{ id: 'b1', module: 'unused', config: {} }, { id: 'b2', module: 'unused', config: {} }],
      policies: { default: { backends: ['b1', 'b2'], permission_modes: ['ask'], projects: ['repo'], max_sessions: 4, max_open_sessions: 4, launches_per_hour: 30 } },
    } });
    await h.restart({ backends: new Map([['b1', b1], ['b2', b2]]) });
    const d1 = launch(h.clock.now(), { backend: 'b1' }), j1 = d1.message.metadata['vecnet.job_id'] as string;
    await h.push('delivery', d1); await until(() => h.statuses(j1).some(s => s.state === 'running'), 'j1 running');

    let b2CapsEntered!: () => void, releaseB2Caps!: () => void, holdB2Caps = true;
    const b2In = new Promise<void>(r => { b2CapsEntered = r; }), b2Rel = new Promise<void>(r => { releaseB2Caps = r; });
    t.after(() => { releaseB2Caps(); releaseB2Check(); holdB1Reattach(); });
    const origB2Caps = b2.capabilities.bind(b2);
    b2.capabilities = async () => { if (holdB2Caps) { holdB2Caps = false; b2CapsEntered(); await b2Rel; } return origB2Caps(); };
    const d2 = launch(h.clock.now() + 10_000, { backend: 'b2' }), j2 = d2.message.metadata['vecnet.job_id'] as string, th2 = d2.message.thread_id;
    await h.push('delivery', d2); await b2In;
    assert.equal(h.inspect(l => l.job(j2)!.state), 'accepted');
    const c2 = control(th2, j2, 'cancel');
    h.inspect(l => l.admit({ deliveryId: c2.delivery_id, cursor: 'c-f6-acc', threadId: th2, messageId: c2.message.message_id, sender: REQUESTER, delivery: c2, receivedAt: h.clock.now() }));
    h.daemon.crash();

    holdB2Check = true;
    let b2Lookups = 0;
    const origB1Reattach = b1.reattach.bind(b1);
    b1.reattach = async (...a) => { b1Entered = true; await b1Wait; return origB1Reattach(...a); };
    b2.findByTag = async () => { b2Lookups++; return null; };
    b2.launch = async () => { b2Lookups++; throw new Error('must not launch'); };
    const restarting = h.restart({ backends: new Map([['b1', b1], ['b2', b2]]) });
    await b2CheckIn;
    // The start goes on without the check of b2 after 10 s.
    await until(() => { if (!b1Entered) h.clock.advance(1000); return b1Entered; }, 'the reattach of j1');
    await until(() => h.inspect(l => l.job(j2)!.state === 'ended' && l.job(j2)!.reattachPending === false), 'noAnswer ended accepted j2');
    holdB2Check = false; releaseB2Check(); await settle(20);
    holdB1Reattach(); await restarting; await settle(40);
    assert.equal(b2Lookups, 0, 'ended accepted job with no pending mark must not be looked up or launched');
    assert.equal(h.inspect(l => l.job(j2)!.reattachPending), false);
  }
});

test('deliver cancel handling: aborts before git push, lets an already-running git push finish truthfully, and detects an already-landed branch after a crash', { skip: process.platform === 'win32' && 'POSIX PATH wrapper fixture' }, async t => {
  const realGit = execFileSync(process.platform === 'win32' ? 'where' : 'which', ['git'], { encoding: 'utf8' }).trim().split(/\r?\n/)[0];
  const makeGitFixture = (name: string, wrapperBody: string) => {
    const dir = mkdtempSync(join(tmpdir(), `launcher-p4-${name}-`));
    t.after(() => removeTree(dir));
    const repo = join(dir, 'repo'), origin = join(dir, 'origin.git'), binDir = join(dir, 'bin'), hooks = join(dir, 'hooks');
    mkdirSync(repo); mkdirSync(binDir); mkdirSync(hooks);
    const env = { PATH: process.env.PATH, HOME: dir, GIT_CONFIG_NOSYSTEM: '1', GIT_CONFIG_GLOBAL: '/dev/null',
      GIT_AUTHOR_NAME: 't', GIT_AUTHOR_EMAIL: 't@example.invalid', GIT_COMMITTER_NAME: 't', GIT_COMMITTER_EMAIL: 't@example.invalid' };
    const git = (...a: string[]) => execFileSync(realGit, ['-c', 'commit.gpgsign=false', ...a], { encoding: 'utf8', env }).trim();
    git('init', '-q', '--bare', origin);
    git('init', '-q', '-b', 'master', repo);
    writeFileSync(join(repo, 'base.txt'), 'base\n');
    git('-C', repo, 'add', 'base.txt');
    git('-C', repo, 'commit', '-q', '-m', 'base');
    git('-C', repo, 'remote', 'add', 'origin', origin);
    writeFileSync(join(binDir, 'git'), wrapperBody.replaceAll('__HOOKS__', JSON.stringify(hooks)).replaceAll('__REAL_GIT__', JSON.stringify(realGit)), { mode: 0o755 });
    return { dir, repo, origin, binDir, hooks, git };
  };
  const makeBackend = (repo: string) => {
    const backend = createFakeBackend({ clock: fakeClock(T0), caps: { backgroundTasks: 'opaque' } });
    const origLaunch = backend.launch.bind(backend);
    backend.launch = async (spec, hks, sig) => {
      const handle = await origLaunch(spec, hks, sig);
      handle.ref.extra = { ...(handle.ref.extra ?? {}), workspace: repo, branch: spec.branch };
      const origSettle = handle.settle.bind(handle);
      handle.settle = async m => ({ ...(await origSettle(m)), branch: spec.branch });
      return handle;
    };
    return backend;
  };
  const commitBranch = (git: (...a: string[]) => string, repo: string, jobId: string) => {
    git('-C', repo, 'checkout', '-q', '-b', `launch/${jobId}`);
    writeFileSync(join(repo, 'work.txt'), `work-${jobId}\n`);
    git('-C', repo, 'add', 'work.txt');
    git('-C', repo, 'commit', '-q', '-m', 'work');
    const sha = git('-C', repo, 'rev-parse', 'HEAD');
    git('-C', repo, 'checkout', '-q', 'master');
    return sha;
  };

  // 1. Cancel admitted during deliver() git remote get-url aborts before git push and ends as cancelled.
  {
    const fx = makeGitFixture('remote', `#!/usr/bin/env node
import { spawnSync } from 'node:child_process';
import { existsSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
const args = process.argv.slice(2), hooks = __HOOKS__;
if (args.includes('remote') && args.includes('get-url')) {
  writeFileSync(join(hooks, 'entered-remote'), '1');
  const end = Date.now() + 60_000; // Longer than the test waits: only the cancel can end this.
  while (!existsSync(join(hooks, 'release-remote')) && Date.now() < end) {
    Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 15);
  }
}
const r = spawnSync(__REAL_GIT__, args, { stdio: 'inherit' });
process.exit(r.status ?? 1);
`);
    const origPath = process.env.PATH;
    process.env.PATH = `${fx.binDir}:${origPath}`;
    try {
      const backend = makeBackend(fx.repo);
      const h = await harness(t, { backend, cfg: { projects: { repo: { repo_root: fx.repo, base_ref: 'master' } } } });
      const { jobId, thread } = await launched(h, { deliver: { push_branch: true } });
      commitBranch(fx.git, fx.repo, jobId);
      h.inspect(l => l.updateJob(jobId, { workspace: fx.repo, branch: `launch/${jobId}` }));
      backend.finishTurn(jobId, 'done');
      await until(() => h.replies(thread).length === 1, 'turn 1');
      void h.push('delivery', control(thread, jobId, 'settle'));
      await until(() => existsSync(join(fx.hooks, 'entered-remote')), 'deliver inside git remote get-url', GIT_MS);
      await h.push('delivery', control(thread, jobId, 'cancel'));
      await until(() => h.inspect(l => l.job(jobId)?.state === 'ended' && l.pendingOutbox(10, 1e15).length === 0), 'ended', GIT_MS);
      const pushedRefs = fx.git('-C', fx.origin, 'for-each-ref', '--format=%(refname:short)').split('\n').filter(Boolean);
      const terminal = h.statuses(jobId).find(s => ['succeeded', 'failed', 'cancelled'].includes(s.state));
      assert.deepEqual(pushedRefs, [], 'git push must not run behind admitted cancel');
      assert.equal(terminal?.state, 'cancelled');
    } finally { process.env.PATH = origPath; }
  }

  // 2. Cancel arriving AFTER git push has already started does not interrupt git push and reports succeeded with pushed: true.
  {
    const fx = makeGitFixture('push', `#!/usr/bin/env node
import { spawnSync } from 'node:child_process';
import { existsSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
const args = process.argv.slice(2), hooks = __HOOKS__;
if (args.includes('push')) {
  writeFileSync(join(hooks, 'entered-push'), '1');
  const end = Date.now() + 8000;
  while (!existsSync(join(hooks, 'release-push')) && Date.now() < end) {
    Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 15);
  }
}
const r = spawnSync(__REAL_GIT__, args, { stdio: 'inherit' });
process.exit(r.status ?? 1);
`);
    const origPath = process.env.PATH;
    process.env.PATH = `${fx.binDir}:${origPath}`;
    try {
      const backend = makeBackend(fx.repo);
      const h = await harness(t, { backend, cfg: { projects: { repo: { repo_root: fx.repo, base_ref: 'master' } } } });
      const { jobId, thread } = await launched(h, { deliver: { push_branch: true } });
      commitBranch(fx.git, fx.repo, jobId);
      h.inspect(l => l.updateJob(jobId, { workspace: fx.repo, branch: `launch/${jobId}` }));
      backend.finishTurn(jobId, 'done');
      await until(() => h.replies(thread).length === 1, 'turn 1');
      void h.push('delivery', control(thread, jobId, 'settle'));
      await until(() => existsSync(join(fx.hooks, 'entered-push')), 'deliver inside git push', GIT_MS);
      await h.push('delivery', control(thread, jobId, 'cancel'));
      await settle(40);
      writeFileSync(join(fx.hooks, 'release-push'), '1');
      await until(() => h.inspect(l => l.job(jobId)?.state === 'ended' && l.pendingOutbox(10, 1e15).length === 0), 'ended', GIT_MS);
      const pushedRefs = fx.git('-C', fx.origin, 'for-each-ref', '--format=%(refname:short)').split('\n').filter(Boolean);
      const terminal = h.statuses(jobId).find(s => ['succeeded', 'failed', 'cancelled'].includes(s.state));
      assert.deepEqual(pushedRefs, [`launch/${jobId}`], 'already-running git push completes');
      assert.equal(terminal?.state, 'succeeded');
      assert.equal((terminal?.output as Record<string, unknown>)?.pushed, true);
    } finally { process.env.PATH = origPath; }
  }

  // 3. Crash inside deliver() after branch landed at origin with the job's head: restarted launcher reports pushed: true even with a queued cancel.
  {
    const fx = makeGitFixture('crash', `#!/usr/bin/env node
import { spawnSync } from 'node:child_process';
import { existsSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
const args = process.argv.slice(2), hooks = __HOOKS__;
const r = spawnSync(__REAL_GIT__, args, { stdio: 'inherit' });
if (args.includes('push') && r.status === 0) {
  writeFileSync(join(hooks, 'pushed-ok'), '1');
  const end = Date.now() + 8000;
  while (!existsSync(join(hooks, 'release-after-push')) && Date.now() < end) {
    Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 15);
  }
}
process.exit(r.status ?? 1);
`);
    const origPath = process.env.PATH;
    process.env.PATH = `${fx.binDir}:${origPath}`;
    try {
      const backend = makeBackend(fx.repo);
      const h = await harness(t, { backend, cfg: { projects: { repo: { repo_root: fx.repo, base_ref: 'master' } } } });
      const { jobId, thread } = await launched(h, { deliver: { push_branch: true } });
      const headSha = commitBranch(fx.git, fx.repo, jobId);
      h.inspect(l => l.updateJob(jobId, { workspace: fx.repo, branch: `launch/${jobId}` }));
      backend.finishTurn(jobId, 'done');
      await until(() => h.replies(thread).length === 1, 'turn 1');
      void h.push('delivery', control(thread, jobId, 'settle'));
      await until(() => existsSync(join(fx.hooks, 'pushed-ok')), 'git push landed on origin before crash', GIT_MS);
      const c = control(thread, jobId, 'cancel');
      h.inspect(l => l.admit({ deliveryId: c.delivery_id, cursor: 'c-p4-crash', threadId: thread, messageId: c.message.message_id, sender: REQUESTER, delivery: c, receivedAt: h.clock.now() }));
      h.daemon.crash();
      writeFileSync(join(fx.hooks, 'release-after-push'), '1');
      await settle(40);
      await h.restart({ backends: new Map([['fake', backend]]) });
      await until(() => h.inspect(l => l.job(jobId)?.state === 'ended' && l.pendingOutbox(10, 1e15).length === 0), 'ended after restart', GIT_MS);
      const terminal = h.statuses(jobId).find(s => ['succeeded', 'failed', 'cancelled'].includes(s.state));
      assert.equal(fx.git('-C', fx.origin, 'rev-parse', `refs/heads/launch/${jobId}`), headSha);
      assert.equal(terminal?.state, 'succeeded', 'must not falsely cancel or say pushed:false when branch is at remote with job head');
      assert.equal((terminal?.output as Record<string, unknown>)?.pushed, true);
    } finally { process.env.PATH = origPath; }
  }
});

const gitAs = (...args: string[]) => execFileSync('git', ['-c', 'user.name=t', '-c', 'user.email=t@example.invalid', '-c', 'commit.gpgsign=false', ...args], { encoding: 'utf8', stdio: ['ignore', 'pipe', 'ignore'] }).trim();
let readyMade: { root: string; work: string } | undefined; after(() => readyMade && removeTree(readyMade.root));
/** A checkout with one commit, and a bare repository that is its origin. Both are copies of one pair, because some seventy tests need them and on Windows every start of git takes about 0.1 s. */
function pushable(t: TestContext) {
  if (!readyMade) {
    const root = mkdtempSync(join(tmpdir(), 'launcher-pushable-')), bare = join(root, 'origin.git'), repo = join(root, 'repo'), git = (...args: string[]) => gitAs('-C', repo, ...args), commit = (what: string) => git('commit', '-q', '--allow-empty', '-m', what);
    // Without the sample hooks, which are most of the files of a new repository.
    gitAs('init', '-q', '--template=', '--bare', bare); mkdirSync(join(bare, 'hooks')); gitAs('init', '-q', '--template=', '-b', 'master', repo); commit('base'); git('remote', 'add', 'origin', 'ORIGIN');
    git('checkout', '-q', '-b', 'work'); commit('work'); const work = git('rev-parse', 'HEAD'); git('checkout', '-q', 'master'); git('branch', '-q', '-D', 'work');
    assert.ok(existsSync(join(repo, '.git', 'refs', 'heads', 'master')), 'git keeps its branches as files'); readyMade = { root, work };
  }
  const root = mkdtempSync(join(tmpdir(), 'launcher-push-')), bare = join(root, 'origin.git'), repo = join(root, 'repo'), { work } = readyMade; t.after(() => removeTree(root));
  cpSync(readyMade.root, root, { recursive: true }); const config = join(repo, '.git', 'config'); writeFileSync(config, readFileSync(config, 'utf8').replace('ORIGIN', () => JSON.stringify(bare)));
  return { root, bare, repo,
    /** Checks a new branch of this name out, with one more commit. */
    checkoutWork(branch: string) { const ref = join(repo, '.git', 'refs', 'heads', branch); mkdirSync(dirname(ref), { recursive: true }); writeFileSync(ref, `${work}\n`); writeFileSync(join(repo, '.git', 'HEAD'), `ref: refs/heads/${branch}\n`); },
    /** Whether the origin has any branch. */
    landed: () => readdirSync(join(bare, 'refs', 'heads'), { recursive: true, withFileTypes: true }).some(e => e.isFile()) };
}

/** Settles a job whose git push hangs until its limit of 300 s, and returns how the job ended and which calls of git went to the origin.
 * `there`: what the origin has at the branch of the job by then. `push` and `look`: what git push and the git ls-remote behind it do instead. */
async function pushCutOff(t: TestContext, o: { there: 'the head' | 'an older commit' | 'nothing'; push?: 'cannot start'; look?: 'hangs' | 'fails' | 'cannot start'; cancel?: 'push' | 'ls-remote' }) {
  const { root, bare, repo, checkoutWork } = pushable(t), git = gitAs, go = join(root, 'go');
  const { spawn } = childProcess, calls: string[] = [], children: childProcess.ChildProcess[] = [], patch = (fn: typeof spawn) => { childProcess.spawn = fn; syncBuiltinESMExports(); };
  // Before the harness, which waits for the end of the job when it stops the launcher.
  t.after(() => { patch(spawn); for (const child of children) child.kill('SIGKILL'); });
  const h = await harness(t, { cfg: { projects: { repo: { repo_root: repo, base_ref: 'master' } } } }), { jobId, thread } = await launched(h, { deliver: { push_branch: true } }), branch = `launch/${jobId}`;
  h.inspect(l => l.updateJob(jobId, { workspace: repo, branch })); checkoutWork(branch);
  // git ls-remote names this branch too when it is asked for that of the job.
  git('-C', repo, 'push', '-q', bare, `${branch}:refs/heads/other/refs/heads/${branch}`);
  if (o.there !== 'nothing') git('-C', repo, 'push', '-q', bare, `${o.there === 'the head' ? branch : 'master'}:refs/heads/${branch}`);
  patch(((file: string, args: string[], opts: childProcess.SpawnOptions) => {
    const what = ['push', 'ls-remote'].find(name => args.includes(name)); if (!what) return spawn(file, args, opts);
    calls.push(what); if ((what === 'push' ? o.push : o.look) === 'cannot start') return spawn(join(root, 'missing'), args, opts);
    if (what === 'ls-remote' && !o.look && o.cancel !== what) return spawn(file, args, opts);
    // Hangs, or answers once `go` is there.
    const answer = what === 'push' || o.look ? '' : execFileSync(file, args, { encoding: 'utf8' });
    const child = spawn(process.execPath, ['-e', what === 'ls-remote' && o.look === 'fails' ? 'process.exit(128)' :
      `setInterval(() => { if (require('node:fs').existsSync(${JSON.stringify(go)})) process.stdout.write(${JSON.stringify(answer)}, () => process.exit()); }, 10)`], opts);
    children.push(child); return child;
  }) as typeof spawn);
  const called = (what: string) => until(() => calls.includes(what), `git ${what}`, GIT_MS), stop = async () => { await h.push('delivery', control(thread, jobId, 'cancel')); await settle(); };
  void h.push('delivery', control(thread, jobId, 'settle')).catch(() => {}); await called('push');
  if (o.cancel === 'push') await stop();
  if (!o.push) h.clock.advance(300_000);
  if (o.cancel === 'ls-remote') { await called('ls-remote'); await stop(); writeFileSync(go, ''); }
  if (o.look === 'hangs') { await called('ls-remote'); h.clock.advance(29_000); await settle(); assert.equal(ends(h, jobId).length, 0); h.clock.advance(1000); }
  await until(() => ends(h, jobId).length > 0, 'the end of the job', GIT_MS); const [end] = ends(h, jobId);
  return [end.state, (end.output as Record<string, unknown>).pushed, ...calls];
}
for (const [what, o, result] of [
  ['has arrived is reported as pushed', { there: 'the head' }, ['succeeded', true, 'push', 'ls-remote']],
  ['has arrived is reported as pushed although a cancel came during it', { there: 'the head', cancel: 'push' }, ['succeeded', true, 'push', 'ls-remote']],
  ['has arrived is reported as pushed although a cancel came during the look at the origin', { there: 'the head', cancel: 'ls-remote' }, ['succeeded', true, 'push', 'ls-remote']],
  ['has not arrived, with a cancel during the look at the origin, ends the job as cancelled', { there: 'nothing', cancel: 'ls-remote' }, ['cancelled', undefined, 'push', 'ls-remote']],
  ['left an older commit at the branch is not reported as pushed', { there: 'an older commit' }, ['succeeded', false, 'push', 'ls-remote']],
  ['reached only a branch with a similar name is not reported as pushed', { there: 'nothing' }, ['succeeded', false, 'push', 'ls-remote']],
  ['cannot be looked up is not reported as pushed', { there: 'the head', look: 'fails' }, ['succeeded', false, 'push', 'ls-remote']],
  ['cannot be looked up because git does not start is not reported as pushed', { there: 'the head', look: 'cannot start' }, ['succeeded', false, 'push', 'ls-remote']],
  ['cannot be looked up within 30 s is not reported as pushed', { there: 'the head', look: 'hangs' }, ['succeeded', false, 'push', 'ls-remote']],
] as const) test(`a git push that is cut off at its limit and ${what}`, async t => { assert.deepEqual(await pushCutOff(t, o), result); });
test('a git push that could not be started is not looked up at the origin', async t => {
  assert.deepEqual(await pushCutOff(t, { there: 'the head', push: 'cannot start' }), ['succeeded', false, 'push']);
});

/** Settles a job whose git push a hook of the origin refuses, or, with `crash`, one whose launcher died behind the end of the session. Returns what the job says about its branch.
 * `named`: the head that the backend names, which for Codex is HEAD of the workspace. `there`: what the origin has at the branch. `gone`: the workspace has no such branch any more. */
async function pushRefused(t: TestContext, named: 'the tip' | 'an older commit' | 'nothing', there: 'an older commit' | 'nothing' | 'a foreign commit', crash = false, gone = false) {
  const { bare, repo } = pushable(t), git = gitAs, commit = (what: string) => { git('-C', repo, 'commit', '-q', '--allow-empty', '-m', what); return git('-C', repo, 'rev-parse', 'HEAD'); };
  const h = await harness(t, { cfg: { projects: { repo: { repo_root: repo, base_ref: 'master' } } } }), start = h.backend.launch.bind(h.backend); let headSha: string | undefined;
  h.backend.launch = async (...args) => { const handle = await start(...args), end = handle.settle.bind(handle); handle.settle = async mode => ({ ...await end(mode), branch, headSha }); return handle; };
  const { jobId, thread } = await launched(h, { deliver: { push_branch: true } }), branch = `launch/${jobId}`; h.inspect(l => l.updateJob(jobId, { workspace: repo, branch }));
  if (there === 'a foreign commit') { git('-C', repo, 'checkout', '-q', '--detach'); commit('of somebody else'); git('-C', repo, 'push', '-q', bare, `HEAD:refs/heads/${branch}`); git('-C', repo, 'checkout', '-q', 'master'); }
  git('-C', repo, 'checkout', '-q', '-b', branch); const older = commit('first'); if (there === 'an older commit') git('-C', repo, 'push', '-q', bare, `${branch}:refs/heads/${branch}`);
  const tip = commit('second'); headSha = { 'the tip': tip, 'an older commit': older, nothing: undefined }[named];
  writeFileSync(join(bare, 'hooks', 'pre-receive'), '#!/bin/sh\nexit 1\n', { mode: 0o755 }); if (gone) git('-C', repo, 'branch', '-q', '-m', branch, 'renamed');
  if (crash) {
    h.daemon.crash(); h.inspect(l => { l.updateJob(jobId, { state: 'settling' }); l.kv(`lane:${jobId}`).set('ending', JSON.stringify({ mode: 'requested', ended: 'settled', extra: {}, result: { branch, headSha, workspaceKept: true } })); });
    await h.restart(); await tick(h, 15_000); // Until then a cancel can wait at the hub.
  } else await h.push('delivery', control(thread, jobId, 'settle'));
  await until(() => ends(h, jobId).length > 0, 'the end of the job', GIT_MS); const [end] = ends(h, jobId);
  assert.notEqual(git('ls-remote', bare, `refs/heads/${branch}`).split(/\s/)[0], tip); return [end.state, (end.output as Record<string, unknown>).pushed];
}
for (const named of ['the tip', 'an older commit', 'nothing'] as const) for (const there of ['an older commit', 'nothing', 'a foreign commit'] as const) for (const crash of there === 'an older commit' ? [false, true] : [false])
  test(`a git push that the origin refuses is not reported as pushed: the backend names ${named}, the origin has ${there}${crash ? ', and the launcher died before the push' : ''}`, async t => {
    assert.deepEqual(await pushRefused(t, named, there, crash), ['succeeded', false]);
  });
for (const [what, ended, o, result] of [
  ['a settle', 'settled', {}, ['succeeded', true, true]], ['a settle, and the origin refuses the branch', 'settled', { refuses: true }, ['succeeded', false, false]],
  ['a settle, and a cancel is stored', 'settled', { cancel: true }, ['cancelled', undefined, false]],
  ['an expired thread', 'expired', {}, ['failed', undefined, false]], ['a retired requester', 'requester_retired', {}, ['cancelled', undefined, false]],
] as Array<[string, string, { refuses?: true; cancel?: true }, [string, boolean | undefined, boolean]]>) test(`a launcher that died while it ended a session which cannot come back, for ${what}: the next one pushes the branch only for an end that does, and says what came of it`, async t => {
  const { bare, repo, checkoutWork, landed } = pushable(t);
  if (o.refuses) writeFileSync(join(bare, 'hooks', 'pre-receive'), '#!/bin/sh\nexit 1\n', { mode: 0o755 });
  const h = await harness(t, { backend: createFakeBackend({ clock: fakeClock(T0), caps: { resume: 'none' } }), cfg: { projects: { repo: { repo_root: repo, base_ref: 'master' } } } }), { jobId } = await launched(h, { deliver: { push_branch: true } }), branch = `launch/${jobId}`;
  checkoutWork(branch); h.daemon.crash();
  h.inspect(l => { l.updateJob(jobId, { workspace: repo, branch, state: 'settling' }); const lane = l.kv(`lane:${jobId}`); lane.set('ending', JSON.stringify({ mode: 'requested', ended, extra: {} })); if (o.cancel) lane.set('cancel', REQUESTER); });
  h.backend.reattach = async () => { throw new Error('acp_reconnect_outcome_unknown'); }; await h.restart(); if (!o.cancel) await tick(h, 15_000); await until(() => ends(h, jobId).length > 0, 'the end of the job', GIT_MS);
  for (let n = 0; n < 3; n++) await tick(h, 60_000, 5); const all = ends(h, jobId); assert.equal(all.length, 1);
  assert.deepEqual([all[0].state, (all[0].output as Record<string, unknown>).pushed, landed()], result);
});
/** Sees every git that the launcher starts. A push that is not to happen shows at its start, however long git then takes. */
function watchGit(t: TestContext, h: Harness) {
  const { spawn } = childProcess, patch = (fn: typeof spawn) => { childProcess.spawn = fn; syncBuiltinESMExports(); }; let running = 0, started = 0, pushes = 0;
  t.after(() => patch(spawn));
  patch(((file: string, args: string[], opts: childProcess.SpawnOptions) => {
    const child = spawn(file, args, opts); if (!args.includes('-C')) return child;
    running++; started++; if (args.includes('push')) pushes++; child.once('close', () => { running--; }); return child;
  }) as typeof spawn);
  const calm = async (ms: number, real = 20) => { h.clock.advance(ms); for (let seen = -1; seen !== started; real = 20) { seen = started; await settle(real); await until(() => running === 0, 'the end of git', GIT_MS); } };
  return { pushes: () => pushes,
    /** tick(), and until no git runs any more and none has followed. */
    calm,
    /** calm() before a look that says that nothing was pushed: also a push that slow work held up for a moment would show. */
    still: (ms: number) => calm(ms, 200) };
}
/** A job with a branch to push, whose launcher died with this end stored. No backend gives the session back. */
async function endStored(t: TestContext, ended: 'settled' | 'deadline') {
  const { bare, repo, checkoutWork, landed } = pushable(t);
  const h = await harness(t, { backend: createFakeBackend({ clock: fakeClock(T0), caps: { resume: 'none' } }), cfg: { projects: { repo: { repo_root: repo, base_ref: 'master' } } } }), { jobId, thread } = await launched(h, { deliver: { push_branch: true } }), branch = `launch/${jobId}`;
  checkoutWork(branch); h.daemon.crash(); const { deadlineAt } = h.inspect(l => l.job(jobId)!);
  if (ended === 'deadline') h.clock.advance(deadlineAt - h.clock.now() - 5 * 60_000 + 2000);
  h.inspect(l => { l.updateJob(jobId, { workspace: repo, branch, state: 'settling' }); l.kv(`lane:${jobId}`).set('ending', JSON.stringify({ mode: ended === 'settled' ? 'requested' : 'wrapup', ended, extra: {} })); });
  h.backend.reattach = async () => { throw new Error('acp_reconnect_outcome_unknown'); };
  return { h, jobId, thread, deadlineAt, bare, ...watchGit(t, h), open: () => h.inspect(l => l.counts().open), landed,
    result: () => ends(h, jobId).map(e => [e.state, (e.output as Record<string, unknown>).ended ?? (e.output as Record<string, unknown>).error, (e.output as Record<string, unknown>).pushed]) };
}
for (const ended of ['settled', 'deadline'] as const) for (const awayMs of [600, 60_000]) for (const sent of ['a cancel', 'a message', 'nothing'] as const)
  test(`a stored end (${ended}) of a session that cannot come back waits for what the hub holds: ${sent} was sent while no launcher ran${awayMs > 600 ? ', and the hub is away for 60 s more' : ''}`, async t => {
    const s = await endStored(t, ended), { h, jobId, thread } = s, d = sent === 'a cancel' ? control(thread, jobId, 'cancel') : message(thread, REQUESTER, 'go on');
    await h.restart({ awayMs, waiting: sent === 'nothing' ? [] : [d] }); await settle();
    // Longer than any look at the pending jobs. Without the hub nobody knows what it holds.
    for (let ms = 0; ms < awayMs; ms += awayMs / 6) { assert.deepEqual([s.result(), s.open(), s.landed()], [[], 1, false]); await tick(h, awayMs / 6); }
    if (sent !== 'a cancel') { await tick(h, 14_000); assert.deepEqual([s.result(), s.open(), s.landed()], [[], 1, false]); await tick(h, 1000); } // A cancel ends the job as soon as it comes.
    await until(() => s.result().length > 0, 'the end of the job', GIT_MS); for (let n = 0; n < 4; n++) await tick(h, 30_000, 5);
    assert.deepEqual([s.result(), s.open(), s.landed()], sent === 'a cancel' ? [[['cancelled', undefined, undefined]], 0, false] : [[['succeeded', ended, true]], 0, true]);
    if (sent !== 'nothing') { await until(() => finals(h, d).length > 0, 'the receipt'); assert.deepEqual(finals(h, d), [sent === 'a cancel' ? 'processed undefined' : 'failed session_ended']); }
  });
test('a stored end of a session that cannot come back goes on without a note that asks for a cancel when the hub was away for more than 5 minutes', async t => {
  const s = await endStored(t, 'settled'), { h, thread } = s; await h.restart({ awayMs: 400_000 });
  for (let ms = 0; ms < 400_000; ms += 10_000) await tick(h, 10_000, 5); assert.deepEqual([s.result(), h.replies(thread).map(r => r.content.text)], [[], []]);
  await tick(h, 15_000); await until(() => s.result().length > 0, 'the end of the job', GIT_MS); await tick(h, 30_000); assert.deepEqual([s.result(), s.open(), h.replies(thread).length], [[['succeeded', 'settled', true]], 0, 0]);
});
for (const answers of [false, true]) test(`a stored end of a session that cannot come back ${answers ? 'goes on without a note when the first check of its backend answers late' : 'gets a note that asks for a cancel after 5 minutes while the first check of its backend does not answer'}`, async t => {
  const s = await endStored(t, 'settled'), { h, thread } = s, health = h.backend.health.bind(h.backend); let asked = false, letGo!: () => void; const hold = new Promise<void>(r => { letGo = r; }); t.after(() => letGo());
  h.backend.health = async () => { asked = true; await hold; return health(); }; const notes = () => h.replies(thread).filter(r => /cancel it to end it now/.test(r.content.text ?? '')).length;
  const start = h.restart(); await until(() => asked, 'the check'); await settle(5); h.clock.advance(10_000); await start;
  for (let ms = 0; ms < 270_000; ms += 30_000) await tick(h, 30_000, 5); assert.deepEqual([s.result(), s.open(), notes()], [[], 1, 0]);
  if (answers) { letGo(); await until(() => s.result().length > 0, 'the end of the job', GIT_MS); }
  for (let n = 0; n < 4; n++) await tick(h, 30_000); assert.deepEqual([s.result(), s.open(), notes()], answers ? [[['succeeded', 'settled', true]], 0, 0] : [[], 1, 1]);
});
test('a stored end of a session that cannot come back waits until the last call before the deadline when the hub does not come back', async t => {
  const s = await endStored(t, 'settled'), { h } = s; await h.restart({ awayMs: 30 * DAY }); const left = () => s.deadlineAt - h.clock.now();
  while (left() > 16_000) await tick(h, Math.min(left() - 16_000, left() > 3_600_000 ? 600_000 : 30_000), 3);
  await settle(); assert.deepEqual([s.result(), s.open()], [[], 1]); await tick(h, 1000); await until(() => s.result().length > 0, 'the end of the job'); assert.deepEqual([s.result(), s.open(), s.landed()], [[['failed', 'outcome_unknown', undefined]], 0, false]);
});
test('a job whose stored end goes on in a push that outlasts the deadline margin ends with that push, not as unknown', async t => {
  const s = await endStored(t, 'deadline'), { h } = s, inside = join(s.bare, 'inside'), go = join(s.bare, 'go'); t.after(() => { try { writeFileSync(go, ''); } catch { /* It is removed already. */ } });
  writeFileSync(join(s.bare, 'hooks', 'pre-receive'), `#!/bin/sh\ntouch '${inside}'\ni=0; while [ ! -e '${go}' ] && [ $i -lt 600 ]; do sleep 0.1; i=$((i+1)); done\n`, { mode: 0o755 });
  await h.restart(); await tick(h, 15_000); await until(() => existsSync(inside), 'the push', GIT_MS);
  for (let ms = 0; ms < 180_000; ms += 10_000) { await tick(h, 10_000, 5); assert.deepEqual([s.result(), s.open()], [[], 1]); }
  writeFileSync(go, ''); await until(() => s.result().length > 0, 'the end of the job', GIT_MS); assert.ok(h.clock.now() < s.deadlineAt); assert.deepEqual([s.result(), s.landed()], [[['succeeded', 'deadline', true]], true]);
});
for (const left of [240, 100, 60]) for (const mark of ['no mark', 'a mark from an earlier start'] as const) test(`a stored settle ends its job as settled when the next launcher starts ${left} s before the deadline with ${mark}`, async t => {
  const s = await endStored(t, 'settled'), { h, jobId } = s, since = h.clock.now(); h.clock.advance(s.deadlineAt - since - left * 1000);
  if (mark !== 'no mark') h.inspect(l => { l.updateJob(jobId, { reattachPending: true }); l.kv('reattach').set(jobId, JSON.stringify({ since, nextAt: 0, noted: true })); });
  await h.restart(); await settle(); await tick(h, 15_000); await until(() => s.result().length > 0, 'the end of the job', GIT_MS); await tick(h, 1000); assert.deepEqual([s.result(), s.open()], [[['succeeded', 'settled', true]], 0]);
});
for (const ended of ['settled', 'deadline'] as const) for (const behind of [5, 10, 3600]) test(`a stored end (${ended}) ends its job as unknown at once, without a push, when the next launcher starts ${behind} s behind the deadline`, async t => {
  const s = await endStored(t, ended), { h } = s; h.clock.advance(s.deadlineAt - h.clock.now() + behind * 1000);
  await h.restart(); await settle(); assert.deepEqual([s.result(), s.open()], [[['failed', 'outcome_unknown', undefined]], 0]);
  // Past the word of the hub that nothing more waits, and past the last call.
  for (let n = 0; n < 6; n++) await tick(h, 10_000, 5); assert.deepEqual([s.result(), s.open(), s.landed()], [[['failed', 'outcome_unknown', undefined]], 0, false]);
});
for (const when of ['its push has reached the origin and not returned', 'it waits for what the hub holds'] as const) test(`a stored settle ends its job as settled when the machine sleeps over the deadline while ${when}`, async t => {
  const s = await endStored(t, 'settled'), { h } = s, inside = join(s.bare, 'inside'), go = join(s.bare, 'go'), pushes = when.startsWith('its push'); t.after(() => { try { writeFileSync(go, ''); } catch { /* It is removed already. */ } });
  if (pushes) writeFileSync(join(s.bare, 'hooks', 'post-receive'), `#!/bin/sh\ntouch '${inside}'\ni=0; while [ ! -e '${go}' ] && [ $i -lt 600 ]; do sleep 0.1; i=$((i+1)); done\n`, { mode: 0o755 });
  h.clock.advance(s.deadlineAt - h.clock.now() - 600_000); await h.restart(); await tick(h, pushes ? 15_000 : 5000); if (pushes) await until(() => existsSync(inside), 'the push', GIT_MS);
  const now = h.clock.now; h.clock.now = () => now() + 720_000; assert.ok(h.clock.now() > s.deadlineAt); // A timer does not count that time.
  if (pushes) { await tick(h, 16_000); assert.deepEqual([s.result(), s.open(), s.landed()], [[], 1, true]); writeFileSync(go, ''); } else await tick(h, 10_000); // Past the next look at the unattached jobs.
  await until(() => s.result().length > 0, 'the end of the job', GIT_MS); await tick(h, 60_000); assert.deepEqual([s.result(), s.open(), s.landed()], [[['succeeded', 'settled', true]], 0, true]);
});
const WAYS = ['its session was already over', 'its settle was still queued in the ledger', 'its settle was taken on and the ledger refused the end', 'the grace of its retired requester has run out', 'its thread has expired'] as const;
/** As endStored() with a settle, but the launcher died in another moment, or something else carries the end out at the next start. `resumes`: the backend gives the idle session back. */
async function endLeft(t: TestContext, way: typeof WAYS[number] | 'its wrap-up turn has ended', resumes = false) {
  const s = await endStored(t, 'settled'), { h, jobId, thread } = s, settled = control(thread, jobId, 'settle'), backend = resumes ? createFakeBackend({ clock: h.clock }) : h.backend;
  if (resumes) {
    const handle = await backend.launch({ jobId, tag: `vl-${jobId}`, title: 't', prompt: 'p', attachments: [], branch: `launch/${jobId}`, project: { alias: 'repo', repoRoot: h.inspect(l => l.job(jobId)!.workspace!), baseRef: 'master' }, preset: 'test', permissionMode: 'ask', env: {} } as never, { onEvent() {} } as never);
    backend.finishTurn(jobId, 'done'); backend.reattach = async () => ({ found: 'live', handle });
  }
  h.inspect(l => {
    const lane = l.kv(`lane:${jobId}`); if (resumes) l.updateJob(jobId, { sessionKind: 'idle' });
    if (way === 'its session was already over') lane.set('ending', JSON.stringify({ mode: 'requested', ended: 'settled', extra: {}, result: { branch: `launch/${jobId}`, workspaceKept: true } }));
    if (way.startsWith('its settle') || way.startsWith('its wrap-up')) { lane.delete('ending'); l.updateJob(jobId, { state: 'running' }); }
    if (way.startsWith('its wrap-up')) { lane.set('wrapup', JSON.stringify({ state: 'sent', extra: { quiescence: 'proven' } })); lane.set('awaitingTurn', '1'); }
    if (way.startsWith('the grace')) l.kv('daemon').set(`retire:${jobId}`, String(h.clock.now() - 1));
    if (way.startsWith('its thread')) l.enqueue('send', 'vl.nt.late', { idempotency_key: 'vl.nt.late', kind: 'message', thread_id: thread, priority: 'wake_idle', content: { text: 'late' } }, jobId);
  });
  if (way.startsWith('its settle')) admit(h, settled);
  if (way.endsWith('refused the end')) h.inspect(l => { l.kv(`lane:${jobId}`).set(`control:${settled.delivery_id}`, JSON.stringify({ command: 'settle', state: 'claimed', turnSeq: 0 })); l.finishIngress(settled.delivery_id, 'done'); });
  if (way.startsWith('the grace')) h.hub.setPeers([directoryEntry({ peer_id: LAUNCHER, name: 'launcher-test', kind: 'launcher' }), directoryEntry({ peer_id: OPERATOR, name: 'operator', kind: 'operator' })]);
  if (way.startsWith('its thread')) h.hub.failNext('/v1/messages', 422, { error: { code: 'expired', message: 'expired', details: {} } });
  return { ...s, settled, start: (o: { awayMs?: number; waiting?: Delivery[] } = {}) => h.restart({ ...o, backends: new Map([['fake', backend]]) }) };
}
for (const [way, resumes] of [...WAYS.map(way => [way, false] as const), [WAYS[0], true], [WAYS[1], true], ['its wrap-up turn has ended', true]] as const) for (const sent of ['a cancel', 'nothing'] as const)
  test(`a branch is not pushed before the launcher has read what waited at the hub: ${way}${resumes ? ', and its backend gives the session back' : ''}; ${sent} was sent while no launcher ran`, async t => {
    const s = await endLeft(t, way, resumes), { h, jobId, thread } = s, d = control(thread, jobId, 'cancel'), ended = way.startsWith('its wrap-up') ? 'idle_wrapup' : 'settled';
    await s.start({ awayMs: 10_000, waiting: sent === 'nothing' ? [] : [d] });
    for (const ms of [1, 1999]) await s.calm(ms); await s.still(3000); assert.deepEqual([s.result(), s.open(), s.pushes()], [[], 1, 0]); await s.calm(5000); if (sent === 'nothing') { await s.still(14_000); assert.deepEqual([s.result(), s.open(), s.pushes()], [[], 1, 0]); await tick(h, 1000); } // A cancel ends the job as soon as it comes.
    await until(() => s.result().length > 0, 'the end of the job', GIT_MS); for (let n = 0; n < 4; n++) await tick(h, 30_000, 5);
    assert.deepEqual([s.result(), s.open(), s.landed(), s.pushes()], sent === 'a cancel' ? [[['cancelled', undefined, undefined]], 0, false, 0] : [[['succeeded', ended, true]], 0, true, 1]);
    if (sent === 'a cancel') { await until(() => finals(h, d).length > 0, 'the receipt'); assert.deepEqual(finals(h, d), ['processed undefined']); }
    if (way.startsWith('its settle')) assert.deepEqual(finals(h, s.settled), ['processed undefined']);
    assert.equal(h.replies(thread).filter(r => /cancel it to end it now/.test(r.content.text ?? '')).length, 0);
  });
const notPushed = (h: Harness) => h.log.entries.filter(e => e.msg === 'launch branch not pushed').map(e => (e.meta as { reason: string }).reason);
/** What the killed launcher did right before it died. */
const pushedBefore = (s: Awaited<ReturnType<typeof endLeft>>) => execFileSync('git', ['-C', s.h.inspect(l => l.job(s.jobId)!.workspace!), 'push', '-q', s.bare, `launch/${s.jobId}:refs/heads/launch/${s.jobId}`], { stdio: 'ignore' });
for (const behind of [5, 3600]) for (const pushed of [false, true]) test(`a job whose session was already over ends without a push when the next launcher starts ${behind} s behind the deadline${pushed ? ', and says so when the killed one had pushed' : ''}`, async t => {
  const s = await endLeft(t, 'its session was already over'), { h } = s; if (pushed) pushedBefore(s); h.clock.advance(s.deadlineAt - h.clock.now() + behind * 1000); await s.start();
  await until(() => s.result().length > 0, 'the end of the job', GIT_MS); for (let n = 0; n < 6; n++) await tick(h, 10_000, 5); assert.deepEqual([s.result(), s.open(), s.landed()], [[['succeeded', 'settled', pushed]], 0, pushed]); assert.deepEqual(notPushed(h), pushed ? [] : ['the launcher started after the deadline']);
});
test('a job whose session was already over ends at its last call without a push when the hub does not come back', async t => {
  const s = await endLeft(t, 'its session was already over'), { h } = s, left = () => s.deadlineAt - h.clock.now(); await s.start({ awayMs: 30 * DAY });
  while (left() > 16_000) await tick(h, Math.min(left() - 16_000, left() > 3_600_000 ? 600_000 : 30_000), 3);
  await settle(); assert.deepEqual([s.result(), s.open()], [[], 1]); await tick(h, 1000); await until(() => s.result().length > 0, 'the end of the job'); assert.deepEqual([s.result(), s.open(), s.landed(), notPushed(h)], [[['succeeded', 'settled', false]], 0, false, ['the hub could not be read before the deadline']]);
});
for (const what of ['whose branch is not to be pushed', 'whose branch the killed launcher has pushed'] as const) test(`a job ${what} and whose session was already over does not wait for the hub`, async t => {
  const s = await endLeft(t, 'its session was already over'), { h, jobId } = s, pushed = what.endsWith('has pushed');
  if (pushed) pushedBefore(s); else h.inspect(l => l.updateJob(jobId, { input: { ...l.job(jobId)!.input, deliver: { push_branch: false } } }));
  await s.start({ awayMs: 30 * DAY }); await until(() => s.result().length > 0, 'the end of the job', GIT_MS); assert.deepEqual([s.result(), s.open(), s.landed()], [[['succeeded', 'settled', pushed]], 0, pushed]);
});
for (const next of ['stopped', 'killed'] as const) test(`a push that waits for the hub is not made when the launcher is ${next}, and the one behind it waits again`, async t => {
  const s = await endLeft(t, 'its session was already over'), { h } = s; await s.start({ awayMs: 5000 }); await s.calm(1); await s.still(2000); if (next === 'stopped') await h.daemon.stop();
  assert.deepEqual([s.result(), s.pushes()], [[], 0]); await s.start(); await s.still(14_000); assert.deepEqual([s.result(), s.pushes()], [[], 0]);
  await tick(h, 1000); await until(() => s.result().length > 0, 'the end of the job', GIT_MS); await tick(h, 30_000); assert.deepEqual([s.result(), s.open(), s.landed()], [[['succeeded', 'settled', true]], 0, true]);
});
test('no note says that a job waits for its backend when its session was already over, the first check of the backend does not answer and the hub is away', async t => {
  const s = await endLeft(t, 'its session was already over', true), { h, jobId, thread } = s, { reattach } = h.backend, b = createFakeBackend({ clock: h.clock }); let asked = false, letGo!: () => void; const never = new Promise<void>(r => { letGo = r; }); t.after(() => letGo()); b.reattach = reattach;
  h.inspect(l => l.kv('daemon').set('caps:fake', JSON.stringify({ ...JSON.parse(l.kv('daemon').get('caps:fake')!), resume: 'transcript' }))); b.health = async () => { asked = true; await never; return { ok: true, version: 'late' }; };
  const start = h.restart({ awayMs: 400_000, backends: new Map([['fake', b]]) }); await until(() => asked, 'the check'); await settle(5); h.clock.advance(10_000); await start;
  for (let ms = 0; ms < 400_000; ms += 10_000) await tick(h, 10_000, 5); assert.deepEqual([s.result(), s.open(), h.inspect(l => l.job(jobId)!.reattachPending)], [[], 1, false]);
  await tick(h, 15_000); await until(() => s.result().length > 0, 'the end of the job', GIT_MS); await tick(h, 30_000); assert.deepEqual([s.result(), s.landed(), h.replies(thread).map(r => r.content.text)], [[['succeeded', 'settled', true]], true, []]);
});
for (const resumes of [false, true]) for (const sent of ['while no launcher ran', 'before the launcher had read the hub'] as const) for (const then of ['a cancel', 'nothing'] as const) test(`a branch is not pushed at once for a settle that was sent ${sent}${resumes ? ' and whose backend gives the session back' : ''}: ${then} comes behind it`, async t => {
  const s = await endLeft(t, WAYS[1], resumes), { h, jobId, thread } = s, stop = control(thread, jobId, 'cancel'); h.inspect(l => l.finishIngress(s.settled.delivery_id, 'done'));
  const late = control(thread, jobId, 'settle'); const first = sent.startsWith('while'), now = () => { late.message.created_at = new Date(h.clock.now()).toISOString(); }; now(); h.clock.advance(1000); await s.start({ waiting: first ? [late] : [] }); if (!first) { now(); void h.push('delivery', late); } await s.still(1000); assert.deepEqual([s.result(), s.pushes()], [[], 0]);
  if (then === 'a cancel') await h.push('delivery', stop); else await tick(h, 14_000);
  await until(() => s.result().length > 0, 'the end of the job', GIT_MS); await tick(h, 30_000); assert.deepEqual([s.result(), s.open(), s.landed()], then === 'a cancel' ? [[['cancelled', undefined, undefined]], 0, false] : [[['succeeded', 'settled', true]], 0, true]);
});
for (const [what, way] of [['a second settle that was sent while no launcher ran', WAYS[0]], ['its settle, which the hub brings once more', WAYS[1]]] as const) for (const then of ['a cancel', 'nothing'] as const)
  test(`the push for an end from before the restart waits for the hub also behind ${what}, with ${then} behind that`, async t => {
    const s = await endLeft(t, way), { h, jobId, thread } = s; await s.start(); await s.calm(1000);
    await h.push('delivery', way === WAYS[1] ? s.settled : control(thread, jobId, 'settle')); await s.still(1000); assert.deepEqual([s.result(), s.pushes()], [[], 0]);
    if (then === 'a cancel') await h.push('delivery', control(thread, jobId, 'cancel')); else await tick(h, 13_000);
    await until(() => s.result().length > 0, 'the end of the job', GIT_MS); await tick(h, 30_000); assert.deepEqual([s.result(), s.open(), s.landed()], then === 'a cancel' ? [[['cancelled', undefined, undefined]], 0, false] : [[['succeeded', 'settled', true]], 0, true]);
  });
/** Refuses the first `times` writes of this launcher for which `which` is true. */
function refuse(t: TestContext, times: number, which: (sql: string, args: string[]) => boolean): () => number {
  let left = times; t.after(gateWrites((run, sql, args) => { if (left && which(sql, args.map(String))) { left--; throw new Error('injected'); } return run(); })); return () => left;
}
const marksDone = (id: string) => (sql: string, args: string[]) => /INTO ingress/.test(sql) && args[0] === id && !args[1].includes('"state":"queued"');
for (const [how, times, result] of [['as asked', 1, ['succeeded', 'settled', true]], ['as cancelled, by a cancel that comes meanwhile', 1, ['cancelled', undefined, undefined]], ['at its last call', 1, ['failed', 'outcome_unknown', undefined]],
  ['as asked, by one more launcher', 1, ['succeeded', 'settled', true]], ['as asked, and the ledger refuses that twice', 2, ['succeeded', 'settled', true]]] as const)
  test(`a settle whose end is stored is answered by the end of the job alone when the ledger does not mark its delivery as done: it ends ${how}`, async t => {
    const s = await endLeft(t, WAYS[1]), { h, jobId, thread } = s, id = s.settled.delivery_id, left = refuse(t, times, marksDone(id)), last = how === 'at its last call', until15 = () => s.deadlineAt - h.clock.now() - 15_000;
    await s.start({ awayMs: last ? 30 * DAY : 10_000 }); await until(() => left() === 0, 'the refused writes'); await s.still(1); assert.deepEqual([s.result(), s.open(), s.pushes(), finals(h, s.settled)], [[], 1, 0, []]);
    if (how.endsWith('one more launcher')) { await s.start(); await s.still(1); assert.deepEqual([s.result(), s.pushes(), finals(h, s.settled)], [[], 0, []]); }
    if (last) while (until15() > 0) await tick(h, Math.min(until15(), until15() > 3_600_000 ? 600_000 : 30_000), 3); else await tick(h, 10_000, 100);
    if (result[0] === 'cancelled') await h.push('delivery', control(thread, jobId, 'cancel')); else if (!last) await tick(h, 15_000);
    await until(() => s.result().length > 0 && finals(h, s.settled).length > 0, 'the end of the job and the receipt', GIT_MS); for (let n = 0; n < 4; n++) await tick(h, 30_000, 5);
    assert.deepEqual([s.result(), s.open(), finals(h, s.settled), h.inspect(l => l.isQueued(id))], [[result], 0, ['processed undefined'], false]);
  });
test('a settle that a failed read keeps from replacing a stored idle end is answered as failed at once, because that end can give way to its wrap-up turn', async t => {
  const h = await harness(t), { backend } = h, { jobId, thread } = await launched(h, { idle: { wrapup_turn: true } }), d = control(thread, jobId, 'settle'), more = message(thread, REQUESTER, 'one more thing'); more.message.priority = 'wake_idle'; // A turn of its own.
  backend.finishTurn(jobId, 'the result'); await until(() => h.replies(thread).length === 1, 'the reply'); await settle(50); h.daemon.crash();
  h.inspect(l => l.kv(`lane:${jobId}`).set('ending', JSON.stringify({ mode: 'wrapup', ended: 'idle_wrapup', extra: { quiescence: 'proven' } })));
  const again = backend.reattach.bind(backend); let away = true, heal: (() => void) | undefined; backend.reattach = async (...a) => { if (away) throw new Error('away'); return again(...a); }; await h.restart(); await settle(100);
  // The read right behind the write that takes the settle on.
  t.after(gateWrites((run, sql, args) => { const r = run(); if (!heal && /INTO kv/.test(sql) && args.includes(`control:${d.delivery_id}`)) heal = failReads(/^SELECT data FROM jobs/, 1); return r; }));
  await h.push('delivery', d); await until(() => finals(h, d).length > 0, 'the receipt'); heal!(); assert.deepEqual(finals(h, d), ['failed internal_error']);
  away = false; for (let n = 0; n < 60 && !backend.sessions()[0].sent.length; n++) await tick(h, 1000, 10); assert.equal(backend.sessions()[0].sent.length, 1, 'the wrap-up turn');
  await h.push('delivery', more); await settle(50); backend.finishTurn(jobId, 'wrapped up'); await until(() => backend.sessions()[0].sent.length === 2, 'the message'); backend.finishTurn(jobId, 'done'); await until(() => h.replies(thread).length === 3, 'the replies');
  await h.restart(); for (let n = 0; n < 6; n++) await tick(h, 10_000, 20); assert.deepEqual([ends(h, jobId), h.inspect(l => l.counts().open), finals(h, d)], [[], 1, ['failed internal_error']]); // The session goes on, and nothing takes the refused settle up again.
});
for (const over of [true, false]) test(`a job from before the restart whose session ${over ? 'is over holds no place for a session' : 'was open at the kill keeps its place'} while its push waits for the hub`, async t => {
  const s = await endStored(t, 'settled'), { h, jobId } = s, next = launch(h.clock.now()), id = 'job_01JD3Q5H2A4C6E8G0J2M4N6P9Z', file = () => (JSON.parse(readFileSync(join(h.dir, 'status.json'), 'utf8')) as { sessions: number }).sessions;
  if (over) h.inspect(l => l.kv(`lane:${jobId}`).set('ending', JSON.stringify({ mode: 'requested', ended: 'settled', extra: {}, result: { branch: `launch/${jobId}`, workspaceKept: true } })));
  h.cfg.limits.max_sessions = 1; Object.assign(next.message.metadata, { 'vecnet.job_id': id }); await h.restart({ awayMs: 60_000, waiting: [next] });
  await tick(h, 31_000, 100); assert.deepEqual([s.result(), h.inspect(l => l.counts()).open, h.inspect(l => l.counts()).unparked, file()], [[], 1, over ? 0 : 1, 0]); // The file is written every 30 s.
  await tick(h, 29_000, 100); await until(() => h.statuses(id).length > 1 || h.statuses(id).some(x => x.state === 'failed'), 'what became of the launch'); assert.deepEqual([h.statuses(id).at(-1)!.state, s.result()], [over ? 'running' : 'failed', []]);
  if (!over) assert.equal((h.statuses(id).at(-1)!.output as Record<string, unknown>).error, 'cap_reached');
});
test('a stored end that cannot be read refuses no launch of another job, and its job counts as a session in the status file', async t => {
  const h = await harness(t, { backend: createFakeBackend({ clock: fakeClock(T0), caps: { resume: 'none' } }) }), { jobId } = await launched(h), file = () => (JSON.parse(readFileSync(join(h.dir, 'status.json'), 'utf8')) as { sessions: number }).sessions;
  assert.equal(file(), 1); h.inspect(l => l.kv(`lane:${jobId}`).set('ending', '{"mode":"requ'));
  const next = launch(h.clock.now()), id = 'job_01JD3Q5H2A4C6E8G0J2M4N6P9Z'; Object.assign(next.message.metadata, { 'vecnet.job_id': id }); await h.push('delivery', next);
  await until(() => h.statuses(id).some(x => x.state === 'running') || finals(h, next).length > 0, 'what became of the launch'); assert.deepEqual([h.statuses(id).map(x => x.state), finals(h, next)], [['accepted', 'running'], []]);
  await tick(h, 31_000, 50); assert.deepEqual([h.inspect(l => l.counts()).unparked, file()], [2, 2]);
});
test('a stored end that cannot be read does not keep the launcher from starting while the first check of its backend does not answer', async t => {
  const h = await harness(t), { jobId } = await launched(h), b = createFakeBackend({ clock: h.clock }), other = createFakeBackend({ clock: h.clock }); let asked = false, letGo!: () => void; const never = new Promise<void>(r => { letGo = r; }); t.after(() => letGo());
  h.daemon.crash(); h.inspect(l => l.kv(`lane:${jobId}`).set('ending', '{"mode":"requ')); b.health = async () => { asked = true; await never; return { ok: true, version: 'late' }; };
  const start = h.restart({ backends: new Map([['fake', b], ['other', other]]) }); await until(() => asked, 'the check'); await settle(5); h.clock.advance(10_000); await start;
  assert.deepEqual(h.inspect(l => [l.job(jobId)!.state, l.job(jobId)!.reattachPending]), ['running', true]);
});
/** The next launcher starts 40 minutes before the deadline of this job, so that a test need not go through the whole day. */
const nearDeadline = (h: Harness, jobId: string) => h.clock.advance(h.inspect(l => l.job(jobId)!.deadlineAt) - h.clock.now() - 40 * 60_000);
for (const resumes of [true, false]) for (const late of [false, true]) for (const then of ['a cancel', 'a settle', 'its deadline'] as const)
  test(`a job whose stored end cannot be read ends by ${then} behind a restart, and the job beside it goes on: its backend ${resumes ? 'gives the session back' : 'cannot resume'}${late ? ' and answers its first check late' : ''}`, async t => {
    const h = await harness(t, { backend: createFakeBackend({ clock: fakeClock(T0), caps: { resume: resumes ? 'transcript' : 'none' } }) }), { jobId, thread } = await launched(h), other = launch(h.clock.now()), id = 'job_01JD3Q5H2A4C6E8G0J2M4N6P9Z';
    Object.assign(other.message.metadata, { 'vecnet.job_id': id }); Object.assign(other.message, { thread_id: 'thr_01JD3Q5H2A4C6E8G0J2M4N6P9Z', message_id: 'msg_01JD3Q5H2A4C6E8G0J2M4N6P9Z' }); other.delivery_id = 'dly_01JD3Q5H2A4C6E8G0J2M4N6P9Z';
    await h.push('delivery', other); await until(() => h.statuses(id).some(x => x.state === 'running'), 'the other job'); h.daemon.crash();
    h.inspect(l => { l.updateJob(jobId, { state: 'settling' }); l.kv(`lane:${jobId}`).set('ending', '{"mode":"requ'); }); if (then === 'its deadline') nearDeadline(h, jobId);
    if (!resumes) h.backend.reattach = async () => { throw new Error('acp_reconnect_outcome_unknown'); };
    const health = h.backend.health.bind(h.backend); let asked = false, letGo!: () => void; const hold = new Promise<void>(r => { letGo = r; }); t.after(() => letGo());
    if (late) { h.backend.health = async () => { asked = true; await hold; return health(); }; const start = h.restart(); await until(() => asked, 'the check'); await settle(5); h.clock.advance(10_000); await start; letGo(); } else await h.restart();
    await tick(h, 16_000, 50); assert.ok(h.log.entries.some(e => e.msg === 'took a stored end that cannot be read out of the way; the ledger keeps it under kv ending:unreadable')); assert.equal(h.inspect(l => l.kv('ending:unreadable').get(jobId)), '{"mode":"requ');
    const d = then === 'its deadline' ? undefined : control(thread, jobId, then === 'a cancel' ? 'cancel' : 'settle'), beside = control(other.message.thread_id, id, 'settle'); if (d) void h.push('delivery', d).catch(() => {}); void h.push('delivery', beside).catch(() => {});
    for (let n = 0; n < 20 && !ends(h, id).length; n++) await tick(h, 30_000, 5); assert.equal(ends(h, id).length, 1, 'the job beside it');
    if (d) for (let n = 0; n < 20 && !ends(h, jobId).length; n++) await tick(h, 30_000, 5); else await untilDeadline(h, jobId, () => ends(h, jobId).length > 0);
    await until(() => ends(h, jobId).length > 0, 'the end of the job'); await settle(); assert.deepEqual([ends(h, jobId).length, h.inspect(l => l.counts().open)], [1, 0]);
    if (then === 'a cancel') assert.equal(ends(h, jobId)[0].state, 'cancelled'); if (d) { await until(() => finals(h, d).length > 0, 'the receipt'); assert.equal(finals(h, d).length, 1); }
    const end = ends(h, jobId)[0], output = end.output as Record<string, unknown>;
    assert.deepEqual([end.state, output.ended ?? output.error], then === 'a cancel' ? ['cancelled', undefined] : then === 'a settle' ? ['succeeded', 'settled'] : resumes ? ['succeeded', 'deadline'] : ['failed', 'outcome_unknown']);
    if (d) assert.deepEqual(finals(h, d), ['processed undefined']); assert.deepEqual([ends(h, id)[0].state, finals(h, beside)], ['succeeded', ['processed undefined']]);
  });
for (const resumes of [true, false]) for (const state of ['running', 'settling', 'launching', 'accepted'] as const) for (const kept of ['a cancel', 'a settle', 'nothing'] as const)
  test(`a job whose stored end cannot be read ends once when ${kept} was stored beside it and it was ${state}: its backend ${resumes ? 'gives the session back' : 'cannot resume'}`, async t => {
    const h = await harness(t, { backend: createFakeBackend({ clock: fakeClock(T0), caps: { resume: resumes ? 'transcript' : 'none' } }) }), { jobId, thread } = await launched(h), d = control(thread, jobId, 'settle'); h.daemon.crash();
    h.inspect(l => {
      const lane = l.kv(`lane:${jobId}`); lane.set('ending', '{"mode":"requ'); l.updateJob(jobId, { state, ...(state === 'launching' || state === 'accepted' ? { sessionRef: null } : {}) });
      if (kept === 'a cancel') lane.set('cancel', REQUESTER);
    });
    if (kept === 'a settle') { admit(h, d); h.inspect(l => { l.kv(`lane:${jobId}`).set(`control:${d.delivery_id}`, JSON.stringify({ command: 'settle', state: 'claimed', turnSeq: 0 })); l.finishIngress(d.delivery_id, 'done'); }); }
    if (!resumes) h.backend.reattach = async () => { throw new Error('acp_reconnect_outcome_unknown'); }; if (kept === 'nothing') nearDeadline(h, jobId);
    await h.restart(); await tick(h, 16_000, 50); for (let n = 0; n < 20 && !ends(h, jobId).length; n++) await tick(h, 30_000, 5);
    if (kept === 'nothing') await untilDeadline(h, jobId, () => ends(h, jobId).length > 0);
    await until(() => ends(h, jobId).length > 0, 'the end of the job'); await tick(h, 30_000); assert.deepEqual([ends(h, jobId).length, h.inspect(l => l.counts().open)], [1, 0]);
    const end = ends(h, jobId)[0], output = end.output as Record<string, unknown>, comes = resumes || state === 'accepted'; // An accepted job is launched, so it has a session.
    assert.deepEqual([end.state, output.ended ?? output.error], kept === 'a cancel' ? ['cancelled', undefined] : kept === 'a settle' ? ['succeeded', 'settled'] : comes ? ['succeeded', 'deadline'] : ['failed', 'outcome_unknown']);
    if (kept === 'a settle') assert.deepEqual(finals(h, d), ['processed undefined']);
  });
for (const queued of [true, false]) for (const sent of ['a cancel', 'nothing'] as const)
  test(`a settled job whose session was already over ends as settled although its stored end cannot be read: its settle is ${queued ? 'still queued' : 'done'} in the ledger, ${sent} was sent while no launcher ran`, async t => {
    const s = await endStored(t, 'settled'), { h, jobId, thread } = s, d = control(thread, jobId, 'settle'), stop = control(thread, jobId, 'cancel'); admit(h, d);
    h.inspect(l => { const lane = l.kv(`lane:${jobId}`); lane.set('ending', '{"mode":"requested","ended":"settled","extra":{},"resu'); lane.set(`control:${d.delivery_id}`, JSON.stringify({ command: 'settle', state: 'claimed', turnSeq: 0 })); if (!queued) l.finishIngress(d.delivery_id, 'done'); });
    h.backend.reattach = async () => ({ found: 'none' }); await h.restart({ waiting: sent === 'nothing' ? [] : [stop] }); await s.still(1000); assert.equal(s.pushes(), 0);
    // A settle that is done waits for the second look at its backend, as with an end that can be read.
    if (sent === 'nothing') { await s.calm(15_000); await s.calm(15_000); } await until(() => s.result().length > 0, 'the end of the job', GIT_MS); await tick(h, 30_000);
    assert.deepEqual([s.result(), s.open(), s.landed(), finals(h, d)], sent === 'nothing' ? [[['succeeded', 'settled', true]], 0, true, ['processed undefined']] : [[['cancelled', undefined, undefined]], 0, false, ['processed undefined']]);
    if (sent !== 'nothing') assert.deepEqual(finals(h, stop), ['processed undefined']);
  });
test('only a stored end that cannot be read is taken out of the way, and only a job that has a session counts as running again', async t => {
  const h = await harness(t), { jobId } = await launched(h); h.daemon.crash(); const good = JSON.stringify({ mode: 'requested', ended: 'settled', extra: {} });
  for (const raw of ['{"mode":"requ', 'null', '7', '[]', '{"mode":"requested","extra":{}}', good]) for (const sessionRef of [h.inspect(l => l.job(jobId)!.sessionRef), null]) h.inspect(l => {
    const lane = l.kv(`lane:${jobId}`), aside = l.kv('ending:unreadable'), { sessionRef: before } = l.job(jobId)!; aside.delete(jobId); lane.set('ending', raw); l.updateJob(jobId, { state: 'settling', sessionRef });
    setUnreadableEndsAside(l, h.log); const state = l.job(jobId)!.state, what = `${raw} ${sessionRef ? 'with' : 'without'} a session`; l.updateJob(jobId, { sessionRef: before });
    assert.deepEqual([lane.get('ending'), aside.get(jobId), state], raw === good ? [good, undefined, 'settling'] : [undefined, raw, sessionRef ? 'running' : 'settling'], what);
  });
});
test('a settled end takes the place of a stored end that cannot be read only for a settle that was taken on and has no answer', async t => {
  const h = await harness(t), { jobId } = await launched(h); h.daemon.crash(); const settled = JSON.stringify({ mode: 'requested', ended: 'settled', extra: {} }), row = (command: string, state: string) => JSON.stringify({ command, state, turnSeq: 0 });
  for (const [what, rows, again] of [['a settle', [row('settle', 'claimed')], true], ['a settle that is done', [row('settle', 'done')], false], ['an interrupt', [row('interrupt', 'claimed')], false], ['a settle that was refused', [row('settle', 'claimed')], false], ['a settle that was not relayed', [row('settle', 'claimed')], false],
    ['a row that cannot be read', ['{"comm'], false], ['a settle behind a row that cannot be read', ['{"comm', row('settle', 'claimed')], true]] as Array<[string, string[], boolean]>) h.inspect(l => {
    const lane = l.kv(`lane:${jobId}`); for (const key of lane.keys('control:')) lane.delete(key); lane.set('ending', '{"mode":"requ'); l.updateJob(jobId, { state: 'settling' });
    const answer = what.endsWith('refused') ? 'failed' : what.endsWith('relayed') ? 'processed' : '', id = `dly_${what.replaceAll(' ', '_')}`;
    rows.forEach((r, n) => lane.set(`control:${id}${n}`, r)); if (answer) l.enqueue('receipt', `vl.rc.${id}0.${answer}`, { delivery_id: `${id}0`, state: answer, note: 'injected' }, 'ingress');
    setUnreadableEndsAside(l, h.log); assert.deepEqual([lane.get('ending'), l.job(jobId)!.state], again ? [settled, 'settling'] : [undefined, 'running'], what);
  });
});
for (const back of [true, false]) test(`a requester that was away when the launcher stopped, and ${back ? 'is back' : 'is still away'}: the launcher reads its peers before it cancels the job`, async t => {
  const h = await harness(t), { jobId, thread } = await launched(h); h.backend.finishTurn(jobId, 'the result'); await until(() => h.replies(thread).length === 1, 'the reply');
  const all = [directoryEntry({ peer_id: LAUNCHER, name: 'launcher-test', kind: 'launcher' }), directoryEntry({ peer_id: OPERATOR, name: 'operator', kind: 'operator' }), directoryEntry({ peer_id: REQUESTER, name: 'requester', kind: 'session' })];
  h.hub.setPeers(all.slice(0, 2)); await h.push('directory_updated', { change: 'removed', peer_id: REQUESTER }); await until(() => h.replies(thread).length === 2, 'the note'); h.daemon.crash(); if (back) h.hub.setPeers(all);
  h.clock.advance(11 * 60_000); for (let n = 0; n < 4; n++) h.hub.failNext('/v1/peers', 503); await h.restart(); for (let n = 0; n < 30; n++) await tick(h, 1000, 5); assert.equal(ends(h, jobId).length, 0);
  for (let n = 0; n < 60; n++) await tick(h, 1000, 5); assert.deepEqual(ends(h, jobId).map(x => [x.state, (x.output as Record<string, unknown>).reason]), back ? [] : [['cancelled', 'requester_retired']]); assert.equal(h.inspect(l => l.kv('daemon').get(`retire:${jobId}`)), undefined);
});
test('a job whose requester is gone is cancelled ten minutes later than said when the peers stay unread, not left to its deadline', async t => {
  const h = await harness(t), { jobId, thread } = await launched(h); h.backend.finishTurn(jobId, 'the result'); await until(() => h.replies(thread).length === 1, 'the reply');
  h.hub.setPeers([directoryEntry({ peer_id: LAUNCHER, name: 'launcher-test', kind: 'launcher' }), directoryEntry({ peer_id: OPERATOR, name: 'operator', kind: 'operator' })]); await h.push('directory_updated', { change: 'removed', peer_id: REQUESTER }); await until(() => h.replies(thread).length === 2, 'the note');
  h.daemon.crash(); for (let n = 0; n < 200; n++) h.hub.failNext('/v1/peers', 503); await h.restart(); for (let n = 0; n < 19; n++) await tick(h, 60_000, 5); assert.equal(ends(h, jobId).length, 0);
  for (let n = 0; n < 8 && !ends(h, jobId).length; n++) await tick(h, 15_000, 5); assert.deepEqual(ends(h, jobId).map(x => [x.state, (x.output as Record<string, unknown>).reason]), [['cancelled', 'requester_retired']]);
});
test('a settle of somebody who was no operator any more behind a restart is not relayed, and does not end the job behind the next restart', async t => {
  const h = await harness(t), { jobId, thread } = await launched(h); h.backend.finishTurn(jobId, 'the result'); await until(() => h.replies(thread).length === 1, 'the reply'); h.daemon.crash();
  const d = control(thread, jobId, 'settle'); d.message.sender = OPERATOR; admit(h, d); h.inspect(l => l.kv(`lane:${jobId}`).set(`control:${d.delivery_id}`, JSON.stringify({ command: 'settle', state: 'claimed', turnSeq: 1 }))); // It was taken on.
  h.hub.setPeers([directoryEntry({ peer_id: LAUNCHER, name: 'launcher-test', kind: 'launcher' }), directoryEntry({ peer_id: REQUESTER, name: 'requester', kind: 'session' })]);
  for (let n = 0; n < 2; n++) { await h.restart(); await until(() => finals(h, d).length > 0, 'the receipt'); for (let k = 0; k < 12; k++) await tick(h, 5000, 5); assert.deepEqual([finals(h, d), ends(h, jobId).length], [['processed not_relayed'], 0]); }
  const own = control(thread, jobId, 'settle'); await h.push('delivery', own); for (let n = 0; n < 60 && !ends(h, jobId).length; n++) await tick(h, 1000, 5); assert.deepEqual(ends(h, jobId).map(x => x.state), ['succeeded']);
});
test('a launcher that started while its clock was 11 hours ahead pushes the branch of a job that is launched after the clock was set right', async t => {
  const s = await endStored(t, 'settled'), { h, jobId } = s, { now } = h.clock, repo = h.inspect(l => l.job(jobId)!.workspace!), d = launch(now(), { deliver: { push_branch: true } }), id = 'job_01JD3Q5H2A4C6E8G0J2M4N6P9Z';
  h.inspect(l => { l.kv(`lane:${jobId}`).delete('ending'); l.updateJob(jobId, { state: 'ended', terminal: 'cancelled' }); }); h.clock.now = () => now() + 11 * 3_600_000; await h.restart(); h.clock.now = now;
  Object.assign(d.message.metadata, { 'vecnet.job_id': id }); d.message.loop.expires_at = new Date(now() + 8 * 3_600_000).toISOString(); await h.push('delivery', d); await until(() => h.statuses(id).some(x => x.state === 'running'), 'the job');
  h.inspect(l => l.updateJob(id, { workspace: repo, branch: `launch/${id}` })); execFileSync('git', ['-C', repo, 'branch', `launch/${id}`]); h.backend.finishTurn(id, 'done'); await until(() => h.replies(d.message.thread_id).length === 1, 'the reply');
  await h.push('delivery', control(d.message.thread_id, id, 'settle')); await until(() => ends(h, id).length > 0, 'the end of the job', GIT_MS); assert.deepEqual([ends(h, id)[0].state, (ends(h, id)[0].output as Record<string, unknown>).pushed, s.landed()], ['succeeded', true, true]);
});
for (const [who, answer] of [['somebody who may not send it', 'processed not_relayed'], ['the requester, and the ledger did not take it on', 'failed internal_error']] as const) test(`a settle that does nothing to a stored end is answered at once also when a write about it fails: it is from ${who}`, async t => {
  const s = await endLeft(t, WAYS[0]), { h, thread, jobId } = s, d = control(thread, jobId, 'settle'), stranger = answer.endsWith('relayed'); if (stranger) d.message.sender = STRANGER;
  const left = refuse(t, 1, stranger ? marksDone(d.delivery_id) : (sql, args) => /INTO kv/.test(sql) && args.includes(`control:${d.delivery_id}`)); await s.start(); await h.push('delivery', d);
  await until(() => left() === 0 && finals(h, d).length > 0, 'the receipt'); await tick(h, 1000, 50); assert.deepEqual([finals(h, d), s.result(), h.inspect(l => l.isQueued(d.delivery_id))], [[answer], [], false]);
});
test('a settle behind a stored cancel that its backend still refuses is answered by the end of the job alone when the ledger does not mark its delivery as done', async t => {
  const backend = createFakeBackend({ clock: fakeClock(T0) }), launchIt = backend.launch.bind(backend); let busy = true;
  backend.launch = async (...args) => { const x = await launchIt(...args), end = x.settle.bind(x); x.settle = async mode => { if (busy) throw new Error('busy'); return end(mode); }; return x; };
  const h = await harness(t, { backend }), { jobId, thread } = await launched(h), stop = control(thread, jobId, 'cancel'), d = control(thread, jobId, 'settle'), lane = (key: string) => h.inspect(l => l.kv(`lane:${jobId}`).get(key));
  await h.push('delivery', stop); await until(() => finals(h, stop).length > 0, 'the stored cancel'); const left = refuse(t, 1, marksDone(d.delivery_id)); await h.push('delivery', d); await until(() => left() === 0, 'the refused write'); await settle(100);
  assert.deepEqual([lane('cancel') !== undefined, lane('ending'), finals(h, d)], [true, undefined, []]); busy = false; for (let n = 0; n < 60 && !ends(h, jobId).length; n++) await tick(h, 1000, 10);
  await until(() => finals(h, d).length > 0, 'the receipt'); await tick(h, 30_000); assert.deepEqual([ends(h, jobId).map(e => e.state), finals(h, d), finals(h, stop)], [['cancelled'], ['processed undefined'], ['processed undefined']]);
});
test('an interrupt from before the restart whose answer the ledger refuses still gets its failed receipt beside a stored end, and no second one', async t => {
  const s = await endLeft(t, WAYS[0]), { h, thread, jobId } = s, d = message(thread, REQUESTER, 'stop'); d.message.metadata = { 'launch.control': 'interrupt' };
  h.inspect(l => l.kv(`lane:${jobId}`).set(`control:${d.delivery_id}`, JSON.stringify({ command: 'interrupt', state: 'claimed', turnSeq: 0 }))); admit(h, d);
  const left = refuse(t, 1, (sql, args) => /INTO kv/.test(sql) && args.includes(`control:${d.delivery_id}`)); await s.start(); await until(() => left() === 0 && finals(h, d).length > 0, 'the receipt');
  await tick(h, 15_000); await until(() => s.result().length > 0, 'the end of the job', GIT_MS); await tick(h, 30_000); assert.deepEqual([s.result(), finals(h, d)], [[['succeeded', 'settled', true]], ['failed internal_error']]);
});
test('a settle that is sent after the restart pushes the branch at once', async t => {
  const s = await endLeft(t, WAYS[1]), { h, thread, jobId } = s; h.inspect(l => l.finishIngress(s.settled.delivery_id, 'done')); await s.start(); await tick(h, 15_000); // The hub has been read by then.
  await settle(); assert.deepEqual([s.result(), s.open()], [[], 1]); const d = control(thread, jobId, 'settle'); d.message.created_at = new Date(h.clock.now()).toISOString(); await h.push('delivery', d); await until(() => s.result().length > 0, 'the end of the job', GIT_MS); assert.deepEqual([s.result(), s.landed()], [[['succeeded', 'settled', true]], true]);
});
test('a job whose branch is gone is not reported as pushed because the origin has the head that the backend names', async t => {
  assert.deepEqual(await pushRefused(t, 'an older commit', 'an older commit', false, true), ['succeeded', false]);
});

test('expire at deadline on an accepted never-started job sets no pending mark', async t => {
  const backend = createFakeBackend({ clock: fakeClock(T0) });
  let releaseCaps!: () => void, capsHeld!: () => void, calls = 0;
  const inCaps = new Promise<void>(r => { capsHeld = r; }), capsWait = new Promise<void>(r => { releaseCaps = r; });
  t.after(() => releaseCaps());
  const origCaps = backend.capabilities.bind(backend);
  backend.capabilities = async () => { if (++calls === 2) { capsHeld(); await capsWait; } return origCaps(); };
  const h = await harness(t, { backend });
  const d = launch(h.clock.now()), jobId = d.message.metadata['vecnet.job_id'] as string;
  await h.push('delivery', d); await inCaps;
  assert.equal(h.inspect(l => l.job(jobId)!.state), 'accepted');
  const deadline = h.inspect(l => l.job(jobId)!.deadlineAt);
  h.clock.advance(deadline - h.clock.now() - 10_000); await settle(30);
  h.clock.advance(25_000);
  await until(() => h.statuses(jobId).some(s => s.state === 'failed'), 'deadline failed');
  const jobAfter = h.inspect(l => l.job(jobId)!);
  assert.equal(jobAfter.terminal, 'failed');
  assert.equal(jobAfter.reattachPending, false, 'never-started accepted job must not set reattachPending at deadline');
  assert.equal(h.inspect(l => l.kv('reattach').get(jobId)), undefined);
});

/** Admits a delivery as the stream does, for a launcher that is not running or whose dispatcher is busy. */
function admit(h: Harness, d: Delivery): void {
  h.inspect(l => l.admit({ deliveryId: d.delivery_id, cursor: `c-${d.delivery_id}`, threadId: d.message.thread_id, messageId: d.message.message_id, sender: d.message.sender, delivery: d, receivedAt: h.clock.now() }));
}
const ends = (h: Harness, jobId: string) => h.statuses(jobId).filter(s => ['succeeded', 'failed', 'cancelled'].includes(s.state));
/** Lets the retries of the lane run until the job has ended and everything is posted. The clock goes on slowly, because a retry can
 * come behind a slow git, and the launcher gives git 30 s of that clock. It stops after 50 s: a retry that comes later is a fault. */
async function untilEnded(h: Harness, jobId: string): Promise<void> {
  const end = Date.now() + GIT_MS;
  for (let i = 0; Date.now() < end && h.inspect(l => l.job(jobId)!.state !== 'ended'); i++) { if (i < 50) h.clock.advance(1000); await settle(i < 5 ? 30 : 250); }
  await until(() => h.inspect(l => l.job(jobId)!.state === 'ended' && l.pendingOutbox(10, 1e15).length === 0), 'the end of the job');
}

for (const how of ['the launcher dies', 'the ledger refuses the end once'] as const) {
  test(`a job whose branch is pushed ends as pushed although a cancel comes before its end is recorded and ${how}`, async t => {
    const h = await harness(t), { jobId, thread } = await launched(h, { deliver: { push_branch: true } });
    h.backend.finishTurn(jobId, 'done'); await until(() => h.replies(thread).length === 1, 'the reply');
    h.daemon.crash();
    // What the lane has stored once git push is through.
    h.inspect(l => {
      l.updateJob(jobId, { state: 'settling', branch: `launch/${jobId}` });
      l.kv(`lane:${jobId}`).set('ending', JSON.stringify({ mode: 'requested', ended: 'settled', extra: {}, pushed: true, result: { branch: `launch/${jobId}`, workspaceKept: true } }));
    });
    const cancel = control(thread, jobId, 'cancel'); let heal = () => {};
    if (how === 'the launcher dies') admit(h, cancel);
    else heal = failWrites(h, 'INSERT ON outbox', `NEW.kind = 'send' AND NEW.tag = '${jobId}'`);
    await h.restart();
    if (how !== 'the launcher dies') { await settle(); await h.push('delivery', cancel); await settle(); heal(); }
    await untilEnded(h, jobId);
    assert.deepEqual(ends(h, jobId).map(s => [s.state, (s.output as Record<string, unknown>).pushed]), [['succeeded', true]]);
    assert.deepEqual(finals(h, cancel), ['processed undefined']);
  });
}

test('a settle whose cancel ahead of it was refused is not answered before the job has ended, and ends it', async t => {
  const h = await harness(t), { jobId, thread } = await launched(h), first = control(thread, jobId, 'settle'), cancel = control(thread, jobId, 'cancel');
  h.backend.finishTurn(jobId, 'the result'); await until(() => h.replies(thread).length === 1, 'the reply'); h.daemon.crash(); admit(h, first); admit(h, cancel);
  const heal = [failWrites(h, 'INSERT ON kv', "NEW.key = 'cancel'"), failWrites(h, 'UPDATE ON jobs', "json_extract(NEW.data, '$.state') = 'settling'")];
  await h.restart(); await until(() => finals(h, cancel).length > 0, 'the answer to the cancel'); await settle();
  assert.deepEqual([finals(h, first), finals(h, cancel)], [[], ['failed internal_error']]); assert.equal(h.inspect(l => l.job(jobId)!.state), 'running');
  for (const fn of heal) fn(); await untilEnded(h, jobId);
  assert.deepEqual(ends(h, jobId).map(s => [s.state, (s.output as Record<string, unknown>).ended]), [['succeeded', 'settled']]); assert.deepEqual(finals(h, first), ['processed undefined']);
});

for (const waits of ['nothing', 'a settle', 'a cancel'] as const) {
  test(`a launch that started nothing ends its job at once with the reason, without a search, while ${waits} waits`, async t => {
    const h = await harness(t), refusal = 'The command with its quoting is too long for the batch file bridge.cmd.'; let looks = 0, enter!: () => void, refuse!: () => void;
    const entered = new Promise<void>(r => { enter = r; }), refused = new Promise<void>(r => { refuse = r; }), find = h.backend.findByTag.bind(h.backend);
    h.backend.findByTag = async tag => { looks++; return find(tag); };
    h.backend.launch = async (_spec, hooks) => { hooks.onPromptDispatched?.(); enter(); await refused; throw new LaunchNotStarted(refusal); };
    const d = launch(h.clock.now()), jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id; await h.push('delivery', d); await entered;
    const other = control(thread, jobId, waits === 'a cancel' ? 'cancel' : 'settle');
    if (waits === 'a settle') { await h.push('delivery', other); await settle(); assert.equal(ends(h, jobId).length, 0); }
    if (waits === 'a cancel') admit(h, other);
    refuse(); await until(() => ends(h, jobId).length > 0, 'the end of the job'); await until(() => h.inspect(l => l.pendingOutbox(9, 1e15).length === 0), 'the posts');
    const [end] = ends(h, jobId), output = end.output as Record<string, unknown>;
    assert.deepEqual([end.state, output.error, output.reason], waits === 'a cancel' ? ['cancelled', undefined, undefined] : ['failed', 'backend_error', refusal]);
    if (waits !== 'nothing') assert.deepEqual(finals(h, other), ['processed undefined']);
    h.inspect(l => { assert.equal(l.kv('launch-failure').get(jobId), undefined); assert.equal(l.job(jobId)!.reattachPending, false); assert.deepEqual(l.kv(`lane:${jobId}`).keys().filter(k => k === 'ending' || k === 'cancel'), []); });
    h.clock.advance(60_000); await settle(); assert.equal(looks, 0); assert.equal(ends(h, jobId).length, 1);
  });
}

test('a cancel at any moment around the end of a launch that started nothing leaves no mark, no stored cancel and one result', async t => {
  const h = await harness(t), start = h.backend.launch.bind(h.backend), left: unknown[] = []; let enter!: () => void, refuse!: () => void;
  h.backend.launch = async () => { enter(); await new Promise<void>(r => { refuse = r; }); throw new LaunchNotStarted('refused'); };
  // The cancel gets so many turns of the queue of promises ahead of the refusal, or the other way round.
  for (let n = -12; n <= 12; n++) {
    const entered = new Promise<void>(r => { enter = r; }), d = launch(h.clock.now()), jobId = d.message.metadata['vecnet.job_id'] as string, cancel = control(d.message.thread_id, jobId, 'cancel');
    await h.push('delivery', d); await entered; const wait = async () => { for (let i = Math.abs(n); i > 0; i--) await Promise.resolve(); };
    if (n < 0) { refuse(); await wait(); void h.push('delivery', cancel); } else { void h.push('delivery', cancel); await wait(); refuse(); }
    await until(() => ends(h, jobId).length > 0 && finals(h, cancel).length > 0, 'the end of the job and the answer to the cancel'); await until(() => h.inspect(l => l.pendingOutbox(9, 1e15).length === 0), 'the posts');
    const [state, mark, stored] = h.inspect(l => [l.job(jobId)!.state, l.job(jobId)!.reattachPending, l.kv(`lane:${jobId}`).keys().filter(k => k === 'ending' || k === 'cancel')]);
    if (state !== 'ended' || mark || (stored as string[]).length || ends(h, jobId).length !== 1 || finals(h, cancel).length !== 1) left.push([n, state, mark, stored, ends(h, jobId).length, finals(h, cancel)]);
    h.clock.advance(3_600_000);
  }
  assert.deepEqual(left, []); h.backend.launch = start;
});

/** A launch whose first turn ends before launch() returns, and a message that comes meanwhile. As with T3, no "turn started" is reported. */
async function messageDuringLaunch(t: TestContext, o: { restart?: boolean; mute?: boolean } = {}) {
  const h = await harness(t), start = h.backend.launch.bind(h.backend), again = h.backend.reattach.bind(h.backend), late = { ms: 0 }; let enter!: () => void, go!: () => void;
  const entered = new Promise<void>(r => { enter = r; }), released = new Promise<void>(r => { go = r; });
  const quiet = (handle: Awaited<ReturnType<typeof start>>) => {
    const turns = handle.turns.bind(handle);
    handle.turns = async function* (after, signal) {
      if (o.mute) { await new Promise<void>(r => signal?.addEventListener('abort', () => r(), { once: true })); return; }
      for await (const x of turns(after, signal)) { if (x.event.type === 'turn_started') continue; if (late.ms) await h.clock.sleep(late.ms, signal).catch(() => {}); if (signal?.aborted) return; yield x; }
    };
    return handle;
  };
  h.backend.launch = async (spec, hooks, signal) => { const handle = quiet(await start(spec, hooks, signal)); h.backend.finishTurn(spec.jobId, 'the first result'); enter(); await released; if (o.restart) await new Promise(() => {}); return handle; };
  h.backend.reattach = async (...args) => { const r = await again(...args); if (r.found !== 'none') quiet(r.handle); return r; };
  const d = launch(h.clock.now()), jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id; await h.push('delivery', d); await entered;
  const next = message(thread, REQUESTER, 'the second task'); await h.push('delivery', next); await settle(); go(); if (o.restart) await h.restart();
  return { h, d, jobId, thread, next, late };
}
for (const restart of [false, true]) {
  test(`a message that waits during the launch gets a turn of its own when the first turn ended before launch() returned${restart ? ' and the launcher died there' : ''}`, async t => {
    const { h, d, jobId, thread, next, late } = await messageDuringLaunch(t, { restart }), sent = () => h.backend.sessions()[0].sent.length;
    await until(() => h.replies(thread).length === 1 && sent() === 1, 'the first reply and the second prompt'); await settle();
    assert.deepEqual(h.replies(thread)[0].metadata!['launch.consumed'], [d.message.message_id]); assert.deepEqual(finals(h, next), []);
    late.ms = 3000; h.backend.finishTurn(jobId, 'the second result'); await h.push('delivery', control(thread, jobId, 'settle')); await untilEnded(h, jobId);
    assert.deepEqual(h.replies(thread).map(r => [r.content.text, r.metadata!['launch.consumed']]), [['the first result', [d.message.message_id]], ['the second result', [next.message.message_id]]]);
    assert.deepEqual(finals(h, next), ['processed undefined']);
  });
}
/** A launcher that died while it ended a session, with the text of a held turn in its ledger. */
async function diedWithHeldTurn(t: TestContext) {
  const h = await harness(t), { jobId, thread } = await launched(h); h.backend.finishTurn(jobId, 'the first result'); await until(() => h.replies(thread).length === 1, 'the first turn'); h.daemon.crash();
  h.inspect(l => { l.updateJob(jobId, { state: 'settling' }); const store = l.kv(`lane:${jobId}`); store.set('ending', JSON.stringify({ mode: 'requested', ended: 'settled', extra: {} })); store.set('awaitingTurn', '1');
    store.set('held', JSON.stringify({ ev: { type: 'turn_finished', turnId: 'held', at: '', outcome: 'completed', finalText: 'the held result', consumed: [] }, cursor: '9' })); });
  return { h, jobId, thread, posted: () => h.replies(thread).filter(r => r.content.text === 'the held result').length };
}
for (const cancel of ['no cancel', 'a stored cancel', 'a cancel that waits in the queue'] as const)
  test(`a held turn that the ledger refuses once at the next start is posted although the session is gone, with ${cancel}`, async t => {
    const { h, jobId, thread, posted } = await diedWithHeldTurn(t), d = control(thread, jobId, 'cancel');
    if (cancel === 'a stored cancel') h.inspect(l => l.kv(`lane:${jobId}`).set('cancel', REQUESTER)); else if (cancel !== 'no cancel') admit(h, d);
    h.backend.reattach = async () => ({ found: 'none' }); const heal = failWrites(h, 'INSERT ON turns'); await h.restart(); assert.equal(posted(), 0); heal();
    await until(() => { if (!ends(h, jobId).length) h.clock.advance(1000); return ends(h, jobId).length > 0; }, 'the end of the job'); await until(() => h.inspect(l => l.pendingOutbox(9, 1e15).length === 0), 'the posts');
    assert.deepEqual([posted(), ends(h, jobId).map(s => s.state)], [1, [cancel === 'no cancel' ? 'succeeded' : 'cancelled']]);
    if (cancel.endsWith('queue')) { await until(() => finals(h, d).length > 0, 'the receipt'); assert.deepEqual(finals(h, d), ['processed undefined']); }
  });
test('a stored held turn is posted at the next start also when the backend gives no answer', async t => {
  const { h, posted } = await diedWithHeldTurn(t); h.backend.reattach = async () => { throw new Error('away'); }; await h.restart(); await until(() => posted() === 1, 'the text');
});
test('a message does not wait for good for a first turn that never comes', async t => {
  const { h, jobId, thread } = await messageDuringLaunch(t, { mute: true }), sent = () => h.backend.sessions()[0].sent.length;
  await h.push('delivery', message(thread, REQUESTER, 'one more'));
  await until(() => h.inspect(l => l.inputs(jobId, ['buffered']).length === 2 && l.job(jobId)!.state === 'running'), 'both messages and the session in the lane');
  for (let s = 0; s < 9; s++) await tick(h, 1000);
  assert.equal(sent(), 0); const from = h.clock.now();
  await until(() => { if (!sent()) h.clock.advance(1000); return sent() === 1; }, 'the prompt');
  assert.ok(h.clock.now() - from < 500_000, 'long before the ten minutes for a backend that fails'); // The 10 s can begin late.
  assert.match(JSON.stringify(h.backend.sessions()[0].sent), /the second task.*one more/);
});
for (const [what, at] of [['settle', 2], ['settle', 15], ['cancel', 2]] as const) {
  test(`a ${what} ${at} s behind a launch that failed ends the job at once${what === 'settle' ? ', with the reason' : ' as cancelled'}`, async t => {
    const h = await harness(t); let looks = 0; const find = h.backend.findByTag.bind(h.backend); h.backend.findByTag = async tag => { looks++; return find(tag); };
    h.backend.launch = async (_spec, hooks) => { hooks.onPromptDispatched?.(); throw new Error('runtime_mode_escalation_denied'); };
    const d = launch(h.clock.now()), jobId = d.message.metadata['vecnet.job_id'] as string, stop = control(d.message.thread_id, jobId, what); await h.push('delivery', d); await until(() => looks > 0, 'the search');
    for (let s = 0; s < at; s++) await tick(h, 1000);
    await h.push('delivery', stop); await until(() => ends(h, jobId).length > 0, 'the end of the job'); await until(() => finals(h, stop).length > 0, 'the answer');
    const [end] = ends(h, jobId), output = end.output as Record<string, unknown>; assert.deepEqual([end.state, output.error, output.reason], what === 'cancel' ? ['cancelled', undefined, undefined] : ['failed', 'backend_error', 'runtime_mode_escalation_denied']);
    assert.deepEqual(finals(h, stop), ['processed undefined']); assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), true); // The search goes on: the session can appear late.
  });
}
for (const what of ['settle', 'cancel'] as const) test(`the session of a failed launch is ended by the next launcher when a ${what} ended the job and the launcher died before the call that ends it was answered`, async t => {
  const h = await harness(t), start = h.backend.launch.bind(h.backend), again = h.backend.reattach.bind(h.backend); let hangs = true, tries = 0;
  h.backend.launch = async (spec, hooks, signal) => { hooks.onPromptDispatched?.(); await start(spec, hooks, signal); throw new Error('bridge timeout'); };
  h.backend.reattach = async (...a) => { const r = await again(...a); if (r.found !== 'none') { const end = r.handle.settle.bind(r.handle); r.handle.settle = async mode => { tries++; if (hangs) await new Promise(() => {}); return end(mode); }; } return r; };
  const d = launch(h.clock.now()), jobId = d.message.metadata['vecnet.job_id'] as string; await h.push('delivery', d); await until(() => tries > 0, 'the call that ends it');
  await h.push('delivery', control(d.message.thread_id, jobId, what)); await until(() => ends(h, jobId).length > 0, 'the end of the job'); h.daemon.crash(); hangs = false; await h.restart();
  for (let n = 0; n < 60 && h.backend.sessions()[0].state.kind !== 'ended'; n++) await tick(h, 10_000);
  assert.equal(h.backend.sessions()[0].state.kind, 'ended'); assert.equal(new Set(ends(h, jobId).map(s => s.sequence)).size, 1); // One that the crash cut off goes out again under its key.
});
test('a ledger read that fails directly before git push does not lose the push', async t => {
  const root = mkdtempSync(join(tmpdir(), 'launcher-push-')); t.after(() => removeTree(root));
  const git = (...args: string[]) => execFileSync('git', ['-c', 'user.name=t', '-c', 'user.email=t@example.invalid', '-c', 'commit.gpgsign=false', ...args], { encoding: 'utf8' }).trim();
  const bare = join(root, 'origin.git'), repo = join(root, 'repo'); git('init', '-q', '--bare', bare); git('init', '-q', '-b', 'master', repo); writeFileSync(join(repo, 'f'), 'x');
  git('-C', repo, 'add', 'f'); git('-C', repo, 'commit', '-qm', 'base'); git('-C', repo, 'remote', 'add', 'origin', bare);
  const backend = createFakeBackend({ clock: fakeClock(T0) }), start = backend.launch.bind(backend);
  backend.launch = async (spec, hooks, signal) => { const handle = await start(spec, hooks, signal), ws = join(root, `ws-${spec.jobId}`); git('clone', '-q', repo, ws); git('-C', ws, 'checkout', '-qb', spec.branch); (handle.ref.extra as Record<string, unknown>).workspace = ws; return handle; };
  const h = await harness(t, { backend, cfg: { projects: { repo: { repo_root: repo, base_ref: 'master' } } } }), { jobId, thread } = await launched(h, { deliver: { push_branch: true } });
  const prepare = DatabaseSync.prototype.prepare; let failed = 0; t.after(() => { DatabaseSync.prototype.prepare = prepare; });
  DatabaseSync.prototype.prepare = function (sql, ...rest) { if (!failed && /^\s*SELECT/i.test(sql) && /\bdeliver \(/.test(new Error().stack ?? '')) { failed++; throw new Error('disk I/O error'); } return prepare.call(this, sql, ...rest); };
  await h.push('delivery', control(thread, jobId, 'settle')); await untilEnded(h, jobId);
  assert.equal(failed, 1); assert.equal((ends(h, jobId)[0].output as Record<string, unknown>).pushed, true); assert.match(git('--git-dir', bare, 'for-each-ref'), new RegExp(`launch/${jobId}`));
});
