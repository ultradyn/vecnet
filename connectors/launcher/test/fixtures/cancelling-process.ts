// A process that starts one command, cancels it once the program behind it runs, and then has nothing left to do.
// node cancelling-process.ts <report|exec|guard> <command> <file that the program writes> <bytes of input>
import childProcess from 'node:child_process';
import type { ChildProcess } from 'node:child_process';
import { existsSync } from 'node:fs';
import { syncBuiltinESMExports } from 'node:module';
import { fakeClock, memoryLog } from '../../../hub-client/testing/fixtures.ts';
import { acquireGuard } from '../../src/codex/ownership.ts';
import { runtimeStatusPost } from '../../src/codex/runtime-status.ts';
import { openLedger } from '../../src/ledger.ts';
import { pluginContext } from '../../src/plugins.ts';

const [caller, bin, file, bytes] = process.argv.slice(2), input = 'x'.repeat(Number(bytes));
// taskkill looks at the tree, and then ends what it saw. This one saw cmd.exe before that had started the program.
const { spawn } = childProcess; let command: ChildProcess;
childProcess.spawn = ((...args: Parameters<typeof spawn>) => {
  if (!/taskkill\.exe$/i.test(args[0])) return command = Reflect.apply(spawn, childProcess, args);
  command.kill('SIGKILL'); return spawn(process.execPath, ['-e', '0'], { windowsHide: true, stdio: 'ignore' });
}) as typeof spawn; syncBuiltinESMExports();

const env = Object.fromEntries(Object.entries(process.env).filter((e): e is [string, string] => e[1] !== undefined));
const owner = { configPath: file + '.toml', profile: 'p', as: '', hub: 'https://hub.invalid', caller: 'peer', codexHome: file, threadId: 't', generation: 'a'.repeat(32) };
const running = async () => { while (!existsSync(file)) await new Promise(resolve => setTimeout(resolve, 10)); };
const stop = new AbortController(), clock = fakeClock(0);
if (caller === 'report') {
  const posted = runtimeStatusPost(bin, env)({ ...owner, createdAt: 0, expiresAt: 1e6, attended: true, origin: 'explicit' }, { state: 'idle', delivery: 'ready', version: input }, stop.signal);
  await running(); stop.abort(); await posted;
} else if (caller === 'exec') {
  const ledger = openLedger(':memory:', clock), context = pluginContext({ host: 'h', log: memoryLog(), ledger, id: 'x', clock });
  const ended = context.exec([bin], { stdin: input, timeoutMs: 60_000, signal: stop.signal });
  await running(); stop.abort(); await ended; ledger.close();
} else {
  const guard = await acquireGuard(bin, env, owner, 'a'.repeat(24), 'b'.repeat(32), clock);
  await running(); const finished = guard.finish('accepted'); clock.advance(32_000); await finished.catch(() => {});
}
process.stdout.write('answered\n');
