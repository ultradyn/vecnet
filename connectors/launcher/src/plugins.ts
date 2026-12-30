import { spawn } from 'node:child_process';
import { basename, isAbsolute } from 'node:path';
import { pathToFileURL } from 'node:url';
import type { Clock, Log } from '../../hub-client/src/ports.ts';
import type { Backend, Plugin, PluginContext } from './backend.ts';
import { ConfigError } from './config.ts';
import type { LauncherConfig } from './config.ts';
import { validateSchema } from './contract/metadata.ts';
import type { Schema } from './contract/metadata.ts';
import type { Ledger } from './ledger.ts';
import { redactText, redactingLog, scrubEnv } from './redact.ts';
import { createRouteChecks } from './route-check.ts';
import { readPrivateFile } from './private-files.ts';
import { commandInvocation, endInput, terminateProcess } from '../../hub-client/src/platform.ts';

const MAX_EXEC_OUTPUT = 16 * 1024 * 1024;
/** How long exec waits for the end of a command that it has killed. On Windows taskkill has 30 s (terminateProcess). */
const KILLED_WAIT_MS = process.platform === 'win32' ? 35_000 : 5_000;
/** When so many of one command hang, only one more is started in HUNG_RETRY_MS, or in the time that the caller names. Callers try again for
 * hours, and each try would leave one more process that nobody can end. Those can hang for ever although the command works again, as when the
 * network drive was replaced. */
const MAX_HUNG = 3, HUNG_RETRY_MS = 3_600_000;

function isPlugin(x: unknown): x is Plugin {
  return !!x && typeof x === 'object' && typeof (x as Plugin).id === 'string' && typeof (x as Plugin).create === 'function';
}
// Relative module paths resolve against src/ (this file's directory), so the
// shipped config's "./backends/t3/index.ts" works from any working directory.
function moduleUrl(spec: string): string {
  const relative = process.platform === 'win32' ? spec.replace(/\\/g, '/') : spec;
  if (relative.startsWith('./') || relative.startsWith('../')) return new URL(relative, import.meta.url).href;
  if (isAbsolute(spec)) return pathToFileURL(spec).href;
  return spec;
}

export async function loadBackends(cfg: LauncherConfig, ctxFor: (id: string) => PluginContext): Promise<Map<string, Backend>> {
  const backends = new Map<string, Backend>();
  for (const [i, entry] of cfg.backends.entries()) {
    const p = `/backends/${i}`;
    let mod: Record<string, unknown>;
    try { mod = await import(moduleUrl(entry.module)) as Record<string, unknown>; }
    catch { throw new ConfigError(`${p}/module`, 'cannot load plugin module'); }
    const plugin = isPlugin(mod.default) ? mod.default : Object.values(mod).find(isPlugin);
    if (!plugin) throw new ConfigError(`${p}/module`, 'module exports no plugin');
    if (plugin.id !== entry.id) throw new ConfigError(`${p}/id`, 'plugin id does not match');
    if (plugin.configSchema && typeof plugin.configSchema === 'object') {
      const errors = validateSchema(plugin.configSchema as Schema, entry.config);
      if (errors.length) {
        // The validator's pointer names the field; never echo the value.
        const [pointer, rule] = errors[0].split(': ');
        throw new ConfigError(`${p}/config${pointer === '/' ? '' : pointer}`, rule ?? 'invalid field');
      }
    }
    const backend = await plugin.create(entry.config, ctxFor(entry.id));
    if (!backend || backend.id !== entry.id) throw new ConfigError(`${p}/id`, 'plugin created a backend with another id');
    backends.set(entry.id, backend);
  }
  return backends;
}

async function readSecretFile(path: string): Promise<string> {
  return readPrivateFile(path);
}

/** Waits n turns of the event loop, each with a look at its pipes and children; the first can be one that is under way. */
function turns(n: number, then: () => void): void { if (n) setImmediate(() => turns(n - 1, then)); else then(); }

export function pluginContext(a: { host: string; log: Log; ledger: Ledger; id: string; clock: Clock }): PluginContext {
  const inner = redactingLog(a.log);
  const log: Log = {
    info: (msg, meta) => inner.info(msg, { ...meta, plugin: a.id }),
    warn: (msg, meta) => inner.warn(msg, { ...meta, plugin: a.id }),
    error: (msg, meta) => inner.error(msg, { ...meta, plugin: a.id }),
  };
  const store = { ...a.ledger.kv(`plugin:${a.id}`), tx: <T>(fn: () => T) => a.ledger.tx(fn) };
  const hung = new Map<string, { count: number; tried: number }>(); // Commands that exec gave up on and that have not ended yet.
  return {
    host: a.host, log, store, readSecretFile,
    now: () => new Date(a.clock.now()),
    sleep: (ms, signal) => a.clock.sleep(ms, signal),
    redact: s => redactText(s).text,
    checkRoute: createRouteChecks({ readFile: readPrivateFile, now: () => a.clock.now() }),
    exec(argv, opts) {
      return new Promise((resolve, reject) => {
        if (!argv.length || !argv[0]) { reject(new Error('exec needs a command')); return; }
        if (opts.signal?.aborted) { reject(new Error('exec aborted')); return; }
        const key = JSON.stringify([opts.cwd, argv]), before = hung.get(key), now = a.clock.now(), again = !!before && before.count >= MAX_HUNG;
        if (again) {
          // The clock can have been set back.
          if (Math.abs(now - before.tried) < (opts.hungRetryMs ?? HUNG_RETRY_MS)) { resolve({ code: -1, stdout: '', stderr: '' }); return; } // As for one that was cut off.
          before.tried = now;
        }
        const env = scrubEnv({ ...process.env, ...opts.env }, []);
        const command = commandInvocation(argv, env, opts.cwd);
        const child = spawn(command.file, command.args, { env, ...command, cwd: opts.cwd, windowsHide: true, detached: process.platform !== 'win32', stdio: ['pipe', 'pipe', 'pipe'] });
        const out: Buffer[] = [], err: Buffer[] = [];
        let size = 0, settled = false, cut = false, drained = false, groupGone = false, gaveUp = false, givingUp: { cancel(): void } | undefined;
        const kill = () => {
          // Code 0 means that the whole output was read: callers take an empty "git status" for a clean workspace. Only a worker
          // that outlives its command and has written nothing since is missed: it looks like a helper that only holds the pipes.
          cut ||= !drained;
          if (!groupGone) terminateProcess(child, 'SIGKILL', true);
          // A process that left the group can still hold these, and 'close' would wait for it.
          child.stdout?.destroy(); child.stderr?.destroy(); // Absent when no file descriptor was left.
          // Nor does 'close' come for one that hangs in the kernel, as Git does on a dead network drive. It ends as soon as it can go on.
          if (!settled) givingUp ??= a.clock.timer(KILLED_WAIT_MS, () => {
            child.stdin?.destroy(); child.unref();
            if (child.exitCode === null && child.signalCode === null) {
              const all = hung.get(key) ?? { count: 0, tried: now }; hung.set(key, all); all.count++; all.tried = now; gaveUp = true;
              child.once('exit', () => { if (!--all.count && hung.get(key) === all) hung.delete(key); });
              // The arguments can hold a prompt.
              if (all.count === MAX_HUNG) log.warn('a command hangs although it was killed, and is tried only now and then until it ends again', { command: basename(argv[0]!), hanging: all.count, every_ms: opts.hungRetryMs ?? HUNG_RETRY_MS });
            }
            answer(child.exitCode);
          });
        };
        // A launcher that stood still finds the limit over before it sees what the command did in time, so the loop looks first,
        // and what an ended command has written is read to its end. 30 turns read more than 16 MiB; a helper can write for ever.
        const limit = (rounds: number): void => turns(3, () => { if (settled) return; if (rounds > 1 && child.exitCode !== null && !drained) limit(rounds - 1); else kill(); });
        const timer = a.clock.timer(opts.timeoutMs, () => limit(10));
        const abort = () => kill();
        opts.signal?.addEventListener('abort', abort, { once: true });
        function finish(fn: () => void) {
          if (settled) return;
          settled = true; timer.cancel(); givingUp?.cancel(); opts.signal?.removeEventListener('abort', abort); fn();
        }
        function answer(code: number | null) {
          finish(() => resolve({ code: cut ? -1 : code ?? -1, stdout: Buffer.concat(out).toString('utf8'), stderr: Buffer.concat(err).toString('utf8') }));
          out.length = err.length = 0; // A command that hangs keeps these alive.
        }
        function collect(into: Buffer[]) {
          return (chunk: Buffer) => {
            size += chunk.length; drained = false; // After the end of the command: a worker behind it writes, and there can be more.
            if (size > MAX_EXEC_OUTPUT) { cut = true; kill(); return; }
            into.push(chunk);
          };
        }
        // Never surface spawn errors verbatim: they can quote argv.
        child.on('error', () => finish(() => reject(new Error('exec failed'))));
        if (!child.stdout) return; // No file descriptor was left for the pipes, and 'error' follows.
        // Node can see the exit before it reads the output, and it reads only a part of a large one in each turn. A full turn
        // in which nothing came in shows that the pipes are empty.
        const drain = (): void => { const before = size; turns(2, () => { if (size === before) drained = true; else drain(); }); };
        child.on('exit', () => {
          if (again && !gaveUp && hung.get(key) === before) hung.delete(key); // It works again, so it is started as usual.
          // Once the leader is reaped and no member remains in its group, no process can join that pgid unless the id is reused.
          if (process.platform !== 'win32' && child.pid) {
            try { process.kill(-child.pid, 0); }
            catch (e) { if ((e as NodeJS.ErrnoException).code === 'ESRCH') groupGone = true; }
          }
          drain();
        });
        child.stdout.on('data', collect(out));
        child.stderr.on('data', collect(err));
        child.on('close', answer);
        child.stdin.on('error', () => { /* the child may exit before reading stdin */ });
        endInput(child.stdin, opts.stdin);
      });
    },
  };
}
