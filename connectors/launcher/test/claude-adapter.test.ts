import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import type { ChildProcess } from 'node:child_process';
import { EventEmitter } from 'node:events';
import { randomUUID } from 'node:crypto';
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { PassThrough } from 'node:stream';
import { test } from 'node:test';
import type { TestContext } from 'node:test';
import type { KeyValue } from '../src/backend.ts';
import { fakeClock, memoryLog } from '../../hub-client/testing/fixtures.ts';
import type { Log } from '../../hub-client/src/ports.ts';
import { createClaudeDeliveryAdapter, claudeDeliveryCanaryAllowed, claudeInboxArgs, claudeDeliverArgs, spawnClaudeDeliver, spawnClaudeInbox, CLAUDE_PENDING_LIMIT } from '../src/delivery/claude-adapter.ts';
import type { ClaudeCandidatePage, ClaudeClaimRecord, ClaudeDeliveryAdapterDeps, ClaudeDeliveryFrame, ClaudeDeliveryScopeCoordinates, DeliverExit, DeliverResult } from '../src/delivery/claude-adapter.ts';
import { createWatchPool } from '../src/delivery/watch-pool.ts';
import type { WatchPool, WatchRequest, WakeEvent, WatchEnd } from '../src/delivery/watch-pool.ts';

// Task 7 (claude delivery chain): the hosted native pointer-delivery adapter.
// Every test drives the adapter through injected fakes only: no hub, no CLI
// child, no socket. The transport is a recording fake; the claim ledger is an
// in-memory kv. The one real invariant under test everywhere: exit 0 is
// write-completed and never presentation proof, and nothing ever acks.

const KEY = 'ab'.repeat(32), GEN = '01'.repeat(16), OTHER_GEN = '02'.repeat(16);
const THREAD = 'thr_01ARZ3NDEKTSV4RRFFQ69G5FAV';
// The binding config must satisfy claudeConfigPathValid on every platform
// the suite may run (or be faked) on: drive-absolute on win32, POSIX-absolute
// elsewhere. Every derived path follows the same rule.
const BIND_CONFIG = process.platform === 'win32' ? 'C:\\bind\\config.toml' : '/bind/config.toml';
const MOVED_CONFIG = process.platform === 'win32' ? 'C:\\bind\\moved.toml' : '/bind/moved.toml';
const HUB_PIN = 'ed25519:IVL40Zt5HSRFMkLhXy6rbLfP-ntqXtMAl5YOBpiB2xI';

function memoryKv() {
  const map = new Map<string, string>();
  const kv: KeyValue = {
    get: k => map.get(k),
    set: (k, v) => { map.set(k, v); },
    delete: k => { map.delete(k); },
    keys: (p = '') => [...map.keys()].filter(k => k.startsWith(p)).sort(), // As the ledger gives them.
  };
  return {
    kv,
    raw: map,
    claims: () => [...map.keys()].filter(k => k.startsWith('claude-claims:claim:'))
      .map(k => JSON.parse(map.get(k)!) as ClaudeClaimRecord),
    claim: (deliveryId: string) => {
      const raw = map.get('claude-claims:claim:' + deliveryId);
      return raw === undefined ? undefined : JSON.parse(raw) as ClaudeClaimRecord;
    },
    scope: (key: string) => {
      const raw = map.get('claude-claims:scope:' + key);
      return raw === undefined ? undefined : JSON.parse(raw) as Record<string, unknown>;
    },
  };
}

type PoolRecording = {
  requests: WatchRequest[];
  notify(scope: string, event: WakeEvent): void;
  end(scope: string, end: WatchEnd): void;
  /** Subscriptions not yet released. */
  active(): number;
};
function fakePool() {
  const requests: WatchRequest[] = [];
  const subs = new Map<string, { notify: (e: WakeEvent) => void; stopped: (e: WatchEnd) => void }>();
  const live = new Set<object>(); // One token per unreleased subscription.
  const pool: WatchPool = {
    subscribe(request, notify, stopped) {
      requests.push(request);
      const entry = { notify, stopped };
      subs.set(request.scope.scope, entry);
      live.add(entry);
      return () => {
        live.delete(entry);
        if (subs.get(request.scope.scope) === entry) subs.delete(request.scope.scope);
      };
    },
    async close() { /* nothing owned */ },
  };
  const recording: PoolRecording = {
    requests,
    notify: (scope, event) => { const s = subs.get(scope); if (s) s.notify(event); },
    end: (scope, end) => { const s = subs.get(scope); if (s) s.stopped(end); },
    active: () => live.size,
  };
  return { pool, recording };
}

function admittedRow(over: Record<string, unknown> = {}) {
  return {
    binding_key: KEY, generation: GEN, state: 'registered',
    admission: { live: true, policy: true, version_qualified: true, canary: true, witness: true },
    scope: { profile: 'p', config: BIND_CONFIG, hub_identity: HUB_PIN, hub_endpoint: 'https://hub.example', caller: 'peer_A', recipient: 'peer_A' },
    ...over,
  };
}

/** 26-digit pseudo-ULID: digits are valid Crockford, so ids match the
 * adapter's strict shapes. */
function ulid(n: number): string { return ('00000000000000000000000000' + String(n)).slice(-26); }

function deliveryEvent(cursor: string, n: number, over: Record<string, unknown> = {}) {
  return {
    cursor, type: 'delivery', deliveryId: 'dly_' + ulid(n), messageId: 'msg_' + ulid(n), threadId: THREAD,
    priority: 'wake', kind: 'message', ...over,
  };
}

interface Fixture {
  adapter: ReturnType<typeof createClaudeDeliveryAdapter>;
  kv: ReturnType<typeof memoryKv>;
  pool: ReturnType<typeof fakePool>;
  log: ReturnType<typeof memoryLog>;
  clock: ReturnType<typeof fakeClock>;
  transportCalls: ClaudeDeliveryFrame[];
  setSnapshot(bindings: unknown[]): void;
  setSnapshotUnavailable(): void;
  setPages(pages: ClaudeCandidatePage[]): void;
  setExit(exit: DeliverExit): void;
}

/** Most tests exercise staging on an already-running adapter: every
 * admission (including the first pass of this process) baselines at head,
 * so the fixture seeds a progress record at `e1.0`, its candidate source
 * answers every `head` read with an empty page at `e1.0`, and the first
 * (establishing) pass stages nothing. A test's pages are served to the
 * reads after it: trigger one with a wake through the pool or the reload
 * tick. `{ baselined: false }` starts from no record for tests that drive
 * the baseline reads themselves. */
function fixture(t: TestContext, deps: Partial<ClaudeDeliveryAdapterDeps> = {}, opts: { baselined?: boolean } = {}): Fixture {
  const clock = fakeClock(1000), log = memoryLog(), store = memoryKv();
  if (opts.baselined !== false) {
    store.kv.set('claude-claims:scope:' + KEY, JSON.stringify({ v: 1, generation: GEN, cursor: 'e1.0', blockedPendingLimit: false, updatedAt: 1000 }));
  }
  const { pool, recording } = fakePool();
  const transportCalls: ClaudeDeliveryFrame[] = [];
  let exit: DeliverExit = 0;
  let snapshot: unknown = { version: 1, bindings: [admittedRow()] };
  // The adapter re-validates every row; the fixture's raw shape is the point.
  let pages: ClaudeCandidatePage[] = [];
  const fixtureCandidates = async (_c: ClaudeDeliveryScopeCoordinates, cursor: string | undefined): Promise<ClaudeCandidatePage> =>
    cursor === 'head' ? { events: [], nextCursor: 'e1.0' } : pages.shift() ?? { events: [] };
  const adapter = createClaudeDeliveryAdapter({
    pool, clock, log, kv: store.kv, env: { HOME: '/nonexistent', VECNET_BIN: '/nonexistent/vecnet' },
    fetchSnapshot: async () => snapshot as import('../src/delivery/claude-status.ts').ClaudeSnapshot,
    fetchCandidates: fixtureCandidates,
    transport: async frame => { transportCalls.push(frame); return exit; },
    fetchAckWindow: async () => undefined, // No observation unless a test supplies one.
    ...deps,
  });
  t.after(() => adapter.stop());
  return {
    adapter, kv: store, pool: { pool, recording }, log, clock, transportCalls,
    setSnapshot: bindings => { snapshot = { version: 1, bindings }; },
    setSnapshotUnavailable: () => { snapshot = undefined; },
    setPages: next => { pages = next; },
    setExit: value => { exit = value; },
  };
}

async function settle(ms = 20): Promise<void> { await new Promise(resolve => setTimeout(resolve, ms)); }

test('admission gating: non-live and non-qualified bindings never reach the transport', async t => {
  const f = fixture(t);
  f.setSnapshot([
    admittedRow({ binding_key: 'cd'.repeat(32), admission: { live: false, policy: true, version_qualified: true, canary: true } }),
    admittedRow({ binding_key: 'ce'.repeat(32), admission: { live: true, policy: false, version_qualified: true, canary: true } }),
    admittedRow({ binding_key: 'cf'.repeat(32), admission: { live: true, policy: true, version_qualified: false, canary: true } }),
    admittedRow({ binding_key: 'aa'.repeat(32), state: 'opted_out' }),
  ]);
  f.adapter.start();
  await settle();
  assert.equal(f.pool.recording.requests.length, 0, 'no watch may be opened for a non-admitted scope');
  assert.equal(f.transportCalls.length, 0);
  // A wake delivered straight through the pool must still reach nothing.
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  f.clock.advance(5000);
  await settle();
  assert.equal(f.transportCalls.length, 0, 'a wake for a non-admitted scope never reaches the transport');
});

test('an admitted binding subscribes one exclusive watch and delivers a wake pointer once', async t => {
  const f = fixture(t);
  f.setPages([{ events: [deliveryEvent('e1.1', 1)] }]);
  f.adapter.start();
  await settle(); // The first pass of this process only establishes the baseline.
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  assert.equal(f.pool.recording.requests.length, 1, 'exactly one exclusive watch per admitted scope');
  const request = f.pool.recording.requests[0];
  assert.equal(request.scope.scope, 'exclusive:claude:' + KEY);
  assert.equal(request.revision, GEN);
  assert.deepEqual(f.transportCalls.map(c => [c.bindingKey, c.generation, c.threadId]), [[KEY, GEN, THREAD]]);
  const claim = f.kv.claim('dly_' + ulid(1))!;
  assert.equal(claim.state, 'released');
  assert.equal(claim.disposition, 'attempted', 'exit 0 is a completed write, never presentation proof');
  assert.notEqual(claim.hubAckObserved, true, 'no hub acknowledgement is ever inferred');
  assert.match(f.kv.scope(KEY)!.cursor as string, /e1\.1/);
});

test('the attempting state is durably persisted before the transport is invoked', async t => {
  // The write-ordering pin: at the moment the transport runs, the canonical
  // kv row for the delivery under attempt must already say `attempting`.
  // Reading the ledger inside the injected transport fake is the only place
  // this is observable; a reorder (transport first, persist later) would see
  // `reserved` here instead.
  const observed: Array<string | undefined> = [];
  const f = fixture(t, {
    transport: async frame => {
      const claim = f.kv.claims().find(c => c.msgId === frame.msgId);
      observed.push(claim?.state);
      return 0;
    },
  });
  f.setPages([{ events: [deliveryEvent('e1.1', 1)] }]);
  f.adapter.start();
  await settle(); // Baseline-only first pass.
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  assert.deepEqual(observed, ['attempting'], 'the durable claim must say attempting before any byte can leave');
  assert.equal(f.kv.claim('dly_' + ulid(1))!.state, 'released', 'the attempt still settles its disposition');
});

test('the claim lifecycle is logged: admission, reserved, attempting, disposition', async t => {
  // The daemon's stderr log is the operator-facing proof chain for a native
  // delivery; every durable transition emits one opaque line (task 9). A
  // hold marker logs its inbox-only quarantine, a wake logs the reserved and
  // attempting commitments and the helper's exit disposition.
  const f = fixture(t);
  f.setPages([{ events: [deliveryEvent('e1.1', 1, { priority: 'hold' }), deliveryEvent('e1.2', 2)] }]);
  f.adapter.start();
  await settle(); // Baseline-only first pass.
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  const msgs = f.log.entries.map(e => e.msg);
  const at = (needle: string) => msgs.indexOf(needle);
  const admitted = at('claude_delivery_scope_admitted');
  const held = at('claude_delivery_claim_held');
  const reserved = at('claude_delivery_claim_reserved');
  const attempting = at('claude_delivery_claim_attempting');
  const disposition = at('claude_delivery_disposition');
  assert.ok(admitted >= 0, 'the admitted scope is logged once per generation');
  assert.ok(held >= 0, 'an inbox-only hold is logged as quarantined');
  assert.ok(reserved > admitted && attempting > reserved && disposition > attempting, 'the wake chain is logged in commit order');
  const heldMeta = f.log.entries.find(e => e.msg === 'claude_delivery_claim_held')!.meta as Record<string, unknown>;
  assert.equal(heldMeta.deliveryId, 'dly_' + ulid(1));
  assert.equal(heldMeta.reason, 'inbox_only');
  const dispo = f.log.entries.find(e => e.msg === 'claude_delivery_disposition')!.meta as Record<string, unknown>;
  assert.equal(dispo.deliveryId, 'dly_' + ulid(2));
  assert.equal(dispo.state, 'released');
  assert.equal(dispo.disposition, 'attempted');
  assert.equal(dispo.exit, 0, 'the helper exit code is part of the chain');
  for (const entry of f.log.entries) {
    const meta = JSON.stringify(entry.meta ?? {});
    assert.ok(!/hello|body|secret/i.test(meta), 'log lines never carry message bodies or credentials');
  }
});

test('hold is never transported and never acked', async t => {
  const f = fixture(t);
  f.setPages([{ events: [deliveryEvent('e1.1', 1, { priority: 'hold' })] }]);
  f.adapter.start();
  await settle(); // Baseline-only first pass.
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  assert.equal(f.transportCalls.length, 0, 'hold is inbox-only for the native adapter');
  const claim = f.kv.claim('dly_' + ulid(1))!;
  assert.equal(claim.state, 'held');
  assert.equal(claim.disposition, 'held');
  assert.equal(claim.dispositionReason, 'inbox_only');
  assert.notEqual(claim.hubAckObserved, true);
  // The staging checkpoint advanced past the hold without any acknowledgement.
  assert.match(f.kv.scope(KEY)!.cursor as string, /e1\.1/);
});

test('wake_idle stays on the legacy path: staged past, never transported', async t => {
  const f = fixture(t);
  f.setPages([{ events: [deliveryEvent('e1.1', 1, { priority: 'wake_idle' })] }]);
  f.adapter.start();
  await settle(); // Baseline-only first pass.
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  assert.equal(f.transportCalls.length, 0, 'wake_idle is never silently degraded to a native wake');
  assert.equal(f.kv.claims().length, 0, 'wake_idle leaves no native reservation');
});

function seededClaim(over: Partial<ClaudeClaimRecord>): ClaudeClaimRecord {
  return {
    v: 1, deliveryId: 'dly_seeded', messageId: 'msg_' + ulid(90), threadId: THREAD, msgId: 'n'.repeat(26),
    scope: KEY, generation: GEN, cursor: 'e1.0', predecessor: '', priority: 'wake',
    state: 'reserved', attemptId: 'a'.repeat(32), createdAt: 500, updatedAt: 500,
    ...over,
  } as ClaudeClaimRecord;
}

test('a reserved claim from a crashed or stopped run is released fenced on the rebaseline pass, never sent', async t => {
  const f = fixture(t);
  f.kv.kv.set('claude-claims:claim:dly_seeded', JSON.stringify(seededClaim({})));
  f.adapter.start();
  await settle();
  assert.equal(f.transportCalls.length, 0, 'a reserved claim from before the gap never reaches the transport');
  const claim = f.kv.claim('dly_seeded')!;
  assert.deepEqual([claim.state, claim.disposition, claim.dispositionReason], ['released', 'released', 'fenced_scope_not_admitted']);
});

test('a reserved claim in a scope this process already established is rescheduled with the current owner', async t => {
  const f = fixture(t);
  f.adapter.start();
  await settle(); // Baseline-only first pass establishes the scope.
  f.kv.kv.set('claude-claims:claim:dly_seeded', JSON.stringify(seededClaim({})));
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  const rescheduled = f.transportCalls.filter(call => call.msgId !== 'n'.repeat(26));
  assert.ok(rescheduled.length >= 1, 'an established scope reschedules its reserved claim');
  const claim = f.kv.claim('dly_seeded')!;
  assert.equal(claim.state, 'released');
  assert.equal(claim.disposition, 'attempted');
});

test('a reserved claim from a rotated generation is released fenced without any write', async t => {
  const f = fixture(t);
  f.kv.kv.set('claude-claims:claim:dly_seeded', JSON.stringify(seededClaim({ generation: OTHER_GEN })));
  f.adapter.start();
  await settle();
  assert.equal(f.transportCalls.length, 0, 'a fenced claim never reaches the transport');
  const claim = f.kv.claim('dly_seeded')!;
  assert.equal(claim.state, 'released');
  assert.equal(claim.dispositionReason, 'fenced_generation_changed');
});

test('a reserved claim for a vanished scope is released fenced without a write', async t => {
  const f = fixture(t);
  f.kv.kv.set('claude-claims:claim:dly_seeded', JSON.stringify(seededClaim({ scope: 'dd'.repeat(32) })));
  f.adapter.start();
  await settle();
  assert.equal(f.transportCalls.length, 0);
  const claim = f.kv.claim('dly_seeded')!;
  assert.deepEqual([claim.state, claim.disposition, claim.dispositionReason], ['released', 'released', 'fenced_scope_not_admitted']);
});

test('an attempting claim from a crashed run surfaces uncertain and is never resent', async t => {
  const f = fixture(t);
  f.kv.kv.set('claude-claims:claim:dly_seeded', JSON.stringify(seededClaim({ state: 'attempting' })));
  f.setPages([{ events: [deliveryEvent('e1.9', 9)] }]);
  f.adapter.start();
  await settle(); // Baseline-only first pass: the crashed claim turns uncertain.
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  assert.equal(f.transportCalls.length, 1, 'only the new message is attempted, never the crashed one');
  assert.deepEqual(f.transportCalls.map(c => c.threadId), [THREAD]);
  const claim = f.kv.claim('dly_seeded')!;
  assert.equal(claim.state, 'uncertain');
  assert.equal(claim.dispositionReason, 'restart_may_have_written');
  assert.equal(claim.attemptId, 'a'.repeat(32), 'the crashed attempt identity is retained for the operator');
});

test('transport exit 3 records refused; exit 4 records uncertain', async t => {
  const refused = fixture(t);
  refused.setPages([{ events: [deliveryEvent('e1.1', 1)] }]);
  refused.setExit(3);
  refused.adapter.start();
  await settle(); // Baseline-only first pass.
  refused.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  const refusedClaim = refused.kv.claim('dly_' + ulid(1))!;
  assert.equal(refusedClaim.state, 'refused');
  assert.equal(refusedClaim.dispositionReason, 'connect_refused_or_timeout');
  assert.notEqual(refusedClaim.hubAckObserved, true, 'a refusal is never acked either');

  const uncertain = fixture(t);
  uncertain.setPages([{ events: [deliveryEvent('e1.1', 1)] }]);
  uncertain.setExit(4);
  uncertain.adapter.start();
  await settle(); // Baseline-only first pass.
  uncertain.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  const uncertainClaim = uncertain.kv.claim('dly_' + ulid(1))!;
  assert.equal(uncertainClaim.state, 'uncertain');
  assert.equal(uncertainClaim.dispositionReason, 'write_failed_or_outcome_unknown');
  // An uncertain claim from this same run is never retried by a later wake.
  uncertain.setPages([{ events: [] }]);
  uncertain.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  uncertain.clock.advance(5000);
  await settle();
  assert.equal(uncertain.transportCalls.length, 1, 'no automatic second promotion of an uncertain attempt');
});

test('a transport rejection fails closed to uncertain', async t => {
  const f = fixture(t, {
    transport: async () => { throw new Error('child lost'); },
  });
  f.setPages([{ events: [deliveryEvent('e1.1', 1)] }]);
  f.adapter.start();
  await settle(); // Baseline-only first pass.
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  const claim = f.kv.claim('dly_' + ulid(1))!;
  assert.equal(claim.state, 'uncertain');
  assert.equal(claim.dispositionReason, 'transport_outcome_unknown');
});

test('a later wake after a quarantined hold delivers the new message and keeps the old tombstone', async t => {
  const f = fixture(t);
  f.setPages([{ events: [deliveryEvent('e1.1', 1, { priority: 'hold' })] }]);
  f.adapter.start();
  await settle(); // Baseline-only first pass.
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  assert.equal(f.kv.claim('dly_' + ulid(1))!.state, 'held');

  f.setPages([{ events: [deliveryEvent('e1.2', 2)] }]);
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  f.clock.advance(5000);
  await settle();
  assert.equal(f.transportCalls.length, 1, 'the new wake is delivered independently of the quarantined hold');
  assert.equal(f.kv.claim('dly_' + ulid(2))!.disposition, 'attempted');
  const held = f.kv.claim('dly_' + ulid(1))!;
  assert.equal(held.state, 'held', 'the hold tombstone stays visible');
  assert.notEqual(held.hubAckObserved, true, 'the hold was never implicitly acknowledged');
});

test('the 129th unresolved reservation blocks with blocked_pending_limit and no send', async t => {
  const f = fixture(t);
  for (let i = 0; i < 128; i++) {
    const record = seededClaim({
      deliveryId: 'dly_pending_' + i, messageId: 'msg_' + ulid(100 + i), state: 'uncertain',
      disposition: 'uncertain', dispositionReason: 'write_failed_or_partial',
    });
    f.kv.kv.set('claude-claims:claim:' + record.deliveryId, JSON.stringify(record));
  }
  f.setPages([{ events: [deliveryEvent('e1.1', 1)] }]);
  f.adapter.start();
  await settle(); // Baseline-only first pass.
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  assert.equal(f.transportCalls.length, 0, 'a reached cap blocks additional native sends');
  assert.equal(f.kv.claim('dly_' + ulid(1)), undefined, 'the blocked candidate leaves no reservation');
  assert.equal(f.kv.scope(KEY)!.blockedPendingLimit, true);
  assert.ok(f.log.entries.some(e => e.msg === 'claude_delivery_blocked_pending_limit'));
  assert.notEqual(f.kv.scope(KEY)!.cursor, 'e1.1', 'the blocked event stays staged for a later pass');
});

test('tombstones survive repeated reconcile until a confirmed hub ack', async t => {
  const f = fixture(t);
  f.setPages([{ events: [deliveryEvent('e1.1', 1, { priority: 'hold' })] }]);
  f.adapter.start();
  await settle(); // Baseline-only first pass.
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle(); // Stages the hold.
  f.setPages([{ events: [deliveryEvent('e1.2', 2)] }]);
  f.clock.advance(10_000); await settle();   // periodic refresh pass
  f.setExit(3);
  f.setPages([{ events: [deliveryEvent('e1.3', 3)] }]);
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  f.clock.advance(5000); await settle();
  f.setPages([]);
  for (let pass = 0; pass < 3; pass++) { f.clock.advance(10_000); await settle(); }

  const states = new Map(f.kv.claims().map(c => [c.deliveryId, c.state]));
  assert.deepEqual([...states.entries()].sort(), [['dly_' + ulid(1), 'held'], ['dly_' + ulid(2), 'released'], ['dly_' + ulid(3), 'refused']]);
  for (const claim of f.kv.claims()) assert.notEqual(claim.hubAckObserved, true, 'no hub ack is ever inferred');
});

test('a confirmed hub ack retires the tombstone; without one it survives', async t => {
  const f = fixture(t);
  f.kv.kv.set('claude-claims:claim:dly_acked', JSON.stringify(seededClaim({
    deliveryId: 'dly_acked', messageId: 'msg_' + ulid(80), state: 'released',
    disposition: 'attempted', dispositionReason: 'write_completed_no_presentation_proof',
    hubAckObserved: true,
  })));
  f.kv.kv.set('claude-claims:claim:dly_plain', JSON.stringify(seededClaim({
    deliveryId: 'dly_plain', state: 'refused', disposition: 'refused',
    dispositionReason: 'connect_refused_or_timeout', hubAckObserved: false,
  })));
  f.adapter.start();
  await settle();
  assert.equal(f.kv.claim('dly_acked'), undefined, 'a confirmed hub ack observation retires the tombstone at reconcile');
  assert.notEqual(f.kv.claim('dly_plain'), undefined, 'without a confirmed ack the tombstone survives (fail closed)');
});

test('stop fences new work and drains an in-flight transport', async t => {
  let released!: (value: DeliverExit) => void;
  const release = new Promise<DeliverExit>(resolve => { released = resolve; });
  let seen = 0;
  const f = fixture(t, {
    transport: async frame => { seen++; f.transportCalls.push(frame); return release; },
  });
  f.setPages([{ events: [deliveryEvent('e1.1', 1)] }]);
  f.adapter.start();
  await settle(); // Baseline-only first pass.
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  assert.equal(seen, 1);

  const stopped = f.adapter.stop();
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  f.setPages([{ events: [deliveryEvent('e1.2', 2)] }]);
  f.clock.advance(5000);
  await settle(10);
  assert.equal(seen, 1, 'a wake after stop never starts another attempt');
  released(0);
  await stopped;
  assert.equal(f.kv.claim('dly_' + ulid(1))!.disposition, 'attempted', 'the drained attempt settles its disposition');
  await f.adapter.stop();
});

test('an unknown or corrupt inbox event stalls the window instead of being skipped', async t => {
  const f = fixture(t);
  f.setPages([{ events: [
    deliveryEvent('e1.1', 1),
    deliveryEvent('e1.2', 2, { priority: 'flash' }),
    deliveryEvent('e1.3', 3),
  ] }]);
  f.adapter.start();
  await settle(); // Baseline-only first pass.
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  assert.equal(f.transportCalls.length, 1, 'events before the unknown one are delivered in order');
  assert.equal(f.kv.claim('dly_' + ulid(3)), undefined, 'nothing past the unknown event is staged');
  assert.notEqual(f.kv.scope(KEY)!.cursor, 'e1.3', 'the checkpoint does not advance past an unknown event');
});

test('non-message kinds and non-delivery events never become native instructions', async t => {
  const f = fixture(t);
  f.setPages([{ events: [
    { cursor: 'e1.0', type: 'receipt', deliveryId: '', messageId: '', threadId: '', priority: '', kind: '' },
    deliveryEvent('e1.1', 1, { kind: 'approval_request' }),
    deliveryEvent('e1.2', 2),
  ] }]);
  f.adapter.start();
  await settle(); // Baseline-only first pass.
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  assert.deepEqual(f.transportCalls.map(c => c.threadId), [THREAD], 'only the ordinary message is delivered');
  assert.equal(f.kv.claims().length, 1);
});

test('child argument builders carry no ack, no display proof and no raw endpoint coordinates', () => {
  const inbox = claudeInboxArgs({ profile: 'p', config: BIND_CONFIG, hubEndpoint: 'https://hub.example', caller: 'peer_A', recipient: 'peer_A' }, 'e1.4');
  assert.deepEqual(inbox, ['--net', 'p', 'inbox', '--json', '--limit', '32', '--no-display-proof', '--since', 'e1.4']);
  const fresh = claudeInboxArgs({ profile: 'p', as: 'peer_B', config: BIND_CONFIG, hubEndpoint: 'https://hub.example', caller: 'peer_A', recipient: 'peer_B' }, undefined);
  assert.deepEqual(fresh, ['--net', 'p', '--as', 'peer_B', 'inbox', '--json', '--limit', '32', '--no-display-proof']);
  const deliver = claudeDeliverArgs({ bindingKey: KEY, generation: GEN, msgId: 'n'.repeat(26), threadId: THREAD, messageId: 'msg_01E8YQZ5N8W3C4R6T7A9A2B4CD' });
  assert.deepEqual(deliver, ['claude', 'deliver', '--binding-key', KEY, '--expect-generation', GEN,
    '--msg-id', 'n'.repeat(26), '--thread-id', THREAD, '--message-id', 'msg_01E8YQZ5N8W3C4R6T7A9A2B4CD']);
});

test('the canary env var is a kill switch only: =0 refuses, nothing else enables beyond the durable record', () => {
  assert.equal(claudeDeliveryCanaryAllowed({ VECNET_CLAUDE_DELIVERY_CANARY: '0' }, undefined, 'linux'), false);
  for (const value of [undefined, '', '1', 'pointer', 'off', 'false']) {
    assert.equal(claudeDeliveryCanaryAllowed(value === undefined ? {} : { VECNET_CLAUDE_DELIVERY_CANARY: value }, undefined, 'linux'), true,
      `${String(value)} is not the kill switch; the durable canary record stays the gate`);
  }
});

test('native delivery is Linux-only: no other platform constructs the adapter', () => {
  for (const platform of ['win32', 'darwin', 'freebsd'] as NodeJS.Platform[]) {
    assert.equal(claudeDeliveryCanaryAllowed({}, undefined, platform), false, `${platform} never constructs the delivery adapter`);
  }
});

test('an unrecognized canary env value warns once and is not a kill switch', () => {
  const log = memoryLog();
  for (const value of ['off', 'false', 'off']) assert.equal(claudeDeliveryCanaryAllowed({ VECNET_CLAUDE_DELIVERY_CANARY: value }, log, 'linux'), true);
  for (const value of ['', '0', '1']) claudeDeliveryCanaryAllowed({ VECNET_CLAUDE_DELIVERY_CANARY: value }, log, 'linux');
  claudeDeliveryCanaryAllowed({}, log, 'linux');
  assert.equal(log.entries.filter(e => e.msg === 'claude_delivery_canary_env_unrecognized').length, 1, 'warned exactly once per process');
  assert.doesNotMatch(JSON.stringify(log.entries), /off|false/, 'the raw value is never logged');
});

test('a caller that is not a peer credential is never admitted (defence in depth)', async t => {
  const f = fixture(t);
  f.setSnapshot([admittedRow({ scope: { profile: 'p', hub_endpoint: 'https://hub.example', caller: 'prn_A', recipient: 'prn_A' } })]);
  f.setPages([{ events: [deliveryEvent('e1.1', 1)] }]);
  f.adapter.start();
  await settle();
  assert.equal(f.pool.recording.requests.length, 0);
  assert.equal(f.transportCalls.length, 0);
  assert.equal(f.adapter.admitted().size, 0);
});

test('only the single canary-opted peer scope is admitted', async t => {
  const unopted = admittedRow({ admission: { live: true, policy: true, version_qualified: true, canary: false } });
  const missing = admittedRow({ admission: { live: true, policy: true, version_qualified: true } });
  const delegated = admittedRow({ scope: { profile: 'p', as: 'peer_B', hub_endpoint: 'https://hub.example', caller: 'peer_A', recipient: 'peer_B' } });
  // `as` naming the caller itself is still a delegated scope: refused on `as` alone.
  const selfDelegated = admittedRow({ scope: { profile: 'p', as: 'peer_A', hub_endpoint: 'https://hub.example', caller: 'peer_A', recipient: 'peer_A' } });
  const notOwnInbox = admittedRow({ scope: { profile: 'p', hub_endpoint: 'https://hub.example', caller: 'peer_A', recipient: 'peer_B' } });
  const twoCanaries = [admittedRow(), admittedRow({ binding_key: 'cd'.repeat(32), generation: OTHER_GEN })];
  for (const [name, rows] of [['canary false', [unopted]], ['canary absent', [missing]], ['delegated as', [delegated]], ['self-delegated as', [selfDelegated]],
    ['recipient is not the caller', [notOwnInbox]], ['two canary rows', twoCanaries]] as const) {
    const f = fixture(t);
    f.setSnapshot([...rows]);
    f.setPages([{ events: [deliveryEvent('e1.1', 1)] }]);
    f.adapter.start();
    await settle();
    f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
    f.clock.advance(15_000);
    await settle();
    assert.equal(f.pool.recording.requests.length, 0, `${name}: no watch subscription`);
    assert.equal(f.transportCalls.length, 0, `${name}: no transport call`);
    assert.equal(f.kv.claims().length, 0, `${name}: no claim staged`);
    assert.equal(f.adapter.admitted().size, 0, `${name}: nothing reported admitted`);
    const ambiguous = f.log.entries.filter(e => e.msg === 'claude_delivery_canary_ambiguous');
    assert.equal(ambiguous.length, name === 'two canary rows' ? 1 : 0, `${name}: ambiguity logged exactly when two rows qualify (once)`);
    await f.adapter.stop();
  }

  // The single opted scope is admitted and reported with its generation;
  // stop clears the report.
  const f = fixture(t);
  f.setPages([{ events: [deliveryEvent('e1.1', 1)] }]);
  f.adapter.start();
  await settle(); // Baseline-only first pass.
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  assert.deepEqual([...f.adapter.admitted()], [[KEY, GEN]]);
  assert.equal(f.transportCalls.length, 1);
  // A later snapshot without the opt-in withdraws admission and the watch.
  f.setSnapshot([unopted]);
  f.clock.advance(10_000);
  await settle();
  assert.equal(f.adapter.admitted().size, 0, 'a withdrawn opt-in is no longer reported admitted');
  f.setSnapshot([admittedRow()]);
  f.clock.advance(10_000);
  await settle();
  assert.equal(f.adapter.admitted().size, 1);
  // An unreadable snapshot reports nothing admitted.
  f.setSnapshotUnavailable();
  f.clock.advance(10_000);
  await settle();
  assert.equal(f.adapter.admitted().size, 0, 'an unproven pass reports nothing admitted');
  await f.adapter.stop();
  assert.equal(f.adapter.admitted().size, 0);
});

test('claim records carry no body and no credentials', async t => {
  const f = fixture(t);
  const secret = 'SENSITIVE-BODY-CONTENT';
  f.setPages([{ events: [deliveryEvent('e1.1', 1)] }]);
  f.adapter.start();
  await settle(); // Baseline-only first pass.
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  const raw = f.kv.kv.get('claude-claims:claim:dly_' + ulid(1))!;
  assert.ok(!raw.includes(secret));
  const claim = JSON.parse(raw) as ClaudeClaimRecord;
  assert.deepEqual(Object.keys(claim).sort(), ['attemptId', 'createdAt', 'cursor', 'deliveryId', 'disposition', 'dispositionReason', 'generation', 'hubAckObserved', 'messageId', 'msgId', 'predecessor', 'priority', 'scope', 'state', 'threadId', 'updatedAt', 'v']);
  assert.equal(typeof claim.msgId, 'string');
});

test('an unknown stream event type stalls the window', async t => {
  const f = fixture(t);
  f.setPages([{ events: [
    { cursor: 'e1.0', type: 'mystery', deliveryId: '', messageId: '', threadId: '', priority: '', kind: '' },
  ] }]);
  f.adapter.start();
  await settle(); // Baseline-only first pass.
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  assert.equal(f.transportCalls.length, 0, 'an unknown event type is never skipped past');
  assert.equal(f.kv.scope(KEY)!.cursor, 'e1.0', 'the checkpoint does not advance past an unknown event type');
});

test('peer-visible non-delivery events (reaction, hub_notice, operator_view) advance the window', async t => {
  // The hub appends reaction, hub_notice and operator_view rows to peer logs
  // (reactions.go, notices.go, operator_view.go); one of them ahead of a wake
  // must never wedge the scope: the cursor stages past every known
  // non-delivery type so the wake behind it still delivers.
  const f = fixture(t);
  f.setPages([{ events: [
    { cursor: 'e1.1', type: 'reaction', deliveryId: '', messageId: '', threadId: '', priority: '', kind: '' },
    { cursor: 'e1.2', type: 'hub_notice', deliveryId: '', messageId: '', threadId: '', priority: '', kind: '' },
    { cursor: 'e1.3', type: 'operator_view', deliveryId: '', messageId: '', threadId: '', priority: '', kind: '' },
    deliveryEvent('e1.4', 1),
  ] }]);
  f.adapter.start();
  await settle(); // Baseline-only first pass.
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  assert.deepEqual(f.transportCalls.map(c => c.threadId), [THREAD], 'exactly the wake behind the non-delivery events is delivered');
  assert.equal(f.kv.scope(KEY)!.cursor, 'e1.4', 'the checkpoint advances past known non-delivery events');
});

test('an operator resolution landing mid-attempt is never overwritten by the adapter', async t => {
  // `claude resolve --keep-inbox` may fire while one attempt is in flight.
  // The adapter must reload the durable row before recording its disposition:
  // a foreign write (the operator's held row) wins and the stale in-memory
  // copy is dropped, never saved over it.
  let release!: (value: DeliverExit) => void;
  const gate = new Promise<DeliverExit>(resolve => { release = resolve; });
  const f = fixture(t, {
    transport: async frame => { f.transportCalls.push(frame); return gate; },
  });
  f.setPages([{ events: [deliveryEvent('e1.1', 1)] }]);
  f.adapter.start();
  await settle(); // Baseline-only first pass.
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  assert.equal(f.transportCalls.length, 1, 'the attempt is in flight');
  const id = 'dly_' + ulid(1);
  const held = { ...f.kv.claim(id)!, state: 'held', disposition: 'held',
    dispositionReason: 'operator_keep_inbox', updatedAt: 999_999 } as ClaudeClaimRecord;
  f.kv.kv.set('claude-claims:claim:' + id, JSON.stringify(held)); // the operator's write lands now
  release(0);
  await settle();
  const after = f.kv.claim(id)!;
  assert.equal(after.state, 'held', 'the operator resolution survives the in-flight attempt');
  assert.equal(after.dispositionReason, 'operator_keep_inbox');
  assert.ok(f.log.entries.some(e => e.msg === 'claude_delivery_claim_superseded'), 'the superseded write is surfaced');
});

// Phase 2 task 4: the helper's exit contract is 0 full write, 3 connect
// failed, 5 refused before any write, 4 write failure or unknown outcome.
// Exit 2 is flag parsing only, which for a correctly built argv can only
// mean an unrecoverable runtime fatal (Go exits 2 on a fatal panic) — the
// outcome is unknown, so it is never a refusal.

const unixChild = { skip: process.platform === 'win32' && 'POSIX shell stub child' };

/** A stub `vecnet` that runs `body` for the deliver child. */
function deliverStub(t: TestContext, body: string): string {
  const dir = mkdtempSync(join(tmpdir(), 'vn-claude-deliver-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const bin = join(dir, 'vecnet');
  writeFileSync(bin, '#!/bin/sh\n' + body + '\n', { mode: 0o700 });
  return bin;
}

const frame: ClaudeDeliveryFrame = { bindingKey: KEY, generation: GEN, msgId: 'n'.repeat(32), threadId: THREAD, messageId: 'msg_' + ulid(1) };

async function spawnExit(t: TestContext, body: string | undefined, drive?: (clock: ReturnType<typeof fakeClock>) => Promise<void>): Promise<DeliverResult> {
  const clock = fakeClock(1000);
  const bin = body === undefined ? join(tmpdir(), 'vn-no-such-dir-' + randomUUID(), 'vecnet') : deliverStub(t, body);
  const pending = spawnClaudeDeliver({ HOME: tmpdir(), PATH: process.env.PATH, VECNET_BIN: bin }, clock)(frame);
  if (drive) await drive(clock);
  return pending;
}

test('helper exit 2, signals and unmapped codes are uncertain, never refused', unixChild, async t => {
  assert.equal(await spawnExit(t, 'exit 2'), 4, 'exit 2 (a fatal runtime panic) is uncertain');
  assert.equal(await spawnExit(t, 'kill -KILL $$'), 4, 'a signal death is uncertain');
  assert.equal(await spawnExit(t, 'exit 1'), 4, 'an unmapped code is uncertain');
  assert.equal(await spawnExit(t, 'exit 7'), 4, 'an unmapped code is uncertain');
  assert.equal(await spawnExit(t, 'exec sleep 30', async clock => {
    await settle(100); // the child is running
    clock.advance(5000);
  }), 4, 'a child timeout is uncertain');
  assert.equal(await spawnExit(t, 'exit 4'), 4);
  const said = "vecnet: claude deliver: not checked (config): cannot read the config file";
  assert.deepEqual(await spawnExit(t, `echo '${said}' >&2; exit 4`), { exit: 4, stderr: said + '\n' }, 'bytes may have left, whatever it says');
  assert.equal(await spawnExit(t, 'exit 0'), 0);
  assert.equal(await spawnExit(t, 'exit 3'), 3);

  // The adapter maps anything outside 0/3/5 — including a stray 2 from an
  // injected transport — to uncertain with the unknown-outcome reason.
  for (const exit of [2, 4, 9] as number[]) {
    const f = fixture(t);
    f.setPages([{ events: [deliveryEvent('e1.1', 1)] }]);
    f.setExit(exit as DeliverExit);
    f.adapter.start();
    await settle(); // Baseline-only first pass.
    f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
    await settle();
    const claim = f.kv.claim('dly_' + ulid(1))!;
    assert.equal(claim.state, 'uncertain', `exit ${exit} is uncertain`);
    assert.equal(claim.disposition, 'uncertain');
    assert.equal(claim.dispositionReason, 'write_failed_or_outcome_unknown');
  }
});

test('exit 5 is a definite pre-write refusal', unixChild, async t => {
  assert.equal(await spawnExit(t, 'exit 5'), 5, 'the helper refusal passes through');
  assert.deepEqual(await spawnExit(t, undefined), { notStarted: true, reason: 'ENOENT' }, 'a child that never ran refused nothing');
  // An error event on a child that DID spawn (a failed kill on the timeout
  // emits one) is never a refusal: that child may be mid-write.
  let child: ChildProcess | undefined;
  const capture = ((file: string, args: readonly string[], options: object) => {
    child = spawn(file, args, options);
    return child;
  }) as typeof spawn;
  const bin = deliverStub(t, 'exec sleep 30');
  const pending = spawnClaudeDeliver({ HOME: tmpdir(), PATH: process.env.PATH, VECNET_BIN: bin }, fakeClock(1000), capture)(frame);
  t.after(() => { child?.kill('SIGKILL'); });
  await new Promise<void>((resolve, reject) => { child!.once('spawn', resolve); child!.once('error', reject); });
  assert.ok(child!.pid, 'the stub child is running');
  child!.emit('error', Object.assign(new Error('kill EPERM'), { code: 'EPERM', syscall: 'kill' }));
  assert.equal(await pending, 4, 'an error after spawn is uncertain, never refused_before_write');

  const f = fixture(t);
  f.setPages([{ events: [deliveryEvent('e1.1', 1)] }]);
  f.setExit(5);
  f.adapter.start();
  await settle(); // Baseline-only first pass.
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  const claim = f.kv.claim('dly_' + ulid(1))!;
  assert.equal(claim.state, 'refused');
  assert.equal(claim.disposition, 'refused');
  assert.equal(claim.dispositionReason, 'refused_before_write');
  assert.notEqual(claim.hubAckObserved, true, 'a refusal is never acked');
});

test('a refusal surfaces the helper stderr, bounded, in the refused_before_write log line', unixChild, async t => {
  // The helper's own stderr says why it refused. The transport captures up
  // to 512 bytes of it; the adapter logs it trimmed to a single line with
  // the refused_before_write disposition, while the durable claim keeps only
  // its fixed reason — the stderr never enters a claim record or a sidecar.
  const bin = deliverStub(t, 'printf "vecnet: claude deliver: the recipient opted out\\nvecnet: claude deliver: see claude status\\n" >&2\nexit 5');
  const direct = await spawnClaudeDeliver({ HOME: tmpdir(), PATH: process.env.PATH, VECNET_BIN: bin }, fakeClock(1000))(frame);
  assert.deepEqual(direct, { exit: 5, stderr: 'vecnet: claude deliver: the recipient opted out\nvecnet: claude deliver: see claude status\n' },
    'the raw capture keeps the helper bytes');

  const overflow = deliverStub(t, `printf '%0.sx' $(seq 1 600) >&2\nexit 5`);
  const capped = await spawnClaudeDeliver({ HOME: tmpdir(), PATH: process.env.PATH, VECNET_BIN: overflow }, fakeClock(1000))(frame);
  assert.equal(typeof capped === 'object' && 'stderr' in capped ? capped.stderr.length : capped, 512, 'the capture is bounded at 512 bytes');

  const f = fixture(t, {
    transport: async frame2 => { f.transportCalls.push(frame2); return { exit: 5, stderr: 'vecnet: claude deliver: the recipient opted out\nvecnet: claude deliver: see claude status\n' }; },
  });
  f.setPages([{ events: [deliveryEvent('e1.1', 1)] }]);
  f.adapter.start();
  await settle(); // Baseline-only first pass.
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  const claim = f.kv.claim('dly_' + ulid(1))!;
  assert.equal(claim.state, 'refused');
  assert.equal(claim.dispositionReason, 'refused_before_write', 'the claim reason is unchanged');
  assert.ok(!JSON.stringify(claim).includes('opted out'), 'the helper stderr never enters the durable claim');
  const line = f.log.entries.find(e => e.msg === 'claude_delivery_disposition')!;
  assert.equal((line.meta as Record<string, unknown>).helperStderr,
    'vecnet: claude deliver: the recipient opted out vecnet: claude deliver: see claude status',
    'the log line carries the refusal reason trimmed to one line');
});

/** What a start gives that the system refuses: no pid and an 'error' event, or an exception. */
const refusedStart = (code: string) => {
  if (code === 'ENOMEM') throw Object.assign(new Error('spawn ENOMEM'), { code });
  const child = Object.assign(new EventEmitter(), { pid: undefined, stdin: undefined, stdout: undefined, stderr: undefined, exitCode: null, signalCode: null });
  process.nextTick(() => { child.emit('error', Object.assign(new Error('spawn ' + code), { code })); child.emit('close', -24); });
  return child as unknown as ChildProcess;
};
const seconds = async (f: Fixture, count: number) => { for (let i = 0; i < count; i++) { f.clock.advance(1000); for (let n = 0; n < 12; n++) await new Promise(resolve => setImmediate(resolve)); } };

for (const code of ['EMFILE', 'ENOMEM']) test(`a send whose command cannot be started once (${code}) goes out once, before a later one`, unixChild, async t => {
  const bin = deliverStub(t, 'exit 0'), sent: string[] = []; let refused = 0;
  const f = fixture(t, { transport: undefined, env: { HOME: tmpdir(), PATH: process.env.PATH, VECNET_BIN: bin }, spawnChild: ((file: string, args: readonly string[], options: object) => {
    assert.ok(args.includes('deliver')); if (!refused++) return refusedStart(code);
    sent.push(args[args.indexOf('--message-id') + 1]); return spawn(file, args, options);
  }) as typeof spawn });
  f.setPages([{ events: [deliveryEvent('e1.1', 1), deliveryEvent('e1.2', 2)] }]);
  f.adapter.start(); await settle(); f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' }); await settle();
  assert.equal(refused, 1); assert.deepEqual(f.kv.claims().map(c => [c.state, c.disposition]), [['reserved', undefined], ['reserved', undefined]]);
  await seconds(f, 1);
  for (let i = 0; i < 200 && f.kv.claims().some(c => c.state !== 'released'); i++) await settle(10);
  assert.deepEqual(f.kv.claims().map(c => [c.state, c.disposition]), [['released', 'attempted'], ['released', 'attempted']]);
  await seconds(f, 60); await settle(); assert.deepEqual(sent, ['msg_' + ulid(1), 'msg_' + ulid(2)]);
});

test('a send whose command never starts is tried less and less often, until the hub no longer has the message', async t => {
  let tries = 0, waits = true;
  const f = fixture(t, { transport: undefined, spawnChild: (() => { tries++; return refusedStart('EMFILE'); }) as unknown as typeof spawn,
    fetchAckWindow: async () => ({ deliveryIds: new Set(waits ? ['dly_' + ulid(1)] : []), complete: true }) });
  f.setPages([{ events: [deliveryEvent('e1.1', 1)] }]);
  f.adapter.start(); await settle(); f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' }); await settle();
  await seconds(f, 60); assert.ok(tries >= 5 && tries <= 7, `got ${tries} tries in a minute`);
  await seconds(f, 240); assert.ok(tries <= 11, `got ${tries} tries in five minutes`);
  assert.equal(f.kv.claim('dly_' + ulid(1))!.state, 'reserved');
  assert.deepEqual(f.log.entries.filter(e => e.level === 'warn'), [{ level: 'warn', msg: 'claude_delivery_start_failing', meta: { failures: 3, reason: 'EMFILE' } }]);
  waits = false; await seconds(f, 70); const last = tries;
  assert.equal(f.kv.claim('dly_' + ulid(1)), undefined, 'the claim has ended'); await seconds(f, 120); assert.equal(tries, last);
});

/** An adapter over the messages of `events`. Its sends start only while `starts` says so for the message's number. */
function shortage(t: TestContext, deps: Partial<ClaudeDeliveryAdapterDeps> = {}) {
  const s = { starts: (_n: number) => true, tries: [] as { at: number; n: number }[], sent: [] as number[], events: [] as ReturnType<typeof deliveryEvent>[], reading: () => {} };
  const f = fixture(t, {
    transport: async frame => {
      const n = Number(frame.messageId.slice(4)); s.tries.push({ at: f.clock.now(), n });
      if (!s.starts(n)) return { notStarted: true, reason: 'EMFILE' };
      s.sent.push(n); return 0;
    },
    fetchCandidates: async (_c, cursor) => {
      s.reading(); if (cursor === 'head') return { events: [], nextCursor: 'e1.0' };
      return { events: s.events.slice(Number(cursor!.slice(3))) };
    }, ...deps });
  const wake = async (n = s.events.length + 1) => { s.events.push(deliveryEvent('e1.' + (s.events.length + 1), n)); f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' }); await settle(); };
  return { f, s, wake };
}

test('a send that works ends a shortage: the next one is told of again and begins with short delays', async t => {
  const { f, s, wake } = shortage(t), told = () => f.log.entries.filter(e => e.level === 'warn').map(e => e.msg);
  f.adapter.start(); await settle();
  s.starts = () => false; await wake(); await seconds(f, 40); assert.deepEqual(told(), ['claude_delivery_start_failing']);
  s.starts = () => true; await seconds(f, 30); assert.deepEqual(s.sent, [1]);
  assert.deepEqual(told(), ['claude_delivery_start_failing', 'claude_delivery_start_recovered']);
  s.starts = () => false; s.tries.length = 0; await wake(); const from = s.tries[0].at; await seconds(f, 16);
  assert.deepEqual(s.tries.map(x => Math.round((x.at - from) / 1000)), [0, 1, 3, 7, 15]);
  assert.deepEqual(told().slice(2), ['claude_delivery_start_failing']);
});

test('a later wake does not overtake the one whose delay ends while its pass reads the inbox', async t => {
  const { f, s, wake } = shortage(t); f.adapter.start(); await settle();
  s.starts = () => false; await wake(); f.clock.advance(900); assert.equal(s.tries.length, 1);
  s.starts = () => true; s.reading = () => { s.reading = () => {}; f.clock.advance(200); };
  await wake(); await seconds(f, 1); assert.deepEqual(s.sent, [1, 2]);
});

test('waiting wakes go out in the order they came in, also when their delivery ids fall', async t => {
  const { f, s, wake } = shortage(t); f.adapter.start(); await settle();
  s.starts = () => false; for (const n of [5, 3, 4]) { await wake(n); await seconds(f, 1); }
  assert.deepEqual(f.kv.claims().map(c => c.state), ['reserved', 'reserved', 'reserved']);
  s.starts = () => true; await seconds(f, 70); assert.deepEqual(s.sent, [5, 3, 4]);
});

test('waiting wakes go out in the order they came in, also when this clock is set back or stands still', async t => {
  const { f, s, wake } = shortage(t); f.adapter.start(); await settle();
  s.starts = () => false; await wake(5); await wake(3); await seconds(f, 5);
  const now = f.clock.now; f.clock.now = () => now() - 10_000;
  await wake(4); await wake(2);
  assert.deepEqual(f.kv.claims().map(c => c.state), ['reserved', 'reserved', 'reserved', 'reserved']);
  s.starts = () => true; await seconds(f, 70); assert.deepEqual(s.sent, [5, 3, 4, 2]);
});

test('a claim that can never be started holds the later ones only until its message is gone from the hub', async t => {
  let first = 1;
  const { f, s, wake } = shortage(t, { fetchAckWindow: async () => ({ deliveryIds: new Set([1, 2].filter(n => n >= first).map(n => 'dly_' + ulid(n))), complete: true }) });
  f.adapter.start(); await settle(); s.starts = n => n !== 1; await wake(); await wake();
  await seconds(f, 600); assert.deepEqual(s.sent, []); assert.deepEqual(f.kv.claims().map(c => c.state), ['reserved', 'reserved']);
  first = 2; await seconds(f, 130); assert.deepEqual(s.sent, [2]); assert.equal(f.kv.claim('dly_' + ulid(1)), undefined);
});

test('a claim that can never be started holds the later ones for an hour when the hub does not tell that its message is gone', async t => {
  const { f, s, wake } = shortage(t, { fetchAckWindow: async () => ({ deliveryIds: new Set<string>(), complete: false }) });
  f.adapter.start(); await settle(); s.starts = n => n !== 1; await wake(); await wake(); await wake();
  await seconds(f, 3590); assert.deepEqual(s.sent, []); assert.equal(f.kv.claim('dly_' + ulid(1))!.state, 'reserved');
  await seconds(f, 140); assert.deepEqual(s.sent, [2, 3]);
  const { state, disposition, dispositionReason } = f.kv.claim('dly_' + ulid(1))!;
  assert.deepEqual([state, disposition, dispositionReason], ['expired', undefined, 'never_started']);
  const tries = s.tries.length; await seconds(f, 200); assert.equal(s.tries.length, tries, 'and it is not tried again');
});

test('a shortage of hours leaves the newest wake, which goes out after it', async t => {
  const { f, s, wake } = shortage(t); f.adapter.start(); await settle();
  s.starts = () => false; for (let i = 0; i < 3; i++) await wake();
  await seconds(f, 3 * 3600); assert.deepEqual(f.kv.claims().map(c => c.state), ['expired', 'expired', 'reserved']);
  s.starts = () => true; await seconds(f, 70); assert.deepEqual(s.sent, [3]);
});

/** The binding as the CLI reports it when nothing refuses it but `what` could not be read. */
const unreadRow = (what: unknown = 'config', over: Record<string, unknown> = {}) =>
  admittedRow({ admission: { live: true, policy: true, version_qualified: true, canary: true, witness: false, unread: what, ...over } });
/** The hub's unacked deliveries, as the ack reads give them: pages of `size` from the acked cursor on. */
function ackedHub(size = 200) {
  const h = { unacked: [] as number[], reads: 0, fails: false, hangs: false, most: Infinity };
  const fetchAckWindow: ClaudeDeliveryAdapterDeps['fetchAckWindow'] = async (_c, since, limit = 200) => {
    h.reads++; if (h.hangs) return new Promise(() => {}); if (h.fails || limit > h.most) return undefined;
    const from = since === undefined ? 0 : Number(since.slice(3)), page = h.unacked.slice(from, from + Math.min(size, limit));
    return { deliveryIds: new Set(page.map(n => 'dly_' + ulid(n))), complete: page.length < Math.min(size, limit), next: 'e1.' + (from + page.length) };
  };
  return { h, fetchAckWindow };
}
const count = (f: Fixture, msg: string) => f.log.entries.filter(e => e.msg === msg).length;

test('a claim that waits stays while its binding cannot be read, and goes out afterwards', async t => {
  const { h, fetchAckWindow } = ackedHub(), { f, s, wake } = shortage(t, { fetchAckWindow }); f.adapter.start(); await settle();
  s.starts = () => false; h.unacked = [1, 2]; await wake(); const tries = s.tries.length;
  s.starts = () => true; f.setSnapshot([unreadRow()]); await seconds(f, 40);
  assert.equal(s.tries.length, tries, 'nothing is sent meanwhile'); assert.equal(f.kv.claim('dly_' + ulid(1))!.state, 'reserved');
  assert.equal(f.adapter.admitted().size, 0, 'and the binding is not marked as admitted');
  await wake(); assert.equal(f.kv.claims().length, 1, 'nothing is staged meanwhile'); assert.equal(f.pool.recording.active(), 1, 'the watch stays open');
  f.setSnapshot([admittedRow()]); await seconds(f, 16); assert.deepEqual(s.sent, [1, 2]);
  assert.equal(count(f, 'claude_delivery_scope_baselined'), 1, 'no new baseline'); assert.equal(count(f, 'claude_delivery_claim_fenced'), 0);
  assert.deepEqual(f.log.entries.filter(e => /binding_(unread|recovered)$/.test(e.msg)), [
    { level: 'warn', msg: 'claude_delivery_binding_unread', meta: { scope: KEY, unread: 'config' } },
    { level: 'warn', msg: 'claude_delivery_binding_recovered', meta: { scope: KEY, admitted: true } }]);
  f.setSnapshot([unreadRow('process')]); await seconds(f, 20); f.setSnapshot([admittedRow()]); await seconds(f, 20);
  assert.deepEqual([count(f, 'claude_delivery_binding_unread'), count(f, 'claude_delivery_binding_recovered')], [2, 2], 'each outage is told of');
  assert.deepEqual(s.sent, [1, 2]);
});

test('no wake goes out for a message that was acked while its binding could not be read', async t => {
  for (const size of [200, 2]) {
    const { h, fetchAckWindow } = ackedHub(size), { f, s, wake } = shortage(t, { fetchAckWindow }); f.adapter.start(); await settle();
    s.starts = () => false; await wake(1); await wake(2); s.starts = () => true; s.tries.length = 0;
    f.setSnapshot([unreadRow()]); await seconds(f, 20); await wake(3); await wake(4);
    h.unacked = [91, 92, 93, 2, 4]; f.setSnapshot([admittedRow()]); await seconds(f, 16);
    assert.deepEqual(s.sent, [2, 4], `pages of ${size}`);
    await seconds(f, 70); assert.deepEqual(s.sent, [2, 4]); assert.equal(f.kv.claim('dly_' + ulid(1)), undefined); assert.equal(f.kv.claim('dly_' + ulid(3)), undefined);
    // The pause is over: the next wake needs no such read.
    const reads = h.reads; h.fails = true; await wake(5); assert.deepEqual(s.sent, [2, 4, 5]); assert.equal(h.reads, reads);
  }
});

test('that check pages through the real inbox command, in small pages when a large one fails', async t => {
  const h = { unacked: [] as number[], reads: [] as string[][] };
  // Like `vecnet inbox`: from --since or the acked cursor on, --limit events at most. 200 of these messages are more than it may answer.
  const spawnChild = ((_file: string, args: readonly string[]) => {
    const argv = args.join(' '), since = /--since e1\.(\d+)/.exec(argv)?.[1], limit = Number(/--limit (\d+)/.exec(argv)![1]);
    h.reads.push([since ?? 'acked', String(limit)]);
    const child = Object.assign(new EventEmitter(), { pid: 1, stdout: new PassThrough(), stderr: new PassThrough(), exitCode: null, signalCode: null });
    const from = Number(since ?? 0), page = h.unacked.slice(from, from + limit);
    if (limit <= 32) child.stdout.write(JSON.stringify({ next_cursor: 'e1.' + (from + page.length), events: page.map((n, i) => ({ cursor: 'e1.' + (from + i + 1), type: 'delivery',
      data: { delivery_id: 'dly_' + ulid(n), message: { message_id: 'msg_' + ulid(n), thread_id: THREAD, priority: 'hold', kind: 'message' } } })) }));
    setImmediate(() => child.emit('close', limit <= 32 ? 0 : 1));
    return child;
  }) as unknown as typeof spawn;
  const { f, s, wake } = shortage(t, { fetchAckWindow: undefined, spawnChild }); f.adapter.start(); await settle();
  s.starts = () => false; await wake(1); await wake(2); s.starts = () => true; f.setSnapshot([unreadRow()]); await seconds(f, 20);
  h.unacked = [...Array.from({ length: 70 }, (_, i) => 100 + i), 2]; h.reads.length = 0; // The hub no longer has the first one.
  f.setSnapshot([admittedRow()]); await seconds(f, 16);
  assert.deepEqual(s.sent, [2]); assert.equal(f.kv.claim('dly_' + ulid(1)), undefined); assert.equal(count(f, 'claude_delivery_ack_check_given_up'), 0);
  assert.deepEqual(h.reads, [['acked', '200'], ['acked', '32'], ['32', '32'], ['64', '32']]);
});

test('after such a pause a failed ack read is tried once more before a wake goes out', async t => {
  for (const acked of [true, false]) {
    const { h, fetchAckWindow } = ackedHub(), { f, s, wake } = shortage(t, { fetchAckWindow }); f.adapter.start(); await settle();
    s.starts = () => false; h.unacked = [1]; await wake(); s.starts = () => true; s.tries.length = 0;
    f.setSnapshot([unreadRow()]); await seconds(f, 25); h.fails = true; f.setSnapshot([admittedRow()]);
    for (let i = 0; i < 20 && !count(f, 'claude_delivery_scope_failed'); i++) await seconds(f, 1);
    assert.deepEqual(s.tries, []); assert.equal(f.kv.claim('dly_' + ulid(1))!.state, 'reserved');
    h.fails = false; if (acked) h.unacked = []; await seconds(f, 1); assert.deepEqual(s.sent, acked ? [] : [1], 'a second later, also after a long outage');
    assert.equal(count(f, 'claude_delivery_ack_check_given_up'), 0);
  }
});

const givenUp = (f: Fixture) => f.log.entries.filter(e => e.msg === 'claude_delivery_ack_check_given_up').map(({ level, meta }) => ({ level, meta }));
test('an ack read that keeps failing after a pause holds no wake for long', async t => {
  for (const [fault, reason] of [['fails', 'failed'], ['hangs', 'too_slow']] as const) {
    const { h, fetchAckWindow } = ackedHub(), { f, s, wake } = shortage(t, { fetchAckWindow }); f.adapter.start(); await settle();
    s.starts = () => false; h[fault] = true; await wake(5); await wake(3); s.starts = () => true; s.tries.length = 0;
    f.setSnapshot([unreadRow()]); await seconds(f, 25); await wake(4); f.setSnapshot([admittedRow()]);
    for (let i = 0; i < 20 && !count(f, 'claude_delivery_binding_recovered'); i++) await seconds(f, 1);
    if (fault === 'hangs') { await seconds(f, 12); assert.deepEqual(s.tries, [], 'it has 15 s'); }
    await seconds(f, 4); assert.deepEqual(s.sent, [5, 3, 4], fault);
    assert.equal(count(f, 'claude_delivery_scope_failed'), fault === 'fails' ? 1 : 0, 'one more try after the first that fails');
    assert.deepEqual(givenUp(f), [{ level: 'warn', meta: { scope: KEY, reason } }], 'told once, without a path or a message id');
    const reads = h.reads; await wake(6); assert.deepEqual(s.sent, [5, 3, 4, 6], 'a new one waits for nothing'); assert.equal(h.reads, reads);
    // The next pause is checked again, and has a limit of its own.
    h[fault] = false; h.unacked = [8]; f.setSnapshot([unreadRow()]); await seconds(f, 11); await wake(7); await wake(8); f.setSnapshot([admittedRow()]); await seconds(f, 16);
    assert.deepEqual(s.sent, [5, 3, 4, 6, 8], fault);
    h[fault] = true; f.setSnapshot([unreadRow()]); await seconds(f, 11); await wake(9); f.setSnapshot([admittedRow()]); await seconds(f, 35);
    assert.deepEqual(s.sent, [5, 3, 4, 6, 8, 9], fault); assert.equal(givenUp(f).length, 2);
  }
});

test('an ack check that keeps answering is not given up, however long the helper cannot check its binding', async t => {
  let acked = false, ready = false, tries = 0, broken = 0; const sent: string[] = [];
  const { f, wake } = shortage(t, {
    transport: async frame => { tries++; if (!ready) return { notStarted: true, reason: 'lock', unread: true }; sent.push(frame.messageId); return 0; },
    fetchAckWindow: async () => { await new Promise<void>(resolve => { f.clock.timer(400, resolve); }); if (broken > 0) { broken--; return undefined; } return { deliveryIds: new Set(acked ? [] : ['dly_' + ulid(1)]), complete: true }; } });
  f.adapter.start(); await settle(); await wake(1);
  for (let i = 0; i < 3; i++) { await seconds(f, 1200); broken = 2; } // One check fails now and then, in both sizes.
  await seconds(f, 300); assert.equal(broken, 0); assert.ok(count(f, 'claude_delivery_scope_failed') >= 3);
  assert.ok(tries > 30, `${tries} tries`); assert.deepEqual(givenUp(f), []);
  acked = ready = true; await seconds(f, 70); assert.deepEqual(sent, [], 'its message was acked meanwhile');
});

test('a binding that can be read only every other time still gets its wakes while the ack read fails', async t => {
  let reads = -1; const { h, fetchAckWindow } = ackedHub();
  const { f, s, wake } = shortage(t, { fetchAckWindow, fetchSnapshot: async () => ({ version: 1, bindings: [++reads % 2 ? unreadRow() : admittedRow()] }) as never });
  f.adapter.start(); await settle(); h.fails = true; await wake(1); await seconds(f, 30);
  assert.deepEqual(s.sent, [1]);
});

test('an ack log that is too long to read after a pause ends no wake', async t => {
  const { h, fetchAckWindow } = ackedHub(), { f, s, wake } = shortage(t, { fetchAckWindow }); f.adapter.start(); await settle();
  const older = (n: number) => Array.from({ length: n }, (_, i) => 100 + i);
  // Read to its end, it shows that 1 is acked.
  f.setSnapshot([unreadRow()]); await seconds(f, 11); await wake(1); await wake(2); h.unacked = [...older(990), 2]; f.setSnapshot([admittedRow()]);
  for (let i = 0; i < 20 && !s.sent.length; i++) await seconds(f, 1);
  assert.deepEqual(s.sent, [2]); assert.equal(h.reads, 5); assert.deepEqual(givenUp(f), []); await seconds(f, 70);
  f.setSnapshot([unreadRow()]); await seconds(f, 11); for (let n = 3; n <= 40; n++) s.events.push(deliveryEvent('e1.' + n, n));
  const reads = h.reads; h.unacked = [3, ...older(1000), 40]; f.setSnapshot([admittedRow()]);
  for (let i = 0; i < 20 && s.sent.length < 39; i++) await seconds(f, 1);
  assert.deepEqual(s.sent, [2, ...Array.from({ length: 38 }, (_, i) => i + 3)]);
  assert.equal(h.reads - reads, 5, 'and it is not read again for the next page'); assert.deepEqual(givenUp(f).map(e => e.meta), [{ scope: KEY, reason: 'too_long' }]);
});

test('a restart while the ack read fails begins at the head, without that read', async t => {
  const { h, fetchAckWindow } = ackedHub(), { f, s, wake } = shortage(t, { fetchAckWindow }); f.adapter.start(); await settle();
  s.starts = () => false; h.fails = true; await wake(1); s.starts = () => true; s.tries.length = 0; f.setSnapshot([unreadRow()]); await seconds(f, 25);
  f.setSnapshot([admittedRow()]); for (let i = 0; i < 20 && !count(f, 'claude_delivery_scope_failed'); i++) await seconds(f, 1);
  await f.adapter.stop(); s.events.length = 0; f.adapter.start(); await settle();
  assert.equal(f.kv.claim('dly_' + ulid(1))!.dispositionReason, 'fenced_scope_not_admitted');
  const reads = h.reads; await wake(2); assert.deepEqual(s.sent, [2]); assert.equal(h.reads - reads, 0); assert.deepEqual(givenUp(f), []);
});

test('messages of a long pause are checked page by page, and only until all are staged', async t => {
  const { h, fetchAckWindow } = ackedHub(), { f, s, wake } = shortage(t, { fetchAckWindow }); f.adapter.start(); await settle();
  f.setSnapshot([unreadRow()]); await seconds(f, 10); for (let n = 1; n <= 40; n++) s.events.push(deliveryEvent('e1.' + n, n));
  h.unacked = [7, 39]; f.setSnapshot([admittedRow()]); await seconds(f, 25); assert.deepEqual(s.sent, [7, 39]);
  h.fails = true; await wake(41); assert.deepEqual(s.sent, [7, 39, 41]);
});

test('a snapshot that fails as a whole is no such pause', async t => {
  const { h, fetchAckWindow } = ackedHub(), { f, s, wake } = shortage(t, { fetchAckWindow }); f.adapter.start(); await settle();
  s.starts = () => false; h.fails = true; await wake(); await wake(); s.starts = () => true;
  f.setSnapshotUnavailable(); await seconds(f, 20); f.setSnapshot([admittedRow()]); await wake(); await seconds(f, 16);
  assert.deepEqual(s.sent, [1, 2, 3]); assert.equal(count(f, 'claude_delivery_scope_baselined'), 1); assert.equal(count(f, 'claude_delivery_scope_failed'), 0);
});

test('a pause lasts until all that came in meanwhile is staged', async t => {
  // The CLI gives at most 32 events for one read.
  let events: ReturnType<typeof deliveryEvent>[] = [];
  const { h, fetchAckWindow } = ackedHub(), { f, s } = shortage(t, { fetchAckWindow, fetchCandidates: async (_c, cursor) =>
    cursor === 'head' ? { events: [], nextCursor: 'e1.0' } : { events: events.slice(Number(cursor!.slice(3))).slice(0, 32) } });
  f.adapter.start(); await settle(); f.setSnapshot([unreadRow()]); await seconds(f, 11);
  events = Array.from({ length: 80 }, (_, i) => deliveryEvent('e1.' + (i + 1), i + 1)); h.unacked = [7, 39, 40, 71];
  f.setSnapshot([admittedRow()]); await seconds(f, 60); assert.deepEqual(s.sent, [7, 39, 40, 71]);
});

test('a pause does not end at an event that the adapter does not know', async t => {
  const { h, fetchAckWindow } = ackedHub(), { f, s, wake } = shortage(t, { fetchAckWindow }); f.adapter.start(); await settle();
  f.setSnapshot([unreadRow()]); await seconds(f, 11); await wake(1); h.unacked = [1];
  s.events.push(deliveryEvent('e1.2', 2, { type: 'something_new' }), deliveryEvent('e1.3', 3)); f.setSnapshot([admittedRow()]); await seconds(f, 30); assert.deepEqual(s.sent, [1]);
  s.events[1] = deliveryEvent('e1.2', 2); await seconds(f, 30); assert.deepEqual(s.sent, [1], 'both were acked');
});

test('a refused cursor ends a pause, but not while a claim from before still waits', async t => {
  for (const waits of [false, true]) {
    const { h, fetchAckWindow } = ackedHub(); let refused = false;
    const { f, s, wake } = shortage(t, { fetchAckWindow, fetchCandidates: async (_c, cursor) => {
      if (cursor === 'head') { refused = false; return { events: [], nextCursor: 'e1.' + s.events.length }; }
      return refused ? { events: [], cursorRejected: true } : { events: s.events.slice(Number(cursor!.slice(3))) };
    } });
    f.adapter.start(); await settle(); s.starts = () => !waits; h.unacked = [1];
    if (waits) { await wake(1); await seconds(f, 32); } else s.events.push(deliveryEvent('e1.1', 1));
    f.setSnapshot([unreadRow()]); await seconds(f, 11); h.unacked = []; refused = true; f.setSnapshot([admittedRow()]);
    for (let i = 0; i < 20 && count(f, 'claude_delivery_scope_baselined') < 2; i++) await seconds(f, 1);
    assert.equal(count(f, 'claude_delivery_cursor_rejected'), 1); s.starts = () => true;
    if (waits) { await seconds(f, 61); assert.deepEqual(s.sent, [], 'its message was acked'); continue; }
    const reads = h.reads; h.fails = true; await wake(2); assert.deepEqual(s.sent, [2], 'at once'); assert.equal(h.reads, reads);
  }
});

test('the only binding is looked at again soon while it cannot be read', async t => {
  const at: number[] = []; let row = admittedRow() as unknown;
  const { f } = shortage(t, { fetchSnapshot: async () => { at.push(f.clock.now()); return { version: 1, bindings: [row] } as never; } });
  f.adapter.start(); await settle(); row = unreadRow(); await seconds(f, 26);
  assert.deepEqual(at.slice(1).map(x => x - at[1]), [0, 1000, 3000, 7000, 15_000]); assert.equal(count(f, 'claude_delivery_reconcile_failed'), 0);
});

test('after such a pause a page of messages that is too long to read is read in smaller ones', async t => {
  const { h, fetchAckWindow } = ackedHub(), { f, s, wake } = shortage(t, { fetchAckWindow }); f.adapter.start(); await settle();
  s.starts = () => false; h.unacked = [...Array.from({ length: 70 }, (_, i) => 100 + i), 1]; h.most = 32; await wake(); s.starts = () => true;
  f.setSnapshot([unreadRow()]); await seconds(f, 20); f.setSnapshot([admittedRow()]); await seconds(f, 16); assert.deepEqual(s.sent, [1]);
});

test('a send that could not check its binding is sent later, but not for a message acked meanwhile', unixChild, async t => {
  const dir = mkdtempSync(join(tmpdir(), 'vn-claude-unread-')), shut = join(dir, 'shut'); t.after(() => rmSync(dir, { recursive: true, force: true }));
  const bin = deliverStub(t, `if [ -e ${shut} ]; then echo 'vecnet: claude deliver: not checked (config): cannot read the config file' >&2; exit 5; fi; exit 0`);
  const { h, fetchAckWindow } = ackedHub(), { f, wake } = shortage(t, { fetchAckWindow, transport: undefined, env: { HOME: dir, PATH: process.env.PATH, VECNET_BIN: bin } });
  const claim = (n: number) => f.kv.claim('dly_' + ulid(n)), done = async (ok: () => boolean) => { for (let i = 0; i < 200 && !ok(); i++) await settle(10); assert.ok(ok()); };
  f.adapter.start(); await settle(); writeFileSync(shut, ''); h.unacked = [1, 2];
  await wake(); await done(() => count(f, 'claude_delivery_start_failed') === 1); await wake();
  assert.deepEqual([claim(1)!.state, claim(2)!.state], ['reserved', 'reserved']);
  assert.deepEqual(f.log.entries.find(e => e.msg === 'claude_delivery_start_failed')!.meta, { deliveryId: 'dly_' + ulid(1), scope: KEY, reason: 'config' });
  h.unacked = [2]; rmSync(shut); await seconds(f, 1); await done(() => claim(2)?.state === 'released');
  assert.equal(claim(2)!.disposition, 'attempted'); assert.notEqual(claim(1)?.disposition, 'attempted'); assert.equal(count(f, 'claude_delivery_disposition'), 1);
});

test('stageScope skips the ack check while starts are backing off, keeps staging in order, and keeps the pause until recoverScope checks', async t => {
  let ready = false;
  const sent: number[] = [];
  const { h, fetchAckWindow } = ackedHub();
  const { f, s, wake } = shortage(t, {
    fetchAckWindow,
    transport: async frame => {
      if (!ready) return { notStarted: true, reason: 'config', unread: true };
      sent.push(Number(frame.messageId.slice(4)));
      return 0;
    },
  });
  f.adapter.start(); await settle();
  // Fail d5 four times so paused is set and starts backoff reaches 8 s.
  h.unacked = [5, 3, 4, 2];
  await wake(5);
  await seconds(f, 7); // failures at 0s (1s), 1s (2s), 3s (4s), 7s (8s backoff -> waiting until 15s)
  // During the 8s backoff, d5 and d4 are acked and the ack endpoint fails.
  h.unacked = [3, 2];
  h.fails = true;
  const readsBefore = h.reads;
  // New wakes with falling delivery IDs arrive across multiple passes while starts.waiting() is true.
  await wake(3);
  await wake(4);
  await wake(2);
  assert.equal(h.reads, readsBefore, 'stageScope must not query ack window while starts.waiting()');
  assert.deepEqual(givenUp(f), [], 'pause must not be given up while starts.waiting()');
  assert.deepEqual(
    [5, 3, 4, 2].map(n => f.kv.claim('dly_' + ulid(n))?.state),
    ['reserved', 'reserved', 'reserved', 'reserved'],
    'new wakes are still staged while starts.waiting()',
  );
  // Transport and ack endpoint recover before the 8s backoff ends.
  ready = true; h.fails = false;
  await seconds(f, 9);
  assert.deepEqual(sent, [3, 2], 'acked wakes stay unsent; unacked ones go out in arrival order');
  assert.deepEqual(givenUp(f), []);
  assert.equal(f.kv.claim('dly_' + ulid(5)), undefined);
  assert.equal(f.kv.claim('dly_' + ulid(4)), undefined);
});

test('pause stays when starts are backing off even if observeAcks retired the earlier waiting claim', async t => {
  let ready = false;
  const sent: number[] = [];
  const { h, fetchAckWindow } = ackedHub();
  const { f, wake } = shortage(t, {
    fetchAckWindow,
    transport: async frame => {
      if (!ready) return { notStarted: true, reason: 'config', unread: true };
      sent.push(Number(frame.messageId.slice(4)));
      return 0;
    },
  });
  f.adapter.start(); await settle();
  // Fail d1 6 times (delays 1+2+4+8+15+30 = 60s) so starts enters a 60s wait right after 60s.
  h.unacked = [1, 2, 3];
  await wake(1);
  await seconds(f, 61);
  // Now starts.waiting() is true (60s wait) and >=60s elapsed since first observeAcks.
  // Ack d1 so observeAcks retires d1 on the next pass, leaving earlier=false while starts.waiting() is still true.
  h.unacked = [2, 3];
  await wake(2);
  assert.equal(f.kv.claim('dly_' + ulid(1)), undefined, 'observeAcks retired d1 while starts.waiting()');
  assert.equal(f.kv.claim('dly_' + ulid(2))?.state, 'reserved', 'd2 staged while starts.waiting()');
  assert.deepEqual(sent, []);
  // d2 is acked during the remaining starts backoff; d3 arrives too.
  h.unacked = [3];
  await wake(3);
  assert.deepEqual(sent, []);
  ready = true;
  await seconds(f, 65);
  assert.deepEqual(sent, [3], 'd2 staged while starts.waiting() with earlier=false must still be checked by recoverScope');
});

test('dly_1 unread-fails and is acked, dly_2 is staged during the wait and acked before its end: nothing is sent', async t => {
  let ready = false;
  const sent: number[] = [];
  const { h, fetchAckWindow } = ackedHub();
  const { f, wake } = shortage(t, {
    fetchAckWindow,
    transport: async frame => {
      if (!ready) return { notStarted: true, reason: 'config', unread: true };
      sent.push(Number(frame.messageId.slice(4)));
      return 0;
    },
  });
  f.adapter.start(); await settle();
  // Fail d1 into the 60s starts wait (>=60s elapsed so observeAcks runs on the next pass).
  h.unacked = [1, 2];
  await wake(1);
  await seconds(f, 61);
  // d1 is acked and retired by observeAcks; d2 is staged during the wait with no further wakes.
  h.unacked = [2];
  await wake(2);
  assert.equal(f.kv.claim('dly_' + ulid(1)), undefined, 'd1 retired while starts.waiting()');
  assert.equal(f.kv.claim('dly_' + ulid(2))?.state, 'reserved', 'd2 staged during the wait');
  assert.deepEqual(sent, []);
  // d2 is acked before the wait ends; nothing may be sent once starts recovers.
  h.unacked = [];
  ready = true;
  await seconds(f, 65);
  assert.deepEqual(sent, [], 'nothing is sent when d2 was acked before the wait ended');
  assert.equal(f.kv.claim('dly_' + ulid(2)), undefined, 'd2 retired after recoverScope observed its absence');
});

test('stageScope ack check ignores non-message wake deliveries', async t => {
  const { h, fetchAckWindow } = ackedHub();
  const { f, s } = shortage(t, { fetchAckWindow });
  f.adapter.start(); await settle();
  // Enter a pause via an unread snapshot.
  f.setSnapshot([unreadRow()]);
  await seconds(f, 11);
  // Hub holds >5 pages (1100 events) of older unacked deliveries, NOT including the non-message wake below.
  h.unacked = Array.from({ length: 1100 }, (_, i) => 200 + i);
  const readsBefore = h.reads;
  // Page has only non-message deliveries with priority 'wake' (e.g. approval_request, job_status).
  s.events.push(
    deliveryEvent('e1.1', 1, { kind: 'approval_request', priority: 'wake' }),
    deliveryEvent('e1.2', 2, { kind: 'job_status', priority: 'wake' }),
  );
  f.setSnapshot([admittedRow()]);
  await seconds(f, 11);
  assert.equal(h.reads, readsBefore, 'non-message wake deliveries must trigger zero ack window reads');
  assert.deepEqual(givenUp(f), [], 'non-message wake deliveries must never cause too_long giveUp');
  assert.deepEqual(s.sent, []);

  // Now mix an already-acked non-message wake with an unacked message wake on page 1 of the ack window.
  f.setSnapshot([unreadRow()]);
  await seconds(f, 11);
  h.unacked = [3, ...Array.from({ length: 1100 }, (_, i) => 200 + i)];
  const reads2 = h.reads;
  s.events.push(
    deliveryEvent('e1.3', 3, { kind: 'message', priority: 'wake' }),
    deliveryEvent('e1.4', 4, { kind: 'approval_request', priority: 'wake' }),
  );
  f.setSnapshot([admittedRow()]);
  for (let i = 0; i < 20 && !s.sent.length; i++) await seconds(f, 1);
  assert.equal(h.reads - reads2, 1, 'stops after finding the message wake on page 1 without scanning for the non-message delivery');
  assert.deepEqual(givenUp(f), []);
  assert.deepEqual(s.sent, [3]);
});

test('a non-canary binding that cannot be read does not stop an admitted canary binding', async t => {
  const other = 'cd'.repeat(32);
  for (const [name, second] of [
    ['canary false', { ...unreadRow('config', { canary: false }), binding_key: other }],
    ['policy false', { ...unreadRow('config', { policy: false }), binding_key: other }],
    ['version unqualified', { ...unreadRow('config', { version_qualified: false }), binding_key: other }],
    ['delegated as', { ...unreadRow(), binding_key: other, scope: { ...admittedRow().scope, as: 'peer_B' } }],
    ['different recipient', { ...unreadRow(), binding_key: other, scope: { ...admittedRow().scope, recipient: 'peer_B' } }],
    ['opted out state', { ...unreadRow(), binding_key: other, state: 'opted_out' }],
  ] as const) {
    const { f, wake, s } = shortage(t); f.adapter.start(); await settle();
    f.setSnapshot([admittedRow(), second]); await seconds(f, 30);
    assert.equal(f.adapter.admitted().get(KEY), GEN, name);
    assert.equal(count(f, 'claude_delivery_canary_ambiguous'), 0, name);
    await wake(); assert.deepEqual(s.sent, [1], `${name}: at once, without a delay`);
  }
});

test('two canary-qualifying rows admit none when one or both are unread, log once, and repeat soon', async t => {
  const other = 'cd'.repeat(32);
  const ambigMetas = (f: Fixture) => f.log.entries.filter(e => e.msg === 'claude_delivery_canary_ambiguous').map(e => e.meta);

  // One admitted + one unread canary row, and both unread canary rows: admit none,
  // warn once with count 2, and back off like an unread row without reconcile_failed.
  for (const [name, rows] of [
    ['one admitted and one unread', [admittedRow(), { ...unreadRow('config'), binding_key: other, generation: OTHER_GEN }]],
    ['both unread', [unreadRow('config'), { ...unreadRow('session'), binding_key: other, generation: OTHER_GEN }]],
  ] as const) {
    const at: number[] = [];
    const { f, s, wake } = shortage(t, {
      fetchSnapshot: async () => { at.push(f.clock.now()); return { version: 1, bindings: [...rows] } as never; },
    });
    f.adapter.start(); await settle();
    await seconds(f, 16);
    assert.equal(f.adapter.admitted().size, 0, `${name}: none admitted`);
    assert.equal(f.pool.recording.requests.length, 0, `${name}: no watches opened`);
    await wake();
    assert.deepEqual(s.sent, [], `${name}: nothing delivered`);
    assert.deepEqual(ambigMetas(f), [{ count: 2 }], `${name}: logged once with total qualifying count`);
    assert.equal(count(f, 'claude_delivery_reconcile_failed'), 0, `${name}: no reconcile_failed`);
    assert.deepEqual(at.map(x => x - at[0]), [0, 1000, 3000, 7000, 15_000], `${name}: repeats soon on backoff`);
  }

  // Two admitted rows, then one flips to unread: stays unadmitted, warning still once,
  // and immediately enters unread backoff.
  {
    const at: number[] = [];
    let rows: unknown[] = [admittedRow(), admittedRow({ binding_key: other, generation: OTHER_GEN })];
    const { f, s, wake } = shortage(t, {
      fetchSnapshot: async () => { at.push(f.clock.now()); return { version: 1, bindings: rows } as never; },
    });
    f.adapter.start(); await settle();
    assert.equal(f.adapter.admitted().size, 0, 'both admitted: none admitted');
    assert.deepEqual(ambigMetas(f), [{ count: 2 }], 'both admitted: logged once with count 2');
    rows = [admittedRow(), { ...unreadRow('config'), binding_key: other, generation: OTHER_GEN }];
    await seconds(f, 10); // reload at +10s sees 1 admitted + 1 unread
    assert.equal(f.adapter.admitted().size, 0, 'still none admitted when second row becomes unread');
    assert.deepEqual(ambigMetas(f), [{ count: 2 }], 'warning still logged only once');
    const callsBeforeBackoff = at.length;
    await seconds(f, 1); // backoff retries 1s later
    assert.ok(at.length > callsBeforeBackoff, 'repeats soon after second row becomes unread');
    await wake();
    assert.deepEqual(s.sent, [], 'nothing delivered while ambiguous');
    assert.equal(count(f, 'claude_delivery_reconcile_failed'), 0);
  }
});

test('a previously admitted scope with open claims neither loses them nor sends them twice across an ambiguous pass', async t => {
  const other = 'cd'.repeat(32);
  for (const [name, ambiguousRows] of [
    ['one unread', [admittedRow(), { ...unreadRow('config'), binding_key: other, generation: OTHER_GEN }]],
    ['both admitted', [admittedRow(), admittedRow({ binding_key: other, generation: OTHER_GEN })]],
  ] as const) {
    const { h, fetchAckWindow } = ackedHub();
    const { f, s, wake } = shortage(t, { fetchAckWindow });
    f.adapter.start(); await settle();
    h.unacked = [1, 2, 3, 4, 5];
    await wake(1);
    assert.deepEqual(s.sent, [1], `${name}: initial wake sent`);

    // Stage two open claims that cannot start yet.
    s.starts = () => false;
    await wake(2);
    await wake(3);
    assert.equal(f.kv.claim('dly_' + ulid(2))?.state, 'reserved', `${name}: d2 open`);
    assert.equal(f.kv.claim('dly_' + ulid(3))?.state, 'reserved', `${name}: d3 open`);

    // Ambiguous pass: nothing admitted or delivered, open claims stay reserved (not fenced).
    s.starts = () => true;
    f.setSnapshot([...ambiguousRows]);
    await seconds(f, 11);
    assert.equal(f.adapter.admitted().size, 0, `${name}: unadmitted during ambiguity`);
    assert.deepEqual(s.sent, [1], `${name}: nothing sent during ambiguity`);
    assert.equal(f.kv.claim('dly_' + ulid(2))?.state, 'reserved', `${name}: d2 not lost`);
    assert.equal(f.kv.claim('dly_' + ulid(3))?.state, 'reserved', `${name}: d3 not lost`);
    assert.deepEqual(
      f.log.entries.filter(e => e.msg === 'claude_delivery_canary_ambiguous').map(e => e.meta),
      [{ count: 2 }],
      `${name}: ambiguity warned once with count 2`,
    );

    // During ambiguity, d3 is acked on hub; d4 (unacked) and d5 (acked) arrive.
    s.events.push(deliveryEvent('e1.4', 4), deliveryEvent('e1.5', 5));
    h.unacked = [2, 4];

    // Ambiguity clears: single scope recovers without losing d2 or resending d1/d3/d5.
    f.setSnapshot([admittedRow()]);
    await seconds(f, 16);
    assert.deepEqual(s.sent, [1, 2, 4], `${name}: unacked claims sent once in order; acked ones skipped`);
    assert.equal(count(f, 'claude_delivery_scope_baselined'), 1, `${name}: no rebaseline`);
    assert.equal(count(f, 'claude_delivery_claim_fenced'), 0, `${name}: no claim fenced`);
    await seconds(f, 11);
    assert.deepEqual(s.sent, [1, 2, 4], `${name}: no duplicate send on later pass`);
  }
});

test('a pause that ends with a refusal ends the claims as before', async t => {
  const { h, fetchAckWindow } = ackedHub(), { f, s, wake } = shortage(t, { fetchAckWindow }); f.adapter.start(); await settle(); h.unacked = [1];
  s.starts = () => false; await wake(); s.starts = () => true; s.tries.length = 0;
  f.setSnapshot([unreadRow()]); await seconds(f, 20); f.setSnapshot([admittedRow({ admission: { live: true, policy: true, version_qualified: true, canary: true, witness: false } })]); await seconds(f, 11);
  assert.deepEqual([f.kv.claim('dly_' + ulid(1))!.state, f.kv.claim('dly_' + ulid(1))!.dispositionReason], ['released', 'fenced_scope_not_admitted']);
  assert.deepEqual(f.log.entries.find(e => e.msg === 'claude_delivery_binding_recovered')!.meta, { scope: KEY, admitted: false });
  assert.equal(f.pool.recording.active(), 0); f.setSnapshot([admittedRow()]); await seconds(f, 20);
  assert.deepEqual(s.tries, []); assert.equal(count(f, 'claude_delivery_scope_baselined'), 2);
});

test('a row that names something unread is not admitted, whatever else it says', async t => {
  const { f, s, wake } = shortage(t); f.adapter.start(); await settle();
  f.setSnapshot([unreadRow('config', { witness: true })]); await seconds(f, 11); await wake(); await seconds(f, 11);
  assert.deepEqual(s.tries, []); assert.equal(f.adapter.admitted().size, 0); assert.equal(count(f, 'claude_delivery_binding_unread'), 1);
});

test('only a CLI that names what it could not read keeps a binding, and only one that nothing refuses', async t => {
  for (const [name, row] of [
    ['an older CLI', admittedRow({ admission: { live: false, policy: true, version_qualified: true, canary: true, witness: true } })],
    ['no word', unreadRow('')], ['no string', unreadRow(true)], ['a path', unreadRow('/bind/config.toml')],
    ['opted out', unreadRow('config', { policy: false })], ['no canary', unreadRow('config', { canary: false })],
    ['another recipient', { ...unreadRow(), scope: { ...admittedRow().scope, recipient: 'peer_B' } }],
    ['state opted out', { ...unreadRow(), state: 'opted_out' }], ['state unsupported', { ...unreadRow(), state: 'unsupported' }],
  ] as const) {
    const { f, s, wake } = shortage(t); f.adapter.start(); await settle(); s.starts = () => false; await wake();
    f.setSnapshot([row]); await seconds(f, 11); assert.equal(f.kv.claim('dly_' + ulid(1))!.dispositionReason, 'fenced_scope_not_admitted', name);
    assert.equal(count(f, 'claude_delivery_binding_unread'), 0, name);
  }
});

test('a daemon that starts while the binding cannot be read begins at the head afterwards', async t => {
  const { f, s, wake } = shortage(t); f.kv.kv.set('claude-claims:claim:dly_seeded', JSON.stringify(seededClaim({})));
  f.setSnapshot([unreadRow()]); f.adapter.start(); await settle(); await seconds(f, 10);
  assert.equal(f.kv.claim('dly_seeded')!.state, 'reserved'); assert.equal(f.pool.recording.requests.length, 0, 'no watch is opened');
  f.setSnapshot([admittedRow()]); await seconds(f, 11); assert.equal(f.kv.claim('dly_seeded')!.dispositionReason, 'fenced_scope_not_admitted');
  assert.equal(count(f, 'claude_delivery_scope_baselined'), 1); await wake(); assert.deepEqual(s.sent, [1], 'and needs no ack read');
});

// Phase 2 task 5: the host's scoped children run against the binding's own
// config, and a scope's first admission (no progress record, a new
// generation, or an empty cursor) baselines at the hub head and promotes
// only later arrivals. Earlier unacked deliveries stay on the legacy path.

test('children run against the binding config, not the daemon default, and never start local maintenance', unixChild, async t => {
  const dir = mkdtempSync(join(tmpdir(), 'vn-claude-config-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const bin = join(dir, 'vecnet');
  const envLog = join(dir, 'envs.log');
  // Every child records its argv, VECNET_CONFIG and VECNET_LOCAL_MAINTENANCE;
  // the inbox answers one empty page at a fixed head, the watch idles.
  writeFileSync(bin, [
    '#!/bin/sh',
    `printf '%s|%s|%s\\n' "$VECNET_CONFIG" "$VECNET_LOCAL_MAINTENANCE" "$*" >> ${JSON.stringify(envLog)}`,
    'case "$*" in',
    `  *inbox*) printf '%s\\n' '{"events":[],"next_cursor":"e1.7"}' ;;`,
    '  *watch*) exec sleep 30 ;;',
    'esac',
    '',
  ].join('\n'), { mode: 0o700 });
  const clock = fakeClock(1000), log = memoryLog(), store = memoryKv();
  // One settled tombstone in the scope makes an ack observation due, so the
  // ack-window read runs as a child too.
  store.kv.set('claude-claims:claim:dly_seeded', JSON.stringify(seededClaim({ state: 'released', disposition: 'attempted',
    dispositionReason: 'write_completed_no_presentation_proof' })));
  const { createWatchPool } = await import('../src/delivery/watch-pool.ts');
  const pool = createWatchPool({ log });
  t.after(() => pool.close());
  const adapter = createClaudeDeliveryAdapter({
    pool, clock, log, kv: store.kv,
    env: { HOME: dir, PATH: process.env.PATH, VECNET_BIN: bin, VECNET_CONFIG: '/other' },
    fetchSnapshot: async () => ({ version: 1, bindings: [admittedRow()] }) as unknown as import('../src/delivery/claude-status.ts').ClaudeSnapshot,
    transport: async () => 0,
  });
  t.after(() => adapter.stop());
  adapter.start();
  const lines = () => { try { return readFileSync(envLog, 'utf8').trim().split('\n').filter(Boolean); } catch { return []; } };
  const ackRead = (l: string) => l.includes(' inbox ') && l.includes('--limit 200') && !l.includes('--since');
  for (let i = 0; i < 200 && !(lines().some(l => l.includes('inbox')) && lines().some(l => l.includes('watch')) && lines().some(ackRead)); i++) await settle(25);
  const seen = lines();
  assert.ok(seen.some(l => l.includes(' inbox ') || l.includes('|--net p inbox')), `an inbox child ran: ${seen}`);
  assert.ok(seen.some(ackRead), `an ack-window read ran: ${seen}`);
  assert.ok(seen.some(l => l.includes('watch')), `a watch child ran: ${seen}`);
  for (const line of seen) {
    assert.equal(line.split('|')[0], BIND_CONFIG, `a child ran against the daemon default: ${line}`);
    // `inbox` would otherwise start a repair that points the user's hooks at this daemon's own CLI.
    assert.equal(line.split('|')[1], '0', `a child may start local maintenance: ${line}`);
  }
  await adapter.stop();
});

test('first admission baselines at head and promotes only later arrivals', async t => {
  const calls: Array<string | undefined> = [];
  let pages: ClaudeCandidatePage[] = [];
  const backlog = Array.from({ length: 40 }, (_, i) => deliveryEvent('e1.' + (i + 1), i + 1));
  const f = fixture(t, {
    fetchCandidates: async (_c, cursor) => {
      calls.push(cursor);
      // The hub answers `--since head` with no events and the head cursor;
      // any other read would expose the 40-event unacked backlog.
      if (cursor === 'head') return { events: [], nextCursor: 'e1.40' };
      return pages.shift() ?? { events: cursor === undefined ? backlog : [] };
    },
  }, { baselined: false });
  f.adapter.start();
  await settle();
  assert.deepEqual(calls, ['head'], 'the first admitted pass reads only the head');
  assert.equal(f.kv.claims().length, 0, 'no claim for the pre-admission backlog');
  assert.equal(f.transportCalls.length, 0, 'no transport for the pre-admission backlog');
  assert.equal(f.kv.scope(KEY)!.cursor, 'e1.40');
  assert.equal(f.kv.scope(KEY)!.generation, GEN);
  assert.ok(f.log.entries.some(e => e.msg === 'claude_delivery_scope_baselined'), 'the baseline is logged');

  // One wake after the baseline: exactly one claim, read since the head.
  pages = [{ events: [deliveryEvent('e1.41', 41)] }];
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  assert.equal(calls[1], 'e1.40', 'the next read continues from the baseline');
  assert.equal(f.kv.claims().length, 1, 'exactly the post-baseline arrival is claimed');
  assert.equal(f.transportCalls.length, 1);
  assert.equal(f.transportCalls[0].messageId, 'msg_' + ulid(41));
});

test('generation change rebaselines instead of replaying the window', async t => {
  const calls: Array<string | undefined> = [];
  const f = fixture(t, {
    fetchCandidates: async (_c, cursor) => {
      calls.push(cursor);
      if (cursor === 'head') return { events: [], nextCursor: 'e1.90' };
      return { events: [deliveryEvent('e1.5', 5), deliveryEvent('e1.6', 6)] };
    },
  });
  // The stored progress belongs to an older generation of this scope.
  f.kv.kv.set('claude-claims:scope:' + KEY, JSON.stringify({ v: 1, generation: OTHER_GEN, cursor: 'e1.4', blockedPendingLimit: false, updatedAt: 1000 }));
  f.adapter.start();
  await settle();
  assert.deepEqual(calls, ['head'], 'a generation change reads the head, never the old window');
  assert.equal(f.kv.claims().length, 0);
  assert.equal(f.transportCalls.length, 0);
  assert.deepEqual([f.kv.scope(KEY)!.generation, f.kv.scope(KEY)!.cursor], [GEN, 'e1.90']);

  // An empty cursor at the current generation also rebaselines.
  const g = fixture(t, {
    fetchCandidates: async (_c, cursor: string | undefined) => {
      (calls as Array<string | undefined>).push(cursor);
      return cursor === 'head' ? { events: [], nextCursor: 'e1.91' } : { events: [deliveryEvent('e1.5', 5)] };
    },
  });
  g.kv.kv.set('claude-claims:scope:' + KEY, JSON.stringify({ v: 1, generation: GEN, cursor: '', blockedPendingLimit: false, updatedAt: 1000 }));
  calls.length = 0;
  g.adapter.start();
  await settle();
  assert.deepEqual(calls, ['head'], 'an empty cursor reads the head');
  assert.equal(g.transportCalls.length, 0);
  assert.equal(g.kv.scope(KEY)!.cursor, 'e1.91');
});

test('re-admission at the same generation baselines at head and replays nothing', async t => {
  // Final-review fix: a scope that goes not-admitted -> admitted at the same
  // generation (canary disable/enable, a config-witness flap, a kill-switch
  // recovery) must not replay every wake from the gap. Native pointers are
  // for arrivals while the scope is admitted AND this adapter process runs.
  const calls: Array<string | undefined> = [];
  let pages: ClaudeCandidatePage[] = [];
  const f = fixture(t, {
    fetchCandidates: async (_c, cursor) => {
      calls.push(cursor);
      if (cursor === 'head') return { events: [], nextCursor: 'e1.43' };
      return pages.shift() ?? { events: [] };
    },
  });
  // A previous run of this scope left the cursor at e1.40; wakes 41-43 arrive
  // while the canary is off, so they are only reachable on the legacy path.
  f.kv.kv.set('claude-claims:scope:' + KEY, JSON.stringify({ v: 1, generation: GEN, cursor: 'e1.40', blockedPendingLimit: false, updatedAt: 1000 }));
  f.setSnapshot([admittedRow({ admission: { live: true, policy: true, version_qualified: true, canary: false, witness: true } })]);
  f.adapter.start();
  await settle();
  assert.equal(f.adapter.admitted().size, 0, 'the scope is not admitted');
  pages = [{ events: [deliveryEvent('e1.41', 41), deliveryEvent('e1.42', 42), deliveryEvent('e1.43', 43)] }];
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  assert.equal(f.transportCalls.length, 0, 'a not-admitted scope transports nothing');
  calls.length = 0;

  // The canary returns at the SAME generation: the re-admission baselines at
  // head before any transport, so 41-43 are never replayed natively. (No
  // watch exists to carry a wake yet, so the reload tick drives the pass.)
  f.setSnapshot([admittedRow()]);
  f.clock.advance(10_000);
  await settle();
  assert.deepEqual(calls, ['head'], 'the re-admitted pass reads only the head');
  assert.equal(f.kv.claims().length, 0, 'no claim for a wake from the not-admitted gap');
  assert.equal(f.transportCalls.length, 0, 'no transport for a wake from the not-admitted gap');
  assert.equal(f.kv.scope(KEY)!.cursor, 'e1.43');

  // A wake that arrives after the re-baseline is delivered exactly once.
  pages = [{ events: [deliveryEvent('e1.44', 44)] }];
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  assert.equal(f.transportCalls.length, 1, 'exactly the post-baseline wake is delivered');
  assert.equal(f.transportCalls[0].messageId, 'msg_' + ulid(44));
});

test('first admitted pass after adapter start baselines at head even with a stored cursor', async t => {
  // A daemon restart (or kill-switch recovery) begins with no in-memory
  // admission, so the first admitted pass re-baselines: anything that arrived
  // while this process was not running stays on the legacy path, and the
  // crash window (claim saved, progress not saved) is not re-staged.
  const calls: Array<string | undefined> = [];
  const f = fixture(t, {
    fetchCandidates: async (_c, cursor) => {
      calls.push(cursor);
      if (cursor === 'head') return { events: [], nextCursor: 'e1.7' };
      return { events: [deliveryEvent('e1.1', 1)] };
    },
  });
  // The fixture seeded a stored cursor at e1.0 for the current generation; a
  // resume from it would deliver e1.1 immediately.
  f.adapter.start();
  await settle();
  assert.deepEqual(calls, ['head'], 'the first admitted pass of this process reads only the head');
  assert.equal(f.kv.scope(KEY)!.cursor, 'e1.7');
  assert.equal(f.kv.claims().length, 0, 'nothing from before this start is staged');
  assert.equal(f.transportCalls.length, 0, 'nothing from before this start is transported');
});

test('failed baseline read stages nothing and retries', async t => {
  const calls: Array<string | undefined> = [];
  const answers: Array<ClaudeCandidatePage | undefined> = [undefined, { events: [] }, { events: [], nextCursor: 'e1.12' }];
  const f = fixture(t, {
    fetchCandidates: async (_c, cursor) => {
      calls.push(cursor);
      if (cursor !== 'head') return { events: [deliveryEvent('e1.3', 3)] };
      return answers.shift();
    },
  }, { baselined: false });
  f.adapter.start();
  await settle();
  // A failed read (no page) and a page without a head cursor both stage
  // nothing and persist nothing.
  assert.deepEqual(calls, ['head']);
  assert.equal(f.kv.scope(KEY), undefined, 'a failed baseline persists no progress');
  assert.equal(f.kv.claims().length, 0);
  assert.ok(f.log.entries.some(e => e.msg === 'claude_delivery_reconcile_failed'), 'the failure backs off');
  f.clock.advance(1000); // first backoff step
  await settle();
  assert.deepEqual(calls, ['head', 'head'], 'the next pass retries the baseline');
  assert.equal(f.kv.scope(KEY), undefined, 'a head page without next_cursor is not a baseline');
  f.clock.advance(2000);
  await settle();
  assert.deepEqual(calls, ['head', 'head', 'head']);
  assert.equal(f.kv.scope(KEY)!.cursor, 'e1.12', 'a good head read baselines');
  assert.equal(f.kv.claims().length, 0);
  assert.equal(f.transportCalls.length, 0, 'the baseline pass stages nothing');
});

test('claudeInboxArgs emits --since head for the baseline read', () => {
  assert.deepEqual(claudeInboxArgs({ profile: 'p', config: BIND_CONFIG, hubEndpoint: 'https://hub.example', caller: 'peer_A', recipient: 'peer_A' }, 'head'),
    ['--net', 'p', 'inbox', '--json', '--limit', '32', '--no-display-proof', '--since', 'head']);
});

test('admission requires the config witness and an absolute binding config', async t => {
  for (const [name, row] of [
    ['witness false', admittedRow({ admission: { live: true, policy: true, version_qualified: true, canary: true, witness: false } })],
    ['witness absent', admittedRow({ admission: { live: true, policy: true, version_qualified: true, canary: true } })],
    ['config absent', admittedRow({ scope: { profile: 'p', hub_identity: HUB_PIN, hub_endpoint: 'https://hub.example', caller: 'peer_A', recipient: 'peer_A' } })],
    ['config relative', admittedRow({ scope: { profile: 'p', config: 'bind/config.toml', hub_identity: HUB_PIN, hub_endpoint: 'https://hub.example', caller: 'peer_A', recipient: 'peer_A' } })],
  ] as const) {
    const f = fixture(t);
    f.setSnapshot([row]);
    f.setPages([{ events: [deliveryEvent('e1.1', 1)] }]);
    f.adapter.start();
    await settle();
    assert.equal(f.pool.recording.requests.length, 0, `${name}: no watch`);
    assert.equal(f.transportCalls.length, 0, `${name}: no transport`);
    assert.equal(f.adapter.admitted().size, 0, `${name}: not admitted`);
  }
});

test('a config or generation change reopens the scope watch', async t => {
  const f = fixture(t);
  f.adapter.start();
  await settle();
  assert.equal(f.pool.recording.requests.length, 1, 'one watch for the admitted scope');
  assert.equal(f.pool.recording.active(), 1);
  // The same key and generation, but the binding now names another config.
  f.setSnapshot([admittedRow({ scope: { profile: 'p', config: MOVED_CONFIG, hub_identity: HUB_PIN, hub_endpoint: 'https://hub.example', caller: 'peer_A', recipient: 'peer_A' } })]);
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  assert.equal(f.pool.recording.requests.length, 2, 'a config change reopens the watch');
  assert.equal(f.pool.recording.active(), 1, 'the prior subscription was released, not leaked');
  f.setSnapshot([admittedRow({ generation: OTHER_GEN, scope: { profile: 'p', config: MOVED_CONFIG, hub_identity: HUB_PIN, hub_endpoint: 'https://hub.example', caller: 'peer_A', recipient: 'peer_A' } })]);
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  assert.equal(f.pool.recording.requests.length, 3, 'a generation change reopens the watch');
  assert.equal(f.pool.recording.requests[2].revision, OTHER_GEN);
  assert.equal(f.pool.recording.active(), 1, 'the prior subscription was released, not leaked');
  // Unchanged: no reopen.
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  assert.equal(f.pool.recording.requests.length, 3, 'an unchanged scope keeps its watch');
  assert.equal(f.pool.recording.active(), 1);
});

test('a watch that ends at once waits longer each time, and the passes go on', async t => {
  const dir = mkdtempSync(join(tmpdir(), 'vn-claude-watch-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const config = join(dir, 'config.toml'); writeFileSync(config, 'a');
  let passes = 0;
  const f = fixture(t, { fetchSnapshot: async () => { passes++; return { version: 1, bindings: [admittedRow({ scope: { ...admittedRow().scope, config } })] } as unknown as import('../src/delivery/claude-status.ts').ClaudeSnapshot; } });
  const { recording } = f.pool, scope = 'exclusive:claude:' + KEY; let works = false;
  const turn = () => new Promise(resolve => setImmediate(resolve));
  const pass = async (seconds: number) => { for (let i = 0; i < seconds; i++) {
    f.clock.advance(1000); for (let n = 0; n < 5; n++) await turn();
    if (!works) recording.end(scope, { kind: 'reconnect', code: 1 });
  } };
  const told = () => f.log.entries.filter(e => /^claude_delivery_watch_(failing|recovered)$/.test(e.msg));
  f.adapter.start(); await settle(); recording.end(scope, { kind: 'reconnect', code: 1 });
  await pass(20); assert.ok(recording.requests.length >= 4 && recording.requests.length <= 6, `got ${recording.requests.length} watches in 20 seconds`);
  assert.deepEqual(told(), [{ level: 'warn', msg: 'claude_delivery_watch_failing', meta: { scope: KEY, failures: 3, code: 1 } }]);
  await pass(280); assert.ok(recording.requests.length <= 12, `got ${recording.requests.length} watches in five minutes`);
  assert.ok(passes >= 30, `got ${passes} passes`); assert.equal(told().length, 1);
  // A message that comes meanwhile does not wait for the watch.
  f.setPages([{ events: [deliveryEvent('e1.1', 1)] }]); await pass(10); assert.equal(f.transportCalls.length, 1);
  const before = recording.requests.length; works = true; writeFileSync(config, 'repaired'); await pass(2);
  assert.equal(recording.requests.length, before + 1); await pass(70); assert.equal(recording.requests.length, before + 1);
  assert.deepEqual(told()[1], { level: 'warn', msg: 'claude_delivery_watch_recovered', meta: { scope: KEY } }); assert.equal(told().length, 2);
  recording.end(scope, { kind: 'reconnect' }); await f.adapter.stop(); const last = recording.requests.length;
  f.clock.advance(300_000); await settle(); assert.equal(recording.requests.length, last, 'nothing is started after stop');
});

test('a new generation does not wait for the delay of the old one', async t => {
  const f = fixture(t), { recording } = f.pool, scope = 'exclusive:claude:' + KEY; let failing = true;
  const pass = async (count: number) => { for (let i = 0; i < count; i++) { await seconds(f, 1); if (failing) recording.end(scope, { kind: 'reconnect', code: 1 }); } };
  f.adapter.start(); await settle(); recording.end(scope, { kind: 'reconnect', code: 1 }); await pass(65);
  const before = recording.requests.length; failing = false; f.setSnapshot([admittedRow({ generation: OTHER_GEN })]);
  await pass(10); assert.deepEqual(recording.requests.slice(before).map(r => r.revision), [OTHER_GEN], 'its watch starts at the next pass');
  await pass(120); assert.equal(recording.requests.length, before + 1);
});

test('a watch whose command cannot be built is not warned of at every try', async t => {
  const log = memoryLog(), pool = createWatchPool({ log }); t.after(() => pool.close());
  const f = fixture(t, { pool, log, env: { HOME: '/nonexistent', VECNET_BIN: '/nonexistent/\0vecnet' } });
  f.adapter.start(); await settle(); await seconds(f, 300);
  assert.deepEqual(log.entries.filter(e => e.level === 'warn'), [{ level: 'warn', msg: 'claude_delivery_watch_failing', meta: { scope: KEY, failures: 3 } }]);
});

test('a head page carrying events is not a baseline: it retries', async t => {
  // The hub resolves `head` and reads the page in separate snapshots: an
  // arrival in between comes back on the head page with next_cursor past
  // it. Baselining there would skip it forever, so the pass refuses it.
  const calls: Array<string | undefined> = [];
  const answers: ClaudeCandidatePage[] = [
    { events: [deliveryEvent('e1.5', 5)], nextCursor: 'e1.5' },
    { events: [], nextCursor: 'e1.5' },
  ];
  const f = fixture(t, {
    fetchCandidates: async (_c, cursor) => {
      calls.push(cursor);
      return cursor === 'head' ? answers.shift() : { events: [] };
    },
  }, { baselined: false });
  f.adapter.start();
  await settle();
  assert.deepEqual(calls, ['head']);
  assert.equal(f.kv.scope(KEY), undefined, 'a non-empty head page persists no baseline');
  assert.equal(f.kv.claims().length, 0);
  f.clock.advance(1000);
  await settle();
  assert.deepEqual(calls, ['head', 'head'], 'the next pass retries the baseline');
  assert.equal(f.kv.scope(KEY)!.cursor, 'e1.5', 'an empty head page baselines');
  assert.equal(f.transportCalls.length, 0);
});

// Phase 2 task 6: claim ledger hygiene. Ack observation is the first and only
// hubAckObserved writer and is strictly read-only; retirement runs in the
// claim's own scope lane; a fence sweep drains every claim whose scope is no
// longer admitted, even when nothing is admitted; a pass is linear in claims.

type AckWindow = { deliveryIds: Set<string>; complete: boolean } | undefined;

function settledClaim(id: string, over: Partial<ClaudeClaimRecord> = {}): ClaudeClaimRecord {
  return seededClaim({ deliveryId: id, messageId: 'msg_' + ulid(Number(id.replace(/\D/g, '')) || 70), state: 'released',
    disposition: 'attempted', dispositionReason: 'write_completed_no_presentation_proof', ...over });
}

test('a complete acked window marks and then retires settled tombstones of its own scope only', async t => {
  const foreign = 'ee'.repeat(32);
  const reads: string[] = [];
  const f = fixture(t, {
    fetchAckWindow: async c => { reads.push(c.profile); return { deliveryIds: new Set(['dly_still']), complete: true }; },
  });
  for (const [id, over] of [
    ['dly_acked', {}],
    ['dly_refused', { state: 'refused', disposition: 'refused', dispositionReason: 'connect_refused_or_timeout' }],
    ['dly_held', { state: 'held', disposition: 'held', dispositionReason: 'inbox_only', priority: 'hold' }],
    ['dly_still', {}],
  ] as const) f.kv.kv.set('claude-claims:claim:' + id, JSON.stringify(settledClaim(id, over as Partial<ClaudeClaimRecord>)));
  // An already-acked row of another (not admitted) scope: never this lane's.
  f.kv.kv.set('claude-claims:claim:dly_foreign', JSON.stringify(settledClaim('dly_foreign', { scope: foreign, hubAckObserved: true })));
  f.adapter.start();
  await settle();
  assert.equal(reads.length, 1, 'one ack-window read for the admitted scope');
  const after = new Map(f.kv.claims().map(c => [c.deliveryId, c]));
  for (const id of ['dly_acked', 'dly_refused', 'dly_held']) {
    assert.equal(after.get(id), undefined, `${id} acked by the hub and settled: retired`);
  }
  assert.ok(after.get('dly_still'), 'a delivery still in the unacked window survives');
  assert.notEqual(after.get('dly_still')!.hubAckObserved, true, 'and is not marked');
  assert.ok(after.get('dly_foreign'), 'a foreign scope\'s acked row is never retired by this lane');
  assert.ok(f.log.entries.some(e => e.msg === 'claude_delivery_claim_retired'));
});

test('an incomplete window marks nothing', async t => {
  const f = fixture(t, {
    fetchAckWindow: async () => ({ deliveryIds: new Set<string>(), complete: false }),
  });
  f.kv.kv.set('claude-claims:claim:dly_a1', JSON.stringify(settledClaim('dly_a1')));
  f.kv.kv.set('claude-claims:claim:dly_a2', JSON.stringify(settledClaim('dly_a2', { state: 'uncertain', disposition: 'uncertain', dispositionReason: 'write_failed_or_outcome_unknown' })));
  const before = [...f.kv.raw.entries()].filter(([k]) => k.startsWith('claude-claims:claim:'));
  f.adapter.start();
  await settle();
  const after = [...f.kv.raw.entries()].filter(([k]) => k.startsWith('claude-claims:claim:'));
  assert.deepEqual(after, before, 'an incomplete window changes no claim byte');
  // A failed read (no window) also changes nothing.
  const g = fixture(t, { fetchAckWindow: async () => undefined });
  g.kv.kv.set('claude-claims:claim:dly_a1', JSON.stringify(settledClaim('dly_a1')));
  const raw = g.kv.raw.get('claude-claims:claim:dly_a1');
  g.adapter.start();
  await settle();
  assert.equal(g.kv.raw.get('claude-claims:claim:dly_a1'), raw);
});

test('uncertain claims are marked but never retired', async t => {
  const f = fixture(t, {
    fetchAckWindow: async () => ({ deliveryIds: new Set<string>(), complete: true }),
  });
  f.kv.kv.set('claude-claims:claim:dly_u1', JSON.stringify(settledClaim('dly_u1', {
    state: 'uncertain', disposition: 'uncertain', dispositionReason: 'write_failed_or_outcome_unknown' })));
  f.adapter.start();
  await settle();
  f.clock.advance(60_000); await settle(); // A second observation and pass.
  const claim = f.kv.claim('dly_u1')!;
  assert.ok(claim, 'an uncertain claim is never retired');
  assert.equal(claim.hubAckObserved, true, 'but the hub ack is recorded for the operator');
  assert.equal(claim.state, 'uncertain');
});

test('ack observation never posts ack or receipts', unixChild, async t => {
  const dir = mkdtempSync(join(tmpdir(), 'vn-claude-ack-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const bin = join(dir, 'vecnet'), argvLog = join(dir, 'argv.log');
  writeFileSync(bin, ['#!/bin/sh', `printf '%s\\n' "$*" >> ${JSON.stringify(argvLog)}`,
    `printf '%s\\n' '{"events":[],"next_cursor":"e1.3"}'`, ''].join('\n'), { mode: 0o700 });
  const f = fixture(t, {
    env: { HOME: dir, PATH: process.env.PATH, VECNET_BIN: bin },
    fetchCandidates: undefined, fetchAckWindow: undefined, // The real pinned inbox children.
  });
  f.kv.kv.set('claude-claims:claim:dly_s1', JSON.stringify(settledClaim('dly_s1')));
  f.adapter.start();
  const lines = () => { try { return readFileSync(argvLog, 'utf8').trim().split('\n').filter(Boolean); } catch { return []; } };
  for (let i = 0; i < 200 && !lines().some(l => l.includes('--limit 200')); i++) await settle(25);
  const seen = lines();
  const ack = seen.find(l => l.includes('--limit 200'));
  assert.ok(ack, `the ack window was read: ${seen}`);
  assert.deepEqual(ack!.split(' '), ['--net', 'p', 'inbox', '--json', '--limit', '200', '--no-display-proof'],
    'the ack read is a plain inbox read from the acked cursor');
  for (const line of seen) {
    const argv = line.split(' ');
    assert.ok(!argv.includes('--ack') && !argv.includes('ack') && !argv.includes('receipt') && !argv.includes('--auto-ack'),
      `a child acked or posted a receipt: ${line}`);
  }
  // The child logs its arguments before it answers.
  for (let i = 0; i < 200 && f.kv.claim('dly_s1') !== undefined; i++) await settle(25);
  assert.equal(f.kv.claim('dly_s1'), undefined, 'an empty complete window retires the settled tombstone');
});

test('disabling the lone admitted scope drains reserved rows', async t => {
  const f = fixture(t);
  f.setSnapshot([admittedRow({ admission: { live: true, policy: false, version_qualified: true, canary: true, witness: true } })]);
  f.kv.kv.set('claude-claims:claim:dly_r1', JSON.stringify(seededClaim({ deliveryId: 'dly_r1' })));
  f.kv.kv.set('claude-claims:claim:dly_r2', JSON.stringify(seededClaim({ deliveryId: 'dly_r2', scope: 'ee'.repeat(32) })));
  f.kv.kv.set('claude-claims:claim:dly_t1', JSON.stringify(seededClaim({ deliveryId: 'dly_t1', state: 'attempting' })));
  f.kv.kv.set('claude-claims:claim:dly_k1', JSON.stringify(settledClaim('dly_k1')));
  f.adapter.start();
  await settle();
  assert.equal(f.adapter.admitted().size, 0, 'nothing is admitted');
  assert.equal(f.transportCalls.length, 0, 'a drained claim is never sent');
  for (const id of ['dly_r1', 'dly_r2']) {
    const c = f.kv.claim(id)!;
    assert.deepEqual([c.state, c.disposition, c.dispositionReason], ['released', 'released', 'fenced_scope_not_admitted'], id);
  }
  const t1 = f.kv.claim('dly_t1')!;
  assert.deepEqual([t1.state, t1.disposition, t1.dispositionReason], ['uncertain', 'uncertain', 'restart_may_have_written']);
  assert.equal(f.kv.claim('dly_k1')!.state, 'released', 'a settled tombstone is left as it was');
  assert.equal(f.kv.claim('dly_k1')!.dispositionReason, 'write_completed_no_presentation_proof');
});

test('a pass is linear in claims', async t => {
  // A counting kv over a plain map: 200 settled tombstones plus 32 staged
  // wakes in one pass (one snapshot, one page, one ack window).
  const map = new Map<string, string>();
  let gets = 0;
  const counted: KeyValue = {
    get: k => { gets++; return map.get(k); },
    set: (k, v) => { map.set(k, v); },
    delete: k => { map.delete(k); },
    keys: (prefix = '') => [...map.keys()].filter(k => k.startsWith(prefix)),
  };
  map.set('claude-claims:scope:' + KEY, JSON.stringify({ v: 1, generation: GEN, cursor: 'e1.0', blockedPendingLimit: false, updatedAt: 1000 }));
  for (let i = 0; i < 200; i++) {
    const id = 'dly_' + ulid(1000 + i);
    map.set('claude-claims:claim:' + id, JSON.stringify(settledClaim(id, { messageId: 'msg_' + ulid(1000 + i) })));
  }
  const events = Array.from({ length: 32 }, (_, i) => deliveryEvent('e1.' + (i + 1), i + 1));
  let served = false;
  const f = fixture(t, {
    kv: counted,
    fetchCandidates: async (_c, cursor) => {
      if (cursor === 'head') return { events: [], nextCursor: 'e1.0' };
      if (served) return { events: [] };
      served = true;
      return { events };
    },
  }, { baselined: false });
  f.adapter.start();
  await settle(); // Pass 1: the establishing baseline (one claim scan).
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle(150); // Pass 2: one page, one ack window, 32 staged wakes.
  const delivered = [...map.values()].filter(v => v.includes('"write_completed_no_presentation_proof"')).length;
  assert.equal(delivered, 232, 'all 32 staged wakes were delivered beside the 200 tombstones');
  assert.ok(served, 'the one page was staged');
  // Two passes, each linear: one claim scan (200 gets) per pass plus a
  // bounded handful of gets per staged attempt.
  assert.ok(gets <= 2 * 200 + 4 * 32, `two passes made ${gets} kv.get calls, want <= ${2 * 200 + 4 * 32}`);
});

test('a rejected stored cursor rebaselines; a transient failure keeps the cursor', async t => {
  const calls: Array<string | undefined> = [];
  const headCursors = ['e1.0', 'e2.0']; // The establishing baseline, then the rebaseline.
  let mode: 'rejected' | 'transient' = 'rejected';
  const f = fixture(t, {
    fetchCandidates: async (_c, cursor) => {
      calls.push(cursor);
      if (cursor === 'head') return { events: [], nextCursor: headCursors.shift() };
      return mode === 'rejected' ? { events: [], cursorRejected: true } : undefined;
    },
  });
  f.adapter.start();
  await settle(); // The first pass of this process establishes the baseline.
  assert.deepEqual(calls, ['head']);
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  assert.deepEqual(calls, ['head', 'e1.0', 'head'], 'a rejected cursor reads the head in the same pass');
  assert.equal(f.kv.scope(KEY)!.cursor, 'e2.0', 'the scope rebaselined');
  assert.equal(f.kv.claims().length, 0, 'the rebaseline stages nothing');
  assert.ok(f.log.entries.some(e => e.msg === 'claude_delivery_scope_baselined'));
  assert.ok(!f.log.entries.some(e => e.msg === 'claude_delivery_reconcile_failed'), 'a rebaseline is not a failure');

  mode = 'transient';
  calls.length = 0;
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle();
  assert.deepEqual(calls, ['e2.0'], 'a transient failure never reads the head');
  assert.equal(f.kv.scope(KEY)!.cursor, 'e2.0', 'and keeps the stored cursor');
  assert.ok(f.log.entries.some(e => e.msg === 'claude_delivery_reconcile_failed'), 'a transient failure backs off');
});

/** The real CLI's stderr and exit code for a hub cursor refusal, pinned
 * against a loopback hub by internal/cli TestInboxCursorRefusalStderr. */
const CURSOR_ERRORS = JSON.parse(readFileSync(new URL('./fixtures/cli-cursor-errors.json', import.meta.url), 'utf8')) as
  { exit: number; purged: string; malformed: string };

test('the inbox child reports a purged or malformed cursor as rejected, anything else as a failure', unixChild, async t => {
  const dir = mkdtempSync(join(tmpdir(), 'vn-claude-purge-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const coordinates = { profile: 'p', config: BIND_CONFIG, hubEndpoint: 'https://hub.example', caller: 'peer_A', recipient: 'peer_A' };
  /** A stub CLI that writes exactly `stderr` and exits `code`. */
  const run = async (stderr: string, code: number, cursor: string | undefined = 'e1.5') => {
    const id = randomUUID(), bin = join(dir, 'vecnet-' + id), text = join(dir, 'stderr-' + id);
    writeFileSync(text, stderr);
    writeFileSync(bin, `#!/bin/sh\ncat ${JSON.stringify(text)} >&2\nexit ${code}\n`, { mode: 0o700 });
    return spawnClaudeInbox({ HOME: dir, PATH: process.env.PATH, VECNET_BIN: bin }, fakeClock(1000))(coordinates, cursor);
  };
  const rejected = { events: [], cursorRejected: true };
  assert.deepEqual(await run(CURSOR_ERRORS.purged, CURSOR_ERRORS.exit), rejected, 'the real purged/foreign-epoch refusal');
  assert.deepEqual(await run(CURSOR_ERRORS.malformed, CURSOR_ERRORS.exit), rejected, 'the real malformed-cursor refusal');
  assert.equal(await run(CURSOR_ERRORS.purged, 3), undefined, 'a network exit is transient');
  assert.equal(await run('rate_limited: slow down\n', 2), undefined, 'another hub error is transient');
  assert.equal(await run('invalid_value: limit must be positive\n', 2), undefined, 'a non-cursor validation error is transient');
  assert.equal(await run('note: ' + CURSOR_ERRORS.purged, 2), undefined, 'the code must start the line');
  assert.equal(await run(CURSOR_ERRORS.purged, 2, 'head'), undefined, 'a head read is never a cursor refusal');
  assert.equal(await run(CURSOR_ERRORS.purged, 2, ''), undefined, 'nor is a read from the acked cursor (no --since)');
});

test('spawnClaudeInbox resolves undefined on real EMFILE or missing pipes and leaves no timer', async () => {
  const coordinates = { profile: 'p', config: BIND_CONFIG, hubEndpoint: 'https://hub.example', caller: 'peer_A', recipient: 'peer_A' };
  const countingClock = () => {
    let activeTimers = 0;
    const base = fakeClock(1000);
    return {
      active: () => activeTimers,
      clock: {
        ...base,
        timer(ms: number, fn: () => void) {
          activeTimers++;
          let live = true;
          const handle = base.timer(ms, () => { if (live) { live = false; activeTimers--; } fn(); });
          return { cancel() { if (live) { live = false; activeTimers--; } handle.cancel(); } };
        },
      },
    };
  };
  for (const [label, makeChild] of [
    ['EMFILE', () => refusedStart('EMFILE')],
    ['ENOMEM', () => refusedStart('ENOMEM')],
    ['missing-stderr', () => Object.assign(new EventEmitter(), { pid: undefined, stdin: undefined, stdout: new PassThrough(), stderr: undefined, exitCode: null, signalCode: null }) as unknown as ChildProcess],
    ['missing-stdout', () => Object.assign(new EventEmitter(), { pid: undefined, stdin: undefined, stdout: undefined, stderr: new PassThrough(), exitCode: null, signalCode: null }) as unknown as ChildProcess],
  ] as const) {
    const tracked = countingClock();
    const got = await spawnClaudeInbox({ HOME: tmpdir(), PATH: process.env.PATH, VECNET_BIN: process.execPath }, tracked.clock,
      (() => makeChild()) as unknown as typeof spawn)(coordinates, undefined);
    assert.equal(got, undefined, label);
    assert.equal(tracked.active(), 0, `${label}: no timer left behind`);
  }
  if (process.platform === 'win32') return;
  const { spawnSync } = await import('node:child_process');
  const adapterUrl = new URL('../src/delivery/claude-adapter.ts', import.meta.url).href;
  const script = `
    import { openSync, closeSync } from 'node:fs';
    import { tmpdir } from 'node:os';
    import { spawnClaudeInbox } from ${JSON.stringify(adapterUrl)};
    const uncaught = [];
    process.on('uncaughtException', e => uncaught.push(String(e)));
    process.on('unhandledRejection', e => uncaught.push(String(e)));
    let activeTimers = 0;
    const clock = {
      now: () => 1000,
      timer(ms, fn) {
        activeTimers++;
        let live = true;
        const id = setTimeout(() => { if (live) { live = false; activeTimers--; } fn(); }, ms);
        return { cancel() { if (live) { live = false; activeTimers--; clearTimeout(id); } } };
      },
      sleep: () => Promise.resolve(),
    };
    const fds = [];
    try { while (true) fds.push(openSync('/dev/null', 'r')); } catch {}
    let got, err = null;
    try {
      got = await spawnClaudeInbox({ HOME: tmpdir(), PATH: process.env.PATH, VECNET_BIN: process.execPath }, clock)(
        { profile: 'p', config: ${JSON.stringify(BIND_CONFIG)}, hubEndpoint: 'https://hub.example', caller: 'peer_A', recipient: 'peer_A' }, undefined);
    } catch (e) { err = String(e); }
    for (const fd of fds) closeSync(fd);
    await new Promise(r => setImmediate(r));
    const activeTimeouts = process.getActiveResourcesInfo().filter(r => r === 'Timeout').length;
    await new Promise(r => setTimeout(r, 50));
    process.stdout.write(JSON.stringify({ got: got === undefined ? 'undefined' : got, err, activeTimers, activeTimeouts, uncaught }));
  `;
  const res = spawnSync('bash', ['-c', 'ulimit -n 64 && exec "$@"', '_',
    process.execPath, '--disable-warning=ExperimentalWarning', '--input-type=module', '-e', script],
    { encoding: 'utf8', timeout: 15_000 });
  assert.equal(res.status, 0, res.stderr);
  assert.deepEqual(JSON.parse(res.stdout), { got: 'undefined', err: null, activeTimers: 0, activeTimeouts: 0, uncaught: [] });
});

// Task 6 fix round: an operator resolution racing the ack read must never be
// lost. The ack observation marks a copy, never the index row; a refused
// (superseded) write refreshes the index from the kv; retirement re-reads
// and deletes only the exact bytes it last saw.

for (const [name, resolution] of [
  ['--retry', (c: ClaudeClaimRecord): ClaudeClaimRecord => ({ ...c, state: 'reserved', disposition: undefined, dispositionReason: undefined,
    attemptId: 'b'.repeat(32), updatedAt: 777_777 })],
  ['--keep-inbox', (c: ClaudeClaimRecord): ClaudeClaimRecord => ({ ...c, state: 'held', disposition: 'held',
    dispositionReason: 'operator_keep_inbox', updatedAt: 777_777 })],
] as const) {
  test(`an operator resolve ${name} racing the ack read survives byte-identical`, async t => {
    let operatorRaw: string | undefined;
    let f!: Fixture;
    f = fixture(t, {
      fetchAckWindow: async () => {
        // The operator's `claude resolve` lands while the ack read is out.
        const current = f.kv.claim('dly_u7')!;
        const next = JSON.parse(JSON.stringify(resolution(current))) as Record<string, unknown>;
        for (const k of Object.keys(next)) if (next[k] === undefined) delete next[k];
        operatorRaw = JSON.stringify(next);
        f.kv.kv.set('claude-claims:claim:dly_u7', operatorRaw);
        return { deliveryIds: new Set<string>(), complete: true };
      },
    });
    // A settled, retirable tombstone the hub has acked: before the fix the
    // stale in-memory copy kept the mark after its save was refused, and
    // retirement then deleted the operator's freshly resolved row.
    f.kv.kv.set('claude-claims:claim:dly_u7', JSON.stringify(settledClaim('dly_u7', {
      state: 'refused', disposition: 'refused', dispositionReason: 'connect_refused_or_timeout' })));
    f.adapter.start();
    await settle();
    assert.ok(operatorRaw, 'the race was staged');
    assert.equal(f.kv.raw.get('claude-claims:claim:dly_u7'), operatorRaw, 'the operator row survives the pass byte-identical');
    assert.ok(f.log.entries.some(e => e.msg === 'claude_delivery_claim_superseded'), 'the refused write is surfaced');
    assert.ok(!f.log.entries.some(e => e.msg === 'claude_delivery_claim_retired'), 'nothing was retired');
  });
}

test('a superseded write refreshes the index from the kv', async t => {
  let f!: Fixture;
  let reads = 0;
  f = fixture(t, {
    fetchAckWindow: async () => {
      reads++;
      if (reads === 1) {
        // Operator re-resolves to held during the first ack read.
        const c = f.kv.claim('dly_x1')!;
        f.kv.kv.set('claude-claims:claim:dly_x1', JSON.stringify({ ...c, state: 'held', disposition: 'held', dispositionReason: 'operator_keep_inbox', updatedAt: 888 }));
      }
      return { deliveryIds: new Set<string>(), complete: true };
    },
  });
  f.kv.kv.set('claude-claims:claim:dly_x1', JSON.stringify(settledClaim('dly_x1', {
    state: 'refused', disposition: 'refused', dispositionReason: 'connect_refused_or_timeout' })));
  f.adapter.start();
  await settle();
  // Pass 1: the mark was refused; the refreshed index holds the operator's
  // held row (unmarked), so nothing is retired.
  assert.equal(f.kv.claim('dly_x1')!.state, 'held');
  assert.notEqual(f.kv.claim('dly_x1')!.hubAckObserved, true);
  // Pass 2, a minute later: the refreshed row is marked and, being settled,
  // retired — proof the index followed the kv rather than the stale copy.
  f.clock.advance(60_000);
  await settle();
  assert.equal(reads, 2);
  assert.equal(f.kv.claim('dly_x1'), undefined, 'the refreshed held row is observed and retired next time');
});

test('retirement re-reads: an already-flagged tombstone resolved mid-read survives', async t => {
  // The row is flagged and retirable before the pass, so marking skips it
  // and nothing else writes it: only retirement's own re-read protects it.
  let operatorRaw: string | undefined;
  let f!: Fixture;
  f = fixture(t, {
    fetchAckWindow: async () => {
      const c = f.kv.claim('dly_f1')!;
      operatorRaw = JSON.stringify({ ...c, state: 'reserved', attemptId: 'c'.repeat(32), hubAckObserved: false, updatedAt: 999_999 });
      f.kv.kv.set('claude-claims:claim:dly_f1', operatorRaw);
      return { deliveryIds: new Set<string>(), complete: true };
    },
    transport: async () => 4,
  });
  f.kv.kv.set('claude-claims:claim:dly_f1', JSON.stringify(settledClaim('dly_f1', {
    state: 'refused', disposition: 'refused', dispositionReason: 'connect_refused_or_timeout', hubAckObserved: true })));
  f.adapter.start();
  await settle();
  assert.ok(operatorRaw);
  assert.ok(f.kv.claim('dly_f1'), 'the re-armed operator row is never deleted');
  assert.ok(!f.log.entries.some(e => e.msg === 'claude_delivery_claim_retired'), 'nothing was retired');
});

test('a superseded write refreshes the index within the pass (pending cap follows the kv)', async t => {
  // 128 uncertain claims fill the cap. During the ack read the operator
  // resolves one to held; that row's mark is refused as superseded and the
  // refreshed index frees one slot, so this same pass stages the new wake.
  let f!: Fixture;
  f = fixture(t, {
    fetchAckWindow: async () => {
      const c = f.kv.claim('dly_' + ulid(2000))!;
      f.kv.kv.set('claude-claims:claim:dly_' + ulid(2000), JSON.stringify({ ...c, state: 'held', disposition: 'held',
        dispositionReason: 'operator_keep_inbox', updatedAt: 999_999 }));
      // Every claim stays in the unacked window except the resolved one, so
      // no other uncertain claim is marked (marking does not free a slot).
      const ids = new Set<string>();
      for (let i = 1; i < CLAUDE_PENDING_LIMIT; i++) ids.add('dly_' + ulid(2000 + i));
      return { deliveryIds: ids, complete: true };
    },
  });
  for (let i = 0; i < CLAUDE_PENDING_LIMIT; i++) {
    const id = 'dly_' + ulid(2000 + i);
    f.kv.kv.set('claude-claims:claim:' + id, JSON.stringify(settledClaim(id, { messageId: 'msg_' + ulid(2000 + i),
      state: 'uncertain', disposition: 'uncertain', dispositionReason: 'write_failed_or_outcome_unknown' })));
  }
  f.setPages([{ events: [deliveryEvent('e1.1', 1)] }]);
  f.adapter.start();
  await settle(); // Baseline-only first pass (the ack read resolves one claim).
  f.pool.recording.notify('exclusive:claude:' + KEY, { priority: 'wake' });
  await settle(60);
  assert.equal(f.kv.claim('dly_' + ulid(2000))!.state, 'held', 'the operator resolution stands');
  assert.equal(f.transportCalls.length, 1, 'the freed slot staged the new wake in the same pass');
  assert.equal(f.kv.scope(KEY)!.blockedPendingLimit, false);
});

test('a pass with an unreadable snapshot drains nothing', async t => {
  // Unknown admission is not "not admitted": no fence sweep may run.
  const f = fixture(t);
  f.setSnapshotUnavailable();
  f.kv.kv.set('claude-claims:claim:dly_r1', JSON.stringify(seededClaim({ deliveryId: 'dly_r1' })));
  f.kv.kv.set('claude-claims:claim:dly_t1', JSON.stringify(seededClaim({ deliveryId: 'dly_t1', state: 'attempting' })));
  const before = [...f.kv.raw.entries()].filter(([k]) => k.startsWith('claude-claims:claim:'));
  f.adapter.start();
  await settle();
  const after = [...f.kv.raw.entries()].filter(([k]) => k.startsWith('claude-claims:claim:'));
  assert.deepEqual(after, before, 'no claim byte changes on an unproven pass');
  assert.equal(f.transportCalls.length, 0);
  assert.ok(f.log.entries.some(e => e.msg === 'claude_delivery_reconcile_failed'), 'the unproven pass backs off');
});
