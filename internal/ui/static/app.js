// vecnet operator UI shell: sign-in, nav, routing. Screens are modules that
// export mount(root, ctx) and return an unmount function. Beyond the plan's
// list, ctx carries threadId and threadDetail (the detail behind the tab's
// title) on a thread route, `tab` (whether the page is hidden), and the
// session's shared `peers`, `threads` and `inboxHead` resources, so a screen
// need not refetch them. The sidebar's thread lists are the shell's own (see
// renderNav).
// The operator secret stays in localStorage and travels only in
// Authorization (PROTOCOL §2).
import { activityAction } from './activity-model.js';
import { createActivity } from './activity.js';
import { createApi } from './api.js';
import { createAppearance } from './appearance.js';
import { createBuildInfo } from './build-info.js';
import { createUpdate } from './update.js';
import { avatarHash, createAvatarCache } from './avatar-model.js';
import * as compose from './compose.js';
import { connectionState, createOutage, tabOf } from './connection-model.js';
import * as dash from './dash.js';
import * as threadsBrowse from './threads.js';
import { h, peerLink, toast } from './dom.js';
import { clean, short, title } from './format.js';
import * as hosts from './hosts.js';
import * as inbox from './inbox.js';
import { addAgentPrefill } from './invite-model.js';
import { closeInvite, openInvite } from './invite.js';
import * as matrix from './matrix.js';
import { createNotices } from './notice.js';
import { peerHref } from './peer-model.js';
import * as peer from './peer.js';
import * as presence from './presence.js';
import { createSearchBox, renderResults } from './search.js';
import * as settings from './settings.js';
import { OTHER_PAGE, nextLimit, otherThreads, yourThreads, disclosureOpen, saveDisclosure } from './sidebar-model.js';
import { createStore, DELIVERY_STATE } from './store.js';
import * as threadAside from './thread-aside.js';
import * as thread from './thread.js';

const LOGIN_TITLE = 'vecnet · operator inbox';
const SECRET_KEY = 'vecnet.ui.secret';
const BUILD_KEY = 'vecnet.ui.build';
const PEERS_REFRESH = 60000;
const CONN_CLASS = { live: 'live', reconnecting: 'retry', stopped: 'off', restarting: 'warn' };
const $ = id => document.getElementById(id);

const SCREENS = {
  inbox: { screen: inbox, aside: inbox.mountAside },
  thread: { screen: thread, aside: threadAside.mountAside },
  dash: { screen: dash },
  peers: { screen: { mount: (root, ctx) => dash.mount(root, { ...ctx, peerBrowse: true }) } },
  hosts: { screen: hosts },
  threads: { screen: threadsBrowse },
  peer: { screen: peer },
  new: { screen: compose },
  settings: { screen: settings, aside: settings.mountAside },
};

// This browser's theme and density (appearance.js): applied before sign-in,
// kept in step with other tabs and the system scheme. Never sent to the hub.
let localStore = null;
try { localStore = window.localStorage; } catch { /* blocked: defaults */ }
const appearance = createAppearance({ storage: localStore, root: document.documentElement, win: window });
function readLocal(key) { try { return localStore?.getItem(key); } catch { return null; } }
function writeLocal(key, value) { try { if (localStore) { localStore.setItem(key, value); return true; } } catch {} return false; }
function removeLocal(key) { try { localStore?.removeItem(key); } catch { /* session teardown must finish */ } }
let storageWarned = false;

function parseRoute(hash) {
  // #add-agent?kind=&name=&request_id= opens the dialog. The query is a
  // prefill, not a credential (PROTOCOL §4.5, §20.1).
  const add = addAgentPrefill(hash);
  if (add) return { name: 'add-agent', view: 'inbox', prefill: add };
  const browse = hash.match(/^#(threads|peers)(?:\?(.*))?$/);
  if (browse) return { name: browse[1], view: browse[1], query: new URLSearchParams(browse[2] || '') };
  if (hash === '#dash') return { name: 'dash', view: 'dash' };
  if (hash === '#hosts') return { name: 'hosts', view: 'hosts' };
  if (hash === '#new') return { name: 'new', view: 'new' };
  if (hash === '#settings') return { name: 'settings', view: 'settings' };
  const p = hash.match(/^#peer\/([A-Za-z0-9_]+)$/);
  if (p) return { name: 'peer', view: 'peer', id: p[1] };
  const m = hash.match(/^#(thread|matrix)\/([A-Za-z0-9_]+)$/);
  // #matrix is the thread with its matrix open, so both share one mounted view.
  if (m) return { name: m[1], view: 'thread', id: m[2] };
  return { name: 'inbox', view: 'inbox' };
}

let session = null;

// The lists are drawn afresh, and a browser sends no click for a press whose
// element went before the release. So they wait while a row is pressed.
let pressed = false, owed = false, releasing = 0;
$('app').addEventListener('pointerdown', e => {
  if (e.button > 1 || !e.target.closest('#threads, #others, #results')) return;
  clearTimeout(releasing);
  pressed = true;
}, true);
const letGo = ms => { if (pressed) { clearTimeout(releasing); releasing = setTimeout(release, ms); } };
window.addEventListener('click', () => letGo(0), true);
// A press may end without a click, and after a tap the click takes a moment.
for (const type of ['pointerup', 'pointercancel', 'dragend', 'contextmenu', 'blur']) window.addEventListener(type, () => letGo(100));
function release() {
  pressed = false;
  if (owed && session) renderNav(session, parseRoute(session.shownHash || location.hash));
  owed = false;
}

function showLogin(msg, secret = '') {
  if (document.title !== LOGIN_TITLE) document.title = LOGIN_TITLE;
  document.body.dataset.route = 'login';
  $('app').hidden = true;
  $('login').hidden = false;
  $('login-err').textContent = msg || '';
  $('secret').value = secret;
  $('secret').focus();
  if (secret) $('secret').select();
}

function signOut(msg) {
  if (session) session.close();
  // close() unmounts the screen, saving its draft: erase only afterwards.
  thread.forgetDrafts();
  compose.forgetDrafts();
  session = null;
  removeLocal(SECRET_KEY);
  showLogin(msg);
}

function renderNav(s, route) {
  const threads = (s.threads.get() || {}).threads || [];
  const head = s.inboxHead.get() || {}, count = $('inbox-count'), unread = head.unread;
  count.textContent = unread ? String(unread) : '';
  count.className = 'cnt' + (unread ? ' hot' : '');
  // A deep link can name a thread outside both sidebar pages. Keep its
  // title live with the thread tag, and stop listening when the route leaves.
  const id = route.view === 'thread' ? route.id : '';
  if (s.ctx && id !== s.titleId) {
    s.titleOff();
    s.titleId = id;
    s.titleThread = id ? s.store.resource('thread:' + id, () => s.ctx.api.thread(id), { ignore: DELIVERY_STATE }) : null;
    s.titleOff = s.titleThread ? s.titleThread.subscribe(() => { if (session === s) renderNav(s, parseRoute(location.hash)); }) : () => {};
  }
  const detail = s.titleThread && s.titleThread.get();
  const named = ((s.peers.get() || {}).peers || []).find(p => p.peer_id === route.id);
  const label = route.view === 'thread' ? title((detail && detail.row && detail.row.thread) || threads.find(t => t.thread_id === id), s.me, s.nameOf) || 'Thread'
    : route.view === 'peer' ? (named && named.name) || 'Peer'
    : ({ inbox: 'Inbox', new: 'New message', dash: 'Dashboard', peers: 'Peers', hosts: 'Hosts', threads: 'Threads', settings: 'Settings' })[route.view];
  const tabTitle = (unread > 0 ? '(' + unread + ') ' : '') + clean(label) + ' · vecnet';
  if (document.title !== tabTitle) document.title = tabTitle;
  for (const n of ['inbox', 'new', 'dash', 'threads', 'peers', 'hosts', 'settings']) {
    const a = $('nav-' + n), on = route.name === n;
    a.className = on ? 'on' : '';
    if (on) a.setAttribute('aria-current', 'page'); else a.removeAttribute('aria-current');
  }
  $('nav-add').disabled = !s.ctx; // the invite needs the session's api
  const now = s.store.hubNow(), mineRes = s.mine;
  if (s.search) s.search.refresh(); // a directory rename also updates the scope chip
  if (pressed) { owed = true; return; }
  // Search replaces the thread lists; closing it redraws their current state.
  const open = !!(s.search && s.search.state().open);
  $('lists').hidden = open;
  $('side-tog').hidden = open;
  $('results').hidden = !open;
  if (open) {
    renderResults($('results'), {
      box: s.search, directory: s.peers.get(), me: s.me, nameOf: s.nameOf, now, unread: head.unread_by_thread,
      lastAt: lastActive(s), avatarCtx: s.ctx, threadLink: r => threadLink(r, route, s.nameOf),
    });
    return;
  }
  $('results').replaceChildren();
  // Only the normal lists own this focus; search restores its own results.
  const active = document.activeElement, list = active.closest('#threads, #others');
  const href = list && active.getAttribute('href');
  const yours = yourThreads({
    page: mineRes && mineRes.get(), summaries: s.threads.get() ? threads : null,
    error: s.threads.error() || (mineRes && mineRes.error()), me: s.me, nameOf: s.nameOf, now,
    unread: head.unread_by_thread,
  });
  $('threads').replaceChildren(...(yours.rows.length ? yours.rows.map(r => threadLink(r, route, s.nameOf)) : [h('div', { class: 'none', text: yours.note })]));
  if (mineRes?.get()?.next) $('threads').append(s.mineLimit < 200 ? h('button', { class: 'linkbtn more', text: 'Show more', onclick: () => { s.mineLimit = nextLimit(s.mineLimit); mineRes.reload(); } }) : h('a', { href: '#threads?mine=1', class: 'more', text: 'Browse your threads' }));
  $('your-count').textContent = String(yours.rows.length) + (mineRes?.get()?.next ? '+' : '');
  applyDisclosure('your');
  // The dot is drawn in CSS: its name says it too.
  const unreadMine = yours.rows.some(r => r.unread);
  $('side-tog').classList.toggle('unread', unreadMine);
  $('side-tog').setAttribute('aria-label', unreadMine ? 'Threads, unread' : 'Threads');
  renderOthers(s, route, threads, now);
  if (list) {
    const back = [...list.children].find(el => href ? el.getAttribute('href') === href : el.tagName === 'BUTTON');
    if (back) back.focus({ preventScroll: true });
  }
}

// Search summaries (§2.8) have no activity time. Reuse ThreadRows from
// the sidebar's admin pages (§2.13), without another request.
function lastActive(s) {
  const at = new Map();
  for (const res of [s.mine, s.others]) {
    for (const r of ((res && res.get()) || {}).threads || []) if (r && r.thread) at.set(r.thread.thread_id, r.last_message_at || '');
  }
  return id => at.get(id) || '';
}

// One sidebar thread row, two lines (sidebar-model threadRow). Peer strings
// go in as text only (dom.h). A titled row's participants are peer links.
// An unread count is a tinted pill that never reads as the inbox badge, and
// takes the message count's place (base.css); zero shows nothing.
function threadLink(r, route, nameOf) {
  const cls = [r.id === route.id ? 'on' : '', r.unread ? 'unread' : ''].filter(Boolean).join(' ');
  return h('a', { href: r.href, class: cls, title: r.tip, 'aria-current': r.id === route.id ? 'page' : null },
    h('span', { class: 'tt' + (r.untitled ? ' un' : ''), text: r.title }),
    h('span', { class: 'nums' }, h('span', { class: 'cnt', text: r.count }), ...(r.unread ? [h('span', { class: 'ur', text: r.unreadText, 'aria-label': r.unread + ' unread' })] : [])),
    r.ids && r.ids.length ? h('span', { class: 'pp' }, peopleLinks(r, nameOf)) : h('span', { class: 'pp', text: r.people }),
    h('span', { class: 'ago', text: r.active }));
}

// Other Threads: the newest threads the operator is not in.
function renderOthers(s, route, mine, now) {
  const res = s.others;
  const v = otherThreads({
    page: res && res.get(), error: res && res.error(), mine, me: s.me,
    nameOf: s.nameOf, now, limit: s.otherLimit,
  });
  const rows = v.rows.map(r => threadLink(r, route, s.nameOf));
  const tail = v.more === 'show'
    ? h('button', { type: 'button', class: 'linkbtn more', text: 'Show more', onclick: () => { s.otherLimit = nextLimit(s.otherLimit); res.reload(); } })
    : v.more === 'threads' ? h('a', { href: '#threads', class: 'more', text: 'Browse all threads' }) : null;
  $('other-count').textContent = String(v.rows.length) + (v.more ? '+' : '');
  applyDisclosure('other');
  $('others').replaceChildren(...(rows.length ? rows : [h('div', { class: 'none', text: v.note })]), ...(tail ? [tail] : []));
}

// The participants line inside a sidebar row: each shown name opens that
// peer (a span, as the row is already a link; see the click handler below).
function peopleLinks(r, nameOf) {
  const ids = r.ids || [];
  const shown = ids.slice(0, 3);
  return [...shown.flatMap((id, i) => [i ? ', ' : '', peerLink(id, nameOf(id), { nested: true })]), ids.length > shown.length ? ' +' + (ids.length - shown.length) : ''];
}

// An announced restart reads as restarting (amber) until it runs out; other
// outages of either stream read as reconnecting.
function renderConn(store, activity, notices) {
  const state = notices && notices.phase() === 'restarting' ? 'restarting' : connectionState(store.conn(), activity.conn());
  $('conn').className = 'conn ' + (CONN_CLASS[state] || '');
  $('conn').lastElementChild.textContent = state;
}

const routeKey = route => route.view + (route.id ? '/' + route.id : '') + (route.query ? '?' + route.query.toString() : '');

// renderRoute draws location.hash, whoever calls it: the hashchange listener
// or a resource redraw that lands after a hash change but before its event.
// So the leave guard lives here, ahead of shownHash and the unmount: a dirty
// screen asks before any caller replaces it, and staying puts the shown hash
// back without a new history entry, leaving the late event nothing to do.
function renderRoute(s) {
  let route = parseRoute(location.hash);
  if (s.ctx && s.mounted && routeKey(route) !== s.mounted && !leaving(s)) {
    history.replaceState(null, '', s.shownHash || '#settings');
    route = parseRoute(location.hash);
  }
  document.body.dataset.route = route.name;
  s.shownHash = location.hash;
  renderNav(s, route);
  if (!s.ctx) {
    const err = s.peers.error(), message = err && err.status !== 401 ? err.message || String(err) : '';
    // Snapshot notifications (including a retry starting) must not steal focus.
    if (message !== s.hubError) {
      s.hubError = message;
      $('view').replaceChildren(message ? h('div', { class: 'empty error hub-down', role: 'alert' },
        h('b', { text: 'Hub unreachable' }),
        h('div', { text: message.replace(/\.?$/, '.') + ' Trying again automatically.' }),
        h('button', { type: 'button', class: 'btn', text: 'Retry now', onclick: () => s.peers.reload() }))
        : h('div', { class: 'loading', text: 'Connecting to the hub…' }));
    }
    return; // the directory has not named the operator yet
  }
  const key = routeKey(route), changed = !!s.mounted && key !== s.mounted;
  if (key !== s.mounted) {
    s.unmount();
    const entry = SCREENS[route.view], ctx = { ...s.ctx, query: route.query, threadId: route.view === 'thread' ? route.id : undefined, threadDetail: route.view === 'thread' ? s.titleThread : undefined, peerId: route.view === 'peer' ? route.id : undefined };
    $('view').replaceChildren();
    $('aside').replaceChildren();
    const offView = entry.screen.mount($('view'), ctx);
    const offAside = entry.aside ? entry.aside($('aside'), ctx) : () => {};
    showThreads(false);
    $('main').scrollTop = 0;
    // One column (phone): the document scrolls, so bring the new page's top
    // into view. A no-op when main is its own scroller. A thread with unread
    // places itself at New once its data lands, after this.
    if (changed && route.name !== 'matrix' && route.name !== 'add-agent') $('main').scrollIntoView({ block: 'start' });
    s.unmount = () => { offView(); offAside(); s.unmount = () => {}; };
    s.mounted = key;
  }
  if (route.name === 'matrix' && location.hash !== s.matrixHash) matrix.openMatrix(route.id, s.ctx);
  s.matrixHash = route.name === 'matrix' ? location.hash : '';
  if (route.name === 'add-agent' && location.hash !== s.addAgentHash) {
    s.addAgentHash = location.hash;
    openInvite(s.ctx, () => s.ctx.peers.reload(), $('nav-add'), route.prefill);
  } else if (route.name !== 'add-agent') s.addAgentHash = '';
  // A screen's mount focus (compose) and modal focus take precedence.
  const active = document.activeElement;
  if (changed && route.name !== 'matrix' && route.name !== 'add-agent' && !document.querySelector('dialog[open]') && !(active.isConnected && $('view').contains(active))) $('main').focus({ preventScroll: true });
}

function start(secret) {
  const stop = new AbortController();
  // Transfer deadlines are judged on the hub's clock (store.hubNow), so an
  // operator clock a few seconds off cannot refuse honest R2 grants.
  let hubClock = Date.now;
  const api = createApi({
    secret,
    onUnauthorized: () => { if (session === s) signOut('The hub rejected that secret.'); },
    now: () => hubClock(),
  });
  const tab = tabOf(document), outage = createOutage();
  const store = createStore({ api, tab, outage });
  hubClock = () => store.hubNow();
  // The operator activity feed (PROTOCOL §2.13): one stream per shown tab, shared
  // by the sidebar and the dashboard. Activity in threads the operator is not
  // in reaches it only this way.
  const activity = createActivity({ api, tab, outage, signal: stop.signal });
  const notices = createNotices({ api, store, root: $('notices'), onPhase: () => renderConn(store, activity, notices) });
  // Hub update indicator: a sidebar card when npm has a newer vecnet.
  const update = createUpdate({ api, root: $('hub-update'), toast });
  const peers = store.resource('peers', () => api.peers());
  const threads = store.resource('threads', () => api.myThreads({ limit: 200 }));
  // limit pages deliveries; the unread count and `me` do not depend on it.
  const inboxHead = store.resource('inbox', () => api.inbox({ limit: 1 }));

  let directory, indexed = new Map();
  const byId = () => {
    if (peers.get() !== directory) {
      directory = peers.get();
      indexed = new Map(((directory || {}).peers || []).map(p => [p.peer_id, p]));
    }
    return indexed;
  };
  const nameOf = id => { const p = byId().get(id); return p ? p.name : short(id); };
  const kindOf = id => { const p = byId().get(id); return p ? p.kind : (id || '').split('_')[0]; };
  // Avatar images, one fetch per hash for the session; a hash the directory
  // stops naming has its object URL revoked.
  const avatars = createAvatarCache({ api, URL });
  const avatarOf = id => avatarHash(byId().get(id));
  const pruneAvatars = () => { const d = peers.get(); if (d) avatars.prune((d.peers || []).map(avatarHash).filter(Boolean)); };

  const s = {
    threads, inboxHead, peers, nameOf, store, mine: null, others: null, otherLimit: OTHER_PAGE, mineLimit: OTHER_PAGE, search: null,
    me: '', ctx: null, mounted: '', matrixHash: '', addAgentHash: '', unmount: () => {}, offs: [],
    // leaveGuard: a screen with unsaved work (Settings) names what leaving loses.
    leaveGuard: null, shownHash: '', hubError: '', titleId: '', titleThread: null, titleOff: () => {},
    close() {
      stop.abort();
      closeInvite(); // a shown token goes with the session
      this.unmount();
      this.titleOff();
      for (const off of this.offs) if (typeof off === 'function') off();
      avatars.release();
      $('view').replaceChildren();
      $('aside').replaceChildren();
      $('me').replaceChildren();
      $('threads').replaceChildren();
      $('others').replaceChildren();
      $('your-count').textContent = '';
      $('other-count').textContent = '';
      $('results').replaceChildren();
      $('results').hidden = true;
      $('lists').hidden = false;
    },
  };
  session = s;
  // Peer names use the shared directory (PROTOCOL §2.10); titles use §2.8.
  s.search = createSearchBox($('search'), { api, nameOf, results: $('results'), onChange: () => { if (session === s) renderNav(s, parseRoute(s.shownHash || location.hash)); } });
  s.offs.push(() => s.search.close());

  const ready = () => {
    if (s.ctx) return;
    const op = ((peers.get() || {}).peers || []).find(p => p.kind === 'operator');
    if (!op) return;
    s.me = op.peer_id;
    s.ctx = {
      api, store, activity, tab, me: s.me, nameOf, kindOf, avatars, avatarOf, peers, threads, inboxHead, toast, appearance,
      nav: hash => { location.hash = hash; },
      replaceRoute: hash => { history.replaceState(null, '', hash); s.shownHash = hash; s.mounted = routeKey(parseRoute(hash)); },
      setLeaveGuard: fn => { s.leaveGuard = fn || null; },
    };
    s.offs.push(presence.renderNav($('me'), s.ctx), presence.startHeartbeat(s.ctx));
    // Tagged threads: the operator's own sends and reads re-sort it at once.
    // The activity feed keeps it live otherwise; Your Threads' own threads
    // are left to its delivery Events.
    s.others = store.resource('threads', () => api.threads({ excludeParticipant: s.me, archived: false, limit: s.otherLimit }));
    s.offs.push(s.others.subscribe(() => { if (session === s) renderRoute(s); }));
    // Your Threads as ThreadRows, for their last activity; the shell's own
    // list (GET /v1/threads) carries no times and stands in until this loads.
    s.mine = store.resource('threads', () => api.threads({ participant: s.me, archived: false, limit: s.mineLimit }));
    s.offs.push(s.mine.subscribe(() => { if (session === s) renderRoute(s); }));
    s.offs.push(activity.subscribe(ev => {
      const mine = new Set(((threads.get() || {}).threads || []).map(t => t.thread_id));
      const act = activityAction(s.others.get(), ev, mine);
      if (act && act.reload) s.others.reload();
      else if (act && act.page) s.others.set(act.page);
    }));
  };
  const redraw = () => { if (session === s) { ready(); renderRoute(s); } };

  $('login').hidden = true;
  $('app').hidden = false;
  $('hubname').textContent = location.host;
  $('view').replaceChildren(h('div', { class: 'loading', text: 'Connecting to the hub…' }));
  renderConn(store, activity, notices);
  // An announced restart, as after an update, shows only on the activity feed;
  // the pump waits it out and stays live.
  const reread = state => { if (state === 'live') buildInfo.refresh(); };
  s.offs.push(
    store.onConn(reread),
    activity.onConn(reread),
    store.onConn(() => renderConn(store, activity, notices)),
    activity.onConn(() => renderConn(store, activity, notices)),
    store.onRestart(ms => notices.poll(ms)),
    activity.onRestart(ms => notices.poll(ms)),
    activity.subscribe(ev => notices.activity(ev)),
    () => notices.close(),
    () => update.close(),
    threads.subscribe(redraw),
    inboxHead.subscribe(redraw),
    peers.subscribe(redraw),
    peers.subscribe(pruneAvatars),
  );
  const refresh = setInterval(() => peers.reload(), PEERS_REFRESH);
  // A tab shown again re-reads Other Threads, so its relative times are fresh.
  const reloadOthers = () => { if (s.others && !document.hidden) s.others.reload(); };
  document.addEventListener('visibilitychange', reloadOthers);
  s.offs.push(() => clearInterval(refresh), () => document.removeEventListener('visibilitychange', reloadOthers));
  redraw();

  // The pump waits for the directory so conn stays "connecting" until the
  // shell can show something, and a rejected secret never reaches the loop.
  // If the hub is down, the pump's first answered poll retries all three views.
  peers.reload().then(() => {
    if (session !== s) return;
    store.pump(stop.signal);
    activity.start();
  });
}

// A typed secret is proved before the shell opens, so a wrong one stays on the
// login card. A stored one opens the shell at once.
async function signIn(secret) {
  const submit = $('login-form').querySelector('button');
  submit.disabled = true;
  $('login-err').textContent = '';
  try {
    await createApi({ secret }).peers();
    const saved = writeLocal(SECRET_KEY, secret);
    start(secret);
    if (!saved && !storageWarned) { storageWarned = true; toast('Secret not saved in this browser. Sign in again after closing this page.'); }
  } catch (e) {
    const msg = e.status === 401 ? 'The hub rejected that secret.'
      : e.status === 0 ? 'Could not reach the hub (' + e.message + '). Check your connection, then try again.'
      : 'The hub answered ' + e.status + ': ' + e.message + '. Try again shortly.';
    showLogin(msg, e.status === 401 ? '' : secret);
  } finally { submit.disabled = false; }
}

$('skip').addEventListener('click', e => {
  e.preventDefault();
  $('main').focus({ preventScroll: true });
  $('main').scrollIntoView({ block: 'start' });
});
$('login-form').addEventListener('submit', e => {
  e.preventDefault();
  const secret = $('secret').value.trim();
  if (secret) signIn(secret);
});
// leaving reports whether unsaved work may be dropped: true when there is
// none, or the operator agrees to lose it. more names what else is lost.
function leaving(s, more = '') {
  const msg = [s && s.leaveGuard ? s.leaveGuard() : '', more].filter(Boolean).join('\n\n');
  return !msg || window.confirm(msg);
}
$('signout').addEventListener('click', () => { if (leaving(session)) signOut(''); });
// Threads: at 720 px and below the sidebar's thread lists fold behind this
// disclosure (base.css), so every page starts on the first screen.
const showThreads = open => $('side-tog').setAttribute('aria-expanded', String(open));
$('side-tog').addEventListener('click', e => showThreads(e.currentTarget.getAttribute('aria-expanded') !== 'true'));
const disclosureIds = { your: 'threads', other: 'others' };
function applyDisclosure(key) {
  const open = disclosureOpen(localStore, key);
  $(key + '-toggle').setAttribute('aria-expanded', String(open));
  $(disclosureIds[key]).hidden = !open;
}
for (const key of ['your', 'other']) {
  applyDisclosure(key);
  $(key + '-toggle').addEventListener('click', () => {
    const open = $(key + '-toggle').getAttribute('aria-expanded') === 'true';
    saveDisclosure(localStore, key, !open); applyDisclosure(key);
  });
}
// Add agent from any view: the invite dialog opens over the current screen,
// which stays mounted. A created peer reloads the shared directory; the
// dashboard follows the hub's directory_updated event.
$('nav-add').addEventListener('click', e => {
  const s = session;
  if (s && s.ctx) openInvite(s.ctx, () => s.ctx.peers.reload(), e.currentTarget);
});
// A dirty Settings page asks before another route unmounts it: renderRoute
// holds the leave guard for every caller.
window.addEventListener('hashchange', () => { if (session) renderRoute(session); });
// A peer named inside another link (an inbox row, a sidebar row) is a span
// with data-peer: a plain click on it opens the peer instead of the row.
// Modified clicks fall through to the row's own link.
document.addEventListener('click', e => {
  const el = e.target instanceof Element ? e.target.closest('.plink[data-peer]') : null;
  if (!el || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
  const href = peerHref(el.dataset.peer);
  if (!href) return;
  e.preventDefault();
  e.stopPropagation();
  location.hash = href;
}, true);

// The local read list was replaced by the hub's read state.
removeLocal('vecnet.ui.read');

// Going Back takes the scripts from the browser's cache without asking the hub,
// so they are the ones that the last ordinary load in this browser got.
const wentBack = performance.getEntriesByType('navigation')[0]?.type === 'back_forward';
const buildInfo = createBuildInfo($('build-info'), {
  loaded: (wentBack && readLocal(BUILD_KEY)) || '',
  onLoaded: build => writeLocal(BUILD_KEY, build),
  // close() lets go of unsaved settings, or the browser would ask once more.
  reload: () => { if (leaving(session, compose.unsent() || thread.unsent() ? 'Reload? A message or reply that you have not sent will be lost.' : '')) { if (session) session.close(); location.reload(); } },
});

const stored = readLocal(SECRET_KEY);
if (stored) start(stored);
else showLogin('');
