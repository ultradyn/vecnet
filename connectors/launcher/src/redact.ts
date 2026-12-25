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

const matchEnd = (re: RegExp, s: string, from: number) => { re.lastIndex = from; return re.test(s) ? re.lastIndex : from; };
// How a shell reads a character. MARK: a quote or backslash that it removes. SPLITTING: a variable outside quotes,
// which can hold spaces. STOP: an operator or white space outside quotes.
const PLAIN = 0, MARK = 1, QUOTED = 2, VARIABLE = 3, SPLITTING = 4, STOP = 5;
const WORD = /[^ \t\n\\"'`$;|&<>(){]+/y, IN_DOUBLE_QUOTES = /[^\\"`$]+/y, VARIABLE_NAME = /\$(?:\w+|\{\w+\}|[?$!#@*-]|)/y;
/**
 * The kind of each character of a command, or undefined when it is not certain.
 * Read are plain words, '…', "…", a backslash before one character, $NAME and
 * ${NAME}, a # comment at the start of a word, and operators. Anything else,
 * such as $'…', $(…), a backtick, {a,b} or a here-document, is not guessed at:
 * one misread quote turns all quotes after it around.
 */
function readQuotes(s: string): Uint8Array | undefined {
  const kinds = new Uint8Array(s.length);
  let at = 0, double = false, word = false;
  const put = (kind: number, to: number) => { kinds.fill(kind, at, to); at = to; };
  while (at < s.length) {
    const c = s[at], after = s[at + 1] ?? '', inWord: boolean = word;
    word = true;
    if (c === '"') { double = !double; put(MARK, at + 1); }
    else if (c === '\\') {
      if (!after) return;
      // Before any other character in double quotes the backslash stays.
      if (double && !/[$`"\\\n]/.test(after)) { put(QUOTED, at + 1); continue; }
      word = inWord || after !== '\n';
      put(MARK, at + 1); put(QUOTED, at + 1);
    } else if (c === '$') {
      const end = matchEnd(VARIABLE_NAME, s, at);
      if (end === at + 1 && (double ? /[({[]/ : /[({['"]/).test(after)) return;
      put(double ? VARIABLE : SPLITTING, end);
    } else if (c === '`') return;
    else if (double) put(QUOTED, matchEnd(IN_DOUBLE_QUOTES, s, at));
    else if (c === "'") {
      const end = s.indexOf("'", at + 1);
      if (end < 0) return;
      put(MARK, at + 1); put(QUOTED, end); put(MARK, end + 1);
    } else if (c === '#' && !inWord) {
      const end = s.indexOf('\n', at);
      put(QUOTED, end < 0 ? s.length : end); word = false;
    } else if (/[ \t\n;|&<>()]/.test(c)) {
      if ((c === '<' || c === '(') && c === after) return;
      put(STOP, at + 1); word = false;
    } else if (c === '{') {
      if (after && !/[ \t\n}]/.test(after)) return;
      put(PLAIN, at + 1);
    } else put(PLAIN, matchEnd(WORD, s, at));
  }
  return double ? undefined : kinds;
}

const HIDDEN = '[redacted]', HIDDEN_HOST = '[host-not-readable]';
const SECRET_START = /(https?:\/\/)|Bearer\s+/gi;
const HOST = /(?:[\w.-]+|\[[\da-f:.]+\])(?::\d*)?/iy, AFTER_HOST = /[/?#;|&<>()`"']/;
const SEPARATOR = /[;|&<>()`]/, ACTIVE = /[;|&<>()`$\\"']/, QUOTE = /["']/, AFTER_STRING = /[\s,:.+)\]};|&<>]/;
// These have a shell read their joined arguments again, so quotes do not keep a word together.
const JOINING = /\b(?:eval|ssh|watch|parallel)\b/;
/**
 * redactText for a shell command, or text that may quote one. Hidden are the
 * login, path and query of a URL, bearer values and the token formats above.
 * An approver decides on the result, so quotes, operators and variables stay
 * visible. So does the text after an operator or an unquoted variable, except
 * the value of a name=value pair. When readQuotes is not certain, everything
 * up to the next space is hidden, as redactText does.
 * unsure: a hidden part may be another argument or command, or the host. A
 * hidden part without it is the value of a header in quotes, or continues a
 * word that is shown, also for a second shell that reads quoted text again.
 */
export function redactCommandText(s: string): { text: string; changed: boolean; unsure: boolean } {
  const src = redactTokens(s);
  let found: RegExpExecArray | null | undefined, foundFrom = 0;
  function find(from: number): RegExpExecArray | null {
    if (found === undefined || from < foundFrom || (found && found.index < from)) { SECRET_START.lastIndex = foundFrom = from; found = SECRET_START.exec(src); }
    return found;
  }
  if (!find(0) && src === s) return { text: s, changed: false, unsure: false };
  const read = readQuotes(src), kinds = read ?? new Uint8Array(src.length).fill(QUOTED), brace = src.indexOf('{'), joined = JOINING.test(src.replace(/["'\\]/g, ''));
  // An earlier command can set a variable, and a later one can have a shell read the text again.
  const several = kinds.some((kind, i) => kind === STOP && /[;|&<>()\n]/.test(src[i]));
  // alone: the quotes hold nothing but this URL or header.
  let text = '', done = 0, unsure = false, alone = false, space = -1, stop = -1;

  function spaceFrom(at: number): number {
    if (space < at) for (space = at; space < src.length && !/\s/.test(src[space]);) space++;
    return space;
  }
  /** Where the URL or value that starts at start is over at the latest. A quote in front of it, as in JSON, ends it too. */
  function endOf(start: number, at: number): number {
    if (stop < at) for (stop = at; stop < spaceFrom(at) && kinds[stop] !== STOP;) stop++;
    const close = read && kinds[start - 1] === QUOTED && QUOTE.test(src[start - 1]) ? src.indexOf(src[start - 1], at) : -1;
    if (close < 0 || close >= stop || !AFTER_STRING.test(src[close + 1] ?? ' ')) return stop;
    return kinds[close - 1] === MARK && close > at ? close - 1 : close;
  }
  /** Whether i is a quote that opens a word, or its value as in --url="…". */
  function opens(i: number): boolean {
    return kinds[i] === MARK && QUOTE.test(src[i]) && (i === 0 || kinds[i - 1] === STOP || kinds[i - 1] === PLAIN);
  }
  /** Whether a shell, or a second one, can act on this character. In {url,-o/etc/x} the comma starts another argument. */
  function active(i: number): boolean {
    const c = src[i];
    if (kinds[i] === MARK && c === '\\') return /\s/.test(src[i + 1]) || active(i + 1);
    return kinds[i] >= VARIABLE || ACTIVE.test(c) || (brace >= 0 && brace < i && /[,}]/.test(c));
  }
  /** Hides all but the active characters. loose: what is hidden here does not continue a word that is shown. */
  function hide(at: number, end: number, loose: boolean, label = HIDDEN): void {
    for (let from = at; ; at++) {
      if (at < end && !active(at)) continue;
      if (from < at) { text += src.slice(done, from) + label; done = at; label = HIDDEN; unsure ||= loose || !read; }
      if (at >= end) return;
      from = at + 1; loose ||= kinds[at] !== MARK && !(alone && !several && kinds[at] === VARIABLE);
    }
  }
  /** Shows the rest of the word without its values, up to the next secret. Returns where to look for that. */
  function showRest(at: number, loose = false): number {
    const end = spaceFrom(at);
    while (at < end) {
      const values = kinds[at] !== STOP || src[at] === '&', part = ++at, next = find(part)?.index ?? Infinity;
      let equals = -1;
      for (; at < end && at < next && kinds[at] !== STOP && !SEPARATOR.test(src[at]); at++)
        if (values && equals < 0 && src[at] === '=') equals = at;
      // With nothing after the = it is the padding of a token.
      const padding = equals >= 0 && at < next && /^=+["']*$/.test(src.slice(equals, at));
      if (equals >= 0) hide(padding ? part : equals + 1, at, loose || padding);
      if (at >= next) return next;
    }
    return end;
  }
  /** Hides the login and path of a URL. A path is hidden only after a host that is plain text. */
  function hideURL(start: number, at: number): number {
    alone = !joined && opens(start - 1);
    const end = endOf(start, at);
    // Clients skip extra slashes, and some read \ as one.
    let host = at, sign = -1, odd = false;
    while (host < end && /[\\/"']/.test(src[host])) host++;
    for (let i = host; i < end && !/[/?#]/.test(src[i]); i++) if (src[i] === '@') sign = i;
    if (sign >= 0) {
      for (let i = host; i < sign && !odd; i++) odd = kinds[i] !== MARK && active(i);
      hide(host, sign, odd, odd ? HIDDEN_HOST : HIDDEN);
      for (host = sign + 1; host < end && kinds[host] === MARK && QUOTE.test(src[host]);) host++;
    }
    // A URL in this one has a login of its own.
    const inner = read && find(host)?.index;
    let path = Math.min(matchEnd(HOST, src, host), end);
    if (typeof inner === 'number' && inner < path) return inner;
    const named = path > host;
    while (path < end && kinds[path] === MARK && QUOTE.test(src[path])) path++;
    if (!named || (path < end && !AFTER_HOST.test(src[path]))) { hide(host, end, true, HIDDEN_HOST); return showRest(end); }
    // Some clients take a quoted operator as part of the host.
    if (read && path < end && !/[/?#"']/.test(src[path])) return showRest(path, true);
    if (path < end && /[/?#]/.test(src[path])) path++;
    const next = read && find(path)?.index;
    let over = path;
    while (over < end && over !== next && !(read && (kinds[over] === SPLITTING || SEPARATOR.test(src[over])))) over++;
    hide(path, over, false);
    return over === next ? over : showRest(over);
  }
  function hideToken(start: number, at: number): number {
    const before = src.slice(Math.max(0, start - 74), start), header = /(?:^|["'])(?:[\w-]{1,64}: {0,8})?$/.exec(before);
    const first = header ? start - before.length + header.index : -1;
    alone = !joined && (first === 0 || (opens(first) && kinds[at - 1] === QUOTED));
    // Outside quotes the next line, and the word after NAME=Bearer, is a command.
    if (kinds[at - 1] === STOP && (src.slice(start, at).includes('\n') || (before.endsWith('=') && /(?:^|[\s;|&(])[A-Za-z_]\w{0,64}=$/.test(before)))) return at;
    const end = endOf(start, at);
    hide(at, end, !alone);
    return showRest(end);
  }
  for (let scan = 0, m; (m = find(scan));) {
    const at = m.index + m[0].length;
    // The word can end in Bearer, with the value after the space.
    scan = Math.max(at, (m[1] === undefined ? hideToken(m.index, at) : hideURL(m.index, at)) - 6);
  }
  text += src.slice(done);
  return { text, changed: text !== s, unsure: unsure || (!read && text !== s) };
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
