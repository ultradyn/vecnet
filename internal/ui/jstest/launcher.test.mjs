import test from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { buildLaunch, createLaunchRecovery, launcherChoices, launcherHostRecovery, launcherSetupCommands, launcherSetupIssue } from '../static/launcher-model.js';
import { inviteBlock, submitBody } from '../static/invite-model.js';
import { launcherSection } from '../static/launcher.js';
import { createStore } from '../static/store.js';
import { validateSchema } from '../../../connectors/launcher/src/contract/metadata.ts';

const now = Date.parse('2026-11-08T00:00:00Z');
const peer = 'peer_01JD3Q2K8M4N6P8R0T2V4X6Z8B';
const row = () => ({ credential: 'active', peer: { peer_id: peer, kind: 'launcher', presence: 'idle',
  capabilities: ['launch:codex-app-server', 'launch:t3', 'project:vecnet', 'project:../../etc', 'preset:codex-app-server/default', 'preset:t3/sol', 'mode:ask', 'mode:auto', 'mode:garbage'],
  quota: { backends: { 'codex-app-server': 'ok', t3: 'down' } } } });
const values = () => ({ project: 'vecnet', backend: 'codex-app-server', preset: 'default', mode: 'ask', title: 'Fix launcher', prompt: 'Implement and verify the launcher.', deadline: '2026-11-08T01:00:00Z' });

// Minimal DOM for the real launcher form, including its default field values.
class FormEl {
  constructor(tag) { this.tag = tag; this.attrs = {}; this.kids = []; this.on = {}; this.value = ''; }
  setAttribute(k, v) { this.attrs[k] = String(v); if (k === 'id') this.id = String(v); if (k === 'value') this.value = String(v); }
  getAttribute(k) { return this.attrs[k]; }
  addEventListener(k, fn) { this.on[k] = fn; }
  append(...xs) { this.kids.push(...xs); }
  replaceChildren(...xs) { this.kids = xs; }
}
// The real store's resources (the form reads the hub identity through one) on the test's clock.
const launchStore = hubNow => ({ ...createStore({ api: {} }), hubNow });
const formNodes = el => [el, ...(el.kids || []).flatMap(x => typeof x === 'object' ? formNodes(x) : [])];

// Exact ed88 launch-input.v1.schema.json, frozen before workspace_mode existed.
// Keep the prior closed contract intact; validate with the daemon's validator.
const legacyInputSchema = JSON.parse(String.raw`{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "$id": "launch-input.v1.schema.json",
  "type": "object",
  "properties": {
    "backend": {
      "type": "string",
      "pattern": "^[A-Za-z0-9][A-Za-z0-9._-]*$",
      "not": {
        "const": "any"
      }
    },
    "project": {
      "type": "string",
      "pattern": "^[A-Za-z0-9][A-Za-z0-9._-]*$"
    },
    "preset": {
      "type": "string",
      "minLength": 1
    },
    "permission_mode": {
      "enum": [
        "read-only",
        "ask",
        "auto",
        "full-access"
      ]
    },
    "base_ref": {
      "type": "string",
      "minLength": 1
    },
    "title": {
      "type": "string",
      "maxLength": 200
    },
    "idle": {
      "type": "object",
      "properties": {
        "wrapup_after": {
          "type": [
            "string",
            "integer"
          ],
          "pattern": "^[0-9]+(?:\\.[0-9]+)?(?:ms|s|m|h|d)$",
          "minimum": 1
        },
        "wrapup_turn": {
          "type": "boolean"
        }
      },
      "required": [],
      "additionalProperties": false
    },
    "relay_from": {
      "type": "array",
      "items": {
        "type": "string",
        "pattern": "^peer_[0-9A-HJKMNP-TV-Z]{26}$"
      }
    },
    "reply_priority": {
      "enum": [
        "wake",
        "wake_idle",
        "hold"
      ]
    },
    "deliver": {
      "type": "object",
      "properties": {
        "push_branch": {
          "type": "boolean"
        }
      },
      "required": [],
      "additionalProperties": false
    }
  },
  "required": [
    "backend",
    "project",
    "preset",
    "permission_mode"
  ],
  "additionalProperties": false
}`);

for (const accepted of [false, true]) {
  test('fix2 late original 429 preserves ' + (accepted ? 'a successful retry receipt' : 'an uncertain remounted retry'), async () => {
    const previous = globalThis.document;
    globalThis.document = { createElement: tag => new FormEl(tag) };
    const records = new Map(), sends = [], requests = [];
    const recoveryStorage = { getItem: k => records.get(k) || null, setItem: (k, v) => records.set(k, v), removeItem: k => records.delete(k) };
    const scope = { storage: recoveryStorage, origin: 'https://ordering-' + accepted + '.example', pubkey: 'ordering-hub', caller: 'operator-ordering', launcher: peer };
    const ctx = { peerId: peer, me: scope.caller, recoveryStorage, recoveryOrigin: scope.origin,
      api: { hubIdentity: async () => ({ pubkey: scope.pubkey }), send(body) {
        sends.push(JSON.stringify(body));
        return new Promise((resolve, reject) => requests.push({ resolve, reject }));
      } }, store: launchStore(() => now), setLeaveGuard() {}, nav() {} };
    let first, second, original, retry;
    const result = { thread_id: 'thr_ordering', message_id: 'msg_ordering', job_id: 'job_ordering' };
    const stored = () => [...records.entries()].find(([k]) => k.includes('.recovery.'))?.[1];
    try {
      first = launcherSection(ctx); await first.ready; first.draw(workspaceRow());
      let nodes = formNodes(first.el);
      nodes.find(x => x.id === 'launch-prompt').value = 'Never duplicate after a delayed rejection';
      original = nodes.find(x => x.tag === 'form').on.submit({ preventDefault() {} });
      assert.equal(requests.length, 1);
      const before = stored(), body = JSON.parse(sends[0]);
      first.unmount();
      second = launcherSection(ctx); await second.ready; second.draw(workspaceRow());
      nodes = formNodes(second.el);
      const button = () => nodes.find(x => x.tag === 'button' && x.attrs.type === 'submit');
      assert.equal(button().textContent, 'Retry launch');
      retry = nodes.find(x => x.tag === 'form').on.submit({ preventDefault() {} });
      assert.equal(requests.length, 2);
      assert.equal(sends[1], sends[0], 'remounted retry keeps the exact request bytes');
      if (accepted) { requests[1].resolve(result); await retry; }
      requests[0].reject(Object.assign(new Error('original attempt rate limited'), { status: 429 }));
      await original;
      if (!accepted) {
        requests[1].reject(Object.assign(new Error('accepted retry response lost'), { status: 503 }));
        await retry;
        assert.equal(stored(), before, 'late original rejection must not retire a newer uncertain attempt');
        assert.equal(button().textContent, 'Retry launch');
      } else {
        assert.equal(button().textContent, 'Open job thread');
      }
      const saved = createLaunchRecovery(scope).snapshot().value;
      assert.deepEqual(saved?.body, body, 'body, key and deadline remain original');
      assert.deepEqual(saved?.result, accepted ? result : undefined);
      const fresh = await import('../static/launcher-model.js?fix2-ordering-' + accepted);
      assert.deepEqual(fresh.createLaunchRecovery(scope).snapshot().value, saved, 'stored recovery survives reload');
    } finally {
      for (const request of requests) request.reject(Object.assign(new Error('test cleanup'), { status: 503 }));
      await Promise.allSettled([original, retry]);
      first?.unmount(); second?.unmount();
      globalThis.document = previous;
    }
  });
}

test('fix2 legacy default worktree input validates against the exact prior closed schema', () => {
  const legacy = row(); legacy.peer.capabilities.push('project:temporary');
  assert.ok(!legacy.peer.capabilities.some(x => x.startsWith('workspace:')));
  assert.equal(launcherChoices(legacy).reason, '');
  assert.equal(legacyInputSchema.additionalProperties, false);
  assert.equal(Object.hasOwn(legacyInputSchema.properties, 'workspace_mode'), false);
  for (const project of ['vecnet', 'temporary']) {
    const input = buildLaunch(legacy, { ...values(), project, workspace: 'worktree' }, 'launch-legacy-schema', now).job_request.input;
    assert.deepEqual(validateSchema(legacyInputSchema, input), [], 'legacy daemon must accept the ready form’s payload');
    assert.equal(Object.hasOwn(input, 'workspace_mode'), false);
    assert.ok(validateSchema(legacyInputSchema, { ...input, workspace_mode: 'worktree' }).length, 'the frozen schema still rejects the modern field');
    for (const workspace of ['project-root', 'temp']) {
      assert.throws(() => buildLaunch(legacy, { ...values(), project, workspace }, 'launch-legacy-schema', now), /workspace mode/);
    }
  }
});

test('fix2 legacy recovery reload renders worktree and retries byte-identical body without adding a mode', async () => {
  const previous = globalThis.document;
  globalThis.document = { createElement: tag => new FormEl(tag) };
  const body = {
    idempotency_key: 'launch-legacy-reload', recipients: [peer], kind: 'message', priority: 'wake',
    content: { text: 'Resume the original legacy operation' }, expires_at: '2026-11-09T00:00:00.000Z',
    job_request: { version: 1, job_key: 'launch-legacy-reload', operation: 'launch', instructions: 'Resume the original legacy operation',
      input: { backend: 'codex-app-server', project: 'temporary', preset: 'default', permission_mode: 'ask' } },
  };
  const scope = { origin: 'https://legacy-reload.example', pubkey: 'legacy-reload-hub', caller: 'operator-legacy', launcher: peer };
  const key = 'vecnet.ui.launcher.recovery.v1:' + JSON.stringify([scope.origin, scope.pubkey, scope.caller, scope.launcher]);
  const bytes = JSON.stringify(body), record = JSON.stringify({ v: 1, at: now, body });
  const records = new Map([[key, record]]), sent = [];
  const storage = { getItem: k => records.get(k) || null, setItem: (k, v) => records.set(k, v), removeItem: k => records.delete(k) };
  let section;
  try {
    assert.deepEqual(validateSchema(legacyInputSchema, body.job_request.input), []);
    const fresh = await import('../static/launcher-model.js?fix2-legacy-reload');
    const restored = fresh.createLaunchRecovery({ ...scope, storage });
    assert.equal(restored.snapshot().invalid, false, 'an absent workspace mode is a valid legacy record');
    assert.equal(JSON.stringify(restored.snapshot().value?.body), bytes);
    const legacy = row(); legacy.peer.capabilities.push('project:temporary');
    const initial = buildLaunch(legacy, { ...values(), project: 'temporary', workspace: 'worktree', title: '',
      prompt: body.content.text, deadline: body.expires_at }, body.idempotency_key, now);
    assert.equal(JSON.stringify(initial), bytes, 'initial wire body agrees with the restored legacy bytes');
    section = launcherSection({ peerId: peer, me: scope.caller, recoveryStorage: storage, recoveryOrigin: scope.origin,
      api: { hubIdentity: async () => ({ pubkey: scope.pubkey }), async send(value) {
        sent.push(JSON.stringify(value)); throw Object.assign(new Error('response lost'), { status: 503 });
      } }, store: launchStore(() => now), setLeaveGuard() {} });
    await section.ready; section.draw(legacy);
    const nodes = formNodes(section.el);
    assert.equal(nodes.find(x => x.id === 'launch-workspace').value, 'worktree');
    assert.equal(nodes.find(x => x.id === 'launch-project').value, 'temporary');
    assert.equal(nodes.find(x => x.id === 'launch-prompt').value, body.content.text);
    assert.equal(nodes.find(x => x.tag === 'button' && x.attrs.type === 'submit').textContent, 'Retry launch');
    await nodes.find(x => x.tag === 'form').on.submit({ preventDefault() {} });
    assert.deepEqual(sent, [bytes]);
    assert.equal(records.get(key), record, 'retry must not normalize or rewrite the legacy record');
    assert.deepEqual(validateSchema(legacyInputSchema, JSON.parse(sent[0]).job_request.input), []);
  } finally { section?.unmount(); globalThis.document = previous; }
});

test('I1 unresolved launch survives component replacement with its exact body/key/deadline', async () => {
  const previous = globalThis.document;
  globalThis.document = { createElement: tag => new FormEl(tag) };
  const records = new Map(), sent = [];
  const recoveryStorage = { getItem: k => records.get(k) || null, setItem: (k, v) => records.set(k, v), removeItem: k => records.delete(k) };
  const ctx = { peerId: peer, me: 'peer_operator', recoveryStorage, recoveryOrigin: 'https://hub.example',
    api: { hubIdentity: async () => ({ pubkey: 'public-hub-key' }), async send(body) { sent.push(structuredClone(body)); throw Object.assign(new Error('response lost'), { status: 503 }); } },
    store: launchStore(() => now), setLeaveGuard() {} };
  try {
    let section = launcherSection(ctx);
    await section.ready;
    section.draw(mixedRow());
    let nodes = formNodes(section.el);
    nodes.find(x => x.id === 'launch-prompt').value = 'Run exactly once';
    await nodes.find(x => x.tag === 'form').on.submit({ preventDefault() {} });
    section.unmount();
    section = launcherSection(ctx);
    await section.ready;
    section.draw(mixedRow());
    nodes = formNodes(section.el);
    assert.equal(nodes.find(x => x.tag === 'button' && x.attrs.type === 'submit').textContent, 'Retry launch');
    await nodes.find(x => x.tag === 'form').on.submit({ preventDefault() {} });
    assert.equal(sent.length, 2);
    assert.deepEqual(sent[1], sent[0]);
    assert.ok([...records.values()].some(v => v.includes(sent[0].idempotency_key)), 'recovery must survive a reload too');
    section.unmount();
  } finally { globalThis.document = previous; }
});

// The real store and its event loop: polls are answered one at a time.
async function identityForm(t, { origin, read, me = 'operator-identity' }) {
  const previous = globalThis.document, stop = new AbortController();
  globalThis.document = { createElement: tag => new FormEl(tag) };
  const f = { reads: 0 };
  let answer;
  const api = { hubIdentity: async () => read(++f.reads), events: () => new Promise(r => { answer = r; }) };
  const store = createStore({ api, sleep: async () => {} });
  const settle = async () => { for (let i = 0; i < 10; i++) await new Promise(r => setImmediate(r)); };
  const section = launcherSection({ peerId: peer, me, recoveryStorage: null, recoveryOrigin: origin, api, store, setLeaveGuard() {} });
  t.after(() => { stop.abort(); answer?.({ events: [] }); section.unmount(); globalThis.document = previous; });
  await section.ready;
  section.draw(mixedRow());
  store.pump(stop.signal);
  await settle();
  const nodes = formNodes(section.el);
  return Object.assign(f, {
    section, store,
    poll: async (page = {}) => { answer({ events: [], ...page }); await settle(); },
    note: () => nodes.find(x => x.id === 'launch-recovery').textContent,
    disabled: () => [nodes.find(x => x.tag === 'fieldset').disabled, nodes.find(x => x.attrs.type === 'submit').disabled],
  });
}

test('a hub identity read that fails while the hub restarts is asked again, and the form opens', async t => {
  const f = await identityForm(t, { origin: 'https://restarting.example', read: n => {
    if (n < 3) throw Object.assign(new Error('hub unreachable'), { status: 0 });
    return { pubkey: 'restarted-public-key' };
  } });
  assert.match(f.note(), /hub unreachable/);
  assert.deepEqual(f.disabled(), [true, true]);
  // An announced restart: the connection stays live, so no change of state reports it.
  const conn = [];
  await f.poll({ hub_restarting: { retry_after_ms: 1 } });
  f.store.onConn(c => conn.push(c));
  assert.deepEqual(f.disabled(), [true, true], 'the second read failed too');
  await f.poll();
  assert.deepEqual(conn, []);
  assert.equal(f.note(), '');
  assert.deepEqual(f.disabled(), [false, false]);
  await f.poll();
  assert.equal(f.reads, 3, 'one good answer is enough');
});

test('a changed hub identity stays an error and is not asked again', async t => {
  const origin = 'https://changed.example';
  createLaunchRecovery({ origin, pubkey: 'first-public-key', caller: 'operator-identity', launcher: peer });
  const f = await identityForm(t, { origin, read: () => ({ pubkey: 'second-public-key' }) });
  await f.poll(); await f.poll();
  assert.match(f.note(), /hub identity changed/);
  assert.deepEqual(f.disabled(), [true, true]);
  assert.equal(f.reads, 1);
});

test('a form that is gone stops asking for the hub identity', async t => {
  const f = await identityForm(t, { origin: 'https://gone.example', read: () => { throw Object.assign(new Error('hub unreachable'), { status: 0 }); } });
  f.section.unmount();
  const before = f.reads;
  await f.poll(); await f.poll();
  assert.equal(f.reads, before);
});

test('I4 unavailable launcher explains explicit supported Codex daemon start and host diagnostics', () => {
  const r = mixedRow(); r.peer.presence = 'blocked';
  const reason = launcherChoices(r).reason;
  assert.match(reason, /CODEX_HOME/);
  assert.match(reason, /codex app-server daemon start/);
  assert.match(reason, /launcher check/);
  assert.match(reason, /launcher status/);
  const commands = launcherHostRecovery('host-profile');
  assert.match(commands, /CODEX_HOME="\$\{CODEX_HOME:-\$HOME\/\.codex\}" codex app-server daemon start/);
  assert.match(commands, /vecnet --net 'host-profile' launcher check/);
  assert.match(commands, /vecnet --net 'host-profile' launcher status/);
});

test('I1 reload restores exact operation and isolates authenticated sender, launcher, origin and pinned hub', async () => {
  const records = new Map();
  const storage = { getItem: k => records.get(k) || null, setItem: (k, v) => records.set(k, v), removeItem: k => records.delete(k) };
  const scope = { storage, origin: 'https://reload.example', pubkey: 'reload-hub-public-key', caller: 'operator-A', launcher: peer };
  const body = buildLaunch(mixedRow(), values(), 'launch-reload', now);
  const recovery = createLaunchRecovery(scope);
  recovery.begin(body, now);
  const fresh = await import('../static/launcher-model.js?recovery-reload'); // no process-local recovery map survives
  const loaded = fresh.createLaunchRecovery(scope);
  assert.deepEqual(loaded.snapshot().value, { v: 1, at: now, body });
  for (const patch of [{ caller: 'operator-B' }, { launcher: 'peer_other' }, { origin: 'https://other.example' }]) {
    assert.equal(fresh.createLaunchRecovery({ ...scope, ...patch }).snapshot().value, null);
  }
  assert.throws(() => fresh.createLaunchRecovery({ ...scope, pubkey: 'replacement-hub' }), /hub identity changed/);
  assert.deepEqual(loaded.snapshot().value.body, body, 'identity mismatch preserves original recovery');
  assert.throws(() => loaded.begin(body, now), /previous launch/);
  loaded.resolve(body, { thread_id: 'thr_original', message_id: 'msg_original', job_id: 'job_original' });
  assert.equal(loaded.snapshot().value.result.job_id, 'job_original');
  loaded.discard();
  assert.ok(![...records.values()].some(v => v.includes('Implement and verify')), 'explicit clear removes submitted prompt');
});

test('I1 navigation during held response retains the request and a late success reconciles the remounted form', async () => {
  const previous = globalThis.document;
  globalThis.document = { createElement: tag => new FormEl(tag) };
  let finish;
  const held = new Promise(resolve => { finish = resolve; });
  const ctx = { peerId: peer, me: 'operator-held', recoveryStorage: null, recoveryOrigin: 'https://held.example',
    api: { hubIdentity: async () => ({ pubkey: 'held-public-key' }), send: () => held },
    store: launchStore(() => now), setLeaveGuard() {}, nav() { throw new Error('unmounted request navigated'); } };
  try {
    const first = launcherSection(ctx); await first.ready; first.draw(mixedRow());
    const nodes = formNodes(first.el);
    nodes.find(x => x.id === 'launch-prompt').value = 'Held request';
    const submitting = nodes.find(x => x.tag === 'form').on.submit({ preventDefault() {} });
    first.unmount();
    const second = launcherSection(ctx); await second.ready; second.draw(mixedRow());
    const button = () => formNodes(second.el).find(x => x.tag === 'button' && x.attrs.type === 'submit');
    assert.equal(button().textContent, 'Retry launch');
    finish({ thread_id: 'thr_held', message_id: 'msg_held', job_id: 'job_held' }); await submitting;
    assert.equal(button().textContent, 'Open job thread');
    second.unmount();
  } finally { globalThis.document = previous; }
});

test('I1 storage denial guards leaving/reload and discard warns that it cannot cancel an existing job', async () => {
  const previous = globalThis.document;
  globalThis.document = { createElement: tag => new FormEl(tag) };
  const events = {}, confirms = []; let guard, accept = false;
  const ctx = { peerId: peer, me: 'operator-private', recoveryOrigin: 'https://private.example',
    recoveryStorage: { getItem() { throw new Error('denied'); }, setItem() { throw new Error('denied'); }, removeItem() { throw new Error('denied'); } },
    recoveryWindow: { addEventListener: (k, f) => events[k] = f, removeEventListener: k => delete events[k], confirm: msg => { confirms.push(msg); return accept; } },
    api: { hubIdentity: async () => ({ pubkey: 'private-public-key' }), async send() { throw Object.assign(new Error('lost'), { status: 503 }); } },
    store: launchStore(() => now), setLeaveGuard: f => { guard = f; } };
  try {
    const section = launcherSection(ctx); await section.ready; section.draw(mixedRow());
    const nodes = formNodes(section.el);
    nodes.find(x => x.id === 'launch-prompt').value = 'Private recovery';
    await nodes.find(x => x.tag === 'form').on.submit({ preventDefault() {} });
    assert.match(guard(), /already be running/);
    let prevented = false; events.beforeunload({ preventDefault: () => { prevented = true; } });
    assert.equal(prevented, true);
    const discard = nodes.find(x => x.tag === 'button' && x.attrs.type === 'button');
    discard.on.click();
    assert.match(confirms[0], /does not cancel/);
    assert.match(formNodes(section.el).find(x => x.id === 'launch-recovery').textContent, /Unresolved/);
    accept = true; discard.on.click();
    assert.equal(guard(), '');
    section.unmount(); assert.equal(guard, null); assert.equal(events.beforeunload, undefined);
  } finally { globalThis.document = previous; }
});

test('I1 recovery refuses credential-shaped extra fields and never silently replaces malformed records', async () => {
  const records = new Map(), storage = { getItem: k => records.get(k) || null, setItem: (k, v) => records.set(k, v), removeItem: k => records.delete(k) };
  const scope = { storage, origin: 'https://corrupt.example', pubkey: 'corrupt-public-key', caller: 'operator-corrupt', launcher: peer };
  const body = buildLaunch(mixedRow(), values(), 'launch-corrupt', now), recovery = createLaunchRecovery(scope);
  assert.throws(() => recovery.begin({ ...body, authorization: 'must-not-store' }, now), /Invalid launch recovery/);
  assert.ok(![...records.values()].some(v => v.includes('must-not-store')));
  recovery.begin(body, now);
  const key = [...records.keys()].find(k => k.includes('.recovery.'));
  records.set(key, '{broken');
  const fresh = await import('../static/launcher-model.js?recovery-corrupt');
  const loaded = fresh.createLaunchRecovery(scope);
  assert.equal(loaded.snapshot().invalid, true);
  assert.throws(() => loaded.begin(body, now), /previous launch/);
  loaded.discard(); loaded.begin(body, now);
  assert.deepEqual(loaded.snapshot().value.body, body);
});

test('I1 expired retry window never resubmits and a rejected recovery retry keeps its original operation', async () => {
  const previous = globalThis.document;
  globalThis.document = { createElement: tag => new FormEl(tag) };
  let clock = now, sends = 0;
  const ctx = { peerId: peer, me: 'operator-expired', recoveryStorage: null, recoveryOrigin: 'https://expired.example',
    api: { hubIdentity: async () => ({ pubkey: 'expired-public-key' }), async send() { sends++; throw Object.assign(new Error('request failed'), { status: sends === 1 ? 503 : 422 }); } },
    store: launchStore(() => clock), setLeaveGuard() {} };
  try {
    const section = launcherSection(ctx); await section.ready; section.draw(mixedRow());
    const nodes = formNodes(section.el), submit = () => nodes.find(x => x.tag === 'form').on.submit({ preventDefault() {} });
    nodes.find(x => x.id === 'launch-prompt').value = 'Do not duplicate after expiry';
    await submit(); await submit();
    assert.equal(nodes.find(x => x.tag === 'button' && x.attrs.type === 'submit').textContent, 'Retry launch');
    clock += 24 * 60 * 60 * 1000;
    await submit();
    assert.equal(sends, 2, 'the hub may have expired its dedupe entry; do not replay');
    assert.match(nodes.find(x => x.attrs.role === 'alert').textContent, /safe retry window/);
    section.unmount();
  } finally { globalThis.document = previous; }
});

test('rendered default deadline gives native launch at least its 2 h 10 min admission window', () => {
  const previous = globalThis.document;
  globalThis.document = { createElement: tag => new FormEl(tag) };
  try {
    const hubNow = now + 45_000; // include minute rounding in datetime-local
    const section = launcherSection({ store: launchStore(() => hubNow) });
    section.draw(mixedRow());
    const deadline = formNodes(section.el).find(x => x.id === 'launch-deadline').value;
    const body = buildLaunch(mixedRow(), { ...values(), deadline }, 'launch-default-deadline', hubNow);
    const remaining = Date.parse(body.expires_at) - hubNow;
    const nativeAdmissionWindow = (2 * 60 + 10) * 60 * 1000;
    assert.ok(remaining >= nativeAdmissionWindow, 'native opaque settle + margin must fit before expiry');
    assert.ok(remaining <= 24 * 60 * 60 * 1000 && remaining > 24 * 60 * 60 * 1000 - 60_000,
      'default is 24 hours on the hub clock, rounded to the input’s minute precision');
  } finally { globalThis.document = previous; }
});

test('launcher discovery keeps aliases and native Codex route default; health and lifecycle gate launching', () => {
  const c = launcherChoices(row());
  assert.equal(c.reason, '');
  assert.deepEqual(c.projects, ['vecnet']);
  assert.deepEqual(c.modes, ['ask', 'auto']);
  assert.deepEqual(c.backends[0], { id: 'codex-app-server', health: 'ok', presets: ['default'], modes: ['ask', 'auto'], workspaces: ['worktree'] });
  for (const presence of ['unknown', 'offline', 'blocked']) {
    const r = row(); r.peer.presence = presence;
    assert.match(launcherChoices(r).reason, /launcher status/);
  }
  for (const modify of [r => r.disabled = true, r => r.archived_at = '2026-11-08', r => r.credential = 'none', r => r.peer.capabilities = [], r => r.peer.quota.backends['codex-app-server'] = 'degraded']) {
    const r = row(); modify(r);
    assert.ok(launcherChoices(r).reason);
    assert.throws(() => buildLaunch(r, values(), 'launch-123', now));
  }
});

function mixedRow() {
  const r = row();
  r.peer.quota.backends.t3 = 'ok';
  r.peer.capabilities.push('mode:read-only', 'mode:full-access',
    'mode:codex-app-server/read-only', 'mode:codex-app-server/ask', 'mode:codex-app-server/auto', 'mode:codex-app-server/full-access',
    'mode:t3/ask', 'mode:t3/auto', 'mode:t3/full-access');
  return r;
}

test('native and T3 permissions stay scoped at discovery and submit; global fallback is legacy only', () => {
  const r = mixedRow(), c = launcherChoices(r);
  assert.deepEqual(c.backends[0].modes, ['read-only', 'ask', 'auto', 'full-access']);
  assert.deepEqual(c.backends[1].modes, ['ask', 'auto', 'full-access']);
  assert.equal(buildLaunch(r, { ...values(), mode: 'read-only' }, 'launch-native', now).job_request.input.permission_mode, 'read-only');
  assert.throws(() => buildLaunch(r, { ...values(), backend: 't3', preset: 'sol', mode: 'read-only' }, 'launch-t3', now), /selected backend/);
  assert.equal(buildLaunch(r, { ...values(), backend: 't3', preset: 'sol' }, 'launch-t3', now).job_request.input.permission_mode, 'ask');
  r.peer.capabilities = r.peer.capabilities.filter(x => !x.startsWith('mode:t3/'));
  assert.deepEqual(launcherChoices(r).backends[1].modes, [], 'a modern peer never inherits another backend’s modes');
  r.peer.capabilities = r.peer.capabilities.filter(x => !(x.startsWith('mode:') && x.includes('/')));
  assert.deepEqual(launcherChoices(r).backends[1].modes, ['ask', 'auto', 'read-only', 'full-access'], 'legacy peers keep global fallback');
  r.peer.capabilities = r.peer.capabilities.filter(x => !['mode:ask', 'mode:auto', 'mode:read-only', 'mode:full-access'].includes(x));
  r.peer.capabilities.push('mode:t3/ask');
  assert.equal(launcherChoices(r).reason, '', 'scoped tags work without the legacy global union');
});

test('changing native to T3 refreshes rendered permissions and replaces read-only with ask', () => {
  // Minimal DOM for the real launcher form. Exercise its change listener and
  // presence refresh rather than duplicating the option selection logic.
  const previous = globalThis.document;
  globalThis.document = { createElement: tag => new FormEl(tag) };
  try {
    const section = launcherSection({ store: launchStore(() => now) });
    const r = mixedRow();
    section.draw(r);
    const nodes = formNodes(section.el), backend = nodes.find(x => x.id === 'launch-backend'), mode = nodes.find(x => x.id === 'launch-mode');
    const options = () => mode.kids.map(x => x.value);
    assert.equal(mode.value, 'ask');
    mode.value = 'read-only';
    backend.value = 't3'; backend.on.change();
    assert.deepEqual(options(), ['ask', 'auto', 'full-access']);
    assert.equal(mode.value, 'ask');
    backend.value = 'codex-app-server'; backend.on.change();
    assert.ok(options().includes('read-only'));
    mode.value = 'read-only';
    r.peer.capabilities = r.peer.capabilities.filter(x => x !== 'mode:codex-app-server/read-only');
    section.draw(r);
    assert.ok(!options().includes('read-only'), 'presence refresh removes a withdrawn backend mode');
    assert.equal(mode.value, 'ask');
  } finally { globalThis.document = previous; }
});

test('UI launch payload uses existing message API, one daemon recipient, launch job and message deadline', () => {
  const modern = row(); modern.peer.capabilities.push('workspace:codex-app-server/worktree');
  const body = buildLaunch(modern, values(), 'launch-123', now);
  assert.deepEqual(body, {
    idempotency_key: 'launch-123', recipients: [peer], kind: 'message', priority: 'wake',
    content: { text: 'Implement and verify the launcher.' }, thread_title: 'Fix launcher', expires_at: '2026-11-08T01:00:00.000Z',
    job_request: { version: 1, job_key: 'launch-123', operation: 'launch', instructions: 'Implement and verify the launcher.',
      input: { backend: 'codex-app-server', project: 'vecnet', workspace_mode: 'worktree', preset: 'default', permission_mode: 'ask', title: 'Fix launcher' } },
  });
  assert.equal('model' in body.job_request.input, false, 'existing Codex route is inherited');
  for (const patch of [{ project: '/tmp/repo' }, { project: 'other' }, { backend: 't3', preset: 'sol' }, { preset: 'unadvertised' }, { mode: 'full-access' }, { deadline: 'bad' }, { deadline: '2026-11-07' }, { prompt: '' }, { prompt: '🌍'.repeat(5000) }, { title: 'x'.repeat(201) }]) {
    assert.throws(() => buildLaunch(row(), { ...values(), ...patch }, 'launch-123', now), JSON.stringify(patch).slice(0, 100));
  }
  const changed = row(); changed.peer.capabilities = changed.peer.capabilities.filter(x => x !== 'project:vecnet');
  assert.throws(() => buildLaunch(changed, values(), 'launch-123', now), /project aliases/);
});

function workspaceRow() {
  const r = mixedRow();
  r.peer.capabilities.push('project:temporary', 'scratch:temporary', 'workspace:codex-app-server/worktree',
    'workspace:codex-app-server/project-root', 'workspace:codex-app-server/temp', 'workspace:t3/worktree');
  return r;
}

test('workspace choices use backend tags, keep legacy worktree, and hide scratch-tagged projects', () => {
  const r = workspaceRow(), c = launcherChoices(r);
  assert.deepEqual(c.projects, ['vecnet']);
  assert.equal(c.temporary, true);
  assert.deepEqual(c.backends[0].workspaces, ['worktree', 'project-root', 'temp']);
  assert.deepEqual(c.backends[1].workspaces, ['worktree']);
  assert.deepEqual(launcherChoices(row()).backends[0].workspaces, ['worktree']);
  r.peer.capabilities = r.peer.capabilities.filter(x => x !== 'project:temporary');
  assert.deepEqual(launcherChoices(r).backends[0].workspaces, ['worktree', 'project-root']);
  r.peer.capabilities = r.peer.capabilities.filter(x => !x.startsWith('workspace:t3/'));
  assert.deepEqual(launcherChoices(r).backends[1].workspaces, [], 'modern peers do not inherit another backend’s workspace modes');
});

test('workspace payload contains only an advertised alias and mode; temp routes to configured scratch alias', () => {
  const r = workspaceRow();
  for (const workspace of ['worktree', 'project-root', 'temp']) {
    const input = buildLaunch(r, { ...values(), workspace, ...(workspace === 'temp' ? { project: '' } : {}),
      path: '/untrusted/path', repo: '/untrusted/repo' }, 'launch-workspace', now).job_request.input;
    assert.equal(input.workspace_mode, workspace);
    assert.equal(input.project, workspace === 'temp' ? 'temporary' : 'vecnet');
    assert.deepEqual(Object.keys(input).sort(), ['backend', 'permission_mode', 'preset', 'project', 'title', 'workspace_mode']);
  }
  for (const patch of [{ workspace: 'project-root', backend: 't3', preset: 'sol' }, { workspace: 'temp', backend: 't3', preset: 'sol' },
    { workspace: '/tmp/custom' }, { workspace: 'worktree', project: '' }, { workspace: 'project-root', project: 'temporary' }, { project: '/tmp/custom' }]) {
    assert.throws(() => buildLaunch(r, { ...values(), ...patch }, 'launch-invalid', now));
  }
  r.peer.capabilities = r.peer.capabilities.filter(x => x !== 'project:temporary');
  assert.throws(() => buildLaunch(r, { ...values(), workspace: 'temp', project: '' }, 'launch-temp', now), /workspace mode/);
  const tempOnly = workspaceRow();
  tempOnly.peer.capabilities = tempOnly.peer.capabilities.filter(x => x !== 'project:vecnet');
  assert.equal(launcherChoices(tempOnly).reason, '');
  assert.deepEqual(launcherChoices(tempOnly).backends[0].workspaces, ['temp']);
});

test('scratch metadata preserves an ordinary temporary project and selects only an advertised scratch alias', () => {
  const r = workspaceRow();
  r.peer.capabilities = r.peer.capabilities.filter(x => x !== 'scratch:temporary');
  let c = launcherChoices(r);
  assert.deepEqual(c.projects, ['vecnet', 'temporary'], 'a legacy ordinary temporary repo remains selectable');
  assert.equal(c.scratchProject, '');
  assert.ok(!c.backends[0].workspaces.includes('temp'), 'a project name alone grants no scratch workspace');
  r.peer.capabilities.push('scratch:not-advertised', 'project:vecnet-scratch', 'scratch:vecnet-scratch');
  c = launcherChoices(r);
  assert.deepEqual(c.projects, ['vecnet', 'temporary']);
  assert.equal(c.scratchProject, 'vecnet-scratch');
  assert.equal(buildLaunch(r, { ...values(), workspace: 'temp', project: '' }, 'launch-scratch', now).job_request.input.project, 'vecnet-scratch');
  assert.equal(buildLaunch(r, { ...values(), project: 'temporary' }, 'launch-ordinary', now).job_request.input.project, 'temporary');
  assert.throws(() => buildLaunch(r, { ...values(), project: 'vecnet-scratch' }, 'launch-repo', now), /project alias/);
  r.peer.capabilities.push('project:scratch-two', 'scratch:scratch-two');
  assert.equal(launcherChoices(r).scratchProject, 'vecnet-scratch', 'the first valid scratch tag is stable');
});

test('rendered workspace controls default to worktree, map No project to temp, and refresh on backend changes', () => {
  const previous = globalThis.document;
  globalThis.document = { createElement: tag => new FormEl(tag) };
  try {
    const section = launcherSection({ store: launchStore(() => now) });
    section.draw(workspaceRow());
    const nodes = formNodes(section.el), field = id => nodes.find(x => x.id === id);
    const project = field('launch-project'), workspace = field('launch-workspace'), backend = field('launch-backend');
    assert.equal(workspace.value, 'worktree');
    assert.equal(project.value, 'vecnet');
    assert.ok(!project.kids.some(x => x.value === 'temporary'));
    assert.ok(project.kids.some(x => x.value === '' && x.textContent === 'No project'));
    project.value = ''; project.on.change();
    assert.equal(workspace.value, 'temp');
    assert.equal(project.disabled, true);
    workspace.value = 'project-root'; workspace.on.change();
    assert.equal(project.disabled, false);
    assert.equal(project.value, 'vecnet');
    backend.value = 't3'; backend.on.change();
    assert.deepEqual(workspace.kids.map(x => x.value), ['worktree']);
    assert.equal(workspace.value, 'worktree');
    assert.ok(!project.kids.some(x => x.value === ''), 'No project requires backend temp support');
    const tempOnly = workspaceRow();
    tempOnly.peer.capabilities = tempOnly.peer.capabilities.filter(x => x !== 'project:vecnet');
    section.draw(tempOnly);
    assert.equal(workspace.value, 'temp');
    assert.equal(project.value, '');
    assert.equal(project.disabled, true);
  } finally { globalThis.document = previous; }
});

test('launcher installation commands quote host paths and use the confirmed setup/install split', () => {
  const output = inviteBlock({ owner: 'Max', expires: 'tomorrow', token: 'fake-token', profile: 'launch-host', hubURL: 'https://hub.example' });
  const setup = { project: 'vecnet', repo: "/tmp/it's a repo $(false)", baseRef: 'master', source: '/tmp/vecnet checkout' };
  assert.equal(launcherSetupIssue(setup), '');
  const commands = launcherSetupCommands(output, setup);
  const lines = commands.split('\n');
  assert.equal(lines.length, 3);
  assert.match(lines[1], /launcher setup --project 'vecnet'/);
  assert.match(lines[2], /launcher install --source '\/tmp\/vecnet checkout' --write --enable --start$/);
  assert.doesNotMatch(commands, /guide|setup .*--start/);
  // A shell stub returns the arguments without executing any generated tool.
  const args = JSON.parse(execFileSync(process.platform === 'win32' ? (process.env.ProgramFiles || 'C:/Program Files') + '/Git/bin/bash.exe' : 'bash', ['-c', "vecnet() { node -p 'JSON.stringify(process.argv.slice(1))' -- \"$@\"; }; " + lines[1]], { encoding: 'utf8', env: { ...process.env, MSYS2_ARG_CONV_EXCL: '*' } }));
  assert.deepEqual(args, ['--net', 'launch-host', 'launcher', 'setup', '--project', 'vecnet', '--repo', setup.repo, '--base-ref', 'master', '--write']);
  for (const patch of [{ repo: 'relative' }, { repo: '/tmp/a\nnext' }, { project: '../../tmp' }, { source: 'relative' }, { source: '/tmp/a\nnext' }, { source: '/tmp/a\u0000next' }, { baseRef: '' }]) {
    assert.ok(launcherSetupIssue({ ...setup, ...patch }));
  }
  assert.throws(() => launcherSetupCommands('missing', setup), /enrolment/);
});

test('normal launcher setup accepts no custom source and installs managed runtime assets', () => {
  const output = inviteBlock({ owner: 'Max', expires: 'tomorrow', token: 'fake-token', profile: 'launch-host', hubURL: 'https://hub.example' });
  for (const source of ['', undefined]) {
    const setup = { project: 'vecnet', repo: '/host/repo', baseRef: 'master', source };
    assert.equal(launcherSetupIssue(setup), '');
    const commands = launcherSetupCommands(output, setup);
    assert.equal(commands.split('\n')[2], "vecnet --net 'launch-host' launcher install --write --enable --start");
    assert.doesNotMatch(commands, /--source/);
  }
});

test('optional custom launcher source remains an exact shell-quoted pin', () => {
  const output = inviteBlock({ owner: 'Max', expires: 'tomorrow', token: 'fake-token', profile: 'launch-host', hubURL: 'https://hub.example' });
  const setup = { project: 'vecnet', repo: '/host/repo', baseRef: 'master', source: "/host/it's a checkout $(false)" };
  const install = launcherSetupCommands(output, setup).split('\n')[2];
  const args = JSON.parse(execFileSync(process.platform === 'win32' ? (process.env.ProgramFiles || 'C:/Program Files') + '/Git/bin/bash.exe' : 'bash', ['-c', "vecnet() { node -p 'JSON.stringify(process.argv.slice(1))' -- \"$@\"; }; " + install], { encoding: 'utf8', env: { ...process.env, MSYS2_ARG_CONV_EXCL: '*' } }));
  assert.deepEqual(args, ['--net', 'launch-host', 'launcher', 'install', '--source', setup.source, '--write', '--enable', '--start']);
});

test('host setup inputs never become onboarding API fields', () => {
  const spec = { kind: 'launcher', spec_version: 1, submit_action: 'invite', fields: [{ name: 'name', type: 'string', required: true }] };
  const body = submitBody(spec, { name: 'launcher', launcher_setup: { repo: '/host/private', source: '/host/checkout' } }, 'request-1');
  assert.deepEqual(body.inputs, { name: 'launcher' });
});

test('Windows launcher setup uses absolute drive paths and literal PowerShell quoting', () => {
  const output=inviteBlock({owner:'Max',expires:'tomorrow',token:'fake-token',profile:'windows-host',hubURL:'https://hub.example'});
  const repo=String.raw`C:\Users\Max\it's a repo $(never-run)`;
  const source=String.raw`D:\vecnet checkout`;
  const values={project:'vecnet',repo,baseRef:'master',source};
  assert.equal(launcherSetupIssue(values),'');
  const lines=launcherSetupCommands(output,values).split('\n');
  assert.equal(lines[0],"'fake-token' | vecnet enrol --hub https://hub.example --token - --profile windows-host");
  assert.ok(lines[1].includes("--repo 'C:\\Users\\Max\\it''s a repo $(never-run)'"));
  assert.ok(lines[2].includes("--source 'D:\\vecnet checkout'"));
  assert.notEqual(launcherSetupIssue({...values,repo:'C:relative'}),'');
});
