import test from 'node:test';
import assert from 'node:assert/strict';
import { filterPeers, readPeerFilters, savePeerFilters } from '../static/peers-model.js';
import { threadQuery, createThreadList, bulkArchive, participantID, visibleSelection } from '../static/threads-model.js';
const row = (id, extra = {}) => ({ peer: { peer_id: id, name: id, kind: 'session', presence: 'idle', last_seen: null }, ...extra });
test('peer browse hides disabled and archived independently, searches IDs and sorts with a stable bound', () => {
 const rows = [row('peer_z'), row('peer_disabled', { disabled: true }), row('peer_old', { disabled: true, archived_at: 'now' }), row('peer_a')];
 assert.deepEqual(filterPeers(rows).shown.map(p => p.id), ['peer_a', 'peer_z']);
 assert.equal(filterPeers(rows).disabled, 1); assert.equal(filterPeers(rows).archived, 1);
 assert.equal(filterPeers(rows, { showArchived: true }).shown.length, 3);
 assert.equal(filterPeers(rows, { showDisabled: true }).shown.length, 3);
 assert.equal(filterPeers(rows, { q: 'Z', kind: 'session', presence: 'idle', limit: 1 }).shown[0].id, 'peer_z');
 assert.equal(filterPeers(rows, { kind: 'source' }).shown.length, 0);
});
test('peer visibility persists safely and ignores malformed storage', () => {
 let value; const storage = { getItem: () => value, setItem: (_, v) => { value = v; } };
 savePeerFilters(storage, { showDisabled: true, showArchived: false });
 assert.deepEqual(readPeerFilters(storage), { showDisabled: true, showArchived: false });
 value = '{'; assert.deepEqual(readPeerFilters(storage), { showDisabled: false, showArchived: false });
});
test('thread query follows server contract and mine wins over participant', () => {
 assert.deepEqual(threadQuery({ q: 'Hi', peer: 'peer_x', state: 'open' }, 'peer_me'), { limit: 50, archived: false, q: 'Hi', participant: 'peer_x' });
 assert.deepEqual(threadQuery({ state: 'all', mine: true }, 'peer_me', 'cursor'), { limit: 50, participant: 'peer_me', cursor: 'cursor' });
 assert.equal(threadQuery({ state: 'archived' }, '').archived, true);
});
test('thread list drops stale responses and appends cursor pages without duplicates', async () => {
 const pending = []; const api = { threads: q => new Promise(resolve => pending.push({ q, resolve })) };
 const list = createThreadList(api, 'peer_me');
 const first = list.load({ q: 'old' }); const second = list.load({ q: 'new' });
 pending[1].resolve({ threads: [{ thread: { thread_id: 'new' } }], next: '2' }); await second;
 pending[0].resolve({ threads: [{ thread: { thread_id: 'old' } }], next: null }); await first;
 assert.equal(list.state().rows[0].thread.thread_id, 'new');
 const more = list.more(); assert.equal(pending[2].q.cursor, '2');
 pending[2].resolve({ threads: [{ thread: { thread_id: 'new' } }, { thread: { thread_id: 'next' } }], next: null }); await more;
 assert.equal(list.state().rows.length, 2); list.close();
});
test('bulk archive is sequential and reports failures per thread', async () => {
 const calls = []; const failures = await bulkArchive({ archiveThread: async id => { calls.push(id); if (id === 'bad') throw Error('denied'); } }, ['a', 'bad', 'b'], true);
 assert.deepEqual(calls, ['a', 'bad', 'b']); assert.deepEqual(failures, [{ id: 'bad', error: 'denied' }]);
});

test('participant resolution reads the latest directory and rejects unknown text', () => {
 assert.equal(participantID('Alice', [{ peer_id: 'peer_a', name: 'Alice' }]), 'peer_a');
 assert.equal(participantID('peer_a', [{ peer_id: 'peer_a', name: 'Alice' }]), 'peer_a');
 assert.equal(participantID('nobody', []), null); assert.equal(participantID('', []), '');
});
test('recent peers compare timestamps numerically and ignore future self-reported presence', () => {
 const rows = [row('a'), row('b'), row('future')];
 rows[0].peer.last_seen = '2026-11-15T01:00:00Z'; rows[0].presence_at = '2099-01-01T00:00:00Z';
 rows[1].peer.last_seen = '2026-11-15T01:30:00+00:00'; rows[2].presence_at = '2099-01-01T00:00:00Z';
 assert.deepEqual(filterPeers(rows, { now: Date.parse('2026-11-15T02:00:00Z') }).shown.map(p => p.id), ['b', 'a', 'future']);
});

test('thread screen loads once on mount and refreshes exactly once on the threads tag', async () => {
 const { installDom, El } = await import('./activity-dom-fixture.mjs');
 const { createStore } = await import('../static/store.js');
 const { mount } = await import('../static/threads.js');
 const restore = installDom(); let calls = 0;
 const api = { adminPeers: async () => ({ peers: [] }), threads: async () => { calls++; return { threads: [], next: null }; } };
 const store = createStore({ api }); const root = new El('div');
 const off = mount(root, { api, store, me: 'peer_me', nameOf: id => id, replaceRoute() {} });
 try {
  await store.settled(); assert.equal(calls, 1);
  store.invalidate('threads'); await store.settled(); assert.equal(calls, 2);
 } finally { off(); restore(); }
});

test('the participant list offers names without their control and direction characters', async () => {
 const { installDom, El } = await import('./activity-dom-fixture.mjs');
 const { createStore } = await import('../static/store.js');
 const { mount } = await import('../static/threads.js');
 const restore = installDom();
 const api = { adminPeers: async () => ({ peers: [{ peer: { peer_id: 'peer_a', name: 'a\u202enn\u0007' }, disabled: true }] }), threads: async () => ({ threads: [], next: null }) };
 const store = createStore({ api }), root = new El('div');
 const off = mount(root, { api, store, me: 'peer_me', nameOf: id => id, replaceRoute() {} });
 try {
  await store.settled();
  const labels = root.querySelectorAll('option').map(o => o.getAttribute('label')).filter(Boolean);
  assert.deepEqual(labels, ['ann (disabled)']);
 } finally { off(); restore(); }
});

test('background thread refresh keeps loaded depth and selection contains only rendered rows', async () => {
 const calls = [];
 const rows = n => Array.from({ length: n }, (_, i) => ({ thread: { thread_id: 't' + i } }));
 const api = { threads: async q => { calls.push(q); return { threads: q.cursor ? rows(100).slice(50) : rows(q.limit), next: q.cursor ? null : 'more' }; } };
 const list = createThreadList(api, 'me'); await list.load({}); await list.more();
 assert.equal(list.state().rows.length, 100);
 await list.refresh(); assert.equal(calls.at(-1).limit, 100); assert.equal(list.state().rows.length, 100);
 const selected = visibleSelection(new Set(['t0', 't1', 'hidden']), rows(2));
 assert.deepEqual([...selected.ids], ['t0', 't1']); assert.equal(selected.checked, true); assert.equal(selected.indeterminate, false);
 assert.equal(visibleSelection(new Set(['t0']), rows(2)).indeterminate, true);
 list.close();
});
test('archived admin peers remain valid participants', () => {
 assert.equal(participantID('peer_retired', [{ peer: { peer_id: 'peer_retired', name: 'retired' }, disabled: true, archived_at: 'now' }]), 'peer_retired');
});


// The threads page over the real store, with the event pump running against a
// scripted hub: each entry of polls answers one /v1/events call, then it stops.
async function threadsPage(threads, fn, { query, now = Date.now, nameOf = id => id } = {}) {
 const { installDom, El } = await import('./activity-dom-fixture.mjs');
 const { createStore } = await import('../static/store.js');
 const { mount } = await import('../static/threads.js');
 const restore = installDom(), acks = [], calls = [];
 const api = { adminPeers: async () => ({ peers: [] }), ack: async c => { acks.push(c); }, threads: async q => { calls.push(q); return threads(q, calls.length); } };
 const store = createStore({ api, now, random: () => 0.5, sleep: async () => {} }), root = new El('div');
 const shell = store.resource('peers', async () => ({ peers: [] })); let watching = 0;
 const peers = { ...shell, subscribe: fn => { const stop = shell.subscribe(fn); watching++; return () => { watching--; stop(); }; } };
 const off = mount(root, { api, store, me: 'peer_me', nameOf, peers, replaceRoute() {}, query });
 const pump = polls => {
  const stop = new AbortController();
  api.events = async () => { if (polls.length) return polls.shift(); stop.abort(); return { events: [], next_cursor: 'end' }; };
  return store.pump(stop.signal);
 };
 const button = text => root.querySelectorAll('button').find(b => b.textContent === text);
 try { await fn({ root, store, api, acks, calls, pump, button, rows: () => root.querySelectorAll('tr').filter(r => r.getAttribute('data-thread-id')), text: () => root.textContent }); }
 finally { off(); restore(); }
 assert.equal(watching, 0, 'unmount leaves the shell directory');
}
const threadRow = (id, extra = {}) => ({ thread: { thread_id: id, title: 'Title ' + id, participants: ['peer_a'], message_count: 1 }, last_message_at: '2026-11-15T01:00:00Z', ...extra });
const messageIn = thread => ({ type: 'delivery', data: { message: { thread_id: thread } } });

test('the threads page loads by itself once the hub answers again, and offers Retry until then', async () => {
 const { APIError } = await import('../static/api.js');
 let down = true;
 await threadsPage(async () => { if (down) throw new APIError(0, 'network', 'hub unreachable'); return { threads: [threadRow('thr_1')], next: null }; }, async p => {
  await p.store.settled();
  assert.match(p.text(), /hub unreachable/); assert.doesNotMatch(p.text(), /No threads match/);
  assert.equal(p.button('Retry').hidden, false);
  p.button('Retry').on.click({}); await p.store.settled();
  assert.equal(p.calls.length, 2, 'Retry asks again'); assert.equal(p.button('Retry').hidden, false);
  down = false; await p.pump([{ events: [], next_cursor: '1' }]); await p.store.settled();
  assert.equal(p.rows().length, 1); assert.doesNotMatch(p.text(), /hub unreachable/); assert.equal(p.button('Retry').hidden, true);
 });
});
test('a failed filter change is retried with the new filter', async () => {
 const { APIError } = await import('../static/api.js');
 await threadsPage(async (q, n) => { if (n === 2) throw new APIError(503, 'unavailable', 'temporarily down'); return { threads: [threadRow(q.archived ? 'thr_old' : 'thr_open')], next: 'more' }; }, async p => {
  await p.store.settled();
  p.root.querySelector('select').on.change({ target: { value: 'archived' } }); await p.store.settled();
  assert.match(p.text(), /temporarily down/);
  assert.equal(p.button('Load more').disabled, true, 'the cursor on screen belongs to the old filter');
  p.button('Load more').on.click({}); await p.store.settled(); assert.equal(p.calls.length, 2);
  await p.pump([{ events: [], next_cursor: '1' }]); await p.store.settled();
  assert.equal(p.button('Load more').disabled, false);
  assert.deepEqual(p.calls.map(q => q.archived), [false, true, true]);
  assert.deepEqual(p.rows().map(r => r.getAttribute('data-thread-id')), ['thr_old']); assert.doesNotMatch(p.text(), /temporarily down/);
 });
});
test('a filter change does not wait for the load it replaces, nor report its failure', async () => {
 const pending = [];
 await threadsPage(() => new Promise((resolve, reject) => pending.push({ resolve, reject })), async p => {
  const turn = () => new Promise(resolve => setImmediate(resolve));
  await turn(); assert.equal(p.calls.length, 1);
  p.root.querySelector('select').on.change({ target: { value: 'archived' } }); await turn();
  assert.equal(p.calls.length, 2, 'the new filter is asked for at once'); assert.equal(p.calls[1].archived, true);
  pending[0].reject(new Error('old failure')); await turn();
  assert.doesNotMatch(p.text(), /old failure/);
  pending[1].resolve({ threads: [threadRow('thr_old')], next: null }); await p.store.settled();
  assert.equal(p.calls.length, 2); assert.equal(p.rows().length, 1); assert.doesNotMatch(p.text(), /old failure/);
 });
});
test('a threads load that may pass holds the ack; a refusal does not', async () => {
 const { APIError } = await import('../static/api.js');
 const batch = () => [{ events: [], next_cursor: '1' }, { events: [messageIn('thr_1')], next_cursor: '2' }, { events: [], next_cursor: '3' }];
 await threadsPage(async () => { throw new APIError(400, 'invalid', 'bad query'); }, async p => {
  await p.store.settled(); await p.pump(batch());
  assert.deepEqual(p.acks, ['2']); assert.ok(p.calls.length <= 6, 'a refused list is not asked for in a loop: ' + p.calls.length);
 });
 await threadsPage(async (q, n) => { if (n > 1 && n < 5) throw new APIError(503, 'unavailable', 'temporarily down'); return { threads: [threadRow('thr_1')], next: null }; }, async p => {
  await p.store.settled();
  let shownAtAck = null; p.api.ack = async c => { p.acks.push(c); shownAtAck = shownAtAck ?? p.calls.length; };
  await p.pump(batch()); await p.store.settled();
  assert.deepEqual(p.acks, ['2']); assert.equal(shownAtAck, 5, 'acked only once the list loaded');
  assert.equal(p.rows().length, 1); assert.doesNotMatch(p.text(), /temporarily down/);
 });
});
test('a failed Load more recovers without a thread event', async () => {
 const { APIError } = await import('../static/api.js');
 const page = (from, n) => Array.from({ length: n }, (_, i) => threadRow('thr_' + (from + i)));
 let down = false;
 await threadsPage(async q => { if (down) throw new APIError(503, 'unavailable', 'temporarily down'); return { threads: page(q.cursor ? 50 : 0, q.limit), next: 'more' }; }, async p => {
  await p.store.settled(); assert.equal(p.rows().length, 50);
  down = true; p.button('Load more').on.click({}); await new Promise(resolve => setImmediate(resolve)); await p.store.settled();
  assert.match(p.text(), /temporarily down/); assert.equal(p.rows().length, 50);
  down = false; await p.pump([{ events: [], next_cursor: '1' }]); await p.store.settled();
  assert.doesNotMatch(p.text(), /temporarily down/);
 });
});

// A hub's thread list, last message first: at most 200 rows a page, the cursor
// naming the last one. A thread the list did not start with is newer than all.
function threadHub(n) {
 const hub = { ids: Array.from({ length: n }, (_, i) => 't' + i), calls: [] };
 const start = new Map(hub.ids.map((id, i) => [id, new Date(Date.parse('2026-11-15T01:00:00Z') - i).toISOString()]));
 const threadRow = id => ({ ...rowOf(id), last_message_at: start.get(id) || '2026-11-15T01:00:01.000Z' });
 hub.threads = async q => {
  hub.calls.push(q);
  const from = q.cursor ? hub.ids.indexOf(q.cursor) + 1 : 0, ids = hub.ids.slice(from, from + Math.min(200, q.limit));
  return { threads: ids.map(id => threadRow(id)), next: from + ids.length < hub.ids.length ? ids.at(-1) : null };
 };
 return hub;
}
const rowOf = id => threadRow(id);
const loadTo = async (list, n) => { await list.load({}); while (list.state().rows.length < n) await list.more(); };

test('a refresh keeps more than 200 loaded threads and swaps them in one step', async () => {
 const hub = threadHub(310), seen = [];
 const list = createThreadList(hub, 'me', () => seen.push(list.state().rows.length));
 await loadTo(list, 250); hub.calls.length = seen.length = 0;
 hub.ids.unshift('new'); await list.refresh();
 assert.deepEqual(hub.calls.map(q => q.limit), [200, 50]); assert.equal(hub.calls[1].cursor, 't198');
 assert.equal(list.state().rows.length, 250); assert.equal(list.state().rows[0].thread.thread_id, 'new');
 assert.deepEqual(seen, [250, 250], 'the rows never pass through a shorter list');
 assert.deepEqual([...visibleSelection(new Set(['t10', 't240']), list.state().rows).ids], ['t10', 't240']);
 hub.ids.length = 210; await list.refresh();
 assert.equal(list.state().rows.length, 210); assert.equal(list.state().next, null, 'stops where the list ends');
 list.close();
});
test('a thread that moves up between two pages of a refresh keeps its row', async () => {
 for (const moved of ['t240', 't249']) {
  const hub = threadHub(310), page = hub.threads, list = createThreadList(hub, 'me');
  await loadTo(list, 250); hub.calls.length = 0;
  hub.threads = async q => { const r = await page(q); if (hub.calls.length === 1) hub.ids = [moved, ...hub.ids.filter(id => id !== moved)]; return r; };
  await list.refresh();
  const ids = list.state().rows.map(r => r.thread.thread_id);
  assert.equal(ids[0], moved); assert.equal(new Set(ids).size, ids.length);
  assert.deepEqual(Array.from({ length: 250 }, (_, i) => 't' + i).filter(id => !ids.includes(id)), []);
  assert.deepEqual(hub.calls.map(q => [q.limit, q.cursor]), [[200, undefined], [50, 't199'], [200, undefined]]);
  // Nothing moves: no third read, also when a new thread pushes the last one out.
  hub.calls.length = 0; hub.threads = page; hub.ids.unshift('new'); await list.refresh();
  assert.equal(hub.calls.length, 2); assert.equal(list.state().rows[0].thread.thread_id, 'new');
  // One that is gone costs one more read, not a row that comes back.
  hub.calls.length = 0; hub.ids = hub.ids.filter(id => id !== 't100'); await list.refresh();
  assert.equal(hub.calls.length, 3); assert.equal(list.state().rows.some(r => r.thread.thread_id === 't100'), false);
  list.close();
 }
});
test('a refresh that fails or is replaced part way leaves the rows alone', async () => {
 const hub = threadHub(310), list = createThreadList(hub, 'me'), page = hub.threads;
 await loadTo(list, 250);
 hub.threads = async q => { if (q.cursor) throw Error('second page down'); return page(q); };
 assert.equal(await list.refresh(), true); assert.equal(list.state().rows.length, 250); assert.equal(list.state().error, 'second page down');
 let release; hub.threads = q => q.cursor ? new Promise(resolve => { release = () => resolve(page(q)); }) : page(q);
 const old = list.refresh(); while (!release) await new Promise(resolve => setImmediate(resolve));
 hub.calls.length = 0; hub.threads = page; const next = list.load({ q: 'x' }); release();
 assert.equal(await old, false); assert.equal(await next, true); assert.equal(list.state().rows.length, 50);
 list.close();
});
test('a refresh that overtakes Load more still brings the page that was asked for', async () => {
 const hub = threadHub(310), list = createThreadList(hub, 'me');
 await list.load({}); const more = list.more(); await list.refresh();
 assert.equal(await more, false); assert.equal(list.state().rows.length, 100);
 await list.load({ q: 'x' }); await list.refresh(); assert.equal(list.state().rows.length, 50, 'a new filter starts from one page');
 list.close();
});
test('a hub that repeats a page does not keep a refresh asking', async () => {
 let calls = 0; const list = createThreadList({ threads: async () => { calls++; return { threads: [threadRow('t0')], next: 'again' }; } }, 'me');
 await list.load({}); await list.refresh(); assert.equal(calls, 3); assert.equal(list.state().rows.length, 1); list.close();
});
test('a thread event keeps every loaded row and its tick', async () => {
 const hub = threadHub(310);
 await threadsPage(hub.threads, async p => {
  await p.store.settled();
  const settle = async n => { while (p.rows().length < n) await new Promise(resolve => setImmediate(resolve)); };
  for (let n = 100; n <= 250; n += 50) { p.button('Load more').on.click({}); await settle(n); }
  p.root.querySelectorAll('input').find(i => i.getAttribute('aria-label') === 'Select all loaded threads').on.change({ target: { checked: true } });
  await p.pump([{ events: [messageIn('t3')], next_cursor: '1' }]); await p.store.settled();
  assert.equal(p.rows().length, 250);
  assert.equal(p.rows().filter(r => r.querySelector('input').checked).length, 250);
 });
});

// A row's controls: its checkbox, thread link and Archive button.
const inRow = (p, id) => { const tr = p.rows().find(r => r.getAttribute('data-thread-id') === id); return tr && { tr, box: tr.querySelector('input'), link: tr.querySelector('a'), act: tr.querySelector('button') }; };
const tick = (row, checked) => { row.box.checked = checked; row.box.on.change({ target: row.box }); };
const settle = async (p, ...tags) => { p.store.invalidate(...tags); await p.store.settled(); };

test('ticking a row keeps its node and focus, and updates only the selection controls', async () => {
 await threadsPage(threadHub(3).threads, async p => {
  await p.store.settled();
  const row = inRow(p, 't1'), all = p.root.querySelectorAll('input').find(i => i.getAttribute('aria-label') === 'Select all loaded threads');
  assert.equal(p.button('Archive selected').disabled, true);
  row.box.focus(); tick(row, true);
  assert.equal(document.activeElement, row.box); assert.equal(inRow(p, 't1').tr, row.tr);
  assert.equal(all.indeterminate, true); assert.equal(p.button('Archive selected').disabled, false);
  tick(inRow(p, 't0'), true); tick(inRow(p, 't2'), true); assert.equal(all.checked, true); assert.equal(all.indeterminate, false);
  all.checked = false; all.on.change({ target: all });
  assert.equal(p.rows().some(r => r.querySelector('input').checked), false); assert.equal(p.button('Unarchive selected').disabled, true);
 });
});
test('an event in another thread leaves a row armed and focused while its age moves', async t => {
 t.mock.timers.enable({ apis: ['setTimeout'] });
 const hub = threadHub(3); let now = Date.parse('2026-11-15T01:05:00Z'), names = {};
 await threadsPage(hub.threads, async p => {
  await p.store.settled();
  const row = inRow(p, 't1'); assert.match(row.tr.textContent, /5m ago/);
  row.act.focus(); row.act.on.click({}); assert.equal(row.act.textContent, 'Confirm archive');
  now += 60000; hub.ids = ['t2', 'new', 't0', 't1']; await settle(p, 'threads');
  assert.deepEqual(p.rows().map(r => r.getAttribute('data-thread-id')), hub.ids);
  assert.equal(inRow(p, 't1').tr, row.tr); assert.equal(document.activeElement, row.act);
  assert.equal(row.act.textContent, 'Confirm archive'); assert.match(row.tr.textContent, /6m ago/);
  names = { peer_a: 'Renamed' }; await settle(p, 'threads');
  assert.match(inRow(p, 't1').tr.textContent, /Renamed/, 'a rename redraws the row');
  assert.equal(document.activeElement, inRow(p, 't1').act);
  hub.ids = ['t0']; await settle(p, 'threads'); hub.ids = ['t0', 't1']; await settle(p, 'threads');
  assert.equal(inRow(p, 't1').act.textContent, 'Archive', 'a row that left comes back unarmed');
 }, { now: () => now, nameOf: id => names[id] || id });
});
test('a row that is rebuilt and moved keeps focus on the same control', async () => {
 const rows = ['t0', 't1', 't2'].map(id => threadRow(id));
 await threadsPage(async () => ({ threads: rows, next: null }), async p => {
  await p.store.settled();
  for (const [control, n] of [['link', 2], ['box', 3], ['act', 4]]) {
   const before = inRow(p, 't2'); before[control].focus();
   rows.splice(rows.findIndex(r => r.thread.thread_id === 't2'), 1); rows.unshift(threadRow('t2')); rows[0].thread.message_count = n;
   await settle(p, 'threads');
   const after = inRow(p, 't2'); assert.notEqual(after.tr, before.tr); assert.equal(p.rows()[0], after.tr);
   assert.equal(document.activeElement, after[control], control);
   rows.push(rows.shift()); await settle(p, 'threads'); assert.equal(document.activeElement, after[control], control + ' after a move');
  }
 });
});
test('when the focused row leaves, focus goes to the row after it, the one before, then the status line', async () => {
 const hub = threadHub(4);
 await threadsPage(hub.threads, async p => {
  await p.store.settled();
  inRow(p, 't1').link.focus();
  hub.ids = ['t0', 't2', 't3']; await settle(p, 'threads'); assert.equal(document.activeElement, inRow(p, 't2').link);
  // Never another row's Archive: a key pressed again would archive that thread.
  inRow(p, 't2').act.focus();
  hub.ids = ['t0', 't3']; await settle(p, 'threads'); assert.equal(document.activeElement, inRow(p, 't3').box);
  inRow(p, 't3').act.focus();
  hub.ids = ['t0']; await settle(p, 'threads'); assert.equal(document.activeElement, inRow(p, 't0').box);
  hub.ids = []; await settle(p, 'threads'); assert.equal(document.activeElement.getAttribute('role'), 'status'); assert.match(p.text(), /No threads match/);
 });
});
test('Enter held down never presses a confirm button', async () => {
 await threadsPage(threadHub(1).threads, async p => {
  await p.store.settled();
  for (const button of [inRow(p, 't0').act, p.button('Archive selected')]) {
   const stopped = e => { let n = 0; button.on.keydown({ ...e, preventDefault() { n++; } }); return n; };
   assert.equal(stopped({ key: 'Enter', repeat: true }), 1);
   assert.equal(stopped({ key: 'Enter', repeat: false }), 0); assert.equal(stopped({ key: 'Tab', repeat: true }), 0);
  }
 });
});
test('a rename redraws the names in the rows without a threads load', async () => {
 let names = {};
 await threadsPage(threadHub(3).threads, async p => {
  await p.store.settled();
  const person = id => inRow(p, id).tr.querySelectorAll('a')[1], row = inRow(p, 't1');
  const words = row.tr.querySelectorAll('td')[4].childNodes[0]; assert.ok(words);
  row.act.focus(); row.act.on.click({}); await settle(p, 'peers');
  assert.equal(inRow(p, 't1').tr, row.tr, 'the same directory again redraws nothing'); assert.equal(row.act.textContent, 'Confirm archive');
  assert.equal(row.tr.querySelectorAll('td')[4].childNodes[0], words, 'an age that reads the same is not written again');
  person('t1').focus(); names = { peer_a: 'Renamed' }; await settle(p, 'peers');
  assert.equal(p.calls.length, 1); assert.deepEqual(p.rows().map(r => r.querySelectorAll('a')[1].textContent), ['Renamed', 'Renamed', 'Renamed']);
  assert.equal(document.activeElement, person('t1'));
 }, { nameOf: id => names[id] || id });
});
test('a thread archived or unarchived elsewhere changes its chip and its button', async () => {
 let row = threadRow('t0');
 await threadsPage(async () => ({ threads: [row], next: null }), async p => {
  await p.store.settled();
  const shows = () => { const { tr, act } = inRow(p, 't0'); return [tr.querySelectorAll('td')[1].textContent.replace('Title t0', '').trim(), act.textContent]; };
  assert.deepEqual(shows(), ['', 'Archive']);
  for (const [extra, chip, button] of [[{ archived_at: '2026-11-15T01:01:00Z', archived_by: 'peer_me' }, 'archived', 'Unarchive'], [{ archived_at: '2026-11-15T01:01:00Z', archived_by: 'hub' }, 'archived · auto', 'Unarchive'], [{}, '', 'Archive']]) {
   row = threadRow('t0', extra); await settle(p, 'threads'); assert.deepEqual(shows(), [chip, button]);
  }
 }, { query: new URLSearchParams('state=all') });
});
test('a control that a load disables or hides gets focus back, or the status line does', async () => {
 const hub = threadHub(100); let gate = null;
 await threadsPage(async q => { await gate; return hub.threads(q); }, async p => {
  await p.store.settled();
  const more = p.button('Load more'); let open;
  more.focus(); gate = new Promise(resolve => { open = resolve; });
  p.store.invalidate('threads'); await new Promise(resolve => setImmediate(resolve));
  assert.equal(more.disabled, true); document.activeElement = null; // the browser drops focus from a disabled button
  open(); await p.store.settled(); assert.equal(document.activeElement, more);
  more.on.click({}); document.activeElement = null; await new Promise(resolve => setImmediate(resolve));
  assert.equal(p.rows().length, 100); assert.equal(more.hidden, true); assert.equal(document.activeElement, inRow(p, 't50').box, 'the first new row, once there is no more to load');
  p.root.querySelector('select').focus(); await settle(p, 'threads'); assert.equal(document.activeElement.tag, 'select');
  hub.threads = async () => { throw Error('down'); }; await settle(p, 'threads'); p.button('Retry').focus();
  p.button('Retry').on.click({}); await p.store.settled(); assert.equal(document.activeElement, p.button('Retry'), 'a retry that fails keeps focus');
  hub.threads = threadHub(3).threads; p.button('Retry').on.click({}); await p.store.settled(); assert.equal(document.activeElement.getAttribute('role'), 'status');
 });
});
test('after a mouse click, focus does not move on to a control of another thread', async () => {
 const hub = threadHub(100);
 await threadsPage(hub.threads, async p => {
  await p.store.settled(); document.pointer = true;
  const onStatus = () => document.activeElement?.getAttribute('role') === 'status';
  for (const control of ['act', 'box', 'link']) {
   const id = hub.ids[1]; inRow(p, id)[control].focus();
   hub.ids = hub.ids.filter(x => x !== id); await settle(p, 'threads'); assert.ok(onStatus(), control);
  }
  // The same control in its own row, rebuilt, is still the one that was clicked.
  inRow(p, 't0').act.focus(); hub.threads = (page => async q => { const r = await page(q); r.threads[0].thread.message_count = 9; return r; })(hub.threads);
  await settle(p, 'threads'); assert.ok(document.activeElement === inRow(p, 't0').act);
  const more = p.button('Load more'); more.focus(); more.on.click({}); await new Promise(resolve => setImmediate(resolve));
  assert.equal(more.hidden, true); assert.ok(onStatus(), 'the last Load more');
 });
});
test('a thread just archived is not archived again before the list shows it', async () => {
 const hub = threadHub(5), sent = []; let gate = null, fail = false;
 await threadsPage(async q => { const answer = await hub.threads(q); await gate; if (fail) throw Object.assign(Error('down'), { status: 503 }); return answer; }, async p => {
  p.api.archiveThread = async id => { sent.push('archive ' + id); if (id === 't3') throw Error('denied'); };
  p.api.unarchiveThread = async id => { sent.push('unarchive ' + id); };
  await p.store.settled();
  const turn = () => new Promise(resolve => setImmediate(resolve)), press = async id => { const { act } = inRow(p, id); act.on.click({}); act.on.click({}); await turn(); };
  let open; gate = new Promise(resolve => { open = resolve; });
  // A load that began before the archive does not show it.
  p.store.invalidate('threads'); await turn();
  await press('t1'); await press('t1'); assert.deepEqual(sent, ['archive t1']);
  open(); gate = new Promise(resolve => { open = resolve; }); await turn(); await turn();
  await press('t1'); assert.deepEqual(sent, ['archive t1']);
  await press('t2'); assert.deepEqual(sent, ['archive t1', 'archive t2'], 'another thread is not held up');
  await press('t3'); await press('t3'); assert.deepEqual(sent.slice(2), ['archive t3', 'archive t3'], 'one that failed can be tried again');
  // Bulk: only what has not been done, and the other way round is another matter.
  sent.length = 0; for (const id of ['t0', 't1']) tick(inRow(p, id), true);
  p.button('Archive selected').on.click({}); p.root.querySelectorAll('button').find(b => b.textContent === 'Confirm archive selected').on.click({}); await turn();
  assert.deepEqual(sent, ['archive t0']);
  tick(inRow(p, 't1'), true); p.button('Unarchive selected').on.click({}); p.root.querySelectorAll('button').find(b => b.textContent === 'Confirm unarchive selected').on.click({}); await turn();
  assert.deepEqual(sent, ['archive t0', 'unarchive t1']);
  // Once a load has drawn, the buttons mean what they say again.
  gate = null; open(); await p.store.settled(); sent.length = 0;
  await press('t2'); assert.deepEqual(sent, ['archive t2']);
 }, { query: new URLSearchParams('state=all') });
});
