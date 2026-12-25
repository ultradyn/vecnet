// Hosts: a machine redeems an invite made on the page and reports; the page
// follows without a reload, shows what the report says as text, and lets go of
// a revoked host. No shot shows a token.
import { assert, cleanBuild, withDemo } from './lib.mjs';

try {
  await withDemo({}, async ({ page, demo, asPeer, advance, allowConsole, shot, quiet }) => {
    const post = (path, body, secret) => fetch(demo.url + path, { method: 'POST', headers: { 'Content-Type': 'application/json', ...(secret ? { Authorization: `Bearer ${secret}` } : {}) }, body: JSON.stringify(body) });
    const enrol = async (token, label) => {
      const response = await post('/v1/hosts/enrol', { token, label });
      assert(response.status === 200, `enrol ${label}: ${response.status}`);
      return response.json();
    };
    const invite = async () => (await (await asPeer('operator', 'POST', '/v1/admin/hosts/invites')).json()).token;
    // The hub takes one report per machine and second, on its own clock.
    const report = async (host, label, sessions, total = sessions.length) => {
      await advance('1s');
      const response = await post('/v1/hosts/report', { version: '0.3.0', label, now: new Date().toISOString(), total, sessions }, host.secret);
      assert(response.status === 204, `report ${label}: ${response.status}`);
    };
    const session = (key, parent, minutes, over) => ({ key, parent, client: 'claude', id: key, name: key, unnamed: false, title: '', cwd: '/work/app', model: '', state: 'idle', last_activity: new Date(Date.now() - minutes * 60000).toISOString(), ...over });

    await page.locator('.inbox .item').first().waitFor();
    await page.locator('#nav-hosts').click();
    await page.locator('#nav-hosts.on').waitFor();
    await page.getByText('No hosts yet. Add one, then run the command it gives you on that machine.').waitFor();
    assert(await page.title().then(t => t.endsWith('Hosts · vecnet')), 'the tab does not name the page');

    // The dialog shows the hub's command, and the token is nowhere else.
    const dialog = page.locator('dialog.inv');
    await page.getByRole('button', { name: 'Add host', exact: true }).click();
    await dialog.waitFor();
    const command = await dialog.locator('pre').textContent(), [token] = command.match(/vn_hostinvite_[A-Za-z0-9_-]+/);
    assert(/vecnet local enable --web --hub \S+ --token - --write$/.test(command), 'the dialog does not show the command');
    assert(await dialog.getByText('Shown once. Run it on the machine you want to list.').count() === 1, 'the dialog does not say that it is shown once');
    const kept = () => page.evaluate(token => [
      location.href.includes(token) && 'URL',
      JSON.stringify([{ ...localStorage }, { ...sessionStorage }]).includes(token) && 'storage',
      [...document.querySelectorAll('*')].some(el => [...el.attributes].some(a => a.value.includes(token))) && 'attribute',
    ].filter(Boolean).join(), token);
    assert(await kept() === '', `the token is in: ${await kept()}`);
    await page.keyboard.press('Escape');
    await dialog.waitFor({ state: 'detached' });
    assert(!(await page.content()).includes(token), 'the token outlives the dialog');
    assert(await page.evaluate(() => document.activeElement.textContent) === 'Add host', 'focus did not go back to Add host');

    const workstation = await enrol(token, 'workstation');
    const parent = session('importer', null, 1, { title: 'Fix the importer', state: 'working', model: 'opus' });
    const child = session('importer-tests', 'importer', 2, { title: 'Write its tests', state: 'waiting' });
    await report(workstation, 'workstation', [parent, child]);
    const section = page.locator('.host-sec', { has: page.getByRole('heading', { name: 'workstation' }) });
    await section.locator('tbody tr').nth(1).waitFor();
    const rows = section.locator('tbody tr');
    assert(await rows.first().getAttribute('class') === null && (await rows.first().textContent()).includes('Fix the importer'), 'the parent is not the first row');
    assert(await rows.nth(1).getAttribute('class') === 'host-d1' && (await rows.nth(1).textContent()).includes('Write its tests'), 'the child row is not host-d1');
    assert(await rows.nth(1).getByRole('img', { name: 'started by importer', exact: true }).count() === 1, 'the child does not name its parent');

    // A deep tree, a long path and title, markup, an unnamed session and a cut
    // list; then a machine without sessions and one that went silent.
    const laptop = await enrol(await invite(), 'laptop'), idle = await enrol(await invite(), 'build server');
    await report(laptop, 'laptop', [session('notes', null, 3)]);
    await advance('91s');
    await page.locator('.host-sec', { hasText: 'laptop' }).getByText(/^offline · last seen/).waitFor();
    await report(idle, 'build server', []);
    const path = '/work/app/' + 'services/importer/'.repeat(9) + 'src', all = [
      parent, child, session('lint', 'importer-tests', 4), session('lint-css', 'lint', 5), session('lint-css-fix', 'lint-css', 6),
      session('astral-golem-k3x9', 'lint-css-fix', 7, { unnamed: true, client: 'agy' }),
      session('docs', null, 30, { title: 'Describe the import format, the limits of each field and what happens to a row that does not fit, with an example for every kind of file', cwd: path }),
      session('markup', null, 90, { title: '<img src=x onerror=alert(1)>', cwd: '/srv/<b>app</b>', client: 'codex' }),
      session('old', null, 60 * 30, { state: 'not_running' }),
    ];
    await report(workstation, 'workstation', all, 240);
    await rows.nth(all.length - 1).waitFor();
    assert(await section.getByText(`Showing the ${all.length} most recently active of 240 sessions.`).count() === 1, 'a cut list is not said');
    assert((await rows.nth(5).getAttribute('class')) === 'host-d4', 'a deep row is not host-d4');
    assert(await page.locator('.host-sec :is(img,a,button,input), .host-sec [style]').count() === 0, 'a section holds more than text');
    await page.locator('.host-sec', { hasText: 'build server' }).getByText('No sessions.').waitFor();

    // A path selected on one machine survives a report from another.
    await rows.nth(6).locator('td').nth(3).selectText();
    const selected = () => page.evaluate(() => getSelection().toString());
    assert(await selected() === path, 'the path does not copy whole');
    await report(idle, 'build server', [session('nightly', null, 0)]);
    await page.locator('.host-sec', { hasText: 'build server' }).getByText('nightly').waitFor();
    assert(await selected() === path, 'a report from another machine dropped the selection');
    await page.evaluate(() => getSelection().removeAllRanges());

    // One long word in any column leaves the others in view.
    const long = 'x'.repeat(200);
    await report(idle, 'build server', [session('wide', null, 0, { client: long, model: long, state: 'working' })]);
    const wide = page.locator('.host-sec', { hasText: 'build server' });
    await wide.getByText('wide').waitFor();
    assert(await wide.locator('.host-table').evaluate(el => el.scrollWidth <= el.clientWidth), 'a long client or model pushes the other columns out of view');
    await report(idle, 'build server', [session('nightly', null, 0)]);
    await wide.getByText('nightly').waitFor();

    assert(await rows.first().locator('td').first().evaluate(td => { const r = document.createRange(); r.selectNodeContents(td); return r.getClientRects().length; }) === 1, 'the client name breaks over two lines');

    await page.evaluate(() => document.activeElement.blur());
    await page.mouse.move(0, 0);
    await quiet();
    await shot('hosts-dark');
    await page.evaluate(() => { document.documentElement.dataset.theme = 'light'; });
    await shot('hosts-light');
    await page.evaluate(() => { document.documentElement.dataset.theme = 'dark'; });
    await page.setViewportSize({ width: 390, height: 844 });
    await page.locator('.hosts').scrollIntoViewIfNeeded();
    assert(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), 'the page scrolls sideways at 390 px');
    assert(await section.locator('.host-table').evaluate(el => el.scrollWidth > el.clientWidth), 'the table does not scroll in its own box');
    await page.locator('#main').evaluate(el => el.scrollIntoView({ block: 'start' }));
    await shot('hosts-phone');

    allowConsole(/status of 404/); // the page reads the host that is gone
    const revoked = await asPeer('operator', 'DELETE', `/v1/admin/hosts/${workstation.host_id}`);
    assert(revoked.status === 204, `revoke: ${revoked.status}`);
    await section.waitFor({ state: 'detached' });
    assert(await page.locator('.host-sec').count() === 2, 'revoking one host removed another');
  });
  console.log('Hosts passed: invite, enrol, live report with parent and child, cut list, offline, revoke, selection kept, no token left, no sideways scroll at 390 px; dark/light/phone');
} finally { await cleanBuild(); }
