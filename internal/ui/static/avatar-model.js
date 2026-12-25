// Peer avatars (PROTOCOL §8.1). Pure: api and URL are handed in. The bytes
// need the bearer, so they come as a blob shown through an object URL, one
// fetch per hash; prune() revokes hashes the directory no longer names.
export const AVATAR_MAX = 256 << 10;
const SHA = /^[0-9a-f]{64}$/;

// An image fetch that got no answer, or a 429 or 5xx, may work later: ask again
// after 10 s, then at longer steps up to a minute. Any other failure stays.
export const mayWork = e => !!e && (e.status === 0 || e.status === 429 || e.status >= 500);
export const retryIn = tries => Math.min(60000, 10000 * 2 ** tries);
const NONE = Object.freeze({ state: 'none', url: null, ready: null });

export const avatarHash = p => (p && typeof p.avatar === 'string' && SHA.test(p.avatar) ? p.avatar : null);

// state(peerId, hash) -> {state: none|loading|ok|failed, url, ready}; ready
// settles when a fetch under way or to come ends, and is null when none is.
// Asking for one that failed on the way is what has it fetched again.
export function createAvatarCache({ api, URL, onReady = () => {} }) {
  const entries = new Map(), stats = { fetches: 0, created: 0, revoked: 0 };
  let dead = false;
  const revoke = e => { if (e.url) { URL.revokeObjectURL(e.url); e.url = null; stats.revoked++; } };
  const drop = e => { clearTimeout(e.timer); revoke(e); };
  function state(peerId, hash) {
    if (dead || !peerId || !SHA.test(hash || '')) return NONE;
    let e = entries.get(hash);
    if (!e) {
      e = { state: 'loading', url: null, tries: 0, at: 0, timer: 0 };
      entries.set(hash, e);
      e.ready = load(hash, e, peerId);
    } else if (e.at) {
      const wait = Math.max(0, e.at - Date.now());
      e.at = 0;
      e.ready = new Promise(r => { e.timer = setTimeout(r, wait); }).then(() => load(hash, e, e.peerId));
    }
    e.peerId = peerId; // of the peers with this image, one that has it now
    return { state: e.state, url: e.url, ready: e.ready };
  }
  function load(hash, e, peerId) {
    const live = () => !dead && entries.get(hash) === e;
    stats.fetches++;
    return new Promise(r => r(api.avatar(peerId))).then(b => {
      if (!live()) return;
      const ok = b && b.type === 'image/png' && b.size > 0 && b.size <= AVATAR_MAX;
      if (ok) { e.url = URL.createObjectURL(b); stats.created++; }
      e.state = ok ? 'ok' : 'failed';
    }, err => {
      if (!live()) return;
      e.state = 'failed';
      if (mayWork(err)) e.at = Date.now() + retryIn(e.tries++);
    }).then(() => { e.ready = null; if (!dead) onReady(); });
  }
  // broken: the browser could not decode it; back to the letter.
  function broken(hash) { const e = entries.get(hash); if (e && !dead) { revoke(e); e.state = 'failed'; } }
  function prune(live) {
    const keep = new Set(live);
    for (const [h, e] of entries) if (!keep.has(h)) { drop(e); entries.delete(h); }
  }
  function release() { if (!dead) { dead = true; entries.forEach(drop); entries.clear(); } }
  return { state, broken, prune, release, stats };
}
