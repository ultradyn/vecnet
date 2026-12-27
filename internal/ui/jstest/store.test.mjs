import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import { APIError, createApi } from '../static/api.js';
import { createStore, tagsFor } from '../static/store.js';
import { fakeTab } from './tab-fixture.mjs';

const fixture = JSON.parse(await readFile(new URL('../../opapi/testdata/tags.json', import.meta.url), 'utf8'));
const api401 = () => new APIError(401, 'unauthenticated', 'no');

// A fake hub. `script` holds one entry per /v1/events call: a value is
// returned, an Error is thrown, a function is called. When the script runs out
// the pump is aborted, so a run ends without the test having to stop it.
// By default a held empty poll advances the fake clock by query.wait seconds,
// as a real long-poll would; pass `hold` to simulate a proxy that answers early.
function hub(script, {
  onAck = () => {},
  random = () => 0.5,
  hold = (query, value) => (query.wait && !(value && value.events && value.events.length) && !(value && value.hub_restarting) ? query.wait * 1000 : 0),
} = {}) {
  const calls = [], acks = [], sleeps = [];
  const controller = new AbortController();
  let clock = 0;
  const advance = ms => { clock += ms; };
  const api = {
    events: async args => {
      const { signal, ...query } = args;
      calls.push(query);
      if (!script.length) { controller.abort(); return { events: [], next_cursor: query.after }; }
      const step = script.shift();
      const value = typeof step === 'function' ? await step(query, advance) : step;
      if (value instanceof Error) throw value;
      clock += hold(query, value);
      return value;
    },
    ack: async cursor => { await onAck(cursor); acks.push(cursor); return null; },
  };
  const store = createStore({ api, now: () => clock, random, sleep: async ms => { sleeps.push(ms); clock += ms; } });
  return { api, store, calls, acks, sleeps, controller, advance, run: () => store.pump(controller.signal) };
}

const delivery = thread => ({ type: 'delivery', data: { message: { thread_id: thread } } });
function deferred() {
  let resolve, reject;
  const promise = new Promise((res, rej) => { resolve = res; reject = rej; });
  return { promise, resolve, reject };
}
const turn = () => new Promise(resolve => setImmediate(resolve));
// Counts event-loop turns, not time, and fails the test that was waiting: these
// loaders only ever need a few turns, and node --test has no default timeout.
async function until(cond) {
  for (let i = 0; i < 1000 && !cond(); i++) await turn();
  assert.ok(cond(), 'never happened: ' + cond);
}

test('tagsFor matches internal/opapi/testdata/tags.json row for row', () => {
  assert.ok(fixture.length >= 7);
  for (const row of fixture) assert.deepEqual(tagsFor(row.event), row.tags, row.event.type);
});

test('tagsFor mirrors opapi.Tags on malformed events: they invalidate nothing', () => {
  for (const event of [
    { type: 'reaction' },
    { type: 'reaction', data: {} },
    { type: 'reaction', data: { thread_id: 7 } },
    { type: 'reaction', data: { thread_id: '' } },
    { type: 'delivery' },
    { type: 'delivery', data: null },
    { type: 'delivery', data: [] },
    { type: 'delivery', data: 'thr_1' },
    { type: 'delivery', data: {} },
    { type: 'delivery', data: { message: 'thr_1' } },
    { type: 'delivery', data: { message: { thread_id: 7 } } },
    { type: 'receipt', data: { thread_id: 7 } },
    { type: 'receipt', data: {} },
    { type: 'thread_updated', data: { thread_id: '' } },
    { type: 'approval_expired', data: {} },
    { type: 'presence', data: {} },
    { type: 'presence', data: { peer_id: 7 } },
    { type: 'presence', data: { peer_id: 'peer_1', thread_id: 7 } },
    { type: 'directory_updated', data: { peer_id: '' } },
    { type: 'constructor', data: { thread_id: 'thr_1' } },
  ]) assert.deepEqual(tagsFor(event), [], JSON.stringify(event));
});

// What detail=refs leaves of an event (PROTOCOL §2.3).
function refsOf(ev) {
  if (ev.type === 'hub_notice') return ev;
  const data = {};
  for (const k of ['thread_id', 'peer_id', 'reason']) if (Object.hasOwn(ev.data, k)) data[k] = ev.data[k];
  const { message } = ev.data;
  if (message === null) data.message = null;
  else if (message && Object.hasOwn(message, 'thread_id')) data.message = { thread_id: message.thread_id };
  return { ...ev, data };
}
test('an event read as detail=refs touches what the whole one does', async () => {
  const notice = JSON.parse(await readFile(new URL('../../../docs/protocol/examples/11-hub-notice-event.json', import.meta.url), 'utf8'));
  assert.deepEqual(tagsFor(notice), ['notices']);
  const events = [
    ...fixture.map(row => row.event),
    { type: 'delivery', data: { delivery_id: 'dly_1', recipient: 'peer_1', message: { thread_id: 'thr_1', sender: 'peer_2', content: { text: 'body' } } } },
    { type: 'operator_view', data: { reason: 'read', thread_id: 'thr_1' } },
    { type: 'operator_view', data: { reason: 'subscription', thread_id: null } },
    { type: 'operator_view', data: { reason: 'subscription' } }, // thread_id absent is not null: it touches nothing
    { type: 'thread_updated', data: { thread_id: 'thr_1', title: 'new', message: null } },
    notice,
  ];
  for (const ev of events) assert.deepEqual(tagsFor(refsOf(ev)), tagsFor(ev), JSON.stringify(ev));
});

const full = (cursor, events) => ({ events: Array.from({ length: 500 }, (_, i) => events[i % events.length]), next_cursor: cursor });

test('a backlog of full pages is read to its end, shown once and acked once', async () => {
  const h = hub([
    full('e1.500', [delivery('thr_1'), { type: 'receipt', data: { thread_id: 'thr_2' } }]),
    full('e1.1000', [delivery('thr_3')]),
    { events: [{ type: 'presence', data: { peer_id: 'peer_1' } }], next_cursor: 'e1.1001' },
  ]);
  const loads = {}, order = [];
  for (const tag of ['inbox', 'peers', 'thread:thr_1', 'thread:thr_2', 'thread:thr_3', 'subs']) {
    h.store.resource(tag, async told => { loads[tag] = [...(loads[tag] || []), [...told].sort().join()]; order.push(`${h.calls.length} ${h.acks.length}`); });
  }
  await h.run();
  await h.store.settled();
  assert.deepEqual(h.calls, [{ wait: 0 }, { after: 'e1.500', wait: 0 }, { after: 'e1.1000', wait: 0 }, { after: 'e1.1001', wait: 25 }]);
  assert.deepEqual(h.acks, ['e1.1001']);
  // Each view loads once for the backlog, with every cause in it; the threads
  // with a delivery once more after the ack.
  assert.deepEqual(loads, {
    inbox: ['delivery,receipt'], peers: ['presence'],
    'thread:thr_1': ['delivery', 'ack'], 'thread:thr_2': ['receipt'], 'thread:thr_3': ['delivery', 'ack'],
  });
  assert.deepEqual(order.slice(0, 5), Array(5).fill('3 0'), 'loads come after the last page and before the ack');
});

test('a backlog that ends on a full page is shown when the next page is empty', async () => {
  const h = hub([full('e1.500', [delivery('thr_1')]), { events: [], next_cursor: 'e1.500' }]);
  let loads = 0;
  h.store.resource('thread:thr_1', async () => ++loads);
  await h.run();
  await h.store.settled();
  assert.deepEqual(h.calls, [{ wait: 0 }, { after: 'e1.500', wait: 0 }, { after: 'e1.500', wait: 25 }]);
  assert.deepEqual(h.acks, ['e1.500']);
  assert.equal(loads, 2);
});

test('a backlog is shown and acked at least every 20 pages', async () => {
  const h = hub([...Array.from({ length: 21 }, (_, i) => full('e1.' + (i + 1), [delivery('thr_1')])), { events: [], next_cursor: 'e1.21' }]);
  const ackedAt = [];
  h.store.resource('inbox', async () => { ackedAt.push(h.calls.length); });
  await h.run();
  assert.deepEqual(h.acks, ['e1.20', 'e1.21']);
  assert.deepEqual(ackedAt, [20, 22]);
});

test('a page that fails during a backlog is asked for again, and nothing is acked before the end', async () => {
  const h = hub([
    full('e1.500', [delivery('thr_1')]),
    new APIError(503, 'unavailable', 'down'),
    { events: [], next_cursor: 'e1.500', hub_restarting: { retry_after_ms: 5000 } },
    { events: [delivery('thr_2')], next_cursor: 'e1.501' },
  ]);
  const loads = [];
  h.store.resource('inbox', async told => { loads.push(`${[...told].sort()} after ${h.calls.length} polls and ${h.acks.length} acks`); });
  await h.run();
  await h.store.settled();
  assert.deepEqual(h.calls, [{ wait: 0 }, ...Array(3).fill({ after: 'e1.500', wait: 0 }), { after: 'e1.501', wait: 25 }]);
  assert.deepEqual(h.acks, ['e1.501']);
  assert.deepEqual(loads, ['delivery,reconnect after 4 polls and 0 acks']);
  assert.deepEqual(h.sleeps, [1000, 5000]);
});

test('a cursor purged during a backlog reloads everything and drops what was collected', async () => {
  const h = hub([
    full('e1.500', [delivery('thr_1')]),
    new APIError(409, 'cursor_purged', 'old', { oldest_cursor: 'e2.0' }),
    { events: [], next_cursor: 'e2.0' },
  ]);
  const loads = [];
  h.store.resource('peers', async told => { loads.push([...told].join()); });
  h.store.resource('thread:thr_1', async told => { loads.push([...told].join()); });
  await h.run();
  await h.store.settled();
  assert.deepEqual(h.calls, [{ wait: 0 }, { after: 'e1.500', wait: 0 }, { after: 'e2.0', wait: 25 }, { after: 'e2.0', wait: 25 }]);
  assert.deepEqual(h.acks, []);
  assert.deepEqual(loads, ['reload', 'reload']);
});

test('first events call has no after and wait=0; never sends e0.0', async () => {
  const { calls, run } = hub([
    { events: [], next_cursor: 'e3.4' },
    { events: [], next_cursor: 'e3.4' },
  ]);
  await run();
  assert.deepEqual(calls[0], { wait: 0 });
  assert.deepEqual(calls[1], { after: 'e3.4', wait: 25 });
  assert.deepEqual(calls[2], { after: 'e3.4', wait: 25 });
  assert.ok(calls.every(call => call.after !== 'e0.0'));
});

test('a first call that fails is retried without after', async () => {
  const { calls, run } = hub([new APIError(0, 'network', 'down'), { events: [], next_cursor: 'e3.4' }]);
  await run();
  assert.deepEqual(calls[0], { wait: 0 });
  assert.deepEqual(calls[1], { wait: 0 });
  assert.deepEqual(calls[2], { after: 'e3.4', wait: 25 });
});

test('503 reconnect keeps the last cursor and shows one reconnecting state per outage', async () => {
  const h = hub([
    { events: [delivery('thr_1')], next_cursor: 'e3.4' },
    new APIError(503, 'unavailable', 'restarting'),
    new APIError(0, 'network', 'reset'),
    { events: [delivery('thr_2')], next_cursor: 'e3.5' },
  ]);
  const seen = [];
  h.store.onConn(state => seen.push(state));
  await h.run();
  // The first poll that the hub answers must not be held for 25 s.
  assert.deepEqual(h.calls.slice(1, 4), [25, 0, 0].map(wait => ({ after: 'e3.4', wait })));
  assert.deepEqual(h.acks, ['e3.4', 'e3.5']);
  assert.deepEqual(seen, ['live', 'reconnecting', 'live', 'stopped']);
});

test('batch: invalidates, awaits reload, then acks; ack never precedes settled', async () => {
  const order = [];
  const gate = deferred();
  const h = hub([{ events: [delivery('thr_1')], next_cursor: 'e1.1' }], { onAck: cursor => { order.push(`ack ${cursor}`); } });
  let loads = 0;
  const resource = h.store.resource('thread:thr_1', async () => {
    loads++;
    order.push('load');
    await gate.promise;
    order.push('loaded');
    return loads;
  });
  const running = h.run();
  // The load is parked on the gate: give the pump every chance to ack early.
  await until(() => order.includes('load'));
  for (let i = 0; i < 20; i++) await turn();
  assert.deepEqual(h.acks, []);
  assert.equal(resource.loading(), true);
  gate.resolve();
  await running;
  await h.store.settled();
  // The thread is loaded once more after the ack, which accepted its delivery.
  assert.deepEqual(order, ['load', 'loaded', 'ack e1.1', 'load', 'loaded']);
  assert.deepEqual(h.acks, ['e1.1']);
  assert.equal(resource.get(), 2);
});

test('a batch of unknown events still acks and reloads nothing', async () => {
  const h = hub([{ events: [{ type: 'future_event', data: {} }], next_cursor: 'e1.1' }]);
  let loads = 0;
  h.store.resource('inbox', async () => ++loads);
  await h.run();
  assert.equal(loads, 0);
  assert.deepEqual(h.acks, ['e1.1']);
});

test('a batch reloads only the tags it names', async () => {
  const h = hub([{ events: [delivery('thr_1')], next_cursor: 'e1.1' }]);
  const loads = { inbox: 0, threads: 0, one: 0, two: 0, peers: 0 };
  h.store.resource('inbox', async () => loads.inbox++);
  h.store.resource('threads', async () => loads.threads++);
  h.store.resource('thread:thr_1', async () => loads.one++);
  h.store.resource('thread:thr_2', async () => loads.two++);
  h.store.resource('peers', async () => loads.peers++);
  await h.run();
  await h.store.settled();
  // thread:thr_1 loads again after the ack that accepted its delivery.
  assert.deepEqual(loads, { inbox: 1, threads: 1, one: 2, two: 0, peers: 0 });
});

// The delivery matrix race (scripts/ui/matrix.mjs): a batch's snapshots load
// before its ack, by design, so they show the operator's own deliveries as
// queued; the ack then makes them accepted, and the hub logs no event to the
// operator for that. Without a reload after the ack the open views stay stale.
test('a paid ack reloads the threads its delivery events named, after the ack', async () => {
  let state = 'queued';
  const order = [];
  const h = hub([{ events: [delivery('thr_1'), { type: 'operator_view', data: { reason: 'read', thread_id: 'thr_2' } }], next_cursor: 'e1.1' }], {
    onAck: cursor => { order.push('ack ' + cursor); state = 'accepted'; },
  });
  const one = h.store.resource('thread:thr_1', async () => { order.push('load one ' + state); return state; });
  const two = h.store.resource('thread:thr_2', async () => { order.push('load two ' + state); return state; });
  await h.run();
  await h.store.settled();
  assert.equal(one.get(), 'accepted', 'the thread view still shows the delivery as it was before the ack');
  // thr_2 had no delivery in the batch: the ack changed nothing there.
  assert.deepEqual(order, ['load one queued', 'load two queued', 'ack e1.1', 'load one accepted']);
  assert.equal(two.get(), 'queued');
});

test('a refused ack leaves its threads for the next paid ack, which covers them', async () => {
  let refuse = true;
  const acked = [];
  const h = hub([
    { events: [delivery('thr_1')], next_cursor: 'e1.1' },
    { events: [delivery('thr_2')], next_cursor: 'e1.2' },
  ], {
    onAck: cursor => {
      if (refuse) { refuse = false; throw new APIError(422, 'invalid_value', 'no'); }
      acked.push(cursor);
    },
  });
  const loads = { one: 0, two: 0 };
  h.store.resource('thread:thr_1', async () => loads.one++);
  h.store.resource('thread:thr_2', async () => loads.two++);
  await h.run();
  await h.store.settled();
  assert.deepEqual(acked, ['e1.2']);
  // thr_1: its batch, then after the e1.2 ack. thr_2: its batch, then after the ack.
  assert.deepEqual(loads, { one: 2, two: 2 });
});

test('a failed ack is retried before the next poll, and a batch is acked once', async () => {
  let fails = 1;
  const h = hub([{ events: [delivery('thr_1')], next_cursor: 'e1.1' }, { events: [], next_cursor: 'e1.1' }], {
    onAck: () => { if (fails-- > 0) throw new APIError(503, 'unavailable', 'later'); },
  });
  await h.run();
  assert.deepEqual(h.acks, ['e1.1']);
  assert.deepEqual(h.sleeps, [1000]);
  assert.equal(h.calls.length, 3);
});

test('an ack the hub refuses outright does not wedge the loop', async () => {
  const h = hub([{ events: [delivery('thr_1')], next_cursor: 'e1.1' }, { events: [], next_cursor: 'e1.1' }], {
    onAck: () => { throw new APIError(422, 'invalid_value', 'cursor is past the newest event'); },
  });
  await h.run();
  assert.deepEqual(h.sleeps, [1000]);
  assert.equal(h.calls.length, 3);
});

test('409 resumes at oldest_cursor and invalidates all', async () => {
  const purged = new APIError(409, 'cursor_purged', 'purged', { oldest_cursor: 'e2.9' });
  const h = hub([purged, { events: [], next_cursor: 'e2.9' }]);
  const loads = { inbox: 0, thread: 0 };
  h.store.resource('inbox', async () => loads.inbox++);
  h.store.resource('thread:thr_1', async () => loads.thread++);
  await h.run();
  assert.deepEqual(h.calls[0], { wait: 0 });
  assert.deepEqual(h.calls[1], { after: 'e2.9', wait: 25 });
  assert.deepEqual(loads, { inbox: 1, thread: 1 });
  assert.deepEqual(h.sleeps, []);
  assert.deepEqual(h.acks, []);
});

test('409 re-syncs before it resumes', async () => {
  const gate = deferred();
  const purged = new APIError(409, 'cursor_purged', 'purged', { oldest_cursor: 'e2.9' });
  const h = hub([purged]);
  let started = false;
  h.store.resource('inbox', async () => { started = true; await gate.promise; });
  const running = h.run();
  await until(() => started);
  for (let i = 0; i < 20; i++) await turn();
  assert.equal(h.calls.length, 1);
  gate.resolve();
  await running;
  assert.deepEqual(h.calls[1], { after: 'e2.9', wait: 25 });
});

test('a 409 with no oldest_cursor backs off instead of spinning', async () => {
  const h = hub([new APIError(409, 'conflict', 'no cursor named')]);
  await h.run();
  assert.deepEqual(h.sleeps, [1000]);
});

test('401 stops the loop; 403 and 204 stop with conn stopped; no retry', async () => {
  for (const step of [api401(), new APIError(403, 'forbidden', 'no'), null]) {
    const h = hub([step, { events: [], next_cursor: 'e1.1' }]);
    assert.equal(h.store.conn(), 'connecting');
    await h.run();
    assert.equal(h.calls.length, 1);
    assert.equal(h.store.conn(), 'stopped');
    assert.deepEqual(h.sleeps, []);
    assert.deepEqual(h.acks, []);
  }
});

test('a 200 with no readable body backs off and retries; only a real 204 stops', async () => {
  const lost = () => new Response(new ReadableStream({
    start(controller) {
      controller.enqueue(new TextEncoder().encode('{"events":['));
      controller.error(new TypeError('terminated'));
    },
  }), { status: 200 });
  const replies = [
    () => new Response('<html>proxy</html>', { status: 200 }),
    () => new Response('', { status: 200 }),
    () => new Response('{"events":[{"cur', { status: 200 }),
    lost,
    () => new Response('null', { status: 200 }),
    () => new Response(JSON.stringify({ events: [], next_cursor: 'e1.1' }), { status: 200 }),
    () => new Response(null, { status: 204 }),
  ];
  const urls = [], sleeps = [], conns = [];
  const controller = new AbortController();
  const fetch = async url => {
    urls.push(url);
    if (!replies.length) { controller.abort(); throw new DOMException('stopped', 'AbortError'); }
    return replies.shift()();
  };
  const store = createStore({ api: createApi({ secret: 's', fetch }), random: () => 0.5, sleep: async ms => { sleeps.push(ms); } });
  store.onConn(state => conns.push(state));
  await store.pump(controller.signal);
  assert.deepEqual(sleeps, [1000, 2000, 4000, 8000, 16000]);
  assert.equal(urls.length, 7);
  for (const url of urls.slice(0, 6)) assert.equal(url, '/v1/events?wait=0&detail=refs');
  assert.equal(urls[6], '/v1/events?after=e1.1&wait=25&detail=refs');
  assert.deepEqual(conns, ['reconnecting', 'live', 'stopped']);
});

test('a poll that answers retries what failed, with no event to prompt it', async () => {
  const quiet = { events: [], next_cursor: 'e1.1' };
  for (const script of [
    [new APIError(503, 'unavailable', 'restarting'), quiet, quiet], // a hub restart over a page load
    [quiet, quiet],                                                  // back before the first poll
  ]) {
    const h = hub(script);
    let fail = true, loads = 0;
    const resource = h.store.resource('threads', async () => {
      loads++;
      if (fail) throw new Error('hub down');
      return loads;
    });
    await resource.reload();
    assert.equal(resource.error().message, 'hub down');
    fail = false;
    await h.run();
    await h.store.settled();
    assert.equal(resource.error(), null);
    assert.equal(resource.get(), 2);
    assert.equal(loads, 2);
  }
});

test('a poll reloads only what failed, and a resource that keeps failing costs one load a poll', async () => {
  const quiet = { events: [], next_cursor: 'e1.1' };
  // Each poll answers once the last one's retry has finished, as a real long-poll would.
  const poll = async () => { await h.store.settled(); return quiet; };
  const h = hub([poll, poll, poll]);
  const loads = { good: 0, bad: 0 };
  const good = h.store.resource('peers', async () => ++loads.good);
  const bad = h.store.resource('inbox', async () => { loads.bad++; throw new APIError(503, 'unavailable', 'hub down'); });
  await good.reload();
  await bad.reload();
  await h.run();
  await h.store.settled();
  assert.equal(loads.good, 1);
  assert.equal(loads.bad, 4);
  assert.deepEqual(h.sleeps, []);
});

test('a batch whose snapshot fails is not acked until the snapshot loads, then exactly once', async () => {
  const h = hub([{ events: [delivery('thr_1')], next_cursor: 'e1.5' }, { events: [], next_cursor: 'e1.5' }]);
  let loads = 0;
  const ackedAt = [];
  const history = h.store.resource('thread:thr_1', async () => {
    if (++loads === 1) throw new APIError(503, 'unavailable', 'snapshot unavailable');
    ackedAt.push(h.acks.length); // nothing acked while the snapshot is unshown
    return loads;
  });
  await h.run();
  await h.store.settled();
  // The third load is the reload after the ack, which accepted the delivery.
  assert.deepEqual(ackedAt, [0, 1]);
  assert.deepEqual(h.acks, ['e1.5']);
  assert.equal(loads, 3);
  assert.equal(history.get(), 3);
  assert.equal(history.error(), null);
  assert.deepEqual(h.sleeps, [1000]);
});

test('a snapshot that keeps failing holds the cursor and backs off; the hub refusing it does not wedge', async () => {
  for (const [err, wantAcks] of [
    [new APIError(503, 'unavailable', 'down'), []],
    [new APIError(0, 'network', 'unreachable'), []],
    [new APIError(404, 'not_found', 'gone'), ['e1.5']],
  ]) {
    const h = hub([{ events: [delivery('thr_1')], next_cursor: 'e1.5' }, { events: [], next_cursor: 'e1.5' }]);
    let loads = 0;
    // Stop after a few retries: a retryable failure never acks. The fake sleep
    // does not yield, so the loader stops the run itself.
    h.store.resource('thread:thr_1', async () => { if (++loads >= 4) h.controller.abort(); throw err; });
    await h.run();
    assert.deepEqual(h.acks, wantAcks, err.message);
    if (!wantAcks.length) assert.ok(h.sleeps.length >= 3, 'backs off');
  }
});

test('5xx backs off 1,2,4…30 s with fake sleep; success resets', async () => {
  const down = () => new APIError(503, 'unavailable', 'down');
  const states = [];
  const h = hub([
    down(), () => (states.push(h.store.conn()), down()), down(), down(), down(), down(), down(),
    () => (states.push(h.store.conn()), { events: [], next_cursor: 'e1.1' }),
    { events: [], next_cursor: 'e1.1' }, // a held poll that ends well: the hub is back
    () => (states.push(h.store.conn()), down()),
    new APIError(0, 'network', 'unreachable'),
    { events: [], next_cursor: 'e1.1' },
  ]);
  await h.run();
  assert.deepEqual(h.sleeps, [1000, 2000, 4000, 8000, 16000, 30000, 30000, 1000, 2000]);
  assert.deepEqual(states, ['reconnecting', 'reconnecting', 'live']);
});

test('reconnect delays have bounded jitter, cap at 30 s and reset after recovery', async () => {
  const delays = [];
  for (const random of [() => 0, () => 1]) {
    const down = () => new APIError(503, 'unavailable', 'restarting');
    const h = hub([
      ...Array.from({ length: 8 }, down),
      { events: [], next_cursor: 'e1.1' }, { events: [], next_cursor: 'e1.1' }, down(),
    ], { random });
    await h.run();
    assert.ok(h.sleeps[0] >= 800 && h.sleeps[0] <= 1200);
    assert.ok(h.sleeps.every(ms => ms >= 800 && ms <= 30000));
    assert.equal(h.sleeps[8], h.sleeps[0]);
    delays.push(h.sleeps[0]);
  }
  assert.deepEqual(delays, [800, 1200]);
});

test('conn goes connecting, live, reconnecting, live, and the watcher hears each change', async () => {
  const h = hub([{ events: [], next_cursor: 'e1.1' }, new APIError(0, 'network', 'down'), { events: [], next_cursor: 'e1.1' }]);
  const seen = [];
  const off = h.store.onConn(state => seen.push(state));
  await h.run();
  off();
  assert.deepEqual(seen, ['live', 'reconnecting', 'live', 'stopped']);
});

test('aborting stops the loop, parks nothing and does not ack', async () => {
  const gate = deferred();
  const h = hub([{ events: [delivery('thr_1')], next_cursor: 'e1.1' }]);
  h.store.resource('inbox', async () => { await gate.promise; });
  const running = h.run();
  await until(() => h.calls.length > 0);
  for (let i = 0; i < 5; i++) await turn();
  h.controller.abort();
  await running;
  assert.deepEqual(h.acks, []);
  assert.equal(h.store.conn(), 'stopped');
  gate.resolve();
});

test('two invalidates in one tick call the loader once; failed load keeps last value and sets error', async () => {
  const store = createStore({ api: {} });
  let loads = 0, fail = false;
  const resource = store.resource('inbox', async () => {
    loads++;
    if (fail) throw new Error('hub down');
    return { n: loads };
  });
  store.invalidate('inbox');
  store.invalidate('inbox', 'inbox');
  await store.settled();
  assert.equal(loads, 1);
  assert.deepEqual(resource.get(), { n: 1 });
  assert.equal(resource.error(), null);

  fail = true;
  store.invalidate('inbox');
  await store.settled();
  assert.equal(loads, 2);
  assert.deepEqual(resource.get(), { n: 1 });
  assert.equal(resource.error().message, 'hub down');

  fail = false;
  await resource.reload();
  assert.deepEqual(resource.get(), { n: 3 });
  assert.equal(resource.error(), null);
});

test('a loader that throws before it returns a promise is an ordinary failed load', async () => {
  const store = createStore({ api: {} });
  let fail = true;
  const resource = store.resource('inbox', () => {
    if (fail) throw new Error('bad query');
    return Promise.resolve('ok');
  });
  await resource.reload();
  assert.equal(resource.error().message, 'bad query');
  assert.equal(resource.loading(), false);
  fail = false;
  await resource.reload();
  assert.equal(resource.get(), 'ok');
  assert.equal(resource.loading(), false);
});

test('an invalidate during a load reloads once more, with no overlapping loads', async () => {
  const store = createStore({ api: {} });
  const gates = [deferred(), deferred()];
  let loads = 0, active = 0, most = 0;
  const resource = store.resource('peers', async () => {
    const gate = gates[loads++];
    most = Math.max(most, ++active);
    await gate.promise;
    active--;
    return loads;
  });
  store.invalidate('peers');
  await until(() => loads > 0);
  store.invalidate('peers');
  store.invalidate('peers');
  let settled = false;
  const done = store.settled().then(() => { settled = true; });
  gates[0].resolve();
  await until(() => loads >= 2);
  assert.equal(settled, false);
  gates[1].resolve();
  await done;
  assert.equal(loads, 2);
  assert.equal(most, 1);
  assert.equal(resource.get(), 2);
  assert.equal(resource.loading(), false);
});

test('invalidateAll reloads every resource; settled resolves at once when idle', async () => {
  const store = createStore({ api: {} });
  await store.settled();
  const loads = [];
  store.resource('a', async () => loads.push('a'));
  store.resource('b', async () => loads.push('b'));
  store.resource('thread:1', async () => loads.push('c'));
  store.invalidateAll();
  await store.settled();
  assert.deepEqual(loads.sort(), ['a', 'b', 'c']);
});

test('two resources can share a tag', async () => {
  const store = createStore({ api: {} });
  const seen = [];
  const a = store.resource('thread:1', async () => seen.push('messages'));
  const b = store.resource('thread:1', async () => seen.push('matrix'));
  store.invalidate('thread:1');
  await store.settled();
  assert.deepEqual(seen.sort(), ['matrix', 'messages']);
  assert.ok(a.get() && b.get());
});

test('the first subscriber loads; subscribers hear changes; a thrown subscriber harms nobody', async () => {
  const store = createStore({ api: {} });
  const originalError = console.error;
  console.error = () => {};
  try {
    let loads = 0, heard = 0;
    const resource = store.resource('inbox', async () => ++loads);
    assert.equal(resource.get(), undefined);
    assert.equal(resource.loading(), false);
    const noisy = resource.subscribe(() => { throw new Error('render bug'); });
    const off = resource.subscribe(() => { heard++; });
    assert.equal(resource.loading(), true);
    await store.settled();
    assert.equal(loads, 1);
    assert.equal(resource.get(), 1);
    assert.equal(resource.loading(), false);
    assert.ok(heard >= 1);
    const before = heard;
    off();
    noisy();
    await resource.reload();
    assert.equal(heard, before);
  } finally { console.error = originalError; }
});

test('a resource whose last subscriber left stops loading, and reloads when it returns', async () => {
  const store = createStore({ api: {} });
  let loads = 0;
  const resource = store.resource('inbox', async () => ++loads);
  const off = resource.subscribe(() => {});
  await store.settled();
  off();
  store.invalidate('inbox');
  store.invalidateAll();
  await store.settled();
  assert.equal(loads, 1);
  const again = resource.subscribe(() => {});
  await store.settled();
  assert.equal(loads, 2);
  again();
});

test('a load that ends after the last subscriber left does not make the resource current', async () => {
  const store = createStore({ api: {} });
  const gate = deferred();
  let loads = 0, version = 1;
  const resource = store.resource('inbox', async () => {
    const seen = version;
    if (++loads === 1) await gate.promise;
    return seen;
  });
  const off = resource.subscribe(() => {});
  await until(() => loads === 1);
  off();
  version = 2;
  store.invalidate('inbox');
  gate.resolve();
  await store.settled();
  const again = resource.subscribe(() => {});
  await store.settled();
  assert.equal(loads, 2);
  assert.equal(resource.get(), 2);
  again();
});

test('a resource loaded before its first subscriber is not loaded again for it', async () => {
  const store = createStore({ api: {} });
  let loads = 0;
  const resource = store.resource('inbox', async () => ++loads);
  await resource.reload();
  const off = resource.subscribe(() => {});
  await store.settled();
  assert.equal(loads, 1);
  off();
});

test('hubNow applies the setHubNow offset with a client clock 5 min off', () => {
  const hubTime = Date.parse('2026-11-02T10:00:00.000Z');
  let client = hubTime - 5 * 60_000;
  const store = createStore({ api: {}, now: () => client });
  assert.equal(store.hubNow(), client);
  store.setHubNow('2026-11-02T10:00:00.000Z');
  assert.equal(store.hubNow(), hubTime);
  client += 12_345;
  assert.equal(store.hubNow(), hubTime + 12_345);
  store.setHubNow('not a time');
  assert.equal(store.hubNow(), hubTime + 12_345);
});

test('a loaded snapshot that carries now moves the hub clock', async () => {
  const client = Date.parse('2026-11-02T10:05:00.000Z');
  const store = createStore({ api: {}, now: () => client });
  const resource = store.resource('inbox', async () => ({ now: '2026-11-02T10:00:00.000Z' }));
  await resource.reload();
  assert.equal(store.hubNow(), Date.parse('2026-11-02T10:00:00.000Z'));
});

test('tagsFor operator_view mirrors opapi.Tags', () => {
  for (const [data, want] of [
    [{ reason: 'read', thread_id: 'thr_x' }, ['inbox', 'threads', 'peers', 'thread:thr_x']],
    [{ reason: 'presence', thread_id: null }, ['inbox', 'threads', 'peers']],
    [{ reason: 'subscription', thread_id: null }, ['inbox', 'threads', 'peers', 'subs']],
    [{ reason: 'sent', thread_id: '' }, ['inbox', 'threads', 'peers']],
    [{ reason: 7, thread_id: 'thr_x' }, []],
    [{ reason: null, thread_id: null }, []],
    [{ reason: null, Reason: 'read', thread_id: null }, []],
    [{ Reason: 'read', thread_id: null }, []],
    [{ reason: 'read', THREAD_ID: null }, []],
    [{ thread_id: null }, []],
    [{ reason: 'read' }, []],
    [{ reason: 'read', thread_id: 7 }, []],
    ['x', []],
  ]) assert.deepEqual(tagsFor({ type: 'operator_view', data }), want, JSON.stringify(data));
});

test('set replaces a loaded value, clears its error and notifies', async () => {
  const store = createStore({ api: {} });
  let fail = true;
  const res = store.resource('threads', async () => { if (fail) throw new Error('down'); return { n: 1 }; });
  let seen = 0;
  res.subscribe(() => { seen++; });
  await store.settled();
  assert.ok(res.error());
  const before = seen;
  res.set({ n: 2 });
  assert.deepEqual(res.get(), { n: 2 });
  assert.equal(res.error(), null);
  assert.equal(seen, before + 1);
  fail = false;
  await res.reload();
  assert.deepEqual(res.get(), { n: 1 });
});

test('tagsFor(hub_notice) is ["notices"]; malformed data invalidates nothing', () => {
  const notice = {
    notice_id: 'ntc_01JD3Q5H0X2Z4B6D8F0H2K4M6P', kind: 'maintenance', message: 'hello', hub: 'https://hub.example',
    issued_at: '2026-11-05T07:00:00.000Z', expires_at: '2026-11-06T07:00:00.000Z', sig: 'A'.repeat(86),
  };
  const moving = { ...notice, kind: 'moving', new_url: 'https://vecnet.xk.io', at: '2026-11-05T09:00:00.000Z' };
  for (const data of [
    { change: 'posted', notice },
    { change: 'posted', notice: moving },
    { change: 'cleared', notice: { ...notice, cleared_at: '2026-11-05T08:00:00.000Z', cleared_how: 'operator' } },
  ]) assert.deepEqual(tagsFor({ type: 'hub_notice', data }), ['notices'], JSON.stringify(data));
  const bad = [
    undefined, null, [], 'x', {}, { change: 'posted' }, { change: 'posted', notice: null },
    { change: 'posted', notice: {} }, { change: 'unknown', notice }, { change: ['posted'], notice },
    { change: 'posted', notice, extra: 1 }, { change: 'cleared', notice: { notice_id: 'ntc_test' } },
    { change: 'posted', notice: { notice_id: 'ntc_test', kind: 7, message: false } },
    { change: 'posted', notice: { ...notice, kind: 'party' } },
    { change: 'posted', notice: { ...notice, new_url: 'https://vecnet.xk.io' } }, // only moving carries new_url
    { change: 'posted', notice: { ...moving, new_url: undefined } },
    { change: 'posted', notice: { ...notice, new_url: 'javascript:alert(1)', kind: 'moving' } },
    { change: 'posted', notice: { ...notice, at: '2026-11-05' } },
    { change: 'posted', notice: { ...notice, cleared_how: 'whim' } },
    { change: 'posted', notice: { ...notice, extra: 'x' } },
  ];
  for (const field of Object.keys(notice)) {
    const without = { ...notice };
    delete without[field];
    bad.push({ change: 'posted', notice: without }, { change: 'posted', notice: { ...notice, [field]: 7 } });
  }
  for (const data of bad) assert.deepEqual(tagsFor({ type: 'hub_notice', data }), [], JSON.stringify(data));
});

test('the pump passes on a long-poll hub_restarting hint, and null for each plain answer', async () => {
  const h = hub([
    { events: [], next_cursor: 'e1.1' },
    { events: [], next_cursor: 'e1.1', hub_restarting: { retry_after_ms: 5000 } },
    { events: [], next_cursor: 'e1.1', hub_restarting: { retry_after_ms: 'soon' } },
    { events: [], next_cursor: 'e1.1' },
  ]);
  const seen = [];
  const off = h.store.onRestart(ms => seen.push(ms));
  await h.run();
  off();
  assert.deepEqual(seen.slice(0, 4), [null, 5000, null, null]);
});

test('the pump waits about retry_after_ms after a hint and does not grow the backoff while the hub restarts', async () => {
  const unavailable = () => new APIError(503, 'unavailable', 'restarting');
  const h = hub([
    { events: [], next_cursor: 'e1.1' },
    { events: [], next_cursor: 'e1.1', hub_restarting: { retry_after_ms: 5000 } },
    unavailable(), unavailable(), unavailable(),
    { events: [], next_cursor: 'e1.1' },
  ], { random: () => 0 });
  await h.run();
  // 5000 × 0.8 (the jitter's bottom), then the first backoff each time,
  // also at the jitter's bottom (1000 × 0.8: master's retryDelay).
  assert.deepEqual(h.sleeps, [4000, 800, 800, 800]);
  assert.deepEqual(h.calls.slice(1).map(c => c.after), ['e1.1', 'e1.1', 'e1.1', 'e1.1', 'e1.1', 'e1.1']);
});

// ---------- What an event reloads, and how often ----------

const receipt = thread => ({ type: 'receipt', data: { thread_id: thread } });
const reaction = thread => ({ type: 'reaction', data: { thread_id: thread } });
// causesOf mounts a resource that records what each of its loads was told.
function causesOf(h, tag, opts, load = async () => {}) {
  const seen = [];
  h.store.resource(tag, async causes => { seen.push([...(causes || [])].sort().join()); return load(seen.length); }, opts);
  return seen;
}

test('a resource opts out of what cannot change it; the others on its tag still reload', async () => {
  const h = hub([{ events: [receipt('thr_1')], next_cursor: 'e1.1' }, { events: [delivery('thr_1')], next_cursor: 'e1.2' }]);
  const plain = causesOf(h, 'thread:thr_1');
  const history = causesOf(h, 'thread:thr_1', { ignore: ['receipt', 'ack'] });
  await h.run();
  await h.store.settled();
  assert.deepEqual(plain, ['receipt', 'delivery', 'ack']);
  assert.deepEqual(history, ['delivery']);
  // Opting out is about events: a reload the page asks for reaches everything.
  h.store.invalidate('thread:thr_1');
  await h.store.settled();
  assert.deepEqual(history, ['delivery', 'reload']);
});

test('an afterAck resource takes a delivery once, from the reload after its ack', async () => {
  const order = [];
  // The second poll answers once the reload after the first ack has landed.
  const later = async () => { await h.store.settled(); return { events: [receipt('thr_1')], next_cursor: 'e1.2' }; };
  const h = hub([{ events: [receipt('thr_1'), delivery('thr_1')], next_cursor: 'e1.1' }, later], {
    onAck: cursor => { order.push('ack ' + cursor); },
  });
  h.store.resource('thread:thr_1', async () => { order.push('matrix'); }, { afterAck: true });
  h.store.resource('thread:thr_1', async () => { order.push('history'); }, { ignore: ['receipt', 'ack'] });
  await h.run();
  await h.store.settled();
  // The history the delivery is shown in still loads before the ack.
  assert.deepEqual(order, ['history', 'ack e1.1', 'matrix', 'matrix', 'ack e1.2']);
});

test('an afterAck resource does not wait for an ack the hub refuses', async () => {
  let refuse = true;
  const h = hub([{ events: [delivery('thr_1')], next_cursor: 'e1.1' }, { events: [], next_cursor: 'e1.1' }, { events: [delivery('thr_2')], next_cursor: 'e1.2' }], {
    onAck: () => { if (refuse) { refuse = false; throw new APIError(422, 'invalid_value', 'no'); } },
  });
  let loads = 0;
  h.store.resource('thread:thr_1', async () => { loads++; }, { afterAck: true });
  await h.run();
  await h.store.settled();
  // Once for the refusal, once for the ack that covers thr_1 after all.
  assert.equal(loads, 2);
  assert.deepEqual(h.acks, ['e1.2']);
});

// lateLoads runs one delivery into thr_1 and lists, in order, the acks, the
// loads of an afterAck resource and the polls. acks and loads name the errors
// the first few of each get; other is a second resource in the batch.
async function lateLoads({ acks = [], loads = [], other = async () => {} }) {
  const order = [];
  const step = (what, errs) => { const e = errs.shift(); order.push(what + (e ? ' ' + e.status : '')); if (e) throw e; };
  const h = hub([{ events: [delivery('thr_1')], next_cursor: 'e1.1' }, () => { order.push('poll'); return { events: [], next_cursor: 'e1.1' }; }], {
    // The fake sleep takes no time; a real backoff outlasts the load before it.
    onAck: async () => { await h.store.settled(); step('ack', acks); },
  });
  const conns = [];
  h.store.onConn(c => conns.push(c));
  h.store.resource('inbox', other);
  h.store.resource('thread:thr_1', async () => step('load', loads), { afterAck: true });
  await h.run();
  await h.store.settled();
  return { order, conns, sleeps: h.sleeps };
}
const e503 = () => new APIError(503, 'unavailable', 'busy');

// The batch is acked by then and the next poll may park for WAIT seconds, so
// nothing but the pump itself would ask again.
test('a load after the ack that fails is retried before the next poll, and the stream stays live', async () => {
  const { order, conns, sleeps } = await lateLoads({ loads: [e503(), e503()] });
  assert.deepEqual(order, ['ack', 'load 503', 'load 503', 'load', 'poll']);
  assert.deepEqual(sleeps, [1000, 2000]);
  assert.deepEqual(conns, ['live', 'stopped']);
});

test('a load after the ack that the hub refuses does not hold the next poll', async () => {
  const { order, sleeps } = await lateLoads({ loads: [new APIError(404, 'not_found', 'gone')] });
  assert.deepEqual(order.slice(0, 3), ['ack', 'load 404', 'poll']);
  assert.deepEqual(sleeps, []);
});

test('while an ack keeps failing an afterAck resource loads without it, once, and again when it is paid', async () => {
  const { order, sleeps } = await lateLoads({ acks: [e503(), e503(), e503()] });
  assert.deepEqual(order, ['ack 503', 'load', 'ack 503', 'ack 503', 'ack', 'load', 'poll']);
  assert.deepEqual(sleeps, [1000, 2000, 4000]);
});

test('an ack the hub refuses does not leave the load that failed after it unretried', async () => {
  const { order } = await lateLoads({ acks: [new APIError(422, 'invalid_value', 'no')], loads: [e503()] });
  assert.deepEqual(order, ['ack 422', 'load 503', 'load', 'poll']);
});

test('a batch that waits for another snapshot shows its afterAck resource meanwhile', async () => {
  let fails = 3;
  const { order, conns } = await lateLoads({ other: async () => { if (fails-- > 0) throw e503(); } });
  assert.deepEqual(order, ['load', 'ack', 'load', 'poll']);
  assert.deepEqual(conns, ['live', 'stopped']);
});

// A loader may ask for a resource that ignored the event, as the thread's
// matrix does for its history. Nothing else would retry that load.
test('a load that another resource asked for is retried with the batch, before its ack or the next poll', async () => {
  const refused = new APIError(422, 'invalid_value', 'no');
  for (const [ev, want, no] of [
    [receipt('thr_1'), ['matrix', 'history 503', 'history', 'ack', 'poll']],
    [delivery('thr_1'), ['history', 'ack', 'matrix', 'history 503', 'history', 'poll']],
    [delivery('thr_1'), ['history', 'ack', 'matrix', 'history 503', 'history', 'poll'], refused],
  ]) {
    const order = [];
    let bad = 0;
    const h = hub([{ events: [ev], next_cursor: 'e1.1' }, () => { order.push('poll'); return { events: [], next_cursor: 'e1.1' }; }], { onAck: () => { order.push('ack'); if (no) throw no; } });
    const history = h.store.resource('thread:thr_1', async () => { if (bad-- > 0) { order.push('history 503'); throw e503(); } order.push('history'); }, { ignore: ['receipt', 'ack'] });
    h.store.resource('thread:thr_1', async () => { order.push('matrix'); bad = 1; history.reload('delivery'); }, { afterAck: true });
    await h.run();
    await h.store.settled();
    assert.deepEqual(order.slice(0, want.length), want, ev.type + (no ? ', ack refused' : ''));
  }
});

test('a load is told everything since the last good one, failures and outages included', async () => {
  const h = hub([
    { events: [reaction('thr_1')], next_cursor: 'e1.1' },
    { events: [delivery('thr_1')], next_cursor: 'e1.2' },
    new APIError(503, 'unavailable', 'restarting'),
    { events: [], next_cursor: 'e1.2' },
    { events: [delivery('thr_1')], next_cursor: 'e1.3' },
    { events: [delivery('thr_1')], next_cursor: 'e1.4' },
    new APIError(409, 'cursor_purged', 'purged', { oldest_cursor: 'e2.1' }),
  ]);
  // A 404 does not hold the ack, so the next batch arrives with it unmended.
  const seen = causesOf(h, 'thread:thr_1', { ignore: ['ack'] }, n => { if (n === 1) throw new APIError(404, 'not_found', 'gone'); });
  await h.run();
  await h.store.settled();
  assert.deepEqual(seen, [
    'reaction',
    'delivery,reaction,reload', // the next answered poll also retries what failed
    'delivery,reconnect', // the outage itself reloaded nothing
    'delivery',
    'reload',
  ]);
});

test('after receipts alone the next poll waits, so a burst shares a reload; other batches have no gap', async () => {
  const gaps = [];
  for (const events of [[receipt('thr_1')], [receipt('thr_1'), receipt('thr_1')], [receipt('thr_1'), delivery('thr_1')], [reaction('thr_1')]]) {
    const h = hub([{ events, next_cursor: 'e1.1' }, { events: [], next_cursor: 'e1.1' }]);
    const at = [];
    const { events: poll, ack } = h.api;
    h.api.events = args => { at.push('poll ' + h.sleeps.length); return poll(args); };
    h.api.ack = c => { at.push('ack ' + h.sleeps.length); return ack(c); };
    await h.run();
    gaps.push([h.sleeps.join(), at.slice(0, 3).join()]);
  }
  // The gap comes after the reload and the ack, before the next poll: whatever
  // arrives meanwhile is one batch.
  assert.deepEqual(gaps, [
    ['250', 'poll 0,ack 0,poll 1'], ['250', 'poll 0,ack 0,poll 1'],
    ['', 'poll 0,ack 0,poll 0'], ['', 'poll 0,ack 0,poll 0'],
  ]);
});

// ---------- Immediate empty long-poll replies ----------

test('an empty wait poll that answers in under a second pauses before the next, growing to a few seconds while staying live', async () => {
  const quiet = { events: [], next_cursor: 'e1.1' };
  const h = hub(Array(7).fill(quiet), { hold: () => 5 });
  const conns = [];
  h.store.onConn(state => conns.push(state));
  await h.run();
  // First poll has wait=0 (no pause); the six wait=25 fast-empty polls grow and cap.
  assert.deepEqual(h.calls[0], { wait: 0 });
  assert.ok(h.calls.slice(1).every(c => c.wait === 25 && c.after === 'e1.1'));
  assert.deepEqual(h.sleeps, [500, 1000, 2000, 4000, 4000, 4000]);
  assert.deepEqual(conns, ['live', 'stopped']);
});

test('the empty-poll pause resets to none after events or a poll that took at least a second', async () => {
  const quiet = { events: [], next_cursor: 'e1.1' };
  const afterMs = ms => (_, advance) => { advance(ms); return quiet; };

  // Events clear the pause immediately and start the ramp over on later fast-empty polls.
  const ev = hub([
    afterMs(5), afterMs(5), afterMs(5), afterMs(5),
    (_, advance) => { advance(5); return { events: [delivery('thr_1')], next_cursor: 'e1.2' }; },
    afterMs(5), afterMs(5),
  ], { hold: () => 0 });
  await ev.run();
  assert.deepEqual(ev.acks, ['e1.2']);
  assert.deepEqual(ev.sleeps, [500, 1000, 2000, 500, 1000]);

  // A wait poll that took >= 1000 ms clears the pause too; 999 ms still counts as fast.
  const slow = hub([
    afterMs(5), // wait=0
    afterMs(999), afterMs(5), afterMs(5),
    afterMs(1000), // took its time: no pause, resets
    afterMs(5), afterMs(5),
  ], { hold: () => 0 });
  await slow.run();
  assert.deepEqual(slow.sleeps, [500, 1000, 2000, 500, 1000]);

  // A wall clock stepped backwards during a held poll does not trigger a false pause.
  const back = hub([afterMs(5), afterMs(-5000), afterMs(25000)], { hold: () => 0 });
  await back.run();
  assert.deepEqual(back.sleeps, []);
});

test('wait=0 polls and a normal hub never pause on empty replies or fast events', async () => {
  const quiet = { events: [], next_cursor: 'e1.1' };
  const h = hub([
    quiet, // wait=0, 0 ms
    (_, advance) => { advance(25000); return quiet; }, // normal held empty poll
    (_, advance) => { advance(5); return { events: [delivery('thr_1')], next_cursor: 'e1.2' }; }, // fast event
    new APIError(503, 'unavailable', 'restarting'),
    quiet, // wait=0 after outage, 0 ms
    (_, advance) => { advance(25000); return quiet; }, // normal held empty poll
  ], { hold: () => 0 });
  await h.run();
  assert.deepEqual(h.acks, ['e1.2']);
  // Only the single outage backoff sleep; zero extra pauses.
  assert.deepEqual(h.sleeps, [1000]);
});

test('an announced restart during fast-empty replies keeps the restart wait and resets the pause', async () => {
  const quiet = { events: [], next_cursor: 'e1.1' };
  const h = hub([
    quiet, // wait=0
    quiet, // wait=25 fast empty -> 500
    quiet, // wait=25 fast empty -> 1000
    { events: [], next_cursor: 'e1.1', hub_restarting: { retry_after_ms: 5000 } }, // hint -> 5000
    quiet, // wait=0 after hint
    quiet, // wait=25 fast empty -> starts back at 500
  ], { hold: () => 5 });
  await h.run();
  assert.deepEqual(h.sleeps, [500, 1000, 5000, 500]);
});

test('hiding the tab or aborting during an empty-poll pause wakes at once and leaves no listeners', { timeout: 5000 }, async t => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
  const controller = new AbortController(), tab = fakeTab(false);
  t.after(() => controller.abort());
  const polls = [], conns = [];
  const store = createStore({
    tab, random: () => 0.5,
    api: {
      async events({ signal, ...query }) {
        polls.push(query);
        if (polls.length > 50) { controller.abort(); return null; }
        return { events: [], next_cursor: 'e1.1' };
      },
    },
  });
  store.onConn(state => conns.push(state));
  const pass = async ms => { t.mock.timers.tick(ms); for (let i = 0; i < 20; i++) await turn(); };
  const running = store.pump(controller.signal);

  // wait=0 returns immediately, then wait=25 returns immediately and parks in a 500 ms pause.
  await pass(0);
  assert.deepEqual(polls, [{ wait: 0 }, { after: 'e1.1', wait: 25 }]);
  assert.deepEqual(conns, ['live']);

  await pass(499);
  assert.equal(polls.length, 2, 'still paused before 500 ms');
  await pass(1);
  assert.equal(polls.length, 3, 'resumes at 500 ms');
  assert.deepEqual(conns, ['live']);

  // Now parked in the 1000 ms pause: hiding the tab switches to the 45 s hidden cadence at once.
  tab.set(true);
  await pass(0);
  await pass(44999);
  assert.equal(polls.length, 3);
  await pass(1);
  assert.deepEqual(polls.slice(3), [{ after: 'e1.1', wait: 0 }]);

  // Showing the tab polls again immediately, enters the next pause, and abort stops cleanly.
  tab.set(false);
  await pass(0);
  assert.equal(polls.length, 5);
  assert.deepEqual(polls[4], { after: 'e1.1', wait: 25 });
  assert.deepEqual(conns, ['live']);

  // The time as a hidden tab ends the ramp: this pause is the first one again.
  await pass(499);
  assert.equal(polls.length, 5);
  await pass(1);
  assert.equal(polls.length, 6);

  controller.abort();
  await running;
  assert.equal(store.conn(), 'stopped');
  assert.equal(tab.watchers(), 0);
});
