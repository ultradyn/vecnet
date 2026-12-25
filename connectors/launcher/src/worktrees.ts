import { lstat, mkdtemp, opendir, readdir, realpath, rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { isAbsolute, join, relative, resolve, sep, toNamespacedPath } from 'node:path';
import type { PluginContext } from './backend.ts';

const windows = process.platform === 'win32';
// Reading every file of a large tree, or deleting it, takes minutes on a busy disk.
const LONG_MS = 10 * 60000;
// The agent could write the repository's configuration: run no hook and no file monitor that it names, believe no cache, and tell
// names apart by case where the file system does. Git has no such switch for a clean filter.
const options = ['core.fsmonitor=false', 'core.hooksPath=/dev/null', 'core.untrackedCache=false', 'core.splitIndex=false', 'index.sparse=false',
  ...(windows ? [] : ['core.ignoreCase=false'])].flatMap(option => ['-c', option]);
// Each option overrides configuration that hides files. Without the locks Git does not write to the index.
const status = ['--no-optional-locks', 'status', '--porcelain', '-z', '--no-renames', '--untracked-files=all', '--ignore-submodules=none'];
const none = (error: unknown): never[] => {
  if (['ENOENT', 'ENOTDIR'].includes(String((error as NodeJS.ErrnoException).code))) return [];
  throw error;
};

/** Git as every cleanup runs it in a directory. Throws unless it succeeds. */
export function cleanupGit(ctx: PluginContext, cwd: string) {
  return async (args: string[], timeoutMs = 60000, env?: Record<string, string>): Promise<string> => {
    const r = await ctx.exec(['git', ...options, '-C', cwd, ...args], { timeoutMs, env });
    if (r.code !== 0) throw new Error('workspace git operation failed');
    return r.stdout.replace(/\r?\n$/, ''); // A name can end with a space.
  };
}
type Git = ReturnType<typeof cleanupGit>;

/** Why removing the worktree of a finished job would delete work: undefined when all that is in it is in its last commit or
 * ignored by Git. Every backend asks this right before it removes one. Throws when it cannot be told: then the workspace stays. */
export async function unsavedWork(ctx: PluginContext, workspace: string): Promise<string | undefined> {
  const git = cleanupGit(ctx, workspace);
  if (!await isTop(git, workspace)) return 'workspace_mismatch';
  if (await hasChanges(git, workspace)) return 'dirty_workspace';
  const common = relative(await realpath(workspace), await realpath(resolve(workspace, await git(['rev-parse', '--git-common-dir']))));
  if (common !== '..' && !common.startsWith('..' + sep) && !isAbsolute(common)) return 'nested_repository';
  if (await hasSubmoduleFiles(git, workspace)) return 'submodule_not_empty';
  if (await hasInnerRepository(workspace)) return 'nested_repository';
  if (await differsFromCommit(git)) return 'files_hidden_from_status';
}

/** Whether a temporary workspace holds nothing but the launcher's own first commit. Its repository goes with it, so commits, a
 * stash, ignored files and what its other worktrees and submodules keep there count as well. */
export async function isUntouched(ctx: PluginContext, workspace: string): Promise<boolean> {
  const names = await readdir(workspace), dotGit = join(workspace, '.git');
  if (names.length !== 1 || names[0] !== '.git' || !(await lstat(dotGit)).isDirectory()) return false;
  const git = cleanupGit(ctx, workspace);
  if (!await isTop(git, workspace) || await hasChanges(git, workspace)) return false;
  if (await git(['rev-list', '--all', '--reflog', '--count']) !== '1') return false;
  for (const kept of ['worktrees', 'modules']) if ((await readdir(join(dotGit, kept)).catch(none)).length) return false;
  return true;
}

/** Never forces: Git looks for changes once more itself. */
export async function removeWorktree(ctx: PluginContext, repo: string, workspace: string): Promise<void> {
  await cleanupGit(ctx, repo)(['worktree', 'remove', '--', workspace], LONG_MS);
}

/** Changes that a stopped merge or rebase put aside, patches that "git am" still has to apply, and the notes of a stopped
 * "git notes merge" count too: they go with the worktree, and status does not show them. */
async function hasChanges(git: Git, workspace: string): Promise<boolean> {
  if (await git(status, LONG_MS) || await git(['rev-parse', '--revs-only', 'MERGE_AUTOSTASH'])) return true;
  for (const stopped of ['rebase-merge', 'rebase-apply', 'NOTES_MERGE_WORKTREE']) {
    if ((await readdir(resolve(workspace, await git(['rev-parse', '--git-path', stopped]))).catch(none)).length) return true;
  }
  return false;
}

/** Whether Git takes the workspace itself for the top of its files, and not a directory above it or one that core.worktree names. */
async function isTop(git: Git, workspace: string): Promise<boolean> {
  return await realpath(await git(['rev-parse', '--show-toplevel'])) === await realpath(workspace);
}

/** Compares every file with the last commit through an index that knows nothing yet. Marks such as assume-unchanged, a file
 * monitor and old file times hide a change only in the index of the workspace. */
async function differsFromCommit(git: Git): Promise<boolean> {
  const dir = await mkdtemp(join(tmpdir(), 'vecnet-index-')), env = { GIT_INDEX_FILE: join(dir, 'index') };
  try {
    const full = ['-c', 'core.sparseCheckout=false'];
    await git([...full, 'read-tree', 'HEAD'], LONG_MS, env);
    // An absent file is no work. The status before this one shows a deletion; what is left is what a sparse checkout leaves out.
    // It also shows every new file. This one would take ignored files for new when their .gitignore is among what is left out.
    return (await git([...full, ...status, '--untracked-files=no'], LONG_MS, env)).split('\0').some(entry => entry && !entry.startsWith(' D '));
  } finally { await rm(dir, { recursive: true, force: true }); }
}

/** "worktree add" leaves the directory of a submodule empty, and Git shows no file that is written there. */
async function hasSubmoduleFiles(git: Git, workspace: string): Promise<boolean> {
  for (const entry of (await git(['ls-tree', '-r', '-d', '-z', 'HEAD'], LONG_MS)).split('\0')) {
    if (!entry.startsWith('160000 ')) continue;
    const name = entry.slice(entry.indexOf('\t') + 1);
    // The output is read as UTF-8, which a name need not be: that directory cannot be looked up.
    if (name.includes('\uFFFD') || (await readdir(join(workspace, name)).catch(none)).length) return true;
  }
  return false;
}

/** Whether a repository or another worktree lies anywhere below the workspace, in ignored directories too: whatever has a .git. */
async function hasInnerRepository(workspace: string): Promise<boolean> {
  const root = Buffer.from(toNamespacedPath(workspace)), slash = Buffer.from(sep), open = [root];
  // To open "directory/." takes the right to enter it. Without that Git only warns that it cannot look at the files there.
  const itself = Buffer.from(windows ? '' : '/.');
  for (let dir = open.pop(); dir; dir = open.pop()) {
    // In parts, so that a directory with very many names does not hold up the launcher. Names are bytes: they need not be UTF-8.
    for await (const entry of await opendir(Buffer.concat([dir, itself]), { encoding: 'buffer' as BufferEncoding, bufferSize: 256 })) {
      const bytes = entry.name as unknown as Buffer, name = bytes.toString('latin1');
      if (dir === root && name === '.git') continue;
      if (name.toLowerCase() === '.git') return true;
      if (entry.isDirectory()) open.push(Buffer.concat([dir, slash, bytes]));
    }
  }
  return false;
}
