import { test } from 'node:test';
import assert from 'node:assert/strict';
import { threadId, minute, hour, harness, active } from './codex-engine-harness.ts';

const skip = process.platform === 'win32' && 'Unix socket/mode fixture; native Windows proxy covered in windows-platform.test.ts';

test('a thread that a failed turn left in systemError is reported as that, not as unloaded', { skip }, async t => {
  const h = await harness(t, { status: active });
  await h.wake([{ id: 'i1', priority: 'wake_idle' }]);
  h.fake.failTurn(threadId, 'cyberPolicy'); await h.sync();
  await h.wake(); await h.tick(3 * hour);
  assert.equal(h.sends().length, 0);
  assert.deepEqual(h.engine.liveness(), { live: false, reason: 'system_error' });
  assert.deepEqual(h.engine.runtimeStatus(), { state: 'blocked', delivery: 'unavailable', reason: 'system_error', version: '0.166.0' });
  // A person's turn that ends well clears it, and the wakes go out.
  h.fake.personTurn(threadId); await h.sync();
  assert.equal(h.engine.runtimeStatus().state, 'working');
  h.fake.setThread({ id: threadId, status: { type: 'idle' } }); await h.sync(); await h.tick(minute);
  assert.deepEqual(h.engine.liveness(), { live: true }); assert.ok(h.sends().length > 0);
});
