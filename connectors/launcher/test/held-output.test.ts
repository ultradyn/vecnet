import { test } from 'node:test';
import type { TestContext } from 'node:test';
import assert from 'node:assert/strict';
import childProcess from 'node:child_process';
import type { ChildProcess } from 'node:child_process';
import { existsSync, mkdtempSync, readFileSync, writeFileSync } from 'node:fs';
import { syncBuiltinESMExports } from 'node:module';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { setTimeout as delay } from 'node:timers/promises';
import { nodeCommand, removeTree } from './fixtures/platform.ts';
import { commandInvocation } from '../../hub-client/src/platform.ts';
import { fakeClock, memoryLog } from '../../hub-client/testing/fixtures.ts';
import { openDeliveryLease } from '../src/codex/connector-status.ts';
import { acquireGuard } from '../src/codex/ownership.ts';
import type { Owner } from '../src/codex/ownership.ts';
import { spawnClaudeDeliver, spawnClaudeInbox } from '../src/delivery/claude-adapter.ts';
import { spawnClaudeSnapshot } from '../src/delivery/claude-status.ts';
import { spawnWatchChild } from '../src/delivery/watch-pool.ts';

// The npm command and cmd.exe are wrappers: what they started can outlive them, with the
// output still open. Each command here leaves such a process behind. runHook has its
// tests beside the engine's.
const windows = process.platform === 'win32';
const linuxOnly = windows && 'native Claude delivery is Linux-only';

/** A CLI that starts the holder of its output, says `says`, and then does `then`. */
function lab(t: TestContext, says: string, then: string, stream: 'stdout' | 'stderr' = 'stdout') {
  const dir = mkdtempSync(join(tmpdir(), 'vn-held-')), file = join(dir, 'pid');
  const holder = () => existsSync(file) ? Number(readFileSync(file, 'utf8')) : 0;
  const alive = () => { try { process.kill(holder(), 0); return true; } catch { return false; } };
  t.after(async () => { if (holder() && alive()) process.kill(holder(), 'SIGKILL'); await removeTree(dir); });
  const bin = nodeCommand(join(dir, 'vecnet'), `const { spawn } = require('node:child_process'), { mkdirSync, writeFileSync, renameSync } = require('node:fs');
if (process.argv.includes('mkdir-private')) { mkdirSync(process.argv.at(-1), { recursive: true }); process.exit(0); }
const holder = spawn(process.execPath, ['-e', 'setTimeout(() => {}, 30000)'], { detached: true, windowsHide: true, stdio: ['ignore', ${stream === 'stdout'} ? 'inherit' : 'ignore', ${stream === 'stderr'} ? 'inherit' : 'ignore'] });
writeFileSync(${JSON.stringify(file + '.new')}, String(holder.pid)); holder.unref();
process.${stream}.write(${JSON.stringify(says)}, () => { renameSync(${JSON.stringify(file + '.new')}, ${JSON.stringify(file)}); ${then} });`);
  const env = { ...Object.fromEntries(Object.entries(process.env).filter((e): e is [string, string] => e[1] !== undefined)), HOME: dir, VECNET_BIN: bin };
  return { dir, bin, env, clock: fakeClock(1000), log: memoryLog(),
    /** `pending` settles when the command ends. */
    async started(pending: Promise<unknown>) {
      let ended = false; const end = () => { ended = true; }; void pending.then(end, end);
      while (!holder() && !ended) await delay(10);
      assert.ok(holder(), 'the command ended before it started the holder'); await delay(50);
    },
    /** taskkill ends the whole tree while the command still runs. */
    notWaited(killed = false) { if (!killed || !windows) assert.ok(alive(), 'it waited for the holder'); } };
}
const ends = (code: number) => `process.exit(${code});`, hangs = 'setTimeout(() => {}, 30000);', untilAsked = 'process.stdin.on("end", () => process.exit(0)).resume();';
/** Ends the command of `started` as a crash would, and says what `look` sees at that moment. */
async function atItsEnd<T>(started: ChildProcess, look: () => T): Promise<T> {
  const seen = new Promise<T>(resolve => { started.once('exit', () => resolve(look())); });
  started.kill('SIGKILL'); return seen;
}
/** The child that `start` starts, before it returns. */
async function childOf<T>(start: () => Promise<T>): Promise<[T, ChildProcess]> {
  const { spawn } = childProcess; let child: ChildProcess | undefined, result: Promise<T>;
  childProcess.spawn = ((...args: Parameters<typeof spawn>) => child = Reflect.apply(spawn, childProcess, args)) as typeof spawn; syncBuiltinESMExports();
  try { result = start(); } finally { childProcess.spawn = spawn; syncBuiltinESMExports(); }
  return [await result, child!];
}
const coordinates = (dir: string) => ({ profile: 'p', config: join(dir, 'config.toml'), hubEndpoint: 'https://hub.example', caller: 'peer_A', recipient: 'peer_A' });
const frame = { bindingKey: 'ab'.repeat(32), generation: '01'.repeat(16), msgId: 'n'.repeat(32), threadId: 't', messageId: 'm' };
const owner = (dir: string): Owner => ({ configPath: join(dir, 'config.toml'), profile: 'p', as: '', hub: 'https://hub.invalid', caller: 'peer', codexHome: dir, threadId: 't', generation: 'a'.repeat(32) });

test('nobody waits for a process that holds the output of a command', { concurrency: true }, async t => {
  await Promise.all([
    t.test('the inbox read of a command that ends', { skip: linuxOnly }, async t => {
      const l = lab(t, '{"events":[],"next_cursor":"e1.7"}', ends(0));
      assert.deepEqual(await spawnClaudeInbox(l.env, l.clock)(coordinates(l.dir), 'head'), { events: [], nextCursor: 'e1.7' }); l.notWaited();
    }),
    t.test('the inbox read at its time limit, whatever was said', { skip: linuxOnly }, async t => {
      const l = lab(t, '{"events":[],"next_cursor":"e1.7"}', hangs), page = spawnClaudeInbox(l.env, l.clock)(coordinates(l.dir), 'head');
      await l.started(page); l.clock.advance(8000); assert.equal(await page, undefined); l.notWaited(true);
    }),
    t.test('the snapshot of a command that ends', { skip: linuxOnly }, async t => {
      const l = lab(t, '{"version":1,"bindings":[]}', ends(0));
      assert.deepEqual(await spawnClaudeSnapshot(l.env)(), { version: 1, bindings: [] }); l.notWaited();
    }),
    t.test('the snapshot at its time limit, whatever was said', { skip: linuxOnly }, async t => {
      const l = lab(t, '{"version":1,"bindings":[]}', hangs);
      assert.equal(await spawnClaudeSnapshot(l.env)(), undefined); l.notWaited(true);
    }),
    t.test('the send of a command that ends', { skip: linuxOnly }, async t => {
      const l = lab(t, 'why', ends(5), 'stderr');
      assert.deepEqual(await spawnClaudeDeliver(l.env, l.clock)(frame), { exit: 5, stderr: 'why' }); l.notWaited();
    }),
    t.test('the send at its time limit is uncertain', { skip: linuxOnly }, async t => {
      const l = lab(t, 'why', hangs, 'stderr'), sent = spawnClaudeDeliver(l.env, l.clock)(frame);
      await l.started(sent); l.clock.advance(5000); assert.deepEqual(await sent, { exit: 4, stderr: 'why' }); l.notWaited(true);
    }),
    t.test('a watch that ends', async t => {
      const l = lab(t, '{"type":"watch_stopped","cursor":"","data":{"status":401}}\n', ends(2));
      const child = spawnWatchChild({ command: commandInvocation([l.bin, 'watch'], l.env), env: l.env, log: l.log });
      assert.deepEqual(await child.ended, { kind: 'terminal', status: 401 }); l.notWaited();
    }),
    t.test('a watch that its pool closes', async t => {
      const l = lab(t, '', hangs), child = spawnWatchChild({ command: commandInvocation([l.bin, 'watch'], l.env), env: l.env, log: l.log });
      await l.started(child.ended); child.close(); assert.deepEqual(await child.ended, { kind: 'reconnect' }); l.notWaited(true);
    }),
    t.test('a guard that ends, and its lock is gone at once', async t => {
      const l = lab(t, '{"ready":true}\n', hangs), [guard, child] = await childOf(() => acquireGuard(l.bin, l.env, owner(l.dir), 'a'.repeat(24), 'b'.repeat(32), l.clock));
      assert.equal(guard.valid(), true); assert.equal(await atItsEnd(child, guard.valid), false);
      await assert.rejects(guard.finish('accepted'), /ownership_guard_lost/); l.notWaited();
    }),
    t.test('a guard at its time limit', async t => {
      const l = lab(t, '{"ready":true}\n', hangs), guard = await acquireGuard(l.bin, l.env, owner(l.dir), 'a'.repeat(24), 'b'.repeat(32), l.clock);
      l.clock.advance(32_000); while (guard.valid()) await delay(5);
      await assert.rejects(guard.finish('accepted'), /ownership_guard_lost/); l.notWaited(true);
    }),
    t.test('a guard that ends without an answer', async t => {
      const l = lab(t, '', ends(1));
      await assert.rejects(acquireGuard(l.bin, l.env, owner(l.dir), 'a'.repeat(24), 'b'.repeat(32), l.clock), /ownership_guard_refused/); l.notWaited();
    }),
  ]);
});

/** The lease as Windows takes it. Elsewhere the same code runs with this CLI in place of the native helper. */
function windowsLease(l: ReturnType<typeof lab>, onLost: () => void) {
  const platform = Object.getOwnPropertyDescriptor(process, 'platform')!;
  Object.defineProperty(process, 'platform', { ...platform, value: 'win32' });
  try { return openDeliveryLease(join(l.dir, 'state', 'bindings.json'), -1, { env: l.env, onLost }); } // The helper is started before this returns.
  finally { Object.defineProperty(process, 'platform', platform); }
}
test('the Windows lease is lost when its helper ends, whoever holds the output', async t => {
  const l = lab(t, 'locked\n', hangs); let lost = 0;
  const [lease, child] = await childOf(() => windowsLease(l, () => { lost++; })); assert.ok(lease); assert.equal(lease.valid(), true);
  assert.deepEqual(await atItsEnd(child, () => [lease.valid(), lost]), [false, 1]);
  await lease.close(); assert.equal(lost, 1); l.notWaited();
});
test('the Windows lease closes with its helper, whoever holds the output', async t => {
  const l = lab(t, 'locked\n', untilAsked); let lost = 0;
  const lease = await windowsLease(l, () => { lost++; }); assert.ok(lease);
  await lease.close(); assert.equal(lease.valid(), false); assert.equal(lost, 0); l.notWaited();
});
