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

const ORDINARY = /[^\s\\"'`$;|&<>()#@:/?,}[\]]+/y, VARIABLE = /\$(?:\w+|\{\w+\})/y, FIELD_SEPARATOR = /\$\{?IFS/y;
// \n, \x3b and the like: printf, echo -e or $'…' can turn them into a line break or an operator.
const ESCAPE = /^[nrtvfxuU0-7]/;
// What stands after a string in JSON.
const JSON_NEXT = /[,:]["'\s]|[\]}]+(?:["',\s]|$)/y;
const matchEnd = (re: RegExp, s: string, from: number) => { re.lastIndex = from; return re.test(s) ? re.lastIndex : 0; };
/**
 * Reads a command piece by piece and follows its quotes, also quotes inside a
 * quoted script or JSON. It knows comments, but not here-documents.
 */
class CommandReader {
  at = 0;
  /** What the last piece was. mark: an operator that is an ordinary character here. stop: the shell can start another word or command. */
  kind: 'text' | 'quote' | 'mark' | 'variable' | 'stop' = 'text';
  /** The last piece was in a quote that opened right before the URL or value being read, or later. */
  literal = false;
  /** literal, and the quote opened after its start. */
  inner = false;
  /** In {url,-o/etc/x} the comma starts another argument. */
  braced = false;
  private quote = ''; private quoteAt = 0; private nested = ''; private nestedAt = 0; private comment = false;
  readonly src: string;
  constructor(src: string) { this.src = src; }
  copy(): CommandReader { return Object.assign(new CommandReader(this.src), this); }
  private is(kind: CommandReader['kind'], length = 1): void { this.kind = kind; this.at += length; }
  /** own is where the URL or value being read starts. */
  next(own: number): void {
    const { src, quote } = this, from = this.at, run = matchEnd(ORDINARY, src, from);
    const opened = this.nested ? this.nestedAt : this.quoteAt, literal = quote !== '' && opened >= own;
    this.literal = literal; this.inner = literal && opened > own;
    if (run) return this.is('text', run - from);
    const c = src[from], after = src[from + 1] ?? '';
    switch (c) {
      case '\\':
        if (after === '"' && quote) return this.nest('\\"');
        if (after === '\\') return ESCAPE.test(src[from + 2] ?? '') ? this.is('mark', 3) : this.is('text', 2);
        if (after === "'" && quote === "'") return this.is('text');
        if (after === '$' && src[from + 2] !== '(' && !matchEnd(FIELD_SEPARATOR, src, from + 1)) return this.is('text', 2);
        if (/^[;|&<>()`$]/.test(after)) return this.is('mark', 2);
        if (/^\s?$/.test(after)) return this.is('stop');
        return quote && ESCAPE.test(after) ? this.is('mark', 2) : this.is('text', quote ? 1 : 2);
      case '"': case "'": {
        if (this.comment) return this.is('quote');
        if (quote && c !== quote) return literal && !this.nested ? this.is('text') : this.nest(c);
        this.quote = quote ? '' : c; this.quoteAt = from + 1; this.nested = '';
        return this.is(quote && matchEnd(JSON_NEXT, src, from + 1) ? 'stop' : 'quote');
      }
      case '$': {
        if (after === '(') return literal && quote === "'" ? this.is('mark', 2) : this.is('stop');
        if (!literal && matchEnd(FIELD_SEPARATOR, src, from)) return this.is('stop');
        if (quote === "'") return this.is('text');
        const end = matchEnd(VARIABLE, src, from);
        return end ? this.is('variable', end - from) : this.is(after === '{' ? 'stop' : 'variable');
      }
      case '`': return this.is(literal && quote === "'" ? 'mark' : 'stop');
      case ';': case '|': case '&': case '<': case '>': case '(': case ')': return this.is(literal ? 'mark' : 'stop');
      case ',': case '}': return this.is(this.braced && !literal ? 'stop' : 'text');
      case '#':
        if (!quote && /^[\s;|&<>()]?$/.test(src[from - 1] ?? '')) this.comment = true;
        return this.is('text');
      case '@': case ':': case '/': case '?': case '[': case ']': return this.is('text');
    }
    if (c === '\n') this.comment = false;
    this.is('stop');
  }
  private nest(mark: string): void {
    const end = this.at + mark.length, closes = this.nested === mark;
    if (closes) this.nested = ''; else if (!this.nested) { this.nested = mark; this.nestedAt = end; }
    // The string in the script or JSON is over, and what follows is not part of the URL.
    this.is(closes && /[,)\]}+:.]/.test(this.src[end] ?? '') ? 'stop' : 'quote', mark.length);
  }
}

const HIDDEN = '[redacted]', HIDDEN_HOST = '[redacted-login-or-host]';
const SECRET_START = /(https?:\/\/)|(Bearer[ \t]+)|\\?[&?][\w.~%[\]-]{1,128}\\?=/gi;
// A token such as 12|abc…: here the | is no pipe.
const NUMBERED_TOKEN = /(\\?["'])?\d+\|(?=[A-Za-z0-9]{40})/y;
/**
 * redactText for a shell command, or text that may quote one. Hidden are the
 * login, path and query of a URL, bearer values and the token formats above.
 * The host stays as typed, and so do quotes and operators, because an approver
 * decides on the result. After a variable, a substitution or an operator the
 * text can be another argument or command: it stays visible too, secrets
 * included, except the value of a name=value pair in the word of a URL, and
 * except in a login or in quotes that open inside the word: there only the
 * operators and variables stay. Where a login can hold the host, because a
 * variable may be a /, "[redacted-login-or-host]" says so. An apostrophe in a
 * here-document can make a command look quoted.
 */
export function redactCommandText(s: string): { text: string; changed: boolean } {
  const src = redactTokens(s), space = /\s|$/g;
  let reader = new CommandReader(src), text = '', done = 0, wordEnd = 0, brace = -1, own = 0;
  // scan: where to look for the next secret. listed: the reader is after an
  // operator inside a quoted URL, where only name=value is hidden.
  let scan = 0, listed = false, found: RegExpExecArray | null | undefined;
  function find(): RegExpExecArray | null {
    if (found === undefined || (found && found.index < scan)) { SECRET_START.lastIndex = scan; found = SECRET_START.exec(src); }
    return found;
  }
  function hide(from: number, to: number, label = HIDDEN) {
    if (from < to) { text += src.slice(done, from) + label; done = to; }
  }
  /** Hides the rest of the word. Returns whether an operator in the quotes of the URL ended it. */
  function hideRest(): boolean {
    for (let chunk = reader.at;;) {
      scan = reader.at;
      if (scan < src.length) { reader.next(own); if (reader.kind === 'text') continue; }
      hide(chunk, scan); chunk = reader.at;
      if (scan >= src.length) return false;
      const { kind, literal, inner } = reader;
      if (kind !== 'quote' && !(kind === 'variable' && literal) && !(kind === 'mark' && inner)) return kind === 'mark';
    }
  }
  /** Hides the login and path of the URL whose scheme ends at reader.at. Returns what hideRest does. */
  function hideURL(): boolean {
    // The login ends at the last @ before the first / ? or #.
    const first = reader.at, ahead = reader.copy();
    let sign = -1, slash = -1, variable = -1;
    while (ahead.at < src.length) {
      const from = ahead.at; ahead.next(own);
      const last = src[ahead.at - 1];
      if (ahead.kind === 'stop' || (ahead.kind === 'text' && /[/?#]/.test(last))) break;
      if (ahead.kind === 'variable' && variable < 0) variable = from;
      else if (ahead.kind === 'text' && last === '@') sign = from;
      else if (ahead.kind === 'text' && last === '\\' && slash < 0) slash = from;
    }
    if (sign >= 0) {
      // Some clients read \ as /, so what is in front of it can be the host.
      let odd = slash >= 0 && slash < sign;
      if (odd && /^[\w.-]+(?::\d+)?$/.test(src.slice(first, slash))) { reader.at = slash; reader.next(own); odd = false; }
      const label = odd || (variable >= 0 && variable < sign) || src.slice(first, sign).includes(HIDDEN_HOST) ? HIDDEN_HOST : HIDDEN;
      let chunk = reader.at;
      while (reader.at < sign) {
        const from = reader.at; reader.next(own);
        if (reader.kind !== 'text') { hide(chunk, from, label); chunk = reader.at; }
      }
      hide(chunk, sign, label); reader.next(own);
    }
    const host = reader.at;
    let port = -1, bracket = false;
    // What is no port number is a password whose @ the shell cuts off.
    const endPort = (to: number) => { if (port >= 0 && !/^\d*$/.test(src.slice(port, to))) hide(port, to); };
    while (reader.at < src.length) {
      const from = scan = reader.at; reader.next(own);
      const { kind } = reader, c = src[reader.at - 1];
      if (kind === 'text') {
        if (/[/?#\\]/.test(c)) { endPort(from); return hideRest(); }
        if (c === '[' && from === host) bracket = true; else if (c === ']') bracket = false;
        else if (c === ':' && !bracket && port < 0) port = reader.at;
        continue;
      }
      endPort(from);
      if (kind === 'quote') { if (port >= 0) port = reader.at; continue; }
      port = -1;
      // An unquoted variable can hold spaces, unless it is the whole host.
      if (kind === 'variable' && (reader.literal || (from === host && /[:/?#]/.test(src[reader.at] ?? '')))) continue;
      return kind === 'mark' && (!reader.inner || hideRest());
    }
    endPort(src.length); scan = src.length;
    return false;
  }
  for (;;) {
    let sameURL = false;
    if (listed) {
      const from = reader.at, ahead = reader.copy();
      let end = from;
      while (end < src.length) { ahead.next(own); if (ahead.kind !== 'text') break; end = ahead.at; }
      const part = src.slice(from, end), name = part.search(/=/), next = find();
      sameURL = next !== null && next.index < end && (next[1] ?? next[2]) !== undefined && (name < 0 || next.index < from + name);
      if (!sameURL) {
        if (name >= 0) { reader.at = from + (/=[^=]/.test(part) ? name + 1 : 0); listed = hideRest(); }
        else { reader = ahead; scan = end; listed = end < src.length && ahead.kind === 'mark' && !ahead.inner; }
        continue;
      }
    }
    const m = find();
    if (!m) break;
    const start = m.index;
    while (reader.at < start) reader.next(Infinity);
    reader.at = start + m[0].length; listed = false;
    if (m[1] !== undefined) {
      if (!sameURL) own = start;
      if (start >= wordEnd) {
        let word = start;
        while (word > wordEnd && /\S/.test(src[word - 1])) word--;
        space.lastIndex = start; wordEnd = space.exec(src)!.index;
        brace = src.slice(word, wordEnd).indexOf('{'); if (brace >= 0) brace += word;
      }
      reader.braced = brace >= 0 && brace < start;
      listed = hideURL();
    } else if (m[2] !== undefined) {
      own = reader.at;
      const end = matchEnd(NUMBERED_TOKEN, src, own);
      if (end) { if (!/\d/.test(src[own])) reader.next(own); hide(reader.at, end - 1); reader.at = end; }
      listed = hideRest();
      // &name=value after a URL in the same word: a query, or a background
      // command with an assignment. The name says which.
    } else if (start < wordEnd) { own = reader.at; listed = hideRest(); }
    else scan = reader.at;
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
