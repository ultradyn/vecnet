import test from 'node:test';
import type { TestContext } from 'node:test';
import assert from 'node:assert/strict';
import { fakeClock, memoryLog } from '../../hub-client/testing/fixtures.ts';
import type { Delivery, ReceiptBody, SendRequest } from '../../hub-client/src/wire.ts';
import type { Backend, SessionHandle, SessionState, TurnEvent } from '../src/backend.ts';
import { createDispatcher } from '../src/dispatch.ts';
import type { DispatchDeps } from '../src/dispatch.ts';
import { createJobReporter } from '../src/jobs.ts';
import type { LaunchDeps } from '../src/launch.ts';
import { openLedger } from '../src/ledger.ts';
import type { Ledger } from '../src/ledger.ts';
import { createOutbox } from '../src/outbox.ts';
import { reattachAll } from '../src/reattach.ts';
import { createLane } from '../src/session.ts';
import type { SessionLane } from '../src/session.ts';
import { createUploadGate } from '../src/uploads.ts';
import { gateWrites, REQUESTER, T0, testConfig } from './daemon-harness.ts';
import { threadDelivery } from './fixtures.ts';

/* A cancel against every other end of a job, with a fault at each write of the ledger behind it. The lane, the dispatcher,
 * the reattach and the ledger are the launcher's own; the backend, the remote and the idle clock are stand-ins. */
const TRIGGERS = ['settle', 'idle clock', 'deadline', 'last call', 'summary'] as const;
const CANCELS = ['queued', 'in flight'] as const, POINTS = ['before the end begins', 'with the summary', 'while the session ends', 'before the push', 'behind the push'] as const;
// Twice: the write that failed fails again when it is tried again. And the cancel: the ledger does not take that either.
const FAULTS = ['one write fails', 'two writes fail', 'a write fails twice', 'one write and the cancel fail', 'a write fails twice, and the cancel', 'crash'] as const;
const PUSHES = [false, true, 'refused'] as const; // Of the branch, and one that the remote refuses.
interface Case { trigger: typeof TRIGGERS[number]; push: typeof PUSHES[number]; cancel: typeof CANCELS[number]; at: typeof POINTS[number]; fault: typeof FAULTS[number]; nth: number;
  /** It begins with a turn that has ended behind a message whose answer was lost. `then a turn`: the backend had that message, and its turn has ended too. */
  held?: 'alone' | 'then a turn' }

const JOB = 'job_01JD3Q5H2A4C6E8G0J2M4N6P8R', THREAD = 'thr_01JD3Q5H2A4C6E8G0J2M4N6P8R', BRANCH = `launch/${JOB}`;
const turns = async (n = 6) => { for (let i = 0; i < n; i++) await new Promise<void>(resolve => setImmediate(resolve)); };

/** One run. `reached`: the job made so many writes. */
async function run(c: Case): Promise<{ reached: boolean; problems: string[] }> {
  const clock = fakeClock(T0), log = memoryLog(), base = openLedger(':memory:', clock), problems: string[] = [];
  const cfg = testConfig(), ref = { backend: 'fake', host: 'test-host', id: 'one', extra: { tag: `vl-${JOB}` } };
  base.createJob({ jobId: JOB, threadId: THREAD, launchMessageId: 'msg_launch', requester: REQUESTER, policyKey: 'default', backend: 'fake', preset: 'test', permissionMode: 'ask', project: 'repo', title: 'job', instructions: 'go',
    input: { backend: 'fake', project: 'repo', preset: 'test', permission_mode: 'ask', deliver: { push_branch: c.push !== false }, idle: { wrapup_turn: c.trigger === 'summary' } }, tag: `vl-${JOB}`, state: 'running', sessionRef: ref, sessionKind: 'idle',
    turnCursor: '1', branch: BRANCH, workspace: '/repo', lastActivityAt: T0, parkedAt: null, deadlineAt: T0 + 3_600_000, createdAt: T0 });
  const finished = (turnId: string, finalText: string, consumed: string[] = []): TurnEvent => ({ type: 'turn_finished', turnId, at: '', outcome: 'completed', finalText, consumed });
  // What outlives the launcher: the session and the remote.
  const events: TurnEvent[] = [finished('first', 'the first result')], wakes = new Set<() => void>(); let kind: SessionState['kind'] = 'idle', pushed = false, summarySent = false;
  base.recordTurn(JOB, 'first', 'completed'); base.updateJob(JOB, { turns: 1 });
  const publish = (event: TurnEvent) => { events.push(event); for (const wake of [...wakes]) wake(); };

  // The process: a crash ends what it does, at once and for good.
  interface Life { dead: boolean; stop: AbortController; ledger: Ledger; lanes: Map<string, SessionLane>; kick(): void }
  let life!: Life, seen = 0, armed = false, cancelled = false, endedBefore = false, hung = false, lost = false, taken = false, owed = false;
  const never = () => new Promise<never>(() => {});
  const guard = <T extends object>(own: Life, target: T): T => new Proxy(target, { get(from, key) {
    const value = Reflect.get(from, key) as unknown;
    return typeof value !== 'function' ? value : (...args: unknown[]) => { if (own.dead) throw new Error('dead'); const r = value.apply(from, args) as unknown; return key === 'kv' ? guard(own, r as object) : r; };
  } });
  const deliveryOf = (id: string, what: 'settle' | 'cancel'): Delivery => {
    const d = threadDelivery(THREAD, REQUESTER, what, 'wake', { delivery_id: id });
    if (what === 'settle') d.message.metadata = { 'launch.control': 'settle' };
    else Object.assign(d.message, { kind: 'job_status', job_status: { job_id: JOB, sequence: 1, state: 'cancelled' } });
    return d;
  };
  const admit = (d: Delivery) => { const was = armed; armed = false; base.admit({ deliveryId: d.delivery_id, cursor: d.delivery_id, threadId: THREAD, messageId: d.message.message_id, sender: REQUESTER, delivery: d, receivedAt: clock.now() }); armed = was; };
  const cancelComes = (at?: Case['at']) => {
    if (cancelled || at !== undefined && at !== c.at) return;
    cancelled = true; endedBefore = base.job(JOB)!.state === 'ended'; admit(deliveryOf('dly_cancel', 'cancel')); if (c.cancel === 'in flight') life.kick();
  };
  const handleFor = (own: Life): SessionHandle => ({
    ref, state: () => ({ kind, turnId: summarySent ? 'summary' : undefined, since: '', reason: 'settled', resumable: false }) as unknown as SessionState,
    async send(input) {
      if (own.dead) return never(); if (input.items[0].deliveryId === 'dly_task') { if (!lost) { lost = true; throw new Error('no answer'); } taken = true; return { mode: 'start', ...(c.held === 'then a turn' ? { turnId: 'third' } : {}) }; }
      summarySent = true; kind = 'turn_running'; return { mode: 'start', turnId: 'summary' };
    },
    async *turns(after, signal) {
      for (let i = Number(after?.value ?? 0); !signal?.aborted && !own.dead;) {
        if (i < events.length) { yield { cursor: { value: String(i + 1) }, event: events[i++] }; continue; }
        await new Promise<void>(resolve => { const wake = () => { wakes.delete(wake); resolve(); }; wakes.add(wake); signal?.addEventListener('abort', wake, { once: true }); if (signal?.aborted) wake(); });
      }
    },
    async interrupt() { if (own.dead) return never(); if (kind === 'turn_running') kind = 'idle'; },
    async activity() { if (own.dead) return never(); return { turnRunning: kind === 'turn_running', openApprovals: 0, queuedInputs: 0, backgroundTasks: { known: 0, observable: true }, lastActivityAt: '' }; },
    async settle() {
      if (own.dead) return never(); cancelComes('while the session ends'); await turns(1); if (own.dead) return never();
      if (c.trigger === 'last call' && !hung) { hung = true; return never(); }
      kind = 'ended'; return { branch: BRANCH, headSha: 'a'.repeat(40), workspaceKept: true };
    },
  });
  /** As deliver() of the daemon does it, with `pushed` for the remote. */
  const deliver = (own: Life): Parameters<typeof createLane>[1]['deliver'] => async (_job, _result, opts) => {
    if (opts?.checkRemote) { await turns(1); if (own.dead) return never(); if (pushed) return { pushed: true, started: true }; if (opts.checkOnly) return { pushed: false }; }
    cancelComes('before the push'); await turns(1); if (own.dead) return never();
    if (opts?.signal?.aborted || base.queued(9).some(r => r.deliveryId === 'dly_cancel') || base.kv(`lane:${JOB}`).get('cancel') !== undefined) return { pushed: false };
    pushed = c.push === true; cancelComes('behind the push'); await turns(1); if (own.dead) return never(); return { pushed, started: true };
  };
  async function start(): Promise<void> {
    const own = { dead: false, stop: new AbortController(), lanes: new Map() } as unknown as Life; life = own; own.ledger = guard(own, base);
    const { ledger, lanes } = own, outbox = createOutbox({ ledger, clock, log, hub: { async send() { return never(); }, async receipt() {} } }), jobs = createJobReporter({ ledger, outbox }), uploads = createUploadGate();
    const dir = { name: () => 'requester', isOperator: () => false, operatorPeerId: () => undefined, loaded: () => true };
    const caps = { steer: true, queue: 'launcher', interrupt: true, approvals: 'none', questions: 'text-only', resume: 'transcript', backgroundTasks: 'observable', attachments: false, workspace: 'backend-worktree', branchName: 'settable', permissionModes: ['ask'], presets: [] } as const;
    const laneFor = (id: string) => {
      const job = ledger.job(id); if (own.dead || lanes.has(id) || !job || job.state === 'ended') return lanes.get(id);
      const lane = createLane(job, { ledger, outbox, jobs, dir: dir as never, hub: { fetchBlob: never, putBlob: never }, uploads, clock, log, self: 'peer_self', caps, stopping: own.stop.signal, deliver: deliver(own), onActivity() {},
        onEnded() { lanes.delete(id); void lane.stop().catch(() => {}); } });
      lanes.set(id, lane); return lane;
    };
    const dispatcher = createDispatcher({ ledger, outbox, jobs, dir, cfg, clock, log, host: 'test-host', self: 'peer_self', bridge: { async handleApprovalResponse() { return 'ignored'; }, async handleThreadReply() { return 'ignored'; }, cancelQueued() {} },
      backends: () => new Map(), lane: laneFor, accepted() {} } as unknown as DispatchDeps);
    own.kick = () => dispatcher.kick();
    const backend = { id: 'fake', async reattach() { return kind === 'ended' ? { found: 'none' } : { found: 'live', handle: handleFor(own) }; }, async findByTag() { return null; } } as unknown as Backend;
    laneFor(JOB); // Before the backend answers, as in the daemon.
    const deps: LaunchDeps = { ledger, jobs, clock, log, cfg, host: 'test-host', backends: new Map([['fake', backend]]), hooks: () => ({}) as never, projects: () => ({ alias: 'repo', repoRoot: '/repo', baseRef: 'master' }) };
    for (const r of await reattachAll(deps)) if ('handle' in r) laneFor(JOB)?.attach(r.handle);
    void dispatcher.run(own.stop.signal).catch(() => {});
  }
  /** The end that the cancel meets. The idle clock and the deadline ask again as long as the job is open. */
  const trigger = () => {
    const lane = life.lanes.get(JOB); if (!lane) return;
    const why = c.trigger === 'deadline' || c.trigger === 'last call' ? 'deadline' : 'idle_wrapup';
    if (c.trigger !== 'settle') void lane.settle('wrapup', why).catch(() => {});
  };
  const receipts = (id: string) => base.pendingOutbox(1000, 1e15).filter(r => r.kind === 'receipt').map(r => r.payload as ReceiptBody).filter(r => r.delivery_id === id);
  const open = () => base.job(JOB)!.state !== 'ended';
  // The dispatcher waits 30 s behind a failure that it could not record.
  const answered = () => (!cancelled || receipts('dly_cancel').length > 0) && (c.trigger !== 'settle' || receipts('dly_settle').length > 0);
  let answeredEarly = false;
  async function pass(seconds: number): Promise<void> {
    for (let i = 0; i < seconds; i++) {
      await turns();
      // The held turn is stored with the end, so the next launcher does not wait for the message. It has to read on in a session that is still there.
      if (life.dead) { owed ||= c.held === 'then a turn' && kind !== 'ended' && base.kv(`lane:${JOB}`).get('held') !== undefined; armed = false; life.stop.abort(); for (const lane of life.lanes.values()) void lane.stop().catch(() => {}); await turns(); await start(); await turns(); trigger(); }
      const store = base.kv(`lane:${JOB}`);
      if (open() && receipts('dly_settle').some(r => r.state === 'processed') && store.get('ending') === undefined && store.get('cancel') === undefined) answeredEarly = true;
      if (summarySent && kind === 'turn_running' && i === 3) { cancelComes('with the summary'); kind = 'idle'; publish(finished('summary', 'the summary')); await turns(); trigger(); await turns(); }
      if (c.trigger === 'last call' && i >= 2 && open()) void life.lanes.get(JOB)?.expire().catch(() => {});
      if (cancelled && i === 2) { life.kick(); await turns(); } // A queued one is taken up between two tries of the lane.
      clock.advance(i < 10 ? 1000 : 10_000); if (i > 0 && i % 10 === 0 && open()) trigger();
      if (!open() && i > 8 && answered()) break;
    }
  }
  let again: string | undefined;
  const heal = gateWrites((write, sql, args) => {
    if (!armed) return write();
    if (life.dead) throw new Error('dead');
    const at = ++seen, name = [sql, args[0], /INTO (?:kv|outbox)/.test(sql) ? args[1] : ''].join(' '), refused = c.fault.endsWith('the cancel') || c.fault.endsWith('the cancel fail') ? sql.startsWith('INSERT INTO kv') && args[1] === 'cancel' : false;
    if (at === c.nth && c.fault.startsWith('a write fails twice')) again = name;
    else if (at > c.nth && again === name) { again = undefined; throw Object.assign(new Error('database or disk is full'), { errcode: 13 }); }
    if (c.fault === 'crash') { const done = write(); if (at === c.nth) life.dead = true; return done; }
    if (refused || at === c.nth || c.fault === 'two writes fail' && at === c.nth + 1) throw Object.assign(new Error('database or disk is full'), { errcode: 13 });
    return write();
  });
  try {
    await start(); await turns();
    if (c.held) {
      // With a turn behind it, the message went into a running turn that the backend did not name, and got one of its own.
      if (c.held === 'then a turn') { kind = 'turn_running'; base.updateJob(JOB, { sessionKind: 'turn_running' }); }
      await life.lanes.get(JOB)!.handleMessage(threadDelivery(THREAD, REQUESTER, 'the second task', 'wake', { delivery_id: 'dly_task' })).catch(() => {}); kind = 'idle'; publish(finished('second', 'the second result'));
      if (c.held === 'then a turn') publish(finished('third', 'the third result', ['dly_task'])); await turns();
      if (base.job(JOB)!.turns !== 1) problems.push('the turn was not held');
    }
    armed = true;
    if (c.trigger === 'settle') admit(deliveryOf('dly_settle', 'settle'));
    cancelComes('before the end begins'); if (c.trigger === 'settle') life.kick(); else trigger();
    await pass(30); armed = false;
    cancelComes(); life.kick(); await pass(12); // One whose moment did not come arrives now.
    const late = open(); if (late) { void life.lanes.get(JOB)?.settle('wrapup', 'deadline').catch(() => {}); await pass(12); }
    if (open()) { void life.lanes.get(JOB)?.expire().catch(() => {}); await pass(12); }
    const posted = (text: string) => base.pendingOutbox(1000, 1e15).filter(r => r.kind === 'send' && (r.payload as SendRequest).content.text === text).length, posts = posted('the second result'), more = posted('the third result');
    if (posts !== (c.held ? 1 : 0)) problems.push(`the held turn was posted ${posts} times`);
    if (more > 1 || owed && !more) problems.push(`the turn behind the held one was posted ${more} times`);
    if (c.held) {
      // Alone, the backend has not said in which turn the message arrived: once it has said that it has it, the message counts for the held turn.
      const task = receipts('dly_task').map(r => r.state).join(), right = c.held === 'then a turn' ? [more ? 'processed' : 'failed'] : taken ? ['processed', 'failed'] : ['failed'];
      if (!right.includes(task)) problems.push(`receipts for the message: ${task || 'none'}, its turn was posted ${more} times, and the backend ${taken ? 'has' : 'never'} answered for it`);
    }
    const ends = base.pendingOutbox(1000, 1e15).map(r => (r.payload as SendRequest).job_status).filter(s => s && ['succeeded', 'failed', 'cancelled'].includes(s.state)), end = ends[0], output = (end?.output ?? {}) as Record<string, unknown>;
    if (ends.length !== 1) problems.push(`${ends.length} results`);
    const answers = receipts('dly_cancel').map(r => r.state); if (answers.length !== 1) problems.push(`${answers.length} receipts for the cancel`);
    const said = `${end?.state} (${String(output.ended ?? output.error ?? '')}, pushed ${String(output.pushed ?? '-')})`;
    if (answers[0] === 'processed' && end?.state !== 'cancelled' && output.pushed !== true && !endedBefore) problems.push(`the cancel was processed, and the job is ${said}`);
    if (answers[0] === 'failed' && end?.state === 'cancelled') problems.push('the cancel failed, and it ended the job');
    if (end?.state === 'cancelled' ? pushed : (output.pushed ?? false) !== pushed) problems.push(`the branch is ${pushed ? '' : 'not '}pushed, and the job is ${said}`);
    if (c.push === true && end?.state === 'succeeded' && c.trigger !== 'last call' && !pushed && !late) problems.push(`the branch was not pushed, and the job is ${said}`);
    if (answeredEarly) problems.push('the settle was processed while nothing had begun');
    if (c.trigger === 'settle') { const settled = receipts('dly_settle').map(r => r.state); if (settled.length !== 1 || settled[0] === 'processed' && late) problems.push(`receipts for the settle: ${settled.join()}${late ? ', and the job was open' : ''}`); }
  } finally { heal(); life.dead = true; life.stop.abort(); for (const lane of life.lanes.values()) void lane.stop().catch(() => {}); await turns(2); base.close(); }
  return { reached: seen >= c.nth, problems };
}

/** All cases, or with `every` only each so many of them. FAULTS_ALL=1 runs all and prints the numbers. One test for each other end, so that CI can divide them. */
async function runAll(t: TestContext, triggers: readonly Case['trigger'][], faults: readonly Case['fault'][], held?: Case['held']): Promise<void> {
  const every = process.env.FAULTS_ALL ? 1 : 7, bad: string[] = []; let runs = 0, at = 0;
  for (const trigger of triggers) for (const push of PUSHES) for (const cancel of CANCELS) for (const point of POINTS) for (const fault of faults) {
    if ((!push || trigger === 'last call') && point.endsWith('the push') || trigger !== 'summary' && point === 'with the summary') continue;
    for (let nth = 1; ; nth++) {
      if (at++ % every) { if (nth > 60) break; continue; }
      const c: Case = { trigger, push, cancel, at: point, fault, nth, held }, { reached, problems } = await run(c);
      if (!reached) break;
      runs++; if (problems.length) bad.push(`${trigger}, ${push === true ? 'with' : push || 'no'} push, cancel ${cancel} ${point}, ${fault} at ${nth}: ${problems.join('; ')}`);
    }
  }
  t.diagnostic(`${runs} runs, ${bad.length} violations`); if (process.env.FAULTS_ALL) for (const line of bad) console.log(line);
  assert.ok(runs > 100, `${runs} runs`); assert.deepEqual(bad.slice(0, 20), []);
}
for (const trigger of TRIGGERS) test(`a cancel, ${trigger} and a failing ledger: one result, one receipt, and the two agree`, { timeout: 1_800_000 }, t => runAll(t, [trigger], FAULTS));
test('a held turn is posted once, also when the launcher dies at any write of the end', { timeout: 1_800_000 }, t => runAll(t, TRIGGERS, ['crash'], 'alone'));
test('the turn behind a held one is posted too when the launcher dies while it ends a session that is still there', { timeout: 1_800_000 }, t => runAll(t, TRIGGERS, ['crash'], 'then a turn'));
