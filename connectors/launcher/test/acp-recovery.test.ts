import test from 'node:test';
import type { TestContext } from 'node:test';
import assert from 'node:assert/strict';
import childProcess from 'node:child_process';
import { syncBuiltinESMExports } from 'node:module';
import { mkdir, readFile, stat, realpath } from 'node:fs/promises';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import plugin from '../src/backends/acp/index.ts';
import type { PluginContext, SessionHandle, SessionHooks, TurnEvent } from '../src/backend.ts';
import { openLedger } from '../src/ledger.ts';
import { createOutbox } from '../src/outbox.ts';
import { createJobReporter } from '../src/jobs.ts';
import { parseConfig } from '../src/config.ts';
import { startLaunch, recoverFailedLaunch } from '../src/launch.ts';
import type { LaunchDeps } from '../src/launch.ts';
import { createLane } from '../src/session.ts';
import { createUploadGate } from '../src/uploads.ts';
import { fakeClock, memoryLog } from '../../hub-client/testing/fixtures.ts';
import type { SendRequest, ReceiptBody } from '../../hub-client/src/wire.ts';
import { threadDelivery } from './fixtures.ts';
import { until } from './daemon-harness.ts';
import { acpTestDir } from './fixtures/acp-test-root.ts';

const hooks: SessionHooks = { onEvent() {}, async onPermissionRequest(r) { return { optionId: r.defaultOnExpiry, decidedBy: 'expired' }; },
  async onQuestion() { return { answers: {}, answeredBy: 'timeout' }; } };
async function fixture(t: TestContext, scenario: string, allocationFailure = false) {
  let handle: SessionHandle | undefined, closeResources: () => unknown | Promise<unknown> = () => {};
  const dir = await acpTestDir(t, 'acp-fix1-recovery-', () => closeResources());
  const clock = fakeClock(Date.parse('2026-11-08T00:00:00Z')), log = memoryLog(), ledger = openLedger(':memory:', clock);
  closeResources = async () => { try { if (handle) await handle.settle('cancel'); } finally { ledger.close(); } };
  const outbox = createOutbox({ ledger, clock, log, hub: { async send() { throw new Error('no hub'); }, async receipt() {} } });
  const jobs = createJobReporter({ ledger, outbox });
  const cfg = parseConfig({ host: 'test-host', hub: { url: 'http://127.0.0.1:9', credential_file: '/synthetic' }, state_dir: dir, backends: [], projects: {} });
  const jobId = 'job_00000000000000000000000000';
  ledger.createJob({ jobId, threadId: 'thr_test', launchMessageId: 'msg_launch', requester: 'peer_parent', policyKey: 'default', backend: 'acp',
    preset: 'fake', permissionMode: 'ask', project: 'repo', title: 'Recovery', instructions: 'synthetic',
    input: { backend: 'acp', project: 'repo', preset: 'fake', permission_mode: 'ask' }, tag: `vl-${jobId}`, state: 'accepted',
    sessionRef: null, sessionKind: null, turnCursor: null, branch: null, workspace: null, lastActivityAt: clock.now(), parkedAt: null, deadlineAt: clock.now() + 1000000, createdAt: clock.now() });
  jobs.report(jobId, 'accepted');
  const wirePath = join(dir, 'wire.jsonl'), repo = join(dir, 'repo'); await mkdir(repo);
  const ctx: PluginContext = { host: 'test-host', now: () => new Date(clock.now()), log, store: ledger.kv('plugin:acp'), redact: s => s,
    sleep: (ms, signal) => new Promise((resolve, reject) => {
      const timer = setTimeout(done, ms); function done() { signal?.removeEventListener('abort', abort); resolve(); }
      function abort() { clearTimeout(timer); signal?.removeEventListener('abort', abort); reject(new Error('aborted')); }
      signal?.addEventListener('abort', abort, { once: true }); if (signal?.aborted) abort();
    }),
    // Allocation is not the seam under test: emulate only Git's host-side port,
    // with a physical cwd. Launcher recovery, plugin, process and ledger are real.
    exec: async argv => {
      if (allocationFailure) return { code: 1, stdout: '', stderr: '' };
      if (argv.includes('worktree')) await mkdir(argv.at(-2)!, { recursive: true });
      return { code: 0, stdout: 'a'.repeat(40), stderr: '' };
    }, checkRoute: async () => { throw new Error('no routes'); }, readSecretFile: async () => { throw new Error('no auth'); } };
  const config = { workspace_root: join(dir, 'workspaces'), request_timeout_ms: 10000, presets: { fake: { provider: 'fixture', mode_id: 'ask', argv: [process.execPath,
    fileURLToPath(new URL('./fixtures/fake-acp-agent.mjs', import.meta.url)), scenario, wirePath] } } };
  const backend = await plugin.create(config, ctx);
  const deps: LaunchDeps = { ledger, jobs, backends: new Map([['acp', backend]]), hooks: () => hooks, clock, log, host: 'test-host', cfg, resumes: () => false,
    projects: () => ({ alias: 'repo', repoRoot: repo, baseRef: 'master' }) };
  const job = () => ledger.job(jobId)!;
  const calls = async (): Promise<Array<Record<string, any>>> => { try { return (await readFile(wirePath, 'utf8')).trim().split('\n').filter(Boolean).map(s => JSON.parse(s)); } catch { return []; } };
  const rows = () => ledger.pendingOutbox(1000, clock.now());
  // Drive only the launch lookup backoff after real I/O has progressed. No
  // global watchdog or other slot/job is used by these synthetic fixtures.
  async function launch() {
    let done = false; const pending = startLaunch(job(), deps);
    void pending.finally(() => { done = true; }).catch(() => {});
    while (!done) { await new Promise(resolve => setTimeout(resolve, 5)); clock.advance(30000); }
    const result = await pending; if (result.ok) handle = result.handle; return result;
  }
  return { dir, repo, ledger, clock, log, jobs, outbox, ctx, config, backend, deps, job, calls, rows, launch };
}

for (const scenario of ['v2', 'auth', 'no-mode', 'allocation-failure']) test(`I1 real startLaunch releases capacity after known failure: ${scenario}`, async t => {
  const f = await fixture(t, scenario, scenario === 'allocation-failure');
  assert.deepEqual(await f.launch(), { ok: false, error: 'backend_error' });
  assert.equal(f.job().terminal, 'failed', 'confirmed launch failure must terminate rather than remain unreachable');
  assert.equal(f.job().reattachPending, false); assert.deepEqual(f.ledger.counts().open, 0);
  const owned = JSON.parse(f.ctx.store.get(`session:${f.job().tag}`)!);
  assert.equal(owned.phase, 'lost');
  if (scenario !== 'allocation-failure') assert.ok((await stat(owned.workspace.path)).isDirectory());
  assert.equal(await f.backend.findByTag(f.job().tag), null);
  if (owned.id) assert.equal((await f.backend.reattach({ backend: 'acp', host: 'test-host', id: owned.id, extra: { tag: owned.tag } }, hooks)).found, 'none');
  // Recreate the same launch spec, not a different input fingerprint.
  const { buildLaunchSpec } = await import('../src/prompt.ts');
  await assert.rejects(f.backend.launch(buildLaunchSpec(f.job(), f.deps.projects(f.job()), await f.backend.capabilities(), Object.fromEntries(Object.entries(process.env).filter((e): e is [string,string] => e[1] !== undefined))), hooks), /outcome_unknown/);
  const count = (await f.calls()).filter(c => c.method === 'initialize').length;
  assert.equal(count, scenario === 'allocation-failure' ? 0 : 1);
  assert.equal(f.ctx.store.get(`session:${f.job().tag}`) !== undefined, true, 'backend intent fence retained');
});

test('I1 real recovery preserves uncertain previous-owner outcomes without spawning', async t => {
  const f = await fixture(t, 'hold'); const started = await f.launch(); assert.ok(started.ok);
  const restarted = await plugin.create(f.config, f.ctx);
  f.ledger.kv('launch-failure').set(f.job().jobId, JSON.stringify({ reason: 'uncertain owner' }));
  assert.equal(await recoverFailedLaunch(f.job(), restarted, { ...f.deps, backends: new Map([['acp', restarted]]) }, false), 'unreachable');
  assert.equal(f.job().terminal, null); assert.equal(f.ledger.counts().open, 1);
  assert.equal((await f.calls()).filter(c => c.method === 'session/new').length, 1);
});

test('I2 real lane drains delayed authoritative process exit after lost state, fails pending inputs and releases capacity', async t => {
  const originalSpawn = childProcess.spawn;
  let releaseClose: (() => void) | undefined, closeHeld = false;
  const mocked = t.mock.method(childProcess, 'spawn', (...args: Parameters<typeof childProcess.spawn>) => {
    const child = originalSpawn(...args);
    // taskkill is an implementation detail on Windows, not the ACP process
    // whose authoritative close this test intentionally delays.
    if (args[0] !== process.execPath) return child;
    const emit = child.emit;
    child.emit = function (name: string | symbol, ...values: any[]): boolean {
      if (name === 'close') { closeHeld = true; releaseClose = () => { Reflect.apply(emit, child, [name, ...values]); }; return true; }
      return Reflect.apply(emit, child, [name, ...values]);
    };
    return child;
  });
  syncBuiltinESMExports();
  t.after(() => { releaseClose?.(); mocked.mock.restore(); syncBuiltinESMExports(); });
  const f = await fixture(t, 'bad-stdout'); const started = await f.launch(); assert.ok(started.ok);
  const handle = started.handle, observed: TurnEvent[] = [];
  const wrapped: SessionHandle = { ref: handle.ref, state: () => handle.state(), send: (i,m) => handle.send(i,m), interrupt: r => handle.interrupt(r),
    activity: () => handle.activity(), settle: m => handle.settle(m),
    async *turns(after, signal) { for await (const item of handle.turns(after, signal)) { observed.push(item.event); yield item; } } };
  const pending = threadDelivery(f.job().threadId, 'peer_parent', 'pending input', 'hold');
  f.ledger.addInput({ deliveryId: pending.delivery_id, jobId: f.job().jobId, messageId: pending.message.message_id, sender: 'peer_parent', text: 'pending input', priority: 'hold', createdAt: f.clock.now() });
  const lane = createLane(f.job(), { ledger: f.ledger, outbox: f.outbox, jobs: f.jobs, clock: f.clock, log: f.log, self: 'peer_launcher', caps: await f.backend.capabilities(),
    dir: { name: id => id, isOperator: id => id === 'peer_operator', operatorPeerId: () => 'peer_operator' },
    hub: { async fetchBlob() { throw new Error('no blobs'); }, async putBlob() { throw new Error('no blobs'); } }, uploads: createUploadGate(), async deliver() { return { pushed: false }; }, onActivity() {}, onEnded() {} });
  t.after(async () => { releaseClose?.(); await lane.stop(); });
  lane.attach(wrapped);
  await until(() => observed.some(e => e.type === 'state' && e.state.kind === 'ended') && closeHeld, 'lost state consumed before held close');
  await new Promise(resolve => setTimeout(resolve, 30));
  assert.equal(f.job().terminal, null, 'lost state alone must not fabricate process exit');
  releaseClose!(); releaseClose = undefined;
  await until(() => observed.some(e => e.type === 'process_exited'), 'authoritative process exit delivered');
  assert.equal(observed.filter(e => e.type === 'process_exited').length, 1, 'iterator must deliver one authoritative exit after the earlier lost state');
  await until(() => f.job().terminal === 'failed', 'terminal lane failure');
  assert.equal(f.ledger.counts().open, 0); assert.equal(f.ledger.inputs(f.job().jobId, ['failed']).length, 1);
  const receipt = f.rows().filter(r => r.kind === 'receipt').map(r => r.payload as ReceiptBody).find(r => r.delivery_id === pending.delivery_id);
  assert.deepEqual(receipt, { delivery_id: pending.delivery_id, state: 'failed', note: 'session_ended' });
  assert.equal(observed.some(e => e.type === 'turn_finished'), false);
  const status = f.rows().map(r => r.payload as SendRequest).find(r => r.job_status?.state === 'failed');
  assert.equal((status?.job_status?.output as Record<string, unknown> | undefined)?.error, 'session_exited');
});


test('fix2 real launcher recovery fixture launches through a persistent cache symlink with canonical paths', async t => {
  const f = await fixture(t, 'normal');
  assert.equal(f.dir, await realpath(f.dir), 'recovery fixture must supply canonical cwd/workspace paths');
  const result = await f.launch(); assert.ok(result.ok);
  assert.equal(result.handle.ref.extra?.workspace, await realpath(String(result.handle.ref.extra?.workspace)));
});

test('real EMFILE during ACP spawn confirms no process started, fails cleanly, and keeps sweep and cleanup working', { skip: process.platform === 'win32' && 'POSIX ulimit -n', timeout: 25_000 }, async t => {
  const dir = await acpTestDir(t, 'acp-emfile-');
  const script = `
    import { openSync, closeSync, existsSync } from 'node:fs';
    import { mkdir } from 'node:fs/promises';
    import { join } from 'node:path';
    import plugin from ${JSON.stringify(new URL('../src/backends/acp/index.ts', import.meta.url).href)};
    import { openLedger } from ${JSON.stringify(new URL('../src/ledger.ts', import.meta.url).href)};
    import { createOutbox } from ${JSON.stringify(new URL('../src/outbox.ts', import.meta.url).href)};
    import { createJobReporter } from ${JSON.stringify(new URL('../src/jobs.ts', import.meta.url).href)};
    import { parseConfig } from ${JSON.stringify(new URL('../src/config.ts', import.meta.url).href)};
    import { startLaunch } from ${JSON.stringify(new URL('../src/launch.ts', import.meta.url).href)};
    import { buildLaunchSpec } from ${JSON.stringify(new URL('../src/prompt.ts', import.meta.url).href)};
    import { fakeClock, memoryLog } from ${JSON.stringify(new URL('../../hub-client/testing/fixtures.ts', import.meta.url).href)};
    try {
    const dir = process.argv[1];
    const uncaught = [];
    process.on('uncaughtException', e => uncaught.push(String(e)));
    process.on('unhandledRejection', e => uncaught.push(String(e)));
    const clock = fakeClock(Date.parse('2026-11-08T00:00:00Z')), log = memoryLog(), ledger = openLedger(':memory:', clock);
    const outbox = createOutbox({ ledger, clock, log, hub: { async send() { throw new Error('no hub'); }, async receipt() {} } });
    const jobs = createJobReporter({ ledger, outbox });
    const cfg = parseConfig({ host: 'test-host', hub: { url: 'http://127.0.0.1:9', credential_file: '/synthetic' }, state_dir: dir, backends: [], projects: {} });
    const jobId = 'job_00000000000000000000000001';
    ledger.createJob({ jobId, threadId: 'thr_test', launchMessageId: 'msg_launch', requester: 'peer_parent', policyKey: 'default', backend: 'acp',
      preset: 'fake', permissionMode: 'ask', project: 'repo', title: 'EMFILE', instructions: 'synthetic',
      input: { backend: 'acp', project: 'repo', preset: 'fake', permission_mode: 'ask', workspace_mode: 'temp' }, tag: 'vl-' + jobId, state: 'accepted',
      sessionRef: null, sessionKind: null, turnCursor: null, branch: null, workspace: null, lastActivityAt: clock.now(), parkedAt: null, deadlineAt: clock.now() + 1000000, createdAt: clock.now() });
    jobs.report(jobId, 'accepted');
    const repo = join(dir, 'repo'); await mkdir(repo, { recursive: true });
    const fds = [];
    const release = () => { while (fds.length) closeSync(fds.pop()); };
    const ctx = {
      host: 'test-host', now: () => new Date(clock.now()), log, store: ledger.kv('plugin:acp'), redact: s => s,
      sleep: (ms, signal) => clock.sleep(ms, signal),
      exec: async () => ({ code: 0, stdout: '', stderr: '' }),
      checkRoute: async () => { throw new Error('no routes'); }, readSecretFile: async () => { throw new Error('no auth'); },
    };
    const config = { workspace_root: join(dir, 'workspaces'), request_timeout_ms: 5000, presets: { fake: { provider: 'fixture', mode_id: 'ask', argv: [process.execPath, '-e', '0'] } } };
    const backend = await plugin.create(config, ctx);
    // Exhaust FDs right after temp workspace allocation saves its metadata.
    const origSet = ctx.store.set.bind(ctx.store);
    let armed = true;
    ctx.store.set = (k, v) => {
      origSet(k, v);
      if (armed && k === 'session:vl-' + jobId && JSON.parse(v).workspace) {
        armed = false;
        try { while (true) fds.push(openSync('/dev/null', 'r')); } catch {}
      }
    };
    const hooks = { onEvent() {}, async onPermissionRequest(r) { return { optionId: r.defaultOnExpiry, decidedBy: 'expired' }; }, async onQuestion() { return { answers: {}, answeredBy: 'timeout' }; } };
    const deps = { ledger, jobs, backends: new Map([['acp', backend]]), hooks: () => hooks, clock, log, host: 'test-host', cfg, resumes: () => false,
      projects: () => ({ alias: 'repo', repoRoot: repo, baseRef: 'master', scratch: true }) };
    const launchPromise = startLaunch(ledger.job(jobId), deps);
    // Release FDs once launch settles (or after a short tick so spawn already saw EMFILE).
    await new Promise(r => setTimeout(r, 30));
    release();
    let done = false;
    launchPromise.finally(() => { done = true; }).catch(() => {});
    while (!done) { await new Promise(r => setTimeout(r, 5)); clock.advance(30000); }
    const result = await launchPromise;
    const job = ledger.job(jobId);
    const owned = JSON.parse(ctx.store.get('session:vl-' + jobId));
    const found = await backend.findByTag('vl-' + jobId);
    const list = await backend.listOwned();
    const cleanup = await backend.cleanupWorkspace({ backend: 'acp', host: 'test-host', id: '', extra: { tag: 'vl-' + jobId } });
    const spec = buildLaunchSpec(job, deps.projects(job), await backend.capabilities(), Object.fromEntries(Object.entries(process.env).filter((e) => e[1] !== undefined)));
    let secondErr = null;
    try { await backend.launch(spec, hooks); } catch (e) { secondErr = e.message; }
    const open = ledger.counts().open;
    const status = ledger.pendingOutbox(100, clock.now()).map(r => r.payload).find(p => p.job_status?.state === 'failed');
    await new Promise(r => setTimeout(r, 50));
    ledger.close();
    process.stdout.write(JSON.stringify({
      result, terminal: job.terminal, reattachPending: job.reattachPending, open,
      reason: status?.job_status?.output?.reason, phase: owned.phase, noProcessConfirmed: owned.noProcessConfirmed,
      wsExistsAfterCleanup: existsSync(owned.workspace.path), found, list, cleanup, secondErr, uncaught,
    }));
    } catch (e) { console.error(e); process.exit(1); }
  `;
  const res = childProcess.spawnSync('bash', ['-c', 'ulimit -n 64 && exec "$@"', '_',
    process.execPath, '--disable-warning=ExperimentalWarning', '--input-type=module', '-e', script, dir],
    { encoding: 'utf8', timeout: 20_000 });
  assert.equal(res.status, 0, res.stderr);
  const out = JSON.parse(res.stdout);
  assert.deepEqual(out.result, { ok: false, error: 'backend_error' });
  assert.equal(out.terminal, 'failed');
  assert.equal(out.reattachPending, false);
  assert.equal(out.open, 0);
  assert.match(String(out.reason), /acp_launch_failed/);
  assert.doesNotMatch(String(out.reason), /TypeError/);
  assert.equal(out.phase, 'lost');
  assert.equal(out.noProcessConfirmed, true);
  assert.equal(out.found, null);
  assert.deepEqual(out.list, []);
  assert.deepEqual(out.cleanup, { removed: true });
  assert.equal(out.wsExistsAfterCleanup, false);
  assert.match(String(out.secondErr), /outcome_unknown/);
  assert.deepEqual(out.uncaught, []);
});

test('ACP launch ends a child that has a pid but lacks a pipe and never marks noProcessConfirmed', async t => {
  const { EventEmitter } = await import('node:events');
  const { PassThrough } = await import('node:stream');
  const { buildLaunchSpec } = await import('../src/prompt.ts');
  for (const closes of [true, false]) {
    const dir = await acpTestDir(t, `acp-pid-nopipe-${closes}-`);
    const clock = fakeClock(Date.parse('2026-11-08T00:00:00Z')), log = memoryLog(), ledger = openLedger(':memory:', clock);
    t.after(() => ledger.close());
    const kills: unknown[][] = [];
    const origKill = process.kill.bind(process);
    const child = Object.assign(new EventEmitter(), {
      pid: 42424, stdin: new PassThrough(), stdout: null, stderr: new PassThrough(),
      exitCode: null as number | null, signalCode: null,
      kill(sig?: NodeJS.Signals) { kills.push([42424, sig]); return true; },
    });
    const mockKill = t.mock.method(process, 'kill', (pid: number, sig?: string | number) => {
      if (pid === -42424 || pid === 42424) {
        kills.push([pid, sig]);
        if (closes && child.exitCode === null) { child.exitCode = 0; queueMicrotask(() => child.emit('close', 0, null)); }
        return true;
      }
      return origKill(pid, sig);
    });
    const mockSpawn = t.mock.method(childProcess, 'spawn', (_file: string, args?: readonly string[]) => {
      if (args?.[0] === '/pid') {
        kills.push([...args]);
        if (closes && child.exitCode === null) { child.exitCode = 0; queueMicrotask(() => child.emit('close', 0, null)); }
        const killer = new EventEmitter();
        queueMicrotask(() => killer.emit('close', 0, null));
        return killer;
      }
      return child;
    });
    syncBuiltinESMExports();
    const restore = () => { mockSpawn.mock.restore(); mockKill.mock.restore(); syncBuiltinESMExports(); };
    t.after(restore);
    const ctx: PluginContext = {
      host: 'test-host', now: () => new Date(clock.now()), log, store: ledger.kv('plugin:acp'), redact: s => s,
      sleep: (ms, signal) => clock.sleep(ms, signal),
      exec: async () => ({ code: 0, stdout: '', stderr: '' }),
      checkRoute: async () => { throw new Error('no routes'); }, readSecretFile: async () => { throw new Error('no auth'); },
    };
    const backend = await plugin.create({ workspace_root: join(dir, 'workspaces'), request_timeout_ms: 5000,
      presets: { fake: { provider: 'fixture', mode_id: 'ask', argv: [process.execPath, '-e', '0'] } } }, ctx);
    const jobId = 'job_00000000000000000000000002';
    const spec = buildLaunchSpec({ jobId, threadId: 'thr_t', launchMessageId: 'msg_l', requester: 'peer_p', policyKey: 'default', backend: 'acp',
      preset: 'fake', permissionMode: 'ask', project: 'repo', title: 'NoPipe', instructions: 'x',
      input: { backend: 'acp', project: 'repo', preset: 'fake', permission_mode: 'ask', workspace_mode: 'temp' }, tag: `vl-${jobId}`, state: 'accepted',
      sessionRef: null, sessionKind: null, turnCursor: null, branch: null, workspace: null, lastActivityAt: 0, parkedAt: null, deadlineAt: 1000, createdAt: 0,
      terminal: null, endedAt: null, reattachPending: false, statusSeq: 0, turns: 0, updatedAt: 0 }, { alias: 'repo', repoRoot: dir, baseRef: 'master', scratch: true }, await backend.capabilities(), {});
    let open = true;
    const pending = backend.launch(spec, hooks).finally(() => { open = false; });
    const check = assert.rejects(pending, closes ? /acp_launch_failed/ : /acp_process_exit_unconfirmed/);
    const deadline = Date.now() + 10_000;
    while (open) {
      if (Date.now() > deadline) assert.fail('timed out waiting for ACP launch with missing pipe to settle');
      clock.advance(100);
      await new Promise(r => setTimeout(r, 5));
    }
    await check;
    restore();
    assert.ok(kills.length > 0, 'child with pid was terminated');
    const owned = JSON.parse(ctx.store.get(`session:vl-${jobId}`)!);
    assert.equal(owned.phase, 'lost');
    assert.equal(owned.noProcessConfirmed, undefined, 'child with pid is never counted as noProcessConfirmed');
    assert.equal(owned.exitConfirmed, closes ? true : undefined);
    if (!closes) {
      await assert.rejects(backend.findByTag(`vl-${jobId}`), /outcome_unknown/);
      assert.deepEqual(await backend.cleanupWorkspace!({ backend: 'acp', host: 'test-host', id: '', extra: { tag: `vl-${jobId}` } }), { removed: false, reason: 'session_not_settled' });
    }
    await assert.rejects(backend.launch(spec, hooks), /outcome_unknown/, 'fence stays for child that had a pid');
  }
});

test('a legacy unconfirmed lost record is omitted from listOwned and logged instead of blocking sweep of other ACP jobs', async t => {
  const { sweep } = await import('../src/sweep.ts');
  const { buildLaunchSpec } = await import('../src/prompt.ts');
  const f = await fixture(t, 'hold');
  const orphanId = 'job_00000000000000000000000009';
  const orphanSpec = buildLaunchSpec({ ...f.job(), jobId: orphanId, tag: `vl-${orphanId}` }, f.deps.projects(f.job()), await f.backend.capabilities(), {});
  const orphan = await f.backend.launch(orphanSpec, hooks);
  t.after(async () => { try { await orphan.settle('cancel'); } catch {} });
  // Simulate a 0.3.0 EMFILE leftover: phase=lost with neither exitConfirmed nor noProcessConfirmed.
  const legacyTag = 'vl-job_00000000000000000000000099';
  f.ctx.store.set(`session:${legacyTag}`, JSON.stringify({
    tag: legacyTag, host: 'test-host', owner: 'old-owner', jobId: 'job_00000000000000000000000099', preset: 'fake',
    phase: 'lost', workspace: { mode: 'temp', path: join(f.dir, 'workspaces', 'legacy') }, fingerprint: 'abc',
  }));
  const listed = await f.backend.listOwned();
  assert.deepEqual(listed.map(r => r.extra?.tag), [`vl-${orphanId}`]);
  const warns = () => f.log.entries.filter(e => e.level === 'warn' && e.meta?.tag === legacyTag);
  assert.equal(warns().length, 1, 'unclear lost record named once in log');
  await f.backend.listOwned();
  assert.equal(warns().length, 1, 'not logged again on repeated sweeps');
  // The legacy record itself stays protected everywhere.
  await assert.rejects(f.backend.findByTag(legacyTag), /outcome_unknown/);
  assert.deepEqual(await f.backend.cleanupWorkspace!({ backend: 'acp', host: 'test-host', id: '', extra: { tag: legacyTag } }), { removed: false, reason: 'session_not_settled' });
  // Sweep still settles the other orphan ACP job after grace.
  const sweepDeps = { ...f.deps, graceMs: 86_400_000, retentionMs: 7 * 86_400_000, firstSeen: f.ledger.kv('sweep') };
  assert.deepEqual((await sweep(sweepDeps)).settled, []);
  f.clock.advance(86_400_001);
  const report = await sweep(sweepDeps);
  assert.deepEqual(report.settled.map(r => r.extra?.tag), [`vl-${orphanId}`]);
});
