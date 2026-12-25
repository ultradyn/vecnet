import { assert, cleanBuild, withDemo } from './lib.mjs';
try {
 await withDemo({ many: true }, async ({ page, shot, demo, countRequests, asPeer, fail, allowConsole, quiet }) => {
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
  // Keyboard: Space ticks a row and stays on it.
  const focused = () => page.evaluate(() => { const a = document.activeElement; return [a.closest('[data-thread-id]')?.dataset.threadId ?? '', a.textContent || a.type || a.localName].join(' '); });
  const all = page.getByRole('checkbox', { name: 'Select all loaded threads' }), third = await rows.nth(2).getAttribute('data-thread-id');
  await rows.nth(2).getByRole('checkbox').focus(); await page.keyboard.press('Space');
  assert(await focused() === third + ' checkbox', 'ticking a row dropped focus: ' + await focused());
  assert(await rows.locator('input:checked').count() === 1 && await all.evaluate(el => el.indeterminate), 'Space did not tick the row');
  await page.keyboard.press('Space');
  // A message in another thread moves that thread to the top. The armed row
  // keeps its node, so its button stays armed and focused.
  const other = await rows.nth(9).getAttribute('data-thread-id'), armed = page.locator(`[data-thread-id="${third}"]`);
  await armed.getByRole('button').focus(); await page.keyboard.press('Enter');
  assert(await focused() === third + ' Confirm archive', 'Archive did not arm: ' + await focused());
  const button = await page.evaluateHandle(() => ({ el: document.activeElement, at: performance.now() }));
  const posted = await asPeer('operator', 'POST', '/v1/messages', { idempotency_key: 'threads-up', thread_id: other, priority: 'hold', content: { text: 'Moves this thread up.' } });
  assert(posted.ok, 'message in another thread failed: ' + posted.status);
  await page.waitForFunction(id => document.querySelector('.thread-results tbody tr').dataset.threadId === id, other);
  // It disarms by itself after 3 s, which a slow run can reach first.
  const held = await button.evaluate(({ el, at }) => ({ focused: document.activeElement === el, armed: el.classList.contains('armed') || performance.now() - at > 2900 }));
  assert(held.focused && held.armed, 'an event in another thread disarmed or blurred the row: ' + JSON.stringify(held));
  await armed.getByRole('button', { name: 'Archive', exact: true }).waitFor();
  // The focused row leaves: the next row takes the focus, on its checkbox. The
  // key is still down, and its repeats must not archive that thread too.
  const after = await page.evaluate(id => document.querySelector(`[data-thread-id="${id}"]`).nextElementSibling.dataset.threadId, third);
  await page.keyboard.press('Enter'); await page.keyboard.down('Enter');
  await armed.waitFor({ state: 'detached' });
  for (let i = 0; i < 6; i++) await page.keyboard.down('Enter');
  await page.keyboard.up('Enter');
  assert(await focused() === after + ' checkbox', 'archiving the focused row dropped focus: ' + await focused());
  // Load more takes no focus while disabled, and the archive's own event
  // starts another load.
  await quiet();
  const archives = countRequests(req => req.method() === 'POST' && new URL(req.url()).pathname.endsWith('/archive'));
  assert(archives === 1, `holding Enter archived ${archives} threads`);
  // With the mouse, focus stays off the next row: Space scrolls the page and
  // does not tick a thread that nobody chose.
  const clicked = await rows.nth(3).getAttribute('data-thread-id'), leaving = page.locator(`[data-thread-id="${clicked}"]`);
  await leaving.getByRole('button').click(); await leaving.getByRole('button', { name: 'Confirm archive' }).click();
  await leaving.waitFor({ state: 'detached' }); await quiet();
  const from = await page.evaluate(() => document.getElementById('main').scrollTop);
  await page.keyboard.press('Space');
  await page.waitForFunction(from => document.getElementById('main').scrollTop > from, from);
  assert(await rows.locator('input:checked').count() === 0, 'Space after a mouse archive ticked a thread');
  assert((await asPeer('operator', 'POST', `/v1/admin/threads/${clicked}/unarchive`)).ok, 'unarchive failed');
  await leaving.waitFor();
  // A load disables Load more, which drops focus from it.
  const more = page.getByRole('button', { name: 'Load more', exact: true });
  await more.focus();
  const again = page.waitForResponse(r => list(new URL(r.url())));
  assert((await asPeer('operator', 'POST', `/v1/admin/threads/${third}/unarchive`)).ok, 'unarchive failed'); await again;
  await armed.waitFor();
  await page.waitForFunction(() => document.activeElement.textContent === 'Load more');
  await all.check();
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
  // The last page hides Load more: focus goes on to the first row it brought.
  await quiet(); await more.focus(); await page.keyboard.press('Enter'); await more.waitFor({ state: 'hidden' });
  assert(await focused() === await rows.nth(250).getAttribute('data-thread-id') + ' checkbox', 'the last Load more dropped focus: ' + await focused());
  // A rename reaches the rows by itself, though it changes no thread.
  const person = page.locator(`.thread-results a[href="#peer/${demo.peers.codex.id}"]`).first();
  assert(await person.textContent() !== 'renamed-peer', 'the rename step needs another name to start from');
  await quiet(); await person.focus();
  const lists = () => countRequests(req => list(new URL(req.url()))), before = lists();
  assert((await asPeer('operator', 'PATCH', `/v1/admin/peers/${demo.peers.codex.id}`, { name: 'renamed-peer' })).ok, 'rename failed');
  await page.waitForFunction(() => document.activeElement.textContent === 'renamed-peer');
  assert(lists() === before, 'a rename loaded the thread list');
  const search = page.getByRole('searchbox', { name: 'Search thread titles' });
  await page.getByRole('combobox', { name: 'Thread state' }).selectOption('all');
  await page.getByRole('combobox', { name: 'Participant', exact: true }).fill(demo.peers['browse-10'].id);
  await page.getByRole('combobox', { name: 'Participant', exact: true }).press('Tab');
  await page.waitForFunction(() => document.querySelectorAll('.thread-results tbody tr').length === 5);
  assert((await page.locator(`option[value="${demo.peers['browse-10'].id}"]`).getAttribute('label')).includes('archived'), 'archived participant is not labelled');
  await page.getByRole('combobox', { name: 'Participant', exact: true }).fill('');
  await page.getByRole('combobox', { name: 'Participant', exact: true }).press('Tab');
  await page.getByRole('combobox', { name: 'Thread state' }).selectOption('open');
  // The last Load more, by mouse.
  await search.fill('Browse project 0');
  await page.waitForFunction(() => document.querySelectorAll('.thread-results tbody tr').length === 50 && !document.querySelector('.thread-browser > .btn').disabled);
  while (await more.isVisible()) { await more.click(); await quiet(); }
  assert(await page.evaluate(() => document.activeElement.getAttribute('role')) === 'status', 'the last Load more by mouse focused a row: ' + await focused());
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
