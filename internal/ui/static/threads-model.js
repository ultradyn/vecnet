// Server-filtered cursor list. One generation owns all in-flight work.
export function threadQuery(filters = {}, me, cursor) {
 const q = { limit: 50 };
 if (filters.state !== 'all') q.archived = filters.state === 'archived';
 if (filters.q) q.q = filters.q;
 if (filters.mine && me) q.participant = me;
 else if (filters.peer) q.participant = filters.peer;
 if (cursor) q.cursor = cursor;
 return q;
}
export function createThreadList(api, me, changed = () => {}) {
 let generation = 0, alive = true, filters = {}, drop = () => {}, value = { rows: [], next: null, loading: false, error: null, cause: null };
 // Resolves to whether the list now shows this load's answer or failure. A
 // load that is replaced resolves false at once, without waiting for the hub.
 // cause keeps the error itself: the store reads its status to decide on a retry.
 async function request(append, depth = 50) {
  const token = ++generation; drop();
  const dropped = new Promise(resolve => { drop = resolve; });
  value = { ...value, loading: true }; changed();
  try {
   const page = await Promise.race([api.threads({ ...threadQuery(filters, me, append ? value.next : null), limit: depth }), dropped]);
   if (!alive || token !== generation) return false;
   const rows = [...(append ? value.rows : []), ...(page.threads || [])];
   value = { rows: [...new Map(rows.map(r => [r.thread.thread_id, r])).values()], next: page.next || null, loading: false, error: null, cause: null };
  } catch (e) {
   if (!alive || token !== generation) return false;
   value = { ...value, loading: false, error: e.message || String(e), cause: e };
  }
  changed();
  return true;
 }
 return {
  state: () => value,
  load: next => { filters = { ...next }; return request(false); },
  refresh: () => request(false, Math.min(200, Math.max(50, value.rows.length))),
  more: () => value.next && !value.loading ? request(true) : Promise.resolve(false),
  // The filters changed: nothing running, and no earlier failure, is about them.
  cancel: () => { ++generation; drop(); value = { ...value, error: null, cause: null }; },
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
