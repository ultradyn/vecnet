// The operator activity feed connection (PROTOCOL §2.13), one per tab: app.js
// opens it and screens subscribe. Events are { type, data }: `ready` on every
// (re)connect and `resync` after a gap mean "refetch"; `message` and `thread`
// carry metadata to fold in (activity-model.js). The feed is lossy and
// unreplayed, so a broken or silent connection is simply reopened, and a hidden
// tab holds none.
import { createSSEParser } from './activity-model.js';
import { retryDelay, SHOWN, waitFor } from './connection-model.js';

const BACKOFF_FIRST = 1000, BACKOFF_MAX = 30000;
// Three missed hub heartbeats (15 s, PROTOCOL §2.3) and the stream is dead.
const SILENT_MS = 45000;

export function createActivity({ api, signal, sleep = waitFor, random = Math.random, tab = SHOWN }) {
  const subs = new Set(), connWatchers = new Set(), restartWatchers = new Set();
  let state = 'connecting';
  const setConn = next => {
    if (next === state) return;
    state = next;
    for (const fn of [...connWatchers]) fn(next);
  };
  const emit = ev => {
    for (const fn of [...subs]) {
      try { fn(ev); } catch (e) { console.error(e); }
    }
  };
  async function loop() {
    let backoff = BACKOFF_FIRST;
    while (!signal.aborted) {
      if (tab.hidden()) {
        setConn('paused');
        await waitFor(null, signal, tab);
        if (!tab.hidden()) setConn('connecting');
        continue;
      }
      const conn = new AbortController();
      let reader, watchdog, restarting = false, restartMs = null, hid = false;
      const cut = () => {
        conn.abort();
        // Also release a pending read when the response ignores fetch's signal.
        if (reader) reader.cancel().catch(() => {});
      };
      signal.addEventListener('abort', cut, { once: true });
      const off = tab.onChange(() => { if (tab.hidden()) { hid = true; cut(); } });
      const arm = () => { clearTimeout(watchdog); watchdog = setTimeout(cut, SILENT_MS); };
      try {
        const r = await api.activity({ signal: conn.signal });
        reader = r.body.getReader();
        if (signal.aborted) return;
        arm();
        const feed = createSSEParser(f => {
          if (restarting) return;
          if (f.event === 'hub_restarting') {
            restarting = true;
            let ms;
            try { ms = JSON.parse(f.data || '{}').retry_after_ms; } catch { /* no hint */ }
            // With a retry_after_ms hint the reconnect waits about that long
            // and onRestart watchers (the restart banner) hear of it; without
            // one the ordinary reconnect policy applies.
            if (Number.isFinite(ms)) {
              restartMs = Math.min(Math.max(ms, 0), 60000);
              for (const fn of [...restartWatchers]) {
                try { fn(restartMs); } catch (e) { console.error(e); }
              }
            }
            setConn('reconnecting');
            cut();
            return; // Transport control never reaches thread/event lists.
          }
          let data;
          try { data = JSON.parse(f.data || '{}'); } catch { return; }
          if (f.event === 'ready') { backoff = BACKOFF_FIRST; setConn('live'); }
          emit({ type: f.event, data });
        });
        const decoder = new TextDecoder();
        for (;;) {
          const { value, done } = await reader.read();
          if (done) break;
          arm();
          feed(decoder.decode(value, { stream: true }));
          if (restarting) break;
        }
      } catch (e) {
        // A refused credential will not change on retry: 401 signs out
        // (api.js), 403 is not the operator.
        if (e && (e.status === 401 || e.status === 403 || e.status === 204)) return;
      } finally {
        clearTimeout(watchdog);
        signal.removeEventListener('abort', cut);
        off();
        conn.abort();
        if (reader) {
          try { await reader.cancel(); } catch { /* the transport already ended */ }
          reader.releaseLock();
        }
      }
      if (signal.aborted) return;
      if (restartMs !== null) {
        // A restart (§21.3): wait the hint ±20%, not a failure backoff.
        await sleep(Math.round(restartMs * (0.8 + 0.4 * random())), signal);
        backoff = BACKOFF_FIRST;
        continue;
      }
      if (hid) continue;
      setConn('reconnecting');
      await sleep(retryDelay(backoff, random), signal, tab);
      backoff = Math.min(backoff * 2, BACKOFF_MAX);
    }
  }
  return {
    async start() { try { await loop(); } finally { setConn('stopped'); } },
    conn: () => state,
    onConn(fn) { connWatchers.add(fn); return () => connWatchers.delete(fn); },
    // onRestart(fn): fn(retryAfterMs) when the hub announces a restart.
    onRestart(fn) { restartWatchers.add(fn); return () => restartWatchers.delete(fn); },
    subscribe(fn) { subs.add(fn); return () => subs.delete(fn); },
  };
}
