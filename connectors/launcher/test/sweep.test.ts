import test from 'node:test';
import assert from 'node:assert/strict';
import { fakeClock, memoryLog } from '../../hub-client/testing/fixtures.ts';
import type { SendRequest } from '../../hub-client/src/wire.ts';
import { createFakeBackend } from './fake-backend.ts';
import { openLedger } from '../src/ledger.ts';
import { createJobReporter } from '../src/jobs.ts';
import { createOutbox } from '../src/outbox.ts';
import { parseConfig } from '../src/config.ts';
import { buildLaunchSpec } from '../src/prompt.ts';
import { startLaunch } from '../src/launch.ts';
import type { LaunchDeps } from '../src/launch.ts';
import type { SessionHooks } from '../src/backend.ts';

const hooks: SessionHooks = { onEvent() {}, async onPermissionRequest(r) { return {optionId:r.defaultOnExpiry,decidedBy:'expired'}; }, async onQuestion() { return {answers:{},answeredBy:'timeout'}; } };
function setup(t: { after(fn: () => void): void }) {
  const clock = fakeClock(100), ledger = openLedger(':memory:',clock), log = memoryLog();
  t.after(() => ledger.close());
  const backend = createFakeBackend({clock});
  const outbox = createOutbox({ledger,clock,log,hub:{async send() { throw new Error('unused'); },async receipt() {}}});
  const jobs = createJobReporter({ledger,outbox});
  const cfg = parseConfig({host:'test',hub:{url:'http://localhost',credential_file:'/fake'},state_dir:'/fake',backends:[],projects:{repo:{repo_root:'/repo',base_ref:'master'}}});
  const deps: LaunchDeps = {ledger,clock,log,jobs,cfg,host:'test',backends:new Map([['fake',backend]]),hooks:() => hooks,projects:() => ({alias:'repo',repoRoot:'/repo',baseRef:'master'})};
  const row = {jobId:'job_one',threadId:'thr_one',launchMessageId:'msg_one',requester:'peer_requester',policyKey:'prn_owner',backend:'fake',preset:'test',permissionMode:'ask' as const,project:'repo',title:'A job',instructions:'Fix the launch race.',input:{backend:'fake',project:'repo',preset:'test',permission_mode:'ask' as const},tag:'vl-job_one',state:'accepted' as const,sessionRef:null,sessionKind:null,turnCursor:null,branch:null,workspace:null,lastActivityAt:100,parkedAt:null,deadlineAt:1000000,createdAt:100};
  ledger.createJob(row); jobs.report(row.jobId,'accepted');
  const job = () => ledger.job(row.jobId)!;
  const reports = () => ledger.pendingOutbox(100,clock.now()).map(r => r.payload as SendRequest).filter(r => r.kind === 'job_status').map(r => r.job_status!);
  return {deps,ledger,clock,backend,job,reports};
}
import { sweep } from '../src/sweep.ts';

test('sweep settles an orphan only after 24 h grace; skips untagged refs and refs of ended ledger jobs', async t => {
  const {deps,clock,job,backend,ledger} = setup(t);
  await startLaunch(job(),deps); deps.jobs.report(job().jobId,'succeeded');
  const orphan = await backend.launch({...buildLaunchSpec(job(),deps.projects(job()),await backend.capabilities(),{}),jobId:'job_orphan',tag:'vl-job_orphan'},hooks);
  const untagged = {backend:'fake',host:'fake-host',id:'personal',extra:{tag:'pag-personal'}};
  const listOwned = backend.listOwned.bind(backend); backend.listOwned = async () => [...await listOwned(),untagged];
  const sweepDeps = {...deps,graceMs:86400000,retentionMs:604800000,firstSeen:ledger.kv('sweep')};
  const first = await sweep(sweepDeps); assert.deepEqual(first.settled,[]);
  assert.ok(first.skipped.some(s => s.ref?.id === 'personal' && s.reason === 'untagged'));
  clock.advance(86399999); assert.deepEqual((await sweep(sweepDeps)).settled,[]);
  clock.advance(1); const final = await sweep({...sweepDeps});
  assert.deepEqual(final.settled,[orphan.ref]); assert.equal(backend.sessions().find(s => s.spec.jobId === 'job_orphan')!.settles,1);
  assert.equal(backend.sessions().find(s => s.spec.jobId === 'job_one')!.settles,0);
});

test('sweep calls cleanupWorkspace only for launcher-dir backends and ended jobs older than retention', async t => {
  const {deps,clock,job,backend,ledger} = setup(t);
  await startLaunch(job(),deps); const ref = job().sessionRef!;
  const removed: string[] = []; backend.cleanupWorkspace = async r => { removed.push(r.id); return {removed:true}; };
  const sweepDeps = {...deps,graceMs:86400000,retentionMs:604800000,firstSeen:ledger.kv('sweep')};
  deps.jobs.report(job().jobId,'succeeded'); clock.advance(604800001);
  assert.deepEqual((await sweep(sweepDeps)).workspacesRemoved,[]); assert.deepEqual(removed,[]);
  const caps = await backend.capabilities(); backend.capabilities = async () => ({...caps,workspace:'launcher-dir'});
  ledger.createJob({...job(),jobId:'job_recent',threadId:'thr_recent',state:'ended',sessionRef:{...ref,id:'recent'}});
  ledger.updateJob('job_recent',{endedAt:clock.now()-1000});
  ledger.createJob({...job(),jobId:'job_open',threadId:'thr_open',state:'running',sessionRef:{...ref,id:'open'}});
  assert.deepEqual((await sweep(sweepDeps)).workspacesRemoved,['/repo']); assert.deepEqual(removed,['job_one']);
  backend.cleanupWorkspace = async () => ({removed:false,reason:'dirty'});
  assert.ok((await sweep(sweepDeps)).skipped.some(s => s.path === '/repo' && s.reason === 'dirty'));
});

test('a launch that failed before any session existed still has its worktree reclaimed by tag after retention, once', async t => {
  const {deps,clock,job,backend,ledger} = setup(t);
  const caps = await backend.capabilities(); backend.capabilities = async () => ({...caps,workspace:'launcher-dir'});
  const seen: Array<Record<string, unknown> | undefined> = [];
  backend.cleanupWorkspace = async r => { seen.push(r.extra); return {removed:true}; };
  ledger.createJob({...job(),jobId:'job_failed',threadId:'thr_failed',tag:'vl-job_failed',state:'ended',sessionRef:null,workspace:null});
  ledger.updateJob('job_failed',{endedAt:clock.now()});
  const sweepDeps = {...deps,graceMs:86400000,retentionMs:604800000,firstSeen:ledger.kv('sweep')};
  assert.deepEqual((await sweep(sweepDeps)).workspacesRemoved,[]);
  clock.advance(604800001);
  assert.deepEqual((await sweep(sweepDeps)).workspacesRemoved,['vl-job_failed']);
  assert.deepEqual(seen,[{tag:'vl-job_failed'}]);
  await sweep(sweepDeps);
  assert.equal(seen.length,1,'a reclaimed tag-only workspace is not retried');
});

test('workspaces are reclaimed although the backend cannot list its sessions, and a kept temporary one is logged once', async t => {
  const {deps,clock,job,backend,ledger} = setup(t), log = deps.log as ReturnType<typeof memoryLog>;
  const caps = await backend.capabilities(); backend.capabilities = async () => ({...caps,workspace:'launcher-dir'});
  await startLaunch(job(),deps); deps.jobs.report(job().jobId,'succeeded'); clock.advance(604800001);
  backend.listOwned = async () => { throw new Error('acp_ownership_unknown'); };
  const sweepDeps = {...deps,graceMs:86400000,retentionMs:604800000,firstSeen:ledger.kv('sweep')};
  const before = log.entries.length;
  for (const [reason,lines] of [['dirty_workspace',0],['temp_workspace_not_empty',1],['temp_workspace_not_empty',1]] as const) {
    backend.cleanupWorkspace = async () => ({removed:false,reason});
    assert.deepEqual((await sweep(sweepDeps)).skipped.map(s => s.reason),['unreachable',reason]);
    assert.equal(log.entries.length-before,lines);
  }
  assert.ok(JSON.stringify(log.entries.at(-1)).includes('/repo'));
  backend.cleanupWorkspace = async () => ({removed:true});
  const report = await sweep(sweepDeps); assert.deepEqual(report.workspacesRemoved,['/repo']); assert.deepEqual(report.settled,[]);
});

test('the log says why a workspace stays once for each reason that a person can act on', async t => {
  const {deps,clock,job,backend,ledger} = setup(t), log = deps.log as ReturnType<typeof memoryLog>;
  const caps = await backend.capabilities(); backend.capabilities = async () => ({...caps,workspace:'launcher-dir'});
  await startLaunch(job(),deps); deps.jobs.report(job().jobId,'succeeded'); clock.advance(604800001);
  const sweepDeps = {...deps,graceMs:86400000,retentionMs:604800000,firstSeen:ledger.kv('sweep')}, before = log.entries.length;
  const said = () => log.entries.slice(before).map(e => e.msg);
  const reasons = ['mounted_directory','nested_repository','submodule_not_empty','files_hidden_from_status','temp_workspace_not_empty','workspace_unverifiable','workspace_mismatch','branch_mismatch','session_kept','removal_failed'];
  for (const [i,reason] of reasons.entries()) {
    backend.cleanupWorkspace = async () => ({removed:false,reason});
    await sweep(sweepDeps); await sweep(sweepDeps);
    assert.equal(said().length,i+1,reason);
  }
  assert.equal(new Set(said()).size,reasons.length);
  // A list in the line would pass for all there is to look for.
  assert.match(said()[reasons.indexOf('temp_workspace_not_empty')],/as the launcher guide says/);
  // Codex and Paseo say this also after a removal that stopped part way, which no repair undoes.
  assert.match(said()[reasons.indexOf('workspace_unverifiable')],/could not be removed, remove it by hand as the launcher guide says/);
  // Work that "git status" shows, a bridge that does not answer and a session that is not settled yet need no line, and do not make the sweep forget what it said.
  for (const reason of ['dirty_workspace','unreachable','session_not_settled','removal_failed']) { backend.cleanupWorkspace = async () => ({removed:false,reason}); await sweep(sweepDeps); }
  assert.equal(said().length,reasons.length);
  assert.ok(log.entries.slice(before).every(e => e.meta?.path === '/repo' && e.meta?.jobId === 'job_one'));
});

test('the log names a workspace that a person must remove once, by its real path or only by the job', async t => {
  const {deps,clock,job,backend,ledger} = setup(t), log = deps.log as ReturnType<typeof memoryLog>;
  const caps = await backend.capabilities(); backend.capabilities = async () => ({...caps,workspace:'launcher-dir'});
  // Launches that failed: the ledger knows no path, only the tag.
  for (const jobId of ['job_unknown','job_left']) {
    ledger.createJob({...job(),jobId,threadId:`thr_${jobId}`,tag:`vl-${jobId}`,state:'ended',sessionRef:null,workspace:null}); ledger.updateJob(jobId,{endedAt:clock.now()});
  }
  clock.advance(604800001);
  backend.cleanupWorkspace = async r => r.extra?.tag === 'vl-job_left' ? {removed:false,reason:'removal_failed',path:'/jobs/job_left'} : {removed:false,reason:'temp_workspace_not_empty'};
  const sweepDeps = {...deps,graceMs:86400000,retentionMs:604800000,firstSeen:ledger.kv('sweep')}, before = log.entries.length;
  await sweep(sweepDeps); await sweep(sweepDeps);
  assert.deepEqual(log.entries.slice(before).map(e => e.meta).sort((a,b) => String(a?.jobId).localeCompare(String(b?.jobId))),[{jobId:'job_left',path:'/jobs/job_left'},{jobId:'job_unknown'}]);
  assert.notEqual(log.entries.at(-1)!.msg,log.entries.at(-2)!.msg);
});
