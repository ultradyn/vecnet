import test from 'node:test';
import type { TestContext } from 'node:test';
import assert from 'node:assert/strict';
import { getEventListeners } from 'node:events';
import { createServer } from 'node:http';
import type { AddressInfo, Socket } from 'node:net';
import { setFlagsFromString } from 'node:v8';
import { runInNewContext } from 'node:vm';
import { checkRoute, createRouteChecks } from '../src/route-check.ts';
test('checkRoute: loopback ok with models; non-loopback refused without a request; key never in detail',async()=>{
  let calls=0, reads=0;
  const deps={readFile:async(_path:string)=>{reads++;return 'super-private-key\n';},fetch:async(url:string|URL|Request,init?:RequestInit)=>{calls++; assert.equal(new Headers(init?.headers).get('authorization'),'Bearer super-private-key');assert.equal(init?.redirect,'error'); assert.ok(String(url).endsWith('/v1/models'));return new Response(JSON.stringify({data:[{id:'sol'},{id:'terra'}]}));}};
  for(const host of ['127.0.0.1','127.5.6.7','[::1]','localhost']) assert.deepEqual(await checkRoute({base_url:`http://${host}:1234/v1/`,key_file:'/fake'},deps),{ok:true,models:['sol','terra']});
  for(const host of ['example.com','127.0.0.1.example.com','[::ffff:192.0.2.1]','192.168.1.2']) assert.deepEqual(await checkRoute({base_url:`http://${host}/v1`,key_file:'/fake'},deps),{ok:false,models:[],detail:'not_loopback'});
  assert.equal(calls,4);assert.equal(reads,4);
  const fail=await checkRoute({base_url:'http://localhost/v1',key_file:'/fake'},{...deps,fetch:async()=>{throw new Error('super-private-key');}});assert.equal(fail.ok,false);assert.ok(!JSON.stringify(fail).includes('super-private-key'));
  const redirect=await checkRoute({base_url:'http://localhost/v1'}, {readFile:deps.readFile,fetch:async()=>new Response(null,{status:302,headers:{location:'https://evil.test'}})});assert.equal(redirect.ok,false);
  for(const data of [{data:[]},{data:[{}]},{models:['sol']}]) assert.equal((await checkRoute({base_url:'http://localhost/v1'},{readFile:deps.readFile,fetch:async()=>new Response(JSON.stringify(data))})).ok,false);
});

const route={base_url:'http://127.0.0.1:9/v1'}, unavailable={ok:false,models:[],detail:'route_unavailable'};
const readFile=async()=>'key';
// Neither looks at the signal: an abort does not end a stalled reply in every case.
const silent:Record<string,typeof fetch>={
  'no answer':()=>new Promise<Response>(()=>{}),
  'a reply that stalls after its headers':async()=>new Response(new ReadableStream({})),
};
const turn=()=>new Promise(resolve=>setImmediate(resolve));
/** Lets ms pass on the mocked timers, with the event loop free all the time. */
const pass=(t:TestContext,ms:number)=>{ for(let n=0;n<ms;n++) t.mock.timers.tick(1); };
for(const [name,fetch] of Object.entries(silent)) test(`checkRoute gives up after 5 s: ${name}`,async t=>{
  t.mock.timers.enable({apis:['setTimeout']});
  let signal:AbortSignal|null|undefined, result:unknown;
  const check=checkRoute(route,{readFile,fetch:(url,init)=>{signal=init?.signal;return fetch(url,init);}}).then(x=>{result=x;});
  await turn(); pass(t,4999); await turn();
  assert.equal(result,undefined); assert.equal(signal?.aborted,false);
  pass(t,1); await check;
  assert.deepEqual(result,unavailable); assert.equal(signal?.aborted,true,'the request is ended too');
});
test('checkRoute gives the request its 5 s after the key file has been read, and the reading 5 s of its own',async t=>{
  t.mock.timers.enable({apis:['setTimeout']});
  let read!:(key:string)=>void, asked=0, result:unknown;
  const deps={readFile:()=>new Promise<string>(resolve=>{read=resolve;}),fetch:()=>{asked++;return silent['no answer']('');}};
  const check=()=>{ result=undefined; return checkRoute({...route,key_file:'/key'},deps).then(x=>{result=x;}); };
  let done=check(); pass(t,4999); read('key'); await turn(); assert.equal(asked,1);
  pass(t,4999); await turn(); assert.equal(result,undefined); pass(t,1); await done; assert.deepEqual(result,unavailable);
  done=check(); pass(t,4999); await turn(); assert.equal(result,undefined); pass(t,1); await done;
  assert.deepEqual(result,unavailable); assert.equal(asked,1,'a key file that hangs ends the check without a request');
  read('late'); await turn(); assert.equal(asked,1,'nor does it send one when it is read after all');
});
for(const [count,ms] of [[4,1300],[8,4000]]) test(`${count} healthy routes pass although each reading of a key file blocks the launcher for ${ms} ms, as it does on Windows`,async t=>{
  t.mock.timers.enable({apis:['setTimeout']});
  // The clock moves on in one step while nothing else runs. An answer needs some turns of the loop.
  const check=createRouteChecks({now:()=>0,readFile:async()=>{t.mock.timers.tick(ms);return 'key';},
    fetch:async()=>{for(let n=0;n<3;n++) await turn();return new Response('{"data":[{"id":"sol"}]}');}});
  const all=await Promise.all(Array.from({length:count},(_,i)=>check({base_url:`http://127.0.0.1:${1001+i}/v1`,key_file:`/key-${i}`})));
  assert.deepEqual(all.map(x=>x.detail??'ok'),Array(count).fill('ok'));
});
test('checkRoute gives up on a real server that never answers, and on one that stalls after the headers',async t=>{
  for(const headers of [false,true]) {
    const server=createServer((_req,res)=>{ if(headers) { res.writeHead(200,{'content-type':'application/json'}); res.write('{"data":['); } });
    await new Promise<void>(resolve=>server.listen(0,'127.0.0.1',resolve));
    t.after(()=>{ server.closeAllConnections(); server.close(); });
    assert.deepEqual(await checkRoute({base_url:`http://127.0.0.1:${(server.address() as AddressInfo).port}/v1`},{readFile,timeoutMs:300}),unavailable);
  }
});
test('the connection of a check is closed when the check is over: after its limit in the body, also when memory was collected, after an error and after an answer',async t=>{
  setFlagsFromString('--expose-gc'); const gc=runInNewContext('gc') as ()=>void;
  // Only those that a request came on: fetch opens an idle one for each that it ends, and closes that after 4 s.
  const open=new Set<Socket>(); let used=0;
  const server=createServer((req,res)=>{
    if(!open.has(req.socket)) { used++; open.add(req.socket); req.socket.on('close',()=>open.delete(req.socket)); }
    if(req.url!.startsWith('/good')) { res.end('{"data":[{"id":"sol"}]}'); return; }
    res.writeHead(req.url!.startsWith('/bad')?503:200,{'content-type':'application/json'}); res.write('{"data":[');
  });
  server.keepAliveTimeout=60_000; // It tells fetch, which would keep a connection for nearly as long.
  await new Promise<void>(resolve=>server.listen(0,'127.0.0.1',resolve));
  t.after(()=>{ server.closeAllConnections(); server.close(); });
  for(const [path,ok] of [['stall',false],['bad',false],['good',true]] as const) {
    used=0;
    // The replies of the others are kept: one that is collected closes its connection by that.
    const collect=path==='stall'?setInterval(gc,20):undefined, kept:Response[]=[];
    const keep:typeof fetch=async(input,init)=>{ const reply=await fetch(input,init); if(path!=='stall') kept.push(reply); return reply; };
    const url=`http://127.0.0.1:${(server.address() as AddressInfo).port}/${path}`;
    const all=await Promise.all(Array.from({length:4},()=>checkRoute({base_url:url},{readFile,fetch:keep,timeoutMs:path==='stall'?300:10_000})));
    assert.deepEqual(all.map(x=>x.ok),Array(4).fill(ok)); assert.equal(used,4,'each check has a connection of its own');
    for(const end=Date.now()+10_000;open.size&&Date.now()<end;) await new Promise(resolve=>setTimeout(resolve,10));
    clearInterval(collect); assert.equal(open.size,0,path); assert.equal(kept.length,path==='stall'?0:4);
  }
});
test('checkRoute ends at once when its caller aborts, and leaves no listener on that signal',async()=>{
  for(const fetch of Object.values(silent)) {
    const caller=new AbortController(), check=checkRoute(route,{readFile,fetch},caller.signal);
    assert.equal(getEventListeners(caller.signal,'abort').length,1);
    await new Promise(resolve=>setImmediate(resolve)); caller.abort();
    assert.deepEqual(await check,{ok:false,models:[],detail:'aborted'});
    assert.equal(getEventListeners(caller.signal,'abort').length,0);
  }
  const caller=new AbortController();
  assert.equal((await checkRoute(route,{readFile,fetch:async()=>new Response('{"data":[{"id":"sol"}]}')},caller.signal)).ok,true);
  assert.equal(getEventListeners(caller.signal,'abort').length,0);
  caller.abort(); let asked=false;
  assert.equal((await checkRoute(route,{readFile,fetch:async()=>{asked=true;return new Response();}},caller.signal)).detail,'aborted');
  assert.equal(asked,false);
});
test('createRouteChecks asks at most four routes at once, and each of them once for all who wait',async()=>{
  const asked:string[]=[], answer:Array<()=>void>=[];
  const check=createRouteChecks({readFile,now:()=>0,fetch:url=>{asked.push(new URL(String(url)).port);return new Promise(resolve=>answer.push(()=>resolve(new Response('{"data":[{"id":"sol"}]}'))));}});
  const at=(port:number)=>({base_url:`http://127.0.0.1:${port}/v1`});
  const all=[1001,1002,1003,1004,1005,1006,1001].map(port=>check(at(port)));
  await turn(); assert.deepEqual(asked,['1001','1002','1003','1004']);
  answer[2](); await all[2]; await turn(); assert.deepEqual(asked.slice(4),['1005']);
  for(const go of answer) go();
  while(asked.length<6) await turn();
  answer[5](); assert.ok((await Promise.all(all)).every(x=>x.ok)); assert.equal(asked.length,6);
});
test('createRouteChecks shares a result for 5 s after it came, never one for another key file',async()=>{
  let now=1000, asked=0;
  const check=createRouteChecks({readFile,now:()=>now,fetch:async()=>{asked++;now+=5000;return new Response('{"data":[{"id":"sol"}]}');}});
  await check(route); assert.equal(asked,1);
  now+=4999; await check(route); assert.equal(asked,1);
  await check({...route,key_file:'/other'}); assert.equal(asked,2);
  await check(route); assert.equal(asked,3,'the result was 5 s old');
  now-=60_000; await check(route); assert.equal(asked,4,'the clock was set back');
});
test('createRouteChecks: the abort of one caller does not end the check for another',async()=>{
  let answer!:(r:Response)=>void;
  const check=createRouteChecks({readFile,now:()=>0,fetch:()=>new Promise(resolve=>{answer=resolve;})});
  const caller=new AbortController(), first=check(route,caller.signal), second=check(route);
  await new Promise(resolve=>setImmediate(resolve)); caller.abort();
  assert.deepEqual(await first,{ok:false,models:[],detail:'aborted'}); assert.equal(getEventListeners(caller.signal,'abort').length,0);
  answer(new Response('{"data":[{"id":"sol"}]}')); assert.equal((await second).ok,true);
  assert.equal((await check(route,caller.signal)).detail,'aborted');
});
