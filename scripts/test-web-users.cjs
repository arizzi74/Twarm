// Run with TWARM_BROWSER_TEST=1 go test -count=1 -run '^TestWebUsersBrowser$' ./internal/admin
'use strict';
const assert = require('node:assert/strict');
const fs = require('node:fs');
const { chromium } = require(process.env.PLAYWRIGHT_MODULE || 'playwright');
const { origin, bootstrap, sessions } = JSON.parse(fs.readFileSync(0, 'utf8'));
const consoleURL = origin + '/tgw/webui/admin/';
const appURL = origin + '/tgw/webui/';

(async () => {
  const browser = await chromium.launch({ headless: true });
  const errors = [];
  async function device(mobile = false) {
    const context = await browser.newContext({
      ignoreHTTPSErrors: true, isMobile: mobile, hasTouch: mobile,
      viewport: mobile ? { width: 390, height: 844 } : { width: 1280, height: 900 }
    });
    const page = await context.newPage();
    page.setDefaultTimeout(12000);
    page.on('pageerror', e => errors.push(e.message));
    page.on('request', request => {
      if (request.url().includes('#invite=') || !request.url().startsWith(origin + '/')) errors.push('Unexpected request URL');
    });
    const cdp = await context.newCDPSession(page);
    await cdp.send('WebAuthn.enable');
    await cdp.send('WebAuthn.addVirtualAuthenticator', { options: {
      protocol: 'ctap2', transport: 'internal', hasResidentKey: true,
      hasUserVerification: true, isUserVerified: true, automaticPresenceSimulation: true
    }});
    return page;
  }
  async function join(page, link) {
    assert.ok(link.startsWith(consoleURL + '#invite='));
    await page.goto(link);
    await page.click('#invitation-accept');
    await page.waitForSelector('#auth:visible');
    assert.equal(page.url(), consoleURL);
    assert.ok(await page.isHidden('#auth details'));
    await page.click('#login');
  }
  async function fit(page) {
    assert.ok(await page.evaluate(() => {
      const dialog = document.getElementById('user-dialog');
      return dialog.scrollWidth <= dialog.clientWidth + 1 && dialog.getBoundingClientRect().right <= innerWidth + 1;
    }), 'User editor must fit on screen');
  }
  async function checkTheme(page, choice, scheme = choice) {
    await page.waitForFunction(({ choice, scheme }) => {
      const field = document.getElementById('theme-setting');
      return field && !field.disabled && field.value === choice && document.documentElement.dataset.theme === choice &&
        getComputedStyle(document.documentElement).colorScheme === scheme;
    }, { choice, scheme });
  }
  async function selectTheme(page, current, next) {
    if (await page.getAttribute('#show-sessions', 'aria-expanded') === 'true') await page.click('#close-sessions');
    await page.click('#show-commands');
    await page.fill('#command-search', 'theme');
    await page.getByRole('option', { name: /\/theme/ }).click();
    assert.equal(await page.textContent('#command-content [aria-current] .command-choice-label'), current);
    await page.getByRole('button', { name: next, exact: true }).click();
    await page.waitForSelector('#command-panel', { state: 'hidden' });
  }
  try {
    const owner = await device();
    await owner.goto(consoleURL);
    await owner.click('#auth details summary');
    await owner.fill('#bootstrap-token', bootstrap);
    await owner.click('#enroll');
    await owner.waitForFunction(() => document.getElementById('bootstrap-token').value === '');
    await owner.click('#login');
    await owner.click('#worker-section > summary');
    const workerBrowser = owner.getByRole('button', { name: 'Interactive Browser', exact: true });
    await workerBrowser.click();
    assert.equal(await owner.inputValue('#worker-browser-limit'), '2');
    await owner.selectOption('#worker-browser-limit', '1');
    const savedLimit = owner.waitForResponse(response => response.url().endsWith('/browser-limit'));
    await owner.click('#worker-browser-save');
    assert.equal((await savedLimit).status(), 204);
    await owner.waitForSelector('#worker-browser-dialog', { state: 'hidden' });
    await owner.waitForFunction(() => !document.getElementById('refresh').disabled);
    await workerBrowser.click();
    assert.equal(await owner.inputValue('#worker-browser-limit'), '1');
    await owner.click('#worker-browser-close');
    await owner.click('#users-section > summary');
    await owner.waitForSelector('#user-list .web-user');
    assert.match(await owner.innerText('#user-list'), /Default/);
    assert.equal(await owner.locator('#user-list button').count(), 0);

    await owner.click('#user-add');
    await fit(owner);
    assert.equal(await owner.inputValue('#user-role'), 'regular');
    assert.equal(await owner.inputValue('#user-scope'), 'selected');
    assert.equal(await owner.locator('#user-dialog input:checked').count(), 0);
    await owner.fill('#user-name', 'Alex');
    assert.equal(await owner.locator('.user-session-id').count(), 2);
    await owner.fill('#user-search', sessions[0]);
    assert.equal(await owner.locator('#user-sessions label:visible').count(), 1);
    await owner.check('#user-sessions input[value="' + sessions[0] + '"]');
    await owner.fill('#user-search', 'no match');
    assert.ok(await owner.isVisible('#user-no-matches'));
    assert.equal(await owner.innerText('#user-count'), '1 selected');
    await owner.fill('#user-search', 'Worker');
    assert.equal(await owner.locator('#user-sessions label:visible').count(), 2);
    await owner.click('#user-save');
    await owner.waitForSelector('#user-link');
    const firstLink = await owner.inputValue('#user-url');
    await owner.click('#user-done');
    assert.equal(await owner.inputValue('#user-url'), '');
    owner.once('dialog', dialog => dialog.accept());
    await owner.getByRole('button', { name: 'New invitation' }).click();
    await owner.waitForSelector('#user-link');
    const invite = await owner.inputValue('#user-url');
    assert.ok(firstLink !== invite);
    await owner.click('#user-done');

    const expired = await device();
    await expired.goto(firstLink);
    await expired.click('#invitation-accept');
    await expired.waitForFunction(() => document.getElementById('invitation-message').textContent.includes('invalid'));
    await expired.context().close();

    const member = await device(true);
    let voiceReads = 0;
    await member.route('**/live-voice/settings', route => {
      voiceReads++;
      return route.fulfill({ json: { enabled: true } });
    });
    await join(member, invite);
    await member.waitForURL(appURL);
    await member.waitForSelector('.session-button[data-session-id="' + sessions[0] + '"]', { state: 'attached' });
    assert.equal(await member.locator('.session-button').count(), 1);
    assert.equal(await member.locator('.session-edit,.session-create').count(), 0);
    assert.equal(voiceReads, 0);
    assert.match(await member.textContent('#signed-in-user'), /Alex.*Regular user/);
    for (const selector of ['.telegram-bot-binding', '.settings-console', '#start-live-voice']) {
      assert.ok(await member.locator(selector).evaluate(node => node.hidden), selector);
    }

    // The device is light. The user's explicit dark override must survive a
    // full reload and the sign-in after the administrator edits permissions.
    await member.emulateMedia({ colorScheme: 'light' });
    await checkTheme(member, 'system', 'light');
    await selectTheme(member, 'System', 'Dark');
    await checkTheme(member, 'dark');
    await member.reload();
    await checkTheme(member, 'dark');

    const desktop = await owner.context().newPage();
    desktop.on('pageerror', e => errors.push(e.message));
    await desktop.emulateMedia({ colorScheme: 'dark' });
    await desktop.goto(appURL);
    await checkTheme(desktop, 'system', 'dark');
    await desktop.click('#open-settings');
    await desktop.route('**/webui/theme', route => route.fulfill({ status: 503 }), { times: 1 });
    await desktop.selectOption('#theme-setting', 'light');
    await desktop.waitForSelector('#theme-status[data-error]');
    await checkTheme(desktop, 'system', 'dark');
    await desktop.selectOption('#theme-setting', 'light');
    await checkTheme(desktop, 'light');
    await desktop.reload();
    await checkTheme(desktop, 'light');
    const otherTab = await owner.context().newPage();
    otherTab.on('pageerror', e => errors.push(e.message));
    await otherTab.emulateMedia({ colorScheme: 'dark' });
    await otherTab.goto(appURL);
    await checkTheme(otherTab, 'light');
    await selectTheme(desktop, 'Light', 'System');
    await checkTheme(desktop, 'system', 'dark');
    await otherTab.bringToFront();
    await otherTab.evaluate(() => window.dispatchEvent(new Event('pageshow')));
    await checkTheme(otherTab, 'system', 'dark');
    await otherTab.close();
    await desktop.emulateMedia({ colorScheme: 'light' });
    await checkTheme(desktop, 'system', 'light');
    await desktop.close();
    await checkTheme(member, 'dark');

    await owner.setViewportSize({ width: 375, height: 812 });
    await owner.click('#refresh');
    await owner.waitForFunction(() => document.getElementById('user-list').innerText.includes('Alex') &&
      !document.getElementById('user-list').innerText.includes('Invited'));
    await owner.click('[aria-label="Edit Alex"]');
    await fit(owner);
    assert.equal(await owner.innerText('#user-count'), '1 selected');
    await owner.selectOption('#user-scope', 'all');
    for (const id of ['user-create', 'user-voice', 'user-telegram']) await owner.check('#' + id);
    await owner.check('#user-browser-control');
    assert.ok(await owner.isChecked('#user-browser-view'));
    await owner.uncheck('#user-browser-view');
    assert.ok(!await owner.isChecked('#user-browser-control'));
    await owner.check('#user-browser-control');
    await owner.click('#user-save');
    await owner.waitForSelector('#user-dialog', { state: 'hidden' });
    await member.waitForSelector('#auth-login');
    assert.equal(await member.locator('.session-button').count(), 0);
    assert.equal(await member.getAttribute('html', 'data-theme'), 'system');
    await member.click('#auth-login');
    await member.waitForSelector('.session-create', { state: 'attached' });
    await checkTheme(member, 'dark');
    assert.equal(await member.locator('.session-button').count(), 2);
    assert.equal(await member.locator('.session-edit').count(), 0);
    assert.ok(!await member.locator('.telegram-bot-binding').evaluate(node => node.hidden));
    assert.ok(await member.locator('.settings-console').evaluate(node => node.hidden));
    await member.waitForFunction(() => !document.getElementById('start-live-voice').hidden);
    assert.ok(voiceReads > 0);
    if (await member.getAttribute('#show-sessions', 'aria-expanded') === 'false') await member.click('#show-sessions');
    await member.click('.session-create');
    await member.waitForSelector('#new-session-dialog');
    assert.ok(await member.isHidden('#new-session-mode-restore'));
    await member.click('#new-session-close');

    await owner.click('#user-add');
    await owner.fill('#user-name', 'Sam');
    await owner.selectOption('#user-role', 'admin');
    assert.ok(await owner.isHidden('#user-regular'));
    await owner.click('#user-save');
    await owner.waitForSelector('#user-link');
    const adminInvite = await owner.inputValue('#user-url');
    await owner.click('#user-done');
    const second = await device();
    await join(second, adminInvite);
    await second.click('#users-section > summary');
    await second.waitForSelector('[aria-label="Edit Alex"]');
    assert.equal(await second.locator('.web-user').count(), 3);
    assert.equal(await second.locator('#user-list button').count(), 1);
    await second.click('[aria-label="Edit Alex"]');
    assert.ok(await second.isChecked('#user-browser-view'));
    assert.ok(await second.isChecked('#user-browser-control'));
    await second.uncheck('#user-browser-control');
    assert.ok(await second.isChecked('#user-browser-view'));
    await second.check('#user-disabled');
    await second.click('#user-save');
    await member.waitForSelector('#auth-login');
    await second.waitForSelector('#user-dialog', { state: 'hidden' });
    const denied = member.waitForResponse(response => response.url().endsWith('/admin/login/finish'));
    await member.click('#auth-login');
    assert.equal((await denied).status(), 403, 'Disabled account must not sign back in');
    await owner.click('#refresh');
    await owner.waitForFunction(() => document.getElementById('user-list').innerText.includes('Disabled'));
    await owner.click('[aria-label="Edit Alex"]');
    assert.ok(await owner.isChecked('#user-browser-view'));
    assert.ok(!await owner.isChecked('#user-browser-control'));
    await owner.uncheck('#user-disabled');
    await owner.selectOption('#user-scope', 'selected');
    await owner.uncheck('#user-create');
    await owner.click('#user-save');
    await owner.waitForSelector('#user-dialog', { state: 'hidden' });
    await member.click('#auth-login');
    await member.waitForSelector('#empty');
    assert.match(await member.innerText('#empty'), /No sessions shared/);
    assert.equal(await member.locator('.session-button,.session-create').count(), 0);
    assert.equal(await owner.locator('#console').isVisible(), true);
    assert.deepEqual(errors, []);
  } finally { await browser.close(); }
})().catch(err => { console.error(err); process.exitCode = 1; });
