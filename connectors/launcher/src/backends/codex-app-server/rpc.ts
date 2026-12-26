import { realpathSync } from 'node:fs';
import type { Logger as Log } from '../../backend.ts';
import { connectControlProxy } from './control-proxy.ts';
import { connectUnixWebSocket } from './ws.ts';
import { socketPathFor, verifySocket, parseServerVersion, codexVersionCompatibility } from './discover.ts';
type AllowedMethod = string;
const CODEX_OPT_OUT_NOTIFICATIONS = ['item/agentMessage/delta','item/reasoning/textDelta','item/reasoning/summaryTextDelta','item/commandExecution/outputDelta','turn/tokenUsage/updated'];

export interface CodexRpc {
  version: string;
  call<T>(method: AllowedMethod, params: unknown, timeoutMs: number): Promise<T>;
  onNotification(fn: (method: string, params: unknown) => void): void;
  onClose(fn: (why: string) => void): void;
  onRequest(fn: (id: number | string, method: string, params: unknown) => void): void;
  respond(id: number | string, result: unknown): void;
  close(): void;
}
export class CodexRpcError extends Error {
  code: number;
  ambiguous: boolean;
  /** Discovery failure detail; no socket path or server-supplied body. */
  reason?: string;
  constructor(code: number, message: string, ambiguous = false) {
    super(message); this.name = 'CodexRpcError'; this.code = code; this.ambiguous = ambiguous;
  }
}
const allowed: ReadonlySet<string> = new Set<AllowedMethod>([
  'initialize', 'thread/start', 'thread/name/set', 'thread/list', 'thread/read', 'thread/turns/list', 'thread/resume', 'thread/unsubscribe', 'thread/archive', 'turn/start', 'turn/steer', 'turn/interrupt',
]);
// One real turn exceeded 27 MB, and receipt recovery must read whole turns.
export const messageLimit = 64 * 1024 * 1024;
let wholeRead: Promise<unknown> = Promise.resolve();
/** Reads that can reach the limit share this process's memory, so they run one
 * at a time, also those of codex/engine.ts. Return only what must outlive the
 * read. An abort ends the wait at once, but a read that has begun keeps the
 * others out until it has ended. */
export function readInTurn<T>(read: () => Promise<T>, signal: AbortSignal): Promise<T> {
  return new Promise((resolve, reject) => {
    const leave = () => reject(signal.reason);
    if (signal.aborted) { leave(); return; }
    signal.addEventListener('abort', leave, { once: true });
    wholeRead = wholeRead.then(() => signal.aborted ? undefined : read().then(resolve, reject))
      .finally(() => signal.removeEventListener('abort', leave));
  });
}
/** The request that an oversized message answers. Codex writes a result's id
 * first, so only that request has to fail. Without one the message may be a
 * receipt or an approval: close, so that recovery runs. */
export function oversizedReply(start: string, lastId: number): number | undefined {
  const id = Number(/^\{"id":(\d+),"result":/.exec(start)?.[1] ?? NaN);
  return id <= lastId ? id : undefined;
}
type Pending = { resolve(value: unknown): void; reject(error: CodexRpcError): void; timer: ReturnType<typeof setTimeout> };

export async function openCodexRpc(o: { codexHome: string; euid: number; log: Log; timeoutMs: number; env?: NodeJS.ProcessEnv }): Promise<CodexRpc> {
  const log = o.log;
  if (!Number.isFinite(o.timeoutMs) || o.timeoutMs <= 0) throw new RangeError('invalid RPC timeout');
  const pending = new Map<number, Pending>();
  let nextId = 0, ended: string | undefined;
  const limits = { maxMessageBytes: messageLimit, timeoutMs: o.timeoutMs,
    skipOversized(start: string) {
      const id = oversizedReply(start, nextId);
      if (id === undefined) return false;
      const p = pending.get(id);
      if (p) { pending.delete(id); clearTimeout(p.timer); p.reject(new CodexRpcError(-1, 'response_too_large', true)); }
      return true;
    } };
  let ws;
  if (process.platform === 'win32') {
    try { ws = await connectControlProxy(o.codexHome, o.env, limits); }
    catch { throw new CodexRpcError(-1, 'unreachable'); }
  } else {
    const checked = verifySocket(socketPathFor(o.codexHome), o.euid);
    if (!checked.ok) {
      const error = new CodexRpcError(-1, 'unreachable'); error.reason = checked.reason; throw error;
    }
    try { ws = await connectUnixWebSocket(checked.target, limits); }
    catch { throw new CodexRpcError(-1, 'unreachable'); }
  }
  const requests: ((id: number | string, method: string, params: unknown) => void)[] = [];
  const notifications: ((method: string, params: unknown) => void)[] = [], closers: ((why: string) => void)[] = [];
  function finish(why: string) {
    if (ended !== undefined) return;
    ended = why;
    for (const p of pending.values()) { clearTimeout(p.timer); p.reject(new CodexRpcError(-1, 'connection_closed', true)); }
    pending.clear();
    for (const fn of closers) fn(why);
  }
  ws.onMessage(text => {
    let value: unknown;
    try { value = JSON.parse(text); } catch { finish('invalid_json'); ws.close(); return; }
    if (!value || typeof value !== 'object' || Array.isArray(value)) { finish('invalid_rpc'); ws.close(); return; }
    const m = value as Record<string, unknown>;
    if (typeof m.method === 'string') {
      if (Object.hasOwn(m, 'id')) {
        if (typeof m.id === 'number' || typeof m.id === 'string') for (const fn of requests) fn(m.id, m.method, m.params);
        return;
      }
      for (const fn of notifications) fn(m.method, m.params);
      return;
    }
    if (typeof m.id !== 'number') return;
    const p = pending.get(m.id); if (!p) return;
    const hasResult = Object.hasOwn(m, 'result'), hasError = Object.hasOwn(m, 'error');
    if (hasResult === hasError) { finish('invalid_rpc'); ws.close(); return; }
    if (hasError) {
      const error = m.error as Record<string, unknown> | null;
      if (!error || typeof error.code !== 'number' || typeof error.message !== 'string') {
        finish('invalid_rpc'); ws.close(); return;
      }
      pending.delete(m.id); clearTimeout(p.timer);
      p.reject(new CodexRpcError(error.code, error.message));
    } else { pending.delete(m.id); clearTimeout(p.timer); p.resolve(m.result); }
  });
  ws.onClose(() => finish('connection_closed'));
  const rpc: CodexRpc = {
    version: '',
    call<T>(method: AllowedMethod, params: unknown, timeoutMs: number): Promise<T> {
      if (!allowed.has(method)) return Promise.reject(new CodexRpcError(-1, 'forbidden_method'));
      if (ended !== undefined) return Promise.reject(new CodexRpcError(-1, 'connection_closed'));
      if (!Number.isFinite(timeoutMs) || timeoutMs <= 0) return Promise.reject(new RangeError('invalid RPC timeout'));
      let text: string;
      const id = ++nextId;
      try { text = JSON.stringify({ id, method, params }); }
      catch { return Promise.reject(new CodexRpcError(-1, 'invalid_params')); }
      return new Promise<T>((resolve, reject) => {
        const timer = setTimeout(() => {
          pending.delete(id);
          // A sent request may have been accepted even if its response is late.
          reject(new CodexRpcError(-1, 'response_timeout', true));
        }, timeoutMs);
        pending.set(id, { resolve: value => resolve(value as T), reject, timer });
        try { ws.send(text); }
        catch {
          clearTimeout(timer); pending.delete(id);
          reject(new CodexRpcError(-1, 'connection_closed', true));
          finish('connection_closed'); ws.close();
        }
      });
    },
    onRequest(fn) { requests.push(fn); },
    respond(id, result) { ws.send(JSON.stringify({ id, result })); },
    onNotification(fn) { notifications.push(fn); },
    onClose(fn) { if (ended !== undefined) fn(ended); else closers.push(fn); },
    close() { finish('local_close'); ws.close(); },
  };
  try {
    const initialized = await rpc.call<unknown>('initialize', {
      clientInfo: { name: 'vecnet-launcher', title: 'vecnet launcher', version: '0.1.0' },
      capabilities: { experimentalApi: true, optOutNotificationMethods: CODEX_OPT_OUT_NOTIFICATIONS },
    }, o.timeoutMs);
    const returnedHome = initialized && typeof initialized === 'object' ? (initialized as Record<string, unknown>).codexHome : undefined;
    if (returnedHome !== undefined && (typeof returnedHome !== 'string' || realpathSync(returnedHome) !== realpathSync(o.codexHome))) throw new CodexRpcError(-1, 'wrong_codex_home');
    const ua = initialized && typeof initialized === 'object' ? (initialized as Record<string, unknown>).userAgent : undefined;
    const version = typeof ua === 'string' ? parseServerVersion(ua) : null;
    const compatibility = version === null ? 'unsupported' : codexVersionCompatibility(version);
    if (version === null || compatibility === 'unsupported') {
      log.error('refused_version'); throw new CodexRpcError(-1, 'refused_version');
    }
    rpc.version = version;
    if (compatibility === 'tentative') log.info('codex_version_tentative', { version });
    ws.send(JSON.stringify({ method: 'initialized' }));
    return rpc;
  } catch (error) { rpc.close(); throw error; }
}
