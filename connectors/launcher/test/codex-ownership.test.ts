import { nodeCommand, removeTree } from './fixtures/platform.ts';
import { cliEnvironment, commandInvocation } from '../../hub-client/src/platform.ts';
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { mkdtempSync, writeFileSync, readFileSync, existsSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { acquireGuard, ownerArgs } from '../src/codex/ownership.ts';
import type { Owner } from '../src/codex/ownership.ts';

for (const outcome of ['accepted', 'rejected', 'ambiguous', 'lost'] as const) {
  test(`guard ${outcome} preserves the correct durable recovery state`, async t => {
    const dir = mkdtempSync(join(tmpdir(), 'vn-owner-'));
    t.after(() => removeTree(dir));
    const config = join(dir, 'config'), bin = join(dir, 'vecnet'), claims = join(dir, 'claims'), trace = join(dir, 'trace');
    const owner: Owner = { configPath: config, profile: 'p', as: '', hub: 'https://hub.invalid', caller: 'peer',
      codexHome: dir, threadId: '11111111-1111-4111-8111-111111111111', generation: 'a'.repeat(32) };
    const claim = 'a'.repeat(24), attempt = 'b'.repeat(32);
    writeFileSync(config, JSON.stringify({ trace, claims, owner, guardFinishFailure: outcome === 'lost' }));
    writeFileSync(claims, JSON.stringify({ [claim]: ['delivery'] }));
    const fixtureBin = nodeCommand(bin, `process.env.FAKE_VECNET_PLAN=process.env.VECNET_CONFIG; import(${JSON.stringify(new URL('./fake-vecnet.ts', import.meta.url).href)});`);
    const env = { ...cliEnvironment(process.env), HOME: dir, VECNET_CONFIG: config };
    const exec = (args: string[]) => { const c = commandInvocation([fixtureBin, ...args], env); return execFileSync(c.file, c.args, { ...c, env, stdio: 'pipe', windowsHide: true }); };
    const guard = await acquireGuard(fixtureBin, env, owner, claim, attempt);
    assert.equal(guard.valid(), true);
    assert.deepEqual(JSON.parse(readFileSync(trace + '.pending', 'utf8')), { owner, claim, attempt });
    if (outcome === 'lost') await assert.rejects(guard.finish('accepted'), /ownership_guard_lost/);
    else await guard.finish(outcome);
    assert.equal(guard.valid(), false);
    assert.equal(existsSync(trace + '.pending'), outcome === 'ambiguous' || outcome === 'lost');
    if (outcome !== 'rejected') await assert.rejects(acquireGuard(fixtureBin, env, owner, claim, attempt), /ownership_guard_refused/);
    if (outcome === 'ambiguous' || outcome === 'lost') {
      assert.throws(() => exec(['--net', 'p', 'codex', 'settle', ...ownerArgs(owner), '--claim', claim,
        '--attempt', 'c'.repeat(32), '--outcome', 'rejected']));
      assert.equal(existsSync(trace + '.pending'), true, 'stale attempt cannot remove a newer ambiguity marker');
      exec(['--net', 'p', 'codex', 'settle', ...ownerArgs(owner), '--claim', claim, '--attempt', attempt, '--outcome', 'accepted']);
      assert.equal(existsSync(trace + '.pending'), false);
    }
    if (outcome !== 'rejected') assert.equal(JSON.parse(readFileSync(claims + '.accepted', 'utf8'))[claim], true);
    else {
      const retry = await acquireGuard(fixtureBin, env, owner, claim, attempt);
      await retry.finish('rejected');
    }
  });
}

test('a guard is refused, and the connector goes on, when no file descriptor is left for the pipes', { skip: process.platform === 'win32' && 'ulimit of a POSIX shell' }, () => {
  const src = JSON.stringify(new URL('../src/codex/ownership.ts', import.meta.url).href);
  const run = spawnSync('/bin/sh', ['-c', 'ulimit -n 60; exec "$0" --disable-warning=ExperimentalWarning --input-type=module -e "$1"', process.execPath, `import { openSync } from 'node:fs';
    import { acquireGuard } from ${src};
    const owner = { configPath: '/c', profile: 'p', as: '', hub: 'https://hub.invalid', caller: 'peer', codexHome: '/h', threadId: 't', generation: 'a'.repeat(32) };
    try { for (;;) openSync('/dev/null'); } catch {}
    const said = await acquireGuard('/bin/true', {}, owner, 'a'.repeat(24), 'b'.repeat(32)).then(() => 'acquired', error => error.message);
    setTimeout(() => console.log(said), 50);`], { encoding: 'utf8', timeout: 60_000 });
  assert.equal(run.stdout, 'ownership_guard_failed\n', run.stderr);
});
