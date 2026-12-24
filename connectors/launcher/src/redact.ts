import type { Log } from '../../hub-client/src/ports.ts';

// Pattern data from t3-bridge/src/redaction.mjs (scrubForDisplay), extended
// with the hub's own secret formats: vn_<kind>_ (auth.NewSecret), whsec_
// (webhook.NewSecret), vat_/vrt_/vac_ (OAuth tokens and codes) and rt_ (blob
// read tokens). No bridge code is imported.
/** Credentials only: bearer values and the token formats above. URLs are kept. */
export function redactSecrets(s: string): string {
  return redactTokens(s.replace(/Bearer\s+\S+/gi, 'Bearer [redacted]'));
}
function redactTokens(s: string): string {
  return s
    // whsec_ keys are standard Base64 (+ / =); the hub's other secrets are base64url.
    .replace(/whsec_[A-Za-z0-9+/=_-]+/g, '[redacted]')
    .replace(/(?:crsr_|vn_[A-Za-z0-9]+_|\bv(?:at|rt|ac)_)[A-Za-z0-9_-]+/g, '[redacted]')
    // Blob read tokens: base64url of a payload far longer than any identifier.
    .replace(/\brt_[A-Za-z0-9_-]{32,}/g, '[redacted]');
}
export function redactText(s: string): { text: string; changed: boolean } {
  const text = redactSecrets(s).replace(/https?:\/\/[^\s)]+/gi, url => {
    try { return `${new URL(url).origin}/[redacted]`; } catch { return '[redacted-url]'; }
  });
  return { text, changed: text !== s };
}

// What a secret or a URL can be made of in a command: it ends where the shell
// could start another word or command. A backslash belongs to it only before
// punctuation that is never an operator, because eval drops the backslash.
const PLAIN = String.raw`[^\s()|;&<>"'${'`'}\\$]`;
const ESCAPED = String.raw`\\[?=+/%~#:!,.*{}[\]^-]`;
const RUN = `${PLAIN}*(?:${ESCAPED}${PLAIN}*)*`;
// In {url,-o/etc/x} the comma starts another argument.
const BRACED_RUN = `(?:(?![,}])${PLAIN}|${ESCAPED})*`;
const VARIABLE = String.raw`\$(?:\w+(?!\w)|\{\w+\})`;
const PARAM = String.raw`[\w.~%[\]-]{1,128}`;
const BEARER = new RegExp(String.raw`(Bearer[ \t]+(?:\\?["'])?)(?:(\d+\|)[A-Za-z0-9]{40,}|(?=[^\s])${RUN})`, 'gi');
const URL_OR_PARAM = new RegExp(String.raw`(https?://)|\\?[&?]${PARAM}\\?=`, 'gi');
// The login, up to its last @, and a host that is one variable.
const URL_HEAD = new RegExp(String.raw`(https?://)((?:(?![/?#])${PLAIN}|${VARIABLE})*@)?(${VARIABLE}(?=[:/?#]))?`, 'iy');
const LOGIN_PART = new RegExp(String.raw`(${VARIABLE}|@$)|[^$@]+(?:@(?!$)[^$@]*)*`, 'g');
const QUOTED_PART = new RegExp(String.raw`(\$\{?\w*\}?|&${PARAM}=)|[^&$;|<>()]+`, 'g');
/** Keeps what the pattern captures and hides the rest of what it matches. */
const hide = (s: string, part: RegExp) => s.replace(part, (_, shown?: string) => shown ?? '[redacted]');

/**
 * redactText for a shell command, or text that may quote one. An approver
 * decides on the result, so everything that could run stays visible: only the
 * login, path and query of a URL and the token formats above are hidden.
 */
export function redactCommandText(s: string): { text: string; changed: boolean } {
  const src = redactTokens(s.replace(BEARER, (all: string, head: string, id?: string) =>
    all.length === head.length ? all : `${head}${id ? '[redacted]|' : ''}[redacted]`));
  const run = new RegExp(RUN, 'y'), bracedRun = new RegExp(BRACED_RUN, 'y'), quotedURL = /[^\s"'`\\]*/y, space = /\s|$/g;
  // quote is the shell quote open at `at`, which began at `opened`; brace is
  // the first { of the word that ends at wordEnd.
  let text = '', done = 0, wordEnd = 0, brace = -1, at = 0, quote = '', opened = -1;
  const take = (re: RegExp, from: number) => { re.lastIndex = from; return re.exec(src)!; };
  for (let m = take(URL_OR_PARAM, 0); m; m = take(URL_OR_PARAM, Math.max(done, m.index + m[0].length))) {
    const start = m.index;
    if (m[1] === undefined) {
      // &name=value after a URL in the same word: a query, or a background
      // command with an assignment. The name says which.
      const from = start + m[0].length, value = start < wordEnd ? take(run, from)[0] : '';
      if (value) { text += `${src.slice(done, from)}[redacted]`; done = from + value.length; }
      continue;
    }
    for (; at < start; at++) {
      const c = src[at];
      if (c === '\\' && quote !== "'") at++;
      else if (quote ? c === quote : c === '"' || c === "'") { quote = quote ? '' : c; opened = at; }
    }
    if (start >= wordEnd) {
      let word = start;
      while (word > wordEnd && /\S/.test(src[word - 1])) word--;
      wordEnd = take(space, start).index;
      brace = src.slice(word, wordEnd).indexOf('{'); if (brace >= 0) brace += word;
    }
    // The host stays as typed, because parsers disagree about odd ones.
    const [head, scheme, login = '', host = ''] = take(URL_HEAD, start), from = start + head.length;
    const rest = take(brace >= 0 && brace < start ? bracedRun : run, from)[0], path = rest.search(/[/?#]/);
    text += src.slice(done, start) + scheme + hide(login, LOGIN_PART) + host +
      (path < 0 || rest.length === path + 1 ? rest : `${rest.slice(0, path)}/[redacted]`);
    done = from + rest.length;
    // A URL that fills its quotes: operators are part of it, unless the quoted
    // text is itself a script. Hide what is between them and leave them visible.
    if (!quote || opened !== start - 1) continue;
    const whole = take(quotedURL, start)[0], end = start + whole.length;
    if (src[end] === quote && !whole.includes('$(')) { text += hide(src.slice(done, end), QUOTED_PART); done = end; }
  }
  text += src.slice(done);
  return { text, changed: text !== s };
}

/** Every string (and key) in a JSON-like value with credentials redacted, structurally. */
export function redactSecretsIn<T>(value: T): T {
  if (typeof value === 'string') return redactSecrets(value) as T;
  if (Array.isArray(value)) return value.map(v => redactSecretsIn(v)) as T;
  if (value && typeof value === 'object') return Object.fromEntries(Object.entries(value).map(([k, v]) => [redactSecrets(k), redactSecretsIn(v)])) as T;
  return value;
}

export function scrubEnv(env: Readonly<Record<string, string | undefined>>, allow: string[]): Record<string, string> {
  return Object.fromEntries(Object.entries(env).filter(([key, value]) => value !== undefined &&
    (allow.includes(key) || !/^(?:VECNET_.*|.*_(?:API_KEY|AUTH_TOKEN|BASE_URL|SECRET|TOKEN|PASSWORD))$/i.test(key)))) as Record<string, string>;
}

export function redactingLog(inner: Log): Log {
  const forbidden = /^(text|body|content|prompt|credential|secret|token)$/i;
  function scrub(value: unknown, seen = new Set<object>()): unknown {
    if (typeof value === 'string') return redactText(value).text;
    if (value === null || typeof value !== 'object') return value;
    if (seen.has(value)) return '[circular]';
    seen.add(value);
    const result: unknown = Array.isArray(value) ? value.map(v => scrub(v, seen)) :
      Object.fromEntries(Object.entries(value).filter(([k]) => !forbidden.test(k)).map(([k,v]) => [redactText(k).text, scrub(v, seen)]));
    seen.delete(value);
    return result;
  }
  const write = (level: keyof Log) => (msg: string, meta?: Record<string, unknown>) =>
    inner[level](redactText(msg).text, meta === undefined ? undefined : scrub(meta) as Record<string, unknown>);
  return { info: write('info'), warn: write('warn'), error: write('error') };
}
