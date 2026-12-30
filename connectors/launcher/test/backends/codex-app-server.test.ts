import test from 'node:test';
import type { TestContext } from 'node:test';
import assert from 'node:assert/strict';
import { execFile } from 'node:child_process';
import { createHash } from 'node:crypto';
import fsPromises, { chmod, mkdtemp, mkdir, readFile, realpath, writeFile, rm, stat, lstat, readlink, symlink } from 'node:fs/promises';
import { syncBuiltinESMExports } from 'node:module';
import { join } from 'node:path';
import { DatabaseSync } from 'node:sqlite';
import { fileURLToPath } from 'node:url';
import { setFlagsFromString } from 'node:v8';
import { runInNewContext } from 'node:vm';
import plugin, { archivedRefusal } from '../../src/backends/codex-app-server/index.ts';
import type { CodexConfig } from '../../src/backends/codex-app-server/index.ts';
import { CodexRpcError, openCodexRpc, readInTurn } from '../../src/backends/codex-app-server/rpc.ts';
import { openLedger } from '../../src/ledger.ts';
import { parseConfig } from '../../src/config.ts';
import { createOutbox } from '../../src/outbox.ts';
import type { Outbox } from '../../src/outbox.ts';
import { createJobReporter } from '../../src/jobs.ts';
import { startLaunch } from '../../src/launch.ts';
import type { LaunchDeps } from '../../src/launch.ts';
import { reattachAll, retryPending } from '../../src/reattach.ts';
import { sweep } from '../../src/sweep.ts';
import { createParentBridge } from '../../src/parent-bridge.ts';
import { createLane } from '../../src/session.ts';
import { createUploadGate } from '../../src/uploads.ts';
import { parseQuestion } from '../../src/contract/metadata.ts';
import { routeApproval } from '../../src/policy.ts';
import type { Directory } from '../../src/directory.ts';
import { OWNED_LAUNCH_REFUSAL, SessionKept, SessionRefused, SettleUnfinished } from '../../src/backend.ts';
import type { LaunchPermission } from '../../src/backend.ts';
import type { SessionRef, SettleMode } from '../../src/backend.ts';
import type { SendRequest } from '../../../hub-client/src/wire.ts';
import { threadDelivery } from '../fixtures.ts';
import { assertFirstTurnKept, endBehindFirstTurn, failWrites, harness, launch, launched, message, settle, until, REQUESTER, T0 } from '../daemon-harness.ts';
import type { LaunchSpec, PluginContext, SessionHooks, SessionHandle, TurnCursor, TurnInput, PermissionMode, PermissionRequest, AgentQuestion } from '../../src/backend.ts';
import { fakeClock, memoryLog } from '../../../hub-client/testing/fixtures.ts';
import { startFakeNativeCodex } from '../fake-native-codex.ts';
import { standInMounts } from '../fixtures/mounts.ts';

const timeout = { timeout: 10000 };
const input = (ids = ['delivery-1', 'delivery-2']): TurnInput => ({ items: ids.map((deliveryId, i) => ({
  deliveryId, messageId: `message-${i}`, from: 'peer-requester', text: `Follow-up ${i}`, attachments: [],
})) });
const final = (text: string) => ({ type: 'agentMessage', phase: 'final_answer', text });
/** All that a resume may send: never a model, an effort, an approval policy or a sandbox mode. */
const resumeParams = (threadId: string, mode: PermissionMode = 'ask') => ({ threadId, excludeTurns: true, ...(mode === 'ask' || mode === 'auto' ?
  { config: { sandbox_workspace_write: { writable_roots: [], network_access: false, exclude_slash_tmp: true, exclude_tmpdir_env_var: true } } } : {}) });
/** Codex announces a change with its files. The approval request names only the item. */
const fileChange = (id: string, path: string) => ({ id, type: 'fileChange', status: 'inProgress', changes: [{ path, kind: { type: 'update' }, diff: '+x' }] });

async function persistentScratchRoot(t: TestContext) {
  const root = await mkdtemp(join(fileURLToPath(new URL('../../', import.meta.url)), '.native-scratch-'));
  t.after(() => rm(root, { recursive: true, force: true }));
  return root;
}

async function fixture(t: TestContext) {
  const dir = await mkdtemp('/tmp/vl-native-');
  let fake: Awaited<ReturnType<typeof startFakeNativeCodex>> | undefined;
  t.after(async () => { await fake?.close(); await rm(dir, { recursive: true, force: true }); });
  fake = await startFakeNativeCodex(dir);
  const daemon = fake, repo = join(dir, 'repo'), workspaceRoot = join(dir, 'worktrees');
  await mkdir(repo);
  const calls: string[][] = [];
  const exec: PluginContext['exec'] = async (argv, opts) => {
    assert.equal(argv[0], 'git', 'the backend must never launch a Codex process');
    calls.push([...argv]);
    return new Promise((resolve, reject) => {
      execFile(argv[0], argv.slice(1), { timeout: opts.timeoutMs, signal: opts.signal, maxBuffer: 1024 * 1024,
        env: { PATH: process.env.PATH, HOME: daemon.home, GIT_CONFIG_NOSYSTEM: '1', GIT_CONFIG_GLOBAL: '/dev/null',
          GIT_AUTHOR_NAME: 'Native test', GIT_AUTHOR_EMAIL: 'native@example.invalid',
          GIT_COMMITTER_NAME: 'Native test', GIT_COMMITTER_EMAIL: 'native@example.invalid', ...opts.env },
      }, (error, stdout, stderr) => {
        if (error && typeof error.code !== 'number') { reject(error); return; }
        resolve({ code: error?.code as number ?? 0, stdout, stderr });
      });
    });
  };
  async function git(...args: string[]) {
    const result = await exec(['git', ...args], { timeoutMs: 5000 });
    assert.equal(result.code, 0, result.stderr);
    return result.stdout.trim();
  }
  await git('init', '-b', 'base', repo);
  await writeFile(join(repo, 'tracked.txt'), 'base contents\n');
  await git('-C', repo, 'add', 'tracked.txt');
  await git('-C', repo, 'commit', '-m', 'isolated baseline');
  const head = await git('-C', repo, 'rev-parse', 'HEAD');
  calls.length = 0;
  const store = new Map<string, string>(), clock = fakeClock(Date.parse('2026-11-08T00:00:00Z')), log = memoryLog();
  const permissions: PermissionRequest[] = [], questions: AgentQuestion[] = [];
  const hooks: SessionHooks = {
    onEvent() {},
    async onPermissionRequest(req) { permissions.push(req); return { optionId: 'accept', decidedBy: 'peer-requester' }; },
    async onQuestion(q) { questions.push(q); return { answers: { choice: 'Blue' }, answeredBy: 'peer-requester' }; },
  };
  const ctx: PluginContext = { host: 'native-test-host', log, exec, now: () => new Date(clock.now()),
    sleep: (ms, signal) => clock.sleep(ms, signal), redact: value => value,
    checkRoute: async () => { throw new Error('native backend must not inspect routes'); },
    readSecretFile: async () => { throw new Error('native backend must not read credentials'); },
    store: { get: key => store.get(key), set: (key, value) => { store.set(key, value); },
      delete: key => { store.delete(key); }, keys: (prefix = '') => [...store.keys()].filter(key => key.startsWith(prefix)) },
  };
  const config: CodexConfig = { codex_home: daemon.home, workspace_root: workspaceRoot, poll_ms: 100,
    presets: { inherited: {}, explicit: { model: 'explicit-model', effort: 'high' } } };
  const spec = (suffix = 'native', overrides: Partial<LaunchSpec> = {}): LaunchSpec => ({
    jobId: `job_${suffix}`, tag: `vl-job_${suffix}`, branch: `launch/job_${suffix}`,
    title: `vl-job_${suffix} regression task`, prompt: 'Implement the requested fix.\nKeep the regression covered.',
    project: { alias: 'isolated', repoRoot: repo, baseRef: 'base' }, preset: 'inherited', permissionMode: 'ask',
    attachments: [], env: {}, ...overrides,
  });
  const create = () => plugin.create(config, ctx);
  const methods = (method: string) => daemon.requests.filter(request => request.method === method);
  const owned = (tag = spec().tag) => JSON.parse(store.get('session:' + tag)!);
  async function restart(handle: SessionHandle, nextHooks = hooks) {
    daemon.disconnect();
    const backend = await create(), result = await backend.reattach(handle.ref, nextHooks);
    assert.notEqual(result.found, 'none');
    if (result.found === 'none') throw new Error('owned session missing');
    return { backend, handle: result.handle };
  }
  return { dir, daemon, repo, workspaceRoot, calls, git, head, store, clock, log, hooks, permissions, questions,
    ctx, config, spec, create, methods, owned, restart };
}

async function take(handle: SessionHandle, count: number, after?: TurnCursor) {
  const iterator = handle.turns(after)[Symbol.asyncIterator]();
  const rows: { cursor: TurnCursor; event: import('../../src/backend.ts').TurnEvent }[] = [];
  try {
    for (let i = 0; i < count; i++) {
      const row = await iterator.next();
      assert.equal(row.done, false); assert.ok(row.value); rows.push(row.value);
    }
  } finally { await iterator.return?.(); }
  return rows;
}

test('native launch uses a private socket, real isolated worktree, branch, title and initial prompt', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), spec = f.spec(), backend = await f.create(), handle = await backend.launch(spec, f.hooks);
  assert.equal((await lstat(f.daemon.socketPath)).isSymbolicLink(), true);
  assert.equal(await readlink(f.daemon.socketPath), f.daemon.target);
  assert.equal((await stat(join(f.dir, 'd'))).mode & 0o777, 0o700);
  assert.deepEqual(f.daemon.paths, ['/']);
  assert.deepEqual(f.daemon.requests.slice(0, 2).map(r => r.method), ['initialize', 'initialized']);
  assert.equal(f.methods('initialize')[0].params.capabilities.experimentalApi, true);
  const workspace = join(f.workspaceRoot, spec.jobId);
  assert.equal(handle.ref.extra?.workspace, workspace);
  assert.equal(handle.ref.extra?.codex_home, f.daemon.home);
  assert.equal(handle.ref.extra?.tag, spec.tag);
  assert.equal(await f.git('-C', workspace, 'branch', '--show-current'), spec.branch);
  assert.equal(await f.git('-C', f.repo, 'branch', '--show-current'), 'base');
  assert.equal(await f.git('-C', workspace, 'rev-parse', 'HEAD'), f.head);
  await writeFile(join(workspace, 'tracked.txt'), 'isolated worktree edit\n');
  assert.equal(await readFile(join(f.repo, 'tracked.txt'), 'utf8'), 'base contents\n');
  assert.equal(f.methods('thread/start')[0].params.cwd, workspace);
  assert.deepEqual(f.methods('thread/start')[0].params.runtimeWorkspaceRoots, [workspace]);
  assert.equal(f.methods('thread/start')[0].params.ephemeral, false);
  assert.deepEqual(f.methods('thread/name/set')[0].params, { threadId: handle.ref.id, name: spec.title });
  assert.deepEqual(f.methods('turn/start')[0].params, { threadId: handle.ref.id,
    clientUserMessageId: spec.tag + '-initial', input: [{ type: 'text', text: spec.prompt }] });
  assert.equal(f.owned().initialSent, true);
  assert.equal(handle.state().kind, 'turn_running');
  assert.deepEqual(await backend.health(), { ok: true, version: '0.166.0' });
});

test('all spawn modes send explicit native policy while inherited model configuration is omitted', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create();
  const configText = 'model = "home-configured-model"\nmodel_reasoning_effort = "medium"\n';
  await writeFile(join(f.daemon.home, 'config.toml'), configText);
  const cases: [PermissionMode, string, string, string][] = [
    ['read-only', 'read-only', 'never', 'user'], ['ask', 'workspace-write', 'on-request', 'user'],
    ['auto', 'workspace-write', 'on-request', 'auto_review'], ['full-access', 'danger-full-access', 'never', 'user'],
  ];
  for (const [mode, sandbox, approvalPolicy, approvalsReviewer] of cases) {
    await backend.launch(f.spec(mode.replaceAll('-', '_'), { permissionMode: mode }), f.hooks);
    const params = f.methods('thread/start').at(-1)!.params;
    assert.equal(params.sandbox, sandbox); assert.equal(params.approvalPolicy, approvalPolicy);
    assert.equal(params.approvalsReviewer, approvalsReviewer);
    for (const key of ['model', 'modelProvider', 'effort']) assert.equal(Object.hasOwn(params, key), false, key);
    assert.equal(Object.hasOwn(params.config ?? {}, 'model_reasoning_effort'), false);
  }
  assert.equal(await readFile(join(f.daemon.home, 'config.toml'), 'utf8'), configText);
  await backend.launch(f.spec('explicit', { preset: 'explicit' }), f.hooks);
  const explicit = f.methods('thread/start').at(-1)!.params;
  assert.equal(explicit.model, 'explicit-model'); assert.equal(explicit.config.model_reasoning_effort, 'high');
  assert.deepEqual((await backend.capabilities()).permissionModes, cases.map(row => row[0]));
});

test('project-root launches in the exact existing cwd and branch, and cleanup always retains that root', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create(), spec = f.spec('root', { workspaceMode: 'project-root' });
  await writeFile(join(f.repo, 'tracked.txt'), 'existing project edit\n');
  const handle = await backend.launch(spec, f.hooks), launchCalls = [...f.calls];
  assert.equal(handle.ref.extra?.workspace, f.repo);
  assert.equal(handle.ref.extra?.workspace_mode, 'project-root');
  assert.equal(handle.ref.extra?.branch, 'base');
  assert.equal(f.owned(spec.tag).branch, 'base');
  assert.equal(f.methods('thread/start')[0].params.cwd, f.repo);
  assert.deepEqual(f.methods('thread/start')[0].params.runtimeWorkspaceRoots, [f.repo]);
  assert.equal(launchCalls.some(argv => argv.some(arg => ['worktree', 'init', 'checkout', 'switch', 'commit'].includes(arg))), false);
  assert.equal(await f.git('-C', f.repo, 'branch', '--show-current'), 'base');
  assert.equal(await f.git('-C', f.repo, 'rev-parse', 'HEAD'), f.head);
  assert.equal(await readFile(join(f.repo, 'tracked.txt'), 'utf8'), 'existing project edit\n');
  assert.ok(backend.cleanupWorkspace);
  assert.deepEqual(await backend.cleanupWorkspace(handle.ref), { removed: false, reason: 'project_root_retained' });
  const settled = await handle.settle('requested');
  assert.equal(settled.branch, 'base'); assert.equal(settled.workspaceKept, true);
  await f.git('-C', f.repo, 'restore', 'tracked.txt');
  assert.deepEqual(await backend.cleanupWorkspace(handle.ref), { removed: false, reason: 'project_root_retained' });
  assert.equal((await stat(join(f.repo, '.git'))).isDirectory(), true);
  assert.equal(await f.git('-C', f.repo, 'branch', '--show-current'), 'base');
  assert.equal(await readFile(join(f.repo, 'tracked.txt'), 'utf8'), 'base contents\n');
  await assert.rejects(stat(f.workspaceRoot), { code: 'ENOENT' });
});

test('temp with temporary alias creates a fresh Git repo and empty initial commit on its own branch', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t);
  f.config.workspace_root = await persistentScratchRoot(t);
  const backend = await f.create();
  const spec = f.spec('temporary', { workspaceMode: 'temp',
    project: { alias: 'temporary', repoRoot: f.repo, baseRef: 'unused-base-ref', scratch: true } });
  const handle = await backend.launch(spec, f.hooks), workspace = join(f.config.workspace_root, spec.jobId);
  assert.deepEqual((await backend.capabilities()).workspaceModes, ['worktree', 'project-root', 'temp']);
  assert.equal(handle.ref.extra?.workspace, workspace);
  assert.equal(handle.ref.extra?.workspace_mode, 'temp');
  assert.equal(handle.ref.extra?.branch, spec.branch);
  assert.equal(f.methods('thread/start')[0].params.cwd, workspace);
  assert.deepEqual(f.methods('thread/start')[0].params.runtimeWorkspaceRoots, [workspace]);
  assert.equal((await stat(join(workspace, '.git'))).isDirectory(), true);
  assert.equal(await f.git('-C', workspace, 'rev-parse', '--show-toplevel'), workspace);
  assert.equal(await f.git('-C', workspace, 'branch', '--show-current'), spec.branch);
  assert.equal(await f.git('-C', workspace, 'rev-list', '--count', 'HEAD'), '1');
  assert.equal(await f.git('-C', workspace, 'ls-tree', '-r', '--name-only', 'HEAD'), '');
  assert.equal(await f.git('-C', workspace, 'status', '--porcelain'), '');
  assert.notEqual(await f.git('-C', workspace, 'rev-parse', 'HEAD'), f.head);
  await assert.rejects(stat(join(workspace, 'tracked.txt')), { code: 'ENOENT' });
  assert.equal(await f.git('-C', f.repo, 'branch', '--show-current'), 'base');
  assert.equal(await f.git('-C', f.repo, 'branch', '--list', spec.branch), '');
  assert.equal(await readFile(join(f.repo, 'tracked.txt'), 'utf8'), 'base contents\n');
  const resumed = await f.restart(handle);
  assert.equal(resumed.handle.ref.extra?.workspace_mode, 'temp');
  await resumed.handle.settle('requested');
  assert.ok(resumed.backend.cleanupWorkspace);
  assert.deepEqual(await resumed.backend.cleanupWorkspace(resumed.handle.ref), { removed: true });
  await assert.rejects(stat(workspace), { code: 'ENOENT' });
  assert.equal(await f.git('-C', f.repo, 'rev-parse', 'HEAD'), f.head);
});

test('cleanup keeps a worktree while another one lies in an ignored directory of it', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create(), handle = await backend.launch(f.spec('outer'), f.hooks);
  const workspace = String(handle.ref.extra!.workspace), side = join(workspace, '.worktrees', 'side');
  await writeFile(join(f.repo, '.git', 'info', 'exclude'), '.worktrees/\n');
  await f.git('-C', workspace, 'worktree', 'add', '-b', 'side', side);
  await writeFile(join(side, 'tracked.txt'), 'changed\n'); await writeFile(join(side, 'new.txt'), 'uncommitted\n');
  await handle.settle('requested'); assert.ok(backend.cleanupWorkspace);
  assert.deepEqual(await backend.cleanupWorkspace(handle.ref), { removed: false, reason: 'nested_repository' });
  assert.equal(await readFile(join(side, 'tracked.txt'), 'utf8'), 'changed\n'); assert.equal(await readFile(join(side, 'new.txt'), 'utf8'), 'uncommitted\n');
  await f.git('-C', workspace, 'worktree', 'remove', '--force', side);
  assert.deepEqual(await backend.cleanupWorkspace(handle.ref), { removed: true });
  await assert.rejects(stat(workspace), { code: 'ENOENT' });
});

test('cleanup keeps a worktree with work that "git status" does not show', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create(), handle = await backend.launch(f.spec('hidden'), f.hooks);
  const workspace = String(handle.ref.extra!.workspace), clean = () => backend.cleanupWorkspace!(handle.ref);
  await handle.settle('requested');
  await f.git('-C', workspace, 'config', 'status.showUntrackedFiles', 'no'); await writeFile(join(workspace, 'new.txt'), 'uncommitted\n');
  assert.equal(await f.git('-C', workspace, 'status', '--porcelain'), '');
  assert.deepEqual(await clean(), { removed: false, reason: 'dirty_workspace' });
  await rm(join(workspace, 'new.txt')); await f.git('-C', workspace, 'update-index', '--assume-unchanged', 'tracked.txt'); await writeFile(join(workspace, 'tracked.txt'), 'changed\n');
  assert.equal(await f.git('-C', workspace, 'status', '--porcelain'), '');
  assert.deepEqual(await clean(), { removed: false, reason: 'files_hidden_from_status' });
  assert.equal(await readFile(join(workspace, 'tracked.txt'), 'utf8'), 'changed\n');
  await f.git('-C', workspace, 'update-index', '--no-assume-unchanged', 'tracked.txt'); await f.git('-C', workspace, 'checkout', '--', 'tracked.txt');
  assert.deepEqual(await clean(), { removed: true });
});

test('a removal gets ten minutes, and one that fails is reported with its path', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create(), handle = await backend.launch(f.spec('locked'), f.hooks), path = String(handle.ref.extra!.workspace);
  await handle.settle('requested'); await f.git('-C', f.repo, 'worktree', 'lock', path);
  const exec = f.ctx.exec, limits: number[] = []; f.ctx.exec = (argv, opts) => { if (argv.includes('remove')) limits.push(opts.timeoutMs); return exec(argv, opts); };
  assert.deepEqual(await backend.cleanupWorkspace!(handle.ref), { removed: false, reason: 'removal_failed', path });
  assert.deepEqual(limits, [600000]);
  await f.git('-C', f.repo, 'worktree', 'unlock', path); assert.deepEqual(await backend.cleanupWorkspace!(handle.ref), { removed: true });
});

for (const mode of ['worktree', 'temp'] as const) {
  test(`cleanup keeps a ${mode} workspace with a mount at or below it, and looks for one before it touches anything there`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const f = await fixture(t); if (mode === 'temp') f.config.workspace_root = await persistentScratchRoot(t);
    const backend = await f.create(), handle = await backend.launch(f.spec('mount', mode === 'temp' ? { workspaceMode: 'temp', project: { alias: 'temporary', repoRoot: f.repo, baseRef: 'unused-base-ref', scratch: true } } : {}), f.hooks);
    const path = String(handle.ref.extra!.workspace); await handle.settle('requested');
    const mounts = [path], touched = standInMounts(t, mounts); f.calls.length = 0;
    for (const at of [path, join(path, '.git', 'data')]) {
      mounts[0] = at; assert.deepEqual(await backend.cleanupWorkspace!(handle.ref), { removed: false, reason: 'mounted_directory' }); assert.deepEqual([f.calls, touched(path)], [[], []]);
    }
    if (mode === 'worktree') { mounts[0] = join(await realpath(join(f.repo, '.git', 'worktrees', 'job_mount')), 'data'); assert.deepEqual(await backend.cleanupWorkspace!(handle.ref), { removed: false, reason: 'mounted_directory' }, 'its own Git directory'); }
    mounts.pop(); assert.deepEqual(await backend.cleanupWorkspace!(handle.ref), { removed: true });
  });
}

test('cleanup keeps a clean worktree that is on another branch or on none', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create(), handle = await backend.launch(f.spec('branch'), f.hooks), path = String(handle.ref.extra!.workspace); await handle.settle('requested');
  for (const change of [['switch', '-c', 'elsewhere'], ['switch', '--detach']]) {
    await f.git('-C', path, ...change); assert.deepEqual(await backend.cleanupWorkspace!(handle.ref), { removed: false, reason: 'branch_mismatch' }, change.join(' ')); await stat(path);
  }
  await f.git('-C', path, 'switch', 'launch/job_branch'); assert.deepEqual(await backend.cleanupWorkspace!(handle.ref), { removed: true });
});

test('cleanup says when a worktree could not be checked', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create(), handle = await backend.launch(f.spec('failing'), f.hooks), exec = f.ctx.exec; await handle.settle('requested');
  for (const failing of ['--show-current', 'show-ref', 'status']) {
    f.ctx.exec = async (argv, opts) => argv.includes(failing) ? { code: 128, stdout: '', stderr: 'fatal' } : exec(argv, opts);
    assert.deepEqual(await backend.cleanupWorkspace!(handle.ref), { removed: false, reason: 'workspace_unverifiable' }, failing);
  }
  f.ctx.exec = exec; const root = String(f.config.workspace_root);
  if (process.getuid?.() !== 0) {
    await chmod(root, 0o600);
    try { assert.deepEqual(await backend.cleanupWorkspace!(handle.ref), { removed: false, reason: 'workspace_unverifiable' }, 'its parent is closed'); } finally { await chmod(root, 0o700); }
  }
  assert.deepEqual(await backend.cleanupWorkspace!(handle.ref), { removed: true });
  assert.deepEqual(await backend.cleanupWorkspace!(handle.ref), { removed: false, reason: 'missing_workspace_metadata' });
});

test('cleanup does not take the repository around a temporary workspace for its own', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), root = f.config.workspace_root = await persistentScratchRoot(t);
  const backend = await f.create(), handle = await backend.launch(f.spec('temporary', { workspaceMode: 'temp', project: { alias: 'temporary', repoRoot: f.repo, baseRef: 'unused-base-ref', scratch: true } }), f.hooks);
  const path = String(handle.ref.extra!.workspace); await handle.settle('requested');
  // Its own is damaged, and the one around it has one commit and no change.
  await rm(join(path, '.git', 'HEAD')); await f.git('init', '-b', 'around', root); await writeFile(join(root, '.git', 'info', 'exclude'), 'job_*\n'); await f.git('-C', root, 'commit', '--allow-empty', '-m', 'around');
  assert.deepEqual(await backend.cleanupWorkspace!(handle.ref), { removed: false, reason: 'temp_workspace_not_empty', path });
});

test('a temporary workspace that cannot be deleted is reported with its path', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' || process.getuid?.() === 0 && 'no directory is closed for this user' }, async t => {
  const f = await fixture(t), root = f.config.workspace_root = await persistentScratchRoot(t);
  const backend = await f.create(), handle = await backend.launch(f.spec('temporary', { workspaceMode: 'temp', project: { alias: 'temporary', repoRoot: f.repo, baseRef: 'unused-base-ref', scratch: true } }), f.hooks);
  await handle.settle('requested');
  const modules = join(String(handle.ref.extra!.workspace), '.git', 'modules'); await mkdir(modules); await chmod(modules, 0);
  try { assert.deepEqual(await backend.cleanupWorkspace!(handle.ref), { removed: false, reason: 'workspace_unverifiable' }, 'what cannot be read is not empty'); } finally { await chmod(modules, 0o700); }
  for (const what of ['its first commit', 'nothing']) {
    if (what === 'nothing') await rm(join(String(handle.ref.extra!.workspace), '.git'), { recursive: true });
    await chmod(root, 0o500);
    try { assert.deepEqual(await backend.cleanupWorkspace!(handle.ref), { removed: false, reason: 'removal_failed', path: String(handle.ref.extra!.workspace) }, what); } finally { await chmod(root, 0o700); }
  }
});

// The whole repository goes with a temporary workspace, so only one with nothing in it may go.
for (const [name, change] of [
  ['an untracked file', async (f, ws) => { await writeFile(join(ws, 'new.txt'), 'work\n'); }],
  ['a file that Git ignores', async (f, ws) => { await writeFile(join(ws, '.git', 'info', 'exclude'), 'out.log\n'); await writeFile(join(ws, 'out.log'), 'work\n'); }],
  ['a commit whose files are gone again', async (f, ws) => { await commitFile(f, ws); await f.git('-C', ws, 'rm', '-q', 'new.txt'); await f.git('-C', ws, 'commit', '-m', 'gone'); }],
  ['a commit that only the reflog knows', async (f, ws) => { await commitFile(f, ws); await f.git('-C', ws, 'reset', '--hard', 'HEAD~1'); }],
  ['a file in the launcher\'s own commit, which a sparse checkout leaves out, and no reflog', async (f, ws) => {
    await f.git('-C', ws, 'config', 'core.logAllRefUpdates', 'false'); await rm(join(ws, '.git', 'logs'), { recursive: true });
    await writeFile(join(ws, 'new.txt'), 'work\n'); await f.git('-C', ws, 'add', '.'); await f.git('-C', ws, 'commit', '--amend', '--no-edit'); await f.git('-C', ws, 'sparse-checkout', 'set', '--no-cone', '/nothing');
  }],
  ['a stash', async (f, ws) => { await writeFile(join(ws, 'new.txt'), 'work\n'); await f.git('-C', ws, 'stash', '-u'); }],
  ['a staged file that is gone', async (f, ws) => { await writeFile(join(ws, 'new.txt'), 'work\n'); await f.git('-C', ws, 'add', '.'); await rm(join(ws, 'new.txt')); }],
  ['a tag of a file that is in no commit', async (f, ws) => { await writeFile(join(f.dir, 'loose.txt'), 'work\n'); await f.git('-C', ws, 'tag', 'kept', await f.git('-C', ws, 'hash-object', '-w', join(f.dir, 'loose.txt'))); }],
  ['a tag of a file, and its own branch gone', async (f, ws) => {
    await writeFile(join(f.dir, 'loose.txt'), 'work\n'); await f.git('-C', ws, 'tag', 'kept', await f.git('-C', ws, 'hash-object', '-w', join(f.dir, 'loose.txt')));
    const branch = await f.git('-C', ws, 'branch', '--show-current'); await f.git('-C', ws, 'switch', '--detach'); await f.git('-C', ws, 'branch', '-D', branch);
  }],
  ['a second branch on the launcher\'s own commit', async (f, ws) => { await f.git('-C', ws, 'branch', 'kept'); }],
  ['a light tag on the launcher\'s own commit', async (f, ws) => { await f.git('-C', ws, 'tag', 'kept'); }],
  ['a worktree elsewhere', async (f, ws) => { await f.git('-C', ws, 'worktree', 'add', '-b', 'side', join(f.dir, 'side')); }],
  ['a worktree elsewhere that is on no branch', async (f, ws) => { await f.git('-C', ws, 'worktree', 'add', '--detach', join(f.dir, 'side')); }],
  ['its repository in another directory', async (f, ws) => { await f.git('-C', ws, 'init', '--separate-git-dir', join(ws, '..', 'elsewhere')); }],
  ['a commit in a submodule that was taken out again', async (f, ws) => {
    await f.git('-C', ws, '-c', 'protocol.file.allow=always', 'submodule', 'add', f.repo, 'lib'); await f.git('-C', join(ws, 'lib'), 'commit', '--allow-empty', '-m', 'only here');
    await f.git('-C', ws, 'rm', '--cached', '-f', 'lib', '.gitmodules'); for (const path of ['lib', '.gitmodules']) await rm(join(ws, path), { recursive: true });
  }],
] as Array<[string, (f: Awaited<ReturnType<typeof fixture>>, workspace: string) => Promise<void>]>) {
  test(`cleanup keeps a temporary workspace with ${name}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const f = await fixture(t); f.config.workspace_root = await persistentScratchRoot(t);
    const backend = await f.create(), handle = await backend.launch(f.spec('temporary', { workspaceMode: 'temp', project: { alias: 'temporary', repoRoot: f.repo, baseRef: 'unused-base-ref', scratch: true } }), f.hooks);
    const path = String(handle.ref.extra!.workspace);
    await handle.settle('requested'); await change(f, path);
    assert.deepEqual(await backend.cleanupWorkspace!(handle.ref), { removed: false, reason: 'temp_workspace_not_empty', path });
    assert.ok(await stat(join(path, '.git')));
  });
}
/** Tags a tree with one file that no commit holds; nothing of it is left in the workspace or its index. */
async function tagTree(f: Awaited<ReturnType<typeof fixture>>, workspace: string) {
  await writeFile(join(workspace, 'new.txt'), 'work\n'); await f.git('-C', workspace, 'add', '.');
  await f.git('-C', workspace, 'tag', 'kept', await f.git('-C', workspace, 'write-tree'));
  await f.git('-C', workspace, 'rm', '-q', '-f', 'new.txt');
}
async function commitFile(f: Awaited<ReturnType<typeof fixture>>, workspace: string) {
  await writeFile(join(workspace, 'new.txt'), 'work\n'); await f.git('-C', workspace, 'add', '.'); await f.git('-C', workspace, 'commit', '-m', 'work');
}

test('cleanup removes a temporary workspace whose branch is gone, when nothing but the launcher\'s own commit is in it', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t); f.config.workspace_root = await persistentScratchRoot(t);
  const backend = await f.create(), handle = await backend.launch(f.spec('temporary', { workspaceMode: 'temp', project: { alias: 'temporary', repoRoot: f.repo, baseRef: 'unused-base-ref', scratch: true } }), f.hooks);
  const path = String(handle.ref.extra!.workspace); await handle.settle('requested');
  const branch = await f.git('-C', path, 'branch', '--show-current'); await f.git('-C', path, 'switch', '--detach'); await f.git('-C', path, 'branch', '-D', branch);
  assert.deepEqual(await backend.cleanupWorkspace!(handle.ref), { removed: true }); await assert.rejects(stat(path), { code: 'ENOENT' });
});

// What a launch leaves that failed before its first commit.
for (const [name, fails, change, reason] of [
  ['an empty directory', 'init', async () => {}, undefined],
  ['an empty repository', 'commit', async () => {}, undefined],
  ['a file and no repository', 'init', async (f, ws) => { await writeFile(join(ws, 'new.txt'), 'work\n'); }, 'temp_workspace_not_empty'],
  ['a file in an empty repository', 'commit', async (f, ws) => { await writeFile(join(ws, 'new.txt'), 'work\n'); }, 'temp_workspace_not_empty'],
  ['a staged file that is gone in an empty repository', 'commit', async (f, ws) => { await writeFile(join(ws, 'new.txt'), 'work\n'); await f.git('-C', ws, 'add', '.'); await rm(join(ws, 'new.txt')); }, 'temp_workspace_not_empty'],
  ['a tag of a file in an empty repository', 'commit', async (f, ws) => { await writeFile(join(f.dir, 'loose.txt'), 'work\n'); await f.git('-C', ws, 'tag', 'kept', await f.git('-C', ws, 'hash-object', '-w', join(f.dir, 'loose.txt'))); }, 'temp_workspace_not_empty'],
  // Two objects and one ref, as after a good launch, but the ref is no commit.
  ['a tag of a directory in an empty repository', 'commit', async (f, ws) => { await tagTree(f, ws); }, 'temp_workspace_not_empty'],
  ['something under modules in an empty repository', 'commit', async (f, ws) => { await mkdir(join(ws, '.git', 'modules', 'lib'), { recursive: true }); }, 'temp_workspace_not_empty'],
] as Array<[string, string, (f: Awaited<ReturnType<typeof fixture>>, workspace: string) => Promise<void>, string | undefined]>) {
  test(`cleanup ${reason ? 'keeps' : 'removes'} what a failed launch left of a temporary workspace: ${name}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const f = await fixture(t), root = f.config.workspace_root = await persistentScratchRoot(t), exec = f.ctx.exec, path = join(root, 'job_temporary');
    f.ctx.exec = async (argv, opts) => argv.includes(fails) ? { code: 1, stdout: '', stderr: '' } : exec(argv, opts);
    const backend = await f.create(); await assert.rejects(backend.launch(f.spec('temporary', { workspaceMode: 'temp', project: { alias: 'temporary', repoRoot: f.repo, baseRef: 'unused-base-ref', scratch: true } }), f.hooks));
    f.ctx.exec = exec; await change(f, path);
    const ref = { backend: backend.id, host: f.ctx.host, id: '', extra: { tag: 'vl-job_temporary' } };
    assert.deepEqual(await backend.cleanupWorkspace!(ref), reason ? { removed: false, reason, path } : { removed: true });
    if (reason) await stat(path); else await assert.rejects(stat(path), { code: 'ENOENT' });
  });
}

test('an empty temporary directory is never deleted with what is written to it meanwhile', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), root = f.config.workspace_root = await persistentScratchRoot(t), exec = f.ctx.exec, path = join(root, 'job_temporary');
  f.ctx.exec = async (argv, opts) => argv.includes('init') ? { code: 1, stdout: '', stderr: '' } : exec(argv, opts);
  const backend = await f.create(); await assert.rejects(backend.launch(f.spec('temporary', { workspaceMode: 'temp', project: { alias: 'temporary', repoRoot: f.repo, baseRef: 'unused-base-ref', scratch: true } }), f.hooks));
  const real = fsPromises.rmdir, mock = t.mock.method(fsPromises, 'rmdir', async (...args: Parameters<typeof real>) => {
    if (args[0] === path) await writeFile(join(path, 'late.txt'), 'work\n'); return Reflect.apply(real, fsPromises, args);
  });
  syncBuiltinESMExports(); t.after(() => { mock.mock.restore(); syncBuiltinESMExports(); });
  assert.deepEqual(await backend.cleanupWorkspace!({ backend: backend.id, host: f.ctx.host, id: '', extra: { tag: 'vl-job_temporary' } }), { removed: false, reason: 'temp_workspace_not_empty', path });
  assert.equal(await readFile(join(path, 'late.txt'), 'utf8'), 'work\n');
});

test('invalid workspace modes and scratch-metadata combinations reject before Git or workspace mutation', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create();
  const choices: [LaunchSpec['workspaceMode'], boolean][] = [
    ['invalid' as LaunchSpec['workspaceMode'], false], ['temp', false],
    ['project-root', true], ['worktree', true], [undefined, true],
  ];
  for (const [index, [workspaceMode, scratch]] of choices.entries()) {
    await assert.rejects(backend.launch(f.spec(`invalid_workspace_${index}`, { workspaceMode,
      project: { alias: 'arbitrary-name', repoRoot: f.repo, baseRef: 'base', scratch } }), f.hooks));
  }
  assert.deepEqual(f.calls, []);
  assert.equal(f.store.size, 0); assert.equal(f.methods('thread/start').length, 0);
  await assert.rejects(stat(f.workspaceRoot), { code: 'ENOENT' });
  assert.equal(await f.git('-C', f.repo, 'branch', '--show-current'), 'base');
  assert.equal(await f.git('-C', f.repo, 'rev-parse', 'HEAD'), f.head);
  assert.equal(await readFile(join(f.repo, 'tracked.txt'), 'utf8'), 'base contents\n');
});

test('an ordinary project named temporary retains the legacy default worktree behavior', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create();
  const spec = f.spec('legacy_temporary', { project: { alias: 'temporary', repoRoot: f.repo, baseRef: 'base' } });
  const handle = await backend.launch(spec, f.hooks);
  assert.equal(handle.ref.extra?.workspace_mode, 'worktree');
  assert.equal(handle.ref.extra?.workspace, join(f.workspaceRoot, spec.jobId));
  assert.equal(await f.git('-C', String(handle.ref.extra!.workspace), 'branch', '--show-current'), spec.branch);
});

for (const variant of ['direct-tmp', 'symlink-to-tmp', 'ancestor-symlink-to-tmp'] as const) {
  test(`scratch rejects a canonical /tmp allocation before native dispatch: ${variant}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const f = await fixture(t), persistent = await persistentScratchRoot(t);
    if (variant === 'direct-tmp') f.config.workspace_root = f.workspaceRoot;
    else {
      await mkdir(f.workspaceRoot);
      const link = join(persistent, 'into-tmp'); await symlink(f.workspaceRoot, link);
      f.config.workspace_root = variant === 'symlink-to-tmp' ? link : join(link, 'not-created', 'child');
    }
    const backend = await f.create(), spec = f.spec('forbidden_scratch', { workspaceMode: 'temp',
      project: { alias: 'scratch-entry', scratch: true, repoRoot: f.repo, baseRef: 'base' } });
    await assert.rejects(backend.launch(spec, f.hooks));
    assert.equal(f.methods('thread/start').length, 0); assert.deepEqual(f.calls, []); assert.equal(f.store.size, 0);
    await assert.rejects(stat(join(f.config.workspace_root, spec.jobId)), { code: 'ENOENT' });
  });
}

test('unknown project-root launch never adopts a foreign thread with the same cwd or starts a duplicate', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create();
  const foreign = { id: 'foreign-project-root', cwd: f.repo, status: { type: 'idle' }, archived: false,
    name: 'foreign owner title', turns: [] };
  f.daemon.threads.set(foreign.id, foreign);
  const spec = f.spec('root_lost', { workspaceMode: 'project-root' });
  f.daemon.failNext('thread/start', 'drop');
  await assert.rejects(backend.launch(spec, f.hooks), error => error instanceof CodexRpcError && error.ambiguous);
  assert.equal(f.owned(spec.tag).id, undefined);
  assert.equal(f.owned(spec.tag).workspaceMode, 'project-root');
  for (let i = 0; i < 2; i++) {
    const restarted = await f.create();
    await assert.rejects(restarted.findByTag(spec.tag), /unknown|unresolved|ambiguous/);
    await assert.rejects(restarted.launch(spec, f.hooks), /unknown|unresolved|ambiguous/);
    await assert.rejects(restarted.listOwned());
  }
  assert.equal(f.methods('thread/start').length, 1);
  for (const method of ['thread/resume', 'thread/name/set', 'turn/start', 'thread/archive']) {
    assert.equal(f.methods(method).length, 0, method);
  }
  assert.equal(f.daemon.threads.size, 1); assert.equal(foreign.name, 'foreign owner title');
  assert.equal(f.owned(spec.tag).id, undefined);
  assert.equal(await f.git('-C', f.repo, 'branch', '--show-current'), 'base');
  assert.equal(await f.git('-C', f.repo, 'rev-parse', 'HEAD'), f.head);
});

test('history hydrates final answers and consumed deliveries in chronological order across pages and restart cursors', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create(), handle = await backend.launch(f.spec(), f.hooks);
  const first = f.daemon.threads.get(handle.ref.id)!.turns[0];
  f.daemon.complete(first.id, [final('initial answer')]);
  const sent = await handle.send(input(), 'start');
  assert.ok(sent.turnId); assert.ok(sent.backendInputId);
  const params = f.methods('turn/start').at(-1)!.params;
  assert.equal(params.threadId, handle.ref.id);
  assert.deepEqual(params.additionalContext[sent.backendInputId], { kind: 'untrusted', name: 'vecnet_inbox',
    value: JSON.stringify(input().items.map(item => ({ delivery: item.deliveryId, message: item.messageId, from: item.from, text: item.text }))) });
  assert.ok(!JSON.stringify(params.input).includes('Follow-up 0'), 'requester content is separate from harness text');
  f.daemon.complete(sent.turnId, [
    { type: 'agentMessage', phase: 'commentary', text: 'draft' }, final('final one'),
    { type: 'commandExecution', text: 'tool output' }, final('final two'),
    { type: 'agentMessage', phase: 'commentary', text: 'later commentary' },
  ]);
  f.daemon.setPageSize(1);
  const rows = await take(handle, 2);
  assert.deepEqual(rows.map(row => row.event), [
    { type: 'turn_finished', turnId: first.id, at: new Date(1794096000000).toISOString(), outcome: 'completed', textBytes: 14, finalText: 'initial answer', consumed: [] },
    { type: 'turn_finished', turnId: sent.turnId, at: new Date(1794096000000).toISOString(), outcome: 'completed', textBytes: 19, finalText: 'final one\nfinal two', consumed: ['delivery-1', 'delivery-2'] },
  ]);
  assert.ok(f.methods('thread/turns/list').some(r => r.params.cursor === 'native-page:1'));
  assert.ok(f.methods('thread/turns/list').every(r => r.params.itemsView === 'full' || r.params.limit <= 5));
  const resumed = await f.restart(handle), before = f.methods('turn/start').length;
  assert.deepEqual(await resumed.handle.send(input(), 'start'), sent);
  assert.equal(f.methods('turn/start').length, before);
  const abort = new AbortController();
  f.ctx.sleep = async () => { abort.abort(); };
  const replay = [];
  for await (const row of resumed.handle.turns(rows[1].cursor, abort.signal)) replay.push(row);
  assert.deepEqual(replay, []);
  await assert.rejects(resumed.handle.turns({ value: JSON.stringify({ last: 'missing-turn' }) })[Symbol.asyncIterator]().next(), /history gap/);
});

/** Finished turns that are only in the stored history: nothing announced them. */
function store(f: Awaited<ReturnType<typeof fixture>>, id: string, names: string[]) {
  f.daemon.threads.get(id)!.turns.push(...names.map(name => ({ id: name, status: 'completed' as const, completedAt: 1794096000, items: [final('answer ' + name)] })));
}
const texts = (rows: Awaited<ReturnType<typeof take>>) => rows.map(row => 'finalText' in row.event && row.event.finalText);

test('a history over 4 MiB stays readable, and its session can be cancelled and settled without a reconnect', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create(), handle = await backend.launch(f.spec(), f.hooks);
  let aborted = false, asked!: () => void;
  const waiting = new Promise<void>(resolve => { asked = resolve; });
  const other = await backend.launch(f.spec('other'), { ...f.hooks, onPermissionRequest: (_, signal) => new Promise(() => {
    signal.addEventListener('abort', () => { aborted = true; }); asked();
  }) });
  f.daemon.serverRequest('item/commandExecution/requestApproval', { threadId: other.ref.id, command: 'git push' }); await waiting;
  const turn = f.daemon.threads.get(handle.ref.id)!.turns[0];
  turn.items.push({ type: 'commandExecution', aggregatedOutput: 'x'.repeat(5 * 1024 * 1024) }, final('large result'));
  turn.status = 'completed';
  assert.deepEqual(texts(await take(handle, 1)), ['large result']);
  assert.equal((await handle.activity()).turnRunning, false);
  turn.status = 'inProgress'; await handle.interrupt('requested');
  assert.deepEqual(f.methods('turn/interrupt').map(r => r.params.turnId), [turn.id]);
  await handle.settle('requested');
  assert.equal(f.daemon.threads.get(handle.ref.id)!.archived, true);
  assert.equal(aborted, false); assert.equal(f.daemon.connections(), 1);
});

test('status questions read a few turns without their items', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create(), handle = await backend.launch(f.spec(), f.hooks);
  assert.equal((await handle.activity()).turnRunning, true);
  assert.equal((await handle.send(input(['steered']), 'steer')).mode, 'steer');
  await handle.interrupt('requested');
  await backend.settleOwned!(handle.ref, 'lost');
  const reads = f.methods('thread/turns/list').map(r => r.params);
  assert.equal(reads.length, 4); assert.equal(f.daemon.connections(), 1);
  for (const params of reads) { assert.equal(params.itemsView, 'notLoaded'); assert.ok(params.limit <= 5); }
});

test('turns() reads back to its cursor and no further, and reads no whole turn when nothing is new', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks), id = handle.ref.id;
  f.daemon.threads.get(id)!.turns[0].status = 'completed';
  store(f, id, Array.from({ length: 40 }, (_, i) => `t${i}`));
  assert.deepEqual(texts(await take(handle, 7, { value: '{"last":"t32"}' })), [33, 34, 35, 36, 37, 38, 39].map(i => `answer t${i}`));
  const whole = () => f.methods('thread/turns/list').filter(r => r.params.itemsView === 'full').map(r => r.params.limit);
  assert.deepEqual(whole(), [5, 5]);
  f.daemon.threads.get(id)!.turns.push({ id: 'running', status: 'inProgress', items: [] });
  const abort = new AbortController(); f.ctx.sleep = async () => { abort.abort(); };
  for await (const row of handle.turns({ value: '{"last":"t39"}' }, abort.signal)) assert.fail(JSON.stringify(row));
  assert.equal(whole().length, 2);
  f.daemon.threads.get(id)!.turns.at(-1)!.status = 'completed';
  await take(handle, 1, { value: '{"last":"t39"}' }); assert.deepEqual(whole().slice(2), [1]);
});

test('a page that is too large is read one turn at a time, and one turn over the limit does not stop the job', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks), id = handle.ref.id;
  f.daemon.threads.get(id)!.turns[0].status = 'completed';
  store(f, id, ['a', 'b', 'c', 'd', 'e', 'f', 'g']);
  for (const name of ['b', 'c', 'd', 'e']) f.daemon.setTurnSize(name, 20 * 1024 * 1024);
  f.daemon.setTurnSize('f', 65 * 1024 * 1024);
  const rows = await take(handle, 8);
  assert.deepEqual(rows.map(row => 'turnId' in row.event && row.event.turnId), [f.daemon.threads.get(id)!.turns[0].id, 'a', 'b', 'c', 'd', 'e', 'f', 'g']);
  assert.deepEqual(texts(rows).slice(1, 6), ['a', 'b', 'c', 'd', 'e'].map(name => `answer ${name}`));
  assert.match(String(texts(rows)[6]), /too large to read/); assert.equal(texts(rows)[7], 'answer g');
  assert.equal('outcome' in rows[6].event && rows[6].event.outcome, 'completed');
  assert.equal(f.daemon.connections(), 1);
});

test('whole reads run one at a time: an abort leaves the queue at once, and a failed read lets the next one go', async () => {
  const log: string[] = [], ends: (() => void)[] = [], quit = new AbortController(), begun = new AbortController(), on = new AbortController().signal;
  const read = (name: string, signal: AbortSignal, fail = false) => readInTurn(async () => {
    log.push(name); await new Promise<void>(resolve => { ends.push(resolve); }); if (fail) throw new Error(name); return name;
  }, signal);
  const first = assert.rejects(read('first', on, true), /first/), second = assert.rejects(read('second', begun.signal), /AbortError/);
  const left = assert.rejects(read('left', quit.signal), /AbortError/), last = read('last', on);
  quit.abort(); await left; assert.deepEqual(log, ['first']);
  ends[0](); await first; await until(() => log.length === 2, 'the second read');
  // This one has begun, so its reply still comes: the next read waits for it.
  begun.abort(); await second; await settle(20); assert.deepEqual(log, ['first', 'second']);
  ends[1](); await until(() => ends.length === 3, 'the last read'); ends[2](); assert.equal(await last, 'last');
  await assert.rejects(read('late', quit.signal), /AbortError/); assert.equal(log.length, 3);
});

test('sessions that read whole turns together have one page on its way and none left behind', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create(), handles: SessionHandle[] = [];
  for (const name of ['one', 'two', 'three']) {
    const handle = await backend.launch(f.spec(name), f.hooks); handles.push(handle);
    f.daemon.threads.get(handle.ref.id)!.turns.length = 0; store(f, handle.ref.id, ['a', 'b', 'c'].map(turn => name + turn));
  }
  f.daemon.setPageSize(1); setFlagsFromString('--expose-gc');
  const gc: () => void = runInNewContext('gc'), parse = JSON.parse, pages: WeakRef<object>[] = [], onTheirWay: number[] = [], alive: number[] = [];
  const whole = () => f.methods('thread/turns/list').filter(r => r.params.itemsView === 'full').length;
  // By hand: a mock would keep every page it returned.
  t.after(() => { JSON.parse = parse; });
  JSON.parse = (text: string) => {
    const value = parse(text);
    if (Array.isArray(value?.result?.data) && value.result.data[0]?.items && !value.result.data[0].itemsView) {
      onTheirWay.push(whole() - pages.length); pages.push(new WeakRef(value.result.data));
      setImmediate(() => { gc(); alive.push(pages.filter(page => page.deref()).length); });
    }
    return value;
  };
  assert.deepEqual((await Promise.all(handles.map(handle => take(handle, 3)))).map(rows => texts(rows).length), [3, 3, 3]);
  await settle(); assert.equal(pages.length, 9); assert.deepEqual(onTheirWay, pages.map(() => 1)); assert.ok(Math.max(...alive) <= 1, String(alive));
});

test('a settled session leaves the queue of whole reads', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks);
  let release!: () => void; const other = readInTurn(() => new Promise<void>(resolve => { release = resolve; }), new AbortController().signal);
  f.daemon.threads.get(handle.ref.id)!.turns[0].status = 'completed';
  const next = handle.turns()[Symbol.asyncIterator]().next(); await handle.settle('requested');
  assert.deepEqual(await next, { done: true, value: undefined }); release(); await other;
});

test('long results are handed on a few at a time, and one over the attachment limit is cut', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks), id = handle.ref.id, thread = f.daemon.threads.get(id)!;
  thread.turns.length = 0; store(f, id, ['a', 'b', 'c', 'd']);
  const mib = 1024 * 1024; for (const [i, size] of [5, 26, 1, 1].entries()) thread.turns[i].items = [final('\u00e9'.repeat(size * mib / 2))];
  const rows = await take(handle, 4), sizes = texts(rows).map(text => Buffer.byteLength(String(text)));
  assert.deepEqual(rows.map(row => 'turnId' in row.event && row.event.turnId), ['a', 'b', 'c', 'd']);
  assert.deepEqual([sizes[0], sizes[2], sizes[3]], [5 * mib, mib, mib]);
  assert.ok(sizes[1] <= 25 * mib); assert.match(String(texts(rows)[1]).slice(-60), /^\u00e9+\n\[truncated: 27262976 bytes\]$/);
});

test('results that wait to be handed on take their UTF-8 size, few wait at a time, and none stays behind', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks), id = handle.ref.id, thread = f.daemon.threads.get(id)!;
  // One such character makes a string take two bytes for each of its characters.
  const mib = 1024 * 1024, names = ['a', 'b', 'c', 'd', 'e', 'f'], text = Buffer.from('x'.repeat(3 * mib) + '\u2713').toString();
  thread.turns.length = 0; store(f, id, names); for (const turn of thread.turns) turn.items = [final(text)];
  setFlagsFromString('--expose-gc'); const gc: () => void = runInNewContext('gc');
  const held = () => { gc(); gc(); const { heapUsed, arrayBuffers } = process.memoryUsage(); return { heap: heapUsed / mib, texts: arrayBuffers / mib }; };
  let asleep!: () => void; const waits = new Promise<void>(resolve => { asleep = resolve; });
  f.ctx.sleep = (ms, signal) => { asleep(); return f.clock.sleep(ms, signal); };
  const before = held(), turns = handle.turns()[Symbol.asyncIterator](); t.after(() => turns.return?.());
  // Reads one result in a function of its own, so that this test holds none of them.
  const read = async (name: string) => { const { value } = await turns.next(); assert.equal('turnId' in value!.event && value.event.turnId, name); assert.ok(texts([value!])[0] === text); };
  await read('a'); await settle(20); let now = held();
  assert.ok(now.texts - before.texts < 9 && now.heap - before.heap < 3, JSON.stringify({ before, now }));
  for (const name of names.slice(1)) await read(name);
  const idle = turns.next(); await waits; await settle(20); now = held();
  assert.ok(now.texts - before.texts < 1 && now.heap - before.heap < 3, JSON.stringify({ before, now }));
  await handle.settle('requested'); assert.equal((await idle).done, true);
});

for (const [name, tries] of [['a page', 1], ['one turn', 3], ['one turn, also in the summary view,', 4]] as const) {
  test(`${name} whose whole read takes too long is ${tries > 1 ? 'reported without its text after three tries' : 'read one turn at a time'}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks), thread = f.daemon.threads.get(handle.ref.id)!;
    thread.turns.length = 0; store(f, handle.ref.id, tries > 1 ? ['a'] : ['a', 'b']);
    const whole = () => f.methods('thread/turns/list').filter(r => r.params.itemsView === 'full').map(r => r.params.limit);
    const summary = f.daemon.holdNextResponse('thread/turns/list'), slow = Array.from({ length: tries }, () => f.daemon.holdNextResponse('thread/turns/list'));
    t.mock.timers.enable({ apis: ['setTimeout'] });
    const rows = take(handle, tries > 1 ? 1 : 2); await summary.received; summary.release();
    for (const read of slow) { await read.received; t.mock.timers.tick(14_999); await new Promise(setImmediate); t.mock.timers.tick(1); }
    const got = texts(await rows); t.mock.timers.reset(); for (const read of slow) read.release();
    if (tries > 1) assert.match(String(got[0]), /too large to read/); else assert.deepEqual(got, ['answer a', 'answer b']);
    assert.deepEqual(whole(), tries > 1 ? [1, 1, 1] : [2, 1, 1]); assert.equal(f.daemon.connections(), 1);
  });
}

test('the backend connection fails only the request whose reply is over the limit', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks), threadId = handle.ref.id;
  const rpc = await openCodexRpc({ codexHome: f.daemon.home, euid: process.geteuid?.() ?? -1, log: f.log, timeoutMs: 5000 });
  t.after(() => rpc.close());
  f.daemon.setTurnSize(f.daemon.threads.get(threadId)!.turns[0].id, 65 * 1024 * 1024);
  const large = rpc.call('thread/turns/list', { threadId, limit: 1, itemsView: 'full' }, 5000), other = rpc.call('thread/read', { threadId }, 5000);
  await assert.rejects(large, error => error instanceof CodexRpcError && error.message === 'response_too_large' && error.ambiguous);
  assert.ok(await other); assert.ok(await rpc.call('thread/read', { threadId }, 5000));
});

/** The turn stream with the default interval on a clock that stands still, so only a wake can end a sleep. */
async function sleepingStream(t: TestContext) {
  const f = await fixture(t), sleeps: number[] = []; delete f.config.poll_ms;
  let asleep!: () => void, next = new Promise<void>(resolve => { asleep = resolve; });
  f.ctx.sleep = (ms, signal) => { sleeps.push(ms); asleep(); next = new Promise(resolve => { asleep = resolve; }); return f.clock.sleep(ms, signal); };
  const handle = await (await f.create()).launch(f.spec(), f.hooks), abort = new AbortController();
  const turns = handle.turns(undefined, abort.signal)[Symbol.asyncIterator]();
  t.after(async () => { abort.abort(); await turns.return?.(); });
  return { f, handle, sleeps, turns, turn: f.daemon.threads.get(handle.ref.id)!.turns[0], asleep: () => next };
}

test('a completion ends the wait between history reads, and without one the next read comes after 10 s', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await sleepingStream(t), asleep = s.asleep(), pending = s.turns.next(); await asleep;
  assert.deepEqual(s.sleeps, [10_000]);
  let again = s.asleep(); s.f.clock.advance(9_999); await s.handle.activity(); assert.equal(s.sleeps.length, 1);
  s.f.clock.advance(1); await again; assert.deepEqual(s.sleeps, [10_000, 10_000]);
  s.f.daemon.complete(s.turn.id, [final('announced')]);
  const row = await pending; assert.deepEqual(texts([row.value!]), ['announced']);
  // A completion can be announced before the history shows it: one early look, then the normal wait.
  again = s.asleep(); const more = s.turns.next(); await again;
  again = s.asleep(); s.f.clock.advance(1000); await again;
  again = s.asleep(); s.f.daemon.notify('turn/completed', { threadId: s.handle.ref.id, turn: { id: 'not-stored-yet' } }); await again;
  assert.deepEqual(s.sleeps.slice(2), [1000, 10_000, 1000]);
  store(s.f, s.handle.ref.id, ['late']); s.f.clock.advance(1000);
  assert.deepEqual(texts([(await more).value!]), ['answer late']);
});

test('a completion during the history read is not lost', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await sleepingStream(t), read = s.f.daemon.holdNextResponse('thread/turns/list'), pending = s.turns.next();
  await read.received; s.f.daemon.complete(s.turn.id, [final('raced')]); read.release();
  assert.deepEqual(texts([(await pending).value!]), ['raced']);
});

test('a lost connection ends the wait, so that the session subscribes again at once', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await sleepingStream(t), asleep = s.asleep(), pending = s.turns.next(); await asleep;
  s.f.daemon.threads.get(s.handle.ref.id)!.turns[0].status = 'completed'; s.turn.items.push(final('missed notice'));
  s.f.clock.advance(1000); s.f.daemon.disconnect();
  assert.deepEqual(texts([(await pending).value!]), ['missed notice']);
  assert.equal(s.f.methods('thread/resume').length, 1);
});

test('a connection that is lost behind each history read is not opened again and again', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await sleepingStream(t), asleep = s.asleep(), pending = s.turns.next(); await asleep;
  const lose = async () => { const again = s.asleep(); s.f.daemon.disconnect(); await again; return s.sleeps.at(-1)!; };
  const pass = async (ms: number) => { const again = s.asleep(); s.f.clock.advance(ms); await again; };
  for (const wait of [1000, 2000, 4000, 8000, 10_000, 10_000]) {
    assert.equal(await lose(), wait); const count = s.f.daemon.connections();
    s.f.clock.advance(wait - 1); await settle(10); assert.equal(s.f.daemon.connections(), count);
    await pass(1); assert.equal(s.f.daemon.connections(), count + 1);
  }
  // One wait without a loss, and the next loss is waited out for 1 s again.
  await pass(1000); assert.equal(await lose(), 1000);
  // A completion ends this wait too, once something else has connected.
  await s.handle.activity(); s.f.daemon.complete(s.turn.id, [final('no wait')]);
  assert.deepEqual(texts([(await pending).value!]), ['no wait']);
});

test('restart and reconnect resume owned threads without overriding model or permissions', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create(), handle = await backend.launch(f.spec(), f.hooks);
  f.config.presets.inherited = { model: 'changed-after-spawn', effort: 'low' };
  const resumed = await f.restart(handle);
  await resumed.handle.activity();
  await resumed.handle.park!(); assert.equal(resumed.handle.state().kind, 'parked');
  const beforeActivity = f.methods('thread/resume').length;
  await resumed.handle.activity();
  assert.equal(f.methods('thread/resume').length, beforeActivity);
  await resumed.handle.send(input(['unpark-reconnect']), 'start');
  assert.ok(f.methods('thread/resume').length >= 2);
  for (const r of f.methods('thread/resume')) assert.deepEqual(r.params, resumeParams(handle.ref.id));
  assert.ok(f.methods('thread/read').every(r => r.params.includeTurns === false));
  assert.deepEqual(await resumed.backend.reattach({ ...handle.ref, host: 'foreign-host' }, f.hooks), { found: 'none' });
  assert.deepEqual(await resumed.backend.reattach({ ...handle.ref, extra: { ...handle.ref.extra, tag: 'vl-job_foreign' } }, f.hooks), { found: 'none' });
  assert.deepEqual(await resumed.backend.listOwned(), [handle.ref]);
});

test('effective model, provider and effort from native spawn survive restart and stale ref metadata', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create(), spec = f.spec(), handle = await backend.launch(spec, f.hooks);
  const expected = { ...handle.ref.extra, model: 'native-default-model', model_provider: 'native-default-provider',
    effort: 'medium', permission_mode: 'ask' };
  assert.deepEqual(handle.ref.extra, expected);
  assert.equal(Object.hasOwn(f.methods('thread/start')[0].params, 'model'), false);
  assert.equal(Object.hasOwn(f.methods('thread/start')[0].params.config ?? {}, 'model_reasoning_effort'), false);
  assert.equal(f.owned().model, 'native-default-model');
  assert.equal(f.owned().provider, 'native-default-provider');
  assert.equal(f.owned().effort, 'medium');
  f.config.presets.inherited = { model: 'changed-preset', effort: 'low' };
  f.daemon.disconnect();
  const restarted = await f.create(), attached = await restarted.reattach({ ...handle.ref,
    extra: { ...handle.ref.extra, model: 'stale-ref-model', model_provider: 'stale-ref-provider', effort: 'low' } }, f.hooks);
  assert.notEqual(attached.found, 'none');
  if (attached.found === 'none') throw new Error('missing owned thread');
  assert.deepEqual(attached.handle.ref.extra, expected);
  assert.deepEqual((await restarted.findByTag(spec.tag))?.extra, expected);
  assert.deepEqual((await restarted.listOwned())[0].extra, expected);
  assert.equal(f.methods('thread/start').length, 1);
  for (const request of f.methods('thread/resume')) assert.deepEqual(request.params, resumeParams(handle.ref.id));
});

test('duplicate job launch after restart never creates another thread, worktree or initial input', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create(), spec = f.spec(), handle = await backend.launch(spec, f.hooks);
  assert.equal((await backend.launch(spec, f.hooks)).ref.id, handle.ref.id);
  const resumed = await f.restart(handle);
  assert.equal((await resumed.backend.launch(spec, f.hooks)).ref.id, handle.ref.id);
  assert.equal(f.methods('thread/start').length, 1); assert.equal(f.methods('turn/start').length, 1);
  assert.equal(f.calls.filter(argv => argv.includes('worktree') && argv.includes('add')).length, 1);
  assert.deepEqual(await resumed.backend.findByTag(spec.tag), handle.ref);
});

test('accepted thread/start with a lost response recovers by workspace and starts the saved prompt once', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create();
  f.daemon.failNext('thread/start', 'accept-drop');
  await assert.rejects(backend.launch(f.spec(), f.hooks), error => error instanceof CodexRpcError && error.ambiguous);
  assert.equal(f.owned().id, undefined); assert.equal(f.daemon.threads.size, 1);
  const restarted = await f.create(), handle = await restarted.launch(f.spec(), f.hooks);
  assert.deepEqual(f.methods('thread/name/set').map(request => request.params), [{ threadId: handle.ref.id, name: f.spec().title }]);
  assert.equal(f.daemon.threads.get(handle.ref.id)!.name, f.spec().title);
  const abort = new AbortController();
  f.ctx.sleep = async () => { abort.abort(); };
  for await (const _ of handle.turns(undefined, abort.signal)) assert.fail('initial turn is still running');
  assert.equal(f.methods('thread/start').length, 1); assert.equal(f.methods('turn/start').length, 1);
  assert.equal(f.methods('turn/start')[0].params.input[0].text, f.spec().prompt);
  assert.equal(f.methods('thread/list')[0].params.cwd, join(f.workspaceRoot, f.spec().jobId));
  assert.equal(f.owned().initialSent, true);
});

test('unresolved ambiguous thread launch refuses retries without duplicating a thread', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create();
  f.daemon.failNext('thread/start', 'drop');
  await assert.rejects(backend.launch(f.spec(), f.hooks), error => error instanceof CodexRpcError && error.ambiguous);
  for (let i = 0; i < 2; i++) await assert.rejects((await f.create()).launch(f.spec(), f.hooks), /unknown|unresolved|ambiguous/);
  assert.equal(f.methods('thread/start').length, 1); assert.equal(f.daemon.threads.size, 0);
});

test('accepted initial turn with a lost response is reconciled from its receipt after restart', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create();
  f.daemon.failNext('turn/start', 'accept-drop');
  await backend.launch(f.spec(), f.hooks);
  assert.equal(f.owned().initialSending, true); assert.notEqual(f.owned().initialSent, true);
  const thread = [...f.daemon.threads.values()][0];
  f.daemon.complete(thread.turns[0].id, [final('recovered initial result')]);
  const restarted = await f.create(), ref = await restarted.findByTag(f.spec().tag);
  assert.ok(ref);
  const attached = await restarted.reattach(ref, f.hooks); assert.notEqual(attached.found, 'none');
  if (attached.found === 'none') throw new Error('missing owned thread');
  const [row] = await take(attached.handle, 1);
  assert.equal(row.event.type, 'turn_finished');
  assert.equal('finalText' in row.event && row.event.finalText, 'recovered initial result');
  assert.equal(f.methods('turn/start').length, 1); assert.equal(f.owned().initialSent, true);
  assert.equal(f.owned().initialSending, false);
});

test('launch instructions that Codex never took are sent once more after a restart', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create();
  f.daemon.failNext('turn/start', 'drop');
  await backend.launch(f.spec(), f.hooks);
  const thread = [...f.daemon.threads.values()][0];
  for (let i = 0; i < 2; i++) {
    const restarted = await f.create(), ref = await restarted.findByTag(f.spec().tag); assert.ok(ref);
    const attached = await restarted.reattach(ref, f.hooks); assert.notEqual(attached.found, 'none');
    if (attached.found === 'none') throw new Error('missing thread');
    const rows = take(attached.handle, 1);
    await until(() => thread.turns.length === 1, 'the prompt'); if (!i) f.daemon.complete(thread.turns[0].id, [final('started')]);
    assert.deepEqual(texts(await rows), ['started']);
    f.daemon.disconnect();
  }
  assert.equal(f.methods('turn/start').length, 2); assert.equal(thread.turns.length, 1); assert.equal(f.owned().initialSending, false);
});

for (const refusal of ['no rollout', 'another error'] as const) {
  test(`launch instructions lost with the launcher: a resume refused with ${refusal} ${refusal === 'no rollout' ? 'ends the job and says so' : 'leaves it pending'}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const f = await fixture(t), h = await launchHarness(t, f); f.daemon.rejectZeroInputResume(true);
    // The launcher dies in the first turn/start, before it records a failure.
    h.deps.ledger.updateJob(h.job().jobId, { state: 'launching' }); f.daemon.failNext('turn/start', 'drop');
    await h.backend().launch(f.spec(), f.hooks); assert.equal(h.owned().initialSending, true);
    await h.restart();
    if (refusal === 'another error') f.daemon.setMethodUnavailable('thread/resume', { code: -32600, message: 'thread is locked' });
    const [result] = await reattachAll(h.deps), thread = [...f.daemon.threads.values()][0];
    const reports = h.deps.ledger.pendingOutbox(100, f.clock.now()).map(row => row.payload as SendRequest).filter(row => row.kind === 'job_status').map(row => row.job_status!);
    if (refusal === 'another error') {
      assert.equal(result.outcome, 'unreachable'); assert.equal(h.job().terminal, null); assert.equal(thread.archived, false);
    } else {
      assert.equal(result.outcome, 'lost'); assert.equal(h.job().terminal, 'failed'); assert.equal(thread.archived, true);
      assert.deepEqual(reports.at(-1)!.output, { error: 'backend_error', reason: 'the launch instructions never reached Codex; launch again if the work is still needed', settled_orphan: true });
    }
    assert.equal(f.methods('turn/start').length, 1); assert.equal(thread.turns.length, 0);
  });
}

test('a session goes on without launch instructions that stay unconfirmed, and never sends them later', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create();
  f.daemon.failNext('turn/start', 'drop'); await backend.launch(f.spec(), f.hooks);
  const thread = [...f.daemon.threads.values()][0]; thread.status = { type: 'active', activeFlags: [] };
  const ref = await backend.findByTag(f.spec().tag); assert.ok(ref);
  const attached = await backend.reattach(ref, f.hooks); if (attached.found === 'none') throw new Error('missing thread');
  let cursor = '';
  await assert.rejects(attached.handle.turns()[Symbol.asyncIterator]().next(), (error: any) => { cursor = error.cursor; return error.message === 'input_unresolved'; });
  thread.status = { type: 'idle' }; store(f, ref.id, ['later']);
  const [row] = await take(attached.handle, 1, { value: cursor }); assert.deepEqual(texts([row]), ['answer later']);
  const resumed = await f.restart(attached.handle), abort = new AbortController(); f.ctx.sleep = async () => { abort.abort(); };
  for await (const extra of resumed.handle.turns(row.cursor, abort.signal)) assert.fail(JSON.stringify(extra));
  assert.equal(f.methods('turn/start').length, 1);
});

for (const how of ['settle', 'settleOwned'] as const) {
  test(`launch instructions are not sent again behind a ${how} that ends the session while they are looked up`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const f = await fixture(t), backend = await f.create();
    f.daemon.failNext('turn/start', 'drop'); await backend.launch(f.spec(), f.hooks);
    const restarted = await f.create(), ref = await restarted.findByTag(f.spec().tag); assert.ok(ref);
    const attached = await restarted.reattach(ref, f.hooks); if (attached.found === 'none') throw new Error('missing thread');
    const read = f.daemon.holdNextResponse('thread/read'), next = attached.handle.turns()[Symbol.asyncIterator]().next(); await read.received;
    if (how === 'settle') await attached.handle.settle('cancel'); else await restarted.settleOwned!(ref, 'cancel');
    read.release(); assert.deepEqual(await next, { done: true, value: undefined });
    assert.equal(f.methods('thread/archive').length, 1); assert.equal(f.methods('turn/start').length, 1);
    assert.equal(f.owned().settled, true);
  });
}

for (const how of ['settle', 'settleOwned'] as const) for (const result of ['ends', 'fails'] as const) {
  test(`launch instructions whose lookup ends while the archive request of a ${how} is on its way ${result === 'ends' ? 'are not sent' : 'are sent once when the request fails'}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const f = await fixture(t), backend = await f.create();
    f.daemon.failNext('turn/start', 'drop'); await backend.launch(f.spec(), f.hooks);
    const restarted = await f.create(), ref = await restarted.findByTag(f.spec().tag); assert.ok(ref);
    const attached = await restarted.reattach(ref, f.hooks); if (attached.found === 'none') throw new Error('missing thread');
    const end = async () => { if (how === 'settle') await attached.handle.settle('cancel'); else await restarted.settleOwned!(ref, 'cancel'); };
    const read = f.daemon.holdNextResponse('thread/read'), archive = f.daemon.holdNextResponse('thread/archive');
    if (result === 'fails') f.daemon.failNext('thread/archive', { code: -32603, message: 'cannot archive' });
    const next = attached.handle.turns()[Symbol.asyncIterator]().next(); await read.received;
    const ending = end().then(() => 'ended', error => error.message); await archive.received;
    read.release(); await settle(); assert.equal(f.methods('turn/start').length, 1);
    archive.release(); assert.equal(await ending, result === 'ends' ? 'ended' : 'cannot archive');
    if (result === 'fails') {
      const thread = f.daemon.threads.get(ref.id)!; await until(() => thread.turns.length === 1, 'the prompt');
      f.daemon.complete(thread.turns[0].id, [final('started')]); assert.deepEqual(texts([(await next).value!]), ['started']); await end();
    } else assert.deepEqual(await next, { done: true, value: undefined });
    assert.equal(f.methods('turn/start').length, result === 'ends' ? 1 : 2); assert.equal(f.owned().settled, true);
  });
}

test('a launch goes on when the connection drops right behind the thread/start reply', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create();
  f.daemon.nextResponse('thread/start', result => { setImmediate(() => f.daemon.disconnect()); return result; });
  const handle = await backend.launch(f.spec(), f.hooks);
  assert.equal(f.methods('thread/start').length, 1); assert.equal(f.methods('turn/start').length, 1);
  assert.equal((await handle.activity()).turnRunning, true);
});

test('restart before initial dispatch resumes saved instructions when turn polling begins', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create();
  f.daemon.failNext('thread/name/set', { code: -32000, message: 'temporary name failure' });
  await assert.rejects(backend.launch(f.spec(), f.hooks), /temporary name failure/);
  assert.equal(f.methods('turn/start').length, 0); assert.equal(f.owned().prompt, f.spec().prompt);
  f.daemon.disconnect();
  const restarted = await f.create(), ref = await restarted.findByTag(f.spec().tag); assert.ok(ref);
  const attached = await restarted.reattach(ref, f.hooks); assert.notEqual(attached.found, 'none');
  if (attached.found === 'none') throw new Error('missing thread');
  assert.equal(f.methods('turn/start').length, 0);
  f.ctx.sleep = async () => {
    const turn = f.daemon.threads.get(ref.id)!.turns[0];
    f.daemon.complete(turn.id, [final('resumed instructions')]);
  };
  const [row] = await take(attached.handle, 1);
  assert.equal('finalText' in row.event && row.event.finalText, 'resumed instructions');
  assert.equal(f.methods('turn/start').length, 1);
  assert.equal(f.methods('turn/start')[0].params.input[0].text, f.spec().prompt);
});

test('ambiguous delivery acceptance is reconciled without another turn/start or losing consumed IDs', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create(), handle = await backend.launch(f.spec(), f.hooks);
  const thread = f.daemon.threads.get(handle.ref.id)!;
  f.daemon.complete(thread.turns[0].id, [final('initial')]);
  f.daemon.failNext('turn/start', 'accept-drop');
  await assert.rejects(handle.send(input(), 'start'), error => error instanceof CodexRpcError && error.ambiguous);
  const resumed = await f.restart(handle), sent = await resumed.handle.send(input(), 'start');
  assert.equal(sent.turnId, thread.turns[1].id); assert.equal(f.methods('turn/start').length, 2);
  f.daemon.complete(thread.turns[1].id, [final('accepted follow-up')]);
  const rows = await take(resumed.handle, 2);
  assert.deepEqual('consumed' in rows[1].event && rows[1].event.consumed, ['delivery-1', 'delivery-2']);
});

test('steer falls back to start across an inactive turn boundary and queue stays with launcher', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create(), handle = await backend.launch(f.spec(), f.hooks);
  const thread = f.daemon.threads.get(handle.ref.id)!;
  const steered = await handle.send(input(['steered']), 'steer');
  assert.equal(steered.turnId, thread.turns[0].id);
  assert.equal(f.methods('turn/steer')[0].params.expectedTurnId, thread.turns[0].id);
  f.daemon.complete(thread.turns[0].id, [final('steered final')]);
  const sent = await handle.send(input(['retry-as-start']), 'steer'); assert.ok(sent.turnId);
  assert.equal(sent.mode, 'start'); assert.notEqual(sent.turnId, thread.turns[0].id);
  assert.equal((await handle.send(input(['retry-as-start']), 'steer')).turnId, sent.turnId);
  await assert.rejects(handle.send(input(['queued']), 'queue'), /queue belongs to launcher/);
  assert.equal(f.methods('turn/steer').length, 1); assert.equal(f.methods('turn/start').length, 2);
  await assert.rejects(handle.send({ items: [{ ...input().items[0], deliveryId: 'oversized', text: '界'.repeat(40000) }] }, 'start'), /input_too_large/);
  assert.equal(f.methods('turn/start').length, 2);
});

test('definite steer rejection clears reservations and the same delivery retries once after restart and turn completion', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks);
  const thread = f.daemon.threads.get(handle.ref.id)!;
  f.daemon.failNext('turn/steer', { code: -32602, message: 'turn completed before steer acceptance' });
  await assert.rejects(handle.send(input(['boundary-retry']), 'steer'), error => error instanceof CodexRpcError && !error.ambiguous);
  const clientId = f.methods('turn/steer')[0].params.clientUserMessageId;
  for (const prefix of ['sending:', 'consumed:', 'sent:']) assert.equal(f.store.has(prefix + clientId), false);
  f.daemon.complete(thread.turns[0].id, [final('old turn finished')]);
  const resumed = await f.restart(handle), sent = await resumed.handle.send(input(['boundary-retry']), 'steer');
  assert.equal(sent.mode, 'start'); assert.equal(sent.backendInputId, clientId);
  assert.notEqual(sent.turnId, thread.turns[0].id);
  assert.equal((await resumed.handle.send(input(['boundary-retry']), 'steer')).turnId, sent.turnId);
  assert.equal(f.methods('turn/steer').length, 1); assert.equal(f.methods('turn/start').length, 2);
  assert.equal(thread.turns.flatMap(turn => turn.items).filter(item => item.clientId === clientId).length, 1);
});

test('definite start rejection clears reservations while ambiguous rejection retains them', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks);
  f.daemon.complete(f.daemon.threads.get(handle.ref.id)!.turns[0].id, [final('initial')]);
  f.daemon.failNext('turn/start', { code: -32602, message: 'definite rejection' });
  await assert.rejects(handle.send(input(['start-retry']), 'start'), error => error instanceof CodexRpcError && !error.ambiguous);
  const rejected = f.methods('turn/start').at(-1)!.params.clientUserMessageId;
  for (const prefix of ['sending:', 'consumed:', 'sent:']) assert.equal(f.store.has(prefix + rejected), false);
  const sent = await handle.send(input(['start-retry']), 'start'); assert.ok(sent.turnId);
  assert.equal(sent.backendInputId, rejected);
  f.daemon.complete(sent.turnId, [final('retry accepted')]);
  f.daemon.failNext('turn/start', 'drop');
  await assert.rejects(handle.send(input(['ambiguous-no-receipt']), 'start'), error => error instanceof CodexRpcError && error.ambiguous);
  const ambiguous = f.methods('turn/start').at(-1)!.params.clientUserMessageId;
  assert.equal(f.store.get('sending:' + ambiguous), handle.ref.id);
  assert.deepEqual(JSON.parse(f.store.get('consumed:' + ambiguous)!), ['ambiguous-no-receipt']);
  // Codex never took it: another connection finds the thread idle and no trace of the input.
  const resumed = await f.restart(handle), count = f.methods('turn/start').length;
  const again = await resumed.handle.send(input(['ambiguous-no-receipt']), 'start');
  assert.deepEqual(await resumed.handle.send(input(['ambiguous-no-receipt']), 'start'), again);
  assert.equal(f.methods('turn/start').length, count + 1);
  const thread = f.daemon.threads.get(handle.ref.id)!;
  assert.deepEqual(thread.turns.filter(turn => turn.items.some(item => item.clientId === ambiguous)).map(turn => turn.id), [again.turnId]);
});

test('a lost input is not sent again on the connection that carried it', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks), thread = f.daemon.threads.get(handle.ref.id)!;
  f.daemon.complete(thread.turns[0].id, [final('initial')]);
  // No usable reply on a connection that stays open: Codex may still take the input.
  f.daemon.nextResponse('turn/start', () => ({}));
  await assert.rejects(handle.send(input(['late']), 'start')); thread.turns.pop(); thread.status = { type: 'idle' };
  for (let i = 0; i < 2; i++) await assert.rejects(handle.send(input(['late']), 'start'), /^Error: input_unresolved$/);
  assert.equal(f.methods('turn/start').length, 2); assert.equal(f.daemon.connections(), 1);
  f.daemon.disconnect(); await until(() => !f.daemon.peers(), 'the lost connection');
  assert.ok((await handle.send(input(['late']), 'start')).turnId); assert.equal(f.methods('turn/start').length, 3);
});

for (const doubt of ['a turn in progress', 'a thread that is not idle', 'a turn that is too large to read', 'an unreadable history'] as const) {
  test(`a lost input is not sent again while there is ${doubt}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks), thread = f.daemon.threads.get(handle.ref.id)!;
    f.daemon.complete(thread.turns[0].id, [final('initial')]);
    f.daemon.failNext('turn/start', 'drop'); await assert.rejects(handle.send(input(['lost']), 'start'));
    if (doubt === 'a turn in progress') thread.turns.push({ id: 'other', status: 'inProgress', items: [] });
    if (doubt === 'a thread that is not idle') thread.status = { type: 'active', activeFlags: [] };
    if (doubt === 'a turn that is too large to read') f.daemon.setTurnSize(thread.turns[0].id, 65 * 1024 * 1024);
    if (doubt === 'an unreadable history') f.daemon.setMethodUnavailable('thread/turns/list', { code: -32603, message: 'broken' });
    await assert.rejects(handle.send(input(['lost']), 'start'), /^Error: input_unresolved$/); assert.equal(f.methods('turn/start').length, 2);
    if (doubt === 'a turn in progress') thread.turns.pop();
    thread.status = { type: 'idle' }; f.daemon.setTurnSize(thread.turns[0].id, 0); f.daemon.setMethodUnavailable('thread/turns/list');
    assert.ok((await handle.send(input(['lost']), 'start')).turnId); assert.equal(f.methods('turn/start').length, 3);
  });
}

test('a lost input that Codex takes behind the history read is not sent again', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks), thread = f.daemon.threads.get(handle.ref.id)!;
  f.daemon.complete(thread.turns[0].id, [final('initial')]);
  f.daemon.failNext('turn/start', 'drop'); await assert.rejects(handle.send(input(['lost']), 'start'));
  const clientId = f.methods('turn/start')[1].params.clientUserMessageId;
  // It starts and ends between the history read and the idle read, so the thread looks idle.
  f.daemon.nextResponse('thread/read', result => { thread.turns.push({ id: 'late', status: 'completed', items: [{ type: 'userMessage', clientId }] }); return result; });
  await assert.rejects(handle.send(input(['lost']), 'start'), /^Error: input_unresolved$/);
  assert.equal((await handle.send(input(['lost']), 'start')).turnId, 'late'); assert.equal(f.methods('turn/start').length, 2);
});

test('an input lost with the connection is delivered by the real lane, and the next input follows it', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), h = await launchHarness(t, f), handle = await h.backend().launch(f.spec(), f.hooks), thread = f.daemon.threads.get(handle.ref.id)!;
  h.deps.ledger.updateJob(h.job().jobId, { state: 'running', sessionRef: handle.ref });
  f.daemon.complete(thread.turns[0].id, [final('initial')]);
  const lane = createLane(h.job(), {
    ledger: h.deps.ledger, outbox: createOutbox({ ledger: h.deps.ledger, clock: f.clock, log: f.log, hub: { async send() { throw new Error('no real hub'); }, async receipt() {} } }),
    jobs: h.deps.jobs, clock: f.clock, log: f.log, self: 'peer_launcher', caps: await h.backend().capabilities(),
    dir: { name: id => id, isOperator: () => false, operatorPeerId: () => undefined },
    hub: { async fetchBlob() { throw new Error('no blobs'); }, async putBlob() { throw new Error('no blobs'); } }, uploads: createUploadGate(),
    async deliver() { return { pushed: false }; }, onActivity() {}, onEnded() {},
  });
  try {
    lane.attach(handle); await until(() => h.job().turns === 1, 'the first turn');
    f.daemon.failNext('turn/start', 'drop');
    const first = threadDelivery(h.job().threadId, h.job().requester, 'first', 'wake'), second = threadDelivery(h.job().threadId, h.job().requester, 'second', 'wake_idle');
    await assert.rejects(lane.handleMessage(first)); assert.equal(await lane.handleMessage(second), 'buffered');
    for (let i = 0; i < 2; i++) {
      await until(() => { f.clock.advance(1000); return thread.turns.length === i + 2; }, `input ${i + 1}`);
      f.daemon.complete(thread.turns[i + 1].id, [final(`done ${i + 1}`)]);
    }
    await until(() => { f.clock.advance(1000); return h.job().turns === 3; }, 'both turns');
    assert.deepEqual(h.deps.ledger.inputs(h.job().jobId, ['consumed']).map(row => row.deliveryId), [first.delivery_id, second.delivery_id]);
    assert.equal(f.methods('turn/start').length, 4);
  } finally { await lane.stop(); }
});

/** The whole daemon on the native backend: dispatcher, lane, outbox and hub. */
async function daemonHarness(t: TestContext) {
  const f = await fixture(t), h = await harness(t, { cfg: { backends: [{ id: 'codex-app-server', module: 'unused', config: {} }], projects: { repo: { repo_root: f.repo, base_ref: 'base' } },
    policies: { default: { backends: ['codex-app-server'], permission_modes: ['ask'], projects: ['repo'], max_sessions: 3, max_open_sessions: 5, launches_per_hour: 30 } } } });
  f.ctx.now = () => new Date(h.clock.now()); f.ctx.sleep = (ms, signal) => h.clock.sleep(ms, signal);
  const restart = async () => { await h.restart({ backends: new Map([['codex-app-server', await f.create()]]) }); f.daemon.disconnect(); };
  await restart();
  return { f, h, restart, input: { backend: 'codex-app-server', preset: 'inherited' }, thread: () => [...f.daemon.threads.values()][0],
    receipts: (id: string) => h.receipts().filter(r => r.delivery_id === id),
    pass: (cond: () => boolean, what: string) => until(() => { h.clock.advance(5000); return cond(); }, what) };
}
for (const lost of ['before Codex took it', 'after Codex took it', 'without an answer on a live connection'] as const) {
  test(`a message lost ${lost} gets one final receipt, and it is true`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), { f, h } = s, { thread } = await launched(h, s.input), turns = s.thread().turns;
    f.daemon.complete(turns[0].id, [final('initial')]); await until(() => h.replies(thread).length === 1, 'the first reply');
    if (lost === 'without an answer on a live connection') f.daemon.nextResponse('turn/start', () => { turns.pop(); s.thread().status = { type: 'idle' }; return {}; });
    else f.daemon.failNext('turn/start', lost === 'before Codex took it' ? 'drop' : 'accept-drop');
    const d = message(thread, REQUESTER, 'please continue'); await h.push('delivery', d);
    await until(() => h.log.entries.some(e => e.msg === 'session lane operation failed'), 'the failed send'); await settle();
    assert.deepEqual(s.receipts(d.delivery_id), []);
    if (lost === 'without an answer on a live connection') {
      await s.pass(() => s.receipts(d.delivery_id).length > 0, 'the receipt');
      assert.equal(h.replies(thread).filter(r => /may not have reached the agent/.test(r.content.text)).length, 1); assert.equal(turns.length, 1);
    } else {
      await s.pass(() => turns.length === 2, 'the message'); f.daemon.complete(turns[1].id, [final('continued')]);
      await s.pass(() => s.receipts(d.delivery_id).length > 0, 'the receipt');
      assert.deepEqual(h.replies(thread).at(-1)!.metadata!['launch.consumed'], [d.message.message_id]);
    }
    for (let i = 0; i < 20; i++) { h.clock.advance(5000); await settle(5); }
    assert.deepEqual(s.receipts(d.delivery_id), [{ delivery_id: d.delivery_id, ...(turns.length === 2 ? { state: 'processed' } : { state: 'failed', note: 'unconfirmed' }) }]);
    assert.equal(turns.length, lost === 'without an answer on a live connection' ? 1 : 2);
  });
}

const REFUSED = 'the session no longer has the permissions of its job (Codex effective policy mismatch), so nothing is sent to it; settle or cancel the job, and launch again if the work is still needed';
for (const [why, how] of [['Codex started again', 'settle'], ['Codex started again', 'cancel'], ['the launcher and Codex started again', 'settle'], ['the launcher and Codex started again', 'cancel']] as const) {
  test(`a message to a session that has other permissions than its job since ${why} fails within 30 s and says why, and a ${how} still ends the job`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), { f, h } = s, job = await launched(h, s.input);
    f.daemon.complete(s.thread().turns[0].id, [final('initial')]); await until(() => h.replies(job.thread).length === 1, 'the reply');
    await until(() => h.inspect(l => l.pendingOutbox(1, Number.MAX_SAFE_INTEGER)).length === 0, 'the posts noted as sent');
    s.thread().effective!.approvalPolicy = 'never'; f.daemon.startAgain(); if (why !== 'Codex started again') await s.restart();
    await until(() => f.daemon.peers() === 0 || why !== 'Codex started again', 'the end of the connection');
    for (const [text, priority] of [['one', 'wake'], ['two', 'wake_idle']] as const) {
      const d = message(job.thread, REQUESTER, text); d.message.priority = priority; await h.push('delivery', d);
      for (let n = 0; n < 30 && !s.receipts(d.delivery_id).length; n++) { h.clock.advance(1000); await settle(10); }
      assert.deepEqual(s.receipts(d.delivery_id), [{ delivery_id: d.delivery_id, state: 'failed', note: REFUSED }]);
    }
    assert.equal(s.thread().turns.length, 1); assert.equal(h.statuses(job.jobId).length, 2, 'the job goes on');
    const end = await askEnd(s, how, job); for (let n = 0; n < 40 && h.statuses(job.jobId).length < 3; n++) { h.clock.advance(1000); await settle(10); }
    assert.deepEqual(h.statuses(job.jobId).slice(2).map(x => x.state), [end.state]); await until(() => s.receipts(end.d!.delivery_id).length > 0, 'the receipt');
    assert.deepEqual(s.receipts(end.d!.delivery_id).map(r => r.state), ['processed']); assert.equal(s.thread().turns.length, 1);
    for (let n = 0; n < 12 && !s.thread().archived; n++) { h.clock.advance(10_000); await settle(10); } assert.equal(s.thread().archived, true, 'the session is ended too');
  });
}
for (const how of ['settle', 'cancel'] as const) {
  test(`a turn that runs in a session with other permissions than its job is stopped when a ${how} ends the job behind a restart of the launcher`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), { h } = s, job = await launched(h, s.input), [turn] = s.thread().turns; s.thread().effective!.approvalPolicy = 'never'; await s.restart(); await settle();
    const { state } = await askEnd(s, how, job); for (let n = 0; n < 20 && !s.thread().archived; n++) { h.clock.advance(10_000); await settle(10); }
    assert.deepEqual(h.statuses(job.jobId).slice(2).map(x => x.state), [state]); assert.deepEqual([turn.status, s.thread().archived], ['interrupted', true]);
    const count = s.f.methods('thread/resume').length; for (let n = 0; n < 5; n++) { h.clock.advance(60_000); await settle(5); } assert.equal(s.f.methods('thread/resume').length, count); assert.equal(h.inspect(l => l.job(job.jobId)!.reattachPending), false);
  });
}
/** No connection to Codex can be made until the function that this returns is called. */
function codexAway(f: Awaited<ReturnType<typeof fixture>>) {
  for (let n = 0; n < 200; n++) f.daemon.failNext('initialize', 'drop');
  f.daemon.disconnect(); return () => { f.daemon.clearFailures('initialize'); f.daemon.disconnect(); };
}
for (const how of ['settle', 'cancel'] as const) for (const turn of ['runs', 'has ended'] as const) {
  test(`a stored ${how} ends the job behind a restart of the launcher when Codex then has the session with other permissions, and its turn ${turn}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), { f, h } = s, job = await launched(h, s.input), [first] = s.thread().turns;
    if (turn === 'has ended') { f.daemon.complete(first.id, [final('initial')]); await until(() => h.replies(job.thread).length === 1, 'the reply'); }
    await until(() => h.inspect(l => l.pendingOutbox(1, Number.MAX_SAFE_INTEGER)).length === 0, 'the posts noted as sent');
    const back = codexAway(f), { d, state } = await askEnd(s, how, job); await until(() => /session (?:end not finished|cancel failed)/.test(h.log.text()), 'the first try'); await settle(20);
    assert.equal(h.statuses(job.jobId).length, 2); h.daemon.crash(); s.thread().effective!.approvalPolicy = 'never'; back(); await s.restart();
    for (let n = 0; n < 60 && !(s.thread().archived && h.statuses(job.jobId).length > 2); n++) { h.clock.advance(5000); await settle(5); }
    assert.deepEqual(h.statuses(job.jobId).slice(2).map(x => x.state), [state]); assert.deepEqual([first.status, s.thread().archived], [turn === 'runs' ? 'interrupted' : 'completed', true]);
    await until(() => s.receipts(d!.delivery_id).length > 0 && s.receipts(job.d.delivery_id).length > 0, 'the receipts'); for (let n = 0; n < 5; n++) { h.clock.advance(60_000); await settle(5); }
    assert.deepEqual([s.receipts(d!.delivery_id), s.receipts(job.d.delivery_id)].map(r => r.map(x => x.state)), [['processed'], [turn === 'runs' ? 'failed' : 'processed']]);
    assert.equal(h.statuses(job.jobId).length, 3); assert.equal(s.thread().turns.length, 1);
  });
}
test('a turn is stopped as soon as Codex refuses its session for a stored settle, also when Codex was away for hours', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await daemonHarness(t), { f, h } = s, job = await launched(h, s.input), [turn] = s.thread().turns, back = codexAway(f); await askEnd(s, 'settle', job); await until(() => /session end not finished/.test(h.log.text()), 'the first try');
  await s.restart(); await settle(20); for (let n = 0; n < 12; n++) { h.clock.advance(600_000); await settle(5); } assert.equal(h.statuses(job.jobId).length, 2); s.thread().effective!.approvalPolicy = 'never'; back();
  await until(() => { if (h.statuses(job.jobId).length < 3) h.clock.advance(30_000); return h.statuses(job.jobId).length > 2; }, 'the end'); await until(() => s.thread().archived === true, 'the archive, without another look of the clock'); assert.equal(turn.status, 'interrupted');
});
/** Codex will not give the session of the job back, whatever the launcher asks: somebody archived its thread, or its record is gone. */
function threadGone(s: Awaited<ReturnType<typeof daemonHarness>>, why: 'archived' | 'no rollout') {
  if (why === 'archived') s.thread().archived = true;
  else for (const method of ['thread/resume', 'thread/archive']) s.f.daemon.setMethodUnavailable(method, { code: -32600, message: `no rollout found for thread id ${s.thread().id}` });
}
for (const why of ['archived', 'no rollout'] as const) for (const when of ['after the refusal', 'before it, while Codex is away', 'before it, and the launcher starts again'] as const) {
  test(`a settle ends the job at once when Codex will not give its session back (${why}), and it was sent ${when}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), { f, h } = s, job = await launched(h, s.input); h.daemon.crash(); f.daemon.complete(s.thread().turns[0].id, [final('the result')]); threadGone(s, why);
    const back = when === 'after the refusal' ? undefined : codexAway(f); await s.restart(); await settle(20); const { d } = await askEnd(s, 'settle', job), waits = message(job.thread, REQUESTER, 'go on');
    if (back) {
      await settle(20); assert.equal(h.statuses(job.jobId).length, 2); if (when === 'before it, and the launcher starts again') { h.daemon.crash(); back(); await s.restart(); } else { back(); }
      for (let n = 0; n < 4 && h.statuses(job.jobId).length < 3; n++) { h.clock.advance(30_000); await settle(20); }
    }
    await until(() => h.statuses(job.jobId).length === 3, 'the end'); assert.deepEqual([h.statuses(job.jobId)[2].state, (h.statuses(job.jobId)[2].output as { ended?: string }).ended], ['succeeded', 'settled']); await h.push('delivery', waits);
    for (let n = 0; n < 3; n++) { h.clock.advance(600_000); await settle(10); } const asked = f.methods('thread/resume').length; for (let n = 0; n < 3; n++) { h.clock.advance(600_000); await settle(5); }
    assert.equal(f.methods('thread/resume').length, asked, 'nothing is left to ask for'); await until(() => s.receipts(waits.delivery_id).length > 0, 'the receipts');
    assert.deepEqual([d!, job.d, waits].map(x => s.receipts(x.delivery_id).map(r => [r.state, r.note])), [[['processed', undefined]], [['failed', 'session_ended']], [['failed', 'session_ended']]]); assert.equal(h.statuses(job.jobId).length, 3);
  });
}
test('messages for a session that Codex will not give back wait as before, and the job goes on until its end is asked for', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await daemonHarness(t), { h } = s, job = await launched(h, s.input), d = message(job.thread, REQUESTER, 'go on'); h.daemon.crash(); threadGone(s, 'archived'); await s.restart(); await h.push('delivery', d);
  for (let n = 0; n < 10; n++) { h.clock.advance(60_000); await settle(5); } assert.deepEqual([s.receipts(d.delivery_id), h.statuses(job.jobId).length], [[], 2]);
  await askEnd(s, 'cancel', job); await until(() => s.receipts(d.delivery_id).length > 0 && h.statuses(job.jobId).length > 2, 'the end and the receipt'); assert.deepEqual([h.statuses(job.jobId)[2].state, s.receipts(d.delivery_id).map(r => r.note)], ['cancelled', ['session_ended']]);
});
for (const [name, fail] of [['a lost connection', 'drop'], ['another error', { code: -32603, message: 'broken' }], ['the refusal of another thread', { code: -32600, message: 'session native-99 is archived. Run it.' }], ['an unknown wording', { code: -32600, message: 'this session was put away' }]] as const) {
  test(`a settle goes on waiting for its session when the answer of Codex is no clear refusal: ${name}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), { f, h } = s, job = await launched(h, s.input); h.daemon.crash(); f.daemon.complete(s.thread().turns[0].id, [final('the result')]);
    for (let n = 0; n < 40; n++) f.daemon.failNext('thread/resume', fail); await s.restart(); await settle(20); const { d } = await askEnd(s, 'settle', job);
    for (let n = 0; n < 6; n++) { h.clock.advance(30_000); await settle(5); } assert.ok(f.methods('thread/resume').length > 2); assert.deepEqual([h.statuses(job.jobId).length, s.receipts(d!.delivery_id)], [2, []]);
    f.daemon.clearFailures('thread/resume'); for (let n = 0; n < 40 && h.statuses(job.jobId).length < 3; n++) { h.clock.advance(30_000); await settle(10); }
    assert.deepEqual([h.statuses(job.jobId)[2]?.state, h.replies(job.thread).map(r => r.content.text)], ['succeeded', ['the result']]);
  });
}
for (const [how, lost] of [['settle', false], ['settle', true], ['cancel', false], ['cancel', true], ['idle', false], ['idle', true]] as const) {
  test(`a thread that another client archives while the launcher runs${lost ? ', with its connection lost,' : ''} does not keep the job open behind ${how === 'idle' ? 'an idle end' : `a ${how}`}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), { f, h } = s, job = await launched(h, s.input); f.daemon.complete(s.thread().turns[0].id, [final('initial')]); await until(() => h.replies(job.thread).length === 1, 'the reply');
    s.thread().archived = true; if (lost) f.daemon.disconnect(); await settle(20); const { d, state, ended } = await askEnd(s, how, job); for (let n = 0; n < 15 && h.statuses(job.jobId).length < 3; n++) { h.clock.advance(1000); await settle(5); }
    assert.deepEqual(h.statuses(job.jobId).slice(2).map(x => [x.state, (x.output as { ended?: string }).ended]), [[state, ended]]); if (d) { await until(() => s.receipts(d.delivery_id).length > 0, 'the receipt'); assert.deepEqual(s.receipts(d.delivery_id).map(r => r.state), ['processed']); }
    assert.equal(h.inspect(l => l.counts().open), 0); assert.notEqual(f.owned(`vl-${job.jobId}`).settled, true, 'the launcher did not archive it');
  });
}
/** Holds back the time limits of requests to Codex, and no other timer: the client of the hub has its own. Returns what lets them run out. */
function holdTimeLimits(t: TestContext) {
  const real = globalThis.setTimeout, held: Array<() => void> = []; const back = () => { globalThis.setTimeout = real; }; t.after(back);
  globalThis.setTimeout = ((fn: () => void, ms?: number, ...rest: unknown[]) => { if (ms === 15_000) held.push(fn); return real(fn, ms, ...rest as []); }) as typeof setTimeout;
  return () => { back(); for (const fn of held) fn(); };
}
for (const lost of ['Codex takes it and gives no answer', 'Codex takes it and the connection drops', 'the connection drops before Codex has it'] as const) {
  test(`a wrap-up prompt whose answer is lost still gives the summary once: ${lost}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), { f, h } = s, job = await launched(h, { ...s.input, idle: { wrapup_turn: true, wrapup_after: '25m' } }), { turns } = s.thread(), mute = lost === 'Codex takes it and gives no answer', starts = () => f.methods('turn/start').length;
    f.daemon.complete(turns[0].id, [final('the result')]); await until(() => h.replies(job.thread).length === 1, 'the reply'); await until(() => h.inspect(l => l.pendingOutbox(1, Number.MAX_SAFE_INTEGER)).length === 0, 'the posts noted as sent');
    if (mute) f.daemon.holdNextResponse('turn/start'); else f.daemon.failNext('turn/start', lost === 'Codex takes it and the connection drops' ? 'accept-drop' : 'drop'); const before = starts();
    for (let n = 0; n < 24; n++) { h.clock.advance(60_000); await settle(5); } const runOut = mute ? holdTimeLimits(t) : undefined;
    for (let n = 0; n < 10 && starts() === before; n++) { h.clock.advance(60_000); await settle(20); } assert.equal(starts(), before + 1); await settle(20); runOut?.(); for (let n = 0; n < 20; n++) { h.clock.advance(1000); await settle(5); }
    assert.deepEqual([turns.length, turns[1].status, starts() - before, h.statuses(job.jobId).length], [2, 'inProgress', lost === 'the connection drops before Codex has it' ? 2 : 1, 2]); f.daemon.complete(turns[1].id, [final('the summary')]);
    for (let n = 0; n < 60 && h.statuses(job.jobId).length < 3; n++) { h.clock.advance(1000); await settle(5); }
    assert.deepEqual([h.statuses(job.jobId).slice(2).map(x => [x.state, (x.output as { ended?: string }).ended, (x.output as { summary?: string }).summary]), h.replies(job.thread).map(r => r.content.text)], [[['succeeded', 'idle_wrapup', 'the summary']], ['the result', 'the summary']]);
  });
}
test('a job whose thread another client archives in a turn ends by its idle clock too when the connection was lost before the end of that turn', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await daemonHarness(t), { f, h } = s, job = await launched(h, s.input), thread = s.thread(); assert.equal(h.inspect(l => l.job(job.jobId)!.sessionKind), 'turn_running');
  f.daemon.disconnect(); thread.archived = true; thread.turns[0].status = 'interrupted'; thread.status = { type: 'notLoaded' }; await settle(20); const { state, ended } = await askEnd(s, 'idle', job);
  for (let n = 0; n < 60 && h.statuses(job.jobId).length < 3; n++) { h.clock.advance(1000); await settle(5); } assert.deepEqual(h.statuses(job.jobId).slice(2).map(x => [x.state, (x.output as { ended?: string }).ended]), [[state, ended]]);
});
test('the activity of a session says that Codex does not give it back only when that answer is final', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks), { id } = handle.ref, ask = () => { f.daemon.disconnect(); return settle(20).then(() => handle.activity()); };
  for (const other of ['drop', { code: -32603, message: 'broken' }, { code: -32600, message: 'session native-99 is archived. Run it.' }] as const) { f.daemon.failNext('thread/resume', other); await assert.rejects(ask(), e => !(e instanceof SessionKept)); }
  f.daemon.threads.get(id)!.archived = true; await assert.rejects(ask(), SessionKept); f.daemon.threads.get(id)!.archived = false; assert.equal((await ask()).turnRunning, true);
});
test('the worktree of a session that another client archived stays, and the log says so once; one that is only not settled yet has no line', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await daemonHarness(t), { f, h } = s, first = await launched(h, s.input); f.daemon.complete(s.thread().turns[0].id, [final('one')]); await until(() => h.replies(first.thread).length === 1, 'the reply');
  const { workspace } = f.owned(`vl-${first.jobId}`), backend = await f.create(), look = () => backend.cleanupWorkspace!(h.inspect(l => l.job(first.jobId)!.sessionRef!)), said = () => h.log.entries.filter(e => /^workspace /.test(e.msg));
  assert.deepEqual(await look(), { removed: false, reason: 'session_not_settled' }); s.thread().archived = true; await askEnd(s, 'settle', first); await until(() => h.statuses(first.jobId).length === 3, 'the end');
  for (let n = 0; n < 9 * 24; n++) { h.clock.advance(3600_000); await settle(2); } await until(() => said().length > 0, 'the line'); await settle();
  assert.deepEqual(said().map(e => [/another client archived/.test(e.msg), e.meta]), [[true, { jobId: first.jobId, path: workspace }]]); await stat(workspace); assert.deepEqual(await look(), { removed: false, reason: 'session_kept' });
  // Somebody opens the thread again, and it has not been settled yet.
  s.thread().archived = false; const again = await (await f.create()).reattach(h.inspect(l => l.job(first.jobId)!.sessionRef!), f.hooks); assert.equal(again.found, 'live'); assert.deepEqual(await look(), { removed: false, reason: 'session_not_settled' });
  if (again.found === 'live') await again.handle.settle('lost'); assert.deepEqual(await look(), { removed: true }); assert.deepEqual(await look(), { removed: false, reason: 'missing_workspace_metadata' });
});
test('a worktree goes once its session is settled, also when Codex did not give that back before', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create(), handle = await backend.launch(f.spec(), f.hooks), thread = f.daemon.threads.get(handle.ref.id)!, look = () => backend.cleanupWorkspace!(handle.ref);
  f.daemon.complete(thread.turns[0].id, [final('one')]); await handle.activity(); thread.archived = true; await assert.rejects(handle.settle('lost'), SessionKept); assert.deepEqual(await look(), { removed: false, reason: 'session_kept' });
  thread.archived = false; await handle.settle('lost'); assert.deepEqual(await look(), { removed: true });
});
/** An idle job whose launcher dies while its wrap-up prompt is on the way to Codex. */
for (const [had, parked] of [['before Codex has it', false], ['before Codex has it', true], ['behind it', false], ['behind it', true]] as const) for (const then of ['nothing', 'a message', 'a settle'] as const) {
  test(`a launcher that dies ${had} sends the wrap-up prompt to Codex once in all${parked ? ', also to a parked session' : ''}, and then comes ${then}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), { f, h } = s, job = await launched(h, { ...s.input, idle: { wrapup_turn: true, wrapup_after: parked ? '1h' : '25m' } }), { turns } = s.thread(), ends = () => h.statuses(job.jobId).slice(2).map(x => x.output as { ended?: string; summary?: string });
    f.daemon.complete(turns[0].id, [final('the result')]); await until(() => h.replies(job.thread).length === 1, 'the reply'); await until(() => h.inspect(l => l.pendingOutbox(1, Number.MAX_SAFE_INTEGER)).length === 0, 'the posts noted as sent');
    f.daemon.failNext('turn/start', 'ignore'); const starts = f.methods('turn/start').length; if (had === 'behind it') { f.daemon.clearFailures('turn/start'); f.daemon.holdNextResponse('turn/start'); }
    for (let n = 0; n < 70 && f.methods('turn/start').length === starts; n++) { h.clock.advance(60_000); await settle(5); } assert.equal(f.methods('turn/start').length, starts + 1); assert.equal(f.methods('thread/unsubscribe').length, parked ? 1 : 0);
    await s.restart(); const d = then === 'nothing' ? undefined : message(job.thread, REQUESTER, 'one more thing'); if (then === 'a settle') d!.message.metadata = { 'launch.control': 'settle' }; else if (d) d.message.priority = 'wake_idle'; if (d) await h.push('delivery', d);
    const pass = async (done: () => boolean, what: string) => { for (let n = 0; n < 60 && !done(); n++) { h.clock.advance(1000); await settle(5); } assert.ok(done(), what); };
    if (then !== 'a settle') { await pass(() => turns.length === 2, 'the wrap-up turn'); for (let n = 0; n < 5; n++) { h.clock.advance(1000); await settle(5); } assert.equal(turns.length, 2); f.daemon.complete(turns[1].id, [final('the summary')]); }
    if (then === 'a message') { await pass(() => turns.length === 3, 'the turn of the message'); f.daemon.complete(turns[2].id, [final('the answer')]); }
    if (d) await pass(() => s.receipts(d.delivery_id).length > 0, 'the receipt'); if (then !== 'a message') await pass(() => ends().length > 0, 'the end');
    if (d) assert.deepEqual(s.receipts(d.delivery_id).map(r => [r.state, r.note]), [['processed', undefined]]); const wraps = turns.filter(turn => turn.items.some(i => i.type === 'userMessage' && i.clientId === (turns[1]?.items[0].clientId)));
    if (then === 'nothing') assert.deepEqual(ends().map(x => [x.ended, h.replies(job.thread).map(r => r.content.text)]), [['idle_wrapup', ['the result', 'the summary']]]); if (then === 'a settle') assert.deepEqual(ends().map(x => x.ended), ['settled']); else assert.equal(wraps.length, 1);
  });
}
for (const how of ['Codex starts again, the turn is interrupted', 'only the connection is lost, the turn ends'] as const) {
  test(`a stored cancel while Codex is away during the wrap-up turn ends the job as cancelled and pushes nothing (${how})`, { timeout: 30_000, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), { f, h } = s, origin = join(f.dir, 'origin.git');
    await f.git('init', '--bare', origin); await f.git('-C', f.repo, 'remote', 'add', 'origin', origin);
    const job = await launched(h, { ...s.input, idle: { wrapup_turn: true, wrapup_after: '25m' }, deliver: { push_branch: true } }), { turns } = s.thread();
    f.daemon.complete(turns[0].id, [final('the result')]); await until(() => h.replies(job.thread).length === 1, 'the result');
    for (let k = 0; k < 40 && turns.length < 2; k++) { h.clock.advance(60_000); await settle(5); }
    assert.equal(turns.length, 2, 'the wrap-up turn'); await settle(20);
    for (let k = 0; k < 5000; k++) f.daemon.failNext('initialize', 'drop');
    if (how.startsWith('Codex')) f.daemon.startAgain();
    else { f.daemon.disconnect(); f.daemon.complete(turns[1].id, [final('the summary')]); }
    await settle(20); h.clock.advance(1000); await settle(10);
    const stop = message(job.thread, REQUESTER, 'cancel');
    Object.assign(stop.message, { kind: 'job_status', job_status: { job_id: job.jobId, sequence: 1, state: 'cancelled' } });
    void h.push('delivery', stop).catch(() => {});
    await until(() => h.inspect(l => l.kv('lane:' + job.jobId).get('cancel') !== undefined || l.job(job.jobId)!.state === 'ended'), 'the stored cancel');
    for (let k = 0; k < 36; k++) { h.clock.advance(5000); await settle(3); }
    assert.equal(h.statuses(job.jobId).length, 2);
    f.daemon.clearFailures('initialize');
    for (let k = 0; k < 90 && h.statuses(job.jobId).length < 3; k++) { h.clock.advance(1000); await settle(8); }
    await settle(40);
    assert.deepEqual(h.statuses(job.jobId).slice(2).map(x => [x.state, (x.output as { ended?: string; pushed?: boolean }).ended, (x.output as { pushed?: boolean }).pushed]), [['cancelled', undefined, undefined]]);
    assert.deepEqual(s.receipts(stop.delivery_id).map(r => r.state), ['processed']);
    if (!how.startsWith('Codex')) assert.deepEqual(h.replies(job.thread).map(r => r.content.text), ['the result', 'the summary']);
    assert.equal(await f.git('-C', origin, 'for-each-ref', '--format=%(refname:short)'), '');
    assert.equal(s.thread().archived, true);
  });
}
test('a reattach says apart which answers of Codex are final: archived, or no record of a thread that has its prompt', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks), { id } = handle.ref, again = async () => { f.daemon.disconnect(); return (await f.create()).reattach(handle.ref, f.hooks); };
  const gone = { code: -32600, message: `no rollout found for thread id ${id}` }; f.daemon.failNext('thread/resume', gone); await assert.rejects(again(), SessionKept);
  for (const other of ['drop', { ...gone, code: -32603 }, { code: -32600, message: 'no rollout found for thread id native-99' }] as const) { f.daemon.failNext('thread/resume', other); await assert.rejects(again(), e => !(e instanceof SessionKept)); }
  t.mock.timers.enable({ apis: ['setTimeout'] }); f.daemon.failNext('thread/resume', 'ignore'); const seen = f.methods('thread/resume').length, late = assert.rejects(again(), /response_timeout/);
  while (f.methods('thread/resume').length === seen) await new Promise(setImmediate); t.mock.timers.tick(15_000); await late; t.mock.timers.reset();
  f.daemon.threads.get(id)!.archived = true; await assert.rejects(again(), SessionKept);
  // A prompt that is still on its way, or that never arrived, is no final answer.
  f.store.set('session:' + f.spec().tag, JSON.stringify({ ...f.owned(), initialSent: false, initialSending: false })); f.daemon.threads.get(id)!.archived = false; f.daemon.failNext('thread/resume', gone);
  await assert.rejects(again(), e => !(e instanceof SessionKept) && (e as { [OWNED_LAUNCH_REFUSAL]?: { reason: string } })[OWNED_LAUNCH_REFUSAL]?.reason === 'no_rollout');
});
test('a message that waits for the end of a turn fails when Codex starts again and the session has other permissions than its job', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await daemonHarness(t), { f, h } = s, job = await launched(h, s.input), d = message(job.thread, REQUESTER, 'next'); d.message.priority = 'wake_idle'; await h.push('delivery', d);
  await until(() => h.inspect(l => l.inputs(job.jobId, ['buffered'])).length === 1, 'the message that waits'); s.thread().effective!.approvalPolicy = 'never'; f.daemon.startAgain();
  for (let n = 0; n < 60 && !s.receipts(d.delivery_id).length; n++) { h.clock.advance(1000); await settle(10); }
  assert.deepEqual(s.receipts(d.delivery_id), [{ delivery_id: d.delivery_id, state: 'failed', note: REFUSED }]); assert.equal(s.thread().turns.length, 1);
});
test('an input that Codex has taken is not refused when its answer is asked for again behind a change of the permissions', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks), thread = f.daemon.threads.get(handle.ref.id)!; f.daemon.complete(thread.turns[0].id, [final('initial')]);
  const sent = await handle.send(input(['one']), 'start'); thread.effective!.approvalPolicy = 'never'; f.daemon.startAgain(); await until(() => f.daemon.peers() === 0, 'the end of the connection');
  assert.deepEqual(await handle.send(input(['one']), 'start'), sent); await assert.rejects(handle.send(input(['two']), 'start'), SessionRefused); assert.equal(thread.turns.length, 2);
});

/** Asks for the end of a job whose session is idle. Returns what the end must be, and the message that asked for it. */
async function askEnd(s: Awaited<ReturnType<typeof daemonHarness>>, how: 'settle' | 'cancel' | 'idle', job: { jobId: string; thread: string }) {
  const { h } = s, d = message(job.thread, REQUESTER, how);
  if (how === 'settle') d.message.metadata = { 'launch.control': 'settle' };
  if (how === 'cancel') Object.assign(d.message, { kind: 'job_status', job_status: { job_id: job.jobId, sequence: 1, state: 'cancelled' } });
  if (how === 'idle') for (let i = 0; i < 65 && !s.f.methods('thread/archive').length; i++) { h.clock.advance(60_000); await settle(5); }
  else await h.push('delivery', d);
  return { d: how === 'idle' ? undefined : d, state: how === 'cancel' ? 'cancelled' : 'succeeded', ended: { settle: 'settled', cancel: undefined, idle: 'idle_wrapup' }[how] };
}
for (const how of ['settle', 'cancel', 'idle'] as const) for (const lost of ['the connection drops', 'the launcher starts again before the next try', 'the launcher dies'] as const) {
  test(`a session that Codex archived for a ${how} ends its job once, when ${lost} before the answer`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), { f, h } = s, job = await launched(h, s.input);
    f.daemon.complete(s.thread().turns[0].id, [final('initial')]); await until(() => h.replies(job.thread).length === 1, 'the reply');
    const answer = lost === 'the launcher dies' ? f.daemon.holdNextResponse('thread/archive') : undefined;
    if (!answer) f.daemon.failNext('thread/archive', 'accept-drop');
    const { d, state, ended } = await askEnd(s, how, job);
    await (answer ? answer.received : until(() => s.thread().archived === true, 'the archive')); assert.equal(f.owned(`vl-${job.jobId}`).archiving, true);
    if (lost !== 'the connection drops') {
      // A post that the restart cut off would go out again with its key. The receipt of the cancel may not even be queued yet.
      if (how === 'cancel' && !answer) await until(() => s.receipts(d!.delivery_id).length > 0, 'the receipt');
      await until(() => h.inspect(l => l.pendingOutbox(1, Number.MAX_SAFE_INTEGER)).length === 0, 'the posts noted as sent'); await s.restart();
    }
    const over = () => h.statuses(job.jobId).filter(x => ['succeeded', 'failed', 'cancelled'].includes(x.state));
    for (let i = 0; i < 40 && !over().length; i++) { h.clock.advance(1000); await settle(10); }
    for (let i = 0; i < 5; i++) { h.clock.advance(60_000); await settle(5); }
    assert.deepEqual(over().map(x => [x.state, (x.output as { ended?: string }).ended]), [[state, ended]]); assert.equal(f.owned(`vl-${job.jobId}`).settled, true);
    if (d) assert.deepEqual(s.receipts(d.delivery_id).map(r => r.state), ['processed']);
    assert.equal(h.replies(job.thread).length, 1);
  });
}

for (const what of ['nothing', 'cancel'] as const) {
  test(`a launch whose Codex starts again between the start of the thread and its name ends within minutes${what === 'cancel' ? ', also with a cancel behind it' : ''}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), { f, h } = s, d = launch(h.clock.now(), s.input), jobId = d.message.metadata['vecnet.job_id'] as string; f.daemon.failNext('thread/name/set', 'drop');
    await h.push('delivery', d); await until(() => f.methods('thread/name/set').length === 1, 'the name'); const gone = { code: -32600, message: `no rollout found for thread id ${s.thread().id}` };
    for (const method of ['thread/resume', 'thread/archive', 'thread/name/set']) f.daemon.setMethodUnavailable(method, gone); // It has no rollout before the first turn.
    if (what === 'cancel') { const stop = message(d.message.thread_id, REQUESTER, 'stop'); Object.assign(stop.message, { kind: 'job_status', job_status: { job_id: jobId, sequence: 1, state: 'cancelled' } }); await h.push('delivery', stop); }
    const ends = () => h.statuses(jobId).filter(x => ['succeeded', 'failed', 'cancelled'].includes(x.state)), settled = () => f.owned(`vl-${jobId}`).settled === true; for (let n = 0; n < 60 && !(ends().length && settled()); n++) { h.clock.advance(5000); await settle(5); }
    assert.deepEqual([ends().length, settled()], [1, true]); assert.equal(f.methods('turn/start').length, 0); const tries = f.methods('thread/archive').length; for (let n = 0; n < 20; n++) { h.clock.advance(60_000); await settle(5); }
    assert.equal(f.methods('thread/archive').length, tries, 'nothing is left to archive'); assert.equal(ends().length, 1); assert.equal(h.inspect(l => l.counts().open), 0);
  });
}
test('a thread whose prompt may be on its way is not taken for archived when Codex has no record of it', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create(); f.daemon.failNext('turn/start', 'drop'); const handle = await backend.launch(f.spec(), f.hooks); assert.equal(f.owned().initialSending, true);
  f.daemon.setMethodUnavailable('thread/archive', { code: -32600, message: `no rollout found for thread id ${handle.ref.id}` });
  await assert.rejects(backend.settleOwned!(handle.ref, 'lost'), CodexRpcError); assert.notEqual(f.owned().settled, true);
});

for (const how of ['settle', 'cancel'] as const) for (const seconds of [14, 40]) {
  test(`the result of a turn that ended while the launcher was down is posted before a ${how} ends the job, although Codex cannot read its history for ${seconds} s`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), { f, h } = s, job = await launched(h, s.input); h.daemon.crash();
    f.daemon.complete(s.thread().turns[0].id, [final('the result')]); f.daemon.setMethodUnavailable('thread/turns/list', { code: -32603, message: 'broken' }); await s.restart();
    const { d, state } = await askEnd(s, how, job); await settle();
    for (let n = 0; n < seconds; n++) { h.clock.advance(1000); await settle(5); }
    assert.equal(h.statuses(job.jobId).length, 2); f.daemon.setMethodUnavailable('thread/turns/list');
    for (let n = 0; n < 60 && h.statuses(job.jobId).length < 3; n++) { h.clock.advance(1000); await settle(10); }
    assert.deepEqual(h.statuses(job.jobId).slice(2).map(x => x.state), [state]); assert.deepEqual(h.replies(job.thread).map(r => r.content.text), ['the result']);
    await until(() => s.receipts(d!.delivery_id).length > 0 && s.receipts(job.d.delivery_id).length > 0, 'the receipts');
    assert.deepEqual([s.receipts(d!.delivery_id), s.receipts(job.d.delivery_id)].map(r => r.map(x => x.state)), [['processed'], ['processed']]);
  });
}

/** Asks for `what` while a turn runs. The turn ends by itself behind the nth look at the turns that this makes, before Codex gets the next request. */
async function turnEndsMeanwhile(t: TestContext, what: 'settle' | 'cancel' | 'interrupt', nth: number) {
  const s = await daemonHarness(t), { f, h } = s, job = await launched(h, s.input), d = message(job.thread, REQUESTER, what), looks = Array.from({ length: nth }, () => f.daemon.holdNextResponse('thread/turns/list'));
  if (what === 'cancel') Object.assign(d.message, { kind: 'job_status', job_status: { job_id: job.jobId, sequence: 1, state: 'cancelled' } }); else d.message.metadata = { 'launch.control': what };
  const pushed = h.push('delivery', d); for (const look of looks.slice(0, -1)) { await look.received; look.release(); }
  await looks.at(-1)!.received; f.daemon.complete(s.thread().turns[0].id, [final('the result')]); await settle(20); looks.at(-1)!.release(); await pushed;
  // The stream reads the turn without the clock. The end waits only 10 s for that, so the clock stands still until then.
  await until(() => h.replies(job.thread).length > 0, 'the result of the turn');
  const ends = () => h.statuses(job.jobId).slice(2).map(x => x.state); if (what !== 'interrupt') await until(() => { h.clock.advance(1000); return ends().length > 0; }, 'the end of the job');
  await until(() => [d, job.d].every(x => s.receipts(x.delivery_id).length > 0), 'the receipts'); for (let n = 0; n < 3; n++) { h.clock.advance(60_000); await settle(5); }
  return { refused: f.methods('turn/interrupt').length, ends: ends(), texts: h.replies(job.thread).map(r => r.content.text), receipts: [d, job.d].map(x => s.receipts(x.delivery_id).map(r => r.state)) };
}
for (const [what, nth, ends] of [['settle', 2, ['succeeded']], ['cancel', 1, ['cancelled']], ['interrupt', 1, []]] as const) {
  test(`${what === 'interrupt' ? 'an interrupt' : `a ${what}`} of a turn that ends by itself before Codex gets the request has one receipt, and the result of the turn is posted once`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    assert.deepEqual(await turnEndsMeanwhile(t, what, nth), { refused: 1, ends, texts: ['the result'], receipts: [['processed'], ['processed']] });
  });
}
test('a turn that ends by itself between the last look at it and the archive of a settle is posted', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  assert.deepEqual(await turnEndsMeanwhile(t, 'settle', 1), { refused: 0, ends: ['succeeded'], texts: ['the result'], receipts: [['processed'], ['processed']] });
});
test('a settle waits once for a turn that ran at the last look, and not at all when its result has been handed on', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  for (const read of [false, true]) {
    const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks), [turn] = f.daemon.threads.get(handle.ref.id)!.turns, stop = new AbortController();
    assert.equal((await handle.activity()).turnRunning, true); f.daemon.complete(turn.id, [final('the result')]);
    if (read) {
      const rows = handle.turns(undefined, stop.signal)[Symbol.asyncIterator](); assert.equal((await rows.next()).value?.event.type, 'turn_finished');
      const rest = rows.next(); await settle(20); stop.abort(); await rest; // The launcher asks for the next one when it has recorded this one.
    } else await assert.rejects(handle.settle('requested'), SettleUnfinished);
    await handle.settle('requested'); assert.equal(f.owned().settled, true); assert.equal(f.methods('turn/interrupt').length, 0);
  }
});
test('only the refusal of Codex for a turn that is over counts as an interrupt that is done', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create(), handle = await backend.launch(f.spec(), f.hooks);
  for (const error of [{ code: -32600, message: 'no active turn' }, { code: -32603, message: 'no active turn to interrupt' }, { code: -32600, message: 'cannot interrupt' }]) {
    f.daemon.failNext('turn/interrupt', error); await assert.rejects(handle.interrupt('requested'), { message: error.message }); f.daemon.failNext('turn/interrupt', error); await assert.rejects(handle.settle('requested'), e => !(e instanceof SettleUnfinished));
  }
  f.daemon.failNext('turn/interrupt', 'drop'); await assert.rejects(handle.settle('requested'), SettleUnfinished); const over = { code: -32600, message: 'no active turn to interrupt' };
  const before = f.methods('turn/interrupt').length; f.daemon.failNext('turn/interrupt', over); const again = handle.interrupt('requested'); await until(() => f.methods('turn/interrupt').length === before + 1, 'the refusal'); await settle(20); f.clock.advance(50); await again;
  assert.equal(f.methods('turn/interrupt').length, before + 2); assert.equal(f.methods('thread/archive').length, 0); f.daemon.threads.get(handle.ref.id)!.turns[0].status = 'inProgress'; // Codex said so of a turn that it had only just begun.
  // Nobody reads the turns of a session that is ended by its id.
  f.daemon.failNext('turn/interrupt', over); await backend.settleOwned!(handle.ref, 'lost'); assert.equal(f.owned().settled, true);
});
for (const [shown, times, answer] of [['no turn', 3, 'processed'], ['the turn as interrupted', 3, 'processed'], ['no turn at all', 60, 'failed'], ['the turn as interrupted once and then no turn', 60, 'over']] as const) test(`an interrupt that waited for the launch stops the first turn although Codex shows ${shown}${times < 40 ? ' at first' : answer === 'over' ? ', or takes it as over' : ', or says that it failed'}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await daemonHarness(t), { f, h } = s, d = launch(h.clock.now(), s.input), hold = f.daemon.holdNextResponse('turn/start'); await h.push('delivery', d); await hold.received; const stop = message(d.message.thread_id, REQUESTER, 'stop'); stop.message.metadata = { 'launch.control': 'interrupt' }; await h.push('delivery', stop); await settle(20); assert.deepEqual(s.receipts(stop.delivery_id), []);
  for (let n = 0; n < times; n++) f.daemon.nextResponse('thread/turns/list', r => ({ ...r, data: shown.startsWith('no') || n && answer === 'over' ? [] : r.data.map((x: object) => ({ ...x, status: 'interrupted' })) })); hold.release();
  await until(() => { h.clock.advance(50); return s.receipts(stop.delivery_id).length > 0; }, 'the receipt'); assert.deepEqual(s.receipts(stop.delivery_id).map(r => r.state), [answer === 'over' ? 'processed' : answer]); assert.deepEqual([f.methods('turn/interrupt').length, s.thread().turns[0].status], answer === 'processed' ? [1, 'interrupted'] : [0, 'inProgress']);
});
test('an interrupt still finds a turn that has only begun when the launcher asked for the activity meanwhile, and does not wait for one that is over', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks), none = () => f.daemon.nextResponse('thread/turns/list', r => ({ ...r, data: [] })); none(); assert.equal((await handle.activity()).turnRunning, false); none();
  const stop = handle.interrupt('requested'); await until(() => { f.clock.advance(50); return f.methods('turn/interrupt').length > 0; }, 'the interrupt'); await stop; await handle.interrupt('requested'); assert.equal(f.methods('turn/interrupt').length, 1);
});
for (const read of [false, true]) test(`an interrupt behind a message finds the turn of that message before Codex has announced it${read ? ', also when the turn before it is read meanwhile' : ''}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks), turns = f.daemon.threads.get(handle.ref.id)!.turns; f.daemon.complete(turns[0].id, [final('x')]); await settle(20); f.daemon.mute('turn/started');
  const sent = await handle.send(input(), 'start'); if (read) assert.deepEqual((await take(handle, 1)).map(x => (x.event as { turnId?: string }).turnId), [turns[0].id]); f.daemon.nextResponse('thread/turns/list', r => ({ ...r, data: [] })); const stop = handle.interrupt('requested'); await until(() => { f.clock.advance(50); return f.methods('turn/interrupt').length > 0; }, 'the interrupt'); await stop;
  assert.deepEqual(turns.map(x => [x.id === sent.turnId, x.status]), [[false, 'completed'], [true, 'interrupted']]);
});
test('an interrupt waits for the turn that has begun, also behind the end of another one, and not for one that has ended without a word', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks), threadId = handle.ref.id, turn = f.daemon.threads.get(threadId)!.turns[0]; let hidden = 0;
  for (const status of ['completed', 'failed'] as const) { turn.status = status; await handle.interrupt('requested'); } turn.status = 'inProgress'; assert.equal(f.methods('turn/interrupt').length, 0);
  for (let n = 0; n < 60; n++) f.daemon.nextResponse('thread/turns/list', r => hidden > 0 && hidden-- ? { ...r, data: [] } : r);
  // A cancel does not fail when Codex never shows the turn. The search ends after 41 looks or 2 s, whichever comes first.
  const looks = f.methods('thread/turns/list').length; hidden = Infinity; let done = false; const cancel = handle.interrupt('cancel').then(() => { done = true; }); await until(() => { f.clock.advance(50); return done; }, 'the cancel'); await cancel; const looked = f.methods('thread/turns/list').length - looks; assert.ok(looked > 1 && looked <= 41, `${looked} looks`);
  f.daemon.notify('turn/completed', { threadId, turn: { id: 'theirs', status: 'completed' } }); await settle(20); hidden = 1; const stop = handle.interrupt('requested'); await until(() => { f.clock.advance(50); return f.methods('turn/interrupt').length > 0; }, 'the interrupt'); await stop; assert.equal(turn.status, 'interrupted');
});
for (const back of [false, true]) test(`an interrupt looks for a turn that has begun for about 2 seconds, ${back ? 'also when the clock is set back meanwhile' : 'however slow Codex answers'}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks), looks = f.methods('thread/turns/list').length; let off = 0, asked = 0; f.ctx.now = () => new Date(f.clock.now() + off); for (let n = 0; n < (back ? 60 : 41); n++) f.daemon.nextResponse('thread/turns/list', r => { if (!back) f.clock.advance(1000); else if (++asked === 2) off = -3_600_000; return { ...r, data: [] }; }); // Set back behind the first look, which sets the limit.
  let failed = ''; const stop = handle.interrupt('requested').catch((e: Error) => { failed = e.message; }); await until(() => { f.clock.advance(50); return failed !== ''; }, 'the end of the search'); await stop; assert.match(failed, /does not show the turn/); assert.ok(f.methods('thread/turns/list').length - looks <= (back ? 42 : 4));
});
test('an interrupt is answered at once when the turn was read although Codex, which started again, never announced its end', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await daemonHarness(t), { f, h } = s, job = await launched(h, s.input); f.daemon.startAgain(); await s.pass(() => h.replies(job.thread).length > 0, 'the reply'); await settle(20);
  const stop = message(job.thread, REQUESTER, 'stop'), from = f.methods('thread/turns/list').length; stop.message.metadata = { 'launch.control': 'interrupt' }; await h.push('delivery', stop); await until(() => { h.clock.advance(50); return s.receipts(stop.delivery_id).length > 0; }, 'the receipt');
  assert.deepEqual(s.receipts(stop.delivery_id).map(r => r.state), ['processed']); const looks = f.methods('thread/turns/list').length - from; assert.ok(looks <= 4, `${looks} looks`);
});
test('a cancel that comes just as the turn ends, so that Codex refuses the interrupt, still posts the result', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await daemonHarness(t), { f, h } = s, job = await launched(h, s.input), thread = s.thread(), turn = thread.turns[0], refused = f.daemon.holdNextResponse('turn/interrupt'); f.daemon.failNext('turn/interrupt', { code: -32600, message: 'no active turn to interrupt' });
  const cancel = message(job.thread, REQUESTER, 'c'); Object.assign(cancel.message, { kind: 'job_status', job_status: { job_id: job.jobId, sequence: 1, state: 'cancelled' } });
  await h.push('delivery', cancel); await refused.received; turn.items.push(final('the result')); turn.status = 'completed'; turn.completedAt = 1794096000; thread.status = { type: 'idle' }; refused.release();
  await until(() => { h.clock.advance(50); return h.statuses(job.jobId).at(-1)!.state === 'cancelled'; }, 'the end'); assert.deepEqual(h.replies(job.thread).map(r => r.content.text), ['the result']);
});
test('a second settle while the first waits for Codex joins it, and each has one receipt', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await daemonHarness(t), { f, h } = s, job = await launched(h, s.input); f.daemon.complete(s.thread().turns[0].id, [final('initial')]); await until(() => h.replies(job.thread).length === 1, 'the reply');
  let away = true; const cut = () => { if (away) f.daemon.failNext('initialize', 'drop'); }; for (let n = 0; n < 40; n++) cut(); f.daemon.disconnect(); await settle(20);
  const first = await askEnd(s, 'settle', job); await until(() => /session end not finished/.test(h.log.text()), 'the first try'); const second = await askEnd(s, 'settle', job); await settle();
  assert.deepEqual([s.receipts(first.d!.delivery_id), s.receipts(second.d!.delivery_id)], [[], []]); away = false;
  for (let n = 0; n < 200 && h.statuses(job.jobId).length < 3; n++) { h.clock.advance(5000); await settle(10); }
  assert.deepEqual(h.statuses(job.jobId).slice(2).map(x => [x.state, (x.output as { ended?: string }).ended]), [['succeeded', 'settled']]);
  for (let n = 0; n < 5; n++) { h.clock.advance(60_000); await settle(5); }
  assert.deepEqual([s.receipts(first.d!.delivery_id), s.receipts(second.d!.delivery_id)].map(r => r.map(x => x.state)), [['processed'], ['processed']]);
});

test('an archive goes out only behind its note, and a settle that could not write it is tried again', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await daemonHarness(t), { f, h } = s, job = await launched(h, s.input), set = f.ctx.store.set; let refused = 0;
  f.daemon.complete(s.thread().turns[0].id, [final('initial')]); await until(() => h.replies(job.thread).length === 1, 'the reply');
  f.ctx.store.set = (key, value) => { if (refused < 2 && JSON.parse(value).archiving) { refused++; throw new Error('injected'); } set(key, value); };
  const { d } = await askEnd(s, 'settle', job); await until(() => refused === 1, 'the refused note'); await settle();
  assert.equal(f.methods('thread/archive').length, 0); assert.deepEqual(s.receipts(d!.delivery_id), []);
  await until(() => { h.clock.advance(500); return h.statuses(job.jobId).some(x => x.state === 'succeeded'); }, 'the end');
  assert.equal(refused, 2); assert.equal(f.methods('thread/archive').length, 1);
  await until(() => s.receipts(d!.delivery_id).length > 0, 'the receipt'); assert.deepEqual(s.receipts(d!.delivery_id).map(r => r.state), ['processed']);
});

test('a thread that somebody else archived is not a settle of the launcher', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks), { id } = handle.ref;
  f.daemon.complete(f.daemon.threads.get(id)!.turns[0].id, [final('initial')]); f.daemon.threads.get(id)!.archived = true;
  // Each refusal takes the note back, so the next one means no more than the first.
  for (let i = 0; i < 3; i++) await assert.rejects(handle.settle('requested'), { message: `no rollout found for thread id ${id}` });
  const again = await f.create(); f.daemon.disconnect();
  await assert.rejects(again.settleOwned!(handle.ref, 'requested'), { message: `no rollout found for thread id ${id}` });
  await assert.rejects(again.reattach(handle.ref, f.hooks), /is archived/); assert.ok(!f.owned().settled); assert.ok(!f.owned().archiving);
});

test('a settle that Codex did not answer is told from one that it refused', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks);
  f.daemon.failNext('thread/archive', { code: -32603, message: 'cannot archive' });
  await assert.rejects(handle.settle('requested'), error => !(error instanceof SettleUnfinished) && (error as Error).message === 'cannot archive');
  f.daemon.failNext('thread/archive', 'drop'); await assert.rejects(handle.settle('requested'), SettleUnfinished);
  f.daemon.failNext('initialize', 'drop'); f.daemon.disconnect(); await assert.rejects(handle.settle('requested'), SettleUnfinished);
  // Never taken, so the thread is still there to archive.
  await handle.settle('requested'); assert.equal(f.methods('thread/archive').length, 3); assert.equal(f.owned().settled, true);
});

test('only the refusals of Codex for this archived thread say that it is archived', () => {
  const id = '019f0000-0000-7000-8000-000000000001', other = '019f0000-0000-7000-8000-000000000002', error = (message: string, code = -32600, ambiguous = false) => new CodexRpcError(code, message, ambiguous);
  const gone = `no rollout found for thread id ${id}`, archived = `session ${id} is archived. Run \`codex unarchive ${id}\` to unarchive it first.`;
  assert.equal(archivedRefusal(error(gone), id, 'thread/archive'), true); assert.equal(archivedRefusal(error(archived), id, 'thread/resume'), true);
  for (const [message, to] of [[gone, 'thread/resume'], [archived, 'thread/archive'], [gone.replace(id, other), 'thread/archive'], [archived.replaceAll(id, other), 'thread/resume'],
    [`${gone} yet`, 'thread/archive'], [`the session ${id} is archived.`, 'thread/resume'], ['thread not found', 'thread/archive']] as const) assert.equal(archivedRefusal(error(message), id, to), false, message);
  for (const e of [error(gone, -32603), error(gone, -1, true), error(gone, -32600, true), new Error(gone)]) assert.equal(archivedRefusal(e, id, 'thread/archive'), false);
});

test('a job goes on behind an answer over the read limit: it is reported without its text, and later messages and the settle work', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await daemonHarness(t), { f, h } = s, { jobId, thread } = await launched(h, s.input), turns = s.thread().turns;
  f.daemon.setTurnSize(turns[0].id, 65 * 1024 * 1024, true); f.daemon.complete(turns[0].id, [final('long')]);
  await until(() => h.replies(thread).length === 1, 'the first reply'); assert.match(h.replies(thread)[0].content.text, /too large to read/);
  assert.equal(h.replies(thread)[0].metadata!['launch.turn'], 'completed');
  await h.push('delivery', message(thread, REQUESTER, 'a short one, please')); await until(() => turns.length === 2, 'the next message');
  f.daemon.complete(turns[1].id, [final('short')]); await until(() => h.replies(thread).length === 2, 'the next reply'); assert.equal(h.replies(thread)[1].content.text, 'short');
  // The long one is the newest again, and it runs: nothing but the settle ends it.
  turns.push(turns.shift()!); turns[1].status = 'inProgress';
  const end = message(thread, REQUESTER, 'settle'); end.message.metadata = { 'launch.control': 'settle' }; await h.push('delivery', end);
  await until(() => h.statuses(jobId).some(x => x.state === 'succeeded'), 'the settle');
  assert.deepEqual(f.methods('turn/interrupt').map(r => r.params.turnId), [turns[1].id]); assert.equal(s.thread().archived, true); assert.equal(f.daemon.peers(), 1);
});

for (const later of ['waits when the launcher dies', 'arrives before the proof', 'arrives before the prompt is given up'] as const) {
  test(`the launch prompt goes first when a later message ${later}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), { f, h } = s, first = launch(h.clock.now(), s.input), jobId = first.message.metadata['vecnet.job_id'] as string;
    const d = message(first.message.thread_id, REQUESTER, 'later'), replies = () => h.replies(first.message.thread_id).filter(r => r.metadata?.['launch.turn_id']);
    const naming = f.daemon.holdNextResponse('thread/name/set'); f.daemon.failNext('turn/start', 'ignore');
    if (later === 'arrives before the proof') f.daemon.failNext('turn/start', 'ignore');
    await h.push('delivery', first); await naming.received;
    if (later === 'waits when the launcher dies') { await h.push('delivery', d); await until(() => h.inspect(l => l.inputs(jobId, ['buffered']).length === 1), 'the stored message'); }
    naming.release(); await until(() => f.methods('turn/start').length === 1, 'the lost prompt');
    if (later === 'arrives before the prompt is given up') f.daemon.setMethodUnavailable('thread/turns/list', { code: -32603, message: 'broken' });
    await s.restart(); const turns = s.thread().turns, ids = () => turns.map(turn => turn.items.filter(item => item.type === 'userMessage').map(item => item.clientId));
    if (later !== 'waits when the launcher dies') {
      if (later === 'arrives before the proof') await s.pass(() => f.methods('turn/start').length === 2, 'the second try');
      await h.push('delivery', d); await until(() => h.inspect(l => l.inputs(jobId, ['buffered']).length === 1), 'the stored message');
      await settle(); assert.deepEqual(ids(), []);
      if (later === 'arrives before the proof') f.daemon.disconnect();
      else { await s.pass(() => s.receipts(first.delivery_id).length > 0, 'the note'); f.daemon.setMethodUnavailable('thread/turns/list'); }
    }
    if (later !== 'arrives before the prompt is given up') {
      await s.pass(() => turns.length === 1, 'the prompt'); assert.deepEqual(ids(), [[`vl-${jobId}-initial`]]);
      f.daemon.complete(turns[0].id, [final('first')]);
    }
    const own = later === 'arrives before the prompt is given up' ? 1 : 2;
    await s.pass(() => turns.length === own, 'the later message'); f.daemon.complete(turns[own - 1].id, [final('second')]);
    await s.pass(() => s.receipts(d.delivery_id).length > 0, 'the last receipt'); await settle();
    assert.deepEqual(replies().map(r => r.metadata!['launch.consumed']), own === 1 ? [[d.message.message_id]] : [[first.message.message_id], [d.message.message_id]]);
    assert.deepEqual(s.receipts(first.delivery_id), [{ delivery_id: first.delivery_id, ...(own === 1 ? { state: 'failed', note: 'unconfirmed' } : { state: 'processed' }) }]);
    assert.deepEqual(s.receipts(d.delivery_id), [{ delivery_id: d.delivery_id, state: 'processed' }]);
  });
}

test('a message that arrives while the resent launch prompt runs joins its turn', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await daemonHarness(t), { f, h } = s, first = launch(h.clock.now(), s.input), jobId = first.message.metadata['vecnet.job_id'] as string;
  f.daemon.failNext('turn/start', 'ignore'); await h.push('delivery', first); await until(() => f.methods('turn/start').length === 1, 'the lost prompt');
  await s.restart(); await s.pass(() => h.inspect(l => l.job(jobId)!.sessionKind === 'turn_running') && s.thread().turns.length === 1, 'the prompt');
  const d = message(first.message.thread_id, REQUESTER, 'later'); await h.push('delivery', d);
  await until(() => f.methods('turn/steer').length === 1, 'the steer'); assert.equal(f.methods('turn/start').length, 2); assert.equal(s.thread().turns.length, 1);
});

test('launch instructions are not called lost while the present connection may still carry them', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create(), key = 'session:' + f.spec().tag;
  t.mock.timers.enable({ apis: ['setTimeout'] }); f.daemon.failNext('turn/start', 'ignore');
  const launching = backend.launch(f.spec(), f.hooks);
  while (!f.methods('turn/start').length) await new Promise(setImmediate);
  t.mock.timers.tick(15_000); await launching; t.mock.timers.reset();
  const ref = await backend.findByTag(f.spec().tag); assert.ok(ref);
  const sent = f.store.get(key)!, attached = await backend.reattach(ref, f.hooks); if (attached.found === 'none') throw new Error('missing thread');
  // Today a session resumes only on a new connection. Settling and then restoring
  // its record and thread makes this one resume on the connection that carried the prompt.
  await attached.handle.settle('cancel'); f.store.set(key, sent); f.daemon.threads.get(ref.id)!.archived = false; f.daemon.rejectZeroInputResume(true);
  const refusal = () => backend.reattach(ref, f.hooks).then(() => assert.fail('resumed'), error => { assert.match(error.message, /^no rollout found/); return error[OWNED_LAUNCH_REFUSAL]?.reason; });
  assert.equal(await refusal(), undefined); assert.equal(f.daemon.connections(), 1);
  f.daemon.disconnect(); await until(() => !f.daemon.peers(), 'the lost connection'); assert.equal(await refusal(), 'no_rollout');
});

test('definite initial rejection permits exactly one accepted retry after restart', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create();
  f.daemon.failNext('turn/start', { code: -32602, message: 'initial rejected' });
  await assert.rejects(backend.launch(f.spec(), f.hooks), error => error instanceof CodexRpcError && !error.ambiguous);
  assert.equal(f.owned().initialSending, false); assert.notEqual(f.owned().initialSent, true);
  f.daemon.disconnect();
  const restarted = await f.create(), handle = await restarted.launch(f.spec(), f.hooks);
  f.ctx.sleep = async () => {
    const turn = f.daemon.threads.get(handle.ref.id)!.turns[0];
    f.daemon.complete(turn.id, [final('initial retry accepted')]);
  };
  const [row] = await take(handle, 1);
  assert.equal('finalText' in row.event && row.event.finalText, 'initial retry accepted');
  assert.equal(f.methods('thread/start').length, 1); assert.equal(f.methods('turn/start').length, 2);
  assert.equal(f.daemon.threads.get(handle.ref.id)!.turns.length, 1);
  assert.equal(f.owned().initialSent, true);
});

test('park survives activity and polling across restart until input explicitly resumes the thread', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks);
  f.daemon.complete(f.daemon.threads.get(handle.ref.id)!.turns[0].id, [final('initial')]);
  const [row] = await take(handle, 1);
  await handle.park!(); assert.equal(f.owned().parked, true);
  const resumeCount = f.methods('thread/resume').length;
  assert.equal((await handle.activity()).turnRunning, false);
  const resumed = await f.restart(handle);
  assert.equal(resumed.handle.state().kind, 'parked');
  assert.equal((await resumed.handle.activity()).turnRunning, false);
  const abort = new AbortController();
  let announceSleep!: () => void;
  let sleeping = new Promise<void>(resolve => { announceSleep = resolve; });
  f.ctx.sleep = (ms, signal) => { const pending = f.clock.sleep(ms, signal); announceSleep(); return pending; };
  const iterator = resumed.handle.turns(row.cursor, abort.signal)[Symbol.asyncIterator](), pending = iterator.next();
  try {
    await sleeping;
    for (let i = 0; i < 2; i++) {
      sleeping = new Promise<void>(resolve => { announceSleep = resolve; });
      f.clock.advance(100);
      await Promise.race([sleeping, pending.then(() => assert.fail('parked poll unexpectedly emitted an event'))]);
    }
    assert.equal(f.methods('thread/resume').length, resumeCount);
    assert.equal(resumed.handle.state().kind, 'parked'); assert.equal(f.owned().parked, true);
  } finally { abort.abort(); await pending; await iterator.return?.(); }
  const sent = await resumed.handle.send(input(['wake-parked']), 'steer');
  assert.equal(sent.mode, 'start'); assert.ok(sent.turnId);
  assert.equal(f.methods('thread/resume').length, resumeCount + 1);
  assert.equal(f.owned().parked, false);
  assert.equal((await resumed.handle.activity()).turnRunning, true);
});

test('only owned thread requests reach typed hooks or receive protocol replies', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create(), handle = await backend.launch(f.spec(), f.hooks);
  const command = { threadId: handle.ref.id, command: 'git status', cwd: handle.ref.extra!.workspace, reason: 'inspect changes' };
  const own = f.daemon.serverRequest('item/commandExecution/requestApproval', command);
  const turnId = f.daemon.threads.get(handle.ref.id)!.turns[0].id, change = fileChange('edit', join(String(handle.ref.extra!.workspace), 'tracked.txt'));
  f.daemon.notify('item/started', { threadId: handle.ref.id, turnId, item: change });
  const edit = f.daemon.serverRequest('item/fileChange/requestApproval', { threadId: handle.ref.id, turnId, itemId: change.id, grantRoot: handle.ref.extra!.workspace });
  const question = f.daemon.serverRequest('item/tool/requestUserInput', { threadId: handle.ref.id,
    questions: [{ id: 'choice', header: 'Color', question: 'Which color?', isOther: true, isSecret: false,
      options: [{ label: 'Blue', description: 'Use blue' }] }] });
  const unknown = f.daemon.serverRequest('item/unknown/requestApproval', { threadId: handle.ref.id });
  const foreign = ['item/commandExecution/requestApproval', 'item/tool/requestUserInput', 'item/unknown/requestApproval']
    .map(method => f.daemon.serverRequest(method, { ...command, threadId: 'foreign-thread' }));
  f.daemon.serverRequest('item/commandExecution/requestApproval', {});
  await handle.activity(); await handle.activity();
  assert.equal(f.permissions.length, 2); assert.equal(f.questions.length, 1);
  assert.deepEqual(f.permissions[0].permission.command, { line: 'git status', cwd: handle.ref.extra!.workspace });
  assert.equal(f.permissions[0].permission.kind, 'exec'); assert.equal(f.permissions[1].permission.kind, 'edit');
  assert.deepEqual(f.questions[0].questions[0], { id: 'choice', header: 'Color', text: 'Which color?', allowOther: true,
    secret: false, options: [{ label: 'Blue', description: 'Use blue' }] });
  for (const id of [own, edit]) assert.deepEqual(f.daemon.replies.find(r => r.id === id)?.result, { decision: 'accept' });
  assert.deepEqual(f.daemon.replies.find(r => r.id === question)?.result, { answers: { choice: { answers: ['Blue'] } } });
  assert.deepEqual(f.daemon.replies.find(r => r.id === unknown)?.result, { decision: 'decline' });
  assert.ok(f.daemon.replies.every(r => !foreign.includes(Number(r.id))));
  assert.equal(f.daemon.replies.length, 4);
});

test('disconnect aborts owned permission and question hooks and clears pending activity', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t);
  let startedCount = 0, abortedCount = 0, started!: () => void, aborted!: () => void;
  const start = new Promise<void>(resolve => { started = resolve; });
  const abort = new Promise<void>(resolve => { aborted = resolve; });
  function pending(signal: AbortSignal): Promise<never> {
    if (++startedCount === 2) started();
    return new Promise((_, reject) => signal.addEventListener('abort', () => {
      if (++abortedCount === 2) aborted(); reject(new Error('connection closed'));
    }, { once: true }));
  }
  const hooks: SessionHooks = { onEvent() {}, onPermissionRequest: (_, signal) => pending(signal), onQuestion: (_, signal) => pending(signal) };
  const handle = await (await f.create()).launch(f.spec(), hooks);
  f.daemon.serverRequest('item/commandExecution/requestApproval', { threadId: handle.ref.id, command: 'git status' });
  f.daemon.serverRequest('item/tool/requestUserInput', { threadId: handle.ref.id, questions: [] });
  await start; assert.equal((await handle.activity()).openApprovals, 2);
  f.daemon.disconnect(); await abort;
  assert.equal((await handle.activity()).openApprovals, 0); assert.equal(f.daemon.replies.length, 0);
});

test('settle interrupts and archives once, removes ownership, keeps dirty workspace then cleans it safely', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create(), spec = f.spec(), handle = await backend.launch(spec, f.hooks);
  const workspace = String(handle.ref.extra!.workspace);
  await writeFile(join(workspace, 'tracked.txt'), 'keep dirty change\n');
  const result = await handle.settle('requested');
  assert.deepEqual(result, { branch: spec.branch, headSha: f.head, workspaceKept: true, transcriptRef: `codex:${handle.ref.id}` });
  assert.deepEqual(handle.state(), { kind: 'ended', reason: 'settled', resumable: false });
  assert.equal(f.methods('turn/interrupt').length, 1); assert.equal(f.methods('thread/archive').length, 1);
  assert.ok(f.daemon.requests.findIndex(r => r.method === 'turn/interrupt') < f.daemon.requests.findIndex(r => r.method === 'thread/archive'));
  assert.equal(f.daemon.threads.get(handle.ref.id)!.archived, true);
  await handle.settle('requested'); assert.equal(f.methods('thread/archive').length, 1);
  assert.deepEqual(await backend.listOwned(), []); assert.equal(await backend.findByTag(spec.tag), null);
  assert.deepEqual(await backend.reattach(handle.ref, f.hooks), { found: 'none' });
  await assert.rejects(handle.send(input(), 'start'), /settled/);
  assert.ok(backend.cleanupWorkspace);
  assert.equal((await backend.cleanupWorkspace(handle.ref)).removed, false);
  assert.equal(await readFile(join(workspace, 'tracked.txt'), 'utf8'), 'keep dirty change\n');
  await f.git('-C', workspace, 'restore', 'tracked.txt');
  assert.equal((await backend.cleanupWorkspace({ ...handle.ref, host: 'foreign-host' })).removed, false);
  assert.equal((await backend.cleanupWorkspace({ ...handle.ref, id: 'foreign-thread' })).removed, false);
  assert.equal((await backend.cleanupWorkspace({ ...handle.ref, extra: { ...handle.ref.extra, tag: 'vl-job_foreign' } })).removed, false);
  assert.deepEqual(await backend.cleanupWorkspace(handle.ref), { removed: true });
  await assert.rejects(stat(workspace), { code: 'ENOENT' });
  assert.equal(await f.git('-C', f.repo, 'rev-parse', spec.branch), f.head, 'cleanup preserves the result branch');
  assert.equal(await f.git('-C', f.repo, 'branch', '--show-current'), 'base');
});

test('missing daemon and invalid job identities never create a workspace or launch a subprocess', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create();
  await assert.rejects(backend.launch(f.spec('invalid', { branch: '../escape' }), f.hooks), /identity/);
  await assert.rejects(backend.launch(f.spec('preset', { preset: 'missing' }), f.hooks), /preset/);
  await rm(f.daemon.socketPath);
  assert.equal((await backend.health()).ok, false);
  await assert.rejects(backend.launch(f.spec(), f.hooks), /unreachable/);
  assert.deepEqual(f.calls, []); assert.deepEqual(f.daemon.requests, []);
  await assert.rejects(stat(f.workspaceRoot), { code: 'ENOENT' });
});

// This harness deliberately uses the native backend behind the real launcher
// failure fence, persisted SQLite ledger, restart reconciliation and sweeper.
async function launchHarness(t: TestContext, f: Awaited<ReturnType<typeof fixture>>) {
  const path = join(f.dir, 'launch-ledger.sqlite');
  let ledger = openLedger(path, f.clock);
  t.after(() => ledger.close());
  f.ctx.store = ledger.kv('native-backend');
  const cfg = parseConfig({ host: f.ctx.host, hub: { url: 'http://localhost', credential_file: '/unused' },
    state_dir: f.dir, backends: [], projects: { isolated: { repo_root: f.repo, base_ref: 'base' } } });
  const reporter = () => createJobReporter({ ledger, outbox: createOutbox({ ledger, clock: f.clock, log: f.log,
    hub: { async send() { throw new Error('synthetic tests never contact a hub'); }, async receipt() {} } }) });
  const deps: LaunchDeps = { ledger, cfg, jobs: reporter(), host: f.ctx.host, log: f.log,
    clock: { ...f.clock, async sleep(ms) { f.clock.advance(ms); } },
    backends: new Map([['codex-app-server', await f.create()]]), hooks: () => f.hooks,
    projects: () => f.spec().project };
  ledger.createJob({ jobId: 'job_native', threadId: 'request-thread', launchMessageId: 'launch-message',
    requester: 'peer-requester', policyKey: 'requester-principal', backend: 'codex-app-server', preset: 'inherited',
    permissionMode: 'ask', project: 'isolated', title: 'Native failure recovery', instructions: 'Fix the requested issue.',
    input: { backend: 'codex-app-server', project: 'isolated', preset: 'inherited', permission_mode: 'ask' },
    tag: 'vl-job_native', state: 'accepted', sessionRef: null, sessionKind: null, turnCursor: null,
    branch: null, workspace: null, lastActivityAt: f.clock.now(), parkedAt: null,
    deadlineAt: f.clock.now() + 86400000, createdAt: f.clock.now() });
  deps.jobs.report('job_native', 'accepted');
  return {
    deps, job: () => deps.ledger.job('job_native')!,
    backend: () => deps.backends.get('codex-app-server')!,
    owned: () => JSON.parse(deps.ledger.kv('native-backend').get('session:vl-job_native')!),
    reports: () => deps.ledger.pendingOutbox(100, f.clock.now()).map(row => row.payload as SendRequest)
      .filter(row => row.kind === 'job_status').map(row => row.job_status!.state),
    async restart() {
      f.daemon.disconnect(); ledger.close(); ledger = openLedger(path, f.clock);
      deps.ledger = ledger; f.ctx.store = ledger.kv('native-backend'); deps.jobs = reporter();
      deps.backends = new Map([['codex-app-server', await f.create()]]);
      return deps;
    },
    sweep: () => sweep({ ...deps, graceMs: 0, retentionMs: 1, firstSeen: deps.ledger.kv('native-sweep') }),
  };
}

for (const timing of ['history-during-send', 'history-after-send'] as const) {
  test(`W-I1 native pre-record crash correlates initial and follow-up completions: ${timing}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const f = await fixture(t), h = await launchHarness(t, f);
    const jobId = h.job().jobId, launchDeliveryId = 'initial-launch-delivery';
    // Dispatch's initial input row exists before startLaunch; no lane has yet
    // attached or established awaitingTurn at the process-death seam.
    h.deps.ledger.addInput({ deliveryId: launchDeliveryId, jobId, messageId: h.job().launchMessageId,
      sender: h.job().requester, text: '', priority: 'wake', createdAt: f.clock.now() });
    h.deps.ledger.markInputs([launchDeliveryId], { state: 'sent', mode: 'start', turnSeq: 0 });
    const lane = async () => createLane(h.job(), {
      ledger: h.deps.ledger, outbox: createOutbox({ ledger: h.deps.ledger, clock: f.clock, log: f.log,
        hub: { async send() { throw new Error('no real hub'); }, async receipt() {} } }),
      jobs: h.deps.jobs, clock: f.clock, log: f.log, self: 'peer_launcher', caps: await h.backend().capabilities(),
      dir: { name: id => id, isOperator: () => false, operatorPeerId: () => undefined },
      hub: { async fetchBlob() { throw new Error('no blobs'); }, async putBlob() { throw new Error('no blobs'); } }, uploads: createUploadGate(),
      async deliver() { return { pushed: false }; }, onActivity() {}, onEnded() {},
    });
    h.deps.beforeRecordRef = () => { throw new Error('pre-record process death'); };
    const initialSend = f.daemon.holdNextResponse('turn/start');
    const launched = startLaunch(h.job(), h.deps);
    const crash = assert.rejects(launched, /pre-record process death/);
    await initialSend.received;
    assert.equal(h.job().state, 'launching');
    const beforeAttach = await lane();
    const followup = threadDelivery(h.job().threadId, h.job().requester, 'Follow up after launch', 'wake_idle');
    assert.equal(await beforeAttach.handleMessage(followup), 'buffered');
    await beforeAttach.stop();
    initialSend.release(); await crash;
    assert.equal(h.job().sessionRef, null);
    assert.equal(h.deps.ledger.kv(`lane:${jobId}`).get('awaitingTurn'), undefined);
    assert.equal(h.deps.ledger.kv('launch-failure').get(jobId), undefined);
    const thread = [...f.daemon.threads.values()][0], initialTurnId = thread.turns[0].id;
    f.daemon.disconnect();
    f.daemon.complete(initialTurnId, [final('Initial completion while launcher is down')]);
    await h.restart();
    const [adopted] = await reattachAll(h.deps);
    assert.equal(adopted.outcome, 'adopted');
    if (!('handle' in adopted)) throw new Error('expected exact native adoption');
    assert.equal(adopted.handle.ref.id, thread.id);
    assert.equal(adopted.handle.state().kind, 'idle');
    assert.equal(h.job().sessionKind, 'idle');
    const history = f.daemon.holdNextResponse('thread/turns/list');
    const send = f.daemon.holdNextResponse('turn/start');
    let sawInitial!: () => void, polled!: () => void;
    const initialRead = new Promise<void>(resolve => { sawInitial = resolve; });
    let sleeping = new Promise<void>(resolve => { polled = resolve; });
    const turns = adopted.handle.turns.bind(adopted.handle);
    adopted.handle.turns = async function* (after, signal) {
      for await (const item of turns(after, signal)) {
        if (item.event.type === 'turn_finished' && item.event.turnId === initialTurnId) sawInitial();
        yield item;
      }
    };
    f.ctx.sleep = (ms, signal) => { const pending = f.clock.sleep(ms, signal); polled(); return pending; };
    const resumed = await lane();
    try {
      resumed.attach(adopted.handle);
      await history.received; await send.received;
      if (timing === 'history-during-send') { history.release(); await initialRead; send.release(); }
      else { send.release(); await resumed.activity(); history.release(); }
      await sleeping;
      const rows = () => h.deps.ledger.pendingOutbox(1000, f.clock.now());
      const replies = () => rows().filter(row => row.kind === 'send').map(row => row.payload as SendRequest)
        .filter(row => row.metadata?.['launch.turn_id']);
      const receipts = () => rows().filter(row => row.kind === 'receipt').map(row => row.payload as { delivery_id: string; state: string });
      assert.equal(replies().length, 1);
      assert.deepEqual(replies()[0].metadata!['launch.consumed'], [h.job().launchMessageId], 'initial reply must consume only launch');
      assert.equal(receipts().some(row => row.delivery_id === followup.delivery_id), false, 'follow-up has no premature processed receipt');
      assert.equal(h.deps.ledger.inputs(jobId, ['sent']).some(row => row.deliveryId === followup.delivery_id), true);
      assert.equal(f.methods('thread/start').length, 1);
      assert.equal(f.methods('turn/start').filter(row => row.params.clientUserMessageId === h.job().tag + '-initial').length, 1);
      assert.equal(thread.turns.length, 2);
      const followupTurn = thread.turns[1];
      sleeping = new Promise<void>(resolve => { polled = resolve; });
      f.daemon.complete(followupTurn.id, [final('Follow-up completed')]);
      f.clock.advance(100); await sleeping;
      assert.deepEqual(replies().map(row => [row.metadata!['launch.turn_id'], row.metadata!['launch.consumed']]),
        [[initialTurnId, [h.job().launchMessageId]], [followupTurn.id, [followup.message.message_id]]]);
      assert.deepEqual(receipts(), [{ delivery_id: launchDeliveryId, state: 'processed' }, { delivery_id: followup.delivery_id, state: 'processed' }]);
      assert.deepEqual(h.deps.ledger.inputs(jobId, ['consumed']).map(row => row.deliveryId), [launchDeliveryId, followup.delivery_id]);
      assert.equal(f.methods('turn/steer').length, 0);
      assert.equal(f.methods('thread/archive').length, 0);
      assert.equal(f.methods('turn/interrupt').length, 0);
      assert.equal(f.daemon.threads.size, 1);
    } finally { history.release(); send.release(); await resumed.stop(); }
  });
}

test('an accepted native start that Codex cannot list stays unresolved through launch, restart, retries and retention sweep', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), h = await launchHarness(t, f);
  f.daemon.failNext('thread/start', 'accept-drop'); f.daemon.setMethodUnavailable('thread/list', { code: -32000, message: 'temporary backend unavailable' });
  assert.equal((await startLaunch(h.job(), h.deps)).ok, false);
  assert.equal(h.job().state, 'launching'); assert.equal(h.job().terminal, null);
  assert.equal(h.job().reattachPending, true); assert.deepEqual(h.reports(), ['accepted']);
  const workspace = join(f.workspaceRoot, h.job().jobId);
  assert.equal(h.owned().phase, 'start-dispatched'); assert.equal(h.owned().id, undefined);
  await h.restart();
  assert.equal((await reattachAll(h.deps))[0].outcome, 'unreachable');
  f.clock.advance(8 * 86400000);
  assert.equal((await retryPending(h.deps))[0].outcome, 'unreachable');
  assert.equal(h.job().terminal, null); assert.equal(h.job().reattachPending, true);
  assert.deepEqual((await h.sweep()).workspacesRemoved, []);
  const unresolvedRef = { backend: 'codex-app-server', host: f.ctx.host, id: '', extra: { tag: h.job().tag } };
  assert.ok(h.backend().cleanupWorkspace);
  assert.equal((await h.backend().cleanupWorkspace!(unresolvedRef)).removed, false);
  assert.equal((await stat(workspace)).isDirectory(), true);
  assert.equal(f.methods('thread/start').length, 1); assert.equal(f.methods('thread/archive').length, 0);
  // Even a locally ended ledger row is insufficient authority to delete a
  // workspace whose dispatched native start still has no known identity.
  h.deps.jobs.report(h.job().jobId, 'cancelled'); f.clock.advance(2);
  assert.deepEqual((await h.sweep()).workspacesRemoved, []);
  assert.equal((await stat(workspace)).isDirectory(), true);
  f.daemon.setMethodUnavailable('thread/list'); f.clock.advance(600001);
  await retryPending(h.deps);
  const thread = [...f.daemon.threads.values()][0];
  assert.equal(h.job().sessionRef?.id, thread.id); assert.equal(thread.archived, true);
  assert.deepEqual(f.methods('thread/archive').map(row => row.params.threadId), [thread.id]);
  assert.equal(f.methods('thread/start').length, 1); assert.equal(f.methods('turn/start').length, 0);
});

test('restart without a caught failure fence keeps an invisible attempted native start recoverable', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), h = await launchHarness(t, f);
  f.daemon.failNext('thread/start', 'accept-drop');
  await assert.rejects(h.backend().launch(f.spec(), f.hooks), error => error instanceof CodexRpcError && error.ambiguous);
  h.deps.ledger.updateJob(h.job().jobId, { state: 'launching' });
  f.daemon.setListVisible(false); await h.restart();
  assert.equal((await reattachAll(h.deps))[0].outcome, 'unreachable');
  assert.equal(h.job().state, 'launching'); assert.equal(h.job().terminal, null);
  f.daemon.setListVisible(true); f.clock.advance(30001);
  const [result] = await retryPending(h.deps);
  assert.equal(result.outcome, 'adopted'); assert.ok('handle' in result);
  if (!('handle' in result)) throw new Error('expected exact owned thread');
  assert.equal(result.handle.ref.id, [...f.daemon.threads.keys()][0]);
  await result.handle.settle('requested');
  assert.equal(f.methods('thread/start').length, 1); assert.equal(f.methods('thread/archive').length, 1);
});

test('a Git allocation failure before native dispatch is safely absent and its clean workspace is reclaimable', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), h = await launchHarness(t, f), exec = f.ctx.exec;
  f.ctx.exec = async (argv, opts) => {
    const result = await exec(argv, opts);
    return argv.includes('worktree') && argv.includes('add') ? { ...result, code: 1 } : result;
  };
  assert.equal((await startLaunch(h.job(), h.deps)).ok, false);
  assert.equal(h.owned().phase, 'allocated'); assert.equal(h.job().terminal, 'failed');
  assert.equal(f.methods('thread/start').length, 0); assert.equal(h.job().reattachPending, true); // One search does not end the look for a session.
  f.clock.advance(300_000); assert.equal((await retryPending(h.deps))[0].outcome, 'lost'); assert.equal(h.job().reattachPending, false);
  assert.equal((await h.sweep()).workspacesRemoved.length, 1);
  await assert.rejects(stat(join(f.workspaceRoot, h.job().jobId)), { code: 'ENOENT' });
});

for (const failure of ['retained-broader-policy', 'zero-input-no-rollout'] as const) {
  for (const archiveAvailable of [true, false]) {
    test(`fix2 ${failure}: exact owned cleanup ${archiveAvailable ? 'available' : 'unavailable then retried'} through launcher recovery`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
      const f = await fixture(t), h = await launchHarness(t, f);
      const workspace = join(f.workspaceRoot, h.job().jobId);
      const foreign = { id: 'foreign-fix2-thread', cwd: workspace, name: 'untouched foreign thread',
        threadSource: 'foreign-provenance', status: { type: 'idle' }, archived: false, turns: [] };
      f.daemon.threads.set(foreign.id, foreign);
      if (failure === 'retained-broader-policy') f.daemon.retainStartPolicy(policy => { policy.approvalPolicy = 'never'; });
      else {
        f.daemon.rejectZeroInputResume(true);
        // Lose naming's response before any input. This forces the old cleanup
        // path to reconnect, where a zero-input thread has no rollout to resume.
        f.daemon.failNext('thread/name/set', 'drop');
      }
      if (!archiveAvailable) f.daemon.setMethodUnavailable('thread/archive', { code: -32001, message: 'archive temporarily unavailable' });
      let approvalCalls = 0, questionCalls = 0, settlementChecks = 0;
      h.deps.hooks = () => ({ onEvent() {}, async onPermissionRequest() { approvalCalls++; throw new Error('no approval during cleanup'); },
        async onQuestion() { questionCalls++; throw new Error('no question during cleanup'); } });
      function guardTerminalReport() {
        const report = h.deps.jobs.report.bind(h.deps.jobs);
        h.deps.jobs.report = (jobId, state, output, text) => {
          if (state === 'failed') {
            assert.equal(h.owned().settled, true, 'persist exact backend settlement before reporting failure');
            assert.equal(h.owned().phase, 'settled'); settlementChecks++;
          }
          report(jobId, state, output, text);
        };
      }
      function assertNoInputOrForeignOperations() {
        assert.equal(f.methods('turn/start').length, 0); assert.equal(f.methods('turn/steer').length, 0);
        assert.equal(approvalCalls, 0); assert.equal(questionCalls, 0); assert.deepEqual(f.daemon.replies, []);
        assert.deepEqual(h.deps.ledger.openApprovals(), []); assert.deepEqual(h.deps.ledger.openQuestions(), []);
        assert.equal(foreign.archived, false); assert.equal(foreign.name, 'untouched foreign thread');
        assert.deepEqual(foreign.turns, []);
        for (const request of f.daemon.requests.filter(request => Object.hasOwn(request.params, 'threadId'))) {
          assert.equal(request.params.threadId, h.owned().id, request.method);
        }
      }
      guardTerminalReport();
      assert.deepEqual(await startLaunch(h.job(), h.deps), { ok: false, error: 'backend_error' });
      const id = h.owned().id; assert.equal(typeof id, 'string'); assert.notEqual(id, foreign.id);
      const thread = f.daemon.threads.get(id)!;
      assert.equal(thread.turns.length, 0);
      if (failure === 'retained-broader-policy') assert.equal(thread.effective!.approvalPolicy, 'never');
      if (!archiveAvailable) {
        assert.equal(h.job().state, 'launching'); assert.equal(h.job().terminal, null);
        assert.equal(h.job().reattachPending, true); assert.equal(h.deps.ledger.counts().open, 1);
        assert.notEqual(h.owned().settled, true); assert.equal(thread.archived, false);
        assert.deepEqual(h.reports(), ['accepted']);
        await h.restart(); guardTerminalReport();
        // Verify the refusal persists across a real backend/SQLite restart;
        // the fixture never supplies a successful policy-approved attachment.
        if (failure === 'zero-input-no-rollout') {
          await assert.rejects(h.backend().reattach(h.job().sessionRef!, f.hooks), error =>
            error instanceof CodexRpcError && error.code === -32600 && !error.ambiguous);
          assert.ok(f.daemon.noRolloutResumeFailures.includes(id));
          assert.deepEqual(f.daemon.acceptedResumes, []);
        }
        assert.equal((await reattachAll(h.deps))[0].outcome, 'unreachable');
        f.clock.advance(8 * 86400000);
        assert.equal((await retryPending(h.deps))[0].outcome, 'unreachable');
        assert.equal(h.job().terminal, null); assert.equal(h.job().reattachPending, true);
        assert.notEqual(h.owned().settled, true); assert.equal(thread.archived, false);
        assert.deepEqual((await h.sweep()).workspacesRemoved, []);
        assert.equal((await stat(workspace)).isDirectory(), true);
        assert.ok(h.backend().cleanupWorkspace);
        assert.equal((await h.backend().cleanupWorkspace!(h.job().sessionRef!)).removed, false);
        assertNoInputOrForeignOperations();
        f.daemon.setMethodUnavailable('thread/archive'); f.clock.advance(600001);
        assert.equal((await retryPending(h.deps))[0].outcome, 'lost');
      }
      assert.equal(h.job().terminal, 'failed'); assert.equal(h.job().state, 'ended');
      assert.equal(h.job().reattachPending, false); assert.equal(h.deps.ledger.counts().open, 0);
      assert.equal(h.deps.ledger.counts().unparked, 0); assert.deepEqual(h.reports(), ['accepted', 'failed']);
      assert.equal(settlementChecks, 1); assert.equal(h.owned().settled, true); assert.equal(h.owned().phase, 'settled');
      assert.equal(h.job().sessionRef?.id, id); assert.equal(thread.archived, true);
      const archiveCount = f.methods('thread/archive').length;
      assert.ok(archiveCount > 0);
      if (archiveAvailable) assert.equal(archiveCount, 1);
      assert.ok(f.methods('thread/archive').every(request => request.params.threadId === id));
      assertNoInputOrForeignOperations();
      await h.restart();
      assert.equal(h.owned().settled, true); assert.equal(h.owned().phase, 'settled');
      assert.equal(h.job().terminal, 'failed'); assert.deepEqual(await reattachAll(h.deps), []);
      assert.deepEqual(await retryPending(h.deps), []);
      f.clock.advance(2);
      assert.deepEqual((await h.sweep()).workspacesRemoved, [workspace]);
      await assert.rejects(stat(workspace), { code: 'ENOENT' });
      assert.equal(f.methods('thread/start').length, 1); assert.equal(f.methods('thread/archive').length, archiveCount);
      assertNoInputOrForeignOperations();
    });
  }
}

test('fix2 settleOwned refuses tampered refs before RPC and settles only exact durable provenance without resume', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create();
  f.daemon.retainStartPolicy(policy => { policy.approvalPolicy = 'never'; });
  f.daemon.rejectZeroInputResume(true);
  await assert.rejects(backend.launch(f.spec(), f.hooks));
  const ref = await backend.findByTag(f.spec().tag); assert.ok(ref);
  await assert.rejects(backend.reattach(ref, f.hooks), error => error instanceof CodexRpcError && error.code === -32600 && !error.ambiguous);
  const cleanup = (backend as typeof backend & { settleOwned?: (ref: SessionRef, mode: SettleMode) => Promise<void> }).settleOwned;
  assert.equal(typeof cleanup, 'function'); assert.ok(cleanup);
  const foreign = { id: 'foreign-fix2-direct', cwd: String(ref.extra!.workspace), name: 'foreign-direct',
    threadSource: 'foreign-provenance', status: { type: 'idle' }, archived: false, turns: [] };
  f.daemon.threads.set(foreign.id, foreign);
  const tampered: SessionRef[] = [
    { ...ref, backend: 'foreign-backend' }, { ...ref, host: 'foreign-host' }, { ...ref, id: foreign.id },
    { ...ref, extra: { ...ref.extra, tag: 'vl-job_foreign' } },
    { ...ref, extra: { ...ref.extra, workspace: f.repo } },
    { ...ref, extra: { ...ref.extra, branch: 'foreign-branch' } },
  ];
  const before = f.daemon.requests.length;
  for (const forged of tampered) await assert.rejects(cleanup.call(backend, forged, 'lost'));
  const saved = f.store.get('session:' + f.spec().tag)!;
  const missingProvenance = JSON.parse(saved); delete missingProvenance.threadSource;
  f.store.set('session:' + f.spec().tag, JSON.stringify(missingProvenance));
  try { await assert.rejects(cleanup.call(backend, ref, 'lost')); }
  finally { f.store.set('session:' + f.spec().tag, saved); }
  assert.equal(f.daemon.requests.length, before, 'invalid identity never reaches native RPC');
  const resumes = f.methods('thread/resume').length;
  await cleanup.call(backend, ref, 'lost');
  assert.equal(f.owned().settled, true); assert.equal(f.owned().phase, 'settled');
  await cleanup.call(backend, ref, 'lost');
  assert.deepEqual(f.methods('thread/archive').map(request => request.params.threadId), [ref.id]);
  assert.equal(f.methods('thread/resume').length, resumes); assert.deepEqual(f.daemon.acceptedResumes, []);
  assert.equal(f.methods('turn/start').length, 0); assert.equal(f.methods('turn/steer').length, 0);
  assert.deepEqual(f.permissions, []); assert.deepEqual(f.questions, []); assert.equal(foreign.archived, false);
  assert.equal(foreign.name, 'foreign-direct'); assert.deepEqual(foreign.turns, []);
});

test('the fake accepts duplicate clientUserMessageId starts as distinct turns like the real native API', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks);
  const rpc = await openCodexRpc({ codexHome: f.daemon.home, euid: (process.geteuid?.() ?? -1), log: f.log, timeoutMs: 1000 });
  t.after(() => rpc.close());
  const params = { threadId: handle.ref.id, clientUserMessageId: 'same-client-id', input: [{ type: 'text', text: 'same payload' }] };
  const first = await rpc.call<{ turn: { id: string } }>('turn/start', params, 1000);
  f.daemon.complete(first.turn.id, []);
  const second = await rpc.call<{ turn: { id: string } }>('turn/start', params, 1000);
  assert.notEqual(first.turn.id, second.turn.id);
  assert.equal(f.daemon.threads.get(handle.ref.id)!.turns.flatMap(turn => turn.items).filter(item => item.clientId === 'same-client-id').length, 2);
});

for (const invalid of [
  { name: 'missing data', page: { nextCursor: null } },
  { name: 'object data', page: { data: {}, nextCursor: null } },
  { name: 'null candidate', page: { data: [null], nextCursor: null } },
  { name: 'non-string cursor', page: { data: [], nextCursor: 7 } },
  { name: 'repeated cursor', page: { data: [], nextCursor: 'native-threads:0' } },
]) test(`attempted native recovery rejects ${invalid.name} and never treats malformed listing as absence`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create();
  f.daemon.failNext('thread/start', 'accept-drop');
  await assert.rejects(backend.launch(f.spec(), f.hooks));
  f.daemon.setThreadListPages([invalid.page]);
  await assert.rejects(backend.findByTag(f.spec().tag));
  assert.equal(f.owned().id, undefined);
  assert.equal(f.methods('thread/name/set').length, 0); assert.equal(f.methods('thread/resume').length, 0);
  assert.equal(f.methods('turn/start').length, 0); assert.equal(f.methods('thread/archive').length, 0);
  assert.ok(backend.cleanupWorkspace);
  assert.equal((await backend.cleanupWorkspace({ backend: backend.id, host: f.ctx.host, id: '', extra: { tag: f.spec().tag } })).removed, false);
});

test('native recovery proves global uniqueness across pages before adopting or mutating any candidate', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create();
  f.daemon.failNext('thread/start', 'accept-drop'); await assert.rejects(backend.launch(f.spec(), f.hooks));
  const actual = [...f.daemon.threads.values()][0];
  // Supply provenance even when running against the pre-fix adapter, so RED
  // here demonstrates early page adoption rather than only missing stamping.
  if (!actual.threadSource) {
    actual.threadSource = 'synthetic-pagination-owner';
    f.store.set('session:' + f.spec().tag, JSON.stringify({ ...f.owned(), threadSource: actual.threadSource }));
  }
  const foreign = { ...actual, id: 'second-same-cwd', turns: [], name: 'unmodified other client' };
  f.daemon.threads.set(foreign.id, foreign);
  // Both candidates carry the same provenance token: only the full listing
  // establishes ambiguity; a per-page ownership check is insufficient.
  f.daemon.setThreadListPages([{ data: [f.daemon.threadView(actual.id)] }, { data: [f.daemon.threadView(foreign.id)] }]);
  await assert.rejects(backend.findByTag(f.spec().tag));
  assert.deepEqual(f.methods('thread/list').map(row => row.params.cursor), [undefined, 'native-threads:1']);
  assert.equal(f.owned().id, undefined);
  for (const method of ['thread/name/set', 'thread/resume', 'turn/start', 'thread/archive']) assert.equal(f.methods(method).length, 0, method);
  assert.equal(foreign.name, 'unmodified other client');
});

test('native recovery traverses an empty first page and accepts only the unique exact provenance match', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create();
  f.daemon.failNext('thread/start', 'accept-drop'); await assert.rejects(backend.launch(f.spec(), f.hooks));
  const actual = [...f.daemon.threads.values()][0];
  const candidate = f.daemon.threadView(actual.id);
  const foreign = { ...candidate, id: 'different-owner', cwd: f.repo, threadSource: 'different-owner-token', turns: [] };
  f.daemon.setThreadListPages([{ data: [] }, { data: [foreign] }, { data: [candidate] }]);
  const ref = await backend.findByTag(f.spec().tag); assert.ok(ref); assert.equal(ref.id, actual.id);
  assert.equal(f.methods('thread/list').length, 3);
  assert.deepEqual(f.methods('thread/name/set').map(row => row.params.threadId), [actual.id]);
  assert.equal(f.owned().id, actual.id);
});

test('a unique same-cwd thread with different provenance is never adopted', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create();
  f.daemon.failNext('thread/start', 'drop'); await assert.rejects(backend.launch(f.spec(), f.hooks));
  const foreign = { id: 'foreign-inspector', cwd: join(f.workspaceRoot, f.spec().jobId), source: 'appServer', threadSource: 'foreign' };
  f.daemon.setThreadListPages([{ data: [foreign] }]);
  await assert.rejects(backend.findByTag(f.spec().tag));
  assert.equal(f.owned().id, undefined);
  for (const method of ['thread/name/set', 'thread/resume', 'turn/start', 'thread/archive']) assert.equal(f.methods(method).length, 0, method);
});

test('a malformed later thread-list page prevents adopting the valid first-page candidate', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create();
  f.daemon.failNext('thread/start', 'accept-drop'); await assert.rejects(backend.launch(f.spec(), f.hooks));
  const actual = [...f.daemon.threads.keys()][0];
  f.daemon.setThreadListPages([{ data: [f.daemon.threadView(actual)] }, { data: 'not-an-array' }]);
  await assert.rejects(backend.findByTag(f.spec().tag));
  assert.equal(f.owned().id, undefined);
  assert.equal(f.methods('thread/list').length, 2);
  for (const method of ['thread/name/set', 'thread/resume', 'turn/start', 'thread/archive']) assert.equal(f.methods(method).length, 0, method);
});

test('a legacy no-id native intent remains unresolved and cannot authorize workspace cleanup', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create();
  f.daemon.failNext('thread/start', 'accept-drop'); await assert.rejects(backend.launch(f.spec(), f.hooks));
  const legacy = f.owned(); delete legacy.phase; delete legacy.threadSource;
  f.store.set('session:' + f.spec().tag, JSON.stringify(legacy));
  f.daemon.setListVisible(false);
  await assert.rejects(backend.findByTag(f.spec().tag));
  assert.ok(backend.cleanupWorkspace);
  assert.equal((await backend.cleanupWorkspace({ backend: backend.id, host: f.ctx.host, id: '', extra: { tag: f.spec().tag } })).removed, false);
  assert.equal((await stat(join(f.workspaceRoot, f.spec().jobId))).isDirectory(), true);
});

const invalidEffectivePolicies: Array<{ name: string; mode: PermissionMode; alter(result: Record<string, any>): void }> = [
  { name: 'read-only widened to workspace-write', mode: 'read-only', alter(r) { r.sandbox = { type: 'workspaceWrite', writableRoots: [r.cwd], networkAccess: false, excludeSlashTmp: true, excludeTmpdirEnvVar: true }; } },
  { name: 'read-only widened to full-access', mode: 'read-only', alter(r) { r.sandbox = { type: 'dangerFullAccess' }; } },
  { name: 'read-only network enabled', mode: 'read-only', alter(r) { r.sandbox.networkAccess = true; } },
  { name: 'missing sandbox', mode: 'ask', alter(r) { delete r.sandbox; } },
  { name: 'unknown sandbox', mode: 'ask', alter(r) { r.sandbox = { type: 'futureUnknown' }; } },
  { name: 'approvals disabled', mode: 'ask', alter(r) { r.approvalPolicy = 'never'; } },
  { name: 'automatic reviewer', mode: 'ask', alter(r) { r.approvalsReviewer = 'auto_review'; } },
  { name: 'missing approval policy', mode: 'ask', alter(r) { delete r.approvalPolicy; } },
  { name: 'missing reviewer', mode: 'ask', alter(r) { delete r.approvalsReviewer; } },
  { name: 'outside writable root', mode: 'ask', alter(r) { r.sandbox.writableRoots.push('/outside-authorized-job'); } },
  { name: 'malformed writable roots', mode: 'ask', alter(r) { r.sandbox.writableRoots = 'not-an-array'; } },
  { name: 'network enabled', mode: 'ask', alter(r) { r.sandbox.networkAccess = true; } },
  { name: 'additional slash-tmp write scope', mode: 'ask', alter(r) { r.sandbox.excludeSlashTmp = false; } },
  { name: 'additional TMPDIR write scope', mode: 'ask', alter(r) { r.sandbox.excludeTmpdirEnvVar = false; } },
  { name: 'missing runtime workspace roots', mode: 'ask', alter(r) { delete r.runtimeWorkspaceRoots; } },
  { name: 'extra runtime workspace root', mode: 'ask', alter(r) { r.runtimeWorkspaceRoots.push('/outside-authorized-job'); } },
  { name: 'different effective cwd', mode: 'ask', alter(r) { r.cwd = '/outside-authorized-job'; } },
];

for (const mode of ['ask', 'auto', 'read-only', 'full-access'] as const) for (const why of ['it was parked', 'Codex started again', 'the launcher and Codex started again'] as const) {
  test(`a ${mode} session that Codex loads again because ${why} takes the next message`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const f = await fixture(t), backend = await f.create(), spec = f.spec('again', { permissionMode: mode });
    let handle = await backend.launch(spec, f.hooks); const thread = f.daemon.threads.get(handle.ref.id)!, before = structuredClone(thread.effective);
    f.daemon.complete(thread.turns[0].id, [final('initial')]);
    if (why === 'it was parked') await handle.park!(); else f.daemon.startAgain();
    assert.equal(thread.status.type, 'notLoaded');
    if (why === 'the launcher and Codex started again') handle = (await f.restart(handle)).handle;
    else await until(() => f.daemon.peers() === 0 || why === 'it was parked', 'the end of the connection');
    let sent = false;
    for (let i = 0; i < 5 && !sent; i++) await handle.send(input(['next']), 'start').then(() => { sent = true; }, e => { if (!(e instanceof CodexRpcError)) throw e; });
    assert.equal(thread.turns.length, 2); assert.deepEqual(thread.effective, before);
    for (const r of f.methods('thread/resume')) assert.deepEqual(r.params, resumeParams(handle.ref.id, mode));
  });
}
test('a resume does not change the settings of a thread that is loaded, and one with wider rights is still refused', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks), thread = f.daemon.threads.get(handle.ref.id)!;
  f.daemon.complete(thread.turns[0].id, [final('initial')]); thread.effective!.sandbox.excludeSlashTmp = false;
  await assert.rejects(f.restart(handle), /effective sandbox mismatch/); assert.equal(thread.effective!.sandbox.excludeSlashTmp, false);
  assert.deepEqual(f.methods('thread/resume').at(-1)!.params, resumeParams(handle.ref.id)); assert.equal(thread.turns.length, 1);
});

for (const scenario of invalidEffectivePolicies) {
  test(`effective start policy blocks initial instructions: ${scenario.name}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const f = await fixture(t), backend = await f.create(), spec = f.spec('policy', { permissionMode: scenario.mode });
    f.daemon.nextResponse('thread/start', result => { scenario.alter(result); return result; });
    await assert.rejects(backend.launch(spec, f.hooks));
    assert.equal(f.methods('thread/start').length, 1); assert.equal(f.methods('turn/start').length, 0);
    const nativeId = [...f.daemon.threads.keys()][0];
    assert.equal(f.owned(spec.tag).id, nativeId, 'retain exact ownership after a policy refusal');
    assert.ok(backend.cleanupWorkspace);
    assert.equal((await backend.cleanupWorkspace({ backend: backend.id, host: f.ctx.host, id: nativeId, extra: { tag: spec.tag } })).removed, false);
    assert.equal((await stat(join(f.workspaceRoot, spec.jobId))).isDirectory(), true);
  });

  for (const seam of ['reattach', 'reconnect'] as const) {
    test(`effective policy is fenced on ${seam}: ${scenario.name}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
      const f = await fixture(t), backend = await f.create();
      const handle = await backend.launch(f.spec('policy_resume', { permissionMode: scenario.mode }), f.hooks);
      f.daemon.complete(f.daemon.threads.get(handle.ref.id)!.turns[0].id, [final('initial')]);
      if (seam === 'reconnect') {
        // The failed read is a transport barrier: the backend has observed the
        // close before a subsequent input attempts a fresh subscription.
        f.daemon.failNext('thread/read', 'drop'); await assert.rejects(handle.activity());
      } else f.daemon.disconnect();
      f.daemon.nextResponse('thread/resume', result => { scenario.alter(result); return result; });
      if (seam === 'reattach') await assert.rejects((await f.create()).reattach(handle.ref, f.hooks));
      else await assert.rejects(handle.send(input(['must-not-dispatch']), 'start'));
      assert.equal(f.methods('thread/resume').length, 1);
      assert.equal(f.methods('turn/start').length, 1, 'no instructions after a resume policy mismatch');
      assert.equal(f.methods('turn/steer').length, 0); assert.equal(f.methods('thread/archive').length, 0);
      assert.deepEqual(f.methods('thread/resume')[0].params, resumeParams(handle.ref.id, scenario.mode));
    });
  }
}

test('same-backend reattach cannot return an unverified handle left by a rejected start policy', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create();
  f.daemon.nextResponse('thread/start', result => { result.approvalPolicy = 'never'; return result; });
  await assert.rejects(backend.launch(f.spec(), f.hooks));
  const thread = [...f.daemon.threads.values()][0]; thread.effective!.approvalPolicy = 'never';
  const ref = await backend.findByTag(f.spec().tag); assert.ok(ref);
  await assert.rejects(backend.reattach(ref, f.hooks));
  assert.equal(f.methods('turn/start').length, 0); assert.equal(f.methods('thread/start').length, 1);
});

test('an already owned handle can settle its exact thread after reconnect policy refusal', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create(), handle = await backend.launch(f.spec(), f.hooks);
  const thread = f.daemon.threads.get(handle.ref.id)!;
  f.daemon.failNext('thread/read', 'drop'); await assert.rejects(handle.activity());
  thread.effective!.approvalPolicy = 'never';
  await assert.rejects(handle.send(input(['blocked-after-policy-change']), 'start'));
  const result = await handle.settle('requested');
  assert.equal(result.transcriptRef, `codex:${thread.id}`);
  assert.deepEqual(f.methods('thread/archive').map(row => row.params.threadId), [thread.id]);
  assert.equal(f.methods('turn/start').length, 1); assert.equal(thread.archived, true);
});

async function nativeRoutingHarness(t: TestContext, config: { presets?: Array<'outside-workspace' | 'privileged'>; network?: boolean }) {
  const f = await fixture(t), h = await launchHarness(t, f);
  const spec = f.spec('00000000000000000000000000');
  h.deps.ledger.createJob({ ...h.job(), jobId: spec.jobId, tag: spec.tag, threadId: 'approval-job-thread' });
  const job = () => h.deps.ledger.job(spec.jobId)!;
  h.deps.cfg.approvals.to_operator = { presets: config.presets ?? [], categories: config.network ? ['network'] : [], requesters: [] };
  const callbacks: Parameters<Outbox['onSent']>[0][] = [];
  const outbox: Outbox = { enqueue: (...args) => { h.deps.ledger.enqueue(...args); }, kick() {}, async run() {},
    onSent(fn) { callbacks.push(fn); }, onRejected() {} };
  const dir: Directory = { operatorPeerId: () => 'peer_operator', isOperator: id => id === 'peer_operator', name: id => id,
    createdBy: () => undefined, get: () => undefined, kindOf: () => undefined, loaded: () => true, async refresh() {}, async ensureKnown() { return false; },
    async onDirectoryUpdated() {}, onRemoved() {} };
  const canonical: LaunchPermission[] = [];
  const bridge = createParentBridge({ ledger: h.deps.ledger, cfg: h.deps.cfg, outbox, clock: f.clock, log: f.log,
    self: 'peer_launcher', home: f.daemon.home, dir,
    route(permission, row) { canonical.push(permission); return routeApproval(permission, row, dir, h.deps.cfg, f.daemon.home); } });
  const hooks = bridge.hooksFor(job(), () => job().workspace ?? join(f.workspaceRoot, spec.jobId), () => {});
  const handle = await h.backend().launch(spec, hooks);
  h.deps.ledger.updateJob(spec.jobId, { sessionRef: handle.ref, workspace: String(handle.ref.extra!.workspace), state: 'running' });
  const prompts = () => h.deps.ledger.pendingOutbox(100, f.clock.now()).filter(row => row.kind === 'send')
    .map(row => row.payload as SendRequest).filter(row => row.kind === 'approval_request');
  return { f, h, handle, canonical, prompts, bridge, hooks, hooksJobId: spec.jobId,
    deliverQuestion(prompt: SendRequest) {
      const row = h.deps.ledger.pendingOutbox(1000, f.clock.now()).find(row => row.key === prompt.idempotency_key)!;
      const result = { message_id: 'question-card-' + parseQuestion(prompt.metadata)!.question_id,
        thread_id: prompt.thread_id!, deliveries: [], spilled: false };
      h.deps.ledger.markOutbox(row.id, 'sent', result);
      for (const callback of callbacks) callback(row, result);
      return result;
    },
    async drain() { await handle.activity(); await handle.activity(); },
    async decide(prompt: SendRequest, actor = 'peer_operator') {
      const row = h.deps.ledger.pendingOutbox(100, f.clock.now()).find(row => row.key === prompt.idempotency_key)!;
      const sent = { message_id: 'approval-card', thread_id: prompt.thread_id ?? 'operator-thread', deliveries: [], spilled: false };
      h.deps.ledger.markOutbox(row.id, 'sent', sent);
      for (const callback of callbacks) callback(row, sent);
      const response = threadDelivery(sent.thread_id, actor, '', 'wake');
      response.message.kind = 'approval_response';
      response.message.approval_response = { approval_id: prompt.approval_request!.approval_id, decision: prompt.approval_request!.options[0] };
      assert.equal(await bridge.handleApprovalResponse(response), 'consumed');
      await handle.activity(); await handle.activity();
    },
    finish() { bridge.abandonAll(spec.jobId, 'session_ended'); },
  };
}

const questionTimeout = 'no answer from requester; use your best judgement and say what you assumed';
for (const change of ['question-id', 'text', 'header', 'option-label', 'option-description', 'allow-other', 'turn', 'item', 'reconnect'] as const) {
  test(`W-I2 native reused question RPC id opens its own real bridge question: ${change}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await nativeRoutingHarness(t, {});
    const prompts = () => s.h.deps.ledger.pendingOutbox(1000, s.f.clock.now())
      .filter(row => row.kind === 'send').map(row => row.payload as SendRequest).filter(row => parseQuestion(row.metadata));
    async function answer(prompt: SendRequest, text: string) {
      const result = s.deliverQuestion(prompt);
      const reply = threadDelivery(prompt.thread_id!, s.h.job().requester, text, 'wake');
      reply.message.in_reply_to = result.message_id;
      assert.equal(await s.bridge.handleThreadReply(reply), 'consumed');
      await s.drain();
    }
    try {
      const method = 'item/tool/requestUserInput', id = 7;
      const a = { threadId: s.handle.ref.id, turnId: s.f.daemon.threads.get(s.handle.ref.id)!.turns[0].id, itemId: 'question-item-A',
        questions: [{ id: 'choice-A', header: 'Choice', question: 'Choose a color', isOther: false, isSecret: false,
          options: [{ label: 'Blue', description: 'Use blue' }, { label: 'Green', description: 'Use green' }] }] };
      s.f.daemon.serverRequest(method, a, id); await s.drain();
      const first = prompts()[0]; assert.ok(first);
      assert.deepEqual(parseQuestion(first.metadata)!.questions.map(q => q.id), ['choice-A']);
      assert.equal(s.f.daemon.replies.length, 0);
      // Identical live replay is still one bridge row and one pending wire call.
      s.f.daemon.serverRequest(method, structuredClone(a), id); await s.drain();
      assert.equal(prompts().length, 1); assert.equal(s.bridge.open(s.hooksJobId).questions, 1);
      await answer(first, 'Blue');
      assert.deepEqual(s.f.daemon.replies, [{ id, result: { answers: { 'choice-A': { answers: ['Blue'] } } } }]);
      // Completed identical replay dedupes to the existing closed bridge row:
      // it gets the same answer again and publishes no second question.
      s.f.daemon.serverRequest(method, structuredClone(a), id); await s.drain();
      assert.equal(prompts().length, 0);
      assert.deepEqual(s.f.daemon.replies.slice(1), [{ id, result: { answers: { 'choice-A': { answers: ['Blue'] } } } }]);
      const b = structuredClone(a);
      if (change === 'question-id' || change === 'reconnect') b.questions[0].id = 'choice-B';
      if (change === 'text') b.questions[0].question = 'Choose the next color';
      if (change === 'header') b.questions[0].header = 'Next choice';
      if (change === 'option-label') b.questions[0].options[0].label = 'Violet';
      if (change === 'option-description') b.questions[0].options[0].description = 'Use blue for the next stage';
      if (change === 'allow-other') b.questions[0].isOther = true;
      if (change === 'turn') b.turnId += '-B';
      if (change === 'item') b.itemId = 'question-item-B';
      if (change === 'reconnect') {
        s.f.daemon.failNext('thread/read', 'drop'); await assert.rejects(s.handle.activity());
        await s.drain();
        assert.equal(s.f.methods('thread/resume').length, 1);
      }
      const before = s.f.daemon.replies.length;
      s.f.daemon.serverRequest(method, b, id); await s.drain();
      const next = prompts()[0];
      assert.ok(next, 'distinct logical question sharing a wire id must publish a new requester card');
      const q = parseQuestion(next.metadata)!;
      assert.notEqual(q.question_id, parseQuestion(first.metadata)!.question_id);
      assert.deepEqual(q.questions.map(question => question.id), [b.questions[0].id]);
      assert.equal(s.f.daemon.replies.length, before, 'B must not immediately receive A fallback');
      s.f.clock.advance(s.h.deps.cfg.questions.blocking_timeout_ms - 1); await s.drain();
      assert.equal(s.f.daemon.replies.length, before, 'B owns its full answer window');
      if (change === 'reconnect') {
        s.f.clock.advance(1); await s.drain();
        assert.deepEqual(s.f.daemon.replies.at(-1), { id, result: { answers: { [b.questions[0].id]: { answers: [questionTimeout] } } } });
      } else {
        await answer(next, 'Green');
        assert.deepEqual(s.f.daemon.replies.at(-1), { id, result: { answers: { [b.questions[0].id]: { answers: ['Green'] } } } });
      }
      assert.equal(s.f.daemon.replies.length, before + 1);
    } finally { s.finish(); }
  });
}

test('W-I2 native numeric and string question ids remain distinct; secret requests stay refused', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await nativeRoutingHarness(t, {});
  try {
    const method = 'item/tool/requestUserInput';
    const params = { threadId: s.handle.ref.id, turnId: 'typed-turn', itemId: 'typed-item',
      questions: [{ id: 'typed-choice', question: 'Choose', isOther: true, isSecret: false }] };
    s.f.daemon.serverRequest(method, params, 7);
    s.f.daemon.serverRequest(method, structuredClone(params), '7'); await s.drain();
    const rows = s.h.deps.ledger.openQuestions();
    assert.equal(rows.length, 2, 'numeric and string wire ids are distinct logical question identities');
    assert.notEqual(rows[0].questionId, rows[1].questionId);
    assert.equal(s.f.daemon.replies.length, 0);
    s.f.clock.advance(s.h.deps.cfg.questions.blocking_timeout_ms); await s.drain();
    assert.deepEqual(s.f.daemon.replies.map(row => row.id), [7, '7']);
    for (const row of s.f.daemon.replies) assert.deepEqual(row.result, { answers: { 'typed-choice': { answers: [questionTimeout] } } });
    const secret = structuredClone(params); secret.questions[0].isSecret = true; secret.questions[0].question = 'private-secret-question-prose';
    s.f.daemon.serverRequest(method, secret, 7); await s.drain();
    assert.deepEqual(s.f.daemon.replies.at(-1), { id: 7, result: { answers: { 'typed-choice': { answers: ['secrets cannot be provided through vecnet'] } } } });
    assert.equal(s.h.deps.ledger.openQuestions().length, 0);
    assert.equal(JSON.stringify(s.h.deps.ledger.pendingOutbox(1000, s.f.clock.now())).includes('private-secret-question-prose'), false);
  } finally { s.finish(); }
});

for (const kind of ['outside-grant-root', 'sensitive-file-change', 'moved-sensitive-file', 'network-only'] as const) {
  test(`native ${kind} reaches the operator through real canonicalization, routing and parent bridge`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await nativeRoutingHarness(t, kind === 'network-only' ? { network: true } :
      { presets: [kind === 'outside-grant-root' ? 'outside-workspace' : 'privileged'] });
    try {
      const threadId = s.handle.ref.id, turnId = s.f.daemon.threads.get(threadId)!.turns[0].id;
      let method = 'item/fileChange/requestApproval';
      const params: Record<string, any> = { threadId, turnId, itemId: 'approval-item' };
      const path = kind === 'outside-grant-root' ? join(s.f.dir, 'outside-workspace') : join(s.f.daemon.home, '.ssh', 'config');
      if (kind === 'outside-grant-root') {
        params.grantRoot = path;
        s.f.daemon.notify('item/started', { threadId, turnId, item: fileChange(params.itemId, join(path, 'new.txt')) });
      }
      else if (kind === 'sensitive-file-change' || kind === 'moved-sensitive-file') s.f.daemon.notify('item/started', { threadId, turnId,
        item: { id: params.itemId, type: 'fileChange', status: 'inProgress', changes: [{
          path: kind === 'moved-sensitive-file' ? join(String(s.handle.ref.extra!.workspace), 'tracked.txt') : path,
          kind: { type: 'update', ...(kind === 'moved-sensitive-file' ? { move_path: path } : {}) }, diff: '+sensitive change' }] } });
      else { method = 'item/commandExecution/requestApproval'; params.networkApprovalContext = { host: 'api.example.invalid', protocol: 'https' }; }
      const requestId = s.f.daemon.serverRequest(method, params);
      await s.drain();
      assert.equal(s.prompts().length, 1);
      const prompt = s.prompts()[0]; assert.deepEqual(prompt.recipients, ['peer_operator']);
      const permission = s.canonical[0]; assert.ok(permission);
      assert.equal(permission.backend_method, method);
      if (kind === 'network-only') {
        assert.equal(permission.kind, 'network'); assert.equal(permission.fidelity.host, 'enforced');
        assert.deepEqual(permission.host, { name: 'api.example.invalid', protocol: 'https' });
      } else {
        assert.equal(permission.kind, 'edit'); assert.equal(permission.fidelity.paths, 'enforced');
        assert.equal(permission.outside_workspace, true);
        assert.ok(permission.paths?.some(entry => entry.path === path && entry.access === (kind === 'moved-sensitive-file' ? 'move' : 'write')));
        if (kind === 'outside-grant-root') {
          assert.equal(permission.scope, 'session'); assert.equal(permission.options[0].grants, 'session');
        }
      }
      assert.equal(s.f.daemon.replies.some(reply => reply.id === requestId), false, 'wait for the actual operator decision');
      await s.decide(prompt);
      assert.deepEqual(s.f.daemon.replies.filter(reply => reply.id === requestId), [{ id: requestId, result: { decision: 'accept' } }]);
    } finally { s.finish(); }
  });
}

/** Codex keeps an open request over a lost connection and sends it again right behind the next resume reply. */
async function replayHarness(t: TestContext, kind: 'command' | 'files' | 'question') {
  const s = await nativeRoutingHarness(t, {}), threadId = s.handle.ref.id, thread = s.f.daemon.threads.get(threadId)!, turnId = thread.turns[0].id;
  s.f.daemon.setReplayPending(true);
  const file = join(String(s.handle.ref.extra!.workspace), 'tracked.txt');
  const item = fileChange('asked-item', file);
  if (kind === 'files') s.f.daemon.notify('item/started', { threadId, turnId, item });
  const id = kind === 'question'
    ? s.f.daemon.serverRequest('item/tool/requestUserInput', { threadId, turnId, itemId: item.id, questions: [{ id: 'choice', question: 'Which color?', isOther: true, isSecret: false }] })
    : s.f.daemon.serverRequest(kind === 'files' ? 'item/fileChange/requestApproval' : 'item/commandExecution/requestApproval',
      { threadId, turnId, itemId: item.id, ...(kind === 'command' ? { command: 'git push' } : {}) });
  await s.drain();
  const sends = () => s.h.deps.ledger.pendingOutbox(1000, s.f.clock.now()).filter(row => row.kind === 'send').map(row => row.payload as SendRequest);
  const cards = () => kind === 'question' ? sends().filter(row => parseQuestion(row.metadata)) : s.prompts();
  const replies = () => s.f.daemon.replies.filter(reply => reply.id === id).map(reply => reply.result);
  return { ...s, id, item, file, thread, turnId, sends, cards, replies,
    async answer(card: SendRequest) {
      if (kind !== 'question') { await s.decide(card, s.h.job().requester); return; }
      const reply = threadDelivery(card.thread_id!, s.h.job().requester, 'Blue', 'wake');
      reply.message.in_reply_to = s.deliverQuestion(card).message_id;
      assert.equal(await s.bridge.handleThreadReply(reply), 'consumed'); await s.drain();
    },
    /** What the daemon does at its start: abandon the open rows, then attach with a new backend. */
    async restart() {
      s.f.daemon.disconnect(); s.bridge.abandonAll(s.hooksJobId, 'restart');
      const result = await (await s.f.create()).reattach(s.handle.ref, s.hooks);
      if (result.found === 'none') throw new Error('owned session missing');
      return result.handle;
    } };
}
for (const kind of ['command', 'files', 'question'] as const) for (const seam of ['reconnect', 'restart'] as const) {
  test(`an open ${kind} request is asked again after a ${seam}, and the new answer counts`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await replayHarness(t, kind);
    try {
      const [old] = s.cards(); assert.ok(old);
      if (seam === 'reconnect') { s.f.daemon.disconnect(); await assert.doesNotReject(s.handle.activity().catch(() => s.handle.activity())); }
      else { s.thread.turns[0].items.push(s.item); await s.restart(); }
      await until(() => s.cards().length === 2, 'the new card');
      assert.deepEqual(s.replies(), []);
      const next = s.cards()[1]; assert.notEqual(next.idempotency_key, old.idempotency_key);
      if (kind === 'files') assert.deepEqual((next.metadata!['launch.permission'] as LaunchPermission).paths?.map(p => p.path), [s.file]);
      await s.answer(next);
      await until(() => s.replies().length > 0, 'the reply');
      assert.deepEqual(s.replies(), [kind === 'question' ? { answers: { choice: { answers: ['Blue'] } } } : { decision: 'accept' }]);
    } finally { s.finish(); }
  });
}

test('an answered question whose reply is lost with the connection is replayed with that answer', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await replayHarness(t, 'question');
  try {
    const [card] = s.cards(); await s.answer(card); await until(() => s.replies().length === 1, 'the first reply');
    s.f.daemon.replies.length = 0; s.f.daemon.disconnect(); await until(() => !s.f.daemon.peers(), 'the lost connection');
    await s.handle.activity(); await until(() => s.replies().length > 0, 'the reply to the replay');
    assert.deepEqual(s.replies(), [{ answers: { choice: { answers: ['Blue'] } } }]); assert.equal(s.cards().length, 0, 'no new card');
  } finally { s.finish(); }
});

test('a replayed file change that the thread does not record is denied, and the requester is told', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await replayHarness(t, 'files');
  try {
    assert.equal(s.cards().length, 1); await s.restart();
    await until(() => s.replies().length > 0, 'the reply');
    assert.deepEqual(s.replies(), [{ decision: 'decline' }]); assert.equal(s.cards().length, 1);
    assert.equal(s.sends().filter(row => /which files/.test(row.content.text)).length, 1);
  } finally { s.finish(); }
});

test('a connection lost while the files of a change are looked up asks nobody and posts no note', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks), threadId = handle.ref.id;
  const read = f.daemon.holdNextResponse('thread/turns/list');
  f.daemon.serverRequest('item/fileChange/requestApproval', { threadId, turnId: f.daemon.threads.get(threadId)!.turns[0].id, itemId: 'unseen' });
  await read.received; f.daemon.disconnect(); await until(() => !f.daemon.peers(), 'the lost connection');
  assert.equal((await handle.activity()).openApprovals, 0); assert.deepEqual(f.permissions, []); assert.deepEqual(f.daemon.replies, []);
});

for (const end of ['is announced', 'is read from the history'] as const) test(`the files of a change are forgotten when the end of its turn ${end}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await replayHarness(t, 'files');
  try {
    if (end === 'is announced') { s.f.daemon.complete(s.turnId, []); await s.drain(); }
    else { s.thread.turns[0].status = 'completed'; await take(s.handle, 1); }
    const id = s.f.daemon.serverRequest('item/fileChange/requestApproval', { threadId: s.handle.ref.id, turnId: s.turnId, itemId: s.item.id, reason: 'late' });
    await until(() => s.f.daemon.replies.some(reply => reply.id === id), 'the reply');
    assert.deepEqual(s.f.daemon.replies.find(reply => reply.id === id)?.result, { decision: 'decline' }); assert.equal(s.cards().length, 1);
  } finally { s.finish(); }
});

test('a request replayed behind a resume reply that came too late is not declined, and the next resume asks it', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create(), handle = await backend.launch(f.spec(), f.hooks), threadId = handle.ref.id;
  const other = await backend.launch(f.spec('other'), f.hooks);
  f.daemon.setReplayPending(true); f.daemon.disconnect(); await until(() => !f.daemon.peers(), 'the lost connection');
  const resume = f.daemon.holdNextResponse('thread/resume'); t.mock.timers.enable({ apis: ['setTimeout'] });
  const attached = assert.rejects(handle.activity(), /response_timeout/); await resume.received;
  t.mock.timers.tick(15_000); await attached; t.mock.timers.reset();
  const id = f.daemon.serverRequest('item/commandExecution/requestApproval', { threadId, command: 'git push' }); resume.release();
  // The other session's answers come over the same connection, behind the request.
  await other.activity(); assert.deepEqual(f.daemon.replies, []);
  await handle.activity(); await until(() => f.daemon.replies.length > 0, 'the reply');
  assert.deepEqual(f.daemon.replies, [{ id, result: { decision: 'accept' } }]); assert.equal(f.permissions.length, 1);
});

for (const outcome of ['policy refused', 'resume refused', 'connection closed'] as const) {
  test(`a request that waits for the policy check ends with it: ${outcome}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks), threadId = handle.ref.id;
    f.daemon.disconnect(); await until(() => !f.daemon.peers(), 'the lost connection');
    if (outcome === 'policy refused') f.daemon.threads.get(threadId)!.effective!.approvalPolicy = 'never';
    if (outcome === 'resume refused') f.daemon.failNext('thread/resume', { code: -32000, message: 'no' });
    const resume = f.daemon.holdNextResponse('thread/resume'), attached = assert.rejects(handle.activity()); await resume.received;
    const id = f.daemon.serverRequest('item/commandExecution/requestApproval', { threadId, command: 'git push' });
    if (outcome === 'connection closed') f.daemon.disconnect(); else resume.release();
    await attached;
    if (outcome !== 'connection closed') await until(() => f.daemon.replies.length > 0, 'the reply');
    assert.deepEqual(f.daemon.replies, outcome === 'connection closed' ? [] : [{ id, result: { decision: 'decline' } }]);
    assert.equal(f.permissions.length, 0);
    f.daemon.threads.get(threadId)!.effective!.approvalPolicy = 'on-request';
    assert.equal((await handle.activity()).openApprovals, 0);
  });
}

for (const variant of ['unknown-paths', 'mismatched-item', 'additional-permissions'] as const) {
  test(`native unrepresentable approval fails closed without a requester card: ${variant}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await nativeRoutingHarness(t, {});
    try {
      const threadId = s.handle.ref.id, turnId = s.f.daemon.threads.get(threadId)!.turns[0].id;
      const params: Record<string, any> = { threadId, turnId, itemId: 'unknown-item' };
      let method = 'item/fileChange/requestApproval';
      if (variant === 'mismatched-item') s.f.daemon.notify('item/started', { threadId, turnId: 'different-turn',
        item: { id: params.itemId, type: 'fileChange', changes: [{ path: join(s.f.dir, 'outside'), kind: { type: 'add' } }] } });
      if (variant === 'additional-permissions') {
        method = 'item/commandExecution/requestApproval'; params.command = 'git status';
        params.additionalPermissions = { fileSystem: { write: ['/outside'] } };
      }
      const id = s.f.daemon.serverRequest(method, params); await s.drain();
      assert.deepEqual(s.prompts(), []); assert.deepEqual(s.canonical, []);
      assert.deepEqual(s.f.daemon.replies.filter(reply => reply.id === id), [{ id, result: { decision: 'decline' } }]);
    } finally { s.finish(); }
  });
}


test('standalone native launcher check prints health and exits without leaving its probe socket open', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), config = join(f.dir, 'check.json');
  await writeFile(join(f.dir, 'credential'), 'fixture-only-not-a-live-secret\n', { mode: 0o600 });
  await writeFile(config, JSON.stringify({host: 'check', hub: {url: 'http://127.0.0.1:1', credential_file: join(f.dir, 'credential')}, state_dir: join(f.dir, 'state'),
    backends: [{id: 'codex-app-server', module: './backends/codex-app-server/index.ts', config: f.config}],
    projects: {test: {repo_root: f.repo, base_ref: 'base'}}, policies: {default: {backends: ['codex-app-server'], projects: ['test']}} }));
  const main = fileURLToPath(new URL('../../src/main.ts', import.meta.url));
  const stdout = await new Promise<string>((resolve, reject) => execFile(process.execPath, ['--disable-warning=ExperimentalWarning', main, 'check', '--config', config],
    {timeout: 5000}, (error, stdout) => error ? reject(error) : resolve(stdout)));
  const report = JSON.parse(stdout);
  assert.equal(report.backends[0].ok, true); assert.equal(report.backends[0].version, '0.166.0');
  assert.equal(f.methods('thread/resume').length, 0); assert.equal(f.methods('thread/start').length, 0);
});


test('native reused RPC id cannot replay a prior requester grant onto a changed operator scope', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await nativeRoutingHarness(t,{presets:['outside-workspace','privileged']});
  try {
    const threadId=s.handle.ref.id,turnId=s.f.daemon.threads.get(threadId)!.turns[0].id;
    const method='item/fileChange/requestApproval';
    const initial={threadId,turnId,itemId:'first-file-approval',grantRoot:String(s.handle.ref.extra!.workspace)};
    for (const item of ['first-file-approval','second-file-approval']) s.f.daemon.notify('item/started',{threadId,turnId,item:fileChange(item,join(initial.grantRoot,'tracked.txt'))});
    const id=s.f.daemon.serverRequest(method,initial);await s.drain();
    const first=s.prompts()[0];assert.ok(first);assert.deepEqual(first.recipients,[s.h.job().requester]);
    await s.decide(first,s.h.job().requester);
    assert.equal(s.f.daemon.replies.filter(r=>r.id===id).length,1);
    const changed={...initial,itemId:'second-file-approval',grantRoot:join(s.f.daemon.home,'.ssh')};
    s.f.daemon.serverRequest(method,changed,id);await s.drain();
    const next=s.prompts().find(prompt=>prompt.idempotency_key!==first.idempotency_key);
    assert.ok(next,'changed scope must open a distinct approval instead of replaying the old grant');
    assert.deepEqual(next.recipients,['peer_operator']);
    assert.equal(s.f.daemon.replies.filter(r=>r.id===id).length,1,'no cached acceptance before operator decision');
    await s.decide(next);
    assert.deepEqual(s.f.daemon.replies.filter(r=>r.id===id).map(r=>r.result),[{decision:'accept'},{decision:'accept'}]);
  } finally {s.finish();}
});

test('fix3 unchanged native wire replay binds approval to canonical scope after a symlink retarget', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await nativeRoutingHarness(t, { presets: ['outside-workspace', 'privileged'] });
  try {
    const workspace = String(s.handle.ref.extra!.workspace), ordinary = join(workspace, 'ordinary');
    const sensitive = join(s.f.daemon.home, '.ssh'), link = join(workspace, 'grant-link');
    await mkdir(ordinary); await mkdir(sensitive); await symlink(ordinary, link);
    const threadId = s.handle.ref.id, turnId = s.f.daemon.threads.get(threadId)!.turns[0].id;
    const method = 'item/fileChange/requestApproval';
    const raw = Object.freeze({ threadId, turnId, itemId: 'unchanged-file-item', grantRoot: link });
    s.f.daemon.notify('item/started', { threadId, turnId, item: fileChange(raw.itemId, join(String(s.handle.ref.extra!.workspace), 'tracked.txt')) });
    const id = s.f.daemon.serverRequest(method, raw); await s.drain();
    const first = s.prompts()[0]; assert.ok(first);
    assert.deepEqual(first.recipients, [s.h.job().requester]);
    assert.equal(s.canonical.at(-1)!.outside_workspace, false);
    assert.equal(s.canonical.at(-1)!.paths![0].path, ordinary);
    await s.decide(first, s.h.job().requester);
    assert.equal(s.f.daemon.replies.filter(reply => reply.id === id).length, 1);
    // An identical completed operation remains an idempotent bridge replay.
    s.f.daemon.serverRequest(method, raw, id); await s.drain();
    assert.deepEqual(s.prompts(), []);
    assert.equal(s.f.daemon.replies.filter(reply => reply.id === id).length, 2);
    // Every native wire field stays unchanged. Only canonical filesystem scope
    // changes, independently of the adapter's method/raw-draft fingerprint.
    await rm(link); await symlink(sensitive, link);
    s.f.daemon.serverRequest(method, raw, id); await s.drain();
    assert.deepEqual(s.f.daemon.serverRequests.filter(request => request.id === id),
      Array.from({ length: 3 }, () => ({ id, method, params: raw })));
    const operator = s.prompts()[0];
    assert.ok(operator, 'retargeted canonical scope requires a fresh operator decision');
    assert.notEqual(operator.approval_request!.approval_id, first.approval_request!.approval_id);
    assert.deepEqual(operator.recipients, ['peer_operator']);
    assert.equal(s.canonical.at(-1)!.outside_workspace, true);
    assert.equal(s.canonical.at(-1)!.paths![0].path, sensitive);
    assert.equal(s.f.daemon.replies.filter(reply => reply.id === id).length, 2, 'no third response before operator authority');
    await s.decide(operator);
    assert.deepEqual(s.f.daemon.replies.filter(reply => reply.id === id).map(reply => reply.result),
      [{ decision: 'accept' }, { decision: 'accept' }, { decision: 'accept' }]);
  } finally { s.finish(); }
});

test('fix3 legacy unscoped request cache cannot authorize an identical replay', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await nativeRoutingHarness(t, {});
  try {
    const options: PermissionRequest['options'] = [
      { id: 'accept', label: 'Allow once', grants: 'once' }, { id: 'decline', label: 'Deny', grants: 'deny' },
    ];
    const request: PermissionRequest = { requestId: 'legacy-opaque-request', summary: 'Write a file', options, defaultOnExpiry: 'decline',
      permission: { kind: 'edit', backend_method: 'item/fileChange/requestApproval', scope: 'once', options,
        paths: [{ path: join(String(s.handle.ref.extra!.workspace), 'tracked.txt'), access: 'write' }],
        fidelity: { kind: 'enforced', command: 'none', paths: 'enforced', host: 'none' }, backend_raw: { unchanged: true } } };
    const pending = s.hooks.onPermissionRequest(request, new AbortController().signal);
    const first = s.prompts()[0]; assert.ok(first);
    await s.decide(first, s.h.job().requester); assert.equal((await pending).optionId, 'accept');
    const priorId = first.approval_request!.approval_id;
    const prior = s.h.deps.ledger.approval(priorId)!;
    const kv = s.h.deps.ledger.kv('parent-bridge');
    for (const key of kv.keys().filter(key => key.startsWith('request'))) kv.delete(key);
    const legacyKey = `request.${prior.jobId}.${createHash('sha256').update(request.requestId).digest('hex').slice(0, 24)}`;
    kv.set(legacyKey, priorId);
    assert.deepEqual(kv.keys().filter(key => key.startsWith('request')), [legacyKey]);
    let resolved = false;
    const replay = s.hooks.onPermissionRequest(request, new AbortController().signal);
    void replay.then(() => { resolved = true; }); await Promise.resolve();
    const next = s.prompts()[0];
    assert.ok(next, 'legacy unscoped cache is insufficient authority even for identical replay');
    assert.notEqual(next.approval_request!.approval_id, priorId); assert.equal(resolved, false);
    await s.decide(next, s.h.job().requester); assert.equal((await replay).optionId, 'accept');
  } finally { s.finish(); }
});

for (const change of ['option-meaning', 'method', 'scope'] as const) {
  test(`fix3 bridge cache binds the complete canonical permission when ${change} changes`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await nativeRoutingHarness(t, {});
    try {
      const options: PermissionRequest['options'] = [
        { id: 'accept', label: 'Allow once', grants: 'once' }, { id: 'decline', label: 'Deny', grants: 'deny' },
      ];
      const request: PermissionRequest = { requestId: 'same-opaque-request', summary: 'Write a file', options, defaultOnExpiry: 'decline',
        permission: { kind: 'edit', backend_method: 'item/fileChange/requestApproval', scope: 'session', options,
          paths: [{ path: join(String(s.handle.ref.extra!.workspace), 'tracked.txt'), access: 'write' }],
          fidelity: { kind: 'enforced', command: 'none', paths: 'enforced', host: 'none' }, backend_raw: { unchanged: true } } };
      const firstPending = s.hooks.onPermissionRequest(request, new AbortController().signal);
      const first = s.prompts()[0]; assert.ok(first);
      await s.decide(first, s.h.job().requester); assert.equal((await firstPending).optionId, 'accept');
      assert.equal((await s.hooks.onPermissionRequest(request, new AbortController().signal)).optionId, 'accept');
      assert.deepEqual(s.prompts(), [], 'stable canonical replay creates no new card');
      const changed = structuredClone(request);
      if (change === 'option-meaning') {
        changed.options[0] = { id: 'accept-session', label: 'Allow session', grants: 'session' };
        changed.permission.options = changed.options;
      } else if (change === 'method') changed.permission.backend_method = 'item/otherFileChange/requestApproval';
      else changed.permission.scope = 'once';
      let resolved = false;
      const nextPending = s.hooks.onPermissionRequest(changed, new AbortController().signal);
      void nextPending.then(() => { resolved = true; });
      await Promise.resolve();
      const next = s.prompts()[0]; assert.ok(next, 'changed canonical operation cannot use the old decision');
      assert.notEqual(next.approval_request!.approval_id, first.approval_request!.approval_id);
      assert.equal(resolved, false);
      await s.decide(next, s.h.job().requester);
      assert.equal((await nextPending).optionId, changed.options[0].id);
    } finally { s.finish(); }
  });
}

for (const failure of ['retained-broader-policy', 'zero-input-no-rollout'] as const) {
  for (const archiveAvailable of [true, false]) {
    test(`fix3 crash before failure fence: ${failure}, archive ${archiveAvailable ? 'available' : 'unavailable then restored'}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
      const f = await fixture(t), h = await launchHarness(t, f);
      const workspace = join(f.workspaceRoot, h.job().jobId);
      const foreign = { id: 'foreign-fix3', cwd: workspace, threadSource: 'other-owner', name: 'foreign unchanged',
        status: { type: 'idle' }, archived: false, turns: [] };
      f.daemon.threads.set(foreign.id, foreign);
      if (failure === 'retained-broader-policy') f.daemon.retainStartPolicy(policy => { policy.approvalPolicy = 'never'; });
      else { f.daemon.rejectZeroInputResume(true); f.daemon.failNext('thread/name/set', 'drop'); }
      if (!archiveAvailable) f.daemon.setMethodUnavailable('thread/archive', { code: -32001, message: 'archive unavailable' });
      let approvalCalls = 0, questionCalls = 0, settlementChecks = 0;
      const hooks: SessionHooks = { onEvent() {}, async onPermissionRequest() { approvalCalls++; throw new Error('cleanup must not approve'); },
        async onQuestion() { questionCalls++; throw new Error('cleanup must not ask'); } };
      h.deps.hooks = () => hooks;
      h.deps.ledger.updateJob(h.job().jobId, { state: 'launching' });
      // Deliberately bypass startLaunch's catch. Native durable identification
      // survives, but the shared launch-failure fence has never been written.
      await assert.rejects(h.backend().launch(f.spec(), hooks));
      const id = h.owned().id;
      assert.equal(typeof id, 'string'); assert.equal(h.owned().phase, 'identified');
      assert.ok(h.owned().threadSource); assert.equal(h.job().sessionRef, null);
      assert.equal(h.deps.ledger.kv('launch-failure').get(h.job().jobId), undefined);
      const thread = f.daemon.threads.get(id)!; assert.equal(thread.turns.length, 0);
      function guardTerminalReport() {
        const report = h.deps.jobs.report.bind(h.deps.jobs);
        h.deps.jobs.report = (jobId, state, output, text) => {
          if (state === 'failed') {
            assert.equal(h.owned().settled, true); assert.equal(h.owned().phase, 'settled');
            assert.equal(thread.archived, true); settlementChecks++;
          }
          report(jobId, state, output, text);
        };
      }
      function assertNoInputOrForeignOperations() {
        assert.equal(f.methods('thread/start').length, 1); assert.equal(f.methods('turn/start').length, 0);
        assert.equal(f.methods('turn/steer').length, 0); assert.equal(approvalCalls, 0); assert.equal(questionCalls, 0);
        assert.deepEqual(f.daemon.replies, []); assert.deepEqual(h.deps.ledger.openApprovals(), []);
        assert.deepEqual(h.deps.ledger.openQuestions(), []); assert.equal(foreign.archived, false);
        assert.equal(foreign.name, 'foreign unchanged'); assert.deepEqual(foreign.turns, []);
        for (const request of f.daemon.requests.filter(request => Object.hasOwn(request.params, 'threadId'))) {
          assert.equal(request.params.threadId, id, request.method);
        }
      }
      await h.restart(); guardTerminalReport();
      const [first] = await reattachAll(h.deps);
      if (!archiveAvailable) {
        assert.equal(first.outcome, 'unreachable'); assert.equal(h.job().state, 'launching');
        assert.equal(h.job().terminal, null); assert.equal(h.job().reattachPending, true);
        assert.ok(h.deps.ledger.kv('launch-failure').get(h.job().jobId), 'definitive pre-input refusal now has a durable recovery fence');
        assert.equal(h.deps.ledger.counts().open, 1); assert.notEqual(h.owned().settled, true);
        assert.equal(thread.archived, false); assert.deepEqual(h.reports(), ['accepted']);
        await h.restart(); guardTerminalReport(); f.clock.advance(8 * 86400000);
        assert.equal((await retryPending(h.deps))[0].outcome, 'unreachable');
        assert.equal(h.job().terminal, null); assert.equal(h.deps.ledger.counts().open, 1);
        assert.deepEqual((await h.sweep()).workspacesRemoved, []);
        assert.equal((await stat(workspace)).isDirectory(), true);
        assert.ok(h.backend().cleanupWorkspace);
        assert.equal((await h.backend().cleanupWorkspace!(h.job().sessionRef!)).removed, false);
        assertNoInputOrForeignOperations();
        f.daemon.setMethodUnavailable('thread/archive'); f.clock.advance(600001);
        assert.equal((await retryPending(h.deps))[0].outcome, 'lost');
      } else { assert.equal(first.outcome, 'lost'); assert.equal(f.methods('thread/archive').length, 1); }
      assert.equal(h.job().state, 'ended'); assert.equal(h.job().terminal, 'failed');
      assert.equal(h.job().reattachPending, false); assert.equal(h.deps.ledger.counts().open, 0);
      assert.equal(h.deps.ledger.counts().unparked, 0); assert.deepEqual(h.reports(), ['accepted', 'failed']);
      assert.equal(h.job().sessionRef?.id, id); assert.equal(h.owned().settled, true);
      assert.equal(h.owned().phase, 'settled'); assert.equal(settlementChecks, 1); assert.equal(thread.archived, true);
      assert.equal(h.deps.ledger.kv('launch-failure').get(h.job().jobId), undefined);
      assert.ok(f.methods('thread/archive').every(request => request.params.threadId === id));
      assertNoInputOrForeignOperations();
      if (failure === 'zero-input-no-rollout') {
        assert.ok(f.daemon.noRolloutResumeFailures.includes(id)); assert.deepEqual(f.daemon.acceptedResumes, []);
      }
      const archives = f.methods('thread/archive').length;
      await h.restart(); assert.equal(h.owned().phase, 'settled');
      assert.deepEqual(await reattachAll(h.deps), []); assert.deepEqual(await retryPending(h.deps), []);
      f.clock.advance(2); assert.deepEqual((await h.sweep()).workspacesRemoved, [workspace]);
      await assert.rejects(stat(workspace), { code: 'ENOENT' });
      assert.equal(f.methods('thread/archive').length, archives); assertNoInputOrForeignOperations();
    });
  }
}

for (const temporary of ['transport-drop', 'unclassified-rpc-error'] as const) {
  test(`fix3 pre-fence ${temporary} stays pending and later adopts the successful owned launch`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const f = await fixture(t), h = await launchHarness(t, f);
    f.daemon.failNext('thread/name/set', 'drop'); h.deps.ledger.updateJob(h.job().jobId, { state: 'launching' });
    await assert.rejects(h.backend().launch(f.spec(), f.hooks));
    const id = h.owned().id; await h.restart();
    if (temporary === 'transport-drop') f.daemon.failNext('thread/resume', 'drop');
    else f.daemon.setMethodUnavailable('thread/resume', { code: -32000, message: 'temporary backend unavailable' });
    assert.equal((await reattachAll(h.deps))[0].outcome, 'unreachable');
    assert.equal(h.job().terminal, null); assert.equal(h.job().reattachPending, true);
    assert.equal(h.deps.ledger.kv('launch-failure').get(h.job().jobId), undefined);
    f.clock.advance(8 * 86400000);
    if (temporary === 'transport-drop') f.daemon.failNext('thread/resume', 'drop');
    assert.equal((await retryPending(h.deps))[0].outcome, 'unreachable');
    assert.equal(h.deps.ledger.counts().open, 1); assert.deepEqual(h.reports(), ['accepted']);
    assert.deepEqual((await h.sweep()).workspacesRemoved, []);
    assert.equal(f.methods('thread/archive').length, 0); assert.equal(f.methods('turn/start').length, 0);
    assert.notEqual(h.owned().settled, true);
    f.daemon.setMethodUnavailable('thread/resume'); await h.restart(); f.clock.advance(600001);
    const [result] = await retryPending(h.deps);
    assert.equal(result.outcome, 'live'); assert.ok('handle' in result);
    if (!('handle' in result)) throw new Error('valid zero-input ownership should be adopted');
    assert.equal(result.handle.ref.id, id); assert.equal(h.job().terminal, null);
    assert.equal(h.job().state, 'running'); assert.equal(h.job().reattachPending, false);
    assert.deepEqual(h.reports(), ['accepted', 'running']);
    assert.equal(f.methods('thread/start').length, 1); assert.equal(f.methods('turn/start').length, 0);
    assert.equal(f.methods('thread/archive').length, 0);
  });
}

for (const lost of ['before Codex took them', 'after Codex took them', 'before Codex took them, and it has no record of the thread'] as const) {
  test(`launch instructions lost with the connection ${lost}: the launch goes on or says why not`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), { f, h } = s, d = launch(h.clock.now(), s.input), jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id;
    f.daemon.rejectZeroInputResume(lost.endsWith('thread')); f.daemon.failNext('turn/start', lost.startsWith('before') ? 'drop' : 'accept-drop');
    await h.push('delivery', d); const later = message(thread, REQUESTER, 'later', {}); later.message.priority = 'wake_idle'; await h.push('delivery', later);
    if (lost.endsWith('thread')) {
      await s.pass(() => h.statuses(jobId).length === 3, 'the end'); assert.deepEqual([h.statuses(jobId)[2].state, h.statuses(jobId)[2].output],
        ['failed', { error: 'session_exited', reason: 'the launch instructions never reached Codex; launch again if the work is still needed' }]);
      assert.equal(s.thread().archived, true); assert.equal(f.methods('turn/start').length, 1);
      await until(() => s.receipts(d.delivery_id).length + s.receipts(later.delivery_id).length === 2, 'the receipts'); assert.deepEqual([...s.receipts(d.delivery_id), ...s.receipts(later.delivery_id)].map(r => r.state), ['failed', 'failed']); return;
    }
    await s.pass(() => s.thread()?.turns.length === 1, 'the prompt'); f.daemon.complete(s.thread().turns[0].id, [final('started')]);
    await s.pass(() => s.thread().turns.length === 2, 'the later message'); assert.deepEqual(h.replies(thread)[0].metadata!['launch.consumed'], [d.message.message_id]);
    assert.equal(f.methods('turn/start').length, lost.startsWith('before') ? 3 : 2); assert.deepEqual(h.statuses(jobId).map(x => x.state), ['accepted', 'running']);
    await until(() => s.receipts(d.delivery_id).length > 0, 'the receipt'); assert.deepEqual(s.receipts(d.delivery_id), [{ delivery_id: d.delivery_id, state: 'processed' }]);
  });
}
/** A job whose launch prompt got no answer, while Codex holds its answer to the lookup of that prompt. */
async function promptLookup(t: TestContext, restart = false) {
  const s = await daemonHarness(t), { f, h } = s, d = launch(h.clock.now(), s.input), jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id;
  f.daemon.failNext('turn/start', 'drop'); f.daemon.setMethodUnavailable('thread/turns/list', { code: -32603, message: 'broken' });
  await h.push('delivery', d); await until(() => f.methods('turn/start').length === 1 && h.statuses(jobId).some(x => x.state === 'running'), 'the prompt'); if (restart) await s.restart();
  for (let n = 0; n < 4; n++) { h.clock.advance(1000); await settle(20); }
  const lookup = f.daemon.holdNextResponse('thread/turns/list'); let looks = false; void lookup.received.then(() => { looks = true; }); f.daemon.setMethodUnavailable('thread/turns/list');
  await until(() => { h.clock.advance(250); return looks; }, 'the lookup'); await settle(30);
  return { s, f, h, d, jobId, thread, lookup, over: () => h.statuses(jobId).filter(x => ['succeeded', 'failed', 'cancelled'].includes(x.state)).map(x => x.state) };
}
for (const how of ['cancel', 'settle'] as const) for (const look of ['is slow', 'is refused once', 'is slow, behind a restart of the launcher'] as const) {
  if (how === 'settle' && look === 'is refused once') continue; // A settle that Codex refuses is given up.
  test(`a lost launch prompt is not sent again behind a stored ${how} whose first request to Codex ${look}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const p = await promptLookup(t, look.endsWith('launcher')), { s, f, h } = p, next = look === 'is refused once' ? undefined : f.daemon.holdNextResponse('thread/turns/list');
    if (!next) f.daemon.failNext('thread/turns/list', { code: -32603, message: 'busy' });
    const { d } = await askEnd(s, how, p);
    // A settle asks for the prompt itself first, and Codex reads for one of the two at a time.
    await (how === 'settle' ? settle(50) : next ? next.received : until(() => /session cancel failed/.test(h.log.text()), 'the failed try'));
    p.lookup.release(); await next?.received; await settle(100); assert.equal(f.methods('turn/start').length, 1); next?.release();
    for (let n = 0; n < 60 && !p.over().length; n++) { h.clock.advance(1000); await settle(10); }
    assert.deepEqual(p.over(), [how === 'cancel' ? 'cancelled' : 'succeeded']); assert.equal(f.methods('turn/start').length, 1); assert.equal(s.thread().archived, true);
    await until(() => s.receipts(d!.delivery_id).length > 0 && s.receipts(p.d.delivery_id).length > 0, 'the receipts'); assert.deepEqual([s.receipts(d!.delivery_id), s.receipts(p.d.delivery_id)].map(r => r.map(x => x.state)), [['processed'], ['failed']]);
  });
}
for (const seconds of [0, 5, 40]) for (const turn of ['has ended', 'runs', 'never began'] as const) {
  if (turn !== 'has ended' && seconds === 40) continue;
  test(`a settle while the first turn/start has no answer yet, Codex away for ${seconds} s, and its turn ${turn}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), { f, h } = s, d = launch(h.clock.now(), s.input), jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id;
    f.daemon.failNext('turn/start', turn === 'never began' ? 'drop' : 'accept-drop'); let away = false; const cut = () => { if (away) f.daemon.failNext('initialize', 'drop'); };
    f.daemon.setMethodUnavailable('thread/turns/list', { code: -32603, message: 'broken' }); await h.push('delivery', d); await until(() => h.statuses(jobId).some(x => x.state === 'running'), 'the running job');
    if (seconds) { away = true; for (let n = 0; n < 80; n++) cut(); f.daemon.disconnect(); await settle(20); } if (turn === 'has ended') f.daemon.complete(s.thread().turns[0].id, [final('the result')]);
    const { d: stop } = await askEnd(s, 'settle', { jobId, thread }); for (let n = 0; n < seconds; n++) { h.clock.advance(1000); await settle(5); } if (seconds) assert.equal(h.statuses(jobId).length, 2);
    f.daemon.clearFailures('initialize'); f.daemon.setMethodUnavailable('thread/turns/list');
    for (let n = 0; n < 90 && h.statuses(jobId).length < 3; n++) { h.clock.advance(1000); await settle(10); }
    assert.deepEqual(h.statuses(jobId).slice(2).map(x => [x.state, (x.output as Record<string, unknown>).ended]), [['succeeded', 'settled']]); assert.equal(f.methods('turn/start').length, 1); assert.equal(s.thread().archived, true);
    assert.deepEqual(h.replies(thread).map(r => r.content.text), turn === 'has ended' ? ['the result'] : []); await until(() => s.receipts(d.delivery_id).length > 0 && s.receipts(stop!.delivery_id).length > 0, 'the receipts');
    assert.deepEqual(s.receipts(d.delivery_id).map(r => [r.state, r.note]), [turn === 'has ended' ? ['processed', undefined] : ['failed', turn === 'runs' ? 'session_ended' : 'the launch instructions never ran']]); assert.deepEqual(s.receipts(stop!.delivery_id).map(r => r.state), ['processed']);
    assert.ok(s.thread().turns.every(x => x.status !== 'inProgress'));
  });
}
for (const answered of [true, false]) {
  test(`a launcher that dies right behind the first turn/start (${answered ? 'answered' : 'not answered'}) posts the result of that turn before a settle at its next start ends the job`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), { f, h } = s, d = launch(h.clock.now(), s.input), jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id, next = async () => new Map([['codex-app-server', await f.create()]]);
    if (answered) { await h.restart({ backends: await next(), beforeRecordRef: () => { h.daemon.crash(); throw new Error('dead'); } }); await h.push('delivery', d).catch(() => {}); await until(() => f.store.has(`session:vl-${jobId}`) && f.owned(`vl-${jobId}`).initialSent === true, 'the prompt'); }
    else { const answer = f.daemon.holdNextResponse('turn/start'); await h.push('delivery', d); await answer.received; h.daemon.crash(); }
    await settle(20); f.daemon.complete(s.thread().turns[0].id, [final('the result')]); f.daemon.disconnect();
    // The settle comes when the launcher knows that the prompt arrived, and has not read the turn yet.
    const reads = Array.from({ length: answered ? 1 : 2 }, () => f.daemon.holdNextResponse('thread/turns/list')); await h.restart({ backends: await next() });
    for (const read of reads.slice(0, -1)) { await read.received; read.release(); } await reads.at(-1)!.received; await settle(10);
    const stop = message(thread, REQUESTER, 'settle'); stop.message.metadata = { 'launch.control': 'settle' }; await h.push('delivery', stop); await settle(20); reads.at(-1)!.release();
    for (let n = 0; n < 30 && h.statuses(jobId).length < 3; n++) { h.clock.advance(1000); await settle(5); } assert.deepEqual(h.replies(thread).map(r => r.content.text), ['the result']);
    assert.deepEqual(h.statuses(jobId).map(x => x.state), ['accepted', 'running', 'succeeded']); await until(() => s.receipts(d.delivery_id).length > 0 && s.receipts(stop.delivery_id).length > 0, 'the receipts');
    assert.deepEqual([s.receipts(d.delivery_id), s.receipts(stop.delivery_id)].map(r => r.map(x => x.state)), [['processed'], ['processed']]); assert.equal(f.methods('turn/start').length, 1);
  });
}
test('a lost launch prompt goes out once more when Codex refuses the settle that held it back', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const p = await promptLookup(t), { s, f, h } = p; f.daemon.failNext('thread/archive', { code: -32603, message: 'cannot archive' });
  const { d } = await askEnd(s, 'settle', p); await settle(50); p.lookup.release(); await until(() => f.methods('thread/archive').length === 1, 'the settle'); await until(() => s.receipts(d!.delivery_id).length > 0, 'the refusal'); assert.deepEqual(s.receipts(d!.delivery_id).map(r => r.state), ['failed']);
  await s.pass(() => f.methods('turn/start').length === 2, 'the prompt'); f.daemon.complete(s.thread().turns[0].id, [final('the result')]);
  await s.pass(() => h.replies(p.thread).length > 0 && s.receipts(p.d.delivery_id).length > 0, 'the result'); assert.deepEqual(s.receipts(p.d.delivery_id).map(r => r.state), ['processed']);
  const again = await askEnd(s, 'settle', p); await s.pass(() => p.over().length > 0, 'the end'); assert.deepEqual(p.over(), ['succeeded']); assert.equal(f.methods('turn/start').length, 2); await until(() => s.receipts(again.d!.delivery_id).length > 0, 'the receipt');
});

/** Every statement of the ledger fails for `ms`, also those of the backend, from the moment on in which Codex has a request. */
async function ledgerAway(s: Awaited<ReturnType<typeof daemonHarness>>, method: string, ms: number) {
  const proto = DatabaseSync.prototype as unknown as Record<string, (...args: unknown[]) => unknown>, own = { prepare: proto.prepare, exec: proto.exec }, { store } = s.f.ctx, kept = { ...store };
  const hold = s.f.daemon.holdNextResponse(method);
  return hold.received.then(async () => {
    const fail = () => { throw new Error('database or disk is full'); }; proto.prepare = proto.exec = fail; Object.assign(store, { get: fail, set: fail, delete: fail, keys: fail });
    const end = () => { Object.assign(proto, own); Object.assign(store, kept); }; const until = new Promise<void>(resolve => setTimeout(() => { end(); resolve(); }, ms)); hold.release(); await until;
  });
}
for (const method of ['thread/start', 'thread/name/set', 'turn/start']) for (const ms of [60, 1500]) for (const then of ['nothing', 'cancel', 'settle'] as const) {
  test(`the ledger fails for ${ms} ms as Codex answers the ${method} of a launch, then ${then}: the job goes on with that thread, and its agent ends with it`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), { f, h } = s, d = launch(h.clock.now(), s.input), jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id;
    const back = ledgerAway(s, method, ms); await h.push('delivery', d); const away = await back; assert.equal(away, undefined);
    const over = () => h.statuses(jobId).filter(x => ['succeeded', 'failed', 'cancelled'].includes(x.state)); let stop: Awaited<ReturnType<typeof askEnd>> | undefined;
    if (then !== 'nothing') stop = await askEnd(s, then, { jobId, thread });
    else {
      await until(() => { h.clock.advance(500); return s.thread().turns.length > 0 && h.statuses(jobId).some(x => x.state === 'running'); }, 'the turn'); assert.ok(h.clock.now() - h.inspect(l => l.job(jobId)!.createdAt) < 60_000);
      f.daemon.complete(s.thread().turns[0].id, [final('the result')]); await s.pass(() => h.replies(thread).length > 0, 'the result'); await until(() => s.receipts(d.delivery_id).length > 0, 'the receipt');
      assert.deepEqual(s.receipts(d.delivery_id).map(r => r.state), ['processed']); stop = await askEnd(s, 'settle', { jobId, thread });
    }
    for (let n = 0; n < 120 && !(over().length && s.thread().archived); n++) { h.clock.advance(1000); await settle(10); }
    for (let n = 0; n < 5; n++) { h.clock.advance(60_000); await settle(5); }
    assert.deepEqual(over().map(x => [x.state, (x.output as { ended?: string }).ended]), [[stop.state, stop.ended]]); assert.equal(s.thread().archived, true); assert.equal(f.daemon.threads.size, 1);
    assert.ok(s.thread().turns.length < 2); assert.ok(s.thread().turns.every(x => x.status !== 'inProgress'), 'the agent has stopped'); assert.deepEqual(s.receipts(stop.d!.delivery_id).map(r => r.state), ['processed']);
    assert.equal(h.replies(thread).filter(r => r.content.text === 'the result').length, then === 'nothing' ? 1 : 0); assert.equal(f.owned(`vl-${jobId}`).settled, true);
  });
}
for (const nth of [1, 2, 3, 4, 5]) test(`a launch of which the ledger did not take note ${nth} of the backend goes on, or it fails and leaves no agent`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await daemonHarness(t), { f, h } = s, d = launch(h.clock.now(), s.input), jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id, set = f.ctx.store.set; let left = nth;
  f.ctx.store.set = (key, value) => { if (key.startsWith('session:') && --left === 0) throw new Error('injected'); set(key, value); };
  await h.push('delivery', d); await s.pass(() => h.statuses(jobId).length > 1, 'the start'); assert.ok(left <= 0); const goesOn = nth === 3 || nth === 5; // Its thread, and that the prompt has arrived.
  assert.equal(h.statuses(jobId)[1].state, goesOn ? 'running' : 'failed'); assert.equal(f.methods('turn/start').length, goesOn ? 1 : 0); if (!goesOn) { assert.ok(!s.thread() || s.thread().archived); return; }
  f.daemon.complete(s.thread().turns[0].id, [final('the result')]); await s.pass(() => h.replies(thread).length > 0, 'the result'); const more = message(thread, REQUESTER, 'go on'); await h.push('delivery', more);
  await s.pass(() => s.thread().turns.length === 2, 'the next turn'); assert.deepEqual(h.replies(thread).map(r => r.content.text), ['the result']);
});
test('later messages go out although the ledger did not take the note that a lost launch prompt had arrived', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await daemonHarness(t), { f, h } = s, set = f.ctx.store.set; let refused = 0; f.daemon.failNext('turn/start', 'accept-drop');
  f.ctx.store.set = (key, value) => { if (key.startsWith('session:') && JSON.parse(value).initialSent && !refused++) throw new Error('injected'); set(key, value); };
  const { thread } = await launched(h, s.input); await s.pass(() => refused > 0, 'the refused note'); f.daemon.complete(s.thread().turns[0].id, [final('the result')]); await s.pass(() => h.replies(thread).length > 0, 'the result');
  await h.push('delivery', message(thread, REQUESTER, 'go on')); await s.pass(() => s.thread().turns.length === 2, 'the next turn'); assert.equal(f.methods('turn/start').length, 2);
});
test('a launcher that restarts before it found out that Codex never took the launch instructions ends the job and says so', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), h = await launchHarness(t, f); f.daemon.rejectZeroInputResume(true); f.daemon.failNext('turn/start', 'drop');
  assert.equal((await startLaunch(h.job(), h.deps)).ok, true); assert.equal(h.job().state, 'running'); await h.restart();
  assert.equal((await reattachAll(h.deps))[0].outcome, 'lost'); assert.equal(h.job().terminal, 'failed'); assert.deepEqual(h.reports(), ['accepted', 'running', 'failed']);
  assert.equal([...f.daemon.threads.values()][0].archived, true); assert.equal(f.methods('turn/start').length, 1);
});
const NO_POLICY = 'the launch instructions never reached Codex, which no longer has the permissions of this launch (Codex effective sandbox mismatch); launch again if the work is still needed';
for (const restart of [false, true]) {
  test(`a launch whose prompt was lost with Codex ends as failed when Codex comes back without its policy${restart ? ', also when the launcher restarts meanwhile' : ''}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), { f, h } = s; f.daemon.failNext('turn/start', 'drop');
    f.daemon.retainStartPolicy(policy => { setImmediate(() => { policy.sandbox = { type: 'readOnly', networkAccess: false }; }); });
    const look = restart ? f.daemon.holdNextResponse('thread/resume') : undefined;
    const d = launch(h.clock.now(), s.input), jobId = d.message.metadata['vecnet.job_id'] as string; await h.push('delivery', d); await until(() => f.methods('turn/start').length === 1, 'the prompt');
    if (restart) {
      // The launcher asks Codex for the thread by itself. It must not have the answer before it restarts.
      await look!.received; await until(() => h.statuses(jobId).length === 2, 'the running job'); await s.restart(); look!.release();
    }
    await s.pass(() => h.statuses(jobId).some(x => x.state === 'failed'), 'the end'); assert.ok(h.clock.now() < T0 + 600_000);
    const out = h.statuses(jobId).at(-1)!.output as Record<string, unknown>; assert.match(String(out.reason), restart ? /effective_policy/ : /./); if (!restart) assert.deepEqual(out, { error: 'session_exited', reason: NO_POLICY });
    await until(() => s.receipts(d.delivery_id).length > 0, 'the receipt'); assert.deepEqual(s.receipts(d.delivery_id).map(r => r.state), ['failed']);
    for (let n = 0; n < 5; n++) { h.clock.advance(60_000); await settle(5); } assert.equal(h.statuses(jobId).filter(x => x.state === 'failed').length, 1); assert.equal(f.methods('turn/start').length, 1);
  });
}
test('a policy that Codex reports wrong does not end a session that holds a turn', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await daemonHarness(t), { f, h } = s; f.daemon.failNext('turn/start', 'accept-drop'); f.daemon.retainStartPolicy(policy => { setImmediate(() => { policy.sandbox = { type: 'readOnly', networkAccess: false }; }); });
  const d = launch(h.clock.now(), s.input), jobId = d.message.metadata['vecnet.job_id'] as string; await h.push('delivery', d); await until(() => h.statuses(jobId).length === 2, 'the running job');
  for (let n = 0; n < 60; n++) { h.clock.advance(5000); await settle(4); } assert.deepEqual(h.statuses(jobId).map(x => x.state), ['accepted', 'running']); assert.equal(s.thread().archived, false);
});
test('a launch whose prompt was lost with Codex ends before its deadline when Codex stays away', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await daemonHarness(t), { f, h } = s, naming = f.daemon.holdNextResponse('thread/name/set'); f.daemon.failNext('turn/start', 'drop');
  const d = launch(h.clock.now(), s.input), jobId = d.message.metadata['vecnet.job_id'] as string; await h.push('delivery', d);
  await naming.received; for (let n = 0; n < 5000; n++) f.daemon.failNext('initialize', 'drop'); naming.release();
  await until(() => h.statuses(jobId).length === 2, 'the running job'); const later = message(d.message.thread_id, REQUESTER, 'go on'); await h.push('delivery', later);
  h.clock.advance(86_400_000 - 420_000); await settle(30); while (h.clock.now() < T0 + 86_400_000) { h.clock.advance(5000); await settle(4); }
  await until(() => h.statuses(jobId).length === 3, 'the end'); assert.deepEqual(h.statuses(jobId)[2].output, { error: 'outcome_unknown', reason: 'deadline' });
  for (const x of [d, later]) { await until(() => s.receipts(x.delivery_id).length > 0, 'the receipt'); assert.deepEqual(s.receipts(x.delivery_id), [{ delivery_id: x.delivery_id, state: 'failed', note: 'session_ended' }]); }
});
test('a session whose launch instructions Codex never took can be cancelled before that is found out', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), backend = await f.create(); f.daemon.rejectZeroInputResume(true); f.daemon.failNext('turn/start', 'drop');
  const handle = await backend.launch(f.spec(), f.hooks); await handle.interrupt('cancel'); await handle.settle('cancel');
  assert.equal(f.daemon.threads.get(handle.ref.id)!.archived, true); assert.equal(f.methods('turn/start').length, 1);
});
/** startLaunch() whose thread/start got no answer; each look is a pass of the daemon 30 s later. */
async function lostStart(t: TestContext, how: 'drop' | 'accept-drop' | 'ignore') {
  const f = await fixture(t), h = await launchHarness(t, f);
  if (how === 'ignore') {
    t.mock.timers.enable({ apis: ['setTimeout'] }); f.daemon.failNext('thread/start', how); const started = startLaunch(h.job(), h.deps);
    while (!f.methods('thread/start').length) await new Promise(setImmediate); t.mock.timers.tick(15_000); t.mock.timers.reset(); assert.equal((await started).ok, false);
  } else { f.daemon.failNext('thread/start', how); assert.equal((await startLaunch(h.job(), h.deps)).ok, false); }
  return { f, h, async look() { f.clock.advance(30_001); return (await retryPending(h.deps))[0]?.outcome; }, workspace: join(f.workspaceRoot, h.job().jobId) };
}
for (const restart of [false, true]) {
  test(`a thread/start that Codex never got ends the launch once a complete listing 60 s later does not have it${restart ? ', also after a restart' : ''}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const { f, h, look, workspace } = await lostStart(t, 'drop'), foreign = { id: 'foreign', cwd: workspace, threadSource: 'other', status: { type: 'idle' }, archived: false, turns: [] };
    f.daemon.threads.set(foreign.id, foreign); assert.equal(h.job().state, 'launching'); assert.deepEqual(h.reports(), ['accepted']); // Looked for during the first 30 s.
    if (restart) await h.restart(); assert.equal(await look(), 'lost'); assert.equal(h.job().terminal, 'failed'); assert.equal(h.job().reattachPending, true);
    assert.deepEqual(h.reports(), ['accepted', 'failed']); for (let n = 0; n < 12 && h.job().reattachPending; n++) await look(); // The job has ended, and its mark goes after five minutes.
    assert.equal(await look(), undefined); assert.deepEqual(h.reports(), ['accepted', 'failed']); assert.equal(f.methods('thread/start').length, 1); assert.equal(foreign.archived, false);
    f.clock.advance(2); assert.deepEqual((await h.sweep()).workspacesRemoved, [h.job().tag]);
  });
}
for (const [name, listing] of [['fails', undefined], ['has a page that cannot be read', [{ data: [] }, { data: 'not-an-array' }]], ['names a thread of that launch elsewhere', 'elsewhere']] as const) {
  test(`a thread/start without an answer stays open for as long as the listing ${name}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const { f, h, look, workspace } = await lostStart(t, 'drop');
    if (!listing) f.daemon.setMethodUnavailable('thread/list', { code: -32000, message: 'busy' });
    else f.daemon.setThreadListPages(listing === 'elsewhere' ? [{ data: [{ id: 'moved', cwd: f.repo, threadSource: h.owned().threadSource }] }] : listing.map(page => ({ ...page })));
    for (let n = 0; n < 5; n++) assert.equal(await look(), 'unreachable'); assert.deepEqual(h.reports(), ['accepted']); assert.equal((await stat(workspace)).isDirectory(), true);
    f.daemon.setMethodUnavailable('thread/list'); f.daemon.setThreadListPages(undefined); assert.equal(await look(), 'lost'); assert.deepEqual(h.reports(), ['accepted', 'failed']);
  });
}
test('a thread/start without an answer is not given up on the connection that carried it', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const { f, h, look } = await lostStart(t, 'ignore'); for (let n = 0; n < 4; n++) assert.equal(await look(), 'unreachable');
  assert.equal(f.daemon.connections(), 1); f.daemon.disconnect(); await until(() => !f.daemon.peers(), 'the lost connection'); assert.equal(await look(), 'lost'); assert.deepEqual(h.reports(), ['accepted', 'failed']);
});

const ended = (row: IteratorResult<Awaited<ReturnType<typeof take>>[number]>) => { const ev = row.value!.event; return ev.type === 'turn_finished' ? [ev.turnId, ev.outcome, ev.finalText] : ev.type; };
/** The history shows the turn that runs as interrupted, without a time and without a text. */
async function shownInterrupted(t: TestContext, change: (s: Awaited<ReturnType<typeof sleepingStream>>) => void = () => {}) {
  const s = await sleepingStream(t); s.turn.status = 'interrupted'; change(s); let row: unknown; const asleep = s.asleep(), pending = s.turns.next().then(r => { row = ended(r); return r; });
  return { ...s, pending, row: () => row, first: asleep, async pass(ms: number) { const again = s.asleep(); s.f.clock.advance(ms); await Promise.race([again, pending]); await settle(5); } };
}
test('a turn that the history shows as interrupted while it still runs is reported once, when it has ended', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await shownInterrupted(t); await s.first; await s.pass(1000); assert.equal(s.row(), undefined);
  s.turn.status = 'inProgress'; await s.pass(1000); s.f.clock.advance(1000); await settle(10); assert.equal(s.row(), undefined);
  s.f.daemon.complete(s.turn.id, [final('the result')]); assert.deepEqual(ended(await s.pending), [s.turn.id, 'completed', 'the result']);
});
test('a turn that the history shows as interrupted until its failure is stored is reported as failed', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await shownInterrupted(t); await s.first; const again = s.asleep(); s.f.daemon.notify('turn/completed', { threadId: s.handle.ref.id, turn: { id: s.turn.id, status: 'failed' } });
  await again; assert.equal(s.row(), undefined); s.turn.status = 'failed'; s.f.clock.advance(1000); assert.deepEqual(ended(await s.pending), [s.turn.id, 'failed', '']);
});
test('a turn that stays interrupted without a time and a text is reported after 5 s', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await shownInterrupted(t); await s.first; for (let n = 0; n < 4; n++) await s.pass(1000); s.f.clock.advance(999); await settle(10); assert.equal(s.row(), undefined);
  s.f.clock.advance(1); assert.deepEqual(ended(await s.pending), [s.turn.id, 'interrupted', '']);
});
for (const [name, change] of [['has the time of its end', s => { s.turn.completedAt = 1794096000; }], ['has a text', s => { s.turn.items.push(final('half')); }],
  ['is not the newest', s => { s.f.daemon.threads.get(s.handle.ref.id)!.turns.push({ id: 'next', status: 'inProgress', items: [] }); }]] as [string, (s: Awaited<ReturnType<typeof sleepingStream>>) => void][]) {
  test(`an interrupted turn that ${name} is reported at once`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => { const s = await shownInterrupted(t, change); assert.equal(ended(await s.pending)[1], 'interrupted'); assert.deepEqual(s.sleeps, []); });
}
for (const who of ['the launcher', 'another client'] as const) {
  test(`a turn that ${who} interrupts is reported at once`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await sleepingStream(t), asleep = s.asleep(), pending = s.turns.next(); await asleep;
    if (who === 'the launcher') await s.handle.interrupt('requested'); else { s.turn.status = 'interrupted'; s.f.daemon.notify('turn/completed', { threadId: s.handle.ref.id, turn: { id: s.turn.id, status: 'interrupted' } }); }
    assert.deepEqual(ended(await pending), [s.turn.id, 'interrupted', '']); assert.deepEqual(s.sleeps, [10_000]);
  });
}
test('an interrupted turn of a parked session, which hears no announcements, is reported at once', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await sleepingStream(t); s.f.daemon.complete(s.turn.id, [final('one')]); await s.turns.next(); await s.handle.park!();
  s.f.daemon.threads.get(s.handle.ref.id)!.turns.push({ id: 'by-hand', status: 'interrupted', items: [] }); assert.deepEqual(ended(await s.turns.next()), ['by-hand', 'interrupted', '']); assert.deepEqual(s.sleeps, [10_000]); // Ended by the first turn's announcement.
});

for (const restart of [false, true]) {
  test(`an unsure follow-up behind a policy change fails at once by its name as unconfirmed, and nothing goes to the session${restart ? ' (after launcher restart)' : ''}`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), { f, h } = s, job = await launched(h, s.input);
    f.daemon.complete(s.thread().turns[0].id, [final('initial')]);
    await until(() => h.replies(job.thread).length === 1, 'initial reply');
    await until(() => h.inspect(l => l.pendingOutbox(1, Number.MAX_SAFE_INTEGER)).length === 0, 'outbox drained');

    f.daemon.failNext('turn/start', 'drop');
    const unsure = message(job.thread, REQUESTER, 'unsure follow-up');
    await h.push('delivery', unsure);
    await until(() => h.inspect(l => l.inputs(job.jobId, ['sending']).length === 1), 'unsure input persisted');
    const buffered = message(job.thread, REQUESTER, 'waiting behind it'); buffered.message.priority = 'wake_idle';
    await h.push('delivery', buffered);
    await until(() => h.inspect(l => l.inputs(job.jobId, ['buffered']).length === 1), 'buffered input persisted');

    s.thread().effective!.sandbox = { type: 'readOnly', networkAccess: false };
    if (restart) await s.restart();
    const startsBefore = f.methods('turn/start').length;
    for (let n = 0; n < 30 && !s.receipts(unsure.delivery_id).length; n++) { h.clock.advance(1000); await settle(10); }
    assert.ok(h.clock.now() < T0 + 60_000, 'reported at once, not after 10 minutes');
    assert.deepEqual(s.receipts(unsure.delivery_id), [{ delivery_id: unsure.delivery_id, state: 'failed', note: 'unconfirmed' }]);
    const notes = h.replies(job.thread).filter(r => r.idempotency_key.includes('.unconfirmed.'));
    assert.equal(notes.length, 1);
    assert.match(notes[0].content.text, new RegExp(unsure.message.message_id));
    assert.match(notes[0].content.text, /may or may not have reached the agent/);
    assert.match(notes[0].content.text, /Codex effective sandbox mismatch/);
    assert.match(notes[0].content.text, /no longer has the permissions of its job/);
    assert.doesNotMatch(notes[0].content.text, /10 minutes/);

    const sandboxRefused = 'the session no longer has the permissions of its job (Codex effective sandbox mismatch), so nothing is sent to it; settle or cancel the job, and launch again if the work is still needed';
    await until(() => s.receipts(buffered.delivery_id).length > 0, 'buffered refusal');
    assert.deepEqual(s.receipts(buffered.delivery_id), [{ delivery_id: buffered.delivery_id, state: 'failed', note: sandboxRefused }]);

    const later = message(job.thread, REQUESTER, 'sent later');
    await h.push('delivery', later);
    for (let n = 0; n < 30 && !s.receipts(later.delivery_id).length; n++) { h.clock.advance(1000); await settle(10); }
    assert.deepEqual(s.receipts(later.delivery_id), [{ delivery_id: later.delivery_id, state: 'failed', note: sandboxRefused }]);
    assert.equal(f.methods('turn/start').length, startsBefore, 'nothing sent to a session with another policy');
    assert.equal(h.statuses(job.jobId).length, 2, 'job stays open until settled or cancelled');

    const end = await askEnd(s, 'settle', job);
    for (let n = 0; n < 40 && h.statuses(job.jobId).length < 3; n++) { h.clock.advance(1000); await settle(10); }
    assert.deepEqual(h.statuses(job.jobId).slice(2).map(x => x.state), [end.state]);
    for (let n = 0; n < 12 && !s.thread().archived; n++) { h.clock.advance(10_000); await settle(10); }
    assert.equal(s.thread().archived, true);
  });
}

test('takenBy propagates policy refusal, kept session, resume RPC errors, missing workspace, lost connection and close instead of input_unresolved', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks), thread = f.daemon.threads.get(handle.ref.id)!;
  f.daemon.complete(thread.turns[0].id, [final('initial')]);
  f.daemon.failNext('turn/start', 'drop');
  await assert.rejects(handle.send(input(['lost']), 'start'));

  // 1. Policy refusal on thread/resume -> SessionRefused with unconfirmed=true.
  const origEffective = { ...thread.effective! };
  thread.effective!.sandbox = { type: 'readOnly', networkAccess: false };
  await assert.rejects(handle.send(input(['lost']), 'start'), (e: unknown) => e instanceof SessionRefused && e.unconfirmed === true && /Codex effective sandbox mismatch/.test(e.message));
  thread.effective = { ...origEffective };

  // 2. JSON-RPC server error on thread/resume -> CodexRpcError, not input_unresolved.
  f.daemon.failNext('thread/resume', { code: -32600, message: 'thread is locked' });
  await assert.rejects(handle.send(input(['lost']), 'start'), (e: unknown) => e instanceof CodexRpcError && e.code === -32600 && e.message === 'thread is locked');

  // 3. Thread archived / noRollout on thread/resume -> SessionKept, not input_unresolved.
  thread.archived = true;
  await assert.rejects(handle.send(input(['lost']), 'start'), SessionKept);
  thread.archived = false;
  f.daemon.failNext('thread/resume', { code: -32600, message: `no rollout found for thread id ${handle.ref.id}` });
  await assert.rejects(handle.send(input(['lost']), 'start'), SessionKept);

  // 4. Workspace removed (realpath ENOENT inside validateEffective) -> ENOENT, not input_unresolved.
  const ws = handle.ref.extra!.workspace as string;
  await rm(ws, { recursive: true, force: true });
  await assert.rejects(handle.send(input(['lost']), 'start'), (e: unknown) => (e as NodeJS.ErrnoException).code === 'ENOENT');
  await mkdir(ws, { recursive: true });

  // 5. Connection drop during thread/turns/list -> CodexRpcError connection_closed, not input_unresolved.
  f.daemon.failNext('thread/turns/list', 'drop');
  await assert.rejects(handle.send(input(['lost']), 'start'), (e: unknown) => e instanceof CodexRpcError && e.code === -1 && e.message === 'connection_closed');
  assert.equal(f.methods('turn/start').length, 2, 'still never resent');

  // 6. Session closed while takenBy waits on history read -> AbortError, not input_unresolved.
  const hold = f.daemon.holdNextResponse('thread/turns/list');
  const blocked = assert.rejects(handle.send(input(['lost']), 'start'), (e: unknown) => e instanceof Error && e.name === 'AbortError');
  await hold.received;
  try {
    await handle.settle('cancel');
    await blocked;
  } finally { hold.release(); }
});

for (const fault of ['resume RPC error', 'missing workspace'] as const) {
  test(`an unsure follow-up behind a ${fault} does not fail as unconfirmed after 10 minutes, and delivers once recovered`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), { f, h } = s, job = await launched(h, s.input);
    f.daemon.complete(s.thread().turns[0].id, [final('initial')]);
    await until(() => h.replies(job.thread).length === 1, 'initial reply');
    f.daemon.failNext('turn/start', 'drop');
    const d = message(job.thread, REQUESTER, 'wait for recovery');
    await h.push('delivery', d);
    await until(() => h.inspect(l => l.inputs(job.jobId, ['sending']).length === 1), 'sending input');

    const ws = h.inspect(l => l.job(job.jobId)!.workspace)!;
    if (fault === 'resume RPC error') f.daemon.setMethodUnavailable('thread/resume', { code: -32600, message: 'thread is locked' });
    else await rm(ws, { recursive: true, force: true });

    for (let n = 0; n < 30; n++) { h.clock.advance(30_000); await settle(5); }
    assert.deepEqual(s.receipts(d.delivery_id), []);
    assert.equal(h.replies(job.thread).filter(r => r.idempotency_key.includes('.unconfirmed.')).length, 0);

    if (fault === 'resume RPC error') f.daemon.setMethodUnavailable('thread/resume');
    else await mkdir(ws, { recursive: true });
    await s.pass(() => s.thread().turns.length === 2, 'delivered after recovery');
    f.daemon.complete(s.thread().turns[1].id, [final('recovered')]);
    await s.pass(() => s.receipts(d.delivery_id).length > 0, 'receipt');
    assert.deepEqual(s.receipts(d.delivery_id), [{ delivery_id: d.delivery_id, state: 'processed' }]);
  });
}

test('an unsure launch prompt that holds a turn behind a policy change is not skipped after 10 minutes, and settle still ends the job', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await daemonHarness(t), { f, h } = s;
  f.daemon.failNext('turn/start', 'accept-drop');
  f.daemon.retainStartPolicy(policy => { setImmediate(() => { policy.sandbox = { type: 'readOnly', networkAccess: false }; }); });
  const d = launch(h.clock.now(), s.input), jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id;
  await h.push('delivery', d);
  await until(() => h.statuses(jobId).length === 2, 'running job');
  for (let n = 0; n < 30; n++) { h.clock.advance(30_000); await settle(5); }
  assert.equal(h.inspect(l => l.job(jobId)!.turnCursor), null, 'launch prompt not skipped as withoutPrompt');
  assert.equal(h.replies(thread).filter(r => r.idempotency_key.includes('.unconfirmed.')).length, 0);
  const end = await askEnd(s, 'settle', { jobId, thread });
  for (let n = 0; n < 40 && h.statuses(jobId).length < 3; n++) { h.clock.advance(1000); await settle(10); }
  assert.deepEqual(h.statuses(jobId).slice(2).map(x => x.state), [end.state]);
  assert.equal(s.thread().archived, true);
});

test('startInitial verifies effective policy after a disconnect and sends no turn/start on an unverified connection', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), b1 = await f.create();
  f.daemon.failNext('turn/start', 'drop');
  const h1 = await b1.launch(f.spec(), f.hooks);
  const ref = h1.ref, thread = f.daemon.threads.get(ref.id)!;
  f.daemon.disconnect();

  const b2 = await f.create(), re = await b2.reattach(ref, f.hooks);
  if (re.found === 'none') throw new Error('expected reattached handle');
  const handle = re.handle;

  const holdLookup = f.daemon.holdNextResponse('thread/turns/list');
  const ac = new AbortController();
  const iter = handle.turns(undefined, ac.signal)[Symbol.asyncIterator]();
  const nextTurn = iter.next();
  await holdLookup.received;

  // settle() holds ending[id] while awaiting activeTurn() -> thread/turns/list.
  const holdSettle = f.daemon.holdNextResponse('thread/turns/list');
  const settling = assert.rejects(handle.settle('requested'), SettleUnfinished);
  await holdSettle.received;

  // Let takenBy() finish (wholeTurns + probe + recentTurns) so startInitial() waits on ending[id].
  holdLookup.release();
  await until(() => f.methods('thread/turns/list').length >= 3 && f.methods('thread/read').length >= 1, 'takenBy completed');
  await settle(20);

  const startsBefore = f.methods('turn/start').length;
  thread.effective!.sandbox = { type: 'readOnly', networkAccess: false };
  f.daemon.disconnect();
  holdSettle.release();
  await settling;

  await assert.rejects(nextTurn, (e: unknown) => e instanceof SessionRefused && /Codex effective sandbox mismatch/.test(e.message));
  assert.equal(f.methods('turn/start').length, startsBefore, 'no turn/start sent to policy-changed connection');
  assert.equal(thread.turns.length, 0);
  ac.abort();
});

test('an unsure follow-up after skipping the launch prompt reports policy refusal instead of PromptNeverTaken', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  // 1. Direct handle check while initialSent is still false on a zero-turn thread.
  const f0 = await fixture(t), b0 = await f0.create();
  f0.daemon.failNext('turn/start', 'drop');
  const h0 = await b0.launch(f0.spec(), f0.hooks), t0 = f0.daemon.threads.get(h0.ref.id)!;
  f0.daemon.failNext('turn/start', 'drop');
  await assert.rejects(h0.send(input(['after-skip']), 'start'));
  const origEffective = { ...t0.effective! };
  t0.effective!.sandbox = { type: 'readOnly', networkAccess: false };
  await assert.rejects(h0.send(input(['after-skip']), 'start'), (e: unknown) =>
    e instanceof SessionRefused && e.unconfirmed === true && /Codex effective sandbox mismatch/.test(e.message));
  t0.effective = origEffective;
  f0.daemon.failNext('thread/resume', { code: -32600, message: `no rollout found for thread id ${h0.ref.id}` });
  await assert.rejects(h0.send(input(['after-skip']), 'start'), (e: unknown) =>
    e instanceof CodexRpcError && e.code === -32600);

  // 2. End-to-end daemonHarness: skipLaunchPrompt dispatches a follow-up before streamRetry runs turns(withoutPrompt).
  const s = await daemonHarness(t), { f, h } = s;
  // Unreadable from the start: after one good look at the history the launcher would send the lost prompt again, and the follow-up would not wait.
  f.daemon.setMethodUnavailable('thread/turns/list', { code: -32603, message: 'broken' });
  f.daemon.failNext('turn/start', 'drop');
  const first = launch(h.clock.now(), s.input), jobId = first.message.metadata['vecnet.job_id'] as string, thread = first.message.thread_id;
  await h.push('delivery', first);
  await until(() => h.statuses(jobId).length === 2, 'running job');
  await s.restart();

  const d = message(thread, REQUESTER, 'follow-up after skipped launch');
  await h.push('delivery', d);
  await until(() => h.inspect(l => l.inputs(jobId, ['buffered']).length === 1), 'follow-up buffered');

  f.daemon.failNext('turn/start', 'drop');
  for (let n = 0; n < 30 && !h.inspect(l => l.job(jobId)!.turnCursor); n++) { h.clock.advance(30_000); await settle(10); }
  assert.equal(h.inspect(l => l.job(jobId)!.turnCursor), '{"withoutPrompt":true}');
  await until(() => h.inspect(l => l.inputs(jobId, ['sending']).length === 1), 'follow-up entered sending');

  // History recovers, Codex disconnects, and policy changes while initialSent is still false (streamRetry is 30 s away).
  f.daemon.setMethodUnavailable('thread/turns/list');
  f.daemon.disconnect();
  await settle(20);
  s.thread().effective!.sandbox = { type: 'readOnly', networkAccess: false };

  for (let n = 0; n < 15 && !s.receipts(d.delivery_id).length; n++) { h.clock.advance(1000); await settle(10); }
  assert.deepEqual(s.receipts(d.delivery_id), [{ delivery_id: d.delivery_id, state: 'failed', note: 'unconfirmed' }]);
  const notes = h.replies(thread).filter(r => r.idempotency_key.includes('.unconfirmed.') && r.content.text.includes(d.message.message_id));
  assert.equal(notes.length, 1);
  assert.match(notes[0].content.text, /Codex effective sandbox mismatch/);
});

test('takenBy re-verifies the connection on mid-lookup disconnects and concurrent park', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), handle = await (await f.create()).launch(f.spec(), f.hooks);
  const thread = f.daemon.threads.get(handle.ref.id)!;
  f.daemon.complete(thread.turns[0].id, [final('t0')]);
  // Add 5 more completed turns so wholeTurns() needs two pages (limit=5).
  for (let i = 1; i <= 5; i++) thread.turns.push({ id: `turn-${i}`, status: 'completed', items: [final(`t${i}`)] });
  f.daemon.failNext('turn/start', 'drop');
  await assert.rejects(handle.send(input(['mid-lookup']), 'start'));
  const origEffective = { ...thread.effective! };

  // 1. Disconnect between page 1 and page 2, then initialize rejects with a JSON-RPC error -> propagates error, not input_unresolved.
  {
    const hold = f.daemon.holdNextResponse('thread/turns/list');
    const lookup = handle.send(input(['mid-lookup']), 'start');
    await hold.received;
    let entered!: () => void, release!: () => void;
    const atGap = new Promise<void>(r => { entered = r; });
    const gap = readInTurn(() => { entered(); return new Promise<void>(r => { release = r; }); }, new AbortController().signal);
    hold.release();
    await atGap;
    f.daemon.disconnect();
    await until(() => !f.daemon.peers(), 'disconnected before page 2');
    f.daemon.failNext('initialize', { code: -32603, message: 'init refused' });
    release(); await gap;
    await assert.rejects(lookup, (e: unknown) => e instanceof CodexRpcError && e.code === -32603 && e.message === 'init refused');
  }

  // 2. Disconnect between page 1 and page 2, Codex resumes with disallowed policy and page 2 returns a JSON-RPC error -> SessionRefused(unconfirmed).
  {
    const hold = f.daemon.holdNextResponse('thread/turns/list');
    const lookup = handle.send(input(['mid-lookup']), 'start');
    await hold.received;
    let entered!: () => void, release!: () => void;
    const atGap = new Promise<void>(r => { entered = r; });
    const gap = readInTurn(() => { entered(); return new Promise<void>(r => { release = r; }); }, new AbortController().signal);
    hold.release();
    await atGap;
    f.daemon.disconnect();
    await until(() => !f.daemon.peers(), 'disconnected before page 2');
    thread.effective!.sandbox = { type: 'readOnly', networkAccess: false };
    f.daemon.failNext('thread/turns/list', { code: -32603, message: 'not resumed' });
    release(); await gap;
    await assert.rejects(lookup, (e: unknown) => e instanceof SessionRefused && e.unconfirmed === true && /Codex effective sandbox mismatch/.test(e.message));
    thread.effective = { ...origEffective };
  }

  // 3. Concurrent park() during wholeTurns() + policy change before probe() -> probe() still unparks and verifies policy as unconfirmed refusal.
  {
    thread.turns.splice(1); // 1 page is enough for probe()
    const hold = f.daemon.holdNextResponse('thread/turns/list');
    const lookup = handle.send(input(['mid-lookup']), 'start');
    await hold.received;
    await handle.park!();
    thread.effective!.sandbox = { type: 'readOnly', networkAccess: false };
    hold.release();
    await assert.rejects(lookup, (e: unknown) => e instanceof SessionRefused && e.unconfirmed === true && /Codex effective sandbox mismatch/.test(e.message));
    thread.effective = { ...origEffective };
  }
});

for (const how of ['cancel', 'settle'] as const) for (const stopKind of ['crash', 'stop'] as const) {
  test(`codex launch ended by ${how} while turn/start answer is out, then launcher ${stopKind === 'crash' ? 'crashes' : 'stops'}: restarted launcher stops the running turn and archives the thread`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), { f, h } = s;
    const hold = f.daemon.holdNextResponse('turn/start');
    const first = launch(h.clock.now(), s.input), jobId = first.message.metadata['vecnet.job_id'] as string, thread = first.message.thread_id;
    await h.push('delivery', first);
    await hold.received;
    const end = await askEnd(s, how, { jobId, thread });
    await until(() => {
      if (how === 'settle' && !h.statuses(jobId).some(x => x.state === end.state)) h.clock.advance(5000);
      return h.statuses(jobId).some(x => x.state === end.state);
    }, 'the recorded end during turn/start');
    assert.equal(h.inspect(l => l.job(jobId)!.sessionRef), null, 'no session ref yet');
    assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), true, 'marked pending in the same commit as the end');
    assert.equal(s.thread().turns[0].status, 'inProgress', 'turn is running in Codex');
    if (stopKind === 'stop') await h.daemon.stop();
    await s.restart();
    for (let n = 0; n < 20 && !s.thread().archived; n++) { h.clock.advance(10_000); await settle(10); }
    assert.equal(s.thread().turns[0].status, 'interrupted', 'running turn was interrupted after restart');
    assert.equal(s.thread().archived, true, 'thread was archived after restart');
    await until(() => !h.inspect(l => l.job(jobId)!.reattachPending), 'mark cleared once settled');
  });
}

for (const how of ['cancel', 'settle'] as const) {
  test(`codex launch ended by ${how} during thread/name/set, then launcher crashes: restarted launcher archives the thread`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), { f, h } = s;
    const hold = f.daemon.holdNextResponse('thread/name/set');
    const first = launch(h.clock.now(), s.input), jobId = first.message.metadata['vecnet.job_id'] as string, thread = first.message.thread_id;
    await h.push('delivery', first);
    await hold.received;
    const end = await askEnd(s, how, { jobId, thread });
    await until(() => h.statuses(jobId).some(x => x.state === end.state), 'the recorded end during thread/name/set');
    assert.equal(h.inspect(l => l.job(jobId)!.sessionRef), null);
    assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), true);
    await s.restart();
    for (let n = 0; n < 20 && !s.thread().archived; n++) { h.clock.advance(10_000); await settle(10); }
    assert.equal(s.thread().archived, true, 'thread archived after restart');
    await until(() => !h.inspect(l => l.job(jobId)!.reattachPending), 'mark cleared once archived');
  });
}

for (const how of ['cancel', 'settle'] as const) {
  test(`codex launch ended by ${how} during git worktree add aborts git, sends no thread/start or turn/start, and clears pending mark`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), { f, h } = s;
    const execOrig = f.ctx.exec;
    let inGit!: () => void, gitAborted = false;
    const gitEntered = new Promise<void>(r => { inGit = r; });
    f.ctx.exec = async (argv, opts) => {
      if (argv.includes('worktree')) {
        inGit();
        return new Promise((_res, rej) => {
          if (opts.signal?.aborted) { gitAborted = true; rej(new Error('aborted')); return; }
          opts.signal?.addEventListener('abort', () => { gitAborted = true; rej(new Error('aborted')); }, { once: true });
        });
      }
      return execOrig(argv, opts);
    };
    const first = launch(h.clock.now(), s.input), jobId = first.message.metadata['vecnet.job_id'] as string, thread = first.message.thread_id;
    await h.push('delivery', first);
    await gitEntered;
    const end = await askEnd(s, how, { jobId, thread });
    await until(() => h.statuses(jobId).some(x => x.state === end.state), 'ended during git worktree add');
    await until(() => gitAborted, 'git aborted by launch signal');
    await until(() => !h.inspect(l => l.job(jobId)!.reattachPending), 'pending mark cleared once backend confirms no session');
    await settle(40);
    assert.equal(f.methods('thread/start').length, 0, 'no thread/start behind recorded end');
    assert.equal(f.methods('turn/start').length, 0, 'no turn/start behind recorded end');
  });

  test(`codex launch ended by ${how} during thread/start waits for thread/start, sends no turn/start, and archives the empty thread`, { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), { f, h } = s;
    const hold = f.daemon.holdNextResponse('thread/start');
    const first = launch(h.clock.now(), s.input), jobId = first.message.metadata['vecnet.job_id'] as string, thread = first.message.thread_id;
    await h.push('delivery', first);
    await hold.received;
    const end = await askEnd(s, how, { jobId, thread });
    await until(() => h.statuses(jobId).some(x => x.state === end.state), 'ended during thread/start');
    assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), true, 'marked pending while thread/start is still out');
    hold.release();
    await until(() => s.thread().archived === true, 'empty thread archived');
    await until(() => !h.inspect(l => l.job(jobId)!.reattachPending), 'mark cleared after archive');
    assert.equal(f.methods('turn/start').length, 0, 'no turn/start behind recorded end');
    assert.equal(s.thread().turns.length, 0, 'no turn started on thread');
  });
}

test('an accepted job launched by retryPending after a slow backend check also aborts turn/start on cancel during thread/start', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await daemonHarness(t), { f, h } = s;
  let holdCaps = false, inCaps!: () => void;
  const capsEntered = new Promise<void>(r => { inCaps = r; });
  const b1 = await f.create(), origCaps1 = b1.capabilities.bind(b1);
  b1.capabilities = async () => { if (!holdCaps) return origCaps1(); inCaps(); return new Promise(() => {}); };
  await h.restart({ backends: new Map([['codex-app-server', b1]]) });
  holdCaps = true;
  const first = launch(h.clock.now(), s.input), jobId = first.message.metadata['vecnet.job_id'] as string, thread = first.message.thread_id;
  await h.push('delivery', first);
  await capsEntered;
  assert.equal(h.inspect(l => l.job(jobId)!.state), 'accepted');
  // Restart with a slow initial check (>10s) so the accepted job is left to retryPending while the dispatcher is live.
  let releaseCheck!: () => void;
  const checkHeld = new Promise<void>(r => { releaseCheck = r; });
  const b2 = await f.create(), origCaps2 = b2.capabilities.bind(b2);
  let firstCheck = true, checkOut = false, up = false;
  b2.capabilities = async () => { if (firstCheck) { firstCheck = false; checkOut = true; await checkHeld; checkOut = false; } return origCaps2(); };
  t.after(() => releaseCheck());
  const restarting = h.restart({ backends: new Map([['codex-app-server', b2]]) }).finally(() => { up = true; });
  // In small steps: nobody knows when the launcher begins to wait its 10 s for the check.
  await until(() => { h.clock.advance(500); return up; }, 'the launcher, which gives the first check 10 s');
  await restarting;
  assert.deepEqual([checkOut, ...h.inspect(l => [l.job(jobId)!.state, l.job(jobId)!.reattachPending])], [true, 'accepted', true], 'the check is still out, and the job is left to retryPending');
  // Now let the check finish -> retryPending calls startLaunch(job, launchDeps) concurrently with the dispatcher.
  const hold = f.daemon.holdNextResponse('thread/start');
  releaseCheck();
  await hold.received;
  const end = await askEnd(s, 'cancel', { jobId, thread });
  await until(() => h.statuses(jobId).some(x => x.state === end.state), 'cancelled while retryPending launched');
  hold.release();
  await until(() => s.thread().archived === true, 'empty thread archived');
  await until(() => !h.inspect(l => l.job(jobId)!.reattachPending), 'mark cleared');
  assert.equal(f.methods('turn/start').length, 0, 'no turn/start behind recorded cancel');
});

test('settle while turn/start answer is out waits for the launch and posts the finished first turn text', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await daemonHarness(t), { f, h } = s;
  const hold = f.daemon.holdNextResponse('turn/start');
  const first = launch(h.clock.now(), s.input), jobId = first.message.metadata['vecnet.job_id'] as string, thread = first.message.thread_id;
  await h.push('delivery', first);
  await hold.received;
  // Turn finishes right away while turn/start answer is still out.
  f.daemon.complete(s.thread().turns[0].id, [final('first turn finished before settle')]);
  const end = await askEnd(s, 'settle', { jobId, thread });
  await settle(40);
  // Must wait for launch (up to 20s) instead of ending immediately with turns: 0.
  assert.equal(h.statuses(jobId).some(x => x.state === end.state), false, 'settle waits once turn/start went out');
  h.clock.advance(5000); await settle(20);
  assert.equal(h.statuses(jobId).some(x => x.state === end.state), false, 'still waiting at 5s');
  // Simulate turn/start answer lost on disconnect (same ambiguous && initialSending path as 15s timeout).
  f.daemon.disconnect();
  for (let n = 0; n < 20 && !h.statuses(jobId).some(x => x.state === end.state); n++) { h.clock.advance(1000); await settle(20); }
  const terminal = h.statuses(jobId).find(x => x.state === end.state);
  assert.ok(terminal, 'job ended as succeeded');
  assert.equal((terminal.output as Record<string, unknown>).ended, 'settled');
  assert.equal((terminal.output as Record<string, unknown>).turns, 1, 'first turn counted');
  assert.deepEqual(h.replies(thread).map(r => r.content.text), ['first turn finished before settle']);
  await until(() => s.receipts(first.delivery_id).length > 0 && s.receipts(end.d!.delivery_id).length > 0, 'receipts');
  assert.deepEqual(s.receipts(first.delivery_id), [{ delivery_id: first.delivery_id, state: 'processed' }]);
  assert.deepEqual(s.receipts(end.d!.delivery_id), [{ delivery_id: end.d!.delivery_id, state: 'processed' }]);
  assert.equal(s.thread().archived, true);
});

test('settle during turn/start gives up after 20s and marks pending, while a cancel during that wait ends at once', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  // 1. No answer in 20s -> ends at 20s with pending mark.
  {
    const s = await daemonHarness(t), { f, h } = s;
    const hold = f.daemon.holdNextResponse('turn/start');
    const first = launch(h.clock.now(), s.input), jobId = first.message.metadata['vecnet.job_id'] as string, thread = first.message.thread_id;
    await h.push('delivery', first);
    await hold.received;
    await askEnd(s, 'settle', { jobId, thread });
    // The lane stores the end and starts its 20 s in one go. Before that the clock must not move.
    await until(() => h.inspect(l => l.kv(`lane:${jobId}`).get('ending')) !== undefined, 'the settle that waits for the launch');
    h.clock.advance(19_000); await settle(30);
    assert.equal(h.statuses(jobId).some(x => x.state === 'succeeded'), false, 'still waiting before 20s');
    h.clock.advance(1_000);
    await until(() => h.statuses(jobId).some(x => x.state === 'succeeded'), 'settle gave up at 20s');
    assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), true, 'mark set when settle timed out at 20s');
    hold.release();
    await until(() => s.thread().archived === true, 'late handle settled');
    await until(() => !h.inspect(l => l.job(jobId)!.reattachPending), 'mark cleared');
  }
  // 2. Cancel arrives while settle is waiting -> ends at once without waiting 20s.
  {
    const s = await daemonHarness(t), { f, h } = s;
    const hold = f.daemon.holdNextResponse('turn/start');
    const first = launch(h.clock.now(), s.input), jobId = first.message.metadata['vecnet.job_id'] as string, thread = first.message.thread_id;
    await h.push('delivery', first);
    await hold.received;
    await askEnd(s, 'settle', { jobId, thread });
    await settle(30);
    assert.equal(h.statuses(jobId).length, 1, 'settle is waiting');
    await askEnd(s, 'cancel', { jobId, thread });
    await until(() => h.statuses(jobId).some(x => x.state === 'cancelled'), 'cancel ended immediately without clock advance');
    assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), true);
    hold.release();
    await until(() => s.thread().archived === true, 'late handle archived');
  }
});

test('settle 300ms after a 60ms ledger outage at turn/start still posts the finished first turn text', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await daemonHarness(t), { f, h } = s;
  const hold = f.daemon.holdNextResponse('turn/start');
  const first = launch(h.clock.now(), s.input), jobId = first.message.metadata['vecnet.job_id'] as string, thread = first.message.thread_id;
  await h.push('delivery', first);
  await hold.received;
  // Simulate a 60ms full ledger outage while turn/start answers at 40ms: initialDone save and recordRunning both fail,
  // startJob rejects, and startAgain schedules recovery for +1s.
  const origPrepare = DatabaseSync.prototype.prepare, origExec = DatabaseSync.prototype.exec;
  let ledgerDown = true;
  DatabaseSync.prototype.prepare = function (sql: string) { if (ledgerDown) throw Object.assign(new Error('ledger down'), { errcode: 5 }); return origPrepare.call(this, sql); };
  DatabaseSync.prototype.exec = function (sql: string) { if (ledgerDown && !/^(?:ROLLBACK|RELEASE)/.test(sql)) throw Object.assign(new Error('ledger down'), { errcode: 5 }); return origExec.call(this, sql); };
  t.after(() => { DatabaseSync.prototype.prepare = origPrepare; DatabaseSync.prototype.exec = origExec; });
  hold.release();
  await until(() => h.log.entries.some(e => e.msg === 'launch failed'), 'startJob caught recordRunning failure');
  await settle(20);
  // Ledger recovers at 60ms and the first turn finishes.
  ledgerDown = false;
  DatabaseSync.prototype.prepare = origPrepare; DatabaseSync.prototype.exec = origExec;
  f.daemon.complete(s.thread().turns[0].id, [final('text after ledger outage')]);
  h.clock.advance(300);
  const end = await askEnd(s, 'settle', { jobId, thread });
  // Advance past startAgain's 1s retry and the 1s unread check.
  for (let n = 0; n < 20 && !h.statuses(jobId).some(x => x.state === end.state); n++) { h.clock.advance(1000); await settle(25); }
  const terminal = h.statuses(jobId).find(x => x.state === end.state);
  assert.ok(terminal, 'job ended as succeeded');
  assert.equal((terminal.output as Record<string, unknown>).turns, 1, 'first turn counted');
  assert.deepEqual(h.replies(thread).map(r => r.content.text), ['text after ledger outage']);
  await until(() => s.receipts(first.delivery_id).length > 0 && s.receipts(end.d!.delivery_id).length > 0, 'receipts');
  assert.deepEqual(s.receipts(first.delivery_id), [{ delivery_id: first.delivery_id, state: 'processed' }]);
  assert.deepEqual(s.receipts(end.d!.delivery_id), [{ delivery_id: end.d!.delivery_id, state: 'processed' }]);
  assert.equal(s.thread().archived, true);
});

test('subscribe clears subscribedTo when setting verified false so a failed policy check never lets a later prompt bypass verification', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const f = await fixture(t), b = await f.create();
  f.daemon.failNext('turn/start', 'drop');
  const h = await b.launch(f.spec(), f.hooks);
  const thread = f.daemon.threads.get(h.ref.id)!;
  f.daemon.disconnect(); await settle(20);
  // Verifies and sets subscribedTo = r1.
  await h.activity();
  // On the same connection r1, thread/archive returns noRollout -> settle calls subscribe(r1) -> validateEffective fails with readOnly.
  f.daemon.failNext('thread/archive', { code: -32600, message: `no rollout found for thread id ${h.ref.id}` });
  thread.effective!.sandbox = { type: 'readOnly', networkAccess: false };
  await assert.rejects(h.settle('requested'));
  const startsBefore = f.methods('turn/start').length;
  await assert.rejects(h.send(input(['after-no-rollout']), 'start'), (e: unknown) =>
    e instanceof SessionRefused && /Codex effective sandbox mismatch/.test(e.message));
  assert.equal(f.methods('turn/start').length, startsBefore, 'no turn/start sent after failed policy check');
});

test('codex zero-turn launch cancelled during thread/name/set + crash archives thread and unlocks workspace when Codex rejects zero-input resume', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await daemonHarness(t), { f, h } = s;
  f.daemon.rejectZeroInputResume(true);
  const hold = f.daemon.holdNextResponse('thread/name/set');
  const first = launch(h.clock.now(), s.input), jobId = first.message.metadata['vecnet.job_id'] as string, thread = first.message.thread_id;
  await h.push('delivery', first);
  await hold.received;
  await askEnd(s, 'cancel', { jobId, thread });
  await until(() => h.statuses(jobId).some(x => x.state === 'cancelled'), 'cancelled during thread/name/set');
  const th = s.thread();
  assert.equal(th.turns.length, 0);
  await s.restart();
  for (let n = 0; n < 15 && h.inspect(l => l.job(jobId)!.reattachPending); n++) { h.clock.advance(60_000); await settle(25); }
  const jobAfter = h.inspect(l => l.job(jobId)!);
  assert.equal(th.archived, true, '0-turn thread archived via settleOwned fallback');
  assert.equal(jobAfter.reattachPending, false, 'pending mark cleared');
  const cleanup = await (await f.create()).cleanupWorkspace!(jobAfter.sessionRef ?? { backend: 'codex-app-server', host: 'test', id: '', extra: { tag: `vl-${jobId}` } });
  assert.equal(cleanup.removed, true, `workspace cleanup must succeed: ${JSON.stringify(cleanup)}`);
});

test('codex zero-turn launch cancelled during thread/start clears pending mark when Codex forgets thread before archive', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await daemonHarness(t), { f, h } = s;
  f.daemon.rejectZeroInputResume(true);
  const hold = f.daemon.holdNextResponse('thread/start');
  const first = launch(h.clock.now(), s.input), jobId = first.message.metadata['vecnet.job_id'] as string, thread = first.message.thread_id;
  await h.push('delivery', first);
  await hold.received;
  await askEnd(s, 'cancel', { jobId, thread });
  await until(() => h.statuses(jobId).some(x => x.state === 'cancelled'), 'cancelled during thread/start');
  const th = s.thread();
  f.daemon.failNext('thread/archive', { code: -32600, message: `no rollout found for thread id ${th.id}` });
  hold.release();
  for (let n = 0; n < 10 && h.inspect(l => l.job(jobId)!.reattachPending); n++) { h.clock.advance(30_000); await settle(25); }
  assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), false, 'forgotten 0-turn thread treated as settled');
});

test('codex ended job with effective_policy refusal settles owned thread, keeping careful interrupt path for initialSending and SessionKept first for initialSent', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  // 1. 0-turn ended job whose thread/resume returns an effective_policy mismatch settles via settleOwned directly.
  {
    const s = await daemonHarness(t), { f, h } = s;
    const hold = f.daemon.holdNextResponse('thread/name/set');
    const first = launch(h.clock.now(), s.input), jobId = first.message.metadata['vecnet.job_id'] as string, thread = first.message.thread_id;
    await h.push('delivery', first);
    await hold.received;
    await askEnd(s, 'cancel', { jobId, thread });
    await until(() => h.statuses(jobId).some(x => x.state === 'cancelled'), 'cancelled');
    const th = s.thread();
    th.effective!.sandbox = { type: 'readOnly', networkAccess: false };
    await s.restart();
    for (let n = 0; n < 10 && h.inspect(l => l.job(jobId)!.reattachPending); n++) { h.clock.advance(30_000); await settle(25); }
    assert.equal(th.archived, true, '0-turn thread with policy mismatch archived via settleOwned');
    assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), false);
  }
  // 2. initialSending ended job with effective_policy mismatch still interrupts the running turn before archiving.
  {
    const s = await daemonHarness(t), { f, h } = s;
    const hold = f.daemon.holdNextResponse('turn/start');
    const first = launch(h.clock.now(), s.input), jobId = first.message.metadata['vecnet.job_id'] as string, thread = first.message.thread_id;
    await h.push('delivery', first);
    await hold.received;
    await askEnd(s, 'cancel', { jobId, thread });
    await until(() => h.statuses(jobId).some(x => x.state === 'cancelled'), 'cancelled');
    const th = s.thread();
    assert.equal(th.turns[0].status, 'inProgress');
    th.effective!.sandbox = { type: 'readOnly', networkAccess: false };
    await s.restart();
    for (let n = 0; n < 10 && h.inspect(l => l.job(jobId)!.reattachPending); n++) { h.clock.advance(30_000); await settle(25); }
    assert.equal(th.turns[0].status, 'interrupted', 'initialSending keeps careful path: running turn interrupted');
    assert.equal(th.archived, true, 'thread archived after interrupt');
    assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), false);
  }
  // 3. initialSent ended job whose thread was archived externally hits SessionKept before settleOwned and clears pending without archiving.
  {
    const s = await daemonHarness(t), { f, h } = s;
    const { jobId } = await launched(h, s.input);
    const th = s.thread();
    f.daemon.complete(th.turns[0].id, [final('done')]);
    await until(() => h.inspect(l => l.job(jobId)!.turns === 1), 'turn 1');
    h.daemon.crash();
    th.archived = true;
    h.inspect(l => {
      l.updateJob(jobId, { state: 'ended', terminal: 'cancelled', endedAt: h.clock.now(), reattachPending: true });
      l.kv('reattach').set(jobId, JSON.stringify({ since: h.clock.now(), nextAt: h.clock.now(), noted: false }));
    });
    const archivesBefore = f.methods('thread/archive').length;
    await s.restart();
    for (let n = 0; n < 5 && h.inspect(l => l.job(jobId)!.reattachPending); n++) { h.clock.advance(30_000); await settle(25); }
    assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), false, 'SessionKept clears pending');
    assert.equal(f.methods('thread/archive').length, archivesBefore, 'SessionKept prevented settleOwned archive call');
  }
});

test('cancel overtaking a failed recordEnd during codex launch keeps launching flag and marks reattachPending', { ...timeout, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
  const s = await daemonHarness(t), { f, h } = s;
  const hold = f.daemon.holdNextResponse('thread/name/set');
  const first = launch(h.clock.now(), s.input), jobId = first.message.metadata['vecnet.job_id'] as string, thread = first.message.thread_id;
  await h.push('delivery', first);
  await hold.received;
  const heal = failWrites(h, 'INSERT ON outbox', `NEW.kind = 'send' AND NEW.tag = '${jobId}'`);
  await askEnd(s, 'settle', { jobId, thread });
  await until(() => h.inspect(l => l.job(jobId)!.state === 'settling'), 'moved to settling');
  await settle(30);
  heal();
  await askEnd(s, 'cancel', { jobId, thread });
  await until(() => h.statuses(jobId).some(x => x.state === 'cancelled'), 'cancelled');
  const after = h.inspect(l => l.job(jobId)!);
  assert.equal(after.reattachPending, true, 'reattachPending kept while launch is still in flight');
  hold.release();
  await until(() => s.thread().archived === true && !h.inspect(l => l.job(jobId)!.reattachPending), 'late handle archived and mark cleared');
});
for (const how of ['settle', 'idle clock', 'cancel'] as const) for (const restart of [false, true]) {
  test(`Codex: the first turn ends before launch() returns${restart ? ' and the launcher dies there' : ''}, then ${how} ends the job`, { timeout: 20_000, skip: process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts' }, async t => {
    const s = await daemonHarness(t), turnEnds = async (handle: SessionHandle) => { s.f.daemon.complete(s.thread().turns[0].id, [final('first result')]); await until(() => handle.state().kind === 'idle', 'the end of the turn'); };
    assertFirstTurnKept(await endBehindFirstTurn(s.h, 'codex-app-server', { make: async () => { s.f.daemon.disconnect(); return s.f.create(); }, input: s.input, turnEnds, how, restart }), how, 'first result');
  });
}
