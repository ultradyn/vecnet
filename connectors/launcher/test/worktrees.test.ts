import test, { after } from 'node:test';
import type { TestContext } from 'node:test';
import assert from 'node:assert/strict';
import { execFile } from 'node:child_process';
import { chmod, cp, mkdir, mkdtemp, readdir, readFile, realpath, rename, rm, stat, symlink as link, utimes, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join, sep } from 'node:path';
import type { PluginContext } from '../src/backend.ts';
import { hasMount, mountedIn, removeWorktree, unsavedInTemporary, unsavedWork } from '../src/worktrees.ts';
import { standInMounts } from './fixtures/mounts.ts';
import { removeTree, symlink } from './fixtures/platform.ts';

const identity = ['-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', '-c', 'commit.gpgsign=false', '-c', 'protocol.file.allow=always'];
// A repository with one job worktree, and the context that a backend would pass. Git makes it once and each test gets a copy:
// a process that starts Git takes about 0.1 s on Windows.
let made: ReturnType<typeof make> | undefined;
after(async () => { if (made) await removeTree((await made).dir); });
async function lab(t: TestContext) {
  const first = await (made ??= make()), f = await place(); t.after(() => removeTree(f.dir));
  await cp(first.dir, f.dir, { recursive: true, preserveTimestamps: true });
  const record = join(f.repo, '.git', 'worktrees', 'job_one'), slashes = (path: string) => path.replaceAll('\\', '/');
  await writeFile(join(record, 'gitdir'), slashes(join(f.job, '.git')) + '\n');
  await rm(join(f.job, '.git')); // Git hides this file on Windows, and Node cannot open a hidden file with 'w' there.
  await writeFile(join(f.job, '.git'), `gitdir: ${slashes(record)}\n`);
  await f.git('-C', f.job, 'update-index', '--refresh'); // The copies are new files to the index, and a sparse checkout leaves such files alone.
  return f;
}
async function make() {
  const f = await place(), { repo, git } = f;
  await git('init', '-b', 'master', repo);
  await mkdir(join(repo, 'inner')); await writeFile(join(repo, 'inner', 'file.txt'), 'one\n'); await writeFile(join(repo, 'tracked.txt'), 'one\n');
  await git('-C', repo, 'add', '.'); await git('-C', repo, 'commit', '-m', 'fixture');
  await writeFile(join(repo, '.git', 'info', 'exclude'), 'ignored/\n');
  await git('-C', repo, 'worktree', 'add', '-b', 'launch/job_one', f.job);
  return f;
}
async function place() {
  const dir = await realpath(await mkdtemp(join(tmpdir(), 'vecnet-worktrees-')));
  const repo = join(dir, 'repo'), job = join(dir, 'jobs', 'job_one'), calls: Array<{ argv: string[]; timeoutMs: number; env?: Record<string, string> }> = [];
  const exec: PluginContext['exec'] = (argv, opts) => {
    calls.push({ argv, timeoutMs: opts.timeoutMs, env: opts.env });
    return new Promise(resolve => execFile(argv[0], argv.slice(1), { env: { ...process.env, GIT_CONFIG_NOSYSTEM: '1', GIT_CONFIG_GLOBAL: '/dev/null', GIT_OPTIONAL_LOCKS: '1', GIT_EDITOR: 'true', ...opts.env } },
      (error, stdout, stderr) => resolve({ code: error ? Number(error.code) || 1 : 0, stdout, stderr })));
  };
  const git = async (...args: string[]) => {
    const r = await exec(['git', ...identity, ...args], { timeoutMs: 1 }); calls.pop();
    assert.equal(r.code, 0, `git ${args.join(' ')}: ${r.stderr}`); return r.stdout.trim();
  };
  const ctx = { exec } as unknown as PluginContext;
  return { dir, repo, job, git, calls, ctx, check: () => unsavedWork(ctx, job) };
}
type Lab = Awaited<ReturnType<typeof lab>>;
const windows = process.platform === 'win32', linux = process.platform === 'linux';
const silent = async (f: Lab) => assert.equal(await f.git('-C', f.job, 'status', '--porcelain'), '', 'plain "git status" does not show it');
const commitAll = async (f: Lab, where: string) => { await f.git('-C', where, 'add', '.'); await f.git('-C', where, 'commit', '-m', 'more'); };
/** A submodule in the last commit. "worktree add" leaves its directory empty. */
async function addSubmodule(f: Lab) {
  const lib = join(f.dir, 'lib'); await f.git('init', '-b', 'master', lib); await f.git('-C', lib, 'commit', '--allow-empty', '-m', 'lib');
  await f.git('-C', f.repo, 'submodule', 'add', lib, 'lib'); await f.git('-C', f.repo, 'commit', '-m', 'lib'); await f.git('-C', f.job, 'merge', '--ff-only', 'master');
  assert.deepEqual(await readdir(join(f.job, 'lib')), []);
}

// Work that removing the workspace would delete, the reason that names it, and a system that cannot make it.
for (const [name, reason, change, not] of [
  ['an untracked file', 'dirty_workspace', async f => { await writeFile(join(f.job, 'new.txt'), 'work'); }],
  ['a staged change whose file is back at the last commit', 'dirty_workspace', async f => {
    await writeFile(join(f.job, 'tracked.txt'), 'two\n'); await f.git('-C', f.job, 'add', '.'); await writeFile(join(f.job, 'tracked.txt'), 'one\n');
  }],
  ['an untracked file that status.showUntrackedFiles hides', 'dirty_workspace', async f => {
    await f.git('-C', f.repo, 'config', 'status.showUntrackedFiles', 'no'); await writeFile(join(f.job, 'new.txt'), 'work'); await silent(f);
  }],
  ['a new file whose name differs only in case, under core.ignoreCase', 'dirty_workspace', async f => {
    await f.git('-C', f.repo, 'config', 'core.ignoreCase', 'true'); await writeFile(join(f.job, 'TRACKED.TXT'), 'work'); await silent(f);
  }, !linux],
  ['a change that a file monitor does not report', 'dirty_workspace', async f => {
    const monitor = join(f.dir, 'monitor'); await writeFile(monitor, '#!/bin/sh\nprintf "token\\0"\n', { mode: 0o755 });
    await f.git('-C', f.repo, 'config', 'core.fsmonitorHookVersion', '2'); await f.git('-C', f.repo, 'config', 'core.fsmonitor', monitor);
    await f.git('-C', f.job, 'update-index', '--fsmonitor'); await f.git('-C', f.job, 'update-index', '--fsmonitor-valid', 'tracked.txt');
    await writeFile(join(f.job, 'tracked.txt'), 'changed\n'); await silent(f);
  }, windows],
  ['a change that a merge put aside and that has not come back', 'dirty_workspace', async f => {
    await writeFile(join(f.repo, 'more.txt'), 'x'); await commitAll(f, f.repo); await f.git('-C', f.job, 'commit', '--allow-empty', '-m', 'own');
    await writeFile(join(f.job, 'tracked.txt'), 'two\n'); await f.git('-C', f.job, 'merge', '--autostash', '-s', 'ours', '--no-commit', 'master'); await silent(f);
  }],
  ...['merge', 'apply'].map(kind => [`a change that a stopped rebase --${kind} put aside`, 'dirty_workspace', async (f: Lab) => {
    await writeFile(join(f.repo, 'tracked.txt'), 'other\n'); await commitAll(f, f.repo); await writeFile(join(f.job, 'tracked.txt'), 'own\n'); await commitAll(f, f.job);
    await writeFile(join(f.job, 'inner', 'file.txt'), 'two\n');
    await f.ctx.exec(['git', ...identity, '-C', f.job, 'rebase', `--${kind}`, '--autostash', 'master'], { timeoutMs: 1 }); await f.git('-C', f.job, 'checkout', '-f', 'launch/job_one'); await silent(f);
  }]),
  ['a patch that "git am" could not apply', 'dirty_workspace', async f => {
    const patch = join(f.dir, 'patch'); await writeFile(join(f.repo, 'tracked.txt'), 'other\n'); await commitAll(f, f.repo); await writeFile(patch, await f.git('-C', f.repo, 'format-patch', '-1', '--stdout') + '\n');
    await writeFile(join(f.job, 'tracked.txt'), 'own\n'); await commitAll(f, f.job); await f.ctx.exec(['git', ...identity, '-C', f.job, 'am', patch], { timeoutMs: 1 }); await silent(f);
  }],
  ['a new file that the untracked cache does not know', 'dirty_workspace', async f => {
    const old = new Date('2020-01-01T00:00:00Z'), inner = join(f.job, 'inner');
    for (const [key, value] of [['core.untrackedCache', 'true'], ['core.trustctime', 'false'], ['core.checkStat', 'minimal'], ['status.showUntrackedFiles', 'all']]) await f.git('-C', f.repo, 'config', key, value);
    for (const dir of [inner, f.job]) await utimes(dir, old, old);
    await f.git('-C', f.job, 'update-index', '--untracked-cache'); for (let i = 0; i < 2; i++) await f.git('-C', f.job, 'status');
    await writeFile(join(inner, 'new.txt'), 'work'); await utimes(inner, old, old); await silent(f);
  }, !linux],
  ['a changed file that a sparse checkout leaves out and does not expect', 'files_hidden_from_status', async f => {
    await f.git('-C', f.job, 'sparse-checkout', 'set', '--no-cone', '/tracked.txt'); await f.git('-C', f.repo, 'config', 'sparse.expectFilesOutsideOfPatterns', 'true');
    await mkdir(join(f.job, 'inner')); await writeFile(join(f.job, 'inner', 'file.txt'), 'two\n'); await silent(f);
  }],
  ['a new file in a directory that a sparse checkout leaves out', 'dirty_workspace', async f => {
    await f.git('-C', f.job, 'sparse-checkout', 'set', '--no-cone', '/tracked.txt'); await mkdir(join(f.job, 'inner')); await writeFile(join(f.job, 'inner', 'new.txt'), 'work');
  }],
  ['a .gitignore marked skip-worktree that was changed to hide a new file', 'files_hidden_from_status', async f => {
    const ignore = join(f.job, '.gitignore'); await writeFile(ignore, 'ignored/\n'); await commitAll(f, f.job); await f.git('-C', f.job, 'update-index', '--skip-worktree', '.gitignore');
    await writeFile(ignore, '*\n'); await writeFile(join(f.job, 'new.txt'), 'work'); await silent(f);
  }],
  ['a changed file marked assume-unchanged', 'files_hidden_from_status', async f => {
    await f.git('-C', f.job, 'update-index', '--assume-unchanged', 'tracked.txt'); await writeFile(join(f.job, 'tracked.txt'), 'two\n'); await silent(f);
  }],
  ['a changed file marked skip-worktree', 'files_hidden_from_status', async f => {
    await f.git('-C', f.job, 'update-index', '--skip-worktree', 'tracked.txt'); await writeFile(join(f.job, 'tracked.txt'), 'two\n'); await silent(f);
  }],
  ...['assume-unchanged', 'skip-worktree'].map(mark => [`a new file that only "git add -N" named, marked ${mark}`, 'files_hidden_from_status', async (f: Lab) => {
    await writeFile(join(f.job, 'inner', 'new.txt'), 'work'); await f.git('-C', f.job, 'add', '-N', 'inner/new.txt'); await f.git('-C', f.job, 'update-index', `--${mark}`, 'inner/new.txt'); await silent(f);
  }]),
  ['such a new file, then a commit of others', 'files_hidden_from_status', async f => {
    await writeFile(join(f.job, 'new.txt'), 'work'); await f.git('-C', f.job, 'add', '-N', 'new.txt'); await f.git('-C', f.job, 'update-index', '--assume-unchanged', 'new.txt');
    await writeFile(join(f.job, 'more.txt'), 'x'); await commitAll(f, f.job); await silent(f);
  }],
  ['files whose own repository "git add -N" named and that lost its .git, in a path that .gitmodules says to ignore', 'files_hidden_from_status', async f => {
    const inner = join(f.job, 'own'); await writeFile(join(f.job, '.gitmodules'), '[submodule "own"]\n\tpath = own\n\turl = elsewhere\n\tignore = all\n'); await commitAll(f, f.job);
    await f.git('init', '-b', 'master', inner); await writeFile(join(inner, 'file.txt'), 'work'); await commitAll(f, inner);
    await f.git('-C', f.job, 'add', '-N', 'own'); await rm(join(inner, '.git'), { recursive: true }); await f.git('-C', f.job, 'update-index', '--assume-unchanged', 'own'); await silent(f);
  }],
  ['a file in the place of a directory with a file marked skip-worktree', 'dirty_workspace', async f => {
    await f.git('-C', f.job, 'update-index', '--skip-worktree', 'inner/file.txt'); await rm(join(f.job, 'inner'), { recursive: true }); await writeFile(join(f.job, 'inner'), 'work');
  }],
  ['a change that left the size and time of the file as they were', 'files_hidden_from_status', async f => {
    const file = join(f.job, 'tracked.txt'), old = new Date('2020-01-01T00:00:00Z');
    await f.git('-C', f.repo, 'config', 'core.checkStat', 'minimal'); await f.git('-C', f.repo, 'config', 'core.trustctime', 'false');
    await utimes(file, old, old); await f.git('-C', f.job, 'update-index', '--refresh'); await writeFile(file, 'two\n'); await utimes(file, old, old); await silent(f);
  }],
  ['a file in the directory of a submodule that is not checked out', 'submodule_not_empty', async f => { await addSubmodule(f); await writeFile(join(f.job, 'lib', 'new.c'), 'work'); await silent(f); }],
  ['a submodule that is checked out', 'submodule_not_empty', async f => { await addSubmodule(f); await f.git('-C', f.job, 'submodule', 'update', '--init'); await silent(f); }],
  ['a submodule whose name is not UTF-8, so that its directory cannot be looked up', 'submodule_not_empty', async f => {
    await f.git('-C', f.job, 'config', 'alias.addlatin', `!git update-index --add --cacheinfo "160000,$(git rev-parse HEAD),$(printf 'l\\351b')" #`);
    await f.git('-C', f.job, 'addlatin'); await f.git('-C', f.job, 'commit', '-m', 'lib');
    await mkdir(Buffer.concat([Buffer.from(join(f.job, 'l')), Buffer.from([0xe9]), Buffer.from('b')])); await silent(f);
  }, !linux],
  ['another worktree in an ignored directory', 'nested_repository', async f => { await f.git('-C', f.repo, 'worktree', 'add', '-b', 'side', join(f.job, 'ignored', 'side')); await silent(f); }],
  ['another worktree that was moved there without Git', 'nested_repository', async f => {
    await f.git('-C', f.repo, 'worktree', 'add', '-b', 'side', join(f.dir, 'side')); await mkdir(join(f.job, 'ignored')); await rename(join(f.dir, 'side'), join(f.job, 'ignored', 'side'));
  }],
  ['another worktree whose record in the repository is damaged', 'nested_repository', async f => {
    await f.git('-C', f.repo, 'worktree', 'add', '-b', 'side', join(f.job, 'ignored', 'side')); await writeFile(join(f.repo, '.git', 'worktrees', 'side', 'gitdir'), '');
  }],
  ['a clone in an ignored directory', 'nested_repository', async f => { await f.git('clone', '-q', f.repo, join(f.job, 'ignored', 'deep', 'clone')); await silent(f); }],
  ['a repository in a directory with tracked files', 'nested_repository', async f => { await f.git('-C', join(f.job, 'inner'), 'init'); await silent(f); }],
  ['a repository whose .git has capital letters', 'nested_repository', async f => { await mkdir(join(f.job, 'ignored', '.GIT'), { recursive: true }); }],
  ['a repository below a name that is not UTF-8', 'nested_repository', async f => {
    const latin = Buffer.concat([Buffer.from(join(f.job, 'ignored', 'w')), Buffer.from([0xe9])]);
    await mkdir(latin, { recursive: true }); await writeFile(Buffer.concat([latin, Buffer.from('/.git')]), 'gitdir: elsewhere\n');
  }, !linux],
  ['a repository below a name with a line break', 'nested_repository', async f => { await mkdir(join(f.job, 'ignored', 'a\nb\n', '.git'), { recursive: true }); }, windows],
  ['the repository that it belongs to, without a .git to find', 'nested_repository', async f => {
    await mkdir(join(f.job, 'ignored')); await rename(join(f.repo, '.git'), join(f.job, 'ignored', 'store')); await f.git('-C', join(f.job, 'ignored', 'store'), 'worktree', 'repair', f.job);
  }],
  ['the repository that it belongs to, in a directory whose name starts with two dots', 'nested_repository', async f => {
    await rename(join(f.repo, '.git'), join(f.job, '..store')); await f.git('-C', join(f.job, '..store'), 'worktree', 'repair', f.job); await writeFile(join(f.job, '..store', 'info', 'exclude'), '..store/\n'); await silent(f);
  }],
  ['a configuration that names other files as its own', 'workspace_mismatch', async f => {
    const other = join(f.dir, 'other'); await mkdir(other); await f.git('-C', f.repo, 'config', 'extensions.worktreeConfig', 'true'); await f.git('-C', f.job, 'config', '--worktree', 'core.worktree', other);
  }],
] as Array<[string, string, (f: Lab) => Promise<void>, boolean?]>) {
  test(`a workspace stays with ${name}`, { skip: not ? 'this system cannot make it' : false }, async t => {
    const f = await lab(t); await change(f);
    assert.equal(await f.check(), reason);
  });
}

// Nothing in these is lost, so the workspace must go: one that stays for no reason stays for ever.
for (const [name, change, not] of [
  ['nothing but its last commit', async () => {}],
  ['files that Git ignores', async f => { await mkdir(join(f.job, 'ignored', 'deep'), { recursive: true }); await writeFile(join(f.job, 'ignored', 'deep', 'out.log'), 'x'); }],
  ['commits on its branch', async f => { await writeFile(join(f.job, 'new.txt'), 'x'); await commitAll(f, f.job); }],
  ['a sparse checkout', async f => { await f.git('-C', f.job, 'sparse-checkout', 'set', '--no-cone', '/tracked.txt'); assert.deepEqual((await readdir(f.job)).sort(), ['.git', 'tracked.txt']); }],
  ['ignored files whose .gitignore a sparse checkout leaves out', async f => {
    await writeFile(join(f.job, '.gitignore'), 'node_modules/\n'); await commitAll(f, f.job); await mkdir(join(f.job, 'node_modules')); await writeFile(join(f.job, 'node_modules', 'index.js'), 'x');
    await f.git('-C', f.job, 'sparse-checkout', 'set', '--no-cone', '/tracked.txt'); assert.deepEqual((await readdir(f.job)).sort(), ['.git', 'node_modules', 'tracked.txt']); await silent(f);
  }],
  ['build output in a package that a sparse checkout leaves out with its .gitignore', async f => {
    await mkdir(join(f.job, 'other')); await writeFile(join(f.job, 'other', 'file.txt'), 'x'); await writeFile(join(f.job, 'inner', '.gitignore'), 'dist/\n'); await commitAll(f, f.job);
    await f.git('-C', f.job, 'sparse-checkout', 'set', '--cone', 'other'); await mkdir(join(f.job, 'inner', 'dist'), { recursive: true }); await writeFile(join(f.job, 'inner', 'dist', 'out.js'), 'x'); await silent(f);
  }],
  ['a sparse checkout with a sparse index', async f => { await mkdir(join(f.job, 'other')); await writeFile(join(f.job, 'other', 'file.txt'), 'x'); await commitAll(f, f.job); await f.git('-C', f.job, 'sparse-checkout', 'set', '--cone', '--sparse-index', 'other'); }],
  ['a split index', async f => { await f.git('-C', f.job, 'update-index', '--split-index'); }],
  ['a submodule that is not checked out', async f => { await addSubmodule(f); }],
  ['a link to a repository elsewhere', async f => { await mkdir(join(f.job, 'ignored')); await symlink(f.repo, join(f.job, 'ignored', 'link')); }],
  ['the repository that it belongs to around it', async f => {
    const store = join(f.dir, 'jobs'); await rename(f.job, join(f.dir, 'aside')); await rm(store, { recursive: true }); await rename(join(f.repo, '.git'), store); await rename(join(f.dir, 'aside'), f.job);
    await f.git('-C', store, 'config', 'core.bare', 'true'); await f.git('-C', store, 'worktree', 'repair', f.job); assert.equal(await realpath(await f.git('-C', f.job, 'rev-parse', '--path-format=absolute', '--git-common-dir')), store);
  }],
  ['worktrees of the repository beside it, one with a damaged record', async f => {
    for (const side of ['job_one-side', '..job']) await f.git('-C', f.repo, 'worktree', 'add', '-b', side.replaceAll('.', ''), join(f.dir, 'jobs', side));
    await writeFile(join(f.repo, '.git', 'worktrees', 'job_one-side', 'gitdir'), '');
  }],
] as Array<[string, (f: Lab) => Promise<void>, boolean?]>) {
  test(`a workspace may go with ${name}`, { skip: not ? 'this system cannot make it' : false }, async t => {
    const f = await lab(t); await change(f); assert.equal(await f.check(), undefined);
  });
}

test('notes that a stopped "git notes merge" put aside keep the workspace until that merge is finished', async t => {
  const f = await lab(t); await f.git('-C', f.job, 'notes', 'add', '-m', 'one'); await f.git('-C', f.job, 'notes', '--ref=other', 'add', '-m', 'two');
  assert.notEqual((await f.ctx.exec(['git', ...identity, '-C', f.job, 'notes', 'merge', 'other'], { timeoutMs: 1 })).code, 0, 'a conflict');
  const aside = await f.git('-C', f.job, 'rev-parse', '--path-format=absolute', '--git-path', 'NOTES_MERGE_WORKTREE'), [note] = await readdir(aside);
  await writeFile(join(aside, note), 'resolved\n'); await silent(f);
  assert.equal(await f.check(), 'dirty_workspace'); assert.equal(await readFile(join(aside, note), 'utf8'), 'resolved\n');
  await f.git('-C', f.job, 'notes', 'merge', '--commit'); assert.equal(await f.git('-C', f.job, 'notes', 'show'), 'resolved');
  assert.equal(await f.check(), undefined);
});

test('the check writes neither to the index of the workspace nor leaves its own', async t => {
  const f = await lab(t), scratch = join(f.dir, 'scratch'), index = join(f.repo, '.git', 'worktrees', 'job_one', 'index'), before = { ...process.env };
  await mkdir(scratch); t.after(() => { for (const key of ['TMPDIR', 'TEMP', 'TMP']) if (before[key] === undefined) delete process.env[key]; else process.env[key] = before[key]; });
  for (const key of ['TMPDIR', 'TEMP', 'TMP']) process.env[key] = scratch;
  // A file with a new time makes Git want to write what it learned about it.
  await utimes(join(f.job, 'tracked.txt'), new Date(), new Date(Date.now() - 60000));
  const was = [await readFile(index, 'hex'), (await stat(index)).mtimeMs];
  assert.equal(await f.check(), undefined);
  assert.deepEqual([await readFile(index, 'hex'), (await stat(index)).mtimeMs], was);
  assert.deepEqual(await readdir(scratch), []);
  const own = f.calls.filter(call => call.env?.GIT_INDEX_FILE); assert.equal(own.length, 2);
  for (const call of own) { assert.ok(call.env!.GIT_INDEX_FILE.startsWith(scratch)); assert.ok(call.argv.includes('core.sparseCheckout=false')); }
  for (const option of ['core.fsmonitor=false', 'core.hooksPath=/dev/null', 'core.untrackedCache=false', 'core.splitIndex=false', 'index.sparse=false']) assert.ok(f.calls.every(call => call.argv.includes(option)), option);
  // What reads every file gets the time for it.
  for (const call of f.calls) assert.equal(call.timeoutMs, call.argv.some(arg => ['status', 'read-tree', 'ls-tree', 'diff-index'].includes(arg)) ? 600000 : 60000, call.argv.join(' '));
});

test('the removal itself forces nothing', async t => {
  const f = await lab(t); await writeFile(join(f.job, 'new.txt'), 'work');
  await assert.rejects(removeWorktree(f.ctx, f.repo, f.job), /git operation failed/);
  assert.equal(await readFile(join(f.job, 'new.txt'), 'utf8'), 'work');
});

test('a Git command that fails is an error, whichever it is', async t => {
  const f = await lab(t); await f.check(); const count = f.calls.length; assert.ok(count >= 6);
  for (let failing = 0; failing < count; failing++) {
    let at = 0; const ctx = { exec: (argv, opts) => at++ === failing ? Promise.resolve({ code: -1, stdout: '', stderr: '' }) : f.ctx.exec(argv, opts) } as PluginContext;
    await assert.rejects(unsavedWork(ctx, f.job), /git operation failed/, f.calls[failing].argv.join(' '));
  }
  await assert.rejects(unsavedWork(f.ctx, join(f.dir, 'missing')));
});

test('the mounts at or below a workspace are found by their bytes, whatever their names', () => {
  const root = join(sep, 'my jobs'), job = join(root, 'job_one'), written = (path: string) => path.replaceAll('/', windows ? '\\134' : '/');
  // The fourth field is the place in the other file system, the fifth is the mount point.
  const line = (point: string) => Buffer.from(`438 282 0:104 ${written('/my\\040jobs/job_one')} ${written(point)} rw,nosuid shared:226 master:2 - ext4 /dev/x rw\n`, 'latin1');
  for (const [point, found] of [
    ['/my\\040jobs/job_one', true], ['/my\\040jobs/job_one/a\\040b\\011\\012', true], ['/my\\040jobs/job_one/caf\xe9', true],
    ['/', false], ['/my\\040jobs', false], ['/my\\040jobs/job_on', false], ['/my\\040jobs/job_one-side', false], ['/my\\040jobs/job_one\\040b', false], ['/my\\134040jobs/job_one', false],
  ] as const) assert.equal(mountedIn(Buffer.concat([line('/proc'), line(point), line('/sys')]), job), found, point);
  assert.equal(mountedIn(line('/my\\040jobs/a\\011b\\012c\\134d'), join(root, 'a\tb\nc') + '\\d'), true);
  assert.equal(mountedIn(line('/my\\040jobs/caf\xc3\xa9/ignored'), join(root, 'caf\u00e9')), true); assert.equal(mountedIn(Buffer.alloc(0), job), false);
});

test('a mount is found through a link above the workspace, and a workspace that is gone has none', async t => {
  const f = await lab(t), mounts = [join(f.job, 'data')]; await symlink(join(f.dir, 'jobs'), join(f.dir, 'alias')); standInMounts(t, mounts);
  assert.equal(await hasMount(join(f.dir, 'alias', 'job_one')), true); assert.equal(await hasMount(join(f.dir, 'jobs', 'job_two')), false);
});

test('a system without a list of mounts has none to name, and that is no error', async t => {
  const f = await lab(t); standInMounts(t, undefined); assert.equal(await hasMount(f.job), false);
});

test('a mount in the worktree\'s own Git directory, which the removal deletes too, keeps the workspace, and nothing looks into it before', async t => {
  const f = await lab(t), own = join(f.repo, '.git', 'worktrees', 'job_one'), mounts = [own], touched = standInMounts(t, mounts);
  for (const at of [own, join(own, 'data'), join(own, 'rebase-merge')]) {
    mounts[0] = at; f.calls.length = 0; assert.equal(await f.check(), 'mounted_directory', at);
    assert.deepEqual(touched(own), []); assert.ok(f.calls.every(call => call.argv.includes('rev-parse')), at); // The other commands look for a stopped rebase there.
  }
  for (const at of [join(f.repo, '.git', 'lfs'), join(f.repo, '.git', 'worktrees', 'job_one-side')]) { mounts[0] = at; assert.equal(await f.check(), undefined, at); }
});

test('a mount in the Git directory of a worktree is also found when .git is a link to that directory', { skip: windows ? 'Windows lets no user make such a link' : false }, async t => {
  const f = await lab(t), own = join(f.repo, '.git', 'worktrees', 'job_one'), dotGit = join(f.job, '.git'), mounts = [join(own, 'data')]; standInMounts(t, mounts);
  await rm(dotGit); await link(own, dotGit); assert.equal(await f.check(), 'mounted_directory');
  mounts.pop(); assert.equal(await f.check(), undefined);
});

test('without a list of mounts, a directory on another device keeps the workspace, and nothing is read in it', async t => {
  const f = await lab(t), data = join(f.job, 'ignored', 'data'); await mkdir(join(data, '.git'), { recursive: true }); await silent(f);
  const elsewhere = [data], touched = standInMounts(t, undefined, elsewhere);
  assert.equal(await f.check(), 'mounted_directory'); assert.deepEqual(touched(data), ['lstat']);
  elsewhere[0] = f.job; assert.equal(await f.check(), 'mounted_directory', 'the workspace itself');
  await rm(data, { recursive: true }); elsewhere.pop(); assert.equal(await f.check(), undefined);
  // A temporary workspace is deleted with its repository.
  const temp = join(f.dir, 'jobs', 'job_temp'); await f.git('init', temp); await f.git('-C', temp, 'commit', '--allow-empty', '-m', 'first'); assert.equal(await unsavedInTemporary(f.ctx, temp), undefined);
  for (const at of [join(temp, '.git', 'info'), temp]) { elsewhere[0] = at; assert.equal(await unsavedInTemporary(f.ctx, temp), 'mounted_directory', at); }
});

const closed = { skip: windows || process.getuid?.() === 0 ? 'no directory is closed for this user' : false };
test('a directory that cannot be read, or whose files cannot be reached, is an error', closed, async t => {
  for (const [path, mode] of [['ignored', 0o000], ['ignored', 0o300], ['inner', 0o600]] as const) {
    const f = await lab(t), dir = join(f.job, path); await mkdir(dir, { recursive: true });
    if (path === 'inner') await writeFile(join(dir, 'file.txt'), 'work\n'); // Git only warns that it cannot look.
    await chmod(dir, mode);
    try { await assert.rejects(f.check(), { code: 'EACCES' }, `${path} ${mode.toString(8)}`); } finally { await chmod(dir, 0o700); }
  }
});

test('the workspace stays when its .git is a link to its record in the repository and another worktree lies in it', { skip: windows ? 'Windows lets no user make such a link' : false }, async t => {
  const f = await lab(t), dotGit = join(f.job, '.git'); await rm(dotGit); await link(join(f.repo, '.git', 'worktrees', 'job_one'), dotGit);
  await f.git('-C', f.job, 'worktree', 'add', '-b', 'side', join(f.job, 'ignored', 'side'));
  assert.equal(await f.check(), 'nested_repository');
});
