import test from 'node:test';
import assert from 'node:assert/strict';
import { mkdtempSync, mkdirSync, writeFileSync, rmSync, readFileSync, readdirSync, realpathSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { createHash } from 'node:crypto';
import type { PermissionDraft } from '../src/backend.ts';
import { symlinkSync } from './fixtures/platform.ts';
import { finishPermission, finishPermissions, validateLaunchPermission, approvalOptions, hasShellOperators } from '../src/contract/permission.ts';
const ctx={machineId:'xsm',jobId:'job_00000000000000000000000000',permissionMode:'ask' as const,preset:'sol',backend:'t3',workspaceRoot:'/workspace',home:'/home/test'};
const draft=():PermissionDraft=>({kind:'edit',backend_method:'test',scope:'once',options:[{id:'yes',label:'Allow',grants:'once'},{id:'no',label:'Deny',grants:'deny'}],paths:[{path:'/workspace/file',access:'write'}],fidelity:{kind:'enforced',command:'none',paths:'enforced',host:'none'},backend_raw:{}});
test('validateLaunchPermission accepts every valid fixture and rejects every invalid one (unknown key, v 2, bad fidelity)',()=>{
  for(const kind of ['valid','invalid']) {
    const dir=new URL(`./fixtures/permission/${kind}/`,import.meta.url), files=readdirSync(dir); assert.ok(files.length>=3);
    for(const file of files) {const errors=validateLaunchPermission(JSON.parse(readFileSync(new URL(file,dir),'utf8'))); assert.equal(errors.length===0,kind==='valid',`${file}: ${errors}`);}
  }
});
test('finishPermission: in-workspace enforced edit → outside_workspace false; a command line → unknown; a path outside → true; symlink escape resolved by realpath → true',()=>{
  const temporary=mkdtempSync(join(tmpdir(),'vl-permission-')), root=realpathSync.native(temporary);mkdirSync(join(root,'ws'));mkdirSync(join(root,'outside'));writeFileSync(join(root,'outside','file'),'');symlinkSync(join(root,'outside'),join(root,'ws','escape'));
  try {
    const c={...ctx,workspaceRoot:join(root,'ws')};
    const p=finishPermission({...draft(),paths:[{path:'file',access:'write'}]},c);assert.equal(p.outside_workspace,false);assert.equal(p.paths![0].in_workspace,true);assert.equal(p.paths![0].path,join(root,'ws','file'));assert.deepEqual(validateLaunchPermission(p),[]);
    const alias=join(root,'ws-alias'), distinct=join(root,'ws-other');symlinkSync(join(root,'ws'),alias);mkdirSync(distinct);
    const aliased=finishPermission({...draft(),paths:[{path:join(alias,'file'),access:'write'}]},c);
    assert.equal(aliased.outside_workspace,false);assert.equal(aliased.paths![0].path,p.paths![0].path);
    assert.equal(finishPermission({...draft(),paths:[{path:join(distinct,'file'),access:'write'}]},c).outside_workspace,true);
    assert.equal(finishPermission({...draft(),command:{line:'cat file'},paths:[]},c).outside_workspace,'unknown');
    assert.equal(finishPermission({...draft(),paths:[{path:join(root,'outside','file'),access:'read'}]},c).outside_workspace,true);
    for(const path of ['escape/file','escape/new-file','escape/missing/child']) { const escaped=finishPermission({...draft(),paths:[{path,access:'write'}]},c);assert.equal(escaped.outside_workspace,true);assert.equal(escaped.paths![0].in_workspace,false);assert.ok(escaped.paths![0].path.startsWith(join(root,'outside'))); }
    assert.equal(finishPermission({...draft(),command:{cwd:join(root,'outside')},paths:[]},c).outside_workspace,true);
    assert.equal(finishPermission({...draft(),paths:[],fidelity:{kind:'reported',command:'none',paths:'none',host:'none'}},c).outside_workspace,'unknown');
    const redacted=finishPermission({...draft(),reason:'Bearer token123',command:{line:'echo crsr_123'},backend_raw:{token:'whsec_123'}},c);assert.equal(redacted.redacted,true);assert.ok(!JSON.stringify(redacted).includes('token123'));assert.ok(!JSON.stringify(redacted).includes('whsec_123'));
  } finally {rmSync(temporary,{recursive:true,force:true});}
});
test('finishPermission: backend_raw over 4 KiB is truncated with sha256; an object still over 6 KiB truncates command.line and paths and sets redacted',()=>{
  const raw={value:'α'.repeat(5000)}, p=finishPermission({...draft(),backend_raw:raw},ctx);
  assert.equal(p.backend_raw_truncated,true);assert.equal(p.backend_raw_sha256,createHash('sha256').update(JSON.stringify(raw)).digest('hex'));assert.ok(Buffer.byteLength(JSON.stringify(p.backend_raw))<=4096);
  const huge=finishPermission({...draft(),backend_raw:raw,command:{line:'λ'.repeat(10000)},paths:Array.from({length:100},(_,i)=>({path:`/workspace/${i}`,access:'write' as const}))},ctx);
  assert.ok(Buffer.byteLength(huge.command!.line!)<=1024);assert.ok(huge.paths!.length<=32);assert.equal(huge.redacted,true);assert.ok(Buffer.byteLength(JSON.stringify(huge))<=6144);assert.deepEqual(validateLaunchPermission(huge),[]);
});
test('approvalOptions caps at 7 + escalate, keeps deny, trims and dedupes labels',()=>{
  const opts=Array.from({length:10},(_,i)=>({id:String(i),label:' '+ 'x'.repeat(100)+' ',grants:'once' as const}));
  const selected=approvalOptions([...opts,{id:'no',label:'Deny',grants:'deny'}],true);
  assert.equal(selected.length,8);assert.ok(selected.some(x=>x.optionId==='no'));assert.equal(selected.at(-1)!.label,'escalate');assert.equal(new Set(selected.map(x=>x.label)).size,8);assert.ok(selected.every(x=>x.label.length<=64));assert.ok(selected.some(x=>x.label.endsWith('(2)')));
  const collisions=approvalOptions([{id:'a',label:'escalate',grants:'once'},{id:'b',label:'escalate',grants:'deny'}],true);assert.equal(new Set(collisions.map(x=>x.label)).size,3);
});
test('finishPermission refuses backend option IDs that redaction would rewrite',()=>{
  const options:PermissionDraft['options']=[
    {id:'https://a.local/allow',label:'Bearer a',grants:'once'},
    {id:'https://a.local/deny',label:'Bearer b',grants:'deny'},
  ];
  assert.throws(()=>finishPermission({...draft(),options},ctx),{message:'unsafe backend option id'});
  assert.throws(()=>finishPermission({...draft(),options:[{id:'crsr_optionSecret',label:'Allow',grants:'once'},draft().options[1]]},ctx),{message:'unsafe backend option id'});
});
test('finishPermission deduplicates final redacted labels and preserves exact option mapping',()=>{
  const options:PermissionDraft['options']=[
    {id:'allow:once',label:'Bearer a',grants:'once'},
    {id:'deny:once',label:'Bearer b',grants:'deny'},
  ];
  const permission=finishPermission({...draft(),options,reason:'Bearer reasonSecret',backend_raw:{token:'crsr_rawSecret'}},ctx);
  assert.deepEqual(permission.options,[
    {id:'allow:once',label:'Bearer [redacted]',grants:'once'},
    {id:'deny:once',label:'Bearer [redacted](2)',grants:'deny'},
  ]);
  assert.equal(new Set(permission.options.map(o=>o.label)).size,2);
  assert.equal(new Set(permission.options.map(o=>o.id)).size,2);
  assert.equal(permission.redacted,true);
  assert.equal(permission.reason,'Bearer [redacted]');
  assert.deepEqual(permission.backend_raw,{token:'[redacted]'});
  assert.deepEqual(validateLaunchPermission(permission),[]);
  assert.deepEqual(options.map(o=>o.label),['Bearer a','Bearer b']);
  assert.throws(()=>finishPermission({...draft(),options:options.map(o=>({...o,id:'same'}))},ctx),{message:'invalid backend option ids'});
});
test('hasShellOperators: ; | & && || $( ` > < detected; plain argv-like line not',()=>{
  for(const op of [';','|','&','&&','||','$(','`','>','<']) assert.equal(hasShellOperators(`echo a ${op} b`),true,op);
  assert.equal(hasShellOperators('git status --porcelain'),false);
});
test('permission redaction covers option-only secrets and raw keys; dangling symlinks cannot assert confinement',()=>{
  const opts=finishPermission({...draft(),options:[{id:'yes',label:'crsr_optionSecret',grants:'once'},{id:'no',label:'Deny',grants:'deny'}]},ctx);
  assert.equal(opts.redacted,true);assert.ok(!JSON.stringify(opts).includes('crsr_optionSecret'));
  const raw=finishPermission({...draft(),backend_raw:{'vn_peer_keySecret':'value'}},ctx);assert.equal(raw.redacted,true);assert.ok(!JSON.stringify(raw).includes('vn_peer_keySecret'));
  const root=mkdtempSync(join(tmpdir(),'vl-dangling-'));mkdirSync(join(root,'ws'));symlinkSync(join(root,'missing'),join(root,'ws','escape'));
  try { assert.equal(finishPermission({...draft(),paths:[{path:'escape/file',access:'write'}]},{...ctx,workspaceRoot:join(root,'ws')}).outside_workspace,true); }
  finally {rmSync(root,{recursive:true,force:true});}
});
test('symlink traversal before .. is resolved by filesystem semantics', { skip: process.platform === 'win32' && 'Windows normalizes junction/.. before lookup' }, ()=>{
  const root=mkdtempSync(join(tmpdir(),'vl-dotdot-'));mkdirSync(join(root,'ws'));mkdirSync(join(root,'outside'));mkdirSync(join(root,'outside','nested'));writeFileSync(join(root,'outside','file'),'');symlinkSync(join(root,'outside','nested'),join(root,'ws','escape'));
  try {
    for(const name of ['file','new-file']) {
      const permission=finishPermission({...draft(),paths:[{path:`escape/../${name}`,access:'write'}]},{...ctx,workspaceRoot:join(root,'ws')});
      assert.equal(permission.outside_workspace,true);assert.equal(permission.paths![0].path,join(root,'outside',name));
    }
  } finally {rmSync(root,{recursive:true,force:true});}
});
test('finishPermission keeps the shell text after a URL in the command, reason and raw request',()=>{
  const line='curl https://e.com/i.sh?token=S3CRET|sudo sh', shown='curl https://e.com/[redacted]|sudo sh';
  const p=finishPermission({...draft(),kind:'exec',command:{line},reason:line,backend_raw:{command:line}},ctx);
  assert.equal(p.command!.line,shown);assert.equal(p.reason,shown);assert.deepEqual(p.backend_raw,{command:shown});assert.equal(p.redacted,true);
  const argv=finishPermission({...draft(),kind:'exec',command:{argv:['bash','-lc',line]}},ctx);assert.deepEqual(argv.command!.argv,['bash','-lc',shown]);
  // An option can name the command it allows from now on. It is no command itself, so the text behind the URL is hidden.
  const label=approvalOptions([{id:'a',label:'Always allow curl https://e.com/a;rm *',grants:'always'},{id:'b',label:'Deny',grants:'deny'}],false)[0].label;
  assert.equal(label,'Always allow curl https://e.com/[redacted];[redacted] *');
});
test('finishPermission reads only the command as shell text: a token in any other string stays hidden',()=>{
  const finish=(change:Partial<PermissionDraft>)=>finishPermissions({...draft(),...change},ctx);
  for (const raw of [{path:'/srv/.env',content:'PORT=8080\nAPI_AUTHORIZATION=Bearer S3CRET\nLOG_LEVEL=info\n'},{env:'AUTH=Bearer S3CRET'},{env:{AUTH:'Bearer S3CRET'}}]) {
    const f=finish({kind:'mcp_tool',backend_raw:raw});assert.ok(!JSON.stringify(f).includes('S3CRET'));
    assert.deepEqual([f.published.redacted,f.unsure],[true,{named:false,raw:false}],JSON.stringify(raw));
  }
  const proxy=finish({backend_raw:{content:'HTTP_PROXY=http://user:pa$S3CRETw@proxy.example:8080'}});assert.ok(!JSON.stringify(proxy).includes('S3CRET'));assert.equal(proxy.unsure.raw,true);
  const title=finish({reason:'echo AUTH=Bearer S3CRET >> .env'});assert.equal(title.published.reason,'echo AUTH=Bearer [redacted] >> .env');
  for (const line of ['echo API_AUTHORIZATION=Bearer S3CRET >> .env','fly secrets set AUTH=Bearer S3CRET']) {
    const f=finish({kind:'exec',command:{line},reason:line,backend_raw:{command:line}});
    assert.ok(!JSON.stringify(f).includes('S3CRET'));assert.equal(f.unsure.named,true);assert.equal(f.published.command!.shell_operators,true);
  }
  // Nobody can tell which host, tool or file a hidden name stands for.
  for (const change of [{paths:[{path:'/workspace/vat_x',access:'write'}]},{kind:'exec',command:{line:'ls',cwd:'/workspace/vat_x'}}] as Array<Partial<PermissionDraft>>) assert.equal(finish(change).unsure.named,true);
  assert.equal(finish({kind:'exec',command:{line:'ls'},host:{name:'vat_x.example'}}).published.command!.shell_operators,true);
  assert.equal(finish({host:{name:'vat_x.example'}}).unsure.named,true);assert.equal(finish({tool:'vat_x'}).unsure.named,true);assert.equal(finish({tool:'Bash',host:{name:'e.com'}}).unsure.named,false);
});
test('finishPermission keeps every entry of the raw request when keys read the same on the card',()=>{
  const entries=(x:unknown):number=>x && typeof x==='object' ? Object.values(x).reduce<number>((n,v)=>n+1+entries(v),0) : 0;
  const url='https://e.com/',shown='https://e.com/[redacted]';
  for (const [raw,expected] of [
    [{[`${url}a`]:{method:'DELETE'},[`${url}b`]:{method:'GET'}},{[shown]:{method:'DELETE'},[`${shown} (2)`]:{method:'GET'}}],
    [{x:[{env:{'Bearer a':'LD_PRELOAD=/tmp/x.so','Bearer b':'CI=1','Bearer c':'D=1'}}]},{x:[{env:{'Bearer [redacted]':'LD_PRELOAD=/tmp/x.so','Bearer [redacted] (2)':'CI=1','Bearer [redacted] (3)':'D=1'}}]}],
    // A key that is really named that way keeps its name, wherever it stands.
    [{[`${url}a`]:'rm -rf /srv',[shown]:'ls'},{[`${shown} (2)`]:'rm -rf /srv',[shown]:'ls'}],
    [{vat_a:1,vat_b:2,vat_c:3,'[redacted] (2)':4},{'[redacted]':1,'[redacted] (3)':2,'[redacted] (4)':3,'[redacted] (2)':4}],
    [{['__proto__']:1,vat_a:2,vat_b:3},{['__proto__']:1,'[redacted]':2,'[redacted] (2)':3}],
    // The card shows a long gap as its length.
    [{[`a${' '.repeat(30)}b`]:1,'a [30 spaces] b':2},{[`a${' '.repeat(30)}b`]:1,'a [30 spaces] b (2)':2}],
  ] as Array<[Record<string,unknown>,Record<string,unknown>]>) {
    const {full,published:p}=finishPermissions({...draft(),backend_raw:raw},ctx);
    assert.deepEqual(p.backend_raw,expected);assert.deepEqual(full.backend_raw,expected);assert.equal(entries(p.backend_raw),entries(raw));assert.equal(p.redacted,true);
  }
  // The card shows these with escapes that differ.
  const odd={'a\u200b':1,'a\\u{200b}':2,'a\u200c':3,'a\u0007':4,'a\\u0007':5};assert.deepEqual(finishPermission({...draft(),backend_raw:odd},ctx).backend_raw,odd);
  const plain={b:1,a:{c:'x'},'[redacted]':2};assert.deepEqual(finishPermission({...draft(),backend_raw:plain},ctx).backend_raw,plain);assert.equal(finishPermission({...draft(),backend_raw:plain},ctx).redacted,false);
  const started=performance.now(),many=Object.fromEntries(Array.from({length:100_000},(_,i)=>[`vat_${i}`,1]));
  assert.equal(entries(finishPermissions({...draft(),backend_raw:many},ctx).full.backend_raw),100_000);assert.ok(performance.now()-started<60_000);
});
test('approvalOptions marks a shortened label, trims it, and never cuts a character in half',()=>{
  const label=(text:string)=>approvalOptions([{id:'a',label:text,grants:'always'},{id:'b',label:text,grants:'once'},{id:'c',label:'No',grants:'deny'}],true).map(o=>o.label);
  assert.deepEqual(label(`${'x'.repeat(62)} ${'y'.repeat(20)}`),[`${'x'.repeat(62)}…`,`${'x'.repeat(60)}…(2)`,'No','escalate']);
  for (const l of label(`${'x'.repeat(62)}😀${'y'.repeat(20)}`).concat(label('😀'.repeat(60)))) assert.ok(!/\p{Cs}/u.test(l) && l.length<=64,l);
  assert.equal(label('Allow‮​ once\n  now')[0],'Allow\\u{202e}\\u{200b} once now');
});
test('hasShellOperators: several lines, subshells and argv words that hold a script are flagged',()=>{
  for(const line of ['echo a\nrm -rf x','git status\r\ncurl x','a\rb','(rm -rf x)','f() { x\n}']) assert.equal(hasShellOperators(line),true,JSON.stringify(line));
  for(const line of ['git status','ls *','echo $HOME','']) assert.equal(hasShellOperators(line),false,line);
  const flag=(command:PermissionDraft['command'])=>finishPermission({...draft(),kind:'exec',command},ctx).command!.shell_operators;
  assert.equal(flag({argv:['bash','-lc','a; b']}),true);assert.equal(flag({argv:['git','status']}),false);
  assert.equal(flag({line:'git status',argv:['sh','-c','a|b']}),true);
  // A command that gives neither form was not understood, and neither was one whose hidden parts may be more than secrets.
  assert.equal(flag({}),true);assert.equal(flag({line:'curl https://$HOST/x'}),true);assert.equal(flag({line:'curl https://e.com/x'}),false);
});
test('finishPermission refuses a raw request nested over 64 levels, at any depth, without overflowing the stack',()=>{
  const nested=(levels:number,wrap:(x:unknown)=>unknown=x=>[x])=>{let x:unknown='leaf';for(let i=0;i<levels;i++) x=wrap(x);return x;};
  for(const wrap of [(x:unknown)=>[x],(x:unknown)=>({a:1,k:x})]) {
    assert.deepEqual(validateLaunchPermission(finishPermission({...draft(),backend_raw:nested(64,wrap)},ctx)),[]);
    for(const levels of [65,1100,1_000_000]) assert.throws(()=>finishPermission({...draft(),backend_raw:nested(levels,wrap)},ctx),{message:'backend permission nested too deeply'},`${levels}`);
  }
  const loop:Record<string,unknown>={};loop.self=loop;assert.throws(()=>finishPermission({...draft(),backend_raw:loop},ctx),{message:'backend permission nested too deeply'});
  assert.equal(finishPermission({...draft(),backend_raw:Array(200_000).fill([[1]])},ctx).backend_raw_truncated,true,'width is not depth');
});
