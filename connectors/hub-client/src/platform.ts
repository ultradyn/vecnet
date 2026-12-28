import { spawn } from 'node:child_process';
import type { ChildProcess } from 'node:child_process';
import { lstatSync, statSync } from 'node:fs';
import { isAbsolute, join, posix, resolve, sep, win32 } from 'node:path';
import type { Writable } from 'node:stream';

export type Environment = Readonly<Record<string, string | undefined>>;
export function envValue(env: Environment, name: string, platform = process.platform): string | undefined {
  return platform === 'win32'
    ? env[name] ?? Object.entries(env).reverse().find(([key, value]) => value !== undefined && key.toUpperCase() === name.toUpperCase())?.[1]
    : env[name];
}

/** Match the CLI: explicit HOME, then USERPROFILE on Windows. Never
 * substitute the service account's real home for a caller's missing setting. */
export function userHome(env: Environment, platform = process.platform): string | undefined {
  const home = platform === 'win32' ? envValue(env, 'HOME', platform) || envValue(env, 'USERPROFILE', platform) : env.HOME;
  return home && (platform === 'win32' ? win32.isAbsolute(home) : isAbsolute(home)) ? home : undefined;
}

/** Keep Windows' loader, temp and user paths even in a tightly allowlisted CLI
 * environment. No auth/session variables are admitted by this list. */
export const CLI_ENV_KEYS = ['HOME', 'USERPROFILE', 'HOMEDRIVE', 'HOMEPATH', 'PATH', 'PATHEXT', 'SystemRoot', 'WINDIR', 'COMSPEC',
  'TEMP', 'TMP', 'APPDATA', 'LOCALAPPDATA', 'XDG_CONFIG_HOME', 'XDG_RUNTIME_DIR', 'VECNET_CONFIG', 'VECNET_BIN'];
export function cliEnvironment(env: Environment): Record<string, string> {
  return Object.fromEntries(CLI_ENV_KEYS.flatMap(key => { const value = envValue(env, key); return value === undefined ? [] : [[key, value]]; }));
}

const systemRoot = (env: Environment) => envValue(env, 'SystemRoot') || 'C:\\Windows';
function isProgram(path: string): boolean {
  try {
    try { return statSync(path).isFile(); }
    // An app of the Microsoft Store is a link that Windows can start and Node cannot follow.
    catch (error) { return (error as NodeJS.ErrnoException).code === 'EACCES' && lstatSync(path).isSymbolicLink(); }
  } catch { return false; }
}
/** The directories in a Windows PATH, as Node and libuv find them: an entry that begins with a quote may hold a semicolon,
 * and one quote goes from each end. Unlike there, a quote that nothing closes ends with its entry, and the empty entries,
 * which would mean the working directory, are left out. */
export function windowsPathEntries(path: string): string[] {
  return (path.match(/(?:"[^"]*"|'[^']*')[^;]*|[^;]+/g) ?? []).map(entry => entry.replace(/^["']|["']$/g, '')).filter(Boolean);
}
/** Whether a path names the same place from every working directory. On Windows "\tools" is absolute too, but takes its drive from there. */
export function isFixedPath(path: string, platform = sep === '\\' ? 'win32' : 'posix'): boolean {
  return platform === 'win32' ? win32.isAbsolute(path) && win32.parse(path).root.length > 1 : posix.isAbsolute(path);
}
/** Cleans a Windows PATH for cmd.exe: semicolons split entries unless between two double quotes,
 * unclosed double quotes are ignored, double quotes and outer single quotes are removed, and only
 * fixed non-empty entries remain (re-quoted if they contain a semicolon). */
function cleanShimPath(raw: string): string {
  const entries: string[] = [];
  let entry = '', quoted = false;
  for (let i = 0; i < raw.length; i++) {
    const ch = raw[i];
    if (ch === '"') {
      if (quoted) quoted = false;
      else if (raw.indexOf('"', i + 1) !== -1) quoted = true;
    } else if (ch === ';' && !quoted) {
      entries.push(entry);
      entry = '';
    } else {
      entry += ch;
    }
  }
  entries.push(entry);
  return entries
    .map(part => part.replace(/^'|'$/g, ''))
    .filter(part => part && isFixedPath(part))
    .map(part => part.includes(';') ? `"${part}"` : part)
    .join(';');
}
/** A copy of `env` with non-fixed and empty PATH entries removed for a Windows batch shim child,
 * leaving at most one PATH key. Returns undefined when the environment can pass through unchanged. */
function shimEnvironment(env: Environment): Record<string, string | undefined> | undefined {
  const allPathKeys = Object.keys(env).filter(key => key.toUpperCase() === 'PATH');
  const pathKeys = allPathKeys.filter(key => env[key] !== undefined);
  const inherited = pathKeys.length === 0;
  // Without a defined PATH in env, libuv gives the child this process's PATH unchanged.
  const raw = envValue(inherited ? process.env : env, 'PATH', 'win32');
  if (raw === undefined) return undefined;
  const next = cleanShimPath(raw);
  // Count undefined PATH spellings too: on Windows Node deduplicates keys case-insensitively
  // before dropping undefined values, so an earlier undefined spelling drops a defined Path.
  if (next === raw && (inherited || allPathKeys.length === 1)) return undefined;
  const cleaned: Record<string, string | undefined> = {};
  for (const [key, value] of Object.entries(env)) {
    if (key.toUpperCase() !== 'PATH') cleaned[key] = value;
  }
  cleaned.PATH = next;
  return cleaned;
}
function executable(command: string, env: Environment, cwd: string): string {
  const explicit = /[\\/]/.test(command) || win32.parse(command).root !== '';
  // A child without a PATH of its own gets the one of this process.
  const entries = explicit ? [''] : windowsPathEntries(envValue(env, 'PATH') ?? envValue(process.env, 'PATH') ?? '');
  const paths = explicit ? entries : entries.filter(entry => isFixedPath(entry));
  const skippedRelative = !explicit && paths.length < entries.length;
  const listed = (envValue(env, 'PATHEXT') ?? '').split(';').map(e => e.trim()).filter(e => /^\.(exe|com|cmd|bat)$/i.test(e));
  const extensions = listed.length ? listed : ['.COM', '.EXE', '.BAT', '.CMD'];
  // npm puts a shell script with the bare name beside each .cmd, and Windows cannot run it.
  const suffixes = /\.(exe|com|cmd|bat)$/i.test(command) ? [''] : explicit ? [...extensions, ''] : extensions;
  for (const path of paths) for (const suffix of suffixes) {
    const candidate = resolve(cwd, path, command + suffix);
    if (isProgram(candidate)) return candidate;
  }
  // Windows would look for a bare name in the working directory first. No file can have this name, so the start fails with
  // ENOENT. It must not end in .cmd or .bat: Node throws for those.
  const note = skippedRelative ? '; relative PATH entries are not searched' : '';
  return explicit ? command : join(systemRoot(env), `<${command} is not in PATH${note}>`);
}

export type CommandRefusalReason = 'line_break' | 'too_long';
/** Refusal before any process is started. Its message names the file only, never an argument. */
export class CommandRefusedError extends Error {
  readonly reason: CommandRefusalReason;
  constructor(reason: CommandRefusalReason, message: string) {
    super(message);
    this.name = 'CommandRefusedError';
    this.reason = reason;
  }
}

// cmd parses metacharacters twice when invoking a batch/npm shim. Quote for
// CommandLineToArgvW first, then escape cmd's syntax on each parse, with delayed
// expansion disabled. Never concatenate unquoted user text or enable shell:true.
const cmdMeta = /([()%!^"<>&|,; *?])/g;
function batchArgument(value: string): string {
  const quoted = '"' + value.replace(/(\\*)"/g, '$1$1\\"').replace(/(\\*)$/, '$1$1') + '"';
  return quoted.replace(cmdMeta, '^$1').replace(cmdMeta, '^$1');
}
export function commandInvocation(argv: readonly string[], env: Environment = process.env, cwd = process.cwd()): {
  file: string; args: string[]; windowsVerbatimArguments?: boolean; env?: Environment;
} {
  if (!argv[0] || argv.some(a => a.includes('\0'))) throw new Error('invalid_command');
  if (process.platform !== 'win32') return { file: argv[0], args: argv.slice(1) };
  const file = executable(argv[0], env, cwd);
  if (!/\.(cmd|bat)$/i.test(file)) return { file, args: argv.slice(1) };
  // cmd treats CR/LF as command separators even through some batch wrappers.
  // Protocol payloads belong on stdin or in JSON-escaped argv, never shell lines.
  // The messages name the file only: an argument can hold a prompt.
  const name = win32.basename(file), instead = 'Use a native .exe, or node.exe with the path of the script.';
  if (argv.some(arg => /[\r\n]/.test(arg))) throw new CommandRefusedError('line_break', `${name} is a batch file, which cannot take an argument with a line break. ${instead}`);
  const shell = join(systemRoot(env), 'System32', 'cmd.exe');
  const line = [file.replace(cmdMeta, '^$1'), ...argv.slice(1).map(batchArgument)].join(' ');
  // cmd's 8191-character limit includes its wrapper.
  if (line.length > 8000) throw new CommandRefusedError('too_long', `The command with its quoting is too long for the batch file ${name}. ${instead}`);
  // The shims of npm, pnpm and yarn start a bare "node", and cmd.exe would take one in the working directory before that of
  // PATH, or in a relative entry of PATH. Both the variable and the cleaned PATH are inherited by the program behind the shim.
  const shimEnv = shimEnvironment(env);
  return { file: shell, args: ['/d', '/s', '/v:off', '/c', `"set NoDefaultCurrentDirectoryInExePath=1&${line}"`], windowsVerbatimArguments: true, ...(shimEnv ? { env: shimEnv } : {}) };
}

/** Let 'close' follow the end of the command itself. A process that it started, such as the
 * program behind the npm command or cmd.exe, can outlive it and hold its output, and 'close'
 * would wait for that one. What the command wrote is in the pipe when it ends. */
export function closeAfterExit(child: ChildProcess): void {
  // After a standstill of this process the pipe is read between the timer and the immediate.
  child.once('exit', () => setTimeout(() => setImmediate(() => { child.stdout?.destroy(); child.stderr?.destroy(); }), 200).unref());
}

/** Give a command all its input and close the pipe. On Windows end() waits until the program has read what is in the pipe,
 * and closing the pipe does not end that wait: a program that lives on and never reads would keep this process alive. What
 * was written can still be read after the pipe is closed. */
export function endInput(stdin: Writable, text = ''): void {
  if (process.platform !== 'win32' || !text) stdin.end(text); // Without unread input end() does not wait.
  else stdin.write(text, () => stdin.destroy());
}

/** Kill the owned process tree, not just a cmd/npm wrapper. Unix callers that
 * created a detached group retain their negative-PID termination semantics. */
export function terminateProcess(child: ChildProcess, signal: NodeJS.Signals = 'SIGKILL', group = false): void {
  if (!child.pid) return;
  const exited = child.exitCode !== null || child.signalCode !== null;
  // A Unix process group can outlive its leader. Preserve negative-PID cleanup
  // on the parent's exit event, before descendants release inherited pipes.
  // Windows gives the id of an exited process to a new one, which taskkill
  // would end instead, and it finds no descendants through an id that is gone.
  if (exited && (!group || process.platform === 'win32')) return;
  const fallback = () => { if (!exited) try { child.kill(signal); } catch { /* already exited */ } };
  if (process.platform === 'win32') {
    // A taskkill that hangs would keep this process alive and its caller waiting. The limit is long, because the fallback
    // ends cmd.exe alone: one that is only slow must have the time to end the program behind the shim too.
    const killer = spawn(join(systemRoot(process.env), 'System32', 'taskkill.exe'),
      ['/pid', String(child.pid), '/T', '/F'], { windowsHide: true, stdio: 'ignore', signal: AbortSignal.timeout(30_000) });
    killer.once('error', fallback);
    killer.once('close', code => { if (code !== 0) fallback(); });
  } else if (group) {
    try { process.kill(-child.pid, signal); } catch { fallback(); }
  } else fallback();
}
