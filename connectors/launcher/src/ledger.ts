import { DatabaseSync } from 'node:sqlite';
import type { SQLInputValue } from 'node:sqlite';
import type { Clock, Log } from '../../hub-client/src/ports.ts';
import type { Delivery, Priority, SendRequest, ReceiptBody } from '../../hub-client/src/wire.ts';
import type { PermissionMode, SessionRef, SessionState, SendMode, Grant, LaunchPermission, AgentQuestion, QuestionAnswer, KeyValue } from './backend.ts';
import type { LaunchInput } from './contract/launch-input.ts';
import { storedEnd } from './session.ts';

export type JobState = "accepted" | "launching" | "running" | "settling" | "ended";
export type Terminal = "succeeded" | "failed" | "cancelled";
export interface JobRow {
  jobId: string; threadId: string; launchMessageId: string; requester: string; policyKey: string;
  backend: string; preset: string; permissionMode: PermissionMode; project: string; title: string;
  instructions?: string; input: LaunchInput; tag: string /* vl-<job_id> */; state: JobState;
  sessionRef: SessionRef | null; sessionKind: SessionState["kind"] | null; turnCursor: string | null;
  branch: string | null; workspace: string | null; statusSeq: number; terminal: Terminal | null;
  turns: number; lastActivityAt: number; parkedAt: number | null; deadlineAt: number;
  reattachPending: boolean; endedAt: number | null; createdAt: number; updatedAt: number;
}
export interface IngressRow { deliveryId: string; cursor: string; threadId: string; messageId: string; sender: string;
  delivery: Delivery; state: "queued" | "done" | "failed"; note: string | null; receivedAt: number }
export interface InputRow { deliveryId: string; jobId: string; messageId: string; sender: string; text: string;
  priority: Priority; state: "buffered" | "sending" | "sent" | "consumed" | "failed"; mode: SendMode | null;
  batchId: string | null /* first 24 hex of sha256(sorted delivery ids of the batch) */; turnSeq: number | null /* lane turn counter at send */; createdAt: number }
export interface ApprovalRow { approvalId: string; jobId: string; route: "requester" | "operator" | "relay";
  requestMessageId: string | null; threadId: string | null /* null until an escalation opener is sent */; addressee: string; backendRequestId: string;
  options: Array<{ label: string; optionId: string; grants: Grant }>; defaultOnExpiry: string; permission: LaunchPermission;
  state: "open" | "decided" | "expired" | "escalated" | "superseded" | "abandoned";
  decidedBy: string | null; decidedVia: string | null; decision: string | null; escalatedTo: string | null;
  createdAt: number; expiresAt: number; decidedAt: number | null }
export interface QuestionRow { questionId: string; jobId: string; messageId: string | null; blocking: boolean;
  questions: AgentQuestion["questions"]; state: "open" | "answered" | "timed_out" | "abandoned";
  /** Kept for a replay: the connection can take the reply to the agent with it. */
  answers?: QuestionAnswer["answers"];
  answeredBy: string | null; createdAt: number; expiresAt: number }
export type OutboxKind = "send" | "receipt";
export interface OutboxRow { id: number; kind: OutboxKind; key: string; payload: SendRequest | ReceiptBody; tag: string;
  state: "pending" | "sent" | "failed"; attempts: number; notBefore: number; result: unknown; createdAt: number }

export interface Ledger {
  tx<T>(fn: () => T): T; close(): void;
  cursor(): string | null; setCursor(c: string): void;
  admit(row: Omit<IngressRow, "state" | "note">): boolean;                 // false: duplicate delivery_id
  queued(limit: number): IngressRow[]; queuedStatuses(threadId: string): IngressRow[]; // the second: only the job_status messages of a thread
  finishIngress(deliveryId: string, state: "done" | "failed", note?: string): void;
  deliveryThread(deliveryId: string): string | undefined;                   // the thread of an admitted Delivery
  isQueued(deliveryId: string): boolean;                                    // admitted, and not finished yet
  createJob(row: Omit<JobRow, "statusSeq" | "terminal" | "turns" | "updatedAt" | "reattachPending" | "endedAt">): boolean; // false: job_id exists
  job(jobId: string): JobRow | undefined; jobByThread(threadId: string): JobRow | undefined;
  jobByEscalationThread(threadId: string): JobRow | undefined;
  updateJob(jobId: string, patch: Partial<Omit<JobRow, "jobId" | "threadId" | "createdAt">>): void;
  openJobs(): JobRow[];                                                     // state != "ended"
  allJobRefs(): Array<{ jobId: string; backend: string; ref: SessionRef | null; tag: string; state: JobState; endedAt: number | null; workspace: string | null }>;
  jobsByRequester(peerId: string): JobRow[];
  nextStatusSeq(jobId: string): number;                                     // increments and returns, inside the caller's tx
  setStatusSeq(jobId: string, seq: number): void;                           // re-sequencing after 409 stale_sequence
  nextCounter(jobId: string, purpose: string): number;                      // for vl.nt.<job>.<purpose>.<n>
  addInput(row: Omit<InputRow, "state" | "mode" | "batchId" | "turnSeq">): boolean; inputs(jobId: string, states: InputRow["state"][]): InputRow[];
  markInputs(deliveryIds: string[], patch: Partial<Pick<InputRow, "state" | "mode" | "batchId" | "turnSeq">>): void;
  recordTurn(jobId: string, turnId: string, outcome: string): boolean;      // false: already posted
  putApproval(r: ApprovalRow): void; approval(id: string): ApprovalRow | undefined;
  updateApproval(id: string, patch: Partial<ApprovalRow>): void; openApprovals(jobId?: string): ApprovalRow[];
  approvalByRequestMessage(messageId: string): ApprovalRow | undefined;
  putQuestion(r: QuestionRow): void; question(id: string): QuestionRow | undefined;
  questionByMessage(messageId: string): QuestionRow | undefined; updateQuestion(id: string, patch: Partial<QuestionRow>): void;
  openQuestions(jobId?: string): QuestionRow[];
  questionPostedAt(jobId: string): number | undefined;                      // when the newest one, open or closed, that the hub has not answered went out, or will again
  escalationThread(jobId: string): string | null; setEscalationThread(jobId: string, threadId: string): void;
  counts(): { unparked: number; open: number; byKey: Record<string, { unparked: number; open: number }> }; // over openJobs; parked = sessionKind "parked", or the session is over and only the end of the job is left
  noteLaunch(policyKey: string, at: number): void; launchesSince(policyKey: string, since: number): number;
  enqueue(kind: OutboxKind, key: string, payload: SendRequest | ReceiptBody, tag: string): number; // unique key: a second enqueue of a key is a no-op returning the first id
  enqueued(key: string): boolean;                                           // in any state: sent rows stay
  posted(messageId: string): boolean;                                       // the hub's id of a post that was sent
  pendingOutbox(limit: number, now: number): OutboxRow[];                   // state pending and notBefore <= now, in id order
  markOutbox(id: number, state: "sent" | "failed", result?: unknown): void; deferOutbox(id: number, notBefore: number): void;
  replaceOutbox(id: number, key: string, payload: SendRequest): void;       // re-sequencing
  kv(ns: string): KeyValue;
}
/**
 * SQLite reads JSON of at most 1000 levels. Launchers before the index stored
 * deliveries with more, from hubs up to v0.2.8. One of them fails each look at
 * the queue, and the index. So they go to a kv namespace, whose values nothing
 * reads as JSON, and the sender of one that still waited gets a failed receipt.
 */
function setUnreadableAside(db: DatabaseSync, clock: Clock, log?: Pick<Log, 'warn'>): void {
  if (db.prepare("SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = 'ingress_state'").get()) return; // It holds every row, so all can be read.
  const unreadable = "SELECT id, data FROM ingress WHERE NOT json_valid(data) ORDER BY rowid";
  if (!db.prepare(`${unreadable} LIMIT 1`).get()) return;
  const ids: string[] = [];
  db.exec('BEGIN IMMEDIATE');
  try {
    for (const row of db.prepare(unreadable).all()) {
      const id = row.id as string; let state = 'queued', note = 'not readable';
      try { state = JSON.parse(row.data as string).state; note = 'nested too deep'; } catch { /* Damaged. */ }
      db.prepare("INSERT INTO kv VALUES ('ingress:unreadable', ?, ?) ON CONFLICT(ns, key) DO UPDATE SET value=excluded.value").run(id, row.data);
      db.prepare('DELETE FROM ingress WHERE id = ?').run(id);
      if (state === 'queued') db.prepare("INSERT INTO outbox(kind, key, payload, tag, not_before, created_at) VALUES ('receipt', ?, ?, 'ingress', ?, ?) ON CONFLICT(key) DO NOTHING")
        .run(`vl.rc.${id}.failed`, JSON.stringify({ delivery_id: id, state: 'failed', note }), clock.now(), clock.now());
      ids.push(id);
    }
    db.exec('COMMIT');
  } catch (err) {
    try { db.exec('ROLLBACK'); } catch { /* SQLite has done it already, for example when the disk is full. */ }
    throw err;
  }
  for (const deliveryId of ids) log?.warn('took a delivery that cannot be read out of the queue; the ledger keeps it under kv ingress:unreadable', { deliveryId });
}

export function openLedger(path: string, clock: Clock, log?: Pick<Log, 'warn'>): Ledger {
  const db = new DatabaseSync(path);
  try {
    db.exec('PRAGMA busy_timeout = 5000; PRAGMA journal_mode = WAL;');
    const version = Number(db.prepare('PRAGMA user_version').get()!.user_version);
    if (version !== 0 && version !== 1) throw new Error('unsupported ledger schema version');
    if (version === 0) {
      db.exec(`BEGIN IMMEDIATE;
        CREATE TABLE jobs (id TEXT PRIMARY KEY, data TEXT NOT NULL);
        CREATE UNIQUE INDEX jobs_thread ON jobs(json_extract(data, '$.threadId'));
        CREATE TABLE ingress (id TEXT PRIMARY KEY, data TEXT NOT NULL);
        CREATE TABLE inputs (id TEXT PRIMARY KEY, data TEXT NOT NULL);
        CREATE TABLE approvals (id TEXT PRIMARY KEY, data TEXT NOT NULL);
        CREATE TABLE questions (id TEXT PRIMARY KEY, data TEXT NOT NULL);
        CREATE TABLE turns (job TEXT NOT NULL, turn TEXT NOT NULL, outcome TEXT NOT NULL, PRIMARY KEY(job, turn));
        CREATE TABLE counters (job TEXT NOT NULL, purpose TEXT NOT NULL, n INTEGER NOT NULL, PRIMARY KEY(job, purpose));
        CREATE TABLE escalation (job TEXT PRIMARY KEY, thread TEXT NOT NULL UNIQUE);
        CREATE TABLE launches (policy_key TEXT NOT NULL, at INTEGER NOT NULL);
        CREATE INDEX launches_key_at ON launches(policy_key, at);
        CREATE TABLE kv (ns TEXT NOT NULL, key TEXT NOT NULL, value TEXT NOT NULL, PRIMARY KEY(ns, key));
        CREATE TABLE outbox (id INTEGER PRIMARY KEY AUTOINCREMENT, kind TEXT NOT NULL, key TEXT NOT NULL UNIQUE,
          payload TEXT NOT NULL, tag TEXT NOT NULL, state TEXT NOT NULL DEFAULT 'pending', attempts INTEGER NOT NULL DEFAULT 0,
          not_before INTEGER NOT NULL, result TEXT, created_at INTEGER NOT NULL);
        PRAGMA user_version = 1;
        COMMIT;`);
    }
    // Here, so that ledgers from before get them too. The version stays 1: older builds refuse any other, and can use these.
    // The first holds the state itself: SQLite does not use an index on the ids of the queued rows for this lookup.
    try {
      setUnreadableAside(db, clock, log);
      db.exec(`CREATE INDEX IF NOT EXISTS ingress_state ON ingress(json_extract(data, '$.state'));
        CREATE INDEX IF NOT EXISTS ingress_kind ON ingress(json_extract(data, '$.state'), json_extract(data, '$.threadId'), json_extract(data, '$.delivery.message.kind'));
        CREATE INDEX IF NOT EXISTS inputs_job_state ON inputs(json_extract(data, '$.jobId'), json_extract(data, '$.state'));
        CREATE INDEX IF NOT EXISTS outbox_pending ON outbox(id) WHERE state = 'pending';`);
    } catch (err) {
      // They only make lookups faster. The low byte is the SQLite result code, without its extension.
      const reason = new Map([[5, 'busy'], [13, 'disk full']]).get(Number((err as { errcode?: number }).errcode) & 0xff);
      if (!reason) throw err;
      log?.warn('ledger opened without its indexes, so its lookups are slower; the next start makes them', { reason });
    }
  } catch (err) { db.close(); throw err; }

  // Table names here are constants owned by this module; caller data is always bound.
  type Table = 'jobs' | 'ingress' | 'inputs' | 'approvals' | 'questions';
  function rows<T>(table: Table, where = '1', args: SQLInputValue[] = [], limit?: number): T[] {
    return db.prepare(`SELECT data FROM ${table} WHERE ${where} ORDER BY rowid${limit === undefined ? '' : ' LIMIT ?'}`).all(...args, ...(limit === undefined ? [] : [limit]))
      .map(row => JSON.parse(row.data as string) as T);
  }
  function queued(more: string, args: SQLInputValue[], limit?: number): IngressRow[] {
    const look = () => rows<IngressRow>('ingress', `json_extract(data, '$.state') = 'queued'${more}`, args, limit);
    try { return look(); }
    catch (err) {
      // A row that cannot be read stayed there when the opening could not write. The look for it reads the whole table.
      if (depth > 0 || clock.now() - setAsideAt < 60_000) throw err;
      setAsideAt = clock.now();
      try { setUnreadableAside(db, clock, log); } catch { throw err; }
      return look();
    }
  }
  function get<T>(table: Table, id: string): T | undefined { return rows<T>(table, 'id = ?', [id])[0]; }
  function insert(table: Table, id: string, data: unknown): boolean {
    return db.prepare(`INSERT INTO ${table}(id, data) VALUES (?, ?) ON CONFLICT(id) DO NOTHING`).run(id, JSON.stringify(data)).changes === 1;
  }
  function put(table: Table, id: string, data: unknown): void {
    db.prepare(`INSERT INTO ${table}(id, data) VALUES (?, ?) ON CONFLICT(id) DO UPDATE SET data=excluded.data`).run(id, JSON.stringify(data));
  }
  function patch<T extends object>(table: Table, id: string, changes: Partial<T>): void {
    const row = get<T>(table, id);
    if (!row) throw new Error('ledger row not found');
    put(table, id, { ...row, ...changes });
  }
  function requiredJob(id: string): JobRow {
    const row = get<JobRow>('jobs', id);
    if (!row) throw new Error('ledger job not found');
    return row;
  }
  function outboxRows(where: string, args: SQLInputValue[], limit: number): OutboxRow[] {
    return db.prepare(`SELECT * FROM outbox WHERE ${where} ORDER BY id LIMIT ?`).all(...args, limit).map(r => ({
      id: Number(r.id), kind: r.kind as OutboxKind, key: r.key as string, payload: JSON.parse(r.payload as string), tag: r.tag as string,
      state: r.state as OutboxRow['state'], attempts: Number(r.attempts), notBefore: Number(r.not_before),
      result: r.result === null ? undefined : JSON.parse(r.result as string), createdAt: Number(r.created_at),
    }));
  }
  let depth = 0, setAsideAt = -Infinity;
  const ledger: Ledger = {
    tx(fn) {
      const level = depth;
      db.exec(level === 0 ? 'BEGIN IMMEDIATE' : `SAVEPOINT ledger_${level}`);
      depth++;
      try {
        const result = fn();
        if (result && typeof (result as { then?: unknown }).then === 'function') throw new Error('ledger transactions must be synchronous');
        db.exec(level === 0 ? 'COMMIT' : `RELEASE SAVEPOINT ledger_${level}`);
        return result;
      } catch (err) {
        db.exec(level === 0 ? 'ROLLBACK' : `ROLLBACK TO SAVEPOINT ledger_${level}; RELEASE SAVEPOINT ledger_${level}`);
        throw err;
      } finally { depth--; }
    },
    close() { db.close(); },
    cursor: () => ledger.kv('ledger').get('cursor') ?? null,
    setCursor(c) { ledger.kv('ledger').set('cursor', c); },
    admit: row => insert('ingress', row.deliveryId, { ...row, state: 'queued', note: null }),
    queued: limit => queued('', [], limit),
    // Asked at every step of a job. No other row is read, however long the queue is.
    queuedStatuses: threadId => queued(" AND json_extract(data, '$.threadId') = ? AND json_extract(data, '$.delivery.message.kind') = 'job_status'", [threadId]),
    finishIngress(id, state, note) { patch<IngressRow>('ingress', id, { state, note: note ?? null }); },
    deliveryThread: id => db.prepare("SELECT json_extract(data, '$.threadId') AS thread FROM ingress WHERE id = ?").get(id)?.thread as string | undefined,
    isQueued: id => db.prepare("SELECT 1 FROM ingress WHERE id = ? AND json_extract(data, '$.state') = 'queued'").get(id) !== undefined,
    createJob: row => insert('jobs', row.jobId, { ...row, statusSeq: 0, terminal: null, turns: 0, updatedAt: clock.now(), reattachPending: false, endedAt: null }),
    job: id => get<JobRow>('jobs', id),
    jobByThread: id => rows<JobRow>('jobs', "json_extract(data, '$.threadId') = ?", [id])[0],
    jobByEscalationThread(id) {
      const row = db.prepare('SELECT job FROM escalation WHERE thread = ?').get(id);
      return row ? ledger.job(row.job as string) : undefined;
    },
    updateJob(id, changes) { patch<JobRow>('jobs', id, { ...changes, updatedAt: clock.now() }); },
    openJobs: () => rows<JobRow>('jobs', "json_extract(data, '$.state') != 'ended'"),
    allJobRefs: () => rows<JobRow>('jobs').map(r => ({ jobId: r.jobId, backend: r.backend, ref: r.sessionRef, tag: r.tag, state: r.state, endedAt: r.endedAt, workspace: r.workspace })),
    jobsByRequester: id => rows<JobRow>('jobs', "json_extract(data, '$.requester') = ?", [id]),
    nextStatusSeq(id) { const seq = requiredJob(id).statusSeq + 1; ledger.setStatusSeq(id, seq); return seq; },
    setStatusSeq(id, seq) { ledger.updateJob(id, { statusSeq: seq }); },
    nextCounter(job, purpose) {
      const r = db.prepare(`INSERT INTO counters(job, purpose, n) VALUES (?, ?, 1)
        ON CONFLICT(job, purpose) DO UPDATE SET n=n+1 RETURNING n`).get(job, purpose)!;
      return Number(r.n);
    },
    addInput: row => insert('inputs', row.deliveryId, { ...row, state: 'buffered', mode: null, batchId: null, turnSeq: null }),
    inputs(job, states) {
      if (states.length === 0) return [];
      return rows<InputRow>('inputs', `json_extract(data, '$.jobId') = ? AND json_extract(data, '$.state') IN (${states.map(() => '?').join(',')})`, [job, ...states]);
    },
    markInputs(ids, changes) { ledger.tx(() => { for (const id of ids) patch<InputRow>('inputs', id, changes); }); },
    recordTurn: (job, turn, outcome) => db.prepare('INSERT INTO turns VALUES (?, ?, ?) ON CONFLICT(job, turn) DO NOTHING').run(job, turn, outcome).changes === 1,
    putApproval(r) { put('approvals', r.approvalId, r); },
    approval: id => get<ApprovalRow>('approvals', id),
    updateApproval(id, changes) { patch<ApprovalRow>('approvals', id, changes); },
    openApprovals: job => rows<ApprovalRow>('approvals', "json_extract(data, '$.state') = 'open'" + (job === undefined ? '' : " AND json_extract(data, '$.jobId') = ?"), job === undefined ? [] : [job]),
    approvalByRequestMessage: id => rows<ApprovalRow>('approvals', "json_extract(data, '$.requestMessageId') = ?", [id])[0],
    putQuestion(r) { put('questions', r.questionId, r); },
    question: id => get<QuestionRow>('questions', id),
    questionByMessage: id => rows<QuestionRow>('questions', "json_extract(data, '$.messageId') = ?", [id])[0],
    updateQuestion(id, changes) { patch<QuestionRow>('questions', id, changes); },
    openQuestions: job => rows<QuestionRow>('questions', "json_extract(data, '$.state') = 'open'" + (job === undefined ? '' : " AND json_extract(data, '$.jobId') = ?"), job === undefined ? [] : [job]),
    questionPostedAt: job => db.prepare(`SELECT max(o.not_before) AS at FROM questions q JOIN outbox o ON o.key = 'vl.' || q.id WHERE o.state = 'pending' AND json_extract(q.data, '$.jobId') = ?
      AND json_extract(q.data, '$.messageId') IS NULL`).get(job)!.at as number | null ?? undefined,
    escalationThread: job => db.prepare('SELECT thread FROM escalation WHERE job = ?').get(job)?.thread as string ?? null,
    setEscalationThread(job, thread) { db.prepare('INSERT INTO escalation VALUES (?, ?) ON CONFLICT(job) DO UPDATE SET thread=excluded.thread').run(job, thread); },
    counts() {
      const byKey: Record<string, { unparked: number; open: number }> = {};
      let open = 0, unparked = 0;
      for (const r of ledger.openJobs()) {
        if (!Object.hasOwn(byKey, r.policyKey)) Object.defineProperty(byKey, r.policyKey, { value: { unparked: 0, open: 0 }, enumerable: true });
        open++; byKey[r.policyKey].open++;
        if (r.sessionKind !== 'parked' && storedEnd(ledger, r.jobId) !== 'over') { unparked++; byKey[r.policyKey].unparked++; }
      }
      return { open, unparked, byKey };
    },
    noteLaunch(key, at) { db.prepare('INSERT INTO launches VALUES (?, ?)').run(key, at); },
    launchesSince: (key, since) => Number(db.prepare('SELECT count(*) AS n FROM launches WHERE policy_key = ? AND at >= ?').get(key, since)!.n),
    enqueue(kind, key, payload, tag) {
      db.prepare('INSERT INTO outbox(kind, key, payload, tag, not_before, created_at) VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(key) DO NOTHING')
        .run(kind, key, JSON.stringify(payload), tag, clock.now(), clock.now());
      return Number(db.prepare('SELECT id FROM outbox WHERE key = ?').get(key)!.id);
    },
    enqueued: key => db.prepare('SELECT 1 FROM outbox WHERE key = ?').get(key) !== undefined,
    posted: id => db.prepare("SELECT 1 FROM outbox WHERE json_extract(result, '$.message_id') = ? LIMIT 1").get(id) !== undefined,
    pendingOutbox: (limit, now) => outboxRows("state = 'pending' AND not_before <= ?", [now], limit),
    // attempts counts completed dispatch cycles (retryHub's internal retries share a cycle).
    markOutbox(id, state, result) { db.prepare('UPDATE outbox SET state = ?, result = ?, attempts = attempts + 1 WHERE id = ?').run(state, JSON.stringify(result) ?? null, id); },
    deferOutbox(id, at) { db.prepare('UPDATE outbox SET not_before = ?, attempts = attempts + 1 WHERE id = ?').run(at, id); },
    replaceOutbox(id, key, payload) { db.prepare('UPDATE outbox SET key = ?, payload = ? WHERE id = ?').run(key, JSON.stringify(payload), id); },
    kv(ns) {
      return {
        get: key => db.prepare('SELECT value FROM kv WHERE ns = ? AND key = ?').get(ns, key)?.value as string | undefined,
        set(key, value) { db.prepare('INSERT INTO kv VALUES (?, ?, ?) ON CONFLICT(ns, key) DO UPDATE SET value=excluded.value').run(ns, key, value); },
        delete(key) { db.prepare('DELETE FROM kv WHERE ns = ? AND key = ?').run(ns, key); },
        keys(prefix = '') {
          // The keys lie in the order of their bytes, so those with the prefix end where its last character is one higher.
          // Without that end for no prefix, and for a last character that is not ASCII, where one higher may be no character.
          const last = prefix.charCodeAt(prefix.length - 1), end = last < 0x7f ? [prefix.slice(0, -1) + String.fromCharCode(last + 1)] : [];
          return db.prepare(`SELECT key FROM kv WHERE ns = ? AND key >= ?${end.length ? ' AND key < ?' : ''} ORDER BY key`).all(ns, prefix, ...end)
            .map(r => r.key as string).filter(key => key.startsWith(prefix));
        },
      };
    },
  };
  return ledger;
}
