// The steps of release.yml name each group; audit.mjs and audit.test.mjs compare them.
export const nodeGroups = 12;
export const e2eGroups = 2;
export const nodeJobGroups = {
 'test-node (ubuntu-24.04)': [],
 'test-node-ui (ubuntu-24.04)': [],
 'test-node-extra-1 (ubuntu-24.04)': [0, 1],
 'test-node-extra-2 (ubuntu-24.04)': [2, 3],
 'test-node-extra-3 (ubuntu-24.04)': [4, 5],
 'test-node-extra-4 (ubuntu-24.04)': [6, 7],
 'test-node-extra-5 (ubuntu-24.04)': [8, 9],
 'test-node-extra-6 (ubuntu-24.04)': [10],
 'test-e2e (ubuntu-24.04)': [11],
 'test-node (windows-2025)': [0, 1],
 'test-node-extra-1 (windows-2025)': [2, 3],
 'test-node-extra-2 (windows-2025)': [4, 5],
 'test-node-extra-3 (windows-2025)': [6, 7],
 'test-e2e (windows-2025)': [8, 9, 10, 11],
 'test-node (windows-11-arm)': [0, 1, 2, 3],
 'test-node-extra-1 (windows-11-arm)': [4, 5],
 'test-node-extra-2 (windows-11-arm)': [6, 7],
 'test-e2e (windows-11-arm)': [8, 9, 10, 11],
};

// Connector files that invoke vecnet on Linux must land in a group whose job
// installs native-linux-x64 (test-e2e (ubuntu-24.04)). Discovery still supplies
// every file; this only restricts group placement on Linux.
export const linuxBinaryFiles = ['connectors/launcher/test/windows-platform.test.ts'];
const linuxBinarySet = new Set(linuxBinaryFiles);

// Runtime discovery supplies every file. Measurements only choose placement;
// unknown files are whole tasks with a positive conservative cost.
export function planNode(files, profile = {}, { platform } = {}) {
 if(new Set(files).size!==files.length)throw new Error('duplicate Node inventory');
 const linuxBinaryGroups=platform==='linux'?new Set(nodeJobGroups['test-e2e (ubuntu-24.04)']):undefined;
 const work=files.flatMap(file=>{
  const normalized=file.replaceAll('\\','/');
  const row=profile[normalized]??{seconds:5};
  // Shards of a file never share a group, so there are at most as many as groups.
  // One cost for the whole file, spread evenly over its shards, or a list with one for each.
  const each=Array.isArray(row.seconds)?row.seconds:undefined,shards=each?.length??row.shards??1;
  if(!Number.isInteger(shards)||shards<1||shards>nodeGroups||(each&&row.shards!==undefined)||!(each??[row.seconds]).every(n=>Number.isFinite(n)&&n>0))throw new Error('invalid Node cost/shards');
  const binaryOnly=Boolean(linuxBinaryGroups&&linuxBinarySet.has(normalized));
  return Array.from({length:shards},(_,shard)=>({file,shard,shards,seconds:each?each[shard]:row.seconds/shards,binaryOnly}));
 }).sort((a,b)=>b.seconds-a.seconds||a.file.localeCompare(b.file)||a.shard-b.shard);
 const groups=Array.from({length:nodeGroups},(_,index)=>({index,load:0,tasks:[]}));
 for(const task of work){
  const available=groups.filter(g=>(!task.binaryOnly||linuxBinaryGroups.has(g.index))&&!g.tasks.some(t=>t.file===task.file));
  if(!available.length)throw new Error(`no eligible group for ${task.file}`);
  available.sort((a,b)=>a.load-b.load||a.index-b.index);
  const {binaryOnly,...placed}=task;
  available[0].tasks.push(placed);available[0].load+=placed.seconds;
 }
 return groups.map(g=>g.tasks);
}
// Each Codex engine file keeps about one CPU busy. With a third file at once on
// a hosted Linux runner the files took 5 % longer in all. On Windows the
// workspace tests mostly start Git processes, one after the other.
export const nodeWorkers = (platform, env=process.env) => env.GITHUB_ACTIONS==='true'&&(platform==='linux'||platform==='win32')?3:2;
