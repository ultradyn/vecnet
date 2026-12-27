import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import test from 'node:test';

const script = fileURLToPath(new URL('./github-release.sh', import.meta.url));
const linux = { skip: process.platform !== 'linux' && 'GitHub Release shell runs on Linux' };

async function release(t, { state = 'pending', exists = false, draft = true, npmTag = 'latest', upload = '' } = {}) {
  const cwd = await mkdtemp(path.join(os.tmpdir(), 'vecnet-github-release-'));
  t.after(() => rm(cwd, { recursive: true, force: true }));
  const bin = path.join(cwd, 'bin');
  await mkdir(bin);
  await writeFile(path.join(bin, 'gh'), `#!/usr/bin/env node
const fs = require('node:fs');
const args = process.argv.slice(2);
fs.appendFileSync(process.env.CALLS, JSON.stringify(args) + '\\n');
if (args[1] === 'view') {
  if (process.env.EXISTS !== 'true') process.exit(1);
  console.log(process.env.DRAFT);
}
if (args[1] === 'upload' && args.some(arg => arg.endsWith('.tgz'))) {
  if (process.env.UPLOAD === 'slow') setTimeout(() => {}, 60_000);
  if (process.env.UPLOAD === 'refused') { console.error('HTTP 500'); process.exit(1); }
}
`, { mode: 0o755 });
  const summary = path.join(cwd, 'summary');
  const result = spawnSync('bash', [script], {
    cwd, encoding: 'utf8', timeout: 20_000,
    env: { ...process.env, HOME: cwd, XDG_CONFIG_HOME: cwd, XDG_CACHE_HOME: cwd, XDG_DATA_HOME: cwd,
      XDG_STATE_HOME: cwd, XDG_RUNTIME_DIR: cwd, PATH: `${bin}${path.delimiter}${process.env.PATH}`,
      TAG: 'v0.1.1', TARBALL: 'vecnet-0.1.1.tgz', NPM_TAG: npmTag, NPM_STATE: state,
      EXISTS: String(exists), DRAFT: String(draft), CALLS: path.join(cwd, 'calls'),
      UPLOAD: upload, GITHUB_STEP_SUMMARY: summary, ...(upload === 'slow' && { GITHUB_RELEASE_SECONDS: '2' }) },
  });
  let calls = [];
  try { calls = (await readFile(path.join(cwd, 'calls'), 'utf8')).trim().split('\n').map(JSON.parse); }
  catch (error) { if (error.code !== 'ENOENT') throw error; }
  return { result, calls, summary: await readFile(summary, 'utf8').catch(() => '') };
}

const uploads = calls => calls.filter(args => args[1] === 'upload').flatMap(args => args.filter(arg => arg.startsWith('dist/')));
const notesOf = args => args[args.indexOf('--notes') + 1];

test('pending npm upload creates a clearly described draft with tested assets', linux, async t => {
  const { result, calls, summary } = await release(t);
  assert.equal(result.status, 0, result.stderr);
  const create = calls.find(args => args[1] === 'create');
  assert.ok(create?.includes('--draft'), 'pending npm upload must create a draft');
  assert.ok(create.includes('dist/SHA256SUMS'));
  assert.deepEqual(uploads(calls), ['dist/vecnet-0.1.1.tgz']);
  assert.match(notesOf(create), /not yet verified visible/i);
  assert.match(notesOf(create), /do not (?:reupload|republish)/i);
  assert.ok(!calls.some(args => args[1] === 'edit'), 'the draft stays a draft');
  assert.equal(summary, '');
});

test('verified npm upload publishes the release only after its package is there', linux, async t => {
  for (const npmTag of ['latest', 'next']) {
    const { result, calls } = await release(t, { state: 'verified', npmTag });
    assert.equal(result.status, 0, result.stderr);
    assert.deepEqual(calls.map(args => args[1]), ['view', 'create', 'upload', 'edit']);
    const [, create, , edit] = calls;
    for (const flag of ['--draft', '--generate-notes', '--verify-tag']) assert.ok(create.includes(flag), flag);
    assert.equal(create.includes('--prerelease'), npmTag === 'next');
    assert.ok(edit.includes('--draft=false') && !edit.includes('--notes'));
  }
});

// The run of v0.3.1 ended red here although npm had accepted the package.
test('an upload that takes too long leaves a draft that says what is missing', linux, async t => {
  for (const [state, exists] of [['pending', false], ['pending', true], ['verified', false], ['verified', true]]) {
    const { result, calls, summary } = await release(t, { state, exists, upload: 'slow' });
    assert.equal(result.status, 0, result.stderr);
    assert.ok(!calls.some(args => args.includes('--draft=false')), 'a release without its package is not published');
    const notes = notesOf(calls.findLast(args => args[1] === 'edit'));
    assert.match(notes, /vecnet-0\.1\.1\.tgz is missing here/);
    assert.match(notes, /do not republish/i);
    assert.equal(/not yet verified visible/i.test(notes), state === 'pending');
    assert.match(summary, /vecnet-0\.1\.1\.tgz is missing here/);
    assert.match(summary, /gh release upload v0\.1\.1 dist\/vecnet-0\.1\.1\.tgz --clobber/);
    assert.match(result.stdout, /^::warning /m);
  }
});

test('a public release that lost its package to a slow upload fails the step', linux, async t => {
  const { result, calls } = await release(t, { state: 'verified', exists: true, draft: false, upload: 'slow' });
  assert.equal(result.status, 1);
  assert.match(result.stderr, /is public but its package .* is missing/);
  assert.ok(!calls.some(args => args[1] === 'edit'));
});

test('an upload that GitHub refuses fails the step and publishes nothing', linux, async t => {
  for (const state of ['pending', 'verified']) {
    const { result, calls } = await release(t, { state, upload: 'refused' });
    assert.equal(result.status, 1);
    assert.match(result.stderr, /HTTP 500/);
    assert.ok(!calls.some(args => args[1] === 'edit'));
  }
});

test('pending recovery keeps an existing draft explicit and refreshes assets', linux, async t => {
  const { result, calls } = await release(t, { exists: true });
  assert.equal(result.status, 0, result.stderr);
  assert.ok(calls.filter(args => args[1] === 'upload').every(args => args.includes('--clobber')));
  assert.deepEqual(uploads(calls), ['dist/SHA256SUMS', 'dist/vecnet-0.1.1.tgz']);
  const edit = calls.find(args => args[1] === 'edit');
  assert.ok(edit?.includes('--draft'));
  assert.match(edit[edit.indexOf('--notes') + 1], /not yet verified visible/i);
});

test('verified recovery leaves finalizing an existing draft to the controller', linux, async t => {
  for (const draft of [true, false]) {
    const { result, calls } = await release(t, { state: 'verified', exists: true, draft });
    assert.equal(result.status, 0, result.stderr);
    assert.ok(calls.some(args => args[1] === 'upload'));
    assert.ok(!calls.some(args => args[1] === 'create' || args[1] === 'edit'));
  }
});

test('pending state cannot overwrite an existing public release', linux, async t => {
  const { result, calls } = await release(t, { exists: true, draft: false });
  assert.notEqual(result.status, 0);
  assert.ok(calls.every(args => args[1] === 'view'));
});

test('missing or unknown npm state fails before touching GitHub', linux, async t => {
  for (const state of ['', 'success']) {
    const { result, calls } = await release(t, { state });
    assert.notEqual(result.status, 0);
    assert.deepEqual(calls, []);
  }
});
