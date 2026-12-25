// Six tabs on one hub over HTTP/1.1, where a browser opens at most six
// connections to it: a hidden tab holds none, so every tab loads, its title
// still counts new messages, and a tab shown again is live at once.
import { assert, cleanBuild, longLived, withDemo } from './lib.mjs';

try {
  await withDemo({}, async ctx => {
    const { page: first, demo, asPeer } = ctx;
    const context = first.context();
    // Headless Chromium calls every tab visible, so the script says which are
    // not. A hidden tab's 45 s between polls pass in one.
    await context.addInitScript(secret => {
      localStorage.setItem('vecnet.ui.secret', secret);
      let hidden = false;
      Object.defineProperty(document, 'hidden', { get: () => hidden });
      Object.defineProperty(document, 'visibilityState', { get: () => (hidden ? 'hidden' : 'visible') });
      window.setHidden = next => { hidden = next; document.dispatchEvent(new Event('visibilitychange')); };
      const timeout = window.setTimeout;
      window.setTimeout = (fn, ms, ...args) => timeout(fn, hidden && ms === 45000 ? 1000 : ms, ...args);
    }, demo.operator_secret);
    const until = async (cond, what) => {
      for (const end = Date.now() + 30000; !await cond();) {
        assert(Date.now() < end, what);
        await first.waitForTimeout(50);
      }
    };
    const errors = [];
    const open = async (page = null) => {
      const tab = { page: page || await context.newPage(), held: new Set(), polls: [] };
      tab.page.on('pageerror', e => errors.push(e.message));
      tab.page.on('request', req => {
        if (longLived(req.url())) tab.held.add(req);
        if (new URL(req.url()).pathname === '/v1/events') tab.polls.push(new URL(req.url()).searchParams.get('wait'));
      });
      for (const done of ['requestfinished', 'requestfailed']) tab.page.on(done, req => tab.held.delete(req));
      await tab.page.goto(demo.url + '/ui/', { waitUntil: 'load' });
      await tab.page.locator('.inbox .item').first().waitFor();
      await tab.page.locator('#conn.live').waitFor();
      await until(() => tab.held.size === 2, 'a visible tab does not hold its poll and its activity stream');
      return tab;
    };
    const hide = async tab => {
      await tab.page.evaluate(() => window.setHidden(true));
      await until(() => tab.held.size === 0, `a hidden tab still holds ${tab.held.size} connections`);
    };

    const tabs = [await open(first)];
    while (tabs.length < 6) {
      await hide(tabs.at(-1));
      tabs.push(await open());
    }
    const held = () => tabs.map(t => t.held.size).join();
    assert(held() === '0,0,0,0,0,2', `connections held per tab: ${held()}`);

    const unread = Number(await tabs[5].page.locator('#inbox-count').textContent());
    const sent = await asPeer('codex', 'POST', '/v1/messages', { idempotency_key: 'tabs-1', priority: 'wake', recipients: [demo.operator_peer], content: { text: 'For every tab.' } });
    assert(sent.status === 202, `send: ${sent.status}`);
    for (const [i, tab] of tabs.entries()) {
      await until(async () => (await tab.page.title()).startsWith(`(${unread + 1}) `), `the title of tab ${i + 1} did not count the message`);
      assert(await tab.page.locator('#conn').textContent() === 'live', `tab ${i + 1} does not read live`);
    }
    assert(held() === '0,0,0,0,0,2', `connections held per tab after a message: ${held()}`);

    // Back to the first tab: long-polling and the stream resume.
    await hide(tabs[5]);
    const before = tabs[0].polls.length;
    await tabs[0].page.evaluate(() => window.setHidden(false));
    await until(() => tabs[0].held.size === 2, 'a tab shown again did not resume its connections');
    assert(tabs[0].polls.slice(before).includes('25'), `a tab shown again polled with wait ${tabs[0].polls.slice(before)}`);
    await tabs[0].page.locator('#conn.live').waitFor();
    assert(!errors.length, `page errors: ${errors.join('\n')}`);
  });
  console.log('Tabs passed: six tabs load over HTTP/1.1, hidden ones hold no connection, their titles keep counting and read live, a tab shown again resumes both connections');
} finally { await cleanBuild(); }
