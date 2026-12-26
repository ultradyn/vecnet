import type { Log } from '../../hub-client/src/ports.ts';

// Pattern data from t3-bridge/src/redaction.mjs (scrubForDisplay), extended
// with the hub's own secret formats: vn_<kind>_ (auth.NewSecret), whsec_
// (webhook.NewSecret), vat_/vrt_/vac_ (OAuth tokens and codes) and rt_ (blob
// read tokens). No bridge code is imported.
/** Credentials only: bearer values and the token formats above. URLs are kept. */
export function redactSecrets(s: string): string {
  return redactTokens(s.replace(/Bearer\s+\S+/gi, 'Bearer [redacted]'));
}
const TOKENS = [
  // whsec_ keys are standard Base64 (+ / =); the hub's other secrets are base64url.
  /whsec_[A-Za-z0-9+/=_-]+/g,
  /(?:crsr_|vn_[A-Za-z0-9]+_|\bv(?:at|rt|ac)_)[A-Za-z0-9_-]+/g,
  // Blob read tokens: base64url of a payload far longer than any identifier. Not {32,}, which overflows the stack on millions of characters.
  /\brt_[A-Za-z0-9_-]{32}[A-Za-z0-9_-]*/g,
];
// In whsec_auth=Bearer VALUE the pattern takes the word Bearer too. It is kept, because VALUE is hidden only behind it.
const glued = (token: string, next = ' ') => /bearer(?=\s$)|https?(?=:$)/i.exec(token.slice(-6) + next)?.[0] ?? '';
function redactTokens(s: string): string {
  return TOKENS.reduce((text, token) => text.replace(token, (m, at: number, all: string) => `[redacted]${glued(m, all[matchEnd(/\\*/y, all, at + m.length)])}`), s);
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
 * such as $'…', $(…), a backtick, {a,b}, a here-document or a line continued
 * with a backslash, is not guessed at: one misread quote turns all quotes after
 * it around.
 */
function readQuotes(s: string): Uint8Array | undefined {
  const kinds = new Uint8Array(s.length);
  let at = 0, double = false, word = false;
  const put = (kind: number, to: number) => { kinds.fill(kind, at, to); at = to; };
  while (at < s.length) {
    const c = s[at], after = s[at + 1] ?? '', inWord = word;
    word = true;
    if (c === '"') { double = !double; put(MARK, at + 1); }
    else if (c === '\\') {
      if (!after || after === '\n') return;
      // Before any other character in double quotes the backslash stays.
      if (double && !/[$`"\\]/.test(after)) { put(QUOTED, at + 1); continue; }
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
// It ends with a space: a backslash behind the last one belongs to the next word, which can be a program.
const SECRET_START = /(https?:\/\/)|Bearer\\*\s(?:[\\\s]*\s)?/gi;
const HOST = /(?:[\w.-]+|\[[\da-f:.]+\])(?::\d*)?/iy, AFTER_HOST = /[/?#;|&<>()`"']/;
const ACTIVE = /[;|&<>()`$\\"']/, QUOTE = /["']/, AFTER_STRING = /[\s,:.+)\]}]/;
// Programs that run their arguments or read code, wherever one is named, and the options that hand code to others.
const RUNS = /^(?:(?:ba|da|a|z|k|mk|c|tc|fi|pw|r|s|mo)?sh|powershell|cmd|busybox|toybox|eval|exec|source|command|builtin|coproc|trap|env|xargs|parallel|watch|entr|time|timeout|nohup|nice|ionice|setsid|stdbuf|unbuffer|script|flock|chroot|unshare|nsenter|strace|tmux|screen|at|batch|systemd-run|sudo|su|doas|pkexec|runuser|runas|npx|bunx|uvx|python|pypy|perl|ruby|node|nodejs|deno|bun|php|lua|tclsh|expect|osascript|[gmn]?awk|g?sed)[\d.]*(?:\.exe)?$/i;
const TAKES_CODE = /^-\w*c|^-ok|^--(?:command|exec|eval)\b/;
// What stands in front of a word that a shell is certain to read as code. The repeats are bounded, or millions of them overflow the stack.
const BEFORE_CODE = String.raw`(?:(?:sudo|env|exec|nohup|time)[ \t]+){0,4}(?:(?:/[\w./-]*/)?(?:ba|da|z|k)?sh(?:[ \t]+(?:-\w*o[ \t]+\w+|-\w*(?![oO])\w|--(?:login|norc|noprofile))){0,8}?[ \t]+-\w*c|eval|ssh[ \t]+\w[\w@.-]*)`;
const CODE_IN_LINE = new RegExp(String.raw`(?:^|(?<![<>])[;|&\n])[ \t]*${BEFORE_CODE}[ \t]+(?=["'])`, 'g'), CODE_IN_WORDS = new RegExp(`^${BEFORE_CODE}$`);
const ASSIGNMENT = /[A-Za-z_]\w*\+?=/y, PARAMETER = /&[\w.%[\]-]+=/y;
/** Whether each token that redactTokens hides is a whole value, and not a path, such as whsec_/home/u, or a piece of a name. In a URL, hideSecrets decides. */
function wholeTokens(s: string): boolean {
  return s.split(/\s+/).every(word => {
    const before = word.split(/https?:\/\//i, 1)[0];
    return TOKENS.every(token => [...before.matchAll(token)].every(m =>
      !glued(m[0]) && (m[0].includes('/') ? /[=:]["']?$/ : /^$|["'=:]$/).test(word.slice(Math.max(m.index - 2, 0), m.index)) && /["',&)\]}]/.test(word[m.index + m[0].length] ?? '"')));
  });
}
const nameOf = (word: string) => /^https?:/i.test(word) ? '' : word.slice(Math.max(word.lastIndexOf('/'), word.lastIndexOf('\\')) + 1);
/** Whether program is a plain name, with nothing hidden in it, and no word names something that would read the others again. */
function plainCall(program: string | undefined, words: string[]): boolean {
  return program !== undefined && /^(?!\.$)[\w.~/+@%-]+$/.test(program) &&
    !words.some(word => RUNS.test(nameOf(word)) || TAKES_CODE.test(word) || /\bIFS\b/.test(word));
}
/** Whether src is one simple command that plainCall accepts: no operator, and no variable that the shell splits. */
function isPlainCall(src: string, kinds: Uint8Array): boolean {
  const words: string[] = [];
  let word = '', from = 0, start = -1, program: string | undefined;
  for (let at = 0; at <= src.length; at++) {
    const kind = at < src.length ? kinds[at] : STOP;
    if (kind === SPLITTING || (kind === STOP && /[^ \t]/.test(src[at] ?? ' '))) return false;
    if (kind === MARK || kind === STOP) { word += src.slice(from, at); from = at + 1; }
    if (kind !== STOP) { if (start < 0) start = at; continue; }
    if (start < 0) continue;
    // With a quote in its name, NAME=value is no assignment but the program.
    if (program === undefined && matchEnd(ASSIGNMENT, src, start) === start) program = word;
    words.push(word); word = ''; start = -1;
  }
  return plainCall(program, words);
}
/** readQuotes for code. An operator in front of an @ can belong to the password of a URL, so it ends nothing. */
function readCode(s: string): Uint8Array | undefined {
  const kinds = readQuotes(s);
  if (kinds) for (const m of s.matchAll(/https?:\/{2,}[^\s/?#]*@/gi)) for (let i = m.index; i < m.index + m[0].length; i++) if (kinds[i] === STOP) kinds[i] = QUOTED;
  return kinds;
}
/** readQuotes, and in code for a shell also the operators that this shell acts on. */
function readCommand(s: string): Uint8Array | undefined {
  const kinds = readQuotes(s);
  if (kinds) for (const m of s.matchAll(CODE_IN_LINE)) {
    let end = m.index + m[0].length;
    if (kinds.subarray(m.index, end).some(kind => kind !== PLAIN && kind !== STOP)) continue;
    const at: number[] = [];
    for (; end < s.length && kinds[end] !== STOP; end++) if (kinds[end] !== MARK) at.push(end);
    // A variable that is filled in first can hold a quote.
    const code = at.some(i => kinds[i] >= VARIABLE) ? undefined : readCode(at.map(i => s[i]).join(''));
    if (code) at.forEach((i, n) => { if (code[n] === STOP) kinds[i] = STOP; });
  }
  return kinds;
}
/**
 * Hides the login, path and query of a URL, and bearer values. read holds the
 * kind of each character when that is certain; without it everything up to the
 * next white space is hidden. Quotes, operators and variables stay visible. In a
 * word only an operator that a shell acts on ends the hidden part: what follows
 * it is shown, except the value of a name=value pair behind an &.
 * loose: a hidden part is not one whole value behind text that is shown.
 */
function hideSecrets(src: string, read?: Uint8Array): { text: string; loose: boolean } {
  let found: RegExpExecArray | null | undefined, foundFrom = 0;
  function find(from: number): RegExpExecArray | null {
    if (found === undefined || from < foundFrom || (found && found.index < from)) { SECRET_START.lastIndex = foundFrom = from; found = SECRET_START.exec(src); }
    return found;
  }
  if (!find(0)) return { text: src, loose: false };
  const kinds = read ?? new Uint8Array(src.length).fill(QUOTED), brace = src.indexOf('{');
  // The number that approvalOptions puts behind a label that is already redacted is no part of the value.
  if (!read) for (const m of src.matchAll(/(?:\[redacted\]|…)\(\d\)(?!\S)/g)) kinds[m.index + m[0].length - 3] = STOP;
  // Where no shell acts on the &, &name= starts the next part of a query.
  const query = read !== undefined || /^https?:\/\/\S+$/i.test(src);
  let text = '', done = 0, loose = false, space = -1, stop = -1;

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
  /** Whether a shell, or a second one, can act on this character. In {url,-o/etc/x} the comma starts another argument. */
  function active(i: number): boolean {
    const c = src[i];
    if (kinds[i] === MARK && c === '\\') return /\s/.test(src[i + 1]) || active(i + 1);
    return kinds[i] >= VARIABLE || (ACTIVE.test(c) && !(query && matchEnd(PARAMETER, src, i) > i)) || (brace >= 0 && brace < i && /[,}]/.test(c));
  }
  /** Hides all but the active characters. apart: what is hidden here does not continue a word that is shown. */
  function hide(at: number, end: number, apart: boolean, label = HIDDEN): void {
    const start = at;
    let hidden = false, variable = false;
    for (let from = at; ; at++) {
      if (at < end && !active(at)) continue;
      if (from < at) {
        // Behind an active character stands more than the value, unless it only ends a sentence or a list.
        loose ||= label === HIDDEN_HOST || (apart && (from === start || /[^.,:!?\]]/.test(src.slice(from, at))));
        text += src.slice(done, from) + label; done = at; label = HIDDEN; hidden = true;
      }
      if (at >= end) break;
      // A quote that the shell removes does not end the value.
      from = at + 1; variable ||= src[at] === '$'; apart ||= kinds[at] !== MARK || !QUOTE.test(src[at]);
    }
    loose ||= hidden && variable;
  }
  /**
   * Shows the rest of the word without its values, up to the next secret, and returns where to look for that. Behind
   * anything but an operator that a shell acts on, such as the closing quote of a URL in JSON, it hides all but punctuation.
   */
  function showRest(at: number): number {
    const end = spaceFrom(at);
    while (at < end) {
      const acts = kinds[at] === STOP, values = src[at] === '&', part = ++at, next = find(part)?.index ?? Infinity;
      let equals = -1;
      for (; at < end && at < next && kinds[at] !== STOP; at++)
        if (values && equals < 0 && src[at] === '=') equals = at;
      // With nothing after the = it is the padding of a token.
      const padding = equals >= 0 && at < next && /^=+["']*$/.test(src.slice(equals, at));
      if (!acts) { if (/[^\]})"',.;:!?\\]/.test(src.slice(part, at))) hide(part, at, true); }
      else if (equals >= 0) hide(padding ? part : equals + 1, at, padding);
      if (at >= next) return next;
    }
    return end;
  }
  /** Hides the login and path of a URL. A path is hidden only after a host that is plain text. */
  function hideURL(start: number, at: number): number {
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
    const noPath = path < end && !/[/?#]/.test(src[path]);
    if (path < end && !noPath) path++;
    const next = (read && find(path)?.index) ?? Infinity, over = Math.min(next, end);
    hide(path, over, noPath);
    return over === next ? over : showRest(over);
  }
  function hideToken(start: number, at: number): number {
    const end = endOf(start, at);
    // Outside quotes the value is a word of its own: another argument or, after NAME=Bearer or a line break, a command.
    hide(at, end, kinds.subarray(start, at).includes(STOP) || /[\r\n]/.test(src.slice(start, at)));
    return showRest(end);
  }
  for (let scan = 0, m; (m = find(scan));) {
    const at = m.index + m[0].length;
    scan = m[1] === undefined ? hideToken(m.index, at) : hideURL(m.index, at);
    // The word can end in Bearer, and in backslashes behind it, with the value after the space.
    while (scan > at && src[scan - 1] === '\\') scan--;
    scan = Math.max(at, scan - 6);
  }
  return { text: text + src.slice(done), loose };
}

/** unsure: a hidden part may be more than a secret, such as another argument, a command or the host. */
interface Redacted { text: string; changed: boolean; unsure: boolean }
/**
 * redactText for a shell command. An approver decides on the result, so it is
 * unsure unless all of this is certain: the text is one simple command, no
 * program in it reads its arguments again, no variable is split or stands in a
 * hidden part, and each hidden part is one whole value and not the program.
 */
export function redactCommandText(s: string): Redacted {
  const src = redactTokens(s);
  if (src === s && src.search(SECRET_START) < 0) return { text: s, changed: false, unsure: false };
  const read = readCommand(src), { text, loose } = hideSecrets(src, read), changed = text !== s;
  return { text, changed, unsure: changed && (loose || !read || !isPlainCall(src, read) || !wholeTokens(s)) };
}
/** redactCommandText for a command that is given as its words. No shell reads them, except one that is code for it. */
export function redactArguments(argv: string[]): { argv: string[]; changed: boolean; unsure: boolean } {
  const words = argv.map(redactTokens), plain = plainCall(words[0], words);
  const code = words.findIndex((_, i) => i < 16 && CODE_IN_WORDS.test(words.slice(0, i).map(word => /^\S+$/.test(word) ? word : '""').join(' ')));
  // As in -H 'Authorization: Bearer' VALUE, the value can be the next word.
  const shown = words.map((word, i) => /bearer\s*$/i.test(words[i - 1] ?? '') ? { text: word && HIDDEN, loose: true } : hideSecrets(word, i === code ? readCode(word) : new Uint8Array(word.length).fill(QUOTED)));
  const changed = shown.some((word, i) => word.text !== argv[i]);
  return { argv: shown.map(word => word.text), changed, unsure: changed && (!plain || shown.some(word => word.loose) || !argv.every(wholeTokens)) };
}
/** Whether something hidden in a request may be more than a secret: in its command, or in the name of its tool, host, directory or a path. */
export function hidesMore(p: { command?: { line?: string; argv?: string[]; cwd?: string }; tool?: string; host?: { name: string }; paths?: Array<{ path: string }> }): boolean {
  return (p.command?.line !== undefined && redactCommandText(p.command.line).unsure) || (p.command?.argv !== undefined && redactArguments(p.command.argv).unsure) ||
    [p.tool, p.host?.name, p.command?.cwd, ...p.paths?.map(entry => entry.path) ?? []].some(name => name !== undefined && redactShownText(name).changed);
}
/** redactText for any other text an approver sees, such as a file's content. It is no command, so nothing in it is read as one. */
export function redactShownText(s: string): Redacted {
  const { text, loose } = hideSecrets(redactTokens(s));
  return { text, changed: text !== s, unsure: loose || !wholeTokens(s) };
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
