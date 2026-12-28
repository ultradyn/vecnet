import { test } from 'node:test';
import type { TestContext } from 'node:test';
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { mkdirSync, mkdtempSync, readdirSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { nodeCommand, removeTree } from './fixtures/platform.ts';

const alive = (pid: number) => { try { process.kill(pid, 0); return true; } catch { return false; } };
/** A program that never reads its input. It ends with the directory of its test, so that no test has to end it by its
 * process id, which Windows may have given to another process. */
const program = (dir: string, starts: string) => JSON.stringify(`const fs = require('node:fs'), dir = ${JSON.stringify(dir)}; ${starts}
setInterval(() => { if (!fs.existsSync(dir)) process.exit(); }, 50); setTimeout(() => process.exit(), 30000);`);
function directory(t: TestContext) {
  const dir = mkdtempSync(join(tmpdir(), 'vn-cancel-')); t.after(() => removeTree(dir)); return dir;
}

/** Runs cancelling-process.ts, and fails when that has not ended 5 seconds after its last command. Returns how many commands had their output held. */
async function endsAfter(t: TestContext, ...args: string[]) {
  const started = spawn(process.execPath, ['--disable-warning=ExperimentalWarning', join(import.meta.dirname, 'fixtures', 'cancelling-process.ts'), ...args],
    { windowsHide: true, stdio: ['ignore', 'pipe', 'inherit'] });
  t.after(() => { started.kill('SIGKILL'); });
  const ended = once(started, 'exit').then(([code]) => code as number | null);
  let said = ''; started.stdout.on('data', part => { said += part; });
  await Promise.race([once(started.stdout, 'data'), ended]); assert.match(said, /^answered, \d+ held\n$/);
  const late = new Promise<string>(resolve => { setTimeout(() => resolve('still runs'), 5000).unref(); });
  assert.equal(await Promise.race([ended, late]), 0); return Number(said.match(/\d+/)![0]);
}

// 10 bytes stay in the pipe, and 100 KB do not fit into it. A guard gets one short line.
for (const [caller, bytes] of [['report', 10], ['report', 100_000], ['exec', 10], ['exec', 100_000], ['guard', 0]] as const) {
  test(`a process ends although the program of a command that it cancelled lives on and never reads its input: ${caller}${bytes ? `, ${bytes} bytes` : ''}`, { timeout: 30_000 }, async t => {
    const dir = directory(t), file = join(dir, 'runs');
    // Detached, or the end of the process group would end it on Unix.
    const bin = nodeCommand(join(dir, 'command'), `process.stdout.write('{"ready":true}\\n');
require('node:child_process').spawn(process.execPath, ['-e', ${program(dir, `fs.writeFileSync(${JSON.stringify(file)}, '');`)}], { detached: true, windowsHide: true, stdio: 'inherit' });`);
    await endsAfter(t, caller, bin, file, String(bytes));
  });
}

for (const caller of ['report', 'exec', 'guard']) {
  test(`a process ends after it cancelled commands 0 to 600 ms after their start: ${caller}`, { timeout: 30_000 }, async t => {
    const dir = directory(t), pids = join(dir, 'pids'); mkdirSync(pids);
    // The program starts late, as behind a slow shim, on hosted Windows more than 200 ms after its command. What delays it shares the output, so that it counts as held when it is missed.
    // Unique filename suffix prevents Windows PID reuse from colliding with an earlier file.
    const bin = nodeCommand(join(dir, 'command'), `require('node:child_process').spawnSync(process.execPath, ['-e', 'setTimeout(() => {}, 50)'], { windowsHide: true, stdio: 'inherit' });
require('node:child_process').spawn(process.execPath, ['-e', ${program(dir, `fs.writeFileSync(${JSON.stringify(pids)} + '/' + process.pid + '-' + Math.random().toString(36).slice(2), '');`)}], { windowsHide: true, stdio: 'inherit' });`);
    const held = await endsAfter(t, caller, bin, pids, '10', 'started', 'started', '0', '5', '20', '50', '100', '200', '400', '600');
    const started = readdirSync(pids).map(name => Number(name.split('-')[0]));
    assert.ok(started.length >= 2, `expected at least 2 programs to have started before cancel, got ${started.length}`);
    // taskkill can miss a program that is just being started. Until it runs it is not among the started ones, but it holds the
    // output. exec closes the output itself, so there such a program is not counted.
    t.diagnostic(`10 cancelled commands (2 after start, 8 timed), programs that had started: ${started.length}, of these outlived the cancel: ${started.filter(alive).length}, output held: ${caller === 'exec' ? 'not seen' : held}`);
  });
}
