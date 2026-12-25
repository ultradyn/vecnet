import test, { afterEach } from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import { once } from 'node:events';
import { createApi, APIError } from '../static/api.js';
import { THUMB_MAX, createThumbCache } from '../static/thumbs-model.js';

const MiB = 1 << 20;
const sha = c => c.repeat(64);
const att = (c, extra = {}) => ({ sha256: sha(c), size: 1234, media_type: 'image/png', name: c + '.png', ...extra });

// fakeApi: every blob(sha) call parks until the test settles it, or it is aborted.
function fakeApi() {
  const calls = [], waiting = new Map();
  return {
    calls,
    blob(s, id, { signal, heard, max }) {
      calls.push(s);
      return new Promise((resolve, reject) => {
        waiting.set(s, { resolve, reject, heard, max });
        signal.addEventListener('abort', () => reject(lost(0)));
      });
    },
    settle(s, blob) { waiting.get(s).resolve(blob); },
    fail(s, err) { waiting.get(s).reject(err); },
    // bytes is a piece of s that came.
    bytes(s) { waiting.get(s).heard(); },
    max: s => waiting.get(s).max,
  };
}

function fakeURL() {
  let n = 0;
  const created = [], revoked = [];
  return {
    created, revoked,
    createObjectURL(blob) { const u = 'blob:fake/' + ++n; created.push({ url: u, type: blob.type, size: blob.size }); return u; },
    revokeObjectURL(u) { revoked.push(u); },
  };
}

const tick = () => new Promise(resolve => setTimeout(resolve, 0));

// lost is a fetch that never got its answer; the hub may give it later.
const lost = status => Object.assign(new Error('try again'), { status, code: status ? 'unavailable' : 'network' });
const settle = async () => { for (let i = 0; i < 5; i++) await new Promise(resolve => setImmediate(resolve)); };

const small = () => new Blob(['small'], { type: 'image/png' });
// A cache with a fetch under way has a timer, which would keep the run alive.
const made = [];
afterEach(() => { for (const c of made.splice(0)) c.release(); });
function setup(rasterize, shrink = async () => small()) {
  const api = fakeApi(), URL = fakeURL(), shrunk = [];
  let ready = 0;
  const cache = createThumbCache({ api, URL, rasterize, shrink: blob => { shrunk.push(blob); return shrink(blob); }, onReady: () => { ready++; } });
  made.push(cache);
  // ask is one picture that came near the view, and what the cache then says of it.
  const ask = (a, hosted) => { cache.request([[a, hosted]]); return cache.state(a, hosted); };
  return { api, URL, cache, ask, shrunk, ready: () => ready };
}

test('unsupported declared types → not eligible, no fetch', async () => {
  const { api, URL, cache, ask, ready } = setup();
  for (const media_type of ['text/html', 'image/bmp', 'application/octet-stream', '', undefined]) {
    const a = att('a', { media_type });
    assert.equal(cache.eligible(a), false, String(media_type));
    assert.deepEqual(ask(a), { state: 'none', url: null }, String(media_type));
  }
  // The allowlist matches the declared essence: lowercased, before any ';'.
  for (const media_type of ['image/png', 'IMAGE/JPEG', 'image/gif; x=1', ' image/webp ', 'image/svg+xml', 'IMAGE/SVG+XML', 'image/svg+xml; charset=utf-8']) assert.equal(cache.eligible(att('b', { media_type })), true, media_type);
  // No sha256 to fetch by, or a malformed one: not eligible either.
  assert.equal(cache.eligible(att('c', { sha256: undefined })), false);
  assert.equal(cache.eligible(att('c', { sha256: '../../v1/admin' })), false);
  await tick();
  assert.equal(api.calls.length, 0);
  assert.equal(URL.created.length, 0);
  assert.equal(ready(), 0);
  assert.equal(cache.stats.fetches, 0);
});

test('declared png but served text/html → chip', async () => {
  const { api, URL, cache, ask, ready } = setup();
  const a = att('a');
  assert.equal(ask(a).state, 'loading');
  api.settle(sha('a'), new Blob(['<html><script>alert(1)</script></html>'], { type: 'text/html' }));
  await tick();
  assert.deepEqual(cache.state(a), { state: 'chip', url: null });
  assert.equal(URL.created.length, 0, 'an object URL was made for a hostile type');
  assert.equal(ready(), 1);

  // Served as SVG, served over 10 MiB, served untyped, or a failed fetch: chip, and no URL.
  const cases = [
    ['b', new Blob(['<svg xmlns="http://www.w3.org/2000/svg"/>'], { type: 'image/svg+xml' })],
    ['c', { type: 'image/png', size: THUMB_MAX + 1 }],
    ['d', new Blob(['x'], { type: '' })],
    ['e', null],
  ];
  for (const [c, blob] of cases) { assert.equal(ask(att(c)).state, 'loading'); api.settle(sha(c), blob); }
  await settle();
  assert.equal(ask(att('f')).state, 'loading');
  api.fail(sha('f'), Object.assign(new Error('gone'), { status: 410, code: 'blob_purged' }));
  await tick();
  for (const c of ['b', 'c', 'd', 'e', 'f']) assert.deepEqual(cache.state(att(c)), { state: 'chip', url: null }, c);
  assert.equal(URL.created.length, 0);
  assert.equal(ready(), 6);
});

test('declared over 10 MiB → no fetch', async () => {
  const { api, cache, ask } = setup();
  assert.equal(THUMB_MAX, 10 * MiB);
  const big = att('a', { size: 10 * MiB + 1 });
  assert.equal(cache.eligible(big), false);
  assert.deepEqual(ask(big), { state: 'none', url: null });
  // Exactly 10 MiB is still eligible; a missing or negative size is not.
  assert.equal(cache.eligible(att('b', { size: 10 * MiB })), true);
  assert.equal(cache.eligible(att('c', { size: undefined })), false);
  assert.equal(cache.eligible(att('c', { size: -1 })), false);
  await tick();
  assert.deepEqual(api.calls, []);
});

test('origin_url only → no fetch', async () => {
  const { api, cache, ask } = setup();
  // A stored Message carries no blob_url, so an origin_url says the bytes may
  // be reference-only (PROTOCOL §11): no fetch.
  const ref = att('a', { origin_url: 'https://example.com/shot.png' });
  assert.equal(cache.eligible(ref), false);
  assert.deepEqual(ask(ref), { state: 'none', url: null });
  // A hub-set blob_url says the bytes are hosted.
  assert.equal(cache.eligible(att('b', { origin_url: 'https://example.com/shot.png', blob_url: 'https://hub/v1/blobs/' + sha('b') + '?t=x' })), true);
  await tick();
  assert.deepEqual(api.calls, []);
});

test('hosted, from the operator history page: hosted bytes with an origin_url fetch; the hub saying not hosted never fetches', async () => {
  const { api, cache, ask } = setup();
  const origin = { origin_url: 'https://example.com/shot.png' };
  // The page's hosted_blobs says these bytes are on the hub, origin_url or not.
  assert.equal(cache.eligible(att('a', origin), true), true);
  assert.deepEqual(ask(att('a', origin), true), { state: 'loading', url: null });
  // Reference-only (or purged): listed nowhere on a page that has hosted_blobs.
  assert.equal(cache.eligible(att('b', origin), false), false);
  assert.equal(cache.eligible(att('c'), false), false);
  assert.deepEqual(ask(att('c'), false), { state: 'none', url: null });
  // A page without hosted_blobs leaves today's rule.
  assert.equal(cache.eligible(att('d', origin), undefined), false);
  assert.equal(cache.eligible(att('e'), undefined), true);
  // The declared checks still apply to hosted bytes.
  assert.equal(cache.eligible(att('f', { ...origin, media_type: 'text/html' }), true), false);
  await tick();
  assert.deepEqual(api.calls, [sha('a')]);
});

for (const status of [0, 429, 500, 503]) {
  test('a fetch that failed with status ' + status + ' is made again after 10 s, not before', async t => {
    t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
    const { api, URL, cache, ask, ready } = setup();
    ask(att('a'));
    api.fail(sha('a'), lost(status));
    await settle();
    assert.equal(cache.state(att('a')).state, 'retry');
    assert.equal(ready(), 1);
    t.mock.timers.tick(9000);
    for (let i = 0; i < 5; i++) ask(att('a'));
    assert.equal(api.calls.length, 1, 'a draw asked again at once');
    t.mock.timers.tick(1000);
    assert.equal(api.calls.length, 2);
    assert.equal(cache.state(att('a')).state, 'retry', 'the chip stays until the image is there');
    api.settle(sha('a'), new Blob(['png'], { type: 'image/png' }));
    await settle();
    assert.deepEqual(cache.state(att('a')), { state: 'ok', url: URL.created[0].url });
    assert.equal(ready(), 2);
    t.mock.timers.tick(600000);
    assert.equal(api.calls.length, 2);
  });
}

test('an answer that will not change is not asked for again', async t => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
  const { api, cache } = setup(async () => { throw new Error('cannot decode'); });
  const cases = ['a', 'b', 'c', 'd', 'e', 'f'], near = cases.map(c => [att(c, c === 'f' ? { media_type: 'image/svg+xml' } : {})]);
  cache.request(near);
  api.fail(sha('a'), lost(404));
  api.fail(sha('b'), lost(410));
  api.settle(sha('c'), new Blob(['<html>'], { type: 'text/html' }));
  api.settle(sha('d'), { type: 'image/png', size: THUMB_MAX + 1 });
  await settle();
  api.settle(sha('e'), new Blob(['png'], { type: 'image/png' }));
  api.settle(sha('f'), new Blob(['<svg/>'], { type: 'image/svg+xml' }));
  await settle();
  cache.broken(sha('e'));
  t.mock.timers.tick(600000);
  await settle();
  cache.request(near);
  for (const [a] of near) assert.equal(cache.state(a).state, 'chip', a.name);
  assert.equal(api.calls.length, cases.length);
});

test('release stops a fetch that was to be made again', async t => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
  const { api, cache, ask } = setup();
  ask(att('a'));
  api.fail(sha('a'), lost(0));
  await settle();
  cache.release();
  t.mock.timers.tick(600000);
  assert.equal(api.calls.length, 1);
});

test('one fetch per sha256 however often it is asked for', async () => {
  const { api, URL, cache, ask, ready } = setup();
  // Two messages may attach the same bytes under different names.
  for (let i = 0; i < 5; i++) {
    assert.equal(ask(att('a')).state, 'loading');
    assert.equal(ask(att('a', { name: 'copy.png' })).state, 'loading');
  }
  assert.deepEqual(api.calls, [sha('a')]);
  api.settle(sha('a'), new Blob(['png'], { type: 'image/png' }));
  await tick();
  for (let i = 0; i < 5; i++) assert.equal(ask(att('a')).state, 'ok');
  assert.deepEqual(api.calls, [sha('a')], 'a settled sha256 was fetched again');
  assert.equal(URL.created.length, 1);
  assert.equal(cache.stats.fetches, 1);
  assert.equal(ready(), 1);
  // Nor is one that failed for good.
  ask(att('b'));
  api.fail(sha('b'), lost(404));
  await tick();
  ask(att('b'));
  assert.deepEqual(api.calls, [sha('a'), sha('b')]);
});

test('a fetch that settles after two requests ends ok and calls onReady once', async () => {
  const { api, URL, cache, ask, ready } = setup();
  const a = att('a', { media_type: 'image/webp' });
  assert.deepEqual(ask(a), { state: 'loading', url: null });
  assert.deepEqual(ask(a), { state: 'loading', url: null });
  assert.equal(ready(), 0);
  api.settle(sha('a'), new Blob(['webp'], { type: 'image/webp; q=1' }));
  await tick();
  const st = cache.state(a);
  assert.equal(st.state, 'ok');
  assert.equal(st.url, URL.created[0].url);
  assert.equal(URL.created[0].type, 'image/png');
  assert.equal(ready(), 1);
  ask(a);
  await tick();
  assert.equal(ready(), 1, 'onReady fired again without a new fetch');
});

test('release revokes every URL created', async () => {
  const { api, URL, cache, ask, ready } = setup();
  cache.request(['a', 'b', 'c', 'd'].map(c => [att(c)]));
  api.settle(sha('a'), new Blob(['1'], { type: 'image/png' }));
  api.settle(sha('b'), new Blob(['2'], { type: 'image/gif' }));
  api.settle(sha('c'), new Blob(['3'], { type: 'image/jpeg' }));
  await tick();
  assert.equal(URL.created.length, 3);
  // An <img> that fails to decode is marked chip, and its URL goes at once.
  cache.broken(sha('c'));
  assert.deepEqual(cache.state(att('c')), { state: 'chip', url: null });
  assert.deepEqual(URL.revoked, [URL.created[2].url]);

  cache.release();
  assert.deepEqual([...URL.revoked].sort(), URL.created.map(c => c.url).sort(), 'not every URL was revoked exactly once');
  assert.equal(cache.stats.created, 3);
  assert.equal(cache.stats.revoked, 3);
  const readyBefore = ready();
  // A fetch that lands after release makes no URL and wakes nobody.
  api.settle(sha('d'), new Blob(['4'], { type: 'image/png' }));
  await tick();
  assert.equal(URL.created.length, 3);
  assert.equal(ready(), readyBefore);
  // A released cache fetches nothing more.
  assert.deepEqual(ask(att('e')), { state: 'none', url: null });
  assert.equal(api.calls.length, 4);
  cache.release();
  assert.equal(URL.revoked.length, 3, 'a second release revoked again');
});

test('the thumbnail is the small copy, and the viewer gets the bytes as they came', async () => {
  const { api, URL, cache, ask, shrunk } = setup();
  const original = new Blob(['a large original'], { type: 'image/gif' });
  assert.equal(cache.full(sha('a')), null, 'nothing to show yet');
  ask(att('a', { media_type: 'image/gif' }));
  assert.equal(cache.full(sha('a')), null, 'still loading');
  api.settle(sha('a'), original);
  await tick();
  assert.deepEqual(shrunk, [original]);
  const { url } = cache.state(att('a', { media_type: 'image/gif' }));
  assert.deepEqual(URL.created, [{ url, type: 'image/png', size: 5 }]);
  const full = cache.full(sha('a'));
  assert.deepEqual(URL.created[1], { url: full, type: 'image/gif', size: original.size });
  assert.equal(api.calls.length, 1, 'opening it asked the hub again');
  // Closing the viewer lets the original go; the thumbnail stays.
  cache.drop(full);
  cache.drop(full);
  assert.deepEqual(URL.revoked, [full]);
  assert.equal(cache.state(att('a', { media_type: 'image/gif' })).url, url);
  const again = cache.full(sha('a'));
  assert.notEqual(again, full);
  cache.release();
  assert.deepEqual([...URL.revoked].sort(), [full, url, again].sort(), 'a viewer open at release left its URL');
  assert.equal(cache.full(sha('a')), null);
});

test('an image that cannot be decoded or drawn small is a chip, with no URL made', async () => {
  for (const shrink of [async () => { throw new Error('cannot decode'); }, async () => null, async () => new Blob(['x'], { type: 'image/gif' })]) {
    const { api, URL, cache, ask, ready } = setup(undefined, shrink);
    ask(att('a'));
    api.settle(sha('a'), new Blob(['<html>'], { type: 'image/png' }));
    await tick();
    assert.deepEqual(cache.state(att('a')), { state: 'chip', url: null });
    assert.equal(cache.full(sha('a')), null);
    assert.deepEqual(URL.created, []);
    assert.equal(ready(), 1);
  }
});

test('release while the small copy is drawn makes no URL and wakes nobody', async () => {
  let finish;
  const { api, URL, cache, ask, ready } = setup(undefined, () => new Promise(resolve => { finish = resolve; }));
  ask(att('a'));
  api.settle(sha('a'), new Blob(['png'], { type: 'image/png' }));
  await tick();
  cache.release();
  finish(small());
  await tick();
  assert.deepEqual(URL.created, []);
  assert.equal(ready(), 0);
});

const svgAtt = (c, extra = {}) => att(c, { media_type: 'image/svg+xml', name: 'diagram.svg', ...extra });
const svgBlob = () => new Blob(['<svg xmlns="http://www.w3.org/2000/svg"/>'], { type: 'image/svg+xml; charset=utf-8' });

test('SVG declared → eligible and fetched, only rasterized PNG handed out and revoked', async () => {
  const input = svgBlob(), png = new Blob(['png'], { type: 'image/png' });
  const { api, URL, cache, ask, shrunk, ready } = setup(async blob => { assert.equal(blob, input); return png; });
  const a = svgAtt('a');
  assert.equal(cache.eligible(a), true);
  assert.deepEqual(ask(a), { state: 'loading', url: null });
  assert.deepEqual(api.calls, [sha('a')]);
  api.settle(sha('a'), input);
  await tick();
  assert.deepEqual(cache.state(a), { state: 'ok', url: 'blob:fake/1' });
  assert.deepEqual(shrunk, [png], 'the SVG itself reached the thumbnail');
  assert.equal(cache.full(sha('a')), 'blob:fake/2');
  assert.deepEqual(URL.created, [{ url: 'blob:fake/1', type: 'image/png', size: 5 }, { url: 'blob:fake/2', type: 'image/png', size: 3 }]);
  assert.equal(ready(), 1);
  assert.equal(cache.stats.created, 2);
  cache.release();
  assert.deepEqual(URL.revoked, ['blob:fake/1', 'blob:fake/2']);
  assert.equal(cache.stats.revoked, 2);
});

test('SVG over 2 MiB declared → no fetch; exactly the cap is eligible', () => {
  const { api, cache, ask } = setup();
  assert.equal(cache.eligible(svgAtt('a', { size: 2 * MiB })), true);
  assert.deepEqual(ask(svgAtt('b', { size: 2 * MiB + 1 })), { state: 'none', url: null });
  assert.deepEqual(api.calls, []);
});

test('SVG served with a different type, untyped or over cap → chip without rasterizing', async () => {
  const { api, URL, cache, ask } = setup(() => { assert.fail('invalid SVG reached rasterizer'); });
  for (const [c, blob] of [
    ['a', new Blob(['png'], { type: 'image/png' })],
    ['b', new Blob(['html'], { type: 'text/html' })],
    ['c', { type: 'image/svg+xml', size: 2 * MiB + 1 }],
    ['d', new Blob(['svg'])],
  ]) {
    assert.equal(ask(svgAtt(c)).state, 'loading');
    api.settle(sha(c), blob);
  }
  await tick();
  for (const c of ['a', 'b', 'c', 'd']) assert.deepEqual(cache.state(svgAtt(c)), { state: 'chip', url: null });
  assert.deepEqual(URL.created, []);
});

test('rasterize failure, null or non-PNG result → chip with no URL leaked', async () => {
  for (const rasterize of [
    async () => { throw new Error('decode or tainted canvas'); },
    async () => null,
    async () => svgBlob(),
    undefined,
  ]) {
    const { api, URL, cache, ask, ready } = setup(rasterize);
    assert.equal(ask(svgAtt('a')).state, 'loading');
    api.settle(sha('a'), svgBlob());
    await tick();
    assert.deepEqual(cache.state(svgAtt('a')), { state: 'chip', url: null });
    assert.deepEqual(URL.created, []);
    assert.equal(ready(), 1);
  }
});

test('release during SVG rasterization creates no PNG URL and wakes nobody', async () => {
  let finish;
  const { api, URL, cache, ask, ready } = setup(() => new Promise(resolve => { finish = resolve; }));
  assert.equal(ask(svgAtt('a')).state, 'loading');
  api.settle(sha('a'), svgBlob());
  await tick();
  assert.equal(typeof finish, 'function');
  cache.release();
  finish(new Blob(['png'], { type: 'image/png' }));
  await tick();
  assert.deepEqual(URL.created, []);
  assert.equal(ready(), 0);
});

// No response timer: only the client or explicit finally cleanup can close a
// partial body. The deadline below bounds assertion failure, never the server.
async function waitFor(check, message) {
  const deadline = Date.now() + 3000;
  while (!check()) {
    assert.ok(Date.now() < deadline, message);
    await new Promise(resolve => setTimeout(resolve, 5));
  }
}

async function partialBodies(run) {
  const streams = [], sockets = new Set();
  let cleaning = false;
  const server = http.createServer((req, res) => {
    assert.equal(req.headers.authorization, 'Bearer synthetic-test');
    const stream = { path: req.url, res, readStarted: false, settled: null, closedByClient: false, closedByCleanup: false };
    streams.push(stream);
    res.once('close', () => { stream[cleaning ? 'closedByCleanup' : 'closedByClient'] = true; });
    res.writeHead(200, { 'Content-Type': 'image/png', 'Content-Length': '8' });
    res.flushHeaders();
    res.write('part');
  });
  server.on('connection', socket => { sockets.add(socket); socket.once('close', () => sockets.delete(socket)); });
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  const base = `http://127.0.0.1:${server.address().port}`;
  const api = createApi({ secret: 'synthetic-test', fetch: async (path, init) => {
    const response = await fetch(base + path, init);
    const stream = streams.find(s => s.path === path && !s.readStarted);
    // Either way of reading starts the native body consumer before the owning
    // cache is released.
    const watch = (pending, ended) => {
      stream.readStarted = true;
      return pending.then(value => { if (ended(value)) stream.settled = 'ok'; return value; }, error => { stream.settled = error.name; throw error; });
    };
    const blob = response.blob.bind(response), getReader = response.body.getReader.bind(response.body);
    response.blob = () => watch(blob(), () => true);
    response.body.getReader = () => {
      const reader = getReader(), read = reader.read.bind(reader);
      reader.read = () => watch(read(), ({ done }) => done);
      return reader;
    };
    return response;
  } });
  try { await run({ api, streams }); }
  finally {
    cleaning = true;
    const closed = new Promise((resolve, reject) => server.close(error => error ? reject(error) : resolve()));
    for (const socket of sockets) socket.destroy();
    await closed;
    await waitFor(() => sockets.size === 0, 'owned HTTP sockets did not drain');
    assert.equal(server.listening, false);
  }
}

test('release closes every actual pending thumbnail body before cleanup, leaving another cache live', async () => {
  await partialBodies(async ({ api, streams }) => {
    const obsoleteURL = fakeURL(), liveURL = fakeURL();
    let obsoleteReady = 0, liveReady = 0;
    const obsolete = createThumbCache({ api, URL: obsoleteURL, shrink: async b => b, onReady: () => { obsoleteReady++; } });
    const live = createThumbCache({ api, URL: liveURL, shrink: async b => b, onReady: () => { liveReady++; } });
    try {
      obsolete.request([[att('a')], [att('a', { name: 'duplicate.png' })], [att('b')]]);
      await waitFor(() => streams.length === 2 && streams.every(s => s.readStarted), 'obsolete body reads did not start');
      live.request([[att('a')]]);
      await waitFor(() => streams.length === 3 && streams[2].readStarted, 'independent body read did not start');
      obsolete.release();
      obsolete.release();
      await waitFor(() => streams.slice(0, 2).every(s => s.closedByClient), 'release must close obsolete HTTP bodies before fixture cleanup');
      await waitFor(() => streams.slice(0, 2).every(s => s.settled === 'AbortError'), 'obsolete native body reads must reject on cancellation');
      assert.equal(streams[2].closedByClient, false, 'a different cache was cancelled');
      assert.equal(streams[2].settled, null);
      streams[2].res.end('done');
      await waitFor(() => liveReady === 1, 'live cache did not finish normally');
      assert.equal(streams[2].settled, 'ok');
      assert.equal(live.state(att('a')).state, 'ok');
      assert.deepEqual(liveURL.created.map(u => [u.type, u.size]), [['image/png', 8]]);
      assert.deepEqual(obsoleteURL.created, []);
      assert.equal(obsoleteReady, 0);
      assert.equal(obsolete.stats.fetches, 2, 'duplicate SHA started another fetch');
      obsolete.request([[att('c')]]);
      assert.deepEqual(obsolete.state(att('c')), { state: 'none', url: null });
      assert.equal(streams.length, 3);
      assert.ok(streams.every(s => !s.closedByCleanup), 'fixture cleanup supplied the cancellation');
      live.release();
      live.release();
      assert.deepEqual(liveURL.revoked, liveURL.created.map(u => u.url));
    } finally { obsolete.release(); live.release(); }
  });
});

test('blob third-options abort after actual HTTP headers settles as APIError aborted', async () => {
  await partialBodies(async ({ api, streams }) => {
    const controller = new AbortController();
    const result = api.blob(sha('a'), undefined, { signal: controller.signal }).catch(error => error);
    await waitFor(() => streams.length === 1 && streams[0].readStarted, 'native body read did not start');
    controller.abort();
    await waitFor(() => streams[0].closedByClient, 'blob signal did not close the actual HTTP body');
    const error = await result;
    assert.ok(error instanceof APIError);
    assert.deepEqual([error.status, error.code], [0, 'aborted']);
    assert.equal(streams[0].closedByCleanup, false);
  });
});

// ---------- Only what is near the view, four at a time ----------

const arrive = async (api, c) => { api.settle(sha(c), new Blob(['png'], { type: 'image/png' })); await settle(); };

test('state only reports: nothing is fetched until it is asked for', async () => {
  const { api, cache } = setup();
  for (let i = 0; i < 3; i++) assert.deepEqual(cache.state(att('a')), { state: 'loading', url: null });
  await tick();
  assert.deepEqual(api.calls, []);
  cache.request([[att('a')]]);
  assert.deepEqual(api.calls, [sha('a')]);
});

test('at most four images are fetched at once, and a slot is free only when the small copy is drawn', async () => {
  const drawing = [];
  const { api, cache } = setup(undefined, () => new Promise(resolve => drawing.push(() => resolve(small()))));
  const near = ['a', 'b', 'c', 'd', 'e', 'f'].map(c => [att(c)]);
  cache.request(near);
  assert.deepEqual(api.calls, ['a', 'b', 'c', 'd'].map(sha));
  await arrive(api, 'b');
  assert.equal(api.calls.length, 4, 'fetched while the last one is still being drawn');
  drawing[0]();
  await settle();
  assert.deepEqual(api.calls.slice(4), [sha('e')]);
  api.fail(sha('a'), lost(404));
  await settle();
  assert.deepEqual(api.calls.slice(4), [sha('e'), sha('f')]);
  cache.request(near);
  assert.equal(api.calls.length, 6);
});

test('an image that left before its turn is not fetched; one whose fetch runs is kept', async () => {
  const { api, cache } = setup();
  const all = ['a', 'b', 'c', 'd', 'e', 'f'].map(c => [att(c)]);
  cache.request(all);
  cache.request([all[5]]);
  for (const c of ['a', 'b', 'c', 'd']) await arrive(api, c);
  assert.deepEqual(api.calls, ['a', 'b', 'c', 'd', 'f'].map(sha));
  assert.equal(cache.state(att('a')).state, 'ok');
  assert.equal(cache.state(att('e')).state, 'loading');
});

test('a fetch made again waits for a free slot, and for its image to be near the view', async t => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
  const { api, cache } = setup();
  const all = ['a', 'b', 'c', 'd', 'e'].map(c => [att(c)]);
  cache.request(all.slice(0, 1));
  api.fail(sha('a'), lost(503));
  await settle();
  cache.request([]);
  t.mock.timers.tick(20000);
  assert.equal(api.calls.length, 1, 'fetched again though nobody can see it');
  cache.request([...all.slice(1), all[0]]);
  assert.deepEqual(api.calls.slice(1), ['b', 'c', 'd', 'e'].map(sha));
  await arrive(api, 'c');
  assert.deepEqual(api.calls.slice(5), [sha('a')]);
  cache.request(all);
  assert.equal(api.calls.length, 6, 'two fetches of one image at once');
});

test('a fetch that never ends gives its slot back, and is made again like one that failed', async t => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
  const { api, cache } = setup();
  const near = ['a', 'b', 'c', 'd', 'e'].map(c => [att(c)]);
  cache.request(near);
  t.mock.timers.tick(29000);
  await settle();
  assert.equal(api.calls.length, 4);
  t.mock.timers.tick(2000);
  await settle();
  assert.deepEqual(api.calls.slice(4), [sha('e')]);
  assert.equal(cache.state(att('a')).state, 'retry');
  await arrive(api, 'e');
  assert.equal(cache.state(att('e')).state, 'ok');
  t.mock.timers.tick(10000);
  assert.deepEqual(api.calls.slice(5), ['a', 'b', 'c', 'd'].map(sha));
});

test('a fetch has 30 s from its last byte, whatever its size', async t => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
  const { api, cache, ask } = setup();
  const big = att('a', { size: THUMB_MAX });
  ask(big);
  assert.equal(api.max(sha('a')), THUMB_MAX);
  for (let s = 0; s < 1200; s += 29) {
    t.mock.timers.tick(29000);
    await settle();
    assert.equal(cache.state(big).state, 'loading', 'given up while it was coming, after ' + s + ' s');
    api.bytes(sha('a'));
  }
  // Then it stops halfway.
  t.mock.timers.tick(29000);
  await settle();
  assert.equal(cache.state(big).state, 'loading');
  t.mock.timers.tick(1000);
  await settle();
  assert.equal(cache.state(big).state, 'retry');
  // Our own stop is no sign of the hub's 10 minutes: the images still come together.
  t.mock.timers.tick(10000);
  cache.request([[big], [att('b')], [att('c')]]);
  assert.deepEqual(api.calls, ['a', 'a', 'b', 'c'].map(sha));
  ask(att('d', { media_type: 'image/svg+xml' }));
  assert.equal(api.max(sha('d')), 2 * MiB);
});

test('a byte that comes as the page is left starts no timer', async t => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
  const { api, cache, ask, ready } = setup();
  ask(att('a'));
  api.bytes(sha('a'));
  const { setTimeout: real } = globalThis;
  let timers = 0;
  cache.release();
  globalThis.setTimeout = (...args) => { timers++; return real(...args); };
  try { api.bytes(sha('a')); } finally { globalThis.setTimeout = real; }
  await settle();
  assert.equal(timers, 0);
  assert.equal(ready(), 0);
  assert.equal(api.calls.length, 1);
});

test('the time that drawing an image takes does not count', async t => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
  let drawn;
  const { api, cache, ask } = setup(undefined, () => new Promise(resolve => { drawn = () => resolve(small()); }));
  const big = att('a', { size: THUMB_MAX });
  ask(big);
  await arrive(api, 'a');
  t.mock.timers.tick(600000);
  drawn();
  await settle();
  assert.equal(cache.state(big).state, 'ok');
  assert.equal(api.calls.length, 1);
});

// slowLine is a hub whose images are all of one size, on a line that the fetches
// under way share. second() is what it carries in one, at rate KiB. It ends a
// download that is not done after cutAfter seconds.
function slowLine(size, rate, cutAfter = Infinity) {
  const live = new Set(), api = { calls: 0 };
  api.blob = (s, id, { signal, heard }) => new Promise((resolve, reject) => {
    const f = { left: size, resolve, reject, heard, age: 0 };
    api.calls++;
    live.add(f);
    signal.addEventListener('abort', () => { live.delete(f); reject(lost(0)); });
  });
  api.second = () => {
    const share = rate * 1024 / live.size;
    for (const f of [...live]) if (f.heard(), (f.left -= share) <= 0) { live.delete(f); f.resolve(new Blob(['png'], { type: 'image/png' })); }
    for (const f of [...live]) if (++f.age >= cutAfter) { live.delete(f); f.reject(lost(0)); }
  };
  return api;
}

for (const rate of [32, 16, 4]) {
  test('four images of 1 MiB that share a line of ' + rate + ' KiB/s arrive on the first try', async t => {
    t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
    const api = slowLine(MiB, rate), near = ['a', 'b', 'c', 'd'].map(c => [att(c, { size: MiB })]);
    const cache = createThumbCache({ api, URL: fakeURL(), shrink: async () => small() });
    made.push(cache);
    cache.request(near);
    const missing = () => near.filter(([a]) => cache.state(a).state !== 'ok').length;
    for (let s = 0; s < 1800 && missing(); s++) {
      api.second();
      await settle();
      t.mock.timers.tick(1000);
      await settle();
    }
    assert.equal(missing(), 0, 'images still missing after 30 minutes');
    assert.equal(api.calls, 4);
  });
}

// The hub ends every download after 10 minutes.
for (const [rate, shown, fetches] of [[48, 4, 8], [12, 0, 8]]) {
  test('four images of 10 MiB on a line of ' + rate + ' KiB/s: ' + shown + ' arrive, in ' + fetches + ' fetches', async t => {
    t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
    const api = slowLine(THUMB_MAX, rate, 600), near = ['a', 'b', 'c', 'd'].map(c => [att(c, { size: THUMB_MAX })]);
    const cache = createThumbCache({ api, URL: fakeURL(), shrink: async () => small() });
    made.push(cache);
    cache.request(near);
    for (let s = 0; s < 7200; s++) {
      api.second();
      await settle();
      t.mock.timers.tick(1000);
      await settle();
    }
    assert.deepEqual(near.map(([a]) => cache.state(a).state), Array(4).fill(shown ? 'ok' : 'chip'));
    assert.equal(api.calls, fetches);
  });
}

test('failures while the hub was away do not lengthen the time a stuck fetch has', async t => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
  const { api, ask } = setup();
  ask(att('a'));
  for (let i = 0; i < 12; i++) {
    api.fail(sha('a'), lost(503));
    await settle();
    t.mock.timers.tick(60000);
  }
  assert.equal(api.calls.length, 13);
  t.mock.timers.tick(31000);
  await settle();
  t.mock.timers.tick(60000);
  assert.equal(api.calls.length, 14);
});

test('a fetch that never answers holds its slot for 30 s, however often it is made', async t => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
  const { api, cache, ask } = setup();
  const big = att('a', { size: THUMB_MAX });
  ask(big);
  for (let i = 1; i < 6; i++) {
    assert.equal(api.calls.length, i);
    t.mock.timers.tick(30000);
    await settle();
    assert.equal(cache.state(big).state, 'retry');
    t.mock.timers.tick(60000);
  }
  assert.equal(api.calls.length, 6);
});

test('onReady names the image that changed', async () => {
  const api = fakeApi(), seen = [];
  const cache = createThumbCache({ api, URL: fakeURL(), shrink: async () => small(), onReady: sha => seen.push(sha) });
  made.push(cache);
  cache.request([[att('a')], [att('b')]]);
  await arrive(api, 'b');
  assert.deepEqual(seen, [sha('b')]);
});
