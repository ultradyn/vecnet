// Small DOM fixture for real dashboard/component lifecycle tests; no renderer mocks.
// As in a browser, focus leaves an element that is removed or moved.
export class Text {
  constructor(data) { this.data = data; this.parentNode = null; }
  get textContent() { return this.data; }
  remove() { detach(this); }
}
function detach(node) {
  const from = node.parentNode;
  if (!from) return;
  from.kids.splice(from.kids.indexOf(node), 1); node.parentNode = null;
  const doc = globalThis.document;
  if (doc?.activeElement && node instanceof El && node.contains(doc.activeElement)) doc.activeElement = doc.body ?? null;
}
function classList(el) {
  const has = () => el.className.split(/\s+/).filter(Boolean), set = cs => { el.className = [...new Set(cs)].join(' '); };
  return { [Symbol.iterator]: () => has()[Symbol.iterator](), contains: c => has().includes(c), add: (...cs) => set([...has(), ...cs]), remove: (...cs) => set(has().filter(c => !cs.includes(c))), toggle: (c, on = !has().includes(c)) => set([...has().filter(x => x !== c), ...(on ? [c] : [])]) };
}
export class El {
  constructor(tag, ns = null) { this.tag = tag; this.namespaceURI = ns; this.attrs = {}; this.kids = []; this.on = {}; this.className = ''; this.parentNode = null; }
  get localName() { return this.tag; }
  get classList() { return classList(this); }
  set classList(v) { Object.defineProperty(this, 'classList', { value: v }); } // a test's own stand-in
  get childNodes() { return this.kids; }
  get children() { return this.kids.filter(k => k instanceof El); }
  get attributes() { return Object.entries({ ...(this.className ? { class: this.className } : {}), ...this.attrs }).map(([name, value]) => ({ name, value: name === 'class' ? this.className : value })); }
  get disabled() { return Object.hasOwn(this.attrs, 'disabled'); }
  set disabled(v) { if (v) this.attrs.disabled = ''; else delete this.attrs.disabled; }
  get hidden() { return Object.hasOwn(this.attrs, 'hidden'); }
  set hidden(v) { if (v) this.attrs.hidden = ''; else delete this.attrs.hidden; }
  set textContent(v) { this.replaceChildren(String(v)); }
  get textContent() { return this.kids.map(k => k.textContent).join(''); }
  setAttribute(k, v) { this.attrs[k] = String(v); if (k === 'class') this.className = String(v); }
  getAttribute(k) { return this.attrs[k] ?? null; }
  removeAttribute(k) { delete this.attrs[k]; }
  addEventListener(type, fn) { this.on[type] = fn; }
  append(...xs) { for (const x of xs.flat()) { if (x == null || x === false) continue; const node = x instanceof El || x instanceof Text ? x : new Text(String(x)); node.remove(); node.parentNode = this; this.kids.push(node); } }
  replaceChildren(...xs) { for (const k of [...this.kids]) k.remove(); this.append(...xs); }
  insertBefore(node, ref) { if (node === ref) return; node.remove(); const i = this.kids.indexOf(ref); this.kids.splice(i < 0 ? this.kids.length : i, 0, node); node.parentNode = this; }
  before(node) { this.parentNode?.insertBefore(node, this); }
  remove() { detach(this); }
  focus() { if (!this.disabled) document.activeElement = this; }
  getBoundingClientRect() { return { left: 0, width: 240 }; }
  contains(el) { return el === this || this.children.some(k => k.contains(el)); }
  get dataset() { return Object.fromEntries(Object.entries(this.attrs).filter(([k]) => k.startsWith('data-')).map(([k, v]) => [k.slice(5).replace(/-(.)/g, (_, c) => c.toUpperCase()), v])); }
  set dataset(v) { Object.defineProperty(this, 'dataset', { value: v }); }
  // Comma lists of selectors made of tag, .class, #id, [attribute] and
  // [attribute=value], also one inside another ("ul li").
  // As in a browser, :focus-visible is the focus of someone at the keyboard.
  matches(s) {
    const one = x => x === ':focus-visible' ? document.activeElement === this && !document.pointer
      : x.match(/^[\w-]+|[.#][\w-]+|\[[^\]]+\]/g).every(p => {
        if (p[0] === '.') return this.className.split(/\s+/).includes(p.slice(1));
        if (p[0] === '#') return this.attrs.id === p.slice(1);
        if (p[0] !== '[') return this.tag === p;
        const [name, value] = p.slice(1, -1).split('=');
        return Object.hasOwn(this.attrs, name) && (value === undefined || this.attrs[name] === value.replaceAll('"', ''));
      });
    return s.split(',').some(x => { const path = x.trim().split(/\s+/), own = path.pop(); return one(own) && (!path.length || !!this.parentNode?.closest(path.join(' '))); });
  }
  closest(s) { for (let e = this; e; e = e.parentNode) if (e.matches(s)) return e; return null; }
  querySelector(s) { return this.querySelectorAll(s)[0] || null; }
  querySelectorAll(s) { return this.children.flatMap(k => [...(k.matches(s) ? [k] : []), ...k.querySelectorAll(s)]); }
}
export function installDom() {
  const previous = globalThis.document;
  globalThis.document = { createElement: tag => new El(tag), createElementNS: (ns, tag) => new El(tag, ns), activeElement: null };
  return () => { globalThis.document = previous; };
}
export function snapshot(peers = { peer_a: [1, 3] }) {
  const entries = Object.fromEntries(Object.entries(peers).map(([id, values]) => { const buckets = Array.from({ length: 60 }, (_, i) => values[i] || 0), messages = buckets.reduce((a, b) => a + b, 0); return [id, { messages, messages_per_minute: messages / 60, buckets }]; }));
  const buckets = Array.from({ length: 60 }, (_, i) => Object.values(entries).reduce((sum, p) => sum + p.buckets[i], 0)), messages = buckets.reduce((a, b) => a + b, 0);
  return { now: '2026-11-09T12:00:30.000Z', window_start: '2026-11-09T11:00:30.000Z', window_end: '2026-11-09T12:00:30.000Z', bucket_seconds: 60, messages, messages_per_minute: messages / 60, active_peers: Object.entries(entries).filter(([id, p]) => id.startsWith('peer_') && p.messages).length, buckets, peers: entries };
}
export const peer = (id, name = id) => ({ peer: { peer_id: id, name, kind: 'session', presence: 'unknown', reachability: 'unknown' }, routes: [] });
