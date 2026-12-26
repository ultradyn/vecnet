import test from 'node:test';
import assert from 'node:assert/strict';
import { createActivity } from '../static/activity.js';
import { connectionState, createOutage } from '../static/connection-model.js';
import { createStore } from '../static/store.js';
import { fakeTab } from './tab-fixture.mjs';

const turn = () => new Promise(resolve => setImmediate(resolve));
const refused = () => Object.assign(new Error('refused'), { status: 0 });
const HINT = 5000;

// A page's two streams against a hub that stops and comes back, on a mocked
// clock. The hub holds a poll that waits for its 25 s, as the real one does.
function page(t, random = () => 0.5, tab = fakeTab()) {
  t.mock.timers.enable({ apis: ['setTimeout', 'setInterval', 'Date'] });
  const stop = new AbortController(), held = new Set(), encode = text => new TextEncoder().encode(text);
  const w = { up: true, only: '', ends: '', status: 0, asked: [], cutsHeld: false, life: 0 };
  const hold = cut => { held.add(cut); if (w.life) setTimeout(() => { if (held.has(cut)) cut(0); }, w.life); };
  const ask = what => {
    w.asked.push({ at: Date.now(), what });
    if (w.ends && what.startsWith(w.ends)) throw Object.assign(new Error('ended'), { status: w.status });
    if (!w.up || (w.only && !what.startsWith(w.only))) throw refused();
  };
  const api = {
    async events({ signal, wait }) {
      try { ask('events ' + wait); } catch (e) { if (e.status === 204) return null; throw e; }
      const page = { events: [], next_cursor: 'e1.1' };
      if (!wait) return page;
      if (w.cutsHeld) throw refused();
      return new Promise((resolve, reject) => {
        const timer = setTimeout(() => end(() => resolve(page)), wait * 1000);
        const end = how => { clearTimeout(timer); held.delete(cut); how(); };
        const cut = ms => end(() => (ms ? resolve({ ...page, hub_restarting: { retry_after_ms: ms } }) : reject(refused())));
        hold(cut);
        signal.addEventListener('abort', () => cut(0), { once: true });
      });
    },
    async activity() {
      ask('activity');
      return new Response(new ReadableStream({
        start(c) {
          c.enqueue(encode('event: ready\ndata: {}\n\n'));
          if (w.cutsHeld) { c.close(); return; }
          const beat = setInterval(() => c.enqueue(encode(': hb\n\n')), 15000);
          hold(function cut(ms) {
            clearInterval(beat);
            held.delete(cut);
            if (ms) c.enqueue(encode(`event: hub_restarting\ndata: {"retry_after_ms":${ms}}\n\n`)); else c.error(refused());
          });
        },
      }));
    },
  };
  const outage = createOutage(() => Date.now()); // the mocked clock
  const store = createStore({ api, random, tab, outage }), feed = createActivity({ api, random, tab, outage, signal: stop.signal });
  const running = [store.pump(stop.signal), feed.start()];
  Object.assign(w, {
    state: () => connectionState(store.conn(), feed.conn()),
    async pass(ms) {
      for (let left = ms; left > 0; left -= 50) { t.mock.timers.tick(Math.min(50, left)); for (let i = 0; i < 12; i++) await turn(); }
    },
    async go(ms) { w.up = false; w.asked = []; w.since = Date.now(); for (const cut of [...held]) cut(ms); await w.pass(1); },
    // The time from the hub's return until the page says live.
    async back() {
      w.away = w.asked.length;
      w.up = true;
      const at = Date.now();
      while (w.state() !== 'live' && Date.now() - at < 60000) await w.pass(50);
      return Date.now() - at;
    },
    async close() { stop.abort(); for (const cut of [...held]) cut(0); await Promise.all(running); t.mock.timers.reset(); },
  });
  return w;
}

// The requests of two streams that each double their wait from 1 s to 30 s.
function doubling(ms) {
  let n = 0;
  for (let at = 1000, wait = 1000; at <= ms; n++) { wait = Math.min(wait * 2, 30000); at += wait; }
  return 2 * n;
}

for (const announced of [false, true]) {
  const how = announced ? 'an announced restart' : 'a stop without a word';
  test(`the page is live within 2 s after the hub answers again: ${how}`, { timeout: 20000 }, async t => {
    for (const random of [() => 0, () => 0.5, () => 1]) {
      // The hub asks for 5 s before the first try; without a word the first tries start at once.
      for (const away of announced ? [6000, 8000, 20000, 34000, 42000, 50000] : [100, 1000, 2500, 5000, 7000]) {
        const w = page(t, random);
        await w.pass(1000);
        assert.equal(w.state(), 'live');
        await w.go(announced ? HINT : 0);
        await w.pass(away);
        assert.notEqual(w.state(), 'live');
        const took = await w.back();
        assert.ok(took <= 2000, `away ${away} ms, random ${random()}: live after ${took} ms`);
        await w.pass(3000);
        assert.equal(w.state(), 'live');
        await w.close();
      }
    }
  });
}

test('a short stop soon after an outage does not keep the page from live', { timeout: 20000 }, async t => {
  for (const random of [() => 0, () => 0.5, () => 1]) {
    for (const [first, up, second] of [[8000, 3000, 1000], [20000, 3000, 1000], [3000, 4000, 5000], [8000, 1500, 1000], [8000, 500, 1000]]) {
      const w = page(t, random);
      await w.pass(1000);
      await w.go(0);
      await w.pass(first);
      await w.back();
      await w.pass(up);
      assert.equal(w.state(), 'live');
      await w.go(0);
      await w.pass(second);
      assert.equal(w.state(), 'reconnecting');
      // A hub that lasted under a second may still hang up on everyone, so its
      // next stop goes on with the tries of the one before.
      const took = await w.back(), most = up < 1000 ? 4000 : 2000;
      assert.ok(took <= most, `away ${first} ms, live ${up} ms, away ${second} ms, random ${random()}: live after ${took} ms`);
      await w.close();
    }
  }
});

test('stops with a few calm seconds between them do not add up', { timeout: 30000 }, async t => {
  for (const random of [() => 0, () => 0.5, () => 1]) {
    const w = page(t, random);
    await w.pass(1000);
    for (let round = 1; round <= 4; round++) {
      for (const [away, most, calm] of [[20000, 10000, 3000], [1000, 2000, 7000]]) {
        await w.go(0);
        await w.pass(away);
        const took = await w.back();
        assert.ok(took <= most, `round ${round}, away ${away} ms, random ${random()}: live after ${took} ms`);
        await w.pass(calm);
      }
    }
    await w.close();
  }
});

test('a tab that is hidden while the hub is away asks no more often than its pump alone', { timeout: 30000 }, async t => {
  const tab = fakeTab(), w = page(t, undefined, tab);
  await w.pass(1000);
  await w.go(0);
  await w.pass(3500);
  tab.set(true);
  w.asked = [];
  await w.pass(900000);
  // A hidden pump waits 45 s before each try, and after it as long as its failures ask for.
  let most = 0;
  for (let at = 45000, wait = 4000; at <= 900000; most++) { at += wait + 45000; wait = Math.min(wait * 2, 30000); }
  assert.ok(w.asked.every(a => a.what.startsWith('events')), 'the feed stays closed');
  assert.ok(w.asked.length > 5 && w.asked.length <= most, `${w.asked.length} requests, ${most} before`);
  // Shown again, both ask at once and go on with long waits.
  tab.set(false);
  w.asked = [];
  await w.pass(60000);
  assert.ok(w.asked.length > 2 && w.asked.length <= 10, `${w.asked.length} requests in the first minute in view`);
  await w.back();
  assert.equal(w.state(), 'live');
  await w.close();
});

test('a tab that is left for a moment while the hub is away goes on asking', { timeout: 30000 }, async t => {
  for (const random of [() => 0, () => 0.5, () => 1]) {
    for (const [times, away] of [[1, 3000], [5, 5000]]) {
      const tab = fakeTab(), w = page(t, random, tab);
      await w.pass(1000);
      await w.go(0);
      await w.pass(60000);
      for (let i = 0; i < times; i++) {
        if (i) await w.pass(away);
        tab.set(true);
        await w.pass(away);
        tab.set(false);
      }
      w.asked = [];
      await w.pass(90000);
      // 15 s and a fifth is the longest wait between two tries, 50 ms a step of the clock.
      const gaps = w.asked.slice(1).map((a, i) => a.at - w.asked[i].at), most = Math.max(...gaps);
      assert.ok(gaps.length > 4 && most <= 18050, `left ${times} times, random ${random()}: no request for ${most} ms`);
      await w.close();
    }
  }
});

test('a stop soon after an announced restart, without a notice of its own, is tried as any other', { timeout: 20000 }, async t => {
  const w = page(t);
  await w.pass(1000);
  await w.go(HINT);
  await w.pass(8000);
  await w.back();
  await w.pass(3000);
  await w.go(0);
  await w.pass(60000);
  assert.ok(w.asked.length > 8 && w.asked.length <= doubling(60000), `${w.asked.length} requests in a minute, ${doubling(60000)} before`);
  await w.close();
});

test('a tab that is left again and again after a restart notice asks no more often than before', { timeout: 20000 }, async t => {
  const tab = fakeTab(), w = page(t, undefined, tab);
  await w.pass(1000);
  await w.go(HINT);
  await w.pass(3000);
  for (let i = 0; i < 5; i++) { await w.pass(5000); tab.set(true); await w.pass(5000); tab.set(false); }
  await w.pass(67000);
  // Two streams with waits of their own asked 33 times on average in these two minutes.
  assert.ok(w.asked.length > 20 && w.asked.length <= 33, `${w.asked.length} requests in two minutes`);
  await w.close();
});

test('a tab that is shown long after an announced restart does not make up for its tries', { timeout: 30000 }, async t => {
  for (const heard of [2000, 8000]) {
    const tab = fakeTab(), w = page(t, undefined, tab);
    await w.pass(1000);
    await w.go(HINT);
    await w.pass(heard);
    tab.set(true);
    await w.pass(120000);
    w.asked = [];
    tab.set(false);
    await w.pass(60000);
    assert.ok(w.asked.length > 2 && w.asked.length <= 11, `hidden after ${heard} ms: ${w.asked.length} requests in the first minute in view`);
    await w.close();
  }
});

test('a tab that is left for a moment after a restart notice does not go on with the longest waits', { timeout: 30000 }, async t => {
  for (const random of [() => 0, () => 0.5, () => 1]) {
    const tab = fakeTab(), w = page(t, random, tab);
    await w.pass(1000);
    await w.go(HINT);
    await w.pass(37000);
    tab.set(true);
    await w.pass(3000);
    tab.set(false);
    await w.pass(500);
    const took = await w.back();
    assert.ok(took <= 8000, `random ${random()}: live ${took} ms after the hub is back`);
    await w.close();
  }
});

test('a long restart notice holds after the tab was left for a moment, until the hub answers', () => {
  let at = 1e12;
  const pair = () => { const outage = createOutage(() => at); return [outage, outage.stream(() => 0.5), outage.stream(() => 0.5)]; };
  // Only the poll hears it, and waits it out; the feed pauses while the tab is hidden.
  const [, pump, feed] = pair();
  assert.equal(pump.hint(60000), 60000);
  feed.lost();
  feed.pause();
  at += 3000;
  assert.equal(feed.lost(), 58000);
  // A hub that is back before the time that it gave has nothing left to wait for.
  const [outage, poll, other] = pair();
  poll.hint(60000);
  other.lost();
  outage.or().onChange(() => {});
  at += 10000;
  poll.up(true);
  at += 500;
  poll.lost();
  other.pause();
  const wait = other.lost();
  assert.ok(wait <= 3000, `the notice is over: ${wait} ms`);
});

test('a stream that has ended for good leaves the other one its own long waits', { timeout: 30000 }, async t => {
  for (const ends of ['activity', 'events']) {
    for (const status of [403, 204]) {
      const w = page(t);
      await w.pass(1000);
      await w.go(0);
      await w.pass(5000);
      Object.assign(w, { ends, status });
      await w.pass(60000);
      assert.equal(w.state(), 'stopped');
      w.asked = [];
      await w.pass(600000);
      assert.ok(w.asked.every(a => !a.what.startsWith(ends)), `${ends} asked again after a ${status}`);
      assert.ok(w.asked.length > 15 && w.asked.length <= 21, `${ends} ended with ${status}: ${w.asked.length} requests in ten minutes`);
      await w.close();
    }
  }
});

test('a stream that the other one leaves alone goes on with its own long wait, until the hub answers', () => {
  let at = 1e12;
  const outage = createOutage(() => at), [pump, feed] = [outage.stream(() => 0.5), outage.stream(() => 0.5)];
  for (let i = 0; i < 6; i++) { feed.lost(); at += pump.lost(); }
  feed.pause();
  assert.equal(pump.lost(), 30000);
  assert.ok(feed.down(), 'a paused stream has no hub yet');
  // The feed is back while the pump's own request still runs, and fails.
  feed.lost();
  feed.up(true);
  assert.equal(pump.lost(), 1000);
});

test('the page asks an absent hub no more often than two streams that double their waits', { timeout: 20000 }, async t => {
  const w = page(t);
  await w.pass(1000);
  await w.go(0);
  for (let at = 500; at <= 300000; at += 500) {
    await w.pass(500);
    assert.ok(w.asked.length <= doubling(at), `${w.asked.length} requests in ${at} ms, ${doubling(at)} before`);
  }
  assert.ok(w.asked.length > 10, 'it keeps trying');
  await w.close();
});

// Tries of an absent hub by each mark, on average over many outages: by a page,
// and by two streams that each double their wait from 1 s to 30 s, one of them
// only once the 30 s after a hint are over.
test('on average the page tries an absent hub no more often than before', () => {
  let seed = 1;
  const random = () => { seed = (seed * 48271) % 2147483647; return seed / 2147483647; };
  const jitter = ms => Math.round(ms * (0.8 + 0.4 * random()));
  const RUNS = 4000, marks = [3, 8, 20, 34, 40, 50, 60, 90, 120, 200].map(s => s * 1000);
  const count = (tries, sum) => { for (const at of tries) marks.forEach((m, k) => { if (at <= m) sum[k]++; }); };
  const end = marks[marks.length - 1];
  for (const hint of [0, HINT, 60000]) {
    const page = marks.map(() => 0), before = marks.map(() => 0);
    for (let run = 0; run < RUNS; run++) {
      let at = 0;
      const outage = createOutage(() => at), lines = [outage.stream(random), outage.stream(random)], tries = [];
      const due = lines.map(line => (hint ? line.hint(hint) : line.lost()));
      for (;;) {
        const k = due[0] <= due[1] ? 0 : 1;
        at = due[k];
        if (at > end) break;
        tries.push(at);
        due[k] = at + lines[k].lost();
      }
      count(tries, page);
      for (const quiet of [0, hint && hint + 30000]) {
        const own = [];
        for (let t = jitter(hint || 1000), wait = hint ? 1000 : 2000; t <= end;) {
          own.push(t);
          t += Math.min(30000, jitter(wait));
          wait = t < quiet ? 1000 : Math.min(wait * 2, 30000);
        }
        count(own, before);
      }
    }
    marks.forEach((m, k) => assert.ok(page[k] <= before[k], `hint ${hint}, ${m / 1000} s: ${page[k] / RUNS} tries, ${before[k] / RUNS} before`));
  }
});

test('a stream whose route alone stays away keeps trying it, less and less often', { timeout: 20000 }, async t => {
  for (const [only, other] of [['events', 'activity'], ['activity', 'events']]) {
    const w = page(t);
    await w.pass(1000);
    await w.go(0);
    await w.pass(5000);
    Object.assign(w, { up: true, only, asked: [] });
    await w.pass(120000);
    const tries = w.asked.filter(a => a.what.startsWith(other)).length;
    assert.ok(tries >= 5 && tries <= 9, `${other}: ${tries} tries in two minutes`);
    assert.equal(w.state(), 'reconnecting');
    w.only = '';
    await w.pass(36000);
    assert.equal(w.state(), 'live');
    await w.close();
  }
});

test('a stream that missed the restart notice waits as the notice says too', () => {
  let at = 1e12;
  const outage = createOutage(() => at), [a, b] = [outage.stream(() => 0.5), outage.stream(() => 0.5)];
  assert.equal(a.hint(HINT), 5000);
  assert.equal(b.lost(), 6600);
  at += 5000;
  assert.equal(a.lost(), 3200);
  // The longest notice that the hub gives, at the end of its random part.
  for (const random of [() => 0, () => 0.5, () => 1]) {
    const outage = createOutage(() => at), [a, b] = [outage.stream(random), outage.stream(random)];
    const heard = a.hint(60000), missed = b.lost();
    assert.ok(missed > heard && missed <= heard + 2000, `heard ${heard} ms, missed ${missed} ms`);
  }
});

test('a wall clock that is set back or forward does not move the tries', t => {
  t.mock.method(performance, 'now', () => 5000);
  for (const by of [-3600000, -60000, -30000, 3600000]) {
    let wall = 1e12;
    const clock = t.mock.method(Date, 'now', () => wall);
    const outage = createOutage(), [a, b] = [outage.stream(() => 0.5), outage.stream(() => 0.5)];
    assert.deepEqual([a.lost(), b.lost()], [1000, 2600]);
    wall += by;
    assert.equal(a.lost(), 4200, `set by ${by} ms`); // 1 s and twice 1.6 s
    clock.mock.restore();
  }
});

test('a restart notice from long ago does not quicken the tries', () => {
  // The poll of a hidden tab hears the notice alone; the tab is shown two minutes later.
  let at = 1e12;
  const outage = createOutage(() => at), [pump, feed] = [outage.stream(() => 0.5), outage.stream(() => 0.5)];
  feed.pause();
  pump.hint(HINT);
  at += 120000;
  feed.lost();
  pump.lost();
  for (let i = 0; i < 20; i++) at += Math.max(feed.lost(), pump.lost()) / 2;
  assert.ok(at - 1e12 - 120000 > 100000, `20 rounds of tries in ${at - 1e12 - 120000} ms`);
});

test('an answer that a busy stream gets while the hub stops does not cut the announced wait short', () => {
  const outage = createOutage(() => 1e12), [a, b] = [outage.stream(() => 0.5), outage.stream(() => 0.5)];
  let woke = 0;
  a.hint(HINT);
  outage.or().onChange(() => { woke++; });
  b.up(true);
  assert.equal(woke, 0);
  b.lost();
  b.up(false);
  assert.equal(woke, 1);
});

test('a hub that answers and hangs up at once is not asked in a loop', { timeout: 20000 }, async t => {
  const w = page(t);
  await w.pass(1000);
  w.cutsHeld = true;
  await w.go(0);
  await w.pass(3000);
  w.up = true;
  await w.pass(1000);
  const from = w.asked.length;
  await w.pass(60000);
  // The activity feed has always asked such a hub once a second.
  assert.ok(w.asked.length - from <= 80, `${w.asked.length - from} requests in a minute`);
  w.cutsHeld = false;
  await w.pass(31000);
  assert.equal(w.state(), 'live');
  await w.close();
});

test('a hub that cuts every stream after a few seconds is asked less and less', { timeout: 30000 }, async t => {
  for (const life of [1500, 3000]) {
    const w = page(t);
    await w.pass(1000);
    w.life = life;
    await w.go(0);
    w.up = true;
    await w.pass(60000);
    w.asked = [];
    await w.pass(60000);
    assert.ok(w.asked.length <= 12, `cut after ${life} ms: ${w.asked.length} requests in the second minute`);
    // Once the hub has been calm for a while, a stop is an outage like any other.
    w.life = 0;
    await w.pass(90000);
    assert.equal(w.state(), 'live');
    await w.go(0);
    await w.pass(1000);
    const took = await w.back();
    assert.ok(took <= 2000, `live after ${took} ms`);
    await w.close();
  }
});

test('the waits of the page keep their random part', { timeout: 20000 }, async t => {
  const first = [];
  for (const random of [() => 0, () => 0.25, () => 0.75, () => 1]) {
    const w = page(t, random);
    await w.pass(1000);
    await w.go(0);
    await w.pass(8000);
    first.push(w.asked.slice(0, 3).map(a => a.at - w.since));
    await w.close();
  }
  for (let k = 0; k < 3; k++) assert.equal(new Set(first.map(row => row[k])).size, 4, `try ${k + 1}: ${first.map(row => row[k])}`);
});

test('a notice that a stream has answered since does not hold it back after the tab was left', () => {
  let at = 1e12;
  const outage = createOutage(() => at), [pump, feed] = [outage.stream(() => 0.5), outage.stream(() => 0.5)];
  // Both are back after a stop, and the feed's answer woke the poll.
  pump.lost(); feed.lost();
  const off = outage.or().onChange(() => {});
  at += 3000; feed.up(true); off(); pump.up(false);
  // Within a second the hub stops again, and the poll alone hears for how long.
  at += 800; pump.hint(60000); feed.lost();
  feed.pause(); at += 3000;
  feed.up(true); at += 20000;
  assert.equal(feed.lost(), 1000);
});

test('a stream that is left alone during the even pace goes on with its own long wait', () => {
  let at = 1e12;
  const outage = createOutage(() => at), [pump, feed] = [outage.stream(() => 0.5), outage.stream(() => 0.5)];
  pump.hint(5000); feed.hint(5000);
  at += 5000;
  while (at < 1e12 + 45000) at += Math.min(pump.lost(), feed.lost());
  feed.pause();
  assert.equal(pump.lost(), 30000);
});

test('a tab switch long after a restart hint does not start the short waits again', () => {
  let at = 1e12;
  const outage = createOutage(() => at), [pump, feed] = [outage.stream(() => 0.5), outage.stream(() => 0.5)];
  pump.hint(5000); feed.hint(5000);
  // The tab is hidden before the even pace has used up its tries.
  at += 5000; pump.lost(); feed.lost();
  at += 300000; feed.pause(); at += 3000;
  pump.lost();
  assert.ok(feed.lost() >= 6000);
});
