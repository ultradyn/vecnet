import { assert, cleanBuild, withDemo } from './lib.mjs';
try {
 await withDemo({ many: true }, async ({ page, shot, demo, countRequests, asPeer, fail, allowConsole }) => {
  // The first load fails, as during a hub restart. Nothing about threads
  // changes afterwards: the list must come back on the hub's next answer.
  allowConsole(/status of 503/);
  const list = u => u.pathname === '/v1/admin/threads' && !u.searchParams.has('exclude_participant');
  await fail(list, 503, 'unavailable', 'Hub restarting');
  await page.goto(demo.url + '/ui/#threads');
  const rows = page.locator('.thread-results tbody tr'), retry = page.locator('.thread-browser').getByRole('button', { name: 'Retry', exact: true });
  await retry.waitFor();
  assert(await page.getByText('No threads match.', { exact: false }).count() === 0, 'an outage reads as no matching threads');
  await shot('threads-unavailable');
  await page.unroute(list);
  assert((await asPeer('codex', 'POST', '/v1/presence', { state: 'working', at: new Date().toISOString() })).ok, 'presence for codex');
  await page.waitForFunction(() => document.querySelectorAll('.thread-results tbody tr').length === 50);
  assert(await retry.isHidden(), 'Retry stayed after the list loaded');
  // Past 200 rows, the most one request returns, a refresh needs a second page.
  for (let n = 100; n <= 250; n += 50) {
   await page.getByRole('button', { name: 'Load more', exact: true }).click();
   await page.waitForFunction(n => document.querySelectorAll('.thread-results tbody tr').length === n, n);
  }
  await page.getByRole('checkbox', { name: 'Select all loaded threads' }).check();
  const originalIDs = await rows.evaluateAll(xs => xs.map(x => x.dataset.threadId));
  const reload = page.waitForResponse(r => { const u = new URL(r.url()); return list(u) && u.searchParams.get('limit') === '50' && u.searchParams.has('cursor'); });
  const archived = await asPeer('operator', 'POST', `/v1/admin/threads/${originalIDs[0]}/archive`);
  assert(archived.ok, 'external archive failed'); await reload;
  await page.waitForFunction(id => !document.querySelector(`[data-thread-id="${id}"]`), originalIDs[0]);
  assert(await rows.count() === 250, 'live refresh collapsed loaded depth');
  assert(await rows.locator('input:checked').count() === 249, 'selection retained an absent thread');
  assert(await page.getByRole('checkbox', { name: 'Select all loaded threads' }).evaluate(el => !el.checked && el.indeterminate), 'master selection did not reflect visible rows');
  await page.getByRole('checkbox', { name: 'Select all loaded threads' }).check();
  await page.getByRole('checkbox', { name: 'Select all loaded threads' }).uncheck();
  const search = page.getByRole('searchbox', { name: 'Search thread titles' });
  await page.getByRole('combobox', { name: 'Thread state' }).selectOption('all');
  await page.getByRole('combobox', { name: 'Participant', exact: true }).fill(demo.peers['browse-10'].id);
  await page.getByRole('combobox', { name: 'Participant', exact: true }).press('Tab');
  await page.waitForFunction(() => document.querySelectorAll('.thread-results tbody tr').length === 5);
  assert((await page.locator(`option[value="${demo.peers['browse-10'].id}"]`).getAttribute('label')).includes('archived'), 'archived participant is not labelled');
  await page.getByRole('combobox', { name: 'Participant', exact: true }).fill('');
  await page.getByRole('combobox', { name: 'Participant', exact: true }).press('Tab');
  await page.getByRole('combobox', { name: 'Thread state' }).selectOption('open');
  await search.fill('Browse project 030');
  await page.waitForFunction(() => document.querySelectorAll('.thread-results tbody tr').length === 1 && document.querySelector('.thread-results').textContent.includes('Browse project 030'));
  const reads = countRequests(req => new URL(req.url()).pathname === '/v1/admin/threads');
  await page.getByRole('combobox', { name: 'Participant', exact: true }).fill('not-a-peer');
  await page.getByRole('combobox', { name: 'Participant', exact: true }).press('Tab');
  await page.getByRole('status').filter({ hasText: 'No such participant' }).waitFor();
  assert(countRequests(req => new URL(req.url()).pathname === '/v1/admin/threads') === reads, 'unknown participant sent a request');
  await page.getByRole('combobox', { name: 'Participant', exact: true }).fill(demo.peers['browse-30'].id);
  await page.getByRole('combobox', { name: 'Participant', exact: true }).press('Tab');
  await page.waitForFunction(() => document.querySelectorAll('.thread-results tbody tr').length === 1);
  await page.getByRole('combobox', { name: 'Participant', exact: true }).fill(demo.peers['browse-31'].id);
  await page.getByRole('combobox', { name: 'Participant', exact: true }).press('Tab');
  await page.getByText('No threads match.', { exact: false }).waitFor();
  await page.getByRole('combobox', { name: 'Participant', exact: true }).fill('');
  await page.getByRole('combobox', { name: 'Participant', exact: true }).press('Tab');
  await search.fill('Browse project 03');
  await page.waitForFunction(() => document.querySelectorAll('.thread-results tbody tr').length === 10);
  await page.getByRole('checkbox', { name: 'Only mine' }).check();
  assert(await page.getByRole('combobox', { name: 'Participant', exact: true }).inputValue() === '', 'mine did not clear participant');
  await page.getByRole('checkbox', { name: 'Only mine' }).uncheck();
  const names = await rows.locator('td:nth-child(2) a').allTextContents();
  await page.getByRole('checkbox', { name: 'Select all loaded threads' }).check();
  await page.getByRole('button', { name: 'Archive selected', exact: true }).click();
  await page.getByRole('button', { name: 'Confirm archive selected', exact: true }).click();
  await page.getByText('No threads match.', { exact: false }).waitFor();
  await page.getByRole('combobox', { name: 'Thread state' }).selectOption('archived');
  await page.waitForFunction(() => document.querySelectorAll('.thread-results tbody tr').length === 10);
  assert(JSON.stringify(await rows.locator('td:nth-child(2) a').allTextContents()) === JSON.stringify(names), 'bulk archived rows differ');
  await shot('threads-archived');
  await page.getByRole('checkbox', { name: 'Select all loaded threads' }).check();
  await page.getByRole('button', { name: 'Unarchive selected', exact: true }).click();
  await page.getByRole('button', { name: 'Confirm unarchive selected', exact: true }).click();
  await page.getByText('No threads match.', { exact: false }).waitFor();
  await page.getByRole('combobox', { name: 'Thread state' }).selectOption('open');
  await page.waitForFunction(() => document.querySelectorAll('.thread-results tbody tr').length === 10);
  await shot('threads-dark');
  await page.evaluate(() => { document.documentElement.dataset.theme = 'light'; }); await shot('threads-light');
  await page.setViewportSize({ width: 390, height: 844 }); await shot('threads-phone');
 });
 console.log('Threads passed: cursor pages, title search, participant filter, sequential bulk archive/unarchive and state tabs; dark/light/phone');
} finally { await cleanBuild(); }
