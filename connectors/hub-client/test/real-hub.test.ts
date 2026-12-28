import test from 'node:test';
import assert from 'node:assert/strict';
import { subscribe, unsubscribe } from 'node:diagnostics_channel';
import { chmodSync, mkdtempSync, writeFileSync } from 'node:fs';
import { rm } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { startRealHub } from '../testing/real-hub.ts';

// Stands in for vecnet-hub. Like Go's http.Server it ends idle connections on
// SIGTERM, but waits for one on which no request has arrived.
const HUB = `#!${process.execPath}
const http = require('node:http');
if (process.argv[2] === 'init') { console.log('operator peer: peer_op\\noperator secret: s'); process.exit(0); }
const unused = new Set();
let stopping = false;
const end = () => { if (stopping && !unused.size) process.exit(0); };
const server = http.createServer((req, res) => { unused.delete(req.socket); res.writeHead(200); res.write('open'); });
server.on('connection', s => { unused.add(s); s.on('error', () => {}); s.on('close', () => { unused.delete(s); end(); }); });
process.on('SIGTERM', () => { stopping = true; end(); });
server.listen(0, '127.0.0.1', () => console.log('listening on http://127.0.0.1:' + server.address().port));
`;

// fetch opens a new connection after an aborted stream and may send nothing on it.
// The real hub waited over 4 s for such a connection at the end of every end-to-end test.
test('a stopped test hub does not wait for a connection that fetch left unused', { timeout: 20_000, skip: process.platform === 'win32' && 'Windows ends the hub at once' }, async t => {
  const dir = mkdtempSync(join(tmpdir(), 'vecnet-fake-hub-'));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const bin = join(dir, 'hub.cjs');
  writeFileSync(bin, HUB);
  chmodSync(bin, 0o700);
  const hub = await startRealHub({ bin });
  t.after(() => hub.stop());
  // Without the wait for the second connection the hub could end before fetch opens it.
  let connections = 0, reopened!: () => void;
  const second = new Promise<void>(resolve => { reopened = resolve; });
  const connected = () => { if (++connections === 2) reopened(); };
  subscribe('undici:client:connected', connected);
  t.after(() => unsubscribe('undici:client:connected', connected));
  const stream = new AbortController();
  const response = await fetch(hub.url, { signal: stream.signal });
  await response.body!.getReader().read();
  stream.abort();
  // A fetch that opens none leaves the hub nothing to wait for.
  let timer: NodeJS.Timeout | undefined;
  await Promise.race([second, new Promise(resolve => { timer = setTimeout(resolve, 2_000); })]);
  clearTimeout(timer);
  const started = performance.now();
  await hub.stop();
  const took = Math.round(performance.now() - started);
  assert.ok(took < 1_500, `the hub took ${took} ms to end`);
});
