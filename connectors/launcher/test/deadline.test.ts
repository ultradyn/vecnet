import test from 'node:test';
import type { TestContext } from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { mkdirSync, mkdtempSync, readFileSync, realpathSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import type { Backend, PluginContext, SessionHandle, SessionState } from '../src/backend.ts';
import acp from '../src/backends/acp/index.ts';
import codex from '../src/backends/codex-app-server/index.ts';
import paseo from '../src/backends/paseo/index.ts';
import t3 from '../src/backends/t3/index.ts';
import { openLedger } from '../src/ledger.ts';
import { pluginContext } from '../src/plugins.ts';
import { harness, launched, message, settle, until, REQUESTER } from './daemon-harness.ts';
import type { Harness } from './daemon-harness.ts';
import type { Delivery } from '../../hub-client/src/wire.ts';
import { startFakeNativeCodex } from './fake-native-codex.ts';
import { removeTree } from './fixtures/platform.ts';

type Kind = SessionState['kind'];
/** From the cut on every call to the backend fails, or gets no answer. */
type Cut = 'fails' | 'never answers';
interface Rig {
  backend: Backend; launch: Record<string, unknown>; cut(how: Cut): void;
  /** Brings a session to a kind, as its backend does. The ledger gets the other kinds by hand. */
  reach: Partial<Record<Kind, (jobId: string) => Promise<void> | void>>;
  /** Before the launch of the nth job. */
  next?(n: number): Promise<void>;
  /** Ends the calls that got no answer: a real one has a time limit, and the launcher waits for it when it stops. */
  release?(): void;
}
const fixture = (name: string) => fileURLToPath(new URL(`./fixtures/${name}`, import.meta.url));
const kindOf = (h: Harness, jobId: string) => h.inspect(l => l.job(jobId)!.sessionKind);

function repository(dir: string): string {
  const repo = join(dir, 'repo'); mkdirSync(repo);
  const git = (...args: string[]) => execFileSync('git', ['-c', 'user.name=Test', '-c', 'user.email=test@example.invalid', '-c', 'commit.gpgsign=false', ...args],
    { cwd: repo, stdio: 'ignore', env: { ...process.env, GIT_CONFIG_GLOBAL: process.platform === 'win32' ? 'NUL' : '/dev/null', GIT_CONFIG_NOSYSTEM: '1' } });
  git('init', '-b', 'master'); git('commit', '--allow-empty', '-m', 'base');
  return repo;
}
/** A bridge program that reads and writes a state file at each call, so its calls and the changes of the test go one after the other. */
function bridge(h: Harness, ctx: PluginContext, program: string, state: string, env: Record<string, string>) {
  let cut: Cut | undefined, last: Promise<unknown> = Promise.resolve();
  const inTurn = <T>(run: () => Promise<T> | T): Promise<T> => { const work = last.then(run); last = work.catch(() => {}); return work; };
  const exec: PluginContext['exec'] = async (argv, opts) => {
    if (argv[0] === 'systemctl') return argv.includes('is-active') ? { code: 0, stdout: 'active\n', stderr: '' } : { code: 1, stdout: 'active\nactive\nactive\n', stderr: '' };
    if (argv[0] !== 'bridge') return ctx.exec(argv, opts);
    // The fake answers at once where the real one waits for the agent: without a pause the lane starts one process after the other.
    if (argv.includes('t3_thread_wait') || argv.includes('wait')) await h.clock.sleep(100, opts.signal);
    if (cut === 'fails') return { code: 1, stdout: '', stderr: 'server_down' };
    if (cut) return new Promise((_, reject) => { opts.signal?.addEventListener('abort', () => reject(new Error('aborted')), { once: true }); });
    return inTurn(() => ctx.exec([process.execPath, fixture(program), ...argv.slice(1)], { ...opts, env: { ...opts.env, ...env } }));
  };
  return { ctx: { ...ctx, exec }, cut: (how: Cut) => { cut = how; },
    change: (fn: (now: any) => void) => inTurn(() => { const now = JSON.parse(readFileSync(state, 'utf8')); fn(now); writeFileSync(state, JSON.stringify(now)); }) };
}
const backends: Record<string, (t: TestContext, h: Harness, dir: string, repo: string, ctx: PluginContext) => Promise<Rig>> = {
  async 'codex-app-server'(t, h, dir, _repo, ctx) {
    const fake = await startFakeNativeCodex(dir); t.after(() => fake.close());
    const thread = (jobId: string) => fake.threads.get(h.inspect(l => l.job(jobId)!.sessionRef!.id))!;
    const finish = async (jobId: string) => { fake.complete(thread(jobId).turns[0].id, [{ type: 'agentMessage', phase: 'final_answer', text: 'the result' }]); await until(() => kindOf(h, jobId) === 'idle', 'the turn'); };
    return {
      backend: await codex.create({ codex_home: fake.home, poll_ms: 100, presets: { test: {} } }, ctx), launch: { preset: 'test', workspace_mode: 'project-root' },
      reach: {
        idle: finish, turn_running() {},
        async parked(jobId) { await finish(jobId); h.clock.advance(1_800_000); await until(() => kindOf(h, jobId) === 'parked', 'the park'); },
        waiting_approval(jobId) { const t = thread(jobId); t.status = { type: 'active', activeFlags: ['waitingOnApproval'] }; fake.notify('thread/status/changed', { threadId: t.id, status: t.status }); },
      },
      cut(how) {
        for (const method of how === 'fails' ? ['initialize'] : ['initialize', 'thread/read', 'thread/resume', 'thread/turns/list', 'turn/start', 'turn/steer', 'turn/interrupt', 'thread/archive', 'thread/unsubscribe']) {
          for (let n = 0; n < 5000; n++) fake.failNext(method, how === 'fails' ? 'drop' : 'ignore');
        }
        if (how === 'fails') fake.disconnect();
      },
      release: () => fake.disconnect(),
    };
  },
  async t3(_t, h, dir, _repo, ctx) {
    const state = join(dir, 't3.json'), b = bridge(h, ctx, 'fake-t3-bridge.mjs', state, { FAKE_T3_STATE: state, FAKE_T3_LOG: join(dir, 't3.jsonl') });
    writeFileSync(state, JSON.stringify({ projects: [{ id: 'project', name: 'repo', cwd: '/repo' }], threads: [], models: [{ providerInstanceId: 'provider', enabled: true, source: 'live', stale: false,
      runtimeModes: ['approval-required'], models: [{ id: 'model', hidden: false, options: [] }] }] }));
    const change = async (jobId: string, patch: Record<string, unknown>, done: () => boolean) => {
      const id = h.inspect(l => l.job(jobId)!.sessionRef!.id);
      await b.change(now => { const entry = now.threads.find((x: { thread: { threadId: string } }) => x.thread.threadId === id); Object.assign(entry.thread, patch); entry.recentRuns[0].status = patch.status ?? 'running'; });
      await until(() => { h.clock.advance(100); return done(); }, 'the thread', 20_000);
    };
    return {
      backend: await t3.create({ bridge_bin: 'bridge', caller: 'vecnet-launcher', projects: { repo: { project_id: 'project' } }, wait_ms: 10, poll_ms: 100,
        presets: { test: { instance: 'provider', model: 'model', options: [] } } }, b.ctx), launch: { preset: 'test' }, cut: b.cut,
      reach: {
        turn_running() {}, idle: jobId => change(jobId, { status: 'completed', activeRunId: null }, () => kindOf(h, jobId) === 'idle'),
        waiting_approval: jobId => change(jobId, { pendingRequestCount: 1 }, () => h.replies(h.inspect(l => l.job(jobId)!.threadId)).some(r => /waiting for approval/.test(r.content.text))),
      },
    };
  },
  async paseo(_t, h, dir, _repo, ctx) {
    const state = join(dir, 'paseo.json'), b = bridge(h, ctx, 'fake-paseo-bridge.mjs', state, { FAKE_PASEO_STATE: state, FAKE_PASEO_LOG: join(dir, 'paseo.jsonl') });
    writeFileSync(state, JSON.stringify({ presets: [{ name: 'sol', provider_model: 'codex/gpt', mode: 'full-access' }], agents: [], waits: [], reads: [], doctor: { ok: true, checks: [] } }));
    // The next wait can be that of any agent, and each answer names its own.
    const status = async (jobId: string, value: string, done: () => boolean) => {
      const id = h.inspect(l => l.job(jobId)!.sessionRef!.id); await b.change(now => { now.agents.find((a: { id: string }) => a.id === id).status = value; });
      await until(() => { h.clock.advance(100); return done(); }, 'the agent', 20_000);
    };
    return {
      backend: await paseo.create({ bridge_bin: 'bridge', workspace_root: join(dir, 'paseo'), poll_ms: 100, presets: { test: { preset: 'sol' } } }, b.ctx), cut: b.cut,
      launch: { preset: 'test', permission_mode: 'full-access' },
      reach: {
        turn_running() {}, idle: jobId => status(jobId, 'idle', () => kindOf(h, jobId) === 'idle'),
      },
      next: n => b.change(now => { now.launch = { agent_id: `a${n}`, preset: 'sol', mode: 'full-access' }; }),
    };
  },
  async acp(t, h, dir, _repo, ctx) {
    const handles: SessionHandle[] = []; let cut: Cut | undefined;
    t.after(async () => { cut = undefined; for (const handle of handles) await handle.settle('cancel'); });
    const own = await acp.create({ workspace_root: join(dir, 'acp'), presets: Object.fromEntries(['normal', 'hold', 'permission'].map(id => [id, { argv: [process.execPath, fixture('fake-acp-agent.mjs'), id], provider: 'fixture', mode_id: 'ask' }])) },
      // Real time: its limits for a process must not depend on the clock of the test.
      { ...ctx, sleep: (ms, signal) => new Promise((resolve, reject) => { const timer = setTimeout(resolve, ms); signal?.addEventListener('abort', () => { clearTimeout(timer); reject(new Error('aborted')); }, { once: true }); }) });
    // Its transport is a process, which the launcher can kill. So the cut is at the session.
    const gate = async <T>(run: () => Promise<T>): Promise<T> => { if (cut === 'fails') throw new Error('acp_process_exit_unconfirmed'); return cut ? new Promise<never>(() => {}) : run(); };
    const backend: Backend = { ...own, id: 'acp', capabilities: () => own.capabilities(), health: () => own.health(), findByTag: tag => own.findByTag(tag), listOwned: () => own.listOwned(),
      reattach: (ref, hooks) => gate(() => own.reattach(ref, hooks)),
      async launch(spec, hooks, signal) {
        const x = await own.launch(spec, hooks, signal); handles.push(x);
        return { ref: x.ref, state: () => x.state(), turns: (after, end) => x.turns(after, end), send: (input, mode) => gate(() => x.send(input, mode)), interrupt: why => gate(() => x.interrupt(why)),
          activity: () => gate(() => x.activity()), settle: mode => gate(() => x.settle(mode)) };
      } };
    return { backend, launch: { workspace_mode: 'project-root' }, cut: how => { cut = how; }, reach: { idle: jobId => until(() => kindOf(h, jobId) === 'idle', 'the turn'), turn_running() {}, waiting_approval: jobId => until(() => kindOf(h, jobId) === 'waiting_approval', 'the request') } };
  },
};

for (const id of Object.keys(backends)) for (const cut of ['fails', 'never answers'] as const) {
  test(`every job of ${id} ends once before its deadline when the backend ${cut} from some moment on, whatever its session does then`,
    { timeout: 120_000, skip: id === 'codex-app-server' && process.platform === 'win32' && 'Unix socket fixture' }, async t => {
      const dir = realpathSync(mkdtempSync(join(tmpdir(), 'launcher-deadline-')));
      const repo = repository(dir), kinds: Kind[] = ['starting', 'turn_running', 'waiting_approval', 'parked', 'idle', 'ended'];
      const h = await harness(t, { cfg: { backends: [{ id, module: 'unused', config: {} }], projects: { repo: { repo_root: repo, base_ref: 'master' } }, limits: { max_sessions: 9, max_open_sessions: 9 },
        policies: { default: { backends: [id], permission_modes: ['ask', 'full-access'], projects: ['repo'], max_sessions: 9, max_open_sessions: 9, launches_per_hour: 30 } } } });
      const ledger = openLedger(':memory:', h.clock);
      const rig = await backends[id](t, h, dir, repo, pluginContext({ host: 'test-host', log: h.log, ledger, id, clock: h.clock }));
      t.after(() => ledger.close()); // Behind the backend, which can write until its end.
      t.after(() => removeTree(dir)); // Last: Windows keeps the directory of an agent that still runs.
      await h.restart({ backends: new Map([[id, rig.backend]]) });
      const preset = (kind: Kind) => id === 'acp' ? { preset: kind === 'idle' ? 'normal' : kind === 'waiting_approval' ? 'permission' : 'hold' } : {};
      const jobs: Array<Awaited<ReturnType<typeof launched>> & { kind: Kind; later: Delivery }> = [];
      for (const [n, kind] of kinds.entries()) {
        await rig.next?.(n);
        const job = await launched(h, { backend: id, ...rig.launch, ...preset(kind) }), later = message(job.thread, REQUESTER, 'go on');
        await rig.reach[kind]?.(job.jobId); jobs.push({ ...job, kind, later });
      }
      rig.cut(cut);
      for (const job of jobs) if (!rig.reach[job.kind]) h.inspect(l => l.updateJob(job.jobId, { sessionKind: job.kind }));
      for (const job of jobs) await h.push('delivery', job.later);
      const ends = jobs.map(j => h.inspect(l => l.job(j.jobId)!.deadlineAt)), deadline = Math.max(...ends), over = (jobId: string) => h.statuses(jobId).filter(s => ['succeeded', 'failed', 'cancelled'].includes(s.state));
      h.clock.advance(Math.min(...ends) - 420_000 - h.clock.now()); await settle(30);
      while (h.clock.now() < deadline) { h.clock.advance(5000); await settle(4); }
      for (const { jobId } of jobs) await until(() => over(jobId).length > 0, `the end of the job that was ${jobs.find(j => j.jobId === jobId)!.kind}`);
      for (let n = 0; n < 20; n++) { h.clock.advance(60_000); await settle(4); }
      for (const [n, { d, jobId, kind, later }] of jobs.entries()) {
        assert.equal(over(jobId).length, 1, kind); assert.deepEqual(over(jobId)[0].output, { error: 'outcome_unknown', reason: 'deadline' }, kind);
        const row = h.inspect(l => l.job(jobId)!); assert.ok(row.endedAt! < ends[n], kind); assert.equal(row.reattachPending, true, 'a backend that answers again is asked to end the session');
        for (const { delivery_id } of [d, later]) assert.equal(h.receipts().filter(r => r.delivery_id === delivery_id).length, 1, `${kind}: one receipt`);
      }
      assert.equal(h.inspect(l => l.counts().open), 0); rig.release?.();
    });
}
