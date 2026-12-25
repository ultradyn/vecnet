// Pure rules of the Hosts page (PROTOCOL §§2.12, 2.13). No DOM and no clock.
import { ago } from './format.js';

// A view maps a host_id to {asOf, host}, where asOf is the `now` of the answer
// that brought the host. Its listAt is the `now` of the last list, a property
// that new Map(view) would lose: pass on only what these functions return.
// Answers can arrive out of order, and one older than the last list changes
// nothing: it could bring back a host that the list no longer had. `now` is the
// hub's clock in one fixed format, so it compares as text. If that clock is set
// back, answers are ignored until it passes the times held: start from a new Map.

// mergeList takes the hosts and their order from GET /v1/admin/hosts, but keeps
// each host that a later answer brought. A host missing from the list goes only
// if the list is later than what is held.
export function mergeList(view, { now, hosts }) {
  if (view.listAt > now) return copy(view);
  const next = new Map();
  next.listAt = now;
  for (const host of hosts) next.set(host.host_id, latest(view, now, host));
  for (const [id, held] of view) if (!next.has(id) && held.asOf >= now) next.set(id, held);
  return next;
}

// mergeOne takes one host from GET /v1/admin/hosts/{id}.
export function mergeOne(view, { now, host }) {
  const next = copy(view);
  return view.listAt > now ? next : next.set(host.host_id, latest(view, now, host));
}

function copy(view) {
  const next = new Map(view);
  next.listAt = view.listAt;
  return next;
}

// At the same time the new answer wins. A new entry does not mean that the host
// changed: each list makes one for every host. Compare the hosts themselves.
function latest(view, now, host) {
  const held = view.get(host.host_id);
  return held && held.asOf > now ? held : { asOf: now, host };
}

const compare = (a, b) => (a < b ? -1 : a > b ? 1 : 0);
const stopped = s => s.state === 'not_running';
const byActivity = (a, b) => stopped(a) - stopped(b) || compare(b.last_activity, a.last_activity) || compare(a.key, b.key);

// nameOr returns id for a name that shows nothing: control and zero-width
// characters, spaces, and the braille blank, which Unicode counts as a symbol.
export function nameOr(name, id) {
  return /[^\p{Cc}\p{Cf}\p{Cs}\p{Z}\p{Default_Ignorable_Code_Point}\u2800]/u.test(name) ? name : id;
}

// hostTree puts each session under its parent and returns every session once,
// as {session, name, depth, parentName} in display order. A parent can be missing,
// because a long list is cut, and a report can hold a cycle or repeat a key.
export function hostTree(sessions) {
  const sorted = [...sessions].sort(byActivity);
  const first = new Map(); // key → its first row
  for (const s of sorted) if (!first.has(s.key)) first.set(s.key, s);
  const top = [], children = new Map();
  for (const s of sorted) {
    if (s.parent === s.key || !first.has(s.parent)) top.push(s);
    else if (children.has(s.parent)) children.get(s.parent).push(s);
    else children.set(s.parent, [s]);
  }
  const rows = [], shown = new Set();
  const add = (session, depth, parentName) => {
    if (shown.has(session)) return;
    shown.add(session);
    const name = nameOr(session.name, session.id);
    rows.push({ session, name, depth, parentName });
    // Taken before the walk goes deeper, so a repeated key below gets none.
    const own = children.get(session.key) || [];
    children.delete(session.key);
    for (const child of own) add(child, depth + 1, name);
  };
  for (const s of top) add(s, 0, '');
  // What is left is on a cycle or hangs from one, so every parent is in first.
  // Only a row on the cycle goes to the top; the others come under their parents.
  const onCycle = s => {
    const seen = new Set();
    for (let p = first.get(s.parent); !seen.has(p); p = first.get(p.parent)) seen.add(p);
    return seen.has(s);
  };
  for (const s of sorted) if (!shown.has(s) && onCycle(s)) add(s, 0, '');
  return rows;
}

const STATES = { working: 'working', idle: 'idle', waiting: 'waiting for its user', not_running: 'not running' };

// stateText is empty for a state that is not known.
export function stateText(state) {
  return Object.hasOwn(STATES, state) ? STATES[state] : '';
}

// nowMs is the hub's clock.
export function hostStatus(host, nowMs) {
  if (host.online) return 'online';
  return 'offline · ' + (host.last_seen ? 'last seen ' + ago(host.last_seen, nowMs) : 'no report yet');
}

// hostNote says that the machine cut its list, or is empty.
export function hostNote(host) {
  const n = host.sessions.length;
  return host.total > n ? `Showing the ${n} most recently active of ${host.total} sessions.` : '';
}
