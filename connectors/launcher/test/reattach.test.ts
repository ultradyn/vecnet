import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fakeClock, memoryLog } from '../../hub-client/testing/fixtures.ts';
import type { SendRequest } from '../../hub-client/src/wire.ts';
import { createFakeBackend } from './fake-backend.ts';
import { openLedger } from '../src/ledger.ts';
import { createJobReporter } from '../src/jobs.ts';
import { createOutbox } from '../src/outbox.ts';
import { parseConfig } from '../src/config.ts';
import { clearPending,markPending,settleUnattached,startLaunch } from '../src/launch.ts';
import type { LaunchDeps } from '../src/launch.ts';
import { OWNED_LAUNCH_REFUSAL,SessionKept } from '../src/backend.ts';
import type { SessionHandle,SessionHooks } from '../src/backend.ts';

const hooks: SessionHooks = { onEvent() {}, async onPermissionRequest(r) { return {optionId:r.defaultOnExpiry,decidedBy:'expired'}; }, async onQuestion() { return {answers:{},answeredBy:'timeout'}; } };
function deferred() {
  let resolve!: () => void;
  const promise = new Promise<void>(done => { resolve = done; });
  return {promise,resolve};
}
function setup(t: { after(fn: () => void): void }, persistent = false) {
  const dir = persistent ? mkdtempSync(join(tmpdir(),'launcher-reattach-')) : undefined;
  const path = dir ? join(dir,'ledger.sqlite') : ':memory:';
  const clock = fakeClock(100), log = memoryLog();
  let ledger = openLedger(path,clock);
  t.after(() => { ledger.close(); if (dir) rmSync(dir,{recursive:true,force:true}); });
  const backend = createFakeBackend({clock});
  const outbox = createOutbox({ledger,clock,log,hub:{async send() { throw new Error('unused'); },async receipt() {}}});
  const jobs = createJobReporter({ledger,outbox});
  const cfg = parseConfig({host:'test',hub:{url:'http://localhost',credential_file:'/fake'},state_dir:'/fake',backends:[],projects:{repo:{repo_root:'/repo',base_ref:'master'}}});
  const deps: LaunchDeps = {ledger,clock,log,jobs,cfg,host:'test',backends:new Map([['fake',backend]]),hooks:() => hooks,projects:() => ({alias:'repo',repoRoot:'/repo',baseRef:'master'})};
  const row = {jobId:'job_one',threadId:'thr_one',launchMessageId:'msg_one',requester:'peer_requester',policyKey:'prn_owner',backend:'fake',preset:'test',permissionMode:'ask' as const,project:'repo',title:'A job',instructions:'Fix the launch race.',input:{backend:'fake',project:'repo',preset:'test',permission_mode:'ask' as const},tag:'vl-job_one',state:'accepted' as const,sessionRef:null,sessionKind:null,turnCursor:null,branch:null,workspace:null,lastActivityAt:100,parkedAt:null,deadlineAt:1000000,createdAt:100};
  ledger.createJob(row); jobs.report(row.jobId,'accepted');
  const job = () => ledger.job(row.jobId)!;
  const reports = () => ledger.pendingOutbox(100,clock.now()).map(r => r.payload as SendRequest).filter(r => r.kind === 'job_status').map(r => r.job_status!);
  const restart = () => {
    assert.ok(persistent);
    ledger.close(); ledger = openLedger(path,clock); deps.ledger = ledger;
    deps.jobs = createJobReporter({ledger,outbox:createOutbox({ledger,clock,log,hub:{async send() { throw new Error('unused'); },async receipt() {}}})});
    return {...deps};
  };
  return {deps,ledger,clock,backend,job,reports,restart};
}
async function drain<T>(promise: Promise<T>, clock: ReturnType<typeof fakeClock>): Promise<T> {
  let done = false; void promise.then(() => { done = true; },() => { done = true; });
  for (let i = 0; i < 100 && !done; i++) { await Promise.resolve(); clock.advance(30000); }
  return promise;
}

import { reattachAll, retryPending } from '../src/reattach.ts';

for (const retry of [false,true]) {
  for (const terminal of ['cancelled','failed'] as const) {
    test(`a deferred ${retry ? 'pending retry' : 'reattach'} after ${terminal} keeps capacity released and returns no handle`, async t => {
      const {deps,ledger,clock,job,backend,reports} = setup(t);
      await startLaunch(job(),deps);
      if (retry) {
        backend.failReattach(1); await reattachAll(deps); clock.advance(30000);
      }
      const entered = deferred(), release = deferred();
      const reattach = backend.reattach.bind(backend);
      backend.reattach = async (...args) => {
        const result = await reattach(...args);
        entered.resolve(); await release.promise;
        return result;
      };
      const pending = retry ? retryPending(deps) : reattachAll(deps);
      await entered.promise;
      deps.jobs.report(job().jobId,terminal);
      const endedAt = job().endedAt;
      assert.equal(ledger.counts().open,0);
      release.resolve();
      const [result] = await pending;
      assert.equal(job().state,'ended'); assert.equal(job().terminal,terminal);
      assert.equal(job().endedAt,endedAt); assert.equal(ledger.counts().open,0);
      assert.equal(result.outcome,'lost'); assert.ok(!('handle' in result));
      assert.equal(backend.sessions()[0].settles,1); assert.equal(backend.sessions()[0].state.kind,'ended');
      assert.equal(job().reattachPending,false);
      assert.deepEqual(reports().map(r => [r.state,r.sequence]),[['accepted',1],['running',2],[terminal,3]]);
    });
  }
}

test('a late handle whose settle fails is retried durably without reopening the ended job or posting unreachable notes', async t => {
  const {deps,ledger,clock,job,backend,reports,restart} = setup(t,true);
  const launch = backend.launch.bind(backend);
  backend.launch = async (...args) => {
    const handle = await launch(...args);
    handle.settle = async () => { throw new Error('offline'); };
    return handle;
  };
  deps.beforeRecordRef = () => { deps.jobs.report(job().jobId,'cancelled'); };
  assert.equal((await startLaunch(job(),deps)).ok,false);
  assert.equal(job().state,'ended'); assert.equal(job().terminal,'cancelled');
  assert.equal(job().reattachPending,true); assert.equal(ledger.counts().open,0);
  assert.deepEqual(await retryPending({...deps}),[]);
  clock.advance(300000);
  const [result] = await retryPending(restart());
  assert.equal(result.outcome,'lost'); assert.ok(!('handle' in result));
  assert.equal(job().state,'ended'); assert.equal(job().terminal,'cancelled');
  assert.equal(job().reattachPending,false); assert.equal(deps.ledger.counts().open,0);
  assert.equal(backend.sessions()[0].settles,1); assert.equal(backend.sessions()[0].state.kind,'ended');
  assert.deepEqual(reports().map(r => [r.state,r.sequence]),[['accepted',1],['cancelled',2]]);
  assert.ok(!deps.ledger.pendingOutbox(100,clock.now()).some(r => (r.payload as SendRequest).kind === 'message'));
});

for (const sent of [false,true]) {
  test(`restart reattaches a settling job without duplicating its ${sent ? 'sent' : 'queued'} running status`, async t => {
    const {deps,ledger,clock,job,reports,restart} = setup(t,true);
    await startLaunch(job(),deps);
    const sequence = job().statusSeq;
    if (sent) for (const row of ledger.pendingOutbox(100,clock.now())) ledger.markOutbox(row.id,'sent');
    ledger.updateJob(job().jobId,{state:'settling'});
    const before = reports();
    const restarted = restart();
    const [result] = await reattachAll(restarted);
    assert.equal(result.outcome,'live'); assert.ok('handle' in result);
    assert.equal(job().state,'settling'); assert.equal(job().terminal,null);
    assert.equal(job().statusSeq,sequence); assert.deepEqual(reports(),before);
    assert.equal(restarted.ledger.counts().open,1);
  });
}

test('kill between launch and record (beforeRecordRef throws) → reattachAll adopts via findByTag; exactly one fake session exists', async t => {
  const {deps,job,backend,reports} = setup(t);
  deps.beforeRecordRef = () => { throw new Error('simulated kill'); };
  await assert.rejects(startLaunch(job(),deps),/simulated kill/);
  assert.equal(job().state,'launching'); assert.equal(job().sessionRef,null);
  deps.beforeRecordRef = undefined;
  const [result] = await reattachAll(deps);
  assert.equal(result.outcome,'adopted'); assert.equal(job().state,'running');
  assert.equal(backend.sessions().length,1); assert.equal(job().sessionRef?.id,'job_one');
  assert.deepEqual(reports().map(r => [r.state,r.sequence]),[['accepted',1],['running',2]]);
});

test('a crash while accepted → reattachAll starts the launch; exactly one session', async t => {
  const {deps,job,backend} = setup(t);
  const [result] = await reattachAll(deps);
  assert.equal(result.outcome,'launch_started');
  assert.ok(result.outcome === 'launch_started' && result.result.ok);
  assert.equal(job().state,'running'); assert.equal(backend.sessions().length,1);
  await reattachAll(deps); assert.equal(backend.sessions().length,1);
});

test('tag not found after the crash (hideTagOnce) → failed outcome_unknown; launch() never called again', async t => {
  const {deps,job,backend,reports} = setup(t);
  deps.beforeRecordRef = () => { throw new Error('kill'); };
  await assert.rejects(startLaunch(job(),deps));
  backend.hideTagOnce(job().tag);
  backend.launch = async () => { assert.fail('must never relaunch'); };
  const [result] = await reattachAll(deps);
  assert.equal(result.outcome,'lost'); assert.equal(job().terminal,'failed');
  assert.deepEqual(reports().at(-1)!.output,{error:'outcome_unknown'});
  assert.equal(backend.sessions().length,1);
});

test('reattach throws twice then returns live → job stays running (reattachPending, no outcome_unknown), then resumes turns from the stored cursor', async t => {
  const {deps,ledger,clock,job,backend,reports} = setup(t);
  await startLaunch(job(),deps); ledger.updateJob(job().jobId,{turnCursor:'1'});
  backend.finishTurn(job().jobId,'after cursor'); backend.failReattach(2);
  assert.equal((await reattachAll(deps))[0].outcome,'unreachable');
  assert.equal(job().reattachPending,true); assert.equal(job().state,'running'); assert.equal(job().terminal,null);
  assert.equal(ledger.counts().open,1); assert.deepEqual(await retryPending(deps),[]);
  clock.advance(30000); assert.equal((await retryPending(deps))[0].outcome,'unreachable');
  assert.ok(!reports().some(r => r.state === 'failed'));
  clock.advance(30000); const [result] = await retryPending(deps);
  assert.equal(result.outcome,'live'); assert.equal(job().reattachPending,false);
  assert.ok('handle' in result);
  const signal = new AbortController(); const iter = result.handle.turns(undefined,signal.signal)[Symbol.asyncIterator]();
  const next = await iter.next(); assert.equal(next.value?.cursor.value,'2'); assert.equal(next.value?.event.type,'turn_finished');
  signal.abort(); await iter.return?.();
});

test('reattach live resumes turns from the stored cursor; parked keeps running; none → outcome_unknown', async t => {
  const {deps,ledger,job,backend,reports} = setup(t);
  await startLaunch(job(),deps); ledger.updateJob(job().jobId,{turnCursor:'1'}); backend.finishTurn(job().jobId,'new result');
  const [live] = await reattachAll(deps); assert.equal(live.outcome,'live'); assert.ok('handle' in live);
  const signal = new AbortController(); const iter = live.handle.turns(undefined,signal.signal)[Symbol.asyncIterator]();
  assert.equal((await iter.next()).value?.cursor.value,'2'); signal.abort(); await iter.return?.();
  await live.handle.park!();
  assert.equal((await reattachAll(deps))[0].outcome,'parked'); assert.equal(job().state,'running'); assert.equal(job().sessionKind,'parked');
  backend.lose(job().jobId); assert.equal((await reattachAll(deps))[0].outcome,'lost');
  assert.deepEqual(reports().at(-1)!.output,{error:'outcome_unknown'});
});

test('pending reattach survives restart, notes once after 5 minutes, backs off after an hour, and never declares transport errors lost', async t => {
  const s = setup(t,true), {clock,backend,job,reports} = s;
  let deps = s.deps;
  await startLaunch(job(),deps); backend.failReattach(100);
  await reattachAll(deps);
  const pending = () => JSON.parse(deps.ledger.kv('reattach').get('job_one')!) as {since:number; nextAt:number; noted:boolean};
  const notes = () => deps.ledger.pendingOutbox(100,clock.now()).map(r => r.payload as SendRequest).filter(p => p.kind === 'message');
  const first = pending();
  // A restart keeps the original retry epoch and due time.
  deps = s.restart();
  assert.deepEqual(pending(),first); assert.equal(job().reattachPending,true);
  clock.advance(300000); await retryPending(deps);
  assert.equal(notes().length,1); assert.equal(notes()[0].content.text,'backend unreachable; the session will be reattached when it returns');
  assert.equal(notes()[0].in_reply_to,'msg_one'); assert.deepEqual(notes()[0].recipients,['peer_requester']);
  // A second restart keeps the once-only note and the epoch.
  deps = s.restart();
  assert.equal(pending().since,first.since); assert.equal(pending().noted,true); assert.equal(notes().length,1);
  clock.advance(3300000); await retryPending(deps);
  clock.advance(30000); assert.deepEqual(await retryPending(deps),[]);
  clock.advance(570000); assert.equal((await retryPending(deps))[0].outcome,'unreachable');
  assert.equal(notes().length,1); assert.equal(job().state,'running'); assert.equal(job().terminal,null);
  assert.ok(!reports().some(r => r.state === 'failed'));
});

test('failed launch with unreachable lookup remains fenced; retry finds and settles it instead of adopting or relaunching', async t => {
  const {deps,clock,job,backend,reports} = setup(t);
  backend.throwAfterLaunch(new Error('response lost')); backend.failReattach(5);
  assert.deepEqual(await drain(startLaunch(job(),deps),clock),{ok:false,error:'backend_error'});
  assert.equal(job().state,'launching'); assert.equal(job().reattachPending,true); assert.equal(job().terminal,null);
  clock.advance(30000); const result = await retryPending({...deps});
  assert.equal(result[0].outcome,'lost'); assert.equal(backend.sessions().length,1); assert.equal(backend.sessions()[0].settles,1);
  assert.deepEqual(reports().at(-1)!.output,{error:'backend_error',reason:'response lost',settled_orphan:true});
});

test('an orphan whose settle fails stays pending and is settled on retry; missing backend is outcome_unknown/backend_missing', async t => {
  const {deps,clock,job,backend,reports} = setup(t);
  backend.throwAfterLaunch(new Error('response lost'));
  const reattach = backend.reattach.bind(backend); let fail = true;
  backend.reattach = async (...args) => { const r = await reattach(...args); if (r.found !== 'none' && fail) { r.handle.settle = async () => { throw new Error('offline'); }; fail=false; } return r; };
  await startLaunch(job(),deps); assert.equal(job().reattachPending,true); assert.equal(job().terminal,null);
  clock.advance(30000); await retryPending(deps); assert.equal(backend.sessions()[0].settles,1); assert.equal(job().terminal,'failed');
  assert.equal((reports().at(-1)!.output as Record<string,unknown>).settled_orphan,true);
  const other = {...job(),jobId:'job_missing',threadId:'thr_missing',state:'running' as const,terminal:null,backend:'missing',sessionRef:null};
  deps.ledger.createJob(other); deps.jobs.report(other.jobId,'accepted');
  assert.equal((await reattachAll(deps))[0].outcome,'lost');
  assert.deepEqual(reports().at(-1)!.output,{error:'outcome_unknown',reason:'backend_missing'});
});

test('a session lost across a restart fails its pending inputs with session_ended in the same commit as the report', async t => {
  const {deps,ledger,clock,job,backend,reports} = setup(t);
  await startLaunch(job(),deps);
  for (const [id,state] of [['dly_buffered','buffered'],['dly_sending','sending'],['dly_sent','sent'],['dly_done','consumed']] as const) {
    ledger.addInput({deliveryId:id,jobId:job().jobId,messageId:`msg_${id}`,sender:'peer_requester',text:id,priority:'wake',createdAt:100});
    if (state !== 'buffered') ledger.markInputs([id],{state});
  }
  backend.lose(job().jobId);
  assert.equal((await reattachAll(deps))[0].outcome,'lost');
  assert.deepEqual(reports().at(-1)!.output,{error:'outcome_unknown'});
  const receipts = ledger.pendingOutbox(100,clock.now()).filter(r => r.kind === 'receipt').map(r => r.payload);
  assert.deepEqual(receipts,['dly_buffered','dly_sending','dly_sent'].map(id => ({delivery_id:id,state:'failed',note:'session_ended'})));
  assert.deepEqual(ledger.inputs(job().jobId,['buffered','sending','sent']),[]);
  assert.equal(ledger.inputs(job().jobId,['consumed']).length,1);
});

// Until a check of the backend has ended after a start, only a session that it finds counts.
const held: Array<[string, (s: ReturnType<typeof setup>) => Promise<unknown>, Record<string, unknown>]> = [
  ['accepted', async () => {}, {}],
  ['launching without a ref, and its tag is not found', async ({deps,job,backend}) => {
    deps.beforeRecordRef = () => { throw new Error('kill'); };
    await assert.rejects(startLaunch(job(),deps)); backend.lose(job().jobId);
  }, {error:'outcome_unknown'}],
  ['running, and its session is not found', async ({deps,job,backend}) => { await startLaunch(job(),deps); backend.lose(job().jobId); }, {error:'outcome_unknown'}],
  ['launching with a saved launch failure', async ({deps,clock,job,backend}) => {
    backend.throwAfterLaunch(new Error('response lost')); backend.failReattach(5); await drain(startLaunch(job(),deps),clock);
  }, {error:'backend_error',reason:'response lost',settled_orphan:true}],
];
for (const [name,before,output] of held) test(`before the first check of its backend has ended, nothing final happens to a job that is ${name}`, async t => {
  const s = setup(t), {deps,clock,job,backend,reports} = s;
  await before(s);
  let checked = false, launches = 0;
  const launch = backend.launch.bind(backend); backend.launch = (...args) => { launches++; return launch(...args); };
  deps.unanswered = id => id === 'fake' && !checked;
  const state = job().state, sessions = backend.sessions().length, told = reports();
  assert.deepEqual((await reattachAll(deps)).map(r => r.outcome),['unreachable']);
  clock.advance(30000); assert.deepEqual((await retryPending(deps)).map(r => r.outcome),['unreachable']);
  assert.equal(job().state,state); assert.equal(job().terminal,null); assert.equal(job().reattachPending,true);
  assert.equal(launches,0); assert.deepEqual(reports(),told); assert.ok(backend.sessions().every(x => x.settles === 0));
  checked = true; clock.advance(30000); const [result] = await retryPending(deps);
  if (name === 'launching without a ref, and its tag is not found') {
    // Ends immediately with outcome_unknown, but keeps the pending mark for late sessions until the launch miss window elapses.
    assert.equal(job().reattachPending,true);
    clock.advance(300000); await retryPending(deps);
  }
  assert.equal(job().reattachPending,false);
  if (state === 'accepted') { assert.equal(result.outcome,'launch_started'); assert.equal(job().state,'running'); assert.equal(launches,1); }
  else { assert.equal(result.outcome,'lost'); assert.deepEqual(reports().at(-1)!.output,output); assert.equal(launches,0); assert.equal(backend.sessions().length,sessions); }
});

test('a refusal by Codex of a launch that got no input ends its job only after the first check of the backend', async t => {
  const {deps,clock,job,backend,reports} = setup(t);
  deps.beforeRecordRef = () => { throw new Error('kill'); }; await assert.rejects(startLaunch(job(),deps));
  const ref = {...backend.sessions()[0].ref,backend:'codex-app-server'}, codex = createFakeBackend({id:'codex-app-server',clock}), settled: string[] = [];
  deps.ledger.updateJob(job().jobId,{backend:'codex-app-server',sessionRef:ref}); deps.backends.set('codex-app-server',codex);
  codex.reattach = async () => { throw Object.assign(new Error('refused'),{[OWNED_LAUNCH_REFUSAL]:{ref,reason:'no_rollout'}}); };
  codex.settleOwned = async r => { settled.push(r.id); };
  let checked = false; deps.unanswered = () => !checked;
  assert.equal((await reattachAll(deps))[0].outcome,'unreachable'); assert.equal(job().terminal,null); assert.deepEqual(settled,[]);
  checked = true; clock.advance(30000);
  assert.equal((await retryPending(deps))[0].outcome,'lost'); assert.deepEqual(settled,[ref.id]);
  assert.equal((reports().at(-1)!.output as Record<string,unknown>).error,'backend_error');
});

test('a session that its backend will not give back is told from one that cannot be reached, and nobody asks for it once its job has ended', async t => {
  const {deps,clock,job,backend} = setup(t); await startLaunch(job(),deps); let error: Error = new SessionKept('archived'), checked = false, asked = 0;
  backend.reattach = async () => { asked++; throw error; }; deps.unanswered = () => !checked; const next = async () => { clock.advance(30000); const [r] = await retryPending(deps); assert.equal(r.outcome,'unreachable'); return 'kept' in r && r.kept; };
  assert.equal((await reattachAll(deps))[0].outcome,'unreachable'); assert.equal(await next(),false,'before the first check'); checked = true;
  assert.equal(await next(),true); error = new Error('archived'); assert.equal(await next(),false); assert.equal(job().terminal,null); error = new SessionKept('archived');
  deps.jobs.report(job().jobId,'cancelled'); clock.advance(30000); assert.equal((await retryPending(deps))[0].outcome,'lost'); assert.equal(job().reattachPending,false);
  const before = asked; clock.advance(3600000); assert.deepEqual(await retryPending(deps),[]); assert.equal(asked,before);
  // The same answer to the settle of a session that came back late.
  await settleUnattached(job().jobId,{...backend.sessions()[0],settle:async () => { throw error; }} as unknown as SessionHandle,deps); assert.equal(job().reattachPending,false);
  await settleUnattached(job().jobId,{...backend.sessions()[0],settle:async () => { throw new Error('busy'); }} as unknown as SessionHandle,deps); assert.equal(job().reattachPending,true);
});

test('a session of a backend whose sessions end with the launcher will not come back either, once that backend was checked and unless it is the ledger that fails', async t => {
  const {deps,clock,job,backend} = setup(t); await startLaunch(job(),deps); let error: Error = new Error('outcome unknown'), checked = false, resumes = false;
  backend.reattach = async () => { throw error; }; deps.unanswered = () => !checked; deps.resumes = () => resumes;
  const next = async () => { clock.advance(30000); const [r] = await retryPending(deps); assert.equal(r.outcome,'unreachable'); assert.equal(job().reattachPending,true); return 'kept' in r && r.kept; };
  assert.equal((await reattachAll(deps))[0].outcome,'unreachable'); assert.equal(await next(),false,'before the first check'); checked = true; assert.equal(await next(),true);
  error = Object.assign(new Error('disk I/O error'),{errcode:10}); assert.equal(await next(),false,'the ledger'); error = new Error('outcome unknown'); resumes = true; assert.equal(await next(),false,'one that resumes');
  assert.equal(job().terminal,null);
});

for (const says of ['nothing', 'that it is gone'] as const) test(`an end that is stored for a session which ends with the launcher waits until the launcher has read what waited at the hub (the backend says ${says})`, async t => {
  const {deps,clock,job,backend} = setup(t); await startLaunch(job(),deps); let read = false, resumes = false;
  backend.reattach = async () => { if (says === 'nothing') throw new Error('outcome unknown'); return {found:'none'}; }; deps.resumes = () => resumes; deps.hubRead = () => read;
  deps.ledger.kv('lane:job_one').set('ending',JSON.stringify({mode:'requested',ended:'settled',extra:{}})); const next = async () => { clock.advance(30000); const [r] = await retryPending(deps); return 'kept' in r && r.kept ? 'kept' : r.outcome; };
  assert.equal((await reattachAll(deps))[0].outcome,'unreachable'); assert.equal(await next(),'unreachable'); assert.equal(job().terminal,null);
  if (says === 'nothing') { resumes = true; assert.equal(await next(),'unreachable'); resumes = false; } // One that resumes waits for its backend anyway.
  read = true; assert.equal(await next(),says === 'nothing' ? 'kept' : 'live');
});
for (const [what,stored,resumes,note] of [['no end is stored',false,false,/cancel it to end it now/],['an end is stored and its backend can resume',true,true,/will be reattached/],['an end is stored that goes on by itself',true,false,undefined],
  ['an end is stored behind a failed launch',true,false,/cancel it to end it now/],['an end is stored for a job that was not started',true,false,/will be started/]] as const)
  test(`the requester ${note ? 'gets a note' : 'gets no note'} after 5 minutes without the session when ${what}`, async t => {
    const {deps,ledger,clock,job,backend} = setup(t), started = !what.endsWith('not started'); if (started) await startLaunch(job(),deps); else deps.unanswered = () => true;
    backend.reattach = async () => { throw new Error('outcome unknown'); }; deps.resumes = () => resumes; deps.hubRead = () => false; if (what.endsWith('failed launch')) ledger.kv('launch-failure').set('job_one',JSON.stringify({reason:'broken'}));
    if (stored) ledger.kv('lane:job_one').set('ending',JSON.stringify({mode:'requested',ended:'settled',extra:{}}));
    const notes = () => ledger.pendingOutbox(100,clock.now()).filter(r => r.key.includes('.unreachable.')).map(r => (r.payload as SendRequest).content.text!);
    await reattachAll(deps); for (let ms = 0; ms < 270000; ms += 30000) { clock.advance(30000); await retryPending(deps); } assert.deepEqual(notes(),[]);
    for (let n = 0; n < 4; n++) { clock.advance(30000); await retryPending(deps); } assert.equal(notes().length,note ? 1 : 0); if (note) assert.match(notes()[0],note);
  });
test('a session that is gone ends its job at once when no end is stored, also before the launcher has read what waited at the hub', async t => {
  const {deps,job,backend} = setup(t); await startLaunch(job(),deps); backend.reattach = async () => ({found:'none'}); deps.resumes = () => false; deps.hubRead = () => false;
  assert.equal((await reattachAll(deps))[0].outcome,'lost'); assert.equal(job().terminal,'failed');
});

test('an answer that was asked for before the first check ended is not taken as final either', async t => {
  const {deps,clock,job,backend} = setup(t);
  await startLaunch(job(),deps);
  let checked = false; deps.unanswered = () => !checked;
  const reattach = backend.reattach.bind(backend);
  backend.reattach = async () => { checked = true; return {found:'none'}; };
  assert.equal((await reattachAll(deps))[0].outcome,'unreachable'); assert.equal(job().terminal,null);
  backend.reattach = reattach; clock.advance(30000);
  assert.equal((await retryPending(deps))[0].outcome,'live');
});

test('before the first check has ended a session that is found is attached, and that of an ended job is settled', async t => {
  const {deps,job,backend} = setup(t);
  await startLaunch(job(),deps); deps.unanswered = () => true;
  assert.equal((await reattachAll(deps))[0].outcome,'live'); assert.equal(job().reattachPending,false);
  backend.failReattach(1); await reattachAll(deps); deps.jobs.report(job().jobId,'cancelled');
  deps.clock = {...deps.clock,now:() => 1_000_000}; await retryPending(deps);
  assert.equal(backend.sessions()[0].settles,1); assert.equal(job().reattachPending,false);
});

test('the note about a backend that stays away does not speak of a session when the job has not been started', async t => {
  const {deps,ledger,clock} = setup(t);
  deps.unanswered = () => true; await reattachAll(deps);
  clock.advance(300000); await retryPending(deps);
  const notes = ledger.pendingOutbox(100,clock.now()).map(r => r.payload as SendRequest).filter(p => p.kind === 'message');
  assert.deepEqual(notes.map(n => n.content.text),['backend not ready; the job will be started when it is']);
});

for (const why of ['session gone', 'no tag match', 'not launched yet'] as const) {
  test(`a stored cancel ends the job as cancelled when reattach finds ${why}`, async t => {
    const {deps,ledger,job,backend,reports} = setup(t);
    if (why === 'session gone') {
      await startLaunch(job(),deps);
      backend.reattach = async () => ({found:'none'});
    } else if (why === 'no tag match') {
      ledger.updateJob(job().jobId,{state:'launching'});
    }
    ledger.kv(`lane:${job().jobId}`).set('cancel','peer-requester');
    const [r] = await reattachAll(deps);
    assert.equal(r.outcome,'lost');
    assert.equal(job().state,'ended'); assert.equal(job().terminal,'cancelled');
    assert.equal(ledger.kv(`lane:${job().jobId}`).get('cancel'),undefined);
    assert.deepEqual(reports().filter(x => ['succeeded','failed','cancelled'].includes(x.state)).map(x => x.state),['cancelled']);
    if (why === 'not launched yet') assert.equal(backend.sessions().length,0);
  });
}

test('an ended job without a session ref never clears its pending mark on a single empty look, and clears once the launch window and two empty looks agree', async t => {
  const {deps,ledger,clock,job,backend} = setup(t);
  ledger.updateJob(job().jobId,{state:'launching'});
  deps.jobs.report(job().jobId,'cancelled');
  ledger.kv('reattach').set(job().jobId,JSON.stringify({since:clock.now(),nextAt:clock.now()+30_000,noted:false}));
  ledger.updateJob(job().jobId,{reattachPending:true});
  assert.equal(job().sessionRef,null);
  // First empty look at +30s does not clear the mark.
  clock.advance(30_000);
  assert.equal((await retryPending(deps))[0].outcome,'unreachable');
  assert.equal(job().reattachPending,true);
  // Still kept before 5 minutes even after several empty looks.
  clock.advance(240_000);
  assert.equal((await retryPending(deps))[0].outcome,'unreachable');
  assert.equal(job().reattachPending,true);
  // Once 5 minutes have elapsed with >= 2 empty looks, the mark clears.
  clock.advance(30_000);
  assert.equal((await retryPending(deps))[0].outcome,'lost');
  assert.equal(job().reattachPending,false);

  // Even if the launcher was down for 10 minutes before the first look, a single empty look does not clear it.
  const late = {...job(),jobId:'job_late',threadId:'thr_late',state:'launching' as const,terminal:null,sessionRef:null,reattachPending:false};
  ledger.createJob(late); deps.jobs.report(late.jobId,'cancelled');
  ledger.kv('reattach').set(late.jobId,JSON.stringify({since:clock.now(),nextAt:clock.now()+30_000,noted:false}));
  ledger.updateJob(late.jobId,{reattachPending:true});
  clock.advance(600_000);
  assert.equal((await retryPending(deps))[0].outcome,'unreachable');
  assert.equal(ledger.job(late.jobId)!.reattachPending,true);
  clock.advance(30_000);
  assert.equal((await retryPending(deps))[0].outcome,'lost');
  assert.equal(ledger.job(late.jobId)!.reattachPending,false);
  assert.equal(backend.sessions().length,0);
});

test('a plain crash during launch ends on first empty look, keeps pending mark as miss 1 for resumable backends, stops a late session without readopting, and clears immediately for non-resumable backends', async t => {
  // 1. Resumable backend: session appears after first empty look -> settled, never readopted, only one result.
  {
    const {deps,clock,job,backend,reports} = setup(t);
    deps.beforeRecordRef = () => { throw new Error('kill'); };
    await assert.rejects(startLaunch(job(),deps));
    backend.hideTagOnce(job().tag);
    const [first] = await reattachAll(deps);
    assert.equal(first.outcome,'lost');
    assert.equal(job().state,'ended'); assert.equal(job().terminal,'failed');
    assert.deepEqual(reports().map(r => r.state),['accepted','failed']);
    assert.equal(job().reattachPending,true,'first empty look keeps mark as miss 1');
    clock.advance(30_000);
    const [second] = await retryPending(deps);
    assert.equal(second.outcome,'lost','late session is settled, never readopted');
    assert.equal(backend.sessions()[0].settles,1);
    assert.equal(job().reattachPending,false);
    assert.deepEqual(reports().map(r => r.state),['accepted','failed'],'never readopted or reported again');
  }
  // 2. Resumable backend: session never appears -> mark clears after ENDED_LAUNCH_MISS_MS and a second empty look.
  {
    const {deps,clock,job,backend} = setup(t);
    deps.beforeRecordRef = () => { throw new Error('kill'); };
    await assert.rejects(startLaunch(job(),deps));
    backend.lose(job().jobId);
    assert.equal((await reattachAll(deps))[0].outcome,'lost');
    assert.equal(job().reattachPending,true,'kept after miss 1');
    clock.advance(270_000);
    assert.equal((await retryPending(deps))[0].outcome,'unreachable');
    assert.equal(job().reattachPending,true,'still kept before 5 minutes');
    clock.advance(30_000);
    assert.equal((await retryPending(deps))[0].outcome,'lost');
    assert.equal(job().reattachPending,false,'cleared after 5 minutes and >= 2 misses');
  }
  // 3. Non-resumable backend (deps.resumes === false): first empty look clears the mark immediately.
  {
    const {deps,job,backend} = setup(t);
    deps.resumes = () => false;
    deps.beforeRecordRef = () => { throw new Error('kill'); };
    await assert.rejects(startLaunch(job(),deps));
    backend.lose(job().jobId);
    assert.equal((await reattachAll(deps))[0].outcome,'lost');
    assert.equal(job().state,'ended'); assert.equal(job().terminal,'failed');
    assert.equal(job().reattachPending,false,'non-resumable backend does not keep pending mark');
  }
});

test('reattach re-reads job row after findByTag so a job ended during findByTag returns unreachable instead of lost', async t => {
  const {deps,ledger,clock,job,backend} = setup(t);
  ledger.updateJob(job().jobId,{state:'launching'});
  backend.findByTag = async () => {
    deps.jobs.report(job().jobId,'cancelled');
    ledger.kv('reattach').set(job().jobId,JSON.stringify({since:clock.now(),nextAt:clock.now()+30_000,noted:false}));
    ledger.updateJob(job().jobId,{reattachPending:true});
    return null;
  };
  const [r] = await reattachAll(deps);
  assert.equal(r.outcome,'unreachable','ended launching job returns unreachable on miss 1');
  assert.equal(job().reattachPending,true);
});

test('recoverFailedLaunch re-reads job row directly before its clearing transaction so a late end keeps reattachPending', async t => {
  const {deps,ledger,clock,job,backend} = setup(t);
  ledger.updateJob(job().jobId,{state:'launching'});
  ledger.kv('launch-failure').set(job().jobId,JSON.stringify({reason:'launch failed'}));
  backend.findByTag = async () => null;
  // Simulate job transitioning to ended right before the final transaction inside recoverFailedLaunch.
  const origTx = ledger.tx.bind(ledger);
  let flipped = false;
  ledger.tx = fn => {
    if (!flipped && ledger.job(job().jobId)!.state === 'launching') {
      flipped = true;
      origTx(() => {
        deps.jobs.report(job().jobId,'cancelled');
        ledger.kv('reattach').set(job().jobId,JSON.stringify({since:clock.now(),nextAt:clock.now()+30_000,noted:false}));
        ledger.updateJob(job().jobId,{reattachPending:true});
      });
    }
    return origTx(fn);
  };
  const [r] = await reattachAll(deps);
  assert.equal(r.outcome,'unreachable');
  assert.equal(job().reattachPending,true,'pending mark preserved when job ended before clearing tx');
});

test('reattachAll re-reads each job before reattach so an accepted job ended during an earlier job is never launched', async t => {
  const {deps,ledger,job,backend} = setup(t);
  await startLaunch(job(),deps);
  const second = {...job(),jobId:'job_two',threadId:'thr_two',tag:'vl-job_two',state:'accepted' as const,terminal:null,endedAt:null,sessionRef:null,sessionKind:null,deadlineAt:job().deadlineAt+1000};
  ledger.createJob(second); deps.jobs.report(second.jobId,'accepted');
  const origReattach = backend.reattach.bind(backend);
  backend.reattach = async (...a) => {
    deps.jobs.report(second.jobId,'cancelled');
    return origReattach(...a);
  };
  let launchedSecond = 0;
  const origLaunch = backend.launch.bind(backend);
  backend.launch = async (spec, ...rest) => { if (spec.jobId === second.jobId) launchedSecond++; return origLaunch(spec, ...rest); };
  const outcomes = await reattachAll(deps);
  assert.equal(launchedSecond,0);
  assert.equal(outcomes.length,1,'ended accepted job with no pending mark skipped by reattachAll');
});
test('reattachAll does not ask for the session of a job that ended while an earlier job was reattached', async t => {
  const {deps,ledger,job,backend,reports} = setup(t), id = 'job_two', asked: string[] = []; await startLaunch(job(),deps);
  ledger.createJob({...job(),jobId:id,threadId:'thr_two',tag:'vl-job_two',state:'accepted',sessionRef:null,sessionKind:null,deadlineAt:job().deadlineAt+1000}); await startLaunch(ledger.job(id)!,deps);
  assert.equal(ledger.openJobs().length,2); const reattach = backend.reattach.bind(backend), second = ledger.job(id)!.sessionRef!.id;
  // Asked for all the same, the ended job would get a new mark from a backend that is away.
  backend.reattach = async (ref,h) => { asked.push(ref.id); if (ref.id === second) throw new Error('away'); deps.jobs.report(id,'cancelled'); return reattach(ref,h); };
  assert.deepEqual((await reattachAll(deps)).map(r => [r.job.jobId,r.outcome]),[['job_one','live']]); assert.deepEqual(asked,[job().sessionRef!.id]);
  assert.deepEqual([ledger.job(id)!.terminal,ledger.job(id)!.reattachPending],['cancelled',false]); assert.deepEqual(reports().filter(r => r.job_id === id).map(r => r.state),['running','cancelled']);
});

for (const waiting of ['nothing', 'a settle', 'a cancel'] as const) {
  test(`a launch that failed, and whose launcher died in the search: one empty look ends the job (${waiting} waits) and keeps the mark, and a session that appears later is ended`, async t => {
    const {deps,ledger,clock,job,backend,reports} = setup(t), id = job().jobId, lane = ledger.kv(`lane:${id}`);
    backend.throwAfterLaunch(new Error('bridge timeout')); const find = backend.findByTag; backend.findByTag = async () => null;
    void startLaunch(job(),deps); while (!ledger.kv('launch-failure').get(id)) await Promise.resolve();
    if (waiting !== 'nothing') lane.set('ending',JSON.stringify({mode:'requested',ended:'settled',extra:{note:'kept'}}));
    if (waiting === 'a cancel') lane.set('cancel','peer_requester');
    // The search of the first launcher waits for the clock. This is the next one.
    assert.equal((await reattachAll(deps))[0].outcome,'lost');
    const end = reports().at(-1)!, output = end.output as Record<string,unknown>;
    assert.deepEqual([end.state,output.error,output.reason,output.ended,output.note],waiting === 'a cancel' ? ['cancelled',undefined,undefined,undefined,undefined] :
      ['failed','backend_error','bridge timeout',undefined,undefined]);
    assert.equal(job().reattachPending,true); assert.equal(ledger.kv('launch-failure').get(id),undefined); assert.deepEqual(lane.keys().filter(k => k === 'ending' || k === 'cancel'),[]);
    clock.advance(240_000); assert.equal((await retryPending(deps))[0].outcome,'unreachable');
    backend.findByTag = find; clock.advance(30_000); await retryPending(deps);
    assert.equal(backend.sessions()[0].settles,1); assert.equal(job().reattachPending,false); assert.equal(reports().filter(r => ['succeeded','failed','cancelled'].includes(r.state)).length,1);
  });
}
test('a launch that failed for good: its mark goes after five minutes of empty looks, and at once for a backend whose sessions end with the launcher', async t => {
  for (const resumes of [true,false]) {
    const {deps,ledger,clock,job,backend,reports} = setup(t); deps.resumes = () => resumes;
    backend.failNextLaunch(new Error('no route')); await drain(startLaunch(job(),deps),clock);
    assert.deepEqual([reports().at(-1)!.state,job().terminal,job().reattachPending],['failed','failed',resumes]);
    if (resumes) { clock.advance(300_000); assert.equal((await retryPending(deps))[0].outcome,'lost'); }
    assert.equal(job().reattachPending,false); assert.equal(ledger.kv('reattach').keys().length,0);
  }
});

test('the five minutes of a launch that ended without a session count from its start, not from the time in which the job waited for its backend', async t => {
  const {deps,ledger,clock,job,backend} = setup(t), id = job().jobId; markPending(id,deps); clock.advance(360_000);
  deps.beforeRecordRef = () => { throw new Error('kill'); }; await assert.rejects(startLaunch(job(),deps)); backend.findByTag = async () => null;
  assert.equal(JSON.parse(ledger.kv('reattach').get(id)!).since,clock.now());
  assert.equal((await reattachAll(deps))[0].outcome,'lost');
  for (let n = 0; n < 9; n++) { clock.advance(30_000); await retryPending(deps); assert.equal(job().reattachPending,true,`${(n + 1) * 30} s`); }
  clock.advance(30_000); await retryPending(deps); assert.equal(job().reattachPending,false);
});
test('the mark of a launch that was interrupted keeps its time over any number of restarts', async t => {
  const {deps,ledger,clock,job,backend} = setup(t), id = job().jobId; deps.beforeRecordRef = () => { throw new Error('kill'); };
  await assert.rejects(startLaunch(job(),deps)); markPending(id,deps); const began = clock.now(); backend.findByTag = async () => null;
  for (let n = 1; n < 5; n++) { clock.advance(60_000); markPending(id,deps); await reattachAll(deps); assert.equal(JSON.parse(ledger.kv('reattach').get(id)!).since,began); assert.equal(job().reattachPending,true); }
  clock.advance(60_000); await reattachAll(deps); await retryPending(deps); assert.equal(job().reattachPending,false);
});
test('the mark of a job and its record go together: a launcher that dies between the two writes leaves both', async t => {
  const {deps,ledger,job} = setup(t), id = job().jobId; markPending(id,deps);
  assert.throws(() => clearPending(id,{ledger:{...ledger,updateJob() { throw new Error('disk I/O error'); }}}));
  assert.deepEqual([job().reattachPending,ledger.kv('reattach').get(id) !== undefined],[true,true]);
  clearPending(id,deps); assert.deepEqual([job().reattachPending,ledger.kv('reattach').get(id)],[false,undefined]);
});
