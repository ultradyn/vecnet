import { lstat, mkdir, realpath, rmdir } from 'node:fs/promises';
import { homedir } from 'node:os';
import { isAbsolute, join, resolve, dirname, basename } from 'node:path';
import { hasNestedWorktree, userHome } from '../../backend.ts';
import type { LaunchSpec, PluginContext, ResolvedProject } from '../../backend.ts';

export const workspaceModes = ['worktree', 'project-root', 'temp'] as const;
export type WorkspaceMode = typeof workspaceModes[number];
// Local extension until cx lands the shared allocation contract. Never interpret
// project.repoRoot as an already allocated job directory.
export type AcpResolvedProject = ResolvedProject & { scratch?: boolean };
export type AcpLaunchSpec = Omit<LaunchSpec, 'project'> & { project: AcpResolvedProject; workspaceMode?: WorkspaceMode };
export interface Workspace { mode: WorkspaceMode; path: string; repo?: string; branch?: string }
export function workspaceRoot(configured?: string): string {
  const root = configured ?? join(userHome(process.env) ?? homedir(), '.cache', 'vecnet-launcher', 'workspaces');
  if (!isAbsolute(root)) throw new Error('acp_workspace_root_must_be_absolute');
  return resolve(root);
}
export async function git(ctx: PluginContext, args: string[], signal?: AbortSignal, timeoutMs = 60000): Promise<string> {
  const r = await ctx.exec(['git', ...args], { timeoutMs, signal });
  if (r.code !== 0) throw new Error('acp_workspace_git_failed');
  return r.stdout.replace(/\r?\n$/, ''); // A name can end with a space.
}
async function prospectiveCanonical(path: string): Promise<string> {
  try { return await realpath(path); }
  catch (error) {
    if ((error as NodeJS.ErrnoException).code !== 'ENOENT') throw error;
    const parent = dirname(path);
    if (parent === path) throw error;
    return join(await prospectiveCanonical(parent), basename(path));
  }
}
const there = (path: string | Buffer): Promise<boolean> => lstat(path).then(() => true, error => (error as NodeJS.ErrnoException).code !== 'ENOENT');
/** intend() gets the worktree before Git makes it: a "worktree add" that fails can leave files, and cleanup needs to know them. */
export async function allocate(spec: AcpLaunchSpec, root: string, ctx: PluginContext, signal?: AbortSignal, intend?: (ws: Workspace) => void): Promise<Workspace> {
  const mode = spec.workspaceMode ?? 'worktree';
  if (!workspaceModes.includes(mode)) throw new Error('acp_workspace_mode_unsupported');
  if (!/^job_[A-Za-z0-9_]+$/.test(spec.jobId)) throw new Error('acp_invalid_job');
  if (mode === 'temp' ? spec.project.scratch !== true : spec.project.scratch !== undefined && spec.project.scratch !== false) throw new Error('acp_workspace_scratch_mismatch');
  if (mode === 'temp') {
    const canonical = await prospectiveCanonical(root);
    if (canonical === '/tmp' || canonical.startsWith('/tmp/')) throw new Error('acp_temp_root_forbidden_under_tmp');
  }
  if (mode === 'project-root') {
    const repo = await realpath(spec.project.repoRoot);
    if (!isAbsolute(spec.project.repoRoot) || resolve(spec.project.repoRoot) !== repo) throw new Error('acp_project_root_must_be_canonical');
    // Read only: retain its current branch, including a detached HEAD.
    const branch = await git(ctx, ['-C', repo, 'branch', '--show-current'], signal);
    return { mode, path: repo, repo, ...(branch ? { branch } : {}) };
  }
  await mkdir(root, { recursive: true, mode: 0o700 });
  if (await realpath(root) !== root) throw new Error('acp_workspace_root_must_be_canonical');
  const path = join(root, spec.jobId);
  if (mode === 'temp') {
    // Exclusive mkdir prevents adopting an old job's directory. No alias repo
    // lookup, Git init, branch creation, or shared repo mutation in this mode.
    // Only the explicit project.scratch flag authorizes temp allocation.
    await mkdir(path, { mode: 0o700 });
    return { mode, path };
  }
  const repo = await realpath(spec.project.repoRoot), branch = `launch/${spec.jobId}`;
  const base = await git(ctx, ['-C', repo, 'rev-parse', '--verify', '--end-of-options', `${spec.project.baseRef}^{commit}`], signal);
  const ws: Workspace = { mode, path, repo, branch };
  if (await there(path)) throw new Error('acp_workspace_exists'); // Cleanup may remove only what this launch makes.
  intend?.(ws);
  await git(ctx, ['-C', repo, 'worktree', 'add', '-b', branch, '--', path, base], signal);
  return ws;
}
// A large ignored tree on a busy disk takes minutes to delete.
const REMOVE_MS = 10 * 60000;
/** Whether a file is marked assume-unchanged (small letter) or skip-worktree (S): "git status" does not say that it changed.
 * A sparse checkout puts the second mark on every file it leaves out, so an absent one does not count. */
async function hidesFiles(run: (args: string[]) => Promise<string>, path: string): Promise<boolean> {
  // The output is read as UTF-8, which a name need not be. Quoted, it is plain ASCII with every byte.
  for (const line of (await run(['-c', 'core.quotePath=true', '-C', path, 'ls-files', '-v'])).split('\n')) {
    if (/^[a-z] /.test(line)) return true;
    if (line.startsWith('S ') && await there(Buffer.concat([Buffer.from(join(path, '/')), unquote(line.slice(2))]))) return true;
  }
  return false;
}
const escapes: Record<string, string> = { a: '\x07', b: '\b', t: '\t', n: '\n', v: '\v', f: '\f', r: '\r' };
/** The bytes of a name that Git put in quotes. */
function unquote(name: string): Buffer {
  if (!name.startsWith('"')) return Buffer.from(name);
  return Buffer.from(name.slice(1, -1).replace(/\\([0-7]{3}|.)/g, (_, c: string) => c.length === 3 ? String.fromCharCode(parseInt(c, 8)) : escapes[c] ?? c), 'latin1');
}
/** Removes the workspace of a job whose process is known to be gone. Never forces: whatever cannot be proved clean stays.
 * begun: Git was asked before to remove it, so changes can be the rest of that. begin() saves this first, for a launcher that ends meanwhile. */
export async function reclaim(ws: Workspace, jobId: string, root: string, ctx: PluginContext, begun: boolean, begin: () => void): Promise<{ removed: boolean; reason?: string; path?: string }> {
  const kept = (reason: string) => begun ? { removed: false, reason: 'removal_failed', path: ws.path } : { removed: false, reason };
  if (ws.mode === 'project-root') return kept('project_root_retained');
  let real: string;
  try { real = await realpath(ws.path); }
  catch (error) { return (error as NodeJS.ErrnoException).code === 'ENOENT' ? { removed: false, reason: 'missing_workspace_metadata' } : kept('workspace_unverifiable'); }
  if (ws.path !== join(root, jobId) || real !== ws.path) return kept('workspace_mismatch');
  if (ws.mode === 'temp') {
    // Not a repository, so nothing tells an agent's output from leftovers: only an empty directory goes.
    try { await rmdir(ws.path); return { removed: true }; }
    catch (error) { return ['ENOTEMPTY', 'EEXIST'].includes(String((error as NodeJS.ErrnoException).code)) ? { removed: false, reason: 'temp_workspace_not_empty', path: ws.path } : kept('workspace_unverifiable'); }
  }
  const { repo, branch } = ws;
  if (!repo || !branch) return kept('missing_workspace_metadata');
  // The agent could write the repository's configuration: run no hook and no file monitor that it names. Git has no such switch for a clean filter.
  const run = (args: string[], timeoutMs?: number) => git(ctx, ['-c', 'core.fsmonitor=false', '-c', 'core.hooksPath=/dev/null', ...args], undefined, timeoutMs);
  try {
    if (resolve(await run(['-C', ws.path, 'rev-parse', '--show-toplevel'])) !== ws.path) return kept('workspace_mismatch');
    if (await run(['-C', ws.path, 'branch', '--show-current']) !== branch) return kept('branch_mismatch');
    await run(['-C', repo, 'show-ref', '--verify', '--quiet', 'refs/heads/' + branch]);
    // Both options override Git configuration that hides files; "worktree remove" checks again, but follows that configuration.
    if (await run(['-C', ws.path, 'status', '--porcelain', '--untracked-files=normal', '--ignore-submodules=none'])) return kept('dirty_workspace');
    if (await hidesFiles(run, ws.path)) return kept('files_hidden_from_status');
    if (await hasNestedWorktree(ws.path)) return kept('nested_worktree');
    begin(); begun = true;
    await run(['-C', repo, 'worktree', 'remove', '--', ws.path], REMOVE_MS);
    return { removed: true };
  } catch { return kept('workspace_unverifiable'); }
}
