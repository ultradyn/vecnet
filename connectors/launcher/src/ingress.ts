import type { Clock, CursorStore, HubApi, Log } from '../../hub-client/src/ports.ts';
import type { Delivery, VecnetEvent } from '../../hub-client/src/wire.ts';
import type { Ledger } from './ledger.ts';

const ACK_INTERVAL_MS = 1000;
const LONGEST_ACK_WAIT_MS = 60_000;
/** SQLite reads JSON of at most 1000 levels, and a ledger row adds one to those of its delivery.
 * The hub refuses more than 256 since v0.3.0, but an older one lets them through. */
const MAX_NESTING = 999;

function isDelivery(x: unknown): x is Delivery {
  if (!x || typeof x !== 'object') return false;
  const d = x as Partial<Delivery>;
  const m = d.message as Partial<Delivery['message']> | undefined;
  return typeof d.delivery_id === 'string' && typeof d.recipient === 'string' && !!m && typeof m === 'object' &&
    typeof m.message_id === 'string' && typeof m.thread_id === 'string' && typeof m.sender === 'string' &&
    typeof m.kind === 'string' && !!m.content && typeof m.content.text === 'string' &&
    !!m.metadata && typeof m.metadata === 'object' && Array.isArray(m.attachments) && !!m.loop && typeof m.loop === 'object';
}

/** Level by level: a recursive walk could run out of stack here. */
function nestedDeeper(value: unknown, limit: number): boolean {
  const isObject = (x: unknown): x is object => typeof x === 'object' && x !== null;
  let level = [value].filter(isObject);
  for (let depth = 1; level.length; depth++) {
    if (depth > limit) return true;
    level = level.flatMap(x => Object.values(x).filter(isObject));
  }
  return false;
}

/**
 * Admits Deliveries into the ledger, exactly once per delivery_id, and acks
 * the cursor only after the admission and the cursor have committed together.
 * Only `delivery` and `directory_updated` Events do anything (PROTOCOL 13.1).
 * `clock` batches acks to at most one a second, and fewer while the hub refuses
 * them: each refused one costs this address a token. Without it acks only coalesce.
 */
export function createIngress(deps: { ledger: Ledger; hub: Pick<HubApi, 'ack'>; log: Log; self: string; clock?: Clock;
  onDirectory(data: unknown): void;
  /** A delivery that the ledger did not have. Told before the dispatcher can see it. */
  onNew?: (deliveryId: string) => void;
  /** Wakes the outbox after a direct ledger enqueue (the receipt of a dropped delivery). */
  kick?: () => void }): { handler(e: VecnetEvent): Promise<void>; cursors: CursorStore } {
  const { ledger, hub, log, clock } = deps;
  let latest: string | null = null, acked: string | null = null;
  let inFlight = false, timer: { cancel(): void } | undefined, lastAckAt = -Infinity;
  let failures = 0; // Acks refused in a row.

  function scheduleAck() {
    if (inFlight || timer || latest === null || latest === acked) return;
    const interval = Math.min(LONGEST_ACK_WAIT_MS, ACK_INTERVAL_MS * 2 ** Math.max(0, failures - 1));
    const wait = clock ? lastAckAt + interval - clock.now() : 0;
    if (clock && wait > 0) { timer = clock.timer(wait, () => { timer = undefined; scheduleAck(); }); return; }
    const cursor = latest;
    inFlight = true;
    lastAckAt = clock?.now() ?? 0;
    hub.ack(cursor).then(() => { acked = cursor; failures = 0; }, () => {
      if (failures++ === 0) log.warn('cursor ack failed; trying again after a growing wait, at most a minute');
      lastAckAt = clock?.now() ?? 0; // The wait begins when the try has failed, which can take long.
    }).finally(() => {
      inFlight = false;
      if (latest !== acked) scheduleAck();
    });
  }
  function saved(cursor: string) { latest = cursor; scheduleAck(); }

  async function handler(e: VecnetEvent): Promise<void> {
    if (e.type === 'delivery') {
      if (!isDelivery(e.data)) log.warn('dropping a malformed delivery', { cursor: e.cursor });
      else if (e.data.recipient !== deps.self) log.warn('dropping a delivery for another recipient', { cursor: e.cursor });
      // The ledger could not take it, and the stream would bring it again and again.
      else if (nestedDeeper(e.data, MAX_NESTING)) {
        const id = e.data.delivery_id;
        ledger.tx(() => {
          ledger.enqueue('receipt', `vl.rc.${id}.failed`, { delivery_id: id, state: 'failed', note: 'nested too deep' }, 'ingress');
          ledger.setCursor(e.cursor);
        });
        log.warn('dropping a delivery that is nested too deep', { cursor: e.cursor });
        deps.kick?.(); saved(e.cursor);
        return;
      } else {
        const d = e.data;
        ledger.tx(() => {
          // A duplicate delivery_id (redelivery or replay) is dropped here.
          if (ledger.admit({ deliveryId: d.delivery_id, cursor: e.cursor, threadId: d.message.thread_id, messageId: d.message.message_id,
            sender: d.message.sender, delivery: d, receivedAt: clock?.now() ?? Date.parse(e.at) })) deps.onNew?.(d.delivery_id);
          ledger.setCursor(e.cursor);
        });
        saved(e.cursor);
        return;
      }
    } else if (e.type === 'directory_updated') {
      try { deps.onDirectory(e.data); } catch { log.warn('directory update handler failed'); }
    }
    // receipt, presence, thread_updated, approval_expired and unknown types
    // are dropped: the hub's approval_response message carries any expiry.
    ledger.setCursor(e.cursor);
    saved(e.cursor);
  }
  return {
    handler,
    cursors: {
      async load() { return ledger.cursor(); },
      async save(cursor) { ledger.setCursor(cursor); saved(cursor); },
    },
  };
}
