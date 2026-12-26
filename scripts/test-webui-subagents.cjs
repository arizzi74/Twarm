#!/usr/bin/env node
// Exercise the real Web UI offline. Set WEBUI_BROWSER=webkit for iOS layout checks.
'use strict';
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const playwright = require(process.env.PLAYWRIGHT_MODULE || 'playwright');
const assets = process.env.WEBUI_ASSETS || path.resolve(__dirname, '../internal/admin/static');
const sessions = ['codex', 'claude'].map((provider, i) => ({
  session_id: provider, worker_id: provider, runtime_id: provider, codex_thread_id: 'thread-' + provider,
  worker_name: i ? 'marauder' : 'iaiabox', runtime_name: i ? 'Primary Claude Code' : 'Primary Codex',
  name: i ? 'Review' : 'Twarm', cwd: '/projects/' + provider, state: 'running',
}));
const providers = sessions.map(s => ({ runtime_id: s.runtime_id, worker_id: s.worker_id, agent_kind: s.worker_id, name: s.runtime_name, state: 'running' }));

async function fixture(page) {
  await page.route('**/*', route => {
    const url = new URL(route.request().url()), pathname = url.pathname;
    if (url.origin !== 'https://webui.test') return route.abort();
    if (pathname.endsWith('/admin/session')) return route.fulfill({ json: { authenticated: true, owner_id: 'fixture', session_id: 'login', expires_at: new Date(Date.now() + 28800000).toISOString(), server_time: new Date().toISOString() } });
    if (pathname.endsWith('/webui/sessions')) return route.fulfill({ json: { sessions, workers: [], runtimes: providers } });
    if (pathname.endsWith('/telegram-bots')) return route.fulfill({ json: { bots: [], revision: '1' } });
    if (pathname.startsWith('/tgw/api/')) return route.fulfill({ json: {} });
    const file = pathname.includes('/static/') ? path.basename(pathname) : 'webui.html';
    return route.fulfill({ path: path.join(assets, file) });
  });
  await page.addInitScript(sessions => {
    window.calls = [];
    window.WebSocket = class {
      static OPEN = 1;
      constructor(url) {
        this.session = new URL(url).searchParams.get('session_id');
        this.readyState = 1;
        if (this.session) window.viewer = this;
        setTimeout(() => {
          this.onopen?.({});
          this.emit(this.session ? { type: 'ready' } : { type: 'activity_snapshot', version: 3, sequence: 0, revision: 1, sessions, telegram_bots: [], telegram_bots_revision: '1' });
        }, 1);
      }
      emit(value) { this.onmessage?.({ data: JSON.stringify(value) }); }
      close() { this.readyState = 3; this.onclose?.({ code: 1000 }); }
      send(raw) {
        const { method, id, params } = JSON.parse(raw);
        if (!method) return;
        window.calls.push(method);
        let result = {};
        const turnId = 'turn-' + this.session;
        if (method === 'thread/resume') result = { thread: { id: params.threadId }, subagentSnapshot: window.resumeSnapshot };
        if (method === 'thread/turns/list') result = { data: [{ id: turnId, status: 'inProgress', items: [] }] };
        if (method === 'thread/items/list') {
          const items = Array.from({ length: 20 }, (_, i) => ({ id: 'tool-' + i, type: 'commandExecution', status: 'completed', exitCode: 0, command: 'go test ./internal/worker -run TestSubagents' }));
          items[16] = { id: 'prompt', type: 'userMessage', text: 'Review the session history changes and check the mobile layout.' };
          items[18] = { id: 'update', type: 'agentMessage', phase: 'commentary', text: 'I’ll trace how the history page loads and check that the latest messages stay in view.' };
          items[19].command = 'node scripts/test-webui-subagents.cjs';
          if (this.session === 'codex' && window.savedActivity) items.push(...window.savedActivity);
          result = { data: items.reverse().map(item => ({ item, turnId, turnStatus: 'inProgress' })) };
        }
        if (method === 'gateway/questions') result = { questions: [] };
        if (method === 'model/list') result = { data: [] };
        setTimeout(() => this.emit({ id, result }), 1);
      }
    };
  }, sessions);
}

async function check(browser) {
  const page = await browser.newPage({ viewport: { width: 1280, height: 820 }, colorScheme: 'dark' });
  page.setDefaultTimeout(6000);
  const errors = [];
  page.on('pageerror', e => errors.push(e.message));
  await fixture(page);
  await page.goto('https://webui.test/tgw/webui/');
  const select = async id => {
    await page.locator('[data-session-id="' + id + '"]').first().click();
    await page.waitForSelector('#connection[data-state=connected]');
  };
  const emit = (method, params) => page.evaluate(frame => window.viewer.emit(frame), { method, params });
  const item = (body, provider = 'codex', method = 'item/completed', timing = {}) => emit(method, {
    threadId: 'thread-' + provider, turnId: 'turn-' + provider, item: body, ...timing,
  });
  const event = (id, name, kind, when, method) => item({ id, type: 'subAgentActivity', agentThreadId: 'id-' + name, agentPath: '/root/' + name, kind, output: 'PRIVATE' }, 'codex', method, { completedAtMs: when });
  const shot = async name => {
    if (process.env.WEBUI_SCREENSHOTS) await page.screenshot({path: path.join(process.env.WEBUI_SCREENSHOTS, name + '.png')});
  };
  await select('codex');
  const dock = page.locator('#subagent-dock'), title = dock.locator('summary'), list = dock.locator('ul');
  const history = page.locator('.subagent-history');
  assert.equal(await dock.isVisible(), false);
  const now = Date.now();
  await event('first', 'history', 'started', now - 24000, 'item/started');
  await event('first', 'history', 'started', now - 24000);
  await title.waitFor();
  assert.equal(await list.isVisible(), false);
  assert.match(await title.textContent(), /Started history.*1 running/);
  assert.equal(await title.evaluate(el => el.offsetHeight), 44);
  await title.focus();
  await page.keyboard.press('Enter');
  await list.waitFor();
  await event('second', 'mobile_ui', 'started', now - 22000);
  await event('third', 'reviewer', 'started', now - 17000);
  await event('update-2', 'mobile_ui', 'interacted', now - 10000);
  await event('done', 'history', 'completed', now - 5000);
  await dock.getByText('2 running').waitFor();
  assert.equal(await list.locator('li').count(), 3);
  assert.equal(await list.locator('.subagent-duration').first().textContent(), '19s');
  assert.equal(await history.count(), 0);
  assert.equal(await title.evaluate(el => document.activeElement === el), true);
  assert.equal(await page.locator('[data-item-id=first]').count(), 0);
  assert.equal(await dock.locator('img,script').count(), 0);
  assert.doesNotMatch(await dock.textContent(), /PRIVATE/);
  await shot('subagents-desktop');
  const geometry = () => page.evaluate(() => {
    const dock = document.getElementById('subagent-dock'), transcript = document.getElementById('transcript');
    return [Math.round(dock.getBoundingClientRect().top - document.getElementById('connection').getBoundingClientRect().bottom),
      Math.round(transcript.getBoundingClientRect().top - dock.getBoundingClientRect().bottom),
      dock.scrollWidth - dock.clientWidth, transcript.scrollHeight - transcript.scrollTop - transcript.clientHeight];
  });
  await page.waitForFunction(() => {
    const el = document.getElementById('transcript');
    return el.scrollHeight - el.scrollTop <= el.clientHeight + 2;
  });
  assert.deepEqual((await geometry()).slice(0, 3), [0, 0, 0]);
  const top = (await dock.boundingBox()).y;
  await page.locator('#transcript').evaluate(el => { el.dispatchEvent(new WheelEvent('wheel', { deltaY: -120 })); el.scrollTop = 90; });
  await event('more', 'another', 'started', now);
  await dock.getByText('3 running').waitFor();
  assert.equal((await dock.boundingBox()).y, top);
  assert.equal(await page.locator('#transcript').evaluate(el => el.scrollTop), 90);
  await event('more-stop', 'another', 'interrupted', now);
  await dock.locator('[data-status=interrupted]').first().waitFor();
  await page.locator('#jump-latest').click();
  await page.setViewportSize({ width: 402, height: 812 });
  await page.emulateMedia({ reducedMotion: 'reduce' });
  await page.waitForFunction(() => document.getElementById('workspace').clientWidth === 402);
  assert.equal(await list.locator('[data-status=running] span').first().evaluate(s => getComputedStyle(s).animationName), 'none');
  await shot('subagents-mobile');
  await page.emulateMedia({colorScheme:'light'});
  for (let i=0;i<8;i++) await event('x'+i, 'agent_'+i, 'started', now);
  await event('untrusted', '<img src=x onerror=alert(1)>', 'started', now);
  await dock.getByText('11 running').waitFor();
  assert.equal(await list.locator('li').count(), 13);
  assert.equal(await list.locator('img').count(), 0);
  assert.ok(await list.evaluate(ul => ul.scrollHeight > ul.clientHeight && ul.clientHeight <= 130));
  await list.evaluate(ul => { ul.scrollTop = 70; });
  await event('x0-end', 'agent_0', 'completed', now);
  await dock.getByText('10 running').waitFor();
  assert.equal(await list.evaluate(ul => ul.scrollTop), 70);
  for (const width of [320,375,430]) {
    await page.setViewportSize({ width, height: 720 });
    assert.equal((await geometry())[2], 0);
    assert.ok(await title.evaluate(el => el.scrollWidth <= el.clientWidth + 1));
  }
  await shot('subagents-light');
  await emit('turn/completed',{threadId:'thread-codex',turn:{id:'turn-codex', status:'interrupted'}});
  await history.waitFor();
  assert.equal(await dock.isVisible(),false);
  assert.equal(await history.locator('details[open]').count(),0);
  await history.locator('summary').click();
  assert.equal(await history.locator('li').count(),13);
  assert.equal(await history.locator('li [data-status=running]').count(),0);
  assert.equal(await history.locator('li [data-status=interrupted]').count(),11);
  await event('late','agent_1','completed',now);
  await history.getByText('3 done').waitFor();
  assert.ok(await history.locator('ul').isVisible());
  await page.setViewportSize({width:1280,height:820});
  await select('claude');
  const tool = (id, tool, status, changes) => item({ id, type:'dynamicToolCall', tool, namespace:'claude', toolPreview:true, toolRef:id, status, subagentUpdates:changes }, 'claude',status==='inProgress'?'item/started':'item/completed');
  await tool('bash','backgroundTask','inProgress');
  await page.waitForSelector('[data-item-id=bash]');
  assert.equal(await dock.isVisible(),false);
  assert.equal(await history.count(),0);
  const agent = {id:'call',name:'Review permissions',status:'running'};
  await tool('call','Agent','inProgress',[agent]);
  await tool('background','backgroundTask','inProgress',[{...agent,task:true}]);
  await tool('call','Agent','completed',[{...agent,status:'completed'}]);
  await title.click();
  await list.waitFor();
  assert.equal(await list.locator('li').count(),1);
  assert.match(await list.textContent(),/Review permissions.*Running/);
  await tool('background','backgroundTask','failed',[{...agent,status:'failed',task:true}]);
  await history.getByText('1 failed').waitFor();
  assert.equal(await dock.isVisible(),false);
  assert.equal(await page.locator('[data-item-id=background]').count(),0);
  assert.equal(await page.locator('[data-item-id=call]').count(),1);
  await page.evaluate(() => { window.resumeSnapshot={ turnId:'turn-codex',agents:[{id:'id-restored',name:'/root/restored',status:'running',startedAtMs:Date.now()-40000}] }; });
  await select('codex');
  await title.waitFor();
  assert.doesNotMatch(await title.textContent(), /Started/);
  await title.click();
  await list.waitFor();
  assert.match(await list.textContent(),/restored.*Running.*4\ds/);
  await select('claude');
  assert.equal(await dock.isVisible(),false);
  assert.doesNotMatch(await page.locator('#messages').textContent(), /restored/);
  await select('codex');
  await title.waitFor();
  assert.equal(await list.isVisible(),false);
  // Replay the live Codex sequence. A message to an idle agent and a real
  // follow-up have the same kind. The worker confirms only the second.
  await select('claude');
  await page.evaluate(() => { window.resumeSnapshot = null; });
  await select('codex');
  const retry = (id, when) => item({id, type:'subAgentActivity', agentThreadId:'id-reviewer',
    agentPath:'/root/reviewer', kind:'interacted', subagentFollowup:true}, 'codex', 'item/completed', {completedAtMs:when});
  const base = Date.now() - 60000;
  await event('launch', 'reviewer', 'started', base);
  await event('finish', 'reviewer', 'completed', base + 19000);
  await history.getByText('1 done').waitFor();
  await event('note', 'reviewer', 'interacted', base + 23000);
  assert.equal(await dock.isVisible(),false);
  await retry('retry',base + 47000);
  await title.waitFor();
  assert.match(await title.textContent(), /Resumed reviewer.*1 running/);
  assert.equal(await history.count(),0);
  await title.click();
  await list.waitFor();
  await retry('again',base + 51000);
  await retry('retry',base + 47000);
  assert.equal(await list.locator('li').count(),1);
  await event('finish-again', 'reviewer', 'completed', base + 54000);
  await history.getByText('1 done').waitFor();
  assert.equal(await dock.isVisible(),false);
  await history.locator('summary').click();
  assert.equal(await history.locator('li').count(),1);
  assert.equal(await history.locator('.subagent-duration').textContent(),'7s');
  await select('claude');
  // Reopen a resumed agent with the *prior* completion still in the latest
  // history page. The current snapshot must win over that old marker.
  await page.evaluate(() => {
    window.resumeSnapshot = {turnId:'turn-codex',agents:[{id:'id-reviewer',name:'/root/reviewer',status:'running',startedAtMs:Date.now()-40000}]};
    window.savedActivity = ['started','completed','interacted'].map((kind,i)=>({
      id:'saved-'+i,type:'subAgentActivity',agentThreadId:'id-reviewer',agentPath:'/root/reviewer',kind,
    }));
  });
  await select('codex');
  await title.waitFor();
  await title.click();
  await list.waitFor();
  assert.equal(await list.locator('li').count(),1);
  assert.match(await list.textContent(),/reviewer.*Running.*4\ds/);
  await event('after-resume','reviewer','completed',Date.now());
  await history.getByText('1 done').waitFor();
  assert.equal(await dock.isVisible(),false);
  await retry('third-run',Date.now());
  await title.waitFor();
  await page.locator('#disconnect').click();
  await dock.waitFor({state:'hidden'});
  assert.deepEqual(await page.evaluate(()=>window.calls.filter(name=>['gateway/tool/read','turn/start','turn/steer'].includes(name))),[]);
  assert.deepEqual(errors,[]);
}

(async () => {
  const browser = await playwright[process.env.WEBUI_BROWSER || 'chromium'].launch({ headless:true });
  try {
    await check(browser);
    console.log('Subagent checks passed: live counts, responsive layout, focus, history, Claude task handoff, Codex follow-ups, replay, resume and session isolation.');
  } finally { await browser.close(); }
})().catch(err=>{ console.error(err); process.exitCode=1; });
