import test from 'node:test';
import type { TestContext } from 'node:test';
import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { CommandRefusedError } from '../../hub-client/src/platform.ts';
import { createHubClient } from '../../hub-client/src/client.ts';
import { HubError } from '../../hub-client/src/errors.ts';
import type { BlobRef } from '../../hub-client/src/ports.ts';
import { fakeClock, memoryLog } from '../../hub-client/testing/fixtures.ts';
import { startFakeHub } from '../../hub-client/testing/fake-hub.ts';
import type { Delivery, SendRequest, ReceiptBody } from '../../hub-client/src/wire.ts';
import { attachmentReferenceErrors } from './attachment-reference.ts';
import { openLedger } from '../src/ledger.ts';
import type { JobRow } from '../src/ledger.ts';
import { createOutbox } from '../src/outbox.ts';
import { createJobReporter } from '../src/jobs.ts';
import { createLane, turnReply } from '../src/session.ts';
import { createUploadGate } from '../src/uploads.ts';
import type { UploadGate } from '../src/uploads.ts';
import type { LaneDeps, SessionLane } from '../src/session.ts';
import { redactText } from '../src/redact.ts';
import { setFlagsFromString } from 'node:v8';
import { runInNewContext } from 'node:vm';
import { SessionKept, SessionRefused, SettleUnfinished } from '../src/backend.ts';
import type { BackendCapabilities, SessionHandle, SessionState, TurnEvent, TurnInput, SendMode, SettleMode } from '../src/backend.ts';
import { threadDelivery } from './fixtures.ts';
import { createFakeBackend } from './fake-backend.ts';
import { gateWrites } from './daemon-harness.ts';

const caps: BackendCapabilities = {steer:true,queue:'launcher',interrupt:true,approvals:'none',questions:'text-only',resume:'transcript',backgroundTasks:'observable',attachments:false,workspace:'backend-worktree',branchName:'settable',permissionModes:['ask'],presets:[]};
const finished = (id = 'turn-1', text = 'done', consumed: string[] = []): Extract<TurnEvent,{type:'turn_finished'}> => ({type:'turn_finished',turnId:id,at:new Date(0).toISOString(),outcome:'completed',finalText:text,consumed});
const tick = async () => { for (let i = 0; i < 20; i++) await new Promise<void>(resolve => setImmediate(resolve)); };
async function setup(t: TestContext, opts: {attach?: boolean; kind?: SessionState['kind']; caps?: Partial<BackendCapabilities>; input?: Partial<JobRow['input']>; uploads?: UploadGate} = {}) {
  const clock = fakeClock(100), log = memoryLog(), ledger = openLedger(':memory:',clock);
  ledger.createJob({jobId:'job_one',threadId:'thr_one',launchMessageId:'msg_launch',requester:'req',policyKey:'req',backend:'fake',preset:'test',permissionMode:'ask',project:'repo',title:'job',input:{backend:'fake',preset:'test',project:'repo',permission_mode:'ask',...opts.input},tag:'vl-job_one',state:opts.attach === false ? 'launching':'running',sessionRef:null,sessionKind:opts.kind ?? 'idle',turnCursor:null,branch:'launch/job_one',workspace:'/repo',lastActivityAt:100,parkedAt:null,deadlineAt:100000,createdAt:100});
  const job = ledger.job('job_one')!;
  const outbox = createOutbox({ledger,clock,log,hub:{async send(){throw new Error('not dispatched');},async receipt(){}}});
  let kind = opts.kind ?? 'idle';
  const sends: Array<{input:TurnInput;mode:SendMode;batchIds:Array<string|null>}> = [], calls: string[] = [], events: Array<{cursor:{value:string};event:TurnEvent}> = [];
  let wake: (() => void) | undefined;
  let next = 0;
  const handle: SessionHandle = {
    ref:{backend:'fake',host:'test',id:'one'},state:() => ({kind} as SessionState),
    async send(input,mode){sends.push({input:structuredClone(input),mode,batchIds:ledger.inputs(job.jobId,['sending']).map(r=>r.batchId)}); kind='turn_running'; return {mode};},
    async *turns(after,signal){ let i=Number(after?.value ?? 0); while (!signal?.aborted) { if(i<events.length) yield events[i++]; else await new Promise<void>(resolve=>{wake=resolve;signal?.addEventListener('abort',()=>resolve(),{once:true});if(signal?.aborted)resolve();}); } },
    async interrupt(){calls.push('interrupt');},async activity(){return {turnRunning:kind==='turn_running',openApprovals:0,queuedInputs:0,backgroundTasks:{known:0,observable:true},lastActivityAt:new Date(clock.now()).toISOString()};},
    async park(){calls.push('park');kind='parked';},async settle(mode:SettleMode){calls.push(`settle:${mode}`);kind='ended';return {branch:'launch/job_one',headSha:'abc',commits:['abc'],workspaceKept:true,summary:'Bearer hidden-secret'};},
  };
  let delivered=0, activities=0, ended=0;
  const blobs: Array<{bytes:Uint8Array;mediaType:string}> = [], fetched:string[]=[];
  const deps: LaneDeps = {ledger,outbox,jobs:createJobReporter({ledger,outbox}),dir:{name:id=>id,isOperator:id=>id==='op',operatorPeerId:()=> 'op'},hub:{async fetchBlob(locator,options){fetched.push(typeof locator==='string'?locator:locator.blob_id);assert.equal(options.maxBytes,256*1024);return Buffer.from('full spilled text');},async putBlob(bytes,mediaType){blobs.push({bytes,mediaType});return {sha256:'a'.repeat(64),size:bytes.length};}},uploads:opts.uploads??createUploadGate(),clock,log,self:'self',caps:{...caps,...opts.caps},async deliver(){delivered++;return {pushed:true};},onActivity(){activities++;},onEnded(){ended++;}};
  const lane=createLane(job,deps);
  if(opts.attach!==false)lane.attach(handle);
  t.after(async()=>{await lane.stop();ledger.close();});
  const rows=()=>ledger.pendingOutbox(1000,clock.now());
  const replies=()=>rows().filter(r=>r.kind==='send' && !(r.payload as SendRequest).job_status).map(r=>r.payload as SendRequest);
  const receipts=()=>rows().filter(r=>r.kind==='receipt').map(r=>r.payload as ReceiptBody);
  const statuses=()=>rows().map(r=>r.payload as SendRequest).filter(p=>p.job_status).map(p=>p.job_status!);
  function publish(event:TurnEvent){if(event.type==='turn_finished')kind='idle';events.push({cursor:{value:String(++next)},event});wake?.();}
  return {lane,ledger,job,deps,clock,log,handle,sends,calls,blobs,fetched,rows,replies,receipts,statuses,publish,delivered:()=>delivered,activities:()=>activities,ended:()=>ended,
    message:(text:string,priority:'wake'|'wake_idle'|'hold'='wake',sender='req')=>threadDelivery(job.threadId,sender,text,priority),
    async emit(event:TurnEvent){publish(event);await tick();},
  };
}

test("wake mid-turn steers; wake_idle mid-turn queues and is sent as one turn after it; hold is prepended to the next turn's input",async t=>{
  const s=await setup(t,{kind:'turn_running'});
  const steer=s.message('steer'),hold=s.message('hold','hold'),q1=s.message('q1','wake_idle'),q2=s.message('q2','wake_idle');
  assert.equal(await s.lane.handleMessage(steer),'relayed');assert.equal(s.sends[0].mode,'steer');
  assert.equal(await s.lane.handleMessage(hold),'buffered');await s.lane.handleMessage(q1);await s.lane.handleMessage(q2);assert.equal(s.sends.length,1);
  await s.emit(finished());assert.equal(s.sends.length,2);assert.equal(s.sends[1].mode,'start');
  assert.deepEqual(s.sends[1].input.items.map(i=>i.deliveryId),[hold.delivery_id,q1.delivery_id,q2.delivery_id]);
  assert.equal((await s.lane.activity()).launcherBuffered,0);
});
test('non-relayed message → one processed receipt note not_relayed (key vl.rc.<dly>.processed), no reply, no backend send',async t=>{
  const s=await setup(t),d=s.message('attack','wake','other');assert.equal(await s.lane.handleMessage(d),'not_relayed');await s.lane.handleMessage(d);
  assert.deepEqual(s.receipts(),[{delivery_id:d.delivery_id,state:'processed',note:'not_relayed'}]);assert.equal(s.rows()[0].key,`vl.rc.${d.delivery_id}.processed`);assert.equal(s.replies().length,0);assert.equal(s.sends.length,0);
});
test('message to an ended session → failed receipt note session_ended',async t=>{
  const s=await setup(t,{kind:'ended'}),d=s.message('late');assert.equal(await s.lane.handleMessage(d),'refused');assert.deepEqual(s.receipts(),[{delivery_id:d.delivery_id,state:'failed',note:'session_ended'}]);
});
test('turn finished posts exactly one reply in_reply_to the launch message with launch.* metadata; consumed comes from ledger turnSeq; a replayed turn event posts nothing',async t=>{
  const s=await setup(t,{input:{reply_priority:'hold'}});
  for(const [id,mode,turnSeq] of [['start','start',0],['steer','steer',0],['oldqueue','queue',-1],['queue','queue',0]] as const){s.ledger.addInput({deliveryId:id,jobId:s.job.jobId,messageId:`msg_${id}`,sender:'req',text:id,priority:'wake',createdAt:100});s.ledger.markInputs([id],{state:'sent',mode,turnSeq});}
  await s.emit(finished('one','Bearer private',['spoof']));assert.equal(s.replies().length,1);
  const r=s.replies()[0];assert.equal(r.in_reply_to,'msg_launch');assert.equal(r.thread_id,'thr_one');assert.equal(r.recipients,undefined);assert.equal(r.priority,'hold');assert.equal(r.content.text,'Bearer [redacted]');
  assert.deepEqual(r.metadata,{'launch.turn':'completed','launch.turn_id':'one','launch.job_id':'job_one','launch.consumed':['msg_start','msg_steer','msg_oldqueue']});
  assert.deepEqual(s.receipts().map(r=>r.delivery_id),['start','steer','oldqueue']);assert.equal(s.ledger.inputs('job_one',['sent'])[0].deliveryId,'queue');
  assert.match(s.log.text(),/consumed.*mismatch/);await s.emit(finished('one'));assert.equal(s.replies().length,1);assert.equal(s.ledger.job('job_one')!.turns,1);assert.equal(s.ledger.job('job_one')!.turnCursor,'2');
});
test('a 100 KiB final text is capped at 60 KiB with the marker and the full text attached via putBlob',async t=>{
  const s=await setup(t);await s.emit(finished('long','x'.repeat(100*1024)));const r=s.replies()[0];assert.ok(Buffer.byteLength(r.content.text)<=60*1024);assert.match(r.content.text,/\[truncated: \d+ bytes; full text attached\]$/);assert.equal(s.blobs[0].bytes.length,100*1024);assert.equal(s.blobs[0].mediaType,'text/markdown');assert.deepEqual(r.attachments,[{sha256:'a'.repeat(64),size:100*1024,media_type:'text/markdown',name:'turn-1.md'}]);
});
for (const [name, errors, tries, attached] of [
  ['fails twice', [new HubError(503, 'unavailable'), new HubError(0, 'network_error')], 3, true],
  ['keeps failing', Array.from({ length: 9 }, () => new HubError(503, 'unavailable')), 8, false],
  ['is refused', [new HubError(401, 'unauthenticated')], 1, false],
] as const) {
  test(`the upload of a long turn text that ${name} is ${tries > 1 ? 'repeated' : 'not repeated'}, and the reply says whether the text is attached`, async t => {
    const s = await setup(t), left = [...errors]; let calls = 0;
    s.deps.hub.putBlob = async bytes => { calls++; const err = left.shift(); if (err) throw err; return { sha256: 'a'.repeat(64), size: bytes.length }; };
    await s.emit(finished('long', 'x'.repeat(100 * 1024)));
    for (let n = 0; n < 160; n++) { s.clock.advance(250); await tick(); }
    assert.equal(calls, tries); assert.equal(s.replies().length, 1);
    const [r] = s.replies();
    assert.ok(Buffer.byteLength(r.content.text) <= 60 * 1024);
    assert.equal(r.content.text.slice(r.content.text.lastIndexOf('\n[')), `\n[truncated: ${100 * 1024} bytes; ${attached ? 'full text attached' : 'the full text could not be attached'}]`);
    assert.deepEqual(r.attachments?.map(a => a.name), attached ? ['turn-1.md'] : undefined);
    assert.equal(/upload failed/.test(s.log.text()), !attached);
  });
}
for (const [seconds, away] of [[5, new HubError(503, 'unavailable')], [15, new HubError(0, 'network_error')]] as const) {
  test(`a long turn text is attached although the hub is away for ${seconds} s when the turn ends`, async t => {
    const s = await setup(t), back = s.clock.now() + seconds * 1000;
    s.deps.hub.putBlob = async bytes => { if (s.clock.now() < back) throw away; return { sha256: 'a'.repeat(64), size: bytes.length }; };
    await s.emit(finished('long', 'x'.repeat(100 * 1024)));
    for (let n = 0; n < 160; n++) { s.clock.advance(250); await tick(); }
    assert.equal(s.replies().length, 1); assert.match(s.replies()[0].content.text, /; full text attached\]$/);
    assert.deepEqual(s.replies()[0].attachments?.map(a => a.name), ['turn-1.md']);
  });
}
test('the time limit of an upload does not outlive it: its timer would hold the text', async t => {
  const s = await setup(t), timer = s.clock.timer, open = new Set<object>();
  s.clock.timer = (ms, fn) => { const entry = timer(ms, () => { open.delete(entry); fn(); }), cancel = entry.cancel; open.add(entry); entry.cancel = () => { open.delete(entry); cancel(); }; return entry; };
  await s.emit(finished('taken', 'x'.repeat(100 * 1024))); assert.equal(s.replies().length, 1); assert.equal(open.size, 0);
  s.deps.hub.putBlob = async () => { throw new HubError(401, 'unauthenticated'); };
  await s.emit(finished('refused', 'x'.repeat(100 * 1024))); assert.equal(s.replies().length, 2); assert.equal(open.size, 0);
});
test('an upload that never answers holds the reply for 60 s, tries included', async t => {
  const s = await setup(t); let calls = 0;
  s.deps.hub.putBlob = async (_bytes, _type, signal) => { if (++calls === 1) throw new HubError(503, 'unavailable'); await s.clock.sleep(300_000, signal); throw new Error('unreachable'); };
  await s.emit(finished('long', 'x'.repeat(100 * 1024)));
  s.clock.advance(1000); await tick(); assert.equal(calls, 2);
  s.clock.advance(58_999); await tick(); assert.deepEqual(s.rows(), []);
  s.clock.advance(1); await tick();
  assert.equal(calls, 2); assert.equal(s.replies().length, 1);
  assert.match(s.replies()[0].content.text, /the full text could not be attached\]$/); assert.equal(s.replies()[0].attachments, undefined);
});
test('an upload that failed only after 30 s is not repeated', async t => {
  const s = await setup(t); let calls = 0;
  s.deps.hub.putBlob = async (_bytes, _type, signal) => { calls++; await s.clock.sleep(30_000, signal); throw new HubError(0, 'network_error'); };
  await s.emit(finished('long', 'x'.repeat(100 * 1024))); assert.equal(s.replies().length, 0);
  s.clock.advance(30_000); await tick();
  assert.equal(s.replies().length, 1);
  s.clock.advance(60_000); await tick(); assert.equal(calls, 1);
});
for (const [name, upload] of [['is repeated', async () => { throw new HubError(503, 'unavailable'); }],
  ['gets no answer', (signal?: AbortSignal) => new Promise<BlobRef>((_, reject) => signal?.addEventListener('abort', () => reject(new HubError(0, 'network_error')), { once: true }))]] as const) {
  test(`a stop while the upload of a long turn text ${name} keeps the reply: not every backend can give the turn again`, async t => {
    const s = await setup(t); let calls = 0;
    s.deps.hub.putBlob = async (_bytes, _type, signal) => { calls++; return upload(signal); };
    await s.emit(finished('long', 'x'.repeat(100 * 1024))); assert.equal(calls, 1); assert.deepEqual(s.rows(), []);
    await s.lane.stop(); // Ends without the clock moving.
    assert.equal(calls, 1); assert.equal(s.replies().length, 1); assert.equal(s.ledger.job('job_one')!.turns, 1);
    assert.match(s.replies()[0].content.text, /the full text could not be attached\]$/);
  });
}
for (const [name, takes, attached] of [['an upload of 2.5 s is still attached', 2500, true], ['one without an answer holds the reply for 3 s', 300_000, false]] as const) {
  test(`a long turn that ends 1 s before the job is settled for its deadline: ${name}`, async t => {
    const s = await setup(t), margin = 5000; s.deps.deadlineMarginMs = margin;
    s.clock.advance(s.job.deadlineAt - margin - 1000 - s.clock.now());
    s.deps.hub.putBlob = async (bytes, _type, signal) => { await s.clock.sleep(takes, signal); return { sha256: 'a'.repeat(64), size: bytes.length }; };
    await s.emit(finished('long', 'x'.repeat(100 * 1024)));
    s.clock.advance(Math.min(takes, 3000) - 1); await tick(); assert.equal(s.replies().length, 0);
    s.clock.advance(1); await tick(); assert.equal(s.replies().length, 1); assert.equal(s.replies()[0].attachments !== undefined, attached);
  });
}
/** A lane whose uploads wait for `answer()` or for their signal, and the posts it made. */
async function uploading(t: TestContext, change: (deps: LaneDeps) => Partial<LaneDeps> = () => ({})) {
  const s = await setup(t, { attach: false }); let answer!: () => void; const answered = new Promise<void>(resolve => { answer = resolve; });
  s.deps.hub.putBlob = async (bytes, _type, signal) => {
    await Promise.race([answered, new Promise((_, reject) => { const cut = () => reject(new HubError(0, 'network_error')); if (signal!.aborted) cut(); signal!.addEventListener('abort', cut, { once: true }); })]);
    return { sha256: 'a'.repeat(64), size: bytes.length };
  };
  const lane = createLane(s.job, { ...s.deps, ...change(s.deps) }); lane.attach(s.handle); await tick(); t.after(() => lane.stop());
  return { ...s, lane, answer, posts: () => s.rows().filter(r => r.kind === 'send').map(r => { const p = r.payload as SendRequest; return p.job_status?.state ?? (p.attachments ? 'full reply' : 'cut reply'); }) };
}
const long = () => finished('long', 'x'.repeat(100 * 1024));
test('a cancel ends the upload of a long turn text at once, and the reply goes out before the final status', async t => {
  const s = await uploading(t); await s.emit(long());
  void s.lane.cancel('other').catch(() => {}); await tick(); assert.deepEqual(s.posts(), [], 'only the requester or the operator can');
  void s.lane.cancel('req').catch(() => {}); await tick(); assert.deepEqual(s.posts(), ['cut reply', 'cancelled']);
});
test('a cancel also ends an upload that has not begun when it comes', async t => {
  const s = await uploading(t), activity = s.handle.activity.bind(s.handle); let go!: () => void; const held = new Promise<void>(resolve => { go = resolve; });
  s.handle.activity = async () => { await held; return activity(); };
  void s.lane.activity(); await tick(); await s.emit(long());
  void s.lane.cancel('req').catch(() => {}); go(); await tick(); assert.deepEqual(s.posts(), ['cut reply', 'cancelled']);
});
test('an upload does not begin when the requester\'s cancel waits in the queue, but no other waiting message stops it', async t => {
  const s = await uploading(t); let n = 0;
  const wait = (change: Partial<Delivery['message']>) => {
    const delivery = s.message('next', 'wake', change.sender); Object.assign(delivery.message, { kind: 'job_status', job_status: { job_id: 'job_one', sequence: 1, state: 'cancelled' } }, change);
    s.ledger.admit({ deliveryId: delivery.delivery_id, cursor: String(++n), threadId: delivery.message.thread_id, messageId: delivery.message.message_id, sender: delivery.message.sender, delivery, receivedAt: 0 });
  };
  wait({ kind: 'message', job_status: undefined }); wait({ sender: 'op' }); wait({ thread_id: 'thr_two' });
  wait({ job_status: { job_id: 'job_two', sequence: 1, state: 'cancelled' } }); wait({ job_status: { job_id: 'job_one', sequence: 1, state: 'running' } });
  await s.emit(long()); assert.deepEqual(s.posts(), []); s.answer(); await tick(); assert.deepEqual(s.posts(), ['full reply']);
  wait({}); await s.emit(finished('longer', 'y'.repeat(100 * 1024))); assert.deepEqual(s.posts(), ['full reply', 'cut reply']);
});
test('a long turn is posted although the queue cannot be read for a waiting cancel', async t => {
  const s = await uploading(t, ({ ledger }) => ({ ledger: { ...ledger, queuedStatuses() { throw new Error('disk I/O error'); } } }));
  await s.emit(long()); s.answer(); await tick(); assert.deepEqual(s.posts(), ['full reply']);
});
test('a long turn that ends while a cancel waits for its next try does not hold it', async t => {
  const s = await uploading(t), interrupt = s.handle.interrupt; s.handle.interrupt = async () => { throw new Error('unreachable'); };
  void s.lane.cancel('req').catch(() => {}); await tick(); assert.deepEqual(s.posts(), []);
  await s.emit(long()); assert.deepEqual(s.posts(), ['cut reply']);
  s.handle.interrupt = interrupt; s.clock.advance(1000); await tick(); assert.deepEqual(s.posts(), ['cut reply', 'cancelled']);
});
test('a cancel that the ledger did not take leaves later uploads alone', async t => {
  const s = await uploading(t, ({ ledger }) => ({ ledger: { ...ledger, kv: ns => ({ ...ledger.kv(ns), set(k, v) { if (k === 'cancel') throw new Error('disk full'); ledger.kv(ns).set(k, v); } }) } }));
  await assert.rejects(s.lane.cancel('req')); await s.emit(long()); assert.deepEqual(s.posts(), []);
  s.answer(); await tick(); assert.deepEqual(s.posts(), ['full reply']);
});
test('a settle does not end the upload of a long turn text', async t => {
  const s = await uploading(t); await s.emit(long());
  void s.lane.control('settle', 'req').catch(() => {}); await tick(); assert.deepEqual(s.posts(), []);
  s.answer(); await tick(); assert.deepEqual(s.posts(), ['full reply', 'succeeded']);
});
test('two turns that end before the job is settled for its deadline are both posted, whatever the upload of the first one does', async t => {
  const lost: string[] = [], late: string[] = [], margin = 5000;
  for (const answers of [true, false]) for (const back of [3, 8, 15, 25]) for (const before of [5, 10, 15, 20, 30]) {
    const s = await setup(t), settleAt = s.job.deadlineAt - margin, end = settleAt - before * 1000; s.deps.deadlineMarginMs = margin;
    s.clock.timer(settleAt - s.clock.now(), () => void s.lane.settle('wrapup', 'deadline')); s.clock.advance(end - s.clock.now());
    s.deps.hub.putBlob = async (bytes, _type, signal) => {
      if (s.clock.now() < end + back * 1000) { if (!answers) await s.clock.sleep(300_000, signal); throw new HubError(503, 'unavailable'); }
      return { sha256: 'a'.repeat(64), size: bytes.length };
    };
    await s.emit(finished('long', 'x'.repeat(100 * 1024))); await s.emit(finished('second'));
    let posted = 0; const name = `${answers ? 'refused' : 'no answer'} for ${back} s, ${before} s before`;
    for (let n = 0; n < 500 && !s.statuses().length; n++) { s.clock.advance(250); await tick(); if (!posted && s.replies().length) posted = s.clock.now(); }
    if (s.replies().length !== 2) lost.push(name); if (posted > settleAt - (before > 8 ? 5000 : 2000)) late.push(name);
    assert.deepEqual(s.statuses().map(r => r.state), ['succeeded']);
  }
  assert.deepEqual([lost, late], [[], []]);
});
/** A lane that reads a finished long turn again every second, because the ledger does not take it before `heal()`. */
async function unrecorded(t: TestContext, ref: () => Partial<BlobRef> = () => ({})) {
  const s = await setup(t), record = s.ledger.recordTurn, turns = s.handle.turns.bind(s.handle), texts: string[] = [];
  let change = (ev: TurnEvent) => ev;
  s.ledger.recordTurn = () => { throw new Error('disk full'); };
  s.handle.turns = async function* (after, signal) { for await (const item of turns(after, signal)) yield { ...item, event: change(item.event) }; };
  s.deps.hub.putBlob = async bytes => { texts.push(Buffer.from(bytes).toString()); return { sha256: String(texts.length).repeat(64), size: bytes.length, ...ref() }; };
  await s.emit(finished('long', 'x'.repeat(100 * 1024))); assert.equal(texts.length, 1);
  return { ...s, texts, from(fn: (ev: Extract<TurnEvent, { type: 'turn_finished' }>) => TurnEvent) { change = ev => ev.type === 'turn_finished' ? fn(ev) : ev; },
    async pass(seconds: number) { for (let n = 0; n < seconds; n++) { s.clock.advance(1000); await tick(); } },
    async heal() { s.ledger.recordTurn = record; s.clock.advance(1000); await tick(); } };
}
test('a turn that the ledger does not take is read again every second with the same upload, and the log has one line for it', async t => {
  const s = await unrecorded(t); let reads = 0; s.from(ev => { reads++; return ev; });
  await s.pass(30); assert.equal(reads, 30); assert.equal(s.texts.length, 1); assert.deepEqual(s.rows(), []);
  await s.heal(); assert.equal(s.texts.length, 1);
  assert.deepEqual(s.replies().map(r => r.attachments), [[{ sha256: '1'.repeat(64), size: 100 * 1024, media_type: 'text/markdown', name: 'turn-1.md' }]]);
  assert.deepEqual(s.log.entries.map(e => [e.level, e.msg, e.meta]), [['warn', 'session turn stream failed; retrying', { jobId: 'job_one' }], ['info', 'session turn stream goes on', { jobId: 'job_one' }]]);
});
test('a turn that the ledger does not take during a stop is logged: nothing reads it again in this run', async t => {
  const s = await setup(t); s.ledger.recordTurn = () => { throw new Error('disk full'); };
  s.deps.hub.putBlob = (_bytes, _type, signal) => new Promise((_, reject) => signal!.addEventListener('abort', () => reject(new HubError(0, 'network_error')), { once: true }));
  await s.emit(finished('long', 'x'.repeat(100 * 1024))); assert.equal(s.log.entries.length, 0);
  await s.lane.stop(); assert.deepEqual(s.log.entries.map(e => [e.level, e.msg, e.meta]), [['warn', 'session lane operation failed', { jobId: 'job_one' }]]);
});
for (const [name, change] of [['another text', { finalText: 'y'.repeat(100 * 1024) }], ['another turn', { turnId: 'other' }]] as const) {
  test(`an upload is not used for ${name}`, async t => {
    const s = await unrecorded(t); s.from(ev => ({ ...ev, ...change }));
    await s.pass(5); assert.equal(s.texts.length, 2); await s.heal();
    assert.equal(s.texts[1][0], 'finalText' in change ? 'y' : 'x'); assert.equal(s.texts.length, 2);
    assert.deepEqual(s.replies().map(r => [r.content.text[0], r.metadata!['launch.turn_id'], r.attachments![0].sha256]), [[s.texts[1][0], 'turnId' in change ? 'other' : 'long', '2'.repeat(64)]]);
  });
}
for (const [name, end, size] of [['', '', 27_000_000], [' and that its backend had cut', '\n[truncated: 99000000 bytes]', 99_000_000]] as const) {
  test(`a text that redaction makes longer than the hub takes${name} is cut once more, says so, and is uploaded once`, async t => {
    const s = await unrecorded(t); s.from(ev => ({ ...ev, finalText: 'Bearer \u2713\n'.repeat(1_500_000) + end }));
    await s.pass(3); assert.equal(s.texts.length, 2); const file = s.texts[1], last = `\n[truncated: ${size} bytes]`;
    assert.ok(Buffer.byteLength(file) <= 25 * 1024 * 1024); assert.ok(Buffer.byteLength(file) > 25 * 1024 * 1024 - 100); assert.equal(file.slice(-last.length), last);
    assert.ok(file.startsWith('Bearer [redacted]\nBearer [redacted]\n')); assert.equal(file.includes('\u2713'), false);
    await s.heal(); assert.equal(s.texts.length, 2); assert.deepEqual(s.replies()[0].attachments!.map(a => [a.sha256, a.size]), [['2'.repeat(64), Buffer.byteLength(file)]]);
    assert.ok(s.replies()[0].content.text.endsWith(`\n[truncated: ${Buffer.byteLength(file)} bytes; full text attached]`));
  });
}
test('a long text is redacted in pieces with the same result as in one', async t => {
  const s = await setup(t), MiB = 1024 * 1024, secrets = ['Bearer \n\t hidden-1', 'bearer hidden-2', 'x=BEARER hidden-3 y', 'Bearer Bearer hidden-4 hidden', 'whsec_auth=Bearer hidden-5', 'whsec_auth=Bearer\\ word',
    'https://example.invalid/hidden-6?a=b)c', 'whsec_hidden+7/x= z', 'vn_live_hidden-8', '\u{1f600}\u{1f600} ✓ https://user:hidden-9@example.invalid', 'Bearer'];
  const file = (text: string) => turnReply(s.job, 1, finished('long', text), [], redactText).file!.toString();
  for (const secret of secrets) for (let at = MiB - secret.length - 2; at <= MiB + 2; at++) {
    const text = 'a b '.repeat(MiB / 4 + 8).slice(0, at) + ' ' + secret + ' the end'; assert.ok(file(text) === redactText(text).text, `${JSON.stringify(secret)} at ${at - MiB}`);
  }
  for (const text of ['x'.repeat(3 * MiB) + ' Bearer hidden', 'Bearer \n'.repeat(MiB), secrets.join('\n').repeat(12_000)]) assert.ok(file(text) === redactText(text).text, text.slice(0, 20));
});
test('an upload that expires in less than a minute is not used', async t => {
  let now = () => 0; const ends = () => new Date(now() + 90_000).toISOString();
  const s = await unrecorded(t, () => ({ blob_id: 'blo_1', retention_class: '1h', expires_at: ends() })); now = s.clock.now;
  await s.pass(29); assert.equal(s.texts.length, 1);
  await s.pass(1); assert.equal(s.texts.length, 2);
  const last = ends(); await s.pass(10); await s.heal();
  assert.equal(s.texts.length, 2); assert.equal(s.replies()[0].attachments![0].expires_at, last);
});
test('an upload without an end is not used after a day: the hub deletes one that no message names', async t => {
  const s = await unrecorded(t); s.clock.advance(86_338_000); await tick(); assert.equal(s.texts.length, 1);
  await s.pass(3); assert.equal(s.texts.length, 2);
  await s.heal(); assert.equal(s.replies()[0].attachments![0].sha256, '2'.repeat(64));
});
for (const back of [true, false]) {
  test(`an upload that failed is tried again while the ledger does not take the turn (the hub ${back ? 'takes it in the end' : 'keeps refusing it'})`, async t => {
    const s = await setup(t), record = s.ledger.recordTurn; let calls = 0, refuse = true;
    s.ledger.recordTurn = () => { throw new Error('disk full'); };
    s.deps.hub.putBlob = async bytes => { calls++; if (refuse) throw new HubError(413, 'too_large'); return { sha256: 'a'.repeat(64), size: bytes.length }; };
    await s.emit(finished('long', 'x'.repeat(100 * 1024)));
    for (let n = 0; n < 9; n++) { s.clock.advance(1000); await tick(); }
    assert.equal(calls, 10); assert.deepEqual(s.rows(), []);
    refuse = !back; s.clock.advance(1000); await tick(); s.clock.advance(1000); await tick();
    assert.equal(calls, back ? 11 : 12); s.ledger.recordTurn = record; s.clock.advance(1000); await tick();
    assert.equal(s.replies().length, 1); assert.deepEqual(s.replies()[0].attachments?.map(a => a.name), back ? ['turn-1.md'] : undefined);
    assert.match(s.replies()[0].content.text, back ? /; full text attached\]$/ : /the full text could not be attached\]$/);
    assert.deepEqual(s.log.entries.map(e => e.msg), ['session turn stream failed; retrying', ...(back ? [] : ['turn text attachment upload failed']), 'session turn stream goes on']);
  });
}
test('an upload gate opens two places at once and the rest in order; leaving gives a place back once', async () => {
  const gate = createUploadGate(), places = Array.from({ length: 5 }, () => gate.enter()), open = () => places.map(p => p.open);
  assert.deepEqual(open(), [true, true, false, false, false]);
  places[3].leave(); await places[3].ready; assert.deepEqual(open(), [true, true, false, false, false]);
  places[0].leave(); places[0].leave(); await places[2].ready; assert.deepEqual(open(), [false, true, true, false, false]);
  places[1].leave(); await places[4].ready; assert.deepEqual(open(), [false, false, true, false, true]);
});
/** Two other sessions upload, so a long text of this one waits. */
async function waitingUpload(t: TestContext, opts: Parameters<typeof setup>[1] = {}) {
  const uploads = createUploadGate(), others = [uploads.enter(), uploads.enter()], s = await setup(t, { ...opts, uploads });
  const long = 'x'.repeat(1024 * 1024 + 1); let reads = 0;
  const event = (id: string): TurnEvent => ({ ...finished(id), textBytes: long.length, get finalText() { reads++; return long; } });
  return { ...s, others, long, event, reads: () => reads, turns: () => s.replies().filter(r => r.metadata?.['launch.turn_id']) };
}
const notAttached = /\n\[truncated: 1048577 bytes; the full text could not be attached\]$/;
test('a long text waits for its place without being read, for as long as it takes, and the 60 s of its upload begin with the place', async t => {
  const s = await waitingUpload(t); s.ledger.updateJob('job_one', { deadlineAt: 7200_000 }); s.publish(s.event('long')); await tick();
  s.clock.advance(3600_000); await tick(); assert.equal(s.reads(), 0); assert.deepEqual(s.turns(), []); assert.equal(s.blobs.length, 0);
  s.deps.hub.putBlob = async (_bytes, _type, signal) => { await s.clock.sleep(300_000, signal); throw new Error('unreachable'); };
  s.others[0].leave(); await tick(); assert.equal(s.reads(), 1);
  s.clock.advance(59_999); await tick(); assert.deepEqual(s.turns(), []);
  s.clock.advance(1); await tick(); assert.equal(s.turns().length, 1); assert.match(s.turns()[0].content.text, notAttached);
});
test('a text gives its place to the next one when it is uploaded, and one of 1 MiB needs none', async t => {
  const s = await waitingUpload(t), next = s.deps.uploads.enter();
  await s.emit(finished('short', 'x'.repeat(1024 * 1024))); assert.equal(s.turns()[0].attachments![0].size, 1024 * 1024);
  s.others[0].leave(); assert.equal(next.open, true); const behind = s.deps.uploads.enter();
  await s.emit(s.event('long')); assert.equal(s.turns().length, 1);
  s.others[1].leave(); assert.equal(behind.open, true); next.leave(); await tick();
  assert.equal(s.turns().length, 2); assert.equal(s.turns()[1].attachments![0].size, s.long.length);
  assert.equal(s.deps.uploads.enter().open, true);
});
/** A long text waits, and the backend runs the turn `next` already. */
async function nextTurnRuns(t: TestContext, kind: 'turn_running' | 'idle' = 'turn_running') {
  const s = await waitingUpload(t, { kind }); await s.emit(s.event('long'));
  s.handle.state = () => ({ kind: 'turn_running', turnId: 'next', since: '' });
  return { ...s, sent: () => s.sends.map(x => [x.mode, x.input.items.map(i => i.deliveryId)]), consumed: () => s.turns().map(r => r.metadata!['launch.consumed']) };
}
test('a wake message that comes while a long text waits steers the turn that already runs, and is credited to that turn', async t => {
  const s = await nextTurnRuns(t), d = s.message('wrong directory'), later = s.message('later', 'wake_idle');
  assert.equal(await s.lane.handleMessage(later), 'buffered'); assert.equal(await s.lane.handleMessage(d), 'relayed');
  assert.deepEqual(s.sent(), [['steer', [d.delivery_id]]]); assert.deepEqual(s.turns(), []);
  s.others[0].leave(); await tick(); assert.deepEqual(s.consumed(), [[]]); assert.deepEqual(s.receipts(), []);
  await s.emit(finished('next')); assert.deepEqual(s.consumed(), [[], [d.message.message_id]]);
  assert.deepEqual(s.receipts(), [{ delivery_id: d.delivery_id, state: 'processed' }]); assert.deepEqual(s.sent().slice(1), [['start', [later.delivery_id]]]);
});
test('a long text gets its place although nobody knows yet whether the turn after it took a message', async t => {
  const s = await nextTurnRuns(t), d = s.message('wrong directory'), send = s.handle.send.bind(s.handle);
  s.handle.send = async (...args) => { await send(...args); throw new Error('answer lost'); };
  await assert.rejects(s.lane.handleMessage(d)); s.others[0].leave(); await tick();
  assert.deepEqual(s.consumed(), [[]]); assert.equal(s.turns()[0].attachments!.length, 1); assert.equal(s.deps.uploads.enter().open, true);
  s.handle.send = send; s.clock.advance(1000); await tick(); assert.deepEqual(s.sent(), [['steer', [d.delivery_id]], ['steer', [d.delivery_id]]]);
  await s.emit(finished('next')); assert.deepEqual(s.consumed(), [[], [d.message.message_id]]); assert.deepEqual(s.receipts(), [{ delivery_id: d.delivery_id, state: 'processed' }]);
});
for (const [name, turnId] of [['does not name', undefined], ['names as the finished one', 'long']] as const) {
  test(`a wake message for a running turn that the backend ${name} steers it once the long text is out`, async t => {
    const s = await waitingUpload(t, { kind: 'turn_running' }), first = s.message('first'), d = s.message('wrong directory'), send = s.handle.send.bind(s.handle);
    s.handle.send = async (...args) => ({ ...await send(...args), turnId: 'next' }); await s.lane.handleMessage(first);
    await s.emit(s.event('long')); s.handle.state = () => ({ kind: 'turn_running', turnId, since: '' }) as SessionState;
    assert.equal(await s.lane.handleMessage(d), 'buffered'); assert.equal(s.sends.length, 1);
    s.others[0].leave(); await tick(); assert.deepEqual(s.sends.map(x => x.mode), ['steer', 'steer']);
    await s.emit(finished('next')); assert.deepEqual(s.turns().map(r => r.metadata!['launch.consumed']), [[], [first.message.message_id, d.message.message_id]]);
    assert.deepEqual(s.receipts().map(r => r.delivery_id), [first.delivery_id, d.delivery_id]);
  });
}
test('input that comes while a long text waits and no turn runs is taken at once, kept until the turn is recorded, and never credited to that turn', async t => {
  const s = await waitingUpload(t, { kind: 'turn_running' }); await s.emit(s.event('long'));
  const d = s.message('go on'); assert.equal(await s.lane.handleMessage(d), 'buffered'); assert.equal(s.sends.length, 0);
  // The idle clock must see a busy session: its turn is not reported yet.
  const { launcherBuffered, turnRunning } = await s.lane.activity(); assert.deepEqual([launcherBuffered, turnRunning], [1, true]);
  s.others[0].leave(); await tick();
  assert.deepEqual(s.turns().map(r => r.metadata!['launch.consumed']), [[]]); assert.deepEqual(s.sends.map(x => x.input.items.map(i => i.deliveryId)), [[d.delivery_id]]);
  await s.emit(finished('next')); assert.deepEqual(s.turns()[1].metadata!['launch.consumed'], [d.message.message_id]);
});
for (const how of ['stop', 'cancel', 'settle', 'deadline'] as const) {
  test(`a ${how} ends the wait of a long text at once: its reply goes out with the marker, and its place in the line is free`, async t => {
    const s = await waitingUpload(t), next = () => s.deps.uploads.enter(); await s.emit(s.event('long'));
    const d = s.message('go on'); await s.lane.handleMessage(d);
    if (how === 'stop') await s.lane.stop(); else if (how === 'cancel') await s.lane.cancel('req');
    else if (how === 'settle') await s.lane.control('settle', 'req'); else await s.lane.settle('wrapup', 'deadline');
    assert.equal(s.turns().length, 1); assert.match(s.turns()[0].content.text, notAttached); assert.equal(s.turns()[0].attachments, undefined);
    assert.equal(s.ledger.job('job_one')!.turns, 1); assert.equal(s.blobs.length, 0);
    assert.equal(s.sends.length, 0); // Nothing starts on the way out.
    assert.deepEqual(s.statuses().map(x => x.state), how === 'stop' ? [] : [how === 'cancel' ? 'cancelled' : 'succeeded']);
    s.others[0].leave(); assert.equal(next().open, true); await tick(); assert.equal(s.turns().length, 1);
  });
}
test('a settle that fails behind the end of a wait does not repeat the turn, and the session goes on with the input that waited', async t => {
  const s = await waitingUpload(t), settle = s.handle.settle.bind(s.handle); await s.emit(s.event('long'));
  const d = s.message('go on'); await s.lane.handleMessage(d);
  s.handle.settle = async () => { throw new Error('backend unreachable'); };
  await assert.rejects(s.lane.settle('requested', 'settled')); await tick(); assert.equal(s.turns().length, 1);
  s.clock.advance(1000); await tick(); assert.deepEqual(s.sends.map(x => x.input.items.map(i => i.deliveryId)), [[d.delivery_id]]);
  await s.emit(finished('next')); assert.equal(s.turns().length, 2); assert.equal(s.ledger.job('job_one')!.turns, 2);
  s.handle.settle = settle; await s.lane.settle('requested', 'settled'); assert.deepEqual(s.statuses().map(x => x.state), ['succeeded']);
});
test('a cancel whose settle fails behind the end of a wait sends none of the input that waited, and is tried again', async t => {
  const s = await waitingUpload(t), settle = s.handle.settle.bind(s.handle); await s.emit(s.event('long'));
  await s.lane.handleMessage(s.message('go on')); s.handle.settle = async () => { throw new Error('backend unreachable'); };
  await s.lane.cancel('req'); assert.equal(s.turns().length, 1);
  for (let n = 0; n < 3; n++) { s.clock.advance(4000); await tick(); }
  assert.equal(s.sends.length, 0); s.handle.settle = settle; s.clock.advance(30_000); await tick();
  assert.deepEqual(s.statuses().map(x => x.state), ['cancelled']); assert.equal(s.sends.length, 0);
});
for (const name of ['fails', 'gets no answer'] as const) {
  test(`a cancel whose interrupt ${name} ends the wait of a long text at once, and none of the input behind the text is sent`, async t => {
    const s = await waitingUpload(t), real = s.handle.interrupt; let tries = 0, answer = () => {}; await s.emit(s.event('long')); await s.lane.handleMessage(s.message('go on'));
    s.handle.interrupt = async () => { tries++; if (name === 'fails') throw new Error('unreachable'); await new Promise<void>(resolve => { answer = resolve; }); };
    void s.lane.cancel('req').catch(() => {}); await tick(); const sent = s.turns(); answer(); assert.equal(tries, 1); assert.equal(sent.length, 1); assert.match(sent[0].content.text, notAttached);
    if (name === 'gets no answer') return;
    s.others[0].leave(); for (let n = 0; n < 12; n++) { s.clock.advance(1000); await tick(); }
    assert.ok(tries > 3); assert.equal(s.sends.length, 0); assert.deepEqual(s.statuses(), []);
    s.handle.interrupt = real; s.clock.advance(30_000); await tick(); assert.deepEqual(s.statuses().map(x => x.state), ['cancelled']); assert.equal(s.sends.length, 0); assert.equal(s.turns().length, 1);
  });
}
for (const [when, place] of [['while the long text still waits', false], ['once the long text is out', true]] as const) {
  test(`a steer that is sent again ${when} does not start a turn with the queued messages beside the turn that runs`, async t => {
    const s = await nextTurnRuns(t, 'idle'), later = s.message('later', 'wake_idle'), d = s.message('wrong directory'), send = s.handle.send.bind(s.handle);
    await s.lane.handleMessage(later); s.handle.send = async (...args) => { await send(...args); throw new Error('answer lost'); };
    await assert.rejects(s.lane.handleMessage(d)); s.handle.send = send; if (place) { s.others[0].leave(); await tick(); }
    s.clock.advance(1000); await tick(); assert.deepEqual(s.sent(), [['steer', [d.delivery_id]], ['steer', [d.delivery_id]]]);
    if (!place) { s.others[0].leave(); await tick(); }
    await s.emit(finished('next')); assert.deepEqual(s.consumed(), [[], [d.message.message_id]]); assert.deepEqual(s.sent().slice(2), [['start', [later.delivery_id]]]);
  });
}
test('the rest of a long wake message goes to the turn that runs when the turn of its first part has ended', async t => {
  const s = await setup(t, { kind: 'turn_running', caps: { maxInputBytes: 400 } }), send = s.handle.send.bind(s.handle); let runs = 'one';
  s.handle.state = () => ({ kind: 'turn_running', turnId: runs, since: '' }); s.handle.send = async (...args) => ({ ...await send(...args), turnId: runs });
  const long = s.message('a'.repeat(500)), next = s.message('next'); await s.lane.handleMessage(long); runs = 'two'; await s.lane.handleMessage(next);
  assert.deepEqual(s.sends.map(x => [x.mode, x.input.items.map(i => i.deliveryId)]), [['steer', [`${long.delivery_id}.part.1`]], ['steer', [next.delivery_id]]]);
  await s.emit(finished('one')); assert.deepEqual(s.sends.slice(2).map(x => [x.mode, x.input.items.map(i => i.deliveryId)]), [['steer', [`${long.delivery_id}.part.2`]]]);
  await s.emit(finished('two')); assert.deepEqual(s.replies().map(r => r.metadata!['launch.consumed']), [[], [long.message.message_id, next.message.message_id]]);
});
test('after a restart input waits until the last turn that ended meanwhile is recorded, and is not credited to it', async t => {
  const s = await setup(t, { attach: false }), before = [s.message('first'), s.message('second')], later = s.message('later');
  s.ledger.updateJob('job_one', { sessionKind: 'turn_running' }); s.ledger.kv('lane:job_one').set('awaitingTurn', '1');
  for (const [i, d] of before.entries()) {
    s.ledger.addInput({ deliveryId: d.delivery_id, jobId: 'job_one', messageId: d.message.message_id, sender: 'req', text: 'x', priority: 'wake', createdAt: 100 });
    s.ledger.markInputs([d.delivery_id], { state: 'sent', mode: 'steer', batchId: `b${i}`, turnSeq: 0 });
    s.ledger.kv('lane:job_one').set(`batch:b${i}`, JSON.stringify({ input: { batchId: `b${i}`, items: [] }, parts: {}, targetTurnId: ['one', 'two'][i] }));
  }
  s.lane.attach(s.handle); await tick(); await s.emit(finished('one'));
  assert.equal(await s.lane.handleMessage(later), 'buffered'); assert.equal(s.sends.length, 0);
  await s.emit(finished('two')); assert.deepEqual(s.replies().map(r => r.metadata!['launch.consumed']), before.map(d => [d.message.message_id]));
  assert.deepEqual(s.sends.map(x => [x.mode, x.input.items.map(i => i.deliveryId)]), [['start', [later.delivery_id]]]);
});
test('a cancel sends none of the input behind a long text whose turn the ledger does not take at first', async t => {
  const s = await waitingUpload(t), record = s.ledger.recordTurn, interrupt = s.handle.interrupt; await s.emit(s.event('long')); await s.lane.handleMessage(s.message('go on'));
  s.handle.interrupt = async () => { throw new Error('unreachable'); };
  s.ledger.recordTurn = () => { s.ledger.recordTurn = record; throw new Error('disk full'); };
  await s.lane.cancel('req'); for (let n = 0; n < 4; n++) { s.clock.advance(1000); await tick(); }
  assert.equal(s.turns().length, 1); assert.equal(s.sends.length, 0);
  s.handle.interrupt = interrupt; s.clock.advance(30_000); await tick(); assert.deepEqual(s.statuses().map(x => x.state), ['cancelled']); assert.equal(s.sends.length, 0);
});
test('after a restart that finds a long turn unread, a settle that fails ends its wait, and the input behind it is sent', async t => {
  const s = await waitingUpload(t, { attach: false, kind: 'turn_running' }); s.publish(s.event('long')); s.lane.attach(s.handle); await tick(); // The backend is idle, the turn is not recorded.
  const d = s.message('go on'); assert.equal(await s.lane.handleMessage(d), 'buffered'); assert.deepEqual(s.turns(), []);
  s.handle.settle = async () => { throw new Error('backend unreachable'); };
  await assert.rejects(s.lane.settle('requested', 'settled')); assert.equal(s.turns().length, 1); assert.equal(s.sends.length, 0);
  s.clock.advance(1000); await tick(); assert.deepEqual(s.sends.map(x => [x.mode, x.input.items.map(i => i.deliveryId)]), [['start', [d.delivery_id]]]);
});
test('a turn that cannot be recorded when its long text gets its place gives the place back, and is tried again', async t => {
  const s = await waitingUpload(t), record = s.ledger.recordTurn; let fail = true;
  s.ledger.recordTurn = (...args) => { if (fail) throw new Error('disk full'); return record(...args); };
  await s.emit(s.event('long')); s.others[0].leave(); await tick(); assert.deepEqual(s.turns(), []);
  assert.equal(s.deps.uploads.enter().open, true); s.clock.advance(1000); await tick(); assert.deepEqual(s.turns(), []);
  fail = false; s.clock.advance(60_000); await tick(); assert.equal(s.turns().length, 1); assert.equal(s.turns()[0].attachments!.length, 1);
});
test('a long text whose place opens while the ledger cannot be read gives the place back, and is tried again', async t => {
  const s = await waitingUpload(t), job = s.ledger.job; await s.emit(s.event('long'));
  s.ledger.job = () => { s.ledger.job = job; throw new Error('disk I/O error'); };
  s.others[0].leave(); await tick(); assert.equal(s.blobs.length, 0); assert.equal(s.deps.uploads.enter().open, true);
  s.others[1].leave(); s.clock.advance(1000); await tick(); assert.equal(s.turns().length, 1); assert.equal(s.turns()[0].attachments!.length, 1);
});
for (const opens of [false, true]) {
  test(`a long text that ${opens ? 'gets its place just before' : 'has no place'} 5 s before the job is settled for its deadline ${opens ? 'still has 3 s for its upload' : 'goes out without its file'}`, async t => {
    const s = await waitingUpload(t), end = s.job.deadlineAt - 20_000 - 5000; s.deps.deadlineMarginMs = 20_000;
    s.deps.hub.putBlob = async (_bytes, _type, signal) => { await s.clock.sleep(300_000, signal); throw new Error('unreachable'); };
    await s.emit(s.event('long')); s.clock.advance(end - 1 - s.clock.now()); await tick(); assert.deepEqual(s.turns(), []);
    if (opens) { s.others[0].leave(); await tick(); s.clock.advance(2999); await tick(); assert.deepEqual(s.turns(), []); }
    s.clock.advance(1); await tick(); assert.equal(s.turns().length, 1); assert.match(s.turns()[0].content.text, notAttached);
    s.others[1].leave(); assert.equal(s.deps.uploads.enter().open, true); assert.equal(s.deps.uploads.enter().open, opens); // Its place in the line is free.
  });
}
test('a long text also waits when the deadline is further away than a timer of Node can be', async t => {
  const s = await waitingUpload(t), timer = s.clock.timer, delays: number[] = []; s.ledger.updateJob('job_one', { deadlineAt: 40 * 86_400_000 });
  s.clock.timer = (ms, fn) => { delays.push(ms); return timer(ms, fn); };
  await s.emit(s.event('long')); assert.deepEqual(s.turns(), []); assert.deepEqual(delays, [2 ** 31 - 1]);
});
for (const [how, act] of [['the stop of the launcher', (_: SessionLane, stopping: AbortController) => stopping.abort()], ['a cancel behind other deliveries', (lane: SessionLane) => lane.endUpload()]] as const) {
  test(`${how} ends the wait of a long text at once`, async t => {
    const stopping = new AbortController(), s = await waitingUpload(t, { attach: false }); s.deps.stopping = stopping.signal; s.lane.attach(s.handle); await tick();
    await s.emit(s.event('long')); await s.lane.handleMessage(s.message('go on')); assert.deepEqual(s.turns(), []);
    act(s.lane, stopping); await tick(); assert.equal(s.turns().length, 1); assert.match(s.turns()[0].content.text, notAttached); assert.equal(s.blobs.length, 0);
    assert.equal(s.sends.length, stopping.signal.aborted ? 0 : 1); s.others[0].leave(); assert.equal(s.deps.uploads.enter().open, true);
  });
}
test('a long text whose requester already cancels takes no place in the line', async t => {
  const s = await waitingUpload(t); let entered = 0; s.deps.uploads.enter = () => { entered++; throw new Error('not needed'); };
  s.handle.interrupt = async () => { throw new Error('unreachable'); }; await s.lane.cancel('req');
  await s.emit(s.event('long')); assert.equal(entered, 0); assert.equal(s.turns().length, 1); assert.match(s.turns()[0].content.text, notAttached);
});
test('the kept upload of a long turn that the ledger did not take needs no place', async t => {
  const s = await waitingUpload(t), record = s.ledger.recordTurn; s.others[0].leave();
  s.ledger.recordTurn = () => { throw new Error('disk full'); };
  await s.emit(s.event('long')); assert.equal(s.blobs.length, 1); assert.equal(s.deps.uploads.enter().open, true); // Both are taken again.
  s.clock.advance(1000); await tick(); s.ledger.recordTurn = record; s.clock.advance(1000); await tick();
  assert.equal(s.blobs.length, 1); assert.equal(s.turns().length, 1); assert.equal(s.turns()[0].attachments![0].size, s.long.length);
});
test('a wrap-up turn whose long text waits gives its summary to the settle that ends the wait', async t => {
  const s = await waitingUpload(t, { input: { idle: { wrapup_turn: true } } });
  await s.lane.settle('wrapup', 'idle_wrapup'); assert.equal(s.sends.length, 1);
  await s.emit(s.event('wrap-up')); assert.deepEqual(s.statuses(), []);
  await s.lane.settle('wrapup', 'deadline');
  assert.deepEqual(s.statuses().map(x => [x.state, (x.output as Record<string, unknown>).ended, (x.output as Record<string, unknown>).summary]), [['succeeded', 'deadline', 'x'.repeat(4096)]]);
});
test('launch.consumed over 100 ids is capped with launch.consumed_truncated',async t=>{
  const s=await setup(t);const ids=Array.from({length:103},(_,i)=>`msg_${i}`);const r=turnReply(s.job,1,finished(),ids,redactText).req;assert.deepEqual(r.metadata!['launch.consumed'],ids.slice(0,100));assert.equal(r.metadata!['launch.consumed_truncated'],3);
});
test('a crash between marking sending and send: attach resends the same batch with the same batchId',async t=>{
  const s=await setup(t,{attach:false});const ds=[s.message('first'),s.message('second')];for(const d of ds)await s.lane.handleMessage(d);
  const ids=ds.map(d=>d.delivery_id),batchId=createHash('sha256').update([...ids].sort().join('\n')).digest('hex').slice(0,24);
  s.ledger.markInputs(ids,{state:'sending',mode:'start',batchId,turnSeq:0});s.lane.attach(s.handle);await tick();
  assert.equal(s.sends.length,1);assert.deepEqual(s.sends[0].input.items.map(i=>i.deliveryId),ids);assert.equal((s.sends[0].input as TurnInput & { batchId?: string }).batchId,batchId);assert.deepEqual(s.sends[0].batchIds,[batchId,batchId]);assert.equal(s.ledger.inputs('job_one',['sent']).length,2);
});
test('a direct upload reference is attached without a transfer URL or server proof fields',async t=>{
  const s=await setup(t);
  s.deps.hub.putBlob=async(bytes,mediaType)=>{s.blobs.push({bytes,mediaType});return {sha256:'c'.repeat(64),size:bytes.length,blob_id:'blo_00000000000000000000000001',retention_class:'keep',expires_at:null,sha256_verified:true,integrity:{algorithm:'sha256',value:'c'.repeat(64),verified:true}};};
  await s.emit(finished('direct','x'.repeat(100*1024)));
  const attachment=s.replies()[0].attachments?.[0];
  assert.equal(attachment?.blob_id,'blo_00000000000000000000000001');
  assert.equal(attachment?.expires_at,null);
  assert.equal(attachment?.retention_class,'keep');
  assert.equal(attachment?.sha256_verified,undefined);
  assert.equal(attachment?.integrity,undefined);
  assert.equal('url' in (attachment ?? {}), false);
  assert.equal(attachment?.blob_url, undefined);
  assert.deepEqual(attachmentReferenceErrors(attachment), []);
  assert.ok(attachmentReferenceErrors({...attachment, sha256_verified:true}).length > 0);
  assert.ok(attachmentReferenceErrors({...attachment, integrity:{algorithm:'sha256',value:'c'.repeat(64),verified:true}}).length > 0);
});
test('R2 long output is sent with a published attachmentReference and no server proof', { timeout: 10_000 }, async t=>{
  let receivedCompletion!: () => void, releaseCompletion!: () => void;
  const completionReceived = new Promise<void>(resolve => { receivedCompletion = resolve; });
  const completionReleased = new Promise<void>(resolve => { releaseCompletion = resolve; });
  t.after(releaseCompletion);
  const s = await setup(t);
  const clock = fakeClock(Date.parse('2026-11-06T00:00:00.000Z'));
  const hub = await startFakeHub({ clock, signedURLs: true });
  // setup registers the lane stop/join first; keep its HTTP dependencies alive until then.
  t.after(() => hub.close());
  const client = createHubClient({ baseUrl: hub.url, credential: hub.bearer, clock, async fetch(input, init) {
    const response = await fetch(input, init);
    if (input.toString().endsWith('/complete')) {
      // Hold delivery of the real HTTP response until the test observes that
      // receiving a backend turn is not the same as publishing its reply.
      receivedCompletion();
      await completionReleased;
    }
    return response;
  } });
  let proof: BlobRef | undefined;
  s.deps.hub.putBlob = async (bytes, mediaType, signal) => {
    s.blobs.push({ bytes, mediaType });
    proof = await client.putBlob(bytes, mediaType, signal);
    return proof;
  };
  const replyQueued = new Promise<void>(resolve => {
    // The lane notifies activity after committing the turn and outbox reply.
    s.deps.onActivity = () => resolve();
  });
  const full = 'x'.repeat(100 * 1024);
  s.publish(finished('r2-long', full));
  await completionReceived;
  assert.equal(s.replies().length, 0);
  releaseCompletion();
  await replyQueued;
  const attachment = s.replies()[0].attachments?.[0];
  assert.equal(proof?.sha256_verified, true);
  assert.equal(proof?.integrity?.verified, true);
  assert.equal(attachment?.sha256_verified, undefined);
  assert.equal(attachment?.integrity, undefined);
  assert.equal(attachment?.media_type, 'text/markdown');
  assert.equal(attachment?.name, 'turn-1.md');
  assert.equal(attachment?.size, full.length);
  assert.deepEqual(attachmentReferenceErrors(attachment), []);
  const sent = await client.send(s.replies()[0]);
  assert.ok(sent.message_id);
  const posted = hub.requests.find(r => r.method === 'POST' && r.path === '/v1/messages');
  const wire = (posted?.body as SendRequest | undefined)?.attachments?.[0];
  assert.deepEqual(attachmentReferenceErrors(wire), []);
  assert.equal(wire && 'sha256_verified' in wire, false);
  assert.equal(wire && 'integrity' in wire, false);
  assert.equal(hub.requests.some(r => r.method === 'PUT' && r.path === '/v1/blobs'), false);
});
test('expired spilled text is a nonfatal status and origin_url is never fetched',async t=>{
  const s=await setup(t);
  const {HubError}=await import('../../hub-client/src/errors.ts');
  s.deps.hub.fetchBlob=async()=>{throw new HubError(410,'blob_expired');};
  const expired=s.message('preview');
  expired.message.content.truncated=true;
  expired.message.metadata['vecnet.spilled']=true;
  expired.message.attachments=[{name:'message.md',sha256:'b'.repeat(64),size:40,media_type:'text/markdown',blob_id:'blo_00000000000000000000000001'}];
  await s.lane.handleMessage(expired);
  assert.match(s.sends[0].input.items[0].text,/\[attachment blob_expired\]/);
  const foreign=s.message('link');
  foreign.message.attachments=[{name:'remote.bin',sha256:'d'.repeat(64),size:4,media_type:'application/octet-stream',origin_url:'http://169.254.169.254/latest'}];
  s.fetched.length=0;
  await s.lane.handleMessage(foreign);
  assert.deepEqual(s.fetched,[]);
});
test('spilled inbound text is rehydrated before relay',async t=>{
  const s=await setup(t),d=s.message('preview');d.message.content.truncated=true;d.message.metadata['vecnet.spilled']=true;d.message.attachments=[{name:'message.md',sha256:'b'.repeat(64),size:40,media_type:'text/markdown',blob_url:'https://hub/blob?t=secret'}];await s.lane.handleMessage(d);assert.deepEqual(s.fetched,['https://hub/blob?t=secret']);assert.match(s.sends[0].input.items[0].text,/> full spilled text/);assert.ok(!s.sends[0].input.items[0].text.includes('preview'));
});
test('merged inputs over the cap split: the overflow is queued for the next turn; caps.maxInputBytes lowers the cap',async t=>{
  for(const limit of [96*1024,400]){const s=await setup(t,{attach:false,caps:{maxInputBytes:limit}});const ds=[s.message('a'.repeat(Math.floor(limit*.55))),s.message('b'.repeat(Math.floor(limit*.55)))];for(const d of ds)await s.lane.handleMessage(d);s.lane.attach(s.handle);await tick();assert.equal(s.sends.length,1);assert.ok(s.sends[0].input.items.reduce((n,i)=>n+Buffer.byteLength(i.text),0)<=limit);assert.equal(s.ledger.inputs('job_one',['buffered']).length,1);await s.emit(finished());assert.equal(s.sends.length,2);assert.deepEqual(s.sends.map(send=>send.input.items[0].deliveryId),ds.map(d=>d.delivery_id));}
});
for (const maxInputBytes of [4, 5]) {
  test(`maxInputBytes ${maxInputBytes} is rejected before Unicode fragmentation can stall`, async t => {
    const s = await setup(t, { attach: false });
    assert.throws(() => createLane(s.job, {
      ...s.deps, caps: { ...caps, maxInputBytes },
    }), /invalid backend input cap/);
    assert.equal(s.ledger.inputs(s.job.jobId, ['buffered', 'sending', 'sent']).length, 0);
    assert.equal(s.sends.length, 0);
  });
}
test('the minimum six-byte input cap consumes four-byte Unicode across quoted fragments', async t => {
  const s = await setup(t, { caps: { maxInputBytes: 6 } });
  const d = s.message('😀😀');
  await s.lane.handleMessage(d);
  const formatted = s.ledger.inputs(s.job.jobId, ['sent'])[0].text;
  let turns = 0;
  while (s.ledger.inputs(s.job.jobId, ['consumed']).length === 0 && turns < 100) {
    await s.emit(finished(`unicode-${++turns}`));
  }
  assert.ok(turns > 1 && turns < 100);
  const fragments = s.sends.flatMap(send => send.input.items.map(item => item.text));
  assert.ok(fragments.every(text => Buffer.byteLength(text) <= 6 && !text.includes('\uFFFD')));
  assert.equal(fragments.map((text, i) => i === 0 ? text : text.slice(2)).join(''), formatted);
  assert.ok(fragments.includes('> 😀'));
  assert.deepEqual(s.receipts(), [{ delivery_id: d.delivery_id, state: 'processed' }]);
});
test('control settle from requester → succeeded ended settled; control from a non-relayed peer ignored',async t=>{
  const s=await setup(t);const d=s.message('do not relay','wake','other');d.message.metadata['launch.control']='settle';await s.lane.handleMessage(d);await s.lane.control('settle','other');assert.equal(s.calls.length,0);assert.equal(s.sends.length,0);assert.equal(s.receipts()[0].note,'not_relayed');await s.lane.control('settle','req');assert.equal(s.statuses()[0].state,'succeeded');assert.equal((s.statuses()[0].output as Record<string,unknown>).ended,'settled');
});
test('cancel → interrupt then settle(cancel) then cancelled with branch and workspace_kept',async t=>{
  const s=await setup(t);await s.lane.cancel('other');assert.deepEqual(s.calls,[]);await s.lane.cancel('req');assert.deepEqual(s.calls,['interrupt','settle:cancel']);assert.equal(s.statuses()[0].state,'cancelled');assert.deepEqual(s.statuses()[0].output,{branch:'launch/job_one',head_sha:'abc',workspace_kept:true});assert.equal(s.ended(),1);
});
test('settle table: deadline → succeeded ended deadline; requester_retired → cancelled reason requester_retired',async t=>{
  for(const reason of ['deadline','requester_retired'] as const){const s=await setup(t);await s.lane.settle('requested',reason);const p=s.statuses()[0];assert.equal(p.state,reason==='deadline'?'succeeded':'cancelled');assert.equal((p.output as Record<string,unknown>)[reason==='deadline'?'ended':'reason'],reason);assert.equal(s.ended(),1);}
});
test('a process exit that names its reason passes it to the requester',async t=>{
  const s=await setup(t,{kind:'turn_running'});await s.emit({type:'process_exited',at:new Date(0).toISOString(),code:null,resumable:false,reason:'acp_permission_mode_changed'});assert.deepEqual(s.statuses()[0].output,{error:'session_exited',reason:'acp_permission_mode_changed'});
});
test('non-resumable process exit → failed session_exited, pending inputs get failed receipts',async t=>{
  const s=await setup(t,{kind:'turn_running'}),d=s.message('pending','hold');await s.lane.handleMessage(d);await s.emit({type:'process_exited',at:new Date(0).toISOString(),code:1,resumable:false});assert.equal(s.statuses()[0].state,'failed');assert.deepEqual(s.statuses()[0].output,{error:'session_exited'});assert.deepEqual(s.calls,['settle:lost']);assert.deepEqual(s.receipts(),[{delivery_id:d.delivery_id,state:'failed',note:'session_ended'}]);assert.equal(s.ledger.inputs('job_one',['failed']).length,1);
});
test('deliver.push_branch calls deliver and reports pushed; summary is redacted',async t=>{
  const s=await setup(t,{input:{deliver:{push_branch:true}}});await s.lane.settle('requested','settled');assert.equal(s.delivered(),1);assert.deepEqual(s.statuses()[0].output,{ended:'settled',turns:0,branch:'launch/job_one',head_sha:'abc',commits:['abc'],pushed:true,summary:'Bearer [redacted]'});
});

test('oversized spilled input continues across capped sends and is processed only after its last fragment',async t=>{
  const s=await setup(t,{caps:{maxInputBytes:400}}),d=s.message('a'.repeat(1100));
  await s.lane.handleMessage(d);
  assert.equal(s.sends.length,1);assert.equal(s.receipts().length,0);
  let turns=0;
  while(s.ledger.inputs('job_one',['consumed']).length===0 && turns<10){await s.emit(finished(`part-${++turns}`));}
  assert.ok(turns>1 && turns<10);assert.equal(s.receipts().length,1);assert.equal(s.receipts()[0].delivery_id,d.delivery_id);
  assert.ok(s.sends.every(send=>Buffer.byteLength(send.input.items.map(i=>i.text).join('\n\n'))<=400));
  assert.equal(s.sends.flatMap(send=>send.input.items).map((item,i)=>i===0 ? item.text.slice(item.text.indexOf('\n')+3) : item.text.slice(2)).join(''),'a'.repeat(1100));
  assert.equal(new Set(s.sends.flatMap(send=>send.input.items).map(i=>i.deliveryId)).size,s.sends.length);
});
test('a sending batch preserves prepended hold order across restart and reuses the stored batch id',async t=>{
  const s=await setup(t,{kind:'turn_running'});const queued=s.message('queued','wake_idle'),hold=s.message('hold','hold');
  await s.lane.handleMessage(queued);await s.lane.handleMessage(hold);
  const original=s.handle.send;let attempted:TurnInput|undefined,attemptedMode:SendMode|undefined;
  s.handle.send=async (input,mode)=>{attemptedMode=mode;attempted=structuredClone(input);throw new Error('crash before send');};
  await s.emit(finished());assert.ok(attempted);assert.equal(s.ledger.inputs('job_one',['sending']).length,2);
  const batch=createHash('sha256').update([hold.delivery_id,queued.delivery_id].sort().join('\n')).digest('hex').slice(0,24);
  const expected = { batchId: batch, items: [hold, queued].map(d => ({deliveryId:d.delivery_id,messageId:d.message.message_id,from:'req',text:s.ledger.inputs('job_one',['sending']).find(r=>r.deliveryId===d.delivery_id)!.text,attachments:[]})) };
  assert.equal(attemptedMode,'start');assert.deepEqual(attempted,expected);
  assert.equal(s.ledger.inputs('job_one',['sending'])[0].mode,'start');
  await s.lane.stop();s.handle.send=original;
  const resumed=createLane(s.ledger.job('job_one')!,s.deps);resumed.attach(s.handle);await tick();
  assert.equal(s.sends[0].mode,'start');assert.deepEqual(s.sends[0].input,expected);assert.deepEqual(s.sends[0].input,attempted);assert.deepEqual(s.sends[0].input.items.map(i=>i.deliveryId),[hold.delivery_id,queued.delivery_id]);assert.deepEqual(s.sends[0].batchIds,[batch,batch]);await resumed.stop();
});
test('native queued input belongs to the following turn; hold alone never starts; controls and stop retain their boundaries',async t=>{
  const s=await setup(t,{kind:'turn_running',caps:{queue:'native',steer:false}}),q=s.message('queued','wake_idle');
  assert.equal(await s.lane.handleMessage(q),'buffered');assert.equal(s.sends.length,0);await s.emit(finished('initial'));assert.equal(s.sends[0].mode,'start');assert.equal(s.receipts().length,0);
  await s.emit(finished('queued'));assert.equal(s.receipts()[0].delivery_id,q.delivery_id);
  const hold=s.message('hold','hold');await s.lane.handleMessage(hold);assert.equal(s.sends.length,1);
  s.clock.advance(25);await s.lane.control('extend','op');assert.equal(s.ledger.job('job_one')!.lastActivityAt,125);assert.ok(s.activities()>0);
  await s.lane.control('interrupt','self');assert.deepEqual(s.calls,['interrupt']);await s.lane.stop();assert.deepEqual(s.calls,['interrupt']);assert.equal(s.ledger.job('job_one')!.terminal,null);
});
test('resumable exit parks; expired records failure; blob upload errors preserve bounded text without secrets',async t=>{
  const s=await setup(t);await s.emit({type:'process_exited',at:new Date(0).toISOString(),code:0,resumable:true});assert.equal(s.ledger.job('job_one')!.sessionKind,'parked');assert.equal(s.statuses().length,0);
  s.deps.hub.putBlob=async()=>{throw new Error('Bearer never-log-me');};await s.emit(finished('long-secret','Bearer never-log-me\n'+'😀'.repeat(30000)));
  assert.equal(s.replies().length,1);assert.ok(Buffer.byteLength(s.replies()[0].content.text)<=60*1024);assert.ok(!s.replies()[0].content.text.includes('�'));assert.ok(!s.log.text().includes('never-log-me'));assert.match(s.log.text(),/upload failed/);
  await s.lane.settle('lost','expired');assert.deepEqual(s.statuses()[0].output,{error:'expired'});assert.equal(s.statuses()[0].state,'failed');
});

test('reattaching a transcript-resumable exited handle accepts a wake as parked input',async t=>{
  const s=await setup(t,{attach:false});
  s.handle.state=()=>({kind:'ended',reason:'exited',resumable:true});
  s.lane.attach(s.handle);await tick();
  const d=s.message('resume');assert.equal(await s.lane.handleMessage(d),'relayed');assert.equal(s.sends[0].mode,'start');
});
test('backend send failures never expose an exception containing the relayed body',async t=>{
  const s=await setup(t);s.handle.send=async()=>{throw new Error('secret body of user message');};
  await assert.rejects(s.lane.handleMessage(s.message('secret body of user message')),error=>error instanceof Error && !error.message.includes('secret body'));
  assert.ok(!s.log.text().includes('secret body'));assert.equal(s.ledger.inputs('job_one',['sending']).length,1);
});


test('restart reconciles an unread completion before dispatching buffered future input', async t => {
  const s = await setup(t, { attach: false, kind: 'turn_running' });
  const future = s.message('future input');
  await s.lane.handleMessage(future);
  await s.emit(finished('before-restart'));
  // The process is idle, while the durable lane still says its turn is running.
  s.ledger.updateJob(s.job.jobId, { state: 'running', sessionKind: 'turn_running' });
  s.lane.attach(s.handle);
  await tick();
  assert.deepEqual(s.replies()[0].metadata!['launch.consumed'], []);
  assert.equal(s.receipts().length, 0);
  assert.equal(s.sends.length, 1);
  assert.equal(s.ledger.inputs(s.job.jobId, ['sent'])[0].turnSeq, 1);
  await s.emit(finished('after-restart'));
  assert.deepEqual(s.replies()[1].metadata!['launch.consumed'], [future.message.message_id]);
  assert.equal(s.receipts()[0].delivery_id, future.delivery_id);
});

test('restart recovery survives a reattach refresh of the job session kind', async t => {
  const s = await setup(t, { kind: 'turn_running' });
  await tick(); await s.lane.stop();
  await s.emit(finished('unread-before-reattach'));
  // Task 10 refreshes sessionKind from the backend before handing off a handle.
  s.ledger.updateJob(s.job.jobId, { sessionKind: 'idle' });
  const resumed = createLane(s.ledger.job(s.job.jobId)!, s.deps), future = s.message('after refresh');
  try {
    await resumed.handleMessage(future); resumed.attach(s.handle); await tick();
    assert.deepEqual(s.replies()[0].metadata!['launch.consumed'], []);
    assert.equal(s.receipts().length, 0);
    assert.equal(s.ledger.inputs(s.job.jobId, ['sent'])[0].turnSeq, 1);
    await s.emit(finished('new-after-reattach'));
    assert.deepEqual(s.replies()[1].metadata!['launch.consumed'], [future.message.message_id]);
  } finally { await resumed.stop(); }
});

test('a wake restarts a completed resumable turn iterator from its saved cursor', async t => {
  const s = await setup(t, { attach: false });
  const turns = s.handle.turns;
  let streams = 0, active = 0, maxActive = 0;
  const cursors: Array<string | undefined> = [];
  s.handle.turns = async function* (after, signal) {
    streams++; cursors.push(after?.value); active++; maxActive = Math.max(maxActive, active);
    try {
      for await (const item of turns(after, signal)) {
        yield item;
        if (item.event.type === 'process_exited') return;
      }
    } finally { active--; }
  };
  s.lane.attach(s.handle);
  await s.emit({ type: 'process_exited', at: new Date(100).toISOString(), code: 0, resumable: true });
  assert.equal(active, 0);
  const wake = s.message('resume after exit');
  await s.lane.handleMessage(wake);
  await s.emit(finished('resumed'));
  assert.equal(s.replies().length, 1);
  assert.deepEqual(s.replies()[0].metadata!['launch.consumed'], [wake.message.message_id]);
  assert.deepEqual(s.receipts(), [{ delivery_id: wake.delivery_id, state: 'processed' }]);
  assert.equal(streams, 2); assert.deepEqual(cursors, [undefined, '1']); assert.equal(maxActive, 1);
  await s.lane.stop(); assert.equal(active, 0);
});

test('launcher queued and held inputs preceding a wake stay out of the current steer', async t => {
  const s = await setup(t, { kind: 'turn_running' });
  const queued = s.message('next turn', 'wake_idle'), hold = s.message('held', 'hold'), wake = s.message('urgent');
  await s.lane.handleMessage(queued); await s.lane.handleMessage(hold); await s.lane.handleMessage(wake);
  assert.equal(s.sends.length, 1); assert.equal(s.sends[0].mode, 'steer');
  assert.deepEqual(s.sends[0].input.items.map(i => i.deliveryId), [wake.delivery_id]);
  await s.emit(finished('current'));
  assert.deepEqual(s.replies()[0].metadata!['launch.consumed'], [wake.message.message_id]);
  assert.equal(s.sends[1].mode, 'start');
  assert.deepEqual(s.sends[1].input.items.map(i => i.deliveryId), [hold.delivery_id, queued.delivery_id]);
});

test('extend delivery commits its clock, dedupe decision and receipt atomically and survives restart', async t => {
  const s = await setup(t), d = s.message('extend'); d.message.metadata['launch.control'] = 'extend';
  // Model a crash before the enclosing ingress completion with a real reopened DB.
  const root = mkdtempSync(join(tmpdir(), 'vl-control-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  await s.lane.stop();
  let ledger = openLedger(join(root, 'ledger.sqlite'), s.clock);
  ledger.createJob(s.job);
  const makeLane = () => {
    const outbox = createOutbox({ ledger, clock: s.clock, log: s.log, hub: { async send() { throw new Error('unused'); }, async receipt() {} } });
    return createLane(ledger.job(s.job.jobId)!, { ...s.deps, ledger, outbox, jobs: createJobReporter({ ledger, outbox }) });
  };
  let lane = makeLane();
  const tx = ledger.tx.bind(ledger);
  let atomic = false;
  ledger.tx = fn => tx(() => {
    const result = fn();
    if (ledger.job(s.job.jobId)!.lastActivityAt === 125) {
      atomic = ledger.kv(`lane:${s.job.jobId}`).keys('control:').length === 1 &&
        ledger.pendingOutbox(100, s.clock.now()).some(r => r.key === `vl.rc.${d.delivery_id}.processed`);
    }
    return result;
  });
  s.clock.advance(25); await lane.handleMessage(d); assert.equal(atomic, true);
  await lane.stop(); ledger.close();
  ledger = openLedger(join(root, 'ledger.sqlite'), s.clock); lane = makeLane();
  try {
    s.clock.advance(100); await lane.handleMessage(d);
    assert.equal(ledger.job(s.job.jobId)!.lastActivityAt, 125);
    assert.equal(ledger.pendingOutbox(100, s.clock.now()).filter(r => r.kind === 'receipt').length, 1);
  } finally { await lane.stop(); ledger.close(); }
});

test('interrupt delivery replay cannot interrupt a later turn, even after a lane restart', async t => {
  const s = await setup(t, { kind: 'turn_running' }), d = s.message('interrupt');
  d.message.metadata['launch.control'] = 'interrupt';
  await s.lane.handleMessage(d); assert.deepEqual(s.calls, ['interrupt']);
  await s.lane.stop();
  const resumed = createLane(s.ledger.job(s.job.jobId)!, s.deps); resumed.attach(s.handle); await tick();
  try {
    await resumed.handleMessage(s.message('later work')); await resumed.handleMessage(d);
    assert.deepEqual(s.calls, ['interrupt']);
    assert.equal(s.receipts().filter(r => r.delivery_id === d.delivery_id).length, 1);
  } finally { await resumed.stop(); }
});

test('settle control replay after the session ends retains its original processed receipt', async t => {
  const s = await setup(t), d = s.message('settle'); d.message.metadata['launch.control'] = 'settle';
  await s.lane.handleMessage(d); await s.lane.handleMessage(d);
  assert.deepEqual(s.calls, ['settle:requested']);
  assert.deepEqual(s.receipts(), [{ delivery_id: d.delivery_id, state: 'processed' }]);
});


test('an uncertain interrupt retry is fenced to its original backend turn identity', async t => {
  const s = await setup(t, { kind: 'turn_running' }), d = s.message('interrupt original');
  d.message.metadata['launch.control'] = 'interrupt';
  let turnId = 'original';
  s.handle.state = () => ({ kind: 'turn_running', turnId, since: new Date(100).toISOString() });
  s.handle.interrupt = async () => { s.calls.push(`interrupt:${turnId}`); throw new Error('crash after interrupt'); };
  await assert.rejects(s.lane.handleMessage(d), /session lane operation failed/);
  await s.lane.stop();
  turnId = 'later';
  const resumed = createLane(s.ledger.job(s.job.jobId)!, s.deps); resumed.attach(s.handle); await tick();
  try {
    await resumed.handleMessage(d);
    assert.deepEqual(s.calls, ['interrupt:original']);
    assert.deepEqual(s.receipts(), [{ delivery_id: d.delivery_id, state: 'processed' }]);
  } finally { await resumed.stop(); }
});

/** A lane whose session is not there yet, and an interrupt for it. */
async function early(t: TestContext, o: { kind?: SessionState['kind']; from?: string } = {}) {
  const s = await setup(t, { attach: false, kind: o.kind ?? 'turn_running' }), stop = (from = o.from ?? 'req') => { const d = s.message('stop', 'wake', from); d.message.metadata['launch.control'] = 'interrupt'; return d; };
  const next = async (attach = true) => { await s.lane.stop(); const lane = createLane(s.ledger.job('job_one')!, s.deps); t.after(() => lane.stop()); if (attach) { lane.attach(s.handle); await tick(); } return lane; };
  return { ...s, stop, next, attach: async () => { s.lane.attach(s.handle); await tick(); }, answers: (d: { delivery_id: string }) => s.receipts().filter(r => r.delivery_id === d.delivery_id).map(r => `${r.state} ${r.note ?? ''}`.trim()) };
}
for (const from of ['req', 'op']) test(`an interrupt of ${from === 'op' ? 'the operator' : 'the requester'} that comes before the session is there waits for it, stops what runs then, and has one receipt`, async t => {
  const s = await early(t, { from }), d = s.stop(), go = s.message('go on'); assert.equal(await s.lane.handleMessage(d), 'relayed'); await s.lane.handleMessage(go); await s.lane.handleMessage(d);
  assert.deepEqual(s.answers(d), []); let sentBefore = -1; s.handle.interrupt = async () => { s.calls.push('interrupt'); sentBefore = s.sends.length; };
  await s.attach(); assert.deepEqual(s.calls, ['interrupt']); assert.equal(sentBefore, 0); assert.deepEqual(s.answers(d), ['processed']);
  await s.lane.handleMessage(d); await s.emit(finished('one', '')); assert.deepEqual(s.calls, ['interrupt']); assert.deepEqual(s.answers(d), ['processed']); assert.deepEqual(s.sends.map(x => x.input.items.map(i => i.deliveryId)), [[go.delivery_id]]);
});
test('an interrupt that waits for the session is kept over a restart, also when the operator is not known then', async t => {
  const s = await early(t, { from: 'op' }), d = s.stop(); await s.lane.handleMessage(d); s.deps.dir = { ...s.deps.dir, isOperator: () => false }; await s.next(); assert.deepEqual(s.calls, ['interrupt']); assert.deepEqual(s.answers(d), ['processed']);
});
for (const [name, first, then, same, answer] of [['stops its turn again', 'one', 'one', true, /^processed$/], ['does not stop another turn', 'one', 'two', false, /^processed$/], ['does not stop a turn without a name, and says so', '', '', false, /^failed .*cannot tell whether.*send it again/], ['says so when only the turn that runs now has a name', '', 'two', false, /^failed .*cannot tell/], ['says so when only the turn that ran then has a name', 'one', '', false, /^failed .*cannot tell/], ['says so when the agent waits for an approval now', 'one', 'approval', false, /^failed .*cannot tell/]] as const) test(`an interrupt that waited, and whose launcher died before the answer, ${name}`, async t => {
  const s = await early(t), d = s.stop(); let turnId: string = first; s.handle.state = () => (turnId === 'approval' ? { kind: 'waiting_approval', requestIds: ['r'] } : { kind: 'turn_running', turnId, since: '' }) as SessionState; await s.lane.handleMessage(d);
  let died!: () => void; const dead = new Promise<void>(done => { died = done; }); s.handle.interrupt = async () => { s.calls.push(turnId); died(); await new Promise(() => {}); }; s.lane.attach(s.handle); await dead;
  turnId = then; s.handle.interrupt = async () => { s.calls.push(`again ${turnId}`); }; const lane = createLane(s.ledger.job('job_one')!, s.deps); t.after(() => lane.stop()); s.lane.stop = async () => {};
  lane.attach(s.handle); await tick(); assert.deepEqual(s.calls, same ? [first, 'again one'] : [first]); assert.equal(s.answers(d).length, 1); assert.match(s.answers(d)[0], answer);
});
test('an interrupt whose launcher died before it went out, and that comes again before the session is there, still stops its turn', async t => {
  const s = await early(t), d = s.stop(); s.handle.state = () => ({ kind: 'turn_running', turnId: 'one', since: '' }) as SessionState;
  s.ledger.kv('lane:job_one').set(`control:${d.delivery_id}`, JSON.stringify({ command: 'interrupt', state: 'claimed', turnSeq: 0, turnId: 'one' }));
  await s.lane.handleMessage(d); assert.deepEqual(s.answers(d), []); await s.attach(); assert.deepEqual(s.calls, ['interrupt']); assert.deepEqual(s.answers(d), ['processed']);
});
for (const reason of [undefined, 'sandbox']) test(`an interrupt is refused when the backend ${reason ? 'gives the session other permissions' : 'does not give the session back'}, also one that comes later`, async t => {
  const s = await early(t), d = s.stop(), later = s.stop(); await s.lane.handleMessage(d); await s.lane.refuse(reason); await s.lane.handleMessage(later); for (const x of [d, later]) { assert.equal(s.answers(x).length, 1); assert.match(s.answers(x)[0], reason ? /^failed .*permissions.*sandbox.*settle or cancel the job/ : /^failed .*does not give the session back.*settle or cancel the job/); }
  await s.attach(); assert.deepEqual(s.calls, []); const now = s.stop(); await s.lane.handleMessage(now); assert.deepEqual(s.calls, ['interrupt']); assert.deepEqual(s.answers(now), ['processed']);
});
test('an interrupt that waits for the session is answered once by the end of its job', async t => {
  const s = await early(t), d = s.stop(); await s.lane.handleMessage(d); await s.lane.cancel('req'); await tick(); await s.attach(); for (let n = 0; n < 5; n++) { s.clock.advance(10_000); await tick(); }
  assert.deepEqual(s.statuses().map(x => x.state), ['cancelled']); assert.deepEqual(s.answers(d), ['processed']);
});
test('an interrupt that waited is told when the backend fails with it, and does not hold up what comes behind it', async t => {
  const s = await early(t, { kind: 'idle' }), d = s.stop(), go = s.message('go on'); s.handle.interrupt = async () => { s.calls.push('interrupt'); throw new Error('unreachable'); }; await s.lane.handleMessage(d); await s.lane.handleMessage(go); await s.attach();
  assert.deepEqual(s.answers(d), ['failed internal_error']); assert.deepEqual(s.sends.map(x => x.input.items.map(i => i.deliveryId)), [[go.delivery_id]]); s.clock.advance(60_000); await tick(); assert.deepEqual(s.calls, ['interrupt']);
});
test('an interrupt that waited and was already told as failed stops nothing', async t => {
  const s = await early(t), d = s.stop(); await s.lane.handleMessage(d); s.deps.outbox.enqueue('receipt', `vl.rc.${d.delivery_id}.failed`, { delivery_id: d.delivery_id, state: 'failed', note: 'internal_error' }, 'ingress'); await s.attach(); assert.deepEqual(s.calls, []); assert.deepEqual(s.answers(d), ['failed internal_error']);
});
for (const damaged of ['{"command":"inter', 'null']) test(`a stored interrupt that cannot be read (${damaged}) does not keep the session from its messages`, async t => {
  const s = await early(t, { kind: 'idle' }), go = s.message('go on'); s.ledger.kv('lane:job_one').set('control:dly_damaged', damaged); await s.lane.handleMessage(go); await s.attach(); assert.equal(s.sends.length, 1);
});
for (const how of ['arrives', 'is given up', 'is given up, also when a write fails then'] as const) test(`an interrupt while the launch prompt is open waits until the prompt ${how}`, async t => {
  const s = await early(t, { kind: 'idle' }), before = s.stop(); let arrived!: () => void; s.ledger.addInput({ deliveryId: 'dly_launch', jobId: 'job_one', messageId: 'msg_launch', sender: 'req', text: '', priority: 'wake', createdAt: 100 }); s.ledger.markInputs(['dly_launch'], { state: 'sent', mode: 'start', turnSeq: 0 });
  s.handle.promptArrival = () => new Promise<void>(done => { arrived = done; }); const turns = s.handle.turns.bind(s.handle); if (how !== 'arrives') s.handle.turns = (after, signal) => after?.value === '0' ? turns(after, signal) : (async function* () { throw Object.assign(new Error('input_unresolved'), { cursor: '0' }); })();
  let state: SessionState = { kind: 'idle' } as SessionState; s.handle.state = () => state; await s.lane.handleMessage(before); await s.attach(); const d = s.stop(), go = s.message('go on'); await s.lane.handleMessage(d); if (how !== 'arrives') await s.lane.handleMessage(go);
  assert.deepEqual(s.calls, []); assert.deepEqual([s.answers(before), s.answers(d)], [[], []]); state = { kind: 'turn_running', turnId: 'one', since: '' } as SessionState;
  // Until the prompt is given up the agent rests. What waited behind the interrupt goes out then.
  const fails = how.endsWith('then'); let refused = 0; if (how === 'arrives') arrived(); else {
    state = { kind: 'idle' } as SessionState; const heal = gateWrites((run, sql, args) => { if (fails && !refused && sql.startsWith('INSERT INTO kv') && String(args[2]).includes('"tried"')) { refused++; throw new Error('disk full'); } return run(); }); t.after(heal);
    for (let n = 0; n < 700 && !s.calls.length; n++) { s.clock.advance(1000); await tick(); } assert.equal(refused, fails ? 1 : 0); assert.deepEqual(s.sends.map(x => x.input.items.map(i => i.deliveryId)), [[go.delivery_id]]);
  } await tick();
  assert.ok(s.calls.length >= 1); assert.deepEqual([s.answers(before), s.answers(d)], [['processed'], ['processed']]);
});
for (const restart of [false, true]) test(`the interrupt for a retired requester waits for the session as well${restart ? ', also over a restart' : ''}, and stops one turn`, async t => {
  const s = await early(t); await s.lane.control('interrupt', 'self'); await s.lane.control('interrupt', 'stranger'); assert.deepEqual(s.calls, []); if (restart) await s.next(); else await s.attach(); assert.deepEqual(s.calls, ['interrupt']); s.clock.advance(60_000); await tick(); assert.deepEqual(s.calls, ['interrupt']); assert.deepEqual(s.receipts(), []);
});
test('an interrupt for a retired requester that has stopped its turn does not stop it again behind a restart', async t => {
  const s = await early(t); s.handle.state = () => ({ kind: 'turn_running', turnId: 'one', since: '' }) as SessionState; await s.lane.control('interrupt', 'self'); await s.attach(); assert.deepEqual(s.calls, ['interrupt']); await s.next(); assert.deepEqual(s.calls, ['interrupt']);
});
/** An interrupt that waits for the launch prompt of a session that is there. */
async function beforePrompt(t: TestContext) {
  const s = await early(t, { kind: 'idle' }), d = s.stop(); let arrived!: () => void; s.ledger.addInput({ deliveryId: 'dly_launch', jobId: 'job_one', messageId: 'msg_launch', sender: 'req', text: '', priority: 'wake', createdAt: 100 }); s.ledger.markInputs(['dly_launch'], { state: 'sent', mode: 'start', turnSeq: 0 });
  s.handle.promptArrival = () => new Promise<void>(done => { arrived = done; }); await s.attach(); await s.lane.handleMessage(d); assert.deepEqual(s.answers(d), []); return { ...s, d, arrive: async () => { arrived(); await tick(); } };
}
test('a launcher that stops sends no interrupt that waited, and the next one does', async t => {
  const s = await beforePrompt(t); await s.lane.stop(); await s.arrive(); assert.deepEqual([s.calls, s.answers(s.d)], [[], []]); delete s.handle.promptArrival; await s.next(); assert.deepEqual(s.calls, ['interrupt']); assert.deepEqual(s.answers(s.d), ['processed']);
});
test('an interrupt that waited and is delivered again to a launcher that stops is left to the next one', async t => {
  const s = await early(t), d = s.stop(), heal = refuseCancel(t); await s.lane.handleMessage(d); const cancel = queueCancel(s); await s.attach(); heal(); cancel.refuse(); await s.lane.stop(); await s.lane.handleMessage(d); assert.deepEqual([s.calls, s.answers(d)], [[], []]);
  await s.next(); assert.deepEqual(s.calls, ['interrupt']); assert.deepEqual(s.answers(d), ['processed']);
});
test('an interrupt that waited does not go out beside a cancel that is queued, and does when that is refused', async t => {
  const s = await beforePrompt(t), cancel = queueCancel(s); await s.arrive(); await seconds(s, 5); assert.deepEqual([s.calls, s.answers(s.d)], [[], []]); cancel.refuse(); await seconds(s, 40); assert.deepEqual(s.calls, ['interrupt']); assert.deepEqual(s.answers(s.d), ['processed']);
});
for (const [name, kind] of [['a turn runs', 'turn_running'], ['the agent rests', 'idle']] as const) test(`when one write to the ledger fails as the session comes, no message overtakes an interrupt that waits (${name})`, async t => {
  for (let n = 1, hit = true; hit; n++) {
    const s = await early(t, { kind }), d = s.stop(), go = s.message('go on'); await s.lane.handleMessage(d); let before = -1; s.handle.interrupt = async () => { s.calls.push('interrupt'); before = s.sends.length; if (kind === 'turn_running') s.publish({ ...finished('old', ''), outcome: 'interrupted' }); };
    let seen = 0; hit = false; const heal = gateWrites(run => { if (++seen === n) { hit = true; throw new Error('injected'); } return run(); }); await s.attach(); heal(); await s.lane.handleMessage(go).catch(() => {}); await seconds(s, 40);
    assert.deepEqual([s.calls, before, s.answers(d)], [['interrupt'], 0, ['processed']], `write ${n}`); assert.deepEqual(s.sends.map(x => x.input.items.map(i => i.deliveryId)), [[go.delivery_id]], `write ${n}`); await s.lane.stop();
  }
});
test('several interrupts that waited are one for the backend, and each has its receipt', async t => {
  const s = await early(t), all = [s.stop(), s.stop('op')]; for (const d of all) await s.lane.handleMessage(d); await s.attach(); assert.deepEqual(s.calls, ['interrupt']); assert.deepEqual(all.map(s.answers), [['processed'], ['processed']]);
});
test('a turn that ends while the ledger refuses an interrupt that waited sends no message ahead of it', async t => {
  const s = await beforePrompt(t), go = s.message('go on'); await s.lane.handleMessage(go); let failed = 0; const heal = gateWrites((run, sql, args) => { if (args.some(a => typeof a === 'string' && a.includes('"tried":true'))) { failed++; throw new Error('injected'); } return run(); }); t.after(heal);
  await s.arrive(); assert.equal(failed, 1); await s.emit(finished('one', '')); assert.deepEqual([s.calls, s.sends.length], [[], 0]); heal(); await seconds(s, 5);
  assert.deepEqual(s.calls, ['interrupt']); assert.deepEqual(s.answers(s.d), ['processed']); assert.deepEqual(s.sends.map(x => x.input.items.map(i => i.deliveryId)), [[go.delivery_id]]);
});
test('several interrupts that waited are one for the backend, and each is told why it was refused', async t => {
  const s = await early(t), all = [s.stop(), s.stop('op')]; for (const d of all) await s.lane.handleMessage(d); s.handle.interrupt = async () => { s.calls.push('interrupt'); throw new CommandRefusedError('too_long', 'too long for the batch file'); };
  await s.attach(); assert.deepEqual(s.calls, ['interrupt']); assert.deepEqual(all.map(s.answers), [['failed too long for the batch file'], ['failed too long for the batch file']]);
});
test('an interrupt and a settle that wait for a session which does not come back are both answered by the end', async t => {
  const s = await early(t), d = s.stop(), end = s.stop(); end.message.metadata['launch.control'] = 'settle'; s.ledger.updateJob('job_one', { sessionRef: s.handle.ref, state: 'running' }); s.ledger.kv('lane:job_one').set('awaitingTurn', '1');
  await s.lane.handleMessage(d); await s.lane.handleMessage(end); assert.deepEqual([s.answers(d), s.answers(end)], [[], []]); await s.lane.refuse(); assert.deepEqual([s.answers(d), s.answers(end)], [['processed'], ['processed']]); assert.deepEqual(s.statuses().map(x => x.state), ['succeeded']);
});
for (const damaged of ['{"command":"inter', 'null']) test(`a stored control that cannot be read (${damaged}) does not keep a settle from ending the job, and is answered`, async t => {
  const s = await setup(t), end = s.message('settle'); end.message.metadata['launch.control'] = 'settle'; for (const id of ['damaged', 'told']) s.ledger.kv('lane:job_one').set(`control:dly_${id}`, damaged); s.deps.outbox.enqueue('receipt', 'vl.rc.dly_told.failed', { delivery_id: 'dly_told', state: 'failed', note: 'internal_error' }, 'ingress'); await s.lane.handleMessage(end);
  assert.deepEqual(s.statuses().map(x => x.state), ['succeeded']); assert.deepEqual(s.receipts().map(r => [r.delivery_id, r.state]).sort(), [[end.delivery_id, 'processed'], ['dly_damaged', 'processed'], ['dly_told', 'failed']].sort());
});
for (const [name, ends] of [['a stored control that cannot be read does not keep a settle from before a restart from ending the job', true], ['a settle from before a restart ends the job although the ledger fails once to look up its receipt', true], ['a settle from before a restart that has its receipt does not end the job', false]] as const) test(name, async t => {
  const s = await setup(t, { attach: false }), kv = s.ledger.kv('lane:job_one'); await s.lane.stop(); if (name.startsWith('a stored')) { kv.set('control:dly_!damaged', '{"command":"inter'); kv.set('control:dly_!null', 'null'); } kv.set('control:dly_end', JSON.stringify({ command: 'settle', state: 'claimed', turnSeq: 0 }));
  if (!ends) s.deps.outbox.enqueue('receipt', 'vl.rc.dly_end.processed', { delivery_id: 'dly_end', state: 'processed', note: 'not_relayed' }, 'ingress');
  const read = s.ledger.enqueued; let left = name.includes('fails once') ? 1 : 0; s.ledger.enqueued = key => { if (left && key.includes('dly_end')) { left--; throw new Error('disk failure'); } return read(key); };
  const lane = createLane(s.ledger.job('job_one')!, s.deps); t.after(() => lane.stop()); lane.attach(s.handle); await tick(); await seconds(s, 15); assert.equal(left, 0); assert.deepEqual(s.statuses().map(x => x.state), ends ? ['succeeded'] : []); assert.deepEqual(s.receipts().filter(r => r.delivery_id === 'dly_end').map(r => r.state), ['processed']);
});
for (const fails of [false, true]) test(`an interrupt that waits for the launch prompt goes out when the backend says later that a turn runs, and is asked for once${fails ? ', also when the ledger fails then' : ''}`, async t => {
  const s = await beforePrompt(t); await seconds(s, 5); assert.deepEqual([s.calls, s.answers(s.d)], [[], []]); s.handle.state = () => ({ kind: 'turn_running', turnId: 'one', since: '' }) as SessionState;
  let left = fails ? 1 : 0; t.after(gateWrites((run, sql, args) => { if (left && sql.startsWith('INSERT INTO kv') && String(args[2]).includes('"tried"')) { left--; throw new Error('disk full'); } return run(); }));
  await seconds(s, fails ? 10 : 2); assert.equal(left, 0); assert.deepEqual(s.calls, ['interrupt']); assert.deepEqual(s.answers(s.d), ['processed']); await seconds(s, 5); assert.deepEqual(s.calls, ['interrupt']);
});
test('while interrupts wait for the launch prompt the backend is asked once a second, however many wait', async t => {
  const s = await beforePrompt(t), state = s.handle.state; for (let n = 0; n < 3; n++) await s.lane.handleMessage(s.stop()); let looks = 0; s.handle.state = () => { looks++; return state(); }; await seconds(s, 20); assert.ok(looks >= 15 && looks <= 25, `${looks} looks`);
});
test('an interrupt for a requester who is gone is dropped when the session comes and the requester is back', async t => {
  const s = await early(t); let back = false; s.deps.dir.get = id => back && id === 'req' ? { peer_id: id, name: id, kind: 'session' } as ReturnType<NonNullable<typeof s.deps.dir.get>> : undefined;
  await s.lane.control('interrupt', 'self'); assert.notEqual(s.ledger.kv('lane:job_one').get('stop'), undefined); back = true; await s.attach(); assert.deepEqual(s.calls, []); assert.equal(s.ledger.kv('lane:job_one').get('stop'), undefined);
});
for (const kind of ['turn_running', 'waiting_approval'] as const) test(`an interrupt goes out at once when ${kind === 'turn_running' ? 'a turn runs' : 'the agent waits for an approval'} although the launch prompt is open`, async t => {
  const s = await beforePrompt(t), d = s.stop(); s.handle.state = () => (kind === 'turn_running' ? { kind, turnId: 'one', since: '' } : { kind, requestIds: ['r'] }) as SessionState; await s.lane.handleMessage(d); assert.deepEqual(s.calls, ['interrupt']); assert.deepEqual(s.answers(d), ['processed']);
});
test('an interrupt that waited goes out when a cancel that is queued behind it is refused after all', async t => {
  const s = await early(t), d = s.stop(), heal = refuseCancel(t); await s.lane.handleMessage(d); const cancel = queueCancel(s); await s.attach(); assert.deepEqual([s.calls, s.answers(d)], [[], []]);
  heal(); cancel.refuse(); for (let n = 0; n < 40 && !s.answers(d).length; n++) { s.clock.advance(1000); await tick(); } assert.deepEqual(s.calls, ['interrupt']); assert.deepEqual(s.answers(d), ['processed']);
});
test('an interrupt that waited for the launch prompt goes out when the idle end that found the prompt taken begins the wrap-up turn', async t => {
  const s = await promptUnsure(t, async () => true, { idle: { wrapup_turn: true } }), d = s.message('stop'); d.message.metadata['launch.control'] = 'interrupt'; await s.lane.handleMessage(d); await s.lane.settle('wrapup', 'idle_wrapup'); await seconds(s, 5);
  assert.deepEqual([s.sends.length, s.calls], [0, []]); await seconds(s, 25); assert.equal(s.sends.length, 1); assert.deepEqual(s.calls, ['interrupt']); assert.deepEqual(s.receipts().filter(r => r.delivery_id === d.delivery_id).map(r => r.state), ['processed']); assert.deepEqual(s.statuses(), []);
});
test('an interrupt that waited for the launch prompt goes out when the backend refuses the end that found the prompt taken', async t => {
  const s = await promptUnsure(t, async () => true), d = s.message('stop'), activity = s.handle.activity.bind(s.handle); d.message.metadata['launch.control'] = 'interrupt'; s.handle.activity = async () => ({ ...await activity(), turnRunning: true });
  await s.lane.handleMessage(d); assert.deepEqual(s.calls, []); s.handle.settle = async () => { throw new Error('still running'); }; await assert.rejects(s.lane.settle('requested', 'settled')); await seconds(s, 40);
  assert.deepEqual(s.calls, ['interrupt']); assert.deepEqual(s.receipts().filter(r => r.delivery_id === d.delivery_id), [{ delivery_id: d.delivery_id, state: 'processed' }]);
});
for (const [name, stored, turns, comesAgain] of [['a later turn that the backend gives the same name', { waits: true, tried: true, turnSeq: 0, turnId: 'agent' }, 1, false], ['another turn when it comes again before the session is there', { turnSeq: 0, turnId: 'one' }, 0, true]] as const) test(`an interrupt that may have gone out before the launcher died does not stop ${name}`, async t => {
  const s = await early(t), d = s.stop(); s.handle.state = () => ({ kind: 'turn_running', turnId: 'agent', since: '' }) as SessionState; s.ledger.updateJob('job_one', { turns }); s.ledger.kv('lane:job_one').set(`control:${d.delivery_id}`, JSON.stringify({ command: 'interrupt', state: 'claimed', ...stored }));
  if (comesAgain) await s.lane.handleMessage(d); assert.deepEqual(s.answers(d), []); await s.attach(); assert.deepEqual(s.calls, []); assert.deepEqual(s.answers(d), ['processed']);
});
test('an interrupt that waited and is refused behind the deadline of its job has one receipt, and nothing more is sent to the agent', async t => {
  const s = await early(t), d = s.stop(); let refuse!: () => void, enter!: () => void; const asked = new Promise<void>(done => { enter = done; }); s.ledger.kv('lane:job_one').set('wrapup', JSON.stringify({ state: 'sent', extra: {} }));
  s.handle.interrupt = () => { enter(); return new Promise((_done, fail) => { refuse = () => fail(new Error('unreachable')); }); }; await s.lane.handleMessage(d); s.lane.attach(s.handle); await asked; await s.lane.expire(); refuse(); await tick();
  assert.deepEqual(s.statuses().map(x => x.state), ['failed']); assert.deepEqual(s.answers(d), ['processed']); assert.equal(s.sends.length, 0);
});
test('a wake racing the exited iterator closing starts only one replacement pump', async t => {
  const s = await setup(t, { attach: false });
  const turns = s.handle.turns;
  let closing!: () => void;
  const closed = new Promise<void>(resolve => { closing = resolve; });
  let streams = 0, active = 0, maxActive = 0;
  s.handle.turns = async function* (after, signal) {
    streams++; active++; maxActive = Math.max(maxActive, active);
    try {
      for await (const item of turns(after, signal)) {
        yield item;
        if (item.event.type === 'process_exited') { await closed; return; }
      }
    } finally { active--; }
  };
  s.lane.attach(s.handle);
  await s.emit({ type: 'process_exited', at: new Date(100).toISOString(), code: 0, resumable: true });
  const wake = s.message('wake while old iterator closes');
  await s.lane.handleMessage(wake); assert.equal(streams, 1);
  closing(); await tick();
  await s.emit(finished('raced-resume'));
  assert.equal(s.replies().length, 1); assert.equal(streams, 2); assert.equal(maxActive, 1);
  await s.lane.stop(); assert.equal(active, 0);
});


async function nativeSession(t: TestContext, overrides: Partial<BackendCapabilities> = {}) {
  const s = await setup(t, { attach: false, kind: 'turn_running', caps: { queue: 'native', ...overrides } });
  const backend = createFakeBackend({ clock: s.clock, caps: { queue: 'native', ...overrides } });
  const handle = await backend.launch({
    jobId: s.job.jobId, tag: s.job.tag, title: s.job.title, prompt: 'initial',
    project: { alias: 'repo', repoRoot: '/repo', baseRef: 'main' }, branch: 'launch/job_one',
    preset: 'test', permissionMode: 'ask', attachments: [], env: {},
  }, { onEvent() {}, async onQuestion() { throw new Error('unused'); }, async onPermissionRequest() { throw new Error('unused'); } });
  s.lane.attach(handle); await tick();
  return { ...s, backend, nativeHandle: handle };
}

// Preserve coverage for native batches already persisted by earlier lane versions.
async function seedNativeBatch(s: Awaited<ReturnType<typeof nativeSession>>, d: ReturnType<typeof s.message>, targetTurnSeq: number) {
  await s.lane.handleMessage(d);
  const row = s.ledger.inputs(s.job.jobId,['buffered']).find(r=>r.deliveryId===d.delivery_id)!;
  const batchId = createHash('sha256').update(d.delivery_id).digest('hex').slice(0,24);
  const input = { batchId, items: [{deliveryId:row.deliveryId,messageId:row.messageId,from:row.sender,text:row.text,attachments:[]}] };
  s.ledger.kv(`lane:${s.job.jobId}`).set(`batch:${batchId}`,JSON.stringify({input,parts:{},targetTurnSeq}));
  s.ledger.markInputs([row.deliveryId],{state:'sending',mode:'queue',batchId,turnSeq:0});
  await s.nativeHandle.send(input,'queue');
  s.ledger.markInputs([row.deliveryId],{state:'sent'});
}

test('restart steer targets the active native successor before unread history replays', async t => {
  const s = await nativeSession(t), queued = s.message('next turn', 'wake_idle');
  await seedNativeBatch(s,queued,2); await s.lane.stop();
  s.backend.finishTurn(s.job.jobId, 'offline first turn');
  assert.equal(s.nativeHandle.state().kind, 'turn_running');
  const resumed = createLane(s.ledger.job(s.job.jobId)!, s.deps), urgent = s.message('urgent successor steer');
  try {
    resumed.attach(s.nativeHandle);
    // Deliberately enqueue ingress before the pump can reconcile its first event.
    await resumed.handleMessage(urgent); await tick();
    assert.equal(s.backend.sessions()[0].sent.at(-1)!.mode, 'steer');
    assert.deepEqual(s.replies()[0].metadata!['launch.consumed'], []);
    assert.ok(!s.receipts().some(r => r.delivery_id === urgent.delivery_id));
    s.backend.finishTurn(s.job.jobId, 'successor done'); await tick();
    assert.deepEqual(s.replies()[1].metadata!['launch.consumed'], [queued.message.message_id, urgent.message.message_id]);
    assert.equal(s.receipts().filter(r => r.delivery_id === urgent.delivery_id && r.state === 'processed').length, 1);
  } finally { await resumed.stop(); }
});

test('persisted separate native queue batches receive receipts only from their own finished turn across restart', async t => {
  const s = await nativeSession(t), q1 = s.message('queue one', 'wake_idle'), q2 = s.message('queue two', 'wake_idle');
  await seedNativeBatch(s,q1,2); await seedNativeBatch(s,q2,3);
  assert.equal(s.backend.sessions()[0].sent.length, 2);
  await s.lane.stop();
  const resumed = createLane(s.ledger.job(s.job.jobId)!, s.deps); resumed.attach(s.nativeHandle); await tick();
  try {
    s.backend.finishTurn(s.job.jobId, 'initial'); await tick();
    assert.equal(s.receipts().length, 0);
    s.backend.finishTurn(s.job.jobId, 'queue one done'); await tick();
    assert.deepEqual(s.replies()[1].metadata!['launch.consumed'], [q1.message.message_id]);
    assert.deepEqual(s.receipts(), [{ delivery_id: q1.delivery_id, state: 'processed' }]);
    assert.equal(s.nativeHandle.state().kind, 'turn_running');
    s.backend.finishTurn(s.job.jobId, 'queue two done'); await tick();
    assert.deepEqual(s.replies()[2].metadata!['launch.consumed'], [q2.message.message_id]);
    assert.equal(s.receipts().filter(r => r.delivery_id === q2.delivery_id && r.state === 'processed').length, 1);
  } finally { await resumed.stop(); }
});

test('hold precedes a native wake_idle batch and both are processed by the next turn', async t => {
  const s = await nativeSession(t), hold = s.message('held', 'hold'), queued = s.message('wake next', 'wake_idle');
  await s.lane.handleMessage(hold);
  assert.equal(s.backend.sessions()[0].sent.length, 0);
  await s.lane.handleMessage(queued);
  assert.equal(s.backend.sessions()[0].sent.length, 0);
  s.backend.finishTurn(s.job.jobId, 'initial'); await tick();
  assert.deepEqual(s.backend.sessions()[0].sent[0].items.map(i => i.deliveryId), [hold.delivery_id, queued.delivery_id]);
  assert.equal(s.receipts().length, 0);
  s.backend.finishTurn(s.job.jobId, 'next'); await tick();
  assert.deepEqual(s.replies()[1].metadata!['launch.consumed'], [hold.message.message_id, queued.message.message_id]);
  assert.deepEqual(s.receipts().map(r => r.delivery_id), [hold.delivery_id, queued.delivery_id]);
});

test('ordinary delivery retry after consumption and settle preserves its receipt with reopened queued ingress', async t => {
  const s = await setup(t, { attach: false }), d = s.message('ordinary input');
  const root = mkdtempSync(join(tmpdir(), 'vl-input-retry-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  let ledger = openLedger(join(root, 'ledger.sqlite'), s.clock);
  ledger.createJob(s.job);
  ledger.admit({ deliveryId: d.delivery_id, cursor: 'ingress-1', threadId: s.job.threadId,
    messageId: d.message.message_id, sender: d.message.sender, delivery: d, receivedAt: s.clock.now() });
  const makeLane = () => {
    const outbox = createOutbox({ ledger, clock: s.clock, log: s.log, hub: { async send() { throw new Error('unused'); }, async receipt() {} } });
    return createLane(ledger.job(s.job.jobId)!, { ...s.deps, ledger, outbox, jobs: createJobReporter({ ledger, outbox }) });
  };
  let lane = makeLane(); lane.attach(s.handle); await tick();
  try {
    await lane.handleMessage(d); await s.emit(finished('ordinary-done'));
    await lane.settle('requested', 'settled');
    assert.equal(await lane.handleMessage(d), 'relayed');
    await lane.stop(); ledger.close();
    ledger = openLedger(join(root, 'ledger.sqlite'), s.clock); lane = makeLane();
    assert.equal(ledger.queued(10).length, 1);
    assert.equal(await lane.handleMessage(ledger.queued(10)[0].delivery), 'relayed');
    assert.deepEqual(ledger.pendingOutbox(100, s.clock.now()).filter(r => r.kind === 'receipt').map(r => r.payload),
      [{ delivery_id: d.delivery_id, state: 'processed' }]);
    const fresh = s.message('fresh late input');
    assert.equal(await lane.handleMessage(fresh), 'refused');
    assert.deepEqual(ledger.pendingOutbox(100, s.clock.now()).filter(r => r.kind === 'receipt').at(-1)!.payload,
      { delivery_id: fresh.delivery_id, state: 'failed', note: 'session_ended' });
  } finally { await lane.stop(); ledger.close(); }
});


test('attach retries a rejected durable resend before replaying completions or dispatching fresh input', async t => {
  const s = await setup(t), original = s.message('durable original');
  const send = s.handle.send;
  s.handle.send = async (input, mode) => { await send(input, mode); throw new Error('crash after backend accepted'); };
  await assert.rejects(s.lane.handleMessage(original));
  await s.lane.stop();
  await s.emit(finished('original-offline'));
  const attempted: Array<{input: TurnInput; mode: SendMode}> = [];
  let streams = 0;
  const turns = s.handle.turns;
  s.handle.turns = async function* (after, signal) { streams++; yield* turns(after, signal); };
  s.handle.send = async (input, mode) => {
    attempted.push({ input: structuredClone(input), mode });
    if (attempted.length === 1) throw new Error('backend temporarily unavailable');
    if (input.items[0].deliveryId === original.delivery_id) return { mode }; // idempotent backend replay
    return send(input, mode);
  };
  const resumed = createLane(s.ledger.job(s.job.jobId)!, s.deps);
  try {
    resumed.attach(s.handle); await tick();
    assert.equal(attempted.length, 1);
    assert.equal(await resumed.handleMessage(original), 'relayed');
    const fresh = s.message('future input');
    assert.equal(await resumed.handleMessage(fresh), 'buffered');
    assert.equal(attempted.length, 1); assert.equal(streams, 0);
    s.clock.advance(1000); await tick();
    assert.equal(attempted.length, 3);
    assert.deepEqual(attempted[1], attempted[0]);
    assert.equal((attempted[0].input as TurnInput & {batchId?: string}).batchId,
      createHash('sha256').update(original.delivery_id).digest('hex').slice(0,24));
    assert.equal(streams, 1);
    assert.deepEqual(s.replies()[0].metadata!['launch.consumed'], [original.message.message_id]);
    assert.deepEqual(s.receipts(), [{delivery_id:original.delivery_id,state:'processed'}]);
    assert.equal(s.ledger.inputs(s.job.jobId,['sending']).length, 0);
    await s.emit(finished('fresh-finished'));
    assert.deepEqual(s.replies()[1].metadata!['launch.consumed'], [fresh.message.message_id]);
    assert.equal(s.receipts().length, 2);
    await resumed.handleMessage(original);
    s.clock.advance(1000); await tick();
    assert.equal(attempted.length, 3); assert.equal(s.replies().length, 2);
  } finally { await resumed.stop(); }
});

test('a native wake_idle followed by hold includes the hold ahead of the wake in the next turn', async t => {
  const s = await nativeSession(t), queued = s.message('wake next','wake_idle'), hold = s.message('later hold','hold');
  await s.lane.handleMessage(queued); await s.lane.handleMessage(hold);
  s.backend.finishTurn(s.job.jobId,'initial'); await tick();
  assert.equal(s.receipts().length,0);
  assert.deepEqual(s.backend.sessions()[0].sent[0].items.map(i=>i.deliveryId),[hold.delivery_id,queued.delivery_id]);
  s.backend.finishTurn(s.job.jobId,'next'); await tick();
  assert.deepEqual([...(s.replies()[1].metadata!['launch.consumed'] as string[])].sort(),[hold.message.message_id,queued.message.message_id].sort());
  assert.deepEqual(s.receipts().map(r=>r.delivery_id).sort(),[hold.delivery_id,queued.delivery_id].sort());
});


test('native next-turn input stays amendable across restart and splits at the byte cap', async t => {
  const s = await nativeSession(t,{maxInputBytes:400});
  const q1=s.message('a'.repeat(60),'wake_idle'),q2=s.message('b'.repeat(160),'wake_idle'),hold=s.message('held','hold');
  await s.lane.handleMessage(q1);await s.lane.handleMessage(q2);await s.lane.handleMessage(hold);
  assert.equal(s.backend.sessions()[0].sent.length,0);
  await s.lane.stop();
  const resumed=createLane(s.ledger.job(s.job.jobId)!,s.deps);
  try {
    resumed.attach(s.nativeHandle);await tick();
    s.backend.finishTurn(s.job.jobId,'initial');await tick();
    assert.deepEqual(s.backend.sessions()[0].sent[0].items.map(i=>i.deliveryId),[hold.delivery_id,q1.delivery_id]);
    assert.equal(s.receipts().length,0);
    s.backend.finishTurn(s.job.jobId,'first batch');await tick();
    assert.deepEqual(s.backend.sessions()[0].sent[1].items.map(i=>i.deliveryId),[q2.delivery_id]);
    assert.ok(!s.receipts().some(r=>r.delivery_id===q2.delivery_id));
    s.backend.finishTurn(s.job.jobId,'overflow');await tick();
    assert.equal(s.receipts().filter(r=>r.state==='processed').length,3);
    assert.ok(s.backend.sessions()[0].sent.every(batch=>Buffer.byteLength(batch.items.map(i=>i.text).join('\n\n'))<=400));
    await resumed.handleMessage(s.message('hold alone','hold'));await tick();
    assert.equal(s.backend.sessions()[0].sent.length,2);
  } finally {await resumed.stop();}
});

test('stopping a lane cancels its pending attach retry', async t => {
  const s=await setup(t,{attach:false}),d=s.message('pending');
  await s.lane.handleMessage(d);
  const batchId=createHash('sha256').update(d.delivery_id).digest('hex').slice(0,24);
  s.ledger.markInputs([d.delivery_id],{state:'sending',mode:'start',batchId,turnSeq:0});
  let attempts=0;
  s.handle.send=async()=>{attempts++;throw new Error('unreachable');};
  s.lane.attach(s.handle);await tick();assert.equal(attempts,1);
  s.clock.advance(1000);await tick();assert.equal(attempts,2);
  await s.lane.stop();s.clock.advance(5000);await tick();assert.equal(attempts,2);
  assert.equal(s.ledger.job(s.job.jobId)!.state,'running');
  assert.equal(s.ledger.inputs(s.job.jobId,['sending']).length,1);
});

const batchOf = (...ids: string[]) => createHash('sha256').update([...ids].sort().join('\n')).digest('hex').slice(0,24);

test('an attach flush accepted remotely but rejected locally is reconciled before its completion commits', async t => {
  const s = await setup(t, { attach: false }), d = s.message('initial input');
  assert.equal(await s.lane.handleMessage(d), 'buffered');
  const send = s.handle.send, attempted: Array<{input: TurnInput; mode: SendMode}> = [];
  s.handle.send = async (input, mode) => {
    attempted.push({ input: structuredClone(input), mode });
    if (attempted.length === 1) { await send(input, mode); throw new Error('lost ack'); }
    return { mode }; // idempotent replay of an accepted batch
  };
  s.lane.attach(s.handle); await tick();
  assert.equal(s.sends.length, 1);
  // The completion arrives before the Clock retry; it must wait for the batch.
  await s.emit(finished('accepted-turn'));
  assert.equal(s.replies().length, 0); assert.equal(s.receipts().length, 0);
  s.clock.advance(1000); await tick();
  assert.equal(attempted.length, 2); assert.deepEqual(attempted[1], attempted[0]);
  assert.equal(attempted[0].mode, 'start');
  assert.equal((attempted[0].input as TurnInput & {batchId?: string}).batchId, batchOf(d.delivery_id));
  assert.equal(s.replies().length, 1);
  assert.deepEqual(s.replies()[0].metadata!['launch.consumed'], [d.message.message_id]);
  assert.deepEqual(s.receipts(), [{ delivery_id: d.delivery_id, state: 'processed' }]);
  assert.equal(s.ledger.inputs(s.job.jobId, ['sending', 'sent']).length, 0);
});

test('a rejected ordinary send recovers through the Clock without recreating the lane', async t => {
  const s = await setup(t), d = s.message('retry me');
  const send = s.handle.send, attempted: Array<{input: TurnInput; mode: SendMode}> = [];
  s.handle.send = async (input, mode) => {
    attempted.push({ input: structuredClone(input), mode });
    if (attempted.length === 1) throw new Error('offline before acceptance');
    return send(input, mode);
  };
  await assert.rejects(s.lane.handleMessage(d));
  assert.equal(s.ledger.inputs(s.job.jobId, ['sending']).length, 1);
  s.clock.advance(1000); await tick();
  assert.equal(attempted.length, 2); assert.deepEqual(attempted[1], attempted[0]);
  assert.equal((attempted[1].input as TurnInput & {batchId?: string}).batchId, batchOf(d.delivery_id));
  assert.equal(s.sends.length, 1); assert.equal(s.ledger.inputs(s.job.jobId, ['sent']).length, 1);
  // The ingress retry finds the durable decision and sends nothing new.
  assert.equal(await s.lane.handleMessage(d), 'relayed'); assert.equal(attempted.length, 2);
  await s.emit(finished('recovered'));
  assert.equal(s.replies().length, 1);
  assert.deepEqual(s.replies()[0].metadata!['launch.consumed'], [d.message.message_id]);
  assert.deepEqual(s.receipts(), [{ delivery_id: d.delivery_id, state: 'processed' }]);
  s.clock.advance(60_000); await tick(); assert.equal(attempted.length, 2);
});

test('a rejected flush after a finished turn recovers through the Clock in order', async t => {
  const s = await setup(t, { kind: 'turn_running' }), hold = s.message('held', 'hold'), queued = s.message('next turn', 'wake_idle');
  await s.lane.handleMessage(hold); await s.lane.handleMessage(queued);
  const send = s.handle.send, attempted: Array<{input: TurnInput; mode: SendMode}> = [];
  s.handle.send = async (input, mode) => {
    attempted.push({ input: structuredClone(input), mode });
    if (attempted.length <= 2) throw new Error('offline');
    return send(input, mode);
  };
  await s.emit(finished('current'));
  assert.equal(attempted.length, 1); assert.equal(s.ledger.inputs(s.job.jobId, ['sending']).length, 2);
  s.clock.advance(1000); await tick(); assert.equal(attempted.length, 2);
  s.clock.advance(1000); await tick(); assert.equal(attempted.length, 2); // backoff doubles
  s.clock.advance(1000); await tick(); assert.equal(attempted.length, 3);
  assert.ok(attempted.every(a => JSON.stringify(a) === JSON.stringify(attempted[0])));
  assert.deepEqual(s.sends[0].input.items.map(i => i.deliveryId), [hold.delivery_id, queued.delivery_id]);
  assert.equal(s.sends[0].mode, 'start');
  await s.emit(finished('next'));
  assert.deepEqual(s.replies()[1].metadata!['launch.consumed'], [hold.message.message_id, queued.message.message_id]);
  assert.deepEqual(s.receipts().map(r => r.delivery_id), [hold.delivery_id, queued.delivery_id]);
});

test('a transient turns() failure retries on the Clock from the committed cursor with one iterator', async t => {
  const s = await setup(t, { attach: false });
  s.ledger.addInput({ deliveryId: 'dly_unread', jobId: s.job.jobId, messageId: 'msg_unread', sender: 'req', text: 'before', priority: 'wake', createdAt: 100 });
  s.ledger.markInputs(['dly_unread'], { state: 'sent', mode: 'start', turnSeq: 0 });
  const turns = s.handle.turns, cursors: Array<string | undefined> = [];
  let streams = 0, active = 0, maxActive = 0;
  s.handle.turns = async function* (after, signal) {
    const n = ++streams; cursors.push(after?.value); active++; maxActive = Math.max(maxActive, active);
    try {
      if (n === 1) throw new Error('offline');
      for await (const item of turns(after, signal)) { yield item; throw new Error('stream reset'); }
    } finally { active--; }
  };
  s.lane.attach(s.handle); await tick();
  assert.equal(streams, 1);
  await s.emit(finished('unread'));
  assert.equal(s.replies().length, 0);
  s.clock.advance(1000); await tick();
  assert.equal(streams, 2);
  assert.deepEqual(s.replies()[0].metadata!['launch.consumed'], ['msg_unread']);
  assert.deepEqual(s.receipts(), [{ delivery_id: 'dly_unread', state: 'processed' }]);
  await s.emit(finished('second'));
  s.clock.advance(1000); await tick();
  assert.equal(streams, 3); assert.deepEqual(cursors, [undefined, undefined, '1']);
  assert.equal(s.replies().length, 2); assert.equal(s.receipts().length, 1); assert.equal(maxActive, 1);
  // The third iterator failed too; stopping the lane cancels its retry.
  await s.lane.stop(); s.clock.advance(60_000); await tick();
  assert.equal(streams, 3); assert.equal(active, 0);
});
test('a backend input_too_large refusal fails just that input, splits its batch and never retries forever',async t=>{
  const s=await setup(t,{kind:'turn_running'});
  const send=s.handle.send.bind(s.handle);
  s.handle.send=async(input,mode)=>{ if(input.items.some(i=>i.text.includes('HUGE'))) throw new Error('input_too_large'); return send(input,mode); };
  const huge=s.message('HUGE \u0001'.repeat(10),'wake_idle'),small=s.message('small','wake_idle');
  await s.lane.handleMessage(huge);await s.lane.handleMessage(small);
  await s.emit(finished());
  assert.deepEqual(s.sends.map(x=>x.input.items.map(i=>i.deliveryId)),[[small.delivery_id]]);
  assert.deepEqual(s.receipts().filter(r=>r.delivery_id===huge.delivery_id),[{delivery_id:huge.delivery_id,state:'failed',note:'input_too_large'}]);
  assert.equal(s.ledger.inputs('job_one',['sending']).length,0);
  // The completion of the small input's turn is not fenced, and nothing retries the refused input.
  await s.emit(finished('turn-2'));
  assert.ok(s.receipts().some(r=>r.delivery_id===small.delivery_id && r.state==='processed'));
  s.clock.advance(120_000);await tick();
  assert.equal(s.sends.length,1);
  // A later lone input still reaches the backend.
  const next=s.message('later');await s.lane.handleMessage(next);
  assert.deepEqual(s.sends.at(-1)!.input.items.map(i=>i.deliveryId),[next.delivery_id]);
});
test('a batch file line-break or size refusal splits batches, puts the fixed way-out text in receipts and logs without secrets, and skips wrap-up', async t => {
  const s = await setup(t, { kind: 'turn_running' });
  const send = s.handle.send.bind(s.handle);
  const lineBreakDetail = 'paseo-bridge.cmd is a batch file, which cannot take an argument with a line break. Use a native .exe, or node.exe with the path of the script.';
  const tooLongDetail = 'The command with its quoting is too long for the batch file t3-bridge.cmd. Use a native .exe, or node.exe with the path of the script.';
  // Emulate a .cmd bridge where any batch (>1 item) is joined with \n\n and refused, a single item with SECRET_NL is refused for line_break, and SECRET_BIG is refused for too_long.
  s.handle.send = async (input, mode) => {
    if (input.items.length > 1 || input.items.some(i => i.text.includes('SECRET_NL'))) {
      throw new Error('input_line_break_unsupported', { cause: new CommandRefusedError('line_break', lineBreakDetail) });
    }
    if (input.items.some(i => i.text.includes('SECRET_BIG'))) {
      throw new Error('input_too_large', { cause: new CommandRefusedError('too_long', tooLongDetail) });
    }
    return send(input, mode);
  };
  const nl = s.message('SECRET_NL\nline2', 'wake_idle');
  const big = s.message('SECRET_BIG', 'wake_idle');
  const ok = s.message('plain message', 'wake_idle');
  await s.lane.handleMessage(nl);
  await s.lane.handleMessage(big);
  await s.lane.handleMessage(ok);
  await s.emit(finished());
  // The batch was split: nl and big failed with their fixed receipt notes, while ok still dispatched!
  assert.deepEqual(s.sends.map(x => x.input.items.map(i => i.deliveryId)), [[ok.delivery_id]]);
  assert.deepEqual(s.receipts().filter(r => r.delivery_id === nl.delivery_id), [
    { delivery_id: nl.delivery_id, state: 'failed', note: `input_line_break_unsupported: ${lineBreakDetail}` },
  ]);
  assert.deepEqual(s.receipts().filter(r => r.delivery_id === big.delivery_id), [
    { delivery_id: big.delivery_id, state: 'failed', note: `input_too_large: ${tooLongDetail}` },
  ]);
  const logged = s.log.text();
  assert.match(logged, /paseo-bridge\.cmd is a batch file.*Use a native \.exe/);
  assert.match(logged, /too long for the batch file t3-bridge\.cmd.*Use a native \.exe/);
  assert.ok(!logged.includes('SECRET_NL') && !logged.includes('SECRET_BIG'));
  assert.ok(!JSON.stringify(s.receipts()).includes('SECRET_NL') && !JSON.stringify(s.receipts()).includes('SECRET_BIG'));
  // Neither refused input is retried.
  s.clock.advance(120_000); await tick();
  assert.equal(s.sends.length, 1);

  // Wrap-up refusal with input_line_break_unsupported settles without retrying.
  const w = await wrapupFails(t, new Error('input_line_break_unsupported', { cause: new CommandRefusedError('line_break', lineBreakDetail) }), own => own());
  assert.deepEqual([w.ends(), w.asked(), w.calls], [[['succeeded', 'Bearer [redacted]']], 1, ['settle:wrapup']]);
});
test('an interrupt control refused with CommandRefusedError fails once with plain text in receipt and log without retrying', async t => {
  const s = await setup(t, { kind: 'turn_running' });
  const detail = 't3-bridge.cmd is a batch file, which cannot take an argument with a line break. Use a native .exe, or node.exe with the path of the script.';
  let interrupts = 0;
  s.handle.interrupt = async () => { interrupts++; throw new CommandRefusedError('line_break', detail); };
  const ctrl = threadDelivery(s.job.threadId, 'req', 'stop', 'wake');
  ctrl.message.metadata = { 'launch.control': 'interrupt' };
  await s.lane.handleMessage(ctrl);
  assert.equal(interrupts, 1);
  assert.deepEqual(s.receipts(), [{ delivery_id: ctrl.delivery_id, state: 'failed', note: detail }]);
  assert.match(s.log.text(), /t3-bridge\.cmd is a batch file.*Use a native \.exe/);
  // Redelivery of the control is already done and does not invoke interrupt again.
  await s.lane.handleMessage(ctrl);
  assert.equal(interrupts, 1);
  s.clock.advance(120_000); await tick();
  assert.equal(interrupts, 1);
});
test('a refused single-row replay clears recovering on an idle session so waiting input dispatches', async t => {
  const s = await setup(t, { attach: false, kind: 'idle' });
  const detail = 'The command with its quoting is too long for the batch file t3-bridge.cmd. Use a native .exe, or node.exe with the path of the script.';
  const bad = s.message('BAD_SINGLE'), waiting = s.message('good waiting');
  s.ledger.addInput({ deliveryId: bad.delivery_id, jobId: 'job_one', messageId: bad.message.message_id, sender: 'req', text: 'BAD_SINGLE', priority: 'wake', createdAt: 100 });
  s.ledger.addInput({ deliveryId: waiting.delivery_id, jobId: 'job_one', messageId: waiting.message.message_id, sender: 'req', text: 'good waiting', priority: 'wake', createdAt: 101 });
  s.ledger.markInputs([bad.delivery_id], { state: 'sending', mode: 'start', batchId: 'b_old', turnSeq: 0 });
  s.ledger.kv('lane:job_one').set('batch:b_old', JSON.stringify({ input: { batchId: 'b_old', items: [{ deliveryId: bad.delivery_id, messageId: bad.message.message_id, from: 'req', text: 'BAD_SINGLE', attachments: [] }] }, parts: {} }));
  s.ledger.kv('lane:job_one').set('awaitingTurn', '1');
  const send = s.handle.send.bind(s.handle);
  s.handle.send = async (input, mode) => {
    if (input.items.some(i => i.text.includes('BAD_SINGLE'))) throw new Error('input_too_large', { cause: new CommandRefusedError('too_long', detail) });
    return send(input, mode);
  };
  s.lane.attach(s.handle); await tick();
  assert.deepEqual(s.receipts(), [{ delivery_id: bad.delivery_id, state: 'failed', note: `input_too_large: ${detail}` }]);
  assert.deepEqual(s.sends.map(x => x.input.items.map(i => i.deliveryId)), [[waiting.delivery_id]]);
  await s.emit(finished('turn-1', 'waiting reply'));
  assert.ok(s.receipts().some(r => r.delivery_id === waiting.delivery_id && r.state === 'processed'));
  const later = s.message('later');
  assert.equal(await s.lane.handleMessage(later), 'relayed');
  assert.deepEqual(s.sends.at(-1)!.input.items.map(i => i.deliveryId), [later.delivery_id]);
});
test('a refused replayed batch of two returns to the buffer and splits cleanly through flush', async t => {
  const s = await setup(t, { attach: false, kind: 'idle' });
  const detail = 'The command with its quoting is too long for the batch file t3-bridge.cmd. Use a native .exe, or node.exe with the path of the script.';
  const bad = s.message('BAD_ITEM'), ok = s.message('good item');
  s.ledger.addInput({ deliveryId: bad.delivery_id, jobId: 'job_one', messageId: bad.message.message_id, sender: 'req', text: 'BAD_ITEM', priority: 'wake', createdAt: 100 });
  s.ledger.addInput({ deliveryId: ok.delivery_id, jobId: 'job_one', messageId: ok.message.message_id, sender: 'req', text: 'good item', priority: 'wake', createdAt: 101 });
  s.ledger.markInputs([bad.delivery_id, ok.delivery_id], { state: 'sending', mode: 'start', batchId: 'b_pair', turnSeq: 0 });
  s.ledger.kv('lane:job_one').set('batch:b_pair', JSON.stringify({
    input: { batchId: 'b_pair', items: [
      { deliveryId: bad.delivery_id, messageId: bad.message.message_id, from: 'req', text: 'BAD_ITEM', attachments: [] },
      { deliveryId: ok.delivery_id, messageId: ok.message.message_id, from: 'req', text: 'good item', attachments: [] },
    ] },
    parts: {},
  }));
  s.ledger.kv('lane:job_one').set('awaitingTurn', '1');
  const send = s.handle.send.bind(s.handle);
  s.handle.send = async (input, mode) => {
    if (input.items.some(i => i.text.includes('BAD_ITEM'))) throw new Error('input_too_large', { cause: new CommandRefusedError('too_long', detail) });
    return send(input, mode);
  };
  s.lane.attach(s.handle); await tick();
  assert.deepEqual(s.receipts(), [{ delivery_id: bad.delivery_id, state: 'failed', note: `input_too_large: ${detail}` }]);
  assert.deepEqual(s.sends.map(x => x.input.items.map(i => i.deliveryId)), [[ok.delivery_id]]);
  s.clock.advance(60_000); await tick();
  assert.equal(s.sends.length, 1);
});
for (const shape of ['single', 'pair'] as const) {
  test(`a refused ${shape} replay while an earlier turn has ended unread keeps that turn's number and reply before sending waiting input`, async t => {
    const s = await setup(t, { attach: false, kind: 'idle' });
    const detail = 'The command with its quoting is too long for the batch file t3-bridge.cmd. Use a native .exe, or node.exe with the path of the script.';
    const earlier = s.message('earlier'), ok = s.message('waiting ok'), bad = s.message('BAD_REPLAY');
    s.ledger.updateJob('job_one', { sessionKind: 'turn_running' });
    s.ledger.kv('lane:job_one').set('awaitingTurn', '1');
    s.ledger.addInput({ deliveryId: earlier.delivery_id, jobId: 'job_one', messageId: earlier.message.message_id, sender: 'req', text: 'earlier', priority: 'wake', createdAt: 90 });
    s.ledger.markInputs([earlier.delivery_id], { state: 'sent', mode: 'start', batchId: 'b_prev', turnSeq: 0 });
    if (shape === 'single') {
      s.ledger.addInput({ deliveryId: bad.delivery_id, jobId: 'job_one', messageId: bad.message.message_id, sender: 'req', text: 'BAD_REPLAY', priority: 'wake', createdAt: 100 });
      s.ledger.addInput({ deliveryId: ok.delivery_id, jobId: 'job_one', messageId: ok.message.message_id, sender: 'req', text: 'waiting ok', priority: 'wake', createdAt: 101 });
      s.ledger.markInputs([bad.delivery_id], { state: 'sending', mode: 'start', batchId: 'b_rep', turnSeq: 0 });
      s.ledger.kv('lane:job_one').set('batch:b_rep', JSON.stringify({ input: { batchId: 'b_rep', items: [{ deliveryId: bad.delivery_id, messageId: bad.message.message_id, from: 'req', text: 'BAD_REPLAY', attachments: [] }] }, parts: {} }));
    } else {
      // Put the valid item first: if replay split eagerly before turn 1 was read, it would send `ok` onto turn 1.
      s.ledger.addInput({ deliveryId: ok.delivery_id, jobId: 'job_one', messageId: ok.message.message_id, sender: 'req', text: 'waiting ok', priority: 'wake', createdAt: 100 });
      s.ledger.addInput({ deliveryId: bad.delivery_id, jobId: 'job_one', messageId: bad.message.message_id, sender: 'req', text: 'BAD_REPLAY', priority: 'wake', createdAt: 101 });
      s.ledger.markInputs([ok.delivery_id, bad.delivery_id], { state: 'sending', mode: 'start', batchId: 'b_rep', turnSeq: 0 });
      s.ledger.kv('lane:job_one').set('batch:b_rep', JSON.stringify({
        input: { batchId: 'b_rep', items: [
          { deliveryId: ok.delivery_id, messageId: ok.message.message_id, from: 'req', text: 'waiting ok', attachments: [] },
          { deliveryId: bad.delivery_id, messageId: bad.message.message_id, from: 'req', text: 'BAD_REPLAY', attachments: [] },
        ] },
        parts: {},
      }));
    }
    const send = s.handle.send.bind(s.handle);
    s.handle.send = async (input, mode) => {
      if (input.items.some(i => i.text.includes('BAD_REPLAY'))) throw new Error('input_too_large', { cause: new CommandRefusedError('too_long', detail) });
      return send(input, mode);
    };
    s.lane.attach(s.handle); await tick();
    // Waiting input must not dispatch before the unread completion of turn 1 is recorded.
    assert.equal(s.sends.length, 0);
    await s.emit(finished('turn-1', 'earlier reply'));
    assert.equal(s.ledger.job('job_one')!.turns, 1);
    assert.deepEqual(s.replies().map(r => [r.metadata!['launch.turn_id'], r.content.text, r.metadata!['launch.consumed']]), [['turn-1', 'earlier reply', [earlier.message.message_id]]]);
    assert.deepEqual(s.sends.map(x => x.input.items.map(i => i.deliveryId)), [[ok.delivery_id]]);
    await s.emit(finished('turn-2', 'second reply'));
    assert.equal(s.ledger.job('job_one')!.turns, 2);
    assert.deepEqual(s.receipts().filter(r => r.delivery_id === bad.delivery_id), [{ delivery_id: bad.delivery_id, state: 'failed', note: `input_too_large: ${detail}` }]);
    assert.deepEqual(s.replies().map(r => [r.metadata!['launch.turn_id'], r.content.text, r.metadata!['launch.consumed']]), [
      ['turn-1', 'earlier reply', [earlier.message.message_id]],
      ['turn-2', 'second reply', [ok.message.message_id]],
    ]);
  });
}
for (const shape of ['single', 'pair'] as const) {
  test(`a refused ${shape} replay while an earlier turn still runs keeps that turn running and sends waiting input after it finishes`, async t => {
    const s = await setup(t, { attach: false, kind: 'turn_running' });
    const detail = 'The command with its quoting is too long for the batch file t3-bridge.cmd. Use a native .exe, or node.exe with the path of the script.';
    const earlier = s.message('earlier'), ok = s.message('waiting ok', 'wake_idle'), bad = s.message('BAD_RUN', 'wake_idle');
    s.ledger.kv('lane:job_one').set('awaitingTurn', '1');
    s.ledger.addInput({ deliveryId: earlier.delivery_id, jobId: 'job_one', messageId: earlier.message.message_id, sender: 'req', text: 'earlier', priority: 'wake', createdAt: 90 });
    s.ledger.markInputs([earlier.delivery_id], { state: 'sent', mode: 'start', batchId: 'b_prev', turnSeq: 0 });
    if (shape === 'single') {
      s.ledger.addInput({ deliveryId: bad.delivery_id, jobId: 'job_one', messageId: bad.message.message_id, sender: 'req', text: 'BAD_RUN', priority: 'wake_idle', createdAt: 100 });
      s.ledger.addInput({ deliveryId: ok.delivery_id, jobId: 'job_one', messageId: ok.message.message_id, sender: 'req', text: 'waiting ok', priority: 'wake_idle', createdAt: 101 });
      s.ledger.kv('lane:job_one').set(`plan:${bad.delivery_id}`, 'queue-launcher');
      s.ledger.kv('lane:job_one').set(`plan:${ok.delivery_id}`, 'queue-launcher');
      s.ledger.markInputs([bad.delivery_id], { state: 'sending', mode: 'start', batchId: 'b_run', turnSeq: 0 });
      s.ledger.kv('lane:job_one').set('batch:b_run', JSON.stringify({ input: { batchId: 'b_run', items: [{ deliveryId: bad.delivery_id, messageId: bad.message.message_id, from: 'req', text: 'BAD_RUN', attachments: [] }] }, parts: {} }));
    } else {
      s.ledger.addInput({ deliveryId: ok.delivery_id, jobId: 'job_one', messageId: ok.message.message_id, sender: 'req', text: 'waiting ok', priority: 'wake_idle', createdAt: 100 });
      s.ledger.addInput({ deliveryId: bad.delivery_id, jobId: 'job_one', messageId: bad.message.message_id, sender: 'req', text: 'BAD_RUN', priority: 'wake_idle', createdAt: 101 });
      s.ledger.kv('lane:job_one').set(`plan:${ok.delivery_id}`, 'queue-launcher');
      s.ledger.kv('lane:job_one').set(`plan:${bad.delivery_id}`, 'queue-launcher');
      s.ledger.markInputs([ok.delivery_id, bad.delivery_id], { state: 'sending', mode: 'start', batchId: 'b_run', turnSeq: 0 });
      s.ledger.kv('lane:job_one').set('batch:b_run', JSON.stringify({
        input: { batchId: 'b_run', items: [
          { deliveryId: ok.delivery_id, messageId: ok.message.message_id, from: 'req', text: 'waiting ok', attachments: [] },
          { deliveryId: bad.delivery_id, messageId: bad.message.message_id, from: 'req', text: 'BAD_RUN', attachments: [] },
        ] },
        parts: {},
      }));
    }
    const send = s.handle.send.bind(s.handle);
    s.handle.send = async (input, mode) => {
      if (input.items.some(i => i.text.includes('BAD_RUN'))) throw new Error('input_too_large', { cause: new CommandRefusedError('too_long', detail) });
      return send(input, mode);
    };
    s.lane.attach(s.handle); await tick();
    // Turn 1 is still running, so waiting wake_idle input must not be dispatched yet.
    assert.equal(s.sends.length, 0);
    assert.equal(s.ledger.kv('lane:job_one').get('awaitingTurn'), '1');
    await s.emit(finished('turn-1', 'running reply'));
    assert.equal(s.ledger.job('job_one')!.turns, 1);
    assert.deepEqual(s.replies().map(r => [r.metadata!['launch.turn_id'], r.content.text, r.metadata!['launch.consumed']]), [['turn-1', 'running reply', [earlier.message.message_id]]]);
    assert.deepEqual(s.sends.map(x => x.input.items.map(i => i.deliveryId)), [[ok.delivery_id]]);
    await s.emit(finished('turn-2', 'after reply'));
    assert.equal(s.ledger.job('job_one')!.turns, 2);
    assert.deepEqual(s.receipts().filter(r => r.delivery_id === bad.delivery_id), [{ delivery_id: bad.delivery_id, state: 'failed', note: `input_too_large: ${detail}` }]);
    assert.deepEqual(s.replies().map(r => [r.metadata!['launch.turn_id'], r.content.text, r.metadata!['launch.consumed']]), [
      ['turn-1', 'running reply', [earlier.message.message_id]],
      ['turn-2', 'after reply', [ok.message.message_id]],
    ]);
  });
}
for (const shape of ['single', 'pair'] as const) {
  test(`a refused ${shape} replay while an earlier turn is unread keeps awaitingTurn across a second restart`, async t => {
    const s = await setup(t, { attach: false, kind: 'idle' });
    const detail = 'The command with its quoting is too long for the batch file t3-bridge.cmd. Use a native .exe, or node.exe with the path of the script.';
    const earlier = s.message('earlier'), ok = s.message('waiting ok'), bad = s.message('BAD_REPLAY');
    s.ledger.updateJob('job_one', { sessionKind: 'turn_running' });
    s.ledger.kv('lane:job_one').set('awaitingTurn', '1');
    s.ledger.addInput({ deliveryId: earlier.delivery_id, jobId: 'job_one', messageId: earlier.message.message_id, sender: 'req', text: 'earlier', priority: 'wake', createdAt: 90 });
    s.ledger.markInputs([earlier.delivery_id], { state: 'sent', mode: 'start', batchId: 'b_prev', turnSeq: 0 });
    if (shape === 'single') {
      s.ledger.addInput({ deliveryId: bad.delivery_id, jobId: 'job_one', messageId: bad.message.message_id, sender: 'req', text: 'BAD_REPLAY', priority: 'wake', createdAt: 100 });
      s.ledger.addInput({ deliveryId: ok.delivery_id, jobId: 'job_one', messageId: ok.message.message_id, sender: 'req', text: 'waiting ok', priority: 'wake', createdAt: 101 });
      s.ledger.markInputs([bad.delivery_id], { state: 'sending', mode: 'start', batchId: 'b_rep', turnSeq: 0 });
      s.ledger.kv('lane:job_one').set('batch:b_rep', JSON.stringify({ input: { batchId: 'b_rep', items: [{ deliveryId: bad.delivery_id, messageId: bad.message.message_id, from: 'req', text: 'BAD_REPLAY', attachments: [] }] }, parts: {} }));
    } else {
      s.ledger.addInput({ deliveryId: ok.delivery_id, jobId: 'job_one', messageId: ok.message.message_id, sender: 'req', text: 'waiting ok', priority: 'wake', createdAt: 100 });
      s.ledger.addInput({ deliveryId: bad.delivery_id, jobId: 'job_one', messageId: bad.message.message_id, sender: 'req', text: 'BAD_REPLAY', priority: 'wake', createdAt: 101 });
      s.ledger.markInputs([ok.delivery_id, bad.delivery_id], { state: 'sending', mode: 'start', batchId: 'b_rep', turnSeq: 0 });
      s.ledger.kv('lane:job_one').set('batch:b_rep', JSON.stringify({
        input: { batchId: 'b_rep', items: [
          { deliveryId: ok.delivery_id, messageId: ok.message.message_id, from: 'req', text: 'waiting ok', attachments: [] },
          { deliveryId: bad.delivery_id, messageId: bad.message.message_id, from: 'req', text: 'BAD_REPLAY', attachments: [] },
        ] },
        parts: {},
      }));
    }
    const send = s.handle.send.bind(s.handle);
    s.handle.send = async (input, mode) => {
      if (input.items.some(i => i.text.includes('BAD_REPLAY'))) throw new Error('input_too_large', { cause: new CommandRefusedError('too_long', detail) });
      return send(input, mode);
    };
    // Restart #1: replay refuses while turn 1 is still unread on an idle handle.
    s.lane.attach(s.handle); await tick();
    assert.equal(s.sends.length, 0);
    assert.equal(s.ledger.kv('lane:job_one').get('awaitingTurn'), '1');
    await s.lane.stop();
    // Restart #2 before turn 1 is read: waiting input must still hold until turn 1 arrives.
    const lane2 = createLane(s.ledger.job('job_one')!, s.deps); t.after(() => lane2.stop());
    lane2.attach(s.handle); await tick();
    assert.equal(s.sends.length, 0);
    await s.emit(finished('turn-1', 'earlier reply'));
    assert.equal(s.ledger.job('job_one')!.turns, 1);
    assert.deepEqual(s.replies().map(r => [r.metadata!['launch.turn_id'], r.content.text, r.metadata!['launch.consumed']]), [['turn-1', 'earlier reply', [earlier.message.message_id]]]);
    assert.deepEqual(s.sends.map(x => x.input.items.map(i => i.deliveryId)), [[ok.delivery_id]]);
    await s.emit(finished('turn-2', 'second reply'));
    assert.equal(s.ledger.job('job_one')!.turns, 2);
    assert.deepEqual(s.receipts().filter(r => r.delivery_id === bad.delivery_id), [{ delivery_id: bad.delivery_id, state: 'failed', note: `input_too_large: ${detail}` }]);
    assert.deepEqual(s.replies().map(r => [r.metadata!['launch.turn_id'], r.content.text, r.metadata!['launch.consumed']]), [
      ['turn-1', 'earlier reply', [earlier.message.message_id]],
      ['turn-2', 'second reply', [ok.message.message_id]],
    ]);
  });
}
test('failing an unconfirmed replay while an earlier turn is unread keeps awaitingTurn across a second restart', async t => {
  const s = await setup(t, { attach: false, kind: 'idle' });
  const earlier = s.message('earlier'), lost = s.message('LOST_REPLAY'), ok = s.message('waiting ok');
  s.ledger.updateJob('job_one', { sessionKind: 'turn_running' });
  s.ledger.kv('lane:job_one').set('awaitingTurn', '1');
  s.ledger.addInput({ deliveryId: earlier.delivery_id, jobId: 'job_one', messageId: earlier.message.message_id, sender: 'req', text: 'earlier', priority: 'wake', createdAt: 90 });
  s.ledger.markInputs([earlier.delivery_id], { state: 'sent', mode: 'start', batchId: 'b_prev', turnSeq: 0 });
  s.ledger.addInput({ deliveryId: lost.delivery_id, jobId: 'job_one', messageId: lost.message.message_id, sender: 'req', text: 'LOST_REPLAY', priority: 'wake', createdAt: 100 });
  s.ledger.addInput({ deliveryId: ok.delivery_id, jobId: 'job_one', messageId: ok.message.message_id, sender: 'req', text: 'waiting ok', priority: 'wake', createdAt: 101 });
  s.ledger.markInputs([lost.delivery_id], { state: 'sending', mode: 'start', batchId: 'b_lost', turnSeq: 0 });
  s.ledger.kv('lane:job_one').set('batch:b_lost', JSON.stringify({
    input: { batchId: 'b_lost', items: [{ deliveryId: lost.delivery_id, messageId: lost.message.message_id, from: 'req', text: 'LOST_REPLAY', attachments: [] }] },
    parts: {},
  }));
  const send = s.handle.send.bind(s.handle);
  s.handle.send = async (input, mode) => {
    if (input.items.some(i => i.text.includes('LOST_REPLAY'))) throw new Error('input_unresolved');
    return send(input, mode);
  };
  // Restart #1: unconfirmed replay times out after 10 minutes while turn 1 is still unread on an idle handle.
  s.lane.attach(s.handle); await tick();
  for (let left = 11 * 60_000; left > 0; left -= 5000) { s.clock.advance(5000); await tick(); }
  assert.deepEqual(s.receipts(), [{ delivery_id: lost.delivery_id, state: 'failed', note: 'unconfirmed' }]);
  assert.equal(s.sends.length, 0);
  assert.equal(s.ledger.kv('lane:job_one').get('awaitingTurn'), '1');
  await s.lane.stop();
  // Restart #2 before turn 1 is read: waiting input must still hold until turn 1 arrives.
  const lane2 = createLane(s.ledger.job('job_one')!, s.deps); t.after(() => lane2.stop());
  lane2.attach(s.handle); await tick();
  assert.equal(s.sends.length, 0);
  await s.emit(finished('turn-1', 'earlier reply'));
  assert.equal(s.ledger.job('job_one')!.turns, 1);
  const turnReplies = () => s.replies().filter(r => r.metadata?.['launch.turn_id']).map(r => [r.metadata!['launch.turn_id'], r.content.text, r.metadata!['launch.consumed']]);
  assert.deepEqual(turnReplies(), [['turn-1', 'earlier reply', [earlier.message.message_id]]]);
  assert.deepEqual(s.sends.map(x => x.input.items.map(i => i.deliveryId)), [[ok.delivery_id]]);
  await s.emit(finished('turn-2', 'second reply'));
  assert.equal(s.ledger.job('job_one')!.turns, 2);
  assert.deepEqual(turnReplies(), [
    ['turn-1', 'earlier reply', [earlier.message.message_id]],
    ['turn-2', 'second reply', [ok.message.message_id]],
  ]);
});
/** A lane whose first send is lost. `answer` is what the backend says each time the lane asks about it. */
async function lostSend(t: TestContext) {
  const s=await setup(t),send=s.handle.send.bind(s.handle),state={answer:'input_unresolved',asked:0};
  s.handle.send=async(input,mode)=>{ if(!input.items.some(i=>i.text.includes('LOST'))) return send(input,mode); if(state.asked++) throw new Error(state.answer); throw new Error('connection_closed'); };
  const lost=s.message('LOST'),later=s.message('later');
  await assert.rejects(s.lane.handleMessage(lost));assert.equal(await s.lane.handleMessage(later),'buffered');
  return {...s,state,lost,later,notes:()=>s.replies().filter(r=>r.idempotency_key.includes('.unconfirmed.')),
    async pass(ms:number){for(let left=ms;left>0;left-=5000){s.clock.advance(Math.min(left,5000));await tick();}}};
}
test('an input that stays unconfirmed for 10 minutes fails with one note, and later input moves on',async t=>{
  const s=await lostSend(t);await s.pass(9.5*60_000);
  assert.equal(s.notes().length,0);assert.equal(s.receipts().length,0);assert.equal(s.sends.length,0);
  await s.pass(90_000);
  const [note]=s.notes();assert.ok(note);assert.deepEqual(note.recipients,['req']);assert.equal(note.in_reply_to,'msg_launch');
  assert.ok(note.content.text.includes(s.lost.message.message_id));assert.match(note.content.text,/may not have reached the agent/);
  assert.deepEqual(s.receipts(),[{delivery_id:s.lost.delivery_id,state:'failed',note:'unconfirmed'}]);
  assert.deepEqual(s.sends.map(x=>x.input.items.map(i=>i.deliveryId)),[[s.later.delivery_id]]);
  const asked=s.state.asked;await s.pass(120_000);assert.equal(s.state.asked,asked);assert.equal(s.notes().length,1);
});
test('a long answer is not held as a string while it uploads',async t=>{
  // One such character makes a string take two bytes for each of its characters.
  const s=await setup(t),mib=1024*1024,data=Buffer.concat([Buffer.alloc(8*mib,'x'),Buffer.from('\u2713')]);let begun!:()=>void,finish!:()=>void;
  const uploading=new Promise<void>(resolve=>{begun=resolve;}),held=new Promise<void>(resolve=>{finish=resolve;});
  s.deps.hub.putBlob=async bytes=>{begun();await held;return {sha256:'a'.repeat(64),size:bytes.length};};
  setFlagsFromString('--expose-gc');const gc:()=>void=runInNewContext('gc'),heap=()=>{gc();gc();return process.memoryUsage().heapUsed/mib;};
  const before=heap();s.publish({...finished('long'),get finalText(){return data.toString();}});await uploading;await tick();
  const during=heap();finish();assert.ok(during-before<4,`${before} MiB, then ${during} MiB`);
  while(!s.replies().length) await tick();assert.equal(s.replies()[0].attachments![0].size,data.length);
});
test('after a restart nothing waits for the turn of an input that was given up',async t=>{
  const s=await setup(t),lost=s.message('LOST'),next=s.message('next'),send=s.handle.send.bind(s.handle);
  s.handle.send=async()=>{throw new Error('input_unresolved');};await assert.rejects(s.lane.handleMessage(lost));
  for(let n=0;n<130;n++){s.clock.advance(5000);await tick();}
  assert.deepEqual(s.receipts(),[{delivery_id:lost.delivery_id,state:'failed',note:'unconfirmed'}]);
  s.handle.send=send;await s.lane.stop();
  const again=createLane(s.ledger.job('job_one')!,s.deps);t.after(()=>again.stop());again.attach(s.handle);await tick();
  assert.equal(await again.handleMessage(next),'relayed');assert.deepEqual(s.sends.map(x=>x.input.items.map(i=>i.deliveryId)),[[next.delivery_id]]);
});
test('a turn that ended behind an unconfirmed input is reported once the lane gives that input up',async t=>{
  const s=await lostSend(t);await s.emit(finished('running-turn'));await s.pass(9.5*60_000);
  assert.equal(s.replies().filter(r=>r.metadata?.['launch.turn_id']).length,0);await s.pass(90_000);
  assert.deepEqual(s.replies().flatMap(r=>r.metadata?.['launch.turn_id'] ? [[r.metadata['launch.turn_id'],r.metadata['launch.consumed']]] : []),[['running-turn',[]]]);
  assert.equal(s.notes().length,1);assert.deepEqual(s.sends.map(x=>x.input.items.map(i=>i.deliveryId)),[[s.later.delivery_id]]);
});
test('time in which the backend could not be reached, and time before a restart, does not count toward the 10 minutes',async t=>{
  const s=await lostSend(t);await s.pass(8*60_000);
  s.state.answer='unreachable';await s.pass(60*60_000);s.state.answer='input_unresolved';await s.pass(60_000);assert.equal(s.notes().length,0);
  await s.lane.stop();
  const next=createLane(s.ledger.job('job_one')!,s.deps);t.after(()=>next.stop());next.attach(s.handle);await tick();
  await s.pass(9*60_000);assert.equal(s.notes().length,0);assert.equal(s.receipts().length,0);
  await s.pass(2*60_000);assert.equal(s.notes().length,1);assert.equal(s.sends.length,1);
});
test('hours in which the machine slept count as one minute of waiting',async t=>{
  const s=await lostSend(t);await s.pass(60_000);
  for(let n=0;n<3;n++){s.clock.advance(5*3600_000);await tick();await tick();}
  assert.equal(s.notes().length,0);assert.equal(s.receipts().length,0);
  await s.pass(10*60_000);assert.equal(s.notes().length,1);
});
test('launch instructions that stay unconfirmed for 10 minutes fail with one note, and the session goes on without them',async t=>{
  const s=await setup(t,{attach:false}),turns=s.handle.turns.bind(s.handle),from:Array<string|undefined>=[];
  s.ledger.addInput({deliveryId:'dly_launch',jobId:s.job.jobId,messageId:'msg_launch',sender:'req',text:'',priority:'wake',createdAt:100});
  s.ledger.markInputs(['dly_launch'],{state:'sent',mode:'start',turnSeq:0});s.ledger.updateJob(s.job.jobId,{sessionKind:'turn_running'});
  s.handle.turns=(after,signal)=>{from.push(after?.value);if(after?.value!=='without') return (async function*(){throw Object.assign(new Error('input_unresolved'),{cursor:'without'});})();return turns({value:'0'},signal);};
  s.lane.attach(s.handle);await tick();const later=s.message('later');assert.equal(await s.lane.handleMessage(later),'buffered');
  const pass=async(ms:number)=>{for(let left=ms;left>0;left-=5000){s.clock.advance(5000);await tick();}};
  await pass(9.5*60_000);assert.equal(s.receipts().length,0);await pass(90_000);
  const notes=s.replies().filter(r=>r.idempotency_key.includes('.unconfirmed.'));assert.equal(notes.length,1);assert.match(notes[0].content.text,/launch instructions may not have reached the agent/);
  assert.deepEqual(s.receipts(),[{delivery_id:'dly_launch',state:'failed',note:'unconfirmed'}]);
  assert.equal(from.at(-1),'without');assert.deepEqual(s.sends.map(x=>x.input.items.map(i=>i.deliveryId)),[[later.delivery_id]]);
  await s.emit(finished());assert.ok(s.receipts().some(r=>r.delivery_id===later.delivery_id&&r.state==='processed'));
});
test('a transient interrupt failure during a requester cancel retries on the Clock until the job is cancelled',async t=>{
  const s=await setup(t);
  let failures=2;const interrupt=s.handle.interrupt.bind(s.handle);
  s.handle.interrupt=async reason=>{ if(failures-->0) throw new Error('backend unreachable'); return interrupt(reason); };
  await s.lane.cancel('req');
  assert.equal(s.statuses().length,0);assert.equal(s.ledger.job('job_one')!.state,'running');
  s.clock.advance(1000);await tick();assert.equal(s.statuses().length,0);
  s.clock.advance(2000);await tick();
  assert.deepEqual(s.statuses().map(x=>x.state),['cancelled']);assert.deepEqual(s.calls,['interrupt','settle:cancel']);
});
for (const what of ['job', 'stored cancel'] as const) {
  test(`a cancel whose next try cannot read the ${what} is tried again`, async t => {
    let away = false, reads = 0;
    const s = await uploading(t, ({ ledger }) => ({ ledger: { ...ledger,
      job(id) { if (away && what === 'job') { reads++; throw new Error('disk I/O error'); } return ledger.job(id); },
      kv: ns => ({ ...ledger.kv(ns), get(k) { if (away && k === 'cancel') { reads++; throw new Error('disk I/O error'); } return ledger.kv(ns).get(k); } }) } })), interrupt = s.handle.interrupt;
    s.handle.interrupt = async () => { throw new Error('unreachable'); }; await s.lane.cancel('req'); s.handle.interrupt = interrupt;
    away = true; s.clock.advance(1000); await tick(); assert.ok(reads > 0); away = false; assert.deepEqual(s.statuses(), []);
    s.clock.advance(30_000); await tick(); assert.deepEqual(s.statuses().map(x => x.state), ['cancelled']);
  });
}
for (const waits of [true, false]) {
  test(`a wake message that could not be sent ${waits ? 'behind a long text ' : ''}is not sent again behind a cancel whose interrupt fails`, async t => {
    const s = await waitingUpload(t, { kind: 'turn_running' }), send = s.handle.send.bind(s.handle), interrupt = s.handle.interrupt;
    if (waits) { await s.emit(s.event('long')); s.handle.state = () => ({ kind: 'turn_running', turnId: 'next', since: '' }) as SessionState; }
    let tries = 0; s.handle.send = async () => { tries++; throw new Error('unreachable'); }; s.handle.interrupt = async () => { throw new Error('unreachable'); };
    const d = s.message('go on'); await assert.rejects(s.lane.handleMessage(d)); assert.equal(tries, 1); await s.lane.cancel('req'); s.handle.send = send;
    for (let n = 0; n < 6; n++) { s.clock.advance(1000); await tick(); }
    assert.equal(s.sends.length, 0); s.handle.interrupt = interrupt; s.clock.advance(30_000); await tick();
    assert.deepEqual(s.statuses().map(x => x.state), ['cancelled']); assert.equal(s.sends.length, 0);
    assert.deepEqual(s.receipts().map(r => [r.delivery_id, r.state]), [[d.delivery_id, 'failed']]);
  });
}
test('a turn that is held for a message whose answer was lost is still reported behind a cancel whose interrupt fails', async t => {
  const s = await setup(t, { kind: 'turn_running' }), send = s.handle.send.bind(s.handle), interrupt = s.handle.interrupt;
  s.handle.send = async (...args) => { await send(...args); throw new Error('answer lost'); }; s.handle.interrupt = async () => { throw new Error('unreachable'); };
  await assert.rejects(s.lane.handleMessage(s.message('go on'))); s.handle.send = send; await s.lane.cancel('req'); void s.emit(finished('T', 'the result')); await tick();
  for (let n = 0; n < 6; n++) { s.clock.advance(1000); await tick(); }
  s.handle.interrupt = interrupt; s.clock.advance(30_000); await tick();
  assert.deepEqual(s.replies().filter(r => r.metadata?.['launch.turn_id']).map(r => r.content.text), ['the result']); assert.deepEqual(s.statuses().map(x => x.state), ['cancelled']);
});
for (const how of ['cancel', 'settle'] as const) {
  test(`a turn that is held behind a cancel is reported when a ${how} ends the job right after it`, async t => {
    const s = await setup(t, { kind: 'turn_running' }), send = s.handle.send.bind(s.handle), interrupt = s.handle.interrupt;
    s.handle.send = async (...args) => { await send(...args); throw new Error('answer lost'); }; s.handle.interrupt = async () => { throw new Error('unreachable'); };
    await assert.rejects(s.lane.handleMessage(s.message('go on'))); s.handle.send = send; await s.lane.cancel('req');
    s.clock.advance(500); await tick(); void s.emit(finished('T', 'the result')); await tick(); s.handle.interrupt = interrupt;
    if (how === 'cancel') { s.clock.advance(500); await tick(); } else await s.lane.control('settle', 'req');
    assert.deepEqual(s.statuses().map(x => x.state), ['cancelled']);
    assert.deepEqual(s.replies().filter(r => r.metadata?.['launch.turn_id']).map(r => r.content.text), ['the result']);
  });
}
for (const unsure of [false, true]) {
  test(`a stored cancel is tried again although the ledger fails once when the next lane attaches${unsure ? ', and a turn that ends meanwhile is reported' : ''}`, async t => {
    const s = await setup(t, { kind: 'turn_running' }), send = s.handle.send.bind(s.handle), interrupt = s.handle.interrupt; s.handle.interrupt = async () => { throw new Error('unreachable'); };
    if (unsure) { s.handle.send = async (...args) => { await send(...args); throw new Error('answer lost'); }; await assert.rejects(s.lane.handleMessage(s.message('go on'))); s.handle.send = send; }
    await s.lane.cancel('req'); await s.lane.stop(); if (!unsure) s.handle.interrupt = interrupt;
    const next = createLane(s.ledger.job('job_one')!, s.deps), update = s.ledger.updateJob; t.after(() => next.stop());
    s.ledger.updateJob = () => { s.ledger.updateJob = update; throw new Error('disk I/O error'); };
    next.attach(s.handle); await tick(); s.clock.advance(1000); await tick();
    if (unsure) { void s.emit(finished('T', 'the result')); await tick(); s.clock.advance(1000); await tick(); s.handle.interrupt = interrupt; }
    s.clock.advance(30_000); await tick(); assert.deepEqual(s.statuses().map(x => x.state), ['cancelled']);
    assert.deepEqual(s.replies().filter(r => r.metadata?.['launch.turn_id']).map(r => r.content.text), unsure ? ['the result'] : []);
  });
}
test('a cancel whose backend I/O failed before a restart is resumed when the next lane attaches',async t=>{
  const s=await setup(t);
  s.handle.interrupt=async()=>{throw new Error('backend unreachable');};
  await s.lane.cancel('req');await s.lane.stop();
  assert.equal(s.statuses().length,0);
  const calls:string[]=[];
  const next=createLane(s.ledger.job('job_one')!,s.deps);t.after(()=>next.stop());
  next.attach({...s.handle,async interrupt(){calls.push('interrupt');},async settle(mode){calls.push(`settle:${mode}`);return {workspaceKept:true};}});
  await tick();
  assert.deepEqual(calls,['interrupt','settle:cancel']);assert.deepEqual(s.statuses().map(x=>x.state),['cancelled']);
});
test('an approval wait only the backend UI can answer posts one redacted note per turn to the requester; other progress is not posted',async t=>{
  const s=await setup(t,{kind:'turn_running'});
  const notes=()=>s.rows().filter(r=>r.kind==='send' && r.key.startsWith('vl.nt.job_one.approval_wait.')).map(r=>r.payload as SendRequest);
  await s.emit({type:'progress',turnId:'agent-1',summary:'running tests'});
  assert.equal(notes().length,0);
  await s.emit({type:'progress',turnId:'agent-1',summary:'waiting for permission in Paseo'});
  await s.emit({type:'progress',turnId:'agent-1',summary:'waiting for permission in Paseo'});
  await s.lane.notice({type:'progress',turnId:'agent-1',summary:'waiting for permission in Paseo'});
  assert.equal(notes().length,1);
  const note=notes()[0];
  assert.equal(note.in_reply_to,'msg_launch');assert.deepEqual(note.recipients,['req']);assert.match(note.content.text,/waiting for permission in Paseo/);
  // The next turn's wait gets its own note.
  await s.emit(finished('turn-1'));
  await s.lane.notice({type:'progress',turnId:'run-2',summary:'waiting for approval in T3 Bearer secret-token'});
  assert.equal(notes().length,2);assert.ok(!notes()[1].content.text.includes('secret-token'));
});
test('idle.wrapup_turn: an idle settle first runs one wrap-up turn, then settles with its redacted text as the summary',async t=>{
  const s=await setup(t,{input:{idle:{wrapup_turn:true}}});
  await s.lane.settle('wrapup','idle_wrapup',{quiescence:'proven'});
  assert.equal(s.sends.length,1);assert.equal(s.sends[0].mode,'start');assert.match(s.sends[0].input.items[0].text,/about to be settled/);
  assert.deepEqual(s.calls,[]);assert.equal(s.statuses().length,0);
  // A second idle settle while the wrap-up runs neither resends nor settles.
  await s.lane.settle('wrapup','idle_wrapup',{quiescence:'proven'});
  assert.equal(s.sends.length,1);assert.deepEqual(s.calls,[]);
  await s.emit(finished('wrap','Committed abc. Bearer leaked-token'));
  assert.deepEqual(s.calls,['settle:wrapup']);
  const out=s.statuses()[0].output as Record<string,unknown>;
  assert.equal(s.statuses()[0].state,'succeeded');assert.equal(out.ended,'idle_wrapup');assert.equal(out.quiescence,'proven');
  assert.equal(out.summary,'Committed abc. Bearer [redacted]');
  assert.equal(s.replies().length,1,'the wrap-up turn reply is posted like any turn');
});
test('a wrap-up turn that new input overtakes is not asked for again, and its text is no summary of what came later',async t=>{
  const s=await setup(t,{input:{idle:{wrapup_turn:true}}});await s.lane.settle('wrapup','idle_wrapup');assert.equal(s.sends.length,1);
  await s.lane.handleMessage(s.message('wait, more','wake_idle'));await s.emit(finished('wrap','Committed abc.'));assert.equal(s.sends.length,2);assert.deepEqual(s.statuses(),[]);
  await s.emit(finished('more','more done'));await s.lane.settle('wrapup','idle_wrapup');assert.equal(s.sends.length,2);
  assert.deepEqual(s.statuses().map(x=>x.state),['succeeded']);assert.equal((s.statuses()[0].output as Record<string,unknown>).summary,'Bearer [redacted]');
});
/** A lane that takes its session back while the wrap-up prompt has no answer. `again` stands for the backend when the prompt goes out once more. */
async function wrapupLost(t: TestContext, again: (own: () => ReturnType<SessionHandle['send']>) => ReturnType<SessionHandle['send']>) {
  let letGo = () => {}; t.after(() => letGo()); // Before the first lane stops, which waits for its send.
  const s = await setup(t, { input: { idle: { wrapup_turn: true } } }), own = s.handle.send, asked: TurnInput[] = [];
  s.handle.send = () => new Promise(resolve => { letGo = () => resolve({ mode: 'start' }); }); void s.lane.settle('wrapup', 'idle_wrapup').catch(() => {}); await tick();
  s.handle.send = async (input, mode) => { if (!input.items[0].deliveryId.startsWith('vl-wrapup-')) return own(input, mode); asked.push(input); return again(() => own(input, mode)); };
  const next = createLane(s.ledger.job('job_one')!, s.deps); t.after(() => next.stop()); next.attach(s.handle); await tick();
  return { ...s, next, asked, idle: () => next.settle('wrapup', 'idle_wrapup'), async pass(seconds: number) { for (let n = 0; n < seconds; n++) { s.clock.advance(1000); await tick(); } },
    summary: () => s.statuses().map(x => [x.state, (x.output as Record<string, unknown>).summary]) };
}
test('a wrap-up prompt whose answer was lost goes out once more under the same id, and the lane waits for its turn',async t=>{
  const s=await wrapupLost(t,own=>own());
  await s.pass(60);await s.idle();assert.deepEqual([s.asked.map(i=>i.items[0].deliveryId),s.statuses()],[['vl-wrapup-job_one'],[]]);assert.equal(s.ledger.job('job_one')!.sessionKind,'turn_running');
  await s.emit(finished('wrap','Committed abc.'));assert.deepEqual(s.summary(),[['succeeded','Committed abc.']]);
});
test('while the backend is away the wrap-up prompt is tried again with a backoff, and the lane reads its stream meanwhile',async t=>{
  let away=true;const s=await wrapupLost(t,async()=>{if(away)throw new Error('unreachable');return {mode:'start',turnId:'wrap'};}),activity=s.handle.activity;
  s.handle.activity=async()=>{if(away)throw new Error('unreachable');return activity();};await s.pass(300);assert.ok(s.asked.length>5&&s.asked.length<20,`${s.asked.length} tries`);
  assert.equal(await s.next.handleMessage(s.message('go on','wake_idle')),'buffered');away=false;await s.pass(31);const tries=s.asked.length;await s.pass(60);assert.equal(s.asked.length,tries);
  await s.emit(finished('wrap','Committed abc.'));assert.equal(s.sends.length,1,'the message has its turn');await s.emit(finished('more','more done'));assert.deepEqual(s.replies().map(r=>r.content.text),['Committed abc.','more done']);
});
for (const [name, seconds, error] of [['refuses it', 2, new SessionRefused('other permissions')], ['cannot tell for 10 minutes whether it had it', 660, new Error('input_unresolved')], ['answers and does not take it', 10, new Error('not now')], ['takes an id once and does not say when', 20, undefined], ['no longer gives it back', 2, new SessionKept('archived')]] as const) {
  test(`a session whose backend ${name} goes on without the wrap-up turn: what waits is sent, and the idle end needs no summary`, async t => {
    const waits = await wrapupLost(t, async () => { if (error) throw error; return { mode: 'start' }; }), d = waits.message('go on', 'wake_idle');
    waits.handle.activity = async () => { if (error instanceof SessionKept) throw error; return { turnRunning: false, openApprovals: 0, queuedInputs: 0, backgroundTasks: { known: 0, observable: true }, lastActivityAt: '' }; };
    await waits.next.handleMessage(d); await waits.pass(seconds); assert.deepEqual(waits.sends.map(x => x.input.items[0].deliveryId), [d.delivery_id]); const tries = waits.asked.length;
    await waits.emit(finished('more', 'more done')); assert.deepEqual(waits.receipts().map(r => r.state), ['processed']); assert.deepEqual(waits.statuses(), []);
    await waits.idle(); assert.deepEqual([waits.summary(), waits.asked.length], [[['succeeded', 'Bearer [redacted]']], tries]);
  });
}
/** A lane whose wrap-up prompt fails with `error` in the running process, and what the next tries get. */
async function wrapupFails(t: TestContext, error: Error, again: (own: () => ReturnType<SessionHandle['send']>) => ReturnType<SessionHandle['send']>, caps: Partial<BackendCapabilities> = {}) {
  const s = await setup(t, { input: { idle: { wrapup_turn: true } }, caps }), own = s.handle.send; let asked = 0;
  s.handle.send = async (input, mode) => { if (!input.items[0].deliveryId.startsWith('vl-wrapup-')) return own(input, mode); if (asked++) return again(() => own(input, mode)); throw error; };
  await s.lane.settle('wrapup', 'idle_wrapup');
  return { ...s, asked: () => asked, async pass(seconds: number) { for (let n = 0; n < seconds; n++) { s.clock.advance(1000); await tick(); } }, ends: () => s.statuses().map(x => [x.state, (x.output as Record<string, unknown>).summary]) };
}
test('a wrap-up prompt whose answer is lost in the running process is asked for again under its id, and a message waits for its turn meanwhile', async t => {
  const s = await wrapupFails(t, new Error('connection_closed'), own => own()), d = s.message('go on'); assert.deepEqual([s.calls, s.statuses(), s.asked()], [[], [], 1]);
  assert.equal(await s.lane.handleMessage(d), 'buffered'); assert.equal(s.sends.length, 0, 'nothing overtakes it'); await s.pass(2); assert.equal(s.asked(), 2); assert.equal(s.sends.length, 1);
  await s.emit(finished('wrap', 'Committed abc.')); assert.deepEqual(s.sends.map(x => x.input.items[0].deliveryId), ['vl-wrapup-job_one', d.delivery_id]); await s.emit(finished('more', 'more done')); assert.deepEqual([s.receipts().map(r => r.state), s.statuses()], [['processed'], []]);
});
test('a wrap-up prompt that the backend refuses before it goes out settles the job at once without a summary', async t => {
  for (const error of [new SessionRefused('other permissions'), new Error('input_too_large')]) { const s = await wrapupFails(t, error, own => own()); assert.deepEqual([s.ends(), s.asked(), s.calls], [[['succeeded', 'Bearer [redacted]']], 1, ['settle:wrapup']]); }
});
for (const how of ['settle', 'cancel'] as const) test(`a ${how} does not wait for a wrap-up prompt that nobody can tell the fate of, beyond the 10 s for any other turn`, async t => {
  const s = await wrapupFails(t, new Error('response_timeout'), async () => { throw new Error('input_unresolved'); }); await s.pass(5); void (how === 'settle' ? s.lane.settle('requested', 'settled') : s.lane.cancel('req')).catch(() => {});
  await tick(); await s.pass(how === 'settle' ? 12 : 1); assert.deepEqual(s.statuses().map(x => x.state), [how === 'settle' ? 'succeeded' : 'cancelled']);
});
test('a wrap-up prompt that its backend noted without starting its turn does not keep the job open', async t => {
  const s = await wrapupFails(t, new Error('disk full'), async () => ({ mode: 'start', turnId: 'never' }), { resume: 'none' }); await s.pass(20); await s.lane.settle('wrapup', 'idle_wrapup');
  assert.deepEqual(s.ends(), [['succeeded', 'Bearer [redacted]']]);
});
test('no message overtakes a wrap-up prompt that several tries leave unsure', async t => {
  let unsure = true; const s = await wrapupFails(t, new Error('response_timeout'), async own => { if (unsure) throw new Error('input_unresolved'); return own(); }), d = s.message('go on');
  await s.lane.handleMessage(d); await s.pass(20); assert.ok(s.asked() > 3); assert.deepEqual([s.sends.length, s.receipts()], [0, []]); unsure = false; await s.pass(31);
  await s.emit(finished('wrap', 'Committed abc.')); assert.deepEqual(s.sends.map(x => x.input.items[0].deliveryId), ['vl-wrapup-job_one', d.delivery_id]);
});
test('a turn that comes within 10 s of a wrap-up prompt whose fate the backend cannot tell gives the summary', async t => {
  const s = await wrapupLost(t, async () => ({ mode: 'start' })); s.handle.activity = async () => ({ turnRunning: false, openApprovals: 0, queuedInputs: 0, backgroundTasks: { known: 0, observable: true }, lastActivityAt: '' });
  await s.pass(5); await s.emit(finished('wrap', 'Committed abc.')); assert.deepEqual(s.summary(), [['succeeded', 'Committed abc.']]);
});
test('no wrap-up prompt goes out again to a session that has exited for good', async t => {
  let gone = false; const s = await wrapupLost(t, async () => { throw new Error('unreachable'); }), state = s.handle.state; s.handle.state = () => gone ? { kind: 'ended', reason: 'exited', resumable: false } : state();
  s.handle.activity = async () => { throw new Error('unreachable'); }; await s.pass(5); gone = true; const tries = s.asked.length; assert.ok(tries > 0); await s.pass(120); assert.equal(s.asked.length, tries);
});
test('an idle end that comes while the wrap-up prompt is unsure refuses no message and leaves the prompt to the next try',async t=>{
  let away=true;const s=await wrapupLost(t,async()=>{if(away)throw new Error('unreachable');return {mode:'start',turnId:'wrap'};}),activity=s.handle.activity;
  s.handle.activity=async()=>{if(away)throw new Error('unreachable');return activity();};await s.pass(100);s.handle.activity=activity;await s.idle();
  assert.equal(await s.next.handleMessage(s.message('go on','wake_idle')),'buffered');assert.deepEqual([s.receipts(),s.statuses()],[[],[]]);away=false;await s.pass(31);
  await s.emit(finished('wrap','Committed abc.'));assert.equal(s.sends.length,1);
});
test('an idle end from before a restart gives way to the wrap-up turn, whose prompt then goes out again',async t=>{
  const s=await setup(t,{input:{idle:{wrapup_turn:true}}}),kv=s.ledger.kv('lane:job_one');await s.lane.stop();
  kv.set('ending',JSON.stringify({mode:'wrapup',ended:'idle_wrapup',extra:{}}));kv.set('wrapup',JSON.stringify({state:'sent',extra:{}}));kv.set('awaitingTurn','1');
  const next=createLane(s.ledger.job('job_one')!,s.deps);t.after(()=>next.stop());next.attach(s.handle);await tick();s.clock.advance(2000);await tick();
  assert.deepEqual([s.sends.length,kv.get('ending')],[1,undefined]);await s.emit(finished('wrap','Committed abc.'));assert.deepEqual(s.statuses().map(x=>[x.state,(x.output as Record<string,unknown>).summary]),[['succeeded','Committed abc.']]);
});
test('an idle end that the ledger did not take at first leaves nothing behind that refuses a message once the wrap-up prompt is on its way',async t=>{
  let answer=()=>{};t.after(()=>answer());const s=await setup(t,{input:{idle:{wrapup_turn:true}}}),tx=s.ledger.tx;s.handle.send=()=>new Promise(resolve=>{answer=()=>resolve({mode:'start',turnId:'wrap'});});
  s.ledger.tx=()=>{throw new Error('disk full');};await s.lane.settle('wrapup','idle_wrapup');s.ledger.tx=tx;const kv=s.ledger.kv('lane:job_one');assert.notEqual(kv.get('ending'),undefined);
  s.clock.advance(2000);await tick();assert.deepEqual([kv.get('ending'),JSON.parse(kv.get('wrapup')!).state],[undefined,'sent']);
});
test('an idle end that waits for its session ends the job without a summary when the backend does not give that back',async t=>{
  const s=await setup(t,{attach:false,input:{idle:{wrapup_turn:true}}}),kv=s.ledger.kv('lane:job_one');await s.lane.stop();
  kv.set('ending',JSON.stringify({mode:'wrapup',ended:'idle_wrapup',extra:{}}));kv.set('wrapup',JSON.stringify({state:'sent',extra:{}}));kv.set('awaitingTurn','1');
  const next=createLane(s.ledger.job('job_one')!,s.deps);t.after(()=>next.stop());await next.refuse();assert.deepEqual(s.statuses().map(x=>[x.state,(x.output as Record<string,unknown>).ended]),[['succeeded','idle_wrapup']]);
});
test('an answer to the wrap-up prompt that the ledger does not take is asked for again, and its turn still ends the job',async t=>{
  const s=await setup(t,{input:{idle:{wrapup_turn:true}}}),update=s.ledger.updateJob;s.ledger.updateJob=(id,change)=>{if(change.sessionKind==='turn_running')throw new Error('disk full');return update(id,change);};
  await s.lane.settle('wrapup','idle_wrapup');s.clock.advance(1000);await tick();s.ledger.updateJob=update;for(let n=0;n<30;n++){s.clock.advance(1000);await tick();}
  assert.equal(s.ledger.job('job_one')!.sessionKind,'turn_running');assert.equal(new Set(s.sends.map(x=>x.input.items[0].deliveryId)).size,1);await s.emit(finished('wrap','Committed abc.'));assert.deepEqual(s.statuses().map(x=>x.state),['succeeded']);
});
test('a wrap-up turn that an older launcher recorded without its note is not asked for again',async t=>{
  const s=await setup(t,{input:{idle:{wrapup_turn:true}}}),kv=s.ledger.kv('lane:job_one'),own=s.handle.send;await s.emit(finished('wrap','Committed abc.'));await s.lane.stop();kv.set('wrapup',JSON.stringify({state:'sent',extra:{}}));
  s.handle.send=async(input,mode)=>input.items[0].deliveryId.startsWith('vl-wrapup-')?{mode,turnId:'wrap'}:own(input,mode); // The backend knows the id and names its turn.
  const next=createLane(s.ledger.job('job_one')!,s.deps);t.after(()=>next.stop());next.attach(s.handle);await tick();await next.handleMessage(s.message('go on'));assert.equal(s.sends.length,1);
  await s.emit(finished('more','more done'));assert.deepEqual(s.statuses(),[]);await next.settle('wrapup','idle_wrapup');assert.deepEqual(s.statuses().map(x=>x.state),['succeeded']);
});
test('the text of a wrap-up turn is no summary any more once a later turn is recorded, also when the launcher died between them',async t=>{
  const s=await setup(t,{input:{idle:{wrapup_turn:true}}}),kv=s.ledger.kv('lane:job_one');await s.lane.stop();kv.set('wrapup',JSON.stringify({state:'done',extra:{},summary:'Committed abc.'}));
  const next=createLane(s.ledger.job('job_one')!,s.deps);t.after(()=>next.stop());next.attach(s.handle);await tick();await next.handleMessage(s.message('go on'));await s.emit(finished('more','more done'));
  await next.settle('wrapup','idle_wrapup');assert.deepEqual(s.statuses().map(x=>[x.state,(x.output as Record<string,unknown>).summary]),[['succeeded','Bearer [redacted]']]);
});
test('the text of a wrap-up turn is no summary when a message waits for its own turn behind it', async t => {
  const s = await setup(t, { input: { idle: { wrapup_turn: true } } }); await s.lane.settle('wrapup', 'idle_wrapup'); await s.lane.handleMessage(s.message('go on', 'wake_idle')); await s.emit(finished('wrap', 'Committed abc.'));
  assert.deepEqual([s.sends.length, s.statuses()], [2, []]); void s.lane.settle('requested', 'settled').catch(() => {}); for (let n = 0; n < 12; n++) { await tick(); s.clock.advance(1000); } await tick();
  assert.deepEqual(s.statuses().map(x => [x.state, (x.output as Record<string, unknown>).summary]), [['succeeded', 'Bearer [redacted]']]);
});
for (const send of ['first', 'second'] as const) for (const fails of [true, false]) test(`a job that ends at its deadline while its wrap-up prompt goes out for the ${send} time stays ended when that ${fails ? 'fails' : 'works'}`, async t => {
  let answer!: () => void; const held = async () => { await new Promise<void>(resolve => { answer = resolve; }); if (fails) throw new Error('no answer'); return { mode: 'start' as const, turnId: 'wrap' }; };
  const again = send === 'second' ? await wrapupLost(t, held) : undefined, s = again ?? await setup(t, { input: { idle: { wrapup_turn: true } } }), lane = again?.next ?? s.lane;
  if (!again) { s.handle.send = held; void lane.settle('wrapup', 'idle_wrapup').catch(() => {}); await tick(); }
  await lane.expire(); answer(); await tick(); for (let n = 0; n < 5; n++) { s.clock.advance(60_000); await tick(); }
  const job = s.ledger.job('job_one')!; assert.deepEqual([job.state, job.sessionKind, s.ledger.counts().open, s.statuses().map(x => [x.state, x.output]), s.calls], ['ended', 'idle', 0, [['failed', { error: 'outcome_unknown', reason: 'deadline' }]], []]);
});
test('a job that ends at its deadline in any moment of its idle end stays ended, and asks for no wrap-up turn behind that', async t => {
  for (const unread of [false, true]) for (let step = 0; step < 40; step++) {
    const s = await setup(t, { input: { idle: { wrapup_turn: true } } }), record = s.ledger.recordTurn; if (unread) { s.ledger.recordTurn = () => { throw new Error('disk full'); }; await s.emit(finished('one', 'the result')); s.ledger.recordTurn = record; }
    let late = 0; const send = s.handle.send; s.handle.send = (input, mode) => { if (s.ledger.job('job_one')!.state === 'ended') late++; return send(input, mode); };
    const end = s.lane.settle('wrapup', 'idle_wrapup').catch(() => {}); for (let n = 0; n < step; n++) await Promise.resolve(); await s.lane.expire(); await end; await tick();
    const job = s.ledger.job('job_one')!; assert.deepEqual([job.state, s.ledger.counts().open, s.statuses().length, late], ['ended', 0, 1, 0], `step ${step}, ${unread ? 'with' : 'without'} an unread turn`);
  }
});
test('without idle.wrapup_turn an idle settle settles at once; the deadline never waits for a wrap-up turn',async t=>{
  const s=await setup(t);await s.lane.settle('wrapup','idle_wrapup');assert.equal(s.sends.length,0);assert.deepEqual(s.calls,['settle:wrapup']);
  const d=await setup(t,{input:{idle:{wrapup_turn:true}}});await d.lane.settle('wrapup','deadline');assert.equal(d.sends.length,0);assert.deepEqual(d.calls,['settle:wrapup']);
});

for (const [kind, times] of [['idle', 1], ['idle', 3], ['turn_running', 1], ['turn_running', 3]] as const) {
  test(`an input whose batch could not be recorded ${times === 1 ? 'once' : 'three times'} (session ${kind}) is sent by the lane itself, and gets one receipt`, async t => {
    const s = await setup(t, { kind }), d = s.message('follow-up'), mark = s.ledger.markInputs;
    let left: number = times; const failedAt: number[] = [];
    s.ledger.markInputs = (ids, patch) => { if (patch.state === 'sending' && left > 0) { left--; failedAt.push(s.clock.now()); throw new Error('disk full'); } mark(ids, patch); };
    await assert.rejects(s.lane.handleMessage(d));
    assert.deepEqual(s.ledger.inputs(s.job.jobId, ['buffered']).map(r => r.deliveryId), [d.delivery_id]); assert.equal(s.sends.length, 0);
    for (let n = 0; n < 20; n++) { s.clock.advance(500); await tick(); }
    assert.deepEqual(failedAt.map(at => at - 100), [0, 1000, 3000].slice(0, times), 'each wait is twice as long');
    assert.deepEqual(s.sends.map(b => [b.mode, b.input.items.map(i => i.deliveryId)]), [[kind === 'idle' ? 'start' : 'steer', [d.delivery_id]]]);
    assert.equal(s.receipts().length, 0);
    await s.emit(finished('answered')); s.clock.advance(120_000); await tick();
    assert.deepEqual(s.receipts(), [{ delivery_id: d.delivery_id, state: 'processed' }]);
    assert.equal(s.sends.length, 1); assert.equal(s.replies().length, 1);
  });
}

test('a turn stream that breaks after each event it delivered is read again after a second every time', async t => {
  const s = await setup(t, { attach: false }); let reads = 0;
  s.handle.turns = async function* () { reads++; yield { cursor: { value: String(reads) }, event: { type: 'progress', turnId: 'turn-1', summary: 'working' } }; throw new Error('stream lost'); };
  s.lane.attach(s.handle); await tick(); assert.equal(reads, 1);
  for (let n = 2; n <= 10; n++) { s.clock.advance(1000); await tick(); assert.equal(reads, n); }
});
test('a cancel ahead of the attach in the queue: the job stays ended, and the late handle is settled once', async t => {
  const s = await setup(t, { attach: false }), cancelled = s.lane.cancel('req');
  s.lane.attach(s.handle); await cancelled; await tick();
  assert.deepEqual(s.calls, ['settle:cancel']);
  const job = s.ledger.job(s.job.jobId)!;
  assert.deepEqual([job.state, job.terminal, job.reattachPending], ['ended', 'cancelled', false]);
  assert.equal(s.ledger.counts().open, 0); assert.equal(s.ended(), 1);
  assert.deepEqual(s.statuses().map(r => r.state), ['cancelled']);
});

test('a late handle that cannot be settled stays marked, so that the retries settle it', async t => {
  const s = await setup(t, { attach: false }), cancelled = s.lane.cancel('req');
  s.handle.settle = async () => { throw new Error('offline'); };
  s.lane.attach(s.handle); await cancelled; await tick();
  const job = s.ledger.job(s.job.jobId)!;
  assert.deepEqual([job.state, job.reattachPending], ['ended', true]); assert.equal(s.ledger.counts().open, 0);
  assert.ok(s.log.entries.some(e => e.msg === 'late session cleanup unavailable' && e.meta!.jobId === s.job.jobId));
});

/** The ledger refuses the write that ends the job, the first `times` times. */
function refuseEnd(s: Awaited<ReturnType<typeof setup>>, times = Infinity) {
  const update = s.ledger.updateJob; let left = times;
  s.ledger.updateJob = (id, patch) => { if (patch.sessionKind === 'ended' && left-- > 0) throw new Error('disk full'); update(id, patch); };
  return () => { left = 0; };
}
/** A turn that has ended is held for a message whose answer was lost. */
async function heldTurn(t: TestContext, text = 'the result') {
  const s = await setup(t, { kind: 'turn_running' }), send = s.handle.send.bind(s.handle), d = s.message('go on'); let lost = true;
  s.handle.send = async (...args) => { if (lost) throw new Error('answer lost'); return send(...args); };
  await assert.rejects(s.lane.handleMessage(d)); s.publish(finished('T', text)); await tick(); assert.equal(s.ledger.job('job_one')!.turns, 0);
  return { ...s, d, answers: () => { lost = false; }, stored: () => s.ledger.kv('lane:job_one').get('held') };
}
/** An end whose first try met the end of a turn (ACP), so it waits for the next one. The backend answers that with `again`. */
async function unfinishedEnd(t: TestContext, resume: BackendCapabilities['resume'], again: () => Promise<void>, o: { unread?: true; endless?: () => void } = {}) {
  const s = await setup(t, { kind: 'turn_running', caps: { resume }, input: { deliver: { push_branch: true } } }), end = s.handle.settle, turns = s.handle.turns; let tries = 0;
  s.ledger.kv('lane:job_one').set('awaitingTurn', '1');
  if (o.unread) s.handle.turns = async function* (after, signal) { for await (const x of turns(after, signal)) if (x.event.type !== 'turn_finished') yield x; };
  if (o.endless) { // Each event stands behind something else that the lane has to do, so one is always in hand.
    const { activity } = s.handle; s.handle.activity = async () => { await new Promise<void>(resolve => { setImmediate(resolve); }); return activity(); };
    s.handle.turns = async function* (_after, signal) { for (let i = 1; !signal?.aborted; i++) { o.endless!(); void s.lane.activity().catch(() => {}); yield { cursor: { value: String(i) }, event: { type: 'progress', turnId: 'T', summary: `step ${i}` } }; } };
  }
  s.handle.settle = async mode => { if (++tries === 1) { s.publish(finished('T', 'the result')); throw new SettleUnfinished('turn_ended'); } await again(); return end(mode); };
  await s.lane.settle('requested', 'settled').catch(() => {}); await tick(); assert.deepEqual(s.statuses(), []);
  return { ...s, tries: () => tries, open: () => s.ledger.job('job_one')!.state !== 'ended' };
}
test('a launcher that stops finishes an end that waits for its next try when nobody can resume the session, and leaves it to the next launcher otherwise', async t => {
  const gone = await unfinishedEnd(t, 'none', async () => {}); await gone.lane.stop();
  assert.deepEqual([gone.tries(), lastEnd(gone), results(gone)], [2, [['succeeded', 'settled']], ['the result']]);
  const kept = await unfinishedEnd(t, 'transcript', async () => {}); await kept.lane.stop();
  assert.deepEqual([kept.tries(), kept.open(), results(kept)], [1, true, ['the result']]); assert.ok(kept.ledger.kv('lane:job_one').get('ending'));
});
test('a launcher that stops does not wait for a turn that the stream does not give when nobody can resume the session', async t => {
  const s = await unfinishedEnd(t, 'none', async () => {}, { unread: true }); await s.lane.stop();
  assert.deepEqual([s.tries(), lastEnd(s), results(s)], [2, [['succeeded', 'settled']], []]);
});
test('a launcher that stops waits 10 s at most for the last try of an end that the backend does not answer, and keeps that end', async t => {
  let letGo = () => {}; t.after(() => letGo());
  const s = await unfinishedEnd(t, 'none', () => new Promise(resolve => { letGo = resolve; })); let stopped = false; void s.lane.stop().then(() => { stopped = true; });
  await tick(); assert.equal(s.tries(), 2); await seconds(s, 9); assert.equal(stopped, false); await seconds(s, 1); assert.equal(stopped, true);
  assert.equal(s.open(), true); assert.ok(s.ledger.kv('lane:job_one').get('ending')); assert.deepEqual(results(s), ['the result']);
});
test('a launcher that stops waits 10 s at most when the end that is under way gets no answer, and does not ask again', async t => {
  let letGo = () => {}, tries = 0, stopped = false; t.after(() => letGo()); // Before the hook that stops the lane.
  const s = await setup(t, { caps: { resume: 'none' } });
  s.handle.settle = () => { tries++; return new Promise((_resolve, reject) => { letGo = () => reject(new SettleUnfinished('dead')); }); };
  void s.lane.settle('requested', 'settled').catch(() => {}); await tick(); void s.lane.stop().then(() => { stopped = true; });
  await seconds(s, 9); assert.equal(stopped, false); await seconds(s, 1); assert.deepEqual([stopped, tries, s.statuses()], [true, 1, []]);
});
test('a launcher that stops waits for a push that has begun as long as it takes', async t => {
  let pushes = 0; const s = await unfinishedEnd(t, 'none', async () => {}); let arrived!: () => void, stopped = false;
  s.deps.deliver = () => { pushes++; return new Promise(resolve => { arrived = () => resolve({ pushed: true, started: true }); }); };
  void s.lane.stop().then(() => { stopped = true; }); await seconds(s, 40); assert.deepEqual([stopped, pushes], [false, 1]);
  arrived(); await tick(); assert.deepEqual([stopped, pushes, (s.statuses()[0].output as Record<string, unknown>).pushed], [true, 1, true]);
});
test('a launcher that stops during an end that meets the end of a turn posts that turn when nobody can resume the session', async t => {
  const s = await setup(t, { kind: 'turn_running', caps: { resume: 'none' } }), end = s.handle.settle; let tries = 0, meets!: () => void; s.ledger.kv('lane:job_one').set('awaitingTurn', '1');
  s.handle.settle = mode => ++tries > 1 ? end(mode) : new Promise((_resolve, reject) => { meets = () => { s.publish(finished('T', 'the result')); reject(new SettleUnfinished('turn_ended')); }; });
  void s.lane.settle('wrapup', 'deadline').catch(() => {}); await tick(); const stopped = s.lane.stop(); await tick(); meets(); await stopped;
  assert.deepEqual([tries, lastEnd(s), results(s)], [2, [['succeeded', 'deadline']], ['the result']]);
});
for (const stop of ['during that end', 'during that end, with the lane still busy,', 'directly behind it'] as const) test(`a launcher that stops ${stop} posts the last turn also when other events of the turn stand before its end`, async t => {
  const s = await setup(t, { kind: 'turn_running', caps: { resume: 'none' } }), end = s.handle.settle; let tries = 0, meets!: () => void; s.ledger.kv('lane:job_one').set('awaitingTurn', '1');
  s.handle.settle = mode => ++tries > 1 ? end(mode) : new Promise((_resolve, reject) => { meets = () => {
    for (const summary of ['one', 'two', 'three']) s.publish({ type: 'progress', turnId: 'T', summary }); s.publish(finished('T', 'the result')); reject(new SettleUnfinished('turn_ended'));
  }; });
  const ending = s.lane.settle('requested', 'settled').catch(() => {}); await tick(); let stopped = stop.startsWith('during') ? s.lane.stop() : undefined;
  if (stop.includes('busy')) { // The lane does this behind the first of the two tries, before it looks at the events.
    const { activity } = s.handle; let asked = 0; s.handle.activity = async () => { if (asked++) await new Promise(resolve => setTimeout(resolve, 30)); return activity(); }; void s.lane.activity().catch(() => {});
  }
  meets(); await ending; stopped ??= s.lane.stop(); await stopped;
  assert.deepEqual([tries, lastEnd(s), results(s)], [2, [['succeeded', 'settled']], ['the result']]);
});
for (const stop of ['during that end', 'directly behind it'] as const) test(`a launcher that stops ${stop} posts the last turn also behind more events than the lane looks at one by one`, async t => {
  const s = await setup(t, { kind: 'turn_running', caps: { resume: 'none' } }), end = s.handle.settle; let tries = 0, meets!: () => void; s.ledger.kv('lane:job_one').set('awaitingTurn', '1');
  s.handle.settle = mode => ++tries > 1 ? end(mode) : new Promise((_resolve, reject) => { meets = () => {
    for (let i = 1; i <= 250; i++) s.publish({ type: 'progress', turnId: 'T', summary: `step ${i}` }); s.publish(finished('T', 'the result')); reject(new SettleUnfinished('turn_ended'));
  }; });
  const ending = s.lane.settle('requested', 'settled').catch(() => {}); await tick(); let stopped = stop === 'during that end' ? s.lane.stop() : undefined;
  meets(); await ending; stopped ??= s.lane.stop(); await stopped; // Each turn of the event loop lets many events through, so the bound of 100 is enough.
  assert.deepEqual([tries, lastEnd(s), results(s)], [2, [['succeeded', 'settled']], ['the result']]);
});
for (const stop of ['during that end', 'directly behind it'] as const) test(`a launcher that stops ${stop} posts the turn of a message that came between the look of the idle clock and the end`, async t => {
  const s = await setup(t, { caps: { resume: 'none' } }), end = s.handle.settle, d = s.message('one more'); let tries = 0, meets!: () => void;
  s.handle.settle = mode => ++tries > 1 ? end(mode) : new Promise((_resolve, reject) => { meets = () => {
    s.publish({ type: 'progress', turnId: 'T', summary: 'one' }); s.publish(finished('T', 'the result', [d.delivery_id])); reject(new SettleUnfinished('turn_ended'));
  }; });
  const sent = s.lane.handleMessage(d), ending = s.lane.settle('wrapup', 'idle_wrapup', { quiescence: 'proven' }).catch(() => {}); await sent; await tick(); assert.deepEqual([s.sends.length, tries], [1, 1]);
  let stopped = stop === 'during that end' ? s.lane.stop() : undefined; meets(); await ending; stopped ??= s.lane.stop(); await stopped;
  assert.deepEqual([tries, lastEnd(s), results(s)], [2, [['succeeded', 'idle_wrapup']], ['the result']]); assert.deepEqual(s.receipts().map(r => [r.delivery_id, r.state]), [[d.delivery_id, 'processed']]);
});
test('a launcher that stops waits 10 s at most for what the lane has to do before the last events of the turn', async t => {
  const s = await setup(t, { kind: 'turn_running', caps: { resume: 'none' } }); let meets!: () => void, tries = 0, stopped = false; s.ledger.kv('lane:job_one').set('awaitingTurn', '1');
  s.handle.settle = () => { tries++; return new Promise((_resolve, reject) => { meets = () => { s.publish({ type: 'progress', turnId: 'T', summary: 'one' }); s.publish(finished('T', 'the result')); reject(new SettleUnfinished('turn_ended')); }; }); };
  void s.lane.settle('requested', 'settled').catch(() => {}); await tick(); void s.lane.stop().then(() => { stopped = true; });
  const { activity } = s.handle; let asked = 0; s.handle.activity = () => asked++ ? new Promise(() => {}) : activity(); void s.lane.activity().catch(() => {});
  meets(); await tick(); await seconds(s, 9); assert.deepEqual([stopped, asked], [false, 2]); await seconds(s, 1); assert.deepEqual([stopped, tries, s.statuses()], [true, 1, []]); assert.ok(s.ledger.kv('lane:job_one').get('ending'));
});
/** An activity probe, as the idle clock makes, that holds the lane until free() is called. */
async function busyLane(s: Awaited<ReturnType<typeof setup>>) {
  const { activity } = s.handle; let free!: () => void; const held = new Promise<void>(resolve => { free = resolve; }); let first = true;
  s.handle.activity = async () => { if (first) { first = false; await held; } return activity(); }; void s.lane.activity().catch(() => {}); await tick(); return free;
}
for (const ended of ['deadline', 'idle_wrapup'] as const) test(`a launcher that stops while an end (${ended}) still waits behind other work of the lane gives it its last tries too when nobody can resume the session`, async t => {
  const s = await setup(t, { kind: 'turn_running', caps: { resume: 'none' } }), end = s.handle.settle; let tries = 0; s.ledger.kv('lane:job_one').set('awaitingTurn', '1');
  s.handle.settle = async mode => { if (++tries > 1) return end(mode); s.publish(finished('T', 'the result')); throw new SettleUnfinished('turn_ended'); };
  const free = await busyLane(s); void s.lane.settle('wrapup', ended).catch(() => {}); const stopped = s.lane.stop(); await tick(); assert.equal(tries, 0); free(); await stopped;
  assert.deepEqual([tries, lastEnd(s), results(s)], [2, [['succeeded', ended]], ['the result']]);
});
test('a launcher that stops waits 10 s at most for the work before an end that still waits, and then tries that end', async t => {
  let free = () => {}, stopped = false; t.after(() => free()); // Before the hook that stops the lane.
  const s = await setup(t, { caps: { resume: 'none' } }); free = await busyLane(s);
  void s.lane.settle('wrapup', 'deadline').catch(() => {}); void s.lane.stop().then(() => { stopped = true; });
  await seconds(s, 9); assert.deepEqual([stopped, s.statuses()], [false, []]); await seconds(s, 1); assert.deepEqual([stopped, lastEnd(s)], [true, [['succeeded', 'deadline']]]);
});
for (const what of ['event', 'turn'] as const) test(`a launcher that stops within the second after the ledger refused an ${what === 'event' ? 'event of the last turn' : 'end of the last turn'} posts that turn when nobody can resume the session`, async t => {
  const s = await setup(t, { kind: 'turn_running', caps: { resume: 'none' } }), end = s.handle.settle, { updateJob, recordTurn } = s.ledger; let tries = 0, refused = 0; s.ledger.kv('lane:job_one').set('awaitingTurn', '1');
  if (what === 'event') s.ledger.updateJob = (id, patch) => { if (patch.turnCursor !== undefined && !refused++) throw new Error('disk full'); updateJob(id, patch); };
  else s.ledger.recordTurn = (...args) => { if (!refused++) throw new Error('disk full'); return recordTurn(...args); };
  s.handle.settle = async mode => { if (++tries > 1) return end(mode); s.publish({ type: 'progress', turnId: 'T', summary: 'one' }); s.publish(finished('T', 'the result')); throw new SettleUnfinished('turn_ended'); };
  await s.lane.settle('requested', 'settled').catch(() => {}); await tick(); assert.deepEqual([refused, results(s)], [1, []]); await s.lane.stop();
  assert.deepEqual([tries, lastEnd(s), results(s), s.ledger.job('job_one')!.turns], [2, [['succeeded', 'settled']], ['the result'], 1]);
});
for (const refused of [false, true]) test(`a launcher that stops does not start a broken stream again when ${refused ? 'the backend has refused the end of the job' : 'no end of the job was asked for'}`, async t => {
  const s = await setup(t, { kind: 'turn_running', caps: { resume: 'none' } }), { updateJob } = s.ledger, { turns, send } = s.handle; let streams = 0, broken = 0, answer!: () => void;
  if (refused) { s.handle.settle = async () => { throw new Error('busy'); }; await assert.rejects(s.lane.settle('wrapup', 'idle_wrapup')); await tick(); }
  s.handle.turns = (after, signal) => { streams++; return turns(after, signal); }; s.ledger.updateJob = (id, patch) => { if (patch.turnCursor !== undefined && !broken++) throw new Error('disk full'); updateJob(id, patch); };
  await s.emit({ type: 'progress', turnId: 'T', summary: 'one' }); assert.equal(broken, 1); const before = streams;
  // The answer to a message asks for the stream.
  s.handle.send = async (...args) => { await new Promise<void>(resolve => { answer = resolve; }); return send(...args); }; void s.lane.handleMessage(s.message('go on')).catch(() => {}); await tick();
  const stopped = s.lane.stop(); await tick(); answer(); await stopped; assert.deepEqual([s.sends.length, streams - before, s.statuses()], [1, 0, []]);
});
test('a launcher that stops ends a download of the lane at once when no end of the job was asked for', async t => {
  const s = await setup(t, { caps: { resume: 'none' } }), d = s.message('preview'); let stopped = false, stop = () => {}; t.after(() => stop());
  d.message.content.truncated = true; d.message.attachments = [{ name: 'message.md', sha256: 'b'.repeat(64), size: 40, media_type: 'text/markdown', blob_id: 'blob_one' }];
  s.deps.hub.fetchBlob = (_locator, { signal }) => new Promise((_resolve, reject) => { stop = () => reject(new Error('aborted')); signal!.addEventListener('abort', stop); });
  void s.lane.handleMessage(d).catch(() => {}); await tick(); void s.lane.stop().then(() => { stopped = true; }); await tick(); assert.equal(stopped, true); // The clock stands still.
});
test('a launcher that stops opens no stream that would begin with the launch prompt when the backend refuses one end and another waits', async t => {
  const s = await setup(t, { attach: false, caps: { resume: 'none' } }), { turns } = s.handle; let streams = 0, answer = () => {}; t.after(() => answer());
  s.handle.promptArrival = () => new Promise(() => {}); s.handle.promptTaken = async () => { throw new Error('input_unresolved'); };
  s.handle.turns = (after, signal) => { streams++; return turns(after, signal); }; // As with Codex, this sends the prompt.
  s.handle.settle = () => new Promise((_resolve, reject) => { answer = () => reject(new Error('busy')); });
  const next = createLane(s.job, s.deps); next.attach(s.handle); await tick(); const before = streams;
  void next.settle('cancel', 'requester_retired').catch(() => {}); await tick(); void next.settle('wrapup', 'expired').catch(() => {});
  const stopped = next.stop(); await tick(); answer(); await tick(); answer(); await tick(); await seconds(s, 12); answer(); await stopped; assert.equal(streams - before, 0);
});
test('a launcher that has given up the last try of an end opens no stream when the backend answers after all', async t => {
  let letGo = () => {}, streams = 0; t.after(() => letGo()); // Before the hook that stops the lane.
  const s = await setup(t, { kind: 'turn_running', caps: { resume: 'none' } }), { turns } = s.handle; s.handle.settle = () => new Promise((_resolve, reject) => { letGo = () => reject(new SettleUnfinished('late')); });
  void s.lane.settle('requested', 'settled').catch(() => {}); await tick(); const stopped = s.lane.stop(); await seconds(s, 10); await stopped;
  s.handle.turns = (after, signal) => { streams++; return turns(after, signal); }; letGo(); await tick(); assert.deepEqual([streams, s.statuses()], [0, []]);
});
for (const what of ['an idle end that it overtook is stored', 'the ledger cannot be read at first'] as const) test(`a lane takes up a settle whose end was not stored although ${what}`, async t => {
  const s = await setup(t, { attach: false, input: { idle: { wrapup_turn: true } } }), store = s.ledger.kv('lane:job_one'), { kv } = s.ledger, stored = what.startsWith('an idle'); let fails = stored ? 0 : 1;
  store.set('control:dly_one', JSON.stringify({ command: 'settle', state: 'claimed', turnSeq: 0 })); if (stored) store.set('ending', JSON.stringify({ mode: 'wrapup', ended: 'idle_wrapup', extra: {} }));
  s.ledger.kv = ns => { const own = kv(ns); return { ...own, keys: prefix => { if (prefix === 'control:' && fails-- > 0) throw new Error('disk I/O error'); return own.keys(prefix); } }; };
  const next = createLane(s.job, s.deps); t.after(() => next.stop()); next.attach(s.handle); await tick(); if (!stored) { assert.deepEqual(s.statuses(), []); await seconds(s, 2); }
  assert.deepEqual([lastEnd(s), s.sends.length, s.calls], [[['succeeded', 'settled']], 0, ['settle:requested']]);
});
for (const what of ['read', 'stored'] as const) test(`a settle that is delivered again ends the job although its end could not be ${what} when the lane began`, async t => {
  const s = await setup(t, { attach: false }), store = s.ledger.kv('lane:job_one'), { kv } = s.ledger, d = s.message('settle'); let fails = 1; d.message.metadata = { 'launch.control': 'settle' };
  store.set(`control:${d.delivery_id}`, JSON.stringify({ command: 'settle', state: 'claimed', turnSeq: 0 })); store.set('awaitingTurn', '1'); // The end waits for that turn, so it needs its next try.
  s.ledger.kv = ns => { const own = kv(ns), fail = () => { if (fails-- > 0) throw new Error('disk I/O error'); };
    return { ...own, keys: prefix => { if (what === 'read' && prefix === 'control:') fail(); return own.keys(prefix); }, set: (key, value) => { if (what === 'stored' && key === 'ending') fail(); own.set(key, value); } }; };
  const next = createLane(s.job, s.deps); t.after(() => next.stop()); next.attach(s.handle); await tick(); void next.handleMessage(d).catch(() => {}); await tick(); assert.ok(fails <= 0);
  await seconds(s, 15); assert.deepEqual([lastEnd(s), s.calls, s.receipts().filter(r => r.delivery_id === d.delivery_id).map(r => r.state)], [[['succeeded', 'settled']], ['settle:requested'], ['processed']]);
});
test('a lane leaves a settle whose delivery is still queued to that delivery', async t => {
  const s = await setup(t, { attach: false }), store = s.ledger.kv('lane:job_one'), d = s.message('settle'); d.message.metadata = { 'launch.control': 'settle' }; store.set(`control:${d.delivery_id}`, JSON.stringify({ command: 'settle', state: 'claimed', turnSeq: 0 }));
  s.ledger.admit({ deliveryId: d.delivery_id, cursor: 'c', threadId: 'thr_one', messageId: d.message.message_id, sender: 'req', delivery: d, receivedAt: 1 });
  const next = createLane(s.job, s.deps); t.after(() => next.stop()); next.attach(s.handle); await tick(); await seconds(s, 2); assert.deepEqual([s.statuses(), s.calls, store.get('ending')], [[], [], undefined]);
  await next.handleMessage(d); assert.deepEqual([lastEnd(s), s.calls], [[['succeeded', 'settled']], ['settle:requested']]);
});
test('a settle whose end was not stored does not overtake an idle end whose session is over behind a restart', async t => {
  const s = await setup(t, { attach: false }), store = s.ledger.kv('lane:job_one'); store.set('control:dly_one', JSON.stringify({ command: 'settle', state: 'claimed', turnSeq: 0 }));
  store.set('ending', JSON.stringify({ mode: 'wrapup', ended: 'idle_wrapup', extra: { quiescence: 'proven' }, result: { headSha: 'def', workspaceKept: true, summary: 'all done' } }));
  const next = createLane(s.job, s.deps); t.after(() => next.stop()); await tick(); const output = s.statuses()[0].output as Record<string, unknown>;
  assert.deepEqual([lastEnd(s), output.head_sha, output.summary, s.calls], [[['succeeded', 'idle_wrapup']], 'def', 'all done', []]); assert.deepEqual(s.receipts().filter(r => r.delivery_id === 'dly_one').map(r => r.state), ['processed']);
});
for (const [what, decision] of [['a settle of somebody else', { command: 'settle', state: 'done' }], ['an interrupt that was cut off', { command: 'interrupt', state: 'claimed' }]] as const) test(`a lane does not take ${what} for a settle whose end was not stored`, async t => {
  const s = await setup(t, { attach: false }), store = s.ledger.kv('lane:job_one'); store.set('control:dly_one', JSON.stringify({ ...decision, turnSeq: 0 }));
  const next = createLane(s.job, s.deps); t.after(() => next.stop()); next.attach(s.handle); await tick(); await seconds(s, 2); assert.deepEqual([s.statuses(), s.calls, store.get('ending')], [[], [], undefined]);
});
for (const over of [false, true]) test(`a settle that joined the end by the deadline changes nothing about that end behind a restart${over ? ', whose session is over' : ''}`, async t => {
  const s = await setup(t, { attach: false }), store = s.ledger.kv('lane:job_one'); store.set('control:dly_one', JSON.stringify({ command: 'settle', state: 'claimed', turnSeq: 0 }));
  store.set('ending', JSON.stringify({ mode: 'wrapup', ended: 'deadline', extra: {}, ...(over ? { result: { headSha: 'def', workspaceKept: true } } : {}) }));
  const next = createLane(s.job, s.deps); t.after(() => next.stop()); if (!over) next.attach(s.handle); await tick();
  assert.deepEqual([lastEnd(s), (s.statuses()[0].output as Record<string, unknown>).head_sha, s.calls], [[['succeeded', 'deadline']], over ? 'def' : 'abc', over ? [] : ['settle:wrapup']]);
});
test('a launcher that stops is not held up by a stream that gives events without end', async t => {
  let given = 0, stopped = false; const s = await unfinishedEnd(t, 'none', async () => {}, { endless: () => { given++; } }), before = given; assert.ok(before > 0);
  void s.lane.stop().then(() => { stopped = true; }); for (let i = 0; i < 5000 && !stopped; i++) await new Promise<void>(resolve => { setImmediate(resolve); }); // The clock stands still.
  assert.ok(stopped, `not stopped after ${given - before} more events`); assert.deepEqual([s.tries(), lastEnd(s)], [2, [['succeeded', 'settled']]]);
});
test('a launcher that stops ends an idle session that nobody can resume without asking it for a summary', async t => {
  const s = await setup(t, { caps: { resume: 'none' }, input: { idle: { wrapup_turn: true } } }); s.ledger.kv('lane:job_one').set('awaitingTurn', '1');
  await s.lane.settle('wrapup', 'idle_wrapup'); assert.deepEqual([s.statuses(), s.sends.length], [[], 0]); // It waits for a turn.
  await s.lane.stop(); assert.deepEqual([lastEnd(s), s.sends.length], [[['succeeded', 'idle_wrapup']], 0]);
});
for (const alive of [false, true]) test(`a launcher that dies while it ends the session has stored a held turn: the next one posts it once, ${alive ? 'and the stream gives it again' : 'although the session is gone'}`, async t => {
  let letGo = () => {}; t.after(() => letGo()); // Before the hook that stops the lane, which waits for the settle.
  const key = 'a1B2c3D4'.repeat(6), s = await heldTurn(t, `the result Bearer ${key} ${'x'.repeat(200_000)}`), end = s.handle.settle; let asked!: () => void; const ending = new Promise<void>(r => { asked = r; });
  s.handle.settle = () => { asked(); return new Promise((_resolve, reject) => { letGo = () => reject(new SettleUnfinished('dead')); }); }; void s.lane.settle('requested', 'settled').catch(() => {}); await ending;
  assert.ok(s.stored()!.length < 70_000); assert.ok(!s.stored()!.includes(key)); assert.deepEqual(results(s), []);
  // The lane that hangs stands for the dead launcher: it does nothing more.
  const next = createLane(s.ledger.job('job_one')!, s.deps); t.after(() => next.stop());
  assert.equal(results(s).length, 1); assert.equal(s.stored(), undefined); // Before anything asks the backend: without a session the job can end outside the lane.
  assert.match(results(s)[0], /^the result Bearer \[redacted\] x.*\[truncated: \d+ bytes; the full text could not be attached\]$/s);
  next.attach(alive ? { ...s.handle, settle: end } : { ...s.handle, async *turns() {}, async settle() { return { workspaceKept: true }; } }); await tick(); await seconds(s, 12); // The message can have had a turn too: that gets 10 s.
  assert.equal(results(s).length, 1); assert.deepEqual(lastEnd(s), [['succeeded', 'settled']]); assert.equal((s.statuses()[0].output as Record<string, unknown>).turns, 1);
  assert.deepEqual(s.receipts().map(r => [r.delivery_id, r.state, r.note]), [[s.d.delivery_id, 'failed', 'session_ended']]);
});
/** A launcher that died while it ended the session, with a held turn stored. Returns what starts the next one, whose session is still there. */
async function diedInTheEnd(t: TestContext) {
  let letGo = () => {}; t.after(() => letGo()); // Before the hook that stops the lane, which waits for the settle.
  const s = await heldTurn(t), end = s.handle.settle; let asked!: () => void; const ending = new Promise<void>(r => { asked = r; });
  s.handle.settle = () => { asked(); return new Promise((_resolve, reject) => { letGo = () => reject(new SettleUnfinished('dead')); }); }; void s.lane.settle('requested', 'settled').catch(() => {}); await ending;
  return { ...s, next: async (gone: Partial<SessionHandle> = {}) => { const next = createLane(s.ledger.job('job_one')!, s.deps); t.after(() => next.stop()); next.attach({ ...s.handle, settle: end, ...gone }); await tick(); } };
}
for (const when of ['before the launcher died', 'soon behind the next start', 'some seconds behind the next start', 'before the launcher died, and the ledger fails at the next start'] as const)
  test(`the message behind a stored held turn had a turn of its own, which ended ${when}: both are posted`, async t => {
    const s = await diedInTheEnd(t), second = () => s.publish(finished('T2', 'the second result', [s.d.delivery_id])); // The backend had the message after all.
    if (when.startsWith('before')) second();
    const { recordTurn } = s.ledger; if (when.endsWith('fails at the next start')) s.ledger.recordTurn = () => { s.ledger.recordTurn = recordTurn; throw new Error('disk full'); };
    await s.next();
    if (!when.startsWith('before')) { await seconds(s, when.startsWith('soon') ? 0 : 5); s.clock.advance(300); await tick(); assert.deepEqual(s.statuses(), []); second(); await tick(); }
    await seconds(s, 3); assert.deepEqual(results(s), ['the result', 'the second result']); assert.deepEqual(lastEnd(s), [['succeeded', 'settled']]);
    assert.equal((s.statuses()[0].output as Record<string, unknown>).turns, 2); assert.deepEqual(s.receipts().map(r => [r.delivery_id, r.state]), [[s.d.delivery_id, 'processed']]);
  });
test('a stored held turn that the ledger refuses at the next start is posted with the end, also when the session is gone', async t => {
  const s = await diedInTheEnd(t), { recordTurn } = s.ledger; s.ledger.recordTurn = () => { s.ledger.recordTurn = recordTurn; throw new Error('disk full'); };
  await s.next({ async *turns() {}, async settle() { return { workspaceKept: true }; } }); assert.deepEqual(results(s), []);
  await seconds(s, 12); assert.deepEqual(results(s), ['the result']); assert.deepEqual(lastEnd(s), [['succeeded', 'settled']]); assert.equal(s.stored(), undefined);
});
test('a held turn that was stored with an end which the backend refused is held again, and then posted with the message that it answered', async t => {
  const s = await heldTurn(t), end = s.handle.settle; let during: string | undefined; s.handle.settle = async () => { during = s.stored(); throw new Error('busy'); };
  await assert.rejects(s.lane.settle('requested', 'settled')); assert.match(during!, /the result/); assert.equal(s.stored(), undefined); assert.deepEqual(results(s), []);
  s.handle.settle = end; s.answers(); await seconds(s, 40); assert.deepEqual(results(s), ['the result']); assert.equal(s.sends.length, 1);
});
const results = (s: Awaited<ReturnType<typeof setup>>) => s.replies().filter(r => r.metadata?.['launch.turn_id']).map(r => r.content.text);
for (const how of ['settle', 'cancel'] as const) {
  test(`a ${how} that ended the session is finished by the lane itself when the ledger did not take the end of the job`, async t => {
    const s = await setup(t), send = s.handle.send.bind(s.handle); let over = 0;
    s.handle.send = async (...args) => { if (s.handle.state().kind === 'ended') over++; return send(...args); };
    refuseEnd(s, 3); if (how === 'cancel') await s.lane.cancel('req'); else await s.lane.settle('requested', 'settled', { note: 'kept' });
    assert.deepEqual(s.statuses(), []); const d = s.message('go on'); assert.equal(await s.lane.handleMessage(d), 'refused');
    s.clock.advance(1000); await tick(); s.clock.advance(1999); await tick(); assert.deepEqual(s.statuses(), []); // The waits of a cancel: 1, 2 and 4 s.
    s.clock.advance(1); await tick(); assert.deepEqual(s.statuses(), []); s.clock.advance(4000); await tick();
    assert.deepEqual(s.statuses().map(x => x.state), [how === 'cancel' ? 'cancelled' : 'succeeded']); assert.equal(s.ended(), 1);
    if (how === 'settle') assert.equal((s.statuses()[0].output as Record<string, unknown>).note, 'kept');
    assert.deepEqual(s.calls, how === 'cancel' ? ['interrupt', 'settle:cancel'] : ['settle:requested'], 'the session is ended once');
    assert.equal(over, 0); assert.deepEqual(s.receipts(), [{ delivery_id: d.delivery_id, state: 'failed', note: 'session_ended' }]);
    s.clock.advance(120_000); await tick(); assert.equal(s.statuses().length, 1);
  });
}
test('a settle that waits for the ledger takes its state from there after a restart, without the session', async t => {
  const s = await setup(t); s.ledger.addInput({ deliveryId: 'dly_old', jobId: 'job_one', messageId: 'msg_old', sender: 'req', text: 'old', priority: 'hold', createdAt: 100 });
  const heal = refuseEnd(s); await s.lane.settle('requested', 'settled', { note: 'kept' }); await s.lane.stop(); assert.deepEqual(s.statuses(), []); heal();
  const next = createLane(s.ledger.job('job_one')!, s.deps); t.after(() => next.stop()); await tick();
  const [status] = s.statuses(), out = status.output as Record<string, unknown>; assert.equal(s.statuses().length, 1);
  assert.deepEqual([status.state, out.ended, out.note, out.head_sha, out.summary], ['succeeded', 'settled', 'kept', 'abc', 'Bearer [redacted]']);
  assert.deepEqual(s.receipts(), [{ delivery_id: 'dly_old', state: 'failed', note: 'session_ended' }]); assert.deepEqual(s.calls, ['settle:requested']);
});
for (const how of ['settle', 'cancel'] as const) {
  test(`a result that the ledger did not take is posted once when a ${how} ends the job, and the session is not ended before that`, async t => {
    const s = await setup(t, { kind: 'turn_running' }), record = s.ledger.recordTurn; s.ledger.recordTurn = () => { throw new Error('disk full'); };
    await s.emit(finished('one', 'the result')); if (how === 'cancel') await s.lane.cancel('req'); else await s.lane.settle('requested', 'settled');
    for (let n = 0; n < 20; n++) { s.clock.advance(1000); await tick(); }
    assert.ok(!s.calls.some(c => c.startsWith('settle')), 'a restart could still read the turn'); assert.deepEqual(s.statuses(), []);
    s.ledger.recordTurn = record; s.clock.advance(30_000); await tick(); s.clock.advance(30_000); await tick();
    assert.deepEqual(results(s), ['the result']); assert.deepEqual(s.statuses().map(x => x.state), [how === 'cancel' ? 'cancelled' : 'succeeded']);
  });
  test(`a turn that ended while the launcher was down is posted before a ${how} ends the job`, async t => {
    const s = await setup(t, { attach: false, kind: 'turn_running' }), turns = s.handle.turns.bind(s.handle); let slow = true;
    s.handle.turns = async function* (after, signal) { if (slow) { slow = false; throw new Error('unreachable'); } yield* turns(after, signal); };
    s.publish(finished('one', 'the result')); s.lane.attach(s.handle); if (how === 'cancel') await s.lane.cancel('req'); else await s.lane.settle('requested', 'settled');
    await s.lane.handleMessage(s.message('go on'));
    for (let n = 0; n < 4; n++) { s.clock.advance(1000); await tick(); }
    assert.deepEqual(results(s), ['the result']); assert.deepEqual(s.statuses().map(x => x.state), [how === 'cancel' ? 'cancelled' : 'succeeded']); assert.equal(s.sends.length, 0);
  });
  test(`a ${how} waits 10 s at most for a turn that the backend does not give`, async t => {
    const s = await setup(t, { attach: false, kind: 'turn_running' }); s.handle.state = () => ({ kind: 'idle' }) as SessionState; s.lane.attach(s.handle);
    if (how === 'cancel') await s.lane.cancel('req'); else await s.lane.settle('requested', 'settled');
    for (let n = 0; n < 9; n++) { s.clock.advance(1000); await tick(); } assert.deepEqual(s.statuses(), []);
    s.clock.advance(1000); await tick(); assert.equal(s.statuses().length, 1);
  });
}
/** From now on every call to the backend fails while `away` is set, its stream too. */
function backendAway(s: Awaited<ReturnType<typeof setup>>) {
  const state = { away: false }, h = s.handle, { turns, activity, interrupt, settle: end } = h, gate = () => { if (state.away) throw new Error('backend unreachable'); };
  h.activity = async () => { gate(); return activity.call(h); }; h.interrupt = async why => { gate(); return interrupt.call(h, why); }; h.settle = async mode => { gate(); return end.call(h, mode); };
  h.turns = async function* (after, signal) { gate(); for await (const item of turns.call(h, after, signal)) { gate(); yield item; } };
  return state;
}
for (const how of ['settle', 'cancel'] as const) {
  const ask = (s: Awaited<ReturnType<typeof setup>>) => how === 'cancel' ? s.lane.cancel('req') : s.lane.settle('requested', 'settled'), over = how === 'cancel' ? 'cancelled' : 'succeeded';
  for (const seconds of [14, 40, 3600]) test(`a turn that ended while the launcher was down is posted before a ${how} ends the job, although the backend then does not answer for ${seconds} s`, async t => {
    const s = await setup(t, { attach: false, kind: 'turn_running' }), state = backendAway(s); s.publish(finished('one', 'the result')); state.away = true; s.lane.attach(s.handle); await tick(); await ask(s);
    for (let n = 0; n < seconds; n++) { s.clock.advance(1000); await tick(); } assert.deepEqual(s.statuses(), []); state.away = false;
    for (let n = 0; n < 45; n++) { s.clock.advance(1000); await tick(); }
    assert.deepEqual(results(s), ['the result']); assert.deepEqual(s.statuses().map(x => x.state), [over]);
  });
  for (const [seconds, fault] of [[15, 'gives no answer'], [40, 'gives no answer'], [15, 'fails'], [40, 'fails']] as const) test(`a turn that ended while the launcher was down is posted before a ${how} ends the job, although for ${seconds} s the backend cannot read it and ${fault} when the session is to end`, async t => {
    const s = await setup(t, { attach: false, kind: 'turn_running' }), activity = s.handle.activity, state = backendAway(s), end = s.handle.settle; let tries = 0; s.handle.activity = activity;
    if (fault === 'gives no answer') { s.handle.interrupt = async () => {}; s.handle.settle = async mode => { tries++; if (state.away) throw new SettleUnfinished('connection_closed'); return end(mode); }; }
    s.publish(finished('one', 'the result')); s.handle.state = () => ({ kind: 'idle' }) as SessionState; state.away = true; s.lane.attach(s.handle); await tick(); await ask(s);
    for (let n = 0; n < seconds; n++) { s.clock.advance(1000); await tick(); } assert.deepEqual(s.statuses(), []); if (fault === 'gives no answer') assert.ok(tries > 0, 'the end was tried'); state.away = false;
    for (let n = 0; n < 45; n++) { s.clock.advance(1000); await tick(); }
    assert.deepEqual(results(s), ['the result']); assert.deepEqual(s.statuses().map(x => x.state), [over]);
  });
  test(`a finished turn whose event the backend could not build is read again before a ${how} ends the job`, async t => {
    const s = await setup(t, { kind: 'turn_running' }), state = backendAway(s); await s.emit({ type: 'turn_started', turnId: 'one', at: 'now', consumed: [] }); await s.lane.stop();
    const next = createLane(s.ledger.job('job_one')!, s.deps); t.after(() => next.stop()); next.attach(s.handle); await tick();
    state.away = true; await s.emit(finished('one', 'the result')); state.away = false; if (how === 'cancel') await next.cancel('req'); else await next.settle('requested', 'settled');
    for (let n = 0; n < 4; n++) { s.clock.advance(1000); await tick(); }
    assert.deepEqual(results(s), ['the result']); assert.deepEqual(s.statuses().map(x => x.state), [over]);
  });
  test(`a ${how} ends a running turn at once, also behind a stream that failed`, async t => {
    const s = await setup(t, { attach: false, kind: 'turn_running' }), turns = s.handle.turns.bind(s.handle); let broken = false;
    s.handle.turns = async function* (after, signal) { if (!broken) { broken = true; throw new Error('stream lost'); } yield* turns(after, signal); };
    s.lane.attach(s.handle); await tick(); s.clock.advance(1000); await tick(); await ask(s); await tick(); assert.deepEqual(s.statuses().map(x => x.state), [over]);
  });
}
/** A turn has ended, and the backend takes `ms` to read it. */
async function slowRead(t: TestContext, ms: number) {
  const s = await setup(t, { attach: false, kind: 'turn_running' }), turns = s.handle.turns.bind(s.handle);
  s.handle.turns = async function* (after, signal) { for await (const item of turns(after, signal)) { await s.clock.sleep(ms, signal); yield item; } };
  s.lane.attach(s.handle); await tick(); await s.emit(finished('one', 'the result')); return s;
}
test('a settle waits for the text of a turn that ended a moment before, for 10 s at most', async t => {
  const s = await slowRead(t, 1500); await s.lane.settle('requested', 'settled'); assert.deepEqual(s.statuses(), []);
  for (let n = 0; n < 6; n++) { s.clock.advance(500); await tick(); } assert.deepEqual(results(s), ['the result']); assert.deepEqual(s.statuses().map(x => x.state), ['succeeded']);
  const late = await slowRead(t, 60_000); await late.lane.settle('requested', 'settled');
  for (let n = 0; n < 9; n++) { late.clock.advance(1000); await tick(); } assert.deepEqual(late.statuses(), []);
  late.clock.advance(1000); await tick(); assert.deepEqual(results(late), []); assert.deepEqual(late.statuses().map(x => x.state), ['succeeded']);
});
test('a settle asks the backend whether the turn has ended: what the session last heard can be older', async t => {
  const s = await slowRead(t, 1500); s.handle.state = () => ({ kind: 'turn_running', turnId: 'one', since: '' }) as SessionState;
  await s.lane.settle('requested', 'settled'); assert.deepEqual(s.statuses(), []);
  for (let n = 0; n < 6; n++) { s.clock.advance(500); await tick(); } assert.deepEqual(results(s), ['the result']); assert.deepEqual(s.statuses().map(x => x.state), ['succeeded']);
  // A turn that waits for an approval has not ended, whatever else the backend says of it.
  const open = await setup(t, { kind: 'turn_running' }), activity = open.handle.activity.bind(open.handle); await open.emit({ type: 'turn_started', turnId: 'one', at: 'now', consumed: [] });
  open.handle.activity = async () => ({ ...await activity(), turnRunning: false, openApprovals: 1 }); await open.lane.settle('requested', 'settled'); assert.deepEqual(open.statuses().map(x => x.state), ['succeeded']);
});
for (const [state, goes] of [[{ kind: 'ended', reason: 'exited', resumable: false }, false], [{ kind: 'ended', reason: 'lost', resumable: false }, false],
  [{ kind: 'ended', reason: 'exited', resumable: true }, true], [{ kind: 'ended', reason: 'settled', resumable: true }, true], [{ kind: 'ended', reason: 'settled', resumable: false }, true]] as Array<[SessionState, boolean]>) {
  const name = state.kind === 'ended' ? `${state.reason}, ${state.resumable ? '' : 'not '}resumable` : '';
  test(`a message for a session that has ended (${name}) ${goes ? 'is sent' : 'is not sent, and fails once when the exit is read'}`, async t => {
    // T3 reports a thread that somebody settled there as ended, but no exit: nothing would answer a message that is kept.
    const s = await setup(t), d = s.message('go on'); s.handle.state = () => state; await s.lane.handleMessage(d);
    for (let n = 0; n < 40; n++) { s.clock.advance(1000); await tick(); } assert.equal(s.sends.length, goes ? 1 : 0); assert.deepEqual(s.receipts(), []);
    if (!goes) { await s.emit({ type: 'process_exited', at: 'now', code: 1, resumable: false }); assert.deepEqual(s.receipts(), [{ delivery_id: d.delivery_id, state: 'failed', note: 'session_ended' }]); }
  });
}
const NEVER_RAN = 'the launch instructions never ran';
/** A lane whose agent may still lack its launch prompt. `asked` answers whether it has it. */
async function promptUnsure(t: TestContext, asked?: () => Promise<boolean>, input: Partial<JobRow['input']> = {}) {
  const s = await setup(t, { attach: false, input }); s.ledger.addInput({ deliveryId: 'dly_launch', jobId: 'job_one', messageId: 'msg_launch', sender: 'req', text: '', priority: 'wake', createdAt: 100 }); s.ledger.markInputs(['dly_launch'], { state: 'sent', mode: 'start', turnSeq: 0 });
  const turns = s.handle.turns.bind(s.handle); let sent = 0; s.handle.promptArrival = () => new Promise(() => {}); if (asked) s.handle.promptTaken = asked;
  s.handle.turns = async function* (after, signal) { if (!s.handle.promptTaken || !await s.handle.promptTaken().catch(() => false)) { await s.clock.sleep(5000, signal); sent++; } yield* turns(after, signal); };
  s.lane.attach(s.handle); await tick(); return { ...s, sent: () => sent, note: () => s.receipts().map(r => [r.delivery_id, r.state, r.note]) };
}
for (const ended of ['settled', 'deadline'] as const) {
  test(`an end (${ended}) while the launch prompt is open posts the result of a turn that the backend began with it`, async t => {
    let answers = false; const s = await promptUnsure(t, async () => { if (!answers) throw new Error('unreachable'); return true; }); s.publish(finished('one', 'the result'));
    await s.lane.settle('requested', ended); for (let n = 0; n < 40; n++) { s.clock.advance(1000); await tick(); } assert.deepEqual(s.statuses(), []); answers = true;
    for (let n = 0; n < 35; n++) { s.clock.advance(1000); await tick(); } assert.deepEqual(results(s), ['the result']); assert.deepEqual(s.statuses().map(x => [x.state, (x.output as Record<string, unknown>).ended]), [['succeeded', ended]]);
    assert.deepEqual(s.note(), [['dly_launch', 'processed', undefined]]);
  });
}
test('an end while the launch prompt is open does not wait for a prompt that never arrived, or a turn that runs, and a cancel asks nothing', async t => {
  const none = await promptUnsure(t, async () => false); await none.lane.settle('requested', 'settled'); assert.deepEqual(none.statuses().map(x => x.state), ['succeeded']); assert.deepEqual(none.note(), [['dly_launch', 'failed', NEVER_RAN]]); assert.equal(none.sent(), 0);
  const runs = await promptUnsure(t, async () => true), activity = runs.handle.activity.bind(runs.handle); runs.handle.activity = async () => ({ ...await activity(), turnRunning: true });
  await runs.lane.settle('requested', 'settled'); assert.deepEqual(runs.statuses().map(x => x.state), ['succeeded']); assert.deepEqual(runs.note(), [['dly_launch', 'failed', 'session_ended']]);
  const old = await promptUnsure(t); await old.lane.settle('requested', 'settled'); assert.deepEqual(old.statuses().map(x => x.state), ['succeeded']); assert.deepEqual(old.note(), [['dly_launch', 'failed', 'session_ended']]);
  let asked = 0; const stop = await promptUnsure(t, async () => { asked++; throw new Error('unreachable'); }); asked = 0; await stop.lane.cancel('req'); assert.deepEqual(stop.statuses().map(x => x.state), ['cancelled']); assert.equal(asked, 0);
});
test('an end waits 10 s at most for a backend that answers but cannot tell whether it has the launch prompt', async t => {
  const s = await promptUnsure(t, async () => { throw new Error('input_unresolved'); }); await s.lane.settle('requested', 'settled');
  for (let n = 0; n < 9; n++) { s.clock.advance(1000); await tick(); } assert.deepEqual(s.statuses(), []); s.clock.advance(1000); await tick();
  assert.deepEqual(s.statuses().map(x => x.state), ['succeeded']); assert.deepEqual(s.note(), [['dly_launch', 'failed', 'session_ended']]); assert.equal(s.sent(), 0);
});
test('a message whose send failed is not sent again to a session that has exited, and its turn is not held for it', async t => {
  const s = await setup(t, { kind: 'turn_running' }), d = s.message('go on'); let state: SessionState = { kind: 'turn_running', turnId: 'one', since: '' } as SessionState, tries = 0;
  s.handle.state = () => state; s.handle.send = async () => { tries++; state = { kind: 'ended', reason: 'lost', resumable: false }; throw new Error('session is not live'); };
  await assert.rejects(s.lane.handleMessage(d)); for (let n = 0; n < 40; n++) { s.clock.advance(1000); await tick(); } assert.equal(tries, 1);
  await s.emit(finished('one', 'the result')); assert.deepEqual(results(s), ['the result']); await s.emit({ type: 'process_exited', at: 'now', code: 1, resumable: false });
  assert.deepEqual(s.statuses().map(x => x.state), ['failed']); assert.deepEqual(s.receipts(), [{ delivery_id: d.delivery_id, state: 'failed', note: 'session_ended' }]);
});
test('a cancel does not wait for the text of a turn that ended a moment before', async t => {
  const s = await slowRead(t, 1500); await s.lane.cancel('req'); await tick(); assert.deepEqual(s.statuses().map(x => x.state), ['cancelled']);
});
test('a message whose answer was lost is not sent again behind a cancel, also when a turn is held for it, and gets the receipt of that turn', async t => {
  const s = await setup(t, { kind: 'turn_running' }), send = s.handle.send.bind(s.handle), interrupt = s.handle.interrupt; let tries = 0;
  s.handle.send = async (...args) => { tries++; await send(...args); throw new Error('answer lost'); }; s.handle.interrupt = async () => { throw new Error('unreachable'); };
  const d = s.message('go on'); await assert.rejects(s.lane.handleMessage(d)); void s.emit(finished('T', 'the result', [d.delivery_id])); await tick();
  await s.lane.cancel('req'); for (let n = 0; n < 10; n++) { s.clock.advance(1000); await tick(); }
  assert.equal(tries, 1); s.handle.interrupt = interrupt; s.clock.advance(30_000); await tick();
  assert.deepEqual(results(s), ['the result']); assert.equal(tries, 1); assert.deepEqual(s.receipts(), [{ delivery_id: d.delivery_id, state: 'processed' }]);
});
test('a turn that ends while a cancel from before a restart is tried again is reported', async t => {
  const s = await setup(t, { kind: 'turn_running' }), interrupt = s.handle.interrupt; s.handle.interrupt = async () => { throw new Error('unreachable'); };
  await s.lane.cancel('req'); await s.lane.stop(); const next = createLane(s.ledger.job('job_one')!, s.deps); t.after(() => next.stop()); next.attach(s.handle); await tick();
  await s.emit(finished('T', 'the result')); s.handle.interrupt = interrupt; s.clock.advance(30_000); await tick();
  assert.deepEqual(results(s), ['the result']); assert.deepEqual(s.statuses().map(x => x.state), ['cancelled']);
});
/** A lane behind a restart, without its session. The end that was `stored` before could not be finished. */
async function storedBefore(t: TestContext, stored: 'settle' | 'cancel' | 'settle and cancel') {
  const s = await setup(t, { kind: 'turn_running' }); s.ledger.updateJob('job_one', { sessionRef: s.handle.ref }); s.handle.settle = async () => { throw new SettleUnfinished('connection_closed'); };
  if (stored !== 'cancel') await s.lane.settle('requested', 'settled'); if (stored !== 'settle') await s.lane.cancel('req'); await s.lane.stop();
  const next = createLane(s.ledger.job('job_one')!, s.deps); t.after(() => next.stop()); await tick(); assert.deepEqual(s.statuses(), []); return { ...s, next };
}
for (const reason of ['other permissions', undefined]) for (const [stored, state] of [['settle', 'succeeded'], ['cancel', 'cancelled'], ['settle and cancel', 'cancelled']] as const) {
  test(`a stored ${stored} ends the job at once when the backend ${reason ? 'refuses the session' : 'will not give the session back'} behind a restart, and what waited has one receipt`, async t => {
    const s = await storedBefore(t, stored); s.ledger.addInput({ deliveryId: 'dly_waits', jobId: 'job_one', messageId: 'msg_waits', sender: 'req', text: '', priority: 'wake', createdAt: 100 });
    await s.next.refuse(reason); assert.deepEqual(s.statuses().map(x => x.state), [state]); s.clock.advance(120_000); await tick();
    assert.equal(s.statuses().length, 1); assert.deepEqual(s.receipts().map(r => [r.delivery_id, r.state]), [['dly_waits', 'failed']]); assert.match(s.receipts()[0].note!, reason ? /other permissions/ : /^session_ended$/); assert.equal(s.ended(), 1);
  });
}
test('a session that the backend does not give back has no turn running and nothing open, and any other error of its activity stays one', async t => {
  const s = await setup(t); s.handle.activity = async () => { throw new SessionKept('archived'); }; const a = await s.lane.activity();
  assert.deepEqual([a.kept, a.turnRunning, a.openApprovals, a.queuedInputs, a.backgroundTasks.known, a.launcherBuffered], [true, false, 0, 0, 0, 0]);
  s.handle.activity = async () => { throw new Error('unreachable'); }; await assert.rejects(s.lane.activity());
});
test('without a stored end, a session that the backend will not give back keeps its job and its messages until a settle, which waits for nothing', async t => {
  const s = await setup(t, { attach: false, kind: 'turn_running' }), d = s.message('go on'); s.ledger.updateJob('job_one', { sessionRef: s.handle.ref }); s.ledger.kv('lane:job_one').set('awaitingTurn', '1');
  assert.equal(await s.lane.handleMessage(d), 'buffered'); await s.lane.refuse(); s.clock.advance(120_000); await tick(); assert.deepEqual([s.receipts(), s.statuses()], [[], []]);
  await s.lane.settle('requested', 'settled'); assert.deepEqual(s.statuses().map(x => x.state), ['succeeded']); assert.deepEqual(s.receipts().map(r => [r.delivery_id, r.note]), [[d.delivery_id, 'session_ended']]);
});
for (const how of ['settle', 'cancel'] as const) test(`a ${how} ends the job once when the backend answers that it will not give the session back`, async t => {
  const s = await setup(t); let asked = 0; s.handle.settle = async () => { asked++; throw new SessionKept('archived'); }; await (how === 'settle' ? s.lane.settle('requested', 'settled') : s.lane.cancel('req'));
  s.clock.advance(120_000); await tick(); assert.deepEqual(s.statuses().map(x => x.state), [how === 'settle' ? 'succeeded' : 'cancelled']); assert.equal(asked, 1);
});
test('a thread that expired ends the job, although an idle settle that still wants a wrap-up turn waits for the ledger', async t => {
  const s = await setup(t, { input: { idle: { wrapup_turn: true } } }), set = s.ledger.updateJob, tx = s.ledger.tx; let bad = true;
  s.ledger.tx = fn => { if (bad) throw new Error('disk full'); return tx(fn); }; await s.lane.settle('wrapup', 'idle_wrapup'); bad = false; s.ledger.updateJob = set;
  await s.lane.settle('wrapup', 'expired'); assert.equal(s.sends.length, 0); assert.deepEqual(s.statuses().map(x => [x.state, (x.output as Record<string, unknown>).error]), [['failed', 'expired']]);
});
test('a backend that refuses the first settle keeps the session, and nothing of that end is left', async t => {
  const s = await setup(t), settle = s.handle.settle; s.handle.settle = async () => { throw new Error('busy'); };
  await assert.rejects(s.lane.settle('requested', 'settled')); s.handle.settle = settle; s.clock.advance(120_000); await tick(); assert.deepEqual(s.statuses(), []);
  assert.equal(await s.lane.handleMessage(s.message('go on')), 'relayed'); await s.lane.stop();
  const next = createLane(s.ledger.job('job_one')!, s.deps); t.after(() => next.stop()); next.attach(s.handle); await tick(); assert.deepEqual(s.statuses(), []);
});
test('a job whose session goes on behind a refused end is running again in the ledger, in the write that takes the end back', async t => {
  const s = await setup(t), job = () => s.ledger.job('job_one')!, ending = () => s.ledger.kv('lane:job_one').get('ending'), end = s.handle.settle, seen: unknown[] = [];
  s.handle.settle = async () => { seen.push(job().state); throw new Error('busy'); };
  await assert.rejects(s.lane.settle('requested', 'settled')); assert.deepEqual([seen, job().state, ending()], [['settling'], 'running', undefined]);
  // When the ledger fails from that write on, the end is still stored, and is tried again.
  let refused = 0; const heal = gateWrites((run, sql, args) => { if (sql.startsWith('INSERT INTO jobs') && String(args[1]).includes('"state":"running"') || refused) { refused++; throw new Error('disk full'); } return run(); }); t.after(heal);
  await s.lane.settle('requested', 'settled').catch(() => {}); assert.ok(refused > 0); assert.deepEqual([job().state, ending() !== undefined], ['settling', true]);
  heal(); s.handle.settle = end; await seconds(s, 3); assert.deepEqual([job().state, lastEnd(s)], ['ended', [['succeeded', 'settled']]]);
});
test('a refusal that comes behind the end of the job at its deadline does not open the job again', async t => {
  const s = await setup(t); let refuse!: () => void; s.handle.settle = () => new Promise((_resolve, reject) => { refuse = () => reject(new Error('busy')); });
  const settling = s.lane.settle('requested', 'settled').catch(() => {}); await tick(); assert.equal(s.ledger.job('job_one')!.state, 'settling');
  await s.lane.expire(); refuse(); await settling; await tick(); assert.equal(s.ledger.job('job_one')!.state, 'ended'); assert.equal(s.statuses().length, 1);
});
test('a turn that the ledger does not take is let go before the stream reads it again, and a settle meanwhile still posts it', async t => {
  const s = await setup(t, { kind: 'turn_running' }), record = s.ledger.recordTurn, turns = s.handle.turns.bind(s.handle), given: WeakRef<object>[] = []; let kept = -1;
  setFlagsFromString('--expose-gc'); const gc: () => void = runInNewContext('gc');
  s.handle.turns = async function* (after, signal) { await tick(); gc(); kept = given.filter(r => r.deref()).length; for await (const item of turns(after, signal)) { const event = { ...item.event }; given.push(new WeakRef(event)); yield { ...item, event }; } };
  s.ledger.recordTurn = () => { throw new Error('disk full'); };
  await s.emit(finished('one', 'the result')); s.clock.advance(1000); await tick(); s.clock.advance(1000); await tick(); assert.ok(given.length >= 1); assert.equal(kept, 0);
  s.clock.advance(1000); await s.lane.settle('requested', 'settled'); s.ledger.recordTurn = record; for (let n = 0; n < 12; n++) { s.clock.advance(1000); await tick(); }
  assert.deepEqual(results(s), ['the result']); assert.deepEqual(s.statuses().map(x => x.state), ['succeeded']);
});

/** Every read of the job fails while `away` is set; `reads` counts them. */
function jobAway(s: Awaited<ReturnType<typeof setup>>) {
  const job = s.ledger.job, state = { away: false, reads: 0 };
  s.ledger.job = id => { if (state.away) { state.reads++; throw new Error('disk I/O error'); } return job(id); };
  return state;
}
/** Errors that nobody handles, in this process, until the test ends. */
function unhandled(t: TestContext): unknown[] {
  const seen: unknown[] = [], note = (error: unknown) => { seen.push(error); };
  process.on('unhandledRejection', note); t.after(() => { process.off('unhandledRejection', note); }); return seen;
}
for (const fails of [1, 5]) {
  test(`a turn stream whose start cannot read the job ${fails === 1 ? 'once' : 'for some tries'} is started again, and no error goes unhandled`, async t => {
    const s = await setup(t), errors = unhandled(t), record = s.ledger.recordTurn, state = jobAway(s);
    s.ledger.recordTurn = () => { throw new Error('disk full'); }; await s.emit(finished('one', 'the result')); s.ledger.recordTurn = record;
    state.away = true; for (let n = 0; n < 60 && state.reads < fails; n++) { s.clock.advance(1000); await tick(); }
    assert.ok(state.reads >= fails); state.away = false;
    for (let n = 0; n < 35; n++) { s.clock.advance(1000); await tick(); } assert.deepEqual(results(s), ['the result']); assert.deepEqual(errors, []);
  });
}
test('a turn stream that fails while the job cannot be read is started again, and no error goes unhandled', async t => {
  const s = await setup(t, { attach: false }), errors = unhandled(t), state = jobAway(s), turns = s.handle.turns.bind(s.handle); let broken = false;
  s.handle.turns = async function* (after, signal) { if (!broken) { broken = true; await tick(); state.away = true; throw new Error('stream lost'); } yield* turns(after, signal); };
  s.lane.attach(s.handle); await tick(); await tick(); assert.ok(state.reads > 0); state.away = false; s.publish(finished('one', 'the result'));
  for (let n = 0; n < 5; n++) { s.clock.advance(1000); await tick(); } assert.deepEqual(results(s), ['the result']); assert.deepEqual(errors, []);
});
for (const cancelled of [false, true]) {
  test(`a session whose attach cannot read the job is attached again${cancelled ? '; a cancel meanwhile ends the session too' : ', and takes its input'}`, async t => {
    const s = await setup(t, { attach: false }), errors = unhandled(t), state = jobAway(s), d = s.message('go on'); await s.lane.handleMessage(d);
    state.away = true; s.lane.attach(s.handle); await tick(); s.clock.advance(1000); await tick(); assert.ok(state.reads > 1); assert.equal(s.sends.length, 0); state.away = false;
    if (cancelled) { await s.lane.cancel('req'); await tick(); assert.deepEqual(s.calls, ['interrupt', 'settle:cancel']); }
    for (let n = 0; n < 5; n++) { s.clock.advance(1000); await tick(); }
    assert.deepEqual(s.sends.map(x => x.input.items.map(i => i.deliveryId)), cancelled ? [] : [[d.delivery_id]]); assert.deepEqual(errors, []);
    assert.deepEqual(s.statuses().map(x => x.state), cancelled ? ['cancelled'] : []); assert.equal(s.calls.length, cancelled ? 2 : 0);
  });
}
test('input still waits for the launch prompt when the attach first fails behind its reads', async t => {
  const s = await setup(t, { attach: false, kind: 'starting' }), d = s.message('go on'); await s.lane.handleMessage(d); let arrive = () => {};
  s.handle.promptArrival = () => new Promise<void>(resolve => { arrive = resolve; }); const get = s.ledger.updateJob; let left = 1;
  s.ledger.updateJob = (id, patch) => { if (patch.state === 'running' && left-- > 0) throw new Error('disk full'); get(id, patch); };
  s.lane.attach(s.handle); await tick(); for (let n = 0; n < 5; n++) { s.clock.advance(1000); await tick(); } assert.equal(s.sends.length, 0);
  arrive(); await tick(); await s.emit(finished('launch')); assert.deepEqual(s.sends.map(x => x.input.items.map(i => i.deliveryId)), [[d.delivery_id]]);
});
test('input goes on after the launch prompt arrived while the job could not be read', async t => {
  const s = await setup(t, { attach: false }), errors = unhandled(t), state = jobAway(s); let arrive = () => {}; s.handle.promptArrival = () => new Promise<void>(resolve => { arrive = resolve; });
  s.lane.attach(s.handle); await tick(); const d = s.message('go on'); assert.equal(await s.lane.handleMessage(d), 'buffered');
  state.away = true; arrive(); await tick(); state.away = false; for (let n = 0; n < 5; n++) { s.clock.advance(1000); await tick(); }
  assert.deepEqual(s.sends.map(x => x.input.items.map(i => i.deliveryId)), [[d.delivery_id]]); assert.deepEqual(errors, []);
});

const GIVEN_UP = { error: 'outcome_unknown', reason: 'deadline' };
for (const call of ['send', 'settle'] as const) {
  test(`a job is given up at its deadline while its backend does not answer a ${call}, and the answer that comes later changes nothing`, async t => {
    const s = await setup(t), own = s.handle[call].bind(s.handle) as (...args: unknown[]) => Promise<unknown>; let answer = () => {};
    Object.assign(s.handle, { [call]: async (...args: unknown[]) => { await new Promise<void>(resolve => { answer = resolve; }); return own(...args); } });
    const first = s.message('one'), work = call === 'send' ? s.lane.handleMessage(first) : s.lane.settle('requested', 'settled'); void work.catch(() => {}); await tick();
    const later = s.message('two'), queued = s.lane.handleMessage(later); await tick(); assert.deepEqual(s.receipts(), []);
    await s.lane.expire(); await s.lane.expire(); await assert.rejects(work); assert.equal(await queued, 'refused');
    assert.deepEqual(s.statuses().map(x => [x.state, x.output]), [['failed', GIVEN_UP]]); assert.equal(s.ended(), 1); assert.equal(s.ledger.job('job_one')!.reattachPending, true);
    answer(); await tick(); s.clock.advance(120_000); await tick();
    assert.equal(s.statuses().length, 1); const job = s.ledger.job('job_one')!; assert.deepEqual([job.state, job.sessionKind], ['ended', 'idle']);
    assert.deepEqual(s.receipts(), [...(call === 'send' ? [first] : []), later].map(d => ({ delivery_id: d.delivery_id, state: 'failed', note: 'session_ended' })));
  });
}
test('a finished turn that the ledger did not take yet goes out when the job is given up at its deadline', async t => {
  const s = await setup(t, { kind: 'turn_running' }), record = s.ledger.recordTurn; s.ledger.recordTurn = () => { throw new Error('disk full'); };
  await s.emit(finished('one', 'the result')); await assert.rejects(s.lane.expire()); assert.deepEqual(s.statuses(), []); s.ledger.recordTurn = record;
  await s.lane.expire(); assert.deepEqual(results(s), ['the result']); assert.deepEqual(s.statuses().map(x => x.output), [GIVEN_UP]);
});
test('a turn that the ledger never takes does not keep a job past its deadline', async t => {
  const s = await setup(t, { kind: 'turn_running' }); s.ledger.recordTurn = () => { throw new Error('disk full'); }; await s.emit(finished('one', 'the result'));
  for (let n = 0; n < 3; n++) await assert.rejects(s.lane.expire()); await s.lane.expire(); assert.deepEqual(s.statuses().map(x => x.output), [GIVEN_UP]);
});
test('a settle whose session is over keeps its own outcome at the deadline', async t => {
  const s = await setup(t), heal = refuseEnd(s); await s.lane.settle('requested', 'settled', { note: 'kept' }); assert.deepEqual(s.statuses(), []);
  heal(); await s.lane.expire(); assert.deepEqual(s.statuses().map(x => [x.state, (x.output as Record<string, unknown>).ended, (x.output as Record<string, unknown>).note]), [['succeeded', 'settled', 'kept']]);
  assert.equal(s.ledger.job('job_one')!.reattachPending, false); s.clock.advance(120_000); await tick(); assert.equal(s.statuses().length, 1);
});
test('a stored cancel keeps idle settle from starting a wrap-up prompt or pushing, and stops park', async t => {
  const s = await setup(t, { input: { idle: { wrapup_turn: true }, deliver: { push_branch: true } } });
  let parks = 0; s.handle.park = async () => { parks++; }; s.handle.interrupt = async () => { throw new Error('refused'); };
  await s.lane.cancel('req'); assert.deepEqual(s.statuses(), []);
  await s.lane.park(); assert.equal(parks, 0);
  await s.lane.settle('wrapup', 'idle_wrapup', { quiescence: 'assumed' });
  assert.equal(s.sends.length, 0); assert.equal(s.delivered(), 0);
  assert.deepEqual(s.statuses().map(x => x.state), ['cancelled']);
});
test('a stored cancel decides how the job ends on process exit, at expire, and behind a settle whose session is over', async t => {
  const exited = await setup(t, { kind: 'turn_running', input: { deliver: { push_branch: true } } });
  exited.handle.interrupt = async () => { throw new Error('refused'); };
  await exited.lane.cancel('req');
  await exited.emit({ type: 'process_exited', at: new Date(0).toISOString(), code: 1, resumable: false });
  assert.deepEqual(exited.statuses().map(x => x.state), ['cancelled']); assert.equal(exited.delivered(), 0);

  const expired = await setup(t, { input: { deliver: { push_branch: true } } });
  expired.handle.interrupt = async () => { throw new Error('refused'); };
  expired.handle.settle = async () => { throw new Error('refused'); };
  await expired.lane.cancel('req');
  await expired.lane.expire();
  assert.deepEqual(expired.statuses().map(x => x.state), ['cancelled']);
  assert.equal(expired.ledger.job('job_one')!.reattachPending, true);

  const over = await setup(t, { input: { deliver: { push_branch: true } } }), heal = refuseEnd(over);
  let pushes = 0, pushAllowed = false;
  over.deps.deliver = async () => { if (!pushAllowed) throw new Error('network'); pushes++; return { pushed: true }; };
  // First settle ends the backend session, then fails before recording the end.
  await over.lane.settle('requested', 'settled');
  assert.deepEqual(over.statuses(), []); assert.equal(pushes, 0);
  heal(); pushAllowed = true;
  await over.lane.cancel('req');
  assert.deepEqual(over.statuses().map(x => x.state), ['cancelled']);
  assert.equal(pushes, 0); assert.deepEqual(over.calls, ['settle:requested']);
});

test('a policy refusal on an unconfirmed follow-up fails at once with failed/unconfirmed and a note naming the refusal, and refuses buffered input', async t => {
  const s = await setup(t);
  let calls = 0;
  s.handle.send = async () => {
    if (calls++ === 0) throw new Error('connection_closed');
    throw new SessionRefused('Codex effective sandbox mismatch', { unconfirmed: true });
  };
  const first = s.message('unsure'), second = s.message('buffered', 'wake_idle');
  await assert.rejects(s.lane.handleMessage(first));
  assert.equal(await s.lane.handleMessage(second), 'buffered');
  s.clock.advance(1000); await tick();
  assert.deepEqual(s.receipts(), [
    { delivery_id: first.delivery_id, state: 'failed', note: 'unconfirmed' },
    { delivery_id: second.delivery_id, state: 'failed', note: 'the session no longer has the permissions of its job (Codex effective sandbox mismatch), so nothing is sent to it; settle or cancel the job, and launch again if the work is still needed' },
  ]);
  const notes = s.replies().filter(r => r.idempotency_key.includes('.unconfirmed.'));
  assert.equal(notes.length, 1);
  assert.match(notes[0].content.text, /may or may not have reached the agent/);
  assert.match(notes[0].content.text, /Codex effective sandbox mismatch/);
  assert.doesNotMatch(notes[0].content.text, /10 minutes/);
  assert.equal(s.sends.length, 0);
});

test('refuse(reason) behind a restart fails sending batches as unconfirmed with a policy note and refuses buffered inputs', async t => {
  const s = await setup(t);
  s.handle.send = async () => { throw new Error('connection_closed'); };
  const first = s.message('unsure'), second = s.message('buffered', 'wake_idle');
  await assert.rejects(s.lane.handleMessage(first));
  assert.equal(await s.lane.handleMessage(second), 'buffered');
  await s.lane.stop();
  const next = createLane(s.ledger.job('job_one')!, s.deps);
  t.after(() => next.stop());
  await next.refuse('Codex effective sandbox mismatch');
  assert.deepEqual(s.receipts(), [
    { delivery_id: first.delivery_id, state: 'failed', note: 'unconfirmed' },
    { delivery_id: second.delivery_id, state: 'failed', note: 'the session no longer has the permissions of its job (Codex effective sandbox mismatch), so nothing is sent to it; settle or cancel the job, and launch again if the work is still needed' },
  ]);
  const notes = s.replies().filter(r => r.idempotency_key.includes('.unconfirmed.'));
  assert.equal(notes.length, 1);
  assert.match(notes[0].content.text, /may or may not have reached the agent/);
  assert.match(notes[0].content.text, /Codex effective sandbox mismatch/);
});

test('settle does not stall when promptTaken throws SessionRefused or SessionKept', async t => {
  for (const err of [new SessionRefused('Codex effective sandbox mismatch'), new SessionKept('archived')]) {
    const s = await setup(t, { attach: false });
    s.handle.promptArrival = () => new Promise<void>(() => {});
    s.handle.promptTaken = async () => { throw err; };
    s.lane.attach(s.handle); await tick();
    await s.lane.settle('requested', 'settled');
    assert.deepEqual(s.statuses().map(x => x.state), ['succeeded']);
  }
});

test('a clock setback never subtracts from the 10-minute unconfirmed wait for a follow-up or launch prompt', async t => {
  // 1. Follow-up input_unresolved with a 1-hour wall-clock setback.
  const s = await setup(t, { attach: false });
  let offset = 10_000_000;
  const baseNow = s.clock.now.bind(s.clock);
  s.clock.now = () => baseNow() + offset;
  let asked = 0;
  s.handle.send = async () => { if (asked++) throw new Error('input_unresolved'); throw new Error('connection_closed'); };
  s.lane.attach(s.handle); await tick();
  const d = s.message('lost');
  await assert.rejects(s.lane.handleMessage(d));
  s.clock.advance(1000); await tick(); // first input_unresolved records wait.since
  offset -= 3_600_000; // wall clock steps back 1 hour
  for (let n = 0; n < 30; n++) { s.clock.advance(30_000); await tick(); } // 15 minutes of retries
  assert.deepEqual(s.receipts(), [{ delivery_id: d.delivery_id, state: 'failed', note: 'unconfirmed' }]);

  // 2. Launch prompt input_unresolved with a 1-hour wall-clock setback.
  const l = await setup(t, { attach: false });
  let launchOffset = 10_000_000;
  const launchBaseNow = l.clock.now.bind(l.clock);
  l.clock.now = () => launchBaseNow() + launchOffset;
  l.handle.turns = () => (async function* () { throw Object.assign(new Error('input_unresolved'), { cursor: '{"withoutPrompt":true}' }); })();
  l.lane.attach(l.handle); await tick(); // first input_unresolved records wait.since
  launchOffset -= 3_600_000; // wall clock steps back 1 hour
  for (let n = 0; n < 30; n++) { l.clock.advance(30_000); await tick(); } // 15 minutes of retries
  assert.equal(l.ledger.job('job_one')!.turnCursor, '{"withoutPrompt":true}');
});

test('an in-flight lane.cancel aborting a long wrap-up upload decides the end as cancelled without delivering', async t => {
  let putStarted!: () => void;
  const uploading = new Promise<void>(r => { putStarted = r; });
  const s = await setup(t, { input: { idle: { wrapup_turn: true }, deliver: { push_branch: true } } });
  s.deps.hub.putBlob = async (_b, _t, signal) => {
    putStarted();
    return new Promise((_res, rej) => {
      if (signal?.aborted) { rej(new Error('aborted')); return; }
      signal?.addEventListener('abort', () => rej(new Error('aborted')), { once: true });
    });
  };
  await s.lane.settle('wrapup', 'idle_wrapup', { quiescence: 'assumed' });
  s.publish(finished('twrap', 'x'.repeat(1_200_000)));
  await uploading;
  await s.lane.cancel('req');
  assert.deepEqual(s.statuses().map(x => x.state), ['cancelled']);
  assert.equal(s.delivered(), 0);
});

test('wrapupAgain does not count ledger write failures as backend refusals and keeps trying while a turn runs', async t => {
  // 1. Ledger write errors during sendWrapup (both SQLite errcode errors and store write outage) are not counted against the 3-failure limit.
  {
    const s = await setup(t, { input: { idle: { wrapup_turn: true } } });
    const origSend = s.handle.send.bind(s.handle);
    let sendAttempt = 0;
    s.handle.send = async (inp, mode) => {
      sendAttempt++;
      if (sendAttempt === 1) throw new Error('transport_lost'); // initial startWrapup -> leaves wrapup unsure
      if (sendAttempt <= 6) throw Object.assign(new Error('database is locked'), { errcode: 5 }); // 5 ledger errors in wrapupAgain
      return origSend(inp, mode);
    };
    await s.lane.settle('wrapup', 'idle_wrapup');
    for (let n = 0; n < 5; n++) { s.clock.advance(30_000); await tick(); }
    assert.equal(s.ledger.kv('lane:job_one').get('wrapup') && JSON.parse(s.ledger.kv('lane:job_one').get('wrapup')!).state, 'sent', 'wrapup must still be pending after 5 ledger errors');
    s.clock.advance(30_000); await tick();
    assert.equal(s.sends.length, 1, 'wrapup sent once ledger recovered');
    await s.emit(finished('wrap', 'summary after ledger outage'));
    assert.deepEqual(s.statuses().map(x => [x.state, (x.output as Record<string, unknown>).summary]), [['succeeded', 'summary after ledger outage']]);
  }

  // 2. While backend activity reports turnRunning === true, wrapupAgain keeps trying instead of giving up after 3 errors.
  {
    const s = await setup(t, { input: { idle: { wrapup_turn: true } } });
    let running = true, tries = 0;
    s.handle.send = async () => { tries++; throw new Error('busy'); };
    s.handle.activity = async () => ({ turnRunning: running, openApprovals: 0, queuedInputs: 0, backgroundTasks: { known: 0, observable: true }, lastActivityAt: new Date(s.clock.now()).toISOString() });
    await s.lane.settle('wrapup', 'idle_wrapup');
    for (let n = 0; n < 5; n++) { s.clock.advance(30_000); await tick(); }
    assert.ok(tries >= 6, 'tried at least 6 times');
    assert.equal(JSON.parse(s.ledger.kv('lane:job_one').get('wrapup')!).state, 'sent', 'wrapup must not be abandoned while turnRunning is true');
    running = false;
    await s.emit(finished('wrap', 'finished running wrapup'));
    assert.deepEqual(s.statuses().map(x => [x.state, (x.output as Record<string, unknown>).summary]), [['succeeded', 'finished running wrapup']]);
  }
});

test('a stored idle end gives way only to a cancel, a settle or the deadline, not to process_exited', async t => {
  // 1. process_exited must NOT overwrite a stored idle_wrapup end.
  {
    const s = await setup(t);
    const origSettle = s.handle.settle.bind(s.handle);
    let fail = true;
    s.handle.settle = async m => { if (fail) { fail = false; throw new SettleUnfinished('lost_answer'); } return origSettle(m); };
    await s.lane.settle('wrapup', 'idle_wrapup', { quiescence: 'proven' });
    assert.equal(JSON.parse(s.ledger.kv('lane:job_one').get('ending')!).ended, 'idle_wrapup');
    await s.emit({ type: 'process_exited', at: new Date(0).toISOString(), code: 1, resumable: false, reason: 'crashed' });
    assert.deepEqual(s.statuses().map(x => [x.state, (x.output as Record<string, unknown>).ended]), [['succeeded', 'idle_wrapup']]);
  }
  // 2. settle, deadline and cancel still overtake a stored idle_wrapup end.
  for (const [how, expectedState, expectedEnded] of [
    ['settled', 'succeeded', 'settled'],
    ['deadline', 'succeeded', 'deadline'],
    ['cancel', 'cancelled', undefined],
  ] as const) {
    const s = await setup(t);
    const origSettle = s.handle.settle.bind(s.handle);
    let fail = true;
    s.handle.settle = async m => { if (fail) { fail = false; throw new SettleUnfinished('lost_answer'); } return origSettle(m); };
    await s.lane.settle('wrapup', 'idle_wrapup', { quiescence: 'proven' });
    if (how === 'cancel') await s.lane.cancel('req');
    else await s.lane.settle(how === 'deadline' ? 'wrapup' : 'requested', how);
    assert.deepEqual(s.statuses().map(x => [x.state, (x.output as Record<string, unknown>).ended]), [[expectedState, expectedEnded]], how);
  }
});

test('endLater logs session end not finished once per outage, not on every retry', async t => {
  const s = await setup(t);
  const origSettle = s.handle.settle.bind(s.handle);
  let failSettle = 5;
  s.handle.settle = async m => { if (failSettle-- > 0) throw new SettleUnfinished('offline'); return origSettle(m); };
  await s.lane.settle('requested', 'settled');
  for (let n = 0; n < 4; n++) { s.clock.advance(30_000); await tick(); }
  const count = () => s.log.entries.filter(e => e.msg === 'session end not finished; retrying').length;
  assert.equal(count(), 1, 'logged once across 5 failed tries of one outage');
  // Backend recovers and settles, then a new ledger outage hits recordEnd for 3 tries -> logged once more for the second outage.
  refuseEnd(s, 3);
  for (let n = 0; n < 3; n++) { s.clock.advance(30_000); await tick(); }
  assert.equal(count(), 2, 'logged once more for a distinct later outage');
  s.clock.advance(30_000); await tick();
  assert.deepEqual(s.statuses().map(x => x.state), ['succeeded']);
});

test('waitUnread persists awaitingTurn atomically with ending when launch prompt went out, and does not wait when prompt never went out', async t => {
  // 1. Atomic failure: if kv write for awaitingTurn fails, ending is not committed either.
  {
    const s = await setup(t, { attach: false });
    const origKv = s.ledger.kv.bind(s.ledger);
    let blockAwaiting = true;
    const wrappedLedger = {
      ...s.ledger,
      kv: (ns: string) => {
        const kv = origKv(ns);
        return ns === 'lane:job_one' ? { ...kv, set: (k: string, v: string) => { if (blockAwaiting && k === 'awaitingTurn') throw new Error('disk'); kv.set(k, v); } } : kv;
      },
    };
    const lane = createLane(s.ledger.job('job_one')!, { ...s.deps, ledger: wrappedLedger, launchPrompted: () => true });
    t.after(() => lane.stop());
    await lane.settle('requested', 'settled');
    assert.equal(s.ledger.kv('lane:job_one').get('ending'), undefined, 'ending rolled back with awaitingTurn');
    assert.equal(s.ledger.kv('lane:job_one').get('awaitingTurn'), undefined);
    blockAwaiting = false;
    s.clock.advance(2_000); await tick();
    assert.ok(s.ledger.kv('lane:job_one').get('ending'), 'ending persisted once ledger recovers');
    assert.equal(s.ledger.kv('lane:job_one').get('awaitingTurn'), '1', 'awaitingTurn persisted in same commit');
  }
  // 2. Prompt never went out (launchPrompted false): settle ends immediately with no awaitingTurn and no wait.
  {
    const s = await setup(t, { attach: false });
    const before = s.clock.now();
    await s.lane.settle('requested', 'settled');
    assert.equal(s.clock.now(), before);
    assert.equal(s.ledger.kv('lane:job_one').get('awaitingTurn'), undefined);
    assert.deepEqual(s.statuses().map(x => x.state), ['succeeded']);
  }
});

test('a cancel overtaking a failed recordEnd preserves launching and accepted flags on ending', async t => {
  // 1. launching job: settle fails recordEnd -> state is settling with ending.launching=true -> cancel keeps launching=true and marks reattachPending.
  {
    const s = await setup(t, { attach: false });
    const heal = refuseEnd(s, 1);
    await s.lane.settle('requested', 'settled');
    assert.equal(s.ledger.job('job_one')!.state, 'settling');
    assert.equal(JSON.parse(s.ledger.kv('lane:job_one').get('ending')!).launching, true);
    heal();
    await s.lane.cancel('req');
    const job = s.ledger.job('job_one')!;
    assert.deepEqual([job.state, job.terminal, job.reattachPending], ['ended', 'cancelled', true]);
  }
  // 2. accepted job marked pending: settle fails recordEnd -> state is settling with ending.accepted=true -> cancel keeps accepted=true and clears reattachPending.
  {
    const s = await setup(t, { attach: false });
    s.ledger.updateJob('job_one', { state: 'accepted', reattachPending: true });
    s.ledger.kv('reattach').set('job_one', JSON.stringify({ since: 100, nextAt: 30100, noted: false }));
    const heal = refuseEnd(s, 1);
    await s.lane.settle('requested', 'settled');
    assert.equal(s.ledger.job('job_one')!.state, 'settling');
    assert.equal(JSON.parse(s.ledger.kv('lane:job_one').get('ending')!).accepted, true);
    heal();
    await s.lane.cancel('req');
    const job = s.ledger.job('job_one')!;
    assert.deepEqual([job.state, job.terminal, job.reattachPending], ['ended', 'cancelled', false]);
  }
});

/** Puts the requester's cancel into the ingress queue. `refuse` is what the dispatcher does with one that the lane did not store. */
function queueCancel(s: Awaited<ReturnType<typeof setup>>, id = 'cancel') {
  const d = s.message('stop'); d.delivery_id = `dly_${id}`;
  Object.assign(d.message, { kind: 'job_status', job_status: { job_id: 'job_one', sequence: 1, state: 'cancelled' } });
  s.ledger.admit({ deliveryId: d.delivery_id, cursor: id, threadId: 'thr_one', messageId: d.message.message_id, sender: 'req', delivery: d, receivedAt: 100 });
  return { refuse: () => s.ledger.finishIngress(d.delivery_id, 'failed', 'internal_error') };
}
const storesCancel = (sql: string, args: unknown[]) => sql.startsWith('INSERT INTO kv') && args[1] === 'cancel';
/** The ledger does not take a cancel until the returned function is called. */
function refuseCancel(t: TestContext) {
  const heal = gateWrites((run, sql, args) => { if (storesCancel(sql, args)) throw new Error('disk full'); return run(); });
  t.after(heal); return heal;
}
const seconds = async (s: Awaited<ReturnType<typeof setup>>, n: number) => { for (let i = 0; i < n; i++) { s.clock.advance(1000); await tick(); } };
const lastEnd = (s: Awaited<ReturnType<typeof setup>>) => s.statuses().map(x => [x.state, (x.output as Record<string, unknown>).ended]);

test('a queued cancel that the ledger did not take leaves no trace in the end that was asked for: before the session is ended, behind it, and while a turn is unrecorded', async t => {
  // The write that begins the end fails.
  const before = await setup(t); let cancel = queueCancel(before); const heal = refuseCancel(t);
  await before.lane.settle('requested', 'settled'); assert.deepEqual(before.statuses(), []); assert.deepEqual(before.calls, []);
  cancel.refuse(); heal(); await seconds(before, 5); assert.deepEqual(lastEnd(before), [['succeeded', 'settled']]); assert.deepEqual(before.calls, ['settle:requested']);
  // The session is over, and the write that ends the job fails.
  const behind = await setup(t), end = refuseEnd(behind); await behind.lane.settle('requested', 'settled'); assert.deepEqual(behind.statuses(), []);
  cancel = queueCancel(behind); await seconds(behind, 5); assert.deepEqual(behind.statuses(), []);
  cancel.refuse(); end(); await seconds(behind, 30); assert.deepEqual(lastEnd(behind), [['succeeded', 'settled']]);
  // The finished turn that goes out first is not taken.
  const turn = await setup(t, { kind: 'turn_running' }), record = turn.ledger.recordTurn; turn.ledger.recordTurn = () => { throw new Error('disk full'); };
  await turn.emit(finished('one', 'the result')); cancel = queueCancel(turn); await turn.lane.settle('wrapup', 'idle_wrapup');
  cancel.refuse(); turn.ledger.recordTurn = record; await seconds(turn, 15); assert.deepEqual(lastEnd(turn), [['succeeded', 'idle_wrapup']]); assert.deepEqual(results(turn), ['the result']);
});
// A cancel that is only queued holds everything back. The dispatcher can refuse it without a word to the lane.
test('a message that a queued cancel held back goes out once that cancel is refused', async t => {
  const s = await setup(t, { kind: 'turn_running' }), d = s.message('the second task', 'wake_idle');
  assert.equal(await s.lane.handleMessage(d), 'buffered'); const cancel = queueCancel(s);
  await s.emit(finished('one', 'the result')); await seconds(s, 40); assert.equal(s.sends.length, 0);
  cancel.refuse(); await seconds(s, 40); assert.deepEqual(s.sends.map(x => x.input.items.map(i => i.deliveryId)), [[d.delivery_id]]);
});
test('while a cancel stays queued the lane looks less and less often, and at the latest 30 s after its refusal the message goes out', async t => {
  const s = await setup(t, { kind: 'turn_running' }), d = s.message('the second task', 'wake_idle'); s.ledger.updateJob('job_one', { deadlineAt: 86_400_000 }); let looks = 0;
  const timer = s.clock.timer; s.clock.timer = (ms, fn) => { if (/scheduleRecovery/.test(new Error().stack ?? '')) looks++; return timer(ms, fn); };
  await s.lane.handleMessage(d); const cancel = queueCancel(s); await s.emit(finished('one', 'the result')); await seconds(s, 600); assert.ok(looks >= 15 && looks <= 30, `${looks} looks in 10 minutes`); assert.equal(s.sends.length, 0);
  cancel.refuse(); await seconds(s, 30); assert.deepEqual(s.sends.map(x => x.input.items.map(i => i.deliveryId)), [[d.delivery_id]]);
  s.handle.send = async () => { throw new Error('the connection was lost'); }; await s.emit(finished('two')); looks = 0; await s.lane.handleMessage(s.message('the third task')).catch(() => {}); await seconds(s, 3); assert.ok(looks >= 2, 'the pauses begin anew');
});
test('a turn whose record failed is read again once the cancel that was queued meanwhile is refused', async t => {
  const s = await setup(t, { kind: 'turn_running' }), record = s.ledger.recordTurn;
  s.ledger.recordTurn = () => { s.ledger.recordTurn = record; throw new Error('disk full'); };
  await s.emit(finished('one', 'the result')); const cancel = queueCancel(s); await seconds(s, 40); assert.deepEqual(results(s), []);
  cancel.refuse(); await seconds(s, 40); assert.deepEqual(results(s), ['the result']);
});
test('a batch that the backend refuses behind a queued cancel is sent in parts once that cancel is refused', async t => {
  const s = await setup(t, { kind: 'turn_running' }), send = s.handle.send.bind(s.handle); let cancel: ReturnType<typeof queueCancel> | undefined;
  s.handle.send = async (input, mode) => { if (input.items.length > 1) { cancel = queueCancel(s); throw new Error('input_too_large'); } return send(input, mode); };
  const first = s.message('first', 'wake_idle'), second = s.message('second', 'wake_idle'); await s.lane.handleMessage(first); await s.lane.handleMessage(second);
  await s.emit(finished('one', 'the result')); assert.ok(cancel); await seconds(s, 40); assert.equal(s.sends.length, 0);
  cancel.refuse(); await seconds(s, 40); await s.emit(finished('two')); await seconds(s, 5);
  assert.deepEqual(s.sends.flatMap(x => x.input.items.map(i => i.deliveryId)), [first.delivery_id, second.delivery_id]);
});
test('a batch of unknown fate that a queued cancel held back is sent again once that cancel is refused', async t => {
  const s = await setup(t), send = s.handle.send.bind(s.handle); let away = true, cancel: ReturnType<typeof queueCancel> | undefined;
  s.handle.send = async (input, mode) => { if (away) { cancel = queueCancel(s); away = false; throw new Error('the connection was lost'); } return send(input, mode); };
  const d = s.message('a task'); await s.lane.handleMessage(d).catch(() => {}); assert.ok(cancel); await seconds(s, 40); assert.equal(s.sends.length, 0);
  cancel.refuse(); await seconds(s, 40); assert.deepEqual(s.sends.map(x => x.input.items.map(i => i.deliveryId)), [[d.delivery_id]]);
});
/** The backend takes the message, and its answer is lost. A message that it has already is not taken again. */
function loseAnswer(s: Awaited<ReturnType<typeof setup>>) {
  const has: string[] = [], send = s.handle.send.bind(s.handle); let lost = true;
  s.handle.send = async (input, mode) => {
    const id = input.items[0].deliveryId, again = has.includes(id); if (!again) has.push(id);
    const result = again ? { mode } : await send(input, mode); if (lost) { lost = false; throw new Error('the connection was lost'); } return result;
  };
  return has;
}
for (const how of ['is refused', 'cannot be stored'] as const) test(`a turn that ends behind a message of unknown fate names it, also when it ends beside a cancel that ${how}`, async t => {
  const s = await setup(t), has = loseAnswer(s), d = s.message('a task'); await s.lane.handleMessage(d).catch(() => {});
  const cancel = how === 'is refused' ? queueCancel(s) : undefined; let go: (() => void) | undefined, said: Promise<unknown> | undefined;
  if (!cancel) { // It waits in the chain behind a control while the turn ends.
    s.handle.interrupt = () => new Promise<void>(r => { go = r; }); const hold = s.message('hold'); hold.message.metadata = { 'launch.control': 'interrupt' };
    refuseCancel(t); void s.lane.handleMessage(hold); await tick(); assert.ok(go); s.publish(finished('one', 'the result')); await tick(); said = s.lane.cancel('req').then(() => 'taken', () => 'refused'); go(); await tick();
  } else await s.emit(finished('one', 'the result'));
  await seconds(s, 5); if (said) assert.equal(await said, 'refused'); cancel?.refuse(); await seconds(s, 60);
  assert.deepEqual(s.replies().filter(r => r.metadata?.['launch.turn_id']).map(r => r.metadata!['launch.consumed']), [[d.message.message_id]]);
  const next = s.message('the next task', 'wake_idle'); await s.lane.handleMessage(next); await seconds(s, 5); assert.deepEqual(has, [d.delivery_id, next.delivery_id]); assert.deepEqual(s.statuses(), []);
});
for (const after of [0, 5]) test(`a turn that ends behind a message of unknown fate is posted when the cancel that was queued then is taken ${after} s later`, async t => {
  const s = await setup(t), has = loseAnswer(s); await s.lane.handleMessage(s.message('a task')).catch(() => {}); queueCancel(s); await s.emit(finished('one', 'the result'));
  await seconds(s, after); assert.deepEqual(s.statuses(), []); await s.lane.cancel('req'); await seconds(s, 60);
  assert.deepEqual(results(s), ['the result']); assert.deepEqual(s.statuses().map(x => x.state), ['cancelled']); assert.equal(has.length, 1); assert.equal(s.sends.length, 1);
  assert.equal(await Promise.race([s.lane.stop().then(() => 'stopped'), new Promise(r => setTimeout(r, 5000, 'hangs').unref())]), 'stopped');
});
for (const what of ['a message that waits', 'a message of unknown fate'] as const) test(`${what} goes out when the session comes back behind a queued cancel that is not taken and then refused`, async t => {
  const s = await setup(t, { attach: false }), d = s.message('a task'), store = s.ledger.kv('lane:job_one');
  s.ledger.addInput({ deliveryId: d.delivery_id, jobId: 'job_one', messageId: d.message.message_id, sender: 'req', text: 'a task', priority: 'wake', createdAt: 100 }); store.set(`plan:${d.delivery_id}`, 'buffer');
  if (what === 'a message of unknown fate') { s.ledger.markInputs([d.delivery_id], { state: 'sending', mode: 'start', batchId: 'b1', turnSeq: 0 }); store.set('awaitingTurn', '1'); }
  const cancel = queueCancel(s), heal = refuseCancel(t); s.lane.attach(s.handle); await tick(); await seconds(s, 3); assert.equal(s.sends.length, 0);
  cancel.refuse(); heal(); await seconds(s, 60); assert.deepEqual(s.sends.map(x => x.input.items.map(i => i.deliveryId)), [[d.delivery_id]]); assert.deepEqual(s.statuses(), []);
});
for (const cancelled of [false, true]) test(`a settle waits for a turn that is not read yet${cancelled ? ', also a minute behind a queued cancel that waited for it and was refused' : ''}`, async t => {
  const s = await setup(t, { attach: false }), store = s.ledger.kv('lane:job_one'); store.set('awaitingTurn', '1');
  const cancel = cancelled ? queueCancel(s) : undefined; s.lane.attach(s.handle); await seconds(s, 3); cancel?.refuse();
  await seconds(s, 60); assert.equal(store.get('cancel'), undefined); assert.deepEqual(s.statuses(), []);
  const over = s.lane.settle('requested', 'settled').catch(() => {}); await seconds(s, 3); assert.deepEqual(s.statuses(), []);
  await s.emit(finished('one', 'the result')); await seconds(s, 5); await over; assert.deepEqual(results(s), ['the result']); assert.deepEqual(lastEnd(s), [['succeeded', 'settled']]);
});
test('a settle directly behind the refusal of a queued cancel that had waited 9 s for an unread turn still waits for that turn', async t => {
  const s = await setup(t, { attach: false }), store = s.ledger.kv('lane:job_one'); store.set('awaitingTurn', '1');
  const cancel = queueCancel(s); s.lane.attach(s.handle); await seconds(s, 9); assert.deepEqual(s.statuses(), []); cancel.refuse();
  const over = s.lane.settle('requested', 'settled').catch(() => {}); await seconds(s, 5); assert.deepEqual(s.statuses(), []);
  await s.emit(finished('one', 'the result')); await seconds(s, 5); await over; assert.deepEqual(results(s), ['the result']); assert.deepEqual(lastEnd(s), [['succeeded', 'settled']]);
});
test('a deadline that comes while a queued cancel has waited 8 s for an unread turn still waits for that turn when the cancel is refused', async t => {
  const s = await setup(t, { attach: false }), store = s.ledger.kv('lane:job_one'); store.set('awaitingTurn', '1');
  const cancel = queueCancel(s); s.lane.attach(s.handle); await seconds(s, 8); assert.deepEqual(s.statuses(), []);
  const over = s.lane.settle('wrapup', 'deadline').catch(() => {}); await tick(); cancel.refuse(); await seconds(s, 4); assert.deepEqual(s.statuses(), []);
  await s.emit(finished('one', 'the result')); await seconds(s, 5); await over; assert.deepEqual(results(s), ['the result']); assert.equal(s.statuses().length, 1);
});
test('a second settle does not lengthen the wait for a turn that never comes', async t => {
  const s = await setup(t, { attach: false }), store = s.ledger.kv('lane:job_one'); store.set('awaitingTurn', '1'); s.lane.attach(s.handle); await tick();
  void s.lane.settle('requested', 'settled').catch(() => {}); await seconds(s, 7); assert.deepEqual(s.statuses(), []);
  void s.lane.settle('requested', 'settled').catch(() => {}); await seconds(s, 5); assert.deepEqual(lastEnd(s), [['succeeded', 'settled']]);
});
test('a session that exits behind a queued cancel which the ledger did not take still ends its job, with the exit', async t => {
  const s = await setup(t, { kind: 'turn_running' }), cancel = queueCancel(s), heal = refuseCancel(t);
  await s.emit({ type: 'process_exited', at: 'now', code: 1, resumable: false }); assert.deepEqual(s.statuses(), []);
  cancel.refuse(); heal(); await seconds(s, 5); assert.deepEqual(s.statuses().map(x => [x.state, (x.output as Record<string, unknown>).error]), [['failed', 'session_exited']]);
});
test('a cancel that the ledger did not take does not interrupt the agent, and what waited behind it goes on', async t => {
  const s = await setup(t, { attach: false, kind: 'turn_running' }), cancel = queueCancel(s), heal = refuseCancel(t), d = s.message('go on');
  s.lane.attach(s.handle); await tick(); assert.equal(await s.lane.handleMessage(d), 'relayed'); assert.equal(s.sends.length, 0); assert.deepEqual(s.calls, []);
  await assert.rejects(s.lane.cancel('req')); cancel.refuse(); heal(); await seconds(s, 5);
  assert.deepEqual(s.calls, []); assert.deepEqual(s.statuses(), []); assert.deepEqual(s.sends.map(x => [x.mode, x.input.items.map(i => i.deliveryId)]), [['steer', [d.delivery_id]]]);
});
test('a cancel that is stored ends the job as cancelled, whichever write behind it is refused', async t => {
  for (const by of ['cancel', 'settle'] as const) for (let nth = 1; ; nth++) {
    const s = await setup(t, { input: { deliver: { push_branch: true } } }); let left = -1; if (by === 'settle') queueCancel(s);
    const heal = gateWrites((run, sql, args) => { if (left > 0 && --left === 0) throw new Error('disk full'); const done = run(); if (left < 0 && storesCancel(sql, args)) left = nth; return done; });
    t.after(heal); await (by === 'settle' ? s.lane.settle('requested', 'settled') : s.lane.cancel('req')); await seconds(s, 40); heal();
    assert.deepEqual(s.statuses().map(x => x.state), ['cancelled'], `${by}, write ${nth}`); assert.equal(s.delivered(), 0);
    if (left !== 0) { assert.ok(nth > 4, `${nth} writes`); break; }
  }
});
test('a cancel that stops the push and is then refused leaves the push to the end that goes on', async t => {
  const s = await setup(t, { input: { deliver: { push_branch: true } } }), heal = refuseCancel(t), record = refuseEnd(s); let tries = 0, enter!: () => void; const pushing = new Promise<void>(r => { enter = r; });
  s.deps.deliver = async (_job, _r, opts) => {
    if (tries++) return { pushed: true, started: true };
    enter(); await new Promise<void>(r => opts!.signal!.addEventListener('abort', () => r(), { once: true })); return { pushed: false };
  };
  const settling = s.lane.settle('requested', 'settled'); await pushing; const cancel = queueCancel(s), refused = assert.rejects(s.lane.cancel('req')); await settling; await refused;
  assert.deepEqual(s.statuses(), []); cancel.refuse(); heal(); record(); await seconds(s, 5);
  assert.deepEqual(s.statuses().map(x => [x.state, (x.output as Record<string, unknown>).pushed]), [['succeeded', true]]); assert.equal(tries, 2);
});
test('a cancel that comes while git push runs ends the job as cancelled when the push fails', async t => {
  for (const pushed of [false, true]) {
    const s = await setup(t, { input: { deliver: { push_branch: true } } }); let push!: () => void, enter!: () => void; const pushing = new Promise<void>(r => { enter = r; });
    s.deps.deliver = async () => { enter(); await new Promise<void>(r => { push = r; }); return { pushed, started: true }; };
    const settling = s.lane.settle('requested', 'settled'); await pushing; const cancelling = s.lane.cancel('req'); await tick(); push(); await settling; await cancelling;
    assert.deepEqual(s.statuses().map(x => [x.state, (x.output as Record<string, unknown>).pushed]), [pushed ? ['succeeded', true] : ['cancelled', undefined]]);
  }
});
test('a push that failed is not tried again when the cancel that came meanwhile is refused', async t => {
  const s = await setup(t, { input: { deliver: { push_branch: true } } }), heal = refuseCancel(t), record = refuseEnd(s); let tries = 0, push!: () => void, enter!: () => void; const pushing = new Promise<void>(r => { enter = r; });
  s.deps.deliver = async () => { if (tries++) return { pushed: true, started: true }; enter(); await new Promise<void>(r => { push = r; }); return { pushed: false, started: true }; };
  const settling = s.lane.settle('requested', 'settled'); await pushing; const cancel = queueCancel(s), refused = assert.rejects(s.lane.cancel('req')); push(); await settling; await refused;
  assert.deepEqual(s.statuses(), []); cancel.refuse(); heal(); record(); await seconds(s, 5);
  assert.deepEqual(s.statuses().map(x => [x.state, (x.output as Record<string, unknown>).pushed]), [['succeeded', false]]); assert.equal(tries, 1);
});
test('a job that was never started gets no pending mark at its deadline, also when its end could not be recorded before', async t => {
  const s = await setup(t, { attach: false }); s.ledger.updateJob('job_one', { state: 'accepted' }); refuseEnd(s);
  await s.lane.settle('requested', 'settled'); assert.equal(s.ledger.job('job_one')!.state, 'settling'); await s.lane.expire();
  const job = s.ledger.job('job_one')!; assert.deepEqual([job.state, job.terminal, job.reattachPending], ['ended', 'failed', false]); assert.equal(s.ledger.kv('reattach').get('job_one'), undefined);
});
for (const what of ['a cancel in the queue', 'a cancel in the lane', 'the stop of the launcher', 'the exit of the agent'] as const) {
  test(`a batch that is refused as a whole is not sent in parts behind ${what}: the parts stay in the buffer`, async t => {
    const s = await setup(t, { kind: 'turn_running' }), stopping = new AbortController(), state = s.handle.state; s.deps.stopping = stopping.signal; const sizes: number[] = []; let cancelled: Promise<void> | undefined;
    s.handle.send = async inp => {
      sizes.push(inp.items.length);
      if (what === 'a cancel in the queue') queueCancel(s); else if (what === 'a cancel in the lane') cancelled = s.lane.cancel('req'); else if (what === 'the stop of the launcher') stopping.abort();
      else s.handle.state = () => ({ kind: 'ended', reason: 'exited', resumable: false });
      throw new Error('input_too_large');
    };
    const parts = [s.message('one', 'wake_idle'), s.message('two', 'wake_idle')]; for (const d of parts) await s.lane.handleMessage(d);
    await s.emit(finished()); await cancelled; assert.deepEqual(sizes, [2]); s.handle.state = state;
    assert.deepEqual(s.ledger.inputs('job_one', [what === 'a cancel in the lane' ? 'failed' : 'buffered']).map(r => r.deliveryId), parts.map(d => d.delivery_id));
  });
}
test('of several messages whose answers were lost none is sent again behind a cancel that comes in between', async t => {
  const s = await setup(t, { attach: false, kind: 'turn_running' }), sent: string[][] = [];
  for (const id of ['one', 'two']) { s.ledger.addInput({ deliveryId: id, jobId: 'job_one', messageId: `msg_${id}`, sender: 'req', text: id, priority: 'wake', createdAt: 100 }); s.ledger.markInputs([id], { state: 'sending', mode: 'steer', batchId: `b_${id}`, turnSeq: 0 }); }
  s.handle.send = async (inp, mode) => { sent.push(inp.items.map(i => i.deliveryId)); queueCancel(s); return { mode }; };
  s.lane.attach(s.handle); await tick(); assert.deepEqual(sent, [['one']]);
});
for (const how of ['fresh', 'again behind a restart'] as const) {
  test(`an interrupt that is refused behind the deadline of its job has one receipt (${how})`, async t => {
    const s = await setup(t, { kind: 'turn_running' }), d = s.message('stop'); d.message.metadata = { 'launch.control': 'interrupt' }; let refuse!: () => void, enter!: () => void; const asked = new Promise<void>(r => { enter = r; });
    s.handle.state = () => ({ kind: 'turn_running', turnId: 'one', since: '' });
    s.handle.interrupt = () => { enter(); return new Promise((_r, rej) => { refuse = () => rej(new CommandRefusedError('too_long', 'too long for the batch file')); }); };
    if (how !== 'fresh') s.ledger.kv('lane:job_one').set(`control:${d.delivery_id}`, JSON.stringify({ command: 'interrupt', state: 'claimed', turnSeq: 0, turnId: 'one' }));
    const handled = s.lane.handleMessage(d).catch(() => {}); await asked; await s.lane.expire(); refuse(); await handled; await tick();
    assert.deepEqual(s.receipts().filter(r => r.delivery_id === d.delivery_id), [{ delivery_id: d.delivery_id, state: 'processed' }]);
  });
}
/** The input row that the dispatcher makes for the launch message: open until the turn of the launch prompt is recorded. */
function launchInput(s: Awaited<ReturnType<typeof setup>>) {
  s.ledger.addInput({ deliveryId: 'dly_launch', jobId: 'job_one', messageId: 'msg_launch', sender: 'req', text: '', priority: 'wake', createdAt: 100 }); s.ledger.markInputs(['dly_launch'], { state: 'sent', mode: 'start', turnSeq: 0 });
}
test('a session that is idle when it comes owes the turn of its launch prompt: a settle waits 10 s for one that never comes, and not at all once it was read', async t => {
  const s = await setup(t, { attach: false }); launchInput(s); s.lane.attach(s.handle); await tick(); await s.lane.settle('requested', 'settled');
  await seconds(s, 9); assert.deepEqual(s.statuses(), []); await seconds(s, 1); assert.deepEqual(lastEnd(s), [['succeeded', 'settled']]);
  const read = await setup(t, { attach: false }); launchInput(read); read.lane.attach(read.handle); await read.emit(finished('one', 'the result')); assert.deepEqual(results(read), ['the result']); await read.lane.stop();
  const next = createLane(read.ledger.job('job_one')!, read.deps); t.after(() => next.stop()); next.attach(read.handle); await tick(); await next.settle('requested', 'settled'); assert.deepEqual(lastEnd(read), [['succeeded', 'settled']]);
});
/** A session that is at rest when it comes, whose first turn the stream has yet to give, and a message that came meanwhile. */
async function owedFirst(t: TestContext, change: (s: Awaited<ReturnType<typeof setup>>) => void = () => {}) {
  const s = await setup(t, { attach: false }); launchInput(s); change(s); s.lane.attach(s.handle); await tick();
  const d = s.message('the second task'); assert.equal(await s.lane.handleMessage(d), 'buffered'); assert.equal(s.sends.length, 0);
  return { s, d, sent: () => s.sends.map(x => [x.mode, x.input.items.map(i => i.deliveryId)]), consumed: () => s.replies().filter(r => r.metadata?.['launch.turn_id']).map(r => r.metadata!['launch.consumed']) };
}
test('input that waits for the first turn goes out behind it, and is not credited to it', async t => {
  const { s, d, sent, consumed } = await owedFirst(t); await seconds(s, 9); assert.deepEqual(sent(), []);
  await s.emit(finished('one', 'the result')); assert.deepEqual(consumed(), [['msg_launch']]); assert.deepEqual(sent(), [['start', [d.delivery_id]]]);
});
test('input waits for a first turn that a broken stream cannot give yet, also longer than 10 s', async t => {
  let broken = true; const { s, d, sent, consumed } = await owedFirst(t, s => { const turns = s.handle.turns.bind(s.handle); s.handle.turns = async function* (...args) { if (broken) throw new Error('stream'); yield* turns(...args); }; });
  s.publish(finished('one', 'the result')); await seconds(s, 40); assert.deepEqual(sent(), []);
  broken = false; await seconds(s, 60); assert.deepEqual(results(s), ['the result']); assert.deepEqual(consumed(), [['msg_launch']]); assert.deepEqual(sent(), [['start', [d.delivery_id]]]);
});
test('input that waits for a first turn that never comes goes out when the stream has worked for 10 s, also behind a failure', async t => {
  let calls = 0; const { s, d, sent } = await owedFirst(t, s => {
    const turns = s.handle.turns.bind(s.handle); s.handle.turns = async function* (...args) { if (++calls === 1) throw new Error('stream'); yield* turns(...args); };
  });
  await seconds(s, 10); assert.equal(calls, 2); assert.deepEqual(sent(), []); await seconds(s, 10); assert.deepEqual(sent(), [['start', [d.delivery_id]]]); assert.equal(s.log.text().split('\n').length, 1, s.log.text());
});
for (const what of ['stream', 'activity'] as const) test(`input that waits for the first turn goes out after 10 minutes in which ${what === 'stream' ? 'the stream always fails' : 'the backend never answers'}`, async t => {
  const { s, d, sent } = await owedFirst(t, s => { if (what === 'stream') s.handle.turns = async function* () { throw new Error('stream'); }; else s.handle.activity = async () => { throw new Error('away'); }; });
  await seconds(s, 590); assert.deepEqual(sent(), []); await seconds(s, 30); assert.deepEqual(sent(), [['start', [d.delivery_id]]]);
});
test('a backend whose calls hang has not answered: input waits until 10 s after its first answer', async t => {
  let away = true; const { s, d, sent, consumed } = await owedFirst(t, s => { const activity = s.handle.activity.bind(s.handle); s.handle.activity = async () => { if (away) { await s.clock.sleep(30_000); throw new Error('timeout'); } return activity(); }; });
  await seconds(s, 40); assert.equal(await s.lane.handleMessage(s.message('hold', 'hold')), 'buffered'); away = false; await seconds(s, 36); assert.deepEqual(sent(), []);
  await s.emit(finished('one', 'the result')); assert.deepEqual(consumed(), [['msg_launch']]); assert.equal(sent().length, 1); assert.ok(sent()[0][1].includes(d.delivery_id));
});
test('behind a restart input waits without a limit for a turn that the launcher saw running or has started itself, and 10 s for one that it did not', async t => {
  for (const [last, limit] of [['saw it running', false], ['did not', true], ['did not, and the one before it neither', true], ['saw it running, and the one before it did not', false], ['sent an input after the limit', false]] as const) {
    const s = await setup(t, { attach: false }); let lane = s.lane, running = false; launchInput(s);
    s.handle.state = () => ({ kind: running ? 'turn_running' : 'idle' }) as SessionState; s.handle.activity = async () => ({ turnRunning: running, openApprovals: 0, queuedInputs: 0, backgroundTasks: { known: 0, observable: true }, lastActivityAt: '' });
    const start = async (runs = false) => { await lane.stop(); running = runs; lane = createLane(s.ledger.job('job_one')!, s.deps); lane.attach(s.handle); await tick(); }; t.after(() => lane.stop());
    if (last.includes('before it')) { await start(); await seconds(s, 3); }
    await start(last.startsWith('saw'));
    if (last.startsWith('sent')) { await lane.handleMessage(s.message('the second task')); await seconds(s, 12); assert.equal(s.sends.length, 1); }
    const before = s.sends.length; await start(); assert.equal(await lane.handleMessage(s.message('the next task')), 'buffered', last);
    await seconds(s, 9); assert.equal(s.sends.length, before, last); await seconds(s, 60); assert.equal(s.sends.length, before + (limit ? 1 : 0), last);
  }
});
test('a first turn that only activity() knows of runs on, and what waited goes out behind it', async t => {
  const { s, d, sent, consumed } = await owedFirst(t, s => { s.handle.activity = async () => ({ turnRunning: true, openApprovals: 0, queuedInputs: 0, backgroundTasks: { known: 0, observable: true }, lastActivityAt: '' }); });
  assert.equal(s.ledger.kv('lane:job_one').get('owed'), '1'); await seconds(s, 30); assert.deepEqual(sent(), []); assert.equal(s.ledger.job('job_one')!.sessionKind, 'turn_running'); assert.equal(s.ledger.kv('lane:job_one').get('owed'), undefined);
  await s.emit(finished('one', 'the result')); assert.deepEqual(consumed(), [['msg_launch']]); assert.deepEqual(sent(), [['start', [d.delivery_id]]]);
});
test('input that waits for the first turn is not credited to one that the stream gives while the lane is busy', async t => {
  const { s, d, sent, consumed } = await owedFirst(t); let go!: () => void; s.handle.interrupt = () => new Promise<void>(r => { go = r; });
  await seconds(s, 8); const stop = s.message('stop'); stop.message.metadata = { 'launch.control': 'interrupt' }; const handled = s.lane.handleMessage(stop); await tick();
  await seconds(s, 4); s.publish(finished('one', 'the result')); await seconds(s, 3); assert.deepEqual(sent(), []); go(); await handled; await seconds(s, 2);
  assert.deepEqual(consumed(), [['msg_launch']]); assert.deepEqual(sent(), [['start', [d.delivery_id]]]);
});
test('the 10 s in which input waits for the first turn begin anew when the stream had to be read again', async t => {
  let fail!: () => void, calls = 0; const { s, d, sent } = await owedFirst(t, s => { const turns = s.handle.turns.bind(s.handle); s.handle.turns = async function* (after, signal) { if (++calls === 1) await new Promise((_r, reject) => { fail = () => reject(new Error('stream')); }); yield* turns(after, signal); }; });
  await seconds(s, 6); fail(); await tick(); await seconds(s, 9); assert.equal(calls, 2); assert.deepEqual(sent(), []); await seconds(s, 4); assert.deepEqual(sent(), [['start', [d.delivery_id]]]);
});
const busyWith = (turnRunning: boolean) => ({ turnRunning, openApprovals: 0, queuedInputs: 0, backgroundTasks: { known: 0, observable: true }, lastActivityAt: '' });
for (const [from, to] of [[0, 8], [4, 8]]) test(`a first turn that ran only from ${from} s to ${to} s, and that the stream gives at 14 s, is waited for`, async t => {
  let runs = false; const { s, d, sent, consumed } = await owedFirst(t, s => { runs = from === 0; s.handle.activity = async () => busyWith(runs); });
  await seconds(s, from); runs = true; await seconds(s, to - from); runs = false; await seconds(s, 14 - to); assert.deepEqual(sent(), []);
  await s.emit(finished('one', 'the result')); assert.deepEqual(consumed(), [['msg_launch']]); assert.deepEqual(sent(), [['start', [d.delivery_id]]]);
});
for (const away of [false, true]) test(`the backend is not asked for the first turn while an end waits for ${away ? 'a backend that is away' : 'one that refuses it'}`, async t => {
  let asked = 0; const { s, sent } = await owedFirst(t, s => { s.handle.activity = async () => { if (/askFirst/.test(new Error().stack ?? '')) asked++; if (away) throw new Error('away'); return busyWith(false); }; s.handle.settle = async () => { throw new SettleUnfinished('refused'); }; });
  await seconds(s, 2); assert.equal(asked, 1); await s.lane.settle('requested', 'settled').catch(() => {}); await seconds(s, 60); assert.equal(asked, 1); assert.deepEqual(sent(), []); // The end has questions of its own.
});
test('a backend that is away is asked for the first turn every 5 s', async t => {
  let asked = 0; const { s } = await owedFirst(t, s => { s.handle.activity = async () => { asked++; throw new Error('away'); }; });
  await seconds(s, 61); assert.equal(asked, 13);
});
test('input that waits for the first turn stays when a queued cancel comes while the backend is asked, and goes out when it is not taken', async t => {
  let slow = false; const { s, d, sent } = await owedFirst(t, s => { s.handle.activity = async () => { if (slow) await s.clock.sleep(3000); return busyWith(false); }; });
  await seconds(s, 9); slow = true; await seconds(s, 3); const cancel = queueCancel(s); await seconds(s, 4); assert.deepEqual(sent(), []);
  slow = false; cancel.refuse(); await seconds(s, 16); assert.deepEqual(s.statuses(), []); assert.deepEqual(sent(), [['start', [d.delivery_id]]]);
});
test('input that waits for a first turn that never comes goes out behind a queued cancel that the ledger did not take', async t => {
  const { s, d, sent } = await owedFirst(t); await seconds(s, 8); const cancel = queueCancel(s); await seconds(s, 8); assert.deepEqual(sent(), []);
  cancel.refuse(); await seconds(s, 16); assert.deepEqual(s.statuses(), []); assert.deepEqual(sent(), [['start', [d.delivery_id]]]);
});
test('time in which a queued cancel holds the wait does not count: a first turn that ran meanwhile is waited for', async t => {
  let runs = false; const { s, sent } = await owedFirst(t, s => { s.handle.activity = async () => busyWith(runs); });
  await seconds(s, 3); const cancel = queueCancel(s); await seconds(s, 1); runs = true; await seconds(s, 4); runs = false; await seconds(s, 1);
  cancel.refuse(); await seconds(s, 6); assert.deepEqual(sent(), []);
});
test('input waits for a first turn that the stream has given and has to give again, also when that takes 40 s', async t => {
  let calls = 0; const { s, d, sent, consumed } = await owedFirst(t, s => { const turns = s.handle.turns.bind(s.handle); s.handle.turns = async function* (after, signal) { if (++calls > 1) await s.clock.sleep(40_000, signal); yield* turns(after, signal); }; });
  const record = s.ledger.recordTurn; s.ledger.recordTurn = () => { s.ledger.recordTurn = record; throw new Error('disk I/O error'); };
  await s.emit(finished('one', 'the result')); await seconds(s, 35); assert.equal(calls, 2); assert.deepEqual(sent(), []);
  await seconds(s, 10); assert.deepEqual(consumed(), [['msg_launch']]); assert.deepEqual(sent(), [['start', [d.delivery_id]]]);
});
test('input that waits for a first turn that never comes goes out a little later when the ledger fails at the end of the wait', async t => {
  const { s, d, sent } = await owedFirst(t); s.handle.activity = async () => { throw new Error('away'); }; s.handle.state = () => ({ kind: 'turn_running' }) as SessionState; await seconds(s, 595);
  const tx = s.ledger.tx; let failed = 0; s.ledger.tx = () => { failed++; s.ledger.tx = tx; throw new Error('disk I/O error'); };
  await seconds(s, 6); assert.equal(failed, 1); assert.equal(s.ledger.job('job_one')!.sessionKind, 'idle'); await seconds(s, 6); assert.equal(s.ledger.job('job_one')!.sessionKind, 'turn_running'); assert.deepEqual(sent(), []);
  await s.emit(finished('one', 'the result')); assert.deepEqual(sent(), [['start', [d.delivery_id]]]);
});
test('input for Codex does not wait for the first turn: Codex names the turn of each input', async t => {
  const s = await setup(t, { attach: false }); launchInput(s); s.ledger.updateJob('job_one', { backend: 'codex-app-server' } as Partial<JobRow>); s.lane.attach(s.handle); await tick();
  assert.equal(await s.lane.handleMessage(s.message('the second task')), 'relayed'); assert.equal(s.sends.length, 1);
});
test('a first turn that begins only after the session came runs on: what waited goes out behind it, and new input steers it', async t => {
  const { s, d, sent } = await owedFirst(t), state = s.handle.state;
  const activity = s.handle.activity; s.handle.state = () => ({ kind: 'turn_running' }) as SessionState; s.handle.activity = async () => ({ ...await activity(), turnRunning: true });
  await seconds(s, 12); assert.deepEqual(sent(), []); const steer = s.message('steer'); assert.equal(await s.lane.handleMessage(steer), 'relayed'); assert.deepEqual(sent(), [['steer', [steer.delivery_id]]]);
  s.handle.state = state; await s.emit(finished('one', 'the result')); assert.deepEqual(sent(), [['steer', [steer.delivery_id]], ['start', [d.delivery_id]]]);
});
test('a session whose process exits before its first turn was given takes the input that waits', async t => {
  const { s, d, sent } = await owedFirst(t); await s.emit({ type: 'process_exited', at: 'now', code: 0, resumable: true }); assert.deepEqual(sent(), [['start', [d.delivery_id]]]);
});
test('a first turn that runs when the session comes can be steered at once', async t => {
  const s = await setup(t, { attach: false, kind: 'turn_running' }); launchInput(s); s.lane.attach(s.handle); await tick();
  assert.equal(await s.lane.handleMessage(s.message('steer')), 'relayed'); assert.deepEqual(s.sends.map(x => x.mode), ['steer']);
});
test('a settle waits for a session that was found but cannot be reached yet, when nobody has read its first turn', async t => {
  const s = await setup(t, { attach: false }); launchInput(s); s.ledger.updateJob('job_one', { sessionRef: s.handle.ref }); s.publish(finished('one', 'the result'));
  await s.lane.settle('requested', 'settled'); await seconds(s, 60); assert.deepEqual(s.statuses(), []);
  s.lane.attach(s.handle); await tick(); await seconds(s, 2); assert.deepEqual(results(s), ['the result']); assert.deepEqual(lastEnd(s), [['succeeded', 'settled']]);
});
