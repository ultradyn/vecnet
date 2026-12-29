import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { audit, acceptanceReserve, attemptStart, completeJobs, parseAttempt, runDeadline } from './audit.mjs';
import { nativeTargets } from '../npm/platforms.mjs';
import { e2eGroups, nodeGroups, nodeJobGroups } from './node-schedule.mjs';
import { nativeGoGroups, nativeGoLanes, releaseJobCount } from './schedule.mjs';
import { sourceScopes } from './source-archive.mjs';
const at = seconds => new Date(Date.UTC(2026,0,1)+seconds*1000).toISOString();
// A first attempt: GitHub reports run_started_at equal to created_at.
const run={head_sha:'abc',run_attempt:1,created_at:at(0),run_started_at:at(0),status:'completed',conclusion:'success'};
const job={id:1,name:'tests',run_attempt:1,status:'completed',conclusion:'success',completed_at:at(100),steps:[{name:'setup',conclusion:'success',started_at:at(40),completed_at:at(50)}]};
// "Re-run failed jobs" keeps created_at; attempt 2 starts 600s later. The
// passing job is carried with its original times; the rerun job is new.
const rerun={...run,run_attempt:2,run_started_at:at(600)};
const carried={...job,id:11,name:'carried',run_attempt:2};
const retried={...job,id:12,name:'retried',run_attempt:2,completed_at:at(700),steps:[{name:'setup',conclusion:'success',started_at:at(640),completed_at:at(650)}]};
test('accepts completed exact-source compliant run including queue and post steps',()=>{
 assert.deepEqual(audit(run,[job],{sha:'abc',now:at(101)}).violations,[]);
});
test('rejects queue+execution reaching300 and any action/post step reaching60',()=>{
 assert.ok(audit(run,[{...job,completed_at:at(300)}],{sha:'abc',now:at(300)}).violations.some(x=>x.includes('300')));
 assert.ok(audit(run,[{...job,steps:[{name:'Post cache',conclusion:'success',started_at:at(1),completed_at:at(61)}]}],{sha:'abc',now:at(101)}).violations.some(x=>x.includes('Post cache')));
});
test('fails closed on source mismatch, absent/missing steps, failed tests and insufficient publication reserve',()=>{
 for(const [r,j,o] of [[run,[],{}],[run,[{...job,steps:[]}],{}],[{...run,head_sha:'other'},[job],{}],[run,[{...job,conclusion:'failure'}],{}],[run,[{...job,completed_at:null}],{}]])
  assert.ok(audit(r,j,{sha:'abc',now:at(101),...o}).violations.length);
 assert.ok(audit({...run,status:'in_progress',conclusion:null},[job],{sha:'abc',now:at(260),preflight:true,reserve:45}).violations.some(x=>x.includes('reserve')));
});
test('preflight inspects its own already-completed setup and refuses missing matrix jobs',()=>{
 const own={id:2,name:'accept',status:'in_progress',steps:[{name:'setup',status:'completed',conclusion:'success',started_at:at(90),completed_at:at(150)}]};
 const result=audit({...run,status:'in_progress'},[job,own],{sha:'abc',preflight:true,reserve:45,currentJob:2,expectedJobs:1,now:at(151)});
 assert.ok(result.violations.some(x=>x.includes('accept/setup')));
 assert.ok(audit(run,[job],{sha:'abc',expectedJobs:2}).violations.some(x=>x.includes('missing/unexpected jobs')));
});

test('preflight reserves publication only for a pushed version tag',()=>{
 assert.equal(acceptanceReserve('pull_request','refs/pull/1/merge'),8);
 assert.equal(acceptanceReserve('push','refs/heads/master'),8);
 assert.equal(acceptanceReserve('workflow_dispatch','refs/tags/v1.2.3'),8);
 assert.equal(acceptanceReserve('push','refs/tags/v1.2.3'),61);
});

test('tag preflight admits238s but refuses239s with the full publication reserve',()=>{
 const options={sha:'abc',preflight:true,reserve:acceptanceReserve('push','refs/tags/v1.2.3')};
 assert.deepEqual(audit(run,[job],{...options,now:at(238)}).violations,[]);
 assert.deepEqual(audit(run,[job],{...options,now:at(239)}).violations,['insufficient remaining reserve 61s at 239s']);
});

test('actual publication command caps fit the tag reserve and remain below60s',()=>{
 const workflow=readFileSync(new URL('../../.github/workflows/release.yml',import.meta.url),'utf8');
 const jobs=jobsOf(workflowText('release.yml'));
 {
  const folders=block(jobs.get('test-node-linux'),'sparse-checkout')?.trim().split(/\s+/)??[];
  assert.ok(folders.some(folder=>'.github/workflows/release.yml'.startsWith(folder+'/')),'test-node-linux checkout must include the workflow audited here');
 }
 assert.ok(sourceScopes.node.some(folder=>'.github/workflows/release.yml'.startsWith(folder+'/')),'Windows node source archive must include the workflow audited here');
 const accept=workflow.slice(workflow.indexOf('\n  accept:'));
 const npm=accept.match(/run: node scripts\/ci\/budget\.mjs (\d+) node scripts\/npm\/release\.mjs publish\b/);
 const github=accept.match(/run: node scripts\/ci\/budget\.mjs (\d+) node scripts\/ci\/github-release\.mjs\b/);
 assert.ok(npm,'accept must own the real npm publication command');
 assert.ok(github,'accept must own GitHub Release creation');
 assert.equal(Number(npm[1]),40000,'npm upload needs more than the failed14s cap');
 assert.equal(Number(github[1]),14000);
 assert.equal(acceptanceReserve('push','refs/tags/v1.2.3'),(Number(npm[1])+Number(github[1]))/1000+7);
 for(const [,ms] of workflow.matchAll(/scripts\/ci\/budget\.mjs (\d+)/g)) assert.ok(Number(ms)>0&&Number(ms)<60000,`command cap ${ms} must be <60s`);
});

test('no run waits behind another commit, because that wait would count against its 300s',()=>{
 const workflow=readFileSync(new URL('../../.github/workflows/release.yml',import.meta.url),'utf8');
 const block=workflow.match(/^concurrency:\n  group: (.+)\n  cancel-in-progress: (.+)\n/m);
 assert.ok(block,'release.yml must declare its concurrency policy');
 // The operators used here mean the same in JavaScript as in Actions expressions.
 const evaluate=(text,github)=>text.replace(/\$\{\{(.+?)\}\}/g,(_,expression)=>new Function('github',`return ${expression}`)(github));
 const policy=(event_name,ref,sha)=>({group:evaluate(block[1],{event_name,ref,sha}),cancel:evaluate(block[2],{event_name,ref,sha})==='true'});
 const pr=policy('pull_request','refs/pull/1/merge','a');
 assert.deepEqual(policy('pull_request','refs/pull/1/merge','b'),pr,'a new push must reach the superseded run');
 assert.equal(pr.cancel,true,'and replace it instead of waiting');
 assert.notEqual(policy('pull_request','refs/pull/2/merge','a').group,pr.group,'other pull requests are independent');
 const master=policy('push','refs/heads/master','a'),tag=policy('push','refs/tags/v1.2.3','a');
 assert.notEqual(policy('push','refs/heads/master','b').group,master.group,'pushes to master must not queue');
 assert.notEqual(tag.group,master.group,'a release pushes master and its tag at one commit');
 assert.equal(policy('push','refs/tags/v1.2.3','a').group,tag.group,'one tag at one commit never publishes twice at once');
 for(const [event,ref] of [['push','refs/heads/master'],['push','refs/tags/v1.2.3'],['workflow_dispatch','refs/heads/master']])
  assert.equal(policy(event,ref,'a').cancel,false,`${event} on ${ref} must never be cancelled`);
});

test('a re-run-failed-jobs attempt is measured from its own start, not run creation',()=>{
 // Measured from created_at this would be 700s and could never pass.
 const result=audit(rerun,[carried,retried],{sha:'abc',attempt:2});
 assert.deepEqual(result.violations,[]);
 assert.equal(result.elapsed,100);
 assert.equal(attemptStart(rerun),Date.parse(at(600)));
 assert.equal(runDeadline(rerun),Date.parse(at(600))+299000);
});

test('rerun preflight keeps the same <300s attempt budget and publication reserve',()=>{
 const options={sha:'abc',attempt:2,preflight:true,reserve:acceptanceReserve('push','refs/tags/v1.2.3')};
 const live={...rerun,status:'in_progress',conclusion:null};
 assert.deepEqual(audit(live,[carried,retried],{...options,now:at(838)}).violations,[]);
 assert.deepEqual(audit(live,[carried,retried],{...options,now:at(839)}).violations,['insufficient remaining reserve 61s at 239s']);
 assert.ok(audit(live,[carried,retried],{...options,now:at(900)}).violations.some(x=>x.includes('must be <300s')));
});

test('an attempt exceeding 300s after its own start still fails',()=>{
 const slow={...retried,completed_at:at(900)};
 assert.ok(audit(rerun,[carried,slow],{sha:'abc',attempt:2}).violations.some(x=>x.includes('300')));
});

test('first-attempt semantics are unchanged: run_started_at equals created_at',()=>{
 assert.equal(attemptStart(run),Date.parse(run.created_at));
 assert.equal(audit(run,[job],{sha:'abc',attempt:1}).elapsed,100);
});

test('fails closed on missing or mixed attempt evidence',()=>{
 assert.ok(audit({...rerun,run_started_at:undefined},[carried,retried],{sha:'abc'}).violations.includes('missing attempt start timestamp'));
 assert.ok(audit({...rerun,run_attempt:undefined},[carried,retried],{sha:'abc'}).violations.includes('missing run attempt'));
 // The audited attempt must be the one the API returned.
 assert.ok(audit(rerun,[carried,retried],{sha:'abc',attempt:3}).violations.some(x=>x.includes('not audited attempt 3')));
 // A job record from another attempt (a failed original) must not count.
 const stale={...retried,id:13,name:'stale',run_attempt:1,conclusion:'failure'};
 const violations=audit(rerun,[carried,stale],{sha:'abc',attempt:2}).violations;
 assert.ok(violations.includes('job stale belongs to attempt 1'));
 assert.ok(violations.includes('job stale incomplete/failed'));
 // Every other check still applies to carried jobs.
 assert.ok(audit(rerun,[{...carried,steps:[]},retried],{sha:'abc',attempt:2}).violations.includes('job carried missing steps'));
 assert.ok(audit({...rerun,head_sha:'other'},[carried,retried],{sha:'abc',attempt:2}).violations.includes('source SHA mismatch'));
});

test('a rerun waits until GitHub lists every carried job',async()=>{
 // Seen on run 51651233207 attempt 2: accept started 4s after the attempt and got 28 of 33 jobs.
 const list=n=>Array.from({length:n},(_,i)=>({id:i}));
 const reading=counts=>{let reads=0,waits=0;return {read:()=>list(counts[Math.min(reads++,counts.length-1)]),pause:async()=>{waits++;},seen:()=>[reads,waits]};};
 const late=reading([28,30,33]);
 assert.equal((await completeJobs(late.read,33,late.pause)).length,33);
 assert.deepEqual(late.seen(),[3,2]);
 const complete=reading([33]);
 assert.equal((await completeJobs(complete.read,33,complete.pause)).length,33);
 assert.deepEqual(complete.seen(),[1,0],'a complete list costs no time');
 // Too many jobs is a finding, not a list that is still growing.
 const extra=reading([34]);
 assert.equal((await completeJobs(extra.read,33,extra.pause)).length,34);
 assert.deepEqual(extra.seen(),[1,0]);
 // A list that stays short goes to the audit, which refuses it.
 const short=reading([28]);
 const jobs=await completeJobs(short.read,33,short.pause);
 assert.ok(audit(run,jobs,{sha:'abc',expectedJobs:33}).violations.includes('missing/unexpected jobs: 28, expected 33'));
 assert.deepEqual(short.seen(),[6,5]);
});

test('attempt selection accepts only positive integers',()=>{
 assert.equal(parseAttempt('2'),2);
 assert.equal(parseAttempt(3),3);
 for(const bad of [undefined,'','0','1.5','x',0,-1])assert.throws(()=>parseAttempt(bad),/invalid run attempt/);
});

test('audit reads only the audited attempt and binds the overall deadline to it',()=>{
 const source=readFileSync(new URL('./audit.mjs',import.meta.url),'utf8');
 assert.match(source,/actions\/runs\/\$\{id\}\/attempts\/\$\{attempt\}`\)/);
 assert.match(source,/actions\/runs\/\$\{id\}\/attempts\/\$\{attempt\}\/jobs\?/);
 assert.doesNotMatch(source,/filter=latest/);
 assert.match(source,/CI_RUN_DEADLINE=\$\{runDeadline\(run\)\}/);
 const status=readFileSync(new URL('./status.mjs',import.meta.url),'utf8');
 assert.match(status,/'completed',String\(run\.run_attempt\)\]/,'completed-run audit must name its triggering attempt');
});

// What go-cache.yml saves is read by every pull request and by release builds.
// These tests live here because CI runs this file with the workflows checked out.
const workflowText=name=>readFileSync(new URL(`../../.github/workflows/${name}`,import.meta.url),'utf8').replace(/^\s*#.*\n/gm,'');
const jobsOf=text=>new Map(text.slice(text.indexOf('\njobs:\n')+7).split(/^  (?=[\w-]+:\n)/m).slice(1).map(job=>[job.slice(0,job.indexOf(':')),job]));
const stepsOf=job=>job.slice(job.indexOf('\n    steps:')).split(/^      - /m).slice(1);
const field=(text,name)=>text.match(new RegExp(`^ *${name}: (.+)$`,'m'))?.[1];
const block=(text,name)=>text.match(new RegExp(`^ *${name}: \\|\\n((?: {12}.+\\n)+)`,'m'))?.[1];
const condition=(text,values)=>new Function(...Object.keys(values),`return ${text.replace(/^\$\{\{(.+)\}\}$/,'$1')}`)(...Object.values(values));
const saver=()=>{const text=workflowText('go-cache.yml'),jobs=jobsOf(text);return {text,jobs,steps:[...jobs.values()].flatMap(stepsOf)};};

test('the web UI tests run in their own Wave-1 Linux job and nowhere else',()=>{
 const jobs=jobsOf(workflowText('release.yml')),ui=jobs.get('test-node-ui');
 assert.ok(ui,'test-node-ui job must exist');
 const head=ui.slice(0,ui.indexOf('\n    steps:')),steps=stepsOf(ui);
 assert.equal(field(head,'name'),'test-node-ui (ubuntu-24.04)');
 assert.equal(field(head,'runs-on'),'ubuntu-24.04');
 assert.equal(field(head,'timeout-minutes'),'5');
 assert.equal(field(head,'needs'),undefined,'web UI tests need no target binary and run in Wave 1');
 assert.equal(field(head,'if'),undefined);
 const uiSteps=steps.filter(step=>step.includes('internal/ui/jstest'));
 assert.equal(uiSteps.length,1);
 assert.equal(field(uiSteps[0],'run'),'node scripts/ci/budget.mjs 53000 node --test --test-concurrency=2 internal/ui/jstest/');
 assert.equal(field(uiSteps[0],'timeout-minutes'),'1');
 assert.equal(field(uiSteps[0],'if'),undefined);
 assert.equal(field(uiSteps[0],'continue-on-error'),undefined);
 const folders=block(ui,'sparse-checkout').trim().split(/\s+/);
 for(const folder of ['connectors','docs/protocol','internal','scripts'])assert.ok(folders.includes(folder),folder);
 assert.equal(field(steps.find(step=>step.includes('actions/checkout@')),'persist-credentials'),'false');
 const nativeNode=steps.findIndex(step=>field(step,'run')==='node scripts/ci/budget.mjs 53000 node scripts/ci/native-node.mjs');
 const uiIndex=steps.findIndex(step=>step.includes('internal/ui/jstest'));
 assert.ok(nativeNode>=0&&nativeNode<uiIndex,'test-node-ui must select native Node before running web UI tests');
 for(const step of steps)assert.equal(field(step,'timeout-minutes'),'1',step);
 assert.equal(workflowText('release.yml').split('internal/ui/jstest').length,2);
});

test('every system runs each Node group exactly once',()=>{
 const jobs=jobsOf(workflowText('release.yml'));
 const linNode=stepsOf(jobs.get('test-node-linux')),linUi=stepsOf(jobs.get('test-node-ui')),linExtra=stepsOf(jobs.get('test-node-linux-extra'));
 const winNode=stepsOf(jobs.get('test-node-windows-x64')),winExtra=stepsOf(jobs.get('test-node-windows-extra')),e2e=stepsOf(jobs.get('test-e2e-linux'));
 const winSourceRestore='node dist/node-source/win32-${{ runner.arch == \'ARM64\' && \'arm64\' || \'x64\' }}/restore-source.mjs restore dist/node-source/win32-${{ runner.arch == \'ARM64\' && \'arm64\' || \'x64\' }} "${{ github.sha }}"';
 const winNativeName="native-win32-${{ runner.arch == 'ARM64' && 'arm64' || 'x64' }}";
 const coversFolder=(folders,target)=>folders.some(folder=>target===folder||target.startsWith(folder+'/'));
 {
  const target=jobs.get('target-linux-x64'),targetSteps=stepsOf(target),targetFolders=block(target,'sparse-checkout').trim().split(/\s+/);
  for(const folder of sourceScopes.node)assert.ok(coversFolder(targetFolders,folder),`target sparse-checkout must cover node source folder ${folder}`);
  const stage=targetSteps.find(step=>field(step,'run')==='node scripts/ci/budget.mjs 53000 node scripts/ci/source-archive.mjs stage dist/node-source/${{ env.CI_TARGET_PLATFORM }} node');
  assert.ok(stage,'target must stage the node source archive');
  assert.equal(field(stage,'if'),"env.GOOS == 'windows'");
  assert.equal(field(stage,'timeout-minutes'),'1');
  const upload=targetSteps.find(step=>step.includes('actions/upload-artifact@'));
  assert.equal(field(upload,'path'),'dist');
  const build=jobs.get('build'),buildSteps=stepsOf(build);
  const buildDownload=buildSteps.find(step=>step.includes('actions/download-artifact@'));
  assert.equal(field(buildDownload,'path'),'dist');
  assert.equal(field(buildDownload,'merge-multiple'),'true');
  assert.ok(buildSteps.some(step=>field(step,'run')==='node scripts/ci/budget.mjs 53000 node scripts/npm/build.mjs --assemble dist/targets'));
  const releaseUpload=buildSteps.find(step=>step.includes('actions/upload-artifact@'));
  assert.ok(!block(releaseUpload,'path').includes('node-source'),'npm-release must not ship dist/node-source');
 }
 const parseNeeds=head=>(field(head,'needs')??'').replace(/^\[|\]$/g,'').split(',').map(s=>s.trim()).filter(Boolean).sort();
 {
  const text=jobs.get('test-node-linux'),head=text.slice(0,text.indexOf('\n    steps:'));
  assert.equal(field(head,'name'),'test-node (ubuntu-24.04)');
  assert.equal(field(head,'runs-on'),'ubuntu-24.04');
  assert.equal(field(head,'timeout-minutes'),'5');
  assert.equal(field(head,'needs'),undefined);assert.equal(field(head,'if'),undefined);
  const folders=block(text,'sparse-checkout').trim().split(/\s+/);
  for(const folder of ['.github/workflows','connectors','internal/testfixture','npm','scripts'])assert.ok(folders.includes(folder),folder);
  assert.ok(!folders.includes('internal'),'Linux guards do not need the full internal tree');
  assert.equal(field(linNode.find(step=>step.includes('actions/checkout@')),'persist-credentials'),'false');
  const setupNode=linNode.findIndex(step=>step.includes('uses: actions/setup-node@v6')&&field(step,'node-version')==="'24'");
  const dlGo=linNode.findIndex(step=>field(step,'run')==='node scripts/ci/budget.mjs 53000 node scripts/ci/toolchain.mjs download');
  const extGo=linNode.findIndex(step=>field(step,'run')==='node scripts/ci/budget.mjs 53000 node scripts/ci/toolchain.mjs extract');
  const firstTest=linNode.findIndex(step=>field(step,'run')?.includes('node --test'));
  const cons=linNode.findIndex(step=>field(step,'run')==='node scripts/ci/budget.mjs 53000 node --test scripts/ci/suite.test.mjs scripts/ci/go-bundle.test.mjs scripts/ci/source-archive.test.mjs');
  assert.ok(setupNode>=0&&dlGo>setupNode&&extGo>dlGo&&firstTest>extGo&&cons>extGo,'test-node-linux must set up Node 24 and pinned Go before tests and compiled Go conservation');
  assert.equal(field(linNode[cons],'name'),'Test compiled Go execution conservation');
  assert.equal(field(linNode[cons],'if'),undefined);
  assert.equal(field(linNode[cons],'continue-on-error'),undefined);
  assert.ok(!stepsOf(jobs.get('test-compile-linux')).some(step=>step.includes('suite.test.mjs')||step.includes('go-bundle.test.mjs')||step.includes('source-archive.test.mjs')),'conservation tests must leave test-compile-linux so Linux Go lanes start earlier');
  for(const step of linNode)assert.equal(field(step,'timeout-minutes'),'1',step);
 }
 {
  const text=jobs.get('test-node-linux-extra'),head=text.slice(0,text.indexOf('\n    steps:'));
  assert.equal(field(head,'name'),'test-node-extra-${{ matrix.part }} (ubuntu-24.04)');
  assert.equal(field(head,'runs-on'),'ubuntu-24.04');
  assert.equal(field(head,'timeout-minutes'),'5');
  assert.equal(field(head,'fail-fast'),'false');
  assert.equal(field(head,'part'),'[1, 2, 3, 4, 5, 6]');
  assert.equal(field(head,'needs'),undefined);assert.equal(field(head,'if'),undefined);
  const folders=block(text,'sparse-checkout').trim().split(/\s+/);
  for(const folder of ['connectors','docs/protocol','internal/envelope','npm','scripts'])assert.ok(folders.includes(folder),folder);
  assert.ok(!folders.includes('internal'),'connector jobs only need internal/envelope');
  assert.equal(field(linExtra.find(step=>step.includes('actions/checkout@')),'persist-credentials'),'false');
  const nativeNode=linExtra.findIndex(step=>field(step,'run')==='node scripts/ci/budget.mjs 53000 node scripts/ci/native-node.mjs');
  const firstSuite=linExtra.findIndex(step=>field(step,'run')?.includes('scripts/ci/suite.mjs'));
  assert.ok(nativeNode>=0&&nativeNode<firstSuite,'test-node-linux-extra must select native Node before suite.mjs');
  for(const step of linExtra)assert.equal(field(step,'timeout-minutes'),'1',step);
 }
 for(const [job,runner,steps] of [['test-node-windows-x64','windows-2025','&node-windows-steps'],['test-node-windows-arm','windows-11-arm','*node-windows-steps']]){
  const text=jobs.get(job),head=text.slice(0,text.indexOf('\n    steps:'));
  assert.equal(field(head,'name'),`test-node (${runner})`,job);
  assert.equal(field(head,'runs-on'),runner,job);assert.equal(field(text,'steps'),steps,job);assert.equal(field(head,'if'),undefined,job);
  assert.equal(field(head,'VECNET_BIN'),'${{ github.workspace }}/bin/vecnet.exe',job);
  assert.deepEqual(parseNeeds(head),[job==='test-node-windows-x64'?'target-win32-x64':'target-win32-arm64'],job);
 }
 {
  assert.ok(!winNode.some(step=>step.includes('actions/checkout@')),'Windows test-node restores committed source instead of checking out');
  const autocrlf=winNode.findIndex(step=>field(step,'run')==='git config --global core.autocrlf false');
  const setupNode=winNode.findIndex(step=>step.includes('uses: actions/setup-node@v6')&&field(step,'node-version')==="'24'");
  const download=winNode.findIndex(step=>step.includes('actions/download-artifact@')&&field(step,'name')===winNativeName&&field(step,'path')==='dist');
  const restore=winNode.findIndex(step=>field(step,'run')===winSourceRestore);
  const temp=winNode.findIndex(step=>field(step,'run')==='node scripts/ci/windows-temp.mjs');
  const ownerOnly=winNode.findIndex(step=>field(step,'run')==='node scripts/ci/native.mjs --owner-only');
  const nativeInstall=winNode.findIndex(step=>field(step,'run')==='node scripts/ci/budget.mjs 53000 node scripts/ci/native.mjs');
  const firstTest=winNode.findIndex(step=>field(step,'run')?.includes('node --test'));
  assert.ok(autocrlf>=0&&autocrlf<firstTest,'Windows test-node must preserve LF bytes before its tests');
  assert.ok(setupNode>=0&&download>setupNode&&restore>download&&temp>restore&&ownerOnly>temp&&nativeInstall>ownerOnly&&firstTest>nativeInstall,'Windows test-node must set up Node first, then download, restore source, stage temp/owner/binary before tests');
  for(const step of winNode)assert.equal(field(step,'timeout-minutes'),'1',step);
 }
 const winExtraRows=[];
 {
  const text=jobs.get('test-node-windows-extra'),head=text.slice(0,text.indexOf('\n    steps:'));
  assert.equal(field(head,'name'),'test-node-extra-${{ matrix.part }} (${{ matrix.runner }})');
  assert.equal(field(head,'runs-on'),'${{ matrix.runner }}');
  assert.equal(field(head,'timeout-minutes'),'5');
  assert.equal(field(head,'fail-fast'),'false');
  assert.equal(field(head,'if'),undefined);
  assert.equal(field(head,'VECNET_BIN'),'${{ github.workspace }}/bin/vecnet.exe');
  assert.deepEqual(parseNeeds(head),['build','test-go-queued']);
  for(const m of head.matchAll(/- \{runner: ([\w.-]+), part: (\d+), first: (\d+)\}/g))winExtraRows.push({runner:m[1],part:Number(m[2]),first:Number(m[3])});
  assert.equal(winExtraRows.length,5);
  assert.ok(!winExtra.some(step=>step.includes('actions/checkout@')),'Windows extra jobs restore committed source instead of checking out');
  const autocrlf=winExtra.findIndex(step=>field(step,'run')==='git config --global core.autocrlf false');
  const download=winExtra.findIndex(step=>step.includes('actions/download-artifact@')&&field(step,'name')===winNativeName&&field(step,'path')==='dist');
  const restore=winExtra.findIndex(step=>field(step,'run')===winSourceRestore);
  const temp=winExtra.findIndex(step=>field(step,'run')==='node scripts/ci/windows-temp.mjs');
  const ownerOnly=winExtra.findIndex(step=>field(step,'run')==='node scripts/ci/native.mjs --owner-only');
  const nativeNode=winExtra.findIndex(step=>field(step,'run')==='node scripts/ci/budget.mjs 53000 node scripts/ci/native-node.mjs');
  const nativeInstall=winExtra.findIndex(step=>field(step,'run')==='node scripts/ci/budget.mjs 53000 node scripts/ci/native.mjs');
  const firstSuite=winExtra.findIndex(step=>field(step,'run')?.includes('scripts/ci/suite.mjs'));
  assert.ok(autocrlf>=0&&autocrlf<firstSuite,'Windows extra must preserve LF bytes before suite.mjs');
  assert.ok(download>=0&&restore>download&&temp>restore&&ownerOnly>temp&&nativeNode>ownerOnly&&nativeInstall>nativeNode&&firstSuite>nativeInstall,'Windows extra must download, restore source, stage temp/owner, select native Node and install native binary before suite.mjs');
  for(const step of winExtra)assert.equal(field(step,'timeout-minutes'),'1',step);
 }
 for(const [name,runner,target,steps] of [['test-e2e-linux','ubuntu-24.04','target-linux-x64','&e2e-steps'],['test-e2e-windows-x64','windows-2025','target-win32-x64','*e2e-steps'],['test-e2e-windows-arm','windows-11-arm','target-win32-arm64','*e2e-steps']]){
  const text=jobs.get(name),head=text.slice(0,text.indexOf('\n    steps:'));
  assert.equal(field(head,'name'),`test-e2e (${runner})`,name);
  assert.equal(field(head,'runs-on'),runner,name);assert.equal(field(text,'steps'),steps,name);assert.equal(field(head,'if'),undefined,name);
  assert.equal(field(head,'timeout-minutes'),'5',name);
  assert.equal(field(head,'VECNET_BIN'),`\${{ github.workspace }}/bin/vecnet${runner.startsWith('windows')?'.exe':''}`,name);
  assert.deepEqual(parseNeeds(head),[target],name);
 }
 {
  const autocrlf=e2e.findIndex(step=>field(step,'run')==='git config --global core.autocrlf false'&&field(step,'if')==="runner.os == 'Windows'");
  const checkout=e2e.find(step=>step.includes('actions/checkout@'));
  assert.ok(checkout,'Linux test-e2e keeps its sparse checkout');
  assert.equal(field(checkout,'if'),"runner.os != 'Windows'");
  assert.equal(field(checkout,'persist-credentials'),'false');
  const folders=block(checkout,'sparse-checkout').trim().split(/\s+/);
  for(const folder of ['connectors','docs/protocol','internal/envelope','npm','scripts'])assert.ok(folders.includes(folder),folder);
  assert.ok(!folders.includes('internal'),'e2e jobs only need internal/envelope');
  // A pattern without merge-multiple puts each artifact into a folder of its own.
  const download=e2e.findIndex(step=>step.includes('actions/download-artifact@')&&field(step,'path')==='dist'&&field(step,'merge-multiple')==='true'
   &&field(step,'pattern')==="native-${{ runner.os == 'Windows' && 'win32' || 'linux' }}-${{ runner.arch == 'ARM64' && 'arm64' || 'x64' }}");
  const restore=e2e.findIndex(step=>field(step,'run')===winSourceRestore&&field(step,'if')==="runner.os == 'Windows'");
  const temp=e2e.findIndex(step=>field(step,'run')==='node scripts/ci/windows-temp.mjs'&&field(step,'if')==="runner.os == 'Windows'");
  const ownerOnly=e2e.findIndex(step=>field(step,'run')==='node scripts/ci/native.mjs --owner-only'&&field(step,'if')==="runner.os == 'Windows'");
  const nativeNode=e2e.findIndex(step=>field(step,'run')==='node scripts/ci/budget.mjs 53000 node scripts/ci/native-node.mjs');
  const nativeInstall=e2e.findIndex(step=>field(step,'run')==='node scripts/ci/budget.mjs 53000 node scripts/ci/native.mjs');
  const firstSuite=e2e.findIndex(step=>field(step,'run')?.includes('scripts/ci/suite.mjs'));
  assert.ok(autocrlf>=0&&autocrlf<firstSuite,'Windows test-e2e must preserve LF bytes before suite.mjs');
  assert.ok(download>=0&&restore>download&&temp>restore&&ownerOnly>temp&&nativeNode>ownerOnly&&nativeInstall>nativeNode&&firstSuite>nativeInstall,'test-e2e must restore source, stage Windows temp/owner, select native Node and install native binary before suite.mjs');
  for(const step of e2e)assert.equal(field(step,'timeout-minutes'),'1',step);
 }
 assert.deepEqual(e2e.map(step=>[field(step,'name'),field(step,'run')?.match(/^node scripts\/ci\/budget\.mjs 53000 node scripts\/ci\/suite\.mjs e2e 0 (\d+)$/)?.[1],field(step,'if')]).filter(([,group])=>group!==undefined),Array.from({length:e2eGroups},(_,g)=>[`e2e complete group ${g+1} of ${e2eGroups}`,String(g),undefined]));
 // The runner has two workers. A group of one file leaves one of them without work.
 assert.ok(readdirSync(new URL('../../connectors/launcher/test/e2e/',import.meta.url)).filter(name=>name.endsWith('.e2e.test.ts')).length>=2*e2eGroups);
 for(const step of [...linNode,...linUi,...linExtra,...winNode,...winExtra,...e2e])assert.equal(field(step,'continue-on-error'),undefined);
 const extract=(list,ctx)=>list.filter(step=>condition(field(step,'if')??'true',ctx))
  .map(step=>[field(step,'name'),field(step,'run')?.match(/^node scripts\/ci\/budget\.mjs 53000 node scripts\/ci\/suite\.mjs node 0 (\d+)$/)?.[1],field(step,'timeout-minutes')]).filter(([,group])=>group!==undefined);
 for(const [os,arch,runner] of [['Linux','X64','ubuntu-24.04'],['Windows','X64','windows-2025'],['Windows','ARM64','windows-11-arm']]){
  const byJob=os==='Linux'?[
   [`test-node (${runner})`,extract(linNode,{runner:{os,arch}})],
   [`test-node-ui (${runner})`,extract(linUi,{runner:{os,arch}})],
   ...[1,2,3,4,5,6].map(part=>[`test-node-extra-${part} (${runner})`,extract(linExtra,{runner:{os,arch},matrix:{part}})]),
   [`test-e2e (${runner})`,extract(e2e,{runner:{os,arch}})],
  ]:[
   [`test-node (${runner})`,extract(winNode,{runner:{os,arch}})],
   ...winExtraRows.filter(row=>row.runner===runner).map(row=>[`test-node-extra-${row.part} (${runner})`,extract(winExtra,{runner:{os,arch},matrix:row})]),
   [`test-e2e (${runner})`,extract(e2e,{runner:{os,arch}})],
  ];
  for(const [jobName,ran] of byJob){
   assert.deepEqual(ran.map(([,group])=>Number(group)).sort((a,b)=>a-b),nodeJobGroups[jobName],jobName);
   for(const [name,group,timeout] of ran){assert.equal(name,`node complete group ${Number(group)+1} of ${nodeGroups}`);assert.equal(timeout,'1');}
  }
  const allGroups=byJob.flatMap(([,ran])=>ran.map(([,group])=>Number(group)));
  assert.deepEqual(allGroups.sort((a,b)=>a-b),Array.from({length:nodeGroups},(_,i)=>i),`${os} ${arch}`);
 }
});

test('every system runs every scheduled Go lane and group exactly once and releaseJobCount matches release.yml',()=>{
 const jobs=jobsOf(workflowText('release.yml'));
 const shared=jobs.get('test-go-linux'),steps=stepsOf(shared);
 assert.match(shared,/^    steps: &native-go-steps$/m);
 const windows=jobs.get('test-go-windows-x64');
 assert.match(windows,/^    strategy: &windows-go-strategy$/m);
 const matrixLanes=text=>{
  const m=text.match(/^ +lane: \[([^\]]+)\]/m);
  return m?m[1].split(',').map(s=>Number(s.trim())):null;
 };
 const sharedLanes=matrixLanes(windows);
 const sharedFailFast=field(windows.slice(0,windows.indexOf('\n    steps:')),'fail-fast');
 for(const [job,compile,target,runner,platform,os] of [
  ['test-go-linux','test-compile-linux','target-linux-x64','ubuntu-24.04','linux','Linux'],
  ['test-go-windows-x64','test-compile-windows-x64','target-win32-x64','windows-2025','win32','Windows'],
  ['test-go-windows-arm','test-compile-windows-arm','target-win32-arm64','windows-11-arm','win32','Windows'],
 ]){
  const text=jobs.get(job),head=text.slice(0,text.indexOf('\n    steps:'));
  // The long connector and e2e jobs of a platform enter GitHub's queue when its target is built. Its Go lanes come behind them.
  assert.equal(field(head,'needs'),`[${compile}, ${target}]`,job);
  assert.equal(field(head,'name'),undefined,job);
  assert.equal(field(head,'runs-on'),runner,job);
  assert.equal(field(head,'if'),undefined,job);
  assert.equal(field(head,'strategy')==='*windows-go-strategy'?sharedFailFast:field(head,'fail-fast'),'false',job);
  const lanes=matrixLanes(head)??(field(head,'strategy')==='*windows-go-strategy'?sharedLanes:null);
  assert.deepEqual(lanes,Array.from({length:nativeGoLanes(platform)},(_,i)=>i),job);
  if(job!=='test-go-linux')assert.equal(field(text,'steps'),'*native-go-steps',job);
  const ran=steps.filter(step=>condition(field(step,'if')??'true',{runner:{os},always:()=>true}))
   .map(step=>[field(step,'name'),field(step,'run')?.match(/^node scripts\/ci\/budget\.mjs 53000 node scripts\/ci\/suite\.mjs go \$\{\{ matrix\.lane \}\} (\d+)$/)?.[1],field(step,'timeout-minutes'),field(step,'continue-on-error')])
   .filter(([,group])=>group!==undefined);
  assert.deepEqual(ran.map(([,group])=>Number(group)),Array.from({length:nativeGoGroups(platform)},(_,i)=>i),job);
  for(const [name,group,timeout,cont] of ran){
   assert.equal(name,`Complete Go roots group ${Number(group)+1}`);
   assert.equal(timeout,'1');
   assert.equal(cont,undefined);
  }
 }
 // Verify accept always runs, waits for every non-accept job and expanded job count matches releaseJobCount().
 const accept=jobs.get('accept'),acceptHead=accept.slice(0,accept.indexOf('\n    steps:'));
 assert.equal(field(acceptHead,'if'),'always()');
 const acceptNeeds=field(acceptHead,'needs').replace(/^\[|\]$/g,'').split(',').map(s=>s.trim()).sort();
 assert.deepEqual(acceptNeeds,[...jobs.keys()].filter(name=>name!=='accept').sort());
 const expanded=[...jobs.entries()].reduce((sum,[name,text])=>{
  const head=text.slice(0,text.indexOf('\n    steps:'));
  const include=[...head.matchAll(/^ +- (?:\{|platform: )/gm)].length;
  if(include)return sum+include;
  const list=head.match(/^ +(?:lane|runner|part): \[([^\]]+)\]/m);
  if(list)return sum+list[1].split(',').length;
  if(field(head,'strategy')==='*windows-go-strategy')return sum+sharedLanes.length;
  return sum+1;
 },0);
 assert.equal(expanded,releaseJobCount());
});

test('audit rejects a missing Go lane or a missing or skipped Go group step',()=>{
 const goJob=(id,name,groups,skipped=[])=>({
  id,name,run_attempt:1,status:'completed',conclusion:'success',completed_at:at(120),
  steps:[
   {name:'Expand native Go test bundle',conclusion:'success',started_at:at(10),completed_at:at(12)},
   ...Array.from({length:groups},(_,i)=>({name:`Complete Go roots group ${i+1}`,conclusion:'success',started_at:at(20+i*10),completed_at:at(28+i*10)})),
   ...skipped.map(g=>({name:`Complete Go roots group ${g}`,conclusion:'skipped',started_at:at(20),completed_at:at(20)})),
  ],
 });
 const nodeJob=(id,name,groups,skipped=[])=>({
  id,name,run_attempt:1,status:'completed',conclusion:'success',completed_at:at(120),
  steps:[
   {name:'Install matching native artifact for disposable tests',conclusion:'success',started_at:at(10),completed_at:at(12)},
   ...groups.map((g,i)=>({name:`node complete group ${g+1} of ${nodeGroups}`,conclusion:'success',started_at:at(20+i*5),completed_at:at(24+i*5)})),
   ...skipped.map(g=>({name:`node complete group ${g+1} of ${nodeGroups}`,conclusion:'skipped',started_at:at(20),completed_at:at(20)})),
  ],
 });
 const all=[];
 let id=1;
 for(let i=0;i<nativeGoLanes('linux');i++)all.push(goJob(id++,`test-go-linux (${i})`,nativeGoGroups('linux'),[3,4,5]));
 for(const p of ['windows-x64','windows-arm'])for(let i=0;i<nativeGoLanes('win32');i++)all.push(goJob(id++,`test-go-${p} (${i})`,nativeGoGroups('win32')));
 for(const [name,groups] of Object.entries(nodeJobGroups))all.push(nodeJob(id++,name,groups));
 // All 45 Release jobs include the go-queued gate (whose display name avoids the test-go-* lane prefix).
 all.push({...job,id:id++,name:'go-queued'});
 while(all.length<releaseJobCount()-1)all.push({...job,id:id++,name:`other-${id}`});
 const full=[...all,{...job,id:id++,name:'accept',completed_at:at(130)}];
 assert.equal(full.length,releaseJobCount());
 assert.deepEqual(audit(run,full,{sha:'abc',expectedJobs:releaseJobCount()}).violations,[]);
 const badGate=full.map(j=>j.name==='go-queued'?{...j,name:'test-go-queued'}:j);
 assert.ok(audit(run,badGate,{sha:'abc',expectedJobs:releaseJobCount()}).violations.includes('unexpected Go lane test-go-queued'));
 // Dropping any single Go lane fails the audit, even if the number of jobs stays the same.
 for(const dropped of ['test-go-linux (4)','test-go-windows-x64 (3)','test-go-windows-arm (3)']){
  const short=full.filter(j=>j.name!==dropped);
  assert.ok(audit(run,short,{sha:'abc',expectedJobs:releaseJobCount()}).violations.some(v=>v.includes('missing/unexpected jobs')),dropped);
  const replaced=[...short,{...job,id:999,name:'extra-job'}];
  assert.ok(audit(run,replaced,{sha:'abc',expectedJobs:releaseJobCount()}).violations.includes(`missing Go lane ${dropped}`),dropped);
 }
 // Skipping or dropping a required Go group step fails the audit on both Linux and Windows.
 const linSkipped=full.map(j=>j.name==='test-go-linux (0)'?{...j,steps:j.steps.map(s=>s.name==='Complete Go roots group 2'?{...s,conclusion:'skipped'}:s)}:j);
 assert.ok(audit(run,linSkipped,{sha:'abc',expectedJobs:releaseJobCount()}).violations.some(v=>v.includes('test-go-linux (0)')&&v.includes('group 2')));
 const winOmitted=full.map(j=>j.name==='test-go-windows-x64 (0)'?{...j,steps:j.steps.filter(s=>s.name!=='Complete Go roots group 5')}:j);
 assert.ok(audit(run,winOmitted,{sha:'abc',expectedJobs:releaseJobCount()}).violations.some(v=>v.includes('test-go-windows-x64 (0)')&&v.includes('group 5')));
 // Legacy "of N" Go group step names are refused so stale 4-group layouts cannot slip through.
 const legacySteps=full.map(j=>j.name==='test-go-linux (0)'?{...j,steps:[
  {name:'Complete Go roots group 1 of 4',conclusion:'success',started_at:at(20),completed_at:at(28)},
  {name:'Complete Go roots group 2 of 4',conclusion:'success',started_at:at(30),completed_at:at(38)},
  {name:'Complete Go roots group 3 of 4',conclusion:'skipped',started_at:at(40),completed_at:at(40)},
  {name:'Complete Go roots group 4 of 4',conclusion:'skipped',started_at:at(40),completed_at:at(40)},
 ]}:j);
 assert.ok(audit(run,legacySteps,{sha:'abc',expectedJobs:releaseJobCount()}).violations.includes('test-go-linux (0): missing completed Go group 1'));
 assert.ok(audit(run,legacySteps,{sha:'abc',expectedJobs:releaseJobCount()}).violations.includes('test-go-linux (0): missing completed Go group 2'));
 // Preflight of a whole Release run accepts all 13 Go lanes and refuses a run with zero test-go-* jobs.
 const liveAccept={id:999,name:'accept',run_attempt:1,status:'in_progress',steps:[]};
 const preflightRun={...run,status:'in_progress',conclusion:null};
 const preflightOpts={sha:'abc',preflight:true,reserve:8,currentJob:999,expectedJobs:releaseJobCount()-1,now:at(150)};
 assert.deepEqual(audit(preflightRun,[...all,liveAccept],preflightOpts).violations,[]);
 const noGoCompleted=Array.from({length:releaseJobCount()},(_,i)=>({...job,id:i+1,name:i===releaseJobCount()-1?'accept':`other-${i}`}));
 assert.equal(audit(run,noGoCompleted,{sha:'abc',expectedJobs:releaseJobCount()}).violations.filter(v=>v.startsWith('missing Go lane ')).length,13);
 const noGoPreflight=[...Array.from({length:releaseJobCount()-1},(_,i)=>({...job,id:i+1,name:`renamed-${i}`})),liveAccept];
 assert.equal(audit(preflightRun,noGoPreflight,preflightOpts).violations.filter(v=>v.startsWith('missing Go lane ')).length,13);
 // An extra or duplicate Go lane that hides a dropped non-Go job fails closed.
 const extraLane=[...all.slice(0,-1),goJob(998,'test-go-windows-x64 (4)',nativeGoGroups('win32')),full.at(-1)];
 assert.equal(extraLane.length,releaseJobCount());
 assert.ok(audit(run,extraLane,{sha:'abc',expectedJobs:releaseJobCount()}).violations.includes('unexpected Go lane test-go-windows-x64 (4)'));
 const duplicateLane=[...all.slice(0,-1),goJob(998,'test-go-linux (0)',nativeGoGroups('linux')),full.at(-1)];
 assert.equal(duplicateLane.length,releaseJobCount());
 assert.ok(audit(run,duplicateLane,{sha:'abc',expectedJobs:releaseJobCount()}).violations.includes('duplicate Go lane test-go-linux (0)'));
 // Renaming all 13 Go lanes (even with skipped groups) or replacing them with unrelated jobs fails closed.
 const allRenamed=full.map(j=>j.name.startsWith('test-go-')?{...j,name:j.name.replace('test-go-','go-'),steps:[j.steps[0],{name:'Complete Go roots group 1',conclusion:'skipped',started_at:at(20),completed_at:at(20)}]}:j);
 assert.equal(audit(run,allRenamed,{sha:'abc',expectedJobs:releaseJobCount()}).violations.filter(v=>v.startsWith('missing Go lane ')).length,13);
 const allReplaced=Array.from({length:releaseJobCount()},(_,i)=>({...job,id:i+1,name:i===releaseJobCount()-1?'accept':`fake-${i}`}));
 assert.equal(audit(run,allReplaced,{sha:'abc',expectedJobs:releaseJobCount()}).violations.filter(v=>v.startsWith('missing Go lane ')).length,13);
 // Audits of a subset of jobs stay possible without requiring all 13 Go lanes.
 assert.deepEqual(audit(run,[goJob(1,'test-go-linux (0)',nativeGoGroups('linux'))],{sha:'abc',expectedJobs:1}).violations,[]);
});

test('audit rejects a missing Node job or a missing or skipped Node group step',()=>{
 const goJob=(id,name,groups)=>({
  id,name,run_attempt:1,status:'completed',conclusion:'success',completed_at:at(120),
  steps:Array.from({length:groups},(_,i)=>({name:`Complete Go roots group ${i+1}`,conclusion:'success',started_at:at(20+i*10),completed_at:at(28+i*10)})),
 });
 const nodeJob=(id,name,groups)=>({
  id,name,run_attempt:1,status:'completed',conclusion:'success',completed_at:at(120),
  steps:[
   {name:'setup',conclusion:'success',started_at:at(10),completed_at:at(12)},
   ...groups.map((g,i)=>({name:`node complete group ${g+1} of ${nodeGroups}`,conclusion:'success',started_at:at(20+i*5),completed_at:at(24+i*5)})),
  ],
 });
 const all=[];
 let id=1;
 for(let i=0;i<nativeGoLanes('linux');i++)all.push(goJob(id++,`test-go-linux (${i})`,nativeGoGroups('linux')));
 for(const p of ['windows-x64','windows-arm'])for(let i=0;i<nativeGoLanes('win32');i++)all.push(goJob(id++,`test-go-${p} (${i})`,nativeGoGroups('win32')));
 for(const [name,groups] of Object.entries(nodeJobGroups))all.push(nodeJob(id++,name,groups));
 while(all.length<releaseJobCount()-1)all.push({...job,id:id++,name:`other-${id}`});
 const full=[...all,{...job,id:id++,name:'accept',completed_at:at(130)}];
 assert.deepEqual(audit(run,full,{sha:'abc',expectedJobs:releaseJobCount()}).violations,[]);
 // Dropping any Node/E2E job fails closed even if an unrelated job preserves the total count.
 for(const dropped of Object.keys(nodeJobGroups)){
  const short=full.filter(j=>j.name!==dropped);
  assert.ok(audit(run,short,{sha:'abc',expectedJobs:releaseJobCount()}).violations.some(v=>v.includes('missing/unexpected jobs')),dropped);
  const replaced=[...short,{...job,id:999,name:'extra-job'}];
  assert.ok(audit(run,replaced,{sha:'abc',expectedJobs:releaseJobCount()}).violations.includes(`missing Node job ${dropped}`),dropped);
 }
 // Skipping or omitting any required Node group step fails closed.
 for(const [name,groups] of Object.entries(nodeJobGroups)){
  if(!groups.length)continue;
  const groupNum=groups[0]+1,stepName=`node complete group ${groupNum} of ${nodeGroups}`;
  const skipped=full.map(j=>j.name===name?{...j,steps:j.steps.map(s=>s.name===stepName?{...s,conclusion:'skipped'}:s)}:j);
  assert.ok(audit(run,skipped,{sha:'abc',expectedJobs:releaseJobCount()}).violations.includes(`${name}: missing completed Node group ${groupNum} of ${nodeGroups}`),`${name} skipped`);
  const omitted=full.map(j=>j.name===name?{...j,steps:j.steps.filter(s=>s.name!==stepName)}:j);
  assert.ok(audit(run,omitted,{sha:'abc',expectedJobs:releaseJobCount()}).violations.includes(`${name}: missing completed Node group ${groupNum} of ${nodeGroups}`),`${name} omitted`);
 }
 // Legacy group-total step names are refused.
 const firstJob=Object.keys(nodeJobGroups).find(name=>nodeJobGroups[name].length>0),wrongTotal=nodeGroups===6?5:6;
 const legacy=full.map(j=>j.name===firstJob?{...j,steps:nodeJobGroups[firstJob].map((g,i)=>({name:`node complete group ${g+1} of ${wrongTotal}`,conclusion:'success',started_at:at(20+i*5),completed_at:at(24+i*5)}))}:j);
 assert.ok(audit(run,legacy,{sha:'abc',expectedJobs:releaseJobCount()}).violations.includes(`${firstJob}: missing completed Node group ${nodeJobGroups[firstJob][0]+1} of ${nodeGroups}`));
 // An extra or duplicate Node/E2E job masking a dropped unrelated job fails closed.
 for(const unexpected of ['test-node-unknown (ubuntu-24.04)','test-node_unknown']){
  const extraNode=[...all.slice(0,-1),nodeJob(998,unexpected,[0]),full.at(-1)];
  assert.ok(audit(run,extraNode,{sha:'abc',expectedJobs:releaseJobCount()}).violations.includes(`unexpected Node job ${unexpected}`),unexpected);
 }
 const duplicateNode=[...all.slice(0,-1),nodeJob(998,firstJob,nodeJobGroups[firstJob]),full.at(-1)];
 assert.ok(audit(run,duplicateNode,{sha:'abc',expectedJobs:releaseJobCount()}).violations.includes(`duplicate Node job ${firstJob}`));
 // Preflight also enforces every required Node/E2E job.
 const liveAccept={id:999,name:'accept',run_attempt:1,status:'in_progress',steps:[]};
 const preflightRun={...run,status:'in_progress',conclusion:null};
 const preflightOpts={sha:'abc',preflight:true,reserve:8,currentJob:999,expectedJobs:releaseJobCount()-1,now:at(150)};
 assert.deepEqual(audit(preflightRun,[...all,liveAccept],preflightOpts).violations,[]);
 const missingPreflight=[...all.filter(j=>j.name!==firstJob),{...job,id:998,name:'unrelated'},liveAccept];
 assert.ok(audit(preflightRun,missingPreflight,preflightOpts).violations.includes(`missing Node job ${firstJob}`));
 // Subset audits still check the steps of any included Node job without requiring the other jobs.
 assert.deepEqual(audit(run,[nodeJob(1,firstJob,nodeJobGroups[firstJob])],{sha:'abc',expectedJobs:1}).violations,[]);
 assert.ok(audit(run,[nodeJob(1,firstJob,nodeJobGroups[firstJob].slice(1))],{sha:'abc',expectedJobs:1}).violations.includes(`${firstJob}: missing completed Node group ${nodeJobGroups[firstJob][0]+1} of ${nodeGroups}`));
});

test('each test of the packed release has a step of its own on every system',()=>{
 const jobs=jobsOf(workflowText('release.yml')),steps=stepsOf(jobs.get('test-artifact-windows'));
 assert.match(jobs.get('test-artifact-windows'),/^    steps: &package-steps$/m);
 assert.match(jobs.get('test-artifact-linux'),/^    steps: \*package-steps$/m);
 assert.ok(steps.some(step=>step.includes('actions/download-artifact@')&&field(step,'if')==="runner.os == 'Windows'"&&field(step,'name')==="native-win32-${{ runner.arch == 'ARM64' && 'arm64' || 'x64' }}"&&field(step,'path')==='dist'),'Windows package tests must download native artifact into dist so dist/targets resolves');
 // Each installs the package on the slow system disk of the Windows runners. Beside each other they took up to 53 s.
 const runs=steps.filter(step=>/scripts\/npm\/package\S*\.test\.mjs/.test(step));
 assert.deepEqual(runs.map(step=>field(step,'run')),['package','package-launcher'].map(name=>`node scripts/ci/budget.mjs 53000 node --test scripts/npm/${name}.test.mjs`));
 for(const step of runs){assert.equal(field(step,'timeout-minutes'),'1');assert.equal(field(step,'if'),undefined);}
});

test('each platform has a target job of its own, so that no test waits for the binaries of another platform',()=>{
 const jobs=jobsOf(workflowText('release.yml')),targets=[...jobs.keys()].filter(name=>name.startsWith('target'));
 assert.deepEqual(targets,nativeTargets.map(target=>`target-${target.platform}`));
 for(const {platform,goos,goarch} of nativeTargets){
  const text=jobs.get(`target-${platform}`),head=text.slice(0,text.indexOf('\n    steps:'));
  for(const [name,value] of [['runs-on','ubuntu-24.04'],['timeout-minutes','5'],['GOOS',goos],['GOARCH',goarch],['CI_TARGET_PLATFORM',platform],['CI_GO_CACHE_ROLE','target'],['needs',undefined],['if',undefined]])assert.equal(field(head,name),value,`${platform} ${name}`);
  assert.equal(field(text,'steps'),platform===nativeTargets[0].platform?'&target-steps':'*target-steps',platform);
 }
 const steps=stepsOf(jobs.get(targets[0]));
 assert.ok(steps.some(step=>field(step,'run')==='node scripts/ci/budget.mjs 53000 node scripts/npm/target.mjs ${{ env.CI_TARGET_PLATFORM }}'));
 assert.equal(field(steps.find(step=>step.includes('actions/upload-artifact@')),'name'),'native-${{ env.CI_TARGET_PLATFORM }}');
 const build=jobs.get('build');
 assert.deepEqual(field(build.slice(0,build.indexOf('\n    steps:')),'needs').replace(/^\[|\]$/g,'').split(', '),targets,'the package holds the binaries of every platform');
});

test('package tests and extra Windows jobs do not delay the Go test wave',()=>{
 const jobs=jobsOf(workflowText('release.yml'));
 const needs=name=>(field(jobs.get(name).slice(0,jobs.get(name).indexOf('\n    steps:')),'needs')??'').replace(/^\[|\]$/g,'').split(',').map(s=>s.trim()).filter(Boolean).sort();
 for(const name of ['test-artifact-linux','test-artifact-windows','test-node-windows-extra']){
  const text=jobs.get(name),head=text.slice(0,text.indexOf('\n    steps:'));
  assert.equal(field(head,'if'),undefined,name);
 }
 // Linux guards, web UI and Wave-1 connector jobs need no target binary and finish before the Go wave saturates.
 for(const name of ['test-node-linux','test-node-ui','test-node-linux-extra'])assert.deepEqual(needs(name),[],name);
 // The small gate job queues after all three Go producers so every Go lane enters GitHub's queue ahead of post-Go Windows jobs.
 {
  const gate=jobs.get('test-go-queued');
  assert.ok(gate,'test-go-queued gate job must exist');
  const head=gate.slice(0,gate.indexOf('\n    steps:')),gateSteps=stepsOf(gate);
  const displayName=field(head,'name');
  assert.ok(displayName&&!/^test-go-|^test-(?:node|e2e)/.test(displayName),`gate display name ${displayName} must avoid audit lane/Node prefixes`);
  assert.equal(field(head,'runs-on'),'ubuntu-24.04');
  assert.equal(field(head,'timeout-minutes'),'5');
  assert.equal(field(head,'if'),undefined);
  assert.deepEqual(needs('test-go-queued'),['test-compile-linux','test-compile-windows-arm','test-compile-windows-x64']);
  assert.equal(gateSteps.length,1,'gate job runs one small step with no checkout');
  assert.ok(!gateSteps[0].includes('actions/checkout@'));
  assert.equal(field(gateSteps[0],'timeout-minutes'),'1');
  assert.equal(field(gateSteps[0],'if'),undefined);
  assert.equal(field(gateSteps[0],'continue-on-error'),undefined);
  assert.ok(field(gateSteps[0],'run'),'gate step must run a command');
 }
 // Linux package tests wait for build and test-go-linux so they do not take runners from long Windows jobs.
 assert.deepEqual(needs('test-artifact-linux'),['build','test-go-linux']);
 // Windows package tests and extra connector jobs wait for the gate job (and build/target) instead of test-node-windows-x64.
 assert.deepEqual(needs('test-artifact-windows'),['build','test-go-queued']);
 assert.deepEqual(needs('test-node-windows-extra'),['build','test-go-queued']);
});

test('the Go cache workflow runs only for a push to master or by hand on master',()=>{
 const {text,jobs}=saver();
 const triggers=text.match(/^on:\n((?: .*\n)+)/m)?.[1];
 assert.equal(triggers,"  push:\n    branches: [master]\n    paths: ['**.go', go.mod, go.sum, .github/workflows/go-cache.yml]\n  workflow_dispatch:\n");
 // The filter must name what the key hashes and the file that holds its text, or a new key gets no entry.
 assert.deepEqual([...field(text,'key').matchAll(/hashFiles\((.+?)\)/g)].map(m=>m[1]),["'go.mod', 'go.sum'","'**/*.go'"]);
 // Other events get a read-only cache token from GitHub; this key would lift that.
 assert.doesNotMatch(text,/cache-mode/);
 assert.ok(jobs.size);
 for(const [name,job] of jobs){
  assert.equal(job.match(/^    if: (.+)$/m)?.[1],"github.ref == 'refs/heads/master'",`the guard of job ${name}`);
 }
 assert.equal(field(text,'group'),'go-cache-${{ github.ref }}');
 assert.equal(field(text,'cancel-in-progress'),'false');
});

test('the Go cache workflow has only the keys listed here',()=>{
 // An env variable, a container, a default shell or continue-on-error can change what is saved, so a new key needs a decision.
 const lines=saver().text.replace(/^( *)([\w-]+: \|)\n(?:\1 +.*\n)+/gm,'$1$2\n').split('\n').filter(line=>line&&!/^ +- \{role: /.test(line));
 assert.deepEqual(lines.map(line=>line.match(/^ *((?:- )?[\w-]+):(?: |$)/)?.[1]??line).join(' ').split(' - '),[
  'name on push branches paths workflow_dispatch permissions contents concurrency group cancel-in-progress env CGO_ENABLED GOMAXPROCS jobs save '
   +'name if runs-on timeout-minutes strategy fail-fast max-parallel matrix include env GOOS GOARCH CI_GO_PLATFORM CI_GO_CACHE_ROLE CI_GO_COMPILE_JOBS steps',
  'name if uses with ref persist-credentials sparse-checkout',
  'name if uses with ref persist-credentials sparse-checkout',
  'name id uses with path key lookup-only',
  'uses if with node-version',
  'name if run',
  'name if run',
  'name if run',
  'name if run',
  'name if uses with path key',
  'name if uses with path key lookup-only fail-on-cache-miss',
 ]);
});

test('a checkout with a limit of one minute gives up on a stalled download in time for its own retry',()=>{
 for(const name of ['release.yml','release-budget.yml']){
  const steps=workflowText(name).split(/^ {6}- /m).filter(step=>/^(?:name: .+\n {8})?uses: actions\/checkout@/.test(step));
  assert.ok(steps.length,name);
  for(const step of steps){
   assert.equal(field(step,'timeout-minutes'),'1');
   // The action waits up to 20s before it tries again.
   assert.equal(field(step,'GIT_HTTP_LOW_SPEED_LIMIT'),"'1000'");
   assert.equal(field(step,'GIT_HTTP_LOW_SPEED_TIME'),"'10'");
  }
 }
});

test('the Go cache workflow uses only the default branch source and holds no secret',()=>{
 const {text,steps}=saver();
 assert.deepEqual([...text.matchAll(/^ *permissions:.*\n((?: +.+\n)*)/gm)].map(m=>m[0]),['permissions:\n  contents: read\n']);
 assert.doesNotMatch(text,/secrets|github\.token|_TOKEN|head_sha|head_ref|pull_request/);
 // Nothing in this workflow may depend on the event or pass on the job's token.
 assert.deepEqual([...new Set([...text.matchAll(/\$\{\{\s*(.+?)\s*\}\}/g)].map(m=>m[1]))].sort(),[
  'env.CI_GO_CACHE_ROLE','env.GOARCH','env.GOOS','github.ref','github.sha',"hashFiles('**/*.go')","hashFiles('go.mod', 'go.sum')",
  'matrix.goarch','matrix.goos','matrix.platform','matrix.role','runner.arch','runner.os','runner.temp','steps.go-cache.outputs.cache-primary-key',
 ]);
 // An opening without its end on the same line would escape the list above.
 assert.equal(text.split('${{').length,text.split(/\$\{\{.+?\}\}/).length);
 const used=steps.map(step=>step.match(/^(?: {8})?uses: (.+)$/m)?.[1]).filter(Boolean);
 assert.deepEqual([...new Set(used)].sort(),['actions/cache/restore@v4','actions/cache/save@v4','actions/checkout@v5','actions/setup-node@v6']);
 const checkouts=steps.filter(step=>step.includes('uses: actions/checkout@'));
 assert.ok(checkouts.length);
 for(const step of checkouts){
  assert.equal(field(step,'ref'),'${{ github.sha }}');
  assert.equal(field(step,'persist-credentials'),'false');
  assert.equal(field(step,'repository'),undefined);
 }
 // Only this repository's CI scripts run, and no expression reaches a shell.
 const shell=steps.filter(step=>/^(?: {8})?run: /m.test(step)).flatMap(step=>step.slice(step.indexOf('run: ')+5).split('\n').map(line=>line.trim()).filter(line=>line&&line!=='|'));
 assert.ok(shell.length);
 for(const line of shell)assert.match(line,/^(?:printf 'GOCACHE=%s\/ci-go-cache\/build\\nGOMODCACHE=%s\/ci-go-cache\/modules\\n' "\$RUNNER_TEMP" "\$RUNNER_TEMP" >> "\$GITHUB_ENV"|(?:for \w+ in [\d ]+; do )?node scripts\/ci\/[\w-]+\.mjs [\w-]+(?: "\$\w+")*(?:; done)?)$/);
});

test('the saved Go caches are the ones the Release producers look for',()=>{
 const {text,jobs,steps}=saver(),release=workflowText('release.yml'),producers=jobsOf(release);
 const [tests,targets]=['tests','target'].map(role=>[...producers.values()].filter(job=>field(job,'CI_GO_CACHE_ROLE')===role));
 const expected=[
  ...tests.map(job=>['tests',field(job,'CI_GO_PLATFORM'),field(job,'GOOS'),field(job,'GOARCH')]),
  ...targets.map(job=>['target',field(job,'CI_TARGET_PLATFORM'),field(job,'GOOS'),field(job,'GOARCH')]),
 ].map(row=>row.join(' '));
 assert.equal(expected.length,7);
 const rows=[...text.matchAll(/- \{role: ([\w-]+), platform: ([\w-]+), goos: (\w+), goarch: (\w+)\}/g)].map(m=>m.slice(1).join(' '));
 assert.deepEqual(rows.toSorted(),expected.toSorted());
 assert.deepEqual(rows.map(row=>row.startsWith('tests ')),expected.map(row=>row.startsWith('tests ')),'the tests role goes first');
 assert.equal(jobs.size,1);
 assert.equal(field(text,'max-parallel'),'1');
 assert.equal(field(text,'fail-fast'),'false');
 for(const job of [...jobs.values(),...targets,...tests])assert.equal(field(job,'runs-on'),'ubuntu-24.04');
 for(const [name,value] of [['GOOS','goos'],['GOARCH','goarch'],['CI_GO_PLATFORM','platform'],['CI_GO_CACHE_ROLE','role']])assert.equal(field(text,name),`\${{ matrix.${value} }}`);
 assert.equal(field(text,'CGO_ENABLED'),field(release,'CGO_ENABLED'));
 assert.doesNotMatch(release,/actions\/cache(?!\/restore@)/i,'a save in the Release run can stall it');
 const testSteps=stepsOf(tests.find(job=>job.includes('steps: &compile-go-steps')));
 const restoring={tests:testSteps,target:stepsOf(targets.find(job=>job.includes('steps: &target-steps')))};
 const lookup=steps.find(step=>/^ *id: go-cache$/m.test(step)),stored=steps.filter(step=>step.includes('uses: actions/cache/'));
 for(const [role,wanted] of Object.entries(restoring)){
  const restore=wanted.find(step=>step.includes('uses: actions/cache/restore@'));
  const key=field(restore,'key'),beforeLastHash=text=>text.slice(0,text.lastIndexOf('${{ hashFiles(')),prefix=beforeLastHash(key),shorter=beforeLastHash(prefix);
  assert.equal(field(lookup,'key'),key,`${role} key`);
  // A pull request finds the entry of master by the first prefix.
  assert.deepEqual(block(restore,'restore-keys')?.trim().split(/\n */),[prefix,shorter],`${role} restore-keys`);
  for(const name of ['GOOS','GOARCH','CI_GO_CACHE_ROLE'])assert.ok(shorter.includes(`\${{ env.${name} }}`),`no prefix may match an entry of another ${name}`);
  for(const step of stored)assert.equal(block(step,'path'),block(restore,'path'),`${role} paths`);
  // The key hashes the checked-out Go files, so the lists must be the same.
  const checkout=steps.filter(step=>step.includes('uses: actions/checkout@')&&condition(field(step,'if'),{matrix:{role}}));
  assert.equal(checkout.length,1);
  assert.equal(block(checkout[0],'sparse-checkout'),block(wanted.find(step=>step.includes('uses: actions/checkout@')),'sparse-checkout'),`${role} checkout`);
  const paths=wanted.find(step=>step.includes('GOCACHE=')).match(/printf .+/)[0];
  assert.ok(steps.some(step=>step.includes(paths)),`${role} cache directories`);
 }
});

test('each Go cache is built from nothing, saved once, and holds no vecnet package for a release build',()=>{
 const {text,steps}=saver();
 const lookup=steps.findIndex(step=>/^ *id: go-cache$/m.test(step));
 for(const step of steps.filter(step=>step.includes('uses: actions/cache/restore@'))){
  assert.equal(field(step,'lookup-only'),'true','a restored cache would grow from one save to the next');
  assert.equal(block(step,'restore-keys'),undefined);
 }
 const when=(step,role,hit)=>condition(field(step,'if').replaceAll('steps.go-cache.outputs.cache-hit','hit'),{matrix:{role},hit});
 for(const step of steps.slice(lookup+1))for(const role of ['tests','target'])assert.equal(when(step,role,'true'),false,'an existing entry needs no work');
 const commands=role=>steps.slice(lookup+1).filter(step=>when(step,role,'')).flatMap(step=>[...step.matchAll(/for \w+ in ([\d ]+); do node scripts\/ci\/([\w-]+\.mjs [\w-]+)/g)].map(m=>`${m[2]} ${m[1]}`));
 assert.deepEqual(commands('tests'),['suite.mjs prepare-go 0 1 2 3','go-bundle.mjs compile 0 1 2 3 4 5']);
 assert.deepEqual(commands('target'),['suite.mjs prepare-go 0 1 2 3']);
 assert.deepEqual([...text.matchAll(/scripts\/ci\/([\w-]+\.mjs [\w-]+)/g)].map(m=>m[1]),['toolchain.mjs download','toolchain.mjs extract','suite.mjs prepare-go','go-bundle.mjs compile']);
 const save=steps.findIndex(step=>step.includes('uses: actions/cache/save@'));
 assert.equal(field(steps[save],'key'),'${{ steps.go-cache.outputs.cache-primary-key }}');
 // The save action only warns when it fails, so a lookup has to prove it.
 const proof=steps[save+1];
 assert.equal(field(proof,'key'),field(steps[save],'key'));
 assert.equal(field(proof,'fail-on-cache-miss'),'true');
});

test('a stalled Go cache download is given up in time to compile without it',()=>{
 const steps=[...jobsOf(workflowText('release.yml')).values()].flatMap(stepsOf).filter(step=>step.includes('uses: actions/cache/restore@'));
 assert.equal(steps.length,2);
 for(const step of steps){
  const seconds=60*Number(field(step,'SEGMENT_DOWNLOAD_TIMEOUT_MINS')?.replaceAll("'",''));
  // The limit is per 128 MiB, and the largest entry so far, 308 MB, has three parts.
  assert.ok(seconds>=10&&3*seconds<=50,`${seconds}s per part must leave time to unpack within the 60s step`);
  assert.equal(field(step,'timeout-minutes'),'1');
 }
});

test('every artifact download retries a silent transfer and refuses a wrong digest',()=>{
 const steps=[...jobsOf(workflowText('release.yml')).values()].flatMap(stepsOf).filter(step=>step.includes('actions/download-artifact@'));
 assert.equal(steps.length,8);
 for(const step of steps){
  // v5 reported a transfer that fell silent as a success, with part of the files, and only warned about a wrong digest.
  assert.match(step,/uses: actions\/download-artifact@9000827ccba6bdab643e8b6fd33ac0654aef8333 # v8\.0\.2$/m);
  assert.equal(field(step,'timeout-minutes'),'1');
  for(const name of ['digest-mismatch','skip-decompress','continue-on-error'])assert.equal(field(step,name),undefined,`${name} would weaken the check`);
 }
});

test('a Go cache that was unpacked only in part is removed before the first compile',t=>{
 const producers=[...jobsOf(workflowText('release.yml')).values()].map(stepsOf).filter(steps=>steps.some(step=>step.includes('uses: actions/cache/restore@')));
 assert.equal(producers.length,2);
 for(const steps of producers){
  const index=steps.findIndex(step=>step.includes('uses: actions/cache/restore@')),cleanup=steps[index+1];
  // The action exits 0 after a failed unpack; it names a matched key only after a complete one.
  assert.equal(field(steps[index],'id'),'go-cache');
  assert.equal(field(cleanup,'if'),"steps.go-cache.outputs.cache-matched-key == ''");
  assert.equal(field(cleanup,'timeout-minutes'),'1');
  const script=cleanup.match(/^ *run: \|\n((?: {10}.+\n)+)/m)?.[1];
  assert.ok(script);
  if(process.platform!=='linux')continue; // The producers run on Linux.
  const temporary=mkdtempSync(path.join(os.tmpdir(),'vecnet-partial-cache-')),cache=path.join(temporary,'ci-go-cache'),module=path.join(cache,'modules','example@v1.0.0');
  t.after(()=>{if(existsSync(module))chmodSync(module,0o755);rmSync(temporary,{recursive:true,force:true});});
  const remove=()=>spawnSync('bash',['-e','-c',script],{env:{...process.env,RUNNER_TEMP:temporary},encoding:'utf8',timeout:10000});
  const missed=remove();
  assert.equal(missed.status,0,`an ordinary miss leaves no directory: ${missed.stderr}`);
  mkdirSync(module,{recursive:true});
  writeFileSync(path.join(module,'go.mod'),'');
  chmodSync(module,0o555); // As Go leaves its module directories.
  const partial=remove();
  assert.equal(partial.status,0,partial.stderr);
  assert.equal(existsSync(cache),false);
 }
 // After a complete restore the step is skipped, which the audit must accept.
 assert.deepEqual(audit(run,[{...job,steps:[...job.steps,{name:'cleanup',conclusion:'skipped'}]}],{sha:'abc',now:at(101)}).violations,[]);
});
