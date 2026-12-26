import test from 'node:test';
import assert from 'node:assert/strict';
import { buildInfoLine, createBuildInfo, timeAgo } from '../static/build-info.js';
import { El } from './thread-dom-fixture.mjs';

test('timeAgo humanizes boundaries and invalid dates', () => {
  const now = Date.parse('2026-11-07T12:00:00Z');
  assert.equal(timeAgo('2026-11-07T11:59:57Z', now), 'just now');
  assert.equal(timeAgo('2026-11-07T11:57:00Z', now), '3 minutes ago');
  assert.equal(timeAgo('2026-11-07T09:00:00Z', now), '3 hours ago');
  assert.equal(timeAgo('not-a-date', now), 'unknown');
});

test('buildInfoLine includes dirty version, hash, date, and age', () => {
  const line = buildInfoLine({
    version: '2026.1106.2049+8877c73.dirty', commit: '8877c73',
    commit_date: '2026-11-06T20:49:00Z',
  }, Date.parse('2026-11-06T23:49:00Z'));
  assert.equal(line, 'vecnet 2026.1106.2049+8877c73.dirty · 8877c73 · 2026-11-06 · 3 hours ago');
  assert.equal(buildInfoLine(null, 0), 'vecnet dev');
  // A release from npm knows its version only.
  assert.equal(buildInfoLine({ version: '0.3.0', commit: 'unknown', commit_date: 'unknown' }, 0), 'vecnet 0.3.0');
  for (const commit_date of ['unknown', null, undefined]) {
    assert.equal(buildInfoLine({ version: '0.3.0', commit: 'aaaa111', commit_date }, 1e12), 'vecnet 0.3.0 · aaaa111');
  }
});

const A = { ok: true, version: '0.2.6', commit: 'aaaa111', commit_date: '2026-12-01T00:00:00Z' };
const B = { ...A, version: '0.2.7', commit: 'bbbb222', commit_date: '2026-12-20T00:00:00Z' };
const settle = async () => { for (let i = 0; i < 5; i++) await new Promise(resolve => setImmediate(resolve)); };

// shown draws the footer line over answers, one per /healthz read: an Error is
// a hub that cannot be reached, a number is a status.
function shown(t, answers, options = {}) {
  t.mock.timers.enable({ apis: ['setInterval'] });
  const real = globalThis.document;
  globalThis.document = { createElement: tag => new El(tag) };
  t.after(() => { globalThis.document = real; });
  const root = new El('div'), h = { root, reads: [], reloads: 0 };
  h.info = createBuildInfo(root, {
    ...options, now: () => Date.parse('2026-12-25T00:00:00Z'), reload: () => { h.reloads++; },
    fetch: async (url, init) => {
      h.reads.push([url, init.cache]);
      const a = await (answers.length > 1 ? answers.shift() : answers[0]);
      if (a instanceof Error) throw a;
      return typeof a === 'number' ? new Response('{}', { status: a }) : new Response(JSON.stringify(a));
    },
  });
  h.button = () => root.querySelector('button');
  return h;
}

test('the footer follows a hub that comes back as another version and offers a reload, never by itself', async t => {
  for (const next of [B, { ...A, commit: 'bbbb222' }, { ...A, version: '0.2.6.dirty' }]) {
    await t.test(next.version + ' ' + next.commit, async t => {
      const h = shown(t, [A, A, next]);
      await settle();
      assert.equal(h.root.textContent, buildInfoLine(A, Date.parse('2026-12-25T00:00:00Z')));
      h.info.refresh(); // the same hub after a lost connection
      await settle();
      assert.equal(h.button(), null);
      h.info.refresh();
      await settle();
      assert.match(h.root.textContent, new RegExp(next.version + ' · ' + next.commit));
      const button = h.button();
      assert.equal(button.textContent, 'Reload to use the new version');
      t.mock.timers.tick(600000);
      await settle();
      assert.equal(h.button(), button, 'the age moves without a new button');
      assert.equal(h.reloads, 0);
      button.click();
      assert.equal(h.reloads, 1);
      assert.deepEqual(h.reads, Array(3).fill(['/healthz', 'no-store']));
    });
  }
});

test('a hub that went back to the version of the page needs no reload', async t => {
  const h = shown(t, [A, B, A]);
  await settle();
  for (const want of [true, false]) {
    h.info.refresh();
    await settle();
    assert.equal(!!h.button(), want);
  }
});

test('a failed read keeps the last good line, and a later one replaces the unknown line', async t => {
  const h = shown(t, [new Error('down'), 503, A, new Error('down'), 502, null, { ok: true }, B]);
  await settle();
  assert.equal(h.root.textContent, 'vecnet dev');
  const lines = [];
  for (let i = 0; i < 7; i++) { h.info.refresh(); await settle(); lines.push([h.root.textContent.split(' · ')[0], !!h.button()]); }
  assert.deepEqual(lines, [['vecnet dev', false], ...Array(5).fill(['vecnet 0.2.6', false]), ['vecnet 0.2.7', true]]);
});

test('a read asked for while one runs follows it, so the old hub does not have the last word', async t => {
  let answer;
  const first = new Promise(resolve => { answer = resolve; });
  const h = shown(t, [first, B]);
  h.info.refresh();
  h.info.refresh();
  await settle();
  assert.equal(h.reads.length, 1);
  answer(A);
  await settle();
  assert.equal(h.reads.length, 2);
  assert.match(h.root.textContent, /^vecnet 0\.2\.7 /);
  assert.ok(h.button());
});

test('scripts older than the hub from the start, as after Back, are offered a reload too', async t => {
  const kept = [];
  const fresh = shown(t, [A, B], { onLoaded: v => kept.push(v) });
  await settle();
  fresh.info.refresh();
  await settle();
  assert.equal(kept.length, 1, 'only the version the page was loaded with is kept');
  for (const [now, want] of [[A, false], [B, true]]) {
    await t.test(now.version, async t => {
      const h = shown(t, [now], { loaded: kept[0], onLoaded: v => kept.push(v) });
      await settle();
      assert.equal(!!h.button(), want);
      assert.equal(kept.length, 1);
    });
  }
});
