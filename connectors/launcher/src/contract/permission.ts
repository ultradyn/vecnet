import { createHash } from 'node:crypto';
import { realpathSync, lstatSync, readlinkSync } from 'node:fs';
import { dirname, basename, resolve, relative, isAbsolute } from 'node:path';
import { PermissionRefused } from '../backend.ts';
import type { LaunchPermission, PermissionDraft, Grant, PermissionMode, PermissionRequest } from '../backend.ts';
import { hidesMore, redactArguments, redactCommandText, redactShownText, redactText } from '../redact.ts';
import { readSchema, validateSchema } from './metadata.ts';

const schema = readSchema('launch-permission');
export function validateLaunchPermission(x: unknown): string[] { return validateSchema(schema, x); }
export function hasShellOperators(line: string): boolean { return /[;|&`<>()\r\n]/.test(line); }

// Keep .. until native realpath has followed symlinks. Resolve the nearest
// existing ancestor too: a not-yet-created file beneath a
// symlink must not look confined just because realpath(file) returns ENOENT.
export function canonical(path: string, depth = 0): string {
  if (depth > 128) throw new PermissionRefused('cannot resolve permission path');
  const absolute = isAbsolute(path) ? path : `${process.cwd()}/${path}`;
  try { return realpathSync.native(absolute); }
  catch (e) {
    const code = (e as NodeJS.ErrnoException).code;
    if (code !== 'ENOENT') throw new PermissionRefused('cannot resolve permission path');
    const parent = dirname(absolute);
    if (parent === absolute) throw new PermissionRefused('cannot resolve permission path');
    try {
      if (lstatSync(absolute).isSymbolicLink()) {
        const link = readlinkSync(absolute);
        return canonical(isAbsolute(link) ? link : `${parent}/${link}`,depth+1);
      }
    } catch (e) {
      if ((e as NodeJS.ErrnoException).code !== 'ENOENT') throw new PermissionRefused('cannot resolve permission path');
    }
    return resolve(canonical(parent,depth+1),basename(absolute));
  }
}
function within(root: string, path: string): boolean {
  const rel = relative(root,path);
  return rel === '' || (!isAbsolute(rel) && rel !== '..' && !rel.startsWith('../') && !rel.startsWith('..\\'));
}
function jsonBytes(x: unknown): number { return Buffer.byteLength(JSON.stringify(x)); }
/** Shortens s to max units of size by leaving out its middle, and says how much is missing. */
function cutMiddle(s: string, max: number, unit: 'bytes' | 'characters', size: (s: string) => number): string {
  const total = size(s); if (total <= max) return s;
  const note = (n: number) => ` …[${n} ${unit} left out]… `, half = Math.floor((max - size(note(total))) / 2);
  function fit(chars: string[]): string[] {
    let n = 0, i = 0;
    while (i < chars.length && (n += size(chars[i])) <= half) i++;
    return chars.slice(0,i);
  }
  const head = fit([...s.slice(0,max)]).join(''), tail = fit([...s.slice(-max)].reverse()).reverse().join('');
  return `${head}${note(total - size(head) - size(tail))}${tail}`;
}
// JSON's escaping can make a truncated UTF-8 string larger than its byte slice.
function truncateJSONText(s: string, budget: number): string {
  let lo = 0, hi = s.length;
  while (lo < hi) {
    const mid = Math.ceil((lo + hi) / 2);
    if (jsonBytes(s.slice(0,mid)) <= budget) lo = mid; else hi = mid - 1;
  }
  return s.slice(0,lo).replace(/[\uD800-\uDBFF]$/,'');
}
/** A requested path with ~ expanded, relative to the workspace. Its links and .. are left for canonical. */
export function absolutePath(p: string, root: string, home: string): string {
  const expanded = p === '~' ? home : (/^~[\\/]/.test(p)) ? `${home}/${p.slice(2)}` : p;
  return isAbsolute(expanded) ? expanded : `${root}/${expanded}`;
}
export interface PermissionContext {
  machineId: string; jobId: string; permissionMode: PermissionMode; preset: string;
  backend: string; workspaceRoot: string; home: string;
}
/**
 * The complete canonical permission: paths resolved and classified against the
 * workspace, nothing redacted or shortened. Routing decides on this object, so
 * a long command line or path list cannot push a privileged operation past the
 * published copy's size cap (finishPermission).
 */
export function canonicalPermission(draft: PermissionDraft, ctx: PermissionContext): LaunchPermission {
  const root = canonical(ctx.workspaceRoot);
  const path = (p: string) => canonical(absolutePath(p,root,ctx.home));
  const paths = draft.paths?.map(p => { const full = path(p.path); return { ...p, path: full, in_workspace: within(root,full) }; });
  const given = draft.command && { ...draft.command, ...(draft.command.cwd === undefined ? {} : { cwd: path(draft.command.cwd) }) };
  const command = given && { ...given,
    // A command the backend mapping or the redaction could not read may hold anything.
    shell_operators: (given.line === undefined && !given.argv?.length) || hidesMore({ ...draft, command:given, paths }) ||
      [given.line ?? '',...given.argv ?? []].some(hasShellOperators),
  };
  const outside = paths?.some(p=>!p.in_workspace) || (command?.cwd !== undefined && !within(root,command.cwd)) ? true :
    !command && draft.fidelity.paths === 'enforced' && paths !== undefined && paths.length > 0 && paths.every(p=>p.in_workspace) ? false : 'unknown';
  return {
    ...draft, v:1,machine_id:ctx.machineId,job_id:ctx.jobId,permission_mode:ctx.permissionMode,preset:ctx.preset,backend:ctx.backend,
    workspace_root:root,outside_workspace:outside,redacted:draft.options.some(o=>redactShownText(o.label).changed),backend_raw_truncated:false,
    command,paths,
  };
}
const MAX_NESTING = 64;
/** Whether x has more than MAX_NESTING objects and arrays inside each other. A loop, because the input can be deep enough to overflow the stack. */
function tooDeep(x: unknown): boolean {
  let level = [x];
  for (let depth = 0; level.length; depth++) {
    level = level.filter(v => v !== null && typeof v === 'object');
    if (depth === MAX_NESTING) return level.length > 0;
    level = level.flatMap(v => Object.values(v as object));
  }
  return false;
}
/** The published copy of a permission: redacted and bounded to 6 KiB. Never route on it. */
export function finishPermission(draft: PermissionDraft, ctx: PermissionContext): LaunchPermission {
  return finishPermissions(draft,ctx).published;
}
/** full is the redacted copy before anything was shortened. unsure: what is hidden in the command, tool, host or paths, or in the raw request, may be more than secrets. */
export interface FinishedPermission { full: LaunchPermission; published: LaunchPermission; unsure: { named: boolean; raw: boolean } }
export function finishPermissions(draft: PermissionDraft, ctx: PermissionContext): FinishedPermission {
  if (tooDeep(draft.backend_raw)) throw new PermissionRefused('backend permission nested too deeply');
  let raw: string;
  try { raw = JSON.stringify(draft.backend_raw); if (raw === undefined) throw new Error(); }
  catch { throw new PermissionRefused('backend permission must be JSON serialisable'); }
  const sha256 = createHash('sha256').update(raw).digest('hex');
  const p: LaunchPermission = { ...canonicalPermission(draft,ctx), options:[] }, unsure = { named: hidesMore({ ...p, command:{ cwd:p.command?.cwd } }), raw: false };
  // Only the command is read as shell text. The reason and the raw request can repeat it. No other field is
  // looked up here: an argument can also equal the workspace root, a kind or the tool's name.
  const commandText = new Map<string,string>();
  // Redact values structurally, never the serialised JSON (a bearer regex could
  // eat quotes and produce invalid JSON). Cover reason, argv and raw keys;
  // option labels are redacted during final normalization below.
  function scrubText(value: string, inRaw = false): string {
    const known = inRaw ? commandText.get(value) : undefined; if (known !== undefined) return known;
    const r = redactShownText(value); if (r.changed) p.redacted = true;
    if (inRaw && r.unsure) unsure.raw = true;
    return r.text;
  }
  /** Two keys can read the same once redacted, or on the card. Each keeps its entry: the later one gets a number, and never the name of another key. */
  function scrubKeys(keys: string[]): string[] {
    const look = (key: string) => block(JSON.stringify(key)), taken = new Set<string>(), next = new Map<string,number>();
    const kept = keys.map(key=>{
      const text = scrubText(key,true), free = text === key && !taken.has(look(key));
      if (free) taken.add(look(key));
      return { text, free };
    });
    return kept.map(({ text, free })=>{
      if (free) return text;
      const as = look(text);
      let name = text, n = next.get(as) ?? 1;
      while (taken.has(look(name))) name = `${text} (${++n})`;
      next.set(as,n); taken.add(look(name)); p.redacted = true; return name;
    });
  }
  function scrub(value: unknown, inRaw = false): unknown {
    if (typeof value === 'string') return scrubText(value,inRaw);
    if (Array.isArray(value)) return value.map(v=>scrub(v,inRaw));
    if (!value || typeof value !== 'object') return value;
    const keys = Object.keys(value), names = inRaw ? scrubKeys(keys) : keys;
    return Object.fromEntries(Object.values(value).map((v,i)=>[names[i],scrub(v,inRaw)]));
  }
  const { command, ...rest } = JSON.parse(JSON.stringify(p)) as LaunchPermission;
  if (command?.line !== undefined) {
    const r = redactCommandText(command.line); commandText.set(command.line,r.text);
    p.redacted ||= r.changed; unsure.named ||= r.unsure; command.line = r.text;
  }
  if (command?.argv) {
    const r = redactArguments(command.argv); command.argv.forEach((word,i)=>commandText.set(word,r.argv[i]));
    p.redacted ||= r.changed; unsure.named ||= r.unsure; command.argv = r.argv;
  }
  if (command?.cwd !== undefined) command.cwd = scrubText(command.cwd);
  const { backend_raw, reason, ...named } = rest;
  const redacted = { ...scrub(named) as LaunchPermission, ...(command ? { command } : {}),
    ...(reason === undefined ? {} : { reason: commandText.get(reason) ?? scrubText(reason) }), backend_raw: scrub(backend_raw,true) };
  redacted.redacted = p.redacted;
  // Finalize options after request redaction: scrubbing a deduplication suffix
  // can collapse labels again. IDs are opaque; refuse ones unsafe to publish
  // rather than rewrite the backend's decision mapping.
  redacted.options = approvalOptions(draft.options,false).map(o=>({id:o.optionId,label:o.label,grants:o.grants}));
  const full = structuredClone(redacted), rawText = JSON.stringify(redacted.backend_raw);
  if (Buffer.byteLength(rawText) > 4096) {
    redacted.backend_raw = truncateJSONText(rawText,4096);
    redacted.backend_raw_truncated = true; redacted.backend_raw_sha256 = sha256; redacted.redacted = true;
  }
  if (jsonBytes(redacted) > 6144) {
    if (redacted.command?.line !== undefined) redacted.command.line = cutMiddle(redacted.command.line,1024,'bytes',s=>jsonBytes(s)-2);
    if (redacted.paths) redacted.paths = redacted.paths.slice(0,32);
    redacted.redacted = true;
    // The prescribed 1 KiB / 32-path fallback alone cannot bound an arbitrary
    // raw request or long filenames. Shed raw preview first, then optional data;
    // never shorten identities or change the meaning of an option id.
    if (jsonBytes(redacted) > 6144) {
      redacted.backend_raw = ''; redacted.backend_raw_truncated = true; redacted.backend_raw_sha256 = sha256;
    }
    while (jsonBytes(redacted) > 6144 && redacted.paths?.length) redacted.paths.pop();
    if (jsonBytes(redacted) > 6144) { delete redacted.reason; delete redacted.tool; delete redacted.host; }
    if (jsonBytes(redacted) > 6144 && redacted.command) { delete redacted.command.argv; delete redacted.command.cwd; }
  }
  if (jsonBytes(redacted) > 6144 || validateLaunchPermission(redacted).length) throw new PermissionRefused('invalid or oversized backend permission');
  return { full, published: redacted, unsure };
}

// Text an approver reads. The request comes from the agent, so nothing in it
// may disappear, reorder what is shown or pass for the launcher's own words.
const INVISIBLE = /(?![\n\t ])[\p{Cc}\p{Cf}\p{Cs}\p{Z}\p{Default_Ignorable_Code_Point}\u2800]/gu;
const asEscape = (c: string) => `\\u{${c.codePointAt(0)!.toString(16)}}`;
const visible = (s: string) => s.replace(INVISIBLE,asEscape);
// Not {21,}: a pattern with a lower limit and no upper one overflows the stack on a run of about 6 MB.
const gaps = (s: string) => s.replace(/[ \t]+/g,run=>run.length > 20 ? ` [${run.length} spaces] ` : run);
/** s on one line, with ⏎ for its line breaks. */
function oneLine(s: string): string {
  return gaps(visible(s).replaceAll('⏎',asEscape)).replace(/\n[ \t\n]*/g,run=>{
    const n = run.split('\n').length - 1; return n === 1 ? ' ⏎ ' : ` ⏎×${n} `;
  }).replaceAll('\t',' ').trim();
}
const utf8 = (s: string) => Buffer.byteLength(s);
/** A code block that its content cannot close: the web UI renders the text as markdown. */
function fence(s: string): string {
  const mark = '`'.repeat((s.match(/`+/g) ?? []).reduce((n,run)=>Math.max(n,run.length),2) + 1);
  return `${mark}\n${s}\n${mark}`;
}
// A repeated group, as in /\n(?:[ \t]*\n){9,}/, overflows the stack on millions of line breaks.
const block = (s: string) => gaps(visible(s).replace(/\n[ \t\n]*\n/g,run=>{ const n = run.split('\n').length - 2; return n < 9 ? run : `\n[${n} empty lines]\n`; }))
  .replace(/`{33}`*/g,run=>`[${run.length} backticks]`);
const quoted = (s: string) => `'${s.replaceAll("'","'\\''")}'`;
const shownWord = (s: string) => { const line = oneLine(s); return /[\s'",]/.test(line) ? quoted(line) : line; };

// Loops, because /`+$/ takes quadratic time on a long run inside the text.
function withoutBackticks(s: string): string {
  let from = 0, to = s.length;
  while (from < to && s[from] === '`') from++;
  while (to > from && s[to - 1] === '`') to--;
  return s.slice(from,to);
}

const QUESTION_MAX = 512, INLINE_TEXT = 4096, TEXT_MAX = 16 * 1024, RAW_MIN = 1024;
/** What an answer allows beyond this request, and the label that says so itself. The agent can choose the label. */
const LASTING: Partial<Record<Grant, { applies: string; said: RegExp }>> = {
  session: { applies: 'for the rest of the session', said: /\bsession\b/i },
  always: { applies: 'always, also to later requests', said: /\balways\b|\bdon['’]t ask again\b/i },
};
// Further on in a label these words can belong to the command that it names, as in --no-verify. Behind a comma only the verbs
// count: "Yes, no need to ask again" allows. A number or a key, as in "1. No" and "[n] No", can stand in front.
const DENIES = /^\W*(?:\d+\W+|\w[\])}.:]\W*)?(?:(?:please|always) ){0,2}(?:deny|reject|decline|refuse|cancel|no|never|not|stop|block|abort|escalate)\b|, (?:and )?(?:deny|reject|decline|refuse|cancel|block|abort)\b|\b(?:do not|don['’]?t)\b(?! (?:ask|prompt)\b)/i;
const saysGrant = (label: string, said: RegExp) => said.test(label) && !DENIES.test(label) && !/\b(?:once|only|not)\b/i.test(label);
/** Labels for the list in brackets, or their number: one with other characters could pass for the end of that list. */
function named(labels: string[], max: number): string {
  const list = labels.map(label=>`"${label}"`).join(', ');
  return list.length <= max && labels.every(label=>/^[\p{L}\p{N} ,.'’…-]+$/u.test(label)) ? list : `${labels.length} of the answers`;
}
const VERBS = { delete: 'Delete', move: 'Move', write: 'Write', read: 'Read' };
/**
 * What the person who decides sees: the question, and the message text with the
 * details. full is the redacted request before shortening, and offered are the
 * backend's own options. The question itself says when any part of the request
 * is hidden, or missing from either of them. inputUnread as in PermissionRequest.
 */
export function approvalCard({ full, published, unsure }: FinishedPermission, summary: string, offered: PermissionRequest['options'], inputUnread = false): { question: string; text: string } {
  const { command, host, tool } = full, order = Object.keys(VERBS);
  // The adapter named the paths, but its tool kind does not say what happens to them.
  const accessUnknown = full.fidelity.paths === 'reported' && full.kind !== 'edit';
  const verb = (access: keyof typeof VERBS) => accessUnknown && access === 'write' ? 'Use' : VERBS[access];
  const paths = [...full.paths ?? []].sort((a,b)=>Number(a.in_workspace)-Number(b.in_workspace) || order.indexOf(a.access)-order.indexOf(b.access));
  const line = command?.line ?? command?.argv?.map(word=>/^[\w./:@%+,=-]+$/.test(word) ? word : quoted(word)).join(' ');
  const target = host && `${host.protocol ? `${host.protocol}://` : ''}${host.name}${host.port ? `:${host.port}` : ''}`;
  const cwd = command?.cwd !== undefined && command.cwd !== full.workspace_root ? command.cwd : undefined;

  let textCut = false;
  function bounded(s: string, max: number): string {
    const cut = cutMiddle(s,max,'bytes',utf8); textCut ||= cut !== s; return cut;
  }
  const field = (name: string, value: string | undefined) => value === undefined ? [] : [`${name}: ${bounded(oneLine(value),512)}`];
  const before = [...field('request',summary),...field('tool',tool),...field('runs in',command?.cwd),...field('connects to',target),
    ...(command?.line !== undefined && command.argv ? field('argument list',JSON.stringify(command.argv)) : [])];
  // A button holds 64 characters, and the rest of its label can be what it allows.
  const answers = offered.map(o=>({ label: optionLabel(o.label), button: published.options.find(p=>p.id===o.id)?.label }));
  const answerCut = answers.some(a=>a.button !== undefined && !a.button.startsWith(a.label)), answerLost = answers.some(a=>a.button === undefined);
  const lasting = published.options.flatMap(o=>{ const grant = LASTING[o.grants]; return grant ? [{ label: o.label, ...grant }] : []; });
  const unsaid = lasting.filter(o=>!saysGrant(o.label,o.said)).map(o=>o.label);
  // The label can say the opposite of what the answer does.
  const allowing = published.options.filter(o=>['once','session','always'].includes(o.grants) && DENIES.test(o.label)).map(o=>o.label);
  const answerLines = [...answers.flatMap(a=>a.button === a.label ? [] : field(a.button === undefined ? 'answer left out' : `answer "${a.button}"`,a.label)),
    ...allowing.map(label=>`answer "${label}" allows the request`),...lasting.map(o=>`answer "${o.label}" applies: ${o.applies}`)].join('\n');
  const after = [...(answerLines ? [bounded(answerLines,4096)] : []),
    ...(full.reason === undefined || withoutBackticks(full.reason) === line ? [] : field("agent's reason",full.reason)),...field('workspace',full.workspace_root),
    `stays inside the workspace: ${full.outside_workspace === 'unknown' ? 'not known' : full.outside_workspace ? 'no' : 'yes'}`];
  const pathLines = paths.map(p=>`${verb(p.access) === 'Use' ? 'access not stated, treated as write' : p.access}${p.in_workspace ? '' : ', outside the workspace'}: ${shownWord(p.path)}`).join('\n');
  const commandText = line === undefined ? '' : block(line), room = TEXT_MAX - RAW_MIN - 512 - utf8([...before,...after].join('\n'));
  const shownCommand = bounded(commandText,Math.max(room - utf8(pathLines),room / 2)), shownPaths = bounded(pathLines,room - utf8(shownCommand));
  // Only the raw request holds the arguments of a tool call, and what a
  // reported call without a command does. A field named command does not mean
  // that the tool runs it. Otherwise the raw request is there when it fits.
  const moreInput = inputUnread && (full.kind === 'network' || full.kind === 'edit');
  const toolFirst = full.kind === 'mcp_tool' || moreInput || (inputUnread && full.kind === 'other' && paths.length > 0) || (line !== undefined && full.fidelity.kind === 'reported' && (full.kind !== 'exec' || inputUnread));
  const rawNeeded = toolFirst || (line === undefined && (full.fidelity.kind === 'reported' || (!paths.length && !target)));
  const unsureParts = unsure.named || (rawNeeded && unsure.raw) || offered.some(o=>redactShownText(o.label).unsure);
  let text = [...(unsureParts ? ['This request is too complex to show safely. A part shown as [redacted] or [host-not-readable] can be a command, an argument or the real host. Only the agent\'s own session has the whole request.'] : []),
    ...(line === undefined ? [] : [fence(shownCommand)]),
    `Details:\n${fence([...before,...(shownPaths ? [shownPaths] : []),...after].join('\n').replace(/`{33}`*/g,run=>`[${run.length} backticks]`))}`].join('\n\n');
  const compact = JSON.stringify(full.backend_raw), rawRoom = INLINE_TEXT - utf8(text) - 128;
  const raw = block(compact.length > INLINE_TEXT ? compact : JSON.stringify(full.backend_raw,null,1));
  const rawShown = rawNeeded || utf8(raw) <= rawRoom;
  if (rawShown) text += `\n\nRequest from the backend:\n${fence(bounded(raw,Math.max(rawRoom,RAW_MIN)))}`;

  const run = line === undefined ? '' : oneLine(line), parts = (p: LaunchPermission) => JSON.stringify([p.command,p.paths,p.host,p.tool,p.reason]);
  /**
   * The question with each name in it cut to max characters; undefined when
   * the command, or with cutCommand a readable part of it, does not fit after
   * them. tight names only the tool.
   */
  function ask(max: number, cutCommand: boolean, tight = false): string | undefined {
    let shortened = false;
    function brief(value: string, max: number): string {
      const cut = cutMiddle(value,max,'characters',s=>s.length); shortened ||= cut !== value; return cut;
    }
    const say: string[] = [], toolName = () => tool === undefined ? 'a tool the adapter does not name' : `tool ${brief(shownWord(tool),max)}`;
    const toolSaid = toolFirst || (full.kind === 'other' && !paths.length && !target && line === undefined);
    if (toolSaid) say.push(`Use ${toolName()}${rawNeeded ? ', with the input shown in the message' : ''}`);
    const by = full.kind === 'network' && full.fidelity.kind === 'reported' && !toolSaid ? ` with ${toolName()}` : '';
    if (target) say.push(`Connect to ${brief(shownWord(target),max)}${by}`);
    else if (full.kind === 'network') say.push(`Use the network, at a host the request does not name${by && `,${by}`}`);
    if (paths.length) {
      let list = '', last = '', shown = 0;
      for (const p of paths) {
        const next = `${list}${p.access === last ? ', ' : `${list && '. '}${verb(p.access)} `}${brief(shownWord(p.path),max)}`;
        if (shown && next.length > 2 * max) break;
        list = next; last = p.access; shown++;
      }
      if (shown < paths.length) { list += ` and ${paths.length - shown} more`; shortened = true; }
      if (accessUnknown && !toolSaid && paths.some(p=>p.access === 'write')) list += ` with ${toolName()}`;
      say.push(list);
    } else if (full.kind === 'edit') say.push('Change files the request does not name');
    if (tight && (target || paths.length)) { say.splice(toolSaid ? 1 : 0,Infinity,'Use files or hosts named in the message'); shortened = true; }
    if (line !== undefined) say.push(`Run${cwd === undefined ? '' : tight ? ' in a directory named there' : ` in ${brief(shownWord(cwd),max)}`}: `);
    else if (full.kind === 'exec' || command) say.push('Run a command the request does not name');
    function start(): string {
      const attached = utf8(text) > INLINE_TEXT, whole = `${textCut ? 'more' : 'full'} text ${attached ? 'attached' : 'in the message'}`;
      const flags = [...(full.outside_workspace === true ? ['outside the workspace'] : []),
        ...(unsureParts || moreInput ? ['parts hidden, which may be commands or the host'] : full.redacted ? ['parts hidden'] : []),
        ...(shortened ? [`shortened, ${whole}`] : attached ? [whole] : []),...(textCut ? ['details cut'] : []),
        ...(rawShown ? [] : ['raw request not in the message']),...(answerCut ? ['answers shortened'] : []),...(answerLost ? ['answers left out'] : []),
        ...(allowing.length ? [`allows the request: ${named(allowing,tight ? 0 : 140)}`] : []),
        ...(unsaid.length ? [`applies to later requests too: ${named(unsaid,tight ? 0 : 140)}`] : []),
        ...(parts(full) === parts(published) ? [] : ['launch.permission shortened'])];
      return `${flags.length ? `[${flags.join('; ')}] ` : ''}${say.join('. ')}`;
    }
    if (start().length + run.length <= QUESTION_MAX) return start() + run;
    if (!cutCommand) return;
    shortened = true;
    const lead = start(), room = QUESTION_MAX - lead.length;
    return tight || room >= Math.min(run.length,128) ? lead + (run && brief(run,room)) : undefined;
  }
  // A name gives way before the command does, and the command keeps both ends.
  return { question: (ask(120,false) ?? ask(48,true) ?? ask(48,true,true))!, text };
}

const LABEL_MAX = 64;
function optionLabel(label: string): string { return visible(redactShownText(label).text.replace(/[\r\n\t ]+/g,' ')).trim() || 'Option'; }
function cutLabel(label: string, max: number): string {
  return label.length <= max ? label : `${label.slice(0,max-1).replace(/[\uD800-\uDBFF]$/,'').trimEnd()}…`;
}
export function approvalOptions(opts: PermissionRequest['options'], escalate: boolean): Array<{ label: string; optionId: string; grants: Grant }> {
  const ordered = opts.length > 7 ? [...opts.filter(o=>['deny','deny_always','cancel'].includes(o.grants)),...opts.filter(o=>!['deny','deny_always','cancel'].includes(o.grants))].slice(0,7) : opts;
  const used = new Set<string>(escalate ? ['escalate'] : []);
  const ids = new Set<string>();
  const result = ordered.map(o=>{
    if (!o.id || ids.has(o.id)) throw new PermissionRefused('invalid backend option ids');
    if (redactText(o.id).changed) throw new PermissionRefused('unsafe backend option id');
    ids.add(o.id);
    const text = optionLabel(o.label);
    let label = cutLabel(text,LABEL_MAX), n = 1;
    while (used.has(label)) { const suffix = `(${++n})`; label = `${cutLabel(text,LABEL_MAX-suffix.length)}${suffix}`; }
    used.add(label); return {label,optionId:o.id,grants:o.grants};
  });
  if (escalate) {
    if (ids.has('escalate')) throw new PermissionRefused('reserved backend option id');
    result.push({label:'escalate',optionId:'escalate',grants:'deny'});
  }
  if (result.length < 2) throw new PermissionRefused('approval needs at least two options');
  return result;
}
