// DOM helpers. Peer-supplied strings become text nodes and attribute values
// here; nothing in the UI parses a string into markup (PROTOCOL §14.2). Text
// and the attributes a reader sees or hears pass through clean(), so a control
// or bidi override in a peer's name cannot reorder the words around it.
import { clean, idParts } from './format.js';
import { peerHref } from './peer-model.js';

const SHOWN_ATTRS = ['title', 'aria-label', 'placeholder', 'alt', 'label'];

// attrs: `class`, `text` (textContent), on<event> listeners, or an attribute.
// null, undefined and false leave an attribute off.
export function h(tag, attrs, ...kids) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k === 'class') el.className = v;
    else if (k === 'text') el.textContent = clean(v);
    else if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
    else if (SHOWN_ATTRS.includes(k)) el.setAttribute(k, clean(v));
    else el.setAttribute(k, v === true ? '' : v);
  }
  for (const c of kids.flat()) {
    if (c === null || c === undefined || c === false) continue;
    el.append(typeof c === 'string' ? clean(c) : c);
  }
  return el;
}

// ctx supplies nameOf and kindOf. The tint is a hash of the id, so a peer keeps
// its colour across renames. With ctx.avatars (avatar-model.js) and
// ctx.avatarOf(id) naming a hash, the peer's image replaces the letter once
// its bytes arrive; the letter stays while it loads and whenever it fails. An
// element still on the page then takes the image from a later fetch.
export function avatar(id, ctx) {
  const name = ctx.nameOf(id) || '?', kind = ctx.kindOf(id);
  let x = 0;
  for (const c of id || '') x = (x * 31 + c.charCodeAt(0)) >>> 0;
  const letter = name[0].toUpperCase();
  const el = h('div', { class: 'av ' + (kind === 'operator' ? 'op' : 'k' + (x % 6)), text: letter, 'aria-hidden': 'true' });
  const cache = ctx.avatars, hash = cache && ctx.avatarOf ? ctx.avatarOf(id) : null;
  if (!hash) return el;
  const show = st => {
    if (st.state !== 'ok') {
      if (st.ready) st.ready.then(() => { if (el.isConnected || st.state === 'loading') show(cache.state(id, hash)); });
      return;
    }
    const img = h('img', { src: st.url, alt: '', decoding: 'async', draggable: 'false' });
    img.addEventListener('error', () => { cache.broken(hash); el.classList.remove('pic'); el.textContent = letter; });
    el.classList.add('pic');
    el.replaceChildren(img);
  };
  show(cache.state(id, hash));
  return el;
}

export function chip(text, tone) {
  return h('span', { class: 'chip' + (tone ? ' ' + tone : ''), text });
}

const topDialog = () => [...document.querySelectorAll('dialog[open]')].pop();

// An open modal dialog leaves the rest of the page inert: under its backdrop
// and not read out. So the toast sits inside it, and is a popover there, as a
// dialog may clip or filter what it holds. It is back on the page a task after
// the dialog closes, or leaves the page without closing, which sends no event.
// seatToast answers whether it moved.
let toastEl = null, toastTimer = 0, removal = null;
const reseat = () => { seatToast(toastEl); };
function seatToast(el) {
  const dialog = topDialog(), host = dialog || document.body;
  if (el.parentNode === host) return false;
  if (!el.classList.contains('on')) el.textContent = '';
  if (removal) removal.disconnect();
  el.removeAttribute('popover');
  host.append(el);
  if (dialog) {
    el.setAttribute('popover', 'manual');
    if (el.showPopover) el.showPopover();
    dialog.addEventListener('close', reseat);
    removal = new MutationObserver(reseat);
    removal.observe(dialog.parentNode, { childList: true });
  }
  return true;
}

// Screen readers announce a change in a live region they know, not one that
// arrives with its words.
const SEAT_MS = 100;
export function toast(msg, bad) {
  // A closed dialog may have just left the page with the toast in it.
  const el = toastEl = document.getElementById('toast') || toastEl;
  const say = () => {
    el.textContent = clean(msg);
    el.className = 'on' + (bad ? ' bad' : '');
    toastTimer = setTimeout(() => { el.className = bad ? 'bad' : ''; }, bad ? 6000 : 2500);
  };
  clearTimeout(toastTimer);
  // A dialog that opens later takes the toast in.
  document.addEventListener('toggle', reseat, true);
  if (!seatToast(el)) { say(); return; }
  el.textContent = '';
  el.className = '';
  toastTimer = setTimeout(say, SEAT_MS);
}

// For keydown on a button: Enter clicks again and again while it is held, also
// on a button that takes the focus meanwhile. Only the first press counts.
export const pressOnce = e => { if (e.repeat && e.key === 'Enter') e.preventDefault(); };

// Two clicks within ms confirm; otherwise the button falls back to label.
export function confirmButton(label, confirmLabel, onConfirm, ms = 3000) {
  let timer = 0;
  const btn = h('button', { type: 'button', class: 'btn', text: label, onkeydown: pressOnce });
  const disarm = () => {
    clearTimeout(timer);
    timer = 0;
    btn.textContent = label;
    btn.classList.remove('armed');
  };
  btn.addEventListener('click', () => {
    if (timer) { disarm(); onConfirm(); return; }
    btn.textContent = confirmLabel;
    btn.classList.add('armed');
    timer = setTimeout(disarm, ms);
  });
  return btn;
}

// idText shows an id as short() does (peer_…X6Z8B) but keeps the whole id in
// the text: the middle is a zero-size run (.idv .im) and the ellipsis is CSS
// generated content, which is never selected or copied. So any selection, a
// drag across a table row or select-all, copies the full id with no "…", and
// find-in-page matches it. user-select: all makes one click select the id.
export function idText(id, cls) {
  const p = idParts(id);
  return h('span', { class: 'idv' + (cls ? ' ' + cls : ''), title: id || null, translate: 'no' },
    h('span', { class: 'ih', text: p.head }),
    p.mid ? h('span', { class: 'im', text: p.mid }) : null,
    p.mid ? h('span', { class: 'it', text: p.tail }) : null);
}

// copyText puts text on the clipboard. The async Clipboard API needs a secure
// context, and a hub on the LAN is plain http, so a hidden textarea and
// execCommand stand in. An open dialog leaves the rest of the page inert, so
// the textarea goes inside it. execCommand answers true with nothing selected,
// so the copy counts only if the textarea took focus. Focus goes back after.
export async function copyText(text) {
  try {
    if (window.isSecureContext && navigator.clipboard && navigator.clipboard.writeText) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch { /* fall through to the textarea */ }
  const back = document.activeElement;
  const ta = h('textarea', { class: 'copybuf', readonly: true, 'aria-hidden': 'true', tabindex: '-1' });
  ta.value = text;
  const dialog = (back && back.closest && back.closest('dialog[open]')) || topDialog();
  (dialog || document.body).append(ta);
  ta.focus({ preventScroll: true });
  ta.select();
  let ok = false;
  try { ok = document.activeElement === ta && document.execCommand('copy'); } catch { ok = false; }
  ta.remove();
  if (back && back.focus) back.focus();
  return ok;
}

// copyButton copies text; it shows a check for a moment once it has. what
// names the thing for the label ("Copy peer id").
export function copyButton(text, what = 'id') {
  const label = 'Copy ' + what;
  let timer = 0;
  const btn = h('button', { type: 'button', class: 'cpy', title: label, 'aria-label': label });
  btn.addEventListener('click', async e => {
    e.preventDefault();
    e.stopPropagation();
    const ok = await copyText(text);
    clearTimeout(timer);
    if (!ok) { toast('Could not copy. Select the id and copy it instead.', true); return; }
    btn.classList.add('done');
    btn.setAttribute('aria-label', 'Copied');
    btn.title = 'Copied';
    timer = setTimeout(() => { btn.classList.remove('done'); btn.setAttribute('aria-label', label); btn.title = label; }, 1500);
  });
  return btn;
}

// idCopy is idText with its copy button, shown on hover or keyboard focus.
// Never put it inside a link: use idText there.
export function idCopy(id, what, cls) {
  if (!id) return idText(id, cls);
  return h('span', { class: 'idc' }, idText(id, cls), copyButton(id, what));
}

// peerLink names a peer and opens #peer/<id>. Inside another link (an inbox
// row, a sidebar row) an <a> cannot nest, so nested gives a span that the
// shell's one click handler routes (app.js); the row stays one tab stop, and
// the peer stays a link everywhere else. text defaults to the peer's name.
export function peerLink(id, text, { nested = false, cls = '' } = {}) {
  const href = peerHref(id);
  const label = text === undefined || text === null ? id || '?' : text;
  const c = 'plink' + (cls ? ' ' + cls : '');
  if (!href) return h('span', { class: cls || null, text: label });
  const title = label === id ? id : label + ' · ' + id;
  return nested
    ? h('span', { class: c, 'data-peer': id, title, text: label })
    : h('a', { class: c, href, title, text: label });
}

// put makes nodes the children of box, in order. A node that stays in place is
// never detached: removing or moving a focused one takes its focus away.
export function put(box, nodes) {
  const keep = new Set(nodes);
  for (const old of [...box.childNodes]) if (!keep.has(old)) old.remove();
  nodes.forEach((node, i) => {
    const at = box.childNodes[i] || null;
    if (at === node) return;
    if (box.moveBefore && node.parentNode === box) box.moveBefore(node, at);
    else box.insertBefore(node, at);
  });
}

const controls = box => [...box.querySelectorAll('a, button, input, select, [tabindex]')];
const rowsOf = box => [...box.querySelectorAll('[data-row]')];
const rowId = row => row.getAttribute('data-row');
// Controls with one key do the same thing. A copy button's id is the text
// beside it, as its label changes once used.
const controlKey = el => el.localName + ' ' + (el.getAttribute('href') || el.getAttribute('data-dly') || (el.classList.contains('cpy') ? el.parentNode.textContent : el.getAttribute('aria-label') || el.textContent));

// spot describes a control in box well enough to find its replacement.
function spot(box, el) {
  let row = el.closest('[data-row]');
  if (row === box || !box.contains(row)) row = null;
  const near = controls(row || box), key = controlKey(el);
  return { el, key, keyboard: el.matches(':focus-visible'), nth: near.filter(e => controlKey(e) === key).indexOf(el), nthOfTag: near.filter(e => e.localName === el.localName).indexOf(el), row: row && rowId(row), rows: row ? rowsOf(box).map(rowId) : [] };
}
// The control itself, else the same one in its rebuilt row, else its like in
// the next row that is still there, or the one before. A button has no like
// there: it would act on that row, for a key pressed about this one. Nor has a
// control used with the mouse, or Space would tick that row, not scroll.
function find(box, at) {
  if (box.contains(at.el)) return at.el;
  const same = scope => { const all = controls(scope).filter(e => controlKey(e) === at.key); return all[at.nth] || all.at(-1); };
  if (at.row === null) return same(box);
  const rows = new Map(rowsOf(box).map(r => [rowId(r), r])), i = at.rows.indexOf(at.row);
  const row = rows.get([at.row, ...at.rows.slice(i + 1), ...at.rows.slice(0, i).reverse()].find(id => rows.has(id)));
  if (!row || (rowId(row) !== at.row && !at.keyboard)) return null;
  if (rowId(row) !== at.row && at.el.localName === 'button') return controls(row).find(e => e.localName !== 'button');
  const like = controls(row).filter(e => e.localName === at.el.localName);
  return (rowId(row) === at.row && same(row)) || like[at.nthOfTag] || like.at(-1);
}

// keepFocus runs draw, which changes nodes inside box, and leaves keyboard
// focus where it was (find). Rows are elements with a data-row id. fallback,
// given the control and whether the keyboard focused it, names what takes the
// focus when nothing is left to hold it. While busy, a control that draw
// disabled is focused again by the draw that enables it, unless focus has gone
// elsewhere by then.
const waiting = new WeakMap(); // box → the spot of its disabled control
export function keepFocus(box, draw, fallback = null, busy = !fallback) {
  const free = el => !el || el === document.body;
  const active = document.activeElement;
  const at = free(active) ? waiting.get(box) : active !== box && box.contains(active) ? spot(box, active) : null;
  waiting.delete(box);
  draw();
  const now = document.activeElement;
  if (!at || (!free(now) && now !== at.el)) return;
  let to = find(box, at);
  if (to && to.disabled && busy) { waiting.set(box, at); return; }
  if (!to || to.disabled || to.closest('[hidden]')) to = fallback && fallback(at.el, at.keyboard);
  if (to && to !== now) to.focus({ preventScroll: true });
}

export function setText(el, text) { if (el.textContent !== clean(text)) el.textContent = clean(text); }

// sign is what a drawn node shows, as text to compare. An element with
// data-live holds only text that moves by itself, such as an age: its words
// and title stay out of the comparison and are collected to update in place.
function sign(node, live) {
  if (!node.attributes) return JSON.stringify(node.textContent);
  const moving = node.getAttribute('data-live') !== null;
  if (moving) live.push(node);
  const attrs = [...node.attributes].filter(a => !moving || a.name !== 'title').map(a => a.name + '=' + JSON.stringify(a.value));
  return '<' + node.localName + ' ' + attrs.join(' ') + '>' + (moving ? '' : [...node.childNodes].map(n => sign(n, live)).join('')) + '</>';
}

// redraw makes kids, drawn afresh, the content of box, but keeps each node it
// drew there before that shows the same. Comparing what is drawn covers every
// name in it, whichever resource the name came from. A kept node keeps its
// listeners, so they may use only what it shows. own are nodes the caller
// keeps and updates itself; they follow the kids. focus is keepFocus's
// fallback and busy.
const last = new WeakMap(); // box → the kids drawn there: { key, node, live }
export function redraw(box, kids, own = [], ...focus) {
  const before = [...(last.get(box) || [])];
  const now = kids.map(node => {
    const live = [], key = sign(node, live), i = before.findIndex(k => k.key === key);
    if (i < 0) return { key, node, live };
    const [kept] = before.splice(i, 1);
    live.forEach((el, n) => {
      const old = kept.live[n], title = el.getAttribute('title') || '';
      setText(old, el.textContent);
      if ((old.getAttribute('title') || '') !== title) old.setAttribute('title', title);
    });
    return kept;
  });
  last.set(box, now);
  keepFocus(box, () => put(box, [...now.map(k => k.node), ...own]), ...focus);
}
