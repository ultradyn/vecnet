import { symlinkSync, writePrivate } from './fixtures/platform.ts';
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { mkdtempSync, mkdirSync, writeFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { readBindings } from '../src/codex/connector-authority.ts';

test('authority parser requires complete typed records and preserves canonical identity', t => {
  const dir = mkdtempSync(join(tmpdir(), 'vn-ca-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const config = join(dir, 'config'), home = join(dir, 'home'), path = join(dir, 'bindings');
  writeFileSync(config, ''); mkdirSync(home);
  if (process.platform !== 'win32') symlinkSync(config, join(dir, 'config-alias'));
  symlinkSync(home, join(dir, 'home-alias'));
  const row = { config_path: process.platform === 'win32' ? config : join(dir, 'config-alias'), codex_home: join(dir, 'home-alias'),
    generation: 'abc123'.padEnd(32, '0'), thread_id: '00000000-0000-4000-8000-000000000001',
    profile: 'p', caller: 'peer', as: '', hub: 'https://HUB.invalid:443/',
    created_at: '2026-11-01T00:00:00Z', expires_at: '2026-12-01T00:00:00Z', idle_dormant_hours: 0, attended: true };
  const read = (value: unknown) => {
    writePrivate(path, JSON.stringify(value));
    return readBindings(path, (process.geteuid?.() ?? -1));
  };
  const parsed = read({ version: 1, bindings: [row] });
  assert.equal(parsed.state, 'ok');
  if (parsed.state !== 'ok') return;
  assert.deepEqual(parsed.bindings, [{ configPath: config, codexHome: home, generation: row.generation,
    threadId: row.thread_id, profile: 'p', caller: 'peer', hub: 'https://hub.invalid',
    createdAt: Date.parse(row.created_at), expiresAt: Date.parse(row.expires_at), attended: true, origin: 'explicit' }]);
  const secondDir = join(dir, 'second'); mkdirSync(secondDir);
  const secondConfig = join(secondDir, 'config'); writeFileSync(secondConfig, '');
  const other = { ...row, config_path: secondConfig, caller: 'other-peer', thread_id: '00000000-0000-4000-8000-000000000002' };
  assert.equal(read({ version: 1, bindings: [row, other] }).state, 'ok', 'same profile in separate config directories is allowed');
  const collidingConfig = join(dir, 'other-config'); writeFileSync(collidingConfig, '');
  assert.equal(read({ version: 1, bindings: [row, { ...other, config_path: collidingConfig }] }).state, 'invalid', 'different config filenames share the same delivery state directory');
  assert.equal(read({ version: 1, bindings: [row, { ...other, caller: 'peer' }] }).state, 'invalid', 'recipient uniqueness crosses configs');
  for (const extra of [{ as: null }, { generation: null }, { attended: null }, { idle_dormant_hours: null },
    { expires_at: row.created_at }, { created_at: '2026-02-30T00:00:00Z' }]) {
    assert.equal(read({ version: 1, bindings: [{ ...row, ...extra }] }).state, 'invalid', JSON.stringify(extra));
  }
  for (const file of [null, [], { version: 2, bindings: [row] }, { version: 1, bindings: {} },
    { version: 1, bindings: [row, null] }, { version: 1, bindings: Array(1025).fill(row) }]) {
    assert.equal(read(file).state, 'invalid');
  }
  writeFileSync(path, ' '.repeat(1_048_577));
  assert.equal(readBindings(path, (process.geteuid?.() ?? -1)).state, 'invalid');
});


test('authority rejects duplicate JSON properties including escaped names at every depth', t => {
  const dir = mkdtempSync(join(tmpdir(), 'vn-ca-')), path = join(dir, 'bindings');
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  for (const raw of [
    '{"version":2,"version":1,"bindings":[]}',
    '{"version":1,"bindings":null,"bindings":[]}',
    '{"version":1,"bindings":[],"meta":{"owner":"old","owner":"new"}}',
    '{"version":1,"bindings":[],"meta":[{"owner":"old","own\\u0065r":"new"}]}',
    '{"version":1,"bindings":[],"meta":{"__proto__":1,"__proto__":2}}',
  ]) {
    writePrivate(path, raw);
    assert.equal(readBindings(path, (process.geteuid?.() ?? -1)).state, 'invalid', raw);
  }
  writePrivate(path, JSON.stringify({ version: 1, bindings: [], meta: [
    { name: 'braces {} [] and \"quotes\" : in strings' }, { name: 'same key in different object' },
  ] }));
  assert.equal(readBindings(path, (process.geteuid?.() ?? -1)).state, 'ok');
});

// The CLI keys the delivery state by the directory of the stored config path. With another
// key here, a file that `codex bind` wrote could stop every binding.
test('rows share delivery state by the directory of the config path, not of what it leads to', { skip: process.platform === 'win32' && 'file symlinks need a privilege' }, t => {
  const dir = mkdtempSync(join(tmpdir(), 'vn-ca-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const path = join(dir, 'bindings');
  for (const d of ['home', 'one', 'two', 'dotfiles']) mkdirSync(join(dir, d));
  for (const f of ['one/plain', 'dotfiles/a', 'dotfiles/b']) writeFileSync(join(dir, f), '');
  symlinkSync(join(dir, 'dotfiles', 'a'), join(dir, 'one', 'config')); symlinkSync(join(dir, 'dotfiles', 'b'), join(dir, 'two', 'config'));
  symlinkSync(join(dir, 'one'), join(dir, 'alias'));
  const row = (i: number, config: string) => ({ config_path: join(dir, config), codex_home: join(dir, 'home'), generation: String(i).padStart(32, '0'),
    thread_id: '00000000-0000-4000-8000-00000000000' + i, profile: 'p', caller: 'peer' + i, hub: 'https://hub.invalid',
    created_at: '2026-11-01T00:00:00Z', expires_at: '2026-12-01T00:00:00Z' });
  const read = (...bindings: unknown[]) => {
    writePrivate(path, JSON.stringify({ version: 1, bindings }));
    return readBindings(path, (process.geteuid?.() ?? -1)).state;
  };
  assert.equal(read(row(1, 'one/config'), row(2, 'two/config')), 'ok', 'two directories whose configs lead to one');
  assert.equal(read(row(1, 'one/config'), row(2, 'dotfiles/b')), 'ok', 'a symlinked config and one in its target directory');
  assert.equal(read(row(1, 'one/config'), row(2, 'one/plain')), 'invalid', 'one directory, although one config leads elsewhere');
  assert.equal(read(row(1, 'one/config'), row(2, 'alias/plain')), 'invalid', 'one directory under two names');
});

test('a row with a missing config or home is set aside, and its reservation still counts', t => {
  const dir = mkdtempSync(join(tmpdir(), 'vn-ca-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const path = join(dir, 'bindings');
  const row = (i: number, extra: Record<string, unknown> = {}) => {
    const own = join(dir, 'c' + i), home = join(dir, 'h' + i);
    mkdirSync(own, { recursive: true }); mkdirSync(home, { recursive: true });
    writeFileSync(join(own, 'config'), '');
    return { config_path: join(own, 'config'), codex_home: home, generation: String(i).padStart(32, '0'),
      thread_id: '00000000-0000-4000-8000-00000000000' + i, profile: 'p', caller: 'peer' + i, hub: 'https://hub.invalid',
      created_at: '2026-11-01T00:00:00Z', expires_at: '2026-12-01T00:00:00Z', ...extra };
  };
  const read = (...bindings: unknown[]) => {
    writePrivate(path, JSON.stringify({ version: 1, bindings }));
    return readBindings(path, (process.geteuid?.() ?? -1));
  };
  const first = row(1);
  for (const [what, gone] of [['config', 'c2/config'], ['config', 'c2'], ['codex_home', 'h2']]) {
    const broken = row(2);
    rmSync(join(dir, gone), { recursive: true });
    const s = read(first, broken);
    assert.equal(s.state, 'ok', gone);
    if (s.state !== 'ok') return;
    assert.deepEqual(s.bindings.map(b => b.threadId), [first.thread_id], gone);
    assert.deepEqual(s.unusable.map(row => [row.binding.threadId, row.missing]), [[broken.thread_id, what]], gone);
    for (const [why, conflict] of [
      ['recipient', { ...first, caller: broken.caller }],
      ['thread', { ...first, codex_home: broken.codex_home, thread_id: broken.thread_id }],
      ['delivery state', { ...first, config_path: broken.config_path }],
    ] as const) assert.deepEqual(read(conflict, broken), { state: 'invalid', reason: 'conflict' }, gone + ': ' + why);
    assert.deepEqual(read(first, { ...broken, generation: 'bad' }), { state: 'invalid', reason: 'binding' }, gone);
  }
});
