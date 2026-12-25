import test from 'node:test';
import assert from 'node:assert/strict';
import { copyFile, mkdtemp, mkdir, writeFile, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { spawnSync } from 'node:child_process';

// The real recipes, run by the real just in a directory of stubs: nothing is
// built. The justfile puts its own scripts/bb/bin first on PATH.
async function fixture(t, stubs) {
  const root = await mkdtemp(join(tmpdir(), 'vecnet-recipes-'));
  t.after(() => rm(root, { recursive: true, force: true }));
  await copyFile(new URL('../../justfile', import.meta.url), join(root, 'justfile'));
  for (const path of ['scripts/bb/bin', 'bin']) await mkdir(join(root, path), { recursive: true });
  for (const [name, body] of Object.entries(stubs)) {
    await writeFile(join(root, 'scripts/bb/bin', name), `#!/usr/bin/env bash\n${body}\n`, { mode: 0o700 });
  }
  return { root, just: (args, env = {}) => spawnSync('just', args, { cwd: root, encoding: 'utf8', env: { ...process.env, ...env } }) };
}

test('isa-check fails when readelf cannot read a binary', async t => {
  for (const [readelf, passes] of [
    ['echo "Displaying notes found in: .note.go.buildid"', true],
    ['', true],
    ['echo "      Properties: x86 ISA needed: x86-64-v4"', false],
    ['echo "readelf: Error: Not an ELF file" >&2; exit 1', false],
    ['exit 127', false],
  ]) {
    const { just } = await fixture(t, { readelf });
    const result = just(['--no-deps', 'isa-check']);
    assert.equal(result.status === 0, passes, `readelf: ${readelf || '(prints nothing)'}\n${result.stdout}${result.stderr}`);
    if (passes) assert.equal(result.stdout, 'bin/vecnet-hub: 0\nbin/vecnet: 0\n');
  }
});

test('ln-test runs against the binary built from this checkout', async t => {
  const { root, just } = await fixture(t, {
    git: 'exit 0',
    build2: `if [[ $1 == go ]]; then touch bin/vecnet; exit 0; fi
if [[ $1 == node ]]; then [[ -e bin/vecnet ]] && echo "built $VECNET_BIN \${*: -1}"; fi`,
  });
  // An inherited value must not win: it could be the installed release.
  const result = just(['ln-test', 'one.test.ts'], { VECNET_BIN: '/elsewhere/vecnet' });
  assert.equal(result.status, 0, result.stderr);
  assert.equal(result.stdout, `built ${join(root, 'bin/vecnet')} one.test.ts\n`);
  const notice = 'ln-test: ignoring VECNET_BIN=';
  assert.ok(result.stderr.includes(`${notice}/elsewhere/vecnet; testing ${join(root, 'bin/vecnet')}\n`), result.stderr);
  for (const same of [undefined, join(root, 'bin/vecnet')]) assert.ok(!just(['ln-test', 'one.test.ts'], { VECNET_BIN: same }).stderr.includes(notice));
});
