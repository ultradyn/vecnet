// Server-filtered cursor list. One generation owns all in-flight work.
const PAGE = 50, PAGE_MAX = 200; // the hub caps limit at 200 (PROTOCOL §2.13)
export function threadQuery(filters = {}, me, cursor) {
 const q = { limit: PAGE };
 if (filters.state !== 'all') q.archived = filters.state === 'archived';
 if (filters.q) q.q = filters.q;
 if (filters.mine && me) q.participant = me;
 else if (filters.peer) q.participant = filters.peer;
 if (cursor) q.cursor = cursor;
 return q;
}
export function createThreadList(api, me, changed = () => {}) {
 let generation = 0, alive = true, filters = {}, wanted = PAGE, drop = () => {}, value = { rows: [], next: null, stale: true, loading: false, error: null, cause: null };
 // Resolves to whether the list now shows this load's answer or failure. A
 // load that is replaced resolves false at once, without waiting for the hub.
 // cause keeps the error itself: the store reads its status to decide on a retry.
 // stale means the rows and the cursor are not for the current filters.
 // With a depth it pages on to that many rows and swaps them in together; a
 // page that brings nothing new ends it, whatever its cursor says. A thread
 // that gets a message between two pages moves up past both: when one is
 // missing that belongs above the last row, the first page is read once more.
 async function request(append, depth = 0) {
  const token = ++generation; drop();
  const dropped = new Promise(resolve => { drop = resolve; });
  let rows = new Map(append ? value.rows.map(r => [r.thread.thread_id, r]) : []);
  let next = append ? value.next : null, had, last;
  const read = async (cursor, limit) => ((await Promise.race([api.threads({ ...threadQuery(filters, me, cursor), limit }), dropped])) || {});
  value = { ...value, loading: true }; changed();
  try {
   do {
    had = rows.size;
    const page = await read(next, depth ? Math.min(PAGE_MAX, depth - had) : PAGE);
    if (!alive || token !== generation) return false;
    for (const r of page.threads || []) rows.set(r.thread.thread_id, last = r);
    next = page.next || null;
   } while (next && rows.size < depth && rows.size > had);
   if (depth > PAGE_MAX && value.rows.some(r => !rows.has(r.thread.thread_id) && (!next || r.last_message_at >= last?.last_message_at))) {
    const top = await read(null, PAGE_MAX);
    if (!alive || token !== generation) return false;
    const first = new Map((top.threads || []).map(r => [r.thread.thread_id, r]));
    rows = new Map([...first, ...[...rows].filter(([id]) => !first.has(id))]);
   }
   value = { rows: [...rows.values()], next, stale: false, loading: false, error: null, cause: null };
  } catch (e) {
   if (!alive || token !== generation) return false;
   value = { ...value, loading: false, error: e.message || String(e), cause: e };
  }
  changed();
  return true;
 }
 return {
  state: () => value,
  load: next => { filters = { ...next }; wanted = PAGE; value = { ...value, stale: true }; return request(false); },
  // wanted is the depth asked for, so a refresh that overtakes Load more, or
  // retries one that failed, brings its page too.
  refresh: () => request(false, Math.max(wanted, value.rows.length)),
  more: () => { if (!value.next || value.stale || value.loading) return Promise.resolve(false); wanted = value.rows.length + PAGE; return request(true); },
  // The filters changed: nothing running, and no earlier failure, is about them.
  cancel: () => { ++generation; drop(); value = { ...value, stale: true, error: null, cause: null }; },
  close: () => { alive = false; ++generation; drop(); },
 };
}
export async function bulkArchive(api, ids, archive) {
 const failures = [];
 for (const id of ids) try { await (archive ? api.archiveThread(id) : api.unarchiveThread(id)); } catch (e) { failures.push({ id, error: e.message || String(e) }); }
 return failures;
}


export function participantID(value, directory) {
 const text = value.trim();
 if (!text) return '';
 const peer = (directory || []).map(r => r.peer || r).find(p => p.peer_id === text || p.name === text);
 return peer?.peer_id || null;
}


export function visibleSelection(selected, rows) {
 const visible = new Set(rows.map(r => r.thread.thread_id));
 const ids = new Set([...selected].filter(id => visible.has(id)));
 return { ids, checked: visible.size > 0 && ids.size === visible.size, indeterminate: ids.size > 0 && ids.size < visible.size };
}
