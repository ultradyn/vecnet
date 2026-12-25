// Inline image thumbnails: which attachments may be fetched and shown, and the
// object URLs made for them. Pure: the api and URL are handed in, no DOM.
// Attachments are untrusted (PROTOCOL §14.2): a thumbnail is fetched only for
// a declared raster type of at most 10 MiB or SVG of at most 2 MiB with hosted
// bytes. Served types/sizes are checked too; SVG is rasterized off-DOM first.
// Only raster object URLs may be handed to the view: a small copy for the
// thread, since a decoded original takes megabytes, and the original for the viewer.

import { mayWork, retryIn } from './avatar-model.js';

export const THUMB_TYPES = ['image/png', 'image/jpeg', 'image/gif', 'image/webp'];
export const THUMB_MAX = 10 << 20;
export const SVG_MAX = 2 << 20;
const SVG_TYPE = 'image/svg+xml';
const PARALLEL = 4;
// A fetch that never ends would hold one of those for good. Each gets the time it
// needs when all of them share a line of 32 KiB a second, and twice as long after
// each try that ran out of it (late), up to an hour.
const limit = (size, late) => Math.min(3600000, (30000 + PARALLEL * size / 32.768) * 2 ** late);
// The hub ends each download after 10 minutes (blobTransferTimeout). A fetch lost
// after CUT may have met that: from then on the images come one at a time, each
// with the whole line, and one that is cut twice stays a chip.
const CUT = 300000;

const SHA = /^[0-9a-f]{64}$/;
const essence = t => String(t || '').split(';')[0].trim().toLowerCase();
const rasterType = t => THUMB_TYPES.includes(essence(t));
const fits = (n, max = THUMB_MAX) => Number.isFinite(n) && n >= 0 && n <= max;
const NONE = Object.freeze({ state: 'none', url: null });

// eligible applies the declared checks. hosted is what the operator's
// history page says (its hosted_blobs, PROTOCOL §2.8): true when the hub
// hosts this message's bytes, false when it does not (reference-only or
// purged), undefined when the page did not say. A stored Message never holds
// a blob_url, so without that word an origin_url may mean reference-only
// bytes (§11), which the hub does not host: no fetch.
export function eligible(att, hosted) {
  if (!att || typeof att.sha256 !== 'string' || !SHA.test(att.sha256)) return false;
  const svg = essence(att.media_type) === SVG_TYPE;
  if ((!svg && !rasterType(att.media_type)) || !fits(att.size, svg ? SVG_MAX : THUMB_MAX)) return false;
  if (att.blob_url) return true;
  if (typeof hosted === 'boolean') return hosted;
  return !att.origin_url;
}

// createThumbCache holds each sha256 the view asked for. state() only reports:
// loading (or not asked for yet), ok, chip, or retry, a chip whose fetch may
// still work (mayWork). request() names the images near the view, the first to
// fetch first; each is fetched once, at most PARALLEL at a time, and one that left
// before its turn is not. onReady(sha256) says that a settled fetch changed what
// state() says. broken(sha256) marks an image that failed to decode; release()
// revokes every URL it made.
// rasterize turns an SVG and shrink any raster image into PNG bytes. full() is
// a URL of the image as it came (an SVG's raster), until drop() revokes it.
export function createThumbCache({ api, URL, rasterize, shrink, onReady = () => {} }) {
  const entries = new Map(); // sha256 -> { state, url, blob, busy, tries, late, cuts, timer, abort }
  const fulls = new Set();
  const stats = { fetches: 0, created: 0, revoked: 0 };
  let dead = false, near = [], running = 0, width = PARALLEL;

  const revoke = e => {
    e.blob = null;
    if (!e.url) return;
    URL.revokeObjectURL(e.url);
    e.url = null;
    stats.revoked++;
  };

  function fetchOne(sha, svg, size, e) {
    const was = e.state, ctl = new AbortController(), ended = () => { clearTimeout(e.timer); e.timer = 0; };
    e.abort = () => ctl.abort();
    e.timer = setTimeout(() => { e.late++; ctl.abort(); }, limit(size, e.late));
    const from = Date.now();
    e.busy = true;
    running++;
    stats.fetches++;
    let p;
    try { p = Promise.resolve(api.blob(sha, undefined, { signal: ctl.signal })); } catch (err) { p = Promise.reject(err); }
    p.finally(ended).then(async blob => {
      if (dead) return;
      if (svg) {
        if (!blob || essence(blob.type) !== SVG_TYPE || !fits(blob.size, SVG_MAX) || !rasterize) throw new Error('invalid SVG');
        blob = await rasterize(blob);
        if (dead) return;
        // The rasterizer returns bytes, not a URL: untrusted SVG URLs can
        // never escape through this cache, even on a failed conversion.
        if (!blob || essence(blob.type) !== 'image/png') throw new Error('not PNG');
      }
      if (!blob || !rasterType(blob.type) || !fits(blob.size)) throw new Error('not an image');
      const small = await shrink(blob);
      if (dead) return;
      if (!small || essence(small.type) !== 'image/png') throw new Error('not PNG');
      e.url = URL.createObjectURL(small);
      stats.created++;
      e.blob = blob;
      e.state = 'ok';
    }).catch(err => {
      if (dead) return;
      e.state = 'chip';
      if (!mayWork(err)) return;
      if (!ctl.signal.aborted && Date.now() - from > CUT) { width = 1; if (++e.cuts > 1) return; }
      e.state = 'retry';
      e.timer = setTimeout(() => { e.timer = 0; pump(); }, retryIn(e.tries++));
    }).then(() => {
      if (dead) return;
      e.busy = false;
      running--;
      pump();
      if (e.state !== was) onReady(sha);
    });
  }

  function state(att, hosted) {
    if (dead || !eligible(att, hosted)) return NONE;
    const e = entries.get(att.sha256);
    return { state: e ? e.state : 'loading', url: e ? e.url : null };
  }

  function request(list) {
    near = list;
    pump();
  }

  function pump() {
    for (const [att, hosted] of near) {
      if (dead || running >= width) return;
      if (!eligible(att, hosted)) continue;
      let e = entries.get(att.sha256);
      if (!e) entries.set(att.sha256, e = { state: 'loading', url: null, blob: null, busy: false, tries: 0, late: 0, cuts: 0, timer: 0, abort: null });
      if (!e.busy && !e.timer && (e.state === 'loading' || e.state === 'retry')) fetchOne(att.sha256, essence(att.media_type) === SVG_TYPE, att.size, e);
    }
  }

  function full(sha) {
    const e = entries.get(sha);
    if (dead || !e || !e.blob) return null;
    const url = URL.createObjectURL(e.blob);
    stats.created++;
    fulls.add(url);
    return url;
  }

  function drop(url) {
    if (!fulls.delete(url)) return;
    URL.revokeObjectURL(url);
    stats.revoked++;
  }

  function broken(sha) {
    const e = entries.get(sha);
    if (dead || !e) return;
    revoke(e);
    e.state = 'chip';
  }

  function release() {
    if (dead) return;
    dead = true;
    for (const e of entries.values()) { clearTimeout(e.timer); if (e.abort) e.abort(); revoke(e); }
    fulls.forEach(drop);
    entries.clear();
  }

  return { eligible, state, request, full, drop, broken, release, stats };
}
