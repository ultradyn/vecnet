import { readdir, readFile, realpath, stat } from 'node:fs/promises';
import { dirname, isAbsolute, join, relative, resolve, sep } from 'node:path';

const gone = (error: unknown): boolean => ['ENOENT', 'ENOTDIR'].includes(String((error as NodeJS.ErrnoException).code));
// A path need not be UTF-8. As latin1 text it keeps every byte, and the functions of node:path work on it.
const bytes = (path: string): Buffer => Buffer.from(path, 'latin1');
const real = async (path: string): Promise<string> => (await realpath(bytes(path), { encoding: 'buffer' })).toString('latin1');
const line = async (path: string): Promise<string> => (await readFile(bytes(path), 'latin1')).replace(/\r?\n$/, '');

/** Whether another worktree of the repository lies below the workspace. "git status" does not show one in an ignored
 * directory, and removing the workspace would delete it with its uncommitted work. Reads the files in which Git keeps its
 * worktrees (gitrepository-layout), because its list can be cut, and before Git 2.36 a line break in a path cannot be told
 * there. Throws when they cannot be read or do not name the workspace itself. */
export async function hasNestedWorktree(workspace: string): Promise<boolean> {
  const root = await real(Buffer.from(workspace).toString('latin1')), dotGit = join(root, '.git');
  let common = dotGit, known = (await stat(bytes(dotGit))).isDirectory(); // Then the workspace is the main worktree.
  if (!known) {
    const link = await line(dotGit);
    if (!link.startsWith('gitdir: ')) throw new Error('workspace is not a worktree');
    const own = resolve(root, link.slice('gitdir: '.length));
    common = resolve(own, await line(join(own, 'commondir')));
  }
  common = await real(common);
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
    if (!/[\\/]\.git$/.test(path)) throw new Error('worktree record is damaged');
    path = dirname(resolve(records, name, path)); // Git 2.48 can write a relative one.
    try { path = await real(path); } // Git may know it by a path through a link.
    catch (error) { if (gone(error)) continue; }
    if (path === root) known = true;
    else if (below(path)) return true;
  }
  if (!known) throw new Error('workspace is not a worktree');
  return false;
}
