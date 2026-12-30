import { createHash } from 'node:crypto';
import { newApprovalId } from '../../hub-client/src/ids.ts';
import type { Clock, Log } from '../../hub-client/src/ports.ts';
import type { Delivery, SendRequest } from '../../hub-client/src/wire.ts';
import { PermissionRefused } from './backend.ts';
import type { AgentQuestion, LaunchPermission, PermissionDecision, PermissionRequest, QuestionAnswer, SessionHooks, TurnEvent } from './backend.ts';
import type { LauncherConfig } from './config.ts';
import type { Directory } from './directory.ts';
import type { ApprovalRow, JobRow, Ledger, OutboxRow, QuestionRow } from './ledger.ts';
import type { Outbox } from './outbox.ts';
import type { ApprovalRoute } from './policy.ts';
import { approvalCard, approvalOptions, canonicalPermission, finishPermission, finishPermissions } from './contract/permission.ts';
import { buildApprovalClosed, buildQuestion, parseAnswers, parseDecidedVia, parseDecision } from './contract/metadata.ts';
import type { LaunchQuestion } from './contract/metadata.ts';
import { redactShownText, redactText } from './redact.ts';

export interface ParentBridgeDeps {
  ledger: Ledger; outbox: Outbox; clock: Clock; log: Log; cfg: LauncherConfig; self: string; home: string;
  dir: Pick<Directory, 'operatorPeerId' | 'isOperator' | 'name' | 'loaded'>;
  /** requested: the paths before links were followed, which p does not keep. */
  route(p: LaunchPermission, job: JobRow, requested: string[]): ApprovalRoute;
}
export interface ParentBridge {
  /** workspaceRoot may be a function: it is read when each prompt arrives, so a session's worktree recorded after launch applies. */
  hooksFor(job: JobRow, workspaceRoot: string | (() => string), onEvent: (ev: TurnEvent) => void): SessionHooks;
  handleApprovalResponse(d: Delivery): Promise<'consumed' | 'unrelated'>;
  /** stopped: the launcher stops before it is known whether d answers a question. */
  handleThreadReply(d: Delivery, stopping?: AbortSignal): Promise<'consumed' | 'unrelated' | 'stopped'>;
  /** Its requester has cancelled the job, and the cancel waits behind other deliveries. */
  cancelQueued(jobId: string): void;
  open(jobId: string): { approvals: number; questions: number };
  abandonAll(jobId: string, reason: 'session_ended' | 'restart'): void;
}
const TIMEOUT = 'no answer from requester; use your best judgement and say what you assumed';
const SECRET = 'secrets cannot be provided through vecnet';
/** As long as the hub client waits for the answer to one request, counted from the post of the question. */
const HUB_ANSWER_MS = 30_000;
/** A permission request waits so long for the first read of the peers, and is denied then. */
const PEERS_WAIT_MS = 600_000;
const hash = (id: string) => createHash('sha256').update(id).digest('hex').slice(0,24);
const ASKED_AGAIN = 'The agent asked again in a newer message, after the launcher had lost its connection to the agent.';
type Alarm = { cancel(): void };
/** A card on the hub, an approval or a question, for notes under it. */
interface Card { id: string; jobId: string; approval: boolean; to: string; thread: string | null; message: string | null; parent?: string }
interface LiveQuestion { promise: Promise<QuestionAnswer>; finish(answer: QuestionAnswer): void; request: AgentQuestion }
interface LiveApproval {
  promise: Promise<PermissionDecision>; finish(answer: PermissionDecision): void;
  job: JobRow; card: { question: string; text: string }; route: ApprovalRoute; activeId: string;
  /** It goes on to the operator as soon as the peers say who that is, and stays open meanwhile. */
  handedOn?: boolean;
}

function boundedQuestion(question: LaunchQuestion): { metadata: Record<string, unknown>; content: { text: string } } | undefined {
  function pack(q: LaunchQuestion) {
    return {metadata:buildQuestion(q),content:{text:q.questions.map(q=>[q.header,q.text,...q.options.map(label=>`- ${label}`)]
      .filter(v=>v!==undefined).join('\n')).join('\n\n')}};
  }
  function fits(message: ReturnType<typeof pack>) {
    return Buffer.byteLength(JSON.stringify(message.metadata))<=8192 && Buffer.byteLength(message.content.text)<=65536;
  }
  const full=pack(question);
  if (fits(full)) return full;
  // Only shorten prose. IDs and option labels retain their exact answer mapping.
  // If those alone exceed the budget, the caller resolves safely without posting.
  function shortened(limit: number) {
    function text(value: string): string {
      return value.length<=limit ? value : `${value.slice(0,limit).replace(/[\uD800-\uDBFF]$/,'')}… [truncated]`;
    }
    return pack({...question,questions:question.questions.map(q=>({...q,text:text(q.text),
      ...(q.header===undefined ? {} : {header:text(q.header)})}))});
  }
  if (!fits(shortened(0))) return;
  let lo=0,hi=question.questions.reduce((max,q)=>Math.max(max,q.text.length,q.header?.length ?? 0),0);
  while (lo<hi) {
    const mid=Math.ceil((lo+hi)/2);
    if (fits(shortened(mid))) lo=mid;else hi=mid-1;
  }
  return shortened(lo);
}

export function createParentBridge(deps: ParentBridgeDeps): ParentBridge {
  const { ledger, outbox, clock, cfg, dir } = deps;
  const questions = new Map<string, LiveQuestion>();
  const approvals = new Map<string, LiveApproval>();
  // Operator cards that wait until the persisted opener (kv opening.<jobId>) settles.
  const waiting = new Map<string, string[]>();
  const kv = ledger.kv('parent-bridge');
  // Replies that wait until the hub has answered the post of a question.
  const unsure = new Set<() => void>(), cancelled = new Set<string>(), started = clock.now();

  function send(req: SendRequest, tag: string) { outbox.enqueue('send',req.idempotency_key,req,tag); outbox.kick(); }
  function jobMessage(job: JobRow): Pick<SendRequest, 'thread_id' | 'in_reply_to' | 'recipients' | 'priority'> {
    return {thread_id:job.threadId,in_reply_to:job.launchMessageId,recipients:[job.requester],priority:'wake'};
  }
  function note(job: JobRow, purpose: string, text: string) {
    ledger.tx(() => {
      const key = `vl.nt.${job.jobId}.${purpose}.${ledger.nextCounter(job.jobId,purpose)}`;
      send({...jobMessage(job),kind:'message',idempotency_key:key,content:{text:redactText(text).text}},job.jobId);
    });
  }
  function receipt(d: Delivery, note?: string) {
    outbox.enqueue('receipt',`vl.rc.${d.delivery_id}.processed`,{delivery_id:d.delivery_id,state:'processed',...(note ? {note} : {})},'parent-bridge');
    outbox.kick();
  }
  function card(row: ApprovalRow | QuestionRow): Card {
    const job=ledger.job(row.jobId), approval='approvalId' in row;
    const message=approval ? row.requestMessageId : row.messageId;
    // The hub refuses a reply to a message over 24 hours old, and the daemon
    // ends a session whose job thread refuses a post as expired. The first
    // message of the thread lives as long as the session.
    const root=approval && row.route==='operator' ? kv.get(`opener.${row.jobId}`) : job?.launchMessageId;
    return {id:approval ? row.approvalId : row.questionId,jobId:row.jobId,approval,to:approval ? row.addressee : job?.requester ?? '',
      thread:approval ? row.threadId : job?.threadId ?? null,message,parent:clock.now()-row.createdAt<20*3600000 ? message ?? root : root};
  }
  const outboxKey = (id: string, approval: boolean) => approval ? `vl.ar.${id}` : `vl.${id}`;
  /** Follows replacements to the newest card that was actually queued in the outbox. */
  function queuedReplacement(id: string, approval: boolean): string | undefined {
    let newest: string | undefined;
    const seen = new Set<string>([id]);
    for (let next = kv.get(`replaced.${id}`); next && !seen.has(next); next = kv.get(`replaced.${next}`)) {
      seen.add(next);
      if (ledger.enqueued(outboxKey(next, approval))) newest = next;
    }
    return newest;
  }
  function replacedFrom(id: string): string | undefined {
    return kv.get(`replaces.${id}`) ?? kv.keys('replaced.').find(k => kv.get(k) === id)?.slice('replaced.'.length);
  }
  /** Says under a replaced card that it no longer counts. One still in the outbox gets the note from onSent. */
  function noteReplaced(old: Card) {
    if (!queuedReplacement(old.id, old.approval) || !old.message || !old.thread) return;
    // The new card wakes its reader, so this only has to be read with it.
    send({idempotency_key:`vl.nt.replaced.${old.id}`,kind:'message',priority:'hold',thread_id:old.thread,...(old.parent ? {in_reply_to:old.parent} : {}),
      recipients:[old.to],content:{text:`${ASKED_AGAIN} Please answer that one: an answer to this one has no effect.`}},old.jobId);
  }
  function recordReplaced(old: ApprovalRow | QuestionRow, by: string) {
    const id = 'approvalId' in old ? old.approvalId : old.questionId;
    kv.set(`replaced.${id}`, by);
    kv.set(`replaces.${by}`, id);
  }
  /** After a replacement card is queued, notifies the latest prior queued card (if already sent). */
  function notifyReplaced(row: ApprovalRow | QuestionRow) {
    const approval = 'approvalId' in row, id = approval ? row.approvalId : row.questionId;
    const seen = new Set<string>([id]);
    for (let prev = replacedFrom(id); prev && !seen.has(prev); prev = replacedFrom(prev)) {
      seen.add(prev);
      if (!ledger.enqueued(outboxKey(prev, approval))) continue;
      const prior = approval ? ledger.approval(prev) : ledger.question(prev);
      if (prior) noteReplaced(card(prior));
      return;
    }
  }
  function authorized(job: JobRow, sender: string) {
    return sender === job.requester || dir.isOperator(sender) || job.input.relay_from?.includes(sender) === true;
  }
  function questionAnswer(row: QuestionRow, text: string, answeredBy = 'timeout'): QuestionAnswer {
    return {answers:Object.fromEntries(row.questions.map(q=>[q.id,text])),answeredBy};
  }
  function finishQuestion(row: QuestionRow, answer: QuestionAnswer, state: QuestionRow['state']) {
    if (ledger.question(row.questionId)?.state !== 'open') return;
    ledger.updateQuestion(row.questionId,{state,answeredBy:answer.answeredBy,...(state==='answered' ? {answers:answer.answers} : {})});
    questions.get(row.questionId)?.finish(answer);
    questions.delete(row.questionId);
  }
  function timeoutQuestion(id: string) {
    const row = ledger.question(id); if (!row || row.state !== 'open') return;
    finishQuestion(row,questionAnswer(row,TIMEOUT),'timed_out');
    const job = ledger.job(row.jobId); if (job) note(job,'question_timeout',TIMEOUT);
  }
  function ask(job: JobRow, request: AgentQuestion, signal: AbortSignal): Promise<QuestionAnswer> {
    if (request.questions.some(q=>q.secret)) {
      note(job,'secret_question',SECRET);
      return Promise.resolve({answers:Object.fromEntries(request.questions.map(q=>[q.id,SECRET])),answeredBy:'timeout'});
    }
    // An abandoned question was never answered, so its replay is a new one.
    let name = `${job.jobId}.${hash(request.requestId)}`, abandoned: QuestionRow | undefined, n = 2;
    for (;;n++) {
      const live = questions.get(`q.${name}`); if (live) return live.promise;
      const prior = ledger.question(`q.${name}`);
      if (!prior) break;
      if (prior.answers) return Promise.resolve({answers:prior.answers,answeredBy:prior.answeredBy!});
      if (prior.state !== 'abandoned') return Promise.resolve(questionAnswer(prior,TIMEOUT));
      abandoned = prior;name = `${job.jobId}.${hash(request.requestId)}.${n}`;
    }
    const questionId = `q.${name}`;
    const published = request.questions.map(q=>({id:q.id,...(q.header === undefined ? {} : {header:redactText(q.header).text}),
      text:redactText(q.text).text,options:(q.options ?? []).map(o=>redactText(o.label).text),allow_other:q.allowOther}));
    const message = boundedQuestion({v:1,question_id:questionId,blocking:request.blocking,questions:published});
    if (!message) {
      note(job,'question_oversized',`Question identifiers or options exceed the message budget. ${TIMEOUT}`);
      return Promise.resolve({answers:Object.fromEntries(request.questions.map(q=>[q.id,TIMEOUT])),answeredBy:'timeout'});
    }
    let resolve!: (answer: QuestionAnswer) => void;
    const promise = new Promise<QuestionAnswer>(done=>{resolve=done;});
    let alarm: Alarm | undefined;
    const abort = () => finishQuestion(row,questionAnswer(row,TIMEOUT),'abandoned');
    questions.set(questionId,{request,promise,finish(answer) {alarm?.cancel();signal.removeEventListener('abort',abort);resolve(answer);}});
    const row: QuestionRow = {questionId,jobId:job.jobId,messageId:null,blocking:request.blocking,questions:request.questions,
      state:'open',answeredBy:null,createdAt:clock.now(),expiresAt:clock.now()+cfg.questions.blocking_timeout_ms};
    ledger.tx(() => {
      ledger.putQuestion(row);
      if (abandoned) recordReplaced(abandoned,questionId);
      // A connection that drops again and again must not wake the requester each time.
      const repeated = n>3 && abandoned && clock.now()-abandoned.createdAt<60_000;
      send({...jobMessage(job),...(repeated ? {priority:'wake_idle'} : {}),kind:'message',idempotency_key:`vl.q.${name}`,...message},job.jobId);
      if (abandoned) notifyReplaced(row);
    });
    if (request.blocking) alarm = clock.timer(cfg.questions.blocking_timeout_ms,()=>timeoutQuestion(questionId));
    signal.addEventListener('abort',abort,{once:true});
    if (signal.aborted) abort();
    return promise;
  }

  function finishApproval(row: ApprovalRow, optionId: string, decidedBy: string, state: ApprovalRow['state'], decidedVia: string | null = null, reason?: string) {
    if (ledger.approval(row.approvalId)?.state !== 'open') return;
    ledger.updateApproval(row.approvalId,{state,decision:optionId,decidedBy,decidedVia,decidedAt:clock.now()});
    const live = approvals.get(row.approvalId);
    live?.finish({optionId,decidedBy,...(reason ? {reason} : {})});
    approvals.delete(row.approvalId);
  }
  function overrideFamily(row: ApprovalRow, decision: string, decidedBy: string, decidedVia: string | null) {
    // A parent card can still be overridden while its operator card is open.
    // Persist the actual choice on both cards before resolving the live hook.
    const seen = new Set<string>();
    const family: ApprovalRow[] = [];
    let current: ApprovalRow | undefined = row;
    while (current && !seen.has(current.approvalId)) {
      seen.add(current.approvalId);
      family.push(current);
      if (!current.escalatedTo) break;
      if (current.state !== 'escalated') return false;
      current = current.escalatedTo ? ledger.approval(current.escalatedTo) : undefined;
    }
    // Validate the whole family before writing any decisions: an escalated
    // ancestor is no longer live once its active descendant has terminated.
    if (!current || current.escalatedTo || current.state !== 'open') return false;
    for (const member of family) {
      ledger.updateApproval(member.approvalId,{state:'superseded',decision,decidedBy,decidedVia,decidedAt:clock.now()});
      approvals.get(member.approvalId)?.finish({optionId:decision,decidedBy});
      approvals.delete(member.approvalId);
    }
    return true;
  }
  function pendingOpener(jobId: string): string | undefined {
    const stored = kv.get(`opening.${jobId}`);
    if (stored) return stored;
    // Ledgers from before this key may still have an unsent opener waiting in the outbox.
    for (const row of ledger.pendingOutbox(Number.MAX_SAFE_INTEGER, Number.MAX_SAFE_INTEGER)) {
      if (row.kind !== 'send' || row.tag !== jobId) continue;
      const req = row.payload as SendRequest, id = req.approval_request?.approval_id;
      if (id && req.thread_id === undefined && ledger.approval(id)?.route === 'operator') return id;
    }
  }
  function dispatchOperator(id: string) {
    const row = ledger.approval(id), live = approvals.get(id);
    if (!row || row.state !== 'open' || !live) return;
    const thread = ledger.escalationThread(row.jobId);
    if (!thread) {
      const opener = pendingOpener(row.jobId);
      if (opener) {
        kv.set(`opening.${row.jobId}`, opener);
        const queue = waiting.get(row.jobId) ?? []; queue.push(id); waiting.set(row.jobId,queue); return;
      }
      kv.set(`opening.${row.jobId}`, id);
    }
    ledger.updateApproval(id,{threadId:thread});
    const parentId = kv.get(`parent.${id}`);
    send({idempotency_key:`vl.ar.${id}`,kind:'approval_request',priority:'wake',recipients:[row.addressee],
      ...(thread ? {thread_id:thread,...(kv.get(`opener.${row.jobId}`) ? {in_reply_to:kv.get(`opener.${row.jobId}`)} : {})} : {
        thread_title:[...redactText(`vl escalation: ${live.job.title}`).text].slice(0,200).join(''),
        expires_at:new Date(Math.min(live.job.deadlineAt,clock.now()+7*86400000)).toISOString()}),
      content:{text:live.card.text},metadata:{'launch.permission':row.permission,'launch.job_id':row.jobId,...(parentId ? {'launch.escalated_from':parentId} : {})},
      approval_request:{approval_id:id,question:live.card.question,options:row.options.map(o=>o.label),expires_at:new Date(row.expiresAt).toISOString(),escalate_to_operator:false}},row.jobId);
    notifyReplaced(row);
  }
  function releaseOperator(jobId: string, id: string) {
    const owner = kv.get(`opening.${jobId}`);
    if (owner && owner !== id) return;
    if (owner === id) kv.delete(`opening.${jobId}`);
    const queue = waiting.get(jobId) ?? []; waiting.delete(jobId);
    for (const next of queue) dispatchOperator(next);
  }
  function expire(id: string) {
    const row = ledger.approval(id), live = approvals.get(id);
    if (!row || row.state !== 'open' || live?.handedOn) return;
    if (row.route !== 'operator' && live?.route.onParentExpiry === 'escalate') escalate(row,live);
    else finishApproval(row,row.defaultOnExpiry,'expired','expired');
  }
  function trackTimer(row: ApprovalRow, live: LiveApproval): Alarm {
    return clock.timer(Math.max(0,row.expiresAt-clock.now()),()=>{
      if (approvals.get(row.approvalId) === live) expire(row.approvalId);
    });
  }
  const alarms = new Map<string, Alarm>();
  function operatorPrompt(parent: ApprovalRow, live: LiveApproval) {
    if (dir.loaded()) { operatorAsked(parent,live);return; }
    live.handedOn = true;
    void peersRead(live.job).then(() => { const row=ledger.approval(parent.approvalId);if (row?.state==='open') operatorAsked(row,live); })
      .catch(() => {
        deps.log.warn('permission request refused',{jobId:parent.jobId,code:'not handed on'});
        try {finishApproval(parent,parent.defaultOnExpiry,'expired','expired');} catch {approvals.delete(parent.approvalId);live.finish({optionId:parent.defaultOnExpiry,decidedBy:'expired'});}
      });
  }
  function operatorAsked(parent: ApprovalRow, live: LiveApproval) {
    const id = newApprovalId(clock.now()), operator = dir.operatorPeerId();
    if (!operator) {
      deps.log.warn('permission request refused',{jobId:parent.jobId,code:'no operator peer'});
      finishApproval(parent,parent.defaultOnExpiry,'expired','expired');return;
    }
    const row: ApprovalRow = {...parent,approvalId:id,route:'operator',requestMessageId:null,threadId:null,addressee:operator,
      options:parent.options.slice(0,parent.permission.options.length),state:'open',escalatedTo:null,createdAt:clock.now(),expiresAt:clock.now()+cfg.approvals.operator_expires_ms,
      decidedAt:null,decidedBy:null,decidedVia:null,decision:null};
    approvals.set(id,live); // dispatchOperator() looks for it.
    try {
      ledger.tx(() => {
        ledger.updateApproval(parent.approvalId,{state:'escalated',escalatedTo:id,decidedAt:clock.now()});
        ledger.putApproval(row);kv.set(`parent.${id}`,parent.approvalId);dispatchOperator(id);
      });
    } catch (error) {approvals.delete(id);throw error;}
    approvals.delete(parent.approvalId);alarms.get(parent.approvalId)?.cancel();alarms.delete(parent.approvalId);
    live.activeId=id;live.handedOn=false;alarms.set(id,trackTimer(row,live));
  }
  function escalate(row: ApprovalRow, live: LiveApproval) { operatorPrompt(row,live); }
  /** The request as it is judged and shown, and who is asked. Routed on the complete request, never the published copy: shortening to
   * the 6 KiB cap can drop a privileged command suffix or a sensitive path. */
  function routed(job: JobRow, workspaceRoot: string, req: PermissionRequest) {
    const context = {machineId:cfg.host,jobId:job.jobId,permissionMode:job.permissionMode,preset:job.preset,backend:job.backend,workspaceRoot,home:deps.home};
    const canonical = canonicalPermission({...req.permission,options:req.options},context);
    return {context,canonical,route:deps.route(canonical,job,req.permission.paths?.map(p=>p.path) ?? [])};
  }
  /** Binds the complete, unredacted operation and actual routing authority. Legacy request-id-only cache entries carry no such proof and are ignored. */
  const keyOf = (job: JobRow, permission: LaunchPermission, route: ApprovalRoute, req: PermissionRequest, operator?: string) =>
    `request.v2.${job.jobId}.${createHash('sha256').update(JSON.stringify({ requestId:req.requestId,permission,route,
      authority:{addressee:route.to === 'operator' ? operator : job.requester,operator,relayFrom:job.input.relay_from ?? []},options:req.options,defaultOnExpiry:req.defaultOnExpiry })).digest('hex')}`;
  /** The card to which this one was handed on last, or this one. */
  function latest(row: ApprovalRow | undefined): ApprovalRow | undefined {
    while (row?.escalatedTo) {const next=ledger.approval(row.escalatedTo);if (!next) break;row=next;}
    return row;
  }
  /** Who was asked or has answered besides the requester: the operator of that time. */
  const operators = (row: ApprovalRow, job: JobRow) => [row.addressee,row.decidedBy].filter(id => id && id!=='expired' && id!==job.requester);
  const filesUnknown = (req: PermissionRequest) => req.permission.kind==='edit' && req.permission.fidelity.paths==='enforced' && !req.permission.paths?.length;
  function requestPermission(job: JobRow, workspaceRoot: string, req: PermissionRequest, signal: AbortSignal): Promise<PermissionDecision> {
    if (filesUnknown(req)) {
      note(job,'files_unknown','The agent asked to change files, but the launcher could not find out which files, so it denied the request. Ask the agent to try the change again.');
      throw new PermissionRefused('files unknown');
    }
    const {context,canonical,route} = routed(job,workspaceRoot,req);
    const initial = finishPermission(canonical,context);
    const withEscalate = route.to !== 'operator' && route.escalateOption;
    // Normalize labels using local surrogate IDs, then restore the opaque IDs.
    // The launcher control gets a distinct ID even if a backend uses 'escalate'.
    const backendOptions = initial.options;
    const ids = new Set(backendOptions.map(o=>o.id));
    let escalationId='escalate';
    while (ids.has(escalationId)) escalationId+=':';
    const options = approvalOptions(backendOptions.map((o,i)=>({...o,id:`option-${i}`})),withEscalate)
      .map((o,i)=>({...o,optionId:i<backendOptions.length ? backendOptions[i].id : escalationId}));
    const normalized = options.slice(0,backendOptions.length).map(o=>({id:o.optionId,label:o.label,grants:o.grants}));
    // Re-finalize the original draft after reserved-label normalization so the
    // serialized byte cap includes every published suffix. Escalation reuses it.
    const finished = finishPermissions({...canonical,options:normalized},context), permission = finished.published;
    finished.full.redacted ||= canonical.redacted;
    permission.redacted ||= initial.redacted;
    // The buttons are exactly the published labels: a decision is matched by label.
    for (const [i,o] of permission.options.entries()) options[i].label = o.label;
    if (!options.some(o=>o.optionId===req.defaultOnExpiry && ['deny','deny_always','cancel'].includes(o.grants))) throw new PermissionRefused('invalid permission expiry option');
    const operator = dir.operatorPeerId();
    const addressee = route.to === 'operator' ? operator : job.requester;
    if (!addressee) {
      deps.log.warn('permission request refused',{jobId:job.jobId,code:'no operator peer'});
      return Promise.resolve({optionId:req.defaultOnExpiry,decidedBy:'expired'});
    }
    const requestKey = keyOf(job,canonical,route,req,operator);
    // The second: the same request, asked of the requester before the peers were read.
    // It counts only while the operator is still the one who got it.
    const unread = ledger.approval(kv.get(keyOf(job,canonical,route,req)) ?? ''), asked = kv.get(requestKey);
    const prior = asked ? ledger.approval(asked) : unread && operators(latest(unread)!,job).every(id=>id===operator) ? unread : undefined;
    let abandoned: ApprovalRow | undefined;
    if (prior) {
      const row = latest(prior)!;
      const live=approvals.get(row.approvalId);if (live) return live.promise;
      // Nobody answered an abandoned request, so its replay asks again.
      if (row.state!=='abandoned') return Promise.resolve({optionId:row.decision ?? row.defaultOnExpiry,decidedBy:row.decidedBy ?? 'expired'});
      abandoned = row;
    }
    // Keep an escalated approval with the operator, where its replacement note goes.
    const toOperator = route.to === 'operator' || abandoned?.route === 'operator';
    const target = toOperator ? operator : addressee;
    if (!target) {
      deps.log.warn('permission request refused',{jobId:job.jobId,code:'no operator peer'});
      return Promise.resolve({optionId:req.defaultOnExpiry,decidedBy:'expired'});
    }
    const parentId = toOperator && abandoned ? kv.get(`parent.${abandoned.approvalId}`) ?? (prior && prior.approvalId !== abandoned.approvalId ? prior.approvalId : undefined) : undefined;
    const rowOptions = toOperator ? options.slice(0,permission.options.length) : options;
    const id = newApprovalId(clock.now());
    let resolve!: (answer: PermissionDecision) => void;
    const promise = new Promise<PermissionDecision>(done=>{resolve=done;});
    const abort = () => {
      const row=ledger.approval(live.activeId);if (row) finishApproval(row,row.defaultOnExpiry,'expired','abandoned');
    };
    const live: LiveApproval = {job,card:approvalCard(finished,redactShownText(req.summary).text,req.options,req.inputUnread),route,activeId:id,promise,
      finish(answer) {alarms.get(live.activeId)?.cancel();alarms.delete(live.activeId);signal.removeEventListener('abort',abort);resolve(answer);}};
    const row: ApprovalRow = {approvalId:id,jobId:job.jobId,route:toOperator ? 'operator' : route.to,requestMessageId:null,threadId:toOperator ? null : job.threadId,
      addressee:target,backendRequestId:req.requestId,options:rowOptions,defaultOnExpiry:req.defaultOnExpiry,permission,state:'open',decidedBy:null,decidedVia:null,decision:null,escalatedTo:null,
      createdAt:clock.now(),expiresAt:clock.now()+(toOperator ? cfg.approvals.operator_expires_ms : route.parentExpiresMs),decidedAt:null};
    ledger.tx(() => {
      ledger.putApproval(row);kv.set(requestKey,id);
      if (parentId) {kv.set(`parent.${id}`,parentId);ledger.updateApproval(parentId,{escalatedTo:id});}
      if (abandoned) recordReplaced(abandoned,id);
      approvals.set(id,live);alarms.set(id,trackTimer(row,live));
      if (toOperator) dispatchOperator(id);
      else {
        send({...jobMessage(job),idempotency_key:`vl.ar.${id}`,kind:'approval_request',content:{text:live.card.text},metadata:{'launch.permission':permission},
          approval_request:{approval_id:id,question:live.card.question,options:rowOptions.map(o=>o.label),expires_at:new Date(row.expiresAt).toISOString(),escalate_to_operator:route.escalateToOperator}},job.jobId);
        if (abandoned) notifyReplaced(row);
      }
    });
    signal.addEventListener('abort',abort,{once:true});if(signal.aborted) abort();
    return promise;
  }

  outbox.onSent((row: OutboxRow, result: unknown) => {
    if (row.kind !== 'send' || !result || typeof result !== 'object') return;
    const res = result as {message_id?: unknown; thread_id?: unknown};
    if (typeof res.message_id !== 'string' || typeof res.thread_id !== 'string') return;
    const req = row.payload as SendRequest;
    const questionId = (req.metadata?.['launch.question'] as {question_id?: string} | undefined)?.question_id;
    if (questionId && ledger.question(questionId)) {
      ledger.updateQuestion(questionId,{messageId:res.message_id});noteReplaced(card(ledger.question(questionId)!));
    }
    for (const look of [...unsure]) look();
    const id=req.approval_request?.approval_id, approval=id ? ledger.approval(id) : undefined;
    if (id && approval) {
      ledger.tx(() => {
        ledger.updateApproval(id,{requestMessageId:res.message_id as string,threadId:res.thread_id as string});
        if (approval.route==='operator') {
          if (!ledger.escalationThread(approval.jobId)) {
            ledger.setEscalationThread(approval.jobId,res.thread_id as string);kv.set(`opener.${approval.jobId}`,res.message_id as string);
          }
          releaseOperator(approval.jobId,id);
        }
        noteReplaced(card(ledger.approval(id)!));
      });
    }
  });
  outbox.onRejected((row) => {
    const req = row.payload as SendRequest, id=req.approval_request?.approval_id;
    if (id) {
      ledger.tx(() => {
        const approval=ledger.approval(id);
        if (approval) {
          finishApproval(approval,approval.defaultOnExpiry,'expired','abandoned');
          if (approval.route==='operator') releaseOperator(approval.jobId,id);
        }
      });
    }
    const questionId=(req.metadata?.['launch.question'] as {question_id?:string} | undefined)?.question_id;
    if (questionId) timeoutQuestion(questionId);
    for (const look of [...unsure]) look();
  });

  /** The requester can answer a question before the hub's answer to its post has named it here.
   * Waits for that answer while d replies to a message that nobody here knows, and no cancel waits behind it. */
  async function questionNamed(d: Delivery, parent: string, stopping?: AbortSignal): Promise<'stopped' | undefined> {
    const job=ledger.jobByThread(d.message.thread_id), began=clock.now();
    if (!job || parent===job.launchMessageId || !authorized(job,d.message.sender)) return;
    while (!cancelled.has(job.jobId) && !ledger.questionByMessage(parent)) {
      const postedAt=ledger.questionPostedAt(job.jobId);
      if (postedAt===undefined || ledger.posted(parent)) return; // In this order: posted() reads the whole outbox.
      const until=Math.max(started,Math.min(began,postedAt))+HUB_ANSWER_MS; // A launcher that starts posts it again.
      if (clock.now()>=until) return;
      await new Promise<void>(resolve => {
        const look=() => {alarm.cancel();unsure.delete(look);stopping?.removeEventListener('abort',look);resolve();};
        const alarm=clock.timer(until-clock.now(),look);
        unsure.add(look);stopping?.addEventListener('abort',look,{once:true});
        if (stopping?.aborted) look();
      });
      if (stopping?.aborted) return 'stopped';
    }
  }

  function matchesThread(d: Delivery, row: ApprovalRow): boolean {
    // The operator can answer before the hub's reply to the opener names its thread.
    if (row.threadId === null) return row.route==='operator' && d.message.sender===row.addressee;
    return d.message.thread_id===row.threadId;
  }
  /** Tells whoever sent d, where they sent it, that their answer changed nothing. Once per card and person. */
  function answerLost(row: ApprovalRow | QuestionRow, d: Delivery, purpose: 'late' | 'superseded' | 'answered', text: string) {
    const {id,parent}=card(row);
    if (d.message.sender!=='hub') send({idempotency_key:`vl.nt.${purpose}.${id}.${d.message.sender}`,kind:'message',priority:'wake',
      thread_id:d.message.thread_id,...(parent ? {in_reply_to:parent} : {}),recipients:[d.message.sender],content:{text}},row.jobId);
    receipt(d);
  }
  /** Whether an answer only repeats the one that counted. */
  function repeats(row: ApprovalRow, sender: string, label: string): boolean {
    return row.decidedBy===sender && row.options.some(o=>o.optionId===row.decision && o.label===label);
  }
  /** Why a closed card takes no answer, when nobody had answered it. */
  function unanswered(row: ApprovalRow | QuestionRow): string | undefined {
    if (row.state==='expired') return 'The request had expired, so the launcher had already denied it.';
    if (row.state!=='abandoned') return;
    const c = card(row);
    return queuedReplacement(c.id, c.approval) ? `${ASKED_AGAIN} Please answer that one.` :
      'The turn that asked had ended, or the launcher had lost its connection to the agent. If the agent still waits for an answer, you will be asked again.';
  }
  /** For a reply to a card that is closed. The person's own answer may be the one that counted, so only the reply is said to be lost. */
  function replyLost(row: ApprovalRow, d: Delivery) {
    let last=row;
    for (let next=ledger.approval(row.escalatedTo ?? '');next;next=ledger.approval(next.escalatedTo ?? '')) last=next;
    const why=unanswered(last) ?? (last.state==='open' ? 'The operator has been asked to answer this request.' : 'This request was already answered.');
    answerLost(row,d,row.state==='superseded' || row.state==='escalated' ? 'superseded' : row.state==='decided' ? 'answered' : 'late',`${why} Your reply was not passed on.`);
  }
  /** Whether the peers say who is asked: the operator, or somebody whom the config names by who created the requester. */
  function peersDecide(job: JobRow, root: () => string, req: PermissionRequest): boolean {
    if (filesUnknown(req)) return false; // Nobody is asked.
    if (cfg.approvals.to_operator.requesters.length || Object.values(cfg.relays).some(relay=>relay.principals.length)) return true;
    try {
      const {canonical,route} = routed(job,root(),req), own = keyOf(job,canonical,route,req);
      // Or it was asked when the peers were read, before a restart. Its answer counts, or the same person is asked again: only its key can say so.
      // Under its own key that is so only when the operator got it.
      return route.to==='operator' || kv.keys(`request.v2.${job.jobId}.`).some(key => {
        const row = latest(ledger.approval(kv.get(key)!));
        return row?.backendRequestId===req.requestId && (key!==own || row.route==='operator' || operators(row,job).length>0);
      });
    } catch {return false;} // The request itself says what is wrong with it.
  }
  /** Waits until the peers were read once: they say who the operator is and who created the requester, so who may answer. */
  async function peersRead(job: JobRow, signal?: AbortSignal): Promise<boolean> {
    for (const until=clock.now()+PEERS_WAIT_MS;;) {
      try {
        if (signal?.aborted || ledger.job(job.jobId)?.state==='ended') return false;
        if (dir.loaded()) return true;
      } catch { /* The ledger. The next look asks it again. */ }
      if (clock.now()>=until) return false;
      // A timer of the launcher, which its stop ends: nobody then waits for an answer.
      await new Promise<void>(done=>{
        const end=()=>{alarm.cancel();signal?.removeEventListener('abort',end);done();}, alarm=clock.timer(1000,end);
        signal?.addEventListener('abort',end,{once:true});
      });
    }
  }
  const bridge: ParentBridge = {
    hooksFor(job,workspaceRoot,onEvent) {
      return {onQuestion:(q,s)=>ask(job,q,s),
        onPermissionRequest(r,s) {
          const root=() => typeof workspaceRoot === 'function' ? workspaceRoot() : workspaceRoot;
          const request=() => {
            try {return requestPermission(job,root(),r,s);}
            catch (error) {
              // The backend answers no without asking anyone, so leave a trace.
              deps.log.warn('permission request refused',{jobId:job.jobId,code:error instanceof PermissionRefused ? error.message : 'permission_failed'});
              throw error;
            }
          };
          if (dir.loaded() || !peersDecide(job,root,r)) return request();
          return peersRead(job,s).then(read => {
            if (read) return request();
            if (!s.aborted) deps.log.warn('permission request refused',{jobId:job.jobId,code:'peers not read'});
            return {optionId:r.defaultOnExpiry,decidedBy:'expired'};
          });
        },
        onEvent(ev) {try {onEvent(ev);} catch {deps.log.warn('parent bridge event handler failed');}}};
    },
    async handleApprovalResponse(d) {
      const response=d.message.approval_response;
      if (d.message.kind!=='approval_response' || !response) return 'unrelated';
      const row=ledger.approval(response.approval_id);
      if (!row || !matchesThread(d,row)) return 'unrelated';
      const sender=d.message.sender;
      if (!(sender===row.addressee || (sender==='hub' && response.decision==='expired'))) {receipt(d,'not_relayed');return 'consumed';}
      if (row.state!=='open') {
        const why=unanswered(row);
        if (why) answerLost(row,d,'late',`Your answer was not applied. ${why}`);
        // The answer that escalated the request can arrive again.
        else if ((row.state==='superseded' && !repeats(row,sender,response.decision)) || (row.state==='escalated' && response.decision!=='escalate')) answerLost(row,d,'superseded','This approval was superseded. Your answer was not applied.');
        else if (row.state==='decided' && !repeats(row,sender,response.decision)) replyLost(row,d);
        else receipt(d);
        return 'consumed';
      }
      if (response.decision==='expired' && sender==='hub') expire(row.approvalId);
      else {
        const option=row.options.find(o=>o.label===response.decision);
        if (!option) {receipt(d,'invalid_option');return 'consumed';}
        const live=approvals.get(row.approvalId);
        if (option.label==='escalate' && !row.permission.options.some(o=>o.id===option.optionId) && row.route!=='operator' && live?.route.escalateOption) escalate(row,live);
        else finishApproval(row,option.optionId,sender,'decided',parseDecidedVia(d.message.metadata) ?? null);
      }
      receipt(d);return 'consumed';
    },
    async handleThreadReply(d,stopping) {
      if (d.message.kind!=='message') return 'unrelated';
      const parent=d.message.in_reply_to;
      if (parent && await questionNamed(d,parent,stopping)) return 'stopped';
      const row=parent ? ledger.approvalByRequestMessage(parent) : undefined;
      if (row && matchesThread(d,row)) {
        const decision=parseDecision(d.message.metadata);
        if (dir.isOperator(d.message.sender) && decision) {
          const option=row.options.find(o=>o.label===decision && row.permission.options.some(p=>p.id===o.optionId));
          if (!option) {receipt(d,'invalid_option');return 'consumed';}
          if (row.state==='open' || row.state==='escalated') {
            const job=ledger.job(row.jobId);
            const parentId = kv.get(`parent.${row.approvalId}`);
            const original = (parentId ? ledger.approval(parentId) : undefined) ?? row;
            const overridden=ledger.tx(() => {
              if (!overrideFamily(original,option.optionId,d.message.sender,parseDecidedVia(d.message.metadata) ?? null)) return false;
              if(job) send({...jobMessage(job),idempotency_key:`vl.ac.${original.approvalId}`,kind:'message',content:{text:'Approval closed by operator.'},
                metadata:buildApprovalClosed({approval_id:original.approvalId,superseded_by:'operator',decision:option.label})},row.jobId);
              return true;
            });
            if (!overridden) {replyLost(row,d);return 'consumed';}
          } else if (!repeats(row,d.message.sender,option.label)) {replyLost(row,d);return 'consumed';}
          receipt(d);return 'consumed';
        }
        if (row.state!=='open' && d.message.sender===row.addressee) {replyLost(row,d);return 'consumed';}
        receipt(d,'not_relayed');return 'consumed';
      }
      const q=parent ? ledger.questionByMessage(parent) : undefined;
      if (q) {
        const job=ledger.job(q.jobId);
        if (!job || d.message.thread_id!==job.threadId) return 'unrelated';
        if (!authorized(job,d.message.sender)) {receipt(d,'not_relayed');return 'consumed';}
        if (q.state!=='open') {
          const why=unanswered(q);
          if (why) answerLost(q,d,'late',`Your answer was not applied. ${why}`);
          else receipt(d);
          return 'consumed';
        }
        const structured=parseAnswers(d.message.metadata);
        function answers(values: Record<string,string>): Record<string,string> | undefined {
          if (Object.keys(values).length!==q!.questions.length) return;
          const result: Record<string,string> = {};
          const published=(questions.get(q!.questionId)?.request.questions ?? q!.questions);
          for (const question of published) {
            if (!Object.hasOwn(values,question.id)) return;
            const value=values[question.id],label=question.options?.find(o=>redactText(o.label).text.toLowerCase()===value.trim().toLowerCase())?.label;
            if (label===undefined && !question.allowOther) return;
            Object.defineProperty(result,question.id,{value:label ?? value,enumerable:true});
          }
          return result;
        }
        const resolved=(structured?.question_id===q.questionId ? answers(structured.answers) : undefined) ??
          answers(Object.fromEntries(q.questions.map(question=>[question.id,d.message.content.text])));
        if (resolved) finishQuestion(q,{answers:resolved,answeredBy:d.message.sender},'answered');
        receipt(d,resolved ? undefined : 'invalid_answer');return 'consumed';
      }
      if (ledger.jobByEscalationThread(d.message.thread_id)) {receipt(d,'not_relayed');return 'consumed';}
      return 'unrelated';
    },
    cancelQueued(jobId) {cancelled.add(jobId);for (const look of [...unsure]) look();},
    open(jobId) {return {approvals:ledger.openApprovals(jobId).length,questions:ledger.openQuestions(jobId).length};},
    abandonAll(jobId,reason) {
      for (const row of ledger.openApprovals(jobId)) finishApproval(row,row.defaultOnExpiry,'expired','abandoned',null,reason);
      for (const row of ledger.openQuestions(jobId)) finishQuestion(row,questionAnswer(row,TIMEOUT),'abandoned');
      waiting.delete(jobId);cancelled.delete(jobId);
    },
  };
  return bridge;
}
