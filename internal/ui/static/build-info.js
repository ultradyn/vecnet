// The hub's version in the sidebar foot (#build-info), and the offer to reload
// once the hub runs another one than this page's scripts came from.
import { deadline } from './connection-model.js';
import { h, setText } from './dom.js';

const UNITS = [
  ['year', 31536000], ['month', 2592000], ['day', 86400],
  ['hour', 3600], ['minute', 60], ['second', 1],
];

// timeAgo is pure so boundary behaviour stays testable without a browser.
export function timeAgo(value, now = Date.now()) {
  const at = new Date(value).getTime();
  if (!Number.isFinite(at)) return 'unknown';
  const elapsed = Math.max(0, Math.floor((now - at) / 1000));
  if (elapsed < 5) return 'just now';
  for (const [name, seconds] of UNITS) {
    if (elapsed >= seconds) {
      const count = Math.floor(elapsed / seconds);
      return `${count} ${name}${count === 1 ? '' : 's'} ago`;
    }
  }
  return 'just now';
}

export function buildInfoLine(info, now = Date.now()) {
  const version = info?.version || 'dev';
  const commit = info?.commit || 'unknown';
  const rawDate = info?.commit_date || 'unknown';
  const parsed = new Date(rawDate);
  const date = Number.isFinite(parsed.getTime()) ? parsed.toISOString().slice(0, 10) : 'unknown';
  return `vecnet ${version} · ${commit} · ${date} · ${timeAgo(rawDate, now)}`;
}

// Two builds can share a version, so the commit counts too.
const buildOf = info => info.version + ' ' + info.commit;

// createBuildInfo draws the line into root and returns refresh(), which reads
// the version again. loaded is the build the scripts are from when the page
// knows it; otherwise it is the first one read, which onLoaded is told.
export function createBuildInfo(root, { reload, loaded = '', onLoaded = () => {}, fetch = globalThis.fetch.bind(globalThis), now = Date.now }) {
  const line = h('div');
  const button = h('button', { type: 'button', class: 'btn', text: 'Reload to use the new version', title: 'A reply or message you have not sent is lost', onclick: () => reload() });
  let info = null, reading = false, again = false;
  const draw = () => setText(line, buildInfoLine(info, now()));
  async function read() {
    const limit = deadline(75000);
    try {
      const r = await fetch('/healthz', { cache: 'no-store', signal: limit.signal });
      const next = r.ok && await r.json();
      if (!next || !next.version) return;
      info = next;
    } catch { return; /* the last good line stays */ } finally { limit.done(); }
    if (!loaded) onLoaded(loaded = buildOf(info));
    draw();
    if (buildOf(info) === loaded) button.remove(); else if (!button.parentNode) root.append(button);
  }
  async function refresh() {
    again = true;
    if (reading) return;
    reading = true;
    while (again) { again = false; await read(); }
    reading = false;
  }
  draw();
  root.replaceChildren(line);
  setInterval(draw, 60000);
  refresh();
  return { refresh };
}
