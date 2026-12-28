import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { mkdir, mkdtemp, readFile, rm, writeFile } from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import test from 'node:test';
import { githubRelease, runGh, Slow } from './github-release.mjs';

const tag = 'v0.1.1', tarball = 'vecnet-0.1.1.tgz';
const generated = "## What's Changed\n* a change";
const asset = (name, text = name) => ({ name, state: 'uploaded', digest: `sha256:${createHash('sha256').update(text).digest('hex')}` });
const complete = [asset('SHA256SUMS'), asset(tarball)];
const draftWith = (assets, body = 'my notes') => ({ tag_name: tag, draft: true, body, assets });
const publicWith = assets => ({ ...draftWith(assets), draft: false });

const cwd = await mkdtemp(path.join(os.tmpdir(), 'vecnet-github-release-'));
test.after(() => rm(cwd, { recursive: true, force: true }));
await mkdir(path.join(cwd, 'dist'));
for (const name of ['SHA256SUMS', tarball]) await writeFile(path.join(cwd, 'dist', name), name);

// GitHub in memory. fault.at counts the calls from 1: that call takes fault.ms, or it
// fails, before its effect, in the middle of it or after it. Before call number
// meanwhile.at somebody else changes the release.
function release({ state = 'pending', npmTag = 'latest', releases = [], newer = 0, fault = {}, meanwhile = {}, runDeadline } = {}) {
  const others = ['v0.1.0', 'v0.1.10', 'v0.1.1-rc.1', ...Array.from({ length: newer }, (_, i) => `v1.0.${i}`)];
  const github = [...others.map(name => ({ tag_name: name, draft: false, body: '', assets: [] })), ...releases].map((item, id) => ({ id, ...structuredClone(item) }));
  const calls = [], out = { log: '', summary: '' };
  const start = 1_000_000;
  let clock = start;
  const value = (args, flag) => args[args.indexOf(flag) + 1];
  const gh = (args, ms) => {
    calls.push(args);
    assert.ok(ms > 0, 'a command without time must not start');
    if (calls.length === meanwhile.at) meanwhile.change(github.find(item => item.tag_name === tag), github);
    const faulty = calls.length === fault.at;
    const takes = faulty && fault.ms ? fault.ms : 300;
    const error = takes > ms ? new Slow('gh took too long') : faulty && !fault.ms ? new Error('HTTP 502') : undefined;
    const effects = effectsOf(args);
    const stop = error ? { before: 0, middle: Math.ceil(effects.length / 2), after: effects.length }[fault.when ?? 'before'] : effects.length;
    let result = '';
    for (const effect of effects.slice(0, stop)) result = effect() ?? result;
    clock += Math.min(takes, ms);
    if (error) throw error;
    return result;
  };
  const effectsOf = args => {
    const [command, action, name] = args;
    const page = command === 'api' && /^repos\/\{owner\}\/\{repo\}\/releases\?per_page=100&page=(\d+)$/.exec(action)?.[1];
    if (page) return [() => JSON.stringify(github.slice((page - 1) * 100, page * 100))];
    if (command === 'api') {
      assert.deepEqual(args, ['api', '--method', 'POST', 'repos/{owner}/{repo}/releases/generate-notes', '-f', `tag_name=${tag}`]);
      return [() => JSON.stringify({ name: tag, body: generated })];
    }
    assert.equal(command, 'release');
    assert.equal(name, tag);
    const target = () => github.find(item => item.tag_name === tag);
    const put = file => {
      const base = path.basename(file);
      assert.equal(file, `dist/${base}`);
      return [
        () => { assert.ok(args.includes('--clobber') || !target().assets.some(item => item.name === base)); target().assets = target().assets.filter(item => item.name !== base); },
        () => { target().assets.push({ name: base, state: 'starter', digest: null }); },
        () => { target().assets = [...target().assets.filter(item => item.name !== base), asset(base)]; },
      ];
    };
    const files = args.filter(arg => arg.startsWith('dist/'));
    const url = () => `https://github.example/releases/${tag}\n`;
    if (action === 'create') {
      assert.ok(args.includes('--draft') && args.includes('--verify-tag') && value(args, '--title') === tag);
      return [() => { github.push({ tag_name: tag, draft: true, prerelease: args.includes('--prerelease'), body: value(args, '--notes'), assets: [] }); }, ...files.flatMap(put), url];
    }
    if (action === 'upload') { assert.ok(files.length); return files.flatMap(put); }
    assert.equal(action, 'edit');
    return [() => {
      target().body = value(args, '--notes');
      if (args.includes('--draft')) target().draft = true;
      if (args.includes('--draft=false')) target().draft = false;
      return url();
    }];
  };
  let error;
  try {
    githubRelease({ tag, tarball, npmTag, state, repo: 'owner/repo', run: '77', runDeadline: runDeadline && start + runDeadline }, {
      cwd, gh, now: () => clock, log: text => { out.log += `${text}\n`; }, summary: text => { out.summary += text; },
    });
  } catch (caught) { error = caught; }
  return { error, calls, ...out, ms: clock - start, releases: github.filter(item => item.tag_name === tag).map(({ id, ...item }) => item) };
}

const has = (item, name) => item.assets.some(found => found.name === name && found.state === 'uploaded' && found.digest === asset(name).digest);
const names = calls => calls.map(args => args[0] === 'api' ? args.at(-1).split('/').at(-1) : args[1]);

test('pending npm upload creates a clearly described draft with tested assets', () => {
  const { error, releases: [item], calls, log, summary } = release();
  assert.ifError(error);
  assert.match(log, /^https:\/\/github\.example\/releases\/v0\.1\.1$/m);
  assert.deepEqual(names(calls), ['releases?per_page=100&page=1', `tag_name=${tag}`, 'create', 'upload', 'edit']);
  assert.ok(item.draft && has(item, tarball) && has(item, 'SHA256SUMS'));
  assert.match(item.body, /not yet verified visible/);
  assert.match(item.body, /Do not republish/);
  assert.doesNotMatch(item.body, /not finished/);
  assert.ok(item.body.endsWith(generated));
  assert.equal(summary, '');
});

test('verified npm upload publishes the release only after its package is there', () => {
  for (const npmTag of ['latest', 'next']) {
    const { error, releases, calls } = release({ state: 'verified', npmTag });
    assert.ifError(error);
    assert.equal(releases.length, 1);
    assert.deepEqual({ ...releases[0], assets: names(calls) }, { tag_name: tag, draft: false, prerelease: npmTag === 'next', body: generated,
      assets: ['releases?per_page=100&page=1', `tag_name=${tag}`, 'create', 'upload', 'edit'] });
    assert.ok(has(releases[0], tarball) && has(releases[0], 'SHA256SUMS'));
  }
});

// The run of v0.3.1 ended red here although npm had accepted the package.
test('an upload that takes too long leaves a draft that says so, and a warning', () => {
  for (const state of ['pending', 'verified']) for (const releases of [[], [draftWith([])]]) {
    const { error, releases: [item], calls, log, summary, ms } = release({ state, releases, fault: { at: releases.length ? 3 : 4, ms: 60_000, when: 'middle' } });
    assert.ifError(error);
    assert.equal(calls.at(-1)[1], 'upload');
    assert.ok(item.draft && !has(item, tarball));
    assert.match(item.body, /^This draft is not finished, and vecnet-0\.1\.1\.tgz may be missing here\. .*do not republish/);
    assert.ok(item.body.endsWith(releases.length ? 'my notes' : generated));
    assert.match(log, /^::warning /m);
    assert.match(summary, /gh run download 77 --repo owner\/repo --name npm-release --dir dist\ngh release upload v0\.1\.1 dist\/SHA256SUMS dist\/vecnet-0\.1\.1\.tgz --clobber --repo owner\/repo\n/);
    assert.equal(ms, 12_000);
  }
});

test('whatever call fails or hangs, no release is public without its package and no draft hides that it is unfinished', () => {
  let cases = 0;
  const starter = { name: tarball, state: 'starter', digest: null };
  const before = { none: [], empty: [draftWith([])], half: [draftWith([asset('SHA256SUMS'), starter])], full: [draftWith(complete)],
    other: [draftWith([asset('SHA256SUMS', 'x'), asset(tarball, 'x')])], public: [publicWith(complete)],
    publicOther: [publicWith([asset('SHA256SUMS'), asset(tarball, 'x')])], publicEmpty: [publicWith([])], two: [draftWith([]), draftWith(complete)] };
  for (const state of ['pending', 'verified']) for (const [kind, releases] of Object.entries(before)) for (const runDeadline of [undefined, 9_000]) {
    for (let at = 1; at <= 6; at++) for (const when of ['before', 'middle', 'after']) for (const ms of [undefined, 4_000, 60_000]) {
      const result = release({ state, releases, runDeadline, fault: { at, when, ms } });
      const message = JSON.stringify({ state, kind, runDeadline, at, when, ms, error: result.error?.message, calls: names(result.calls), releases: result.releases });
      cases++;
      assert.ok(result.ms <= (runDeadline ? runDeadline - 4_500 : 12_000), message);
      if (kind.startsWith('public') || kind === 'two') {
        assert.deepEqual(result.releases, releases, message);
        assert.ok(names(result.calls).length === 1, message);
        continue;
      }
      assert.ok(result.releases.length <= 1, message);
      const [item] = result.releases;
      if (!item) { assert.ok(result.error, message); continue; }
      if (!item.draft) assert.ok(kind === 'none' && state === 'verified' && has(item, tarball) && has(item, 'SHA256SUMS'), message);
      if (kind !== 'none' && result.calls.length === 1) { assert.deepEqual(result.releases, releases, message); continue; }
      if (!has(item, tarball) && (!result.error || names(result.calls).includes('upload'))) assert.match(item.body, /^This draft is not finished/, message);
      if (!result.error && !result.summary) assert.ok(has(item, tarball) && has(item, 'SHA256SUMS') && !/not finished/.test(item.body), message);
      if (result.summary) assert.ok(!result.error && /^::warning /m.test(result.log), message);
      if (ms === undefined && result.calls.length >= at) assert.match(result.error?.message ?? '', /HTTP 502/, message);
      assert.ok(item.body.endsWith(kind === 'none' ? generated : 'my notes'), message);
    }
  }
  assert.equal(cases, 2 * 9 * 2 * 6 * 3 * 3);
});

test('an existing draft gets what it lacks, and finalizing it is left to the controller', () => {
  for (const state of ['pending', 'verified']) for (const [assets, uploaded] of [
    [complete, []], [[], ['dist/SHA256SUMS', `dist/${tarball}`]], [[asset('SHA256SUMS'), asset(tarball, 'other')], [`dist/${tarball}`]],
    [[asset('SHA256SUMS'), { ...asset(tarball), state: 'starter' }], [`dist/${tarball}`]],
  ]) {
    const first = release({ state, releases: [draftWith(assets)] });
    // A second run finds the draft as the first one left it, or as a slow one did.
    for (const { error, calls, releases: [item], summary } of [first, release({ state, releases: first.releases }),
      release({ state, releases: release({ state, releases: [draftWith(assets)], fault: { at: 3, ms: 60_000 } }).releases }),
      release({ state, releases: [draftWith(assets)], newer: 250 })]) {
      assert.ifError(error);
      assert.equal(summary, '');
      assert.ok(item.draft && has(item, tarball) && has(item, 'SHA256SUMS'));
      assert.ok(!calls.some(args => args[1] === 'create'));
      if (state === 'verified') assert.equal(item.body, 'my notes');
      else assert.match(item.body, /^npm accepted the upload for v0\.1\.1, [^\n]*\n\nmy notes$/);
    }
    assert.deepEqual(first.calls.filter(args => args[1] === 'upload').flatMap(args => args.filter(arg => arg.startsWith('dist/'))), uploaded);
  }
});

test('an existing draft is edited only when its notes have to change', () => {
  for (const state of ['pending', 'verified']) for (const body of ['my notes', '', null]) {
    const { releases } = release({ state, releases: [draftWith([], body)] });
    assert.deepEqual(names(release({ state, releases }).calls), ['releases?per_page=100&page=1']);
    // A slow run left it with its mark: a slow upload ends the next run in the same way.
    const slow = release({ state, releases: [draftWith([], body)], fault: { at: 3, ms: 60_000 } });
    const { error, calls, summary, releases: [item] } = release({ state, releases: slow.releases, fault: { at: 2, ms: 60_000 } });
    assert.ifError(error);
    assert.deepEqual(names(calls), ['releases?per_page=100&page=1', 'upload']);
    assert.match(summary, /gh release upload/);
    assert.deepEqual(item, slow.releases[0]);
  }
});

test('a release that moves to the next page while the list is read is still one release', () => {
  const { error, calls, releases } = release({ state: 'verified', releases: [publicWith(complete)], newer: 96,
    meanwhile: { at: 2, change: (_, github) => { github.unshift({ id: 'new', tag_name: 'v9.0.0', draft: false, body: '', assets: [] }); } } });
  assert.ifError(error);
  assert.equal(calls.length, 2);
  assert.deepEqual(releases, [publicWith(complete)]);
});

test('a public release is never changed', () => {
  for (const [state, assets, want] of [
    ['pending', complete, /already public; controller review required/], ['verified', complete, undefined],
    ['verified', [asset('SHA256SUMS')], /public without the tested dist\/vecnet-0\.1\.1\.tgz; controller review required/],
    ['verified', [asset('SHA256SUMS'), asset(tarball, 'other')], /controller review required/],
  ]) {
    for (const newer of [0, 96, 97, 250]) { // 3 others are always there
      const { error, calls, log, releases } = release({ state, releases: [publicWith(assets)], newer });
      if (want) assert.match(error?.message ?? '', want);
      else { assert.ifError(error); assert.match(log, /is public and has the tested files/); }
      assert.equal(calls.length, Math.floor((newer + 4) / 100) + 1);
      assert.deepEqual(releases, [publicWith(assets)]);
    }
  }
  for (const body of [null, 'my notes\n']) assert.equal(release({ state: 'verified', releases: [{ ...publicWith(complete), body }] }).calls.length, 1);
});

test('a draft that somebody publishes during the step stays public', () => {
  for (const state of ['pending', 'verified']) for (const at of [2, 3, 4]) {
    const { error, releases: [item] } = release({ state, releases: [draftWith([])], meanwhile: { at, change: found => { found.draft = false; } } });
    assert.ifError(error);
    assert.equal(item.draft, false);
  }
});

test('a draft that cannot be marked as unfinished in time fails the step', () => {
  const { error, releases, summary } = release({ state: 'verified', releases: [draftWith([])], fault: { at: 2, ms: 60_000 } });
  assert.match(error?.message ?? '', /took too long/);
  assert.deepEqual(releases, [draftWith([])]);
  assert.equal(summary, '');
});

test('several releases of one tag are left to the controller', () => {
  const { error, calls } = release({ state: 'verified', releases: [draftWith(complete), publicWith(complete)] });
  assert.match(error?.message ?? '', /There are 2 GitHub Releases for v0\.1\.1/);
  assert.equal(calls.length, 1);
});

test('missing or unknown npm state fails before touching GitHub', () => {
  for (const state of ['', 'success']) {
    const { error, calls } = release({ state });
    assert.match(error?.message ?? '', /Expected explicit pending or verified/);
    assert.deepEqual(calls, []);
  }
});

test('the real command: a hanging gh is ended, a failing one is an error, whatever its code', { skip: process.platform !== 'linux' && 'the stand-in is a shell script' }, async t => {
  const bin = await mkdtemp(path.join(os.tmpdir(), 'vecnet-github-release-'));
  t.after(() => rm(bin, { recursive: true, force: true }));
  // Ignores SIGTERM. "exec" keeps it one process, as gh is.
  await writeFile(path.join(bin, 'gh'), `#!/bin/bash
printf '%s ' "$@" >> "$CALLS"; echo >> "$CALLS"
case "$MODE $1 $2" in
  "code api hang") trap '' TERM; exec sleep 60 ;;
  "code api "*) exit "$2" ;;
  *" api repos/{owner}/{repo}/releases?per_page=100&page=1") echo '[]' ;;
  *" api --method") echo '{"body":"generated"}' ;;
  "late release upload") exec sleep 60 ;;
esac
`, { mode: 0o755 });
  const calls = path.join(bin, 'calls');
  const env = { ...process.env, PATH: `${bin}${path.delimiter}${process.env.PATH}`, CALLS: calls, MODE: 'code' };
  const old = { ...process.env };
  t.after(() => { process.env = old; });
  process.env = env;
  const started = performance.now();
  assert.throws(() => runGh(['api', 'hang'], 700), Slow);
  assert.ok(performance.now() - started < 30_000);
  for (const code of [1, 124, 137]) assert.throws(() => runGh(['api', String(code)], 30_000), error => !(error instanceof Slow) && error.message.includes(`exit code ${code}`));

  const script = fileURLToPath(new URL('./github-release.mjs', import.meta.url));
  const run = (mode, extra) => spawnSync(process.execPath, [script], { cwd, encoding: 'utf8', timeout: 50_000,
    env: { ...env, MODE: mode, TAG: tag, TARBALL: tarball, NPM_TAG: 'latest', NPM_STATE: 'verified', GH_REPO: 'owner/repo', GITHUB_RUN_ID: '77', GITHUB_STEP_SUMMARY: path.join(bin, 'summary'), ...extra } });
  await writeFile(calls, '');
  let result = run('fast');
  assert.equal(result.status, 0, result.stderr);
  assert.match(await readFile(calls, 'utf8'), /release create v0\.1\.1 dist\/SHA256SUMS .*\nrelease upload v0\.1\.1 dist\/vecnet-0\.1\.1\.tgz --clobber \nrelease edit v0\.1\.1 --draft=false --notes generated \n$/s);
  await writeFile(calls, '');
  result = run('late', { CI_RUN_DEADLINE: String(Date.now() + 10_500) }); // 6 s for GitHub
  assert.equal(result.status, 0, result.stderr);
  assert.match(result.stdout, /^::warning title=GitHub Release v0\.1\.1 is not finished::gh release upload took too long\./m);
  assert.match(await readFile(path.join(bin, 'summary'), 'utf8'), /is not finished[^]*gh run download 77 --repo owner\/repo /);
  await writeFile(calls, '');
  result = run('fast', { CI_RUN_DEADLINE: String(Date.now()) });
  assert.equal(result.status, 1);
  assert.match(result.stderr, /no time is left for GitHub/);
  // The 12 s count from the start of the process, however long Node took to start.
  result = run('fast', { NODE_OPTIONS: '--import=data:text/javascript,process.uptime=()=>12.5' });
  assert.equal(result.status, 1);
  assert.match(result.stderr, /no time is left for GitHub/);
  result = run('fast', { NPM_STATE: '' });
  assert.equal(result.status, 1);
  assert.equal(await readFile(calls, 'utf8'), '');
});
