import { execFileSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { chmod, cp, mkdir, readFile, readdir, rm, writeFile } from 'node:fs/promises';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { releaseInfo } from './release.mjs';
import { nativeTargets } from './platforms.mjs';
import { validateTargets } from './assemble.mjs';

const root = fileURLToPath(new URL('../../', import.meta.url));
const source = path.join(root, 'npm');
const destination = path.join(root, 'dist', 'npm');
const manifest = JSON.parse(await readFile(path.join(source, 'package.json'), 'utf8'));
releaseInfo(manifest);

// This directory contains only generated npm release files.
await rm(destination, { recursive: true, force: true });
await mkdir(destination, { recursive: true });
for (const file of ['package.json', 'README.md', 'bin']) {
  await cp(path.join(source, file), path.join(destination, file), { recursive: true });
}
for (const command of ['vecnet', 'vecnet-hub']) {
  await chmod(path.join(destination, 'bin', `${command}.cjs`), 0o755);
}

const workers = process.env.GOMAXPROCS || '2';
if (!/^[12]$/.test(workers)) throw new Error('npm build requires GOMAXPROCS=1 or 2');
const env = { ...process.env, CGO_ENABLED: '0', GOMAXPROCS: workers };
const go = args => execFileSync('go', args, { cwd: root, env, encoding: 'utf8' }).trim();
let revision = null;
try {
  revision = execFileSync('git', ['rev-parse', 'HEAD'], { cwd: root, encoding: 'utf8', stdio: ['ignore', 'pipe', 'ignore'] }).trim();
} catch { /* Build-box copies do not include .git. */ }
const assemble = process.argv[2] === '--assemble' ? process.argv[3] : null;
if (process.argv.length > 2 && (!assemble || process.argv.length !== 4)) throw new Error('usage: build.mjs [--assemble target-directory]');
if(assemble && !revision)throw new Error('assembly requires exact Git source revision');
const validated = assemble ? await validateTargets(path.resolve(assemble), {revision, version: manifest.version}) : null;
// Installed hubs check later releases by version, binaries and launcher.assets: keep these names, or automatic updates stop.
const info = { version: manifest.version, revision, go: validated?.go || go(['version']), binaries: {} };

const schemas = ['launch-input','launch-permission','launch-question','launch-answers','launch-approval-closed'];
// The launcher loads builtins dynamically from config, so an import walk rooted
// at main.ts alone is incomplete. Include all implementation modules and only
// allowlisted builtin directories; ACP enters automatically when integrated.
const builtinAllowlist = new Set(['t3','paseo','codex-app-server','acp']);
const backendRoot = 'connectors/launcher/src/backends';
const builtins = (await readdir(path.join(root,backendRoot),{withFileTypes:true})).map(entry=>{
  if (!entry.isDirectory() || !builtinAllowlist.has(entry.name)) throw new Error('unrecognized packaged backend '+entry.name);
  return entry.name;
}).sort();
for (const required of ['t3','paseo','codex-app-server','acp']) if (!builtins.includes(required)) throw new Error('missing packaged backend '+required);
info.launcher = {entry:'connectors/launcher/src/main.ts',backends:builtins,assets:{}};
async function stageLauncher(file) {
  const bytes = await readFile(path.join(root,file));
  await mkdir(path.dirname(path.join(destination,file)),{recursive:true});
  await writeFile(path.join(destination,file),bytes);
  info.launcher.assets[file] = createHash('sha256').update(bytes).digest('hex');
}
async function stageModules(directory) {
  for (const entry of await readdir(path.join(root,directory),{withFileTypes:true})) {
    const file=path.posix.join(directory,entry.name);
    if (entry.isDirectory()) await stageModules(file);
    else if (entry.isFile() && /^[A-Za-z0-9_.-]+\.ts$/.test(entry.name)) await stageLauncher(file);
    else throw new Error('non-runtime file in launcher module tree: '+file);
  }
}
for (const project of ['launcher','hub-client']) {
  await stageModules(`connectors/${project}/src`);
  const file=`connectors/${project}/package.json`;
  await mkdir(path.dirname(path.join(destination,file)), {recursive:true});
  await writeFile(path.join(destination,file), '{"type":"module"}\n');
  info.launcher.assets[file]=createHash('sha256').update(await readFile(path.join(destination,file))).digest('hex');
}
for (const name of schemas) await stageLauncher(`connectors/launcher/schema/${name}.v1.schema.json`);
await stageLauncher('connectors/launcher/systemd/vecnet-launcher-profile.service.in');
console.log(`Staged ${Object.keys(info.launcher.assets).length} launcher runtime files (${builtins.join(', ')})`);

// Build sequentially so release preparation uses at most two compiler threads.
for (const { platform, goos, goarch, suffix } of nativeTargets) {
  const directory = path.join(destination, 'native', platform);
  await mkdir(directory, { recursive: true });
  console.log(`Building vecnet ${manifest.version} for ${platform}`);
  if (validated) {
    const target = validated.targets.find(target => target.platform === platform);
    for (const command of ['vecnet','vecnet-hub']) await cp(path.join(target.dir, command + suffix), path.join(directory, command + suffix));
  } else execFileSync('go', [
    'build', '-mod=readonly', '-p', workers, '-trimpath', '-buildvcs=false',
    '-ldflags', `-s -w -X github.com/XertroV/vecnet/internal/mcpserver.Version=${manifest.version} -X github.com/XertroV/vecnet/internal/buildinfo.Version=${manifest.version}`,
    '-o', `${directory}${path.sep}`, './cmd/vecnet', './cmd/vecnet-hub',
  ], {
    cwd: root,
    env: { ...env, GOOS: goos, GOARCH: goarch, GOAMD64: 'v1', GOARM64: 'v8.0' },
    stdio: 'inherit',
  });
  for (const command of ['vecnet', 'vecnet-hub']) {
    const name = command + suffix;
    const file = path.join(directory, name);
    await chmod(file, 0o755);
    info.binaries[`native/${platform}/${name}`] = createHash('sha256').update(await readFile(file)).digest('hex');
  }
}

const { writeNotices } = await import('./notices.mjs');
await writeNotices({ root, destination: path.join(destination, 'THIRD_PARTY_NOTICES.txt'), workers });
await writeFile(path.join(destination, 'BUILD_INFO.json'), `${JSON.stringify(info, null, 2)}\n`);
console.log(`Staged ${manifest.name}@${manifest.version} in ${destination}`);
