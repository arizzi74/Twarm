// Started by TestInteractiveBrowserLoopback. Use only its local TLS fixture.
'use strict';
const assert = require('node:assert/strict');
const fs = require('node:fs');
const playwright = require(process.env.PLAYWRIGHT_MODULE || 'playwright');
const engine = process.env.WEBUI_BROWSER || 'chromium';

async function run() {
  const [origin, auth, first, second] = JSON.parse(fs.readFileSync(0, 'utf8'));
  assert.match(origin, /^https:\/\/localhost:\d+$/);
  const browser = await playwright[engine].launch({headless: true});
  const mobile = engine === 'webkit';
  try {
    const context = await browser.newContext({
      ignoreHTTPSErrors: true, hasTouch: mobile,
      viewport: mobile ? {width: 412, height: 850} : {width: 1570, height: 910},
    });
    await context.addCookies([{
      name: '__Host-telegramgw-admin', value: auth, secure: true,
      httpOnly: true, sameSite: 'Strict', url: origin,
    }]);

    const open = async session => {
      const page = await context.newPage();
      page.setDefaultTimeout(45000);
      await page.goto(origin + '/tgw/webui/?session_id=' + session);
      await page.click('#show-browser');
      await page.getByRole('button', {name: 'Start interactive browser'}).click();
      await page.getByText('Agent control', {exact: true}).waitFor();
      return page;
    };
    const stop = async page => {
      await page.click('#browser-stop');
      await page.getByRole('button', {name: 'Stop browser', exact: true}).click();
      await page.locator('#browser-dock').waitFor({state: 'hidden'});
    };
    const agent = async (session, status = 200, navigate = false) => {
      const response = await context.request.get(origin + '/test/browser?session=' + session + (navigate ? '&nav' : ''));
      const text = await response.text();
      assert.equal(response.status(), status, text);
      return text;
    };

    const a = await open(first);
    await agent(first, 200, true);
    assert.match(await agent(first), /Click to verify/);
    const b = await open(second);
    assert.doesNotMatch(await agent(second), /Click to verify/);
    await a.bringToFront();
    await a.click('#browser-control');
    await a.getByText('You have control', {exact: true}).waitFor();
    assert.match(await agent(first, 409), /user has browser control/i);
    assert.doesNotMatch(await agent(second), /Click to verify/);

    // Wait for the worker page to be drawn by noVNC, then use real pointer
    // input on that canvas. No interaction with Chromium's remote DOM.
    const canvas = a.locator('#browser-display canvas').first();
    await a.waitForFunction(() => {
      const c = document.querySelector('#browser-display canvas');
      if (!c?.width) return false;
      const [r, g, b] = c.getContext('2d').getImageData(c.width * .15, c.height * .45, 1, 1).data;
      return g > r + 30 && g > b + 20;
    });
    const box = await canvas.boundingBox();
    const x = box.x + box.width * .15, y = box.y + box.height * .45;
    if (mobile) await a.touchscreen.tap(x, y);
    else await a.mouse.click(x, y);
    await a.click('#browser-control');
    await a.getByText('Agent control', {exact: true}).waitFor();
    assert.match(await agent(first), /Verified by human/);
    await stop(a);
    await agent(first, 404);
    assert.doesNotMatch(await agent(second), /Verified by human/);
    await b.bringToFront();
    await stop(b);
    await agent(second, 404);
  } finally { await browser.close(); }
}

run().then(() => console.log('Interactive browser loopback passed on', engine))
  .catch(error => { console.error(error); process.exitCode = 1; });
