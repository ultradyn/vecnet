import { closeSync, constants, existsSync, openSync, readdirSync, readlinkSync, readSync, writeSync } from 'node:fs';
import test, { after } from 'node:test';
import type { TestContext } from 'node:test';
import assert from 'node:assert/strict';
import { chmod, cp, mkdtemp, readFile, rename, writeFile, mkdir, rm, access, realpath } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { basename, delimiter, join, relative } from 'node:path';
import { fileURLToPath } from 'node:url';
import { execFileSync, spawn } from 'node:child_process';
import { createHash } from 'node:crypto';
import { getEventListeners } from 'node:events';
import { nodeCommand, removeTree, symlink } from '../fixtures/platform.ts';
import { standInMounts } from '../fixtures/mounts.ts';
import { commandInvocation, CommandRefusedError, envValue } from '../../../hub-client/src/platform.ts';
import { fakeClock, memoryLog } from '../../../hub-client/testing/fixtures.ts';
import { openLedger } from '../../src/ledger.ts';
import { sweep } from '../../src/sweep.ts';
import { pluginContext } from '../../src/plugins.ts';
import plugin from '../../src/backends/paseo/index.ts';
import { validateSchema } from '../../src/contract/metadata.ts';
import type { Schema } from '../../src/contract/metadata.ts';
import { LaunchAborted, LaunchNotStarted } from '../../src/backend.ts';
import type { PluginContext, SessionHooks, LaunchSpec, TurnEvent, SessionHandle, TurnCursor } from '../../src/backend.ts';
import { abortedAt, assertFirstTurnKept, endBehindFirstTurn, failWrites, harness as daemonHarness, launch as launchDelivery, message, oneByOne, until, REQUESTER } from '../daemon-harness.ts';
const fixture = fileURLToPath(new URL('../fixtures/fake-paseo-bridge.mjs', import.meta.url));
async function run(argv: string[], env?: Record<string, string>, signal?: AbortSignal, timeout = 10_000, cwd?: string) {
  return new Promise<{code:number; stdout:string; stderr:string}>((resolve, reject) => {
    const child = spawn(argv[0], argv.slice(1), {env: {...process.env, ...env}, signal, timeout, cwd, windowsHide: true});
    let stdout = '', stderr = '';
    child.stdout.on('data', x => stdout += x); child.stderr.on('data', x => stderr += x);
    child.on('error', reject); child.on('close', code => resolve({code:code ?? 1, stdout, stderr}));
  });
}
process.env.GIT_DEFAULT_REF_FORMAT = 'files'; // writeRef() writes them.
// Git makes the repository once and each test gets a copy: a process that starts Git takes about 0.1 s on Windows.
let made: ReturnType<typeof makeRepo> | undefined;
after(async () => { if (made) await removeTree((await made).repo); });
async function makeRepo() {
  const repo = await mkdtemp(join(tmpdir(), 'paseo-repo-'));
  async function git(...args:string[]) { const r = await run(['git', '-C', repo, ...args]); assert.equal(r.code, 0, r.stderr); return r.stdout.trim(); }
  await git('init', '-b', 'main'); await git('config', 'user.name', 'Test'); await git('config', 'user.email', 'test@example.invalid');
  await writeFile(join(repo, 'file'), 'base'); await git('add', 'file'); await git('-c', 'commit.gpgsign=false', 'commit', '-m', 'base');
  return {repo, base:await git('rev-parse', 'HEAD')};
}
async function harness(t: TestContext) {
  const root = await mkdtemp(join(tmpdir(), 'paseo-test-')); t.after(() => removeTree(root));
  const repo = join(root, 'repo'), ws = join(root, 'ws'), first = await (made ??= makeRepo()), base = first.base; await mkdir(ws); await cp(first.repo, repo, {recursive:true, preserveTimestamps:true});
  async function git(...args:string[]) { const r = await run(['git', '-C', repo, ...args]); assert.equal(r.code, 0, r.stderr); return r.stdout.trim(); }
  const stateFile = join(root, 'state.json'), logFile = join(root, 'log.jsonl');
  const state = {presets: [
    {name:'sol', provider_model:'codex/gpt', mode:'full-access'},
    {name:'claude', provider_model:'claude/opus', mode:'bypassPermissions'},
    {name:'muse', provider_model:'muse/muse', mode:'allowAll'},
    {name:'cursor', provider_model:'cursor/auto', mode:'auto_accept'},
    {name:'unknown', provider_model:'x/x', mode:null},
  ], agents:[] as Array<Record<string,unknown>>, waits:[] as Array<Record<string,unknown>>, reads:[] as string[][],
    doctor:{ok:true, checks:[] as Array<{name:string; ok:boolean; detail:string}>}, launch:undefined as Record<string,unknown>|undefined,
    ambiguousLaunch:undefined as 'null'|'malformed'|'nonzero'|undefined, sendCode:0};
  await writeFile(logFile, '');
  const inTurn = oneByOne(), saved = new Map<string,string>(), calls:Array<{argv:string[]; timeoutMs:number; env?:Record<string,string>}> = [], events:TurnEvent[] = [], logs:string[] = [], sleeps:number[] = [];
  let failed = [] as string[], botActive = true;
  const ctx:PluginContext = {
    host:'test-host', redact:s => s.replaceAll('SECRET', '[redacted]'), now:() => new Date('2026-11-05T00:00:00Z'),
    store:{get:k=>saved.get(k), set:(k,v)=>{saved.set(k,v);}, delete:k=>{saved.delete(k);}, keys:(p='')=>[...saved.keys()].filter(k=>k.startsWith(p))},
    log:{info:s=>{logs.push(s);}, warn:s=>{logs.push(s);}, error:s=>{logs.push(s);}},
    checkRoute:async()=>({ok:true, models:['gpt']}), readSecretFile:async()=>{throw new Error('unexpected secret read');}, sleep:async ms=>{sleeps.push(ms);},
    exec:async(argv, opts)=>{
      calls.push({argv, timeoutMs:opts.timeoutMs, env:opts.env});
      if (argv[0] === 'systemctl') {
        if (argv.includes('is-active')) return {code:botActive?0:3, stdout:botActive?'active\n':'inactive\n', stderr:''};
        return {code:failed.length?0:1, stdout:['paseo-bot.service','paseo-bridge-watch.service','paseo-cache-prune.service'].map(x=>failed.includes(x)?'failed':'active').join('\n'), stderr:''};
      }
      if (argv[0] === 'fake-paseo-bridge') return inTurn(() => run([process.execPath, fixture, ...argv.slice(1)], {FAKE_PASEO_STATE:stateFile, FAKE_PASEO_LOG:logFile, ...opts.env}, opts.signal, opts.timeoutMs, opts.cwd));
      return run(argv, opts.env, opts.signal, opts.timeoutMs, opts.cwd);
    },
  };
  const config = {bridge_bin:'fake-paseo-bridge', workspace_root:ws, presets:Object.fromEntries(state.presets.map(p=>[p.name,{preset:p.name, service_tier:'priority'}])), wait_s:2};
  const hooks:SessionHooks = {onEvent:e=>events.push(e), onQuestion:async()=>{throw new Error('unexpected question');}, onPermissionRequest:async()=>{throw new Error('unexpected permission');}};
  const spec:LaunchSpec = {jobId:'job_test', tag:'vl-job_test', title:'test job', prompt:'the prompt', project:{alias:'test', repoRoot:repo, baseRef:'main'}, branch:'launch/job_test', preset:'sol', permissionMode:'full-access', attachments:[], env:{SAFE:'yes'}};
  async function save() { await writeFile(stateFile, JSON.stringify(state)); }
  async function entries() { return (await readFile(logFile,'utf8')).trim().split('\n').filter(Boolean).map(s=>JSON.parse(s) as {args:string[]; cwd:string; messageFile?:string; mode?:number; prompt?:string}); }
  async function create() { await save(); return plugin.create(config, ctx); }
  const now = async ():Promise<any> => JSON.parse(await readFile(stateFile,'utf8'));
  const change = (fn:(now:any) => void) => inTurn(async () => { const next = await now(); fn(next); await writeFile(stateFile, JSON.stringify(next)); });
  const agents = ():Promise<Array<{id:string; name:string; cwd:string; status:string; archived:boolean}>> => inTurn(async () => (await now()).agents);
  // As a settle leaves the directory of the bridge.
  const ended = () => change(now => { for (const agent of now.agents) agent.archived = true; });
  return {root, repo, ws, base, state, ctx, config, spec, hooks, calls, saved, events, logs, sleeps, git, save, change, agents, quiet:(ms:number) => inTurn.quiet(ms), ended, entries, create, healthUnits:(units:string[], active=true)=>{failed=units; botActive=active;}};
}
async function take(handle:SessionHandle, count:number, after?:TurnCursor) {
  const it = handle.turns(after)[Symbol.asyncIterator](); const out=[];
  try { for(let n=0;n<count;n++) { const item=await it.next(); assert.equal(item.done,false); out.push(item.value!); } } finally { await it.return?.(); }
  return out;
}
test('launch creates worktree launch/<job> from base_ref and passes --cwd <ws> --no-worktree and a 0600 message file that is removed', async t => {
  const h=await harness(t);
  await h.git('branch','selected-base',h.base);
  await writeFile(join(h.repo,'file'),'newer main'); await h.git('add','file');
  await h.git('-c','commit.gpgsign=false','commit','-m','advance main');
  assert.notEqual(await h.git('rev-parse','HEAD'),h.base);
  h.spec.project.baseRef='selected-base';
  const b=await h.create(), s=await b.launch(h.spec,h.hooks);
  const ws=await realpath(join(h.ws,h.spec.jobId)); assert.equal(s.ref.backend,'paseo'); assert.equal(s.ref.host,'test-host'); assert.equal(s.ref.extra?.workspace,ws); assert.equal(s.ref.extra?.branch,'launch/job_test'); assert.equal(s.ref.extra?.tag,h.spec.tag);
  assert.equal(await h.git('-C',ws,'rev-parse','HEAD'),h.base); assert.equal(await h.git('-C',ws,'branch','--show-current'),'launch/job_test');
  assert.equal(await readFile(join(ws,'file'),'utf8'),'base'); assert.equal(s.ref.extra?.base,h.base);
  const call=(await h.entries()).find(x=>x.args[1]==='launch')!; assert.ok(call.args.includes('--no-worktree')); assert.equal(call.args[call.args.indexOf('--cwd')+1],ws); assert.equal(call.args[call.args.indexOf('--service-tier')+1],'priority'); assert.ok(call.args[call.args.indexOf('--title')+1].startsWith('vl-')); if (process.platform !== 'win32') assert.equal(call.mode,0o600); assert.equal(call.prompt,'the prompt'); await assert.rejects(access(call.messageFile!));
  assert.ok(h.calls.find(x=>x.argv.includes('launch'))!.timeoutMs>=300_000); assert.equal(s.ref.extra?.preset,'sol'); assert.equal(s.ref.extra?.mode,'full-access');
});
test('launch with agent_id null fails; a returned preset different from the request settles and fails preset_changed', async t => {
  for(const result of [{agent_id:null,preset:'sol',mode:'full-access'},{agent_id:'a1',preset:'cursor-auto-fallback',mode:'auto_accept'},{agent_id:'a1',preset:'sol',mode:null}]) {
    const h=await harness(t); h.state.launch=result; const b=await h.create();
    await assert.rejects(b.launch(h.spec,h.hooks),result.agent_id?/preset_changed/:/launch_failed/);
    await access(join(h.ws,h.spec.jobId)); const calls=await h.entries(); const launch=calls.find(x=>x.args[1]==='launch')!; await assert.rejects(access(launch.messageFile!));
    if(result.agent_id) assert.equal(calls.filter(x=>x.args[1]==='settle').length,1,'preset mismatch settles exactly once');
  }
});
test('a returned preset different from the request settles the agent also when the ledger refuses its ID', async t => {
  const h=await harness(t), set=h.ctx.store.set; h.state.launch={agent_id:'a1',preset:'cursor-auto-fallback',mode:'auto_accept'};
  h.ctx.store.set=(key,value)=>{ if(JSON.parse(value).id) throw Error('disk full'); set(key,value); };
  const b=await h.create(); await assert.rejects(b.launch(h.spec,h.hooks),/preset_changed/); assert.equal((await h.agents())[0].archived,true);
});
test('ambiguous launch discovers and settles only the newly created tagged agent and preserves work', async t => {
  for (const mode of ['null','malformed','nonzero'] as const) {
    const h=await harness(t); h.state.ambiguousLaunch=mode;
    const unrelated=[{id:'personal',name:'personal agent',status:'running',archived:false},
      {id:'other-job',name:'vl-job_test_other other job',status:'running',archived:false}];
    h.state.agents=structuredClone(unrelated);
    h.state.launch={agent_id:'lost-response-agent',preset:'sol',mode:'full-access'};
    const b=await h.create();
    await assert.rejects(b.launch(h.spec,h.hooks),mode==='null'?/launch_failed/:mode==='malformed'?/invalid_paseo_response/:/paseo_launch_failed/);
    const calls=await h.entries(), commands=calls.map(x=>x.args[1]);
    const launch=commands.indexOf('launch'), stop=commands.indexOf('stop'), wait=commands.indexOf('wait'), settle=commands.indexOf('settle');
    assert.ok(calls.slice(launch+1,stop).some(x=>x.args[1]==='ls' && !x.args.includes('--all')),'recover via live tag lookup');
    assert.ok(launch<stop && stop<wait && wait<settle,'discover, stop, wait and settle before launch rejects');
    for (const command of ['stop','wait','settle']) {
      const matching=calls.filter(x=>x.args[1]===command);
      assert.equal(matching.length,1); assert.equal(matching[0].args[2],'lost-response-agent');
    }
    assert.ok(!calls.some(x=>x.args.includes('--force')));
    const state=JSON.parse(await readFile(join(h.root,'state.json'),'utf8'));
    assert.deepEqual(state.agents.filter((a:{id:string})=>a.id!=='lost-response-agent'),unrelated);
    assert.equal(state.agents.find((a:{id:string})=>a.id==='lost-response-agent').archived,true);
    const ws=join(h.ws,h.spec.jobId); await access(ws);
    assert.equal(await h.git('-C',ws,'rev-parse','HEAD'),h.base);
    assert.equal(await h.git('-C',ws,'branch','--show-current'),'launch/job_test');
    await assert.rejects(access(calls[launch].messageFile!));
  }
});
test('permissionModes map Paseo mode ids to full-access; a null-mode preset is not offered', async t => {
  const h=await harness(t), caps=await (await h.create()).capabilities();
  assert.deepEqual(caps.permissionModes,['full-access']); assert.deepEqual(caps.presets.map(x=>x.id),['sol','claude','muse','cursor']);
  assert.deepEqual({...caps, presets:[], permissionModes:[]},{steer:false,queue:'launcher',interrupt:true,approvals:'none',questions:'text-only',resume:'transcript',backgroundTasks:'opaque',attachments:false,workspace:'launcher-dir',branchName:'settable',presets:[],permissionModes:[]});
});
test('health: doctor exit 1 is parsed; a failed paseo-bridge-watch unit shows in degraded', async t => {
  const h=await harness(t); await rm(h.ws,{recursive:true}); h.state.doctor={ok:false, checks:[{name:'auth',ok:false,detail:'SECRET'}]}; h.healthUnits(['paseo-bridge-watch.service']); const b=await h.create(); const health=await b.health();
  assert.equal(health.ok,false); assert.ok(health.degraded?.some(x=>x.includes('auth'))); if (process.platform === 'linux') assert.ok(health.degraded?.some(x=>x.includes('paseo-bridge-watch.service'))); assert.ok(!JSON.stringify(health).includes('SECRET'));
  assert.equal((await h.entries()).find(x=>x.args[1]==='doctor')?.cwd,h.ws); assert.ok(h.calls.find(x=>x.argv.includes('doctor'))!.timeoutMs>=300_000);
  h.state.doctor={ok:true,checks:[]}; await h.save(); h.healthUnits([],false); assert.equal((await b.health()).ok,process.platform !== 'linux'); h.healthUnits([]); assert.equal((await b.health()).ok,true);
});
test('capabilities and health check the routes of all presets at the same time, and keep the order of the presets', async t => {
  const h=await harness(t), presets=h.config.presets as Record<string,{preset:string; service_tier:string; route?:{base_url:string}}>;
  for (const [i,name] of ['sol','claude','muse'].entries()) presets[name].route={base_url:`http://127.0.0.1:${1001+i}/v1`};
  const open=new Map<string,(ok:boolean)=>void>(); h.ctx.checkRoute=route=>new Promise(resolve=>open.set(route.base_url.slice(17,21),ok=>resolve({ok,models:[]})));
  const b=await h.create(), answer=async()=>{
    while(open.size<3) await new Promise(resolve=>setTimeout(resolve,5));
    open.get('1003')!(true); open.get('1002')!(false); open.get('1001')!(true); open.clear();
  };
  const [caps]=await Promise.all([b.capabilities(),answer()]); assert.deepEqual(caps.presets.map(x=>x.id),['sol','muse','cursor']);
  const [health]=await Promise.all([b.health(),answer()]); assert.deepEqual(health.degraded,['preset route unavailable']);
});
test('turns: a wait with inner idle yields one turn_finished with the best-effort final block and launch.final_text best_effort; timeout waits again; error → failed turn', async t => {
  const h=await harness(t); h.state.waits=[{agentId:'a1',status:'timeout'},{agentId:'a1',status:'permission'},{agentId:'a1',status:'permission'},{agentId:'a1',status:'idle'},{agentId:'a1',status:'error',message:'SECRET failure'}]; h.state.reads=[['[User] question','thinking','[Thought] hidden','[Tool] command','final answer','second line']]; const b=await h.create(), s=await b.launch(h.spec,h.hooks); const rows=await take(s,3);
  assert.equal(rows[0].event.type,'progress'); assert.match(JSON.stringify(rows[0].event),/waiting for permission in Paseo/);
  const e=rows[1].event; assert.equal(e.type,'turn_finished'); if(e.type!=='turn_finished') throw Error(); assert.equal(e.finalText,'final answer\nsecond line'); assert.equal(e.usage?.best_effort,1); assert.equal(e.outcome,'completed'); assert.deepEqual(e.consumed,[]); assert.equal(JSON.parse(rows[1].cursor.value).line,6); assert.match(JSON.parse(rows[1].cursor.value).last,/^[a-f0-9]{64}$/);
  const failure=rows[2].event; assert.equal(failure.type,'turn_finished'); if(failure.type!=='turn_finished') throw Error(); assert.equal(failure.outcome,'failed'); assert.equal(failure.finalText,'[redacted] failure');
  assert.equal((await h.entries()).filter(x=>x.args[1]==='wait').length,5); assert.ok(h.calls.filter(x=>x.argv.includes('wait')).every(x=>x.timeoutMs===32_000)); assert.equal(h.logs.length,1);
  assert.deepEqual(h.sleeps,[3000,3000],'a pause after each permission wait, none after a timeout or a completion');
});
test('turns: merged lines and a re-read never yield the same turn twice (hash dedupe)', async t => {
  const h=await harness(t); h.state.waits=[{status:'idle'},{status:'idle'},{status:'error',message:'end'}]; h.state.reads=[['[User] x','same answer'],['same answer']]; const b=await h.create(), s=await b.launch(h.spec,h.hooks); const first=(await take(s,1))[0]; const rows=await take(s,1,first.cursor);
  assert.equal(rows[0].event.type,'turn_finished'); assert.equal('outcome' in rows[0].event && rows[0].event.outcome,'failed');
  const reads=(await h.entries()).filter(x=>x.args[1]==='read'); assert.equal(reads[1].args.at(-1),'2');
  for (const message of ['fallback', undefined]) {
    const fresh=await harness(t); fresh.state.waits=[{status:'idle',message}]; fresh.state.reads=[['No activity to display.']];
    const session=await (await fresh.create()).launch(fresh.spec,fresh.hooks), row=(await take(session,1))[0];
    assert.equal('finalText' in row.event && row.event.finalText,message ?? '(no text captured)');
  }
});
test('turns: an agentId handoff is adopted, the cursor resets, a note is emitted', async t => {
  const h=await harness(t); h.state.agents=[{id:'a2',name:'vl-job_test',status:'idle',archived:false}]; h.state.waits=[{agentId:'a2',status:'idle'}]; h.state.reads=[['new answer']]; const b=await h.create(), s=await b.launch(h.spec,h.hooks); const rows=await take(s,2,{value:JSON.stringify({line:99,last:'old'})});
  assert.equal(rows[0].event.type,'progress'); assert.equal(s.ref.id,'a2'); assert.equal((await h.entries()).find(x=>x.args[1]==='read')?.args.at(-1),'0'); assert.ok([...h.saved.values()].some(x=>x.includes('a2'))); assert.equal((await b.findByTag(h.spec.tag))?.id,'a2');
});
test('distinct raw completions that redact identically finish both turns and dedupe replay', async t => {
  const h=await harness(t);
  h.ctx.redact=s=>s.replace(/https:\/\/example\.invalid\/\S+/g,'https://example.invalid/[redacted]');
  h.state.waits=[{status:'idle'},{status:'idle'},{status:'idle'},{status:'error',message:'sentinel'}];
  h.state.reads=[['See https://example.invalid/first'],['See https://example.invalid/second'],['See https://example.invalid/second']];
  const s=await (await h.create()).launch(h.spec,h.hooks), first=(await take(s,1))[0];
  await s.send({items:[{deliveryId:'next',messageId:'next',from:'peer',text:'next turn',attachments:[]}]},'start');
  const second=(await take(s,1,first.cursor))[0];
  for (const row of [first,second]) {
    assert.equal(row.event.type,'turn_finished'); if(row.event.type!=='turn_finished') throw Error();
    assert.equal(row.event.outcome,'completed'); assert.equal(row.event.finalText,'See https://example.invalid/[redacted]');
  }
  assert.notEqual(JSON.parse(first.cursor.value).last,JSON.parse(second.cursor.value).last);
  assert.notEqual('turnId' in first.event && first.event.turnId,'turnId' in second.event && second.event.turnId);
  const replay=(await take(s,1,second.cursor))[0];
  assert.equal(replay.event.type,'turn_finished'); if(replay.event.type!=='turn_finished') throw Error();
  assert.equal(replay.event.outcome,'failed'); assert.equal(replay.event.finalText,'sentinel');
  assert.equal((await h.entries()).filter(x=>x.args[1]==='read').length,3);
});
test('send is at most once: a recorded batch is not resent after a restart', async t => {
  const h=await harness(t), b=await h.create(), s=await b.launch(h.spec,h.hooks);
  const input={items:['dlv_1','dlv_extra'].map(deliveryId=>({deliveryId,messageId:`msg_${deliveryId}`,from:'peer_1',text:'send me',attachments:[]}))};
  const batchId=createHash('sha256').update(JSON.stringify(input.items.map(i=>i.deliveryId))).digest('hex');
  let boundary:Map<string,string>|undefined;
  const original=h.ctx.exec; h.ctx.exec=async(argv,opts)=>{
    if(argv.includes('send')) {
      assert.equal(h.saved.get(`batch:${h.spec.tag}:${batchId}`),'attempted','specific batch persisted before dispatch');
      for (const item of input.items) assert.equal(h.saved.get(`delivery:${h.spec.tag}:${item.deliveryId}`),batchId,'each delivery persisted before dispatch');
      boundary=new Map(h.saved);
      await original(argv,opts); throw Error('simulated crash at dispatch');
    }
    return original(argv,opts);
  };
  await assert.rejects(s.send(input,'start'),/paseo_bridge_unreachable/); assert.ok(boundary);
  h.ctx.exec=original;
  // Restart with exactly the durable snapshot from before the bridge dispatch.
  const persisted=boundary, ctx={...h.ctx,store:{get:(k:string)=>persisted.get(k),set:(k:string,v:string)=>{persisted.set(k,v);},delete:(k:string)=>{persisted.delete(k);},keys:(p='')=>[...persisted.keys()].filter(k=>k.startsWith(p))}};
  const restarted=await plugin.create(h.config,ctx); const attached=await restarted.reattach(s.ref,h.hooks); assert.equal(attached.found,'live'); if(attached.found!=='live') throw Error(); await attached.handle.send(input,'start');
  assert.equal((await h.entries()).filter(x=>x.args[1]==='send').length,1);
  h.state.sendCode=1; h.state.agents=[{id:'a1',name:h.spec.tag,archived:false,status:'idle'}]; await h.save(); const failedInput={items:[{...input.items[0],deliveryId:'dlv_2'}]}; await assert.rejects(attached.handle.send(failedInput,'start')); await attached.handle.send(failedInput,'start'); assert.equal((await h.entries()).filter(x=>x.args[1]==='send').length,2);
});
test('settle stops, waits for idle, records head sha and commits, reports dirty work, never passes --force, keeps the workspace', async t => {
  const h=await harness(t); h.state.waits=[{agentId:'a1',status:'idle'}]; const b=await h.create(), s=await b.launch(h.spec,h.hooks), ws=join(h.ws,h.spec.jobId);
  // Two lines of work and their merge, without the base: the agent has put its branch on another history.
  const commit=(ref:string,n:number,more='')=>`commit refs/heads/${ref}\nmark :${n}\ncommitter Test <test@example.invalid> ${n} +0000\ndata 1\nx\n${more}\n`, marks=join(h.root,'marks');
  execFileSync('git',['-C',ws,'fast-import','--quiet','--force',`--export-marks=${marks}`],{input:commit('launch/job_test',1)+commit('side',2)+commit('launch/job_test',3,'from :1\nmerge :2\n')});
  const made=new Map((await readFile(marks,'utf8')).trim().split('\n').map(line=>line.split(' ') as [string,string])), [first,second,head]=[':1',':2',':3'].map(mark=>made.get(mark)!); await writeFile(join(ws,'dirty'),'left');
  const result=await s.settle('requested'); assert.equal(result.branch,'launch/job_test'); assert.equal(result.headSha,head); assert.deepEqual(result.commits,[head,second,first]); assert.equal(result.workspaceKept,true); assert.match(result.summary!,/uncommitted changes left in/); await access(ws);
  const cmds=(await h.entries()).map(x=>x.args[1]); assert.ok(cmds.indexOf('stop')<cmds.indexOf('wait')); assert.ok(cmds.indexOf('wait')<cmds.indexOf('settle')); assert.ok(!(await h.entries()).some(x=>x.args.includes('--force'))); assert.ok(h.calls.find(x=>x.argv.includes('settle'))!.timeoutMs>=300_000);
});
test('findByTag/listOwned read name and see only vl- names', async t => {
  const h=await harness(t); h.state.agents=[{id:'a1',name:'vl-job_test title',archived:false,cwd:join(h.ws,'job_test'),status:'idle'},{id:'a2',name:'unrelated',archived:false},{id:'a3',name:'vl-old',archived:true}]; const b=await h.create(); assert.deepEqual((await b.listOwned()).map(x=>x.id),['a1']); assert.equal((await b.findByTag('vl-job_test'))?.id,'a1'); assert.equal(await b.findByTag('unrelated'),null); assert.equal(await b.findByTag('vl-job'),null);
  assert.equal((await b.reattach({backend:'paseo',host:'test-host',id:'a3'},h.hooks)).found,'none'); assert.equal((await b.reattach({backend:'paseo',host:'test-host',id:'missing'},h.hooks)).found,'none');
  h.ctx.exec=async()=>{throw Error('unreachable');}; await assert.rejects(b.reattach({backend:'paseo',host:'test-host',id:'a1'},h.hooks),/unreachable/);
});
test('cleanupWorkspace refuses outside workspace_root, a dirty tree or a missing branch; removes a clean one', async t => {
  const h=await harness(t), b=await h.create(), s=await b.launch(h.spec,h.hooks), ws=join(h.ws,h.spec.jobId); await h.ended(); assert.ok(b.cleanupWorkspace);
  const clean=b.cleanupWorkspace!.bind(b); assert.equal((await clean({...s.ref,extra:{...s.ref.extra,workspace:h.repo}})).removed,false);
  await symlink(h.repo,join(h.ws,'escape')); assert.equal((await clean({...s.ref,extra:{...s.ref.extra,workspace:join(h.ws,'escape')}})).removed,false);
  await writeFile(join(ws,'dirty'),'dirty'); assert.equal((await clean(s.ref)).removed,false); await rm(join(ws,'dirty'));
  assert.equal((await clean({...s.ref,extra:{...s.ref.extra,branch:'launch/missing'}})).removed,false);
  assert.equal((await clean(s.ref)).removed,true); await assert.rejects(access(ws)); assert.equal(await h.git('rev-parse','launch/job_test'),h.base);
});

test('handoff survives restart before its reset cursor is saved', async t => {
  const h=await harness(t); h.state.agents=[{id:'a2',name:h.spec.tag,status:'idle',archived:false}];
  h.state.waits=[{agentId:'a2',status:'idle'},{agentId:'a2',status:'idle'}]; h.state.reads=[['new answer']];
  const b=await h.create(), s=await b.launch(h.spec,h.hooks), oldRef=structuredClone(s.ref);
  const oldCursor={value:JSON.stringify({line:99,last:'old'})};
  const note=await take(s,1,oldCursor); assert.equal(note[0].event.type,'progress');
  const restarted=await plugin.create(h.config,h.ctx), attached=await restarted.reattach(oldRef,h.hooks);
  assert.equal(attached.found,'live'); if(attached.found!=='live') throw Error();
  const rows=await take(attached.handle,1,oldCursor); assert.equal(attached.handle.ref.id,'a2');
  assert.equal((await h.entries()).find(x=>x.args[1]==='read')?.args.at(-1),'0');
  assert.equal(rows[0].event.type,'turn_finished');
});

test('send dedupes deliveries even if a retry regroups or reorders a batch', async t => {
  const h=await harness(t), b=await h.create(), s=await b.launch(h.spec,h.hooks);
  const item=(id:string)=>({deliveryId:id,messageId:id,from:'peer',text:id,attachments:[]});
  await s.send({items:[item('d1'),item('d2')]},'start');
  await s.send({items:[item('d2'),item('d1')]},'start');
  await s.send({items:[item('d2'),item('d3')]},'start');
  const sends=(await h.entries()).filter(x=>x.args[1]==='send'); assert.equal(sends.length,2);
  assert.equal(sends[1].args.at(-1),'d3');
});

test('malformed wait output and exec failures never expose agent text in thrown errors', async t => {
  const h=await harness(t), b=await h.create(), s=await b.launch(h.spec,h.hooks);
  const original=h.ctx.exec;
  h.ctx.exec=async(argv,opts)=>argv.includes('wait')?{code:0,stdout:JSON.stringify({stdout:'SECRET malformed'}),stderr:''}:original(argv,opts);
  await assert.rejects(take(s,1),error=>error instanceof Error && !error.message.includes('SECRET'));
});

test('settle refuses a non-idle wait without archiving or removing work', async t => {
  const h=await harness(t); h.state.waits=[{agentId:'a1',status:'timeout'}]; const b=await h.create(), s=await b.launch(h.spec,h.hooks);
  await assert.rejects(s.settle('requested'),/paseo_settle_not_idle/);
  assert.ok(!(await h.entries()).some(x=>x.args[1]==='settle')); await access(join(h.ws,h.spec.jobId));
});

test('cleanup refuses a branch checked out in another worktree', async t => {
  const h=await harness(t), b=await h.create(), s=await b.launch(h.spec,h.hooks), elsewhere=join(h.root,'elsewhere'); await h.ended();
  await h.git('worktree','add','--force',elsewhere,'launch/job_test');
  assert.equal((await b.cleanupWorkspace!(s.ref)).reason,'branch_checked_out_elsewhere');
  await access(join(h.ws,h.spec.jobId)); await access(elsewhere);
});

test('cleanup knows the worktree by its record when its .git is a link to it, which Git does not remove', { skip: process.platform === 'win32' ? 'Windows lets no user make such a link' : false }, async t => {
  const h=await harness(t), b=await h.create(), s=await b.launch(h.spec,h.hooks), ws=await realpath(join(h.ws,h.spec.jobId)), dotGit=join(ws,'.git'); await h.ended();
  const own=await h.git('-C',ws,'rev-parse','--absolute-git-dir'), file=await readFile(dotGit); await rm(dotGit); await symlink(own,dotGit); assert.equal(await h.git('-C',ws,'rev-parse','--git-dir'),'.git');
  assert.deepEqual(await b.cleanupWorkspace!(s.ref),{removed:false,reason:'removal_failed',path:ws}); await access(join(ws,'file'));
  const elsewhere=join(h.root,'elsewhere'); await h.git('worktree','add','--force',elsewhere,'launch/job_test');
  assert.deepEqual(await b.cleanupWorkspace!(s.ref),{removed:false,reason:'branch_checked_out_elsewhere'}); await h.git('worktree','remove',elsewhere);
  await rm(dotGit); await writeFile(dotGit,file); assert.deepEqual(await b.cleanupWorkspace!(s.ref),{removed:true});
});

test('cleanup does not look into the other worktrees, of which one can lie on a mount that hangs, and still knows their branches', async t => {
  const h=await harness(t), b=await h.create(), s=await b.launch(h.spec,h.hooks), exec=h.ctx.exec; await h.ended();
  await h.git('worktree','add','--detach',join(h.root,'loose')); await h.git('worktree','add','-b','side',join(h.root,'side'));
  // "git worktree list" looks into each of them, and then not even SIGKILL ends it. Here it fails instead.
  h.ctx.exec=async(argv,opts)=>argv.includes('list')?{code:-1,stdout:'',stderr:''}:exec(argv,opts);
  const clean=()=>b.cleanupWorkspace!(s.ref);
  await h.git('checkout','--ignore-other-worktrees','launch/job_test'); assert.deepEqual(await clean(),{removed:false,reason:'branch_checked_out_elsewhere'});
  await h.git('checkout','main'); assert.deepEqual(await clean(),{removed:true});
});

test('cleanup keeps a workspace while another worktree lies in an ignored directory of it', async t => {
  const h=await harness(t), b=await h.create(), s=await b.launch(h.spec,h.hooks), ws=join(h.ws,h.spec.jobId), side=join(ws,'.worktrees','side'); await h.ended();
  await writeFile(join(h.repo,'.git','info','exclude'),'.worktrees/\n'); await h.git('worktree','add','-b','side',side);
  await writeFile(join(side,'file'),'changed'); await writeFile(join(side,'new'),'uncommitted');
  assert.deepEqual(await b.cleanupWorkspace!(s.ref),{removed:false,reason:'nested_repository'});
  assert.equal(await readFile(join(side,'file'),'utf8'),'changed'); assert.equal(await readFile(join(side,'new'),'utf8'),'uncommitted');
  await h.git('worktree','remove','--force',side);
  assert.deepEqual(await b.cleanupWorkspace!(s.ref),{removed:true}); await assert.rejects(access(ws));
});

test('cleanup keeps a clean workspace while its agent is listed and live, by id or by tag, and when the bridge cannot say', async t => {
  const h=await harness(t), b=await h.create(), s=await b.launch(h.spec,h.hooks), ws=join(h.ws,h.spec.jobId), clean=b.cleanupWorkspace!.bind(b);
  const live={removed:false,reason:'session_not_settled'}, byTag={backend:'paseo',host:'test-host',id:'',extra:{tag:h.spec.tag}};
  for (const status of ['running','idle','error']) {
    h.state.agents=[{id:s.ref.id,name:'renamed by somebody',status,archived:false}]; await h.save();
    assert.deepEqual(await clean(s.ref),live,status);
  }
  // A launch that lost the answer knows no id, and one after a capacity handoff has an older id in the ledger.
  h.state.agents=[{id:'a9',name:`${h.spec.tag} test job`,status:'running',archived:false}]; await h.save();
  assert.deepEqual(await clean(byTag),live); assert.deepEqual(await clean(s.ref),live);
  h.saved.set(`ref:${h.spec.tag}`,JSON.stringify({...s.ref,id:'a8'})); h.state.agents=[{id:'a8',name:'renamed by somebody',status:'running',archived:false}]; await h.save();
  assert.deepEqual(await clean(s.ref),live,'the agent that a handoff left in the store');
  const exec=h.ctx.exec;
  for (const answer of [{code:1,stdout:'',stderr:''},{code:0,stdout:'{}',stderr:''},undefined]) {
    h.ctx.exec=async(argv,opts)=>{ if(argv[0]!=='fake-paseo-bridge') return exec(argv,opts); if(!answer) throw Error('unreachable'); return answer; };
    assert.deepEqual(await clean(s.ref),{removed:false,reason:'unreachable'});
  }
  h.ctx.exec=exec; await access(join(ws,'file'));
  h.state.agents=[{id:s.ref.id,name:h.spec.tag,status:'exited',archived:false},{id:'a2',name:`${h.spec.tag}_other job`,status:'running',archived:false}]; await h.save();
  assert.deepEqual(await clean(s.ref),{removed:true}); await assert.rejects(access(ws));
});

test('cleanup keeps a workspace with a mount at or below it, and looks for one before it touches anything there', async t => {
  const h=await harness(t), b=await h.create(), s=await b.launch(h.spec,h.hooks), ws=await realpath(join(h.ws,h.spec.jobId)); await h.ended();
  const mounts=[ws], touched=standInMounts(t,mounts); h.calls.length=0;
  for (const at of [ws,join(ws,'ignored','data')]) {
    mounts[0]=at; assert.deepEqual(await b.cleanupWorkspace!(s.ref),{removed:false,reason:'mounted_directory'}); assert.deepEqual([h.calls,touched(ws)],[[],[]]);
  }
  mounts[0]=join(await realpath(join(h.repo,'.git','worktrees',h.spec.jobId)),'data'); assert.deepEqual(await b.cleanupWorkspace!(s.ref),{removed:false,reason:'mounted_directory'},'its own Git directory');
  mounts.pop(); assert.deepEqual(await b.cleanupWorkspace!(s.ref),{removed:true}); await assert.rejects(access(ws));
});

test('a removal gets ten minutes, and one that fails is reported with its path', async t => {
  const h=await harness(t), b=await h.create(), s=await b.launch(h.spec,h.hooks), ws=await realpath(join(h.ws,h.spec.jobId)); await h.ended();
  await h.git('worktree','lock',ws); h.calls.length=0;
  assert.deepEqual(await b.cleanupWorkspace!(s.ref),{removed:false,reason:'removal_failed',path:ws});
  assert.deepEqual(h.calls.filter(x=>x.argv.includes('remove')).map(x=>x.timeoutMs),[600_000]);
  await h.git('worktree','unlock',ws); assert.deepEqual(await b.cleanupWorkspace!(s.ref),{removed:true});
});

test('cleanup tells a workspace that could not be checked from one that is gone, on no branch or on a renamed one', async t => {
  const h=await harness(t), b=await h.create(), s=await b.launch(h.spec,h.hooks), ws=join(h.ws,h.spec.jobId), exec=h.ctx.exec; await h.ended();
  h.ctx.exec=async(argv,opts)=>argv.includes('status')?{code:128,stdout:'',stderr:'fatal'}:exec(argv,opts);
  assert.deepEqual(await b.cleanupWorkspace!(s.ref),{removed:false,reason:'workspace_unverifiable'});
  const root=h.config.workspace_root; h.config.workspace_root=join(h.root,'gone'); assert.deepEqual(await b.cleanupWorkspace!(s.ref),{removed:false,reason:'workspace_unverifiable'}); h.config.workspace_root=root; h.ctx.exec=exec;
  await h.git('-C',ws,'switch','--detach'); assert.deepEqual(await b.cleanupWorkspace!(s.ref),{removed:false,reason:'branch_mismatch'});
  await h.git('-C',ws,'switch','launch/job_test'); await h.git('-C',ws,'branch','-m','better-name'); assert.deepEqual(await b.cleanupWorkspace!(s.ref),{removed:false,reason:'branch_mismatch'});
  await h.git('-C',ws,'symbolic-ref','HEAD','refs/heads/launch/job_test'); assert.deepEqual(await b.cleanupWorkspace!(s.ref),{removed:false,reason:'workspace_unverifiable'},'its branch is gone');
  await h.git('worktree','remove','--force',ws); assert.deepEqual(await b.cleanupWorkspace!(s.ref),{removed:false,reason:'missing_workspace_metadata'});
});

test('cleanup keeps a workspace while the list of worktrees cannot be read', { skip: process.platform === 'win32' || process.getuid?.() === 0 ? 'no directory is closed for this user' : false }, async t => {
  const h=await harness(t), b=await h.create(), s=await b.launch(h.spec,h.hooks); await h.ended();
  const list=await h.git('-C',join(h.ws,h.spec.jobId),'rev-parse','--path-format=absolute','--git-path','..'); await chmod(list,0o300);
  try { assert.deepEqual(await b.cleanupWorkspace!(s.ref),{removed:false,reason:'workspace_unverifiable'}); } finally { await chmod(list,0o700); }
  assert.deepEqual(await b.cleanupWorkspace!(s.ref),{removed:true});
});

test('cleanup keeps, and the settle names, work that "git status" does not show', async t => {
  const h=await harness(t); h.state.waits=[{agentId:'a1',status:'idle'}]; const b=await h.create(), s=await b.launch(h.spec,h.hooks), ws=join(h.ws,h.spec.jobId);
  await h.git('config','status.showUntrackedFiles','no'); await writeFile(join(ws,'new'),'uncommitted');
  assert.equal(await h.git('-C',ws,'status','--porcelain'),'');
  assert.match((await s.settle('requested')).summary ?? '',/uncommitted changes left/);
  assert.deepEqual(await b.cleanupWorkspace!(s.ref),{removed:false,reason:'dirty_workspace'});
  await rm(join(ws,'new')); await h.git('-C',ws,'update-index','--assume-unchanged','file'); await writeFile(join(ws,'file'),'changed');
  assert.equal(await h.git('-C',ws,'status','--porcelain'),'');
  assert.deepEqual(await b.cleanupWorkspace!(s.ref),{removed:false,reason:'files_hidden_from_status'});
  assert.equal(await readFile(join(ws,'file'),'utf8'),'changed');
  await h.git('-C',ws,'update-index','--no-assume-unchanged','file'); await h.git('-C',ws,'checkout','--','file');
  assert.deepEqual(await b.cleanupWorkspace!(s.ref),{removed:true}); await assert.rejects(access(ws));
});

test('idle rereads with no new text emit no phantom completion and do not reset activity', async t => {
  const h=await harness(t); h.state.waits=[{status:'idle',message:'fallback'},{status:'idle',message:'fallback'},{status:'idle'}]; h.state.reads=[['answer'],[],['answer']];
  const s=await (await h.create()).launch(h.spec,h.hooks), abort=new AbortController(), original=h.ctx.exec;
  let waits=0;
  h.ctx.exec=async(argv,opts)=>{
    if(argv.includes('wait')) {
      waits++;
      if(waits===2) h.ctx.now=()=>new Date('2026-11-05T05:00:00Z');
      if(waits===4) {abort.abort(); return {code:0,stdout:JSON.stringify({stdout:JSON.stringify({status:'timeout'})}),stderr:''};}
    }
    return original(argv,opts);
  };
  const rows=[]; for await(const row of s.turns(undefined,abort.signal)) rows.push(row);
  assert.equal(rows.length,1); assert.equal((await s.activity()).lastActivityAt,'2026-11-05T00:00:00.000Z');
  assert.deepEqual(h.sleeps,[3000],'none after the wait that took hours, one after the same completion again');
});

test('the pause of an idle session is what is left of poll_ms after the wait, and never longer than that', async t => {
  const h=await harness(t), abort=new AbortController(), config={...h.config,poll_ms:4000}; h.state.waits=[{agentId:'a1',status:'idle'}]; h.state.reads=[['answer']]; await h.save();
  const s=await (await plugin.create(config,h.ctx)).launch(h.spec,h.hooks), original=h.ctx.exec, took=[0,1000,4000,9000,-3_600_000]; let now=0, waits=0;
  h.ctx.now=()=>new Date(now);
  h.ctx.exec=async(argv,opts)=>{ if(argv.includes('wait')) { if(waits>took.length) { abort.abort(); return {code:0,stdout:JSON.stringify({stdout:JSON.stringify({status:'timeout'})}),stderr:''}; } now+=took[waits-1]??0; waits++; } return original(argv,opts); };
  const rows=[]; for await(const row of s.turns(undefined,abort.signal)) rows.push(row);
  assert.equal(rows.length,1); assert.deepEqual(h.sleeps,[4000,3000,4000]);
});

test('the config takes poll_ms as a whole number of milliseconds above 0', () => {
  const valid=(poll_ms:unknown)=>validateSchema(plugin.configSchema as Schema,{bridge_bin:'paseo-bridge',workspace_root:'/ws',presets:{},poll_ms}).length===0;
  assert.deepEqual([1,3000,0,-1,1.5,'3s'].map(valid),[true,true,false,false,false,false]);
});

test('the pause of an idle session ends with its stream, and a send ends it at once', async t => {
  const h=await harness(t), item=(id:string)=>({items:[{deliveryId:id,messageId:id,from:'peer',text:id,attachments:[]}]});
  h.state.waits=[{status:'idle'},{status:'idle'},{status:'idle'},{status:'idle'},{status:'idle'}]; h.state.reads=[['one'],[],['two'],[]];
  let paused!:()=>void, pause=new Promise<void>(resolve=>{paused=resolve;});
  h.ctx.sleep=(_ms,signal)=>new Promise((_resolve,reject)=>{ signal!.addEventListener('abort',()=>reject(signal!.reason),{once:true}); paused(); });
  const s=await (await h.create()).launch(h.spec,h.hooks), abort=new AbortController(), it=s.turns(undefined,abort.signal)[Symbol.asyncIterator]();
  const text=(row:IteratorResult<{event:TurnEvent}>)=>row.done?undefined:'finalText' in row.value.event&&row.value.event.finalText;
  assert.equal(text(await it.next()),'one');
  const second=it.next(); await pause; pause=new Promise<void>(resolve=>{paused=resolve;});
  await s.send(item('d1'),'start'); assert.equal(text(await second),'two');
  const end=it.next(); await pause; assert.equal(getEventListeners(abort.signal,'abort').length,1);
  abort.abort(); assert.equal((await end).done,true); assert.equal(getEventListeners(abort.signal,'abort').length,0);
});

test('a send during the wait of an idle session leaves out the pause', async t => {
  const h=await harness(t); h.state.waits=[{status:'idle'},{status:'permission'},{status:'idle'}]; h.state.reads=[['one'],['two']];
  const s=await (await h.create()).launch(h.spec,h.hooks), original=h.ctx.exec; let waits=0;
  h.ctx.exec=async(argv,opts)=>{
    const result=await original(argv,opts);
    if(argv.includes('wait') && ++waits===2) await s.send({items:[{deliveryId:'d1',messageId:'d1',from:'peer',text:'next',attachments:[]}]},'start');
    return result;
  };
  assert.deepEqual((await take(s,3)).map(x=>x.event.type),['turn_finished','progress','turn_finished']); assert.deepEqual(h.sleeps,[]);
});

test('different completions A B A have distinct turn ids while replay keeps the same id', async t => {
  const h=await harness(t); h.state.waits=[{status:'idle'},{status:'idle'},{status:'idle'}]; h.state.reads=[['A'],['B'],['A']];
  const s=await (await h.create()).launch(h.spec,h.hooks), rows=await take(s,3);
  assert.equal(new Set(rows.map(x=>'turnId' in x.event && x.event.turnId)).size,3);
  const replayCursor=rows[1].cursor; h.state.waits=[{status:'idle'}]; h.state.reads=[['A']]; await h.save();
  const replay=(await take(s,1,replayCursor))[0];
  assert.equal('turnId' in replay.event && replay.event.turnId,'turnId' in rows[2].event && rows[2].event.turnId);
});

test('handoff cursor generations survive crashes before adoption and after equal-text completions', async t => {
  for (const crashBeforeAdopt of [true,false]) {
    const h=await harness(t); h.state.agents=[{id:'a2',name:h.spec.tag,status:'idle',archived:false}];
    h.state.waits=[{agentId:'a1',status:'idle'},{agentId:'a2',status:'idle'}]; h.state.reads=[['A'],['A']];
    const b=await h.create(), s=await b.launch(h.spec,h.hooks), first=(await take(s,1))[0];
    let ref=structuredClone(s.ref), cursor=first.cursor;
    if(crashBeforeAdopt) {
      const set=h.ctx.store.set;
      h.ctx.store.set=(key,value)=>{set(key,value); if(key.startsWith('cursor-reset:')) throw Error('crash before adoption');};
      await assert.rejects(take(s,1,cursor),/crash before adoption/); h.ctx.store.set=set;
    } else {
      const rows=await take(s,2,cursor); cursor=rows[1].cursor; ref=structuredClone(s.ref);
    }
    h.state.agents=[{id:'a1',name:h.spec.tag,status:'idle',archived:false},{id:'a2',name:h.spec.tag,status:'idle',archived:false}];
    h.state.waits=[{agentId:ref.id,status:'idle'},{agentId:ref.id,status:'error',message:'end'}]; h.state.reads=[['A']]; await h.save();
    const attached=await (await plugin.create(h.config,h.ctx)).reattach(ref,h.hooks); assert.equal(attached.found,'live'); if(attached.found!=='live') throw Error();
    const rows=await take(attached.handle,1,cursor), reads=(await h.entries()).filter(x=>x.args[1]==='read');
    assert.equal(reads.at(-1)?.args.at(-1),'1'); assert.equal('outcome' in rows[0].event && rows[0].event.outcome,'failed');
  }
});


test('failed turn with the preceding completed text is emitted from a saved cursor and dedupes replay', async t => {
  const h=await harness(t), message='agent a1 failed: same';
  h.state.waits=[{agentId:'a1',status:'idle'}]; h.state.reads=[[message]];
  const b=await h.create(), s=await b.launch(h.spec,h.hooks), first=(await take(s,1))[0];
  assert.equal(first.event.type,'turn_finished');
  if(first.event.type!=='turn_finished') throw Error();
  assert.equal(first.event.outcome,'completed'); assert.equal(first.event.finalText,message);
  await s.send({items:[{deliveryId:'next',messageId:'next',from:'peer',text:'next turn',attachments:[]}]},'start');
  const original=h.ctx.exec;
  // The real BridgeError writes a single JSON object to stderr, not stdout.
  h.ctx.exec=async(argv,opts)=>argv.includes('wait')
    ? {code:1,stdout:'',stderr:JSON.stringify({ok:false,error:message})} : original(argv,opts);
  const failure=(await take(s,1,first.cursor))[0];
  assert.equal(failure.event.type,'turn_finished');
  if(failure.event.type!=='turn_finished') throw Error();
  assert.equal(failure.event.outcome,'failed'); assert.equal(failure.event.finalText,message);
  assert.notEqual(failure.cursor.value,first.cursor.value); assert.notEqual(failure.event.turnId,first.event.turnId);
  // A restart and replay of the same failed boundary must not post it again.
  const restarted=await plugin.create(h.config,h.ctx), attached=await restarted.reattach(s.ref,h.hooks);
  assert.equal(attached.found,'live'); if(attached.found!=='live') throw Error();
  const iterator=attached.handle.turns(failure.cursor)[Symbol.asyncIterator]();
  assert.equal((await iterator.next()).done,true);
});

test('a second failure with the same text after fresh input is its own failed turn; a re-report without new input stays deduped', async t => {
  const h=await harness(t), message='agent a1 failed: same failure';
  h.state.waits=[{agentId:'a1',status:'idle'}]; h.state.reads=[['first answer']];
  const b=await h.create(), s=await b.launch(h.spec,h.hooks), first=(await take(s,1))[0];
  const original=h.ctx.exec;
  h.ctx.exec=async(argv,opts)=>argv.includes('wait')
    ? {code:1,stdout:'',stderr:JSON.stringify({ok:false,error:message})} : original(argv,opts);
  await s.send({items:[{deliveryId:'d2',messageId:'d2',from:'peer',text:'second turn',attachments:[]}]},'start');
  const fail1=(await take(s,1,first.cursor))[0];
  assert.equal(fail1.event.type,'turn_finished'); if(fail1.event.type!=='turn_finished') throw Error();
  assert.equal(fail1.event.outcome,'failed');
  // The bridge accepts another send to an error agent; the same error text is a new failure.
  await s.send({items:[{deliveryId:'d3',messageId:'d3',from:'peer',text:'third turn',attachments:[]}]},'start');
  const fail2=(await take(s,1,fail1.cursor))[0];
  assert.equal(fail2.event.type,'turn_finished'); if(fail2.event.type!=='turn_finished') throw Error();
  assert.equal(fail2.event.outcome,'failed'); assert.notEqual(fail2.event.turnId,fail1.event.turnId); assert.notEqual(fail2.cursor.value,fail1.cursor.value);
  // With no new input, the re-reported failure is the same one.
  const iterator=s.turns(fail2.cursor)[Symbol.asyncIterator]();
  assert.equal((await iterator.next()).done,true);
});

test('a launch whose agent ID the ledger refuses goes on: the agent is found by its tag, also after a restart, and settles without losing work', async t => {
  for (const refusedKey of ['ref:vl-job_test','id:a1']) {
    const h=await harness(t), b=await h.create(), original=h.ctx.store.set;
    let faults=0;
    h.ctx.store.set=(key,value)=>{
      if(key===refusedKey && JSON.parse(value).id) { faults++; throw Error('disk full'); }
      original(key,value);
    };
    const s=await b.launch(h.spec,h.hooks); assert.equal(faults,1); assert.equal(s.ref.id,'a1');
    assert.ok(!(await h.entries()).some(x=>['stop','settle'].includes(x.args[1])),'the agent goes on with its work');
    // Another launcher knows only the tag of the job.
    h.ctx.store.set=original;
    const restarted=await plugin.create(h.config,h.ctx), found=await restarted.findByTag(h.spec.tag);
    assert.deepEqual([found?.id,found?.extra?.workspace,found?.extra?.base],['a1',s.ref.extra?.workspace,h.base]);
    const attached=await restarted.reattach(found!,h.hooks); assert.equal(attached.found,'live'); if(attached.found!=='live') throw Error();
    await attached.handle.settle('lost');
    const calls=await h.entries(), commands=calls.map(x=>x.args[1]);
    assert.ok(commands.indexOf('launch')<commands.indexOf('stop'));
    assert.ok(commands.indexOf('stop')<commands.indexOf('wait'));
    assert.ok(commands.indexOf('wait')<commands.indexOf('settle'));
    assert.ok(!calls.some(x=>x.args.includes('--force'))); assert.equal((await h.agents())[0].archived,true);
    const ws=join(h.ws,h.spec.jobId); await access(ws);
    assert.equal(await h.git('-C',ws,'rev-parse','HEAD'),h.base);
    assert.equal(await h.git('-C',ws,'branch','--show-current'),'launch/job_test');
    await assert.rejects(access(calls.find(x=>x.args[1]==='launch')!.messageFile!));
  }
});
for (const fault of ['only this note','the record of the session too','this note, and the launcher dies'] as const) for (const early of [true,false]) {
  // The launcher looks for a session that it could not record after 30 s, and a settle during the launch waits 20 s: the agent is ended behind the job.
  const behind=early && fault==='the record of the session too';
  test(`Paseo: the first turn has ended when the ledger refuses ${fault}: ${behind?'':'its text is posted once, and '}a settle ${early?'during':'after'} the launch ends the agent`, async t => {
    const p=await harness(t); await p.save();
    const h=await daemonHarness(t,{cfg:{backends:[{id:'paseo',module:'unused',config:{}}],projects:{repo:{repo_root:p.repo,base_ref:'main'}},
      policies:{default:{backends:['paseo'],permission_modes:['full-access'],projects:['repo'],max_sessions:3,max_open_sessions:5,launches_per_hour:30}}}});
    p.ctx.now=()=>new Date(h.clock.now()); p.ctx.sleep=(ms,signal)=>h.clock.sleep(ms,signal);
    const exec=p.ctx.exec, set=p.ctx.store.set; let refused=0, enter!:()=>void, go!:()=>void, heal=()=>{};
    const entered=new Promise<void>(r=>{ enter=r; }), released=new Promise<void>(r=>{ go=r; }); t.after(()=>go());
    p.ctx.store.set=(key,value)=>{ if(key.startsWith('id:') && !refused++) throw Error('disk full'); set(key,value); };
    p.ctx.exec=async(argv,opts)=>{
      const result=await exec(argv,opts);
      if(argv[0]==='fake-paseo-bridge' && argv[2]==='launch') { await p.change(s=>{ s.agents[0].status='idle'; s.reads=[['first result']]; }); enter(); await released; }
      return result;
    };
    const make=async(dies:boolean)=>{ const b=await plugin.create(p.config,p.ctx), start=b.launch.bind(b); if(dies) b.launch=async(...args)=>{ await start(...args); return new Promise(()=>{}); }; return new Map([['paseo',b]]); };
    await h.restart({backends:await make(fault==='this note, and the launcher dies')});
    const d=launchDelivery(h.clock.now(),{backend:'paseo',preset:'sol',permission_mode:'full-access'}), jobId=d.message.metadata['vecnet.job_id'] as string, thread=d.message.thread_id;
    const stop=message(thread,REQUESTER,'settle'); stop.message.metadata={'launch.control':'settle'};
    await h.push('delivery',d); await entered; if(early) await h.push('delivery',stop);
    if(fault==='the record of the session too') heal=failWrites(h,'UPDATE ON jobs',"json_extract(NEW.data, '$.sessionRef') IS NOT NULL");
    go(); await until(()=>refused>0,'the refused note');
    if(fault==='this note, and the launcher dies') { await p.quiet(20); await h.restart({backends:await make(false)}); }
    if(fault==='the record of the session too') { await until(()=>h.log.entries.some(e=>e.msg==='launch failed'),'the failed record'); await p.quiet(20); heal(); }
    const steps=async(done:()=>boolean|Promise<boolean>)=>{ for(const end=Date.now()+20_000; !await done() && Date.now()<end;) { h.clock.advance(250); await p.quiet(5); } };
    const over=()=>h.statuses(jobId).filter(s=>['succeeded','failed','cancelled'].includes(s.state));
    if(!early) { await steps(()=>h.replies(thread).length>0 || over().length>0); assert.equal((await p.agents())[0].archived,false,'the agent goes on'); await h.push('delivery',stop); }
    await steps(()=>over().length>0); await until(()=>h.inspect(l=>l.pendingOutbox(1,Number.MAX_SAFE_INTEGER)).length===0,'the posts');
    assert.deepEqual(over().map(s=>[s.state,(s.output as Record<string,unknown>).ended]),[['succeeded','settled']]); if(!behind) assert.deepEqual(h.replies(thread).map(r=>r.content.text),['first result']);
    await steps(async()=>(await p.agents())[0].archived && !h.inspect(l=>l.job(jobId)!.reattachPending));
    assert.deepEqual((await p.agents()).map(a=>a.archived),[true]); assert.equal(h.inspect(l=>l.job(jobId)!.reattachPending),false);
  });
}

test('activity treats an error-status agent as inactive after a failed turn and on reattach', async t => {
  const h=await harness(t), b=await h.create(), s=await b.launch(h.spec,h.hooks);
  const state=JSON.parse(await readFile(join(h.root,'state.json'),'utf8'));
  state.agents[0].status='error'; state.waits=[{agentId:'a1',status:'error',message:'failed'}];
  await writeFile(join(h.root,'state.json'),JSON.stringify(state));
  const failure=(await take(s,1))[0];
  assert.equal(failure.event.type,'turn_finished');
  if(failure.event.type!=='turn_finished') throw Error();
  assert.equal(failure.event.outcome,'failed'); assert.equal(s.state().kind,'idle');
  assert.equal((await s.activity()).turnRunning,false);
  const restarted=await plugin.create(h.config,h.ctx), attached=await restarted.reattach(s.ref,h.hooks);
  assert.equal(attached.found,'live'); if(attached.found!=='live') throw Error();
  assert.equal((await attached.handle.activity()).turnRunning,false);
  state.waits=[{agentId:'a1',status:'permission'}];
  await writeFile(join(h.root,'state.json'),JSON.stringify(state));
  await take(attached.handle,1);
  const activity=await attached.handle.activity();
  assert.equal(activity.turnRunning,false); assert.equal(activity.openApprovals,1);
  assert.deepEqual(activity.backgroundTasks,{known:0,observable:false});
  for (const status of ['running','unknown',undefined]) {
    state.agents[0].status=status; await writeFile(join(h.root,'state.json'),JSON.stringify(state));
    assert.equal((await attached.handle.activity()).turnRunning,true,'unknown states remain conservatively busy');
  }
});

test('failed turns with inactive error agents settle in every mode and retain dirty work without force', async t => {
  for (const mode of ['wrapup','requested','cancel','lost'] as const) {
    const h=await harness(t), b=await h.create(), launched=await b.launch(h.spec,h.hooks);
    const state=JSON.parse(await readFile(join(h.root,'state.json'),'utf8'));
    state.agents[0].status='error'; state.waits=[{agentId:'a1',status:'error',message:'agent a1 failed: broken'}];
    await writeFile(join(h.root,'state.json'),JSON.stringify(state));
    const attached=await b.reattach(launched.ref,h.hooks);
    assert.equal(attached.found,'live'); if(attached.found!=='live') throw Error();
    const s=attached.handle, failure=(await take(s,1))[0];
    assert.equal(failure.event.type,'turn_finished'); if(failure.event.type!=='turn_finished') throw Error();
    assert.equal(failure.event.outcome,'failed'); assert.equal(failure.event.finalText,'agent a1 failed: broken');
    assert.equal((await s.activity()).turnRunning,false);
    if(mode==='cancel') await s.interrupt('cancel');
    const ws=join(h.ws,h.spec.jobId); await writeFile(join(ws,'dirty'),'retained failed-turn work');
    const result=await s.settle(mode);
    assert.equal(result.branch,'launch/job_test'); assert.equal(result.headSha,h.base);
    assert.deepEqual(result.commits,[]); assert.equal(result.workspaceKept,true);
    assert.match(result.summary!,/uncommitted changes left in/);
    assert.equal(await readFile(join(ws,'dirty'),'utf8'),'retained failed-turn work');
    assert.equal(await h.git('-C',ws,'branch','--show-current'),'launch/job_test');
    assert.equal(s.state().kind,'ended');
    const calls=await h.entries(); assert.equal(calls.filter(x=>x.args[1]==='settle').length,1);
    assert.ok(!calls.some(x=>x.args.includes('--force')));
    const settled=JSON.parse(await readFile(join(h.root,'state.json'),'utf8')).agents[0];
    assert.equal(settled.status,'error','stop cannot turn an inactive error into idle'); assert.equal(settled.archived,true);
  }
});

test('settle accepts an error after stop only with fresh inactive directory evidence', async t => {
  for (const status of ['error','running','unknown',undefined]) {
    const h=await harness(t), b=await h.create(), s=await b.launch(h.spec,h.hooks), original=h.ctx.exec;
    h.ctx.exec=async(argv,opts)=>{
      // A wait failure alone is insufficient evidence that the agent is inactive.
      if(argv.includes('wait')) return {code:1,stdout:'',stderr:JSON.stringify({ok:false,error:'agent a1 failed: stopped in error'})};
      const result=await original(argv,opts);
      if(argv.includes('stop')) {
        const state=JSON.parse(await readFile(join(h.root,'state.json'),'utf8'));
        state.agents[0].status=status;
        await writeFile(join(h.root,'state.json'),JSON.stringify(state));
      }
      return result;
    };
    if(status==='error') {
      const result=await s.settle('requested'); assert.equal(result.workspaceKept,true);
    } else await assert.rejects(s.settle('requested'),/paseo_settle_not_idle/);
    const calls=await h.entries();
    assert.equal(calls.filter(x=>x.args[1]==='settle').length,status==='error'?1:0);
    assert.ok(!calls.some(x=>x.args.includes('--force'))); await access(join(h.ws,h.spec.jobId));
  }
});

test('failed-launch cleanup settles an inactive error agent without force and preserves its workspace', async t => {
  const h=await harness(t); h.state.launch={agent_id:'a1',preset:'cursor-auto-fallback',mode:'auto_accept'};
  const b=await h.create(), original=h.ctx.exec;
  h.ctx.exec=async(argv,opts)=>{
    const result=await original(argv,opts);
    if(argv.includes('launch')) {
      const state=JSON.parse(await readFile(join(h.root,'state.json'),'utf8'));
      state.agents[0].status='error'; await writeFile(join(h.root,'state.json'),JSON.stringify(state));
    }
    return result;
  };
  await assert.rejects(b.launch(h.spec,h.hooks),/preset_changed/);
  const calls=await h.entries(); assert.equal(calls.filter(x=>x.args[1]==='settle').length,1);
  assert.ok(!calls.some(x=>x.args.includes('--force')));
  const state=JSON.parse(await readFile(join(h.root,'state.json'),'utf8'));
  assert.equal(state.agents[0].archived,true); assert.equal(state.agents[0].status,'error');
  const ws=join(h.ws,h.spec.jobId); await access(ws);
  assert.equal(await h.git('-C',ws,'rev-parse','HEAD'),h.base);
  assert.equal(await h.git('-C',ws,'branch','--show-current'),'launch/job_test');
  await assert.rejects(access(calls.find(x=>x.args[1]==='launch')!.messageFile!));
});

test('inactive error settlement keeps the bridge final guard against an agent becoming active', async t => {
  const h=await harness(t), b=await h.create(), s=await b.launch(h.spec,h.hooks), original=h.ctx.exec;
  const state=JSON.parse(await readFile(join(h.root,'state.json'),'utf8'));
  state.agents[0].status='error'; await writeFile(join(h.root,'state.json'),JSON.stringify(state));
  h.ctx.exec=async(argv,opts)=>{
    if(argv.includes('settle')) {
      const latest=JSON.parse(await readFile(join(h.root,'state.json'),'utf8'));
      latest.agents[0].status='running'; await writeFile(join(h.root,'state.json'),JSON.stringify(latest));
    }
    return original(argv,opts);
  };
  await assert.rejects(s.settle('requested'),/paseo_settle_failed/);
  const latest=JSON.parse(await readFile(join(h.root,'state.json'),'utf8'));
  assert.equal(latest.agents[0].archived,false);
  assert.ok(!(await h.entries()).some(x=>x.args.includes('--force'))); await access(join(h.ws,h.spec.jobId));
});

test('two turns that end with identical text after separate sends both finish, and replay keeps the second turn id', async t => {
  const h=await harness(t); h.state.waits=[{status:'idle'},{status:'idle'}]; h.state.reads=[['[User] first','Done'],['[User] second','Done']];
  const b=await h.create(), s=await b.launch(h.spec,h.hooks);
  const first=(await take(s,1))[0];
  await s.send({items:[{deliveryId:'d2',messageId:'d2',from:'peer',text:'next',attachments:[]}]},'start');
  const second=(await take(s,1,first.cursor))[0];
  for (const row of [first,second]) { assert.equal(row.event.type,'turn_finished'); if(row.event.type!=='turn_finished') throw Error(); assert.equal(row.event.outcome,'completed'); assert.equal(row.event.finalText,'Done'); }
  assert.notEqual('turnId' in second.event && second.event.turnId,'turnId' in first.event && first.event.turnId);
  // A restart replays the same turn from the saved cursor with the same id.
  h.state.agents=[{id:s.ref.id,name:h.spec.tag,status:'idle',archived:false}]; h.state.waits=[{status:'idle'}]; h.state.reads=[['[User] second','Done']]; await h.save();
  const attached=await (await plugin.create(h.config,h.ctx)).reattach(s.ref,h.hooks); assert.equal(attached.found,'live'); if(attached.found!=='live') throw Error();
  const replay=(await take(attached.handle,1,first.cursor))[0];
  assert.equal('turnId' in replay.event && replay.event.turnId,'turnId' in second.event && second.event.turnId);
});
test('a launch that returned agent_id null leaves a worktree cleanupWorkspace can reclaim by the job tag alone', async t => {
  const h=await harness(t); h.state.launch={agent_id:null,preset:'sol',mode:'full-access'}; const b=await h.create();
  await assert.rejects(b.launch(h.spec,h.hooks),/launch_failed/);
  const ws=join(h.ws,h.spec.jobId); await access(ws);
  assert.deepEqual(await b.cleanupWorkspace!({backend:'paseo',host:'test-host',id:'',extra:{tag:h.spec.tag}}),{removed:true});
  await assert.rejects(access(ws)); assert.equal(await h.git('rev-parse','launch/job_test'),h.base);
  assert.deepEqual(await b.cleanupWorkspace!({backend:'paseo',host:'test-host',id:'',extra:{tag:'vl-job_other'}}),{removed:false,reason:'missing_workspace_metadata'});
});

test('launch through a configured root alias stores canonical provenance and preserves the prior bridge context', async t => {
  const h=await harness(t), alias=join(h.root,'configured-root');
  await symlink(h.ws,alias); h.config.workspace_root=alias;
  const root=await realpath(h.ws), workspace=join(root,h.spec.jobId);
  assert.equal(await realpath(alias),root); assert.notEqual(alias,root);
  const b=await h.create(), s=await b.launch(h.spec,h.hooks); await h.ended();
  assert.equal(h.config.workspace_root,alias,'canonical provenance does not rewrite the trusted configuration');
  assert.equal(s.ref.extra?.workspace,workspace);
  for(const key of [`ref:${h.spec.tag}`,`id:${s.ref.id}`]) assert.deepEqual(JSON.parse(h.saved.get(key)!),s.ref);
  const launch=(await h.entries()).find(x=>x.args[1]==='launch')!;
  assert.equal(launch.args[launch.args.indexOf('--cwd')+1],workspace);
  assert.equal(launch.cwd,process.cwd(),'the bridge keeps its prior execution context; --cwd selects the agent workspace');
  const add=h.calls.find(x=>x.argv[0]==='git' && x.argv.includes('worktree') && x.argv.includes('add'))!;
  assert.equal(add.argv.at(-2),workspace,'real Git creates the canonical path saved in the ref');
  await access(join(alias,h.spec.jobId,'file'));
  assert.deepEqual(await b.cleanupWorkspace!(s.ref),{removed:true});
  await assert.rejects(access(workspace)); assert.equal(await h.git('rev-parse','launch/job_test'),h.base);
});

test('cleanup through a configured root alias still refuses distinct roots, junction escapes, dirty trees, missing branches and other worktrees', async t => {
  const h=await harness(t), alias=join(h.root,'configured-root');
  await symlink(h.ws,alias); h.config.workspace_root=alias;
  const b=await h.create(), s=await b.launch(h.spec,h.hooks), workspace=await realpath(join(h.ws,h.spec.jobId)); await h.ended();
  const clean=b.cleanupWorkspace!.bind(b);
  const distinct=join(h.root,'ws-other'), foreign=join(distinct,h.spec.jobId);
  await mkdir(foreign,{recursive:true}); await writeFile(join(foreign,'keep'),'unrelated work');
  assert.deepEqual(await clean({...s.ref,extra:{...s.ref.extra,workspace:await realpath(foreign)}}),{removed:false,reason:'outside_workspace_root'});
  const escape=join(h.ws,'escape'); await symlink(distinct,escape);
  assert.deepEqual(await clean({...s.ref,extra:{...s.ref.extra,workspace:join(escape,h.spec.jobId)}}),{removed:false,reason:'outside_workspace_root'});
  // Configured root resolution does not authorize arbitrary aliases in refs,
  // even an alias of this same owned workspace beneath the configured root.
  const insideAlias=join(h.ws,'owned-alias'); await symlink(workspace,insideAlias);
  for(const path of [join(alias,h.spec.jobId),insideAlias]) {
    assert.deepEqual(await clean({...s.ref,extra:{...s.ref.extra,workspace:path}}),{removed:false,reason:'outside_workspace_root'});
  }
  await access(join(workspace,'file')); assert.equal(await readFile(join(foreign,'keep'),'utf8'),'unrelated work');
  await writeFile(join(workspace,'dirty'),'owned dirty work');
  assert.deepEqual(await clean(s.ref),{removed:false,reason:'dirty_workspace'});
  assert.equal(await readFile(join(workspace,'dirty'),'utf8'),'owned dirty work'); await rm(join(workspace,'dirty'));
  assert.deepEqual(await clean({...s.ref,extra:{...s.ref.extra,branch:'launch/missing'}}),{removed:false,reason:'branch_mismatch'});
  const elsewhere=join(h.root,'elsewhere'); await h.git('worktree','add','--force',elsewhere,'launch/job_test');
  assert.deepEqual(await clean(s.ref),{removed:false,reason:'branch_checked_out_elsewhere'});
  await access(workspace); await access(elsewhere);
  await h.git('worktree','remove',elsewhere);
  await rm(alias); await symlink(distinct,alias);
  assert.deepEqual(await clean(s.ref),{removed:false,reason:'outside_workspace_root'},'retargeting the configured alias cannot authorize the old workspace');
  await access(workspace); await rm(alias); await symlink(h.ws,alias);
  assert.deepEqual(await clean(s.ref),{removed:true});
  assert.equal(await readFile(join(foreign,'keep'),'utf8'),'unrelated work');
});

test('a failed launch through a configured root alias preserves canonical provenance for exact job-tag cleanup only', async t => {
  const h=await harness(t), alias=join(h.root,'configured-root');
  await symlink(h.ws,alias); h.config.workspace_root=alias;
  h.state.launch={agent_id:null,preset:'sol',mode:'full-access'};
  const workspace=join(await realpath(h.ws),h.spec.jobId), b=await h.create();
  await assert.rejects(b.launch(h.spec,h.hooks),/launch_failed/);
  const stored=JSON.parse(h.saved.get(`ref:${h.spec.tag}`)!);
  assert.equal(stored.extra.workspace,workspace); assert.equal(stored.id,'');
  const launch=(await h.entries()).find(x=>x.args[1]==='launch')!;
  assert.equal(launch.args[launch.args.indexOf('--cwd')+1],workspace); assert.equal(launch.cwd,process.cwd());
  const ref={backend:'paseo',host:'test-host',id:''};
  for(const tag of ['vl-job_other',h.spec.tag+'_other',h.spec.tag.slice(0,-1)]) {
    assert.deepEqual(await b.cleanupWorkspace!({...ref,extra:{tag}}),{removed:false,reason:'missing_workspace_metadata'});
    await access(workspace);
  }
  assert.deepEqual(await b.cleanupWorkspace!({...ref,extra:{tag:h.spec.tag}}),{removed:true});
  await assert.rejects(access(workspace)); assert.equal(await h.git('rev-parse','launch/job_test'),h.base);
});

test('launch creates a missing configured root before resolving canonical workspace provenance', async t => {
  const h=await harness(t); await rm(h.ws,{recursive:true});
  const b=await h.create(), s=await b.launch(h.spec,h.hooks), workspace=join(await realpath(h.ws),h.spec.jobId); await h.ended();
  assert.equal(s.ref.extra?.workspace,workspace);
  assert.equal((await h.entries()).find(x=>x.args[1]==='launch')!.cwd,process.cwd());
  assert.deepEqual(await b.cleanupWorkspace!(s.ref),{removed:true});
});


for (const kind of ['relative', 'PATH'] as const) test(`launch preserves real ${kind} bridge executable resolution and its prior context`, async t => {
  const h=await harness(t), runDir=join(h.root,'run'), binDir=join(h.root,'bin');
  await mkdir(runDir); await mkdir(binDir);
  const priorContext=await realpath(runDir);
  const executable=nodeCommand(join(binDir,'paseo-bridge'), `import(${JSON.stringify(new URL('../fixtures/fake-paseo-bridge.mjs', import.meta.url).href)});`);
  h.config.bridge_bin=kind==='relative' ? '../bin/'+basename(executable) : basename(executable);
  const originalExec=h.ctx.exec;
  // Use the production invocation adapter and a real executable, without the
  // harness's absolute-Node bridge substitution or changing the test process cwd.
  h.ctx.exec=async (argv,opts) => {
    if (argv[0]==='git' || argv[0]==='systemctl') return originalExec(argv,opts);
    assert.equal(argv[0],h.config.bridge_bin);
    const cwd=opts.cwd ?? priorContext;
    const env={...process.env, FAKE_PASEO_STATE:join(h.root,'state.json'), FAKE_PASEO_LOG:join(h.root,'log.jsonl'), ...opts.env,
      PATH:binDir+delimiter+(envValue(process.env,'PATH') ?? '')};
    const command=commandInvocation(argv,env,cwd);
    return new Promise((resolve,reject) => {
      const child=spawn(command.file,command.args,{env,...command,cwd,signal:opts.signal,timeout:opts.timeoutMs,windowsHide:true});
      let stdout='', stderr='';
      child.stdout.on('data',x=>stdout+=x); child.stderr.on('data',x=>stderr+=x);
      child.on('error',error=>{
        t.diagnostic(`bridge=${kind} operation=${argv[2]} errno=${(error as NodeJS.ErrnoException).code ?? 'unknown'} stdoutBytes=${Buffer.byteLength(stdout)} stderrBytes=${Buffer.byteLength(stderr)}`);
        reject(new Error('test bridge spawn failed'));
      });
      child.on('close',code=>resolve({code:code ?? 1,stdout,stderr}));
      child.stdin.end(opts.stdin ?? '');
    });
  };
  const b=await h.create();
  assert.ok((await b.capabilities()).presets.some(p=>p.id==='sol'),'configured executable works before launch');
  assert.equal((await b.health()).ok,true,'doctor resolves the sibling executable from the configured root');
  const s=await b.launch(h.spec,h.hooks), workspace=await realpath(join(h.ws,h.spec.jobId));
  const launch=(await h.entries()).find(x=>x.args[1]==='launch')!;
  assert.equal(launch.cwd,priorContext,'launch retains the bridge execution context');
  assert.equal(launch.args[launch.args.indexOf('--cwd')+1],workspace);
  assert.equal(s.ref.extra?.workspace,workspace);
  for(const key of [`ref:${h.spec.tag}`,`id:${s.ref.id}`]) assert.deepEqual(JSON.parse(h.saved.get(key)!),s.ref);
  assert.equal(await h.git('-C',workspace,'branch','--show-current'),'launch/job_test');
  assert.equal(await h.git('-C',workspace,'rev-parse','HEAD'),h.base);
  await s.settle('requested');
  assert.deepEqual(await b.cleanupWorkspace!(s.ref),{removed:true});
  await assert.rejects(access(workspace)); await assert.rejects(access(launch.messageFile!));
});

for (const how of ['cancel', 'settle'] as const) for (const stopKind of ['crash', 'stop'] as const) {
  test(`paseo launch ended by ${how} during paseo launch, then launcher ${stopKind === 'crash' ? 'crashes' : 'stops'}: restarted launcher settles late agent even after an empty look`, async t => {
    const p = await harness(t);
    const execOrig = p.ctx.exec;
    let inLaunch!: () => void, releaseLaunch!: () => void, b1Dead = false;
    let launchTitle = '', launchCwd = '';
    const launchEntered = new Promise<void>(r => { inLaunch = r; });
    const launchRelease = new Promise<void>(r => { releaseLaunch = r; });
    t.after(() => { b1Dead = true; releaseLaunch(); });
    const h = await daemonHarness(t, { cfg: {
      backends: [{ id: 'paseo', module: 'unused', config: {} }],
      projects: { repo: { repo_root: p.repo, base_ref: 'main' } },
      policies: { default: { backends: ['paseo'], permission_modes: ['full-access'], projects: ['repo'], max_sessions: 3, max_open_sessions: 5, launches_per_hour: 30 } },
    } });
    p.ctx.now = () => new Date(h.clock.now());
    p.ctx.sleep = (ms, signal) => h.clock.sleep(ms, signal);
    const dead = () => { throw new Error('killed'); };
    const ctx1: PluginContext = {
      ...p.ctx,
      store: {
        get: k => b1Dead ? dead() : p.saved.get(k),
        set: (k, v) => { if (b1Dead) dead(); p.saved.set(k, v); },
        delete: k => { if (b1Dead) dead(); p.saved.delete(k); },
        keys: (pref = '') => b1Dead ? dead() : [...p.saved.keys()].filter(k => k.startsWith(pref)),
      },
      exec: async (argv, opts) => {
        if (b1Dead) dead();
        if (argv[0] === 'fake-paseo-bridge' && argv[2] === 'launch') {
          launchTitle = argv[argv.indexOf('--title') + 1];
          launchCwd = argv[argv.indexOf('--cwd') + 1];
          inLaunch();
          await launchRelease;
          dead();
        }
        return execOrig(argv, opts);
      },
    };
    await p.save();
    await h.restart({ backends: new Map([['paseo', await plugin.create(p.config, ctx1)]]) });
    const d = launchDelivery(h.clock.now(), { backend: 'paseo', preset: 'sol', permission_mode: 'full-access' });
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
    }, 'paseo job ended during paseo launch');
    assert.equal(h.inspect(l => l.job(jobId)!.sessionRef), null);
    assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), true);
    // Pre-launch provenance saved with empty id before the kill.
    assert.equal(JSON.parse(p.saved.get(`ref:vl-${jobId}`)!).id, '');
    if (stopKind === 'stop') await h.daemon.stop();
    // Kill the first launcher completely: no code of the first half may run after this point.
    b1Dead = true;
    h.daemon.crash();
    releaseLaunch();
    await p.quiet(30);
    await h.restart({ backends: new Map([['paseo', await plugin.create(p.config, p.ctx)]]) });
    h.clock.advance(30_000); await p.quiet(60);
    assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), true, 'mark kept after first empty look');
    // Now the remote Paseo daemon finishes creating the agent (no first-launcher code runs).
    await p.change(s => { s.agents.push({ id: 'ag-late-1', name: launchTitle, cwd: launchCwd, status: 'running', archived: false }); });
    for (let n = 0; n < 10 && h.inspect(l => l.job(jobId)!.reattachPending); n++) { h.clock.advance(30_000); await p.quiet(80); }
    assert.equal((await p.agents())[0]?.archived, true, 'paseo agent settled after restart');
    assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), false, 'mark cleared once settled');
    assert.equal(JSON.parse(p.saved.get(`ref:vl-${jobId}`)!).id, 'ag-late-1', 'merged ref saved under tag');
    assert.equal(JSON.parse(p.saved.get('id:ag-late-1')!).id, 'ag-late-1', 'merged ref saved under id');
  });
}

test('paseo cancel during failing paseo launch with late agent settles the discovered agent without clobbering ref.id', async t => {
  const p = await harness(t);
  const execOrig = p.ctx.exec;
  let inLaunch!: () => void, releaseLaunch!: () => void, lsLooks = 0;
  let delayedAgent: { id: string; name: string; cwd: string; status: string; archived: boolean } | undefined;
  const launchEntered = new Promise<void>(r => { inLaunch = r; });
  const launchRelease = new Promise<void>(r => { releaseLaunch = r; });
  t.after(() => releaseLaunch());
  const h = await daemonHarness(t, { cfg: {
    backends: [{ id: 'paseo', module: 'unused', config: {} }],
    projects: { repo: { repo_root: p.repo, base_ref: 'main' } },
    policies: { default: { backends: ['paseo'], permission_modes: ['full-access'], projects: ['repo'], max_sessions: 3, max_open_sessions: 5, launches_per_hour: 30 } },
  } });
  p.ctx.now = () => new Date(h.clock.now());
  p.ctx.sleep = (ms, signal) => h.clock.sleep(ms, signal);
  p.ctx.exec = async (argv, opts) => {
    if (argv[0] === 'fake-paseo-bridge' && argv[2] === 'launch') {
      delayedAgent = { id: 'ag-delayed-1', name: argv[argv.indexOf('--title') + 1], cwd: argv[argv.indexOf('--cwd') + 1], status: 'running', archived: false };
      inLaunch();
      await launchRelease;
      return { code: 1, stdout: JSON.stringify({ ok: false }), stderr: 'launch failed' };
    }
    if (argv[0] === 'fake-paseo-bridge' && argv[2] === 'ls' && delayedAgent) {
      if (++lsLooks >= 2) {
        const agent = delayedAgent; delayedAgent = undefined; await p.change(s => { s.agents.push(agent); });
      }
    }
    return execOrig(argv, opts);
  };
  await h.restart({ backends: new Map([['paseo', await p.create()]]) });
  const d = launchDelivery(h.clock.now(), { backend: 'paseo', preset: 'sol', permission_mode: 'full-access' });
  const jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id;
  await h.push('delivery', d);
  await launchEntered;
  const ctrl = message(thread, REQUESTER, 'cancel');
  Object.assign(ctrl.message, { kind: 'job_status', job_status: { job_id: jobId, sequence: 1, state: 'cancelled' } });
  await h.push('delivery', ctrl);
  await until(() => h.statuses(jobId).some(s => s.state === 'cancelled'), 'cancelled during failing paseo launch');
  releaseLaunch();
  for (let n = 0; n < 20 && h.inspect(l => l.job(jobId)!.reattachPending); n++) { h.clock.advance(10_000); await p.quiet(40); }
  assert.equal((await p.agents())[0]?.archived, true, 'late agent discovered by recoverFailedLaunch must be archived');
  assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), false, 'mark cleared once settled');
  assert.equal(JSON.parse(p.saved.get(`ref:vl-${jobId}`)!).id, 'ag-delayed-1', 'merged ref saved under tag');
  assert.equal(JSON.parse(p.saved.get('id:ag-delayed-1')!).id, 'ag-delayed-1', 'merged ref saved under id');
});

for (const how of ['cancel', 'settle'] as const) {
  test(`paseo launch ended by ${how} during git worktree add aborts git, never calls paseo launch, and clears pending mark`, async t => {
    const p = await harness(t);
    const execOrig = p.ctx.exec;
    let inWt!: () => void, wtAborted = false;
    const wtEntered = new Promise<void>(r => { inWt = r; });
    p.ctx.exec = async (argv, opts) => {
      if (argv[0] === 'git' && argv.includes('worktree')) {
        inWt();
        return new Promise((_res, rej) => {
          if (opts.signal?.aborted) { wtAborted = true; rej(new Error('aborted')); return; }
          opts.signal?.addEventListener('abort', () => { wtAborted = true; rej(new Error('aborted')); }, { once: true });
        });
      }
      return execOrig(argv, opts);
    };
    const h = await daemonHarness(t, { cfg: {
      backends: [{ id: 'paseo', module: 'unused', config: {} }],
      projects: { repo: { repo_root: p.repo, base_ref: 'main' } },
      policies: { default: { backends: ['paseo'], permission_modes: ['full-access'], projects: ['repo'], max_sessions: 3, max_open_sessions: 5, launches_per_hour: 30 } },
    } });
    p.ctx.now = () => new Date(h.clock.now());
    p.ctx.sleep = (ms, signal) => h.clock.sleep(ms, signal);
    await h.restart({ backends: new Map([['paseo', await p.create()]]) });
    const d = launchDelivery(h.clock.now(), { backend: 'paseo', preset: 'sol', permission_mode: 'full-access' });
    const jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id;
    await h.push('delivery', d);
    await wtEntered;
    const ctrl = message(thread, REQUESTER, how);
    if (how === 'settle') ctrl.message.metadata = { 'launch.control': 'settle' };
    else Object.assign(ctrl.message, { kind: 'job_status', job_status: { job_id: jobId, sequence: 1, state: 'cancelled' } });
    await h.push('delivery', ctrl);
    const wanted = how === 'cancel' ? 'cancelled' : 'succeeded';
    await until(() => h.statuses(jobId).some(s => s.state === wanted), 'paseo job ended during worktree add');
    await until(() => wtAborted, 'git worktree add aborted by launch signal');
    await until(() => !h.inspect(l => l.job(jobId)!.reattachPending), 'pending mark cleared once backend confirms no session');
    await p.quiet(60);
    assert.equal((await p.entries()).filter(e => e.args[1] === 'launch').length, 0, 'no paseo launch behind recorded end');
  });

  test(`paseo launch ended by ${how} while paseo launch is in flight does not abort the bridge, waits for agent_id, and settles the agent`, async t => {
    const p = await harness(t);
    const execOrig = p.ctx.exec;
    let inLaunch!: () => void, releaseLaunch!: () => void, launchSawSignal = false;
    const launchEntered = new Promise<void>(r => { inLaunch = r; });
    const launchRelease = new Promise<void>(r => { releaseLaunch = r; });
    p.ctx.exec = async (argv, opts) => {
      if (argv[0] === 'fake-paseo-bridge' && argv[2] === 'launch') {
        if (opts.signal) launchSawSignal = true;
        inLaunch();
        await launchRelease;
      }
      return execOrig(argv, opts);
    };
    const h = await daemonHarness(t, { cfg: {
      backends: [{ id: 'paseo', module: 'unused', config: {} }],
      projects: { repo: { repo_root: p.repo, base_ref: 'main' } },
      policies: { default: { backends: ['paseo'], permission_modes: ['full-access'], projects: ['repo'], max_sessions: 3, max_open_sessions: 5, launches_per_hour: 30 } },
    } });
    p.ctx.now = () => new Date(h.clock.now());
    p.ctx.sleep = (ms, signal) => h.clock.sleep(ms, signal);
    await h.restart({ backends: new Map([['paseo', await p.create()]]) });
    const d = launchDelivery(h.clock.now(), { backend: 'paseo', preset: 'sol', permission_mode: 'full-access' });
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
    }, 'paseo job ended during paseo launch');
    releaseLaunch();
    await until(() => !h.inspect(l => l.job(jobId)!.reattachPending), 'late handle settled and mark cleared');
    assert.equal(launchSawSignal, false, 'paseo launch must not receive abort signal');
    const state = JSON.parse(await readFile(join(p.root, 'state.json'), 'utf8')) as { agents: Array<{ id: string; archived: boolean }> };
    assert.equal(state.agents[0]?.archived, true, 'paseo agent settled with returned agent_id');
  });
}

test('paseo settle during paseo launch + crash during 20s wait ends soon on first empty look, keeps pending mark, and archives late agent', async t => {
  const p = await harness(t);
  const execOrig = p.ctx.exec;
  let inLaunch!: () => void, releaseLaunch!: () => void, b1Dead = false;
  let launchTitle = '', launchCwd = '';
  const launchEntered = new Promise<void>(r => { inLaunch = r; });
  const launchRelease = new Promise<void>(r => { releaseLaunch = r; });
  t.after(() => { b1Dead = true; releaseLaunch(); });
  const h = await daemonHarness(t, { cfg: {
    backends: [{ id: 'paseo', module: 'unused', config: {} }],
    projects: { repo: { repo_root: p.repo, base_ref: 'main' } },
    policies: { default: { backends: ['paseo'], permission_modes: ['full-access'], projects: ['repo'], max_sessions: 3, max_open_sessions: 5, launches_per_hour: 30 } },
  } });
  p.ctx.now = () => new Date(h.clock.now());
  p.ctx.sleep = (ms, signal) => h.clock.sleep(ms, signal);
  const dead = () => { throw new Error('killed'); };
  const ctx1: PluginContext = {
    ...p.ctx,
    store: { get: k => b1Dead ? dead() : p.saved.get(k), set: (k, v) => { if (b1Dead) dead(); p.saved.set(k, v); }, delete: k => { if (b1Dead) dead(); p.saved.delete(k); }, keys: (pref = '') => b1Dead ? dead() : [...p.saved.keys()].filter(k => k.startsWith(pref)) },
    exec: async (argv, opts) => {
      if (b1Dead) dead();
      if (argv[0] === 'fake-paseo-bridge' && argv[2] === 'launch') {
        launchTitle = argv[argv.indexOf('--title') + 1];
        launchCwd = argv[argv.indexOf('--cwd') + 1];
        inLaunch(); await launchRelease; dead();
      }
      return execOrig(argv, opts);
    },
  };
  await p.save();
  await h.restart({ backends: new Map([['paseo', await plugin.create(p.config, ctx1)]]) });
  const d = launchDelivery(h.clock.now(), { backend: 'paseo', preset: 'sol', permission_mode: 'full-access' });
  const jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id;
  await h.push('delivery', d); await launchEntered;
  const ctrl = message(thread, REQUESTER, 'settle');
  ctrl.message.metadata = { 'launch.control': 'settle' };
  await h.push('delivery', ctrl); await p.quiet(40);
  assert.equal(h.inspect(l => l.job(jobId)!.state), 'launching');
  b1Dead = true; h.daemon.crash(); releaseLaunch(); await p.quiet(30);
  await h.restart({ backends: new Map([['paseo', await plugin.create(p.config, p.ctx)]]) });
  await until(() => h.statuses(jobId).some(s => ['succeeded', 'failed', 'cancelled'].includes(s.state)), 'the result soon after the restart');
  const terminals = h.statuses(jobId).filter(s => ['succeeded', 'failed', 'cancelled'].includes(s.state));
  assert.deepEqual(terminals.map(s => s.state), ['succeeded'], 'requester gets one result soon');
  assert.equal((terminals[0].output as Record<string, unknown>).ended, 'settled');
  assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), true, 'pending mark stays as miss 1');
  await p.change(s => { s.agents.push({ id: 'ag-late-f2b', name: launchTitle, cwd: launchCwd, status: 'running', archived: false }); });
  for (let n = 0; n < 10 && h.inspect(l => l.job(jobId)!.reattachPending); n++) { h.clock.advance(30_000); await p.quiet(60); }
  assert.equal((await p.agents())[0]?.archived, true, 'late Paseo agent archived');
  assert.equal(h.inspect(l => l.job(jobId)!.reattachPending), false);
});

for (const stage of ['preset', 'route'] as const) {
  test(`paseo launch passes abort signal into capabilities (${stage}) and aborts cleanly on cancel`, async t => {
    const p = await harness(t);
    if (stage === 'route') Object.assign(p.config.presets.sol, { route: { base_url: 'http://127.0.0.1:9' } });
    const execOrig = p.ctx.exec;
    let inStage!: () => void, stageAborted = false, sawSignal = false, inLaunch = false, release: (() => void) | undefined;
    const stageEntered = new Promise<void>(r => { inStage = r; });
    t.after(() => release?.());
    const h = await daemonHarness(t, { cfg: {
      backends: [{ id: 'paseo', module: 'unused', config: {} }],
      projects: { repo: { repo_root: p.repo, base_ref: 'main' } },
      policies: { default: { backends: ['paseo'], permission_modes: ['full-access'], projects: ['repo'], max_sessions: 3, max_open_sessions: 5, launches_per_hour: 30 } },
    } });
    p.ctx.now = () => new Date(h.clock.now());
    p.ctx.sleep = (ms, signal) => h.clock.sleep(ms, signal);
    if (stage === 'preset') {
      p.ctx.exec = async (argv, opts) => {
        if (inLaunch && argv[0] === 'fake-paseo-bridge' && argv[2] === 'preset') {
          inLaunch = false;
          sawSignal = opts.signal !== undefined;
          inStage();
          return new Promise((_res, rej) => {
            release = () => rej(new Error('cleanup'));
            if (opts.signal?.aborted) { stageAborted = true; rej(new Error('aborted')); return; }
            opts.signal?.addEventListener('abort', () => { stageAborted = true; rej(new Error('aborted')); }, { once: true });
          });
        }
        return execOrig(argv, opts);
      };
    } else {
      p.ctx.checkRoute = async (_route, signal) => {
        if (inLaunch) {
          inLaunch = false;
          sawSignal = signal !== undefined;
          inStage();
          // createRouteChecks() answers an aborted check, it does not throw.
          return new Promise(res => {
            const aborted = () => { stageAborted = true; res({ ok: false, models: [], detail: 'aborted' }); };
            release = aborted;
            if (signal?.aborted) aborted(); else signal?.addEventListener('abort', aborted, { once: true });
          });
        }
        return { ok: true, models: ['gpt'] };
      };
    }
    const b = await p.create();
    const origLaunch = b.launch.bind(b);
    b.launch = (spec, hooks, signal) => { inLaunch = true; return origLaunch(spec, hooks, signal); };
    await h.restart({ backends: new Map([['paseo', b]]) });
    const d = launchDelivery(h.clock.now(), { backend: 'paseo', preset: 'sol', permission_mode: 'full-access' });
    const jobId = d.message.metadata['vecnet.job_id'] as string, thread = d.message.thread_id;
    await h.push('delivery', d); await stageEntered;
    const ctrl = message(thread, REQUESTER, 'cancel');
    Object.assign(ctrl.message, { kind: 'job_status', job_status: { job_id: jobId, sequence: 1, state: 'cancelled' } });
    await h.push('delivery', ctrl);
    await until(() => h.statuses(jobId).some(s => s.state === 'cancelled'), 'cancelled during capabilities');
    assert.equal(sawSignal, true, `capabilities(${stage}) must receive launch abort signal`);
    await until(() => stageAborted, `${stage} call aborted by signal`);
    await until(() => !h.inspect(l => l.job(jobId)!.reattachPending), 'pending mark cleared via LaunchAborted');
    assert.equal(h.inspect(l => l.kv('launch-failure').get(jobId)), undefined, 'no launch-failure fence written');
    assert.equal((await p.entries()).filter(e => e.args[1] === 'launch').length, 0, 'no paseo launch sent');
  });
}

test('Windows .cmd bridge refusal rolls back Paseo send keys atomically and refuses line breaks and oversized inputs without marking them sent', async t => {
  const h=await harness(t), binDir=join(h.root,'win-bin'), shim=join(binDir,'paseo-bridge.cmd');
  await mkdir(binDir); await writeFile(shim,'@echo off\r\n');
  const b=await h.create(), s=await b.launch(h.spec,h.hooks);
  h.config.bridge_bin=shim;
  let txDepth=0; const txCounts:number[]=[];
  const baseStore=h.ctx.store;
  h.ctx.store={
    ...baseStore,
    tx<T>(fn:()=>T):T {
      txDepth++;
      try { const res=fn(); txCounts.push(txDepth); return res; }
      finally { txDepth--; }
    },
    set(k,v) { assert.ok(!k.startsWith('batch:') && !k.startsWith('delivery:') || txDepth>0,'send keys must be written inside a transaction'); baseStore.set(k,v); },
    delete(k) { assert.ok(!k.startsWith('batch:') && !k.startsWith('delivery:') || txDepth>0,'send keys must be rolled back inside a transaction'); baseStore.delete(k); },
  };
  let spawned=0;
  const originalExec=h.ctx.exec;
  h.ctx.exec=async(argv,opts)=>{
    if(argv[0]===shim) {
      const platform=Object.getOwnPropertyDescriptor(process,'platform')!;
      Object.defineProperty(process,'platform',{...platform,value:'win32'});
      try { commandInvocation(argv,{PATH:binDir,PATHEXT:'.COM;.EXE;.BAT;.CMD',SystemRoot:'C:\\Windows'},h.root); }
      finally { Object.defineProperty(process,'platform',platform); }
      spawned++;
      return originalExec(['fake-paseo-bridge',...argv.slice(1)],opts);
    }
    return originalExec(argv,opts);
  };
  const item=(id:string,text:string)=>({deliveryId:id,messageId:`msg_${id}`,from:'peer_1',text,attachments:[]});
  // A single text with a line break is refused before start, keys are rolled back, and a retry does not count as sent.
  const multiline={items:[item('d_nl','first secret line\nsecond line')]};
  for (let attempt=0;attempt<2;attempt++) {
    await assert.rejects(s.send(multiline,'start'),(error:unknown)=>{
      assert.ok(error instanceof Error);
      assert.equal(error.message,'input_line_break_unsupported');
      assert.ok(error.cause instanceof CommandRefusedError && error.cause.reason==='line_break');
      assert.match(error.cause.message,/paseo-bridge\.cmd is a batch file.*line break.*Use a native \.exe/);
      assert.ok(!error.cause.message.includes('secret'));
      return true;
    });
  }
  assert.equal(spawned,0,'no bridge process may start on a refused send');
  assert.equal(h.saved.get(`delivery:${h.spec.tag}:d_nl`),undefined,'delivery key must be rolled back');
  assert.equal([...h.saved.keys()].filter(k=>k.startsWith(`batch:${h.spec.tag}:`)).length,0,'batch key must be rolled back');

  // A batch of two single-line texts fails with line_break when joined by empty lines; keys are rolled back so sending each alone really dispatches.
  const one=item('d_one','hello one'), two=item('d_two','hello two');
  await assert.rejects(s.send({items:[one,two]},'start'),{message:'input_line_break_unsupported'});
  assert.equal(spawned,0);
  assert.equal(h.saved.get(`delivery:${h.spec.tag}:d_one`),undefined);
  assert.equal(h.saved.get(`delivery:${h.spec.tag}:d_two`),undefined);
  await s.send({items:[one]},'start');
  await s.send({items:[two]},'start');
  assert.equal(spawned,2,'both single-line items must actually dispatch after batch rollback');

  // An oversized single-line text throws input_too_large with the batch refusal cause, and rolls back its keys.
  const huge={items:[item('d_big','secret '.repeat(1200))]};
  await assert.rejects(s.send(huge,'start'),(error:unknown)=>{
    assert.ok(error instanceof Error);
    assert.equal(error.message,'input_too_large');
    assert.ok(error.cause instanceof CommandRefusedError && error.cause.reason==='too_long');
    assert.match(error.cause.message,/too long for the batch file paseo-bridge\.cmd.*Use a native \.exe/);
    assert.ok(!error.cause.message.includes('secret'));
    return true;
  });
  assert.equal(spawned,2);
  assert.equal(h.saved.get(`delivery:${h.spec.tag}:d_big`),undefined);
  assert.ok(txCounts.length>=4);

  // A refused launch started nothing, so nothing is looked for. Interrupt passes CommandRefusedError through directly.
  const lsCallsBefore=h.calls.filter(c=>c.argv.includes('ls')).length;
  await assert.rejects(b.launch({...h.spec,jobId:'job_nl',tag:'vl-job_nl',title:'line1\nsecret2'},h.hooks),
    (error:unknown)=>error instanceof LaunchNotStarted && /paseo-bridge\.cmd/.test(error.message) && !error.message.includes('secret2'));
  assert.equal(h.calls.filter(c=>c.argv.includes('ls')).length,lsCallsBefore,'refused launch did not start a process so must not call findByTag');
  s.ref.id='a'.repeat(8100);
  await assert.rejects(s.interrupt('requested'),
    (error:unknown)=>error instanceof CommandRefusedError && error.reason==='too_long' && /paseo-bridge\.cmd/.test(error.message));
});

test('Paseo send rollback is atomic in a real SQLite ledger via pluginContext, while spawn errors retain dedupe keys', async t => {
  const dir=await mkdtemp(join(tmpdir(),'paseo-ledger-')); t.after(()=>removeTree(dir));
  const shim=join(dir,'paseo-bridge.cmd'); await writeFile(shim,'@echo off\r\n');
  const clock=fakeClock(1000), ledger=openLedger(':memory:',clock); t.after(()=>ledger.close());
  const ctx=pluginContext({host:'test-host',log:memoryLog(),ledger,id:'paseo',clock});
  const realExec=ctx.exec;
  ctx.exec=async(argv,opts)=>argv.includes('ls')
    ? {code:0,stdout:JSON.stringify([{id:'a1',name:'vl-job_sql',status:'idle',archived:false}]),stderr:''}
    : realExec(argv,opts);
  const platform=Object.getOwnPropertyDescriptor(process,'platform')!;
  t.after(()=>{ Object.defineProperty(process,'platform',platform); });
  Object.defineProperty(process,'platform',{...platform,value:'win32'});
  const b=await plugin.create({bridge_bin:shim,workspace_root:dir,presets:{}},ctx);
  const att=await b.reattach({backend:'paseo',host:'test-host',id:'a1',extra:{tag:'vl-job_sql'}},{
    onEvent(){}, onPermissionRequest:async()=>{throw new Error();}, onQuestion:async()=>{throw new Error();},
  });
  assert.equal(att.found,'live'); if(att.found!=='live') throw Error();
  const nlInput={items:[{deliveryId:'d_nl',messageId:'m_nl',from:'peer',text:'a\nb',attachments:[]}]};
  await assert.rejects(att.handle.send(nlInput,'start'),{message:'input_line_break_unsupported'});
  assert.deepEqual(ctx.store.keys('batch:'),[]);
  assert.deepEqual(ctx.store.keys('delivery:'),[]);
  // Retry still refuses instead of returning { mode: 'start' }.
  await assert.rejects(att.handle.send(nlInput,'start'),{message:'input_line_break_unsupported'});

  // A spawn failure (non-CommandRefusedError) keeps the keys as today.
  Object.defineProperty(process,'platform',platform);
  const missingBackend=await plugin.create({bridge_bin:join(dir,'missing-bridge'),workspace_root:dir,presets:{}},ctx);
  const att2=await missingBackend.reattach({backend:'paseo',host:'test-host',id:'a1',extra:{tag:'vl-job_sql'}},{
    onEvent(){}, onPermissionRequest:async()=>{throw new Error();}, onQuestion:async()=>{throw new Error();},
  });
  assert.equal(att2.found,'live'); if(att2.found!=='live') throw Error();
  const failInput={items:[{deliveryId:'d_fail',messageId:'m_fail',from:'peer',text:'plain',attachments:[]}]};
  await assert.rejects(att2.handle.send(failInput,'start'),{message:'paseo_bridge_unreachable'});
  assert.equal(ctx.store.keys('delivery:vl-job_sql:d_fail').length,1,'non-CommandRefusedError keeps dedupe keys');
});

test('Paseo launch treats CommandRefusedError after agent_id is returned as post-start, not a pre-start refusal', async t => {
  const h=await harness(t);
  h.state.launch={agent_id:'a1',preset:'other-preset',mode:'full-access'};
  const warns: string[]=[];
  h.ctx.log={...h.ctx.log, warn(msg) { warns.push(msg); }};
  const b=await h.create(), original=h.ctx.exec;
  let settleAttempts=0;
  h.ctx.exec=async(argv,opts)=>{
    if(argv.includes('settle')) {
      settleAttempts++;
      if(settleAttempts===1) throw new CommandRefusedError('too_long','The command with its quoting is too long for the batch file paseo-bridge.cmd. Use a native .exe, or node.exe with the path of the script.');
    }
    return original(argv,opts);
  };
  await assert.rejects(b.launch(h.spec,h.hooks),CommandRefusedError);
  assert.equal(warns.some(m=>m.includes('launch refused by batch command limit')),false,'must not log pre-start refusal after agent started');
  assert.equal(settleAttempts,2,'catch block must still settle the started agent by ref.id');
  const state=JSON.parse(await readFile(join(h.root,'state.json'),'utf8'));
  assert.equal(state.agents[0].archived,true,'started agent was settled during cleanup');
});

test('a Paseo launch that the batch file refuses fails its job at once, with the reason, and nobody searches for an agent', async t => {
  const p=await harness(t), refusal='paseo-bridge.cmd is a batch file, which cannot take an argument with a line break. Use a native .exe, or node.exe with the path of the script.';
  const h=await daemonHarness(t,{cfg:{backends:[{id:'paseo',module:'unused',config:{}}],projects:{repo:{repo_root:p.repo,base_ref:'main'}},
    policies:{default:{backends:['paseo'],permission_modes:['full-access'],projects:['repo'],max_sessions:3,max_open_sessions:5,launches_per_hour:30}}}});
  const exec=p.ctx.exec; p.ctx.now=()=>new Date(h.clock.now()); p.ctx.sleep=(ms,signal)=>h.clock.sleep(ms,signal);
  p.ctx.exec=async(argv,opts)=>{ if(argv[0]==='fake-paseo-bridge' && argv[2]==='launch') throw new CommandRefusedError('line_break',refusal); return exec(argv,opts); };
  await h.restart({backends:new Map([['paseo',await p.create()]])});
  const d=launchDelivery(h.clock.now(),{backend:'paseo',preset:'sol',permission_mode:'full-access'}), jobId=d.message.metadata['vecnet.job_id'] as string; await h.push('delivery',d);
  await until(()=>h.statuses(jobId).length===2,'the end of the job');
  assert.deepEqual([h.statuses(jobId)[1].state,h.statuses(jobId)[1].output],['failed',{error:'backend_error',reason:refusal}]);
  assert.equal(h.inspect(l=>l.job(jobId)!.reattachPending),false); assert.equal(h.inspect(l=>l.kv('launch-failure').get(jobId)),undefined);
  assert.equal(p.calls.filter(c=>c.argv.includes('ls')).length,0);
});
test('a Paseo launch whose earlier step the batch file refuses fails its job at once, with the reason, and nobody searches for an agent', async t => {
  const refusal='paseo-bridge.cmd is a batch file, which cannot take an argument with a line break. Use a native .exe, or node.exe with the path of the script.', steps:string[]=[];
  for(let nth=1;;nth++) { // Refuses the nth look at the presets, or call of git, behind the acceptance of the job, once.
    const p=await harness(t); let looks=-Infinity, refused:string|undefined;
    const h=await daemonHarness(t,{cfg:{backends:[{id:'paseo',module:'unused',config:{}}],projects:{repo:{repo_root:p.repo,base_ref:'main'}},
      policies:{default:{backends:['paseo'],permission_modes:['full-access'],projects:['repo'],max_sessions:3,max_open_sessions:5,launches_per_hour:30}}}});
    const exec=p.ctx.exec; p.ctx.now=()=>new Date(h.clock.now()); p.ctx.sleep=(ms,signal)=>h.clock.sleep(ms,signal);
    p.ctx.exec=async(argv,opts)=>{
      const step=['preset','rev-parse','worktree'].find(x=>argv.includes(x)); if(step && ++looks===nth) { refused=step; throw new CommandRefusedError('line_break',refusal); }
      return exec(argv,opts);
    };
    await h.restart({backends:new Map([['paseo',await p.create()]])}); looks=0;
    const d=launchDelivery(h.clock.now(),{backend:'paseo',preset:'sol',permission_mode:'full-access'}), jobId=d.message.metadata['vecnet.job_id'] as string; await h.push('delivery',d);
    await until(()=>h.statuses(jobId).length===2,'the start or the end of the job'); const last=h.statuses(jobId)[1]; if(!refused) { assert.equal(last.state,'running'); break; }
    if(last.state==='running') continue; // The launcher goes on without that look.
    steps.push(refused); assert.deepEqual([last.state,last.output],['failed',{error:'backend_error',reason:refusal}]);
    assert.equal(h.inspect(l=>l.job(jobId)!.reattachPending),false); assert.equal(h.inspect(l=>l.kv('launch-failure').get(jobId)),undefined);
    assert.equal(p.calls.filter(c=>c.argv.includes('ls') || c.argv[2]==='launch').length,0);
  }
  assert.deepEqual(steps,['preset','preset','rev-parse','worktree']); // The launcher asks for the capabilities, then the launch itself looks.
});
test('a Paseo launch that is aborted while the batch file refuses an earlier step counts as aborted', async t => {
  for(const step of ['preset','rev-parse']) {
    const h=await harness(t), b=await h.create(), exec=h.ctx.exec, stop=new AbortController();
    h.ctx.exec=async(argv,opts)=>{ if(argv.includes(step)) { stop.abort(); throw new CommandRefusedError('line_break','a batch file'); } return exec(argv,opts); };
    await assert.rejects(b.launch(h.spec,h.hooks,stop.signal),LaunchAborted);
  }
});
test('a Paseo launch that is aborted while the batch file refuses it counts as aborted', async t => {
  const h=await harness(t), b=await h.create(), exec=h.ctx.exec, stop=new AbortController();
  h.ctx.exec=async(argv,opts)=>{ if(argv[0]==='fake-paseo-bridge' && argv[2]==='launch') { stop.abort(); throw new CommandRefusedError('line_break','paseo-bridge.cmd is a batch file'); } return exec(argv,opts); };
  await assert.rejects(b.launch(h.spec,h.hooks,stop.signal),LaunchAborted);
});
test('a Paseo launch looks at its signal directly before the bridge launches: whichever look finds the abort, no agent is started or looked for', async t => {
  const h=await harness(t), b=await h.create(), exec=h.ctx.exec; let n=1;
  h.ctx.exec=(argv,opts)=>exec(argv,{...opts,signal:undefined}); // The signal is only looked at by the launch itself.
  const asked=(what:string)=>h.calls.filter(c=>c.argv[0]==='fake-paseo-bridge' && c.argv[2]===what).length;
  for(;;n++) {
    const stop=abortedAt(n), jobId=`job_look${n}`;
    const launched=await b.launch({...h.spec,jobId,tag:`vl-${jobId}`,branch:`launch/${jobId}`},h.hooks,stop.signal).catch(error=>{ assert.ok(error instanceof LaunchAborted); });
    assert.deepEqual([asked('launch'),asked('ls')],launched?[1,0]:[0,0],`look ${n}`); if(launched) break;
  }
  assert.ok(n>5);
});
test('a Paseo launch that is aborted while its prompt file is written starts no agent', async t => {
  const h=await harness(t), b=await h.create(), exec=h.ctx.exec, dirs=()=>readdirSync(tmpdir()).filter(d=>d.startsWith('vl-paseo-')), before=new Set(dirs());
  h.ctx.exec=(argv,opts)=>exec(argv,{...opts,signal:undefined});
  const { signal }=new AbortController(); Object.defineProperty(signal,'aborted',{get:()=>dirs().some(d=>!before.has(d) && existsSync(join(tmpdir(),d,'prompt')))});
  await assert.rejects(b.launch(h.spec,h.hooks,signal),LaunchAborted); assert.deepEqual(h.calls.filter(c=>c.argv[2]==='launch'),[]);
});
for (const how of ['settle','idle clock','cancel'] as const) for (const restart of [false,true]) {
  test(`Paseo: the first turn ends before launch() returns${restart?' and the launcher dies there':''}, then ${how} ends the job`, async t => {
    const p=await harness(t); await p.save();
    const h=await daemonHarness(t,{cfg:{backends:[{id:'paseo',module:'unused',config:{}}],projects:{repo:{repo_root:p.repo,base_ref:'main'}},
      policies:{default:{backends:['paseo'],permission_modes:['full-access'],projects:['repo'],max_sessions:3,max_open_sessions:5,launches_per_hour:30}}}});
    p.ctx.now=()=>new Date(h.clock.now()); p.ctx.sleep=(ms,signal)=>h.clock.sleep(ms,signal);
    const turnEnds=()=>p.change(s=>{ s.agents[0].status='idle'; s.reads=[['first result']]; });
    assertFirstTurnKept(await endBehindFirstTurn(h,'paseo',{make:()=>plugin.create(p.config,p.ctx),input:{backend:'paseo',preset:'sol',permission_mode:'full-access'},turnEnds,how,restart,quiet:p.quiet}),how,'first result');
  });
}

const gitdir=(repo:string)=>`gitdir: ${join(repo,'.git').replaceAll('\\','/')}\n`;
/** The bridge inside the test, for agents whose first turn is over: on Windows a process that starts takes about 0.1 s. */
function bridgeHere(h:Awaited<ReturnType<typeof harness>>) {
  const exec=h.ctx.exec, agents:Array<{id:string; name:string; cwd:string; status:string; archived:boolean}>=[], sent:string[][]=[], reads=new Set<string>();
  h.ctx.exec=async(argv,opts)=>{
    if(argv[0]!=='fake-paseo-bridge') return exec(argv,opts);
    const args=argv.slice(2), [command,id]=args, value=(flag:string)=>args[args.indexOf(flag)+1]; let out:unknown={ok:true};
    if(command==='preset') out=h.state.presets;
    else if(command==='ls') out=agents.filter(a=>args.includes('--all') || !a.archived);
    else sent.push(args);
    if(command==='launch') { agents.push({id:`a${agents.length+1}`,name:value('--title'),cwd:value('--cwd'),status:'idle',archived:false}); out={agent_id:agents.at(-1)!.id,preset:value('--preset'),mode:'full-access'}; }
    if(command==='wait') out={ok:true,stdout:JSON.stringify({agentId:id,status:'idle'})};
    if(command==='read') { out={lines:[reads.has(id)?'No activity to display.':'first result']}; reads.add(id); }
    if(command==='settle') agents.find(a=>a.id===id)!.archived=true;
    return {code:0,stdout:JSON.stringify(out),stderr:''};
  };
  return {agents,sent};
}
/** Makes a branch or a tag without a start of Git. */
async function writeRef(repo:string, name:string, commit:string) { const file=join(repo,'.git','refs',name); await mkdir(join(file,'..'),{recursive:true}); await writeFile(file,`${commit}\n`); }
/** A session with one commit in a real worktree. Each step changes something there, and says what a settle then reports. */
async function settledAfter(t:TestContext, before?:(h:Awaited<ReturnType<typeof harness>>)=>Promise<unknown>) {
  const h=await harness(t), {agents,sent}=bridgeHere(h); await before?.(h);
  const s=await (await h.create()).launch(h.spec,h.hooks), ws=s.ref.extra!.workspace as string, git=(...args:string[])=>h.git('-C',ws,...args);
  await writeFile(join(ws,'file'),'work'); await git('-c','commit.gpgsign=false','commit','-am','work'); const head=await git('rev-parse','HEAD');
  const step=(what:string,change:()=>Promise<unknown>,expected:Record<string,unknown>)=>t.test(what,async()=>{
    await change(); agents[0].archived=false;
    assert.deepEqual(JSON.parse(JSON.stringify(await s.settle('requested'))),expected);
    assert.equal(agents[0].archived,true); assert.equal(s.state().kind,'ended'); assert.deepEqual(sent.at(-1),['settle','a1','--keep-worktree']);
  });
  return {h,ws,git,step,head,work:{headSha:head,commits:[head],workspaceKept:true}};
}
const BRANCH='launch/job_test', lost=`Git does not find the branch ${BRANCH}`;

test('a session is settled also when its branch is renamed or gone, and the result says where the work is', async t => {
  const {h,ws,git,step,head,work}=await settledAfter(t), last=`${lost}; its workspace was last at commit ${head}, `, dirty=`uncommitted changes left in ${ws}`;
  await step('nothing is missing',async()=>{},{branch:BRANCH,...work});
  await step('tags have the short and the full name of the branch',async()=>{ for (const name of [BRANCH,`refs/heads/${BRANCH}`]) await writeRef(h.repo,`tags/${name}`,h.base); },{branch:BRANCH,...work});
  await step('the branch is renamed, and tags and files have its name',async()=>{
    await git('branch','-m','better-name');
    for (const name of [BRANCH,`refs/heads/${BRANCH}`]) { await mkdir(join(ws,name,'..'),{recursive:true}); await writeFile(join(ws,name),''); }
  },{branch:'better-name',...work,summary:`${last}on branch better-name; ${dirty}`});
  await step('the new name could do harm in a shell',async()=>{ await rm(join(h.repo,'.git','refs','tags'),{recursive:true}); await git('branch','-m',"x;$(id)'"); },{...work,summary:`${last}on a branch with a long or unusual name, which is not given here; ${dirty}`});
  await step('the branch is deleted and HEAD detached',async()=>{ await git('switch','--detach'); await git('branch','-D',"x;$(id)'"); },{...work,summary:`${last}on no branch; ${dirty}`});
  await step('the workspace is on a branch without a commit',()=>git('switch','--orphan','fresh'),{workspaceKept:true,summary:`${lost} or the last commit of its workspace; ${dirty}`});
});

test('a session is settled also when its workspace is damaged or gone, and the result says where the work is', async t => {
  const {h,ws,step,head,work}=await settledAfter(t,async h=>{ // The root of the project is a link, and lies deeper than the project.
    const far=join(h.root,'far','away'); await mkdir(far,{recursive:true}); await symlink(h.repo,join(far,'project')); h.spec.project.repoRoot=join(far,'project');
  }), dotGit=join(ws,'.git'), record=join(await realpath(h.repo),'.git','worktrees','job_test','gitdir');
  const better=`${lost}; its workspace was last at commit ${head}, on branch better-name`, unread=`the workspace ${ws} was not checked for uncommitted changes`, gone=`the workspace ${ws} no longer exists`;
  const point=async(text:string)=>{ await rm(dotGit,{force:true}); await writeFile(dotGit,text); }; // Git hides this file on Windows, and Node cannot overwrite a hidden one.
  await step('its .git is damaged',()=>point('junk'),{branch:BRANCH,...work,summary:unread});
  // The workspaces lie in a checkout of the project, which answers for a workspace without a .git, and which has a change of its own.
  await step('its .git is gone',async()=>{ await rm(dotGit); await writeFile(join(h.ws,'.git'),gitdir(h.repo)); },{branch:BRANCH,...work,summary:unread});
  await step('the branch is renamed too',()=>h.git('branch','-m',BRANCH,'better-name'),{branch:'better-name',...work,summary:`${better}; ${unread}`});
  await step('its .git names the project itself, so that Git compares its files with those',()=>point(gitdir(h.repo)),{branch:'better-name',...work,summary:`${better}; uncommitted changes left in ${ws}`});
  await step('it is gone, and Git has noted it by a relative path',async()=>{ await removeTree(ws); await writeFile(record,`${relative(join(record,'..'),dotGit).replaceAll('\\','/')}\n`); },{branch:'better-name',...work,workspaceKept:false,summary:`${better}; ${gone}`});
  await step('Git has forgotten it',()=>h.git('worktree','prune'),{workspaceKept:false,summary:`${lost} or the last commit of its workspace; ${gone}`});
  await step('only the workspace is gone',()=>writeRef(h.repo,`heads/${BRANCH}`,head),{branch:BRANCH,...work,workspaceKept:false,summary:gone});
  await step('the repository of the project is gone too',()=>removeTree(h.repo),{workspaceKept:false,summary:`Git cannot read the repository of the project, so the last commit is not known; ${gone}`});
});

test('a settle never reports the work of another worktree that has the name of the job', async t => {
  let other=''; // Git calls the record of this one worktrees/job_test, and that of the job worktrees/job_test1.
  const {h,ws,git,step,head,work}=await settledAfter(t,async h=>{ other=join(h.root,'elsewhere','job_test'); await h.git('worktree','add','-b','somebody-else',other); });
  const nothing=`${lost} or the last commit of its workspace`;
  await step('the branch stands for HEAD, which is a circle here and the last commit of the operator in the project',()=>writeRef(h.repo,`heads/${BRANCH}`,'ref: HEAD'),{workspaceKept:true,summary:`${nothing}; uncommitted changes left in ${ws}`});
  await writeRef(h.repo,`heads/${BRANCH}`,head);
  await step('the workspace can be read',()=>git('branch','-m','mine'),{branch:'mine',...work,summary:`${lost}; its workspace was last at commit ${head}, on branch mine`});
  await step('the workspace is gone',()=>removeTree(ws),{workspaceKept:false,summary:`${nothing}; the workspace ${ws} no longer exists`});
  await step('a link to the other one is in its place',()=>symlink(other,ws),{workspaceKept:true,summary:nothing});
  if (process.platform!=='win32') await step('a link to a directory in another repository that has the branch, and the name of the directory begins with a line break',async()=>{
    const repo=join(h.root,'another'), deep=join(repo,'\nx'); await cp((await made!).repo,repo,{recursive:true}); await mkdir(deep); await rm(ws); await symlink(deep,ws); await writeRef(repo,`heads/${BRANCH}`,h.base);
  },{workspaceKept:true,summary:`${nothing}; the workspace ${ws} was not checked for uncommitted changes`});
});

type Answer=(argv:readonly string[])=>{code:number; stdout?:string};
const none=()=>({code:128}), text=(...lines:string[])=>()=>({code:0,stdout:lines.map(l=>`${l}\n`).join('')});
/** What "git rev-parse" prints for its questions, in their order. */
const parsed=(at:{dir:string; common:string; found?:string; inside?:string}):Answer=>argv=>text(...argv.flatMap((a,i)=>a==='--is-inside-work-tree'?at.inside??'true':a==='--show-cdup'?'':
  a==='--absolute-git-dir'?at.dir:a==='--git-common-dir'?at.common:at.found && a===`refs/heads/${BRANCH}`?argv[i-1]==='--symbolic-full-name'?a:at.found:[]))();
/** A session in a real worktree, after whose launch the test makes up what Git answers. */
async function answeredBy(t:TestContext) {
  const h=await harness(t), {agents}=bridgeHere(h), s=await (await h.create()).launch(h.spec,h.hooks), ws=s.ref.extra!.workspace as string, exec=h.ctx.exec, dir=await h.git('-C',ws,'rev-parse','--absolute-git-dir'), common=join(h.repo,'.git');
  const git=(answers:Record<string,Answer>)=>{ h.ctx.exec=async(argv,opts)=>argv[0]==='git'?{stdout:'',stderr:'',...answers[argv.find(a=>Object.hasOwn(answers,a))!](argv)}:exec(argv,opts); };
  const settle=async()=>{ agents[0].archived=false; const result=JSON.parse(JSON.stringify(await s.settle('requested'))); assert.equal(agents[0].archived,true); return result; };
  const refused=async(error:RegExp|typeof CommandRefusedError)=>{ agents[0].archived=false; await assert.rejects(s.settle('requested'),error); assert.equal(agents[0].archived,false); };
  const usual:Record<string,Answer>={'rev-parse':parsed({dir,common,found:h.base}),status:text(),'rev-list':argv=>argv.includes('--max-count=1000')?text()():none()};
  // Git does not find the branch, and HEAD of the worktree names this instead.
  const instead=(on:string,at=h.base,more:Record<string,Answer>={})=>git({...usual,'rev-parse':parsed({dir,common}),'show-ref':argv=>argv.at(-1)==='HEAD'?text(at)():none(),'symbolic-ref':text(on),...more});
  return {h,s,ws,dir,common,exec,git,usual,settle,refused,instead};
}

test('a settle leaves out what Git answers with an error, and does not end the session while Git gives no answer or the bridge refuses', async t => {
  const {h,s,ws,dir,common,exec,git,usual,settle,refused,instead}=await answeredBy(t), known={branch:BRANCH,headSha:h.base,workspaceKept:true};
  for (const command of ['rev-parse','status','rev-list']) for (const answer of [()=>({code:-1}),()=>{ throw Error('exec failed'); }]) { git({...usual,[command]:answer}); await refused(/^Error: paseo_git_unreachable$/); }
  git({...usual,status:()=>{ throw new CommandRefusedError('too_long','refused'); }}); await refused(CommandRefusedError);
  git(usual); const answered=h.ctx.exec; h.ctx.exec=async(argv,opts)=>argv.includes('settle')?{code:1,stdout:'{"ok":false}',stderr:''}:answered(argv,opts); await refused(/^Error: paseo_settle_failed$/);
  assert.notEqual(s.state().kind,'ended');
  git(usual); assert.deepEqual(await settle(),{...known,commits:[]});
  git({...usual,status:none}); assert.deepEqual(await settle(),{...known,commits:[],summary:`the workspace ${ws} was not checked for uncommitted changes`});
  git({...usual,'rev-list':none}); assert.deepEqual(await settle(),{...known,summary:`Git cannot list the commits up to ${h.base}`});
  // With core.worktree Git takes another directory for the files of this worktree.
  git({...usual,'rev-parse':parsed({dir,common,found:h.base,inside:'false'}),'show-ref':text(h.base)}); assert.deepEqual(await settle(),{...known,commits:[],summary:`the workspace ${ws} was not checked for uncommitted changes`});
  for (const [on,given] of [['a'.repeat(200),true],['a'.repeat(201),false],['-x',false],['.x',false]] as const) {
    instead(`refs/heads/${on}`); const result=await settle(); assert.equal(result.branch,given?on:undefined); assert.equal(result.headSha,h.base); assert.equal(result.summary.includes(on),given);
  }
  instead('refs/work/x'); assert.equal((await settle()).summary,`${lost}; its workspace was last at commit ${h.base}, on no branch`);
  instead('refs/heads/x',BRANCH); assert.deepEqual(await settle(),{workspaceKept:true,summary:`${lost} or the last commit of its workspace`});
  if (process.platform!=='win32' && process.getuid?.()!==0) {
    h.ctx.exec=exec; await chmod(h.ws,0);
    try { assert.deepEqual(await settle(),{...known,commits:[],summary:`the workspace ${ws} was not checked for uncommitted changes`}); } finally { await chmod(h.ws,0o700); }
  }
  // The directory of all workspaces is gone, so the path in the record of the worktree is compared as it stands.
  const away:Record<string,Answer>={'rev-parse':argv=>argv.includes('--git-common-dir')?text(common)():none()};
  instead('refs/heads/x',h.base,away); await removeTree(h.ws); const result=await settle(); assert.deepEqual([result.branch,result.headSha,result.workspaceKept],['x',h.base,false]);
  // The record names a neighbour of the workspace, as after "git worktree move".
  await mkdir(h.ws); const record=join(h.repo,'.git','worktrees','job_test'); await writeFile(join(record,'gitdir'),`${join(h.ws,'job_moved','.git')}\n`); assert.equal((await settle()).headSha,undefined);
  // The agent can put a link to a mount that hangs in the place of that record, so Git has to answer from there before the launcher looks into it.
  instead('refs/heads/x',h.base,{...away,'show-ref':argv=>argv.at(-1)==='HEAD' && argv.includes(record)?{code:-1}:none()}); await refused(/^Error: paseo_git_unreachable$/);
});

test('a settle neither waits for what the agent has put in the place of the note of its worktree, nor reads all of it', async t => {
  let writer:number|undefined, free=()=>{}; t.after(()=>{ free(); if(writer!==undefined) closeSync(writer); }); // Before the directory of the test goes.
  const {h,dir,common,ws,instead,settle,refused}=await answeredBy(t), touched=standInMounts(t,[]), note=join(dir,'gitdir'), right=`${join(ws,'.git')}\n`; instead('refs/heads/x');
  const head=async()=>{
    let timer:ReturnType<typeof setTimeout>|undefined; const late=new Promise<string>(resolve=>{ timer=setTimeout(()=>resolve('no end'),20_000); });
    const end=settle().then(r=>r.headSha as string|undefined); end.catch(()=>{}); try { return await Promise.race([end,late]); } finally { clearTimeout(timer); }
  };
  // The place that Git names can be on a mount that hangs, or not the one it answered for: a CR at the end of a name is lost. So Git is asked there first.
  instead('refs/heads/x',h.base,{'show-ref':argv=>argv.at(-1)==='HEAD'?{code:-1}:none()}); await refused(/^Error: paseo_git_unreachable$/); assert.deepEqual(touched(note),[]);
  // A line break in the name of the Git directory: what stands behind it is no other answer, and what stands before it no place to look into.
  for (const rest of ['z',`${'1'.repeat(40)}\nrefs/heads/${BRANCH}`]) {
    const cut=join(h.root,'cut'); instead('refs/heads/x',h.base,{'rev-parse':parsed({dir:`${cut}\n${rest}`,common})}); assert.equal(await head(),h.base); assert.deepEqual(touched(cut),[]);
  }
  const before=touched(note).length; instead('refs/heads/x'); assert.equal(await head(),h.base); assert.deepEqual(touched(note).slice(before),['open']);
  await writeFile(note,right.padEnd(65_536)); assert.equal(await head(),h.base,'64 KiB');
  await writeFile(note,right.padEnd(65_537)); assert.equal(await head(),undefined,'more than 64 KiB');
  if (process.platform==='linux') assert.deepEqual(readdirSync('/proc/self/fd').filter(fd=>{ try { return readlinkSync(`/proc/self/fd/${fd}`)===note; } catch { return false; } }),[],'both files are closed');
  // The agent can name a mount that hangs in it, so the launcher looks up no path that stands there, also when it leads to the workspace.
  const link=join(h.root,'link'); await symlink(h.ws,link); await writeFile(note,`${join(link,'job_test','.git')}\n`); assert.equal(await head(),undefined,'a path through a link');
  // The operator has moved the directory of all workspaces and left a link, and "git worktree repair" has noted the new place.
  const moved=join(await realpath(h.root),'mov\u00e9d'); await rename(h.ws,moved); await symlink(moved,h.ws); await writeFile(note,`${join(moved,'job_test','.git')}\n`); assert.equal(await head(),h.base,'the real place');
  if (process.platform==='win32') return; // No user can make such files there.
  const other=join(h.root,'note'); await writeFile(other,right); await rm(note); await symlink(other,note); assert.equal(await head(),undefined,'a link');
  await rm(note); await symlink('/dev/zero',note); assert.equal(await head(),undefined,'a device');
  await rm(note); execFileSync('mkfifo',[note]);
  // Ends the open() of a launcher that waits for a writer: else its thread keeps this process alive.
  free=()=>{ try { closeSync(openSync(note,constants.O_WRONLY|constants.O_NONBLOCK)); } catch { /* Nobody waits. */ } };
  assert.equal(await head(),undefined,'a pipe without a writer');
  writer=openSync(note,constants.O_RDWR|constants.O_NONBLOCK); writeSync(writer,right); assert.equal(await head(),undefined,'a pipe with the right text');
  assert.equal(readSync(writer,Buffer.alloc(right.length)),right.length,'nothing was read from it');
});

test('Paseo: a job whose agent renamed its branch or removed its workspace ends at once with a settle and with a cancel, says where the work is, and pushes nothing', async t => {
  const p=await harness(t), {agents}=bridgeHere(p), origin=join(p.root,'origin'); await p.git('init','--bare',origin); await p.git('remote','add','origin',origin);
  const h=await daemonHarness(t,{cfg:{backends:[{id:'paseo',module:'unused',config:{}}],projects:{repo:{repo_root:p.repo,base_ref:'main'}},
    policies:{default:{backends:['paseo'],permission_modes:['full-access'],projects:['repo'],max_sessions:3,max_open_sessions:5,launches_per_hour:30}}}});
  p.ctx.now=()=>new Date(h.clock.now()); p.ctx.sleep=(ms,signal)=>h.clock.sleep(ms,signal);
  await h.restart({backends:new Map([['paseo',await plugin.create(p.config,p.ctx)]])});
  for (const [how,removed] of [['settle',false],['cancel',false],['settle',true]] as const) {
    const d=launchDelivery(h.clock.now(),{backend:'paseo',preset:'sol',permission_mode:'full-access',deliver:{push_branch:true}}), jobId=d.message.metadata['vecnet.job_id'] as string, thread=d.message.thread_id;
    await h.push('delivery',d); await until(()=>h.statuses(jobId).some(s=>s.state==='running'),'the running job',20_000);
    const agent=agents.at(-1)!, ws=join(await realpath(p.ws),jobId), better=`better-${agent.id}`;
    await writeFile(join(ws,'file'),agent.id); await p.git('-C',ws,'-c','commit.gpgsign=false','commit','-am','work'); const head=await p.git('-C',ws,'rev-parse','HEAD');
    if(removed) await removeTree(ws); else await p.git('-C',ws,'branch','-m',better);
    const end=message(thread,REQUESTER,how);
    if(how==='settle') end.message.metadata={'launch.control':'settle'}; else Object.assign(end.message,{kind:'job_status',job_status:{job_id:jobId,sequence:1,state:'cancelled'}});
    await h.push('delivery',end);
    // The clock stands still once the agent has ended: the launcher measures its git push with it.
    for(const limit=Date.now()+20_000; !agent.archived && Date.now()<limit;) { h.clock.advance(250); await p.quiet(5); }
    assert.equal(agent.archived,true,`${how}: the agent has ended`);
    const over=()=>h.statuses(jobId).filter(s=>['succeeded','failed','cancelled'].includes(s.state)); await until(()=>over().length>0,'the end of the job',20_000);
    const [{state,output}]=over(), branch=removed?`launch/${jobId}`:better;
    if(how==='cancel') assert.deepEqual([state,output],['cancelled',{branch,head_sha:head,workspace_kept:true}]);
    else assert.deepEqual([state,output],['succeeded',{ended:'settled',turns:1,branch,head_sha:head,commits:[head],pushed:false,
      summary:removed?`the workspace ${ws} no longer exists`:`Git does not find the branch launch/${jobId}; its workspace was last at commit ${head}, on branch ${better}`}]);
  }
  assert.equal(await p.git('-C',origin,'for-each-ref'),'');
});

test('the sweep sends nothing to an agent of which this launcher has no record, also after the grace time', async t => {
  const h=await harness(t), {agents,sent}=bridgeHere(h), clock=fakeClock(100), ledger=openLedger(':memory:',clock); t.after(()=>ledger.close());
  agents.push({id:'a1',name:'vl-job_foreign its title',cwd:join(h.ws,'job_foreign'),status:'running',archived:false});
  const deps={ledger,clock,log:memoryLog(),host:'test-host',backends:new Map([['paseo',await h.create()]]),graceMs:86_400_000,retentionMs:604_800_000,firstSeen:ledger.kv('sweep')} as unknown as Parameters<typeof sweep>[0];
  for (const reason of ['grace','unreachable','unreachable']) { assert.deepEqual((await sweep(deps)).skipped.map(s=>[s.ref?.id,s.reason]),[['a1',reason]]); clock.advance(86_400_000); }
  assert.deepEqual(sent,[]); assert.deepEqual([agents[0].status,agents[0].archived],['running',false]);
});
