import { lstat, readdir, readFile, realpath, stat } from 'node:fs/promises';
import { dirname, isAbsolute, join, relative, resolve, sep } from 'node:path';
import type { PluginContext } from './backend.ts';

// Reading every file of a large tree, or deleting it, takes minutes on a busy disk.
const LONG_MS = 10 * 60000;
// The agent could write the repository's configuration: run no hook and no file monitor that it names, believe no cache, and tell
// names apart by case where the file system does. Git has no such switch for a clean filter.
const options = ['core.fsmonitor=false', 'core.hooksPath=/dev/null', 'core.untrackedCache=false', 'core.splitIndex=false', 'index.sparse=false',
  ...(process.platform === 'win32' ? [] : ['core.ignoreCase=false'])].flatMap(option => ['-c', option]);
// Each option overrides configuration that hides files. Without the locks Git does not write to the index.
const status = ['--no-optional-locks', 'status', '--porcelain', '-z', '--no-renames', '--untracked-files=all', '--ignore-submodules=none'];

/** Git as every cleanup runs it in a workspace. Throws unless it succeeds. */
export function cleanupGit(ctx: PluginContext, workspace: string) {
  return async (args: string[], timeoutMs = 60000, env?: Record<string, string>): Promise<string> => {
    const r = await ctx.exec(['git', ...options, '-C', workspace, ...args], { timeoutMs, env });
    if (r.code !== 0) throw new Error('workspace git operation failed');
    return r.stdout.replace(/\r?\n$/, ''); // A name can end with a space.
  };
}

/** Whether a temporary workspace holds nothing but the launcher's own first commit. Its repository goes with it, so commits, a
 * stash, ignored files and what its other worktrees and submodules keep there count as well. */
export async function isUntouched(ctx: PluginContext, workspace: string): Promise<boolean> {
  const names = await readdir(workspace), dotGit = join(workspace, '.git');
  if (names.length !== 1 || names[0] !== '.git' || !(await lstat(dotGit)).isDirectory()) return false;
  const git = cleanupGit(ctx, workspace);
  if (resolve(await git(['rev-parse', '--show-toplevel'])) !== workspace || await git(status, LONG_MS)) return false;
  if (await git(['rev-list', '--all', '--reflog', '--count']) !== '1') return false;
  for (const kept of ['worktrees', 'modules']) {
    if ((await readdir(join(dotGit, kept)).catch(error => { if (gone(error)) return []; throw error; })).length) return false;
  }
  return true;
}

const gone = (error: unknown): boolean => ['ENOENT', 'ENOTDIR'].includes(String((error as NodeJS.ErrnoException).code));
// A path need not be UTF-8. As latin1 text it keeps every byte, and the functions of node:path work on it.
const bytes = (path: string): Buffer => Buffer.from(path, 'latin1');
const real = async (path: string): Promise<string> => (await realpath(bytes(path), { encoding: 'buffer' })).toString('latin1');
const line = async (path: string): Promise<string> => (await readFile(bytes(path), 'latin1')).replace(/\r?\n$/, '');

/** Why removing a worktree or a repository of a finished job would delete work that is in no commit; undefined when it would
 * not. Every backend asks this right before it removes one. Throws when it cannot be told: then the workspace stays. */
export async function unsavedWork(git: (args: string[]) => Promise<string>, workspace: string): Promise<string | undefined> {
  // Both options override Git configuration that hides files; "worktree remove" checks again, but follows that configuration.
  if (await git(['-C', workspace, 'status', '--porcelain', '--untracked-files=normal', '--ignore-submodules=none'])) return 'dirty_workspace';
  if (await hidesFiles(git, workspace)) return 'files_hidden_from_status';
  try { if (await hasNestedWorktree(workspace)) return 'nested_worktree'; }
  catch (error) { if (error instanceof DamagedRecord) return 'worktree_record_damaged'; throw error; }
}

/** Whether a file is marked assume-unchanged (small letter) or skip-worktree (S): "git status" does not say that it changed.
 * A sparse checkout puts the second mark on every file it leaves out, so an absent one does not count. */
async function hidesFiles(git: (args: string[]) => Promise<string>, workspace: string): Promise<boolean> {
  const list = ['-c', 'core.quotePath=true', '-C', workspace, 'ls-files', '-v'];
  let names = (await git([...list, '-z'])).split('\0'), name = (text: string): Buffer => Buffer.from(text);
  // The output is read as UTF-8, which a name need not be. Quoted it is plain ASCII with every byte, but up to four times as long.
  if (names.some(entry => entry.startsWith('S ') && entry.includes('\uFFFD'))) { names = (await git(list)).split('\n'); name = unquote; }
  for (const entry of names) {
    if (/^[a-z] /.test(entry)) return true;
    if (!entry.startsWith('S ')) continue;
    const file = Buffer.concat([Buffer.from(join(workspace, sep)), name(entry.slice(2))]);
    if (await lstat(file).then(() => true, error => !gone(error))) return true;
  }
  return false;
}
const escapes: Record<string, string> = { a: '\x07', b: '\b', t: '\t', n: '\n', v: '\v', f: '\f', r: '\r' };
/** The bytes of a name that Git put in quotes. */
function unquote(name: string): Buffer {
  if (!name.startsWith('"')) return Buffer.from(name);
  return Buffer.from(name.slice(1, -1).replace(/\\([0-7]{3}|.)/g, (_, c: string) => c.length === 3 ? String.fromCharCode(parseInt(c, 8)) : escapes[c] ?? c), 'latin1');
}

class DamagedRecord extends Error {}
/** Whether another worktree of the repository lies below the workspace. "git status" does not show one in an ignored
 * directory. Reads the files in which Git keeps its worktrees (gitrepository-layout), because its list can be cut, and before
 * Git 2.36 a line break in a path cannot be told there. Throws when they cannot be read, when a path in them cannot be
 * followed, and when they do not name the workspace itself. */
export async function hasNestedWorktree(workspace: string): Promise<boolean> {
  const root = await real(Buffer.from(workspace).toString('latin1'));
  let own = join(root, '.git');
  if (!(await stat(bytes(own))).isDirectory()) {
    const link = await line(own);
    if (!link.startsWith('gitdir: ')) throw new Error('workspace is not a worktree');
    own = resolve(root, link.slice('gitdir: '.length));
  }
  own = await real(own); // The path in commondir starts there, also when .git is a link.
  // Only the directory of a linked worktree has this file. Without it the workspace is the main worktree.
  const shared = await line(join(own, 'commondir')).catch(error => { if (gone(error)) return undefined; throw error; });
  let known = shared === undefined;
  const common = shared === undefined ? own : await real(resolve(own, shared));
  const below = (path: string): boolean => {
    const rest = relative(root, path);
    return !!rest && rest !== '..' && !rest.startsWith('..' + sep) && !isAbsolute(rest);
  };
  if (!known && below(common)) return true; // The repository itself is in the workspace.
  const records = join(common, 'worktrees');
  for (const name of await readdir(bytes(records), 'latin1').catch(error => { if (gone(error)) return []; throw error; })) {
    let path: string;
    try { path = await line(join(records, name, 'gitdir')); }
    catch (error) { if (gone(error)) continue; throw error; } // Git has just removed it, or it is no worktree.
    if (!/[\\/]\.git$/.test(path)) throw new DamagedRecord('worktree record is damaged');
    path = dirname(resolve(records, name, path)); // Git 2.48 can write a relative one.
    try { path = await real(path); } // Git may know it by a path through a link.
    catch (error) { if (gone(error)) continue; throw error; }
    if (path === root) known = true;
    else if (below(path)) return true;
  }
  if (!known) throw new Error('workspace is not a worktree');
  return false;
}
