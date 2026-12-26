export interface RouteCheckDeps {
  fetch?: typeof fetch;
  readFile(path: string): Promise<string | Uint8Array>;
  /** How long the request may take, the body of the reply included. The key file has as long before that. */
  timeoutMs?: number;
}
export interface Route { base_url: string; key_file?: string }
export interface RouteResult { ok: boolean; models: string[]; detail?: string }

const TIMEOUT_MS = 5_000;
// capabilities() and health() ask for the same routes, one right after the other.
const SHARED_MS = 5_000;
const AT_ONCE = 4;

/**
 * Calls end after ms in which the event loop ran. Each of the ten steps counts
 * once, however long the loop stands still in it: on Windows the reading of a
 * key file blocks it, also for the requests of other checks. Returns the cancel.
 */
function limit(ms: number, end: () => void): () => void {
  let steps = 10, timer: ReturnType<typeof setTimeout>;
  const next = () => { if (steps-- > 0) timer = setTimeout(next, ms / 10); else end(); };
  next();
  return () => clearTimeout(timer);
}

export async function checkRoute(route: Route, deps: RouteCheckDeps, signal?: AbortSignal): Promise<RouteResult> {
  let url: URL;
  try { url = new URL(route.base_url); } catch { return { ok: false, models: [], detail: 'not_loopback' }; }
  const host = url.hostname;
  const loopback = host === 'localhost' || host === '[::1]' || /^127(?:\.[0-9]{1,3}){3}$/.test(host);
  if (!loopback || !['http:', 'https:'].includes(url.protocol) || url.username || url.password) {
    return { ok: false, models: [], detail: 'not_loopback' };
  }
  if (signal?.aborted) return { ok: false, models: [], detail: 'aborted' };
  const controller = new AbortController();
  let end!: () => void;
  const ended = new Promise<never>((_resolve, reject) => { end = () => { reject(new Error('route check ended')); controller.abort(); }; });
  const timed = () => limit(deps.timeoutMs ?? TIMEOUT_MS, end);
  let cancel = timed();
  signal?.addEventListener('abort', end, { once: true });
  // Not the abort alone: it does not always end a fetch whose reply stalls after the headers.
  try { return await Promise.race([ask(url, route, deps, controller.signal, () => { cancel(); cancel = timed(); }), ended]); }
  catch { return { ok: false, models: [], detail: signal?.aborted ? 'aborted' : 'route_unavailable' }; }
  finally { cancel(); signal?.removeEventListener('abort', end); }
}

async function ask(url: URL, route: Route, deps: RouteCheckDeps, signal: AbortSignal, begins: () => void): Promise<RouteResult> {
  // A connection of its own: the server can drop one that is kept while the launcher stands still, and the next request on it fails.
  const headers = new Headers({ connection: 'close' });
  if (route.key_file) {
    const key = Buffer.from(await deps.readFile(route.key_file)).toString('utf8').trim();
    if (signal.aborted) throw new Error('route check ended'); // Its limits are over, and must not begin again.
    if (!key || /[\r\n]/.test(key)) return { ok: false, models: [], detail: 'invalid_key' };
    headers.set('authorization', `Bearer ${key}`);
  }
  url.pathname = `${url.pathname.replace(/\/+$/, '')}/models`;
  url.search = ''; url.hash = '';
  begins();
  const response = await (deps.fetch ?? fetch)(url, { method: 'GET', headers, redirect: 'error', signal });
  if (!response.ok) { void response.body?.cancel().catch(() => {}); return { ok: false, models: [], detail: 'route_unavailable' }; }
  const body: unknown = JSON.parse(await text(response, signal));
  if (!body || typeof body !== 'object' || !('data' in body) || !Array.isArray(body.data) || body.data.length === 0 ||
      !body.data.every(x => x && typeof x === 'object' && typeof x.id === 'string' && x.id.length > 0)) {
    return { ok: false, models: [], detail: 'invalid_models' };
  }
  // Model ids are display data too; never echo a key that a failing proxy reflects.
  const models = body.data.map((x: { id: string }) => x.id);
  const auth = headers.get('authorization')?.slice(7);
  if (auth && models.some(x => x.includes(auth))) return { ok: false, models: [], detail: 'invalid_models' };
  return { ok: true, models };
}

/** The body, read here because an abort does not always end response.json(), and its connection then stays open for minutes. */
async function text(response: Response, signal: AbortSignal): Promise<string> {
  if (!response.body) return '';
  const reader = response.body.getReader(), chunks: Uint8Array[] = [];
  signal.addEventListener('abort', () => { void reader.cancel().catch(() => {}); }, { once: true });
  for (;;) {
    const { done, value } = await reader.read();
    if (done) return new TextDecoder().decode(Buffer.concat(chunks));
    chunks.push(value);
  }
}

/**
 * checkRoute for one backend: at most four routes at a time, and one check for
 * all who ask for the same route while it runs or shortly after.
 */
export function createRouteChecks(deps: RouteCheckDeps & { now(): number }): (route: Route, signal?: AbortSignal) => Promise<RouteResult> {
  const recent = new Map<string, { result: Promise<RouteResult>; at?: number }>();
  const waiting: Array<() => void> = [];
  let running = 0;
  async function inTurn(route: Route): Promise<RouteResult> {
    if (running < AT_ONCE) running++;
    else await new Promise<void>(resolve => { waiting.push(resolve); });
    try { return await checkRoute(route, deps); }
    finally { const next = waiting.shift(); if (next) next(); else running--; }
  }
  function shared(route: Route): Promise<RouteResult> {
    const key = JSON.stringify([route.base_url, route.key_file]), last = recent.get(key);
    // The clock can be set back, and an answer must not count as new until it has caught up.
    const age = last?.at === undefined ? 0 : deps.now() - last.at;
    if (last && age >= 0 && age < SHARED_MS) return last.result;
    const entry: { result: Promise<RouteResult>; at?: number } = { result: inTurn(route) };
    void entry.result.then(() => { entry.at = deps.now(); });
    recent.set(key, entry);
    return entry.result;
  }
  return async (route, signal) => {
    const aborted: RouteResult = { ok: false, models: [], detail: 'aborted' };
    if (signal?.aborted) return aborted;
    const result = shared(route);
    if (!signal) return result;
    // One caller's abort does not end the check for the others.
    let end!: () => void;
    const ended = new Promise<RouteResult>(resolve => { end = () => resolve(aborted); });
    signal.addEventListener('abort', end, { once: true });
    try { return await Promise.race([result, ended]); } finally { signal.removeEventListener('abort', end); }
  };
}
