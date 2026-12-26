import type { SendRequest } from '../../hub-client/src/wire.ts';

/** No reply is longer. The hub takes 64 KiB. */
export const REPLY_CAP = 60 * 1024;

/** The first `bytes` bytes of a text, without a character that is cut in two. */
export function prefix(s: string, bytes: number): string {
  const data = Buffer.from(s);
  let end = Math.max(0, Math.min(bytes, data.length));
  while (end > 0 && end < data.length && (data[end] & 0xc0) === 0x80) end--;
  return data.subarray(0, end).toString('utf8');
}
const marker = (size: number | string, attached: boolean) => `\n[truncated: ${size} bytes; ${attached ? 'full text attached' : 'the full text could not be attached'}]`;
/** A text that is too long for a reply, cut and marked. */
export function shortened(text: string, size: number | string, attached: boolean): string {
  const end = marker(size, attached);
  return prefix(text, REPLY_CAP - Buffer.byteLength(end)) + end;
}
/** The same post without its file, for a hub that does not take the file. */
export function withoutFile({ attachments: _, ...req }: SendRequest): SendRequest {
  const cut = /\n\[truncated: (\d+) bytes; full text attached\]$/.exec(req.content.text);
  return cut ? { ...req, content: { ...req.content, text: shortened(req.content.text.slice(0, cut.index), cut[1], false) } } : req;
}
