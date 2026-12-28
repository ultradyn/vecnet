// Only CI scheduling lives here; assertions and platform selection remain in
// the original suites. Run this whole command under budget.mjs, not each child
// separately: discovery/compilation and all packages share the step deadline.
import { execFileSync, spawn } from 'node:child_process';
import { mkdir, mkdtemp, realpath, chmod, readFile, writeFile, access, rm } from 'node:fs/promises';
import { globSync } from 'node:fs';
import path from 'node:path';
import os from 'node:os';
import { performance } from 'node:perf_hooks';
import { consumeBundle } from './go-bundle.mjs';
import { exportWindowsOwner } from './windows-owner.mjs';
import {prepareLauncherNode, borrowedLauncherNode, cleanupLauncherNode} from './launcher-node-fixture.mjs';
import { partition } from './partition.mjs';
import { bounded, runGoGroup, planGo, unweightedGoRoots, nativeGoLanes, nativeGoGroups, nativeGoWorkers, goCompileJobs, goCompileEnvironment } from './schedule.mjs';
import {e2eGroups,nodeGroups,nodeWorkers,planNode} from './node-schedule.mjs';
import {fileURLToPath} from 'node:url';

const [kind, laneText = '0', groupText = '0'] = process.argv.slice(2);
const lane = Number(laneText), group = Number(groupText);
const go = (args,env=process.env) => execFileSync('go', args, { env, encoding: 'utf8', stdio: ['ignore', 'pipe', 'inherit'] });
async function privateTemporary(prefix) {
  const directory = await mkdtemp(path.join(await realpath(os.tmpdir()), prefix));
  await chmod(directory, 0o700);
  return directory;
}
if (kind === 'prepare-go') {
  const jobs=goCompileJobs(process.env.CI_GO_COMPILE_JOBS);
  const stages = [
    ['mod', 'download'],
    ['build','-mod=readonly','-p',jobs,'-trimpath','std'],
    ['build','-mod=readonly','-p',jobs,'-trimpath','modernc.org/sqlite'],
    ['build','-mod=readonly','-p',jobs,'-trimpath','charm.land/bubbletea/v2','github.com/santhosh-tekuri/jsonschema/v6','github.com/modelcontextprotocol/go-sdk/mcp'],
  ];
  if (!stages[lane]) throw new Error('invalid prepare stage');
  process.stdout.write(go(stages[lane],goCompileEnvironment(process.env)));
} else if (kind === 'consume-go') {
  const platform=`${process.platform}-${process.arch}`,takeOwnership=process.platform==='linux';
  // Windows launcher tests validate the executable's ancestor ACLs. Use the
  // private directory of windows-temp.mjs, not the workspace's ancestor chain.
  let temporary=takeOwnership?undefined:await privateTemporary('vecnet-ci-go-native-');
  let bundle;
  try {
    bundle=await consumeBundle(path.resolve('dist/go-tests',platform),{sha:process.env.GITHUB_SHA,platform,takeOwnership,temporary});
    temporary??=bundle.temporary;
    await mkdir('.ci',{recursive:true});
    for(let i=0;i<6;i++)await writeFile(`.ci/go-${i}.json`,JSON.stringify(bundle.inventory.filter((_,n)=>n%6===i).map(row=>({...row,temporary}))));
    await writeFile('.ci/test2json',bundle.test2json);
    if(bundle.cliFixture)await writeFile('.ci/cli-fixture',bundle.cliFixture);
    if(bundle.owner)await exportWindowsOwner(bundle.owner);
  } catch(error) {
    if(temporary)await rm(temporary,{recursive:true,force:true});
    throw error;
  }
  console.log(`Go native bundle: ${bundle.inventory.length} packages, ${bundle.inventory.reduce((n,p)=>n+p.names.length,0)} roots`);
} else if (kind === 'prepare-launcher-node' || kind === 'cleanup-launcher-node') {
  if(process.platform!=='win32')throw new Error('job launcher Node staging is Windows Go only');
  let inventory;
  try {
    inventory=(await Promise.all(Array.from({length:6},(_,i)=>readFile(`.ci/go-${i}.json`,'utf8')))).flatMap(JSON.parse);
  } catch(error) {
    // Bundle consumption may have failed before any staging was possible.
    if(kind==='cleanup-launcher-node'&&error.code==='ENOENT')process.exit(0);
    throw error;
  }
  if(kind==='prepare-launcher-node')await prepareLauncherNode(inventory);
  else await cleanupLauncherNode(inventory);
} else if (kind === 'discover-go') {
  partition([], lane, 6);
  const metadata=go(['list','-mod=readonly','-f','{{.ImportPath}}\t{{.Dir}}\t{{len .TestGoFiles}}\t{{len .XTestGoFiles}}','./...']).trim().split(/\r?\n/).map(line=>{const [ImportPath,Dir,internal,external]=line.split('\t');return {ImportPath,Dir,hasTests:Number(internal)+Number(external)>0};});
  const packages=metadata.map(p=>p.ImportPath);
  const selected=partition(packages,lane,6);
  // The batch compile keeps Go's parallel package scheduler and avoids one
  // toolchain invocation/relink per package per root group.
  const output=selected.length ? await privateTemporary('vecnet-ci-go-discovery-') : undefined;
  const basenames=selected.map(pkg=>path.basename(pkg));
  const unique=basenames.filter((name,i)=>basenames.indexOf(name)===i);
  const batch=unique.length===selected.length;
  if(selected.length&&batch)go(['test','-mod=readonly','-p','2','-trimpath','-c','-o',output+path.sep,...selected]);
  const inventory=[];
  for(const pkg of selected){
    const meta=metadata.find(p=>p.ImportPath===pkg),directory=meta.Dir;
    const binary=path.join(output,(batch?path.basename(pkg):pkg.replace(/[^A-Za-z0-9_-]/g,'_'))+'.test'+(process.platform==='win32'?'.exe':''));
    if(!batch)go(['test','-mod=readonly','-p','2','-trimpath','-c','-o',binary,pkg]);
    const hasTests=meta.hasTests;
    if(!hasTests){inventory.push({pkg,names:[],directory,binary:null,temporary:output});continue;}
    // A missing binary for a package with test files must be RED, not a silent
    // empty-inventory success. Compilation has just returned successfully.
    await access(binary);
    const listing=execFileSync(binary,['-test.list','.'],{cwd:directory,encoding:'utf8'});
    const names=listing.trim().split(/\r?\n/).filter(Boolean);
    if(names.some(name=>!/^(?:Test\w+|Example\w*|Fuzz\w+)$/.test(name)))throw new Error('invalid binary discovery');
    inventory.push({pkg,names,directory,binary,temporary:output});
  }
  await mkdir('.ci', { recursive: true });
  if(lane===0){
    // Go1.27 builds tool commands on demand in GOCACHE. Resolve it once before
    // execution changes HOME/XDG per packet, never once per private home.
    const tool=path.resolve('.ci',`test2json-native${process.platform==='win32'?'.exe':''}`);
    go(['build','-p','2','-trimpath','-o',tool,'cmd/test2json']);
    await writeFile('.ci/test2json',tool);
  }
  await writeFile(`.ci/go-${lane}.json`, JSON.stringify(inventory));
  console.log(`Go inventory: ${inventory.length} packages, ${inventory.reduce((n, p) => n + p.names.length, 0)} root tests/examples/fuzz targets`);
} else if (kind === 'go') {
  const goLanes=nativeGoLanes(process.platform), goGroups=nativeGoGroups(process.platform);
  partition([], lane, goLanes); partition([], group, goGroups);
  const inventory = (await Promise.all(Array.from({length:6},(_,i)=>readFile(`.ci/go-${i}.json`,'utf8')))).flatMap(JSON.parse);
  const timings=JSON.parse(await readFile(new URL('./go-timings.json',import.meta.url),'utf8'));
  const profile=timings[process.platform==='win32'?'windows':'linux'];
  const tasks=planGo(inventory,profile,{lanes:goLanes,groups:goGroups})[group*goLanes+lane];
  // Every group plans the same inventory; report it once per platform.
  if(lane===0&&group===0){
    const {message,warn}=unweightedGoRoots(inventory,profile);
    console.log(`${warn&&process.env.GITHUB_ACTIONS==='true'?'::warning::':''}${message}`);
  }
  const tool=(await readFile('.ci/test2json','utf8')).trim();
  if(!tool)throw new Error('missing native test2json');
  let cliFixture;
  const requireCLIFixture=process.platform==='win32'&&process.env.GITHUB_ACTIONS==='true';
  try{cliFixture=(await readFile('.ci/cli-fixture','utf8')).trim();}
  catch(error){if(requireCLIFixture||error.code!=='ENOENT')throw error;}
  if(requireCLIFixture&&!cliFixture)throw new Error('missing native CLI fixture');
  if(cliFixture&&(!path.isAbsolute(cliFixture)||/[\r\n]/.test(cliFixture)))throw new Error('invalid native CLI fixture path');
  const launcherNode=requireCLIFixture?await borrowedLauncherNode(inventory):undefined;
  await runGoGroup(tasks,async ({pkg,selected,split,binary,directory,cost,exclusive})=>{
    if(exclusive)console.log(`ci-exclusive-go pkg=${pkg} root=${selected[0]}`);
    const filter=split?['-test.run',`^(${selected.join('|')})$`]:[];
    const started=performance.now();
    if(binary){
      const privateRoot=await privateTemporary('vecnet-ci-go-process-');
      try {
        const env={...process.env};
        if(cliFixture)env.CI_CLI_FIXTURE_HELPER=cliFixture;
        if(launcherNode)env.CI_LAUNCHER_NODE_FIXTURE=launcherNode;
        for(const [key,leaf] of Object.entries({HOME:'home',USERPROFILE:'home',APPDATA:'config',LOCALAPPDATA:'data',TMPDIR:'tmp',TMP:'tmp',TEMP:'tmp',XDG_CONFIG_HOME:'config',XDG_CACHE_HOME:'cache',XDG_DATA_HOME:'data',XDG_STATE_HOME:'state',XDG_RUNTIME_DIR:'run'})){
          env[key]=path.join(privateRoot,leaf);await mkdir(env[key],{recursive:true,mode:0o700});
        }
        await new Promise((resolve,reject)=>{
          // Parallel tests mostly wait. Without -test.parallel the GOMAXPROCS=1 of Windows would run them one after the other.
          const child=spawn(tool,['-t','-p',pkg,binary,'-test.v=test2json','-test.count=1','-test.timeout=50s','-test.parallel=4',...filter],{cwd:directory,stdio:'inherit',env});
          child.once('error',reject);
          child.once('close',(code,signal)=>code===0?resolve():reject(new Error(`${pkg} failed: exit=${code} signal=${signal}`)));
        });
      } finally {
        // A passed packet's exited child (e.g. a staged node.exe) can stay
        // mapped briefly on Windows; rm's bounded EBUSY retry covers that.
        await rm(privateRoot,{recursive:true,force:true,maxRetries:8,retryDelay:50});
      }
    }
    console.log(`ci-package pkg=${pkg} roots=${selected.length} elapsed_ms=${Math.round(performance.now()-started)} estimated_s=${cost.toFixed(3)}`);
  },process.env.GITHUB_ACTIONS==='true'?nativeGoWorkers(process.platform):2);
  console.log(`Go lane=${lane}/${goLanes} group=${group}/${goGroups} packages=${tasks.length} roots=${tasks.reduce((n,t)=>n+t.selected.length,0)}`);
} else if (kind === 'node' || kind === 'e2e') {
  const patterns = kind === 'node' ? ['connectors/hub-client/test/*.test.ts', 'connectors/launcher/test/*.test.ts', 'connectors/launcher/test/backends/*.test.ts'] : ['connectors/launcher/test/e2e/*.test.ts'];
  const all = patterns.flatMap(pattern => globSync(pattern));
  if (!all.length) throw new Error('empty Node inventory');
  if(kind==='e2e'){
    const files=partition(all,group,e2eGroups);
    if(!files.length)throw new Error('empty Node group');
    console.log(`${kind} group=${group}/${e2eGroups} files=${files.length}/${all.length}: ${files.join(', ')}`);
    execFileSync(process.execPath,['--disable-warning=ExperimentalWarning','--test','--test-reporter=tap','--test-concurrency=2',...files],{stdio:'inherit'});
  }else{
    partition([],group,nodeGroups);
    const timings=JSON.parse(await readFile(new URL('./node-timings.json',import.meta.url),'utf8'));
    const platform=process.platform==='win32'?'windows':'linux';
    const tasks=planNode(all,timings.profiles[platform],{platform})[group];
    console.log(`node group=${group}/${nodeGroups} tasks=${tasks.length} discoveredFiles=${all.length}`);
    await bounded(tasks,async task=>{
      const started=performance.now();
      const preload=task.shards>1?['--import',new URL('./node-shard-register.mjs',import.meta.url).href]:[];
      await new Promise((resolve,reject)=>{
        const child=spawn(process.execPath,[...preload,'--disable-warning=ExperimentalWarning','--test','--test-reporter=tap',task.file],{
          stdio:'inherit',env:{...process.env,CI_NODE_SHARD:String(task.shard),CI_NODE_SHARDS:String(task.shards)},
        });
        child.once('error',reject);
        child.once('close',(code,signal)=>code===0?resolve():reject(new Error(`${task.file} failed: exit=${code} signal=${signal}`)));
      });
      console.log(`ci-node-file file=${task.file} shard=${task.shard}/${task.shards} elapsed_ms=${Math.round(performance.now()-started)}`);
    },nodeWorkers(process.platform));
  }
} else throw new Error(`unknown suite: ${kind}`);
