import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdtemp, mkdir, writeFile, rm, access } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { spawn, spawnSync } from 'node:child_process';
import { once } from 'node:events';

const clean = fileURLToPath(new URL('./clean.sh', import.meta.url));
const exists = path => access(path).then(() => true, () => false);

// The real script against directories that play the build boxes. The fake ssh
// runs the remote removal locally, or refuses it as if a process were live.
async function fixture(t) {
  const root = await mkdtemp(join(tmpdir(), 'bb-clean-'));
  t.after(() => rm(root, { recursive: true, force: true }));
  const locks = join(root, 'runtime/vecnet-bb');
  for (const path of ['bin', 'runtime/vecnet-bb', 'home']) await mkdir(join(root, path), { recursive: true });
  await writeFile(join(root, 'bin/ssh'), `#!${process.execPath}
const fs = require('node:fs');
const host = process.argv.at(-2), cmd = process.argv.at(-1);
if ((process.env.DOWN || '').split(' ').includes(host)) process.exit(255);
if (cmd === 'printf %s "$HOME"') { process.stdout.write('/home/' + host); process.exit(0); }
if (process.env.LIVE === host) { console.error('bb: ' + host + ': lane has a live process'); process.exit(1); }
const lane = cmd.match(/rm -rf -- '\\/home\\/([^']*)'/)[1];
fs.rmSync(process.env.HOMES + '/' + lane, { recursive: true, force: true });
`, { mode: 0o700 });
  const lane = (host, name) => join(root, 'home', host, 'bb-src/vecnet4', name);
  for (const host of ['box-a', 'box-b']) for (const name of ['hook', 'pi-hook']) await mkdir(lane(host, name), { recursive: true });
  const lockFile = (host, name) => join(locks, `${host}-${name}.lock`);
  const taken = (host, name) => spawnSync('flock', ['-n', lockFile(host, name), 'true']).status !== 0;
  const hold = async (host, name) => {
    const holder = spawn('bash', ['-c', 'exec 9>"$1"; flock 9; echo held; exec sleep 60', 'hold', lockFile(host, name)], { stdio: ['ignore', 'pipe', 'inherit'] });
    t.after(() => { holder.kill(); });
    await once(holder.stdout, 'data');
  };
  const run = (name, extra = {}) => spawnSync('bash', [clean, name], { encoding: 'utf8', env: { ...process.env,
    PATH: `${join(root, 'bin')}:${process.env.PATH}`, XDG_RUNTIME_DIR: join(root, 'runtime'),
    HOMES: join(root, 'home'), BB_HOST: '', BB_HOSTS: 'box-a box-b', ...extra } });
  return { lane, taken, hold, run };
}

test('cleaning a lane leaves the lock of a lane whose name ends the same', async t => {
  const { lane, taken, hold, run } = await fixture(t);
  await hold('box-a', 'pi-hook');
  const result = run('hook');
  assert.equal(result.status, 0, result.stderr);
  assert.equal(await exists(lane('box-a', 'hook')), false);
  assert.equal(await exists(lane('box-a', 'pi-hook')), true);
  assert.ok(taken('box-a', 'pi-hook'), 'a second run could start in the lane that is in use');
});

test('a lane that a local run holds is refused and the other boxes are still cleaned', async t => {
  const { lane, taken, hold, run } = await fixture(t);
  await hold('box-a', 'hook');
  const result = run('hook');
  assert.equal(result.status, 1, result.stderr);
  assert.match(result.stderr, /box-a: lane hook is in use by a local run; not removing/);
  assert.equal(await exists(lane('box-a', 'hook')), true);
  assert.ok(taken('box-a', 'hook'));
  assert.equal(await exists(lane('box-b', 'hook')), false);
});

test('a live process on one box does not keep the next box from being cleaned', async t => {
  const { lane, run } = await fixture(t);
  const result = run('hook', { LIVE: 'box-a' });
  assert.equal(result.status, 1, result.stderr);
  assert.equal(await exists(lane('box-a', 'hook')), true);
  assert.equal(await exists(lane('box-b', 'hook')), false);
});

test('an unreachable box and a box outside BB_HOST keep their locks', async t => {
  const { taken, hold, run } = await fixture(t);
  await hold('box-a', 'hook');
  assert.equal(run('hook', { DOWN: 'box-a' }).status, 0);
  assert.ok(taken('box-a', 'hook'));
  assert.equal(run('hook', { BB_HOST: 'box-b' }).status, 0);
  assert.ok(taken('box-a', 'hook'));
});
