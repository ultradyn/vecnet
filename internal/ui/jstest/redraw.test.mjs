// What a live update may touch: the dashboard, the peer page and the delivery
// matrix over the real store. A reload that changes nothing leaves every node
// alone, ages still move, and a real change keeps keyboard focus.
import test from 'node:test';
import assert from 'node:assert/strict';
import { mount as mountDash } from '../static/dash.js';
import { mount as mountPeer } from '../static/peer.js';
import { routesSection } from '../static/peer-routes.js';
import { openMatrix } from '../static/matrix.js';
import { createStore } from '../static/store.js';
import { El, installDom, peer } from './activity-dom-fixture.mjs';

const START = Date.parse('2026-11-15T01:05:00Z'), AT = '2026-11-15T01:00:00Z';
const thread = (id, participants = ['peer_a'], n = 1) => ({ thread: { thread_id: id, title: 'Title ' + id, participants, message_count: n }, last_message_at: AT });
const failed = (id, thread_id) => ({ delivery_id: id, recipient: 'peer_a', thread_id, last_status: 500, last_error: 'down', updated_at: AT });

function hub() {
  const data = {
    peers: [{ ...peer('peer_a', 'alpha'), credential: 'active', presence_at: AT }, peer('peer_b', 'beta')],
    threads: [thread('thr_1', ['peer_a', 'peer_b']), thread('thr_2', ['peer_a'])],
    health: { blocked: [], failed: [failed('dly_1', 'thr_1'), failed('dly_2', 'thr_2')] },
    audit: [30, 20, 10].map(id => ({ id, at: AT, actor: 'peer_a', action: 'thread.create', target_ids: [] })), next: '10',
  };
  // Every answer is a new object, as from the wire.
  const answer = v => JSON.parse(JSON.stringify(v));
  const api = {
    activityStats: async () => { throw new Error('off'); }, counters: async () => ({}), principals: async () => ({ principals: [] }),
    adminPeers: async () => answer({ peers: data.peers }), threads: async () => answer({ threads: data.threads, next: null }),
    deliveryHealth: async () => answer(data.health), deadLetters: async () => ({}), loopCuts: async () => ({}),
    audit: async q => { await data.gate; return answer(q.before ? { entries: [{ ...data.audit[0], id: q.before - 1 }], next: q.before > 8 ? String(q.before - 1) : null } : { entries: data.audit, next: data.next }); },
    subscriptions: async () => [], routes: async () => ({ routes: [] }),
  };
  return { data, api };
}
async function page(mount, extra, fn) {
  const restore = installDom(), { setInterval, clearInterval } = globalThis, timers = [];
  globalThis.setInterval = (run, ms) => timers.push({ run, ms }); globalThis.clearInterval = () => {};
  const { data, api } = hub(), clock = { now: START }, names = {};
  const store = createStore({ api, now: () => clock.now }), root = new El('main');
  const stop = mount(root, { api, store, me: 'peer_op', nameOf: id => names[id] || id, nav() {}, ...extra });
  const every = ms => timers.filter(t => t.ms === ms).forEach(t => t.run());
  const reload = async () => { store.invalidate('peers', 'threads', 'subs'); await store.settled(); };
  const at = (sel, tag) => root.querySelector(sel).querySelectorAll(tag);
  try { await store.settled(); await fn({ root, store, api, data, clock, names, every, reload, at }); }
  finally { stop(); restore(); Object.assign(globalThis, { setInterval, clearInterval }); }
}
const focus = el => { el.focus(); assert.equal(document.activeElement, el); return el; };
const link = (els, href, nth = 0) => els.filter(e => e.getAttribute('href') === href)[nth];
const rowOf = el => el.closest('[data-row]').getAttribute('data-row');

test('a dashboard reload that changes nothing leaves the sections alone while ages move', async () => {
  await page(mountDash, {}, async ({ root, clock, reload, at }) => {
    const nodes = () => ['table', 'a', 'button', 'time'].flatMap(tag => root.querySelectorAll(tag)), before = nodes();
    const copy = at('#d-threads', 'button')[0];
    assert.match(root.querySelector('#d-threads').textContent, /5m ago/);
    copy.classList.add('done'); copy.setAttribute('aria-label', 'Copied'); focus(copy);
    clock.now += 60000; await reload();
    assert.deepEqual(nodes().map((n, i) => n === before[i]), before.map(() => true));
    assert.equal(document.activeElement, copy); assert.equal(copy.getAttribute('aria-label'), 'Copied');
    assert.match(root.querySelector('#d-threads').textContent, /6m ago/); assert.match(root.querySelector('#d-peers').textContent, /6m ago/);
  });
});

test('a dashboard section that changes keeps focus on the same control of the same row', async () => {
  await page(mountDash, {}, async ({ root, data, reload, at }) => {
    const threadsBefore = at('#d-threads', 'table')[0], healthBefore = at('#d-health', 'table')[0];
    // peer_a is linked from both rows, and the new row puts a third link first.
    focus(link(at('#d-threads', 'a'), '#peer/peer_a', 1));
    data.threads.unshift(thread('thr_0', ['peer_a'])); await reload();
    assert.notEqual(at('#d-threads', 'table')[0], threadsBefore); assert.equal(at('#d-health', 'table')[0], healthBefore, 'other sections stay');
    assert.equal(document.activeElement, link(at('#d-threads', 'a'), '#peer/peer_a', 2)); assert.equal(rowOf(document.activeElement), 'thr_2');
    focus(at('#d-threads', 'button')[1]); data.threads[1].thread.message_count = 7; await reload();
    assert.equal(document.activeElement, at('#d-threads', 'button')[1]);
    focus(link(at('#d-peers', 'a'), '#peer/peer_b')); data.peers[1].peer.presence = 'working'; await reload();
    assert.equal(document.activeElement, link(at('#d-peers', 'a'), '#peer/peer_b'));
    focus(link(at('.dash-kpis', 'a'), '#inbox')); data.health.failed.pop(); await reload();
    assert.equal(document.activeElement, link(at('.dash-kpis', 'a'), '#inbox')); assert.match(document.activeElement.textContent, /attention1/);
    focus(link(at('#d-audit', 'a'), '#peer/peer_a', 1)); data.audit.unshift({ ...data.audit[0], id: 40 }); await reload();
    assert.equal(rowOf(document.activeElement), '20');
  });
});

test('the dashboard Subscriptions keep their nodes and the focused link across redraws', async () => {
  await page(mountDash, {}, async ({ root, api, clock, names, every, reload, at }) => {
    const sub = (id, peer_id) => ({ sub_id: id, peer_id, url: 'hooks.example', health: 'ok', expires_at: '2026-11-15T02:05:00Z', last_refresh_at: AT, last_delivery_at: AT, last_status: 200, attempts: 0, cursor: '7' });
    let list = [sub('sub_1', 'peer_a'), sub('sub_2', 'peer_a')];
    api.subscriptions = async () => JSON.parse(JSON.stringify(list));
    // The section draws only while it is on the page.
    Object.defineProperty(root.querySelector('#d-subs'), 'isConnected', { value: true });
    await reload();
    const links = () => at('#d-subs', 'a'), table = at('#d-subs', 'table')[0];
    const second = focus(links()[1]);
    clock.now += 60000; every(15000);
    assert.match(root.querySelector('#d-subs').textContent, /in 59m.*6m ago/);
    await reload();
    assert.equal(at('#d-subs', 'table')[0], table, 'an unchanged table was rebuilt'); assert.equal(document.activeElement, second);
    list.unshift(sub('sub_0', 'peer_a')); await reload();
    assert.equal(document.activeElement, links()[2]); assert.equal(rowOf(document.activeElement), 'sub_2');
    list[2].health = 'failing'; list[2].health_note = 'the callback answers 500'; await reload();
    assert.equal(document.activeElement, links()[2]); assert.match(root.querySelector('#d-subs').textContent, /answers 500/);
    names.peer_a = 'renamed'; await reload();
    assert.match(links()[2].textContent, /renamed/); assert.equal(document.activeElement, links()[2]);
    list = list.slice(0, 2); await reload();
    assert.equal(rowOf(document.activeElement), 'sub_1', 'the focus goes to the row before one that is gone');
  });
});

test('a rename redraws the sections that show the name, whichever directory it came from', async () => {
  await page(mountDash, {}, async ({ root, data, names, reload }) => {
    data.threads[0].thread.participants.push('peer_gone'); await reload();
    data.peers[0].peer.name = 'renamed'; names.peer_gone = 'remembered'; await reload();
    for (const id of ['#d-threads', '#d-health', '#d-audit']) assert.match(root.querySelector(id).textContent, /renamed/, id);
    assert.match(root.querySelector('#d-threads').textContent, /remembered/);
    data.threads[0].thread.title = 'New title'; await reload();
    assert.match(root.querySelector('#d-health').textContent, /New title/, 'a thread title drawn outside its own section');
  });
});

test('Older gets its focus back once its page has loaded, unless focus has moved on', async () => {
  await page(mountDash, {}, async ({ data, at }) => {
    const button = text => at('#d-audit', 'button').find(b => b.textContent === text), turn = () => new Promise(resolve => setImmediate(resolve));
    const older = async during => {
      let open; data.gate = new Promise(resolve => { open = resolve; });
      button('Older').on.click({}); assert.equal(button('Older').disabled, true);
      during(); open(); await turn(); assert.equal(button('Older').disabled, false);
    };
    focus(button('Older')); await older(() => assert.equal(document.activeElement, null));
    assert.equal(document.activeElement, button('Older'));
    await older(() => focus(button('Latest'))); assert.equal(document.activeElement, button('Latest'));
  });
});

test('an audit button that its own press disables hands focus to one that still works', async () => {
  await page(mountDash, {}, async ({ at }) => {
    const button = text => at('#d-audit', 'button').find(b => b.textContent === text), turn = () => new Promise(resolve => setImmediate(resolve));
    const press = async (text, then) => {
      focus(button(text)).on.click({}); await turn(); assert.equal(document.activeElement, button(then), text);
    };
    await press('Older', 'Older'); await press('Newer', 'Older');
    await press('Older', 'Older'); await press('Latest', 'Older');
    await press('Older', 'Older'); await press('Older', 'Older'); await press('Older', 'Newer');
    // Enter held down on Newer would otherwise turn round at the newest page.
    for (const text of ['Older', 'Newer', 'Latest']) {
      let stopped = 0; button(text).on.keydown({ key: 'Enter', repeat: true, preventDefault() { stopped++; } }); assert.equal(stopped, 1, text);
    }
  });
});

test('the last Show more on the Peers page hands focus to the first row it brought', async () => {
  await page(mountDash, { peerBrowse: true, replaceRoute() {} }, async ({ data, reload, at }) => {
    data.peers = Array.from({ length: 120 }, (_, i) => peer('peer_' + String(i).padStart(3, '0'), 'p' + String(i).padStart(3, '0')));
    await reload();
    const more = at('#d-peers', 'button').find(b => b.textContent === 'Show more'), rows = () => at('#d-peers', 'tr').filter(r => r.getAttribute('data-row'));
    assert.equal(rows().length, 50);
    focus(more).on.click({}); assert.equal(rows().length, 100); assert.ok(document.activeElement === more, 'more to show: the button keeps it');
    more.on.click({}); assert.equal(rows().length, 120); assert.equal(more.hidden, true);
    // Not assert.equal: printing this many nodes takes gigabytes.
    assert.ok(document.activeElement === rows()[100].querySelector('a'), 'the first new row has the focus');
    let stopped = 0; more.on.keydown({ key: 'Enter', repeat: true, preventDefault() { stopped++; } }); assert.equal(stopped, 1, 'Enter held down must not follow the link');
  });
});

test('a dashboard reload draws once for each answer', async () => {
  await page(mountDash, {}, async ({ reload, at }) => {
    const create = document.createElement; let drawn = 0;
    document.createElement = tag => { if (tag === 'thead') drawn++; return create(tag); };
    const input = at('#d-peers', 'input').find(i => i.getAttribute('aria-label') === 'Show disabled');
    input.on.change({ target: { checked: false } }); const once = drawn; assert.ok(once > 0);
    drawn = 0; await reload();
    // Eleven resources, plus the start and end of the activity load, which it shows.
    assert.ok(drawn <= 13 * once, `${drawn / once} draws`);
  });
});

test('a peer page reload or age tick leaves its nodes alone; a change keeps focus', async () => {
  const extra = { peerId: 'peer_a', inboxHead: { get: () => null, subscribe: () => () => {} }, recoveryStorage: null };
  await page(mountPeer, extra, async ({ root, data, clock, every, reload, at }) => {
    const facts = at('.pv-presence', 'dl')[0], main = [...root.querySelector('.pv-main').childNodes], table = at('.pv-threads', 'table')[0];
    assert.match(facts.textContent, /5m ago/);
    const copy = focus(at('.pv-main', 'button')[0]);
    clock.now += 60000; every(1000); assert.match(at('.pv-presence', 'dl')[0].textContent, /6m ago/); assert.equal(at('.pv-presence', 'dl')[0], facts);
    await reload();
    assert.deepEqual([...root.querySelector('.pv-main').childNodes].map((n, i) => n === main[i]), main.map(() => true));
    assert.equal(at('.pv-threads', 'table')[0], table); assert.match(table.textContent, /6m ago/); assert.equal(document.activeElement, copy);
    data.peers[0].peer.name = 'renamed'; await reload();
    assert.match(root.querySelector('.pv-main').textContent, /renamed/); assert.equal(document.activeElement, at('.pv-main', 'button')[0]);
    focus(link(at('.pv-threads', 'a'), '#thread/thr_2')); data.threads.unshift(thread('thr_0', ['peer_a'])); await reload();
    assert.equal(document.activeElement, link(at('.pv-threads', 'a'), '#thread/thr_2'));
    focus(link(at('.pv-health', 'a'), '#thread/thr_1')); data.health.failed[1].last_error = 'refused'; await reload();
    assert.equal(document.activeElement, link(at('.pv-health', 'a'), '#thread/thr_1'));
  });
});

test('a signing secret shown once stays through every redraw, until Done or the page is left', async t => {
  const extra = { peerId: 'peer_a', inboxHead: { get: () => null, subscribe: () => () => {} }, recoveryStorage: null };
  const css = Object.getOwnPropertyDescriptor(globalThis, 'CSS');
  globalThis.CSS = { escape: String };
  t.after(() => { if (css) Object.defineProperty(globalThis, 'CSS', css); else delete globalThis.CSS; });
  const listed = id => ({ route_id: id, owner_kind: 'peer', owner_id: 'peer_a', kind: 'http', host: id + '.example', verified_at: AT, created_at: AT });
  let left;
  await page(mountPeer, extra, async ({ root, store, api, reload, every }) => {
    let routes = [], gate = null;
    api.routes = async () => { const seen = JSON.parse(JSON.stringify({ routes })); await gate; return seen; };
    api.addRoute = async () => { routes = [listed('route_new')]; return { route_id: 'route_new', whsec: 'whsec_first' }; };
    api.rotateRoute = async id => ({ route_id: id, whsec: 'whsec_of_' + id });
    api.removeRoute = async id => { routes = routes.filter(r => r.route_id !== id); return null; };
    await reload();
    const section = root.querySelector('#pv-routes');
    const button = text => section.querySelectorAll('button').filter(b => b.textContent === text).at(-1);
    const shown = () => section.querySelectorAll('.pv-rt-secret').map(el => el.textContent);
    const turn = () => new Promise(resolve => setImmediate(resolve));
    left = shown;

    // A read that began before the route was added lands after it.
    let land; gate = new Promise(resolve => { land = resolve; });
    store.invalidate('peers'); await turn();
    button('Add route').on.click({});
    const form = section.querySelector('form'), kind = form.querySelector('select');
    kind.value = 'http'; kind.on.change();
    form.querySelectorAll('input')[0].value = 'https://hooks.example/x';
    await form.on.submit({ preventDefault() {} });
    assert.deepEqual(shown(), ['whsec_first']);
    const kept = section.querySelector('.pv-rt-secret');
    land(); gate = null; await turn(); await store.settled();
    assert.deepEqual(shown(), ['whsec_first'], 'a read from before the add closed it');

    // An event for the peer, the timed reload, a failed read, a route gone.
    await reload(); every(30000); await store.settled();
    const { routes: read } = api;
    api.routes = async () => { throw new Error('offline'); }; await reload();
    api.routes = read; routes = [listed('route_other')]; await reload();
    assert.equal(section.querySelector('.pv-rt-secret'), kept, 'a redraw replaced it');

    // Another route's new secret goes beside it.
    routes = [listed('route_new'), listed('route_other')]; await reload();
    const rotate = async () => { button('New secret').on.click({}); button('Confirm new secret').on.click({}); await turn(); await store.settled(); };
    await rotate();
    assert.deepEqual(shown(), ['whsec_first', 'whsec_of_route_other']);
    const said = section.querySelectorAll('.pv-rt-fresh').map(el => el.textContent);
    assert.match(said[0], /route_new/); assert.match(said[1], /route_other/);
    await rotate();
    assert.deepEqual(shown(), ['whsec_first', 'whsec_of_route_other'], 'a newer secret of the same route replaces its last one');
    const attrs = el => [...el.attributes.map(a => a.value), ...el.children.flatMap(attrs)];
    assert.ok(!attrs(root).some(v => v.includes('whsec_')), 'a secret is in an attribute');

    // Done closes its own, and so does removing its route here.
    section.querySelectorAll('.pv-rt-fresh')[0].querySelectorAll('button').find(b => b.textContent === 'Done').on.click({});
    assert.deepEqual(shown(), ['whsec_of_route_other']);
    button('Remove').on.click({}); button('Confirm remove').on.click({}); await turn(); await store.settled();
    assert.deepEqual(shown(), []);
    routes = [listed('route_last')]; await reload(); await rotate();
    assert.deepEqual(shown(), ['whsec_of_route_last']);
  });
  assert.deepEqual(left(), [], 'it outlived the page');
});

test('the Routes section says that nothing is pushed while the route in use is not verified', async () => {
  const extra = { peerId: 'peer_a', inboxHead: { get: () => null, subscribe: () => () => {} }, recoveryStorage: null };
  await page(mountPeer, extra, async ({ root, api, data, reload }) => {
    const listed = (id, verified_at, owner_id = 'peer_a') => ({ route_id: id, owner_kind: owner_id === 'peer_a' ? 'peer' : 'principal', owner_id, kind: 'http', host: id + '.example', verified_at, created_at: AT });
    const show = async routes => { api.routes = async () => ({ routes }); await reload(); const el = root.querySelector('.pv-rt-wait'); return el.hidden ? null : el.textContent; };
    const waits = 'new messages are not pushed: they wait until the peer pulls them. ';
    assert.equal(await show([]), null);
    assert.equal(await show([listed('route_a', null)]), 'The route in use, route_a.example, is not verified, so ' + waits + 'Press Verify to start pushes.');
    assert.equal(await show([listed('route_a', AT)]), null);
    assert.equal(await show([listed('route_a', AT), listed('route_b', null)]),
      'The peer\'s newest own route, route_b.example, is not verified. Unless a newer one was removed since, it is the route in use, and ' + waits + 'Press Verify to start pushes, or remove it to use the older route.');
    data.peers[0].principal_id = 'prn_a';
    assert.equal(await show([listed('route_p', AT, 'prn_a'), listed('route_a', null)]),
      'The peer\'s newest own route, route_a.example, is not verified. Unless a newer one was removed since, it is the route in use, and ' + waits + 'Press Verify to start pushes, or remove it to use the principal\'s route.');
    assert.equal(await show([listed('route_p', null, 'prn_a')]),
      'The route in use, route_p.example, is not verified, so ' + waits + 'It is the principal\'s: run vecnet route verify route_p to start pushes.');
    // The hub names the route in use: no guess, and an unverified one beside it is no fault.
    const used = (...a) => ({ ...listed(...a), used_by: ['peer_a'] });
    assert.equal(await show([used('route_a', null), listed('route_b', AT)]),
      'The route in use, route_a.example, is not verified, so ' + waits + 'Press Verify to start pushes, or remove it to use the newer route.');
    assert.equal(await show([used('route_a', AT), listed('route_b', null)]), null);
    data.peers[0].peer.kind = 'grokbot';
    assert.match(await show([{ ...listed('route_g', AT), kind: 'grokbot' }, listed('route_a', null)]), /new messages are not pushed: they wait undelivered\. /);
  });
});

test('the Routes section says no more than is true of the route when a subscription may push', async () => {
  const extra = { peerId: 'peer_a', inboxHead: { get: () => null, subscribe: () => () => {} }, recoveryStorage: null };
  await page(mountPeer, extra, async ({ root, api, reload }) => {
    const listed = (id, verified_at) => ({ route_id: id, owner_kind: 'peer', owner_id: 'peer_a', kind: 'http', host: id + '.example', verified_at, created_at: AT });
    const sub = (health, peer_id = 'peer_a') => ({ sub_id: 'sub_' + health, peer_id, url: 'hooks.example', health });
    let subs = [], routes = [listed('route_a', null)];
    api.routes = async () => ({ routes });
    api.subscriptions = async () => subs;
    const show = async list => { subs = list; await reload(); return root.querySelector('.pv-rt-wait').textContent; };
    const all = 'The route in use, route_a.example, is not verified, so new messages are not pushed: they wait until the peer pulls them. Press Verify to start pushes.';
    const only = 'The route in use, route_a.example, is not verified, so nothing is pushed through this route. Press Verify to start pushes through it.';
    assert.equal(await show([]), all);
    for (const health of ['ok', 'late', 'failing', 'a state of a later hub']) assert.equal(await show([sub('expired'), sub(health)]), only, health);
    for (const health of ['unverified', 'expired', 'paused_operator', 'paused_auth']) assert.equal(await show([sub(health)]), all, health);
    assert.equal(await show([sub('ok', 'peer_b')]), all, 'the subscription of another peer');
    const early = routesSection({ api, id: 'peer_a', time: String, reload() {} });
    early.draw({ id: 'peer_a', kind: 'session' }, [{ id: 'route_a', via: 'peer', kind: 'http', host: 'route_a.example', verified: null }], null, null);
    assert.equal(early.el.querySelector('.pv-rt-wait').textContent, only, 'the subscriptions have not loaded');

    routes = [listed('route_a', AT), listed('route_b', null)];
    assert.equal(await show([sub('ok')]), 'The peer\'s newest own route, route_b.example, is not verified. Unless a newer one was removed since, it is the route in use, and '
      + 'nothing is pushed through this route. Press Verify to start pushes through it, or remove it to use the older route.');
    // Which one is in use is not known: true with a subscription and without.
    routes = [listed('route_a', null), listed('route_b', AT)];
    for (const list of [[], [sub('ok')]]) assert.equal(await show(list), 'A route of this peer is not verified. If the hub uses it, nothing is pushed through it: verify it or remove it.');
  });
});

// The matrix needs a dialog, a location and element styles on top.
class DialogEl extends El {
  constructor(tag) { super(tag); this.style = { setProperty() {} }; this.isConnected = true; this.scrollTop = this.scrollLeft = 0; }
  get dataset() { return { dly: this.attrs['data-dly'] }; }
  showModal() { this.open = true; }
  close() { this.open = false; }
  replaceChildren(...xs) { super.replaceChildren(...xs); this.scrollTop = this.scrollLeft = 0; }
}
test('the delivery matrix keeps the focused cell, the scroll and its Retry button', async () => {
  const restore = installDom(), { window, location } = globalThis;
  Object.assign(document, { createElement: tag => new DialogEl(tag), body: new DialogEl('body'), getElementById: () => null });
  Object.assign(globalThis, { window: { addEventListener() {}, removeEventListener() {} }, location: { hash: '#thread/thr_1' } });
  const cell = (recipient, id) => ({ recipient, delivery_id: id, state: 'accepted', display: 'accepted', attempt: 1, updated_at: AT });
  const row = n => ({ message_id: 'msg_' + n, sender: 'peer_a', created_at: AT, excerpt: 'text ' + n, cells: [cell('peer_b', 'dly_' + n), cell('peer_c', 'dly_c' + n)] });
  const data = { rows: [row(1), row(2)], error: null };
  const api = { matrix: async () => { await data.gate; if (data.error) throw data.error; return JSON.parse(JSON.stringify({ recipients: ['peer_b', 'peer_c'], rows: data.rows, next_after: data.next || null })); } };
  const store = createStore({ api, now: () => START }), names = {};
  try {
    openMatrix('thr_1', { api, store, nameOf: id => names[id] || id, nav() {} });
    await store.settled();
    const dialog = document.body.querySelector('dialog'), scroll = dialog.querySelector('.mx-scroll'), detail = dialog.querySelector('.mx-detail');
    const cells = () => dialog.querySelectorAll('.mx-b').filter(b => b.dataset.dly), at = id => cells().find(b => b.dataset.dly === id);
    const reload = async () => { store.invalidate('thread:thr_1'); await store.settled(); };
    assert.equal(cells().length, 4);
    const grid = dialog.querySelector('.mx-grid'), hint = detail.children[0];
    focus(at('dly_c1')); await reload();
    assert.equal(dialog.querySelector('.mx-grid'), grid, 'the same answer again redraws nothing'); assert.equal(detail.children[0], hint);
    at('dly_c1').on.click({}); await reload();
    assert.equal(dialog.querySelector('.mx-grid'), grid, 'nor does a selected cell'); assert.equal(at('dly_c1').classList.contains('on'), true);
    scroll.scrollTop = 120; scroll.scrollLeft = 30;
    data.rows.push(row(3)); await reload();
    assert.notEqual(dialog.querySelector('.mx-grid'), grid); assert.equal(document.activeElement, at('dly_c1')); assert.equal(at('dly_c1').classList.contains('on'), true);
    assert.deepEqual([scroll.scrollTop, scroll.scrollLeft], [120, 30]);
    data.error = Object.assign(new Error('temporarily down'), { status: 503, code: 'unavailable' }); await reload();
    const retry = () => dialog.querySelectorAll('button').find(b => b.textContent === 'Retry');
    focus(retry()).on.click({}); await store.settled(); assert.equal(document.activeElement, retry(), 'a retry that fails keeps focus');
    data.error = null; retry().on.click({}); await store.settled();
    assert.equal(retry(), undefined); assert.equal(document.activeElement, scroll, 'focus stays in the dialog');
  } finally {
    document.body.querySelector('dialog')?.querySelector('.mx-x').on.click?.({});
    restore(); Object.assign(globalThis, { window, location });
  }
});
