import test, { after } from 'node:test';
import assert from 'node:assert/strict';
import type { TestContext } from 'node:test';
import { chmod, cp, mkdir, mkdtemp, writeFile, readFile, rename, readdir, realpath, unlink, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { execFile } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import type { PluginContext, SessionHandle, SessionHooks, SessionRef } from '../src/backend.ts';
import plugin from '../src/backends/acp/index.ts';
import { openLedger } from '../src/ledger.ts';
import { createOutbox } from '../src/outbox.ts';
import { createJobReporter } from '../src/jobs.ts';
import { parseConfig } from '../src/config.ts';
import { startLaunch } from '../src/launch.ts';
import type { LaunchDeps } from '../src/launch.ts';
import { sweep } from '../src/sweep.ts';
import { fakeClock, memoryLog } from '../../hub-client/testing/fixtures.ts';
import { allocate, workspaceRoot } from '../src/backends/acp/workspace.ts';
import type { AcpLaunchSpec } from '../src/backends/acp/workspace.ts';
import { removeTree, symlink } from './fixtures/platform.ts';
import { acpTestDir } from './fixtures/acp-test-root.ts';
import { standInMounts } from './fixtures/mounts.ts';

const base = 'a'.repeat(40);
test('workspace allocation owns worktree creation; root mode never changes branch/files; temp needs no alias repo', async t => {
  const dir = await acpTestDir(t, 'vecnet-acp-workspace-');
  const repo = join(dir, 'repo'), root = join(dir, 'allocated'); await mkdir(repo);
  const marker = join(repo, 'existing.txt'); await writeFile(marker, 'keep existing checkout');
  const calls: string[][] = [];
  const ctx = { exec: async (argv: string[]) => { calls.push(argv); return { code: 0, stdout: argv.includes('rev-parse') ? base : argv.includes('branch') ? 'existing-branch' : '', stderr: '' }; } } as unknown as PluginContext;
  const spec: AcpLaunchSpec = { jobId: 'job_one', tag: 'vl-job_one', title: 'test', prompt: 'hello', preset: 'fake', permissionMode: 'ask',
    project: { alias: 'repo', repoRoot: repo, baseRef: 'master' }, branch: 'launch/job_one', env: {}, attachments: [] };
  const worktree = await allocate(spec, root, ctx);
  assert.equal(worktree.path, join(root, 'job_one')); assert.equal(worktree.branch, 'launch/job_one');
  assert.deepEqual(calls, [
    ['git', '-C', repo, 'rev-parse', '--verify', '--end-of-options', 'master^{commit}'],
    ['git', '-C', repo, 'worktree', 'add', '-b', 'launch/job_one', '--', join(root, 'job_one'), base],
  ]);
  calls.length = 0;
  const projectRoot = await allocate({ ...spec, workspaceMode: 'project-root' }, root, ctx);
  assert.equal(projectRoot.path, repo); assert.equal(projectRoot.branch, 'existing-branch');
  assert.deepEqual(calls, [['git', '-C', repo, 'branch', '--show-current']]);
  assert.equal(await readFile(marker, 'utf8'), 'keep existing checkout');
  calls.length = 0;
  const temporary = await allocate({ ...spec, workspaceMode: 'temp', project: { alias: 'any-scratch-name', repoRoot: '/does-not-exist', baseRef: '', scratch: true } }, root, ctx);
  assert.equal(temporary.path, join(root, 'job_one')); assert.equal(temporary.branch, undefined); assert.equal(calls.length, 0);
  await assert.rejects(allocate({ ...spec, workspaceMode: 'temp', project: { ...spec.project, scratch: true } }, root, ctx), /EEXIST/);
  await assert.rejects(allocate({ ...spec, jobId: '../escape', workspaceMode: 'temp' }, root, ctx), /invalid_job/);
  assert.throws(() => workspaceRoot('relative'), /absolute/);
});


test('real disposable Git: worktree branch/base and project-root preservation', async t => {
  const dir = await acpTestDir(t, 'vecnet-acp-git-');
  const repo = join(dir, 'repo'), root = join(dir, 'jobs'); await mkdir(repo);
  const exec = (argv: string[]): Promise<string> => new Promise((resolve, reject) => {
    execFile(argv[0], argv.slice(1), { timeout: 5000, env: { ...process.env, GIT_CONFIG_NOSYSTEM: '1', GIT_CONFIG_GLOBAL: '/dev/null' } }, (error, stdout) => {
      if (error) reject(new Error('disposable git failed')); else resolve(stdout.trim());
    });
  });
  await exec(['git', '-C', repo, 'init', '-b', 'existing-branch']);
  await writeFile(join(repo, 'tracked.txt'), 'keep me');
  await exec(['git', '-C', repo, 'add', 'tracked.txt']);
  await exec(['git', '-C', repo, '-c', 'user.name=ACP fixture', '-c', 'user.email=acp@example.invalid', '-c', 'commit.gpgsign=false', 'commit', '-m', 'fixture']);
  const sha = await exec(['git', '-C', repo, 'rev-parse', 'HEAD']);
  const ctx = { exec: async (argv: string[]) => ({ code: 0, stdout: await exec(argv), stderr: '' }) } as unknown as PluginContext;
  const spec: AcpLaunchSpec = { jobId: 'job_real', tag: 'vl-job_real', title: 'test', prompt: 'hello', preset: 'fake', permissionMode: 'ask',
    project: { alias: 'repo', repoRoot: repo, baseRef: 'existing-branch' }, branch: 'launch/job_real', env: {}, attachments: [] };
  const before = await exec(['git', '-C', repo, 'status', '--porcelain']);
  const ws = await allocate(spec, root, ctx);
  assert.equal(await exec(['git', '-C', ws.path, 'branch', '--show-current']), 'launch/job_real');
  assert.equal(await exec(['git', '-C', ws.path, 'rev-parse', 'HEAD']), sha);
  assert.equal(await exec(['git', '-C', repo, 'branch', '--show-current']), 'existing-branch');
  const rootWs = await allocate({ ...spec, workspaceMode: 'project-root' }, root, ctx);
  assert.equal(rootWs.path, repo); assert.equal(rootWs.branch, 'existing-branch');
  assert.equal(await exec(['git', '-C', repo, 'status', '--porcelain']), before);
  assert.equal(await readFile(join(repo, 'tracked.txt'), 'utf8'), 'keep me');
});


test('scratch flag, not alias spelling, gates temp and ordinary modes; canonical /tmp roots are refused before creation', async t => {
  const dir = await acpTestDir(t, 'vecnet-acp-scratch-');
  const repo = join(dir, 'repo'), root = join(dir, 'jobs'); await mkdir(repo);
  const calls: string[][] = [];
  const ctx = { exec: async (argv: string[]) => { calls.push(argv); return { code: 0, stdout: argv.includes('rev-parse') ? base : 'existing', stderr: '' }; } } as unknown as PluginContext;
  const spec = { jobId: 'job_scratch', tag: 'vl-job_scratch', title: 'test', prompt: 'hello', preset: 'fake', permissionMode: 'ask',
    project: { alias: 'temporary', repoRoot: repo, baseRef: 'master' }, branch: 'launch/job_scratch', env: {}, attachments: [] } as AcpLaunchSpec;
  await assert.rejects(allocate({ ...spec, workspaceMode: 'temp' }, root, ctx), /scratch/);
  await assert.rejects(allocate({ ...spec, workspaceMode: 'temp', project: { ...spec.project, scratch: false } } as AcpLaunchSpec, root, ctx), /scratch/);
  for (const workspaceMode of ['worktree', 'project-root'] as const) {
    await assert.rejects(allocate({ ...spec, workspaceMode, project: { ...spec.project, scratch: true } } as AcpLaunchSpec, root, ctx), /scratch/);
  }
  assert.equal(calls.length, 0);
  // A legacy ordinary repo literally called temporary remains ordinary.
  const ordinary = await allocate({ ...spec, workspaceMode: 'project-root' }, root, ctx);
  assert.equal(ordinary.path, repo);
  const scratch = { ...spec, workspaceMode: 'temp', project: { alias: 'any-scratch-name', repoRoot: '', baseRef: '', scratch: true } } as AcpLaunchSpec;
  const temp = await allocate(scratch, root, ctx); assert.equal(temp.path, join(root, 'job_scratch'));
  if (process.platform === 'win32') return; // Unix /tmp policy, not Windows temp semantics.
  await assert.rejects(allocate({ ...scratch, jobId: 'job_forbidden' }, '/tmp/acp-must-not-create-this-root', ctx), /tmp/);
  const link = join(dir, 'to-system-temp'); await symlink('/tmp', link);
  await assert.rejects(allocate({ ...scratch, jobId: 'job_forbidden' }, join(link, 'acp-must-not-create-this-root'), ctx), /tmp/);
});


const hooks: SessionHooks = { onEvent() {}, async onPermissionRequest(r) { return { optionId: r.defaultOnExpiry, decidedBy: 'expired' }; }, async onQuestion() { return { answers: {}, answeredBy: 'timeout' }; } };
const DAY = 86400000;
// The real backend, launcher ledger and Git, with the fake agent. Git makes the repository once and each test gets a copy.
let made: Promise<string> | undefined;
after(async () => { if (made) await removeTree(await made); });
async function cleanupLab(t: TestContext) {
  const handles: SessionHandle[] = [];
  const dir = await acpTestDir(t, 'vecnet-acp-cleanup-', async () => { for (const h of handles) await h.settle('cancel'); });
  const repo = join(dir, 'repo'), root = join(dir, 'jobs'), clock = fakeClock(Date.parse('2026-11-08T00:00:00Z')), log = memoryLog(), ledger = openLedger(':memory:', clock);
  t.after(() => ledger.close());
  const exec: PluginContext['exec'] = (argv, opts) => new Promise(resolve => {
    execFile(argv[0], argv.slice(1), { timeout: 30000, env: { ...process.env, GIT_CONFIG_NOSYSTEM: '1', GIT_CONFIG_GLOBAL: '/dev/null', ...opts.env } },
      (error, stdout, stderr) => resolve({ code: error ? Number(error.code) || 1 : 0, stdout, stderr }));
  });
  const git = async (cwd: string, ...args: string[]) => {
    const r = await exec(['git', '-C', cwd, '-c', 'user.name=ACP fixture', '-c', 'user.email=acp@example.invalid', '-c', 'commit.gpgsign=false', ...args], { timeoutMs: 1 });
    assert.equal(r.code, 0, `git ${args.join(' ')}: ${r.stderr}`); return r.stdout.trim();
  };
  const first = await (made ??= (async () => {
    const at = await mkdtemp(join(tmpdir(), 'vecnet-acp-repo-')); await git(at, 'init', '-b', 'master');
    await writeFile(join(at, 'tracked.txt'), 'one\n'); await git(at, 'add', '.'); await git(at, 'commit', '-m', 'fixture'); return at;
  })());
  await cp(first, repo, { recursive: true, preserveTimestamps: true });
  const ctx: PluginContext = { host: 'test-host', now: () => new Date(clock.now()), log, store: ledger.kv('plugin:acp'), redact: s => s, exec,
    sleep: (ms, signal) => new Promise((resolve, reject) => {
      const timer = setTimeout(resolve, ms); signal?.addEventListener('abort', () => { clearTimeout(timer); reject(new Error('aborted')); }, { once: true });
    }), checkRoute: async () => { throw new Error('no routes'); }, readSecretFile: async () => { throw new Error('no auth'); } };
  const preset = (scenario: string) => ({ provider: 'fixture', mode_id: 'ask', argv: [process.execPath, fileURLToPath(new URL('./fixtures/fake-acp-agent.mjs', import.meta.url)), scenario] });
  const config = { workspace_root: root, request_timeout_ms: 20000, presets: { hold: preset('hold'), refused: preset('no-mode') } };
  const backend = await plugin.create(config, ctx);
  const spec = (jobId: string, workspaceMode: 'worktree' | 'project-root' | 'temp', preset = 'hold'): AcpLaunchSpec => ({ jobId, tag: `vl-${jobId}`, title: 'test', prompt: 'hello', preset, permissionMode: 'ask', workspaceMode,
    project: workspaceMode === 'temp' ? { alias: 'temporary', repoRoot: '', baseRef: '', scratch: true } : { alias: 'repo', repoRoot: repo, baseRef: 'master' }, branch: `launch/${jobId}`, env: {}, attachments: [] });
  const launch = async (...args: Parameters<typeof spec>) => { const h = await backend.launch(spec(...args), hooks); handles.push(h); return h; };
  const there = async (jobId: string) => (await readdir(root)).includes(jobId);
  return { dir, repo, root, clock, log, ledger, ctx, config, backend, handles, spec, launch, git, there };
}

test('cleanupWorkspace removes the clean worktree of a settled job and keeps its branch', async t => {
  const f = await cleanupLab(t), h = await f.launch('job_done', 'worktree'), path = join(f.root, 'job_done');
  await writeFile(join(path, 'result.txt'), 'work'); await f.git(path, 'add', '.'); await f.git(path, 'commit', '-m', 'agent work');
  const sha = await f.git(path, 'rev-parse', 'HEAD');
  assert.deepEqual(await f.backend.cleanupWorkspace!(h.ref), { removed: false, reason: 'session_not_settled' });
  await h.settle('requested');
  for (const wrong of [{ host: 'foreign' }, { backend: 'paseo' }, { id: 'foreign-session' }, { extra: { tag: 'vl-job_other' } }, { extra: {} }]) {
    assert.equal((await f.backend.cleanupWorkspace!({ ...h.ref, ...wrong })).removed, false, JSON.stringify(wrong));
  }
  // A later launcher process cleans up from the record alone.
  const later = await plugin.create(f.config, f.ctx);
  assert.deepEqual(await later.cleanupWorkspace!(h.ref), { removed: true });
  assert.equal(await f.there('job_done'), false);
  assert.equal(await f.git(f.repo, 'rev-parse', 'refs/heads/launch/job_done'), sha);
  assert.equal((await f.git(f.repo, 'worktree', 'list', '--porcelain')).includes('job_done'), false);
  assert.deepEqual(await later.cleanupWorkspace!(h.ref), { removed: false, reason: 'missing_workspace_metadata' });
});

// Its commit exists nowhere else, and Git calls the outer worktree clean.
async function addSubmodule(f: Awaited<ReturnType<typeof cleanupLab>>, path: string) {
  const sub = join(path, 'sub'); await mkdir(sub); await f.git(sub, 'init', '-b', 'master');
  await writeFile(join(sub, 'only.txt'), 'one\n'); await f.git(sub, 'add', '.'); await f.git(sub, 'commit', '-m', 'only here');
  await f.git(path, 'add', 'sub'); await f.git(path, 'commit', '-m', 'add submodule');
}

for (const [name, reason, change] of [
  ['an untracked file', 'dirty_workspace', async (f, path) => { await writeFile(join(path, 'notes.txt'), 'x'); }],
  ['an untracked file that the Git configuration hides', 'dirty_workspace', async (f, path) => { await writeFile(join(path, 'notes.txt'), 'x'); await f.git(f.repo, 'config', 'status.showUntrackedFiles', 'no'); }],
  ['a changed file', 'dirty_workspace', async (f, path) => { await writeFile(join(path, 'tracked.txt'), 'two\n'); }],
  ['a changed file marked assume-unchanged', 'files_hidden_from_status', async (f, path) => { await writeFile(join(path, 'tracked.txt'), 'two\n'); await f.git(path, 'update-index', '--assume-unchanged', 'tracked.txt'); }],
  ['a changed file marked skip-worktree', 'files_hidden_from_status', async (f, path) => { await writeFile(join(path, 'tracked.txt'), 'two\n'); await f.git(path, 'update-index', '--skip-worktree', 'tracked.txt'); }],
  ['a checked-out submodule', 'submodule_not_empty', async (f, path) => { await addSubmodule(f, path); }],
  ['a change in a submodule that the Git configuration hides', 'dirty_workspace', async (f, path) => { await addSubmodule(f, path); await writeFile(join(path, 'sub', 'only.txt'), 'two\n'); await f.git(f.repo, 'config', 'diff.ignoreSubmodules', 'all'); }],
  ['another branch', 'branch_mismatch', async (f, path) => { await f.git(path, 'switch', '-c', 'elsewhere'); }],
  ['commits on no branch', 'branch_mismatch', async (f, path) => { await f.git(path, 'switch', '--detach'); await f.git(path, 'commit', '--allow-empty', '-m', 'loose'); }],
  ['a deleted branch', 'workspace_unverifiable', async f => { await f.git(f.repo, 'update-ref', '-d', 'refs/heads/launch/job_keep'); }],
  ['a lock', 'removal_failed', async (f, path) => { await f.git(f.repo, 'worktree', 'lock', path); }],
  ['a link in its place', 'workspace_mismatch', async (f, path) => { await rename(path, join(f.dir, 'moved')); await symlink(join(f.dir, 'moved'), path); }],
] as Array<[string, string, (f: Awaited<ReturnType<typeof cleanupLab>>, path: string) => Promise<void>]>) {
  test(`cleanupWorkspace keeps a worktree with ${name}`, async t => {
    const f = await cleanupLab(t), h = await f.launch('job_keep', 'worktree'), path = join(f.root, 'job_keep');
    await h.settle('requested'); await change(f, path);
    assert.deepEqual(await f.backend.cleanupWorkspace!(h.ref), { removed: false, reason, ...(reason === 'removal_failed' ? { path } : {}) });
    assert.equal(await f.there('job_keep'), true);
  });
}

test('cleanupWorkspace does not take a workspace that it cannot reach for a missing one', { skip: process.platform === 'win32' || process.getuid?.() === 0 ? 'no directory is closed for this user' : false }, async t => {
  const f = await cleanupLab(t), h = await f.launch('job_closed', 'worktree'); await h.settle('requested');
  await chmod(f.root, 0o600);
  try { assert.deepEqual(await f.backend.cleanupWorkspace!(h.ref), { removed: false, reason: 'workspace_unverifiable' }); } finally { await chmod(f.root, 0o700); }
  assert.deepEqual(await f.backend.cleanupWorkspace!(h.ref), { removed: true });
});

// Without that proof the agent may still run in the workspace.
for (const [name, state, removed] of [
  ['lost, the end of its process not proved', { phase: 'lost' }, false],
  ['lost, the end of its process proved', { phase: 'lost', exitConfirmed: true }, true],
  ['still at its start', { phase: 'intent' }, false],
] as const) {
  test(`cleanupWorkspace ${removed ? 'removes' : 'keeps'} the clean worktree of a session that is ${name}`, async t => {
    const f = await cleanupLab(t), h = await f.launch('job_state', 'worktree'), key = 'session:vl-job_state';
    await h.settle('requested');
    const { exitConfirmed: _, ...record } = JSON.parse(f.ctx.store.get(key)!);
    f.ctx.store.set(key, JSON.stringify({ ...record, ...state }));
    assert.deepEqual(await f.backend.cleanupWorkspace!(h.ref), removed ? { removed } : { removed, reason: 'session_not_settled' });
    assert.equal(await f.there('job_state'), !removed);
  });
}

test('cleanupWorkspace knows the worktree of a launch whose "git worktree add" failed after it wrote files', async t => {
  const f = await cleanupLab(t), ref = (jobId: string): SessionRef => ({ backend: 'acp', host: 'test-host', id: '', extra: { tag: `vl-${jobId}` } });
  // A checkout hook of the repository that fails leaves a complete one.
  await writeFile(join(f.repo, '.git', 'hooks', 'post-checkout'), '#!/bin/sh\nexit 1\n', { mode: 0o755 });
  await assert.rejects(f.launch('job_hook', 'worktree'), /acp_launch_failed/);
  assert.equal(await f.there('job_hook'), true);
  assert.deepEqual(await f.backend.cleanupWorkspace!(ref('job_hook')), { removed: true });
  assert.equal(await f.there('job_hook'), false); assert.ok(await f.git(f.repo, 'rev-parse', 'refs/heads/launch/job_hook'));
  // Git was stopped before it wrote the files: no longer clean, so it stays.
  const add = (change: (argv: string[]) => string[] | undefined): PluginContext => ({ ...f.ctx, exec: async (argv, opts) => {
    if (!argv.includes('add')) return f.ctx.exec(argv, opts);
    const changed = change(argv); if (changed) await f.ctx.exec(changed, opts);
    return { code: -1, stdout: '', stderr: '' };
  } });
  const spec = f.spec('job_part', 'worktree'), part = await plugin.create(f.config, add(argv => argv.flatMap(a => a === 'add' ? ['add', '--no-checkout'] : [a])));
  await assert.rejects(part.launch(spec, hooks), /acp_launch_failed/);
  assert.deepEqual(await part.cleanupWorkspace!(ref('job_part')), { removed: false, reason: 'dirty_workspace' });
  assert.equal(await f.there('job_part'), true);
  // Nothing was written.
  const none = await plugin.create(f.config, add(() => undefined));
  await assert.rejects(none.launch(f.spec('job_none', 'worktree'), hooks), /acp_launch_failed/);
  assert.deepEqual(await none.cleanupWorkspace!(ref('job_none')), { removed: false, reason: 'missing_workspace_metadata' });
});

test('cleanupWorkspace keeps a worktree while another one lies in an ignored directory of it', async t => {
  const f = await cleanupLab(t), h = await f.launch('job_outer', 'worktree'), path = join(f.root, 'job_outer'), side = join(path, '.worktrees', 'side');
  await h.settle('requested');
  await writeFile(join(f.repo, '.git', 'info', 'exclude'), '.worktrees/\n'); await f.git(path, 'worktree', 'add', '-b', 'side', side);
  await writeFile(join(side, 'tracked.txt'), 'changed\n'); await writeFile(join(side, 'new.txt'), 'uncommitted\n');
  assert.equal(await f.git(path, 'status', '--porcelain'), '');
  assert.deepEqual(await f.backend.cleanupWorkspace!(h.ref), { removed: false, reason: 'nested_repository' });
  assert.equal(await readFile(join(side, 'tracked.txt'), 'utf8'), 'changed\n'); assert.equal(await readFile(join(side, 'new.txt'), 'utf8'), 'uncommitted\n');
  await f.git(f.repo, 'worktree', 'remove', '--force', side);
  assert.deepEqual(await f.backend.cleanupWorkspace!(h.ref), { removed: true });
  assert.equal(await f.there('job_outer'), false);
});

test('cleanupWorkspace removes a clean sparse worktree, whose absent files carry the skip-worktree mark', async t => {
  const f = await cleanupLab(t);
  await mkdir(join(f.repo, 'extra')); await writeFile(join(f.repo, 'extra', 'large.txt'), 'x'); await f.git(f.repo, 'add', '.'); await f.git(f.repo, 'commit', '-m', 'more');
  const h = await f.launch('job_sparse', 'worktree'), path = join(f.root, 'job_sparse'); await h.settle('requested');
  await f.git(path, 'sparse-checkout', 'init', '--cone');
  assert.match(await f.git(path, 'ls-files', '-v'), /^S extra\/large\.txt$/m);
  assert.deepEqual(await f.backend.cleanupWorkspace!(h.ref), { removed: true });
});

const latin = { skip: process.platform !== 'linux' ? 'the file system takes no such name' : false };
test('cleanupWorkspace removes a clean sparse worktree that leaves out names that are not UTF-8', latin, async t => {
  const f = await cleanupLab(t), e9 = Buffer.from([0xe9]), extra = join(f.repo, 'extra'), dir = Buffer.concat([Buffer.from(join(f.repo, 'd')), e9]);
  await mkdir(extra); await writeFile(Buffer.concat([Buffer.from(join(extra, 'caf')), e9]), 'x');
  await mkdir(dir); await writeFile(Buffer.concat([dir, Buffer.from('/plain.txt')]), 'x'); await f.git(f.repo, 'add', '.'); await f.git(f.repo, 'commit', '-m', 'more');
  const h = await f.launch('job_sparse', 'worktree'), path = join(f.root, 'job_sparse'); await h.settle('requested');
  await f.git(path, 'sparse-checkout', 'init', '--cone');
  assert.equal((await f.git(path, 'ls-files', '-v')).split('\n').filter(line => line.startsWith('S ')).length, 2);
  assert.deepEqual(await f.backend.cleanupWorkspace!(h.ref), { removed: true });
});

test('a launch refuses a directory that is there already, and cleanup keeps it', async t => {
  const f = await cleanupLab(t), path = join(f.root, 'job_there');
  await mkdir(f.root); await f.git(f.repo, 'worktree', 'add', '-b', 'launch/job_there', path); await writeFile(join(f.repo, '.git', 'info', 'exclude'), 'result.txt\n'); await writeFile(join(path, 'result.txt'), 'result\n');
  await assert.rejects(f.launch('job_there', 'worktree'), /acp_launch_failed/);
  const removed = await f.backend.cleanupWorkspace!({ backend: 'acp', host: 'test-host', id: '', extra: { tag: 'vl-job_there' } });
  assert.equal(removed.removed, false); assert.equal(await readFile(join(path, 'result.txt'), 'utf8'), 'result\n');
});

test('cleanupWorkspace keeps a worktree with a changed file marked skip-worktree whose name is not UTF-8', latin, async t => {
  const f = await cleanupLab(t), h = await f.launch('job_latin', 'worktree'), path = join(f.root, 'job_latin'), name = Buffer.concat([Buffer.from(join(path, 'caf')), Buffer.from([0xe9])]);
  await writeFile(name, 'one\n'); await f.git(path, 'add', '.'); await f.git(path, 'commit', '-m', 'latin'); await h.settle('requested');
  await f.git(path, 'config', 'alias.marklatin', `!git update-index --skip-worktree "$(printf 'caf\\351')" #`); await f.git(path, 'marklatin'); await writeFile(name, 'two\n');
  assert.equal(await f.git(path, 'status', '--porcelain'), '');
  assert.deepEqual(await f.backend.cleanupWorkspace!(h.ref), { removed: false, reason: 'files_hidden_from_status' });
  assert.equal(await readFile(name, 'utf8'), 'two\n');
});

test('cleanupWorkspace keeps a worktree with a changed file marked skip-worktree, whatever its name', { skip: process.platform === 'win32' ? 'the file system takes no such names' : false }, async t => {
  for (const [i, name] of ['tab\there', 'line\nbreak', '"quoted"', 'back\\slash \\303', 'caf\u00e9 \u{1f600}', 'zz ends with a space '].entries()) {
    const f = await cleanupLab(t), job = `job_name${i}`, h = await f.launch(job, 'worktree'), path = join(f.root, job), file = join(path, name);
    await writeFile(file, 'one\n'); await f.git(path, 'add', '.'); await f.git(path, 'commit', '-m', 'name'); await h.settle('requested');
    await f.git(path, 'update-index', '--skip-worktree', '--', name); await writeFile(file, 'two\n');
    assert.equal(await f.git(path, 'status', '--porcelain'), '');
    assert.deepEqual(await f.backend.cleanupWorkspace!(h.ref), { removed: false, reason: 'files_hidden_from_status' }, JSON.stringify(name));
    await unlink(file); assert.deepEqual(await f.backend.cleanupWorkspace!(h.ref), { removed: true }, JSON.stringify(name) + ' is absent');
  }
});

test('cleanupWorkspace runs no program that the repository names for the file monitor, and no hook', async t => {
  const f = await cleanupLab(t), h = await f.launch('job_monitor', 'worktree'), path = join(f.root, 'job_monitor'), ran = async () => (await readdir(f.dir)).includes('monitor-ran');
  await h.settle('requested');
  await f.git(f.repo, 'config', 'core.fsmonitor', 'echo >>../../monitor-ran; :');
  await f.git(path, 'status'); assert.equal(await ran(), true, 'Git runs it by itself'); await unlink(join(f.dir, 'monitor-ran'));
  const exec = f.ctx.exec, calls: string[][] = []; f.ctx.exec = (argv, opts) => { calls.push(argv); return exec(argv, opts); };
  assert.deepEqual(await f.backend.cleanupWorkspace!(h.ref), { removed: true });
  assert.equal(await ran(), false);
  assert.deepEqual(calls.filter(argv => !argv.includes('core.hooksPath=/dev/null')), []);
});

test('a removal that failed is reported with its path, also when the launcher ended meanwhile, and is tried again once the worktree is clean', async t => {
  const f = await cleanupLab(t), h = await f.launch('job_part', 'worktree'), path = join(f.root, 'job_part'), exec = f.ctx.exec; await h.settle('requested');
  const limits = new Set<number>(), set = f.ctx.store.set; let stop: () => { code: number; stdout: string; stderr: string } = () => ({ code: -1, stdout: '', stderr: '' });
  // Git deletes a file and is then stopped.
  f.ctx.exec = async (argv, opts) => {
    if (!argv.includes('remove')) return exec(argv, opts);
    limits.add(opts.timeoutMs); await unlink(join(path, 'tracked.txt')); return stop();
  };
  const left = { removed: false, reason: 'removal_failed', path };
  assert.deepEqual(await f.backend.cleanupWorkspace!(h.ref), left);
  assert.deepEqual([...limits], [600000]);
  await f.git(path, 'restore', 'tracked.txt');
  // The launcher itself ends while Git deletes: from there on it runs and saves nothing.
  stop = () => { f.ctx.exec = f.ctx.store.set = () => { throw new Error('launcher stopped'); }; throw new Error('launcher stopped'); };
  await f.backend.cleanupWorkspace!(h.ref);
  f.ctx.exec = exec; f.ctx.store.set = set;
  const later = await plugin.create(f.config, f.ctx);
  assert.deepEqual(await later.cleanupWorkspace!(h.ref), left);
  await f.git(path, 'restore', 'tracked.txt');
  assert.deepEqual(await later.cleanupWorkspace!(h.ref), { removed: true });
  assert.deepEqual(await later.cleanupWorkspace!(h.ref), { removed: false, reason: 'missing_workspace_metadata' });
});

for (const mode of ['worktree', 'temp'] as const) for (const below of [[], ['ignored', 'data']]) {
  test(`cleanupWorkspace keeps a ${mode} workspace with a mount ${below.length ? 'below' : 'at'} it, and looks for one before it touches anything there`, async t => {
    const f = await cleanupLab(t), h = await f.launch('job_mount', mode), path = join(f.root, 'job_mount'), exec = f.ctx.exec, calls: string[][] = []; await h.settle('requested');
    const mounts = [join(path, ...below)], touched = standInMounts(t, mounts); f.ctx.exec = (argv, opts) => { calls.push(argv); return exec(argv, opts); };
    const kept = { removed: false, reason: 'mounted_directory' };
    assert.deepEqual(await f.backend.cleanupWorkspace!(h.ref), kept); assert.deepEqual([calls, touched(path)], [[], []]);
    // By hand, "removal_failed" would tell a person to delete what is left.
    f.ctx.store.set('session:vl-job_mount', JSON.stringify({ ...JSON.parse(f.ctx.store.get('session:vl-job_mount')!), removing: true }));
    assert.deepEqual(await f.backend.cleanupWorkspace!(h.ref), kept, 'also after a removal that failed');
    if (mode === 'worktree') { mounts[0] = join(await realpath(join(f.repo, '.git', 'worktrees', 'job_mount')), 'data'); assert.deepEqual(await f.backend.cleanupWorkspace!(h.ref), kept, 'its own Git directory'); }
    mounts.pop(); assert.deepEqual(await f.backend.cleanupWorkspace!(h.ref), { removed: true });
  });
}

test('cleanupWorkspace never touches a project root, another workspace root or a temporary directory with files', async t => {
  const f = await cleanupLab(t);
  const project = await f.launch('job_root', 'project-root'), tree = await f.launch('job_tree', 'worktree'), full = await f.launch('job_full', 'temp'), empty = await f.launch('job_empty', 'temp');
  await writeFile(join(f.root, 'job_full', 'report.txt'), 'output');
  for (const h of [project, tree, full, empty]) await h.settle('requested');
  assert.deepEqual(await f.backend.cleanupWorkspace!(project.ref), { removed: false, reason: 'project_root_retained' });
  assert.equal(await readFile(join(f.repo, 'tracked.txt'), 'utf8'), 'one\n');
  const moved = await plugin.create({ ...f.config, workspace_root: join(f.dir, 'other') }, f.ctx);
  assert.deepEqual(await moved.cleanupWorkspace!(tree.ref), { removed: false, reason: 'workspace_mismatch' });
  assert.deepEqual(await f.backend.cleanupWorkspace!(full.ref), { removed: false, reason: 'temp_workspace_not_empty', path: join(f.root, 'job_full') });
  assert.equal(await readFile(join(f.root, 'job_full', 'report.txt'), 'utf8'), 'output');
  const path = join(f.root, 'job_empty'), elsewhere = join(f.dir, 'elsewhere');
  await rename(path, elsewhere); await symlink(elsewhere, path);
  assert.deepEqual(await f.backend.cleanupWorkspace!(empty.ref), { removed: false, reason: 'workspace_mismatch' });
  await unlink(path); await rename(elsewhere, path);
  assert.deepEqual(await f.backend.cleanupWorkspace!(empty.ref), { removed: true });
  assert.deepEqual((await readdir(f.root)).sort(), ['job_full', 'job_tree']);
});

test('the sweep reclaims ACP workspaces after retention, also after a failed launch and beside a session an earlier launcher left open', async t => {
  const f = await cleanupLab(t), { ledger, clock, log } = f;
  const outbox = createOutbox({ ledger, clock, log, hub: { async send() { throw new Error('no hub'); }, async receipt() {} } }), jobs = createJobReporter({ ledger, outbox });
  const cfg = parseConfig({ host: 'test-host', hub: { url: 'http://127.0.0.1:9', credential_file: '/synthetic' }, state_dir: f.dir, backends: [], projects: {} });
  const deps: LaunchDeps = { ledger, jobs, backends: new Map([['acp', f.backend]]), hooks: () => hooks, clock, log, host: 'test-host', cfg,
    projects: job => job.project === 'temporary' ? { alias: 'temporary', repoRoot: '', baseRef: '', scratch: true } : { alias: 'repo', repoRoot: f.repo, baseRef: 'master' } };
  const start = async (jobId: string, preset: string, project = 'repo') => {
    ledger.createJob({ jobId, threadId: `thr_${jobId}`, launchMessageId: 'msg_launch', requester: 'peer_parent', policyKey: 'default', backend: 'acp', preset, permissionMode: 'ask', project, title: 'Cleanup', instructions: 'synthetic',
      input: { backend: 'acp', project, preset, permission_mode: 'ask', ...(project === 'temporary' ? { workspace_mode: 'temp' as const } : {}) }, tag: `vl-${jobId}`, state: 'accepted', sessionRef: null, sessionKind: null, turnCursor: null, branch: null, workspace: null,
      lastActivityAt: clock.now(), parkedAt: null, deadlineAt: clock.now() + DAY, createdAt: clock.now() });
    let done = false; const pending = startLaunch(ledger.job(jobId)!, deps).finally(() => { done = true; });
    while (!done) { await new Promise(resolve => setTimeout(resolve, 5)); clock.advance(30000); }
    const result = await pending; if (result.ok) f.handles.push(result.handle); return result;
  };
  for (const [jobId, project] of [['job_tree', 'repo'], ['job_full', 'temporary'], ['job_empty', 'temporary']] as const) {
    const r = await start(jobId, 'hold', project); assert.ok(r.ok, jobId);
    if (jobId === 'job_full') await writeFile(join(f.root, jobId, 'report.txt'), 'output');
    await r.handle.settle('requested'); jobs.report(jobId, 'succeeded');
  }
  assert.equal((await start('job_failed', 'refused')).ok, false);
  assert.equal((await start('job_failed_temp', 'refused', 'temporary')).ok, false); await writeFile(join(f.root, 'job_failed_temp', 'out.txt'), 'output');
  assert.ok((await start('job_open', 'hold')).ok);
  assert.deepEqual((await readdir(f.root)).sort(), ['job_empty', 'job_failed', 'job_failed_temp', 'job_full', 'job_open', 'job_tree']);
  // A new launcher process: the open session belongs to the old one, so listOwned cannot answer.
  const later = await plugin.create(f.config, f.ctx); await assert.rejects(later.listOwned(), /ownership_unknown/);
  const sweepDeps = { ...deps, backends: new Map([['acp', later]]), graceMs: DAY, retentionMs: 7 * DAY, firstSeen: ledger.kv('sweep') };
  assert.deepEqual((await sweep(sweepDeps)).workspacesRemoved, []);
  clock.advance(7 * DAY + 1);
  const report = await sweep(sweepDeps);
  assert.deepEqual(report.workspacesRemoved.sort(), [join(f.root, 'job_empty'), join(f.root, 'job_tree'), 'vl-job_failed'].sort());
  assert.ok(report.skipped.some(s => s.reason === 'unreachable' && !s.ref));
  await sweep(sweepDeps);
  assert.deepEqual((await readdir(f.root)).sort(), ['job_failed_temp', 'job_full', 'job_open']);
  for (const jobId of ['job_tree', 'job_failed']) assert.ok(await f.git(f.repo, 'rev-parse', `refs/heads/launch/${jobId}`));
  assert.deepEqual(log.entries.filter(e => e.meta?.path !== undefined).map(e => e.meta), ['job_full', 'job_failed_temp'].map(jobId => ({ jobId, path: join(f.root, jobId) })), 'the log names each kept directory once');
});

test('a settle ends the agent also when its branch is renamed and the .git of its workspace is gone', async t => {
  const f = await cleanupLab(t), h = await f.launch('job_renamed', 'worktree'), path = join(f.root, 'job_renamed');
  await f.git(path, 'branch', '-m', 'better-name'); await rm(join(path, '.git'));
  assert.equal((await h.settle('requested')).workspaceKept, true); assert.deepEqual(h.state(), { kind: 'ended', reason: 'settled', resumable: false });
});
