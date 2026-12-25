// A hub that comes back as another version: the sidebar foot names it and
// offers a reload, which the page never does by itself and which asks about
// an unsent message and unsaved settings. Also after Back, which runs the scripts the browser kept.
import { assert, cleanBuild, withDemo } from './lib.mjs';

try {
  await withDemo({}, async ctx => {
    const { page, restart, quiet, demo } = ctx;
    const foot = page.locator('#build-info'), offer = foot.getByRole('button', { name: 'Reload to use the new version' });
    let version = '1.0.0';
    await page.route('**/healthz', async route => {
      const r = await route.fetch();
      await route.fulfill({ response: r, json: { ...(await r.json()), version, commit: 'abc1234' } });
    });
    const loaded = () => page.evaluate(() => { window.sameLoad = true; });
    const same = () => page.evaluate(() => window.sameLoad === true);
    const live = async () => { await page.locator('#conn.live').waitFor(); await quiet(); };
    await page.reload();
    await loaded();
    await live();
    await foot.filter({ hasText: 'vecnet 1.0.0 · abc1234' }).waitFor();

    // An announced restart into the same version offers nothing.
    const again = async () => {
      const read = page.waitForResponse(r => new URL(r.url()).pathname === '/healthz');
      await restart(200);
      await read;
      await live();
    };
    await again();
    assert(await offer.count() === 0, 'a restart of the same version offers a reload');

    version = '1.1.0';
    await again();
    await foot.filter({ hasText: 'vecnet 1.1.0 · abc1234' }).waitFor();
    await offer.waitFor();
    assert(await same(), 'the page reloaded by itself');

    const asked = [], texts = [];
    let answer = false;
    page.on('dialog', d => { asked.push(d.type()); texts.push(d.message()); return answer ? d.accept() : d.dismiss(); });

    // A message that is not sent, also once its page was left: staying keeps it.
    await page.evaluate(() => { location.hash = '#new'; });
    await page.locator('#c-text').fill('not sent yet');
    await offer.click();
    await page.evaluate(() => { location.hash = '#threads'; });
    await page.locator('#c-text').waitFor({ state: 'detached' });
    await offer.click();
    assert(asked.join() === 'confirm,confirm' && await same(), `reload over an unsent message asked: ${asked}`);
    await page.evaluate(() => { location.hash = '#new'; });
    await page.locator('#c-text').waitFor();
    assert(await page.locator('#c-text').inputValue() === 'not sent yet', 'the unsent message is gone');
    await page.locator('#c-text').fill('');
    asked.length = 0;

    // The same for a reply.
    await page.evaluate(id => { location.hash = `#thread/${id}`; }, demo.threads.hark);
    const reply = page.getByRole('textbox', { name: 'Reply' });
    await reply.fill('nor is this');
    await offer.click();
    assert(asked.join() === 'confirm' && await same() && await reply.inputValue() === 'nor is this', `reload over an unsent reply asked: ${asked}`);
    asked.length = texts.length = 0;

    // Unsaved settings: staying keeps them, leaving asks once.
    await page.evaluate(() => { location.hash = '#settings'; });
    const toggle = page.locator('#view button[role="switch"]:not(:disabled)').first();
    await toggle.waitFor();
    await quiet();
    await toggle.click();
    await offer.click();
    assert(asked.join() === 'confirm' && await same(), `reload over unsaved settings asked: ${asked}`);
    assert(/settings/i.test(texts[0]) && /reply that you have not sent/.test(texts[0]), `the question names only: ${texts[0]}`);
    answer = true;
    await Promise.all([page.waitForEvent('load'), offer.click()]);
    assert(asked.join() === 'confirm,confirm' && !await same(), `leaving unsaved settings asked: ${asked}`);
    await live();
    await foot.filter({ hasText: 'vecnet 1.1.0' }).waitFor();
    assert(await offer.count() === 0, 'the reloaded page still offers a reload');

    // Back: the page is new, its scripts are from the browser's cache.
    await page.goto(demo.url + '/healthz');
    version = '1.2.0';
    await page.goBack({ waitUntil: 'load' });
    await live();
    await foot.filter({ hasText: 'vecnet 1.2.0' }).waitFor();
    await offer.waitFor();
    await page.reload();
    await live();
    await foot.filter({ hasText: 'vecnet 1.2.0' }).waitFor();
    assert(await offer.count() === 0, 'a reload after Back still offers one');
  });
  console.log('Version passed: an announced restart into another version is named and offers a reload, never by itself; an unsent message or reply and unsaved settings are asked about once; Back after an update offers it too');
} finally { await cleanBuild(); }
