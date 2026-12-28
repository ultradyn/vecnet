import { spawn } from 'node:child_process';
import type { Environment } from '../../../hub-client/src/platform.ts';
import { closeAfterExit, terminateProcess } from '../../../hub-client/src/platform.ts';
import type { Clock, Log } from '../../../hub-client/src/ports.ts';

/** Shared notification watches. A pooled child is a trigger, never turn
 * input: it carries only the wake priority, never delivery ids or message
 * text, and it never changes a consumer's cursor. */
export type WakeEvent = { priority: 'wake' | 'wake_idle' };
/** A child's own classification of its exit: `terminal` carries the hub's
 * refused status (401/403/204-style) and must not be reconnected by the
 * pool; `reconnect` leaves resubscription to the subscriber. For a child that
 * ended by itself that has the exit code, and a `reason` if the child's last
 * line named one or the system refused the start. Never text of stderr. */
export type WatchEnd = { kind: 'reconnect'; code?: number; reason?: string } | { kind: 'terminal'; status: number };
/** The verified stream a child observes. Every component participates in the
 * sharing key: hub identity, endpoint, stream owner, credential slot, and an
 * explicit discriminator including whether the CLI opened the default stream
 * or a narrowed one. Scopes whose stream identity is unproved must carry an
 * exclusive discriminator so they never pool. */
export type WatchScope = { hubIdentity: string; endpoint: string; streamOwner: string; credentialSlot: string; scope: string };
export type WatchChild = { close(): void; ended: Promise<WatchEnd>; onEvent(f: (event: WakeEvent) => void): () => void };
export type WatchRequest = { scope: WatchScope; revision: string; start: () => WatchChild };
export interface WatchPoolDeps { log: Log }
export interface WatchPool {
  subscribe(request: WatchRequest, notify: (event: WakeEvent) => void, stopped: (end: WatchEnd) => void): () => void;
  close(): Promise<void>;
}

type RecordValue = Record<string, any>;
const obj = (x: unknown): RecordValue => x !== null && typeof x === 'object' && !Array.isArray(x) ? x as RecordValue : {};
const MAX_LINE_BYTES = 1_048_576;

/** Spawn one `watch --json` child with bounded line parsing. Lines that are
 * malformed or oversized yield no wake and no message body; a no-newline
 * stream never grows an unbounded buffer. Terminal classification follows the
 * watch's own last line (cursorless `watch_stopped` with a 2xx-4xx status). */
export function spawnWatchChild(spec: {
  command: { file: string; args: string[]; windowsVerbatimArguments?: boolean; env?: Environment };
  env: Record<string, string>;
  log: Log;
  context?: Record<string, unknown>;
  /** Process port (node's spawn unless a test injects one). */
  spawnChild?: typeof spawn;
}): WatchChild {
  const child = (spec.spawnChild ?? spawn)(spec.command.file, spec.command.args, { env: spec.env, ...spec.command, windowsHide: true, stdio: ['ignore', 'pipe', 'ignore'] });
  const listeners = new Set<(event: WakeEvent) => void>();
  let terminalStatus: number | undefined, reason: string | undefined, settled = false, fenced = false;
  let resolveEnded!: (end: WatchEnd) => void;
  const ended = new Promise<WatchEnd>(resolve => { resolveEnded = resolve; });
  const settle = (end: WatchEnd) => { if (!settled) { settled = true; resolveEnded(end); } };
  const line = (text: string) => {
    try {
      const event = obj(JSON.parse(text));
      // The CLI's own lines have no cursor, and their type is a fixed word.
      reason = event.cursor === '' && typeof event.type === 'string' && /^[a-z_]{1,64}$/.test(event.type) ? event.type : undefined;
      const priority = obj(obj(event.data).message).priority;
      if (event.type === 'delivery' && (priority === 'wake' || priority === 'wake_idle')) {
        // Notification-only: the priority, never ids or message text.
        if (!fenced) for (const f of [...listeners]) f({ priority });
      }
      const status = obj(event.data).status;
      if (event.type === 'watch_stopped' && event.cursor === '' && Number.isInteger(status) && status >= 200 && status < 500) terminalStatus = status;
    } catch { /* The watch stream is a trigger, never turn input. */ }
  };
  // Before anything touches stdout: that is missing when no file descriptor was left for it, and 'error' follows.
  child.once('error', (error: NodeJS.ErrnoException) => {
    spec.log.info('codex_watch_unreachable', spec.context);
    fenced = true; listeners.clear(); settle({ kind: 'reconnect', ...systemCode(error) });
  });
  let buffer = '', skipping = false;
  child.stdout?.setEncoding('utf8');
  child.stdout?.on('data', (chunk: string) => {
    if (fenced) return;
    buffer += chunk;
    for (let nl = buffer.indexOf('\n'); nl !== -1; nl = buffer.indexOf('\n')) {
      const text = buffer.slice(0, nl);
      buffer = buffer.slice(nl + 1);
      if (skipping) { skipping = false; continue; } // Discard the oversized line's remainder.
      if (Buffer.byteLength(text) <= MAX_LINE_BYTES) line(text);
    }
    // An unterminated line must never accumulate without bound.
    if (Buffer.byteLength(buffer) > MAX_LINE_BYTES) { skipping = true; buffer = ''; }
  });
  closeAfterExit(child);
  // 'close' follows the end of stdout, so the stop line has been read.
  child.once('close', code => {
    const itself = !fenced; // The code of a child that close() ended says nothing.
    fenced = true; listeners.clear();
    settle(terminalStatus !== undefined ? { kind: 'terminal', status: terminalStatus }
      : { kind: 'reconnect', ...(itself && code !== null ? { code } : {}), ...(itself && reason ? { reason } : {}) });
  });
  return {
    // Synchronously fence the event callback, then request termination.
    close() { fenced = true; listeners.clear(); terminateProcess(child); },
    ended,
    onEvent(f) { listeners.add(f); return () => { listeners.delete(f); }; },
  };
}

/** The name of a system error, such as ENOENT. Its message can quote a path. */
export function systemCode(error: unknown): { reason?: string } {
  const { code } = obj(error);
  return typeof code === 'string' && /^[A-Z0-9_]{1,32}$/.test(code) ? { reason: code } : {};
}

const WATCH_DELAYS = [1, 2, 4, 8, 15, 30, 60], WATCH_WORKS_MS = 60_000;
/** When one binding's watch may start again. The delay grows with each watch
 * that ends early. A wake, a minute of life or a changed config ends the count.
 * The Claude adapter also counts with it the sends that it cannot start. */
export interface WatchRetry {
  waiting(): boolean;
  started(): void;
  /** It announced a wake. */
  worked(): void;
  failed(end: Extract<WatchEnd, { kind: 'reconnect' }>): void;
  /** It is over for a reason of its owner, or for good. */
  closed(): void;
  reset(): void;
}
export function createWatchRetry(d: {
  clock: Pick<Clock, 'timer'>;
  /** Changes with the config that the watch reads. */
  config: () => string;
  retry: () => void;
  warn: (what: 'failing' | 'recovered', meta: Record<string, unknown>) => void;
}): WatchRetry {
  let failures = 0, told = false, left = 0, config: string | undefined;
  let delay: { cancel(): void } | undefined, life: { cancel(): void } | undefined;
  const changed = () => d.config() !== config;
  function closed() { life?.cancel(); life = undefined; }
  function worked() {
    closed(); failures = 0;
    if (told) { told = false; d.warn('recovered', {}); }
  }
  // In steps, so that a repaired config does not wait for the end of a long delay.
  function step() {
    delay = d.clock.timer(1000, () => {
      delay = undefined; left--;
      if (left > 0 && !changed()) step(); else d.retry();
    });
  }
  return {
    waiting: () => delay !== undefined && !changed(),
    started() {
      closed(); delay?.cancel(); delay = undefined;
      if (changed()) failures = 0;
      config = d.config();
      life = d.clock.timer(WATCH_WORKS_MS, worked);
    },
    worked, closed,
    failed({ code, reason }) {
      closed(); delay?.cancel();
      if (changed()) failures = 0;
      config = d.config(); left = WATCH_DELAYS[Math.min(failures++, WATCH_DELAYS.length - 1)];
      if (failures === 3) {
        told = true;
        d.warn('failing', { failures, ...(code !== undefined ? { code } : {}), ...(reason ? { reason } : {}) });
      }
      step();
    },
    reset() { closed(); delay?.cancel(); delay = undefined; failures = 0; told = false; config = undefined; },
  };
}

type Subscriber = { notify: (event: WakeEvent) => void; stopped: (end: WatchEnd) => void };
type Entry = { key: string; revision: string; child: WatchChild; subscribers: Set<Subscriber> };

/** One child per verified (scope, credential revision). Subscribers with an
 * identical verified scope and revision share a child; any scope component or
 * revision difference isolates. Rotation within a scope replaces the child and
 * detaches old-revision subscribers (they re-verify and may rejoin); late
 * events from a retired source reach nobody. The pool never respawns on its
 * own, and close() waits for every owned child to exit. */
export function createWatchPool(deps: WatchPoolDeps): WatchPool {
  const log = deps.log;
  const entries = new Map<string, Entry>();
  let closed = false, closing: Promise<void> | undefined;
  const keyOf = (scope: WatchScope) => JSON.stringify([scope.hubIdentity, scope.endpoint, scope.streamOwner, scope.credentialSlot, scope.scope]);
  const detach = (entry: Entry, end: WatchEnd) => {
    const subscribers = [...entry.subscribers];
    entry.subscribers.clear();
    for (const s of subscribers) s.stopped(end);
  };
  /** Retire an entry: no later event or end from its child reaches anyone. */
  const retire = (entry: Entry) => {
    entries.delete(entry.key);
    entry.subscribers.clear();
    entry.child.close();
  };
  return {
    subscribe(request, notify, stopped) {
      if (closed) return () => { };
      const key = keyOf(request.scope);
      const existing = entries.get(key);
      if (existing && existing.revision !== request.revision) {
        // A verified credential revision change replaces the scope's child.
        // Subscribers pinned to the old revision detach rather than migrate
        // onto a child opened under credentials they have not verified.
        const detached = [...existing.subscribers];
        retire(existing);
        for (const s of detached) s.stopped({ kind: 'reconnect' });
      }
      let entry = entries.get(key);
      if (!entry) {
        let child: WatchChild;
        try { child = request.start(); }
        catch (error) {
          log.info('delivery_watch_start_failed');
          // Later, because the subscriber has the release only once this returns.
          let released = false;
          queueMicrotask(() => { if (!released && !closed) stopped({ kind: 'reconnect', ...systemCode(error) }); });
          return () => { released = true; };
        }
        entry = { key, revision: request.revision, child, subscribers: new Set() };
        entries.set(key, entry);
        // Fence by source: only the scope's current child delivers events.
        child.onEvent(event => { if (entries.get(key) === entry) for (const s of [...entry!.subscribers]) s.notify(event); });
        void child.ended.then(end => {
          if (entries.get(key) !== entry) return; // Replaced or already retired.
          entries.delete(key);
          detach(entry!, end);
        });
      }
      const subscriber: Subscriber = { notify, stopped };
      entry.subscribers.add(subscriber);
      let active = true;
      return () => {
        if (!active) return;
        active = false;
        const current = entries.get(key);
        if (current?.subscribers.delete(subscriber) && current.subscribers.size === 0) retire(current);
      };
    },
    close(): Promise<void> {
      if (closing) return closing;
      closed = true;
      closing = (async () => {
        const drained: { subscribers: Subscriber[]; ended: Promise<WatchEnd> }[] = [];
        for (const entry of [...entries.values()]) {
          const subscribers = [...entry.subscribers];
          entries.delete(entry.key);
          entry.subscribers.clear();
          entry.child.close();
          drained.push({ subscribers, ended: entry.child.ended });
        }
        for (const { subscribers, ended } of drained) {
          const end = await ended;
          for (const s of subscribers) s.stopped(end);
        }
      })();
      return closing;
    },
  };
}
