import assert from 'node:assert/strict';
import type { TestContext } from 'node:test';
import { mkdtempSync } from 'node:fs';
import { DatabaseSync, StatementSync } from 'node:sqlite';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { createHubClient } from '../../hub-client/src/client.ts';
import type { EventStream, HubApi } from '../../hub-client/src/ports.ts';
import type { Delivery, DirectoryEntry, EventType, JobStatusBody, ReceiptBody, SendRequest, SendResponse, VecnetEvent } from '../../hub-client/src/wire.ts';
import { startFakeHub } from '../../hub-client/testing/fake-hub.ts';
import type { FakeHub } from '../../hub-client/testing/fake-hub.ts';
import { directoryEntry, fakeClock, memoryLog } from '../../hub-client/testing/fixtures.ts';
import type { FakeClock } from '../../hub-client/testing/fixtures.ts';
import type { Backend, SessionHandle } from '../src/backend.ts';
import { parseConfig } from '../src/config.ts';
import type { LauncherConfig } from '../src/config.ts';
import { startDaemon } from '../src/daemon.ts';
import { openLedger } from '../src/ledger.ts';
import type { Ledger } from '../src/ledger.ts';
import { createFakeBackend } from './fake-backend.ts';
import type { FakeBackend } from './fake-backend.ts';
import { launchDelivery, threadDelivery } from './fixtures.ts';
import { makePrivateDirectory, removeTree } from './fixtures/platform.ts';

// The tests let a launcher die, but never the machine, and what a process has written stays without a sync. A new ledger syncs
// often enough to take 0.1 to 0.5 s on a slow disk, which was most of the time of these tests.
const execSql = DatabaseSync.prototype.exec;
DatabaseSync.prototype.exec = function (sql) { execSql.call(this, sql); if (/journal_mode = WAL/.test(sql)) execSql.call(this, 'PRAGMA synchronous = OFF'); };

// The fixture Delivery is addressed to …8A and sent by …8C.
export const LAUNCHER = 'peer_01JD3Q2K8M4N6P8R0T2V4X6Z8A';
export const REQUESTER = 'peer_01JD3Q2K8M4N6P8R0T2V4X6Z8C';
export const OPERATOR = 'peer_01JD3Q2K8M4N6P8R0T2V4X6Z8D';
export const STRANGER = 'peer_01JD3Q2K8M4N6P8R0T2V4X6Z8E';
export const T0 = Date.parse('2026-11-05T00:00:00.000Z');

export function testConfig(overrides: Record<string, unknown> = {}): LauncherConfig {
  return parseConfig({
    host: 'test-host', hub: { url: 'http://127.0.0.1:9', credential_file: '/nonexistent/credential' }, state_dir: '/nonexistent',
    backends: [{ id: 'fake', module: '../test/fake-backend-plugin.ts', config: {} }],
    projects: { repo: { repo_root: '/repo', base_ref: 'master' } },
    policies: { default: { backends: ['fake'], permission_modes: ['read-only', 'ask', 'auto'], projects: ['repo'], max_sessions: 3, max_open_sessions: 5, launches_per_hour: 30 } },
    idle: { park_after_ms: '30m', settle_opaque_ms: '1h', settle_observable_ms: '2h', check_every_ms: '60s', deadline_margin_ms: '5m' },
    presence: { heartbeat_ms: '5m' },
    ...overrides,
  });
}
export const input = (extra: Record<string, unknown> = {}) => ({ backend: 'fake', project: 'repo', preset: 'test', permission_mode: 'ask', ...extra });

/** A launch Delivery to the launcher from the requester, expiring a day after `now`. */
export function launch(now: number, extra: Record<string, unknown> = {}, overrides: Partial<Delivery> = {}): Delivery {
  const d = launchDelivery(input(extra), overrides);
  d.recipient = LAUNCHER;
  d.message.sender = REQUESTER;
  d.message.loop = { ...d.message.loop, expires_at: new Date(now + 86_400_000).toISOString() };
  return d;
}
export function message(thread: string, sender: string, text: string, overrides: Partial<Delivery> = {}): Delivery {
  const d = threadDelivery(thread, sender, text, 'wake', overrides);
  d.recipient = LAUNCHER;
  return d;
}

/** An in-memory EventStream: each push is handled in order, like the real stream. As with the hub, a heartbeat comes 15 s behind the connection
 * when nothing waits any more. With `awayMs` the hub cannot be reached for so long. */
export interface MemoryStream extends EventStream { push(type: EventType, data: unknown): Promise<void> }
export function memoryStream(clock: FakeClock, awayMs = 0, counter = { n: 0 }): MemoryStream {
  const queue: Array<{ ev: VecnetEvent; done(): void; fail(e: unknown): void }> = [];
  let wake: (() => void) | undefined;
  return {
    async run(handler, signal, onIdle) {
      let busy = false; const beat = () => { clock.timer(15_000, () => { if (signal.aborted) return; if (busy || queue.length) beat(); else onIdle?.(); }); };
      if (awayMs) await clock.sleep(awayMs, signal).catch(() => {});
      if (!signal.aborted) beat();
      while (!signal.aborted) {
        const next = queue.shift();
        if (!next) {
          await new Promise<void>(resolve => { wake = resolve; signal.addEventListener('abort', () => resolve(), { once: true }); });
          continue;
        }
        busy = true; try { await handler(next.ev); next.done(); } catch (e) { next.fail(e); } finally { busy = false; }
      }
      return { reason: 'aborted' };
    },
    push(type, data) {
      return new Promise<void>((done, fail) => {
        queue.push({ ev: { cursor: `e1.${++counter.n}`, type, data, at: new Date(0).toISOString() }, done, fail });
        wake?.(); wake = undefined;
      });
    },
  };
}

export async function until(cond: () => boolean, what: string, ms = 5000): Promise<void> {
  const end = Date.now() + ms;
  while (!cond()) {
    if (Date.now() > end) assert.fail(`timed out waiting for ${what}`);
    await new Promise(resolve => setTimeout(resolve, 5));
  }
}
/** Runs what it is given one after the other. The stand-in bridges read and write a state file at each call, and the launcher makes several at once. */
export function oneByOne(): { <T>(run: () => Promise<T> | T): Promise<T>; quiet(ms: number): Promise<void> } {
  let last: Promise<unknown> = Promise.resolve(), runs = 0;
  const inTurn = <T>(run: () => Promise<T> | T): Promise<T> => { runs++; const work = last.then(run); last = work.catch(() => {}); return work; };
  /** settle(), and as long as something still runs or has begun meanwhile: a process can take longer than any fixed time. Fails when that does not end. */
  const quiet = async (ms: number) => {
    const first = runs, end = Date.now() + 30_000;
    for (let seen = -1; seen !== runs;) { if (Date.now() > end) assert.fail(`${runs - first} calls in 30 s, and no end`); seen = runs; await last; await settle(ms); }
  };
  return Object.assign(inTurn, { quiet });
}
/** Let pending I/O and microtasks settle without waiting on a condition. A short wait counts turns of the event loop and not a timer, which on Windows ends only every 15.6 ms. */
export async function settle(ms = 60): Promise<void> {
  if (ms > 20) { await new Promise(resolve => setTimeout(resolve, ms)); return; }
  const end = performance.now() + ms; do await new Promise(resolve => setImmediate(resolve)); while (performance.now() < end);
}

export interface Harness {
  hub: FakeHub; clock: FakeClock; log: ReturnType<typeof memoryLog>; backend: FakeBackend; cfg: LauncherConfig; dir: string;
  stream: MemoryStream; daemon: Awaited<ReturnType<typeof startDaemon>>; launches: () => number;
  sends(): SendRequest[]; statuses(jobId?: string): JobStatusBody[]; receipts(): ReceiptBody[]; replies(thread?: string): SendRequest[];
  presence(): Array<Record<string, unknown>>; peersCalls(): number;
  inspect<T>(fn: (ledger: Ledger) => T): T;
  push(type: EventType, data: unknown): Promise<void>;
  /** `waiting`: what was sent while no launcher ran. `awayMs`: so long the hub cannot be reached behind the start. */
  restart(opts?: { backends?: Map<string, Backend>; beforeRecordRef?: (jobId: string) => void; acceptCursorGap?: boolean; me?: () => Promise<unknown>; waiting?: Delivery[]; awayMs?: number }): Promise<void>;
}

export async function harness(t: Pick<TestContext, 'after'>, opts: { cfg?: Record<string, unknown>; peers?: DirectoryEntry[]; backend?: FakeBackend;
  beforeRecordRef?: (jobId: string) => void; env?: NodeJS.ProcessEnv;
  /** Runs between the hub's answer to a post and the launcher that waits for it. */
  answered?: (req: SendRequest, res: SendResponse) => Promise<SendResponse> } = {}): Promise<Harness> {
  const root = mkdtempSync(join(tmpdir(), 'launcher-daemon-')), dir = join(root, 'private');
  let daemon: Awaited<ReturnType<typeof startDaemon>> | undefined;
  t.after(async () => {
    try { await daemon?.stop(); } finally { await removeTree(root); }
  });
  makePrivateDirectory(dir);
  // The Codex connector reads its bindings from this environment: never the real one.
  const env = opts.env ?? { VECNET_CODEX_BINDINGS: join(dir, 'codex-bindings.json') };
  const clock = fakeClock(T0), log = memoryLog();
  const hub = await startFakeHub();
  t.after(() => hub.close());
  hub.setPeers(opts.peers ?? [
    directoryEntry({ peer_id: LAUNCHER, name: 'launcher-test', kind: 'launcher' }),
    directoryEntry({ peer_id: REQUESTER, name: 'requester', kind: 'session' }),
    directoryEntry({ peer_id: OPERATOR, name: 'operator', kind: 'operator' }),
    directoryEntry({ peer_id: STRANGER, name: 'stranger', kind: 'session' }),
  ]);
  const cfg = testConfig({ state_dir: dir, ...opts.cfg });
  const backend = opts.backend ?? createFakeBackend({ clock });
  let launches = 0;
  const launchOriginal = backend.launch.bind(backend);
  backend.launch = (...args) => { launches++; return launchOriginal(...args); };
  // The fake hub has no GET /v1/peers/me; `me` answers it, as the real hub would.
  const real = createHubClient({ baseUrl: hub.url, credential: hub.bearer });
  const client: HubApi & { me(): Promise<unknown> } = { ...real, me: async () => ({ kind: 'peer', peer_id: LAUNCHER }),
    ...(opts.answered ? { send: async (req: SendRequest, signal?: AbortSignal) => opts.answered!(req, await real.send(req, signal)) } : {}) };
  const counter = { n: 0 };
  let stream = memoryStream(clock, 0, counter);
  daemon = await startDaemon({ cfg, hub: client, stream, clock, log, env, backends: new Map([['fake', backend]]), beforeRecordRef: opts.beforeRecordRef });
  const bodies = (path: string) => hub.requests.filter(r => r.path === path && r.method === 'POST').map(r => r.body);
  const sends = () => bodies('/v1/messages') as SendRequest[];
  const h: Harness = {
    hub, clock, log, backend, cfg, dir, launches: () => launches,
    get stream() { return stream; }, get daemon() { return daemon!; },
    sends,
    statuses: jobId => sends().filter(s => s.job_status && (jobId === undefined || s.job_status.job_id === jobId)).map(s => s.job_status!),
    receipts: () => bodies('/v1/receipts') as ReceiptBody[],
    replies: thread => sends().filter(s => !s.job_status && (thread === undefined || s.thread_id === thread)),
    presence: () => bodies('/v1/presence') as Array<Record<string, unknown>>,
    peersCalls: () => hub.requests.filter(r => r.path === '/v1/peers' && r.method === 'GET').length,
    inspect(fn) {
      const ledger = openLedger(join(dir, 'ledger.sqlite'), clock);
      try { return fn(ledger); } finally { ledger.close(); }
    },
    push: (type, data) => stream.push(type, data),
    async restart(o = {}) {
      daemon!.crash();
      stream = memoryStream(clock, o.awayMs, counter); for (const d of o.waiting ?? []) void stream.push('delivery', d).catch(() => {});
      daemon = await startDaemon({ cfg, hub: o.me ? { ...client, me: o.me } as HubApi : client, stream, clock, log, env, backends: o.backends ?? new Map([['fake', backend]]),
        beforeRecordRef: o.beforeRecordRef, acceptCursorGap: o.acceptCursorGap });
    },
  };
  return h;
}

/** Makes the launcher's own writes fail, from a second connection; returns what makes them work again. */
export function failWrites(h: Harness, on: string, when = '1'): () => void {
  const name = `injected_${on.replace(/\W+/g, '_')}`;
  const change = (sql: string) => { const db = new DatabaseSync(join(h.dir, 'ledger.sqlite')); try { db.exec(`PRAGMA busy_timeout = 5000; ${sql}`); } finally { db.close(); } };
  change(`CREATE TRIGGER ${name} BEFORE ${on} WHEN ${when} BEGIN SELECT RAISE(ABORT, 'injected'); END`);
  return () => change(`DROP TRIGGER ${name}`);
}

/** Makes every read, or other statement, whose SQL matches fail in this process, or the first `times` of them; returns what makes them work again. */
export function failReads(sql: RegExp, times = Infinity): () => void {
  const prepare = DatabaseSync.prototype.prepare;
  DatabaseSync.prototype.prepare = function (text, ...rest) {
    if (times > 0 && sql.test(text)) { times--; throw new Error('injected'); }
    return prepare.call(this, text, ...rest);
  };
  return () => { DatabaseSync.prototype.prepare = prepare; };
}

/** Every ledger write of this process goes through `gate`, begin and commit of a transaction too: it runs the write, or throws instead.
 * Returns what ends this. */
export function gateWrites(gate: (run: () => unknown, sql: string, args: unknown[]) => unknown): () => void {
  type Methods = Record<string, (this: object, ...args: unknown[]) => unknown>;
  const db = DatabaseSync.prototype as unknown as Methods, statement = StatementSync.prototype as unknown as Methods, texts = new WeakMap<object, string>();
  const { prepare, exec } = db, { run, get } = statement;
  db.prepare = function (...args) { const made = prepare.apply(this, args) as object; texts.set(made, String(args[0])); return made; };
  db.exec = function (sql) { const write = () => exec.call(this, sql); return /^(?:BEGIN IMMEDIATE|COMMIT)$/.test(String(sql)) ? gate(write, String(sql), []) : write(); };
  for (const [name, own] of Object.entries({ run, get })) statement[name] = function (...args) {
    const sql = texts.get(this) ?? '', write = () => own.apply(this, args);
    return /^\s*(?:INSERT|UPDATE|DELETE)/.test(sql) ? gate(write, sql, args) : write();
  };
  return () => { Object.assign(db, { prepare, exec }); Object.assign(statement, { run, get }); };
}

/** A signal that counts as aborted from its look number `n` on, for a launch that has to look again directly before its request. */
export function abortedAt(n: number): { signal: AbortSignal; looks: () => number } {
  const { signal } = new AbortController(); let looks = 0;
  Object.defineProperty(signal, 'aborted', { get: () => ++looks >= n });
  return { signal, looks: () => looks };
}

/** Push a launch and wait for its accepted and running reports, and until the launcher has noted them as sent. */
export async function launched(h: Harness, extra: Record<string, unknown> = {}): Promise<{ d: Delivery; jobId: string; thread: string }> {
  const d = launch(h.clock.now(), extra);
  const jobId = d.message.metadata['vecnet.job_id'] as string;
  await h.push('delivery', d);
  await until(() => h.statuses(jobId).some(s => s.state === 'running'), 'running job_status');
  // Its answer too: a launcher that is stopped before that posts it again, with the same key.
  await until(() => h.inspect(l => l.pendingOutbox(1, Number.MAX_SAFE_INTEGER)).length === 0, 'the post noted as sent');
  return { d, jobId, thread: d.message.thread_id };
}

export type EndBehindFirstTurn = 'settle' | 'idle clock' | 'cancel';
/** Launches a job whose first turn ends before launch() returns, and ends the job right behind "running": the stream gives that turn only 3 s later.
 * With `restart` the launcher dies before launch() returns, and the next one finds the session. Returns how the job ended, its replies and the time it took. */
export async function endBehindFirstTurn(h: Harness, id: string, o: { make(): Promise<Backend>; input: Record<string, unknown>; turnEnds(handle: SessionHandle): Promise<unknown>; how: EndBehindFirstTurn; restart?: boolean; quiet?(ms: number): Promise<void> }) {
  let ended!: () => void; const turnEnded = new Promise<void>(resolve => { ended = resolve; });
  const late = (handle: SessionHandle) => {
    const turns = handle.turns.bind(handle);
    handle.turns = async function* (after, signal) { try { await h.clock.sleep(3000, signal); } catch { return; } yield* turns(after, signal); };
    return handle;
  };
  const backend = async (dies: boolean) => {
    const b = await o.make(), start = b.launch.bind(b), again = b.reattach.bind(b);
    b.launch = async (...args) => { const handle = await start(...args); await o.turnEnds(handle); ended(); if (dies) await new Promise(() => {}); return late(handle); };
    b.reattach = async (...args) => { const r = await again(...args); if (r.found !== 'none') late(r.handle); return r; };
    return new Map([[id, b]]);
  };
  await h.restart({ backends: await backend(o.restart === true) });
  const d = launch(h.clock.now(), { ...o.input, ...(o.how === 'idle clock' ? { idle: { wrapup_after: 1000 } } : {}) }), jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id;
  await h.push('delivery', d); await turnEnded; if (o.restart) await h.restart({ backends: await backend(false) });
  const over = () => h.statuses(jobId).filter(s => ['succeeded', 'failed', 'cancelled'].includes(s.state));
  // A session that does not come back leaves its job with a mark.
  await until(() => h.statuses(jobId).some(s => s.state === 'running') || h.inspect(l => l.job(jobId)!.reattachPending), 'the running job'); const began = h.clock.now(), control = message(thread, REQUESTER, o.how);
  if (o.how === 'settle') control.message.metadata = { 'launch.control': 'settle' };
  else Object.assign(control.message, { kind: 'job_status', job_status: { job_id: jobId, sequence: 1, state: 'cancelled' } });
  if (o.how !== 'idle clock') await h.push('delivery', control);
  // Real time for the stand-in processes between the steps of the clock, which stands still for a cancel. Each step starts some:
  // behind the 3 s of the stream and the wrap-up time the steps are longer.
  for (const end = Date.now() + 30_000; o.how !== 'cancel' && over().length === 0 && Date.now() < end;) { if (h.inspect(l => l.job(jobId)!.state !== 'ended')) h.clock.advance(h.clock.now() - began < 5000 ? 250 : 2500); await (o.quiet ?? settle)(5); }
  await until(() => over().length > 0, 'the end of the job', 15_000); const ms = h.clock.now() - began;
  await until(() => h.inspect(l => l.pendingOutbox(1, Number.MAX_SAFE_INTEGER)).length === 0, 'the posts');
  return { ms, ends: over().map(s => [s.state, (s.output as Record<string, unknown>).ended, (s.output as Record<string, unknown>).turns]), texts: h.replies(thread).map(r => r.content.text) };
}
/** What endBehindFirstTurn() has to return: an orderly end waits for the text of the turn, a cancel for nothing. */
export function assertFirstTurnKept(r: Awaited<ReturnType<typeof endBehindFirstTurn>>, how: EndBehindFirstTurn, text: string): void {
  if (how === 'cancel') { assert.deepEqual(r.ends, [['cancelled', undefined, undefined]]); assert.equal(r.ms, 0); return; }
  assert.deepEqual(r.ends, [['succeeded', how === 'settle' ? 'settled' : 'idle_wrapup', 1]]); assert.deepEqual(r.texts, [text]);
}
