import test from 'node:test';
import type { TestContext } from 'node:test';
import assert from 'node:assert/strict';
import { mkdtemp, mkdir, readFile, realpath, writeFile, readdir, lstat } from 'node:fs/promises';
import { dirname, isAbsolute, join } from 'node:path';
import { homedir } from 'node:os';
import fsPromises from 'node:fs/promises';
import { syncBuiltinESMExports } from 'node:module';
import { fileURLToPath } from 'node:url';
import plugin from '../src/backends/acp/index.ts';
import type { AcpConfig } from '../src/backends/acp/index.ts';
import type { AcpLaunchSpec } from '../src/backends/acp/workspace.ts';
import type { PluginContext, SessionHandle, SessionHooks, TurnEvent, TurnInput } from '../src/backend.ts';
import * as backendMod from '../src/backend.ts';
const { LaunchAborted, LaunchNotStarted, PermissionRefused, SettleUnfinished } = backendMod;
import { redactText } from '../src/redact.ts';
import { APPROVAL_WAIT } from '../src/session.ts';
import { removeTree, symlink } from './fixtures/platform.ts';
import { acpTestDir, acpTestParent } from './fixtures/acp-test-root.ts';
import { assertFirstTurnKept, endBehindFirstTurn, harness as daemonHarness, launch as launchDelivery, launched, message, settle, until, REQUESTER } from './daemon-harness.ts';

const fixtureHandles = new WeakMap<TestContext, Set<SessionHandle>>();
const fixturePath = fileURLToPath(new URL('./fixtures/fake-acp-agent.mjs', import.meta.url));
const input = (text = 'follow-up', id = 'dly_one'): TurnInput => ({ items: [{ deliveryId: id, messageId: 'msg_one', from: 'peer_one', text, attachments: [] }] });
async function fixture(t: TestContext, scenario = 'normal') {
  const handles = new Set<SessionHandle>();
  fixtureHandles.set(t, handles);
  const dir = await acpTestDir(t, 'vecnet-acp-', async () => { for (const h of handles) await h.settle('cancel'); });
  const values = new Map<string, string>(), execs: string[][] = [], log = join(dir, 'wire.jsonl');
  const ctx: PluginContext = {
    host: 'test-host', now: () => new Date(), redact: text => redactText(text).text,
    log: { info() {}, warn() {}, error() {} },
    store: { get: k => values.get(k), set: (k, v) => { values.set(k, v); }, delete: k => { values.delete(k); }, keys: p => [...values.keys()].filter(k => k.startsWith(p ?? '')) },
    checkRoute: async () => { throw new Error('route mutation prohibited'); }, readSecretFile: async () => { throw new Error('secret access prohibited'); },
    sleep: (ms, signal) => new Promise((resolve, reject) => {
      if (signal?.aborted) { reject(new Error('aborted')); return; }
      const done = () => { clearTimeout(timer); signal?.removeEventListener('abort', abort); resolve(); };
      const abort = () => { clearTimeout(timer); signal?.removeEventListener('abort', abort); reject(new Error('aborted')); };
      const timer = setTimeout(done, ms); signal?.addEventListener('abort', abort, { once: true });
    }),
    exec: async argv => { execs.push(argv); return { code: 0, stdout: '', stderr: '' }; },
  };
  const config: AcpConfig = { workspace_root: join(dir, 'workspaces'), request_timeout_ms: scenario === 'init-hold' ? 3000 : 10000,
    presets: { fake: { argv: [process.execPath, fixturePath, scenario, log], provider: 'fixture', mode_id: 'ask' } } };
  const hooks: SessionHooks = { onEvent() {}, onPermissionRequest: async () => ({ optionId: 'no', decidedBy: 'test' }), onQuestion: async () => { throw new Error('not advertised'); } };
  const spec = (over: Partial<AcpLaunchSpec> = {}): AcpLaunchSpec => ({ jobId: 'job_test', tag: 'vl-job_test', title: 'test', prompt: 'Hello',
    project: { alias: 'any-scratch-name', repoRoot: '/not/preallocated', baseRef: '', scratch: true }, branch: 'launch/job_test', workspaceMode: 'temp',
    preset: 'fake', permissionMode: 'ask', attachments: [], env: { VECNET_CREDENTIAL: 'test-secret-must-be-scrubbed' }, ...over });
  const backend = await plugin.create(config, ctx);
  const launch = async (over: Partial<AcpLaunchSpec> = {}, useHooks = hooks) => { const h = await backend.launch(spec(over), useHooks); handles.add(h); return h; };
  const calls = async (): Promise<Array<Record<string, any>>> => (await readFile(log, 'utf8')).trim().split('\n').filter(Boolean).map(line => JSON.parse(line));
  t.after(async () => { for (const h of handles) await h.settle('cancel'); });
  return { dir, ctx, config, hooks, backend, spec, launch, calls, values, execs };
}
async function eventsUntil(h: SessionHandle, predicate: (e: TurnEvent) => boolean): Promise<TurnEvent[]> {
  const controller = new AbortController(), events: TurnEvent[] = [];
  const timeout = setTimeout(() => controller.abort(), 10000);
  try {
    for await (const { event } of h.turns(undefined, controller.signal)) { events.push(event); if (predicate(event)) return events; }
    throw new Error('expected event not received');
  } finally { clearTimeout(timeout); controller.abort(); }
}
const finished = (event: TurnEvent) => event.type === 'turn_finished';

test('ACP v1 initialize/new/set_mode/prompt order, streamed final text, no thoughts, no filesystem or terminal capability', async t => {
  const f = await fixture(t), h = await f.launch(), events = await eventsUntil(h, finished);
  const final = events.find(e => e.type === 'turn_finished');
  assert.equal(final?.type === 'turn_finished' && final.finalText, 'Hi 🌊 there');
  assert.equal(final?.type === 'turn_finished' && final.outcome, 'completed');
  assert.equal(JSON.stringify(events).includes('private thought'), false);
  assert.ok(events.some(e => e.type === 'progress' && e.summary.includes('🌊')));
  const calls = await f.calls();
  assert.deepEqual(calls.slice(0, 4).map(c => c.method), ['initialize', 'session/new', 'session/set_mode', 'session/prompt']);
  assert.deepEqual(calls[0].params.clientCapabilities, {});
  assert.equal(calls[1].params.cwd, join(f.dir, 'workspaces', 'job_test'));
  assert.deepEqual(calls[1].params.mcpServers, []);
  assert.equal(f.execs.length, 0);
  const caps = await f.backend.capabilities();
  assert.equal(caps.resume, 'none'); assert.equal(caps.steer, false); assert.equal(caps.queue, 'launcher');
  assert.equal(caps.approvals, 'typed'); assert.deepEqual(caps.permissionModes, ['ask']);
  assert.deepEqual((caps as typeof caps & { workspaceModes: string[] }).workspaceModes, ['worktree', 'project-root', 'temp']);
});

test('same-owner reattach and launch retries do not spawn or prompt twice; foreign ownership is rejected', async t => {
  const f = await fixture(t), h = await f.launch(); await eventsUntil(h, finished);
  assert.equal(await f.launch(), h);
  const attached = await f.backend.reattach(h.ref, f.hooks); assert.equal(attached.found, 'live');
  assert.equal(attached.handle, h);
  assert.deepEqual(await f.backend.findByTag('vl-job_test'), h.ref);
  assert.equal((await f.backend.listOwned()).length, 1);
  assert.equal((await f.backend.reattach({ ...h.ref, host: 'foreign' }, f.hooks)).found, 'none');
  assert.equal((await f.backend.reattach({ ...h.ref, id: 'foreign-session' }, f.hooks)).found, 'none');
  assert.equal((await f.calls()).filter(c => c.method === 'session/new').length, 1);
});

test('a new backend owner cannot adopt persisted stdio or respawn its job', async t => {
  const f = await fixture(t), h = await f.launch(); await eventsUntil(h, finished);
  const restarted = await plugin.create(f.config, f.ctx);
  await assert.rejects(restarted.reattach(h.ref, f.hooks), /outcome_unknown/);
  await assert.rejects(restarted.launch(f.spec(), f.hooks), /outcome_unknown/);
  await assert.rejects(restarted.findByTag('vl-job_test'), /outcome_unknown/);
  await assert.rejects(restarted.listOwned(), /ownership_unknown/);
  assert.equal((await f.calls()).filter(c => c.method === 'session/new').length, 1);
});

test('launch reserves tag before await; simultaneous calls share one spawn', async t => {
  const f = await fixture(t);
  const [a, b] = await Promise.all([f.launch(), f.launch()]);
  assert.equal(a, b); await eventsUntil(a, finished);
  assert.equal((await f.calls()).filter(c => c.method === 'session/new').length, 1);
});

test('delivery retries are scoped to session and payload, with no second prompt or partial-overlap replay', async t => {
  const f = await fixture(t), h = await f.launch(); await eventsUntil(h, finished);
  const r = await h.send(input(), 'start');
  assert.deepEqual(await h.send(input(), 'start'), r);
  await assert.rejects(h.send(input('changed'), 'start'), /conflict/);
  await assert.rejects(h.send({ items: [...input().items, ...input('new', 'dly_two').items] }, 'start'), /conflict/);
  await assert.rejects(h.send(input('new', 'dly_two'), 'queue'), /native_queue/);
  await assert.rejects(h.send(input('new', 'dly_two'), 'steer'), /no_steer/);
  await eventsUntil(h, e => e.type === 'turn_finished' && e.turnId === r.turnId);
  assert.equal((await f.calls()).filter(c => c.method === 'session/prompt').length, 2);
});

test('permission option mapping, reported fidelity, hook selection preserves exact ACP option id', async t => {
  const f = await fixture(t, 'permission');
  let seen: Parameters<SessionHooks['onPermissionRequest']>[0] | undefined;
  f.hooks.onPermissionRequest = async req => { seen = req; return { optionId: 'yes', decidedBy: 'peer_parent' }; };
  const h = await f.launch(); await eventsUntil(h, finished);
  assert.equal(seen?.permission.kind, 'edit'); assert.equal(seen?.permission.fidelity.paths, 'reported');
  assert.equal(seen?.permission.fidelity.kind, 'reported'); assert.equal(seen?.permission.command?.line, 'touch /outside/file');
  assert.equal(seen?.permission.paths?.[0].access, 'write');
  const response = (await f.calls()).find(c => c.id === 1001 && c.result);
  assert.deepEqual(response?.result, { outcome: { outcome: 'selected', optionId: 'yes' } });
});

test('cancel aborts a hanging permission hook, returns cancelled outcome, and awaits real prompt stop reason', async t => {
  const f = await fixture(t, 'permission');
  let received!: () => void, permissionSignal: AbortSignal | undefined;
  const requested = new Promise<void>(resolve => { received = resolve; });
  f.hooks.onPermissionRequest = async (_req, signal) => { permissionSignal = signal; received(); return new Promise(() => {}); };
  const h = await f.launch(); await requested;
  assert.equal(h.state().kind, 'waiting_approval');
  await h.interrupt('test'); assert.equal(permissionSignal?.aborted, true);
  const events = await eventsUntil(h, finished), final = events.find(finished);
  assert.equal(final?.type === 'turn_finished' && final.outcome, 'interrupted');
  const calls = await f.calls();
  assert.ok(calls.some(c => c.method === 'session/cancel' && !Object.hasOwn(c, 'id')));
  assert.deepEqual(calls.find(c => c.id === 1001 && c.result)?.result, { outcome: { outcome: 'cancelled' } });
});

for (const scenario of ['unknown-option', 'foreign']) test(`ACP refuses unsafe permission or foreign traffic: ${scenario}`, async t => {
  const f = await fixture(t, scenario), h = await f.launch(), events = await eventsUntil(h, finished);
  assert.equal(JSON.stringify(events).includes('foreign-text'), false);
  const response = (await f.calls()).find(c => c.id === 1001 && c.result);
  assert.deepEqual(response?.result, { outcome: { outcome: 'cancelled' } });
});

for (const [stop, outcome] of [['end_turn', 'completed'], ['max_tokens', 'max_tokens'], ['max_turn_requests', 'failed'], ['refusal', 'refused'], ['cancelled', 'interrupted']]) {
  test(`ACP stop reason ${stop} maps to ${outcome}`, async t => {
    const f = await fixture(t, 'stop:' + stop), h = await f.launch();
    const final = (await eventsUntil(h, finished)).find(finished);
    assert.equal(final?.type === 'turn_finished' && final.outcome, outcome);
  });
}

for (const scenario of ['v2', 'auth', 'no-mode', 'new-exit', 'init-hold']) test(`handshake rejects ${scenario} and persisted fence forbids retry spawn`, async t => {
  const f = await fixture(t, scenario);
  await assert.rejects(f.launch(), /acp_launch_failed/);
  await assert.rejects(f.launch(), /outcome_unknown/);
  assert.equal((await f.calls()).filter(c => c.method === 'initialize').length, 1);
});

test('only a claude preset disallows the plan mode tools in session/new', async t => {
  for (const [provider, meta] of [['claude', { claudeCode: { options: { disallowedTools: ['EnterPlanMode', 'ExitPlanMode'] } } }], ['agy', undefined]] as const) {
    const f = await fixture(t); f.config.presets.fake.provider = provider;
    const h = await f.launch(); await eventsUntil(h, finished);
    assert.deepEqual((await f.calls()).find(c => c.method === 'session/new')?.params._meta, meta, provider);
  }
});

for (const [scenario, warned] of [['mode-change', 1], ['mode-change-idle', 1], ['plan-mode', 1], ['exit', 0]] as const) test(`a session stopped for its permission mode says so in the log and at its end: ${scenario}`, async t => {
  const f = await fixture(t, scenario), order: string[] = [];
  f.ctx.log.warn = (msg, meta) => { order.push(JSON.stringify([msg, meta])); };
  const h = await f.launch(), exit = (await eventsUntil(h, e => { if (e.type === 'process_exited') order.push('exit'); return e.type === 'process_exited'; })).at(-1);
  assert.equal(exit?.type === 'process_exited' && exit.reason, warned ? 'acp_permission_mode_changed' : undefined);
  assert.deepEqual(order, [...(warned ? ['["acp session stopped",{"code":"acp_permission_mode_changed"}]'] : []), 'exit']);
});

for (const scenario of ['bad-stdout', 'exit', 'mode-change']) test(`transport or permission-policy loss ends unknown, without synthetic completed turn: ${scenario}`, async t => {
  const f = await fixture(t, scenario), h = await f.launch();
  const events = await eventsUntil(h, e => e.type === 'state' && e.state.kind === 'ended');
  assert.equal(events.some(e => e.type === 'turn_finished'), false);
  assert.equal(h.state().kind, 'ended');
  await eventsUntil(h, e => e.type === 'process_exited');
  assert.equal((await f.backend.reattach(h.ref, f.hooks)).found, 'none');
  await assert.rejects(f.launch(), /outcome_unknown/);
});

// One word for each event: the text of a progress event, or the kind of any other one.
const outline = (events: TurnEvent[]) => events.map(e => e.type === 'progress' ? e.summary.replace(/^ACP text: /, '') : e.type === 'state' ? e.state.kind : e.type);

for (const [advance, after] of [[999, ['three four']], [1000, ['three ', 'four']], [-3600000, ['three ', 'four']]] as const) {
  test(`streamed text is one progress event a second, and none is held back when an approval is asked or the turn ends: ${advance} ms`, async t => {
    const f = await fixture(t, 'stream-ask'); let now = Date.parse('2026-11-08T00:00:00Z'), asked: string[] = [];
    f.ctx.now = () => new Date(now);
    f.hooks.onPermissionRequest = async () => { now += advance; asked = [...f.values.keys()]; return { optionId: 'yes', decidedBy: 'peer_parent' }; };
    const h = await f.launch(), events = await eventsUntil(h, finished), final = events.at(-1);
    assert.deepEqual(outline(events), ['idle', 'turn_running', 'turn_started', 'one ', 'two ', 'waiting_approval', 'turn_running', ...after, 'turn_finished']);
    assert.equal(final?.type === 'turn_finished' && final.finalText, 'one two three four');
    assert.deepEqual(asked.filter(k => k.startsWith('event:')), []);
    assert.deepEqual(await eventsUntil(h, finished), events, 'a second reader gets the same events from the start');
  });
}

test('the backend drops an ended session, and with it the events it holds in memory', async t => {
  for (const [scenario, preset] of [['normal', true], ['exit', true], ['no-mode', false]] as const) {
    const f = await fixture(t, scenario), { handles } = f.backend as unknown as { handles: Map<string, SessionHandle> };
    if (!preset) await assert.rejects(f.launch(), /launch_failed/);
    else { const h = await f.launch(); if (scenario === 'normal') { await eventsUntil(h, finished); assert.equal(handles.size, 1); await h.settle('requested'); } await eventsUntil(h, e => e.type === 'process_exited'); }
    assert.equal(handles.size, 0, scenario);
  }
});

test('hundreds of streamed chunks and tool updates are neither hundreds of events nor of ledger writes', async t => {
  const f = await fixture(t, 'stream-many'), store = f.ctx.store, set = store.set; let writes = 0;
  store.set = (k, v) => { writes++; set(k, v); };
  f.ctx.now = () => new Date('2026-11-08T00:00:00Z');
  const h = await f.launch(), events = await eventsUntil(h, finished), final = events.at(-1);
  const text = 'one two ' + Array.from({ length: 300 }, (_, i) => i + ' ').join('');
  assert.equal(final?.type === 'turn_finished' && final.finalText, text);
  assert.deepEqual(outline(events), ['idle', 'turn_running', 'turn_started', 'one ', text.slice(4) + '\nACP tool in_progress', 'turn_finished']);
  assert.ok(writes < 10, `${writes} ledger writes`);
});

for (const scenario of ['stream-lost', 'stream-hold']) {
  test(`text that is still held back comes before the end of the session: ${scenario}`, async t => {
    const f = await fixture(t, scenario); f.ctx.now = () => new Date('2026-11-08T00:00:00Z');
    const h = await f.launch();
    if (scenario === 'stream-hold') { await eventsUntil(h, e => e.type === 'progress'); await h.settle('cancel'); }
    const events = await eventsUntil(h, e => e.type === 'state' && e.state.kind === 'ended');
    assert.deepEqual(outline(events).map(e => e.replace(/\nACP tool failed$/, '')), ['idle', 'turn_running', 'turn_started', 'one ', 'two ', 'ended']);
  });
}

test('streamed text is never taken for the note that a backend waits for an approval in its own interface', async t => {
  const f = await fixture(t, 'stream-wait'), h = await f.launch(), events = await eventsUntil(h, finished);
  assert.ok(events.some(e => e.type === 'progress'));
  assert.deepEqual(events.filter(e => e.type === 'progress' && APPROVAL_WAIT.test(e.summary)), []);
});

test('unknown client request receives JSON-RPC method-not-found; no terminal code executes', async t => {
  const f = await fixture(t, 'unsupported-client'), h = await f.launch(); await eventsUntil(h, finished);
  const calls = await f.calls(); assert.ok(calls.some(c => c.id === 1001 && c.error?.code === -32601));
  assert.equal(f.execs.length, 0);
});

test('turn cursors replay only unseen events; invalid/foreign cursors fail closed', async t => {
  const f = await fixture(t), h = await f.launch(); await eventsUntil(h, finished);
  const controller = new AbortController(); let cursor: { value: string } | undefined;
  for await (const entry of h.turns(undefined, controller.signal)) { cursor = entry.cursor; if (entry.event.type === 'turn_finished') break; }
  const result = await h.send(input(), 'start');
  const seen: TurnEvent[] = [];
  for await (const entry of h.turns(cursor, controller.signal)) {
    seen.push(entry.event); if (entry.event.type === 'turn_finished' && entry.event.turnId === result.turnId) break;
  }
  controller.abort();
  assert.equal(seen.filter(e => e.type === 'turn_finished').length, 1);
  const bad = h.turns({ value: JSON.stringify({ tag: 'foreign', n: 0 }) })[Symbol.asyncIterator]();
  await assert.rejects(bad.next(), /cursor_invalid/);
});

test('settle retains workspace, terminates process, excludes owned discovery and never cleans project files', async t => {
  const f = await fixture(t, 'hold'), h = await f.launch();
  const result = await h.settle('cancel'); assert.equal(result.workspaceKept, true);
  assert.equal(h.state().kind, 'ended'); assert.equal(await f.backend.findByTag('vl-job_test'), null);
  assert.deepEqual(await f.backend.listOwned(), []);
  assert.equal((await f.backend.reattach(h.ref, f.hooks)).found, 'none');
  await assert.rejects(h.send(input(), 'start'));
  assert.equal(f.execs.length, 0);
});

test('unsupported permission modes and attachment inputs fail before spawn', async t => {
  const f = await fixture(t);
  for (const permissionMode of ['read-only', 'auto', 'full-access'] as const) await assert.rejects(f.launch({ permissionMode }), /unsupported/);
  await assert.rejects(f.launch({ attachments: [{ path: '/file', name: 'file', mediaType: 'text/plain', sha256: '0' }] }), /unsupported/);
  assert.equal(f.values.size, 0);
});


test('interrupt stops a running turn and permits a follow-up; queued work remains launcher-owned', async t => {
  const f = await fixture(t, 'hold-after-first'), h = await f.launch(); await eventsUntil(h, finished);
  const result = await h.send(input(), 'start');
  assert.equal(h.state().kind, 'turn_running');
  await assert.rejects(h.send(input('second', 'dly_two'), 'start'), /busy/);
  await h.interrupt('requested');
  const final = (await eventsUntil(h, e => e.type === 'turn_finished' && e.turnId === result.turnId)).find(e => e.type === 'turn_finished' && e.turnId === result.turnId);
  assert.equal(final?.type === 'turn_finished' && final.outcome, 'interrupted');
  assert.equal(h.state().kind, 'idle');
  const again = await h.send(input('after interrupt', 'dly_three'), 'start');
  await h.interrupt('cleanup');
  await eventsUntil(h, e => e.type === 'turn_finished' && e.turnId === again.turnId);
});

test('different launch payload cannot attach to the same reserved job', async t => {
  const f = await fixture(t);
  const first = f.launch();
  await assert.rejects(f.launch({ prompt: 'a different task' }), /identity_conflict/);
  const h = await first; await eventsUntil(h, finished);
  await assert.rejects(f.launch({ prompt: 'a different task' }), /identity_conflict/);
});


test('permission mode change while idle also closes the session before any new input', async t => {
  const f = await fixture(t, 'mode-change-idle'), h = await f.launch();
  await eventsUntil(h, e => e.type === 'state' && e.state.kind === 'ended');
  await assert.rejects(h.send(input(), 'start'), /unsupported/);
  assert.equal((await f.calls()).filter(c => c.method === 'session/prompt').length, 1);
});


for (const scenario of ['interleave-same-id-plan', 'interleave-same-id-tool', 'interleave-no-id-plan', 'interleave-no-id-tool']) {
  test(`I3 preserves a complete assistant message across ${scenario}`, async t => {
    const f = await fixture(t, scenario), h = await f.launch();
    const final = (await eventsUntil(h, finished)).find(finished);
    assert.equal(final?.type === 'turn_finished' && final.finalText, 'First half second half');
    assert.equal(final?.type === 'turn_finished' && final.outcome, 'completed');
  });
}


test('I4 child environment preserves safe inputs and denies launcher/credential/route variables', async t => {
  const f = await fixture(t, 'env-oracle');
  const safe = { HOME: join(f.dir, 'synthetic-home'), PATH: '/synthetic/path', LANG: 'C.UTF-8', TMPDIR: f.dir, SAFE_CONFIG: 'fixture-only' };
  const denied = { VECNET_CREDENTIAL: 'fixture-only', VECNET_URL: 'fixture-only', OPENAI_API_KEY: 'fixture-only', ANTHROPIC_AUTH_TOKEN: 'fixture-only',
    ANTHROPIC_BASE_URL: 'fixture-only', OTHER_SECRET: 'fixture-only', lower_password: 'fixture-only' };
  const h = await f.launch({ env: { ...safe, ...denied } });
  const final = (await eventsUntil(h, finished)).find(finished); assert.ok(final?.type === 'turn_finished');
  assert.deepEqual(JSON.parse(final.finalText), { ...safe, ...Object.fromEntries(Object.keys(denied).map(k => [k, null])) });
});


test('I5 default test root uses the synthetic user persistent cache rather than a host-specific mount', async t => {
  if (process.env.ACP_TEST_ROOT) { t.skip('explicit root supplied'); return; }
  const f = await fixture(t);
  const expected = await acpTestParent();
  assert.ok(f.dir.startsWith(join(expected, 'acp').slice(0, -3)), 'default ACP fixtures must use the user persistent cache');
});


test('C1 completed inbound identity tracking has a finite connection budget and never evicts identities', async t => {
  const f = await fixture(t, 'request-budget'), h = await f.launch();
  const events = await eventsUntil(h, e => e.type === 'state' && e.state.kind === 'ended' || e.type === 'turn_finished');
  assert.equal(events.some(e => e.type === 'turn_finished'), false, 'request identity budget must close rather than evict and continue');
  await eventsUntil(h, e => e.type === 'process_exited');
  const responses = (await f.calls()).filter(c => typeof c.id === 'string' && c.id.startsWith('budget-'));
  assert.equal(responses.length, 4096);
  assert.ok(responses.every(c => c.error?.code === -32601));
});


// Each regression owns its outer sandbox independently of the allocator under
// test, so the RED run can clean a child even if fixture setup itself throws.
async function rootSandbox(t: TestContext) {
  const control = await realpath(process.env.ACP_FIX2_CONTROL_ROOT ?? homedir());
  assert.ok(isAbsolute(control) && control !== '/tmp' && !control.startsWith('/tmp/'));
  const dir = await mkdtemp(join(control, 'acp-fix2-root-'));
  t.after(async () => {
    for (const handle of fixtureHandles.get(t) ?? []) await handle.settle('cancel');
    await removeTree(dir);
  });
  return dir;
}
async function withRootEnv<T>(t: TestContext, root: string, explicit: boolean, run: () => Promise<T>): Promise<T> {
  const saved = { HOME: process.env.HOME, XDG_CACHE_HOME: process.env.XDG_CACHE_HOME, ACP_TEST_ROOT: process.env.ACP_TEST_ROOT };
  process.env.HOME = join(root, 'synthetic-home');
  process.env.XDG_CACHE_HOME = root;
  if (explicit) process.env.ACP_TEST_ROOT = join(root, 'override', 'missing'); else delete process.env.ACP_TEST_ROOT;
  try { return await run(); }
  finally { for (const [key, value] of Object.entries(saved)) { if (value === undefined) delete process.env[key]; else process.env[key] = value; } }
}
for (const explicit of [false, true]) {
  test(`fix2 persistent symlink fixture launches from canonical child (${explicit ? 'override' : 'default'})`, async t => {
    const sandbox = await rootSandbox(t), target = join(sandbox, 'persistent-target'), link = join(sandbox, 'cache-link');
    await mkdir(target); await symlink(target, link);
    await withRootEnv(t, link, explicit, async () => {
      const f = await fixture(t);
      assert.equal(f.dir, await realpath(f.dir), 'fixture must supply canonical cwd/workspace paths');
      const h = await f.launch(); await eventsUntil(h, finished);
      assert.equal(h.ref.extra?.workspace, await realpath(String(h.ref.extra?.workspace)));
    });
  });
  test(`fix2 /tmp ancestor refused before mkdir (${explicit ? 'override' : 'default'})`, { skip: process.platform === 'win32' && 'Unix /tmp ancestry; Windows junctions covered separately' }, async t => {
    const sandbox = await rootSandbox(t), link = join(sandbox, 'cache-link');
    await symlink('/tmp', link);
    const forbiddenName = 'acp-fix2-never-create-' + sandbox.split('/').at(-1);
    const root = join(link, forbiddenName);
    const originalMkdir = fsPromises.mkdir;
    const attempted: string[] = [];
    const mock = t.mock.method(fsPromises, 'mkdir', async (...args: Parameters<typeof fsPromises.mkdir>) => {
      const path = String(args[0]);
      if (path === root || path.startsWith(root + '/') || path === '/tmp/' + forbiddenName || path.startsWith('/tmp/' + forbiddenName + '/')) {
        attempted.push(path); throw new Error('test intercepted forbidden mkdir before any /tmp artifact');
      }
      return Reflect.apply(originalMkdir, fsPromises, args);
    });
    syncBuiltinESMExports();
    try {
      await withRootEnv(t, root, explicit, async () => { await assert.rejects(fixture(t)); });
      assert.deepEqual(attempted, [], 'prospective canonical ancestry must be checked before any recursive mkdir');
      await assert.rejects(lstat('/tmp/' + forbiddenName), { code: 'ENOENT' });
    } finally { mock.mock.restore(); syncBuiltinESMExports(); }
  });
}
test('fix2 fixture cleanup owns only its unique child, preserving canonical parent and siblings', async t => {
  const sandbox = await rootSandbox(t), target = join(sandbox, 'persistent-target'), link = join(sandbox, 'cache-link');
  await mkdir(target); await symlink(target, link);
  const callbacks: Array<() => Promise<unknown> | unknown> = [];
  const scoped = { after(fn: () => Promise<unknown> | unknown) { callbacks.push(fn); } } as TestContext;
  await withRootEnv(t, target, false, async () => {
    const f = await fixture(scoped), parent = await realpath(join(f.dir, '..'));
    const sibling = join(parent, 'unrelated-sibling'); await mkdir(sibling); await writeFile(join(sibling, 'keep'), 'sibling');
    const marker = join(parent, 'keep-parent'); await writeFile(marker, 'parent');
    const h = await f.launch(); await eventsUntil(h, finished);
    for (const fn of callbacks.reverse()) await fn();
    await assert.rejects(lstat(f.dir), { code: 'ENOENT' });
    assert.equal(await readFile(marker, 'utf8'), 'parent'); assert.equal(await readFile(join(sibling, 'keep'), 'utf8'), 'sibling');
    assert.equal(await realpath(link), target);
  });
});
test('fix2 registers unique-child cleanup before a later awaited fixture initialization fails', async t => {
  const sandbox = await rootSandbox(t), callbacks: Array<() => Promise<unknown> | unknown> = [];
  const scoped = { after(fn: () => Promise<unknown> | unknown) { callbacks.push(fn); } } as TestContext;
  const mock = t.mock.method(plugin, 'create', async () => { throw new Error('synthetic later initialization failure'); });
  try {
    await withRootEnv(t, sandbox, false, async () => {
      await assert.rejects(fixture(scoped), /synthetic later initialization failure/);
      assert.ok(callbacks.length > 0, 'owned child cleanup must be registered before plugin.create can reject');
      for (const fn of callbacks.reverse()) await fn();
      assert.deepEqual(await readdir(join(sandbox, 'vecnet-launcher', 'acp-tests')), []);
    });
  } finally { mock.mock.restore(); }
});


for (const source of ['xdg', 'home', 'override'] as const) {
  test(`fix3 symlink/.. preserves the independently known fixture parent (${source})`, { skip: process.platform === 'win32' && 'Unix symlink/.. semantics differ from junctions' }, async t => {
    const sandbox = await rootSandbox(t), target = `${sandbox}/persistent-target`, link = `${sandbox}/cache-link`;
    await mkdir(`${target}/inner`, { recursive: true });
    await symlink(`${target}/inner`, link);
    // Keep the literal parent traversal: joining this spelling would erase the regression.
    const selected = `${link}/../cache`;
    const expected = source === 'home'
      ? `${target}/cache/.cache/vecnet-launcher/acp-tests`
      : `${target}/cache/vecnet-launcher/acp-tests`;
    await withRootEnv(t, sandbox, false, async () => {
      if (source === 'home') {
        delete process.env.XDG_CACHE_HOME;
        process.env.HOME = selected;
      } else {
        process.env.XDG_CACHE_HOME = selected;
        if (source === 'override') process.env.ACP_TEST_ROOT = `${selected}/vecnet-launcher/acp-tests`;
      }
      const dir = await acpTestDir(t, 'acp-fix3-');
      assert.equal(dirname(dir), expected, 'allocation must use the real symlink target followed by the literal parent traversal');
      assert.equal(dir, await realpath(dir), 'allocated child must retain its canonical spelling');
    });
  });
}

test('fix3 default symlink-to-/tmp/../tmp root is refused with zero attempted mkdir', { skip: process.platform === 'win32' && 'Unix /tmp ancestry' }, async t => {
  const sandbox = await rootSandbox(t), link = `${sandbox}/cache-link`;
  await symlink('/tmp', link);
  const unique = 'acp-fix3-never-create-' + sandbox.split('/').at(-1);
  const selected = `${link}/../tmp/${unique}`;
  const attempted: string[] = [];
  // Intercept EVERY mkdir after sandbox setup, including a wrongly normalized
  // persistent destination, so an authorized RED cannot write to /tmp at all.
  const mock = t.mock.method(fsPromises, 'mkdir', async (...args: Parameters<typeof fsPromises.mkdir>) => {
    attempted.push(String(args[0]));
    throw new Error('synthetic mkdir intercept: fixture ancestry was not refused before mkdir');
  });
  syncBuiltinESMExports();
  try {
    await withRootEnv(t, sandbox, false, async () => {
      process.env.XDG_CACHE_HOME = selected;
      let refusal: unknown;
      try { await acpTestDir(t, 'acp-fix3-'); }
      catch (error) { refusal = error; }
      assert.deepEqual(attempted, [], 'canonical /tmp ancestry must be refused before any mkdir attempt');
      assert.ok(refusal instanceof Error, 'the canonical /tmp root must be refused');
      assert.match(refusal.message, /ACP test root must be persistent and outside \/tmp/);
      await assert.rejects(lstat(`/tmp/${unique}`), { code: 'ENOENT' });
    });
  } finally { mock.mock.restore(); syncBuiltinESMExports(); }
});
test('an option label over 64 characters still reaches the hook', async t => {
  const f = await fixture(t, 'long-label'), labels: string[] = [];
  f.hooks.onPermissionRequest = async req => { labels.push(...req.options.map(o => o.label)); return { optionId: 'yes', decidedBy: 'peer_parent' }; };
  const h = await f.launch(); await eventsUntil(h, finished);
  assert.deepEqual(labels, ["Yes, and don't ask again for npm run typecheck and npm run lint commands", 'No', 'Cancel request']);
  assert.deepEqual((await f.calls()).find(c => c.id === 1001 && c.result)?.result, { outcome: { outcome: 'selected', optionId: 'yes' } });
});
for (const [scenario, thrown, code] of [
  ['unknown-option', undefined, 'acp_permission_options'], ['permission', new PermissionRefused('invalid backend option ids'), 'invalid backend option ids'],
  ['permission', new Error('Unexpected token S3CRET'), 'acp_permission_failed'],
] as const) test(`a refused permission request logs a code and none of the request: ${code}`, async t => {
  const f = await fixture(t, scenario), lines: unknown[] = [];
  f.ctx.log.warn = (msg, meta) => { lines.push([msg, meta]); };
  f.hooks.onPermissionRequest = async () => { throw thrown; };
  const h = await f.launch(); await eventsUntil(h, finished);
  assert.deepEqual((await f.calls()).find(c => c.id === 1001 && c.result)?.result, { outcome: { outcome: 'cancelled' } });
  assert.deepEqual(lines, [['acp permission request refused', { code, method: 'session/request_permission' }]]);
});

for (const how of ['cancel', 'settle'] as const) for (const stage of ['allocate', 'initialize'] as const) {
  test(`acp launch ended by ${how} during ${stage} aborts cleanly, sends no session/prompt, and clears pending mark`, async t => {
    const f = await fixture(t, stage === 'initialize' ? 'init-hold' : 'normal');
    // Keep request_timeout_ms well above until()'s timeout so exitConfirmed proves the launch abort signal stopped the child, not an RPC timeout.
    if (stage === 'initialize') f.config.request_timeout_ms = 15_000;
    const repo = join(f.dir, 'repo'); await mkdir(repo);
    let inAlloc!: () => void, allocAborted = false, releaseAlloc: (() => void) | undefined;
    const allocEntered = new Promise<void>(r => { inAlloc = r; });
    t.after(() => releaseAlloc?.());
    f.ctx.exec = async (argv, opts) => {
      if (argv.includes('rev-parse')) return { code: 0, stdout: 'deadbeef\n', stderr: '' };
      if (argv.includes('worktree')) {
        if (stage === 'allocate') {
          inAlloc();
          return new Promise((_res, rej) => {
            releaseAlloc = () => rej(new Error('cleanup'));
            if (opts.signal?.aborted) { allocAborted = true; rej(new Error('aborted')); return; }
            opts.signal?.addEventListener('abort', () => { allocAborted = true; rej(new Error('aborted')); }, { once: true });
          });
        }
        await mkdir(argv.at(-2)!, { recursive: true });
        return { code: 0, stdout: '', stderr: '' };
      }
      return { code: 0, stdout: '', stderr: '' };
    };
    const h = await daemonHarness(t, { cfg: {
      backends: [{ id: 'acp', module: 'unused', config: {} }],
      projects: { repo: { repo_root: repo, base_ref: 'base' } },
      policies: { default: { backends: ['acp'], permission_modes: ['ask'], projects: ['repo'], max_sessions: 3, max_open_sessions: 5, launches_per_hour: 30 } },
    } });
    f.ctx.now = () => new Date(h.clock.now());
    const b = await plugin.create(f.config, f.ctx);
    await h.restart({ backends: new Map([['acp', b]]) });
    const d = launchDelivery(h.clock.now(), { backend: 'acp', preset: 'fake' });
    const jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id;
    await h.push('delivery', d);
    if (stage === 'allocate') await allocEntered;
    else {
      for (let i = 0; i < 100; i++) {
        try { if ((await f.calls()).some(c => c.method === 'initialize')) break; } catch { /* wire log not created yet */ }
        await settle(20);
      }
      assert.ok((await f.calls()).some(c => c.method === 'initialize'), 'agent reached initialize');
    }
    const ctrl = message(thread, REQUESTER, how);
    if (how === 'settle') ctrl.message.metadata = { 'launch.control': 'settle' };
    else Object.assign(ctrl.message, { kind: 'job_status', job_status: { job_id: jobId, sequence: 1, state: 'cancelled' } });
    await h.push('delivery', ctrl);
    const wanted = how === 'cancel' ? 'cancelled' : 'succeeded';
    await until(() => h.statuses(jobId).some(s => s.state === wanted), `acp job ended during ${stage}`);
    if (stage === 'allocate') await until(() => allocAborted, 'allocate aborted by launch signal');
    else await until(() => {
      const raw = f.ctx.store.get('session:vl-' + jobId);
      return !!raw && JSON.parse(raw).exitConfirmed === true;
    }, 'acp child process exited on launch abort');
    await until(() => !h.inspect(l => l.job(jobId)!.reattachPending), 'pending mark cleared once exit/no-process confirmed');
    assert.equal(h.inspect(l => l.kv('launch-failure').get(jobId)), undefined, 'clean abort writes no launch-failure fence');
    await settle(60);
    let calls: Array<Record<string, any>> = [];
    try { calls = await f.calls(); } catch { /* wire log absent when spawn never happened */ }
    assert.equal(calls.filter(c => c.method === 'session/prompt').length, 0, 'no session/prompt behind recorded end');
  });
}

test('acp launch checks abort directly before sending session/prompt', async t => {
  const f = await fixture(t, 'normal');
  const ac = new AbortController();
  // Abort synchronously right after session/set_mode resolves (the 3rd RPC listener cleanup:
  // initialize, session/new, session/set_mode), directly before launch checks signal?.aborted.
  let cleanups = 0;
  const origRemove = ac.signal.removeEventListener.bind(ac.signal);
  ac.signal.removeEventListener = ((type: string, listener: EventListenerOrEventListenerObject, options?: boolean | EventListenerOptions) => {
    origRemove(type, listener, options);
    if (type === 'abort' && ++cleanups === 3) ac.abort();
  }) as typeof ac.signal.removeEventListener;
  await assert.rejects(f.backend.launch(f.spec(), f.hooks, ac.signal), LaunchAborted);
  const calls = await f.calls();
  assert.equal(calls.filter(c => c.method === 'session/set_mode').length, 1, 'session/set_mode completed before abort');
  assert.equal(calls.filter(c => c.method === 'session/prompt').length, 0, 'no session/prompt after abort');
});

test('Windows .cmd ACP launch refusal surfaces its plain text as a launch that started nothing, logs it without secrets, and marks noProcessConfirmed', async t => {
  const f = await fixture(t);
  const shim = join(f.dir, 'claude-agent-acp.cmd');
  await writeFile(shim, '@echo off\r\n');
  const logged: Array<[string, Record<string, unknown> | undefined]> = [];
  f.ctx.log.warn = (msg, meta) => { logged.push([msg, meta]); };
  const platform = Object.getOwnPropertyDescriptor(process, 'platform')!;
  t.after(() => { Object.defineProperty(process, 'platform', platform); });
  for (const [jobId, arg, pattern] of [
    ['job_cmd_nl', 'secret\nline', /claude-agent-acp\.cmd is a batch file.*line break.*Use a native \.exe/],
    ['job_cmd_big', 'secret '.repeat(1300), /too long for the batch file claude-agent-acp\.cmd.*Use a native \.exe/],
  ] as const) {
    const config: AcpConfig = { ...f.config, presets: { fake: { argv: [shim, arg], provider: 'fixture', mode_id: 'ask' } } };
    const backend = await plugin.create(config, f.ctx);
    Object.defineProperty(process, 'platform', { ...platform, value: 'win32' });
    try {
      await assert.rejects(backend.launch(f.spec({ jobId, tag: `vl-${jobId}`, branch: `launch/${jobId}` }), f.hooks), (err: unknown) =>
        err instanceof LaunchNotStarted && pattern.test(err.message) && !err.message.includes('secret'));
    } finally {
      Object.defineProperty(process, 'platform', platform);
    }
    assert.equal(await backend.findByTag(`vl-${jobId}`), null, 'refused launch has noProcessConfirmed so findByTag returns null');
    assert.deepEqual(await backend.cleanupWorkspace!({ backend: 'acp', host: 'test-host', id: '', extra: { tag: `vl-${jobId}` } }), { removed: true });
  }
  assert.equal(logged.length, 2);
  assert.ok(logged.every(([, meta]) => typeof meta?.detail === 'string' && /Use a native \.exe/.test(meta.detail) && !meta.detail.includes('secret')));
});

test('an ACP launch that the batch file refuses fails its job at once, with the reason, and leaves no mark', { skip: process.platform === 'win32' && 'Windows refusal shown on POSIX' }, async t => {
  const f = await fixture(t), shim = join(f.dir, 'agent.cmd'); await writeFile(shim, '@echo off\r\n', { mode: 0o755 }); await mkdir(join(f.dir, 'repo'));
  f.ctx.exec = async argv => { if (argv.includes('worktree')) await mkdir(argv.at(-2)!, { recursive: true }); return { code: 0, stdout: argv.includes('rev-parse') ? 'deadbeef\n' : '', stderr: '' }; };
  const h = await daemonHarness(t, { cfg: { backends: [{ id: 'acp', module: 'unused', config: {} }], projects: { repo: { repo_root: join(f.dir, 'repo'), base_ref: 'base' } },
    policies: { default: { backends: ['acp'], permission_modes: ['ask'], projects: ['repo'], max_sessions: 3, max_open_sessions: 5, launches_per_hour: 30 } } } });
  f.ctx.now = () => new Date(h.clock.now());
  const b = await plugin.create({ ...f.config, presets: { fake: { argv: [shim, 'two\nlines'], provider: 'fixture', mode_id: 'ask' } } }, f.ctx), start = b.launch.bind(b), platform = Object.getOwnPropertyDescriptor(process, 'platform')!;
  b.launch = async (...args) => { Object.defineProperty(process, 'platform', { ...platform, value: 'win32' }); try { return await start(...args); } finally { Object.defineProperty(process, 'platform', platform); } };
  await h.restart({ backends: new Map([['acp', b]]) });
  const d = launchDelivery(h.clock.now(), { backend: 'acp', preset: 'fake' }), jobId = d.message.metadata['vecnet.job_id'] as string; await h.push('delivery', d);
  await until(() => h.statuses(jobId).length === 2, 'the end of the job'); const output = h.statuses(jobId)[1].output as Record<string, unknown>;
  assert.deepEqual([h.statuses(jobId)[1].state, output.error], ['failed', 'backend_error']); assert.match(String(output.reason), /agent\.cmd is a batch file/);
  assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), false); assert.equal(h.inspect(l => l.kv('launch-failure').get(jobId)), undefined);
});
test('an ACP launch that is aborted while the batch file refuses it counts as aborted', async t => {
  const f = await fixture(t), shim = join(f.dir, 'agent.cmd'), stop = new AbortController(), save = f.ctx.store.set, platform = Object.getOwnPropertyDescriptor(process, 'platform')!; await writeFile(shim, '@echo off\r\n');
  f.ctx.store.set = (key, value) => { save(key, value); if (JSON.parse(value).phase === 'lost') stop.abort(); }; // Behind the refusal, before the launch reports it.
  const b = await plugin.create({ ...f.config, presets: { fake: { argv: [shim, 'two\nlines'], provider: 'fixture', mode_id: 'ask' } } }, f.ctx);
  Object.defineProperty(process, 'platform', { ...platform, value: 'win32' });
  try { await assert.rejects(b.launch(f.spec(), f.hooks, stop.signal), LaunchAborted); } finally { Object.defineProperty(process, 'platform', platform); }
});
test('an ACP launch says once, directly before session/prompt, that its prompt goes out', async t => {
  const f = await fixture(t), seen: string[][] = [];
  await f.launch({}, { ...f.hooks, onPromptDispatched() { seen.push(f.ctx.store.keys('sent:')); } });
  assert.deepEqual(seen, [[]]); assert.equal(f.ctx.store.keys('sent:').length, 1); // The note about the prompt is stored behind it.
});
for (const how of ['settle', 'idle clock', 'cancel'] as const) for (const restart of [false, true]) {
  if (restart && how === 'idle clock') continue; // No launcher gets an ACP session back, so nothing is idle.
  test(`ACP: the first turn ends before launch() returns${restart ? ' and the launcher dies there' : ''}, then ${how} ends the job`, async t => {
    const f = await fixture(t); await mkdir(join(f.dir, 'repo'));
    f.ctx.exec = async argv => { if (argv.includes('worktree')) await mkdir(argv.at(-2)!, { recursive: true }); return { code: 0, stdout: argv.includes('rev-parse') ? 'deadbeef\n' : '', stderr: '' }; };
    const h = await daemonHarness(t, { cfg: { backends: [{ id: 'acp', module: 'unused', config: {} }], projects: { repo: { repo_root: join(f.dir, 'repo'), base_ref: 'base' } },
      policies: { default: { backends: ['acp'], permission_modes: ['ask'], projects: ['repo'], max_sessions: 3, max_open_sessions: 5, launches_per_hour: 30 } } } });
    f.ctx.now = () => new Date(h.clock.now());
    // The fixture ends the agent of a launcher that died before it removes the directory: Windows removes none in which a process runs.
    const turnEnds = async (handle: SessionHandle) => { fixtureHandles.get(t)!.add(handle); await until(() => handle.state().kind === 'idle', 'the end of the turn'); };
    const ending = endBehindFirstTurn(h, 'acp', { make: () => plugin.create(f.config, f.ctx), input: { backend: 'acp', preset: 'fake' }, turnEnds, how, restart });
    if (!restart) { assertFirstTurnKept(await ending, how, 'Hi 🌊 there'); return; }
    const r = await ending; assert.deepEqual([r.texts, r.ends.map(e => e[0])], [[], [how === 'cancel' ? 'cancelled' : 'succeeded']]); assert.ok(r.ms < 1000, `waited ${r.ms} ms for a session that cannot come back`);
  });
}

/** An agent that ends its turn by itself directly before it reads that it is to stop. Its answer has 20 s instead of 1 s: a busy machine can be slow. */
async function endsItself(t: TestContext, scenario = 'ends-first') {
  const f = await fixture(t, scenario), { sleep } = f.ctx; f.ctx.sleep = (ms, signal) => sleep(20 * ms, signal); return f;
}
/** A job of the daemon with that agent. `speed`: so many times as fast as the real one the clock of the plugin goes on beside that of the launcher. */
async function endsFirst(t: TestContext, scenario?: string, speed = 0) {
  const f = await endsItself(t, scenario), began = Date.now(); await mkdir(join(f.dir, 'repo'));
  f.ctx.exec = async argv => { if (argv.includes('worktree')) await mkdir(argv.at(-2)!, { recursive: true }); return { code: 0, stdout: argv.includes('rev-parse') ? 'deadbeef\n' : '', stderr: '' }; };
  const h = await daemonHarness(t, { cfg: { backends: [{ id: 'acp', module: 'unused', config: {} }], projects: { repo: { repo_root: join(f.dir, 'repo'), base_ref: 'base' } },
    policies: { default: { backends: ['acp'], permission_modes: ['ask'], projects: ['repo'], max_sessions: 3, max_open_sessions: 5, launches_per_hour: 30 } } } });
  f.ctx.now = () => new Date(h.clock.now() + speed * (Date.now() - began));
  const b = await plugin.create(f.config, f.ctx), start = b.launch.bind(b), settles: string[] = [], answers: Array<Promise<unknown>> = [];
  b.launch = async (...args) => {
    const handle = await start(...args), end = handle.settle.bind(handle); fixtureHandles.get(t)!.add(handle);
    handle.settle = mode => { settles.push(mode); const answer = end(mode); answers.push(answer.catch(() => {})); return answer; };
    return handle;
  };
  await h.restart({ backends: new Map([['acp', b]]) });
  // Another process has no session, and only what the first one stored.
  const next = async () => h.restart({ backends: new Map([['acp', await plugin.create(f.config, f.ctx)]]) });
  return { f, h, settles, answers, next, job: await launched(h, { backend: 'acp', preset: 'fake' }) };
}
test('ACP: the result of a turn that ends by itself directly behind a settle is posted', async t => {
  const { h, settles, job } = await endsFirst(t), d = message(job.thread, REQUESTER, 'settle'); d.message.metadata = { 'launch.control': 'settle' };
  await h.push('delivery', d); await until(() => { h.clock.advance(250); return h.statuses(job.jobId).length > 2; }, 'the end of the job');
  const end = h.statuses(job.jobId)[2], output = end.output as Record<string, unknown>;
  assert.deepEqual([end.state, output.ended, output.turns, h.replies(job.thread).map(r => r.content.text)], ['succeeded', 'settled', 1, ['Hi 🌊 there']]);
  assert.deepEqual(settles, ['requested', 'requested']);
});
for (const when of ['during that settle', 'directly behind it', '300 ms behind it'] as const)
  test(`ACP: a settle meets a turn that ends by itself, and the launcher is stopped ${when}: the job ends with the result`, async t => {
    const { h, settles, answers, next, job } = await endsFirst(t), d = message(job.thread, REQUESTER, 'settle'); d.message.metadata = { 'launch.control': 'settle' };
    void h.push('delivery', d).catch(() => {}); await until(() => answers.length === 1, 'the settle'); if (when !== 'during that settle') await answers[0]; if (when.startsWith('300')) await settle(300);
    await h.daemon.stop(); assert.deepEqual(settles, ['requested', 'requested']); // The clock stands still.
    await next(); await until(() => h.statuses(job.jobId).length > 2, 'the end of the job');
    const end = h.statuses(job.jobId)[2], output = end.output as Record<string, unknown>;
    const texts = new Map(h.replies(job.thread).map(r => [r.idempotency_key, r.content.text])); // A stop can cut off the answer to a post, which then goes out again with its key.
    assert.deepEqual([end.state, output.ended, output.turns, [...texts.values()]], ['succeeded', 'settled', 1, ['Hi 🌊 there']]);
  });
// ACP gives the text that a turn wrote since its last note as one more note before the end of the turn: here a piece that came seconds behind the last one, or all of a turn that was running for a day.
for (const by of ['a settle, behind which the turn writes on', 'its deadline'] as const) for (const when of ['during that settle', 'directly behind it'] as const)
  test(`ACP: ${by} ends a job whose turn then ends by itself, and the launcher is stopped ${when}: the job ends with the result`, async t => {
    const late = by === 'its deadline', { h, settles, answers, next, job } = await endsFirst(t, late ? 'ends-late-0' : 'ends-late-1', late ? 0 : 40), d = message(job.thread, REQUESTER, 'settle'); d.message.metadata = { 'launch.control': 'settle' };
    if (late) h.clock.advance(h.inspect(l => l.job(job.jobId)!.deadlineAt) - h.clock.now() - 6 * 60_000); else void h.push('delivery', d).catch(() => {});
    await until(() => { if (late && !answers.length) h.clock.advance(1000); return answers.length === 1; }, 'the settle'); if (when === 'directly behind it') await answers[0];
    await h.daemon.stop(); assert.equal(settles.length, 2); await next(); await until(() => h.statuses(job.jobId).length > 2, 'the end of the job');
    const end = h.statuses(job.jobId)[2], output = end.output as Record<string, unknown>, texts = new Map(h.replies(job.thread).map(r => [r.idempotency_key, r.content.text]));
    assert.deepEqual([end.state, output.ended, output.turns, [...texts.values()]], ['succeeded', late ? 'deadline' : 'settled', 1, ['Hi 🌊 there']]);
    await until(() => h.receipts().some(r => r.state === 'processed'), 'the receipt of the launch'); assert.ok(!h.receipts().some(r => r.state === 'failed'));
  });
for (const by of ['a settle', 'its deadline', 'a settle, then a cancel that is stored'] as const)
  test(`ACP: ${by} ends a job, its turn ends by itself, and the launcher is killed before it tries again: the next one records that end`, async t => {
    const { f, h, settles, answers, next, job } = await endsFirst(t), d = message(job.thread, REQUESTER, 'settle'), row = () => h.inspect(l => l.job(job.jobId)!); d.message.metadata = { 'launch.control': 'settle' };
    if (by === 'its deadline') h.clock.advance(row().deadlineAt - h.clock.now() - 6 * 60_000); else void h.push('delivery', d).catch(() => {});
    await until(() => { if (by === 'its deadline' && !answers.length) h.clock.advance(1000); return answers.length === 1; }, 'the settle'); await answers[0];
    await until(() => h.replies(job.thread).length === 1 && h.inspect(l => l.pendingOutbox(1, Number.MAX_SAFE_INTEGER)).length === 0, 'the text noted as sent'); // The clock stands still.
    assert.deepEqual([row().state, h.statuses(job.jobId).length], ['settling', 2]); if (by.endsWith('stored')) h.inspect(l => l.kv(`lane:${job.jobId}`).set('cancel', REQUESTER));
    await next(); if (!by.endsWith('stored')) { await settle(); assert.equal(h.statuses(job.jobId).length, 2); h.clock.advance(15_000); } // Until then a cancel can wait at the hub.
    await until(() => h.statuses(job.jobId).length > 2, 'the end of the job'); for (let n = 0; n < 15; n++) { h.clock.advance(30_000); await settle(5); }
    const ends = h.statuses(job.jobId).slice(2), output = ends[0].output as Record<string, unknown>;
    assert.deepEqual([ends.length, ends[0].state, output.ended, output.turns], by.endsWith('stored') ? [1, 'cancelled', undefined, undefined] : [1, 'succeeded', by === 'a settle' ? 'settled' : 'deadline', 1]);
    assert.deepEqual([h.replies(job.thread).map(r => r.content.text), h.inspect(l => l.counts().open), settles.length], [['Hi 🌊 there'], 0, 1]);
    if (by !== 'its deadline') assert.deepEqual(h.receipts().filter(r => r.delivery_id === d.delivery_id).map(r => r.state), ['processed']);
    // Nobody has seen the agent of the killed launcher end: its session keeps its mark, its record and its workspace.
    const { reattachPending, sessionRef } = row(), left = await plugin.create(f.config, f.ctx); assert.equal(reattachPending, true);
    assert.equal(JSON.parse(f.values.get(`session:vl-${job.jobId}`)!).phase, 'live'); assert.deepEqual(await left.cleanupWorkspace!(sessionRef!), { removed: false, reason: 'session_not_settled' });
  });
test('ACP: the launcher is killed while no end of the job has begun: the job stays open until its requester decides', async t => {
  const { h, next, job } = await endsFirst(t), d = message(job.thread, REQUESTER, 'settle'); d.message.metadata = { 'launch.control': 'settle' };
  await next(); for (let n = 0; n < 12; n++) { h.clock.advance(30_000); await settle(5); }
  await until(() => h.replies(job.thread).length === 1, 'the note'); assert.match(h.replies(job.thread)[0].content.text!, /cannot resume a session/); assert.deepEqual([h.statuses(job.jobId).length, h.inspect(l => l.counts().open)], [2, 1]);
  await h.push('delivery', d); await until(() => h.statuses(job.jobId).length > 2, 'the end of the job'); assert.equal(h.statuses(job.jobId)[2].state, 'succeeded');
});
test('ACP: a cancel does not wait for the result of a turn that ends by itself directly behind it', async t => {
  const { h, settles, job } = await endsFirst(t), d = message(job.thread, REQUESTER, 'cancel');
  Object.assign(d.message, { kind: 'job_status', job_status: { job_id: job.jobId, sequence: 1, state: 'cancelled' } });
  await h.push('delivery', d); await until(() => h.statuses(job.jobId).length > 2, 'the end of the job'); // The clock stands still.
  assert.equal(h.statuses(job.jobId)[2].state, 'cancelled'); assert.deepEqual(settles, ['cancel']);
});
test('ACP: a settle is unfinished once when the turn it was to stop has a result, and never for a turn that was stopped', async t => {
  for (const mode of ['requested', 'wrapup'] as const) {
    const h = await (await endsItself(t)).launch();
    await assert.rejects(h.settle(mode), SettleUnfinished); assert.equal(h.state().kind, 'idle');
    assert.equal((await h.settle(mode)).workspaceKept, true); assert.equal(h.state().kind, 'ended');
  }
  for (const [scenario, mode] of [['hold', 'requested'], ['hold', 'cancel'], ['ends-first', 'cancel'], ['ends-first', 'lost'], ['permission', 'requested']] as const) {
    const h = await (await (scenario === 'ends-first' ? endsItself(t) : fixture(t, scenario))).launch(); await h.settle(mode); assert.equal(h.state().kind, 'ended', `${scenario} ${mode}`);
  }
});
