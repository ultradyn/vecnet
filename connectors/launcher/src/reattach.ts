import { OWNED_LAUNCH_REFUSAL, SessionKept, SessionRefused } from './backend.ts';
import type { OwnedLaunchRefusal, SessionHandle } from './backend.ts';
import type { JobRow } from './ledger.ts';
import type { LaunchDeps } from './launch.ts';
import { hasCancelFor, ledgerFailure, storedEnd } from './session.ts';
import { clearPending, launchMissed, markPending, pendingDue, recordRunning, recoverFailedLaunch, reportUnattached, settleLateHandle, startLaunch } from './launch.ts';

export type ReattachOutcome =
  | { job: JobRow; outcome: 'live' | 'parked' | 'adopted'; handle: SessionHandle }
  | { job: JobRow; outcome: 'launch_started'; result: Awaited<ReturnType<typeof startLaunch>> }
  | { job: JobRow; outcome: 'lost' }
  /** Refused: the backend has the session, but not with the permissions of the job. Kept: it answers that it will not give the session back,
   * or its sessions end with the launcher. */
  | { job: JobRow; outcome: 'unreachable'; refused?: string; kept?: true };

// Task 17 owns the event pump and its exactly-once posting transaction. Supply
// its handle with a default persisted cursor, without a competing iterator here.
function resumingHandle(handle: SessionHandle, job: JobRow, deps: LaunchDeps): SessionHandle {
  return {
    ref:handle.ref,state:() => handle.state(),send:(input,mode) => handle.send(input,mode),
    turns(after,signal) {
      const saved = deps.ledger.job(job.jobId)?.turnCursor;
      return handle.turns(after ?? (saved === null || saved === undefined ? undefined : {value:saved}),signal);
    },
    interrupt:reason => handle.interrupt(reason),activity:() => handle.activity(),
    ...(handle.park ? {park:() => handle.park!()} : {}),settle:mode => handle.settle(mode),
    ...(handle.promptArrival ? {promptArrival:() => handle.promptArrival!()} : {}),
    ...(handle.promptTaken ? {promptTaken:() => handle.promptTaken!()} : {}),
  };
}
function lost(job: JobRow, deps: LaunchDeps, reason?: string, keepLaunchMark = false): ReattachOutcome {
  deps.ledger.tx(() => {
    const current = deps.ledger.job(job.jobId)!;
    if (keepLaunchMark) launchMissed(current,deps); else clearPending(current.jobId,deps);
    reportUnattached(current,deps,{error:'outcome_unknown',...(reason ? {reason} : {})},!reason);
  });
  return {job:deps.ledger.job(job.jobId)!,outcome:'lost'};
}
/** The backend does not have the session any more. When the launcher itself was ending it, the lane still
 * records that end, with a handle that has nothing left to do. */
function gone(job: JobRow, deps: LaunchDeps): ReattachOutcome {
  const ref = job.sessionRef;
  // Also for a cancel when the lane has the text of a last turn to record: a job that ends outside the lane loses it.
  const held = deps.ledger.kv(`lane:${job.jobId}`).get('held') !== undefined;
  if (!ref || job.state === 'ended' || hasCancelFor(deps.ledger,job) && !held || !storedEnd(deps.ledger,job.jobId)) return lost(job,deps);
  clearPending(job.jobId,deps);
  return {job:deps.ledger.job(job.jobId)!,outcome:'live',handle:{
    ref,state:() => ({kind:'ended',reason:'settled',resumable:false}),async send() { throw new Error('session ended'); },
    async *turns() {},async interrupt() {},async settle() { return {workspaceKept:true}; },
    async activity() { return {turnRunning:false,openApprovals:0,queuedInputs:0,backgroundTasks:{known:0,observable:false},lastActivityAt:new Date(job.lastActivityAt).toISOString()}; },
  }};
}
function unreachable(job: JobRow, deps: LaunchDeps): ReattachOutcome {
  markPending(job.jobId,deps);
  return {job:deps.ledger.job(job.jobId)!,outcome:'unreachable'};
}
/** An end that goes on without its session can push the branch, and nobody takes that back: it waits for a cancel that was sent while no launcher ran. */
const early = (job: JobRow, deps: LaunchDeps) => deps.resumes?.(job.backend) === false && deps.hubRead?.() === false;
async function reattach(job: JobRow, deps: LaunchDeps): Promise<ReattachOutcome> {
  // The backend no longer finds it, but its end is known: the lane records it.
  if (job.state !== 'ended' && storedEnd(deps.ledger,job.jobId) === 'over') return {job,outcome:'unreachable'};
  const backend = deps.backends.get(job.backend);
  if (!backend) return lost(job,deps,'backend_missing');
  // Read before the backend is asked: what it says before its first check has ended ends no job.
  const wait = deps.unanswered?.(job.backend) ?? false;
  if (wait && (job.state === 'accepted' || deps.ledger.kv('launch-failure').get(job.jobId))) return unreachable(job,deps);
  if (job.state === 'accepted') {
    if (hasCancelFor(deps.ledger,job)) return lost(job,deps);
    const result = await startLaunch(job,deps);
    return {job:deps.ledger.job(job.jobId)!,outcome:'launch_started',result};
  }
  if (deps.ledger.kv('launch-failure').get(job.jobId)) {
    const outcome = await recoverFailedLaunch(job,backend,deps,false);
    return {job:deps.ledger.job(job.jobId)!,outcome};
  }
  try {
    const ref = job.sessionRef ?? await backend.findByTag(`vl-${job.jobId}`);
    const current = deps.ledger.job(job.jobId)!;
    if (!ref) {
      if (wait) return unreachable(current,deps);
      const resumes = deps.resumes?.(current.backend) !== false;
      if (current.state === 'ended' && !current.sessionRef) {
        if (!launchMissed(current,deps)) return {job:deps.ledger.job(current.jobId)!,outcome:'unreachable'};
        return lost(current,deps);
      }
      if (!current.sessionRef && (current.state === 'launching' || current.state === 'settling')) {
        const rawEnding = deps.ledger.kv(`lane:${current.jobId}`).get('ending');
        const ending = rawEnding ? JSON.parse(rawEnding) as { accepted?: true } : undefined;
        // End the job on the first empty look so the requester gets its result right away,
        // while keeping the pending mark (counting this look as miss 1) for backends whose sessions outlive the launcher.
        return lost(current,deps,undefined,resumes && (current.state === 'launching' || !ending?.accepted));
      }
      return lost(current,deps);
    }
    // Save a discovered ref before the next network call: if that call is
    // unreachable, subsequent retries address this exact session directly.
    const hadRef = current.sessionRef !== null;
    if (!hadRef) deps.ledger.updateJob(current.jobId,{sessionRef:ref});
    const result = await backend.reattach(ref,deps.hooks(deps.ledger.job(job.jobId)!));
    const afterReattach = deps.ledger.job(job.jobId)!;
    if (result.found === 'none') return wait || early(job,deps) && storedEnd(deps.ledger,job.jobId) ? unreachable(afterReattach,deps) : gone(afterReattach,deps);
    if (!recordRunning(afterReattach,result.handle,deps)) {
      await settleLateHandle(deps.ledger.job(job.jobId)!,result.handle,deps);
      return {job:deps.ledger.job(job.jobId)!,outcome:'lost'};
    }
    return {job:deps.ledger.job(job.jobId)!,outcome:hadRef ? result.found : 'adopted',handle:resumingHandle(result.handle,afterReattach,deps)};
  } catch (error) {
    const refusal = error instanceof Error ? (error as Error & { [OWNED_LAUNCH_REFUSAL]?: OwnedLaunchRefusal })[OWNED_LAUNCH_REFUSAL] : undefined;
    const current = deps.ledger.job(job.jobId)!;
    const known = current.sessionRef, proof = refusal?.ref;
    if (error instanceof SessionKept && current.state === 'ended') { clearPending(job.jobId,deps); return {job:deps.ledger.job(job.jobId)!,outcome:'lost'}; }
    // A job that has ended only wants its session stopped, and that needs no permissions or rollout.
    if ((error instanceof SessionRefused || refusal) && current.state === 'ended' && known && backend.settleOwned) {
      try { await backend.settleOwned(known,'lost'); clearPending(job.jobId,deps); return {job:deps.ledger.job(job.jobId)!,outcome:'lost'}; } catch { /* Tried again later. */ }
    }
    // Also for a running job: its launch prompt can still be without an answer.
    if (!wait && job.backend === 'codex-app-server' && current.terminal === null &&
        refusal && ['effective_policy','no_rollout'].includes(refusal.reason) && known && proof &&
        known.backend === backend.id && proof.backend === known.backend && proof.host === known.host && proof.id === known.id &&
        Object.keys(known.extra ?? {}).length === Object.keys(proof.extra ?? {}).length &&
        Object.entries(known.extra ?? {}).every(([key,value]) => proof.extra?.[key] === value)) {
      deps.ledger.kv('launch-failure').set(job.jobId,JSON.stringify({ reason:refusal.reason === 'no_rollout' ? 'the launch instructions never reached Codex; launch again if the work is still needed' :
        `native pre-input launch refused: ${refusal.reason}`,
        ...(current.branch ? {branch:current.branch} : {}) }));
      const outcome = await recoverFailedLaunch(current,backend,deps,false);
      return {job:deps.ledger.job(job.jobId)!,outcome};
    }
    // A session that ends with its launcher never comes back, so an end that is stored goes on. Its agent may still run: the mark stays.
    // A ledger that fails says nothing about that: this process can have the session itself.
    const never = error instanceof SessionKept || deps.resumes?.(job.backend) === false && !early(job,deps) && !ledgerFailure(error);
    return {...unreachable(current,deps),...(wait ? {} : error instanceof SessionRefused ? {refused:error.message} : never ? {kept:true as const} : {})};
  }
}
/** The job with the nearest deadline has the least time to wait for the others. */
const byDeadline = (jobs: JobRow[]) => jobs.sort((a,b) => a.deadlineAt - b.deadlineAt);
export async function reattachAll(deps: LaunchDeps, ready: (job: JobRow) => boolean = () => true): Promise<ReattachOutcome[]> {
  const results: ReattachOutcome[] = [];
  for (const {jobId} of byDeadline(deps.ledger.openJobs())) {
    const current = deps.ledger.job(jobId);
    if (!current || (current.state === 'ended' && !current.reattachPending) || !ready(current)) continue;
    results.push(await reattach(current,deps));
  }
  return results;
}
/**
 * `each` gets every outcome at once: a later reattach of the same pass can take long, or hang.
 * The jobs of the backends in `due` are asked for now, whenever their next look would be.
 */
export async function retryPending(deps: LaunchDeps, each?: (r: ReattachOutcome) => void, due?: ReadonlySet<string>): Promise<ReattachOutcome[]> {
  const results: ReattachOutcome[] = [];
  const jobs = byDeadline(deps.ledger.openJobs());
  // A late handle may still need cleanup after its job released capacity.
  for (const jobId of deps.ledger.kv('reattach').keys()) {
    const job = deps.ledger.job(jobId);
    if (job?.state === 'ended' && job.reattachPending) jobs.push(job);
  }
  for (const {jobId} of jobs) {
    const job = deps.ledger.job(jobId)!; // It can have ended while the pass was at an earlier job.
    if (!job.reattachPending || deps.launching?.(job.jobId) || !(due?.has(job.backend) || pendingDue(job,deps))) continue;
    const result = await reattach(job,deps);
    results.push(result); each?.(result);
  }
  return results;
}
