import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { readdirSync, readFileSync } from 'node:fs';
import test from 'node:test';
import { fileURLToPath } from 'node:url';

const root = fileURLToPath(new URL('../../', import.meta.url));
const workflows = new Map(readdirSync(root + '.github/workflows').filter(name => /\.ya?ml$/.test(name))
  .map(name => [name, readFileSync(root + '.github/workflows/' + name, 'utf8').replace(/^\s*#.*\n/gm, '')]));

// Test files under scripts/ that no workflow runs. Each needs its reason here.
const exceptions = {
  'scripts/bb/remote.test.sh': 'reads the limits of a real systemd user scope, and a hosted runner promises no user manager',
  'scripts/ci/_owned-windows/main_windows_test.go': 'builds only on Windows, and the extended checks run on Linux',
};
const isTest = file => /(?:\.(?:test|spec)\.\w+|\.Tests\.ps1|_test\.(?:go|py)|[-_](?:test|spec)\.(?:sh|[cm]?[jt]s)|(?:^|\/)test_[^/]+\.py|(?:^|\/)test[-_][^/]+\.(?:sh|[cm]?[jt]s))$/.test(file);

/** The words of every command a workflow runs, so that a path in a comment, a
 * step name or a paths filter does not count. */
function commandWords(text) {
  const lines = text.split('\n'), words = new Set();
  for (let i = 0; i < lines.length; i++) {
    const run = lines[i].match(/^( *)(?:- )?run: (.*)$/);
    if (!run) continue;
    const command = [run[2]];
    if (/^[|>][+-]?$/.test(run[2])) while (i + 1 < lines.length && (!lines[i + 1].trim() || lines[i + 1].search(/\S/) > run[1].length)) command.push(lines[++i]);
    for (const word of command.join(' ').split(/\s+/)) words.add(word);
  }
  return words;
}
function missing(files, texts, allowed) {
  const run = new Set(texts.flatMap(text => [...commandWords(text)]));
  return {
    unrun: files.filter(file => isTest(file) && !run.has(file) && !Object.hasOwn(allowed, file)),
    stale: Object.keys(allowed).filter(file => !files.includes(file) || run.has(file)),
  };
}

test('every test file under scripts/ is run by a workflow or excepted with a reason', () => {
  const files = execFileSync('git', ['ls-files', '--cached', '--others', '--exclude-standard', '-z', 'scripts'], { cwd: root, encoding: 'utf8' }).split('\0').filter(Boolean);
  assert.ok(files.filter(isTest).length > 50, 'the whole scripts/ directory must be checked out');
  const { unrun, stale } = missing(files, [...workflows.values()], exceptions);
  assert.deepEqual(unrun, [], 'add these to .github/workflows/extended-checks.yml, or to the exceptions in this file with a reason');
  assert.deepEqual(stale, [], 'these exceptions are gone or run after all; remove them');
  for (const [file, reason] of Object.entries(exceptions)) assert.ok(reason.length > 20, `${file} needs a reason`);
});

test('only a command counts as running a test file', () => {
  const files = ['scripts/a.test.mjs', 'scripts/test_b.py', 'scripts/c.test.sh', 'scripts/a.mjs', 'scripts/latest_d.py'];
  for (const file of ['a.test.mjs', 'a.spec.ts', 'a-test.sh', 'a_spec.cjs', 'test-a.sh', 'test_a.mjs', 'test_a.py', 'a_test.py', 'a_test.go', 'a.Tests.ps1']) assert.ok(isTest('scripts/' + file), file);
  for (const file of ['a.mjs', 'latest-a.sh', 'contest.sh', 'latest_a.py', 'test-a.json', 'test/a.mjs', 'tests.sh']) assert.ok(!isTest('scripts/' + file), file);
  const step = run => `on:\n  push:\n    paths: [scripts/c.test.sh]\njobs:\n  x:\n    steps:\n      - name: scripts/c.test.sh\n        ${run}\n      - uses: scripts/c.test.sh\n`;
  assert.deepEqual(missing(files, [step('run: node --test scripts/a.test.mjs')], {}).unrun, ['scripts/test_b.py', 'scripts/c.test.sh']);
  assert.deepEqual(missing(files, [step('run: |\n          node --test \\\n            scripts/a.test.mjs\n\n          python3 -m unittest scripts/test_b.py')], {}).unrun, ['scripts/c.test.sh']);
  assert.deepEqual(missing(files, [step('run: node --test scripts/a.test.mjs.old xscripts/test_b.py')], {}).unrun, ['scripts/a.test.mjs', 'scripts/test_b.py', 'scripts/c.test.sh']);
  assert.deepEqual(missing(files, [step('run: bash scripts/c.test.sh')], { 'scripts/c.test.sh': '', 'scripts/gone.test.mjs': '', 'scripts/test_b.py': '' }).stale, ['scripts/c.test.sh', 'scripts/gone.test.mjs']);
});

test('the extended checks can only read the repository', () => {
  const text = workflows.get('extended-checks.yml');
  assert.ok(text, 'extended-checks.yml exists');
  assert.deepEqual([...text.matchAll(/^ *permissions:.*\n((?: +.+\n)*)/gm)].map(match => match[0]), ['permissions:\n  contents: read\n']);
  // pull_request_target and workflow_run would run a pull request's code with more rights.
  assert.deepEqual([...text.match(/^on:\n((?: .*\n)+)/m)[1].matchAll(/^  (\w+):/gm)].map(match => match[1]), ['pull_request', 'push', 'schedule', 'workflow_dispatch']);
  assert.doesNotMatch(text, /secrets|github\.token|_TOKEN|actions\/cache|cache:|upload-artifact/);
  const actions = [...text.matchAll(/uses: (.+)/g)].map(match => match[1]);
  assert.ok(actions.length);
  for (const action of actions) assert.match(action, /^actions\/[\w-]+@[0-9a-f]{40} # v\d+\.\d+\.\d+$/);
  assert.equal(text.split('uses: actions/checkout@').length, text.split('persist-credentials: false').length);
  // An expression in a command would let a branch name reach the shell.
  for (const word of commandWords(text)) assert.ok(!word.includes('${{') || word === '${{', word);
  assert.doesNotMatch(text, /\$\{\{\s*(?:github\.head_ref|github\.event\.(?!pull_request\.number\b))/);
});

test('the race detector never runs for a pull request or a push', () => {
  const text = workflows.get('extended-checks.yml');
  const jobs = new Map(text.slice(text.indexOf('\njobs:\n') + 7).split(/^  (?=[\w-]+:\n)/m).slice(1).map(job => [job.slice(0, job.indexOf(':')), job]));
  assert.deepEqual([...jobs.keys()], ['scripts', 'race']);
  const runs = (name, event_name) => new Function('github', `return ${jobs.get(name).match(/^    if: (.+)$/m)[1]}`)({ event_name });
  for (const [event, scripts, race] of [['pull_request', true, false], ['push', true, false], ['schedule', false, true], ['workflow_dispatch', true, true]]) {
    assert.equal(runs('scripts', event), scripts, `scripts on ${event}`);
    assert.equal(runs('race', event), race, `race on ${event}`);
  }
  assert.match(jobs.get('race'), /go test -race /);
  const packages = [...jobs.get('race').matchAll(/^ +packages: (.+)$/gm)].flatMap(match => match[1].split(' '));
  assert.deepEqual(packages.toSorted(), ['blob', 'cli', 'httpapi', 'hub', 'localhub', 'localmcp', 'mcpserver', 'oauth', 'store'].map(name => `./internal/${name}`));
  assert.doesNotMatch(jobs.get('scripts'), /-race\b/);
  for (const [name, job] of jobs) assert.match(job, /^    timeout-minutes: \d+$/m, name);
});

test('a newer push to a pull request replaces its run, and nothing else is cancelled', () => {
  const text = workflows.get('extended-checks.yml');
  const block = text.match(/^concurrency:\n  group: (.+)\n  cancel-in-progress: (.+)\n/m);
  const evaluate = (value, github) => value.replace(/\$\{\{(.+?)\}\}/g, (_, expression) => new Function('github', `return ${expression}`)(github));
  const policy = (event_name, ref, sha) => { const github = { event_name, ref, sha }; return [evaluate(block[1], github), evaluate(block[2], github)]; };
  const pr = policy('pull_request', 'refs/pull/1/merge', 'a');
  assert.deepEqual(policy('pull_request', 'refs/pull/1/merge', 'b'), pr);
  assert.equal(pr[1], 'true');
  assert.notEqual(policy('pull_request', 'refs/pull/2/merge', 'a')[0], pr[0]);
  const others = [['push', 'a'], ['push', 'b'], ['schedule', 'a'], ['workflow_dispatch', 'a']].map(([event, sha]) => policy(event, 'refs/heads/master', sha));
  assert.equal(new Set(others.map(([group]) => group)).size, 4);
  for (const [, cancel] of others) assert.equal(cancel, 'false');
});
