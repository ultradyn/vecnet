import test from 'node:test';
import type { TestContext } from 'node:test';
import assert from 'node:assert/strict';
import childProcess, { spawn, spawnSync } from 'node:child_process';
import type { ChildProcess, SpawnOptions } from 'node:child_process';
import { once } from 'node:events';
import fs, { copyFileSync, mkdtempSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs';
import { rm } from 'node:fs/promises';
import { syncBuiltinESMExports } from 'node:module';
import { tmpdir } from 'node:os';
import { dirname, isAbsolute, join } from 'node:path';
import { cliEnvironment, closeAfterExit, commandInvocation, CommandRefusedError, endInput, envValue, isFixedPath, terminateProcess, userHome, windowsPathEntries } from '../src/platform.ts';

function directory(t: { after(fn: () => void | Promise<void>): void }) {
  const dir = mkdtempSync(join(tmpdir(), 'vecnet-platform-'));
  // Windows can keep the directory locked for a moment after a child in it exits.
  t.after(() => rm(dir, { recursive: true, force: true, maxRetries: 10, retryDelay: 100 }));
  return dir;
}
test('HOME/USERPROFILE match the native platform and Windows env lookup is case insensitive', () => {
  assert.equal(userHome({ HOME: '/unix/home', USERPROFILE: 'C:\\Users\\test' }, 'linux'), '/unix/home');
  assert.equal(userHome({ HOME: 'C:\\old', UserProfile: 'C:\\Users\\test' }, 'win32'), 'C:\\old');
  assert.equal(userHome({ UserProfile: 'C:\\Users\\test' }, 'win32'), 'C:\\Users\\test');
  assert.equal(userHome({ HOME: 'C:\\fallback' }, 'win32'), 'C:\\fallback');
  assert.equal(userHome({ HOME: 'relative' }, 'win32'), undefined);
  assert.equal(userHome({}, 'linux'), undefined);
  assert.equal(envValue({ Path: 'test' }, 'PATH', 'win32'), 'test');
  assert.equal(envValue({ Path: 'test', path: undefined }, 'PATH', 'win32'), 'test');
  assert.equal(envValue({ PATH: undefined, Path: 'test' }, 'PATH', 'win32'), 'test');
  assert.equal(envValue({ Path: 'first', pAtH: 'second', path: undefined }, 'PATH', 'win32'), 'second');
  assert.equal(envValue({ Path: 'test' }, 'PATH', 'linux'), undefined);
});
test('CLI environment retains Windows loader/user paths but never auth or session variables', () => {
  const env = cliEnvironment({ SystemRoot: 'C:\\Windows', USERPROFILE: 'C:\\Users\\test', HOME: '/home/test', PATH: '/bin',
    VECNET_CONFIG: '/config', VECNET_TOKEN: 'secret', CODEX_HOME: '/different', OPENAI_API_KEY: 'secret', UNRELATED: 'secret' });
  assert.equal(env.SystemRoot, 'C:\\Windows'); assert.equal(env.USERPROFILE, 'C:\\Users\\test');
  for (const key of ['VECNET_TOKEN', 'OPENAI_API_KEY', 'CODEX_HOME', 'UNRELATED']) assert.equal(env[key], undefined);
});
test('native argv stays data and preserves cwd, UTF-8, metacharacters and empty arguments', t => {
  const dir = directory(t), script = join(dir, 'echo.mjs');
  writeFileSync(script, 'process.stdout.write(JSON.stringify({argv:process.argv.slice(2),cwd:process.cwd()}));');
  const args = ['', 'space here', '🌊', '"quoted"', 'a&b|c>file', '%PATH%', '!bang!', 'C:\\trailing\\'];
  const command = commandInvocation([process.execPath, script, ...args]);
  const result = spawnSync(command.file, command.args, { ...command, cwd: dir, encoding: 'utf8', windowsHide: true });
  assert.equal(result.status, 0, result.stderr); assert.deepEqual(JSON.parse(result.stdout), { argv: args, cwd: dir });
});
test('Windows PATH executable suffix and npm cmd shim preserve argv without shell injection', { skip: process.platform !== 'win32' }, t => {
  const dir = directory(t), bin = join(dir, 'space bin'); mkdirSync(bin);
  const script = join(dir, 'argv.mjs'), marker = join(dir, 'must-not-exist');
  writeFileSync(script, 'process.stdout.write(JSON.stringify(process.argv.slice(2)));');
  writeFileSync(join(bin, 'fixture.CMD'), `@echo off\r\n"${process.execPath}" "${script}" %*\r\n`);
  writeFileSync(join(bin, 'fixture'), '#!/bin/sh\nexit 1\n'); // npm puts one beside each shim, and Windows cannot run it.
  const env = { ...process.env, PATH: bin + ';' + dirname(process.execPath) };
  const args = ['', 'hello world', '🌊', '"quoted"', 'foo&bar', '%PATH%', '!test!', `& echo owned > "${marker}"`, '{"json":"x"}', 'C:\\tail\\'];
  assert.throws(() => commandInvocation(['fixture', 'text\r\nwhoami'], env), /line break/);
  assert.throws(() => commandInvocation(['fixture', 'x'.repeat(8192)], env), /too long/);
  const command = commandInvocation(['fixture', ...args], env);
  const result = spawnSync(command.file, command.args, { env, ...command, encoding: 'utf8', windowsHide: true });
  assert.equal(result.status, 0, result.stderr); assert.deepEqual(JSON.parse(result.stdout), args);
  assert.throws(() => readFileSync(marker), { code: 'ENOENT' });
});
/** What npm, and pnpm and yarn, write as the .cmd of a script. Without a node.exe beside it cmd.exe looks for "node". */
const shims = {
  npm: ['@ECHO off', 'GOTO start', ':find_dp0', 'SET dp0=%~dp0', 'EXIT /b', ':start', 'SETLOCAL', 'CALL :find_dp0', '', 'IF EXIST "%dp0%\\node.exe" (', '  SET "_prog=%dp0%\\node.exe"', ') ELSE (', '  SET "_prog=node"',
    '  SET PATHEXT=%PATHEXT:;.JS;=;%', ')', '', 'endLocal & goto #_undefined_# 2>NUL || title %COMSPEC% & "%_prog%"  "%dp0%\\agent.mjs" %*', ''],
  pnpm: ['@SETLOCAL', '@IF EXIST "%~dp0\\node.exe" (', '  "%~dp0\\node.exe"  "%~dp0\\agent.mjs" %*', ') ELSE (', '  @SET PATHEXT=%PATHEXT:;.JS;=;%', '  node  "%~dp0\\agent.mjs" %*', ')', ''],
};
test('the shims of npm, pnpm and yarn on Windows run the node of PATH, never one in the working directory', { skip: process.platform !== 'win32' }, t => {
  const dir = directory(t), bin = join(dir, 'space bin'); mkdirSync(bin);
  writeFileSync(join(bin, 'agent.mjs'), 'process.stdout.write(JSON.stringify([process.execPath.toLowerCase(), ...process.argv.slice(2)])); process.exitCode = 7;');
  for (const [name, lines] of Object.entries(shims)) writeFileSync(join(bin, name + '.cmd'), lines.join('\r\n'));
  const env: NodeJS.ProcessEnv = { ...process.env, PATH: bin + ';' + dirname(process.execPath) }; delete env.NoDefaultCurrentDirectoryInExePath;
  const args = ['', 'hello world', '"quoted"', 'foo&bar|^x', '%PATH%', '!test!', '(a) <b>', '{"json":"x"}', 'C:\\tail\\'];
  const right = `7 ${JSON.stringify([process.execPath.toLowerCase(), ...args])}`, results: Record<string, string> = {}, expected: Record<string, string> = {};
  for (const planted of ['node.exe', 'node.cmd', 'node.bat']) {
    const cwd = join(dir, 'with ' + planted), path = join(cwd, planted); mkdirSync(cwd);
    if (planted === 'node.exe') copyFileSync(process.execPath, path); // The script tells which program runs it.
    else writeFileSync(path, `@echo planted ${planted}\r\n`);
    for (const name of Object.keys(shims)) {
      const command = commandInvocation([name, ...args], env, cwd);
      const result = spawnSync(command.file, command.args, { env, ...command, cwd, encoding: 'utf8', windowsHide: true });
      results[`${name}, planted ${planted}`] = `${result.status} ${result.stdout}${result.stderr}`; expected[`${name}, planted ${planted}`] = right;
    }
  }
  assert.deepEqual(results, expected);
});
test('on Windows a batch shim child inherits PATH without relative or drive-relative entries and keeps at most one PATH key', { skip: process.platform !== 'win32' }, t => {
  const dir = directory(t), bin = join(dir, 'shimbin'), ws = join(dir, 'ws'), wsBin = join(ws, 'bin');
  mkdirSync(bin); mkdirSync(wsBin, { recursive: true });
  writeFileSync(join(bin, 'agent.mjs'), 'process.stdout.write(JSON.stringify({ exe: process.execPath.toLowerCase(), path: process.env.PATH, keys: Object.keys(process.env).filter(k => k.toUpperCase() === "PATH") }));');
  writeFileSync(join(bin, 'tool.cmd'), shims.npm.join('\r\n'));
  writeFileSync(join(wsBin, 'node.cmd'), '@echo planted bin\r\n');
  const nodeDir = dirname(process.execPath), drive = dir.slice(0, 2);
  const savedPath = process.env.PATH;
  t.after(() => { if (savedPath === undefined) delete process.env.PATH; else process.env.PATH = savedPath; });
  for (const [label, extra, expectedPath, argv] of [
    ['relative bin', { PATH: `bin;${bin};${nodeDir}` }, `${bin};${nodeDir}`, ['tool']],
    ['quoted bin', { PATH: `"bin";${bin};${nodeDir}` }, `${bin};${nodeDir}`, ['tool']],
    ['dot and drive-rel', { PATH: `.;${drive}bin;\\tools;${bin};${nodeDir}` }, `${bin};${nodeDir}`, ['tool']],
    ['mixed-case Path', { Path: `bin;${bin};${nodeDir}` }, `${bin};${nodeDir}`, ['tool']],
    ['duplicate PATH and Path', { PATH: `${bin};${nodeDir}`, Path: `bin;${bin};${nodeDir}` }, `${bin};${nodeDir}`, ['tool']],
    ['single quotes hiding bin', { PATH: `'${drive}\\ok;bin;${drive}\\x';${bin};${nodeDir}` }, `${drive}\\ok;${drive}\\x;${bin};${nodeDir}`, ['tool']],
    ['defined Path with undefined path', { Path: `bin;${bin};${nodeDir}`, path: undefined }, `${bin};${nodeDir}`, [join(bin, 'tool.cmd')]],
  ] as const) {
    const env = { SystemRoot: process.env.SystemRoot, PATHEXT: '.COM;.EXE;.BAT;.CMD', ...extra };
    const command = commandInvocation(argv, env, ws);
    const result = spawnSync(command.file, command.args, { env, ...command, cwd: ws, encoding: 'utf8', windowsHide: true });
    assert.equal(result.status, 0, `${label}: ${result.stdout} ${result.stderr}`);
    const out = JSON.parse(result.stdout) as { exe: string; path: string; keys: string[] };
    assert.equal(out.exe, process.execPath.toLowerCase(), label);
    assert.equal(out.path, expectedPath, label);
    assert.equal(out.keys.length, 1, label);
  }
  // Missing or undefined PATH falls back to process.env.PATH in libuv, so dirty process PATH must be cleaned too.
  // An undefined earlier spelling of PATH also shadows a clean mixed-case Path in Node's Windows env builder.
  const cleanPath = `${bin};${nodeDir}`;
  process.env.PATH = `bin;${cleanPath}`;
  const baseEnv = { SystemRoot: process.env.SystemRoot, PATHEXT: '.COM;.EXE;.BAT;.CMD' };
  for (const [label, env, argv] of [
    ['missing PATH with dirty process PATH', baseEnv, ['tool']],
    ['undefined PATH with dirty process PATH', { ...baseEnv, PATH: undefined }, ['tool']],
    ['clean Path + undefined PATH (bare)', { ...baseEnv, Path: cleanPath, PATH: undefined }, ['tool']],
    ['clean Path + undefined PATH (explicit)', { ...baseEnv, Path: cleanPath, PATH: undefined }, [join(bin, 'tool.cmd')]],
    ['undefined PATH + clean Path (bare)', { ...baseEnv, PATH: undefined, Path: cleanPath }, ['tool']],
    ['undefined PATH + clean Path (explicit)', { ...baseEnv, PATH: undefined, Path: cleanPath }, [join(bin, 'tool.cmd')]],
    ['clean path + undefined Path (bare)', { ...baseEnv, path: cleanPath, Path: undefined }, ['tool']],
    ['clean path + undefined Path (explicit)', { ...baseEnv, path: cleanPath, Path: undefined }, [join(bin, 'tool.cmd')]],
  ] as const) {
    const command = commandInvocation(argv, env, ws);
    const result = spawnSync(command.file, command.args, { env, ...command, cwd: ws, encoding: 'utf8', windowsHide: true });
    assert.equal(result.status, 0, `${label}: ${result.stdout} ${result.stderr}`);
    const out = JSON.parse(result.stdout) as { exe: string; path: string; keys: string[] };
    assert.equal(out.exe, process.execPath.toLowerCase(), label);
    assert.equal(out.path, cleanPath, label);
    assert.equal(out.keys.length, 1, label);
  }
  // When no fixed entry remains, PATH is empty and the shim fails instead of running the planted node.
  const emptyEnv = { SystemRoot: process.env.SystemRoot, PATHEXT: '.COM;.EXE;.BAT;.CMD', PATH: 'bin;.' };
  const emptyCmd = commandInvocation([join(bin, 'tool.cmd')], emptyEnv, ws);
  assert.equal(emptyCmd.env?.PATH, '');
  const emptyRes = spawnSync(emptyCmd.file, emptyCmd.args, { env: emptyEnv, ...emptyCmd, cwd: ws, encoding: 'utf8', windowsHide: true });
  assert.notEqual(emptyRes.status, 0, 'shim with empty PATH must fail');
  assert.ok(!emptyRes.stdout.includes('planted'), emptyRes.stdout);
});
/** Looks commands up as on Windows, among empty files with these names. */
function windowsLookup(t: Parameters<typeof directory>[0], ...names: string[]) {
  const dir = directory(t), platform = Object.getOwnPropertyDescriptor(process, 'platform')!;
  for (const name of names) { mkdirSync(dirname(join(dir, name)), { recursive: true }); writeFileSync(join(dir, name), ''); }
  t.after(() => { Object.defineProperty(process, 'platform', platform); });
  Object.defineProperty(process, 'platform', { ...platform, value: 'win32' });
  const env = { PATH: [join(dir, 'first'), join(dir, 'second')].join(';'), PATHEXT: '.COM;.EXE;.BAT;.CMD;.JS', SystemRoot: dir };
  return { dir, env, run: (...argv: string[]) => commandInvocation(argv, env, dir), look: (more: object) => commandInvocation(['tool'], { ...env, ...more }, dir).file };
}
test('on Windows a bare name finds the npm shim, never the shell script beside it or in an earlier PATH directory', t => {
  const { dir, run } = windowsLookup(t, 'first/tool', 'second/tool', 'second/tool.CMD', 'first/native', 'first/native.EXE', 'first/script');
  const shim = run('tool', 'x'); assert.equal(shim.file, join(dir, 'System32', 'cmd.exe'));
  assert.ok(shim.windowsVerbatimArguments && shim.args.at(-1)!.replaceAll('^', '').includes(join(dir, 'second', 'tool.CMD')), shim.args.at(-1));
  assert.deepEqual(run('native', 'x'), { file: join(dir, 'first', 'native.EXE'), args: ['x'] });
});
test('on Windows cmd.exe is told to skip the working directory before it reads the batch file', t => {
  const { run } = windowsLookup(t, 'first/tool.CMD');
  for (const command of ['tool', './first/tool', './first/tool.CMD']) assert.match(run(command, 'x').args.at(-1)!, /^"set NoDefaultCurrentDirectoryInExePath=1&[^&]*tool\.CMD /i, command);
});
test('on Windows commandInvocation strips non-fixed PATH entries only for batch shims and leaves at most one PATH key', t => {
  const { dir, env } = windowsLookup(t, 'first/tool.CMD', 'first/native.EXE', 'semi;colon/keep');
  const first = join(dir, 'first'), second = join(dir, 'second'), semi = join(dir, 'semi;colon');
  const ok = join(dir, 'ok'), x = join(dir, 'x'), node = join(dir, 'node'), a = join(dir, 'a');
  const savedPath = process.env.PATH;
  t.after(() => { if (savedPath === undefined) delete process.env.PATH; else process.env.PATH = savedPath; });
  process.env.PATH = `${first};${second}`;

  // Fixed-only PATH, native .exe, and absent/undefined PATH with a clean process PATH leave env untouched.
  assert.equal('env' in commandInvocation(['tool', 'x'], env, dir), false);
  assert.equal('env' in commandInvocation(['tool', 'x'], { ...env, PATH: `"${semi}";${first}` }, dir), false);
  assert.equal('env' in commandInvocation(['native', 'x'], { ...env, PATH: `.;bin;${first}` }, dir), false);
  assert.equal('env' in commandInvocation(['./first/tool.CMD', 'x'], { SystemRoot: dir }, dir), false);
  assert.equal('env' in commandInvocation(['./first/tool.CMD', 'x'], { SystemRoot: dir, PATH: undefined }, dir), false);

  // Relative, drive-relative, and empty-quoted entries are stripped from the shim child's PATH, preserving fixed entries (including semicolons).
  for (const dirty of ['.', './', 'bin', '"bin"', '\\tools', 'C:tools', '""']) {
    const rawEnv = { SystemRoot: dir, PATHEXT: env.PATHEXT, KEEP: 'yes', PATH: `${dirty};"${semi}";${first}` };
    for (const cmd of [['tool', 'x'], ['./first/tool.CMD', 'x']]) {
      const inv = commandInvocation(cmd, rawEnv, dir);
      assert.ok(inv.env, `${dirty} (${cmd[0]}) must produce cleaned env`);
      assert.equal(inv.env.PATH, `"${semi}";${first}`, dirty);
      assert.equal(inv.env.KEEP, 'yes');
      assert.deepEqual(Object.keys(inv.env).filter(k => k.toUpperCase() === 'PATH'), ['PATH']);
    }
  }

  // Table of cmd.exe PATH quoting, empty entries, spellings, and process.env fallback.
  const base = { SystemRoot: dir, PATHEXT: env.PATHEXT, KEEP: 'yes' };
  const cases: ReadonlyArray<[string, Record<string, string | undefined>, string | undefined, string?]> = [
    ['single-quoted segment with relative entry', { PATH: `'${ok};bin;${x}'` }, `${ok};${x}`],
    ['embedded double quotes holding semicolon', { PATH: `${a}"b;bin";${node}` }, `"${a}b;bin";${node}`],
    ['unclosed double quote before relative entry', { PATH: `"${ok};bin;${node}` }, `${ok};${node}`],
    ['unclosed trailing double quote before relative entry', { PATH: `"${ok}";${a}"b;bin;${node}` }, `${ok};${a}b;${node}`],
    ['quoted semicolon entry together with bin', { PATH: `"${semi}";bin` }, `"${semi}"`],
    ['single-quoted entry without semicolon', { PATH: `'${ok}';${node}` }, `${ok};${node}`],
    ['leading semicolon', { PATH: `;${node}` }, node],
    ['doubled semicolon', { PATH: `${ok};;${node}` }, `${ok};${node}`],
    ['trailing semicolon', { PATH: `${node};` }, node],
    ['only non-fixed and empty entries', { PATH: 'bin;.;;""' }, ''],
    ['defined Path with undefined path', { Path: `bin;${node}`, path: undefined }, node],
    ['two defined spellings (clean text)', { PATH: first, Path: first }, first],
    ['two defined spellings with trailing undefined', { Path: first, pAtH: `bin;${node}`, path: undefined }, node],
    ['mixed-case Path with relative entries', { Path: `.;${first};bin;${second}` }, `${first};${second}`],
    ['duplicate PATH and Path (PATH wins)', { PATH: first, Path: `.;${second}` }, first],
    ['no PATH with dirty process PATH', {}, `${ok};${node}`, `bin;${ok};${node}`],
    ['undefined PATH with dirty process PATH', { PATH: undefined }, `${ok};${node}`, `bin;${ok};${node}`],
    ['no PATH with clean process PATH', {}, undefined, `${ok};${node}`],
    ['undefined PATH with clean process PATH', { PATH: undefined }, undefined, `${ok};${node}`],
    ['single clean mixed-case Path with dirty process PATH', { Path: `${first};${node}` }, undefined, `bin;${first};${node}`],
  ];
  for (const [label, extra, expected, procPath] of cases) {
    process.env.PATH = procPath ?? `${first};${second}`;
    const inv = commandInvocation(['./first/tool.CMD', 'x'], { ...base, ...extra }, dir);
    if (expected === undefined) {
      assert.equal('env' in inv, false, label);
    } else {
      assert.ok(inv.env, `${label}: expected cleaned env`);
      assert.equal(inv.env.PATH, expected, label);
      assert.equal(inv.env.KEEP, 'yes', label);
      assert.deepEqual(Object.keys(inv.env).filter(k => k.toUpperCase() === 'PATH'), ['PATH'], label);
    }
  }
  // An undefined earlier spelling shadows a clean mixed-case Path in Node's Windows spawn env builder,
  // causing libuv to inject the dirty parent process.env.PATH unless rewritten to a single PATH key.
  process.env.PATH = `bin;${first};${node}`;
  for (const [label, extra] of [
    ['clean Path + undefined PATH', { Path: `${first};${node}`, PATH: undefined }],
    ['undefined PATH + clean Path', { PATH: undefined, Path: `${first};${node}` }],
    ['clean path + undefined Path', { path: `${first};${node}`, Path: undefined }],
  ] as const) {
    for (const cmd of [['tool', 'x'], ['./first/tool.CMD', 'x']]) {
      const inv = commandInvocation(cmd, { ...base, ...extra }, dir);
      assert.ok(inv.env, `${label} (${cmd[0]}): expected rewritten env`);
      assert.equal(inv.env.PATH, `${first};${node}`, `${label} (${cmd[0]})`);
      assert.equal(inv.env.KEEP, 'yes', `${label} (${cmd[0]})`);
      assert.deepEqual(Object.keys(inv.env).filter(k => k.toUpperCase() === 'PATH'), ['PATH'], `${label} (${cmd[0]})`);
    }
  }
});
test('on Windows a bare name that PATH does not have starts nothing from the working directory, and fails like a missing program', t => {
  // Windows itself looks for a bare name in the working directory first, and so does cmd.exe.
  const { dir, env, run } = windowsLookup(t, 'first/script', 'script.EXE', 'absent.EXE', 'absent.CMD', 'planted.BAT');
  env.PATH = `;;${env.PATH};`; // An empty entry does not mean the working directory either.
  for (const name of ['script', 'absent', 'absent.EXE', 'absent.CMD', 'planted', 'planted.BAT', 'nowhere']) {
    const command = run(name, 'x'); assert.ok(isAbsolute(command.file) && command.file.includes(name), command.file); assert.deepEqual(command.args, ['x']);
    assert.ok(!command.file.includes('relative'), command.file);
    const { error } = spawnSync(command.file, command.args, { ...command, cwd: dir, env });
    assert.equal((error as NodeJS.ErrnoException | undefined)?.code, 'ENOENT', name);
  }
});
test('on Windows a bare name skips relative and drive-relative entries of PATH', t => {
  const win = process.platform === 'win32';
  const { dir, env } = windowsLookup(t, 'git.EXE', 'bin/git.EXE', 'node_modules/.bin/git.CMD', 'real/git.EXE', 'tools/git.EXE');
  const drive = win ? dir.slice(0, 2) : 'C:';
  const driveless = win ? [dir.slice(2), dir.slice(2).replaceAll('\\', '/'), '/tools'] : [];
  const relativeEntries = ['.', './', 'bin', '"bin"', 'node_modules\\.bin', 'node_modules/.bin', '\\tools', `${drive}tools`, ...driveless];
  for (const rel of relativeEntries) {
    // Skips the relative workspace entry and finds the real program later on PATH.
    const found = commandInvocation(['git', 'status'], { ...env, PATH: `${rel};${join(dir, 'real')}` }, dir);
    assert.deepEqual(found, { file: join(dir, 'real', 'git.EXE'), args: ['status'] }, rel);
    // When only relative entries match, fails with ENOENT and explains that relative PATH entries are not searched.
    const missing = commandInvocation(['git', 'status'], { ...env, PATH: rel }, dir);
    assert.ok(isAbsolute(missing.file) && missing.file.includes('git') && /relative/i.test(missing.file), `${rel}: ${missing.file}`);
    const { error } = spawnSync(missing.file, missing.args, { ...missing, cwd: dir, env });
    assert.equal((error as NodeJS.ErrnoException | undefined)?.code, 'ENOENT', rel);
  }
  // An explicit command path still resolves against cwd as before.
  assert.equal(commandInvocation(['./bin/git', 'status'], env, dir).file, join(dir, 'bin', 'git.EXE'));
  assert.equal(commandInvocation(['bin/git.EXE', 'status'], env, dir).file, join(dir, 'bin', 'git.EXE'));
});
test('isFixedPath accepts only paths independent of the working directory', () => {
  for (const p of ['C:\\tools', 'C:/tools', '\\\\srv\\share\\bin', '//srv/share/bin', '\\\\?\\C:\\tools']) {
    assert.equal(isFixedPath(p, 'win32'), true, p);
  }
  for (const p of ['', '.', './', 'bin', 'node_modules\\.bin', '\\tools', '/tools', 'C:tools', 'C:']) {
    assert.equal(isFixedPath(p, 'win32'), false, p);
  }
  assert.equal(isFixedPath('/usr/bin', 'posix'), true);
  for (const p of ['', '.', './', 'bin', 'node_modules/.bin', '\\tools', 'C:tools']) {
    assert.equal(isFixedPath(p, 'posix'), false, p);
  }
});
test('the entries of a Windows PATH may be quoted, whole or at one end, and hold a semicolon in quotes', () => {
  for (const [path, entries] of [
    ['C:\\a;D:\\b c\\', ['C:\\a', 'D:\\b c\\']], [';;C:\\a;;', ['C:\\a']], ['', []],
    ['"C:\\b c";D:\\d', ['C:\\b c', 'D:\\d']], ["'C:\\b c';D:\\d", ['C:\\b c', 'D:\\d']],
    ['C:\\b c";D:\\d', ['C:\\b c', 'D:\\d']], ['"C:\\b c;D:\\d', ['C:\\b c', 'D:\\d']],
    ['"C:\\semi;colon";D:\\d', ['C:\\semi;colon', 'D:\\d']], ["'C:\\semi;colon';D:\\d", ['C:\\semi;colon', 'D:\\d']], ["C:\\it's;D:\\d", ["C:\\it's", 'D:\\d']], ['"";D:\\d', ['D:\\d']],
    ['C:\\a";D:\\b"', ['C:\\a', 'D:\\b']], ['"C:\\a"\\b;D:\\d', ['C:\\a"\\b', 'D:\\d']], ['"C:\\it\'s;x";D:\\d', ["C:\\it's;x", 'D:\\d']],
    ['""C:\\a"";D:\\d', ['"C:\\a"', 'D:\\d']], [' C:\\a ;D:\\d', [' C:\\a ', 'D:\\d']],
  ] as const) assert.deepEqual(windowsPathEntries(path), entries, path);
});
test('on Windows a program is found through a quoted entry of PATH, and through one with a stray quote', t => {
  const { dir, look } = windowsLookup(t, 'with space/tool.EXE', 'semi;colon/tool.EXE'), plain = join(dir, 'with space'), semi = join(dir, 'semi;colon');
  for (const entry of [plain, `"${plain}"`, `'${plain}'`, `${plain}"`, `"${plain}`]) assert.equal(look({ PATH: `${join(dir, 'missing')};${entry}` }), join(plain, 'tool.EXE'), entry);
  assert.equal(look({ PATH: `"${semi}";${plain}` }), join(semi, 'tool.EXE'));
});
test('on Windows an app of the Microsoft Store is found in PATH by its bare name', t => {
  const { dir, run } = windowsLookup(t, 'first/other'), alias = join(dir, 'first', 'app.EXE'), { statSync, lstatSync } = fs;
  // Node reads such an alias as a link that it cannot follow.
  const mocks = [t.mock.method(fs, 'statSync', (path: string) => { if (path === alias) throw Object.assign(new Error('EACCES'), { code: 'EACCES' }); return statSync(path); }),
    t.mock.method(fs, 'lstatSync', (path: string) => path === alias ? { isSymbolicLink: (): boolean => true } : lstatSync(path))];
  t.after(() => { for (const mocked of mocks) mocked.mock.restore(); syncBuiltinESMExports(); }); syncBuiltinESMExports();
  assert.deepEqual(run('app', 'x'), { file: alias, args: ['x'] });
});
test('on Windows a bare name is looked up in the PATH of this process when the child is given none, as Windows does', t => {
  const { dir, env, look } = windowsLookup(t, 'first/tool.EXE'), path = process.env.PATH;
  t.after(() => { process.env.PATH = path; }); process.env.PATH = env.PATH;
  assert.equal(look({ PATH: undefined }), join(dir, 'first', 'tool.EXE'));
  assert.notEqual(look({ PATH: '' }), join(dir, 'first', 'tool.EXE'));
});
test('on Windows a PATHEXT with spaces, or without any usable extension, still finds the shim', t => {
  const { dir, look } = windowsLookup(t, 'first/tool', 'first/tool.CMD');
  for (const PATHEXT of ['.COM; .EXE; .CMD', ' .CMD ', '', ';', '.JS;.PY', undefined]) assert.equal(look({ PATHEXT }), join(dir, 'System32', 'cmd.exe'), String(PATHEXT));
  assert.notEqual(look({ PATHEXT: '.EXE' }), join(dir, 'System32', 'cmd.exe'));
});
test('on Windows a path without an extension means the shim or program with that name, and the exact file only without one', t => {
  const { dir, run } = windowsLookup(t, 'npm/agent', 'npm/agent.CMD', 'npm/alone', 'npm/native', 'npm/native.EXE');
  for (const path of [join(dir, 'npm', 'agent'), './npm/agent']) assert.equal(run(path).file, join(dir, 'System32', 'cmd.exe'), path);
  assert.equal(run(join(dir, 'npm', 'native')).file, join(dir, 'npm', 'native.EXE'));
  assert.equal(run(join(dir, 'npm', 'alone')).file, join(dir, 'npm', 'alone'));
});
test('a batch file refuses a line break and a too long command in plain words, without the text of the arguments', t => {
  const { run } = windowsLookup(t, 'first/tool.CMD', 'first/native.EXE');
  for (const [arg, reason, says] of [
    ['secret\nwhoami', 'line_break', /^tool\.CMD is a batch file, which cannot take an argument with a line break\./],
    ['secret'.repeat(1400), 'too_long', /^the command with its quoting is too long for the batch file tool\.CMD\./i],
  ] as const) {
    assert.throws(() => run('tool', arg), (error: unknown) =>
      error instanceof CommandRefusedError && error.reason === reason &&
      says.test(error.message) && / Use a native \.exe\b/.test(error.message) && !error.message.includes('secret'));
    assert.deepEqual(run('native', arg).args, [arg]);
  }
  // Other validation errors do not carry CommandRefusedError.
  assert.throws(() => run('tool', 'bad\0arg'), (error: unknown) => error instanceof Error && !(error instanceof CommandRefusedError) && error.message === 'invalid_command');
});
test('a command closes soon after its end, with all that it wrote, although a process holds its output', { timeout: 20000 }, async t => {
  // On Linux more than the stream reads ahead, and less than the pipe holds: the command must not wait for its reader.
  const size = process.platform === 'linux' ? 80000 : 5000;
  const holder = `require('node:child_process').spawn(process.execPath, ['-e', 'setTimeout(() => {}, 30000)'], { detached: true, windowsHide: true, stdio: ['ignore', 'inherit', 'inherit'] })`;
  const child = spawn(process.execPath, ['-e', `const holder = ${holder}; holder.unref();
process.stderr.write(String(holder.pid), () => process.stdout.write('x'.repeat(${size}), () => process.exit(3)));`], { windowsHide: true, stdio: ['ignore', 'pipe', 'pipe'] });
  let out = 0, pid = ''; child.stderr.on('data', part => { pid += part; });
  t.after(() => { if (pid) try { process.kill(Number(pid), 'SIGKILL'); } catch { /* It has ended. */ } });
  closeAfterExit(child);
  // Nothing is read yet when the command ends, and then this process stands still for longer than the output is kept.
  child.once('exit', () => {
    child.stdout.on('data', part => { out += part.length; });
    Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 500);
  });
  assert.deepEqual(await once(child, 'close'), [3, null]); assert.equal(out, size);
  assert.ok(process.kill(Number(pid), 0), 'it waited for the holder');
});
test('the wait for held output does not keep this process alive', async () => {
  const child = spawn(process.execPath, ['-e', '0'], { windowsHide: true, stdio: ['ignore', 'pipe', 'pipe'] }), counts: number[] = [];
  const count = () => { counts.push(process.getActiveResourcesInfo().filter(name => name === 'Timeout').length); };
  child.once('exit', count); closeAfterExit(child); child.once('exit', count); // Only what closeAfterExit() does lies between the two.
  await once(child, 'exit'); assert.equal(counts[1], counts[0]);
});
test('a command gets its whole input and its end, although it reads late', { timeout: 20000 }, async () => {
  for (const size of [0, 10, 200_000]) {
    const child = spawn(process.execPath, ['-e', "setTimeout(() => { let n = 0; process.stdin.on('data', part => { n += part.length; }).on('end', () => process.stdout.write(String(n))); }, 300);"],
      { windowsHide: true, stdio: ['pipe', 'pipe', 'inherit'] });
    let out = ''; child.stdout.on('data', part => { out += part; });
    endInput(child.stdin, 'x'.repeat(size)); assert.deepEqual(await once(child, 'close'), [0, null]); assert.equal(out, String(size));
  }
});
test('process termination kills an owned subprocess tree', { timeout: 10000 }, async t => {
  const dir = directory(t), heartbeat = join(dir, 'heartbeat');
  const grandchild = `setInterval(()=>require('node:fs').appendFileSync(${JSON.stringify(heartbeat)},'x'),20);`;
  const child = spawn(process.execPath, ['-e', `require('node:child_process').spawn(process.execPath,['-e',${JSON.stringify(grandchild)}],{stdio:'inherit'});setInterval(()=>{},1000);process.stdout.write('ready');`],
    { windowsHide: true, detached: process.platform !== 'win32', stdio: ['ignore', 'pipe', 'pipe'] });
  const closed = once(child, 'close'); t.after(() => terminateProcess(child, 'SIGKILL', true));
  await once(child.stdout, 'data'); await new Promise(resolve => setTimeout(resolve, 250));
  terminateProcess(child, 'SIGKILL', true); await closed;
  const before = readFileSync(heartbeat, 'utf8'); await new Promise(resolve => setTimeout(resolve, 100));
  assert.equal(readFileSync(heartbeat, 'utf8'), before);
});
/** terminateProcess() as on Windows, with a script in the place of taskkill, and with 1/scale of its time limit. Returns the whole limit. */
function terminateOnWindows(t: TestContext, child: ChildProcess, script: string, scale: number): number | undefined {
  const platform = Object.getOwnPropertyDescriptor(process, 'platform')!, { spawn: start } = childProcess, { timeout } = AbortSignal; let limit: number | undefined;
  const mocks = [t.mock.method(childProcess, 'spawn', (file: string, args: string[], options: SpawnOptions) => start(process.execPath, ['-e', script, file, ...args], options)),
    t.mock.method(AbortSignal, 'timeout', (ms: number) => { limit = ms; return Reflect.apply(timeout, AbortSignal, [ms / scale]); })];
  Object.defineProperty(process, 'platform', { ...platform, value: 'win32' }); syncBuiltinESMExports();
  try { terminateProcess(child); }
  finally { Object.defineProperty(process, 'platform', platform); for (const mocked of mocks) mocked.mock.restore(); syncBuiltinESMExports(); }
  return limit;
}
const within = (ms: number, ended: Promise<unknown>) => Promise.race([ended.then(() => 'ended'), new Promise(resolve => { setTimeout(resolve, ms, 'still runs').unref(); })]);
test('a taskkill that does not end is given up on Windows, and the command itself is ended', { timeout: 20000 }, async t => {
  const child = spawn(process.execPath, ['-e', 'setTimeout(() => {}, 15000)'], { windowsHide: true, stdio: 'ignore' }), ended = once(child, 'exit');
  t.after(() => { child.kill('SIGKILL'); });
  const limit = terminateOnWindows(t, child, 'setTimeout(() => {}, 15000)', 300);
  assert.equal(await within(5000, ended), 'ended'); assert.equal(limit, 30_000);
});
test('a taskkill that needs 6 seconds still ends the program behind the command on Windows', { timeout: 30000 }, async t => {
  // The program holds the output of the command, so 'close' comes when both have ended.
  const child = spawn(process.execPath, ['-e', `require('node:child_process').spawn(process.execPath, ['-e', "process.stdout.write('runs'); setTimeout(() => {}, 20000)"], { windowsHide: true, stdio: 'inherit' }); setTimeout(() => {}, 20000);`],
    { windowsHide: true, detached: process.platform !== 'win32', stdio: ['ignore', 'pipe', 'ignore'] });
  const closed = once(child, 'close'), kill = t.mock.method(child, 'kill'); t.after(() => terminateProcess(child, 'SIGKILL', true));
  await once(child.stdout, 'data');
  terminateOnWindows(t, child, `const [, file, ...args] = process.argv;
setTimeout(() => { if (process.platform === 'win32') require('node:child_process').spawnSync(file, args, { windowsHide: true }); else process.kill(-args[1], 'SIGKILL'); }, 6000 / 5);`, 5);
  assert.equal(await within(10_000, closed), 'ended'); assert.equal(kill.mock.callCount(), 0);
});
test('a taskkill that cannot be started leaves no timer behind on Windows, and the command itself is ended', { timeout: 20000 }, async t => {
  const child = spawn(process.execPath, ['-e', 'setTimeout(() => {}, 15000)'], { windowsHide: true, stdio: 'ignore' }), root = process.env.SystemRoot;
  const platform = Object.getOwnPropertyDescriptor(process, 'platform')!, timers = () => process.getActiveResourcesInfo().filter(name => name === 'Timeout').length;
  const restore = () => { Object.defineProperty(process, 'platform', platform); if (root === undefined) delete process.env.SystemRoot; else process.env.SystemRoot = root; };
  t.after(() => { restore(); child.kill('SIGKILL'); });
  Object.defineProperty(process, 'platform', { ...platform, value: 'win32' }); process.env.SystemRoot = directory(t);
  const before = timers(), ended = once(child, 'exit'); terminateProcess(child); restore();
  await ended; assert.equal(timers(), before);
});
test('an exited process is not ended by its id on Windows, where a new process may have it', async t => {
  const child = spawn(process.execPath, ['-e', '0'], { windowsHide: true, stdio: 'ignore' });
  await once(child, 'exit');
  const platform = Object.getOwnPropertyDescriptor(process, 'platform')!;
  const mocked = t.mock.method(childProcess, 'spawn', () => { throw new Error('started a program'); });
  t.after(() => { Object.defineProperty(process, 'platform', platform); mocked.mock.restore(); syncBuiltinESMExports(); });
  Object.defineProperty(process, 'platform', { ...platform, value: 'win32' }); syncBuiltinESMExports();
  for (const group of [false, true]) terminateProcess(child, 'SIGKILL', group);
  assert.equal(mocked.mock.callCount(), 0);
});
