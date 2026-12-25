import test from 'node:test';
import assert from 'node:assert/strict';
import { validateSchema } from '../../src/contract/metadata.ts';
import { WAIT, PERMISSION_SCHEMA, until, setup, launch, status, running, delivered, waitReply, permissionRequest } from './harness.ts';

test('5. approval: allow once, escalate to an operator thread, expiry denies', async t => {
  const env = await setup(t);
  const l = await running(env);
  const prompt = (id: string) => env.requester.waitFor(e => {
    const m = delivered(e);
    return m?.kind === 'approval_request' && m.content.text.includes(`(${id})`) ? m : undefined;
  }, WAIT, `approval_request ${id}`);

  // 1. Allowed once by the requester.
  const first = env.fake().requestPermission(l.jobId, permissionRequest(env, 'p1'));
  const card = await prompt('p1');
  assert.equal(card.thread_id, l.thread);
  assert.equal(card.in_reply_to, l.launchId);
  assert.equal(card.priority, 'wake');
  assert.deepEqual(card.approval_request!.options, ['allow once', 'deny', 'escalate']);
  assert.match(card.approval_request!.question, /Write .*README\.md/);
  const permission = card.metadata['launch.permission'];
  assert.deepEqual(validateSchema(PERMISSION_SCHEMA, permission), []);
  assert.ok(Buffer.byteLength(JSON.stringify(permission)) < 6 * 1024);
  await env.requester.respond(card, 'allow once');
  assert.deepEqual(await first, { optionId: 'opt-allow', decidedBy: env.requester.peerId });

  // 2. Escalated: an operator prompt in a new escalation thread; the operator answers there.
  const second = env.fake().requestPermission(l.jobId, permissionRequest(env, 'p2'));
  const card2 = await prompt('p2');
  await env.requester.respond(card2, 'escalate');
  const opCard = await env.operator.waitFor(e => {
    const m = delivered(e);
    return m?.kind === 'approval_request' && m.content.text.includes('(p2)') ? m : undefined;
  }, WAIT, 'operator approval_request');
  assert.notEqual(opCard.thread_id, l.thread);
  assert.equal(opCard.metadata['launch.escalated_from'], card2.approval_request!.approval_id);
  assert.equal(opCard.metadata['launch.job_id'], l.jobId);
  assert.deepEqual(opCard.metadata['launch.permission'], card2.metadata['launch.permission']);
  assert.deepEqual(opCard.approval_request!.options, ['allow once', 'deny']);
  // The card can arrive before the launcher has read the hub's reply to its own
  // post. Until then it does not know the thread, and would drop the answer.
  const opId = opCard.approval_request!.approval_id;
  await until(() => env.inspect(ledger => ledger.approval(opId)?.threadId === opCard.thread_id), 'the launcher to record the escalation thread');
  await env.operator.respond(opCard, 'allow once');
  assert.deepEqual(await second, { optionId: 'opt-allow', decidedBy: env.operator.peerId });
  const jobThread = await env.requester.history(l.thread);
  assert.ok(jobThread.every(m => !m.recipients.includes(env.operator.peerId)), 'the locked job thread never gains the operator');

  // 3. Unanswered: the parent prompt expires to the backend's deny option.
  const third = env.fake().requestPermission(l.jobId, permissionRequest(env, 'p3'));
  await prompt('p3');
  env.clock.shift(60_000);
  assert.deepEqual(await third, { optionId: 'opt-deny', decidedBy: 'expired' });
});

test('6. cancel reaches the hub: interrupt and settle, a cancelled report the hub accepts', async t => {
  const env = await setup(t);
  const l = await running(env);
  await env.requester.send({ thread_id: l.thread, in_reply_to: l.launchId, kind: 'job_status', priority: 'wake',
    content: { text: 'cancel' }, job_status: { job_id: l.jobId, sequence: 100, state: 'cancelled' } });
  const cancelled = await status(env, l.jobId, 'cancelled');
  assert.equal(cancelled.sender, env.launcher.peerId);
  const s = env.fake().sessions()[0];
  assert.ok(s.interrupts >= 1);
  assert.equal(s.settles, 1);
  // The requester's sequence is not the job's: the launcher's report is accepted as sequence 3.
  const history = await env.requester.history(l.thread);
  const reports = history.filter(m => m.kind === 'job_status' && m.sender === env.launcher.peerId).map(m => [m.job_status!.sequence, m.job_status!.state]);
  assert.deepEqual(reports, [[1, 'accepted'], [2, 'running'], [3, 'cancelled']]);
});

test('7. idle park and settle: park at about 2 s, settle at about 4 s, succeeded idle_wrapup', async t => {
  const env = await setup(t);
  const l = await running(env);
  // The idle window starts when the backend turn ends. Watch it from there: a
  // reply that takes seconds to arrive must not hide the park.
  const start = Date.now();
  env.fake().finishTurn(l.jobId, 'all done');
  let parkedAt = 0, settledAt = 0;
  await until(() => {
    const s = env.fake().sessions()[0];
    if (!parkedAt && s.parks > 0) parkedAt = Date.now() - start;
    if (!settledAt && s.settles > 0) settledAt = Date.now() - start;
    return settledAt > 0;
  }, 'idle settle', 12_000);
  // daemon.test.ts pins the 2 s / 4 s boundaries with the injected Clock.
  // This real-hub smoke check also allows for build-box and HTTP scheduling.
  assert.ok(parkedAt >= 1500 && parkedAt <= 8000, `parked after ${parkedAt} ms`);
  assert.ok(settledAt >= 3500 && settledAt <= 12_000, `settled after ${settledAt} ms`);
  assert.ok(parkedAt < settledAt);
  await waitReply(env, l.thread);
  const done = await status(env, l.jobId, 'succeeded');
  const out = done.job_status!.output as { ended: string; quiescence: string; turns: number };
  assert.equal(out.ended, 'idle_wrapup');
  assert.equal(out.quiescence, 'proven');
  assert.equal(out.turns, 1);
  assert.equal(env.fake().sessions()[0].parks, 1);
});

test('8. deadline: a launch that just passes the gate is settled at its deadline margin, before the hub refuses posts', async t => {
  // The gate needs settle (raised to 30 s) + 10 min of life. The hub's clock
  // cannot be moved, so the daemon's clock starts behind real time by enough
  // to pass the gate with an expires_at 33 s away, then catches up. The margin
  // is the real time a slow runner has to get the final status to the hub.
  const marginMs = 30_000, lifeMs = marginMs + 3000, behind = 30_000 + 600_000 + WAIT - lifeMs;
  // SSE can deliver running before its POST response has been consumed by the
  // outbox. Hold that real response across catch-up to exercise this ordering
  // deterministically, rather than hoping the native scheduler triggers it.
  let release!: () => void;
  const responseGate = new Promise<void>(resolve => { release = resolve; });
  t.after(() => release());
  let runningSignal: AbortSignal | undefined;
  let postedAt: number | undefined, answer: number | undefined;
  const hubFetch: typeof fetch = async (input, init) => {
    const state = typeof init?.body === 'string' ? JSON.parse(init.body).job_status?.state : undefined;
    if (state === 'succeeded') postedAt ??= env.clock.now();
    const response = await fetch(input, init);
    // The launcher posts again after 408, 429 and 5xx, so those are no answer yet.
    if (state === 'succeeded' && response.status < 500 && response.status !== 408 && response.status !== 429) answer = response.status;
    if (state === 'running') {
      runningSignal = init!.signal ?? undefined;
      await responseGate;
    }
    return response;
  };
  const env = await setup(t, { idle: { settle_opaque: '30s', settle_observable: '30s', deadline_margin: '30s' }, clockOffsetMs: -behind, wallTimeTransport: { fetch: hubFetch } });
  const l = await launch(env, { expiresInMs: lifeMs });
  // The accepted POST, not requester delivery latency, is our readiness fence.
  // Still require the real running delivery below, after releasing the response.
  await until(() => runningSignal !== undefined, 'running POST response held open');
  assert.ok(runningSignal);
  assert.equal(env.fake().sessions()[0].settles, 0, 'not settled before the deadline');
  // Catch up with real time, but stop 2 s short of the settle after a slow
  // launch, so that settling too early always shows.
  const expires = Date.parse(l.expiresAt), settleDue = expires - marginMs;
  env.clock.shift(Math.min(behind, settleDue - 2000 - env.clock.now()));
  // shift schedules passed timers for the next event-loop turn.
  await new Promise(resolve => setTimeout(resolve, 0));
  const aborted = runningSignal.aborted;
  release();
  assert.equal(aborted, false, 'lifecycle clock catch-up must not abort real HTTP');
  await status(env, l.jobId, 'running');
  await until(() => answer !== undefined, 'the hub to answer the final status', expires - Date.now() + WAIT);
  assert.equal(answer, 202, `the hub answered the final status with ${answer}`);
  assert.ok(postedAt! >= settleDue, `posted ${settleDue - postedAt!} ms before the deadline margin`);
  const done = await status(env, l.jobId, 'succeeded');
  const out = done.job_status!.output as { ended: string };
  assert.equal(out.ended, 'deadline');
  assert.ok(Date.parse(done.created_at) < expires, 'posted before the launch expired');
  assert.equal(env.fake().sessions()[0].settles, 1);
});

test('ordinary setup and restart keep real HTTP deadlines on the daemon clock', async t => {
  const env = await setup(t, { noStart: true });
  const timer = env.clock.timer.bind(env.clock);
  let requestDeadlines = 0;
  t.mock.method(env.clock, 'timer', (ms: number, fn: () => void) => {
    if (ms === 30_000) requestDeadlines++;
    return timer(ms, fn);
  });
  for (let start = 0; start < 2; start++) {
    await env.start();
    // Exclude the separate startup identity timeout: exercise real job traffic.
    requestDeadlines = 0;
    await running(env);
    assert.ok(requestDeadlines > 0, 'real job HTTP deadlines use the daemon clock');
    await env.daemon.stop();
  }
});
