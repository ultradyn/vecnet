import test from 'node:test';
import assert from 'node:assert/strict';
import { setImmediate } from 'node:timers/promises';
import { createServer } from 'node:http';
import { HubError } from '../src/errors.ts';
import { createEventStream } from '../src/stream.ts';
import { fakeClock, memoryLog, event } from '../testing/fixtures.ts';
import { startFakeHub } from '../testing/fake-hub.ts';
import type { VecnetEvent } from '../src/wire.ts';
const encode = (s: string) => new TextEncoder().encode(s);
const frame = (cursor: string) => `id: ${cursor}\nevent: delivery\ndata: ${JSON.stringify(event('delivery',{},cursor))}\n\n`;
async function until(fn: () => boolean) { for (let n=0;n<300;n++) {if (fn()) return; await setImmediate();} assert.fail('condition did not become true'); }
// Real HTTP I/O has no event-loop-turn budget: wait on the condition with a
// bounded real-time deadline instead (protocol timers stay on the fake clock).
async function eventually(fn: () => boolean, ms = 10_000) {
  const end = Date.now() + ms;
  while (!fn()) { if (Date.now() > end) assert.fail('condition did not become true'); await new Promise(resolve => setTimeout(resolve, 5)); }
}
function harness(steps: Array<string | Response | Error>, initial: string | null = null, recovery: Pick<Parameters<typeof createEventStream>[0], 'onCursorPurged' | 'onState'> = {}) {
  const clock = fakeClock(), log = memoryLog(), abort = new AbortController();
  const requests: Array<{url: URL; headers: Headers; signal: AbortSignal}> = [], saved: string[] = [], waits: number[] = [];
  let stored = initial, open = 0;
  const sleep = clock.sleep.bind(clock);
  clock.sleep = (ms,signal) => {waits.push(ms);return sleep(ms,signal);};
  const fetcher: typeof fetch = async (input, init) => {
    assert.equal(init?.redirect,'error');
    const signal = init?.signal; assert.ok(signal);
    requests.push({url:new URL(String(input)),headers:new Headers(init?.headers),signal});
    const next = steps.shift();
    if (next instanceof Error) throw next;
    if (next instanceof Response) return next;
    let cleanup = () => {};
    const body = new ReadableStream<Uint8Array>({start(c) {
      open++;
      const stop = () => {open--; signal.removeEventListener('abort',stop);c.error(new Error('aborted'));};
      signal.addEventListener('abort',stop,{once:true});
      cleanup = () => {open--;signal.removeEventListener('abort',stop);};
      if (next !== undefined) {c.enqueue(encode(next));cleanup();c.close();}
    },cancel() {cleanup();}});
    return new Response(body,{headers:{'Content-Type':'text/event-stream'}});
  };
  const stream = createEventStream({...recovery,baseUrl:'http://hub.invalid',credential:'bearer',clock,log,fetch:fetcher,cursors:{async load(){return stored;},async save(c){saved.push(c);stored=c;}}});
  return {clock,log,abort,requests,saved,waits,stream,open:()=>open,async next(n: number) {await until(()=>requests.length>=n);},async retry(n: number) {await until(()=>waits.length>=n);clock.advance(60_000);await until(()=>requests.length>=n+1);}};
}

for (const deferredEOF of [false,true]) {
  test(`delivers events in order and resumes with Last-Event-ID after a drop (deferred EOF: ${deferredEOF})`, async t => {
    const clock = fakeClock(), hub = await startFakeHub({clock}); t.after(()=>hub.close()); hub.push('delivery',{one:1});hub.push('delivery',{two:2});
    const abort = new AbortController(), seen: string[] = [], saved: string[] = [];
    let releaseEOF!:()=>void;
    const eofGate = new Promise<void>(resolve=>{releaseEOF=resolve;});
    let reachedEOF!:()=>void, retryScheduled!:()=>void;
    const eofReached = new Promise<void>(resolve=>{reachedEOF=resolve;});
    const retryReady = new Promise<void>(resolve=>{retryScheduled=resolve;});
    const sleep = clock.sleep.bind(clock);
    clock.sleep = (ms,signal) => {const pending=sleep(ms,signal);retryScheduled();return pending;};
    const fetcher: typeof fetch = async (input,init) => {
      const response = await fetch(input,init);
      if (!deferredEOF || !response.body) return response;
      const reader = response.body.getReader();
      return new Response(new ReadableStream<Uint8Array>({
        async pull(controller) {
          const {done,value} = await reader.read();
          if (done) {reachedEOF();await eofGate;controller.close();} else controller.enqueue(value);
        },
        async cancel() {releaseEOF();try {await reader.cancel();} finally {reader.releaseLock();}},
      }),{status:response.status,headers:response.headers});
    };
    const stream = createEventStream({baseUrl:hub.url,credential:hub.bearer,clock,log:memoryLog(),fetch:fetcher,cursors:{async load(){return null;},async save(c){saved.push(c);}}});
    const running = stream.run(async e => {seen.push(e.cursor);},abort.signal);
    try {
      await eventually(()=>saved.length===2); hub.dropConnections();
      if (deferredEOF) await eofReached;
      releaseEOF();await retryReady;clock.advance(3000);
      await eventually(()=>hub.requests.length===2);
      assert.deepEqual(seen,['e1.1','e1.2']); assert.deepEqual(saved,['e1.1','e1.2']); assert.equal(hub.requests[1]?.headers['last-event-id'],'e1.2');
    } finally {releaseEOF();abort.abort();assert.deepEqual(await running,{reason:'aborted'});}
  });
}
test('first connect with no stored cursor sends neither header nor after', async () => {
  const h=harness([]), run=h.stream.run(async()=>{},h.abort.signal); await h.next(1);
  assert.equal(h.requests[0]?.headers.get('last-event-id'),null);assert.equal(h.requests[0]?.url.searchParams.has('after'),false);
  h.abort.abort();await run;
});
test('handler failure reconnects from the last good cursor and redelivers', async () => {
  const h=harness([frame('e1.1')+frame('e1.2'),frame('e1.2')],'e1.0'); const seen: string[]=[];
  let release!:()=>void; const gate=new Promise<void>(r=>{release=r;});
  const run=h.stream.run(async e=>{seen.push(e.cursor);if(seen.length===1)await gate;if(seen.length===2)throw new Error('private body');},h.abort.signal);
  await until(()=>seen.length===1);assert.deepEqual(h.saved,[]);release();await h.retry(1);await until(()=>h.saved.length===2);
  assert.equal(h.requests[0]?.headers.get('last-event-id'),'e1.0');assert.equal(h.requests[1]?.headers.get('last-event-id'),'e1.1');assert.deepEqual(seen,['e1.1','e1.2','e1.2']);assert.deepEqual(h.saved,['e1.1','e1.2']);assert.ok(!h.log.text().includes('private body'));
  h.abort.abort();await run;
});
test('handler HubError cursor_purged reconnects from the last good cursor and redelivers', async () => {
  const h=harness([frame('e1.1')+frame('e1.2'),frame('e1.2')],'e1.0'), seen: string[]=[];
  const run=h.stream.run(async e=>{seen.push(e.cursor);if(seen.length===2)throw new HubError(409,'cursor_purged');},h.abort.signal);
  void run.catch(()=>{});
  try {
    await h.retry(1);await until(()=>h.saved.length===2);
    assert.equal(h.requests[0]?.headers.get('last-event-id'),'e1.0');
    assert.equal(h.requests[1]?.headers.get('last-event-id'),'e1.1');
    assert.deepEqual(seen,['e1.1','e1.2','e1.2']);assert.deepEqual(h.saved,['e1.1','e1.2']);
  } finally {h.abort.abort();await run;}
});
test('priming frame does not move the resume cursor', async () => {
  const h=harness(['id: e1.99\ndata:\n\n'],'e1.1'), seen: VecnetEvent[]=[]; const run=h.stream.run(async e=>{seen.push(e);},h.abort.signal);
  await h.retry(1);assert.deepEqual(h.saved,[]);assert.deepEqual(seen,[]);assert.equal(h.requests[1]?.headers.get('last-event-id'),'e1.1');h.abort.abort();await run;
});
test('poison data frame is skipped and later frames still arrive', async () => {
  const h=harness(['id: e1.1\ndata: private-not-json\n\n'+frame('e1.2')]);const seen: string[]=[];
  const run=h.stream.run(async e=>{seen.push(e.cursor);},h.abort.signal);await until(()=>h.saved.length===2);
  assert.deepEqual(h.saved,['e1.1','e1.2']);assert.deepEqual(seen,['e1.2']);assert.ok(h.log.text().includes('e1.1'));assert.ok(!h.log.text().includes('private-not-json'));h.abort.abort();await run;
});
test('45 s of silence reconnects; a heartbeat comment prevents it', async t => {
  const h=harness([]), run=h.stream.run(async()=>{},h.abort.signal);await h.next(1);h.clock.advance(44_999);await setImmediate();assert.equal(h.requests.length,1);h.clock.advance(1);await h.retry(1);assert.equal(h.requests.length,2);h.abort.abort();await run;
  const clock=fakeClock(), hub=await startFakeHub({clock,heartbeatMs:15_000});t.after(()=>hub.close());const abort=new AbortController();t.after(()=>abort.abort());
  const running=createEventStream({baseUrl:hub.url,credential:hub.bearer,clock,log:memoryLog(),cursors:{async load(){return null;},async save(){assert.fail('priming must not save');}}}).run(async()=>assert.fail('no events'),abort.signal);
  await eventually(()=>hub.requests.length===1);await setImmediate();
  for(let n=0;n<5;n++){clock.advance(15_000);await setImmediate();await setImmediate();}
  assert.equal(hub.requests.length,1);abort.abort();await running;
});
test('honours the retry field and backs off with a 60 s cap', async () => {
  const h=harness(['retry: 10000\n\n',...Array.from({length:6},()=>new Error('network'))]);const run=h.stream.run(async()=>{},h.abort.signal);
  for(let n=1;n<=5;n++){await until(()=>h.waits.length>=n);const cap=Math.min(60_000,10_000*2**(n-1));assert.ok(h.waits[n-1]!>=cap/2 && h.waits[n-1]!<=cap);h.clock.advance(60_000);await h.next(n+1);}
  h.abort.abort();await run;
});
test('401 stops without retrying', async () => {
  for(const status of [401,403] as const){const h=harness([new Response(null,{status})]);assert.deepEqual(await h.stream.run(async()=>{},h.abort.signal),{reason:'auth',status});assert.equal(h.requests.length,1);assert.deepEqual(h.waits,[]);}
});
test('204 stops', async () => {const h=harness([new Response(null,{status:204})]);assert.deepEqual(await h.stream.run(async()=>{},h.abort.signal),{reason:'disabled'});assert.equal(h.requests.length,1);});
const refusal = (status: number, code: string, headers: Record<string,string> = {}) => new Response(JSON.stringify({error:{code,message:'server text',details:{new_url:'https://elsewhere.invalid'}}}),{status,headers:{'Content-Type':'application/json',...headers}});
test('410 stops with reason moved, without following the address in the answer', async () => {
  for(const body of [refusal(410,'hub_moved'),new Response(null,{status:410})]){
    const h=harness([body]);assert.deepEqual(await h.stream.run(async()=>{},h.abort.signal),{reason:'moved',status:410});
    assert.equal(h.requests.length,1);assert.deepEqual(h.waits,[]);assert.ok(!h.log.text().includes('elsewhere'));
  }
});
test('other refusals are logged once for each outage, with status and code and no server text', async () => {
  const h=harness([refusal(404,'not_found'),refusal(503,'unavailable'),frame('e1.1'),refusal(400,'invalid_cursor'),refusal(400,'invalid_cursor')]);
  const run=h.stream.run(async()=>{},h.abort.signal);
  for(let n=1;n<=5;n++)await h.retry(n);
  assert.deepEqual(h.log.entries,[{level:'warn',msg:'Event stream refused',meta:{status:404,code:'not_found'}},{level:'warn',msg:'Event stream refused',meta:{status:400,code:'invalid_cursor'}}]);
  h.abort.abort();await run;
});
test('a 409 that names no cursor is logged once, whatever its body', async () => {
  const h=harness([refusal(409,'conflict'),new Response('<html>',{status:409}),refusal(409,'conflict')]);const run=h.stream.run(async()=>{},h.abort.signal);
  for(let n=1;n<=3;n++)await h.retry(n);
  assert.deepEqual(h.log.entries,[{level:'warn',msg:'Event stream refused',meta:{status:409,code:'conflict'}}]);
  h.abort.abort();await run;
});
test('a refusal whose code is missing or is not a code is logged by its status only', async () => {
  for(const [body,type] of [['<html>secret page</html>','text/html'],[JSON.stringify({error:{code:'Secret text https://elsewhere.invalid'}}),'application/json'],[JSON.stringify({error:{code:7}}),'application/json'],['null','application/json']] as const){
    const h=harness([new Response(body,{status:502,headers:{'Content-Type':type}})]);const run=h.stream.run(async()=>{},h.abort.signal);
    await until(()=>h.waits.length===1);
    assert.deepEqual(h.log.entries,[{level:'warn',msg:'Event stream refused',meta:{status:502,code:'unknown'}}]);
    h.abort.abort();await run;
  }
});
const purged = () => new Response(JSON.stringify({error:{code:'cursor_purged',details:{oldest_cursor:'e2.0'}}}),{status:409});
test('409 waits for explicit thread-history reconciliation before oldest_cursor resume', async () => {
  let release!:()=>void, reconciling=false;
  const gate=new Promise<void>(resolve=>{release=resolve;});
  const h=harness([purged()],'e1.9',{async onCursorPurged({oldestCursor,signal}){assert.equal(oldestCursor,'e2.0');assert.equal(signal,h.abort.signal);reconciling=true;await gate;}});
  const run=h.stream.run(async()=>{},h.abort.signal);
  try {
    await h.next(1);await setImmediate();assert.equal(reconciling,true);assert.equal(h.requests.length,1);
    h.clock.advance(100_000);await setImmediate();assert.equal(h.requests.length,1);assert.deepEqual(h.saved,[]);
    release();await h.next(2);
    assert.equal(h.requests[1]?.url.searchParams.get('after'),'e2.0');assert.equal(h.requests[1]?.headers.get('last-event-id'),null);assert.ok(h.log.text().includes('cursor_purged'));
  } finally {release();h.abort.abort();await run;}
});
test('409 without a successful reconciliation path rejects safely without resuming', async () => {
  for (const recovery of [{},{onCursorPurged:async()=>{throw new Error('private recovery details');}}]) {
    const h=harness([purged()],'e1.9',recovery);
    const run=h.stream.run(async()=>{},h.abort.signal);
    const checked=assert.rejects(run,e=>e instanceof HubError && e.status===409 && e.code==='cursor_purged' && !e.stack?.includes('private recovery details'));
    try {await h.next(1);await setImmediate();assert.equal(h.requests.length,1);await checked;assert.deepEqual(h.saved,[]);assert.deepEqual(h.waits,[]);}
    finally {h.abort.abort();await checked;}
  }
});
test('abort during reconciliation stops without another fetch or cursor save', async () => {
  let reconciling=false;
  const h=harness([purged()],'e1.9',{async onCursorPurged(){reconciling=true;await new Promise<void>(()=>{});}});
  const run=h.stream.run(async()=>{},h.abort.signal);
  try {await h.next(1);await setImmediate();assert.equal(reconciling,true);}
  finally {h.abort.abort();assert.deepEqual(await run,{reason:'aborted'});}
  assert.equal(h.requests.length,1);assert.deepEqual(h.saved,[]);
});
test('three frameless connects fall back to long-poll and return to SSE', async () => {
  const h=harness(['','','',new Response(JSON.stringify({events:[event('delivery',{},'e1.2')],next_cursor:'e1.2'}),{headers:{'Content-Type':'application/json'}})],'e1.1');const seen:string[]=[];
  const run=h.stream.run(async e=>{seen.push(e.cursor);h.clock.advance(300_000);},h.abort.signal);
  await h.retry(1);await h.retry(2);await h.retry(3);await h.next(5);
  assert.equal(h.requests[3]?.headers.get('accept'),'application/json');assert.equal(h.requests[3]?.headers.get('last-event-id'),null);assert.equal(h.requests[3]?.url.searchParams.get('after'),'e1.1');assert.equal(h.requests[3]?.url.searchParams.get('wait'),'25');
  assert.equal(h.requests[4]?.headers.get('accept'),'text/event-stream');assert.equal(h.requests[4]?.headers.get('last-event-id'),'e1.2');assert.deepEqual(seen,['e1.2']);h.abort.abort();await run;
});
test('idle is said at a heartbeat, behind the handler of every event before it', async () => {
  const frame=(n:number)=>`id: e1.${n}\nevent: delivery\ndata: ${JSON.stringify(event('delivery',{},`e1.${n}`))}\n\n`,seen:string[]=[];let release!:()=>void;const gate=new Promise<void>(resolve=>{release=resolve;});
  const h=harness([`retry: 3000\n\nid: e1.1\ndata:\n\n${frame(2)}${frame(3)}: hb\n\n`],'e1.1');
  const run=h.stream.run(async e=>{seen.push(e.cursor);if(e.cursor==='e1.3')await gate;},h.abort.signal,()=>{seen.push('idle');});
  await until(()=>seen.length===2);await setImmediate();assert.deepEqual(seen,['e1.2','e1.3']);release();await until(()=>seen.length===3);assert.deepEqual(seen,['e1.2','e1.3','idle']);h.abort.abort();await run;
});
/** A poll answer with the events e1.<from> and so on. */
const page = (from: number, count: number) => new Response(JSON.stringify({events:Array.from({length:count},(_,n)=>event('delivery',{},`e1.${from+n}`)),next_cursor:`e1.${from+count-1}`}),{headers:{'Content-Type':'application/json'}});
test('idle is said at a poll whose page is not full, behind the handler of its last event', async () => {
  const seen:string[]=[];let handled=0;
  const h=harness(['','','',page(2,500),page(502,499),page(1001,0),page(1001,1),hinted(5000,'e1.1001')],'e1.1');
  const run=h.stream.run(async e=>{await setImmediate();handled++;seen.push(e.cursor);},h.abort.signal,()=>{seen.push(`idle behind ${handled}`);});
  for(let n=1;n<4;n++)await h.retry(n);await eventually(()=>h.waits.length===4);assert.equal(h.requests.length,8);
  assert.deepEqual(h.requests.slice(3).map(r=>r.headers.get('accept')),Array(5).fill('application/json'));
  assert.deepEqual(seen.filter(s=>s.startsWith('idle')),['idle behind 999','idle behind 999','idle behind 1000','idle behind 1000']);h.abort.abort();await run;
});
const asked = (r: {url: URL; headers: Headers}) => [r.headers.get('accept'),r.url.searchParams.get('wait'),r.url.searchParams.get('after') ?? r.headers.get('last-event-id')];
const POLL = 'application/json', STREAM = 'text/event-stream', answer = (status: number, body = '{}') => new Response(status === 204 ? null : body,{status,headers:{'Content-Type':'application/json'}});
test('a caller that waits for idle has the hub read by plain polls first, and the stream goes on behind the last event of them', async () => {
  const seen:string[]=[],h=harness([page(2,500),page(502,3),`${frame('e1.505')}: hb\n\n`],'e1.1');
  const run=h.stream.run(async e=>{await setImmediate();seen.push(e.cursor);},h.abort.signal,()=>{seen.push(`idle, ${h.requests.length} requests`);});
  await eventually(()=>h.waits.length===1);assert.deepEqual(h.requests.map(asked),[[POLL,'0','e1.1'],[POLL,'0','e1.501'],[STREAM,null,'e1.504']]);
  assert.deepEqual(seen,[...Array.from({length:503},(_,n)=>`e1.${n+2}`),'idle, 2 requests','e1.505','idle, 3 requests']);assert.equal(h.saved.at(-1),'e1.505');h.abort.abort();await run;
});
for (const [what,initial,waits] of [['does not wait for idle','e1.1',false],['has no saved cursor',null,true]] as const) test(`a caller that ${what} gets the stream at once`, async () => {
  const h=harness([],initial),run=h.stream.run(async()=>{},h.abort.signal,waits ? ()=>{} : undefined);await h.next(1);assert.deepEqual(asked(h.requests[0]!),[STREAM,null,initial]);h.abort.abort();await run;
});
test('a first poll whose connection is refused twice is asked again each time, behind the pauses of today', async () => {
  let idle=0;const h=harness([new Error('refused'),new Error('refused'),page(2,1)],'e1.1'),run=h.stream.run(async()=>{},h.abort.signal,()=>{idle++;});
  await until(()=>h.waits.length===1);assert.equal(h.requests.length,1);await h.retry(1);await until(()=>h.waits.length===2);assert.equal(idle,0);await h.retry(2);await h.next(4);
  assert.deepEqual(h.requests.map(asked),[[POLL,'0','e1.1'],[POLL,'0','e1.1'],[POLL,'0','e1.1'],[STREAM,null,'e1.2']]);between(h.waits[0],1500,3000);between(h.waits[1],3000,6000);
  assert.deepEqual([idle,h.waits.length,h.log.entries.map(e=>e.msg)],[1,2,['Event stream interrupted','Event stream interrupted']]);h.abort.abort();await run;
});
for (const [what,step] of [['is refused',()=>answer(422)],['is answered with something else',()=>answer(200,'"x"')]] as const)
  test(`a first poll that ${what} costs one pause, then comes the stream, and the poll again when that ends before its heartbeat`, async () => {
    let idle=0;const h=harness([step(),frame('e1.2'),page(3,0)],'e1.1'),run=h.stream.run(async()=>{},h.abort.signal,()=>{idle++;});
    await until(()=>h.waits.length===1);assert.equal(h.requests.length,1);between(h.waits[0],1500,3000);await h.retry(1);await h.retry(2);await until(()=>idle===1);await h.next(4);
    assert.deepEqual(h.requests.map(asked),[[POLL,'0','e1.1'],[STREAM,null,'e1.1'],[POLL,'0','e1.2'],[STREAM,null,'e1.2']]);assert.equal(idle,1);h.abort.abort();await run;
  });
/** Lets every pause pass until so many requests were made, and checks that none came without a pause before it. */
async function round(h: ReturnType<typeof harness>, requests: number) { for(let n=1;n<requests;n++){await until(()=>h.waits.length===n);await setImmediate();assert.equal(h.requests.length,n,'a request without a pause');await h.retry(n);} }
test('a hub that is away for more than three first polls and a stream is still read by a poll, each event once and before idle', async () => {
  const seen:string[]=[],away=()=>new Error('refused'),h=harness([away(),away(),away(),away(),away(),away(),page(2,3)],'e1.1');
  const run=h.stream.run(async e=>{await setImmediate();seen.push(e.cursor);},h.abort.signal,()=>{seen.push('idle');});await round(h,7);await h.next(8);
  assert.deepEqual(h.requests.map(asked),[...Array(3).fill([POLL,'0','e1.1']),[STREAM,null,'e1.1'],...Array(3).fill([POLL,'0','e1.1']),[STREAM,null,'e1.4']]);assert.deepEqual(seen,['e1.2','e1.3','e1.4','idle']);h.abort.abort();await run;
});
test('polls that always get a 5xx while streams pass: the stream is there behind the third poll, and its heartbeat says idle', async () => {
  const seen:string[]=[],h=harness([answer(502,'<html>'),answer(503),answer(504),`${frame('e1.2')}: hb\n\n`],'e1.1'),run=h.stream.run(async e=>{seen.push(e.cursor);},h.abort.signal,()=>{seen.push('idle');});
  await round(h,4);await until(()=>seen.length===2);assert.deepEqual(seen,['e1.2','idle']);await h.retry(4);assert.deepEqual(h.requests.map(asked),[...Array(3).fill([POLL,'0','e1.1']),[STREAM,null,'e1.1'],[STREAM,null,'e1.2']]);h.abort.abort();await run;
});
test('polls that always get a 5xx while streams end before their heartbeat: the asking goes on, never without a pause', async () => {
  const seen:string[]=[],bad=()=>answer(502,'<html>'),h=harness([bad(),bad(),bad(),frame('e1.2'),bad(),bad(),bad(),frame('e1.3'),bad(),bad(),bad(),''],'e1.1');
  const run=h.stream.run(async e=>{seen.push(e.cursor);},h.abort.signal,()=>{seen.push('idle');});await round(h,12);await until(()=>h.waits.length===12);
  const polls=(cursor:string)=>Array(3).fill([POLL,'0',cursor]);assert.deepEqual(h.requests.map(asked),[...polls('e1.1'),[STREAM,null,'e1.1'],...polls('e1.2'),[STREAM,null,'e1.2'],...polls('e1.3'),[STREAM,null,'e1.3']]);
  assert.deepEqual(seen,['e1.2','e1.3']);for(const ms of h.waits)assert.ok(ms>=1500&&ms<=60_000,`a pause of ${ms} ms`);h.abort.abort();await run;
});
test('a first poll asks past any cache, because an old page would say that nothing more waits', async () => {
  const h=harness([page(2,500),page(502,0)],'e1.1'),run=h.stream.run(async()=>{},h.abort.signal,()=>{});await h.next(3);
  assert.deepEqual(h.requests.map(r=>[r.headers.get('accept'),r.headers.get('cache-control')]),[[POLL,'no-cache'],[POLL,'no-cache'],[STREAM,null]]);h.abort.abort();await run;
});
test('no first poll is asked any more once a heartbeat has said idle', async () => {
  let idle=0;const h=harness([answer(422),`${frame('e1.2')}: hb\n\n`],'e1.1'),run=h.stream.run(async()=>{},h.abort.signal,()=>{idle++;});await h.retry(1);await until(()=>idle===1);await h.retry(2);
  assert.deepEqual(h.requests.map(asked),[[POLL,'0','e1.1'],[STREAM,null,'e1.1'],[STREAM,null,'e1.2']]);h.abort.abort();await run;
});
test('a server that takes the first poll and never answers it, but streams well, is read by the stream', async () => {
  const h=harness([]),{clock}=h,abort=new AbortController(),seen:string[]=[],requests:Array<{url:URL;headers:Headers}>=[];
  const stream=createEventStream({baseUrl:'http://hub.invalid',credential:'bearer',clock,log:h.log,cursors:{async load(){return 'e1.1';},async save(){}},fetch:(input,init)=>{
    requests.push({url:new URL(String(input)),headers:new Headers(init?.headers)});if(requests.length===1)return new Promise<Response>(()=>{});
    return Promise.resolve(new Response(new ReadableStream<Uint8Array>({start(c){c.enqueue(encode(`${frame('e1.2')}: hb\n\n`));}}),{headers:{'Content-Type':'text/event-stream'}}));}});
  const run=stream.run(async e=>{seen.push(e.cursor);},abort.signal,()=>{seen.push('idle');});await until(()=>requests.length===1);await setImmediate();clock.advance(44_999);await setImmediate();assert.equal(h.waits.length,0);
  clock.advance(1);await until(()=>h.waits.length===1);clock.advance(3000);await until(()=>seen.length===2);assert.deepEqual(requests.map(asked),[[POLL,'0','e1.1'],[STREAM,null,'e1.1']]);assert.deepEqual(seen,['e1.2','idle']);abort.abort();await run;
});
for (const [status,result] of [[401,{reason:'auth',status:401}],[403,{reason:'auth',status:403}],[410,{reason:'moved',status:410}],[204,{reason:'disabled'}]] as const) {
  test(`${status} to the first poll does not end the run while streams pass: the heartbeat says idle`, async () => {
    const seen:string[]=[],states:string[]=[],h=harness([answer(status),`${frame('e1.2')}: hb\n\n`],'e1.1',{onState:s=>{states.push(s);}}),run=h.stream.run(async e=>{seen.push(e.cursor);},h.abort.signal,()=>{seen.push('idle');});
    await until(()=>h.waits.length===1);assert.equal(h.requests.length,1);between(h.waits[0],1500,3000);assert.deepEqual(states,['recovering']);await h.retry(1);await until(()=>seen.length===2);
    assert.deepEqual([seen,h.requests.slice(0,2).map(asked),states.slice(0,2)],[['e1.2','idle'],[[POLL,'0','e1.1'],[STREAM,null,'e1.1']],['recovering','connected']]);h.abort.abort();await run;
  });
  test(`${status} to the first poll and to the stream ends the run behind these two requests`, async () => {
    let idle=0;const h=harness([answer(status),answer(status)],'e1.1'),run=h.stream.run(async()=>{},h.abort.signal,()=>{idle++;});await h.retry(1);assert.deepEqual(await run,result);
    assert.deepEqual([h.requests.map(asked),idle,h.waits.length],[[[POLL,'0','e1.1'],[STREAM,null,'e1.1']],0,1]);
  });
  test(`${status} to a poll of the old fallback ends the run at once`, async () => {
    const h=harness(['','','',answer(status)],'e1.1'),run=h.stream.run(async()=>{},h.abort.signal);for(let n=1;n<4;n++)await h.retry(n);assert.deepEqual(await run,result);assert.deepEqual([h.requests.length,asked(h.requests[3]!)],[4,[POLL,'25','e1.1']]);
  });
}
test('409 as the answer to the first poll waits for the reconciliation, and the poll is asked again from there', async () => {
  let idle=0;const oldest:string[]=[],h=harness([answer(409,JSON.stringify({error:{code:'cursor_purged',details:{oldest_cursor:'e1.40'}}})),page(41,1)],'e1.1',{async onCursorPurged(a){oldest.push(a.oldestCursor);}});
  const run=h.stream.run(async()=>{},h.abort.signal,()=>{idle++;});await h.next(3);assert.deepEqual(h.requests.map(asked),[[POLL,'0','e1.1'],[POLL,'0','e1.40'],[STREAM,null,'e1.41']]);assert.deepEqual([oldest,idle,h.waits.length],[['e1.40'],1,0]);h.abort.abort();await run;
});
test('idle is not said at a poll whose page is broken off by a stop', async () => {
  const seen:string[]=[],h=harness(['','','',page(2,3)],'e1.1');
  const run=h.stream.run(async e=>{seen.push(e.cursor);h.abort.abort();},h.abort.signal,()=>{seen.push('idle');});
  for(let n=1;n<4;n++)await h.retry(n);assert.deepEqual(await run,{reason:'aborted'});assert.deepEqual(seen,['e1.2']);
});
const hinted = (ms: unknown, cursor = 'e1.1') => new Response(JSON.stringify({events:[],next_cursor:cursor,hub_restarting:{retry_after_ms:ms}}),{headers:{'Content-Type':'application/json'}});
const between = (value: number | undefined, low: number, high: number) => assert.ok(value !== undefined && value >= low && value <= high,`${value} is not within ${low} to ${high}`);
test('a poll answer with hub_restarting waits about its hint, and the refused reconnect is not a failure', async () => {
  const states: string[]=[];
  const h=harness(['','','',hinted(5000,'e1.2'),new Error('refused'),new Error('refused'),new Error('refused')],'e1.1',{onState:s=>{states.push(s);}});
  const run=h.stream.run(async()=>{},h.abort.signal);
  await h.retry(1);await h.retry(2);await h.retry(3);await until(()=>h.waits.length===4);
  between(h.waits[3],4000,6000);assert.equal(h.requests.length,4,'no poll before the wait');assert.deepEqual(h.saved,['e1.2']);
  const warned=h.log.entries.length,before=states.length;
  h.clock.advance(6000);await until(()=>h.waits.length===5);h.clock.advance(6000);await until(()=>h.waits.length===6);
  between(h.waits[4],1500,3000);between(h.waits[5],1500,3000);
  assert.equal(h.log.entries.length,warned,'quiet while the hub restarts');assert.deepEqual(states.slice(before),[]);
  // Past the hint and its minute of grace, an unreachable hub is an outage again.
  h.clock.advance(66_000);await until(()=>h.waits.length===7);
  assert.equal(h.log.entries.length,warned+1);assert.deepEqual(states.slice(before),['recovering']);between(h.waits[6],1500,3000);
  h.abort.abort();await run;
});
test('a restart hint is clamped, has a floor, and is ignored when it is no number', async () => {
  for(const [ms,low,high] of [[0,200,300],[-5,200,300],[10_000_000,48_000,72_000]] as const){
    const h=harness(['','','',hinted(ms)],'e1.1');const run=h.stream.run(async()=>{},h.abort.signal);
    await h.retry(1);await h.retry(2);await h.retry(3);await until(()=>h.waits.length===4);between(h.waits[3],low,high);
    h.abort.abort();assert.deepEqual(await run,{reason:'aborted'});
  }
  for(const ms of ['5000',null,undefined]){
    const h=harness(['','','',hinted(ms)],'e1.1');const run=h.stream.run(async()=>{},h.abort.signal);
    await h.retry(1);await h.retry(2);await h.retry(3);await h.next(5);assert.equal(h.waits.length,3);
    h.abort.abort();await run;
  }
});
test('an SSE hub_restarting frame is a transport control: no invalid event, no cursor, its hint sets the wait', async () => {
  const h=harness([frame('e1.1')+'event: hub_restarting\nretry: 5000\ndata: {"retry_after_ms":5000}\n\n',new Response('<html>',{status:502}),new Error('refused'),new Error('refused'),frame('e1.2')]);const seen:string[]=[];
  const run=h.stream.run(async e=>{seen.push(e.cursor);},h.abort.signal);
  await until(()=>h.waits.length===1);between(h.waits[0],4000,6000);assert.deepEqual(h.log.entries,[]);assert.deepEqual(h.saved,['e1.1']);
  for(let n=2;n<=4;n++){h.clock.advance(6000);await until(()=>h.waits.length===n);between(h.waits[n-1],1500,3000);}
  assert.deepEqual(h.log.entries,[]);
  h.clock.advance(6000);await until(()=>seen.length===2);
  // Three refusals would switch to polling at any other time.
  assert.equal(h.requests[4]?.headers.get('accept'),'text/event-stream');assert.equal(h.requests[4]?.headers.get('last-event-id'),'e1.1');
  h.abort.abort();await run;
});
test("abort resolves { reason: 'aborted' } and leaves no open socket", async t => {
  const h=harness([]),run=h.stream.run(async()=>{},h.abort.signal);await h.next(1);assert.equal(h.open(),1);h.abort.abort();assert.deepEqual(await run,{reason:'aborted'});assert.equal(h.open(),0);assert.equal(h.requests[0]?.signal.aborted,true);
  let connected=false, closed=false;
  const server=createServer((_req,res)=>{
    connected=true;
    res.on('close',()=>{closed=true;});
    res.writeHead(200,{'Content-Type':'text/event-stream'});
    res.write(': hb\n\n');
  });
  await new Promise<void>(resolve=>server.listen(0,'127.0.0.1',resolve));
  t.after(()=>{server.closeAllConnections();return new Promise<void>((resolve,reject)=>server.close(err=>err?reject(err):resolve()));});
  const address=server.address();assert.ok(address && typeof address!=='string');
  const abort=new AbortController();t.after(()=>abort.abort());
  const running=createEventStream({baseUrl:`http://127.0.0.1:${address.port}`,credential:'fake',clock:fakeClock(),log:memoryLog(),cursors:{async load(){return null;},async save(){}}}).run(async()=>{},abort.signal);
  await eventually(()=>connected);abort.abort();assert.deepEqual(await running,{reason:'aborted'});await eventually(()=>closed);assert.equal(closed,true);
});
test('a slow handler stays serial and persists before a reconnect', async () => {
  const h=harness([frame('e1.1')+frame('e1.2'),frame('e1.2')]);let release!:()=>void;
  const gate=new Promise<void>(r=>{release=r;});const seen:string[]=[];
  const run=h.stream.run(async e=>{seen.push(e.cursor);if(e.cursor==='e1.1')await gate;},h.abort.signal);
  await until(()=>seen.length===1);h.clock.advance(100_000);await setImmediate();
  assert.deepEqual(seen,['e1.1']);assert.deepEqual(h.saved,[]);assert.equal(h.requests.length,1);assert.equal(h.requests[0]?.signal.aborted,true);
  release();await h.retry(1);await until(()=>h.saved.length===2);assert.equal(h.requests[1]?.headers.get('last-event-id'),'e1.1');assert.deepEqual(seen,['e1.1','e1.2']);assert.deepEqual(h.saved,['e1.1','e1.2']);h.abort.abort();await run;
});
test('a repeated cursor_purged refusal backs off rather than spinning', async () => {
  const refusal=()=>new Response(JSON.stringify({error:{code:'cursor_purged',details:{oldest_cursor:'e2.0'}}}),{status:409});
  const h=harness([refusal(),refusal()],'e1.9',{async onCursorPurged(){}});const run=h.stream.run(async()=>{},h.abort.signal);
  await until(()=>h.waits.length===1);assert.equal(h.requests.length,2);assert.ok(h.waits[0]!>=1500);h.abort.abort();await run;
});
test('aborting a poll batch never saves a cursor beyond the last handled event', async () => {
  const h=harness(['','','',new Response(JSON.stringify({events:[event('delivery',{},'e1.1'),event('delivery',{},'e1.2')],next_cursor:'e1.2'}),{headers:{'Content-Type':'application/json'}})]);
  const seen:string[]=[];
  const run=h.stream.run(async e=>{seen.push(e.cursor);h.abort.abort();},h.abort.signal);
  await h.retry(1);await h.retry(2);await h.retry(3);await run;
  assert.deepEqual(seen,['e1.1']);assert.deepEqual(h.saved,['e1.1']);
});
