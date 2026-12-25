import { readdir, realpath } from 'node:fs/promises';
import { basename, dirname, isAbsolute, relative, resolve, sep } from 'node:path';

const gone = (error: unknown): boolean => ['ENOENT', 'ENOTDIR'].includes(String((error as NodeJS.ErrnoException).code));
/** The paths that a path in Git's output can mean. The output is read as UTF-8, so other bytes in a name arrive as U+FFFD and
 * the name is not found; the names in its directory that look the same are. None when there is no such name. */
export async function onDisk(path: string): Promise<(string | Buffer)[]> {
  if (!path.includes('\uFFFD')) return [path];
  const found: Buffer[] = [];
  for (const parent of await onDisk(dirname(path))) {
    const names = await readdir(parent, { encoding: 'buffer' }).catch(error => { if (gone(error)) return []; throw error; });
    for (const name of names) if (name.toString() === basename(path)) found.push(Buffer.concat([Buffer.from(parent), Buffer.from(sep), name]));
  }
  return found;
}

/** Whether another worktree of the repository lies below the workspace. "git status" does not show one in an ignored
 * directory, and removing the workspace would delete it with its uncommitted work. Throws when Git cannot list them. */
export async function hasNestedWorktree(git: (args: string[]) => Promise<string>, repo: string, workspace: string): Promise<boolean> {
  const list = ['-C', repo, 'worktree', 'list', '--porcelain'], root = await realpath(workspace);
  const out = await git([...list, '-z']).catch(() => git(list)); // Git before 2.36 has no -z here.
  const nul = out.includes('\0');
  for (const line of out.split(nul ? '\0' : '\n')) {
    // Without -z a path with a line break goes on in the next line, so it cannot be told.
    if (!nul && !/^(worktree |HEAD |branch |detached$|bare$|locked( |$)|prunable( |$)|$)/.test(line)) return true;
    if (!line.startsWith('worktree ')) continue;
    for (const at of await onDisk(resolve(line.slice('worktree '.length)))) {
      let path = at.toString();
      try { path = await realpath(at); } // Git may know it by a path through a link.
      catch (error) { if (gone(error)) continue; }
      const below = relative(root, path);
      if (below && below !== '..' && !below.startsWith('..' + sep) && !isAbsolute(below)) return true;
    }
  }
  return false;
}
