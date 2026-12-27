// The steps of release.yml name each group; audit.test.mjs compares them.
export const nodeGroups = 6;

// Runtime discovery supplies every file. Measurements only choose placement;
// unknown files are whole tasks with a positive conservative cost.
export function planNode(files, profile = {}) {
 if(new Set(files).size!==files.length)throw new Error('duplicate Node inventory');
 const work=files.flatMap(file=>{
  const row=profile[file.replaceAll('\\','/')]??{seconds:5};
  // Shards of a file never share a group, so there are at most as many as groups.
  // One cost for the whole file, spread evenly over its shards, or a list with one for each.
  const each=Array.isArray(row.seconds)?row.seconds:undefined,shards=each?.length??row.shards??1;
  if(!Number.isInteger(shards)||shards<1||shards>nodeGroups||(each&&row.shards!==undefined)||!(each??[row.seconds]).every(n=>Number.isFinite(n)&&n>0))throw new Error('invalid Node cost/shards');
  return Array.from({length:shards},(_,shard)=>({file,shard,shards,seconds:each?each[shard]:row.seconds/shards}));
 }).sort((a,b)=>b.seconds-a.seconds||a.file.localeCompare(b.file)||a.shard-b.shard);
 const groups=Array.from({length:nodeGroups},()=>({load:0,tasks:[]}));
 for(const task of work){
  const available=groups.filter(g=>!g.tasks.some(t=>t.file===task.file));
  available.sort((a,b)=>a.load-b.load||groups.indexOf(a)-groups.indexOf(b));
  available[0].tasks.push(task);available[0].load+=task.seconds;
 }
 return groups.map(g=>g.tasks);
}
// Each Codex engine file keeps about one CPU busy. With a third file at once on
// a hosted Linux runner the files took 5 % longer in all. On Windows the
// workspace tests mostly start Git processes, one after the other.
export const nodeWorkers = (platform, env=process.env) => env.GITHUB_ACTIONS==='true'&&(platform==='linux'||platform==='win32')?3:2;
