import { HubError } from '../../hub-client/src/errors.ts';
import type { Clock, Log } from '../../hub-client/src/ports.ts';
import type { Delivery, SendRequest } from '../../hub-client/src/wire.ts';
import type { BackendCapabilities, BackendHealth, PermissionMode } from './backend.ts';
import type { LauncherConfig } from './config.ts';
import { parseLaunchRequest } from './contract/launch-input.ts';
import type { LaunchInput, LaunchRequest } from './contract/launch-input.ts';
import { parseDecision } from './contract/metadata.ts';
import type { Directory } from './directory.ts';
import type { JobReporter } from './jobs.ts';
import type { IngressRow, JobRow, Ledger } from './ledger.ts';
import { connectionRefused } from './outbox.ts';
import type { Outbox } from './outbox.ts';
import type { ParentBridge } from './parent-bridge.ts';
import { accountKeyFor, gateLaunch, policyKeyFor } from './policy.ts';
import type { GateResult } from './policy.ts';
import { cancelsJob, relayDecision } from './relay.ts';
import { settleStands, storedCancel } from './session.ts';
import type { SessionLane } from './session.ts';

export interface DispatchDeps {
  ledger: Ledger; outbox: Outbox; jobs: JobReporter; dir: Directory; cfg: LauncherConfig; clock: Clock; log: Log;
  host: string; self: string;
  bridge: Pick<ParentBridge, 'handleApprovalResponse' | 'handleThreadReply' | 'cancelQueued'>;
  /** Cached capabilities and health per configured backend, for the gate. */
  backends(): Map<string, { caps: BackendCapabilities; health: BackendHealth }>;
  /** The lane of an open job (created on demand); undefined once the job has ended. */
  lane(jobId: string): SessionLane | undefined;
  /** Runs the commit that accepts a job, or returns false while the launcher is about to be restarted. */
  accept?(jobId: string, backend: string, commit: () => void): boolean;
  /** Called after an accept has committed: create the lane, launch, attach and track. */
  accepted(jobId: string): void;
  /** Called after each row, so presence can report a changed load. */
  changed?(): void;
}
type Failure = { error: string; reason?: string; details?: Record<string, unknown> };

const BATCH = 500;
// A launch from a peer the directory does not hold waits for a failed read this often and this long.
const DIRECTORY_READS = 8;
const DIRECTORY_WAIT_MS = 600_000;
/** While rows wait for the peers, the queue is looked at so often. The first read of the peers has its own look. */
const WAITING_LOOK_MS = 5_000;
const CONTROLS = new Set<unknown>(['interrupt', 'settle', 'extend']);
/** How long the queue, or a row that cannot be finished, waits after the ledger failed. */
const LEDGER_RETRY_MS = 30_000;
const JOB_ID = /^job_[0-9A-HJKMNP-TV-Z]{26}$/;

export function createDispatcher(deps: DispatchDeps): { run(signal: AbortSignal): Promise<void>; kick(): void } {
  const { ledger, outbox, jobs, dir, cfg, clock, log } = deps;
  let wake: (() => void) | undefined;
  let kicked = false;
  function kick() { kicked = true; const w = wake; wake = undefined; w?.(); }

  function receipt(deliveryId: string, state: 'processed' | 'failed', note?: string) {
    outbox.enqueue('receipt', `vl.rc.${deliveryId}.${state}`, { delivery_id: deliveryId, state, ...(note ? { note } : {}) }, 'ingress');
  }
  /** One commit: the row's receipt and its finished ingress state. */
  function finish(row: IngressRow, state: 'processed' | 'failed' | null, note?: string) {
    ledger.tx(() => {
      if (state) receipt(row.deliveryId, state, note);
      ledger.finishIngress(row.deliveryId, 'done', note);
    });
  }
  function done(row: IngressRow) { ledger.finishIngress(row.deliveryId, 'done'); }
  /**
   * Whether the lane has stored this delivery as an input. The lane then sends it
   * and posts its only receipt: the hub never takes back a failed one.
   */
  function laneHolds(row: IngressRow): boolean {
    const job = ledger.jobByThread(row.threadId);
    return !!job && ledger.inputs(job.jobId, ['buffered', 'sending', 'sent', 'consumed']).some(i => i.deliveryId === row.deliveryId);
  }
  /** Whether this delivery has its receipt, sent or waiting. A second one would contradict it. */
  function receipted(row: IngressRow): boolean {
    return (['processed', 'failed'] as const).some(state => ledger.enqueued(`vl.rc.${row.deliveryId}.${state}`));
  }
  /** The job that its requester cancels with this row. */
  function cancels(row: IngressRow): JobRow | undefined {
    const m = row.delivery.message;
    const job = m.kind === 'job_status' && m.job_status ? ledger.job(m.job_status.job_id) : undefined;
    return job && cancelsJob(m, job) ? job : undefined;
  }
  /** Names a row in the log, with its job when that can be read. */
  function named(row: IngressRow): Record<string, unknown> {
    let jobId: string | undefined;
    try {
      const id = row.delivery.message.metadata['vecnet.job_id'];
      jobId = typeof id === 'string' && JOB_ID.test(id) ? id : ledger.jobByThread(row.threadId)?.jobId;
    } catch { /* The line goes out without the job. */ }
    return { deliveryId: row.deliveryId, ...(jobId ? { jobId } : {}) };
  }
  function failureText(f: Failure) { return `failed: ${f.error}${f.reason ? ` (${f.reason})` : ''}`; }

  // A refusal without a job row of its own: the thread already belongs to
  // another job (the thread index is unique), so report against the hub's job id.
  function refuseInThread(row: IngressRow, jobId: string, f: Failure) {
    const m = row.delivery.message, key = `vl.js.${jobId}.1`;
    const req: SendRequest = {
      idempotency_key: key, kind: 'job_status', thread_id: m.thread_id, in_reply_to: m.message_id, priority: 'wake_idle',
      content: { text: failureText(f) }, job_status: { job_id: jobId, sequence: 1, state: 'failed', output: f },
    };
    ledger.tx(() => { outbox.enqueue('send', key, req, jobId); ledger.finishIngress(row.deliveryId, 'done', f.error); });
  }
  function jobFields(d: Delivery, jobId: string, policyKey: string, input: Partial<LaunchInput>): Omit<JobRow, 'statusSeq' | 'terminal' | 'turns' | 'updatedAt' | 'reattachPending' | 'endedAt' | 'state' | 'deadlineAt' | 'input' | 'instructions'> {
    const m = d.message, now = clock.now();
    const text = (x: unknown) => typeof x === 'string' ? x : '';
    return {
      jobId, threadId: m.thread_id, launchMessageId: m.message_id, requester: m.sender, policyKey,
      backend: text(input.backend), preset: text(input.preset), permissionMode: (text(input.permission_mode) || 'read-only') as PermissionMode,
      project: text(input.project), title: text(input.title) || d.thread.title || 'session', tag: `vl-${jobId}`,
      sessionRef: null, sessionKind: null, turnCursor: null, branch: null, workspace: null,
      lastActivityAt: now, parkedAt: null, createdAt: now,
    };
  }
  /** A refused launch: a terminal job row and its failed report, in the tx that finishes the row. */
  function refuse(row: IngressRow, jobId: string | undefined, f: Failure, policyKey = 'default') {
    const d = row.delivery, m = d.message;
    if (!jobId || !JOB_ID.test(jobId)) {
      // No job id to report against: the receipt carries the refusal.
      finish(row, 'processed', f.error);
      return;
    }
    const owner = ledger.jobByThread(m.thread_id);
    if (owner && owner.jobId !== jobId) { refuseInThread(row, jobId, f); return; }
    const raw = m.job_request?.input;
    const input = (raw && typeof raw === 'object' ? raw : {}) as Partial<LaunchInput>;
    ledger.tx(() => {
      if (!ledger.job(jobId)) {
        // The refused input is kept only as its routing fields, never the prompt.
        const kept: LaunchInput = { backend: String(input.backend ?? ''), project: String(input.project ?? ''), preset: String(input.preset ?? ''),
          permission_mode: (typeof input.permission_mode === 'string' ? input.permission_mode : 'read-only') as PermissionMode };
        ledger.createJob({ ...jobFields(d, jobId, policyKey, input), state: 'ended', deadlineAt: clock.now(), input: kept });
        jobs.report(jobId, 'failed', { ...f }, failureText(f));
      }
      ledger.finishIngress(row.deliveryId, 'done', f.error);
    });
  }
  function gateFailure(g: Exclude<GateResult, { ok: true }>): Failure {
    if (g.error === 'cap_reached') return { error: g.error, details: g.details };
    if (g.error === 'policy_denied') return { error: g.error, reason: g.reason, ...(g.details ? { details: g.details } : {}) };
    return { error: g.error, reason: g.reason };
  }

  /**
   * Waits until the directory answers about the requester, so that one failed
   * read does not lose the launch. False: the row is settled, or was left
   * queued for the next start because the launcher is stopping.
   */
  async function requesterResolved(row: IngressRow, req: LaunchRequest, signal: AbortSignal): Promise<boolean> {
    // Nothing can be posted once the launch has expired, a refusal included.
    const giveUpAt = Math.min(clock.now() + DIRECTORY_WAIT_MS, Date.parse(req.expiresAt) - cfg.idle.deadline_margin_ms);
    for (let read = 1; ; read++) {
      try { await dir.ensureKnown(req.requester, signal); return true; }
      catch (err) {
        if (signal.aborted) return false;
        const hub = err instanceof HubError ? err : undefined;
        const wait = Math.max(hub?.retryAfterMs ?? 0, Math.min(60_000, 1000 * 2 ** (read - 1)));
        if (!hub || !(hub.retryable || connectionRefused(hub)) || read >= DIRECTORY_READS || clock.now() + wait > giveUpAt) {
          log.warn('launch refused: peer directory unavailable', { jobId: req.jobId, ...(hub ? { status: hub.status, code: hub.code } : {}) });
          refuse(row, req.jobId, { error: 'directory_unavailable', reason: 'the launcher could not read the peer directory; try again later' });
          return false;
        }
        if (read === 1) log.warn('launch waits for the peer directory', { jobId: req.jobId });
        try { await clock.sleep(wait, signal); } catch { return false; }
      }
    }
  }

  async function jobRequest(row: IngressRow, signal: AbortSignal): Promise<void> {
    const d = row.delivery, m = d.message;
    const rawId = m.metadata['vecnet.job_id'];
    const jobId = typeof rawId === 'string' ? rawId : undefined;
    if (jobId && ledger.job(jobId)) { done(row); return; }     // a redelivery never launches again
    const owner = ledger.jobByThread(m.thread_id);
    if (owner && jobId && owner.jobId !== jobId) { refuseInThread(row, jobId, { error: 'unsupported', reason: 'one job per thread' }); return; }
    const parsed = parseLaunchRequest(d);
    if (!parsed.ok) { refuse(row, jobId, { error: parsed.error, reason: parsed.reason }); return; }
    const req = parsed.req;
    if (!await requesterResolved(row, req, signal)) return;
    while (!take(row, req)) {
      // The row stays queued if the launcher stops first, for the one that starts then.
      try { await clock.sleep(1000, signal); } catch { return; }
    }
  }
  /** Accepts or refuses a launch. False: neither, because the launcher is about to be restarted. */
  function take(row: IngressRow, req: LaunchRequest): boolean {
    const d = row.delivery, m = d.message;
    // No await between the gate and its commit: concurrent lanes cannot both take the last slot.
    const account = accountKeyFor(policyKeyFor(req.requester, dir, cfg), req.requester), now = clock.now();
    const gate = gateLaunch({ sender: req.requester, req, dir, cfg, counts: ledger.counts(), launchesLastHour: ledger.launchesSince(account, now - 3_600_000),
      backends: deps.backends(), now });
    if (!gate.ok) { refuse(row, req.jobId, gateFailure(gate), account); return true; }
    let accepted = false;
    const commit = () => { accepted = ledger.tx(() => {
      if (ledger.job(req.jobId)) { ledger.finishIngress(row.deliveryId, 'done'); return false; }
      // policyKey is the accounting key (Ledger.counts groups by it).
      ledger.createJob({ ...jobFields(d, req.jobId, gate.account, req.input), state: 'accepted', deadlineAt: gate.deadlineAt,
        instructions: req.instructions, input: req.input });
      ledger.noteLaunch(gate.account, now);
      jobs.report(req.jobId, 'accepted', { host: deps.host, backend: req.input.backend, preset: req.input.preset, permission_mode: req.input.permission_mode });
      // The launch Delivery is the first turn's input (its instructions are the
      // launch prompt, never sent twice): turn 1 lists it in launch.consumed and
      // posts its processed receipt; a session that ends first fails it.
      ledger.addInput({ deliveryId: row.deliveryId, jobId: req.jobId, messageId: m.message_id, sender: m.sender, text: '', priority: m.priority, createdAt: now });
      ledger.markInputs([row.deliveryId], { state: 'sent', mode: 'start', turnSeq: 0 });
      ledger.finishIngress(row.deliveryId, 'done');
      return true;
    }); };
    if (!deps.accept) commit();
    else if (!deps.accept(req.jobId, req.input.backend, commit)) return false;
    if (accepted) deps.accepted(req.jobId);
    return true;
  }

  /**
   * Whether only the peers say if the sender of this row is the operator, and they
   * were not read yet. The daemon asks for them.
   */
  function senderUnknown(row: IngressRow): boolean {
    const m = row.delivery.message;
    if (dir.loaded() || m.kind !== 'message' || m.job_request) return false;
    const job = ledger.jobByThread(m.thread_id) ?? ledger.jobByEscalationThread(m.thread_id);
    if (!job) return false;
    // Only the operator decides about a request in words, whoever else he is. The requester controls the session as he does, a relay_from peer only talks to the agent.
    if (parseDecision(m.metadata) !== undefined) return true;
    return m.sender !== job.requester && (!job.input.relay_from?.includes(m.sender) || CONTROLS.has(m.metadata['launch.control']));
  }
  /** The rows that wait for the peers, and since when. They stay queued, and the others of their thread pass them. */
  const waiting = new Map<string, number>();
  function waitsForPeers(row: IngressRow, ahead: boolean): boolean {
    if (!waiting.has(row.deliveryId)) {
      try { if (!senderUnknown(row)) return false; } catch { return false; } // Its turn says what is wrong with it.
      waiting.set(row.deliveryId, clock.now());
    }
    if (row.delivery.message.metadata['launch.control'] === 'interrupt') try { // At each look, because the session may not be there at the first.
      const job = ledger.jobByThread(row.threadId);
      if (job && job.state !== 'ended') deps.lane(job.jobId)?.interruptWaits(row.deliveryId, ahead);
    } catch { log.warn('turn of a waiting interrupt not noted', named(row)); }
    return true;
  }
  /** Refuses the rows that have waited long enough. All in one commit: a turn for each would look at the whole queue again behind every one. */
  function refuseLate(rows: IngressRow[]) {
    const late = rows.filter(row => clock.now() - (waiting.get(row.deliveryId) ?? Infinity) >= DIRECTORY_WAIT_MS);
    if (!late.length) return;
    let refused = 0;
    try {
      ledger.tx(() => { for (const row of late) try { failed(row, 'directory_unavailable'); refused++; } catch { /* One that cannot be judged does not keep the others. */ } });
    } catch { refused = 0; }
    log.warn('messages refused: peer directory unavailable', { messages: refused, ...(refused < late.length ? { not_recorded: late.length - refused } : {}) }); // Those come again with the next look.
    try { deps.changed?.(); } catch { /* presence is best effort */ }
  }
  async function route(row: IngressRow, signal: AbortSignal): Promise<void> {
    const d = row.delivery, m = d.message;
    if (m.job_request) {
      if (m.job_request.operation !== 'launch') {
        const id = m.metadata['vecnet.job_id'];
        const jobId = typeof id === 'string' ? id : undefined;
        if (jobId && ledger.job(jobId)) { done(row); return; }
        refuse(row, jobId, { error: 'unsupported', reason: 'operation is not supported' });
        return;
      }
      await jobRequest(row, signal); return;
    }
    const cancelled = cancels(row);
    if (cancelled) {
      const lane = cancelled.state === 'ended' ? undefined : deps.lane(cancelled.jobId);
      if (lane) await lane.cancel(m.sender);
      finish(row, 'processed');
      return;
    }
    if (m.kind === 'approval_response' && await deps.bridge.handleApprovalResponse(d) === 'consumed') { done(row); return; }
    if (senderUnknown(row)) return; // The look could not read that. It stays queued, and the next look lets it wait.
    const job = ledger.jobByThread(m.thread_id);
    if (job) {
      const reply = await deps.bridge.handleThreadReply(d, signal);
      if (reply === 'stopped') return; // It stays queued for the next start.
      if (reply === 'consumed') { done(row); return; }
      const lane = job.state === 'ended' ? undefined : deps.lane(job.jobId);
      // The lane runs controls (launch.control) through its durable control path,
      // which also posts the processed/not_relayed receipt and fences a redelivery.
      if (lane) {
        try { await lane.handleMessage(d); }
        catch (err) {
          // Once the input is stored the lane owns it: it sends it again and
          // posts its only receipt. The hub never takes back a failed one.
          if (!laneHolds(row)) throw err;
          log.warn('input kept after a failed send', { jobId: job.jobId, deliveryId: row.deliveryId });
        }
        done(row); return;
      }
      if (receipted(row)) { done(row); return; } // The end of the job has answered it meanwhile.
      const relay = relayDecision(m.sender, job, deps.self, id => dir.isOperator(id));
      if (relay.relay) finish(row, 'failed', 'session_ended');
      else finish(row, 'processed', 'not_relayed');
      return;
    }
    if (ledger.jobByEscalationThread(m.thread_id)) {
      if (await deps.bridge.handleThreadReply(d) === 'consumed') { done(row); return; }
      finish(row, 'processed', 'not_relayed');
      return;
    }
    finish(row, 'processed', 'not_a_job_thread');
  }

  /** For a transaction: a row that could not be handled gets its receipt, unless something else answers it. */
  function failed(row: IngressRow, code: string) {
    if (laneHolds(row) || receipted(row)) { done(row); return; }
    const cancelled = cancels(row);
    // A cancel that was not stored is not kept: its sender is told, and nothing acts on it later.
    if (cancelled && (cancelled.state === 'ended' || storedCancel(ledger, cancelled.jobId))) { finish(row, 'processed'); return; }
    const job = ledger.jobByThread(row.threadId);
    if (job && settleStands(ledger, job.jobId, row.deliveryId)) { done(row); return; }
    receipt(row.deliveryId, 'failed', code);
    ledger.finishIngress(row.deliveryId, 'failed', code);
  }
  async function processRow(row: IngressRow, signal: AbortSignal): Promise<void> {
    try { await route(row, signal); }
    catch (err) {
      const code = err instanceof HubError ? err.code : 'internal_error';
      // Never log the error or the body: either can quote message text.
      log.warn('ingress row failed', { ...named(row), code });
      try {
        ledger.tx(() => failed(row, code));
      } catch {
        // The row stays queued. Without a pause it would be tried again at once, for as long as the ledger fails.
        log.warn('ingress row failure not recorded', named(row));
        await clock.sleep(LEDGER_RETRY_MS, signal).catch(() => {});
      }
    }
    try { deps.changed?.(); } catch { /* presence is best effort */ }
  }

  return {
    kick,
    async run(signal) {
      const threads = new Set<string>();
      const running = new Set<Promise<void>>();
      let unread = false, first = true;
      signal.addEventListener('abort', kick, { once: true });
      dir.onRefreshed?.(() => { if (waiting.size) kick(); });
      while (!signal.aborted) {
        kicked = false;
        let rows: IngressRow[];
        try { rows = ledger.queued(BATCH + waiting.size); }
        catch {
          if (signal.aborted) break;
          if (!unread) log.error('delivery queue not read; trying again');
          unread = true;
          await clock.sleep(LEDGER_RETRY_MS, signal).catch(() => {});
          continue;
        }
        if (unread) log.info('delivery queue read again');
        if (unread || first) outbox.kick(); // This look can have set a delivery aside, with a receipt for its sender.
        unread = first = false;
        const queued = new Set(rows.map(row => row.deliveryId));
        for (const id of waiting.keys()) if (dir.loaded() || !queued.has(id)) waiting.delete(id);
        refuseLate(rows);
        const blocked = new Set<string>(), waited = waiting.size, ahead = new Set<string>();
        for (const row of rows) {
          const waits = waitsForPeers(row, ahead.has(row.threadId));
          ahead.add(row.threadId);
          if (waits) continue;
          // One row at a time per thread, in admission order; threads run in parallel.
          if (blocked.has(row.threadId) || threads.has(row.threadId)) {
            blocked.add(row.threadId);
            // The row ahead can wait for an upload, or for the name of a question. A cancel ends both.
            try { const job = cancels(row); if (job && job.state !== 'ended') { deps.bridge.cancelQueued(job.jobId); deps.lane(job.jobId)?.endUpload(); } } catch { /* The row itself is still handled in its turn. */ }
            continue;
          }
          blocked.add(row.threadId);
          threads.add(row.threadId);
          const work: Promise<void> = processRow(row, signal).finally(() => { threads.delete(row.threadId); running.delete(work); kick(); });
          running.add(work);
        }
        if (kicked || signal.aborted || waiting.size > waited) continue; // The rows that began to wait made room for others.
        const look = waiting.size ? clock.timer(WAITING_LOOK_MS, kick) : undefined;
        await new Promise<void>(resolve => { wake = resolve; });
        look?.cancel();
      }
      await Promise.allSettled([...running]);
    },
  };
}
