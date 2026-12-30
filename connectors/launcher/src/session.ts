import { createHash } from 'node:crypto';
import { HubError } from '../../hub-client/src/errors.ts';
import { retryHub } from '../../hub-client/src/retry.ts';
import type { Clock, HubApi, Log } from '../../hub-client/src/ports.ts';
import type { Delivery, SendRequest } from '../../hub-client/src/wire.ts';
import { CommandRefusedError } from '../../hub-client/src/platform.ts';
import { MAX_TURN_INPUT_BYTES, SessionKept, SessionRefused, SettleUnfinished } from './backend.ts';
import type { ActivityReport, BackendCapabilities, SessionHandle, SessionState, SettleMode, SettleResult, SendMode, SendResult, TurnEvent, TurnInput } from './backend.ts';
import type { Directory } from './directory.ts';
import type { Ledger, JobRow, InputRow } from './ledger.ts';
import type { Outbox } from './outbox.ts';
import type { JobReporter } from './jobs.ts';
import { clearPending, markPending, settleUnattached, unknownEnd } from './launch.ts';
import { planInput } from './input-plan.ts';
import { cancelsJob, formatRelayed, queuedCancelFor, relayDecision } from './relay.ts';
import { redactText } from './redact.ts';
import type { UploadGate, UploadPlace } from './uploads.ts';
import { prefix, REPLY_CAP, shortened } from './turn-text.ts';

export type EndReason = 'idle_wrapup' | 'settled' | 'deadline' | 'requester_retired' | 'expired';
export interface LaneDeps {
  ledger: Ledger; outbox: Outbox; jobs: JobReporter; dir: Pick<Directory, 'name' | 'isOperator' | 'operatorPeerId'> & Partial<Pick<Directory, 'get'>>;
  hub: Pick<HubApi, 'fetchBlob' | 'putBlob'>; uploads: UploadGate; clock: Clock; log: Log; self: string; caps: BackendCapabilities;
  /** How long before its deadline a job is settled. */
  deadlineMarginMs?: number;
  /** The daemon stops. It waits for the work in its lanes before it stops them, and an upload can hold that work. */
  stopping?: AbortSignal;
  /** For a job from before the start of the launcher: ends when that has read what waited at the hub. Absent = it has. Until then a cancel can still lie there. */
  hubUnread?: () => Promise<void> | undefined;
  /** When the launcher started, for a job from before that. A clock that was ahead then and is set right later must not hold back the push of a newer one. */
  startedAt?: number;
  /** Whether the launch prompt has already gone out to the backend for this job. */
  launchPrompted?: () => boolean;
  deliver(job: JobRow, r: SettleResult, opts?: { signal?: AbortSignal; checkRemote?: boolean; checkOnly?: boolean }): Promise<{ pushed: boolean; started?: boolean }>;
  onActivity(jobId: string): void; onEnded(jobId: string): void;
}
export interface SessionLane {
  readonly jobId: string;
  attach(handle: SessionHandle): void;
  /** The backend has answered, and does not give the session back: an end that is stored goes on, and a later one waits for nothing.
   * With a reason, the session has other permissions than its job, and messages are refused until that changes. */
  refuse(reason?: string): Promise<void>;
  /** The backend gave no answer for the session. A stored cancel does not wait for one, as a new cancel would not. */
  unanswered(): Promise<void>;
  handleMessage(d: Delivery): Promise<'relayed' | 'buffered' | 'not_relayed' | 'refused'>;
  control(c: 'interrupt' | 'settle' | 'extend', from: string): Promise<void>;
  cancel(by: string): Promise<void>;
  /** Ends the upload of a turn text or its wait for a place, for a cancel that waits behind other deliveries. */
  endUpload(): void;
  park(): Promise<void>; settle(mode: SettleMode, ended: EndReason, extra?: Record<string, unknown>): Promise<void>;
  /** The deadline of a job whose backend did not let it end. Waits for no call to the backend. Throws while the ledger fails. */
  expire(): Promise<void>;
  /** kept: the backend answers that it will not give the session back, so no turn runs and nothing is open, whatever the job says. */
  activity(): Promise<ActivityReport & { launcherBuffered: number; lastRelayAt: number; kept?: true }>;
  /** A backend event from outside the turn stream (a plugin's hooks.onEvent). */
  notice(ev: TurnEvent): Promise<void>;
  stop(): Promise<void>;
}
type Ended = EndReason | 'cancel' | 'session_exited';
/** An end of the job that has begun. With a result the backend session is over. neverRan: the agent did not get its launch prompt. launching: ended without a handle while the launch was in flight. */
interface Ending { mode: SettleMode; ended: Ended; extra: Record<string, unknown>; result?: SettleResult; pushed?: boolean; neverRan?: true; launching?: true; accepted?: true }
const laneStore = (ledger: Pick<Ledger, 'kv'>, jobId: string) => ledger.kv(`lane:${jobId}`);
/** waits: an interrupt that came before a turn could be stopped. tried: it has gone out once, for the turn that is named. */
type ControlDecision = { command: 'interrupt' | 'settle' | 'extend'; state: 'claimed' | 'done'; turnSeq: number; turnId?: string; waits?: true; tried?: true };
/** A stored control, or nothing when it is damaged. */
function readControl(saved: string): ControlDecision | undefined {
  try { const c: unknown = JSON.parse(saved); return c && typeof c === 'object' ? c as ControlDecision : undefined; } catch { return undefined; }
}
/** Whether the lane has taken the cancel of this job: it goes on until the job has ended, also after a restart. */
export const storedCancel = (ledger: Pick<Ledger, 'kv'>, jobId: string) => laneStore(ledger, jobId).get('cancel') !== undefined;
/** Whether a cancel for this job is stored in the lane or already queued in ingress. */
export const hasCancelFor = (ledger: Pick<Ledger, 'kv' | 'queuedStatuses'>, job: Pick<JobRow, 'jobId' | 'threadId' | 'requester'>) =>
  storedCancel(ledger, job.jobId) || queuedCancelFor(ledger, job);
/** For the transaction that ends a job: it answers the controls and cancels that are still open. Finishes their
 * ingress rows and returns their deliveries. A second receipt would come from a write that fails behind it. */
export function answeredByEnd(ledger: Ledger, job: JobRow): string[] {
  const store = laneStore(ledger, job.jobId), ids: string[] = [];
  for (const key of store.keys('control:')) {
    const id = key.slice('control:'.length), decision: Partial<ControlDecision> = readControl(store.get(key)!) ?? {}; // A damaged one is answered, and must not keep the job from ending.
    if (decision.state === 'done' || ledger.enqueued(`vl.rc.${id}.failed`)) continue;
    store.set(key, JSON.stringify({ ...decision, state: 'done' })); ids.push(id);
  }
  // The end does not depend on this look: the dispatcher answers a cancel that is left.
  try { ids.push(...ledger.queuedStatuses(job.threadId).filter(row => cancelsJob(row.delivery.message, job)).map(row => row.deliveryId)); } catch { /* A row cannot be read. */ }
  for (const id of ids) if (ledger.deliveryThread(id)) ledger.finishIngress(id, 'done');
  return ids;
}
/** How far the end of an open job has come. `over`: only the ledger did not take it yet, and the lane needs no backend for that. */
export function storedEnd(ledger: Pick<Ledger, 'kv'>, jobId: string): 'begun' | 'over' | undefined {
  const saved = laneStore(ledger, jobId).get('ending');
  return saved === undefined ? undefined : (JSON.parse(saved) as Ending).result ? 'over' : 'begun';
}
/** Whether a delivery has its receipt, sent or waiting. A settle that has one, also `not_relayed`, ends no job later. */
const hasReceipt = (ledger: Pick<Ledger, 'enqueued'>, id: string) => ['processed', 'failed'].some(state => ledger.enqueued(`vl.rc.${id}.${state}`));
/** The deliveries of the settles that were taken on and have no answer. A control that cannot be read is none of them. Throws when the ledger fails: nobody would ask again. */
const openSettles = (ledger: Pick<Ledger, 'enqueued'>, store: ReturnType<typeof laneStore>) => store.keys('control:').flatMap(key => {
  const id = key.slice('control:'.length), c = readControl(store.get(key)!);
  return c?.command === 'settle' && c.state === 'claimed' && !hasReceipt(ledger, id) ? [id] : [];
});
/** At the start: takes each stored end that cannot be read out of the way, because every look at such a job would throw. A settle
 * that the lane has taken on and not answered is stored beside it: that end begins again. Without one the job goes on as if no end had begun. */
export function setUnreadableEndsAside(ledger: Ledger, log: Pick<Log, 'warn'>): void {
  for (const job of ledger.openJobs()) {
    const store = laneStore(ledger, job.jobId), saved = store.get('ending');
    if (saved === undefined) continue;
    try { if (typeof (JSON.parse(saved) as Ending).ended === 'string') continue; } catch { /* Damaged. */ }
    ledger.tx(() => {
      ledger.kv('ending:unreadable').set(job.jobId, saved); store.delete('ending');
      // A settle that was taken on and has no answer: its end is known, also when the session is over already.
      if (openSettles(ledger, store).length)
        store.set('ending', JSON.stringify({ mode: 'requested', ended: 'settled', extra: {} } satisfies Ending));
      else if (job.state === 'settling' && job.sessionRef) ledger.updateJob(job.jobId, { state: 'running' });
    });
    log.warn('took a stored end that cannot be read out of the way; the ledger keeps it under kv ending:unreadable', { jobId: job.jobId });
  }
}
/** Whether the session of an open job is over, for those who count sessions. An end that cannot be read says no: one such job must not stop the count. */
export const sessionOver = (ledger: Pick<Ledger, 'kv'>, jobId: string) => { try { return storedEnd(ledger, jobId) === 'over'; } catch { return false; } };
/** Whether the end of the job answers this settle: the lane has taken it on, and that end, or a cancel, is stored, so it goes on also after a restart. */
export function settleStands(ledger: Pick<Ledger, 'kv'>, jobId: string, deliveryId: string): boolean {
  const saved = laneStore(ledger, jobId).get(`control:${deliveryId}`);
  if (saved === undefined) return false;
  // One that cannot be read can be the settle of an end that is stored, which then answers it. Without such an end its delivery gets a receipt here, and no longer holds up what is behind it.
  const { command, state } = readControl(saved) ?? { command: 'settle', state: 'claimed' }, raw = laneStore(ledger, jobId).get('ending'), e = raw === undefined ? undefined : JSON.parse(raw) as Ending;
  // An idle end can still give way to its wrap-up turn, and the session then goes on.
  return command === 'settle' && state === 'claimed' && (storedCancel(ledger, jobId) || !!e && (e.ended !== 'idle_wrapup' || e.result !== undefined));
}
/** Plugins report an approval that only their own UI can answer as this progress summary. */
export const APPROVAL_WAIT = /^waiting for (?:approval|permission) in \S/i;
/** An upload of a long turn text that fails after this time is not tried again. */
const UPLOAD_RETRY_MS = 30_000;
/** The reply waits this long for the upload at most, tries included, once the text has its place. */
const UPLOAD_LIMIT_MS = 60_000;
/** It ends this long before the job is settled for its deadline, so that a turn behind it is still read, but has UPLOAD_LEAST_MS. */
const UPLOAD_SPARE_MS = 5000, UPLOAD_LEAST_MS = 3000;
/** The hub deletes an upload that no message names after a day. */
const UPLOAD_LIFE_MS = 86_400_000;
/** The end of a job waits this long at most for the text of a turn that has ended, once the backend answers. */
const UNREAD_MS = 10_000;
/** A settle waits this long at most for an open launch call once the launch prompt has gone out. */
const LAUNCH_SETTLE_WAIT_MS = 20_000;
/** A launcher that stops gives the last try of an end this long. ACP needs up to 7 s to stop its agent, and a service manager does not wait for a launcher for good. */
const LAST_TRY_MS = 10_000;
/** A turn text over this size waits for its place among the uploads. */
const LONG_TEXT_BYTES = 1024 * 1024;
type Finished = Extract<TurnEvent, { type: 'turn_finished' }>;
const sha256 = (s: string | Buffer) => createHash('sha256').update(s).digest('hex');
const hash = (s: string) => sha256(s).slice(0, 24);
export const WRAPUP_PROMPT = '[vecnet] This session is idle and is about to be settled. Commit any work you want to keep on the current branch, ' +
  'then reply with a short summary of what you did and anything left unfinished.';
/** The hub takes no larger file. */
const FILE_CAP = 25 * 1024 * 1024;
/** A text is redacted in pieces of about so many characters: the copies that this makes of a whole long one can take over 100 MiB. */
const PIECE = 1024 * 1024;
/** What goes out of a turn's text, in UTF-8. Redaction can make it longer than a file may be, so it is cut after that. */
function sentText(text: string, redact: typeof redactText): Buffer {
  if (text.length <= PIECE) return Buffer.from(redact(text).text);
  // glibc returns a freed block to the system at once only from 32 MiB up. What is not written takes no memory.
  const data = Buffer.allocUnsafeSlow(33 * 1024 * 1024);
  // A piece ends with a word. Redaction reads no two words together, except Bearer and its value.
  const wordEnd = /(?<=\S)(?<!bearer)(?=\s)/gi;
  let size = 0, written = 0;
  for (let from = 0, to = 0; from < text.length; from = to) {
    wordEnd.lastIndex = from + PIECE; to = wordEnd.exec(text)?.index ?? text.length;
    const piece = redact(text.slice(from, to)).text;
    if (written === size) written += data.write(piece, written); // Else it is full, far behind the cut.
    size += Buffer.byteLength(piece);
  }
  if (size <= FILE_CAP) return data.subarray(0, size);
  // A text that its backend has cut already names its whole size.
  const end = /\n\[truncated: \d+ bytes\]$/.exec(text.slice(-64))?.[0] ?? `\n[truncated: ${size} bytes]`;
  let at = FILE_CAP - end.length;
  while ((data[at] & 0xc0) === 0x80) at--; // Not inside a character.
  return data.subarray(0, at + data.write(end, at));
}
export function turnReply(job: JobRow, n: number, ev: Finished, consumed: string[], redact: typeof redactText, attached = true): { req: SendRequest; file?: Buffer } {
  const full = sentText(ev.finalText, redact), size = full.length;
  const key = `vl.tr.${job.jobId}.${hash(ev.turnId)}`;
  return {
    req: { idempotency_key: key, kind: 'message', thread_id: job.threadId, in_reply_to: job.launchMessageId,
      priority: job.input.reply_priority ?? 'wake_idle', content: { text: size > REPLY_CAP ? shortened(full.subarray(0, REPLY_CAP).toString(), size, attached) : full.toString() },
      metadata: { 'launch.turn': ev.outcome, 'launch.turn_id': ev.turnId, 'launch.job_id': job.jobId,
        'launch.consumed': consumed.slice(0, 100), ...(consumed.length > 100 ? { 'launch.consumed_truncated': consumed.length - 100 } : {}),
        ...(job.backend === 'paseo' ? { 'launch.final_text': 'best_effort' } : {}),
      },
    }, ...(size > REPLY_CAP && attached ? { file: full } : {}),
  };
}

// How long an input may stay without proof that the agent got it, in time in
// which the backend answered. A longer gap than the step was sleep, not waiting.
const UNCONFIRMED_MS = 600_000, UNCONFIRMED_STEP_MS = 60_000;
const unresolved = (error: unknown): error is Error & { cursor?: string } => error instanceof Error && error.message === 'input_unresolved';
/** The backend refused an input before it went out. After any other error the agent may have it. */
const inputRefused = (error: unknown): error is Error =>
  error instanceof Error && (error.message === 'input_too_large' || error.message === 'input_line_break_unsupported');
const neverSent = (error: unknown) => inputRefused(error) || error instanceof SessionRefused;
export const ledgerFailure = (error: unknown) => !!error && typeof error === 'object' &&
  (typeof (error as { errcode?: unknown }).errcode === 'number' || (error as { code?: unknown }).code === 'ERR_SQLITE_ERROR');

export function createLane(initial: JobRow, deps: LaneDeps): SessionLane {
  const { ledger, outbox, clock, log } = deps;
  const jobId = initial.jobId;
  const store = laneStore(ledger, jobId);
  let handle: SessionHandle | undefined;
  let chain: Promise<void> = Promise.resolve(), letGo: (() => void) | undefined; // Ends the wait for the work that runs.
  let stopped = false, endsAsked = 0; // And: the ends of the daemon that still wait behind other work of the lane.
  let controller: AbortController | undefined;
  let pump: Promise<void> | undefined, hush: AbortController | undefined; // Hush ends one stream, not the others.
  let sendGeneration = 0;
  // A backend can already be idle while the saved lane still has a running
  // turn. Replay that completion before assigning a counter to any new send.
  let recovering = false;
  // The first turn ended before the session came, and the stream has yet to give it. Input that goes out before is credited to it.
  // Not with Codex, which names the turn of each input.
  let owed = false, owedTimer: ReturnType<Clock['timer']> | undefined, owedSince = 0, inHand = false; // In hand: the stream has given an event that waits for the lane.
  let pumpSince = 0, answered: number | undefined; // Since when the stream runs, and the backend answers.
  // Uncertain backend I/O has one serialized recovery path. A rejected send
  // leaves its batch `sending`: the backend may or may not have accepted it.
  // `reconcile` resends every such batch as stored (same payload, order, mode
  // and batchId) on Clock backoff. Until it succeeds, completions are fenced
  // (`held`) so none can commit while a batch it may have consumed is unsure,
  // and no new batch is dispatched ahead of it.
  let held = false;
  // Set while the agent may still lack its launch prompt: later input waits.
  let promptOpen = false, promptHere = false;
  // The lane has read what the job was doing when its session came. Nothing is sent before that.
  let adopted = false, jobOver = false; // And: this lane has recorded the end of the job.
  let kept = false, refused: string | undefined; // The backend does not give the session back. And: why messages for it are refused.
  // The text of a finished turn on its way to the hub. One signal ends its wait
  // for a place and the upload itself: a stop, a cancel, the deadline. The wait is
  // not part of the serial chain, so messages and controls go on; whatever runs in
  // the chain sees only a text that waits. No input starts a turn meanwhile: it
  // would be credited to this one.
  type Upload = { ev: Finished; cursor: string; place?: UploadPlace; signal: AbortSignal; end(): void; endsIn(ms: number): void; close(): void };
  let upload: Upload | undefined, deliverStop: AbortController | undefined, cancelling = 0; // And the cancels in the chain.
  let recoveredDeliver = false;
  let heldPush: Promise<void> | undefined; // The push waits for the hub.
  let fence: { promise: Promise<void>; release(): void } | undefined;
  // The finished turn that the stream gave last, until it is recorded. A backend does not give it again once its session is over.
  let unrecorded: { ev: Finished; cursor: string } | undefined, missed = false; // Missed: the stream has to give it again.
  // Never holds a cancel that is not stored: that one can still be refused, and then nothing may be left of it.
  let ending: Ending | undefined, unreadUntil: number | undefined, launchWaitUntil: number | undefined, expiries = 0;
  let recovery: ReturnType<Clock['timer']> | undefined, recoveryAttempts = 0;
  let streamRetry: ReturnType<Clock['timer']> | undefined, streamAttempts = 0, streamBroken = false;
  // The finished upload of a turn that is not recorded yet, for the next reading of that turn.
  let uploaded: { turnId: string; sha256: string; until: number; attachment: NonNullable<SendRequest['attachments']>[number] } | undefined;
  let cancelRetry: ReturnType<Clock['timer']> | undefined, cancelAttempts = 0, endBroken: string | undefined;
  const backoff = (attempt: number) => Math.min(30_000, 1000 * 2 ** Math.min(attempt, 5));
  const job = () => ledger.job(jobId)!;
  /** For timers: a job that cannot be read counts as open, and what follows is tried again. */
  const known = () => { try { return ledger.job(jobId); } catch { return undefined; } };
  /** Also a job that ended outside the lane, as behind a launch that started nothing. An end looks behind each wait: it must not open the job again. */
  const isOver = () => jobOver || job().state === 'ended';
  /** The turn stream logs its own failures, until its signal ends it. */
  function serial<T>(fn: () => Promise<T> | T, stream?: AbortSignal): Promise<T> {
    const before = chain, failed = () => new Error('session lane operation failed'); let next!: () => void;
    chain = new Promise<void>(resolve => { next = resolve; });
    return new Promise<T>((resolve, reject) => {
      before.then(() => { letGo = () => { next(); reject(failed()); }; return fn(); }).then(resolve, () => {
        if (!stream || stream.aborted) log.warn('session lane operation failed', { jobId });
        reject(failed());
      }).finally(() => { letGo = undefined; next(); }); // It would keep the text of a turn in memory.
    });
  }
  const authorized = (from: string) => from === deps.self || from === job().requester || deps.dir.isOperator(from);
  function receipt(id: string, state: 'processed' | 'failed', note?: string) {
    outbox.enqueue('receipt', `vl.rc.${id}.${state}`, { delivery_id: id, state, ...(note ? { note } : {}) }, jobId);
  }
  function activity() {
    ledger.updateJob(jobId, { lastActivityAt: clock.now() });
    deps.onActivity(jobId);
  }
  function pending() { return ledger.inputs(jobId, ['buffered', 'sending', 'sent']); }
  const uncertain = () => ledger.inputs(jobId, ['sending']).length > 0;
  /** Whether the turn that runs behind a waiting text can be steered: only when the backend
   * names it, because its input must not be credited to the turn of the text. */
  const steersBehind = () => { const s = handle?.state(); return s?.kind === 'turn_running' && !!s.turnId && s.turnId !== upload?.ev.turnId; };
  const blocked = (mode?: SendMode) => !adopted || held || promptOpen || uncertain() || wrapupUnsure() || waitingStops().length > 0 || upload !== undefined && !(mode === 'steer' && steersBehind());
  /** The end that has begun and is not recorded, also from before a restart. One whose session is over goes first. */
  function begun(): Ending | undefined {
    const saved = ending?.result ? undefined : store.get('ending');
    if (saved) {
      const before = JSON.parse(saved) as Ending;
      if (!ending || before.result) {
        // An ended session reloaded from disk without a recorded push may have crashed inside deliver().
        if (!ending && before.result && before.pushed === undefined && !['cancel', 'expired', 'requester_retired', 'session_exited'].includes(before.ended)) recoveredDeliver = true;
        ending = before;
      }
    }
    return ending;
  }
  /** A cancel can also wait in the ingress queue (e.g. behind a message or a crash before dispatch). */
  const queuedCancel = () => { try { return queuedCancelFor(ledger, job()); } catch { return false; } };
  const hasCancel = () => cancelling > 0 || store.get('cancel') !== undefined || queuedCancel();
  /** Nothing goes to the agent any more: the job is cancelled, or its end has begun. */
  const closing = () => hasCancel() || begun() !== undefined;
  /** closing(), and it stays so. A cancel that is not stored can still be refused, and one that is only queued without a word to the lane. */
  const certain = () => store.get('cancel') !== undefined || begun() !== undefined;
  /** closing(), for what is held back and has nobody to take it up again. */
  function heldBack(): boolean {
    if (!closing()) return false;
    if (!certain()) scheduleRecovery();
    return true;
  }
  /** The process has exited for good, and the stream has yet to say so. Not for a session that somebody settled: T3 reports no exit
   * for one, so a message kept for it would wait until the deadline. */
  const exited = () => { const s = handle?.state(); return s?.kind === 'ended' && !s.resumable && s.reason !== 'settled'; };
  function cancelRetries() {
    recovery?.cancel(); recovery = undefined;
    cancelRetry?.cancel(); cancelRetry = undefined;
    streamRetry?.cancel(); streamRetry = undefined;
    owedTimer?.cancel(); owedTimer = undefined;
    stopLook?.cancel(); stopLook = undefined;
  }
  function scheduleRecovery() {
    if (recovery || stopped || !handle || known()?.state === 'ended') return;
    recovery = clock.timer(backoff(recoveryAttempts++), () => {
      recovery = undefined;
      void serial(reconcile).catch(scheduleRecovery);
    });
  }
  // Kept in memory: after a restart the backend gets the whole time again.
  const unconfirmed = new Map<string, { waited: number; since?: number }>();
  /** Counts the time between two answers of a backend that cannot tell whether
   * an input arrived. True when that has taken too long. */
  function waitedOut(key: string, error: unknown): boolean {
    const wait = unconfirmed.get(key) ?? { waited: 0 }, now = clock.now();
    if (!unresolved(error)) { wait.since = undefined; return false; }
    if (wait.since !== undefined) wait.waited += Math.max(0, Math.min(now - wait.since, UNCONFIRMED_STEP_MS));
    wait.since = now; unconfirmed.set(key, wait);
    if (wait.waited < UNCONFIRMED_MS) return false;
    unconfirmed.delete(key); return true;
  }
  /** Inside a transaction: fails inputs that may not have arrived, with one note to the requester. */
  function failUnconfirmed(key: string, rows: InputRow[], what: string, refusedReason?: string) {
    const current = job(), id = `vl.nt.${jobId}.unconfirmed.${key}`;
    const text = refusedReason !== undefined
      ? `${what} may or may not have reached the agent: the send got no answer, and the session no longer has the permissions of its job (${refusedReason}), ` +
        'so the launcher does not go on with it. Settle or cancel the job, and launch again if the work is still needed.'
      : `${what} may not have reached the agent: the send got no answer, ` +
        'and for 10 minutes the launcher could not find out what became of it. If it is still needed, send it again.';
    outbox.enqueue('send', id, { idempotency_key: id, kind: 'message', thread_id: current.threadId, in_reply_to: current.launchMessageId,
      recipients: [current.requester], priority: 'wake_idle', content: { text } }, jobId);
    for (const row of rows) receipt(row.deliveryId, 'failed', 'unconfirmed');
    ledger.markInputs(rows.map(r => r.deliveryId), { state: 'failed' });
    if (refusedReason !== undefined) log.warn('session input refused: the session has other permissions', { jobId, inputs: rows.length, unconfirmed: true });
    else log.warn('session input stayed unconfirmed', { jobId, inputs: rows.length });
  }
  function sendingBatches(): Map<string, InputRow[]> {
    const batches = new Map<string, InputRow[]>();
    for (const row of ledger.inputs(jobId, ['sending'])) {
      const key = row.batchId!;
      batches.set(key, [...(batches.get(key) ?? []), row]);
    }
    return batches;
  }
  function failUnconfirmedBatch(batchId: string, rows: InputRow[], refusedReason?: string) {
    ledger.tx(() => {
      failUnconfirmed(batchId, rows, `Message ${rows.map(r => r.messageId).join(', ')}`, refusedReason);
      store.set('awaitingTurn', awaitingNow() === '1' || ledger.inputs(jobId, ['sent']).length > 0 ? '1' : '0');
    });
    // After a restart the lane may wait for the turn of this input. None comes.
    if (!ledger.inputs(jobId, ['sent']).length) recovering = false;
  }
  /** Nothing goes to a session that has lost the permissions of its job. What waits for it would wait until the deadline. */
  function refuseInputs(reason: string, sending: InputRow[] = []) {
    const rows = [...sending, ...ledger.inputs(jobId, ['buffered'])], awaiting = awaitingNow();
    if (!rows.length) return;
    ledger.tx(() => {
      for (const row of rows) receipt(row.deliveryId, 'failed', `the session no longer has the permissions of its job (${reason}), so nothing is sent to it; settle or cancel the job, and launch again if the work is still needed`);
      ledger.markInputs(rows.map(r => r.deliveryId), { state: 'failed' });
      if (sending.length) store.set('awaitingTurn', awaiting);
    });
    log.warn('session input refused: the session has other permissions', { jobId, inputs: rows.length });
  }
  /** Why the launch call failed. Its session, if there is one, is ended and never comes. */
  const launchFailed = (): string | undefined => { const saved = ledger.kv('launch-failure').get(jobId); return saved === undefined ? undefined : (JSON.parse(saved) as { reason: string }).reason; };
  /** The stream has read nothing yet, and the input of the launch message is open: the turn of the launch prompt is owed, whatever the session does by now. */
  const firstOwed = () => !job().turnCursor && ledger.inputs(jobId, ['sent']).some(r => r.messageId === job().launchMessageId);
  const awaitingNow = () => ['turn_running', 'waiting_approval', 'starting'].includes(job().sessionKind ?? '') ? '1' : '0';
  const cap = Math.min(MAX_TURN_INPUT_BYTES, deps.caps.maxInputBytes ?? Infinity);
  // Each continuation must fit its quote prefix plus one four-byte UTF-8 character.
  if (!Number.isSafeInteger(cap) || cap < 6) throw new Error('invalid backend input cap');
  type StoredBatch = {
    input: TurnInput & { batchId: string }; parts: Record<string, number>;
    // Native sends can each create a distinct future turn. The send-time
    // counter alone cannot distinguish those batches, nor an active successor
    // from unread completions. Keep ownership alongside the durable payload.
    targetTurnSeq?: number; targetTurnId?: string;
  };
  function storedBatch(row: InputRow): StoredBatch | undefined {
    const saved = row.batchId && store.get(`batch:${row.batchId}`);
    return saved ? JSON.parse(saved) as StoredBatch : undefined;
  }
  function parts(row: InputRow): string[] | undefined {
    const saved = store.get(`parts:${row.deliveryId}`);
    return saved === undefined ? undefined : JSON.parse(saved) as string[];
  }
  function position(id: string) { return Number(store.get(`part:${id}`) ?? 0); }
  function inputItem(row: InputRow): TurnInput['items'][number] {
    const chunks = parts(row), part = position(row.deliveryId);
    return { deliveryId: chunks ? `${row.deliveryId}.part.${part + 1}` : row.deliveryId,
      messageId: row.messageId, from: row.sender, text: chunks ? chunks[part] : row.text, attachments: [] };
  }
  async function sendBatch(rows: InputRow[], mode: SendMode, replay = false) {
    if (!handle || rows.length === 0 || stopped) return;
    const ids = rows.map(r => r.deliveryId);
    const items = rows.map(inputItem);
    const batchId = replay ? rows[0].batchId! : hash(items.map(i => i.deliveryId).sort().join('\n'));
    // Persist the actual ordered payload: ledger insertion order differs from
    // send order when holds have been prepended. Fragment ids stay backend-local;
    // hub metadata and receipts always use the original opaque hub ids.
    const saved = replay ? store.get(`batch:${batchId}`) : undefined;
    const batch: StoredBatch = saved ? JSON.parse(saved) as StoredBatch : {
      input: { batchId, items }, parts: Object.fromEntries(rows.filter(r => parts(r)).map(r => [r.deliveryId, position(r.deliveryId) + 1])),
    };
    if (!replay && mode === 'queue') {
      const queuedTargets = pending().filter(r => r.mode === 'queue')
        .map(r => storedBatch(r)?.targetTurnSeq ?? (r.turnSeq ?? job().turns) + 2);
      batch.targetTurnSeq = Math.max(job().turns + 1, ...queuedTargets) + 1;
    }
    if (!replay && mode === 'steer') {
      const state = handle.state();
      if (state.kind === 'turn_running' && state.turnId) batch.targetTurnId = state.turnId;
    }
    if (!replay) ledger.tx(() => {
      ledger.markInputs(ids, { state: 'sending', mode, batchId, turnSeq: job().turns });
      store.set(`batch:${batchId}`, JSON.stringify(batch));
      if (mode !== 'queue') store.set('awaitingTurn', '1');
    });
    // The optional structural field is consumed by t3's existing T3TurnInput seam.
    const input = batch.input;
    let result: SendResult;
    try { result = await handle.send(input, mode); }
    catch (error) {
      if (jobOver) return;
      // A deterministic pre-dispatch refusal is not uncertain backend I/O:
      // retrying the same batch would block the lane forever.
      if (inputRefused(error)) { await rejectTooLarge(rows, mode, replay, error); return; }
      if (error instanceof SessionRefused) {
        if (error.unconfirmed) { failUnconfirmedBatch(batchId, rows, error.message); refuseInputs(error.message); return; }
        refuseInputs(error.message, rows); return;
      }
      if (waitedOut(batchId, error)) {
        failUnconfirmedBatch(batchId, rows);
        return; // reconcile goes on with the next input.
      }
      scheduleRecovery(); throw error;
    }
    if (jobOver) return; // Its deadline came first, and the inputs have their receipts.
    unconfirmed.delete(batchId);
    sendGeneration++;
    ledger.tx(() => {
      // A steer may race a backend turn boundary. Native starts also need
      // their actual identity: an earlier initial completion can be unread
      // after adoption before the first lane attachment. Persist the result
      // before the serialized completion handler can commit, including retries.
      if (result.turnId && (mode === 'steer' || mode === 'start' && job().backend === 'codex-app-server')) batch.targetTurnId = result.turnId;
      store.set(`batch:${batchId}`, JSON.stringify(batch));
      ledger.markInputs(ids, { state: 'sent' });
      for (const [id, part] of Object.entries(batch.parts)) store.set(`part:${id}`, String(part));
      if (mode === 'start') ledger.updateJob(jobId, { sessionKind: 'turn_running', parkedAt: null });
    });
    startPump();
  }
  // The backend refused the batch before dispatch (e.g. serialized/quoted
  // command too long, or a batch shim rejecting line breaks). A batch of
  // several inputs is split: the first is retried alone and the rest go back
  // to the buffer. A single input that still cannot be sent fails with its
  // receipt (and any fixed refusal text), and dispatch continues with the next.
  async function rejectTooLarge(rows: InputRow[], mode: SendMode, replay: boolean, error: Error) {
    const awaiting = awaitingNow() === '1' || ledger.inputs(jobId, ['sent']).length > 0 ? '1' : '0';
    const code = error.message;
    const detail = error.cause instanceof CommandRefusedError ? error.cause.message : undefined;
    if (rows.length > 1) {
      const first = rows[0];
      ledger.tx(() => {
        ledger.markInputs(rows.map(r => r.deliveryId), { state: 'buffered', mode: null, batchId: null, turnSeq: null });
        store.set('awaitingTurn', awaiting);
      });
      log.warn('backend refused a batch; splitting it', { jobId, inputs: rows.length, reason: code, ...(detail ? { detail } : {}) });
      if (replay) {
        if (!ledger.inputs(jobId, ['sent']).length) recovering = false;
        return;
      }
      // While the batch was refused the job can have been cancelled, or its session have exited. Nothing awaits between this look and the send.
      if (heldBack() || deps.stopping?.aborted || exited()) return;
      await sendBatch([ledger.inputs(jobId, ['buffered']).find(r => r.deliveryId === first.deliveryId)!], mode);
      return;
    }
    ledger.tx(() => {
      receipt(rows[0].deliveryId, 'failed', detail ? `${code}: ${detail}` : code);
      ledger.markInputs([rows[0].deliveryId], { state: 'failed' });
      store.set('awaitingTurn', awaiting);
    });
    if (!ledger.inputs(jobId, ['sent']).length) recovering = false;
    log.warn('backend refused an input', { jobId, reason: code, ...(detail ? { detail } : {}) });
    // reconcile releases any held completion and re-drives the buffer itself.
    if (!replay) await flush(mode);
  }
  // Dispatch from a completion or exit. A failure is already queued for
  // recovery, so it must not also tear down the turn stream.
  async function drive(mode: SendMode = 'start') {
    try { await flush(mode); }
    catch { log.warn('session lane dispatch failed; retrying', { jobId }); scheduleRecovery(); }
  }
  async function flush(mode: SendMode) {
    // While the launcher stops nothing new goes to the backend: the input stays for the next start.
    if (recovering || owed || blocked(mode) || deps.stopping?.aborted || heldBack() || exited()) return;
    const buffered = ledger.inputs(jobId, ['buffered']).filter(row => {
      if (mode === 'start') return true;
      // Holds join the next non-hold turn batch, including a native queue,
      // while a steer must leave both holds and launcher-queued rows alone.
      const intent = store.get(`plan:${row.deliveryId}`);
      return mode === 'steer' ? intent === 'steer' : intent === 'queue-native' || row.priority === 'hold';
    });
    // Holds may join a turn batch, but never initiate one by themselves.
    if (!buffered.some(r => r.priority !== 'hold')) return;
    const ordered = [...buffered.filter(r => r.priority === 'hold'), ...buffered.filter(r => r.priority !== 'hold')];
    const selected: InputRow[] = [];
    let bytes = 0;
    for (const row of ordered) {
      const size = Buffer.byteLength(inputItem(row).text) + (selected.length ? 2 : 0);
      if (bytes + size > cap) break;
      bytes += size; selected.push(row);
    }
    if (selected.length) await sendBatch(selected, mode);
  }
  // idle.wrapup_turn: one durable wrap-up turn before an idle settle. Its
  // final text (redacted) becomes the succeeded summary; the settle follows
  // its completion. The deadline settle never waits for it.
  type Wrapup = { state: 'sent' | 'done'; extra: Record<string, unknown>; summary?: string };
  const wrapup = (): Wrapup | undefined => { const w = store.get('wrapup'); return w ? JSON.parse(w) as Wrapup : undefined; };
  let wrapupSure = false; // This process has the backend's answer to the prompt.
  const wrapupUnsure = () => !wrapupSure && wrapup()?.state === 'sent';
  let wrapupUntil: number | undefined, wrapupFailures = 0; // Until when its turn can still come, and how often a backend that answers did not take it.
  const sendWrapup = (to: SessionHandle) => to.send({ items: [{ deliveryId: `vl-wrapup-${jobId}`, messageId: '', from: deps.self, text: WRAPUP_PROMPT, attachments: [] }],
    batchId: hash(`wrapup\n${jobId}`) } as TurnInput, 'start');
  function wrapupRuns() {
    ledger.updateJob(jobId, { sessionKind: 'turn_running', parkedAt: null });
    wrapupSure = true; // Behind that write: when it fails, the prompt goes out again and finds its turn.
    sendGeneration++; startPump();
  }
  function noWrapup(extra: Record<string, unknown>) {
    log.warn('wrap-up turn not sent; settling without it', { jobId });
    ledger.tx(() => { store.set('wrapup', JSON.stringify({ state: 'done', extra } satisfies Wrapup)); store.set('awaitingTurn', awaitingNow()); });
  }
  async function startWrapup(extra: Record<string, unknown>): Promise<boolean> {
    if (!handle) return false;
    // The end gives way to that turn: a message that comes behind a restart must not be refused for it.
    ledger.tx(() => { store.set('wrapup', JSON.stringify({ state: 'sent', extra } satisfies Wrapup)); store.set('awaitingTurn', '1'); store.delete('ending'); });
    try { await sendWrapup(handle); }
    catch (error) {
      if (jobOver || !neverSent(error)) return true; // The agent may have it: wrapupAgain finds out.
      noWrapup(extra); return false;
    }
    if (!jobOver) wrapupRuns();
    return true;
  }
  /** The backend may not have the prompt: its answer was lost, or the launcher died. It goes out once more under its id, and the
   * backend finds out whether it had it, as for any other input. Never throws for the backend, so that the lane goes on. True: ask again later. */
  async function wrapupAgain(to: SessionHandle): Promise<boolean> {
    const w = wrapup();
    if (!w || !wrapupUnsure() || exited()) return false;
    if (closing()) return true; // The backend can still refuse that end.
    let result: SendResult | undefined, failure: unknown;
    try { result = await sendWrapup(to); } catch (error) { failure = error; }
    if (jobOver) return false;
    const recorded = !!result?.turnId && store.get(`turn:${hash(result.turnId)}`) !== undefined; // An older launcher noted the end of that turn apart.
    // ACP, which has no session after a restart, notes an input before it starts the turn: a write that fails between leaves an id without a turn.
    if (result?.turnId && !recorded && deps.caps.resume !== 'none') { wrapupRuns(); return false; }
    const tooLong = failure !== undefined && waitedOut('wrapup', failure);
    if (unresolved(failure)) { if (!tooLong) return true; }
    else if (!recorded && !neverSent(failure)) {
      if (ledgerFailure(failure)) return true;
      const now = await to.activity().catch(error => error instanceof SessionKept ? 'kept' as const : undefined);
      if (jobOver) return false;
      if (!now) return true; // The backend is away.
      if (now !== 'kept' && now.turnRunning) {
        if (result) { wrapupRuns(); return false; }
        return true; // The backend says a turn still runs; keep waiting for it.
      }
      // Do not count a failed ledger write as a refusal of the backend.
      if (failure !== undefined) { try { store.set('wrapup', JSON.stringify(w)); } catch { return true; } }
      // Paseo sends an input at most once and cannot tell whether that arrived. If it did, the stream gives its turn soon.
      wrapupUntil ??= clock.now() + UNREAD_MS;
      // After an error the prompt can have arrived all the same, and only the next try finds out.
      if (now !== 'kept' && (result ? clock.now() < wrapupUntil : ++wrapupFailures < 3)) return true;
    }
    noWrapup(w.extra);
    if (!ledger.inputs(jobId, ['sent']).length) recovering = false; // No turn comes, so what waits is sent.
    return false;
  }
  /** Whether the end waits for a turn that has ended and that the stream has yet to give. The first answer of the backend starts
   * the 10 s: throws while there is none, as the session cannot be ended then either. */
  async function unread(ended: Ended): Promise<boolean> {
    if (unrecorded) return false;
    const orderly = ended === 'settled' || ended === 'deadline' || ended === 'idle_wrapup';
    // Until its session is back nobody can say whether the last turn has ended. A cancel does not wait for that.
    if (!handle) {
      if (!orderly || kept || launchFailed() !== undefined) return false; // Behind a failed launch no turn comes.
      if (job().state === 'launching' && deps.launchPrompted?.()) {
        launchWaitUntil ??= clock.now() + LAUNCH_SETTLE_WAIT_MS;
        return clock.now() < launchWaitUntil;
      }
      return deps.caps.resume !== 'none' && job().sessionRef !== null && (store.get('awaitingTurn') === '1' || firstOwed());
    }
    if (ended === 'idle_wrapup' && wrapup()?.state === 'sent') return false; // That end gives way to the wrap-up turn.
    if (promptOpen) {
      // The turn of a launch prompt whose answer was lost. The stream would send the prompt again, so it stays off until this is known.
      if (!orderly || !handle.promptTaken || unreadUntil !== undefined && clock.now() >= unreadUntil) return false;
      let taken: boolean;
      try { taken = await handle.promptTaken(); }
      catch (error) {
        if (error instanceof SessionRefused || error instanceof SessionKept) return false;
        if (!unresolved(error)) throw error;
        unreadUntil ??= clock.now() + UNREAD_MS; return true;
      }
      if (jobOver) return false;
      if (!taken) { ending!.neverRan = true; return false; }
      store.set('awaitingTurn', '1'); promptOpen = false;
    }
    // A stream that failed may have failed on that turn. One that is still reading it holds up an orderly end, but no cancel.
    const sure = recovering || missed;
    if (!sure && !((streamBroken || orderly) && store.get('awaitingTurn') === '1')) return false;
    if (unreadUntil !== undefined && clock.now() >= unreadUntil) return false;
    startPump();
    let running = false;
    // Asked, not read from state(): behind a restart that can still name a turn which has ended.
    try { const a = await handle.activity(); running = a.turnRunning || a.openApprovals > 0; }
    catch { await handle.interrupt('settle'); } // Codex can refuse to resume a session that it still lets the launcher end.
    if (jobOver || running && !sure) return false;
    unreadUntil ??= clock.now() + UNREAD_MS;
    return true;
  }
  /** Ends the job. Throws when the backend refuses, and the session goes on. When the ledger
   * fails, before the session is over or after it, the lane goes on with the end by itself. */
  async function end(mode: SettleMode, ended: Ended, extra: Record<string, unknown> = {}) {
    if (jobOver) return;
    try {
      begun();
      // The backend may have ended the session for a stored end: whatever overtakes that one, the session is not opened again.
      const stored = store.get('ending') !== undefined;
      // The first end counts. An idle end gives way to a stronger end (cancel, settle, deadline, expired, requester_retired), never to another idle end or process exit.
      const again = ending !== undefined && (ending.result !== undefined || ended !== 'cancel' && (ending.ended !== 'idle_wrapup' || ended === 'idle_wrapup' || ended === 'session_exited'));
      if (!ending && !certain()) unreadUntil = undefined; // That of a cancel which was refused since the last look, or can still be.
      if (!again && ended !== 'cancel') ending = { ...(ending?.launching ? { launching: true } : {}), ...(ending?.accepted ? { accepted: true } : {}), mode, ended, extra };
      holdPrompt();
      if (job().state !== 'ended') adopt();
      // The stream that reports the exit has given all turns before it, and endNow() has already checked unread('cancel').
      if (ended !== 'session_exited' && ended !== 'cancel' && !ending!.result && await unread(hasCancel() ? 'cancel' : ended)) waitUnread();
      else if (!jobOver) await finishEnd(again || stored);
    } catch (error) {
      if (!ending) {
        // A stored cancel goes on. One that is only queued does not: it can be refused.
        let cancelled = false;
        try { cancelled = store.get('cancel') !== undefined; } catch { endLater(); } // The next try can tell.
        if (!cancelled) throw error;
      }
      endLater();
    }
  }
  async function finishEnd(again: boolean) {
    if (job().state === 'ended') { ending = undefined; return; }
    let e = begun();
    // A stored or queued cancel decides how the job ends: it overtakes any other end, pushes nothing and starts no wrap-up turn.
    // Behind the end of the session that is decided below, when the end is recorded.
    if (!e?.result && e?.ended !== 'cancel' && hasCancel()) e = { ...e, mode: 'cancel', ended: 'cancel', extra: {} };
    if (!e) return;
    const { mode, ended, extra } = e;
    const asks = !e.result && mode === 'wrapup' && ended === 'idle_wrapup' && job().input.idle?.wrapup_turn === true, w = asks ? wrapup() : undefined;
    const running = () => { if (again) store.delete('ending'); ending = undefined; startPump(); scheduleRecovery(); };
    if (w?.state === 'sent' && handle) { running(); return; } // the wrap-up turn is still running
    await endWait(again);
    const asked = !jobOver && asks && !w && !hasCancel() && !(stopped && deps.caps.resume === 'none') && await startWrapup(extra);
    if (isOver()) return; // Its deadline came meanwhile, and nothing opens it again.
    if (asked) { running(); return; }
    if (!e.result) {
      ledger.tx(() => {
        if (!handle && job().state === 'launching') e.launching = true;
        if (!handle && job().state === 'accepted') e.accepted = true;
        ledger.updateJob(jobId, { state: 'settling' });
        store.set('ending', JSON.stringify(e));
        // A turn that is still held, as it would be posted: the backend does not give it again once the session is over. It is not
        // recorded yet, because the backend can refuse this end, and then the turn waits for its message again.
        if (unrecorded) store.set('held', JSON.stringify({ ev: { ...unrecorded.ev, finalText: turnReply(job(), 0, unrecorded.ev, [], redactText, false).req.content.text }, cursor: unrecorded.cursor }));
        if (e.ended === 'cancel' && store.get('cancel') === undefined) store.set('cancel', job().requester);
      });
      ending = e;
      try { e.result = await handle?.settle(mode).catch(error => { if (error instanceof SessionKept) return { workspaceKept: true }; throw error; }); }
      catch (error) {
        // The session can be over all the same: a backend notes that in the ledger too, and its answer can be lost.
        const state = handle!.state();
        let goesOn = !again && !(error instanceof SettleUnfinished) && !(state.kind === 'ended' && (state.reason === 'settled' || !state.resumable));
        // Not a job that ended at its deadline meanwhile.
        if (goesOn) try { ledger.tx(() => { store.delete('ending'); store.delete('held'); if (job().state === 'settling') ledger.updateJob(jobId, { state: 'running' }); }); } catch { goesOn = false; }
        if (goesOn) {
          ending = undefined;
          startPump(); // It may have the launch prompt to send.
          scheduleRecovery(); // Input that waited behind the text is sent after all, and an interrupt that the end was to answer goes out.
        }
        throw error;
      }
      if (e.result) {
        endBroken = undefined; cancelAttempts = 0;
        if (e.result.summary) e.result = { ...e.result, summary: redactText(e.result.summary).text };
        try { store.set('ending', JSON.stringify(e)); } catch { /* It is in memory, and the next try stores it. */ }
      }
      if (jobOver) return;
      await endWait(true);
    }
    const result = e.result ?? { workspaceKept: true };
    // Look again directly before deliver() so a cancel that arrived during settle() stops the push and ends as cancelled.
    // A branch that is pushed cannot be taken back: the job then ends as it was to end, and says so.
    const checkRemote = recoveredDeliver && e.pushed === undefined && !!job().input.deliver?.push_branch;
    let final = hasCancel() && e.ended !== 'cancel' && !e.pushed && !checkRemote ? { ...e, mode: 'cancel' as const, ended: 'cancel' as const, extra: {} } : e;
    if (final.pushed === undefined) {
      if (job().input.deliver?.push_branch && !['cancel', 'expired', 'requester_retired', 'session_exited'].includes(final.ended)) {
        // Nobody takes a push back. So it waits for a cancel that was sent while no launcher ran, and a launcher that started behind the
        // deadline pushes nothing: the hub may take no post about it any more. Whether the killed launcher has pushed is asked all the same.
        const late = (deps.startedAt ?? 0) >= job().deadlineAt, hold = late ? undefined : deps.hubUnread?.();
        const ac = deliverStop = new AbortController();
        if (hasCancel()) ac.abort();
        let res: { pushed: boolean; started?: boolean } = { pushed: false };
        try {
          if (checkRemote || !late && !hold) res = await deps.deliver(job(), result, { signal: ac.signal, ...(checkRemote ? { checkRemote: true, checkOnly: late || !!hold || hasCancel() } : {}) });
        } finally {
          if (deliverStop === ac) deliverStop = undefined;
        }
        if (jobOver) return;
        if (late && !res.pushed && !hasCancel()) log.warn('launch branch not pushed', { jobId, reason: 'the launcher started after the deadline' });
        // The end is stored, and the lane is free for that cancel meanwhile.
        if (hold && !res.pushed && !hasCancel()) { heldPush ??= hold.then(() => serial(endNow)).catch(() => {}); return; }
        recoveredDeliver = false;
        // Only a cancel outweighs a push that failed. When it stopped the push before that started, e does not say so: the cancel can
        // still be refused, and then the branch is pushed after all.
        const cancelled = !res.pushed && hasCancel();
        if (cancelled) final = { ...e, mode: 'cancel', ended: 'cancel', extra: {}, pushed: false };
        if (!cancelled || res.started) e.pushed = res.pushed;
        if (res.pushed) try { store.set('ending', JSON.stringify(e)); } catch { /* It is in memory, and the next try stores it. */ }
      } else {
        final.pushed = false;
      }
    }
    if (!isOver()) recordEnd(final, result);
  }
  /** The end of the job, its result and its receipts, in one commit. */
  function recordEnd(e: Ending, result: SettleResult) {
    const { ended, extra } = e;
    ledger.tx(() => {
      const inputs = pending();
      for (const row of inputs) receipt(row.deliveryId, 'failed', e.neverRan && row.messageId === job().launchMessageId ? 'the launch instructions never ran' : 'session_ended');
      ledger.markInputs(inputs.map(r => r.deliveryId), { state: 'failed' });
      ledger.updateJob(jobId, { sessionKind: 'ended' });
      // Its launch was already claimed; only this mark lets a later start of the launcher stop the agent.
      // So it is behind a failed launch whose session was found: the call that ends it can still be out.
      const refusal = launchFailed();
      if (!handle && !e.result && (refusal !== undefined || job().sessionRef === null && (e.launching || job().state === 'launching'))) markPending(jobId, deps);
      else if (!handle && !e.result && job().sessionRef === null && e.accepted) clearPending(jobId, deps);
      if (ended === 'expired' || ended === 'session_exited') deps.jobs.report(jobId, 'failed', { ...extra, error: ended });
      else if (ended === 'requester_retired') deps.jobs.report(jobId, 'cancelled', { reason: ended });
      else if (ended !== 'cancel' && refusal !== undefined) deps.jobs.report(jobId, 'failed', { error: 'backend_error', reason: refusal }); // Nothing ran that a settle could end.
      else if (ended === 'cancel') deps.jobs.report(jobId, 'cancelled', { branch: result.branch ?? job().branch, head_sha: result.headSha, workspace_kept: result.workspaceKept });
      else deps.jobs.report(jobId, 'succeeded', {
        ...extra, ended, turns: job().turns, branch: result.branch ?? job().branch, head_sha: result.headSha,
        commits: result.commits ?? [], pushed: e.pushed ?? false, summary: redactText(wrapup()?.summary ?? result.summary ?? '').text,
        ...(ended === 'idle_wrapup' ? { quiescence: extra.quiescence ?? (deps.caps.backgroundTasks === 'observable' ? 'proven' : 'assumed') } : {}),
      });
      store.delete('ending'); store.delete('cancel');
    });
    over();
  }
  /** After the commit that ended the job. */
  function over() {
    ending = undefined; launchWaitUntil = undefined; jobOver = true; endBroken = undefined;
    cancelRetries();
    controller?.abort(); deps.onEnded(jobId);
  }
  async function expire() {
    if (stopped || jobOver || job().state === 'ended') return;
    // Without its file the text needs no wait. A ledger that keeps refusing it must not keep the job.
    try { await endWait(true); } catch (error) { if (expiries++ < 3) throw error; }
    if (jobOver) return;
    const e = begun();
    if (heldPush && deps.hubUnread?.() && !hasCancel()) log.warn('launch branch not pushed', { jobId, reason: 'the hub could not be read before the deadline' });
    if (e?.result) recordEnd(hasCancel() && !e.pushed ? { ...e, mode: 'cancel', ended: 'cancel', extra: {} } : e, e.result); // The session is over, so its end is known.
    else {
      ledger.tx(() => {
        // The agent may still run: retryPending settles the session when its backend answers again.
        // A job that was 'accepted' when its end began was never started, so it gets no pending mark.
        if ((job().state === 'accepted' || e?.accepted) && job().sessionRef === null) clearPending(jobId, deps);
        else markPending(jobId, deps);
        if (hasCancel()) deps.jobs.report(jobId, 'cancelled', { branch: job().branch, workspace_kept: true });
        else deps.jobs.report(jobId, 'failed', unknownEnd(job()));
        store.delete('ending'); store.delete('cancel');
      });
      log.warn('session given up at its deadline', { jobId, backend: job().backend });
      over();
    }
    letGo?.(); // What waits behind a call to the backend finds the job over.
  }
  async function control(c: 'interrupt' | 'settle' | 'extend', from: string) {
    if (!authorized(from) || stopped || job().state === 'ended') return;
    if (c === 'interrupt') { if (noTurnYet()) stopLater('stop', { command: c, state: 'claimed', turnSeq: job().turns }); else await handle!.interrupt('requested'); }
    else if (c === 'settle') await end('requested', 'settled');
    else activity();
  }
  /** How long an upload may take before the job is settled for its deadline. */
  const spare = () => job().deadlineAt - (deps.deadlineMarginMs ?? 0) - UPLOAD_SPARE_MS - clock.now();
  function startUpload(ev: Finished, cursor: string): Upload {
    const limit = new AbortController(); let alarm: ReturnType<Clock['timer']> | undefined;
    // A cancel can also wait in the ingress, behind a message that waits for this lane.
    if (cancelling || hasCancel()) limit.abort();
    return {
      ev, cursor, signal: AbortSignal.any([limit.signal, controller?.signal, deps.stopping].filter(s => s !== undefined)),
      end() { limit.abort(); },
      endsIn(ms) { alarm?.cancel(); alarm = clock.timer(Math.min(2_147_483_647, ms), () => limit.abort()); }, // Node takes no longer delay.
      close() { alarm?.cancel(); this.place?.leave(); upload = undefined; },
    };
  }
  /** Records a finished turn with its reply and the receipts of its input. False: it was recorded before. */
  async function finish(ev: Finished, cursor: string): Promise<boolean> {
    const current = job(), n = current.turns + 1;
    const inputs = ledger.inputs(jobId, ['sent', 'sending']).filter(r => {
      // One whose answer was lost was taken for sure only when the backend names it.
      if (r.state === 'sending') return ev.consumed.includes(inputItem(r).deliveryId);
      const batch = storedBatch(r);
      if (batch?.targetTurnId) return batch.targetTurnId === ev.turnId;
      if (batch?.targetTurnSeq !== undefined) return batch.targetTurnSeq === n;
      // Older ledgers and backends without turn identity retain the
      // counter rule; new native queue batches have distinct targets.
      return r.turnSeq !== null && (r.mode === 'queue' ? r.turnSeq < n - 1 : r.turnSeq <= n - 1);
    });
    const continuing = inputs.filter(r => {
      const chunks = parts(r), sent = r.state === 'sending' ? storedBatch(r)?.parts[r.deliveryId] : undefined;
      return chunks && (sent ?? position(r.deliveryId)) < chunks.length;
    });
    const consumed = inputs.filter(r => !continuing.includes(r));
    const ids = consumed.map(r => r.deliveryId);
    let unattached = upload?.signal.aborted ?? false;
    let reply = turnReply(current, n, ev, consumed.map(r => r.messageId), redactText, !unattached);
    // Upload outside the synchronous transaction. A crash here may orphan a
    // content-addressed blob, but can never publish a reply without its turn row.
    if (uploaded) reply.req.attachments = [uploaded.attachment];
    else if (reply.file) {
      const bytes = reply.file, began = clock.now(), { signal } = upload ??= startUpload(ev, cursor);
      upload.endsIn(Math.max(UPLOAD_LEAST_MS, Math.min(UPLOAD_LIMIT_MS, spare())));
      try {
        // The lane and the reply wait for this. The tries outlast a restart of the hub.
        const blob = await retryHub(() => deps.hub.putBlob(bytes, 'text/markdown', signal).catch((err: unknown) => {
          throw clock.now() - began < UPLOAD_RETRY_MS ? err : new Error('upload took too long');
        }), { attempts: 8, clock, signal, maxWaitMs: 30_000 });
        // SendRequest attachments omit server-owned proof. sha256_verified and integrity stay on the BlobRef only.
        const attachment: NonNullable<SendRequest['attachments']>[number] = {
          sha256: blob.sha256, size: blob.size, media_type: 'text/markdown', name: `turn-${n}.md`,
        };
        if (blob.blob_id) {
          attachment.blob_id = blob.blob_id;
          attachment.expires_at = blob.expires_at ?? null;
        }
        if (blob.retention_class) attachment.retention_class = blob.retention_class;
        reply.req.attachments = [attachment];
        const ends = Math.min(began + UPLOAD_LIFE_MS, blob.expires_at ? Date.parse(blob.expires_at) : Infinity);
        uploaded = { turnId: ev.turnId, sha256: sha256(bytes), until: ends - 60_000, attachment };
      } catch {
        unattached = true;
        reply = turnReply(current, n, ev, consumed.map(r => r.messageId), redactText, false);
      }
    }
    let fresh = false;
    ledger.tx(() => {
      fresh = ledger.recordTurn(jobId, ev.turnId, ev.outcome);
      if (fresh) {
        outbox.enqueue('send', reply.req.idempotency_key, reply.req, jobId);
        for (const id of ids) receipt(id, 'processed');
        ledger.markInputs(ids, { state: 'consumed' });
        ledger.markInputs(continuing.map(r => r.deliveryId), { state: 'buffered', mode: null, batchId: null, turnSeq: null });
        store.set(`turn:${hash(ev.turnId)}`, String(n));
        const outstandingTurn = ledger.inputs(jobId, ['sending', 'sent']).some(r => r.mode === 'queue' || !!storedBatch(r)?.targetTurnId);
        ledger.updateJob(jobId, { turns: n, lastActivityAt: clock.now(), sessionKind: outstandingTurn ? 'turn_running' : 'idle' });
        store.set('awaitingTurn', outstandingTurn ? '1' : '0');
        // With the turn, which the stream does not give again. The text is no summary of what comes behind it.
        const w = wrapup();
        if (w) store.set('wrapup', JSON.stringify({ ...w, state: 'done', summary: w.state === 'sent' && !pending().length ? prefix(reply.req.content.text, 4096) : undefined }));
      }
      ledger.updateJob(jobId, { turnCursor: cursor });
      if (store.get('held') !== undefined) store.delete('held');
    });
    unrecorded = unreadUntil = undefined; missed = false;
    if (unattached) log.warn('turn text attachment upload failed', { jobId });
    held = false;
    if (fresh) owed = false;
    if (fresh && job().sessionKind === 'idle') recovering = false;
    if (fresh && JSON.stringify([...ev.consumed].sort()) !== JSON.stringify([...ids].sort())) log.warn('turn consumed mismatch', { jobId, turn: n });
    return fresh;
  }
  /** Forgets the finished upload unless it is that of this turn and can still be used. */
  function checkUploaded(ev: Finished) {
    if (uploaded && (uploaded.turnId !== ev.turnId || !(clock.now() < uploaded.until) || uploaded.sha256 !== sha256(sentText(ev.finalText, redactText)))) uploaded = undefined;
  }
  /** Records the finished turn that the lane has in its hands, before the session ends. A long text that
   * is not uploaded yet goes out without its file. A turn that is held for an unsure input stays held
   * unless `last` says that nothing is sent any more. */
  async function endWait(last: boolean): Promise<boolean> {
    if (last && !unrecorded) { // One that a launcher stored before it died, and that the stream did not give again.
      const saved = store.get('held');
      if (saved !== undefined) unrecorded = JSON.parse(saved) as { ev: Finished; cursor: string };
    }
    if (!unrecorded || held && !last) return false;
    const { ev, cursor } = unrecorded;
    if (!upload) checkUploaded(ev);
    if (!uploaded) (upload ??= startUpload(ev, cursor)).end();
    try { await finish(ev, cursor); } finally { upload?.close(); }
    return true;
  }
  // A fenced completion returns its release, wrapped: an async function would
  // otherwise adopt the promise and block the serial chain reconcile needs.
  async function event(ev: TurnEvent, cursor: string): Promise<{ released: Promise<void> } | undefined> {
    if (ev.type === 'turn_finished') unrecorded = { ev, cursor };
    if (stopped || job().state === 'ended') return;
    if (ev.type === 'turn_finished') {
      // What was sent while the text waited is for a later turn. Once nothing is sent any more, nobody asks what became of the batch.
      if (!upload && uncertain() && !store.get(`turn:${hash(ev.turnId)}`) && !certain() && !exited()) {
        // The completion may have consumed the uncertain batch. Hold it,
        // unprocessed, until reconcile restores that batch to `sent`.
        held = true;
        if (!fence) { let release!: () => void; fence = { promise: new Promise<void>(r => { release = r; }), release }; }
        scheduleRecovery();
        return { released: fence.promise };
      }
      if (store.get(`turn:${hash(ev.turnId)}`)) { // Recorded before: its text is not needed.
        ledger.updateJob(jobId, { turnCursor: cursor }); held = missed = false; unrecorded = undefined;
        return;
      }
      const wrapping = wrapup()?.state === 'sent';
      checkUploaded(ev);
      // A finished upload needs no place: nothing is uploaded.
      if (!uploaded && !upload && (ev.textBytes ?? Buffer.byteLength(ev.finalText)) > LONG_TEXT_BYTES) {
        upload = startUpload(ev, cursor);
        if (!upload.signal.aborted) { upload.place = deps.uploads.enter(); upload.endsIn(Math.max(0, spare())); }
      }
      if (upload?.place && !upload.place.open && !upload.signal.aborted) return { released: untilReleased(upload.place.ready, upload.signal) };
      let fresh: boolean;
      try { fresh = await finish(ev, cursor); } finally { upload?.close(); }
      // The wrap-up turn finished: settle now, unless new input arrived meanwhile. It is not asked for again: a backend takes its input id only once.
      if (fresh && wrapping && pending().length === 0) { await end('wrapup', 'idle_wrapup', wrapup()!.extra); return; }
      if (fresh) {
        deps.onActivity(jobId);
        await drive(job().sessionKind === 'idle' ? 'start' : 'steer');
      }
      return;
    }
    if (ev.type === 'process_exited') {
      if (ev.resumable) {
        ledger.tx(() => {
          ledger.updateJob(jobId, { turnCursor: cursor, sessionKind: 'parked', parkedAt: clock.now() });
          store.set('awaitingTurn', '0');
        });
        recovering = owed = false;
        await drive();
      }
      else {
        await end('lost', 'session_exited', ev.reason ? { reason: ev.reason } : {});
        // An end that is not recorded must leave this event replayable after a restart.
        if (!ending) ledger.updateJob(jobId, { turnCursor: cursor });
      }
      return;
    }
    ledger.tx(() => {
      approvalWait(ev);
      if (ev.type === 'turn_started') store.set('awaitingTurn', '1');
      ledger.updateJob(jobId, { turnCursor: cursor,
        ...(ev.type === 'state' ? { sessionKind: ev.state.kind } : ev.type === 'turn_started' ? { sessionKind: 'turn_running' as const } : {}),
      });
    });
  }
  // One durable note per backend turn when the agent waits on an approval that
  // only the backend's own UI can answer; ordinary progress stays unposted.
  function approvalWait(ev: TurnEvent) {
    if (ev.type !== 'progress' || !APPROVAL_WAIT.test(ev.summary) || stopped || job().state === 'ended') return;
    const current = job(), key = `vl.nt.${jobId}.approval_wait.${hash(ev.turnId)}.${current.turns}`;
    const text = redactText(`The agent is ${ev.summary.replace(/[\r\n]+/g, ' ').slice(0, 200)}: approve or deny it in the backend's own interface; vecnet cannot answer this prompt.`).text;
    outbox.enqueue('send', key, { idempotency_key: key, kind: 'message', thread_id: current.threadId, in_reply_to: current.launchMessageId,
      recipients: [current.requester], priority: 'wake_idle', content: { text } }, jobId);
  }
  function untilReleased(wait: Promise<void>, signal: AbortSignal) {
    return new Promise<void>(resolve => {
      const done = () => { signal.removeEventListener('abort', done); resolve(); };
      signal.addEventListener('abort', done, { once: true });
      if (signal.aborted) done();
      void wait.then(done);
    });
  }
  /** Goes on without launch instructions that may not have arrived. */
  async function skipLaunchPrompt(cursor: string) {
    if (!handle || stopped || job().state === 'ended') return;
    const busy = ['turn_running', 'waiting_approval'].includes(handle.state().kind);
    ledger.tx(() => {
      failUnconfirmed('launch', ledger.inputs(jobId, ['sent']).filter(r => r.messageId === job().launchMessageId), 'The launch instructions');
      ledger.updateJob(jobId, { turnCursor: cursor, ...(busy ? {} : { sessionKind: 'idle' as const }) });
      store.set('awaitingTurn', awaitingNow());
    });
    recovering = promptOpen = false;
    await stopWaiting().catch(scheduleRecovery); // Until then nothing is sent.
    if (!busy) await drive();
  }
  /** The launch prompt has arrived. Its turn sends what waited when it ends. It can have ended already: until the stream gives it, an end waits for it. */
  function promptArrived() {
    if (!promptOpen || !handle || stopped || job().state === 'ended') return;
    const running = handle.state().kind === 'turn_running';
    if (running || !job().turnCursor) ledger.tx(() => { if (running) ledger.updateJob(jobId, { sessionKind: 'turn_running' }); store.set('awaitingTurn', '1'); });
    promptOpen = false;
  }
  /** Input does not wait for good for a first turn that never comes: it goes out once the backend has answered and the stream has run for 10 s
   * without giving it, and after 10 minutes also when one of them fails again and again. */
  function awaitFirst(ms = 1000) {
    owedTimer ??= clock.timer(ms, () => {
      owedTimer = undefined;
      void askFirst().catch(() => { if (!stopped) awaitFirst(5000); });
    });
  }
  async function askFirst() {
    if (!owed || !handle || stopped || jobOver) return;
    // Nothing goes out meanwhile, and with T3 and Paseo each question starts a program. If that end is withdrawn the 10 s begin anew: nobody has looked.
    if (closing()) { answered = undefined; awaitFirst(); return; }
    // Asked, not read from state(), which can still say what it was when the session came. The lane does not wait for a slow answer.
    const said = await handle.activity().then(a => a.turnRunning || a.openApprovals > 0, () => undefined);
    await serial(async () => {
      if (!owed || !handle || stopped || jobOver) return;
      answered = said === undefined || missed || !pump ? undefined : answered ?? clock.now();
      const left = answered === undefined ? 5000 : Math.max(answered, pumpSince) + UNREAD_MS - clock.now();
      if (closing() || inHand || !said && left > 0 && clock.now() - owedSince < UNCONFIRMED_MS) {
        awaitFirst(answered === undefined ? left : Math.max(1000, Math.min(2500, left))); return; // A turn that runs meanwhile is seen.
      }
      const running = said ?? ['turn_running', 'waiting_approval'].includes(handle.state().kind); // It had not begun when the session came.
      if (running) ledger.tx(() => { store.delete('owed'); ledger.updateJob(jobId, { sessionKind: 'turn_running' }); });
      owed = false;
      await drive(running ? 'steer' : 'start');
    });
  }
  function streamLater() {
    if (!stopped) streamRetry ??= clock.timer(backoff(streamAttempts++), () => { streamRetry = undefined; startPump(); });
  }
  /** The job is to end, so the stream must not send the launch prompt any more. One that has sent it goes on. */
  function holdPrompt() { if (promptOpen && !promptHere) hush?.abort(); }
  function startPump() {
    // A lane that stops reads on only for the last tries of an end, and sends no launch prompt any more.
    if (!handle || pump || stopped && !(endsHere() && !promptOpen && !controller!.signal.aborted) || known()?.state === 'ended') return;
    // The stream begins with the launch prompt, which must not go out any more, or with the turn that the end records first.
    try { if ((promptOpen || unrecorded) && heldBack()) return; } catch { streamLater(); return; }
    if (unrecorded) { unrecorded = undefined; missed = true; } // It comes again, and two copies of a long text are too many.
    streamRetry?.cancel(); streamRetry = undefined;
    const next = handle, own = hush = new AbortController(), signal = AbortSignal.any([controller!.signal, own.signal]), generation = sendGeneration;
    let failed = false;
    pumpSince = clock.now();
    pump = (async () => {
      for await (const item of next.turns(job().turnCursor ? { value: job().turnCursor! } : undefined, signal)) {
        if (signal.aborted) break;
        inHand = true;
        streamAttempts = 0; // Also for an event that cannot be recorded: a job that ends before it is read again loses it.
        let wait = await serial(() => event(item.event, item.cursor.value), signal);
        while (wait && !signal.aborted) {
          // Fenced: re-run this same completion once its batch is reconciled, or its long text has a place.
          await untilReleased(wait.released, signal);
          wait = await serial(() => event(item.event, item.cursor.value), signal);
        }
        if (signal.aborted) break;
        if (streamBroken) log.info('session turn stream goes on', { jobId });
        streamBroken = inHand = false;
      }
    })().catch(async error => {
      if (signal.aborted) return;
      upload?.close(); // The stream gives the turn again. Others may be behind it in the line.
      failed = true;
      if (!streamBroken) log.warn('session turn stream failed; retrying', { jobId });
      streamBroken = true; // One line until an event is handled again: it can fail every second for hours.
      if (error instanceof SessionRefused) await serial(() => refuseInputs(error.message)).catch(() => {}); // The end of a turn, for which input waits, does not come.
      if (waitedOut('launch', error) && unresolved(error) && error.cursor) await serial(() => skipLaunchPrompt(error.cursor!)).catch(() => {});
    }).finally(() => {
      pump = undefined; inHand = false;
      if (controller!.signal.aborted || stopped || known()?.state === 'ended') return;
      // A failed stream resumes from the last committed cursor on Clock
      // backoff. A wake can race the old iterator returning after a resumable
      // exit; start its replacement only after the old iterator has closed.
      if (failed) streamLater();
      else if (own.signal.aborted || sendGeneration > generation) startPump(); // It waits while the job is to end.
    });
  }
  /** Whether the end that a settle asked for goes on by itself, also as that of a stored cancel. Throws while the job is open without one: the settle did nothing. */
  function settleBegun(): boolean {
    if (begun() || store.get('cancel') !== undefined) return true;
    if (job().state !== 'ended') throw new Error('settle not begun');
    return false;
  }
  /** Nothing can be stopped yet: the backend has not given the session, or the agent still lacks its launch prompt. When a turn runs all the same, only the answer to the prompt was lost. */
  const runs = (state: SessionState) => ['turn_running', 'waiting_approval'].includes(state.kind);
  const noTurnYet = () => !handle || promptOpen && !runs(handle.state());
  type Stop = { key: string; decision: ControlDecision };
  /** The interrupts that wait for a turn. The one for a requester that is gone has the key `stop` and no delivery. */
  function waitingStops(): Stop[] {
    return ['stop', ...store.keys('control:')].flatMap(key => {
      const saved = store.get(key), decision = saved === undefined ? undefined : readControl(saved);
      return decision?.waits && (key === 'stop' || !hasReceipt(ledger, key.slice('control:'.length))) ? [{ key, decision }] : [];
    });
  }
  function answerStops(stops: Stop[], failure?: string) {
    if (stops.length) ledger.tx(() => {
      for (const { key, decision } of stops) {
        if (key === 'stop') { store.delete(key); continue; }
        store.set(key, JSON.stringify({ ...decision, state: 'done' }));
        receipt(key.slice('control:'.length), failure === undefined ? 'processed' : 'failed', failure);
      }
    });
  }
  function refuseStops(stops: Stop[]) {
    answerStops(stops, `${refused === undefined ? 'the backend does not give the session back' : `the session no longer has the permissions of its job (${refused})`}, so nothing was interrupted; settle or cancel the job to end it`);
  }
  function stopLater(key: string, decision: ControlDecision) {
    if (!handle && kept) refuseStops([{ key, decision }]);
    else { store.set(key, JSON.stringify({ ...decision, waits: true })); lookLater(); }
  }
  let stopLook: ReturnType<Clock['timer']> | undefined;
  /** While the launch prompt is open the backend can say later that a turn runs, and nothing else tells the lane. */
  function lookLater() {
    if (handle && !stopped) stopLook ??= clock.timer(1000, () => { stopLook = undefined; void serial(stopWaiting).catch(scheduleRecovery); });
  }
  /** Runs the interrupts that waited, before anything is sent to the agent: they are not meant for a turn that begins with that. One call is enough for all of them. */
  async function stopWaiting() {
    if (stopped || !waitingStops().length) return;
    if (noTurnYet()) { lookLater(); return; }
    if (store.get('stop') !== undefined && deps.dir.get?.(job().requester)) store.delete('stop'); // The requester is back.
    const stops = waitingStops();
    if (!stops.length || heldBack()) return; // The end of the job answers them. When it is withdrawn, the lane comes here again.
    const state = handle!.state(), turnSeq = job().turns, turnId = state.kind === 'turn_running' ? state.turnId : undefined;
    // One that may have gone out before the launcher died is only for the same turn, as in deliveryControl.
    const due = stops.filter(({ decision: d }) => !d.tried || !!d.turnId && d.turnId === turnId && d.turnSeq === turnSeq); // Codex names no turn at first behind a restart.
    const lost = stops.filter(s => !due.includes(s)), unsure = lost.filter(({ decision: d }) => runs(state) && !(d.turnId && turnId)); // Nobody can tell whether this is the turn.
    let failure: string | undefined;
    if (due.length) {
      ledger.tx(() => { for (const { key, decision } of due) store.set(key, JSON.stringify({ ...decision, tried: true, turnSeq, turnId })); });
      try { await handle!.interrupt('requested'); }
      catch (error) {
        failure = error instanceof CommandRefusedError ? error.message : 'internal_error';
        log.warn('session control refused', { jobId, command: 'interrupt', detail: failure });
      }
      if (isOver()) return; // The end has answered them.
    }
    ledger.tx(() => {
      answerStops(due, failure); answerStops(lost.filter(s => !unsure.includes(s)));
      answerStops(unsure, 'the launcher stopped while it sent this interrupt, and cannot tell whether the turn that runs is the one it was for; send it again if that turn is to stop');
    });
  }
  async function deliveryControl(id: string, command: ControlDecision['command'], from: string) {
    const key = `control:${id}`, saved = store.get(key);
    const runInterrupt = async (decision: ControlDecision): Promise<boolean> => {
      try { await control('interrupt', from); return true; }
      catch (error) {
        if (!(error instanceof CommandRefusedError)) throw error;
        if (jobOver) return false; // Its deadline came first, and the interrupt has its receipt.
        ledger.tx(() => {
          store.set(key, JSON.stringify({ ...decision, state: 'done' }));
          receipt(id, 'failed', error.message);
        });
        log.warn('session control refused', { jobId, command: 'interrupt', detail: error.message });
        return false;
      }
    };
    if (saved) {
      const decision = JSON.parse(saved) as ControlDecision;
      if (decision.state === 'done') return;
      if (decision.waits) { await stopWaiting(); return; }
      if (decision.command === 'interrupt' && noTurnYet()) { stopLater(key, { ...decision, tried: true }); return; }
      // Interrupt has no backend idempotency token. Fence an uncertain retry
      // to the same positively identified turn, never to whichever turn is
      // running after restart. Without that identity prefer at-most-once.
      const state = handle?.state();
      if (decision.command === 'settle') await control('settle', from);
      else if (decision.command === 'interrupt' && decision.turnId && decision.turnSeq === job().turns &&
          state?.kind === 'turn_running' && state.turnId === decision.turnId && !await runInterrupt(decision)) return;
      if (jobOver || decision.command === 'settle' && settleBegun()) return; // The end of the job answers it.
      ledger.tx(() => { store.set(key, JSON.stringify({ ...decision, state: 'done' })); receipt(id, 'processed'); });
      return;
    }
    const state = handle?.state();
    const decision: ControlDecision = { command, state: 'claimed', turnSeq: job().turns,
      ...(state?.kind === 'turn_running' ? { turnId: state.turnId } : {}) };
    if (!authorized(from)) {
      ledger.tx(() => { store.set(key, JSON.stringify({ ...decision, state: 'done' })); receipt(id, 'processed', 'not_relayed'); });
      return;
    }
    if (command === 'extend') {
      ledger.tx(() => {
        ledger.updateJob(jobId, { lastActivityAt: clock.now() });
        store.set(key, JSON.stringify({ ...decision, state: 'done' }));
        receipt(id, 'processed');
      });
      deps.onActivity(jobId);
      return;
    }
    if (command === 'interrupt' && noTurnYet()) { stopLater(key, decision); return; }
    store.set(key, JSON.stringify(decision));
    if (command === 'settle') await control('settle', from);
    else if (!await runInterrupt(decision)) return;
    if (jobOver || command === 'settle' && settleBegun()) return;
    ledger.tx(() => { store.set(key, JSON.stringify({ ...decision, state: 'done' })); receipt(id, 'processed'); });
  }
  /** One try of what has to end the job: a stored cancel, or an end that the ledger did not take. */
  async function endNow() {
    if (stopped) return;
    cancelRetry?.cancel(); cancelRetry = undefined;
    try {
      if (job().state === 'ended') return;
      if (!closing()) { unreadUntil = undefined; return; } // The cancel that waited was refused. The next end has its own 10 s.
      adopt();
      const over = begun()?.result !== undefined;
      const cancelled = hasCancel();
      if (!over && await unread(cancelled ? 'cancel' : begun()!.ended)) waitUnread();
      else if (isOver()) return;
      else if (!over && cancelled) {
        if (store.get('cancel') === undefined) store.set('cancel', job().requester); // Nothing is done for one that can still be refused.
        await endWait(true); // The reply does not wait for a backend that cannot be reached.
        await handle?.interrupt('cancel');
        await end('cancel', 'cancel');
      } else await finishEnd(true);
    } catch { endLater(); }
  }
  /** Whether an end waits for its next try, or for its first, that no later launcher can make: nobody gets this session back. */
  const endsHere = () => (ending ? !ending.result : endsAsked > 0) && !!handle && !jobOver && deps.caps.resume === 'none';
  /** The last tries of such an end. The first can still meet a turn that the stream is about to give, the second waits for none. */
  async function endHere(): Promise<void> {
    let late = false, limit: ReturnType<Clock['timer']> | undefined;
    const over = new Promise<void>(resolve => { limit = clock.timer(LAST_TRY_MS, () => { if (endsHere()) { late = true; resolve(); } }); }); // A push has its own limit.
    const tries = (async () => {
      for (const waits of [true, false]) {
        await serial(async () => {
          if (late || !ending || !endsHere()) return;
          if (!waits) unreadUntil = clock.now();
          await end(ending.mode, ending.ended);
        });
        // The end of that turn can stand behind other events, which the stream gives one by one, each behind what is in the lane. ACP has them all
        // in memory by now, so none is left when none is in hand behind a turn of the event loop. The count is for a stream without end.
        for (let i = 0; waits && i < 100; i++) {
          await new Promise<void>(resolve => { setImmediate(resolve); });
          if (!inHand) break;
          await serial(() => {}); // Behind the one in hand.
        }
      }
    })().catch(() => {});
    await Promise.race([tries, over]); limit?.cancel();
    if (late) letGo?.(); // The backend gives no answer. The end stays in the ledger.
  }
  function saveEnding() {
    if (!ending) return;
    if (launchWaitUntil !== undefined) ledger.tx(() => {
      store.set('ending', JSON.stringify(ending));
      store.set('awaitingTurn', '1');
    });
    else store.set('ending', JSON.stringify(ending));
  }
  /** The end waits for a turn. When the session comes back it goes on at once, so until then it is not looked at every second. */
  function waitUnread() {
    endBroken = undefined; cancelAttempts = 0;
    saveEnding();
    tryAgain(handle ? 1000 : launchWaitUntil !== undefined ? Math.max(1, Math.min(LAUNCH_SETTLE_WAIT_MS, launchWaitUntil - clock.now())) : 30_000);
  }
  function tryAgain(ms: number) {
    if (!stopped) cancelRetry ??= clock.timer(ms, () => { cancelRetry = undefined; void serial(endNow).catch(() => {}); });
  }
  function endLater() {
    const msg = ending ? 'session end not finished; retrying' : 'session cancel failed; retrying';
    if (endBroken !== msg) log.warn(msg, { jobId });
    endBroken = msg;
    try { saveEnding(); } catch { /* The next try stores it. */ }
    unreadUntil = undefined; // A backend that cannot end the session may not have let the stream read its turn either: that gets its 10 s anew.
    tryAgain(backoff(cancelAttempts++));
    startPump(); // A turn can end meanwhile.
  }
  // The single recovery path: at attach, and on Clock backoff after any
  // rejected send. It resends uncertain batches in their stored order, then
  // releases a held completion, which dispatches next itself; otherwise it
  // re-drives buffered input: all of it for an idle session, and what was
  // meant for the running turn for a busy one.
  async function reconcile() {
    if (!handle || stopped || job().state === 'ended') return;
    adopt();
    if (promptHere) promptArrived();
    await stopWaiting();
    if (isOver()) return;
    const batches = sendingBatches();
    for (const rows of batches.values()) if (!heldBack() && !exited()) await sendBatch(rows, rows[0].mode!, true);
    const later = await wrapupAgain(handle);
    const waiting = fence; fence = undefined; waiting?.release();
    // At attach the pump starts only once every uncertain send is restored;
    // the recovery fence then reconciles unread turns before new dispatch.
    startPump();
    const kind = job().sessionKind!;
    if (!held && kind !== 'ended') await flush(['idle', 'parked'].includes(kind) ? 'start' : 'steer');
    if (later) scheduleRecovery(); else if (!recovery) recoveryAttempts = 0; // Something held back keeps the pauses growing.
  }
  /** Reads what the job was doing when its session came, until the ledger has answered once. */
  function adopt() {
    if (adopted || !handle) return;
    if (!begun()?.result) {
      const state = handle.state(), current = job();
      const awaitingTurn = store.get('awaitingTurn') === '1' ||
        ['turn_running', 'waiting_approval', 'starting'].includes(current.sessionKind ?? '');
      const rests = state.kind === 'idle' || state.kind === 'parked' || (state.kind === 'ended' && state.resumable);
      // A stored cursor says that the prompt arrived or was given up.
      const arrival = current.turnCursor || promptOpen ? undefined : handle.promptArrival?.();
      const first = !arrival && !promptOpen && firstOwed();
      // A turn that the launcher saw running is given for sure, and so is that of an input it has sent: behind a restart input waits for them without a limit.
      const sent = ledger.inputs(jobId, ['sending', 'sent']).some(r => r.messageId !== current.launchMessageId);
      owed = first && rests && !sent && current.backend !== 'codex-app-server' && (!awaitingTurn || store.get('owed') === '1');
      recovering = awaitingTurn && rests && !owed;
      if (owed) { store.set('owed', '1'); owedSince = clock.now(); awaitFirst(); } else if (!rests) store.delete('owed');
      if (awaitingTurn || first) store.set('awaitingTurn', '1');
      launchWaitUntil = undefined;
      if (arrival) {
        promptOpen = true;
        void arrival.then(() => { promptHere = true; return serial(async () => { promptArrived(); await stopWaiting(); }); }).catch(scheduleRecovery);
      }
      ledger.updateJob(jobId, { state: 'running', sessionKind: state.kind === 'ended' && state.resumable ? 'parked' : state.kind });
    }
    adopted = true;
  }
  async function take(next: SessionHandle) {
    const current = known();
    // A cancel ahead of this in the queue ended the job without the handle.
    if (jobOver || current?.state === 'ended') { await settleUnattached(jobId, next, deps); return; }
    if (stopped) return;
    handle = next; kept = false; refused = undefined;
    controller = new AbortController();
    if (!current) throw new Error('job not read');
    adopt();
    // A cancel or an end recorded before a restart (or a failed attempt) goes first.
    // Its tries can take long, and a turn can end meanwhile.
    if (closing()) { await endNow(); if (!jobOver && !certain()) scheduleRecovery(); startPump(); return; }
    await reconcile();
  }
  const noActivity = (): ActivityReport => ({ turnRunning: false, openApprovals: 0, queuedInputs: 0, backgroundTasks: { known: 0, observable: false }, lastActivityAt: new Date(job().lastActivityAt).toISOString() });
  let attached = false;
  const lane: SessionLane = {
    jobId,
    attach(next) {
      if (stopped) return;
      if (attached) throw new Error('session lane already attached');
      attached = true;
      const attempt = () => void serial(() => take(next)).catch(() => {
        // Without the handle the job is over, and only the late session is left to settle.
        if (!handle) { clock.timer(backoff(recoveryAttempts++), attempt); return; }
        void serial(endNow).catch(() => {}); // Perhaps before the stored cancel was looked at.
        scheduleRecovery();
      });
      attempt();
    },
    refuse: reason => serial(async () => {
      if (handle || stopped || job().state === 'ended') return;
      kept = true; refused = reason;
      if (reason !== undefined) {
        for (const [batchId, rows] of sendingBatches()) failUnconfirmedBatch(batchId, rows, reason);
        refuseInputs(reason);
      }
      if (closing()) await endNow(); // An end that was stored has nothing to wait for.
      else refuseStops(waitingStops());
    }),
    unanswered: () => serial(async () => { if (!handle && hasCancel()) await endNow(); }),
    handleMessage(d) {
      return serial(async () => {
        const m = d.message;
        const decision = relayDecision(m.sender, job(), deps.self, id => deps.dir.isOperator(id));
        if (!decision.relay || m.thread_id !== job().threadId) { receipt(d.delivery_id, 'processed', 'not_relayed'); return 'not_relayed'; }
        const command = m.metadata['launch.control'];
        if ((command === 'interrupt' || command === 'settle' || command === 'extend') && store.get(`control:${d.delivery_id}`)) {
          await deliveryControl(d.delivery_id, command, m.sender);
          return authorized(m.sender) ? 'relayed' : 'not_relayed';
        }
        // A queued ingress can be retried after its turn and even after
        // settle. Its durable input decision takes precedence over refusing
        // fresh input to the now-ended session, preserving the original receipt.
        const existing = ledger.inputs(jobId, ['buffered', 'sending', 'sent', 'consumed', 'failed']).find(r => r.deliveryId === d.delivery_id);
        if (existing) return existing.state === 'failed' ? 'refused' : existing.state === 'buffered' ? 'buffered' : 'relayed';
        // A settle joins the end that has begun, which answers it: after a restart nothing else may finish that end.
        if (stopped || begun() && command !== 'settle' || job().state === 'ended' || job().sessionKind === 'ended') { receipt(d.delivery_id, 'failed', 'session_ended'); return 'refused'; }
        if (command === 'interrupt' || command === 'settle' || command === 'extend') {
          const allowed = authorized(m.sender);
          await deliveryControl(d.delivery_id, command, m.sender);
          return allowed ? 'relayed' : 'not_relayed';
        }
        // Structured parent-bridge traffic is consumed by Task 12 upstream.
        if (m.kind !== 'message' || m.job_request || m.metadata['launch.answers'] || m.metadata['launch.decision']) { receipt(d.delivery_id, 'processed', 'not_relayed'); return 'not_relayed'; }
        let text = m.content.text;
        let attachments = m.attachments;
        if (m.content.truncated) {
          // The hub appends its spill after user attachments; prefer the last
          // matching name so a requester cannot shadow it with a same-name file.
          const spill = attachments.findLast(a => a.name === 'message.md' && a.media_type === 'text/markdown');
          try {
            let bytes: Uint8Array;
            if (spill?.blob_id) bytes = await deps.hub.fetchBlob({ sha256: spill.sha256, blob_id: spill.blob_id }, { maxBytes: 256 * 1024, signal: controller?.signal });
            else if (spill?.blob_url) bytes = await deps.hub.fetchBlob(spill.blob_url, { maxBytes: 256 * 1024, signal: controller?.signal });
            else throw new Error('spilled input attachment missing');
            if (bytes.length > 256 * 1024) throw new Error('spilled input exceeds limit');
            text = new TextDecoder('utf-8', { fatal: true }).decode(bytes);
          } catch (err) {
            if (!(err instanceof HubError) || (err.code !== 'blob_expired' && err.code !== 'blob_purged')) throw err;
            text = `${m.content.text}\n\n[attachment ${err.code}]`;
          }
          attachments = attachments.filter(a => a !== spill);
          if (jobOver) { receipt(d.delivery_id, 'failed', 'session_ended'); return 'refused'; }
        }
        const formatted = formatRelayed({ role: decision.role, name: m.sender_info?.name ?? deps.dir.name(m.sender), peerId: m.sender, messageId: m.message_id, text, attachments });
        const chunks: string[] = [];
        let remaining = formatted;
        while (Buffer.byteLength(remaining) > cap) {
          const chunk = prefix(remaining, cap);
          if (chunk.length === 0) throw new Error('backend input cap too small');
          chunks.push(chunk);
          // Keep a fragment that starts inside a line visibly quoted as data.
          remaining = `> ${remaining.slice(chunk.length)}`;
        }
        if (chunks.length) chunks.push(remaining);
        const ready = handle && adopted && !recovering && !owed && !held && !promptOpen && !uncertain() && !wrapupUnsure();
        // While a long text waits, the stored kind is still that of its turn.
        const planned = planInput(m.priority, ready ? (upload ? handle!.state().kind : job().sessionKind) ?? 'starting' : 'launching', deps.caps);
        // No backend seam can amend an already queued batch. Keep next-turn
        // input here until the running turn ends, so later holds can still be
        // prepended. Persisted native batches from older lanes remain replayable.
        const plan = planned === 'queue-native' ? 'queue-launcher' : planned;
        ledger.tx(() => {
          ledger.addInput({ deliveryId: d.delivery_id, jobId, messageId: m.message_id, sender: m.sender, text: formatted, priority: m.priority, createdAt: clock.now() });
          if (chunks.length) store.set(`parts:${d.delivery_id}`, JSON.stringify(chunks));
          store.set(`plan:${d.delivery_id}`, plan);
          store.set('lastRelayAt', String(clock.now()));
          ledger.updateJob(jobId, { lastActivityAt: clock.now() });
        });
        deps.onActivity(jobId);
        if (refused !== undefined) { refuseInputs(refused); return 'refused'; }
        if (plan === 'start' || plan === 'steer') {
          // The input is stored, so the lane sends it, also when a ledger write failed and not the send.
          try { await flush(plan); } catch (error) { scheduleRecovery(); throw error; }
        }
        return plan === 'buffer' || plan === 'queue-launcher' || upload && !steersBehind() ? 'buffered' : 'relayed';
      });
    },
    control: (c, from) => serial(() => control(c, from)),
    // The cancel intent is durable before any backend I/O. A transient
    // interrupt or settle failure retries on Clock backoff, and a restarted
    // lane resumes it at attach, until the job reaches a terminal state.
    async cancel(by) {
      if (!authorized(by)) return;
      cancelling++; upload?.end(); deliverStop?.abort();
      try {
        await serial(async () => {
          if (stopped || job().state === 'ended') return;
          store.set('cancel', by); holdPrompt();
          await endNow();
        }).catch(error => { scheduleRecovery(); throw error; }); // It is refused, so what waited behind it is sent.
      } finally { cancelling--; }
    },
    endUpload() { upload?.end(); deliverStop?.abort(); },
    park: () => serial(async () => { if (!stopped && job().state !== 'ended' && !closing() && !queuedCancel() && handle?.park) { await handle.park(); if (!jobOver) ledger.updateJob(jobId, { sessionKind: 'parked', parkedAt: clock.now() }); } }),
    settle(mode, ended, extra) { endsAsked++; return serial(() => { endsAsked--; return end(mode, ended, extra); }); },
    expire,
    activity: () => serial(async () => ({ ...(await handle?.activity().catch(error => { if (error instanceof SessionKept) return { ...noActivity(), kept: true as const }; throw error; }) ?? noActivity()), ...(upload ? { turnRunning: true } : {}), launcherBuffered: ledger.inputs(jobId, ['buffered', 'sending']).length, lastRelayAt: Number(store.get('lastRelayAt') ?? initial.lastActivityAt) })),
    notice: ev => serial(() => { ledger.tx(() => approvalWait(ev)); }),
    async stop() {
      const first = !stopped; stopped = true; cancelRetries();
      if (first && endsHere()) await endHere(); // Before the stream ends: it can have the text of the last turn.
      controller?.abort();
      if (upload || ending?.result) await serial(async () => {
        if (ending?.result) await end(ending.mode, ending.ended);
        else if (upload) await endWait(false);
      }).catch(() => {});
      await chain; await pump;
    },
  };
  /** Whether a settle was taken on and has no answer, and its delivery is done. Its end has begun then: one that the backend refused
   * has its receipt. One that is still queued comes again, behind what the stream gives first. */
  const openSettle = () => openSettles(ledger, store).some(id => !ledger.isQueued(id));
  // After a restart no handle comes for a session that is over.
  const resume = () => {
    try {
      // The launcher died while it ended the session. Nothing waits before this write: a job whose session is gone can end outside the lane.
      if (store.get('held') !== undefined) ledger.tx(() => {
        // The message for which it was held can have a turn of its own, which a session that is still there gives. The end waits for that one.
        const awaiting = store.get('awaitingTurn') === '1';
        void endWait(true).catch(() => {}); // Its text is short enough, so all of this happens at once.
        unrecorded = undefined; // If the ledger refused it, the stream gives it again, or the end takes it from the store.
        if (awaiting) store.set('awaitingTurn', '1');
      });
      // The ledger refused the end of a settle, and the launcher died before the next try. Its delivery is done, so nobody else goes on with it.
      const e = begun(), again = (!e || e.ended === 'idle_wrapup' && !e.result) && openSettle();
      if (again) { ending = { mode: 'requested', ended: 'settled', extra: {} }; store.set('ending', JSON.stringify(ending)); }
      // With a handle this is a later try of all this, which had the timer that an end needs for its own next one.
      if (e?.result || ending && handle) void serial(endNow).catch(() => {});
    }
    catch { if (!stopped) cancelRetry ??= clock.timer(backoff(cancelAttempts++), () => { cancelRetry = undefined; resume(); }); }
  };
  resume();
  return lane;
}
