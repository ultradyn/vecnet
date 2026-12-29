import type { Clock, Log } from '../../hub-client/src/ports.ts';
import { beforeLaunch, LaunchAborted, LaunchNotStarted, SessionKept } from './backend.ts';
import type { Backend, ResolvedProject, SessionHandle, SessionHooks, SessionRef } from './backend.ts';
import type { LauncherConfig } from './config.ts';
import type { JobReporter } from './jobs.ts';
import type { JobRow, Ledger } from './ledger.ts';
import { buildLaunchSpec } from './prompt.ts';
import { redactText } from './redact.ts';
import { queuedCancelFor } from './relay.ts';

export interface LaunchDeps {
  ledger: Ledger; jobs: JobReporter; backends: Map<string, Backend>; hooks(job: JobRow): SessionHooks;
  clock: Clock; log: Log; host: string; cfg: LauncherConfig; projects(job: JobRow): ResolvedProject;
  beforeRecordRef?: (jobId: string) => void;
  /** Wakes the outbox after a direct ledger enqueue (the unreachable note). */
  kick?: () => void;
  /** Asked right before a launch. False leaves the job as it is, for the next look. */
  mayLaunch?: (job: JobRow) => boolean;
  /** Whether a restart of the launcher leaves the backend's sessions alive or resumable; absent = yes. */
  resumes?: (backend: string) => boolean;
  /** Whether no check of this backend has ended since the start. Until then only a session that it finds counts. */
  unanswered?: (backend: string) => boolean;
  /** Whether the launcher has read what waited at the hub when it started; absent = yes. Until then a cancel can still lie there. */
  hubRead?: () => boolean;
  /** Marks a launch in flight in this process so ended() can abort it and retryPending does not race it or clear its mark early. */
  beginLaunch?: (jobId: string) => { signal: AbortSignal; done(): void };
  /** Whether a launch for this job is currently running in this process. */
  launching?: (jobId: string) => boolean;
}

/** How often the daemon looks at the jobs that wait for their reattach. */
export const RETRY_EVERY_MS = 30_000;
// So long before its end a job is asked for at every look, however long its
// backend has been away. An outage younger than this does not end a job yet.
const LAST_TRIES_MS = 90_000;
// A job that cannot be reattached ends this long before its deadline at the
// latest: the hub takes no post into its thread after that.
const LEAST_MARGIN_MS = 120_000;
const unattachedEnd = (job: JobRow, deps: LaunchDeps) => job.deadlineAt - Math.max(deps.cfg.idle.deadline_margin_ms, LEAST_MARGIN_MS);

// An ended job without a session ref can outrun a slow remote launch (Paseo launch waits up to 300 s).
const ENDED_LAUNCH_MISS_MS = 300_000;

interface Pending { since: number; nextAt: number; noted: boolean; misses?: number }
export function markPending(jobId: string, deps: Pick<LaunchDeps, 'ledger' | 'clock'>): void {
  deps.ledger.tx(() => {
    const store = deps.ledger.kv('reattach');
    const old = store.get(jobId);
    const pending: Pending = old ? JSON.parse(old) : {since:deps.clock.now(),nextAt:0,noted:false};
    pending.nextAt = deps.clock.now() + (deps.clock.now()-pending.since < 3600000 ? 30000 : 600000);
    store.set(jobId,JSON.stringify(pending));
    deps.ledger.updateJob(jobId,{reattachPending:true});
  });
}
/** Records an empty tag lookup for a launch without a session ref. True only once the launch window is over and at least two empty looks have agreed. */
function recordEndedLaunchMiss(jobId: string, deps: Pick<LaunchDeps, 'ledger' | 'clock'>): boolean {
  return deps.ledger.tx(() => {
    const store = deps.ledger.kv('reattach');
    const old = store.get(jobId);
    const now = deps.clock.now();
    const pending: Pending = old ? JSON.parse(old) : {since:now,nextAt:0,noted:false};
    pending.misses = (pending.misses ?? 0) + 1;
    if (pending.misses >= 2 && now - pending.since >= ENDED_LAUNCH_MISS_MS) return true;
    pending.nextAt = now + (now - pending.since < 3600000 ? 30000 : 600000);
    store.set(jobId,JSON.stringify(pending));
    deps.ledger.updateJob(jobId,{reattachPending:true});
    return false;
  });
}
/** Notes an empty search for the session of a launch. True: nobody looks for it any more, and the mark is gone. */
export function launchMissed(job: JobRow, deps: LaunchDeps): boolean {
  if (deps.resumes?.(job.backend) !== false && !recordEndedLaunchMiss(job.jobId,deps)) return false;
  clearPending(job.jobId,deps);
  return true;
}
export function clearPending(jobId: string, deps: Pick<LaunchDeps, 'ledger'>): void {
  deps.ledger.tx(() => { // Nobody looks for a mark without its record.
    deps.ledger.kv('reattach').delete(jobId);
    deps.ledger.updateJob(jobId,{reattachPending:false});
  });
}
export function pendingDue(job: JobRow, deps: LaunchDeps): boolean {
  const store = deps.ledger.kv('reattach'), raw = store.get(job.jobId);
  if (!raw) return true;
  const pending: Pending = JSON.parse(raw);
  // The stored end of a session that never comes back goes on by itself once the hub has been read: no cancel is needed.
  // Behind a failed launch it does not, nor while the first check of its backend has not answered.
  const goesOn = deps.resumes?.(job.backend) === false && job.state !== 'accepted' && deps.ledger.kv(`lane:${job.jobId}`).get('ending') !== undefined &&
    deps.ledger.kv('launch-failure').get(job.jobId) === undefined && !deps.unanswered?.(job.backend);
  if (job.state !== 'ended' && job.terminal === null && !pending.noted && !goesOn && deps.clock.now()-pending.since >= 300000) {
    deps.ledger.tx(() => {
      const n = deps.ledger.nextCounter(job.jobId,'unreachable');
      const key = `vl.nt.${job.jobId}.unreachable.${n}`;
      deps.ledger.enqueue('send',key,{
        idempotency_key:key,kind:'message',thread_id:job.threadId,in_reply_to:job.launchMessageId,
        recipients:[job.requester],priority:'wake_idle',
        content:{text:job.state === 'accepted' ? 'backend not ready; the job will be started when it is' :
          deps.resumes?.(job.backend) === false ?
            'the launcher was restarted and this backend cannot resume a session, so what became of the job is unknown; cancel it to end it now, or it ends as failed shortly before its deadline' :
            'backend unreachable; the session will be reattached when it returns'},
      },job.jobId);
      pending.noted = true; store.set(job.jobId,JSON.stringify(pending));
    });
    // An idle outbox waits for a kick; nothing else may arrive to wake it.
    deps.kick?.();
  }
  // Also after its end: the look that ends the job asks once more.
  const now = deps.clock.now();
  if (job.state !== 'ended' && now >= unattachedEnd(job,deps) - LAST_TRIES_MS && now < job.deadlineAt) return true;
  return deps.clock.now() >= pending.nextAt;
}
/** The output of a job that ends at its deadline although its session could not be ended. One that is still 'accepted' was never started. */
export function unknownEnd(job: JobRow): Record<string, unknown> {
  return {error:job.state === 'accepted' ? 'backend_unhealthy' : 'outcome_unknown',reason:'deadline'};
}
/** A round of reattaches, one job after the other. A single one can take minutes. */
export interface ReattachPass { began: number; running: boolean }
/** Whether an unattached job is to end now, given the last pass. */
export function unattachedOver(job: JobRow, deps: LaunchDeps, pass: ReattachPass): boolean {
  const now = deps.clock.now(), end = unattachedEnd(job,deps), left = job.deadlineAt - now;
  if (!job.reattachPending || now < end) return false;
  if (left < 2 * RETRY_EVERY_MS) return true;
  // The pass may still find the session. One that began before the end may have
  // asked for it before its backend was back, so the next pass asks again.
  if (left > LEAST_MARGIN_MS && (pass.running || pass.began < end)) return false;
  if (pass.running && now - pass.began < RETRY_EVERY_MS) return false;
  const raw = deps.ledger.kv('reattach').get(job.jobId);
  return !raw || now - (JSON.parse(raw) as Pending).since >= LAST_TRIES_MS;
}

export async function findByTagWithRetry(backend: Backend, tag: string, deps: Pick<LaunchDeps, 'clock' | 'log'>, attempts = 5): Promise<SessionRef | null | 'unreachable'> {
  let unreachable = false;
  for (let i=0;i<Math.max(1,attempts);i++) {
    if (i) await deps.clock.sleep(Math.min(30000,2000 * 2 ** (i-1)));
    try {
      const ref = await backend.findByTag(tag);
      if (ref) return ref;
    } catch {
      unreachable = true;
      deps.log.warn('launch lookup unavailable',{backend:backend.id});
    }
  }
  return unreachable ? 'unreachable' : null;
}

export function recordRunning(job: JobRow, handle: SessionHandle, deps: LaunchDeps, branch?: string): boolean {
  const ref = handle.ref;
  return deps.ledger.tx(() => {
    const current = deps.ledger.job(job.jobId)!;
    const resolvedBranch = typeof ref.extra?.branch === 'string' ? ref.extra.branch : branch ?? current.branch;
    const workspace = typeof ref.extra?.workspace === 'string' ? ref.extra.workspace : current.workspace;
    // Keep late refs for cleanup without reopening terminal jobs or their slots.
    if (current.terminal !== null || current.state === 'ended') {
      deps.ledger.updateJob(job.jobId,{sessionRef:ref,branch:resolvedBranch || null,workspace});
      markPending(job.jobId,deps);
      return false;
    }
    deps.ledger.updateJob(job.jobId,{sessionRef:ref,branch:resolvedBranch || null,workspace,state:current.state === 'settling' ? 'settling' : 'running',sessionKind:handle.state().kind});
    clearPending(job.jobId,deps);
    // Settling follows running; lifecycle state is not a reason to report it again.
    if (current.state === 'accepted' || current.state === 'launching') deps.jobs.report(job.jobId,'running',{
      session_ref:ref,branch:resolvedBranch || null,workspace,link:ref.extra?.link,
    });
    return true;
  });
}

export async function settleLateHandle(job: JobRow, handle: SessionHandle, deps: Pick<LaunchDeps, 'ledger' | 'log'>): Promise<void> {
  try {
    await handle.settle(job.terminal === 'cancelled' ? 'cancel' : 'lost').catch(error => { if (!(error instanceof SessionKept)) throw error; });
    clearPending(job.jobId,deps);
  } catch {
    // recordRunning saved the ref and retry schedule atomically. An ended job
    // stays out of capacity while retryPending finishes its backend cleanup.
    deps.log.warn('late session cleanup unavailable',{backend:job.backend,jobId:job.jobId});
  }
}
/** Settles a session that was recorded for its job, but whose job ended before the lane took it. */
export async function settleUnattached(jobId: string, handle: SessionHandle, deps: Pick<LaunchDeps, 'ledger' | 'clock' | 'log'>): Promise<void> {
  markPending(jobId,deps); // First, so that retryPending repeats a settle that fails.
  await settleLateHandle(deps.ledger.job(jobId)!,handle,deps);
}

/** Inside a transaction: ends a job that has no session, as its requester wanted it. A cancel goes first, then with `stored` the end
 * that the lane has begun, else it failed. */
export function reportUnattached(job: JobRow, deps: Pick<LaunchDeps, 'ledger' | 'jobs'>, failed: Record<string, unknown>, stored: boolean): void {
  const lane = deps.ledger.kv(`lane:${job.jobId}`), raw = stored ? lane.get('ending') : undefined;
  const { ended, extra } = raw ? JSON.parse(raw) as { ended: string; extra: Record<string, unknown> } : {};
  if (lane.get('cancel') !== undefined || queuedCancelFor(deps.ledger,job) || ended === 'cancel') deps.jobs.report(job.jobId,'cancelled',{branch:job.branch,workspace_kept:true});
  else if (ended === undefined) deps.jobs.report(job.jobId,'failed',failed);
  else if (ended === 'expired' || ended === 'session_exited') deps.jobs.report(job.jobId,'failed',{...extra,error:ended});
  else if (ended === 'requester_retired') deps.jobs.report(job.jobId,'cancelled',{reason:ended});
  else deps.jobs.report(job.jobId,'succeeded',{...extra,ended,turns:job.turns,branch:job.branch,commits:[],pushed:false,summary:''});
  lane.delete('ending'); lane.delete('cancel');
}
// A failure fence is durable and distinct from a crash before recording the ref.
// A session found for a failed call must be settled, never adopted as running.
interface FailureFence { reason: string; branch?: string }
export async function recoverFailedLaunch(job: JobRow, backend: Backend, deps: LaunchDeps, retryLookup: boolean): Promise<'lost' | 'unreachable'> {
  const store = deps.ledger.kv('launch-failure');
  const fence: FailureFence = JSON.parse(store.get(job.jobId)!);
  let ref = job.sessionRef;
  try {
    if (!ref) {
      const found = retryLookup ? await findByTagWithRetry(backend,`vl-${job.jobId}`,deps) : await backend.findByTag(`vl-${job.jobId}`);
      if (found === 'unreachable') { markPending(job.jobId,deps); return 'unreachable'; }
      ref = found ?? deps.ledger.job(job.jobId)!.sessionRef;
    }
    let settled = false;
    if (ref) {
      deps.ledger.updateJob(job.jobId,{
        sessionRef:ref,branch:typeof ref.extra?.branch === 'string' ? ref.extra.branch : fence.branch ?? null,
        workspace:typeof ref.extra?.workspace === 'string' ? ref.extra.workspace : null,
      });
      if (backend.settleOwned) {
        await backend.settleOwned(ref,'lost'); settled = true;
      } else {
        const result = await backend.reattach(ref,deps.hooks(deps.ledger.job(job.jobId)!));
        if (result.found !== 'none') { await result.handle.settle('lost'); settled = true; }
      }
    }
    return deps.ledger.tx(() => {
      const latest = deps.ledger.job(job.jobId)!;
      if (!ref && latest.sessionRef) { markPending(job.jobId,deps); return 'unreachable' as const; }
      // One empty search does not say that there is no session: the job ends, and its mark stays for one that appears late.
      if (ref) clearPending(job.jobId,deps);
      else if (!launchMissed(latest,deps) && latest.state === 'ended') return 'unreachable' as const;
      reportUnattached(latest,deps,{error:'backend_error',reason:fence.reason,...(settled ? {settled_orphan:true} : {})},false); // The reason also when a settle waits.
      store.delete(job.jobId);
      return 'lost' as const;
    });
  } catch {
    markPending(job.jobId,deps);
    return 'unreachable';
  }
}

export async function startLaunch(job: JobRow, deps: LaunchDeps, signal?: AbortSignal): Promise<{ok:true; handle:SessionHandle} | {ok:false; error:string}> {
  if (deps.mayLaunch?.(job) === false) return {ok:false,error:'launcher_restarting'};
  const tracked = deps.beginLaunch?.(job.jobId);
  try {
    // Re-read under the intent transaction: stale deliveries and overlapping
    // callers must never invoke launch a second time, even on an idempotent fake.
    const claimed = deps.ledger.tx(() => {
      const current = deps.ledger.job(job.jobId);
      if (!current || current.terminal !== null || current.state !== 'accepted' ||
          deps.ledger.kv(`lane:${job.jobId}`).get('cancel') !== undefined) return false;
      // Leave the job retryable in case dispatch later refuses this cancel on a failed write.
      if (queuedCancelFor(deps.ledger,current)) { markPending(job.jobId,deps); return false; }
      deps.ledger.updateJob(job.jobId,{state:'launching'});
      // The mark counts from here: until now it counted how long the backend was away.
      const marks = deps.ledger.kv('reattach'), mark = marks.get(job.jobId);
      if (mark) marks.set(job.jobId,JSON.stringify({...JSON.parse(mark) as Pending,since:deps.clock.now()}));
      return true;
    });
    if (!claimed) return {ok:false,error:'outcome_unknown'};
    const backend = deps.backends.get(job.backend);
    if (!backend) {
      deps.jobs.report(job.jobId,'failed',{error:'outcome_unknown',reason:'backend_missing'});
      return {ok:false,error:'outcome_unknown'};
    }
    let handle: SessionHandle;
    let branch: string | undefined;
    const effectiveSignal = signal && tracked ? AbortSignal.any([signal, tracked.signal]) : signal ?? tracked?.signal;
    try {
      const spec = buildLaunchSpec(job,deps.projects(job),await backend.capabilities().catch(error => { throw beforeLaunch(error); }),
        Object.fromEntries(Object.entries(process.env).filter((entry): entry is [string,string] => entry[1] !== undefined)));
      branch = spec.branch;
      if (effectiveSignal?.aborted) throw new LaunchAborted('launch aborted');
      // Keep the requested branch across a kill before recording a ref, including
      // plugins that cannot report the branch until their next backend read.
      deps.ledger.updateJob(job.jobId,{branch:branch || null});
      handle = await backend.launch(spec,deps.hooks({...job,branch:branch || null}),effectiveSignal);
    } catch (err) {
      const nothing = err instanceof LaunchNotStarted;
      if ((nothing || err instanceof LaunchAborted) && deps.ledger.job(job.jobId)?.state === 'ended') {
        clearPending(job.jobId,deps);
        return {ok:false,error:'outcome_unknown'};
      }
      const reason = redactText(err instanceof Error ? err.message : 'backend launch failed').text.slice(0,512);
      deps.log.warn('launch failed',{jobId:job.jobId,backend:job.backend});
      if (nothing) {
        // No session to wait for or to search. The requester gets the reason, also when a settle waits.
        deps.ledger.tx(() => {
          clearPending(job.jobId,deps);
          reportUnattached(deps.ledger.job(job.jobId)!,deps,{error:'backend_error',reason},false);
        });
        return {ok:false,error:'backend_error'};
      }
      deps.ledger.kv('launch-failure').set(job.jobId,JSON.stringify({reason,branch} satisfies FailureFence));
      await recoverFailedLaunch(deps.ledger.job(job.jobId)!,backend,deps,true);
      return {ok:false,error:'backend_error'};
    }
    // This seam represents process death, so it deliberately escapes the launch
    // error handler. Restart adoption, rather than failure cleanup, owns the gap.
    deps.beforeRecordRef?.(job.jobId);
    if (!recordRunning(job,handle,deps,branch)) {
      await settleLateHandle(deps.ledger.job(job.jobId)!,handle,deps);
      return {ok:false,error:'outcome_unknown'};
    }
    return {ok:true,handle};
  } finally { tracked?.done(); }
}
