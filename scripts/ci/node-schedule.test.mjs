import assert from 'node:assert/strict';
import test from 'node:test';
import {execFileSync,spawnSync} from 'node:child_process';
import {globSync,readFileSync} from 'node:fs';
import {mkdtemp,writeFile,rm} from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import {fileURLToPath} from 'node:url';
import {linuxBinaryFiles,nodeGroups,nodeJobGroups,nodeWorkers,planNode} from './node-schedule.mjs';

test('weighted dynamic files and case shards conserve new files without duplicating a file per group',()=>{
 const files=['a','b','c','new'];
 const profile={a:{seconds:80,shards:4},b:{seconds:30},c:{seconds:20}};
 const plan=planNode(files,profile);
 assert.equal(plan.length,nodeGroups);
 const identities=plan.flat().map(({file,shard,shards})=>[file,shard,shards]);
 assert.deepEqual(identities.sort(),[
  ['a',0,4],['a',1,4],['a',2,4],['a',3,4],
  ['b',0,1],['c',0,1],['new',0,1],
 ].sort(),'complete file/shard/shards multiset');
 for(const tasks of plan)assert.equal(new Set(tasks.map(x=>x.file)).size,tasks.length);
 assert.deepEqual(planNode([...files].reverse(),profile),plan);
 assert.throws(()=>planNode(['a','a'],profile),/duplicate/);
 assert.throws(()=>planNode(['a'],{a:{seconds:1,shards:nodeGroups+1}}),/invalid/);
});

test('shards with costs of their own are placed by them, not by their mean',()=>{
 const fillers=Array.from({length:nodeGroups-4},(_,i)=>`c${i}`);
 const profile={a:{seconds:[10,10,10,40]},b:{seconds:[10,10,10,40]},...Object.fromEntries(fillers.map(f=>[f,{seconds:20}]))};
 const plan=planNode(['a','b',...fillers],profile);
 assert.deepEqual(plan.flat().filter(t=>t.file==='a').map(t=>[t.shard,t.shards,t.seconds]).sort((x,y)=>x[0]-y[0]),[[0,4,10],[1,4,10],[2,4,10],[3,4,40]]);
 assert.deepEqual(plan.map(tasks=>tasks.reduce((n,t)=>n+t.seconds,0)).sort((x,y)=>x-y),[...Array(nodeGroups-4).fill(20),30,30,40,40],'the two long shards are in two groups');
 for(const seconds of [[],[1,0],[1,Number.NaN],[1,'2'],Array(nodeGroups+1).fill(1)])assert.throws(()=>planNode(['a'],{a:{seconds}}),/invalid/,JSON.stringify(seconds));
 assert.throws(()=>planNode(['a'],{a:{seconds:[1,1],shards:4}}),/invalid/,'a list says the number of shards itself');
});

test('a hosted Linux or Windows group runs three files at once, every other place two',()=>{
 assert.deepEqual(['linux','win32','darwin'].map(p=>nodeWorkers(p,{GITHUB_ACTIONS:'true'})),[3,3,2]);
 assert.equal(nodeWorkers('linux',{}),2);
});

test('nodeJobGroups partitions every connector group exactly once on every platform',()=>{
 assert.equal(nodeGroups,12);
 for(const name of [
  'test-node (ubuntu-24.04)','test-node-ui (ubuntu-24.04)',
  'test-node-extra-1 (ubuntu-24.04)','test-node-extra-2 (ubuntu-24.04)','test-node-extra-3 (ubuntu-24.04)','test-node-extra-4 (ubuntu-24.04)','test-node-extra-5 (ubuntu-24.04)','test-node-extra-6 (ubuntu-24.04)',
  'test-node-extra-1 (windows-2025)','test-node-extra-2 (windows-2025)','test-node-extra-3 (windows-2025)',
  'test-node-extra-1 (windows-11-arm)','test-node-extra-2 (windows-11-arm)',
 ])assert.ok(Object.hasOwn(nodeJobGroups,name),name);
 assert.deepEqual(nodeJobGroups['test-node (ubuntu-24.04)'],[]);
 assert.deepEqual(nodeJobGroups['test-node-ui (ubuntu-24.04)'],[]);
 assert.deepEqual(nodeJobGroups['test-node-extra-6 (ubuntu-24.04)'],[10]);
 assert.deepEqual(nodeJobGroups['test-e2e (ubuntu-24.04)'],[11]);
 assert.deepEqual(nodeJobGroups['test-node (windows-2025)'],[0,1]);
 assert.deepEqual(nodeJobGroups['test-node (windows-11-arm)'],[0,1,2,3]);
 for(const runner of ['ubuntu-24.04','windows-2025','windows-11-arm']){
  const entries=Object.entries(nodeJobGroups).filter(([name])=>name.endsWith(`(${runner})`));
  assert.ok(entries.length>=4,runner);
  const groups=entries.flatMap(([,list])=>list);
  assert.deepEqual([...groups].sort((a,b)=>a-b),Array.from({length:nodeGroups},(_,i)=>i),runner);
 }
});
test('Linux binary-using connector files stay in binary-equipped e2e groups and fail closed if oversharded',()=>{
 const binaryFile=linuxBinaryFiles[0];
 assert.ok(binaryFile);
 const fillers=Array.from({length:nodeGroups},(_,i)=>`c${i}.test.ts`);
 const profile={[binaryFile]:{seconds:5},...Object.fromEntries(fillers.map(f=>[f,{seconds:20}]))};
 const linuxPlan=planNode([binaryFile,...fillers],profile,{platform:'linux'});
 const e2eGroups=new Set(nodeJobGroups['test-e2e (ubuntu-24.04)']);
 const placed=linuxPlan.flatMap((tasks,g)=>tasks.filter(t=>t.file===binaryFile).map(()=>g));
 assert.equal(placed.length,1);
 assert.ok(e2eGroups.has(placed[0]),`expected ${binaryFile} in [${[...e2eGroups]}], got group ${placed[0]}`);
 assert.deepEqual(planNode([...fillers,binaryFile].reverse(),profile,{platform:'linux'}),linuxPlan);
 // Windows installs vecnet.exe in every Node and E2E job, so all groups remain eligible.
 const winProfile={[binaryFile]:{seconds:[10,10,10,10]},...Object.fromEntries(fillers.map(f=>[f,{seconds:20}]))};
 const winPlan=planNode([binaryFile,...fillers],winProfile,{platform:'windows'});
 assert.equal(winPlan.flat().filter(t=>t.file===binaryFile).length,4);
 // Oversharding a Linux binary file beyond the binary-equipped groups fails closed.
 assert.throws(()=>planNode([binaryFile],{[binaryFile]:{seconds:20,shards:e2eGroups.size+1}},{platform:'linux'}),/eligible group/);
});

test('discovered inventory splits only the measured large files, each shard in its own group',()=>{
 const cwd=fileURLToPath(new URL('../../',import.meta.url));
 const profiles=JSON.parse(readFileSync(new URL('./node-timings.json',import.meta.url),'utf8')).profiles;
 const files=['connectors/hub-client/test/*.test.ts','connectors/launcher/test/*.test.ts',
  'connectors/launcher/test/backends/*.test.ts'].flatMap(pattern=>globSync(pattern,{cwd}));
 const normalize=file=>file.replaceAll('\\','/');
 const windowsFile='connectors/launcher/test/windows-platform.test.ts';
 const paseo='connectors/launcher/test/backends/paseo.test.ts';
 const daemon='connectors/launcher/test/daemon.test.ts';
 const t3='connectors/launcher/test/backends/t3.test.ts';
 const split={
  windows:{[paseo]:10,[t3]:6,'connectors/launcher/test/acp-backend.test.ts':2,'connectors/launcher/test/cancel-faults.test.ts':3,[windowsFile]:4,[daemon]:12,'connectors/launcher/test/deadline.test.ts':6,'connectors/launcher/test/dispatch.test.ts':2,'connectors/launcher/test/parent-bridge.test.ts':2,
   'connectors/launcher/test/acp-workspace.test.ts':4,'connectors/launcher/test/worktrees.test.ts':7},
  // Windows skips the tests of the Codex engine files.
  linux:{[paseo]:4,[t3]:3,[daemon]:6,'connectors/launcher/test/backends/codex-app-server.test.ts':8,'connectors/launcher/test/codex-engine-3.test.ts':2,'connectors/launcher/test/codex-engine-4.test.ts':12,
   'connectors/launcher/test/codex-engine-system-error.test.ts':8},
 };
 const added='connectors/launcher/test/new-unprofiled-file.test.ts';
 const discovered=new Set(files.map(normalize));
 for(const file of Object.values(split).flatMap(Object.keys))assert.ok(discovered.has(file),`${file} must be discovered`);
 assert.ok(!discovered.has(added),'the simulated new file must not exist');
 for(const platform of ['windows','linux']){
  const plan=planNode([...files,added],profiles[platform],{platform});
  assert.equal(plan.length,nodeGroups);
  // Every connector group stays under 50 s at 1.7x measured times with 3 workers.
  const workers=nodeWorkers(platform==='windows'?'win32':'linux',{GITHUB_ACTIONS:'true'});
  const measured=planNode(files,profiles[platform],{platform});
  for(const [group,tasks] of measured.entries()){
   const loads=Array(workers).fill(0);
   for(const task of tasks)loads[loads.indexOf(Math.min(...loads))]+=task.seconds*1.7;
   assert.ok(Math.max(...loads)<50,`${platform} group ${group} 1.7x makespan ${Math.max(...loads).toFixed(1)}s must be <50s`);
  }
  if(platform==='linux'){
   const e2eGroups=new Set(nodeJobGroups['test-e2e (ubuntu-24.04)']);
   for(const [group,tasks] of plan.entries()){
    for(const task of tasks){
     if(linuxBinaryFiles.includes(normalize(task.file)))assert.ok(e2eGroups.has(group),`linux ${task.file} landed in group ${group}`);
    }
   }
  }
  const byFile=new Map();
  for(const [group,tasks] of plan.entries()){
   const allocated=new Set();
   for(const task of tasks){
    const file=normalize(task.file);
    assert.ok(!allocated.has(file),`${platform}: ${file} duplicated in group ${group}`);
    allocated.add(file);
    if(!byFile.has(file))byFile.set(file,[]);
    byFile.get(file).push(task);
   }
  }
  assert.equal(byFile.size,discovered.size+1,`${platform}: distinct files`);
  for(const file of [...discovered,added]){
   const count=split[platform][file]??1;
   const tasks=byFile.get(file)??[];
   assert.equal(tasks.length,count,`${platform}: ${file} task count`);
   assert.deepEqual(tasks.map(task=>task.shard).sort((a,b)=>a-b),Array.from({length:count},(_,i)=>i),`${platform}: ${file} shard identities`);
   assert.ok(tasks.every(task=>task.shards===count),`${platform}: ${file} shard total`);
  }
  assert.equal(byFile.get(added)[0].seconds,5,`${platform}: unknown-file fallback`);
 }
});

test('actual Node registration shards execute dynamic roots, nested assertions and hooks exactly once, and propagate failure',async t=>{
 const cwd=await mkdtemp(path.join(os.tmpdir(),'node conserved '));t.after(()=>rm(cwd,{recursive:true,force:true}));
 const file=path.join(cwd,'cases.test.mjs');
 await writeFile(file,`import test, {it as named, before, after, beforeEach} from 'node:test';
 import assert from 'node:assert/strict';
 const record=(kind,id)=>console.log('EVENT '+JSON.stringify([kind,id]));
 before(()=>record('global-before','worker'));after(()=>record('global-after','worker'));
 beforeEach(async context=>{
  await Promise.resolve();
  record('before-each',context.name);
  context.after(async()=>{await Promise.resolve();record('hook-cleanup',context.name);});
 });
 for(let i=0;i<13;i++)(i%2?test:named)('dynamic '+i,async context=>{
  record('root',i);
  context.after(()=>record('root-cleanup',i));
  await context.test('nested '+i,async nested=>{
   nested.after(()=>record('nested-cleanup',i));
   assert.notEqual(process.env.CI_FAIL_ROOT,String(i));
   record('nested-assertion',i);
  });
 });
 test.skip('original skip',()=>{throw Error('original skip ran')});
 `);
 const events=[];
 const env={...process.env};delete env.NODE_TEST_CONTEXT;
 const preload=new URL('./node-shard-register.mjs',import.meta.url).href;
 for(let shard=0;shard<4;shard++){
  const output=execFileSync(process.execPath,['--import',preload,'--test','--test-reporter=tap',file],{env:{...env,CI_NODE_SHARD:String(shard),CI_NODE_SHARDS:'4'},encoding:'utf8'});
  const workerEvents=[...output.matchAll(/# EVENT (.+)/g)].map(m=>JSON.parse(m[1]));
  for(const kind of ['global-before','global-after']){
   assert.deepEqual(workerEvents.filter(([name])=>name===kind),[[kind,'worker']],`${kind} once per worker`);
  }
  events.push(...workerEvents.filter(([kind])=>!kind.startsWith('global-')));
 }
 const expected=[];
 for(let i=0;i<13;i++){
  for(const kind of ['root','nested-assertion','root-cleanup','nested-cleanup'])expected.push([kind,i]);
  for(const name of ['dynamic '+i,'nested '+i]){
   expected.push(['before-each',name],['hook-cleanup',name]);
  }
 }
 const identities=rows=>rows.map(row=>JSON.stringify(row)).sort();
 assert.deepEqual(identities(events),identities(expected),'every root, nested assertion and context cleanup exactly once');
 assert.throws(()=>execFileSync(process.execPath,['--import',preload,'--test','--test-reporter=tap',file],{env:{...env,CI_NODE_SHARD:'1',CI_NODE_SHARDS:'4',CI_FAIL_ROOT:'5'},encoding:'utf8',stdio:'pipe'}),e=>{assert.equal(e.status,1);assert.match(e.stdout,/not ok/);assert.match(e.stdout,/nested 5/);assert.match(e.stdout,/ERR_ASSERTION/);return true;});
 await writeFile(file,`import {describe,it} from 'node:test';describe('new suite',()=>it('must not disappear',()=>{}));`);
 assert.throws(()=>execFileSync(process.execPath,['--import',preload,'--test','--test-reporter=tap',file],{env:{...env,CI_NODE_SHARD:'0',CI_NODE_SHARDS:'4'},encoding:'utf8',stdio:'pipe'}),e=>{assert.match(e.stdout,/added a suite/);return true;});
});

test('imported nested test/it registration fails closed across shards, including after await',async t=>{
 const cwd=await mkdtemp(path.join(os.tmpdir(),'node imported nested '));t.after(()=>rm(cwd,{recursive:true,force:true}));
 const file=path.join(cwd,'cases.test.mjs');
 const env={...process.env};delete env.NODE_TEST_CONTEXT;
 const preload=new URL('./node-shard-register.mjs',import.meta.url).href;
 for(const registration of ['test','namedTest','namedIt'])for(const afterAwait of [false,true]){
  await t.test(registration+(afterAwait?' after await':' before await'),async()=>{
   await writeFile(file,`import test, {test as namedTest,it as namedIt} from 'node:test';
   import assert from 'node:assert/strict';
   ${registration}('parent',async()=>{
    ${afterAwait?'await Promise.resolve();':''}
    console.log('IMPORTED_PARENT');
    await ${registration}('child',()=>assert.fail('imported nested assertion must fail'));
   });`);
   const results=Array.from({length:4},(_,shard)=>spawnSync(process.execPath,
    ['--import',preload,'--test','--test-reporter=tap',file],
    {env:{...env,CI_NODE_SHARD:String(shard),CI_NODE_SHARDS:'4'},encoding:'utf8'}));
   for(const result of results){assert.ifError(result.error);assert.equal(result.signal,null);}
   assert.equal(results.reduce((n,r)=>n+[...r.stdout.matchAll(/# IMPORTED_PARENT/g)].length,0),1,'actual parent executes exactly once across all four shards');
   assert.deepEqual(results.map(r=>r.status),[1,0,0,0],'selected parent must fail, never silently lose the nested assertion');
   assert.match(results[0].stdout,/unsupported imported nested registration/);
   assert.match(results[0].stdout,/not ok/);
   for(let shard=0;shard<4;shard++)assert.match(results[shard].stdout,new RegExp('ci-node-shard registered=1 selected='+(shard===0?1:0)+' shard='+shard+'/4'));
  });
 }
});

test('imported registration from exported async hooks fails closed across four shards',async t=>{
 const cwd=await mkdtemp(path.join(os.tmpdir(),'node imported hook '));t.after(()=>rm(cwd,{recursive:true,force:true}));
 const file=path.join(cwd,'cases.test.mjs');
 const env={...process.env};delete env.NODE_TEST_CONTEXT;
 const preload=new URL('./node-shard-register.mjs',import.meta.url).href;
 for(const [hook,registration] of [['beforeEach','test'],['before','it'],['afterEach','it'],['after','test']]){
  await t.test(hook+' with imported '+registration,async()=>{
   await writeFile(file,`import test, {it,${hook}} from 'node:test';
   import assert from 'node:assert/strict';
   ${hook}(async function(context){
    await Promise.resolve();
    console.log('IMPORTED_HOOK');
    await ${registration}('hook child',()=>assert.fail('hook child assertion must fail'));
   },{timeout:1000});
   test('parent',()=>{});`);
   const results=Array.from({length:4},(_,shard)=>spawnSync(process.execPath,
    ['--import',preload,'--test','--test-reporter=tap',file],
    {env:{...env,CI_NODE_SHARD:String(shard),CI_NODE_SHARDS:'4'},encoding:'utf8'}));
   for(const [shard,result] of results.entries()){
    assert.ifError(result.error);assert.equal(result.signal,null);
    if(shard===0)assert.match(result.stdout,/# IMPORTED_HOOK/,'selected parent invokes its hook');
    if(result.stdout.includes('# IMPORTED_HOOK')){
     assert.equal(result.status,1,'imported registration in a hook must never silently lose its assertion');
     assert.match(result.stdout+result.stderr,/unsupported imported nested registration/);
     assert.match(result.stdout,/not ok/);
    }else assert.equal(result.status,0,result.stdout+result.stderr);
    assert.match(result.stdout,new RegExp('ci-node-shard registered=1 selected='+(shard===0?1:0)+' shard='+shard+'/4'),'hooks and rejected children must not consume root ordinals');
   }
  });
 }
});

test('suite dynamically discovers every file and executes all shard roots exactly once',async t=>{
 const cwd=await mkdtemp(path.join(os.tmpdir(),'node suite conservation '));t.after(()=>rm(cwd,{recursive:true,force:true}));
 const {mkdir}=await import('node:fs/promises');
 const directory=path.join(cwd,'connectors/launcher/test/backends');await mkdir(directory,{recursive:true});
 await writeFile(path.join(directory,'paseo.test.ts'),`import test from 'node:test';for(let i=0;i<17;i++)test('case '+i,()=>console.log('CONSERVE '+i));`);
 await writeFile(path.join(directory,'new.test.ts'),`import test from 'node:test';test('new discovered file',()=>console.log('NEW_FILE'));`);
 await writeFile(path.join(cwd,'connectors/launcher/test/windows-platform.test.ts'),`import test from 'node:test';test('windows platform probe',()=>console.log('WIN_PLATFORM_FILE'));`);
 const suite=fileURLToPath(new URL('./suite.mjs',import.meta.url));
 const env={...process.env};delete env.NODE_TEST_CONTEXT;
 const outputs=[];
 for(let group=0;group<nodeGroups;group++)outputs.push(execFileSync(process.execPath,[suite,'node','0',String(group)],{cwd,env,encoding:'utf8'}));
 const all=outputs.join('\n');
 assert.deepEqual([...all.matchAll(/# CONSERVE (\d+)/g)].map(m=>Number(m[1])).sort((a,b)=>a-b),Array.from({length:17},(_,i)=>i));
 assert.equal([...all.matchAll(/# NEW_FILE/g)].length,1);
 assert.equal([...all.matchAll(/# WIN_PLATFORM_FILE/g)].length,1);
 if(process.platform!=='win32'){
  const e2eGroups=new Set(nodeJobGroups['test-e2e (ubuntu-24.04)']);
  const ranGroups=outputs.flatMap((output,group)=>output.includes('# WIN_PLATFORM_FILE')?[group]:[]);
  assert.equal(ranGroups.length,1);
  assert.ok(e2eGroups.has(ranGroups[0]),`expected windows-platform.test.ts in Linux e2e groups [${[...e2eGroups]}], ran in group ${ranGroups[0]}`);
 }
 assert.equal([...all.matchAll(/ci-node-shard registered=17 selected=/g)].length,process.platform==='win32'?10:4);
});
