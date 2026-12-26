import { test } from 'node:test';
import type { TestContext } from 'node:test';
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import { existsSync, mkdtempSync, readFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { nodeCommand, removeTree } from './fixtures/platform.ts';

const alive = (pid: number) => { try { process.kill(pid, 0); return true; } catch { return false; } };
/** A command whose program never reads its input, writes its process id into `file`, and runs for 30 seconds. */
function lab(t: TestContext) {
  const dir = mkdtempSync(join(tmpdir(), 'vn-cancel-')), file = join(dir, 'pid'), pid = () => existsSync(file) ? Number(readFileSync(file, 'utf8')) : 0;
  t.after(async () => { if (pid() && alive(pid())) process.kill(pid(), 'SIGKILL'); await removeTree(dir); });
  // Detached, or the end of the process group would end it on Unix.
  const program = `const fs = require('node:fs'); fs.writeFileSync(${JSON.stringify(file + '.new')}, String(process.pid)); fs.renameSync(${JSON.stringify(file + '.new')}, ${JSON.stringify(file)}); setTimeout(() => {}, 30000);`;
  const bin = nodeCommand(join(dir, 'command'), `process.stdout.write('{"ready":true}\\n');
require('node:child_process').spawn(process.execPath, ['-e', ${JSON.stringify(program)}], { detached: true, windowsHide: true, stdio: 'inherit' });`);
  return { dir, file, bin, pid };
}

// 10 bytes stay in the pipe, and 100 KB do not fit into it. A guard gets one short line.
for (const [caller, bytes] of [['report', 10], ['report', 100_000], ['exec', 10], ['exec', 100_000], ['guard', 0]] as const) {
  test(`a process ends although the program of a command that it cancelled lives on and never reads its input: ${caller}${bytes ? `, ${bytes} bytes` : ''}`, { timeout: 30_000 }, async t => {
    const l = lab(t), started = spawn(process.execPath, ['--disable-warning=ExperimentalWarning', join(import.meta.dirname, 'fixtures', 'cancelling-process.ts'), caller, l.bin, l.file, String(bytes)],
      { windowsHide: true, stdio: ['ignore', 'pipe', 'inherit'] });
    t.after(() => { started.kill('SIGKILL'); });
    const ended = once(started, 'exit').then(([code]) => code as number | null);
    let said = ''; started.stdout.on('data', part => { said += part; });
    await Promise.race([once(started.stdout, 'data'), ended]); assert.equal(said, 'answered\n');
    const late = new Promise<string>(resolve => { setTimeout(() => resolve('still runs'), 5000).unref(); });
    assert.equal(await Promise.race([ended, late]), 0);
  });
}
