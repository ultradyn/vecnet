import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdtemp, mkdir, readFile, writeFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { spawnSync } from 'node:child_process';

const wrapper = fileURLToPath(new URL('./run.sh', import.meta.url));

// The real wrapper against a directory that plays the build box: the command
// rewrites golden.txt there. No host is contacted.
async function fixture(t) {
  const root = await mkdtemp(join(tmpdir(), 'bb-pull-back-'));
  t.after(() => rm(root, { recursive: true, force: true }));
  const lane = join(root, 'remote/bb-src/vecnet4/fixture');
  for (const path of ['bin', 'runtime', 'tree']) await mkdir(join(root, path));
  await mkdir(join(lane, 'src'), { recursive: true });
  await writeFile(join(root, 'tree/go.mod'), 'module github.com/XertroV/vecnet\n');
  await writeFile(join(root, 'tree/golden.txt'), 'old\n');
  await writeFile(join(root, 'bin/ssh'), `#!${process.execPath}
const fs = require('node:fs');
const lane = process.env.LANE_FIXTURE, cmd = process.argv.at(-1);
if (cmd === 'printf %s "$HOME"') process.stdout.write(process.env.REMOTE_FIXTURE);
if (cmd.includes('/remote.sh')) {
  fs.writeFileSync(lane + '/src/golden.txt', 'new\\n');
  if (process.env.NO_LIST !== '1') fs.writeFileSync(lane + '/changed.list', 'golden.txt\\0');
  process.exit(Number(process.env.REMOTE_STATUS || 0));
}
if (cmd.startsWith('cat ')) {
  if (process.env.LIST_FAIL === '1') { process.stdout.write('gold'); process.exit(255); }
  try { process.stdout.write(fs.readFileSync(lane + '/changed.list')); } catch { process.exit(1); }
}
`, { mode: 0o700 });
  await writeFile(join(root, 'bin/rsync'), `#!${process.execPath}
const [source, destination] = process.argv.slice(-2);
if (!process.argv.includes('--files-from=-')) process.exit(0);
if (process.env.PULL_FAIL === '1') process.exit(12);
process.exit(require('node:child_process').spawnSync('/usr/bin/rsync',
  ['-rlt', '--checksum', '--from0', '--files-from=-', source.slice('fixture-host:'.length), destination], { stdio: 'inherit' }).status);
`, { mode: 0o700 });
  const env = { ...process.env, PATH: `${join(root, 'bin')}:${process.env.PATH}`,
    BB_ROOT: join(root, 'tree'), BB_LANE: 'fixture', BB_HOST: 'fixture-host', BB_JOBS: '2', BB_PULLBACK: '1',
    XDG_RUNTIME_DIR: join(root, 'runtime'), REMOTE_FIXTURE: join(root, 'remote'), LANE_FIXTURE: lane };
  delete env.SHOTS_DIR;
  return {
    lane,
    run: (extra = {}) => spawnSync('bash', [wrapper, 'true'], { cwd: root, encoding: 'utf8', env: { ...env, ...extra } }),
    golden: () => readFile(join(root, 'tree/golden.txt'), 'utf8'),
  };
}

test('files the command wrote come back with its status', async t => {
  const { run, golden } = await fixture(t);
  const result = run();
  assert.equal(result.status, 0, result.stderr);
  assert.match(result.stderr, /pulled back 1 file/);
  assert.equal(await golden(), 'new\n');
});

test('a failed copy back is not a success', async t => {
  const { run, golden, lane } = await fixture(t);
  const result = run({ PULL_FAIL: '1' });
  assert.equal(result.status, 74, result.stderr);
  assert.ok(result.stderr.includes(`pull-back failed; the files are still in fixture-host:${lane}/src`), result.stderr);
  assert.equal(await golden(), 'old\n');
});

test('an unread list of written files is not a success', async t => {
  const { run, golden } = await fixture(t);
  const result = run({ LIST_FAIL: '1' });
  assert.equal(result.status, 74, result.stderr);
  assert.match(result.stderr, /could not read the list of files the command wrote; nothing pulled back/);
  assert.equal(await golden(), 'old\n');
});

test('the status of a failed command wins over a failed pull-back', async t => {
  for (const extra of [{ PULL_FAIL: '1' }, { LIST_FAIL: '1' }, { NO_LIST: '1' }]) {
    const { run } = await fixture(t);
    const result = run({ REMOTE_STATUS: '3', ...extra });
    assert.equal(result.status, 3, result.stderr);
  }
});
