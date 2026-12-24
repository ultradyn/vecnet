// Full operator thread browser; requests stay server-filtered and cursor-bounded.
import { h, chip, peerLink, confirmButton } from './dom.js';
import { ago, title } from './format.js';
import { bulkArchive, createThreadList, participantID, visibleSelection } from './threads-model.js';
export function mount(root, ctx) {
 const params = ctx.query || new URLSearchParams();
 const filters = { q: params.get('q') || '', peer: params.get('peer') || '', state: ['all', 'archived'].includes(params.get('state')) ? params.get('state') : 'open', mine: params.get('mine') === '1' };
 let alive = true, timer, busy = false, loaded = false, participantError = '', failures = [], selected = new Set();
 const list = createThreadList(ctx.api, ctx.me, render);
 const search = h('input', { type: 'search', placeholder: 'Search thread titles', 'aria-label': 'Search thread titles', maxlength: 128, value: filters.q, oninput: e => { filters.q = e.target.value; clearTimeout(timer); timer = setTimeout(reload, 250); } });
 const directoryResource = ctx.store.resource('peers', () => ctx.api.adminPeers());
 const directory = () => directoryResource.get()?.peers || [];
 const directoryOptions = () => directory().map(r => { const p = r.peer; return h('option', { value: p.peer_id, label: p.name + (r.archived_at ? ' (archived)' : r.disabled ? ' (disabled)' : '') }); });
 if (filters.mine) filters.peer = '';
 const participant = h('input', { type: 'search', list: 'thread-participants', placeholder: 'Any participant', 'aria-label': 'Participant', value: filters.peer, onchange: e => {
  const id = participantID(e.target.value, directory());
  participantError = id === null ? 'No such participant' : '';
  participant.setAttribute('aria-invalid', String(id === null));
  if (id === null) { render(); return; }
  filters.peer = id; if (id) { filters.mine = false; mineInput.checked = false; } reload();
 } });
 const options = h('datalist', { id: 'thread-participants' }, directoryOptions());
 const state = h('select', { 'aria-label': 'Thread state', onchange: e => { filters.state = e.target.value; selected.clear(); reload(); } }, ['open', 'archived', 'all'].map(v => h('option', { value: v, selected: filters.state === v, text: v[0].toUpperCase() + v.slice(1) })));
 const mineInput = h('input', { type: 'checkbox', checked: filters.mine, onchange: e => { filters.mine = e.target.checked; if (filters.mine) { filters.peer = ''; participant.value = ''; participantError = ''; participant.setAttribute('aria-invalid', 'false'); } reload(); } });
 const mine = h('label', null, mineInput, ' Only mine');
 const body = h('div', { class: 'thread-results' }), status = h('span', { role: 'status', tabindex: '-1' });
 const retry = h('button', { type: 'button', class: 'linkbtn', text: 'Retry', onclick: () => updates.reload() });
 const archive = confirmButton('Archive selected', 'Confirm archive selected', () => act([...selected], true));
 const unarchive = confirmButton('Unarchive selected', 'Confirm unarchive selected', () => act([...selected], false));
 const all = h('input', { type: 'checkbox', 'aria-label': 'Select all loaded threads', onchange: e => { selected = e.target.checked ? new Set(list.state().rows.map(r => r.thread.thread_id)) : new Set(); render(); } });
 const more = h('button', { class: 'btn', text: 'Load more', onclick: async () => { if (await list.more() && list.state().cause) updates.reload(); } });
 root.replaceChildren(h('div', { class: 'dash thread-browser' }, h('h1', { text: 'Threads' }), h('p', { class: 'lede', text: 'Browse conversations across the hub. Archiving tidies the operator view; peers can still read and post.' }), h('div', { class: 'browse-toolbar' }, search, participant, options, state, mine), h('div', { class: 'bulk-toolbar' }, h('label', null, all, ' Select loaded'), archive, unarchive), h('p', { class: 'note' }, status, retry), body, more));
 function url() { const q = new URLSearchParams(); for (const [k, v] of Object.entries(filters)) if (v && v !== 'open') q.set(k, v === true ? '1' : v); ctx.replaceRoute('#threads' + (q.size ? '?' + q : '')); }
 function reload() { if (!alive || participantError) return; selected.clear(); all.checked = false; url(); loaded = false; list.cancel(); return updates.reload(); }
 async function act(ids, archived) {
  if (busy || !ids.length) return;
  busy = true; failures = []; render();
  failures = await bulkArchive(ctx.api, ids, archived);
  if (!alive) return;
  busy = false; selected.clear(); all.checked = false; ctx.store.invalidate('threads'); render();
 }
 function render() {
  if (!alive) return;
  const v = list.state();
  const selection = visibleSelection(selected, v.rows); selected = selection.ids;
  all.checked = selection.checked; all.indeterminate = selection.indeterminate;
  archive.disabled = unarchive.disabled = busy || !selected.size;
  more.hidden = !v.next; more.disabled = v.loading || busy;
  status.textContent = [participantError, busy ? 'Updating threads…' : v.loading ? 'Loading threads…' : `${v.rows.length} threads loaded`, v.error, ...failures.map(f => `${f.id}: ${f.error}`)].filter(Boolean).join(' · ');
  const failed = !!v.error && !participantError;
  if (!failed && document.activeElement === retry) status.focus({ preventScroll: true });
  retry.hidden = !failed;
  body.replaceChildren(v.rows.length ? h('table', null, h('thead', null, h('tr', null, ['Select', 'Thread', 'Participants', 'Messages', 'Last activity', 'Action'].map(text => h('th', { text })))), h('tbody', null, v.rows.map(r => {
   const t = r.thread, id = t.thread_id;
   return h('tr', { 'data-thread-id': id }, h('td', null, h('input', { type: 'checkbox', checked: selected.has(id), 'aria-label': 'Select ' + (t.title || id), onchange: e => { if (e.target.checked) selected.add(id); else selected.delete(id); render(); } })),
    h('td', null, h('a', { href: '#thread/' + id, text: title(t, ctx.me, ctx.nameOf) }), r.archived_at ? [' ', chip(r.archived_by === 'hub' ? 'archived · auto' : 'archived')] : null),
    h('td', null, (t.participants || []).flatMap((id, i) => [i ? ', ' : '', peerLink(id, ctx.nameOf(id))])), h('td', { text: String(t.message_count || 0) }), h('td', { text: ago(r.last_message_at, ctx.store.hubNow()), title: r.last_message_at || '' }), h('td', null, confirmButton(r.archived_at ? 'Unarchive' : 'Archive', r.archived_at ? 'Confirm unarchive' : 'Confirm archive', () => act([id], !r.archived_at))));
  }))) : h('p', { class: 'none', text: v.error ? 'Threads could not be loaded. Retry, or change the filters.' : v.loading ? 'Loading…' : 'No threads match. Try another title, participant or state.' }));
 }
 // A failed load rejects here, so the store retries it and holds the ack until
 // the list has loaded. It needs the original error: the status tells a refusal
 // (4xx), which must not hold the ack, from an outage.
 const updates = ctx.store.resource('threads', async () => {
  if (participantError) return true;
  if (!await (loaded ? list.refresh() : list.load(filters))) return true;
  const { cause } = list.state();
  if (cause) throw cause;
  loaded = true;
  return true;
 });
 const off = updates.subscribe(() => {});
 const offPeers = directoryResource.subscribe(() => { options.replaceChildren(...directoryOptions()); });
 return () => { alive = false; clearTimeout(timer); list.close(); off(); offPeers(); selected.clear(); };
}
