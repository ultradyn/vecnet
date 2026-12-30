import { writePrivate, makePublicReadable, makeOwnerPrivate } from './fixtures/platform.ts';
import test from 'node:test';
import type { TestContext } from 'node:test';
import assert from 'node:assert/strict';
import { spawn, spawnSync } from 'node:child_process';
import childProcess from 'node:child_process';
import { EventEmitter } from 'node:events';
import { createServer } from 'node:http';
import { syncBuiltinESMExports } from 'node:module';
import { PassThrough } from 'node:stream';
import { chmodSync, existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { CommandRefusedError } from '../../hub-client/src/platform.ts';
import { fakeClock, memoryLog } from '../../hub-client/testing/fixtures.ts';
import type { PluginContext } from '../src/backend.ts';
import { ConfigError } from '../src/config.ts';
import { openLedger } from '../src/ledger.ts';
import { loadBackends, pluginContext } from '../src/plugins.ts';
import { cleanupGit } from '../src/worktrees.ts';
import { testConfig } from './daemon-harness.ts';

function tmp(t: { after(fn: () => void): void }) {
  const dir = mkdtempSync(join(tmpdir(), 'launcher-plugins-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  return dir;
}

test('loadBackends imports the fake plugin by module path, awaits create, and refuses a config missing a required key', async t => {
  const dir = tmp(t);
  const clock = fakeClock(0), log = memoryLog(), ledger = openLedger(':memory:', clock);
  t.after(() => ledger.close());
  const contexts: string[] = [];
  const ctxFor = (id: string): PluginContext => { contexts.push(id); return pluginContext({ host: 'h', log, ledger, id, clock }); };
  // Relative module paths resolve against src/.
  const loaded = await loadBackends(testConfig(), ctxFor);
  assert.deepEqual([...loaded.keys()], ['fake']);
  assert.equal(loaded.get('fake')!.id, 'fake');
  assert.equal((await loaded.get('fake')!.health()).ok, true);
  assert.deepEqual(contexts, ['fake']);

  // An absolute module whose create resolves later: the Map holds the created backend.
  const slow = join(dir, 'slow-plugin.mjs');
  writeFileSync(slow, `export default { id: 'slow', configSchema: { type: 'object', additionalProperties: false, required: ['bin'], properties: { bin: { type: 'string', minLength: 1 } } },
    async create(config, ctx) { await new Promise(r => setTimeout(r, 20)); globalThis.__slowCreated = (globalThis.__slowCreated ?? 0) + 1;
      return { id: 'slow', bin: config.bin, host: ctx.host, async health() { return { ok: true, version: '1' }; } }; } };\n`);
  const created = () => (globalThis as { __slowCreated?: number }).__slowCreated ?? 0;
  const good = await loadBackends(testConfig({ backends: [{ id: 'slow', module: slow, config: { bin: '/bin/true' } }] }), ctxFor);
  assert.equal(created(), 1);
  assert.equal((good.get('slow') as unknown as { bin: string; host: string }).bin, '/bin/true');
  assert.equal((good.get('slow') as unknown as { host: string }).host, 'h');

  await assert.rejects(loadBackends(testConfig({ backends: [{ id: 'slow', module: slow, config: {} }] }), ctxFor),
    (err: unknown) => err instanceof ConfigError && err.pointer === '/backends/0/config/bin');
  await assert.rejects(loadBackends(testConfig({ backends: [{ id: 'slow', module: slow, config: { bin: '/bin/true', extra: 1 } }] }), ctxFor),
    (err: unknown) => err instanceof ConfigError && err.pointer === '/backends/0/config/extra');
  // A real plugin's schema is enforced before create.
  await assert.rejects(loadBackends(testConfig({ backends: [{ id: 't3', module: './backends/t3/index.ts', config: { bridge_bin: '/bin/t3-bridge', presets: {} } }] }), ctxFor),
    (err: unknown) => err instanceof ConfigError && err.pointer === '/backends/0/config/caller');
  await assert.rejects(loadBackends(testConfig({ backends: [{ id: 'other', module: slow, config: { bin: 'x' } }] }), ctxFor),
    (err: unknown) => err instanceof ConfigError && err.pointer === '/backends/0/id');
  await assert.rejects(loadBackends(testConfig({ backends: [{ id: 'gone', module: join(dir, 'missing.mjs'), config: {} }] }), ctxFor),
    (err: unknown) => err instanceof ConfigError && err.pointer === '/backends/0/module');
  assert.equal(created(), 1);
});

test('pluginContext: exec scrubs VECNET_* and *_API_KEY from the child env; redact and checkRoute are wired; readSecretFile refuses mode 0644', async t => {
  const dir = tmp(t);
  const clock = fakeClock(Date.parse('2026-11-05T00:00:00Z')), log = memoryLog(), ledger = openLedger(':memory:', clock);
  t.after(() => ledger.close());
  const ctx = pluginContext({ host: 'xsm', log, ledger, id: 'fake', clock });
  const saved = { ...process.env };
  t.after(() => { for (const k of ['VECNET_CREDENTIAL', 'OPENAI_API_KEY', 'LAUNCHER_PLAIN']) { if (saved[k] === undefined) delete process.env[k]; else process.env[k] = saved[k]; } });
  process.env.VECNET_CREDENTIAL = 'vn_secret';
  process.env.OPENAI_API_KEY = 'sk-secret';
  process.env.LAUNCHER_PLAIN = 'plain';
  const result = await ctx.exec([process.execPath, '-e', 'process.stdin.pipe(process.stdout); process.stdin.on("end", () => process.stderr.write(JSON.stringify(process.env)))'],
    { timeoutMs: 30_000, stdin: 'hello', env: { EXTRA_API_KEY: 'x', EXTRA_OK: '1' } });
  assert.equal(result.code, 0);
  assert.equal(result.stdout, 'hello');
  const env = JSON.parse(result.stderr) as Record<string, string>;
  assert.equal(env.VECNET_CREDENTIAL, undefined);
  assert.equal(env.OPENAI_API_KEY, undefined);
  assert.equal(env.EXTRA_API_KEY, undefined);
  assert.equal(env.LAUNCHER_PLAIN, 'plain');
  assert.equal(env.EXTRA_OK, '1');
  assert.equal((await ctx.exec([process.execPath, '-e', 'process.exit(3)'], { timeoutMs: 30_000 })).code, 3);
  await assert.rejects(ctx.exec([join(dir, 'no-such-binary')], { timeoutMs: 30_000 }), /exec failed/);

  assert.equal(ctx.redact('Authorization: Bearer abc.def'), 'Authorization: Bearer [redacted]');
  assert.deepEqual(await ctx.checkRoute({ base_url: 'http://example.com:8080/v1' }), { ok: false, models: [], detail: 'not_loopback' });
  const seen: string[] = [];
  const server = createServer((req, res) => {
    seen.push(`${req.url} ${req.headers.authorization}`);
    res.writeHead(200, { 'Content-Type': 'application/json' }); res.end(JSON.stringify({ data: [{ id: 'model-a' }] }));
  });
  await new Promise<void>(resolve => server.listen(0, '127.0.0.1', resolve));
  t.after(() => new Promise<void>(resolve => server.close(() => resolve())));
  const port = (server.address() as { port: number }).port;
  const key = join(dir, 'route.key');
  writePrivate(key, 'route-key\n');
  assert.deepEqual(await ctx.checkRoute({ base_url: `http://127.0.0.1:${port}/v1`, key_file: key }), { ok: true, models: ['model-a'] });
  assert.deepEqual(seen, ['/v1/models Bearer route-key']);

  const secret = join(dir, 'secret');
  writePrivate(secret, 'token-value');
  makePublicReadable(secret);
  await assert.rejects(ctx.readSecretFile(secret), /readable only by its owner/);
  if (process.platform !== 'win32') chmodSync(secret, 0o640);
  await assert.rejects(ctx.readSecretFile(secret), /readable only by its owner/);
  makeOwnerPrivate(secret);
  assert.equal(await ctx.readSecretFile(secret), 'token-value');

  ctx.store.set('k', 'v');
  assert.equal(ledger.kv('plugin:fake').get('k'), 'v');
  assert.equal(ctx.now().toISOString(), '2026-11-05T00:00:00.000Z');
  ctx.log.warn('note', { token: 'Bearer zzz', detail: 'Bearer zzz' });
  assert.doesNotMatch(log.text(), /zzz/);
  assert.equal(ctx.host, 'xsm');
});

// One command that starts a helper outside its process group, which keeps the output open, as a Git filter can.
function execLab(t: TestContext) {
  const clock = fakeClock(0), ledger = openLedger(':memory:', clock), dir = tmp(t), pids = join(dir, 'pids'), timers = new Set<object>(), { timer } = clock;
  clock.timer = (ms, fn) => {
    const key = {}, running = timer(ms, () => { timers.delete(key); fn(); }); timers.add(key);
    return { cancel() { timers.delete(key); running.cancel(); } };
  };
  t.after(() => { clock.advance(1000); ledger.close(); }); // A test that failed half way leaves no command behind.
  const log = memoryLog(), ctx = pluginContext({ host: 'h', log, ledger, id: 'fake', clock });
  const start = (then: string) => ctx.exec([process.execPath, '-e', `const { spawn } = require('node:child_process'), fs = require('node:fs');
    const helper = spawn(process.execPath, ['-e', 'setTimeout(() => {}, 5000)'], { detached: true, stdio: ['ignore', 'inherit', 'inherit'] });
    fs.writeSync(1, 'answer'); fs.writeFileSync(${JSON.stringify(pids + '.new')}, process.pid + ' ' + helper.pid); fs.renameSync(${JSON.stringify(pids + '.new')}, ${JSON.stringify(pids)}); ${then}`], { timeoutMs: 1000 });
  const started = async () => {
    for (let i = 0; i < 3000 && !existsSync(pids); i++) await new Promise(resolve => setTimeout(resolve, 10));
    const [command, helper] = readFileSync(pids, 'utf8').split(' ').map(Number);
    t.after(() => { try { process.kill(helper, 'SIGKILL'); } catch { /* has ended */ } });
    return command;
  };
  return { clock, ctx, dir, log, pids, start, started, timers };
}
// These wait without letting the event loop run: for a file, and for a child that has ended and that Node has not seen yet.
const until = (done: () => boolean) => { for (let i = 0; !done(); i++) { assert.ok(i < 3000, 'nothing happened'); Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 10); } };
const state = (pid: number) => (spawnSync('ps', ['-o', 'stat=', '-p', String(pid)], { encoding: 'utf8' }).stdout ?? '').trim();
const ended = (pid: number) => state(pid).startsWith('Z');
const groups = { skip: process.platform === 'win32' ? 'no process groups' : false };
const states = { skip: groups.skip || (state(process.pid) ? false : '"ps" shows no process states') };

test('exec ends at its time limit although a process that left the group still holds its output', async t => {
  const f = execLab(t), running = f.start('setTimeout(() => {}, 5000);');
  await f.started(); const from = performance.now(); f.clock.advance(1000);
  assert.equal((await running).code, -1);
  assert.ok(performance.now() - from < 3000, 'it waited for the helper');
});

test('exec keeps the answer of a command that ended before the limit and left such a process behind', async t => {
  const f = execLab(t), running = f.start('process.exit(0);'); await f.started();
  while (process.getActiveResourcesInfo().includes('ProcessWrap')) await new Promise(resolve => setTimeout(resolve, 10)); // Until Node has seen the exit.
  f.clock.advance(1000);
  assert.deepEqual(await running, { code: 0, stdout: 'answer', stderr: '' });
});

test('exec does not signal a gone process group at its limit, but still kills a surviving in-group descendant', states, async t => {
  const kill = process.kill.bind(process);
  const sigkills: number[] = [];
  const mocked = t.mock.method(process, 'kill', (pid: number, signal?: string | number) => {
    if (pid < 0 && signal === 'SIGKILL') sigkills.push(pid);
    return kill(pid, signal);
  });
  t.after(() => mocked.mock.restore());

  // 1. Detached helper outside the process group: group is already empty when command exits, so limit must not SIGKILL -pid.
  const f = execLab(t), running = f.start('process.exit(0);');
  const cmdPid = await f.started();
  while (process.getActiveResourcesInfo().includes('ProcessWrap')) await new Promise(resolve => setTimeout(resolve, 10));
  f.clock.advance(1000);
  assert.deepEqual(await running, { code: 0, stdout: 'answer', stderr: '' });
  assert.deepEqual(sigkills, [], `expected no SIGKILL to gone group -${cmdPid}`);

  // 2. Non-detached descendant still inside the process group: limit must still SIGKILL -pid to end it.
  const clock = fakeClock(0), ledger = openLedger(':memory:', clock), dir = tmp(t), pidFile = join(dir, 'child.pid');
  t.after(() => { clock.advance(1000); ledger.close(); });
  const ctx = pluginContext({ host: 'h', log: memoryLog(), ledger, id: 'fake', clock });
  const inGroup = ctx.exec([process.execPath, '-e', `const { spawn } = require('node:child_process'), fs = require('node:fs');
    const worker = spawn(process.execPath, ['-e', 'setTimeout(() => {}, 30000)'], { stdio: ['ignore', 'inherit', 'inherit'] });
    fs.writeFileSync(${JSON.stringify(pidFile + '.new')}, process.pid + ' ' + worker.pid); fs.renameSync(${JSON.stringify(pidFile + '.new')}, ${JSON.stringify(pidFile)});
    process.exit(0);`], { timeoutMs: 1000 });
  for (let i = 0; i < 3000 && !existsSync(pidFile); i++) await new Promise(resolve => setTimeout(resolve, 10));
  const [leaderPid, workerPid] = readFileSync(pidFile, 'utf8').split(' ').map(Number);
  t.after(() => { try { kill(workerPid, 'SIGKILL'); } catch { /* ended */ } });
  while (process.getActiveResourcesInfo().includes('ProcessWrap')) await new Promise(resolve => setTimeout(resolve, 10));
  clock.advance(1000);
  assert.equal((await inGroup).code, 0);
  assert.deepEqual(sigkills, [-leaderPid], 'surviving in-group member must still receive SIGKILL');
  // Whoever adopts the worker may leave it as a zombie for a while, as the owner of a CI step does.
  until(() => /^(Z|$)/.test(state(workerPid)));
});

test('exec keeps the answer of a command that ended in time when the launcher stood still past the limit', states, async t => {
  const f = execLab(t), running = f.start('process.exit(0);');
  until(() => existsSync(f.pids)); until(() => ended(Number(readFileSync(f.pids, 'utf8').split(' ')[0])));
  f.clock.advance(1000); await f.started(); // exec has seen neither the output nor the exit.
  assert.deepEqual(await running, { code: 0, stdout: 'answer', stderr: '' });
});

const unread = { code: -1, stdout: '', stderr: '' };
for (const [what, answer] of [['limit', { code: 0, stdout: ' M work.txt\n', stderr: '' }], ['abort', unread], ['abort in the next turn', unread]] as const) test(`exec gives no good code without the output when its ${what} comes between the exit and the output`, states, async t => {
  const f = execLab(t), go = join(f.dir, 'go'), pid = join(f.dir, 'pid'), wrote = join(f.dir, 'wrote'), stop = new AbortController();
  const running = f.ctx.exec(['/bin/sh', '-c', 'echo $$ > "$2"; while [ ! -e "$1" ]; do sleep 0.01; done; echo " M work.txt"', 'sh', go, pid], { timeoutMs: 1000, signal: stop.signal });
  // One poll of the loop returns the end of another child and a readable pipe. The pipe comes first, and in its callback the
  // command writes and ends. Node then looks at all children, so it sees this exit before it reads the output.
  const other = spawn('/bin/sh', ['-c', 'exit 0'], { stdio: 'ignore' }), readable = spawn('/bin/sh', ['-c', 'echo x; : > "$1"; exec sleep 5', 'sh', wrote], { stdio: ['ignore', 'pipe', 'ignore'] });
  t.after(() => { readable.kill('SIGKILL'); });
  let seen = false;
  readable.stdout.once('data', () => {
    until(() => existsSync(pid) && readFileSync(pid, 'utf8').endsWith('\n')); writeFileSync(go, '');
    until(() => ended(Number(readFileSync(pid, 'utf8')))); seen = true;
  });
  // The first exit after that callback is in the same turn; nothing of the command's output has been read yet.
  other.once('exit', () => {
    assert.ok(seen);
    if (what === 'limit') queueMicrotask(() => f.clock.advance(1000));
    else if (what === 'abort') queueMicrotask(() => stop.abort());
    else { setTimeout(() => stop.abort(), 1); setImmediate(() => { const from = performance.now(); while (performance.now() - from < 5); }); } // Timers come before pipes.
  });
  until(() => existsSync(wrote)); until(() => ended(other.pid!));
  assert.deepEqual(await running, answer);
});

test('exec refuses, and the launcher goes on, when no file descriptor is left for the pipes', groups, t => {
  const src = (name: string) => JSON.stringify(new URL(`../src/${name}`, import.meta.url).href);
  const run = spawnSync('/bin/sh', ['-c', 'ulimit -n 60; exec "$0" --input-type=module -e "$1"', process.execPath, `import { openSync } from 'node:fs';
    import { pluginContext } from ${src('plugins.ts')}; import { openLedger } from ${src('ledger.ts')};
    const clock = { now: () => 0, sleep: async () => {}, timer: () => ({ cancel() {} }) }, log = { info() {}, warn() {}, error() {} };
    const ctx = pluginContext({ host: 'h', log, ledger: openLedger(':memory:', clock), id: 'fake', clock });
    try { for (;;) openSync('/dev/null'); } catch {}
    const run = signal => ctx.exec(['/bin/true'], { timeoutMs: 1000, signal }).then(() => 'ran', error => error.message), stop = new AbortController();
    const said = [run(), run(stop.signal)]; stop.abort();
    const all = await Promise.all(said); setTimeout(() => console.log(all.join()), 50);`], { cwd: tmp(t), encoding: 'utf8', timeout: 60_000 });
  assert.equal(run.stdout, 'exec failed,exec failed\n', run.stderr);
});

// A child whose events the test sends itself. Its output stays open, as when a helper holds it.
function childLab(t: TestContext) {
  const child = Object.assign(new EventEmitter(), { stdin: new PassThrough(), stdout: new PassThrough(), stderr: new PassThrough(), exitCode: null as number | null, signalCode: null,
    hangs: false, held: true, unref() { child.held = false; } });
  let open = 2; for (const s of [child.stdout, child.stderr]) s.once('close', () => { if (!--open && !child.hangs) child.emit('close', child.exitCode); });
  const mocked = t.mock.method(childProcess, 'spawn', () => child); syncBuiltinESMExports();
  t.after(() => { mocked.mock.restore(); syncBuiltinESMExports(); });
  return { child, exit() { child.exitCode = 0; child.emit('exit', 0, null); } };
}
const turn = () => new Promise(resolve => setImmediate(resolve));

// Node reads at most 2 MiB of a pipe in one turn of the loop, so with large pipes the output comes in for many turns after the exit.
for (const what of ['limit', 'abort']) test(`exec gives a good code only with the whole output when its ${what} comes while the output of an ended command is read`, async t => {
  const codes: number[] = [];
  for (let at = 0; at < 20; at++) await t.test(`${at} turns after the exit`, async t => {
    const f = execLab(t), { child, exit } = childLab(t), stop = new AbortController();
    const running = f.ctx.exec(['command'], { timeoutMs: 1000, signal: stop.signal });
    exit();
    for (let i = 0; i < 40; i++) {
      if (i === at) if (what === 'limit') f.clock.advance(1000); else stop.abort();
      if (i < 8 && !child.stdout.destroyed) child[i % 2 ? 'stderr' : 'stdout'].write(String(i));
      await turn();
    }
    const { code, stdout, stderr } = await running; codes.push(code);
    if (code === 0) assert.deepEqual([stdout, stderr], ['0246', '1357']); else assert.equal(code, -1);
  });
  // At the limit the rest is waited for, and an abort ends the command at once.
  assert.deepEqual(codes, what === 'limit' ? Array(20).fill(0) : [...Array(codes.indexOf(0)).fill(-1), ...Array(20 - codes.indexOf(0)).fill(0)]);
  if (what === 'abort') assert.ok(codes.indexOf(0) >= 8 && codes.indexOf(0) <= 12, `good from turn ${codes.indexOf(0)}`);
});

test('exec ends soon after its limit although a helper writes on in every turn of the loop', async t => {
  const f = execLab(t), { child, exit } = childLab(t); let code: number | undefined;
  const running = f.ctx.exec(['command'], { timeoutMs: 1000 }).then(result => { code = result.code; });
  exit(); f.clock.advance(1000);
  for (let i = 0; i < 60 && !child.stdout.destroyed; i++) { child.stdout.write('more'); await turn(); }
  assert.ok(child.stdout.destroyed, 'it waits for the helper'); await running; assert.equal(code, -1);
  assert.equal(f.timers.size, 0, 'a timer keeps the launcher alive');
});

// The answer comes from a program behind the command, as with a wrapper that starts one and ends.
for (const what of ['limit', 'abort', 'end of the worker']) test(`exec gives a good code only with all that a worker writes after the end of its command: ${what}`, async t => {
  const f = execLab(t), { child, exit } = childLab(t), stop = new AbortController();
  const running = f.ctx.exec(['command'], { timeoutMs: 1000, signal: stop.signal }); exit();
  const lines = Array.from({ length: 20 }, (_, n) => `line ${n + 1}\n`);
  for (const [n, line] of lines.entries()) {
    for (let i = 0; i < 10; i++) await turn(); // The pipes are empty for a while before each line.
    if (n === 7) if (what === 'limit') f.clock.advance(1000); else if (what === 'abort') stop.abort();
    if (!child.stdout.destroyed) child.stdout.write(line);
  }
  if (what === 'end of the worker') { child.stdout.end(); child.stderr.end(); child.stdout.resume(); child.stderr.resume(); }
  const { code, stdout } = await running;
  if (what === 'end of the worker') assert.deepEqual([code, stdout], [0, lines.join('')]); else assert.equal(code, -1);
});

// On Windows taskkill has 30 s, and until then the command can still be at work.
const KILLED_WAIT = process.platform === 'win32' ? 35_000 : 5_000;
const someTurns = async () => { for (let i = 0; i < 40; i++) await turn(); };

// SIGKILL does not end a process that hangs in the kernel, such as a Git on a dead network drive, and 'close' waits for its end.
for (const what of ['limit', 'abort', 'too much output']) test(`exec gives up on a command that does not end when it is killed: ${what}`, async t => {
  const f = execLab(t), { child } = childLab(t), stop = new AbortController(); child.hangs = true;
  let answer: Awaited<ReturnType<typeof f.start>> | undefined;
  const running = f.ctx.exec(['command'], { timeoutMs: 1000, signal: stop.signal }).then(result => { answer = result; });
  child.stdout.write('begun'); await turn();
  if (what === 'limit') f.clock.advance(1000); else if (what === 'abort') stop.abort(); else child.stderr.write(Buffer.alloc(16 * 1024 * 1024));
  await someTurns(); assert.ok(child.stdout.destroyed);
  f.clock.advance(KILLED_WAIT - 1); await someTurns(); assert.equal(answer, undefined, 'it did not wait for the end');
  f.clock.advance(1); await someTurns(); assert.deepEqual(answer, { code: -1, stdout: 'begun', stderr: '' });
  assert.deepEqual([child.held, child.stdin.destroyed, f.timers.size], [false, true, 0], 'something keeps the launcher alive'); await running;
  child.emit('exit', null, 'SIGKILL'); child.emit('close', null); await someTurns(); // It ends after all.
});

test('exec keeps the good code of a command that has ended and whose close never comes', async t => {
  const f = execLab(t), { child, exit } = childLab(t); child.hangs = true;
  const running = f.ctx.exec(['command'], { timeoutMs: 1000 });
  child.stdout.write('all of it'); exit(); await someTurns();
  f.clock.advance(1000); await someTurns(); f.clock.advance(KILLED_WAIT);
  assert.deepEqual(await running, { code: 0, stdout: 'all of it', stderr: '' });
});

// Commands that never close: each start has a child of its own.
function hangingLab(t: TestContext) {
  const f = execLab(t), children: ReturnType<typeof childLab>['child'][] = [];
  const mocked = t.mock.method(childProcess, 'spawn', () => {
    const child = Object.assign(new EventEmitter(), { stdin: new PassThrough(), stdout: new PassThrough(), stderr: new PassThrough(), exitCode: null as number | null, signalCode: null, hangs: true, held: true, unref() {} });
    children.push(child); return child;
  });
  syncBuiltinESMExports(); t.after(() => { mocked.mock.restore(); syncBuiltinESMExports(); });
  /** Runs one to its end and gives the number of commands that were started until now. "exit" is the code or the signal that ends it. */
  const run = async (argv: string[], { cwd, exit, hungRetryMs }: { cwd?: string; exit?: number | 'SIGTERM'; hungRetryMs?: number } = {}) => {
    const running = f.ctx.exec(argv, { timeoutMs: 1000, cwd, hungRetryMs });
    if (exit !== undefined) {
      const child: { exitCode: number | null; signalCode: string | null; emit: EventEmitter['emit'] } = children.at(-1)!;
      if (typeof exit === 'number') child.exitCode = exit; else child.signalCode = exit;
      child.emit('exit', child.exitCode, child.signalCode);
    }
    await someTurns(); f.clock.advance(1000); await someTurns(); f.clock.advance(KILLED_WAIT);
    assert.deepEqual(await running, { code: typeof exit === 'number' ? exit : -1, stdout: '', stderr: '' }); return children.length;
  };
  return { ...f, children, run };
}

test('exec counts no command as hanging that has ended', async t => {
  const f = hangingLab(t), started: number[] = [];
  for (const exit of [0, 0, 0, 0, 'SIGTERM', 'SIGTERM', 'SIGTERM', 'SIGTERM'] as const) started.push(await f.run(['command'], { exit }));
  assert.deepEqual(started, [1, 2, 3, 4, 5, 6, 7, 8]); assert.doesNotMatch(f.log.text(), /hangs/);
});

// The old ones can hang for ever although the command works again, as when the drive was replaced.
test('exec tries a command of which three hang once an hour, and starts it as usual when it ends again', async t => {
  const f = hangingLab(t), { run } = f, hour = 3_600_000, one = 1000 + KILLED_WAIT;
  for (let i = 1; i <= 3; i++) assert.equal(await run(['git']), i);
  f.clock.advance(hour - 4 * one); assert.equal(await run(['git']), 3, 'before the hour was over');
  f.clock.advance(4 * one); assert.equal(await run(['git']), 4, 'after an hour');
  assert.equal(await run(['git']), 4, 'only one more');
  f.clock.advance(hour); assert.equal(await run(['git'], { exit: 0 }), 5);
  assert.deepEqual([await run(['git'], { exit: 0 }), await run(['git'], { exit: 0 })], [6, 7], 'it works again');
  // The ends of the old ones do not count for those that hang now.
  assert.deepEqual([await run(['git']), await run(['git']), await run(['git'])], [8, 9, 10]);
  for (const child of f.children.slice(0, 4)) child.emit('exit', null, 'SIGKILL');
  assert.equal(await run(['git']), 10);
});

test('exec does not forget those that hang because another one ended', async t => {
  const f = hangingLab(t), { run } = f;
  for (let i = 0; i < 2; i++) { await run(['git']); await run(['git'], { exit: 0 }); }
  assert.deepEqual([await run(['git']), await run(['git'])], [5, 5]);
});

test('exec counts the hour from the last one that hangs, and of several calls at its end starts one', async t => {
  const f = hangingLab(t), { run } = f, hour = 3_600_000;
  await run(['git']); await run(['git']); f.clock.advance(2 * hour); await run(['git']);
  assert.equal(await run(['git']), 3, 'the hour was counted from the first one');
  f.clock.advance(hour); const calls = [1, 2, 3].map(() => f.ctx.exec(['git'], { timeoutMs: 1000 }));
  await someTurns(); assert.equal(f.children.length, 4); f.clock.advance(1000); await someTurns(); f.clock.advance(KILLED_WAIT);
  assert.deepEqual((await Promise.all(calls)).map(answer => answer.code), [-1, -1, -1]);
});

test('exec starts a command as usual again when its hourly try ends only by the kill', async t => {
  const f = hangingLab(t), { run } = f; for (let i = 0; i < 3; i++) await run(['git']);
  f.clock.advance(3_600_000); const slow = f.ctx.exec(['git'], { timeoutMs: 1000 });
  await someTurns(); f.clock.advance(1000); await someTurns(); f.children[3]!.emit('exit', null, 'SIGKILL'); f.clock.advance(KILLED_WAIT);
  assert.equal((await slow).code, -1); assert.deepEqual([await run(['git']), await run(['git'])], [5, 6]);
});

for (const [who, ends] of [['the hourly one', 3], ['an old one', 0]] as const) test(`an hourly try that hangs counts as the others do: ${who} ends first`, async t => {
  const f = hangingLab(t), { run } = f; for (let i = 0; i < 3; i++) await run(['git']);
  f.clock.advance(3_600_000); assert.equal(await run(['git']), 4);
  f.children[ends]!.emit('exit', null, 'SIGKILL'); assert.equal(await run(['git']), 4, 'three still hang');
  f.children[1]!.emit('exit', null, 'SIGKILL'); assert.equal(await run(['git']), 5);
});

test('an hourly try that ends late does not clear the count of those that began to hang meanwhile', async t => {
  const f = hangingLab(t), { run } = f; for (let i = 0; i < 3; i++) await run(['git']);
  f.clock.advance(3_600_000); const slow = f.ctx.exec(['git'], { timeoutMs: 600_000 }), late = f.children[3]!;
  for (const child of f.children.slice(0, 3)) child.emit('exit', null, 'SIGKILL');
  assert.deepEqual([await run(['git']), await run(['git']), await run(['git'])], [5, 6, 7]);
  late.exitCode = 0; late.emit('exit', 0, null); late.emit('close', 0); assert.equal((await slow).code, 0);
  assert.equal(await run(['git']), 7);
});

// The cleanup asks a little more than an hour behind its last end, so an hourly try would let each of its commands through.
test('a cleanup behind a drive that does not answer tries its Git only once a day', async t => {
  const f = hangingLab(t), git = cleanupGit(f.ctx, '/worktree'), started: number[] = [];
  for (let hour = 0; hour < 48; hour++) {
    const look = assert.rejects(git(['status'], 1000), /workspace git operation failed/);
    await someTurns(); f.clock.advance(1000); await someTurns(); f.clock.advance(KILLED_WAIT); await look;
    started.push(f.children.length); f.clock.advance(3_600_000);
  }
  assert.deepEqual([started[2], started[25], started[47]], [3, 3, 4]);
});

test('exec tries a hanging command again also when the clock was set back', async t => {
  const f = hangingLab(t), { now } = f.clock; for (let i = 0; i < 3; i++) await f.run(['git']);
  f.clock.now = () => now() - 30 * 24 * 3_600_000;
  assert.equal(await f.run(['git']), 4);
});

test('exec does not start a command again while three of it hang', async t => {
  const f = hangingLab(t), { children, run } = f;
  const same = ['/usr/bin/git', 'a secret prompt'];
  assert.deepEqual([await run(same), await run(same)], [1, 2]); assert.doesNotMatch(f.log.text(), /hangs/);
  assert.equal(await run(same), 3); assert.match(f.log.text(), /hangs.*"git"/s); assert.doesNotMatch(f.log.text(), /secret/);
  assert.deepEqual([await run(same), await run(same)], [3, 3], 'a fourth one was started');
  assert.deepEqual([await run(['/usr/bin/git', 'other']), await run(same, { cwd: '/' })], [4, 5], 'another command was not started');
  children[0]!.emit('exit', null, 'SIGKILL');
  assert.deepEqual([await run(same), await run(same)], [6, 6], 'one has ended, so one more can start');
  for (const child of children) child.emit('exit', null, 'SIGKILL');
  assert.deepEqual([await run(same), await run(same), await run(same), await run(same)], [7, 8, 9, 9]);
});

test('exec fails when what a helper writes after the end of the command goes over 16 MiB', async t => {
  const f = execLab(t), { child, exit } = childLab(t), running = f.ctx.exec(['command'], { timeoutMs: 1000 });
  child.stdout.write('answer'); exit();
  for (let i = 0; i < 10; i++) await turn();
  child.stdout.write(Buffer.alloc(16 * 1024 * 1024));
  assert.equal((await running).code, -1);
});

test('exec fails a command that writes more than 16 MiB, and takes 16 MiB', async t => {
  const f = execLab(t), write = (stream: string, more: number) => f.ctx.exec([process.execPath, '-e', `process.${stream}.write(Buffer.alloc(16 * 1024 * 1024 + ${more}, 'x'))`], { timeoutMs: 1000 });
  const full = await write('stdout', 0); assert.equal(full.code, 0); assert.equal(full.stdout.length, 16 * 1024 * 1024);
  assert.equal((await write('stdout', 1)).code, -1); assert.equal((await write('stderr', 1)).code, -1);
});

test('pluginContext.sleep runs on the daemon Clock, never a real timer', async t => {
  const clock = fakeClock(Date.parse('2026-11-05T00:00:00Z')), ledger = openLedger(':memory:', clock);
  t.after(() => ledger.close());
  const ctx = pluginContext({ host: 'xsm', log: memoryLog(), ledger, id: 't3', clock });
  let woke = false;
  const sleeping = ctx.sleep(3000).then(() => { woke = true; });
  await new Promise(resolve => setTimeout(resolve, 20));
  assert.equal(woke, false);
  clock.advance(3000);
  await sleeping;
  assert.equal(woke, true);
});

test('pluginContext.exec passes CommandRefusedError through unchanged without spawning, while spawn errors stay exec failed', async t => {
  const dir = tmp(t), shim = join(dir, 'bridge.cmd');
  writeFileSync(shim, '@echo off\r\n');
  const clock = fakeClock(0), ledger = openLedger(':memory:', clock);
  t.after(() => ledger.close());
  const ctx = pluginContext({ host: 'h', log: memoryLog(), ledger, id: 'fake', clock });
  const platform = Object.getOwnPropertyDescriptor(process, 'platform')!;
  const spawned = t.mock.method(childProcess, 'spawn');
  syncBuiltinESMExports();
  t.after(() => { Object.defineProperty(process, 'platform', platform); spawned.mock.restore(); syncBuiltinESMExports(); });
  Object.defineProperty(process, 'platform', { ...platform, value: 'win32' });
  await assert.rejects(ctx.exec([shim, 'secret\nline'], { timeoutMs: 1000 }),
    (err: unknown) => err instanceof CommandRefusedError && err.reason === 'line_break' && /bridge\.cmd/.test(err.message) && !err.message.includes('secret'));
  await assert.rejects(ctx.exec([shim, 'secret '.repeat(1300)], { timeoutMs: 1000 }),
    (err: unknown) => err instanceof CommandRefusedError && err.reason === 'too_long' && /bridge\.cmd/.test(err.message) && !err.message.includes('secret'));
  assert.equal(spawned.mock.callCount(), 0, 'spawn must not run after CommandRefusedError');
  Object.defineProperty(process, 'platform', platform);
  spawned.mock.restore(); syncBuiltinESMExports();
  await assert.rejects(ctx.exec([join(dir, 'missing-binary')], { timeoutMs: 1000 }),
    (err: unknown) => err instanceof Error && !(err instanceof CommandRefusedError) && err.message === 'exec failed');
  // store.tx commits and rolls back atomically on the ledger.
  ctx.store.tx!(() => { ctx.store.set('a', '1'); ctx.store.set('b', '2'); });
  assert.deepEqual([ctx.store.get('a'), ctx.store.get('b')], ['1', '2']);
  assert.throws(() => ctx.store.tx!(() => { ctx.store.delete('a'); throw new Error('boom'); }), /boom/);
  assert.deepEqual([ctx.store.get('a'), ctx.store.get('b')], ['1', '2']);
});
