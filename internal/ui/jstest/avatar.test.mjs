import test from 'node:test';
import assert from 'node:assert/strict';
import { AVATAR_MAX, avatarHash, createAvatarCache } from '../static/avatar-model.js';
import { avatar } from '../static/dom.js';
import { El, installDom } from './thread-dom-fixture.mjs';

const sha = c => c.repeat(64);
const png = (size = 900) => ({ type: 'image/png', size });

// fakeApi: every avatar(peerId) call parks until the test settles it.
function fakeApi() {
  const calls = [], waiting = [];
  return {
    calls,
    avatar(id) {
      calls.push(id);
      return new Promise((resolve, reject) => waiting.push({ id, resolve, reject }));
    },
    settle(i, blob) { waiting[i].resolve(blob); },
    fail(i, err) { waiting[i].reject(err); },
  };
}

function fakeURL() {
  let n = 0;
  const created = [], revoked = [];
  return {
    created, revoked,
    createObjectURL() { const u = 'blob:fake/' + ++n; created.push(u); return u; },
    revokeObjectURL(u) { revoked.push(u); },
  };
}

function setup() {
  const api = fakeApi(), URL = fakeURL();
  let ready = 0;
  const cache = createAvatarCache({ api, URL, onReady: () => { ready++; } });
  return { api, URL, cache, ready: () => ready };
}

test('avatarHash accepts only a lower-hex sha256', () => {
  assert.equal(avatarHash({ avatar: sha('a') }), sha('a'));
  for (const p of [null, {}, { avatar: null }, { avatar: 'abc' }, { avatar: sha('A') }, { avatar: sha('a') + 'x' }, { avatar: 7 }]) {
    assert.equal(avatarHash(p), null, JSON.stringify(p));
  }
});

test('one fetch per hash, shared by peers with the same image', async () => {
  const { api, URL, cache, ready } = setup();
  const first = cache.state('peer_a', sha('a'));
  assert.equal(first.state, 'loading');
  assert.equal(cache.state('peer_b', sha('a')).state, 'loading');
  assert.deepEqual(api.calls, ['peer_a']);
  api.settle(0, png());
  await first.ready;
  const st = cache.state('peer_b', sha('a'));
  assert.equal(st.state, 'ok');
  assert.equal(st.url, URL.created[0]);
  assert.equal(api.calls.length, 1);
  assert.equal(ready(), 1);
});

test('no hash, a bad hash or no peer is no fetch', () => {
  const { api, cache } = setup();
  for (const [id, h] of [['peer_a', null], ['peer_a', 'nope'], ['', sha('a')]]) assert.equal(cache.state(id, h).state, 'none');
  assert.equal(api.calls.length, 0);
});

test('a failed fetch, a non-PNG or an oversized body falls back to the letter', async () => {
  const { api, URL, cache } = setup();
  const a = cache.state('p1', sha('a')), b = cache.state('p2', sha('b')), c = cache.state('p3', sha('c')), d = cache.state('p4', sha('d'));
  api.fail(0, new Error('404'));
  api.settle(1, { type: 'image/svg+xml', size: 10 });
  api.settle(2, png(AVATAR_MAX + 1));
  api.settle(3, png(0));
  await Promise.all([a.ready, b.ready, c.ready, d.ready]);
  for (const h of ['a', 'b', 'c', 'd']) assert.equal(cache.state('p', sha(h)).state, 'failed', h);
  assert.equal(URL.created.length, 0);
  assert.equal(api.calls.length, 4, 'a failure is not retried on every draw');
});

test('broken revokes and stays on the letter', async () => {
  const { api, URL, cache } = setup();
  const st = cache.state('p', sha('a'));
  api.settle(0, png());
  await st.ready;
  cache.broken(sha('a'));
  assert.deepEqual(URL.revoked, [URL.created[0]]);
  assert.equal(cache.state('p', sha('a')).state, 'failed');
});

test('prune revokes hashes the directory no longer names; a returning hash fetches again', async () => {
  const { api, URL, cache } = setup();
  const a = cache.state('p1', sha('a')), b = cache.state('p2', sha('b'));
  api.settle(0, png());
  api.settle(1, png());
  await Promise.all([a.ready, b.ready]);
  cache.prune([sha('b')]);
  assert.deepEqual(URL.revoked, [URL.created[0]]);
  assert.equal(cache.state('p2', sha('b')).state, 'ok');
  assert.equal(cache.state('p1', sha('a')).state, 'loading');
  assert.equal(api.calls.length, 3);
});

test('a fetch that settles after prune or release makes no URL', async () => {
  const { api, URL, cache } = setup();
  const a = cache.state('p1', sha('a'));
  cache.prune([]);
  api.settle(0, png());
  await a.ready;
  const b = cache.state('p2', sha('b'));
  cache.release();
  api.settle(1, png());
  await b.ready;
  assert.equal(URL.created.length, 0);
  assert.equal(cache.state('p2', sha('b')).state, 'none', 'a released cache fetches nothing');
});

test('release revokes every URL once', async () => {
  const { api, URL, cache } = setup();
  const a = cache.state('p1', sha('a')), b = cache.state('p2', sha('b'));
  api.settle(0, png());
  api.settle(1, png());
  await Promise.all([a.ready, b.ready]);
  cache.release();
  cache.release();
  assert.deepEqual(URL.revoked.sort(), URL.created.slice().sort());
  assert.equal(cache.stats.revoked, 2);
});

// ---------- A fetch that failed on the way ----------

const lost = status => Object.assign(new Error('try again'), { status, code: status ? 'unavailable' : 'network' });
const settle = async () => { for (let i = 0; i < 5; i++) await new Promise(resolve => setImmediate(resolve)); };

for (const status of [0, 429, 500, 503]) {
  test('a fetch that failed with status ' + status + ' is made again after 10 s, not before', async t => {
    t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
    const { api, URL, cache } = setup();
    cache.state('p', sha('a'));
    api.fail(0, lost(status));
    await settle();
    for (let i = 0; i < 5; i++) assert.equal(cache.state('p', sha('a')).state, 'failed');
    t.mock.timers.tick(9000);
    for (let i = 0; i < 5; i++) assert.equal(cache.state('p', sha('a')).state, 'failed');
    await settle();
    assert.equal(api.calls.length, 1, 'a draw asked again at once');
    t.mock.timers.tick(1000);
    await settle();
    assert.equal(api.calls.length, 2);
    api.settle(1, png());
    await settle();
    assert.equal(cache.state('p', sha('a')).state, 'ok');
    assert.deepEqual(cache.state('p', sha('a')).url, URL.created[0]);
    t.mock.timers.tick(600000);
    assert.equal(api.calls.length, 2);
    cache.release();
  });
}

test('while the hub stays away the fetches thin out to one a minute', async t => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
  const { api, cache } = setup();
  cache.state('p', sha('a'));
  const at = [];
  for (let s = 0; s <= 200; s++) {
    cache.state('p', sha('a')); // it is on the page
    if (api.calls.length > at.length) { at.push(s); api.fail(at.length - 1, lost(0)); }
    await settle();
    cache.state('p', sha('a'));
    t.mock.timers.tick(1000);
    await settle();
  }
  assert.deepEqual(at, [0, 10, 30, 70, 130, 190]);
  cache.release();
});

test('an answer that will not change is not asked for again', async t => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
  const { api, cache } = setup();
  for (const c of ['a', 'b', 'c', 'd']) cache.state('p', sha(c));
  api.fail(0, lost(404));
  api.fail(1, lost(403));
  api.settle(2, { type: 'text/html', size: 10 });
  api.settle(3, png(AVATAR_MAX + 1));
  await settle();
  t.mock.timers.tick(600000);
  await settle();
  for (const c of ['a', 'b', 'c', 'd']) assert.equal(cache.state('p', sha(c)).state, 'failed', c);
  // Asking is what has one fetched again, when its timer runs out.
  t.mock.timers.tick(600000);
  await settle();
  assert.equal(api.calls.length, 4);
});

test('no fetch is made again for a hash that was pruned, or after release', async t => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
  const { api, cache } = setup();
  cache.state('p1', sha('a'));
  cache.state('p2', sha('b'));
  api.fail(0, lost(503));
  api.fail(1, lost(503));
  await settle();
  cache.state('p1', sha('a'));
  cache.state('p2', sha('b'));
  cache.prune([sha('b')]);
  t.mock.timers.tick(9999);
  cache.release();
  t.mock.timers.tick(600000);
  await settle();
  assert.equal(api.calls.length, 2);
});

test('an image nobody shows any more is left alone until it is wanted, and then comes at once', async t => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
  const { api, cache } = setup();
  cache.state('p', sha('a'));
  api.fail(0, lost(503));
  await settle();
  t.mock.timers.tick(600000);
  await settle();
  assert.equal(api.calls.length, 1);
  assert.equal(cache.state('p', sha('a')).state, 'failed');
  t.mock.timers.tick(0);
  await settle();
  assert.equal(api.calls.length, 2);
  cache.release();
});

test('the image is asked for by a peer that still has it', async t => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
  const { api, cache } = setup();
  cache.state('p1', sha('a'));
  api.fail(0, lost(503));
  await settle();
  cache.state('p1', sha('a'));
  cache.state('p2', sha('a')); // p1 has another image by now
  t.mock.timers.tick(10000);
  await settle();
  assert.deepEqual(api.calls, ['p1', 'p2']);
  cache.release();
});

test('an avatar on the page takes its image when a later fetch works; one that left does not wait for it', async t => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'] });
  const dom = installDom();
  t.after(() => dom.restore());
  const { api, cache } = setup();
  const ctx = { nameOf: () => 'ann', kindOf: () => 'session', avatars: cache, avatarOf: () => sha('a') };
  const box = new El('div');
  dom.body.append(box);
  const el = avatar('p', ctx), left = avatar('p', ctx);
  box.append(el, left);
  for (let n = 0; n < 3; n++) {
    api.fail(n, lost(503));
    await settle();
    assert.equal(el.textContent, 'A');
    if (n === 0) left.remove();
    t.mock.timers.tick(60000);
    await settle();
    assert.equal(api.calls.length, n + 2);
  }
  api.settle(3, png());
  await settle();
  assert.equal(el.querySelector('img').getAttribute('src'), 'blob:fake/1');
  assert.ok(el.classList.contains('pic'));
  assert.equal(left.querySelector('img'), null);
  cache.release();
});
