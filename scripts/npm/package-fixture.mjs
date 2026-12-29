// What both tests of the packed release need: the tarball installed by npm into a
// private home, and a hub started from that installation.
import assert from 'node:assert/strict';
import { execFileSync, spawn, spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { readFileSync, statSync, writeFileSync } from 'node:fs';
import { chmod, mkdir, mkdtemp, readFile, realpath, rm, writeFile } from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { npmInvocation } from './npm-command.mjs';

export const root = fileURLToPath(new URL('../../', import.meta.url));
export const manifest = JSON.parse(await readFile(path.join(root, 'npm', 'package.json'), 'utf8'));
export const tarball = path.join(root, 'dist', `vecnet-${manifest.version}.tgz`);
export const windows = process.platform === 'win32';
// GitHub's Windows machines have a slow system disk. The installation goes there, as a user's would, but
// npm's cache and what a test only unpacks to read go to the work disk.
export const scratch = windows && process.env.RUNNER_TEMP || os.tmpdir();

// Disposable fixture removal. On Windows an exited child's image can stay
// mapped briefly, so unlinking it raises EBUSY after the test itself passed.
// rm's own bounded retry (EBUSY/EPERM/ENOTEMPTY, delays growing by 50ms per
// attempt, 1.8s in total) covers that release; a persistent lock still fails.
export const removeFixture = target => rm(target, { recursive: true, force: true, maxRetries: 8, retryDelay: 50 });

function deadline(promise, ms, label) {
  let timer;
  return Promise.race([
    promise,
    new Promise((_, reject) => { timer = setTimeout(() => reject(new Error(label)), ms); }),
  ]).finally(() => clearTimeout(timer));
}

/** Install the tarball. `cli` and `hubBin` are the npm wrappers, `native` holds
 * the binaries they start. `phase(name)` prints the time since the last phase. */
export async function installPackage(t, label) {
  // Straight to stderr: a diagnostic is lost when the step's time limit ends the test.
  let last = performance.now();
  const phase = name => {
    const now = performance.now();
    console.error(`${label}: ${name} ${Math.round(now - last)} ms`);
    last = now;
  };
  // The installer intentionally rejects group-writable build-lane ancestors.
  const temporary = await mkdtemp(path.join(await realpath(windows ? os.tmpdir() : '/tmp'), 'vecnet npm smoke '));
  const cache = await mkdtemp(path.join(scratch, 'vecnet npm cache '));
  const state = { stopHub: undefined, cleanupTask: undefined, completed: false };
  t.after(async () => {
    try { if (state.stopHub) await state.stopHub(); }
    finally {
      try { if (state.cleanupTask) state.cleanupTask(); }
      finally {
        if (state.completed) await removeFixture(temporary);
        else t.diagnostic('Preserved failed npm fixture (disposable credentials): ' + temporary);
      }
    }
  });
  t.after(() => removeFixture(cache)); // Behind the hook that stops the hub: one that fails ends the others.
  const prefix = path.join(temporary, 'prefix with spaces');
  const env = { ...process.env };
  const searchPath = Object.entries(env).find(([key]) => key.toUpperCase() === 'PATH')?.[1] || '';
  for (const key of Object.keys(env)) if (key.toUpperCase() === 'PATH') delete env[key];
  env.PATH = searchPath;
  for (const key of Object.keys(env)) {
    if (/^(VECNET_|CODEX_|XDG_|HOME$|USERPROFILE$|HOMEDRIVE$|HOMEPATH$|APPDATA$|LOCALAPPDATA$)/i.test(key)) delete env[key];
  }
  env.HOME = path.join(temporary, 'home with spaces');
  env.USERPROFILE = env.HOME;
  env.APPDATA = path.join(env.HOME, 'AppData', 'Roaming');
  env.LOCALAPPDATA = path.join(env.HOME, 'AppData', 'Local');
  await mkdir(env.HOME, { mode: 0o700 });
  await mkdir(env.APPDATA, { recursive: true });
  await mkdir(env.LOCALAPPDATA, { recursive: true });
  await chmod(env.HOME, 0o700);
  env.CODEX_HOME = path.join(env.HOME, '.codex');
  await mkdir(env.CODEX_HOME, { mode: 0o700 });
  env.XDG_CONFIG_HOME = path.join(env.HOME, '.config');
  env.XDG_DATA_HOME = path.join(env.HOME, '.local', 'share');
  env.XDG_RUNTIME_DIR = path.join(temporary, 'runtime');
  await mkdir(env.XDG_RUNTIME_DIR, { mode: 0o700 });
  env.XDG_CACHE_HOME = path.join(temporary, 'cache');
  env.VECNET_CONFIG = path.join(temporary, 'unused-config.toml');
  const npm = npmInvocation([
    'install', '--global', '--prefix', prefix, '--cache', cache, '--offline', '--ignore-scripts',
    '--no-audit', '--no-fund', '--timing', '--loglevel', 'http', tarball,
  ], { env });
  // npm's own times go to stderr as they come, so a step that is cut off shows how far npm got.
  execFileSync(npm.file, npm.args, { cwd: temporary, env, timeout: 60_000, windowsHide: true, stdio: ['ignore', 'ignore', 'inherit'] });

  const installedRoot = windows ? path.join(prefix, 'node_modules', 'vecnet') : path.join(prefix, 'lib', 'node_modules', 'vecnet');
  env.PATH = (windows ? prefix : path.join(prefix, 'bin')) + path.delimiter + env.PATH;
  phase('npm install');
  const cli = path.join(installedRoot, 'bin', 'vecnet.cjs');
  const hubBin = path.join(installedRoot, 'bin', 'vecnet-hub.cjs');
  const nativeBinary = command => path.join(installedRoot, 'native', process.platform + '-' + process.arch, command + (windows ? '.exe' : ''));
  const native = { cli: nativeBinary('vecnet'), hub: nativeBinary('vecnet-hub') };
  // Node can exec the installed wrapper without routing its user arguments
  // through npm.cmd/cmd.exe.
  const invocation = (binary, args) => binary.endsWith('.cjs') ? [process.execPath, [binary, ...args]] : [binary, args];
  function run(binary, args, extra = {}) {
    return spawnSync(...invocation(binary, args), { cwd: temporary, env, encoding: 'utf8', timeout: 20_000, windowsHide: true, ...extra });
  }
  function diagnose(binary, result, extra = {}) {
    const command = path.basename(binary).replace(/\.(cjs|exe)$/, ''), native = nativeBinary(command);
    const errorInfo = error => error && ({ code: error.code, errno: error.errno, syscall: error.syscall, message: error.message });
    const summarize = result => ({ status: result.status, signal: result.signal, error: errorInfo(result.error), stderr: result.stderr?.slice(0, 2000) });
    const evidence = { native, pathLength: native.length, wrapper: summarize(result) };
    try { evidence.stat = { size: statSync(native).size }; } catch (error) { evidence.stat = errorInfo(error); }
    try {
      const bytes = readFileSync(native);
      const pe = bytes.readUInt32LE(0x3c);
      evidence.file = { sha256: createHash('sha256').update(bytes).digest('hex'), peMachine: bytes.readUInt16LE(pe + 4).toString(16) };
    } catch (error) { evidence.file = errorInfo(error); }
    // One diagnostic-only probe with constant safe arguments and identical
    // cwd/env, never a retry of a failed enrol/send/install operation.
    evidence.direct = summarize(spawnSync(native, command === 'vecnet' ? ['help'] : ['--help'], {
      cwd: temporary, env: extra.env || env, encoding: 'utf8', timeout: 10_000, windowsHide: true,
    }));
    const childEnv = extra.env || env;
    evidence.environment = Object.fromEntries(['HOME', 'USERPROFILE', 'APPDATA', 'LOCALAPPDATA', 'SystemRoot', 'WINDIR', 'TEMP', 'TMP', 'PATH', 'VECNET_BIN']
      .map(key => [key, Object.entries(childEnv).find(([name]) => name.toUpperCase() === key.toUpperCase())?.[1]]));
    writeFileSync(path.join(temporary, 'npm-failure.json'), JSON.stringify(evidence, null, 2) + '\n');
    t.diagnostic('Native failure evidence: ' + JSON.stringify(evidence));
  }
  function mustRun(binary, args, extra) {
    const result = run(binary, args, extra);
    if (result.status !== 0) diagnose(binary, result, extra);
    assert.equal(result.status, 0, path.basename(binary) + ' failed: ' + (result.stderr || result.error?.message || 'unknown failure'));
    return result.stdout;
  }
  /** Initialise and start a hub; `binary` is hubBin or native.hub. */
  async function startHub(binary) {
    const dataDir = path.join(temporary, 'hub data with spaces & symbols');
    const initialised = mustRun(binary, ['init', '--data-dir', dataDir, '--operator-name', 'npm-smoke']);
    const operatorSecret = initialised.match(/operator secret:\s+(\S+)/)?.[1];
    assert.ok(operatorSecret, 'hub init returned an operator credential');
    const hub = spawn(...invocation(binary, ['--listen', '127.0.0.1:0', '--data-dir', dataDir]), {
      cwd: temporary, env, detached: !windows, windowsHide: true, stdio: ['ignore', 'pipe', 'pipe'],
    });
    const exited = new Promise(resolve => hub.once('close', (code, signal) => resolve({ code, signal })));
    let stderr = '';
    hub.stderr.on('data', chunk => { stderr += chunk; });
    let stopping;
    state.stopHub = () => stopping ??= (async () => {
      try {
        if (hub.exitCode === null && hub.signalCode === null) {
          if (windows) {
            // Windows kill() terminates just the wrapper, not its native child.
            // Terminate the whole tree; POSIX graceful signal forwarding is not
            // available through Node's Windows process API.
            const killed = spawnSync('taskkill.exe', ['/PID', String(hub.pid), '/T', '/F'], { encoding: 'utf8', windowsHide: true });
            assert.equal(killed.status, 0, killed.stderr || killed.error?.message);
          } else hub.kill('SIGTERM');
        }
        const result = await deadline(exited, 15_000, 'hub process tree did not stop');
        if (windows) assert.ok(result.code !== 0 || result.signal, 'Windows reports forced process termination');
        else assert.equal(result.code, 0, 'hub shutdown exits cleanly');
      } finally {
        if (!windows && hub.pid) {
          try { process.kill(-hub.pid, 'SIGKILL'); } catch (error) { if (error.code !== 'ESRCH') throw error; }
        }
      }
    })();
    const base = await deadline(new Promise((resolve, reject) => {
      let output = '';
      hub.once('error', reject);
      hub.once('exit', () => reject(new Error(`hub stopped before listening: ${stderr}`)));
      hub.stdout.on('data', chunk => {
        output += chunk;
        const match = output.match(/listening on (http:\/\/127\.0\.0\.1:\d+)/);
        if (match) resolve(match[1]);
      });
    }), 10_000, 'hub did not start');
    const operatorConfig = path.join(temporary, 'operator.toml');
    const operatorContents = `[profiles.op]\nhub = ${JSON.stringify(base)}\nsecret = ${JSON.stringify(operatorSecret)}\n`;
    if (windows) mustRun(native.cli, ['local-platform', 'write-private', operatorConfig], { input: operatorContents });
    else await writeFile(operatorConfig, operatorContents, { mode: 0o600 });
    phase('hub start');
    return { base, dataDir, operatorConfig };
  }
  return { temporary, prefix, env, installedRoot, cli, hubBin, native, state, phase, run, mustRun, diagnose, startHub };
}
