import test from 'node:test';
import assert from 'node:assert/strict';
import v8 from 'node:v8';
import vm from 'node:vm';
import { hostNote, hostStatus, hostTree, mergeList, mergeOne, nameOr, stateText } from '../static/hosts-model.js';
import { mount } from '../static/hosts.js';
import { createStore } from '../static/store.js';
import { El } from './activity-dom-fixture.mjs';
import { fakeTab } from './tab-fixture.mjs';

// s is one opapi.HostSession, host one opapi.Host (PROTOCOL §2.12).
const s = (key, parent = null, over = {}) => ({ key, parent, client: 'claude', id: key, name: key, unnamed: true, title: '', cwd: '/w', model: '', state: 'idle', last_activity: '2026-12-24T10:00:00.000Z', ...over });
const shape = sessions => hostTree(sessions).map(r => [r.session.key, r.depth]);
const host = (id, over = {}) => ({ host_id: id, label: id, online: true, last_seen: null, received_at: null, version: '', total: 0, sessions: [], ...over });
const at = n => `2026-12-24T10:00:0${n}.000Z`;

test('children sit under their parent; running first, then newest', () => {
  assert.deepEqual(shape([
    s('older', 'p', { last_activity: '2026-12-24T09:00:00.000Z' }),
    s('stopped', null, { state: 'not_running', last_activity: '2026-12-24T11:00:00.000Z' }),
    s('p'), s('newer', 'p'), s('grandchild', 'older'),
  ]), [['p', 0], ['newer', 1], ['older', 1], ['grandchild', 2], ['stopped', 0]]);
});

test('every session shows exactly once: cut parent, cycle, repeated key, own parent', () => {
  assert.deepEqual(shape([s('orphan', 'cut-away'), s('a', 'b'), s('b', 'a'), s('dup'), s('dup'), s('me', 'me')]),
    [['dup', 0], ['dup', 0], ['me', 0], ['orphan', 0], ['a', 0], ['b', 1]]);
});

test('what hangs from a cycle sits under its parent, also when it was active last', () => {
  const newer = { last_activity: '2026-12-24T11:00:00.000Z' }, newest = { last_activity: '2026-12-24T12:00:00.000Z' };
  const ab = [s('a', 'b'), s('b', 'a'), s('c', 'a', newest), s('d', 'c', newest)];
  assert.deepEqual(hostTree(ab).map(r => [r.session.key, r.depth, r.parentName]), [['a', 0, ''], ['c', 1, 'a'], ['d', 2, 'c'], ['b', 1, 'a']]);
  // Two cycles come in the order of the rows they are entered at.
  assert.deepEqual(shape([...ab, s('x', 'y', newer), s('y', 'x')]), [['x', 0], ['y', 1], ['a', 0], ['c', 1], ['d', 2], ['b', 1]]);
  // A repeated key on a cycle: only its first row is on it.
  assert.deepEqual(shape([s('a', 'b'), s('b', 'a', newer), s('a', 'c', newest), s('c', 'b', newest)]), [['a', 0], ['b', 1], ['c', 2], ['a', 2]]);
});

test('a row names the parent it sits under, and a repeated key has its children once', () => {
  const sessions = [
    s('kid', 'dup'), s('dup', null, { name: 'second', last_activity: '2026-12-24T09:00:00.000Z' }), s('dup', null, { name: 'first' }),
    s('orphan', 'cut-away', { last_activity: '' }),
  ];
  const given = [...sessions];
  assert.deepEqual(hostTree(sessions).map(r => [r.session.name, r.depth, r.parentName]),
    [['first', 0, ''], ['kid', 1, 'first'], ['second', 0, ''], ['orphan', 0, '']]);
  assert.deepEqual(sessions, given); // the held host keeps its order
  // The second dup row is inside the first one's tree, before its last child.
  assert.deepEqual(shape([s('dup'), s('a', 'dup'), s('dup', 'a'), s('b', 'dup')]), [['dup', 0], ['a', 1], ['dup', 2], ['b', 1]]);
  assert.deepEqual(hostTree([]), []);
});

test('an older answer never replaces a newer one', () => {
  let v = mergeList(new Map(), { now: at(1), hosts: [host('a', { total: 1 }), host('b')] });
  v = mergeOne(v, { now: at(3), host: host('a', { total: 3 }) });
  v = mergeList(v, { now: at(2), hosts: [host('a', { total: 2 })] });
  assert.equal(v.get('a').host.total, 3);
  assert.equal(v.has('b'), false);
  assert.equal(mergeList(v, { now: at(4), hosts: [] }).size, 0);
});

test('a list drops only hosts it is later than, and sets the order', () => {
  const held = mergeOne(mergeOne(new Map(), { now: at(3), host: host('new') }), { now: at(2), host: host('b') });
  const v = mergeList(held, { now: at(2), hosts: [host('a'), host('b')] });
  assert.deepEqual([...v].map(([id, e]) => [id, e.asOf]), [['a', at(2)], ['b', at(2)], ['new', at(3)]]);
  assert.equal(mergeList(held, { now: at(2), hosts: [] }).has('b'), true); // not later, so no proof that b is gone
  assert.deepEqual([...held.keys()], ['new', 'b']); // a merge leaves the view it was given
});

test('an answer older than the last list adds no host and leaves the order', () => {
  const ids = v => [...v.keys()];
  const list = (v, n, ...hosts) => mergeList(v, { now: at(n), hosts: hosts.map(id => host(id)) });
  const one = (v, n, id) => mergeOne(v, { now: at(n), host: host(id) });
  const v = list(list(new Map(), 1, 'gone', 'a'), 3, 'a', 'new', 'z');
  assert.deepEqual(ids(list(v, 2, 'z', 'gone', 'a')), ['a', 'new', 'z']);
  assert.deepEqual(ids(one(v, 2, 'gone')), ['a', 'new', 'z']);
  // The time of the list stays with the view through the answers after it.
  assert.deepEqual(ids(one(list(v, 2, 'gone'), 2, 'gone')), ['a', 'new', 'z']);
  assert.deepEqual(ids(list(one(v, 4, 'late'), 2, 'gone')), ['a', 'new', 'z', 'late']);
  // At the same time it is not older.
  assert.deepEqual(ids(one(v, 3, 'same')), ['a', 'new', 'z', 'same']);
  assert.deepEqual(ids(list(v, 3, 'z', 'new', 'a')), ['z', 'new', 'a']);
});

test('one host: a later answer replaces it, an older one does not, and at the same time the last to come does', () => {
  const v = mergeOne(new Map(), { now: at(2), host: host('a', { total: 2 }) });
  const total = (now, n) => mergeOne(v, { now, host: host('a', { total: n }) }).get('a').host.total;
  assert.deepEqual([total(at(1), 1), total(at(2), 5), total(at(3), 3)], [2, 5, 3]);
  assert.equal(v.get('a').host.total, 2);
});

test('a name without a visible character gives way to the id', () => {
  for (const blank of ['', ' ', '\x1b', '\x00\x01', '\u202e', '\u200b\u200d', '\n', '\u3164', '\uffa0', '\u115f', '\u2800', '\ud800']) assert.equal(nameOr(blank, 'the-id'), 'the-id', JSON.stringify(blank));
  for (const name of ['a', '7', '-', '工作站', '🦊', '❤️', 'नमस्ते', 'ไทย', 'مرحبا', ' x \u200b']) assert.equal(nameOr(name, 'the-id'), name);
  assert.deepEqual(hostTree([s('p', null, { name: '\u200b' }), s('kid', 'p')]).map(r => [r.name, r.parentName]), [['p', ''], ['kid', 'p']]);
});

test('words for states, status and a cut list', () => {
  assert.deepEqual(['working', 'idle', 'waiting', 'not_running', '', 'new', 'constructor'].map(stateText), ['working', 'idle', 'waiting for its user', 'not running', '', '', '']);
  const now = Date.parse('2026-12-24T10:05:00.000Z');
  assert.equal(hostStatus(host('a'), now), 'online');
  assert.equal(hostStatus(host('a', { online: false, last_seen: at(0) }), now), 'offline · last seen 5m ago');
  assert.equal(hostStatus(host('a', { online: false }), now), 'offline · no report yet');
  assert.equal(hostNote(host('a', { total: 240, sessions: Array.from({ length: 200 }, (_, i) => s('k' + i)) })), 'Showing the 200 most recently active of 240 sessions.');
  assert.equal(hostNote(host('a', { total: 1, sessions: [s('k')] })), '');
});

// ---------- the page ----------

class HostEl extends El {
  get isConnected() { return document.body.contains(this); }
  showModal() { this.open = true; }
  close() { this.open = false; queueMicrotask(() => this.on.close?.()); }
  select() {}
}
const turn = () => new Promise(resolve => setImmediate(resolve));
const failure = status => Object.assign(new Error('synthetic ' + status), { status });

// world mounts the page. answers are the hub's: list(), one(id) and invite().
// calls holds 'list', 'invite' or the host id of each request, in order. clock
// is the browser's, in ms; the page's mocked timers do not move it.
function world(t, answers) {
  t.mock.timers.enable({ apis: ['setInterval', 'setTimeout'] });
  const before = globalThis.document, body = new HostEl('body'), root = new HostEl('div');
  const w = { root, body, calls: [], signals: [], toasts: [], copied: [], feed: new Set(), tab: fakeTab(), clock: 0, command: "printf %s 'vn_hostinvite_x' | vecnet local enable --web --hub https://hub.example --token - --write" };
  globalThis.document = {
    body, activeElement: body, createElement: tag => new HostEl(tag), querySelectorAll: s => body.querySelectorAll(s),
    execCommand: () => { w.copied.push(document.activeElement.value); return true; },
  };
  t.after(() => { globalThis.document = before; });
  body.append(root);
  const ask = async (name, signal, answer) => { w.calls.push(name); w.signals.push(signal); return answer(); };
  const invite = answers.invite || (() => ({ token: 'vn_hostinvite_x', expires_at: '2026-12-25T10:00:00.000Z', command: w.command }));
  const api = {
    hosts: ({ signal }) => ask('list', signal, () => answers.list(signal)),
    host: (id, { signal }) => ask(id, signal, () => answers.one(id)),
    createHostInvite: ({ signal }) => ask('invite', signal, invite),
  };
  const activity = { subscribe: fn => { w.feed.add(fn); return () => w.feed.delete(fn); } };
  w.off = mount(root, { api, store: createStore({ api, now: () => w.clock }), activity, tab: w.tab, toast: (...args) => w.toasts.push(args) });
  w.emit = ev => { for (const fn of [...w.feed]) fn(ev); };
  w.settle = async () => { for (let i = 0; i < 5; i++) await turn(); };
  w.changed = id => { w.emit({ type: 'host', data: { host_id: id, at: at(2) } }); return w.settle(); };
  w.pass = ms => { t.mock.timers.tick(ms); return w.settle(); };
  w.secs = () => w.root.querySelectorAll('.host-sec');
  w.click = text => { const b = w.body.querySelectorAll('button').find(b => b.textContent === text); if (!b.disabled) b.on.click(); return w.settle(); };
  return w;
}

test('peer text stays text and a section offers no action', async t => {
  const w = world(t, { list: () => ({ now: at(1), hosts: [host('host_a', { total: 1, sessions: [s('k', null, { title: '<img src=x onerror=alert(1)>', cwd: '/srv/<b>app</b>' })] })] }) });
  await w.settle();
  const sec = w.root.querySelector('.host-sec');
  for (const want of ['<img src=x onerror=alert(1)>', '/srv/<b>app</b>', 'unnamed']) assert.ok(sec.textContent.includes(want), want);
  for (const tag of ['img', 'b', 'a', 'button', 'input']) assert.equal(sec.querySelector(tag), null, tag);
});

test('a host event refetches that host only, once at a time, and leaves other sections alone', async t => {
  const gates = [];
  const w = world(t, { list: () => ({ now: at(1), hosts: [host('host_a'), host('host_b')] }),
    one: id => new Promise(done => gates.push(() => done({ now: at(2), host: host(id, { total: 1, sessions: [s('k')] }) }))) });
  await w.settle();
  const other = w.root.querySelectorAll('.host-sec')[1];
  for (let i = 0; i < 5; i++) w.emit({ type: 'host', data: { host_id: 'host_a', at: at(2) } });
  await w.settle(); assert.deepEqual(w.calls, ['list', 'host_a']);
  gates.shift()(); await w.settle(); assert.deepEqual(w.calls, ['list', 'host_a', 'host_a']);
  gates.shift()(); await w.settle(); assert.equal(w.root.querySelectorAll('.host-sec')[1], other);
  assert.deepEqual(w.secs().map(e => e.querySelectorAll('tbody').length), [1, 0]);
  w.emit({ type: 'resync', data: {} }); await w.settle(); assert.equal(w.calls.at(-1), 'list');
  w.emit({ type: 'ready', data: {} }); await w.settle(); assert.deepEqual(w.calls.slice(3), ['list', 'list']);
});

test('the invite is shown once and goes with the page', async t => {
  const w = world(t, { list: () => ({ now: at(1), hosts: [] }) });
  await w.settle(); assert.match(w.root.textContent, /No hosts yet\./);
  w.root.querySelector('button').on.click(); await w.settle();
  assert.equal(w.body.querySelector('pre').textContent, w.command);
  w.off();
  assert.equal(w.body.querySelector('dialog'), null);
  assert.equal(w.feed.size, 0);
});

test('the invite dialog copies the command, keeps the token to its text, and leaves nothing when closed', async t => {
  const w = world(t, { list: () => ({ now: at(1), hosts: [] }) });
  await w.settle();
  await w.click('Add host');
  const dialog = w.body.querySelector('dialog');
  assert.match(dialog.textContent, /Shown once\. Run it on the machine you want to list\./);
  assert.match(dialog.textContent, /expires \d+ Dec/);
  assert.match(dialog.textContent, /That machine needs a vecnet version that has vecnet local enable --web\. No released version has it yet\./);
  const every = el => [el, ...el.children.flatMap(every)], marks = every(w.body).map(el => JSON.stringify(el.attributes));
  assert.ok(marks.some(m => m.includes('host-inv-title')));
  for (const m of marks) assert.doesNotMatch(m, /hostinvite/);
  await w.click('Copy command');
  assert.deepEqual(w.copied, [w.command]);
  dialog.close(); // Escape
  await w.settle();
  assert.equal(w.body.querySelector('dialog'), null);
  assert.doesNotMatch(w.body.textContent, /hostinvite/);
  assert.equal(document.activeElement.textContent, 'Add host');
  await w.click('Add host');
  // Enter still held down on Done would press Add host again.
  let stopped = 0;
  w.root.querySelector('button').on.keydown?.({ key: 'Enter', repeat: true, preventDefault: () => stopped++ });
  assert.equal(stopped, 1);
  await w.click('Done');
  assert.equal(w.body.querySelector('dialog'), null);
  assert.deepEqual(w.calls, ['list', 'invite', 'invite']);
});

test('one press asks for one invite, a refusal is said, and an answer after the page is gone is dropped', async t => {
  let gate;
  const w = world(t, { list: () => ({ now: at(1), hosts: [] }), invite: () => new Promise((resolve, reject) => { gate = { resolve, reject }; }) });
  await w.settle();
  await w.click('Add host');
  await w.click('Add host');
  assert.deepEqual(w.calls, ['list', 'invite']);
  gate.reject(failure(429)); await w.settle();
  assert.deepEqual(w.toasts, [['Could not create an invite: synthetic 429', true]]);
  await w.click('Add host');
  assert.deepEqual(w.calls, ['list', 'invite', 'invite']);
  w.off();
  gate.resolve({ command: w.command, expires_at: at(9) }); await w.settle();
  assert.equal(w.body.querySelector('dialog'), null);
});

test('a page that is left says and asks nothing more when its requests end', async t => {
  const refuse = [], pending = () => new Promise((resolve, reject) => { refuse.push(reject); });
  const w = world(t, { list: () => ({ now: at(1), hosts: [host('host_a')] }), invite: pending, one: pending });
  await w.settle();
  await w.click('Add host');
  await w.changed('host_a');
  w.off();
  for (const reject of refuse) reject(failure(404));
  await w.settle();
  assert.deepEqual([w.toasts, w.calls], [[], ['list', 'invite', 'host_a']]);
});

test('a section is label, status, version, note and table, with children under their parent', async t => {
  const keys = ['lead', 'b', 'c', 'd', 'e', 'f'], sessions = keys.map((key, i) => s(key, keys[i - 1] || null));
  Object.assign(sessions[0], { unnamed: false, title: 'Fix the importer', cwd: '/work/app', model: 'm-1', state: 'waiting', last_activity: at(0) });
  Object.assign(sessions[5], { state: 'new', last_activity: '' });
  const w = world(t, { list: () => ({ now: at(1), hosts: [host('host_a', { label: 'workstation', version: '0.3.0', total: 240, sessions })] }) });
  await w.settle();
  const [sec] = w.secs();
  assert.deepEqual(sec.children.slice(0, 3).map(e => e.textContent), ['workstation', 'online · vecnet 0.3.0', 'Showing the 6 most recently active of 240 sessions.']);
  assert.deepEqual(sec.querySelectorAll('th').map(e => e.textContent), ['Client', 'Session', 'State', 'Directory', 'Model', 'Last activity']);
  const rows = sec.querySelector('tbody').children, cells = rows.map(r => r.children.map(c => c.textContent));
  assert.deepEqual(cells[0], ['claude', 'leadFix the importer', 'waiting for its user', '/work/app', 'm-1', '1s ago']);
  assert.deepEqual(cells[1].slice(0, 2), ['claude', '↳ b unnamed']);
  assert.deepEqual(cells[5].slice(2), ['unknown', '/w', '—', '—']);
  assert.deepEqual(rows.map(r => r.className), ['', 'host-d1', 'host-d2', 'host-d3', 'host-d4', 'host-d4']);
  assert.deepEqual(rows.map(r => r.querySelector('[aria-label]')?.getAttribute('aria-label')), [undefined, 'started by lead', 'started by b', 'started by c', 'started by d', 'started by e']);
  assert.equal(w.root.querySelector('[style]'), null); // the CSP blocks it
});

test('a host or session whose name shows nothing is drawn with its id', async t => {
  const sessions = [s('key-1', null, { id: 'id-1', name: '\u200b' }), s('key-2', 'key-1', { id: 'id-2', name: 'child' })];
  const w = world(t, { list: () => ({ now: at(1), hosts: [host('host_a', { label: '\u200b', total: 2, sessions })] }) });
  await w.settle();
  const [sec] = w.secs(), [row, child] = sec.querySelector('tbody').children;
  assert.equal(sec.querySelector('h2').textContent, 'host_a');
  assert.equal(row.children[1].querySelector('span').textContent, 'id-1');
  assert.equal(child.querySelector('[aria-label]').getAttribute('aria-label'), 'started by id-1');
});

test('an online host without sessions says so, and an offline one is only its status line', async t => {
  const w = world(t, { list: () => ({ now: at(1), hosts: [host('host_a', { version: '0.3.0' }), host('host_b', { online: false, last_seen: at(0) }), host('host_c', { online: false })] }) });
  assert.match(w.root.textContent, /Loading…$/);
  await w.settle();
  assert.deepEqual(w.secs().map(e => e.children.map(c => c.textContent)), [
    ['host_a', 'online · vecnet 0.3.0', 'No sessions.'], ['host_b', 'offline · last seen 1s ago'], ['host_c', 'offline · no report yet']]);
  assert.doesNotMatch(w.root.textContent, /Loading|No hosts yet/);
});

test('a row stays the same element while only its age moves, whatever comes and goes around it', async t => {
  let now = at(3), sessions = [s('k', null, { last_activity: at(1) }), s('gone')];
  const w = world(t, { list: () => ({ now, hosts: [host('host_a', { sessions })] }) });
  await w.settle();
  const [sec] = w.secs(), table = sec.querySelector('table'), [row] = sec.querySelector('tbody').children;
  assert.match(row.textContent, /2s ago$/);
  [now, sessions] = [at(6), [s('k', null, { last_activity: at(5) }), s('new', 'k')]];
  await w.pass(30000);
  assert.deepEqual(w.calls, ['list', 'list']);
  assert.deepEqual([w.secs()[0], sec.querySelector('table'), sec.querySelector('tbody').children[0]], [sec, table, row]);
  assert.match(row.textContent, /1s ago$/);
  assert.match(sec.textContent, /↳ new/);
  assert.doesNotMatch(sec.textContent, /gone/);
});

test('the sections keep the order of the list', async t => {
  let list = { now: at(1), hosts: [host('b'), host('c')] };
  const w = world(t, { list: () => list });
  await w.settle();
  list = { now: at(2), hosts: [host('a'), host('b'), host('c')] };
  await w.pass(30000);
  assert.deepEqual(w.secs().map(e => e.querySelector('h2').textContent), ['a', 'b', 'c']);
});

test('a host that is not found reloads the list; another failure keeps what is shown until the next one', async t => {
  let list = { now: at(1), hosts: [host('host_a'), host('host_b')] }, status = 503;
  const w = world(t, { list: () => { if (list instanceof Error) throw list; return list; }, one: () => { throw failure(status); } });
  await w.settle();
  await w.changed('host_a');
  assert.deepEqual([w.calls, w.secs().length], [['list', 'host_a'], 2]);
  [list, status] = [{ now: at(3), hosts: [host('host_b')] }, 404];
  await w.changed('host_a');
  assert.deepEqual([w.calls.slice(2), w.secs().map(e => e.querySelector('h2').textContent)], [['host_a', 'list'], ['host_b']]);
  list = failure(503);
  await w.pass(30000);
  assert.match(w.root.textContent, /Hosts unavailablesynthetic 503/);
  assert.equal(w.secs().length, 1);
  list = { now: at(4), hosts: [] };
  await w.pass(30000);
  assert.doesNotMatch(w.root.textContent, /unavailable/);
  assert.match(w.root.textContent, /No hosts yet\. Add one, then run the command it gives you on that machine\./);
});

test('ages move on while the list fails, in the same rows', async t => {
  let down = false;
  const hosts = [host('host_a', { sessions: [s('k', null, { last_activity: at(1) })] }), host('host_b', { online: false, last_seen: at(1) })];
  const w = world(t, { list: () => { if (down) throw failure(503); return { now: at(1), hosts }; } });
  await w.settle();
  const [row] = w.secs()[0].querySelector('tbody').children;
  const ages = () => [row.children.at(-1).textContent, w.secs()[1].querySelector('.host-status').textContent];
  assert.deepEqual(ages(), ['now', 'offline · last seen now']);
  down = true;
  for (const hours of [1, 2]) {
    w.clock = hours * 3600000;
    await w.pass(30000);
    assert.match(w.root.textContent, /Hosts unavailable/);
    assert.deepEqual(ages(), [hours + 'h ago', `offline · last seen ${hours}h ago`]);
  }
  assert.equal(w.secs()[0].querySelector('tbody').children[0], row);
});

test('a list from a hub whose clock was set back starts the page afresh', async t => {
  let list = { now: at(5), hosts: [host('host_a'), host('host_b')] };
  const w = world(t, { list: () => list, one: id => ({ now: at(3), host: host(id, { version: '0.4.0' }) }) });
  await w.settle();
  list = { now: at(2), hosts: [host('host_b')] };
  w.emit({ type: 'ready', data: {} }); await w.settle();
  assert.deepEqual(w.secs().map(e => e.querySelector('h2').textContent), ['host_b']);
  await w.changed('host_b');
  assert.match(w.root.textContent, /vecnet 0\.4\.0/);
});

test('a hub clock set back while the stream stays open starts the page afresh as well', async t => {
  let list = { now: at(5), hosts: [host('host_a'), host('host_b')] };
  const w = world(t, { list: () => list, one: id => ({ now: at(3), host: host(id, { version: '0.4.0' }) }) });
  await w.settle();
  list = { now: at(2), hosts: [host('host_b', { online: false })] };
  await w.pass(30000);
  assert.deepEqual(w.secs().map(e => e.children.map(c => c.textContent)), [['host_b', 'offline · no report yet']]);
  await w.changed('host_b');
  assert.match(w.root.textContent, /vecnet 0\.4\.0/);
});

test('many hosts that change together cost a few reads and one list', async t => {
  const ids = Array.from({ length: 40 }, (_, i) => 'host_' + i), gates = [];
  const w = world(t, { list: () => ({ now: at(1), hosts: ids.map(id => host(id)) }), one: id => new Promise(done => gates.push(() => done({ now: at(2), host: host(id, { version: '0.4.0' }) }))) });
  await w.settle();
  for (const id of ids) w.emit({ type: 'host', data: { host_id: id, at: at(2) } });
  await w.settle();
  assert.deepEqual(w.calls, ['list', 'host_0', 'host_1', 'host_2', 'host_3', 'list']);
  // A host that is being read is read again, whatever else is open.
  w.emit({ type: 'host', data: { host_id: 'host_3', at: at(3) } });
  for (const done of gates.splice(0)) done();
  await w.settle();
  assert.deepEqual(w.calls.slice(6), ['host_3']);
  for (const done of gates.splice(0)) done();
  await w.changed('host_39');
  assert.equal(w.calls.at(-1), 'host_39');
});

test('changes that keep coming ask for one list in five seconds', async t => {
  const ids = Array.from({ length: 12 }, (_, i) => 'host_' + i), never = () => new Promise(() => {});
  const w = world(t, { list: () => ({ now: at(1), hosts: ids.map(id => host(id)) }), one: never });
  await w.settle();
  for (const id of ids.slice(0, 4)) await w.changed(id); // these reads stay open
  const lists = () => w.calls.filter(c => c === 'list').length;
  const more = async () => { for (const id of ids.slice(4)) await w.changed(id); };
  await more();
  assert.equal(lists(), 2); // the first change asks at once
  await more();
  await w.pass(4900);
  assert.equal(lists(), 2);
  await w.pass(100);
  assert.equal(lists(), 3); // for the changes since
  await more();
  await w.pass(4900);
  assert.equal(lists(), 3); // this list has its five seconds too
  await w.pass(100);
  assert.equal(lists(), 4);
  await w.pass(5000);
  assert.equal(lists(), 4); // nothing changed
  await more();
  assert.equal(lists(), 5);
  await more();
  w.off();
  await w.pass(10000);
  assert.equal(lists(), 5);
});

test('hosts with the same label can be told apart, and the table is a named stop for the keyboard', async t => {
  const w = world(t, { list: () => ({ now: at(1), hosts: [host('host_a', { label: 'box', sessions: [s('k')] }), host('host_b', { label: 'box' })] }) });
  await w.settle();
  const heads = w.secs().map(e => e.querySelector('h2'));
  assert.deepEqual(heads.map(e => [e.textContent, e.getAttribute('title')]), [['box', 'host_a'], ['box', 'host_b']]);
  const table = w.secs()[0].querySelector('.host-table');
  assert.deepEqual(['tabindex', 'role', 'aria-labelledby'].map(a => table.getAttribute(a)), ['0', 'group', heads[0].getAttribute('id')]);
});

test('a hidden tab does not poll, and one shown again loads at once', async t => {
  const w = world(t, { list: () => ({ now: at(1), hosts: [] }) });
  await w.settle();
  w.tab.set(true);
  await w.pass(90000);
  assert.deepEqual(w.calls, ['list']);
  w.tab.set(false); await w.settle();
  assert.deepEqual(w.calls, ['list', 'list']);
  await w.pass(30000);
  assert.deepEqual(w.calls, ['list', 'list', 'list']);
});

v8.setFlagsFromString('--expose-gc');
const gc = vm.runInNewContext('gc');
test('the section of a host that is gone is let go', async t => {
  let hosts = [host('host_a', { sessions: [s('k')] }), host('host_b')], n = 1;
  const w = world(t, { list: () => ({ now: at(n++), hosts }) });
  await w.settle();
  const ref = (() => new WeakRef(w.secs()[0]))();
  hosts = [host('host_b')];
  await w.pass(30000);
  assert.equal(w.secs().length, 1);
  for (let i = 0; i < 20 && ref.deref(); i++) { await turn(); gc(); }
  assert.ok(!ref.deref(), 'the page still holds the section');
});

test('a page that is left ends its reads, timer and listeners, and goes to the garbage collector', async t => {
  let silent = false;
  const parked = signal => new Promise((resolve, reject) => signal.addEventListener('abort', () => reject(failure(0)), { once: true }));
  const w = world(t, { list: signal => (silent ? parked(signal) : { now: at(1), hosts: [host('host_a', { sessions: [s('k')] })] }) });
  await w.settle();
  silent = true;
  await w.pass(30000);
  assert.deepEqual([w.calls, w.signals[1].aborted], [['list', 'list'], false]);
  // In a function of its own, so that this test's frame does not hold the page.
  const leave = () => {
    const ref = new WeakRef(w.secs()[0]);
    w.off();
    assert.deepEqual([w.signals[1].aborted, w.feed.size, w.tab.watchers()], [true, 0, 0]);
    w.root.replaceChildren(); // as the shell does
    w.off = null;
    w.signals.length = 0; // the reason of an abort holds the stack it came from
    return ref;
  };
  const ref = leave();
  await w.pass(90000);
  assert.deepEqual([w.calls, w.toasts], [['list', 'list'], []]);
  for (let i = 0; i < 20 && ref.deref(); i++) { await turn(); gc(); }
  assert.ok(!ref.deref(), 'something still holds the page');
});
