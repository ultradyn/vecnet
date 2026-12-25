import test from 'node:test';
import assert from 'node:assert/strict';
import { markdown } from '../static/md.js';

// A minimal document: enough for h() to build nodes, strict enough to catch a
// child that is not a node or a string (a real append() stringifies an array,
// which is how a link once rendered as its bare href).
class El {
  constructor(tag) { this.tag = tag; this.attrs = {}; this.kids = []; this.className = ''; }
  set textContent(v) { this.kids = [String(v)]; }
  get textContent() { return this.kids.map(k => typeof k === 'string' ? k : k.textContent).join(''); }
  setAttribute(k, v) { this.attrs[k] = String(v); }
  addEventListener() {}
  append(...xs) {
    for (const x of xs) {
      if (typeof x !== 'string' && !(x instanceof El)) throw new Error('append got ' + Object.prototype.toString.call(x));
      this.kids.push(x);
    }
  }
}
// Every test here is synchronous, so its document never meets another file's.
const domTest = (name, run) => test(name, t => {
  const previous = Object.getOwnPropertyDescriptor(globalThis, 'document');
  globalThis.document = { createElement: tag => new El(tag) };
  try { run(t); }
  finally { if (previous) Object.defineProperty(globalThis, 'document', previous); else delete globalThis.document; }
});

const find = (el, pred, out = []) => {
  if (el instanceof El) { if (pred(el)) out.push(el); el.kids.forEach(k => find(k, pred, out)); }
  return out;
};

domTest('a link whose label hides its host is followed by the real host, in every context', () => {
  for (const src of ['see [github.com](https://evil.example/x) now', '# [docs](https://evil.example/x)', '- **[docs](https://evil.example/x)**', '1. *[docs](https://evil.example/x)*']) {
    const root = markdown(src);
    const [a] = find(root, e => e.tag === 'a');
    assert.ok(a, src);
    assert.equal(a.attrs.href, 'https://evil.example/x');
    assert.equal(a.attrs.rel, 'noopener noreferrer nofollow');
    assert.equal(a.attrs.target, '_blank');
    const parent = find(root, e => e.kids.includes(a))[0];
    const next = parent.kids[parent.kids.indexOf(a) + 1];
    assert.ok(next instanceof El && next.className === 'md-host' && next.textContent === ' (evil.example)', src);
  }
});

domTest('hostile markup stays text and the root is div.md', () => {
  const root = markdown('<script>alert(1)</script> <img src=x onerror=alert(2)>');
  assert.equal(root.tag, 'div');
  assert.equal(root.className, 'md');
  assert.equal(find(root, e => ['script', 'img', 'a'].includes(e.tag)).length, 0);
  assert.equal(root.textContent, '<script>alert(1)</script> <img src=x onerror=alert(2)>');
});

domTest('a repeated body renders the same nodes from the memoised parse', () => {
  const src = '**a** [docs](https://evil.example/x)\n- one';
  const one = markdown(src), two = markdown(src);
  assert.notEqual(one, two);
  assert.equal(two.textContent, one.textContent);
  assert.equal(find(two, e => e.tag === 'a').length, 1);
});

domTest('a mailto link that does not decode draws as text, and as a label shows the real host', () => {
  for (const src of ['<mailto:%zz@example.com>', '[x](mailto:100%@a.b)', '<mailto:%ff@example.com>']) {
    const root = markdown(src);
    assert.equal(root.textContent, src);
    assert.equal(find(root, e => e.tag === 'a').length, 0, src);
  }
  const root = markdown('[mailto:%zz@a](https://x.example)');
  assert.equal(find(root, e => e.tag === 'a')[0].attrs.href, 'https://x.example/');
  assert.equal(root.textContent, 'mailto:%zz@a (x.example)');
});

domTest('a body that cannot be drawn falls back to its plain text', () => {
  const src = '**bold** and\n[docs](https://evil.example/x)';
  const real = document.createElement;
  document.createElement = tag => { if (tag === 'strong') throw new Error('cannot draw'); return real(tag); };
  const root = markdown(src);
  assert.equal(root.className, 'md');
  assert.equal(root.textContent, src);
  assert.equal(find(root, e => e.tag === 'a').length, 0);
});

domTest('a body that cannot be parsed falls back to its plain text', t => {
  const src = 'unparsable\n**body**', split = String.prototype.split;
  t.after(() => { String.prototype.split = split; });
  String.prototype.split = function (...a) { if (String(this) === src) throw new Error('cannot parse'); return split.apply(this, a); };
  const root = markdown(src);
  assert.equal(root.className, 'md');
  assert.equal(root.textContent, src);
});
