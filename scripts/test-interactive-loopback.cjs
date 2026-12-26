// Started by TestInteractiveBrowserLoopback. Use only its local TLS fixture.
'use strict';
const assert = require('node:assert/strict');
const fs = require('node:fs');
const {pinch} = require('./test-browser-touch.cjs');
const playwright = require(process.env.PLAYWRIGHT_MODULE || 'playwright');
const engine = process.env.WEBUI_BROWSER || 'chromium';

async function run() {
  const [origin, auth, first, second] = JSON.parse(fs.readFileSync(0, 'utf8'));
  assert.match(origin, /^https:\/\/localhost:\d+$/);
  const browser = await playwright[engine].launch({headless: true});
  const mobile = engine === 'webkit' || process.env.TWARM_TEST_TOUCH === '1';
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
    const agent = async (session, status = 200, action = '') => {
      const response = await context.request.get(origin + '/test/browser?session=' + session + (action ? '&' + action : ''));
      const text = await response.text();
      assert.equal(response.status(), status, text);
      return text;
    };

    const a = await open(first);
    await agent(first, 200, 'nav');
    assert.match(await agent(first), /Click to verify/);
    const b = await open(second);
    assert.doesNotMatch(await agent(second), /Click to verify/);
    await a.bringToFront();
    const canvas = a.locator('#browser-display canvas').first();
    const waitForZoom = () => a.waitForFunction(() => {
      const c = document.querySelector('#browser-display canvas');
      return c && Math.abs(c.getBoundingClientRect().width - 412 * 2.5) < 3;
    });
    if (mobile) {
      await a.waitForFunction(() => document.querySelector('#browser-display canvas')?.clientWidth === 412);
      const preview = await canvas.boundingBox();
      await pinch(a, preview.x + 98, preview.y + preview.height / 2, 60, 150);
      await waitForZoom();
    }
    await a.click('#browser-control');
    await a.getByText('You have control', {exact: true}).waitFor();
    if (mobile) await waitForZoom();
    assert.match(await agent(first, 409), /user has browser control/i);
    assert.doesNotMatch(await agent(second), /Click to verify/);

    // Wait for the worker page to be drawn by noVNC, then use real pointer
    // input on that canvas. No interaction with Chromium's remote DOM.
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

    // Headless Chromium has a private clipboard. For WebKit, where Playwright
    // cannot grant clipboard access, exercise native paste in the masked field.
    if (mobile) {
      await a.evaluate(() => {
        Object.defineProperty(navigator, 'clipboard', {value: {
          async write(items) { window.copied = await (await items[0].getType('text/plain')).text(); },
          async writeText(text) { window.copied = text; },
          async readText() { throw new DOMException('Denied', 'NotAllowedError'); },
        }});
      });
    } else await context.grantPermissions(['clipboard-read','clipboard-write'], {origin});
    const copied = () => a.evaluate(mock => mock ? window.copied : navigator.clipboard.readText(), mobile);
    const feedback = async expected => {
      const notice = a.locator('#browser-feedback');
      await notice.waitFor({state:'visible', timeout:12000});
      assert.equal(await notice.textContent(), expected);
    };
    await a.click('#browser-tab');
    await a.click('#browser-ctrl');
    await a.keyboard.press('a');
    await a.click('#browser-copy');
    await feedback('Copied to this device');
    assert.equal(await copied(), 'Twarm café 🎉');
    await a.click('#browser-tab');
    if (!mobile) await a.evaluate(() => navigator.clipboard.writeText('Unchanged'));
    await a.click('#browser-copy');
    await feedback('Select text in the remote browser first.');
    assert.equal(await copied(), mobile ? 'Twarm café 🎉' : 'Unchanged');
    const password = " Tw'armée&=+漢🙌! ";
    if (!mobile) await a.evaluate(text => navigator.clipboard.writeText(text), password);
    await a.click('#browser-paste');
    if (mobile) {
      const field = a.locator('#browser-paste-text');
      await field.waitFor();
      await field.evaluate((el, text) => {
        const event = new Event('paste',{cancelable:true,bubbles:true});
        Object.defineProperty(event,'clipboardData',{value:{getData:()=>text}});
        el.dispatchEvent(event);
      },password);
      assert.equal(await field.inputValue(), '');
    }
    await feedback('Pasted');
    if (!mobile) {
      for (const modifier of ['Control','Meta']) {
        await canvas.focus();
        await a.keyboard.press(modifier+'+v');
        await a.waitForFunction(() => !document.getElementById('browser-paste').disabled, null, {timeout: 8000});
        await feedback('Pasted');
      }
    }
    await a.click('#browser-control');
    await a.getByText('Agent control', {exact: true}).waitFor();
    const expected = mobile ? /Exact password received 1\b/ : /Exact password received 3\b/;
    const before = await agent(first);
    assert.match(before, expected);
    assert.match(before, /Clipboard has text/);
    // A normal Ctrl+V after handoff must not replay the device password.
    await agent(first, 200, 'checkCleared');
    const snapshot = await agent(first);
    assert.match(snapshot, /Verified by human/);
    assert.match(snapshot, expected);
    assert.match(snapshot, /Clipboard empty/);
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
