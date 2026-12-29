import { HubError } from './errors.ts';
import { SseParser } from './sse.ts';
import type { EventStream, CursorStore, Clock, Log } from './ports.ts';
import type { VecnetEvent } from './wire.ts';

/** The most events in one poll answer (PROTOCOL 2.3): eventsReadLimit of the hub, the same in every release since 0.1.1. */
const FULL_PAGE = 500;
/** So many first polls in a row may bring no page before a stream is tried: a stream can pass where a poll does not. */
const ASK_TRIES = 3;

export function createEventStream(opts: {
  baseUrl: string; credential: string; cursors: CursorStore; clock: Clock; log: Log;
  fetch?: typeof fetch;
  onState?: (s: 'connected' | 'recovering', detail?: string) => void;
  // PROTOCOL 2.3/13.1: explicitly reconcile thread history before resuming.
  // No hook or a rejected hook makes run reject with safe 409 cursor_purged.
  // Honor signal to stop reconciliation when the caller aborts.
  onCursorPurged?: (recovery: {oldestCursor: string; signal: AbortSignal}) => Promise<void>;
  silenceMs?: number; maxBackoffMs?: number;
}): EventStream {
  const fetcher = opts.fetch ?? fetch;
  return {
    async run(handler, signal, onIdle) {
      if (signal.aborted) return {reason:'aborted'};
      // Only this private marker makes history-reconciliation failures terminal.
      const reconciliationFailed = Symbol();
      let cursor = await opts.cursors.load();
      let recoveryAfter: string | undefined;
      let retryMs = 3000, failures = 0, frameless = 0, pollUntil = 0;
      let refusalLogged = false; // One line for each outage; a connection ends it.
      // A caller with onIdle waits until what lies at the hub is read. A plain poll says at once when that is all; a stream says it at its
      // first heartbeat, if it lasts so long. lost: the polls in a row without a page.
      let read = false, lost = 0;
      const idle = () => {read = true;onIdle?.();};
      // PROTOCOL 21.3: a restart that the hub announced is no failure. Wait about
      // its hint once, then retry without growth until restartUntil.
      let restartDelay: number | undefined, restartUntil = 0;
      const maxBackoff = opts.maxBackoffMs ?? 60_000;
      async function advance(next: string): Promise<void> {
        await opts.cursors.save(next);
        cursor = next;
      }
      async function deliver(value: unknown, id?: string): Promise<void> {
        if (!isEvent(value)) {
          opts.log.warn('Skipping invalid event', {cursor:id});
          if (id !== undefined) await advance(id);
          return;
        }
        await handler(value);
        await advance(id ?? value.cursor);
      }
      async function pause(ms: number): Promise<void> {
        try {await opts.clock.sleep(ms,signal);}
        catch {if (!signal.aborted) throw new Error('stream clock failed');}
      }
      const restarting = () => opts.clock.now() < restartUntil;
      function restartHint(hint: unknown): void {
        const ms = hint && typeof hint === 'object' && 'retry_after_ms' in hint ? hint.retry_after_ms : undefined;
        if (typeof ms !== 'number' || !Number.isFinite(ms)) return;
        // The hub accepts a hint of 0, which would poll it without a pause.
        const delay = Math.min(60_000,Math.max(250,ms));
        restartDelay = delay*(0.8+Math.random()*0.4);
        restartUntil = opts.clock.now()+delay+60_000;
      }
      function refused(status: number, body: unknown): void {
        if (refusalLogged || signal.aborted || restarting()) return;
        refusalLogged = true;
        opts.log.warn('Event stream refused',{status,code:errorCode(body)});
      }
      while (!signal.aborted) {
        const asking: boolean = !!onIdle && !!cursor && !read && lost < ASK_TRIES, polling = asking || opts.clock.now() < pollUntil;
        lost = asking ? lost + 1 : 0;
        const controller = new AbortController();
        const connectionSignal = AbortSignal.any([signal,controller.signal]);
        let watchdog: {cancel():void} | undefined;
        let reader: ReadableStreamDefaultReader<Uint8Array> | undefined;
        let receivedFrame = false, pollSucceeded = false, resync = false, streamed = false;
        function armWatchdog() {
          watchdog?.cancel();
          watchdog = opts.clock.timer(opts.silenceMs ?? 45_000, () => controller.abort());
        }
        try {
          armWatchdog();
          const url = new URL('/v1/events',opts.baseUrl);
          const headers = new Headers({Authorization:`Bearer ${opts.credential}`,Accept:polling ? 'application/json' : 'text/event-stream'});
          if (recoveryAfter !== undefined) url.searchParams.set('after',recoveryAfter);
          else if (cursor) {
            if (polling) url.searchParams.set('after',cursor);
            else headers.set('Last-Event-ID',cursor);
          }
          if (polling) url.searchParams.set('wait',asking ? '0' : '25');
          if (asking) headers.set('Cache-Control','no-cache'); // An old page would say that nothing more waits.
          const response = await abortable(fetcher(url,{headers,signal:connectionSignal,redirect:'error'}),connectionSignal);
          if (asking && response.status < 500) lost = ASK_TRIES; // Until its page is here. Behind a 5xx, or no connection, the hub is probably away for a stream too.
          streamed = !!response.headers.get('Content-Type')?.toLowerCase().startsWith('text/event-stream');
          const ends = !asking; // Something between can forbid the polls alone, so what a first poll is told ends nothing: the stream asks once more.
          if (ends && (response.status === 401 || response.status === 403)) {
            await response.body?.cancel();
            return {reason:'auth',status:response.status};
          }
          if (ends && response.status === 410) {
            await response.body?.cancel();
            return {reason:'moved',status:410};
          }
          if (ends && response.status === 204) return {reason:'disabled'};
          if (response.status === 409) {
            const body: unknown = await abortable(response.json(),connectionSignal).catch(()=>undefined);
            const oldest = oldestCursor(body);
            if (oldest !== undefined && recoveryAfter !== oldest) {
              opts.log.warn('cursor_purged; thread-history reconciliation required');
              opts.onState?.('recovering','cursor_purged');
              // The socket watchdog must not time out explicit history recovery.
              watchdog?.cancel();
              controller.abort();
              if (!opts.onCursorPurged) throw reconciliationFailed;
              try {await abortable(opts.onCursorPurged({oldestCursor:oldest,signal}),signal);}
              catch {throw reconciliationFailed;}
              if (signal.aborted) break;
              recoveryAfter = oldest;
              resync = true;
              lost = 0;
            } else refused(409,body);
          } else if (response.ok && response.status !== 204) {
            refusalLogged = false;
            restartUntil = 0;
            if (recoveryAfter !== undefined) {cursor = recoveryAfter;recoveryAfter = undefined;}
            opts.onState?.('connected');
            if (polling && !streamed) {
              const body: unknown = await abortable(response.json(),connectionSignal);
              if (!body || typeof body !== 'object' || !('events' in body) || !Array.isArray(body.events)) throw new Error('bad poll response');
              watchdog?.cancel(); // The complete poll response has arrived.
              for (const e of body.events) {
                await deliver(e);
                if (signal.aborted) break;
              }
              if (!signal.aborted && 'next_cursor' in body && typeof body.next_cursor === 'string' && body.next_cursor !== cursor) await advance(body.next_cursor);
              if ('hub_restarting' in body) restartHint(body.hub_restarting);
              if (!signal.aborted && body.events.length < FULL_PAGE) idle(); // The hub answers a poll at once with what waits.
              pollSucceeded = true;
              lost = 0;
              failures = 0;
            } else {
              if (!streamed || !response.body) {
                await response.body?.cancel();
                throw new Error('bad stream response');
              }
              const parser = new SseParser();
              reader = response.body.getReader();
              while (!connectionSignal.aborted) {
                const {done,value} = await abortable(reader.read(),connectionSignal);
                if (done) {parser.end();break;}
                for (const frame of parser.push(value)) {
                  receivedFrame = true;
                  failures = 0;
                  armWatchdog();
                  if (frame.kind === 'comment') {idle();continue;} // A heartbeat: the hub sends it only behind a read that found no more.
                  if (frame.event === 'hub_restarting') {restartHint({retry_after_ms:frame.retryMs});continue;}
                  if (frame.retryMs !== undefined) retryMs = frame.retryMs;
                  // Priming and retry-only frames carry no application Event.
                  if (frame.data === '') continue;
                  let parsed: unknown;
                  try {parsed = JSON.parse(frame.data);}
                  catch {parsed = undefined;}
                  // Silence still aborts the socket during a slow handler.
                  // Wait for processing and persistence before reconnecting,
                  // so a timed-out connection cannot overlap handlers.
                  await deliver(parsed,frame.id);
                  if (connectionSignal.aborted) break;
                }
              }
            }
          } else {
            // Only the line for this outage needs the body.
            if (!refusalLogged) refused(response.status,await abortable(response.json(),connectionSignal).catch(()=>undefined));
            else await response.body?.cancel();
          }
        } catch (err) {
          if (!signal.aborted && err === reconciliationFailed) throw new HubError(409,'cursor_purged');
          if (!signal.aborted && !restarting()) opts.log.warn('Event stream interrupted');
          if (asking && connectionSignal.aborted) lost = ASK_TRIES; // No answer in 45 s.
        } finally {
          watchdog?.cancel();
          controller.abort();
          if (reader) {try {await reader.cancel();} catch { /* Already closed by abort. */ }reader.releaseLock();}
        }
        if (signal.aborted) break;
        if (resync) continue;
        if (restartDelay !== undefined) {
          const delay = restartDelay;
          restartDelay = undefined;
          await pause(delay);
          continue;
        }
        if ((!polling || streamed) && !restarting()) {
          frameless = receivedFrame ? 0 : frameless + 1;
          if (frameless >= 3) {pollUntil = opts.clock.now()+300_000;frameless=0;}
        }
        if (pollSucceeded) continue;
        const cap = Math.min(maxBackoff,retryMs * 2 ** Math.min(failures,52));
        if (!restarting()) {failures++;opts.onState?.('recovering');}
        await pause(cap*(0.5+Math.random()*0.5));
      }
      return {reason:'aborted'};
    },
  };
}

function isEvent(value: unknown): value is VecnetEvent {
  return !!value && typeof value === 'object' && 'cursor' in value && typeof value.cursor === 'string'
    && 'type' in value && typeof value.type === 'string' && 'at' in value && typeof value.at === 'string' && 'data' in value;
}
// Only something shaped like a code: any other text in a refusal is the server's.
function errorCode(body: unknown): string {
  const error = body && typeof body === 'object' && 'error' in body ? body.error : undefined;
  const code = error && typeof error === 'object' && 'code' in error ? error.code : undefined;
  return typeof code === 'string' && /^[a-z0-9_]{1,64}$/.test(code) ? code : 'unknown';
}
function oldestCursor(body: unknown): string | undefined {
  if (!body || typeof body !== 'object' || !('error' in body)) return;
  const error = body.error;
  if (!error || typeof error !== 'object' || !('code' in error) || error.code !== 'cursor_purged' || !('details' in error)) return;
  const details = error.details;
  if (details && typeof details === 'object' && 'oldest_cursor' in details && typeof details.oldest_cursor === 'string') return details.oldest_cursor;
}
// An injected fetch can ignore AbortSignal. Still release the connection
// promptly, and always observe the pending promise to avoid unhandled rejection.
function abortable<T>(promise: Promise<T>, signal: AbortSignal): Promise<T> {
  return new Promise<T>((resolve,reject) => {
    const abort = () => reject(new Error('stream aborted'));
    if (signal.aborted) {promise.catch(()=>{});abort();return;}
    signal.addEventListener('abort',abort,{once:true});
    promise.then(resolve,reject).finally(()=>signal.removeEventListener('abort',abort));
  });
}
