import type { Attachment, Delivery } from '../../hub-client/src/wire.ts';
import type { JobRow, Ledger } from './ledger.ts';

export type RelayRole = 'requester' | 'operator' | 'relay_from';
export type RelayDecision = { relay: true; role: RelayRole } | { relay: false; note: 'not_relayed' | 'self' };
export function relayDecision(sender: string, job: Pick<JobRow, 'requester' | 'input'>, self: string, isOperator: (id: string) => boolean): RelayDecision {
  if (sender === self) return { relay: false, note: 'self' };
  if (isOperator(sender)) return { relay: true, role: 'operator' };
  if (sender === job.requester) return { relay: true, role: 'requester' };
  if (job.input.relay_from?.includes(sender)) return { relay: true, role: 'relay_from' };
  return { relay: false, note: 'not_relayed' };
}
/** Whether the requester of a job cancels it with this message. */
export function cancelsJob(m: Delivery['message'], job: Pick<JobRow, 'jobId' | 'threadId' | 'requester'>): boolean {
  return m.kind === 'job_status' && m.job_status?.state === 'cancelled' && m.job_status.job_id === job.jobId && m.thread_id === job.threadId && m.sender === job.requester;
}
/** Whether a cancel for this job is already admitted and waiting in the ingress queue. */
export function queuedCancelFor(ledger: Pick<Ledger, 'queuedStatuses'>, job: Pick<JobRow, 'jobId' | 'threadId' | 'requester'>): boolean {
  try { return ledger.queuedStatuses(job.threadId).some(row => cancelsJob(row.delivery.message, job)); } catch { return false; }
}
// Strip line separators, terminal controls and directional overrides from labels.
const label = (s: string) => s.replace(/[\p{Cc}\p{Cf}\p{Zl}\p{Zp}]/gu, '');
export function formatRelayed(item: { role: RelayRole; name: string; peerId: string; messageId: string; text: string; attachments: Attachment[] }): string {
  const from = item.role === 'operator' ? 'From: operator' : 'from';
  const header = `[vecnet] ${from} ${label(item.name)} (${item.peerId}), ${item.messageId}:`;
  const text = item.text.replace(/\r\n?/g, '\n').split('\n').map(line => `> ${line}`).join('\n');
  const attachments = item.attachments.length ? `\n[attachments not forwarded: ${item.attachments.map(a => `${label(a.name ?? 'unnamed')} (${a.sha256.slice(0, 12)})`).join(', ')}]` : '';
  return `${header}\n${text}${attachments}`;
}
