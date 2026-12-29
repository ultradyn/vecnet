import test from 'node:test';
import type { TestContext } from 'node:test';
import assert from 'node:assert/strict';
import { execFile } from 'node:child_process';
import { mkdtemp, readFile, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { commandInvocation, CommandRefusedError } from '../../../hub-client/src/platform.ts';
import type { ReceiptBody } from '../../../hub-client/src/wire.ts';
import plugin from '../../src/backends/t3/index.ts';
import type { T3Config } from '../../src/backends/t3/index.ts';
import { LaunchAborted, LaunchNotStarted, SettleUnfinished } from '../../src/backend.ts';
import type { LaunchSpec, PluginContext, SessionHooks, TurnEvent, TurnInput, TurnCursor } from '../../src/backend.ts';
import { createJobReporter } from '../../src/jobs.ts';
import { openLedger } from '../../src/ledger.ts';
import { createOutbox } from '../../src/outbox.ts';
import { redactText } from '../../src/redact.ts';
import { checkRoute } from '../../src/route-check.ts';
import { createLane } from '../../src/session.ts';
import { createUploadGate } from '../../src/uploads.ts';
import { fakeClock, memoryLog } from '../../../hub-client/testing/fixtures.ts';
import { removeTree } from '../fixtures/platform.ts';
import { abortedAt, assertFirstTurnKept, endBehindFirstTurn, harness as daemonHarness, launch as launchDelivery, message, oneByOne, until, REQUESTER } from '../daemon-harness.ts';
import { threadDelivery } from '../fixtures.ts';

const time = '2026-11-05T00:00:00Z';
function catalog() {
  return [{ providerInstanceId:'provider', enabled:true, source:'live', stale:false,
    runtimeModes:['approval-required','auto','full-access'],
    models:[{id:'model',hidden:false,options:[{id:'effort',type:'select',options:[{id:'high'},{id:'low'}]}]}] }];
}
interface FakeThread {
  thread: {threadId:string; projectId:string; title:string; status:string; activeRunId:string | null; latestRunId:string; pendingRequestCount:number; branch:string; worktreePath:string; archived:boolean; settled:boolean; updatedAt:string};
  recentRuns: Array<{runId:string; ordinal:number; status:string; completedAt?:string}>;
  items: Record<string,unknown>[];
  completeNextWait?: {status:string; items:Record<string,unknown>[]};
}
function thread(id = 'existing', title = 'vl-job_test task', projectId = 'project'): FakeThread {
  return { thread:{ threadId:id, projectId, title, status:'running', activeRunId:'run-1', latestRunId:'run-1',
    pendingRequestCount:0, branch:'observed-branch', worktreePath:'/observed/worktree', archived:false, settled:false, updatedAt:time },
    recentRuns:[{runId:'run-1',ordinal:1,status:'running',completedAt:time}], items:[] as Record<string,unknown>[] };
}
function spec(overrides: Partial<LaunchSpec> = {}): LaunchSpec {
  return {jobId:'job_test',tag:'vl-job_test',title:'vl-job_test task',prompt:'Do this task.',
    project:{alias:'repo',repoRoot:'/repo',baseRef:'master'},branch:'launch/job_test',preset:'good',permissionMode:'ask',attachments:[],env:{},...overrides};
}
const input = (text = 'next'): TurnInput & { batchId: string } => ({batchId:'batch-stored',items:[{deliveryId:'dly_1',messageId:'msg_1',from:'peer_1',text,attachments:[]}]});
async function fixture(t: TestContext) {
  const dir = await mkdtemp(join(tmpdir(),'vl-t3-'));
  t.after(() => removeTree(dir));
  const statePath = join(dir,'state.json'), logPath = join(dir,'argv.jsonl');
  const initial = {models:catalog(),projects:[{id:'project',name:'repo',cwd:'/repo'}],threads:[thread()]};
  await writeFile(statePath,JSON.stringify(initial));
  const events: TurnEvent[] = [];
  const hooks: SessionHooks = {onEvent:event => events.push(event),onPermissionRequest:async () => {throw new Error('UI only');},onQuestion:async () => {throw new Error('text only');}};
  const clock = fakeClock(Date.parse(time));
  const store = new Map<string,string>(), inTurn = oneByOne();
  const ctx: PluginContext & {clock:typeof clock} = {
    clock, host:'test-host',now:() => new Date(clock.now()),sleep:(ms,signal) => clock.sleep(ms,signal),redact:s => redactText(s).text,
    checkRoute:route => checkRoute(route,{readFile:async () => 'route-key',fetch:async () => new Response('',{status:503})}),
    log:{info(){},warn(){},error(){}},store:{get:k => store.get(k),set:(k,v) => {store.set(k,v);},delete:k => {store.delete(k);},keys:(prefix='') => [...store.keys()].filter(k => k.startsWith(prefix))},
    readSecretFile:async () => { throw new Error('plugin must not read credentials'); },
    exec:(argv,opts) => inTurn(() => new Promise((resolve,reject) => {
      const command = argv[0].endsWith('fake-t3-bridge.mjs') ? [process.execPath, ...argv] : argv;
      execFile(command[0],command.slice(1),{signal:opts.signal,timeout:opts.timeoutMs,maxBuffer:2*1024*1024,
        env:{PATH:process.env.PATH,FAKE_T3_STATE:statePath,FAKE_T3_LOG:logPath,...opts.env,...env}},(err,stdout,stderr) => {
          if (err && typeof err.code !== 'number') {reject(err);return;}
          resolve({code:err?.code as number ?? 0,stdout,stderr});
        });
    })),
  };
  const env: Record<string,string> = {};
  const config: T3Config = {bridge_bin:fileURLToPath(new URL('../fixtures/fake-t3-bridge.mjs',import.meta.url)),caller:'vecnet-launcher',
    presets:{good:{instance:'provider',model:'model',runtime_modes:['ask','auto','full-access'],options:[{id:'effort',value:'high'}]}},projects:{repo:{project_id:'project'}}};
  const backend = () => plugin.create(config,ctx);
  const state = async () => JSON.parse(await readFile(statePath,'utf8')) as typeof initial & Record<string,any>;
  const update = (fn:(value: Awaited<ReturnType<typeof state>>) => void) => inTurn(async () => {const value=await state();fn(value);await writeFile(statePath,JSON.stringify(value));});
  const quiet = (ms: number) => inTurn.quiet(ms);
  const calls = async (): Promise<string[][]> => (await readFile(logPath,'utf8')).trim().split('\n').filter(Boolean).map(x => JSON.parse(x));
  const live = async () => { const b=await backend(); const found=await b.reattach({backend:'t3',host:'test-host',id:'existing',extra:{tag:'vl-job_test'}},hooks); assert.equal(found.found,'live'); return found.handle; };
  return {config,ctx,backend,live,hooks,events,env,state,update,quiet,calls,clock};
}

test('launch calls t3_thread_launch with workspaceStrategy worktree branch launch/<job> and the vl- title; never the launch subcommand; ref.extra branch/workspace come from a read',async t => {
  const f=await fixture(t); const b=await f.backend(); const h=await b.launch(spec(),f.hooks);
  const calls=await f.calls(); const launch=calls.find(x => x[3]==='t3_thread_launch'); assert.ok(launch);
  assert.deepEqual(JSON.parse(launch[5]),{projectId:'project',title:'vl-job_test task',message:'Do this task.',runtimeMode:'approval-required',
    modelSelection:{instanceId:'provider',model:'model',options:[{id:'effort',value:'high'}]},
    workspaceStrategy:{type:'worktree',baseRef:'master',branch:'launch/job_test',startFromOrigin:false}});
  assert.equal(calls.some(x => x[2]==='launch'),false);
  assert.deepEqual(h.ref,{backend:'t3',host:'test-host',id:'thread-2',extra:{tag:'vl-job_test',branch:'observed-branch',workspace:'/observed/worktree',link:'t3-thread://v1/thread-2'}});
  delete f.config.projects;
  await b.launch(spec({jobId:'job_second',tag:'vl-job_second',title:'vl-job_second task'}),f.hooks);
  assert.ok((await f.calls()).some(x => x[2]==='projects'));
});

test('every exec carries --as vecnet-launcher; argv never contains a vecnet credential',async t => {
  const f=await fixture(t); const b=await f.backend(); await b.capabilities(); await b.health(); await b.listOwned(); await b.findByTag('vl-job_test');
  const h=await b.launch(spec({env:{VECNET_CREDENTIAL:'vn_prn_verysecret'}}),f.hooks);
  await h.send(input(),'start'); await h.activity(); await h.interrupt('requested'); await h.settle('requested');
  for (const argv of await f.calls()) {assert.deepEqual(argv.slice(0,2),['--as','vecnet-launcher']);assert.equal(argv.join(' ').includes('vn_prn_verysecret'),false);}
});

test('send modes map start→auto, steer→steer, queue→queue; clientRequestId is vl-<batchId>; a serialised message over 120 000 chars throws input_too_large',async t => {
  const f=await fixture(t); const h=await f.live();
  for (const mode of ['start','steer','queue'] as const) {await h.send(input(),mode);}
  const sends=(await f.calls()).filter(x => x[3]==='t3_thread_send').map(x => JSON.parse(x[5]));
  assert.deepEqual(sends.map(x => x.mode),['auto','steer','queue']);
  for (const send of sends) assert.equal(send.clientRequestId,'vl-batch-stored');
  assert.equal((await f.state()).sends.length,1);
  await assert.rejects(h.send(input('"'.repeat(60000)),'start'),/input_too_large/);
  await assert.rejects(h.send(input('x'.repeat(60001)),'start'),/input_too_large/);
  assert.equal((await f.calls()).filter(x => x[3]==='t3_thread_send').length,3);
});

test('turns yields one turn_finished per terminal run with the hydrated final agent text; cancelled→interrupted, rolled_back→failed; resuming from the cursor repeats nothing',async t => {
  const f=await fixture(t); const h=await f.live();
  await f.update(s => {s.chunkSize=3;s.threads[0].completeNextWait={status:'completed',items:[
    {itemId:'draft',position:1,runId:'run-1',createdBy:'agent',type:'assistant_message',text:'draft'},
    {itemId:'tool',position:2,runId:'run-1',createdBy:'agent',type:'tool_result',text:'not final'},
    {itemId:'final',position:3,runId:'run-1',createdBy:'agent',type:'ASSISTANT_message',text:'hydrated final'},
    {itemId:'user',position:4,runId:'run-1',createdBy:'user',type:'assistant_message',text:'not agent'},
  ]};});
  let cursor: TurnCursor | undefined;
  const first=h.turns()[Symbol.asyncIterator]();
  const one=await first.next(); assert.equal(one.value?.event.type,'turn_finished');
  if (!one.value || one.value.event.type!=='turn_finished') throw new Error('missing result');
  assert.deepEqual({...one.value.event,at:time},{type:'turn_finished',turnId:'run-1',at:time,outcome:'completed',finalText:'hydrated final',consumed:[]});
  cursor=one.value.cursor; assert.equal(JSON.parse(one.value.cursor.value).r,'run-1'); await first.return?.();
  for (const [i,status,outcome] of [[2,'cancelled','interrupted'],[3,'rolled_back','failed'],[4,'interrupted','interrupted'],[5,'failed','failed']] as const) {
    await f.update(s => {const e=s.threads[0];e.thread.latestRunId=`run-${i}`;e.thread.status=status;e.recentRuns.push({runId:`run-${i}`,ordinal:i,status,completedAt:time});e.items.push({itemId:`item-${i}`,position:i+4,runId:`run-${i}`,createdBy:'agent',type:'assistant',text:`text ${i}`});});
    const it=h.turns(cursor)[Symbol.asyncIterator](); const result=await it.next();
    assert.equal(result.value?.event.type,'turn_finished');
    if (!result.value || result.value.event.type!=='turn_finished') throw new Error('missing result');
    assert.equal(result.value.event.turnId,`run-${i}`);assert.equal(result.value.event.outcome,outcome);assert.equal(result.value.event.finalText,`text ${i}`);
    cursor=result.value.cursor; await it.return?.();
  }
  let notifySleep!: () => void;const sleeping=new Promise<void>(resolve => {notifySleep=resolve;});const sleep=f.clock.sleep;
  f.clock.sleep=(ms,signal) => {notifySleep();return sleep(ms,signal);};
  const abort=new AbortController(); const resumed=h.turns(cursor,abort.signal)[Symbol.asyncIterator](); const pending=resumed.next();
  // Reach the idle poll through the injected clock before aborting. A replayed
  // event resolves pending first and fails, without a race against a subprocess.
  await Promise.race([sleeping,pending.then(result => assert.equal(result.done,true))]);
  abort.abort(); assert.equal((await pending).done,true);
  assert.ok((await f.calls()).filter(x => x[3]==='t3_thread_read').some(x => JSON.parse(x[5]).textOffset===3));
});

test('pendingRequestCount > 0 → waiting_approval and one progress note',async t => {
  const f=await fixture(t);await f.update(s => {s.threads[0].thread.pendingRequestCount=2;}); const h=await f.live();
  assert.equal(h.state().kind,'waiting_approval');
  const a=await h.activity();await h.activity();
  assert.equal(a.openApprovals,2); assert.equal(a.turnRunning,true);assert.deepEqual(a.backgroundTasks,{known:0,observable:false});
  assert.deepEqual(f.events.filter(x => x.type==='progress'),[{type:'progress',turnId:'run-1',summary:'waiting for approval in T3'}]);
  await f.update(s => {s.threads[0].thread.pendingRequestCount=0;s.threads[0].thread.status='waiting';});await h.activity();assert.equal(h.state().kind,'waiting_approval');
  assert.equal(f.events.filter(x => x.type==='progress').length,1);
});

test('resuming an evicted run cursor delivers newer empty failed and cancelled runs exactly once',async t => {
  const f=await fixture(t);
  await f.update(s => {const e=s.threads[0];e.thread.status='idle';e.thread.activeRunId=null;e.thread.latestRunId='old';
    e.recentRuns=[{runId:'old',ordinal:50,status:'completed',completedAt:time}];
    e.items=[{itemId:'old-final',position:10,runId:'old',createdBy:'agent',type:'assistant',text:'old result'}];
  });
  const first=(await f.live()).turns({value:JSON.stringify({p:0,r:'previous',o:49})})[Symbol.asyncIterator]();
  const old=await first.next();assert.ok(old.value);const cursor=old.value.cursor;await first.return?.();
  await f.update(s => {const e=s.threads[0];e.thread.latestRunId='cancelled';
    e.recentRuns=[{runId:'cancelled',ordinal:52,status:'cancelled',completedAt:time},{runId:'failed',ordinal:51,status:'failed',completedAt:time}];
    e.items=[];
  });
  // Recreate the backend: ordering must survive in the persisted cursor,
  // independently of message items or an in-memory session cache.
  const h=await f.live();const abort=new AbortController();
  f.clock.sleep=async () => {abort.abort();};
  const delivered=[];
  for await (const value of h.turns(cursor,abort.signal)) delivered.push(value);
  assert.deepEqual(delivered.map(x => x.event),[
    {type:'turn_finished',turnId:'failed',at:time,outcome:'failed',finalText:'',consumed:[]},
    {type:'turn_finished',turnId:'cancelled',at:time,outcome:'interrupted',finalText:'',consumed:[]},
  ]);
  assert.deepEqual(JSON.parse(delivered[1].cursor.value),{p:10,r:'cancelled',o:52});
  // Even a historical run carrying timeline items must not be replayed.
  await f.update(s => {const e=s.threads[0];e.recentRuns.push({runId:'historical',ordinal:49,status:'failed',completedAt:time});
    e.items.push({itemId:'historical-final',position:11,runId:'historical',createdBy:'agent',type:'assistant',text:'already delivered'});
    e.recentRuns=e.recentRuns.filter(x => x.runId!=='cancelled');
  });
  const resumeAbort=new AbortController();f.clock.sleep=async () => {resumeAbort.abort();};
  const replay=[];
  for await (const value of (await f.live()).turns(delivered[1].cursor,resumeAbort.signal)) replay.push(value);
  assert.deepEqual(replay,[]);
});

test('restart refuses a bounded run-history gap even when omitted finals survive timeline pagination',async t => {
  const f=await fixture(t);
  await f.update(s => {const e=s.threads[0];e.thread.status='idle';e.thread.activeRunId=null;
    e.recentRuns[0].status='completed';
    e.items=[{itemId:'first',position:1,runId:'run-1',createdBy:'agent',type:'assistant',text:'first result'}];
  });
  const first=(await f.live()).turns()[Symbol.asyncIterator]();
  const delivered=await first.next();assert.ok(delivered.value);
  const cursor=delivered.value.cursor;const saved=cursor.value;await first.return?.();
  await f.update(s => {const e=s.threads[0];e.thread.latestRunId='run-52';
    e.recentRuns=Array.from({length:52},(_,i) => ({runId:`run-${i+1}`,ordinal:i+1,status:'completed',completedAt:time}));
    // The run-2 final survives beyond the first transcript page, but its item
    // cannot establish the run outcome (a failed run may also have final text).
    e.items.push(...Array.from({length:55},(_,i) => ({itemId:`tool-${i}`,position:i+2,runId:'run-2',createdBy:'agent',type:'tool_result',text:'tool'})),
      {itemId:'omitted-final',position:57,runId:'run-2',createdBy:'agent',type:'assistant',text:'surviving result'});
  });
  for (let restart=0;restart<2;restart++) {
    const resumed=(await f.live()).turns(cursor)[Symbol.asyncIterator]();
    await assert.rejects(resumed.next(),error => {
      assert.equal((error as Error).message,'t3-bridge history_gap');
      assert.equal((error as Error & {unreachable:boolean}).unreachable,true);return true;
    });
    assert.equal(cursor.value,saved,'a history gap must preserve the durable cursor');
  }
  const reads=(await f.calls()).filter(x => x[3]==='t3_thread_read').map(x => JSON.parse(x[5]));
  assert.ok(reads.some(x => x.afterPosition===51),'the surviving final must be read from a later page');
});

test('restart can deliver exactly 50 retained undelivered runs in order',async t => {
  const f=await fixture(t);
  await f.update(s => {const e=s.threads[0];e.thread.status='idle';e.thread.activeRunId=null;e.thread.latestRunId='run-51';
    e.recentRuns=Array.from({length:51},(_,i) => ({runId:`run-${i+1}`,ordinal:i+1,status:'failed',completedAt:time}));e.items=[];
  });
  const it=(await f.live()).turns({value:JSON.stringify({p:1,r:'run-1',o:1})})[Symbol.asyncIterator]();
  for (let ordinal=2;ordinal<=51;ordinal++) {
    const value=await it.next();assert.ok(value.value);assert.equal(value.value.event.type,'turn_finished');
    assert.equal(value.value.event.turnId,`run-${ordinal}`);
    assert.deepEqual(JSON.parse(value.value.cursor.value),{p:1,r:`run-${ordinal}`,o:ordinal});
  }
  await it.return?.();
});

test('an initial read with evicted run history fails instead of starting past the gap',async t => {
  const f=await fixture(t);
  await f.update(s => {const e=s.threads[0];e.thread.status='idle';e.thread.activeRunId=null;e.thread.latestRunId='run-51';
    e.recentRuns=Array.from({length:51},(_,i) => ({runId:`run-${i+1}`,ordinal:i+1,status:'failed',completedAt:time}));
  });
  await assert.rejects((await f.live()).turns()[Symbol.asyncIterator]().next(),/history_gap/);
});

test('a gap after a recoverable run preserves that run as the last delivered cursor',async t => {
  const f=await fixture(t);
  await f.update(s => {const e=s.threads[0];e.thread.status='idle';e.thread.activeRunId=null;e.thread.latestRunId='run-4';
    e.recentRuns=[{runId:'run-2',ordinal:2,status:'failed',completedAt:time},{runId:'run-4',ordinal:4,status:'cancelled',completedAt:time}];
  });
  const it=(await f.live()).turns({value:JSON.stringify({p:1,r:'run-1',o:1})})[Symbol.asyncIterator]();
  const next=await it.next();assert.ok(next.value);
  assert.equal(next.value.event.turnId,'run-2');
  assert.deepEqual(JSON.parse(next.value.cursor.value),{p:1,r:'run-2',o:2});
  await assert.rejects(it.next(),/history_gap/);
  await assert.rejects((await f.live()).turns(next.value.cursor)[Symbol.asyncIterator]().next(),/history_gap/);
});

test('a legacy cursor recovers run order while its last run is still available',async t => {
  const f=await fixture(t);
  await f.update(s => {const e=s.threads[0];e.thread.status='idle';e.thread.activeRunId=null;
    e.recentRuns=[{runId:'old',ordinal:50,status:'completed',completedAt:time},{runId:'new',ordinal:51,status:'failed',completedAt:time}];
  });
  const it=(await f.live()).turns({value:JSON.stringify({p:10,r:'old'})})[Symbol.asyncIterator]();
  const result=await it.next();assert.ok(result.value);
  assert.equal(result.value.event.turnId,'new');assert.deepEqual(JSON.parse(result.value.cursor.value),{p:10,r:'new',o:51});
  await it.return?.();
});

test('an evicted legacy cursor fails explicitly instead of guessing the delivered run order',async t => {
  const f=await fixture(t);
  await f.update(s => {const e=s.threads[0];e.thread.status='idle';e.thread.activeRunId=null;
    e.recentRuns=[{runId:'new',ordinal:51,status:'failed',completedAt:time}];
  });
  const it=(await f.live()).turns({value:JSON.stringify({p:10,r:'old'})})[Symbol.asyncIterator]();
  await assert.rejects(it.next(),error => {
    assert.equal((error as Error).message,'t3-bridge cursor_run_unavailable');
    assert.equal((error as Error & {unreachable:boolean}).unreachable,true);return true;
  });
});

test('turn cursors reject invalid durable run ordinals',async t => {
  const f=await fixture(t);const h=await f.live();
  for (const o of [-1,0.5,'51',null,Number.MAX_SAFE_INTEGER+1]) {
    await assert.rejects(h.turns({value:JSON.stringify({p:10,r:'old',o})})[Symbol.asyncIterator]().next(),/invalid_t3_cursor/);
  }
  await assert.rejects(h.turns({value:JSON.stringify({p:10,r:null,o:51})})[Symbol.asyncIterator]().next(),/invalid_t3_cursor/);
});

test('capabilities presets exclude a disabled instance, a hidden model, a stale catalog, a runtime mode the provider lacks and an option value the model does not offer',async t => {
  const f=await fixture(t);const good=f.config.presets.good;
  f.config.presets={good,disabled:{...good,instance:'disabled'},hidden:{...good,model:'hidden'},stale:{...good,instance:'stale'},mode:{...good,instance:'limited',runtime_modes:['full-access']},option:{...good,options:[{id:'effort',value:'impossible'}]},missing:{...good,model:'absent'},readonly:{...good,runtime_modes:['read-only']}};
  await f.update(s => {const p=s.models[0];p.models.push({...p.models[0],id:'hidden',hidden:true});s.models.push({...p,providerInstanceId:'disabled',enabled:false},{...p,providerInstanceId:'stale',stale:true},{...p,providerInstanceId:'limited',runtimeModes:['auto']});});
  const b=await f.backend(); const c=await b.capabilities();
  assert.deepEqual(c,{steer:true,queue:'native',interrupt:true,approvals:'ui-only',questions:'text-only',resume:'transcript',backgroundTasks:'opaque',attachments:false,workspace:'backend-worktree',branchName:'settable',maxInputBytes:process.platform === 'win32' ? 4_000 : 60_000,permissionModes:['ask','auto','full-access'],presets:[{id:'good',provider:'provider',model:'model'}]});
  await assert.rejects(b.launch(spec({preset:'option'}),f.hooks),/preset/);
  await assert.rejects(b.launch(spec({permissionMode:'read-only'}),f.hooks),/permission_mode/);
});

test('health degraded when a preset route fails checkRoute; models --json failure → not ok; version t3-bridge',async t => {
  const f=await fixture(t);f.config.presets.good.route={base_url:'http://127.0.0.1:1234/v1'};f.config.presets.absent={...f.config.presets.good,model:'absent'};
  let projectList: unknown;
  const exec=f.ctx.exec;
  f.ctx.exec=async (argv,opts) => {
    const result=await exec(argv,opts);
    if (argv[4]==='t3_project_list' && result.code===0) projectList=JSON.parse(result.stdout);
    return result;
  };
  const b=await f.backend(); const health=await b.health();assert.equal(health.version,'t3-bridge');assert.equal(health.ok,true);
  assert.deepEqual(projectList,{projects:[{id:'project',title:'repo',workspaceRoot:'/repo',
    defaultModelSelection:null,scripts:[],createdAt:time,updatedAt:time,deletedAt:null}],nextCursor:null});
  assert.ok(health.degraded?.some(x => x.includes('good') && x.includes('route')));assert.ok(health.degraded?.some(x => x.includes('absent')));
  assert.ok((await f.calls()).some(x => x[3]==='t3_project_list'));
  f.env.FAKE_T3_FAIL='models';assert.equal((await b.health()).ok,false);
  f.env.FAKE_T3_FAIL='t3_project_list';assert.equal((await b.health()).ok,false);
  delete f.env.FAKE_T3_FAIL;await f.update(s => {s.models[0].stale=true;});assert.equal((await b.health()).ok,false);
});

test('health checks the routes of all presets at the same time, and reports them in the order of the presets',async t => {
  const f=await fixture(t),good=f.config.presets.good,open=new Map<string,(ok:boolean) => void>();
  f.config.presets={a:{...good,route:{base_url:'http://127.0.0.1:1001/v1'}},b:{...good,model:'absent'},c:{...good,route:{base_url:'http://127.0.0.1:1002/v1'}}};
  f.ctx.checkRoute=route => new Promise((resolve,reject) => open.set(route.base_url.slice(17,21),ok => ok ? resolve({ok:false,models:[]}) : reject(new Error('failed'))));
  const b=await f.backend(),answer=async () => {
    while (open.size < 2) await new Promise(resolve => setTimeout(resolve,5));
    open.get('1002')!(true); open.get('1001')!(false);
  };
  const [health]=await Promise.all([b.health(),answer()]);
  assert.deepEqual(health.degraded,['preset a route unavailable','preset b unavailable','preset c route unavailable']);
});

test('reattach: settled or archived → none; server down → throws (not none)',async t => {
  const f=await fixture(t);const b=await f.backend(); const ref={backend:'t3',host:'test-host',id:'existing'};
  for (const key of ['settled','archived'] as const) {await f.update(s => {s.threads[0].thread.settled=false;s.threads[0].thread.archived=false;s.threads[0].thread[key]=true;});assert.deepEqual(await b.reattach(ref,f.hooks),{found:'none'});}
  await f.update(s => {s.threads[0].thread.archived=false;s.threads[0].thread.status='idle';s.threads[0].thread.activeRunId=null;});
  assert.equal((await b.reattach(ref,f.hooks)).found,'live');assert.deepEqual(await b.reattach({...ref,id:'absent'},f.hooks),{found:'none'});
  f.env.FAKE_T3_FAIL='t3_thread_read';await assert.rejects(b.reattach(ref,f.hooks),/server_down/);
});

test('reattach throws for generic HTTP 404 not_found',async t => {
  const f=await fixture(t);const b=await f.backend();
  f.env.FAKE_T3_FAIL='t3_thread_read';f.env.FAKE_T3_ERROR='t3-bridge: t3 HTTP 404: {"code":"not_found"}';
  await assert.rejects(b.reattach({backend:'t3',host:'test-host',id:'existing'},f.hooks),error => {
    assert.equal((error as Error & {unreachable:boolean}).unreachable,true);
    assert.match((error as Error).message,/HTTP 404/);return true;
  });
});

test('reattach throws for generic RPC not_found',async t => {
  const f=await fixture(t);const b=await f.backend();
  f.env.FAKE_T3_FAIL='t3_thread_read';f.env.FAKE_T3_ERROR='t3-bridge: RPC error: {"code":"not_found"}';
  await assert.rejects(b.reattach({backend:'t3',host:'test-host',id:'existing'},f.hooks),/RPC error/);
});

test('reattach returns none for explicit thread_not_found',async t => {
  const f=await fixture(t);const b=await f.backend();
  f.env.FAKE_T3_FAIL='t3_thread_read';f.env.FAKE_T3_ERROR='t3-bridge: {"code":"thread_not_found"}';
  assert.deepEqual(await b.reattach({backend:'t3',host:'test-host',id:'existing'},f.hooks),{found:'none'});
});

test('findByTag/listOwned follow nextCursor, pass settled false, and see only vl- titles',async t => {
  const f=await fixture(t);f.config.projects!.other={project_id:'other'};
  await f.update(s => {s.pageSize=1;s.threads=[thread('first'),thread('foreign','human vl-tag'),thread('third','vl-job_third task'),thread('other','vl-job_other task','other'),{...thread('settled'),thread:{...thread('settled').thread,settled:true}}];});
  const b=await f.backend();const refs=await b.listOwned();assert.deepEqual(refs.map(x => x.id),['first','third','other']);
  assert.equal((await b.findByTag('vl-job_third'))?.id,'third');assert.equal(await b.findByTag('vl-job'),null);
  const lists=(await f.calls()).filter(x => x[3]==='t3_thread_list').map(x => JSON.parse(x[5]));
  assert.ok(lists.some(x => x.cursor===1));for (const x of lists) {assert.equal(x.settled,false);assert.equal(x.titleContains,'vl-');assert.equal(x.limit,100);}
  assert.equal(refs[0].extra?.branch,'observed-branch');
});

test('settle interrupts a running thread then organizes settle',async t => {
  const f=await fixture(t);const h=await f.live();assert.equal(h.park,undefined);
  assert.deepEqual(await h.settle('requested'),{branch:'observed-branch',workspaceKept:true});
  const calls=(await f.calls()).filter(x => x[2]==='call').map(x => x[3]);
  const interruptIndex=calls.indexOf('t3_thread_interrupt'),organizeIndex=calls.indexOf('t3_thread_organize');
  assert.ok(interruptIndex>=0,'settle must interrupt the running thread');
  assert.ok(organizeIndex>=0,'settle must organize the thread');assert.ok(interruptIndex<organizeIndex);
  const entry=(await f.state()).threads[0];
  assert.equal(entry.thread.activeRunId,null);assert.equal(entry.recentRuns.find(x => x.runId==='run-1')?.status,'interrupted');
  assert.equal(entry.thread.settled,true);assert.equal(h.state().kind,'ended');
});

test('a settle that T3 did not answer is told from one that it refused',async t => {
  const f=await fixture(t);const h=await f.live(),exec=f.ctx.exec;
  f.env.FAKE_T3_FAIL='t3_thread_organize';f.env.FAKE_T3_ERROR='t3-bridge: conflict';
  await assert.rejects(h.settle('requested'),error => !(error instanceof SettleUnfinished) && (error as Error).message==='t3-bridge conflict');
  delete f.env.FAKE_T3_FAIL;
  f.ctx.exec=async (argv,opts) => {const done=await exec(argv,opts);if (argv.includes('t3_thread_organize')) throw new Error('killed at its time limit');return done;};
  await assert.rejects(h.settle('requested'),SettleUnfinished);assert.equal((await f.state()).threads[0].thread.settled,true);
  f.ctx.exec=exec;assert.deepEqual(await h.settle('requested'),{branch:'observed-branch',workspaceKept:true});
});

test('runtime_mode_escalation_denied surfaces as that error code',async t => {
  const f=await fixture(t);const h=await f.live();await f.update(s => {s.escalationDenied=true;});
  await assert.rejects(h.send(input(),'start'),{message:'runtime_mode_escalation_denied'});
});

test('exec failure surfaces the exit code and only an allowlisted machine code, never stderr text',async t => {
  const f=await fixture(t);const h=await f.live();f.env.FAKE_T3_FAIL='t3_thread_send';
  await assert.rejects(h.send(input(),'start'),error => {assert.equal((error as Error & {exitCode:number}).exitCode,1);assert.equal((error as Error).message,'t3-bridge server_down');return true;});
});

test('a nonzero bridge exit quoting the prompt never puts that prose in the thrown error or a failed launch',async t => {
  const f=await fixture(t);const b=await f.backend();
  f.env.FAKE_T3_FAIL='t3_thread_launch';f.env.FAKE_T3_ERROR='invalid request: private prompt prose about the merger\nsecond private line';
  await assert.rejects(b.launch(spec(),f.hooks),error => {
    assert.equal((error as Error & {exitCode:number}).exitCode,1);
    assert.equal((error as Error).message,'t3-bridge failed');
    assert.ok(!JSON.stringify({message:(error as Error).message,stack:(error as Error).stack}).includes('private'));
    return true;
  });
});


test('omitted runtime_modes offers the live provider modes and a default auto preset can launch',async t => {
  const f=await fixture(t);delete f.config.presets.good.runtime_modes;
  await f.update(s => {s.models[0].runtimeModes=['auto'];});
  const b=await f.backend();assert.deepEqual((await b.capabilities()).permissionModes,['auto']);
  await b.launch(spec({permissionMode:'auto'}),f.hooks);
});

test('turn replay follows timeline pages and emits historical terminal runs once in ordinal order',async t => {
  const f=await fixture(t);
  await f.update(s => {const e=s.threads[0];e.thread.status='completed';e.thread.activeRunId=null;e.thread.latestRunId='run-2';
    e.recentRuns=[{runId:'run-2',ordinal:2,status:'completed',completedAt:time},{runId:'run-1',ordinal:1,status:'completed',completedAt:time}];
    e.items=Array.from({length:65},(_,i) => ({itemId:`item-${i}`,position:i+1,runId:i<55?'run-1':'run-2',createdBy:'agent',type:'assistant',text:`text-${i}`}));
  });
  const h=await f.live();const it=h.turns()[Symbol.asyncIterator]();
  for (const [id,text] of [['run-1','text-54'],['run-2','text-64']]) {const item=await it.next();assert.equal(item.value?.event.type,'turn_finished');if (item.value?.event.type!=='turn_finished') throw new Error('missing terminal run');assert.equal(item.value.event.turnId,id);assert.equal(item.value.event.finalText,text);}
  await it.return?.();
  const reads=(await f.calls()).filter(x => x[3]==='t3_thread_read').map(x => JSON.parse(x[5]));assert.ok(reads.some(x => x.afterPosition===50));
});


test('path-resolved projects remain discoverable after backend recreation with a partial project map',async t => {
  const f=await fixture(t);f.config.projects={other:{project_id:'other-project'}};
  await f.update(s => {s.threads=[];});
  const first=await f.backend();const h=await first.launch(spec(),f.hooks);
  const restarted=await f.backend();assert.equal((await restarted.findByTag('vl-job_test'))?.id,h.ref.id);
});

test('exec rejection cannot expose argv bodies in an exception',async t => {
  const f=await fixture(t);const h=await f.live();
  f.ctx.exec=async () => {throw new Error('Command failed: prompt-private-body Bearer raw-secret');};
  await assert.rejects(h.send(input(),'start'),{message:'t3-bridge execution_failed'});
});

for (const how of ['cancel', 'settle'] as const) for (const stopKind of ['crash', 'stop'] as const) {
  test(`t3 launch ended by ${how} during t3_thread_launch, then launcher ${stopKind === 'crash' ? 'crashes' : 'stops'}: restarted launcher settles late thread even after an empty look`, async t => {
    const f = await fixture(t);
    await f.update(s => { s.threads = []; });
    const execOrig = f.ctx.exec;
    let inLaunch!: () => void, releaseLaunch!: () => void, launchDone!: () => void;
    const launchEntered = new Promise<void>(r => { inLaunch = r; });
    const launchRelease = new Promise<void>(r => { releaseLaunch = r; });
    const launchFinished = new Promise<void>(r => { launchDone = r; });
    f.ctx.exec = async (argv, opts) => {
      if (argv.includes('t3_thread_launch')) {
        inLaunch();
        await launchRelease;
        try { return await execOrig(argv, opts); } finally { launchDone(); }
      }
      return execOrig(argv, opts);
    };
    const h = await daemonHarness(t, { cfg: {
      backends: [{ id: 't3', module: 'unused', config: {} }],
      projects: { repo: { repo_root: '/repo', base_ref: 'master' } },
      policies: { default: { backends: ['t3'], permission_modes: ['ask'], projects: ['repo'], max_sessions: 3, max_open_sessions: 5, launches_per_hour: 30 } },
    } });
    f.ctx.now = () => new Date(h.clock.now());
    f.ctx.sleep = (ms, signal) => h.clock.sleep(ms, signal);
    const startWithT3 = async () => h.restart({ backends: new Map([['t3', await f.backend()]]) });
    await startWithT3();
    const d = launchDelivery(h.clock.now(), { backend: 't3', preset: 'good' });
    const jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id;
    await h.push('delivery', d);
    await launchEntered;
    const ctrl = message(thread, REQUESTER, how);
    if (how === 'settle') ctrl.message.metadata = { 'launch.control': 'settle' };
    else Object.assign(ctrl.message, { kind: 'job_status', job_status: { job_id: jobId, sequence: 1, state: 'cancelled' } });
    await h.push('delivery', ctrl);
    const wanted = how === 'cancel' ? 'cancelled' : 'succeeded';
    await until(() => {
      if (how === 'settle' && !h.statuses(jobId).some(s => s.state === wanted)) h.clock.advance(5000);
      return h.statuses(jobId).some(s => s.state === wanted);
    }, 't3 job ended during t3_thread_launch');
    assert.equal(h.inspect(l => l.job(jobId)!.sessionRef), null);
    assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), true);
    if (stopKind === 'stop') await h.daemon.stop();
    // Restart before t3_thread_launch finishes: first retryPending look finds no thread yet.
    f.ctx.exec = execOrig;
    await startWithT3();
    h.clock.advance(30_000); await f.quiet(60);
    assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), true, 'mark kept after first empty look');
    // Now T3 finishes creating the thread.
    releaseLaunch();
    await launchFinished; await f.quiet(0); // What the launch does behind its answer.
    assert.equal((await f.state()).threads.length, 1, 't3 thread created');
    for (let n = 0; n < 10 && h.inspect(l => l.job(jobId)!.reattachPending); n++) { h.clock.advance(30_000); await f.quiet(60); }
    assert.equal((await f.state()).threads[0].thread.settled, true, 't3 thread settled after restart');
    assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), false, 'mark cleared once settled');
  });
}

for (const how of ['cancel', 'settle'] as const) {
  test(`t3 launch ended by ${how} before t3_thread_launch aborts cleanly, never calls t3_thread_launch, and clears pending mark`, async t => {
    const f = await fixture(t);
    await f.update(s => { s.threads = []; });
    const execOrig = f.ctx.exec;
    let inT3Launch = false, inModels!: () => void, modelsAborted = false;
    const modelsEntered = new Promise<void>(r => { inModels = r; });
    const h = await daemonHarness(t, { cfg: {
      backends: [{ id: 't3', module: 'unused', config: {} }],
      projects: { repo: { repo_root: '/repo', base_ref: 'master' } },
      policies: { default: { backends: ['t3'], permission_modes: ['ask'], projects: ['repo'], max_sessions: 3, max_open_sessions: 5, launches_per_hour: 30 } },
    } });
    f.ctx.now = () => new Date(h.clock.now());
    f.ctx.sleep = (ms, signal) => h.clock.sleep(ms, signal);
    f.ctx.exec = async (argv, opts) => {
      if (inT3Launch && argv.includes('models')) {
        inT3Launch = false;
        inModels();
        return new Promise((_res, rej) => {
          if (opts.signal?.aborted) { modelsAborted = true; rej(new Error('aborted')); return; }
          opts.signal?.addEventListener('abort', () => { modelsAborted = true; rej(new Error('aborted')); }, { once: true });
        });
      }
      return execOrig(argv, opts);
    };
    const b = await f.backend();
    const origLaunch = b.launch.bind(b);
    b.launch = (spec, hooks, signal) => { inT3Launch = true; return origLaunch(spec, hooks, signal); };
    await h.restart({ backends: new Map([['t3', b]]) });
    const d = launchDelivery(h.clock.now(), { backend: 't3', preset: 'good' });
    const jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id;
    await h.push('delivery', d);
    await modelsEntered;
    const ctrl = message(thread, REQUESTER, how);
    if (how === 'settle') ctrl.message.metadata = { 'launch.control': 'settle' };
    else Object.assign(ctrl.message, { kind: 'job_status', job_status: { job_id: jobId, sequence: 1, state: 'cancelled' } });
    await h.push('delivery', ctrl);
    const wanted = how === 'cancel' ? 'cancelled' : 'succeeded';
    await until(() => h.statuses(jobId).some(s => s.state === wanted), 't3 job ended during models');
    await until(() => modelsAborted, 'models aborted by launch signal');
    await until(() => !h.inspect(l => l.job(jobId)!.reattachPending), 'pending mark cleared once backend confirms no session');
    await f.quiet(60);
    assert.equal((await f.calls()).filter(c => c[3] === 't3_thread_launch').length, 0, 'no t3_thread_launch behind recorded end');
    assert.equal((await f.state()).threads.length, 0);
  });

  test(`t3 launch ended by ${how} while t3_thread_launch is in flight does not abort the bridge, waits for threadId, and settles the thread`, async t => {
    const f = await fixture(t);
    await f.update(s => { s.threads = []; });
    const execOrig = f.ctx.exec;
    let inLaunch!: () => void, releaseLaunch!: () => void, launchSawSignal = false, readSawSignal = false;
    const launchEntered = new Promise<void>(r => { inLaunch = r; });
    const launchRelease = new Promise<void>(r => { releaseLaunch = r; });
    f.ctx.exec = async (argv, opts) => {
      if (argv.includes('t3_thread_launch')) {
        if (opts.signal) launchSawSignal = true;
        inLaunch();
        await launchRelease;
      }
      if (argv.includes('t3_thread_read') && opts.signal) readSawSignal = true;
      return execOrig(argv, opts);
    };
    const h = await daemonHarness(t, { cfg: {
      backends: [{ id: 't3', module: 'unused', config: {} }],
      projects: { repo: { repo_root: '/repo', base_ref: 'master' } },
      policies: { default: { backends: ['t3'], permission_modes: ['ask'], projects: ['repo'], max_sessions: 3, max_open_sessions: 5, launches_per_hour: 30 } },
    } });
    f.ctx.now = () => new Date(h.clock.now());
    f.ctx.sleep = (ms, signal) => h.clock.sleep(ms, signal);
    await h.restart({ backends: new Map([['t3', await f.backend()]]) });
    const d = launchDelivery(h.clock.now(), { backend: 't3', preset: 'good' });
    const jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id;
    await h.push('delivery', d);
    await launchEntered;
    const ctrl = message(thread, REQUESTER, how);
    if (how === 'settle') ctrl.message.metadata = { 'launch.control': 'settle' };
    else Object.assign(ctrl.message, { kind: 'job_status', job_status: { job_id: jobId, sequence: 1, state: 'cancelled' } });
    await h.push('delivery', ctrl);
    const wanted = how === 'cancel' ? 'cancelled' : 'succeeded';
    await until(() => {
      if (how === 'settle' && !h.statuses(jobId).some(s => s.state === wanted)) h.clock.advance(5000);
      return h.statuses(jobId).some(s => s.state === wanted);
    }, 't3 job ended during t3_thread_launch');
    releaseLaunch();
    await until(() => !h.inspect(l => l.job(jobId)!.reattachPending), 'late handle settled and mark cleared');
    assert.equal(launchSawSignal, false, 't3_thread_launch must not receive abort signal');
    assert.equal(readSawSignal, false, 't3_thread_read after launch must not receive abort signal');
    assert.equal((await f.state()).threads[0].thread.settled, true, 't3 thread settled with returned threadId');
  });
}

test('settle while t3_thread_launch is in flight waits up to 20s and posts a first turn that finished before read', async t => {
  const f = await fixture(t);
  await f.update(s => { s.threads = []; });
  const execOrig = f.ctx.exec;
  let inLaunch!: () => void, releaseLaunch!: () => void;
  const launchEntered = new Promise<void>(r => { inLaunch = r; });
  const launchRelease = new Promise<void>(r => { releaseLaunch = r; });
  f.ctx.exec = async (argv, opts) => {
    if (argv.includes('t3_thread_launch')) {
      inLaunch();
      await launchRelease;
      const res = await execOrig(argv, opts);
      // Mark the first run completed with final text before t3_thread_read runs.
      await f.update(s => {
        const e = s.threads[0];
        e.thread.status = 'completed'; e.thread.activeRunId = null;
        e.recentRuns[0].status = 'completed'; e.recentRuns[0].completedAt = time;
        e.items.push({ itemId: 'item-1', position: 1, runId: 'run-1', createdBy: 'agent', type: 'assistant_message', text: 't3 first turn reply' });
      });
      return res;
    }
    return execOrig(argv, opts);
  };
  const h = await daemonHarness(t, { cfg: {
    backends: [{ id: 't3', module: 'unused', config: {} }],
    projects: { repo: { repo_root: '/repo', base_ref: 'master' } },
    policies: { default: { backends: ['t3'], permission_modes: ['ask'], projects: ['repo'], max_sessions: 3, max_open_sessions: 5, launches_per_hour: 30 } },
  } });
  f.ctx.now = () => new Date(h.clock.now());
  f.ctx.sleep = (ms, signal) => h.clock.sleep(ms, signal);
  await h.restart({ backends: new Map([['t3', await f.backend()]]) });
  const d = launchDelivery(h.clock.now(), { backend: 't3', preset: 'good' });
  const jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id;
  await h.push('delivery', d);
  await launchEntered;
  const ctrl = message(thread, REQUESTER, 'settle');
  ctrl.message.metadata = { 'launch.control': 'settle' };
  await h.push('delivery', ctrl);
  await f.quiet(40);
  assert.equal(h.statuses(jobId).some(s => s.state === 'succeeded'), false, 'settle waits while t3_thread_launch is in flight');
  releaseLaunch();
  for (let n = 0; n < 20 && !h.statuses(jobId).some(s => s.state === 'succeeded'); n++) { h.clock.advance(1000); await f.quiet(40); }
  const terminal = h.statuses(jobId).find(s => s.state === 'succeeded');
  assert.ok(terminal, 't3 job ended as succeeded');
  assert.equal((terminal.output as Record<string, unknown>).turns, 1, 'first turn posted');
  assert.deepEqual(h.replies(thread).map(r => r.content.text), ['t3 first turn reply']);
  assert.equal((await f.state()).threads[0].thread.settled, true);
});

for (const stopKind of ['crash', 'stop'] as const) {
  test(`t3 settle during t3_thread_launch + ${stopKind} during 20s wait ends soon on first empty look, keeps pending mark, and settles late thread without readopting`, async t => {
    const f = await fixture(t);
    await f.update(s => { s.threads = []; });
    const execOrig = f.ctx.exec;
    let inLaunch!: () => void, releaseLaunch!: () => void, b1Dead = false;
    let spawnRemote!: () => Promise<void>;
    const launchEntered = new Promise<void>(r => { inLaunch = r; });
    const launchRelease = new Promise<void>(r => { releaseLaunch = r; });
    t.after(() => { b1Dead = true; releaseLaunch(); });
    const h = await daemonHarness(t, { cfg: {
      backends: [{ id: 't3', module: 'unused', config: {} }],
      projects: { repo: { repo_root: '/repo', base_ref: 'master' } },
      policies: { default: { backends: ['t3'], permission_modes: ['ask'], projects: ['repo'], max_sessions: 3, max_open_sessions: 5, launches_per_hour: 30 } },
    } });
    f.ctx.now = () => new Date(h.clock.now());
    f.ctx.sleep = (ms, signal) => h.clock.sleep(ms, signal);
    f.ctx.exec = async (argv, opts) => {
      if (b1Dead) throw new Error('killed');
      if (argv.includes('t3_thread_launch')) {
        const savedArgv = [...argv];
        spawnRemote = async () => { await execOrig(savedArgv, { timeoutMs: 10_000 }); };
        inLaunch();
        await launchRelease;
        throw new Error('killed');
      }
      return execOrig(argv, opts);
    };
    await h.restart({ backends: new Map([['t3', await f.backend()]]) });
    const d = launchDelivery(h.clock.now(), { backend: 't3', preset: 'good' });
    const jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id;
    await h.push('delivery', d);
    await launchEntered;
    const ctrl = message(thread, REQUESTER, 'settle');
    ctrl.message.metadata = { 'launch.control': 'settle' };
    await h.push('delivery', ctrl);
    await f.quiet(40);
    // Still launching in the 20s settle wait.
    assert.equal(h.inspect(l => l.job(jobId)!.state), 'launching');
    if (stopKind === 'stop') await h.daemon.stop();
    b1Dead = true; h.daemon.crash(); releaseLaunch();
    await f.quiet(30);
    // Restart before the remote thread appears in t3_thread_list.
    f.ctx.exec = execOrig;
    await h.restart({ backends: new Map([['t3', await f.backend()]]) });
    await until(() => h.statuses(jobId).some(s => ['succeeded', 'failed', 'cancelled'].includes(s.state)), 'the result soon after the restart');
    // First empty look ends the job immediately with what settle asked for, NOT after 5 minutes.
    const terminals = h.statuses(jobId).filter(s => ['succeeded', 'failed', 'cancelled'].includes(s.state));
    assert.deepEqual(terminals.map(s => s.state), ['succeeded'], 'requester gets one result soon after restart');
    assert.equal((terminals[0].output as Record<string, unknown>).ended, 'settled');
    assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), true, 'pending mark stays as miss 1');
    // Now the remote thread appears within the 5-minute window: it is settled and never readopted.
    await spawnRemote();
    for (let n = 0; n < 10 && h.inspect(l => l.job(jobId)!.reattachPending); n++) { h.clock.advance(30_000); await f.quiet(40); }
    assert.equal((await f.state()).threads[0]?.thread.settled, true, 'late T3 thread settled');
    assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), false, 'mark cleared once settled');
    assert.equal(h.statuses(jobId).filter(s => ['succeeded', 'failed', 'cancelled'].includes(s.state)).length, 1, 'still exactly one terminal result');
    assert.equal(h.statuses(jobId).some(s => s.state === 'running'), false, 'never readopted after result went out');
  });
}

test('t3 settle during t3_thread_launch + restart during 20s wait after turn 1 completes keeps turn 1 text, while a pre-prompt settle ends immediately without waiting', async t => {
  // 1. Prompt went out and turn 1 finished before restart -> restarted launcher reads and posts turn 1 text.
  {
    const f = await fixture(t);
    await f.update(s => { s.threads = []; });
    const execOrig = f.ctx.exec;
    let inLaunch!: () => void, releaseLaunch!: () => void, b1Dead = false;
    const launchEntered = new Promise<void>(r => { inLaunch = r; });
    const launchRelease = new Promise<void>(r => { releaseLaunch = r; });
    t.after(() => { b1Dead = true; releaseLaunch(); });
    const h = await daemonHarness(t, { cfg: {
      backends: [{ id: 't3', module: 'unused', config: {} }],
      projects: { repo: { repo_root: '/repo', base_ref: 'master' } },
      policies: { default: { backends: ['t3'], permission_modes: ['ask'], projects: ['repo'], max_sessions: 3, max_open_sessions: 5, launches_per_hour: 30 } },
    } });
    f.ctx.now = () => new Date(h.clock.now());
    f.ctx.sleep = (ms, signal) => h.clock.sleep(ms, signal);
    f.ctx.exec = async (argv, opts) => {
      if (b1Dead) throw new Error('killed');
      if (argv.includes('t3_thread_launch')) {
        await execOrig(argv, { timeoutMs: 10_000 });
        await f.update(s => {
          const e = s.threads[0];
          e.thread.status = 'completed'; e.thread.activeRunId = null;
          e.recentRuns[0].status = 'completed'; e.recentRuns[0].completedAt = time;
          e.items.push({ itemId: 'item-1', position: 1, runId: 'run-1', createdBy: 'agent', type: 'assistant_message', text: 'important finished turn 1' });
        });
        inLaunch();
        await launchRelease;
        throw new Error('killed');
      }
      return execOrig(argv, opts);
    };
    await h.restart({ backends: new Map([['t3', await f.backend()]]) });
    const d = launchDelivery(h.clock.now(), { backend: 't3', preset: 'good' });
    const jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id;
    await h.push('delivery', d); await launchEntered;
    const ctrl = message(thread, REQUESTER, 'settle');
    ctrl.message.metadata = { 'launch.control': 'settle' };
    await h.push('delivery', ctrl); await f.quiet(40);
    assert.equal(h.inspect(l => l.kv(`lane:${jobId}`).get('awaitingTurn')), '1', 'awaitingTurn persisted with ending');
    b1Dead = true; h.daemon.crash(); releaseLaunch(); await f.quiet(30);
    f.ctx.exec = execOrig;
    await h.restart({ backends: new Map([['t3', await f.backend()]]) });
    for (let n = 0; n < 20 && !h.statuses(jobId).some(s => s.state === 'succeeded'); n++) { h.clock.advance(1000); await f.quiet(30); }
    const terminal = h.statuses(jobId).find(s => s.state === 'succeeded');
    assert.ok(terminal, 'job ended as succeeded');
    assert.equal((terminal.output as Record<string, unknown>).turns, 1, 'turn 1 counted');
    assert.deepEqual(h.replies(thread).map(r => r.content.text), ['important finished turn 1']);
  }
  // 2. Launch whose prompt never went out (held in models --json) ends immediately without waiting or persisting awaitingTurn.
  {
    const f = await fixture(t);
    await f.update(s => { s.threads = []; });
    const execOrig = f.ctx.exec;
    let inT3Launch = false, inModels!: () => void;
    const modelsEntered = new Promise<void>(r => { inModels = r; });
    const h = await daemonHarness(t, { cfg: {
      backends: [{ id: 't3', module: 'unused', config: {} }],
      projects: { repo: { repo_root: '/repo', base_ref: 'master' } },
      policies: { default: { backends: ['t3'], permission_modes: ['ask'], projects: ['repo'], max_sessions: 3, max_open_sessions: 5, launches_per_hour: 30 } },
    } });
    f.ctx.now = () => new Date(h.clock.now());
    f.ctx.sleep = (ms, signal) => h.clock.sleep(ms, signal);
    f.ctx.exec = async (argv, opts) => {
      if (inT3Launch && argv.includes('models')) {
        inT3Launch = false; inModels();
        return new Promise((_res, rej) => {
          if (opts.signal?.aborted) { rej(new Error('aborted')); return; }
          opts.signal?.addEventListener('abort', () => rej(new Error('aborted')), { once: true });
        });
      }
      return execOrig(argv, opts);
    };
    const b = await f.backend();
    const origLaunch = b.launch.bind(b);
    b.launch = (spec, hooks, signal) => { inT3Launch = true; return origLaunch(spec, hooks, signal); };
    await h.restart({ backends: new Map([['t3', b]]) });
    const d = launchDelivery(h.clock.now(), { backend: 't3', preset: 'good' });
    const jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id;
    await h.push('delivery', d); await modelsEntered;
    const before = h.clock.now();
    const ctrl = message(thread, REQUESTER, 'settle');
    ctrl.message.metadata = { 'launch.control': 'settle' };
    await h.push('delivery', ctrl);
    await until(() => h.statuses(jobId).some(s => s.state === 'succeeded'), 'pre-prompt settle ends immediately');
    assert.equal(h.clock.now(), before, 'no clock advance needed when prompt never went out');
    assert.equal(h.inspect(l => l.kv(`lane:${jobId}`).get('awaitingTurn')), undefined, 'awaitingTurn not persisted before prompt');
  }
});

test('recoverFailedLaunch re-reads job state after findByTagWithRetry so an expired launch settle wait keeps reattachPending and settles a late T3 thread', async t => {
  const f = await fixture(t);
  await f.update(s => { s.threads = []; });
  const execOrig = f.ctx.exec;
  let inLaunch!: () => void, releaseLaunch!: () => void, listLooks = 0;
  let delayedArgv: string[] | undefined;
  const launchEntered = new Promise<void>(r => { inLaunch = r; });
  const launchRelease = new Promise<void>(r => { releaseLaunch = r; });
  t.after(() => releaseLaunch());
  const h = await daemonHarness(t, { cfg: {
    backends: [{ id: 't3', module: 'unused', config: {} }],
    projects: { repo: { repo_root: '/repo', base_ref: 'master' } },
    policies: { default: { backends: ['t3'], permission_modes: ['ask'], projects: ['repo'], max_sessions: 3, max_open_sessions: 5, launches_per_hour: 30 } },
  } });
  f.ctx.now = () => new Date(h.clock.now());
  f.ctx.sleep = (ms, signal) => h.clock.sleep(ms, signal);
  f.ctx.exec = async (argv, opts) => {
    if (argv.includes('t3_thread_launch')) {
      delayedArgv = [...argv];
      inLaunch();
      await launchRelease;
      return { code: 1, stdout: '', stderr: 'timeout' };
    }
    if (argv.includes('t3_thread_list') && delayedArgv) {
      if (++listLooks >= 6) {
        const saved = delayedArgv; delayedArgv = undefined;
        await execOrig(saved, { timeoutMs: 10_000 });
      }
    }
    return execOrig(argv, opts);
  };
  await h.restart({ backends: new Map([['t3', await f.backend()]]) });
  const d = launchDelivery(h.clock.now(), { backend: 't3', preset: 'good' });
  const jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id;
  await h.push('delivery', d); await launchEntered;
  const ctrl = message(thread, REQUESTER, 'settle');
  ctrl.message.metadata = { 'launch.control': 'settle' };
  await h.push('delivery', ctrl); await f.quiet(40);
  // Launch fails while settle is waiting in its 20 s launch window; thread appears on the 6th list look.
  releaseLaunch();
  for (let i = 0; i < 20; i++) { h.clock.advance(2_000); await f.quiet(40); }
  for (let i = 0; i < 20 && h.inspect(l => l.job(jobId)!.reattachPending); i++) { h.clock.advance(30_000); await f.quiet(40); }
  const after = await f.state();
  const job = h.inspect(l => l.job(jobId)!);
  assert.equal(delayedArgv, undefined, `late thread must be discovered (listLooks=${listLooks}, reattachPending=${job.reattachPending})`);
  assert.equal(after.threads[0]?.thread.settled, true, 'late T3 thread settled');
  assert.equal(job.reattachPending, false);
});

test('Windows .cmd bridge refusal maps T3 send size refusal to input_too_large with way-out text, stops lane retries, and passes launch/interrupt/settle refusals through', async t => {
  const f=await fixture(t);
  const binDir=await mkdtemp(join(tmpdir(),'vl-t3-win-')); t.after(() => removeTree(binDir));
  const shim=join(binDir,'t3-bridge.cmd'); await writeFile(shim,'@echo off\r\n');
  await f.update(s => { s.threads[0].thread.status='idle'; s.threads[0].thread.activeRunId=null; });
  const originalExec=f.ctx.exec;
  let spawned=0, sendSpawns=0;
  f.config.bridge_bin=shim;
  f.ctx.exec=async (argv,opts) => {
    const platform=Object.getOwnPropertyDescriptor(process,'platform')!;
    Object.defineProperty(process,'platform',{...platform,value:'win32'});
    try { commandInvocation(argv,{PATH:binDir,PATHEXT:'.COM;.EXE;.BAT;.CMD',SystemRoot:'C:\\Windows'},binDir); }
    finally { Object.defineProperty(process,'platform',platform); }
    spawned++;
    if (argv.includes('t3_thread_send')) sendSpawns++;
    return originalExec([fileURLToPath(new URL('../fixtures/fake-t3-bridge.mjs',import.meta.url)),...argv.slice(1)],opts);
  };
  const b=await f.backend();
  const winPlatform=Object.getOwnPropertyDescriptor(process,'platform')!;
  Object.defineProperty(process,'platform',{...winPlatform,value:'win32'});
  let winCaps;
  try { winCaps=await b.capabilities(); }
  finally { Object.defineProperty(process,'platform',winPlatform); }
  assert.equal(winCaps.maxInputBytes,4_000);
  const h=await f.live();
  const beforeSend=spawned;
  // Under 4,000 bytes (within win32 maxInputBytes and 12,000 JSON chars), but over 8,000 chars after cmd.exe double-quoting of spaces/quotes.
  const prose='secret "a" '.repeat(300); // 3,300 bytes
  assert.ok(Buffer.byteLength(prose,'utf8') < 4_000);
  await assert.rejects(h.send(input(prose),'start'), (err: unknown) => {
    assert.ok(err instanceof Error);
    assert.equal(err.message,'input_too_large');
    assert.ok(err.cause instanceof CommandRefusedError && err.cause.reason==='too_long');
    assert.match(err.cause.message,/too long for the batch file t3-bridge\.cmd.*Use a native \.exe/);
    assert.ok(!err.cause.message.includes('secret'));
    return true;
  });
  assert.equal(spawned,beforeSend,'no process may start on a refused send');

  // Through a real SessionLane: an oversized 3,300-byte heavily quoted input fails once with the fixed text in receipt and log and is never retried,
  // a 5,000-byte ordinary prose message chunks at 4,000 bytes and dispatches part 1 cleanly, and a batch of two smaller inputs that together exceed 8,000 quoted chars is split and sent.
  const ledger=openLedger(':memory:',f.clock); t.after(() => ledger.close());
  const log=memoryLog();
  const outbox=createOutbox({
    ledger, clock:f.clock, log,
    hub:{
      send:async () => { throw new Error('not dispatched'); },
      receipt:async () => {},
    },
  });
  const jobs=createJobReporter({ledger,outbox});
  ledger.createJob({
    jobId:'job_t3win', threadId:'thr_1', launchMessageId:'msg_launch', requester:'req', policyKey:'default',
    backend:'t3', preset:'good', permissionMode:'ask', project:'repo', title:'win test', tag:'vl-job_t3win',
    state:'running', sessionRef:h.ref, sessionKind:'idle', turnCursor:null, branch:'launch/job_t3win', workspace:'/repo',
    lastActivityAt:f.clock.now(), parkedAt:null, deadlineAt:f.clock.now()+3_600_000, createdAt:f.clock.now(),
    input:{backend:'t3',project:'repo',preset:'good',permission_mode:'ask'},
  });
  const lane=createLane(ledger.job('job_t3win')!,{
    ledger, outbox, jobs, clock:f.clock, log, self:'launcher',
    caps:winCaps,
    dir:{name:id => id, isOperator:() => false, operatorPeerId:() => undefined},
    hub:{fetchBlob:async () => new Uint8Array(), putBlob:async () => { throw new Error('no blob'); }},
    uploads:createUploadGate(),
    deliver:async () => ({pushed:false}), onActivity() {}, onEnded() {},
  });
  t.after(() => lane.stop());
  lane.attach(h);
  await new Promise(r => setImmediate(r));
  const sendsBeforeLane=sendSpawns;
  const d=threadDelivery('thr_1','req',prose,'wake');
  await lane.handleMessage(d);
  const receipts=() => ledger.pendingOutbox(100,f.clock.now()).filter(r => r.kind==='receipt').map(r => r.payload as ReceiptBody);
  assert.equal(sendSpawns,sendsBeforeLane,'refused message must never spawn the bridge');
  assert.equal(receipts().length,1);
  assert.equal(receipts()[0].delivery_id,d.delivery_id);
  assert.equal(receipts()[0].state,'failed');
  assert.match(receipts()[0].note ?? '',/^input_too_large: The command with its quoting is too long for the batch file t3-bridge\.cmd\. Use a native \.exe/);
  assert.ok(!(receipts()[0].note ?? '').includes('secret'));
  assert.match(log.text(),/too long for the batch file t3-bridge\.cmd.*Use a native \.exe/);
  assert.ok(!log.text().includes('secret'));
  // Advancing the clock never retries the refused message.
  f.clock.advance(120_000);
  await new Promise(r => setImmediate(r));
  assert.equal(sendSpawns,sendsBeforeLane);
  // A 5,000-byte ordinary prose message chunks under the 4,000-byte win32 cap and dispatches part 1 cleanly instead of hitting the 8,000-char .cmd limit.
  const ordinary='The launcher forwards messages from the requester to the running session and waits for the turn to finish. '.repeat(50);
  assert.ok(Buffer.byteLength(ordinary,'utf8') > 5_000);
  const longOk=threadDelivery('thr_1','req',ordinary,'wake');
  await lane.handleMessage(longOk);
  assert.equal(sendSpawns,sendsBeforeLane+1);
  assert.equal(receipts().some(r => r.delivery_id===longOk.delivery_id && r.state==='failed'),false);

  // Two smaller messages (< 4,000 bytes together, so flushed as one batch) that exceed 8,000 quoted chars together are split and sent individually.
  const half='a "b" '.repeat(220); // 1,320 bytes (~4,400 quoted chars each; ~8,800 together > 8,000)
  assert.ok(Buffer.byteLength(half,'utf8') * 2 < 4_000);
  await f.update(s => { s.threads[0].thread.status='running'; s.threads[0].thread.activeRunId='run-2'; });
  await h.activity(); // updates handle state to turn_running
  ledger.updateJob('job_t3win',{sessionKind:'turn_running'});
  const b1=threadDelivery('thr_1','req',half,'wake_idle'), b2=threadDelivery('thr_1','req',half,'wake_idle');
  await lane.handleMessage(b1);
  await lane.handleMessage(b2);
  const sendsBeforeSplit=(await f.calls()).filter(x => x[3]==='t3_thread_send').length;
  // Transition idle to flush both as one batch, which exceeds 8,000 quoted chars and splits so b1 sends alone while b2 stays buffered.
  await lane.stop();
  await f.update(s => { s.threads[0].thread.status='idle'; s.threads[0].thread.activeRunId=null; });
  await h.activity();
  ledger.updateJob('job_t3win',{sessionKind:'idle'});
  ledger.kv('lane:job_t3win').set('awaitingTurn','0');
  const lane2=createLane(ledger.job('job_t3win')!,{
    ledger, outbox, jobs, clock:f.clock, log, self:'launcher',
    caps:winCaps,
    dir:{name:id => id, isOperator:() => false, operatorPeerId:() => undefined},
    hub:{fetchBlob:async () => new Uint8Array(), putBlob:async () => { throw new Error('no blob'); }},
    uploads:createUploadGate(),
    deliver:async () => ({pushed:false}), onActivity() {}, onEnded() {},
  });
  t.after(() => lane2.stop());
  lane2.attach(h);
  for (let i=0;i<100 && !ledger.inputs('job_t3win',['sent']).some(r => r.deliveryId===b1.delivery_id);i++) await new Promise(r => setTimeout(r,10));
  const sendsAfterSplit=(await f.calls()).filter(x => x[3]==='t3_thread_send').length;
  assert.equal(sendsAfterSplit,sendsBeforeSplit+1,'first item of split batch must dispatch alone');
  assert.equal(ledger.inputs('job_t3win',['sent']).some(r => r.deliveryId===b1.delivery_id),true);
  assert.equal(ledger.inputs('job_t3win',['buffered']).some(r => r.deliveryId===b2.delivery_id),true);
  assert.equal(receipts().some(r => r.delivery_id===b1.delivery_id || r.delivery_id===b2.delivery_id),false,'split batch items must not be failed');
  await lane2.stop();

  // A refused launch started nothing. Interrupt and settle pass CommandRefusedError directly (settle does not wrap it in SettleUnfinished).
  await assert.rejects(b.launch(spec({prompt:prose}),f.hooks),
    (err: unknown) => err instanceof LaunchNotStarted && /t3-bridge\.cmd/.test(err.message) && !err.message.includes('secret'));
  await assert.rejects(h.interrupt(prose),
    (err: unknown) => err instanceof CommandRefusedError && err.reason==='too_long' && /t3-bridge\.cmd/.test(err.message));
  const longThread=await b.reattach({...h.ref,id:'existing'},f.hooks);
  assert.equal(longThread.found,'live');
  const prevExec=f.ctx.exec;
  f.ctx.exec=async (argv,opts) => {
    if (argv.includes('t3_thread_organize')) throw new CommandRefusedError('too_long','The command with its quoting is too long for the batch file t3-bridge.cmd. Use a native .exe, or node.exe with the path of the script.');
    return prevExec(argv,opts);
  };
  await assert.rejects(longThread.handle.settle('requested'),
    (err: unknown) => err instanceof CommandRefusedError && !(err instanceof SettleUnfinished));
  // If t3_thread_send succeeded and only the follow-up read throws CommandRefusedError, send must NOT misreport input_too_large.
  f.ctx.exec=async (argv,opts) => {
    if (argv.includes('t3_thread_read')) throw new CommandRefusedError('too_long','The command with its quoting is too long for the batch file t3-bridge.cmd. Use a native .exe, or node.exe with the path of the script.');
    return prevExec(argv,opts);
  };
  await assert.rejects(h.send(input('short ok'),'start'), (err: unknown) => err instanceof CommandRefusedError && err.message !== 'input_too_large');
});

const REFUSAL='The command with its quoting is too long for the batch file t3-bridge.cmd. Use a native .exe, or node.exe with the path of the script.';
test('a T3 launch that the batch file refuses fails its job at once, with the reason, and nobody searches for a thread', async t => {
  const f=await fixture(t); await f.update(s => { s.threads=[]; });
  const h=await daemonHarness(t,{cfg:{backends:[{id:'t3',module:'unused',config:{}}],projects:{repo:{repo_root:'/repo',base_ref:'master'}},
    policies:{default:{backends:['t3'],permission_modes:['ask'],projects:['repo'],max_sessions:3,max_open_sessions:5,launches_per_hour:30}}}});
  const exec=f.ctx.exec; let lists=0; f.ctx.now=() => new Date(h.clock.now()); f.ctx.sleep=(ms,signal) => h.clock.sleep(ms,signal);
  f.ctx.exec=async (argv,opts) => { if (argv.includes('t3_thread_launch')) throw new CommandRefusedError('too_long',REFUSAL); if (argv.includes('t3_thread_list')) lists++; return exec(argv,opts); };
  await h.restart({backends:new Map([['t3',await f.backend()]])});
  const d=launchDelivery(h.clock.now(),{backend:'t3',preset:'good'}), jobId=d.message.metadata['vecnet.job_id'] as string; await h.push('delivery',d);
  await until(() => h.statuses(jobId).length===2,'the end of the job');
  assert.deepEqual([h.statuses(jobId)[1].state,h.statuses(jobId)[1].output],['failed',{error:'backend_error',reason:REFUSAL}]);
  assert.equal(h.inspect(l => l.job(jobId)!.reattachPending),false); assert.equal(h.inspect(l => l.kv('launch-failure').get(jobId)),undefined); assert.equal(lists,0);
});
test('a T3 launch whose earlier step the batch file refuses fails its job at once, with the reason, and nobody searches for a thread', async t => {
  const steps: string[]=[];
  for (let nth=1; ; nth++) { // Refuses the nth look at the models or projects behind the acceptance of the job, once.
    const f=await fixture(t); await f.update(s => { s.threads=[]; }); f.config.projects=undefined;
    const h=await daemonHarness(t,{cfg:{backends:[{id:'t3',module:'unused',config:{}}],projects:{repo:{repo_root:'/repo',base_ref:'master'}},
      policies:{default:{backends:['t3'],permission_modes:['ask'],projects:['repo'],max_sessions:3,max_open_sessions:5,launches_per_hour:30}}}});
    const exec=f.ctx.exec; let looks=-Infinity, lists=0, refused: string | undefined; f.ctx.now=() => new Date(h.clock.now()); f.ctx.sleep=(ms,signal) => h.clock.sleep(ms,signal);
    f.ctx.exec=async (argv,opts) => {
      if (argv.includes('t3_thread_list')) lists++;
      const step=argv.find(x => x==='models' || x==='projects'); if (step && ++looks===nth) { refused=step; throw new CommandRefusedError('too_long',REFUSAL); }
      return exec(argv,opts);
    };
    await h.restart({backends:new Map([['t3',await f.backend()]])}); looks=0;
    const d=launchDelivery(h.clock.now(),{backend:'t3',preset:'good'}), jobId=d.message.metadata['vecnet.job_id'] as string; await h.push('delivery',d);
    await until(() => h.statuses(jobId).length===2,'the start or the end of the job'); const last=h.statuses(jobId)[1]; if (!refused) { assert.equal(last.state,'running'); break; }
    if (last.state==='running') continue; // The launcher goes on without that look.
    steps.push(refused); assert.deepEqual([last.state,last.output],['failed',{error:'backend_error',reason:REFUSAL}]);
    assert.equal(h.inspect(l => l.job(jobId)!.reattachPending),false); assert.equal(h.inspect(l => l.kv('launch-failure').get(jobId)),undefined); assert.equal(lists,0);
    assert.ok(!(await f.calls()).some(x => x[3]==='t3_thread_launch'));
  }
  assert.deepEqual(steps,['models','models','projects']); // The launcher asks for the capabilities, then the launch itself looks.
});
test('a T3 launch that is aborted while the batch file refuses an earlier step counts as aborted', async t => {
  const f=await fixture(t), exec=f.ctx.exec, stop=new AbortController();
  f.ctx.exec=async (argv,opts) => { if (argv.includes('models')) { stop.abort(); throw new CommandRefusedError('too_long',REFUSAL); } return exec(argv,opts); };
  await assert.rejects((await f.backend()).launch(spec(),f.hooks,stop.signal),LaunchAborted);
});
test('a refusal behind t3_thread_launch does not say that nothing was started: the thread exists', async t => {
  const f=await fixture(t), exec=f.ctx.exec; f.ctx.exec=async (argv,opts) => { if (argv.includes('t3_thread_read')) throw new CommandRefusedError('too_long',REFUSAL); return exec(argv,opts); };
  await assert.rejects((await f.backend()).launch(spec(),f.hooks),CommandRefusedError); assert.ok((await f.calls()).some(x => x[3]==='t3_thread_launch'));
});
test('a T3 launch that is aborted while the batch file refuses it counts as aborted', async t => {
  const f=await fixture(t), exec=f.ctx.exec, stop=new AbortController();
  f.ctx.exec=async (argv,opts) => { if (argv.includes('t3_thread_launch')) { stop.abort(); throw new CommandRefusedError('too_long',REFUSAL); } return exec(argv,opts); };
  await assert.rejects((await f.backend()).launch(spec(),f.hooks,stop.signal),LaunchAborted);
});
test('a T3 launch looks at its signal directly before t3_thread_launch: whichever look finds the abort, no thread is asked for', async t => {
  const f=await fixture(t), exec=f.ctx.exec, b=await f.backend(); let asked=0, n=1;
  // The signal is only looked at by the launch itself.
  f.ctx.exec=(argv,opts) => { if (argv.includes('t3_thread_launch')) asked++; return exec(argv,{...opts,signal:undefined}); };
  for (;; n++) {
    const stop=abortedAt(n); let dispatched=0;
    const launched=await b.launch(spec(),{...f.hooks,onPromptDispatched() { dispatched++; }},stop.signal).catch(error => { assert.ok(error instanceof LaunchAborted); });
    assert.deepEqual([asked,dispatched],launched ? [1,1] : [0,0],`look ${n}`); if (launched) break;
  }
  assert.ok(n>2);
});
for (const how of ['settle','idle clock','cancel'] as const) for (const restart of [false,true]) {
  test(`T3: the first turn ends before launch() returns${restart ? ' and the launcher dies there' : ''}, then ${how} ends the job`, async t => {
    const f=await fixture(t), exec=f.ctx.exec; await f.update(s => { s.threads=[]; });
    const h=await daemonHarness(t,{cfg:{backends:[{id:'t3',module:'unused',config:{}}],projects:{repo:{repo_root:'/repo',base_ref:'master'}},
      policies:{default:{backends:['t3'],permission_modes:['ask'],projects:['repo'],max_sessions:3,max_open_sessions:5,launches_per_hour:30}}}});
    f.ctx.now=() => new Date(h.clock.now()); f.ctx.sleep=(ms,signal) => h.clock.sleep(ms,signal); f.config.poll_ms=250;
    f.ctx.exec=async (argv,opts) => {
      const r=await exec(argv,opts);
      if (argv.includes('t3_thread_launch')) await f.update(s => { const e=s.threads[0]; e.thread.status='completed'; e.thread.activeRunId=null; e.recentRuns[0].status='completed'; e.items=[{itemId:'final',position:1,runId:'run-1',createdBy:'agent',type:'assistant_message',text:'first result'}]; });
      return r;
    };
    assertFirstTurnKept(await endBehindFirstTurn(h,'t3',{make:f.backend,input:{backend:'t3',preset:'good'},turnEnds:async () => {},how,restart,quiet:f.quiet}),how,'first result');
  });
}
