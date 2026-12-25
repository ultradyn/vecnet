// Windows Go, Node and e2e jobs: put the test files on the runner's work disk,
// not in the package tests, which install as a user would. The same Go
// tests took about a third of the time there that they took on the system disk.
// Launcher tests refuse a directory with a parent that other users can write
// to, and the runner's workspace has one, so this is a private directory at the
// root of the work disk.
import {execFileSync} from 'node:child_process';
import {appendFile, mkdtemp} from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import {fileURLToPath} from 'node:url';

export function temporaryBase(work,system) {
 const drive=/^[a-z]:\\/i;
 if(!drive.test(work??'')||work.slice(0,2).toLowerCase()===system.slice(0,2).toLowerCase())return undefined;
 return work.slice(0,3);
}
export async function privateDirectory(base) {
 const directory=await mkdtemp(path.join(base,'vecnet-ci-'));
 // The entries that the system's own temporary directory has: this user,
 // SYSTEM and Administrators, and nothing from the parent.
 const full=who=>`${who}:(OI)(CI)F`;
 execFileSync('icacls.exe',[directory,'/inheritance:r','/grant:r',full(`${process.env.USERDOMAIN}\\${os.userInfo().username}`),full('*S-1-5-18'),full('*S-1-5-32-544')],{stdio:['ignore','ignore','inherit']});
 return directory;
}
export async function exportTemporary(directory,file) {
 if(!file)throw new Error('GITHUB_ENV is required to export the temporary directory');
 if(!/^[a-z]:\\[^\r\n]+$/i.test(directory))throw new Error('invalid temporary directory');
 await appendFile(file,`TEMP=${directory}\nTMP=${directory}\n`);
}
if(process.argv[1]&&path.resolve(process.argv[1])===fileURLToPath(import.meta.url)) {
 if(process.platform!=='win32')throw new Error('Windows only');
 const base=temporaryBase(process.env.RUNNER_TEMP,os.tmpdir());
 if(base) {
  const directory=await privateDirectory(base);
  await exportTemporary(directory,process.env.GITHUB_ENV);
  console.log(`Test files go to ${directory}`);
 } else console.log(`Test files stay in ${os.tmpdir()}`);
}
