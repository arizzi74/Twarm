#!/usr/bin/env node
'use strict';
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { chromium } = require(process.env.PLAYWRIGHT_MODULE || 'playwright');
const assets = process.env.WEBUI_ASSETS || path.resolve(__dirname, '../internal/admin/static');
const sessions = ['aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee', '11111111-2222-4333-8444-555555555555'].map((id, index) => ({ session_id: id, codex_thread_id: 'thread-' + index, worker_id: 'worker', runtime_id: 'primary', runtime_generation: 1, worker_name: 'Worker', runtime_name: 'Codex', name: 'Session ' + index, cwd: '/projects/demo', state: 'idle' }));
const maxFileBytes = 20 * 1024 * 1024, maxImageBytes = 10 * 1024 * 1024;

async function setup(browser, mobile, inventory = sessions) {
  const context = await browser.newContext({ viewport: mobile ? { width: 390, height: 844 } : { width: 1280, height: 900 }, isMobile: mobile, hasTouch: mobile });
  const errors = [], recoveryRows = new Map(), targetOverrides = {};
  await context.addCookies([{ name: '__Host-telegramgw-csrf', value: 'upload-csrf', url: 'https://uploads.test/', secure: true, sameSite: 'Strict' }]);
  await context.route('https://uploads.test/**', async route => {
    const url = new URL(route.request().url());
    const json = value => route.fulfill({ contentType: 'application/json', body: JSON.stringify(value) });
    if (url.pathname === '/tgw/api/v1/admin/login/options') return json({ passkey: true, password: false });
    if (url.pathname === '/tgw/api/v1/admin/login/begin') return json({ ceremony_id: 'ceremony', publicKey: { challenge: 'AQID', rpId: 'uploads.test', allowCredentials: [] } });
    if (url.pathname === '/tgw/api/v1/admin/login/finish') return json({ ok: true });
    if (url.pathname === '/tgw/api/v1/admin/session') return json({ authenticated: true, owner_id: 'owner', session_id: 'login', server_time: new Date().toISOString(), reauthenticated_at: new Date().toISOString(), expires_at: new Date(Date.now() + 28800000).toISOString() });
    if (url.pathname === '/tgw/api/v1/webui/sessions') return json({ sessions: inventory.map(row => ({ ...row, ...targetOverrides[row.session_id] })), runtimes: [{ runtime_id: 'primary', worker_id: 'worker', generation: 1 }] });
    if (url.pathname === '/tgw/api/v1/webui/telegram-bots') return json({ bots: [], revision: 'bots' });
    if (url.pathname === '/tgw/api/v1/webui/push/config') return json({ supported: false, subscribed: false });
    if (url.pathname.includes('/webui/drafts/')) {
      const id = path.basename(url.pathname);
      if (route.request().method() === 'DELETE') { recoveryRows.delete(id); return route.fulfill({ status: 204 }); }
      if (route.request().method() === 'PUT') { const row = route.request().postDataJSON(); recoveryRows.set(id, row); return json({ revision: row.revision }); }
      return json(recoveryRows.get(id) || {});
    }
    const filename = url.pathname.endsWith('/diagram-renderer') ? 'webui-mermaid-frame.html' : url.pathname.includes('/static/') ? path.basename(url.pathname) : 'webui.html';
    if (!fs.existsSync(path.join(assets, filename))) return route.fulfill({ status: 404, body: '' });
    return route.fulfill({ contentType: filename.endsWith('.js') ? 'text/javascript' : filename.endsWith('.css') ? 'text/css' : 'text/html', body: fs.readFileSync(path.join(assets, filename)) });
  });
  await context.addInitScript(({ sessions }) => {
    Object.defineProperty(navigator, 'credentials', { configurable: true, value: { get: async () => ({ id: 'passkey', rawId: new Uint8Array([1]), type: 'public-key', response: { clientDataJSON: new Uint8Array([2]), authenticatorData: new Uint8Array([3]), signature: new Uint8Array([4]), userHandle: null }, getClientExtensionResults: () => ({}) }) } });
    window.uploadFrames = []; window.uploadSockets = []; window.activeTurns = {}; window.nativeCWD = {}; window.nativeTopLevelCWD = {}; window.readyOverrides = {}; window.uploadBehavior = ''; window.turnBehavior = ''; window.holdRead = false;
    const NativeReader = window.FileReader;
    window.FileReader = class extends NativeReader {
      readAsDataURL(file) {
        if (window.holdRead) { window.releaseRead = () => super.readAsDataURL(file); return; }
        super.readAsDataURL(file);
      }
    };
    class Socket {
      static OPEN = 1;
      constructor(url) {
        const parsed = new URL(url); this.sessionId = parsed.searchParams.get('session_id'); this.activity = parsed.pathname.endsWith('/activity'); this.readyState = 0;
        window.uploadSockets.push(this);
        setTimeout(() => {
          if (this.readyState === 3) return;
          this.readyState = 1;
          this.emit(this.activity ? { type: 'activity_snapshot', version: 3, sequence: 0, revision: 1, telegram_bots: [], telegram_bots_revision: 'bots', sessions: sessions.map(row => ({ ...row, worker_connectivity: 'connected', pending_questions: 0 })) } : { type: 'ready', session: { ...sessions.find(row => row.session_id === this.sessionId), ...window.readyOverrides[this.sessionId] } });
          if (this.activity) this.heartbeat = setInterval(() => this.emit({ type: 'heartbeat', version: 3, sequence: 0 }), 15000);
        }, 1);
      }
      emit(value) { if (this.readyState === 1) this.onmessage?.({ data: JSON.stringify(value) }); }
      close(code = 1000) { this.readyState = 3; clearInterval(this.heartbeat); this.onclose?.({ code }); }
      send(raw) {
        const frame = JSON.parse(raw); window.uploadFrames.push({ sessionId: this.sessionId, ...frame });
        const reply = result => this.emit({ id: frame.id, result });
        const reject = message => this.emit({ id: frame.id, error: { code: -32000, message } });
        let result = {};
        if (frame.method === 'thread/resume') result = { thread: { id: frame.params.threadId, cwd: window.nativeCWD[this.sessionId] || '/projects/demo' }, cwd: window.nativeTopLevelCWD[this.sessionId], model: 'model' };
        if (frame.method === 'gateway/history/messages' && window.oldHistoryWorker) {
          setTimeout(() => reject('This app-server method is not available in the web UI.'), 1);
          return;
        }
        if (frame.method === 'gateway/history/messages' && window.voiceHistoryChanged) {
          window.voiceHistoryChanged = false;
          setTimeout(() => reject('Conversation changed while it was loading. Refresh the conversation.'), 1);
          return;
        }
        if (frame.method === 'gateway/history/messages' || frame.method === 'thread/items/list') {
          const pages = frame.method === 'gateway/history/messages' ? window.voiceHistoryPages : window.legacyHistoryPages;
          result = pages?.[frame.params.cursor || ''] || { data: [], nextCursor: null };
          if (window.holdVoiceHistory) {
            window.holdVoiceHistory = false;
            window.releaseVoiceHistory = () => reply(result);
            return;
          }
        }
        if (frame.method === 'thread/turns/list') result = { data: window.activeTurns[this.sessionId] ? [{ id: window.activeTurns[this.sessionId], status: 'inProgress' }] : [], nextCursor: null };
        if (frame.method === 'model/list') result = { data: [] };
        if (frame.method === 'gateway/questions') result = { questions: [] };
        if (frame.method === 'gateway/upload') {
          const behavior = window.uploadBehavior; window.uploadBehavior = '';
          result = { uploadId: frame.params.uploadId, path: '/projects/demo/inbound_files/' + frame.params.uploadId + '/' + frame.params.name };
          result.text = 'File saved in ' + result.path;
          if (behavior === 'reject') { setTimeout(() => reject('Upload rejected by worker'), 1); return; }
          if (behavior === 'mismatch') result.uploadId = 'another-upload';
          if (behavior === 'hold') { window.releaseUpload = () => reply(result); return; }
        }
        if (['turn/start', 'turn/steer'].includes(frame.method)) {
          const behavior = window.turnBehavior; window.turnBehavior = '';
          if (behavior === 'reject') { setTimeout(() => reject('Native prompt rejected'), 1); return; }
          if (behavior === 'hold') { window.releaseTurn = () => reply({}); return; }
          if (behavior === 'voice') result = { turn: { id: 'voice-turn', status: 'inProgress' } };
        }
        setTimeout(() => reply(result), 1);
      }
    }
    window.WebSocket = Socket;
  }, { sessions: inventory });
  const page = await context.newPage();
  page.on('pageerror', error => errors.push(error.message));
  await page.clock.install({ time: Date.now() });
  const ready = () => page.waitForFunction(() => document.querySelector('#connection').dataset.state === 'connected' && !document.querySelector('#composer').hidden && !document.querySelector('#prompt').disabled);
  await page.goto('https://uploads.test/tgw/webui/?session_id=' + sessions[0].session_id); await ready();
  const choose = async index => {
    if (mobile) await page.locator('#toggle-sessions').click();
    await page.locator('[data-session-id="' + sessions[index].session_id + '"]').click(); await ready();
  };
  const count = method => page.evaluate(method => window.uploadFrames.filter(row => method === 'native' ? ['turn/start', 'turn/steer'].includes(row.method) : row.method === method).length, method);
  const last = method => page.evaluate(method => window.uploadFrames.filter(row => method === 'native' ? ['turn/start', 'turn/steer'].includes(row.method) : row.method === method).at(-1), method);
  const attach = async (name, buffer = Buffer.from([0, 255, 128, 13, 10]), mimeType = 'application/octet-stream') => {
    await page.locator('#attach-image').click();
    const chooserPromise = page.waitForEvent('filechooser'); await page.locator('#upload-file').click();
    await (await chooserPromise).setFiles({ name, mimeType, buffer });
  };
  const transfer = (eventType, name, bytes = [0, 255, 128]) => page.evaluate(({ eventType, name, bytes }) => {
    const transfer = new DataTransfer(); transfer.items.add(new File([new Uint8Array(bytes)], name, { type: 'application/octet-stream' }));
    const event = eventType === 'paste' ? new ClipboardEvent('paste', { bubbles: true, cancelable: true, clipboardData: transfer }) : new DragEvent('drop', { bubbles: true, cancelable: true, dataTransfer: transfer });
    document.querySelector(eventType === 'paste' ? '#prompt' : '#composer').dispatchEvent(event); return event.defaultPrevented;
  }, { eventType, name, bytes });
  const pasteImage = () => page.evaluate(() => {
    const canvas = document.createElement('canvas'); canvas.width = 2; canvas.height = 2; canvas.getContext('2d').fillRect(0, 0, 2, 2);
    const dataURL = canvas.toDataURL('image/png'), transfer = new DataTransfer();
    transfer.items.add(new File([Uint8Array.from(atob(dataURL.split(',')[1]), char => char.charCodeAt(0))], 'existing-image.png', { type: 'image/png' }));
    document.querySelector('#prompt').dispatchEvent(new ClipboardEvent('paste', { bubbles: true, cancelable: true, clipboardData: transfer }));
    return dataURL;
  });
  const sent = () => page.waitForFunction(() => document.querySelector('#file-preview').hidden && !document.querySelector('#send').textContent.includes('Sending'));
  const rejectedNativePrompt = async () => {
    const before = await count('native');
    await page.evaluate(() => { window.turnBehavior = 'reject'; });
    await page.locator('#send').click();
    // An earlier native rejection intentionally remains visible while this
    // file uploads. Wait for THIS prompt's dispatch and settled rejection.
    await page.waitForFunction(before =>
      window.uploadFrames.filter(row => ['turn/start', 'turn/steer'].includes(row.method)).length > before &&
      !document.querySelector('#send').textContent.includes('Sending') &&
      document.querySelector('#notice').textContent.includes('Native prompt rejected'), before);
    assert.equal(await count('native'), before + 1, 'A rejected prompt is dispatched exactly once');
    assert.equal(await page.evaluate(() => window.turnBehavior), '', 'This prompt consumed its configured rejection');
  };
  const active = (value, completedTurn = 'active-turn') => page.evaluate(({ value, completedTurn, sessionId }) => {
    const socket = window.uploadSockets.findLast(row => !row.activity && row.readyState === 1);
    window.activeTurns[sessionId] = value;
    socket.emit({ method: value ? 'turn/started' : 'turn/completed', params: { threadId: 'thread-0', turn: { id: value || completedTurn, status: value ? 'inProgress' : 'completed' } } });
  }, { value, completedTurn, sessionId: sessions[0].session_id });
  return { context, page, errors, recoveryRows, targetOverrides, ready, choose, count, last, attach, transfer, pasteImage, sent, rejectedNativePrompt, active };
}

async function checkVoice(browser, mobile) {
  const voiceSessions = [
    { name: 'QA Automation', worker_id: 'lab-pi', worker_name: 'Lab Pi', state: 'not_loaded' },
    { name: 'MCP TASK' },
    { name: 'RFIDino' },
    { name: 'R F IDino', worker_id: 'lab-pi', worker_name: 'Lab Pi' },
    { name: 'QA Automation', archived: true },
    { name: 'Deleted project', deleted: true },
    ...Array.from({ length: 48 }, (_, index) => ({ name: 'Project ' + index })),
  ].map((row, index) => ({ ...sessions[0], session_id: 'a0000000-0000-4000-8000-' + String(index).padStart(12, '0'), codex_thread_id: 'voice-thread-' + index, ...row }));
  const test = await setup(browser, mobile, [...sessions, ...voiceSessions]);
  const { page, context, ready, count, last } = test;
  const modelList = ['gpt-live-1.1', 'gpt-live-1'];
  const delegationList = ['gpt-6-luna', 'gpt-5.4-mini'];
  const configuration = { enabled: false, history_enabled: false, key_saved: false,
    model: modelList[0], models: modelList, delegation_model: delegationList[0], delegation_models: [...delegationList, 'gpt-6-sol'] };
  const translations = [];
  let calls = 0, translationFailure = false, italian = false, unclearLanguage = false;
  try {
    await page.route('**/webui/live-voice/**', async route => {
      const request = route.request();
      const action = new URL(request.url()).pathname.split('/').at(-1);
      if (request.method() === 'POST') assert.equal(request.headers()['x-csrf-token'], 'upload-csrf');
      let value;
      if (action === 'settings') {
        if (request.method() === 'POST') {
          const data = request.postDataJSON();
          assert.equal(data.api_key, 'fixture');
          assert.equal(data.match_session_language, undefined);
          Object.assign(configuration, { enabled: data.enabled, history_enabled: data.history_enabled,
            key_saved: true, model: data.model,
            delegation_model: data.delegation_model, delegation_models: delegationList });
        }
        value = configuration;
      } else if (action === 'models') value = { models: modelList, delegation_models: delegationList };
      else if (action === 'coding-prompt') {
        const data = request.postDataJSON();
        translations.push(data);
        if (translationFailure) return route.fulfill({ status: 502, json: { message: 'Translation unavailable.' } });
        value = unclearLanguage && !data.confirmed_language ? { status: 'language_confirmation_required' }
          : { prompt: italian || data.confirmed_language === 'it' ? 'Conta i file del progetto.' : data.prompt };
      }
      else {
        assert.equal(action, 'calls');
        assert.deepEqual(request.postDataJSON(), { session_id: sessions[0].session_id, sdp: 'v=0 offer' });
        calls++;
        value = { id: 'call', model: configuration.model, sdp: 'v=0 answer', history_enabled: configuration.history_enabled };
      }
      return route.fulfill({ json: value });
    });
    await context.addInitScript(({ mobile }) => {
      window.voiceTracks = []; window.voiceEvents = [];
      window.voiceLevels = { input: 0, output: 0 };
      window.voiceFocused = true;
      document.hasFocus = () => window.voiceFocused;
      const createAnalyser = AudioContext.prototype.createAnalyser;
      let analyserCount = 0;
      AudioContext.prototype.createAnalyser = function () {
        const analyser = createAnalyser.call(this);
        const kind = analyserCount++ === 1 ? 'output' : 'input';
        analyser.getByteTimeDomainData = samples => samples.fill(128 + window.voiceLevels[kind]);
        return analyser;
      };
      if (mobile) Object.defineProperty(navigator, 'userAgent', { value: 'Mozilla/5.0 (iPhone; CPU iPhone OS 27_2 like Mac OS X)' });
      window.voiceScreenLocks = [];
      window.setVoicePageHidden = hidden => {
        Object.defineProperty(document, 'hidden', { configurable: true, value: hidden });
        document.dispatchEvent(new Event('visibilitychange'));
      };
      Object.defineProperty(navigator, 'wakeLock', { value: { request: async type => {
        if (type !== 'screen') throw new Error('Unexpected wake lock type');
        const lock = new EventTarget();
        lock.released = false;
        lock.release = async () => {
          if (lock.released) return;
          lock.released = true;
          lock.dispatchEvent(new Event('release'));
        };
        window.voiceScreenLocks.push(lock);
        if (window.holdVoiceScreenLock) await new Promise(resolve => { window.resumeVoiceScreenLock = resolve; });
        return lock;
      } } });
      const records = [{ kind: 'audioinput', deviceId: 'usb-mic', label: 'USB mic' },
        { kind: 'audiooutput', deviceId: 'headset', label: 'Headset' }];
      navigator.mediaDevices.enumerateDevices = async () => records;
      navigator.mediaDevices.getUserMedia = async constraints => {
        const audio = new AudioContext();
        const stream = audio.createMediaStreamDestination().stream;
        const track = stream.getAudioTracks()[0];
        const stop = track.stop.bind(track);
        track.stop = () => { stop(); audio.close().catch(() => {}); };
        window.voiceTracks.push({ track, constraints });
        return stream;
      };
      HTMLMediaElement.prototype.setSinkId = async function (id) { Object.defineProperty(this, 'sinkId', { value: id, configurable: true }); };
      window.RTCPeerConnection = class extends EventTarget {
        iceGatheringState = 'complete';
        createDataChannel() {
          const dc = new EventTarget();
          dc.readyState = 'open';
          dc.close = () => { dc.readyState = 'closed'; };
          dc.send = raw => {
            const value = JSON.parse(raw);
            window.voiceEvents.push(value);
            if (value.type === 'session.close') dc.emit({ type: 'session.closed' });
          };
          dc.emit = value => dc.dispatchEvent(new MessageEvent('message', { data: JSON.stringify(value) }));
          window.voiceChannel = dc;
          return dc;
        }
        addTrack() { return { replaceTrack: async track => { window.voiceReplaced = track; } }; }
        async createOffer() { return { type: 'offer', sdp: 'v=0 offer' }; }
        async setLocalDescription(value) { this.localDescription = value; }
        async setRemoteDescription(value) {
          if (value.sdp !== 'v=0 answer') throw new Error('wrong SDP answer');
          this.audio = new AudioContext();
          const track = this.audio.createMediaStreamDestination().stream.getAudioTracks()[0];
          this.dispatchEvent(Object.assign(new Event('track'), { track }));
          window.voiceChannel.emit({ type: 'session.started' });
        }
        close() { this.audio?.close().catch(() => {}); }
      };
    }, { mobile });
    await page.reload(); await ready();
    await page.locator('#attach-image').click();
    assert.equal(await page.locator('#upload-file').isVisible(), true);
    assert.equal(await page.locator('#upload-photo').isVisible(), mobile);
    assert.equal(await page.locator('#capture-photo').isVisible(), mobile);
    await page.locator('#start-live-voice').click();
    await page.locator('#live-voice-enabled').check();
    assert.equal(await page.locator('#live-voice-history-enabled').isChecked(), false);
    await page.locator('#live-voice-history-enabled').check();
    const delegation = page.getByLabel('Delegation model');
    assert.equal(await delegation.inputValue(), 'gpt-6-luna');
    await page.locator('#live-voice-key').fill('fixture');
    await page.locator('#live-voice-models').click();
    await page.waitForFunction(() => document.querySelector('#live-voice-settings-message').textContent.includes('Choose a model'));
    assert.deepEqual(await delegation.locator('option').evaluateAll(options => options.map(option => option.value)), delegationList);
    await delegation.selectOption(delegationList[1]);
    await page.locator('#live-voice-model').selectOption(modelList[1]);
    await page.locator('#live-voice-save').click();
    await page.waitForFunction(() => document.querySelector('#live-voice-settings-message').textContent === 'Audio settings saved.');
    assert.equal(await page.locator('#live-voice-key').inputValue(), '');
    assert.equal(configuration.delegation_model, delegationList[1]);
    assert.equal(await delegation.inputValue(), delegationList[1]);
    await page.locator('#close-settings').click();
    await page.locator('#prompt').fill('Unsent typed draft');
    await page.locator('#attach-image').click();
    await page.locator('#start-live-voice').click();
    await page.waitForFunction(() => document.querySelector('#live-voice-state').textContent === 'In call');
    assert.equal(calls, 1);
    if (mobile) {
      await page.waitForFunction(() => window.voiceScreenLocks.length === 1 && !window.voiceScreenLocks[0].released);
      await page.evaluate(() => window.setVoicePageHidden(true));
      await page.waitForFunction(() => window.voiceScreenLocks[0].released);
      await page.evaluate(() => window.setVoicePageHidden(false));
      await page.waitForFunction(() => window.voiceScreenLocks.length === 2 && !window.voiceScreenLocks[1].released);
      await page.evaluate(() => window.voiceScreenLocks[1].release());
      await page.clock.fastForward(3100);
      await page.waitForFunction(() => window.voiceScreenLocks.length === 3 && !window.voiceScreenLocks[2].released);
    } else {
      assert.equal(await page.evaluate(() => window.voiceScreenLocks.length), 0);
    }
    assert.equal(await page.locator('#live-voice-model-label').textContent(), modelList[1]);
    const panel = await page.locator('#live-voice').boundingBox();
    const bar = await page.locator('#session-status').boundingBox();
    assert.ok(panel.y >= bar.y + bar.height && panel.x + panel.width <= (mobile ? 390 : 1280));
    await page.locator('#live-voice-mute').click();
    await page.locator('#live-voice-input').selectOption('usb-mic');
    await page.waitForFunction(() => window.voiceReplaced && window.voiceTracks[0].track.readyState === 'ended');
    assert.equal(await page.evaluate(() => window.voiceReplaced.enabled), false, 'Mute persists through microphone changes');
    await page.locator('#live-voice-output').selectOption('headset');
    await page.waitForFunction(() => document.querySelector('#live-voice-audio').sinkId === 'headset');
    await page.evaluate(() => window.voiceChannel.emit({ type: 'session.input_transcript.delta', delta: 'Private voice transcript' }));
    assert.equal(await count('native'), 0, 'Transcript events are never sent to a coding session');

    const tool = (name, callId, delegationId, args) => page.evaluate(({ name, callId, delegationId, args }) => {
      window.voiceChannel.emit({ type: 'response.event', delegation_id: delegationId, event: {
        type: 'response.output_item.done', item: { type: 'function_call', name, call_id: callId, arguments: JSON.stringify(args) },
      } });
    }, { name, callId, delegationId, args });
    const toolResult = async callId => {
      const result = await page.waitForFunction(id => window.voiceEvents.find(value => value.type === 'response.item.create' && value.item.call_id === id)?.item.output, callId);
      return JSON.parse(await result.jsonValue());
    };
    const emitProgress = (id, text, item = {}, params = {}, method = 'item/completed') => page.evaluate(({ id, text, item, params, method }) => {
      window.uploadSockets.findLast(row => !row.activity && row.readyState === 1).emit({ method, params: {
        threadId: 'thread-0', turnId: 'progress-turn', ...params,
        item: { id, type: 'agentMessage', phase: 'commentary', text, ...item },
      } });
    }, { id, text, item, params, method });
    const progressSpeech = () => page.evaluate(() => window.voiceEvents.filter(row => row.type === 'session.commentary.append').map(row => row.content));
    const liveMessages = () => page.evaluate(() => window.voiceEvents.filter(row => row.type === 'session.thinking.append').map(row =>
      JSON.parse(row.content.slice('Quoted message from the coding session: '.length))));
    await page.locator('#live-voice-mute').click();
    await emitProgress('idle-progress', 'An idle session should be silent.');
    await test.active('progress-turn');
    await page.waitForFunction(() => document.querySelector('#send').textContent.includes('Steer'));
    await page.evaluate(() => { window.voiceLevels.input = 24; });
    await emitProgress('progress', 'I found the missing configuration.');
    await emitProgress('tool-progress', 'Hidden tool text.', { type: 'commandExecution' });
    await emitProgress('reasoning-progress', 'Hidden reasoning.', { type: 'reasoning' });
    await emitProgress('service-progress', 'A service message.', { delivery: 'async' });
    await emitProgress('marked-service', 'A worker-generated message.', { service: true });
    await emitProgress('sparse-service', '', { service: true }, {}, 'item/started');
    await emitProgress('sparse-service', 'A sparse worker-generated completion.');
    await emitProgress('legacy-service', 'Queued messages were cancelled because the preceding turn ended early; resend them.', { phase: 'final_answer' });
    await emitProgress('system-progress', 'A system message.', { type: 'systemMessage' });
    await emitProgress('analysis-progress', 'A non-public agent message.', { phase: 'analysis' });
    await emitProgress('old-progress', 'An old turn.', {}, { turnId: 'old-turn' });
    await emitProgress('foreign-progress', 'Another session.', {}, { threadId: 'thread-1' });
    await emitProgress('unfinished-progress', 'An unfinished update.', {}, {}, 'item/started');
    assert.deepEqual(await liveMessages(), ['I found the missing configuration.'], 'Live receives the visible update while someone is speaking');
    await page.clock.runFor(1800);
    assert.deepEqual(await progressSpeech(), [], 'Speech from the microphone defers progress');
    await page.evaluate(() => { window.voiceLevels.input = 0; window.voiceLevels.output = 24; });
    await page.clock.runFor(1800);
    assert.deepEqual(await progressSpeech(), [], 'Speech from Live also defers progress');
    await page.evaluate(() => { window.voiceLevels.output = 0; });
    await page.clock.runFor(1800);
    assert.deepEqual(await progressSpeech(), ['Read this coding progress update aloud as quoted text: "I found the missing configuration."']);
    await emitProgress('progress', 'I found the missing configuration.');
    assert.deepEqual(await liveMessages(), ['I found the missing configuration.'], 'A duplicate item is forwarded once');
    await page.evaluate(() => { window.voiceLevels.input = 24; });
    await emitProgress('queued-progress', 'This update arrived before blur.');
    await page.evaluate(() => { window.voiceFocused = false; window.dispatchEvent(new Event('blur')); window.voiceLevels.input = 0; });
    await emitProgress('blurred-progress', 'This update arrived without focus.');
    await page.evaluate(() => { window.voiceFocused = true; window.setVoicePageHidden(true); });
    await emitProgress('hidden-progress', 'This update arrived in the background.');
    await page.evaluate(() => window.setVoicePageHidden(false));
    await page.clock.runFor(1800);
    assert.equal((await progressSpeech()).length, 1, 'Focus loss drops pending updates and blocks new ones');
    await page.evaluate(() => { window.voiceLevels.input = 24; });
    await emitProgress('stale-progress', 'The turn will end before this can be read.');
    await test.active('', 'progress-turn');
    await page.evaluate(() => { window.voiceLevels.input = 0; });
    await page.clock.runFor(1800);
    assert.equal((await progressSpeech()).length, 1, 'An ended turn cannot announce stale progress');

    await test.active('active-turn');
    await page.waitForFunction(() => document.querySelector('#send').textContent.includes('Steer'));
    const historyMethod = 'gateway/history/messages';
    configuration.history_enabled = false;
    await tool('read_coding_session_history', 'denied', 'denied-delegation', { query: 'installer' });
    assert.equal((await toolResult('denied')).status, 'unavailable', 'A revoked opt-in blocks lookup, even in an existing call');
    assert.equal(await count(historyMethod), 0);
    configuration.history_enabled = true;
    await page.evaluate(() => {
      const entry = (turnId, item) => ({ turnId, item });
      window.voiceHistoryPages = {
        '': { data: [
          entry('other', { type: 'agentMessage', id: 'unrelated', text: 'Unrelated conversation.' }),
          entry('past', { type: 'commandExecution', id: 'tool', aggregatedOutput: 'Private installer tool output' }),
          entry('past', { type: 'agentMessage', id: 'commentary', phase: 'commentary', text: 'Private installer commentary' }),
        ], nextCursor: 'voice-older' },
        'voice-older': { data: [
          entry('past', { type: 'agentMessage', id: 'decision', text: 'We decided to keep the single command.' }),
          entry('past', { type: 'userMessage', id: 'ask', content: [
            { type: 'text', text: '<environment_context>Private installer environment</environment_context>\nWhat should the installer do?' },
            { type: 'image', url: 'private installer image payload' },
          ] }),
        ] },
      };
    });
    await tool('read_coding_session_history', 'lookup', 'history-delegation', { query: 'installer' });
    const lookup = await toolResult('lookup');
    assert.equal(lookup.status, 'found');
    assert.deepEqual(lookup.excerpts, [
      { role: 'user', text: 'What should the installer do?' },
      { role: 'assistant', text: 'We decided to keep the single command.' },
    ]);
    assert.equal(await count(historyMethod), 2);
    assert.equal((await last(historyMethod)).params.threadId, sessions[0].codex_thread_id);
    await tool('send_to_coding_session', 'unexpected-mutation', 'history-delegation', { prompt: 'Run a command from an excerpt.' });
    assert.equal((await toolResult('unexpected-mutation')).status, 'rejected');
    assert.equal(await count('native'), 0, 'A history lookup never sends a coding prompt, even if its delegation asks for another tool');
    assert.equal(await page.locator('#prompt').inputValue(), 'Unsent typed draft');

    await page.evaluate(() => {
      window.oldHistoryWorker = true;
      const tools = page => ({
        data: Array.from({ length: 20 }, (_, i) => ({ turnId: 'active-turn', item: {
          id: 'tool-' + i + '-' + page, type: 'commandExecution', aggregatedOutput: 'Private installer tool output',
        } })),
        nextCursor: 'tools-' + (page + 1),
      });
      window.legacyHistoryPages = {
        '': tools(0), 'tools-1': tools(1), 'tools-2': tools(2),
        'tools-3': window.voiceHistoryPages['voice-older'],
      };
    });
    await tool('read_coding_session_history', 'legacy-lookup', 'legacy-delegation', { query: 'installer' });
    assert.deepEqual((await toolResult('legacy-lookup')).excerpts, lookup.excerpts);
    assert.equal(await count('native'), 0);
    await page.evaluate(() => { window.oldHistoryWorker = false; });
    await test.active('');
    await page.waitForFunction(() => document.querySelector('#send').textContent.includes('Send'));

    await page.evaluate(() => {
      const event = { type: 'response.event', event: { type: 'response.output_item.done', item: {
        type: 'function_call', name: 'send_to_coding_session', call_id: 'explicit', arguments: JSON.stringify({ prompt: 'Count project files.' }),
      } } };
      window.turnBehavior = 'voice';
      window.voiceChannel.emit(event);
      window.voiceChannel.emit(event);
    });
    assert.equal((await toolResult('explicit')).status, 'sent');
    assert.equal(await count('native'), 1, 'A duplicate delegation is dispatched once');
    assert.deepEqual((await last('native')).params.input, [{ type: 'text', text: 'Count project files.' }]);
    assert.equal(translations.length, 1, 'Every handoff checks the coding session language');
    assert.equal(translations[0].session_id, sessions[0].session_id);
    assert.equal((await last('native')).method, 'turn/start');
    assert.equal(await page.locator('#prompt').inputValue(), 'Unsent typed draft');
    await page.evaluate(() => window.uploadSockets.findLast(row => !row.activity && row.readyState === 1).emit({
      method: 'item/completed', params: { threadId: 'thread-0', turnId: 'voice-turn',
        item: { type: 'agentMessage', id: 'voice-result', phase: 'final_answer', text: 'Three files.' } },
    }));
    assert.equal((await liveMessages()).filter(text => text === 'Three files.').length, 1, 'A final answer reaches Live before the turn-completed event');
    await page.evaluate(() => window.uploadSockets.findLast(row => !row.activity && row.readyState === 1).emit({
      method: 'turn/completed', params: { threadId: 'thread-0', turn: { id: 'voice-turn', status: 'completed', items: [
        { type: 'agentMessage', id: 'voice-result', text: 'Three files.' },
      ] } },
    }));
    await page.waitForFunction(() => window.voiceEvents.some(value => value.type === 'session.commentary.append' && value.content.includes('Three files.')));
    assert.equal((await liveMessages()).filter(text => text === 'Three files.').length, 1, 'Turn completion does not duplicate a forwarded answer');

    italian = true;
    configuration.history_enabled = false;
    await page.evaluate(() => {
      window.voiceHistoryPages = { '': { data: [
        { turnId: 'italian', item: { type: 'agentMessage', id: 'italian-answer', text: 'Ho terminato le modifiche.' } },
        { turnId: 'italian', item: { type: 'userMessage', id: 'italian-prompt', text: 'Controlla la configurazione.' } },
      ] } };
    });
    const codingRequest = { prompt: 'Count project files.' };
    translationFailure = true;
    await tool('send_to_coding_session', 'failed-translation', 'failed-translation-delegation', codingRequest);
    assert.deepEqual(await toolResult('failed-translation'), { status: 'failed', message: 'Translation unavailable.' });
    assert.equal(await count('native'), 1, 'An error cannot send the untranslated prompt');
    translationFailure = false;
    await page.evaluate(() => { window.holdVoiceHistory = true; });
    await tool('send_to_coding_session', 'translated', 'translation-delegation', codingRequest);
    await page.waitForFunction(() => !!window.releaseVoiceHistory);
    await test.active('active-turn');
    await page.evaluate(() => { window.releaseVoiceHistory(); window.releaseVoiceHistory = null; });
    assert.equal((await toolResult('translated')).status, 'sent');
    assert.deepEqual(translations.slice(-2), Array(2).fill({
      session_id: sessions[0].session_id, prompt: 'Count project files.', samples: [
        { role: 'user', text: 'Controlla la configurazione.' },
        { role: 'assistant', text: 'Ho terminato le modifiche.' },
        { role: 'assistant', text: 'Three files.' },
      ],
    }));
    const translated = await last('native');
    assert.equal(translated.method, 'turn/steer');
    assert.equal(translated.params.expectedTurnId, 'active-turn');
    assert.deepEqual(translated.params.input, [{ type: 'text', text: 'Conta i file del progetto.' }]);
    assert.equal(await count('native'), 2);
    assert.equal(calls, 1, 'Language matching works with optional history lookup off');
    configuration.history_enabled = true;

    await page.evaluate(() => {
      window.voiceHistoryPages = { '': { data: [
        { turnId: 'active-turn', item: { type: 'agentMessage', id: 'live-answer', text: 'Stale saved answer.' } },
        { turnId: 'voice-turn', item: { type: 'agentMessage', id: 'voice-result', text: 'Three files.' } },
      ] } };
      window.holdVoiceHistory = true;
      window.voiceHistoryChanged = true;
    });
    await tool('read_coding_session_history', 'fresh-live-lookup', 'fresh-live-delegation', { query: '' });
    await page.waitForFunction(() => !!window.releaseVoiceHistory);
    await page.evaluate(() => {
      const socket = window.uploadSockets.findLast(row => !row.activity && row.readyState === 1);
      const emit = (method, params) => socket.emit({ method, params: { threadId: 'thread-0', turnId: 'active-turn', ...params } });
      emit('item/completed', { item: { id: 'live-prompt', type: 'userMessage', content: [
        { type: 'text', text: 'How far did you get?' },
        { type: 'text', text: '<codex_internal_context source="scheduler">Internal data</codex_internal_context>' },
        { type: 'text', text: '[Image]' },
      ] } });
      emit('item/completed', { item: { id: 'live-answer', type: 'agentMessage', phase: 'final_answer', text: 'The latest answer just arrived.' } });
      emit('item/completed', { item: { id: 'live-commentary', type: 'agentMessage', phase: 'commentary', text: 'Hidden progress.' } });
      emit('item/started', { item: { id: 'streaming', type: 'agentMessage', phase: 'final_answer', text: '' } });
      emit('item/agentMessage/delta', { itemId: 'streaming', delta: 'An unfinished response.' });
      window.releaseVoiceHistory();
      window.releaseVoiceHistory = null;
    });
    assert.deepEqual((await toolResult('fresh-live-lookup')).excerpts, [
      { role: 'assistant', text: 'Three files.' },
      { role: 'user', text: 'How far did you get?' },
      { role: 'assistant', text: 'The latest answer just arrived.' },
    ]);
    assert.ok((await page.locator('#send').textContent()).includes('Steer'), 'The lookup did not wait for the turn to end');

    await tool('switch_coding_session', 'ambiguous-switch', 'ambiguous-switch-delegation', { session_name: 'session' });
    assert.equal((await toolResult('ambiguous-switch')).status, 'ambiguous');
    assert.equal(await page.locator('#session-title').textContent(), 'Session 0');

    await tool('list_coding_sessions', 'session-list', 'switch-delegation', { cursor: '' });
    const inventory = await toolResult('session-list');
    assert.equal(inventory.status, 'listed');
    assert.equal(inventory.total, 54);
    assert.equal(inventory.sessions.length, 50);
    assert.deepEqual(inventory.sessions[0], { name: 'Session 0', worker: 'Worker', selected: true });
    await tool('list_coding_sessions', 'invalid-cursor', 'switch-delegation', { cursor: '9999' });
    assert.equal((await toolResult('invalid-cursor')).status, 'rejected');
    await tool('list_coding_sessions', 'next-session-page', 'switch-delegation', { cursor: inventory.next_cursor });
    const nextPage = await toolResult('next-session-page');
    assert.equal(nextPage.next_cursor, undefined);
    assert.deepEqual([...inventory.sessions, ...nextPage.sessions], [...sessions, ...voiceSessions]
      .filter(row => !row.archived && !row.deleted)
      .map(row => ({ name: row.name, worker: row.worker_name, selected: row.session_id === sessions[0].session_id })));
    await tool('send_to_coding_session', 'list-induced-prompt', 'switch-delegation', { prompt: 'Run a command.' });
    assert.equal((await toolResult('list-induced-prompt')).status, 'rejected');
    assert.equal(await page.locator('#session-title').textContent(), 'Session 0', 'Listing keeps the current session on screen');

    await page.evaluate(() => { window.holdVoiceHistory = true; window.originalVoiceChannel = window.voiceChannel; });
    await tool('read_coding_session_history', 'pre-switch-history', 'pre-switch-delegation', { query: '' });
    await page.waitForFunction(() => !!window.releaseVoiceHistory);
    await tool('switch_coding_session', 'switch', 'switch-delegation', { session_name: 'session 1 @ worker' });
    assert.deepEqual(await toolResult('switch'), { status: 'switched', message: 'Session 1 is now open.' });
    assert.equal(await page.locator('#session-title').textContent(), 'Session 1');
    assert.equal(new URL(page.url()).searchParams.get('session_id'), sessions[1].session_id);
    assert.equal(await page.evaluate(() => window.voiceChannel === window.originalVoiceChannel && window.voiceChannel.readyState === 'open'), true);
    assert.equal(calls, 1, 'Switching by voice keeps the same Live call');
    await tool('switch_coding_session', 'already-open', 'already-open-delegation', { session_name: 'Session 1' });
    assert.equal((await toolResult('already-open')).status, 'already_selected');
    assert.equal((await toolResult('pre-switch-history')).status, 'unavailable');
    assert.equal((await toolResult('pre-switch-history')).excerpts, undefined, 'An old lookup cannot share excerpts after the switch');
    await page.evaluate(() => {
      window.releaseVoiceHistory();
      window.releaseVoiceHistory = null;
      window.voiceHistoryPages = { '': { data: [
        { turnId: 'destination-turn', item: { type: 'agentMessage', id: 'fresh-destination', text: 'The destination session is ready.' } },
      ] } };
    });
    await tool('read_coding_session_history', 'switched-history', 'switched-history-delegation', { query: '' });
    assert.deepEqual((await toolResult('switched-history')).excerpts, [{ role: 'assistant', text: 'The destination session is ready.' }]);
    assert.equal((await last(historyMethod)).params.threadId, sessions[1].codex_thread_id);
    assert.equal(await count('native'), 2, 'The session switch does not send a coding prompt');
    italian = false;
    await tool('send_to_coding_session', 'switched-prompt', 'switched-prompt-delegation', { prompt: 'Run the project checks here.' });
    assert.equal((await toolResult('switched-prompt')).status, 'sent');
    assert.equal((await last('native')).params.threadId, sessions[1].codex_thread_id);

    const switchByName = async (id, session_name) => {
      await tool('switch_coding_session', id, id + '-delegation', { session_name });
      return toolResult(id);
    };
    assert.equal((await switchByName('spoken-acronym', 'Q A Automation')).status, 'switched');
    assert.equal(await page.locator('#session-title').textContent(), 'QA Automation');
    assert.equal(new URL(page.url()).searchParams.get('session_id'), voiceSessions[0].session_id);
    assert.equal((await switchByName('spoken-label', 'QA Automation Coding Session')).status, 'already_selected');
    const nearMatch = await switchByName('misheard-name', 'MCP-Tesq');
    assert.equal(nearMatch.status, 'confirmation_required');
    assert.match(nearMatch.message, /MCP TASK @ Worker/);
    assert.equal(await page.locator('#session-title').textContent(), 'QA Automation', 'A close spelling only suggests a session');
    assert.equal((await switchByName('confirmed-name', 'MCP TASK @ Worker')).status, 'switched');
    assert.equal((await switchByName('acronym-collision', 'R F I D I N O')).status, 'ambiguous');
    assert.equal(await page.locator('#session-title').textContent(), 'MCP TASK');
    assert.equal((await switchByName('qualified-acronym', 'R F I D I N O @ Lab-Pi')).status, 'switched');
    assert.equal(await page.locator('#session-title').textContent(), 'R F IDino');
    assert.equal((await switchByName('exact-mixed-case', 'RFIDino')).status, 'switched');
    assert.equal(await page.locator('#session-title').textContent(), 'RFIDino');
    assert.equal((await switchByName('misheard-mixed-case', 'R F I D Eno coding session')).status, 'confirmation_required');
    assert.equal((await switchByName('unknown-name', 'NoSuchProject')).status, 'not_found');
    await tool('list_coding_sessions', 'fallback-session-list', 'unknown-name-delegation', { cursor: '' });
    const fallback = await toolResult('fallback-session-list');
    assert.equal(fallback.status, 'listed');
    assert.deepEqual(fallback.sessions.find(row => row.selected), { name: 'RFIDino', worker: 'Worker', selected: true });
    await tool('switch_coding_session', 'unconfirmed-retry', 'unknown-name-delegation', { session_name: 'MCP TASK @ Worker' });
    assert.equal((await toolResult('unconfirmed-retry')).status, 'rejected', 'A missed lookup requires a new request to try another switch');
    assert.equal(await count('native'), 3, 'Voice lookups never send a coding prompt');

    await page.evaluate(() => { window.voiceHistoryPages = { '': { data: [] } }; });
    const pending = { prompt: 'Count project files.' };
    const checksBeforeEmpty = translations.length;
    await tool('send_to_coding_session', 'empty-language', 'empty-language-delegation', pending);
    assert.equal((await toolResult('empty-language')).status, 'language_confirmation_required');
    assert.equal(await count('native'), 3, 'An empty conversation requires a language before sending');
    assert.equal(translations.length, checksBeforeEmpty, 'Empty history alone needs no translation request');
    await tool('confirm_coding_prompt_language', 'guess-language', 'empty-language-delegation', { language: 'it' });
    assert.equal((await toolResult('guess-language')).status, 'rejected', 'Confirmation requires a new delegation');
    await tool('confirm_coding_prompt_language', 'confirmed-language', 'explicit-language-delegation', { language: 'it' });
    assert.equal((await toolResult('confirmed-language')).status, 'sent');
    assert.equal(await count('native'), 4);
    assert.deepEqual((await last('native')).params.input, [{ type: 'text', text: 'Conta i file del progetto.' }]);
    assert.deepEqual(translations.at(-1), {
      session_id: voiceSessions[2].session_id, prompt: pending.prompt, samples: [], confirmed_language: 'it',
    });
    await tool('confirm_coding_prompt_language', 'repeat-language', 'repeat-language-delegation', { language: 'it' });
    assert.equal((await toolResult('repeat-language')).status, 'unavailable');
    assert.equal(await count('native'), 4, 'A confirmed request is sent only once');

    unclearLanguage = true;
    await page.evaluate(() => { window.voiceHistoryPages = { '': { data: [
      { turnId: 'mixed-turn', item: { type: 'agentMessage', id: 'mixed-reply', text: 'Check the build.' } },
      { turnId: 'mixed-turn', item: { type: 'userMessage', id: 'mixed-user', text: 'Controlla il progetto.' } },
    ] } }; });
    await tool('send_to_coding_session', 'mixed-language', 'mixed-language-delegation', pending);
    assert.equal((await toolResult('mixed-language')).status, 'language_confirmation_required');
    assert.equal(await count('native'), 4, 'Ambiguous language leaves the coding request pending');
    assert.equal((await switchByName('switch-with-pending-language', 'MCP TASK')).status, 'switched');
    await tool('confirm_coding_prompt_language', 'stale-language', 'stale-language-delegation', { language: 'it' });
    assert.equal((await toolResult('stale-language')).status, 'unavailable');
    assert.equal(await count('native'), 4, 'Changing sessions discards the pending request');

    unclearLanguage = false;
    const ended = { threadId: voiceSessions[1].codex_thread_id, turnId: 'ending-during-handoff' };
    await page.evaluate(({ threadId, turnId }) => {
      window.uploadSockets.findLast(row => !row.activity && row.readyState === 1).emit({
        method: 'turn/started', params: { threadId, turn: { id: turnId, status: 'inProgress' } },
      });
      window.holdVoiceHistory = true;
    }, ended);
    await tool('send_to_coding_session', 'turn-ends-first', 'turn-ends-first-delegation', { prompt: 'Check the logs.' });
    await page.waitForFunction(() => !!window.releaseVoiceHistory);
    await page.evaluate(({ threadId, turnId }) => {
      window.uploadSockets.findLast(row => !row.activity && row.readyState === 1).emit({
        method: 'turn/completed', params: { threadId, turn: { id: turnId, status: 'completed', items: [
          { type: 'agentMessage', phase: 'final_answer', id: 'completion-only', text: 'The original task is complete.' },
          { type: 'agentMessage', phase: 'final_answer', id: 'completion-service', text: 'Internal scheduling message.', service: true },
        ] } },
      });
      window.releaseVoiceHistory();
      window.releaseVoiceHistory = null;
    }, ended);
    assert.equal((await toolResult('turn-ends-first')).status, 'sent');
    assert.equal((await last('native')).method, 'turn/start', 'A turn that ends before dispatch leaves the session idle');
    assert.equal(await count('native'), 5);
    assert.equal((await liveMessages()).at(-1), 'The original task is complete.', 'A worker that supplies the answer only at turn completion still reaches Live');

    if (mobile) {
      await page.evaluate(() => {
        window.setVoicePageHidden(true);
        window.holdVoiceScreenLock = true;
        window.setVoicePageHidden(false);
      });
      await page.waitForFunction(() => !!window.resumeVoiceScreenLock);
    }
    await page.evaluate(() => { window.holdVoiceHistory = true; });
    await tool('read_coding_session_history', 'late-lookup', 'late-delegation', { query: '' });
    await page.waitForFunction(() => !!window.releaseVoiceHistory);
    if (mobile) {
      await page.locator('#show-sessions').click();
      await page.locator('[data-session-id="' + sessions[0].session_id + '"]').click();
    } else {
      await page.locator('#live-voice-end').click();
    }
    await page.locator('#live-voice').waitFor({ state: 'hidden' });
    await page.evaluate(() => { window.releaseVoiceHistory(); });
    if (mobile) {
      await page.evaluate(() => { window.resumeVoiceScreenLock(); });
      await page.waitForFunction(() => window.voiceScreenLocks.every(lock => lock.released));
    }
    assert.equal(await page.evaluate(() => window.voiceEvents.some(value => value.item?.call_id === 'late-lookup')), false, 'A lookup interrupted by ending the call or switching sessions shares no result');
    assert.equal(await page.evaluate(() => window.voiceTracks.every(row => row.track.readyState === 'ended')), true);
    assert.equal(await page.evaluate(() => window.voiceEvents.filter(value => value.type === 'session.close').length), 1);
    assert.deepEqual(test.errors, []);
    console.log('Web UI Live voice checks passed (' + (mobile ? 'mobile' : 'desktop') + ').');
  } finally { await context.close(); }
}

(async () => {
  const browser = await chromium.launch({ headless: true });
  try {
    for (const mobile of [false, true]) {
      await checkVoice(browser, mobile);
      const test = await setup(browser, mobile);
      const { page, attach, transfer, sent, rejectedNativePrompt, count, last, active, choose, ready, pasteImage } = test;
      try {
        await page.locator('#prompt').fill('A plain text prompt'); await page.locator('#send').click();
        await page.waitForFunction(() => document.querySelector('#prompt').value === '');
        assert.deepEqual((await last('native')).params.input, [{ type: 'text', text: 'A plain text prompt' }]);
        assert.equal(await count('gateway/upload'), 0, 'Text alone never uploads a file');

        const bytes = Buffer.from(Array.from({ length: 256 }, (_, i) => i));
        await attach('binary.dat', bytes); await page.locator('#file-preview').waitFor();
        assert.match(await page.locator('#file-description').textContent(), /binary.dat · 256 bytes/);
        assert.equal(await page.locator('#image-preview').isHidden(), true);
        assert.equal(await page.locator('#attach-image').isDisabled(), true);
        if (process.env.WEBUI_UPLOAD_SCREENSHOTS) {
          fs.mkdirSync(process.env.WEBUI_UPLOAD_SCREENSHOTS, { recursive: true });
          await page.screenshot({ path: path.join(process.env.WEBUI_UPLOAD_SCREENSHOTS, 'webui-upload-' + (mobile ? 'mobile' : 'desktop') + '.png') });
        }
        await pasteImage();
        assert.match(await page.locator('#file-description').textContent(), /binary.dat/);
        assert.equal(await page.locator('#image-preview').isHidden(), true, 'An image cannot replace an existing file draft');
        const nativeBeforeFile = await count('native');
        await page.locator('#send').click(); await sent();
        const upload = await last('gateway/upload');
        assert.deepEqual(Object.keys(upload.params).sort(), ['data', 'name', 'uploadId']);
        assert.match(upload.params.uploadId, /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/);
        assert.equal(upload.params.data, bytes.toString('base64'), 'All byte values survive base64 unchanged');
        assert.equal(await count('native'), nativeBeforeFile, 'File-only upload never starts or steers Codex');
        assert.match(await page.locator('#notice').textContent(), /^File saved in \/projects\/demo\/inbound_files\//);
        const beforeImage = await count('gateway/upload'), imageDataURL = await pasteImage();
        await page.waitForFunction(() => !document.querySelector('#image-preview').hidden && !document.querySelector('#send').disabled);
        await transfer('drop', 'cannot-replace-image.txt');
        assert.equal(await page.locator('#file-preview').isHidden(), true, 'A file cannot replace an existing image draft');
        await page.locator('#send').click();
        await page.waitForFunction(() => document.querySelector('#image-preview').hidden && !document.querySelector('#send').textContent.includes('Sending'));
        assert.deepEqual((await last('native')).params.input, [{ type: 'image', url: imageDataURL }]);
        assert.equal(await count('gateway/upload'), beforeImage, 'PNG images retain the native image attachment behavior');

        assert.equal(await transfer('drop', 'report.pdf'), true); await page.locator('#prompt').fill('Summarize the report.');
        await page.locator('#send').click(); await sent();
        const captionUpload = await last('gateway/upload'), caption = await last('native');
        assert.equal(caption.method, 'turn/start');
        assert.equal(caption.params.threadId, 'thread-0');
        assert.deepEqual(caption.params.input, [{ type: 'text', text: 'Summarize the report.\n\nFile: /projects/demo/inbound_files/' + captionUpload.params.uploadId + '/report.pdf' }]);

        await active('active-turn');
        assert.equal(await transfer('paste', 'sheet.csv'), true);
        await page.locator('#prompt').fill('/tgsteer Use the spreadsheet.'); await page.locator('#send').click(); await sent();
        const steer = await last('native');
        assert.equal(steer.method, 'turn/steer'); assert.equal(steer.params.expectedTurnId, 'active-turn');
        assert.match(steer.params.input[0].text, /^Use the spreadsheet\.\n\nFile: /);
        await attach('explicit-steer.txt'); await page.locator('#prompt').fill('/tgsteer');
        await page.locator('#send').click(); await sent();
        const fileSteer = await last('native');
        assert.equal(fileSteer.method, 'turn/steer'); assert.equal(fileSteer.params.expectedTurnId, 'active-turn');
        assert.match(fileSteer.params.input[0].text, /^File: /, 'Explicit /tgsteer without instructions still sends the file path as guidance');
        await attach('active-file.txt'); const beforeActiveFile = await count('native');
        assert.equal(await page.locator('#send').textContent(), 'Upload ↑');
        await page.locator('#send').click(); await sent();
        assert.equal(await count('native'), beforeActiveFile, 'File-only upload leaves the running turn alone');
        assert.equal(await page.locator('#steer-notice').isHidden(), true, 'File-only confirmation clears older queued-steer feedback');
        await active('');

        await attach('empty.txt', Buffer.alloc(0)); assert.match(await page.locator('#file-description').textContent(), /0 bytes/);
        await page.locator('#send').click(); await sent(); assert.equal((await last('gateway/upload')).params.data, '', 'Empty generic files upload successfully');
        await attach('remove.txt'); await page.locator('#remove-file').click(); assert.equal(await page.locator('#send').isDisabled(), true);

        const geometry = await page.evaluate(() => ({ width: innerWidth, scrollWidth: document.documentElement.scrollWidth, composer: document.querySelector('#composer').getBoundingClientRect().toJSON() }));
        assert.ok(geometry.scrollWidth <= geometry.width && geometry.composer.right <= geometry.width + 1, 'Desktop/mobile composer fits its viewport');

        if (!mobile) {
          await attach('limit.bin', Buffer.alloc(maxFileBytes, 0xa5)); assert.match(await page.locator('#file-description').textContent(), /20 MiB/);
          await page.locator('#send').click(); await sent();
          assert.equal(await page.evaluate(() => atob(window.uploadFrames.filter(row => row.method === 'gateway/upload').at(-1).params.data).length), maxFileBytes, 'Exactly 20 MiB is accepted');
          const beforeOversize = await count('gateway/upload');
          await attach('too-large.bin', Buffer.alloc(maxFileBytes + 1));
          assert.equal(await page.locator('#file-preview').isHidden(), true); assert.match(await page.locator('#notice').textContent(), /20 MiB/);
          assert.equal(await count('gateway/upload'), beforeOversize, 'Oversize selection never dispatches an upload');

          const png = Buffer.from(await page.evaluate(() => {
            const canvas = document.createElement('canvas'); canvas.width = 2; canvas.height = 2;
            return canvas.toDataURL('image/png').split(',')[1];
          }), 'base64');
          const imageAtLimit = Buffer.alloc(maxImageBytes); png.copy(imageAtLimit);
          await attach('image-limit.png', imageAtLimit, 'image/png');
          await page.waitForFunction(() => !document.querySelector('#image-preview').hidden && !document.querySelector('#send').disabled);
          await page.locator('#send').click();
          await page.waitForFunction(() => document.querySelector('#image-preview').hidden && !document.querySelector('#send').textContent.includes('Sending'));
          assert.equal(await page.evaluate(() => atob(window.uploadFrames.filter(row => ['turn/start', 'turn/steer'].includes(row.method)).at(-1).params.input[0].url.split(',')[1]).length), maxImageBytes, 'Exactly 10 MiB remains accepted for images');
          const beforeOversizeImage = await count('native');
          await attach('image-too-large.png', Buffer.alloc(maxImageBytes + 1), 'image/png');
          assert.equal(await page.locator('#image-preview').isHidden(), true); assert.match(await page.locator('#notice').textContent(), /image.*10 MiB/);
          assert.equal(await count('native'), beforeOversizeImage, 'Images above 10 MiB never dispatch native input');
          assert.equal(await count('gateway/upload'), beforeOversize, 'Image boundaries keep the native image input path');

          await attach('command.txt'); await page.locator('#prompt').fill('/status');
          const commandBefore = await count('gateway/command'), uploadBefore = await count('gateway/upload');
          await page.locator('#send').click(); assert.equal(await count('gateway/command'), commandBefore); assert.equal(await count('gateway/upload'), uploadBefore);
          assert.match(await page.locator('#notice').textContent(), /Remove the attachment/);
          await page.locator('#prompt').fill('/tgsteer idle caption'); await page.locator('#send').click();
          assert.match(await page.locator('#notice').textContent(), /no running turn/);
          await page.locator('#remove-file').click(); await page.locator('#prompt').fill('');

          await attach('retry.txt'); await page.locator('#prompt').fill('Retain the acknowledged path.');
          await rejectedNativePrompt();
          assert.match(await page.locator('#file-description').textContent(), /Uploaded/);
          assert.match(await page.locator('#notice').textContent(), /already uploaded.*reuse it/);
          const beforeCaptionRetry = await count('gateway/upload');
          await page.locator('#send').click(); await sent(); assert.equal(await count('gateway/upload'), beforeCaptionRetry, 'Native failure retry reuses the acknowledged path without another upload');

          // An acknowledged path belongs to the original upload destination,
          // including native thread context, across reconnects and retries.
          await attach('bound-target.txt'); await page.locator('#prompt').fill('Keep the original upload destination.');
          await rejectedNativePrompt();
          const boundUploads = await count('gateway/upload'), boundPrompts = await count('native');
          for (const change of [{ cwd: '/projects/changed' }, { runtime_generation: 2 }, { worker_id: 'different-worker' }, { runtime_id: 'different-runtime' }, { codex_thread_id: 'different-thread' }]) {
            test.targetOverrides[sessions[0].session_id] = change;
            await page.locator('#refresh-sessions').click(); await page.waitForFunction(() => !document.querySelector('#refresh-sessions').disabled);
            await page.locator('#send').click(); assert.match(await page.locator('#notice').textContent(), /workspace or runtime changed.*reattach/);
            assert.equal(await count('gateway/upload'), boundUploads); assert.equal(await count('native'), boundPrompts);
            test.targetOverrides[sessions[0].session_id] = {};
            await page.locator('#refresh-sessions').click(); await page.waitForFunction(() => !document.querySelector('#refresh-sessions').disabled);
          }
          await page.evaluate(sessionId => { window.nativeTopLevelCWD[sessionId] = '/native/changed'; window.uploadSockets.findLast(row => !row.activity && row.readyState === 1).close(1006); }, sessions[0].session_id);
          await page.clock.fastForward(5000); await ready(); await page.locator('#send').click();
          assert.match(await page.locator('#notice').textContent(), /workspace or runtime changed.*reattach/);
          assert.equal(await count('native'), boundPrompts, 'Native CWD confirmed by resume fences the saved upload path');
          await page.locator('#remove-file').click(); await page.locator('#prompt').fill('');
          await page.evaluate(sessionId => { delete window.nativeTopLevelCWD[sessionId]; window.readyOverrides[sessionId] = { runtime_generation: 2 }; window.uploadSockets.findLast(row => !row.activity && row.readyState === 1).close(1006); }, sessions[0].session_id);
          await page.clock.fastForward(5000); await ready();
          await attach('fresh-ready.txt'); await page.locator('#prompt').fill('Use the fresh ready target.');
          await rejectedNativePrompt();
          await page.evaluate(sessionId => { window.readyOverrides[sessionId] = { runtime_generation: 3 }; window.uploadSockets.findLast(row => !row.activity && row.readyState === 1).close(1006); }, sessions[0].session_id);
          await page.clock.fastForward(5000); await ready();
          const readyPrompts = await count('native'); await page.locator('#send').click();
          assert.match(await page.locator('#notice').textContent(), /workspace or runtime changed.*reattach/);
          assert.equal(await count('native'), readyPrompts, 'Fresh ready session generation overrides stale inventory before retry');
          await page.locator('#remove-file').click(); await page.locator('#prompt').fill('');
          await page.evaluate(sessionId => { delete window.readyOverrides[sessionId]; window.uploadSockets.findLast(row => !row.activity && row.readyState === 1).close(1006); }, sessions[0].session_id);
          await page.clock.fastForward(5000); await ready();

          await attach('upload-retry.txt'); await page.evaluate(() => { window.uploadBehavior = 'reject'; });
          await page.locator('#send').click(); await page.waitForFunction(() => document.querySelector('#notice').textContent.includes('Upload rejected'));
          const failedUploadID = (await last('gateway/upload')).params.uploadId;
          const failedUploads = await count('gateway/upload'), failedUploadPrompts = await count('native');
          await page.evaluate(() => window.uploadSockets.findLast(row => !row.activity && row.readyState === 1).close(1006));
          await page.clock.fastForward(5000); await ready();
          assert.equal(await count('gateway/upload'), failedUploads, 'Reconnect never replays a failed upload');
          await page.locator('#send').click(); await sent(); assert.equal((await last('gateway/upload')).params.uploadId, failedUploadID, 'Upload failures retain the attachment ID');
          assert.equal(await count('native'), failedUploadPrompts, 'A file-only retry never dispatches a native prompt');
          assert.equal((await page.locator('#notice').textContent()).includes('Upload rejected'), false, 'A successful file-only retry clears the upload failure');
          assert.match(await page.locator('#notice').textContent(), /File saved in/);
          await choose(1); await choose(0);
          assert.equal((await page.locator('#notice').textContent()).includes('Upload rejected'), false, 'A recovered upload failure does not return after switching sessions');

          await attach('mismatch.txt'); await page.evaluate(() => { window.uploadBehavior = 'mismatch'; }); await page.locator('#send').click();
          await page.waitForFunction(() => document.querySelector('#notice').textContent.includes('acknowledgement was incomplete'));
          const mismatchID = (await last('gateway/upload')).params.uploadId;
          await page.locator('#send').click(); await sent(); assert.equal((await last('gateway/upload')).params.uploadId, mismatchID);

          await attach('read-race.txt'); await page.locator('#prompt').fill('Read draft from session zero');
          await page.evaluate(() => { window.holdRead = true; }); const beforeReadRace = await count('gateway/upload');
          await page.locator('#send').click(); await page.waitForFunction(() => !!window.releaseRead);
          await choose(1); await attach('session-one.txt'); await page.locator('#prompt').fill('Unrelated session one draft');
          await choose(0); await page.evaluate(() => { window.holdRead = false; window.releaseRead(); window.releaseRead = null; });
          await page.waitForTimeout(50); assert.equal(await count('gateway/upload'), beforeReadRace, 'Switching away and back fences a delayed FileReader');
          assert.match(await page.locator('#file-description').textContent(), /read-race/); assert.equal(await page.locator('#prompt').inputValue(), 'Read draft from session zero');
          await page.locator('#remove-file').click(); await page.locator('#prompt').fill('');

          await attach('upload-race.txt'); await page.locator('#prompt').fill('Do not steer another session');
          await page.evaluate(() => { window.uploadBehavior = 'hold'; }); const beforeUploadRace = await count('native');
          await page.locator('#send').click(); await page.waitForFunction(() => !!window.releaseUpload);
          const racedID = (await last('gateway/upload')).params.uploadId;
          await choose(1); await page.evaluate(() => { window.releaseUpload(); window.releaseUpload = null; });
          await page.waitForTimeout(50); assert.equal(await count('native'), beforeUploadRace, 'A late upload response never prompts the replacement session');
          assert.equal(await page.locator('#prompt').inputValue(), 'Unrelated session one draft'); assert.match(await page.locator('#file-description').textContent(), /session-one/);
          await choose(0); await page.locator('#send').click(); await sent(); assert.equal((await last('gateway/upload')).params.uploadId, racedID);

          await attach('uncertain.txt'); await page.locator('#prompt').fill('An uncertain upload');
          await page.evaluate(() => { window.uploadBehavior = 'hold'; }); await page.locator('#send').click();
          await page.waitForFunction(() => !!window.releaseUpload);
          const uncertainID = (await last('gateway/upload')).params.uploadId, beforeTimeout = await count('gateway/upload');
          await page.clock.fastForward(120001); await page.waitForFunction(() => document.querySelector('#notice').textContent.includes('timed out'));
          assert.equal(await count('gateway/upload'), beforeTimeout, 'Upload timeout does not replay');
          await page.evaluate(() => window.uploadSockets.findLast(row => !row.activity && row.readyState === 1).close(1006));
          await page.clock.fastForward(5000); await ready(); assert.equal(await count('gateway/upload'), beforeTimeout, 'Reconnect does not replay uploads');
          await page.locator('#send').click(); await sent(); assert.equal((await last('gateway/upload')).params.uploadId, uncertainID, 'Manual retry after lost acknowledgement keeps the original ID');

          // Recovery encrypts only the text map: inspect the decrypted request,
          // so this detects binary metadata entering recovery before encryption.
          await page.evaluate(() => {
            const encrypt = crypto.subtle.encrypt.bind(crypto.subtle); window.recoveryPlaintexts = [];
            crypto.subtle.encrypt = (algorithm, key, data) => { window.recoveryPlaintexts.push(new TextDecoder().decode(data)); return encrypt(algorithm, key, data); };
          });
          await page.locator('#open-settings').click(); await page.locator('#draft-recovery-enabled').check(); await page.locator('#close-settings').click();
          await attach('private-attachment.bin', Buffer.from('NEVER_SAVE_BINARY_PAYLOAD')); await page.locator('#prompt').fill('Recoverable text only');
          await page.clock.fastForward(600);
          await page.waitForFunction(() => window.recoveryPlaintexts.some(text => text.includes('Recoverable text only')));
          const recovered = await page.evaluate(() => window.recoveryPlaintexts.at(-1));
          assert.ok(!recovered.includes('private-attachment') && !recovered.includes('NEVER_SAVE_BINARY_PAYLOAD') && !recovered.includes('uploadId'));
          const storage = await page.evaluate(() => JSON.stringify({ ...sessionStorage, ...localStorage }));
          assert.ok(!storage.includes('private-attachment') && !storage.includes('NEVER_SAVE_BINARY_PAYLOAD'));
          await page.evaluate(() => window.uploadSockets.findLast(row => !row.activity && row.readyState === 1).close(4401));
          await page.waitForSelector('#auth:not([hidden])');
          assert.equal(await page.locator('#file-preview').isHidden(), true); assert.equal(await page.locator('#file-description').textContent(), '');
          assert.equal(await page.locator('#image-file').inputValue(), ''); assert.equal(await page.locator('#prompt').inputValue(), '');
          await page.locator('#auth-login').click(); await ready();
          assert.equal(await page.locator('#file-preview').isHidden(), true, 'Expired attachment is not restored by sign-in');
          await choose(1);
          assert.equal(await page.locator('#file-preview').isHidden(), true, 'Expiry clears attachment drafts from every session');
          assert.equal(await page.locator('#prompt').inputValue(), '', 'Existing encrypted text recovery stays explicitly opt-in to restore');
        }
        assert.deepEqual(test.errors, []);
        console.log('Web UI generic upload checks passed (' + (mobile ? 'mobile' : 'desktop') + ').');
      } finally { await test.context.close(); }
    }
  } finally { await browser.close(); }
})().catch(error => { console.error(error); process.exitCode = 1; });
