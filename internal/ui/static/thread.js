// One thread: history with receipts, spilled text and inline approvals, and
// the reply composer. ctx.threadId names the thread (see app.js). The pure
// rules live in thread-model.js; reading (per-message read receipts as the
// operator sees each unread message) in thread-read.js.
import { answerBody, countdown } from './approvals.js';
import { createAttachments } from './attach.js';
import { blobView, nextExpiry, sendRefusal } from './attach-model.js';
import { avatar, confirmButton, h, idText, peerLink } from './dom.js';
import { ago, bytes, clean, deltaLabel, deltaTitle, fullWhen, kindShort, kindTitle, plural, short, title, when } from './format.js';
import { markdown } from './md.js';
import { markPriority, prioritySeg } from './prio.js';
import { createReactions } from './react.js';
import { DELIVERY_STATE } from './store.js';
import { budgetBanner, budgetOut, canShowFull, clientLabel, clientSuspect, excerpt, FULL_TEXT_CAP, GROK_QUOTA_DETAIL, INITIAL_PRIORITY, items, nextDivider, opening, replyKey, replyPriority, replyPriorityLocked, replyQuotaNote, replySig, sendError, SPILL_BYTES, TEXT_CAP, unreadOf } from './thread-model.js';
import { createReader, enough } from './thread-read.js';
import { createThumbs } from './thumbs.js';

const PAGE = 200, MAX_MESSAGES = 10000, PIN_SLACK = 80;
// Observer steps: every 5%, geometric below, so even a message hundreds of
// views tall reports once it fills 60% of the view.
const STEPS = [0, ...Array.from({ length: 13 }, (_, i) => 0.002 * 1.5 ** i), ...Array.from({ length: 20 }, (_, i) => (i + 1) / 20)];
const enc = new TextEncoder();
// drafts: thread id -> what its reply box held when the view closed: the text,
// and for a reply that failed to send what a retry under its key needs. failed
// holds replies refused after their view closed, oldest first. Files are never
// kept. All of it lives only in this module, never in browser storage.
const drafts = new Map();
let failed = [];
let era = 0; // changes at sign-out, so a late failure is not kept for the next sign-in
let takeFailed = () => {}; // the open view's: fills its box from failed while it is empty
let written = () => false; // the open view's: whether its reply box holds text or a file
const flying = new Set(); // replies without an answer, also of a view that closed
export function forgetDrafts() { drafts.clear(); failed = []; flying.clear(); era++; }
// unsent reports whether a reload of the page would lose a reply.
export const unsent = () => !!([...drafts.values()].some(d => d.text) || failed.length || flying.size || written());
const sentence = s => s.replace(/\.?$/, '.');
const FILES_GONE = ' Its files were not kept: attach them again.';

function randKey() {
  const b = crypto.getRandomValues(new Uint8Array(16));
  return 'ui-' + [...b].map(x => x.toString(16).padStart(2, '0')).join('');
}

// loadMessages returns the thread's messages and, from the operator's pages'
// hosted_blobs (PROTOCOL §2.8), message id -> the hashes the hub hosts for
// it; hosted is null when a page did not say, so thumbnails keep the
// declared-only rule. states is every page's blob_states (R2 blob id ->
// available/expired/purged/unavailable), the hub's projection on its clock.
// Given an earlier result it fetches only what follows and adds that to it.
// cut: the thread goes on past MAX_MESSAGES, where this stops.
async function loadMessages(api, id, had) {
  if (had && had.cut) return had;
  const messages = had ? [...had.messages] : [], states = new Map(had && had.states);
  let after = had && had.messages[had.messages.length - 1].message_id, hosted = had ? had.hosted && new Map(had.hosted) : new Map();
  let cut = false;
  while (!cut) {
    const page = await api.messages(id, { limit: PAGE, after });
    messages.push(...(page.messages || []));
    const bs = page.blob_states;
    if (bs && typeof bs === 'object') for (const [blobId, st] of Object.entries(bs)) if (st && typeof st === 'object') states.set(blobId, st);
    const hb = page.hosted_blobs;
    if (hb && typeof hb === 'object' && hosted) {
      for (const [msgId, shas] of Object.entries(hb)) if (Array.isArray(shas)) hosted.set(msgId, new Set(shas));
    } else {
      hosted = null;
    }
    cut = messages.length > MAX_MESSAGES || (messages.length === MAX_MESSAGES && !!page.next_after);
    if (!page.next_after || !(page.messages || []).length) break;
    after = page.next_after;
  }
  if (messages.length > MAX_MESSAGES) messages.length = MAX_MESSAGES;
  return had && !cut && messages.length === had.messages.length ? had : { messages, hosted, states, cut };
}

// r2Chip: an R2 attachment in a message. Never a thumbnail (its bytes are
// fetched only to be saved, from the Files panel); its line says how long it
// lives by its recorded class, and a pending checksum is never shown verified.
function r2Chip(att, v) {
  return h('span', { class: 'att r2 s-' + v.state + (v.verified ? '' : ' unv'), title: (att.sha256 || '') + ' · ' + v.trust, 'data-blob': att.blob_id },
    h('span', { class: 'nm', text: att.name || att.media_type || 'attachment' }),
    h('span', { class: 'sz', text: bytes(att.size) }),
    v.label ? h('span', { class: 'ret', text: v.label }) : null,
    !v.verified && v.state === 'available' ? h('span', { class: 'unv-tag', text: 'unverified' }) : null);
}

async function loadMatrix(api, id) {
  const out = { recipients: [], rows: [], cut: false };
  let after;
  while (!out.cut) {
    const page = await api.matrix(id, { limit: PAGE, after });
    for (const r of page.recipients || []) if (!out.recipients.includes(r)) out.recipients.push(r);
    out.rows.push(...(page.rows || []));
    if (!page.next_after || !(page.rows || []).length) break;
    out.cut = out.rows.length >= MAX_MESSAGES;
    after = page.next_after;
  }
  return out;
}

function jobBox(m) {
  const box = (k, ...rest) => h('div', { class: 'box' }, h('span', { class: 'k', text: k + ' ' }), ...rest);
  if (m.approval_response) return box('decision', m.approval_response.decision + (m.approval_response.reason ? ' · ' + m.approval_response.reason : ''));
  if (m.job_request) return box('job', m.job_request.operation + ' · ' + m.job_request.job_key);
  if (m.job_status) return box('job', idText(m.job_status.job_id), ' ', h('span', { class: 'js ' + m.job_status.state, text: m.job_status.state }), ' · sequence ' + m.job_status.sequence);
  return null;
}

export function mount(root, ctx) {
  const { api, store, me, nameOf, kindOf, toast, threadId } = ctx;
  const tag = 'thread:' + threadId, mountEra = era;
  // Three views share the thread's tag; each says which events it can skip.
  // A new message only adds to the history. Anything else (a reaction, an
  // expired file, an outage) can change old messages, so it is read again.
  const history = store.resource(tag, async causes => {
    const had = history.get();
    if (had && had.messages.length && [...causes].every(c => c === 'delivery')) {
      try { return await loadMessages(api, threadId, had); } catch (e) { if (e.code !== 'not_in_thread') throw e; }
    }
    return loadMessages(api, threadId);
  }, { ignore: DELIVERY_STATE });
  // The shell loads the detail for the tab's title and shares it.
  const detail = ctx.threadDetail || store.resource(tag, () => api.thread(threadId), { ignore: DELIVERY_STATE });
  // A message between other peers is no event to the operator: the matrix, which
  // receipts and acks reload, is where it first shows. The history and the
  // detail then load too if they lack it, unless they are loading already. A
  // message to or from the operator has its own event on the way.
  const matrix = store.resource(tag, async () => {
    const out = await loadMatrix(api, threadId), last = out.rows[out.rows.length - 1];
    if (!gone && last && last.sender !== me && !(last.cells || []).some(c => c.recipient === me)) {
      if (!history.loading() && history.get() && !msgs().some(m => m.message_id === last.message_id)) history.reload('delivery');
      if (!detail.loading() && detail.get()?.row?.last_message_at < last.created_at) detail.reload('delivery');
    }
    return out;
  }, { afterAck: true });
  const scroller = root.closest('main') || root;
  const S = {
    replyTo: null,          // null picks a default; '' is an explicit thread-level reply
    prio: INITIAL_PRIORITY,
    prioManual: false,      // a click on the control; directory updates must not overwrite it
    pending: null,          // unsent reply: keeps its idempotency_key across retries
    sending: false,
    sent: '',               // the box as the reply in flight left it; other text is the next draft
    banner: null,           // { kind, text } from the last failed send
    answering: new Set(),   // approval ids with a response in flight
    answered: new Map(),    // approval id -> decision this client sent
    closed: new Set(),      // approval ids the hub called closed (422 approval_closed)
    expired: new Set(),     // approval ids whose countdown reached zero here
    full: new Map(),        // message id -> { state: loading|ok|error, text }
    flash: '',
    pinned: true,
    divider: null,          // message id the New divider sits above, or null
  };
  // kept: message id -> { el, key, rc, ticks, agos } for each message in the
  // page. A draw rebuilds only a message whose key changed (rc is its receipt
  // line's own key): taking a node out loses its focus, text selection and
  // inner scroll. ticks (live approval countdowns) and agos (relative times)
  // are what the one-second tick refreshes in it.
  let gone = false, kept = new Map();
  // Reply attachments: an upload's change draws again.
  const atts = createAttachments({ api, onChange: () => render(), now: () => store.hubNow() });
  // An image that arrives changes its own node (thumbs.js), no message's key.
  const thumbs = createThumbs({ api, scroller, onResize: above => { if (S.pinned) toBottom(); else if (above) scrolls().scrollTop += above; } });
  // R2 references for the Files panel beside this thread (thread-aside.js):
  // blob id -> { att, state } from the loaded history. Messages carry the
  // recorded class, deadline and trust; the hub's projection says the rest.
  const refSubs = new Set();
  let refs = new Map(), expiryTimer = 0;
  ctx.blobRefs = { get: () => refs, loaded: () => !!history.get(), subscribe: fn => { refSubs.add(fn); return () => refSubs.delete(fn); } };
  const stateOf = blobId => ((history.get() || {}).states || new Map()).get(blobId) || null;
  function collectRefs() {
    const next = new Map();
    for (const m of msgs()) for (const a of m.attachments || []) if (a && a.blob_id) next.set(a.blob_id, { att: a, state: stateOf(a.blob_id) });
    refs = next;
    for (const fn of [...refSubs]) fn();
  }
  // scheduleExpiry redraws at the earliest recorded deadline, then asks the
  // hub again: a chip turns expired on time even before the hub's ticker.
  function scheduleExpiry() {
    clearTimeout(expiryTimer);
    const now = store.hubNow();
    const at = nextExpiry([...refs.values()].map(r => blobView(r.att, r.state, now)), now);
    if (at === null) return;
    expiryTimer = setTimeout(() => { if (gone) return; render(); for (const fn of [...refSubs]) fn(); store.invalidate(tag); }, Math.min(at - now + 250, 6 * 3600 * 1000));
  }
  // Reaction chips and the picker; a reaction's event reloads the thread too.
  const R = createReactions({ api, me, nameOf, onDone: () => store.invalidate(tag), toast });

  const summary = () => ((ctx.threads.get() || {}).threads || []).find(t => t.thread_id === threadId);
  const thread = () => { const d = detail.get(); return (d && d.row && d.row.thread) || summary() || null; };
  const msgs = () => (history.get() || {}).messages || [];
  const cut = () => !!((history.get() || {}).cut || (matrix.get() || {}).cut);
  // hostedOf is the history page's word on one attachment: true, false, or
  // undefined when the hub did not say.
  const hostedOf = (msgId, sha) => {
    const hosted = (history.get() || {}).hosted;
    return hosted ? !!(hosted.get(msgId) || new Set()).has(sha) : undefined;
  };

  function lastFromOther(list) {
    for (let i = list.length - 1; i >= 0; i--) if (list[i].sender !== me && list[i].sender !== 'hub') return list[i].message_id;
    return list.length ? list[list.length - 1].message_id : '';
  }

  // Reading (CoS unread ruling): open at the first unread under New; each
  // unread message gets its own read receipt once seen (thread-read.js), never
  // a mark-all. A thread whose first message is unread (an agent's new
  // thread) has that message read on open, without the dwell. Sidebar counts
  // follow the receipts via the hub's events.
  // A modal (image viewer, matrix, invite) hides the thread: nothing is seen under it.
  const active = () => document.visibilityState === 'visible' && document.hasFocus() && !document.querySelector('dialog[open]');
  const styled = on => id => { const el = document.getElementById('m-' + id); if (el) el.classList.toggle('unread', on); };
  const reader = createReader({ api, active, onSeen: styled(false), onLost: styled(true) });
  // opened: the first full snapshot placed the view; considered: unread
  // messages already placed, so any other is a live arrival.
  let unread = [], opened = false, considered = new Set();
  // Mark thread read: the operator's explicit choice (a second click), the
  // one way this view marks a whole thread. Opening never does. The node is
  // kept across header redraws so a run keeps its focus.
  let readBusy = false, readArmed = 0;
  const readBtn = h('button', { type: 'button', class: 'btn thread-read-all', text: 'Mark thread read' });
  const readDisarm = () => { clearTimeout(readArmed); readArmed = 0; readBtn.classList.remove('armed'); if (!readBusy) readBtn.textContent = 'Mark thread read'; };
  readBtn.addEventListener('click', async () => {
    if (readBusy) return;
    if (!readArmed) { readBtn.textContent = 'Confirm mark read'; readBtn.classList.add('armed'); readArmed = setTimeout(readDisarm, 3000); return; }
    readDisarm();
    readBusy = true;
    readBtn.setAttribute('aria-disabled', 'true');
    readBtn.textContent = 'Marking…';
    try {
      const r = await api.readThread(threadId);
      if (gone) return;
      toast(r && r.marked ? 'Marked ' + r.marked + ' read.' : 'Nothing unread.');
      store.invalidate('inbox', tag);
    } catch (e) {
      if (!gone) toast('Could not mark the thread read' + (e && e.code ? ' (' + e.code + ')' : '') + '. Try again.', true);
    } finally {
      readBusy = false;
      readBtn.removeAttribute('aria-disabled');
      readBtn.textContent = 'Mark thread read';
    }
  });
  const onActive = () => { reader.activeChanged(); if (io) observe(); };
  const onVisible = () => {
    onActive();
    if (document.visibilityState !== 'visible') return;
    tick(); // relative times caught up at once, not on the next second
  };

  // The observer's view is the viewport less the composer floating over its
  // bottom (nothing under it is seen); rebuilt when the composer resizes.
  let io = null, ioQueued = false, watched = new Set();
  function onIntersect(entries) {
    for (const e of entries) {
      const el = e.target;
      if (!el.isConnected || !el.id.startsWith('m-')) continue;
      const root = e.rootBounds, view = root ? root.height : innerHeight;
      const middle = root ? (root.top + root.bottom) / 2 : innerHeight / 2;
      const rootTop = root ? root.top : 0;
      reader.view(el.id.slice(2), {
        intersecting: e.isIntersecting,
        enough: e.isIntersecting && enough(e.intersectionRatio, e.intersectionRect.height, view),
        above: e.boundingClientRect.bottom <= middle,
        // The top has left the root, so only a tail can still be in view.
        pastTop: e.boundingClientRect.top < rootTop - 0.5,
      });
    }
  }
  function observe() {
    if (io) io.disconnect();
    io = new IntersectionObserver(onIntersect, { threshold: STEPS, rootMargin: '0px 0px -' + Math.round(comp.offsetHeight) + 'px 0px' });
    watched = new Set();
    watch();
  }
  // watch observes the unread messages not yet seen; the others need nothing.
  function watch() {
    if (!io) return;
    const next = new Set();
    for (const u of unread) {
      const e = !reader.seen(u.message_id) && kept.get(u.message_id);
      if (e) next.add(e.el);
    }
    for (const el of watched) if (!next.has(el)) io.unobserve(el);
    for (const el of next) if (!watched.has(el)) io.observe(el);
    watched = next;
  }
  const coverChanged = () => {
    if (ioQueued) return;
    ioQueued = true;
    requestAnimationFrame(() => { ioQueued = false; if (!gone) { observe(); thumbs.sync(); } });
  };

  async function send(ta, btn) {
    if (S.sending || !atts.ready()) return;
    const files = atts.toAttachments();
    // The chips this request carries: ready() means every chip is done, and a
    // file added while it is in flight is not among them, so it stays.
    const carried = atts.items().map(it => it.id);
    // Empty text sends when attachments carry the message.
    const text = (ta.value.trim() || !files.length) ? ta.value : '';
    if (!text.trim() && !files.length) return;
    if (enc.encode(text).length > TEXT_CAP) {
      S.banner = { kind: 'error', text: 'payload_too_large: the message is over 64 KiB' };
      render();
      return;
    }
    const refusal = sendRefusal(atts.items(), text);
    if (refusal) {
      S.banner = { kind: 'error', text: refusal };
      render();
      return;
    }
    // Choose again before minting. An unchanged draft keeps the captured
    // priority and key; an edit after a 503 does not.
    const submitted = ta.value, draft = { ...syncPriority(), prioManual: S.prioManual };
    S.pending = replyKey(S.pending, draft, randKey);
    const body = { idempotency_key: S.pending.key, thread_id: threadId, priority: draft.prio, content: { text: draft.text } };
    if (draft.replyTo) body.in_reply_to = draft.replyTo;
    if (draft.files.length) body.attachments = draft.files;
    S.sending = true;
    flying.add(S);
    S.sent = submitted;
    S.banner = null;
    btn.disabled = true;
    render();
    try {
      const r = await api.send(body);
      S.pending = null;
      // The editable composer may already hold the next message.
      if (ta.value === submitted) ta.value = '';
      atts.clear(carried);
      counter(ta);
      if (S.replyTo === draft.replyTo) S.replyTo = null;
      S.pinned = true;
      toast(r.spilled ? 'Sent (spilled into message.md)' : 'Sent');
      store.invalidate(tag, 'threads', 'inbox');
    } catch (e) {
      if (e.status === 401) return;
      const err = sendError(e);
      if (!err.keepKey) S.pending = null;
      if (err.kind === 'budget') store.invalidate(tag, 'threads'); // refresh the stale budget
      // The text and the chips stay on every failure. With another draft in the box
      // the reply waits as a late one does, unless its own chips are still there.
      const other = (ta.value.trim() && !ta.value.startsWith(text)) || (!ta.value.trim() && atts.items().length > 0);
      if (gone || (other && !files.length)) {
        failedLate(draft, err);
        S.pending = null;
      } else {
        // Another target or priority may have been chosen for the next reply since.
        if (!ta.value.trim() || ta.value === submitted) {
          ta.value = text;
          counter(ta);
          Object.assign(S, { replyTo: draft.replyTo, prio: draft.prio, prioManual: draft.prioManual });
        }
        S.banner = err;
      }
    } finally {
      flying.delete(S);
      S.sending = false;
      btn.disabled = false;
      takeOldest();
      render();
    }
  }

  // keptReply is what stays of a reply without its box. One that failed keeps its
  // target and priority, and one that may have landed its key as well, so sending
  // it again unchanged is the same send. Without its files it is another reply,
  // and its banner says so (once: lost) until it is sent.
  function keptReply({ text, files, replyTo, prio, prioManual }, pending, banner) {
    if (files.length) return { text, banner: banner && !banner.lost ? { ...banner, text: sentence(banner.text) + FILES_GONE, lost: true } : banner };
    return { text, banner, pending, ...((pending || banner) && { sent: { replyTo, prio, prioManual } }) };
  }

  // failedLate: the view closed, or other text took the box, while this reply was
  // in flight, so its text is in no box. It waits for this thread's next empty one.
  function failedLate(draft, err) {
    const keep = era === mountEra && !!draft.text;
    toast('Reply not sent: ' + sentence(err.text) + (draft.files.length ? FILES_GONE : '') + (!keep ? '' : gone ? ' Its text is kept in its thread.' : ' Its text comes back after your next reply.'), true);
    if (!keep) return;
    failed.push({ threadId, ...keptReply(draft, S.pending, { ...err, text: 'This reply was not sent. ' + err.text }) });
    takeFailed();
  }

  function restore({ text, banner = null, pending = null, sent }) {
    const ta = comp.querySelector('textarea');
    ta.value = text;
    Object.assign(S, { banner, pending }, sent);
    syncPriority(); counter(ta); gate();
  }

  function takeOldest() {
    const i = failed.findIndex(d => d.threadId === threadId);
    if (i < 0 || gone || S.sending || comp.querySelector('textarea').value.trim() || atts.items().length) return;
    restore(failed.splice(i, 1)[0]);
  }

  async function answer(a, index) {
    if (S.answering.has(a.approval_id) || S.answered.has(a.approval_id) || S.closed.has(a.approval_id)) return;
    let body;
    try { body = answerBody({ ...a, thread_id: threadId }, index); } catch { return; }
    S.answering.add(a.approval_id);
    render();
    try {
      await api.send(body);
      S.answered.set(a.approval_id, body.approval_response.decision);
      toast('Answered: ' + body.approval_response.decision);
      store.invalidate(tag, 'inbox', 'threads');
    } catch (e) {
      if (e.status === 401) return;
      if (e.code === 'approval_closed') {
        // Review Focus 2: show it closed, never retry, never claim it landed.
        S.closed.add(a.approval_id);
        toast('Already closed', true);
        store.invalidate(tag, 'inbox');
      } else {
        toast(e.code + ': ' + e.message, true);
      }
    } finally {
      S.answering.delete(a.approval_id);
      render();
    }
  }

  async function showFull(id, att) {
    if (!canShowFull(att)) return;
    S.full.set(id, { state: 'loading' });
    render();
    let next;
    try {
      const blob = await api.blob(att.sha256);
      if (!blob || !/^text\//i.test(blob.type) || blob.size > FULL_TEXT_CAP) {
        next = { state: 'error', text: 'The hub returned ' + (blob ? (blob.type || 'untyped') + ', ' + bytes(blob.size) : 'nothing') + '; only text up to 1 MiB is shown.' };
      } else {
        next = { state: 'ok', text: await blob.text() };
      }
    } catch (e) {
      if (e.status === 401) return;
      next = { state: 'error', text: (e.code || 'error') + ': ' + e.message };
    }
    if (S.full.has(id)) S.full.set(id, next);
    render();
  }

  function jump(id) {
    const el = document.getElementById('m-' + id);
    if (!el) return;
    S.flash = id;
    // Unpin first: a render before the scroll event would snap back to the
    // bottom. onScroll re-pins once the operator returns there.
    S.pinned = false;
    el.classList.remove('flash');
    void el.offsetWidth; // restart the animation on a second click
    el.classList.add('flash');
    el.scrollIntoView({ block: 'center' });
  }

  function counter(ta) {
    const n = enc.encode(ta.value).length, el = comp.querySelector('.bytes');
    el.textContent = n > SPILL_BYTES ? bytes(n) + ' · spills to message.md' : n + ' / ' + SPILL_BYTES + ' B';
    el.className = 'bytes' + (n > TEXT_CAP ? ' over' : n > SPILL_BYTES ? ' spill' : '');
    fitHint(); // the byte count's width changes the hint's room
  }

  // gate: Send waits for every upload, and for a spill slot when the text is long.
  function gate() {
    const ta = comp.querySelector('textarea'), refusal = sendRefusal(atts.items(), ta.value);
    const btn = comp.querySelector('.send');
    btn.disabled = S.sending || !atts.ready() || !!refusal;
    btn.title = refusal || (!atts.ready() ? 'Waiting for attachments to finish or be removed' : '');
  }

  // fitHint keeps the composer bar on one row: the keyboard hint may wrap to two
  // lines at its · breaks, and is dropped (bar.tight) when even that would clip it.
  // Measured, not a width breakpoint, so the byte count, fonts and zoom all count.
  let fitQueued = false;
  function fitHint() {
    if (fitQueued) return;
    fitQueued = true;
    requestAnimationFrame(() => {
      fitQueued = false;
      const bar = comp && comp.querySelector('.composer .bar'), hint = bar && bar.querySelector('.hint');
      if (gone || !hint) return;
      bar.classList.remove('tight');
      const cs = getComputedStyle(hint), lh = parseFloat(cs.lineHeight) || parseFloat(cs.fontSize) * 1.35;
      const box = hint.getBoundingClientRect();
      const clipped = [...hint.children].some(s => { const r = s.getBoundingClientRect(); return r.right > box.right + 1 || r.left < box.left - 1; });
      if (cs.display === 'none' || hint.scrollHeight > lh * 2 + 1 || clipped) bar.classList.add('tight');
    });
  }

  function composer() {
    const ta = h('textarea', { 'aria-label': 'Reply', rows: '3' });
    const btn = h('button', { type: 'button', class: 'btn pri send', text: 'Send' });
    const pick = h('button', { type: 'button', class: 'btn attach', text: 'Attach', title: 'Attach files (or drop or paste them here)' });
    btn.addEventListener('click', () => send(ta, btn));
    ta.addEventListener('keydown', e => { if (e.key === 'Enter' && !e.shiftKey && !e.isComposing) { e.preventDefault(); send(ta, btn); } });
    ta.addEventListener('input', () => { syncPriority(); counter(ta); gate(); });
    const prio = prioritySeg(p => { S.prio = p; S.prioManual = true; render(); });
    // The Grok Bot note is its own line under the controls, outside .bar, so
    // the bar's one-row layout and keyboard hint are unchanged at every width.
    const quota = h('p', { class: 'qnote', id: 'r-quota', hidden: true });
    const quotaMore = h('span', { id: 'r-quota-more', hidden: true, text: GROK_QUOTA_DETAIL });
    const wrap = h('div', { class: 'wrap' },
      h('div', { class: 'join', hidden: true, text: 'You are not a participant in this thread. Sending adds you to it.' }),
      h('div', { class: 'to', hidden: true }, h('span'), h('button', { type: 'button', title: 'Reply to the thread instead', text: '×', onclick: () => { S.replyTo = ''; render(); } })),
      ta,
      atts.el,
      h('div', { class: 'bar' }, prio.el, h('span', { class: 'bytes', text: '0 / ' + SPILL_BYTES + ' B' }), h('span', { class: 'hint' }, h('span', { text: 'Drop or paste files' }), ' · ', h('span', { text: 'Enter to send' }), ' · ', h('span', { text: 'Shift+Enter for a new line' })), pick, btn),
      quota, quotaMore);
    atts.wire(wrap, ta, pick);
    new ResizeObserver(fitHint).observe(wrap);
    return h('div', { class: 'composer' }, h('div', { class: 'cbanner', role: 'alert', hidden: true }), wrap);
  }

  function approvalCard(a, ticks) {
    const local = S.closed.has(a.approval_id) ? 'closed' : S.answered.has(a.approval_id) ? 'answered' : '';
    const live = a.open && !local && !S.expired.has(a.approval_id);
    const card = h('div', { class: 'apr' + (live ? ' open' : ' shut') + (live && a.actionable ? ' act' : '') });
    card.append(h('div', { class: 'q', text: a.question }));
    const opts = h('div', { class: 'opts' });
    const buttons = [];
    if (live && a.actionable) {
      a.options.forEach((o, i) => {
        const b = h('button', { type: 'button', class: 'btn opt' + (i === 0 ? ' pri' : ''), 'data-focus': 'option-' + i, text: o, onclick: () => answer(a, i) });
        b.disabled = S.answering.has(a.approval_id);
        buttons.push(b);
        opts.append(b);
      });
    } else {
      for (const o of a.options) opts.append(h('span', { class: 'chip' + (o === (S.answered.get(a.approval_id) || a.decision) ? ' on' : ''), text: o }));
    }
    let state;
    if (local === 'closed') state = h('span', { class: 'st', text: 'closed' });
    else if (local === 'answered') state = h('span', { class: 'st', text: 'answered: ' + S.answered.get(a.approval_id) });
    else if (live) {
      state = h('span', { class: 'cd' });
      ticks.push({ el: state, approval: a, buttons });
    } else if (a.decision === 'expired' || S.expired.has(a.approval_id)) state = h('span', { class: 'st', text: 'expired' });
    else state = h('span', { class: 'st', text: a.decision ? 'closed: ' + a.decision : 'closed' });
    if (live && !a.actionable) opts.append(h('span', { class: 'ro', text: 'not addressed to you' }));
    opts.append(state);
    card.append(opts);
    return card;
  }

  // agoLabel is a message's relative time, refreshed by tick while the page
  // is visible; its title is the full local date and time.
  function agoLabel(iso, agos) {
    const el = h('time', { class: 'ago', datetime: iso, title: fullWhen(iso), text: ago(iso, store.hubNow()) });
    agos.push({ el, iso });
    return el;
  }

  function tick() {
    const now = store.hubNow();
    const all = [...kept.values()];
    if (document.visibilityState === 'visible') {
      for (const a of all.flatMap(e => e.agos)) {
        const s = ago(a.iso, now);
        if (a.el.textContent !== s) a.el.textContent = s;
      }
    }
    for (const t of all.flatMap(e => e.ticks)) {
      const c = countdown(t.approval.expires_at, now);
      if (c.expired) {
        t.el.textContent = 'expired';
        t.el.className = 'st';
        for (const b of t.buttons) b.disabled = true;
        if (!S.expired.has(t.approval.approval_id)) {
          S.expired.add(t.approval.approval_id);
          store.invalidate(tag, 'inbox');
        }
      } else {
        t.el.textContent = 'expires in ' + c.text;
        t.el.className = 'cd' + (c.urgent ? ' urgent' : '');
      }
    }
  }

  function systemLine(it) {
    const m = it.message;
    return h('div', { class: 'sys', id: 'm-' + m.message_id, title: (m.content && m.content.text) || '' },
      h('span', { text: it.text }),
      it.parent ? h('span', { class: 'of', text: it.parent.excerpt }) : null,
      h('span', { class: 't', text: when(m.created_at), title: m.created_at }));
  }

  function replyQuote(p) {
    const label = '↳ reply to ' + (p.sender ? nameOf(p.sender) : short(p.message_id));
    if (!p.loaded) {
      return h('div', { class: 'reply far', title: p.message_id + ' is not in the loaded history' },
        h('b', { text: label }), p.excerpt ? h('span', { text: p.excerpt }) : null);
    }
    const go = () => jump(p.message_id);
    return h('div', { class: 'reply', role: 'link', tabindex: '0', 'data-focus': 'quote', title: 'Show ' + p.message_id, onclick: go,
      onkeydown: e => { if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); go(); } } },
    h('b', { text: label }), h('span', { text: p.excerpt }));
  }

  function spillBlock(m, att) {
    const f = S.full.get(m.message_id);
    const toggle = h('button', { type: 'button', class: 'linkbtn showfull', 'data-focus': 'full' });
    if (!f) toggle.textContent = 'Show full text';
    else if (f.state === 'loading') { toggle.textContent = 'Loading full text…'; toggle.disabled = true; }
    else toggle.textContent = 'Hide full text';
    toggle.addEventListener('click', () => {
      if (S.full.has(m.message_id)) { S.full.delete(m.message_id); render(); } else showFull(m.message_id, att);
    });
    if (!canShowFull(att)) { toggle.disabled = true; toggle.title = 'Only text up to 1 MiB is shown here'; }
    return [
      h('span', { class: 'trunc', text: 'Preview only. The hub spilled the full text into message.md.' }),
      h('div', { class: 'atts' },
        h('span', { class: 'att spill', title: att.sha256 }, att.name || 'message.md', h('span', { class: 'sz', text: bytes(att.size) })),
        toggle),
      f && f.state === 'ok' ? h('div', { class: 'full' }, markdown(f.text)) : null,
      f && f.state === 'error' ? h('div', { class: 'full-err', text: f.text }) : null,
    ];
  }

  // keyOf is everything message() draws from, so an equal key is an equal
  // node. The unread and target classes, New and the receipts are set outside it.
  function keyOf(it, prev, today) {
    const m = it.message, now = store.hubNow(), a = it.approval && it.approval.approval_id, full = S.full.get(m.message_id);
    const people = [m.sender, ...(m.recipients || []), it.parent && it.parent.sender, ...(m.reactions || []).flatMap(g => g.peers || [])];
    return JSON.stringify([{ ...it, receipts: null }, prev && prev.created_at, new Date(m.created_at).toDateString() === today,
      people.map(id => id && nameOf(id)), kindOf(m.sender), ctx.avatarOf ? ctx.avatarOf(m.sender) : null,
      full && full.state, a && [S.closed.has(a), S.answered.get(a), S.answering.has(a), S.expired.has(a)],
      (m.attachments || []).filter(x => x !== it.spill).map(x => {
        if (!x.blob_id) return hostedOf(m.message_id, x.sha256);
        const v = blobView(x, stateOf(x.blob_id), now);
        return [v.state, v.label, v.verified];
      })]);
  }

  // message draws one item; prev is the message before it in the thread, for
  // the delta beside the timestamp (issue 25); e is its entry in kept.
  function message(it, prev, e) {
    const m = it.message;
    if (it.system) return systemLine(it);
    const delta = prev ? deltaLabel(prev.created_at, m.created_at) : '';
    const others = (m.recipients || []).map(nameOf).join(', ');
    // Images show inline from the thumbnail cache; everything else is a chip.
    const files = (m.attachments || []).filter(a => a !== it.spill).map(a => (a.blob_id ? r2Chip(a, blobView(a, stateOf(a.blob_id), store.hubNow())) : thumbs.render(a, hostedOf(m.message_id, a.sha256))));
    const full = S.full.get(m.message_id), showTxt = m.content && m.content.text && !(full && full.state === 'ok');
    const cls = 'msg' + (m.message_id === S.flash ? ' flash' : '');
    const el = h('div', { class: cls, id: 'm-' + m.message_id, onanimationend: e => { if (e.animationName === 'flash') { S.flash = ''; e.currentTarget.classList.remove('flash'); } } },
      avatar(m.sender, ctx),
      h('div', {},
        h('header', {},
          h('b', null, peerLink(m.sender, nameOf(m.sender)), m.sender === me ? ' (you)' : null),
          h('span', { class: 'kind', text: kindShort(kindOf(m.sender)), title: kindTitle(kindOf(m.sender)) }),
          clientLabel(m) ? h('span', { class: 'cli' + (clientSuspect(m) ? ' sus' : ''), text: clientLabel(m), title: clientSuspect(m) ? 'Sent with the operator credential from the vecnet CLI, by a run that looked like an agent' : 'Sent with the operator credential from the vecnet CLI' }) : null,
          h('span', { class: 't', text: when(m.created_at), title: m.created_at }),
          delta ? h('span', { class: 'dt', text: delta, title: deltaTitle(prev.created_at, m.created_at) }) : null,
          h('span', { class: 'prio ' + m.priority, text: m.priority }),
          others ? h('span', { class: 'via' }, 'to ', (m.recipients || []).flatMap((r, i) => [i ? ', ' : '', peerLink(r, nameOf(r))])) : null,
          h('span', { class: 'acts' }, agoLabel(m.created_at, e.agos), h('button', { type: 'button', text: 'reply', 'data-focus': 'reply', onclick: () => { S.replyTo = m.message_id; render(); comp.querySelector('textarea').focus(); } }))),
        it.parent ? replyQuote(it.parent) : null,
        // A spilled preview is clamped to a few lines; Show full text opens it.
        showTxt ? h('div', { class: 'txt' + (it.spill ? ' clamp' : '') }, markdown(m.content.text)) : null,
        it.spill ? spillBlock(m, it.spill) : (m.content && m.content.truncated ? h('span', { class: 'trunc', text: 'Preview only. The hub truncated this text.' }) : null),
        it.approval ? approvalCard(it.approval, e.ticks) : jobBox(m),
        files.length ? h('div', { class: 'atts' }, files) : null,
        R.chipsRow(m)));
    el.querySelectorAll('a.plink').forEach((a, i) => { a.dataset.focus = 'peer-' + i; });
    return el;
  }

  // receipts redraws only a message's receipt line: every ack and receipt moves
  // it, often on the message whose text the operator is reading or selecting.
  function receipts(e, it) {
    const k = JSON.stringify(it.receipts.map(r => [r, nameOf(r.recipient)]));
    if (e.rc === k) return;
    e.rc = k;
    const old = e.el.querySelector('.rc');
    if (old) old.remove();
    if (it.receipts.length) e.el.lastElementChild.append(h('div', { class: 'rc' }, it.receipts.map(r => h('span', { class: 'st-' + r.display, title: r.delivery_id + ' · ' + r.state }, h('i'), nameOf(r.recipient) + ' ' + r.display))));
  }

  const head = h('div', { class: 'thead' }), list = h('div', { class: 'msgs' }), comp = composer();
  root.replaceChildren(head, list, comp, R.picker);
  const saved = drafts.get(threadId);
  drafts.delete(threadId);
  if (saved) restore(saved); else takeOldest();
  const take = takeFailed = () => { takeOldest(); render(); };
  const holds = written = () => !!(comp.querySelector('textarea').value.trim() || atts.items().length);
  const cover = new ResizeObserver(coverChanged);
  cover.observe(comp);

  // place reads unread from a full snapshot. The first one places the view
  // and returns the message to open at; later ones may move New for arrivals.
  function place(all, d) {
    unread = unreadOf(all, matrix.get(), { me, now: store.hubNow(), openApprovals: (d && d.open_approvals) || [], answered: [...S.answered.keys()] });
    reader.setUnread(unread);
    if (!opened) {
      opened = true;
      considered = new Set(unread.map(u => u.message_id));
      if (unread.length && all.length && unread[0].message_id === all[0].message_id) reader.readOnOpen(all[0].message_id);
      const o = opening(unread);
      S.divider = o.divider;
      if (o.at === 'bottom') return null;
      S.pinned = false;
      return o.at;
    }
    const fresh = unread.filter(u => !considered.has(u.message_id));
    for (const u of fresh) considered.add(u.message_id);
    S.divider = nextDivider({ divider: S.divider, unread, fresh, seen: reader.seen, watching: active() && S.pinned });
    return null;
  }

  // A moved New is a new node, so arrange() never moves a message around it.
  let divider = null, dividerAt = null;
  function newDivider() {
    if (dividerAt !== S.divider) {
      dividerAt = S.divider;
      divider = h('div', { class: 'newdiv', role: 'separator', 'aria-label': 'New messages' }, h('span', { text: 'New' }));
    }
    return divider;
  }

  // The end of a list that stops before the thread does.
  const cutText = h('span'), cutCmd = h('code'), cutNote = h('div', { class: 'empty cut' }, h('b', { text: 'Newer messages are not loaded' }), cutText, cutCmd);
  function cutLine(t, all) {
    const n = x => x.toLocaleString('en-US'), of = t && t.message_count > all.length ? ' of ' + n(t.message_count) : '';
    say(cutText, 'This page shows only the first ' + n(all.length) + of + ' messages. To read on, run ');
    say(cutCmd, 'vecnet thread ' + threadId + ' --after ' + all[all.length - 1].message_id);
    return cutNote;
  }

  // The header's nodes, each replaced only when what it says changes. The
  // Archive button lives as long as the archived state it acts on, so a redraw
  // does not disarm it and a change of state does.
  let h1 = null, h1Key = '', archiveBtn = null, archiveFor = null;
  const idLine = h('div', { class: 'ids' }), archivedNote = h('p', { class: 'note archived-note' });
  const say = (el, text) => { if (el.textContent !== text) el.textContent = text; };
  function heading(t) {
    const name = t ? title(t, me, nameOf) : '', k = JSON.stringify([!!t, !!(t && t.title), name]);
    if (k !== h1Key) {
      h1Key = k;
      h1 = t ? h('h1', { class: t.title ? null : 'un', text: name }) : h('h1', null, idText(threadId));
    }
    return h1;
  }
  function archiveButton(archived) {
    if (archiveFor !== archived) {
      archiveFor = archived;
      archiveBtn = confirmButton(archived ? 'Unarchive' : 'Archive', archived ? 'Confirm unarchive' : 'Confirm archive', async () => {
        try { await (archived ? api.unarchiveThread(threadId) : api.archiveThread(threadId)); store.invalidate('threads', tag); }
        catch (e) { toast(e.message || String(e), true); }
      });
    }
    return archiveBtn;
  }

  // arrange makes want the parent's children by adding and removing only what
  // differs: replaceChildren detaches every node, the unchanged ones too.
  function arrange(parent, want) {
    const stay = new Set(want);
    for (const n of [...parent.childNodes]) if (!stay.has(n)) n.remove();
    let at = parent.firstChild;
    for (const n of want) {
      if (n === at) at = at.nextSibling; else parent.insertBefore(n, at);
    }
  }

  // The draft a reply would send now. Text matches send(): empty text is kept
  // when there is no attachment, and dropped when attachments carry it.
  function replyDraft(ta) {
    const files = atts.toAttachments();
    const text = (ta.value.trim() || !files.length) ? ta.value : '';
    return { text, prio: S.prio, replyTo: S.replyTo, sig: replySig(files), files };
  }

  // Preselect wake_idle once any participant is grokbot (Decisions §6).
  // Lock only while sending or while this draft would retry the captured
  // body (PROTOCOL §§2.2, 5.2, 5.3, 16.3). Returns the draft with the
  // priority the next key is minted under.
  function syncPriority() {
    const ta = comp.querySelector('textarea');
    const draft = replyDraft(ta);
    const participants = (thread() && thread().participants) || [];
    const locked = replyPriorityLocked({ sending: S.sending, pending: S.pending, draft });
    S.prio = replyPriority({
      manual: S.prioManual,
      locked,
      current: draft.prio,
      participants,
      kindOf,
    });
    // A matching draft retries the priority it was sent with, not whatever
    // the control showed while the text was temporarily different.
    if (!S.prioManual && locked && S.pending) S.prio = S.pending.prio;
    // "Preselected" only while wake_idle is the automatic choice; after a
    // manual pick, or a kept retry of another priority, the quota-only line.
    const note = replyQuotaNote(participants, kindOf, { manual: S.prioManual, priority: S.prio });
    const quota = comp.querySelector('#r-quota');
    quota.hidden = !note;
    quota.textContent = note;
    quota.title = note ? GROK_QUOTA_DETAIL : '';
    const seg = comp.querySelector('.seg');
    if (note) seg.setAttribute('aria-describedby', 'r-quota r-quota-more');
    else seg.removeAttribute('aria-describedby');
    markPriority(seg, S.prio);
    return { ...draft, prio: S.prio };
  }

  // drawn is what the last draw read from the store. The store notifies as a
  // load starts, lands and ends; news() is false when that changed nothing here.
  let drawn = [];
  const sources = () => [history.get(), history.error(), detail.get(), detail.error(), matrix.get(), matrix.error(),
    ctx.threads.get(), ctx.threads.error(), ctx.peers.get(), history.loading() && !msgs().length];
  const news = () => sources().some((v, i) => v !== drawn[i]);
  const redraw = () => { if (news()) render(); };

  function render() {
    if (gone) return;
    drawn = sources();
    const t = thread(), all = msgs(), d = detail.get();
    const dead = !history.get() && history.error() && history.error().code === 'unknown_thread';
    comp.hidden = !!dead;
    say(idLine, threadId + (t ? ' · ' + plural(t.message_count, 'message') : ''));
    const heads = [heading(t), idLine];
    // Offered while this thread has unread for the operator (the inbox
    // head's count, which the sidebar shows too) or while a run is going.
    const ib = ctx.inboxHead && ctx.inboxHead.get();
    const left = ib && ib.unread_by_thread ? ib.unread_by_thread[threadId] || 0 : 0;
    if (left > 0 || readBusy) heads.push(readBtn);
    const archiveFocused = !!archiveBtn && document.activeElement === archiveBtn;
    if (d?.row && api.archiveThread) {
      heads.push(archiveButton(!!d.row.archived_at));
      if (d.row.archived_at) {
        say(archivedNote, `Archived${d.row.archived_by === 'hub' ? ' automatically' : ''}. Peers can still read and post. A new message reopens this thread.`);
        heads.push(archivedNote);
      }
    }
    arrange(head, heads);
    if (archiveFocused && document.activeElement !== archiveBtn) archiveBtn.focus({ preventScroll: true });
    // Unread needs my deliveries (the matrix); if it fails, history shows
    // and the view is placed once it loads.
    const ready = !!history.get() && !!matrix.get();
    const openAt = ready ? place(all, d) : null;
    if (history.error() && !history.get()) {
      kept = new Map();
      list.replaceChildren(h('div', { class: 'empty error' }, h('b', { text: 'Thread unavailable' }), history.error().message,
        h('div', null, h('a', { href: '#inbox', text: 'Back to the inbox' }))));
    } else if ((history.loading() && !all.length) || (!opened && !history.error() && !matrix.error())) {
      // The first draw waits for unread, to open there, not jump from the bottom.
      kept = new Map();
      list.replaceChildren(h('div', { class: 'loading', text: 'Loading thread…' }));
    } else {
      // Rebuilding a message drops its focus. Reactions own their data-rx focus;
      // other message controls keep their key without moving the viewport.
      const f = document.activeElement, keep = f && list.contains(f) && !f.closest('[data-rx]') && f.dataset.focus && f.closest('.msg');
      const key = keep && f.dataset.focus;
      const its = items(all, matrix.get() || null, (d && d.open_approvals) || []);
      const isUnread = new Set(unread.map(u => u.message_id));
      const today = new Date().toDateString(), next = new Map(), scrolled = [];
      const want = its.flatMap((it, i) => {
        const id = it.message.message_id, prev = i ? its[i - 1].message : null, k = keyOf(it, prev, today);
        let e = kept.get(id);
        if (!e || e.key !== k) {
          const old = e && e.el.querySelector('.full');
          e = { key: k, ticks: [], agos: [] };
          e.el = message(it, prev, e);
          if (old && old.scrollTop) scrolled.push([e.el.querySelector('.full'), old.scrollTop]);
        } else if (!R.picker.hidden) {
          // A new react button pins the open picker to where the row is now.
          const b = e.el.querySelector('.rx-btn[aria-expanded="true"]');
          if (b) b.replaceWith(R.button(it.message));
        }
        next.set(id, e);
        receipts(e, it);
        e.el.classList.toggle('unread', isUnread.has(id) && !reader.seen(id));
        if (!it.system) e.el.classList.toggle('target', id === S.replyTo);
        return id === S.divider ? [newDivider(), e.el] : [e.el];
      });
      kept = next;
      if (cut() && all.length) want.push(cutLine(t, all));
      arrange(list, want);
      for (const [el, top] of scrolled) if (el) el.scrollTop = top;
      const again = keep && !f.isConnected && document.getElementById(keep.id);
      const control = again && [...again.querySelectorAll('[data-focus]')].find(el => el.dataset.focus === key);
      if (control && !control.matches(':disabled')) control.focus({ preventScroll: true });
      if (io) watch(); else observe();
    }
    thumbs.sync();
    tick();

    const banner = comp.querySelector('.cbanner');
    const shown = S.banner || (budgetOut(t) ? budgetBanner() : null);
    banner.hidden = !shown;
    banner.className = 'cbanner' + (shown ? ' ' + shown.kind : '');
    banner.textContent = shown ? shown.text : '';
    const participants = t && t.participants;
    comp.querySelector('.join').hidden = !participants || participants.includes(me);
    const to = comp.querySelector('.to'), target = all.find(m => m.message_id === S.replyTo);
    to.hidden = !target;
    if (target) to.firstElementChild.textContent = clean('↳ replying to ' + nameOf(target.sender) + ': ' + excerpt(target).slice(0, 60));
    comp.querySelector('textarea').placeholder = clean('Message ' + (participants ? participants.filter(p => p !== me).map(nameOf).join(', ') : 'this thread'));
    syncPriority();
    gate();
    const at = openAt && (list.querySelector('.newdiv') || document.getElementById('m-' + openAt));
    if (at) { at.scrollIntoView({ block: 'start' }); onScroll(); }
    else if (S.pinned) toBottom();
  }

  // scrolls is what scrolls the thread: the column, or the page at phone width.
  const scrolls = () => (scroller.scrollHeight > scroller.clientHeight + 1 ? scroller : document.scrollingElement);
  function toBottom() { const el = scrolls(); el.scrollTop = el.scrollHeight; }

  // pinned: at the bottom of it.
  function onScroll() {
    const el = scrolls();
    S.pinned = el.scrollHeight - el.scrollTop - el.clientHeight < PIN_SLACK;
  }

  // Pick a default on first load or if a selected message disappears, but not
  // in a cut thread, whose last message here is an old one. An explicit
  // dismissal ('') survives reloads as well as renders.
  let loaded;
  const onHistory = () => {
    if (history.get() === loaded && !news()) return;
    if (history.get() !== loaded) {
      loaded = history.get();
      const list = msgs();
      // An unsent reply keeps the target it was sent with: a load (often the
      // event for that very send, which landed though its answer was lost)
      // must not re-pick it, or the retry would mint a new idempotency key.
      if (!S.pending && (S.replyTo === null || (S.replyTo && !list.some(m => m.message_id === S.replyTo)))) S.replyTo = (!cut() && lastFromOther(list)) || null;
      collectRefs();
    }
    render();
    scheduleExpiry();
  };
  render();
  scroller.addEventListener('scroll', onScroll, { passive: true });
  window.addEventListener('scroll', onScroll, { passive: true });
  document.addEventListener('visibilitychange', onVisible);
  document.addEventListener('close', onActive, true); // a modal closed
  window.addEventListener('focus', onActive);
  window.addEventListener('blur', onActive);
  const timer = setInterval(tick, 1000);
  const off = [history.subscribe(onHistory), detail.subscribe(redraw), matrix.subscribe(redraw), ctx.threads.subscribe(redraw), ctx.peers.subscribe(redraw)];
  // The inbox head's per-thread count shows or hides Mark thread read.
  let readShown = null;
  if (ctx.inboxHead) off.push(ctx.inboxHead.subscribe(() => {
    const ib = ctx.inboxHead.get();
    const now = !!(ib && ib.unread_by_thread && ib.unread_by_thread[threadId]);
    if (now !== readShown) { readShown = now; render(); }
  }));
  return () => {
    const text = comp.querySelector('textarea').value, files = atts.items();
    // A reply in flight is no draft: failedLate keeps it if it fails.
    if ((text.trim() || (files.length && S.banner)) && !(S.sending && text === S.sent)) {
      const pending = S.sending ? null : S.pending;
      drafts.set(threadId, keptReply({ ...S, text, files }, pending, pending || files.length || S.banner?.lost ? S.banner : null));
    }
    if (takeFailed === take) takeFailed = () => {};
    if (written === holds) written = () => false;
    gone = true;
    clearInterval(timer);
    clearTimeout(expiryTimer);
    refSubs.clear();
    if (ctx.blobRefs && ctx.blobRefs.get() === refs) delete ctx.blobRefs;
    scroller.removeEventListener('scroll', onScroll);
    window.removeEventListener('scroll', onScroll);
    document.removeEventListener('visibilitychange', onVisible);
    document.removeEventListener('close', onActive, true);
    window.removeEventListener('focus', onActive);
    window.removeEventListener('blur', onActive);
    cover.disconnect();
    if (io) io.disconnect();
    reader.destroy();
    off.forEach(fn => fn());
    atts.destroy();
    thumbs.release();
    R.destroy();
  };
}
