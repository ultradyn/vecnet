// Task 11: the delivery matrix dialog in a real browser. Every wait is on page
// state, never on elapsed time: the build slice is shared.
import { assert, cleanBuild, readThrough, withDemo } from './lib.mjs';

const OPENER = 'mx-opener';
const TERMINAL = ['processed', 'failed', 'dead_letter', 'expired'];
const deliveries = url => url.pathname.endsWith('/deliveries');
const ok = name => console.log('ok - ' + name);

// Task 10's side panel owns the real "Delivery matrix" button, which calls
// ctx.nav('#matrix/<id>'). Until it is on the page, a stand-in that does the
// same is added beside the view (outside the parts that re-render).
async function opener(page, threadId) {
  const real = page.locator('#aside').getByRole('button', { name: /Delivery matrix/ });
  if (await real.count()) return real.first();
  await page.evaluate(({ id, name }) => {
    document.getElementById(name)?.remove();
    const b = document.createElement('button');
    b.id = name;
    b.type = 'button';
    b.className = 'btn';
    b.textContent = 'Delivery matrix';
    b.addEventListener('click', () => { location.hash = '#matrix/' + id; });
    document.getElementById('main').append(b);
  }, { id: threadId, name: OPENER });
  return page.locator('#' + OPENER);
}

const focused = locator => locator.evaluate(el => el === document.activeElement);

// The scale seed (63 peers, 500 messages) shares a two-core slice with other
// agents and can overrun lib.mjs's fixed startup window. That one failure is
// retried; anything else, or a second timeout, fails the run.
async function withScaleDemo(fn) {
  for (let attempt = 1; ; attempt++) {
    try { return await withDemo({ scale: true }, fn); } catch (e) {
      if (attempt >= 2 || !/demo startup timed out/.test(e && e.message)) throw e;
      console.log('# scale demo startup timed out; retrying once');
    }
  }
}

try {
  await withDemo({}, async ctx => {
    const { page, shot, demo, asPeer, hold, fail, allowConsole } = ctx;
    allowConsole(/status of 503/);
    // See shell.mjs: hold() unroutes on release, and an empty route list makes
    // Playwright drop interception under a parked handler.
    await page.route('**/__keep-interception__', route => route.continue());

    const hark = demo.threads.hark;
    // Reading the thread through (one read receipt per unread message) settles
    // the receipt states the matrix is checked against below.
    await page.evaluate(id => { location.hash = '#thread/' + id; }, hark);
    await page.locator('.msg').first().waitFor();
    const unreadIn = async () => (await (await asPeer('operator', 'GET', '/v1/admin/inbox?unread=1&limit=200')).json()).deliveries.filter(d => d.thread_id === hark).length;
    await readThrough(page, unreadIn);
    await page.locator('#conn.live').waitFor();
    const open = await opener(page, hark);
    assert(await page.locator('dialog.mx').count() === 0, 'the matrix is on the page before anyone opened it');

    // Progress: the load is held, so the dialog shows its skeleton.
    const release = await hold(deliveries);
    await open.click();
    await page.locator('dialog.mx[open] .mx-sk').waitFor();
    assert(await page.evaluate(() => location.hash) === '#matrix/' + hark, 'opening did not route to #matrix');
    assert(await page.locator('dialog.mx .mx-grid').count() === 0, 'grid drawn before its load');
    await shot('11-matrix-progress');
    await release();

    // Initial: the matrix the hub reports, cell for cell.
    await page.locator('dialog.mx .mx-grid').waitFor();
    const before = await (await asPeer('operator', 'GET', `/v1/admin/threads/${hark}/deliveries`)).json();
    assert(await page.locator('dialog.mx .mx-h').count() === before.recipients.length, 'one column per recipient');
    assert(await page.locator('dialog.mx .mx-m').count() === before.rows.length, 'one row per message');
    assert(await page.locator('dialog.mx .mx-grid').evaluate(el => el.style.getPropertyValue('--cols')) === String(before.recipients.length), '--cols is not the recipient count');
    const cells = before.rows.flatMap(r => r.cells);
    // Reading the thread posts receipts, so the hub can be a step ahead of the
    // first grid; the open matrix reloads on the thread tag and must catch up.
    // A receipt can also advance between the grid's load and this snapshot
    // (queued → read); then the grid is already right and the snapshot is
    // stale. So each cell must match the hub's display as of the latest read:
    // short waits, re-reading the hub between them, within the usual 60 s.
    const hubNow = async id => (await (await asPeer('operator', 'GET', `/v1/admin/threads/${hark}/deliveries`)).json()).rows.flatMap(r => r.cells).find(x => x.delivery_id === id);
    const matched = [];
    for (const c of cells) {
      try {
        let want = c.display;
        for (let i = 0; ; i++) {
          try {
            await page.locator(`dialog.mx .mx-b[data-dly="${c.delivery_id}"][data-state="${want}"]`).waitFor({ timeout: 5000 });
            matched.push(want);
            break;
          } catch (e) {
            const now = await hubNow(c.delivery_id);
            if (i >= 11 || !now) throw e;
            want = now.display;
          }
        }
      } catch (e) {
        // Say what each side holds now, so a mismatch names its cause.
        const shown = await page.evaluate(id => document.querySelector(`dialog.mx .mx-b[data-dly="${id}"]`)?.dataset.state ?? 'absent', c.delivery_id);
        const now = (await (await asPeer('operator', 'GET', `/v1/admin/threads/${hark}/deliveries`)).json()).rows.flatMap(r => r.cells).find(x => x.delivery_id === c.delivery_id);
        throw new Error(`cell ${c.delivery_id} shows ${shown}, hub said ${c.display} and now says ${now && now.display}: ${e.message.split('\n')[0]}`);
      }
    }
    // The attribute is not the colour: each state's cell paints its st-* token.
    const paints = await page.evaluate(states => states.map(state => {
      const cell = document.querySelector(`dialog.mx button.mx-b[data-state="${state}"]`);
      const probe = document.createElement('i');
      probe.className = 'st-' + state;
      probe.style.background = 'var(--c)';
      document.body.append(probe);
      const want = getComputedStyle(probe).backgroundColor;
      probe.remove();
      return { state, got: getComputedStyle(cell).backgroundColor, want };
    }), [...new Set(matched)]);
    for (const p of paints) assert(p.got === p.want && p.want !== 'rgba(0, 0, 0, 0)', `${p.state} cell paints ${p.got}, token is ${p.want}`);
    const selfCells = before.rows.reduce((n, r) => n + (before.recipients.includes(r.sender) ? 1 : 0), 0);
    assert(selfCells > 0 && await page.locator('dialog.mx .mx-b.st-self').count() === selfCells, 'sender cells are not hatched');
    for (const label of ['queued', 'pushed', 'accepted', 'read', 'processed', 'dead letter', 'sender']) {
      await page.locator('dialog.mx .mx-legend span', { hasText: label }).first().waitFor();
    }
    // A cell click names the delivery, its attempt, last status and update time.
    const pick = cells.find(c => c.state !== 'queued') || cells[0];
    await page.locator(`dialog.mx .mx-b[data-dly="${pick.delivery_id}"]`).click();
    const shown = await page.locator('dialog.mx .mx-detail').textContent();
    for (const want of [pick.delivery_id, 'attempt', 'last status', 'updated']) assert(shown.includes(want), `detail lacks ${want}: ${shown}`);
    await shot('11-matrix-initial');

    await page.keyboard.press('Escape');
    await page.locator('dialog.mx').waitFor({ state: 'detached' });
    await page.waitForFunction(id => location.hash === '#thread/' + id, hark);
    assert(await focused(open), 'focus did not return to the opener');
    assert(await page.locator('.composer textarea').count() === 1, 'closing the matrix left the thread');
    ok('Esc closes and focus returns to the button');

    // A receipt from a peer reaches the open matrix through the event pump.
    const target = before.rows.filter(r => r.sender === demo.operator_peer).flatMap(r => r.cells)
      .find(c => c.recipient === demo.peers.codex.id && !TERMINAL.includes(c.state));
    assert(target, 'no open delivery from the operator to codex in hark');
    await open.click();
    const cell = page.locator(`dialog.mx .mx-b[data-dly="${target.delivery_id}"]`);
    await cell.waitFor();
    assert(await cell.getAttribute('data-state') !== 'processed', 'target cell already processed');
    await cell.click();
    await page.evaluate(() => { document.querySelector('dialog.mx').dataset.probe = 'kept'; });
    const sent = await asPeer('codex', 'POST', '/v1/receipts', { delivery_id: target.delivery_id, state: 'processed' });
    assert(sent.status === 204, `receipt failed: ${sent.status}`);
    await page.locator(`dialog.mx .mx-b[data-dly="${target.delivery_id}"][data-state="processed"]`).waitFor();
    assert(await page.locator('dialog.mx').getAttribute('data-probe') === 'kept', 'the dialog was rebuilt instead of refreshed');
    await page.locator('dialog.mx .mx-detail dd', { hasText: 'processed' }).waitFor();
    assert((await page.locator('dialog.mx .mx-detail').textContent()).includes(target.delivery_id), 'selection lost on refresh');
    assert(await focused(cell), 'the redrawn cell lost keyboard focus');
    await shot('11-matrix-success');
    ok('a receipt from asPeer recolours its cell while open');
    await page.getByRole('button', { name: 'Close' }).click();
    await page.locator('dialog.mx').waitFor({ state: 'detached' });
    assert(await focused(open), 'focus did not return after ×');

    // Error: the load fails, Retry recovers once the hub answers.
    await fail(deliveries, 503, 'unavailable', 'Hub restarting');
    await open.click();
    await page.locator('dialog.mx .empty.error', { hasText: 'Hub restarting' }).waitFor();
    await page.locator('dialog.mx').getByRole('button', { name: 'Retry' }).waitFor();
    await shot('11-matrix-error');
    await page.unroute(deliveries);
    await page.locator('dialog.mx').getByRole('button', { name: 'Retry' }).click();
    await page.locator('dialog.mx .mx-grid').waitFor();
    await page.keyboard.press('Escape');
    await page.locator('dialog.mx').waitFor({ state: 'detached' });

    // Bodies are untrusted: a hostile excerpt is inert text in the grid.
    await page.evaluate(id => { location.hash = '#matrix/' + id; }, demo.threads.hostile);
    await page.locator('dialog.mx .mx-ex', { hasText: '<img src=x onerror=alert(1)>' }).first().waitFor();
    assert(await page.locator('img').count() === 0, 'an excerpt became an element');
    await page.keyboard.press('Escape');
    await page.locator('dialog.mx').waitFor({ state: 'detached' });

    // Review Focus 4: a 401 on another request signs the shell out. The matrix
    // must go with it, not stay modal over an inert sign-in card.
    allowConsole(/status of 401/);
    await page.evaluate(id => { location.hash = '#matrix/' + id; }, hark);
    await page.locator('dialog.mx[open] .mx-grid').waitFor();
    await fail('**/v1/events*', 401, 'unauthenticated', 'Secret rotated');
    const wake = await asPeer('codex', 'POST', '/v1/messages', { idempotency_key: 'mx-401', thread_id: hark, priority: 'wake', content: { text: 'after rotation' } });
    assert(wake.ok, `wake send failed: ${wake.status}`);
    await page.locator('#login').waitFor({ state: 'visible' });
    await page.locator('dialog.mx').waitFor({ state: 'detached' });
    const login = await page.evaluate(() => {
      const s = document.getElementById('secret'), r = s.getBoundingClientRect();
      return {
        modal: !!document.querySelector('dialog[open]'),
        focused: document.activeElement === s,
        hit: document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2) === s,
      };
    });
    assert(!login.modal && login.hit && login.focused, `sign-in card is not usable after a 401: ${JSON.stringify(login)}`);
    await page.locator('#secret').fill('vn_operator_typed');
    ok('a 401 elsewhere closes the matrix and leaves sign-in usable');
  });

  await withScaleDemo(async ctx => {
    const { page, demo, asPeer } = ctx;
    const wide = demo.threads.participants;
    // One peer writes back, so the operator is a recipient too: 64 columns.
    const posted = await asPeer('scale-00', 'POST', '/v1/messages', { idempotency_key: 'mx-wide', thread_id: wide, priority: 'hold', content: { text: 'Back to the operator.' } });
    assert(posted.ok, `scale send failed: ${posted.status}`);
    await page.locator('#conn.live').waitFor();
    await page.evaluate(id => { location.hash = '#matrix/' + id; }, wide);
    await page.locator('dialog.mx .mx-grid').waitFor();
    assert(await page.locator('dialog.mx .mx-h').count() === 64, 'not 64 recipient columns');
    assert(await page.locator('dialog.mx .mx-grid').evaluate(el => el.style.getPropertyValue('--cols')) === '64', '--cols is not 64');
    const wideMatrix = await (await asPeer('operator', 'GET', `/v1/admin/threads/${wide}/deliveries`)).json();
    assert(wideMatrix.recipients.includes(demo.peers['scale-00'].id), 'the writing peer is not a recipient');
    const wideSelf = wideMatrix.rows.filter(r => wideMatrix.recipients.includes(r.sender)).length;
    assert(wideSelf >= 2 && await page.locator('dialog.mx .mx-b.st-self').count() === wideSelf, 'sender cells are not hatched');
    const fit = () => page.evaluate(() => {
      const s = document.querySelector('dialog.mx .mx-scroll'), d = document.querySelector('dialog.mx').getBoundingClientRect();
      const de = document.documentElement;
      return { sw: s.scrollWidth, cw: s.clientWidth, pw: de.scrollWidth, ph: de.scrollHeight, iw: de.clientWidth, ih: de.clientHeight, d: [d.left, d.top, d.right, d.bottom] };
    });
    const m = await fit();
    assert(m.sw > m.cw, `64 columns do not scroll inside the dialog (${m.sw} <= ${m.cw})`);
    assert(m.pw <= m.iw && m.ph <= m.ih, `page overflows: ${m.pw}x${m.ph} in ${m.iw}x${m.ih}`);
    assert(m.d[0] >= 0 && m.d[1] >= 0 && m.d[2] <= 1440 && m.d[3] <= 900, `dialog leaves the viewport: ${m.d}`);
    // Sticky first column: scrolled right, the message column stays put.
    // Queried and measured in one page-side step: a reload redraws the grid,
    // and a handle resolved just before it measures a detached node as 0.
    const left = () => page.evaluate(() => document.querySelector('dialog.mx .mx-m').getBoundingClientRect().left);
    const x0 = await left();
    await page.locator('dialog.mx .mx-scroll').evaluate(el => { el.scrollLeft = el.scrollWidth; });
    await page.waitForFunction(() => document.querySelector('dialog.mx .mx-scroll').scrollLeft > 0);
    const x1 = await left();
    assert(Math.abs(x1 - x0) < 1, `first column scrolled away: ${x0} → ${x1}`);
    assert(await page.locator('dialog.mx .mx-h').last().isVisible(), 'last column unreachable');
    ok('64 recipients scroll inside the dialog with no page overflow');

    // Load more pages with next_after; moving to another matrix replaces this one.
    await page.evaluate(id => { location.hash = '#matrix/' + id; }, demo.threads.long);
    await page.waitForFunction(() => document.querySelectorAll('dialog.mx .mx-m').length === 200);
    assert(await page.locator('dialog.mx').count() === 1, 'two matrices open at once');
    const more = page.locator('dialog.mx').getByRole('button', { name: 'Load more' });
    await more.click();
    await page.waitForFunction(() => document.querySelectorAll('dialog.mx .mx-m').length === 400);
    await more.click();
    await page.waitForFunction(() => document.querySelectorAll('dialog.mx .mx-m').length === 500);
    await more.waitFor({ state: 'hidden' });
    // Sticky header: scrolled down, the recipient row stays at the top.
    const top = () => page.evaluate(() => document.querySelector('dialog.mx .mx-h').getBoundingClientRect().top);
    const y0 = await top();
    await page.locator('dialog.mx .mx-scroll').evaluate(el => { el.scrollTop = el.scrollHeight; });
    await page.waitForFunction(() => document.querySelector('dialog.mx .mx-scroll').scrollTop > 0);
    const y1 = await top();
    assert(Math.abs(y1 - y0) < 1, `header row scrolled away: ${y0} → ${y1}`);
    ok('Load more pages with next_after; header and first column are sticky');
  });
} finally {
  await cleanBuild();
}
