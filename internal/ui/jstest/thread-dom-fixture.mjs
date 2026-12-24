// A DOM small enough to read and complete enough to mount the thread view: a
// node keeps its identity, its parent and its connection, a removed node drops
// focus as a browser does, and `moves` counts the times it left the page.
const VOID = Symbol('text');

function parseCompound(s) {
  const out = { tag: '', tests: [] };
  const re = /^([a-z0-9]+)|\.([\w-]+)|#([\w-]+)|\[([\w-]+)(?:="?([^"\]]*)"?)?\]|:not\(([^)]*)\)|:([\w-]+)/iy;
  let i = 0;
  while (i < s.length) {
    re.lastIndex = i;
    const m = re.exec(s);
    if (!m) throw new Error('selector not supported: ' + s);
    i = re.lastIndex;
    if (m[1]) out.tag = m[1].toUpperCase();
    else if (m[2]) out.tests.push(el => el.classList.contains(m[2]));
    else if (m[3]) out.tests.push(el => el.id === m[3]);
    else if (m[4]) out.tests.push(el => (m[5] === undefined ? el.hasAttribute(m[4]) : el.getAttribute(m[4]) === m[5]));
    else if (m[6]) { const inner = parseCompound(m[6]); out.tests.push(el => !fits(el, inner)); }
    else if (m[7] === 'disabled') out.tests.push(el => el.disabled);
    else throw new Error('selector not supported: ' + s);
  }
  return out;
}
const fits = (el, c) => (!c.tag || el.tagName === c.tag) && c.tests.every(t => t(el));
function matches(el, selector) {
  return selector.split(',').some(one => {
    const parts = one.trim().split(/\s+/).map(parseCompound);
    if (!fits(el, parts.pop())) return false;
    let up = el.parentNode;
    while (parts.length) {
      while (up && !(up instanceof El && fits(up, parts[parts.length - 1]))) up = up.parentNode;
      if (!up) return false;
      parts.pop();
      up = up.parentNode;
    }
    return true;
  });
}

class Text {
  constructor(v) { this.kind = VOID; this.data = String(v); this.parentNode = null; }
  get textContent() { return this.data; }
  get nextSibling() { return sibling(this, 1); }
  remove() { detach(this); }
}
const sibling = (n, by) => (n.parentNode ? n.parentNode.childNodes[n.parentNode.childNodes.indexOf(n) + by] || null : null);
function detach(n) {
  const p = n.parentNode;
  if (!p) return;
  // A late timer may still write to a node that left the page long ago.
  if (n instanceof El && n.isConnected) {
    n.moves++;
    if (n.contains(document.activeElement)) document.activeElement = document.body;
  }
  p.childNodes.splice(p.childNodes.indexOf(n), 1);
  n.parentNode = null;
}

export class El {
  constructor(tag) {
    this.tagName = tag.toUpperCase();
    this.attrs = new Map();
    this.childNodes = [];
    this.on = new Map();
    this.parentNode = null;
    this.moves = 0;
    this.value = '';
    this.style = { setProperty() {} };
    this.scrollTop = 0; this.scrollHeight = 0; this.clientHeight = 0; this.offsetHeight = 0; this.offsetWidth = 0;
    const el = this;
    this.classList = {
      list: () => el.className.split(/\s+/).filter(Boolean),
      contains: c => el.classList.list().includes(c),
      add: c => { if (!el.classList.contains(c)) el.className = [...el.classList.list(), c].join(' '); },
      remove: c => { if (el.classList.contains(c)) el.className = el.classList.list().filter(x => x !== c).join(' '); },
      toggle: (c, on = !el.classList.contains(c)) => { el.classList[on ? 'add' : 'remove'](c); return on; },
    };
    this.dataset = new Proxy({}, {
      get: (_, k) => el.getAttribute('data-' + String(k)) ?? undefined,
      set: (_, k, v) => { el.setAttribute('data-' + String(k), v); return true; },
    });
  }
  get id() { return this.getAttribute('id') || ''; }
  get className() { return this.getAttribute('class') || ''; }
  set className(v) { this.setAttribute('class', v); }
  get hidden() { return this.hasAttribute('hidden'); }
  set hidden(v) { if (v) this.setAttribute('hidden', ''); else this.removeAttribute('hidden'); }
  get disabled() { return this.hasAttribute('disabled'); }
  set disabled(v) { if (v) this.setAttribute('disabled', ''); else this.removeAttribute('disabled'); }
  get title() { return this.getAttribute('title') || ''; }
  set title(v) { this.setAttribute('title', v); }
  setAttribute(k, v) { this.attrs.set(k, String(v)); if (k === 'value') this.value = String(v); }
  getAttribute(k) { return this.attrs.has(k) ? this.attrs.get(k) : null; }
  hasAttribute(k) { return this.attrs.has(k); }
  removeAttribute(k) { this.attrs.delete(k); }
  addEventListener(type, fn) { this.on.set(type, [...(this.on.get(type) || []), fn]); }
  removeEventListener(type, fn) { this.on.set(type, (this.on.get(type) || []).filter(x => x !== fn)); }
  fire(type, extra = {}) { for (const fn of this.on.get(type) || []) fn({ type, target: this, currentTarget: this, preventDefault() {}, stopPropagation() {}, ...extra }); }
  click() { if (!this.disabled) this.fire('click', { button: 0 }); }
  get children() { return this.childNodes.filter(n => n instanceof El); }
  get firstChild() { return this.childNodes[0] || null; }
  get firstElementChild() { return this.children[0] || null; }
  get lastElementChild() { return this.children[this.children.length - 1] || null; }
  get nextSibling() { return sibling(this, 1); }
  get isConnected() { let n = this; while (n.parentNode) n = n.parentNode; return n.tagName === 'BODY'; }
  get textContent() { return this.childNodes.map(n => n.textContent).join(''); }
  set textContent(v) { this.replaceChildren(...(v === '' ? [] : [String(v)])); }
  contains(n) { for (; n; n = n.parentNode) if (n === this) return true; return false; }
  insertBefore(node, ref) {
    const n = node instanceof El || node instanceof Text ? node : new Text(node);
    if (n === ref) return n;
    detach(n);
    const i = ref ? this.childNodes.indexOf(ref) : this.childNodes.length;
    this.childNodes.splice(i, 0, n);
    n.parentNode = this;
    return n;
  }
  append(...xs) { for (const x of xs) this.insertBefore(x, null); }
  replaceChildren(...xs) { for (const n of [...this.childNodes]) detach(n); this.append(...xs); }
  replaceWith(n) { this.parentNode.insertBefore(n, this); detach(this); }
  remove() { detach(this); }
  matches(s) { return matches(this, s); }
  closest(s) { for (let n = this; n; n = n.parentNode) if (n instanceof El && matches(n, s)) return n; return null; }
  querySelectorAll(s) { return this.children.flatMap(k => [...(matches(k, s) ? [k] : []), ...k.querySelectorAll(s)]); }
  querySelector(s) { return this.querySelectorAll(s)[0] || null; }
  focus() { if (this.isConnected && !this.disabled) document.activeElement = this; }
  scrollIntoView() { this.scrolled = (this.scrolled || 0) + 1; }
  // A canvas: enough for a thumbnail's small copy.
  getContext() { return { drawImage() {} }; }
  toBlob(fn, type) { fn(new Blob(['small'], { type })); }
  getBoundingClientRect() { return { top: 0, bottom: 0, left: 0, right: 0, width: 0, height: 0 }; }
}

// installDom puts the globals the view needs in place and returns what a test
// drives: the observers made so far, and restore().
export function installDom({ focused = true } = {}) {
  const names = ['document', 'window', 'innerHeight', 'ResizeObserver', 'IntersectionObserver', 'requestAnimationFrame', 'getComputedStyle', 'createImageBitmap'];
  const before = names.map(n => [n, Object.getOwnPropertyDescriptor(globalThis, n)]);
  const observers = [];
  const listeners = new Map();
  const target = {
    addEventListener: (type, fn) => listeners.set(type, [...(listeners.get(type) || []), fn]),
    removeEventListener: (type, fn) => listeners.set(type, (listeners.get(type) || []).filter(x => x !== fn)),
  };
  const set = (name, value) => Object.defineProperty(globalThis, name, { value, configurable: true, writable: true });
  const body = new El('body');
  set('document', {
    body, activeElement: body, visibilityState: 'visible', hidden: false, scrollingElement: new El('html'), ...target,
    hasFocus: () => focused,
    createElement: tag => new El(tag),
    getElementById: id => body.querySelectorAll('[id="' + id + '"]')[0] || null,
    querySelector: s => body.querySelector(s), querySelectorAll: s => body.querySelectorAll(s),
  });
  set('window', { ...target, isSecureContext: false });
  set('innerHeight', 900);
  set('ResizeObserver', class { observe() {} unobserve() {} disconnect() {} });
  set('IntersectionObserver', class {
    constructor(fn, { root = null, rootMargin = '' } = {}) { Object.assign(this, { fn, root, rootMargin, targets: new Set() }); observers.push(this); }
    // say tells the view that some of its targets came within the margin, or left.
    say(isIntersecting, ...els) { this.fn(els.map(target => ({ target, isIntersecting }))); }
    observe(el) { this.targets.add(el); }
    unobserve(el) { this.targets.delete(el); }
    disconnect() { this.targets.clear(); }
  });
  set('createImageBitmap', async () => ({ width: 1920, height: 1200, close() {} }));
  set('requestAnimationFrame', fn => setTimeout(() => fn(Date.now()), 0));
  set('getComputedStyle', el => ({ lineHeight: '16', fontSize: '12', display: 'block', overflowY: el.overflowY || 'auto' }));
  return {
    body, observers, listeners,
    restore() { for (const [n, d] of before) { if (d) Object.defineProperty(globalThis, n, d); else delete globalThis[n]; } },
  };
}
