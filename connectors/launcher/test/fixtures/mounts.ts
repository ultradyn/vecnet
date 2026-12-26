import type { TestContext } from 'node:test';
import fsPromises from 'node:fs/promises';
import { syncBuiltinESMExports } from 'node:module';
import { sep } from 'node:path';

const watched = ['access', 'lstat', 'open', 'opendir', 'readdir', 'readFile', 'readlink', 'realpath', 'rm', 'rmdir', 'stat'] as const;

/** Stands in for the kernel's list of mounts: one at each of these points, or no such list, as on a system without /proc.
 * What is at or below a path in elsewhere belongs to another file system. Answers which functions were called for a path or for
 * what is below it. */
export function standInMounts(t: TestContext, points: string[] | undefined, elsewhere: string[] = []): (path: string) => string[] {
  const asked: Array<{ name: string; path: string }> = [], within = (path: string, dir: string) => path === dir || path.startsWith(dir + sep);
  const mocks = watched.map(name => {
    const real = fsPromises[name] as (...args: unknown[]) => unknown;
    return t.mock.method(fsPromises, name, async (...args: unknown[]) => {
      const path = String(args[0]).replace(/^\\\\\?\\/, ''); // Windows: toNamespacedPath.
      if (path === '/proc/self/mountinfo') {
        if (!points) throw Object.assign(new Error('no such file'), { code: 'ENOENT' });
        return Buffer.from(['/', ...points].map((point, i) => `${i + 30} 1 0:${i + 40} / ${point.replace(/[ \t\n\\]/g, c => '\\' + c.charCodeAt(0).toString(8).padStart(3, '0'))} rw,relatime shared:${i} - ext4 /dev/x rw\n`).join(''));
      }
      asked.push({ name, path });
      const answer = await Reflect.apply(real, fsPromises, args);
      if (name === 'lstat' && elsewhere.some(dir => within(path, dir))) (answer as { dev: number }).dev = -1; // One more would be lost in the large numbers of Windows.
      return answer;
    });
  });
  syncBuiltinESMExports();
  t.after(() => { for (const mock of mocks) mock.mock.restore(); syncBuiltinESMExports(); });
  return dir => asked.filter(({ path }) => within(path, dir)).map(({ name }) => name);
}
