import test from 'node:test';
import type { TestContext } from 'node:test';
import assert from 'node:assert/strict';
import { execFile } from 'node:child_process';
import { mkdir, mkdtemp, realpath, rename, rm, symlink as link, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { hasNestedWorktree } from '../src/worktrees.ts';
import { removeTree, symlink } from './fixtures/platform.ts';

// A repository with one job worktree, and the function that a backend would pass.
async function lab(t: TestContext) {
  const dir = await realpath(await mkdtemp(join(tmpdir(), 'vecnet-worktrees-'))); t.after(() => removeTree(dir));
  const repo = join(dir, 'repo'), job = join(dir, 'jobs', 'job_one');
  const git = (args: string[]) => new Promise<string>((resolve, reject) => {
    execFile('git', args, { env: { ...process.env, GIT_CONFIG_NOSYSTEM: '1', GIT_CONFIG_GLOBAL: '/dev/null' } }, (error, stdout) => error ? reject(error) : resolve(stdout.trim()));
  });
  await git(['init', '-b', 'master', repo]);
  await git(['-C', repo, '-c', 'user.name=Fixture', '-c', 'user.email=fixture@example.invalid', '-c', 'commit.gpgsign=false', 'commit', '--allow-empty', '-m', 'fixture']);
  await git(['-C', repo, 'worktree', 'add', '-b', 'launch/job_one', job]);
  const add = (path: string, branch: string) => git(['-C', repo, 'worktree', 'add', '-b', branch, path]);
  return { dir, repo, job, git, add };
}

test('only another worktree below the workspace counts as nested', async t => {
  const f = await lab(t);
  await f.add(join(f.dir, 'jobs', 'job_one-side'), 'beside'); await f.add(join(f.dir, 'jobs', '..job'), 'dots');
  assert.equal(await hasNestedWorktree(f.git, f.repo, f.job), false);
  await f.add(join(f.job, '..side'), 'below');
  assert.equal(await hasNestedWorktree(f.git, f.repo, f.job), true);
  assert.equal(await hasNestedWorktree(f.git, f.job, f.job), true, 'any worktree of the repository can answer');
  assert.equal(await hasNestedWorktree(f.git, f.repo, join(f.dir, 'jobs', 'job_one-side')), false);
});

test('a nested worktree that Git knows by a path through a link counts, and one whose directory is gone does not', async t => {
  const f = await lab(t), outside = join(f.dir, 'outside'), inside = join(f.job, 'moved');
  await f.add(join(outside, 'side'), 'side');
  await rename(outside, inside); await symlink(inside, outside);
  assert.equal(await hasNestedWorktree(f.git, f.repo, f.job), true);
  await rm(inside, { recursive: true });
  assert.ok((await f.git(['-C', f.repo, 'worktree', 'list', '--porcelain'])).includes('side'));
  assert.equal(await hasNestedWorktree(f.git, f.repo, f.job), false);
  // The same for one that Git knows by its path in the workspace.
  await f.add(join(f.job, 'gone'), 'gone'); await rm(join(f.job, 'gone'), { recursive: true });
  assert.ok((await f.git(['-C', f.repo, 'worktree', 'list', '--porcelain'])).includes('job_one/gone')); // Git writes / on Windows too.
  assert.equal(await hasNestedWorktree(f.git, f.repo, f.job), false);
});

test('a nested worktree whose name is not UTF-8 counts', { skip: process.platform !== 'linux' ? 'the file system takes no such name' : false }, async t => {
  const f = await lab(t);
  await f.git(['-C', f.repo, 'config', 'alias.addlatin', `!git worktree add -b latin "$(printf '%s/w\\351t' "$1")" #`]);
  await f.git(['-C', f.repo, 'addlatin', f.job]);
  assert.equal(await hasNestedWorktree(f.git, f.repo, f.job), true);
  // Git knows it by a link outside with such a name, in a directory with such a name.
  const latin = (...parts: string[]) => Buffer.from(join(...parts), 'latin1'), side = latin(f.job, 'w\xe9t'), out = latin(f.dir, 'o\xfct');
  await rename(side, join(f.job, 'moved')); await mkdir(out); await link(join(f.job, 'moved'), latin(f.dir, 'o\xfct', 'l\xefnk'));
  await writeFile(latin(f.repo, '.git', 'worktrees', 'w\xe9t', 'gitdir'), latin(f.dir, 'o\xfct', 'l\xefnk', '.git\n'));
  assert.match(await f.git(['-C', f.repo, 'worktree', 'list', '--porcelain']), /worktree .*o\uFFFDt\/l\uFFFDnk$/m);
  assert.equal(await hasNestedWorktree(f.git, f.repo, f.job), true, 'known by a link outside');
  await rename(out, latin(f.dir, 'u\xfct'));
  assert.equal(await hasNestedWorktree(f.git, f.repo, f.job), false, 'the link is gone, and another name is there');
});

test('Git without "worktree list -z" is asked again without it, and a list that cannot be read is an error', async t => {
  const f = await lab(t), old = (args: string[]) => args.includes('-z') ? Promise.reject(new Error('usage')) : f.git(args);
  assert.equal(await hasNestedWorktree(old, f.repo, f.job), false);
  await f.add(join(f.job, 'side'), 'side');
  assert.equal(await hasNestedWorktree(old, f.repo, f.job), true);
  await f.git(['-C', f.repo, 'worktree', 'remove', join(f.job, 'side')]);
  await f.git(['-C', f.repo, 'worktree', 'lock', f.job]); // Every kind of line that such a Git writes.
  await f.git(['-C', f.repo, 'worktree', 'add', '--detach', join(f.dir, 'gone')]); await rm(join(f.dir, 'gone'), { recursive: true });
  assert.match(await f.git(['-C', f.repo, 'worktree', 'list', '--porcelain']), /^detached\nprunable /m);
  assert.equal(await hasNestedWorktree(old, f.repo, f.job), false);
  if (process.platform !== 'win32') { await f.add(join(f.job, 'a\nb'), 'break'); assert.equal(await hasNestedWorktree(old, f.repo, f.job), true); }
  await assert.rejects(hasNestedWorktree(f.git, join(f.dir, 'missing'), f.job));
  await assert.rejects(hasNestedWorktree(() => Promise.reject(new Error('timed out')), f.repo, f.job), /timed out/);
});
