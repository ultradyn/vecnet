import test from 'node:test';
import type { TestContext } from 'node:test';
import assert from 'node:assert/strict';
import { DatabaseSync } from 'node:sqlite';
import { directoryEntry, event, fakeClock, memoryLog } from '../../hub-client/testing/fixtures.ts';
import { HubError } from '../../hub-client/src/errors.ts';
import { openLedger } from '../src/ledger.ts';
import { createIngress } from '../src/ingress.ts';
import { createDispatcher } from '../src/dispatch.ts';
import type { DispatchDeps } from '../src/dispatch.ts';
import { createJobReporter } from '../src/jobs.ts';
import { createOutbox } from '../src/outbox.ts';
import { failReads, failWrites, harness, launch, launched, message, settle, testConfig, until, LAUNCHER, OPERATOR, REQUESTER, STRANGER } from './daemon-harness.ts';
import type { Harness } from './daemon-harness.ts';
import type { Delivery, SendResponse } from '../../hub-client/src/wire.ts';

test('ingress: duplicate delivery admitted once; cursor saved then acked; receipt/presence/approval_expired dropped', async t => {
  const clock = fakeClock(1000), log = memoryLog(), ledger = openLedger(':memory:', clock);
  t.after(() => ledger.close());
  const acks: Array<{ cursor: string; saved: string | null }> = [];
  const directory: unknown[] = [];
  const ingress = createIngress({ ledger, log, self: LAUNCHER, clock, onDirectory: data => { directory.push(data); },
    hub: { async ack(cursor) { acks.push({ cursor, saved: ledger.cursor() }); } } });
  const d = launch(clock.now());
  await ingress.handler(event('delivery', d, 'e1.1'));
  await ingress.handler(event('delivery', d, 'e1.2'));
  assert.equal(ledger.queued(10).length, 1);
  assert.equal(ledger.queued(10)[0].deliveryId, d.delivery_id);
  assert.equal(ledger.queued(10)[0].cursor, 'e1.1');
  assert.equal(ledger.cursor(), 'e1.2');
  // The first ack goes at once and only after its cursor was saved; later ones are batched to at most one a second.
  assert.deepEqual(acks, [{ cursor: 'e1.1', saved: 'e1.1' }]);
  for (const [i, type] of (['receipt', 'presence', 'approval_expired', 'thread_updated'] as const).entries()) {
    await ingress.handler(event(type, { delivery_id: d.delivery_id }, `e1.${i + 3}`));
  }
  assert.equal(ledger.queued(10).length, 1);
  assert.deepEqual(directory, []);
  assert.equal(ledger.cursor(), 'e1.6');
  assert.equal(acks.length, 1);
  clock.advance(1000);
  await until(() => acks.length === 2, 'batched ack');
  assert.deepEqual(acks.at(-1), { cursor: 'e1.6', saved: 'e1.6' });
  assert.equal(acks.length, 2);
  await ingress.handler(event('directory_updated', { change: 'removed', peer_id: REQUESTER }, 'e1.7'));
  assert.deepEqual(directory, [{ change: 'removed', peer_id: REQUESTER }]);
  // A Delivery addressed to another peer is never admitted.
  const other = launch(clock.now()); other.recipient = STRANGER;
  await ingress.handler(event('delivery', other, 'e1.8'));
  assert.equal(ledger.queued(10).length, 1);
  // cursors is the CursorStore the real stream resumes from.
  assert.equal(await ingress.cursors.load(), 'e1.8');
  await ingress.cursors.save('e1.9');
  assert.equal(ledger.cursor(), 'e1.9');
});

test('ingress: a delivery that is nested too deep for the ledger is dropped, its sender is told, and the next one is admitted', async t => {
  const clock = fakeClock(), ledger = openLedger(':memory:', clock), log = memoryLog(); t.after(() => ledger.close());
  let kicks = 0; const ingress = createIngress({ ledger, log, self: LAUNCHER, clock, onDirectory() {}, kick: () => { kicks++; }, hub: { async ack() {} } });
  /** A delivery of so many levels: three are the delivery, its message and the metadata. */
  const nested = (levels: number) => {
    const d = message('thr_nested', REQUESTER, `${levels} levels`);
    let value: unknown = 1;
    for (let i = 3; i < levels; i++) value = i % 2 ? [value] : { a: value };
    (d.message as { metadata: unknown }).metadata = { value };
    return d;
  };
  const deep = [1000, 100_000].map(nested), fine = [999, 4].map(nested);
  for (const [i, d] of [...deep, ...fine].entries()) {
    await ingress.handler(event('delivery', d, `e1.${i + 1}`));
    assert.equal(ledger.cursor(), `e1.${i + 1}`);
  }
  assert.deepEqual(ledger.queued(10).map(r => r.deliveryId), fine.map(d => d.delivery_id));
  assert.deepEqual(log.entries.map(e => [e.level, e.msg, e.meta]), ['e1.1', 'e1.2'].map(cursor => ['warn', 'dropping a delivery that is nested too deep', { cursor }]));
  const told = () => ledger.pendingOutbox(10, clock.now()).map(r => [r.kind, r.key, r.payload]), receipts = deep.map(d => ['receipt', `vl.rc.${d.delivery_id}.failed`, { delivery_id: d.delivery_id, state: 'failed', note: 'nested too deep' }]);
  assert.deepEqual(told(), receipts); assert.equal(kicks, 2); await ingress.handler(event('delivery', deep[0], 'e1.1')); assert.deepEqual(told(), receipts);
  // The receipt and the cursor are stored together, or the stream brings the delivery again.
  const enqueue = ledger.enqueue, last = nested(1000); ledger.enqueue = () => { throw new Error('disk full'); };
  await assert.rejects(ingress.handler(event('delivery', last, 'e1.5'))); assert.equal(ledger.cursor(), 'e1.1');
  ledger.enqueue = enqueue; await ingress.handler(event('delivery', last, 'e1.5')); assert.equal(ledger.cursor(), 'e1.5'); assert.equal(told().length, 3);
});

test('ingress: a refused ack is tried again after 1, 2, 4 seconds and so on, at most a minute apart, with one line for each outage', async t => {
  const clock = fakeClock(1000), log = memoryLog(), ledger = openLedger(':memory:', clock);
  t.after(() => ledger.close());
  let refused = true, took = 0, n = 0;
  const tries: number[] = [], acked: string[] = [];
  const ingress = createIngress({ ledger, log, self: LAUNCHER, clock, onDirectory() {}, hub: { async ack(cursor) {
    tries.push(clock.now()); if (took) await clock.sleep(took);
    if (refused) throw new HubError(401, 'unauthenticated');
    acked.push(cursor);
  } } });
  /** Lets s seconds pass, with a new event in each of them unless quiet. */
  const pass = async (s: number, quiet = false) => { for (let i = 0; i < s; i++) { if (!quiet) await ingress.handler(event('presence', {}, `e1.${++n}`)); clock.advance(1000); await settle(0); } };
  await pass(300);
  assert.deepEqual(tries.map(at => (at - 1000) / 1000), [0, 1, 3, 7, 15, 31, 63, 123, 183, 243]);
  assert.deepEqual(log.entries.map(e => [e.level, e.msg]), [['warn', 'cursor ack failed; trying again after a growing wait, at most a minute']]);
  refused = false; await pass(60, true);
  assert.deepEqual(acked, [`e1.${n}`]); assert.equal(log.entries.length, 1);
  // The next outage starts at a second again, counted from the end of a try that took long.
  await pass(5); refused = true; took = 30_000; tries.length = 0; await pass(35);
  assert.deepEqual(tries.map(at => at - tries[0]), [0, 31_000]); assert.equal(log.entries.length, 2);
});

test('launch delivery → accepted → running job_status pair; redelivery after cursor reset launches nothing new', async t => {
  const h = await harness(t);
  const { d, jobId, thread } = await launched(h);
  const statuses = h.statuses(jobId);
  assert.deepEqual(statuses.map(s => [s.sequence, s.state]), [[1, 'accepted'], [2, 'running']]);
  assert.deepEqual(statuses[0].output, { host: 'test-host', backend: 'fake', preset: 'test', permission_mode: 'ask' });
  const running = statuses[1].output as Record<string, unknown>;
  assert.equal(running.branch, `launch/${jobId}`);
  for (const s of h.sends().filter(s => s.job_status)) {
    assert.equal(s.thread_id, thread); assert.equal(s.in_reply_to, d.message.message_id); assert.equal(s.priority, 'hold');
  }
  assert.equal(h.inspect(l => l.job(jobId)!.state), 'running');
  // Replayed after a cursor reset: the same delivery_id, then a hub redelivery of the same job.
  await h.push('delivery', d);
  await h.push('delivery', { ...structuredClone(d), delivery_id: 'dly_01JD3Q5H2A4C6E8G0J2M4N6P9Z', attempt: 2 });
  await settle();
  assert.equal(h.launches(), 1);
  assert.equal(h.backend.sessions().length, 1);
  assert.equal(h.statuses(jobId).length, 2);
  assert.equal(h.inspect(l => l.queued(10).length), 0);
});

test('refusal paths: policy_denied, cap_reached, invalid_input, unsupported operation each give one failed job_status committed with finishIngress', async t => {
  const h = await harness(t, { cfg: { policies: {
    default: { backends: ['fake'], permission_modes: ['read-only', 'ask'], projects: ['repo'], max_sessions: 3, max_open_sessions: 5, launches_per_hour: 30 },
    [STRANGER]: { max_sessions: 0 },
  } } });
  const denied = launch(h.clock.now(), { permission_mode: 'full-access' });
  const capped = launch(h.clock.now()); capped.message.sender = STRANGER;
  const invalid = launch(h.clock.now(), { preset: undefined });
  delete (invalid.message.job_request!.input as Record<string, unknown>).preset;
  const unsupported = launch(h.clock.now()); unsupported.message.job_request!.operation = 'review';
  const cases = [
    [denied, { error: 'policy_denied', reason: 'permission_mode' }],
    [capped, { error: 'cap_reached', details: { limit: 'max_sessions', running: 0, open: 0 } }],
    [invalid, { error: 'invalid_input', reason: '/preset: required' }],
    [unsupported, { error: 'unsupported', reason: 'operation is not supported' }],
  ] as const;
  for (const [d] of cases) await h.push('delivery', d);
  for (const [d, output] of cases) {
    const jobId = d.message.metadata['vecnet.job_id'] as string;
    await until(() => h.statuses(jobId).length > 0, `failed job_status for ${output.error}`);
    await settle(20);
    assert.deepEqual(h.statuses(jobId).map(s => ({ seq: s.sequence, state: s.state, output: s.output })), [{ seq: 1, state: 'failed', output }]);
    // The refusal, its terminal job row and the finished ingress row were one commit.
    h.inspect(l => {
      const job = l.job(jobId)!;
      assert.equal(job.state, 'ended'); assert.equal(job.terminal, 'failed');
      assert.equal(job.instructions, undefined);
      assert.equal(l.queued(10).some(r => r.deliveryId === d.delivery_id), false);
      assert.equal(l.counts().open, 0);
    });
  }
  assert.equal(h.launches(), 0);
});

test('a second job_request in a job thread → failed one job per thread', async t => {
  const h = await harness(t);
  const first = await launched(h);
  const second = launch(h.clock.now(), {}, {});
  second.thread.thread_id = first.thread; second.message.thread_id = first.thread;
  const secondId = second.message.metadata['vecnet.job_id'] as string;
  await h.push('delivery', second);
  await until(() => h.statuses(secondId).length > 0, 'one-job-per-thread refusal');
  const [status] = h.statuses(secondId);
  assert.equal(status.state, 'failed'); assert.equal(status.sequence, 1);
  assert.deepEqual(status.output, { error: 'unsupported', reason: 'one job per thread' });
  const sent = h.sends().find(s => s.job_status?.job_id === secondId)!;
  assert.equal(sent.thread_id, first.thread); assert.equal(sent.in_reply_to, second.message.message_id);
  assert.equal(h.launches(), 1);
  assert.equal(h.inspect(l => l.jobByThread(first.thread)!.jobId), first.jobId);
  assert.equal(h.inspect(l => l.job(first.jobId)!.state), 'running');
});

test('unknown sender: the directory refreshes once, then a just-created bot launches', async t => {
  const h = await harness(t);
  const bot = 'peer_01JD3Q2K8M4N6P8R0T2V4X6Z8F';
  const before = h.peersCalls();
  h.hub.setPeers([
    directoryEntry({ peer_id: LAUNCHER, name: 'launcher-test', kind: 'launcher' }),
    directoryEntry({ peer_id: REQUESTER, name: 'requester', kind: 'session' }),
    directoryEntry({ peer_id: OPERATOR, name: 'operator', kind: 'operator' }),
    directoryEntry({ peer_id: bot, name: 'new bot', kind: 'pagchat-bot', created_by: 'prn_01JD3Q2K8M4N6P8R0T2V4X6Z8A' }),
  ]);
  const d = launch(h.clock.now()); d.message.sender = bot;
  const jobId = d.message.metadata['vecnet.job_id'] as string;
  await h.push('delivery', d);
  await until(() => h.statuses(jobId).some(s => s.state === 'running'), 'bot launch running');
  assert.equal(h.peersCalls() - before, 1);
  assert.equal(h.inspect(l => l.job(jobId)!.requester), bot);
  // A known sender does not refresh again.
  await launched(h);
  assert.equal(h.peersCalls() - before, 1);
});

const NEW_BOT = 'peer_01JD3Q2K8M4N6P8R0T2V4X6Z8F';
/** A launch from a peer that the launcher's directory does not hold yet, although the hub does. */
function newBotLaunch(h: Harness, bot = NEW_BOT) {
  h.hub.setPeers([
    directoryEntry({ peer_id: LAUNCHER, name: 'launcher-test', kind: 'launcher' }),
    directoryEntry({ peer_id: REQUESTER, name: 'requester', kind: 'session' }),
    directoryEntry({ peer_id: OPERATOR, name: 'operator', kind: 'operator' }),
    directoryEntry({ peer_id: bot, name: 'new bot', kind: 'session' }),
  ]);
  const d = launch(h.clock.now()); d.message.sender = bot;
  return { d, jobId: d.message.metadata['vecnet.job_id'] as string };
}

for (const [status, headers, wait] of [[503, {}, 1000], [429, { 'Retry-After': '90' }, 90_000], [401, {}, 1000]] as const) {
  test(`a launch waits out one ${status} from the directory read, then runs once`, async t => {
    const h = await harness(t);
    const { d, jobId } = newBotLaunch(h), before = h.peersCalls();
    h.hub.failNext('/v1/peers', status, undefined, headers);
    await h.push('delivery', d);
    await until(() => h.log.entries.some(e => e.msg === 'launch waits for the peer directory'), 'the wait');
    assert.deepEqual(h.log.entries.find(e => e.msg === 'launch waits for the peer directory')!.meta, { jobId });
    // Only the launch's own thread waits.
    await launched(h);
    h.clock.advance(wait - 1); await settle(20);
    assert.equal(h.peersCalls() - before, 1);
    h.clock.advance(1);
    await until(() => h.statuses(jobId).some(s => s.state === 'running'), 'the launch after the wait');
    assert.equal(h.peersCalls() - before, 2);
    await h.push('delivery', { ...structuredClone(d), delivery_id: 'dly_01JD3Q5H2A4C6E8G0J2M4N6P9Z', attempt: 2 });
    await settle();
    assert.equal(h.launches(), 2); assert.deepEqual(h.statuses(jobId).map(s => s.state), ['accepted', 'running']);
    assert.equal(h.receipts().some(r => r.delivery_id === d.delivery_id), false);
  });
}

test('a directory that stays unavailable: eight reads, then one failed job_status directory_unavailable', async t => {
  const h = await harness(t);
  const { d, jobId } = newBotLaunch(h), before = h.peersCalls();
  for (let n = 0; n < 9; n++) h.hub.failNext('/v1/peers', 503);
  await h.push('delivery', d);
  for (let n = 1; n < 8; n++) {
    await until(() => h.peersCalls() - before === n, `read ${n}`); await settle(20);
    assert.equal(h.statuses(jobId).length, 0);
    h.clock.advance(60_000);
  }
  await until(() => h.statuses(jobId).length > 0, 'the refusal'); await settle();
  assert.equal(h.peersCalls() - before, 8);
  assert.deepEqual(h.statuses(jobId).map(s => ({ seq: s.sequence, state: s.state, output: s.output })),
    [{ seq: 1, state: 'failed', output: { error: 'directory_unavailable', reason: 'the launcher could not read the peer directory; try again later' } }]);
  assert.deepEqual(h.log.entries.filter(e => e.msg === 'launch refused: peer directory unavailable').map(e => e.meta), [{ jobId, status: 503, code: 'injected' }]);
  assert.equal(h.launches(), 0); assert.equal(h.inspect(l => l.queued(10).length), 0);
});

test('a directory read refused for good, or a Retry-After beyond ten minutes, is reported at once', async t => {
  const h = await harness(t);
  for (const [status, headers] of [[403, {}], [503, { 'Retry-After': '86300' }]] as const) {
    const { d, jobId } = newBotLaunch(h);
    h.hub.failNext('/v1/peers', status, undefined, headers);
    await h.push('delivery', d);
    await until(() => h.statuses(jobId).length > 0, `the refusal after ${status}`);
    assert.equal(h.statuses(jobId)[0].state, 'failed');
    assert.equal((h.statuses(jobId)[0].output as { error: string }).error, 'directory_unavailable');
  }
  assert.equal(h.launches(), 0);
});

test('a launch that expires soon is refused while its thread still takes the refusal, not after the wait the hub asks for', async t => {
  const h = await harness(t);
  const { d, jobId } = newBotLaunch(h);
  d.message.loop = { ...d.message.loop, expires_at: new Date(h.clock.now() + 8 * 60_000).toISOString() };
  h.hub.failNext('/v1/peers', 503, undefined, { 'Retry-After': '240' }); // Past the margin of 5 minutes, within the 10 minutes of a wait.
  await h.push('delivery', d);
  await until(() => h.statuses(jobId).length > 0, 'the refusal');
  assert.deepEqual(h.statuses(jobId).map(s => [s.state, (s.output as { error: string }).error]), [['failed', 'directory_unavailable']]);
});

test('a launch cancelled while it waits for the directory never starts a session and frees its slot', async t => {
  const h = await harness(t, { cfg: { limits: { max_sessions: 1, max_open_sessions: 1 } } });
  for (let n = 0; n < 3; n++) {
    const { d, jobId } = newBotLaunch(h, NEW_BOT.slice(0, -2) + '012'[n] + 'G'), at = `run ${n}`;
    h.hub.failNext('/v1/peers', 503);
    await h.push('delivery', d);
    await until(() => h.log.entries.some(e => e.msg === 'launch waits for the peer directory' && e.meta!.jobId === jobId), 'the wait');
    const cancel = message(d.message.thread_id, d.message.sender, 'cancelled');
    cancel.message.kind = 'job_status'; cancel.message.job_status = { job_id: jobId, sequence: 1, state: 'cancelled' };
    await h.push('delivery', cancel);
    h.clock.advance(1000);
    await until(() => h.statuses(jobId).some(s => s.state === 'cancelled'), `the cancel ${at}`); await settle(20);
    h.inspect(l => { const job = l.job(jobId)!; assert.deepEqual([job.state, job.terminal, job.reattachPending], ['ended', 'cancelled', false], at); assert.equal(l.counts().open, 0, at); });
    assert.deepEqual(h.backend.sessions().filter(s => s.spec.jobId === jobId), [], at);
    assert.deepEqual(h.statuses(jobId).map(s => s.state), ['accepted', 'cancelled'], at);
  }
  await launched(h);
});

test('a launch cancelled as its backend returns a handle frees its slot and is settled once', async t => {
  const h = await harness(t, { cfg: { limits: { max_sessions: 1, max_open_sessions: 1 } } });
  // The cancel meets the attach only at one point of the launch: let it take one more microtask each time.
  let turns = 0, entered = () => {}, release = () => {};
  const start = h.backend.launch.bind(h.backend);
  h.backend.launch = async (spec, hooks) => {
    const handle = await start(spec, hooks);
    if (turns >= 5) return handle;
    entered();
    await new Promise<void>(r => { release = r; });
    for (let n = 0; n < turns; n++) await Promise.resolve();
    return handle;
  };
  for (; turns < 5; turns++) {
    const at = `with ${turns} microtasks`, ready = new Promise<void>(r => { entered = r; });
    const d = launch(h.clock.now()), jobId = d.message.metadata['vecnet.job_id'] as string;
    await h.push('delivery', d);
    await ready;
    const cancel = message(d.message.thread_id, d.message.sender, 'cancelled');
    cancel.message.kind = 'job_status'; cancel.message.job_status = { job_id: jobId, sequence: 1, state: 'cancelled' };
    const pushed = h.push('delivery', cancel);
    release();
    await pushed;
    await until(() => h.statuses(jobId).some(s => s.state === 'cancelled'), `the cancel ${at}`); await settle(20);
    h.inspect(l => { const job = l.job(jobId)!; assert.deepEqual([job.state, job.terminal, job.reattachPending], ['ended', 'cancelled', false], at); assert.equal(l.counts().open, 0, at); });
    assert.deepEqual(h.backend.sessions().filter(s => s.spec.jobId === jobId).map(s => [s.state.kind, s.settles]), [['ended', 1]], at);
    assert.deepEqual(h.statuses(jobId).map(s => s.state).filter(s => s !== 'running'), ['accepted', 'cancelled'], at);
  }
  await launched(h);
});

test('a follow-up that the launcher could not record as sent goes out by itself, once', async t => {
  const h = await harness(t);
  const { jobId, thread } = await launched(h);
  h.backend.finishTurn(jobId, 'first');
  await until(() => h.replies(thread).length === 1, 'first turn reply');
  const heal = failWrites(h, 'UPDATE ON inputs', "json_extract(NEW.data, '$.state') = 'sending'");
  const d = message(thread, REQUESTER, 'please continue');
  await h.push('delivery', d);
  await until(() => h.log.entries.some(e => e.msg === 'input kept after a failed send'), 'the kept input');
  heal();
  await until(() => { h.clock.advance(1000); return h.inspect(l => l.inputs(jobId, ['sent']).length === 1); }, 'the input to be sent');
  h.backend.finishTurn(jobId, 'answered');
  await until(() => h.receipts().some(r => r.delivery_id === d.delivery_id), 'the receipt'); await settle();
  assert.deepEqual(h.receipts().filter(r => r.delivery_id === d.delivery_id), [{ delivery_id: d.delivery_id, state: 'processed' }]);
  assert.equal(h.backend.sessions()[0].sent.length, 1);
});

test('a follow-up that was sent, but whose row could not be finished, gets one receipt, processed', async t => {
  const h = await harness(t);
  const { jobId, thread } = await launched(h);
  h.backend.finishTurn(jobId, 'first');
  await until(() => h.replies(thread).length === 1, 'first turn reply'); await settle();
  t.after(failReads(/^INSERT INTO ingress\(.* DO UPDATE/, 1)); // The update of the row to `done`.
  const d = message(thread, REQUESTER, 'please continue');
  await h.push('delivery', d);
  await until(() => h.log.entries.some(e => e.msg === 'ingress row failed'), 'the failed update'); await settle();
  h.inspect(l => { assert.equal(l.queued(10).length, 0); assert.deepEqual(l.inputs(jobId, ['sent']).map(i => i.deliveryId), [d.delivery_id]); });
  h.backend.finishTurn(jobId, 'answered');
  await until(() => h.receipts().some(r => r.delivery_id === d.delivery_id && r.state === 'processed'), 'the receipt'); await settle();
  assert.deepEqual(h.receipts().filter(r => r.delivery_id === d.delivery_id), [{ delivery_id: d.delivery_id, state: 'processed' }]);
  assert.deepEqual(h.replies(thread).at(-1)!.metadata!['launch.consumed'], [d.message.message_id]);
  assert.equal(h.backend.sessions()[0].sent.length, 1);
});

for (const [what, sender, control, note] of [['a settle', REQUESTER, 'settle', undefined], ['an extend', REQUESTER, 'extend', undefined], ['a message that is not relayed', STRANGER, undefined, 'not_relayed']] as const) {
  test(`${what} whose row could not be finished keeps its one receipt, processed`, async t => {
    const h = await harness(t), { jobId, thread } = await launched(h);
    h.backend.finishTurn(jobId, 'first'); await until(() => h.replies(thread).length === 1, 'first turn reply'); await settle();
    t.after(failReads(/^INSERT INTO ingress\(.* DO UPDATE/, 1)); // The update of the row to `done`.
    const d = message(thread, sender, 'x'); if (control) d.message.metadata['launch.control'] = control;
    await h.push('delivery', d);
    // The row of a settle is finished in the commit that ends the job, which is tried again.
    await until(() => h.log.entries.some(e => e.msg === (control === 'settle' ? 'session end not finished; retrying' : 'ingress row failed')), 'the failed update');
    if (control === 'settle') await until(() => { h.clock.advance(1000); return h.statuses(jobId).length === 3; }, 'the end');
    await until(() => h.inspect(l => l.queued(10).length === 0 && l.pendingOutbox(10, Number.MAX_SAFE_INTEGER).length === 0), 'nothing left to post');
    assert.deepEqual(h.receipts().filter(r => r.delivery_id === d.delivery_id), [{ delivery_id: d.delivery_id, state: 'processed', ...(note ? { note } : {}) }]);
  });
}

for (const answered of [true, false]) test(`a settle that the dispatcher has in its hands while the job ends keeps one receipt: ${answered ? 'that of the end' : 'failed, when the end did not answer it'}`, async t => {
  const clock = fakeClock(1000), log = memoryLog(), ledger = openLedger(':memory:', clock), outbox = createOutbox({ ledger, clock, log, hub: { async send() { throw new Error('not posted'); }, async receipt() {} } }), stop = new AbortController();
  t.after(() => { stop.abort(); ledger.close(); }); const jobs = createJobReporter({ ledger, outbox }), d = message('thr_one', REQUESTER, 'settle'); d.message.metadata = { 'launch.control': 'settle' };
  ledger.createJob({ jobId: 'job_one', threadId: 'thr_one', launchMessageId: 'msg_launch', requester: REQUESTER, policyKey: 'default', backend: 'fake', preset: 'test', permissionMode: 'ask', project: 'repo', title: 'job', input: {} as never, tag: 'vl-job_one',
    state: 'running', sessionRef: null, sessionKind: 'idle', turnCursor: null, branch: null, workspace: null, lastActivityAt: 0, parkedAt: null, deadlineAt: 3_600_000, createdAt: 0 });
  ledger.admit({ deliveryId: d.delivery_id, cursor: 'e1.1', threadId: 'thr_one', messageId: d.message.message_id, sender: REQUESTER, delivery: d, receivedAt: 1000 });
  const bridge = { async handleApprovalResponse() { return 'ignored'; }, cancelQueued() {}, async handleThreadReply() {
    // An end that was stored before a restart is recorded now, in one commit with the receipt of the settle that asked for it.
    ledger.tx(() => { if (answered) outbox.enqueue('receipt', `vl.rc.${d.delivery_id}.processed`, { delivery_id: d.delivery_id, state: 'processed' }, 'job_one'); jobs.report('job_one', 'succeeded', { ended: 'settled' }); });
    return 'ignored';
  } };
  void createDispatcher({ ledger, outbox, jobs, clock, log, bridge, cfg: testConfig(), host: 'test-host', self: LAUNCHER, dir: { name: () => 'requester', isOperator: () => false, loaded: () => true }, backends: () => new Map(), lane: () => undefined, accepted() {} } as unknown as DispatchDeps).run(stop.signal);
  await until(() => ledger.queued(9).length === 0, 'the end of the row');
  assert.deepEqual(ledger.pendingOutbox(9, 1e15).filter(r => r.kind === 'receipt').map(r => r.payload), [{ delivery_id: d.delivery_id, ...(answered ? { state: 'processed' } : { state: 'failed', note: 'session_ended' }) }]);
});
test('a launch or a follow-up that the ledger does not take is logged with its job', async t => {
  const h = await harness(t);
  const { jobId, thread } = await launched(h);
  const failed = () => h.log.entries.filter(e => e.msg === 'ingress row failed').map(e => e.meta);
  let heal = failWrites(h, 'INSERT ON jobs');
  const d = launch(h.clock.now()); await h.push('delivery', d);
  await until(() => failed().length === 1, 'the failed launch'); heal();
  heal = failWrites(h, 'INSERT ON inputs');
  const m = message(thread, REQUESTER, 'please continue'); await h.push('delivery', m);
  await until(() => failed().length === 2, 'the failed follow-up'); heal();
  assert.deepEqual(failed(), [{ deliveryId: d.delivery_id, jobId: d.message.metadata['vecnet.job_id'], code: 'internal_error' }, { deliveryId: m.delivery_id, jobId, code: 'internal_error' }]);
});

test('an accepted launch that stops at a failed ledger write is logged with its job', async t => {
  const h = await harness(t), heal = failWrites(h, 'UPDATE ON jobs', "json_extract(NEW.data, '$.state') = 'launching'");
  const d = launch(h.clock.now()); await h.push('delivery', d);
  await until(() => h.log.entries.some(e => e.msg === 'launch failed'), 'the failed launch'); heal();
  assert.deepEqual(h.log.entries.filter(e => e.msg === 'launch failed').map(e => e.meta), [{ jobId: d.message.metadata['vecnet.job_id'] }]);
  assert.equal(h.launches(), 0);
});

test('a launch whose branch cannot be recorded is logged with its job', async t => {
  const h = await harness(t), heal = failWrites(h, 'UPDATE ON jobs', "json_extract(NEW.data, '$.state') = 'launching' AND json_extract(NEW.data, '$.branch') IS NOT NULL");
  const d = launch(h.clock.now()), jobId = d.message.metadata['vecnet.job_id'] as string; await h.push('delivery', d);
  await until(() => { h.clock.advance(1000); return h.statuses(jobId).some(s => s.state === 'failed'); }, 'the failed status'); heal();
  assert.deepEqual(h.log.entries.filter(e => e.msg === 'launch failed').map(e => e.meta), [{ jobId, backend: 'fake' }]);
});

const QUEUE = /FROM ingress WHERE json_extract\(data, '\$\.state'\) = 'queued'/;
test('failed reads of the delivery queue do not end the dispatcher: a launch and a follow-up go through without a restart, each once', async t => {
  const h = await harness(t), { jobId, thread } = await launched(h);
  h.backend.finishTurn(jobId, 'first'); await until(() => h.replies(thread).length === 1, 'the first reply'); await settle();
  const lines = () => h.log.entries.filter(e => /^delivery queue/.test(e.msg)).map(e => [e.level, e.msg]);
  for (let outage = 1; outage <= 2; outage++) {
    const heal = failReads(QUEUE, 3); t.after(heal);
    const d = launch(h.clock.now()), m = message(thread, REQUESTER, `follow-up ${outage}`), launchedId = d.message.metadata['vecnet.job_id'] as string;
    await h.push('delivery', d); await h.push('delivery', m);
    await until(() => lines().length === 2 * outage - 1, 'the failed read');
    for (let n = 0; n < 3; n++) { h.clock.advance(30_000); await settle(20); }
    await until(() => h.statuses(launchedId).some(s => s.state === 'running'), 'the launch');
    await until(() => h.backend.sessions()[0].sent.length === outage, 'the follow-up'); heal(); await settle();
    assert.equal(h.launches(), 1 + outage); assert.equal(h.backend.sessions()[0].sent.length, outage);
  }
  assert.deepEqual(lines(), [1, 2].flatMap(() => [['error', 'delivery queue not read; trying again'], ['info', 'delivery queue read again']]));
});

test('while the ledger takes no write a delivery is tried again every 30 s, not without a pause, and launches once afterwards', async t => {
  const h = await harness(t);
  const heals = [failWrites(h, 'UPDATE ON ingress'), failWrites(h, 'INSERT ON jobs'), failWrites(h, 'INSERT ON outbox')];
  const d = launch(h.clock.now()), jobId = d.message.metadata['vecnet.job_id'] as string; await h.push('delivery', d);
  const lines = () => h.log.entries.filter(e => /^ingress row/.test(e.msg)).map(e => e.meta!.jobId);
  await until(() => lines().length >= 2, 'the first try'); await settle(200);
  assert.deepEqual(lines(), [jobId, jobId], 'one try while the clock stands still');
  h.clock.advance(30_000); await until(() => lines().length === 4, 'the second try'); await settle();
  assert.equal(lines().length, 4); assert.equal(h.launches(), 0);
  for (const heal of heals) heal();
  h.clock.advance(30_000); await until(() => h.statuses(jobId).some(s => s.state === 'running'), 'the launch'); await settle();
  assert.equal(h.launches(), 1); assert.deepEqual(h.statuses(jobId).map(s => s.state), ['accepted', 'running']);
});

for (const [name, fail, line] of [
  ['a failed read of the delivery queue', () => failReads(QUEUE), 'delivery queue not read; trying again'],
  ['a failure that could not be recorded', (h: Harness) => failWrites(h, 'UPDATE ON ingress'), 'ingress row failure not recorded'],
] as const) {
  test(`a stop while the dispatcher waits after ${name} ends at once, and the next start launches`, async t => {
    const h = await harness(t); await settle();
    const heal = fail(h); t.after(() => { try { heal(); } catch { /* Healed below. */ } });
    const d = launch(h.clock.now()), jobId = d.message.metadata['vecnet.job_id'] as string; await h.push('delivery', d);
    await until(() => h.log.entries.some(e => e.msg === line), 'the failure');
    let stopped = false; void h.daemon.stop().then(() => { stopped = true; });
    await until(() => stopped, 'the stop, without the clock moving');
    heal(); await h.restart();
    await until(() => h.statuses(jobId).some(s => s.state === 'running'), 'the launch'); await settle(); assert.equal(h.launches(), 1);
  });
}

test('a stop while a launch waits for the directory leaves it queued; the next start launches it once', async t => {
  const h = await harness(t);
  const { d, jobId } = newBotLaunch(h);
  h.hub.failNext('/v1/peers', 503);
  await h.push('delivery', d);
  await until(() => h.log.entries.some(e => e.msg === 'launch waits for the peer directory'), 'the wait');
  await h.daemon.stop();
  assert.deepEqual(h.inspect(l => l.queued(10).map(r => r.deliveryId)), [d.delivery_id]);
  assert.equal(h.statuses(jobId).length, 0); assert.equal(h.receipts().length, 0);
  // Unavailable at the start as well: the launch waits again, for a requester nobody knows yet.
  h.hub.failNext('/v1/peers', 503); h.hub.failNext('/v1/peers', 503);
  await h.restart();
  await until(() => h.log.entries.filter(e => e.msg === 'launch waits for the peer directory').length === 2, 'the wait after the restart');
  h.clock.advance(1000);
  await until(() => h.statuses(jobId).some(s => s.state === 'running'), 'the launch');
  assert.equal(h.launches(), 1);
});

test('requester job_status cancelled → lane.cancel → cancelled', async t => {
  const h = await harness(t);
  const { jobId, thread, d } = await launched(h);
  const cancel = message(thread, REQUESTER, 'cancel');
  cancel.message.kind = 'job_status';
  cancel.message.in_reply_to = d.message.message_id;
  cancel.message.job_status = { job_id: jobId, sequence: 1, state: 'cancelled' };
  await h.push('delivery', cancel);
  await until(() => h.statuses(jobId).some(s => s.state === 'cancelled'), 'cancelled job_status');
  const final = h.statuses(jobId).at(-1)!;
  assert.equal(final.state, 'cancelled'); assert.equal(final.sequence, 3);
  assert.equal((final.output as Record<string, unknown>).workspace_kept, true);
  assert.equal((final.output as Record<string, unknown>).branch, `launch/${jobId}`);
  const session = h.backend.sessions()[0];
  assert.ok(session.interrupts >= 1); assert.equal(session.settles, 1);
  assert.equal(h.inspect(l => l.job(jobId)!.terminal), 'cancelled');
  // A cancel from anyone else is not a cancel.
  const other = await launched(h);
  const spoof = message(other.thread, STRANGER, 'cancel');
  spoof.message.kind = 'job_status';
  spoof.message.job_status = { job_id: other.jobId, sequence: 1, state: 'cancelled' };
  await h.push('delivery', spoof);
  await until(() => h.receipts().some(r => r.delivery_id === spoof.delivery_id), 'receipt for a spoofed cancel');
  assert.deepEqual(h.receipts().find(r => r.delivery_id === spoof.delivery_id), { delivery_id: spoof.delivery_id, state: 'processed', note: 'not_relayed' });
  assert.equal(h.inspect(l => l.job(other.jobId)!.state), 'running');
});

test('message in an unknown thread → processed note not_a_job_thread, no reply', async t => {
  const h = await harness(t);
  const d = message('thr_01JD3Q5G9Z1B3D5F7H9K1M3P5Z', REQUESTER, 'hello?');
  await h.push('delivery', d);
  await until(() => h.receipts().length > 0, 'receipt');
  await settle();
  assert.deepEqual(h.receipts(), [{ delivery_id: d.delivery_id, state: 'processed', note: 'not_a_job_thread' }]);
  assert.equal(h.sends().length, 0);
  assert.equal(h.inspect(l => l.queued(10).length), 0);
});

test('outbox 422 expired on a job-thread send settles that session as failed expired', async t => {
  const h = await harness(t);
  const { jobId, thread } = await launched(h);
  h.hub.failNext('/v1/messages', 422, { error: { code: 'expired', message: 'expired', details: {} } });
  h.backend.finishTurn(jobId, 'turn text');
  await until(() => h.statuses(jobId).some(s => s.state === 'failed'), 'failed expired job_status');
  assert.deepEqual(h.statuses(jobId).at(-1)!.output, { error: 'expired' });
  assert.equal(h.backend.sessions()[0].settles, 1);
  h.inspect(l => { assert.equal(l.job(jobId)!.terminal, 'failed'); assert.equal(l.counts().open, 0); });
  // The refused turn reply was the only job-thread send that did not land.
  assert.equal(h.replies(thread).length, 1);
});

test('directory_updated removing the requester → interrupt, note, cancelled requester_retired after 10 min', async t => {
  const h = await harness(t);
  const { jobId, thread } = await launched(h);
  h.hub.setPeers([
    directoryEntry({ peer_id: LAUNCHER, name: 'launcher-test', kind: 'launcher' }),
    directoryEntry({ peer_id: OPERATOR, name: 'operator', kind: 'operator' }),
  ]);
  await h.push('directory_updated', { change: 'removed', peer_id: REQUESTER });
  await until(() => h.backend.sessions()[0].interrupts === 1, 'interrupt');
  await until(() => h.replies(thread).some(r => /retired/.test(r.content.text)), 'retirement note');
  const note = h.replies(thread).find(r => /retired/.test(r.content.text))!;
  assert.match(note.idempotency_key, new RegExp(`^vl\\.nt\\.${jobId}\\.requester_retired\\.1$`));
  h.clock.advance(9 * 60_000);
  await settle();
  assert.equal(h.statuses(jobId).some(s => s.state === 'cancelled'), false);
  h.clock.advance(60_000);
  await until(() => h.statuses(jobId).some(s => s.state === 'cancelled'), 'cancelled requester_retired');
  assert.deepEqual(h.statuses(jobId).at(-1)!.output, { reason: 'requester_retired' });
  assert.equal(h.backend.sessions()[0].settles, 1);
});

test('a requester retired while the daemon was down → after restart: interrupt, note, cancelled requester_retired after 10 min', async t => {
  const h = await harness(t);
  const { jobId, thread } = await launched(h);
  h.hub.setPeers([
    directoryEntry({ peer_id: LAUNCHER, name: 'launcher-test', kind: 'launcher' }),
    directoryEntry({ peer_id: OPERATOR, name: 'operator', kind: 'operator' }),
  ]);
  await h.restart();
  await until(() => h.backend.sessions()[0].interrupts === 1, 'interrupt');
  await until(() => h.replies(thread).some(r => /retired/.test(r.content.text)), 'retirement note');
  h.clock.advance(10 * 60_000);
  await until(() => h.statuses(jobId).some(s => s.state === 'cancelled'), 'cancelled requester_retired');
  assert.deepEqual(h.statuses(jobId).at(-1)!.output, { reason: 'requester_retired' });
  assert.equal(h.replies(thread).filter(r => /retired/.test(r.content.text)).length, 1);
});

for (const back of ['later', 'first', undefined] as const) test(`the interrupt for a requester who is gone, whose session is away, ${back ? `is taken back when the requester returns, and the session ${back === 'first' ? 'within' : 'behind'} the 10 minutes` : 'does not stand in the way of the cancel'}`, async t => {
  const h = await harness(t), { jobId } = await launched(h), peers = (...more: ReturnType<typeof directoryEntry>[]) => h.hub.setPeers([directoryEntry({ peer_id: LAUNCHER, name: 'launcher-test', kind: 'launcher' }), directoryEntry({ peer_id: OPERATOR, name: 'operator', kind: 'operator' }), ...more]), stored = () => h.inspect(l => l.kv(`lane:${jobId}`).get('stop')) !== undefined;
  const pass = async (s: number) => { for (let n = 0; n < s; n += 30) { h.clock.advance(30_000); await settle(2); } }; h.daemon.crash(); h.backend.failReattach(Infinity); peers(); await h.restart(); await until(stored, 'the stored interrupt');
  if (back) { peers(directoryEntry({ peer_id: REQUESTER, name: 'requester', kind: 'session' })); await h.push('directory_updated', { change: 'added', peer_id: REQUESTER }); } await pass(back === 'first' ? 120 : 540);
  if (back === 'later') { // The ledger cannot be read, then it refuses to forget it, and each time it is asked again.
    const armed = () => h.inspect(l => l.kv('daemon').get(`retire:${jobId}`)) !== undefined, readable = failReads(/FROM jobs WHERE/); t.after(readable); await pass(90); readable(); assert.deepEqual([stored(), armed()], [true, true]);
    const heal = failWrites(h, 'DELETE ON kv', "OLD.key = 'stop'"); await pass(60); assert.deepEqual([stored(), armed()], [true, true]); heal(); await pass(30); assert.deepEqual([stored(), armed()], [false, false]);
  } else if (!back) await pass(120); h.backend.failReattach(0); await pass(900);
  if (!back) await until(() => h.statuses(jobId).at(-1)!.state === 'cancelled', 'the cancel'); assert.equal(h.inspect(l => l.job(jobId)!.state), back ? 'running' : 'ended'); if (back) assert.equal(h.backend.sessions()[0].interrupts, 0); else assert.deepEqual(h.statuses(jobId).at(-1)!.state, 'cancelled');
});
for (const [by, damaged] of [['cancel', '{"command":"inter'], ['settle', 'null']] as const) test(`a control that cannot be read (${damaged}), whose delivery is still queued, is answered and does not hold up a ${by} of its job`, async t => {
  const h = await harness(t), { jobId, thread } = await launched(h), stop = message(thread, REQUESTER, 'stop'), end = message(thread, REQUESTER, 'end'), answers = (d: Delivery) => h.receipts().filter(r => r.delivery_id === d.delivery_id).map(r => r.state);
  stop.message.metadata = { 'launch.control': 'interrupt' }; if (by === 'settle') end.message.metadata = { 'launch.control': 'settle' }; else Object.assign(end.message, { kind: 'job_status', job_status: { job_id: jobId, sequence: 1, state: 'cancelled' } });
  h.daemon.crash(); h.inspect(l => l.kv(`lane:${jobId}`).set(`control:${stop.delivery_id}`, damaged)); await h.restart({ waiting: [stop] }); await settle(20); await h.push('delivery', end);
  const state = () => h.statuses(jobId).at(-1)!.state, over = () => answers(stop).length > 0 && answers(end).length > 0 && state() !== 'running'; for (let n = 0; n < 60 && !over(); n++) { h.clock.advance(1000); await settle(2); } await until(over, 'the end and both receipts'); assert.deepEqual([answers(stop), answers(end)], [['failed'], ['processed']]); assert.equal(state(), by === 'cancel' ? 'cancelled' : 'succeeded');
});
test('a settle that cannot be read, whose end is stored and whose delivery is still queued, is answered once, by that end', async t => {
  const h = await harness(t), { jobId, thread } = await launched(h), end = message(thread, REQUESTER, 'end'); end.message.metadata = { 'launch.control': 'settle' }; h.daemon.crash();
  h.inspect(l => { const kv = l.kv(`lane:${jobId}`); kv.set(`control:${end.delivery_id}`, '{"command":"set'); kv.set('ending', JSON.stringify({ mode: 'requested', ended: 'settled', extra: {} })); l.updateJob(jobId, { state: 'settling' }); });
  h.backend.failReattach(2); await h.restart({ waiting: [end] }); await settle(20); for (let n = 0; n < 60 && h.statuses(jobId).at(-1)!.state === 'running'; n++) { h.clock.advance(5000); await settle(2); }
  const answers = () => h.receipts().filter(r => r.delivery_id === end.delivery_id).map(r => r.state); await until(() => answers().length > 0, 'the receipt'); await settle(20); assert.equal(h.statuses(jobId).at(-1)!.state, 'succeeded'); assert.deepEqual(answers(), ['processed']);
});
test('requester message relays to the agent; a stranger gets not_relayed', async t => {
  const h = await harness(t);
  const { jobId, thread } = await launched(h);
  h.backend.finishTurn(jobId, 'first');
  await until(() => h.replies(thread).length === 1, 'first turn reply');
  const stranger = message(thread, STRANGER, 'do something else');
  await h.push('delivery', stranger);
  await until(() => h.receipts().some(r => r.delivery_id === stranger.delivery_id), 'stranger receipt');
  assert.deepEqual(h.receipts().find(r => r.delivery_id === stranger.delivery_id), { delivery_id: stranger.delivery_id, state: 'processed', note: 'not_relayed' });
  const relayed = message(thread, REQUESTER, 'please continue');
  await h.push('delivery', relayed);
  await until(() => h.backend.sessions()[0].sent.length === 1, 'relayed input');
  assert.match(h.backend.sessions()[0].sent[0].items[0].text, /please continue/);
  assert.equal(h.backend.sessions()[0].sent.some(s => s.items.some(i => /something else/.test(i.text))), false);
});

for (const reached of [true, false]) {
  test(`a follow-up whose send fails once (backend ${reached ? 'took it, its answer was lost' : 'never got it'}) is reported once, as processed`, async t => {
    const h = await harness(t);
    let fail = false;
    const start = h.backend.launch.bind(h.backend);
    h.backend.launch = async (...args) => {
      const handle = await start(...args), send = handle.send.bind(handle);
      handle.send = async (input, mode) => {
        if (!fail) return send(input, mode);
        fail = false;
        if (reached) await send(input, mode);
        throw new Error('socket closed: private text');
      };
      return handle;
    };
    const { jobId, thread } = await launched(h);
    h.backend.finishTurn(jobId, 'first');
    await until(() => h.replies(thread).length === 1, 'first turn reply');
    fail = true;
    const d = message(thread, REQUESTER, 'please continue');
    await h.push('delivery', d);
    await until(() => h.log.entries.some(e => e.msg === 'input kept after a failed send'), 'the kept input');
    assert.deepEqual(h.log.entries.find(e => e.msg === 'input kept after a failed send')!.meta, { jobId, deliveryId: d.delivery_id });
    await settle();
    assert.equal(h.receipts().some(r => r.delivery_id === d.delivery_id), false, 'no receipt while the outcome is open');
    h.inspect(l => { assert.equal(l.queued(10).length, 0); assert.deepEqual(l.inputs(jobId, ['sending']).map(i => i.deliveryId), [d.delivery_id]); });
    h.clock.advance(1000);
    await until(() => h.inspect(l => l.inputs(jobId, ['sent']).length === 1), 'the recovered input');
    h.backend.finishTurn(jobId, 'follow-up answered');
    await until(() => h.receipts().some(r => r.delivery_id === d.delivery_id), 'the receipt'); await settle();
    assert.deepEqual(h.receipts().filter(r => r.delivery_id === d.delivery_id), [{ delivery_id: d.delivery_id, state: 'processed' }]);
    assert.deepEqual(h.replies(thread).at(-1)!.metadata!['launch.consumed'], [d.message.message_id]);
    assert.equal(h.backend.sessions()[0].sent.length, 1, 'the agent got it once');
    assert.ok(!h.log.text().includes('private text'));
  });
}

test('a control that fails is still reported as failed', async t => {
  const h = await harness(t);
  const start = h.backend.launch.bind(h.backend);
  h.backend.launch = async (...args) => { const handle = await start(...args); handle.interrupt = async () => { throw new Error('private text'); }; return handle; };
  const { thread } = await launched(h);
  const d = message(thread, REQUESTER, ''); d.message.metadata = { ...d.message.metadata, 'launch.control': 'interrupt' };
  await h.push('delivery', d);
  await until(() => h.receipts().some(r => r.delivery_id === d.delivery_id), 'the receipt');
  assert.deepEqual(h.receipts().filter(r => r.delivery_id === d.delivery_id), [{ delivery_id: d.delivery_id, state: 'failed', note: 'internal_error' }]);
});

test('an unknown launch-input key holding a synthetic credential never reaches the failed report', async t => {
  const h = await harness(t);
  const secret = 'vn_peer_' + 'A'.repeat(43);
  const d = launch(h.clock.now(), { [secret]: true });
  const jobId = d.message.metadata['vecnet.job_id'] as string;
  await h.push('delivery', d);
  await until(() => h.statuses(jobId).length > 0, 'failed job_status');
  const sent = h.sends().filter(s => s.job_status?.job_id === jobId);
  assert.deepEqual(sent.map(s => s.job_status!.output), [{ error: 'invalid_input', reason: '/*: unknown key' }]);
  assert.ok(!JSON.stringify(sent).includes(secret) && !JSON.stringify(sent).includes('A'.repeat(20)));
});

test('two default requesters each get the default per-requester session cap', async t => {
  const h = await harness(t, { cfg: { policies: { default: { backends: ['fake'], permission_modes: ['ask'], projects: ['repo'], max_sessions: 1, max_open_sessions: 1, launches_per_hour: 1 } } } });
  const first = await launched(h);
  const other = launch(h.clock.now()); other.message.sender = STRANGER;
  const otherId = other.message.metadata['vecnet.job_id'] as string;
  await h.push('delivery', other);
  await until(() => h.statuses(otherId).some(s => s.state === 'running' || s.state === 'failed'), 'second requester result');
  assert.deepEqual(h.statuses(otherId).map(s => s.state), ['accepted', 'running']);
  h.inspect(l => { assert.equal(l.job(first.jobId)!.policyKey, REQUESTER); assert.equal(l.job(otherId)!.policyKey, STRANGER); });
  const again = launch(h.clock.now());
  const againId = again.message.metadata['vecnet.job_id'] as string;
  await h.push('delivery', again);
  await until(() => h.statuses(againId).length > 0, 'refusal');
  assert.equal(h.statuses(againId)[0].state, 'failed');
  assert.equal((h.statuses(againId)[0].output as { error: string }).error, 'cap_reached');
});

test('the launch Delivery is turn one\'s input: processed with turn one, listed in its launch.consumed; failed if the session ends first', async t => {
  const h = await harness(t);
  const { d, jobId, thread } = await launched(h);
  await settle(20);
  assert.equal(h.receipts().some(r => r.delivery_id === d.delivery_id), false, 'not processed before the first turn finishes');
  h.backend.finishTurn(jobId, 'turn one');
  await until(() => h.replies(thread).length === 1 && h.receipts().some(r => r.delivery_id === d.delivery_id), 'turn one reply and receipt');
  assert.deepEqual(h.replies(thread)[0].metadata!['launch.consumed'], [d.message.message_id]);
  assert.deepEqual(h.receipts().filter(r => r.delivery_id === d.delivery_id), [{ delivery_id: d.delivery_id, state: 'processed' }]);

  const lost = await launched(h);
  h.backend.exitProcess(lost.jobId, false);
  await until(() => h.statuses(lost.jobId).some(s => s.state === 'failed'), 'session_exited');
  await until(() => h.receipts().some(r => r.delivery_id === lost.d.delivery_id), 'launch delivery receipt');
  assert.deepEqual(h.receipts().filter(r => r.delivery_id === lost.d.delivery_id), [{ delivery_id: lost.d.delivery_id, state: 'failed', note: 'session_ended' }]);
});

for (const restart of [false, true]) {
  test(`an answer that overtakes the hub's answer to the question's own post ${restart ? 'and waits when the launcher restarts is not taken for a new message' : 'reaches the agent as the answer'}`, { timeout: 30_000 }, async t => {
    // As the hub does: one message for one key.
    const named = new Map<string, SendResponse>(); let id = '', release = () => {}; const held = new Promise<void>(resolve => { release = resolve; });
    t.after(() => release()); // Before the harness stops its launcher, which waits for this answer.
    const h = await harness(t, { answered: async (req, res) => { const first = named.get(req.idempotency_key) ?? res; named.set(req.idempotency_key, first); if (req.metadata?.['launch.question']) { id = first.message_id; await held; } return first; } });
    const { jobId, thread } = await launched(h), sent = () => h.backend.sessions()[0].sent.length; h.backend.finishTurn(jobId, 'first'); await until(() => h.replies(thread).length === 1, 'the reply');
    const answer = h.backend.ask(jobId, { requestId: 'q1', blocking: true, questions: [{ id: 'color', text: 'Which?', options: [{ label: 'Red' }, { label: 'Blue' }], allowOther: false, secret: false }] });
    await until(() => id !== '', 'the question'); const d = message(thread, REQUESTER, 'Blue'); d.message.in_reply_to = id; await h.push('delivery', d); await settle();
    const mine = () => h.receipts().filter(r => r.delivery_id === d.delivery_id); assert.deepEqual(mine(), []); assert.equal(sent(), 0);
    if (restart) { await h.restart(); await settle(); assert.deepEqual(mine(), []); assert.equal(sent(), 0); }
    release(); await until(() => mine().length > 0, 'the receipt'); await settle(); assert.deepEqual(mine().map(r => r.state), ['processed']); assert.equal(sent(), 0);
    if (!restart) assert.deepEqual(await answer, { answers: { color: 'Blue' }, answeredBy: REQUESTER });
    else assert.equal(h.replies(thread).filter(r => /Your answer was not applied/.test(r.content.text)).length, 1);
  });
}

/** A job of the requester, and a launcher that started again but could not read who its peers are, `fails` times. */
async function unreadDirectory(t: TestContext, fails: number, o: { launch?: Record<string, unknown>; retryAfter?: string; send?: (first: boolean) => Promise<void> } = {}) {
  const h = await harness(t), job = await launched(h, o.launch ?? {}); h.backend.finishTurn(job.jobId, 'the result'); await until(() => h.replies(job.thread).length === 1, 'the reply');
  const reattach = h.backend.reattach.bind(h.backend); let sends = 0; if (o.send) h.backend.reattach = async (...a) => { const r = await reattach(...a); if (r.found !== 'none') { const send = r.handle.send.bind(r.handle); r.handle.send = async (...x) => { await o.send!(sends++ === 0); return send(...x); }; } return r; };
  h.daemon.crash(); const first = h.peersCalls(); for (let n = 0; n < fails; n++) h.hub.failNext('/v1/peers', 503, undefined, o.retryAfter ? { 'Retry-After': o.retryAfter } : undefined); await h.restart(); await settle(20);
  const from = (sender: string, text: string, metadata: Record<string, unknown> = {}) => { const d = message(job.thread, sender, text); Object.assign(d.message.metadata, metadata); return d; };
  const answer = (d: { delivery_id: string }) => h.receipts().filter(r => r.delivery_id === d.delivery_id && ['processed', 'failed'].includes(r.state)).map(r => `${r.state} ${r.note}`);
  const pass = async (ms: number, step = 5000) => { for (let gone = 0; gone < ms; gone += step) { h.clock.advance(Math.min(step, ms - gone)); await settle(5); } };
  const failed = () => h.log.entries.filter(e => e.msg === 'directory refresh failed').length;
  /** The next read of the peers comes after this time, not a second before. Waits until it has failed, however slow the machine is. */
  const nextRead = async (ms: number) => { const calls = h.peersCalls(), before = failed(); h.clock.advance(ms - 1000); await settle(10); assert.equal(h.peersCalls(), calls, `a read before ${ms} ms`); h.clock.advance(1000); await until(() => failed() > before, `the read after ${ms} ms`); await settle(5); };
  /** Goes on until the peers are read, and a little longer. */
  const read = async () => { for (let n = 0; n < 100 && h.peersCalls() <= first + fails; n++) { h.clock.advance(5000); await settle(5); } assert.equal(h.peersCalls(), first + fails + 1); await settle(20); };
  const reached = (d: { delivery_id: string }) => h.inspect(l => l.inputs(job.jobId, ['buffered', 'sending', 'sent', 'consumed']).some(i => i.deliveryId === d.delivery_id));
  const send = async (...ds: Delivery[]) => { for (const d of ds) await h.push('delivery', d); await settle(20); };
  return { h, ...job, from, answer, pass, nextRead, read, reached, send };
}
test('a launcher that could not read its peers at the start asks again within seconds, not after an hour, and stops asking then', async t => {
  const s = await unreadDirectory(t, 7); for (const wait of [5, 10, 20, 30, 30, 30]) await s.nextRead(wait * 1000);
  await s.read(); const reads = s.h.peersCalls(); await s.pass(600_000, 60_000); assert.equal(s.h.peersCalls(), reads);
});
test('a message of the operator waits until the launcher has read who the operator is, and then reaches the agent', async t => {
  const s = await unreadDirectory(t, 2), d = s.from(OPERATOR, 'go on'); await s.h.push('delivery', d); await settle(20); assert.deepEqual(s.answer(d), []);
  await s.read(); assert.equal(s.h.inspect(l => l.inputs(s.jobId, ['buffered', 'sending', 'sent', 'consumed']).filter(i => i.deliveryId === d.delivery_id).length), 1); assert.equal(s.answer(d).includes('processed not_relayed'), false);
});
test('a settle of the operator waits until the launcher has read who the operator is, and then ends the job', async t => {
  const s = await unreadDirectory(t, 2), d = s.from(OPERATOR, 'settle', { 'launch.control': 'settle' }); await s.h.push('delivery', d); await settle(20); assert.deepEqual(s.answer(d), []);
  await s.read(); await s.pass(20_000); assert.deepEqual(s.answer(d), ['processed undefined']); assert.deepEqual(s.h.statuses(s.jobId).slice(2).map(x => [x.state, (x.output as { ended?: string }).ended]), [['succeeded', 'settled']]);
});
test('a stranger is still refused once the peers are known, and the requester does not wait for that', async t => {
  const s = await unreadDirectory(t, 2), own = s.from(REQUESTER, 'go on'); await s.h.push('delivery', own); await settle(20);
  assert.equal(s.h.inspect(l => l.inputs(s.jobId, ['buffered', 'sending', 'sent', 'consumed']).filter(i => i.deliveryId === own.delivery_id).length), 1);
  const d = s.from(STRANGER, 'settle', { 'launch.control': 'settle' }); await s.h.push('delivery', d); await settle(20); assert.deepEqual(s.answer(d), []);
  await s.read(); assert.deepEqual(s.answer(d), ['processed not_relayed']); assert.equal(s.h.statuses(s.jobId).length, 2);
});
test('when the peers cannot be read for ten minutes, the sender is told so, and a later restart does nothing about it', async t => {
  const s = await unreadDirectory(t, 200), d = s.from(OPERATOR, 'settle', { 'launch.control': 'settle' }); await s.h.push('delivery', d); await s.pass(590_000, 59_000); assert.deepEqual(s.answer(d), []);
  await s.pass(20_000); assert.deepEqual(s.answer(d), ['failed directory_unavailable']); await s.h.restart(); await s.pass(60_000, 5000); assert.equal(s.h.statuses(s.jobId).length, 2); assert.deepEqual(s.answer(d), ['failed directory_unavailable']);
});
test('a cancel of the requester does not wait behind a message whose sender is not known yet', async t => {
  const s = await unreadDirectory(t, 4), d = s.from(OPERATOR, 'go on'); await s.h.push('delivery', d); await settle(20);
  const cancel = s.from(REQUESTER, 'cancelled'); cancel.message.kind = 'job_status'; cancel.message.job_status = { job_id: s.jobId, sequence: 1, state: 'cancelled' }; await s.h.push('delivery', cancel);
  await settle(20); assert.deepEqual(s.h.statuses(s.jobId).slice(2).map(x => x.state), ['cancelled']); assert.deepEqual(s.answer(cancel), ['processed undefined']);
  assert.deepEqual(s.answer(d), []); await s.read(); assert.deepEqual(s.answer(d), ['failed session_ended']);
});
test('a launcher that stops while a message waits for its peers leaves the message for the next one', async t => {
  const s = await unreadDirectory(t, 2), d = s.from(OPERATOR, 'settle', { 'launch.control': 'settle' }); await s.h.push('delivery', d); await settle(20); await s.h.restart(); await settle(20); assert.deepEqual(s.answer(d), []);
  await s.pass(60_000); assert.deepEqual(s.answer(d), ['processed undefined']); assert.deepEqual(s.h.statuses(s.jobId).slice(2).map(x => x.state), ['succeeded']);
});
test('the hub says when the launcher may ask for its peers again, and no answer makes it wait for more than an hour', async t => {
  const s = await unreadDirectory(t, 3, { retryAfter: '120' }); await s.nextRead(5000); await s.nextRead(120_000);
  const far = await unreadDirectory(t, 3, { retryAfter: '2592000' }), sleep = far.h.clock.sleep; let longest = 0; far.h.clock.sleep = (ms, signal) => { longest = Math.max(longest, ms); return sleep.call(far.h.clock, ms, signal); };
  await far.nextRead(5000); assert.equal(longest, 3_600_000);
});
test('what the requester sends passes the messages that wait for the peers of the launcher', async t => {
  const s = await unreadDirectory(t, 500), others = Array.from({ length: 4 }, (_, n) => s.from(OPERATOR, `note ${n}`)), text = s.from(REQUESTER, 'go on'); await s.send(...others, text); assert.equal(s.reached(text), true);
  const extend = s.from(REQUESTER, 'extend', { 'launch.control': 'extend' }), stop = s.from(REQUESTER, 'stop', { 'launch.control': 'interrupt' }); await s.send(extend, stop); assert.deepEqual([extend, stop].map(s.answer), [['processed undefined'], ['processed undefined']]);
  const end = s.from(REQUESTER, 'settle', { 'launch.control': 'settle' }); await s.send(end); await s.pass(20_000); assert.deepEqual(s.answer(end), ['processed undefined']); assert.deepEqual(others.map(s.answer), [[], [], [], []]);
  await s.pass(560_000, 56_000); assert.deepEqual(others.map(s.answer), [[], [], [], []]); await s.pass(30_000); assert.deepEqual(others.map(s.answer), Array.from({ length: 4 }, () => ['failed directory_unavailable'])); // The limit counts once, not for each.
});
test('messages of the operator that waited reach the agent in their order', async t => {
  const s = await unreadDirectory(t, 3), all = Array.from({ length: 5 }, (_, n) => s.from(OPERATOR, `note ${n}`)); await s.send(...all); await s.read();
  assert.deepEqual(s.h.inspect(l => l.inputs(s.jobId, ['buffered', 'sending', 'sent', 'consumed']).map(i => i.deliveryId).filter(id => all.some(d => d.delivery_id === id))), all.map(d => d.delivery_id));
});
test('a relay_from peer reaches the agent before the peers are read, and its controls are refused behind that', async t => {
  const s = await unreadDirectory(t, 3, { launch: { relay_from: [STRANGER] } }), text = s.from(STRANGER, 'go on'), other = s.from(STRANGER, 'how far?', { 'launch.control': 'status' }), end = s.from(STRANGER, 'settle', { 'launch.control': 'settle' });
  await s.send(end, text, other); assert.deepEqual([text, other, end].map(s.reached), [true, true, false]); assert.deepEqual(s.answer(end), []); await s.read(); assert.deepEqual(s.answer(end), ['processed not_relayed']); assert.equal(s.h.statuses(s.jobId).length, 2);
});
test('a decision in words waits for the peers whoever sends it, also in the thread with the operator; another kind of message does not', async t => {
  const s = await unreadDirectory(t, 3), thread = 'thr_01JD3Q5H2A4C6E8G0J2M4N6P7D'; s.h.inspect(l => l.setEscalationThread(s.jobId, thread)); const yes = { 'launch.decision': 'Allow once' };
  const own = s.from(REQUESTER, 'yes', yes), there = message(thread, OPERATOR, 'yes'), status = s.from(STRANGER, 'done'); Object.assign(there.message.metadata, yes); status.message.kind = 'job_status'; status.message.job_status = { job_id: s.jobId, sequence: 1, state: 'cancelled' };
  const plain = message(thread, STRANGER, 'hello'); await s.send(own, there, plain, status); assert.deepEqual([own, there, plain, status].map(s.answer), [[], [], [], ['processed not_relayed']]);
  await s.read(); assert.deepEqual([own, there, plain].map(s.answer), [['processed not_relayed'], ['processed not_relayed'], ['processed not_relayed']]); assert.equal(s.h.statuses(s.jobId).length, 2);
});
test('an orderly stop leaves the messages that wait for the peers to the next launcher', async t => {
  const s = await unreadDirectory(t, 2), text = s.from(OPERATOR, 'go on'), stop = s.from(OPERATOR, 'extend', { 'launch.control': 'extend' }); await s.send(text, stop); await s.h.daemon.stop(); await settle(20); assert.deepEqual([text, stop].map(s.answer), [[], []]);
  assert.equal(s.h.inspect(l => l.queued(10).length), 2); await s.h.restart(); await settle(20); assert.equal(s.reached(text), false); await s.read(); assert.equal(s.reached(text), true); assert.deepEqual(s.answer(stop), ['processed undefined']);
});
test('more messages than one look at the queue takes, all waiting for the peers, do not hold up another job', async t => {
  const h = await harness(t), a = await launched(h), d = launch(h.clock.now()), id = 'job_01JD3Q5H2A4C6E8G0J2M4N6P2B'; d.delivery_id = 'dly_01JD3Q5H2A4C6E8G0J2M4N6P2B'; Object.assign(d.message, { message_id: 'msg_01JD3Q5H2A4C6E8G0J2M4N6P2B', thread_id: 'thr_01JD3Q5H2A4C6E8G0J2M4N6P2B' }); d.message.metadata['vecnet.job_id'] = id;
  await h.push('delivery', d); await until(() => h.statuses(id).some(s => s.state === 'running'), 'the second job'); h.daemon.crash();
  const extend = message(d.message.thread_id, REQUESTER, 'extend'); extend.message.metadata = { 'launch.control': 'extend' }; // A cancel would not show it: the job looks for that by itself.
  h.inspect(l => l.tx(() => { for (let n = 0; n < 1001; n++) { const x = message(a.thread, STRANGER, `m${n}`); l.admit({ cursor: `e1.${1000 + n}`, deliveryId: x.delivery_id, messageId: x.message.message_id, threadId: a.thread, sender: STRANGER, delivery: x, receivedAt: h.clock.now() }); }
    l.admit({ cursor: 'e1.2001', deliveryId: extend.delivery_id, messageId: extend.message.message_id, threadId: d.message.thread_id, sender: REQUESTER, delivery: extend, receivedAt: h.clock.now() }); }));
  for (let n = 0; n < 200; n++) h.hub.failNext('/v1/peers', 503); await h.restart(); await until(() => h.receipts().some(r => r.delivery_id === extend.delivery_id && r.state === 'processed'), 'the extend, without the clock moving'); assert.equal(h.inspect(l => l.queued(5000).length), 1001);
});
test('a message that waits for the peers goes on as soon as they are read for another reason, without the clock moving', async t => {
  const s = await unreadDirectory(t, 1), d = s.from(OPERATOR, 'go on'); await s.send(d); assert.equal(s.reached(d), false);
  await s.h.push('directory_updated', { change: 'added', peer_id: STRANGER }); await until(() => s.reached(d), 'the message at the agent');
});
test('a second launch in the thread of a job is refused at once, also before the peers are read', async t => {
  const s = await unreadDirectory(t, 200), d = launch(s.h.clock.now()), id = 'job_01JD3Q5H2A4C6E8G0J2M4N6P3C'; d.delivery_id = 'dly_01JD3Q5H2A4C6E8G0J2M4N6P3C'; Object.assign(d.message, { message_id: 'msg_01JD3Q5H2A4C6E8G0J2M4N6P3C', thread_id: s.thread, sender: STRANGER });
  d.message.metadata['vecnet.job_id'] = id; await s.h.push('delivery', d); await until(() => s.h.statuses(id).length > 0, 'the refusal'); assert.deepEqual(s.h.statuses(id).map(x => [x.state, (x.output as { reason: string }).reason]), [['failed', 'one job per thread']]);
});
for (const when of ['at its first look', 'while it waits'] as const) test(`a read of the ledger that fails once ${when} does not refuse a settle that waits for the peers`, async t => {
  const s = await unreadDirectory(t, 4), d = s.from(OPERATOR, 'settle', { 'launch.control': 'settle' }), fail = () => failReads(/FROM jobs WHERE json_extract\(data, '\$\.threadId'\)/, 1); let heal = when === 'at its first look' ? fail() : () => {}; t.after(() => heal());
  await s.send(d); if (when === 'while it waits') { heal = fail(); await s.pass(10_000); } heal(); assert.deepEqual(s.answer(d), []); await s.read(); await s.pass(20_000); assert.deepEqual(s.answer(d), ['processed undefined']); assert.deepEqual(s.h.statuses(s.jobId).slice(2).map(x => x.state), ['succeeded']);
});
for (const what of ['that runs', 'that runs, behind a second restart', 'whose message was still being sent', 'whose message was to be sent again', 'of a message that waits too', 'whose message came behind one that is over', 'whose message came while the last reply was uploaded', 'that began after it'] as const) test(`an interrupt of the operator that waited for the peers stops the turn ${what}`, async t => {
  let sent!: () => void, tried = false; const gate = new Promise<void>(done => { sent = done; }); t.after(() => sent());
  const send = what.endsWith('being sent') ? async () => { tried = true; await gate; } : what.endsWith('sent again') ? async (first: boolean) => { tried = true; if (first) throw new Error('injected'); } : undefined;
  const s = await unreadDirectory(t, what.endsWith('restart') ? 5 : 3, { send }), d = s.from(OPERATOR, 'stop', { 'launch.control': 'interrupt' }), session = () => s.h.backend.sessions()[0], running = (n: number) => until(() => session().state.kind === 'turn_running', `turn ${n}`);
  const go = (text: string, by = REQUESTER) => s.send(s.from(by, text)), over = async (text: string) => { s.h.backend.finishTurn(s.jobId, text); await until(() => session().state.kind === 'idle', 'the end of the turn'); await settle(20); };
  if (send) { await go('part 2'); await until(() => tried, 'the send'); await settle(20); assert.equal(session().state.kind, 'idle'); }
  else if (what.endsWith('waits too')) await go('part 2', OPERATOR); else { await go('part 2'); await running(2); }
  if (what.endsWith('uploaded')) { for (let n = 0; n < 3; n++) s.h.hub.failNext('/v1/blobs', 503); await over('x'.repeat(1024 * 1024 + 9)); await go('part 3'); }
  if (what.endsWith('one that is over')) { await over('two'); await go('part 3'); await running(3); }
  await s.send(d); assert.deepEqual(s.answer(d), []); if (send) { sent(); await s.pass(3000, 1000); await running(2); }
  if (what.endsWith('after it')) { await over('two'); await go('part 3'); await running(3); } if (what.endsWith('restart')) { await s.h.restart(); await settle(20); assert.deepEqual(s.answer(d), []); }
  assert.equal(session().interrupts, 0); await s.read(); for (let n = 0; n < 60 && !session().interrupts; n++) await s.pass(1000, 1000); assert.equal(session().interrupts, 1); await until(() => s.answer(d).length > 0, 'the receipt'); assert.deepEqual(s.answer(d), ['processed undefined']);
});
for (const who of ['the requester', 'the operator', 'the operator, whose name is read later'] as const) test(`an interrupt of ${who} that comes before the backend gives the session back stops the turn that runs, and is answered then`, async t => {
  const h = await harness(t), { jobId, thread } = await launched(h), stop = message(thread, who === 'the requester' ? REQUESTER : OPERATOR, 'stop'), session = () => h.backend.sessions()[0], answers = () => h.receipts().filter(r => r.delivery_id === stop.delivery_id).map(r => `${r.state} ${r.note}`);
  stop.message.metadata = { 'launch.control': 'interrupt' }; h.daemon.crash(); h.backend.failReattach(Infinity); if (who.endsWith('later')) for (let n = 0; n < 3; n++) h.hub.failNext('/v1/peers', 503); const pass = async (s: number) => { for (let n = 0; n < s; n += 5) { h.clock.advance(5000); await settle(2); } };
  await h.restart(); await settle(20); await h.push('delivery', stop); await pass(60); assert.deepEqual(answers(), []); assert.equal(session().interrupts, 0); h.backend.failReattach(0);
  for (let n = 0; n < 140 && !session().interrupts; n++) await pass(5); assert.equal(session().interrupts, 1); await until(() => answers().length > 0, 'the receipt'); assert.deepEqual(answers(), ['processed undefined']); assert.deepEqual(h.inspect(l => l.job(jobId)!.state), 'running');
});
test('an interrupt while the session is still being started stops its first turn', async t => {
  const h = await harness(t), start = h.backend.launch.bind(h.backend), d = launch(h.clock.now()); let go!: () => void; const gate = new Promise<void>(done => { go = done; }); t.after(() => go()); h.backend.launch = async (...a) => { await gate; return start(...a); };
  await h.push('delivery', d); await until(() => h.statuses(d.message.metadata['vecnet.job_id'] as string).length > 0, 'the accepted job'); const stop = message(d.message.thread_id, REQUESTER, 'stop'); stop.message.metadata = { 'launch.control': 'interrupt' }; await h.push('delivery', stop); await settle(20);
  const answers = () => h.receipts().filter(r => r.delivery_id === stop.delivery_id).map(r => r.state); assert.deepEqual(answers(), []); go(); await until(() => answers().length > 0, 'the receipt'); assert.deepEqual(answers(), ['processed']); assert.equal(h.backend.sessions()[0].interrupts, 1);
});
for (const late of [false, true]) test(`an interrupt that waited for the peers stops its turn, although the one before that ended while no launcher ran${late ? ' and is given late' : ''}`, async t => {
  const h = await harness(t), { jobId, thread } = await launched(h), stop = message(thread, OPERATOR, 'stop'), session = () => h.backend.sessions()[0]; stop.message.metadata = { 'launch.control': 'interrupt' }; h.daemon.crash(); h.backend.finishTurn(jobId, 'one'); h.backend.startTurn(jobId);
  let give!: () => void; const gate = new Promise<void>(done => { give = done; }), reattach = h.backend.reattach.bind(h.backend); t.after(() => give()); if (!late) give();
  h.backend.reattach = async (...a) => { const r = await reattach(...a); if (r.found !== 'none') { const turns = r.handle.turns.bind(r.handle); r.handle.turns = async function* (...x) { await gate; yield* turns(...x); }; } return r; };
  for (let n = 0; n < 3; n++) h.hub.failNext('/v1/peers', 503); await h.restart({ waiting: [stop] }); await settle(20); for (let n = 0; n < 7; n++) { h.clock.advance(1000); await settle(5); } assert.equal(h.replies(thread).length, late ? 0 : 1); give(); await until(() => h.replies(thread).length === 1, 'the reply of the first turn'); assert.equal(session().interrupts, 0);
  for (let n = 0; n < 60 && !session().interrupts; n++) { h.clock.advance(1000); await settle(5); } assert.equal(session().interrupts, 1); await until(() => h.receipts().some(r => r.delivery_id === stop.delivery_id && r.state === 'processed'), 'the receipt');
});
for (const then of ['the peers are read', 'the launcher starts again'] as const) test(`a message that waited too long, whose refusal the ledger takes only in part, is not refused and passed on as well when ${then}`, async t => {
  const s = await unreadDirectory(t, 22), go = s.from(OPERATOR, 'go on'), end = s.from(OPERATOR, 'settle', { 'launch.control': 'settle' }), refused = (d: { delivery_id: string }) => s.h.inspect(l => l.enqueued(`vl.rc.${d.delivery_id}.failed`)); await s.send(go, end); await s.pass(590_000, 30_000);
  const heal = failWrites(s.h, 'UPDATE ON ingress', `NEW.id IN ('${go.delivery_id}', '${end.delivery_id}')`), tried = () => s.h.log.entries.some(e => e.msg === 'messages refused: peer directory unavailable'); for (let n = 0; n < 30 && !tried(); n++) await s.pass(1000, 1000);
  assert.ok(tried()); assert.deepEqual([refused(go), refused(end)], [false, false]); if (then === 'the launcher starts again') s.h.daemon.crash(); heal(); if (then === 'the launcher starts again') await s.h.restart();
  await s.pass(60_000); for (const d of [go, end]) assert.ok(s.answer(d).length <= 1, s.answer(d).join()); assert.equal(refused(go) && s.reached(go), false); assert.deepEqual(s.answer(end), refused(end) ? ['failed directory_unavailable'] : ['processed undefined']);
  assert.equal(s.h.statuses(s.jobId).some(x => x.state === 'succeeded'), !refused(end));
});
test('when the commit that refuses the messages which waited too long fails, the log counts none of them, and each is answered once with the next look', async t => {
  const s = await unreadDirectory(t, 200), all = [1, 2, 3].map(n => s.from(STRANGER, `m${n}`)), said = () => s.h.log.entries.filter(e => e.msg === 'messages refused: peer directory unavailable').map(e => e.meta); await s.send(...all);
  const exec = DatabaseSync.prototype.exec; let left = 1; t.after(() => { DatabaseSync.prototype.exec = exec; });
  DatabaseSync.prototype.exec = function (sql) { if (left > 0 && sql === 'COMMIT' && /refuseLate/.test(new Error().stack!)) { left--; throw new Error('injected'); } return exec.call(this, sql); };
  await s.pass(660_000, 30_000); assert.equal(left, 0); assert.deepEqual(said(), [{ messages: 0, not_recorded: 3 }, { messages: 3 }]); assert.deepEqual(all.map(s.answer), all.map(() => ['failed directory_unavailable']));
});
test('many messages whose wait for the peers ends together are refused in a few looks at the queue, and one that cannot be answered does not keep the others', async t => {
  const h = await harness(t), a = await launched(h); h.backend.finishTurn(a.jobId, 'the result'); await until(() => h.replies(a.thread).length === 1, 'the reply'); h.daemon.crash(); const all = Array.from({ length: 300 }, (_, n) => message(a.thread, STRANGER, `m${n}`));
  h.inspect(l => l.tx(() => all.forEach((x, n) => l.admit({ cursor: `e1.${1000 + n}`, deliveryId: x.delivery_id, messageId: x.message.message_id, threadId: a.thread, sender: STRANGER, delivery: x, receivedAt: h.clock.now() }))));
  for (let n = 0; n < 200; n++) h.hub.failNext('/v1/peers', 503); await h.restart(); await settle(20); for (let n = 0; n < 10; n++) { h.clock.advance(59_000); await settle(5); } assert.equal(h.inspect(l => l.queued(5000).length), 300);
  const heal = failWrites(h, 'INSERT ON outbox', `NEW.key = 'vl.rc.${all[7].delivery_id}.failed'`), prepare = DatabaseSync.prototype.prepare; let looks = 0; DatabaseSync.prototype.prepare = function (sql, ...rest) { if (/FROM ingress WHERE json_extract\(data, '\$\.state'\) = 'queued' ORDER/.test(sql)) looks++; return prepare.call(this, sql, ...rest); }; t.after(() => { DatabaseSync.prototype.prepare = prepare; });
  h.clock.advance(15_000); await settle(20); assert.ok(looks > 0 && looks <= 6, `${looks} looks`); DatabaseSync.prototype.prepare = prepare; assert.deepEqual(h.inspect(l => l.queued(5000).map(r => r.deliveryId)), [all[7].delivery_id]);
  heal(); h.clock.advance(5000); await settle(20); assert.equal(h.inspect(l => l.queued(5000).length), 0); assert.equal(h.inspect(l => all.filter(d => l.enqueued(`vl.rc.${d.delivery_id}.failed`)).length), 300);
});
