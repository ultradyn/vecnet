// Retry timing shared by the durable event pump and ephemeral activity feed.
export function retryDelay(backoff, random) {
  return Math.min(30000, Math.round(backoff * (0.8 + 0.4 * random())));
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
