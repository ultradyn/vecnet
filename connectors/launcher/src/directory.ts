import { HubError } from '../../hub-client/src/errors.ts';
import type { Clock, HubApi, Log } from '../../hub-client/src/ports.ts';
import type { DirectoryEntry } from '../../hub-client/src/wire.ts';

export interface Directory {
  get(peerId: string): DirectoryEntry | undefined;
  name(peerId: string): string;
  kindOf(peerId: string): string | undefined;
  createdBy(peerId: string): string | undefined;
  operatorPeerId(): string | undefined;
  isOperator(peerId: string): boolean;
  /** Whether the peers were read at least once. Before that nobody is known, the operator neither. */
  loaded(): boolean;
  refresh(signal?: AbortSignal): Promise<void>;
  ensureKnown(peerId: string, signal?: AbortSignal): Promise<boolean>;
  onDirectoryUpdated(data: unknown): Promise<void>;
  onRemoved(fn: (peerId: string) => void): void;
  /** Called after every successful refresh, after its removal listeners. */
  onRefreshed?(fn: () => void): void;
}

/** So long after a failed refresh for directory events it is asked for once more. */
const AGAIN_MS = 5_000;

export function createDirectory(deps: { hub: Pick<HubApi, 'peers'>; log: Log; clock: Pick<Clock, 'timer'> }): Directory {
  let entries = new Map<string, DirectoryEntry>(), loaded = false;
  const listeners = new Set<(peerId: string) => void>();
  const refreshed = new Set<() => void>();
  // Serialize snapshots so a slow, older response cannot undo a retirement.
  let pending: Promise<void> = Promise.resolve();
  // The refresh for directory events whose request has not begun. Events that come before that share it.
  let queued: Promise<void> | undefined;
  let unasked = false; // An event came after the last request for events had begun.
  let again: { cancel(): void } | undefined;
  function refresh(signal?: AbortSignal, begins?: () => void): Promise<void> {
    const update = pending.then(async () => {
      begins?.();
      let peers: DirectoryEntry[];
      try { peers = await deps.hub.peers(signal); }
      catch (err) {
        deps.log.warn('directory refresh failed');
        // A HubError carries no server text and says whether a retry can help.
        throw err instanceof HubError ? err : new Error('directory refresh failed');
      }
      const next = new Map(peers
        .filter(p => (p as DirectoryEntry & { disabled?: boolean }).disabled !== true)
        .map(p => [p.peer_id, structuredClone(p)]));
      const removed = [...entries.keys()].filter(id => !next.has(id));
      entries = next; loaded = true;
      again?.cancel();
      for (const id of removed) for (const fn of listeners) {
        try { fn(id); }
        catch { deps.log.warn('directory removal listener failed'); }
      }
      for (const fn of refreshed) {
        try { fn(); } catch { deps.log.warn('directory refresh listener failed'); }
      }
    });
    pending = update.catch(() => {});
    return update;
  }
  function refreshForEvents(): Promise<void> {
    if (queued) return queued;
    let event = false;
    return queued = refresh(undefined, () => { queued = undefined; event = unasked; unasked = false; }).catch(err => {
      // No later event may come, and a removed peer would stay known until the hourly refresh. Not without end: the hub may be down.
      if (event && !queued) again = deps.clock.timer(AGAIN_MS, () => { void refreshForEvents().catch(() => { /* logged above */ }); });
      throw err;
    });
  }
  return {
    get: id => entries.get(id),
    name: id => entries.get(id)?.name ?? id,
    kindOf: id => entries.get(id)?.kind,
    createdBy: id => entries.get(id)?.created_by,
    operatorPeerId: () => [...entries.values()].find(p => p.kind === 'operator')?.peer_id,
    isOperator: id => entries.get(id)?.kind === 'operator',
    loaded: () => loaded,
    refresh: signal => refresh(signal),
    async ensureKnown(id, signal) {
      if (!entries.has(id)) await refresh(signal);
      return entries.has(id);
    },
    onDirectoryUpdated(_data) { again?.cancel(); unasked = true; return refreshForEvents(); },
    onRemoved(fn) { listeners.add(fn); },
    onRefreshed(fn) { refreshed.add(fn); },
  };
}
