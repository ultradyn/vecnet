import assert from 'node:assert/strict';
import test from 'node:test';
import { observeGo, buildGoProfile } from './go-profile.mjs';
import { planGo } from './schedule.mjs';
const event = e => `2026-11-18T00:00:00Z ${JSON.stringify({Time:'2026-11-18T00:00:00Z', ...e})}`;
test('only completed PASS roots and packages are measurements; failed and unfinished work is censored', () => {
 const log = [
  {Action:'start',Package:'p'}, {Action:'run',Package:'p',Test:'TestA'},
  {Action:'pass',Package:'p',Test:'TestA/sub',Elapsed:90},
  {Action:'pass',Package:'p',Test:'TestA',Elapsed:2},
  {Action:'run',Package:'p',Test:'TestB'}, {Action:'fail',Package:'p',Test:'TestB',Elapsed:50},
  {Action:'fail',Package:'p',Elapsed:53},
  {Action:'start',Package:'q'}, {Action:'run',Package:'q',Test:'TestPending'},
  {Action:'start',Package:'r'}, {Action:'run',Package:'r',Test:'TestZero'},
  {Action:'pass',Package:'r',Test:'TestZero',Elapsed:0}, {Action:'pass',Package:'r',Elapsed:0.02},
 ].map(event).join('\n');
 const obs=observeGo(log,{p:['TestA','TestB'],r:['TestZero']});
 assert.deepEqual(obs.roots,{p:{TestA:2},r:{TestZero:0.01}});
 assert.deepEqual(obs.packageElapsed,{r:0.02});
 assert.deepEqual(obs.censored.map(x=>[x.pkg,x.test??null,x.action]),[
  ['p','TestB','fail'],['p',null,'fail'],['q','TestPending','unfinished'],['q',null,'unfinished']
 ]);
});
test('a root with parallel subtests costs the time until they end, without the time in which it was paused',()=>{
 // Go leaves the parallel subtests out of the root's Elapsed: one of 20s was planned as 0.01s.
 const at=(second,e)=>`x ${JSON.stringify({Time:new Date(Date.UTC(2026,0,1)+second*1000).toISOString(),Package:'p',...e})}`;
 const obs=observeGo([
  at(0,{Action:'start'}),at(0,{Action:'run',Test:'TestSubtests'}),at(1,{Action:'run',Test:'TestSubtests/a'}),at(1,{Action:'pause',Test:'TestSubtests/a'}),
  at(1,{Action:'cont',Test:'TestSubtests/a'}),at(21,{Action:'pass',Test:'TestSubtests/a',Elapsed:20}),at(21,{Action:'pass',Test:'TestSubtests',Elapsed:0}),
  at(21,{Action:'run',Test:'TestPaused'}),at(22,{Action:'pause',Test:'TestPaused'}),at(52,{Action:'cont',Test:'TestPaused'}),at(54,{Action:'pass',Test:'TestPaused',Elapsed:3}),
  at(54,{Action:'pass',Elapsed:54}),
 ].join('\n'));
 assert.deepEqual(obs.roots,{p:{TestSubtests:21,TestPaused:3}});
});
test('Windows combines native complete maxima, never stale or subtest durations',()=>{
 const sample=(n)=>[{Action:'start',Package:'p'},{Action:'run',Package:'p',Test:'TestA'},
  {Action:'pass',Package:'p',Test:'TestA',Elapsed:n},{Action:'pass',Package:'p',Elapsed:n+0.1}].map(event).join('\n');
 const profile=buildGoProfile([{name:'test-go-windows-x64 (0)',log:sample(2)},
  {name:'test-go-windows-arm (0)',log:sample(4)}, {name:'test-go-linux (0)',log:sample(1)}],{'windows-x64':{p:['TestA']},'windows-arm':{p:['TestA']},linux:{p:['TestA']}});
 assert.equal(profile.windows.roots.p.TestA,4);
 assert.equal(profile.windows.packageElapsed.p,4.1);
 assert.equal(profile.linux.roots.p.TestA,1);
 assert.equal(profile.windows.packages.p,4);
 assert.throws(()=>buildGoProfile([{name:'test-node (x)',log:sample(1)}]),/Go job/);
});
test('singleton PASS refresh cannot turn a formerly expensive small package into a cheap whole packet',()=>{
 const names=['TestA','TestB','TestC'];
 const packet=(selected,seconds)=>[
  {Action:'start',Package:'p'},...selected.flatMap(Test=>[{Action:'run',Package:'p',Test},{Action:'pass',Package:'p',Test,Elapsed:seconds/selected.length}]),
  {Action:'pass',Package:'p',Elapsed:seconds},
 ].map(event).join('\n');
 const profile=(log,inventory={'windows-arm':{p:names}})=>buildGoProfile([{name:'test-go-windows-arm (0)',log}],inventory).windows;
 const previous=profile(packet(names,12)), fresh=profile(names.map(n=>packet([n],3)).join('\n'));
 const refreshed={...fresh,packageElapsed:{...previous.packageElapsed,...fresh.packageElapsed}};
 assert.equal(previous.packageElapsed.p,12);
 assert.equal(fresh.packageElapsed.p,undefined);
 assert.equal(profile(packet(names,7),{}).packageElapsed.p,undefined,'no inventory cannot prove scope');
 assert.equal(profile(packet(names,7),{'windows-arm':{p:[...names,'TestNew']}}).packageElapsed.p,undefined);
 assert.equal(profile(packet(names,7)).packageElapsed.p,7,'a genuine new whole PASS may replace the old cost');
 assert.deepEqual(fresh.roots.p,{TestA:3,TestB:3,TestC:3});
 const tasks=planGo([{pkg:'p',names}],refreshed,{platform:'win32'}).flat();
 assert.equal(tasks.length,3);assert.ok(tasks.every(t=>t.split));
 assert.deepEqual(tasks.flatMap(t=>t.selected).sort(),names);
});

test('unfinished roots and package executions never become zero-time observations',()=>{
 const log=[{Action:'start',Package:'p'},{Action:'run',Package:'p',Test:'TestPending'}].map(event).join('\n');
 const obs=observeGo(log);
 assert.deepEqual(obs.roots,{});assert.deepEqual(obs.packageElapsed,{});
 assert.deepEqual(obs.censored,[{pkg:'p',test:'TestPending',action:'unfinished'},{pkg:'p',action:'unfinished'}]);
});

test('overlapping packets keep root state and exclude ambiguous startup samples',()=>{
 const log=[
  {Action:'start',Package:'p'},{Action:'run',Package:'p',Test:'TestLong'},
  {Action:'start',Package:'p'},{Action:'run',Package:'p',Test:'TestShort'},
  {Action:'pass',Package:'p',Test:'TestShort',Elapsed:1},{Action:'pass',Package:'p',Elapsed:2},
  {Action:'pass',Package:'p',Test:'TestLong',Elapsed:3},{Action:'pass',Package:'p',Elapsed:4},
  {Action:'start',Package:'p'},{Action:'run',Package:'p',Test:'TestOther'},
  {Action:'pass',Package:'p',Test:'TestOther',Elapsed:2},{Action:'pass',Package:'p',Elapsed:2.5},
 ].map(event).join('\n');
 const obs=observeGo(log,{p:['TestShort','TestLong']});
 assert.deepEqual(obs.roots,{p:{TestShort:1,TestLong:3,TestOther:2}});
 assert.deepEqual(obs.packageElapsed,{});
 assert.deepEqual(obs.censored,[]);
 assert.deepEqual(obs.overhead,[0.5]);
});

for(const [linuxLanes,windowsLanes] of [[6,6],[2,6],[5,5],[5,4]])test(`archive binding requires all ${linuxLanes+2*windowsLanes} native Go logs`,async t=>{
 const {mkdtemp,writeFile,rm,readFile,rename}=await import('node:fs/promises');
 const {createHash}=await import('node:crypto');
 const {execFileSync}=await import('node:child_process');
 const path=await import('node:path'),os=await import('node:os');
 const {fileURLToPath}=await import('node:url');
 const dir=await mkdtemp(path.join(os.tmpdir(),'go-profile-'));t.after(()=>rm(dir,{recursive:true,force:true}));
 const index=[],jobs=[];
 const bound=linuxLanes!==6||windowsLanes!==6, count=linuxLanes+2*windowsLanes, sha='a'.repeat(40);
 for(const platform of ['linux','windows-x64','windows-arm'])for(let lane=0;lane<(platform==='linux'?linuxLanes:windowsLanes);lane++){
  const id=jobs.length+1,name=`test-go-${platform} (${lane})`;
  const log=[{Action:'start',Package:'p'},{Action:'run',Package:'p',Test:'TestObserved'},{Action:'pass',Package:'p',Test:'TestObserved',Elapsed:id},{Action:'pass',Package:'p',Elapsed:id+0.1}].map(event).join('\n');
  index.push(bound?{id,name,bytes:Buffer.byteLength(log),sha256:createHash('sha256').update(log).digest('hex')}:{id,name,conclusion:'success'});
  jobs.push({id,name,head_sha:sha,run_id:123,run_attempt:2,status:'completed',conclusion:'success'});
  await writeFile(path.join(dir,`${id}.log`),log);
 }
 const runMeta={id:123,head_sha:sha,run_attempt:2,status:'completed',conclusion:'success'};
 if(bound)await writeFile(path.join(dir,'run.json'),JSON.stringify(runMeta));
 const save=async()=>{await writeFile(path.join(dir,'index.json'),JSON.stringify(index));await writeFile(path.join(dir,'jobs.json'),JSON.stringify({jobs,total_count:count}));};await save();
 const out=path.join(dir,'out.json'),entry=fileURLToPath(new URL('./go-profile.mjs',import.meta.url));
 const run=()=>execFileSync(process.execPath,[entry,dir,out,'a'.repeat(40),'123','2'],{encoding:'utf8',stdio:'pipe'});
 run();const result=JSON.parse(await readFile(out,'utf8'));
 assert.equal(result.windows.roots.p.TestObserved,count);assert.equal(result.linux.roots.p.TestObserved,linuxLanes);
 assert.equal(result.source.run,123);assert.equal(result.source.attempt,2);assert.equal(result.source.logs.length,count);
 assert.ok(result.source.logs.every(row=>/^[a-f0-9]{64}$/.test(row.sha256)));
 jobs[0].run_attempt=1;await save();assert.throws(run,/binding mismatch/);jobs[0].run_attempt=2;
 jobs[0].head_sha='b'.repeat(40);await save();assert.throws(run,/binding mismatch/);jobs[0].head_sha='a'.repeat(40);
 jobs[0].run_id=124;await save();assert.throws(run,/binding mismatch/);jobs[0].run_id=123;
 const withheld=index.pop();await save();assert.throws(run,/native Go logs/);index.push(withheld);
 const oldName=index[0].name;index[0].name=`test-go-linux (${linuxLanes})`;jobs[0].name=index[0].name;
 await save();assert.throws(run,/native Go logs/);index[0].name=jobs[0].name=oldName;
 const id=index[1].id;index[1].id=index[0].id;await save();assert.throws(run,/native Go logs|binding mismatch/);index[1].id=id;
 const job=jobs[1];jobs[1]={...jobs[0]};await save();assert.throws(run,/native Go logs|binding mismatch/);jobs[1]=job;await save();
 const file=path.join(dir,'1.log');await rename(file,`${file}.missing`);assert.throws(run,/ENOENT/);await rename(`${file}.missing`,file);
 if(bound){
  assert.equal(result.windows.packageElapsed.p,undefined);
  const inventoryFile=path.join(dir,'inventory.json');
  const inventory={sha,run:123,attempt:2,platforms:Object.fromEntries(['linux','windows-x64','windows-arm'].map(k=>[k,{p:['TestObserved']}]))};
  const importWhole=()=>execFileSync(process.execPath,[entry,dir,out,sha,'123','2',inventoryFile],{encoding:'utf8',stdio:'pipe'});
  await writeFile(inventoryFile,JSON.stringify({...inventory,attempt:1}));
  assert.throws(importWhole,/inventory source\/run binding mismatch/);
  await writeFile(inventoryFile,JSON.stringify(inventory));
  importWhole();
  const whole=JSON.parse(await readFile(out,'utf8'));
  assert.equal(whole.windows.packageElapsed.p,count+0.1);
  const runFile=path.join(dir,'run.json');
  await writeFile(runFile,JSON.stringify({...runMeta,run_attempt:1}));assert.throws(run,/binding mismatch/);
  await writeFile(runFile,JSON.stringify(runMeta));
  const log=await readFile(file,'utf8');
  await writeFile(file,log.replace('Elapsed\":1}', 'Elapsed\":2}'));assert.throws(run,/log hash\/length mismatch/);
 }
});

test('a small package without a whole measurement still splits if root costs exceed the threshold',()=>{
 const names=['TestA','TestB','TestC'];
 const plan=planGo([{pkg:'p',names}],{roots:{p:{TestA:6,TestB:5,TestC:4}}},{platform:'win32'});
 assert.equal(plan.flat().length,3);
 assert.ok(plan.flat().every(t=>t.split));
});
