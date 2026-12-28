import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdtempSync, rmSync, readFileSync } from 'node:fs';
import { DatabaseSync } from 'node:sqlite';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { delivery, fakeClock, memoryLog } from '../../hub-client/testing/fixtures.ts';
import { openLedger } from '../src/ledger.ts';
import type { ApprovalRow, QuestionRow, JobRow } from '../src/ledger.ts';

function jobRow(jobId = 'job_one', patch: Partial<JobRow> = {}) {
  return {
    jobId, threadId: `thr_${jobId}`, launchMessageId: `msg_${jobId}`, requester: 'peer_requester', policyKey: 'prn_owner',
    backend: 't3', preset: 'default', permissionMode: 'ask' as const, project: 'repo', title: 'A job',
    input: { backend: 't3', preset: 'default', project: 'repo', permission_mode: 'ask' as const },
    tag: `vl-${jobId}`, state: 'accepted' as const, sessionRef: null, sessionKind: null, turnCursor: null,
    branch: null, workspace: null, lastActivityAt: 100, parkedAt: null, deadlineAt: 100000, createdAt: 100, ...patch,
  };
}
function disk() {
  const dir = mkdtempSync(join(tmpdir(), 'vl-ledger-'));
  return { path: join(dir, 'ledger.db'), cleanup: () => rmSync(dir, { recursive: true, force: true }) };
}

test('admit dedupes on delivery_id and survives reopen', t => {
  const d = disk();
  const clock = fakeClock(100);
  let ledger = openLedger(d.path, clock); t.after(() => { ledger.close(); d.cleanup(); });
  const row = { deliveryId: 'dly_one', cursor: 'e1.1', threadId: 'thr_one', messageId: 'msg_one', sender: 'peer_one', delivery: delivery(), receivedAt: clock.now() };
  assert.equal(ledger.admit(row), true);
  ledger.setCursor('e1.1'); ledger.close(); ledger = openLedger(d.path, clock);
  assert.equal(ledger.admit(row), false);
  assert.equal(ledger.cursor(), 'e1.1');
  assert.deepEqual(ledger.queued(1), [{ ...row, state: 'queued', note: null }]);
  ledger.finishIngress(row.deliveryId, 'done', 'processed');
  assert.deepEqual(ledger.queued(1), []);
});

test('createJob is unique on job_id; jobByThread and jobByEscalationThread find it', t => {
  const l = openLedger(':memory:', fakeClock(100)); t.after(() => l.close());
  assert.equal(l.createJob(jobRow()), true);
  assert.equal(l.createJob(jobRow()), false);
  l.setEscalationThread('job_one', 'thr_operator');
  assert.equal(l.escalationThread('job_one'), 'thr_operator');
  assert.deepEqual(l.jobByThread('thr_job_one'), l.job('job_one'));
  assert.deepEqual(l.jobByEscalationThread('thr_operator'), l.job('job_one'));
  assert.equal(l.jobByThread('absent'), undefined);
  assert.equal(l.jobByEscalationThread('absent'), undefined);
});

test('counts: parked jobs count toward open, not unparked; byKey aggregates a principal key', t => {
  const l = openLedger(':memory:', fakeClock(100)); t.after(() => l.close());
  l.createJob(jobRow('a', { sessionKind: 'parked' })); l.createJob(jobRow('b', { sessionKind: 'idle' }));
  l.createJob(jobRow('c', { policyKey: 'peer_other' })); l.createJob(jobRow('d', { state: 'ended' }));
  assert.deepEqual(l.counts(), { unparked: 2, open: 3, byKey: { prn_owner: { unparked: 1, open: 2 }, peer_other: { unparked: 1, open: 1 } } });
  assert.equal(l.jobsByRequester('peer_requester').length, 4);
  assert.equal(l.allJobRefs().length, 4);
});

test('recordTurn is once per (job, turn); nextCounter increments per (job, purpose)', t => {
  const l = openLedger(':memory:', fakeClock()); t.after(() => l.close());
  assert.equal(l.recordTurn('a', 'turn1', 'done'), true); assert.equal(l.recordTurn('a', 'turn1', 'done'), false);
  assert.equal(l.recordTurn('b', 'turn1', 'done'), true); assert.equal(l.recordTurn('a', 'turn2', 'done'), true);
  l.tx(() => {
    assert.equal(l.nextCounter('a', 'note'), 1); assert.equal(l.nextCounter('a', 'note'), 2);
    assert.equal(l.nextCounter('a', 'other'), 1); assert.equal(l.nextCounter('b', 'note'), 1);
  });
});

test('tx rolls back on throw; nested tx is a savepoint', t => {
  const l = openLedger(':memory:', fakeClock()); t.after(() => l.close());
  assert.throws(() => l.tx(() => { l.createJob(jobRow()); l.setCursor('e1.1'); throw new Error('rollback'); }), /rollback/);
  assert.equal(l.job('job_one'), undefined); assert.equal(l.cursor(), null);
  l.tx(() => {
    l.createJob(jobRow());
    assert.throws(() => l.tx(() => { l.setCursor('bad'); l.nextStatusSeq('job_one'); throw new Error('inner'); }), /inner/);
    assert.equal(l.cursor(), null); assert.equal(l.job('job_one')?.statusSeq, 0); l.setCursor('good');
  });
  assert.equal(l.cursor(), 'good'); assert.ok(l.job('job_one'));
  assert.throws(() => l.tx(() => { l.tx(() => l.setCursor('nested')); throw new Error('outer'); }), /outer/);
  assert.equal(l.cursor(), 'good');
});

test('enqueue is idempotent on key', t => {
  const l = openLedger(':memory:', fakeClock(100)); t.after(() => l.close());
  const payload = { delivery_id: 'dly_one', state: 'processed' as const };
  const id = l.enqueue('receipt', 'vl.rc.one.processed', payload, 'receipt');
  assert.equal(l.enqueue('receipt', 'vl.rc.one.processed', { ...payload, note: 'changed' }, 'changed'), id);
  assert.equal(l.pendingOutbox(10, 100).length, 1);
  assert.deepEqual(l.pendingOutbox(10, 100)[0].payload, payload);
  l.markOutbox(id, 'sent'); assert.equal(l.enqueue('receipt', 'vl.rc.one.processed', payload, 'receipt'), id);
  assert.deepEqual(l.pendingOutbox(10, 100), []);
});

test('inputs, approvals, questions, references, counters, rate history and namespaced kv survive reopen', t => {
  const d = disk(); const clock = fakeClock(100);
  let l = openLedger(d.path, clock); t.after(() => { l.close(); d.cleanup(); }); l.createJob(jobRow());
  const ref = {backend: 't3', host: 'host', id: 'session', extra: {tag: 'vl-job_one'}};
  l.updateJob('job_one', {sessionRef: ref, reattachPending: true, workspace: '/workspace', turnCursor: 'turn-cursor'});
  const input = {deliveryId: 'dly_input', jobId: 'job_one', messageId: 'msg_input', sender: 'peer_one', text: 'queued text', priority: 'wake_idle' as const, createdAt: 100};
  assert.equal(l.addInput(input), true); assert.equal(l.addInput(input), false);
  l.markInputs(['dly_input'], {state: 'sending', mode: 'queue', batchId: '0123456789abcdef01234567', turnSeq: 7});
  const approval: ApprovalRow = {
    approvalId: 'apr_one', jobId: 'job_one', route: 'requester', requestMessageId: null, threadId: null,
    addressee: 'peer_one', backendRequestId: 'backend_request', options: [{label: 'Deny', optionId: 'deny', grants: 'deny'}],
    defaultOnExpiry: 'deny', permission: JSON.parse(readFileSync(new URL('./fixtures/permission/valid/exec.json', import.meta.url), 'utf8')),
    state: 'open', decidedBy: null, decidedVia: null, decision: null, escalatedTo: null, createdAt: 100, expiresAt: 1000, decidedAt: null,
  };
  const question: QuestionRow = {questionId: 'q_one', jobId: 'job_one', messageId: null, blocking: true,
    questions: [{id: 'q1', text: 'Which?', allowOther: true, secret: false}], state: 'open', answeredBy: null, createdAt: 100, expiresAt: 1000};
  l.putApproval(approval); l.updateApproval('apr_one', {requestMessageId: 'msg_approval', threadId: 'thr_approval'});
  l.putQuestion(question); l.updateQuestion('q_one', {messageId: 'msg_question'});
  l.setEscalationThread('job_one', 'thr_escalation');
  l.noteLaunch('prn_owner', 99); l.noteLaunch('prn_owner', 100); l.noteLaunch('other', 100);
  l.kv('one').set('a_%', 'literal'); l.kv('one').set('abc', 'other'); l.kv('unicode').set('😀one', 'unicode'); l.kv('two').set('a_%', 'separate');
  l.tx(() => { assert.equal(l.nextStatusSeq('job_one'), 1); assert.equal(l.nextCounter('job_one', 'note'), 1); l.recordTurn('job_one', 'turn_one', 'completed'); });
  l.close(); l = openLedger(d.path, clock);
  assert.deepEqual(l.job('job_one')?.sessionRef, ref); assert.equal(l.job('job_one')?.reattachPending, true);
  assert.equal(l.job('job_one')?.turnCursor, 'turn-cursor'); assert.equal(l.jobByEscalationThread('thr_escalation')?.jobId, 'job_one');
  assert.deepEqual(l.allJobRefs(), [{jobId: 'job_one', backend: 't3', ref, tag: 'vl-job_one', state: 'accepted', endedAt: null, workspace: '/workspace'}]);
  assert.deepEqual(l.inputs('job_one', ['sending']), [{...input, state: 'sending', mode: 'queue', batchId: '0123456789abcdef01234567', turnSeq: 7}]);
  assert.deepEqual(l.inputs('other', ['sending']), []); assert.deepEqual(l.inputs('job_one', []), []);
  assert.deepEqual(l.approvalByRequestMessage('msg_approval'), {...approval, requestMessageId: 'msg_approval', threadId: 'thr_approval'});
  assert.deepEqual(l.openApprovals('job_one'), [l.approval('apr_one')]); assert.equal(l.openApprovals().length, 1); assert.deepEqual(l.openApprovals('other'), []);
  assert.deepEqual(l.questionByMessage('msg_question'), {...question, messageId: 'msg_question'});
  assert.deepEqual(l.openQuestions('job_one'), [l.question('q_one')]); assert.equal(l.openQuestions().length, 1); assert.deepEqual(l.openQuestions('other'), []);
  l.updateApproval('apr_one', {state: 'decided', decision: 'deny', decidedBy: 'peer_one', decidedAt: 200});
  l.updateQuestion('q_one', {state: 'answered', answeredBy: 'peer_one'});
  assert.deepEqual(l.openApprovals(), []); assert.deepEqual(l.openQuestions(), []);
  assert.equal(l.launchesSince('prn_owner', 100), 1); assert.equal(l.launchesSince('prn_owner', 99), 2);
  assert.equal(l.launchesSince('other', 100), 1); assert.equal(l.launchesSince('other', 101), 0);
  assert.equal(l.kv('one').get('a_%'), 'literal'); assert.equal(l.kv('two').get('a_%'), 'separate');
  assert.deepEqual(l.kv('one').keys('a_%'), ['a_%']); l.kv('one').delete('abc'); assert.deepEqual(l.kv('one').keys(), ['a_%']);
  assert.deepEqual(l.kv('unicode').keys('😀'), ['😀one']);
  assert.equal(l.kv('one').get('abc'), undefined); assert.equal(l.nextStatusSeq('job_one'), 2); assert.equal(l.nextCounter('job_one', 'note'), 2);
  assert.equal(l.recordTurn('job_one', 'turn_one', 'completed'), false);
  clock.advance(25); l.updateJob('job_one', {state: 'running'}); assert.equal(l.job('job_one')?.updatedAt, 125);
});

test('turn dedupe, counters and outbox roll back together', t => {
  const l = openLedger(':memory:', fakeClock()); t.after(() => l.close()); l.createJob(jobRow());
  assert.throws(() => l.tx(() => {
    l.recordTurn('job_one', 'turn_one', 'completed'); l.nextCounter('job_one', 'note'); l.nextStatusSeq('job_one');
    l.enqueue('receipt', 'receipt', {delivery_id: 'dly_one', state: 'processed'}, 'receipt');
    throw new Error('rollback');
  }), /rollback/);
  assert.equal(l.recordTurn('job_one', 'turn_one', 'completed'), true); assert.equal(l.nextCounter('job_one', 'note'), 1);
  assert.equal(l.nextStatusSeq('job_one'), 1); assert.deepEqual(l.pendingOutbox(10, 0), []);
});

const INDEXES = ['ingress_kind', 'ingress_state', 'inputs_job_state', 'outbox_pending'];
/** The query plan of each statement that fn prepares. */
function plans(path: string, fn: () => unknown): string[] {
  const seen: string[] = [], prepare = DatabaseSync.prototype.prepare;
  DatabaseSync.prototype.prepare = function (sql, ...rest) { seen.push(sql); return prepare.call(this, sql, ...rest); };
  try { fn(); } finally { DatabaseSync.prototype.prepare = prepare; }
  const db = new DatabaseSync(path);
  try { return seen.map(sql => db.prepare(`EXPLAIN QUERY PLAN ${sql}`).all().map(r => r.detail).join('; ')); } finally { db.close(); }
}
test('the lookups of queued deliveries, inputs, posts and keys by prefix never read a whole table', t => {
  const d = disk(), l = openLedger(d.path, fakeClock(100)); t.after(() => { l.close(); d.cleanup(); });
  const plan = (fn: () => unknown) => { const all = plans(d.path, fn); assert.equal(all.length, 1); return all[0]; };
  assert.match(plan(() => l.queued(50)), /^SEARCH ingress USING INDEX ingress_state \(<expr>=\?\)$/);
  assert.match(plan(() => l.queuedStatuses('thr_one')), /^SEARCH ingress USING INDEX ingress_kind \(<expr>=\? AND <expr>=\? AND <expr>=\?\)$/);
  assert.match(plan(() => l.inputs('job_one', ['buffered', 'sent'])), /^SEARCH inputs USING INDEX inputs_job_state \(<expr>=\? AND <expr>=\?\)/);
  assert.match(plan(() => l.pendingOutbox(1, 100)), /^SCAN outbox USING INDEX outbox_pending$/);
  assert.match(plan(() => l.kv('daemon').keys('retire:')), /^SEARCH kv USING COVERING INDEX \S+ \(ns=\? AND key>\? AND key<\?\)$/);
});

test('queuedStatuses gives the queued job_status messages of one thread, however long the queue is', t => {
  const l = openLedger(':memory:', fakeClock(100)); t.after(() => l.close());
  const admit = (id: string, thread: string, kind: string) => { const d = delivery(); Object.assign(d.message, { kind, thread_id: thread }); l.admit({ deliveryId: id, cursor: id, threadId: thread, messageId: `msg_${id}`, sender: 'peer_one', delivery: d, receivedAt: 100 }); };
  for (let i = 0; i < 600; i++) admit(`dly_text${i}`, 'thr_one', 'message');
  admit('dly_other', 'thr_two', 'job_status'); admit('dly_done', 'thr_one', 'job_status'); l.finishIngress('dly_done', 'done'); admit('dly_b', 'thr_one', 'job_status'); admit('dly_a', 'thr_one', 'job_status');
  assert.deepEqual(l.queuedStatuses('thr_one').map(r => r.deliveryId), ['dly_b', 'dly_a']); assert.deepEqual(l.queuedStatuses('thr_none'), []);
});
test('a ledger from before the indexes gets them when it is opened, keeps its rows and its schema version', t => {
  const d = disk(), clock = fakeClock(100); t.after(d.cleanup);
  const row = { deliveryId: 'dly_one', cursor: 'e1.1', threadId: 'thr_one', messageId: 'msg_one', sender: 'peer_one', delivery: delivery(), receivedAt: 100 };
  let l = openLedger(d.path, clock); l.admit(row); l.close();
  const raw = <T>(fn: (db: DatabaseSync) => T): T => { const db = new DatabaseSync(d.path); try { return fn(db); } finally { db.close(); } };
  const names = () => raw(db => db.prepare("SELECT name FROM sqlite_master WHERE type = 'index' AND sql IS NOT NULL").all().map(r => r.name as string));
  raw(db => { for (const name of INDEXES) db.exec(`DROP INDEX IF EXISTS ${name}`); });
  l = openLedger(d.path, clock); assert.deepEqual(l.queued(10).map(r => r.deliveryId), ['dly_one']); l.close();
  assert.deepEqual(INDEXES.filter(name => !names().includes(name)), []);
  assert.equal(raw(db => db.prepare('PRAGMA user_version').get()!.user_version), 1, 'an older build still opens it');
  // With the indexes there, opening writes nothing, so it does not wait for the writer.
  raw(db => { db.exec('BEGIN IMMEDIATE'); openLedger(d.path, clock).close(); db.exec('ROLLBACK'); });
});

for (const [why, before] of [
  ['another process is writing', 'PRAGMA busy_timeout = 50'], ['the disk is full', 'PRAGMA max_page_count = 1'],
] as const) test(`a ledger from before the indexes opens without them when ${why}, says so once, and gets them the next time`, t => {
  const d = disk(), clock = fakeClock(100), log = memoryLog();
  const row = { deliveryId: 'dly_one', cursor: 'e1.1', threadId: 'thr_one', messageId: 'msg_one', sender: 'peer_one', delivery: delivery(), receivedAt: 100 };
  let l = openLedger(d.path, clock); l.admit(row); l.close();
  const other = new DatabaseSync(d.path), indexes = () => other.prepare("SELECT name FROM sqlite_master WHERE type = 'index'").all().filter(r => INDEXES.includes(r.name as string)).length;
  t.after(() => { other.close(); d.cleanup(); }); // In one hook: they run in the order they were added, and Windows removes no open file.
  for (const name of INDEXES) other.exec(`DROP INDEX ${name}`);
  other.exec('VACUUM'); // Otherwise the new ones take the pages of the old ones, and need no space.
  // SQLite itself gives the error, on the connection of the ledger.
  const exec = DatabaseSync.prototype.exec, busy = /busy/.test(before);
  DatabaseSync.prototype.exec = function (sql) { if (/CREATE INDEX IF/.test(sql)) exec.call(this, before); exec.call(this, sql); };
  if (busy) exec.call(other, 'BEGIN IMMEDIATE');
  try { l = openLedger(d.path, clock, log); } finally { DatabaseSync.prototype.exec = exec; if (busy) other.exec('ROLLBACK'); }
  assert.deepEqual(l.queued(10).map(r => r.deliveryId), ['dly_one']); assert.deepEqual(l.kv('a').keys(), []); l.close();
  assert.equal(indexes(), 0);
  assert.deepEqual(log.entries, [{ level: 'warn', msg: 'ledger opened without its indexes, so its lookups are slower; the next start makes them', meta: { reason: busy ? 'busy' : 'disk full' } }]);
  l = openLedger(d.path, clock, log); l.close(); assert.equal(indexes(), INDEXES.length); assert.equal(log.entries.length, 1);
});

test('a ledger that holds deliveries which SQLite cannot read opens without them, keeps them, and tells their senders once', t => {
  const d = disk(), clock = fakeClock(100), log = memoryLog(); let l = openLedger(d.path, clock); t.after(() => { l.close(); d.cleanup(); });
  const row = (id: string, state = 'queued') => JSON.stringify({ deliveryId: id, cursor: 'e1.1', threadId: 'thr_one', messageId: `msg_${id}`, sender: 'peer_one', delivery: delivery(), receivedAt: 100, state, note: null });
  const deep = (id: string, levels: number, state?: string) => row(id, state).replace(/}$/, `,"x":${'['.repeat(levels - 1)}${']'.repeat(levels - 1)}}`);
  const before: Record<string, string> = { dly_fine: row('dly_fine'), dly_deep: deep('dly_deep', 1001), dly_edge: deep('dly_edge', 1000), dly_deeper: deep('dly_deeper', 100_000), dly_done: deep('dly_done', 1001, 'done'), dly_torn: '{"state":' };
  l.close(); const db = new DatabaseSync(d.path); db.exec('DROP INDEX ingress_kind; DROP INDEX ingress_state');
  for (const [id, data] of Object.entries(before)) db.prepare('INSERT INTO ingress VALUES (?, ?)').run(id, data);
  db.close(); l = openLedger(d.path, clock, log);
  assert.deepEqual(l.queued(10).map(r => r.deliveryId), ['dly_fine', 'dly_edge']);
  const out = ['dly_deep', 'dly_deeper', 'dly_done', 'dly_torn'], kept = l.kv('ingress:unreadable');
  assert.deepEqual(kept.keys(), out); for (const id of out) assert.ok(kept.get(id) === before[id]);
  assert.deepEqual(l.pendingOutbox(10, 100).map(r => [r.kind, r.key, r.payload]), [['dly_deep', 'nested too deep'], ['dly_deeper', 'nested too deep'], ['dly_torn', 'not readable']]
    .map(([id, note]) => ['receipt', `vl.rc.${id}.failed`, { delivery_id: id, state: 'failed', note }]));
  assert.deepEqual(log.entries.map(e => [e.level, e.meta]), out.map(deliveryId => ['warn', { deliveryId }]));
  l.close(); const again = new DatabaseSync(d.path); assert.equal(again.prepare('PRAGMA user_version').get()!.user_version, 1);
  assert.equal(again.prepare("SELECT count(*) AS n FROM sqlite_master WHERE name = 'ingress_state'").get()!.n, 1); again.close();
  l = openLedger(d.path, clock, log); assert.equal(l.pendingOutbox(10, 100).length, 3); assert.equal(log.entries.length, 4);
});

test('a ledger that could not set an unreadable delivery aside when it was opened does it at a look at the queue, once a minute at most', t => {
  const d = disk(), clock = fakeClock(100), log = memoryLog(); openLedger(d.path, clock).close(); const db = new DatabaseSync(d.path), looks: number[] = [];
  db.exec("DROP INDEX ingress_kind; DROP INDEX ingress_state; INSERT INTO ingress VALUES ('dly_torn', '{\"state\":')");
  const row = { deliveryId: 'dly_fine', cursor: 'e1.1', threadId: 'thr_one', messageId: 'msg_one', sender: 'peer_one', delivery: delivery(), receivedAt: 100 };
  // The disk is full, or another process writes, as SQLite says it: at the opening and at the next look.
  const exec = DatabaseSync.prototype.exec, prepare = DatabaseSync.prototype.prepare; let away = true;
  DatabaseSync.prototype.exec = function (sql) { if (away && /^BEGIN IMMEDIATE$/.test(sql) && this !== db) throw Object.assign(new Error('database is locked'), { errcode: 5 }); exec.call(this, sql); };
  DatabaseSync.prototype.prepare = function (sql, ...rest) { if (/NOT json_valid/.test(sql) && !/LIMIT/.test(sql)) looks.push(clock.now()); return prepare.call(this, sql, ...rest); };
  t.after(() => { DatabaseSync.prototype.exec = exec; DatabaseSync.prototype.prepare = prepare; l.close(); db.close(); d.cleanup(); });
  const l = openLedger(d.path, clock, log); assert.deepEqual(log.entries.map(e => e.meta), [{ reason: 'busy' }]);
  assert.throws(() => l.queued(10), /malformed JSON/); away = false; looks.length = 0; l.admit(row);
  clock.advance(59_999); assert.throws(() => l.queued(10), /malformed JSON/); assert.deepEqual(looks, []);
  clock.advance(1); assert.deepEqual(l.queued(10).map(r => r.deliveryId), ['dly_fine']); assert.equal(looks.length, 1);
  assert.deepEqual(l.kv('ingress:unreadable').keys(), ['dly_torn']); assert.deepEqual(log.entries.slice(1).map(e => e.meta), [{ deliveryId: 'dly_torn' }]);
  assert.deepEqual(l.pendingOutbox(10, clock.now()).map(r => r.key), ['vl.rc.dly_torn.failed']);
});

test('a delivery that SQLite cannot read stays where it is when it cannot be moved whole', t => {
  const d = disk(), clock = fakeClock(100); openLedger(d.path, clock).close(); t.after(d.cleanup);
  const db = new DatabaseSync(d.path), count = (table: string) => Number(db.prepare(`SELECT count(*) AS n FROM ${table}`).get()!.n);
  db.exec("DROP INDEX ingress_kind; DROP INDEX ingress_state; INSERT INTO ingress VALUES ('dly_one', '{'); CREATE TRIGGER no_receipt BEFORE INSERT ON outbox BEGIN SELECT RAISE(ABORT, 'refused'); END");
  try { assert.throws(() => openLedger(d.path, clock), /refused/); assert.deepEqual([count('ingress'), count('kv'), count('outbox')], [1, 0, 0]);
    db.exec('DROP TRIGGER no_receipt'); openLedger(d.path, clock).close(); assert.deepEqual([count('ingress'), count('kv'), count('outbox')], [0, 1, 1]); } finally { db.close(); }
});

test('any other error while the indexes are made still stops the opening', t => {
  const d = disk(), log = memoryLog(); t.after(d.cleanup); openLedger(d.path, fakeClock()).close();
  const db = new DatabaseSync(d.path); db.exec("DROP INDEX inputs_job_state; INSERT INTO inputs VALUES ('dly_one', 'not json')"); db.close();
  assert.throws(() => openLedger(d.path, fakeClock(), log), /malformed JSON/); assert.deepEqual(log.entries, []);
});

test('keys finds each key with the prefix and no other, in order, whatever the prefix ends with', t => {
  const l = openLedger(':memory:', fakeClock()), kv = l.kv('a'); t.after(() => l.close());
  const all = ['a', 'a:', 'a:1', 'a:\u{10ffff}z', 'a;', 'aé1', 'aê', 'a\ud7ff1', 'a\uffff1', 'a\u{1f600}1', 'a\u{1f601}', 'b'];
  for (const key of all) { kv.set(key, '1'); l.kv('b').set(`${key}+`, '1'); }
  const sorted = [...all].sort((x, y) => Buffer.compare(Buffer.from(x), Buffer.from(y)));
  assert.deepEqual(kv.keys(), sorted); assert.deepEqual(kv.keys(''), sorted);
  for (const prefix of ['a', 'a:', 'aé', 'a\ud7ff', 'a\uffff', 'a\u{1f600}', 'a:\u{10ffff}', 'c']) assert.deepEqual(kv.keys(prefix), sorted.filter(k => k.startsWith(prefix)), JSON.stringify(prefix));
});
