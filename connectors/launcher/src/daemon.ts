import { mkdir } from 'node:fs/promises';
import { homedir } from 'node:os';
import { isAbsolute, join } from 'node:path';
import { createHubClient } from '../../hub-client/src/client.ts';
import { HubError } from '../../hub-client/src/errors.ts';
import { ID } from '../../hub-client/src/ids.ts';
import type { Clock, EventStream, HubApi, Log } from '../../hub-client/src/ports.ts';
import { createEventStream } from '../../hub-client/src/stream.ts';
import type { SendRequest } from '../../hub-client/src/wire.ts';
import type { Backend, BackendCapabilities, BackendHealth, PermissionMode, SessionHandle, SettleResult } from './backend.ts';
import { claudeDeliveryCanaryAllowed } from './delivery/claude-adapter.ts';
import { createClaudeStatus } from './delivery/claude-status.ts';
import { startDeliveryHost } from './delivery/host.ts';
import { ConfigError, parseDuration } from './config.ts';
import type { LauncherConfig } from './config.ts';
import { createDirectory } from './directory.ts';
import { createDispatcher } from './dispatch.ts';
import { createIdleClock } from './idle.ts';
import type { IdleInput } from './idle.ts';
import { createIngress } from './ingress.ts';
import { createJobReporter } from './jobs.ts';
import { clearPending, markPending, RETRY_EVERY_MS, settleUnattached, startLaunch, unattachedOver, unknownEnd } from './launch.ts';
import type { LaunchDeps, ReattachPass } from './launch.ts';
import { openLedger } from './ledger.ts';
import type { JobRow } from './ledger.ts';
import { createOutbox } from './outbox.ts';
import { createParentBridge } from './parent-bridge.ts';
import { loadBackends, pluginContext } from './plugins.ts';
import { routeApproval } from './policy.ts';
import { createPresence } from './presence.ts';
import type { PresenceSnapshot } from './presence.ts';
import { reattachAll, retryPending } from './reattach.ts';
import type { ReattachOutcome } from './reattach.ts';
import { redactingLog } from './redact.ts';
import { createRestartFiles, STATUS_EVERY_MS } from './restart-files.ts';
import { userHome } from '../../hub-client/src/platform.ts';
import { localPlatform, readPrivateFile } from './private-files.ts';
import { createLane, hasCancelFor, sessionOver, setUnreadableEndsAside, storedEnd } from './session.ts';
import type { SessionLane } from './session.ts';
import { sweep } from './sweep.ts';
import { createUploadGate } from './uploads.ts';

/** A refusal whose message is a fixed, safe operator instruction (main prints it). */
export class DaemonError extends Error {
  readonly code: string; readonly exitCode: number;
  constructor(code: string, message: string, exitCode = 1) { super(message); this.name = 'DaemonError'; this.code = code; this.exitCode = exitCode; }
}
/** main's startup failure line: only the daemon's own fixed messages and hub error codes, never arbitrary error text. */
export function startFailure(err: unknown): { line: string; code: number } {
  if (err instanceof DaemonError) return { line: `launcher failed to start: ${err.message}`, code: err.exitCode };
  if (err instanceof ConfigError) return { line: `launcher failed to start: ${err.message}`, code: 2 };
  if (err instanceof HubError) return { line: `launcher failed to start: hub error ${err.status} ${/^[a-z_]{1,64}$/.test(err.code) ? err.code : 'unknown'}`, code: 1 };
  // Anything else can quote config or credential paths' contents.
  return { line: 'launcher failed to start', code: 1 };
}
/** Exit status of a stop on a durable recovery condition; the unit does not restart on it. */
export const RECOVERY_EXIT = 3;
const CURSOR_GAP_HELP = 'cursor_purged: the hub no longer holds events this launcher missed, so deliveries in that gap (launches, controls, inputs) were never admitted. ' +
  'Check the open job threads and any launches sent to this launcher while it was down, then start once with --accept-cursor-gap.';
/**
 * The event stream's 409 cursor_purged hook. The launcher keeps no thread
 * history it could reconcile from, so it never advances past the gap: it
 * records a durable recovery condition and rejects, which stops the daemon.
 */
export function cursorPurgedHook(kv: { set(k: string, v: string): void }, log: Log, clock: Clock): (a: { oldestCursor: string }) => Promise<void> {
  return async ({ oldestCursor }) => {
    kv.set('recovery', JSON.stringify({ reason: 'cursor_purged', oldest_cursor: oldestCursor, at: clock.now() }));
    log.error('event cursor purged; stopping until the operator accepts the gap', { oldest_cursor: oldestCursor });
    throw new DaemonError('cursor_purged', CURSOR_GAP_HELP, RECOVERY_EXIT);
  };
}

const HOURLY_MS = 3_600_000;
/** The peers are asked for again so long after the first read failed, then after twice that each time, up to the second value. */
const PEERS_AGAIN_MS = 5_000, PEERS_AGAIN_MAX_MS = 30_000;
const RETIRE_GRACE_MS = 600_000;
const SWEEP_GRACE_MS = 86_400_000;
const PUSH_TIMEOUT_MS = 300_000;
/** How long the look at the origin behind a push that failed may take. */
const LOOK_TIMEOUT_MS = 30_000;
const READY_MS = 10_000;
/** A job whose backend has not let it end is given up so long before its deadline: the hub takes no post into its thread after that. */
const LAST_CALL_MS = 15_000;
/** What a launcher that comes too late for that has to end the session: more than the 10 s for which a settle waits for a turn. */
const LATE_CALL_MS = 20_000;
/** The wait for a ledger that has failed so often. */
const ledgerWait = (failures: number) => Math.min(30_000, 1000 * 2 ** failures);
// Longer than the time limits of all the commands in one check of a backend together.
const CHECK_LIMIT_MS = 600_000;

/** The production Clock: the only place real timers are created. */
export const systemClock: Clock = {
  now: () => Date.now(),
  timer(ms, fn) { const id = setTimeout(fn, ms); return { cancel: () => clearTimeout(id) }; },
  sleep(ms, signal) {
    return new Promise<void>((resolve, reject) => {
      if (signal?.aborted) { reject(signal.reason); return; }
      const id = setTimeout(() => { signal?.removeEventListener('abort', abort); resolve(); }, ms);
      function abort() { clearTimeout(id); reject(signal?.reason); }
      signal?.addEventListener('abort', abort, { once: true });
    });
  },
};
/** JSON lines on stderr; callers pass bodies and secrets through redactingLog. */
export function stderrLog(): Log {
  const write = (level: string) => (msg: string, meta?: Record<string, unknown>) => {
    process.stderr.write(`${JSON.stringify({ level, msg, ...meta, at: new Date().toISOString() })}\n`);
  };
  return { info: write('info'), warn: write('warn'), error: write('error') };
}
/** The credential, from a regular file readable only by its owner (mode 0600). */
export async function readCredential(path: string): Promise<string> {
  let text: string;
  try { text = await readPrivateFile(path, { exactMode: 0o600 }); }
  catch (error) {
    if ((error as NodeJS.ErrnoException).code === 'ENOENT') throw error;
    throw new DaemonError('credential_mode', process.platform === 'win32'
      ? 'credential must be an owner-private regular file (native CLI security check required)'
      : 'credential must be a regular file with mode 0600');
  }
  const credential = text.trim();
  if (!credential || /\s/.test(credential)) throw new DaemonError('credential_malformed', 'credential file is malformed');
  return credential;
}

/** GET /v1/peers/me (PROTOCOL 2.10): the identity this credential proves. */
async function whoAmI(hub: HubApi, cfg: LauncherConfig, credential: string | undefined, clock: Clock): Promise<string> {
  const me = (hub as HubApi & { me?: () => Promise<unknown> }).me;
  let body: unknown;
  if (typeof me === 'function') body = await me.call(hub);
  else {
    if (credential === undefined) throw new Error('no credential to identify the launcher peer');
    const deadline = new AbortController();
    const timer = clock.timer(30_000, () => deadline.abort());
    try {
      const response = await fetch(new URL('/v1/peers/me', cfg.hub.url), { headers: { Authorization: `Bearer ${credential}` }, redirect: 'error', signal: deadline.signal });
      if (!response.ok) throw new HubError(response.status, 'whoami_failed');
      body = await response.json();
    } catch (err) { throw err instanceof HubError ? err : new HubError(0, 'network_error'); }
    finally { timer.cancel(); }
  }
  const b = body as { kind?: unknown; peer_id?: unknown } | null;
  if (!b || b.kind !== 'peer' || typeof b.peer_id !== 'string' || !ID.peer.test(b.peer_id)) throw new DaemonError('not_a_peer', 'the credential must authenticate a launcher peer');
  return b.peer_id;
}

type Info = { caps: BackendCapabilities; health: BackendHealth };
const downHealth: BackendHealth = { ok: false, version: 'unknown', detail: { error: 'unreachable' } };
const notReady: BackendHealth = { ok: false, version: 'unknown', detail: { error: 'not ready after 10 s' } };
const noCaps: BackendCapabilities = { steer: false, queue: 'launcher', interrupt: false, approvals: 'none', questions: 'text-only', resume: 'none',
  backgroundTasks: 'opaque', attachments: false, workspace: 'launcher-dir', branchName: 'backend-chosen', permissionModes: [], presets: [] };

export async function startDaemon(o: { cfg: LauncherConfig; hub?: HubApi; stream?: EventStream; clock?: Clock; log?: Log;
  backends?: Map<string, Backend>; beforeRecordRef?: (jobId: string) => void;
  /** The operator has checked the gap left by a purged event cursor: resume from the hub's oldest cursor. */
  acceptCursorGap?: boolean;
  /** Environment for the Codex app-server connector (its bindings file, vecnet binary); default process.env. */
  env?: NodeJS.ProcessEnv }): Promise<{ stop(): Promise<void>; crash(): void;
  /** Settles once the daemon has stopped, including when it stops itself on a fatal event stream end. */
  stopped: Promise<void> }> {
  const { cfg } = o;
  const log = redactingLog(o.log ?? stderrLog());
  const base = o.clock ?? systemClock;
  // Every component gets a fenced clock: after stop() or crash() no callback fires.
  let dead = false;
  const timers = new Set<{ cancel(): void }>();
  const clock: Clock = {
    now: () => base.now(),
    sleep: (ms, signal) => base.sleep(ms, signal),
    timer(ms, fn) {
      if (dead) return { cancel() {} };
      const entry = base.timer(ms, () => { timers.delete(entry); if (!dead) fn(); });
      timers.add(entry);
      return { cancel() { timers.delete(entry); entry.cancel(); } };
    },
  };

  // 1. Config and credential (the credential is needed only for real hub I/O).
  const credential = !o.hub || !o.stream ? await readCredential(cfg.hub.credential_file) : undefined;
  const realHub = o.hub ?? createHubClient({ baseUrl: cfg.hub.url, credential: credential!, clock });
  // After a crash the hub is unreachable to this instance, as for a dead process.
  const hub: HubApi = {
    send: (b, s) => dead ? Promise.reject(new HubError(0, 'network_error')) : realHub.send(b, s),
    ack: (c, s) => dead ? Promise.resolve() : realHub.ack(c, s),
    receipt: (b, s) => dead ? Promise.reject(new HubError(0, 'network_error')) : realHub.receipt(b, s),
    presence: (b, s) => dead ? Promise.resolve() : realHub.presence(b, s),
    putBlob: (b, t, s) => realHub.putBlob(b, t, s),
    peers: s => realHub.peers(s),
    groups: s => realHub.groups(s),
    fetchBlob: (u, x) => realHub.fetchBlob(u, x),
  };

  // 2. The ledger.
  if (process.platform === 'win32') localPlatform('mkdir-private', cfg.state_dir, { env: { ...process.env, ...o.env } });
  else await mkdir(cfg.state_dir, { recursive: true, mode: 0o700 });
  const ledger = openLedger(join(cfg.state_dir, 'ledger.sqlite'), clock, log);
  const daemonKv = ledger.kv('daemon');
  try {
    // The ledger belongs to the identity the credential proves (PROTOCOL 2.10, 13.9).
    const self = await (async () => {
      const stored = daemonKv.get('self');
      let proven: string;
      try { proven = await whoAmI(realHub, cfg, credential, clock); }
      catch (err) {
        // The hub being unreachable or briefly failing (a deploy's 502, a 429)
        // keeps the pinned identity; a refused credential never does.
        if (stored && err instanceof HubError && err.retryable) return stored;
        throw err;
      }
      if (stored && stored !== proven) throw new DaemonError('identity_changed', 'identity_changed: the ledger belongs to another launcher peer');
      daemonKv.set('self', proven);
      return proven;
    })();
    // A purged event cursor left a gap no one has checked: refuse to resume past it.
    const recovery = daemonKv.get('recovery');
    if (recovery) {
      if (!o.acceptCursorGap) throw new DaemonError('cursor_purged', CURSOR_GAP_HELP, RECOVERY_EXIT);
      const oldest = (JSON.parse(recovery) as { oldest_cursor?: unknown }).oldest_cursor;
      ledger.tx(() => {
        if (typeof oldest === 'string' && oldest) ledger.setCursor(oldest);
        daemonKv.delete('recovery');
      });
      log.warn('operator accepted the event cursor gap; resuming from the oldest retained cursor');
    }
    setUnreadableEndsAside(ledger, log);

    // 3. Backends and their health.
    const backends = o.backends ?? await loadBackends(cfg, id => pluginContext({ host: cfg.host, log, ledger, id, clock }));
    // A lane takes its backend's capabilities once, when it is created, and
    // splits buffered input at that cap. Lanes for reattached jobs are created
    // before a slow backend may answer, so the last capabilities each backend
    // reported are kept in the ledger and stand in until it answers again. The
    // gate accepts a job only against known capabilities (its preset must be
    // offered), so every open job's backend has a stored set.
    const info = new Map<string, Info>();
    for (const id of backends.keys()) {
      const stored = daemonKv.get(`caps:${id}`);
      if (!stored) continue;
      try { info.set(id, { caps: JSON.parse(stored) as BackendCapabilities, health: downHealth }); }
      catch { log.warn('stored backend capabilities unreadable', { backend: id }); }
    }
    function learned(id: string, caps: BackendCapabilities, health: BackendHealth) {
      info.set(id, { caps, health });
      if (!dead) daemonKv.set(`caps:${id}`, JSON.stringify(caps));
    }
    /** The checks that are not over. One can go on after refreshHealth() has stopped waiting for it, and counts when it ends. */
    const checks = new Map<string, { began: number; done: Promise<void> }>();
    const unanswered = new Set(backends.keys()); // No check of these has ended since the start.
    // The checks that outlast the start. When one ends, the pending jobs of its backend are due at once.
    let first: ReadonlyMap<string, unknown> = new Map(), look = () => {};
    const due = new Set<string>();
    let hubRead = false, tellRead!: () => void; // What waited at the hub at the start is in the ledger.
    const untilRead = new Promise<void>(resolve => { tellRead = resolve; });
    const startedAt = clock.now(), before = new Set(ledger.openJobs().map(j => j.jobId)); // And: the jobs from before the start.
    function check(id: string, backend: Backend): void {
      const entry = { began: clock.now(), done: Promise.resolve() };
      checks.set(id, entry);
      entry.done = (async () => {
        let caps: BackendCapabilities | undefined, health = downHealth;
        try { caps = await backend.capabilities(); } catch { log.warn('backend capabilities unavailable', { backend: id }); }
        try { health = await backend.health(); } catch { log.warn('backend health unavailable', { backend: id }); }
        if (dead || checks.get(id) !== entry) return;
        checks.delete(id); unanswered.delete(id);
        if (caps) learned(id, caps, health);
        else info.set(id, { caps: info.get(id)?.caps ?? noCaps, health });
        if (first.get(id) === entry) { due.add(id); look(); }
      })();
    }
    async function refreshHealth(): Promise<void> {
      for (const [id, backend] of backends) {
        const last = checks.get(id), age = last ? clock.now() - last.began : -1;
        if (age < 0 || age >= CHECK_LIMIT_MS) check(id, backend);
      }
      let limit: { cancel(): void } | undefined;
      const late = new Promise<void>(resolve => { limit = clock.timer(READY_MS, resolve); });
      try { await Promise.race([Promise.all([...checks.values()].map(c => c.done)), late]); } finally { limit?.cancel(); }
      for (const id of checks.keys()) {
        if ((info.get(id)?.health ?? downHealth) !== downHealth) continue; // Its last answer stands until the next one.
        log.warn('backend not ready after 10 s; its launches are refused until it answers', { backend: id });
        info.set(id, { caps: info.get(id)?.caps ?? noCaps, health: notReady });
      }
    }
    await refreshHealth();
    first = new Map(checks);

    // 4. Directory, outbox, reports, parent bridge.
    const dir = createDirectory({ hub, log, clock });
    try { await dir.refresh(); } catch { log.warn('directory unavailable at startup; asking again'); }
    const outbox = createOutbox({ ledger, hub, clock, log });
    const jobs = createJobReporter({ ledger, outbox });
    const home = (userHome(o.env ?? process.env) ?? homedir());
    const bridge = createParentBridge({ ledger, outbox, clock, log, cfg, self, home, dir, route: (p, job, requested) => routeApproval(p, job, dir, cfg, home, requested) });

    const controller = new AbortController(); // Ends the loops of step 10 and the uploads of the lanes.
    const signal = controller.signal;
    const lanes = new Map<string, SessionLane>(), uploads = createUploadGate();
    const parkable = new Map<string, boolean>();
    const attached = new Set<string>();
    const launches = new Map<string, AbortController>();
    const launchPrompted = new Set<string>();
    const background = new Set<Promise<unknown>>();
    function detach<T>(p: Promise<T>, what: string, jobId?: string): void {
      const tracked = p.then(() => {}, () => { if (!dead) log.warn(`${what} failed`, jobId ? { jobId } : undefined); });
      background.add(tracked);
      void tracked.finally(() => background.delete(tracked));
    }
    let presence: ReturnType<typeof createPresence> | undefined;
    /** Whether a session of this backend ends with the launcher. Not known before its first answer. */
    const endsWithLauncher = (id: string) => { const caps = info.get(id)?.caps; return !!caps && caps !== noCaps && caps.resume === 'none'; };
    const started = new Set<string>(); // The jobs that this process launched. Until its session is recorded, such a job can be marked as pending.
    let up = false; // The jobs from before the start are sorted out, so the number is right.
    const restartFiles = createRestartFiles({ dir: cfg.state_dir, clock, log, ends: endsWithLauncher,
      // Any other pending job has lost its session already, or was not started yet. One whose session is over has none that a restart could end.
      sessions: () => ledger.openJobs().filter(j => endsWithLauncher(j.backend) && (!j.reattachPending || started.has(j.jobId)) && !sessionOver(ledger, j.jobId)).map(j => j.jobId) });
    /** The number goes out before the look at the drain file, as in accept. A job that is not pending is counted since it was accepted. */
    function mayLaunch(job: JobRow): boolean {
      started.add(job.jobId);
      if (!up) return true;
      restartFiles.publish();
      if (!job.reattachPending || !restartFiles.draining()) return true;
      started.delete(job.jobId); restartFiles.publish();
      return false;
    }
    const changed = () => { if (dead) return; presence?.changed(); if (up) restartFiles.publish(); };

    const projects = (job: JobRow) => {
      const p = Object.hasOwn(cfg.projects, job.project) ? cfg.projects[job.project] : undefined;
      if (!p) throw new Error('project alias is not configured');
      return { alias: job.project, repoRoot: p.repo_root, baseRef: job.input.base_ref ?? p.base_ref, ...(p.scratch === undefined ? {} : {scratch:p.scratch}) };
    };
    const launchDeps: LaunchDeps = {
      ledger, jobs, backends, clock, log, host: cfg.host, cfg, projects, beforeRecordRef: o.beforeRecordRef, kick: () => outbox.kick(), unanswered: id => unanswered.has(id), hubRead: () => hubRead, resumes: id => !endsWithLauncher(id), mayLaunch,
      beginLaunch: jobId => {
        const ac = new AbortController();
        launches.set(jobId, ac);
        return { signal: ac.signal, done: () => { if (launches.get(jobId) === ac) launches.delete(jobId); } };
      },
      launching: jobId => launches.has(jobId),
      // The session's own workspace, read per prompt from the ledger: the
      // worktree is recorded only after launch returns. Until then no path is
      // claimed to be inside it (a placeholder that contains nothing real).
      hooks: job => ({
        ...bridge.hooksFor(job, () => ledger.job(job.jobId)?.workspace ?? join(cfg.state_dir, 'workspace-pending', job.jobId), ev => {
          if (ev.type === 'state' || ev.type === 'process_exited') changed();
          // An approval only the backend UI can answer gets a note to the requester.
          if (ev.type === 'progress') { const lane = lanes.get(job.jobId); if (lane) void lane.notice(ev).catch(() => {}); }
        }),
        onPromptDispatched: () => { launchPrompted.add(job.jobId); },
      }),
    };
    const exec = pluginContext({ host: cfg.host, log, ledger, id: 'daemon', clock }).exec;
    /** One look with git ls-remote: whether the origin has the job's head at the job's branch. */
    async function landed(job: JobRow, branch: string, repoRoot: string, url: string, timeoutMs: number): Promise<boolean> {
      // The tip of the branch, which is what git push sends. The head that a backend names can be an older commit: Codex takes HEAD of the workspace.
      const rev = await exec(['git', '-c', 'core.hooksPath=/dev/null', '-c', 'core.fsmonitor=false', '-C', job.workspace!,
        'rev-parse', '--verify', `refs/heads/${branch}^{commit}`], { timeoutMs: 30_000, env: { GIT_CONFIG_NOSYSTEM: '1' } });
      const head = rev.code === 0 ? rev.stdout.trim() : undefined;
      if (!head || !/^[0-9a-f]{40,64}$/i.test(head)) return false;
      const listed = await exec(['git', '-c', 'core.hooksPath=/dev/null', '-c', 'core.sshCommand=ssh', '-c', 'core.fsmonitor=false',
        '-c', 'protocol.ext.allow=never', '-C', repoRoot, 'ls-remote', '--heads', url, `refs/heads/${branch}`],
        { timeoutMs, env: { GIT_CONFIG_NOSYSTEM: '1' } });
      return listed.code === 0 && listed.stdout.split(/\r?\n/).some(line => {
        const [sha, ref] = line.trim().split(/\s+/);
        return sha?.toLowerCase() === head.toLowerCase() && ref === `refs/heads/${branch}`;
      });
    }
    // The launcher, never the agent, pushes the launch branch, and only that branch.
    async function deliver(job: JobRow, r: SettleResult, opts?: { signal?: AbortSignal; checkRemote?: boolean; checkOnly?: boolean }): Promise<{ pushed: boolean; started?: boolean }> {
      const branch = r.branch ?? job.branch;
      if (branch !== `launch/${job.jobId}` || !job.workspace || !isAbsolute(job.workspace)) return { pushed: false };
      const deliverSignal = opts?.signal;
      if (!opts?.checkRemote && deliverSignal?.aborted) return { pushed: false };
      let unread = false;
      const cancelled = () => { unread = true; const found = hasCancelFor(ledger, job); unread = false; return found; };
      try {
        // The agent can edit the workspace's hooks and config: run none of them,
        // and push to the remote configured in the operator's own checkout.
        const project = Object.hasOwn(cfg.projects, job.project) ? cfg.projects[job.project] : undefined;
        if (!project) return { pushed: false };
        const remote = await exec(['git', '-C', project.repo_root, 'remote', 'get-url', '--push', 'origin'],
          { timeoutMs: 30_000, ...(opts?.checkRemote ? {} : { signal: deliverSignal }) });
        if (!opts?.checkRemote && deliverSignal?.aborted) return { pushed: false };
        const url = remote.stdout.trim();
        if (remote.code !== 0 || !url || /\s/.test(url) || url.startsWith('-') || /^ext::/i.test(url)) { log.warn('launch branch push skipped: no usable origin', { jobId: job.jobId }); return { pushed: false }; }
        if (opts?.checkRemote) {
          // After a crash inside deliver() the branch may be at the origin already.
          if (await landed(job, branch, project.repo_root, url, PUSH_TIMEOUT_MS)) return { pushed: true, started: true };
          if (opts.checkOnly) return { pushed: false };
        }
        // Nothing awaits between this check and starting git push. Once push has started, it is not interrupted so the result stays truthful.
        if (deliverSignal?.aborted || cancelled()) return { pushed: false };
        const res = await exec(['git', '-c', 'core.hooksPath=/dev/null', '-c', 'core.sshCommand=ssh', '-c', 'core.fsmonitor=false',
          '-c', 'protocol.ext.allow=never', '-C', job.workspace,
          'push', '--no-verify', url, `refs/heads/${branch}:refs/heads/${branch}`], { timeoutMs: PUSH_TIMEOUT_MS, env: { GIT_CONFIG_NOSYSTEM: '1' } });
        // One that was cut off, or lost its connection, can have arrived. A cancel waits for this look as it does for the push.
        const pushed = res.code === 0 || await landed(job, branch, project.repo_root, url, LOOK_TIMEOUT_MS).catch(() => false);
        if (!pushed) log.warn('launch branch push failed', { jobId: job.jobId, code: res.code });
        return { pushed, started: true };
      } catch (error) {
        if (unread) throw error; // The ledger failed, not git: the end is tried again, and the push with it.
        if (!deliverSignal?.aborted) log.warn('launch branch push failed', { jobId: job.jobId });
        return { pushed: false };
      }
    }

    // 5. The idle clock.
    const idle = createIdleClock({
      clock, log, cfg: cfg.idle,
      async probe(jobId): Promise<IdleInput | undefined> {
        const job = ledger.job(jobId), lane = lanes.get(jobId);
        if (!job || job.state === 'ended' || job.reattachPending || !lane || !attached.has(jobId)) return undefined;
        const activity = await lane.activity();
        const open = bridge.open(jobId);
        const current = ledger.job(jobId)!;
        const wrapup = current.input.idle?.wrapup_after;
        return {
          sessionKind: activity.kept ? 'parked' : current.sessionKind ?? 'starting', activity, launcherBuffered: activity.launcherBuffered,
          openParent: open.approvals + open.questions, lastActivityAt: current.lastActivityAt, lastRelayAt: activity.lastRelayAt,
          parkedAt: current.parkedAt, deadlineAt: current.deadlineAt, caps: info.get(current.backend)?.caps ?? noCaps,
          canPark: parkable.get(jobId) ?? false,
          ...(wrapup === undefined ? {} : { settleAfterMs: typeof wrapup === 'string' ? parseDuration(wrapup) : wrapup }),
        };
      },
      async park(jobId) { await lanes.get(jobId)?.park(); changed(); },
      async settle(jobId, why) {
        const lane = lanes.get(jobId);
        if (!lane) return false;
        await lane.settle('wrapup', why.reason === 'deadline' ? 'deadline' : 'idle_wrapup', why.reason === 'idle' ? { quiescence: why.quiescence } : {});
        return ledger.job(jobId)?.state !== 'ended';
      },
    });

    // 6. Lanes.
    const lastCalls = new Map<string, { cancel(): void }>();
    /** The deadline of a job holds whatever its backend does, also when it takes a call and never answers. */
    function armLastCall(jobId: string): void {
      const job = ledger.job(jobId);
      if (!job || job.state === 'ended' || lastCalls.has(jobId)) return;
      // A launcher that starts later than that, or slept until then, first has a moment to end the session.
      const soon = () => { const left = job.deadlineAt - clock.now(); return clock.now() + (left > 0 ? Math.min(LATE_CALL_MS, left / 2) : LATE_CALL_MS); };
      let at = Math.max(job.deadlineAt - Math.min(LAST_CALL_MS, cfg.idle.deadline_margin_ms / 2), soon()), slept = false, failures = 0;
      // In steps: a timer does not count the time in which the machine slept.
      const wait = () => { lastCalls.set(jobId, clock.timer(Math.min(at - clock.now(), 60_000), look)); };
      const look = () => {
        if (!slept && clock.now() > at + 1000) { slept = true; at = soon(); idle.touch(jobId); } // The idle clock could look a minute later.
        if (clock.now() < at) { wait(); return; }
        // The settle for the deadline can have become due in the same turn of the event loop.
        setImmediate(() => void (async () => { if (!dead) await laneFor(jobId)?.expire(); })().catch(() => {
          if (!failures) log.warn('job not ended at its deadline; trying again', { jobId });
          at = clock.now() + ledgerWait(failures++); if (lastCalls.has(jobId)) wait();
        }));
      };
      wait();
    }
    function ended(jobId: string) {
      launches.get(jobId)?.abort();
      launchPrompted.delete(jobId);
      lastCalls.get(jobId)?.cancel(); lastCalls.delete(jobId);
      const lane = lanes.get(jobId);
      lanes.delete(jobId); attached.delete(jobId); parkable.delete(jobId); started.delete(jobId);
      idle.untrack(jobId);
      try { bridge.abandonAll(jobId, 'session_ended'); } catch { log.warn('parent rows not abandoned', { jobId }); }
      if (lane) detach(lane.stop(), 'session lane stop', jobId);
      changed();
    }
    function laneFor(jobId: string): SessionLane | undefined {
      const existing = lanes.get(jobId);
      if (existing) return existing;
      const job = ledger.job(jobId);
      if (!job || job.state === 'ended' || dead) return undefined;
      const lane = createLane(job, {
        ledger, outbox, jobs, dir, hub, uploads, clock, log, self, caps: info.get(job.backend)?.caps ?? noCaps, deliver, deadlineMarginMs: cfg.idle.deadline_margin_ms, stopping: signal,
        launchPrompted: () => launchPrompted.has(jobId), hubUnread: () => hubRead || !before.has(jobId) ? undefined : untilRead, ...(before.has(jobId) ? { startedAt } : {}),
        onActivity: id => idle.touch(id),
        onEnded(id) {
          ended(id);
          // Its agent may still run, and the next look can be ten minutes away.
          // While startLaunch is still running in this process it settles or marks the handle itself.
          try { if (ledger.job(id)?.reattachPending && !launches.has(id)) { due.add(job.backend); look(); } } catch { /* That look finds it too. */ }
        },
      });
      lanes.set(jobId, lane);
      return lane;
    }
    /** A ledger that fails is asked again: nobody else has the handle, and without the idle clock an idle session would never end. */
    function attach(jobId: string, handle: SessionHandle, resumed = false, failures = 0) {
      if (dead || attached.has(jobId)) return;
      const later = () => { clock.timer(ledgerWait(failures), () => attach(jobId, handle, resumed, failures + 1)); };
      let lane: SessionLane | undefined, job: JobRow | undefined;
      try { lane = laneFor(jobId); job = ledger.job(jobId); } catch { later(); return; }
      if (!lane) {
        if (job?.state === 'ended') detach(settleUnattached(jobId, handle, launchDeps).catch(error => { later(); throw error; }), 'late session settle', jobId);
        return;
      }
      try { lane.attach(handle); } catch { log.warn('session lane attach failed', { jobId }); return; }
      launchPrompted.delete(jobId);
      attached.add(jobId); parkable.set(jobId, typeof handle.park === 'function');
      // A turn that ended while nobody listened is read first. The idle clock
      // could settle the session at once, and its reply would be lost.
      const { deadlineAt } = job!, left = deadlineAt - clock.now();
      const track = () => idle.track(jobId, deadlineAt);
      if (resumed && left > RETRY_EVERY_MS) clock.timer(Math.min(RETRY_EVERY_MS, left - RETRY_EVERY_MS), track);
      else track();
      changed();
    }
    /** Only for a job that is marked as pending: its session is asked for also when a stored cancel ends the job here. */
    const noAnswer = (jobId: string) => detach(laneFor(jobId)?.unanswered() ?? Promise.resolve(), 'stored cancel', jobId);
    function outcome(r: ReattachOutcome) {
      if (r.outcome === 'live' || r.outcome === 'parked' || r.outcome === 'adopted') attach(r.job.jobId, r.handle, true);
      else if (r.outcome === 'launch_started' && r.result.ok) attach(r.job.jobId, r.result.handle);
      else if (r.outcome === 'unreachable' && (r.refused || r.kept)) detach(laneFor(r.job.jobId)?.refuse(r.refused) ?? Promise.resolve(), 'session refusal', r.job.jobId);
      else if (r.outcome === 'unreachable') noAnswer(r.job.jobId);
      const job = ledger.job(r.job.jobId);
      if (job?.state === 'ended' && lanes.has(job.jobId)) ended(job.jobId);
    }
    async function startJob(jobId: string): Promise<void> {
      const job = ledger.job(jobId);
      if (!job) return;
      armLastCall(jobId);
      changed();
      const backend = backends.get(job.backend);
      if (backend) {
        // Refresh the capabilities before the lane is built from them.
        try {
          const caps = await backend.capabilities();
          if (!dead) learned(job.backend, caps, info.get(job.backend)?.health ?? downHealth);
        } catch { log.warn('backend capabilities unavailable', { backend: job.backend }); }
      }
      if (dead) return;
      laneFor(jobId);
      const result = await startLaunch(ledger.job(jobId)!, launchDeps);
      if (dead) return;
      if (result.ok) attach(jobId, result.handle);
      else if (ledger.job(jobId)?.state === 'ended') ended(jobId);
    }

    /** The ledger failed at the start of a job, and the backend may have its session. So the job waits for it as after a
     * restart, from the moment the ledger works again, also when it has ended meanwhile: its agent must stop. */
    function startAgain(jobId: string, failures = 0): void {
      if (dead) return;
      try {
        armLastCall(jobId);
        if (attached.has(jobId)) return;
        markPending(jobId, launchDeps);
        due.add(ledger.job(jobId)!.backend); look();
      } catch { clock.timer(ledgerWait(failures), () => startAgain(jobId, failures + 1)); }
    }

    // The idle clock enforces the deadline of attached sessions only. A job that
    // is still waiting for its reattach ends here, while the hub still takes a
    // post into its thread. It stays marked, so that retryPending settles the
    // session if the backend ever finds it again.
    let pass: ReattachPass = { began: clock.now(), running: false };
    function endUnattached(): void {
      for (const job of ledger.openJobs()) {
        if (!unattachedOver(job, launchDeps, pass)) continue;
        // Its lane goes on with that end, and a push can have begun. The last call ends the job when nothing comes of it.
        // Not when this launcher started behind the deadline: where the thread ends with it, the hub takes no post any more, and nobody would hear of a push.
        if (startedAt < job.deadlineAt && endsWithLauncher(job.backend) && lastCalls.has(job.jobId) && storedEnd(ledger, job.jobId)) continue;
        log.warn('unattached job ended at its deadline', { jobId: job.jobId, backend: job.backend });
        if (hasCancelFor(ledger, job)) ledger.tx(() => {
          if (job.state === 'accepted' && job.sessionRef === null) clearPending(job.jobId, launchDeps);
          jobs.report(job.jobId, 'cancelled', { branch: job.branch, workspace_kept: true });
          const store = ledger.kv(`lane:${job.jobId}`);
          store.delete('ending'); store.delete('cancel');
        });
        else ledger.tx(() => {
          if (job.state === 'accepted' && job.sessionRef === null) clearPending(job.jobId, launchDeps);
          jobs.report(job.jobId, 'failed', unknownEnd(job));
        });
        outbox.kick();
        ended(job.jobId);
      }
      // A backend that never resumes (ACP) cannot find the session again after a restart.
      for (const jobId of ledger.kv('reattach').keys()) {
        const job = ledger.job(jobId), caps = job && info.get(job.backend)?.caps;
        if (job?.state !== 'ended' || !job.reattachPending || !caps || caps === noCaps || caps.resume !== 'none' ||
            clock.now() - (job.endedAt ?? 0) < SWEEP_GRACE_MS) continue;
        clearPending(jobId, launchDeps);
        log.warn('ended session given up', { jobId, backend: job.backend });
      }
    }

    // 7. Outbox rejections: an expired job thread ends its session.
    outbox.onRejected((row, err) => {
      if (dead || row.kind !== 'send' || err.status !== 422 || err.code !== 'expired') return;
      const threadId = (row.payload as SendRequest).thread_id;
      const job = threadId ? ledger.jobByThread(threadId) : undefined;
      if (!job || job.state === 'ended') return;
      const lane = laneFor(job.jobId);
      if (lane) detach(lane.settle('wrapup', 'expired'), 'expired settle', job.jobId);
    });

    // 8. Retired requesters (F5 backstop): interrupt, note, cancel after a grace.
    const retireTimers = new Map<string, { cancel(): void }>();
    function armRetire(jobId: string, at: number, until = Math.max(at, clock.now()) + RETIRE_GRACE_MS) {
      retireTimers.get(jobId)?.cancel();
      retireTimers.set(jobId, clock.timer(Math.max(0, at - clock.now()), () => {
        retireTimers.delete(jobId);
        const again = () => armRetire(jobId, clock.now() + PEERS_AGAIN_MS, until);
        let open = false, back = false;
        try {
          const job = ledger.job(jobId); open = !!job && job.state !== 'ended';
          // Nobody knows yet whether the requester is back. When the peers stay unread, it counts as gone.
          if (open && !dir.loaded() && clock.now() < until) { again(); return; }
          back = open && !!dir.get(job!.requester);
          // Its interrupt can still wait for the session, so the two go together.
          ledger.tx(() => { daemonKv.delete(`retire:${jobId}`); if (back) ledger.kv(`lane:${jobId}`).delete('stop'); });
        } catch { again(); return; } // The ledger failed: all of this is tried again.
        if (!open) return;
        if (back) { log.info('requester returned within the grace; session kept', { jobId }); return; }
        const lane = laneFor(jobId);
        if (lane) detach(lane.settle('cancel', 'requester_retired'), 'requester_retired settle', jobId);
      }));
    }
    function retire(peer: string) {
      if (dead) return;
      for (const job of ledger.jobsByRequester(peer)) {
        if (job.state === 'ended' || daemonKv.get(`retire:${job.jobId}`)) continue;
        const at = clock.now() + RETIRE_GRACE_MS;
        ledger.tx(() => {
          daemonKv.set(`retire:${job.jobId}`, String(at));
          const key = `vl.nt.${job.jobId}.requester_retired.${ledger.nextCounter(job.jobId, 'requester_retired')}`;
          outbox.enqueue('send', key, { idempotency_key: key, kind: 'message', thread_id: job.threadId, in_reply_to: job.launchMessageId,
            priority: 'wake_idle', content: { text: 'The requester was retired. The session is interrupted and will be cancelled in 10 minutes.' } }, job.jobId);
        });
        const lane = laneFor(job.jobId);
        if (lane) detach(lane.control('interrupt', self), 'retired requester interrupt', job.jobId);
        armRetire(job.jobId, at);
      }
    }
    dir.onRemoved(retire);

    // 9. Reattach. Parent rows still open from before the restart have lost
    // their live hooks: abandon them first, so a prompt raised during
    // reattach is never mistaken for one of them.
    for (const job of ledger.openJobs()) {
      try { bridge.abandonAll(job.jobId, 'restart'); } catch { log.warn('parent rows not abandoned', { jobId: job.jobId }); }
      // An earlier version could reopen a finished job, which then held its
      // slot for good. Its session may still run: retryPending settles it.
      if (job.terminal !== null) ledger.tx(() => { markPending(job.jobId, launchDeps); ledger.updateJob(job.jobId, { state: 'ended' }); });
      else {
        laneFor(job.jobId); armLastCall(job.jobId);
        // Left to retryPending, unless the backend is ready before its turn below.
        // Not a job whose session is over: its lane needs no backend, and nobody is to be told that it waits for one.
        if (checks.has(job.backend) && !sessionOver(ledger, job.jobId)) { markPending(job.jobId, launchDeps); noAnswer(job.jobId); }
      }
    }
    pass.began = clock.now();
    for (const r of await reattachAll(launchDeps, job => !checks.has(job.backend))) outcome(r);
    endUnattached();
    for (const key of daemonKv.keys('retire:')) armRetire(key.slice('retire:'.length), Number(daemonKv.get(key)));
    // A requester retired while the daemon was down never leaves a later
    // snapshot: compare the open jobs with the directory loaded at startup.
    // If the startup refresh failed, the first later successful refresh does it.
    let retiredChecked = false;
    const checkRetired = () => {
      if (retiredChecked || dead) return;
      retiredChecked = true;
      for (const peer of new Set(ledger.openJobs().map(j => j.requester))) if (!dir.get(peer)) retire(peer);
    };
    if (dir.loaded()) checkRetired();
    dir.onRefreshed?.(checkRetired);

    // 10. Outbox, idle clock (tracked on attach), presence, stream, dispatcher.
    const loops = new Set<Promise<unknown>>();
    // It ends by itself only when the ledger fails, and logs that. The row it was
    // at stays pending and may be at the hub already, which knows its key for a
    // day: so nothing is sent again before the ledger takes a write.
    async function sendOutbox(): Promise<void> {
      for (let failed = false; !signal.aborted;) {
        try {
          if (failed) daemonKv.set('outbox.retried', String(clock.now()));
          await outbox.run(signal);
        } catch {
          if (dead || signal.aborted) return;
          failed = true;
          await clock.sleep(RETRY_EVERY_MS, signal).catch(() => {});
        }
      }
    }
    loops.add(sendOutbox());
    const modes = (): PermissionMode[] => {
      const offered = new Set([...info.values()].flatMap(i => i.caps.permissionModes));
      const allowed = new Set(Object.values(cfg.policies).flatMap(p => p.permission_modes ?? []));
      return [...offered].filter(m => allowed.has(m));
    };
    const snapshot = (): PresenceSnapshot => {
      const counts = ledger.counts();
      return {
        running: counts.unparked, open: counts.open, max: cfg.limits.max_sessions, perRequester: cfg.policies.default.max_sessions ?? 0,
        backends: Object.fromEntries([...backends.keys()].map(id => {
          const h = info.get(id)?.health;
          return [id, !h?.ok ? 'down' : h.degraded?.length ? 'degraded' : 'ok'] as const;
        })),
        modes: modes(), presets: [...info].flatMap(([id, i]) => i.caps.presets.map(p => `${id}/${p.id}`)),
        projects: Object.keys(cfg.projects),
        scratchProjects: Object.keys(cfg.projects).filter(alias => cfg.projects[alias].scratch === true),
        backendModes: Object.fromEntries([...info].map(([id, i]) => [id, i.caps.permissionModes.filter(m => modes().includes(m))])),
        backendWorkspaces: Object.fromEntries([...info].map(([id, i]) => [id, [...i.caps.workspaceModes ?? ['worktree']]])),
      };
    };
    presence = createPresence({ hub, clock, log, host: cfg.host, heartbeatMs: cfg.presence.heartbeat_ms, snapshot });
    presence.start();
    const reportLate = () => { for (const c of checks.values()) detach(c.done.then(changed), 'backend check'); };
    reportLate();

    up = true; restartFiles.publish(true);
    const dispatcher = createDispatcher({
      ledger, outbox, jobs, dir, cfg, clock, log, host: cfg.host, self, bridge,
      backends: () => info, lane: laneFor, changed, accept: restartFiles.accept,
      accepted: jobId => detach(startJob(jobId).catch(error => { startAgain(jobId); throw error; }), 'launch', jobId),
    });
    const ingress = createIngress({ ledger, hub, log, self, clock, kick: () => outbox.kick(), onDirectory: data => { detach(dir.onDirectoryUpdated(data), 'directory refresh'); } });
    const stream = o.stream ?? createEventStream({
      baseUrl: cfg.hub.url, credential: credential!, cursors: ingress.cursors, clock, log,
      onCursorPurged: cursorPurgedHook(daemonKv, log, clock),
    });
    let stopping: Promise<void> | undefined;
    let markStopped!: () => void;
    const stopped = new Promise<void>(resolve => { markStopped = resolve; });
    const read = () => {
      if (hubRead) return;
      hubRead = true; tellRead();
      for (const id of backends.keys()) if (endsWithLauncher(id)) due.add(id); // Their stored ends go on.
      if (due.size) look();
    };
    loops.add(stream.run(async e => { await ingress.handler(e); dispatcher.kick(); }, signal, read).then(result => {
      if (dead || signal.aborted || result.reason === 'aborted') return;
      log.error('event stream stopped', { reason: result.reason });
      process.exitCode = 1;
      void stop();
    }, () => {
      if (dead || signal.aborted) return;
      log.error('event stream failed');
      process.exitCode = daemonKv.get('recovery') ? RECOVERY_EXIT : 1;
      void stop();
    }));
    loops.add(dispatcher.run(signal).catch(() => { if (!dead) log.error('dispatcher stopped'); }));
    dispatcher.kick();

    // 11. Timers.
    const every = (ms: number, fn: () => Promise<void> | void) => {
      const tick = () => { clock.timer(ms, () => { void (async () => { try { await fn(); } catch { if (!dead) log.warn('periodic task failed'); } tick(); })(); }); };
      tick();
    };
    async function askAgain(): Promise<void> {
      if (pass.running) return; // It goes on with the backends that are due.
      do {
        const now = new Set(due); due.clear();
        if (!ledger.openJobs().some(j => j.reattachPending) && ledger.kv('reattach').keys().length === 0) return;
        pass = { began: clock.now(), running: true };
        // A job is ended only after this pass, so that its backend is asked first.
        try { await retryPending(launchDeps, r => { if (!dead) outcome(r); }, now); }
        finally { pass.running = false; if (!dead) endUnattached(); }
      } while (due.size && !signal.aborted && !dead);
    }
    every(STATUS_EVERY_MS, () => restartFiles.publish(true));
    every(RETRY_EVERY_MS, askAgain);
    look = () => { if (!signal.aborted) detach(askAgain(), 'reattach'); };
    if (due.size) look();
    // A reattach that hangs must not hold up a deadline.
    every(RETRY_EVERY_MS, () => { if (pass.running) endUnattached(); });
    // Until the peers are read the launcher does not know its operator, whose messages wait for that.
    if (!dir.loaded()) detach((async () => {
      for (let wait = PEERS_AGAIN_MS, least = 0; !dir.loaded(); wait = Math.min(2 * wait, PEERS_AGAIN_MAX_MS)) {
        try { await clock.sleep(Math.min(HOURLY_MS, Math.max(wait, least)), signal); } catch { return; }
        try { if (!dir.loaded()) await dir.refresh(signal); } catch (err) { least = err instanceof HubError ? err.retryAfterMs ?? 0 : 0; }
      }
    })(), 'directory read');
    every(HOURLY_MS, async () => {
      try { await dir.refresh(); } catch { /* logged by the directory */ }
      const report = await sweep({ ...launchDeps, graceMs: SWEEP_GRACE_MS, retentionMs: cfg.limits.workspace_retention_ms, firstSeen: ledger.kv('sweep:first-seen') });
      if (report.settled.length || report.workspacesRemoved.length) log.info('sweep', { settled: report.settled.length, workspacesRemoved: report.workspacesRemoved.length });
    });
    every(cfg.presence.heartbeat_ms, async () => { await refreshHealth(); reportLate(); changed(); });

    // Passive Claude status is the default auxiliary adapter: it rides the
    // elected host lease, never elects its own, and adds no stream or post.
    const deliveryEnv = o.env ?? process.env;
    const delivery = startDeliveryHost({
      kv: ledger.kv('codex'), clock, log, env: deliveryEnv,
      // Native Claude delivery reaches only the single scope holding the
      // durable per-profile canary record; VECNET_CLAUDE_DELIVERY_CANARY=0 is
      // the kill switch. Passive status marks the adapter's admissions.
      claudeDeliveryCanary: claudeDeliveryCanaryAllowed(deliveryEnv, log),
      auxiliary: (nativeAdmissions, fetchSnapshot) => createClaudeStatus({ env: deliveryEnv, clock, log, fetchSnapshot, nativeAdmissions }),
    });
    // A dead delivery host must fail the embedded service as well, not leave a
    // healthy-looking launcher process that can never publish readiness again.
    void delivery.stopped.then(outcome => {
      if (outcome.reason === 'stopped' || dead) return;
      log.error('codex connector stopped', { reason: outcome.reason });
      process.exitCode = 1;
      void stop();
    });

    function halt() {
      dead = true;
      controller.abort();
      for (const t of [...timers]) t.cancel();
      timers.clear();
      idle.stop();
    }
    function stop(): Promise<void> {
      if (stopping) return stopping;
      stopping = (async () => {
        controller.abort();
        idle.stop();
        await Promise.allSettled([...loops]);
        await Promise.allSettled([...lanes.values()].map(l => l.stop()));
        // Before the ledger closes: engines release unsent claims and unsubscribe.
        await delivery.stop().catch(() => {});
        await presence!.stop();
        halt();
        try { ledger.close(); } catch { /* already closed */ }
      })().finally(markStopped);
      return stopping;
    }
    return {
      stop,
      stopped,
      crash() {
        if (dead) return;
        // A dead process: no settle, no offline presence, nothing more written.
        halt();
        stopping = Promise.resolve();
        for (const lane of lanes.values()) void lane.stop().catch(() => {});
        void delivery.stop().catch(() => {});
        void presence?.stop().catch(() => {});
        try { ledger.close(); } catch { /* already closed */ }
        markStopped();
      },
    };
  } catch (err) {
    dead = true;
    for (const t of [...timers]) t.cancel();
    try { ledger.close(); } catch { /* already closed */ }
    throw err;
  }
}
