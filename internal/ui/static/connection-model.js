// Retry timing shared by the durable event pump and ephemeral activity feed.
export function retryDelay(backoff, random) {
  return Math.min(30000, Math.round(backoff * (0.8 + 0.4 * random())));
}

// deadline is the signal of one request: it aborts with the caller's signal, or
// after ms, when late() turns true. done() must follow once the request has
// settled, or the caller's signal keeps the listener.
export function deadline(ms, signal) {
  const own = new AbortController(), stop = () => own.abort();
  let late = false;
  const timer = setTimeout(() => { late = true; stop(); }, ms);
  if (signal && signal.aborted) stop();
  else if (signal) signal.addEventListener('abort', stop, { once: true });
  return {
    signal: own.signal,
    late: () => late,
    done() { clearTimeout(timer); if (signal) signal.removeEventListener('abort', stop); },
  };
}

// Both streams keep visible views fresh. An activity-only outage matters too.
export function connectionState(events, activity) {
  const states = [events, activity];
  return ['stopped', 'reconnecting', 'connecting'].find(state => states.includes(state)) || 'live';
}
