import test from 'node:test';
import assert from 'node:assert/strict';
import { createStore, DELIVERY_STATE } from '../static/store.js';
import { createAvatarCache } from '../static/avatar-model.js';
import { mountAside } from '../static/thread-aside.js';
import { forgetDrafts, mount, unsent } from '../static/thread.js';
import { El, installDom } from './thread-dom-fixture.mjs';

const ME = 'usr_op', A = 'peer_a', B = 'peer_b', THREAD = 'thr_1', TAG = 'thread:' + THREAD;
const at = n => new Date(Date.UTC(2026, 10, 2, 10, 0, n)).toISOString();
const msg = (n, extra = {}) => ({ message_id: 'msg_' + n, thread_id: THREAD, sender: A, recipients: [ME], kind: 'message', priority: 'hold', created_at: at(n), content: { text: 'body ' + n }, ...extra });

// view mounts the real thread view over the real store and a fake hub. hub is
// what the hub holds: a test changes it and calls invalidate.
async function view(t, { messages = [msg(1), msg(2), msg(3)], hosted = {}, read = true, focused = true, extra = {}, shell = {}, sleep } = {}) {
  const dom = installDom({ focused });
  const hub = {
    messages, hosted, states: {}, deliveries: new Map(), approvals: [], archived: null, title: 'A thread', unread: 0,
    peers: [{ peer_id: ME, name: 'op', kind: 'operator' }, { peer_id: A, name: 'ann', kind: 'session' }, { peer_id: B, name: 'bob', kind: 'session' }],
    calls: { messages: [], matrix: 0, thread: 0 }, receipts: [],
  };
  const cell = (m, recipient) => ({ recipient, delivery_id: 'dly_' + m.message_id + '_' + recipient, display: 'accepted', state: 'accepted', read_at: read ? at(0) : null, ...(hub.deliveries.get(m.message_id + ' ' + recipient) || {}) });
  const row = () => ({ thread: { thread_id: THREAD, title: hub.title, participants: [ME, A, B], message_count: hub.messages.length, budget_remaining: 400 }, archived_at: hub.archived, last_message_at: hub.messages.length ? hub.messages[hub.messages.length - 1].created_at : at(0) });
  const copy = v => JSON.parse(JSON.stringify(v));
  const api = {
    messages: async (id, { limit, after }) => {
      hub.calls.messages.push(after || '');
      const from = after ? hub.messages.findIndex(m => m.message_id === after) + 1 : 0;
      const page = hub.messages.slice(from, from + limit), more = from + limit < hub.messages.length;
      return copy({ messages: page, next_after: more ? page[page.length - 1].message_id : null, hosted_blobs: hub.hosted, blob_states: hub.states });
    },
    matrix: async (id, { limit, after }) => {
      if (!after) hub.calls.matrix++;
      const from = after ? hub.messages.findIndex(m => m.message_id === after) + 1 : 0, page = hub.messages.slice(from, from + limit), more = from + limit < hub.messages.length;
      return copy({ recipients: [ME, B], rows: page.map(m => ({ message_id: m.message_id, created_at: m.created_at, sender: m.sender, cells: m.recipients.map(r => cell(m, r)) })), next_after: more ? page[page.length - 1].message_id : null });
    },
    thread: async () => { hub.calls.thread++; return copy({ row: row(), files: [], open_approvals: hub.approvals }); },
    peers: async () => copy({ peers: hub.peers }),
    myThreads: async () => copy({ threads: [row().thread] }),
    inbox: async () => ({ unread: hub.unread, unread_by_thread: hub.unread ? { [THREAD]: hub.unread } : {} }),
    archiveThread: async () => { hub.archived = at(9); },
    unarchiveThread: async () => { hub.archived = null; },
    receipt: async (id, state) => { hub.receipts.push([id, state]); },
    ...extra,
  };
  const store = createStore({ api, sleep });
  const peers = store.resource('peers', () => api.peers());
  const byId = id => ((peers.get() || {}).peers || []).find(p => p.peer_id === id);
  const main = new El('main'), root = new El('div');
  main.append(root);
  dom.body.append(main);
  const ctx = {
    api, store, me: ME, threadId: THREAD, peers, threads: store.resource('threads', () => api.myThreads()), inboxHead: store.resource('inbox', () => api.inbox()),
    nameOf: id => (byId(id) || {}).name || id, kindOf: id => (byId(id) || {}).kind || '', toast() {}, ...shell,
  };
  const off = mount(root, ctx);
  t.after(() => { off(); forgetDrafts(); dom.restore(); });
  await store.settled();
  const list = root.querySelector('.msgs');
  return { dom, hub, store, ctx, root, main, list, off, node: n => document.getElementById('m-msg_' + n), settled: () => store.settled() };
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

test('the reply box names peers without their control and direction characters', async t => {
  const v = await view(t);
  v.hub.peers[1].name = 'a\u202enn\u0007\u001b[2J\u2066';
  v.store.invalidate('peers');
  await v.settled();
  assert.equal(v.root.querySelector('textarea').placeholder, 'Message ann[2J, bob');
});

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
// first load is news although no value changes with it. The history answers
// last here: anything after it would draw again and hide a missed end.
test('the messages show though the first delivery matrix load fails last', async t => {
  const v = await view(t, { extra: { matrix: async () => { for (let i = 0; i < 8; i++) await turn(); throw e503(); } } });
  assert.doesNotMatch(v.list.textContent, /Loading/);
  assert.equal(nodes(v).length, 3);
});

test('a thread with no messages stops loading when its first load ends', async t => {
  const v = await view(t, { messages: [], extra: { messages: async () => { for (let i = 0; i < 5; i++) await turn(); return { messages: [], next_after: null, hosted_blobs: {}, blob_states: {} }; } } });
  assert.ok(v.ctx.threads.get());
  assert.doesNotMatch(v.list.textContent, /Loading/);
});

// ---------- One node per message ----------

const nodes = v => v.list.querySelectorAll('.msg');
const unmoved = (v, before, except = []) => {
  for (const el of before) {
    if (except.includes(el)) continue;
    assert.ok(el.isConnected, el.id + ' was replaced');
    assert.equal(el.moves, 0, el.id + ' was taken out of the page and put back');
  }
};
const reload = async (v, ...tags) => { v.store.invalidate(...tags); await v.settled(); };

test('a reload that changes nothing keeps every message node in place, and its focus', async t => {
  const v = await view(t);
  const before = nodes(v), reply = v.node(2).querySelector('[data-focus="reply"]');
  reply.focus();
  await reload(v, 'peers', 'threads', TAG);
  unmoved(v, before);
  assert.equal(document.activeElement, reply);
});

test('a new message is added without touching the others', async t => {
  const v = await view(t);
  const before = nodes(v);
  v.hub.messages = [...v.hub.messages, msg(4)];
  await reload(v, TAG);
  assert.deepEqual(nodes(v).map(el => el.id), ['m-msg_1', 'm-msg_2', 'm-msg_3', 'm-msg_4']);
  unmoved(v, before);
});

test('a message the hub no longer shows leaves alone, and the next loses its delta', async t => {
  const v = await view(t);
  const [one, two, three] = nodes(v);
  assert.equal(two.querySelector('.dt').textContent, '+1.0s');
  v.hub.messages = v.hub.messages.slice(1);
  await reload(v, TAG);
  assert.equal(one.isConnected, false);
  assert.equal(v.node(2).querySelector('.dt'), null);
  unmoved(v, [three]);
});

test('only the message that changed is rebuilt, and a focused control in it keeps focus', async t => {
  const v = await view(t);
  const before = nodes(v);
  v.node(2).querySelector('[data-focus="reply"]').focus();
  v.hub.messages = v.hub.messages.map(m => (m.message_id === 'msg_2' ? { ...m, reactions: [{ emoji: '👍', peers: [A] }] } : m));
  await reload(v, TAG);
  assert.equal(before[1].isConnected, false);
  assert.match(v.node(2).querySelector('.rx-chip').textContent, /👍1/);
  unmoved(v, before, [before[1]]);
  assert.equal(document.activeElement, v.node(2).querySelector('[data-focus="reply"]'));
});

test('a rename rebuilds the messages that name the peer, and no others', async t => {
  const v = await view(t, { messages: [msg(1), msg(2, { sender: B }), msg(3, { sender: B, in_reply_to: 'msg_1' }), msg(4, { sender: ME, recipients: [A] })] });
  const [, two] = nodes(v);
  v.hub.peers = v.hub.peers.map(p => (p.peer_id === A ? { ...p, name: 'anna' } : p));
  await reload(v, 'peers');
  assert.match(v.node(1).querySelector('header').textContent, /anna/);
  assert.match(v.node(3).querySelector('.reply').textContent, /reply to anna/);
  assert.match(v.node(4).querySelector('.rc').textContent, /anna accepted/);
  assert.match(v.node(4).querySelector('.via').textContent, /anna/);
  unmoved(v, [two]);
  // The kind and the avatar are the directory's too.
  v.hub.peers = v.hub.peers.map(p => (p.peer_id === A ? { ...p, kind: 'launcher' } : p));
  await reload(v, 'peers');
  assert.equal(v.node(1).querySelector('.kind').textContent, 'Launcher');
  unmoved(v, [two]);
});

test('a rename shows in the chip of a message that names the peer nowhere else', async t => {
  const v = await view(t, { messages: [msg(1, { reactions: [{ emoji: '👍', peers: [B] }] }), msg(2)] });
  const title = () => v.node(1).querySelector('.rx-chip').title;
  assert.match(title(), /bob/);
  v.hub.peers = v.hub.peers.map(p => (p.peer_id === B ? { ...p, name: 'robert' } : p));
  await reload(v, 'peers');
  assert.match(title(), /robert/);
});

test('receipts move on a message that is otherwise unchanged', async t => {
  const v = await view(t, { messages: [msg(1, { sender: ME, recipients: [A, B] }), msg(2)] });
  assert.match(v.node(1).querySelector('.rc').textContent, /ann accepted/);
  const before = nodes(v);
  v.hub.deliveries.set('msg_1 ' + A, { display: 'processed', state: 'processed' });
  await reload(v, TAG);
  // Only its receipt line is new: the operator may be selecting its text.
  unmoved(v, before);
  assert.equal(v.node(1).querySelector('.st-processed').textContent, 'ann processed');
  assert.equal(v.node(1).querySelectorAll('.rc').length, 1);
});

test('relative times and approval countdowns keep running on a kept node', async t => {
  const ask = { approval_id: 'apr_1', question: 'Ship it?', options: ['yes', 'no'], expires_at: at(600) };
  const v = await view(t, { messages: [msg(1, { kind: 'approval_request', approval_request: ask }), msg(2)] });
  v.hub.approvals = [{ ...ask, message_id: 'msg_1', addressed_to_me: true }];
  v.store.setHubNow(at(60));
  await reload(v, TAG);
  const [one, two] = nodes(v);
  assert.equal(one.querySelector('.cd').textContent, 'expires in 09:00');
  assert.equal(two.querySelector('.ago').textContent, '58s ago');
  // A redraw that rebuilds neither, a minute later: both have moved on.
  v.store.setHubNow(at(120));
  await reload(v, 'peers');
  unmoved(v, [one, two]);
  assert.equal(one.querySelector('.cd').textContent, 'expires in 08:00');
  assert.equal(two.querySelector('.ago').textContent, '1m ago');
  // The countdown runs out on the kept node; the card is then drawn closed.
  v.store.setHubNow(at(700));
  await reload(v, 'peers');
  await reload(v, 'peers');
  assert.equal(v.node(1).querySelectorAll('button.opt').length, 0);
  assert.equal(v.node(1).querySelector('.apr .st').textContent, 'expired');
});

test('answering an approval redraws its card through every state', async t => {
  const ask = { approval_id: 'apr_1', question: 'Ship it?', options: ['yes', 'no'], expires_at: at(600) };
  let land;
  const sent = new Promise(resolve => { land = resolve; });
  const v = await view(t, { messages: [msg(1, { kind: 'approval_request', approval_request: ask })], extra: { send: () => sent } });
  v.hub.approvals = [{ ...ask, message_id: 'msg_1', addressed_to_me: true }];
  v.store.setHubNow(at(60));
  await reload(v, TAG);
  const options = () => v.node(1).querySelectorAll('button.opt');
  assert.deepEqual(options().map(b => b.disabled), [false, false]);
  options()[0].click();
  assert.deepEqual(options().map(b => b.disabled), [true, true]);
  land({});
  await sent;
  await v.settled();
  await v.settled();
  assert.equal(v.node(1).querySelector('.apr .st').textContent, 'answered: yes');
});

test('an unread message on a kept node is still watched, and loses its mark once read', async t => {
  const v = await view(t, { read: false, focused: false });
  const [one, two, three] = nodes(v);
  assert.equal(v.list.firstElementChild.className, 'newdiv');
  const watched = () => [...v.dom.observers.at(-1).targets].map(el => el.id);
  assert.deepEqual(watched(), ['m-msg_1', 'm-msg_2', 'm-msg_3']);
  v.hub.deliveries.set('msg_1 ' + ME, { read_at: at(9) });
  await reload(v, TAG);
  assert.deepEqual([one, two, three].map(el => el.classList.contains('unread')), [false, true, true]);
  assert.deepEqual(watched(), ['m-msg_2', 'm-msg_3']);
  unmoved(v, [two, three]);
});

test('New moves to a later arrival without moving the messages around it', async t => {
  const v = await view(t, { read: false, focused: false });
  for (const n of [1, 2, 3]) v.hub.deliveries.set('msg_' + n + ' ' + ME, { read_at: at(9) });
  await reload(v, TAG);
  const before = nodes(v);
  v.hub.messages = [...v.hub.messages, msg(4)];
  await reload(v, TAG);
  assert.deepEqual(v.list.children.map(el => el.id || el.className), ['m-msg_1', 'm-msg_2', 'm-msg_3', 'newdiv', 'm-msg_4']);
  unmoved(v, before);
});

// nearView tells the view that these images came within a screen of it, or left.
function nearView(v, ...els) { imageWatch(v, els[0]).say(true, ...els); }
const imageWatch = (v, el) => v.dom.observers.findLast(o => o.rootMargin.startsWith('100%') && o.targets.has(el));
const picture = (c, extra) => ({ sha256: c.repeat(64), name: c + '.png', media_type: 'image/png', size: 10, ...extra });
const landed = async () => { for (let i = 0; i < 8; i++) await turn(); };

test('a picture is fetched when it comes near the view, and its arrival leaves the message alone', async t => {
  const asked = [], land = {};
  const v = await view(t, {
    messages: [msg(1, { attachments: [picture('a'), picture('b')] }), msg(2, { attachments: [picture('c')] }), msg(3, { attachments: [picture('a')] })],
    hosted: { msg_1: ['a'.repeat(64), 'b'.repeat(64)], msg_2: ['c'.repeat(64)], msg_3: ['a'.repeat(64)] },
    extra: { blob: sha => { asked.push(sha[0]); return new Promise(resolve => { land[sha[0]] = () => resolve(new Blob(['x'], { type: 'image/png' })); }); } },
  });
  const before = nodes(v), waits = v.list.querySelectorAll('.thumb.wait');
  assert.equal(waits.length, 4);
  assert.deepEqual(asked, [], 'fetched with nothing near the view');
  nearView(v, waits[0], waits[1]);
  assert.deepEqual(asked, ['a', 'b']);
  const reply = v.node(1).querySelector('[data-focus="reply"]');
  reply.focus();
  // Just above the bottom: the picture has its placeholder's size, so it stays.
  Object.assign(v.main, { scrollHeight: 2000, clientHeight: 900, scrollTop: 1060 });
  v.main.fire('scroll');
  const n = await draws(v, async () => { land.a(); await landed(); });
  assert.equal(n, 0, 'an arriving picture drew the whole thread');
  assert.equal(v.main.scrollTop, 1060);
  unmoved(v, before);
  assert.equal(document.activeElement, reply);
  // The same bytes in two messages: one fetch, both shown.
  assert.ok(v.node(1).querySelector('button.thumb img') && v.node(3).querySelector('button.thumb img'));
  assert.equal(v.node(1).querySelectorAll('.atts')[0].children[0].getAttribute('data-focus'), 'thumb-' + 'a'.repeat(64));
  assert.equal(v.node(1).querySelectorAll('.thumb.wait').length, 1);
  assert.deepEqual(asked, ['a', 'b']);
  // A message rebuilt for another reason draws its picture from the cache, and
  // one still loading goes on loading.
  v.node(1).querySelector('button.thumb').focus();
  v.hub.messages[0].reactions = [{ emoji: '👍', peers: [A] }];
  await reload(v, TAG);
  assert.equal(document.activeElement, v.node(1).querySelector('button.thumb'));
  land.b();
  await landed();
  assert.equal(v.node(1).querySelectorAll('button.thumb img').length, 2);
  assert.deepEqual(asked, ['a', 'b']);
  // A message that is gone is not watched any more.
  const c = v.node(2).querySelector('.thumb.wait'), io = imageWatch(v, c);
  v.hub.messages = [v.hub.messages[0]];
  await reload(v, TAG);
  assert.equal(io.targets.has(c), false);
  v.off();
  assert.equal(io.targets.size, 0);
});

test('a placeholder moves only while it is near the view', async t => {
  const v = await view(t, {
    messages: [msg(1, { attachments: [picture('a')] }), msg(2, { attachments: [picture('b')] })],
    hosted: { msg_1: ['a'.repeat(64)], msg_2: ['b'.repeat(64)] },
    extra: { blob: () => new Promise(() => {}) },
  });
  const [a, b] = v.list.querySelectorAll('.thumb.wait'), io = imageWatch(v, a), moving = () => [a, b].map(el => el.style.animationPlayState);
  io.say(false, a);
  io.say(true, b);
  assert.deepEqual(moving(), ['paused', 'running']);
  io.say(true, a);
  io.say(false, b);
  assert.deepEqual(moving(), ['running', 'paused']);
});

test('the margin is on whatever scrolls the thread: the column, or the page on a phone', async t => {
  const v = await view(t, { messages: [msg(1, { attachments: [picture('a')] })], hosted: { msg_1: ['a'.repeat(64)] }, extra: { blob: () => new Promise(() => {}) } });
  const wait = v.node(1).querySelector('.thumb.wait');
  assert.equal(imageWatch(v, wait).root, v.main);
  const wide = imageWatch(v, wait);
  v.main.overflowY = 'visible';
  v.hub.messages.push(msg(2));
  await reload(v, TAG);
  assert.equal(imageWatch(v, wait).root, null);
  assert.equal(wide.targets.size, 0);
});

test('a picture that takes the place of a chip keeps the view at the bottom, if it was there', async t => {
  let up = false;
  const v = await view(t, { messages: [msg(1, { attachments: [picture('a')] })], hosted: { msg_1: ['a'.repeat(64)] }, extra: { blob: async () => { if (!up) throw e503(); return new Blob(['x'], { type: 'image/png' }); } } });
  t.mock.timers.enable({ apis: ['setTimeout'] });
  nearView(v, v.node(1).querySelector('.thumb.wait'));
  await landed();
  const chip = v.node(1).querySelector('.att');
  nearView(v, chip);
  Object.assign(v.main, { scrollHeight: 2000, clientHeight: 900, scrollTop: 1100 });
  up = true;
  t.mock.timers.tick(10000);
  await landed();
  assert.ok(v.node(1).querySelector('button.thumb'));
  assert.equal(v.main.scrollTop, 2000);
});

test('attachments redraw when the hub hosts them, a picture arrives, or an R2 file ends', async t => {
  const sha = 'a'.repeat(64), blob = 'blo_1';
  let arrive;
  const bytes = new Promise(resolve => { arrive = resolve; });
  const v = await view(t, {
    messages: [
      msg(1, { attachments: [{ sha256: sha, name: 'shot.png', media_type: 'image/png', size: 10, origin_url: 'https://files.example/shot.png' }] }),
      msg(2, { attachments: [{ sha256: 'b'.repeat(64), blob_id: blob, name: 'trace.log', media_type: 'text/plain', size: 10, retention_class: 'keep' }] }),
      msg(3),
    ],
    extra: { blob: () => bytes },
  });
  const three = v.node(3);
  assert.equal(v.node(1).querySelectorAll('.thumb').length, 0, 'the hub does not host it yet');
  v.hub.hosted = { msg_1: [sha] };
  v.hub.states = { [blob]: { state: 'purged' } };
  await reload(v, TAG);
  assert.ok(v.node(1).querySelector('.thumb.wait'));
  assert.ok(v.node(2).querySelector('.att.r2').classList.contains('s-purged'));
  nearView(v, v.node(1).querySelector('.thumb.wait'));
  arrive(new Blob(['x'], { type: 'image/png' }));
  await bytes;
  for (let i = 0; i < 5; i++) await new Promise(resolve => setImmediate(resolve));
  assert.ok(v.node(1).querySelector('button.thumb img'));
  unmoved(v, [three]);
});

test('a picture and an avatar that failed to load come without a redraw once the hub is back', async t => {
  const sha = 'a'.repeat(64);
  let up = false, face = null;
  const load = async (type = 'image/png') => { if (!up) throw e503(); return new Blob(['x'], { type }); };
  const avatars = createAvatarCache({ api: { avatar: () => load() }, URL });
  t.after(() => avatars.release());
  const v = await view(t, {
    messages: [msg(1, { attachments: [{ sha256: sha, name: 'shot.png', media_type: 'image/png', size: 10 }] }), msg(2)],
    extra: { blob: () => load() }, shell: { avatars, avatarOf: () => face },
  });
  const settle = async () => { for (let i = 0; i < 8; i++) await turn(); };
  const seen = () => [!!v.node(1).querySelector('button.thumb img'), v.list.querySelectorAll('.av.pic').length];
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'], now: Date.now() });
  v.hub.hosted = { msg_1: [sha] }; // both images are first asked for here
  face = 'b'.repeat(64);
  await reload(v, TAG);
  nearView(v, v.node(1).querySelector('.thumb.wait'));
  await settle();
  assert.deepEqual(seen(), [false, 0]);
  nearView(v, v.node(1).querySelector('.att'));
  up = true;
  await reload(v, 'peers', TAG);
  assert.deepEqual(seen(), [false, 0]);
  t.mock.timers.tick(10000);
  await settle();
  assert.deepEqual(seen(), [true, 2]);
});

test('a kept R2 chip follows its deadline and its checksum', async t => {
  const file = (id, extra) => ({ attachments: [{ sha256: 'b'.repeat(64), blob_id: id, name: id, media_type: 'text/plain', size: 10, ...extra }] });
  const v = await view(t, { messages: [msg(1, file('blo_1', { retention_class: '1d', expires_at: at(3600) })), msg(2, file('blo_2', { retention_class: 'keep' })), msg(3)] });
  const chip = n => v.node(n).querySelector('.att.r2');
  v.store.setHubNow(at(60));
  await reload(v, TAG);
  assert.equal(chip(1).querySelector('.ret').textContent, 'Expires in 59 min');
  assert.ok(chip(2).classList.contains('unv') && chip(2).querySelector('.unv-tag'));
  const three = v.node(3);
  // Only the clock moves, then only the checksum: each redraws its own chip.
  v.store.setHubNow(at(1800));
  await reload(v, 'peers');
  assert.equal(chip(1).querySelector('.ret').textContent, 'Expires in 30 min');
  v.hub.states.blo_2 = { state: 'available', sha256_verified: true, integrity: { algorithm: 'sha256', verified: true, value: 'b'.repeat(64) } };
  await reload(v, TAG);
  assert.equal(chip(2).classList.contains('unv'), false);
  assert.equal(chip(2).querySelector('.unv-tag'), null);
  unmoved(v, [three]);
});

test('the reply target and Show full text redraw their own message', async t => {
  const spill = { sha256: 'c'.repeat(64), name: 'message.md', media_type: 'text/markdown', size: 40 };
  const v = await view(t, {
    messages: [msg(1, { metadata: { 'vecnet.spilled': true }, attachments: [spill] }), msg(2), msg(3)],
    extra: { blob: async () => new Blob(['the whole text'], { type: 'text/markdown' }) },
  });
  const [, two, three] = nodes(v);
  assert.ok(three.classList.contains('target'), 'the newest message from someone else is the default target');
  two.querySelector('[data-focus="reply"]').click();
  assert.deepEqual([two, three].map(el => el.classList.contains('target')), [true, false]);
  v.node(1).querySelector('.showfull').click();
  for (let i = 0; i < 5; i++) await new Promise(resolve => setImmediate(resolve));
  assert.equal(v.node(1).querySelector('.full').textContent, 'the whole text');
  // A reaction rebuilds the message being read; it stays scrolled where it was.
  v.node(1).querySelector('.full').scrollTop = 120;
  v.hub.messages[0].reactions = [{ emoji: '👍', peers: [A] }];
  await reload(v, TAG);
  assert.ok(v.node(1).querySelector('.rx-chip'));
  assert.equal(v.node(1).querySelector('.full').scrollTop, 120);
  v.node(1).querySelector('.showfull').click();
  assert.equal(v.node(1).querySelector('.full'), null);
  unmoved(v, [two, three]);
});

test('an open reaction picker stays open and expanded while other messages arrive', async t => {
  const v = await view(t);
  const before = nodes(v), btn = () => document.getElementById('rx-btn-msg_2');
  btn().click();
  const picker = v.root.querySelector('.rx-pick'), focused = document.activeElement;
  assert.ok(picker.contains(focused));
  v.hub.messages = [...v.hub.messages, msg(4)];
  await reload(v, TAG);
  assert.equal(picker.hidden, false);
  assert.equal(btn().getAttribute('aria-expanded'), 'true');
  assert.equal(document.activeElement, focused);
  assert.equal(v.node(2).querySelectorAll('.rx-btn').length, 1);
  unmoved(v, before);
});

test('an open picker takes the button of a kept message with it', async t => {
  const v = await view(t);
  const btn = () => document.getElementById('rx-btn-msg_2');
  btn().click();
  const first = btn();
  v.hub.messages.unshift(msg(0));
  await reload(v, TAG);
  assert.notEqual(btn(), first, 'the picker is placed again only by a new button');
});

test('a new avatar and the end of the day redraw the messages they change', async t => {
  t.mock.timers.enable({ apis: ['Date'], now: Date.parse(at(60)) });
  let hash = 'one';
  const avatars = { state: (id, h) => ({ state: 'ok', url: 'blob:' + h }), broken() {} };
  const v = await view(t, { messages: [msg(1), msg(2, { sender: B })], shell: { avatars, avatarOf: id => (id === A ? hash : null) } });
  const two = v.node(2);
  assert.equal(v.node(1).querySelector('.av img').getAttribute('src'), 'blob:one');
  hash = 'two';
  await reload(v, 'peers');
  assert.equal(v.node(1).querySelector('.av img').getAttribute('src'), 'blob:two');
  unmoved(v, [two]);
  // Yesterday's messages carry their date.
  assert.match(two.querySelector('.t').textContent, /^\d\d:\d\d$/);
  t.mock.timers.setTime(Date.parse(at(60)) + 86400000);
  await reload(v, 'peers');
  assert.match(v.node(2).querySelector('.t').textContent, /Nov/);
});

// markup is a node as text: tags, attributes and words.
function markup(n) {
  if (!(n instanceof El)) return n.textContent;
  const attrs = [...n.attrs].filter(([k]) => k !== 'data-focus').map(([k, v]) => k + '=' + (k === 'class' ? v.split(' ').filter(c => c !== 'target').join(' ') : v)).sort();
  return '<' + [n.tagName, ...attrs].join(' ') + '>' + n.childNodes.map(markup).join('') + '</>';
}

// The kept list must read as one drawn from nothing, whatever changed.
test('after any run of changes the kept messages equal a fresh mount of the thread', async t => {
  let seed = 7;
  const pick = n => (seed = (seed * 48271) % 2147483647) % n;
  const ask = { approval_id: 'apr_1', question: 'Ship it?', options: ['yes', 'no'], expires_at: at(90000) }; // never runs out: only the view that saw it would say so
  const v = await view(t, {
    messages: [msg(1), msg(2, { kind: 'approval_request', approval_request: ask }), msg(3, { sender: ME, recipients: [A, B] }), msg(4, { in_reply_to: 'msg_1' }),
      msg(5, { attachments: [{ sha256: 'b'.repeat(64), blob_id: 'blo_1', name: 'trace.log', media_type: 'text/plain', size: 10, retention_class: '1d', expires_at: at(5000) }] })],
  });
  let clock = 60, n = 5;
  v.store.setHubNow(at(clock));
  const any = () => v.hub.messages[pick(v.hub.messages.length)];
  const changes = [
    () => { v.hub.messages.push(msg(++n, { sender: pick(2) ? A : B, in_reply_to: pick(2) ? any().message_id : null })); },
    () => { if (v.hub.messages.length > 3) v.hub.messages.shift(); },
    () => { any().reactions = [{ emoji: '👍', peers: [pick(2) ? A : B] }]; },
    () => { delete any().reactions; },
    () => { const m = any(); v.hub.deliveries.set(m.message_id + ' ' + m.recipients[0], { display: 'read', state: 'read' }); },
    () => { const p = v.hub.peers[1 + pick(2)]; p.name += 'x'; },
    () => { const p = v.hub.peers[1 + pick(2)]; p.kind = p.kind === 'session' ? 'dot' : 'session'; },
    () => { v.hub.states = { blo_1: { state: ['available', 'unavailable', 'purged'][pick(3)] } }; },
    () => { v.hub.approvals = v.hub.approvals.length ? [] : [{ ...ask, message_id: 'msg_2', addressed_to_me: pick(2) === 1 }]; },
    () => { clock += 40; v.store.setHubNow(at(clock)); },
  ];
  for (let i = 0; i < 60; i++) {
    for (let j = 0; j <= pick(3); j++) changes[pick(changes.length)]();
    await reload(v, 'peers', TAG);
    const root = new El('div');
    v.main.append(root);
    const off = mount(root, v.ctx);
    try {
      await v.settled();
      await reload(v, 'peers'); // both read the same second of the hub's clock
      const [now, fresh] = [v.list, root.querySelector('.msgs')].map(l => l.childNodes.map(markup));
      const bad = fresh.findIndex((x, k) => x !== now[k]);
      assert.equal(now[bad], fresh[bad], 'after change ' + i);
      assert.equal(now.length, fresh.length);
    } finally {
      off();
      root.remove();
    }
  }
});

// ---------- The header's controls ----------

const archive = v => v.root.querySelectorAll('.thead button').find(b => /rchive/.test(b.textContent));

test('an armed Archive stays armed and focused through a redraw, and still archives', async t => {
  const v = await view(t);
  const btn = archive(v);
  btn.focus();
  btn.click();
  assert.equal(btn.textContent, 'Confirm archive');
  v.hub.title = 'Renamed';
  v.hub.unread = 2;
  await reload(v, 'peers', 'inbox', TAG);
  assert.equal(v.root.querySelector('h1').textContent, 'Renamed');
  assert.equal(archive(v), btn);
  assert.equal(btn.textContent, 'Confirm archive');
  assert.equal(document.activeElement, btn);
  btn.click();
  await v.settled();
  assert.equal(v.hub.archived, at(9));
});

test('Archive follows the thread: archived elsewhere, it disarms and offers Unarchive', async t => {
  const v = await view(t);
  archive(v).focus();
  archive(v).click();
  v.hub.archived = at(8);
  await reload(v, TAG);
  assert.equal(archive(v).textContent, 'Unarchive');
  // A new button, in the place the keyboard was.
  assert.equal(document.activeElement, archive(v));
  assert.equal(archive(v).classList.contains('armed'), false);
  assert.match(v.root.querySelector('.archived-note').textContent, /^Archived\./);
  // One click arms, the second unarchives: the first click did not carry over.
  archive(v).click();
  assert.equal(archive(v).textContent, 'Confirm unarchive');
  assert.equal(v.hub.archived, at(8));
  archive(v).click();
  await v.settled();
  assert.equal(v.hub.archived, null);
  assert.equal(archive(v).textContent, 'Archive');
  assert.equal(v.root.querySelector('.archived-note'), null);
});

test('Mark thread read stays in place and focused while other things change', async t => {
  const v = await view(t);
  v.hub.unread = 2;
  await reload(v, 'inbox');
  const btn = v.root.querySelector('.thread-read-all');
  btn.focus();
  v.hub.title = 'Renamed';
  await reload(v, TAG);
  assert.equal(v.root.querySelector('.thread-read-all'), btn);
  assert.equal(btn.moves, 0);
  assert.equal(document.activeElement, btn);
  v.hub.unread = 0;
  await reload(v, 'inbox');
  assert.equal(btn.isConnected, false);
});

test('a header that says the same is not redrawn, so its text stays selected', async t => {
  const v = await view(t);
  const h1 = v.root.querySelector('h1');
  await reload(v, 'peers', 'threads', TAG);
  assert.ok(h1.isConnected);
  assert.equal(h1.moves, 0);
});

// ---------- What one event costs ----------

// live runs the real pump over a queue of batches: say() is one batch, and
// costs() the thread's requests since the last call.
async function live(t, opts = {}) {
  const queue = [];
  let wake = () => {}, n = 0;
  const stop = new AbortController();
  const v = await view(t, {
    ...opts,
    extra: {
      events: async () => {
        while (!queue.length && !stop.signal.aborted) await new Promise(resolve => { wake = resolve; });
        return stop.signal.aborted ? null : { events: queue.shift(), next_cursor: 'e1.' + (++n) };
      },
      ack: async () => {},
      ...opts.extra,
    },
  });
  const done = v.store.pump(stop.signal);
  t.after(async () => { stop.abort(); wake(); await done; });
  const c = v.hub.calls;
  v.costs = () => { const out = { messages: c.messages, matrix: c.matrix, thread: c.thread }; Object.assign(c, { messages: [], matrix: 0, thread: 0 }); return out; };
  v.say = async (...events) => {
    queue.push(events);
    wake();
    for (let i = 0; i < 20; i++) await new Promise(resolve => setImmediate(resolve));
    await v.settled();
  };
  v.costs();
  return v;
}
const turn = () => new Promise(resolve => setImmediate(resolve));
const arrival = m => ({ type: 'delivery', data: { message: m } });
const on = (type, data = {}) => ({ type, data: { thread_id: THREAD, ...data } });

test('a new message costs one detail, one matrix and only the messages after the last', async t => {
  const v = await live(t);
  v.hub.messages.push(msg(4));
  await v.say(arrival(msg(4)));
  assert.deepEqual(v.costs(), { messages: ['msg_3'], matrix: 1, thread: 1 });
  assert.deepEqual(nodes(v).map(el => el.id), ['m-msg_1', 'm-msg_2', 'm-msg_3', 'm-msg_4']);
  // One the operator got no event for comes along with the next.
  v.hub.messages.push(msg(5, { recipients: [B] }), msg(6));
  await v.say(arrival(msg(6)));
  assert.deepEqual(v.costs(), { messages: ['msg_4'], matrix: 1, thread: 1 });
  assert.equal(nodes(v).length, 6);
});

test('a receipt costs one matrix request and nothing else', async t => {
  const v = await live(t, { messages: [msg(1, { sender: ME, recipients: [A] })] });
  v.hub.deliveries.set('msg_1 ' + A, { display: 'processed', state: 'processed' });
  await v.say(on('receipt'), on('receipt'));
  assert.deepEqual(v.costs(), { messages: [], matrix: 1, thread: 0 });
  assert.equal(v.node(1).querySelector('.st-processed').textContent, 'ann processed');
});

test('a message between other peers, which is no event here, comes with the next receipt', async t => {
  const v = await live(t, { messages: [msg(1, { sender: ME, recipients: [A, B] })], sleep: turn });
  const [one] = nodes(v);
  v.hub.messages.push(msg(2, { recipients: [B] }));
  await v.say(on('receipt'));
  assert.deepEqual(v.costs(), { messages: ['msg_1'], matrix: 1, thread: 1 });
  assert.deepEqual(nodes(v).map(el => el.id), ['m-msg_1', 'm-msg_2']);
  assert.match(v.root.querySelector('.ids').textContent, /2 messages/);
  unmoved(v, [one]);
  await v.say(on('receipt'));
  assert.deepEqual(v.costs(), { messages: [], matrix: 1, thread: 0 });
});

// before runs fn as each request for what goes out: it may wait, throw or
// change what the hub then answers.
function before(v, what, fn) {
  const real = v.ctx.api[what];
  v.ctx.api[what] = async (...a) => { await fn(...a); return real(...a); };
}
const e503 = () => Object.assign(new Error('busy'), { status: 503 });
const silent = (n, extra) => msg(n, { recipients: [B], ...extra }); // no event to the operator
const shown = v => [nodes(v).map(el => el.id.slice(6)).join(), v.root.querySelector('.ids').textContent.split(' · ')[1]];

// The next poll may park for WAIT seconds, so nothing but the pump's own retry
// would ask again.
for (const what of ['messages', 'thread']) {
  test('a message between other peers comes with a receipt or an ack though the ' + what + ' request it needs fails', async t => {
    const v = await live(t, { messages: [msg(1, { sender: ME, recipients: [A, B] })], sleep: turn });
    let bad = 0;
    before(v, what, () => { if (bad > 0) { bad--; throw e503(); } });
    bad = 2;
    v.hub.messages.push(silent(2));
    await v.say(on('receipt'));
    assert.deepEqual(shown(v), ['1,2', '2 messages']);
    // This one lands as the operator's message is acked.
    let once = true;
    before(v, 'ack', () => { if (once) { once = false; v.hub.messages.push(silent(4)); bad = 2; } });
    v.hub.messages.push(msg(3));
    await v.say(arrival(msg(3)));
    assert.deepEqual(shown(v), ['1,2,3,4', '4 messages']);
    assert.equal(bad, 0);
  });
}

test('a detail read before the last message is read again, so its count and open approvals are right', async t => {
  const v = await live(t, { messages: [msg(1, { sender: ME, recipients: [A, B] })], sleep: turn });
  v.store.setHubNow(at(60));
  let land = null;
  before(v, 'messages', async () => { if (land) { const fn = land; land = null; for (let i = 0; i < 5; i++) await turn(); fn(); } });
  const ask = { approval_id: 'apr_1', question: 'Ship it?', options: ['yes', 'no'], expires_at: at(900) };
  // The history is slower than the detail: it has the request, the detail not.
  land = () => { v.hub.messages.push(silent(3, { kind: 'approval_request', approval_request: ask })); v.hub.approvals = [{ ...ask, message_id: 'msg_3', addressed_to_me: false }]; };
  v.hub.messages.push(msg(2));
  await v.say(arrival(msg(2)));
  assert.deepEqual(shown(v), ['1,2,3', '3 messages']);
  assert.match(v.node(3).querySelector('.apr').textContent, /expires in/);
  // The same with a receipt alone, whose load can be behind: the next mends it.
  land = () => { v.hub.messages.push(silent(5)); };
  v.hub.messages.push(silent(4));
  await v.say(on('receipt'));
  await v.say(on('receipt'));
  assert.deepEqual(shown(v), ['1,2,3,4,5', '5 messages']);
  v.costs();
  await v.say(on('receipt'));
  assert.deepEqual(v.costs(), { messages: [], matrix: 1, thread: 0 });
});

test('a message between other peers that lands while the thread opens is not left out', async t => {
  const v = await view(t);
  v.off();
  // The history has answered by the time it lands; the matrix has not.
  before(v, 'matrix', async () => { for (let i = 0; i < 5; i++) await turn(); if (v.hub.messages.length === 3) v.hub.messages.push(silent(4)); });
  const root = new El('div');
  v.main.append(root);
  const off = mount(root, v.ctx);
  try {
    await v.settled();
    assert.deepEqual(shown({ root, list: root.querySelector('.msgs') }), ['1,2,3,4', '4 messages']);
  } finally { off(); }
});

test('a message to or from the operator is fetched for its own event, not by the ack before it', async t => {
  const v = await live(t, { sleep: turn });
  let next = [msg(5), msg(6, { sender: ME, recipients: [A] })];
  before(v, 'ack', () => { if (next.length) v.hub.messages.push(next.shift()); });
  v.hub.messages.push(msg(4));
  await v.say(arrival(msg(4)));
  assert.deepEqual(v.costs(), { messages: ['msg_3'], matrix: 1, thread: 1 });
  await v.say(arrival(msg(5)));
  assert.deepEqual(v.costs(), { messages: ['msg_4'], matrix: 1, thread: 1 });
  await v.say(on('operator_view', { reason: 'sent' }));
  assert.deepEqual(v.costs(), { messages: [''], matrix: 1, thread: 1 });
  assert.deepEqual(shown(v), ['1,2,3,4,5,6', '6 messages']);
});

test('a receipt asks for nothing that is already loading, nor for a view that is gone', async t => {
  let slow = '', land = () => {};
  const v = await live(t, { messages: [msg(1, { sender: ME, recipients: [A] })], sleep: turn });
  for (const what of ['messages', 'thread', 'matrix']) {
    const real = v.ctx.api[what];
    v.ctx.api[what] = async (...a) => { const out = await real(...a); if (what === slow) { slow = ''; await new Promise(resolve => { land = resolve; }); } return out; };
  }
  let said;
  for (const [i, what] of ['messages', 'thread'].entries()) {
    slow = what;
    v.hub.messages.push(silent(2 + i));
    said = v.say(on('operator_view', { reason: 'sent' }), on('receipt'));
    for (let j = 0; j < 10; j++) await turn();
    land();
    await said;
    assert.deepEqual(v.costs(), { messages: [''], matrix: 1, thread: 1 }, what);
  }
  slow = 'matrix';
  v.hub.messages.push(silent(4));
  said = v.say(on('receipt'));
  for (let i = 0; i < 10; i++) await turn();
  v.off();
  land();
  await said;
  assert.deepEqual(v.costs(), { messages: [], matrix: 1, thread: 0 });
});

for (const [what, times] of [['matrix', 1], ['ack', Infinity]]) {
  test('a new message gets its unread mark, New and receipts though the ' + what + ' request fails', async t => {
    const v = await live(t, { messages: [msg(1)], focused: false, sleep: turn });
    const { api } = v.ctx, real = api[what];
    let bad = times;
    api[what] = async (...a) => { if (bad-- > 0) throw Object.assign(new Error('busy'), { status: 503 }); return real(...a); };
    v.hub.messages.push(msg(2));
    v.hub.deliveries.set('msg_2 ' + ME, { read_at: null });
    await v.say(arrival(msg(2))); // and no event after it
    assert.ok(v.node(2).classList.contains('unread'));
    assert.ok(v.node(2).querySelector('.rc'));
    assert.ok(v.list.querySelector('.newdiv'));
  });
}

test('what can change an old message reloads them all: a reaction, an update, the operator view', async t => {
  const v = await live(t);
  for (const [i, ev] of [on('reaction'), on('thread_updated'), on('operator_view', { reason: 'reaction' })].entries()) {
    v.hub.messages[0].reactions = [{ emoji: '👍', peers: [A, B].slice(0, 1 + i % 2) }];
    // A message in the same batch does not hide the change behind it.
    v.hub.messages.push(msg(10 + i));
    await v.say(arrival(msg(10 + i)), ev);
    const cost = v.costs();
    assert.deepEqual(cost.messages, [''], ev.type);
    assert.equal(cost.thread, 1, ev.type);
    assert.equal(cost.matrix, 1, ev.type);
    assert.equal(v.node(1).querySelector('.rx-chip b').textContent, String(1 + i % 2), ev.type);
  }
});

test('added messages bring their hosted files and blob states, and keep the old ones', async t => {
  const pic = (n, sha) => msg(n, { attachments: [{ sha256: sha.repeat(64), name: n + '.png', media_type: 'image/png', size: 10, origin_url: 'https://files.example/x.png' }] });
  const r2 = (n, id) => msg(n, { attachments: [{ sha256: 'f'.repeat(64), blob_id: id, name: 'x.log', media_type: 'text/plain', size: 1, retention_class: 'keep' }] });
  const page = (messages, hosted_blobs, blob_states) => ({ messages, next_after: null, hosted_blobs, blob_states });
  const v = await live(t, {
    extra: {
      blob: () => new Promise(() => {}),
      messages: async (id, { after }) => (after
        ? page([pic(3, 'b'), r2(4, 'blo_2')], { msg_3: ['b'.repeat(64)] }, { blo_2: { state: 'unavailable' } })
        : page([pic(1, 'a'), r2(2, 'blo_1')], { msg_1: ['a'.repeat(64)] }, { blo_1: { state: 'purged' } })),
    },
  });
  await v.say(arrival(msg(4)));
  assert.ok(v.node(1).querySelector('.thumb.wait') && v.node(3).querySelector('.thumb.wait'));
  assert.ok(v.node(2).querySelector('.att.s-purged') && v.node(4).querySelector('.att.s-unavailable'));
});

test('when the hub no longer knows the last message, the history is read again from the start', async t => {
  const asked = [];
  let gone = false;
  const v = await live(t, {
    extra: {
      messages: async (id, { after }) => {
        asked.push(after || '');
        if (after) throw Object.assign(new Error('not in thread'), { status: 422, code: 'not_in_thread' });
        return { messages: gone ? [msg(4)] : [msg(1), msg(2)], next_after: null, hosted_blobs: {}, blob_states: {} };
      },
    },
  });
  gone = true;
  await v.say(arrival(msg(4)));
  assert.deepEqual(asked, ['', 'msg_2', '']);
  assert.deepEqual(nodes(v).map(el => el.id), ['m-msg_4']);
});

test('the shell, the thread and the side panel share one detail', async t => {
  const calls = [];
  const v = await live(t);
  const detail = v.store.resource(TAG, async () => { calls.push(1); return v.ctx.api.thread(THREAD); }, { ignore: DELIVERY_STATE });
  const root = new El('div'), aside = new El('div');
  v.main.append(root);
  v.dom.body.append(aside);
  const ctx = { ...v.ctx, threadDetail: detail, nav() {}, api: { ...v.ctx.api, thread: async () => { throw new Error('asked for its own detail'); }, adminPeers: async () => ({ peers: [] }) } };
  const offs = [mount(root, ctx), mountAside(aside, ctx)];
  try {
    await v.settled();
    assert.match(root.querySelector('h1').textContent, /A thread/);
    assert.match(aside.textContent, /Participants/);
    assert.equal(calls.length, 1);
    await v.say(arrival(msg(3)));
    assert.equal(calls.length, 2);
  } finally { offs.forEach(off => off()); }
});

// ---------- Replies that failed to send ----------

const refused = (status, code) => Object.assign(new Error('try again'), { status, code, details: {} });

// replies is the view with a hub that answers each send when the test says so.
// open() mounts the thread again, as the router does on coming back.
async function replies(t, opts = {}) {
  const sends = [], toasts = [], mounted = new Set();
  t.after(() => mounted.forEach(off => off())); // before view() takes the DOM away
  const v = await view(t, {
    ...opts,
    extra: { send: body => new Promise((resolve, reject) => sends.push({ body, resolve, reject })), upload: async () => ({ sha256: 'f'.repeat(64) }), ...opts.extra },
    shell: { toast: (msg, bad) => toasts.push([msg, !!bad]), ...opts.shell },
  });
  const drive = (root, off) => {
    const ta = root.querySelector('textarea');
    return {
      root,
      write(text) { ta.value = text; ta.fire('input'); },
      send() { root.querySelector('.send').click(); },
      attach(name) { const p = root.querySelectorAll('input').find(e => e.getAttribute('type') === 'file'); p.files = [{ name, size: 1, type: 'text/plain' }]; p.fire('change'); },
      leave() { mounted.delete(off); off(); root.remove(); },
      text: () => ta.value,
      banner: () => { const b = root.querySelector('.cbanner'); return b.hidden ? '' : b.textContent; },
      target: () => root.querySelector('.to').textContent,
      prio: () => root.querySelector('.seg button.on').textContent,
    };
  };
  const open = async (threadId = THREAD) => {
    const root = new El('div');
    v.main.append(root);
    const off = mount(root, { ...v.ctx, threadId });
    mounted.add(off);
    await v.settled();
    return drive(root, off);
  };
  const settle = async () => { for (let i = 0; i < 5; i++) await turn(); await v.settled(); };
  return { v, sends, toasts, first: drive(v.root, v.off), open, settle };
}

for (const [what, err] of [['a 503', refused(503, 'unavailable')], ['a 429', refused(429, 'rate_limited')], ['a lost connection', refused(0, 'network')]]) {
  test('a reply that failed with ' + what + ' is still there after leaving, and its retry is the same send', async t => {
    const { v, sends, first, open, settle } = await replies(t);
    v.node(1).querySelector('[data-focus="reply"]').click();
    first.root.querySelector('.seg').querySelectorAll('button').find(b => b.textContent === 'hold').click();
    first.write('Release notes drafted.');
    first.send();
    sends[0].reject(err);
    await settle();
    const said = first.banner();
    assert.match(said, /try again/);
    first.leave();
    const back = await open();
    assert.equal(back.text(), 'Release notes drafted.');
    assert.equal(back.banner(), said);
    assert.match(back.target(), /body 1/);
    assert.equal(back.prio(), 'hold');
    back.send();
    assert.deepEqual(sends[1].body, sends[0].body);
    sends[1].resolve({});
    await settle();
    assert.equal(back.text(), '');
    back.leave();
    assert.equal((await open()).text(), '');
  });
}

test('a reply that fails after leaving says so, and is in the box on return', async t => {
  const { sends, toasts, first, open, settle } = await replies(t);
  first.write('Sent on the way out.');
  first.send();
  first.leave();
  const inFlight = await open();
  assert.equal(inFlight.text(), '', 'still in flight');
  inFlight.leave();
  sends[0].reject(refused(503, 'unavailable'));
  await settle();
  assert.equal(toasts.length, 1);
  assert.match(toasts[0][0], /not sent.*unavailable: try again/i);
  assert.equal(toasts[0][1], true);
  const other = await open('thr_2');
  assert.equal(other.text(), '', 'it belongs to its own thread');
  other.leave();
  const back = await open();
  assert.equal(back.text(), 'Sent on the way out.');
  assert.match(back.banner(), /unavailable/);
  back.send();
  assert.deepEqual(sends[1].body, sends[0].body);
});

test('a reply the hub refused after leaving comes back under a new key', async t => {
  const { sends, first, open, settle } = await replies(t);
  first.write('To a gone peer.');
  first.send();
  first.leave();
  sends[0].reject(refused(422, 'recipient_disabled'));
  await settle();
  const back = await open();
  assert.equal(back.text(), 'To a gone peer.');
  assert.match(back.banner(), /recipient_disabled/);
  back.send();
  assert.notEqual(sends[1].body.idempotency_key, sends[0].body.idempotency_key);
  assert.equal(sends[1].body.in_reply_to, sends[0].body.in_reply_to);
});

test('a reply that fails while the thread is open again goes into its empty box', async t => {
  const { sends, first, open, settle } = await replies(t);
  first.write('Older reply.');
  first.send();
  first.leave();
  const back = await open();
  sends[0].reject(refused(503, 'unavailable'));
  await settle();
  assert.equal(back.text(), 'Older reply.');
  assert.match(back.banner(), /unavailable/);
  back.leave();
  assert.equal((await open()).text(), 'Older reply.');
});

test('a failed reply waits behind a newer draft, and neither is lost', async t => {
  const { sends, first, open, settle } = await replies(t);
  first.write('Older reply.');
  first.send();
  first.leave();
  const busy = await open();
  busy.write('Newer draft.');
  sends[0].reject(refused(503, 'unavailable'));
  await settle();
  assert.equal(busy.text(), 'Newer draft.');
  assert.equal(busy.banner(), '');
  busy.leave();
  const back = await open();
  assert.equal(back.text(), 'Newer draft.');
  back.send();
  assert.equal(sends[1].body.content.text, 'Newer draft.');
  assert.notEqual(sends[1].body.idempotency_key, sends[0].body.idempotency_key);
  sends[1].resolve({});
  await settle();
  assert.equal(back.text(), 'Older reply.', 'the box is free again');
  back.send();
  assert.deepEqual(sends[2].body, sends[0].body);
});

test('two replies that both fail after leaving both come back, oldest first', async t => {
  const { sends, first, open, settle } = await replies(t);
  first.write('One.');
  first.send();
  first.leave();
  const second = await open();
  second.write('Two.');
  second.send();
  second.leave();
  for (const s of sends) s.reject(refused(503, 'unavailable'));
  await settle();
  for (const text of ['One.', 'Two.', '']) {
    const back = await open();
    assert.equal(back.text(), text);
    back.write('');
    back.leave();
  }
});

test('text typed while a reply is in flight is a draft of its own, also after leaving', async t => {
  const { sends, first, open, settle } = await replies(t);
  first.write('One.');
  first.send();
  first.write('Two.');
  first.leave();
  sends[0].resolve({});
  await settle();
  assert.equal((await open()).text(), 'Two.');
});

test('signing out forgets failed replies, also one that fails afterwards', async t => {
  const { sends, first, open, settle } = await replies(t);
  first.write('Failed before.');
  first.send();
  first.leave();
  sends[0].reject(refused(503, 'unavailable'));
  await settle();
  const second = await open();
  second.write('Fails after.');
  second.send();
  second.leave();
  forgetDrafts();
  const next = await open();
  assert.equal(next.text(), '');
  sends[1].reject(refused(503, 'unavailable'));
  await settle();
  assert.equal(next.text(), '');
  next.leave();
  assert.equal((await open()).text(), '');
});

test('signing out forgets a reply that failed after leaving and was not looked at again', async t => {
  const { sends, first, open, settle } = await replies(t);
  first.write('Failed before.');
  first.send();
  first.leave();
  sends[0].reject(refused(503, 'unavailable'));
  await settle();
  forgetDrafts();
  assert.equal((await open()).text(), '');
});

test('a failed reply waits while another is being sent, or a file is in the box', async t => {
  const { sends, first, open, settle } = await replies(t);
  first.write('One.');
  first.send();
  first.leave();
  const back = await open();
  back.write('Two.');
  back.send();
  back.write('');
  sends[0].reject(refused(503, 'unavailable'));
  await settle();
  assert.equal(back.text(), '', 'the box of a reply in flight was filled');
  back.attach('run.log');
  await settle();
  sends[1].resolve({});
  await settle();
  assert.equal(back.text(), '', 'the failed reply took a file that is not its own');
  back.leave();
  assert.equal((await open()).text(), 'One.');
});

test('a reply that fails under other text is kept, and comes back after the next one', async t => {
  const { sends, toasts, first, open, settle } = await replies(t);
  first.write('One.');
  first.send();
  first.write('Two.');
  sends[0].reject(refused(503, 'unavailable'));
  await settle();
  assert.equal(first.text(), 'Two.');
  assert.equal(first.banner(), '', 'the text in the box did not fail');
  assert.match(toasts[0][0], /not sent.*unavailable: try again.*comes back after your next reply/i);
  first.leave();
  const back = await open();
  assert.equal(back.text(), 'Two.');
  back.send();
  sends[1].resolve({});
  await settle();
  assert.equal(back.text(), 'One.');
  assert.match(back.banner(), /unavailable/);
  back.send();
  assert.deepEqual(sends[2].body, sends[0].body);
});

for (const file of [null, 'run.log']) {
  test('a reply ' + (file ? 'with a file ' : '') + 'that fails after its box was emptied is back in it', async t => {
    const { sends, toasts, first, settle } = await replies(t);
    first.write('One.');
    if (file) { first.attach(file); await settle(); }
    first.send();
    first.write('');
    sends[0].reject(refused(503, 'unavailable'));
    await settle();
    assert.equal(first.text(), 'One.');
    assert.match(first.banner(), /unavailable/);
    assert.deepEqual(toasts, []);
    first.send();
    assert.deepEqual(sends[1].body, sends[0].body);
  });
}

for (const [what, err] of [['a lost answer', refused(0, 'network')], ['a refusal', refused(422, 'recipient_disabled')]]) {
  test('a reply that is back in its emptied box after ' + what + ' has its own target and priority', async t => {
    const { v, sends, first, settle } = await replies(t);
    const replyTo = n => v.node(n).querySelector('[data-focus="reply"]').click();
    v.hub.peers[1].kind = 'grokbot';
    v.store.invalidate('peers');
    await settle();
    replyTo(1);
    first.write('For the first.');
    first.send();
    first.write('');
    replyTo(2);
    first.root.querySelector('.seg').querySelectorAll('button').find(b => b.textContent === 'hold').click();
    sends[0].reject(err);
    await settle();
    assert.equal(first.text(), 'For the first.');
    assert.match(first.target(), /body 1/);
    assert.equal(first.prio(), 'wake_idle');
    assert.match(first.root.querySelector('#r-quota').textContent, /Preselected/, 'the priority was not the operator\'s choice');
    first.send();
    assert.equal(sends[1].body.in_reply_to, 'msg_1');
    assert.equal(sends[1].body.priority, 'wake_idle');
    assert.equal(sends[1].body.idempotency_key === sends[0].body.idempotency_key, err.status === 0);
  });
}

for (const [way, late] of [['after leaving', first => first.leave()], ['under other text', first => first.write('Newer.')]]) {
  for (const [what, err] of [['a lost answer', refused(0, 'network')], ['a refusal', refused(422, 'recipient_disabled')]]) {
    test('a reply that fails ' + way + ' with ' + what + ' comes back with its own target and priority', async t => {
      const { v, sends, first, open, settle } = await replies(t);
      v.node(1).querySelector('[data-focus="reply"]').click();
      first.root.querySelector('.seg').querySelectorAll('button').find(b => b.textContent === 'wake_idle').click();
      first.write('For the first.');
      first.send();
      late(first);
      sends[0].reject(err);
      await settle();
      let back = first;
      if (way === 'after leaving') back = await open();
      else { back.write(''); back.leave(); back = await open(); }
      assert.equal(back.text(), 'For the first.');
      assert.match(back.target(), /body 1/);
      assert.equal(back.prio(), 'wake_idle');
      back.send();
      assert.equal(sends[1].body.in_reply_to, 'msg_1');
      assert.equal(sends[1].body.priority, 'wake_idle');
      assert.equal(sends[1].body.idempotency_key === sends[0].body.idempotency_key, err.status === 0);
    });
  }
}

test('a target chosen while a reply is in flight does not take over its unchanged text when it fails', async t => {
  const { v, sends, first, settle } = await replies(t);
  const replyTo = n => v.node(n).querySelector('[data-focus="reply"]').click();
  replyTo(1);
  first.write('For the first.');
  first.send();
  replyTo(2);
  sends[0].reject(refused(503, 'unavailable'));
  await settle();
  assert.match(first.target(), /body 1/);
  first.send();
  assert.deepEqual(sends[1].body, sends[0].body);
  // With text added it is the operator's new draft, and so is its target.
  replyTo(2);
  first.write('For the first. And the second.');
  sends[1].reject(refused(503, 'unavailable'));
  await settle();
  assert.match(first.target(), /body 2/);
});

test('a reply that is back in its emptied box keeps the priority the operator chose for it', async t => {
  const { sends, first, settle } = await replies(t);
  const pick = p => first.root.querySelector('.seg').querySelectorAll('button').find(b => b.textContent === p).click();
  pick('hold');
  first.write('One.');
  first.send();
  first.write('');
  pick('wake_idle');
  sends[0].reject(refused(422, 'recipient_disabled'));
  await settle();
  assert.equal(first.prio(), 'hold');
  first.write('One, edited.');
  first.send();
  assert.equal(sends[1].body.priority, 'hold');
});

test('a priority picked for newer text does not become the choice of the reply that waits', async t => {
  const { v, sends, first, settle } = await replies(t);
  v.hub.peers[1].kind = 'grokbot';
  v.store.invalidate('peers');
  await settle();
  first.write('One.');
  first.send();
  first.write('Two.');
  first.root.querySelector('.seg').querySelectorAll('button').find(b => b.textContent === 'hold').click();
  sends[0].reject(refused(503, 'unavailable'));
  await settle();
  first.send();
  assert.equal(sends[1].body.priority, 'hold');
  sends[1].resolve({});
  await settle();
  assert.equal(first.text(), 'One.');
  assert.equal(first.prio(), 'wake_idle');
  assert.match(first.root.querySelector('#r-quota').textContent, /Preselected/);
});

test('a reply that fails does not take a file added to its emptied box', async t => {
  const { sends, first, settle } = await replies(t);
  first.write('One.');
  first.send();
  first.write('');
  first.attach('next.log');
  await settle();
  sends[0].reject(refused(503, 'unavailable'));
  await settle();
  assert.equal(first.text(), '');
  first.send();
  assert.equal(sends[1].body.content.text, '');
  sends[1].resolve({});
  await settle();
  assert.equal(first.text(), 'One.');
});

test('text added to a reply in flight stays with it when it fails', async t => {
  const { sends, toasts, first, open, settle } = await replies(t);
  first.write('One.');
  first.send();
  first.write('One. Two.');
  sends[0].reject(refused(503, 'unavailable'));
  await settle();
  assert.equal(first.text(), 'One. Two.');
  assert.match(first.banner(), /unavailable/);
  assert.deepEqual(toasts, []);
  first.write('');
  first.leave();
  assert.equal((await open()).text(), '', 'the first text came back as well');
});

test('files stay in the box with the text there when the reply they went out with fails', async t => {
  const { sends, first, settle } = await replies(t);
  first.write('One.');
  first.attach('run.log');
  await settle();
  first.send();
  first.write('Two.');
  sends[0].reject(refused(503, 'unavailable'));
  await settle();
  assert.equal(first.text(), 'Two.');
  assert.match(first.banner(), /unavailable/);
  assert.equal(first.root.querySelectorAll('.up-chip').length, 1);
});

test('text typed over a reply in flight is no retry of it', async t => {
  const { sends, first, open, settle } = await replies(t);
  first.write('One.');
  first.send();
  first.write('Two.');
  first.leave();
  const back = await open();
  back.write('One.');
  back.send();
  assert.notEqual(sends[1].body.idempotency_key, sends[0].body.idempotency_key);
});

for (const late of [false, true]) {
  test('a reply with files that fails ' + (late ? 'after' : 'before') + ' leaving keeps its text and asks for the files again', async t => {
    const { sends, toasts, first, open, settle } = await replies(t);
    first.write('The log is attached.');
    first.attach('run.log');
    await settle();
    first.send();
    assert.equal(sends[0].body.attachments.length, 1);
    if (late) first.leave();
    sends[0].reject(refused(503, 'unavailable'));
    await settle();
    if (late) assert.match(toasts[0][0], /files were not kept.*again/i); else first.leave();
    const back = await open();
    assert.equal(back.text(), 'The log is attached.');
    assert.match(back.banner(), /unavailable.*files were not kept.*again/i);
    // Another body than the first, so another key.
    back.send();
    assert.equal(sends[1].body.attachments, undefined);
    assert.notEqual(sends[1].body.idempotency_key, sends[0].body.idempotency_key);
  });
}

test('the word about lost files stays with the text until it is sent, and is said once', async t => {
  const { sends, first, open, settle } = await replies(t);
  first.write('The log is attached.');
  first.attach('run.log');
  await settle();
  first.send();
  sends[0].reject(refused(503, 'unavailable'));
  await settle();
  first.leave();
  const seen = await open(), said = seen.banner();
  seen.leave();
  const again = async file => { const back = await open(); if (file) { back.attach(file); await settle(); } back.leave(); };
  await again();
  await again('run.log');
  const back = await open();
  assert.equal(back.text(), 'The log is attached.');
  assert.equal(back.banner(), said);
  assert.equal(said.match(/not kept/g).length, 1);
  back.send();
  sends[1].resolve({});
  await settle();
  assert.equal(back.banner(), '');
  back.leave();
  assert.equal((await open()).banner(), '');
});

test('a reply of files only that failed says on return that they must be attached again', async t => {
  const { sends, first, open, settle } = await replies(t);
  first.attach('run.log');
  await settle();
  first.send();
  sends[0].reject(refused(503, 'unavailable'));
  await settle();
  first.leave();
  const back = await open();
  assert.equal(back.text(), '');
  assert.match(back.banner(), /files were not kept.*again/i);
  back.leave();
  assert.equal((await open()).banner(), '');
});

// ---------- A thread longer than the page loads ----------

// Hub lines: the smallest nodes there are, since this draws ten thousand.
const line = n => ({ message_id: 'msg_' + n, thread_id: THREAD, sender: 'hub', recipients: [ME], kind: 'message', priority: 'hold', created_at: at(n), content: { text: 'line ' + n } });
const lines = n => Array.from({ length: n }, (_, i) => line(i + 1));
const cutNote = v => { const last = v.list.lastElementChild; return last.className === 'empty cut' ? last.textContent : ''; };

test('a thread cut at 10,000 messages says so, with the way to read on, and does not reply to an old message', async t => {
  const v = await live(t, { messages: [msg(1), ...lines(10050).slice(1)] });
  const last = v.list.lastElementChild;
  assert.equal(v.list.children.length, 10001);
  assert.match(cutNote(v), /^Newer messages are not loaded.*first 10,000 of 10,050 messages\./);
  assert.match(cutNote(v), /vecnet thread thr_1 --after msg_10000$/);
  assert.equal(v.root.querySelector('.to').hidden, true, 'an old message was picked to reply to');
  // Live messages past the cut are counted, and cost no history request.
  v.hub.messages.push(line(10051));
  await v.say(arrival(line(10051)));
  assert.deepEqual(v.costs().messages, []);
  assert.equal(v.list.children.length, 10001);
  assert.match(cutNote(v), /10,000 of 10,051/);
  assert.equal(v.list.lastElementChild, last);
  assert.equal(last.moves, 0);
});

test('a thread that grows past 10,000 messages while open is cut there, as a reload would show it', async t => {
  const v = await live(t, { messages: lines(9999), sleep: turn });
  assert.equal(cutNote(v), '');
  v.hub.messages.push(line(10000));
  await v.say(arrival(line(10000)));
  assert.equal(v.list.children.length, 10000);
  assert.equal(cutNote(v), '', 'every message is on the page');
  // One the operator gets no event for: the next receipt's matrix is cut, and
  // the detail with the total has not been read again.
  v.hub.messages.push(silent(10001));
  await v.say(on('receipt'));
  assert.match(cutNote(v), /only the first 10,000 messages\./);
  v.hub.messages.push(line(10002));
  await v.say(arrival(line(10002)));
  assert.equal(v.list.children.length, 10001);
  assert.match(cutNote(v), /10,000 of 10,002 messages/);
});

test('unsent tells of text, a file, a reply in flight and a kept one, not of a sent reply', async t => {
  const { sends, first, open, settle } = await replies(t);
  assert.equal(unsent(), false);
  first.write('  ');
  assert.equal(unsent(), false, 'blank text is not a reply');
  first.write('a reply');
  assert.equal(unsent(), true);
  first.leave();
  assert.equal(unsent(), true, 'the kept draft');
  const back = await open();
  assert.equal(back.text(), 'a reply');
  back.send();
  back.leave();
  assert.equal(unsent(), true, 'in flight after the view closed');
  sends[0].resolve({ message_id: 'msg_9' });
  await settle();
  assert.equal(unsent(), false);
  const late = await open();
  late.write('another');
  late.send();
  late.leave();
  sends[1].reject(refused(503, 'unavailable'));
  await settle();
  assert.equal(unsent(), true, 'the refused reply waits for its thread');
  forgetDrafts();
  assert.equal(unsent(), false);
  const file = await open();
  file.attach('a.txt');
  assert.equal(unsent(), true, 'a file');
  file.leave();
  assert.equal(unsent(), false, 'a file is not kept');
});

test('unsent tells of a restored reply, of one in a second thread, and of each of two sends', async t => {
  const { sends, first, open, settle } = await replies(t);
  first.write('one');
  first.leave();
  let v = await open();
  assert.equal(unsent(), true, 'restored, untouched');
  v.write('');
  v.attach('a.txt');
  await settle();
  v.send();
  sends[0].reject(refused(503, 'unavailable'));
  await settle();
  v.leave();
  assert.equal(unsent(), false, 'only the error of a file is kept');

  v = await open('thr_2');
  v.write('two');
  v.leave();
  assert.equal(unsent(), true, 'the reply in the second thread');
  v = await open('thr_2');
  v.send();
  v.leave();
  v = await open();
  v.write('three');
  v.send();
  v.leave();
  sends[2].resolve({});
  await settle();
  assert.equal(unsent(), true, 'the other is still in flight');
});
