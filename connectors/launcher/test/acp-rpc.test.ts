import test from 'node:test';
import type { TestContext } from 'node:test';
import assert from 'node:assert/strict';
import childProcess from 'node:child_process';
import { EventEmitter, once } from 'node:events';
import { existsSync, mkdtempSync, readFileSync } from 'node:fs';
import { syncBuiltinESMExports } from 'node:module';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { PassThrough } from 'node:stream';
import { setTimeout as delay } from 'node:timers/promises';
import { fakeClock } from '../../hub-client/testing/fixtures.ts';
import type { PluginContext } from '../src/backend.ts';
import { AcpRpc } from '../src/backends/acp/rpc.ts';
import { removeTree } from './fixtures/platform.ts';

const turns = async (n = 5) => { for (let i = 0; i < n; i++) await new Promise(resolve => setImmediate(resolve)); };

/** An agent on Windows whose events the test sends itself, and the programs that are started to end it. */
function windowsAgent(t: TestContext) {
  const clock = fakeClock(), ended: string[][] = [], platform = Object.getOwnPropertyDescriptor(process, 'platform')!;
  const child = Object.assign(new EventEmitter(), { pid: 4242, stdin: new PassThrough(), stdout: new PassThrough(), stderr: new PassThrough(),
    exitCode: null as number | null, signalCode: null, kill() { throw new Error('killed'); } });
  const mocked = t.mock.method(childProcess, 'spawn', (_file: string, args: string[]) => {
    if (args[0] !== '/pid') return child;
    ended.push(args); return new EventEmitter();
  });
  t.after(() => { Object.defineProperty(process, 'platform', platform); mocked.mock.restore(); syncBuiltinESMExports(); });
  Object.defineProperty(process, 'platform', { ...platform, value: 'win32' }); syncBuiltinESMExports();
  const rpc = new AcpRpc([process.execPath], tmpdir(), {}, { sleep: clock.sleep } as PluginContext);
  return { rpc, clock, child, ended, exit() { child.exitCode = 0; child.emit('exit', 0, null); child.emit('close', 0, null); } };
}
const text = (line: string) => (child: { stdout: PassThrough }) => { child.stdout.write(line); };
/** What an agent that ends by itself can show before its end. */
const signs: Array<[string, (child: { stdin: PassThrough; stdout: PassThrough }) => void]> = [
  ['closes its stdout', child => { child.stdout.end(); }], ['closes its stdin', child => { child.stdin.destroy(new Error('EPIPE')); }],
  ['prints a line of text', text('Error: not logged in\n')], ['prints an empty line', text('\n')],
  ['prints a JSON object without jsonrpc 2.0', text('{"error":"not logged in"}\n')],
  ['prints a JSON primitive', text('null\n')],
  ['prints a non-2.0 jsonrpc object', text('{"jsonrpc":"1.0"}\n')],
];

for (const [does, show] of signs) for (const busy of [false, true]) {
  test(`an agent that ${does} and ends by itself is not ended by its id, which Windows may have given away${busy ? ', in a turn' : ''}`, async t => {
    const f = windowsAgent(t); let lost = false; f.rpc.onLost = () => { lost = true; };
    // The session stops the agent when its prompt fails.
    if (busy) void f.rpc.call('session/prompt', {}).catch(() => f.rpc.stop());
    show(f.child); await turns(); assert.ok(lost, 'the loss of the connection waits');
    f.clock.advance(99); await turns(); f.exit(); await turns();
    f.clock.advance(10_000); await turns(); assert.deepEqual(f.ended, []); await f.rpc.stop();
  });
  test(`an agent that ${does} and runs on is ended after 100 ms${busy ? ', in a turn' : ''}`, async t => {
    const f = windowsAgent(t); if (busy) void f.rpc.call('session/prompt', {}).catch(() => f.rpc.stop());
    show(f.child); await turns(); f.clock.advance(100); await turns();
    assert.deepEqual(f.ended, [['/pid', '4242', '/T', '/F']]); f.exit(); await f.rpc.stop();
  });
}

test('nothing that an agent writes after a line of text is acted on while its end is waited for', async t => {
  const f = windowsAgent(t), seen: string[] = [], sent: string[] = [];
  f.rpc.onNotification = method => { seen.push(method); }; f.rpc.onRequest = async method => { seen.push(method); return {}; };
  f.child.stdin.on('data', (data: Buffer) => { sent.push(String(data)); });
  const frames = (n: number) => `{"jsonrpc":"2.0","method":"note${n}"}\n{"jsonrpc":"2.0","id":${n},"method":"ask${n}"}\n`;
  f.child.stdout.write('Error: not logged in\n' + frames(1)); await turns(); f.child.stdout.write(frames(2)); await turns();
  assert.deepEqual([seen, sent, f.ended], [[], [], []]);
  f.clock.advance(100); await turns(); assert.equal(f.ended.length, 1); f.exit(); await f.rpc.stop();
});

for (const [kind, frame] of [['empty frame', '{"jsonrpc":"2.0"}\n'], ['unknown response', '{"jsonrpc":"2.0","id":999,"result":{}}\n']] as const) {
  test(`an agent whose frame breaks the protocol is ended at once: ${kind}`, async t => {
    const f = windowsAgent(t); f.child.stdout.write(frame); await turns();
    assert.equal(f.ended.length, 1); f.exit(); await f.rpc.stop();
  });
}

test('an agent whose end this process sees late, after a standstill, is not ended by its id', async t => {
  const f = windowsAgent(t);
  f.child.stdout.end(); await turns();
  setImmediate(() => f.exit()); f.clock.advance(100); // The wait is over in the same turn in which the end comes in.
  await turns(); assert.deepEqual(f.ended, []);
});

/** An agent that has ended with code 7 and left a process behind that holds its output, outside its group. */
async function leftBehind(t: TestContext) {
  const dir = mkdtempSync(join(tmpdir(), 'vn-acp-rpc-')), file = join(dir, 'pid'), clock = fakeClock(), seen: string[] = [], signals: unknown[][] = [];
  const kill = process.kill.bind(process);
  t.mock.method(process, 'kill', (pid: number, signal?: string | number) => { if (pid < 0) signals.push([pid, signal]); return kill(pid, signal); });
  const rpc = new AcpRpc([process.execPath, '-e', `const { spawn } = require('node:child_process'), fs = require('node:fs');
    const helper = spawn(process.execPath, ['-e', 'setTimeout(() => {}, 30000)'], { detached: true, windowsHide: true, stdio: ['ignore', 'inherit', 'inherit'] });
    fs.writeFileSync(${JSON.stringify(file)}, String(helper.pid)); process.exit(7);`], dir, process.env as Record<string, string>, { sleep: clock.sleep } as PluginContext);
  const child = (rpc as unknown as { child: childProcess.ChildProcess }).child, exit = once(child, 'exit');
  const helper = () => Number(readFileSync(file, 'utf8')), endHelper = () => { try { kill(helper(), 'SIGKILL'); } catch { /* It has ended. */ } };
  t.after(async () => { if (existsSync(file)) endHelper(); await removeTree(dir); });
  rpc.onLost = () => { seen.push('lost'); }; rpc.onExit = code => { seen.push(`exit ${code}`); };
  await exit; await turns();
  /** Lets the time of the agent's clock go on until the promise is settled. */
  const pass = async <T>(work: Promise<T>): Promise<T> => {
    let open = true; const done = () => { open = false; }; work.then(done, done);
    for (let i = 0; open; i++) { assert.ok(i < 1000, 'it hangs'); clock.advance(100); await turns(); }
    return work;
  };
  return { rpc, child, seen, signals, helper, endHelper, pass };
}

test('stop() does not confirm the end while a process that the agent left behind holds its pipes', { timeout: 20_000 }, async t => {
  const f = await leftBehind(t);
  assert.deepEqual(f.seen, ['lost'], 'the loss of the agent waits for the process that it left');
  for (let i = 0; i < 2; i++) await assert.rejects(f.pass(f.rpc.stop()), { message: 'acp_process_exit_unconfirmed' });
  assert.ok(process.kill(f.helper(), 0)); assert.deepEqual(f.seen, ['lost']);
  const pipes = [f.child.stdout, f.child.stderr] as unknown as Array<{ _handle: { hasRef(): boolean } }>;
  assert.deepEqual(pipes.map(pipe => pipe._handle.hasRef()), [false, false], 'the pipes keep this process alive');
  // The group gets its signal when the agent ends. Its number can belong to another group later.
  assert.deepEqual(f.signals, process.platform === 'win32' ? [] : [[-f.child.pid!, 'SIGKILL']]);
  // The end of that process still comes in, so that the job can be settled then.
  const closed = once(f.child, 'close'), awake = setInterval(() => {}, 1000); t.after(() => clearInterval(awake));
  f.endHelper(); await closed; await f.rpc.stop(); assert.deepEqual(f.seen, ['lost', 'exit 7']);
});

test('stop() confirms the end when the process that the agent left behind ends in time', { timeout: 20_000 }, async t => {
  const f = await leftBehind(t), stopping = f.rpc.stop();
  await delay(50); assert.deepEqual(f.seen, ['lost']);
  f.endHelper(); await stopping; assert.deepEqual(f.seen, ['lost', 'exit 7']);
});

test('AcpRpc handles real EMFILE without TypeError or unhandled error', { skip: process.platform === 'win32' && 'POSIX ulimit -n', timeout: 20_000 }, async () => {
  const rpcUrl = new URL('../src/backends/acp/rpc.ts', import.meta.url).href;
  const script = `
    import { openSync, closeSync } from 'node:fs';
    import { tmpdir } from 'node:os';
    import { AcpRpc } from ${JSON.stringify(rpcUrl)};
    const uncaught = [];
    process.on('uncaughtException', e => uncaught.push(String(e)));
    process.on('unhandledRejection', e => uncaught.push(String(e)));
    const fds = [];
    try { while (true) fds.push(openSync('/dev/null', 'r')); } catch {}
    let rpc, threw = null;
    try {
      rpc = new AcpRpc([process.execPath, '-e', ''], tmpdir(), {}, { sleep: () => Promise.resolve() });
    } catch (e) { threw = String(e); }
    for (const fd of fds) closeSync(fd);
    let stopped = false;
    if (rpc) { await rpc.stop(); stopped = true; }
    await new Promise(r => setTimeout(r, 50));
    process.stdout.write(JSON.stringify({ threw, started: rpc?.started, alive: rpc?.alive, stopped, uncaught }));
  `;
  const res = childProcess.spawnSync('bash', ['-c', 'ulimit -n 64 && exec "$@"', '_',
    process.execPath, '--disable-warning=ExperimentalWarning', '--input-type=module', '-e', script],
    { encoding: 'utf8', timeout: 15_000 });
  assert.equal(res.status, 0, res.stderr);
  const out = JSON.parse(res.stdout);
  assert.equal(out.threw, null);
  assert.equal(out.started, false);
  assert.equal(out.alive, false);
  assert.equal(out.stopped, true);
  assert.deepEqual(out.uncaught, []);
});

for (const missing of ['stdin', 'stdout', 'stderr'] as const) {
  test(`AcpRpc kills a child with a pid that lacks ${missing} and waits for real close`, async t => {
    const clock = fakeClock(), ended: string[][] = [], platform = Object.getOwnPropertyDescriptor(process, 'platform')!;
    const child = Object.assign(new EventEmitter(), {
      pid: 4242,
      stdin: missing === 'stdin' ? null : new PassThrough(),
      stdout: missing === 'stdout' ? null : new PassThrough(),
      stderr: missing === 'stderr' ? null : new PassThrough(),
      exitCode: null as number | null, signalCode: null, kill() { throw new Error('killed'); },
    });
    const mocked = t.mock.method(childProcess, 'spawn', (_file: string, args: string[]) => {
      if (args[0] !== '/pid') return child;
      ended.push(args); return new EventEmitter();
    });
    t.after(() => { Object.defineProperty(process, 'platform', platform); mocked.mock.restore(); syncBuiltinESMExports(); });
    Object.defineProperty(process, 'platform', { ...platform, value: 'win32' }); syncBuiltinESMExports();
    const rpc = new AcpRpc([process.execPath], tmpdir(), {}, { sleep: clock.sleep } as PluginContext);
    assert.equal(rpc.started, true, 'a child with a pid is not counted as never started');
    assert.equal(rpc.alive, false);
    assert.deepEqual(ended, [['/pid', '4242', '/T', '/F']], 'missing-pipe child with pid is ended immediately');
    // Without close, stop() does not confirm exit and never throws TypeError on unref().
    let open = true;
    const stopping = rpc.stop().finally(() => { open = false; });
    const rejected = assert.rejects(stopping, { message: 'acp_process_exit_unconfirmed' });
    for (let i = 0; open && i < 100; i++) { clock.advance(100); await turns(); }
    await rejected;
    // Once close arrives, stop() resolves cleanly.
    child.exitCode = 0; child.emit('close', 0, null);
    await rpc.stop();
  });
}
