import test from 'node:test';
import assert from 'node:assert/strict';
import { createStore } from '../static/store.js';
import { mount } from '../static/thread.js';
import { El, installDom } from './thread-dom-fixture.mjs';

const ME = 'usr_op', A = 'peer_a', B = 'peer_b', THREAD = 'thr_1', TAG = 'thread:' + THREAD;
const at = n => new Date(Date.UTC(2026, 10, 2, 10, 0, n)).toISOString();
const msg = (n, extra = {}) => ({ message_id: 'msg_' + n, thread_id: THREAD, sender: A, recipients: [ME], kind: 'message', priority: 'hold', created_at: at(n), content: { text: 'body ' + n }, ...extra });

// view mounts the real thread view over the real store and a fake hub. hub is
// what the hub holds: a test changes it and calls invalidate.
async function view(t, { messages = [msg(1), msg(2), msg(3)], read = true, focused = true, extra = {} } = {}) {
  const dom = installDom({ focused });
  const hub = {
    messages, hosted: {}, states: {}, deliveries: new Map(), approvals: [], archived: null, title: 'A thread', unread: 0,
    peers: [{ peer_id: ME, name: 'op', kind: 'operator' }, { peer_id: A, name: 'ann', kind: 'session' }, { peer_id: B, name: 'bob', kind: 'session' }],
    calls: { messages: [], matrix: 0, thread: 0 }, receipts: [],
  };
  const cell = (m, recipient) => ({ recipient, delivery_id: 'dly_' + m.message_id + '_' + recipient, display: 'accepted', state: 'accepted', read_at: read ? at(0) : null, ...(hub.deliveries.get(m.message_id + ' ' + recipient) || {}) });
  const row = () => ({ thread: { thread_id: THREAD, title: hub.title, participants: [ME, A, B], message_count: hub.messages.length, budget_remaining: 400 }, archived_at: hub.archived });
  const copy = v => JSON.parse(JSON.stringify(v));
  const api = {
    messages: async (id, { limit, after }) => {
      hub.calls.messages.push(after || '');
      const from = after ? hub.messages.findIndex(m => m.message_id === after) + 1 : 0;
      const page = hub.messages.slice(from, from + limit), more = from + limit < hub.messages.length;
      return copy({ messages: page, next_after: more ? page[page.length - 1].message_id : null, hosted_blobs: hub.hosted, blob_states: hub.states });
    },
    matrix: async () => { hub.calls.matrix++; return copy({ recipients: [ME, B], rows: hub.messages.map(m => ({ message_id: m.message_id, sender: m.sender, cells: m.recipients.map(r => cell(m, r)) })), next_after: null }); },
    thread: async () => { hub.calls.thread++; return copy({ row: row(), files: [], open_approvals: hub.approvals }); },
    peers: async () => copy({ peers: hub.peers }),
    myThreads: async () => copy({ threads: [row().thread] }),
    inbox: async () => ({ unread: hub.unread, unread_by_thread: hub.unread ? { [THREAD]: hub.unread } : {} }),
    archiveThread: async () => { hub.archived = at(9); },
    unarchiveThread: async () => { hub.archived = null; },
    receipt: async (id, state) => { hub.receipts.push([id, state]); },
    ...extra,
  };
  const store = createStore({ api });
  const peers = store.resource('peers', () => api.peers());
  const byId = id => ((peers.get() || {}).peers || []).find(p => p.peer_id === id);
  const main = new El('main'), root = new El('div');
  main.append(root);
  dom.body.append(main);
  const ctx = {
    api, store, me: ME, threadId: THREAD, peers, threads: store.resource('threads', () => api.myThreads()), inboxHead: store.resource('inbox', () => api.inbox()),
    nameOf: id => (byId(id) || {}).name || id, kindOf: id => (byId(id) || {}).kind || '', toast() {},
  };
  const off = mount(root, ctx);
  t.after(() => { off(); dom.restore(); });
  await store.settled();
  const list = root.querySelector('.msgs');
  return { dom, hub, store, ctx, root, main, list, node: n => document.getElementById('m-msg_' + n), settled: () => store.settled() };
}

// draws counts how often the view drew while fn ran: each draw writes the
// reply box's placeholder once.
async function draws(v, fn) {
  const ta = v.root.querySelector('textarea');
  let n = 0;
  Object.defineProperty(ta, 'placeholder', { configurable: true, get: () => '', set: () => { n++; } });
  await fn();
  await v.settled();
  delete ta.placeholder;
  return n;
}

test('a store notification that carries nothing new does not redraw the thread', async t => {
  const v = await view(t);
  assert.equal(v.list.querySelectorAll('.msg').length, 3);
  // Every load notifies three times: as it starts, as it lands and as its
  // cycle ends. Only the middle one can bring news.
  let heard = 0;
  const off = v.ctx.threads.subscribe(() => { heard++; });
  assert.equal(await draws(v, () => v.store.invalidate('threads')), 1);
  off();
  assert.ok(heard >= 3, 'the store told the view ' + heard + ' times');
  // One event reloads history, detail and matrix: one draw for each.
  assert.equal(await draws(v, () => v.store.invalidate(TAG)), 3);
});

test('a rename and a local choice still draw at once', async t => {
  const v = await view(t);
  v.hub.peers = v.hub.peers.map(p => (p.peer_id === A ? { ...p, name: 'anna' } : p));
  assert.equal(await draws(v, () => v.store.invalidate('peers')), 1);
  assert.match(v.node(1).textContent, /anna/);
  assert.equal(await draws(v, () => v.node(1).querySelector('[data-focus="reply"]').click()), 1);
  assert.ok(v.node(1).classList.contains('target'));
  assert.match(v.root.querySelector('.to').textContent, /anna: body 1/);
});

test('a thread that cannot be loaded says so, and the retry that works replaces it', async t => {
  let fail = true;
  const good = { messages: [msg(1)], next_after: null, hosted_blobs: {}, blob_states: {} };
  const v = await view(t, { extra: { messages: async () => { if (fail) throw new Error('hub down'); return good; } } });
  assert.match(v.list.textContent, /Thread unavailable.*hub down/);
  fail = false;
  v.store.invalidate(TAG);
  await v.settled();
  assert.match(v.list.textContent, /body 1/);
  assert.doesNotMatch(v.list.textContent, /unavailable/);
});

// The value lands while its load still counts as running, so the end of the
// first load is news although no value changes with it.
test('a thread with no messages stops loading when its first load ends', async t => {
  const v = await view(t, { messages: [] });
  assert.doesNotMatch(v.list.textContent, /Loading/);
});
