import { HubError } from '../../hub-client/src/errors.ts';
import { retryHub } from '../../hub-client/src/retry.ts';
import type { Clock, HubApi, Log } from '../../hub-client/src/ports.ts';
import type { ReceiptBody, SendRequest } from '../../hub-client/src/wire.ts';
import type { Ledger, OutboxKind, OutboxRow } from './ledger.ts';
import { withoutFile } from './turn-text.ts';

export interface Outbox {
  enqueue(kind: OutboxKind, key: string, payload: SendRequest | ReceiptBody, tag: string): void;
  kick(): void; run(signal: AbortSignal): Promise<void>;
  onSent(fn: (row: OutboxRow, res: unknown) => void): void;
  onRejected(fn: (row: OutboxRow, err: HubError) => void): void;
}

/** How long the outbox waits before it asks again whether the hub takes its credential. */
const BLOCKED_RETRY_MS = 60_000;
/** No post waits longer before it is asked again, whatever the hub says. A Node timer ends at 24.8 days. */
const LONGEST_WAIT_MS = 86_400_000;
/** After so many whole retry cycles that ended in a 500, the fault is the post's and not the hub's. */
const OWN_FAULT_CYCLES = 5;
/**
 * Refusals of the connection itself, the same for every request: a credential
 * the hub does not accept, or a hub that has moved. client_rate_limited stands
 * in for the 401 of an address with many of them (PROTOCOL 20.2).
 */
export function connectionRefused(err: HubError): boolean {
  return err.status === 401 || (err.status === 429 && err.code === 'client_rate_limited') || (err.status === 410 && err.code === 'hub_moved');
}

type Holds = 'everything' | 'new threads' | 'thread';
const opensThread = (row: OutboxRow) => row.kind === 'send' && (row.payload as SendRequest).thread_id === undefined;
/**
 * What a 429 holds. It is about this post and not about the credential when it
 * names the post's thread, recipient or text. The hourly limit on new threads
 * refuses only the posts that open one (PROTOCOL 16.2).
 */
function limits(row: OutboxRow, err: HubError): Holds {
  const d = err.details;
  if (typeof d.thread_id === 'string' || typeof d.recipient === 'string' || d.field === 'content.text') return 'thread';
  return d.limit === 'threads_per_hour' && opensThread(row) ? 'new threads' : 'everything';
}
/** A wait in clock time. A clock that stands before its begin was set back, which ends it. */
interface Wait { from: number; until: number }

export function createOutbox(deps: { ledger: Ledger; hub: Pick<HubApi, 'send' | 'receipt'>; clock: Clock; log: Log }): Outbox {
  const { ledger, hub, clock, log } = deps;
  const sent: Array<(row: OutboxRow, res: unknown) => void> = [];
  const rejected: Array<(row: OutboxRow, err: HubError) => void> = [];
  let running: Promise<void> | undefined;
  let wake: (() => void) | undefined;
  // While the hub takes nothing from this credential, or cannot be reached,
  // nothing is sent before the end of `hold`. It is not stored, so a restart
  // with a corrected credential sends at once.
  let blocked = false, hold: Wait = { from: 0, until: 0 };
  let openers: Wait = { from: 0, until: 0 }; // The hourly limit on new threads.
  const deferredAt = new Map<number, number>();
  const over = (w: Wait) => clock.now() >= w.until || clock.now() < w.from;
  let current: OutboxRow | undefined, broken = false; // The row in work, and whether the ledger failed last time.
  const limited = new Set<number>(); // Rows whose 429 is already logged.
  const failing = new Map<number, number>(); // Rows that used up a retry cycle, with how many of them ended in a 500.
  const ownFault = (row: OutboxRow) => (failing.get(row.id) ?? 0) >= OWN_FAULT_CYCLES;
  function kick() { wake?.(); }
  function wait(ms: number | undefined, signal: AbortSignal): Promise<void> {
    return new Promise(resolve => {
      let alarm: { cancel(): void } | undefined;
      function done() {
        alarm?.cancel(); signal.removeEventListener('abort', done);
        if (wake === done) wake = undefined;
        resolve();
      }
      wake = done;
      signal.addEventListener('abort', done, { once: true });
      if (signal.aborted) done();
      else if (ms !== undefined) alarm = clock.timer(Math.min(ms, LONGEST_WAIT_MS), done);
    });
  }
  function resequence(row: OutboxRow, err: HubError): boolean {
    const payload = row.payload as SendRequest, status = payload.job_status;
    const last = err.details.last_sequence;
    if (row.kind !== 'send' || payload.kind !== 'job_status' || !status || !Number.isSafeInteger(last) || (last as number) < status.sequence || (last as number) >= Number.MAX_SAFE_INTEGER) return false;
    const job = ledger.job(status.job_id);
    if (!job) return false; // A refusal in another job's thread: it has no row to number from.
    const sequence = (last as number) + 1;
    // Re-number queued reports as one transaction: the new head key may already
    // belong to the next report. Replace from the tail to free those keys first.
    ledger.tx(() => {
      let reserved = sequence;
      const replacements = [{ row, payload, sequence }];
      for (const later of ledger.pendingOutbox(Number.MAX_SAFE_INTEGER, Number.MAX_SAFE_INTEGER)) {
        const p = later.payload as SendRequest;
        if (later.id <= row.id || later.kind !== 'send' || p.kind !== 'job_status' || p.job_status?.job_id !== status.job_id) continue;
        reserved = Math.max(reserved + 1, p.job_status.sequence);
        replacements.push({ row: later, payload: p, sequence: reserved });
      }
      for (const replacement of replacements.reverse()) {
        const key = `vl.js.${status.job_id}.${replacement.sequence}`;
        ledger.replaceOutbox(replacement.row.id, key, {
          ...replacement.payload, idempotency_key: key,
          job_status: { ...replacement.payload.job_status!, sequence: replacement.sequence },
        });
      }
      ledger.setStatusSeq(status.job_id, Math.max(job.statusSeq, reserved));
    });
    return true;
  }
  // Rows of one thread go out in order; so do the posts of one job that open a thread.
  function threadOf(row: OutboxRow): string {
    if (row.kind === 'send') return (row.payload as SendRequest).thread_id ?? `new ${row.tag}`;
    const { delivery_id: id } = row.payload as ReceiptBody;
    return ledger.deliveryThread(id) ?? id;
  }
  /** The oldest row that may go now, else when the next one may. A deferred row holds the later rows of its thread. */
  function next(): { row?: OutboxRow; dueAt?: number } {
    for (let limit = 1; ; limit *= 4) {
      const rows = ledger.pendingOutbox(limit, Number.MAX_SAFE_INTEGER), held = new Set<string>();
      let dueAt: number | undefined;
      for (const row of rows) {
        const thread = threadOf(row);
        if (held.has(thread)) continue;
        const w = opensThread(row) && !over(openers) ? openers : { from: deferredAt.get(row.id) ?? row.createdAt, until: row.notBefore };
        // Longer than any wait: an earlier version stored it, or the clock was set back while the launcher was down.
        if (over(w) || w.until > clock.now() + LONGEST_WAIT_MS) return { row };
        held.add(thread); dueAt = Math.min(dueAt ?? Infinity, w.until);
      }
      if (rows.length < limit) return { dueAt };
    }
  }
  /** Names a row in the log. A receipt from the ingress has no job in its tag, so its thread gives it. */
  function named(row: OutboxRow): Record<string, unknown> {
    let jobId: string | undefined;
    try {
      const thread = threadOf(row);
      if (!row.tag.startsWith('job_')) jobId = (ledger.jobByThread(thread) ?? ledger.jobByEscalationThread(thread))?.jobId;
    } catch { /* The line goes out without the job. */ }
    return { key: row.key, tag: row.tag, ...(jobId ? { jobId } : {}) };
  }
  /** The ledger failed, which ends this run. The daemon starts the next one. */
  function failed(signal: AbortSignal): void {
    if (!broken && !signal.aborted) log.error('outbox failed; trying again', current && named(current));
    broken = true;
  }
  /** The ledger took what the outbox had for it. */
  function worked(): void {
    if (broken) log.info('outbox goes on');
    broken = false;
  }
  function defer(row: OutboxRow, ms: number, holds: Holds): void {
    const from = clock.now(), until = from + Math.min(ms, LONGEST_WAIT_MS);
    ledger.deferOutbox(row.id, until); deferredAt.set(row.id, from);
    if (holds === 'everything') hold = { from, until };
    if (holds === 'new threads') openers = { from, until };
    worked();
  }
  function block(err: HubError): void {
    if (!blocked) log.error('outbox blocked', { status: err.status, code: err.code });
    blocked = true; hold = { from: clock.now(), until: clock.now() + BLOCKED_RETRY_MS };
  }
  function rateLimited(row: OutboxRow, err: HubError): void {
    const holds = limits(row, err);
    const ms = err.retryAfterMs === undefined ? Math.min(60_000, 1000 * 2 ** Math.min(row.attempts, 6)) : Math.min(LONGEST_WAIT_MS, Math.max(1000, err.retryAfterMs));
    if (!limited.has(row.id)) {
      limited.add(row.id);
      log.warn('outbox rate limited', { code: err.code, holds, wait_ms: ms, ...named(row) });
    }
    defer(row, ms, holds);
  }
  function retryLater(row: OutboxRow, err: HubError): void {
    if (!failing.has(row.id)) log.warn('outbox post not taken yet', { status: err.status, code: err.code, ...named(row) });
    failing.set(row.id, (failing.get(row.id) ?? 0) + (err.status === 500 ? 1 : 0));
    const own = ownFault(row); // From now on it holds its thread only. If the hub is away, the next row finds out.
    defer(row, Math.max(own ? 60_000 : 1000, err.retryAfterMs ?? 0), own ? 'thread' : 'everything');
  }
  /** The hub has given its final answer about a row. */
  function answered(row: OutboxRow): void { blocked = false; limited.delete(row.id); failing.delete(row.id); deferredAt.delete(row.id); }
  async function drain(signal: AbortSignal): Promise<void> {
    while (!signal.aborted) {
      if (!over(hold)) { await wait(hold.until - clock.now(), signal); continue; }
      current = undefined;
      const { row, dueAt } = next();
      current = row;
      if (!row) { worked(); await wait(dueAt === undefined ? undefined : dueAt - clock.now(), signal); continue; }
      let result: unknown, limit: HubError | undefined;
      try {
        // A 429 leaves the retry loop at once: other threads may still go. So
        // does a post with a fault of its own, for the loop sleeps in the only sender.
        result = await retryHub<unknown>(() => (row.kind === 'send'
          ? hub.send(row.payload as SendRequest, signal)
          : hub.receipt(row.payload as ReceiptBody, signal)).catch((err: unknown) => {
            if (!(err instanceof HubError) || err.status !== 429) throw err;
            limit = err;
          }), { attempts: ownFault(row) ? 1 : 8, clock, signal, maxWaitMs: 60_000 });
      } catch (err) {
        if (signal.aborted) return;
        if (err instanceof HubError) {
          if (connectionRefused(err)) { block(err); continue; }
          if (err.code === 'stale_sequence' && err.status === 409 && resequence(row, err)) continue;
          if (err.retryable) { retryLater(row, err); continue; }
          if (err.status >= 400 && err.status < 500) {
            answered(row);
            // The refusal can be about the file, which the hub no longer has. The text is worth more than the
            // file, so it goes out alone. The hub binds a key only to a post that it took.
            const payload = row.payload as SendRequest;
            if (row.kind === 'send' && payload.attachments?.length && err.code !== 'idempotency_conflict') {
              ledger.replaceOutbox(row.id, row.key, withoutFile(payload));
              log.warn('outbox post goes out without its file', { status: err.status, code: err.code, ...named(row) });
              worked();
              continue;
            }
            ledger.tx(() => {
              ledger.markOutbox(row.id, 'failed');
              if (err.status === 409 && err.code === 'idempotency_conflict') log.error('outbox key collision', named(row));
              else log.warn('outbox rejected', { status: err.status, code: err.code, ...named(row) });
              for (const fn of rejected) fn({ ...row, state: 'failed', attempts: row.attempts + 1 }, err);
            });
            worked();
            continue;
          }
        }
        // Unknown transport failures remain durable; never expose exception messages or request bodies.
        log.warn('outbox retry deferred', { tag: row.tag });
        defer(row, 60_000, 'everything');
        continue;
      }
      if (limit) { if (connectionRefused(limit)) block(limit); else rateLimited(row, limit); continue; }
      answered(row);
      ledger.tx(() => {
        ledger.markOutbox(row.id, 'sent', result);
        for (const fn of sent) fn({ ...row, state: 'sent', result, attempts: row.attempts + 1 }, result);
      });
      worked();
    }
  }
  return {
    enqueue(kind, key, payload, tag) { ledger.enqueue(kind, key, payload, tag); kick(); },
    kick,
    run(signal) {
      if (!running) running = drain(signal).catch((err: unknown) => { failed(signal); throw err; }).finally(() => { running = undefined; });
      return running;
    },
    onSent(fn) { sent.push(fn); },
    onRejected(fn) { rejected.push(fn); },
  };
}
