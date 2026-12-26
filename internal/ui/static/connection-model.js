// Retry timing shared by the durable event pump and ephemeral activity feed.
const FIRST = 1000, MAX = 30000;
const GRACE_MS = 30000; // after a restart hint (PROTOCOL §21.3)
// A stream that lasted this long had a working hub: at first the one, and twice as
// long each time up to the other, or a hub that cuts every stream after a few
// seconds would be asked about once a second.
const STEADY_MS = 1000, CALM_MS = 5000;
const HINT_MIN = 250; // a hub may ask for 0, and still be stopping
// Between the tries of two streams that are both down. On average that is at no
// time more tries than when each doubles its own wait from FIRST to MAX.
const GAPS = [1000, 1600, 1600, 1600, 1600, 1600, 6000, 8000, 8000, 15000];
const QUIET_TRIES = 3; // where GAPS goes on after the tries that a hint allowed
// After a hint both take turns at an even pace for about a minute, then at the
// last of GAPS. That is fewer tries than one a second from each for GRACE_MS.
const EVEN = 1600, EVEN_TRIES = 38;

function retryDelay(ms, random) {
  return Math.min(MAX, Math.round(ms * (0.8 + 0.4 * random())));
}

// createOutage is what a page's two streams share about a hub that does not
// answer: they take turns to try it, and the first that gets through wakes the
// other. A stream that is down alone doubles its own wait. The clock is the one
// that timers follow: the wall clock may be set back, and the tries put off.
export function createOutage(now = () => Math.round(performance.now())) {
  const down = new Set(), sleepers = new Set();
  // last: when the latest planned try is due; heard: until when a hint asked to wait; even: tries left at that pace
  let tries = 0, last = 0, heard = 0, quietUntil = 0, even = 0, woken = false;
  return {
    // For waitFor: ends a wait when tab does, or when the other stream is back.
    or: (tab = SHOWN) => ({ onChange(fn) { const off = tab.onChange(fn); sleepers.add(fn); return () => { off(); sleepers.delete(fn); }; } }),
    stream(random) {
      const me = { wait: FIRST };
      let since = -Infinity, steady = STEADY_MS, lost = false; // lost: it has no hub since it went down or paused
      const fall = () => {
        const at = now(), life = at - since;
        if (!lost && life >= steady) {
          steady = life >= CALM_MS ? STEADY_MS : Math.min(steady * 2, CALM_MS);
          me.wait = FIRST;
          woken = false;
          tries = down.size;
          if (!tries) last = quietUntil = even = 0;
        }
        lost = true;
        down.add(me);
        return at;
      };
      return {
        down: () => lost,
        // pause: it stops trying. The other is down alone then, and its wait goes
        // on where its share of the tries has brought it. A failure once this one
        // goes on is no new outage: it has not seen the hub since.
        pause() {
          down.delete(me);
          lost = true;
          for (const other of down) other.wait = Math.max(other.wait, Math.min(FIRST * 2 ** Math.ceil(tries / 2), MAX));
          // Hiding the tab cut both waits short: no planned try is due any more, but a
          // hint still holds. The even pace ends too: once shown both ask at once, on
          // top of its count, and go on where GAPS does after a hint.
          if (even && now() < quietUntil + GRACE_MS) tries = QUIET_TRIES;
          last = heard;
          even = 0;
        },
        // up: the hub answered. Only a sure answer starts the waits afresh, and
        // an outage wakes the other stream once, or a hub that hangs up after
        // each answer would be asked in a loop.
        up(sure) {
          if (sure) me.wait = FIRST;
          if (!lost) return;
          lost = false;
          down.delete(me);
          if (last === heard) last = 0; // the hub has answered since that hint
          heard = 0;
          since = now();
          if (woken) return;
          for (const other of down) other.wait = FIRST;
          if (!sleepers.size) return;
          woken = true;
          last = tries = 0; // a try that the wake cuts short is not due any more
          for (const fn of [...sleepers]) fn();
        },
        // hint and lost return how long to wait: about what the hub asked for
        // before a restart, or after a failure. Failures soon after a hint do
        // not grow it.
        hint(ms) {
          const again = now() < quietUntil, at = fall();
          const due = at + Math.round(Math.max(HINT_MIN, ms) * (0.8 + 0.4 * random()));
          quietUntil = at + ms + GRACE_MS;
          even = EVEN_TRIES;
          me.wait = FIRST;
          last = heard = again && last > at ? Math.min(last, due) : due;
          return due - at;
        },
        lost() {
          const at = fall(), quiet = at < quietUntil;
          if (down.size < 2) {
            const own = retryDelay(quiet ? FIRST : me.wait, random);
            me.wait = quiet ? FIRST : Math.min(me.wait * 2, MAX);
            tries++;
            last = at + Math.min(own, FIRST);
            return own;
          }
          // A tab that was hidden when the hint came may have tries left long after it.
          const paced = even > 0 && at < quietUntil + GRACE_MS;
          if (paced) { even--; tries = GAPS.length - 1; } else if (quiet) tries = QUIET_TRIES;
          const gap = retryDelay(paced ? EVEN : quiet ? FIRST : GAPS[Math.min(tries++, GAPS.length - 1)], random);
          // Never from a time further ahead than the longest hint, which is 72 s with
          // its random part.
          last = (last > at && last - at <= 3 * MAX ? last : at) + gap;
          return last - at;
        },
      };
    },
  };
}

// Whether the page's tab is hidden. Over HTTP/1.1 a browser opens six
// connections to a hub for all its tabs together, so a hidden one holds none:
// the pump asks now and then instead, and the activity feed closes.
export const tabOf = doc => ({
  hidden: () => doc.hidden,
  onChange(fn) { doc.addEventListener('visibilitychange', fn); return () => doc.removeEventListener('visibilitychange', fn); },
});
export const SHOWN = { hidden: () => false, onChange: () => () => {} };

// waitFor resolves after ms, or as soon as signal aborts or tab is hidden or
// shown. ms null leaves it to those two.
export function waitFor(ms, signal, tab = SHOWN) {
  return new Promise(resolve => {
    if (signal && signal.aborted) { resolve(); return; }
    const done = () => { clearTimeout(timer); off(); if (signal) signal.removeEventListener('abort', done); resolve(); };
    const timer = ms === null ? 0 : setTimeout(done, ms), off = tab.onChange(done);
    if (signal) signal.addEventListener('abort', done);
  });
}

// deadline is the signal of one request: it aborts with the caller's signal, at
// stop(), or after ms, when late() turns true. done() must follow once the
// request has settled, or the caller's signal keeps the listener.
export function deadline(ms, signal) {
  const own = new AbortController(), stop = () => own.abort();
  let late = false;
  const timer = setTimeout(() => { late = true; stop(); }, ms);
  if (signal && signal.aborted) stop();
  else if (signal) signal.addEventListener('abort', stop, { once: true });
  return {
    signal: own.signal,
    late: () => late,
    stop,
    done() { clearTimeout(timer); if (signal) signal.removeEventListener('abort', stop); },
  };
}

// Both streams keep visible views fresh. An activity-only outage matters too,
// but a feed that a hidden tab paused is none.
export function connectionState(events, activity) {
  const states = [events, activity];
  return ['stopped', 'reconnecting', 'connecting'].find(state => states.includes(state)) || 'live';
}
