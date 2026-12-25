import { realpath } from 'node:fs/promises';
import { isAbsolute, relative, resolve, sep } from 'node:path';

/** Git's output is read as UTF-8, so a name with other bytes arrives garbled and is not found on the disk. That does not mean it is gone. */
export const garbled = (name: string): boolean => name.includes('\uFFFD');

/** Whether another worktree of the repository lies below the workspace. "git status" does not show one in an ignored
 * directory, and removing the workspace would delete it with its uncommitted work. Throws when Git cannot list them. */
export async function hasNestedWorktree(git: (args: string[]) => Promise<string>, repo: string, workspace: string): Promise<boolean> {
  const list = ['-C', repo, 'worktree', 'list', '--porcelain'], root = await realpath(workspace);
  const out = await git([...list, '-z']).catch(() => git(list)); // Git before 2.36 has no -z here.
  for (const line of out.split(out.includes('\0') ? '\0' : '\n')) {
    if (!line.startsWith('worktree ')) continue;
    let path = resolve(line.slice('worktree '.length));
    try { path = await realpath(path); } // Git may know it by a path through a link.
    catch (error) { if (!garbled(path) && ['ENOENT', 'ENOTDIR'].includes(String((error as NodeJS.ErrnoException).code))) continue; } // Its directory is gone.
    const below = relative(root, path);
    if (below && below !== '..' && !below.startsWith('..' + sep) && !isAbsolute(below)) return true;
  }
  return false;
}
