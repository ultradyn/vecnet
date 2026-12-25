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
  assert.equal(await hasNestedWorktree(f.job), false);
  await f.add(join(f.job, '..side'), 'below');
  assert.equal(await hasNestedWorktree(f.job), true);
  assert.equal(await hasNestedWorktree(join(f.dir, 'jobs', 'job_one-side')), false);
});

test('a nested worktree that Git knows by a path through a link counts, and one whose directory is gone does not', async t => {
  const f = await lab(t), outside = join(f.dir, 'outside'), inside = join(f.job, 'moved');
  await f.add(join(outside, 'side'), 'side');
  await rename(outside, inside); await symlink(inside, outside);
  assert.equal(await hasNestedWorktree(f.job), true);
  await rm(inside, { recursive: true });
  assert.ok((await f.git(['-C', f.repo, 'worktree', 'list', '--porcelain'])).includes('side'));
  assert.equal(await hasNestedWorktree(f.job), false);
  // The same for one that Git knows by its path in the workspace.
  await f.add(join(f.job, 'gone'), 'gone'); await rm(join(f.job, 'gone'), { recursive: true });
  assert.ok((await f.git(['-C', f.repo, 'worktree', 'list', '--porcelain'])).includes('job_one/gone')); // Git writes / on Windows too.
  assert.equal(await hasNestedWorktree(f.job), false);
});

test('a nested worktree whose name is not UTF-8 counts', { skip: process.platform !== 'linux' ? 'the file system takes no such name' : false }, async t => {
  const f = await lab(t);
  await f.git(['-C', f.repo, 'config', 'alias.addlatin', `!git worktree add -b latin "$(printf '%s/w\\351t' "$1")" #`]);
  await f.git(['-C', f.repo, 'addlatin', f.job]);
  assert.equal(await hasNestedWorktree(f.job), true);
  // Git knows it by a link outside with such a name, in a directory with such a name.
  const latin = (...parts: string[]) => Buffer.from(join(...parts), 'latin1'), side = latin(f.job, 'w\xe9t'), out = latin(f.dir, 'o\xfct');
  await rename(side, join(f.job, 'moved')); await mkdir(out); await link(join(f.job, 'moved'), latin(f.dir, 'o\xfct', 'l\xefnk'));
  await writeFile(latin(f.repo, '.git', 'worktrees', 'w\xe9t', 'gitdir'), latin(f.dir, 'o\xfct', 'l\xefnk', '.git\n'));
  assert.match(await f.git(['-C', f.repo, 'worktree', 'list', '--porcelain']), /worktree .*o\uFFFDt\/l\uFFFDnk$/m);
  assert.equal(await hasNestedWorktree(f.job), true, 'known by a link outside');
  await rename(out, latin(f.dir, 'u\xfct'));
  assert.equal(await hasNestedWorktree(f.job), false, 'the link is gone, and another name is there');
});

test('a nested worktree with a line break in its path counts, whatever the rest of the name looks like', { skip: process.platform === 'win32' ? 'the file system takes no such name' : false }, async t => {
  const f = await lab(t); // A Git before 2.36 can only list these so that they look like other records.
  for (const [i, name] of ['a\nb', 'ends\n', 'a\nHEAD 1', 'a\nlocked', `a\nHEAD ${'0'.repeat(40)}\ndetached\n\nworktree ${f.dir}/other`].entries()) {
    const path = join(f.job, name);
    await f.add(path, `break-${i}`);
    assert.equal(await hasNestedWorktree(f.job), true, JSON.stringify(name));
    await rm(join(f.job, name.split('/')[0]), { recursive: true });
    assert.equal(await hasNestedWorktree(f.job), false, JSON.stringify(name) + ' is gone');
  }
});

test('a nested worktree that Git knows by a relative path counts', async t => {
  const f = await lab(t); await f.add(join(f.job, 'side'), 'side');
  await writeFile(join(f.repo, '.git', 'worktrees', 'side', 'gitdir'), '../../../../jobs/job_one/side/.git\n'); // As "worktree add --relative-paths" of Git 2.48.
  assert.equal(await hasNestedWorktree(f.job), true);
  await rm(join(f.job, 'side'), { recursive: true });
  assert.equal(await hasNestedWorktree(f.job), false);
});

test('a repository inside the workspace that the workspace belongs to counts, and a workspace that is its own repository has none', async t => {
  const f = await lab(t);
  assert.equal(await hasNestedWorktree(f.repo), false);
  await f.add(join(f.repo, 'side'), 'side');
  assert.equal(await hasNestedWorktree(f.repo), true);
  const inner = join(f.job, 'inner'); await rename(f.repo, inner); await f.git(['-C', inner, 'worktree', 'repair', f.job]);
  await rm(join(inner, '.git', 'worktrees', 'side'), { recursive: true });
  assert.equal(await hasNestedWorktree(f.job), true);
});

test('worktrees that cannot be read are an error, and so are records without the workspace', async t => {
  const f = await lab(t), records = join(f.repo, '.git', 'worktrees'), side = join(records, 'side', 'gitdir');
  await assert.rejects(hasNestedWorktree(join(f.dir, 'missing')), { code: 'ENOENT' });
  await mkdir(join(f.dir, 'plain')); await assert.rejects(hasNestedWorktree(join(f.dir, 'plain')), { code: 'ENOENT' });
  await f.add(join(f.job, 'side'), 'side');
  for (const damaged of ['', join(f.job, 'si')]) { await writeFile(side, damaged); await assert.rejects(hasNestedWorktree(f.job), /record is damaged/); }
  await rm(side); await mkdir(side); await assert.rejects(hasNestedWorktree(f.job));
  await rm(join(records, 'side'), { recursive: true }); assert.equal(await hasNestedWorktree(f.job), false);
  await writeFile(join(records, 'job_one', 'gitdir'), join(f.dir, 'elsewhere', '.git\n'));
  await assert.rejects(hasNestedWorktree(f.job), /workspace is not a worktree/);
});
