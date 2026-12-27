import test from 'node:test';
import assert from 'node:assert/strict';
import v8 from 'node:v8';
import vm from 'node:vm';
import { createApi } from '../static/api.js';
import { createStore } from '../static/store.js';
import { fakeTab } from './tab-fixture.mjs';

function deferred() {
  let resolve;
  const promise = new Promise(done => { resolve = done; });
  return { promise, resolve };
}

const turn = () => new Promise(resolve => setImmediate(resolve));
async function until(condition) {
  for (let i = 0; i < 1000 && !condition(); i++) await turn();
  assert.ok(condition(), 'expected lifecycle boundary was never reached');
}

// Observe only this real signal. Track native listener identity/capture and
// automatic once-removal, so abort cleanup need not call removeEventListener.
function observedController() {
  const controller = new AbortController();
  const { signal } = controller;
  const add = signal.addEventListener.bind(signal);
  const remove = signal.removeEventListener.bind(signal);
  const active = new Set();
  const captureOf = options => typeof options === 'boolean' ? options : !!options?.capture;
  signal.addEventListener = (type, listener, options) => {
    if (type !== 'abort' || listener == null) return add(type, listener, options);
    const capture = captureOf(options);
    const prior = [...active].find(r => r.listener === listener && r.capture === capture);
    if (prior) return add(type, prior.wrapped, options);
    const record = { listener, capture, wrapped: null };
    record.wrapped = event => {
      if (options?.once) active.delete(record);
      if (typeof listener === 'function') listener.call(signal, event);
      else listener.handleEvent(event);
    };
    active.add(record);
    return add(type, record.wrapped, options);
  };
  signal.removeEventListener = (type, listener, options) => {
    const record = type === 'abort' && [...active].find(r =>
      r.listener === listener && r.capture === captureOf(options));
    if (!record) return remove(type, listener, options);
    active.delete(record);
    return remove(type, record.wrapped, options);
  };
  return { controller, signal, listeners: () => active.size };
}

const error = status => Object.assign(new Error(`synthetic ${status}`), { status });
const batch = cursor => ({
  events: [{ type: 'presence', data: { peer_id: 'peer_test' } }],
  next_cursor: cursor,
});

function fixture(t, script, refusals = []) {
  const observed = observedController();
  t.after(() => observed.controller.abort());
  const polls = [], acks = [], sleeps = [], order = [];
  const api = {
    async events(args) {
      polls.push({ after: args.after, wait: args.wait, listeners: observed.listeners() });
      order.push(`poll:${args.after ?? 'first'}`);
      const step = script.length ? script.shift() : null;
      const value = typeof step === 'function' ? await step() : step;
      if (value instanceof Error) throw value;
      return value;
    },
    async ack(cursor) {
      if (refusals.length) throw refusals.shift();
      acks.push(cursor);
      order.push(`ack:${cursor}`);
    },
  };
  const store = createStore({
    api, random: () => 0.5,
    sleep: async ms => { sleeps.push({ ms, listeners: observed.listeners() }); },
  });
  return { ...observed, store, polls, acks, sleeps, order,
    run: () => store.pump(observed.signal) };
}

test('completed batch waits release abort bookkeeping before each resumed poll', async t => {
  const cursors = Array.from({ length: 24 }, (_, i) => `e1.${i + 1}`);
  const h = fixture(t, cursors.map(batch));
  let loads = 0;
  h.store.resource('peers', async () => { h.order.push(`load:${++loads}`); return loads; });
  await h.run();
  assert.deepEqual(h.acks, cursors);
  assert.equal(loads, cursors.length);
  assert.deepEqual(h.order, ['poll:first', ...cursors.flatMap((cursor, i) =>
    [`load:${i + 1}`, `ack:${cursor}`, `poll:${cursor}`])]);
  assert.deepEqual(h.polls.slice(1).map(p => p.after), cursors);
  assert.ok(h.polls.slice(1).every(p => p.wait === 25));
  assert.deepEqual(h.polls.map(p => p.listeners), h.polls.map(() => 1),
    'a poll has its own abort listener and none that an earlier wait or poll left');
  assert.equal(h.signal.aborted, false);
  assert.equal(h.listeners(), 0);
});

for (const [label, terminal] of [['disabled/null', null], ['auth401', error(401)], ['auth403', error(403)]]) {
  for (const afterBatch of [false, true]) {
    test(`${label} termination releases abort bookkeeping ${afterBatch ? 'after a batch' : 'without a batch'}`, async t => {
      const h = fixture(t, [...(afterBatch ? [batch('e2.1')] : []), terminal]);
      let loads = 0;
      h.store.resource('peers', async () => ++loads);
      await h.run();
      assert.equal(h.signal.aborted, false, 'termination must not need a caller abort');
      assert.equal(h.store.conn(), 'stopped');
      assert.equal(h.polls.length, afterBatch ? 2 : 1);
      assert.equal(loads, afterBatch ? 1 : 0);
      assert.deepEqual(h.acks, afterBatch ? ['e2.1'] : []);
      assert.deepEqual(h.sleeps, []);
      assert.equal(h.listeners(), 0, 'normal termination must leave no abort listeners');
    });
  }
}

for (const status of [404, 503]) {
  test(`a settled ${status} resource error releases wait bookkeeping`, async t => {
    const h = fixture(t, [batch('e3.1'), null]);
    let loads = 0;
    const resource = h.store.resource('peers', async () => {
      if (++loads === 1) throw error(status);
      return 'recovered';
    });
    await h.run();
    await h.store.settled();
    assert.deepEqual(h.acks, ['e3.1']);
    if (status === 503) {
      assert.equal(loads, 2);
      assert.equal(resource.get(), 'recovered');
      assert.equal(resource.error(), null);
      assert.deepEqual(h.sleeps.map(s => s.ms), [1000]);
    } else {
      assert.equal(loads, 1);
      assert.equal(resource.error().status, 404);
      assert.deepEqual(h.sleeps, []);
    }
    assert.deepEqual(h.sleeps.map(s => s.listeners), h.sleeps.map(() => 0),
      'a completed failed load must release abort listeners before backoff');
    assert.equal(h.polls[1].listeners, 1, 'error settlement must clean up before polling');
    assert.equal(h.signal.aborted, false);
    assert.equal(h.listeners(), 0);
  });
}

test('a cursor reset releases its completed reload wait before resuming events', async t => {
  const purged = Object.assign(error(409), { details: { oldest_cursor: 'e4.0' } });
  const h = fixture(t, [purged, null]);
  let loads = 0;
  h.store.resource('peers', async () => ++loads);
  await h.run();
  assert.equal(loads, 1);
  assert.deepEqual(h.acks, []);
  assert.deepEqual(h.sleeps, []);
  assert.equal(h.polls[1].after, 'e4.0');
  assert.equal(h.polls[1].listeners, 1);
  assert.equal(h.signal.aborted, false);
  assert.equal(h.listeners(), 0);
});

test('a gated resource must finish before its batch is acked', { timeout: 5000 }, async t => {
  const gate = deferred();
  const h = fixture(t, [batch('e5.1'), null]);
  let started = false;
  const resource = h.store.resource('peers', async () => {
    started = true;
    await gate.promise;
    return 'shown';
  });
  const running = h.run();
  try {
    await until(() => started);
    await turn();
    assert.equal(resource.loading(), true);
    assert.deepEqual(h.acks, []);
    assert.equal(h.polls.length, 1);
    gate.resolve();
    await running;
    assert.equal(resource.get(), 'shown');
    assert.equal(resource.loading(), false);
    assert.deepEqual(h.acks, ['e5.1']);
    assert.equal(h.store.conn(), 'stopped');
  } finally {
    h.controller.abort();
    gate.resolve();
    await running;
    await h.store.settled();
  }
});

for (const reset of [false, true]) {
  test(`abort during a gated ${reset ? 'cursor-reset' : 'batch'} load stops without awaiting or acking it`,
    { timeout: 5000 }, async t => {
      const gate = deferred();
      const step = reset
        ? Object.assign(error(409), { details: { oldest_cursor: 'e6.0' } })
        : batch('e6.1');
      const h = fixture(t, [step]);
      let started = false, completed = false, stopped = false;
      const resource = h.store.resource('peers', async () => {
        started = true;
        await gate.promise;
        completed = true;
        return 'late snapshot';
      });
      const running = h.run().then(() => { stopped = true; });
      try {
        await until(() => started);
        await turn();
        assert.equal(resource.loading(), true);
        assert.deepEqual(h.acks, []);
        h.controller.abort();
        await until(() => stopped);
        assert.equal(completed, false, 'the pump must stop while the loader is still gated');
        assert.equal(h.store.conn(), 'stopped');
        assert.equal(h.listeners(), 0, 'abort must leave no listeners behind');
        assert.deepEqual(h.acks, []);
        assert.equal(h.polls.length, 1);
        gate.resolve();
        await h.store.settled();
        await turn();
        assert.equal(completed, true);
        assert.deepEqual(h.acks, [], 'a late load must not ack after abort');
        assert.equal(h.polls.length, 1);
        assert.equal(h.listeners(), 0);
      } finally {
        h.controller.abort();
        gate.resolve();
        await running;
        await h.store.settled();
      }
    });
}

// A request on a dead link: it settles only when its signal aborts.
const parked = signal => new Promise((resolve, reject) => {
  const stop = () => reject(Object.assign(new Error('request aborted'), { status: 0, code: 'aborted' }));
  if (signal.aborted) stop(); else signal.addEventListener('abort', stop, { once: true });
});

test('a poll that never answers is given up after 75 s, shown as an outage and asked again', { timeout: 5000 }, async t => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
  const { controller, signal, listeners } = observedController();
  t.after(() => controller.abort());
  const polls = [], sleeps = [], conns = [];
  const store = createStore({ random: () => 0.5, sleep: async ms => { sleeps.push(ms); }, api: {
    events: ({ signal, ...query }) => {
      polls.push(query);
      return polls.length === 2 ? Promise.resolve({ events: [], next_cursor: 'e1.1' }) : parked(signal);
    },
  } });
  store.onConn(state => conns.push(state));
  const running = store.pump(signal);
  await until(() => polls.length === 1);
  // Not sooner, also without a wait: the time counts from the call, so it holds
  // the queue for a connection and a slow line, and asking again starts over.
  t.mock.timers.tick(74999);
  await turn();
  assert.equal(polls.length, 1);
  t.mock.timers.tick(1);
  await until(() => polls.length === 3);
  assert.deepEqual(conns, ['reconnecting', 'live']);
  t.mock.timers.tick(74999);
  await turn();
  assert.equal(polls.length, 3);
  t.mock.timers.tick(1);
  await until(() => polls.length === 4);
  assert.deepEqual(polls, [{ wait: 0 }, { wait: 0 }, { after: 'e1.1', wait: 25 }, { after: 'e1.1', wait: 0 }]);
  assert.deepEqual(conns, ['reconnecting', 'live', 'reconnecting']);
  assert.deepEqual(sleeps, [1000, 1000]);
  assert.equal(listeners(), 1);
  controller.abort();
  await running;
  assert.equal(listeners(), 0);
  assert.equal(store.conn(), 'stopped');
});

test('a snapshot that never answers holds the ack only until its own limit', { timeout: 5000 }, async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const controller = new AbortController();
  t.after(() => controller.abort());
  const asked = [];
  let loads = 0;
  const json = body => new Response(JSON.stringify(body), { status: 200 });
  const api = createApi({ secret: 's', fetch: async (url, init) => {
    asked.push(url);
    if (url === '/v1/ack') return new Response(null, { status: 204 });
    if (url === '/v1/peers') return ++loads === 1 ? parked(init.signal).catch(() => { throw new DOMException('stopped', 'AbortError'); }) : json({ peers: [] });
    return asked.filter(u => u.startsWith('/v1/events')).length === 1 ? json(batch('e1.1')) : parked(init.signal);
  } });
  const store = createStore({ api, random: () => 0.5, sleep: async () => {} });
  const peers = store.resource('peers', () => api.peers());
  const running = store.pump(controller.signal);
  await until(() => loads === 1);
  t.mock.timers.tick(74999);
  await turn();
  assert.ok(!asked.includes('/v1/ack'));
  t.mock.timers.tick(1);
  await until(() => asked.includes('/v1/ack'));
  assert.equal(loads, 2);
  assert.deepEqual(peers.get(), { peers: [] });
  controller.abort();
  await running;
});

// A store in a tab that can be hidden. Polls with a wait park; others answer
// from script, or with nothing new, or never for 'silence'. Time is the mocked setTimeout's.
function tabbed(t, { script = [], hidden = false } = {}) {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const observed = observedController(), tab = fakeTab(hidden);
  t.after(() => observed.controller.abort());
  const h = { ...observed, tab, polls: [], acks: [], conns: [], open: 0 };
  h.store = createStore({ tab, random: () => 0.5, api: {
    async events({ signal, ...query }) {
      h.polls.push(query);
      h.open++;
      try {
        if (query.wait) return await parked(signal);
        const step = script.length ? script.shift() : null;
        if (step === 'silence') return await parked(signal);
        if (step instanceof Error) throw step;
        return step || { events: [], next_cursor: query.after || 'e1.0' };
      } finally { h.open--; }
    },
    async ack(cursor) { h.acks.push(cursor); },
  } });
  h.store.onConn(state => h.conns.push(state));
  h.pass = async ms => { t.mock.timers.tick(ms); for (let i = 0; i < 20; i++) await turn(); };
  return h;
}

test('a hidden tab holds no poll: it asks every 45 s without waiting, and long-polls again once shown', { timeout: 5000 }, async t => {
  const h = tabbed(t, { script: [null, batch('e1.1'), null] });
  let loads = 0;
  h.store.resource('peers', async () => ++loads);
  const running = h.store.pump(h.signal);
  await h.pass(0);
  assert.deepEqual(h.polls, [{ wait: 0 }, { after: 'e1.0', wait: 25 }]);
  assert.equal(h.open, 1);

  h.tab.set(true);
  await h.pass(0);
  assert.equal(h.open, 0, 'the parked poll ended');
  await h.pass(44999);
  assert.equal(h.polls.length, 2);
  await h.pass(1);
  // An event is still shown and acknowledged, so the title follows.
  assert.deepEqual(h.polls.slice(2), [{ after: 'e1.0', wait: 0 }]);
  assert.equal(loads, 1);
  assert.deepEqual(h.acks, ['e1.1']);
  await h.pass(45000);
  assert.deepEqual(h.polls.slice(3), [{ after: 'e1.1', wait: 0 }]);
  assert.equal(h.open, 0);

  h.tab.set(false);
  await h.pass(0);
  assert.deepEqual(h.polls.slice(4), [{ after: 'e1.1', wait: 25 }]);
  assert.equal(h.open, 1);
  assert.deepEqual(h.conns, ['live'], 'hiding a tab is no outage');
  assert.equal(h.listeners(), 1);
  h.controller.abort();
  await running;
  assert.equal(h.tab.watchers(), 0);
  assert.equal(h.listeners(), 0);
});

test('a tab opened in the background polls once at the start', { timeout: 5000 }, async t => {
  const h = tabbed(t, { hidden: true });
  const running = h.store.pump(h.signal);
  await h.pass(0);
  assert.deepEqual(h.polls, [{ wait: 0 }]);
  assert.equal(h.store.conn(), 'live');
  await h.pass(45000);
  assert.deepEqual(h.polls.slice(1), [{ after: 'e1.0', wait: 0 }]);
  h.controller.abort();
  await running;
});

test('hiding and showing a tab at once polls again without an outage', { timeout: 5000 }, async t => {
  const h = tabbed(t);
  const running = h.store.pump(h.signal);
  await h.pass(0);
  h.tab.set(true);
  h.tab.set(false);
  await h.pass(0);
  assert.deepEqual(h.polls.slice(1), Array(2).fill({ after: 'e1.0', wait: 25 }));
  assert.deepEqual(h.conns, ['live']);
  h.controller.abort();
  await running;
});

test('a hidden tab keeps its 45 s through an outage, and one shown again asks the hub at once', { timeout: 5000 }, async t => {
  const down = () => error(503);
  const h = tabbed(t, { hidden: true, script: [null, down(), down()] });
  const running = h.store.pump(h.signal);
  await h.pass(0);
  await h.pass(45000);
  assert.equal(h.store.conn(), 'reconnecting');
  await h.pass(1000); // the backoff
  await h.pass(44999);
  assert.equal(h.polls.length, 2);
  await h.pass(1);
  assert.equal(h.polls.length, 3);
  h.tab.set(false); // during a backoff of 2 s
  await h.pass(0);
  assert.deepEqual(h.polls.slice(3), [{ after: 'e1.0', wait: 0 }, { after: 'e1.0', wait: 25 }]);
  h.controller.abort();
  await running;
});

test('the poll of a hidden tab and one inside a backlog have the 75 s too', { timeout: 5000 }, async t => {
  const full = { events: Array(500).fill(batch('').events[0]), next_cursor: 'e1.500' };
  for (const [what, hidden, script] of [['hidden', true, [null, 'silence']], ['backlog', false, [full, 'silence']]]) {
    const h = tabbed(t, { hidden, script });
    const running = h.store.pump(h.signal);
    await h.pass(0);
    if (hidden) await h.pass(45000);
    assert.deepEqual([h.polls.length, h.open, h.polls[1].wait], [2, 1, 0], what);
    await h.pass(74999);
    assert.deepEqual([h.open, h.store.conn()], [1, 'live'], what);
    await h.pass(1);
    assert.deepEqual([h.open, h.store.conn()], [0, 'reconnecting'], what);
    h.controller.abort();
    await running;
    t.mock.timers.reset();
  }
});

test('an empty-poll pause releases its abort and tab listeners on completion and on abort', { timeout: 5000 }, async t => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
  const observed = observedController(), tab = fakeTab(false);
  t.after(() => observed.controller.abort());
  const polls = [];
  const store = createStore({
    tab, random: () => 0.5,
    api: {
      async events({ signal, ...query }) {
        polls.push({ ...query, listeners: observed.listeners() });
        if (polls.length > 20) { observed.controller.abort(); return null; }
        return { events: [], next_cursor: 'e1.1' };
      },
    },
  });
  const pass = async ms => { t.mock.timers.tick(ms); for (let i = 0; i < 20; i++) await turn(); };
  const running = store.pump(observed.signal);
  await pass(0);
  assert.equal(polls.length, 2);
  assert.equal(observed.listeners(), 1);
  assert.equal(tab.watchers(), 1);
  await pass(500);
  assert.equal(polls.length, 3);
  assert.equal(polls[2].listeners, 1, 'poll sees only its own deadline listener');
  assert.equal(observed.listeners(), 1, 'parked in the 1000 ms pause');
  assert.equal(tab.watchers(), 1);
  observed.controller.abort();
  await running;
  assert.equal(store.conn(), 'stopped');
  assert.equal(observed.listeners(), 0);
  assert.equal(tab.watchers(), 0);
});

// The parked pump must not keep what the last batch touched: a closed thread's
// loader reaches every message element the thread had.
v8.setFlagsFromString('--expose-gc');
const gc = vm.runInNewContext('gc');
async function collected(refs) {
  for (let i = 0; i < 20 && refs.some(r => r.deref()); i++) { await turn(); gc(); }
  return refs.map(r => !r.deref());
}

const arrival = (cursor, extra = {}) => ({
  events: [{ type: 'delivery', data: { message: { thread_id: 'thr_1' } }, ...extra }], next_cursor: cursor,
});
for (const [label, script, options, fail, parks, refusals = []] of [
  ['a batch', [() => arrival('e7.1')], {}, 0, 2],
  ['a batch whose views load after the ack', [() => arrival('e7.1')], { afterAck: true }, 0, 2],
  ['a batch whose load failed once', [() => arrival('e7.1')], {}, 1, 2],
  ['an ack that failed', [() => arrival('e7.1')], { afterAck: true }, 0, 2, [error(503)]],
  ['an ack that was refused', [() => arrival('e7.1')], { afterAck: true }, 0, 2, [error(404)]],
  ['an outage', [() => arrival('e7.1'), () => error(503), () => ({ events: [], next_cursor: 'e7.1' })], {}, 0, 4],
]) {
  test(`${label} leaves a closed view and its events to the garbage collector`, { timeout: 5000 }, async t => {
    const refs = [];
    const parked = deferred();
    const h = fixture(t, [...script.map(step => () => {
      const value = step();
      if (value.events && value.events.length) refs.push(new WeakRef(value.events[0]));
      return value;
    }), () => parked.promise], [...refusals]);
    // In a function of its own, so that this test's frame does not hold them.
    const open = () => {
      const view = { elements: new Array(1000).fill('message') };
      refs.push(new WeakRef(view));
      let loads = 0;
      return h.store.resource('thread:thr_1', async () => {
        if (view.elements.length && ++loads <= fail) throw error(503);
        return loads;
      }, options).subscribe(() => view.elements.length);
    };
    let close = open();
    await h.store.settled();
    const running = h.run();
    await until(() => h.polls.length === parks);
    await h.store.settled();
    assert.deepEqual(h.acks, refusals.some(e => e.status === 404) ? [] : ['e7.1']);
    close();
    close = null;
    assert.deepEqual(await collected(refs), refs.map(() => true));
    parked.resolve(null);
    await running;
  });
}
