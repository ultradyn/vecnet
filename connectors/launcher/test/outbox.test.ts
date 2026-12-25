import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { delivery, fakeClock, memoryLog } from '../../hub-client/testing/fixtures.ts';
import { HubError } from '../../hub-client/src/errors.ts';
import type { HubApi } from '../../hub-client/src/ports.ts';
import type { SendRequest } from '../../hub-client/src/wire.ts';
import { openLedger } from '../src/ledger.ts';
import { createOutbox } from '../src/outbox.ts';
import { createJobReporter } from '../src/jobs.ts';
import { redactText } from '../src/redact.ts';
import { turnReply } from '../src/session.ts';
import type { JobRow } from '../src/ledger.ts';

function jobRow(jobId = 'job_one', patch: Partial<JobRow> = {}) {
  return {
    jobId, threadId: `thr_${jobId}`, launchMessageId: `msg_${jobId}`, requester: 'peer_requester', policyKey: 'prn_owner',
    backend: 't3', preset: 'default', permissionMode: 'ask' as const, project: 'repo', title: 'A job',
    input: { backend: 't3', preset: 'default', project: 'repo', permission_mode: 'ask' as const },
    tag: `vl-${jobId}`, state: 'accepted' as const, sessionRef: null, sessionKind: null, turnCursor: null,
    branch: null, workspace: null, lastActivityAt: 100, parkedAt: null, deadlineAt: 100000, createdAt: 100, ...patch,
  };
}

async function flush() { for (let n = 0; n < 40; n++) await Promise.resolve(); }
function response() { return { message_id: 'msg_sent', thread_id: 'thr_one', deliveries: [], spilled: false }; }
function request(key: string): SendRequest { return { idempotency_key: key, priority: 'hold', content: { text: 'secret body' } }; }

test('outbox sends in order, retries 503 then succeeds, keeps pending across a reopen', async t => {
  const dir = mkdtempSync(join(tmpdir(), 'vl-outbox-'));
  const path = join(dir, 'ledger.db'), clock = fakeClock(100), log = memoryLog();
  let l = openLedger(path, clock); t.after(() => { l.close(); rmSync(dir, {recursive: true, force: true}); });
  l.enqueue('send', 'first', request('first'), 'first'); l.enqueue('receipt', 'second', {delivery_id: 'dly_two', state: 'processed'}, 'second');
  l.close(); l = openLedger(path, clock); assert.equal(l.pendingOutbox(10, 100).length, 2);
  const calls: string[] = [], sent: unknown[] = []; let active = 0, maximum = 0;
  const hub: Pick<HubApi, 'send' | 'receipt'> = {
    async send(req) { active++; maximum = Math.max(maximum, active); calls.push(req.idempotency_key); await Promise.resolve(); active--; if (calls.length === 1) throw new HubError(503, 'unavailable'); return response(); },
    async receipt(req) { calls.push(req.delivery_id); },
  };
  const o = createOutbox({ledger: l, clock, log, hub}), stop = new AbortController();
  o.onSent((row, res) => sent.push([row.key, res]));
  const running = o.run(stop.signal); o.kick(); o.kick(); const concurrent = o.run(stop.signal);
  await flush(); assert.deepEqual(calls, ['first']); assert.equal(l.pendingOutbox(10, clock.now()).length, 2);
  clock.advance(1000); await flush();
  assert.deepEqual(calls, ['first', 'first', 'dly_two']); assert.equal(maximum, 1);
  assert.deepEqual(sent, [['first', response()], ['second', undefined]]); assert.deepEqual(l.pendingOutbox(10, clock.now()), []);
  stop.abort(); await Promise.all([running, concurrent]);
});

test('outbox: 409 idempotency_conflict marks failed and logs the key, never sent', async t => {
  const clock = fakeClock(), l = openLedger(':memory:', clock), log = memoryLog(); t.after(() => l.close());
  const o = createOutbox({ledger: l, clock, log, hub: {async send() { throw new HubError(409, 'idempotency_conflict', {body: 'secret body'}); }, async receipt() {}}});
  o.enqueue('send', 'collision', request('collision'), 'tag_collision');
  let sent = 0, rejected = 0;
  o.onSent(() => sent++); o.onRejected(row => { rejected++; assert.equal(l.pendingOutbox(10, 0).length, 0); assert.equal(row.state, 'failed'); });
  const stop = new AbortController(), running = o.run(stop.signal); await flush(); stop.abort(); await running;
  assert.equal(sent, 0); assert.equal(rejected, 1); assert.equal(l.pendingOutbox(10, 0).length, 0);
  assert.match(log.text(), /collision/); assert.match(log.text(), /tag_collision/); assert.ok(!log.text().includes('secret body'));
  assert.equal(l.enqueue('send', 'collision', request('collision'), 'same'), 1); assert.equal(l.pendingOutbox(10, 0).length, 0);
});

test('outbox: 409 stale_sequence re-sequences the job_status to last_sequence+1 under a new key and sends it', async t => {
  const clock = fakeClock(), l = openLedger(':memory:', clock), log = memoryLog(); t.after(() => l.close()); l.createJob(jobRow());
  const calls: SendRequest[] = [], sent: string[] = [];
  const o = createOutbox({ledger: l, clock, log, hub: {async send(req) { calls.push(req); if (calls.length === 1) throw new HubError(409, 'stale_sequence', {last_sequence: 41}); return response(); }, async receipt() {}}});
  l.tx(() => createJobReporter({ledger: l, outbox: o}).report('job_one', 'accepted'));
  o.onSent(row => sent.push(row.key)); const stop = new AbortController(), running = o.run(stop.signal);
  await flush(); stop.abort(); await running;
  assert.deepEqual(calls.map(r => r.idempotency_key), ['vl.js.job_one.1', 'vl.js.job_one.42']);
  assert.deepEqual(calls.map(r => r.job_status?.sequence), [1, 42]); assert.deepEqual(sent, ['vl.js.job_one.42']);
  assert.equal(l.job('job_one')?.statusSeq, 42); assert.deepEqual(l.pendingOutbox(10, 0), []);
});

test('outbox: 429 Retry-After 120 defers the row, does not spin, does not fail it, and sends after fakeClock +120 s', async t => {
  const clock = fakeClock(100), l = openLedger(':memory:', clock), log = memoryLog(); t.after(() => l.close());
  const calls: string[] = []; let rejected = 0;
  const o = createOutbox({ledger: l, clock, log, hub: {async send(req) { calls.push(req.idempotency_key); if (calls.length === 1) throw new HubError(429, 'rate_limited', {}, 120000); return response(); }, async receipt() {}}});
  o.onRejected(() => rejected++); o.enqueue('send', 'first', request('first'), 'first'); o.enqueue('send', 'second', request('second'), 'second');
  const stop = new AbortController(), running = o.run(stop.signal); await flush();
  const deferred = l.pendingOutbox(10, 120100).find(r => r.key === 'first');
  assert.equal(deferred?.state, 'pending'); assert.equal(deferred?.notBefore, 120100);
  clock.advance(119999); o.kick(); await flush(); assert.deepEqual(calls, ['first']); assert.equal(rejected, 0);
  clock.advance(1); await flush(); assert.deepEqual(calls, ['first', 'first', 'second']);
  assert.equal(rejected, 0); assert.deepEqual(l.pendingOutbox(10, clock.now()), []); stop.abort(); await running;
});

test('outbox marks a 422 failed, logs no body, and calls onRejected', async t => {
  const clock = fakeClock(), l = openLedger(':memory:', clock), log = memoryLog(); t.after(() => l.close());
  const err = new HubError(422, 'expired', {body: 'secret body'}), rejected: unknown[] = [];
  const o = createOutbox({ledger: l, clock, log, hub: {async send() { throw err; }, async receipt() {}}});
  o.enqueue('send', 'expired', request('expired'), 'job_one');
  o.onRejected((row, error) => { assert.equal(l.pendingOutbox(10, 0).length, 0); rejected.push([row.state, error]); });
  const stop = new AbortController(), running = o.run(stop.signal); await flush(); stop.abort(); await running;
  assert.deepEqual(rejected, [['failed', err]]); assert.match(log.text(), /expired/); assert.match(log.text(), /job_one/);
  assert.ok(!log.text().includes('secret body')); assert.ok(!log.text().includes('hub error'));
});

/** A long turn's reply as the lane stores it, with its file. */
function longReply(key: string, full = 'x'.repeat(100 * 1024)): SendRequest {
  const { req } = turnReply({ ...jobRow(), statusSeq: 0, terminal: null, turns: 0, updatedAt: 0, reattachPending: false, endedAt: null, instructions: null } as unknown as JobRow, 1,
    { type: 'turn_finished', turnId: key, at: '', outcome: 'completed', finalText: full, consumed: [] }, [], redactText);
  return { ...req, idempotency_key: key, attachments: [{ sha256: 'a'.repeat(64), size: full.length, media_type: 'text/markdown', name: 'turn-1.md' }] };
}
for (const [status, code] of [[422, 'unknown_blob'], [422, 'blob_id_required'], [422, 'attachment_size_mismatch'], [422, 'invalid_value'], [410, 'blob_purged'], [410, 'blob_expired'], [409, 'upload_incomplete']] as const) {
  test(`outbox: a reply whose file the hub refuses with ${status} ${code} goes out without it and says so`, async t => {
    const clock = fakeClock(), l = openLedger(':memory:', clock), log = memoryLog(); t.after(() => l.close());
    l.createJob(jobRow()); const posts: SendRequest[] = [], ended: string[] = [], full = 'ä€'.repeat(40 * 1024);
    const o = createOutbox({ ledger: l, clock, log, hub: { async send(req) { posts.push(req); if (req.attachments) throw new HubError(status, code); return response(); }, async receipt() {} } });
    o.onSent(row => ended.push(`sent ${row.key}`)); o.onRejected(row => ended.push(`rejected ${row.key}`));
    const reply = longReply('long', full); o.enqueue('send', 'long', reply, 'job_one'); o.enqueue('send', 'next', { ...request('next'), thread_id: 'thr_job_one' }, 'job_one');
    const stop = new AbortController(), running = o.run(stop.signal); await flush(); stop.abort(); await running;
    assert.deepEqual(posts.map(p => p.idempotency_key), ['long', 'long', 'next']); assert.deepEqual(ended, ['sent long', 'sent next']);
    const { attachments: _, content: before, ...rest } = reply, { content, ...sent } = posts[1];
    assert.deepEqual(sent, rest); assert.ok(Buffer.byteLength(content.text) <= 60 * 1024);
    const [text, marker] = content.text.split('\n'); assert.equal(marker, `[truncated: ${Buffer.byteLength(full)} bytes; the full text could not be attached]`);
    assert.ok(full.startsWith(text)); assert.ok(Buffer.byteLength(text) > 60 * 1024 - 100); assert.ok(before.text.startsWith(text));
    assert.deepEqual(log.entries.map(e => [e.level, e.msg, e.meta]), [['warn', 'outbox post goes out without its file', { status, code, key: 'long', tag: 'job_one' }]]);
  });
}
test('outbox: a long reply that quotes the marker keeps its text when it goes out without its file', async t => {
  const clock = fakeClock(), l = openLedger(':memory:', clock), log = memoryLog(); t.after(() => l.close()); const posts: SendRequest[] = [];
  const o = createOutbox({ ledger: l, clock, log, hub: { async send(req) { posts.push(req); if (req.attachments) throw new HubError(422, 'unknown_blob'); return response(); }, async receipt() {} } });
  const full = `intro\n[truncated: 5 bytes; full text attached]\n${'x'.repeat(100 * 1024)}`; o.enqueue('send', 'long', longReply('long', full), 'job_one');
  const stop = new AbortController(), running = o.run(stop.signal); await flush(); stop.abort(); await running;
  assert.equal(posts.length, 2); assert.ok(Buffer.byteLength(posts[1].content.text) > 60 * 1024 - 100); assert.ok(posts[1].content.text.endsWith(`[truncated: ${full.length} bytes; the full text could not be attached]`));
});
test('outbox: a reply with a file that is refused for another reason is rejected once, with that reason', async t => {
  const clock = fakeClock(), l = openLedger(':memory:', clock), log = memoryLog(); t.after(() => l.close());
  const rejected: string[] = []; let posts = 0;
  const o = createOutbox({ ledger: l, clock, log, hub: { async send() { posts++; throw new HubError(422, 'expired'); }, async receipt() {} } });
  o.onRejected((row, err) => rejected.push(`${row.key} ${err.code}`)); o.enqueue('send', 'long', longReply('long'), 'job_one');
  const stop = new AbortController(), running = o.run(stop.signal); await flush(); stop.abort(); await running;
  assert.equal(posts, 2); assert.deepEqual(rejected, ['long expired']); assert.equal(l.pendingOutbox(10, 0).length, 0);
});
test('outbox: a reply with a file whose key the hub knows with another body is not changed and not posted again', async t => {
  const clock = fakeClock(), l = openLedger(':memory:', clock), log = memoryLog(); t.after(() => l.close());
  const rejected: string[] = []; let posts = 0;
  const o = createOutbox({ ledger: l, clock, log, hub: { async send() { posts++; throw new HubError(409, 'idempotency_conflict'); }, async receipt() {} } });
  o.onRejected((row, err) => rejected.push(`${err.code} ${(row.payload as SendRequest).attachments?.length}`)); o.enqueue('send', 'long', longReply('long'), 'job_one');
  const stop = new AbortController(), running = o.run(stop.signal); await flush(); stop.abort(); await running;
  assert.equal(posts, 1); assert.deepEqual(rejected, ['idempotency_conflict 1']); assert.match(log.text(), /outbox key collision/);
});

test('stale sequence recovery preserves queued status order without colliding with reserved keys', async t => {
  const clock = fakeClock(), l = openLedger(':memory:', clock); t.after(() => l.close()); l.createJob(jobRow());
  const calls: SendRequest[] = [];
  const o = createOutbox({ledger: l, clock, log: memoryLog(), hub: {async send(req) { calls.push(req); if (calls.length === 1) throw new HubError(409, 'stale_sequence', {last_sequence: 1}); return response(); }, async receipt() {}}});
  const reporter = createJobReporter({ledger: l, outbox: o});
  l.tx(() => { reporter.report('job_one', 'accepted'); reporter.report('job_one', 'running'); reporter.report('job_one', 'succeeded'); });
  const stop = new AbortController(), running = o.run(stop.signal);
  // Attach immediately so a broken worker is observed as an assertion failure, never an unhandled rejection.
  const result = running.then(() => undefined, err => err);
  await flush(); stop.abort(); const error = await result; assert.equal(error, undefined);
  assert.deepEqual(calls.map(r => r.job_status?.sequence), [1, 2, 3, 4]);
  assert.deepEqual(calls.map(r => r.idempotency_key), ['vl.js.job_one.1', 'vl.js.job_one.2', 'vl.js.job_one.3', 'vl.js.job_one.4']);
  assert.equal(l.job('job_one')?.statusSeq, 4); assert.deepEqual(l.pendingOutbox(10, 0), []);
});

test('a deferred head survives reopening and prevents ready rows from overtaking it', async t => {
  const dir = mkdtempSync(join(tmpdir(), 'vl-deferred-'));
  const path = join(dir, 'ledger.db'), clock = fakeClock(); let l = openLedger(path, clock); t.after(() => { l.close(); rmSync(dir, {recursive: true, force: true}); });
  const first = l.enqueue('send', 'first', inThread('first', 'thr_a'), 'first'); l.deferOutbox(first, 120000);
  l.enqueue('send', 'second', inThread('second', 'thr_a'), 'second'); l.close(); l = openLedger(path, clock);
  const calls: string[] = [];
  const o = createOutbox({ledger: l, clock, log: memoryLog(), hub: {async send(req) { calls.push(req.idempotency_key); return response(); }, async receipt() {}}});
  const stop = new AbortController(), running = o.run(stop.signal); await flush(); assert.deepEqual(calls, []);
  clock.advance(119999); await flush(); assert.deepEqual(calls, []);
  clock.advance(1); await flush(); assert.deepEqual(calls, ['first', 'second']); stop.abort(); await running;
});

test('sent callback writes commit with the sent row; a callback failure leaves a replayable pending row', async t => {
  const clock = fakeClock(), l = openLedger(':memory:', clock); t.after(() => l.close());
  const keys: string[] = [];
  const hub = {async send(req: SendRequest) { keys.push(req.idempotency_key); return response(); }, async receipt() {}};
  const broken = createOutbox({ledger: l, clock, log: memoryLog(), hub});
  broken.enqueue('send', 'atomic', request('atomic'), 'question');
  broken.onSent(() => { l.kv('questions').set('message_id', 'msg_sent'); throw new Error('callback crashed'); });
  await assert.rejects(broken.run(new AbortController().signal), /callback crashed/);
  assert.equal(l.kv('questions').get('message_id'), undefined); assert.equal(l.pendingOutbox(10, 0).length, 1);
  const recovered = createOutbox({ledger: l, clock, log: memoryLog(), hub});
  recovered.onSent((_row, result) => { l.kv('questions').set('message_id', (result as {message_id: string}).message_id); });
  const stop = new AbortController(), running = recovered.run(stop.signal); await flush(); stop.abort(); await running;
  assert.deepEqual(keys, ['atomic', 'atomic']); assert.equal(l.kv('questions').get('message_id'), 'msg_sent');
  assert.deepEqual(l.pendingOutbox(10, 0), []);
});

/** A hub that answers every call with `status` until `answer` is cleared, on the given ledger. */
function blockedHub(answer: HubError) {
  const calls: string[] = [];
  const hub = {
    answer: answer as HubError | undefined, calls,
    async send(req: SendRequest) { calls.push(req.idempotency_key); if (hub.answer) throw hub.answer; return response(); },
    async receipt(req: { delivery_id: string }) { calls.push(req.delivery_id); if (hub.answer) throw hub.answer; },
  };
  return hub;
}

// The hub gives client_rate_limited only to a credential it does not know (PROTOCOL 20.2).
for (const [status, code] of [[401, 'unauthenticated'], [410, 'hub_moved'], [429, 'client_rate_limited']] as const) {
  test(`outbox: ${status} ${code} keeps every row, retries the head each minute, and sends all in order once it ends`, async t => {
    const clock = fakeClock(100), l = openLedger(':memory:', clock), log = memoryLog(); t.after(() => l.close());
    const hub = blockedHub(new HubError(status, code, { new_url: 'https://elsewhere.invalid' }));
    const o = createOutbox({ledger: l, clock, log, hub}); let rejected = 0; o.onRejected(() => rejected++);
    o.enqueue('send', 'first', request('first'), 'job_one'); o.enqueue('receipt', 'second', {delivery_id: 'dly_two', state: 'processed'}, 'job_one'); o.enqueue('send', 'third', request('third'), 'job_two');
    const stop = new AbortController(), running = o.run(stop.signal); await flush();
    assert.deepEqual(hub.calls, ['first']); assert.equal(l.pendingOutbox(10, clock.now()).length, 3);
    clock.advance(59_999); o.kick(); await flush(); assert.deepEqual(hub.calls, ['first']);
    clock.advance(1); await flush(); assert.deepEqual(hub.calls, ['first', 'first']);
    const lines = () => log.entries.filter(e => e.msg === 'outbox blocked');
    assert.deepEqual(lines(), [{ level: 'error', msg: 'outbox blocked', meta: { status, code } }], 'one line for the whole outage');
    assert.ok(!log.text().includes('elsewhere'));
    hub.answer = undefined; clock.advance(60_000); await flush();
    assert.deepEqual(hub.calls.slice(2), ['first', 'dly_two', 'third']); assert.equal(rejected, 0);
    assert.deepEqual(l.pendingOutbox(10, clock.now()), []);
    hub.answer = new HubError(status, code); o.enqueue('send', 'fourth', request('fourth'), 'job_two'); await flush();
    assert.equal(lines().length, 2, 'a later outage is logged again');
    stop.abort(); await running;
  });

  test(`outbox: a restart after ${status} ${code} sends at once`, async t => {
    const clock = fakeClock(100), l = openLedger(':memory:', clock); t.after(() => l.close());
    const hub = blockedHub(new HubError(status, code));
    const first = createOutbox({ledger: l, clock, log: memoryLog(), hub}); first.enqueue('send', 'result', request('result'), 'job_one');
    let stop = new AbortController(), running = first.run(stop.signal); await flush(); stop.abort(); await running;
    assert.deepEqual(hub.calls, ['result']);
    hub.answer = undefined; stop = new AbortController(); running = createOutbox({ledger: l, clock, log: memoryLog(), hub}).run(stop.signal); await flush();
    assert.deepEqual(hub.calls, ['result', 'result'], 'no wait is left over from the last run'); assert.deepEqual(l.pendingOutbox(10, clock.now()), []);
    stop.abort(); await running;
  });
}

test('outbox: a 403, a 404 and another 410 are about the message: the row fails with a line that names the job, and the next goes out', async t => {
  for (const [status, code] of [[403, 'scope_denied'], [403, 'not_participant'], [404, 'not_found'], [410, 'blob_expired']] as const) {
    const clock = fakeClock(), l = openLedger(':memory:', clock), log = memoryLog(); t.after(() => l.close());
    const calls: string[] = [], rejected: string[] = [];
    const o = createOutbox({ledger: l, clock, log, hub: {async send(req) { calls.push(req.idempotency_key); if (calls.length === 1) throw new HubError(status, code); return response(); }, async receipt() {}}});
    o.onRejected((row, err) => rejected.push(`${row.key} ${err.code}`));
    o.enqueue('send', 'first', request('first'), 'job_one'); o.enqueue('send', 'second', request('second'), 'job_two');
    const stop = new AbortController(), running = o.run(stop.signal); await flush(); stop.abort(); await running;
    assert.deepEqual(calls, ['first', 'second']); assert.deepEqual(rejected, [`first ${code}`]); assert.deepEqual(l.pendingOutbox(10, 0), []);
    assert.deepEqual(log.entries, [{ level: 'warn', msg: 'outbox rejected', meta: { status, code, key: 'first', tag: 'job_one' } }]);
  }
});

/** A hub that answers 429 to the keys in `limits`, once for each entry, and takes everything else. */
function limitingHub(limits: Record<string, HubError[]>) {
  const calls: string[] = [];
  const answer = (key: string) => { calls.push(key); const err = limits[key]?.shift(); if (err) throw err; };
  return { calls, async send(req: SendRequest) { answer(req.idempotency_key); return response(); }, async receipt(req: { delivery_id: string }) { answer(req.delivery_id); } };
}
const inThread = (key: string, thread: string): SendRequest => ({ ...request(key), thread_id: thread });
function admitted(l: ReturnType<typeof openLedger>, deliveryId: string, threadId: string) {
  const d = delivery({ delivery_id: deliveryId });
  l.admit({ deliveryId, cursor: 'e1.1', threadId, messageId: d.message.message_id, sender: d.message.sender, delivery: d, receivedAt: 0 });
}

for (const [name, details, wait] of [['quota for its long text', { field: 'content.text' }, 3_600_000], ['named thread', { thread_id: 'thr_a' }, 5000], ['named recipient', { recipient: 'peer_a' }, 5000]] as const) {
  test(`outbox: a 429 about one post (${name}) holds only its thread, receipts included, in order and across a restart`, async t => {
    const clock = fakeClock(100), l = openLedger(':memory:', clock), log = memoryLog(); t.after(() => l.close());
    admitted(l, 'dly_a', 'thr_a'); admitted(l, 'dly_b', 'thr_b');
    const hub = limitingHub({ a1: [new HubError(429, 'limited', details, wait)] });
    let o = createOutbox({ledger: l, clock, log, hub});
    o.enqueue('send', 'a1', inThread('a1', 'thr_a'), 'job_a'); o.enqueue('receipt', 'ra', {delivery_id: 'dly_a', state: 'processed'}, 'job_a');
    o.enqueue('send', 'b1', inThread('b1', 'thr_b'), 'job_b'); o.enqueue('receipt', 'rb', {delivery_id: 'dly_b', state: 'processed'}, 'ingress');
    o.enqueue('send', 'a2', inThread('a2', 'thr_a'), 'job_a');
    let stop = new AbortController(), running = o.run(stop.signal); await flush();
    assert.deepEqual(hub.calls, ['a1', 'b1', 'dly_b']);
    assert.deepEqual(log.entries, [{ level: 'warn', msg: 'outbox rate limited', meta: { code: 'limited', holds: 'thread', wait_ms: wait, key: 'a1', tag: 'job_a' } }]);
    o.enqueue('send', 'b2', inThread('b2', 'thr_b'), 'job_b'); await flush();
    assert.deepEqual(hub.calls.slice(3), ['b2']);
    stop.abort(); await running;
    o = createOutbox({ledger: l, clock, log, hub}); stop = new AbortController(); running = o.run(stop.signal);
    clock.advance(wait - 1); o.kick(); await flush(); assert.equal(hub.calls.length, 4);
    clock.advance(1); await flush(); assert.deepEqual(hub.calls.slice(4), ['a1', 'dly_a', 'a2']);
    assert.deepEqual(l.pendingOutbox(10, clock.now()), []); stop.abort(); await running;
  });
}

test('outbox: a refused receipt from the ingress names the job of its thread', async t => {
  const clock = fakeClock(), l = openLedger(':memory:', clock), log = memoryLog(); t.after(() => l.close());
  l.createJob(jobRow()); admitted(l, 'dly_one', 'thr_job_one');
  const o = createOutbox({ledger: l, clock, log, hub: {async send() { return response(); }, async receipt() { throw new HubError(403, 'not_recipient'); }}});
  o.enqueue('receipt', 'vl.rc.dly_one.processed', {delivery_id: 'dly_one', state: 'processed'}, 'ingress');
  const stop = new AbortController(), running = o.run(stop.signal); await flush(); stop.abort(); await running;
  assert.deepEqual(log.entries, [{ level: 'warn', msg: 'outbox rejected', meta: { status: 403, code: 'not_recipient', key: 'vl.rc.dly_one.processed', tag: 'ingress', jobId: 'job_one' } }]);
});

test('outbox: a refused post in the operator\'s escalation thread names its job', async t => {
  const clock = fakeClock(), l = openLedger(':memory:', clock), log = memoryLog(); t.after(() => l.close());
  l.createJob(jobRow()); l.setEscalationThread('job_one', 'thr_escalation'); admitted(l, 'dly_op', 'thr_escalation');
  const o = createOutbox({ledger: l, clock, log, hub: {async send() { return response(); }, async receipt() { throw new HubError(403, 'not_recipient'); }}});
  o.enqueue('receipt', 'vl.rc.dly_op.processed', {delivery_id: 'dly_op', state: 'processed'}, 'parent-bridge');
  const stop = new AbortController(), running = o.run(stop.signal); await flush(); stop.abort(); await running;
  assert.equal(log.entries[0].meta!.jobId, 'job_one');
});

test('outbox: a 401 that turns into client_rate_limited and back is one outage in the log', async t => {
  const clock = fakeClock(), l = openLedger(':memory:', clock), log = memoryLog(); t.after(() => l.close());
  const answers = [new HubError(401, 'unauthenticated'), new HubError(429, 'client_rate_limited', { retry_after_seconds: 5 }, 5000), new HubError(401, 'unauthenticated')];
  let calls = 0;
  const o = createOutbox({ledger: l, clock, log, hub: {async send() { calls++; const err = answers.shift(); if (err) throw err; return response(); }, async receipt() {}}});
  o.enqueue('send', 'a1', inThread('a1', 'thr_a'), 'job_a');
  const stop = new AbortController(), running = o.run(stop.signal); await flush();
  for (let n = 0; n < 3; n++) { clock.advance(60_000); await flush(); }
  assert.equal(calls, 4); assert.deepEqual(l.pendingOutbox(10, clock.now()), []);
  assert.deepEqual(log.entries.map(e => e.msg), ['outbox blocked']);
  stop.abort(); await running;
});

test('outbox: the hourly limit on new threads holds posts that open a thread, and no other', async t => {
  const clock = fakeClock(100), l = openLedger(':memory:', clock); t.after(() => l.close());
  const hub = limitingHub({ open1: [new HubError(429, 'rate_limited', { limit: 'threads_per_hour', max: 20, retry_after_seconds: 1800 }, 1_800_000)] });
  const o = createOutbox({ledger: l, clock, log: memoryLog(), hub});
  o.enqueue('send', 'open1', request('open1'), 'job_a'); o.enqueue('send', 'open2', request('open2'), 'job_b'); o.enqueue('send', 'reply', inThread('reply', 'thr_a'), 'job_a');
  const stop = new AbortController(), running = o.run(stop.signal); await flush();
  assert.deepEqual(hub.calls, ['open1', 'reply'], 'the second opener is not tried against a spent limit');
  clock.advance(1_800_000); await flush(); assert.deepEqual(hub.calls.slice(2), ['open1', 'open2']);
  stop.abort(); await running;
});

test('outbox: a limit on the credential holds every post until it ends', async t => {
  const clock = fakeClock(100), l = openLedger(':memory:', clock), log = memoryLog(); t.after(() => l.close());
  admitted(l, 'dly_b', 'thr_b');
  const hub = limitingHub({ a1: [new HubError(429, 'rate_limited', { limit: 'sends_per_min', max: 60, retry_after_seconds: 20 }, 20_000)] });
  const o = createOutbox({ledger: l, clock, log, hub});
  o.enqueue('send', 'a1', inThread('a1', 'thr_a'), 'job_a'); o.enqueue('send', 'b1', inThread('b1', 'thr_b'), 'job_b'); o.enqueue('receipt', 'rb', {delivery_id: 'dly_b', state: 'processed'}, 'job_b');
  const stop = new AbortController(), running = o.run(stop.signal); await flush();
  clock.advance(19_999); o.kick(); await flush(); assert.deepEqual(hub.calls, ['a1']);
  assert.equal(log.entries[0].meta!.holds, 'everything');
  clock.advance(1); await flush(); assert.deepEqual(hub.calls, ['a1', 'a1', 'b1', 'dly_b']);
  stop.abort(); await running;
});

test('outbox: a 429 without Retry-After is asked again after 1, 2, 4 seconds and so on, at most a minute apart', async t => {
  const clock = fakeClock(), l = openLedger(':memory:', clock); t.after(() => l.close());
  const at: number[] = [];
  const o = createOutbox({ledger: l, clock, log: memoryLog(), hub: {async send() { at.push(clock.now()); throw new HubError(429, 'rate_limited'); }, async receipt() {}}});
  o.enqueue('send', 'a1', inThread('a1', 'thr_a'), 'job_a');
  const stop = new AbortController(), running = o.run(stop.signal); await flush();
  while (at.length < 9) { clock.advance(1000); await flush(); }
  assert.deepEqual(at.slice(1).map((n, i) => n - at[i]), [1000, 2000, 4000, 8000, 16_000, 32_000, 60_000, 60_000]);
  stop.abort(); await running;
});

test('outbox: an unreachable hub still holds every thread, so nothing is asked twice at once', async t => {
  const clock = fakeClock(), l = openLedger(':memory:', clock); t.after(() => l.close());
  const calls: string[] = []; let down = true;
  const o = createOutbox({ledger: l, clock, log: memoryLog(), hub: {async send(req) { calls.push(req.idempotency_key); if (down) throw new HubError(503, 'unavailable', {}, 90_000); return response(); }, async receipt() {}}});
  o.enqueue('send', 'a1', inThread('a1', 'thr_a'), 'job_a'); o.enqueue('send', 'b1', inThread('b1', 'thr_b'), 'job_b');
  const stop = new AbortController(), running = o.run(stop.signal); await flush();
  clock.advance(89_999); await flush(); assert.deepEqual(calls, ['a1']);
  down = false; clock.advance(1); await flush(); assert.deepEqual(calls, ['a1', 'a1', 'b1']);
  stop.abort(); await running;
});

/** A launch refused in the thread of another job: its status has no job row in the ledger. */
function strayStatus(l: ReturnType<typeof openLedger>, jobId: string) {
  const key = `vl.js.${jobId}.1`;
  l.enqueue('send', key, { ...inThread(key, 'thr_a'), kind: 'job_status', job_status: { job_id: jobId, sequence: 1, state: 'failed' } }, jobId);
}

test('outbox: a stale_sequence for a job without a ledger row rejects that row with a line that names the job, and the rest goes out, also after a restart', async t => {
  const dir = mkdtempSync(join(tmpdir(), 'vl-stray-')), path = join(dir, 'ledger.db'), clock = fakeClock(), log = memoryLog();
  let l = openLedger(path, clock); t.after(() => { l.close(); rmSync(dir, {recursive: true, force: true}); });
  const calls: string[] = [], rejected: string[] = [];
  const hub = { async send(req: SendRequest) { calls.push(req.idempotency_key); if (req.job_status) throw new HubError(409, 'stale_sequence', {last_sequence: 1}); return response(); }, async receipt() {} };
  for (const jobId of ['job_stray', 'job_again']) {
    strayStatus(l, jobId); l.enqueue('send', `after ${jobId}`, inThread(`after ${jobId}`, 'thr_a'), 'job_a');
    const o = createOutbox({ledger: l, clock, log, hub}), stop = new AbortController();
    o.onRejected((row, err) => rejected.push(`${row.key} ${err.code}`));
    const running = o.run(stop.signal).then(() => undefined, (err: unknown) => err); await flush(); stop.abort();
    assert.equal(await running, undefined, 'the outbox goes on'); assert.deepEqual(l.pendingOutbox(10, clock.now()), []);
    l.close(); l = openLedger(path, clock);
  }
  assert.deepEqual(calls, ['vl.js.job_stray.1', 'after job_stray', 'vl.js.job_again.1', 'after job_again']);
  assert.deepEqual(rejected, ['vl.js.job_stray.1 stale_sequence', 'vl.js.job_again.1 stale_sequence']);
  assert.deepEqual(log.entries.map(e => [e.msg, e.meta!.tag]), [['outbox rejected', 'job_stray'], ['outbox rejected', 'job_again']]);
});

const ONE_DAY = 86_400_000;
for (const status of [429, 503]) {
  test(`outbox: a ${status} with a Retry-After of 30 days is asked again after a day, on a timer that Node can hold`, async t => {
    const clock = fakeClock(100), l = openLedger(':memory:', clock), log = memoryLog(); t.after(() => l.close());
    const delays: number[] = [], timer = clock.timer; clock.timer = (ms, fn) => { delays.push(ms); return timer(ms, fn); };
    const calls: string[] = [];
    const o = createOutbox({ledger: l, clock, log, hub: {async send(req) { calls.push(req.idempotency_key); if (calls.length === 1) throw new HubError(status, 'busy', {}, 30 * ONE_DAY); return response(); }, async receipt() {}}});
    o.enqueue('send', 'a1', inThread('a1', 'thr_a'), 'job_a');
    const stop = new AbortController(), running = o.run(stop.signal); await flush();
    assert.equal(l.pendingOutbox(10, Number.MAX_SAFE_INTEGER)[0].notBefore, 100 + ONE_DAY);
    assert.deepEqual(delays.filter(ms => ms > 2_147_483_647), []);
    assert.equal(log.entries.length, 1); assert.equal(log.entries[0].meta!.tag, 'job_a');
    clock.advance(ONE_DAY - 1); await flush(); assert.equal(calls.length, 1);
    clock.advance(1); await flush(); assert.equal(calls.length, 2); assert.deepEqual(l.pendingOutbox(10, clock.now()), []);
    stop.abort(); await running;
  });
}

for (const [name, refusal, back] of [
  ['a 401, by an hour', new HubError(401, 'unauthenticated'), 3_600_000], ['a 401, by 30 days', new HubError(401, 'unauthenticated'), 30 * ONE_DAY],
  ['a 429 for the credential, by an hour', new HubError(429, 'rate_limited', { limit: 'sends_per_min' }, 30_000), 3_600_000],
  ['a 429 for the credential, by 30 days', new HubError(429, 'rate_limited', { limit: 'sends_per_min' }, 30_000), 30 * ONE_DAY],
  ['a 503, by an hour', new HubError(503, 'unavailable', {}, 90_000), 3_600_000], ['a 503, by 30 days', new HubError(503, 'unavailable', {}, 90_000), 30 * ONE_DAY],
] as const) {
  test(`outbox: a clock set back during the wait after ${name}, does not make the wait longer`, async t => {
    const clock = fakeClock(60 * ONE_DAY), l = openLedger(':memory:', clock); t.after(() => l.close());
    const delays: number[] = [], timer = clock.timer, now = clock.now; let set = 0, broken = true;
    clock.now = () => now() - set; clock.timer = (ms, fn) => { delays.push(ms); return timer(ms, fn); };
    const calls: string[] = [];
    const o = createOutbox({ledger: l, clock, log: memoryLog(), hub: {async send(req) { calls.push(req.idempotency_key); if (broken) throw refusal; return response(); }, async receipt() {}}});
    o.enqueue('send', 'a1', inThread('a1', 'thr_a'), 'job_a'); o.enqueue('send', 'b1', inThread('b1', 'thr_b'), 'job_b');
    const stop = new AbortController(), running = o.run(stop.signal); await flush();
    await pass(clock, 5000); broken = false; set = back; calls.length = 0;
    await pass(clock, 90_000);
    assert.deepEqual(calls, ['a1', 'b1']); assert.deepEqual(l.pendingOutbox(10, Number.MAX_SAFE_INTEGER), []);
    assert.deepEqual(delays.filter(ms => ms > ONE_DAY), []);
    stop.abort(); await running;
  });
}

test('outbox: a clock set back during the wait of one thread, to a time after its post was made, does not make that wait longer', async t => {
  const clock = fakeClock(60 * ONE_DAY), l = openLedger(':memory:', clock), now = clock.now; let set = 0; clock.now = () => now() - set; t.after(() => l.close());
  const hub = limitingHub({ a1: [new HubError(429, 'limited', { thread_id: 'thr_a' }, 30_000)] });
  l.enqueue('send', 'a1', inThread('a1', 'thr_a'), 'job_a'); clock.advance(7_200_000);
  const o = createOutbox({ledger: l, clock, log: memoryLog(), hub}), stop = new AbortController(), running = o.run(stop.signal); await flush();
  assert.deepEqual(hub.calls, ['a1']);
  set = 3_600_000; await pass(clock, 31_000);
  assert.deepEqual(hub.calls, ['a1', 'a1']); assert.deepEqual(l.pendingOutbox(10, Number.MAX_SAFE_INTEGER), []);
  stop.abort(); await running;
});

test('outbox: a wait of more than a day that an earlier version stored does not hold its row', async t => {
  const clock = fakeClock(100), l = openLedger(':memory:', clock); t.after(() => l.close());
  l.deferOutbox(l.enqueue('send', 'a1', inThread('a1', 'thr_a'), 'job_a'), 100 + 30 * ONE_DAY);
  const hub = limitingHub({}), o = createOutbox({ledger: l, clock, log: memoryLog(), hub});
  const stop = new AbortController(), running = o.run(stop.signal); await flush();
  assert.deepEqual(hub.calls, ['a1']); stop.abort(); await running;
});

/** Sends for `ms` of the clock, in steps small enough for every retry. */
async function pass(clock: ReturnType<typeof fakeClock>, ms: number) { for (let at = 0; at < ms; at += 1000) { clock.advance(1000); await flush(); } }

test('outbox: a post that always gets a 500 is logged once with its job, and after five retry cycles holds only its own thread, in order', async t => {
  const clock = fakeClock(100), l = openLedger(':memory:', clock), log = memoryLog(); t.after(() => l.close());
  l.createJob(jobRow('job_b')); admitted(l, 'dly_b', 'thr_job_b');
  const calls: string[] = []; let broken = true, away = false;
  const o = createOutbox({ledger: l, clock, log, hub: {
    async send(req) { calls.push(req.idempotency_key); if (away) throw new HubError(503, 'unavailable'); if (broken && req.idempotency_key === 'a1') throw new HubError(500, 'internal_error'); return response(); },
    async receipt(req) { calls.push(req.delivery_id); if (broken) throw new HubError(500, 'internal_error'); },
  }});
  o.enqueue('send', 'a1', inThread('a1', 'thr_a'), 'job_a'); o.enqueue('send', 'a2', inThread('a2', 'thr_a'), 'job_a');
  o.enqueue('send', 'b1', inThread('b1', 'thr_job_b'), 'job_b'); o.enqueue('receipt', 'rb', {delivery_id: 'dly_b', state: 'processed'}, 'ingress');
  o.enqueue('send', 'c1', inThread('c1', 'thr_c'), 'job_c');
  const stop = new AbortController(), running = o.run(stop.signal); await flush();
  while (!calls.includes('b1') && clock.now() < 3_600_000) await pass(clock, 1000);
  assert.equal(calls.filter(k => k === 'a1').length, 40, 'five cycles of eight attempts hold everything');
  await pass(clock, 600_000);
  assert.deepEqual(calls.filter(k => k !== 'a1' && k !== 'dly_b'), ['b1', 'c1']);
  const asked = calls.filter(k => k === 'a1').length; await pass(clock, 600_000);
  assert.ok(calls.filter(k => k === 'a1').length - asked <= 10, 'asked once a minute');
  assert.deepEqual(log.entries.map(e => [e.msg, e.meta]), [
    ['outbox post not taken yet', { status: 500, code: 'internal_error', key: 'a1', tag: 'job_a' }],
    ['outbox post not taken yet', { status: 500, code: 'internal_error', key: 'rb', tag: 'ingress', jobId: 'job_b' }],
  ]);
  away = true; const start = calls.length; await pass(clock, 600_000); away = false;
  assert.ok(calls.slice(start).filter(k => k === 'a1').length <= 10, 'no more often while the hub is away');
  broken = false; const before = calls.length; await pass(clock, 61_000);
  assert.deepEqual(calls.slice(before).sort(), ['a1', 'a2', 'dly_b']);
  assert.ok(calls.lastIndexOf('a1') < calls.indexOf('a2')); assert.deepEqual(l.pendingOutbox(10, clock.now()), []);
  stop.abort(); await running;
});

for (const [name, refusal] of [['always gets a 500', new HubError(500, 'internal_error')], ['is over the quota for its long text', new HubError(429, 'upload_quota_exceeded', { field: 'content.text' }, 3_600_000)]] as const) {
  test(`outbox: a post that opens a thread and ${name} holds the openers of its own job only`, async t => {
    const clock = fakeClock(100), l = openLedger(':memory:', clock), log = memoryLog(); t.after(() => l.close());
    const calls: string[] = [];
    const o = createOutbox({ledger: l, clock, log, hub: {async send(req) { calls.push(req.idempotency_key); if (req.idempotency_key === 'open a') throw refusal; return response(); }, async receipt() {}}});
    o.enqueue('send', 'open a', request('open a'), 'job_a'); o.enqueue('send', 'next a', request('next a'), 'job_a');
    o.enqueue('send', 'open b', request('open b'), 'job_b'); o.enqueue('send', 'reply a', inThread('reply a', 'thr_a'), 'job_a');
    const stop = new AbortController(), running = o.run(stop.signal); await flush();
    await pass(clock, 1_200_000);
    assert.deepEqual(calls.filter(k => k !== 'open a'), ['open b', 'reply a']);
    assert.equal(log.entries.length, 1); assert.equal(log.entries[0].meta!.tag, 'job_a');
    stop.abort(); await running;
  });
}

test('outbox: openers held by the hourly limit on new threads stay held after a restart until one is asked again', async t => {
  const clock = fakeClock(100), l = openLedger(':memory:', clock); t.after(() => l.close());
  const limit = () => new HubError(429, 'rate_limited', { limit: 'threads_per_hour' }, 1_800_000);
  const hub = limitingHub({ open1: [limit()], open2: [limit()] });
  let o = createOutbox({ledger: l, clock, log: memoryLog(), hub}), stop = new AbortController();
  for (const n of [1, 2, 3]) o.enqueue('send', `open${n}`, request(`open${n}`), `job_${n}`);
  let running = o.run(stop.signal); await flush(); assert.deepEqual(hub.calls, ['open1']);
  stop.abort(); await running;
  o = createOutbox({ledger: l, clock, log: memoryLog(), hub}); stop = new AbortController(); running = o.run(stop.signal); await flush();
  assert.deepEqual(hub.calls, ['open1', 'open2'], 'the new process asks once and learns of the limit');
  clock.advance(1_800_000); await flush();
  assert.deepEqual(hub.calls.slice(2).sort(), ['open1', 'open2', 'open3']); assert.deepEqual(l.pendingOutbox(10, clock.now()), []);
  stop.abort(); await running;
});

test('outbox: a hub that is away (503, no connection) is no fault of the post: it holds every thread for as long as it lasts', async t => {
  for (const status of [503, 0]) {
    const clock = fakeClock(), l = openLedger(':memory:', clock), log = memoryLog(); t.after(() => l.close());
    const calls = new Set<string>();
    const o = createOutbox({ledger: l, clock, log, hub: {async send(req) { calls.add(req.idempotency_key); throw new HubError(status, 'unavailable'); }, async receipt() {}}});
    o.enqueue('send', 'a1', inThread('a1', 'thr_a'), 'job_a'); o.enqueue('send', 'b1', inThread('b1', 'thr_b'), 'job_b');
    const stop = new AbortController(), running = o.run(stop.signal); await flush(); await pass(clock, 1_800_000);
    assert.deepEqual([...calls], ['a1']); assert.equal(log.entries.length, 1);
    stop.abort(); await running;
  }
});
