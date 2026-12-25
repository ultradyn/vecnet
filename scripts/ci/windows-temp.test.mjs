import assert from 'node:assert/strict';
import {execFileSync} from 'node:child_process';
import {mkdtemp, readFile, rm} from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import {exportTemporary, privateDirectory, temporaryBase} from './windows-temp.mjs';

test('test files go to the root of the work disk when it is not the system disk',()=>{
 const system=String.raw`C:\Users\RUNNER~1\AppData\Local\Temp`;
 assert.equal(temporaryBase(String.raw`D:\a\_temp`,system),'D:\\');
 assert.equal(temporaryBase(String.raw`d:\a\_temp`,system),'d:\\');
 // One disk only, no runner, or no plain drive: stay with the system directory.
 for(const work of [String.raw`C:\a\_temp`,String.raw`c:\a\_temp`,undefined,'',String.raw`\\server\share\_temp`,'a\\_temp'])
  assert.equal(temporaryBase(work,system),undefined,String(work));
});

test('both variables that Windows programs read are exported',async()=>{
 const directory=await mkdtemp(path.join(os.tmpdir(),'vecnet-windows-temp-')),file=path.join(directory,'env');
 try{
  await exportTemporary(String.raw`D:\vecnet-ci-x`,file);
  assert.equal(await readFile(file,'utf8'),'TEMP=D:\\vecnet-ci-x\nTMP=D:\\vecnet-ci-x\n');
  await assert.rejects(exportTemporary('D:\\a\nPATH=x',file),/invalid temporary directory/);
  await assert.rejects(exportTemporary(String.raw`D:\vecnet-ci-x`,undefined),/GITHUB_ENV/);
 }finally{await rm(directory,{recursive:true,force:true});}
});

test('the directory is closed to other users',{skip:process.platform!=='win32'&&'Windows access lists only'},async()=>{
 // Below a directory that lets everyone in, as the root of a disk can.
 const open=await mkdtemp(path.join(os.tmpdir(),'vecnet-open-'));
 try{
  const icacls=(...args)=>execFileSync('icacls.exe',args,{stdio:['ignore','ignore','inherit']});
  icacls(open,'/grant','*S-1-1-0:(OI)(CI)F');
  const directory=await privateDirectory(open),saved=path.join(open,'acl');
  // Not Get-Acl: Windows PowerShell cannot load it under the module path of PowerShell 7.
  icacls(directory,'/save',saved);
  const sddl=(await readFile(saved,'utf16le')).trim();
  const [,flags,entries]=sddl.match(/D:([A-Z]*)((?:\([^)]*\))+)/);
  assert.match(flags,/P/,sddl);
  const trustees=[...entries.matchAll(/\(A;OICI;FA;;;([^)]+)\)/g)].map(m=>m[1]);
  assert.equal(trustees.length,3,sddl);
  assert.equal([...entries.matchAll(/\(/g)].length,3,sddl);
  // SYSTEM, Administrators and one account of this machine, no group.
  assert.deepEqual(trustees.map(who=>/^(?:LA|S-1-5-21-[\d-]+)$/.test(who)?'user':who).sort(),['BA','SY','user'],sddl);
 }finally{await rm(open,{recursive:true,force:true});}
});
