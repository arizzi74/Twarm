#!/usr/bin/env node
// Exercise the real chat and bundled noVNC client under the production CSP.
// The fixture simulates a worker, an RFB 3.8 screen and an expiring admin grant.
'use strict';
const assert = require('node:assert/strict');
const path = require('node:path');
const {pinch, touchSequence} = require('./test-browser-touch.cjs');
const playwright = require(process.env.PLAYWRIGHT_MODULE || 'playwright');
const assets = process.env.WEBUI_ASSETS || path.resolve(__dirname, '../internal/admin/static');
const origin = 'https://webui.test';
const sessions = ['codex', 'claude', 'legacy'].map((session_id, index) => ({
  session_id, worker_id: session_id, runtime_id: session_id, codex_thread_id: 'thread-' + session_id,
  worker_name: ['iaiabox', 'raspberrypi', 'old-worker'][index], runtime_name: index === 1 ? 'Primary Claude Code' : 'Primary Codex',
  name: ['Browser demo', 'Automation', 'Old worker'][index], cwd: '/projects/' + session_id, state: 'idle',
}));
const workers = sessions.map(s => ({ID: s.worker_id, Name: s.worker_name, AgentKind: s.worker_id, Connectivity:'online', supports_interactive_browser: s.session_id !== 'legacy'}));
const runtimes = sessions.map(s => ({runtime_id:s.runtime_id, worker_id:s.worker_id, agent_kind:s.worker_id, name:s.runtime_name, state:'running'}));

async function setup(page, user) {
  const effects = { actions:[], calls:0, library:0, renewed:false, states:{codex:'default',claude:'default'} };
  await page.context().addCookies([{name: '__Host-telegramgw-csrf', value: 'test-csrf', url: origin, secure: true}]);
  await page.route('**/*', route => {
    const req = route.request(), url = new URL(req.url()), pathname = url.pathname;
    // WebKit exposes local object URLs to Playwright routing too.
    if (url.protocol==='blob:') return route.continue();
    if (url.origin !== origin) return route.abort();
    if (pathname.endsWith('/admin/session')) return route.fulfill({ json:{
      authenticated:true, user, owner_id:'test-account', session_id: effects.renewed ? 'new' : 'old',
      expires_at:new Date(Date.now()+3600000).toISOString(), server_time:new Date().toISOString(),
    } });
    if (pathname.endsWith('/login/begin')) return route.fulfill({json:{ceremony_id:'test',publicKey:{challenge:'AQID',rpId:'webui.test'}}});
    if (pathname.endsWith('/login/finish')) { effects.renewed = true; return route.fulfill({json:{ok:true}}); }
    if (pathname.endsWith('/webui/sessions')) return route.fulfill({json:{sessions,workers,runtimes}});
    if (pathname.endsWith('/webui/browser')) {
      assert.equal(req.method(),'POST');
      assert.equal(req.headers()['x-csrf-token'],'test-csrf');
      const {session_id:id, action, options} = req.postDataJSON();
      effects.calls++;
      if (action !== 'status') effects.actions.push([id,action]);
      const allowed = {can_control: !!(user.is_admin || user.can_control_browser), can_install: !!user.is_admin};
      if (action === 'start') {
        if (effects.hold) { effects.hold(route); return; }
        if (id === 'codex' && !effects.renewed) return route.fulfill({json:{state:'default', missing:['Xvnc', 'Chromium'],...allowed}});
        effects.states[id]='running';
      }
      if (action === 'install') {
        if (!effects.renewed) return route.fulfill({status:403,json:{code:'reauthentication_required',message:'Sign in again to continue.'}});
        effects.states[id]='installing';
      }
      if (action === 'stop') effects.states[id]='default';
      const prefs = effects.preferences?.[id];
      let settings_error;
      if (prefs && action === 'configure') {
        if (effects.states[id] === 'running' && (prefs.proxy || '') !== options.proxy) settings_error = 'Stop the browser before changing its proxy.';
        else Object.assign(prefs, options);
      }
      if (prefs && action === 'save_state') Object.assign(prefs, {managed:true,saved_at:new Date().toISOString()});
      if (prefs && action === 'clear_state') delete prefs.saved_at;
      return route.fulfill({json:{state:effects.states[id],position:effects.states[id]==='waiting'?2:0,clipboard:!effects.oldScreen,...allowed,
        preferences:allowed.can_control ? prefs : undefined,settings_error}});
    }
    if (pathname.startsWith('/tgw/api/')) return route.fulfill({json:{}});
    const file=pathname.includes('/static/')?path.basename(pathname):'webui.html';
    if (file==='webui-novnc.js') effects.library++;
    const csp = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' blob:; object-src 'none'; base-uri 'none'; frame-ancestors 'none'";
    return route.fulfill({path:path.join(assets,file),headers:{'Content-Security-Policy':csp}});
  });
  await page.addInitScript(sessions => {
    Object.defineProperty(navigator,'credentials',{configurable:true,value:{get:async()=>{
      if (window.cancelLogin) throw new DOMException('Cancel','NotAllowedError');
      return {
      id:'test',rawId:new Uint8Array([1]),type:'public-key',response:{clientDataJSON:new Uint8Array([2]),authenticatorData:new Uint8Array([3]),signature:new Uint8Array([4])},
    };}}});
    window.trace = { calls:[], sockets:[], errors:[] };
    document.addEventListener('securitypolicyviolation',e=>trace.errors.push(e.violatedDirective));
    // The full-size initial screen uses a Tight JPEG tile. A blocked image, a
    // broken pixel decoder or weaker URI policy must fail this test.
    function fixtureFrame() {
      const canvas=document.createElement('canvas');
      canvas.width=1280; canvas.height=800;
      const ctx=canvas.getContext('2d');
      ctx.fillStyle='#192532'; ctx.fillRect(0,0,1280,800);
      ctx.fillStyle='#ddedf7'; ctx.fillRect(0,0,1280,60);
      ctx.fillStyle='#202f40'; ctx.font='25px monospace'; ctx.fillText('←  →  ↻      https://example.test/',30,38);
      ctx.fillStyle='#80d4db'; ctx.font='bold 54px monospace'; ctx.fillText('Browser on the worker',128,385);
      const data=Uint8Array.from(atob(canvas.toDataURL('image/jpeg',.9).split(',')[1]),c=>c.charCodeAt(0));
      const len=data.length;
      const size=[(len&127)|128, ((len>>7)&127)|128, len>>14];
      if (!size[2]) {size.pop();size[1]&=127;}
      return [0,0,0,1, 0,0,0,0, 5,0,3,32, 0,0,0,7, 144, ...size, ...data];
    }
    // Keep tests independent of the host clipboard and its permissions.
    window.device={text:'',reads:0,writes:0,transfers:[],reply:'copied\nExample',deny:false};
    Object.defineProperty(navigator,'clipboard',{value:{
      async readText() {
        device.reads++;
        if (device.deny) throw new DOMException('Denied','NotAllowedError');
        if (device.hold) return new Promise(resolve=>{device.release=resolve;});
        return device.text;
      },
      async write(items) { await this.writeText(await (await items[0].getType('text/plain')).text()); },
      async writeText(value) { device.writes++; device.text=value; },
    }});
    window.WebSocket=class extends EventTarget {
      static OPEN=1;
      static CLOSED=3;
      static CONNECTING=0;
      static CLOSING=2;
      onerror=null; onopen=null; onclose=null; onmessage=null; binaryType='blob'; protocol=''; readyState=0;
      constructor(input) {
        super();
        const url=new URL(input);
        this.session=url.searchParams.get('session_id');
        if (url.pathname.endsWith('/webui/connect') && url.searchParams.has('browser')) {
          this.channel={id:this.session,mode:url.searchParams.get('browser'),messages:[],closed:false,step:0};
          trace.sockets.push(this.channel);
          window.rfbSocket=this;
        }
        setTimeout(()=>{
          if (this.readyState===3) return;
          this.readyState=1; this.onopen?.({});
          if (this.channel) {
            if (window.denyControl && this.channel.mode==='control') { this.close();return; }
            this.rfb([...new TextEncoder().encode('RFB 003.008\n')]);
          } else this.emit(this.session?{type:'ready'}:{type:'activity_snapshot',version:3,sequence:0,revision:1,sessions,telegram_bots:[],telegram_bots_revision:'1'});
        },1);
      }
      close() { this.readyState=3; if(this.channel) this.channel.closed=true; this.onclose?.({code:1000}); }
      emit(value) { this.onmessage?.({data:JSON.stringify(value)}); }
      rfb(bytes) { setTimeout(()=>{if(this.readyState===1)this.onmessage?.({data:Uint8Array.from(bytes).buffer});},0); }
      send(raw) {
        if (this.channel) {
          if (typeof raw==='string') {
            if (this.channel.mode!=='control') trace.errors.push('Clipboard in viewer mode');
            device.transfers.push(raw);
            const data=raw==='copy' ? device.reply : 'pasted';
            setTimeout(()=>this.dispatchEvent(new MessageEvent('message',{data})),1);
            return;
          }
          const c=this.channel, data=Array.from(new Uint8Array(raw));
          if (c.step++===0) this.rfb([1,1]);
          else if (c.step===2) this.rfb([0,0,0,0]);
          else if (c.step===3) {
            if (data[0]!==1) trace.errors.push('Expected shared session');
            this.rfb([5,0,3,32,32,24,0,1,0,255,0,255,0,255,16,8,0,0,0,0,0,0,0,1,88]);
          } else {
            c.messages.push(data);
            if (data[0]===3 && !c.drawn) { c.drawn=true; this.rfb(fixtureFrame()); }
            if (![0,2,3,4,5].includes(data[0])) trace.errors.push('Unexpected input type '+data[0]);
          }
          return;
        }
        const {id,method,params}=JSON.parse(raw);
        if (!method) return;
        trace.calls.push(method);
        let result={};
        if (method==='thread/resume') result={thread:{id:params.threadId}};
        if (method==='thread/items/list'||method==='thread/turns/list'||method==='model/list') result={data:[]};
        if (method==='gateway/questions') result={questions:[]};
        setTimeout(()=>this.emit({id,result}),1);
      }
    };
  }, sessions);
  await page.goto(origin+'/tgw/webui/');
  return effects;
}

async function checkShortcuts(page, mobile, shot) {
  const feedback = async message => {
    await page.waitForFunction(value => {
      const el=document.querySelector('#browser-feedback');
      return !el.hidden && el.textContent===value;
    },message);
  };
  assert.ok(await page.isVisible('#browser-shortcuts'));
  if(mobile) await page.setViewportSize({width:320,height:680});
  assert.ok(await page.locator('#browser-shortcuts').evaluate(el =>
    el.scrollWidth <= el.clientWidth && [...el.children].every(b => b.scrollWidth <= b.clientWidth)));
  if(mobile) await page.setViewportSize({width:390,height:844});
  await page.click('#browser-ctrl');
  assert.equal(await page.getAttribute('#browser-ctrl','aria-pressed'),'true');
  if (mobile) await page.keyboard.insertText('A');
  else await page.keyboard.press('a');
  assert.equal(await page.getAttribute('#browser-ctrl','aria-pressed'),'false');
  await page.click('#browser-tab');
  assert.deepEqual(await page.evaluate(()=>trace.sockets.at(-1).messages.filter(m=>m[0]===4)
    .slice(-6).map(m=>[m[1],m[6]*256+m[7]])),[[1,0xffe3],[1,97],[0,97],[0,0xffe3],[1,0xff09],[0,0xff09]]);
  assert.equal(await page.evaluate(()=>device.reads),0);
  await page.click('#browser-copy');
  await feedback('Copied to this device');
  assert.equal(await page.evaluate(()=>device.text),'Example');
  await page.evaluate(()=>device.reply='empty');
  await page.click('#browser-copy');
  await feedback('Select text in the remote browser first.');
  assert.equal(await page.evaluate(()=>device.writes),1);
  const sample=' Q$&!?\n\t漢🔑 ';
  await page.evaluate(text=>device.text=text,sample);
  await page.click('#browser-paste');
  await feedback('Pasted');
  assert.ok(await page.evaluate(text=>device.transfers.at(-1)==='paste\n'+text,sample));
  await page.evaluate(()=>device.text='漢'.repeat(6000));
  await page.click('#browser-paste');
  await feedback('Paste up to 16 KiB of text at a time.');
  await page.evaluate(()=>device.text='');
  await page.click('#browser-paste');
  await feedback('The clipboard has no usable text.');
  await page.evaluate(()=>device.deny=true);
  await page.click('#browser-paste');
  const field=page.locator('#browser-paste-text');
  await field.waitFor();
  assert.equal(await field.getAttribute('type'),'password');
  await shot(mobile?'mobile-paste':'paste');
  await field.fill('discard');
  await page.click('#browser-paste-cancel');
  assert.equal(await field.inputValue(),'');
  assert.equal(await page.evaluate(()=>device.transfers.length),3);
  await page.click('#browser-paste');
  await field.waitFor();
  if (mobile) {
    await field.evaluate((el,text)=>{
      const event=new Event('paste',{cancelable:true,bubbles:true});
      Object.defineProperty(event,'clipboardData',{value:{getData:()=>text}});
      el.dispatchEvent(event);
    },sample);
  } else {
    await field.fill('manual');
    await page.click('#browser-paste-send');
  }
  await feedback('Pasted');
  assert.equal(await field.inputValue(),'');
  assert.ok(await page.evaluate(text=>device.transfers.at(-1)==='paste\n'+text,mobile?sample:'manual'));
  assert.equal(await page.evaluate(()=>device.transfers.length),4);
  assert.equal(await page.inputValue('#prompt'),'');
  assert.equal(await page.evaluate(text=>document.body.textContent.includes(text),sample),false);
  await page.evaluate(()=>{device.deny=false;device.hold=true;});
  await page.click('#browser-paste');
  await page.waitForFunction(()=>!!device.release);
  await page.click('#browser-tab');
  await feedback('Paste canceled. Focus the field and try again.');
  await page.evaluate(()=>{device.release('late');device.release=null;});
  assert.equal(await page.evaluate(()=>device.transfers.length),4);
}

async function checkZoom(page, controlling, shot) {
  const canvas = page.locator('#browser-display canvas');
  const box = () => canvas.boundingBox();
  const waitWidth = width => page.waitForFunction(w =>
    Math.abs(document.querySelector('#browser-display canvas').getBoundingClientRect().width - w) < 3, width);
  const events = () => page.evaluate(() => trace.sockets.at(-1).messages.filter(m => [4,5].includes(m[0])));
  // The framebuffer can already contain pixels while noVNC is still sizing
  // the new canvas after a control handoff. Measure only after it fits.
  await page.waitForFunction(() => {
    const panel = document.querySelector('#browser-display');
    const canvas = panel.querySelector('canvas');
    const fit = Math.min(panel.clientWidth, panel.clientHeight * canvas.width / canvas.height);
    return fit > 0 && Math.abs(canvas.clientWidth - fit) < 1;
  });
  const initial = await box();
  const x = initial.x + initial.width * .38, y = initial.y + initial.height / 2;
  const before = await events();
  await pinch(page, x, y, 80, 200);
  await waitWidth(initial.width * 2.5);
  const enlarged = await box();
  assert.ok(Math.abs((x-enlarged.x) / enlarged.width - .38) < .01, 'pinch lost the point between the fingers');
  assert.equal(await page.textContent('#browser-zoom'), 'Fit');
  assert.equal(await page.isVisible('#browser-pan'), controlling);
  assert.equal(await page.evaluate(() => visualViewport.scale), 1);
  await shot(controlling ? 'mobile-zoom-control' : 'mobile-zoom-view');
  await touchSequence(page, [[[x,y]], [[x-30,y]], [[x-85,y]]]);
  const moved = await box();
  assert.ok(Math.abs(moved.x - enlarged.x + 85) < 3, 'drag did not pan locally');
  assert.deepEqual(await events(), before, 'local gestures reached the worker');
  if (controlling) {
    await page.touchscreen.tap(x,y);
    await page.waitForFunction(() => trace.sockets.at(-1).messages.some(m => m[0]===5 && (m[1]&1)));
    const tap = (await events()).find(m => m[0]===5 && (m[1]&1));
    assert.ok(Math.abs(tap[2]*256 + tap[3] - (x-moved.x)*1280/moved.width) < 4, 'wrong zoomed tap X');
    assert.ok(Math.abs(tap[4]*256 + tap[5] - (y-moved.y)*800/moved.height) < 4, 'wrong zoomed tap Y');
    await page.tap('#browser-pan');
    assert.equal(await page.getAttribute('#browser-pan','aria-pressed'),'false');
    const n = (await events()).length;
    await touchSequence(page, [[[x,y]], [[x+35,y]], [[x+80,y]]]);
    assert.ok((await events()).slice(n).some(m => m[0]===5 && (m[1]&1)), 'Pan off prevented remote dragging');
    assert.ok(Math.abs((await box()).x - moved.x) < 2, 'Pan off moved the local view');
  }
  const after = await events();
  await pinch(page, x, y, 200, 50);
  await waitWidth(initial.width);
  assert.equal(await page.textContent('#browser-zoom'), '1:1');
  assert.deepEqual(await events(), after, 'zoom out sent remote input');
  await page.tap('#browser-zoom');
  await waitWidth(1280);
  await pinch(page, x, y, 160, 100, true);
  await waitWidth(800);
  await page.tap('#browser-zoom');
  await waitWidth(initial.width);
  assert.deepEqual(await events(), after, 'cancelled pinch sent remote input');
  if (!controlling) {
    await pinch(page, x, y, 30, 240);
    await waitWidth(initial.width * 6);
    await page.setViewportSize({width:844,height:390});
    await page.waitForFunction(() => {
      const panel = document.querySelector('#browser-display').getBoundingClientRect();
      const frame = document.querySelector('#browser-display canvas').getBoundingClientRect();
      return panel.width > panel.height && Math.abs(frame.height - panel.height * 6) < 3 &&
        frame.x <= panel.x && frame.right >= panel.right;
    });
    await page.tap('#browser-zoom');
    await page.setViewportSize({width:390,height:844});
    await waitWidth(initial.width);
  }
}

async function check(browser, mobile) {
  const page=await browser.newPage({viewport:mobile?{width:390,height:844}:{width:1400,height:840},hasTouch:mobile,colorScheme:'dark'});
  if (!mobile) await page.clock.install();
  page.setDefaultTimeout(7500);
  const errors=[];
  page.on('pageerror',err=>errors.push(err.message));
  const select=async id=>{
    if (mobile) await page.click('#show-sessions');
    await page.locator('[data-session-id="'+id+'"]').first().click();
    await page.waitForSelector('#connection[data-state=connected]');
  };
  const submit=async command=>{ await page.fill('#prompt',command); await page.click('#send'); };
  // WebKit's Playwright screenshot helper injects inline styles. Collect the
  // optional previews in Chromium so neither engine has to bypass the CSP.
  const shot=async label=>{
    if(process.env.WEBUI_SCREENSHOTS && browser.browserType().name()==='chromium') {
      await page.screenshot({path:path.join(process.env.WEBUI_SCREENSHOTS,'browser-'+label+'.png')});
    }
  };
  const frame=async()=>page.waitForFunction(()=>{
    const canvas=document.querySelector('#browser-display:not([hidden]) canvas');
    return canvas && canvas.width===1280 && Math.abs(canvas.getContext('2d').getImageData(15,18,1,1).data[0]-221)<=3;
  });
  try {
    const effects=await setup(page,mobile?{can_control_browser:true}:{is_admin:true});
    await select('legacy');
    assert.equal(await page.isVisible('#show-browser'),false); assert.equal(effects.calls,0);
    await select(mobile?'claude':'codex');
    assert.equal(await page.isVisible('#show-browser'),true);
    assert.deepEqual(effects.actions,[]); assert.equal(effects.library,0);
    await page.click('#show-browser');
    await page.getByText('Start interactive browser').waitFor();
    assert.deepEqual(effects.actions,[]); assert.equal(effects.library,0);
    await shot(mobile?'mobile-setup':'setup');
    if (!mobile) {
      await page.click('#browser-action');
      await page.getByText('Install and start',{exact:true}).waitFor();
      assert.match(await page.textContent('#browser-message'),/Xvnc, Chromium/);
      assert.deepEqual(effects.actions,[['codex','start']]);
      await shot('install');
      await page.click('#browser-action');
      await page.getByText('Verify and install').waitFor();
      await page.evaluate(()=>window.cancelLogin=true);
      await page.click('#browser-action');
      await page.getByText(/Verification cancelled/).waitFor();
      assert.equal(effects.renewed,false);
      assert.deepEqual(effects.actions,[['codex','start'],['codex','install']]);
      await page.evaluate(()=>window.cancelLogin=false);
      await page.click('#browser-action');
      await page.getByText('Installing on worker…').waitFor();
      assert.equal(effects.renewed,true);
      assert.equal(effects.library,0);
      assert.deepEqual(effects.actions,[['codex','start'],['codex','install'],['codex','install']]);
      effects.states.codex='waiting'; await page.getByText('Queue position 2').waitFor();
      effects.states.codex='running';
    } else {
      await page.click('#browser-hide');
      await submit('/browser interactive');
    }
    await frame();
    assert.equal(effects.library,1);
    await shot(mobile?'mobile-view':'view');
    if (mobile) await checkZoom(page, false, shot);
    assert.equal(await page.isVisible('#browser-shortcuts'),false);
    assert.equal(await page.evaluate(()=>trace.sockets.at(-1).mode),'view');
    assert.deepEqual(await page.evaluate(()=>trace.sockets.at(-1).messages.find(m=>m[0]===0)),
      [0,0,0,0,32,24,0,1,0,255,0,255,0,255,0,8,16,0,0,0]);
    const encodings=await page.evaluate(()=>{
      const data=Uint8Array.from(trace.sockets.at(-1).messages.find(m=>m[0]===2));
      const view=new DataView(data.buffer);
      return Array.from({length:view.getUint16(2)},(_,i)=>view.getInt32(4+4*i));
    });
    assert.ok(encodings.includes(7) && encodings.every(n=>[0,1,2,5,6,7,16,-223,-224,-239].includes(n) ||
      (n>=-32 && n<=-23) || (n>=-256 && n<=-247)));
    await page.locator('#browser-display canvas').click();
    assert.ok(await page.evaluate(()=>!trace.sockets.at(-1).messages.some(m=>[4,5].includes(m[0]))));
    if (!mobile) {
      await page.focus('#browser-divider');
      const width=await page.locator('#browser-dock').evaluate(el=>el.clientWidth);
      await page.keyboard.press('ArrowLeft');
      assert.ok(await page.locator('#browser-dock').evaluate(el=>el.clientWidth)>width);
      await page.click('#browser-size');
      assert.equal(await page.locator('#workspace').evaluate(el=>el.inert),true);
      await page.click('#browser-size');
      await page.evaluate(()=>window.denyControl=true);
      await page.click('#browser-control');
      await page.getByText(/Control unavailable/).waitFor();
      await frame();
      await page.evaluate(()=>window.denyControl=false);
    }
    await page.click('#browser-control');
    await page.getByText('You have control').waitFor();
    await frame();
    await shot(mobile?'mobile-control':'control');
    if (mobile) await checkZoom(page, true, shot);
    if (mobile) await page.tap('#browser-display canvas');
    else await page.locator('#browser-display canvas').click();
    await page.waitForFunction(()=>trace.sockets.at(-1).messages.some(m=>m[0]===5 && (m[1]&1)));
    if (mobile) {
      await page.tap('#browser-keys');
      await page.keyboard.insertText('xy');
      await page.keyboard.press('Enter');
    } else await page.keyboard.press('x');
    assert.ok(await page.evaluate(()=>trace.sockets.at(-1).messages.some(m=>m[0]===4)));
    await checkShortcuts(page,mobile,shot);
    if (!mobile) {
      await page.click('#browser-paste');
      await page.waitForFunction(()=>!!device.release);
      // Backgrounding relinquishes control, and resuming can only watch.
      await page.evaluate(()=>{
        Object.defineProperty(document,'hidden',{value:true,configurable:true});
        document.dispatchEvent(new Event('visibilitychange'));
      });
      assert.ok(await page.evaluate(()=>trace.sockets.every(s=>s.closed)));
      await page.evaluate(()=>{delete document.hidden;document.dispatchEvent(new Event('visibilitychange'));});
      await frame();
      assert.equal(await page.evaluate(()=>trace.sockets.at(-1).mode),'view');
      await page.click('#browser-control');
      await page.getByText('You have control').waitFor();
      await page.evaluate(()=>device.release('late'));
      assert.equal(await page.evaluate(()=>device.transfers.length),4);
    } else {
      await page.click('#browser-paste');
      await page.waitForFunction(()=>!!device.release);
    }
    await page.click('#browser-control');
    await page.getByText('Agent control').waitFor();
    if (mobile) {
      await page.evaluate(()=>device.release('late'));
      assert.equal(await page.evaluate(()=>device.transfers.length),4);
    }
    await frame();
    await page.click('#browser-zoom');
    await page.getByText('Fit',{exact:true}).waitFor();
    await page.click('#browser-stop');
    await page.getByText('Stop this browser?').waitFor();
    if (!mobile) {
      await page.clock.fastForward(5000);
      assert.ok(await page.getByText('Stop this browser?').isVisible(), 'status poll dismissed the confirmation');
    }
    await page.click('#browser-back');
    await frame();
    assert.ok(!effects.actions.some(([,action])=>action==='stop'));
    await page.click('#browser-hide');
    assert.ok(await page.evaluate(()=>trace.sockets.every(s=>s.closed)));
    await submit('/browser default');
    await page.waitForSelector('#browser-dock',{state:'hidden'});
    assert.equal(effects.actions.at(-1)[1],'stop');
    if (!mobile) {
      const held=new Promise((resolve,reject)=>{
        const timer=setTimeout(()=>reject(new Error('Browser start request was never sent')),7500);
        effects.hold=route=>{clearTimeout(timer);resolve(route);};
      });
      await submit('/browser interactive');
      const route=await held;
      await select('claude');
      const count=await page.evaluate(()=>trace.sockets.length);
      await route.fulfill({json:{state:'running'}}).catch(()=>{});
      assert.equal(await page.isVisible('#browser-dock'),false);
      assert.equal(await page.evaluate(()=>trace.sockets.length),count);
      effects.oldScreen=true;
      effects.states.claude='running';
      await page.click('#show-browser');
      await frame();
      await page.click('#browser-control');
      await page.getByText('You have control').waitFor();
      const reads=await page.evaluate(()=>device.reads);
      await page.click('#browser-paste');
      await page.getByText('Update this worker to use Copy and Paste.').waitFor();
      assert.equal(await page.evaluate(()=>device.reads),reads);
    }
    assert.deepEqual(await page.evaluate(()=>trace.calls.filter(m=>m==='turn/start'||m==='turn/steer')),[]);
    assert.deepEqual(await page.evaluate(()=>trace.errors),[]);
    assert.deepEqual(errors,[]);
  } catch (e) {
    console.error('Browser fixture:',errors,await page.evaluate(()=>({trace:window.trace, text:document.querySelector('#browser-dock')?.innerText})).then(x=>JSON.stringify(x).slice(-2000)));
    throw e;
  } finally { await page.close(); }
}

async function checkPermissions(browser) {
  for (const user of [{}, {can_view_browser:true}]) {
    const page=await browser.newPage();
    page.setDefaultTimeout(5000);
    const effects=await setup(page,user);
    effects.states.codex='running';
    await page.locator('[data-session-id=codex]').first().click();
    await page.waitForSelector('#connection[data-state=connected]');
    assert.equal(await page.isVisible('#show-browser'),!!user.can_view_browser);
    await page.fill('#prompt','/browser interactive');
    await page.click('#send');
    await page.waitForSelector('#command-content');
    assert.deepEqual(effects.actions,[]);
    if (user.can_view_browser) {
      await page.click('#show-browser'); await page.getByText('Agent control').waitFor();
      assert.equal(await page.isVisible('#browser-control'),false);
      assert.equal(await page.isVisible('#browser-stop'),false);
      assert.equal(await page.isVisible('#browser-shortcuts'),false);
    } else assert.equal(effects.calls,0);
    await page.close();
  }
}

async function checkBrowserSettings(browser, mobile) {
  const page=await browser.newPage({viewport:mobile?{width:390,height:844}:{width:1400,height:840},hasTouch:mobile});
  page.setDefaultTimeout(7500);
  try {
    const effects=await setup(page,{can_control_browser:true});
    effects.preferences={codex:{managed:false},claude:{managed:false}};
    if (mobile) await page.click('#show-sessions');
    await page.locator('[data-session-id=claude]').first().click();
    await page.waitForSelector('#connection[data-state=connected]');
    await page.click('#show-browser');
    await page.click('#browser-settings');
    await page.fill('#browser-proxy','127.0.0.1:1080');
    await page.click('#browser-settings-save');
    await page.getByText('Settings saved.',{exact:true}).waitFor();
    assert.deepEqual(effects.preferences.claude,{managed:true,proxy:'socks5://127.0.0.1:1080'});
    assert.deepEqual(effects.preferences.codex,{managed:false});
    assert.ok(await page.locator('#browser-save-state').isDisabled());
    await page.click('#browser-settings-close');
    await page.click('#browser-action');
    await page.getByText('Agent control',{exact:true}).waitFor();
    await page.click('#browser-settings');
    await page.click('#browser-save-state');
    await page.getByText('Login saved on worker.',{exact:true}).waitFor();
    assert.ok(effects.preferences.claude.saved_at);
    await page.fill('#browser-proxy','socks5://127.0.0.1:1081');
    await page.click('#browser-settings-save');
    await page.getByText('Stop the browser before changing its proxy.',{exact:true}).waitFor();
    assert.equal(effects.preferences.claude.proxy,'socks5://127.0.0.1:1080');
    page.once('dialog', d=>d.accept());
    await page.click('#browser-clear-state');
    await page.getByText('Saved login cleared.',{exact:true}).waitFor();
    assert.equal(effects.preferences.claude.saved_at,undefined);
    assert.equal(await page.inputValue('#browser-proxy'),'socks5://127.0.0.1:1080');
    await page.click('#browser-settings-close');
    assert.deepEqual(await page.evaluate(()=>trace.errors),[]);
  } finally {await page.close();}
}

(async()=>{
  const browser=await playwright[process.env.WEBUI_BROWSER || 'chromium'].launch({headless:true});
  try {
    await check(browser,false);
    await check(browser,true);
    await checkPermissions(browser);
    await checkBrowserSettings(browser,false);
    await checkBrowserSettings(browser,true);
    console.log('Interactive browser passed · opt-in, installation, reauthentication, queue, real noVNC rendering, control, shortcuts, clipboard, mobile pinch zoom, session isolation, permissions, saved login and SOCKS5 settings.');
  } finally { await browser.close(); }
})().catch(err=>{console.error(err);process.exitCode=1;});
