import { realpathSync, statSync } from 'node:fs';
import { basename, dirname, isAbsolute, join, resolve } from 'node:path';
import type { Binding } from './engine.ts';
import { PrivateFileError, readPrivateFileSync } from '../private-files.ts';
import type { Environment } from '../../../hub-client/src/platform.ts';

export type FileState = { state: 'absent' | 'refused' | 'invalid' | 'unlocatable'; reason?: string }
  | { state: 'ok'; bindings: Binding[]; unusable: UnusableBinding[]; stored: Binding[] };
/** A row whose config or home is not there now. Nothing may run for it, but it
 * still reserves its recipient, thread and delivery state. */
export type UnusableBinding = { threadId: string; missing: 'config' | 'codex_home' };
const maxBytes = 1_048_576, maxBindings = 1024;
const threadPattern = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;
const timestamp = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/;
const text = (x: unknown): x is string => typeof x === 'string' && x.length <= 4096 && x.trim().length > 0 && !/[\x00-\x1f\x7f]/.test(x);

// Date.parse normalizes impossible calendar days; authority must reject those.
function validTimestamp(value: string): boolean {
  if (!timestamp.test(value)) return false;
  const [year, month, day] = value.slice(0, 10).split('-').map(Number);
  const date = new Date(0);
  date.setUTCFullYear(year, month - 1, day);
  return date.getUTCFullYear() === year && date.getUTCMonth() === month - 1 && date.getUTCDate() === day;
}

/** Match the CLI's hub identity: case/default-port normalization, no trailing slash. */
function hubIdentity(raw: string): string | undefined {
  try {
    const u = new URL(raw.trim());
    if (!['https:', 'http:'].includes(u.protocol) || !u.hostname || u.username || u.password) return;
    return u.protocol + '//' + u.host + decodeURIComponent(u.pathname).replace(/\/+$/, '');
  } catch { return; }
}

export function threadKey(b: Binding): string { return JSON.stringify([b.codexHome, b.threadId]); }
/** Expiry alone is a renewal. Everything else changes the engine/policy. */
export function bindingFingerprint(b: Binding): string {
  return JSON.stringify([b.configPath, b.generation, b.profile, b.as ?? '', b.hub, b.caller,
    b.codexHome, b.threadId, b.createdAt, b.idleDormantMs ?? null, b.attended]);
}

export function parseBinding(x: unknown): Binding | undefined {
  const row = parseRow(x);
  return row?.missing ? undefined : row?.binding;
}

/** Resolve what exists of a path, so that a deleted one can still be compared. */
function resolvedPath(path: string): string {
  const absolute = resolve(path), parent = dirname(absolute);
  try { return realpathSync(absolute); }
  catch { return parent === absolute ? absolute : join(resolvedPath(parent), basename(absolute)); }
}
function present(path: string, kind: 'isFile' | 'isDirectory'): boolean {
  try { return statSync(path)[kind](); } catch { return false; }
}

function parseRow(x: unknown): { binding: Binding; stored: Binding; stateDir: string; missing?: UnusableBinding['missing'] } | undefined {
  if (!x || typeof x !== 'object' || Array.isArray(x)) return;
  const r = x as Record<string, unknown>;
  const { profile, hub, caller, config_path: config, codex_home: home, thread_id: thread,
    generation, created_at: created, expires_at: expires, idle_dormant_hours: idle, attended } = r;
  const as = r.as === undefined ? '' : r.as;
  if (!text(profile) || !text(hub) || !text(caller) || typeof as !== 'string' || (as !== '' && !text(as)) ||
      !text(config) || !isAbsolute(config) || !text(home) || !isAbsolute(home) ||
      typeof generation !== 'string' || !/^[0-9a-f]{32}$/.test(generation) ||
      typeof thread !== 'string' || !threadPattern.test(thread) ||
      typeof created !== 'string' || !validTimestamp(created) || typeof expires !== 'string' || !validTimestamp(expires)) return;
  const createdAt = Date.parse(created), expiresAt = Date.parse(expires), normalizedHub = hubIdentity(hub);
  if (!normalizedHub || !Number.isFinite(createdAt) || !Number.isFinite(expiresAt) || expiresAt <= createdAt) return;
  if (idle !== undefined && (typeof idle !== 'number' || !Number.isFinite(idle) || idle < 0 || !Number.isSafeInteger(Math.round(idle * 3_600_000)))) return;
  if (attended !== undefined && typeof attended !== 'boolean') return;
  const configPath = resolvedPath(config), codexHome = resolvedPath(home);
  const missing = !present(configPath, 'isFile') ? 'config' : !present(codexHome, 'isDirectory') ? 'codex_home' : undefined;
  const binding: Binding = { configPath, generation, profile, ...(as ? { as } : {}), hub: normalizedHub, caller, codexHome,
    threadId: thread, createdAt, expiresAt, attended: attended === true, origin: 'explicit',
    ...(typeof idle === 'number' && idle > 0 ? { idleDormantMs: Math.round(idle * 3_600_000) } : {}) };
  // As in the CLI: the state is beside the config path as it was bound, not beside what a symlink there leads to.
  return { missing, binding, stored: { ...binding, configPath: resolve(config), codexHome: resolve(home) }, stateDir: resolvedPath(dirname(config)) };
}

/** JSON.parse validates syntax, but silently keeps the last duplicate property.
 * Scan its valid token stream as well, retaining decoded keys for each object.
 * Strings are consumed whole, so braces and escaped quotes in values cannot
 * affect nesting; separate objects may of course reuse the same property names. */
function parseAuthorityJSON(raw: string): unknown {
  const value: unknown = JSON.parse(raw);
  const tokens = /"(?:\\.|[^"\\])*"|[{}\[\]]/g;
  const stack: (Set<string> | undefined)[] = [];
  for (const token of raw.matchAll(tokens)) {
    const text = token[0];
    if (text === '{' || text === '[') {
      if (stack.length >= 128) throw new Error('authority_nesting');
      stack.push(text === '{' ? new Set<string>() : undefined);
    } else if (text === '}' || text === ']') stack.pop();
    else {
      let next = token.index + text.length;
      while (next < raw.length && /\s/.test(raw[next])) next++;
      if (raw[next] !== ':') continue;
      const keys = stack[stack.length - 1]!, key = JSON.parse(text) as string;
      if (keys.has(key)) throw new Error('duplicate_authority_property');
      keys.add(key);
    }
  }
  return value;
}

/** `stored` is every row with its paths as they are written, wherever they lead now.
 * A single malformed or conflicting row invalidates the authority; never choose a
 * winner by file order. A row whose paths are gone is only set aside. */
export function readBindings(path: string | undefined, euid: number, env?: Environment, noFollow = false): FileState {
  if (path === undefined) return { state: 'unlocatable' };
  let raw: string;
  try {
    raw = readPrivateFileSync(path, { owner: euid, env, noFollow });
  } catch (e) {
    if (e instanceof PrivateFileError) return { state: e.code === 'size' ? 'invalid' : 'refused', reason: e.code };
    return (e as NodeJS.ErrnoException).code === 'ENOENT' ? { state: 'absent' } : { state: 'invalid', reason: 'unreadable' };
  }
  let file: unknown;
  try { file = parseAuthorityJSON(raw); } catch { return { state: 'invalid', reason: 'json' }; }
  const f = file as { version?: unknown; bindings?: unknown };
  if (!f || typeof f !== 'object' || f.version !== 1 || !Array.isArray(f.bindings) || f.bindings.length > maxBindings) return { state: 'invalid', reason: 'shape' };
  const bindings: Binding[] = [], unusable: UnusableBinding[] = [], stored: Binding[] = [], recipients = new Set<string>(), threads = new Set<string>(), profiles = new Set<string>();
  for (const row of f.bindings) {
    const parsed = parseRow(row);
    if (!parsed) return { state: 'invalid', reason: 'binding' };
    const { binding: b, missing, stateDir } = parsed;
    const recipient = JSON.stringify([b.hub, b.as || b.caller]), thread = threadKey(b);
    const profile = JSON.stringify([stateDir, b.profile, b.as ?? '']);
    if (recipients.has(recipient) || threads.has(thread) || profiles.has(profile)) return { state: 'invalid', reason: 'conflict' };
    recipients.add(recipient); threads.add(thread); profiles.add(profile);
    stored.push(parsed.stored);
    if (missing) unusable.push({ threadId: b.threadId, missing }); else bindings.push(b);
  }
  return { state: 'ok', bindings, unusable, stored };
}
