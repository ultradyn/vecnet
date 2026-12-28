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
import type { Backend } from '../src/backend.ts';
import { parseConfig } from '../src/config.ts';
import type { LauncherConfig } from '../src/config.ts';
import { startDaemon } from '../src/daemon.ts';
import { openLedger } from '../src/ledger.ts';
import type { Ledger } from '../src/ledger.ts';
import { createFakeBackend } from './fake-backend.ts';
import type { FakeBackend } from './fake-backend.ts';
import { launchDelivery, threadDelivery } from './fixtures.ts';
import { makePrivateDirectory, removeTree } from './fixtures/platform.ts';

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

/** An in-memory EventStream: each push is handled in order, like the real stream. */
export interface MemoryStream extends EventStream { push(type: EventType, data: unknown): Promise<void> }
export function memoryStream(counter = { n: 0 }): MemoryStream {
  const queue: Array<{ ev: VecnetEvent; done(): void; fail(e: unknown): void }> = [];
  let wake: (() => void) | undefined;
  return {
    async run(handler, signal) {
      while (!signal.aborted) {
        const next = queue.shift();
        if (!next) {
          await new Promise<void>(resolve => { wake = resolve; signal.addEventListener('abort', () => resolve(), { once: true }); });
          continue;
        }
        try { await handler(next.ev); next.done(); } catch (e) { next.fail(e); }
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
/** Let pending I/O and microtasks settle without waiting on a condition. */
export async function settle(ms = 60): Promise<void> { await new Promise(resolve => setTimeout(resolve, ms)); }

export interface Harness {
  hub: FakeHub; clock: FakeClock; log: ReturnType<typeof memoryLog>; backend: FakeBackend; cfg: LauncherConfig; dir: string;
  stream: MemoryStream; daemon: Awaited<ReturnType<typeof startDaemon>>; launches: () => number;
  sends(): SendRequest[]; statuses(jobId?: string): JobStatusBody[]; receipts(): ReceiptBody[]; replies(thread?: string): SendRequest[];
  presence(): Array<Record<string, unknown>>; peersCalls(): number;
  inspect<T>(fn: (ledger: Ledger) => T): T;
  push(type: EventType, data: unknown): Promise<void>;
  restart(opts?: { backends?: Map<string, Backend>; beforeRecordRef?: (jobId: string) => void; acceptCursorGap?: boolean; me?: () => Promise<unknown> }): Promise<void>;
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
  let stream = memoryStream(counter);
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
      stream = memoryStream(counter);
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
