import { isAbsolute } from 'node:path';
import { PermissionRefused } from '../../backend.ts';
import type { Grant, PermissionDraft, PermissionRequest } from '../../backend.ts';
import { object } from './rpc.ts';

export const CANCEL_OPTION = 'vl-acp-cancel';
const grants: Record<string, Grant> = { allow_once: 'once', allow_always: 'always', reject_once: 'deny', reject_always: 'deny_always' };

const words = (v: unknown): v is string[] => Array.isArray(v) && v.length > 0 && v.every(word => typeof word === 'string');
/** The command in a tool's raw input (agy names it CommandLine). One that cannot be
 * read whole gives {}: a command with neither line nor argv, never a part of it. */
function commandOf(raw: Record<string, unknown>): { line?: string; argv?: string[] } | undefined {
  const given = [raw.command, raw.CommandLine, raw.argv].filter(v => v !== undefined && v !== null);
  if (!given.length) return;
  // Two forms are the same command only when the shell would read the joined words as they are.
  const text = (v: unknown) => words(v) && v.every(word => /^[\w./:@%+,=-]+$/.test(word)) ? v.join(' ') : v;
  const [first] = given, same = given.every(v => text(v) === text(first));
  if (!same || !(words(first) || typeof first === 'string' && first.trim())) return {};
  const args = raw.args ?? [];
  if (Array.isArray(args) && !args.length) return words(first) ? { argv: first } : { line: first as string };
  return words(args) ? { argv: [...(words(first) ? first : [first as string]), ...args] } : {};
}

// Fields of the shell tools of Claude Code and agy that do not change what runs.
const notes: Record<string, string> = { description: 'string', timeout: 'number', run_in_background: 'boolean', toolSummary: 'string', WaitMsBeforeAsync: 'number' };
// Fields that say no more than the question: a request to a host, new content for a file, or which part of a file.
const usual: Partial<Record<PermissionDraft['kind'] | 'read', Record<string, string>>> = {
  network: { url: 'string', prompt: 'string', query: 'string' },
  read: { limit: 'number', offset: 'number', pages: 'string', allow_large: 'boolean', pattern: 'string', glob: 'string', type: 'string', output_mode: 'string', context: 'number', head_limit: 'number', multiline: 'boolean',
    '-A': 'number', '-B': 'number', '-C': 'number', '-n': 'boolean', '-i': 'boolean', '-o': 'boolean', StartLine: 'number', EndLine: 'number', ContentOffset: 'number', Query: 'string', Pattern: 'string', Type: 'string',
    MaxDepth: 'number', IsRegex: 'boolean', CaseInsensitive: 'boolean', MatchPerLine: 'boolean', Includes: 'strings', Excludes: 'strings', toolAction: 'string' },
  edit: { content: 'string', old_string: 'string', new_string: 'string', replace_all: 'boolean', CodeContent: 'string', TargetContent: 'string', ReplacementContent: 'string', Overwrite: 'boolean',
    AllowMultiple: 'boolean', StartLine: 'number', EndLine: 'number', Description: 'string', Instruction: 'string' },
};
// Where Claude Code and agy name the file or directory of an edit, a read or a search.
const pathFields = ['file_path', 'path', 'TargetFile', 'AbsolutePath', 'DirectoryPath', 'SearchPath', 'SearchDirectory'];
// 'strings' is a list with nothing but text in it, which typeof cannot tell from any other object.
const isA = (value: unknown, type: string) => type === 'strings' ? Array.isArray(value) && value.every(v => typeof v === 'string') : typeof value === type;
/** Whether a tool's raw input has a field that neither commandOf nor cwd shows, and that is no usual one for its kind. */
function hasOtherFields(rawInput: unknown, kind: PermissionDraft['kind'] | 'read', paths: Array<{ path: string }>, command: PermissionDraft['command']): boolean {
  if (rawInput === undefined || rawInput === null) return false;
  if (typeof rawInput !== 'object' || Array.isArray(rawInput)) return true;
  const known = { ...notes, ...usual[kind] };
  return Object.entries(rawInput).some(([key, value]) => !['command', 'CommandLine', 'argv', ...(command ? ['args'] : [])].includes(key) &&
    !(command && key === 'cwd' && typeof value === 'string') && !(Object.hasOwn(known, key) && isA(value, known[key])) &&
    !((kind === 'edit' || kind === 'read' || kind === 'other') && pathFields.includes(key) && paths.some(p => p.path === value)));
}

/** ACP kind, command and locations are adapter-reported metadata, never a
 * sandbox boundary. Preserve raw params for the daemon's redaction/cap pass. */
export function permissionRequest(params: unknown, requestId: string): PermissionRequest {
  const p = object(params), tool = object(p.toolCall), raw = object(tool.rawInput);
  if (!Array.isArray(p.options) || p.options.length === 0 || p.options.length > 6) throw new PermissionRefused('acp_permission_options');
  const seen = new Set<string>([CANCEL_OPTION]);
  const options = p.options.map(value => {
    const o = object(value);
    if (typeof o.optionId !== 'string' || !o.optionId || o.optionId.length > 128 || seen.has(o.optionId) ||
      typeof o.name !== 'string' || !o.name || typeof o.kind !== 'string' || !Object.hasOwn(grants, o.kind)) throw new PermissionRefused('acp_permission_options');
    seen.add(o.optionId);
    return { id: o.optionId, label: o.name, grants: grants[o.kind] };
  });
  options.push({ id: CANCEL_OPTION, label: 'Cancel request', grants: 'cancel' });
  // Only the adapter names the tool: the model writes the raw input, and could give a harmless name there.
  // An adapter can use the command as the title, and that is no name either.
  const title = typeof tool.title === 'string' && /^mcp__[\w-]+$/.test(tool.title) && ![raw.command, raw.CommandLine, raw.argv].flat().includes(tool.title) ? tool.title : undefined;
  const name = typeof tool.name === 'string' && tool.name ? tool.name : title;
  // The category decides the route, so the input cannot turn a command or an edit into an MCP call.
  const mcp = (['execute', 'edit', 'delete', 'move'].includes(String(tool.kind)) ? [name] : [name ?? raw.tool, title]).some(v => typeof v === 'string' && v.startsWith('mcp__'));
  const kind: PermissionDraft['kind'] = mcp ? 'mcp_tool' : tool.kind === 'execute' ? 'exec' :
    ['edit', 'delete', 'move'].includes(String(tool.kind)) ? 'edit' : tool.kind === 'fetch' ? 'network' : 'other';
  // The other kinds do not say what happens to a path, so it counts as a write.
  const access = tool.kind === 'delete' || tool.kind === 'move' ? tool.kind : tool.kind === 'read' || tool.kind === 'search' ? 'read' : 'write';
  const command = commandOf(raw);
  const paths: NonNullable<PermissionDraft['paths']> = [];
  if (Array.isArray(tool.locations)) for (const value of tool.locations) {
    const location = object(value);
    if (typeof location.path !== 'string' || !isAbsolute(location.path)) throw new PermissionRefused('acp_permission_location');
    paths.push({ path: location.path, access });
  }
  let host: PermissionDraft['host'];
  if (tool.kind === 'fetch' && typeof raw.url === 'string') {
    // file: and data: URLs have no host.
    try { const url = new URL(raw.url); if (url.hostname) host = { name: url.hostname, protocol: url.protocol.slice(0, -1), ...(url.port ? { port: Number(url.port) } : {}) }; }
    catch { /* Unknown destination remains unknown. */ }
  }
  const permission: PermissionDraft = {
    kind, backend_method: 'session/request_permission', ...(name ? { tool: name } : {}),
    ...(command ? { command: { ...command, ...(typeof raw.cwd === 'string' ? { cwd: raw.cwd } : {}) } } : {}),
    ...(paths.length ? { paths } : {}), ...(host ? { host } : {}),
    scope: options.some(o => o.grants === 'always') ? 'always' : 'once', options,
    backend_raw: params, ...(typeof tool.title === 'string' ? { reason: tool.title } : {}),
    fidelity: { kind: 'reported', command: command?.argv ? 'argv' : command?.line !== undefined ? 'line' : 'none', paths: paths.length ? 'reported' : 'none', host: host ? 'reported' : 'none' },
  };
  return { requestId, summary: 'ACP permission request', permission, options, defaultOnExpiry: CANCEL_OPTION, inputUnread: hasOtherFields(tool.rawInput, kind === 'other' && access === 'read' ? 'read' : kind, paths, command) };
}
