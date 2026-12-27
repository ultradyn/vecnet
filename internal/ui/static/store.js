// Cached views, the event pump and the hub clock. No DOM: covered by node.
import { createOutage, deadline, SHOWN, waitFor } from './connection-model.js';
import { isNoticeEvent, validNotice } from './notice-model.js';

// Seconds: a poll's wait, and how long it may take in all, as other calls may
// (api.js). That holds the queue for a connection and a slow line as well: a poll
// given up while its answer is on the way starts over, on a slow line for ever.
const WAIT = 25, LIMIT = 75;
const HIDDEN_MS = 45000; // between the polls of a hidden tab
const FULL = 500; // events in one answer at most (PROTOCOL §2.3): there may be more
const BACKLOG_PAGES = 20; // read before what they touched is shown and acked
const RECEIPT_GAP = 250; // receipts for one message come one by one
// A wait poll that answers empty in under a second came from something that
// ignored wait (e.g. a proxy): pause before polling again, growing to a few seconds.
const FAST_EMPTY_MS = 1000, EMPTY_FIRST_MS = 500, EMPTY_MAX_MS = 4000;

// The causes that change only delivery state, for a resource that shows none.
export const DELIVERY_STATE = ['receipt', 'ack'];

const THREAD_TAGS = {
  delivery: ['inbox', 'threads'],
  receipt: ['inbox'],
  thread_updated: ['threads'],
  approval_expired: ['inbox'],
  reaction: [],
};

function isObject(v) { return v !== null && typeof v === 'object' && !Array.isArray(v); }
function stringOrAbsent(v) { return v === undefined || v === null || typeof v === 'string'; }

// tagsFor mirrors opapi.Tags (PROTOCOL §2.13). As there, an event whose data
// would not decode invalidates nothing, whichever field is the wrong type.
export function tagsFor(ev) {
  if (isNoticeEvent(ev)) return validNotice(ev.data) ? ['notices'] : [];
  const type = ev && ev.type, data = ev && ev.data;
  if (type === 'operator_view') {
    if (!isObject(data) || typeof data.reason !== 'string' || !(data.thread_id === null || typeof data.thread_id === 'string')) return [];
    const tags = ['inbox', 'threads', 'peers'];
    if (data.reason === 'subscription') tags.push('subs');
    return data.thread_id ? [...tags, 'thread:' + data.thread_id] : tags;
  }
  const known = type === 'presence' || type === 'directory_updated' || Object.hasOwn(THREAD_TAGS, type);
  if (!known || !isObject(data)) return [];
  const message = data.message;
  if (!stringOrAbsent(data.thread_id) || !stringOrAbsent(data.peer_id)) return [];
  if (message !== undefined && message !== null && !(isObject(message) && stringOrAbsent(message.thread_id))) return [];
  if (type === 'presence' || type === 'directory_updated') return data.peer_id ? ['peers'] : [];
  const thread = type === 'delivery' ? message && message.thread_id : data.thread_id;
  return thread ? [...THREAD_TAGS[type], 'thread:' + thread] : [];
}

export function createStore({ api, now = Date.now, sleep = waitFor, random = Math.random, tab = SHOWN, outage = createOutage(now) }) {
  const live = new Set();       // resources invalidation reaches
  const inflight = new Set();   // running load cycles
  const connWatchers = new Set();
  const restartWatchers = new Set();
  let flushQueued = false, offset = 0, conn = 'connecting';

  function setConn(next) {
    if (next === conn) return;
    conn = next;
    for (const fn of [...connWatchers]) fn(next);
  }

  function setHubNow(iso) {
    const t = Date.parse(iso);
    if (Number.isFinite(t)) offset = t - now();
  }

  // Invalidations made in one tick collapse into one load per resource.
  function flush() {
    flushQueued = false;
    for (const r of [...live]) r.start();
  }
  function queueFlush() {
    if (flushQueued) return;
    flushQueued = true;
    queueMicrotask(flush);
  }

  // A resource loads at most one snapshot at a time and goes round again if it
  // was invalidated meanwhile. It stops being reachable when its last
  // subscriber leaves, and catches up when one returns, so a screen that
  // unmounts stops costing requests.
  //
  // The loader is given the causes since its last good load: the types of the
  // events that named its tag, 'ack' (see pump), 'reconnect' after an outage,
  // what reload() was given, and 'reload' for anything else. ignore lists event
  // types, or 'ack', that cannot change what it loads. afterAck: a batch that
  // delivers into its tag reloads it once, after the ack, not before it as well.
  function resource(tag, loader, { ignore = [], afterAck = false } = {}) {
    const subs = new Set();
    let causes = new Set();
    let value, err = null, dirty = false, running = null, stale = true;

    const notify = () => {
      for (const fn of [...subs]) {
        try { fn(); } catch (e) { console.error(e); }
      }
    };
    async function cycle() {
      await null; // so a loader that throws at once still runs after start()
      do {
        dirty = false;
        const told = causes;
        causes = new Set();
        try {
          value = await loader(told);
          err = null;
          // Invalidations do not reach a resource nobody is listening to, so a
          // load that ends then may already be behind.
          if (live.has(self)) stale = false;
          if (isObject(value) && typeof value.now === 'string') setHubNow(value.now);
        } catch (e) {
          err = e;
          for (const c of told) causes.add(c);
        }
        notify();
      } while (dirty);
      // Same tick as the check above, so no invalidate can fall between them.
      inflight.delete(running);
      running = null;
      notify();
    }
    function start() {
      if (running || !dirty) return running;
      running = cycle();
      inflight.add(running);
      notify();
      return running;
    }
    const self = {
      tag, ignore, afterAck,
      start,
      mark(cause) { causes.add(cause); dirty = true; queueFlush(); },
      // note tells the next load without asking for one.
      note(cause) { causes.add(cause); },
      get: () => value,
      error: () => err,
      loading: () => dirty || running !== null,
      subscribe(fn) {
        const first = subs.size === 0;
        subs.add(fn);
        if (first) {
          live.add(self);
          if (stale) self.mark('reload');
        }
        return () => {
          if (!subs.delete(fn) || subs.size) return;
          live.delete(self);
          dirty = false;
          stale = true;
        };
      },
      async reload(cause = 'reload') {
        causes.add(cause);
        dirty = true;
        await null;
        await (running || start());
      },
      // set replaces the value with one derived locally (the activity feed
      // folding an entry into a loaded page) and tells the subscribers. A
      // load already running still lands afterwards.
      set(v) {
        value = v;
        err = null;
        notify();
      },
    };
    live.add(self);
    return {
      get: self.get, error: self.error, loading: self.loading,
      subscribe: self.subscribe, reload: self.reload, set: self.set,
    };
  }

  function invalidate(...tags) {
    for (const r of live) if (tags.includes(r.tag)) r.mark('reload');
  }
  function invalidateAll() {
    for (const r of live) r.mark('reload');
  }
  // A hub that answers can serve what it could not before. Nothing else would
  // ask again for a load no batch is waiting on: a first load that failed had
  // no event behind it at all.
  function retryFailed(rs = live) {
    for (const r of rs) if (r.error()) r.mark('reload');
  }
  function noteReconnect() {
    for (const r of live) r.note('reconnect');
  }
  // Resolves once nothing is queued or loading. A failed load counts: its
  // error sits on the resource, and the pump decides whether to retry it.
  async function settled() {
    await null;
    while (flushQueued || inflight.size) await Promise.allSettled(inflight);
  }

  // retryable is a load error the same request may get past later: the hub
  // unreachable, 5xx, 429, or anything that is not a hub answer. A 4xx
  // refusal will not change, so it must not wedge the ack.
  function retryable(e) {
    if (!e) return false;
    if (typeof e.status !== 'number') return true;
    return e.status === 0 || e.status === 429 || e.status >= 500;
  }
  function unshownError(rs) {
    for (const r of rs) if (live.has(r) && retryable(r.error())) return r.error();
    return null;
  }

  // The loop behind the PROTOCOL §2.3 status table. An ack stays owed across
  // failures and is paid before the next poll, or a held delivery in the last
  // batch would never reach accepted. A batch is acked only once every
  // snapshot it invalidated has loaded ("accepted once shown"): a load that
  // fails in a way that may pass holds the cursor, backs off and tries again.
  //
  // That order means a snapshot a batch reloaded shows the operator's own
  // deliveries in it as they were before the ack moved them to accepted (one
  // already read still displays queued, not read), and the hub logs no event
  // to the operator for its own ack. So a paid ack reloads the threads of the
  // delivery events it covered; nothing else would ever correct them. An
  // afterAck resource waits for that reload, which holds the next poll and is
  // retried like a batch's own snapshots. When the ack or a snapshot it waits
  // for fails, the resource also loads right then, once.
  //
  // A resource that ignores the event or the ack is not reloaded for it, but the
  // pump waits for it and retries it too: another one's loader may have asked
  // for it, as the thread's matrix does for its history.
  //
  // After a batch of receipts alone the next poll waits RECEIPT_GAP, so the
  // rest of a burst arrives as one batch.
  async function pump(signal) {
    const aborted = () => !!signal && signal.aborted;
    // Each wait owns its abort listener. Completed waits must not accumulate
    // reactions on a shared, pending abort promise for the pump's lifetime.
    const resync = () => {
      if (!signal) return settled();
      if (aborted()) return Promise.resolve();
      return new Promise((resolve, reject) => {
        const cleanup = () => signal.removeEventListener('abort', onAbort);
        const onAbort = () => { cleanup(); resolve(); };
        signal.addEventListener('abort', onAbort, { once: true });
        // Also cover an abort between the initial check and registration.
        if (aborted()) { onAbort(); return; }
        settled().then(
          () => { cleanup(); resolve(); },
          e => { cleanup(); reject(e); },
        );
      });
    };
    const line = outage.stream(random);
    let after, first = true, owed, gap = 0, emptyGap = 0;
    let unshown; // { cursor, rs }: snapshots not all loaded, and the ack they hold, if any
    const accepting = new Set(); // thread tags of delivery events no paid ack covers yet
    const unpaid = () => [...live].filter(r => accepting.has(r.tag));
    const waiting = () => unpaid().filter(r => r.afterAck);
    let skipped = false; // a batch left waiting() out and nothing has loaded them since
    // What the events read and not yet shown touched: event type → tags.
    let batch = new Map(), pages = 0;
    const collect = events => {
      for (const ev of events) {
        const type = ev && ev.type;
        if (!batch.has(type)) batch.set(type, new Set());
        for (const tag of tagsFor(ev)) batch.get(type).add(tag);
      }
      pages++;
      return events.length;
    };
    // show reloads what the batch touched and waits for it. It resolves to
    // undefined once all of it has loaded, or to what the ack at cursor still
    // waits for and why. The loop spends its time parked in a poll, and what an
    // async function has in hand stays alive meanwhile: only these helpers may
    // take hold of a resource or an event, or a closed thread keeps its elements.
    const show = async cursor => {
      const arrived = new Set([...(batch.get('delivery') || [])].filter(t => t.startsWith('thread:')));
      // The resources on this batch's tags: it is acked once they have loaded.
      const rs = new Set();
      for (const [type, tags] of batch) {
        for (const r of live) {
          if (!tags.has(r.tag) || (r.afterAck && arrived.has(r.tag))) continue;
          if (!r.ignore.includes(type)) r.mark(type);
          rs.add(r);
        }
      }
      // A refused or skipped ack leaves these for the next one: an ack
      // accepts every delivery at or before its cursor.
      for (const t of arrived) accepting.add(t);
      skipped = arrived.size > 0;
      gap = batch.size === 1 && batch.has('receipt') ? RECEIPT_GAP : 0;
      forget();
      await resync();
      const error = unshownError(rs);
      return error ? { cursor, rs, error } : undefined;
    };
    const forget = () => { batch = new Map(); pages = 0; };
    // accepted reloads what a paid ack moved on, and returns what the next poll
    // waits for, if anything.
    const accepted = () => {
      const late = waiting().length > 0, rs = unpaid();
      for (const r of rs) if (!r.ignore.includes('ack')) r.mark('ack');
      accepting.clear();
      return late ? { rs } : undefined;
    };
    const refused = () => ({ rs: unpaid() });
    const loadSkipped = () => { for (const r of waiting()) r.mark('delivery'); };
    while (!aborted()) {
      try {
        if (unshown) {
          retryFailed(unshown.rs);
          await resync();
          if (aborted()) break;
          const e = unshownError(unshown.rs);
          if (e) throw e;
          owed = unshown.cursor;
          unshown = undefined;
        }
        if (owed) {
          await api.ack(owed);
          owed = undefined;
          unshown = accepted();
          if (unshown) continue;
        }
        if (gap) {
          await sleep(gap, signal);
          gap = 0;
          if (aborted()) break;
        }
        if (!first && !batch.size && tab.hidden()) {
          emptyGap = 0;
          await sleep(HIDDEN_MS, signal, tab);
          if (aborted()) break;
        }
        // A poll on a dead connection ends too: its abort is an error with
        // status 0, which the catch below takes for an outage. One that ends
        // because the tab was hidden is not.
        // The first one after an outage does not wait either, or the page would
        // hear that the hub is back only at its end.
        const was = line.down();
        const query = first ? { wait: 0 } : { after, wait: was || batch.size || tab.hidden() ? 0 : WAIT };
        const limit = deadline(LIMIT * 1000, signal);
        let page, hid = false;
        const off = tab.onChange(() => { if (query.wait && tab.hidden()) { hid = true; limit.stop(); } });
        const started = now();
        try {
          page = await api.events({ ...query, signal: limit.signal });
        } catch (e) {
          if (!hid || e.status) throw e;
        } finally {
          off();
          limit.done();
        }
        if (aborted()) break;
        if (page === undefined) continue;
        if (page === null) break; // 204: peer disabled
        first = false;
        if (conn === 'reconnecting') noteReconnect();
        setConn('live');
        retryFailed();
        // A drain answers the parked poll with hub_restarting (PROTOCOL §21).
        const hint = page.hub_restarting, ms = isObject(hint) && Number.isFinite(hint.retry_after_ms) ? hint.retry_after_ms : null;
        if (ms === null) line.up(!was);
        for (const fn of [...restartWatchers]) fn(ms);
        after = page.next_cursor || after;
        const n = collect(page.events || []);
        page = null;
        if (!n && ms !== null) {
          emptyGap = 0;
          await sleep(line.hint(ms), signal, outage.or());
          continue;
        }
        if (!batch.size) {
          pages = 0;
          if (query.wait) {
            const took = now() - started;
            if (took >= 0 && took < FAST_EMPTY_MS) {
              if (tab.hidden()) continue;
              emptyGap = emptyGap ? Math.min(emptyGap * 2, EMPTY_MAX_MS) : EMPTY_FIRST_MS;
              await sleep(emptyGap, signal, tab);
              continue;
            }
            if (took >= FAST_EMPTY_MS) emptyGap = 0;
          }
          continue;
        }
        emptyGap = 0;
        // A backlog is read to its end first, so each view loads once for it.
        if (n >= FULL && pages < BACKLOG_PAGES) continue;
        unshown = await show(after);
        if (aborted()) break;
        if (unshown) throw unshown.error;
        owed = after;
      } catch (e) {
        if (aborted() || e.status === 401 || e.status === 403) break;
        emptyGap = 0;
        if (skipped) loadSkipped();
        skipped = false;
        const oldest = e.status === 409 && e.details && e.details.oldest_cursor;
        if (oldest) {
          first = false;
          after = oldest;
          owed = undefined;
          forget();
          invalidateAll();
          await resync();
          continue;
        }
        // A snapshot that failed while the hub answers events is not the
        // stream going offline: the resource shows its own error. It backs
        // off all the same.
        if (!unshown) setConn('reconnecting');
        // A plain refusal of the ack will not change on retry.
        if (e.status >= 400 && e.status < 500 && e.status !== 429) {
          if (owed) unshown = refused();
          owed = undefined;
        }
        await sleep(line.lost(), signal, outage.or(tab));
      }
    }
    line.pause(); // the feed is down alone from here on
    setConn('stopped');
  }

  return {
    resource, invalidate, invalidateAll, settled, setHubNow, pump,
    hubNow: () => now() + offset,
    conn: () => conn,
    // The nav redraws its connection state from this.
    onConn(fn) { connWatchers.add(fn); return () => connWatchers.delete(fn); },
    // fn(retryAfterMs) on a hub_restarting hint, fn(null) on a plain answer.
    onRestart(fn) { restartWatchers.add(fn); return () => restartWatchers.delete(fn); },
  };
}
