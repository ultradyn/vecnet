import { lstatSync, readFileSync, renameSync, rmSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import type { Clock, Log } from '../../hub-client/src/ports.ts';
import { readPrivateFileSync } from './private-files.ts';

// What `vecnet repair` reads before it restarts this launcher, and writes to stop
// new jobs until it has. internal/cli/launcher_sessions.go is the other side.
export const STATUS_FILE = 'status.json', DRAIN_FILE = 'drain.json';
export const STATUS_EVERY_MS = 30_000;
/** A repair that ended before its restart must not hold up jobs for longer. */
const DRAIN_MS = 60_000;

/** Field 22 of /proc/self/stat, the start that the CLI compares; empty where there is none. */
function processStart(): string {
  try { const raw = readFileSync('/proc/self/stat', 'utf8'); return raw.slice(raw.lastIndexOf(')') + 2).split(' ')[19] ?? ''; }
  catch { return ''; }
}

export interface RestartFiles {
  /** Writes the number of sessions that a restart ends, if it changed or `always` is set. */
  publish(always?: boolean): void;
  /** Waits while a repair is about to restart the launcher. Rejects when the signal is aborted. */
  mayStart(jobId: string, backend: string, signal: AbortSignal): Promise<void>;
  /** Whether a repair is about to restart this process. */
  draining(): boolean;
}

/** `sessions` returns the ids of the jobs whose session does not survive a restart, `ends` whether that holds for a backend. */
export function createRestartFiles(o: { dir: string; clock: Clock; log: Log; sessions(): string[]; ends(backend: string): boolean }): RestartFiles {
  const { dir, clock, log } = o;
  const status = join(dir, STATUS_FILE), drain = join(dir, DRAIN_FILE), started = clock.now(), start = processStart();
  const coming = new Set<string>();
  // One for the process before this one is over: that was the restart.
  try { rmSync(drain, { force: true }); } catch { /* it names that process */ }
  let written: number | undefined, failed = false;
  function publish(always = false): void {
    let sessions: number;
    try { sessions = new Set([...o.sessions(), ...coming]).size; } catch { return; } // The ledger; the file goes stale.
    if (sessions === written && !always) return;
    const next = `${status}.${process.pid}.tmp`;
    try {
      writeFileSync(next, `${JSON.stringify({ schema: 1, pid: process.pid, process_start: start, started_at: started, written_at: clock.now(), sessions })}\n`, { mode: 0o600 });
      renameSync(next, status);
      written = sessions; failed = false;
    } catch {
      // Without a file a repair does not know, and waits.
      written = undefined;
      for (const path of [next, status]) try { rmSync(path, { force: true }); } catch { /* it goes stale */ }
      if (!failed) log.warn('restart status not written; automatic upgrades of this launcher wait');
      failed = true;
    }
  }
  function draining(): boolean {
    try {
      lstatSync(drain);
      const asked = JSON.parse(readPrivateFileSync(drain, { exactMode: 0o600 })) as { schema?: unknown; pid?: unknown; written_at?: unknown };
      if (asked.schema !== 1 || asked.pid !== process.pid || typeof asked.written_at !== 'number') return false;
      const age = clock.now() - asked.written_at;
      return age < DRAIN_MS && age > -5000;
    } catch { return false; }
  }
  return {
    publish, draining,
    async mayStart(jobId, backend, signal) {
      for (;;) {
        // First the number, then the look at the drain file. A repair does it the
        // other way round, so that one of the two always sees the other.
        if (o.ends(backend)) coming.add(jobId);
        publish();
        if (!draining()) break;
        coming.delete(jobId); publish();
        await clock.sleep(1000, signal);
      }
      // By then the caller has put the job into the ledger, or refused it.
      setImmediate(() => { coming.delete(jobId); publish(); });
    },
  };
}
