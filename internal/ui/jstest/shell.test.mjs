// The shell itself (app.js) on the page of index.html, signed in to a hub that
// answers what the test says.
import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { El, installDom } from './thread-dom-fixture.mjs';

const OP = 'peer_op', THREAD = 'thr_1', AT = '2026-11-15T01:00:00.000Z';

// page puts the body of index.html into the fixture's document.
function page(body) {
  const html = readFileSync(new URL('../static/index.html', import.meta.url), 'utf8').split(/<body[^>]*>/)[1].split('</body>')[0];
  const open = [body];
  for (const [, close, tag, attrs, text] of html.replace(/<!--[^]*?-->/g, '').matchAll(/<(\/?)([a-z0-9]+)([^>]*)>|([^<]+)/g)) {
    if (text) { if (text.trim()) open.at(-1).append(text); continue; }
    if (close) { open.pop(); continue; }
    const el = new El(tag);
    for (const [, name, value = ''] of attrs.matchAll(/([\w-]+)(?:="([^"]*)")?/g)) el.setAttribute(name, value);
    open.at(-1).append(el);
    if (!['input', 'img', 'br', 'link', 'meta'].includes(tag)) open.push(el);
  }
  assert.equal(open.length, 1, 'index.html was not read to its end');
}

// shell signs in at hash. The hub answers each poll with the events of the next
// say(), which resolves once the shell polls again: it has shown and acked them.
async function shell(t, hash) {
  const dom = installDom(), asked = [], saved = new Map([['vecnet.ui.secret', 'vn_operator_test']]);
  const globals = { location: { hash, host: 'hub.example', origin: 'http://hub.example' }, history: { replaceState() {} }, Element: El };
  page(dom.body);
  document.documentElement = new El('html');
  Object.assign(window, { matchMedia: () => ({ matches: false, addEventListener() {}, removeEventListener() {} }), localStorage: { getItem: k => saved.get(k) ?? null, setItem: (k, v) => saved.set(k, v), removeItem: k => saved.delete(k) } });
  let polled, idle = new Promise(resolve => { polled = resolve; }), answer = null, seq = 0;
  const thread = { thread_id: THREAD, title: 'A title', participants: [OP, 'peer_a'], message_count: 1, created_by: 'peer_a', created_at: AT };
  const answers = {
    '/v1/peers': { peers: [{ peer_id: OP, name: 'op', kind: 'operator' }, { peer_id: 'peer_a', name: 'alpha', kind: 'session' }] },
    '/v1/threads': { threads: [thread] },
    '/v1/admin/threads': { threads: [{ thread, last_message_at: AT }], next: null },
    '/v1/admin/inbox': { me: OP, unread: 0, now: AT, deliveries: [], approvals: [], dead_letters: [] },
    ['/v1/admin/threads/' + THREAD]: { now: AT, row: { thread, last_message_at: AT }, files: [], open_approvals: [] },
    ['/v1/threads/' + THREAD + '/messages']: { messages: [], next_after: null },
    ['/v1/admin/threads/' + THREAD + '/deliveries']: { recipients: [], rows: [], next_after: null },
    '/v1/admin/peers': { peers: [] },
    '/healthz': { version: '1', commit: 'c' },
  };
  const reply = body => new Response(JSON.stringify(body), { headers: { 'Content-Type': 'application/json' } });
  globals.fetch = async (url, { method = 'GET', signal } = {}) => {
    const { pathname } = new URL(url, 'http://hub.example');
    asked.push(method + ' ' + pathname);
    if (pathname === '/v1/events' && seq) {
      polled();
      return new Promise((resolve, reject) => {
        answer = events => resolve(reply({ events, next_cursor: 'e0.' + ++seq }));
        signal.addEventListener('abort', () => reject(new DOMException('aborted', 'AbortError')));
      });
    }
    if (pathname === '/v1/events') return reply({ events: [], next_cursor: 'e0.' + ++seq });
    if (method === 'GET' && Object.hasOwn(answers, pathname)) return reply(answers[pathname]);
    return method === 'GET' ? new Response('{}', { status: 404 }) : new Response(null, { status: 204 });
  };
  // The shell's minute timers must not hold the run.
  globals.setInterval = () => 0;
  const before = Object.keys(globals).map(k => [k, Object.getOwnPropertyDescriptor(globalThis, k)]);
  for (const [k, value] of Object.entries(globals)) Object.defineProperty(globalThis, k, { value, configurable: true, writable: true });
  t.after(async () => {
    document.getElementById('signout').click();
    await new Promise(resolve => setTimeout(resolve, 20));
    for (const [k, d] of before) { if (d) Object.defineProperty(globalThis, k, d); else delete globalThis[k]; }
    dom.restore();
  });
  await import('../static/app.js');
  await idle;
  return {
    asked,
    async say(...events) {
      idle = new Promise(resolve => { polled = resolve; });
      answer(events);
      await idle;
    },
  };
}

test('receipts and acks do not load the thread again for the title', async t => {
  const s = await shell(t, '#thread/' + THREAD);
  const loads = () => s.asked.filter(a => a === 'GET /v1/admin/threads/' + THREAD).length;
  const acks = () => s.asked.filter(a => a === 'POST /v1/ack').length;
  assert.equal(document.title, 'A title · vecnet');
  const first = loads();
  assert.ok(first > 0, 'the title has no thread: ' + s.asked.join(', '));

  await s.say({ type: 'receipt', data: { thread_id: THREAD, delivery_id: 'dly_1', state: 'read' } });
  assert.equal(loads(), first, 'a receipt loaded it');

  // A message does, once: the ack that follows does not.
  const paid = acks();
  await s.say({ type: 'delivery', data: { delivery_id: 'dly_2', message: { message_id: 'msg_2', thread_id: THREAD, sender: 'peer_a' } } });
  assert.ok(acks() > paid, 'the message was not acked');
  assert.equal(loads(), first + 1, 'its ack loaded it');
});
