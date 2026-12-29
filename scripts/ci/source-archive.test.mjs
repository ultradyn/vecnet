import assert from 'node:assert/strict';
import {execFileSync} from 'node:child_process';
import {mkdtemp, mkdir, readFile, writeFile, access, rm} from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import {fileURLToPath, pathToFileURL} from 'node:url';
import test from 'node:test';
import {stageSource, restoreSource, sourceScopes} from './source-archive.mjs';

test('native source archive restores committed fixture bytes and sparse ancestor files without a checkout', async t => {
  const temp=await mkdtemp(path.join(os.tmpdir(),'ci source archive '));
  t.after(()=>rm(temp,{recursive:true,force:true}));
  const root=path.join(temp,'producer'), bundle=path.join(temp,'bundle'), destination=path.join(temp,'native');
  await mkdir(root); await mkdir(destination);
  const files={
    'go.mod':'module fixture\n', 'internal/cli/source_test.go':'package cli\n', 'internal/cli/testdata/input.txt':'first\nsecond\n',
    'docs/PROTOCOL.md':'ancestor file\n', 'docs/protocol/schema.json':'{}\n',
    'docs/connectors/local.md':'# Local\n',
    'scripts/root-helper.py':'print(1)\n', 'scripts/ci/guard.mjs':'export default 1;\n',
    'connectors/launcher/test/fixture.ts':'export {};\n',
    'docs/design/large.png':'not in the native sparse checkout',
  };
  for(const [name,bytes] of Object.entries(files)){
    await mkdir(path.dirname(path.join(root,name)),{recursive:true});
    await writeFile(path.join(root,name),bytes);
  }
  const git=args=>execFileSync('git',args,{cwd:root,encoding:'utf8'}).trim();
  git(['init','-q']); git(['add','.']);
  git(['-c','core.hooksPath=/dev/null','-c','commit.gpgsign=false','-c','user.name=CI','-c','user.email=ci@example.invalid','commit','-qm','fixture']);
  const sha=git(['rev-parse','HEAD']);
  await writeFile(path.join(root,'internal/cli/testdata/input.txt'),'dirty working copy');
  await writeFile(path.join(root,'internal/cli/testdata/untracked.txt'),'untracked');
  await stageSource(root,bundle);
  await assert.rejects(restoreSource(bundle,'0'.repeat(40),destination),/source/);
  await assert.rejects(access(path.join(destination,'go.mod')));
  await restoreSource(bundle,sha,destination);
  for(const [name,bytes] of Object.entries(files).filter(([name])=>!name.startsWith('docs/design/'))){
    assert.equal(await readFile(path.join(destination,name),'utf8'),bytes,name);
  }
  for(const name of ['.git','internal/cli/testdata/untracked.txt','docs/design/large.png']){
    await assert.rejects(access(path.join(destination,name)));
  }
  const bootstrap=path.join(temp,'bootstrap native'); await mkdir(bootstrap);
  execFileSync(process.execPath,[path.join(bundle,'restore-source.mjs'),'restore',bundle,sha],{cwd:bootstrap});
  assert.equal(await readFile(path.join(bootstrap,'internal/cli/testdata/input.txt'),'utf8'),files['internal/cli/testdata/input.txt']);
  const archive=path.join(bundle,'source.tar.gz'), bytes=await readFile(archive);
  await writeFile(archive,Buffer.concat([bytes,Buffer.from('corruption')]));
  const fresh=path.join(temp,'corrupt-native'); await mkdir(fresh);
  await assert.rejects(restoreSource(bundle,sha,fresh),/hash/);
  await assert.rejects(access(path.join(fresh,'go.mod')));
});

test('package source includes the release manifest and runtime comparison inputs without native Go fixtures', async t => {
  const temp=await mkdtemp(path.join(os.tmpdir(),'ci package source '));
  t.after(()=>rm(temp,{recursive:true,force:true}));
  const root=path.join(temp,'producer'), bundle=path.join(temp,'bundle'), destination=path.join(temp,'consumer');
  await mkdir(root); await mkdir(destination);
  const files={
    'package.json':'{"type":"module"}', 'npm/package.json':'{"version":"0.2.5"}',
    'connectors/launcher/src/main.ts':'export {};\n',
    'scripts/ci/audit.mjs':'export {};\n', 'scripts/npm/package.test.mjs':'export {};\n',
    'scripts/shared.mjs':'ancestor\n', 'internal/cli/fixture.txt':'go fixture\n',
    'futurecoverage/new_test.go':'package futurecoverage\n',
    'docs/protocol/schema.json':'{}\n',
    'docs/connectors/local.md':'# Local\n',
  };
  for(const [name,bytes] of Object.entries(files)){
    await mkdir(path.dirname(path.join(root,name)),{recursive:true});
    await writeFile(path.join(root,name),bytes);
  }
  const git=args=>execFileSync('git',args,{cwd:root,encoding:'utf8'}).trim();
  git(['init','-q']); git(['add','.']);
  git(['-c','core.hooksPath=/dev/null','-c','commit.gpgsign=false','-c','user.name=CI','-c','user.email=ci@example.invalid','commit','-qm','fixture']);
  const sha=git(['rev-parse','HEAD']);
  // Exercise the producer CLI as used by the package workflow, including paths with spaces.
  execFileSync(process.execPath,[fileURLToPath(new URL('./source-archive.mjs',import.meta.url)),'stage',bundle,'package'],{cwd:root});
  await restoreSource(bundle,sha,destination);
  for(const [name,bytes] of Object.entries(files).filter(([name])=>!name.startsWith('internal/')&&!name.startsWith('docs/')&&!name.startsWith('futurecoverage/'))){
    assert.equal(await readFile(path.join(destination,name),'utf8'),bytes,name);
  }
  for(const name of ['.git','internal/cli/fixture.txt','futurecoverage/new_test.go','docs/protocol/schema.json','docs/connectors/local.md'])await assert.rejects(access(path.join(destination,name)));
  await assert.rejects(stageSource(root,path.join(temp,'invalid'),'typo'),/scope/);
});

test('node source restores exact Windows Node/E2E folders from a partial target checkout and verifies sha and hash', async t => {
  assert.deepEqual(sourceScopes.node,['.github/workflows','connectors','docs/protocol','internal/envelope','npm','scripts']);
  const temp=await mkdtemp(path.join(os.tmpdir(),'ci node source '));
  t.after(()=>rm(temp,{recursive:true,force:true}));
  const origin=path.join(temp,'origin'), root=path.join(temp,'producer'), bundle=path.join(temp,'bundle'), destination=path.join(temp,'consumer');
  await mkdir(destination);
  const files={
    'go.mod':'module fixture\n',
    '.github/workflows/release.yml':'name: Release\n',
    'connectors/launcher/test/sample.test.ts':'export {};\n',
    'docs/PROTOCOL.md':'ancestor doc\n',
    'docs/protocol/schema.json':'{}\n',
    'internal/envelope/envelope.go':'package envelope\n',
    'internal/cli/other.go':'package cli\n',
    'cmd/vecnet/main.go':'package main\n',
    'npm/package.json':'{"version":"0.2.5"}\n',
    'scripts/ci/audit.test.mjs':'export {};\n',
    'scripts/windows/Get-ArtifactEvidence.Tests.ps1':'# ps1\n',
    'docs/design/large.png':'left out of target checkout\n',
  };
  for(const [name,bytes] of Object.entries(files)){
    await mkdir(path.dirname(path.join(origin,name)),{recursive:true});
    await writeFile(path.join(origin,name),bytes);
  }
  const git=(cwd,args)=>execFileSync('git',args,{cwd,encoding:'utf8',stdio:['ignore','pipe','pipe']}).trim();
  git(origin,['init','-q']); git(origin,['config','uploadpack.allowFilter','true']); git(origin,['add','.']);
  git(origin,['-c','core.hooksPath=/dev/null','-c','commit.gpgsign=false','-c','user.name=CI','-c','user.email=ci@example.invalid','commit','-qm','fixture']);
  // Mirror target's partial cone-mode sparse checkout and delete origin so any missing blob fails.
  git(temp,['clone','-q','--no-checkout','--filter=blob:none',pathToFileURL(origin).href,root]);
  git(root,['sparse-checkout','set','--cone','.github/workflows','cmd','internal','connectors','docs/protocol','scripts','npm']);
  git(root,['checkout','-q']);
  const sha=git(root,['rev-parse','HEAD']);
  assert.match(git(root,['rev-list','--objects','--all','--missing=print']),/^\?/m,'target checkout is partial');
  await rm(origin,{recursive:true,force:true});
  await writeFile(path.join(root,'scripts/ci/audit.test.mjs'),'dirty working copy\n');
  await writeFile(path.join(root,'scripts/ci/untracked.mjs'),'untracked\n');
  execFileSync(process.execPath,[fileURLToPath(new URL('./source-archive.mjs',import.meta.url)),'stage',bundle,'node'],{cwd:root});
  await assert.rejects(restoreSource(bundle,'0'.repeat(40),destination),/source/);
  await assert.rejects(access(path.join(destination,'npm/package.json')));
  await restoreSource(bundle,sha,destination);
  const included=['go.mod','.github/workflows/release.yml','connectors/launcher/test/sample.test.ts','docs/PROTOCOL.md','docs/protocol/schema.json','internal/envelope/envelope.go','npm/package.json','scripts/ci/audit.test.mjs','scripts/windows/Get-ArtifactEvidence.Tests.ps1'];
  for(const name of included)assert.equal(await readFile(path.join(destination,name),'utf8'),files[name],name);
  for(const name of ['.git','internal/cli/other.go','cmd/vecnet/main.go','docs/design/large.png','scripts/ci/untracked.mjs']){
    await assert.rejects(access(path.join(destination,name)),name);
  }
  const archive=path.join(bundle,'source.tar.gz'), bytes=await readFile(archive);
  await writeFile(archive,Buffer.concat([bytes,Buffer.from('corrupt')]));
  const fresh=path.join(temp,'corrupt-node'); await mkdir(fresh);
  await assert.rejects(restoreSource(bundle,sha,fresh),/hash/);
  await assert.rejects(access(path.join(fresh,'npm/package.json')));
});

test('the archive of a partial checkout needs nothing from the remote', async t => {
  const temp=await mkdtemp(path.join(os.tmpdir(),'ci partial source '));
  t.after(()=>rm(temp,{recursive:true,force:true}));
  const origin=path.join(temp,'origin'), root=path.join(temp,'producer'), bundle=path.join(temp,'bundle'), destination=path.join(temp,'native');
  await mkdir(destination);
  const files={'go.mod':'module fixture\n','internal/cli/source_test.go':'package cli\n','docs/design/large.png':'left out of the checkout\n'};
  for(const [name,bytes] of Object.entries(files)){
    await mkdir(path.dirname(path.join(origin,name)),{recursive:true});
    await writeFile(path.join(origin,name),bytes);
  }
  const git=(cwd,args)=>execFileSync('git',args,{cwd,encoding:'utf8',stdio:['ignore','pipe','pipe']}).trim();
  git(origin,['init','-q']); git(origin,['config','uploadpack.allowFilter','true']); git(origin,['add','.']);
  git(origin,['-c','core.hooksPath=/dev/null','-c','commit.gpgsign=false','-c','user.name=CI','-c','user.email=ci@example.invalid','commit','-qm','fixture']);
  // As actions/checkout does it: no blobs, then only those of the sparse folders.
  git(temp,['clone','-q','--no-checkout','--filter=blob:none',pathToFileURL(origin).href,root]);
  git(root,['sparse-checkout','set','--cone','internal']); git(root,['checkout','-q']);
  const sha=git(root,['rev-parse','HEAD']);
  assert.match(git(root,['rev-list','--objects','--all','--missing=print']),/^\?/m,'the checkout is partial');
  await rm(origin,{recursive:true,force:true});
  await stageSource(root,bundle);
  await restoreSource(bundle,sha,destination);
  assert.equal(await readFile(path.join(destination,'internal/cli/source_test.go'),'utf8'),files['internal/cli/source_test.go']);
  await assert.rejects(access(path.join(destination,'docs/design/large.png')));
});

for(const scenario of [
  {name:'Go archive rejects a committed future test package outside its selected scope', files:['futurecoverage/new_test.go'], sparse:false},
  {name:'Go archive rejects an included committed Go file absent from the sparse producer', files:['internal/new_test.go'], sparse:true},
  {name:'Go archive rejects a committed Go path replaced by a directory', files:['internal/new_test.go'], directory:true},
  {name:'Go archive reports every omitted Go path before publishing files', files:['futurecoverage/first_test.go','futurecoverage/second_test.go'], sparse:false},
]) {
  test(scenario.name,async t=>{
    const temp=await mkdtemp(path.join(os.tmpdir(),'ci source coverage '));
    t.after(()=>rm(temp,{recursive:true,force:true}));
    const root=path.join(temp,'producer'), bundle=path.join(temp,'bundle');
    await mkdir(root);
    await writeFile(path.join(root,'go.mod'),'module fixture\n');
    for(const file of scenario.files){
      await mkdir(path.dirname(path.join(root,file)),{recursive:true});
      await writeFile(path.join(root,file),'package fixture\n');
    }
    const git=args=>execFileSync('git',args,{cwd:root,encoding:'utf8'}).trim();
    git(['init','-q']); git(['add','.']);
    git(['-c','core.hooksPath=/dev/null','-c','commit.gpgsign=false','-c','user.name=CI','-c','user.email=ci@example.invalid','commit','-qm','fixture']);
    if(scenario.sparse){
      git(['sparse-checkout','init','--no-cone']);
      git(['sparse-checkout','set','/go.mod']);
      await assert.rejects(access(path.join(root,scenario.files[0])));
    }
    if(scenario.directory){
      await rm(path.join(root,scenario.files[0]));
      await mkdir(path.join(root,scenario.files[0]));
    }
    await assert.rejects(stageSource(root,bundle),error=>{
      assert.match(error.message,/Go source omitted/);
      for(const file of scenario.files)assert.ok(error.message.includes(file),file);
      return true;
    });
    for(const file of ['source.tar.gz','source.json','restore-source.mjs']){
      await assert.rejects(access(path.join(bundle,file)));
    }
  });
}
