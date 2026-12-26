import test from 'node:test';
import assert from 'node:assert/strict';
import { El } from './activity-dom-fixture.mjs';
import { forgetDrafts, mount, unsent } from '../static/compose.js';

// The real New message form over a small DOM: what survives a send that fails
// after the operator has left the page.
class FormEl extends El {
  constructor(tag) {
    super(tag);
    this.value = '';
    this.classList = { add() {}, remove() {}, toggle() {} };
    this.dataset = {};
  }
  setAttribute(k, v) { super.setAttribute(k, v); if (k === 'value') this.value = String(v); }
  removeEventListener() {}
  contains(node) { for (let n = node; n; n = n.parentNode) if (n === this) return true; return false; }
}
const doc = { createElement: tag => new FormEl(tag), activeElement: null, addEventListener() {}, removeEventListener() {} };
const peers = [{ peer_id: 'peer_c', name: 'codex', kind: 'session' }];
const refusal = (status, code) => Object.assign(new Error('Demo failure'), { status, code, details: {} });
const settle = async () => { for (let i = 0; i < 5; i++) await new Promise(r => setImmediate(r)); };

function setup(t, nameOf = id => id) {
  const previous = globalThis.document;
  globalThis.document = doc;
  const mounted = new Set();
  t.after(() => { mounted.forEach(leave => leave()); forgetDrafts(); globalThis.document = previous; });
  const sends = [], toasts = [], ctx = {
    api: { send: body => new Promise((resolve, reject) => sends.push({ body, resolve, reject })), upload: () => new Promise(() => {}) },
    store: { hubNow: () => 0, invalidate() {} },
    me: 'peer_me', nameOf, kindOf: () => 'session',
    peers: { get: () => ({ peers }), error: () => null, subscribe: () => () => {} },
    toast: msg => toasts.push(msg), nav() {},
  };
  // open mounts the form as the router does; the returned object drives it.
  const open = () => {
    const root = new FormEl('main'), off = mount(root, ctx), leave = () => { mounted.delete(leave); off(); };
    mounted.add(leave);
    const title = root.querySelector('#c-title'), text = root.querySelector('#c-text');
    return {
      leave, title, text, search: root.querySelector('#c-search'),
      write(t1, t2) { title.value = t1; text.value = t2; text.on.input(); },
      pick() { root.querySelector('.opt').on.click(); },
      attach(name) { const p = root.querySelectorAll('input').find(e => e.attrs.type === 'file'); p.files = [{ name, size: 1, type: 'text/plain' }]; p.on.change(); },
      error: () => root.querySelector('.err').textContent,
      send() { root.querySelector('form').on.submit({ preventDefault() {} }); },
      shown: () => [title.value, text.value, root.querySelectorAll('.pick').length],
    };
  };
  const compose = (a, b) => { const f = open(); f.pick(); f.write(a, b); return f; };
  return { sends, toasts, open, compose };
}

test('a send that fails after leaving comes back, and its retry keeps the key', async t => {
  const { sends, toasts, open, compose } = setup(t);
  const first = compose('Plan', 'Body');
  first.send();
  first.leave();
  sends[0].reject(refusal(503, 'unavailable'));
  await settle();
  assert.deepEqual(toasts, ['unavailable: Demo failure']);
  const back = open();
  assert.deepEqual(back.shown(), ['Plan', 'Body', 1]);
  back.send();
  assert.equal(sends[1].body.idempotency_key, sends[0].body.idempotency_key);
  assert.deepEqual(sends[1].body, sends[0].body);
  sends[1].resolve({ thread_id: 'thr_1' });
  await settle();
  back.leave();
  assert.deepEqual(open().shown(), ['', '', 0], 'a restored draft that was sent does not return');
});

test('a definite refusal after leaving comes back under a new key', async t => {
  const { sends, open, compose } = setup(t);
  const first = compose('Plan', 'Body');
  first.send();
  first.leave();
  sends[0].reject(refusal(403, 'scope_denied'));
  await settle();
  const back = open();
  assert.deepEqual(back.shown(), ['Plan', 'Body', 1]);
  back.send();
  assert.notEqual(sends[1].body.idempotency_key, sends[0].body.idempotency_key);
});

test('a refusal that names a peer shows the name without control and direction characters', async t => {
  const { sends, compose } = setup(t, id => (id === 'peer_c' ? 'co\u202edex\u0007' : id));
  const f = compose('Plan', 'Body');
  f.send();
  sends[0].reject(Object.assign(refusal(403, 'scope_denied'), { details: { recipient: 'peer_c' } }));
  await settle();
  assert.equal(f.error(), 'Your send scopes do not allow messages to codex.');
});

test('a send in flight or landed after leaving does not come back', async t => {
  const { sends, toasts, open, compose } = setup(t);
  const first = compose('Plan', 'Body');
  first.send();
  first.leave();
  const back = open();
  assert.deepEqual(back.shown(), ['', '', 0], 'still in flight');
  sends[0].resolve({ thread_id: 'thr_1' });
  await settle();
  assert.deepEqual(toasts, ['Sent']);
  assert.deepEqual(back.shown(), ['', '', 0]);
  back.leave();
  assert.deepEqual(open().shown(), ['', '', 0]);
});

test('an empty form that is already open takes the failed send; one in use keeps its own', async t => {
  const { sends, open, compose } = setup(t);
  const first = compose('Plan', 'Body');
  first.send();
  first.leave();
  const empty = open();
  sends[0].reject(refusal(503, 'unavailable'));
  await settle();
  assert.deepEqual(empty.shown(), ['Plan', 'Body', 1]);
  empty.send();
  empty.leave();

  const busy = open();
  busy.write('Other', 'Typing now');
  sends[1].reject(refusal(503, 'unavailable'));
  await settle();
  assert.deepEqual(busy.shown(), ['Other', 'Typing now', 0]);
  busy.leave();
  const kept = open();
  assert.deepEqual(kept.shown(), ['Other', 'Typing now', 0], 'the newer draft comes first');
  kept.write('', '');
  kept.leave();
  assert.deepEqual(open().shown(), ['Plan', 'Body', 1], 'then the failed send');
});

test('a form whose peer search is in use is not filled', async t => {
  const { sends, open, compose } = setup(t);
  const first = compose('Plan', 'Body');
  first.send();
  first.leave();
  const next = open();
  next.search.value = 'cod';
  sends[0].reject(refusal(503, 'unavailable'));
  await settle();
  assert.deepEqual(next.shown(), ['', '', 0]);
  next.leave();
  assert.deepEqual(open().shown(), ['Plan', 'Body', 1]);
});

test('two sends that both fail after leaving both come back', async t => {
  const { sends, open, compose } = setup(t);
  for (const n of ['One', 'Two']) { const f = compose(n, 'Body'); f.send(); f.leave(); }
  for (const s of sends) s.reject(refusal(503, 'unavailable'));
  await settle();
  for (const n of ['One', 'Two']) {
    const f = open();
    assert.deepEqual(f.shown(), [n, 'Body', 1]);
    f.write('', '');
    f.leave();
  }
  assert.deepEqual(open().shown(), ['', '', 0]);
});

test('a send that fails after signing out is not shown to the next sign-in', async t => {
  const { sends, open, compose } = setup(t);
  const first = compose('Plan', 'Body');
  first.send();
  first.leave();
  forgetDrafts();
  const next = open();
  sends[0].reject(refusal(503, 'unavailable'));
  await settle();
  assert.deepEqual(next.shown(), ['', '', 0]);
  next.leave();
  assert.deepEqual(open().shown(), ['', '', 0]);
});

test('signing out forgets a send that had already failed', async t => {
  const { sends, open, compose } = setup(t);
  const first = compose('Plan', 'Body');
  first.send();
  first.leave();
  sends[0].reject(refusal(503, 'unavailable'));
  await settle();
  forgetDrafts();
  assert.deepEqual(open().shown(), ['', '', 0]);
});

test('a form that only has a file attached is not filled', async t => {
  const { sends, open, compose } = setup(t);
  const first = compose('Plan', 'Body');
  first.send();
  first.leave();
  const next = open();
  next.attach('notes.txt');
  sends[0].reject(refusal(503, 'unavailable'));
  await settle();
  assert.deepEqual(next.shown(), ['', '', 0]);
  next.leave();
  assert.deepEqual(open().shown(), ['Plan', 'Body', 1]);
});

test('unsent tells of text, a file, a send in flight and a kept draft, not of a sent message', async t => {
  const { sends, open, compose } = setup(t);
  assert.equal(unsent(), false);
  const empty = open();
  empty.pick();
  assert.equal(unsent(), false, 'recipient picks alone are not a draft');
  empty.attach('a.txt');
  assert.equal(unsent(), true);
  empty.leave();
  assert.equal(unsent(), false, 'a file is not kept');
  const first = compose('Plan', 'Body');
  assert.equal(unsent(), true);
  first.leave();
  assert.equal(unsent(), true, 'the kept draft');
  const back = open();
  back.send();
  assert.equal(unsent(), true, 'in flight');
  sends[0].resolve({ thread_id: 'thr_1' });
  await settle();
  assert.equal(unsent(), false);
  back.leave();
  const late = compose('Plan', 'Body');
  late.send();
  late.leave();
  assert.equal(unsent(), true, 'in flight after the form was left');
  sends[1].reject(refusal(503, 'unavailable'));
  await settle();
  assert.equal(unsent(), true, 'the refused send waits for the next form');
  forgetDrafts();
  assert.equal(unsent(), false);
});

test('unsent tells of a title alone, not of a refused and cleared message, and of each of two sends', async t => {
  const { sends, open, compose } = setup(t);
  let f = open();
  f.write('Title', '');
  assert.equal(unsent(), true, 'a title');
  f.write('', 'Body');
  assert.equal(unsent(), true, 'a text');
  f.write('', '');
  assert.equal(unsent(), false);
  f.leave();

  f = compose('', 'Body');
  f.send();
  sends[0].reject(refusal(503, 'unavailable'));
  await settle();
  f.write('', '');
  assert.equal(unsent(), false, 'refused, then cleared');
  f.leave();

  for (const text of ['one', 'two']) {
    f = compose('', text);
    f.send();
    f.leave();
  }
  sends[2].resolve({ thread_id: 'thr_1' });
  await settle();
  assert.equal(unsent(), true, 'the first is still in flight');
});
