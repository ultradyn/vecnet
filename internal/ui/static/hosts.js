// Hosts (#hosts, PROTOCOL §§2.12, 2.13): the machines that report to this hub
// and the AI client sessions on each. The page only shows them. A session's
// key is no peer of this hub, so nothing here links to one.
import { chip, h, pressOnce, put, redraw } from './dom.js';
import { ago, when } from './format.js';
import { hostNote, hostStatus, hostTree, mergeList, mergeOne, nameOr, stateText } from './hosts-model.js';
import { copier } from './invite.js';

const RELOAD_MS = 30000;
const READS = 4; // hosts read at the same time; more changes than that cost one list
const LIST_MS = 5000; // the shortest time between two lists that such changes ask for
const COLUMNS = ['Client', 'Session', 'State', 'Directory', 'Model', 'Last activity'];
// The dashboard's presence dots, by session state.
const DOTS = { working: 'working', idle: 'idle', waiting: 'blocked', not_running: 'offline' };

const errText = e => (e && e.message) || String(e);

function sessionRow({ session: s, name, depth, parentName }, nowMs) {
  const state = stateText(s.state);
  return h('tr', { class: depth ? 'host-d' + Math.min(depth, 4) : null },
    h('td', { class: 'mono sm', text: s.client || '—' }),
    h('td', null,
      depth ? [h('span', { class: 'host-up', role: 'img', 'aria-label': 'started by ' + parentName, text: '↳' }), ' '] : null,
      h('span', { text: name }),
      s.unnamed ? [' ', chip('unnamed')] : null,
      s.title ? h('span', { class: 'host-title', text: s.title }) : null),
    h('td', null, h('span', { class: 'pill' }, h('i', { class: 'pd ' + (state ? DOTS[s.state] : 'unknown') }), state || 'unknown')),
    h('td', { class: 'mono sm', text: s.cwd || '—' }),
    h('td', { class: 'mono sm', text: s.model || '—' }),
    h('td', { class: 'mono sm', 'data-live': true, text: ago(s.last_activity, nowMs) || '—', title: s.last_activity || null }));
}

// hostSection is one host. It keeps its elements, and redraw keeps each row
// that shows the same, so selected text and the table's scroll stay.
function hostSection(id) {
  const tbody = h('tbody'), name = 'name-' + id;
  const table = h('div', { class: 'host-table', tabindex: '0', role: 'group', 'aria-labelledby': name }, h('table', null,
    h('thead', null, h('tr', null, COLUMNS.map(text => h('th', { text })))), tbody));
  const el = h('section', { class: 'host-sec', 'aria-labelledby': name });
  return {
    el,
    draw(host, nowMs) {
      const note = hostNote(host), some = host.sessions.length > 0;
      redraw(tbody, hostTree(host.sessions).map(row => sessionRow(row, nowMs)));
      redraw(el, [
        h('h2', { id: name, title: id, text: nameOr(host.label, id) }),
        h('p', { class: 'host-status' },
          h('i', { class: 'pd ' + (host.online ? 'idle' : 'offline') }),
          h('span', { 'data-live': true, text: hostStatus(host, nowMs) }),
          host.version ? [' · ', h('span', { text: 'vecnet ' + host.version })] : null),
        note ? h('p', { class: 'note', text: note }) : null,
        host.online && !some ? h('p', { class: 'none', text: 'No sessions.' }) : null,
      ].filter(Boolean), some ? [table] : []);
    },
  };
}

export function mount(root, ctx) {
  const { api, store, activity, tab, toast } = ctx;
  const end = new AbortController(), { signal } = end;
  // view is what the answers say (hosts-model.js). shown is the last view that
  // holds a list: until one has come, the page stays as it is.
  let view = new Map(), shown = null, closeDialog = null;
  const sections = new Map(); // host id → { el, draw, held }

  const add = h('button', { type: 'button', class: 'btn', text: 'Add host', onclick: () => invite(), onkeydown: pressOnce });
  const state = h('div'), box = h('div');
  root.replaceChildren(h('div', { class: 'dash hosts' },
    h('div', { class: 'hosts-head' }, h('h1', { text: 'Hosts' }), add),
    h('p', { class: 'lede', text: 'AI client sessions on each machine that reports to this hub.' }),
    state, box));

  const list = store.resource('hosts', async () => {
    const answer = await api.hosts({ signal });
    // One list runs at a time, so an older one means that the hub's clock was set
    // back, and the times held would hide every answer: start from none.
    if (answer.now < view.listAt) view = new Map();
    view = mergeList(view, answer);
    return answer;
  });

  function render() {
    if (view.listAt) shown = view;
    const err = list.error();
    redraw(state, [
      err ? h('div', { class: 'empty error' }, h('b', { text: 'Hosts unavailable' }), errText(err).replace(/\.?$/, '.') + ' Trying again automatically.') : null,
      !shown && !err ? h('div', { class: 'loading', text: 'Loading…' }) : null,
      shown && !shown.size ? h('div', { class: 'empty', text: 'No hosts yet. Add one, then run the command it gives you on that machine.' }) : null,
    ].filter(Boolean));
    if (!shown) return;
    for (const id of sections.keys()) if (!shown.has(id)) sections.delete(id);
    for (const [id, held] of shown) {
      if (!sections.has(id)) sections.set(id, hostSection(id));
      const section = sections.get(id);
      // The same entry means the same host; a new one is compared as drawn. A
      // list that fails brings no entries, but the ages must still move: once
      // for each try, at its end.
      if ((err && !list.loading()) || section.held !== held) section.draw(held.host, store.hubNow());
      section.held = held;
    }
    put(box, [...shown.keys()].map(id => sections.get(id).el));
  }

  // The first change asks at once, and those that follow it share the next list.
  let pause = 0, waiting = false;
  function listSoon() {
    if (pause) { waiting = true; return; }
    list.reload();
    pause = setTimeout(() => {
      pause = 0;
      if (waiting) { waiting = false; listSoon(); }
    }, LIST_MS);
  }

  const reading = new Map(); // host id → whether it changed since its read began
  async function read(id) {
    if (reading.has(id)) { reading.set(id, true); return; }
    if (reading.size >= READS) { listSoon(); return; }
    do {
      reading.set(id, false);
      const answer = await api.host(id, { signal }).catch(e => e);
      if (signal.aborted) return;
      if (answer.status === 404) list.reload(); // revoked: only a list can remove it
      if (answer.host) { view = mergeOne(view, answer); render(); }
    } while (reading.get(id));
    reading.delete(id);
  }

  async function invite() {
    add.disabled = true;
    try {
      const made = await api.createHostInvite({ signal });
      add.disabled = false;
      if (!signal.aborted) showInvite(made);
    } catch (e) {
      add.disabled = false;
      if (signal.aborted) return;
      toast('Could not create an invite: ' + errText(e), true);
      if (document.activeElement === document.body) add.focus();
    }
  }

  // The token is only in the command's text and the Copy button's closure, and
  // both go with the dialog.
  function showInvite({ command, expires_at }) {
    const text = h('pre', { class: 'inv-block mono', tabindex: '0', 'aria-label': 'Command' });
    text.textContent = command; // as is: clean() would alter what the machine runs
    const failed = h('div', { role: 'status' }), copy = copier('Copy command', command, 'pri', failed);
    const dialog = h('dialog', { class: 'inv', 'aria-labelledby': 'host-inv-title' },
      h('h2', { id: 'host-inv-title', text: 'Add host' }),
      h('p', { class: 'inv-warn', role: 'note', text: 'Shown once. Run it on the machine you want to list.' }),
      text,
      h('p', { class: 'inv-meta' }, 'That machine needs a vecnet version that has ', h('code', { text: 'vecnet local enable --web' }), '. No released version has it yet.'),
      h('p', { class: 'inv-meta mono' }, 'expires ', h('time', { datetime: expires_at, title: expires_at, text: when(expires_at, store.hubNow()) })),
      h('div', { class: 'inv-acts' }, h('button', { type: 'button', class: 'btn', text: 'Done', onclick: () => close() }), copy),
      failed);
    const close = () => {
      if (!dialog.isConnected) return;
      closeDialog = null;
      if (dialog.open) dialog.close();
      dialog.remove();
      add.focus();
    };
    dialog.addEventListener('close', close);
    closeDialog = close;
    document.body.append(dialog);
    dialog.showModal();
    copy.focus();
  }

  const reloadShown = () => { if (!tab.hidden()) list.reload(); };
  const timer = setInterval(reloadShown, RELOAD_MS);
  const offs = [
    list.subscribe(render),
    tab.onChange(reloadShown),
    activity.subscribe(ev => {
      // ready may follow a restart of the hub with its clock set back.
      if (ev.type === 'ready') view = new Map();
      if (ev.type === 'ready' || ev.type === 'resync') list.reload();
      else if (ev.type === 'host' && ev.data?.host_id) read(ev.data.host_id);
    }),
  ];
  render();
  return () => {
    end.abort();
    clearInterval(timer);
    clearTimeout(pause);
    for (const off of offs) off();
    if (closeDialog) closeDialog();
  };
}
