// A process that starts a command, cancels it, and then has nothing left to do.
// node cancelling-process.ts <report|exec|guard> <command> <file that the program writes> <bytes of input> [<ms> ...]
// Without times it cancels once the program behind the command runs, and that one lives on. With times it starts one
// command for each, and cancels it that long after its start with the real taskkill. At the end it says for how many
// of its commands the output was closed before its end, because something still held it. exec closes it in any case.
import childProcess from 'node:child_process';
import type { ChildProcess } from 'node:child_process';
import { existsSync } from 'node:fs';
import { syncBuiltinESMExports } from 'node:module';
import { fakeClock, memoryLog } from '../../../hub-client/testing/fixtures.ts';
import { acquireGuard } from '../../src/codex/ownership.ts';
import { runtimeStatusPost } from '../../src/codex/runtime-status.ts';
import { openLedger } from '../../src/ledger.ts';
import { pluginContext } from '../../src/plugins.ts';

const [caller, bin, file, bytes, ...times] = process.argv.slice(2), input = 'x'.repeat(Number(bytes));
const { spawn } = childProcess, commands: ChildProcess[] = [];
childProcess.spawn = ((...args: Parameters<typeof spawn>) => {
  const killer = /taskkill\.exe$/i.test(args[0]);
  if (killer && !times.length) {
    // taskkill looks at the tree, and then ends what it saw. This one saw cmd.exe before that had started the program.
    commands[0]!.kill('SIGKILL'); return spawn(process.execPath, ['-e', '0'], { windowsHide: true, stdio: 'ignore' });
  }
  const child: ChildProcess = Reflect.apply(spawn, childProcess, args); if (!killer) commands.push(child); return child;
}) as typeof spawn; syncBuiltinESMExports();

const env = Object.fromEntries(Object.entries(process.env).filter((e): e is [string, string] => e[1] !== undefined));
const owner = { configPath: file + '.toml', profile: 'p', as: '', hub: 'https://hub.invalid', caller: 'peer', codexHome: file, threadId: 't', generation: 'a'.repeat(32) };
const running = async () => { while (!existsSync(file)) await new Promise(resolve => setTimeout(resolve, 10)); };
async function cancelled(when: () => Promise<unknown>): Promise<void> {
  const stop = new AbortController(), clock = fakeClock(0);
  if (caller === 'report') {
    const posted = runtimeStatusPost(bin, env)({ ...owner, createdAt: 0, expiresAt: 1e6, attended: true, origin: 'explicit' }, { state: 'idle', delivery: 'ready', version: input }, stop.signal);
    await when(); stop.abort(); await posted;
  } else if (caller === 'exec') {
    const ledger = openLedger(':memory:', clock), context = pluginContext({ host: 'h', log: memoryLog(), ledger, id: 'x', clock });
    const ended = context.exec([bin], { stdin: input, timeoutMs: 60_000, signal: stop.signal });
    await when(); stop.abort(); await ended; ledger.close();
  } else {
    // A guard has no signal: it ends at its time limit, before or after its answer.
    const guard = acquireGuard(bin, env, owner, 'a'.repeat(24), 'b'.repeat(32), clock), finished = guard.then(ready => ready.finish('accepted'));
    finished.catch(() => {}); if (!times.length) await guard;
    await when(); clock.advance(32_000); await finished.catch(() => {});
  }
}
if (times.length) await Promise.all(times.map(ms => cancelled(() => new Promise(resolve => setTimeout(resolve, Number(ms))))));
else await cancelled(running);
process.stdout.write(`answered, ${commands.filter(({ stdout }) => !stdout!.readableEnded).length} held\n`);
